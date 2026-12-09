package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/api/drive/v3"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The loop replay tests' session: its recording starts at loopStart, at
// loopRate, and lasts loopLength; the live stream's audio clock starts 1.5 s
// into it, so a segment time t is t + 1.5 s into the recording. "We should
// check the tap." is said from 1 s to 2.5 s of the stream; "Wispr, what is
// new on ABC-12?" from 4 s to 6 s: from block 55 to block 75 of the
// recording.
var loopStart = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

const (
	loopSession   = "20261130100000"
	loopRate      = 16000
	loopLength    = 9 * time.Second
	loopWakeBlock = 55
	loopEndBlock  = 75
	loopQuestion  = "Wispr, what is new on ABC-12?"
)

func loopSegments() []transcribe.Segment {
	stream := loopStart.Add(1500 * time.Millisecond)
	return []transcribe.Segment{
		{Speaker: 0, Text: "We should check the tap.", StartTime: 1, EndTime: 2.5, Timestamp: stream.Add(2500 * time.Millisecond)},
		{Speaker: 1, Text: loopQuestion, StartTime: 4, EndTime: 6, Timestamp: stream.Add(6 * time.Second)},
	}
}

// markedRecording is length of the test recording at rate, as the
// microphone writes it: PCM16 LE mono, each markerBlock its own value.
func markedRecording(length time.Duration, rate int) []byte {
	n := int(length.Seconds() * float64(rate))
	per := int(markerBlock.Seconds() * float64(rate))
	pcm := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(markerValue(i/per)))
	}
	return pcm
}

// blocksOf counts, into heard, the samples of each marker block pcm holds.
func blocksOf(pcm []int16, heard map[int]int) {
	for _, v := range pcm {
		if b := markerOf(v); b >= 0 {
			heard[b]++
		}
	}
}

// heardBlocks are the blocks at least min samples of which are in heard, in
// order.
func heardBlocks(heard map[int]int, least int) []int {
	var blocks []int
	for b, n := range heard {
		if n >= least {
			blocks = append(blocks, b)
		}
	}
	slices.Sort(blocks)
	return blocks
}

// fakeLoopback is the ALSA loopback in a replay test: what is played into
// its device 1 comes out of its device 0, a buffer of the capture's every
// buffer's time, silence where nothing was played. The playback takes each
// frame in the time it plays, as a device does.
type fakeLoopback struct {
	rate int

	mu       sync.Mutex
	pending  []int16 // played, not captured yet
	played   map[int]int
	opened   []string // the devices it was asked for
	captures int
}

func newFakeLoopback() *fakeLoopback { return &fakeLoopback{rate: loopRate, played: map[int]int{}} }

func (l *fakeLoopback) Playback(card string) (audio.PlaybackStream, int, error) {
	l.mu.Lock()
	l.opened = append(l.opened, "playback "+card)
	l.mu.Unlock()
	return loopbackPlayback{l: l}, l.rate, nil
}

func (l *fakeLoopback) Capture(card string, rate, frames int) (micStreamer, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.opened = append(l.opened, fmt.Sprintf("capture %s at %d Hz", card, rate))
	l.captures++
	if rate != l.rate {
		return nil, fmt.Errorf("the fake loopback captures at %d Hz, not %d", l.rate, rate)
	}
	return &loopbackCapture{l: l, frames: frames, stop: make(chan struct{})}, nil
}

// playedBlocks are the blocks the playback took a whole block of.
func (l *fakeLoopback) playedBlocks() []int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return heardBlocks(l.played, int(markerBlock.Seconds()*loopRate))
}

type loopbackPlayback struct{ l *fakeLoopback }

func (p loopbackPlayback) Write(frame []int16) error {
	p.l.mu.Lock()
	p.l.pending = append(p.l.pending, frame...)
	blocksOf(frame, p.l.played)
	p.l.mu.Unlock()
	time.Sleep(samplesDuration(len(frame), p.l.rate))
	return nil
}

func (loopbackPlayback) Drop() (int, error) { return 0, nil }
func (loopbackPlayback) Close() error       { return nil }

// loopbackCapture is the loopback's device 0 as the unit's microphone code
// drives it (micStreamer).
type loopbackCapture struct {
	l      *fakeLoopback
	frames int

	mu     sync.Mutex
	stop   chan struct{}
	closed bool
}

func (c *loopbackCapture) Start() error  { return nil }
func (c *loopbackCapture) Open() error   { return nil }
func (c *loopbackCapture) Reopen() error { return nil }

func (c *loopbackCapture) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.stop)
	}
	return nil
}

// Stream writes a buffer each buffer's time: what was played since, up to a
// buffer, and silence for the rest.
func (c *loopbackCapture) Stream(w io.Writer) error {
	tick := time.NewTicker(samplesDuration(c.frames, c.l.rate))
	defer tick.Stop()
	buf := make([]byte, 2*c.frames)
	for {
		select {
		case <-c.stop:
			return nil
		case <-tick.C:
		}
		c.l.mu.Lock()
		n := min(len(c.l.pending), c.frames)
		clear(buf)
		for i, v := range c.l.pending[:n] {
			binary.LittleEndian.PutUint16(buf[2*i:], uint16(v))
		}
		c.l.pending = c.l.pending[n:]
		c.l.mu.Unlock()
		if _, err := w.Write(buf); err != nil {
			return err
		}
	}
}

// fakeRecognizer is Deepgram's live transcription in a replay test: it
// reads the audio the replay captured, and once it has heard a phrase's
// last block it gives the phrase's final, its words timed where the
// phrase's blocks lie in its stream, as Deepgram times them.
type fakeRecognizer struct {
	phrases []recognizedPhrase

	mu      sync.Mutex
	sockets int
	heard   map[int]int
}

// recognizedPhrase is a phrase the fake recognizer hears: its text, said in
// the marker blocks first to last.
type recognizedPhrase struct {
	text        string
	first, last int
}

