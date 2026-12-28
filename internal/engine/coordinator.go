package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/config"
	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

type watchedEntry struct {
	mr          domain.MergeRequest
	branchKey   string
	workspace   domain.ResolvedWorkspace
	initialized bool
	heldReason  string
	lastPoll    time.Time
}

type hostBackoff struct {
	failures  int
	retryAt   time.Time
	lastError string
}

type Coordinator struct {
	cfg      config.Config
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
	ignoredAuthors  map[string]bool

	openWorkspaces map[string]domain.ResolvedWorkspace
	watchedMRs     map[string]*watchedEntry
	lastDiscovery  map[string]time.Time
	backoffs       map[string]*hostBackoff
}

func NewCoordinator(
	cfg config.Config,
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

	ignoredBranches := make(map[string]bool, len(cfg.Forge.GitLab.IgnoredBranches))
	for _, b := range cfg.Forge.GitLab.IgnoredBranches {
		ignoredBranches[strings.TrimSpace(b)] = true
	}
	ignoredAuthors := make(map[string]bool, len(cfg.Forge.GitLab.IgnoredAuthors))
	for _, a := range cfg.Forge.GitLab.IgnoredAuthors {
		ignoredAuthors[strings.ToLower(strings.TrimSpace(a))] = true
	}

	return &Coordinator{
		cfg:             cfg,
		harness:         harness,
		forge:           forge,
		git:             git,
		store:           store,
		notifier:        notifier,
		prompt:          prompt,
		batcher:         NewReviewBatcher(BatchConfig{DebounceWindow: cfg.Polling.DebounceWindow, SubmitGraceWindow: cfg.Polling.SubmitGraceWindow, MaxBatchWait: cfg.Polling.MaxBatchWait}),
		logger:          logger,
		now:             func() time.Time { return time.Now().UTC() },
		ignoredBranches: ignoredBranches,
		ignoredAuthors:  ignoredAuthors,
		openWorkspaces:  make(map[string]domain.ResolvedWorkspace),
		watchedMRs:      make(map[string]*watchedEntry),
		lastDiscovery:   make(map[string]time.Time),
		backoffs:        make(map[string]*hostBackoff),
	}
}

func (c *Coordinator) Run(ctx context.Context) error {
	events, err := c.harness.SubscribeEvents(ctx)
	if err != nil {
		return fmt.Errorf("subscribe harness events: %w", err)
	}

	c.Step(ctx)

	reconcileTick := time.NewTicker(c.cfg.Harness.Herdr.WorkspaceReconcile)
	defer reconcileTick.Stop()

	watchTick := time.NewTicker(c.watchTickInterval())
	defer watchTick.Stop()

	flushTick := time.NewTicker(2 * time.Second)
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
			c.syncWorkspaces(ctx)
			c.discoverMRs(ctx)
		case <-watchTick.C:
			c.pollWatchedMRs(ctx)
			c.flushReadyBatches(ctx)
		case <-flushTick.C:
			c.flushReadyBatches(ctx)
		}
	}
}

func (c *Coordinator) Step(ctx context.Context) {
	c.syncWorkspaces(ctx)
	c.discoverMRs(ctx)
	c.pollWatchedMRs(ctx)
	c.flushReadyBatches(ctx)
}

func (c *Coordinator) handleHarnessEvent(ctx context.Context, ev domain.HarnessEvent) {
	switch ev.Kind {
	case domain.EventWorkspaceChanged:
		c.syncWorkspaces(ctx)
		c.discoverMRs(ctx)
		c.pollWatchedMRs(ctx)
	case domain.EventAgentStatus:
		if ev.Status.IsReadyForInput() {
			c.flushReadyBatches(ctx)
		}
	case domain.EventAgentExited:
		c.syncWorkspaces(ctx)
		c.flushReadyBatches(ctx)
	}
}

