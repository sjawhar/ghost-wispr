package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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
	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The test recording: every markerBlock of it holds one constant sample
// value, markerValue of its index, so whoever receives a stretch of it can
// tell which stretch it was. A constant survives every linear resampler on
// the way (the tap's, GPT-Live's client's), but at a block's two edges.
const markerBlock = 100 * time.Millisecond

func markerValue(block int) int16 { return int16(1000 + 16*block) }

// markerOf is the block a sample value marks, or -1.
func markerOf(v int16) int {
	if v < 1000 || (int(v)-1000)%16 != 0 {
		return -1
	}
	return (int(v) - 1000) / 16
}

// markedRecording is length of the test recording at rate, as the
// microphone writes it: PCM16 LE mono.
func markedRecording(length time.Duration, rate int) []byte {
	n := int(length.Seconds() * float64(rate))
	per := int(markerBlock.Seconds() * float64(rate))
	pcm := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(markerValue(i/per)))
	}
	return pcm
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

// liveFake stands in for GPT-Live's Live WebSocket. It keeps how many
// samples of each block of the test recording reached it, and how many
// audio appends came after a session.close. It hands the turn to the client
// (a delegation) once it has heard block delegateAt, and speaks every
// commentary it is given in words of its own: "Here is the answer: " and
// the commentary, then 1.5 s of audible audio.
type liveFake struct {
	t          *testing.T
	delegateAt int

	mu         sync.Mutex
	blocks     map[int]int
	sessions   int
	afterClose int
	said       []string
}

// liveFakeKey is the OpenAI key the replay's config gives the fake.
const liveFakeKey = "synthetic-openai-key"

// startLiveFake starts the fake and returns it with its provider URL.
func startLiveFake(t *testing.T, delegateAt int) (*liveFake, string) {
	t.Helper()
	f := &liveFake{t: t, delegateAt: delegateAt, blocks: map[int]int{}}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/live/sessions" || r.Header.Get("Authorization") != "Bearer "+liveFakeKey {
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.sessions++
		f.mu.Unlock()
		go f.serve(ws)
	}))
	t.Cleanup(srv.Close)
	return f, srv.URL + "/v1"
}

func (f *liveFake) serve(ws *websocket.Conn) {
	defer func() { _ = ws.Close() }()
	send := func(v any) { _ = ws.WriteJSON(v) }
	delegated, closed := false, false
	for {
		var ev struct {
			Type    string `json:"type"`
			EventID string `json:"event_id"`
			Audio   string `json:"audio"`
			Content string `json:"content"`
		}
		if err := ws.ReadJSON(&ev); err != nil {
			return
		}
		switch ev.Type {
		case "session.start":
			send(map[string]any{"type": "session.started", "event_id": "srv_started"})
		case "session.input_audio.append":
			data, err := base64.StdEncoding.DecodeString(ev.Audio)
			if err != nil {
				f.t.Errorf("undecodable input audio: %v", err)
				continue
			}
			heard := -1
			f.mu.Lock()
			if closed {
				f.afterClose++
			}
			for i := 0; i+1 < len(data); i += 2 {
				if b := markerOf(int16(binary.LittleEndian.Uint16(data[i:]))); b >= 0 {
					f.blocks[b]++
					heard = max(heard, b)
				}
			}
			f.mu.Unlock()
			if !delegated && heard >= f.delegateAt {
				delegated = true
				send(map[string]any{"type": "session.delegation.created", "event_id": "srv_delegation", "delegation": map[string]any{"id": "del_1", "target": "client"}})
			}
		case "session.instructions.append", "session.thinking.append", "session.commentary.append":
			send(map[string]any{"type": strings.TrimSuffix(ev.Type, "append") + "appended", "event_id": "ack_" + ev.EventID, "client_event_id": ev.EventID})
			if ev.Type == "session.commentary.append" && strings.TrimSpace(ev.Content) != "" {
				text := "Here is the answer: " + ev.Content
				f.mu.Lock()
				f.said = append(f.said, text)
				f.mu.Unlock()
				send(map[string]any{"type": "session.output_transcript.delta", "delta": text})
				speech := make([]byte, 2*2400) // 100 ms at 24 kHz
				for i := 0; i < len(speech); i += 2 {
					binary.LittleEndian.PutUint16(speech[i:], 3000)
				}
				for range 15 {
					send(map[string]any{"type": "session.output_audio.delta", "delta": base64.StdEncoding.EncodeToString(speech)})
				}
			}
		case "session.close":
			f.mu.Lock()
			closed = true
			f.mu.Unlock()
			send(map[string]any{"type": "session.closed", "event_id": "srv_closed"})
		}
	}
}

