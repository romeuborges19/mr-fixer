package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

const (
	flushInterval = 2 * time.Second
	stateNotFound = "not_found"
	maxWatchTick  = 5 * time.Second
)

type watchedEntry struct {
	mr          domain.MergeRequest
	branchKey   string
	workspace   domain.ResolvedWorkspace
	initialized bool
	firstSeen   bool
	heldReason  string
	lastPoll    time.Time
	unpersisted map[string]string
}

type Coordinator struct {
	cfg      Config
	harness  ports.WorkspaceHarness
	forge    ports.ForgeProvider
	git      ports.GitInspector
	store    ports.StateStore
	notifier ports.Notifier
	prompt   *PromptRenderer
	batcher  *ReviewBatcher
	logger   *slog.Logger
	now      func() time.Time

	ignoredBranches map[string]bool
	authors         authorPolicy

	openWorkspaces  map[string]domain.ResolvedWorkspace
	watchedMRs      map[string]*watchedEntry
	lastDiscovery   map[string]time.Time
	hostBackoff     backoffTracker
	mrBackoff       backoffTracker
	workspacesDirty bool
}

func NewCoordinator(
	cfg Config,
	harness ports.WorkspaceHarness,
	forge ports.ForgeProvider,
	git ports.GitInspector,
	store ports.StateStore,
	notifier ports.Notifier,
	prompt *PromptRenderer,
	logger *slog.Logger,
) *Coordinator {
	if logger == nil {
		logger = slog.Default()
	}
	c := &Coordinator{
		cfg:            cfg,
		harness:        harness,
		forge:          forge,
		git:            git,
		store:          store,
		notifier:       notifier,
		prompt:         prompt,
		batcher:        NewReviewBatcher(cfg.Batch),
		logger:         logger,
		now:            func() time.Time { return time.Now().UTC() },
		openWorkspaces: make(map[string]domain.ResolvedWorkspace),
		watchedMRs:     make(map[string]*watchedEntry),
		lastDiscovery:  make(map[string]time.Time),
	}
	c.ignoredBranches = c.toSet(cfg.IgnoredBranches, false)
	c.authors = authorPolicy{
		ignored:  c.toSet(cfg.IgnoredAuthors, true),
		allowed:  c.toSet(cfg.AllowedAuthors, true),
		minLevel: cfg.MinAuthorAccessLevel,
	}
	return c
}

func (c *Coordinator) Run(ctx context.Context) error {
	events, err := c.harness.SubscribeEvents(ctx)
	if err != nil {
		return fmt.Errorf("subscribe harness events: %w", err)
	}

	c.pruneState(ctx)
	c.Step(ctx)

	reconcileTick := time.NewTicker(c.cfg.WorkspaceReconcile)
	defer reconcileTick.Stop()
	watchTick := time.NewTicker(min(c.cfg.MRWatchInterval, maxWatchTick))
	defer watchTick.Stop()
	flushTick := time.NewTicker(flushInterval)
	defer flushTick.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			c.handleHarnessEvent(ctx, ev)
		case <-reconcileTick.C:
			c.refreshWorkspaces(ctx)
		case <-watchTick.C:
			c.pollWatchedMRs(ctx)
			c.flushReadyBatches(ctx)
		case <-flushTick.C:
			if c.workspacesDirty {
				c.refreshWorkspaces(ctx)
				c.pollWatchedMRs(ctx)
			}
			c.flushReadyBatches(ctx)
		}
	}
}

func (c *Coordinator) Step(ctx context.Context) {
	c.refreshWorkspaces(ctx)
	c.pollWatchedMRs(ctx)
	c.flushReadyBatches(ctx)
}

func (c *Coordinator) handleHarnessEvent(ctx context.Context, ev domain.HarnessEvent) {
	switch ev.Kind {
	case domain.EventWorkspaceChanged:
		c.workspacesDirty = true
	case domain.EventAgentStatus:
		if ev.Status.IsReadyForInput() {
			c.flushReadyBatches(ctx)
		}
	case domain.EventAgentExited:
		c.workspacesDirty = true
		c.flushReadyBatches(ctx)
	}
}

func (c *Coordinator) refreshWorkspaces(ctx context.Context) {
	c.workspacesDirty = false
	c.syncWorkspaces(ctx)
	c.discoverMRs(ctx)
}

