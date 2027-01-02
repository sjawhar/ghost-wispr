package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The test recording: every markerBlock of it holds one constant sample
// value, markerValue of its index, so whoever receives a stretch of it can
// tell which stretch it was. A constant survives every linear resampler on
// the way, but at a block's two edges.
const markerBlock = 100 * time.Millisecond

func markerValue(block int) int16 { return int16(1000 + 16*block) }

// markerOf is the block a sample value marks, or -1.
func markerOf(v int16) int {
	if v < 1000 || (int(v)-1000)%16 != 0 {
		return -1
	}
	return (int(v) - 1000) / 16
}

// recordSession saves pcm, captured at rate, as the unit's recorder saves
// session id's recording in audioDir, and returns the saved file: as MP3,
// when mp3 asks it and ffmpeg is installed; else as WAV, with no encoder on
// the PATH, as the recorder keeps it on the unit when encoding fails.
func recordSession(t *testing.T, audioDir, id string, pcm []byte, rate int, mp3 bool) string {
	t.Helper()
	if mp3 {
		requireMP3Encoder(t)
	} else {
		t.Setenv("PATH", t.TempDir())
	}
	return saveRecording(t, audioDir, id, pcm, rate, mp3)
}

// saveRecording is recordSession on the PATH its test set: as WAV, a PATH
// with no encoder on it, as replayEnv sets for the loop replays.
func saveRecording(t *testing.T, audioDir, id string, pcm []byte, rate int, mp3 bool) string {
	t.Helper()
	rec := audio.NewRecorder(audioDir)
	if err := rec.SetSampleRate(rate); err != nil {
		t.Fatal(err)
	}
	if err := rec.StartSession(id); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Writer(io.Discard).Write(pcm); err != nil {
		t.Fatal(err)
	}
	saved, err := rec.EndSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[bool]string{true: ".mp3", false: ".wav"}[mp3]; filepath.Ext(saved) != want {
		t.Fatalf("the recorder saved %s, want a %s recording", saved, want)
	}
	return saved
}

// TestTheRecordingReadsAsTheRecorderSavedIt fails if a recording the unit's
// recorder saved, as WAV or as MP3, does not read back as mono PCM16 at its
// rate, of its length, with its audio where the recorder wrote it: a tone
// 2 s into 4 s, to the millisecond, the MP3 at 16 kHz (MPEG-2) and 48 kHz
// (MPEG-1), once the encoder's delay and padding, which its LAME tag names,
// are trimmed: trimmed, an MP3 reads as the WAV does.
func TestTheRecordingReadsAsTheRecorderSavedIt(t *testing.T) {
	for _, c := range []struct {
		name  string
		rate  int
		mp3   bool
		slack time.Duration // how far the tone and the end may move
	}{{"WAV", 16000, false, time.Millisecond}, {"MP3 at 16 kHz", 16000, true, time.Millisecond}, {"MP3 at 48 kHz", 48000, true, time.Millisecond}} {
		t.Run(c.name, func(t *testing.T) {
			pcm := make([]byte, 2*4*c.rate) // 4 s, silent but for a 1 kHz tone from 2 s to 2.5 s
			for i := 2 * c.rate; i < 2*c.rate+c.rate/2; i++ {
				binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(8000*math.Sin(2*math.Pi*1000*float64(i)/float64(c.rate)))))
			}
			saved := recordSession(t, t.TempDir(), "20261130100000", pcm, c.rate, c.mp3)
			f, err := readRecordingFile(saved, 0)
			if err != nil {
				t.Fatal(err)
			}
			got := readAllSamples(t, f)
			if f.rate != c.rate {
				t.Fatalf("read %d samples at %d Hz, want %d Hz", len(got), f.rate, c.rate)
			}
			length := samplesDuration(len(got), f.rate)
			if len(got) != f.samples || (length-4*time.Second).Abs() > c.slack {
				t.Errorf("read %v (%d samples; the file says %d), want 4 s within %v", length, len(got), f.samples, c.slack)
			}
			onset := slices.IndexFunc(got, func(v int16) bool { return v > 4000 || v < -4000 })
			at := samplesDuration(onset, f.rate)
			if onset < 0 || (at-2*time.Second).Abs() > c.slack {
				t.Errorf("the tone reads at %v, want 2 s within %v", at, c.slack)
			}
			t.Logf("%s: %v long, the tone at %v", c.name, length, at)
		})
	}
}

