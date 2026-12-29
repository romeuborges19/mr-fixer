package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

const (
	statusSent             = "sent"
	statusSpawned          = "spawned"
	statusSpawnUndelivered = "spawn_undelivered"
	statusUncertain        = "uncertain"

	busyNotifyAfter = 30 * time.Minute
)

var errFixerElsewhere = errors.New("fixer runs outside the worktree")

type delivery struct {
	agentID   string
	status    string
	errText   string
	spawned   bool
	unbriefed bool
}

func (c *Coordinator) flushReadyBatches(ctx context.Context) {
	for _, ready := range c.batcher.Ready(c.now()) {
		entry, ok := c.watchedMRs[ready.Batch.MRKey]
		if !ok {
			c.batcher.Delete(ready.Batch.MRKey)
			continue
		}
		c.dispatchBatch(ctx, entry, ready)
	}
}

func (c *Coordinator) dispatchBatch(ctx context.Context, entry *watchedEntry, ready ReadyBatch) {
	mrKey := entry.mr.Key.String()
	wt, err := c.git.Inspect(ctx, entry.workspace.Worktree.Root)
	if err != nil {
		c.logger.Debug("inspect worktree before dispatch failed; retrying", "mr", mrKey, "err", err)
		return
	}
	if wt == nil || wt.Branch != entry.mr.SourceBranch {
		c.logger.Debug("skipping dispatch because workspace branch changed or disappeared", "mr", mrKey, "expected_branch", entry.mr.SourceBranch)
		return
	}
	entry.workspace.Worktree = *wt

	batch := c.buildReviewBatch(entry, ready, wt)
	if len(batch.Discussions) == 0 {
		c.dropVanishedNotes(ctx, mrKey, entry, ready.Batch)
		return
	}

	fixer, err := c.findMatchingFixer(ctx, entry.mr.Key, wt.Root)
	if errors.Is(err, errFixerElsewhere) {
		c.holdAndNotify(ctx, entry, "fixer_elsewhere", "MR Fixer Runs Elsewhere",
			fmt.Sprintf("Fixer %s for MR !%d runs in %s, outside %s. Close it so mr-fixer can start a new one.", fixer.ID, entry.mr.Key.MRIID, fixer.CWD, wt.Root))
		return
	}
	if err != nil {
		c.logger.Warn("find fixer failed", "mr", mrKey, "err", err)
		return
	}
	if fixer != nil && c.sendToFixer(ctx, entry, ready.Batch, batch, fixer) {
		return
	}
	c.spawnFixer(ctx, entry, ready.Batch, batch, wt)
}

func (c *Coordinator) sendToFixer(ctx context.Context, entry *watchedEntry, pending *PendingBatch, batch domain.ReviewBatch, fixer *domain.AgentSession) bool {
	mrKey := entry.mr.Key.String()
	batch.IsFollowUp = c.hasDeliveredTo(ctx, mrKey, fixer.ID)
	promptText, err := c.prompt.Render(batch)
	if err != nil {
		c.logger.Error("render prompt failed", "mr", mrKey, "err", err)
		return true
	}

	err = c.harness.SendMessage(ctx, fixer.ID, promptText)
	switch {
	case err == nil:
		c.recordDelivery(ctx, entry, pending, delivery{agentID: fixer.ID, status: statusSent})
	case errors.Is(err, ports.ErrAgentBusy):
		if waited := c.now().Sub(pending.FirstSeen); waited >= busyNotifyAfter {
			c.holdAndNotify(ctx, entry, "busy_too_long", "MR Fixer Still Busy",
				fmt.Sprintf("A review of MR !%d has waited %s for fixer %s: %v", entry.mr.Key.MRIID, waited.Round(time.Minute), fixer.ID, err))
			return true
		}
		if entry.heldReason == "blocked" {
			entry.heldReason = ""
		}
		c.logger.Debug("fixer is busy; keeping review queued", "mr", mrKey, "agent", fixer.ID)
	case errors.Is(err, ports.ErrAgentBlocked):
		c.holdAndNotify(ctx, entry, "blocked", "MR Fixer Needs Attention",
			fmt.Sprintf("Fixer %s for MR !%d cannot take the review: %v", fixer.ID, entry.mr.Key.MRIID, err))
	case errors.Is(err, ports.ErrDeliveryUncertain):
		c.recordUncertain(ctx, entry, pending, fixer.ID, false, err)
	case errors.Is(err, ports.ErrAgentGone):
		return false
	default:
		c.holdAndNotify(ctx, entry, "send_failed", "MR Fixer Send Failed",
			fmt.Sprintf("Could not send the review of MR !%d to fixer %s; retrying: %v", entry.mr.Key.MRIID, fixer.ID, err))
	}
	return true
}

