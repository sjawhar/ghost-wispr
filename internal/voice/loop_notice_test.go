package voice

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// These tests are of the room's notice when the voice let the room's answer
// to a filing's question pass with no call and no words (notice.go), on the
// real function set.

const (
	gardenQuestion = "Do you mean the GARDEN project?"
	gardenNotice   = "Nothing was filed. If you still want this issue, say the project's key: GARDEN."
)

// keyAskedFor reports whether out has the voice have the room say GARDEN: in
// the review's refused text, or in the unit's sentence to say.
func keyAskedFor(out string) bool {
	return strings.Contains(out, "saying the project's key, GARDEN,") || strings.Contains(out, `\"`+tools.KeySentence("GARDEN")+`\"`)
}

// The notice is the unit's one sentence about the key, the one that the voice
// is told to say after a held write: spoken as written, and, for a model that
// cannot be given words to speak, quoted in its instruction. A filing the
// voice did not confirm is said first, and then the other issue's key.
func TestTheNoticeIsTheUnitsSentenceAboutTheKey(t *testing.T) {
	if got := (tools.Notice{Key: "GARDEN"}).Words(); got != gardenNotice || got != tools.KeySentence("GARDEN") {
		t.Errorf("the notice %q; want %q, the unit's sentence %q", got, gardenNotice, tools.KeySentence("GARDEN"))
	}
	if got := noticeInstruction(gardenNotice); !strings.Contains(got, "<say>"+tools.KeySentence("GARDEN")+"</say>") {
		t.Errorf("the notice's instruction %q; want the unit's sentence in it", got)
	}
	for _, tc := range []struct {
		n    tools.Notice
		want string
	}{
		{tools.Notice{Filed: []string{"GARDEN-1"}}, "Filed as GARDEN-1."},
		{tools.Notice{Filed: []string{"GARDEN-1", "KITCHEN-2"}}, "Filed as GARDEN-1 and KITCHEN-2."},
		{tools.Notice{Filed: []string{"GARDEN-1", "KITCHEN-2", "DOCS-3"}}, "Filed as GARDEN-1, KITCHEN-2 and DOCS-3."},
		{tools.Notice{Filed: []string{"GARDEN-1"}, Key: "KITCHEN"}, "Filed as GARDEN-1. The other issue was not filed. If you still want it, say the project's key: KITCHEN."},
	} {
		if got := tc.n.Words(); got != tc.want {
			t.Errorf("the notice of %+v: %q; want %q", tc.n, got, tc.want)
		}
	}
}

// noticeLog is what a fake engine was asked to say (Say) or its model told
// (Instruct). sayErrs is what each Say returns, in order; nil past them.
// hold, if set, keeps each Say from returning until it is closed; deaf, if
// set, too, whatever Say's context says. instructErr is what each Instruct
// returns.
type noticeLog struct {
	mu          sync.Mutex
	said        []string
	instructed  []string
	sayErrs     []error
	hold        chan struct{}
	deaf        chan struct{}
	instructErr error
}

func (n *noticeLog) say(ctx context.Context, text string) error {
	n.mu.Lock()
	n.said = append(n.said, text)
	i, hold, deaf := len(n.said), n.hold, n.deaf
	n.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if deaf != nil {
		<-deaf
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if i <= len(n.sayErrs) {
		return n.sayErrs[i-1]
	}
	return nil
}

func (n *noticeLog) instruct(text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.instructed = append(n.instructed, text)
	return n.instructErr
}

func (n *noticeLog) saidNow() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.said)
}

func (n *noticeLog) instructedNow() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.instructed)
}

// sayingTalk is a fakeTalk whose engine speaks words as written, as
// Deepgram's does; instructingTalk one whose model can be told what to say,
// as GPT-Live's.
type (
	sayingTalk struct {
		*fakeTalk
		log *noticeLog
	}
	instructingTalk struct {
		*fakeTalk
		log *noticeLog
	}
)

func (c sayingTalk) Say(ctx context.Context, text string) error { return c.log.say(ctx, text) }

func (c instructingTalk) Instruct(_ context.Context, text string) error {
	return c.log.instruct(text)
}

// noticeEngine is how a fake engine can give the room the notice.
type noticeEngine int

const (
	sayEngine      noticeEngine = iota // words as written
	instructEngine                     // its model told
	plainEngine                        // neither: its model gets the words as context
)

// gatedWriter files each issue once gate, if set, is closed. With made set,
// each issue's key is the next of its project: GARDEN-1, then KITCHEN-2;
// else every key is TEST-9.
type gatedWriter struct {
	tools.Writer
	filed chan dispatch.NewIssue
	gate  chan struct{}
	made  *atomic.Int32
}

//nolint:gocritic // hugeParam: tools.Writer passes the issue by value.
func (w gatedWriter) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	if w.gate != nil {
		select {
		case <-w.gate:
		case <-ctx.Done():
			return dispatch.Created{}, ctx.Err()
		}
	}
	w.filed <- n
	key := "TEST-9"
	if w.made != nil {
		key = n.Project + "-" + strconv.Itoa(int(w.made.Add(1)))
	}
	return dispatch.Created{Key: key, Link: "dispatch://" + key}, nil
}

// yesAfterTheQuestion is a review that finds the room named GARDEN once the
// room said yes, "spot on" or the key after the question, and is unsure
// before it.
func yesAfterTheQuestion(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
	asked := false
	for _, s := range q.Conversation {
		words := strings.ToLower(s.Words)
		switch {
		case s.Speaker == "assistant" && s.Words == gardenQuestion:
			asked = true
		case asked && s.Speaker == "room" && (strings.Contains(words, "yes") || strings.Contains(words, "spot on") || strings.Contains(words, "garden")):
			return tools.ProjectNamed, nil
		}
	}
	return tools.ProjectUnsure, nil
}

// refusedAfterTheQuestion is a review that finds the room said no once it
// said "not" after the question, and is unsure before it.
func refusedAfterTheQuestion(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
	asked := false
	for _, s := range q.Conversation {
		switch {
		case s.Speaker == "assistant" && s.Words == gardenQuestion:
			asked = true
		case asked && s.Speaker == "room" && strings.Contains(strings.ToLower(s.Words), "not"):
			return tools.ProjectRefused, nil
		}
	}
	return tools.ProjectUnsure, nil
}

