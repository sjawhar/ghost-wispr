package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// Tests that the room's words are in the meeting's stored transcript when a delete held a
// call of the voice (voice.Loop.HoldCalls), and so no exchange takes those words. The
// session manager stores every final result, whether an exchange is open or not.

// wordsTalk is a conversation of the voice whose events the test sends: each send
// returns once the loop has handled it. It keeps the calls it was answered.
type wordsTalk struct {
	events chan voice.TalkEvent
	stop   chan struct{}
	sendMu sync.RWMutex
	once   sync.Once

	mu       sync.Mutex
	answered []string
	speech   uint64
}

func (*wordsTalk) Mute(bool) error                       { return nil }
func (*wordsTalk) Context(context.Context, string) error { return nil }
func (*wordsTalk) HoldAudio(bool)                        {}
func (*wordsTalk) Pending() int                          { return 0 }
func (*wordsTalk) Saved() []voice.SeedTurn               { return nil }
func (c *wordsTalk) Events() <-chan voice.TalkEvent      { return c.events }

func (c *wordsTalk) Answer(_ context.Context, id string, _ tools.Result) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answered = append(c.answered, id)
	return nil
}

func (c *wordsTalk) Close() error {
	c.once.Do(func() {
		close(c.stop)
		c.sendMu.Lock()
		close(c.events)
		c.sendMu.Unlock()
	})
	return nil
}

// send hands the loop each event, and returns once it has handled the last.
func (c *wordsTalk) send(t *testing.T, events ...voice.TalkEvent) {
	t.Helper()
	c.sendMu.RLock()
	defer c.sendMu.RUnlock()
	events = append(events, voice.TalkEvent{}) // the loop takes the empty one once it handled those before
	for i := range events {
		select {
		case c.events <- events[i]:
		case <-c.stop:
			t.Fatal("the conversation closed before the loop took its event")
		case <-time.After(testWait):
			t.Fatal("the loop did not take the conversation's event")
		}
	}
}

// call has the voice call a function.
func (c *wordsTalk) call(t *testing.T, id string) {
	t.Helper()
	c.send(t, voice.TalkEvent{Kind: voice.Call, Call: tools.Call{ID: id, Name: "dispatch_read", Args: json.RawMessage(`{}`)}})
}

// withdraw has the voice withdraw its call id.
func (c *wordsTalk) withdraw(t *testing.T, id string) {
	t.Helper()
	c.send(t, voice.TalkEvent{Kind: voice.Cancelled, CallID: id})
}

// waitAnswer waits until the loop answered call id.
func (c *wordsTalk) waitAnswer(t *testing.T, id string) {
	t.Helper()
	waitUntil(t, "the answer to "+id, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return slices.Contains(c.answered, id)
	})
}

// startSaying has the voice begin to say text, which the room hears; endSaying ends it.
func (c *wordsTalk) startSaying(t *testing.T, text string) uint64 {
	t.Helper()
	c.mu.Lock()
	c.speech++
	speech := c.speech
	c.mu.Unlock()
	key := fmt.Sprintf("words-%d", speech)
	c.send(t, voice.TalkEvent{Kind: voice.SpeechStarted, Speech: speech},
		voice.TalkEvent{Kind: voice.Said, Text: text, Speech: speech, Fragment: key},
		voice.TalkEvent{Kind: voice.Delivered, Speech: speech, Fragments: []string{key}, Outcome: voice.OutcomeConfirmed})
	return speech
}

func (c *wordsTalk) endSaying(t *testing.T, speech uint64) {
	t.Helper()
	c.send(t, voice.TalkEvent{Kind: voice.SpeechEnded, Speech: speech})
}

// wordsVoice opens wordsTalks. It keeps its session, or opens one for each exchange.
type wordsVoice struct {
	keeps  bool
	opened chan *wordsTalk
}

func (*wordsVoice) Engine() string       { return "test" }
func (v *wordsVoice) KeepsSession() bool { return v.keeps }
func (v *wordsVoice) Open(context.Context, *voice.Start) (voice.Conversation, error) {
	c := &wordsTalk{events: make(chan voice.TalkEvent), stop: make(chan struct{})}
	v.opened <- c
	return c, nil
}

// wordsTools is a function set whose functions end at once. It keeps each call.
type wordsTools struct {
	mu   sync.Mutex
	runs []tools.Call
}

func (*wordsTools) Functions() []tools.Function {
	return []tools.Function{{Name: "dispatch_read", Description: "Read a Dispatch item.", Parameters: json.RawMessage(`{"type":"object"}`)}}
}
func (*wordsTools) Sending() bool { return false }
func (*wordsTools) Cancel(string) {}

