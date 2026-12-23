---
title: "Schema Migration Safety: Preventing Data Loss on Deploy"
category: general
tags:
  - sqlite
  - migration
  - data-safety
  - deploy
  - fts5
date: 2026-03-24
status: active
module: storage
symptoms:
  - "sessions disappeared after deploy"
  - "historical data missing"
  - "database empty after upgrade"
  - "FTS5 rebuild failed"
---

# Schema Migration Safety: Preventing Data Loss on Deploy

## The Incident

During the production hardening deploy, 561 historical sessions disappeared from the database. The migration code uses additive `ALTER TABLE ADD COLUMN` with duplicate-column error suppression — which should be non-destructive. But the data was lost.

A backup from 2 days prior existed at `ghost-wispr.db.bak` and we restored from it. But those 2 days of data between the backup and the deploy were gone.

## Root Cause (Partial)

The exact mechanism wasn't definitively identified. The migration code looks correct:

```go
// This is a no-op if the table exists (which it did)
CREATE TABLE IF NOT EXISTS sessions (...)

// These add columns, ignoring "duplicate column" errors
ALTER TABLE sessions ADD COLUMN refined_transcript TEXT NOT NULL DEFAULT ''
ALTER TABLE sessions ADD COLUMN canonical_transcript TEXT NOT NULL DEFAULT ''
// ... more columns

// FTS5 virtual table creation
CREATE VIRTUAL TABLE IF NOT EXISTS sessions_fts USING fts5(
    title, summary, canonical_transcript,
    content='sessions', content_rowid='rowid'
)

// FTS5 index rebuild
INSERT INTO sessions_fts(sessions_fts) VALUES('rebuild')
```

The most likely explanation involves FTS5 interaction: the virtual table references `canonical_transcript` in its content definition, and the `rebuild` command reads from the sessions table. If there was a timing issue where the column didn't exist when the FTS5 table was created, or if the rebuild encountered an error that cascaded, data could have been lost.

## What MUST Be Done

### 1. Pre-Migration Backup

Before `init()` runs any schema changes, `createPreMigrationBackup` (`internal/storage/sqlite.go`) writes `<db>.pre-migrate.bak` on every start. It copies with `VACUUM INTO` through the store's own connection, writes the copy beside the backup, flushes it and renames it over the old backup, so a backup cut off part way leaves the last one. A segment deletion erases itself from the backup too (`eraseFromBackup`, `internal/storage/backup_erase.go`): when no migration ran at this start the backup is taken again the same way; when one ran, the backup is scrubbed in place and keeps its old schema, so the previous build can still start from it.

One case removes the backup instead. If a deletion's erase after its commit fails (for example `VACUUM INTO` on a full disk), it stays owed, and the retry (`RetryOwedErasure`, `internal/storage/owed_erase.go`) cannot scrub the backup, because the deleted text is not kept. So when the backup has an older schema than the database, which is true for the rest of any run that applied a migration, the retry erases it. A rollback after that has no pre-migration backup to restore. This is a deliberate choice: a backup that may hold deleted words is worse than none.

This is the most important safety net. If migrations corrupt data, you can restore. A restored database has no row for the sessions recorded since the backup, but their audio stays in the audio directory: the app erases the audio of a session with no row only when a delete recorded it (`deleted_session_files`), and `GET /api/status` lists, in `kept_raw_by_hand`, the raw captures it neither saves nor erases.

### 1a. Adding a Column

Each start runs the whole migration in `init()`. A new sessions column goes in `sessionColumns` (`internal/storage/sqlite.go`), which both a new database's `CREATE TABLE` and `addColumns` read. A new column of any other table goes in both its `CREATE TABLE` and its `addColumns` call. `addColumns` reads the table's columns once and adds only those it lacks: an ALTER that adds a column makes SQLite read the whole schema again, and one that fails on a column the table has still costs its parse. `TestAnOpenRunsNoAlterOfAColumnTheTableHas` fails while a new or migrated database still needs one, and `TestAnOldDatabaseGetsTheColumnsANewOneHas`, which opens a database made from the oldest builds' tables (`internal/storage/testdata/oldest-schema.sql`), fails while a column of a `CREATE TABLE` is missing from its `addColumns` call.

ALTER cannot put a column in a primary key. A table whose key changes is rebuilt in one transaction, keeping its rows: a new table, a copy, a drop and a rename, as `migrateDriveReplacementsKey` does for `drive_replacements` (whose key gained `generation`) and `migrateEraseDirectories` for `erase_directories`. `TestAnOldDatabaseGetsTheColumnsANewOneHas` compares each column's place in the key too.

### 2. Default Values for Restored Data

When importing historical sessions into a schema with new columns, the columns default to their `DEFAULT` values. This can cause confusing UI states:

- `refinement_status` defaults to `'pending'` — but old sessions will never be refined. They should be `'completed'` with `transcript_source = 'streaming'`.
- `sync_state` defaults to `'PENDING'` — but old sessions may already be synced.

After any bulk import or migration, run:
```sql
UPDATE sessions SET refinement_status = 'completed', transcript_source = 'streaming'
WHERE refinement_status = 'pending' AND status IN ('ended', 'discarded');
```

### 3. FTS5 Rebuild Runs at Startup

The code currently does `INSERT INTO sessions_fts(sessions_fts) VALUES('rebuild')` on every startup. This rebuilds the entire FTS5 index from the sessions table. For small databases (< 10K sessions) this is fine. For larger databases, this will block startup.

Consider making the rebuild conditional — only run if the index is empty or a migration was applied.

## Gotchas

1. **The API defaults to today's date.** `GET /api/sessions` filters by today. After restoring historical data, it looks like nothing is there until you query with `?date=2026-03-20`.

2. **Backup location matters.** The backup at `ghost-wispr.db.bak` existed because a previous deploy created it. There's no automated backup rotation. If the backup itself is corrupted or too old, you're out of luck.

3. **SQLite WAL mode complicates backups: copy through SQLite, never by opening the database file.** Use `VACUUM INTO`, the online backup API or the `sqlite3` command's `.backup`; each reads one consistent snapshot, the `-wal` file included. Never open the database file itself from the app's process (`os.Open`, `io.Copy`): closing that second descriptor drops every POSIX lock the process holds on the file, the locks SQLite took. The next SQLite process that opens and closes the database (the `sqlite3` command, a backup script) then takes itself for the last user and deletes the `-wal` file, and every later write of the app goes to a deleted file, lost on a crash or power cut.
