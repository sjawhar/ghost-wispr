package dgagent

import (
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The delivery property: generated orders of up to three replies' messages,
// with holds, answers, the room's cuts and the speaker's drain among them,
// run through the real session and Output on a device that keeps every
// sample it takes. An independent model of what the room heard, built from
// the trace and the device alone, is checked after every step.

// stepKind is one thing a trace does.
type stepKind int

const (
	stepAudio   stepKind = iota + 1 // a part of a reply's audio (two parts, split inside a sample)
	stepDone                        // a reply's AgentAudioDone
	stepText                        // a reply's words
	stepTurn                        // the room's turn (ConversationText user)
	stepAnswer                      // a call of a declared function, and its answer
	stepPlain                       // a plain hold (HoldAudio true)
	stepAct                         // an act's hold (HoldAudioMode true, true)
	stepRelease                     // the hold ends (HoldAudioMode false, false)
	stepCut                         // the room speaks over the agent (UserStartedSpeaking)
	stepDrain                       // the blocked speaker takes audio from now on
	stepPlayed                      // the speaker takes audio, and the step waits until it has every whole sample sent so far
)

// step is one step of a trace; reply and part name a reply's message.
type step struct {
	kind        stepKind
	reply, part int
}

func (s step) String() string {
	switch s.kind {
	case stepAudio:
		return fmt.Sprintf("a%d.%d", s.reply+1, s.part+1)
	case stepDone:
		return fmt.Sprintf("d%d", s.reply+1)
	case stepText:
		return fmt.Sprintf("t%d", s.reply+1)
	default:
		return map[stepKind]string{
			stepTurn: "turn", stepAnswer: "answer", stepPlain: "plain", stepAct: "act",
			stepRelease: "release", stepCut: "cut", stepDrain: "drain", stepPlayed: "played",
		}[s.kind]
	}
}

func traceString(trace []step) string {
	parts := make([]string, len(trace))
	for i, s := range trace {
		parts[i] = s.String()
	}
	return strings.Join(parts, "-")
}

// everyReplyOrder yields each order the wire allows of replies replies'
// messages: two parts of audio, then AgentAudioDone, and one message of
// words anywhere among them. Audio frames carry no reply, so a reply's
// audio begins after the AgentAudioDone before it; ConversationText carries
// none either, so the words keep the replies' order, though a reply's words
// may come after the next reply's audio began (TestCrossReplyInterleavingsKeepEachOrder).
// Deepgram begins no reply with words but after the room's turn or a call's
// answer (session.last), so words that come before their reply's first audio
// follow one, once the reply before has ended and had its words: each such
// order comes once after a turn and once after an answer.
func everyReplyOrder(replies int, yield func([]step)) {
	chain := make([]int, replies) // a1, a2, done sent
	text := make([]bool, replies)
	var trace []step
	var visit func()
	visit = func() {
		finished := true
		for r := range replies {
			finished = finished && chain[r] == 3 && text[r]
		}
		if finished {
			yield(slices.Clone(trace))
			return
		}
		for r := range replies {
			if chain[r] < 3 && (chain[r] > 0 || r == 0 || chain[r-1] == 3) {
				s := step{kind: stepAudio, reply: r, part: chain[r]}
				if chain[r] == 2 {
					s = step{kind: stepDone, reply: r}
				}
				trace = append(trace, s)
				chain[r]++
				visit()
				chain[r]--
				trace = trace[:len(trace)-1]
			}
			if text[r] || r > 0 && !text[r-1] {
				continue
			}
			boundaries := []stepKind{0}
			if chain[r] == 0 && r > 0 {
				if chain[r-1] < 3 {
					continue
				}
				boundaries = []stepKind{stepTurn, stepAnswer}
			}
			for _, b := range boundaries {
				n := len(trace)
				if b != 0 {
					trace = append(trace, step{kind: b})
				}
				trace = append(trace, step{kind: stepText, reply: r})
				text[r] = true
				visit()
				text[r] = false
				trace = trace[:n]
			}
		}
	}
	visit()
}

// pattern is a family of control steps a variant inserts into an order.
type pattern int

const (
	patternNone       pattern = iota // the control: no hold, cut or answer within a reply
	patternPlain                     // a plain hold over a stretch
	patternAct                       // an act's hold over a stretch
	patternEscalation                // a plain hold that an act's hold then takes over
	patternCut                       // the room's cut
	patternActCut                    // the room's cut during an act's hold
	patternAnswerHeld                // a call's answer, then a plain hold
	patternPlayedCut                 // the room's cut once the speaker has played all it was sent
	patterns
)

// variant inserts p's steps into order at positions rng picks, keeping the
// order's own steps and the wire's rules: the room's turn and a call's
// answer come only where no word of a reply that ended is still due.
func variant(order []step, p pattern, rng *rand.Rand) []step {
	trace := slices.Clone(order)
	insert := func(i int, s step) {
		trace = slices.Insert(trace, i, s)
	}
	gap := func(from int) int { return from + rng.IntN(len(trace)-from+1) }
	switch p {
	case patternPlain, patternAct:
		kind := stepPlain
		if p == patternAct {
			kind = stepAct
		}
		i := gap(0)
		insert(i, step{kind: kind})
		insert(gap(i+1), step{kind: stepRelease})
	case patternEscalation:
		i := gap(0)
		insert(i, step{kind: stepPlain})
		j := gap(i + 1)
		insert(j, step{kind: stepAct})
		insert(gap(j+1), step{kind: stepRelease})
	case patternCut:
		insert(gap(0), step{kind: stepCut})
	case patternPlayedCut:
		// Just before an AgentAudioDone: all of the reply's audio came and
		// played, and it is not sealed.
		var dones []int
		for i, s := range trace {
			if s.kind == stepDone {
				dones = append(dones, i)
			}
		}
		i := dones[rng.IntN(len(dones))]
		insert(i, step{kind: stepPlayed})
		insert(i+1, step{kind: stepCut})
	case patternActCut:
		i := gap(0)
		insert(i, step{kind: stepAct})
		j := gap(i + 1)
		insert(j, step{kind: stepCut})
		insert(gap(j+1), step{kind: stepRelease})
	case patternAnswerHeld:
		var legal []int
		for i := range len(trace) + 1 {
			if answerLegal(trace[:i]) {
				legal = append(legal, i)
			}
		}
		i := legal[rng.IntN(len(legal))]
		insert(i, step{kind: stepAnswer})
		j := gap(i + 1)
		insert(j, step{kind: stepPlain})
		insert(gap(j+1), step{kind: stepRelease})
	}
	return trace
}

// answerLegal says a call's answer may come after prefix: every reply whose
// AgentAudioDone came has had its words (session.Answer's textFloor).
func answerLegal(prefix []step) bool {
	done, said := map[int]bool{}, map[int]bool{}
	for _, s := range prefix {
		switch s.kind {
		case stepDone:
			done[s.reply] = true
		case stepText:
			said[s.reply] = true
		}
	}
	for r := range done {
		if !said[r] {
			return false
		}
	}
	return true
}

// TestEveryInterleavingKeepsTheDeliveryContract fails if, in any generated
// order of one to three replies' words, split audio and AgentAudioDone, with
// plain holds and act holds and their release, plain-to-act escalation,
// call answers, the room's cuts (one once the speaker played all it was
// sent), replies first seen during a hold, and the speaker draining before
// or after AgentAudioDone, the session breaks K1's delivery contract as an
// independent model reads it after every step. Every order runs (4, 26 and
// 182 of one, two and three replies): one reply with every pattern, more
// with the control and two patterns its seed picks.
//
// It is checked before and after every step, each check after an event
// fence through the session's own queue (talkLog.fence), so a decision a
// step caused is checked at that step:
//
//   - words decided confirmed, or in Saved, only when the reply they belong
//     to was sealed by its AgentAudioDone and the device took every sample of
//     it (positive delivery);
//   - each fragment decided once, after its Said, and every fragment decided
//     by Closed: unknown never changes;
//   - words of a reply an act's hold met before its AgentAudioDone, or that
//     began during an act's hold, or that the room cut before its
//     AgentAudioDone, unknown already at the step that rules it, and never
//     in Saved, whatever later played; so too, while the blocked device has
//     taken no voiced frame, every begun reply an act's hold or a cut meets
//     that no plain hold met first;
//   - with plain holds alone, no words unknown: what a plain hold kept from
//     the room is held, which the loop gives the next session as Seed.Held
//     (TestALateAnswerIsHeldAndPlaysOnGoAhead), never Saved;
//   - the control, with neither hold nor cut nor answer within a reply:
//     every reply played whole, so every fragment confirmed and in Saved.
//
// Its device never fails and the trace has no Cancel but the session's own:
// a failure or an outside Cancel, and a plain hold before or after it, are
// the deterministic TestReviewR4 and TestReviewR5 tests'.
func TestEveryInterleavingKeepsTheDeliveryContract(t *testing.T) {
	for replies := 1; replies <= 3; replies++ {
		t.Run(fmt.Sprintf("%d replies", replies), func(t *testing.T) {
			var orders [][]step
			everyReplyOrder(replies, func(order []step) { orders = append(orders, order) })
			if want := map[int]int{1: 4, 2: 26, 3: 182}[replies]; len(orders) != want {
				t.Fatalf("%d orders of %d replies, want %d", len(orders), replies, want)
			}
			for _, order := range orders {
				h := fnv.New64a()
				h.Write([]byte(traceString(order)))
				rng := rand.New(rand.NewPCG(h.Sum64(), uint64(replies)))
				ps := []pattern{patternNone}
				if replies == 1 {
					for p := patternNone + 1; p < patterns; p++ {
						ps = append(ps, p)
					}
				} else {
					ps = append(ps, pattern(1+rng.IntN(int(patterns)-1)), pattern(1+rng.IntN(int(patterns)-1)))
				}
				for k, p := range ps {
					trace := variant(order, p, rng)
					block := (k+len(order))%2 == 0
					if block {
						// The speaker takes nothing until a drain, before or
						// after the replies' AgentAudioDone.
						trace = slices.Insert(trace, rng.IntN(len(trace)+1), step{kind: stepDrain})
					}
					t.Run(fmt.Sprintf("%d/%s", p, traceString(trace)), func(t *testing.T) {
						t.Parallel()
						runDeliveryTrace(t, replies, trace, block, p)
					})
				}
			}
		})
	}
}

// deliveryModel is what the room heard, from the trace and the device alone:
// each reply's samples, which step sealed it, and the steps that rule its
// words unknown.
type deliveryModel struct {
	samples   [][]int16
	parts     []int // audio parts sent of each reply
	first     []int // the step of each reply's first message, -1 before it
	sealed    []int // the step of each reply's AgentAudioDone, -1 before it
	unknown   []string
	plainMet  []bool // a plain hold met the reply: it may be decided held first
	act, held bool   // an act's hold, or any hold, lasts
	plain     bool   // a plain hold lasts
	gateOpen  bool   // the device takes voiced frames: before it, no sample of any reply can settle
	onlyPlain bool   // no act's hold, cut or answer within a reply so far
}

func newDeliveryModel(replies int, block bool) *deliveryModel {
	m := &deliveryModel{
		parts: make([]int, replies), first: make([]int, replies), sealed: make([]int, replies),
		unknown: make([]string, replies), plainMet: make([]bool, replies), gateOpen: !block, onlyPlain: true,
	}
	for r := range replies {
		m.samples = append(m.samples, samplePattern(int16(0x1101+0x1100*r), OutputRate*3/100))
		m.first[r], m.sealed[r] = -1, -1
	}
	return m
}

// split is where a reply's PCM splits into its two parts: inside a sample.
func split(pcm []byte) int { return len(pcm)/2 | 1 }

// wholeSent is how many whole samples of reply r its parts sent so far hold.
func (m *deliveryModel) wholeSent(r int) int {
	switch m.parts[r] {
	case 0:
		return 0
	case 1:
		return split(pcm16(m.samples[r]...)) / 2
	default:
		return len(m.samples[r])
	}
}

// begun says reply r's first message came and its AgentAudioDone has not.
func (m *deliveryModel) begun(r int) bool { return m.first[r] >= 0 && m.sealed[r] < 0 }

// apply notes step i.
func (m *deliveryModel) apply(i int, s step) {
	switch s.kind {
	case stepAudio, stepText:
		if s.kind == stepAudio {
			m.parts[s.reply]++
		}
		if m.first[s.reply] < 0 {
			m.first[s.reply] = i
			m.plainMet[s.reply] = m.plain
			if m.act {
				m.unknown[s.reply] = "it began during an act's hold"
			}
		}
	case stepDone:
		m.sealed[s.reply] = i
	case stepAct:
		m.act, m.held, m.onlyPlain = true, true, false
		m.meet("an act's hold met it before its AgentAudioDone", "an act's hold met it before the device took any audio")
	case stepPlain:
		m.held, m.plain = true, true
		for r := range m.first {
			m.plainMet[r] = m.plainMet[r] || m.first[r] >= 0
		}
	case stepRelease:
		m.act, m.held, m.plain = false, false, false
	case stepCut:
		m.onlyPlain = false
		m.meet("the room cut it before its AgentAudioDone", "the room cut it before the device took any audio")
	case stepAnswer:
		for r := range m.first {
			if m.begun(r) {
				m.onlyPlain = false // an answer within a reply
			}
		}
	case stepDrain, stepPlayed:
		m.gateOpen = true
	}
}

// meet rules unknown each reply an act's hold or the room's cut meets
// before its AgentAudioDone (unsealed), and, while the device has taken no
// voiced frame, each reply that has begun at all: none of its samples can
// have settled, so it cannot have been confirmed first. A reply a plain
// hold met may have been decided held first, and is left out of the latter.
func (m *deliveryModel) meet(unsealed, untaken string) {
	for r := range m.first {
		switch {
		case m.unknown[r] != "":
		case m.begun(r):
			m.unknown[r] = unsealed
		case m.first[r] >= 0 && !m.gateOpen && !m.plainMet[r]:
			m.unknown[r] = untaken
		}
	}
}

// delivered says the room heard reply r whole: sealed, and every sample of
// it at the device.
func (m *deliveryModel) delivered(r int, d *sampleDevice) bool {
	base := m.samples[r][0]
	return m.sealed[r] >= 0 && countPatternSamples(d.played(), base) == len(m.samples[r])
}

// replyOf is the reply whose words text is, or -1.
func replyOf(text string) int {
	var r int
	if _, err := fmt.Sscanf(strings.TrimSpace(text), "Reply %d.", &r); err != nil {
		return -1
	}
	return r - 1
}

// check holds the contract over what was observed so far. Every check comes
// after a fence (talkLog.fence), so the events the steps before it caused
// are all in: a fragment of a reply the model rules unknown has been decided
// unknown by then, since the session decides it at once (deliverLocked).
func (m *deliveryModel) check(t *testing.T, l *talkLog, d *sampleDevice, conv voice.Conversation, where string) {
	t.Helper()
	for i := range l.said {
		e := &l.said[i]
		if r := replyOf(e.Text); r >= 0 && m.unknown[r] != "" && l.outcome[e.Fragment] == 0 {
			t.Fatalf("%s: reply %d's words are undecided, want unknown already: %s", where, r+1, m.unknown[r])
		}
	}
	for key, outcome := range l.outcome {
		r := replyOf(l.byKey[key].Text)
		if r < 0 {
			t.Fatalf("%s: a fragment the trace did not send: %+v", where, l.byKey[key])
		}
		switch {
		case outcome == voice.OutcomeConfirmed && !m.delivered(r, d):
			t.Fatalf("%s: reply %d's words are confirmed without positive delivery (sealed at %d, %d of %d samples at the device)",
				where, r+1, m.sealed[r], countPatternSamples(d.played(), m.samples[r][0]), len(m.samples[r]))
		case m.unknown[r] != "" && outcome != voice.OutcomeUnknown:
			t.Fatalf("%s: reply %d's words are %s, want unknown: %s", where, r+1, outcomeName(outcome), m.unknown[r])
		case m.onlyPlain && outcome == voice.OutcomeUnknown:
			t.Fatalf("%s: reply %d's words are unknown with plain holds alone", where, r+1)
		}
	}
	for _, turn := range conv.Saved() {
		if turn.Role != "assistant" {
			continue
		}
		for r := range m.samples {
			if !strings.Contains(turn.Text, fmt.Sprintf("Reply %d.", r+1)) {
				continue
			}
			if !m.delivered(r, d) {
				t.Fatalf("%s: Saved holds reply %d's words without positive delivery: %+v", where, r+1, conv.Saved())
			}
			if m.unknown[r] != "" {
				t.Fatalf("%s: Saved holds reply %d's words, which must be unknown (%s): %+v", where, r+1, m.unknown[r], conv.Saved())
			}
		}
	}
}

// runDeliveryTrace runs trace through a real session and Output, checking
// the model after each step and once the session has closed.
func runDeliveryTrace(t *testing.T, replies int, trace []step, block bool, p pattern) {
	o, d := openSampleOutput(t, block, function("dispatch_read"))
	l := newTalkLog(t, o)
	m := newDeliveryModel(replies, block)
	mode := o.conv.(voice.AudioHoldMode)
	calls := 0
	for i, s := range trace {
		l.fence()
		m.check(t, l, d, o.conv, fmt.Sprintf("before step %d (%s)", i, s))
		m.apply(i, s)
		switch s.kind {
		case stepAudio:
			pcm := pcm16(m.samples[s.reply]...)
			if s.part == 0 {
				o.conn.Audio(pcm[:split(pcm)])
			} else {
				o.conn.Audio(pcm[split(pcm):])
			}
			l.barrier()
		case stepDone:
			o.conn.AgentAudioDone()
			l.barrier()
		case stepText:
			o.conn.ConversationText("assistant", fmt.Sprintf("Reply %d.", s.reply+1))
			l.barrier()
		case stepTurn:
			l.through(fmt.Sprintf("Turn %d.", i))
		case stepAnswer:
			calls++
			id := fmt.Sprintf("fc_%d", calls)
			o.conn.FunctionCallRequest(dgagenttest.Call{ID: id, Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
			l.until("the call "+id, func() bool {
				return slices.ContainsFunc(l.events, func(e voice.TalkEvent) bool { return e.Kind == voice.Call && e.CallID == id })
			})
			if err := o.conv.Answer(t.Context(), id, tools.Result{Output: `{}`}); err != nil {
				t.Fatal(err)
			}
			o.conn.ExpectResponse(t)
		case stepPlain:
			o.conv.HoldAudio(true)
		case stepAct:
			mode.HoldAudioMode(true, true)
		case stepRelease:
			mode.HoldAudioMode(false, false)
		case stepCut:
			o.conn.UserStartedSpeaking()
			l.barrier()
		case stepDrain:
			d.openGate()
		case stepPlayed:
			d.openGate()
			eventually(t, "the speaker to take every whole sample sent", func() bool {
				for r := range replies {
					if countPatternSamples(d.played(), m.samples[r][0]) < m.wholeSent(r) {
						return false
					}
				}
				return true
			})
		}
		// Every step ends with a fence, whatever it did: a decision it
		// caused is checked at it.
		l.fence()
		m.check(t, l, d, o.conv, fmt.Sprintf("after step %d (%s)", i, s))
	}
	d.openGate()
	// Every reply sends one fragment; its Said can still be on its way to
	// the events when the last barrier comes back.
	texts := 0
	for _, s := range trace {
		if s.kind == stepText {
			texts++
		}
	}
	decided := func() bool { return len(l.said) == texts && len(l.outcome) == texts }
	if p == patternNone || m.onlyPlain && !m.act {
		// Every reply is sealed and nothing stops its audio but a plain
		// hold: each is decided before Close.
		l.untilFor("every fragment decided", 10*time.Second, decided)
	} else {
		// What the session can decide by itself, it decides before Close
		// would make it unknown: the speaker plays out, and the rule
		// reads it, before the check after it.
		deadline := time.Now().Add(2 * time.Second)
		for !decided() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			l.drain()
		}
	}
	m.check(t, l, d, o.conv, "before Close")
	if p == patternNone {
		for r := range replies {
			words := fmt.Sprintf("Reply %d.", r+1)
			if got := l.outcomeOf(words); got != voice.OutcomeConfirmed {
				t.Fatalf("control: reply %d played whole and its words are %s, want confirmed", r+1, outcomeName(got))
			}
			if !savedHolds(o.conv, words) {
				t.Fatalf("control: Saved lost reply %d's words: %+v", r+1, o.conv.Saved())
			}
		}
	}
	if err := o.conv.Close(); err != nil {
		t.Fatal(err)
	}
	l.ended()
	if !l.closed {
		t.Fatal("the events ended without Closed")
	}
	for i := range l.said {
		if e := &l.said[i]; l.outcome[e.Fragment] == 0 {
			t.Fatalf("fragment %q (%q) is undecided at Closed", e.Fragment, e.Text)
		}
	}
	m.check(t, l, d, o.conv, "after Close")
	for r := range replies {
		if m.unknown[r] == "" {
			continue
		}
		if got := l.outcomeOf(fmt.Sprintf("Reply %d.", r+1)); got != voice.OutcomeUnknown {
			t.Fatalf("after Close: reply %d's words are %s, want unknown: %s", r+1, outcomeName(got), m.unknown[r])
		}
	}
}