//nolint:gocritic // hugeParam: voice.Tools passes the call by value.
func (f *wordsTools) Run(_ context.Context, c tools.Call) tools.Result {
	if c.Begun != nil {
		c.Begun()
	}
	f.mu.Lock()
	f.runs = append(f.runs, c)
	f.mu.Unlock()
	return tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
}

func (f *wordsTools) ran() []tools.Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.runs)
}

// slowSave is a recorder whose save of a recording, as its session ends, lasts until the
// test lets it end: the recording has closed by then, and words heard meanwhile wait
// for the next one (session.Manager.flushBuffer).
type slowSave struct {
	mu     sync.Mutex
	open   bool
	saving chan struct{} // gets a value as a save begins
	saved  chan struct{} // a save ends as it takes a value from it
}

func (r *slowSave) StartSession(string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.open = true
	return nil
}

func (r *slowSave) StartTestSession(id string) error { return r.StartSession(id) }

func (r *slowSave) EndSession(string) (string, error) {
	r.mu.Lock()
	r.open = false
	r.mu.Unlock()
	r.saving <- struct{}{}
	<-r.saved
	return "", nil
}

func (*slowSave) DiscardUnsaved() string    { return "" }
func (*slowSave) HoldPreroll(time.Duration) {}
func (*slowSave) ReleasePreroll()           {}
func (*slowSave) SetLookback(time.Duration) {}
func (*slowSave) Pending() time.Duration    { return 0 }
func (r *slowSave) SinceClose() (time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Second, !r.open
}

// wordsHook is the manager's word that a session started or ended, which tell gives the
// voice.
type wordsHook struct {
	id   string
	tell func()
}

// heldHooks is the session manager as wireVoiceSessionHooks wires it. It keeps its word
// of each start and end of a session, which the manager gives on a goroutine of its
// own, for the test to give the voice at the step of the order that says so.
type heldHooks struct {
	manager        *session.Manager
	started, ended chan wordsHook
}

func (h heldHooks) SetSessionStartedHook(hook func(string, uint64)) {
	h.manager.SetSessionStartedHook(func(id string, seq uint64) { h.started <- wordsHook{id, func() { hook(id, seq) }} })
}

func (h heldHooks) SetSessionEndedHook(hook func(string)) {
	h.manager.SetSessionEndedHook(func(id string) { h.ended <- wordsHook{id, func() { hook(id) }} })
}

// slowDelete is the store, whose delete of a session, once it holds the voice's calls,
// waits until the test lets it go on: as when another user has the store's one
// connection (voice.TestAHeldCallWaitsWhileTheStoreIsBusy).
type slowDelete struct {
	*storage.SQLiteStore
	held chan struct{}
	goOn chan struct{}
}

func (s slowDelete) SetSessionDeleteHooks(hold func([]string) func(), deleted func([]string)) {
	s.SQLiteStore.SetSessionDeleteHooks(func(ids []string) func() {
		release := hold(ids)
		s.held <- struct{}{}
		<-s.goOn
		return release
	}, deleted)
}

// wordsRig is the store, the session manager and the voice's loop, wired as main wires
// them: each result goes to the manager and then to the loop (transcriptCallback), and
// the manager's starts and ends of sessions, and the store's deletes, reach the loop.
// The loop runs on a test clock; its voice and its functions are fakes.
type wordsRig struct {
	t         *testing.T
	store     *storage.SQLiteStore
	manager   *session.Manager
	recorder  *slowSave
	link      *voiceLink
	clock     *fakeclock.Clock
	begin     time.Time
	callback  transcriptCallback
	voice     *wordsVoice
	functions *wordsTools
	hooks     heldHooks
	deleting  slowDelete
	deleted   chan error
	ending    chan error
}

