package gptlive

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

func TestAFragmentWithNoTimesIsUnknown(t *testing.T) {
	output, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	conn.Stream(t)
	conn.OutputTranscript("Unanchored answer.")
	log.barrier(t, conn, "after unanchored answer")
	events := log.wait(t, "an unknown delivery", time.Second, func(events []timedEvent) bool {
		for _, e := range events {
			if e.Kind == voice.TalkEventKind(9) {
				v := reflect.ValueOf(e.TalkEvent)
				if field := v.FieldByName("Outcome"); field.IsValid() && field.Int() == 3 {
					return true
				}
			}
		}
		return false
	})
	var said, reportedError bool
	for _, e := range events {
		if e.Kind == voice.Said && e.Text == "Unanchored answer." {
			v := reflect.ValueOf(e.TalkEvent)
			f := v.FieldByName("Fragment")
			said = f.IsValid() && strings.HasPrefix(f.String(), "noid-")
		}
		reportedError = reportedError || e.Kind == voice.Err
	}
	if !said || !reportedError {
		t.Fatalf("missing provisional text or error: %+v", events)
	}
	for _, turn := range s.Saved() {
		if turn.Role == "assistant" && strings.Contains(turn.Text, "Unanchored") {
			t.Fatalf("unknown text was saved: %+v", turn)
		}
	}
}

// TestTextDuringAnActHoldIsDecidedByItsWindow fails unless text that arrives
// during an act hold is decided by its window, not by the hold in force as
// it arrived: its window starts at least 320 ms before its arrival, so it
// holds act-held samples, and it is unknown. Control: the same answer whose
// text arrives after the release, with its window wholly after it, confirms.
func TestTextDuringAnActHoldIsDecidedByItsWindow(t *testing.T) {
	for _, during := range []bool{true, false} {
		name := "after the release"
		if during {
			name = "during the hold"
		}
		t.Run(name, func(t *testing.T) {
			r := newRuleRig(t)
			r.s.HoldAudioMode(true, true)
			r.audio(300, 0, 0)
			if during {
				r.text(" After release.", 100, 400, "fragment-1")
				r.audio(200, 0, 0)
				r.s.HoldAudioMode(false, false)
				r.audio(100, 0, 0)
				r.audio(400, 600, 1000)
			} else {
				r.s.HoldAudioMode(false, false)
				r.audio(400, 0, 0)
				r.text(" After release.", 100, 400, "fragment-1")
				r.audio(200, 0, 0)
				r.audio(400, 900, 1300)
			}
			r.audio(3500, 0, 0)
			want := voice.OutcomeConfirmed
			if during {
				want = voice.OutcomeUnknown
			}
			if got := r.outcome("fragment-1"); got != want {
				t.Fatalf("outcome %d, want %d", got, want)
			}
		})
	}
}

func TestAWindowWaitsUntilPossiblePreRollIsResolved(t *testing.T) {
	output, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	conn.OutputTranscriptAt("One word.", 0, 1100, "word")
	sendQuiet(conn, 600*time.Millisecond)
	loud := make([]int16, 2400)
	for i := range loud {
		loud[i] = 2000
	}
	conn.OutputAudio(loud)
	sendQuiet(conn, 2400*time.Millisecond)
	log.barrier(t, conn, "window complete")
	// The last two skipped deltas can still become the next speech's
	// pre-roll. Wait until the submitted part has had time to settle.
	time.Sleep(2500 * time.Millisecond)
	for _, e := range log.of(voice.TalkEventKind(9)) {
		t.Fatalf("decided before the possible pre-roll was resolved: %+v", e)
	}
	sendQuiet(conn, 300*time.Millisecond)
	log.barrier(t, conn, "pre-roll expired")
	log.wait(t, "the completed window", 3*time.Second, func(events []timedEvent) bool {
		for _, e := range events {
			if e.Kind == voice.TalkEventKind(9) {
				field := reflect.ValueOf(e.TalkEvent).FieldByName("Outcome")
				if field.IsValid() && field.Int() == 1 {
					return true
				}
			}
		}
		return false
	})
}

func TestGeneratedFragmentKeysDoNotCollideWithWireIDs(t *testing.T) {
	output, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	conn.Stream(t)
	conn.OutputTranscriptAt("First.", 0, 100, "noid-1")
	conn.OutputTranscript("Second.")
	log.barrier(t, conn, "both fragments")
	said := log.of(voice.Said)
	keys := []string{}
	for _, event := range said {
		field := reflect.ValueOf(event.TalkEvent).FieldByName("Fragment")
		if field.IsValid() {
			keys = append(keys, field.String())
		}
	}
	if len(keys) != 2 || keys[0] == "" || keys[1] == "" || keys[0] == keys[1] {
		t.Fatalf("fragment keys are not unique: %+v", said)
	}
}