// readAllSamples reads every sample of f, in order.
func readAllSamples(t *testing.T, f *roomRecording) []int16 {
	t.Helper()
	s, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.close() }()
	var all []int16
	buf := make([]int16, 4096)
	for {
		n, err := s.read(buf)
		all = append(all, buf[:n]...)
		if errors.Is(err, io.EOF) {
			return all
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// timedWrites keeps each buffer written to the loopback's playback: when, on
// the test's clock, the marker block it starts in, its samples, and whether
// it is silence. stall, when set, is how long its first write holds the
// clock, as a playback device slow to start holds its writer.
type timedWrites struct {
	clock  *testClock
	stall  time.Duration
	writes []timedWrite
}

type timedWrite struct {
	at             time.Time
	block, samples int
	silent         bool
}

func (w *timedWrites) Write(p []byte) (int, error) {
	silent := true
	for _, b := range p {
		if b != 0 {
			silent = false
			break
		}
	}
	w.writes = append(w.writes, timedWrite{at: w.clock.Now(), block: markerOf(int16(binary.LittleEndian.Uint16(p))), samples: len(p) / 2, silent: silent})
	if len(w.writes) == 1 && w.stall > 0 {
		w.clock.mu.Lock()
		w.clock.now = w.clock.now.Add(w.stall)
		w.clock.mu.Unlock()
	}
	return len(p), nil
}

// feedTestRoom is a 9 s marked recording at rate, laid on its timeline from
// start.
func feedTestRoom(t *testing.T, rate int, start time.Time) *roomAudio {
	t.Helper()
	f, err := readRecordingFile(recordSession(t, t.TempDir(), "20261201090000", markedRecording(9*time.Second, rate), rate, false), 0)
	if err != nil {
		t.Fatal(err)
	}
	f.startedAt = start
	room, why := layRoomAudio([]*roomRecording{f})
	if why != "" {
		t.Fatal(why)
	}
	return room
}

// TestTheRecordingPlaysInStepIntoTheLoopback (the audio replay, on the
// loopback) fails if the recording does not reach the loopback's playback as
// it was recorded, in real time: in buffers of 250 ms, each once its first
// sample's time has come, a time of the recording's clock being the
// stretch's first sample plus its offset; with nothing written ahead of its
// time, no buffer at or past the playback's end, and silence past the
// recording's end.
func TestTheRecordingPlaysInStepIntoTheLoopback(t *testing.T) {
	const rate = 16000
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name        string
		from, until time.Duration
		block       int // the block of the first write
		sounding    int // the writes that hold the recording; the rest are silence
	}{
		{"from 1 s, for 4 s", time.Second, 4 * time.Second, 10, 16},
		{"from 8 s, for 2 s, past its end", 8 * time.Second, 2 * time.Second, 80, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			clock := &testClock{now: start}
			room := feedTestRoom(t, rate, start)
			w := &timedWrites{clock: clock}
			played, err := room.feed(t.Context(), clock, w, c.from, c.until, start)
			if err != nil {
				t.Fatal(err)
			}
			if want := int(c.until / roomBuffer); len(w.writes) != want || played != c.until {
				t.Fatalf("%d writes, %v played; want %d buffers of 250 ms, %v", len(w.writes), played, want, c.until)
			}
			for i, wr := range w.writes {
				at := start.Add(time.Duration(i) * roomBuffer)
				if i >= c.sounding {
					if wr.samples != rate/4 || !wr.silent || !wr.at.Equal(at) {
						t.Errorf("write %d: %d samples, silent %v, at %v; want %d samples of silence at %v", i, wr.samples, wr.silent, wr.at.Sub(start), rate/4, at.Sub(start))
					}
					continue
				}
				block := c.block + 25*i/10 // each buffer is 2.5 blocks
				if wr.samples != rate/4 || wr.block != block || !wr.at.Equal(at) {
					t.Errorf("write %d: %d samples of block %d at %v; want %d samples of block %d at %v", i, wr.samples, wr.block, wr.at.Sub(start), rate/4, block, at.Sub(start))
				}
			}
		})
	}
}

