package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	_ "modernc.org/sqlite"

	"github.com/romeuborges19/mr-fixer/internal/domain"
	"github.com/romeuborges19/mr-fixer/internal/ports"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS watched_mrs (
	mr_key TEXT PRIMARY KEY,
	host TEXT NOT NULL,
	project_path TEXT NOT NULL,
	iid INTEGER NOT NULL,
	source_branch TEXT NOT NULL,
	last_state TEXT NOT NULL,
	last_head_sha TEXT NOT NULL,
	fixer_agent_id TEXT NOT NULL DEFAULT '',
	fixer_spawned_at TEXT,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS processed_notes (
	mr_key TEXT NOT NULL,
	note_id TEXT NOT NULL,
	discussion_id TEXT NOT NULL,
	processed_at TEXT NOT NULL,
	PRIMARY KEY (mr_key, note_id)
);

CREATE TABLE IF NOT EXISTS reviewer_states (
	mr_key TEXT NOT NULL,
	username TEXT NOT NULL,
	review_state TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (mr_key, username)
);

CREATE TABLE IF NOT EXISTS dispatch_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	mr_key TEXT NOT NULL,
	agent_id TEXT NOT NULL,
	note_ids_json TEXT NOT NULL,
	status TEXT NOT NULL,
	error_text TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
`

var migrations = []string{schemaSQL}

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create state dir: %w", err)
		}
	}

	s := &Store{}
	dsn, err := s.dsn(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	s.db = db
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) dsn(path string) (string, error) {
	query := url.Values{
		"_pragma": {"busy_timeout(5000)"},
		"_txlock": {"immediate"},
	}
	if path == ":memory:" {
		return path + "?" + query.Encode(), nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve state db path %s: %w", path, err)
	}
	query.Add("_pragma", "journal_mode(WAL)")
	uri := url.URL{Scheme: "file", Path: abs, RawQuery: query.Encode()}
	return uri.String(), nil
}

func (s *Store) migrate() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var version int
	if err := tx.QueryRow("PRAGMA user_version;").Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version >= len(migrations) {
		return nil
	}
	for i := version; i < len(migrations); i++ {
		if _, err := tx.Exec(migrations[i]); err != nil {
			return fmt.Errorf("apply migration %d: %w", i+1, err)
		}
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d;", len(migrations))); err != nil {
		return fmt.Errorf("set schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	return nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) UpsertWatchedMR(ctx context.Context, rec ports.WatchedMRRecord) error {
	var spawned sql.NullString
	if rec.FixerSpawnedAt != nil {
		spawned = sql.NullString{String: rec.FixerSpawnedAt.UTC().Format(time.RFC3339Nano), Valid: true}
	}
	updatedAt := rec.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}

	const q = `
INSERT INTO watched_mrs (
	mr_key, host, project_path, iid, source_branch, last_state, last_head_sha, fixer_agent_id, fixer_spawned_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(mr_key) DO UPDATE SET
	host = excluded.host,
	project_path = excluded.project_path,
	iid = excluded.iid,
	source_branch = excluded.source_branch,
	last_state = excluded.last_state,
	last_head_sha = excluded.last_head_sha,
	fixer_agent_id = CASE WHEN excluded.fixer_agent_id != '' THEN excluded.fixer_agent_id ELSE watched_mrs.fixer_agent_id END,
	fixer_spawned_at = COALESCE(excluded.fixer_spawned_at, watched_mrs.fixer_spawned_at),
	updated_at = excluded.updated_at;
`
	_, err := s.db.ExecContext(ctx, q,
		rec.MRKey, rec.Host, rec.ProjectPath, rec.MRIID, rec.SourceBranch,
		rec.LastState, rec.LastHeadSHA, rec.FixerAgentID, spawned,
		updatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

func (s *Store) GetWatchedMR(ctx context.Context, mrKey string) (*ports.WatchedMRRecord, error) {
	const q = `
SELECT mr_key, host, project_path, iid, source_branch, last_state, last_head_sha, fixer_agent_id, fixer_spawned_at, updated_at
FROM watched_mrs WHERE mr_key = ?;
`
	row := s.db.QueryRowContext(ctx, q, mrKey)
	rec, err := s.scanWatchedMR(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Store) ListWatchedMRs(ctx context.Context) ([]ports.WatchedMRRecord, error) {
	const q = `
SELECT mr_key, host, project_path, iid, source_branch, last_state, last_head_sha, fixer_agent_id, fixer_spawned_at, updated_at
FROM watched_mrs;
`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ports.WatchedMRRecord
	for rows.Next() {
		rec, err := s.scanWatchedMR(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(out, func(a, b ports.WatchedMRRecord) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return out, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *Store) scanWatchedMR(scanner rowScanner) (ports.WatchedMRRecord, error) {
	var rec ports.WatchedMRRecord
	var spawned sql.NullString
	var updated string
	if err := scanner.Scan(
		&rec.MRKey, &rec.Host, &rec.ProjectPath, &rec.MRIID, &rec.SourceBranch,
		&rec.LastState, &rec.LastHeadSHA, &rec.FixerAgentID, &spawned, &updated,
	); err != nil {
		return rec, err
	}
	if spawned.Valid {
		t, err := time.Parse(time.RFC3339Nano, spawned.String)
		if err != nil {
			return rec, fmt.Errorf("parse fixer_spawned_at of %s: %w", rec.MRKey, err)
		}
		rec.FixerSpawnedAt = &t
	}
	t, err := time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		return rec, fmt.Errorf("parse updated_at of %s: %w", rec.MRKey, err)
	}
	rec.UpdatedAt = t
	return rec, nil
}

func (s *Store) MarkNotesProcessed(ctx context.Context, mrKey string, notes map[string]string) error {
	if len(notes) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
INSERT OR IGNORE INTO processed_notes (mr_key, note_id, discussion_id, processed_at)
VALUES (?, ?, ?, ?);
`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	for noteID, discussionID := range notes {
		if _, err := stmt.ExecContext(ctx, mrKey, noteID, discussionID, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) GetProcessedNoteIDs(ctx context.Context, mrKey string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT note_id FROM processed_notes WHERE mr_key = ?;`, mrKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *Store) GetReviewerStates(ctx context.Context, mrKey string) (map[string]domain.ReviewState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT username, review_state FROM reviewer_states WHERE mr_key = ?;`, mrKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]domain.ReviewState)
	for rows.Next() {
		var user string
		var state domain.ReviewState
		if err := rows.Scan(&user, &state); err != nil {
			return nil, err
		}
		out[user] = state
	}
	return out, rows.Err()
}

func (s *Store) ReplaceReviewerStates(ctx context.Context, mrKey string, states map[string]domain.ReviewState) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM reviewer_states WHERE mr_key = ?;`, mrKey); err != nil {
		return err
	}

	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO reviewer_states (mr_key, username, review_state, updated_at)
VALUES (?, ?, ?, ?);
`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	for user, state := range states {
		if _, err := stmt.ExecContext(ctx, mrKey, user, state, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) RecordDispatch(ctx context.Context, rec ports.DispatchRecord) error {
	rawIDs, err := json.Marshal(rec.NoteIDs)
	if err != nil {
		return err
	}
	createdAt := rec.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO dispatch_log (mr_key, agent_id, note_ids_json, status, error_text, created_at)
VALUES (?, ?, ?, ?, ?, ?);
`, rec.MRKey, rec.AgentID, string(rawIDs), rec.Status, rec.ErrorText, createdAt.UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) ListRecentDispatches(ctx context.Context, limit int) ([]ports.DispatchRecord, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, mr_key, agent_id, note_ids_json, status, error_text, created_at
FROM dispatch_log ORDER BY id DESC LIMIT ?;
`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ports.DispatchRecord
	for rows.Next() {
		var rec ports.DispatchRecord
		var rawIDs, created string
		if err := rows.Scan(&rec.ID, &rec.MRKey, &rec.AgentID, &rawIDs, &rec.Status, &rec.ErrorText, &created); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(rawIDs), &rec.NoteIDs); err != nil {
			return nil, fmt.Errorf("decode note ids of dispatch %d: %w", rec.ID, err)
		}
		createdAt, err := time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, fmt.Errorf("parse created_at of dispatch %d: %w", rec.ID, err)
		}
		rec.CreatedAt = createdAt
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) PruneClosedMRs(ctx context.Context, updatedBefore time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	keys, err := s.closedMRKeys(ctx, tx, updatedBefore)
	if err != nil {
		return 0, err
	}
	deletes := []string{
		`DELETE FROM processed_notes WHERE mr_key = ?;`,
		`DELETE FROM reviewer_states WHERE mr_key = ?;`,
		`DELETE FROM dispatch_log WHERE mr_key = ?;`,
		`DELETE FROM watched_mrs WHERE mr_key = ?;`,
	}
	for _, key := range keys {
		for _, q := range deletes {
			if _, err := tx.ExecContext(ctx, q, key); err != nil {
				return 0, fmt.Errorf("prune %s: %w", key, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(keys), nil
}

func (s *Store) closedMRKeys(ctx context.Context, tx *sql.Tx, updatedBefore time.Time) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT mr_key, updated_at FROM watched_mrs WHERE last_state != ?;`, domain.MRStateOpened)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var keys []string
	for rows.Next() {
		var key, updated string
		if err := rows.Scan(&key, &updated); err != nil {
			return nil, err
		}
		updatedAt, err := time.Parse(time.RFC3339Nano, updated)
		if err != nil {
			return nil, fmt.Errorf("parse updated_at of %s: %w", key, err)
		}
		if updatedAt.Before(updatedBefore) {
			keys = append(keys, key)
		}
	}
	return keys, rows.Err()
}