// TestDeliveredNamesTheFinalPlaybackOwner fails unless a fragment said under
// one speech is delivered under the speech whose audio its window holds: its
// text comes after the first speech, its audio is held a while, then a
// release opens a new speech that plays it. The plain-held silence in its
// window makes it held (D8).
func TestDeliveredNamesTheFinalPlaybackOwner(t *testing.T) {
	output, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	conn.DelegationCreated("work", "response")
	conn.OutputAudio(toneDelta(2400, 3000))
	events := log.wait(t, "initial speech", 5*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.SpeechStarted)) == 1
	})
	first := ofKind(events, voice.SpeechStarted)[0].Speech
	conn.ResponseCompleted("work")
	log.barrier(t, conn, "bounded first speech")
	// The first speech's audio ends more than the window's lead before the
	// text, so the window holds the second speech's loud frames only.
	sendQuiet(conn, 500*time.Millisecond)
	conn.OutputTranscriptAt("Later answer.", 100, 200, "later")
	log.barrier(t, conn, "provisional fragment")
	said := log.of(voice.Said)
	if len(said) != 1 || said[0].Speech != first {
		t.Fatalf("provisional fragment = %+v, want initial owner %d", said, first)
	}
	s.HoldAudio(true)
	sendQuiet(conn, 600*time.Millisecond)
	log.barrier(t, conn, "held silence")
	s.HoldAudio(false)
	conn.OutputAudio(toneDelta(2400, 3000))
	sendQuiet(conn, 3500*time.Millisecond)
	log.barrier(t, conn, "later audio")
	events = log.wait(t, "final owner and outcome", 10*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.SpeechStarted)) >= 2 && recordedOutcomes(events)["later"] != 0
	})
	starts := ofKind(events, voice.SpeechStarted)
	if starts[1].Speech == first {
		t.Fatalf("control: release did not open a new speech: %+v", starts)
	}
	for _, event := range events {
		if event.Kind == voice.TalkEventKind(9) && recordedOutcomes([]timedEvent{event})["later"] == 2 {
			if event.Speech != starts[1].Speech {
				t.Fatalf("final owner = %d, playback owner = %d", event.Speech, starts[1].Speech)
			}
			return
		}
	}
	t.Fatalf("no held delivery for later fragment: %+v", events)
}

func TestAmbiguousWindowOwnersAreUnknown(t *testing.T) {
	for _, multiple := range []bool{false, true} {
		name := "one owner stays held"
		if multiple {
			name = "two owners are unknown"
		}
		t.Run(name, func(t *testing.T) {
			output, _ := newWireOutput(t)
			s, conn := openLifecycleSession(t, output, nil)
			log := logEvents(s)
			conn.OutputTranscriptAt("A word.", 0, 100, "word")
			sendQuiet(conn, 700*time.Millisecond)
			conn.OutputAudio(toneDelta(2400, 3000))
			events := log.wait(t, "first owner", 5*time.Second, func(events []timedEvent) bool {
				return len(ofKind(events, voice.SpeechStarted)) == 1
			})
			first := ofKind(events, voice.SpeechStarted)[0].Speech
			s.HoldAudio(true)
			if multiple {
				sendQuiet(conn, 100*time.Millisecond)
				log.barrier(t, conn, "held gap")
				s.HoldAudio(false)
			}
			conn.OutputAudio(toneDelta(2400, 3000))
			sendQuiet(conn, 3500*time.Millisecond)
			log.barrier(t, conn, "window complete")
			events = log.wait(t, "word outcome", 10*time.Second, func(events []timedEvent) bool {
				return recordedOutcomes(events)["word"] != 0
			})
			want := int64(2)
			if multiple {
				want = 3
			}
			if got := recordedOutcomes(events)["word"]; got != want {
				t.Fatalf("word outcome = %d, want %d", got, want)
			}
			for _, event := range events {
				if event.Kind != voice.TalkEventKind(9) || recordedOutcomes([]timedEvent{event})["word"] == 0 {
					continue
				}
				if multiple && event.Speech != 0 || !multiple && event.Speech != first {
					t.Fatalf("final owner = %d, first speech = %d, multiple=%t", event.Speech, first, multiple)
				}
				return
			}
			t.Fatal("no delivery event for word")
		})
	}
}

type blockedDeliveryStream struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockedDeliveryStream) Write([]int16) error {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return nil
}
func (*blockedDeliveryStream) Drop() (int, error) { return 0, nil }
func (*blockedDeliveryStream) Close() error       { return nil }

type failingDeliveryStream struct{}

func (*failingDeliveryStream) Write([]int16) error { return errors.New("test output failure") }
func (*failingDeliveryStream) Drop() (int, error)  { return 0, nil }
func (*failingDeliveryStream) Close() error        { return nil }