// countedSet is the function set, counting the loop's questions to it that
// can take the room's question: those made while the voice has not replied.
// An ask after its reply only looks for filings whose key it did not say.
// hold, if set, keeps each counted question from its answer until it is
// closed; readGate, if set, keeps each dispatch_read call from its result so.
// saying, if set, answers the check just before the loop speaks; said counts
// the notices with filings that the loop reports said.
type countedSet struct {
	*tools.Set
	asked    *atomic.Int32
	hold     chan struct{}
	readGate chan struct{}
	saying   func(tools.Notice) tools.Notice
	said     *atomic.Int32
}

func (c countedSet) Notice(session string, exchange int, t tools.Talk, replied bool) (tools.Notice, bool) {
	if !replied {
		c.asked.Add(1)
		if c.hold != nil {
			<-c.hold
		}
	}
	return c.Set.Notice(session, exchange, t, replied)
}

func (c countedSet) Saying(session string, t tools.Talk, n tools.Notice) tools.Notice {
	if c.saying != nil {
		return c.saying(n)
	}
	return c.Set.Saying(session, t, n)
}

func (c countedSet) Said(session string, n tools.Notice) {
	c.Set.Said(session, n)
	c.said.Add(1)
}

//nolint:gocritic // hugeParam: Tools.Run's contract passes the call by value.
func (c countedSet) Run(ctx context.Context, call tools.Call) tools.Result {
	if c.readGate != nil && call.Name == "dispatch_read" {
		select {
		case <-c.readGate:
		case <-ctx.Done():
		}
	}
	return c.Set.Run(ctx, call)
}

// noticeRig is a loop over the real function set and a fake engine, whose
// voice's first call for the garden gate got the question, which it said.
type noticeRig struct {
	*loopRig
	log    *noticeLog
	writer gatedWriter
	review func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) // yesAfterTheQuestion unless set
	c      *fakeTalk
	calls  int
	asked  atomic.Int32 // the loop's questions to the function set (Notice) that can take the question
	// askHold, readGate, saying and said are the function set's (countedSet).
	askHold, readGate chan struct{}
	saying            func(tools.Notice) tools.Notice
	said              atomic.Int32
}

func newNoticeRig(t *testing.T, engine noticeEngine, change func(*noticeRig)) *noticeRig {
	t.Helper()
	s := openNoticeRig(t, engine, change)
	if got := s.file(); got.Status != tools.StatusRefused || !strings.Contains(got.Output, gardenQuestion) {
		t.Fatalf("the first call: %+v; want the question", got)
	}
	s.c.say(t, gardenQuestion)
	return s
}

// openNoticeRig is a noticeRig whose voice has made no call yet.
func openNoticeRig(t *testing.T, engine noticeEngine, change func(*noticeRig)) *noticeRig {
	t.Helper()
	s := &noticeRig{log: &noticeLog{}, writer: gatedWriter{filed: make(chan dispatch.NewIssue, 4)}}
	if change != nil {
		change(s)
	}
	if s.review == nil {
		s.review = yesAfterTheQuestion
	}
	s.loopRig = newLoopRig(t, engine == instructEngine, func(cfg *LoopConfig, r *loopRig) {
		cfg.Tools = countedSet{tools.New(&tools.Config{Writer: s.writer, Store: filingStore{}, RequestStands: standsToAll, NamesProject: s.review,
			ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }}), &s.asked, s.askHold, s.readGate, s.saying, &s.said}
		switch engine {
		case sayEngine:
			r.voice.wrap = func(c *fakeTalk) Conversation { return sayingTalk{c, s.log} }
		case instructEngine:
			r.voice.wrap = func(c *fakeTalk) Conversation { return instructingTalk{c, s.log} }
		}
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the loop's log: %q", s.logsNow())
		}
	})
	s.c = s.wake("the garden gate sticks. Please file an issue.")
	return s
}

// send hands the loop the voice's next call for the gate.
func (s *noticeRig) send() {
	s.t.Helper()
	s.calls++
	if !s.c.send(fileIssueIn(s.loopRig, "c"+strconv.Itoa(s.calls), "GARDEN", "The gate sticks")) {
		s.t.Fatal("the loop did not take the call")
	}
}

// file is the voice's next call for the gate, and what its voice was told.
func (s *noticeRig) file() tools.Result {
	s.t.Helper()
	n := len(s.c.answersNow())
	s.send()
	eventually(s.t, "the voice's answer", func() bool { return len(s.c.answersNow()) > n })
	return s.c.answersNow()[n].result
}

// quietNow runs the clock past the exchange's quiet once the loop's sounds,
// the wake's among them, have ended: they play in real time while the clock
// jumps, and the loop says no notice over a sound.
func (s *noticeRig) quietNow() {
	s.t.Helper()
	waitSounds(s.t, s.l)
	s.quiet()
}

// logsWith is how many log lines hold part.
func (s *noticeRig) logsWith(part string) int {
	n := 0
	for _, line := range s.logsNow() {
		if strings.Contains(line, part) {
			n++
		}
	}
	return n
}

// noNotice fails if the engine was asked to say or told anything, or the
// error sound played, once the loop's sounds have ended.
func (s *noticeRig) noNotice(what string) {
	s.t.Helper()
	waitSounds(s.t, s.l)
	if said, told, sounds := s.log.saidNow(), s.log.instructedNow(), s.count("error_sound"); len(said)+len(told)+sounds != 0 {
		s.t.Fatalf("%s: said %q, told %q, %d error sounds; want none", what, said, told, sounds)
	}
}

