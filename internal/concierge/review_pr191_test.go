package concierge

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Sol's second review of #191 at 308ad445
// (https://github.com/sjawhar/ghost-wispr/pull/191#pullrequestreview-6051999112),
// from Sol's probe: a barge-in renumbered the question it began.

// cutSpeaker is r7Speaker that reports a voice speech's start and its cut,
// as the speaker output does, queued until FlushSpeech delivers them.
// slowDrain, when set, is how much longer each playback's Drain takes: a
// speaker still playing out what the voice queued, as on a loaded machine
// (dispatch://INFRA-6969).
type cutSpeaker struct {
	r7Speaker
	eventMu   sync.Mutex
	fn        func(audio.SpeechEvent)
	queue     []audio.SpeechEvent
	active    *cutPlayback
	slowDrain atomic.Int64 // a time.Duration
}

type cutPlayback struct {
	voice.Playback
	s       *cutSpeaker
	input   string
	owner   any
	started bool
}

func (s *cutSpeaker) Begin(input string, owner any) voice.Playback {
	return &cutPlayback{Playback: s.r7Speaker.Begin(input, owner), s: s, input: input, owner: owner}
}

func (p *cutPlayback) Write(ctx context.Context, frame []byte, format audio.AudioFormat) error {
	if err := p.Playback.Write(ctx, frame, format); err != nil {
		return err
	}
	if p.input == audio.InputVoice {
		p.s.eventMu.Lock()
		defer p.s.eventMu.Unlock()
		if !p.started {
			p.started, p.s.active = true, p
			p.s.queue = append(p.s.queue, audio.SpeechEvent{Input: p.input, Owner: p.owner, Started: true, At: time.Now()})
		}
	}
	return nil
}

// Drain is the playback's Drain, slowDrain later.
func (p *cutPlayback) Drain(ctx context.Context) error {
	time.Sleep(time.Duration(p.s.slowDrain.Load()))
	return p.Playback.Drain(ctx)
}

func (s *cutSpeaker) Cancel(input string) {
	s.r7Speaker.Cancel(input)
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	if input == audio.InputVoice && s.active != nil {
		s.queue = append(s.queue, audio.SpeechEvent{Input: input, Owner: s.active.owner, Cancelled: true, At: time.Now()})
		s.active = nil
	}
}

func (s *cutSpeaker) OnSpeech(fn func(audio.SpeechEvent)) func() {
	s.eventMu.Lock()
	defer s.eventMu.Unlock()
	s.fn = fn
	return func() {}
}

func (s *cutSpeaker) FlushSpeech() {
	s.eventMu.Lock()
	queue, fn := s.queue, s.fn
	s.queue = nil
	s.eventMu.Unlock()
	for _, e := range queue {
		fn(e)
	}
}

// cutDriver opens r7Voice sessions as a voice that drives its own turn, and
// hands each to the test.
type cutDriver struct {
	r7Voice
	opened chan *cutSession
}

type cutSession struct {
	*r7Session
	x voice.Exchange
}

func (*cutDriver) DrivesTurn() bool { return true }

func (d *cutDriver) Open(ctx context.Context, x *voice.Exchange) (voice.Session, error) {
	base, err := d.r7Voice.Open(ctx, x)
	if err != nil {
		return nil, err
	}
	s := &cutSession{r7Session: base.(*r7Session), x: *x}
	d.opened <- s
	return s, nil
}

// turnsSeen is a Concierge that keeps the exchange of each Heard and Answer,
// and the words each Heard was given: a handed turn's late words come with
// its AskerTurn cleared (Sol's eleventh review of #191).
type turnsSeen struct {
	*Concierge
	mu              sync.Mutex
	heard, answered []voice.Exchange
	heardWords      []string
}

func (c *turnsSeen) Heard(ctx context.Context, x *voice.Exchange, words string) {
	c.mu.Lock()
	c.heard = append(c.heard, *x)
	c.heardWords = append(c.heardWords, words)
	c.mu.Unlock()
	c.Concierge.Heard(ctx, x, words)
}

func (c *turnsSeen) Answer(ctx context.Context, x *voice.Exchange, words string, say voice.SayFunc) error {
	c.mu.Lock()
	c.answered = append(c.answered, *x)
	c.mu.Unlock()
	return c.Concierge.Answer(ctx, x, words, say)
}

// turns are the turn numbers of the Heard calls whose words are a start of
// words, and of every answer.
func (c *turnsSeen) turns(words string) (heard, answered []uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.heard {
		if said := c.heardWords[i]; said != "" && strings.HasPrefix(words, strings.TrimRight(said, "?")) {
			heard = append(heard, c.heard[i].Turn)
		}
	}
	for i := range c.answered {
		answered = append(answered, c.answered[i].Turn)
	}
	return heard, answered
}

// cutRig is a real Supervisor over a real Concierge, with a voice that
// drives its own turn and a speaker that reports its speech and its cuts, as
// Sol's probes of #191 drive them: ABC-12, "Realtime voice budget", held by
// the live session agent-7, is every search's one clear match.
type cutRig struct {
	*rig
	seen    *turnsSeen
	speaker *cutSpeaker
	sup     *voice.Supervisor
	sess    *cutSession
	driver  *cutDriver
	// wakeEnd is when the exchange's opening question's last word ended,
	// by capture: the position of its UtteranceEnd.
	wakeEnd time.Time
}

// newCutRig opens an exchange with "Wispr, what is happening with ABC-12?";
// the model answers with turns.
func newCutRig(t *testing.T, turns ...[]*genai.GenerateContentResponse) *cutRig {
	t.Helper()
	return newCutRigOpening(t, []string{"Wispr, what is happening with ABC-12?"}, true, turns...)
}

