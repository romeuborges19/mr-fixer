package engine

import (
	"maps"
	"sort"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

const (
	reasonBacklog         = "workspace_open_backlog"
	reasonReviewSubmitted = "review_submitted"
	reasonDebounce        = "debounce_elapsed"
	reasonMaxWait         = "max_batch_wait"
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
	Backlog         bool
	Notes           map[string]string
	Snapshot        *domain.ReviewSnapshot
}

type ReadyBatch struct {
	Batch  *PendingBatch
	Reason string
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
	backlog bool,
) {
	existing, exists := b.pending[mrKey]
	if !exists {
		if len(actionableNotes) == 0 {
			return
		}
		b.pending[mrKey] = &PendingBatch{
			MRKey:           mrKey,
			FirstSeen:       now,
			LastSeen:        now,
			ReviewSubmitted: reviewSubmitted,
			Backlog:         backlog,
			Notes:           maps.Clone(actionableNotes),
			Snapshot:        snap,
		}
		return
	}

	for noteID, discID := range actionableNotes {
		if _, seen := existing.Notes[noteID]; !seen {
			existing.Notes[noteID] = discID
			existing.LastSeen = now
		}
	}
	existing.ReviewSubmitted = existing.ReviewSubmitted || reviewSubmitted
	existing.Snapshot = snap
}

func (b *ReviewBatcher) Ready(now time.Time) []ReadyBatch {
	var ready []ReadyBatch
	for _, batch := range b.pending {
		if reason, ok := b.flushReason(now, batch); ok {
			ready = append(ready, ReadyBatch{Batch: batch, Reason: reason})
		}
	}
	sort.Slice(ready, func(i, j int) bool { return ready[i].Batch.MRKey < ready[j].Batch.MRKey })
	return ready
}

func (b *ReviewBatcher) flushReason(now time.Time, batch *PendingBatch) (string, bool) {
	if len(batch.Notes) == 0 {
		return "", false
	}
	quiet := now.Sub(batch.LastSeen)
	switch {
	case batch.Backlog && quiet >= b.cfg.SubmitGraceWindow:
		return reasonBacklog, true
	case batch.ReviewSubmitted && quiet >= b.cfg.SubmitGraceWindow:
		return reasonReviewSubmitted, true
	case quiet >= b.cfg.DebounceWindow:
		return reasonDebounce, true
	case now.Sub(batch.FirstSeen) >= b.cfg.MaxBatchWait:
		return reasonMaxWait, true
	}
	return "", false
}

func (b *ReviewBatcher) Delete(mrKey string) {
	delete(b.pending, mrKey)
}