func (c *Coordinator) pruneState(ctx context.Context) {
	n, err := c.store.PruneClosedMRs(ctx, c.now().Add(-c.cfg.StateRetention))
	if err != nil {
		c.logger.Warn("prune closed MRs failed", "err", err)
		return
	}
	if n > 0 {
		c.logger.Info("pruned state of closed MRs", "count", n)
	}
}

func (c *Coordinator) syncWorkspaces(ctx context.Context) {
	rawList, err := c.harness.ListOpenWorkspaces(ctx)
	if err != nil {
		c.logger.Warn("list open workspaces failed", "harness", c.harness.Name(), "err", err)
		return
	}

	previousByCWD := make(map[string]domain.ResolvedWorkspace, len(c.openWorkspaces))
	for _, ws := range c.openWorkspaces {
		previousByCWD[ws.Workspace.CWD] = ws
	}

	next := make(map[string]domain.ResolvedWorkspace)
	for _, ws := range rawList {
		resolved, ok := c.resolveWorkspace(ctx, ws, previousByCWD)
		if !ok {
			continue
		}
		key := resolved.BranchKey()
		if existing, ok := next[key]; !ok || (existing.Workspace.WorkspaceID == "" && ws.WorkspaceID != "") {
			next[key] = resolved
		}
	}

	for mrKey, entry := range c.watchedMRs {
		updated, stillOpen := next[entry.branchKey]
		if !stillOpen {
			c.logger.Info("workspace closed; stopping MR watch", "mr", mrKey, "branch", entry.mr.SourceBranch)
			delete(c.watchedMRs, mrKey)
			c.batcher.Delete(mrKey)
			continue
		}
		entry.workspace = updated
	}

	for branchKey := range c.lastDiscovery {
		if _, stillOpen := next[branchKey]; !stillOpen {
			delete(c.lastDiscovery, branchKey)
		}
	}

	c.openWorkspaces = next
}

func (c *Coordinator) resolveWorkspace(ctx context.Context, ws domain.OpenWorkspace, previousByCWD map[string]domain.ResolvedWorkspace) (domain.ResolvedWorkspace, bool) {
	wt, err := c.git.Inspect(ctx, ws.CWD)
	if err != nil {
		previous, ok := previousByCWD[ws.CWD]
		c.logger.Debug("git inspect failed; keeping last known state", "cwd", ws.CWD, "known", ok, "err", err)
		return previous, ok
	}
	if wt == nil || c.ignoredBranches[wt.Branch] || !c.forge.CanHandle(wt.Remote) {
		return domain.ResolvedWorkspace{}, false
	}
	return domain.ResolvedWorkspace{Workspace: ws, Worktree: *wt}, true
}

func (c *Coordinator) discoverMRs(ctx context.Context) {
	now := c.now()
	watchedBranches := make(map[string]bool, len(c.watchedMRs))
	for _, entry := range c.watchedMRs {
		watchedBranches[entry.branchKey] = true
	}

	for branchKey, ws := range c.openWorkspaces {
		host := ws.Worktree.Remote.Host
		if watchedBranches[branchKey] || c.hostBackoff.active(host, now) {
			continue
		}
		if last, ok := c.lastDiscovery[branchKey]; ok && now.Sub(last) < c.cfg.MRDiscoveryInterval {
			continue
		}

		c.lastDiscovery[branchKey] = now
		mr, err := c.forge.FindOpenMR(ctx, ws.Worktree, c.cfg.OnlyAuthoredMRs)
		if err != nil {
			if errors.Is(err, ports.ErrForgeUnavailable) {
				c.backOff(&c.hostBackoff, "host", host, now, err)
			} else {
				c.logger.Warn("find open MR failed", "branch", branchKey, "err", err)
			}
			continue
		}
		c.markHostHealthy(host)
		if mr == nil {
			continue
		}

		mrKey := mr.Key.String()
		if _, already := c.watchedMRs[mrKey]; already {
			continue
		}
		prior, err := c.store.GetWatchedMR(ctx, mrKey)
		if err != nil {
			c.logger.Warn("load watched MR failed", "mr", mrKey, "err", err)
			continue
		}
		c.logger.Info("matched open workspace to MR", "mr", mrKey, "branch", mr.SourceBranch, "worktree", ws.Worktree.Root)
		c.watchedMRs[mrKey] = &watchedEntry{
			mr:        *mr,
			branchKey: branchKey,
			workspace: ws,
			firstSeen: prior == nil,
		}
		c.saveWatchedMR(ctx, *mr, "", nil)
	}
}