func (c *Coordinator) spawnFixer(ctx context.Context, entry *watchedEntry, pending *PendingBatch, batch domain.ReviewBatch, wt *domain.GitWorktree) {
	mrKey := entry.mr.Key.String()
	if wt.Dirty {
		if c.cfg.RequireCleanTreeOnSpawn {
			c.holdAndNotify(ctx, entry, "dirty_tree", "MR Fixer Waiting for Clean Worktree",
				fmt.Sprintf("MR !%d (%s) has a review ready, but %s has uncommitted changes.", entry.mr.Key.MRIID, entry.mr.SourceBranch, wt.Root))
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

	sess, err := c.harness.SpawnFixer(ctx, domain.SpawnRequest{
		Key:         entry.mr.Key,
		CWD:         wt.Root,
		WorkspaceID: entry.workspace.Workspace.WorkspaceID,
		InitialMsg:  promptText,
		Labels: map[string]string{
			"mr.project": entry.mr.Key.ProjectPath,
			"mr.iid":     strconv.Itoa(entry.mr.Key.MRIID),
			"mr.branch":  entry.mr.SourceBranch,
			"mr.state":   entry.mr.State,
		},
	})
	switch {
	case err == nil:
		c.recordDelivery(ctx, entry, pending, delivery{agentID: sess.ID, status: statusSpawned, spawned: true})
	case errors.Is(err, ports.ErrNotDelivered) && sess != nil:
		now := c.now()
		c.logger.Warn("fixer spawned but its first message was not delivered; resending when it is idle", "mr", mrKey, "agent", sess.ID, "err", err)
		c.saveWatchedMR(ctx, entry.mr, "", &now)
		c.recordDispatch(ctx, ports.DispatchRecord{MRKey: mrKey, AgentID: sess.ID, NoteIDs: c.sortedNoteIDs(pending.Notes), Status: statusSpawnUndelivered, ErrorText: err.Error(), CreatedAt: now})
	case errors.Is(err, ports.ErrDeliveryUncertain):
		agentID := ""
		if sess != nil {
			agentID = sess.ID
		}
		c.recordUncertain(ctx, entry, pending, agentID, true, err)
	default:
		c.holdAndNotify(ctx, entry, "spawn_failed", "MR Fixer Spawn Failed",
			fmt.Sprintf("Could not start a fixer for MR !%d; retrying: %v", entry.mr.Key.MRIID, err))
	}
}

func (c *Coordinator) recordUncertain(ctx context.Context, entry *watchedEntry, pending *PendingBatch, agentID string, spawned bool, err error) {
	c.recordDelivery(ctx, entry, pending, delivery{agentID: agentID, status: statusUncertain, errText: err.Error(), spawned: spawned, unbriefed: spawned})
	c.notify(ctx, "MR Fixer Delivery Uncertain",
		fmt.Sprintf("The review of MR !%d (%d comments) may not have reached fixer %s: %v. The comments are marked handled; check the fixer and resend if needed.", entry.mr.Key.MRIID, len(pending.Notes), agentID, err))
}

func (c *Coordinator) recordDelivery(ctx context.Context, entry *watchedEntry, pending *PendingBatch, d delivery) {
	mrKey := entry.mr.Key.String()
	now := c.now()
	if err := c.store.MarkNotesProcessed(ctx, mrKey, pending.Notes); err != nil {
		c.logger.Error("mark notes processed failed; retrying on next poll", "mr", mrKey, "err", err)
		if entry.unpersisted == nil {
			entry.unpersisted = make(map[string]string, len(pending.Notes))
		}
		maps.Copy(entry.unpersisted, pending.Notes)
	}
	var spawnedAt *time.Time
	if d.spawned {
		spawnedAt = &now
	}
	briefedAgent := d.agentID
	if d.unbriefed {
		briefedAgent = ""
	}
	c.saveWatchedMR(ctx, entry.mr, briefedAgent, spawnedAt)
	noteIDs := c.sortedNoteIDs(pending.Notes)
	c.recordDispatch(ctx, ports.DispatchRecord{MRKey: mrKey, AgentID: d.agentID, NoteIDs: noteIDs, Status: d.status, ErrorText: d.errText, CreatedAt: now})
	c.batcher.Delete(mrKey)
	entry.heldReason = ""
	c.logger.Info("dispatched review batch", "mr", mrKey, "agent", d.agentID, "status", d.status, "notes", len(noteIDs))
}

func (c *Coordinator) dropVanishedNotes(ctx context.Context, mrKey string, entry *watchedEntry, pending *PendingBatch) {
	c.logger.Info("pending review comments vanished or were resolved; dropping batch", "mr", mrKey, "notes", len(pending.Notes))
	if err := c.store.MarkNotesProcessed(ctx, mrKey, pending.Notes); err != nil {
		c.logger.Warn("mark vanished notes processed failed", "mr", mrKey, "err", err)
	}
	c.batcher.Delete(mrKey)
	entry.heldReason = ""
}

func (c *Coordinator) hasDeliveredTo(ctx context.Context, mrKey string, agentID string) bool {
	rec, err := c.store.GetWatchedMR(ctx, mrKey)
	if err != nil {
		c.logger.Warn("load watched MR failed; assuming follow-up", "mr", mrKey, "err", err)
		return true
	}
	return rec != nil && rec.FixerAgentID == agentID
}

func (c *Coordinator) findMatchingFixer(ctx context.Context, key domain.FixerKey, worktreeRoot string) (*domain.AgentSession, error) {
	sess, err := c.harness.FindFixer(ctx, key)
	if err != nil || sess == nil || !sess.Alive {
		return nil, err
	}
	if sess.CWD != "" && worktreeRoot != "" && !c.isSameOrSubpath(worktreeRoot, sess.CWD) {
		return sess, errFixerElsewhere
	}
	return sess, nil
}

func (c *Coordinator) isSameOrSubpath(root string, candidate string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(candidate))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (c *Coordinator) buildReviewBatch(entry *watchedEntry, ready ReadyBatch, wt *domain.GitWorktree) domain.ReviewBatch {
	pending := ready.Batch
	affectedDiscs := make(map[string]bool, len(pending.Notes))
	newNoteIDs := make(map[string]bool, len(pending.Notes))
	for noteID, discID := range pending.Notes {
		newNoteIDs[noteID] = true
		affectedDiscs[discID] = true
	}

	var discs []domain.Discussion
	var states map[string]domain.ReviewState
	if pending.Snapshot != nil {
		states = pending.Snapshot.ReviewerStates
		for _, d := range pending.Snapshot.Discussions {
			if affectedDiscs[d.ID] && !(c.cfg.IgnoreResolvedDiscussions && d.Resolved) {
				discs = append(discs, d)
			}
		}
	}

	return domain.ReviewBatch{
		MR:             entry.mr,
		Worktree:       *wt,
		Discussions:    discs,
		NewNoteIDs:     newNoteIDs,
		ReviewerStates: states,
		TriggerReason:  ready.Reason,
	}
}