// heard is the blocks of the recording at least 10 ms of which reached the
// fake, in order.
func (f *liveFake) heard() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var blocks []int
	for b, n := range f.blocks {
		if n >= 240 { // 10 ms at 24 kHz: more than a block's edge
			blocks = append(blocks, b)
		}
	}
	slices.Sort(blocks)
	return blocks
}

// voiceBUnit is a unit's config whose voice is voice B on the fake at
// liveURL, whose Concierge reads the fake Dispatch, and whose recordings are
// in its data directory's audio folder. It returns the config, and the data
// directory and the audio folder.
func voiceBUnit(t *testing.T, liveURL string) (configPath, dir, audioDir string) {
	t.Helper()
	configPath = replayUnit(t, startReplayDispatch(t), "")
	dir = filepath.Dir(configPath)
	audioDir = filepath.Join(dir, "audio")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	provider := fmt.Sprintf("providers:\n  openai: {api: openai, url: %s, auth: {kind: api_key, env: REPLAY_TEST_OPENAI_KEY}}\n", strconv.Quote(liveURL))
	raw = bytes.Replace(raw, []byte("providers:\n"), []byte(provider), 1)
	raw = append(raw, fmt.Sprintf("audio_dir: %s\nvoice:\n  engine: gptlive\n  gptlive: {model: openai/gpt-live-1}\n", strconv.Quote(audioDir))...)
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REPLAY_TEST_OPENAI_KEY", liveFakeKey)
	return configPath, dir, audioDir
}

// audioReport is what the voice B tests read of the report --json prints.
type audioReport struct {
	Unknown string `json:"unknown"`
	Header  struct {
		Voice    string `json:"voice"`
		Sessions []struct {
			ID    string `json:"id"`
			Audio string `json:"audio"`
		} `json:"sessions"`
	} `json:"header"`
	Requests []struct {
		ID     string `json:"id"`
		Spoken []struct {
			Mode  string `json:"mode"`
			Text  string `json:"text"`
			State string `json:"state"`
		} `json:"spoken"`
		CodeCheck verdict `json:"code_check"`
		Result    string  `json:"result"`
	} `json:"requests"`
}

// The voice B session of the replay tests: the recording starts at
// voiceBStart, and the live stream's audio clock 1.5 s later, so a time t
// of a segment is t + 1.5 s into the recording. "We should check the tap."
// is said from 1 s to 2.5 s of the stream, before any call; "Wispr, what is
// new on ABC-12?" from 4 s to 6 s, its wake word from 4 s: 5.5 s into the
// recording, its block 55. The recording lasts 26 s.
var voiceBStart = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

const (
	voiceBSession   = "20261130100000"
	voiceBWakeBlock = 55
	voiceBLength    = 26 * time.Second
	voiceBRate      = 48000
)

func voiceBSegments() []transcribe.Segment {
	stream := voiceBStart.Add(1500 * time.Millisecond)
	return []transcribe.Segment{
		{Speaker: 0, Text: "We should check the tap.", StartTime: 1, EndTime: 2.5, Timestamp: stream.Add(2500 * time.Millisecond)},
		{Speaker: 1, Text: "Wispr, what is new on ABC-12?", StartTime: 4, EndTime: 6, Timestamp: stream.Add(6 * time.Second)},
	}
}

// voiceBCorpus is one request, the call, which accepts an answer.
func voiceBCorpus(t *testing.T) string {
	t.Helper()
	at := voiceBSegments()[1].Timestamp
	return writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
		map[string]any{"id": "1", "session": voiceBSession, "from": at, "to": at, "said": "Wispr, what is new on ABC-12?"},
		map[string]any{"answer": true},
	)}})
}

// TestVoiceBHearsTheRecordingAndItsSpeechIsScored (the audio replay)
// replays a session of the unit's database with voice.engine
// gptlive, against a stand-in for GPT-Live: with its recording in the
// unit's audio folder, and with the recording the unit's GC removed, read
// from the session's Drive folder into the replay's scratch folder. It fails
// if what reaches GPT-Live is not the session's own recording from its wake
// phrase on, as the unit's gating sends it: a block of the recording from
// before the wake word, a first block more than 0.6 s past it (the audio fed
// from the wrong offset), a gap, audio past the exchange's end or after its
// session closed. It fails if the report does not hold what voice B said for
// the request, played, and score it; if a real audio device was opened; if
// anything in the unit's data directory or audio folder changed; or if the
// recording read from Drive outlives the replay.
func TestVoiceBHearsTheRecordingAndItsSpeechIsScored(t *testing.T) {
	for _, fromDrive := range []bool{false, true} {
		t.Run(map[bool]string{false: "its own recording", true: "its recording read from Drive"}[fromDrive], func(t *testing.T) {
			voiceBReplay(t, fromDrive)
		})
	}
}

