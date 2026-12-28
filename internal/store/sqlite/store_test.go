package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/ports"
)

func TestStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Millisecond)
	rec := ports.WatchedMRRecord{
		MRKey:          "gitlab:gitlab.example.com/org/repo#42",
		Host:           "gitlab.example.com",
		ProjectPath:    "org/repo",
		MRIID:          42,
		SourceBranch:   "feat-test",
		LastState:      "opened",
		LastHeadSHA:    "abc123",
		FixerAgentID:   "t99",
		FixerSpawnedAt: &now,
		UpdatedAt:      now,
	}
	if err := st.UpsertWatchedMR(ctx, rec); err != nil {
		t.Fatalf("upsert watched mr: %v", err)
	}

	got, err := st.GetWatchedMR(ctx, rec.MRKey)
	if err != nil {
		t.Fatalf("get watched mr: %v", err)
	}
	if got == nil || got.FixerAgentID != "t99" || got.MRIID != 42 {
		t.Fatalf("unexpected record: %+v", got)
	}

	if err := st.MarkNotesProcessed(ctx, rec.MRKey, map[string]string{"n1": "d1", "n2": "d1"}); err != nil {
		t.Fatalf("mark notes processed: %v", err)
	}
	processed, err := st.GetProcessedNoteIDs(ctx, rec.MRKey)
	if err != nil {
		t.Fatalf("get processed notes: %v", err)
	}
	if !processed["n1"] || !processed["n2"] || len(processed) != 2 {
		t.Fatalf("unexpected processed notes: %+v", processed)
	}

	if err := st.UpsertReviewerStates(ctx, rec.MRKey, map[string]string{"alice": "REQUESTED_CHANGES"}); err != nil {
		t.Fatalf("upsert reviewer states: %v", err)
	}
	states, err := st.GetReviewerStates(ctx, rec.MRKey)
	if err != nil {
		t.Fatalf("get reviewer states: %v", err)
	}
	if states["alice"] != "REQUESTED_CHANGES" {
		t.Fatalf("unexpected reviewer states: %+v", states)
	}

	if err := st.RecordDispatch(ctx, ports.DispatchRecord{
		MRKey:   rec.MRKey,
		AgentID: "t99",
		NoteIDs: []string{"n1", "n2"},
		Status:  "sent",
	}); err != nil {
		t.Fatalf("record dispatch: %v", err)
	}
	dispatches, err := st.ListRecentDispatches(ctx, 5)
	if err != nil {
		t.Fatalf("list dispatches: %v", err)
	}
	if len(dispatches) != 1 || len(dispatches[0].NoteIDs) != 2 {
		t.Fatalf("unexpected dispatches: %+v", dispatches)
	}
}
