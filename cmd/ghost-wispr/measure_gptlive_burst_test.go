package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// burstAppend is an input audio append GPT-Live's test server took: when, how many 24 kHz samples
// it holds, and whether any of them is not zero.
type burstAppend struct {
	at      time.Time
	samples int
	sound   bool
}

// burstRun runs the instrument with -product, and -burst as burst says, over GPT-Live's test
// server in real time, on 1-list.wav, 2-back.wav and 3-list.wav, 1,800 ms tones each answered with
// plainAnswer(4), kept in out; it returns the room audio each session was given, by instant of the
// clock from the run's start (roomTaken), and the report. Call it in a testing/synctest bubble
// (liveRun): what the machine's load does to the wall clock cannot change an instant.
func burstRun(t *testing.T, burst bool, out string) (sessions [][]roomFrame, report string) {
	t.Helper()
	room := &roomTaken{began: time.Now()}
	_, report = appendsRun(t, []string{"1-list.wav", "2-back.wav", "3-list.wav"}, 1800, 1, out, func(o *timelineOptions) { o.burst = burst }, nil, room)
	sessions, drops := room.taken()
	if drops > 0 {
		t.Errorf("%d frames found a session's room audio full", drops)
	}
	return sessions, report
}

// appendsRun runs the instrument with -product, as set changes its options, over GPT-Live's test
// server at speed times real time, on questions under names, ms-long tones each answered as
// answerFor says, numbered across sessions from 1 (plainAnswer(4) each when nil), kept in out; it
// serves each session the run opens, and returns each one's input audio appends as the server
// took them, and the report. With room, each session's room audio goes through it (roomTaken).
// Call it in a testing/synctest bubble (liveRun).
func appendsRun(t *testing.T, names []string, ms, speed int, out string, set func(o *timelineOptions), answerFor func(q int) *liveAnswer, room *roomTaken) (sessions [][]burstAppend, report string) {
	t.Helper()
	if answerFor == nil {
		answerFor = func(int) *liveAnswer { return plainAnswer(4) }
	}
	cfg := productConfig()
	o := liveOptions(t, writeQuestions(t, names, ms))
	o.product = timelineProductFor(t.Context(), &cfg, slog.New(slog.DiscardHandler))
	o.playRate, o.out, o.keep = timelineQuestionRate*speed, out, true
	server := gptlivetest.NewMemServer(t)
	backends := fakeLiveBackends(server, newFakeListen(t), speed)
	if room != nil {
		inner := backends.voice
		backends.voice = func(trace func(gptlive.TraceEvent)) (voice.Voice, error) {
			v, err := inner(trace)
			if err != nil {
				return nil, err
			}
			return &roomVoice{Voice: v, room: room}, nil
		}
	}
	set(o)
	var stdout, stderr strings.Builder
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runTimeline(t.Context(), o, backends, &stdout, &stderr)
	}()
	var mu sync.Mutex
	heard := make(chan int, 256)
	deadlineAt := time.Now().Add(90 * time.Second)
	for first := true; ; first = false {
		var conn *gptlivetest.Conn
		if first {
			conn = server.Connection(t)
		} else if conn = server.ConnectionBefore(t, finished, time.Until(deadlineAt)); conn == nil {
			break
		}
		conn.Start(t)
		streamLive(t, conn, speed)
		mu.Lock()
		k := len(sessions)
		sessions = append(sessions, nil)
		mu.Unlock()
		closed, before := make(chan struct{}), len(heard)
		go speakAnswersSeeing(t, conn, func(q int) *liveAnswer { return answerFor(before + q) }, heard, closed, func(e gptlivetest.ClientEvent) {
			if e.Type != gptlivetest.SessionAudioAppend {
				return
			}
			raw, _ := base64.StdEncoding.DecodeString(e.Audio)
			mu.Lock()
			sessions[k] = append(sessions[k], burstAppend{at: time.Now(), samples: len(raw) / 2, sound: strings.Trim(string(raw), "\x00") != ""})
			mu.Unlock()
		})
		select {
		case <-closed:
			continue
		case <-finished:
		case <-time.After(time.Until(deadlineAt)):
			t.Fatal("the run did not end")
		}
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("the run ended without closing its session")
		}
		break
	}
	<-finished
	mu.Lock()
	defer mu.Unlock()
	return sessions, stdout.String() + stderr.String()
}