func voiceBReplay(t *testing.T, fromDrive bool) {
	live, liveURL := startLiveFake(t, 66) // the question's middle: 6.6 s into the recording
	configPath, dir, audioDir := voiceBUnit(t, liveURL)
	unit, err := storage.NewSQLiteStore(filepath.Join(dir, "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := unit.CreateSession(voiceBSession, voiceBStart); err != nil {
		t.Fatal(err)
	}
	for _, seg := range voiceBSegments() {
		if err := unit.AppendSegment(voiceBSession, seg); err != nil {
			t.Fatal(err)
		}
	}
	saved := recordSession(t, audioDir, voiceBSession, markedRecording(voiceBLength, voiceBRate), voiceBRate, false)
	// The unit names a recording as it wrote it, relative to its working
	// directory: the replay finds it in audio_dir.
	if err := unit.EndSession(voiceBSession, voiceBStart.Add(voiceBLength), filepath.Join("data", "audio", filepath.Base(saved)), ""); err != nil {
		t.Fatal(err)
	}
	deps := &replayDeps{}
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
		if _, err := unit.DB().Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = ?, gdrive_folder_id = 'folder-1', sync_state = ?, sync_status = ? WHERE id = ?`,
			voiceBStart.Add(time.Hour).Format(time.RFC3339Nano), storage.SyncStateSynced, storage.SyncSynced, voiceBSession); err != nil {
			t.Fatal(err)
		}
	}
	if err := unit.Close(); err != nil {
		t.Fatal(err)
	}
	corpus := voiceBCorpus(t)
	before := map[string]map[string]string{dir: dirState(t, dir), audioDir: dirState(t, audioDir)}
	devices := len(audio.RealDevicesReached())
	// The replay's scratch folder, which holds the Drive copy, is made here.
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var stdout, stderr cliOutput
	// The Concierge's answer names the question's key, as its check (R8) asks.
	deps.generator, deps.tail = replayGenerator{text: "ABC-12 is in review in PR 80."}, replayTestTail
	code := runVoiceReplay(ctx, []string{"--session", voiceBSession, "--corpus", corpus, "--dry-run-acts", "--json"}, configPath, deps, &stdout, &stderr)
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("the replay left %v in its temporary folder (%v)", left, err)
	}
	var report audioReport
	if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil {
		t.Fatalf("the report is no JSON document (%v); exit %d, stdout %q, stderr %q", err, code, stdout.String(), stderr.String())
	}
	if code != 0 || report.Unknown != "" || len(report.Requests) != 1 {
		t.Fatalf("exit %d, unknown %q, %d requests; stderr %q", code, report.Unknown, len(report.Requests), stderr.String())
	}
	if !strings.Contains(report.Header.Voice, "gptlive") || len(report.Header.Sessions) != 1 || !strings.Contains(report.Header.Sessions[0].Audio, filepath.Base(saved)) {
		t.Fatalf("the header names the voice %q and the sessions' audio %+v; want voice B and the session's own recording", report.Header.Voice, report.Header.Sessions)
	}

	heard := live.heard()
	live.mu.Lock()
	sessions, afterClose, said := live.sessions, live.afterClose, slices.Clone(live.said)
	live.mu.Unlock()
	if sessions != 1 || len(heard) == 0 {
		t.Fatalf("GPT-Live had %d sessions and heard blocks %v; want one session that heard the call\nstderr %s", sessions, heard, stderr.String())
	}
	first, last := heard[0], heard[len(heard)-1]
	t.Logf("GPT-Live heard blocks %d to %d (%.1f s to %.1f s into the recording); the header: %s", first, last, float64(first)/10, float64(last+1)/10, report.Header.Sessions[0].Audio)
	switch {
	case first < voiceBWakeBlock:
		t.Errorf("GPT-Live heard block %d, %.1f s into the recording, before the wake word at block %d: audio from before the wake phrase", first, float64(first)/10, voiceBWakeBlock)
	case first > voiceBWakeBlock+6:
		t.Errorf("GPT-Live first heard block %d, %.1f s into the recording; the wake word starts at block %d: the audio is fed from the wrong offset", first, float64(first)/10, voiceBWakeBlock)
	}
	if len(heard) != last-first+1 {
		t.Errorf("GPT-Live heard blocks %v: a gap", heard)
	}
	// The exchange ends 6 s after voice B's answer, about 16 s into the
	// recording; the replay feeds it on to 22.8 s.
	if last >= 200 || afterClose != 0 {
		t.Errorf("GPT-Live heard up to block %d, and %d appends after its session closed; the exchange had ended long before block 200", last, afterClose)
	}

	req := report.Requests[0]
	spoke := slices.ContainsFunc(req.Spoken, func(s struct {
		Mode  string `json:"mode"`
		Text  string `json:"text"`
		State string `json:"state"`
	}) bool {
		return strings.Contains(s.Text, "Here is the answer: ABC-12 is in review in PR 80.") && s.State == "played"
	})
	if !spoke || !req.CodeCheck.Useful || req.Result != resultUseful {
		t.Errorf("the request's spoken texts are %+v, its code check %+v, its result %s; want voice B's own words, played, and useful (GPT-Live said %q)\nstderr %s", req.Spoken, req.CodeCheck, req.Result, said, stderr.String())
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

// TestVoiceBNeedsTheRoomsAudio fails if a replay with voice.engine gptlive
// and no recording runs, or refuses without saying that voice B decides
// from the room's audio: from a session export with no --audio, or a
// session of the unit's database that names no recording. Its control, the
// export with --audio, is not refused. It also fails if --audio is taken
// with voice A, which hears no room audio.
func TestVoiceBNeedsTheRoomsAudio(t *testing.T) {
	_, liveURL := startLiveFake(t, 0)
	configPath, dir, audioDir := voiceBUnit(t, liveURL)
	export := writeSessionExport(t, voiceBSession, voiceBSegments())
	unit, err := storage.NewSQLiteStore(filepath.Join(dir, "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	const unrecorded = "20261130110000"
	if err := unit.CreateSession(unrecorded, voiceBStart); err != nil {
		t.Fatal(err)
	}
	if err := unit.AppendSegment(unrecorded, voiceBSegments()[1]); err != nil {
		t.Fatal(err)
	}
	if err := unit.EndSession(unrecorded, voiceBStart.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := unit.Close(); err != nil {
		t.Fatal(err)
	}
	wav := recordSession(t, audioDir, voiceBSession, markedRecording(2*time.Second, voiceBRate), voiceBRate, false)
	run := func(t *testing.T, args ...string) cliRun {
		t.Helper()
		var stdout, stderr cliOutput
		code := runVoiceReplay(t.Context(), append(args, "--corpus", voiceBCorpus(t), "--dry-run-acts"), configPath, nil, &stdout, &stderr)
		return cliRun{stdout: stdout.String(), stderr: stderr.String(), code: code}
	}
	for name, args := range map[string][]string{
		"an export":                      {"--session", export},
		"a session that names no record": {"--session", unrecorded},
	} {
		t.Run(name, func(t *testing.T) {
			got := run(t, args...)
			if got.code != 2 || !strings.Contains(got.stderr, "voice B decides from the room's audio") {
				t.Fatalf("exit %d, stderr %q; want exit 2 saying voice B decides from the room's audio", got.code, got.stderr)
			}
		})
	}
	t.Run("the control: an export with its recording", func(t *testing.T) {
		exportStarted := writeJSON(t, "session-started.json", map[string]any{"session": map[string]any{"id": voiceBSession, "status": "ended", "started_at": voiceBStart}, "segments": voiceBSegments()})
		var stdout, stderr cliOutput
		empty := writeJSON(t, "empty.json", map[string]any{"requests": []any{}})
		code := runVoiceReplay(t.Context(), []string{"--session", exportStarted, "--audio", wav, "--corpus", empty, "--dry-run-acts"}, configPath, nil, &stdout, &stderr)
		if code != 1 || !strings.Contains(stdout.String(), "UNKNOWN") {
			t.Fatalf("exit %d, stdout %q, stderr %q; want it past the refusal, to UNKNOWN for an empty corpus", code, stdout.String(), stderr.String())
		}
	})
	t.Run("voice A takes no audio", func(t *testing.T) {
		t.Setenv("GHOST_WISPR_VOICE_ENGINE", "tts")
		got := run(t, "--session", export, "--audio", wav)
		if got.code != 2 || !strings.Contains(got.stderr, "voice A hears no room audio") {
			t.Fatalf("exit %d, stderr %q; want exit 2 saying voice A hears no room audio", got.code, got.stderr)
		}
	})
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
			saved := recordSession(t, t.TempDir(), voiceBSession, pcm, c.rate, c.mp3)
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

// timedWrites keeps each buffer written to the tap: when, on the test's
// clock, the marker block it starts in, and its samples.
type timedWrites struct {
	clock  *testClock
	writes []timedWrite
}

type timedWrite struct {
	at             time.Time
	block, samples int
}

func (w *timedWrites) Write(p []byte) (int, error) {
	w.writes = append(w.writes, timedWrite{at: w.clock.Now(), block: markerOf(int16(binary.LittleEndian.Uint16(p))), samples: len(p) / 2})
	return len(p), nil
}

// TestTheRecordingPlaysInStepWithTheSegments fails if the recording does not
// reach the tap as the microphone writes it, in step with the segments the
// replay plays: in buffers of 250 ms, each once its last sample's time has
// come, a time of the recording's clock being the recording's start plus
// its offset; the 2 s before the first result at once, for the tap's ring,
// and said filled once they are all in it and no later one; nothing that
// ends past the playback's end.
func TestTheRecordingPlaysInStepWithTheSegments(t *testing.T) {
	const rate = 16000
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	clock := &testClock{now: start}
	plan := newReplayPlan(voiceBSegments(), nil, 0, 10*time.Second)
	f, err := readRecordingFile(recordSession(t, t.TempDir(), voiceBSession, markedRecording(voiceBLength, rate), rate, false), 0)
	if err != nil {
		t.Fatal(err)
	}
	f.startedAt = voiceBStart
	room, why := layRoomAudio([]*roomRecording{f})
	if why != "" {
		t.Fatal(why)
	}
	w := &timedWrites{clock: clock}
	first, ok := plan.first()
	if !ok {
		t.Fatal("the plan has no first result")
	}
	filledAt := -1
	from, to, err := room.feed(t.Context(), clock, w, first, start, plan.end(), func() { filledAt = len(w.writes) })
	if err != nil {
		t.Fatal(err)
	}
	// The buffers from 1 s that end by 3.05 s: 1.25 s to 3 s.
	if filledAt != 8 {
		t.Errorf("the ring was said filled after %d buffers, want the 8 that end by the first result", filledAt)
	}
	// The first result, the first interim of "We should check the tap.", comes
	// 1.55 s into the stream: 3.05 s into the recording. The playback ends
	// 10 s after the last final, 6.3 s into the stream: 17.8 s in.
	if from != time.Second || to != 17750*time.Millisecond {
		t.Errorf("played %v to %v of the recording, want 1 s (the buffer of 3.05 s less 2 s) to 17.75 s (the last buffer that ends by 17.8 s)", from, to)
	}
	if len(w.writes) == 0 {
		t.Fatal("nothing was written to the tap")
	}
	for i, wr := range w.writes {
		block := 10 + 25*i/10 // each buffer is 2.5 blocks: from block 10, 1 s in
		want := start
		if end := time.Second + time.Duration(i+1)*250*time.Millisecond; end > 3050*time.Millisecond {
			want = start.Add(end - 3050*time.Millisecond)
		}
		if wr.samples != rate/4 || wr.block != block || !wr.at.Equal(want) {
			t.Fatalf("write %d: %d samples of block %d at %v; want %d samples of block %d at %v", i, wr.samples, wr.block, wr.at.Sub(start), rate/4, block, want.Sub(start))
		}
	}
}

// loudestDevice is a speaker device that keeps the loudest sample it was
// given, and takes each frame in the time it plays.
type loudestDevice struct {
	mu      sync.Mutex
	loudest int
}

func (d *loudestDevice) Write(frame []int16) error {
	d.mu.Lock()
	for _, v := range frame {
		d.loudest = max(d.loudest, int(v), -int(v))
	}
	d.mu.Unlock()
	return pacedSilence{rate: replaySpeakerRate}.Write(frame)
}

func (*loudestDevice) Drop() (int, error) { return 0, nil }
func (*loudestDevice) Close() error       { return nil }

// scriptedDriver is a voice that drives its own turn, as voices B and C do,
// whose session a test makes speak.
type scriptedDriver struct{ opened chan *scriptedSession }

func (scriptedDriver) DrivesTurn() bool { return true }
func (scriptedDriver) Engine() string   { return "scripted" }

func (d scriptedDriver) Open(_ context.Context, x *voice.Exchange) (voice.Session, error) {
	s := &scriptedSession{x: *x, events: make(chan voice.Event, 64)}
	d.opened <- s
	return s, nil
}

// scriptedSession is a driving voice's session: it reports and counts its
// events as GPT-Live's does (voice.EventCounter).
type scriptedSession struct {
	x      voice.Exchange
	events chan voice.Event
	queued atomic.Uint64
}

func (s *scriptedSession) emit(kind voice.EventKind, text string) {
	s.queued.Add(1)
	s.events <- voice.Event{Kind: kind, Text: text}
}

func (s *scriptedSession) EventsQueued() uint64                                   { return s.queued.Load() }
func (s *scriptedSession) Say(context.Context, string, voice.SayMode) error       { return nil }
func (s *scriptedSession) Deliver(context.Context, string, json.RawMessage) error { return nil }
func (s *scriptedSession) Interrupt()                                             {}
func (s *scriptedSession) Events() <-chan voice.Event                             { return s.events }
func (s *scriptedSession) Close() error                                           { close(s.events); return nil }

// speak says words with length of audio, as GPT-Live does: the words just
// before their audio, on one playback of the exchange's output; and waits
// for it to play. It returns the first write's error.
func (s *scriptedSession) speak(ctx context.Context, words string, length time.Duration) error {
	s.emit(voice.EventAgentText, words)
	pb := s.x.Out.Begin()
	s.emit(voice.EventSpeechStarted, "")
	defer s.emit(voice.EventSpeechEnded, "")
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

// TestVoiceBsWordsAreLoggedAsItsSpeechPlays fails if what a driving voice
// (voice B) says is not kept with its own speech, and as the speaker played
// it: its words, sent before their audio, with the speech they lead; a speech
// played to its end as played, one the speaker's cancel cut as cut, and words
// whose audio never came as never played. It also fails if any of the voice's
// audio reaches the device as sound, or if the Supervisor reads fewer events
// than the voice queued.
func TestVoiceBsWordsAreLoggedAsItsSpeechPlays(t *testing.T) {
	log := &replayLog{}
	device := &loudestDevice{}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return device, replaySpeakerRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	speaker := newTaggingSpeaker(out, log)
	watchCtx, stopWatch := context.WithCancel(t.Context())
	watching := make(chan struct{})
	go func() { defer close(watching); speaker.watch(watchCtx) }()
	driver := scriptedDriver{opened: make(chan *scriptedSession, 1)}
	sess, err := drivenVoice{Voice: driver, log: log}.Open(t.Context(), &voice.Exchange{Out: speakerOutput{speaker}})
	if err != nil {
		t.Fatal(err)
	}
	inner := <-driver.opened
	read := make(chan int)
	go func() {
		n := 0
		for range sess.Events() {
			n++
		}
		read <- n
	}()

	if err := inner.speak(t.Context(), "ABC-12 is ready.", 400*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	cutCtx, cut := context.WithCancel(t.Context())
	go func() {
		for cutCtx.Err() == nil {
			if spoken := log.snapshot().spoken; len(spoken) == 2 && !spoken[1].Played.IsZero() {
				out.Cancel(audio.InputVoice)
				cut()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	// The speaker's cancel refuses the speech's next write, as the Supervisor's
	// cancel of the voice input does on a barge-in.
	if err := inner.speak(cutCtx, "The build is green, and the tap is merged.", 3*time.Second); err == nil {
		t.Fatal("the cut speech played to its end")
	}
	inner.emit(voice.EventAgentText, "Anything else?")
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	if n := <-read; uint64(n) != inner.EventsQueued() {
		t.Errorf("the Supervisor read %d events, and the voice queued %d", n, inner.EventsQueued())
	}
	stopWatch()
	<-watching

	type kept struct{ text, state string }
	var got []kept
	for _, s := range log.snapshot().spoken {
		got = append(got, kept{s.Text, s.state()})
	}
	want := []kept{{"ABC-12 is ready.", "played"}, {"The build is green, and the tap is merged.", "cut"}, {"Anything else?", "never played"}}
	if !slices.Equal(got, want) {
		t.Errorf("kept %+v, want %+v", got, want)
	}
	device.mu.Lock()
	loudest := device.loudest
	device.mu.Unlock()
	if loudest != 0 {
		t.Errorf("the device was given a sample of %d: the voice's audio reached it", loudest)
	}
}