func newWordsRig(t *testing.T, keeps bool) *wordsRig {
	t.Helper()
	store := voiceStore(t)
	// Each delete in these orders fails, as in the classes' own: that of a running
	// recording by itself (storage.ErrDeleteMergeActive), and this fails that of one
	// that has ended.
	if _, err := store.DB().Exec(`CREATE TRIGGER no_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'no delete'); END`); err != nil {
		t.Fatal(err)
	}
	r := &wordsRig{
		t: t, store: store, recorder: &slowSave{saving: make(chan struct{}, 1), saved: make(chan struct{})},
		link: &voiceLink{}, voice: &wordsVoice{keeps: keeps, opened: make(chan *wordsTalk, 8)}, functions: &wordsTools{},
		deleted: make(chan error, 1), ending: make(chan error, 1),
	}
	r.manager = session.NewManager(store, r.recorder, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = r.manager.StopBackground(context.Background()) })
	r.begin = time.Now()
	r.clock = fakeclock.New(t, r.begin)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = out.Close() })
	cfg := voiceLoopConfig(&voiceDeps{
		output: out, tap: voice.NewTap(), link: r.link, live: func() (voice.Voice, error) { return r.voice, nil },
		functions: r.functions, recorder: store, wakePhrases: []string{"Wispr"},
	}, r.manager)
	cfg.Clock, cfg.Logf = r.clock, t.Logf
	r.link.set(voice.NewLoop(cfg))
	t.Cleanup(r.link.Close)
	r.hooks = heldHooks{manager: r.manager, started: make(chan wordsHook, 8), ended: make(chan wordsHook, 8)}
	r.deleting = slowDelete{SQLiteStore: store, held: make(chan struct{}, 1), goOn: make(chan struct{})}
	wireVoiceSessionHooks(r.hooks, r.deleting, r.link)
	r.callback = transcriptCallback{manager: r.manager, voice: r.link, stamp: func() (int, bool) { return 0, true }}
	return r
}

// pass lets seconds pass on the loop's clock, one at a time.
func (r *wordsRig) pass(seconds int) {
	for range seconds {
		r.clock.Advance(time.Second)
	}
}

// hear gives the manager, then the voice, a final result of text whose words were said
// just now on the live stream, as transcriptCallback.Message does with Deepgram's.
func (r *wordsRig) hear(text string) {
	r.t.Helper()
	at := r.clock.Now().Sub(r.begin).Seconds()
	fields := strings.Fields(text)
	words := make([]api.Word, len(fields))
	for i, w := range fields {
		start := at + 0.3*float64(i)
		words[i] = api.Word{Word: strings.ToLower(strings.Trim(w, ",.?")), PunctuatedWord: w, Start: start, End: start + 0.25}
	}
	mr := &api.MessageResponse{
		Type: "Results", IsFinal: true, SpeechFinal: true, Start: at, Duration: 0.3 * float64(len(fields)),
		Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: text, Words: words}}},
	}
	if err := r.callback.Message(mr); err != nil {
		r.t.Fatalf("the manager took %q: %v", text, err)
	}
}

// word is the manager's next word of a start or an end of a session, which it gives
// on a goroutine of its own.
func (r *wordsRig) word(hooks chan wordsHook, what string) wordsHook {
	r.t.Helper()
	select {
	case h := <-hooks:
		return h
	case <-time.After(testWait):
		r.t.Fatalf("the manager gave no word that a session %s", what)
		return wordsHook{}
	}
}

// wake has the room say a wake and question that start a recording, whose start the
// voice is told, and returns the recording and the conversation that opened.
func (r *wordsRig) wake(text string) (string, *wordsTalk) {
	r.t.Helper()
	r.hear(text)
	started := r.word(r.hooks.started, "started")
	started.tell()
	select {
	case c := <-r.voice.opened:
		return started.id, c
	case <-time.After(testWait):
		r.t.Fatal("control: the wake opened no conversation of the voice")
		return "", nil
	}
}

// deleteBegins begins a delete of recording id, and returns once it holds the voice's
// calls; deleteFails lets it go on, and it fails.
func (r *wordsRig) deleteBegins(id string) {
	r.t.Helper()
	go func() {
		_, err := r.store.DeleteSession(id, "")
		r.deleted <- err
	}()
	select {
	case <-r.deleting.held:
	case <-time.After(testWait):
		r.t.Fatal("the delete did not hold the voice's calls")
	}
}

func (r *wordsRig) deleteFails() {
	r.t.Helper()
	r.deleting.goOn <- struct{}{}
	select {
	case err := <-r.deleted:
		if err == nil {
			r.t.Fatal("control: the delete succeeded")
		}
	case <-time.After(testWait):
		r.t.Fatal("the delete did not end")
	}
}

// endBegins has the manager end recording id, which closes, and whose save lasts until
// endEnds.
func (r *wordsRig) endBegins(id string) {
	r.t.Helper()
	go func() { r.ending <- r.manager.StopSession(context.Background(), id) }()
	select {
	case <-r.recorder.saving:
	case <-time.After(testWait):
		r.t.Fatal("the end of the recording did not begin")
	}
}