// TestTheRoomHearsThatNothingWasFiledAfterAnAnswerTheVoiceLetPass fails if,
// after the room answered the question and the voice made no call and said
// nothing, the room does not hear, when the exchange would end for quiet and
// on an engine that speaks words as written, exactly that nothing was filed
// and that the project's key files it; if the exchange ends then instead of
// going on as after an answer; or if, after it, a yes files the issue or the
// key does not file it once. The notice has one log line and no error sound.
func TestTheRoomHearsThatNothingWasFiledAfterAnAnswerTheVoiceLetPass(t *testing.T) {
	runParallel(t)
	s := newNoticeRig(t, sayEngine, nil)
	s.hear("Spot on.", true)
	s.quietNow()
	eventually(t, "the notice", func() bool { return len(s.log.saidNow()) > 0 })
	if said := s.log.saidNow(); !slices.Equal(said, []string{gardenNotice}) {
		t.Fatalf("said %q; want %q once", said, gardenNotice)
	}
	if !s.exchangeOpen() {
		t.Fatal("the exchange ended at the notice; want it to go on as after an answer")
	}
	s.c.say(t, gardenNotice)
	s.hear("Yes.", true)
	if got := s.file(); len(s.writer.filed) != 0 || !keyAskedFor(got.Output) {
		t.Fatalf("a yes after the notice: %+v, %d filed; want nothing filed and the key asked for", got, len(s.writer.filed))
	}
	// The key said within echoHold of Wispr's words, which hold it too, can
	// be Wispr's own heard back, and does not count as the room's. The rig's
	// words were said up to a second before their result.
	s.clock.Advance(echoHold + time.Second)
	s.hear("Garden.", true)
	if got := s.file(); got.Status != tools.StatusOK || len(s.writer.filed) != 1 {
		t.Fatalf("the key after the notice: %+v, %d filed; want it filed once", got, len(s.writer.filed))
	}
	waitSounds(t, s.l)
	if n, sounds := s.logsWith("the loop said that nothing was filed"), s.count("error_sound"); n != 1 || sounds != 0 {
		t.Errorf("%d log lines of the notice, %d error sounds; want one line, no sound", n, sounds)
	}
}

// TestTheNoticeComesOnceForEachQuestion fails if the exchange does not end
// 10 s after the notice's words when the room's next words get no answer
// either, or if the room hears the notice again.
func TestTheNoticeComesOnceForEachQuestion(t *testing.T) {
	runParallel(t)
	s := newNoticeRig(t, sayEngine, nil)
	s.hear("Spot on.", true)
	s.quietNow()
	eventually(t, "the notice", func() bool { return len(s.log.saidNow()) > 0 })
	s.c.say(t, gardenNotice)
	s.hear("Hmm, okay.", true)
	s.clock.Advance(ExchangeQuietWait - 100*time.Millisecond)
	if !s.exchangeOpen() {
		t.Fatal("the exchange ended within 10 s of the room's words after the notice")
	}
	s.clock.Advance(200 * time.Millisecond)
	eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
	if said := s.log.saidNow(); len(said) != 1 {
		t.Fatalf("said %q; want the notice once", said)
	}
}

// TestNoNoticeWithoutAnAnswerTheVoiceLetPass fails if the room hears a notice,
// or the error sound plays, when the voice spoke after the room's answer,
// when the room said nothing after the question (the exchange then ends at
// its quiet, as with no notice), or when the exchange ended before its quiet:
// a pause, the voice turned off, the session's end or a delete. It fails too
// if the function set is asked then, also when the voice was turned off and
// the loop learns it only at the quiet: asking takes the question, and from
// then on only the key files, which the room never heard.
func TestNoNoticeWithoutAnAnswerTheVoiceLetPass(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		after func(s *noticeRig)
	}{
		{"the voice spoke after the answer", func(s *noticeRig) { s.hear("Spot on.", true); s.c.say(s.t, "Okay.") }},
		{"the room said nothing after the question", func(*noticeRig) {}},
		{"a pause", func(s *noticeRig) { s.hear("Spot on.", true); s.closeGate() }},
		{"the voice turned off", func(s *noticeRig) { s.hear("Spot on.", true); s.setEnabled(false) }},
		{"the voice turned off, the loop not told yet", func(s *noticeRig) {
			s.hear("Spot on.", true)
			s.mu.Lock()
			s.enabled = false
			s.mu.Unlock()
		}},
		{"the session's end", func(s *noticeRig) { s.hear("Spot on.", true); s.endSession() }},
		{"a delete", func(s *noticeRig) { s.hear("Spot on.", true); s.l.SegmentsDeleted("sess-1") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newNoticeRig(t, sayEngine, nil)
			tc.after(s)
			s.quietNow()
			eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
			s.noNotice(tc.name)
			if n := s.asked.Load(); n != 0 {
				t.Fatalf("%s: the function set was asked %d times; want none", tc.name, n)
			}
		})
	}
}

// TestACallThatStartsAt9sStillFilesWithNoNotice fails if a call made 9 s
// after the room's yes, whose write takes past the 10 s quiet, files nothing,
// files twice, or lets the room hear a notice or the error sound.
func TestACallThatStartsAt9sStillFilesWithNoNotice(t *testing.T) {
	runParallel(t)
	gate := make(chan struct{})
	s := newNoticeRig(t, sayEngine, func(s *noticeRig) { s.writer.gate = gate })
	s.hear("Spot on.", true)
	s.clock.Advance(9 * time.Second)
	n := len(s.c.answersNow())
	s.send()
	for range 6 {
		s.clock.Advance(time.Second)
	}
	if !s.exchangeOpen() || len(s.c.answersNow()) != n {
		t.Fatalf("open %v, %d answers, while the write waits; want it open and no answer", s.exchangeOpen(), len(s.c.answersNow())-n)
	}
	close(gate)
	eventually(t, "the call's answer", func() bool { return len(s.c.answersNow()) > n })
	if got := s.c.answersNow()[n].result; got.Status != tools.StatusOK || len(s.writer.filed) != 1 {
		t.Fatalf("the call: %+v, %d filed; want it filed once", got, len(s.writer.filed))
	}
	s.c.say(t, "Filed as TEST-9.")
	waitSounds(t, s.l)
	s.endExchange()
	s.noNotice("a slow call that filed")
}