func TestDroppedAudioIsUnknownAndReportsOneError(t *testing.T) {
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &failingDeliveryStream{}, SampleRate, nil
	}})
	t.Cleanup(func() { _ = output.Close() })
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	conn.OutputTranscriptAt("Dropped answer.", 0, 100, "dropped")
	conn.OutputAudio(toneDelta(2200*SampleRate/1000, 3000))
	log.barrier(t, conn, "window sent")
	log.wait(t, "failed output and decision", 5*time.Second, func(events []timedEvent) bool {
		return recordedOutcomes(events)["dropped"] != 0 && len(ofKind(events, voice.Err)) != 0
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	events := log.wait(t, "closed event", 3*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.Closed)) != 0
	})
	if got := recordedOutcomes(events)["dropped"]; got != 3 || len(ofKind(events, voice.Err)) != 1 || len(ofKind(events, voice.Delivered)) != 1 {
		t.Fatalf("dropped outcome=%d errors=%+v deliveries=%+v", got, ofKind(events, voice.Err), ofKind(events, voice.Delivered))
	}
	for _, turn := range s.Saved() {
		if turn.Role == "assistant" {
			t.Fatalf("dropped text entered Saved: %+v", turn)
		}
	}
}

func TestCloseDecidesEveryPendingFragmentWithin500ms(t *testing.T) {
	stream := &blockedDeliveryStream{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(stream.release) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return stream, SampleRate, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	conn.OutputTranscriptAt("Pending.", 0, 100, "pending")
	conn.OutputAudio(toneDelta(2400, 3000))
	select {
	case <-stream.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("control: the speaker did not block its write")
	}
	start := time.Now()
	if err := s.Close(); err != nil || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("Close took %v, err=%v", time.Since(start), err)
	}
	events := log.wait(t, "unknown before Closed", time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.Closed)) != 0
	})
	unknownAt, closedAt := -1, -1
	for i, event := range events {
		if event.Kind == voice.TalkEventKind(9) && recordedOutcomes([]timedEvent{event})["pending"] == 3 {
			unknownAt = i
		}
		if event.Kind == voice.Closed {
			closedAt = i
		}
	}
	if unknownAt < 0 || closedAt < 0 || unknownAt >= closedAt {
		t.Fatalf("pending decision did not precede Closed: %+v", events)
	}
	for _, turn := range s.Saved() {
		if turn.Role == "assistant" {
			t.Fatalf("blocked playback entered Saved: %+v", turn)
		}
	}
	release()
}

func TestATextInActHoldWithoutTimestampIsUnknown(t *testing.T) {
	output, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	conn.Stream(t)
	s.HoldAudioMode(true, true)
	conn.OutputTranscript("Unanchored held text.")
	log.barrier(t, conn, "unanchored held text")
	events := log.wait(t, "unanchored decision", time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.Delivered)) == 1
	})
	said, delivered, failures := ofKind(events, voice.Said), ofKind(events, voice.Delivered), ofKind(events, voice.Err)
	if len(said) != 1 || said[0].Speech == 0 || !strings.HasPrefix(said[0].Fragment, "noid-") ||
		len(delivered) != 1 || delivered[0].Outcome != voice.OutcomeUnknown || len(failures) != 1 {
		t.Fatalf("unanchored act-held text: said=%+v delivered=%+v errors=%+v", said, delivered, failures)
	}
	for _, turn := range s.Saved() {
		if turn.Role == "assistant" {
			t.Fatalf("unanchored held text entered Saved: %+v", turn)
		}
	}
}

func TestTimelineResetMakesThisAndLaterFragmentsUnknown(t *testing.T) {
	output, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	conn.Stream(t)
	conn.OutputTranscriptAt("First.", 100, 200, "first")
	conn.OutputTranscriptAt("Reset.", 99, 199, "reset")
	conn.OutputTranscriptAt("Later.", 200, 300, "later")
	log.barrier(t, conn, "timeline reset")
	events := log.wait(t, "reset outcomes", time.Second, func(events []timedEvent) bool {
		out := recordedOutcomes(events)
		return out["reset"] != 0 && out["later"] != 0
	})
	out := recordedOutcomes(events)
	if out["reset"] != 3 || out["later"] != 3 || len(ofKind(events, voice.Err)) != 1 {
		t.Fatalf("reset outcomes=%v errors=%+v", out, ofKind(events, voice.Err))
	}
	for _, turn := range s.Saved() {
		if turn.Role == "assistant" {
			t.Fatalf("reset text entered Saved: %+v", turn)
		}
	}
}

