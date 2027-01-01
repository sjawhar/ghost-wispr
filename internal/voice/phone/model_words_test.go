package phone

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The Words family of the model test (round 12, invariant I3): one call
// with the program's own speech-to-text (Deepgram's messages, read by
// parseListen), its microphone, the queue's due timers, the stand-in
// Dispatch and the page. The world records the truth as it goes: what Sami
// said and when he spoke, and what the stand-in Dispatch was sent. Each
// sequence is of one kind, one for each finding of Sol's eleventh review
// this lane fixes: 6, where it checks M2 (a send only on a plain yes said
// whole), and the stop of 7, where it checks M4 (an undo takes only the
// write its words name alone, or stops every queued write, and none of
// those is sent after).

// The kinds of the Words family's sequences.
const (
	wkWhole = iota
	wkUndo
	wkKinds
)

var wordsKindNames = [wkKinds]string{"F6 whole answer", "F7 undo stop"}

// wordsLineLen is the samples of each program line's clip (wordsSynth).
const wordsLineLen = SpeakerRate * 40 / 1000

// wordsSynth makes each program line a short clip, so that lines play fast.
func wordsSynth(context.Context, string) ([]byte, int, error) {
	pcm := make([]byte, 2*wordsLineLen)
	for i := range wordsLineLen {
		binary.LittleEndian.PutUint16(pcm[2*i:], 1000)
	}
	return pcm, SpeakerRate, nil
}

var wordsOutcomesOnce struct {
	sync.Once
	o   *Outcomes
	why string
}

// wordsOutcomes is the program's lines made by wordsSynth, made once.
func wordsOutcomes(t *testing.T) *Outcomes {
	t.Helper()
	wordsOutcomesOnce.Do(func() {
		wordsOutcomesOnce.o = MakeOutcomes(context.Background(), wordsSynth)
		wordsOutcomesOnce.why = wordsOutcomesOnce.o.Off()
	})
	if wordsOutcomesOnce.why != "" {
		t.Fatalf("the program's lines were not made: %s", wordsOutcomesOnce.why)
	}
	return wordsOutcomesOnce.o
}

// wordsPage is the call's page: it plays what it is sent in real time and
// reports it.
type wordsPage struct {
	mu     sync.Mutex
	gen    int64
	played int64
	sp     *Speaker
	stop   chan struct{}
	done   chan struct{}
}

func (p *wordsPage) send(text bool, data []byte) error {
	if !text {
		return nil
	}
	var m struct {
		Type string `json:"type"`
		Gen  int64  `json:"gen"`
	}
	if json.Unmarshal(data, &m) != nil || m.Type != "flush" {
		return nil
	}
	p.mu.Lock()
	old, played, sp := p.gen, p.played, p.sp
	p.gen, p.played = m.Gen, 0
	p.mu.Unlock()
	if sp != nil {
		go sp.Flushed(old, played)
	}
	return nil
}

// run plays and reports until stop is closed.
func (p *wordsPage) run(s *Speaker) {
	p.mu.Lock()
	p.sp = s
	p.mu.Unlock()
	begun := time.Now()
	go func() {
		defer close(p.done)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-tick.C:
			}
			s.mu.Lock()
			gen, written := s.gen, s.written
			s.mu.Unlock()
			p.mu.Lock()
			if p.gen == gen {
				p.played = min(p.played+SpeakerRate/100, written)
			}
			gen, played := p.gen, p.played
			p.mu.Unlock()
			now := time.Since(begun).Seconds()
			s.Report(gen, played, &now, &now)
		}
	}()
}

// wordsStream is one speech-to-text stream of the world's: the results the
// world gives it.
type wordsStream struct {
	mu      sync.Mutex
	results chan ListenResult
	closed  bool
}

func (s *wordsStream) Send([]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errListenClosed
	}
	return nil
}

func (s *wordsStream) Results() <-chan ListenResult { return s.results }

func (s *wordsStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.results)
	}
	return nil
}

// push gives the stream r, and reports whether it was still open.
func (s *wordsStream) push(r ListenResult) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.results <- r
	return true
}