// TestReviewR5ReplaySlowFillPreservesWakeSamples is review round 5 finding 4 on
// #225 (a slow fill of the history ring could drop the request's own audio
// while the command exits 0), ported to the loopback path. The loopback path
// has no fill: the room's audio plays into the loopback's device 1 as the
// room said it, and the unit's own capture code fills the tap's ring from
// device 0 as it captures. A playback device slow to start, whose first write
// holds the writer 1.2 s, must still be given every buffer of the stretch, in
// order, the late ones at once and none skipped, so all of the request's
// audio (blocks 14 to 24, 1.4 s to 2.5 s) plays; and once caught up, the
// buffers go on time again.
func TestReviewR5ReplaySlowFillPreservesWakeSamples(t *testing.T) {
	const rate = 16000
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	clock := &testClock{now: start}
	room := feedTestRoom(t, rate, start)
	w := &timedWrites{clock: clock, stall: 1200 * time.Millisecond}
	if _, err := room.feed(t.Context(), clock, w, time.Second, 4*time.Second, start); err != nil {
		t.Fatal(err)
	}
	if len(w.writes) != 16 {
		t.Fatalf("%d writes, want the stretch's 16 buffers", len(w.writes))
	}
	heard := map[int]bool{}
	for i, wr := range w.writes {
		if block := 10 + 25*i/10; wr.block != block {
			t.Errorf("write %d starts in block %d, want %d: a buffer was skipped or repeated", i, wr.block, block)
		}
		for b := (1000 + 250*i) / 100; b*100 < 1000+250*(i+1); b++ {
			heard[b] = true
		}
		// Buffers 1 to 4 came due while the device held the first write: they
		// go at once when it returns; from buffer 5 on, each at its time.
		want := start.Add(time.Duration(i) * roomBuffer)
		if i >= 1 && i <= 4 {
			want = start.Add(1200 * time.Millisecond)
		}
		if !wr.at.Equal(want) {
			t.Errorf("write %d at %v, want %v", i, wr.at.Sub(start), want.Sub(start))
		}
	}
	for b := 14; b <= 24; b++ {
		if !heard[b] {
			t.Errorf("the request's block %d never played", b)
		}
	}
}

// speakFor says text as speech id of conversation c on out, for length of
// audio on the voice input, as a voice does: its words before their audio.
// It returns the first write's or the drain's error.
func speakFor(ctx context.Context, c *replayTestConversation, out *audio.Output, id uint64, text string, length time.Duration) error {
	c.emit(voice.TalkEvent{Kind: voice.Said, Text: text, Speech: id, At: time.Now()})
	pb := out.Begin(audio.InputVoice, id)
	c.emit(voice.TalkEvent{Kind: voice.SpeechStarted, Speech: id, At: time.Now()})
	defer c.emit(voice.TalkEvent{Kind: voice.SpeechEnded, Speech: id, At: time.Now()})
	frame := make([]byte, 2*480) // 20 ms at 24 kHz
	for i := 0; i < len(frame); i += 2 {
		binary.LittleEndian.PutUint16(frame[i:], 3000)
	}
	format := audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}
	for written := time.Duration(0); written < length; written += 20 * time.Millisecond {
		if err := pb.Write(ctx, frame, format); err != nil {
			return err
		}
	}
	return pb.Drain(ctx)
}

