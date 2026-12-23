package gptlive

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// sendQuiet sends d of exact zeros as 100 ms deltas, at once, as the wire
// sends silence: 2 s of them close an open speech (D1).
func sendQuiet(conn *gptlivetest.Conn, d time.Duration) {
	for range int(d / gptlivetest.StreamDelta) {
		conn.OutputAudio(make([]int16, 2400))
	}
}

// wireStream is a 24 kHz speaker that takes each frame at once and records
// when each write began and what it held; the Output's pacer keeps it to
// real time.
type wireStream struct {
	mu     sync.Mutex
	writes []wireWrite
}

type wireWrite struct {
	at      time.Time
	samples []int16
}

func (s *wireStream) Write(frame []int16) error {
	s.mu.Lock()
	s.writes = append(s.writes, wireWrite{at: time.Now(), samples: slices.Clone(frame)})
	s.mu.Unlock()
	return nil
}

func (*wireStream) Close() error       { return nil }
func (*wireStream) Drop() (int, error) { return 0, nil }

func (s *wireStream) recorded() []wireWrite {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.writes)
}

// count is how many samples written equal v.
func (s *wireStream) count(v int16) int {
	n := 0
	for _, w := range s.recorded() {
		for _, x := range w.samples {
			if x == v {
				n++
			}
		}
	}
	return n
}

func newWireOutput(t *testing.T) (*audio.Output, *wireStream) {
	t.Helper()
	stream := &wireStream{}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, SampleRate, nil }})
	t.Cleanup(func() { _ = out.Close() })
	return out, stream
}

// timedEvent is a TalkEvent and when the test read it.
type timedEvent struct {
	voice.TalkEvent
	got time.Time
}

// eventLog reads a session's events as they come, each with when it came.
type eventLog struct {
	mu     sync.Mutex
	events []timedEvent
}

func logEvents(s *session) *eventLog {
	l := &eventLog{}
	go func() {
		for e := range s.Events() {
			l.mu.Lock()
			l.events = append(l.events, timedEvent{TalkEvent: e, got: time.Now()})
			l.mu.Unlock()
		}
	}()
	return l
}

func (l *eventLog) all() []timedEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

// of is the events of kind, in order.
func (l *eventLog) of(kind voice.TalkEventKind) []timedEvent {
	return ofKind(l.all(), kind)
}

// ofKind is the events of kind among events, in order.
func ofKind(events []timedEvent, kind voice.TalkEventKind) []timedEvent {
	var out []timedEvent
	for i := range events {
		if events[i].Kind == kind {
			out = append(out, events[i])
		}
	}
	return out
}

// speechIDs is the speech each of events names, in order.
func speechIDs(events []timedEvent) []uint64 {
	out := make([]uint64, len(events))
	for i := range events {
		out[i] = events[i].Speech
	}
	return out
}

