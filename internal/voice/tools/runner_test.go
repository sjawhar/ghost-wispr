package tools

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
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

type runnerWriter struct {
	actWriter
	writes  chan string
	refusal error
}

func (w *runnerWriter) Comment(_ context.Context, key, body string) (dispatch.Created, error) {
	w.writes <- key
	if w.refusal != nil {
		return dispatch.Created{}, w.refusal
	}
	return dispatch.Created{Key: key, Link: "dispatch://" + key + "/comment/c1"}, nil
}

type runnerSpeaker struct {
	sentences chan string
	release   chan time.Time
	mono      int64
}

func (s *runnerSpeaker) Say(ctx context.Context, text string) (monoclock.Stamp, error) {
	s.sentences <- text
	select {
	case at := <-s.release:
		return monoclock.Stamp{Wall: at, Mono: s.mono}, nil
	case <-ctx.Done():
		return monoclock.Stamp{}, ctx.Err()
	}
}

type runnerRig struct {
	set         *Set
	store       *runnerStore
	writer      *runnerWriter
	speaker     *runnerSpeaker
	windows     chan chan time.Time
	told        chan string
	holds       chan bool
	windowHolds chan bool
	sounds      chan struct{}
	cancel      context.CancelFunc
}

func newRunnerRig(t *testing.T) *runnerRig {
	t.Helper()
	r := &runnerRig{store: &runnerStore{}, writer: &runnerWriter{writes: make(chan string, 4)}, speaker: &runnerSpeaker{sentences: make(chan string, 8), release: make(chan time.Time, 8)}, windows: make(chan chan time.Time, 4), told: make(chan string, 8), holds: make(chan bool, 8), windowHolds: make(chan bool, 16), sounds: make(chan struct{}, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	t.Cleanup(cancel)
	r.set = New(&Config{Writer: r.writer, Store: r.store, Speak: r.speaker})
	r.set.actAfter = func(time.Duration) <-chan time.Time { ch := make(chan time.Time, 1); r.windows <- ch; return ch }
	r.set.SetActHooks(ActHooks{Context: ctx, HoldVoiceAudio: func(v bool) { r.holds <- v }, HoldCancelWindow: func(v bool) { r.windowHolds <- v }, OwnSpeech: func(string) {}, Tell: func(_ context.Context, text string) error { r.told <- text; return nil }, ErrorSound: func(_, _ string) { r.sounds <- struct{}{} }})
	return r
}
func (r *runnerRig) enqueue(t *testing.T, id string) {
	t.Helper()
	result := r.set.Run(context.Background(), Call{ID: id, Name: "comment", Args: json.RawMessage(`{"issue":"LINUX-1622","body":"body"}`), SessionID: "meeting", Exchange: 1})
	if result.Status != StatusHeld {
		t.Fatal(result)
	}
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
func (r *runnerRig) readback(t *testing.T) (time.Time, chan time.Time) {
	t.Helper()
	text := receive(t, r.speaker.sentences)
	if !strings.Contains(text, "Say cancel") {
		t.Fatalf("readback %q", text)
	}
	if !receive(t, r.holds) {
		t.Fatal("not held")
	}
	end := time.Now()
	r.speaker.release <- end
	if receive(t, r.holds) {
		t.Fatal("not released")
	}
	if got := receive(t, r.told); got != "Wispr said to the room: "+text {
		t.Fatal(got)
	}
	return end, receive(t, r.windows)
}
func (r *runnerRig) finishSentence(t *testing.T, want string) {
	t.Helper()
	if got := receive(t, r.speaker.sentences); got != want {
		t.Fatalf("sentence %q want %q", got, want)
	}
	if !receive(t, r.holds) {
		t.Fatal("not held")
	}
	r.speaker.release <- time.Now()
	if receive(t, r.holds) {
		t.Fatal("not released")
	}
	if got := receive(t, r.told); got != "Wispr said to the room: "+want {
		t.Fatal(got)
	}
}

func TestActWindowHoldSurvivesUntilTimeoutCancelOrPause(t *testing.T) {
	for _, ending := range []string{"timeout", "cancel", "pause"} {
		t.Run(ending, func(t *testing.T) {
			r := newRunnerRig(t)
			r.enqueue(t, "one")
			end, window := r.readback(t)
			select {
			case held := <-r.windowHolds:
				if !held {
					t.Fatal("window hold was not acquired")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("window hold was not acquired")
			}
			select {
			case v := <-r.windowHolds:
				t.Fatalf("window hold changed before the outcome: %t", v)
			default:
			}
			switch ending {
			case "timeout":
				window <- end.Add(10 * time.Second)
			case "cancel":
				r.set.Heard("cancel", end.Add(time.Second))
			case "pause":
				r.cancel()
			}
			if receive(t, r.windowHolds) {
				t.Fatal("window hold was not released")
			}
			switch ending {
			case "timeout":
				if got := receive(t, r.writer.writes); got != "LINUX-1622" {
					t.Fatal(got)
				}
				r.finishSentence(t, "Done: LINUX-1622.")
			case "cancel":
				r.finishSentence(t, "Cancelled")
			case "pause":
				select {
				case <-r.writer.writes:
					t.Fatal("a paused act wrote")
				default:
				}
			}
			select {
			case v := <-r.windowHolds:
				t.Fatalf("window hold changed more than twice: %t", v)
			default:
			}
		})
	}
}

// Removing the capture-time bounds lets the sentence's echo cancel the write,
// or allows a cancel inside the window to reach Dispatch.
func TestTheSentencesOwnCancelDoesNotCancel(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	end, window := r.readback(t)
	r.set.Heard("cancel", end.Add(-time.Millisecond))
	window <- end.Add(10 * time.Second)
	if got := receive(t, r.writer.writes); got != "LINUX-1622" {
		t.Fatal(got)
	}
	r.finishSentence(t, "Done: LINUX-1622.")
}
func TestACancelSaid300msAfterTheSentenceCancels(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	end, _ := r.readback(t)
	r.set.Heard("cancel", end.Add(300*time.Millisecond))
	r.finishSentence(t, "Cancelled")
	select {
	case <-r.writer.writes:
		t.Fatal("cancelled write reached Dispatch")
	default:
	}
}
func TestAPauseInTheWindowWritesNothing(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	_, _ = r.readback(t)
	r.cancel()
	deadline := time.After(3 * time.Second)
	for r.set.Busy() {
		select {
		case <-deadline:
			t.Fatal("runner stayed busy")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	rows, _ := r.store.VoiceItems("meeting")
	if len(rows) != 1 || rows[0].Status != "cancelled" || rows[0].Reason != "paused" {
		t.Fatalf("rows %+v", rows)
	}
	select {
	case <-r.writer.writes:
		t.Fatal("paused write reached Dispatch")
	case <-r.speaker.sentences:
		t.Fatal("pause spoke")
	default:
	}
}
func TestAWithdrawnCallCancelsItsActAndWritesNothing(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	_, _ = r.readback(t)
	r.set.Cancel("one")
	r.finishSentence(t, "Cancelled")
	select {
	case <-r.writer.writes:
		t.Fatal("withdrawn write reached Dispatch")
	default:
	}
}
func TestARefusedWriteSaysSoAndRecordsTheCode(t *testing.T) {
	r := newRunnerRig(t)
	r.writer.refusal = &dispatch.Refusal{Code: "DENIED", Status: 403}
	r.enqueue(t, "one")
	end, window := r.readback(t)
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	r.finishSentence(t, "I could not write that")
	receive(t, r.sounds)
	rows, _ := r.store.VoiceItems("meeting")
	if len(rows) != 1 || rows[0].Status != "error" || rows[0].Reason != "Dispatch refused the write (HTTP 403, DENIED)" {
		t.Fatalf("rows %+v", rows)
	}
	if got := receive(t, r.told); !strings.Contains(got, "DENIED") {
		t.Fatal(got)
	}
	select {
	case <-r.sounds:
		t.Fatal("error sound repeated")
	default:
	}
}

func TestACancelNineSecondsAfterReadbackWritesNothing(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	end, _ := r.readback(t)
	r.set.Heard("cancel", end.Add(9*time.Second))
	r.finishSentence(t, "Cancelled")
	select {
	case <-r.writer.writes:
		t.Fatal("cancelled write reached Dispatch")
	default:
	}
}

func TestACancelElevenSecondsAfterReadbackDoesNotUndoTheWrite(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	end, window := r.readback(t)
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	r.set.Heard("cancel", end.Add(11*time.Second))
	r.finishSentence(t, "Done: LINUX-1622.")
}

func TestTwoWritesInOneResponseReadBackInTurn(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	r.enqueue(t, "two")
	end, window := r.readback(t)
	select {
	case text := <-r.speaker.sentences:
		t.Fatalf("second sentence played during window: %q", text)
	default:
	}
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	r.finishSentence(t, "Done: LINUX-1622.")
	_, _ = r.readback(t)
	r.set.Cancel("two")
	r.finishSentence(t, "Cancelled")
}

func TestMissingActContextNeverWrites(t *testing.T) {
	r := newRunnerRig(t)
	r.set.SetActHooks(ActHooks{})
	r.enqueue(t, "one")
	deadline := time.After(3 * time.Second)
	for r.set.Busy() {
		select {
		case <-deadline:
			t.Fatal("runner stayed busy")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	rows, _ := r.store.VoiceItems("meeting")
	if len(rows) != 1 || rows[0].Status != "cancelled" {
		t.Fatalf("rows %+v", rows)
	}
	select {
	case <-r.writer.writes:
		t.Fatal("write without lifecycle context")
	default:
	}
}

func TestEverySentencePlayedIsToldToTheVoice(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	end, window := r.readback(t)
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	r.finishSentence(t, "Done: LINUX-1622.")
}

// A withdrawal of the second call must not cause either a Dispatch write or
// a readback for it, and its cancellation follows the first outcome.
func TestAQueuedWithdrawalCancelsBeforeReadback(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	end, window := r.readback(t)
	r.enqueue(t, "two")
	r.set.Cancel("two")
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	r.finishSentence(t, "Done: LINUX-1622.")
	r.finishSentence(t, "Cancelled")
	select {
	case <-r.writer.writes:
		t.Fatal("queued withdrawal reached Dispatch")
	default:
	}
}

func TestSlowTellDoesNotExtendTheCancellationWindow(t *testing.T) {
	r := newRunnerRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	r.set.SetActHooks(ActHooks{Context: ctx, Tell: func(ctx context.Context, _ string) error { close(started); <-ctx.Done(); return ctx.Err() }})
	r.enqueue(t, "one")
	receive(t, r.speaker.sentences)
	end := time.Now()
	r.speaker.release <- end
	window := receive(t, r.windows)
	receive(t, started)
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	cancel()
}

func TestCancelCapturedAfterAudioBeforeSayReturnsIsNotLost(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	receive(t, r.speaker.sentences)
	receive(t, r.holds)
	end := time.Now()
	r.set.Heard("cancel", end.Add(300*time.Millisecond))
	r.speaker.release <- end
	if receive(t, r.holds) {
		t.Fatal("hold was not released")
	}
	receive(t, r.told)
	receive(t, r.windows)
	r.finishSentence(t, "Cancelled")
	select {
	case <-r.writer.writes:
		t.Fatal("cancel was lost")
	default:
	}
}

// A capture at the exact audible boundary belongs to the cancellation window.
func TestACancelAtTheAudibleEndCancels(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	end, _ := r.readback(t)
	r.set.Heard("cancel", end)
	r.finishSentence(t, "Cancelled")
	select {
	case <-r.writer.writes:
		t.Fatal("boundary cancellation reached Dispatch")
	default:
	}
}

func TestACancelAtAudibleEndBeforeDeliveryCancels(t *testing.T) {
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	receive(t, r.speaker.sentences)
	receive(t, r.holds)
	end := time.Now()
	r.set.Heard("cancel", end)
	r.speaker.release <- end
	if receive(t, r.holds) {
		t.Fatal("hold was not released")
	}
	receive(t, r.told)
	receive(t, r.windows)
	r.finishSentence(t, "Cancelled")
	select {
	case <-r.writer.writes:
		t.Fatal("boundary cancellation was lost")
	default:
	}
}

type untimedSpeaker struct{}

func (untimedSpeaker) Say(context.Context, string) (monoclock.Stamp, error) {
	return monoclock.Stamp{}, ErrNoAudibleEnd
}

func TestAnUntimedReadbackFailsClosed(t *testing.T) {
	r := newRunnerRig(t)
	r.set.actConfig.Speak = untimedSpeaker{}
	r.enqueue(t, "one")
	receive(t, r.holds)
	receive(t, r.holds)
	receive(t, r.sounds)
	deadline := time.After(3 * time.Second)
	for r.set.Busy() {
		select {
		case <-deadline:
			t.Fatal("runner did not end")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	rows, _ := r.store.VoiceItems("meeting")
	if len(rows) != 1 || rows[0].Status != "error" || rows[0].Reason != "no_audible_end" {
		t.Fatalf("rows %+v", rows)
	}
	select {
	case <-r.writer.writes:
		t.Fatal("untimed readback wrote to Dispatch")
	default:
	}
}

type failingSpeaker struct{}

func (failingSpeaker) Say(context.Context, string) (monoclock.Stamp, error) {
	return monoclock.Stamp{}, errors.New("text-to-speech: provider unavailable")
}

// A read-back the speaker cannot say writes nothing, and the room and the
// voice still hear that the requested write failed: one error sound and one
// failure told to the conversation, as for an unmeasurable read-back.
func TestAFailedReadbackPlaysTheErrorSoundAndTellsTheVoice(t *testing.T) {
	r := newRunnerRig(t)
	r.set.actConfig.Speak = failingSpeaker{}
	r.enqueue(t, "one")
	receive(t, r.holds)
	receive(t, r.holds)
	select {
	case <-r.sounds:
	case <-time.After(3 * time.Second):
		t.Fatal("failed write recorded but no error sound")
	}
	if told := receive(t, r.told); !strings.HasPrefix(told, "Could not write: ") {
		t.Fatalf("told %q, want the write's failure", told)
	}
	deadline := time.After(3 * time.Second)
	for r.set.Busy() {
		select {
		case <-deadline:
			t.Fatal("runner did not end")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	rows, _ := r.store.VoiceItems("meeting")
	if len(rows) != 1 || rows[0].Status != "error" || rows[0].Reason != "readback_failed" {
		t.Fatalf("rows %+v", rows)
	}
	select {
	case <-r.writer.writes:
		t.Fatal("failed readback wrote to Dispatch")
	case <-r.sounds:
		t.Fatal("a second error sound")
	default:
	}
}

func TestActTimingUsesExactReadbackStampAndWriteBoundary(t *testing.T) {
	r := newRunnerRig(t)
	r.speaker.mono = 123456789
	type timing struct {
		event, session, act string
		stamp               monoclock.Stamp
	}
	lines := make(chan timing, 2)
	r.set.mu.Lock()
	h := r.set.hooks
	r.set.mu.Unlock()
	h.Timing = func(event, session, act string, stamp monoclock.Stamp) { lines <- timing{event, session, act, stamp} }
	r.set.SetActHooks(h)
	r.enqueue(t, "one")
	end, window := r.readback(t)
	first := receive(t, lines)
	if first.event != "readback_end" || first.session != "meeting" || first.act != "a1" || first.stamp.Mono != 123456789 || !first.stamp.Wall.Equal(end) {
		t.Fatalf("readback timing %+v", first)
	}
	before := monoclock.Read()
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	after := monoclock.Read()
	second := receive(t, lines)
	if second.event != "write_start" || second.session != "meeting" || second.act != "a1" || second.stamp.Mono < before || second.stamp.Mono > after {
		t.Fatalf("write timing %+v, bounds %d..%d", second, before, after)
	}
	r.finishSentence(t, "Done: LINUX-1622.")
}

// A refused Dispatch write must not report its failure sentence as audible
// before Say returns, or without the exact audible-end stamp it returned.
func TestRefusedWriteTimesItsFailureSentence(t *testing.T) {
	r := newRunnerRig(t)
	r.writer.refusal = errors.New("refused")
	r.speaker.mono = 123456789
	type timing struct {
		event, session, act string
		stamp               monoclock.Stamp
	}
	lines := make(chan timing, 4)
	r.set.mu.Lock()
	h := r.set.hooks
	r.set.mu.Unlock()
	h.Timing = func(event, session, act string, stamp monoclock.Stamp) {
		lines <- timing{event, session, act, stamp}
	}
	r.set.SetActHooks(h)
	r.enqueue(t, "one")
	end, window := r.readback(t)
	receive(t, lines) // readback_end
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	receive(t, lines) // write_start
	receive(t, r.sounds)
	if got := receive(t, r.speaker.sentences); got != "I could not write that" {
		t.Fatalf("failure sentence %q", got)
	}
	if !receive(t, r.holds) {
		t.Fatal("failure sentence did not hold voice audio")
	}
	select {
	case line := <-lines:
		t.Fatalf("timed failure before the sentence ended: %+v", line)
	default:
	}
	spokenEnd := time.Now()
	r.speaker.release <- spokenEnd
	line := receive(t, lines)
	if line.event != "failure_sentence_end" || line.session != "meeting" || line.act != "a1" ||
		line.stamp.Mono != 123456789 || !line.stamp.Wall.Equal(spokenEnd) {
		t.Fatalf("failure timing %+v, want the exact sentence end", line)
	}
}

type untimedOutcomeSpeaker struct{ readback *runnerSpeaker }

func (s untimedOutcomeSpeaker) Say(ctx context.Context, text string) (monoclock.Stamp, error) {
	if strings.Contains(text, "Say cancel") {
		return s.readback.Say(ctx, text)
	}
	return monoclock.Stamp{Wall: time.Now()}, nil
}

// A speaker that cannot account for the failure sentence's end must not
// manufacture an act timing, even if Say returns nil error.
func TestRefusedWriteWithoutAudibleEndDoesNotTimeSentence(t *testing.T) {
	r := newRunnerRig(t)
	r.writer.refusal = errors.New("refused")
	r.set.actConfig.Speak = untimedOutcomeSpeaker{readback: r.speaker}
	lines := make(chan string, 4)
	r.set.mu.Lock()
	h := r.set.hooks
	r.set.mu.Unlock()
	h.Timing = func(event, _, _ string, _ monoclock.Stamp) { lines <- event }
	r.set.SetActHooks(h)
	r.enqueue(t, "one")
	end, window := r.readback(t)
	receive(t, lines)
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	receive(t, lines)
	receive(t, r.sounds)
	if !receive(t, r.holds) || receive(t, r.holds) {
		t.Fatal("failure sentence did not hold and release voice audio")
	}
	if got := receive(t, r.told); got != "Wispr said to the room: I could not write that" {
		t.Fatalf("sentence notification %q", got)
	}
	select {
	case event := <-lines:
		t.Fatalf("untimed sentence produced timing %q", event)
	default:
	}
}

type actTimingCapture struct{ records chan slog.Record }

func (*actTimingCapture) Enabled(context.Context, slog.Level) bool { return true }

//nolint:gocritic // slog.Handler requires a value.
func (h *actTimingCapture) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "voice act timing" {
		h.records <- r.Clone()
	}
	return nil
}
func (h *actTimingCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *actTimingCapture) WithGroup(string) slog.Handler      { return h }

func TestNilActTimingLogsNothingAndStillWrites(t *testing.T) {
	h := &actTimingCapture{records: make(chan slog.Record, 4)}
	previous := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.Info("voice act timing", "event", "control")
	receive(t, h.records) // control: the capture sees an act timing record
	r := newRunnerRig(t)
	r.enqueue(t, "one")
	end, window := r.readback(t)
	window <- end.Add(10 * time.Second)
	receive(t, r.writer.writes)
	r.finishSentence(t, "Done: LINUX-1622.")
	deadline := time.After(3 * time.Second)
	for r.set.Busy() {
		select {
		case <-deadline:
			t.Fatal("runner did not finish")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	select {
	case record := <-h.records:
		t.Fatalf("nil timing hook logged %+v", record)
	default:
	}
}