// TestTheVoicesWordsAreLoggedAsItsSpeechPlays fails if what the voice
// --engine names says is not kept with its own speech, by the per-speech id
// its events and the speaker's share (K1's Speech), and as the speaker
// played it: a speech played to its end as played, one the speaker's cancel
// cut as cut, and words whose audio never came as never played. It also
// fails if the loop reads fewer events than the voice emitted: the log sits
// between the two.
func TestTheVoicesWordsAreLoggedAsItsSpeechPlays(t *testing.T) {
	log := &replayLog{}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &pacedSilence{rate: replaySpeakerRate}, replaySpeakerRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	t.Cleanup(watchSpeech(out, log))
	inner := &replayTestVoice{}
	v := newLoggedVoice(inner, log)
	if v.Engine() != inner.Engine() || v.KeepsSession() != inner.KeepsSession() {
		t.Fatalf("the logged voice is engine %q and keeps its session %v; want the voice's own", v.Engine(), v.KeepsSession())
	}
	room := make(chan audio.Frame)
	t.Cleanup(func() { close(room) })
	conv, err := v.Open(t.Context(), &voice.Start{Out: out, Audio: room})
	if err != nil {
		t.Fatal(err)
	}
	c := inner.conversations()[0]
	read := make(chan int)
	go func() {
		n := 0
		for range conv.Events() {
			n++
		}
		read <- n
	}()

	if err := speakFor(t.Context(), c, out, 101, "ABC-12 is ready.", 400*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// The next speech begins once this one has ended, as a voice's next
	// answer does: audio queued on the input before its end goes on the same
	// speech.
	waitEnded(t, out, log, 0)
	cutCtx, cut := context.WithCancel(t.Context())
	go func() {
		for cutCtx.Err() == nil {
			if s := log.snapshot().spoken; len(s) == 2 && !s[1].Played.IsZero() {
				out.Cancel(audio.InputVoice)
				cut()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if err := speakFor(cutCtx, c, out, 102, "The build is green, and the tap is merged.", 3*time.Second); err == nil {
		t.Fatal("the cut speech played to its end")
	}
	cut()
	// A speech the speaker never ended reads as cut too: the log must have
	// the cut speech's own end, and keep it as a cut.
	waitEnded(t, out, log, 1)
	c.emit(voice.TalkEvent{Kind: voice.Said, Text: "Anything else?", Speech: 103, At: time.Now()})
	if err := conv.Close(); err != nil {
		t.Fatal(err)
	}
	if n := <-read; n != 7 {
		t.Errorf("the loop read %d events, and the voice emitted 7", n)
	}
	out.FlushSpeech()

	type kept struct{ text, state string }
	var got []kept
	for _, s := range log.snapshot().spoken {
		got = append(got, kept{s.Text, s.state()})
	}
	want := []kept{{"ABC-12 is ready.", "played"}, {"The build is green, and the tap is merged.", "cut"}, {"Anything else?", "never played"}}
	if !slices.Equal(got, want) {
		t.Errorf("kept %+v, want %+v", got, want)
	}
}

// waitEnded waits until log holds the end of its speech i, delivering the
// output's queued speech events meanwhile.
func waitEnded(t *testing.T, out *audio.Output, log *replayLog, i int) {
	t.Helper()
	for s := log.snapshot().spoken; len(s) <= i || !s[i].Ended; s = log.snapshot().spoken {
		if t.Context().Err() != nil {
			t.Fatalf("speech %d never ended", i+1)
		}
		out.FlushSpeech()
		time.Sleep(10 * time.Millisecond)
	}
}

// TestAJoinedSpeechIsLoggedAsJoined fails if a speech of the voice whose
// audio the speaker played inside another voice speech, queued while that
// one was under way, is not kept as joined with no start of its own (the
// Output's join event), or if the speech it joined is.
func TestAJoinedSpeechIsLoggedAsJoined(t *testing.T) {
	log := &replayLog{}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &pacedSilence{rate: replaySpeakerRate}, replaySpeakerRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	t.Cleanup(watchSpeech(out, log))
	format := audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}
	pcm := func(length time.Duration) []byte {
		b := make([]byte, 2*int(length.Seconds()*24000))
		for i := 0; i < len(b); i += 2 {
			binary.LittleEndian.PutUint16(b[i:], 3000)
		}
		return b
	}
	first := out.Begin(audio.InputVoice, uint64(201))
	go func() { _ = first.WriteAll(t.Context(), pcm(time.Second), format) }()
	for s := log.snapshot().spoken; len(s) == 0 || s[0].Played.IsZero(); s = log.snapshot().spoken {
		if t.Context().Err() != nil {
			t.Fatal("the first speech never started")
		}
		out.FlushSpeech()
		time.Sleep(10 * time.Millisecond)
	}
	second := out.Begin(audio.InputVoice, uint64(202))
	if err := second.WriteAll(t.Context(), pcm(100*time.Millisecond), format); err != nil {
		t.Fatal(err)
	}
	waitEnded(t, out, log, 0)
	out.FlushSpeech()
	type kept struct {
		speech          uint64
		started, joined bool
	}
	var got []kept
	for _, s := range log.snapshot().spoken {
		got = append(got, kept{s.Speech, !s.Played.IsZero(), s.Joined})
	}
	if want := []kept{{201, true, false}, {202, false, true}}; !slices.Equal(got, want) {
		t.Errorf("kept %+v, want %+v: the second speech joined the first's, with no start of its own", got, want)
	}
}

// TestAJoinedSpeechIsNotSilence fails if a speech of the voice that the
// speaker played inside another speech (audio.JoinEvent), which has no
// start of its own, is scored or reported as never played: a request that
// accepts silence would pass though the room heard the speech, and one that
// accepts an answer would fail though it got one. Where the replay cannot
// place the speech in the request's span (here it knows no bounds of the
// speech it joined), neither may be marked. Its control, silence, is useful
// for the request that accepts it, and an answer is not.
func TestAJoinedSpeechIsNotSilence(t *testing.T) {
	joined := heardSpeech(&spokenText{At: lateBase.Add(time.Second), Recording: "S1", Speech: 99, Text: "The tap merged.", Joined: true})
	silence := &corpusRequest{ID: "silence", Outcomes: []corpusOutcome{{SayNothing: true}}}
	answer := &corpusRequest{ID: "answer", Outcomes: []corpusOutcome{{Answer: true}}}
	run := &requestRun{from: lateBase, to: lateBase.Add(time.Minute), spoken: []spokenText{joined}}
	if got := requestResult(codeCheck(silence, run), nil); got == resultUseful {
		t.Errorf("a request that accepts silence is %s with a speech that played inside another: the joined audio was scored as silence", got)
	}
	if got := requestResult(codeCheck(answer, run), nil); got == resultNotUseful {
		t.Errorf("a request that accepts an answer is %s with a speech that played inside another: the joined audio was scored as silence", got)
	}
	if state := joined.state(); state == "never played" {
		t.Errorf("the joined speech's state is %q", state)
	}
	var r requestReport
	r.describe(run, lateBase, &replayLog{spoken: run.spoken}, nil, nil, "S1")
	if len(r.Spoken) != 1 || r.Spoken[0].State == "never played" {
		t.Errorf("the request reports the speech as %+v; want it reported as played", r.Spoken)
	}
	quiet := &requestRun{from: lateBase, to: lateBase.Add(time.Minute)}
	if got := requestResult(codeCheck(silence, quiet), nil); got != resultUseful {
		t.Errorf("the control, real silence, is %s for a request that accepts silence", got)
	}
	if got := requestResult(codeCheck(answer, quiet), nil); got != resultNotUseful {
		t.Errorf("the control, real silence, is %s for a request that accepts an answer", got)
	}
}

// heldFirstWrite is the voice's speaker device in the played-speech test:
// it holds its first write until release closes, closing holding once it
// waits, then takes each frame in the time it plays; writes counts them.
type heldFirstWrite struct {
	rate             int
	holding, release chan struct{}
	once             sync.Once
	writes           atomic.Int64
}

func (s *heldFirstWrite) Write(frame []int16) error {
	s.once.Do(func() {
		close(s.holding)
		<-s.release
	})
	time.Sleep(samplesDuration(len(frame), s.rate))
	s.writes.Add(1)
	return nil
}

func (*heldFirstWrite) Drop() (int, error) { return 0, nil }
func (*heldFirstWrite) Close() error       { return nil }

// voicePCM is length of the voice's audio at 24 kHz, its format beside.
func voicePCM(length time.Duration) ([]byte, audio.AudioFormat) {
	b := make([]byte, 2*int(length.Seconds()*24000))
	for i := 0; i < len(b); i += 2 {
		binary.LittleEndian.PutUint16(b[i:], 3000)
	}
	return b, audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}
}

// TestOnlyAPlayedSpeechCounts fails if a speech of the voice whose audio
// the speaker never took, its first frame held by the device until a Cancel
// came, counts as said: it must be kept as never played, and a request that
// accepts an answer is not useful for it, while one that accepts silence
// is. Its control, the next speech, which plays and whose words the voice
// delivers confirmed, counts as an answer.
func TestOnlyAPlayedSpeechCounts(t *testing.T) {
	stream := &heldFirstWrite{rate: replaySpeakerRate, holding: make(chan struct{}), release: make(chan struct{})}
	log := &replayLog{}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, replaySpeakerRate, nil }})
	t.Cleanup(func() { _ = out.Close() })
	t.Cleanup(watchSpeech(out, log))
	pcm, format := voicePCM(400 * time.Millisecond)
	from := time.Now()
	log.said(1, "part-1", "The tap merged.", time.Now(), 1)
	held := out.Begin(audio.InputVoice, uint64(1))
	done := make(chan error, 1)
	go func() { done <- held.WriteAll(t.Context(), pcm, format) }()
	select {
	case <-stream.holding:
	case <-time.After(5 * time.Second):
		t.Fatal("the speaker was never given the speech's audio")
	}
	out.Cancel(audio.InputVoice)
	close(stream.release)
	if err := <-done; !errors.Is(err, audio.ErrCancelled) {
		t.Fatalf("the cut speech's writer returned %v, want it cancelled", err)
	}
	// The held write has returned and the stream taken frames since: the
	// speaker has decided the cut speech's fate.
	for stream.writes.Load() < 3 {
		if t.Context().Err() != nil {
			t.Fatal("the speaker wrote nothing after the held write")
		}
		time.Sleep(10 * time.Millisecond)
	}
	out.FlushSpeech()
	// Words delivered confirmed still are not said when the speaker never
	// played them: the check reads the speaker, not the voice alone.
	log.delivered([]string{"part-1"}, voice.OutcomeConfirmed, 0, 1)
	unplayed := log.snapshot().spoken
	run := &requestRun{from: from, to: from.Add(time.Minute), spoken: unplayed}
	answer := &corpusRequest{Outcomes: []corpusOutcome{{Answer: true}}}
	silence := &corpusRequest{Outcomes: []corpusOutcome{{SayNothing: true}}}
	switch {
	case len(unplayed) != 1 || unplayed[0].state() != "never played":
		t.Errorf("the log kept %+v; want the cut speech, never played", unplayed)
	case codeCheck(answer, run).Useful:
		t.Errorf("an answer is useful with a speech the speaker never played: %s", codeCheck(answer, run).Why)
	case !codeCheck(silence, run).Useful:
		t.Errorf("silence is not useful with a speech the speaker never played: %s", codeCheck(silence, run).Why)
	}

	log.said(2, "part-2", "The build is green.", time.Now(), 1)
	next := out.Begin(audio.InputVoice, uint64(2))
	if err := next.WriteAll(t.Context(), pcm, format); err != nil {
		t.Fatal(err)
	}
	waitEnded(t, out, log, 1)
	log.delivered([]string{"part-2"}, voice.OutcomeConfirmed, 0, 1)
	run.spoken = log.snapshot().spoken
	if got := codeCheck(answer, run); !got.Useful {
		t.Errorf("the control, a speech the speaker played, is no answer: %s", got.Why)
	}
}