func (r *wordsRig) endEnds() {
	r.t.Helper()
	r.recorder.saved <- struct{}{}
	select {
	case err := <-r.ending:
		if err != nil {
			r.t.Fatalf("the recording's end: %v", err)
		}
	case <-time.After(testWait):
		r.t.Fatal("the recording's end did not end")
	}
}

// heardIn is the text of each row of what the room said in the voice's record of
// the recordings ids. The loop is closed first, which writes every row it owes.
func (r *wordsRig) heardIn(ids ...string) []string {
	r.t.Helper()
	r.link.Close()
	var heard []string
	for _, id := range ids {
		rows, err := r.store.VoiceItems(id)
		if err != nil {
			r.t.Fatal(err)
		}
		for i := range rows {
			if rows[i].Kind == "heard" {
				heard = append(heard, rows[i].Text)
			}
		}
	}
	return heard
}

// stored is the stored transcript of recording id.
func (r *wordsRig) stored(id string) string {
	r.t.Helper()
	segments, err := r.store.GetSegments(id)
	if err != nil {
		r.t.Fatal(err)
	}
	var b strings.Builder
	for _, s := range segments {
		b.WriteString(s.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

// anyHas reports whether a text in texts has words.
func anyHas(texts []string, words string) bool {
	return slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, words) })
}

// TestAQuestionAfterALateAnswerIsInTheNextRecording fails if a question that comes when the
// exchange of a held call would have been over without the delete does not open its own
// exchange, with its words only, does not run its function once, for the recording that its
// words start, or is missing from that recording's stored transcript. The order is that of
// the next test, but the question comes 15 s after the held call, and 3 s after the late
// answer to it.
func TestAQuestionAfterALateAnswerIsInTheNextRecording(t *testing.T) {
	runParallel(t)
	for _, keeps := range []bool{true, false} {
		t.Run(fmt.Sprintf("the voice keeps its session %v", keeps), func(t *testing.T) {
			r := newWordsRig(t, keeps)
			first, c := r.wake("Wispr, what is happening?") // 0 s
			r.deleteBegins(first)
			r.pass(1)
			c.call(t, "c1")
			r.pass(10)
			r.endBegins(first) // 11 s
			r.pass(2)
			r.deleteFails() // 13 s
			c.waitAnswer(t, "c1")
			c.endSaying(t, c.startSaying(t, "All is well."))
			r.pass(3)
			r.hear("Wispr, what is next?") // 16 s
			r.pass(11)                     // 27 s: the late voice has done nothing for 10 s
			var own *wordsTalk
			select {
			case own = <-r.voice.opened:
			case <-time.After(testWait):
				t.Fatal("the question opened no conversation of its own")
			}
			r.endEnds() // the next recording starts with the words that waited
			r.word(r.hooks.ended, "ended").tell()
			next := r.word(r.hooks.started, "started")
			next.tell()
			own.call(t, "c2")
			own.waitAnswer(t, "c2")
			r.pass(30)
			runs := r.functions.ran()
			if len(runs) != 2 || runs[1].SessionID != next.id || runs[1].Heard != "Wispr, what is next?" {
				t.Errorf("the functions %+v ran, want c1, and c2 once for %s with the question only", runs, next.id)
			}
			if stored := r.stored(next.id); !strings.Contains(stored, "what is next?") {
				t.Errorf("the stored transcript of the next recording %s is %q, want the question in it", next.id, stored)
			}
		})
	}
}

