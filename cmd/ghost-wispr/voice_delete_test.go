package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// lateCallVoice opens one session for each exchange, which goes on after its
// recording ended while it has work pending.
type lateCallVoice struct{ opened chan *lateCallConversation }

func (*lateCallVoice) Engine() string     { return "test" }
func (*lateCallVoice) KeepsSession() bool { return false }
func (v *lateCallVoice) Open(context.Context, *voice.Start) (voice.Conversation, error) {
	c := &lateCallConversation{
		lateIntegrationConversation: &lateIntegrationConversation{events: make(chan voice.TalkEvent), muted: make(chan struct{}, 1)},
		answers:                     make(chan tools.Result, 4),
	}
	v.opened <- c
	return c, nil
}

// lateCallConversation keeps the answers it gets. Its events have no buffer.
type lateCallConversation struct {
	*lateIntegrationConversation
	answers chan tools.Result
}

func (c *lateCallConversation) Answer(_ context.Context, _ string, r tools.Result) error {
	c.answers <- r
	return nil
}

// call makes a function call, and returns once the loop has handled it: the loop
// takes the next event, which withdraws no call, only then.
func (c *lateCallConversation) call(t *testing.T) {
	t.Helper()
	c.send(t, &voice.TalkEvent{Kind: voice.Call, Call: tools.Call{ID: "late", Name: "dispatch_read", Args: json.RawMessage(`{}`)}})
	c.taken(t)
}

// taken returns once the loop has this conversation, and has taken the events before. Open
// gives the conversation to the test before it gives it to the loop.
func (c *lateCallConversation) taken(t *testing.T) {
	t.Helper()
	c.send(t, &voice.TalkEvent{Kind: voice.Cancelled, CallID: "none"})
}

func (c *lateCallConversation) send(t *testing.T, e *voice.TalkEvent) {
	t.Helper()
	select {
	case c.events <- *e:
	case <-time.After(testWait):
		t.Fatal("the loop did not take the voice's event")
	}
}

// ranTools is a function set that says which recording each function ran for.
type ranTools struct{ ran chan string }

func (ranTools) Functions() []tools.Function { return []tools.Function{{Name: "dispatch_read"}} }
func (ranTools) Sending() bool               { return false }
func (ranTools) Cancel(string)               {}

//nolint:gocritic // hugeParam: voice.Tools passes the call by value.
func (f ranTools) Run(_ context.Context, c tools.Call) tools.Result {
	f.ran <- c.SessionID
	return tools.Result{Status: tools.StatusOK, Output: `{"ok":true}`}
}

// wantRuns fails unless the functions ran for want: each comes soon, and no other
// within a tenth of a second.
func (f ranTools) wantRuns(t *testing.T, when string, want ...string) {
	t.Helper()
	var got []string
	for range want {
		select {
		case id := <-f.ran:
			got = append(got, id)
		case <-time.After(testWait):
		}
	}
	select {
	case id := <-f.ran:
		got = append(got, id)
	case <-time.After(100 * time.Millisecond):
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s, functions ran for the recordings %q, want %q", when, got, want)
	}
}

// lateCaller is a voice whose exchange began in recording id, which has ended. It
// still works, so it can make a call.
func lateCaller(t *testing.T, store *storage.SQLiteStore, id string) (*voiceLink, *lateCallConversation, ranTools) {
	t.Helper()
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = out.Close() })
	v, functions := &lateCallVoice{opened: make(chan *lateCallConversation, 1)}, ranTools{ran: make(chan string, 4)}
	var ended atomic.Bool
	link := &voiceLink{}
	link.set(voice.NewLoop(&voice.LoopConfig{
		Voice: func() (voice.Voice, error) { return v, nil }, Tools: functions, Recorder: store,
		Session: func() string {
			if ended.Load() {
				return ""
			}
			return id
		},
		Output: out, Tap: voice.NewTap(), Detector: transcript.New([]string{"Wispr"}), Logf: t.Logf,
	}))
	t.Cleanup(link.Close)
	link.OnTranscript(roomResult("Wispr, what is happening?"))
	select {
	case c := <-v.opened:
		ended.Store(true)
		link.SessionEnded(id)
		return link, c, functions
	case <-time.After(testWait):
		t.Fatal("control: the wake opened no session of the voice")
		return nil, nil, functions
	}
}

// answered is the next answer the voice gets.
func (c *lateCallConversation) answered(t *testing.T) tools.Result {
	t.Helper()
	select {
	case r := <-c.answers:
		return r
	case <-time.After(testWait):
		t.Fatal("the voice got no answer to its call")
		return tools.Result{}
	}
}

// callingStore is a store whose voice makes a call during a delete: in, as the delete
// has its hold, or after, as the sessions are deleted and before the loop is told.
type callingStore struct {
	*storage.SQLiteStore
	in, after func()
}

func (s callingStore) SetSessionDeleteHooks(hold func([]string) func(), deleted func([]string)) {
	s.SQLiteStore.SetSessionDeleteHooks(func(ids []string) func() {
		release := hold(ids)
		if s.in != nil {
			s.in()
		}
		return release
	}, func(ids []string) {
		if s.after != nil {
			s.after()
		}
		deleted(ids)
	})
}