// newCutRigOpening is newCutRig opening with finals, each a final result;
// each ends its utterance when endpoints, else the last alone.
func newCutRigOpening(t *testing.T, finals []string, endpoints bool, turns ...[]*genai.GenerateContentResponse) *cutRig {
	t.Helper()
	r := &cutRig{rig: newRig(t), speaker: &cutSpeaker{}}
	t.Cleanup(r.concierge.Stop)
	heldIssue(r.rig, "session", false)
	r.records.mu.Lock()
	r.records.hits = []dispatch.SearchHit{{Kind: "issue", IssueKey: "ABC-12", Title: "Realtime voice budget", Score: 0.9}}
	r.records.kwHits = slices.Clone(r.records.hits)
	r.records.searchDelay, r.records.kwDelay = 5*time.Millisecond, 5*time.Millisecond
	r.records.mu.Unlock()
	r.model.turns = turns
	r.seen = &turnsSeen{Concierge: r.concierge}
	driver := &cutDriver{opened: make(chan *cutSession, 1)}
	r.driver = driver
	r.sup = voice.NewSupervisor(&voice.SupervisorConfig{
		Voice:        func() (voice.Voice, error) { return driver, nil },
		Concierge:    r.seen,
		Speaker:      r.speaker,
		WakePhrases:  []string{"Wispr"},
		ProjectKeys:  func() []string { return []string{"ABC", "XYZ", "DEF", "INFRA"} },
		TakeBack:     TakeBack,
		Session:      func() string { return "meeting-1" },
		Red:          func() bool { return true },
		IdleWait:     time.Minute,
		FollowUpWait: time.Minute,
		Logf:         t.Logf,
	})
	t.Cleanup(r.sup.Close)
	for i, final := range finals {
		r.wakeEnd = r.hearEnding(final, true, endpoints || i == len(finals)-1, nil)
	}
	select {
	case r.sess = <-driver.opened:
	case <-time.After(r7Deadline):
		t.Fatal("no voice opened")
	}
	return r
}

// hear delivers a result of text, its words captured at at, or 0.2 s apart
// up to now when at is nil; a final one ends the utterance (speech_final).
// It returns when its last word ended, by capture.
func (r *cutRig) hear(text string, final bool, at []time.Time) time.Time {
	return r.hearEnding(text, final, final, at)
}

// hearEnding is hear, the result ending its utterance when speechFinal.
func (r *cutRig) hearEnding(text string, final, speechFinal bool, at []time.Time) time.Time {
	words := strings.Fields(text)
	if at == nil {
		now := time.Now()
		for i := range words {
			at = append(at, now.Add(time.Duration(i+1-len(words))*200*time.Millisecond))
		}
	}
	tr := voice.Transcript{Text: text, IsFinal: final, SpeechFinal: speechFinal, GateOpen: true, At: time.Now()}
	for i, w := range words {
		word := voice.Word{Text: w, Start: float64(i) * 0.2, End: float64(i)*0.2 + 0.15}
		if i < len(at) {
			word.At = at[i]
		}
		tr.Words = append(tr.Words, word)
	}
	r.sup.OnTranscript(&tr)
	return tr.Words[len(tr.Words)-1].At.Add(150 * time.Millisecond)
}

// answer runs the vendor's answer tool for question, and returns its result.
func (r *cutRig) answer(t *testing.T, id, question string) voice.AnswerResult {
	t.Helper()
	args, _ := json.Marshal(voice.AnswerArgs{Question: question})
	raw, err := r.sess.x.Tools.Run(t.Context(), voice.ToolCall{ID: id, Name: voice.AnswerTool, Args: args})
	if err != nil {
		t.Fatal(err)
	}
	var out voice.AnswerResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// speak makes the voice speak, and returns when.
func (r *cutRig) speak(t *testing.T) time.Time {
	t.Helper()
	if err := r.sess.x.Out.Begin().Write(t.Context(), make([]byte, 640), audio.AudioFormat{}); err != nil {
		t.Fatal(err)
	}
	r.speaker.FlushSpeech()
	return time.Now()
}

// TestABargeInKeepsItsTurnAcrossTheCut (Sol's second review of #191): a
// person who talks over a voice that drives its own turn cuts it, and goes on
// past the speaker's report of the cut. The vendor asks for the answer to the
// whole question before its final result comes. That final continues the
// turn the interruption began, since the utterance had not ended: it carries
// the answer's number, so its read-ahead reads nothing. On 308ad445 the
// final took a new number. Controls: a final whose words were all said
// before the cut keeps the number too; an utterance after the voice spoke
// again takes the next one.
func TestABargeInKeepsItsTurnAcrossTheCut(t *testing.T) {
	const prefix = "what is happening with realtime voice"
	const question = prefix + " budget"
	for _, tc := range []struct {
		name     string
		afterCut bool
	}{
		{"the final continues past the cut", true},
		{"control: the final's words were all said before the cut", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCutRig(t,
				[]*genai.GenerateContentResponse{chunk(text("ABC-12 is in progress."))},
				[]*genai.GenerateContentResponse{chunk(call("model", "search_issues", map[string]any{"query": "voice budget"}, ""))},
				[]*genai.GenerateContentResponse{chunk(text("ABC-12 is in progress."))},
			)
			r.answer(t, "first", "")
			began := r.speak(t) // the voice speaks its answer
			time.Sleep(100 * time.Millisecond)
			at := make([]time.Time, len(strings.Fields(question)))
			for i := range at {
				at[i] = began.Add(time.Duration(i+1) * 10 * time.Millisecond)
			}
			r.hear(prefix, false, at) // talks over the voice: a barge-in
			r.speaker.FlushSpeech()   // the speaker's report of the cut, before the final
			if tc.afterCut {
				at[len(at)-1] = time.Now() // the question's last word, after the cut
			}
			r.answer(t, "interrupted", question) // the vendor asks before the final
			r.hear(question+"?", true, at)
			time.Sleep(150 * time.Millisecond)
			heard, answered := r.seen.turns(question)
			if len(answered) != 2 || len(heard) < 2 || slices.ContainsFunc(heard, func(n uint64) bool { return n != answered[1] }) {
				t.Errorf("the question's Heard calls carry turns %v, its answer %v; want one number, the answer's", heard, answered)
			}
			// Control: once the voice spoke again, the room's next words are
			// the next turn.
			next := r.speak(t)
			const later = "and when does it ship"
			r.hear(later, false, []time.Time{next.Add(10 * time.Millisecond), next.Add(20 * time.Millisecond), next.Add(30 * time.Millisecond), next.Add(40 * time.Millisecond), next.Add(50 * time.Millisecond)})
			if heard, _ := r.seen.turns(later); len(heard) != 1 || heard[0] != answered[1]+1 {
				t.Errorf("an utterance after the voice spoke again carries turns %v, want %d", heard, answered[1]+1)
			}
		})
	}
}