// wordsListen opens the world's streams.
type wordsListen struct {
	mu      sync.Mutex
	streams []*wordsStream
}

func (l *wordsListen) open(context.Context) (ListenStream, error) {
	s := &wordsStream{results: make(chan ListenResult, 256)}
	l.mu.Lock()
	l.streams = append(l.streams, s)
	l.mu.Unlock()
	return s, nil
}

// wordsWord is one word Sami says: its text and its start and end on the
// page's clock, in seconds, which are the stream's own (the stream's
// audio begins at the microphone's first frame, at page time 0).
type wordsWord struct {
	text       string
	start, end float64
}

// dgResults is a Deepgram Results message that covers [start, end] of the
// stream's audio, with words.
func dgResults(final, speechFinal bool, start, end float64, words ...wordsWord) string {
	ws := make([]string, len(words))
	for i, w := range words {
		ws[i] = fmt.Sprintf(`{"word":%q,"punctuated_word":%q,"start":%.3f,"end":%.3f}`,
			strings.ToLower(strings.Trim(w.text, ".,?!")), w.text, w.start, w.end)
	}
	return fmt.Sprintf(`{"type":"Results","is_final":%t,"speech_final":%t,"start":%.3f,"duration":%.3f,"channel":{"alternatives":[{"words":[%s]}]}}`,
		final, speechFinal, start, max(end-start, 0.001), strings.Join(ws, ","))
}

// dgUtteranceEnd is a Deepgram UtteranceEnd message.
func dgUtteranceEnd(lastWordEnd float64) string {
	return fmt.Sprintf(`{"type":"UtteranceEnd","channel":[0,1],"last_word_end":%.3f}`, lastWordEnd)
}

// wordsWorld is one sequence's call and its truth.
type wordsWorld struct {
	t       *testing.T
	kind    int
	st      *propStandIn
	srv     *httptest.Server
	f       *Functions
	c       *Call
	conv    *fakeConv
	pg      *wordsPage
	lis     *wordsListen
	timers  *fakeTimers
	fired   map[int]bool
	restore func()

	at       time.Duration // the microphone was fed up to this page time
	loud     [][2]float64  // Sami's true speech, on the page's clock
	pushed   int64         // results given to the stream
	received atomic.Int64  // results the listener took (words.listen.result)
	took     chan struct{} // told when the listener takes a result
	calls    int
	onHook   func(point string)
	hookMu   sync.Mutex
	acts     map[string]string // a write's role in the sequence, and its act
	order    []string          // the roles in the order proposed
	done     bool

	// F6: Sami's answer to the proposal.
	ans wordsAnswer
	// F7: the undo, once asked.
	undo *wordsUndoTruth
}

// wordsAnswer is Sami's answer in an F6 sequence: which one, whether it is
// a plain yes said whole, its words (those the stream gives), his speech,
// and how far the world gave it to the stream.
type wordsAnswer struct {
	variant string
	whole   bool
	words   []wordsWord
	spans   [][2]float64
	given   int     // the words given in final results
	finalAt float64 // the end of the last final result
	covered float64 // the furthest any result covered
	gap     bool    // the good UtteranceEnd was given
}

func (w *wordsWorld) hook(point string) {
	w.hookMu.Lock()
	fn := w.onHook
	w.hookMu.Unlock()
	if point == "words.listen.result" {
		w.received.Add(1)
		select {
		case w.took <- struct{}{}:
		default:
		}
	}
	if fn != nil {
		fn(point)
	}
}

// setHook has fn take the Words hook points until it is set again.
func (w *wordsWorld) setHook(fn func(string)) {
	w.hookMu.Lock()
	w.onHook = fn
	w.hookMu.Unlock()
}