// TestARefusedNoticeIsTriedOnceMoreThenTheErrorSound fails if an engine's
// refusal of the notice ends it with nothing more: it is tried again at the
// next quiet, and a second refusal, or a failure, plays the error sound. A
// notice owed after a refusal is dropped once the voice has spoken. Each
// outcome has its log line.
func TestARefusedNoticeIsTriedOnceMoreThenTheErrorSound(t *testing.T) {
	runParallel(t)
	refused := ErrSayRefused
	for _, tc := range []struct {
		name        string
		errs        []error
		voiceSpeaks bool // the voice speaks after the first refusal
		says        int
		sounds      int
		line        string
	}{
		{"refused, then said", []error{refused}, false, 2, 0, "the loop said that nothing was filed"},
		{"refused twice", []error{refused, refused}, false, 2, 1, "the engine refused it twice"},
		{"the engine failed", []error{errors.New("the connection ended")}, false, 1, 1, "the engine failed"},
		{"refused, then the voice spoke", []error{refused}, true, 1, 0, "the voice spoke after the room's words"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newNoticeRig(t, sayEngine, func(s *noticeRig) { s.log.sayErrs = tc.errs })
			s.hear("Spot on.", true)
			s.quietNow()
			eventually(t, "the first try", func() bool { return len(s.log.saidNow()) > 0 })
			if tc.says == 2 || tc.voiceSpeaks {
				eventually(t, "the refusal's log line", func() bool { return s.logsWith("tried again at the next quiet") == 1 })
				if !s.exchangeOpen() {
					t.Fatal("the exchange ended at the refusal; want it open for the next try")
				}
				if tc.voiceSpeaks {
					s.c.say(t, "Which project do you mean?")
				}
				s.quietNow()
			}
			eventually(t, "the outcome's log line", func() bool { return s.logsWith(tc.line) == 1 })
			waitSounds(t, s.l)
			if said, sounds := s.log.saidNow(), s.count("error_sound"); len(said) != tc.says || sounds != tc.sounds {
				t.Fatalf("said %q, %d error sounds; want %d tries, %d sounds", said, sounds, tc.says, tc.sounds)
			}
		})
	}
}

// TestAQuietWhileTheEngineHasNotAnsweredTheNoticeAddsNoTry fails if the
// exchange's quiet, come while the engine has not yet said or refused the
// notice, tries it again or ends the exchange: a refusal of the one try is
// then taken for two, and the error sound plays with no second try.
func TestAQuietWhileTheEngineHasNotAnsweredTheNoticeAddsNoTry(t *testing.T) {
	runParallel(t)
	hold := make(chan struct{})
	s := newNoticeRig(t, sayEngine, func(s *noticeRig) { s.log.sayErrs, s.log.hold = []error{ErrSayRefused}, hold })
	s.hear("Spot on.", true)
	s.quietNow()
	eventually(t, "the first try", func() bool { return len(s.log.saidNow()) > 0 })
	s.quiet()
	if !s.exchangeOpen() {
		t.Fatal("the exchange ended while the engine had not answered the notice")
	}
	close(hold)
	eventually(t, "the refusal's log line", func() bool { return s.logsWith("tried again at the next quiet") == 1 })
	s.quietNow()
	eventually(t, "the second try's log line", func() bool { return s.logsWith("the loop said that nothing was filed") == 1 })
	waitSounds(t, s.l)
	if said, sounds := s.log.saidNow(), s.count("error_sound"); len(said) != 2 || sounds != 0 {
		t.Fatalf("said %q, %d error sounds; want two tries, no sound", said, sounds)
	}
}

// TestANoticeAnsweredAfterItsExchangeEndedPlaysNoSound fails if the error
// sound plays, or the notice is left to be tried again, when the engine
// refused the notice or failed only after its exchange had ended: the
// recording session ended, or the voice was turned off and the loop not yet
// told. The log says that the exchange had ended.
func TestANoticeAnsweredAfterItsExchangeEndedPlaysNoSound(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		err  error // what Say returns
		end  func(s *noticeRig)
	}{
		{"refused after the session's end", ErrSayRefused, func(s *noticeRig) { s.endSession() }},
		{"failed after the session's end", errors.New("the connection ended"), func(s *noticeRig) { s.endSession() }},
		{"refused after the voice was turned off, the loop not told yet", ErrSayRefused, func(s *noticeRig) {
			s.mu.Lock()
			s.enabled = false
			s.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hold := make(chan struct{})
			s := newNoticeRig(t, sayEngine, func(s *noticeRig) { s.log.sayErrs, s.log.hold = []error{tc.err}, hold })
			s.hear("Spot on.", true)
			s.quietNow()
			eventually(t, "the try", func() bool { return len(s.log.saidNow()) > 0 })
			tc.end(s)
			close(hold)
			eventually(t, "the log line", func() bool { return s.logsWith("its exchange has ended: no sound") == 1 })
			waitSounds(t, s.l)
			if said, sounds := s.log.saidNow(), s.count("error_sound"); len(said) != 1 || sounds != 0 {
				t.Fatalf("said %q, %d error sounds; want one try, no sound", said, sounds)
			}
		})
	}
}

