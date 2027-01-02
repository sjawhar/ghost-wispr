package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// savingRecorder is the session manager's recorder in a test. It keeps no audio, and
// knows which recording is open. An end closes the recording at once. With a save
// set (saveAfter), the end then says so on closed and saves the recording only once
// that save is closed, as the real recorder's MP3 encode can take up to encodeTimeout
// (internal/audio): the session is still closing meanwhile.
type savingRecorder struct {
	mu     sync.Mutex
	open   string
	save   chan struct{}
	closed chan string
}

func (r *savingRecorder) StartSession(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.open = id
	return nil
}

func (r *savingRecorder) StartTestSession(id string) error { return r.StartSession(id) }

func (r *savingRecorder) EndSession(id string) (string, error) {
	r.mu.Lock()
	if id == "" || id != r.open {
		r.mu.Unlock()
		return "", nil
	}
	r.open = ""
	save := r.save
	r.mu.Unlock()
	if save != nil {
		r.closed <- id
		<-save
	}
	return "", nil
}

func (*savingRecorder) DiscardUnsaved() string    { return "" }
func (*savingRecorder) HoldPreroll(time.Duration) {}
func (*savingRecorder) ReleasePreroll()           {}
func (*savingRecorder) SetLookback(time.Duration) {}
func (*savingRecorder) Pending() time.Duration    { return 0 }
func (r *savingRecorder) SinceClose() (time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return 0, r.open == ""
}

// saveAfter makes the next end save its recording only once save is closed.
func (r *savingRecorder) saveAfter(save chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.save = save
}

// waitClosed waits until an end closed recording id and saves it.
func (r *savingRecorder) waitClosed(t *testing.T, id string) {
	t.Helper()
	select {
	case got := <-r.closed:
		if got != id {
			t.Fatalf("control: the end closed the recording %q, want %q", got, id)
		}
	case <-time.After(testWait):
		t.Fatal("control: the end did not close the recording")
	}
}

// voiceLines keeps the voice's log lines and its timing lines of wakes, calls and
// exchange ends: a failure prints them, the order of events as the loop saw them.
type voiceLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *voiceLines) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
}

func (l *voiceLines) logf(format string, args ...any) { l.add(fmt.Sprintf(format, args...)) }

func (l *voiceLines) timing(event, sessionID string, _ monoclock.Stamp, kv ...any) {
	switch event {
	case "wake_heard", "function_call", "exchange_end":
		l.add(fmt.Sprintf("%s, recording %q %v", event, sessionID, kv))
	}
}

func (l *voiceLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// startRig is a unit as main wires it: the real store, session manager, voice loop
// (voiceLoopConfig), session hooks (wireVoiceSessionHooks), transcript callback and
// DELETE route. Only the voice, the recorder and the transcript are scripted, and the
// loop's clock moves only when the test moves it.
type startRig struct {
	store     *storage.SQLiteStore
	recorder  *savingRecorder
	manager   *session.Manager
	voice     *lateCallVoice
	functions ranTools
	clock     *fakeclock.Clock
	heard     transcriptCallback
	handler   http.Handler
	lines     *voiceLines
	// byUtteranceEnd says that Deepgram ends each question's speech by an utterance
	// end, not by speech_final.
	byUtteranceEnd bool
	// during runs while a delete holds the voice's calls; held says that one did.
	during func()
	held   bool
	// keeps says that the voice keeps one session for the meeting, as GPT-Live does.
	keeps bool
}

func newStartRig(t *testing.T, deleteFails, byUtteranceEnd bool) *startRig {
	t.Helper()
	r := &startRig{
		store:          voiceStore(t),
		recorder:       &savingRecorder{closed: make(chan string, 1)},
		voice:          &lateCallVoice{opened: make(chan *lateCallConversation, 4)},
		functions:      ranTools{ran: make(chan string, 4)},
		clock:          fakeclock.New(t, time.Now()),
		lines:          &voiceLines{},
		byUtteranceEnd: byUtteranceEnd,
	}
	if deleteFails {
		if _, err := r.store.DB().Exec(`CREATE TRIGGER no_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'no delete'); END`); err != nil {
			t.Fatal(err)
		}
	}
	r.manager = session.NewManager(r.store, r.recorder, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := r.manager.StopBackground(ctx); err != nil {
			t.Errorf("the session manager's background work did not stop: %v", err)
		}
	})
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = out.Close() })
	var link voiceLink
	wireVoiceSessionHooks(r.manager, callingStore{SQLiteStore: r.store, in: func() {
		r.held = true
		if r.during != nil {
			r.during()
		}
	}}, &link)
	cfg := voiceLoopConfig(&voiceDeps{
		output: out, tap: voice.NewTap(), link: &link,
		live: func() (voice.Voice, error) {
			if r.keeps {
				return keptCallVoice{r.voice}, nil
			}
			return r.voice, nil
		},
		functions: r.functions, recorder: r.store,
		enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
		red: func() bool { return true }, notify: func(string, string) {}, timing: r.lines.timing,
	}, r.manager)
	cfg.Clock, cfg.Logf = r.clock, r.lines.logf
	link.set(voice.NewLoop(cfg)) // as startVoice does
	t.Cleanup(link.Close)
	r.heard = transcriptCallback{manager: r.manager, voice: &link, stamp: func() (int, bool) { return 0, true }}
	cfgStore, _, err := config.NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgStore.Update(func(cfg *config.Config) { cfg.AudioDir = t.TempDir() }); err != nil {
		t.Fatal(err)
	}
	r.handler, err = piHandler(fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok")}}, server.NewHub(), r.store, &server.ControlHooks{}, "", nil, cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the voice's lines:\n%s", r.lines)
		}
	})
	return r
}