// roomTaken keeps each session's room audio as the session takes it from the instrument, frame
// by frame, by instant of the clock since began, in the order the sessions opened (roomVoice).
type roomTaken struct {
	began    time.Time
	mu       sync.Mutex
	sessions [][]roomFrame
	drops    int // frames a session's room audio had no room for
}

// roomFrame is one frame a session was given: when, from the run's start, how many samples it
// holds, and whether one of them is not zero.
type roomFrame struct {
	at      time.Duration
	samples int
	sound   bool
}

// taken is each session's frames, in the order the sessions opened, and how many frames no
// session had room for.
func (r *roomTaken) taken() (sessions [][]roomFrame, drops int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, frames := range r.sessions {
		sessions = append(sessions, slices.Clone(frames))
	}
	return sessions, r.drops
}

// roomVoice is a voice whose sessions take their room audio through room: each frame the
// instrument gives a session is kept, at the instant it is given, and passed on, until the
// instrument's channel closes or the session is closed.
type roomVoice struct {
	voice.Voice
	room *roomTaken
}

func (v *roomVoice) Open(ctx context.Context, start *voice.Start) (voice.Conversation, error) {
	r := v.room
	r.mu.Lock()
	k := len(r.sessions)
	r.sessions = append(r.sessions, nil)
	r.mu.Unlock()
	in, done := make(chan audio.Frame, 1<<12), make(chan struct{})
	go func() {
		for {
			select {
			case f, ok := <-start.Audio:
				if !ok {
					close(in)
					return
				}
				r.mu.Lock()
				r.sessions[k] = append(r.sessions[k], roomFrame{at: time.Since(r.began), samples: len(f.PCM), sound: slices.ContainsFunc(f.PCM, func(s int16) bool { return s != 0 })})
				select {
				case in <- f:
				default:
					r.drops++
				}
				r.mu.Unlock()
			case <-done:
				return
			}
		}
	}()
	s := *start
	s.Audio = in
	c, err := v.Voice.Open(ctx, &s)
	if err != nil {
		close(done)
		return nil, err
	}
	return &roomConversation{Conversation: c, done: done}, nil
}

// roomConversation is a roomVoice's session: its Close ends the keeping of its room audio.
type roomConversation struct {
	voice.Conversation
	done chan struct{}
	once sync.Once
}

func (c *roomConversation) Close() error {
	err := c.Conversation.Close()
	c.once.Do(func() { close(c.done) })
	return err
}

// roomInstant is the sound a session was given at one instant: how many samples of frames with
// sound.
type roomInstant struct {
	at    time.Duration
	sound int
}

func (in roomInstant) String() string { return fmt.Sprintf("%v: %d", in.at, in.sound) }

// soundInstants is frames' instants with sound, in order, each with the samples of its frames
// with sound.
func soundInstants(frames []roomFrame) []roomInstant {
	var out []roomInstant
	for _, f := range frames {
		if !f.sound {
			continue
		}
		if len(out) > 0 && out[len(out)-1].at == f.at {
			out[len(out)-1].sound += f.samples
			continue
		}
		out = append(out, roomInstant{at: f.at, sound: f.samples})
	}
	return out
}

// burstWake is the burst way's wake: the first exchange begins at the run's start, its question,
// a tone loud from its first sample, is where the fake Deepgram hears the wake word (loudBursts),
// and the wake comes timelineWakeHeard on.
const burstWake = timelineWakeHeard