// TestAModelThatCannotSayWordsAsWrittenIsToldThemAfterTheErrorSound fails if,
// on an engine with no way to speak words as written, the error sound does
// not play once and the model is not told to read the notice (Instructs, or
// Context on an engine with neither), or if the log line at the exchange's
// end does not say whether the model then said words, or that the words
// did not reach it.
func TestAModelThatCannotSayWordsAsWrittenIsToldThemAfterTheErrorSound(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name        string
		engine      noticeEngine
		modelSpeaks bool
		failed      error // what Instruct returns
		line        string
	}{
		{"instructs, the model said it", instructEngine, true, nil, "the model said words on the notice"},
		{"instructs, the model said nothing", instructEngine, false, nil, "the model said nothing on the notice"},
		{"instructs, the words did not reach the model", instructEngine, false, errors.New("the connection ended"), "did not reach the model (the connection ended)"},
		{"context, the model said nothing", plainEngine, false, nil, "the model said nothing on the notice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newNoticeRig(t, tc.engine, func(s *noticeRig) { s.log.instructErr = tc.failed })
			s.hear("Spot on.", true)
			s.quietNow()
			eventually(t, "the error sound", func() bool { return s.count("error_sound") == 1 })
			told := s.log.instructedNow
			if tc.engine == plainEngine {
				told = func() []string {
					var out []string
					for _, c := range s.c.contextsNow() {
						if strings.Contains(c, gardenNotice) {
							out = append(out, c)
						}
					}
					return out
				}
			}
			eventually(t, "the model told the notice", func() bool { return len(told()) == 1 })
			if got := told()[0]; !strings.Contains(got, "<say>"+gardenNotice+"</say>") {
				t.Fatalf("told %q; want the notice to read exactly", got)
			}
			if tc.failed != nil {
				// Instruct has returned; the loop takes its error under its
				// lock, and the exchange's end reads it.
				eventually(t, "the instruction's error taken", func() bool {
					s.l.mu.Lock()
					defer s.l.mu.Unlock()
					return s.l.ex != nil && s.l.ex.notice != nil && s.l.ex.notice.failed != nil
				})
			}
			if !s.exchangeOpen() {
				t.Fatal("the exchange ended at the notice; want it to go on as after an answer")
			}
			if tc.modelSpeaks {
				s.c.say(t, gardenNotice)
				s.clock.Advance(echoHold + time.Second)
				s.hear("Garden.", true)
				if got := s.file(); got.Status != tools.StatusOK || len(s.writer.filed) != 1 {
					t.Fatalf("the key after the notice: %+v, %d filed; want it filed once", got, len(s.writer.filed))
				}
				// The voice says the key, so the loop owes no filing's notice.
				s.c.say(t, "Filed as TEST-9.")
			}
			s.quietNow()
			eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
			if n := s.logsWith(tc.line); n != 1 {
				t.Errorf("%d log lines %q; want one: %q", n, tc.line, s.logsNow())
			}
			waitSounds(t, s.l)
			if said, sounds := s.log.saidNow(), s.count("error_sound"); len(said) != 0 || sounds != 1 {
				t.Errorf("said %q, %d error sounds; want none said, one sound", said, sounds)
			}
		})
	}
}

// TestTheLastLineAfterWisprsCountsAsTheAnswer fails if the last line with
// words, the room's or one that can be Wispr's own words heard back, does
// not count as the answer; or if a line with no words does, or any line
// before Wispr's last words.
func TestTheLastLineAfterWisprsCountsAsTheAnswer(t *testing.T) {
	line := func(seq int, speaker tools.Speaker, words string) *loopLine {
		return &loopLine{Line: tools.Line{Seq: seq, Speaker: speaker, Words: words}}
	}
	for _, tc := range []struct {
		name  string
		lines []*loopLine
		want  int
	}{
		{"the room's answer", []*loopLine{line(1, tools.SpeakerWispr, gardenQuestion), line(2, tools.SpeakerRoom, "Spot on.")}, 2},
		{"an echo after it", []*loopLine{line(1, tools.SpeakerWispr, gardenQuestion), line(2, tools.SpeakerRoom, "Spot on."), line(3, tools.SpeakerEcho, "the GARDEN project")}, 3},
		{"a line emptied after it", []*loopLine{line(1, tools.SpeakerRoom, "Spot on."), line(2, tools.SpeakerWispr, "")}, 1},
		{"Wispr spoke last", []*loopLine{line(1, tools.SpeakerRoom, "Spot on."), line(2, tools.SpeakerWispr, "Okay.")}, 0},
		{"Wispr spoke after an echo", []*loopLine{line(1, tools.SpeakerEcho, "Garden."), line(2, tools.SpeakerWispr, "Okay.")}, 0},
		{"only an echo after Wispr", []*loopLine{line(1, tools.SpeakerWispr, gardenQuestion), line(2, tools.SpeakerEcho, "Garden.")}, 2},
		{"no lines", nil, 0},
	} {
		if got := roomSpokeLast(&loopMeeting{lines: tc.lines}); got != tc.want {
			t.Errorf("%s: line %d; want %d", tc.name, got, tc.want)
		}
	}
}

// lastSpeaker is who said the open exchange's last line.
func (s *noticeRig) lastSpeaker() tools.Speaker {
	s.t.Helper()
	s.l.mu.Lock()
	var lines []*loopLine
	if s.l.ex != nil {
		lines = s.l.ex.meeting.lines
	}
	var speaker tools.Speaker
	if len(lines) > 0 {
		speaker = lines[len(lines)-1].Speaker
	}
	s.l.mu.Unlock()
	if len(lines) == 0 {
		s.t.Fatal("no open exchange with lines")
	}
	return speaker
}

// TestAKeySaidRightAfterWisprsWordsGetsTheNotice fails if the room hears no
// notice, or hears it twice, when it said the key alone right after Wispr's
// question, or after its sentence that only the key files, so that the line
// can be Wispr's own heard back, and the voice made no call; or if that line
// files the issue. The control: Wispr's words are the last line, and no
// notice comes.
func TestAKeySaidRightAfterWisprsWordsGetsTheNotice(t *testing.T) {
	runParallel(t)
	const keySentence = "Nothing was filed. Saying the project's key, GARDEN, files it there."
	for _, tc := range []struct {
		name   string
		review func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error)
		key    bool // the room says the key right after Wispr's last words
	}{
		{"after the question", nil, true},
		{"after the sentence that only the key files", refusedAfterTheQuestion, true},
		{"control: Wispr's words are the last line", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openNoticeRig(t, sayEngine, func(s *noticeRig) { s.review = tc.review })
			if got := s.file(); got.Status != tools.StatusRefused || !strings.Contains(got.Output, gardenQuestion) {
				t.Fatalf("the first call: %+v; want the question", got)
			}
			// The voice speaks a second after the room, so that an answer
			// heard back counts from its own time, not the room's line.
			s.clock.Advance(time.Second)
			s.c.say(t, gardenQuestion)
			if tc.review != nil {
				s.hear("Not that one.", true)
				if got := s.file(); !strings.Contains(got.Output, "the room said no") {
					t.Fatalf("the refusal: %+v; want the room's no", got)
				}
				s.clock.Advance(time.Second)
				s.c.say(t, "Nothing was filed.")
				if got := s.file(); !keyAskedFor(got.Output) {
					t.Fatalf("the next call: %+v; want the key", got)
				}
				s.c.say(t, keySentence)
			}
			if !tc.key {
				s.quietNow()
				eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
				s.noNotice("Wispr's words last")
				return
			}
			s.clock.Advance(500 * time.Millisecond)
			s.hear("Garden.", true)
			if got := s.lastSpeaker(); got != tools.SpeakerEcho {
				t.Fatalf("the key right after Wispr's words is speaker %d; want a line that can be Wispr's own", got)
			}
			s.quietNow()
			eventually(t, "the notice", func() bool { return len(s.log.saidNow()) > 0 })
			s.c.say(t, gardenNotice)
			if got := s.file(); len(s.writer.filed) != 0 || !keyAskedFor(got.Output) {
				t.Fatalf("a call after the notice: %+v, %d filed; want nothing filed and the key", got, len(s.writer.filed))
			}
			s.c.say(t, keySentence)
			s.quietNow()
			eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
			if said := s.log.saidNow(); !slices.Equal(said, []string{gardenNotice}) {
				t.Fatalf("said %q; want %q once", said, gardenNotice)
			}
		})
	}
}