// TestASeparateQuestionAfterACutIsItsOwnTurn (Sol's third review of #191 at
// 71615902): a question that talks over the voice, ends its utterance and is
// answered is one turn; a separate question said after it, with no wake
// phrase and no playback between, is the next turn: its words are its own,
// and its number is the next, as on main. On 71615902 it was glued to the
// first under that number. Controls: the same question said over the voice
// speaking again, or with the wake phrase.
func TestASeparateQuestionAfterACutIsItsOwnTurn(t *testing.T) {
	const first, second = "what is happening with realtime voice budget?", "what is happening with the microphone rollout?"
	for _, tc := range []struct {
		name, said string
		speaks     bool // the voice speaks again before the second question
	}{
		{"no playback since the cut", second, false},
		{"control: said over the voice speaking again", second, true},
		{"control: said with the wake phrase", "Wispr, " + second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCutRig(t,
				[]*genai.GenerateContentResponse{chunk(text("ABC-12 is in progress."))},
				[]*genai.GenerateContentResponse{chunk(text("ABC-12 is in progress."))},
			)
			r.answer(t, "first", "")
			r.speak(t)
			time.Sleep(time.Second) // the question is said over the voice, its words 0.2 s apart
			r.hear(first, true, nil)
			r.speaker.FlushSpeech() // the speaker's report of the cut
			r.answer(t, "interrupted", first)
			if tc.speaks {
				r.speak(t)
			}
			time.Sleep(150 * time.Millisecond)
			time.Sleep(time.Second) // a silence, then the second question's words
			r.hear(tc.said, true, nil)
			r.speaker.FlushSpeech()
			time.Sleep(150 * time.Millisecond)
			heard, answered := r.seen.turns(second)
			if len(answered) != 2 || len(heard) != 1 || heard[0] != answered[1]+1 {
				t.Errorf("the second question's Heard calls carry turns %v, the answers %v; want its own, the next after %v", heard, answered, answered)
			}
		})
	}
}

// TestAStatementAfterWisprsQuestionStaysOneTurnAtAnyEndpoint (Sol's fourth
// review of #191 at 5121fa9c, from Sol's probe): after the model asks the
// room "Do you mean its status or its holder?", a voice that drives its own
// turn hears the statement "okay, ABC-12 can wait" in two results, "okay,
// ABC-12" and "can wait", and its vendor asks for an answer to the whole
// statement. Wherever an endpoint falls, the model is given the whole
// statement, which it ends in silence as side talk: nothing is said, searched
// or sent. On 5121fa9c three orders made "can wait" a turn of its own: a
// speech_final pause after "okay, ABC-12", and the opening question's late
// UtteranceEnd after the reply's first words, with or without the tail's
// interim before it. "Can wait?" went to the holder.
func TestAStatementAfterWisprsQuestionStaysOneTurnAtAnyEndpoint(t *testing.T) {
	const prefix, tail = "okay, ABC-12", "can wait"
	const whole = prefix + " " + tail
	for _, order := range []string{
		"control: no endpoint in the reply",
		"control: the UtteranceEnd before the reply",
		"a speech_final pause in the statement",
		"a late UtteranceEnd after the reply's first words",
		"an interim of the tail, then a late UtteranceEnd",
	} {
		t.Run(order, func(t *testing.T) {
			r := newCutRig(t,
				[]*genai.GenerateContentResponse{chunk(text("ABC-12 is in progress. Do you mean its status or its holder?"))},
				[]*genai.GenerateContentResponse{chunk(call("q", "end_quietly", map[string]any{}, ""))},
				[]*genai.GenerateContentResponse{chunk(call("q", "end_quietly", map[string]any{}, ""))},
			)
			if initial := r.answer(t, "initial", ""); !strings.HasSuffix(initial.Say, "?") {
				t.Fatalf("control: the first answer asks nothing: %q", initial.Say)
			}
			p0 := r.speak(t).Add(20 * time.Millisecond) // the reply, said since the voice began
			prefixAt := []time.Time{p0, p0.Add(200 * time.Millisecond)}
			tailAt := []time.Time{p0.Add(600 * time.Millisecond), p0.Add(800 * time.Millisecond)}
			searched := len(r.records.searches())
			r.agents.mu.Lock()
			sent := len(r.agents.sent)
			r.agents.mu.Unlock()
			lateEnd := func() { r.sup.OnUtteranceEnd(0, true, r.wakeEnd, monoclock.Now()) } // the opening question's
			if order == "control: the UtteranceEnd before the reply" {
				lateEnd()
			}
			r.hearEnding(prefix, true, order == "a speech_final pause in the statement", prefixAt)
			if order == "an interim of the tail, then a late UtteranceEnd" {
				r.hearEnding(tail, false, false, tailAt)
			}
			if strings.Contains(order, "late UtteranceEnd") {
				lateEnd()
			}
			r.hearEnding(tail, true, true, tailAt)
			out := r.answer(t, "side talk", whole)
			r.agents.mu.Lock()
			messages := slices.Clone(r.agents.sent[sent:])
			r.agents.mu.Unlock()
			if searches := r.records.searches()[searched:]; len(searches)+len(messages) != 0 || out.Say != "" || modelQuestion(r) != whole {
				_, answered := r.seen.turns(whole)
				t.Errorf("the statement %q was searched %q, sent %+v and said %q, the model asked %q (answers at turns %v); want the whole statement, nothing said", whole, searches, messages, out.Say, modelQuestion(r), answered)
			}
		})
	}
}