// spokenResult is a Deepgram result of words from at seconds into the live stream,
// each 0.3 s long.
func spokenResult(words []string, at float64, final, speechFinal bool) *api.MessageResponse {
	alternative := api.Alternative{Transcript: strings.Join(words, " ")}
	for i, w := range words {
		start := at + 0.3*float64(i)
		alternative.Words = append(alternative.Words, api.Word{Word: strings.ToLower(strings.Trim(w, ",.?")), PunctuatedWord: w, Start: start, End: start + 0.25})
	}
	return &api.MessageResponse{
		Type: "Results", Start: at, Duration: 0.3 * float64(len(words)), IsFinal: final, SpeechFinal: speechFinal,
		Channel: api.Channel{Alternatives: []api.Alternative{alternative}},
	}
}

// ask says question from at seconds into the live stream, as Deepgram hands it to
// main's transcript callback, which gives each result to the session manager and
// then to the voice: an interim result, then the final one, which ends the speech
// when speech_final ends it (byUtteranceEnd false; else endSpeech ends it). It
// returns the voice's session that the wake opened.
func (r *startRig) ask(t *testing.T, question string, at float64) *lateCallConversation {
	t.Helper()
	words := strings.Fields(question)
	for _, result := range []*api.MessageResponse{
		spokenResult(words[:2], at, false, false),
		spokenResult(words, at, true, !r.byUtteranceEnd),
	} {
		if err := r.heard.Message(result); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case c := <-r.voice.opened:
		c.taken(t)
		return c
	case <-time.After(testWait):
		t.Fatalf("the wake %q opened no session of the voice", question)
		return nil
	}
}

// endSpeech ends the speech of the question ask said from at by Deepgram's utterance
// end, if byUtteranceEnd; else speech_final ended it already.
func (r *startRig) endSpeech(t *testing.T, question string, at float64) {
	t.Helper()
	if !r.byUtteranceEnd {
		return
	}
	end := at + 0.3*float64(len(strings.Fields(question)))
	if err := r.heard.UtteranceEnd(&api.UtteranceEndResponse{Type: "UtteranceEnd", LastWordEnd: end}); err != nil {
		t.Fatal(err)
	}
}

// deleteRecording deletes recording id through DELETE /api/sessions/{id}, as the web
// page does, which succeeds, or fails if fails.
func (r *startRig) deleteRecording(t *testing.T, id string, fails bool) {
	t.Helper()
	recorder, want := httptest.NewRecorder(), http.StatusNoContent
	if fails {
		want = http.StatusInternalServerError
	}
	r.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/api/sessions/"+id, nil))
	if recorder.Code != want {
		t.Fatalf("control: DELETE /api/sessions/%s = %d %s, want %d", id, recorder.Code, recorder.Body.String(), want)
	}
	if !r.held {
		t.Fatal("control: the delete did not hold the voice's calls")
	}
}