// burstReplay is the replay the burst way's session is given at the wake: the feeder plays the
// question from its first step and writes one 250 ms buffer as each has played, so by the wake
// the tap's ring holds ⌊1,290/250⌋ = 5 of the question's buffers and nothing before them, 20,000
// samples at 16 kHz; Tap.Open replays the newest 1,290 ms of the ring, at most 20,640 samples, so
// all 20,000, in its 250 ms frames (tap.go, Open's want and chunk).
const burstReplay = int(timelineWakeHeard*timelineQuestionRate/time.Second) / timelineTapBuffer * timelineTapBuffer

// burstQuestion is a question's 1,800 ms of sound, as the tap gives it in 20 ms frames: 28,800
// samples at 16 kHz, or one frame more when the frames begin halfway into a 250 ms write (each
// write of 4,000 samples leaves 160 for the next frame).
const (
	burstQuestion      = 1800 * timelineQuestionRate / 1000
	burstQuestionSplit = burstQuestion + voice.TapFrame
)

// checkRealTime fails t if instants, what's sound by instant, give more than one buffer of size
// samples at an instant, or two less than every apart.
func checkRealTime(t *testing.T, what string, instants []roomInstant, size int, every time.Duration) {
	t.Helper()
	for k, in := range instants {
		if in.sound > size || k > 0 && in.at-instants[k-1].at < every {
			t.Errorf("%s: %d samples of sound at %v, %v after the instant before; want at most one buffer of %d, %v apart: %v", what, in.sound, in.at, in.at-instants[max(k-1, 0)].at, size, every, instants)
			return
		}
	}
}

// soundOf is how many samples of sound instants hold in all.
func soundOf(instants []roomInstant) int {
	n := 0
	for _, in := range instants {
		n += in.sound
	}
	return n
}