// TestAFollowUpAfterTheExchangeIsInTheNextRecordingsTranscript fails if a follow-up with
// no wake word, which comes more than 10 s after the voice's last answer as the next
// recording runs, is missing from that recording's stored transcript. The order is:
// a delete holds the call of the first question, its recording ends and
// takes 15 s to save, the delete fails and the call runs late, a wake comes during the
// save and joins the exchange, and the voice hears of each end and start late. The
// follow-up joins no exchange, as the voice answered on time and the exchange then ended:
// no row of the voice's record has it. Control: said 3 s after the last answer, the
// exchange takes it, and the stored transcript has it all the same.
func TestAFollowUpAfterTheExchangeIsInTheNextRecordingsTranscript(t *testing.T) {
	runParallel(t)
	const followUp = "And one more thing."
	for _, keeps := range []bool{true, false} {
		for _, late := range []bool{true, false} {
			name := fmt.Sprintf("the voice keeps its session %v/the follow-up more than 10 s after the last answer %v", keeps, late)
			t.Run(name, func(t *testing.T) {
				r := newWordsRig(t, keeps)
				first, c := r.wake("Wispr, what is happening?") // 0 s
				r.deleteBegins(first)
				r.pass(1)
				c.call(t, "c1")
				r.pass(3)
				r.endBegins(first) // 4 s
				r.pass(2)
				r.deleteFails() // 6 s
				c.waitAnswer(t, "c1")
				c.endSaying(t, c.startSaying(t, "All is well."))
				r.pass(3)
				r.hear("Wispr, what is next?") // 9 s, in time without the delete too: its words wait for the next recording
				r.pass(1)
				c.call(t, "c2")
				c.waitAnswer(t, "c2")
				c.endSaying(t, c.startSaying(t, "Next is the release."))
				if !late {
					r.pass(3)
					r.hear(followUp) // 13 s
					r.pass(6)
				} else {
					r.pass(9)
				}
				r.endEnds() // 19 s: the next recording starts with the words that waited
				r.word(r.hooks.ended, "ended").tell()
				next := r.word(r.hooks.started, "started")
				r.pass(15)
				if late {
					r.hear(followUp) // 34 s
				}
				r.pass(1)
				next.tell() // 35 s
				r.pass(60)
				runs := r.functions.ran()
				if len(runs) != 2 || runs[0].SessionID != first || runs[1].SessionID != first || !strings.Contains(runs[1].Heard, "what is next?") {
					t.Errorf("control: the functions %+v ran, want c1 and c2 for %s, c2 with the second question", runs, first)
				}
				if joined := anyHas(r.heardIn(first, next.id), followUp); joined == late {
					t.Errorf("an exchange took the follow-up: %v, want %v", joined, !late)
				}
				if stored := r.stored(next.id); !strings.Contains(stored, followUp) {
					t.Errorf("the stored transcript of the next recording %s is %q, want the follow-up %q in it", next.id, stored, followUp)
				}
			})
		}
	}
}

// TestWordsAfterAWithdrawnQuestionAreInTheTranscript fails if the room's words, which
// come once the exchange of a question ended with no answer, are missing from the stored
// transcript of the recording that runs. The order is: a delete holds the
// call of the question, the voice withdraws the call, the delete fails, a second delete
// holds the calls of the recording for half a minute, and meanwhile the room says a word
// and then a follow-up with no wake word. They join no exchange: no row of the voice's
// record has them. Control: the voice keeps its call, which runs as the delete fails, and
// says the answer: the exchange takes the words, and the stored transcript has them all
// the same.
func TestWordsAfterAWithdrawnQuestionAreInTheTranscript(t *testing.T) {
	runParallel(t)
	const word, followUp = "And so on.", "What about the budget?"
	for _, keeps := range []bool{true, false} {
		for _, withdrawn := range []bool{true, false} {
			t.Run(fmt.Sprintf("the voice keeps its session %v/the call withdrawn %v", keeps, withdrawn), func(t *testing.T) {
				r := newWordsRig(t, keeps)
				meeting, c := r.wake("Wispr, what is happening?") // 0 s
				r.deleteBegins(meeting)
				r.pass(1)
				c.call(t, "c1")
				if withdrawn {
					c.withdraw(t, "c1")
				}
				r.pass(1)
				r.deleteFails() // 2 s: a running recording cannot be deleted
				if !withdrawn {
					c.waitAnswer(t, "c1")
					speech := c.startSaying(t, "All is well.")
					r.pass(2)
					c.endSaying(t, speech)
					r.pass(3)
				} else {
					r.pass(5)
				}
				r.deleteBegins(meeting) // 7 s
				r.pass(6)
				r.hear(word) // 13 s
				r.pass(3)
				r.hear(followUp) // 16 s
				r.pass(27)
				r.deleteFails() // 43 s
				r.pass(60)
				want := 1
				if withdrawn {
					want = 0
				}
				if runs := r.functions.ran(); len(runs) != want || want == 1 && runs[0].SessionID != meeting {
					t.Errorf("control: the functions %+v ran, want %d, for %s", runs, want, meeting)
				}
				heard := r.heardIn(meeting)
				if joined := anyHas(heard, word) || anyHas(heard, followUp); joined == withdrawn {
					t.Errorf("an exchange took the words: %v, want %v; the record heard %q", joined, !withdrawn, heard)
				}
				stored := r.stored(meeting)
				for _, words := range []string{word, followUp} {
					if !strings.Contains(stored, words) {
						t.Errorf("the stored transcript of %s is %q, want %q in it", meeting, stored, words)
					}
				}
			})
		}
	}
}