// TestYesAndTheKeyRightAfterTheQuestionFile fails if "Yes, Garden." said
// right after Wispr's question, in the echo window, is not the room's line or
// does not file the issue once: fewer than 60% of its words are Wispr's. The
// control is "Garden." alone there, which can be Wispr's own heard back and
// files nothing.
func TestYesAndTheKeyRightAfterTheQuestionFile(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		room    string
		speaker tools.Speaker
		filed   int
	}{
		{"Yes, Garden.", tools.SpeakerRoom, 1},
		{"Garden.", tools.SpeakerEcho, 0},
	} {
		t.Run(tc.room, func(t *testing.T) {
			s := newNoticeRig(t, sayEngine, nil)
			s.clock.Advance(500 * time.Millisecond)
			s.hear(tc.room, true)
			if got := s.lastSpeaker(); got != tc.speaker {
				t.Fatalf("%q right after the question is speaker %d; want %d", tc.room, got, tc.speaker)
			}
			if got := s.file(); len(s.writer.filed) != tc.filed || (tc.filed == 1) != (got.Status == tools.StatusOK) {
				t.Fatalf("the call after %q: %+v, %d filed; want %d", tc.room, got, len(s.writer.filed), tc.filed)
			}
		})
	}
}

// TestAResultTheVoiceNeverSaidGetsTheNotice fails if the room hears no notice
// when the voice, sent to have the room say the key, made no call and said
// nothing, and the room said nothing after it either; or if it hears one when
// the voice said its line and the room is silent (the control).
func TestAResultTheVoiceNeverSaidGetsTheNotice(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name      string
		voiceSays bool
	}{
		{"the voice said nothing after the result", false},
		{"control: the voice said its line, and the room is silent", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newNoticeRig(t, sayEngine, func(s *noticeRig) { s.review = refusedAfterTheQuestion })
			s.hear("Not that one.", true)
			if got := s.file(); !strings.Contains(got.Output, "the room said no") {
				t.Fatalf("the call after the no: %s; want the no", got.Output)
			}
			if got := s.file(); !keyAskedFor(got.Output) {
				t.Fatalf("the next call: %s; want the key asked for", got.Output)
			}
			if tc.voiceSays {
				s.c.say(t, "Nothing was filed. Saying GARDEN files it there.")
			}
			s.quietNow()
			if tc.voiceSays {
				eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
				s.noNotice(tc.name)
				return
			}
			eventually(t, "the notice", func() bool { return len(s.log.saidNow()) > 0 })
			if said := s.log.saidNow(); !slices.Equal(said, []string{gardenNotice}) {
				t.Fatalf("said %q; want %q once", said, gardenNotice)
			}
		})
	}
}

// TestASpeechOfTheVoiceWhoseWordsHaveNotComeIsItsReply fails if the room
// hears a notice after a speech of the voice's that followed its answer, when
// the speech's words have not come as a line. The control is
// TestTheRoomHearsThatNothingWasFiledAfterAnAnswerTheVoiceLetPass: no speech.
func TestASpeechOfTheVoiceWhoseWordsHaveNotComeIsItsReply(t *testing.T) {
	runParallel(t)
	s := newNoticeRig(t, sayEngine, nil)
	s.hear("Spot on.", true)
	s.clock.Advance(500 * time.Millisecond)
	id := s.c.nextSpeech()
	if !s.c.send(TalkEvent{Kind: SpeechStarted, Speech: id}) || !s.c.send(TalkEvent{Kind: SpeechEnded, Speech: id}) {
		t.Fatal("the loop did not take the speech")
	}
	s.quietNow()
	eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
	s.noNotice("a speech with no words yet")
}

// TestASoundAtTheQuietDelaysTheNoticeAndDoesNotDropIt fails if a sound that
// plays where the exchange would end for quiet ends the exchange with nothing
// said, or if the notice does not come once the sound has ended and the loop
// looks again, loopCheckEvery later.
func TestASoundAtTheQuietDelaysTheNoticeAndDoesNotDropIt(t *testing.T) {
	runParallel(t)
	s := newNoticeRig(t, sayEngine, nil)
	s.hear("Spot on.", true)
	waitSounds(t, s.l)
	s.l.mu.Lock()
	s.l.playLocked(make([]byte, 2*24000), func(monoclock.Stamp) {}) // 1 s of silence, played in real time
	s.l.mu.Unlock()
	s.quiet()
	if said := s.log.saidNow(); !s.exchangeOpen() || len(said) != 0 {
		t.Fatalf("open %v, said %q while the sound played; want it open and nothing said yet", s.exchangeOpen(), said)
	}
	waitSounds(t, s.l)
	s.clock.Advance(loopCheckEvery)
	eventually(t, "the notice", func() bool { return len(s.log.saidNow()) > 0 })
	if said := s.log.saidNow(); !slices.Equal(said, []string{gardenNotice}) {
		t.Fatalf("said %q; want %q once", said, gardenNotice)
	}
}