// TestTheBurstWaySendsTheQuestionAsTheTapDoes fails if -burst does not send each exchange's
// question to GPT-Live, in turn, as the unit's tap sends it and in real time, each exchange in a
// session of its own. The run is in a testing/synctest bubble (burstRun), and each session's room
// audio is counted by instant of its clock, so what the machine's load does to the wall clock
// cannot change a count. The first exchange's session must be given its question first at one
// instant, the wake (burstWake, 1.29 s), as the tap's replay of the question's first 5 buffers
// (burstReplay, 20,000 samples). After it, the rest of that question and the back question, in
// the same session, and the second exchange's question, in its own, must come as the tap paces
// the room on the same clock: at most one 20 ms frame (320 samples) at an instant, each 20 ms
// after the one before; the second session must be given all of its question (burstQuestion, or
// a frame more). The report must give each answer's way, the back question's its exchange's, and
// each way's pacing, live and under -score, with each session ended by its exchange's end and
// none short; the kept run with the back question's way removed, or the second session's
// question given the burst way, must read UNKNOWN. The control, -product without -burst, sends
// every question in real time in one session, a 20 ms frame (320 samples) at an instant, 20 ms
// apart, and its report gives no way.
func TestTheBurstWaySendsTheQuestionAsTheTapDoes(t *testing.T) {
	runParallel(t)
	t.Run("-burst", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "run")
			sessions, report := burstRun(t, true, out)
			if len(sessions) != 2 {
				t.Fatalf("%d sessions, want one for each of the 2 exchanges:\n%s", len(sessions), report)
			}
			burst, real := soundInstants(sessions[0]), soundInstants(sessions[1])
			t.Logf("session 1 (1-list.wav and 2-back.wav, the burst way), sound by instant: %v", burst)
			t.Logf("session 2 (3-list.wav, the real-time way), sound by instant: %v", real)
			if len(burst) == 0 || burst[0].at != burstWake || burst[0].sound != burstReplay {
				t.Errorf("session 1 (the burst way) was first given %v of sound by instant; want its first instant the wake, %v, and the tap's replay at it, %d samples", burst[:min(len(burst), 1)], burstWake, burstReplay)
			} else {
				checkRealTime(t, "session 1 after its burst (the rest of 1-list.wav, and 2-back.wav)", burst[1:], voice.TapFrame, voice.TapFrameEvery)
			}
			checkRealTime(t, "session 2 (3-list.wav, the real-time way)", real, voice.TapFrame, voice.TapFrameEvery)
			if n := soundOf(real); n != burstQuestion && n != burstQuestionSplit {
				t.Errorf("session 2 was given %d samples of 3-list.wav's sound, want its %d, or %d with the frames split across a write", n, burstQuestion, burstQuestionSplit)
			}
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: out}, newFakeListen(t).client(), &stdout, &stderr)
			for _, run := range []struct{ name, report string }{{"live", report}, {"-score", stdout.String()}} {
				for _, want := range []string{
					"\nsessions: -burst: a session for each exchange, its question sent in turn as the unit's tap sends it (burst: the session opens 1.29 s after the question's first word starts",
					"its exchange done (" + timelineBurstEnd + "); the run went on in session 2 (session-2)",
					"\nsession 1: pacing 1-list.wav (list, burst): text ",
					"\nsession 1: pacing 2-back.wav (back, burst): text ",
					"\nsession 2: pacing 3-list.wav (list, real time): text ",
					"\nall sessions: pacing burst: 2 answers; ",
					"\nall sessions: pacing burst list: 1 answers; ",
					"\nall sessions: pacing burst back: 1 answers; ",
					"\nall sessions: pacing real time: 1 answers; ",
					"\nall sessions: pacing real time list: 1 answers; ",
				} {
					if !strings.Contains(run.report, want) {
						t.Errorf("%s: the report lacks %q:\n%s", run.name, want, run.report)
					}
				}
				if strings.Contains(run.report, "ended short") {
					t.Errorf("%s: a session of -burst ended short:\n%s", run.name, run.report)
				}
			}
			// Sol's review of PR #299, round 1: with the back question's way removed, the kept run read
			// as before, its burst pacing one answer short; so would session 2's question with the
			// other way's. Each must read UNKNOWN, naming the line.
			for _, tc := range []struct {
				file, from, to string
				line           int
				want           string
			}{
				{timelineQuestionsFile, `,"way":"burst"`, "", 1, `UNKNOWN: questions.jsonl line 2 of session 1: way ""; a -burst run sends session 1's questions the burst way`},
				{filepath.Join("session-2", timelineQuestionsFile), `"way":"real time"`, `"way":"burst"`, 0, `UNKNOWN: questions.jsonl line 1 of session 2: way "burst"; a -burst run sends session 2's questions the real time way`},
			} {
				path := filepath.Join(out, tc.file)
				kept, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.Split(string(kept), "\n")
				if edited := strings.Replace(lines[tc.line], tc.from, tc.to, 1); edited != lines[tc.line] {
					lines[tc.line] = edited
				} else {
					t.Fatalf("%s line %d holds no %s: %s", tc.file, tc.line+1, tc.from, lines[tc.line])
				}
				if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
					t.Fatal(err)
				}
				stdout.Reset()
				scoreTimeline(t.Context(), &timelineOptions{score: out}, newFakeListen(t).client(), &stdout, &stderr)
				if last := lastLine(stdout.String()); last != tc.want {
					t.Errorf("%s with line %d's %s made %s: %q, want %q", tc.file, tc.line+1, tc.from, tc.to, last, tc.want)
				}
				if err := os.WriteFile(path, kept, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		})
	})

	t.Run("control: -product without -burst", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessions, report := burstRun(t, false, filepath.Join(t.TempDir(), "run"))
			if len(sessions) != 1 {
				t.Fatalf("%d sessions, want 1:\n%s", len(sessions), report)
			}
			sound := soundInstants(sessions[0])
			checkRealTime(t, "the session", sound, timelineFeedFrame, time.Second*timelineFeedFrame/timelineQuestionRate)
			if n := soundOf(sound); n != 3*1800*timelineQuestionRate/1000 {
				t.Errorf("the session was given %d samples of its questions' sound, want their 3 × 1,800 ms, %d", n, 3*1800*timelineQuestionRate/1000)
			}
			for _, line := range []string{"-burst", "pacing burst", "pacing real time", ", burst)", ", real time)"} {
				if strings.Contains(report, line) {
					t.Errorf("the report holds %q without -burst:\n%s", line, report)
				}
			}
		})
	})
}