// TestTheRoomsWholeReplyDecidesATakeBack (Main's rule after Sol's fifth
// review of #191): after Wispr asked the room a question, a take-back is
// found on the room's own words since that question ended
// (voice.Exchange.Reply), never on a vendor's text. A reply that ends by
// taking itself back, "okay, never mind", "stop" or "forget it", is answered
// not at all, as "Wispr, never mind" answers nothing: nothing is said, read
// or searched, and no model is called. A question said after a take-back is
// answered alone. At e7f3bad the question before "okay, never mind" was
// answered as "okay, never mind". A take-back is a clause that is a
// take-back phrase and nothing else: "stop the rollout?", "what about
// ABC-12, stop the rollout?" and "never mind the budget what about ABC-12?"
// are questions, which c69af0c took for take-backs and left unanswered
// (Sol's sixth review). A take-back cancels what was said before it, so
// "okay, sure" after "okay, never mind" does not bring the question back.
func TestTheRoomsWholeReplyDecidesATakeBack(t *testing.T) {
	for _, tc := range []struct {
		name, turn, whole string
		// asked is what the model was asked; "" for a turn taken back
		// whole, which no model answers.
		asked string
	}{
		{"a statement, then a question", "What about the realtime voice budget?", "okay, ABC-12 can wait. What about the realtime voice budget?", "okay, ABC-12 can wait. What about the realtime voice budget?"},
		{"a question, then a statement", "okay, sure", "what about the realtime voice budget? okay, sure", "what about the realtime voice budget? okay, sure"},
		{"a question, then okay, never mind", "okay, never mind", "what about the realtime voice budget? okay, never mind", ""},
		{"a question, then stop", "stop.", "what about the realtime voice budget? stop.", ""},
		{"a question, then actually, forget it", "actually, forget it", "what about the realtime voice budget? actually, forget it", ""},
		{"a pick, then never mind", "never mind", "the first one, never mind", ""},
		{"a question, never mind, then a statement", "okay, sure", "what about the realtime voice budget? okay, never mind. okay, sure", "okay, sure"},
		{"stop as a question's verb", "stop the rollout?", "stop the rollout?", "stop the rollout?"},
		{"stop in a question's last clause", "what about ABC-12, stop the rollout?", "what about ABC-12, stop the rollout?", "what about ABC-12, stop the rollout?"},
		{"never mind before a question, no comma", "never mind the budget what about ABC-12?", "never mind the budget what about ABC-12?", "never mind the budget what about ABC-12?"},
		{"never mind before a question, a comma", "never mind the budget, what about ABC-12?", "never mind the budget, what about ABC-12?", "never mind the budget, what about ABC-12?"},
		{"stop as a question", "stop?", "stop?", "stop?"},
		{"a question, then a clause that starts with stop", "stop the rollout.", "what about the realtime voice budget? stop the rollout.", "what about the realtime voice budget? stop the rollout."},
		{"a question, then a clause that starts with never mind", "never mind the budget.", "what about the realtime voice budget? never mind the budget.", "what about the realtime voice budget? never mind the budget."},
		{"control: a question, then that's all", "that's all.", "what about the realtime voice budget? that's all.", ""},
		{"control: never mind, then a question", "what about the realtime voice budget?", "never mind. what about the realtime voice budget?", "what about the realtime voice budget?"},
		{"a take-back inside the turn's own final", "what about the wake word? never mind. what about the realtime voice budget?", "what about the wake word? never mind. what about the realtime voice budget?", "what about the realtime voice budget?"},
		{"a take-back inside the turn, no whole reply", "what about the wake word? never mind. what about the realtime voice budget?", "", "what about the realtime voice budget?"},
		{"control: the tail with no whole reply", "can wait", "", "can wait"},
		{"control: a question in one final", "what about the realtime voice budget", "what about the realtime voice budget", "what about the realtime voice budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			heldIssue(r, "session", false)
			r.exchange.Reply = tc.whole
			r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("Nothing in the record says so."))}, {chunk(text("Nothing in the record says so."))}}
			var spoken []said
			err := r.concierge.Answer(context.Background(), &r.exchange, tc.turn, recorder(&spoken))
			searched := len(r.records.searches()) + len(r.kwQueries())
			if tc.asked == "" {
				if !errors.Is(err, voice.ErrSideTalk) || len(spoken) != 0 || len(r.model.requests) != 0 || len(r.records.calls())+searched != 0 {
					t.Errorf("Answer = %v, spoken %+v, model calls %d, reads %q, searches %d; want nothing for a reply taken back whole", err, spoken, len(r.model.requests), r.records.calls(), searched)
				}
				return
			}
			if err != nil || len(spoken) == 0 {
				t.Errorf("Answer = %v, spoken %+v; want the room's question answered", err, spoken)
			}
			if got := promptTurn(lastPrompt(r)); got != tc.asked {
				t.Errorf("the model was asked %q, want %q", got, tc.asked)
			}
		})
	}
}

