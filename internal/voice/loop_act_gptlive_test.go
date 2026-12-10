package voice_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

type liveActStore struct {
	mu   sync.Mutex
	rows []storage.VoiceItem
}

func (*liveActStore) SegmentsBetween(string, time.Time, time.Time) ([]transcribe.Segment, error) {
	return nil, nil
}
func (*liveActStore) PastMeetings(string, int) ([]storage.PastMeeting, error) { return nil, nil }

//nolint:gocritic // Store takes VoiceItem by value.
func (s *liveActStore) AddVoiceItem(row storage.VoiceItem) (int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row.ID = int64(len(s.rows) + 1)
	s.rows = append(s.rows, row)
	return row.ID, true, nil
}
func (s *liveActStore) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.Status != "" {
		s.rows[id-1].Status = u.Status
	}
	if u.Link != "" {
		s.rows[id-1].Link = u.Link
	}
	if u.Reason != "" {
		s.rows[id-1].Reason = u.Reason
	}
	if u.Text != "" {
		s.rows[id-1].Text = u.Text
	}
	return nil
}
func (s *liveActStore) SetVoiceItemText(id int64, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows[id-1].Kind == "said" {
		s.rows[id-1].Text = text
	}
	return nil
}
func (s *liveActStore) VoiceItems(string) ([]storage.VoiceItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storage.VoiceItem(nil), s.rows...), nil
}

type liveActWriter struct{ writes chan struct{} }

func (w *liveActWriter) CreateIssue(context.Context, dispatch.NewIssue) (dispatch.Created, error) {
	w.writes <- struct{}{}
	return dispatch.Created{Key: "LINUX-1622"}, nil
}
func (w *liveActWriter) Comment(context.Context, string, string) (dispatch.Created, error) {
	w.writes <- struct{}{}
	return dispatch.Created{Key: "LINUX-1622"}, nil
}
func (w *liveActWriter) OpenAsk(context.Context, string, dispatch.NewAsk) (dispatch.Created, error) {
	w.writes <- struct{}{}
	return dispatch.Created{Key: "LINUX-1622"}, nil
}
func (*liveActWriter) DeleteComment(context.Context, string) error      { return nil }
func (*liveActWriter) RetractAsk(context.Context, string) error         { return nil }
func (*liveActWriter) CloseIssue(context.Context, string, string) error { return nil }

type liveActSpeaker struct {
	said chan string
	gate <-chan struct{}
}

func (s *liveActSpeaker) Say(ctx context.Context, text string) (monoclock.Stamp, error) {
	s.said <- text
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			return monoclock.Stamp{}, ctx.Err()
		}
	}
	return monoclock.Now(), nil
}

type observedActTools struct {
	*tools.Set
	calls chan tools.Call
}

//nolint:gocritic // Tools takes Call by value.
func (s *observedActTools) Run(ctx context.Context, call tools.Call) tools.Result {
	s.calls <- call
	return s.Set.Run(ctx, call)
}

// The real GPT-Live session delegates into the real function set and its act
// runner. If Busy is ignored, the loop mutes during the read-back window.
func TestAWriteWindowKeepsTheExchangeOpen(t *testing.T) {
	store := &liveActStore{}
	writer := &liveActWriter{writes: make(chan struct{}, 1)}
	speaker := &liveActSpeaker{said: make(chan string, 2)}
	set := tools.New(&tools.Config{Store: store, Writer: writer, Speak: speaker})
	r := newLiveRig(t, func(r *liveRig) { r.actTools = set })
	c := r.wake("write a comment on LINUX-1622")
	c.DelegationCreated("d1", "r1")
	c.FunctionCall("d1", "c1", "comment", json.RawMessage(`{"issue":"LINUX-1622","body":"details"}`))
	select {
	case <-speaker.said:
	case <-time.After(liveWait):
		t.Fatal("readback did not play")
	}
	c.waitFor(t, "function result", gptlivetest.ResponseItemCreate, 1)
	c.ResponseCompleted("d1")
	r.clock.Advance(20 * time.Second)
	c.noneOf(t, "act window", gptlivetest.SessionMute, 100*time.Millisecond)
	if !set.Busy() {
		t.Fatal("control: the runner was not in its window")
	}
	r.closeGate()
	waitUntil(t, "consent to cancel act", func() bool { return !set.Busy() })
	select {
	case <-writer.writes:
		t.Fatal("pause let Dispatch write")
	default:
	}
	rows, _ := store.VoiceItems("sess-1")
	if len(rows) != 1 || rows[0].Status != "cancelled" || rows[0].Reason != "paused" {
		t.Fatalf("write row %+v", rows)
	}
}

func TestTheReadbackEchoIsNotHeardByARealGPTLiveCall(t *testing.T) {
	store := &liveActStore{}
	writer := &liveActWriter{writes: make(chan struct{}, 2)}
	gate := make(chan struct{})
	speaker := &liveActSpeaker{said: make(chan string, 2), gate: gate}
	set := &observedActTools{Set: tools.New(&tools.Config{Store: store, Writer: writer, Speak: speaker}), calls: make(chan tools.Call, 2)}
	r := newLiveRig(t, func(r *liveRig) { r.actTools = set })
	c := r.wake("write a comment")
	c.DelegationCreated("d1", "r1")
	c.FunctionCall("d1", "c1", "comment", json.RawMessage(`{"issue":"LINUX-1622","body":"first"}`))
	select {
	case <-set.calls:
	case <-time.After(liveWait):
		t.Fatal("first call missing")
	}
	var sentence string
	select {
	case sentence = <-speaker.said:
	case <-time.After(liveWait):
		t.Fatal("readback missing")
	}
	r.clock.Advance(3 * time.Second)
	r.hear(sentence)
	c.FunctionCall("d1", "c2", "comment", json.RawMessage(`{"issue":"LINUX-1622","body":"second"}`))
	select {
	case call := <-set.calls:
		if strings.Contains(call.Heard, "Say cancel") || !strings.Contains(call.Heard, "write a comment") {
			t.Fatalf("call heard %q", call.Heard)
		}
	case <-time.After(liveWait):
		t.Fatal("second call missing")
	}
	r.closeGate()
	close(gate)
}