func (c *Coordinator) pollWatchedMRs(ctx context.Context) {
	now := c.now()
	for mrKey, entry := range c.watchedMRs {
		host := entry.mr.Key.Host
		if c.hostBackoff.active(host, now) || c.mrBackoff.active(mrKey, now) {
			continue
		}
		if entry.initialized && now.Sub(entry.lastPoll) < c.cfg.MRWatchInterval {
			continue
		}

		entry.lastPoll = now
		snap, err := c.forge.FetchReviewSnapshot(ctx, entry.mr)
		if err != nil {
			c.handlePollError(ctx, mrKey, entry, now, err)
			continue
		}
		c.markHostHealthy(host)
		c.mrBackoff.succeed(mrKey)

		entry.mr = snap.MR
		if snap.MR.State != domain.MRStateOpened {
			c.stopWatching(ctx, mrKey, entry, snap.MR.State)
			continue
		}
		c.saveWatchedMR(ctx, snap.MR, "", nil)
		c.observeSnapshot(ctx, mrKey, entry, snap, now)
	}
}

func (c *Coordinator) handlePollError(ctx context.Context, mrKey string, entry *watchedEntry, now time.Time, err error) {
	switch {
	case errors.Is(err, ports.ErrForgeUnavailable):
		c.backOff(&c.hostBackoff, "host", entry.mr.Key.Host, now, err)
	case errors.Is(err, ports.ErrMRNotFound):
		c.stopWatching(ctx, mrKey, entry, stateNotFound)
	default:
		c.backOff(&c.mrBackoff, "merge_request", mrKey, now, err)
	}
}

func (c *Coordinator) observeSnapshot(ctx context.Context, mrKey string, entry *watchedEntry, snap *domain.ReviewSnapshot, now time.Time) {
	c.retryUnpersisted(ctx, mrKey, entry)

	prevStates, err := c.store.GetReviewerStates(ctx, mrKey)
	if err != nil {
		c.logger.Warn("load reviewer states failed", "mr", mrKey, "err", err)
		return
	}
	reviewSubmitted := c.detectReviewSubmission(prevStates, snap.ReviewerStates)
	if err := c.store.ReplaceReviewerStates(ctx, mrKey, snap.ReviewerStates); err != nil {
		c.logger.Warn("save reviewer states failed", "mr", mrKey, "err", err)
	}

	processed, err := c.store.GetProcessedNoteIDs(ctx, mrKey)
	if err != nil {
		c.logger.Warn("load processed notes failed", "mr", mrKey, "err", err)
		return
	}
	for noteID := range entry.unpersisted {
		processed[noteID] = true
	}
	actionable := c.filterActionableNotes(snap, processed)

	isFirstPoll := !entry.initialized
	if isFirstPoll && entry.firstSeen && c.cfg.IgnoreExistingBacklog {
		if err := c.store.MarkNotesProcessed(ctx, mrKey, actionable); err != nil {
			c.logger.Warn("ignore existing backlog failed; retrying next poll", "mr", mrKey, "err", err)
			return
		}
		entry.initialized = true
		entry.firstSeen = false
		return
	}
	entry.initialized = true
	c.batcher.Observe(now, mrKey, snap, actionable, reviewSubmitted, isFirstPoll && len(actionable) > 0)
}

func (c *Coordinator) retryUnpersisted(ctx context.Context, mrKey string, entry *watchedEntry) {
	if len(entry.unpersisted) == 0 {
		return
	}
	if err := c.store.MarkNotesProcessed(ctx, mrKey, entry.unpersisted); err != nil {
		c.logger.Warn("persist processed notes failed again", "mr", mrKey, "err", err)
		return
	}
	entry.unpersisted = nil
}