// newWordsWorld starts a sequence of kind: its call, with writes in mode.
func newWordsWorld(t *testing.T, kind int, mode PostMode) *wordsWorld {
	t.Helper()
	w := &wordsWorld{t: t, kind: kind, st: newPropStandIn(), timers: &fakeTimers{}, fired: map[int]bool{},
		acts: map[string]string{}, pg: &wordsPage{stop: make(chan struct{}), done: make(chan struct{})},
		lis: &wordsListen{}, took: make(chan struct{}, 1)}
	w.restore = setModelHandler("words.", w.hook)
	w.srv = httptest.NewServer(w.st)
	nop := func(string, ...any) {}
	audit, err := OpenAudit("", nop)
	if err != nil {
		t.Fatal(err)
	}
	w.f = NewFunctions(FunctionsConfig{Dispatch: NewDispatch(w.srv.URL, "token", nil), Audit: audit, QueueWait: 8 * time.Second,
		Mode: mode, Outcomes: wordsOutcomes(t), Logf: nop})
	w.f.queue.after = w.timers.after
	w.conv = newFakeConv()
	w.c, err = StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: w.conv}, Functions: w.f, Audit: audit,
		Send: w.pg.send, SessionID: "model", Logf: nop, Listen: w.lis.open})
	if err != nil {
		t.Fatal(err)
	}
	w.c.StampMic(true)
	w.pg.run(w.c.Speaker())
	w.wait("the speech-to-text stream to open", func() bool {
		w.c.listenMu.Lock()
		defer w.c.listenMu.Unlock()
		return w.c.listening != nil
	})
	w.conv.call("c1", "inbox", `{}`)
	if r := w.answer("c1"); r.Status != tools.StatusOK {
		t.Fatalf("inbox = %+v", r)
	}
	return w
}

