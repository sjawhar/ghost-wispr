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
	"github.com/sjawhar/ghost-wispr/internal/voice"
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
func (s *liveActStore) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, from, to time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rows {
		item := &s.rows[i]
		if item.ID == id && item.Kind == "said" && item.Status == storage.VoiceDeliveryPending {
			item.Text, item.Status, item.Held = text, status, held
			item.Exchange, item.HeardFrom, item.HeardTo = exchange, &from, &to
			return true, nil
		}
	}
	return false, nil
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
	voice.RunParallel(t)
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
	voice.RunParallel(t)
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

// A real session and act runner must keep model audio held until the room
// cancels, without holding the incoming transcript that supplies the cancel.
func TestWriteWindowDropsModelAudioAndStillHearsCancel(t *testing.T) {
	voice.RunParallel(t)
	store := &liveActStore{}
	recorder := &liveHeldRecord{}
	writer := &liveActWriter{writes: make(chan struct{}, 1)}
	speaker := &liveActSpeaker{said: make(chan string, 2)}
	set := tools.New(&tools.Config{Store: store, Writer: writer, Speak: speaker})
	r := newLiveRig(t, func(r *liveRig) { r.actTools, r.rec = set, recorder })
	c := r.wake("write a comment")
	c.DelegationCreated("d1", "r1")
	c.FunctionCall("d1", "c1", "comment", json.RawMessage(`{"issue":"LINUX-1622","body":"details"}`))
	select {
	case sentence := <-speaker.said:
		if !strings.Contains(sentence, "Say cancel") {
			t.Fatalf("read-back does not name cancel: %q", sentence)
		}
	case <-time.After(liveWait):
		t.Fatal("read-back did not play")
	}
	c.waitFor(t, "read-back context", gptlivetest.SessionThinking, 1)
	if !c.obs.held() {
		t.Fatal("model audio was released during the cancellation window")
	}
	starts := r.voiceStarts()
	waitUntil(t, "the primary clock to reach 600 ms", func() bool { return c.PrimarySamples() >= 600*24 })
	key := c.timedText("The extra model sentence.", 600)
	c.QueueAudio(tone(100 * time.Millisecond))
	c.WaitSent(t)
	c.waitDelivery(t, key, voice.OutcomeUnknown)
	if got := r.voiceStarts(); got != starts {
		t.Fatalf("model audio started during the window: %d to %d", starts, got)
	}
	r.clock.Advance(time.Second)
	r.hear("cancel")
	select {
	case sentence := <-speaker.said:
		if sentence != "Cancelled" {
			t.Fatalf("outcome %q, want Cancelled", sentence)
		}
	case <-time.After(liveWait):
		t.Fatal("spoken cancel did not cancel the write")
	}
	waitUntil(t, "cancelled act to finish", func() bool { return !set.Busy() })
	select {
	case <-writer.writes:
		t.Fatal("cancelled write reached Dispatch")
	default:
	}
	waitUntil(t, "model audio released after cancel", func() bool { return !c.obs.held() })
	starts = r.voiceStarts()
	c.OutputAudio(tone(100 * time.Millisecond))
	waitUntil(t, "model audio after cancel", func() bool { return r.voiceStarts() > starts })
	if c.obs.count(voice.Said) == 0 {
		t.Fatal("control: the provisional act-held text did not reach the loop")
	}
	r.endSession()
	waitUntil(t, "the room question and unknown act-held words", func() bool {
		rows, _ := recorder.VoiceItems("sess-1")
		var heard, unknown bool
		for _, row := range rows {
			heard = heard || row.Kind == "heard"
			unknown = unknown || row.Kind == "said" && row.Text == "The extra model sentence." &&
				row.Status == storage.VoiceDeliveryUnknown && !row.Held
		}
		return heard && unknown
	})
	rows, _ := recorder.VoiceItems("sess-1")
	var found bool
	for _, row := range rows {
		if row.Kind == "said" && row.Text == "The extra model sentence." {
			found = row.Status == storage.VoiceDeliveryUnknown && !row.Held
		}
	}
	if !found {
		t.Fatalf("act-held text was not recorded as unknown: %+v", rows)
	}
}