// TestTheVendorsTextDecidesNoReplyToWisprsQuestion (Sol's fifth review of
// #191 at 707af97b, from Sol's probes): through the real Supervisor and
// Concierge, after the model asks the room "Do you mean its status or its
// holder?", whatever text the vendor sends with its answer call, the room's
// own words decide. C1: "okay, ABC-12" with a speech_final pause, then "can
// wait", with the vendor's paraphrase "Okay, ABC-12 can be postponed." or
// "Can ABC-12 wait?": at 707af97 the Concierge got "can wait" alone and sent
// "Can wait?" to ABC-12's holder; the model now gets more than "can wait"
// and ends the statement in silence. R1: a room question the vendor wraps
// ("The user asked …") or strips of its "?": at 707af97 the vendor's text
// vetoed it; main c1a03f3 answers it, and so must this. A question then
// "okay, never mind" in a second utterance is answered not at all, and no
// model is called for it; side talk then a question in its own utterance is
// answered.
func TestTheVendorsTextDecidesNoReplyToWisprsQuestion(t *testing.T) {
	const (
		answered  = "answered"
		statement = "statement" // the model ends it in silence
		takenBack = "taken back"
	)
	for _, tc := range []struct {
		name   string
		finals []string // the room's finals, each ending its utterance when pause
		pause  bool
		vendor string
		want   string
	}{
		{"C1: a paused statement, the vendor's statement", []string{"okay, ABC-12", "can wait"}, true, "Okay, ABC-12 can be postponed.", statement},
		{"C1: a paused statement, the vendor's question", []string{"okay, ABC-12", "can wait"}, true, "Can ABC-12 wait?", statement},
		{"control: an unpaused statement, the vendor's statement", []string{"okay, ABC-12", "can wait"}, false, "Okay, ABC-12 can be postponed.", statement},
		{"control: a paused statement, the vendor's own words", []string{"okay, ABC-12", "can wait"}, true, "okay, ABC-12 can wait", statement},
		{"R1: a room question, the vendor's wrapper", []string{"what about the realtime voice budget"}, true, "The user asked what about the realtime voice budget.", answered},
		{"R1: a room question, the vendor drops its question mark", []string{"ABC-12 merged?"}, true, "ABC-12 merged.", answered},
		{"control: a room question, the vendor's same question", []string{"what about the realtime voice budget"}, true, "What about the realtime voice budget?", answered},
		{"a question, then okay, never mind", []string{"what about the realtime voice budget?", "okay, never mind"}, true, "Never mind.", takenBack},
		{"side talk, then a question as its own turn", []string{"okay, ABC-12 can wait.", "what about the realtime voice budget?"}, true, "What about the realtime voice budget?", answered},
		{"Sol R6: stop the rollout?", []string{"stop the rollout?"}, true, "Stop the rollout?", answered},
		{"Sol R6: what about ABC-12, stop the rollout?", []string{"what about ABC-12, stop the rollout?"}, true, "What about ABC-12, stop the rollout?", answered},
		{"Sol R6: never mind the budget what about ABC-12?", []string{"never mind the budget what about ABC-12?"}, true, "What about ABC-12?", answered},
		{"control: actually, stop", []string{"what about the realtime voice budget?", "actually, stop"}, true, "Stop.", takenBack},
		{"control: never mind, then a question", []string{"never mind.", "what about the realtime voice budget?"}, true, "What about the realtime voice budget?", answered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := []*genai.GenerateContentResponse{chunk(text("ABC-12 is in progress."))}
			if tc.want == statement {
				reply = []*genai.GenerateContentResponse{chunk(call("q", "end_quietly", map[string]any{}, ""))}
			}
			r := newCutRig(t,
				[]*genai.GenerateContentResponse{chunk(text("ABC-12 is in progress. Do you mean its status or its holder?"))},
				reply, reply,
			)
			if initial := r.answer(t, "initial", ""); !strings.HasSuffix(initial.Say, "?") {
				t.Fatalf("control: the first answer asks nothing: %q", initial.Say)
			}
			p0 := r.speak(t).Add(20 * time.Millisecond) // the reply, said since the voice began
			r.model.mu.Lock()
			calls := len(r.model.requests)
			r.model.mu.Unlock()
			r.agents.mu.Lock()
			sent := len(r.agents.sent)
			r.agents.mu.Unlock()
			for i, final := range tc.finals {
				at := []time.Time{}
				for j := range strings.Fields(final) {
					at = append(at, p0.Add(time.Duration(i)*600*time.Millisecond+time.Duration(j)*100*time.Millisecond))
				}
				r.hearEnding(final, true, tc.pause || i == len(tc.finals)-1, at)
			}
			out := r.answer(t, "reply", tc.vendor)
			r.agents.mu.Lock()
			messages := slices.Clone(r.agents.sent[sent:])
			r.agents.mu.Unlock()
			r.model.mu.Lock()
			replyCalls := len(r.model.requests) - calls
			r.model.mu.Unlock()
			switch tc.want {
			case answered:
				if out.Say == "" {
					t.Errorf("the room's question was not answered: sent %+v", messages)
				}
			case statement:
				if q := modelQuestion(r); out.Say != "" || len(messages) != 0 || q == "can wait" || q == "" {
					t.Errorf("the room's statement reached the model as %q, said %q, sent %+v; want more than its tail, nothing said", q, out.Say, messages)
				}
			default:
				if out.Say != "" || len(messages) != 0 || replyCalls != 0 {
					t.Errorf("the reply taken back said %q, sent %+v, called the model %d times; want nothing", out.Say, messages, replyCalls)
				}
			}
		})
	}
}

