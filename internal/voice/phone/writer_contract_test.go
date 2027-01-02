package phone

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

const recording = "test-recording"

func withBothWriters(t *testing.T, check func(*testing.T, tools.Writer, *standIn)) {
	t.Helper()
	for _, kind := range []string{"unit", "person"} {
		t.Run(kind, func(t *testing.T) {
			d := newStandIn()
			f := testFunctions(t, d)
			var writer tools.Writer = personWriter{f}
			if kind == "unit" {
				client, err := dispatch.NewClient(f.cfg.Dispatch.base, "token", nil)
				if err != nil {
					t.Fatal(err)
				}
				client.SetActorSource(func() string { return "test-session" })
				writer = client
			}
			check(t, writer, d)
		})
	}
}

func runRecorded(ctx context.Context, s *tools.Set, id, name, args, heard string) tools.Result {
	return s.Run(ctx, tools.Call{ID: id, Name: name, Args: json.RawMessage(args), SessionID: recording, Exchange: 1, Heard: heard})
}

func TestBothWritersRecordHeldAndRefusedActs(t *testing.T) {
	withBothWriters(t, func(t *testing.T, w tools.Writer, d *standIn) {
		store := &tools.MemoryStore{}
		s := tools.New(&tools.Config{Writer: w, Store: store})
		release := make(chan struct{})
		entered := make(chan struct{})
		d.fail = func(_ http.ResponseWriter, _ *http.Request) bool {
			close(entered)
			<-release
			return false
		}
		finished := make(chan tools.Result, 1)
		go func() {
			finished <- runRecorded(t.Context(), s, "held", "comment", `{"issue":"WORK-1","body":"note"}`, "")
		}()
		defer func() { close(release); <-finished }()
		<-entered
		if r := runRecorded(t.Context(), s, "refused", "comment", `{"issue":"WORK-1"}`, ""); r.Status != tools.StatusRefused {
			t.Fatalf("comment without body = %+v", r)
		}
		rows, err := store.VoiceItems(recording)
		if err != nil {
			t.Fatal(err)
		}
		var statuses []string
		for i := range rows {
			statuses = append(statuses, rows[i].Status)
		}
		if want := []string{"held", "refused"}; !slices.Equal(statuses, want) {
			t.Fatalf("record status = %q, want %q", statuses, want)
		}
	})
}

func TestBothWritersStopAtACommittedRecordingDeletion(t *testing.T) {
	withBothWriters(t, func(t *testing.T, w tools.Writer, d *standIn) {
		store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if err := store.CreateSession(recording, time.Now()); err != nil {
			t.Fatal(err)
		}
		s := tools.New(&tools.Config{Writer: w, Store: store})
		const comment = `{"issue":"WORK-1","body":"note"}`
		if r := runRecorded(t.Context(), s, "live", "comment", comment, ""); r.Status != tools.StatusOK || len(d.took()) != 1 {
			t.Fatalf("live recording control = %+v, writes %+v", r, d.took())
		}
		if err := store.EndSession(recording, time.Now(), "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := store.DeleteSession(recording, t.TempDir()); err != nil {
			t.Fatal(err)
		}
		if r := runRecorded(t.Context(), s, "late", "comment", comment, ""); r.Status == tools.StatusOK || len(d.took()) != 1 {
			t.Fatalf("act reached Dispatch after deletion: %+v, writes %+v", r, d.took())
		}
	})
}

func TestBothWritersFileOnceOnYesAndUndoThatIssue(t *testing.T) {
	withBothWriters(t, func(t *testing.T, w tools.Writer, d *standIn) {
		store := &tools.MemoryStore{}
		s := tools.New(&tools.Config{Writer: w, Store: store, NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			if q.Asked != "" && q.Answer == "Yes." {
				return tools.ProjectNamed, nil
			}
			return tools.ProjectUnsure, nil
		}})
		const args = `{"project":"WORK","title":"Broken latch"}`
		const order = "Please file an issue for the latch that does not work."
		if r := runRecorded(t.Context(), s, "unclear", "file_issue", args, order); r.Status != tools.StatusRefused || len(d.took()) != 0 {
			t.Fatalf("before yes: %+v, writes %+v", r, d.took())
		}
		for _, id := range []string{"yes", "same-yes"} {
			_ = runRecorded(t.Context(), s, id, "file_issue", args, order+" Yes.")
		}
		if got := d.took(); len(got) != 1 || got[0].Path != "/issues" {
			t.Fatalf("one yes must file one issue: %+v", got)
		}
		if r := runRecorded(t.Context(), s, "none", "undo", `{}`, ""); r.Status != tools.StatusRefused {
			t.Fatalf("room undo without an act = %+v", r)
		}
		if r := runRecorded(t.Context(), s, "take-back", "undo", `{"act":"a2"}`, ""); r.Status != tools.StatusOK {
			t.Fatalf("take back the filing: %+v", r)
		}
		got := d.took()
		var closed []string
		for _, write := range got {
			if strings.HasSuffix(write.Path, "/status-change") && write.Body["status"] == "done" {
				closed = append(closed, write.Path)
			}
		}
		if !slices.Equal(closed, []string{"/issues/WORK-7/status-change"}) {
			t.Fatalf("closed %q, want exactly the issue filed", closed)
		}
	})
}

func TestUnsentFilingContinuesOnlyOnTheOwnLine(t *testing.T) {
	withBothWriters(t, func(t *testing.T, w tools.Writer, d *standIn) {
		keep := strings.HasSuffix(t.Name(), "/person")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := tools.New(&tools.Config{Writer: w, Store: &tools.MemoryStore{}, KeepWrites: keep,
			NamesProject: func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
				cancel()
				return tools.ProjectNamed, nil
			}})
		r := runRecorded(ctx, s, "file", "file_issue", `{"project":"WORK","title":"Broken latch"}`, "File in WORK.")
		if keep {
			if r.Status != tools.StatusOK || len(d.took()) != 1 {
				t.Fatalf("own-line filing: %+v, writes %+v", r, d.took())
			}
		} else if r.Status != tools.StatusCancelled || len(d.took()) != 0 {
			t.Fatalf("room filing: %+v, writes %+v", r, d.took())
		}
	})
}