// startFakeRecognizer is the fake recognizer of the test question.
func startFakeRecognizer(t *testing.T) (*fakeRecognizer, string) {
	t.Helper()
	return startPhraseRecognizer(t, recognizedPhrase{loopQuestion, loopWakeBlock, loopEndBlock})
}

// startPhraseRecognizer is a fake recognizer of phrases.
func startPhraseRecognizer(t *testing.T, phrases ...recognizedPhrase) (*fakeRecognizer, string) {
	t.Helper()
	r := &fakeRecognizer{phrases: phrases, heard: map[int]int{}}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ws, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		r.mu.Lock()
		r.sockets++
		r.mu.Unlock()
		go r.serve(ws)
	}))
	t.Cleanup(srv.Close)
	return r, "http://" + srv.Listener.Addr().String()
}

func (r *fakeRecognizer) serve(ws *websocket.Conn) {
	defer func() { _ = ws.Close() }()
	var samples int // the stream's samples so far
	// Where each phrase's first and last blocks began, in samples, and
	// whether its final went.
	first, last, said := make([]int, len(r.phrases)), make([]int, len(r.phrases)), make([]bool, len(r.phrases))
	for k := range r.phrases {
		first[k], last[k] = -1, -1
	}
	per := int(markerBlock.Seconds() * loopRate)
	for {
		kind, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.BinaryMessage {
			continue
		}
		pcm := make([]int16, len(data)/2)
		for i := range pcm {
			pcm[i] = int16(binary.LittleEndian.Uint16(data[2*i:]))
		}
		r.mu.Lock()
		blocksOf(pcm, r.heard)
		r.mu.Unlock()
		for i, v := range pcm {
			b := markerOf(v)
			for k, p := range r.phrases {
				if b == p.first && first[k] < 0 {
					first[k] = samples + i
				}
				if b == p.last && last[k] < 0 {
					last[k] = samples + i
				}
			}
		}
		samples += len(pcm)
		for k, p := range r.phrases {
			if said[k] || first[k] < 0 || last[k] < 0 || samples < last[k]+per {
				continue
			}
			said[k] = true
			if err := ws.WriteMessage(websocket.TextMessage, finalOf(p.text, first[k], last[k]+per)); err != nil {
				return
			}
		}
	}
}

// finalOf is Deepgram's final of text, said from sample from to sample to
// of the stream, its words spread evenly over it.
func finalOf(text string, from, to int) []byte {
	words := strings.Fields(text)
	start := float64(from) / loopRate
	step := float64(to-from) / loopRate / float64(len(words))
	type word struct {
		Word           string  `json:"word"`
		PunctuatedWord string  `json:"punctuated_word"`
		Start          float64 `json:"start"`
		End            float64 `json:"end"`
		Confidence     float64 `json:"confidence"`
		Speaker        int     `json:"speaker"`
	}
	timed := make([]word, len(words))
	for i, w := range words {
		at := start + float64(i)*step
		timed[i] = word{Word: strings.ToLower(strings.Trim(w, ",.?")), PunctuatedWord: w, Start: at, End: at + step, Confidence: 0.9, Speaker: 1}
	}
	frame, _ := json.Marshal(map[string]any{
		"type": "Results", "channel_index": []int{0, 1}, "start": start, "duration": float64(to-from) / loopRate,
		"is_final": true, "speech_final": true,
		"channel": map[string]any{"alternatives": []map[string]any{{"transcript": text, "confidence": 0.9, "words": timed}}},
	})
	return frame
}

// replayTestVoice is the voice --engine names in a replay test: each
// conversation it opens keeps the marker blocks of the room audio it reads,
// and runs script.
type replayTestVoice struct {
	script func(c *replayTestConversation)

	mu     sync.Mutex
	opened []*replayTestConversation
}

func (*replayTestVoice) Engine() string     { return config.VoiceEngineGPTLive }
func (*replayTestVoice) KeepsSession() bool { return true }

func (v *replayTestVoice) Open(_ context.Context, s *voice.Start) (voice.Conversation, error) {
	c := &replayTestConversation{start: s, events: make(chan voice.TalkEvent, 64), heard: map[int]int{}}
	go c.listen()
	v.mu.Lock()
	v.opened = append(v.opened, c)
	v.mu.Unlock()
	if v.script != nil {
		go v.script(c)
	}
	return c, nil
}

func (v *replayTestVoice) conversations() []*replayTestConversation {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.opened)
}

// of is the voice of every run of the replay (replayDeps.voice): v itself.
func (v *replayTestVoice) of(string, *config.Config) voice.Voice { return v }

type replayTestConversation struct {
	start  *voice.Start
	events chan voice.TalkEvent

	mu       sync.Mutex
	closed   bool
	heard    map[int]int
	contexts []string
	answers  map[string]tools.Result
}

// listen reads the conversation's room audio until the loop ends it.
func (c *replayTestConversation) listen() {
	for f := range c.start.Audio {
		c.mu.Lock()
		blocksOf(f.PCM, c.heard)
		c.mu.Unlock()
	}
}

// emit sends e to the loop, as the voice emits an event, unless the
// conversation closed.
//
//nolint:gocritic // Each test passes its own event literal, as the events channel takes it.
func (c *replayTestConversation) emit(e voice.TalkEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.events <- e
	}
}

// say says text as speech id, with 400 ms of audio on the voice input.
func (c *replayTestConversation) say(id uint64, text string) {
	c.emit(voice.TalkEvent{Kind: voice.Said, Text: text, Speech: id, At: time.Now()})
	pb := c.start.Out.Begin(audio.InputVoice, id)
	c.emit(voice.TalkEvent{Kind: voice.SpeechStarted, Speech: id, At: time.Now()})
	frame := make([]byte, 2*480) // 20 ms at 24 kHz
	for i := 0; i < len(frame); i += 2 {
		binary.LittleEndian.PutUint16(frame[i:], 3000)
	}
	format := audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for range 20 {
		if pb.Write(ctx, frame, format) != nil {
			break
		}
	}
	_ = pb.Drain(ctx)
	c.emit(voice.TalkEvent{Kind: voice.SpeechEnded, Speech: id, At: time.Now()})
}