// askedBackRig is a cutRig after the model asked the room "Do you mean its
// status or its holder?", its voice speaking, with ABC-42, "A different
// issue", in the record beside ABC-12; the model answers each later turn.
func askedBackRig(t *testing.T) *cutRig {
	t.Helper()
	turns := [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress. Do you mean its status or its holder?"))}}
	for range 4 {
		turns = append(turns, []*genai.GenerateContentResponse{chunk(text("ABC-12 is in progress."))})
	}
	r := newCutRig(t, turns...)
	r.records.mu.Lock()
	r.records.issues["ABC-42"] = &dispatch.Issue{Key: "ABC-42", Title: "A different issue", Status: "todo", UpdatedAt: testNow}
	r.records.mu.Unlock()
	if initial := r.answer(t, "initial", ""); !strings.HasSuffix(initial.Say, "?") {
		t.Fatalf("control: the first answer asks nothing: %q", initial.Say)
	}
	r.speak(t)
	return r
}

// TestAKeySplitAcrossFinalsIsReadWhole (Sol's seventh review of #191 at
// 5611ca1a, TestSol191R7NumberSplit): after Wispr's question, "ABC forty"
// and "two" in two finals are the key ABC-42, as main reads them, whether
// an endpoint falls between them or not; so are "A B C" and "forty two". At
// 5611ca1 the reply wrote keys final by final, "ABC-40\ntwo", and took the
// key for side talk: nothing was read or said. Across an endpoint the turn
// is "two" alone, so the answer reads the reply, a key said alone. Keys are
// written over the whole reply, as over a turn; final ends only mark where
// a take-back ends (Main).
func TestAKeySplitAcrossFinalsIsReadWhole(t *testing.T) {
	for _, tc := range []struct {
		name      string
		finals    []string
		endpoints bool
	}{
		{"ABC forty / two, no endpoint between", []string{"ABC forty", "two"}, false},
		{"ABC forty / two, across an endpoint", []string{"ABC forty", "two"}, true},
		{"A B C / forty two, across an endpoint", []string{"A B C", "forty two"}, true},
		{"control: ABC forty two, one final", []string{"ABC forty two"}, false},
		{"control: ABC-42, one final", []string{"ABC-42"}, false},
		{"control: A B C forty two, one final", []string{"A B C forty two"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := askedBackRig(t)
			read := len(r.records.calls())
			for i, final := range tc.finals {
				r.hearEnding(final, true, tc.endpoints || i == len(tc.finals)-1, nil)
			}
			out := r.answer(t, "split key", strings.Join(tc.finals, " "))
			calls := r.records.calls()[read:]
			if !slices.Contains(calls, "ABC-42") || out.IssueKey != "ABC-42" || out.Say == "" {
				t.Errorf("read %q, took %q, said %q; want ABC-42 read and answered", calls, out.IssueKey, out.Say)
			}
		})
	}
}

// TestATakeBackCancelsWhatCameBeforeItInTheSameFinal (Sol's seventh review
// of #191, TestSol191R7CanceledKey): "what about ABC-42? never mind. what
// about ABC-12?" in one final answers only "what about ABC-12?": ABC-42 is
// neither read nor named to the holder or the model. At 5611ca1 the whole
// final went to the model and the holder; main does the same. Controls: the
// question alone; the take-back in a final of its own; the same final then
// "okay sure", answered from what follows the take-back.
//
// The rows with no endpoint come from Sol's eighth review of #191 (his
// TestSol191R8RawCancellationBoundary). When the end of a final, not a stop,
// ends the take-back, and no endpoint ends the turn there, the turn joins
// the finals with a space ("what about ABC-42? never mind what about
// ABC-12?"), where "never mind" is no clause of its own. At 720839d the
// answer cut that joined turn, found no take-back, and sent the holder "What
// about ABC-42? never mind what about ABC-12?". The answer text is the cut
// the raw finals give.
func TestATakeBackCancelsWhatCameBeforeItInTheSameFinal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		finals    []string
		endpoints bool // every final ends its utterance, not only the last
	}{
		{"one final", []string{"what about ABC-42? never mind. what about ABC-12?"}, true},
		{"control: the question alone", []string{"what about ABC-12?"}, true},
		{"control: the take-back a final of its own", []string{"what about ABC-42?", "never mind", "what about ABC-12?"}, true},
		{"control: one final, then okay sure", []string{"what about ABC-42? never mind. what about ABC-12?", "okay sure"}, true},
		{"a take-back ends its final, no endpoint", []string{"what about ABC-42? never mind", "what about ABC-12?"}, false},
		{"a take-back a final of its own, no endpoint", []string{"what about ABC-42?", "never mind", "what about ABC-12?"}, false},
		{"a comma, a take-back ends its final, no endpoint", []string{"what about ABC-42, never mind", "what about ABC-12?"}, false},
		{"control: one final, no endpoint", []string{"what about ABC-42? never mind. what about ABC-12?"}, false},
		{"control: a take-back ends its final, an endpoint", []string{"what about ABC-42? never mind", "what about ABC-12?"}, true},
		{"control: a stop after the take-back, no endpoint", []string{"what about ABC-42? never mind.", "what about ABC-12?"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := askedBackRig(t)
			read := len(r.records.calls())
			r.agents.mu.Lock()
			sent := len(r.agents.sent)
			r.agents.mu.Unlock()
			for i, final := range tc.finals {
				r.hearEnding(final, true, tc.endpoints || i == len(tc.finals)-1, nil)
			}
			out := r.answer(t, "take-back", strings.Join(tc.finals, " "))
			r.agents.mu.Lock()
			messages := slices.Clone(r.agents.sent[sent:])
			r.agents.mu.Unlock()
			// A final that ends at "ABC-42?" may be read ahead before the
			// take-back is said; a take-back in the same final reads it never.
			if calls := r.records.calls()[read:]; strings.Contains(tc.finals[0], "never mind") && slices.Contains(calls, "ABC-42") {
				t.Errorf("the cancelled issue was read: %q", calls)
			}
			for _, m := range messages {
				if strings.Contains(m.Message, "ABC-42") {
					t.Errorf("the holder was sent the cancelled question: %q", m.Message)
				}
			}
			if prompt := lastPrompt(r.rig); strings.Contains(prompt, "ABC-42") {
				t.Errorf("the model was given the cancelled question:\n%s", prompt)
			}
			if out.IssueKey != "ABC-12" || out.Say == "" {
				t.Errorf("took %q, said %q; want the question after the take-back answered about ABC-12", out.IssueKey, out.Say)
			}
		})
	}
}

