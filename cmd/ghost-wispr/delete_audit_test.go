package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// The messages of the two lines a session delete leaves, as a reader of the
// unit's journal greps for them. They are written out here, not read from
// the code, so a change of either line's form fails this test.
const (
	deletedLine   = "SESSION-DELETED"
	deletedByLine = "SESSION-DELETED-BY"
)

// TestTheAgeDeleteNamesEveryRemovedRowInTheJournal fails if an age delete of
// a merged set accounts for some of the rows it removed and not others. It
// runs the pass the unit runs, over a real store: a session the age policy
// takes with its two merged sources must leave both lines for each of the
// three rows, with the counts the database held and by=gc.
//
// The gc package's own test of this uses a mock store, so it cannot see a
// pass that names only the session the policy chose. This one can.
func TestTheAgeDeleteNamesEveryRemovedRowInTheJournal(t *testing.T) {
	const top = "20261001130000"
	store, cfg := recordingMismatchSession(t, top)
	old := time.Now().UTC().Add(-45 * 24 * time.Hour)
	for i, id := range []string{"20261001110000", "20261001120000"} {
		if err := store.CreateSession(id, old); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateTitle(id, "spokentitle"+id); err != nil {
			t.Fatal(err)
		}
		for n := range i + 1 {
			if err := store.AppendSegment(id, transcribe.Segment{Text: "spokensegment", Timestamp: old.Add(time.Duration(n) * time.Second)}); err != nil {
				t.Fatal(err)
			}
		}
		from, to := old, old.Add(time.Second)
		if _, _, err := store.AddVoiceItem(storage.VoiceItem{SessionID: id, Exchange: 1, At: old, HeardFrom: &from, HeardTo: &to, Kind: "heard", Text: "spokenvoice"}); err != nil {
			t.Fatal(err)
		}
		mp3 := filepath.Join(cfg.AudioDir, id+".mp3")
		if err := os.WriteFile(mp3, []byte("a"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, old.Add(time.Minute), mp3, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().Exec(`UPDATE sessions SET status = 'merged', merged_into = ?, audio_path = '' WHERE id = ?`, top, id); err != nil {
			t.Fatal(err)
		}
	}

	// What the delete is about to remove, read from the database itself.
	type rowCounts struct{ segments, voice int }
	want := map[string]rowCounts{}
	rows, err := store.DB().Query(`SELECT id,
		(SELECT count(*) FROM segments WHERE session_id = sessions.id),
		(SELECT count(*) FROM voice_record WHERE session_id = sessions.id) FROM sessions`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var counts rowCounts
		if err := rows.Scan(&id, &counts.segments, &counts.voice); err != nil {
			t.Fatal(err)
		}
		want[id] = counts
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(want) != 3 {
		t.Fatalf("the store holds %d sessions, not the 3 the test seeded, so this check reads nothing: %v", len(want), want)
	}

	var out bytes.Buffer
	logger := logging.New(&out, slog.LevelError)
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })

	deleted, err := runGCPass(deletionNoticeGCStore{SQLiteStore: store, hub: server.NewHub()}, &cfg,
		&recordingMismatchSyncer{matches: true}, &gcHealth{}, newWarningsRegistry(), logger)
	t.Logf("the pass deleted %v (error %v)", deleted, err)
	var left int
	if err := store.DB().QueryRow(`SELECT count(*) FROM sessions`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("the pass left %d of 3 rows, so it did not delete the set and this check reads nothing", left)
	}

	what, who := map[string]int{}, map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		record := map[string]any{}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("the journal line %q is no JSON: %v", line, err)
		}
		id, _ := record["session_id"].(string)
		switch record["message"] {
		case deletedLine:
			what[id]++
			if record["segments_deleted"] != float64(want[id].segments) || record["voice_records_deleted"] != float64(want[id].voice) {
				t.Errorf("the %s line of %s says %v segment and %v voice-record rows; the database held %+v",
					deletedLine, id, record["segments_deleted"], record["voice_records_deleted"], want[id])
			}
		case deletedByLine:
			who[id]++
			if record["by"] != "gc" || record["principal"] != "-" {
				t.Errorf("the %s line of %s says by=%v principal=%v; want gc and -", deletedByLine, id, record["by"], record["principal"])
			}
		}
	}
	for id := range want {
		if what[id] != 1 || who[id] != 1 {
			t.Errorf("session %s has %d %s and %d %s lines; want 1 and 1 (journal: %s)",
				id, what[id], deletedLine, who[id], deletedByLine, out.String())
		}
	}
	for _, word := range []string{"spokentitle", "spokensegment", "spokenvoice"} {
		if strings.Contains(out.String(), word) {
			t.Errorf("the journal holds %q, a word of the deleted meeting: %s", word, out.String())
		}
	}
}