func TestDeliveredFollowsItsPlaybackStartWithoutOutputCallbacks(t *testing.T) {
	stream := &blockedDeliveryStream{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(stream.release) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return stream, SampleRate, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, nil)
	s.removeSpeech()
	log := logEvents(s)
	conn.OutputTranscriptAt("Played words.", 0, 100, "played")
	// 1.5 s of audio, within G-b's 1,860 ms of the text, then quiet for H2.
	for range 15 {
		conn.OutputAudio(toneDelta(2400, 3000))
	}
	sendQuiet(conn, 3500*time.Millisecond)
	log.barrier(t, conn, "all audio queued")
	select {
	case <-stream.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("control: output did not enter its blocked write")
	}
	if len(ofKind(log.all(), voice.SpeechStarted)) != 0 {
		t.Fatal("control: a start was emitted while the write remained blocked")
	}
	release()
	events := log.wait(t, "confirmed delivery", 12*time.Second, func(events []timedEvent) bool {
		return recordedOutcomes(events)["played"] == 1
	})
	var started uint64
	for _, event := range events {
		if event.Kind == voice.SpeechStarted {
			started = event.Speech
		}
		if event.Kind == voice.Delivered && slices.Contains(event.Fragments, "played") {
			if started == 0 || started != event.Speech {
				t.Fatalf("delivery owner %d arrived before its playback start; events=%+v", event.Speech, events)
			}
			return
		}
	}
	t.Fatal("confirmed delivery not found")
}

func TestCutReportsAnAlreadyPlayedSpeechWhenCallbacksLag(t *testing.T) {
	stream := &blockedDeliveryStream{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(stream.release) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return stream, SampleRate, nil
	}})
	callbacks := make(chan audio.SpeechEvent, 4)
	output.OnSpeech(func(event audio.SpeechEvent) { callbacks <- event })
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, nil)
	s.removeSpeech()
	log := logEvents(s)
	conn.OutputAudio(toneDelta(2400, 3000))
	log.barrier(t, conn, "audio queued")
	select {
	case <-stream.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("control: output did not enter its blocked write")
	}
	s.mu.Lock()
	active := s.current
	s.mu.Unlock()
	if active == nil {
		t.Fatal("control: no active speech")
	}
	release()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, _, taken := active.playback.SampleTaken(0)
		if taken {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control: the stream did not take the first sample")
		}
		time.Sleep(time.Millisecond)
	}
	if len(ofKind(log.all(), voice.SpeechStarted)) != 0 {
		t.Fatal("control: the delayed callback emitted a start")
	}
	s.HoldAudio(true)
	for done := false; !done; {
		select {
		case event := <-callbacks:
			s.onSpeech(event)
			done = !event.Started
		case <-time.After(5 * time.Second):
			t.Fatal("control: Output did not report the cut")
		}
	}
	events := log.wait(t, "the cut speech", 5*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.SpeechEnded)) != 0
	})
	starts, ends := ofKind(events, voice.SpeechStarted), ofKind(events, voice.SpeechEnded)
	if len(starts) != 1 || len(ends) != 1 || starts[0].Speech != active.id || ends[0].Speech != active.id {
		t.Fatalf("cut speech events start=%+v end=%+v, want owner %d", starts, ends, active.id)
	}
}

func TestClosedSpeechReportsPlayedStartWhenCancellationBeatsCallback(t *testing.T) {
	stream := &blockedDeliveryStream{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(stream.release) })
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return stream, SampleRate, nil
	}})
	t.Cleanup(func() { release(); _ = output.Close() })
	s, conn := openLifecycleSession(t, output, nil)
	s.removeSpeech()
	log := logEvents(s)
	conn.OutputAudio(toneDelta(2400, 3000))
	log.barrier(t, conn, "speech opened")
	s.mu.Lock()
	active := s.current
	s.mu.Unlock()
	if active == nil {
		t.Fatal("control: no active speech")
	}
	sendQuiet(conn, 2100*time.Millisecond)
	log.barrier(t, conn, "speech closed on the primary clock")
	s.mu.Lock()
	closed := active.closed
	s.mu.Unlock()
	if !closed {
		t.Fatal("control: speech did not close after two seconds of quiet")
	}
	select {
	case <-stream.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("control: output did not enter its blocked write")
	}
	release()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, _, taken := active.playback.SampleTaken(0)
		if taken {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control: the stream did not take the first sample")
		}
		time.Sleep(time.Millisecond)
	}
	output.Cancel(audio.InputVoice)
	events := log.wait(t, "closed played speech", 5*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.SpeechEnded)) != 0
	})
	starts, ends := ofKind(events, voice.SpeechStarted), ofKind(events, voice.SpeechEnded)
	if len(starts) != 1 || len(ends) != 1 || starts[0].Speech != active.id || ends[0].Speech != active.id {
		t.Fatalf("speech events start=%+v end=%+v, want owner %d", starts, ends, active.id)
	}
}