// TestASplitKeyTheRecordLacksIsReadWhole (Sol's seventh review of #191,
// TestSol191R7SplitKeys's "ABC ten" / "two" rows): the reply's keys are
// written over the whole reply (Main's rule), so "ABC ten" and "two" are
// ABC-102, as one final "ABC ten two" is, and ABC-102 is read, though the
// record has no such issue; main read the first final's ABC-10 instead (the
// read-ahead may still read ABC-10 while "ABC ten" is the whole turn).
// Control: the same words in one final.
func TestASplitKeyTheRecordLacksIsReadWhole(t *testing.T) {
	for _, tc := range []struct {
		name      string
		finals    []string
		endpoints bool
	}{
		{"ABC ten / two, no endpoint between", []string{"ABC ten", "two"}, false},
		{"ABC ten / two, across an endpoint", []string{"ABC ten", "two"}, true},
		{"control: ABC ten two, one final", []string{"ABC ten two"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := askedBackRig(t)
			read := len(r.records.calls())
			for i, final := range tc.finals {
				r.hearEnding(final, true, tc.endpoints || i == len(tc.finals)-1, nil)
			}
			r.answer(t, "split key", strings.Join(tc.finals, " "))
			if calls := r.records.calls()[read:]; !slices.Contains(calls, "ABC-102") {
				t.Errorf("read %q, want ABC-102", calls)
			}
		})
	}
}

// TestATakeBackInAnyTurnSendsOnlyWhatFollowsIt (Sol's review of #191 at
// 31b6af9; Main's rule): in any turn, not only a reply to Wispr's question,
// only what the room said after its last take-back is answered, read for,
// given to the model or sent to a holder. The turn opens the exchange with
// the wake phrase, so no question of Wispr's is pending. At 31b6af9 the cut
// was made only for a reply to Wispr's question: "what about ABC-42? never
// mind" / "what about ABC-12?" gave the model and ABC-12's holder the
// cancelled question, with a stop after "never mind" or without one. A turn
// that takes itself back whole answers nothing, as "Wispr, never mind" does.
// Where the take-back comes in the final that names ABC-42, ABC-42 is never
// read, not even ahead; a final that ends at "ABC-42?" may be read ahead
// before the take-back is said. Controls: the question alone, and "stop"
// inside a clause, which is no take-back.
func TestATakeBackInAnyTurnSendsOnlyWhatFollowsIt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		finals    []string
		endpoints bool
		answered  bool   // the answer is about ABC-12
		unread    bool   // ABC-42 is never read
		prompted  string // when set, the model's prompt holds it
	}{
		{"a take-back ends its final", []string{"Wispr, what about ABC-42? never mind", "what about ABC-12?"}, false, true, true, ""},
		{"a take-back ends its final with a stop", []string{"Wispr, what about ABC-42? never mind.", "what about ABC-12?"}, false, true, true, ""},
		{"a take-back a final of its own", []string{"Wispr, what about ABC-42?", "never mind", "what about ABC-12?"}, false, true, false, ""},
		{"a comma before the take-back", []string{"Wispr, what about ABC-42, never mind", "what about ABC-12?"}, false, true, true, ""},
		{"one final", []string{"Wispr, what about ABC-42? never mind. what about ABC-12?"}, false, true, true, ""},
		{"the turn taken back whole", []string{"Wispr, what about ABC-42? never mind"}, false, false, true, ""},
		{"control: the question alone", []string{"Wispr, what about ABC-12?"}, false, true, true, ""},
		{"control: stop inside a clause", []string{"Wispr, what about ABC-12, don't stop the rollout?"}, false, true, true, "stop the rollout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCutRigOpening(t, tc.finals, tc.endpoints, []*genai.GenerateContentResponse{chunk(text("ABC-12 is in progress."))})
			r.records.mu.Lock()
			r.records.issues["ABC-42"] = &dispatch.Issue{Key: "ABC-42", Title: "A different issue", Status: "todo", UpdatedAt: testNow}
			r.records.mu.Unlock()
			question := strings.TrimPrefix(strings.Join(tc.finals, " "), "Wispr, ")
			out := r.answer(t, "turn", question)
			r.agents.mu.Lock()
			messages := slices.Clone(r.agents.sent)
			r.agents.mu.Unlock()
			prompt := lastPrompt(r.rig)
			for _, m := range messages {
				if strings.Contains(m.Message, "ABC-42") {
					t.Errorf("a holder was sent the cancelled question: %q", m.Message)
				}
			}
			if strings.Contains(prompt, "ABC-42") {
				t.Errorf("the model was given the cancelled question:\n%s", prompt)
			}
			if calls := r.records.calls(); tc.unread && slices.Contains(calls, "ABC-42") {
				t.Errorf("the cancelled issue was read: %q", calls)
			}
			if !tc.answered {
				if out.Say != "" || len(messages) != 0 || prompt != "" {
					t.Errorf("said %q, sent %d, prompted %q; want nothing for a turn taken back whole", out.Say, len(messages), prompt)
				}
				return
			}
			if out.IssueKey != "ABC-12" || out.Say == "" {
				t.Errorf("took %q, said %q; want the question after the take-back answered about ABC-12", out.IssueKey, out.Say)
			}
			if tc.prompted != "" && !strings.Contains(prompt, tc.prompted) {
				t.Errorf("the model was given:\n%s\nwant it to hold %q", prompt, tc.prompted)
			}
		})
	}
}