func (c *Coordinator) stopWatching(ctx context.Context, mrKey string, entry *watchedEntry, state string) {
	c.logger.Info("MR is no longer open; stopping watch", "mr", mrKey, "state", state)
	fixer, err := c.harness.FindFixer(ctx, entry.mr.Key)
	switch {
	case err != nil:
		c.logger.Warn("find fixer of closed MR failed", "mr", mrKey, "err", err)
	case fixer != nil && fixer.Alive:
		if err := c.harness.UpdateLabels(ctx, fixer.ID, map[string]string{"mr.state": state}); err != nil {
			c.logger.Warn("label fixer of closed MR failed", "mr", mrKey, "agent", fixer.ID, "err", err)
		}
	}
	mr := entry.mr
	mr.State = state
	c.saveWatchedMR(ctx, mr, "", nil)
	delete(c.watchedMRs, mrKey)
	c.batcher.Delete(mrKey)
	c.mrBackoff.succeed(mrKey)
}

func (c *Coordinator) filterActionableNotes(snap *domain.ReviewSnapshot, processed map[string]bool) map[string]string {
	out := make(map[string]string)
	for _, disc := range snap.Discussions {
		if c.cfg.IgnoreResolvedDiscussions && disc.Resolved {
			continue
		}
		for _, note := range disc.Notes {
			if note.System || processed[note.ID] || !c.authors.trusts(note, snap.CurrentUser) {
				continue
			}
			out[note.ID] = disc.ID
		}
	}
	return out
}

func (c *Coordinator) detectReviewSubmission(prev map[string]domain.ReviewState, curr map[string]domain.ReviewState) bool {
	for user, state := range curr {
		if state.IsSubmitted() && prev[user] != state {
			return true
		}
	}
	return false
}

func (c *Coordinator) backOff(tracker *backoffTracker, scope string, key string, now time.Time, err error) {
	delay, changed := tracker.fail(key, now, err)
	if changed {
		c.logger.Warn("forge request failed; backing off", "scope", scope, "key", key, "retry_in", delay, "err", err)
	}
}

func (c *Coordinator) markHostHealthy(host string) {
	if c.hostBackoff.succeed(host) {
		c.logger.Info("forge host connectivity restored", "host", host)
	}
}

func (c *Coordinator) saveWatchedMR(ctx context.Context, mr domain.MergeRequest, fixerAgentID string, fixerSpawnedAt *time.Time) {
	err := c.store.UpsertWatchedMR(ctx, ports.WatchedMRRecord{
		MRKey:          mr.Key.String(),
		Host:           mr.Key.Host,
		ProjectPath:    mr.Key.ProjectPath,
		MRIID:          mr.Key.MRIID,
		SourceBranch:   mr.SourceBranch,
		LastState:      mr.State,
		LastHeadSHA:    mr.HeadSHA,
		FixerAgentID:   fixerAgentID,
		FixerSpawnedAt: fixerSpawnedAt,
		UpdatedAt:      c.now(),
	})
	if err != nil {
		c.logger.Warn("save watched MR failed", "mr", mr.Key.String(), "err", err)
	}
}

func (c *Coordinator) recordDispatch(ctx context.Context, rec ports.DispatchRecord) {
	if err := c.store.RecordDispatch(ctx, rec); err != nil {
		c.logger.Warn("record dispatch failed", "mr", rec.MRKey, "status", rec.Status, "err", err)
	}
}

func (c *Coordinator) notify(ctx context.Context, title string, body string) {
	if c.notifier == nil {
		return
	}
	if err := c.notifier.Notify(ctx, title, body); err != nil {
		c.logger.Warn("desktop notification failed", "title", title, "err", err)
	}
}

func (c *Coordinator) holdAndNotify(ctx context.Context, entry *watchedEntry, reason string, title string, body string) {
	if entry.heldReason == reason {
		return
	}
	entry.heldReason = reason
	c.logger.Warn(title, "mr", entry.mr.Key.String(), "reason", reason, "detail", body)
	c.notify(ctx, title, body)
}

func (c *Coordinator) sortedNoteIDs(notes map[string]string) []string {
	ids := make([]string, 0, len(notes))
	for id := range notes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (c *Coordinator) toSet(values []string, lower bool) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if lower {
			v = strings.ToLower(v)
		}
		if v != "" {
			set[v] = true
		}
	}
	return set
}
