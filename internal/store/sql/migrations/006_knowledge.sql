CREATE TABLE IF NOT EXISTS kb_notes (
	id TEXT PRIMARY KEY,
	vault_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	file_mtime_ns INTEGER NOT NULL DEFAULT 0,
	title TEXT NOT NULL,
	folder TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'published' CHECK (status IN ('draft', 'published', 'archived', 'superseded')),
	curation_tier TEXT NOT NULL DEFAULT 'published' CHECK (curation_tier IN ('raw_candidate', 'curated', 'published', 'superseded')),
	tags_json TEXT NOT NULL DEFAULT '[]',
	summary TEXT NOT NULL DEFAULT '',
	valid_until TEXT NOT NULL DEFAULT '',
	superseded_by TEXT NOT NULL DEFAULT '',
	wikilinks_json TEXT NOT NULL DEFAULT '[]',
	body_preview TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	UNIQUE (vault_id, rel_path)
);
CREATE INDEX IF NOT EXISTS idx_kb_notes_scope ON kb_notes(vault_id, status, curation_tier);

CREATE VIRTUAL TABLE IF NOT EXISTS kb_notes_fts USING fts5(
	note_id UNINDEXED,
	vault_id UNINDEXED,
	title_tok,
	tags_tok,
	summary_tok,
	body_tok,
	tokenize = 'unicode61'
);

CREATE TABLE IF NOT EXISTS kb_embeddings (
	note_id TEXT NOT NULL,
	model TEXT NOT NULL,
	content_sha256 TEXT NOT NULL,
	dim INTEGER NOT NULL,
	vector_blob BLOB NOT NULL,
	indexed_at TEXT NOT NULL,
	PRIMARY KEY (note_id, model)
);
CREATE INDEX IF NOT EXISTS idx_kb_embeddings_sha ON kb_embeddings(content_sha256, model);

CREATE TABLE IF NOT EXISTS kb_telemetry (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id TEXT NOT NULL,
	vault_id TEXT NOT NULL,
	rel_path TEXT NOT NULL,
	score REAL NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT 'inject',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_kb_telemetry_path ON kb_telemetry(vault_id, rel_path, created_at DESC);

CREATE TABLE IF NOT EXISTS kb_drafts (
	id TEXT PRIMARY KEY,
	vault_id TEXT NOT NULL,
	approval_id TEXT NOT NULL DEFAULT '',
	draft_rel_path TEXT NOT NULL,
	target_rel_path TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending_review' CHECK (status IN ('pending_review', 'promoted', 'rejected', 'superseded')),
	overlap_json TEXT NOT NULL DEFAULT '[]',
	created_by TEXT NOT NULL DEFAULT '',
	reviewed_by TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_kb_drafts_status ON kb_drafts(vault_id, status, created_at DESC);
