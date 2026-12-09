-- The database a unit on commit 78fc89d4 (main: "pi config: label Vertex AI
-- calls with project: infra (INFRA-7244) (#227)") made at its first start,
-- as SQL. That commit's NewSQLiteStore opened an empty file; below is the
-- sqlite_master it left, in creation order, without SQLite's own tables and
-- the FTS5 shadow tables CREATE VIRTUAL TABLE makes, then the rows that start
-- wrote (its migrations). It was dumped by a test run in an export of that
-- commit's tree (INFRA-7459, S6-2), not written by hand. The migration tests
-- of the question log and the ledger (voice_record_migrate_test.go) build
-- their old databases from it.
CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			started_at TEXT NOT NULL,
			ended_at TEXT,
			status TEXT NOT NULL,
			summary TEXT NOT NULL DEFAULT '',
			summary_model TEXT NOT NULL DEFAULT '',
			summary_version INTEGER NOT NULL DEFAULT 1,
			summary_status TEXT NOT NULL DEFAULT 'pending',
			summary_preset TEXT NOT NULL DEFAULT '',
			speaker_names TEXT NOT NULL DEFAULT '{}',
			refined_transcript TEXT NOT NULL DEFAULT '',
			refinement_status TEXT NOT NULL DEFAULT 'pending',
			refinement_model TEXT NOT NULL DEFAULT '',
			refined_revision INTEGER NOT NULL DEFAULT 0,
			audio_path TEXT NOT NULL DEFAULT '',
			envoy_publish_status TEXT NOT NULL DEFAULT 'pending',
			gdrive_folder_id TEXT NOT NULL DEFAULT '',
			merged_into TEXT NOT NULL DEFAULT '',
			retry_count INTEGER NOT NULL DEFAULT 0,
			last_sync_attempt TEXT,
			error_message TEXT NOT NULL DEFAULT '',
			sync_state TEXT NOT NULL DEFAULT 'PENDING',
			canonical_transcript TEXT NOT NULL DEFAULT '',
			transcript_source TEXT NOT NULL DEFAULT '',
			drive_replace_pending INTEGER NOT NULL DEFAULT 0,
			deletion_generation INTEGER NOT NULL DEFAULT 0,
			refinement_generation INTEGER NOT NULL DEFAULT 0,
			summary_generation INTEGER NOT NULL DEFAULT 0,
			drive_replace_since TEXT NOT NULL DEFAULT '',
			drive_replace_failures INTEGER NOT NULL DEFAULT 0,
			drive_replace_error TEXT NOT NULL DEFAULT ''
		, sync_status TEXT NOT NULL DEFAULT 'pending', audio_removed_at TEXT NOT NULL DEFAULT '', restored_at TEXT NOT NULL DEFAULT '', sync_claim TEXT NOT NULL DEFAULT '', documents_unverified INTEGER NOT NULL DEFAULT 0, summary_error TEXT NOT NULL DEFAULT '', sync_claimed_from TEXT NOT NULL DEFAULT '', drive_documents_pending INTEGER NOT NULL DEFAULT 0, sample_rate INTEGER NOT NULL DEFAULT 0, refinement_resume TEXT NOT NULL DEFAULT '', refinement_resume_generation INTEGER NOT NULL DEFAULT 0, closed_at TEXT NOT NULL DEFAULT '', summary_attempt INTEGER NOT NULL DEFAULT 0);
CREATE TABLE raw_erase_reservations (
			session_id TEXT NOT NULL,
			original_path TEXT NOT NULL,
			hidden_path TEXT NOT NULL UNIQUE,
			PRIMARY KEY (session_id, original_path)
		);
CREATE TABLE app_state (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
CREATE TABLE deleted_session_files (
			session_id TEXT PRIMARY KEY,
			files TEXT NOT NULL DEFAULT '[]'
		);
CREATE TABLE drive_replacements (
			session_id TEXT NOT NULL,
			generation INTEGER NOT NULL DEFAULT 0,
			name TEXT NOT NULL,
			old_id TEXT NOT NULL,
			new_id TEXT NOT NULL,
			state TEXT NOT NULL,
			PRIMARY KEY (session_id, generation, name, old_id),
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE TABLE drive_replacement_folders (
			session_id TEXT NOT NULL,
			generation INTEGER NOT NULL,
			folder_session_id TEXT NOT NULL,
			state TEXT NOT NULL DEFAULT 'owed',
			PRIMARY KEY (session_id, generation, folder_session_id),
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE TABLE envoy_lifecycle_events (
			event_type TEXT NOT NULL,
			session_id TEXT NOT NULL,
			PRIMARY KEY (event_type, session_id),
			FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE VIRTUAL TABLE sessions_fts USING fts5(
			title, summary, canonical_transcript,
			content='sessions', content_rowid='rowid'
		);
CREATE TABLE migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL);
CREATE TRIGGER sessions_ai AFTER INSERT ON sessions BEGIN
			INSERT INTO sessions_fts(rowid, title, summary, canonical_transcript)
			VALUES (new.rowid, new.title, new.summary, new.canonical_transcript);
		END;
CREATE TRIGGER sessions_ad AFTER DELETE ON sessions BEGIN
			INSERT INTO sessions_fts(sessions_fts, rowid, title, summary, canonical_transcript)
			VALUES('delete', old.rowid, old.title, old.summary, old.canonical_transcript);
		END;
CREATE TRIGGER sessions_deleted_mark AFTER DELETE ON sessions BEGIN
			INSERT OR IGNORE INTO app_state(key, value) VALUES('sessions_deleted_unswept', '1');
			INSERT OR IGNORE INTO app_state(key, value) VALUES('sessions_deleted_unswept_v2', '1');
		END;
CREATE TRIGGER sessions_au AFTER UPDATE OF title, summary, canonical_transcript ON sessions BEGIN
			INSERT INTO sessions_fts(sessions_fts, rowid, title, summary, canonical_transcript)
			VALUES('delete', old.rowid, old.title, old.summary, old.canonical_transcript);
			INSERT INTO sessions_fts(rowid, title, summary, canonical_transcript)
			VALUES (new.rowid, new.title, new.summary, new.canonical_transcript);
		END;
CREATE TRIGGER sessions_documents_changed
		AFTER UPDATE OF title, started_at, ended_at, summary, summary_preset, canonical_transcript ON sessions
		WHEN new.sync_status = 'synced' AND (
			new.title IS NOT old.title OR new.started_at IS NOT old.started_at OR new.ended_at IS NOT old.ended_at OR
			new.summary IS NOT old.summary OR new.summary_preset IS NOT old.summary_preset OR
			new.canonical_transcript IS NOT old.canonical_transcript)
		BEGIN
			UPDATE sessions SET sync_status = 'pending', sync_state = 'PENDING' WHERE id = new.id;
		END;
CREATE TABLE segments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			speaker INTEGER NOT NULL,
			text TEXT NOT NULL,
			start_time REAL NOT NULL,
			end_time REAL NOT NULL,
			timestamp TEXT NOT NULL,
			transcript_revision INTEGER NOT NULL DEFAULT 0,
			recording_path TEXT NOT NULL DEFAULT '',
			recording_sha256 TEXT NOT NULL DEFAULT '',
			recording_ordinal INTEGER NOT NULL DEFAULT 0,
			first_word_ordinal INTEGER NOT NULL DEFAULT -1,
			last_word_ordinal INTEGER NOT NULL DEFAULT -1,
			untimed INTEGER NOT NULL DEFAULT 0,
			untimed_source_id TEXT NOT NULL DEFAULT '',
			source_session_id TEXT NOT NULL DEFAULT '',
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE TABLE refined_words (
			session_id TEXT NOT NULL,
			transcript_revision INTEGER NOT NULL,
			recording_path TEXT NOT NULL,
			recording_sha256 TEXT NOT NULL,
			recording_ordinal INTEGER NOT NULL,
			ordinal INTEGER NOT NULL,
			text TEXT NOT NULL,
			speaker INTEGER NOT NULL,
			start_time REAL NOT NULL,
			end_time REAL NOT NULL,
			model TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (session_id, transcript_revision, recording_path, recording_sha256, ordinal),
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE TABLE recording_sources (
			merged_session_id TEXT NOT NULL,
			recording_path TEXT NOT NULL,
			source_session_id TEXT NOT NULL,
			PRIMARY KEY (merged_session_id, recording_path),
			FOREIGN KEY(merged_session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE TABLE restored_recordings (
			session_id TEXT NOT NULL,
			recording_path TEXT NOT NULL,
			PRIMARY KEY (session_id, recording_path),
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE TABLE deleted_segments (
			session_id TEXT NOT NULL,
			audio_path TEXT NOT NULL,
			start REAL NOT NULL,
			end REAL NOT NULL,
			sha256_before TEXT NOT NULL,
			sha256_after TEXT NOT NULL,
			splice_complete INTEGER NOT NULL DEFAULT 0,
			deleted_at TEXT NOT NULL,
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE TABLE deleted_text_spans (
			session_id TEXT NOT NULL,
			recording TEXT NOT NULL,
			start REAL NOT NULL,
			end REAL NOT NULL,
			sha256 TEXT NOT NULL,
			deleted_at TEXT NOT NULL,
			model TEXT NOT NULL DEFAULT ''
		);
CREATE TABLE refused_cuts (
			session_id TEXT NOT NULL,
			recording TEXT NOT NULL,
			start REAL NOT NULL,
			end REAL NOT NULL,
			refused_at TEXT NOT NULL,
			UNIQUE(session_id, recording, start, end)
		);
CREATE TABLE erase_directories (path TEXT NOT NULL, device INTEGER NOT NULL, PRIMARY KEY (path, device));
CREATE TABLE summary_requests (
			session_id TEXT NOT NULL,
			prompt_hash TEXT NOT NULL,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(session_id, prompt_hash)
		);
CREATE TABLE summary_batches (
			batch_name TEXT NOT NULL,
			session_id TEXT NOT NULL,
			generation INTEGER NOT NULL,
			state TEXT NOT NULL DEFAULT 'pending',
			provider TEXT NOT NULL DEFAULT '',
			attempt INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (batch_name, session_id),
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE TABLE embeddings (
			session_id TEXT NOT NULL,
			chunk_index INTEGER NOT NULL,
			embedding BLOB NOT NULL,
			text_hash TEXT NOT NULL,
			model TEXT NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (session_id, chunk_index),
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE TABLE voice_tasks (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			asked_at TEXT NOT NULL,
			issue_key TEXT NOT NULL DEFAULT '',
			holder TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT 'working' CHECK (state IN ('working', 'done', 'cancelled', 'replaced')),
			answer_written TEXT NOT NULL DEFAULT '',
			spoken_at TEXT,
			asked_number INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE INDEX idx_voice_tasks_session_id ON voice_tasks(session_id);
CREATE TABLE voice_questions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			asked_at TEXT NOT NULL,
			heard_from TEXT NOT NULL,
			heard_to TEXT NOT NULL,
			heard TEXT NOT NULL DEFAULT '',
			vendor_wording TEXT NOT NULL DEFAULT '',
			engine TEXT NOT NULL DEFAULT '',
			issue_key TEXT NOT NULL DEFAULT '',
			outcome TEXT NOT NULL,
			answer TEXT NOT NULL DEFAULT '',
			first_audio_ms INTEGER,
			took_ms INTEGER NOT NULL,
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE INDEX idx_voice_questions_session_id ON voice_questions(session_id, heard_from);
CREATE INDEX idx_voice_questions_asked_at ON voice_questions(asked_at);
CREATE TABLE voice_question_erasures (
			session_id TEXT NOT NULL,
			heard_from TEXT NOT NULL,
			heard_to TEXT NOT NULL,
			FOREIGN KEY(session_id) REFERENCES sessions(id) ON DELETE CASCADE
		);
CREATE INDEX idx_voice_question_erasures_session_id ON voice_question_erasures(session_id);
CREATE INDEX idx_sessions_started_at ON sessions(started_at);
CREATE INDEX idx_segments_session_id ON segments(session_id, timestamp);
CREATE INDEX idx_deleted_segments_session_audio ON deleted_segments(session_id, audio_path);
CREATE TABLE mcp_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_type TEXT NOT NULL,
			payload TEXT NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);
CREATE INDEX idx_mcp_events_created_at ON mcp_events(created_at);
INSERT INTO "migrations"("name", "applied_at") VALUES('resync-merged-session-audio', '2026-12-09T22:25:40.952620451Z');
INSERT INTO "migrations"("name", "applied_at") VALUES('mark-synced-documents-unverified', '2026-12-09T22:25:40.954361365Z');
INSERT INTO "migrations"("name", "applied_at") VALUES('move-summary-failures-to-summary-error', '2026-12-09T22:25:40.956787299Z');
INSERT INTO "migrations"("name", "applied_at") VALUES('restored-sessions-synced', '2026-12-09T22:25:40.958262442Z');
INSERT INTO "migrations"("name", "applied_at") VALUES('embedding-model-provider-names', '2026-12-09T22:25:40.984971039Z');
INSERT INTO "migrations"("name", "applied_at") VALUES('discard-unattributable-live-events', '2026-12-09T22:25:41.005420477Z');
INSERT INTO "migrations"("name", "applied_at") VALUES('record-owed-drive-replacement-folders', '2026-12-09T22:25:41.008319144Z');