// TestASpeechWhoseWriterStallsIsPlayedWhole fails if a speech whose writer
// stalls part way, long enough for the speaker to end its audio and start
// it again when the rest comes, is not kept as one speech played whole: its
// first audio at its first start, its end at the end of its last audio, and
// not cut. Its words, delivered confirmed, then answer a request.
func TestASpeechWhoseWriterStallsIsPlayedWhole(t *testing.T) {
	log := &replayLog{}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &pacedSilence{rate: replaySpeakerRate}, replaySpeakerRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	t.Cleanup(watchSpeech(out, log))
	part, format := voicePCM(200 * time.Millisecond)
	from := time.Now()
	log.said(1, "part-1", "The build is green, and the tap is merged.", time.Now(), 1)
	pb := out.Begin(audio.InputVoice, uint64(1))
	if err := pb.WriteAll(t.Context(), part, format); err != nil {
		t.Fatal(err)
	}
	if err := pb.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	stalled := time.Now()
	time.Sleep(600 * time.Millisecond) // the writer stalls past the speaker's end of a speech
	resumed := time.Now()
	if err := pb.WriteAll(t.Context(), part, format); err != nil {
		t.Fatal(err)
	}
	if err := pb.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	for s := log.snapshot().spoken; len(s) != 1 || !s[0].EndedAt.After(resumed); s = log.snapshot().spoken {
		if t.Context().Err() != nil {
			t.Fatalf("the speech's last audio never ended: %+v", s)
		}
		out.FlushSpeech()
		time.Sleep(10 * time.Millisecond)
	}
	log.delivered([]string{"part-1"}, voice.OutcomeConfirmed, 0, 1)
	s := log.snapshot().spoken[0]
	switch {
	case s.Played.IsZero() || !s.Played.Before(stalled):
		t.Errorf("the speech's first audio is at %v; want its first start, before the stall at %v", s.Played, stalled)
	case s.state() != "played":
		t.Errorf("the speech is %q, want played whole", s.state())
	}
	if got := codeCheck(&corpusRequest{Outcomes: []corpusOutcome{{Answer: true}}}, &requestRun{from: from, to: from.Add(time.Minute), spoken: []spokenText{s}}); !got.Useful {
		t.Errorf("the speech is no answer: %s", got.Why)
	}
}