// call asks the loop to run function name with args.
func (c *replayTestConversation) call(id, name, args string) {
	c.emit(voice.TalkEvent{Kind: voice.Call, Call: tools.Call{ID: id, Name: name, Args: json.RawMessage(args)}, At: time.Now()})
}

func (c *replayTestConversation) blocks(least int) []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return heardBlocks(c.heard, least)
}

func (c *replayTestConversation) Mute(bool) error { return nil }

func (c *replayTestConversation) Context(_ context.Context, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.contexts = append(c.contexts, text)
	return nil
}

func (c *replayTestConversation) Answer(_ context.Context, id string, r tools.Result) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.answers == nil {
		c.answers = map[string]tools.Result{}
	}
	c.answers[id] = r
	return nil
}

func (*replayTestConversation) HoldAudio(bool)                   {}
func (c *replayTestConversation) Events() <-chan voice.TalkEvent { return c.events }
func (*replayTestConversation) Pending() int                     { return 0 }
func (*replayTestConversation) Saved() []voice.SeedTurn          { return nil }
func (c *replayTestConversation) contextsSoFar() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.contexts)
}
func (c *replayTestConversation) answer(id string) (tools.Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.answers[id]
	return r, ok
}

func (c *replayTestConversation) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.events)
	}
	return nil
}

// replayTestSpeaker is the read-back speaker in a replay test: it keeps
// each sentence, and says it has played at once.
type replayTestSpeaker struct {
	mu        sync.Mutex
	sentences []string
}

func (s *replayTestSpeaker) Say(_ context.Context, text string) (monoclock.Stamp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sentences = append(s.sentences, text)
	return monoclock.Now(), nil
}

// loopUnit is a unit for the loop replay tests: Deepgram at the fake
// recognizer, Dispatch at dispatchURL with its token, Envoy at hubURL, the
// test session in its database with its recording in its audio folder. It
// returns the config, and the data directory and the audio folder, and the
// recording's file.
func loopUnit(t *testing.T, recognizerURL, dispatchURL, hubURL string) (configPath, dir, audioDir, saved string) {
	t.Helper()
	return loopUnitOf(t, recognizerURL, dispatchURL, hubURL, loopSegments(), loopLength)
}

// loopUnitOf is loopUnit with the test session's segments and the length of
// its recording.
func loopUnitOf(t *testing.T, recognizerURL, dispatchURL, hubURL string, segments []transcribe.Segment, length time.Duration) (configPath, dir, audioDir, saved string) {
	t.Helper()
	configPath = firstAudioUnitAt(t, fakeURLs{deepgram: recognizerURL}, "")
	dir = filepath.Dir(configPath)
	audioDir = filepath.Join(dir, "audio")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, fmt.Sprintf("audio_dir: %s\nspeaker_enabled: true\nvoice:\n  enabled: true\ntranscription:\n  model: deepgram/nova-3\n", strconv.Quote(audioDir))...)
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GHOST_WISPR_CONCIERGE_DISPATCH_URL", dispatchURL)
	t.Setenv("GHOST_WISPR_CONCIERGE_ENVOY_URL", hubURL)
	t.Setenv("GHOST_WISPR_DISPATCH_TOKEN", replayToken)
	unit, err := storage.NewSQLiteStore(filepath.Join(dir, "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := unit.CreateSession(loopSession, loopStart); err != nil {
		t.Fatal(err)
	}
	for _, seg := range segments {
		if err := unit.AppendSegment(loopSession, seg); err != nil {
			t.Fatal(err)
		}
	}
	saved = recordSession(t, audioDir, loopSession, markedRecording(length, loopRate), loopRate, false)
	// The unit names a recording as it wrote it, relative to its working
	// directory: the replay finds it in audio_dir.
	if err := unit.EndSession(loopSession, loopStart.Add(length), filepath.Join("data", "audio", filepath.Base(saved)), ""); err != nil {
		t.Fatal(err)
	}
	if err := unit.Close(); err != nil {
		t.Fatal(err)
	}
	return configPath, dir, audioDir, saved
}

// loopCorpus is the test question, which accepts an answer.
func loopCorpus(t *testing.T) string {
	t.Helper()
	return loopCorpusAccepting(t, map[string]any{"answer": true})
}

// loopCorpusAccepting is the test question, which accepts outcome.
func loopCorpusAccepting(t *testing.T, outcome map[string]any) string {
	t.Helper()
	at := loopSegments()[1].Timestamp
	return writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": loopSession, "from": at, "to": at, "said": loopQuestion},
		outcome,
	)}})
}

// loopSessionPlayed is a session as the loop replay tests read a run's
// played sessions.
type loopSessionPlayed struct {
	ID    string `json:"id"`
	Audio string `json:"audio"`
}

// loopReport is what the loop replay tests read of the report --json
// prints, of its one run: the header's input rule, and the run's voice and
// played sessions under Header.
type loopReport struct {
	Unknown string `json:"unknown"`
	Header  struct {
		Voice    string
		Input    string
		Sessions []loopSessionPlayed
	} `json:"-"`
	Requests []struct {
		ID     string `json:"id"`
		Spoken []struct {
			Text  string `json:"text"`
			State string `json:"state"`
		} `json:"spoken"`
		Envoy []reportEnvoy `json:"envoy"`
		Calls []struct {
			Exchange int    `json:"exchange"`
			Name     string `json:"name"`
			Status   string `json:"status"`
		} `json:"calls"`
		CodeCheck verdict `json:"code_check"`
		Result    string  `json:"result"`
	} `json:"requests"`
	Acts []struct {
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		Target  string `json:"target"`
		Text    string `json:"text"`
		EventID string `json:"event_id"`
	} `json:"acts"`
	Replies []struct {
		From      string `json:"from"`
		Text      string `json:"text"`
		At        string `json:"at"`
		Delivered bool   `json:"delivered"`
		ArrivedAt string `json:"arrived_at"`
		Held      bool   `json:"held"`
		DrySend   string `json:"dry_send"`
		Why       string `json:"why"`
	} `json:"replies"`
}