// ownGuardLine is 1-list.wav's pacing: the loud frames G-b fired on and the measured words it made
// unknown, as the analysis reads them, and the session's own G-b's frames and words.
var ownGuardLine = regexp.MustCompile(`\npacing 1-list\.wav \(list\): [^\n]*; G-b fired on (\d+) loud frames, (\d+) of (\d+) measured words unknown; the session's own G-b fired on (\d+) loud frames and made (\d+) words unknown\n`)

// TestTheReportGivesTheSessionsOwnGuard fails if an answer's pacing does not give, beside the
// measured words G-b made unknown, the session's own G-b as its trace gave it (guard.jsonl): the
// loud frames it fired on and the words it made unknown, which the "voice delivery guard" log
// counts, live and under -score. An answer with a late word, 2,400 ms after its fragment, must show
// the session firing on the frames the analysis fires on, and making unknown one word or more, no
// fewer than the measured words the analysis counts: the analysis's count is a lower bound (on the
// D23p run of 2026-12-17 the session logged words=6 where the analysis said 0 of 4). The control,
// an answer with no late word, shows no firing and no word. A kept run with no guard.jsonl, kept
// before it, says the session's own G-b was not recorded, not 0.
func TestTheReportGivesTheSessionsOwnGuard(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		answer *liveAnswer
		late   bool
	}{
		{"a late word", &liveAnswer{words: 10, late: 5, reset: -1}, true},
		{"control: no late word", plainAnswer(10), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := writeQuestions(t, []string{"1-list.wav"}, 400)
				out := filepath.Join(t.TempDir(), "run")
				o := liveOptions(t, dir)
				o.out, o.keep = out, true
				deepgram := newFakeListen(t)
				_, report, _ := liveRun(t, o, deepgram, func(q int) *liveAnswer {
					if q == 1 {
						return tc.answer
					}
					return nil
				})
				var stdout, stderr strings.Builder
				scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &stdout, &stderr)
				for _, run := range []struct{ name, report string }{{"live", report}, {"-score", stdout.String()}} {
					m := ownGuardLine.FindStringSubmatch(run.report)
					if m == nil {
						t.Fatalf("%s: no pacing of 1-list.wav with the session's own G-b:\n%s", run.name, run.report)
					}
					t.Logf("%s:%s", run.name, strings.TrimSuffix(m[0], "\n"))
					n := make([]int, 5)
					for k := range n {
						n[k], _ = strconv.Atoi(m[k+1])
					}
					fired, guarded, ownFired, ownWords := n[0], n[1], n[3], n[4]
					switch {
					case tc.late && (fired == 0 || ownFired != fired || ownWords == 0 || ownWords < guarded):
						t.Errorf("%s: the analysis's G-b fired on %d frames with %d measured words unknown, the session's on %d with %d words; want the same frames, one or more, and no fewer words:\n%s",
							run.name, fired, guarded, ownFired, ownWords, m[0])
					case !tc.late && (fired != 0 || ownFired != 0 || ownWords != 0):
						t.Errorf("control: %s: the analysis's G-b fired on %d frames, the session's on %d with %d words; want none:\n%s", run.name, fired, ownFired, ownWords, m[0])
					}
				}
				if err := os.Remove(filepath.Join(out, timelineGuardFile)); err != nil {
					t.Fatal(err)
				}
				stdout.Reset()
				scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &stdout, &stderr)
				if want := "; the session's own G-b not recorded (a run kept before guard.jsonl)\n"; !strings.Contains(stdout.String(), want) {
					t.Errorf("a kept run with no %s: the report lacks %q:\n%s", timelineGuardFile, want, stdout.String())
				}
			})
		})
	}
}