// wait waits until cond holds of the events, up to d.
func (l *eventLog) wait(t *testing.T, what string, d time.Duration, cond func([]timedEvent) bool) []timedEvent {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		events := l.all()
		if cond(events) {
			return events
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; events %+v", what, events)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// barrier sends an input transcript, which the session reads after all sent
// before it, and waits for its Heard.
func (l *eventLog) barrier(t *testing.T, conn *gptlivetest.Conn, text string) {
	t.Helper()
	conn.InputTranscript(text)
	l.wait(t, "the barrier "+text, 5*time.Second, func(events []timedEvent) bool {
		return slices.ContainsFunc(events, func(e timedEvent) bool { return e.Kind == voice.Heard && e.Text == text })
	})
}

func constantDelta(v int16) []int16 {
	out := make([]int16, 2400)
	for i := range out {
		out[i] = v
	}
	return out
}

// TestNoDeltaOutsideASpeechReachesTheOutput fails if a delta that lies
// outside every speech reaches the speaker, or one inside does not (D1, D2,
// D3): of ten quiet deltas before a speech only the last two play, as its
// pre-roll; the speech's loud deltas play, and every quiet one after them up
// to the delta that completes 2 s with no loud frame; none after it plays.
// Each delta holds one value, so the speaker's samples tell which played. On
// main every delta played.
func TestNoDeltaOutsideASpeechReachesTheOutput(t *testing.T) {
	runParallel(t)
	out, stream := newWireOutput(t)
	s, conn := openLifecycleSession(t, out, nil)
	events := logEvents(s)
	for v := int16(10); v <= 100; v += 10 {
		conn.OutputAudio(constantDelta(v))
	}
	for range 3 {
		conn.OutputAudio(constantDelta(3000))
	}
	for range 25 {
		conn.OutputAudio(constantDelta(300))
	}
	for range 5 {
		conn.OutputAudio(constantDelta(400))
	}
	events.wait(t, "the speech's end", 10*time.Second, func(e []timedEvent) bool {
		return slices.ContainsFunc(e, func(e timedEvent) bool { return e.Kind == voice.SpeechEnded })
	})
	deadline := time.Now().Add(10 * time.Second)
	for stream.count(300) < 48000 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	for v, want := range map[int16]int{10: 0, 20: 0, 30: 0, 40: 0, 50: 0, 60: 0, 70: 0, 80: 0, 90: 2400, 100: 2400, 3000: 7200, 300: 48000, 400: 0} {
		if got := stream.count(v); got != want {
			t.Errorf("the speaker played %d samples of the delta holding %d, want %d", got, v, want)
		}
	}
	if n := len(events.of(voice.SpeechStarted)); n != 1 {
		t.Errorf("%d SpeechStarted, want 1", n)
	}
}

// TestAReleaseMidSpeechOpensANewSpeech fails if a hold in a speech does not
// keep the speech's id for its held part though its deltas come apart by
// more than 100 ms (D5), or if after the release a quiet delta opens a speech,
// or the next loud one does not open a new one, apart from the held one. On
// main, the first delta after the release opened a speech, and held audio
// 150 ms after the last was another speech.
func TestAReleaseMidSpeechOpensANewSpeech(t *testing.T) {
	runParallel(t)
	out, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, out, nil)
	events := logEvents(s)
	loud := toneDelta(2400, 3000)
	conn.OutputAudio(loud)
	conn.OutputTranscriptAt("before the hold ", 0, 100, "before")
	events.wait(t, "the speech to start", 5*time.Second, func(e []timedEvent) bool {
		return slices.ContainsFunc(e, func(e timedEvent) bool { return e.Kind == voice.SpeechStarted })
	})
	first := events.of(voice.SpeechStarted)[0]
	s.HoldAudio(true)
	time.Sleep(150 * time.Millisecond)
	conn.OutputAudio(loud)
	time.Sleep(150 * time.Millisecond)
	conn.OutputAudio(loud)
	conn.OutputTranscriptAt("held words", 200, 300, "held")
	events.barrier(t, conn, "held barrier")
	s.HoldAudio(false)
	for range 3 {
		conn.OutputAudio(toneDelta(2400, 500))
	}
	events.barrier(t, conn, "quiet barrier")
	if n := len(events.of(voice.SpeechStarted)); n != 1 {
		t.Fatalf("%d SpeechStarted after quiet deltas that followed the release, want only the first speech's", n)
	}
	conn.OutputAudio(loud)
	conn.OutputTranscriptAt("after the release", 600, 700, "after")
	all := events.wait(t, "a second speech", 5*time.Second, func(e []timedEvent) bool {
		return slices.ContainsFunc(e, func(e timedEvent) bool { return e.Kind == voice.Said && e.Text == "after the release" })
	})
	said := map[string]uint64{}
	ended := false
	for i := range all {
		switch e := &all[i]; e.Kind {
		case voice.Said:
			said[e.Text] = e.Speech
		case voice.SpeechEnded:
			ended = ended || e.Speech == first.Speech
		}
	}
	if said["before the hold "] != first.Speech || said["held words"] != first.Speech {
		t.Errorf("words before the hold in speech %d, held words in %d; want both in the speech the hold cut, %d", said["before the hold "], said["held words"], first.Speech)
	}
	if !ended {
		t.Error("the speech the hold cut did not end")
	}
	events.wait(t, "the second speech to start", 5*time.Second, func(e []timedEvent) bool {
		return len(ofKind(e, voice.SpeechStarted)) == 2
	})
	starts := speechIDs(events.of(voice.SpeechStarted))
	if len(starts) != 2 || starts[1] == first.Speech || said["after the release"] != starts[1] {
		t.Errorf("speeches %v, words after the release in %d: want a new speech after %d, holding them", starts, said["after the release"], first.Speech)
	}
}

// TestTranscriptDeltasKeepTheirTimeline fails if an output transcript
// delta's start_ms, end_ms and event_id, or the primary stream's count of
// samples when it came, are not kept with its text, or if a delta with none
// gets any, or if a fragment leaves the session's transcript: its words and
// runs read the transcript from its start, as the timeline instrument does
// (D18).
func TestTranscriptDeltasKeepTheirTimeline(t *testing.T) {
	runParallel(t)
	out, _ := newWireOutput(t)
	s, conn := openLifecycleSession(t, out, nil)
	for range 3 {
		conn.OutputAudio(make([]int16, 2400))
	}
	conn.OutputTranscriptAt(" Paris", 200, 400, "event_1")
	conn.OutputTranscript("untimed")
	untilHeard(t, s, conn, "barrier")
	s.mu.Lock()
	kept := slices.Clone(s.frags)
	s.mu.Unlock()
	if len(kept) != 2 {
		t.Fatalf("kept %d fragments, want 2: %+v", len(kept), kept)
	}
	if f := kept[0]; f.Text != " Paris" || f.StartMS == nil || *f.StartMS != 200 || f.EndMS == nil || *f.EndMS != 400 || f.EventID != "event_1" || f.N != 7200 {
		t.Errorf("timed fragment %+v, want \" Paris\" 200-400 ms, event_1, at 7200 samples", f)
	}
	if f := kept[1]; f.Text != "untimed" || f.StartMS != nil || f.EndMS != nil || f.EventID != "" || f.N != 7200 {
		t.Errorf("untimed fragment %+v, want no times and no id, at 7200 samples", f)
	}
	for range 301 {
		conn.OutputAudio(make([]int16, 2400))
	}
	conn.OutputTranscriptAt(" later", 30300, 30500, "event_2")
	untilHeard(t, s, conn, "later barrier")
	s.mu.Lock()
	kept = slices.Clone(s.frags)
	s.mu.Unlock()
	if len(kept) != 3 || kept[0].EventID != "event_1" || kept[2].EventID != "event_2" || kept[2].N != 7200+301*2400 {
		t.Errorf("after 30.1 s of the stream kept %+v, want all three fragments", kept)
	}
}

// replayStep is one event of a recorded-wire excerpt and when to send it,
// after the replay's start.
type replayStep struct {
	at time.Duration
	e  wireEvent
}

// excerpt is the audio deltas of a fixture from fromMS to toMS of the primary
// stream, with the transcript deltas that arrived among them, timed from the
// first.
func excerpt(events []wireEvent, fromMS, toMS int64) []replayStep {
	var steps []replayStep
	var first, last int64 = -1, -1
	for _, e := range events {
		if e.Kind == "audio" && *e.Offset >= fromMS*24 && *e.Offset < toMS*24 {
			if first < 0 {
				first = e.AtUS
			}
			last = e.AtUS
		}
	}
	for _, e := range events {
		inside := e.Kind == "audio" && *e.Offset >= fromMS*24 && *e.Offset < toMS*24
		if inside || e.Kind == "text" && e.AtUS >= first && e.AtUS <= last {
			steps = append(steps, replayStep{at: time.Duration(e.AtUS-first) * time.Microsecond, e: e})
		}
	}
	return steps
}

// speechOracle is where a replayed excerpt's speech lies, computed by the
// test from the samples it sends: the step of its first loud frame and that
// frame's offset in it, the session's primary index of its pre-roll's first
// sample (the first voiced 20 ms frame of the two deltas before the opening
// one), and the step, index and frame end of its last loud sample.
type speechOracle struct {
	openStep, openFrame int
	preStart, openStart int64
	lastStep            int
	lastLoud            int64
	lastLoudEnd         int64
	lastStepStart       int64
}

func oracle(t *testing.T, steps []replayStep, base int64) speechOracle {
	t.Helper()
	o := speechOracle{openStep: -1, lastStep: -1}
	n := base
	var audio []int
	var starts []int64
	for i, step := range steps {
		if step.e.Kind != "audio" {
			continue
		}
		pcm := replayDelta(&step.e)
		for f := 0; f*loudFrame < len(pcm); f++ {
			for j := f * loudFrame; j < min((f+1)*loudFrame, len(pcm)); j++ {
				if pcm[j] < loudPeak && pcm[j] > -loudPeak {
					continue
				}
				if o.openStep < 0 {
					o.openStep, o.openFrame, o.openStart, o.preStart = i, f*loudFrame, n, n
					// The pre-roll: the two deltas before, from their first
					// voiced 20 ms frame; with none voiced, the opening delta.
					for k := max(0, len(audio)-2); k < len(audio); k++ {
						prev := replayDelta(&steps[audio[k]].e)
						if off := slices.IndexFunc(prev, func(v int16) bool { return v != 0 }); off >= 0 {
							o.preStart = starts[k] + int64(off/loudFrame*loudFrame)
							break
						}
					}
				}
				o.lastStep, o.lastLoud, o.lastLoudEnd, o.lastStepStart = i, n+int64(j), n+int64(min((f+1)*loudFrame, len(pcm))), n
			}
		}
		audio = append(audio, i)
		starts = append(starts, n)
		n += int64(len(pcm))
	}
	if o.openStep < 0 || o.preStart >= o.openStart {
		t.Fatalf("control: the excerpt has no speech with a voiced pre-roll: %+v", o)
	}
	return o
}

// TestSpeechEventsFollowTheRecordedWire replays two speeches of the recorded
// wire (run1's sentence, 5600-9700 ms, and the first 5 s of its counting),
// each with 3 s of the recorded zeros on either side, at their recorded
// arrival times, into the real session on a real Output, with a gap of 600 ms
// in the sentence's delivery that leaves the Output nothing to play. It fails
// if the speaker is written before a speech's pre-roll, or a speech's first
// write does not begin with the pre-roll's first voiced frame; if the first
// Output start comes later than 100 ms after the first loud frame arrived; if
// SpeechEnded does not come 2000 +- 150 ms after the last loud frame arrived,
// with At when the stream took the frame of the last loud sample
// (SampleTaken); if the gap ends the speech or starts another; or if the
// sentence's delegation leaves Pending other than at its SpeechEnded. On main
// the first Output start came with the stream's first zero delta.
func TestSpeechEventsFollowTheRecordedWire(t *testing.T) {
	out, stream := newWireOutput(t)
	run1 := loadWire(t, "run1")
	sentence := excerpt(run1, 2600, 10700)
	counting := excerpt(run1, 8800, 16800)
	zeros := excerpt(run1, 8800, 11700)
	end := counting[len(counting)-1].at + gptlivetest.StreamDelta
	for _, step := range zeros {
		if step.e.Kind == "audio" {
			counting = append(counting, replayStep{at: end + step.at, e: step.e})
		}
	}
	// The gap: from the delta at 6500 ms on, the sentence comes 600 ms late.
	const gap = 600 * time.Millisecond
	late := slices.IndexFunc(sentence, func(step replayStep) bool { return step.e.Kind == "audio" && *step.e.Offset >= 6500*24 })
	for i := late; i < len(sentence); i++ {
		sentence[i].at += gap
	}
	var sentenceSamples int64
	for _, step := range sentence {
		if step.e.Kind == "audio" {
			sentenceSamples += int64(step.e.Samples)
		}
	}
	want := []speechOracle{oracle(t, sentence, 0), oracle(t, counting, sentenceSamples)}

	var mu sync.Mutex
	playbacks := map[uint64]*audio.Playback{}
	type outputEnd struct {
		owner uint64
		at    time.Time
	}
	var naturalEnds []outputEnd
	s, conn := openLifecycleSession(t, out, nil)
	out.OnSpeech(func(e audio.SpeechEvent) {
		owner, _ := e.Owner.(uint64)
		mu.Lock()
		defer mu.Unlock()
		if e.Started {
			s.mu.Lock()
			if sp := s.speeches[owner]; sp != nil {
				playbacks[owner] = sp.playback
			}
			s.mu.Unlock()
		} else if !e.Cancelled {
			naturalEnds = append(naturalEnds, outputEnd{owner, time.Now()})
		}
	})
	events := logEvents(s)
	conn.DelegationCreated("sentence", "sentence-response")
	events.barrier(t, conn, "delegation barrier")
	if s.Pending() != 1 {
		t.Fatalf("control: Pending = %d after the delegation, want 1", s.Pending())
	}
	var pendingFell time.Time
	stopWatch := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-stopWatch:
				return
			case <-time.After(2 * time.Millisecond):
			}
			if s.Pending() == 0 {
				pendingFell = time.Now()
				return
			}
		}
	}()

	sent := [2][]time.Time{}
	for x, steps := range [][]replayStep{sentence, counting} {
		start := time.Now()
		sent[x] = make([]time.Time, len(steps))
		for i, step := range steps {
			time.Sleep(time.Until(start.Add(step.at)))
			sent[x][i] = time.Now()
			if step.e.Kind == "audio" {
				conn.OutputAudio(replayDelta(&step.e))
			} else {
				conn.OutputTranscriptAt(step.e.Text, *step.e.StartMS, *step.e.EndMS, step.e.EventID)
			}
			if x == 0 && i == want[0].openStep {
				conn.ResponseCompleted("sentence")
			}
		}
	}
	all := events.wait(t, "both speeches to end", 10*time.Second, func(e []timedEvent) bool {
		return len(ofKind(e, voice.SpeechEnded)) >= 2
	})
	close(stopWatch)
	<-watched

	starts, ends := ofKind(all, voice.SpeechStarted), ofKind(all, voice.SpeechEnded)
	if len(starts) != 2 || len(ends) != 2 || starts[0].Speech != ends[0].Speech || starts[1].Speech != ends[1].Speech || starts[0].Speech == starts[1].Speech {
		t.Fatalf("speech events %v starts, %v ends, want two speeches each started and ended once", starts, ends)
	}
	writes := stream.recorded()
	mu.Lock()
	defer mu.Unlock()
	for x, o := range want {
		name := []string{"sentence", "counting"}[x]
		openAt := sent[x][o.openStep]
		// No write before the speech's pre-roll: the first write at or after
		// the opening delta's arrival begins with its first voiced frame.
		var from time.Time
		if x == 1 {
			from = sent[0][len(sent[0])-1].Add(time.Second)
		}
		var first *wireWrite
		for i, w := range writes {
			if w.at.After(from) && w.at.Before(openAt) {
				t.Errorf("%s: the speaker was written %v before the opening delta arrived", name, openAt.Sub(w.at))
				break
			}
			if !w.at.Before(openAt) && first == nil {
				first = &writes[i]
			}
		}
		if first == nil || first.samples[0] == 0 {
			t.Errorf("%s: the first write after the opening delta %+v, want it to begin with the pre-roll's first voiced frame", name, first)
		}
		loudAt := openAt.Add(time.Duration(o.openFrame) * time.Second / SampleRate)
		if late := starts[x].At.Sub(loudAt); late > 100*time.Millisecond {
			t.Errorf("%s: the first Output start came %v after the first loud frame arrived, want 100 ms at most", name, late)
		}
		lastAt := sent[x][o.lastStep].Add(time.Duration(o.lastLoudEnd-o.lastStepStart) * time.Second / SampleRate)
		if d := ends[x].got.Sub(lastAt); d < 1850*time.Millisecond || d > 2150*time.Millisecond {
			t.Errorf("%s: SpeechEnded came %v after the last loud frame arrived, want 2000 +- 150 ms", name, d)
		}
		pb := playbacks[starts[x].Speech]
		if pb == nil {
			t.Fatalf("%s: no Playback seen for speech %d", name, starts[x].Speech)
		}
		taken, _, ok := pb.SampleTaken(o.lastLoud - o.preStart)
		if !ok || !ends[x].At.Equal(taken) {
			t.Errorf("%s: SpeechEnded.At %v, want when the stream took the last loud sample's frame, %v (%t)", name, ends[x].At, taken, ok)
		}
	}
	gapEnded := false
	for _, e := range naturalEnds {
		gapEnded = gapEnded || e.owner == starts[0].Speech && e.at.Before(ends[0].got)
	}
	if !gapEnded {
		t.Fatal("control: the 600 ms gap did not leave the Output nothing to play in the sentence")
	}
	if pendingFell.IsZero() || pendingFell.Before(ends[0].got.Add(-50*time.Millisecond)) || pendingFell.After(ends[0].got.Add(50*time.Millisecond)) {
		t.Errorf("the sentence's delegation left Pending at %v, its SpeechEnded came at %v: want them together", pendingFell, ends[0].got)
	}
}