// TestAVendorsWordingTakesNoReadOfAKeyTakenBack (Main's rule after Sol's
// review of #191 at 31b6af9): the read-ahead read ABC-12 while "what about
// ABC-12?" was the whole turn; then the room said "never mind. what about
// the budget", and the vendor answers "how is the budget doing". A key said
// before the last take-back is no key of the turn: the answer names no
// ABC-12 and gives the model no read of it, whether the read-ahead heard the
// last final or the answer came first, as a late delivery lets it. Control:
// the vendor's words name ABC-12, and the answer names it.
func TestAVendorsWordingTakesNoReadOfAKeyTakenBack(t *testing.T) {
	for _, tc := range []struct {
		name, vendor string
		finals       []string
		heard        int // the finals the read-ahead hears before the answer
		want         string
	}{
		{"taken back in a final after it", "how is the budget doing", []string{"what about ABC-12?", "never mind. what about the budget"}, 2, ""},
		{"taken back in a final the read-ahead has not heard", "how is the budget doing", []string{"what about ABC-12?", "never mind. what about the budget"}, 1, ""},
		{"control: the key alone", "what about ABC-12", []string{"what about ABC-12"}, 1, "ABC-12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := heldKeyRig(t, "")
			for i := range tc.heard {
				r.exchange.AskerTurn = strings.Join(tc.finals[:i+1], " ")
				r.exchange.Finals = strings.Join(tc.finals[:i+1], "\n")
				r.concierge.Heard(context.Background(), &r.exchange, r.exchange.AskerTurn)
				time.Sleep(150 * time.Millisecond)
			}
			r.exchange.AskerTurn = strings.Join(tc.finals, " ")
			r.exchange.Finals = strings.Join(tc.finals, "\n")
			r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("The budget is set."))}}
			var spoken []said
			err := r.concierge.Answer(context.Background(), &r.exchange, tc.vendor, recorder(&spoken))
			if r.exchange.IssueKey != tc.want || (tc.want == "") == strings.Contains(lastPrompt(r), "Realtime voice") {
				t.Fatalf("reads %q, IssueKey %q, spoken %+v, err %v; want IssueKey %q, and ABC-12's record given only with it", r.records.calls(), r.exchange.IssueKey, spoken, err, tc.want)
			}
		})
	}
}

// TestWhereTheTwoRulesMeet (Main, on rebasing #191 onto #194): #194's rules
// and #191's meet where a reply to Wispr's question holds a key of one
// digit, a spelled key or more keys than a read takes. It fails if a key of
// one digit, or a spelled key, said after a take-back is not the one read;
// or if a key said before a take-back is read while the keys after it are
// held to the read's limit.
func TestWhereTheTwoRulesMeet(t *testing.T) {
	for _, tc := range []struct {
		name, reply, want string
		cancelled         string
	}{
		{"a key of one digit after a take-back", "what about ABC-42? never mind. what about INFRA-7?", "INFRA-7", "ABC-42"},
		{"a key of one digit said in words after a take-back", "what about ABC-42? never mind. what about infra seven?", "INFRA-7", "ABC-42"},
		{"a key spelled after a take-back", "what about ABC-42? never mind. A B C thirteen", "ABC-13", "ABC-42"},
		{"more keys than a read takes after a take-back", "what about XYZ-15? never mind. what about ABC-97 and ABC-98 and DEF-99 and XYZ-96?", "", "XYZ-15"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.exchange.Reply = tc.reply
			heldIssue(r, "session", false)
			oneDigitIssue(r)
			r.records.mu.Lock()
			for _, key := range []string{"ABC-13", "ABC-42", "XYZ-15"} {
				r.records.issues[key] = &dispatch.Issue{Key: key, Title: "Recorder " + key, Status: "todo", UpdatedAt: testNow}
			}
			r.records.mu.Unlock()
			r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("It is in progress."))}, {chunk(text("It is in progress."))}}
			var spoken []said
			err := r.concierge.Answer(context.Background(), &r.exchange, tc.reply, recorder(&spoken))
			calls := r.records.calls()
			if slices.Contains(calls, tc.cancelled) || strings.Contains(lastPrompt(r), tc.cancelled) {
				t.Errorf("the cancelled %s was read or given to the model: reads %q", tc.cancelled, calls)
			}
			if tc.want != "" && r.exchange.IssueKey != tc.want {
				t.Errorf("Answer = %v, took %q, spoken %+v, reads %q; want %s", err, r.exchange.IssueKey, spoken, calls, tc.want)
			}
			tried := slices.Clone(calls)
			slices.Sort(tried)
			if tried = slices.Compact(tried); len(tried) > maxKeys {
				t.Errorf("a read tried %q, want at most %d keys", tried, maxKeys)
			}
		})
	}
}
