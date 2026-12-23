"""Plant a SQLite database in the shape the unit keeps it, for accept-followup.sh's self-test and
its whole-run test: the tables the driver reads (meetings, meeting_items, meeting_follow_ups,
meeting_follow_up_runs and app_state), with the columns it reads, as internal/storage's migrations
name them, holding the rows of an evidence fixture's db, beside the rows of another meeting the
driver must not read and a meeting the follow-up wrote nothing for.

    python3 plant_db.py DATABASE EVIDENCE_JSON
"""

import json
import os
import sqlite3
import sys

SCHEMA = """
CREATE TABLE app_state (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE meetings (id TEXT PRIMARY KEY, start_at TEXT NOT NULL DEFAULT '');
CREATE TABLE meeting_items (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    meeting_id TEXT NOT NULL,
    generation INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('decision', 'action', 'question')),
    text TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT '',
    owner TEXT NOT NULL DEFAULT '',
    due TEXT NOT NULL DEFAULT '',
    said_at TEXT NOT NULL DEFAULT '',
    settled_at TEXT NOT NULL DEFAULT '',
    filed_key TEXT NOT NULL DEFAULT '',
    asked_ask_id TEXT NOT NULL DEFAULT '',
    due_asked_at TEXT NOT NULL DEFAULT '',
    due_from_answer INTEGER NOT NULL DEFAULT 0,
    contact TEXT NOT NULL DEFAULT ''
);
CREATE TABLE meeting_follow_ups (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    meeting_id TEXT NOT NULL,
    item_id INTEGER NOT NULL DEFAULT 0,
    kind TEXT NOT NULL CHECK (kind IN ('issue', 'item_comment', 'owner_ask', 'date_ask', 'organizer_ask', 'decisions_comment', 'done_ask')),
    target TEXT NOT NULL,
    asked_of TEXT NOT NULL DEFAULT '',
    dispatch_id TEXT NOT NULL DEFAULT '',
    notes_version INTEGER NOT NULL,
    content_sha256 TEXT NOT NULL DEFAULT '',
    due TEXT NOT NULL DEFAULT '',
    answer TEXT NOT NULL DEFAULT '' CHECK (answer IN ('', 'yes', 'not_mine', 'unclear', 'closed', 'assigned')),
    written_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (meeting_id, item_id, kind, target, asked_of)
);
CREATE TABLE meeting_follow_up_runs (
    meeting_id TEXT PRIMARY KEY,
    followed_version INTEGER NOT NULL DEFAULT 0,
    followed_at TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT ''
);
"""

OTHER_MEETING = "meeting-20261221T090000Z"
# A meeting the follow-up wrote nothing for.
QUIET_MEETING = "meeting-20261220T160000Z"


def insert(connection, table, row):
    columns = ", ".join(row)
    marks = ", ".join("?" for _ in row)
    connection.execute("INSERT INTO %s (%s) VALUES (%s)" % (table, columns, marks), list(row.values()))


def main():
    path, fixture = sys.argv[1], sys.argv[2]
    with open(fixture) as f:
        evidence = json.load(f)
    db = evidence["db"]
    if os.path.exists(path + ".new"):
        os.remove(path + ".new")
    connection = sqlite3.connect(path + ".new")
    connection.executescript(SCHEMA)
    insert(connection, "app_state", {"key": "capture_paused", "value": "2"})
    for meeting in (evidence["meeting"]["id"], OTHER_MEETING, QUIET_MEETING):
        insert(connection, "meetings", {"id": meeting})
    insert(connection, "app_state", {"key": "voice_envoy_session_id", "value": db["pi_session"]})
    for item in db["items"]:
        insert(connection, "meeting_items", item)
    for row in db["follow_ups"]:
        insert(connection, "meeting_follow_ups", row)
    for row in db["runs"]:
        insert(connection, "meeting_follow_up_runs", row)
    insert(connection, "meeting_items", {"id": 900, "meeting_id": OTHER_MEETING, "generation": 0, "kind": "action",
                                         "text": "Restock the break room", "owner": "Robin", "due": "2026-12-28"})
    insert(connection, "meeting_follow_ups", {"id": 900, "meeting_id": OTHER_MEETING, "item_id": 900, "kind": "owner_ask",
                                              "target": "SANDBOX-1", "asked_of": "robin.okafor@example.com",
                                              "dispatch_id": "a5c1e000-0000-4000-8000-000000000900", "notes_version": 1,
                                              "written_at": "2026-12-21T09:40:00.000000000Z",
                                              "updated_at": "2026-12-21T09:40:00.000000000Z"})
    insert(connection, "meeting_follow_up_runs", {"meeting_id": OTHER_MEETING, "followed_version": 1,
                                                  "followed_at": "2026-12-21T09:40:01.000000000Z"})
    connection.commit()
    connection.close()
    os.replace(path + ".new", path)


main()
