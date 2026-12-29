package sqlite

import (
	"context"
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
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

	if err := st.ReplaceReviewerStates(ctx, rec.MRKey, map[string]domain.ReviewState{"alice": domain.ReviewStateRequestedChanges}); err != nil {
		t.Fatalf("replace reviewer states: %v", err)
	}
	states, err := st.GetReviewerStates(ctx, rec.MRKey)
	if err != nil {
		t.Fatalf("get reviewer states: %v", err)
	}
	if states["alice"] != domain.ReviewStateRequestedChanges {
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

func TestPragmasApplyToEveryConnection(t *testing.T) {
	cases := map[string]string{
		filepath.Join(t.TempDir(), "odd ?#% name.db"): "wal",
		":memory:": "memory",
	}
	for path, wantMode := range cases {
		st, err := Open(path)
		if err != nil {
			t.Fatalf("open %q: %v", path, err)
		}
		st.db.SetMaxIdleConns(0)

		var timeout int
		if err := st.db.QueryRow("PRAGMA busy_timeout;").Scan(&timeout); err != nil {
			t.Fatal(err)
		}
		var mode string
		if err := st.db.QueryRow("PRAGMA journal_mode;").Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if timeout != 5000 || mode != wantMode {
			t.Fatalf("%q: busy_timeout=%d journal_mode=%s", path, timeout, mode)
		}
		if path != ":memory:" {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("database not created at %q: %v", path, err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrateUnversionedDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	legacySchema, err := migrationFiles.ReadFile("migrations/00001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(legacySchema)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO processed_notes VALUES ('k', 'n1', 'd1', 'now');`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		st, err := Open(path)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		var version int
		if err := st.db.QueryRow("SELECT MAX(version_id) FROM goose_db_version;").Scan(&version); err != nil {
			t.Fatal(err)
		}
		if version != 1 {
			t.Fatalf("goose version = %d", version)
		}
		processed, err := st.GetProcessedNoteIDs(ctx, "k")
		if err != nil || !processed["n1"] {
			t.Fatalf("lost data: %v %v", processed, err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReplaceReviewerStates(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	steps := []map[string]domain.ReviewState{
		{"alice": domain.ReviewStateApproved, "bob": domain.ReviewStateReviewed},
		{"bob": domain.ReviewStateApproved},
		{},
	}
	for _, want := range steps {
		if err := st.ReplaceReviewerStates(ctx, "k", want); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetReviewerStates(ctx, "k")
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestPruneClosedMRs(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cutoff := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	records := []ports.WatchedMRRecord{
		{MRKey: "old-merged", LastState: "merged", UpdatedAt: cutoff.Add(-time.Hour)},
		{MRKey: "old-open", LastState: domain.MRStateOpened, UpdatedAt: cutoff.Add(-time.Hour)},
		{MRKey: "new-merged", LastState: "merged", UpdatedAt: cutoff.Add(500 * time.Millisecond)},
	}
	for _, rec := range records {
		if err := st.UpsertWatchedMR(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkNotesProcessed(ctx, rec.MRKey, map[string]string{"n": "d"}); err != nil {
			t.Fatal(err)
		}
		if err := st.ReplaceReviewerStates(ctx, rec.MRKey, map[string]domain.ReviewState{"a": domain.ReviewStateApproved}); err != nil {
			t.Fatal(err)
		}
		if err := st.RecordDispatch(ctx, ports.DispatchRecord{MRKey: rec.MRKey}); err != nil {
			t.Fatal(err)
		}
	}

	n, err := st.PruneClosedMRs(ctx, cutoff)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, err %v", n, err)
	}
	for _, table := range []string{"watched_mrs", "processed_notes", "reviewer_states", "dispatch_log"} {
		var total, pruned int
		q := "SELECT COUNT(*), COALESCE(SUM(mr_key = 'old-merged'), 0) FROM " + table
		if err := st.db.QueryRow(q).Scan(&total, &pruned); err != nil {
			t.Fatal(err)
		}
		if total != 2 || pruned != 0 {
			t.Fatalf("%s: total=%d pruned=%d", table, total, pruned)
		}
	}

	got, err := st.ListWatchedMRs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].MRKey != "new-merged" {
		t.Fatalf("unexpected order: %+v", got)
	}
}

func TestListRecentDispatchesReportsCorruptNoteIDs(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.db.Exec(`INSERT INTO dispatch_log (mr_key, agent_id, note_ids_json, status, created_at) VALUES ('k', 'a', '{', 'sent', '2026-01-01T00:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListRecentDispatches(ctx, 1); err == nil {
		t.Fatal("expected decode error")
	}
}