// TestASoundThatGoesOnDelaysTheNoticeAMinuteAtMost fails if a sound that
// plays on past loopWorkWait after the last speech holds the notice back for
// good, or lets it be said before then: the function set has taken the
// question once it said yes, and only the key files the issue from then on.
func TestASoundThatGoesOnDelaysTheNoticeAMinuteAtMost(t *testing.T) {
	runParallel(t)
	s := newNoticeRig(t, sayEngine, nil)
	s.hear("Spot on.", true)
	waitSounds(t, s.l)
	s.l.mu.Lock()
	s.l.playLocked(make([]byte, 2*24000*120), func(monoclock.Stamp) {}) // 2 min of silence, played in real time
	s.l.mu.Unlock()
	s.quiet() // 10.1 s after the room's words
	for range 48 {
		s.clock.Advance(time.Second)
	}
	s.l.mu.Lock()
	tries := -1
	if ex := s.l.ex; ex != nil && ex.notice != nil {
		tries = ex.notice.tries
	}
	s.l.mu.Unlock()
	if tries != 0 {
		t.Fatalf("58.1 s after the room's words: %d tries of the notice (-1: none owed); want it owed and not tried", tries)
	}
	eventually(t, "the notice", func() bool {
		s.clock.Advance(time.Second)
		return len(s.log.saidNow()) > 0
	})
	if said := s.log.saidNow(); !slices.Equal(said, []string{gardenNotice}) {
		t.Fatalf("said %q; want %q once", said, gardenNotice)
	}
}

// TestAnEngineThatNeverAnswersTheNoticeLetsTheExchangeEnd fails if the
// exchange stays open for good, or the loop tries the notice again, when the
// engine neither says nor refuses it and does not heed Say's context.
func TestAnEngineThatNeverAnswersTheNoticeLetsTheExchangeEnd(t *testing.T) {
	runParallel(t)
	deaf := make(chan struct{})
	s := newNoticeRig(t, sayEngine, func(s *noticeRig) { s.log.deaf = deaf })
	t.Cleanup(func() { close(deaf) }) // before the loop closes, as cleanups run last first
	s.hear("Spot on.", true)
	s.quietNow()
	eventually(t, "the first try", func() bool { return len(s.log.saidNow()) > 0 })
	eventually(t, "the exchange's end", func() bool {
		s.clock.Advance(time.Second)
		return !s.exchangeOpen()
	})
	if said := s.log.saidNow(); len(said) != 1 {
		t.Fatalf("said %q; want one try", said)
	}
}

// TestNoNoticeWhileTheVoiceWaitsForAnEarlierCallsAnswer fails if the room
// hears a notice, or the error sound plays, or the function set is asked,
// while the voice has not had the answer of a call of an earlier exchange: on
// a voice that keeps its session, an answer that comes while a later exchange
// is open waits for that exchange's end, and the voice can say it then.
// Asking takes the question, and from then on only the key files, which the
// room never heard.
func TestNoNoticeWhileTheVoiceWaitsForAnEarlierCallsAnswer(t *testing.T) {
	runParallel(t)
	gate := make(chan struct{})
	var reviews atomic.Int32
	s := newNoticeRig(t, instructEngine, func(s *noticeRig) {
		s.review = func(ctx context.Context, _ *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			if reviews.Add(1) > 1 {
				select {
				case <-gate:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return tools.ProjectUnsure, nil
		}
	})
	s.hear("Hmm.", true)
	n := len(s.c.answersNow())
	s.send()
	s.endExchange() // its voice worked a minute with no speech
	s.hear("Wispr, are you there?", true)
	eventually(t, "the next exchange", s.exchangeOpen)
	close(gate)
	eventually(t, "the answer kept back for the exchange's end", func() bool {
		s.l.mu.Lock()
		defer s.l.mu.Unlock()
		return s.l.ex != nil && s.l.ex.talk != nil && len(s.l.ex.talk.keptBack) == 1
	})
	s.hear("Spot on.", true)
	s.quietNow()
	eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
	s.noNotice("an answer the voice has not had")
	if asked := s.asked.Load(); asked != 0 {
		t.Fatalf("the function set was asked %d times; want none", asked)
	}
	eventually(t, "the kept answer", func() bool { return len(s.c.answersNow()) > n })
	if got := s.c.answersNow()[n].result; got.Status != tools.StatusRefused || len(s.writer.filed) != 0 {
		t.Fatalf("the kept answer: %+v, %d filed; want a refusal", got, len(s.writer.filed))
	}
}

// TestNoNoticeWhileTheVoiceWaitsForACallMadeAsTheSetIsAsked fails if the
// room hears the notice, or the error sound plays, when the voice made a call
// while the function set was asked, and the call still ran when the set said
// yes: the call is the voice's reply.
func TestNoNoticeWhileTheVoiceWaitsForACallMadeAsTheSetIsAsked(t *testing.T) {
	runParallel(t)
	hold, gate := make(chan struct{}), make(chan struct{})
	s := newNoticeRig(t, sayEngine, func(s *noticeRig) { s.askHold, s.readGate = hold, gate })
	s.hear("Spot on.", true)
	waitSounds(t, s.l)
	moved := make(chan struct{})
	go func() {
		defer close(moved)
		s.quiet()
	}()
	eventually(t, "the question to the function set", func() bool { return s.asked.Load() == 1 })
	n := len(s.c.answersNow())
	s.c.call(t, "r1", time.Time{})
	close(hold)
	<-moved
	eventually(t, "the log line of the dropped notice", func() bool { return s.logsWith("the voice called after the room's words") == 1 })
	close(gate)
	eventually(t, "the call's answer", func() bool { return len(s.c.answersNow()) > n })
	s.endExchange()
	waitSounds(t, s.l)
	if said, sounds := s.log.saidNow(), s.count("error_sound"); len(said) != 0 || sounds != 0 {
		t.Fatalf("said %q, %d error sounds; want none", said, sounds)
	}
}

// TestNoNoticeAfterWhatCameWhileTheSetWasAsked fails if the room hears the
// notice, or the error sound plays, when something the function set's yes
// cannot see came while the set was asked: the voice began to speak; it
// spoke with no words; it spoke, and then the room spoke again; the voice
// was turned off and the loop had not yet seen it; the recording session
// ended; or the session was deleted while a kept conversation's exchange
// went on. The log says why no notice came.
func TestNoNoticeAfterWhatCameWhileTheSetWasAsked(t *testing.T) {
	runParallel(t)
	spoke, ended := "the voice spoke after the room's words", "its conversation ended"
	for _, tc := range []struct {
		name   string
		engine noticeEngine
		during func(s *noticeRig)
		logged string
	}{
		{"the voice began to speak", sayEngine, func(s *noticeRig) { s.c.startSpeaking(s.t) }, spoke},
		{"the voice spoke with no words", sayEngine, func(s *noticeRig) { s.c.endSpeaking(s.t, s.c.startSpeaking(s.t)) }, spoke},
		{"the voice spoke, then the room", sayEngine, func(s *noticeRig) {
			s.c.say(s.t, "Sure.")
			s.c.barrier(s.t)
			s.hear("Thanks.", true)
		}, spoke},
		{"the voice turned off, the loop not told yet", sayEngine, func(s *noticeRig) {
			s.mu.Lock()
			s.enabled = false
			s.mu.Unlock()
		}, ended},
		{"the session's end", sayEngine, func(s *noticeRig) { s.endSession() }, "the exchange ended before the loop could say"},
		{"the session deleted, its kept conversation's exchange open", instructEngine, func(s *noticeRig) {
			s.mu.Lock()
			id := s.session
			s.mu.Unlock()
			s.l.SessionsDeleted([]string{id})
		}, spoke},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hold := make(chan struct{})
			s := newNoticeRig(t, tc.engine, func(s *noticeRig) { s.askHold = hold })
			s.hear("Spot on.", true)
			waitSounds(t, s.l)
			moved := make(chan struct{})
			go func() {
				defer close(moved)
				s.quiet()
			}()
			eventually(t, "the question to the function set", func() bool { return s.asked.Load() == 1 })
			tc.during(s)
			s.c.barrier(t)
			close(hold)
			<-moved
			s.c.stopTone()
			eventually(t, "the log line of no notice", func() bool { return s.logsWith(tc.logged) == 1 })
			s.noNotice(tc.name)
		})
	}
}

