package engine

import (
	"fmt"
	"testing"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

func TestBatcherDoesNotResetDebounceForRepeatedSameNotes(t *testing.T) {
	b := NewReviewBatcher(BatchConfig{
		DebounceWindow:    60 * time.Second,
		SubmitGraceWindow: 10 * time.Second,
		MaxBatchWait:      5 * time.Minute,
	})
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	snap := &domain.ReviewSnapshot{}

	b.Observe(t0, "mr1", snap, map[string]string{"n1": "d1"}, false, false)
	b.Observe(t0.Add(30*time.Second), "mr1", snap, map[string]string{"n1": "d1"}, false, false)
	if len(b.Ready(t0.Add(59*time.Second))) != 0 {
		t.Fatal("expected not ready at 59s")
	}
	ready := b.Ready(t0.Add(60 * time.Second))
	if len(ready) != 1 || ready[0].Batch.MRKey != "mr1" {
		t.Fatalf("expected mr1 ready at 60s even with repeated polls, got %v", ready)
	}
}

func TestBatcherSlidesWindowOnNewCommentAndCapsAtMaxWait(t *testing.T) {
	b := NewReviewBatcher(BatchConfig{
		DebounceWindow:    60 * time.Second,
		SubmitGraceWindow: 10 * time.Second,
		MaxBatchWait:      100 * time.Second,
	})
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	snap := &domain.ReviewSnapshot{}

	b.Observe(t0, "mr1", snap, map[string]string{"n1": "d1"}, false, false)
	b.Observe(t0.Add(50*time.Second), "mr1", snap, map[string]string{"n1": "d1", "n2": "d1"}, false, false)
	if len(b.Ready(t0.Add(90*time.Second))) != 0 {
		t.Fatal("expected sliding debounce to delay flush past 90s")
	}
	ready := b.Ready(t0.Add(100 * time.Second))
	if len(ready) != 1 {
		t.Fatalf("expected max_batch_wait to flush at 100s, got %v", ready)
	}
}

func TestBatcherFastFlushesOnReviewSubmission(t *testing.T) {
	b := NewReviewBatcher(BatchConfig{
		DebounceWindow:    90 * time.Second,
		SubmitGraceWindow: 15 * time.Second,
		MaxBatchWait:      5 * time.Minute,
	})
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	snap := &domain.ReviewSnapshot{}

	b.Observe(t0, "mr1", snap, map[string]string{"n1": "d1"}, true, false)
	if len(b.Ready(t0.Add(10*time.Second))) != 0 {
		t.Fatal("expected grace window to hold until 15s")
	}
	ready := b.Ready(t0.Add(15 * time.Second))
	if len(ready) != 1 || ready[0].Batch.MRKey != "mr1" {
		t.Fatalf("expected fast-flush at 15s, got %v", ready)
	}
}

func TestBatcherReportsReasonWithoutMutatingBatch(t *testing.T) {
	b := NewReviewBatcher(BatchConfig{
		DebounceWindow:    60 * time.Second,
		SubmitGraceWindow: 10 * time.Second,
		MaxBatchWait:      90 * time.Second,
	})
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	snap := &domain.ReviewSnapshot{}

	b.Observe(t0, "backlog", snap, map[string]string{"n1": "d1"}, false, true)
	b.Observe(t0, "slow", snap, map[string]string{"n1": "d1"}, false, false)
	for i := 1; i <= 8; i++ {
		b.Observe(t0.Add(time.Duration(i)*10*time.Second), "slow", snap, map[string]string{fmt.Sprintf("n%d", i+1): "d1"}, false, false)
	}

	ready := b.Ready(t0.Add(90 * time.Second))
	reasons := map[string]string{}
	for _, r := range ready {
		reasons[r.Batch.MRKey] = r.Reason
	}
	if reasons["backlog"] != reasonBacklog || reasons["slow"] != reasonMaxWait {
		t.Fatalf("unexpected reasons %v", reasons)
	}
}
