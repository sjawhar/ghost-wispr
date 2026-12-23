package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// earlierMeetingTables replaces the store's meeting tables and triggers at
// path with those of an earlier head of this branch, whose meetings table
// lacks notes_model and the Drive notes file, which had no announcement
// records, and whose note targets table is targets.
func earlierMeetingTables(t *testing.T, path, targets string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	const generation = `generation = generation + 1,
		notes_status = 'pending',
		notes_version = CASE WHEN notes_json != '' THEN notes_version + 1 ELSE notes_version END,
		envoy_publish_status = CASE WHEN notes_json != '' THEN 'pending' ELSE envoy_publish_status END,
		sync_state = CASE WHEN notes_json != '' THEN 'pending' ELSE sync_state END,
		notes_json = '',
		updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`
	for _, stmt := range []string{
		`DROP TRIGGER meetings_member_deletion`,
		`DROP TRIGGER meetings_member_refined`,
		`DROP TRIGGER meetings_member_left`,
		`DROP TRIGGER meetings_notes_version`,
		`DROP TABLE meeting_announcements`,
		`DROP TABLE meeting_note_targets`,
		`DROP TABLE meeting_items`,
		`DROP TABLE meeting_issues`,
		`DROP TABLE meeting_sessions`,
		`DROP TABLE meetings`,
		`CREATE TABLE meetings (
			id TEXT PRIMARY KEY,
			event_id TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			start_at TEXT NOT NULL,
			end_at TEXT NOT NULL DEFAULT '',
			end_reason TEXT NOT NULL DEFAULT '' CHECK (end_reason IN ('', 'wrapup', 'silence', 'call_left')),
			generation INTEGER NOT NULL DEFAULT 0,
			notes_version INTEGER NOT NULL DEFAULT 0,
			notes_status TEXT NOT NULL DEFAULT 'pending',
			notes_json TEXT NOT NULL DEFAULT '',
			envoy_publish_status TEXT NOT NULL DEFAULT '',
			gdrive_folder_id TEXT NOT NULL DEFAULT '',
			sync_state TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE UNIQUE INDEX idx_meetings_open ON meetings((end_at = '')) WHERE end_at = ''`,
		`CREATE INDEX idx_meetings_start_at ON meetings(start_at)`,
		`CREATE TABLE meeting_sessions (
			meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
			session_id TEXT NOT NULL UNIQUE REFERENCES sessions(id) ON DELETE CASCADE,
			PRIMARY KEY (meeting_id, session_id)
		)`,
		`CREATE TABLE meeting_issues (
			meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
			key TEXT NOT NULL,
			source TEXT NOT NULL CHECK (source IN ('event', 'spoken', 'written')),
			PRIMARY KEY (meeting_id, key)
		)`,
		`CREATE TABLE meeting_items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
			generation INTEGER NOT NULL,
			kind TEXT NOT NULL CHECK (kind IN ('decision', 'action', 'question')),
			text TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT '',
			owner TEXT NOT NULL DEFAULT '',
			due TEXT NOT NULL DEFAULT '',
			said_at TEXT NOT NULL DEFAULT '',
			settled_at TEXT NOT NULL DEFAULT '',
			filed_key TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX idx_meeting_items_meeting_id ON meeting_items(meeting_id)`,
		targets,
		`CREATE TRIGGER meetings_member_deletion AFTER UPDATE OF deletion_generation ON sessions
		WHEN new.deletion_generation IS NOT old.deletion_generation
		BEGIN
			UPDATE meetings SET ` + generation + `
			WHERE id IN (SELECT meeting_id FROM meeting_sessions WHERE session_id = new.id);
		END`,
		`CREATE TRIGGER meetings_member_left AFTER DELETE ON meeting_sessions
		BEGIN
			UPDATE meetings SET ` + generation + `
			WHERE id = old.meeting_id;
		END`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// earlierMeetingRows puts, in the earlier meeting tables at path, ended
// meetings "a" (version 2 not yet announced, its notes in a Drive folder),
// "b" (version 1 announced, never synced to Drive) and "c" (version 3, a
// deletion's emptied version whose announcement failed), each holding the
// session of its name, and a request for "a"'s notes on an issue.
func earlierMeetingRows(t *testing.T, path, target string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	at := func(d time.Duration) string { return formatMeetingTime(meetingClock.Add(d)) }
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO meetings(id, start_at, end_at, end_reason, notes_version, notes_status, notes_json, envoy_publish_status, gdrive_folder_id, sync_state, title, created_at, updated_at)
			VALUES('a', ?, ?, 'silence', 2, 'completed', '{"issues":["LINUX-41","LINUX-42"]}', 'pending', 'folder-a', 'synced', 'Billing rollout', ?, ?)`,
			[]any{at(0), at(time.Hour), at(0), at(0)}},
		{`INSERT INTO meetings(id, start_at, end_at, end_reason, notes_version, notes_status, notes_json, envoy_publish_status, created_at, updated_at)
			VALUES('b', ?, ?, 'wrapup', 1, 'completed', '{"issues":[]}', 'published', ?, ?)`,
			[]any{at(2 * time.Hour), at(3 * time.Hour), at(0), at(0)}},
		{`INSERT INTO meetings(id, start_at, end_at, end_reason, generation, notes_version, notes_status, notes_json, envoy_publish_status, created_at, updated_at)
			VALUES('c', ?, ?, 'wrapup', 1, 3, 'pending', '', 'failed', ?, ?)`,
			[]any{at(4 * time.Hour), at(5 * time.Hour), at(0), at(0)}},
		{`INSERT INTO meeting_issues(meeting_id, key, source) VALUES('c', 'LINUX-43', 'spoken')`, nil},
		{`INSERT INTO meeting_sessions(meeting_id, session_id) VALUES('a', 'a'), ('b', 'b'), ('c', 'c')`, nil},
		{target, []any{at(30 * time.Minute)}},
	} {
		if _, err := db.Exec(stmt.query, stmt.args...); err != nil {
			t.Fatalf("%s: %v", stmt.query, err)
		}
	}
}

// TestOpeningAnEarlierMeetingSchemaTakesItForward fails if opening a
// database made at an earlier head of this branch does not add the columns
// the meeting code reads and writes (a deletion in a member session, notes
// stored with their model, a note target read, the Drive notes file
// recorded), or does not give each meeting's current notes version an
// announcement record with the publish status it had (so a version Envoy
// never had is still announced, and one it had is not announced again); or
// if it does not mark each meeting's notes in Drive owed again, since the
// earlier code updated notes.md in place and its revisions can hold words a
// deletion took out; or if a later open marks them owed again.
func TestOpeningAnEarlierMeetingSchemaTakesItForward(t *testing.T) {
	for _, tc := range []struct {
		name, targets, target string
	}{
		{
			name: "with withdrawn note targets (50dfc05)",
			targets: `CREATE TABLE meeting_note_targets (
				meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
				key TEXT NOT NULL,
				artifact_slug TEXT NOT NULL,
				requester TEXT NOT NULL,
				requested_at TEXT NOT NULL,
				written_version INTEGER NOT NULL DEFAULT 0,
				withdrawn_at TEXT NOT NULL DEFAULT '',
				withdrawn_by TEXT NOT NULL DEFAULT '',
				withdrawal_written INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (meeting_id, key)
			)`,
			target: `INSERT INTO meeting_note_targets(meeting_id, key, artifact_slug, requester, requested_at, written_version, withdrawal_written)
				VALUES('a', 'LINUX-41', 'meeting-2026-11-19', 'Ada', ?, 2, 0)`,
		},
		{
			name: "before note targets could be withdrawn (a0cd007)",
			targets: `CREATE TABLE meeting_note_targets (
				meeting_id TEXT NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
				key TEXT NOT NULL,
				artifact_slug TEXT NOT NULL,
				requester TEXT NOT NULL,
				requested_at TEXT NOT NULL,
				written_version INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (meeting_id, key)
			)`,
			target: `INSERT INTO meeting_note_targets(meeting_id, key, artifact_slug, requester, requested_at, written_version)
				VALUES('a', 'LINUX-41', 'meeting-2026-11-19', 'Ada', ?, 2)`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "ghost-wispr.db")
			store := newStoreAt(t, path)
			for i, id := range []string{"a", "b", "c"} {
				started := meetingClock.Add(time.Duration(2*i)*time.Hour + time.Minute)
				if err := store.CreateSession(id, started); err != nil {
					t.Fatal(err)
				}
				if err := store.EndSession(id, started.Add(30*time.Minute), "", ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			earlierMeetingTables(t, path, tc.targets)
			earlierMeetingRows(t, path, tc.target)

			store = newStoreAt(t, path)
			pending, err := store.PendingMeetingAnnouncements(ctx)
			if err != nil {
				t.Fatal(err)
			}
			type record struct {
				meeting, status, issues string
				version                 int
				emptied                 bool
			}
			var got []record
			for i := range pending {
				a := &pending[i]
				got = append(got, record{a.MeetingID, a.Status, strings.Join(a.Issues, ","), a.NotesVersion, a.Emptied})
			}
			want := []record{
				{"a", EnvoyPublishPending, "LINUX-41,LINUX-42", 2, false},
				{"c", EnvoyPublishFailed, "LINUX-43", 3, true},
			}
			if !slices.Equal(got, want) {
				t.Fatalf("announcements owed after the upgrade = %+v, want %+v", got, want)
			}
			var bStatus string
			if err := store.DB().QueryRow(`SELECT status FROM meeting_announcements WHERE meeting_id = 'b' AND notes_version = 1`).Scan(&bStatus); err != nil || bStatus != EnvoyPublishPublished {
				t.Fatalf("the announced version of b = %q, %v; want its record published", bStatus, err)
			}
			if a := readMeeting(t, store, "a"); a.SyncState != SyncStatePending {
				t.Fatalf("a's notes in Drive after the upgrade = %q, want owed again (pending)", a.SyncState)
			}
			if b := readMeeting(t, store, "b"); b.SyncState != "" {
				t.Fatalf("b, never synced, after the upgrade = %q, want unchanged", b.SyncState)
			}

			targets, err := store.NoteTargets(ctx, "a")
			if err != nil || len(targets) != 1 || targets[0].WrittenVersion != 2 || targets[0].WithdrawnAt != nil {
				t.Fatalf("a's note targets = %+v, %v; want the one request, version 2 written", targets, err)
			}
			if err := store.RemoveNoteTarget(ctx, "a", "LINUX-41", "Ben", meetingClock.Add(6*time.Hour)); err != nil {
				t.Fatalf("withdraw a's notes from an issue: %v", err)
			}
			if err := store.RecordMeetingNotesFile(ctx, "a", 2, "file-a2"); err != nil {
				t.Fatalf("record a's Drive notes file: %v", err)
			}

			if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 'a'`); err != nil {
				t.Fatalf("a deletion in a member session after the upgrade: %v", err)
			}
			if a := readMeeting(t, store, "a"); a.NotesVersion != 3 || a.NotesJSON != "" || a.Title != "" {
				t.Fatalf("a after a deletion = version %d, notes %q, title %q; want version 3 emptied, untitled", a.NotesVersion, a.NotesJSON, a.Title)
			}
			generation, err := store.StartMeetingNotes(ctx, "c")
			if err != nil {
				t.Fatal(err)
			}
			if version, err := store.StoreMeetingNotesMadeBy(ctx, "c", generation, "Pager rota", "notes-model-x", &Notes{BottomLine: []string{"x"}}); err != nil || version != 4 {
				t.Fatalf("store c's notes after the upgrade = %d, %v; want version 4", version, err)
			}
			pending, err = store.PendingAnnouncementsOfMeeting(ctx, "c")
			if err != nil || len(pending) != 2 || pending[1].NotesVersion != 4 || pending[1].SummaryModel != "notes-model-x" {
				t.Fatalf("c's announcements owed = %+v, %v; want version 3, then 4 by notes-model-x", pending, err)
			}

			if ok, err := store.MarkMeetingSynced(ctx, "b", 1, "folder-b"); err != nil || !ok {
				t.Fatalf("sync b = %v, %v", ok, err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = newStoreAt(t, path)
			if b := readMeeting(t, store, "b"); b.SyncState != SyncStateSynced {
				t.Fatalf("b after a later open = %q, want still synced", b.SyncState)
			}
			var records int
			if err := store.DB().QueryRow(`SELECT count(*) FROM meeting_announcements`).Scan(&records); err != nil || records != 5 {
				t.Fatalf("announcement records after a later open = %d, %v; want 5 (a 2 and 3, b 1, c 3 and 4)", records, err)
			}
		})
	}
}