// wantWords fails unless the stored transcript of recording id holds word, or, if not
// in, does not.
func (r *startRig) wantWords(t *testing.T, id, word string, in bool) {
	t.Helper()
	segments, err := r.store.GetSegments(id)
	if err != nil {
		t.Fatal(err)
	}
	var text []string
	for _, s := range segments {
		text = append(text, s.Text)
	}
	if got := strings.Contains(strings.Join(text, " "), word); got != in {
		t.Errorf("the transcript of recording %s is %q: holds %q = %v, want %v", id, text, word, got, in)
	}
}

// waitMuted waits until the loop mutes c's input, as its exchange ends.
func waitMuted(t *testing.T, c *lateCallConversation) {
	t.Helper()
	select {
	case <-c.muted:
	case <-time.After(testWait):
		t.Fatal("control: the first exchange did not end")
	}
}

// TestAQuestionAfterTheRecordingEndedRunsInTheRecordingItsWordsStart fails if a wake
// question said after the last recording ended, while a delete of that recording holds
// a call of it, does not start a recording of its own by its words, or if the
// question's function does not then run for that new recording, at once, with its
// result as the voice's answer. It fails too if the held call is not refused once the
// delete succeeds, or does not run for the old recording once it fails. The old session
// has either ended fully, or is still closing at the wake: its recording closed, and
// its save runs on (the real recorder's MP3 encode, up to encodeTimeout). The question
// reaches the session manager and the voice as main hands them Deepgram's results
// (transcriptCallback): an interim result, the final one, then speech_final or an
// utterance end. Where an utterance end ends it, the voice calls before that end, and
// the call must wait for the recording that the words start, as the session manager
// tells the voice of the start (SetSessionStartedHook). The store, the session
// manager, the voice loop, its session hooks and the DELETE route are the real ones,
// wired as main wires them.
func TestAQuestionAfterTheRecordingEndedRunsInTheRecordingItsWordsStart(t *testing.T) {
	runParallel(t)
	const board, question = "Wispr, what is on the board?", "Wispr, what is the date?"
	refused := voice.Refusal("its meeting was deleted")
	for _, tc := range []struct {
		name           string
		closing, fails bool
	}{
		{"the last session ended, the delete succeeds", false, false},
		{"the last session ended, the delete fails", false, true},
		{"the last session is closing, the delete succeeds", true, false},
		{"the last session is closing, the delete fails", true, true},
	} {
		for _, byUtteranceEnd := range []bool{false, true} {
			name := tc.name + ", speech final"
			if byUtteranceEnd {
				name = tc.name + ", utterance end"
			}
			t.Run(name, func(t *testing.T) {
				r := newStartRig(t, tc.fails, byUtteranceEnd)
				earlier := r.ask(t, board, 1)
				r.endSpeech(t, board, 1)
				old, _ := r.manager.ActiveSession()
				if old == "" {
					t.Fatal("control: the first question started no recording")
				}
				// Its exchange ends, as a minute goes by with no word: by its quiet, or
				// at loopWorkWait once its voice has pending work. Its voice's session
				// stays open while that work is pending, and can still make a call.
				r.clock.Advance(time.Minute + time.Second)
				waitMuted(t, earlier)

				var asked *lateCallConversation
				if tc.closing {
					save, ended := make(chan struct{}), make(chan error, 1)
					r.recorder.saveAfter(save)
					go func() { ended <- r.manager.StopSession(context.Background(), old) }()
					r.recorder.waitClosed(t, old)
					asked = r.ask(t, question, 20)
					r.endSpeech(t, question, 20)
					if id, _ := r.manager.ActiveSession(); id != old {
						t.Fatalf("control: the current recording is %q as the old one saves, want the old one %q", id, old)
					}
					close(save)
					select {
					case err := <-ended:
						if err != nil {
							t.Fatal(err)
						}
					case <-time.After(testWait):
						t.Fatal("control: the old session did not end")
					}
				} else if err := r.manager.StopSession(context.Background(), old); err != nil {
					t.Fatal(err)
				}

				var started string
				r.during = func() {
					earlier.call(t)
					r.functions.wantRuns(t, "as the delete holds the old recording's call")
					if !tc.closing {
						asked = r.ask(t, question, 20)
						if byUtteranceEnd {
							asked.call(t)
							r.functions.wantRuns(t, "before the question's utterance end")
							r.endSpeech(t, question, 20)
						}
					}
					started, _ = r.manager.ActiveSession()
					if started == "" || started == old {
						t.Errorf("the question's words started no recording: the current one is %q, the old one %q", started, old)
					}
					if tc.closing || !byUtteranceEnd {
						asked.call(t)
					}
					r.functions.wantRuns(t, "as the delete holds the old recording's call, the question's call", started)
				}
				r.deleteRecording(t, old, tc.fails)

				if tc.fails {
					r.functions.wantRuns(t, "after the delete failed", old)
					if got := earlier.answered(t); got.Status != tools.StatusOK {
						t.Errorf("the old recording's call was answered %+v, want its function's result", got)
					}
				} else {
					r.functions.wantRuns(t, "after the delete")
					if got := earlier.answered(t); got != refused {
						t.Errorf("the old recording's call was answered %+v, want the refusal %+v", got, refused)
					}
				}
				if got := asked.answered(t); got.Status != tools.StatusOK {
					t.Errorf("the question's call was answered %+v, want its function's result", got)
				}
				r.wantWords(t, started, "date", true)
				if tc.fails {
					r.wantWords(t, old, "date", false)
				}
			})
		}
	}
}