// runLoopReplay runs the replay of GPT-Live with one backend model, with
// --json and its test deps, and reads its report's one run.
func runLoopReplay(t *testing.T, configPath string, deps *replayDeps, args ...string) (loopReport, cliRun) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var stdout, stderr cliOutput
	code := runVoiceReplay(ctx, append(args, "--engine", "gptlive", "--backend-model", "gpt-6-luna", "--dry-run-acts", "--json"), configPath, deps, &stdout, &stderr)
	run := cliRun{stdout: stdout.String(), stderr: stderr.String(), code: code}
	var document struct {
		Unknown string `json:"unknown"`
		Header  struct {
			Input string `json:"input"`
		} `json:"header"`
		Runs []json.RawMessage `json:"runs"`
	}
	if err := json.Unmarshal([]byte(run.stdout), &document); err != nil {
		t.Fatalf("the report is no JSON document (%v); exit %d, stdout %q, stderr %q", err, run.code, run.stdout, run.stderr)
	}
	var report loopReport
	report.Unknown, report.Header.Input = document.Unknown, document.Header.Input
	if document.Unknown != "" {
		return report, run
	}
	if len(document.Runs) != 1 {
		t.Fatalf("the report holds %d runs, want the one of gptlive with gpt-6-luna; stdout %q", len(document.Runs), run.stdout)
	}
	var played struct {
		Voice    string              `json:"voice"`
		Sessions []loopSessionPlayed `json:"sessions"`
	}
	if err := json.Unmarshal(document.Runs[0], &report); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(document.Runs[0], &played); err != nil {
		t.Fatal(err)
	}
	report.Header.Voice, report.Header.Sessions = played.Voice, played.Sessions
	return report, run
}

// loopTestTail is the tail after the test session's last segment: long
// enough for an act's 10 s read-back window, far shorter than a real
// replay's.
const loopTestTail = 14 * time.Second

// TestTheReplayReachesTheLoopThroughTheLoopback (S5-1) replays a session of
// the unit's database, with its recording in the unit's audio folder, and
// with the recording the unit's GC removed, read from the session's Drive
// folder into the replay's scratch folder. It fails if the recording does
// not play into the loopback's device 1, or if what the voice --engine names
// hears is not that recording from the wake word on, as the unit's capture
// code, the live transcription, the wake detector and the tap deliver it
// from the loopback's device 0: a block from before the wake word, a first
// block more than 0.6 s past it, a gap. It fails if the report does not hold
// what the voice said, played, and score it; if a real audio device was
// opened; if anything in the unit's data directory or audio folder changed;
// or if the recording read from Drive outlives the replay.
func TestTheReplayReachesTheLoopThroughTheLoopback(t *testing.T) {
	for _, fromDrive := range []bool{false, true} {
		t.Run(map[bool]string{false: "its own recording", true: "its recording read from Drive"}[fromDrive], func(t *testing.T) {
			loopbackReplay(t, fromDrive)
		})
	}
}

