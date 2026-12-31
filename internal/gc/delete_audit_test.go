package gc

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// The message of the line that says who asked for a delete, as a reader of
// the unit's journal greps for it. It is written out here, not read from the
// code, so a change of the line's form fails this test.
const deletedByLine = "SESSION-DELETED-BY"

// TestTheAgeDeleteNamesItselfInTheJournal fails if the age delete removes a
// session without naming who removed it. The store writes what went; a
// reader matches this line to it by session_id and time, and a delete with
// no such line cannot be told from one a person asked for.
//
// The journal is read at log_level error, the level that drops an ordinary
// line, so a pass is the line being unleveled.
func TestTheAgeDeleteNamesItselfInTheJournal(t *testing.T) {
	store := &mockStore{
		sessions:   map[string]storage.Session{"s1": {ID: "s1", GDriveFolderID: "folder-s1"}},
		gcEligible: map[int][]string{30: {"s1"}},
	}
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logging.New(&out, slog.LevelError))
	t.Cleanup(func() { slog.SetDefault(previous) })

	deleted, err := New(store, Config{MaxAgeDays: 30, MaxAudioSizeMB: 1024, Drive: &driveFolders{}}).Run()
	if err != nil {
		t.Fatalf("gc run: %v", err)
	}
	if len(deleted) != 1 {
		t.Fatalf("the pass deleted %v; want one session, or the check reads nothing", deleted)
	}

	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		record := map[string]any{}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("the journal line %q is no JSON: %v", line, err)
		}
		if record["message"] == deletedByLine {
			lines = append(lines, record)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("%d %s lines for one age delete; want 1: %s", len(lines), deletedByLine, out.String())
	}
	for key, want := range map[string]any{"session_id": "s1", "by": "gc"} {
		if lines[0][key] != want {
			t.Errorf("the %s line has %s = %#v; want %#v (line: %v)", deletedByLine, key, lines[0][key], want, lines[0])
		}
	}
}