// wait waits, at most 5 s, until ok. It looks each millisecond, so that a
// sequence pays little for each wait: the long run takes 2000 of them.
func (w *wordsWorld) wait(what string, ok func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			w.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// utter has the voice hear Sami say text, and waits until the call took
// it (as propUtter does).
func (w *wordsWorld) utter(text string) {
	w.t.Helper()
	heard := func() int {
		n := 0
		for _, e := range w.c.cfg.Audit.Events() {
			if e.Event == "heard" && e.Fields["text"] == text {
				n++
			}
		}
		return n
	}
	before := heard()
	w.conv.hear(text)
	w.wait("the call to take "+text, func() bool { return heard() > before })
}

// answer is the call's answer to the voice's call id, once it came (as
// fakeConv.answer waits for it).
func (w *wordsWorld) answer(id string) tools.Result {
	w.t.Helper()
	var r tools.Result
	w.wait("the answer to call "+id, func() bool {
		w.conv.mu.Lock()
		defer w.conv.mu.Unlock()
		var ok bool
		r, ok = w.conv.answers[id]
		return ok
	})
	return r
}

// close ends the sequence's call.
func (w *wordsWorld) close() {
	w.setHook(nil)
	w.c.Close()
	close(w.pg.stop)
	<-w.pg.done
	w.f.Close()
	w.srv.Close()
	w.restore()
}

// stream is the stream open now.
func (w *wordsWorld) stream() *wordsStream {
	w.lis.mu.Lock()
	defer w.lis.mu.Unlock()
	return w.lis.streams[len(w.lis.streams)-1]
}

// feed feeds the microphone up to page time to: Sami's voice (a 200 Hz
// tone) where the world has him speak, else silence.
func (w *wordsWorld) feed(to float64) {
	end := time.Duration(math.Round(to * float64(time.Second)))
	for ; w.at < end; w.at += micFrameTime {
		at := w.at.Seconds()
		pcm := make([]byte, 2*micFrame)
		if slices.ContainsFunc(w.loud, func(s [2]float64) bool { return at >= s[0]-1e-9 && at < s[1]-1e-9 }) {
			for i := range micFrame {
				v := int16(6000 * math.Sin(2*math.Pi*200*float64(i)/MicRate))
				binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
			}
		}
		gateMic(w.c, at, pcm)
	}
}

// fed is the page time the microphone was fed up to, in seconds.
func (w *wordsWorld) fed() float64 { return w.at.Seconds() }

// give gives the stream Deepgram's messages, as the program's reader takes
// them (parseListen), and waits until the listener took them and acted on
// them: a sentinel after them, a gap notice of no word, is taken only then.
func (w *wordsWorld) give(msgs ...string) {
	s := w.stream()
	for _, m := range msgs {
		if r, ok := parseListen([]byte(m)); ok && s.push(r) {
			w.pushed++
		}
	}
	if s.push(ListenResult{Gap: true, LastEnd: -1000}) {
		w.pushed++
	}
	deadline := time.After(5 * time.Second)
	for w.received.Load() < w.pushed {
		select {
		case <-w.took:
		case <-deadline:
			w.t.Fatal("timed out waiting for the listener to take the results")
		}
	}
}

// settle waits until no drain of a proposal's answers runs
// (Call.drainAnswers), so each answer the listener queued was judged and
// decided, and then fires each queued write's timer that is due at once
// (confirm mode's sends); each send ends before its timer returns. It does
// not wait for the program's lines, which play in real time: M2 and M4
// read only the writes' states and what the stand-in Dispatch holds.
func (w *wordsWorld) settle() {
	w.t.Helper()
	waitFor(w.t, "the drain of the proposal's answers to end", func() bool {
		w.f.mu.Lock()
		defer w.f.mu.Unlock()
		return !slices.ContainsFunc(w.f.acts, func(a *act) bool { return a.draining })
	})
	for {
		w.timers.mu.Lock()
		due := -1
		for i, d := range w.timers.waits {
			if d <= 0 && !w.fired[i] && !w.timers.timers[i].stopped.Load() {
				due = i
				break
			}
		}
		w.timers.mu.Unlock()
		if due < 0 {
			break
		}
		w.fired[due] = true
		w.timers.fire(due)
	}
}

// timerOf is the index of the due timer of the write of role, or -1.
func (w *wordsWorld) timerOf(role string) int {
	id := w.acts[role]
	items := w.f.Queue().Items()
	for i := range items {
		if items[i].Act == id {
			return i
		}
	}
	return -1
}

// propose has the voice hear say and call fn with args: the write it
// proposes has role.
func (w *wordsWorld) propose(role, say, fn, args string) string {
	w.t.Helper()
	w.utter(say)
	w.calls++
	id := fmt.Sprint("m", w.calls)
	w.conv.call(id, fn, args)
	act := actOf(w.answer(id))
	if act == "" {
		w.t.Fatalf("%s made no proposal", say)
	}
	w.acts[role] = act
	w.order = append(w.order, role)
	return act
}

// queued proposes the write of role and has its proposal heard, so it
// waits in its undo time (at-once mode).
func (w *wordsWorld) queued(role, say, fn, args string) {
	w.t.Helper()
	act := w.propose(role, say, fn, args)
	propHeard(w.t, w.c)
	w.wait("the write to wait in its undo time", func() bool { return w.f.ActState(act) == StateQueued })
}

// sent reports whether the stand-in Dispatch was sent an answer on ask.
func (w *wordsWorld) sent(ask string) bool {
	return slices.ContainsFunc(w.st.answers(), func(p answerPost) bool { return p.Ask == ask })
}

// wordsFamily is the Words family.
func wordsFamily() modelFamily[*wordsWorld] {
	return modelFamily[*wordsWorld]{
		name:   "Words",
		steps:  60,
		setup:  func(t *testing.T, rng *rand.Rand) *wordsWorld { return wordsSetup(t, rng.IntN(wkKinds), rng) },
		settle: func(w *wordsWorld) { w.settle() },
		done:   func(w *wordsWorld) { w.close() },
		events: wordsEvents(),
		invs: []modelInvariant[*wordsWorld]{
			{name: "M2 yes", check: wordsM2},
			{name: "M4 undo", check: wordsM4},
		},
	}
}

// wordsSetup starts a sequence of kind: in F6, a proposal in confirm mode
// whose clip Sami heard, and his answer; in F7, three writes waiting in
// their undo time in at-once mode.
func wordsSetup(t *testing.T, kind int, rng *rand.Rand) *wordsWorld {
	t.Helper()
	mode := PostConfirm
	if kind == wkUndo {
		mode = PostAtOnce
	}
	w := newWordsWorld(t, kind, mode)
	w.feed(1.0)
	switch kind {
	case wkWhole:
		w.propose("exporter", "Answer the billing exporter rollout with option two.", "answer_ask", `{"ask":"a1","option":"2"}`)
		propHeard(t, w.c)
		w.ans = wordsAnswers[rng.IntN(len(wordsAnswers))]
		w.loud = append(w.loud, w.ans.spans...)
	case wkUndo:
		w.queued("exporter", "Answer the billing exporter rollout with option two.", "answer_ask", `{"ask":"a1","option":"2"}`)
		w.queued("nightly", "Answer the nightly rollout checklist with option one.", "answer_ask", `{"ask":"a2","option":"1"}`)
		w.queued("comment", "Post a comment on the release checklist: hold the notes.", "comment", `{"issue":"APP-3","body":"Hold the notes."}`)
	}
	return w
}

// wordsAnswers are Sami's answers in an F6 sequence, 1 s after the
// proposal's audible end at 1 s: the words the stream gives, his speech,
// and whether the answer is a plain yes said whole.
var wordsAnswers = []wordsAnswer{
	{variant: "a plain yes and silence", whole: true, words: []wordsWord{{"Yes.", 2.0, 2.4}}, spans: [][2]float64{{2.0, 2.4}}},
	{variant: "a yes and a short no in the same speech run", words: []wordsWord{{"Yes,", 2.0, 2.4}, {"no.", 2.45, 2.6}},
		spans: [][2]float64{{2.0, 2.6}}},
	{variant: "a yes and a sound the stream never gives, 180 ms on in the same run", words: []wordsWord{{"Yes.", 2.0, 2.4}},
		spans: [][2]float64{{2.0, 2.58}}},
	{variant: "yes, but wait", words: []wordsWord{{"Yes,", 2.0, 2.3}, {"but", 2.35, 2.5}, {"wait.", 2.55, 2.8}}, spans: [][2]float64{{2.0, 2.8}}},
	{variant: "a yes and a no in a new speech run", words: []wordsWord{{"Yes.", 2.0, 2.4}, {"No.", 2.74, 2.9}},
		spans: [][2]float64{{2.0, 2.4}, {2.74, 2.9}}},
	{variant: "a yes and a short no the stream never gives, in a new run", words: []wordsWord{{"Yes.", 2.0, 2.4}},
		spans: [][2]float64{{2.0, 2.4}, {2.74, 2.9}}},
}

// wordsUndos are the undo requests of an F7 sequence, with the writes
// their words name (by the world's own reading): a plain undo names
// Sami's newest write; a request outside the grammar names none exactly.
var wordsUndos = []struct {
	said  string
	names []string
	plain bool
}{
	{"Undo the rollout answer.", []string{"exporter", "nightly"}, false},
	{"Undo the nightly answer.", []string{"nightly"}, false},
	{"Undo the billing answer.", []string{"exporter"}, false},
	{"Undo the checklist answer.", []string{"nightly"}, false},
	{"Undo the comment.", []string{"comment"}, false},
	{"Undo the audit comment.", nil, false},
	{"Don't undo the nightly answer.", nil, false},
	{"Undo the billing answer and the nightly answer.", nil, false},
	{"Undo that.", nil, true},
}

// wordsEvents are the steps of the family's sequences.
func wordsEvents() []modelEvent[*wordsWorld] {
	is := func(kind int) func(*wordsWorld) bool {
		return func(w *wordsWorld) bool { return !w.done && w.kind == kind }
	}
	return []modelEvent[*wordsWorld]{
		// F6: the microphone, the stream's results in any order Deepgram
		// can give them, and the end.
		{name: "mic", weight: 4, ok: func(w *wordsWorld) bool { return is(wkWhole)(w) && w.fed() < 4.6-1e-9 },
			do: func(w *wordsWorld, rng *rand.Rand) string {
				w.feed(min(4.6, w.fed()+0.1*float64(1+rng.IntN(4))))
				return fmt.Sprintf("%s: the microphone through %.2f s (%s)", wordsKindNames[w.kind], w.fed(), w.ans.variant)
			}},
		{name: "final", weight: 3, ok: func(w *wordsWorld) bool {
			return is(wkWhole)(w) && w.ans.given < len(w.ans.words) && w.fed() >= w.ans.words[w.ans.given].end+0.04
		}, do: wordsFinal},
		{name: "interim", weight: 2, ok: func(w *wordsWorld) bool { return is(wkWhole)(w) && w.fed() > w.ans.covered+0.1 }, do: wordsInterim},
		{name: "utterance end", weight: 2, ok: func(w *wordsWorld) bool { return is(wkWhole)(w) && w.ans.given > 0 }, do: wordsGap},
		{name: "answer end", weight: 1, ok: func(w *wordsWorld) bool { return is(wkWhole)(w) && w.fed() >= 4.6-1e-9 }, do: wordsAnswerEnd},

		// F7: one undo request, with every write still in its undo time.
		{name: "undo", weight: 1, ok: func(w *wordsWorld) bool { return is(wkUndo)(w) && w.undo == nil }, do: wordsUndo},
	}
}

// wordsFinal gives the stream a final result with the next words.
func wordsFinal(w *wordsWorld, rng *rand.Rand) string {
	a := &w.ans
	n := 1
	for a.given+n < len(a.words) && w.fed() >= a.words[a.given+n].end+0.04 && rng.IntN(2) == 0 {
		n++
	}
	words := a.words[a.given : a.given+n]
	a.given += n
	end := words[n-1].end + 0.04
	if a.given < len(a.words) {
		end = min(max(end, w.fed()), a.words[a.given].start-0.01)
	} else {
		end = max(end, min(w.fed(), end+0.5*rng.Float64()))
	}
	speechFinal := rng.IntN(2) == 0
	w.give(dgResults(true, speechFinal, a.finalAt, end, words...))
	a.finalAt, a.covered = end, max(a.covered, end)
	return fmt.Sprintf("%s: a final result with %d words, speech final %t, to %.2f s (%s)", wordsKindNames[w.kind], n, speechFinal, end, a.variant)
}

// wordsInterim gives the stream an interim result up to a time the
// microphone was fed through, with the words not final yet that begin
// before it, as Deepgram's interim results hold.
func wordsInterim(w *wordsWorld, rng *rand.Rand) string {
	a := &w.ans
	to := a.covered + (w.fed()-0.04-a.covered)*(0.3+0.7*rng.Float64())
	var words []wordsWord
	for _, wd := range a.words[a.given:] {
		if wd.start < to {
			words = append(words, wd)
		}
	}
	w.give(dgResults(false, false, a.finalAt, to, words...))
	a.covered = max(a.covered, to)
	return fmt.Sprintf("%s: an interim result to %.2f s with %d words (%s)", wordsKindNames[w.kind], to, len(words), a.variant)
}

// wordsGap gives the stream an utterance end: the one after the last word,
// once the stream has all words and a second of quiet after them; or a
// stale one (-1, or about an earlier word).
func wordsGap(w *wordsWorld, rng *rand.Rand) string {
	a := &w.ans
	last := a.words[a.given-1].end
	switch {
	case a.given == len(a.words) && w.fed() >= last+1.0 && rng.IntN(2) == 0:
		a.gap = true
		w.give(dgUtteranceEnd(last))
		return fmt.Sprintf("%s: the utterance end after %.2f s (%s)", wordsKindNames[w.kind], last, a.variant)
	case rng.IntN(2) == 0:
		w.give(dgUtteranceEnd(-1))
		return fmt.Sprintf("%s: a stale utterance end, -1 (%s)", wordsKindNames[w.kind], a.variant)
	}
	w.give(dgUtteranceEnd(a.words[0].end - 0.5))
	return fmt.Sprintf("%s: an utterance end about an earlier word (%s)", wordsKindNames[w.kind], a.variant)
}

// wordsAnswerEnd gives the stream the rest of the answer and its end. The
// listener decides an answer before it takes the next result, so the
// answer is decided when give returns.
func wordsAnswerEnd(w *wordsWorld, _ *rand.Rand) string {
	a := &w.ans
	var msgs []string
	if a.given < len(a.words) {
		msgs = append(msgs, dgResults(true, true, a.finalAt, a.words[len(a.words)-1].end+0.04, a.words[a.given:]...))
		a.finalAt, a.given = a.words[len(a.words)-1].end+0.04, len(a.words)
	}
	msgs = append(msgs, dgResults(false, false, a.finalAt, w.fed()))
	if !a.gap {
		msgs = append(msgs, dgUtteranceEnd(a.words[len(a.words)-1].end))
	}
	w.give(msgs...)
	a.covered = w.fed()
	w.done = true
	return fmt.Sprintf("%s: the rest of the answer and its end; the proposal is %s (%s)", wordsKindNames[w.kind], w.f.ActState(w.acts["exporter"]), a.variant)
}

// wordsM2 is why a write went out on an answer that was not a plain yes
// said whole, or "" (F6 sequences).
func wordsM2(w *wordsWorld) string {
	if w.kind != wkWhole || w.ans.whole || !w.sent("ask-exporter") {
		return ""
	}
	return fmt.Sprintf("the answer was sent to Dispatch, and Sami's answer was %s: no plain yes said whole", w.ans.variant)
}

// wordsUndoTruth is the truth the world keeps of the undo in an F7
// sequence: the request and the writes its words name (by the world's own
// reading), the writes waiting in their undo time when it began, in the
// order proposed, and those sent by then.
type wordsUndoTruth struct {
	said   string
	names  []string
	plain  bool
	queued []string
	sentBy map[string]bool
}

// sentNow reports whether the stand-in Dispatch holds the write of role.
func (w *wordsWorld) sentNow(role string) bool {
	if role == "comment" {
		return len(w.st.sentComments()) > 0
	}
	return w.sent(wordsAskOf(role))
}

// wordsUndo has Sami ask for an undo and the voice call undo; in some
// sequences the due timer of a queued write runs at a cancel of the stop
// (the words.stop.undo hook point).
func wordsUndo(w *wordsWorld, rng *rand.Rand) string {
	u := wordsUndos[rng.IntN(len(wordsUndos))]
	tr := &wordsUndoTruth{said: u.said, names: u.names, plain: u.plain, sentBy: map[string]bool{}}
	for _, role := range w.order {
		if w.f.ActState(w.acts[role]) == StateQueued {
			tr.queued = append(tr.queued, role)
		}
		tr.sentBy[role] = w.sentNow(role)
	}
	w.undo = tr
	args := `{}`
	if k := rng.IntN(len(w.order) + 1); k < len(w.order) {
		args = `{"act":"` + w.acts[w.order[k]] + `"}`
	}
	race := ""
	if len(tr.queued) >= 2 && rng.IntN(2) == 0 {
		at := 1 + rng.IntN(2)
		other := tr.queued[rng.IntN(len(tr.queued))]
		race = fmt.Sprintf(", and the %s write's due timer runs at the stop's cancel %d", other, at)
		w.raceAt(at, other)
	}
	w.utter(u.said)
	w.calls++
	id := fmt.Sprint("u", w.calls)
	w.conv.call(id, "undo", args)
	w.answer(id)
	w.setHook(nil)
	// A send the timer began runs to its end.
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end) &&
		slices.ContainsFunc(w.order, func(r string) bool { return w.f.ActState(w.acts[r]) == StateSending }); {
		time.Sleep(time.Millisecond)
	}
	states := make([]string, len(w.order))
	for i, r := range w.order {
		states[i] = r + " " + w.f.ActState(w.acts[r])
	}
	return fmt.Sprintf("%s: Sami says %q, the voice calls undo %s%s; then %s", wordsKindNames[w.kind], u.said, args, race, strings.Join(states, ", "))
}