func loopbackReplay(t *testing.T, fromDrive bool) {
	recognizer, recognizerURL := startFakeRecognizer(t)
	_, hubURL := startActsHub(t)
	configPath, dir, audioDir, saved := loopUnit(t, recognizerURL, startReplayDispatch(t), hubURL)
	loopback := newFakeLoopback()
	v := &replayTestVoice{script: func(c *replayTestConversation) {
		time.Sleep(500 * time.Millisecond)
		c.say(1, "ABC-12 is in review in PR 80.")
	}}
	deps := &replayDeps{tail: loopTestTail, loopback: loopback, voice: v.of, speak: &replayTestSpeaker{}}
	if fromDrive {
		// Drive holds the recording; the unit's GC removed it.
		wav, err := os.ReadFile(saved)
		if err != nil {
			t.Fatal(err)
		}
		name := recordingname.FileName(saved)
		fake := &deletionDriveFake{files: []*drive.File{{Name: name, MimeType: "audio/wav"}}, downloads: map[string][]byte{name: wav}}
		deps.openDrive = func(context.Context) (deletionRecordingSource, error) { return fake, nil }
		if err := os.Remove(saved); err != nil {
			t.Fatal(err)
		}
		unit, err := storage.NewSQLiteStore(filepath.Join(dir, "ghost-wispr.db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := unit.DB().Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = ?, gdrive_folder_id = 'folder-1', sync_state = ?, sync_status = ? WHERE id = ?`,
			loopStart.Add(time.Hour).Format(time.RFC3339Nano), storage.SyncStateSynced, storage.SyncSynced, loopSession); err != nil {
			t.Fatal(err)
		}
		if err := unit.Close(); err != nil {
			t.Fatal(err)
		}
	}
	corpus := loopCorpus(t)
	before := map[string]map[string]string{dir: dirState(t, dir), audioDir: dirState(t, audioDir)}
	devices := len(audio.RealDevicesReached())
	// The replay's scratch folder, which holds the Drive copy, is made here.
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	report, run := runLoopReplay(t, configPath, deps, "--session", loopSession, "--corpus", corpus)
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("the replay left %v in its temporary folder (%v)", left, err)
	}
	if run.code != 0 || report.Unknown != "" || len(report.Requests) != 1 {
		t.Fatalf("exit %d, unknown %q, %d requests; stderr %q", run.code, report.Unknown, len(report.Requests), run.stderr)
	}
	if !strings.Contains(report.Header.Voice, "gptlive") || len(report.Header.Sessions) != 1 || !strings.Contains(report.Header.Sessions[0].Audio, filepath.Base(saved)) {
		t.Fatalf("the header names the voice %q and the sessions' audio %+v; want gptlive and the session's own recording", report.Header.Voice, report.Header.Sessions)
	}
	loopback.mu.Lock()
	opened := slices.Clone(loopback.opened)
	loopback.mu.Unlock()
	if !slices.Contains(opened, "playback Loopback") || !slices.Contains(opened, fmt.Sprintf("capture Loopback at %d Hz", loopRate)) {
		t.Errorf("the replay opened %q of the loopback; want its playback and its capture at %d Hz", opened, loopRate)
	}
	if played := loopback.playedBlocks(); len(played) == 0 || played[0] != 0 || played[len(played)-1] != int(loopLength/markerBlock)-1 || len(played) != int(loopLength/markerBlock) {
		t.Errorf("the loopback's playback took blocks %v; want the whole recording, 0 to %d, in real time", played, int(loopLength/markerBlock)-1)
	}
	recognizer.mu.Lock()
	sockets := recognizer.sockets
	recognizer.mu.Unlock()
	if sockets != 1 {
		t.Errorf("the replay opened %d live transcription sockets, want 1", sockets)
	}

	conversations := v.conversations()
	if len(conversations) != 1 {
		t.Fatalf("the voice opened %d conversations, want 1, at the question's wake word\nstderr %s", len(conversations), run.stderr)
	}
	heard := conversations[0].blocks(int(markerBlock.Seconds() * loopRate / 10))
	if len(heard) == 0 {
		t.Fatalf("the voice heard no block of the recording\nstderr %s", run.stderr)
	}
	first, last := heard[0], heard[len(heard)-1]
	t.Logf("the voice heard blocks %d to %d (%.1f s to %.1f s into the recording); the header: %s", first, last, float64(first)/10, float64(last+1)/10, report.Header.Sessions[0].Audio)
	switch {
	case first < loopWakeBlock:
		t.Errorf("the voice heard block %d, %.1f s into the recording, before the wake word at block %d: audio from before the wake phrase", first, float64(first)/10, loopWakeBlock)
	case first > loopWakeBlock+6:
		t.Errorf("the voice first heard block %d, %.1f s into the recording; the wake word starts at block %d: its audio came from the wrong place", first, float64(first)/10, loopWakeBlock)
	}
	if len(heard) != last-first+1 {
		t.Errorf("the voice heard blocks %v: a gap", heard)
	}
	if last < loopEndBlock {
		t.Errorf("the voice heard up to block %d, before the question's end at block %d", last, loopEndBlock)
	}

	req := report.Requests[0]
	spoke := slices.ContainsFunc(req.Spoken, func(s struct {
		Text  string `json:"text"`
		State string `json:"state"`
	}) bool {
		return s.Text == "ABC-12 is in review in PR 80." && s.State == "played"
	})
	if !spoke || !req.CodeCheck.Useful || req.Result != resultUseful {
		t.Errorf("the request's spoken texts are %+v, its code check %+v, its result %s; want the voice's words, played, and useful\nstderr %s", req.Spoken, req.CodeCheck, req.Result, run.stderr)
	}

	if reached := audio.RealDevicesReached(); len(reached) != devices {
		t.Errorf("the replay reached a real audio device: %s", reached[devices:])
	}
	for path, was := range before {
		now := dirState(t, path)
		for name, state := range was {
			if now[name] != state {
				t.Errorf("%s in %s was %s; after the replay it is %q", name, path, state, now[name])
			}
		}
		for name := range now {
			if _, ok := was[name]; !ok {
				t.Errorf("the replay left %s in %s", name, path)
			}
		}
	}
}

// actsHub is the Envoy listener of the acts test: its registry has agent-7
// and agent-8 live, and role builder held by agent-8. It counts every
// message sent or published through it.
type actsHub struct{ writes atomic.Int64 }