// keptCallVoice is lateCallVoice with one session for the meeting, as GPT-Live keeps.
type keptCallVoice struct{ *lateCallVoice }

func (keptCallVoice) KeepsSession() bool { return true }

// TestAQuestionAsTheRecordingSavesWaitsForItsStart fails if a wake question said after
// the last recording closed, while its save takes 70 s or 130 s, is not answered by its
// function in the recording that its words start: its call runs before that recording
// starts, or is refused as a limit of the voice's runs out in the wait (a minute of work
// with no speech, or a cap), or as the old recording's end is told in it. The voice
// calls in the wait, or after the start; it keeps one session for the meeting, or opens
// one for each exchange. The store, the session manager, the voice loop and their wiring
// are main's, as in TestAQuestionAfterTheRecordingEndedRunsInTheRecordingItsWordsStart.
func TestAQuestionAsTheRecordingSavesWaitsForItsStart(t *testing.T) {
	runParallel(t)
	const board, question = "Wispr, what is on the board?", "Wispr, what is the date?"
	for _, keeps := range []bool{true, false} {
		for _, save := range []int{70, 130} {
			for _, callsEarly := range []bool{true, false} {
				name := fmt.Sprintf("keeps its session %v, a save of %d s, the voice calls in the wait %v", keeps, save, callsEarly)
				t.Run(name, func(t *testing.T) {
					r := newStartRig(t, false, false)
					r.keeps = keeps
					earlier := r.ask(t, board, 1)
					old, _ := r.manager.ActiveSession()
					if old == "" {
						t.Fatal("control: the first question started no recording")
					}
					r.clock.Advance(time.Minute + time.Second)
					waitMuted(t, earlier)

					saved, ended := make(chan struct{}), make(chan error, 1)
					r.recorder.saveAfter(saved)
					go func() { ended <- r.manager.StopSession(context.Background(), old) }()
					r.recorder.waitClosed(t, old)
					asked := r.ask(t, question, 20)
					if callsEarly {
						asked.call(t)
						r.functions.wantRuns(t, "as the old recording saves, the question's call")
					}
					for range save {
						r.clock.Advance(time.Second)
					}
					if id, _ := r.manager.ActiveSession(); id != old {
						t.Fatalf("control: the current recording is %q after the save's %d s, want the old one %q", id, save, old)
					}
					r.functions.wantRuns(t, fmt.Sprintf("after %d s of the save", save))
					close(saved)
					select {
					case err := <-ended:
						if err != nil {
							t.Fatal(err)
						}
					case <-time.After(testWait):
						t.Fatal("control: the old session did not end")
					}
					started, _ := r.manager.ActiveSession()
					if started == "" || started == old {
						t.Fatalf("the question's words started no recording: the current one is %q, the old one %q", started, old)
					}
					if !callsEarly {
						asked.call(t)
					}
					r.functions.wantRuns(t, "once the question's recording started, the question's call", started)
					if got := asked.answered(t); got.Status != tools.StatusOK {
						t.Errorf("the question's call was answered %+v, want its function's result", got)
					}
					r.wantWords(t, started, "date", true)
					r.wantWords(t, old, "date", false)
				})
			}
		}
	}
}
