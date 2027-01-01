-- The tables as the oldest builds made them, for TestAnOldDatabaseGetsTheColumnsANewOneHas:
-- each table of a new database at the commit that added addColumns, without the columns an
-- addColumns call adds (sessions with only the columns the first builds made). Each table
-- holds what the test compares: its columns, each with its type, NOT NULL and default, and its
-- primary key. It holds no AUTOINCREMENT, FOREIGN KEY, UNIQUE, CHECK or index, which the test
-- does not compare. A table a later build dropped (voice_questions, voice_tasks) stays, so the
-- test opens a database that has it. Change no table already here: a column added later to a
-- CREATE TABLE and not to its addColumns call is then missing here, as it is from a database an
-- older build made, and the test fails. Add each new table as the build that first makes it
-- makes it; the test fails naming a table missing here.
CREATE TABLE app_state (
	key TEXT,
	value TEXT NOT NULL,
	PRIMARY KEY (key)
);
CREATE TABLE deleted_segments (
	session_id TEXT NOT NULL,
	audio_path TEXT NOT NULL,
	start REAL NOT NULL,
	end REAL NOT NULL,
	sha256_before TEXT NOT NULL,
	sha256_after TEXT NOT NULL,
	deleted_at TEXT NOT NULL
);
CREATE TABLE deleted_session_files (
	session_id TEXT,
	files TEXT NOT NULL DEFAULT '[]',
	PRIMARY KEY (session_id)
);
CREATE TABLE deleted_text_spans (
	session_id TEXT NOT NULL,
	recording TEXT NOT NULL,
	start REAL NOT NULL,
	end REAL NOT NULL,
	sha256 TEXT NOT NULL,
	deleted_at TEXT NOT NULL
);
CREATE TABLE drive_replacement_folders (
	session_id TEXT NOT NULL,
	generation INTEGER NOT NULL,
	folder_session_id TEXT NOT NULL,
	state TEXT NOT NULL DEFAULT 'owed',
	PRIMARY KEY (session_id, generation, folder_session_id)
);
CREATE TABLE drive_replacements (
	session_id TEXT NOT NULL,
	generation INTEGER NOT NULL DEFAULT 0,
	name TEXT NOT NULL,
	old_id TEXT NOT NULL,
	new_id TEXT NOT NULL,
	state TEXT NOT NULL,
	PRIMARY KEY (session_id, generation, name, old_id)
);
CREATE TABLE embeddings (
	session_id TEXT NOT NULL,
	chunk_index INTEGER NOT NULL,
	embedding BLOB NOT NULL,
	text_hash TEXT NOT NULL,
	model TEXT NOT NULL,
	created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (session_id, chunk_index)
);
CREATE TABLE envoy_lifecycle_events (
	event_type TEXT NOT NULL,
	session_id TEXT NOT NULL,
	PRIMARY KEY (event_type, session_id)
);
CREATE TABLE erase_directories (
	path TEXT NOT NULL,
	device INTEGER NOT NULL,
	PRIMARY KEY (path, device)
);
CREATE TABLE joined_agent_order (
	agent TEXT,
	stream_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	PRIMARY KEY (agent)
);
CREATE TABLE joined_agents (
	id INTEGER,
	agent TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	joined_at TEXT NOT NULL,
	left_at TEXT,
	leave_reason TEXT NOT NULL DEFAULT '',
	since_ms INTEGER NOT NULL DEFAULT 0,
	owed INTEGER NOT NULL DEFAULT 0,
	owed_since_ms INTEGER NOT NULL DEFAULT 0,
	owed_to_ms INTEGER NOT NULL DEFAULT 0,
	owed_lines INTEGER NOT NULL DEFAULT 0,
	checked INTEGER NOT NULL DEFAULT 0,
	flight INTEGER NOT NULL DEFAULT 0,
	flight_since_ms INTEGER NOT NULL DEFAULT 0,
	flight_to_ms INTEGER NOT NULL DEFAULT 0,
	flight_lines INTEGER NOT NULL DEFAULT 0,
	flight_ended INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (id)
);
CREATE TABLE mcp_events (
	id INTEGER,
	event_type TEXT NOT NULL,
	payload TEXT NOT NULL,
	created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (id)
);
CREATE TABLE migrations (
	name TEXT,
	applied_at TEXT NOT NULL,
	PRIMARY KEY (name)
);
CREATE TABLE raw_erase_reservations (
	session_id TEXT NOT NULL,
	original_path TEXT NOT NULL,
	hidden_path TEXT NOT NULL,
	PRIMARY KEY (session_id, original_path)
);
CREATE TABLE recording_sources (
	merged_session_id TEXT NOT NULL,
	recording_path TEXT NOT NULL,
	source_session_id TEXT NOT NULL,
	PRIMARY KEY (merged_session_id, recording_path)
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
	PRIMARY KEY (session_id, transcript_revision, recording_path, recording_sha256, ordinal)
);
CREATE TABLE refused_cuts (
	session_id TEXT NOT NULL,
	recording TEXT NOT NULL,
	start REAL NOT NULL,
	end REAL NOT NULL,
	refused_at TEXT NOT NULL
);
CREATE TABLE restored_recordings (
	session_id TEXT NOT NULL,
	recording_path TEXT NOT NULL,
	PRIMARY KEY (session_id, recording_path)
);
CREATE TABLE segments (
	id INTEGER,
	session_id TEXT NOT NULL,
	speaker INTEGER NOT NULL,
	text TEXT NOT NULL,
	start_time REAL NOT NULL,
	end_time REAL NOT NULL,
	timestamp TEXT NOT NULL,
	PRIMARY KEY (id)
);
CREATE TABLE sessions (
	id TEXT,
	started_at TEXT NOT NULL,
	ended_at TEXT,
	status TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	summary_status TEXT NOT NULL DEFAULT 'pending',
	audio_path TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (id)
);
CREATE TABLE summary_batches (
	batch_name TEXT NOT NULL,
	session_id TEXT NOT NULL,
	generation INTEGER NOT NULL,
	state TEXT NOT NULL DEFAULT 'pending',
	PRIMARY KEY (batch_name, session_id)
);
CREATE TABLE summary_requests (
	session_id TEXT NOT NULL,
	prompt_hash TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE voice_question_erasures (
	session_id TEXT NOT NULL,
	heard_from TEXT NOT NULL,
	heard_to TEXT NOT NULL
);
CREATE TABLE voice_questions (
	id INTEGER,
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
	PRIMARY KEY (id)
);
CREATE TABLE voice_record (
	id INTEGER,
	session_id TEXT NOT NULL,
	exchange INTEGER NOT NULL,
	at TEXT NOT NULL,
	heard_from TEXT,
	heard_to TEXT,
	kind TEXT NOT NULL,
	name TEXT,
	act TEXT,
	status TEXT,
	target TEXT,
	link TEXT,
	text TEXT,
	event_id TEXT,
	reply_to INTEGER,
	held INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (id)
);
CREATE TABLE voice_reply_duplicate_events (
	voice_record_id INTEGER,
	event_id TEXT NOT NULL,
	PRIMARY KEY (voice_record_id)
);
CREATE TABLE voice_reply_erasures (
	event_id TEXT,
	PRIMARY KEY (event_id)
);
CREATE TABLE voice_tasks (
	id TEXT,
	session_id TEXT NOT NULL,
	asked_at TEXT NOT NULL,
	issue_key TEXT NOT NULL DEFAULT '',
	holder TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL DEFAULT 'working',
	answer_written TEXT NOT NULL DEFAULT '',
	spoken_at TEXT,
	PRIMARY KEY (id)
);
