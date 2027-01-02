package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type runnerStore struct {
	mu sync.Mutex
	actStore
}

//nolint:gocritic // Store takes VoiceItem by value.
func (s *runnerStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.actStore.AddVoiceItem(item)
}
func (s *runnerStore) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.actStore.SetVoiceItem(id, u)
}
func (s *runnerStore) SetVoiceItemText(id int64, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rows {
		if s.rows[i].ID == id && s.rows[i].Kind == "said" {
			s.rows[i].Text = text
		}
	}
	return nil
}
func (s *runnerStore) VoiceItems(id string) ([]storage.VoiceItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.actStore.VoiceItems(id)
}

// runnerWriter takes each comment on writes; while release is set, each
// comment then waits for it to close.
type runnerWriter struct {
	actWriter
	writes  chan string
	release chan struct{}
	refusal error
}

func (w *runnerWriter) Comment(_ context.Context, key, body string) (dispatch.Created, error) {
	w.writes <- key
	if w.release != nil {
		<-w.release
	}
	if w.refusal != nil {
		return dispatch.Created{}, w.refusal
	}
	return dispatch.Created{Key: key, Link: "dispatch://" + key + "/comment/c1"}, nil
}

type runnerRig struct {
	set    *Set
	store  *runnerStore
	writer *runnerWriter
}

func newRunnerRig(t *testing.T) *runnerRig {
	t.Helper()
	r := &runnerRig{store: &runnerStore{}, writer: &runnerWriter{writes: make(chan string, 4)}}
	r.set = New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: r.writer, Store: r.store})
	return r
}

// comment runs call id, a comment on LINUX-1622.
func (r *runnerRig) comment(ctx context.Context, id string) Result {
	return r.set.Run(ctx, Call{ID: id, Name: "comment", Args: json.RawMessage(`{"issue":"LINUX-1622","body":"body"}`), SessionID: "meeting", Exchange: 1})
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out")
		var zero T
		return zero
	}
}

func TestARefusedWriteTellsTheVoiceAndRecordsTheCode(t *testing.T) {
	r := newRunnerRig(t)
	r.writer.refusal = &dispatch.Refusal{Code: "DENIED", Status: 403}
	got := r.comment(context.Background(), "one")
	receive(t, r.writer.writes)
	if got.Status != StatusError || !strings.Contains(got.Output, "Dispatch refused the write: DENIED") {
		t.Fatalf("result %+v: want an error naming DENIED", got)
	}
	rows, _ := r.store.VoiceItems("meeting")
	if len(rows) != 1 || rows[0].Status != "error" || rows[0].Reason != "Dispatch refused the write (HTTP 403, DENIED)" {
		t.Fatalf("rows %+v", rows)
	}
}

// TestAWriteCancelledBeforeItIsSentWritesNothing: a consent event (its
// call's context ends) or the voice's withdrawal of the call (Cancel) while
// put_notes still summarizes the meeting stops the write before it reaches
// Dispatch. The control lets the summary finish: the notes are written.
func TestAWriteCancelledBeforeItIsSentWritesNothing(t *testing.T) {
	for _, tc := range []struct{ name, stop, status, reason string }{
		{"a pause", "pause", "cancelled", "paused"},
		{"the voice withdraws the call", "withdraw", "cancelled", ""},
		{"control: nothing stops it", "", "ok", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunnerRig(t)
			ctx, pause := context.WithCancel(context.Background())
			t.Cleanup(pause)
			r.set.actConfig.Summarize = func(summaryCtx context.Context, _, _ string) (string, error) {
				switch tc.stop {
				case "pause":
					pause()
				case "withdraw":
					r.set.Cancel("notes")
				}
				return "notes", summaryCtx.Err()
			}
			got := r.set.Run(ctx, Call{ID: "notes", Name: "put_notes", Args: json.RawMessage(`{"issue":"LINUX-1622"}`), SessionID: "meeting", Exchange: 1})
			rows, _ := r.store.VoiceItems("meeting")
			if len(rows) != 1 || rows[0].Status != tc.status || rows[0].Reason != tc.reason {
				t.Fatalf("result %+v, rows %+v: want the row %s (%s)", got, rows, tc.status, tc.reason)
			}
			wrote := len(r.writer.writes)
			if (tc.stop == "") != (wrote == 1) {
				t.Fatalf("Dispatch took %d comments", wrote)
			}
		})
	}
}

// sentWriter takes each comment, and then answers only once its request's
// context ends: Dispatch may have committed it, and its reply never came.
type sentWriter struct {
	actWriter
	sent chan struct{}
}

func (w *sentWriter) Comment(ctx context.Context, _, _ string) (dispatch.Created, error) {
	w.sent <- struct{}{}
	<-ctx.Done()
	return dispatch.Created{}, ctx.Err()
}

// TestAWriteCancelledAfterItIsSentReadsUnknown: the voice withdraws a comment
// whose request already went to Dispatch, before Dispatch answered. The
// comment may be written, so its row reads unknown, not cancelled, and undo
// says it cannot tell and names the issue, rather than that nothing was
// written (Sol's review of #316, finding 2).
func TestAWriteCancelledAfterItIsSentReadsUnknown(t *testing.T) {
	store, writer := &runnerStore{}, &sentWriter{sent: make(chan struct{}, 1)}
	set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: writer, Store: store})
	result := make(chan Result, 1)
	go func() {
		result <- set.Run(context.Background(), Call{ID: "one", Name: "comment", Args: json.RawMessage(`{"issue":"LINUX-1622","body":"body"}`), SessionID: "meeting", Exchange: 1})
	}()
	receive(t, writer.sent)
	set.Cancel("one")
	if got := receive(t, result); got.Status != StatusCancelled {
		t.Fatalf("result %+v: want the call cancelled", got)
	}
	rows, _ := store.VoiceItems("meeting")
	if len(rows) != 1 || rows[0].Status != string(StatusUnknown) {
		t.Fatalf("rows %+v: want the comment's row unknown", rows)
	}
	undo := set.Run(context.Background(), Call{ID: "two", Name: "undo", Args: json.RawMessage(`{"act":"` + rows[0].Act + `"}`), SessionID: "meeting", Exchange: 1})
	if undo.Status != StatusRefused || !strings.Contains(undo.Output, "cannot tell whether it was written") ||
		!strings.Contains(undo.Output, "LINUX-1622") || strings.Contains(undo.Output, "nothing was written") {
		t.Fatalf("undo %+v: want it refused, saying Wispr cannot tell and naming LINUX-1622", undo)
	}
}

// A second call with the ID of a write still running is refused, and the
// write is made once.
func TestADuplicateOfARunningWriteIsRefused(t *testing.T) {
	r := newRunnerRig(t)
	r.writer.release = make(chan struct{})
	first := make(chan Result, 1)
	go func() { first <- r.comment(context.Background(), "same") }()
	receive(t, r.writer.writes)
	duplicate := r.comment(context.Background(), "same")
	close(r.writer.release)
	if got := receive(t, first); got.Status != StatusOK || duplicate.Status != StatusRefused {
		t.Fatalf("first %+v duplicate %+v: want ok and refused", got, duplicate)
	}
	if len(r.writer.writes) != 0 {
		t.Fatal("the duplicate wrote a comment")
	}
}