func (c *Coordinator) syncWorkspaces(ctx context.Context) {
	rawList, err := c.harness.ListOpenWorkspaces(ctx)
	if err != nil {
		c.logger.Warn("list open workspaces failed", "harness", c.harness.Name(), "err", err)
		return
	}

	next := make(map[string]domain.ResolvedWorkspace)
	for _, ws := range rawList {
		wt, err := c.git.Inspect(ctx, ws.CWD)
		if err != nil {
			c.logger.Debug("git inspect failed", "cwd", ws.CWD, "err", err)
			continue
		}
		if wt == nil {
			continue
		}
		if c.ignoredBranches[wt.Branch] {
			continue
		}
		if !c.forge.CanHandle(wt.Remote) {
			continue
		}

		resolved := domain.ResolvedWorkspace{Workspace: ws, Worktree: *wt}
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

func (c *Coordinator) discoverMRs(ctx context.Context) {
	now := c.now()
	watchedBranches := make(map[string]bool, len(c.watchedMRs))
	for _, entry := range c.watchedMRs {
		watchedBranches[entry.branchKey] = true
	}

	for branchKey, ws := range c.openWorkspaces {
		if watchedBranches[branchKey] {
			continue
		}
		if c.isHostBackedOff(ws.Worktree.Remote.Host, now) {
			continue
		}
		if last, ok := c.lastDiscovery[branchKey]; ok && now.Sub(last) < c.cfg.Polling.MRDiscoveryInterval {
			continue
		}

		c.lastDiscovery[branchKey] = now
		mr, err := c.forge.FindOpenMR(ctx, ws.Worktree.Remote, ws.Worktree.Branch, c.cfg.Behavior.OnlyAuthoredMRs)
		if err != nil {
			c.recordHostFailure(ws.Worktree.Remote.Host, now, err)
			continue
		}
		c.recordHostSuccess(ws.Worktree.Remote.Host)
		if mr == nil {
			continue
		}

		mrKey := mr.Key.String()
		c.logger.Info("matched open workspace to MR", "mr", mrKey, "branch", mr.SourceBranch, "worktree", ws.Worktree.Root)
		c.watchedMRs[mrKey] = &watchedEntry{
			mr:        *mr,
			branchKey: branchKey,
			workspace: ws,
		}
		_ = c.store.UpsertWatchedMR(ctx, ports.WatchedMRRecord{
			MRKey:        mrKey,
			Host:         mr.Key.Host,
			ProjectPath:  mr.Key.ProjectPath,
			MRIID:        mr.Key.MRIID,
			SourceBranch: mr.SourceBranch,
			LastState:    mr.State,
			LastHeadSHA:  mr.HeadSHA,
			UpdatedAt:    now,
		})
	}
}

func (c *Coordinator) pollWatchedMRs(ctx context.Context) {
	now := c.now()
	for mrKey, entry := range c.watchedMRs {
		if c.isHostBackedOff(entry.mr.Key.Host, now) {
			continue
		}
		if entry.initialized && now.Sub(entry.lastPoll) < c.cfg.Polling.MRWatchInterval {
			continue
		}

		entry.lastPoll = now
		snap, err := c.forge.FetchReviewSnapshot(ctx, entry.mr)
		if err != nil {
			c.recordHostFailure(entry.mr.Key.Host, now, err)
			continue
		}
		c.recordHostSuccess(entry.mr.Key.Host)

		entry.mr = snap.MR
		_ = c.store.UpsertWatchedMR(ctx, ports.WatchedMRRecord{
			MRKey:        mrKey,
			Host:         snap.MR.Key.Host,
			ProjectPath:  snap.MR.Key.ProjectPath,
			MRIID:        snap.MR.Key.MRIID,
			SourceBranch: snap.MR.SourceBranch,
			LastState:    snap.MR.State,
			LastHeadSHA:  snap.MR.HeadSHA,
			UpdatedAt:    now,
		})

		if snap.MR.State != "opened" {
			c.handleMRClosed(ctx, entry, snap.MR.State)
			delete(c.watchedMRs, mrKey)
			c.batcher.Delete(mrKey)
			continue
		}

		prevStates, err := c.store.GetReviewerStates(ctx, mrKey)
		if err != nil {
			c.logger.Warn("load reviewer states failed", "mr", mrKey, "err", err)
			continue
		}
		reviewSubmitted := c.detectReviewSubmission(prevStates, snap.ReviewerStates)
		_ = c.store.UpsertReviewerStates(ctx, mrKey, snap.ReviewerStates)

		processed, err := c.store.GetProcessedNoteIDs(ctx, mrKey)
		if err != nil {
			c.logger.Warn("load processed notes failed", "mr", mrKey, "err", err)
			continue
		}
		actionable := c.filterActionableNotes(snap, processed)

		isFirstPoll := !entry.initialized
		entry.initialized = true

		if isFirstPoll && c.cfg.Behavior.OnWorkspaceOpenBacklog == "ignore_existing" {
			if len(actionable) > 0 {
				_ = c.store.MarkNotesProcessed(ctx, mrKey, actionable)
			}
			continue
		}

		c.batcher.Observe(now, mrKey, snap, actionable, reviewSubmitted, isFirstPoll && len(actionable) > 0)
	}
}

func (c *Coordinator) flushReadyBatches(ctx context.Context) {
	now := c.now()
	for _, mrKey := range c.batcher.ReadyKeys(now) {
		entry, ok := c.watchedMRs[mrKey]
		if !ok {
			c.batcher.Delete(mrKey)
			continue
		}
		if entry.heldReason == "uncertain" {
			continue
		}
		pending, ok := c.batcher.Get(mrKey)
		if !ok {
			continue
		}
		c.dispatchBatch(ctx, entry, pending)
	}
}

func (c *Coordinator) dispatchBatch(ctx context.Context, entry *watchedEntry, pending *PendingBatch) {
	mrKey := entry.mr.Key.String()

	wt, err := c.git.Inspect(ctx, entry.workspace.Worktree.Root)
	if err != nil || wt == nil || wt.Branch != entry.mr.SourceBranch {
		c.logger.Info("skipping dispatch because workspace branch changed or disappeared", "mr", mrKey, "expected_branch", entry.mr.SourceBranch)
		return
	}
	entry.workspace.Worktree = *wt

	fixer, err := c.findMatchingFixer(ctx, entry.mr.Key, wt.Root)
	if err != nil {
		c.logger.Warn("find fixer failed", "mr", mrKey, "err", err)
		return
	}

	batch := c.buildReviewBatch(entry, pending, wt, fixer != nil)
	noteIDs := c.sortedNoteIDs(pending.Notes)

	if fixer != nil {
		promptText, err := c.prompt.Render(batch)
		if err != nil {
			c.logger.Error("render follow-up prompt failed", "mr", mrKey, "err", err)
			return
		}
		err = c.harness.SendMessage(ctx, fixer.ID, promptText)
		if err == nil {
			entry.heldReason = ""
			c.recordDeliverySuccess(ctx, entry, fixer.ID, pending.Notes, noteIDs, "sent", false)
			return
		}
		if errors.Is(err, ports.ErrAgentBusy) {
			c.logger.Debug("fixer is busy; keeping review queued", "mr", mrKey, "agent", fixer.ID)
			return
		}
		if errors.Is(err, ports.ErrAgentBlocked) {
			c.holdAndNotify(ctx, entry, "blocked", "MR Fixer Blocked", fmt.Sprintf("Fixer %s for MR !%d is waiting for user input.", fixer.ID, entry.mr.Key.MRIID))
			return
		}
		if errors.Is(err, ports.ErrDeliveryUncertain) {
			_ = c.store.RecordDispatch(ctx, ports.DispatchRecord{MRKey: mrKey, AgentID: fixer.ID, NoteIDs: noteIDs, Status: "uncertain", ErrorText: err.Error()})
			c.holdAndNotify(ctx, entry, "uncertain", "MR Fixer Delivery Uncertain", fmt.Sprintf("Check fixer %s for MR !%d: %v", fixer.ID, entry.mr.Key.MRIID, err))
			return
		}
		if !errors.Is(err, ports.ErrAgentGone) {
			c.logger.Warn("send to fixer failed", "mr", mrKey, "agent", fixer.ID, "err", err)
			return
		}
	}

	if wt.Dirty {
		if c.cfg.Behavior.RequireCleanTreeOnSpawn {
			c.holdAndNotify(ctx, entry, "dirty_tree", "MR Fixer Waiting for Clean Worktree", fmt.Sprintf("MR !%d (%s) has a review ready, but %s has uncommitted changes.", entry.mr.Key.MRIID, entry.mr.SourceBranch, wt.Root))
			return
		}
		batch.DirtyBeforeSpawn = true
	}

	batch.IsFollowUp = false
	promptText, err := c.prompt.Render(batch)
	if err != nil {
		c.logger.Error("render initial prompt failed", "mr", mrKey, "err", err)
		return
	}

	req := domain.SpawnRequest{
		Key:         entry.mr.Key,
		Name:        fmt.Sprintf("mr-fix-%d", entry.mr.Key.MRIID),
		CWD:         wt.Root,
		WorkspaceID: entry.workspace.Workspace.WorkspaceID,
		Template:    c.cfg.Harness.Herdr.Template,
		InitialMsg:  promptText,
		Labels: map[string]string{
			"mr.project": entry.mr.Key.ProjectPath,
			"mr.iid":     strconv.Itoa(entry.mr.Key.MRIID),
			"mr.branch":  entry.mr.SourceBranch,
			"mr.state":   entry.mr.State,
		},
	}

	sess, err := c.harness.SpawnFixer(ctx, req)
	if err != nil {
		agentID := ""
		if sess != nil {
			agentID = sess.ID
			now := c.now()
			_ = c.store.UpsertWatchedMR(ctx, ports.WatchedMRRecord{
				MRKey:          mrKey,
				Host:           entry.mr.Key.Host,
				ProjectPath:    entry.mr.Key.ProjectPath,
				MRIID:          entry.mr.Key.MRIID,
				SourceBranch:   entry.mr.SourceBranch,
				LastState:      entry.mr.State,
				LastHeadSHA:    entry.mr.HeadSHA,
				FixerAgentID:   agentID,
				FixerSpawnedAt: &now,
				UpdatedAt:      now,
			})
		}
		if errors.Is(err, ports.ErrDeliveryUncertain) {
			_ = c.store.RecordDispatch(ctx, ports.DispatchRecord{MRKey: mrKey, AgentID: agentID, NoteIDs: noteIDs, Status: "uncertain", ErrorText: err.Error()})
			c.holdAndNotify(ctx, entry, "uncertain", "MR Fixer Needs Attention", fmt.Sprintf("Spawned fixer %s for MR !%d, but initial message was not confirmed sent.", agentID, entry.mr.Key.MRIID))
			return
		}
		c.logger.Warn("spawn fixer failed", "mr", mrKey, "err", err)
		return
	}

	entry.heldReason = ""
	c.recordDeliverySuccess(ctx, entry, sess.ID, pending.Notes, noteIDs, "spawned", true)
}

func (c *Coordinator) recordDeliverySuccess(
	ctx context.Context,
	entry *watchedEntry,
	agentID string,
	notes map[string]string,
	noteIDs []string,
	status string,
	spawned bool,
) {
	mrKey := entry.mr.Key.String()
	now := c.now()
	if err := c.store.MarkNotesProcessed(ctx, mrKey, notes); err != nil {
		c.logger.Error("mark notes processed failed", "mr", mrKey, "err", err)
	}
	rec := ports.WatchedMRRecord{
		MRKey:        mrKey,
		Host:         entry.mr.Key.Host,
		ProjectPath:  entry.mr.Key.ProjectPath,
		MRIID:        entry.mr.Key.MRIID,
		SourceBranch: entry.mr.SourceBranch,
		LastState:    entry.mr.State,
		LastHeadSHA:  entry.mr.HeadSHA,
		FixerAgentID: agentID,
		UpdatedAt:    now,
	}
	if spawned {
		rec.FixerSpawnedAt = &now
	}
	_ = c.store.UpsertWatchedMR(ctx, rec)
	_ = c.store.RecordDispatch(ctx, ports.DispatchRecord{
		MRKey:     mrKey,
		AgentID:   agentID,
		NoteIDs:   noteIDs,
		Status:    status,
		CreatedAt: now,
	})
	c.batcher.Delete(mrKey)
	c.logger.Info("dispatched review batch", "mr", mrKey, "agent", agentID, "status", status, "notes", len(noteIDs))
}

func (c *Coordinator) findMatchingFixer(ctx context.Context, key domain.FixerKey, worktreeRoot string) (*domain.AgentSession, error) {
	sess, err := c.harness.FindFixer(ctx, key)
	if err != nil || sess == nil || !sess.Alive {
		return nil, err
	}
	if sess.CWD != "" && worktreeRoot != "" {
		if !c.isSameOrSubpath(worktreeRoot, sess.CWD) {
			return nil, nil
		}
	}
	return sess, nil
}

func (c *Coordinator) isSameOrSubpath(root string, candidate string) bool {
	cleanRoot := filepath.Clean(root)
	cleanCand := filepath.Clean(candidate)
	if cleanRoot == cleanCand {
		return true
	}
	rel, err := filepath.Rel(cleanRoot, cleanCand)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (c *Coordinator) buildReviewBatch(entry *watchedEntry, pending *PendingBatch, wt *domain.GitWorktree, isFollowUp bool) domain.ReviewBatch {
	affectedDiscs := make(map[string]bool, len(pending.Notes))
	newNoteIDs := make(map[string]bool, len(pending.Notes))
	for noteID, discID := range pending.Notes {
		newNoteIDs[noteID] = true
		affectedDiscs[discID] = true
	}

	var discs []domain.Discussion
	if pending.Snapshot != nil {
		for _, d := range pending.Snapshot.Discussions {
			if affectedDiscs[d.ID] {
				discs = append(discs, d)
			}
		}
	}

	var states map[string]string
	if pending.Snapshot != nil {
		states = pending.Snapshot.ReviewerStates
	}

	return domain.ReviewBatch{
		MR:             entry.mr,
		Worktree:       *wt,
		WorkspaceID:    entry.workspace.Workspace.WorkspaceID,
		Discussions:    discs,
		NewNoteIDs:     newNoteIDs,
		ReviewerStates: states,
		TriggerReason:  pending.TriggerReason,
		IsFollowUp:     isFollowUp,
	}
}

func (c *Coordinator) filterActionableNotes(snap *domain.ReviewSnapshot, processed map[string]bool) map[string]string {
	out := make(map[string]string)
	for _, disc := range snap.Discussions {
		if c.cfg.Forge.GitLab.IgnoreResolvedDiscussions && disc.Resolved {
			continue
		}
		for _, note := range disc.Notes {
			if note.System {
				continue
			}
			if processed[note.ID] {
				continue
			}
			if snap.CurrentUser != "" && strings.EqualFold(note.Author, snap.CurrentUser) {
				continue
			}
			if c.ignoredAuthors[strings.ToLower(note.Author)] {
				continue
			}
			out[note.ID] = disc.ID
		}
	}
	return out
}

func (c *Coordinator) detectReviewSubmission(prev map[string]string, curr map[string]string) bool {
	for user, state := range curr {
		upper := strings.ToUpper(state)
		if upper != "REQUESTED_CHANGES" && upper != "REVIEWED" {
			continue
		}
		if strings.ToUpper(prev[user]) != upper {
			return true
		}
	}
	return false
}

func (c *Coordinator) handleMRClosed(ctx context.Context, entry *watchedEntry, state string) {
	c.logger.Info("MR is no longer open; stopping watch", "mr", entry.mr.Key.String(), "state", state)
	fixer, err := c.harness.FindFixer(ctx, entry.mr.Key)
	if err == nil && fixer != nil && fixer.Alive {
		_ = c.harness.UpdateLabels(ctx, fixer.ID, map[string]string{"mr.state": state})
	}
}

func (c *Coordinator) holdAndNotify(ctx context.Context, entry *watchedEntry, reason string, title string, body string) {
	if entry.heldReason == reason {
		return
	}
	entry.heldReason = reason
	c.logger.Warn(title, "mr", entry.mr.Key.String(), "reason", reason, "detail", body)
	if c.notifier != nil {
		_ = c.notifier.Notify(ctx, title, body)
	}
}

func (c *Coordinator) isHostBackedOff(host string, now time.Time) bool {
	b, ok := c.backoffs[host]
	return ok && now.Before(b.retryAt)
}

func (c *Coordinator) recordHostFailure(host string, now time.Time, err error) {
	b, ok := c.backoffs[host]
	if !ok {
		b = &hostBackoff{}
		c.backoffs[host] = b
	}
	b.failures++
	delay := min(time.Duration(1<<min(b.failures-1, 5))*10*time.Second, 5*time.Minute)
	b.retryAt = now.Add(delay)
	if b.lastError != err.Error() || b.failures == 1 {
		c.logger.Warn("forge request failed; backing off host", "host", host, "retry_in", delay, "err", err)
		b.lastError = err.Error()
	}
}

func (c *Coordinator) recordHostSuccess(host string) {
	if b, ok := c.backoffs[host]; ok && b.failures > 0 {
		c.logger.Info("forge host connectivity restored", "host", host)
	}
	delete(c.backoffs, host)
}

func (c *Coordinator) sortedNoteIDs(notes map[string]string) []string {
	ids := make([]string, 0, len(notes))
	for id := range notes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (c *Coordinator) watchTickInterval() time.Duration {
	if c.cfg.Polling.MRWatchInterval < 5*time.Second {
		return c.cfg.Polling.MRWatchInterval
	}
	return 5 * time.Second
}