// TestWordsOfTheVoiceBeforeItsAnswerAreNoReply fails if the room hears no
// notice, or hears it twice, when the voice said words before its file_issue
// call, such as "Let me check.", got the question to ask, and said nothing
// after it; or if it hears one when the voice said words after the answer: in
// a speech that began after it, with or without its words come, or in words
// of one speech that ran on over the answer into the question, one line,
// also when another call's answer came after them.
func TestWordsOfTheVoiceBeforeItsAnswerAreNoReply(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		run     func(s *noticeRig) tools.Result // the voice's words and its call
		notices int
	}{
		{"words, the answer, silence", func(s *noticeRig) tools.Result {
			s.clock.Advance(time.Second) // the voice's words come after the wake's
			s.c.say(s.t, "Let me check.")
			s.clock.Advance(time.Second)
			return s.file()
		}, 1},
		{"words, the answer, the question", func(s *noticeRig) tools.Result {
			s.c.say(s.t, "Let me check.")
			s.clock.Advance(time.Second)
			got := s.file()
			s.c.say(s.t, gardenQuestion)
			return got
		}, 0},
		{"words, the answer, a speech whose words have not come", func(s *noticeRig) tools.Result {
			s.c.say(s.t, "Let me check.")
			s.clock.Advance(time.Second)
			got := s.file()
			id := s.c.nextSpeech()
			if !s.c.send(TalkEvent{Kind: SpeechStarted, Speech: id}) || !s.c.send(TalkEvent{Kind: SpeechEnded, Speech: id}) {
				s.t.Fatal("the loop did not take the speech")
			}
			return got
		}, 0},
		{"words that run on over the answer into the question", func(s *noticeRig) tools.Result {
			return s.runOn()
		}, 0},
		{"words that run on into the question, then another call's answer", func(s *noticeRig) tools.Result {
			got := s.runOn()
			n := len(s.c.answersNow())
			s.c.call(s.t, "r1", time.Time{})
			eventually(s.t, "the other call's answer", func() bool { return len(s.c.answersNow()) > n })
			return got
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openNoticeRig(t, sayEngine, nil)
			if got := tc.run(s); !strings.Contains(got.Output, gardenQuestion) {
				t.Fatalf("the call: %+v; want the question", got)
			}
			s.quietNow()
			if tc.notices == 0 {
				eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
				s.noNotice(tc.name)
				return
			}
			eventually(t, "the notice", func() bool { return len(s.log.saidNow()) > 0 })
			s.c.say(t, gardenNotice)
			s.quietNow()
			eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
			if said := s.log.saidNow(); !slices.Equal(said, []string{gardenNotice}) {
				t.Fatalf("said %q; want %q once", said, gardenNotice)
			}
		})
	}
}

// runOn is one speech of the voice that says "Let me check.", makes the call
// for the gate, and goes on, once it has the answer, into the question: its
// words are one line. It returns the call's answer.
func (s *noticeRig) runOn() tools.Result {
	s.t.Helper()
	id := s.c.startSpeaking(s.t)
	if !s.c.send(TalkEvent{Kind: Said, Text: "Let me check.", Speech: id}) {
		s.t.Fatal("the loop did not take the speech's words")
	}
	s.clock.Advance(time.Second)
	got := s.file()
	if !s.c.send(TalkEvent{Kind: Said, Text: " " + gardenQuestion, Speech: id}) {
		s.t.Fatal("the loop did not take the speech's words")
	}
	s.c.endSpeaking(s.t, id)
	s.l.mu.Lock()
	lines := s.l.ex.meeting.lines
	last := lines[len(lines)-1].Line
	s.l.mu.Unlock()
	if last.Speaker != tools.SpeakerWispr || !strings.HasPrefix(last.Words, "Let me check.") || !strings.HasSuffix(last.Words, gardenQuestion) {
		s.t.Fatalf("the last line is %+v; want the speech's words, Wispr's, in one line", last)
	}
	return got
}
