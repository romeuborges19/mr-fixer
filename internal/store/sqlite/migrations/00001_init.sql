-- +goose Up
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