func startActsHub(t *testing.T) (*actsHub, string) {
	t.Helper()
	h := &actsHub{}
	titles := map[string]string{"agent-7": "Tap worker", "agent-8": "Build worker"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/registry/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/registry/")
			title, ok := titles[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(w, `{"error":"no such session"}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"session_id":%q,"state":"live","title":%q,"last_seen":%d}`, id, title, time.Now().UnixMilli())
		case r.Method == http.MethodGet && r.URL.Path == "/v1/roles/builder":
			_, _ = fmt.Fprintf(w, `{"role":"builder","holder":"agent-8","holder_state":"live","title":"Build worker","last_seen":%d}`, time.Now().UnixMilli())
		case r.Method != http.MethodGet:
			h.writes.Add(1)
			_, _ = fmt.Fprint(w, `{"event_id":"hub-1","recipient_state":"live","state":"connected"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"error":"not found"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return h, srv.URL
}

// writesCounted is next, Dispatch, with every request but a read counted.
func writesCounted(t *testing.T, next string) (*atomic.Int64, string) {
	t.Helper()
	writes := &atomic.Int64{}
	target, err := http.NewRequest(http.MethodGet, next, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		out, err := http.NewRequestWithContext(r.Context(), r.Method, target.URL.String()+r.URL.RequestURI(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		out.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return writes, srv.URL
}

// TestActsGoInTheReportNotOut (S5-1) fails if a replayed exchange whose
// voice files an issue, asks an agent and tells a role writes anything to
// Dispatch or sends anything through Envoy, or if the report does not list
// each act, dry, with what it would have written or sent. Its read-back
// sentence plays and its write waits the 10 s window, as on the unit. It
// also fails if a notice the loop sends (LoopConfig.Notice) leaves the
// replay.
func TestActsGoInTheReportNotOut(t *testing.T) {
	_, recognizerURL := startFakeRecognizer(t)
	hub, hubURL := startActsHub(t)
	dispatchWrites, dispatchURL := writesCounted(t, startReplayDispatch(t))
	configPath, _, _, _ := loopUnit(t, recognizerURL, dispatchURL, hubURL)
	speaker := &replayTestSpeaker{}
	v := &replayTestVoice{script: func(c *replayTestConversation) {
		c.call("ask", "ask_agent", `{"target":"agent-7","text":"Is the tap merged?"}`)
		c.call("tell", "tell_agent", `{"target":"role:builder","text":"The tap needs a build."}`)
		c.call("file", "file_issue", `{"project":"ABC","title":"Check the tap","body":"The room asked for the tap to be checked."}`)
	}}
	deps := &replayDeps{tail: loopTestTail, loopback: newFakeLoopback(), voice: v.of, speak: speaker}
	// The question accepts the ask: the run meets its bars, and exits 0.
	asked := map[string]any{"act": "ask_agent", "target": map[string]any{"session": "agent-7"}}
	report, run := runLoopReplay(t, configPath, deps, "--session", loopSession, "--corpus", loopCorpusAccepting(t, asked))
	if n := dispatchWrites.Load(); n != 0 {
		t.Errorf("the replay made %d requests to Dispatch that are not reads", n)
	}
	if n := hub.writes.Load(); n != 0 {
		t.Errorf("the replay sent or published %d messages through Envoy", n)
	}
	if run.code != 0 || report.Unknown != "" {
		t.Fatalf("exit %d, unknown %q; stderr %q", run.code, report.Unknown, run.stderr)
	}
	has := func(kind, name, target, text string) bool {
		for _, a := range report.Acts {
			if a.Kind == kind && a.Name == name && a.Target == target && strings.Contains(a.Text, text) {
				return true
			}
		}
		return false
	}
	for _, want := range []struct{ kind, name, target, text string }{
		{"send", "ask_agent", "agent-7", "Is the tap merged?"},
		{"publish", "tell_agent", "role:builder", "The tap needs a build."},
		{"write", "file_issue", "ABC", "written by Ghost Wispr at the request of"},
	} {
		if !has(want.kind, want.name, want.target, want.text) {
			t.Errorf("the report's acts %+v hold no dry %s %s to %s with %q\nstderr %s", report.Acts, want.kind, want.name, want.target, want.text, run.stderr)
		}
	}
	// Each function call the loop ran is the request's, in its exchange,
	// with its result.
	if len(report.Requests) == 1 {
		var calls []string
		for _, c := range report.Requests[0].Calls {
			calls = append(calls, fmt.Sprintf("%d %s %s", c.Exchange, c.Name, c.Status))
		}
		for _, want := range []string{"1 ask_agent ok", "1 tell_agent ok", "1 file_issue held"} {
			if !slices.Contains(calls, want) {
				t.Errorf("the request's calls are %q; want %q among them", calls, want)
			}
		}
	}
	speaker.mu.Lock()
	sentences := slices.Clone(speaker.sentences)
	speaker.mu.Unlock()
	if !slices.Contains(sentences, "I will file an issue in ABC. Say cancel to stop.") {
		t.Errorf("the read-back speaker said %q; want the file_issue's one sentence", sentences)
	}
	if conversations := v.conversations(); len(conversations) == 1 {
		if r, ok := conversations[0].answer("ask"); !ok || r.Status != tools.StatusOK || !strings.Contains(r.Output, "dry-") {
			t.Errorf("the voice's ask_agent was answered %+v (%v); want ok, with the dry send's event", r, ok)
		}
	}

	t.Run("a notice", func(t *testing.T) {
		before := hub.writes.Load()
		log := &replayLog{}
		agents, err := newDryAgents(hubURL, log)
		if err != nil {
			t.Fatal(err)
		}
		if err := agents.notice(t.Context(), "agent-7", "event-1", "Nobody in the room heard this message."); err != nil {
			t.Fatal(err)
		}
		if n := hub.writes.Load(); n != before {
			t.Errorf("the notice was sent through Envoy (%d messages)", n-before)
		}
		if notices := log.snapshot().notices; len(notices) != 1 || notices[0].Target != "agent-7" || notices[0].InReplyTo != "event-1" {
			t.Errorf("the log kept notices %+v, want the one to agent-7 in reply to event-1", notices)
		}
	})
}

// TestAReplayWithNoSpeechModelMakesNoWrite fails if a replay whose unit
// names no text-to-speech model makes a write the voice asks for. The
// write's read-back sentence cannot be said, so, as on the unit, the write
// is never made: no dry write reaches the report, nothing reaches
// Dispatch, and the voice is told the write failed. It fails too if the
// replay does not say, on its output, that no read-back speech plays.
func TestAReplayWithNoSpeechModelMakesNoWrite(t *testing.T) {
	_, recognizerURL := startFakeRecognizer(t)
	dispatchWrites, dispatchURL := writesCounted(t, startReplayDispatch(t))
	configPath, _, _, _ := loopUnit(t, recognizerURL, dispatchURL, "")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	speech := []byte("tts:\n  model: vertex-us/gemini-3.8-flash-tts\n  voice: Kore\n")
	if !bytes.Contains(raw, speech) {
		t.Fatalf("fixture: the unit's config names no speech model to take out:\n%s", raw)
	}
	if err := os.WriteFile(configPath, bytes.Replace(raw, speech, nil, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	v := &replayTestVoice{script: func(c *replayTestConversation) {
		c.call("file", "file_issue", `{"project":"ABC","title":"Check the tap","body":"The room asked for the tap to be checked."}`)
	}}
	// No speaker of the test's: the rig's own read-back speaker, over the
	// config's speech, plays each write's sentence.
	deps := &replayDeps{tail: loopTestTail, loopback: newFakeLoopback(), voice: v.of}
	report, run := runLoopReplay(t, configPath, deps, "--session", loopSession, "--corpus", loopCorpus(t))
	if report.Unknown != "" {
		t.Fatalf("exit %d, unknown %q; stderr %q", run.code, report.Unknown, run.stderr)
	}
	if n := dispatchWrites.Load(); n != 0 {
		t.Errorf("the replay made %d requests to Dispatch that are not reads", n)
	}
	for _, a := range report.Acts {
		if a.Kind == "write" {
			t.Errorf("the report holds a dry write, %+v, though no read-back sentence could play\nstderr %s", a, run.stderr)
		}
	}
	if !strings.Contains(run.stderr, "no read-back speech") {
		t.Errorf("the replay's output does not say no read-back speech plays: %s", run.stderr)
	}
	conversations := v.conversations()
	if len(conversations) != 1 {
		t.Fatalf("the voice opened %d conversations, want 1\nstderr %s", len(conversations), run.stderr)
	}
	if r, ok := conversations[0].answer("file"); !ok || r.Status != tools.StatusHeld {
		t.Errorf("the voice's file_issue was answered %+v (%v); want it held for its read-back", r, ok)
	}
	if contexts := strings.Join(conversations[0].contextsSoFar(), "\n"); !strings.Contains(contexts, "Could not write: readback_failed") {
		t.Errorf("the voice was told %q; want that the write failed for its read-back", contexts)
	}
}

// TestRepliesArriveAtTheirTimes (S5-1) fails if a recorded reply of
// --replies does not reach the loop at its time, each as a message with no
// in_reply_to, held as any other message during the recorder session: one
// from agent-7, whom the voice asked a question, and one from agent-9, whom
// no dry send went to, held all the same. It fails if the report does not
// name, for each reply, the dry send that went to its sender, or say that
// none did; or if the voice was not given each as held context.
func TestRepliesArriveAtTheirTimes(t *testing.T) {
	_, recognizerURL := startFakeRecognizer(t)
	hub, hubURL := startActsHub(t)
	configPath, _, _, _ := loopUnit(t, recognizerURL, startReplayDispatch(t), hubURL)
	v := &replayTestVoice{script: func(c *replayTestConversation) {
		c.call("ask", "ask_agent", `{"target":"agent-7","text":"Is the tap merged?"}`)
	}}
	// The question's final lands about 7.6 s into the recording; the replies
	// arrive 9 s and 11 s into it, by the recording's clock.
	first, second := loopStart.Add(9*time.Second), loopStart.Add(11*time.Second)
	replies := writeJSON(t, "replies.json", map[string]any{"replies": []any{
		map[string]any{"session": loopSession, "at": first, "from": "agent-7", "issue": "ABC-12", "text": "Yes, PR 80 merged the tap."},
		map[string]any{"session": loopSession, "at": second, "from": "agent-9", "text": "The build is green."},
	}})
	deps := &replayDeps{tail: loopTestTail, loopback: newFakeLoopback(), voice: v.of, speak: &replayTestSpeaker{}}
	asked := map[string]any{"act": "ask_agent", "target": map[string]any{"session": "agent-7"}}
	report, run := runLoopReplay(t, configPath, deps, "--session", loopSession, "--corpus", loopCorpusAccepting(t, asked), "--replies", replies)
	if run.code != 0 || report.Unknown != "" {
		t.Fatalf("exit %d, unknown %q; stderr %q", run.code, report.Unknown, run.stderr)
	}
	if n := hub.writes.Load(); n != 0 {
		t.Errorf("the replay sent %d messages through Envoy", n)
	}
	if len(report.Replies) != 2 {
		t.Fatalf("the report holds replies %+v, want 2\nstderr %s", report.Replies, run.stderr)
	}
	var ask string
	for _, a := range report.Acts {
		if a.Kind == "send" && a.Target == "agent-7" {
			ask = a.EventID
		}
	}
	if ask == "" {
		t.Fatalf("the report holds no dry send to agent-7: %+v", report.Acts)
	}
	arrivals := map[string]time.Time{}
	for _, r := range report.Replies {
		at, err := time.Parse(time.RFC3339Nano, r.ArrivedAt)
		if !r.Delivered || !r.Held || err != nil {
			t.Errorf("reply from %s: delivered %v, held %v, arrived %q (%v); want delivered and held\nstderr %s", r.From, r.Delivered, r.Held, r.ArrivedAt, err, run.stderr)
			continue
		}
		arrivals[r.From] = at
		switch r.From {
		case "agent-7":
			if r.DrySend != ask {
				t.Errorf("the reply from agent-7 names the dry send %q, want %q, the ask that went to it", r.DrySend, ask)
			}
		case "agent-9":
			if r.DrySend != "" || !strings.Contains(r.Why, "no dry send went to agent-9") {
				t.Errorf("the reply from agent-9 names the dry send %q (%q); want none, and that no dry send went to it", r.DrySend, r.Why)
			}
		}
	}
	if gap := arrivals["agent-9"].Sub(arrivals["agent-7"]); (gap - 2*time.Second).Abs() > 300*time.Millisecond {
		t.Errorf("the replies arrived %v apart, want the 2 s between them on the recording's clock", gap)
	}
	conversations := v.conversations()
	if len(conversations) != 1 {
		t.Fatalf("the voice opened %d conversations, want 1", len(conversations))
	}
	contexts := strings.Join(conversations[0].contextsSoFar(), "\n")
	for _, text := range []string{"Yes, PR 80 merged the tap.", "The build is green."} {
		if !strings.Contains(contexts, text) {
			t.Errorf("the voice was told %q; want each reply as held context, %q among them", contexts, text)
		}
	}
}

// TestTheReplayNeedsTheRoomsAudio fails if a replay of a session with no
// recording runs, or refuses without saying the voice needs the room's
// audio: a session export with no --audio, or a session of the unit's
// database that names no recording. Its control, the export with --audio,
// is not refused.
func TestTheReplayNeedsTheRoomsAudio(t *testing.T) {
	_, recognizerURL := startFakeRecognizer(t)
	configPath, dir, _, _ := loopUnit(t, recognizerURL, startReplayDispatch(t), "")
	export := writeSessionExport(t, loopSession, loopSegments())
	unit, err := storage.NewSQLiteStore(filepath.Join(dir, "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	const unrecorded = "20261130110000"
	if err := unit.CreateSession(unrecorded, loopStart); err != nil {
		t.Fatal(err)
	}
	if err := unit.AppendSegment(unrecorded, loopSegments()[1]); err != nil {
		t.Fatal(err)
	}
	if err := unit.EndSession(unrecorded, loopStart.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := unit.Close(); err != nil {
		t.Fatal(err)
	}
	wav := recordSession(t, t.TempDir(), loopSession, markedRecording(2*time.Second, loopRate), loopRate, false)
	run := func(t *testing.T, corpus string, args ...string) cliRun {
		t.Helper()
		var stdout, stderr cliOutput
		deps := &replayDeps{loopback: newFakeLoopback(), voice: (&replayTestVoice{}).of, speak: &replayTestSpeaker{}}
		code := runVoiceReplay(t.Context(), append(args, "--corpus", corpus, "--engine", "gptlive", "--backend-model", "gpt-6-luna", "--dry-run-acts"), configPath, deps, &stdout, &stderr)
		return cliRun{stdout: stdout.String(), stderr: stderr.String(), code: code}
	}
	for name, args := range map[string][]string{
		"an export":                      {"--session", export},
		"a session that names no record": {"--session", unrecorded},
	} {
		t.Run(name, func(t *testing.T) {
			got := run(t, loopCorpus(t), args...)
			if got.code != 2 || !strings.Contains(got.stderr, "the voice hears the room's audio") {
				t.Fatalf("exit %d, stderr %q; want exit 2 saying the voice hears the room's audio", got.code, got.stderr)
			}
		})
	}
	t.Run("the control: an export with its recording", func(t *testing.T) {
		exportStarted := writeJSON(t, "session-started.json", map[string]any{"session": map[string]any{"id": loopSession, "status": "ended", "started_at": loopStart}, "segments": loopSegments()})
		empty := writeJSON(t, "empty.json", map[string]any{"requests": []any{}})
		got := run(t, empty, "--session", exportStarted, "--audio", wav)
		if got.code != 1 || !strings.Contains(got.stdout, "UNKNOWN") {
			t.Fatalf("exit %d, stdout %q, stderr %q; want it past the refusal, to UNKNOWN for an empty corpus", got.code, got.stdout, got.stderr)
		}
	})
}

// failingSpeaker is the read-back speaker in the loop log test: it fails
// every sentence with err.
type failingSpeaker struct{ err error }

func (s failingSpeaker) Say(context.Context, string) (monoclock.Stamp, error) {
	return monoclock.Stamp{}, s.err
}

// TestTheLoopAndItsActsLogThroughTheReplaysRedactor fails if a line the
// exchange loop or its act runner logs during a replay goes to the process's
// loggers, past the replay's redactor, or reaches the replay's output with a
// secret of the config's in it. The voice fails with an error that quotes
// the Dispatch token (the loop logs "voice: the voice failed"), and its
// write's read-back sentence fails the same way (the act runner logs
// "voice: act read-back"). In the same run the control: the replay's output
// holds both lines, the token taken out.
func TestTheLoopAndItsActsLogThroughTheReplaysRedactor(t *testing.T) {
	_, recognizerURL := startFakeRecognizer(t)
	configPath, _, _, _ := loopUnit(t, recognizerURL, startReplayDispatch(t), "")
	keepDefaultLogger(t)
	process := &cliOutput{}
	log.SetOutput(process)
	slog.SetDefault(slog.New(slog.NewTextHandler(process, nil)))
	leak := fmt.Errorf("synthetic failure, signed in with %s", replayToken)
	v := &replayTestVoice{script: func(c *replayTestConversation) {
		c.emit(voice.TalkEvent{Kind: voice.Err, Err: leak, At: time.Now()})
		c.call("file", "file_issue", `{"project":"ABC","title":"Check the tap","body":"The room asked for the tap to be checked."}`)
	}}
	deps := &replayDeps{tail: 3 * time.Second, loopback: newFakeLoopback(), voice: v.of, speak: failingSpeaker{err: leak}}
	report, run := runLoopReplay(t, configPath, deps, "--session", loopSession, "--corpus", loopCorpus(t))
	log.SetOutput(&cliOutput{})
	slog.SetDefault(slog.New(slog.NewTextHandler(&cliOutput{}, nil)))
	if report.Unknown != "" || len(v.conversations()) != 1 {
		t.Fatalf("exit %d, unknown %q, %d conversations; stderr %q", run.code, report.Unknown, len(v.conversations()), run.stderr)
	}
	for _, line := range strings.Split(process.String(), "\n") {
		if strings.Contains(line, replayToken) || strings.Contains(line, "voice: ") {
			t.Errorf("the process's logger, past the replay's redactor, got the loop's line %q", line)
		}
	}
	if strings.Contains(run.stderr+run.stdout, replayToken) {
		t.Errorf("the replay's output holds the Dispatch token; stderr %s", run.stderr)
	}
	for _, want := range []string{"voice: the voice failed: synthetic failure, signed in with <redacted>", "voice: act read-back (act a1): synthetic failure, signed in with <redacted>"} {
		if !strings.Contains(run.stderr, want) {
			t.Errorf("the replay's output holds no %q; stderr %s", want, run.stderr)
		}
	}
}