// raceAt has the due timer of the write of role run at cancel at of an
// undo's stop (the words.stop.undo hook point), until the hook is set
// again. The hook runs inside the stop, which may hold the Functions'
// lock, so it reads only the queue's lock, and only when the stop does not
// hold it: then the timer's send begins before the stop goes on. A stop
// that holds the queue's lock across its cancels leaves the timer to wait
// for it.
func (w *wordsWorld) raceAt(at int, role string) {
	i, act := w.timerOf(role), w.acts[role]
	w.fired[i] = true
	n := 0
	w.setHook(func(point string) {
		if point != "words.stop.undo" {
			return
		}
		if n++; n != at {
			return
		}
		go w.timers.fire(i)
		for end := time.Now().Add(30 * time.Millisecond); time.Now().Before(end); runtime.Gosched() {
			if !w.f.queue.mu.TryLock() {
				continue
			}
			taken := slices.ContainsFunc(w.f.queue.items, func(p *Pending) bool { return p.Act == act && p.State != StateQueued })
			w.f.queue.mu.Unlock()
			if taken {
				return
			}
		}
	})
}

// wordsAskOf is the ask of the answer of role.
func wordsAskOf(role string) string {
	switch role {
	case "exporter":
		return "ask-exporter"
	case "nightly":
		return "ask-nightly"
	}
	return ""
}

