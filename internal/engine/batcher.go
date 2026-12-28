package engine

import (
	"sort"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

type BatchConfig struct {
	DebounceWindow    time.Duration
	SubmitGraceWindow time.Duration
	MaxBatchWait      time.Duration
}

type PendingBatch struct {
	MRKey           string
	FirstSeen       time.Time
	LastSeen        time.Time
	ReviewSubmitted bool
	Notes           map[string]string
	Snapshot        *domain.ReviewSnapshot
	TriggerReason   string
}

type ReviewBatcher struct {
	cfg     BatchConfig
	pending map[string]*PendingBatch
}

func NewReviewBatcher(cfg BatchConfig) *ReviewBatcher {
	return &ReviewBatcher{
		cfg:     cfg,
		pending: make(map[string]*PendingBatch),
	}
}

func (b *ReviewBatcher) Observe(
	now time.Time,
	mrKey string,
	snap *domain.ReviewSnapshot,
	actionableNotes map[string]string,
	reviewSubmitted bool,
	isBacklog bool,
) {
	existing, exists := b.pending[mrKey]

	if len(actionableNotes) == 0 {
		if exists && reviewSubmitted {
			existing.ReviewSubmitted = true
			existing.Snapshot = snap
			if existing.TriggerReason == "" {
				existing.TriggerReason = "review_submitted"
			}
		}
		return
	}

	if !exists {
		notesCopy := make(map[string]string, len(actionableNotes))
		for k, v := range actionableNotes {
			notesCopy[k] = v
		}
		reason := "debounce_elapsed"
		fastFlush := reviewSubmitted
		if isBacklog {
			reason = "workspace_open_backlog"
			fastFlush = true
		} else if reviewSubmitted {
			reason = "review_submitted"
		}
		b.pending[mrKey] = &PendingBatch{
			MRKey:           mrKey,
			FirstSeen:       now,
			LastSeen:        now,
			ReviewSubmitted: fastFlush,
			Notes:           notesCopy,
			Snapshot:        snap,
			TriggerReason:   reason,
		}
		return
	}

	addedNew := false
	for noteID, discID := range actionableNotes {
		if _, seen := existing.Notes[noteID]; !seen {
			existing.Notes[noteID] = discID
			addedNew = true
		}
	}
	if addedNew {
		existing.LastSeen = now
	}
	if reviewSubmitted {
		existing.ReviewSubmitted = true
		existing.TriggerReason = "review_submitted"
	}
	existing.Snapshot = snap
}

func (b *ReviewBatcher) ReadyKeys(now time.Time) []string {
	var ready []string
	for mrKey, batch := range b.pending {
		if b.isReady(now, batch) {
			ready = append(ready, mrKey)
		}
	}
	sort.Strings(ready)
	return ready
}

func (b *ReviewBatcher) isReady(now time.Time, batch *PendingBatch) bool {
	if len(batch.Notes) == 0 {
		return false
	}
	if batch.ReviewSubmitted && now.Sub(batch.LastSeen) >= b.cfg.SubmitGraceWindow {
		return true
	}
	if now.Sub(batch.LastSeen) >= b.cfg.DebounceWindow {
		return true
	}
	if now.Sub(batch.FirstSeen) >= b.cfg.MaxBatchWait {
		batch.TriggerReason = "max_batch_wait"
		return true
	}
	return false
}

func (b *ReviewBatcher) Get(mrKey string) (*PendingBatch, bool) {
	batch, ok := b.pending[mrKey]
	return batch, ok
}

func (b *ReviewBatcher) Delete(mrKey string) {
	delete(b.pending, mrKey)
}

func (b *ReviewBatcher) PendingCount() int {
	return len(b.pending)
}