// TestRecordMeetingNotesFile fails if the Drive file of a meeting's notes
// version is not kept with the version it holds, if a new generation of the
// meeting changes it, or if an unknown meeting is not sql.ErrNoRows.
func TestRecordMeetingNotesFile(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We move the standup to Tuesday.")
	if err := store.RecordMeetingNotesFile(ctx, m.ID, 1, "file-1"); err != nil {
		t.Fatal(err)
	}
	if got := readMeeting(t, store, m.ID); got.GDriveNotesFileID != "file-1" || got.GDriveNotesVersion != 1 {
		t.Fatalf("Drive notes file = %q at version %d, want file-1 at 1", got.GDriveNotesFileID, got.GDriveNotesVersion)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if got := readMeeting(t, store, m.ID); got.GDriveNotesFileID != "file-1" || got.GDriveNotesVersion != 1 {
		t.Fatalf("Drive notes file after a new generation = %q at version %d, want file-1 at 1", got.GDriveNotesFileID, got.GDriveNotesVersion)
	}
	if err := store.RecordMeetingNotesFile(ctx, "meeting-none", 1, "file-x"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("an unknown meeting = %v, want sql.ErrNoRows", err)
	}
}

// TestTheReleaseWritesThroughTheMeetingTriggers fails if a write that the
// release, which has no meeting code, makes to a session of a meeting fails
// on a database that holds the meeting tables and triggers: a refinement
// (refined_revision), a "Delete text" of a refined line
// (deletion_generation), a merge and a session delete (each takes the
// session out of meeting_sessions), each through a store function the
// release has; or if one of them does not move the meeting to a new
// generation, or the first does not record the version it empties for its
// announcement.
func TestTheReleaseWritesThroughTheMeetingTriggers(t *testing.T) {
	runParallel(t)
	releaseWritesThroughMeetingTriggers(t, newTestSQLiteStore(t), true)
}

// releaseWritesThroughMeetingTriggers makes ended sessions a, b and c, puts
// them by hand in meeting "m" with notes version 1, then makes each write of
// TestTheReleaseWritesThroughTheMeetingTriggers through the store functions
// the release has, failing on an error, and, with moves, if the meeting's
// generation does not move.
func releaseWritesThroughMeetingTriggers(t *testing.T, store *SQLiteStore, moves bool) {
	t.Helper()
	started := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	for i, id := range []string{"a", "b", "c"} {
		at := started.Add(time.Duration(i) * time.Minute)
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		for j, text := range []string{"We ship Friday.", "Friday works."} {
			if err := store.AppendSegment(id, transcribe.Segment{Speaker: j, Text: text, StartTime: float64(j), EndTime: float64(j + 1), Timestamp: at.Add(time.Duration(j) * time.Second)}); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.EndSession(id, at.Add(30*time.Second), id+".mp3", ""); err != nil {
			t.Fatal(err)
		}
	}
	stamp := started.Format(time.RFC3339Nano)
	for _, stmt := range []string{
		`INSERT INTO meetings(id, start_at, end_at, end_reason, notes_version, notes_status, notes_json, envoy_publish_status, created_at, updated_at)
			VALUES('m', '` + stamp + `', '` + stamp + `', 'wrapup', 1, 'completed', '{"issues":[]}', 'published', '` + stamp + `', '` + stamp + `')`,
		`INSERT INTO meeting_sessions(meeting_id, session_id) VALUES('m', 'a'), ('m', 'b'), ('m', 'c')`,
	} {
		if _, err := store.DB().Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	generation := func() int {
		t.Helper()
		var g int
		if err := store.DB().QueryRow(`SELECT generation FROM meetings WHERE id = 'm'`).Scan(&g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	for _, write := range []struct {
		name string
		run  func() error
	}{
		{"a refinement of a member session", func() error {
			words := []RefinedWord{
				{RecordingPath: "a.mp3", RecordingSHA256: "ha", Ordinal: 0, Text: "We ship Friday.", Speaker: 0, Start: 0, End: 1},
				{RecordingPath: "a.mp3", RecordingSHA256: "ha", Ordinal: 1, Text: "Friday works.", Speaker: 1, Start: 1, End: 2},
			}
			_, err := store.PublishRefinementAtGeneration("a", RefinedTranscript(words), "nova-3", words, BuildRefinedSegments(words), 0)
			return err
		}},
		{"a Delete text of a refined line of a member session", func() error {
			session, err := store.GetSession("a")
			if err != nil {
				return err
			}
			segments, err := store.GetSegments("a")
			if err != nil {
				return err
			}
			return store.DeleteRefinedSegmentText("a", segments[0].ID, session.RefinedRevision)
		}},
		{"a merge of member sessions", func() error {
			return store.MergeSessions("bc", []string{"b", "c"}, started.Add(time.Minute), started.Add(3*time.Minute))
		}},
		{"a delete of a member session", func() error {
			_, err := store.DeleteSession("a", t.TempDir())
			return err
		}},
	} {
		before := generation()
		if err := write.run(); err != nil {
			t.Fatalf("%s on a database with the meeting triggers: %v", write.name, err)
		}
		if after := generation(); moves && after <= before {
			t.Errorf("%s left the meeting at generation %d (was %d), want a new generation", write.name, after, before)
		}
	}
	var emptied int
	if err := store.DB().QueryRow(`SELECT count(*) FROM meeting_announcements WHERE meeting_id = 'm' AND notes_version = 2 AND emptied = 1`).Scan(&emptied); err != nil || emptied != 1 {
		t.Errorf("the version the refinement emptied has %d announcement records (%v), want 1", emptied, err)
	}
}