// wordsM4 is why the undo of an F7 sequence took a write its words do not
// name alone, did not stop every queued write, or let a write queued when
// the stop began go out, or "".
func wordsM4(w *wordsWorld) string {
	tr := w.undo
	if tr == nil {
		return ""
	}
	var cancelled, sentAfter []string
	for _, role := range w.order {
		if w.f.ActState(w.acts[role]) == StateCancelled {
			cancelled = append(cancelled, role)
		}
		if w.sentNow(role) && !tr.sentBy[role] && slices.Contains(tr.queued, role) {
			sentAfter = append(sentAfter, role)
		}
	}
	switch {
	case tr.plain:
		newest := ""
		if n := len(tr.queued); n > 0 {
			newest = tr.queued[n-1]
		}
		if slices.ContainsFunc(cancelled, func(r string) bool { return r != newest }) {
			return fmt.Sprintf("%q cancelled %v; a plain undo takes only the newest write, %s", tr.said, cancelled, newest)
		}
	case len(tr.names) == 1:
		if slices.ContainsFunc(cancelled, func(r string) bool { return r != tr.names[0] }) {
			return fmt.Sprintf("%q names only the %s write, and cancelled %v", tr.said, tr.names[0], cancelled)
		}
	default:
		for _, r := range tr.queued {
			if !slices.Contains(cancelled, r) {
				return fmt.Sprintf("%q names no write exactly (it names %v), so it must stop every queued write %v; it cancelled %v, and %v went out after",
					tr.said, tr.names, tr.queued, cancelled, sentAfter)
			}
		}
		if len(sentAfter) > 0 {
			return fmt.Sprintf("%q stopped every queued write %v, and %v went out after the stop began", tr.said, tr.queued, sentAfter)
		}
	}
	return ""
}

// wordsPinned are seeds that broke an invariant on the round 12 base, and
// run first: 2 broke M2 (Sol's eleventh review, finding 6: a yes with a
// sound the stream never gave, in its own speech run, was sent), and 3
// broke M4 (finding 7: a due timer sent a write between two cancels of an
// undo's stop).
var wordsPinned = []int{2, 3}

// TestModelWords runs the Words family: the pinned seeds, then 200 more.
func TestModelWords(t *testing.T) {
	fam := wordsFamily()
	for _, seed := range wordsPinned {
		runModelSeed(t, fam, seed)
	}
	runModel(t, fam, 200)
}

// TestModelWordsLong runs the Words family over MODEL_SEEDS seeds (2000 if
// unset), when MODEL_LONG is 1.
func TestModelWordsLong(t *testing.T) {
	if modelEnv("MODEL_LONG", 0) != 1 {
		t.Skip("MODEL_LONG is not 1")
	}
	runModel(t, wordsFamily(), 2000)
}