// TestNoFunctionStartsBetweenADeleteAndItsNotice fails if a function of a recording
// starts after the store deleted that recording, before the voice is told: a call that
// the voice makes then must wait, and is refused once the voice is told. It fails too
// if a delete that fails loses a call that waited for it, or if the delete of another
// recording holds the call. The store, the DELETE route, the GC's pass and the voice's
// loop are the real ones, wired as main wires them (wireVoiceSessionHooks). The
// recording is a source of the merged one that is deleted, so its own ID is not the one
// in the request.
func TestNoFunctionStartsBetweenADeleteAndItsNotice(t *testing.T) {
	runParallel(t)
	const source, merged, another = "20261116140449", "20261116140449-merged", "20261116150000"
	refused := voice.Refusal("its meeting was deleted")
	for _, tc := range []struct {
		name, deleted string
		fails         bool
	}{
		{"the recording is deleted", merged, false},
		{"the delete fails", merged, true},
		{"control: another recording is deleted", another, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := voiceStore(t)
			started := time.Date(2026, 11, 16, 14, 4, 49, 0, time.UTC)
			for i, id := range []string{source, "20261116141316", another} {
				at := started.Add(time.Duration(i) * 10 * time.Minute)
				if err := store.CreateSession(id, at); err != nil {
					t.Fatal(err)
				}
				if err := store.EndSession(id, at.Add(5*time.Minute), "", ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.MergeSessions(merged, []string{source, "20261116141316"}, started, started.Add(15*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if tc.fails {
				if _, err := store.DB().Exec(`CREATE TRIGGER no_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'no delete'); END`); err != nil {
					t.Fatal(err)
				}
			}
			link, c, functions := lateCaller(t, store, source)
			calling, called := callingStore{SQLiteStore: store}, false
			if tc.fails {
				calling.in = func() {
					called = true
					c.call(t)
					functions.wantRuns(t, "during the delete")
				}
			} else {
				calling.after = func() {
					called = true
					if _, err := store.GetSession(tc.deleted); err == nil {
						t.Errorf("control: session %s is still in the store", tc.deleted)
					}
					c.call(t)
					if tc.deleted == another {
						functions.wantRuns(t, "after the delete, before the voice is told", source)
					} else {
						functions.wantRuns(t, "after the delete, before the voice is told")
					}
				}
			}
			wireVoiceSessionHooks(&sessionHookHolder{}, calling, link)
			cfgStore, _, err := config.NewStore("")
			if err != nil {
				t.Fatal(err)
			}
			if err := cfgStore.Update(func(cfg *config.Config) { cfg.AudioDir = t.TempDir() }); err != nil {
				t.Fatal(err)
			}
			handler, err := piHandler(fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok")}}, server.NewHub(), store, &server.ControlHooks{}, "", nil, cfgStore)
			if err != nil {
				t.Fatal(err)
			}
			recorder, want := httptest.NewRecorder(), http.StatusNoContent
			if tc.fails {
				want = http.StatusInternalServerError
			}
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/api/sessions/"+tc.deleted, nil))
			if recorder.Code != want {
				t.Fatalf("control: DELETE /api/sessions/%s = %d %s, want %d", tc.deleted, recorder.Code, recorder.Body.String(), want)
			}
			if !called {
				t.Fatal("the delete did not hold the voice, or did not tell it of the deletion, so the voice made no call")
			}
			got := c.answered(t)
			switch {
			case tc.fails:
				functions.wantRuns(t, "after the delete failed", source)
				fallthrough
			case tc.deleted == another:
				if got.Status != tools.StatusOK {
					t.Errorf("the voice got %+v, want the function's result", got)
				}
			default:
				functions.wantRuns(t, "after the voice was told")
				if got != refused {
					t.Errorf("the voice got %+v, want the refusal %+v", got, refused)
				}
			}
		})
	}

	t.Run("the GC deletes the recording", func(t *testing.T) {
		const old = "20261001130000"
		store, cfg := recordingMismatchSession(t, old)
		link, c, functions := lateCaller(t, store, old)
		told := false
		wireVoiceSessionHooks(&sessionHookHolder{}, callingStore{SQLiteStore: store, after: func() {
			told = true
			c.call(t)
			functions.wantRuns(t, "after the GC's delete, before the voice is told")
		}}, link)
		if _, err := runGCPass(deletionNoticeGCStore{SQLiteStore: store, hub: server.NewHub()}, &cfg, &recordingMismatchSyncer{matches: true}, &gcHealth{}, newWarningsRegistry(), slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetSession(old); err == nil {
			t.Fatal("control: the GC deleted no session")
		}
		if !told {
			t.Fatal("the GC's delete did not tell the voice, so the voice made no call")
		}
		if got := c.answered(t); got != refused {
			t.Errorf("the voice got %+v, want the refusal %+v", got, refused)
		}
		functions.wantRuns(t, "after the voice was told")
	})
}
