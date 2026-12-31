package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAJoinListensToAnActiveMeetingOnlyWhileItRecords fails if a session
// still marked active is named while it is not the one recording now, or
// while its recording closed before the join (ruling V2): a session the app
// stopped inside, or whose start failed, stays active until the next start
// retires it (RecoverStaleSessions), and an end that has closed the
// recording ends the session at that close time, so a join bound to either
// would read a range that answers with nothing, or end before it was made.
// The meeting recording now, whose recording has not closed (empty) or closed
// after the join, is named: the controls.
func TestAJoinListensToAnActiveMeetingOnlyWhileItRecords(t *testing.T) {
	for _, tc := range []struct {
		name   string
		closed time.Duration // when its recording closed, from the join; 0 for not closed
		live   bool          // it is the meeting recording now
		want   string
	}{
		{name: "live, not closed", live: true, want: "active"},
		{name: "live, closed after the join", closed: time.Minute, live: true, want: "active"},
		{name: "live, closed before the join", closed: -time.Minute, live: true},
		{name: "not live", live: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			startMeeting(t, store, "active", joinMade.Add(-5*time.Minute))
			if tc.closed != 0 {
				if err := store.RecordSessionClose("active", joinMade.Add(tc.closed)); err != nil {
					t.Fatalf("record when its recording closed: %v", err)
				}
			}
			live := ""
			if tc.live {
				live = "active"
			}
			session, ok := listensTo(t, store, joinMade, live)
			if session.ID != tc.want || ok != (tc.want != "") {
				t.Errorf("a join made at %s listens to %q (found %t); want %q", joinMade.Format(time.RFC3339), session.ID, ok, tc.want)
			}
		})
	}
}