// withWays is questions.jsonl's data with each line k's way set to way(k), none for "".
func withWays(data []byte, way func(k int) string) []byte {
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for k, line := range lines {
		if w := way(k); w != "" {
			lines[k] = strings.TrimSuffix(line, "}") + `,"way":"` + w + `"}`
		}
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// TestKeptWaysAndGuardsAreChecked fails if -score takes, without reading UNKNOWN and naming the
// file, a questions.jsonl way that is not its session's: any way in a run kept without -burst, and
// in a -burst run a missing way or the other way's; or a guard.jsonl firing that is not on the
// stream, or not after the line above it, the same firing twice included, or has words below 0.
// Sol's review of PR #299, round 1: a question whose way was removed left the per-way pacing, and
// a repeated firing added its words, with the run read as before. The controls score: the run as
// kept, the same run kept as -burst with every question's way burst, and one firing alone.
func TestKeptWaysAndGuardsAreChecked(t *testing.T) {
	runParallel(t)
	keptBurst := func([]byte) []byte { return []byte(`{"functions":[],"burst":true}` + "\n") }
	ways := func(way func(k int) string) func([]byte) []byte {
		return func(data []byte) []byte { return withWays(data, way) }
	}
	firings := func(lines ...string) func([]byte) []byte {
		return func([]byte) []byte { return []byte(strings.Join(lines, "\n") + "\n") }
	}
	for _, tc := range []struct {
		name string
		edit map[string]func(data []byte) []byte
		want string // the file the verdict must name; "" for a control
	}{
		{"control: the run as kept", nil, ""},
		{"control: kept as -burst, every way burst", map[string]func([]byte) []byte{
			timelineProductFile:   keptBurst,
			timelineQuestionsFile: ways(func(int) string { return wayBurst }),
		}, ""},
		{"control: one firing", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":48000,"gap_ms":1880,"words":6}`),
		}, ""},
		{"a way of neither", map[string]func([]byte) []byte{
			timelineQuestionsFile: ways(func(k int) string { return map[bool]string{true: "sideways"}[k == 0] }),
		}, timelineQuestionsFile},
		{"a way in a run kept without -burst", map[string]func([]byte) []byte{
			timelineQuestionsFile: ways(func(int) string { return wayBurst }),
		}, timelineQuestionsFile},
		{"-burst, one question's way missing", map[string]func([]byte) []byte{
			timelineProductFile:   keptBurst,
			timelineQuestionsFile: ways(func(k int) string { return map[bool]string{true: wayBurst}[k != 1] }),
		}, timelineQuestionsFile},
		{"-burst, the first session's questions the real-time way", map[string]func([]byte) []byte{
			timelineProductFile:   keptBurst,
			timelineQuestionsFile: ways(func(int) string { return wayRealTime }),
		}, timelineQuestionsFile},
		{"a firing past the stream", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":999999999,"gap_ms":1880,"words":1}`),
		}, timelineGuardFile},
		{"a firing before the one above it", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":48000,"gap_ms":1880,"words":1}`, `{"frame_end":24000,"gap_ms":1880,"words":0}`),
		}, timelineGuardFile},
		{"the same firing twice", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":48000,"gap_ms":1880,"words":6}`, `{"frame_end":48000,"gap_ms":1880,"words":6}`),
		}, timelineGuardFile},
		{"a firing with words below 0", map[string]func([]byte) []byte{
			timelineGuardFile: firings(`{"frame_end":48000,"gap_ms":1880,"words":-1}`),
		}, timelineGuardFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recordSynth(t, synthAnswers()).dir
			for file, edit := range tc.edit {
				path := filepath.Join(dir, file)
				data, err := os.ReadFile(path)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, edit(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr strings.Builder
			scoreTimeline(t.Context(), &timelineOptions{score: dir}, newFakeListen(t).client(), &stdout, &stderr)
			last := lastLine(stdout.String())
			if tc.want == "" {
				for _, file := range []string{timelineQuestionsFile, timelineGuardFile, timelineProductFile} {
					if strings.HasPrefix(last, "UNKNOWN: "+file) {
						t.Errorf("control: %q", last)
					}
				}
				return
			}
			if !strings.HasPrefix(last, "UNKNOWN: "+tc.want+" line ") {
				t.Errorf("%q, want UNKNOWN naming %s", last, tc.want)
			}
		})
	}
}