// TestAJoinListensToTheLiveMeetingNotAnOlderOneStillActive fails if an older
// session still marked active, whose recording closed before the join, is
// named over the meeting recording now.
func TestAJoinListensToTheLiveMeetingNotAnOlderOneStillActive(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	startMeeting(t, store, "closed", joinMade.Add(-5*time.Minute))
	if err := store.RecordSessionClose("closed", joinMade.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	startMeeting(t, store, "live", joinMade.Add(-time.Minute))
	if session, ok := listensTo(t, store, joinMade, "live"); !ok || session.ID != "live" {
		t.Errorf("a join listens to %q (found %t); want \"live\", the meeting recording now", session.ID, ok)
	}
}

// TestAStaleSessionWithNothingOfAMeetingIsDiscarded fails if the start
// (RecoverStaleSessions) retires a session the app stopped inside, with no
// close time, no raw recording and no line, as an ended meeting: it is no
// meeting, so it is discarded. A session with a line, a raw recording, a
// saved recording that no session names yet (the kept recordings pass gives
// it to its session), or a close time, is ended as before: the controls.
func TestAStaleSessionWithNothingOfAMeetingIsDiscarded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		line   bool
		raw    bool
		saved  bool
		closed bool
		want   string
	}{
		{name: "nothing", want: SessionDiscarded},
		{name: "a line", line: true, want: SessionEnded},
		{name: "a raw recording", raw: true, want: SessionEnded},
		{name: "a saved recording", saved: true, want: SessionEnded},
		{name: "a close time", closed: true, want: SessionEnded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			audioDir := t.TempDir()
			const id = "20261229090000"
			started := time.Now().UTC().Add(-time.Hour)
			startMeeting(t, store, id, started)
			if tc.line {
				withALine(t, store, id)
			}
			if tc.raw {
				if err := os.WriteFile(recording.RawPath(audioDir, id), []byte("raw"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.saved {
				if err := os.WriteFile(filepath.Join(audioDir, id+".mp3"), []byte("saved"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.closed {
				if err := store.RecordSessionClose(id, started.Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
			}
			ids, err := store.RecoverStaleSessions(audioDir, "")
			if err != nil {
				t.Fatalf("RecoverStaleSessions: %v", err)
			}
			session, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if session.Status != tc.want || len(ids) != 1 || ids[0] != id {
				t.Errorf("the start retired the session as %q, and reported %v; want %q, and the session", session.Status, ids, tc.want)
			}
		})
	}
}

// TestAStaleSessionIsDiscardedOnlyOnceItsRecordingIsSeenAbsent fails if the
// start (RecoverStaleSessions) discards a session the app stopped inside,
// with no close time and no line, because it could not read the audio
// directory: a directory it may not read, or one that is not there (a
// recording drive that is not mounted), can hold the session's saved
// recording, and the kept recordings pass never gives a recording to a
// discarded session. Such a session is ended, as one whose recording is
// seen. A readable directory with no file of the session discards it still:
// the control.
func TestAStaleSessionIsDiscardedOnlyOnceItsRecordingIsSeenAbsent(t *testing.T) {
	const id = "20261229090000"
	for _, tc := range []struct {
		name string
		// audioDir makes the audio directory as the start finds it, under
		// root, and returns it.
		audioDir func(t *testing.T, root string) string
		want     string
	}{
		{name: "a directory the start may not read, which holds the saved recording", audioDir: func(t *testing.T, root string) string {
			t.Helper()
			saved := filepath.Join(root, id+".mp3")
			if err := os.WriteFile(saved, []byte("saved"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(root, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(root, 0o700); err != nil {
					t.Error(err)
					return
				}
				if _, err := os.Stat(saved); err != nil {
					t.Errorf("control: the saved recording is gone: %v", err)
				}
			})
			if _, err := os.ReadDir(root); err == nil {
				t.Skip("control: a directory with no permissions is still readable here, as it is to root, so this case cannot be made")
			} else if !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("control: reading the directory failed with %v, want permission denied", err)
			}
			return root
		}, want: SessionEnded},
		{name: "a directory that is not there", audioDir: func(_ *testing.T, root string) string {
			return filepath.Join(root, "not-mounted")
		}, want: SessionEnded},
		{name: "a readable directory with no file of the session", audioDir: func(_ *testing.T, root string) string {
			return root
		}, want: SessionDiscarded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			startMeeting(t, store, id, time.Now().UTC().Add(-time.Hour))
			audioDir := tc.audioDir(t, t.TempDir())
			ids, err := store.RecoverStaleSessions(audioDir, "")
			if err != nil {
				t.Fatalf("RecoverStaleSessions: %v", err)
			}
			session, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if session.Status != tc.want || len(ids) != 1 || ids[0] != id {
				t.Errorf("the start retired the session as %q, and reported %v; want %q, and the session", session.Status, ids, tc.want)
			}
		})
	}
}

// TestADiscardWritesWhatAnEndWrites fails if a discard of a session
// (DiscardSession) writes, besides the session's own row, other than what an
// end writes (EndSession): both retire the session, and whatever an end
// writes about the session's held results (clearHeldResults) must reach a
// discard too. On pull request #347's side, whose clearHeldResults also
// queues a notice for each held message an agent sent and the voice never
// said, this fails if the discard skips that seam: the notices table then
// grows on the end and not on the discard. Two sessions, each with one held
// reply; one is ended and one discarded, and the rows each write adds to
// every table but sessions are compared. The discarded session's held reply
// is held no more.
func TestADiscardWritesWhatAnEndWrites(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	for _, id := range []string{"ended", "discarded"} {
		startMeeting(t, store, id, joinMade)
		if _, _, err := store.AddVoiceItem(VoiceItem{
			SessionID: id, Exchange: 1, At: joinMade, Kind: "reply", Target: "agent",
			EventID: id + "-event", Text: "a held message", Held: true,
		}); err != nil {
			t.Fatalf("hold a reply of %s: %v", id, err)
		}
	}
	before := tableCounts(t, store)
	if err := store.EndSession("ended", joinMade.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	afterEnd := tableCounts(t, store)
	if err := store.DiscardSession("discarded"); err != nil {
		t.Fatal(err)
	}
	afterDiscard := tableCounts(t, store)
	for table := range afterDiscard {
		if table == "sessions" {
			continue
		}
		end, discard := afterEnd[table]-before[table], afterDiscard[table]-afterEnd[table]
		if end != discard {
			t.Errorf("the end wrote %d row(s) of %s and the discard wrote %d", end, table, discard)
		}
	}
	for _, id := range []string{"ended", "discarded"} {
		var held int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM voice_record WHERE session_id = ? AND held != 0`, id).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if held != 0 {
			t.Errorf("session %s keeps %d held result(s) once retired; nothing will say them now", id, held)
		}
	}
}

// withALine stores one line of session id, so the start does not retire it
// as an orphan (RecoverStaleSessions).
func withALine(t *testing.T, store *SQLiteStore, id string) {
	t.Helper()
	if err := store.AppendSegment(id, transcribe.Segment{Speaker: 0, Text: "a line", StartTime: 0, EndTime: 1}); err != nil {
		t.Fatalf("store a line of %s: %v", id, err)
	}
}

// tableCounts counts the rows of every table of the store.
func tableCounts(t *testing.T, store *SQLiteStore) map[string]int {
	t.Helper()
	rows, err := store.db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(tables) == 0 {
		t.Fatal("control: the store lists no table")
	}
	counts := make(map[string]int, len(tables))
	for _, table := range tables {
		var count int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM "` + table + `"`).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		counts[table] = count
	}
	return counts
}
