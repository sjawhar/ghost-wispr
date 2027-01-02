package voice

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// scriptTrials are the scripts TestTheNoticesTheEndOwesMatchTheScript runs,
// each generated from its own fixed seed (scriptSeed, trial). Together they
// reach every case that the coverage check counts (scriptTally.check).
var scriptTrials = []int{1, 6}

const scriptSeed = 9984

// The words a script is made of. No word a message holds, digit names
// included, is part of a longer word the voice can say: a fragment cut
// inside a word then never makes one of a message's words, so the loop's
// clear of a message the room heard (endHeardResults), which joins only
// confirmed fragments, never ends a message that the counted fragments
// joined do not say.
var (
	scriptMessageWords  = strings.Fields("bridge tunnel garden harbor copper violet meadow lantern orchard glacier canyon pebble falcon walnut saddle thimble quartz juniper cobalt marble")
	scriptVoiceWords    = strings.Fields("moment looking checking office weather coffee minute please sure okay")
	scriptSentenceWords = strings.Fields("the is and of to a now will")
)

// scriptFiller and scriptDigitNames are a copy of the content-word rule's
// filler words and digit names: every text the oracle reads is checked
// against contentWords (scriptTexts.words).
var (
	scriptFiller = func() map[string]bool {
		filler := make(map[string]bool)
		for _, w := range strings.Fields(`a an the and or but so of to in on at by for with from as is are was were be
			been it its s this that i you we they he she there has have had will now`) {
			filler[w] = true
		}
		return filler
	}()
	scriptDigitNames = strings.Fields("zero one two three four five six seven eight nine")
)

// scriptContentWords are the content words of text, by the rule the spec
// states: lower case, split at whatever is no letter or digit, each digit a
// word of its own, its name, and no filler word.
func scriptContentWords(text string) map[string]bool {
	var spaced strings.Builder
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= '0' && r <= '9':
			spaced.WriteString(" " + scriptDigitNames[r-'0'] + " ")
		case unicode.IsLetter(r):
			spaced.WriteRune(r)
		default:
			spaced.WriteByte(' ')
		}
	}
	words := make(map[string]bool)
	for _, w := range strings.Fields(spaced.String()) {
		if !scriptFiller[w] {
			words[w] = true
		}
	}
	return words
}

// scriptTexts reads content words with the test's own rule, and fails the
// test where contentWords disagrees on any text it reads.
type scriptTexts struct {
	t    *testing.T
	read int
}

func (x *scriptTexts) words(text string) map[string]bool {
	x.t.Helper()
	x.read++
	own, loop := scriptContentWords(text), contentWords(text)
	if !mapsEqualBool(own, loop) {
		x.t.Fatalf("control: the test's content words of %q are %v, contentWords gives %v", text, sortedKeys(own), sortedKeys(loop))
	}
	return own
}

func mapsEqualBool(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// scriptMessage is a held message of a script: its Envoy event, its agent,
// its words, and the content words it was built of.
type scriptMessage struct {
	event, agent, text string
	words              []string
}

// scriptSpeech is one speech of the voice: its number, its exchange (1, or 2
// after the script's next exchange), the message whose words it says (-1
// none), and its words.
type scriptSpeech struct {
	id       uint64
	exchange int
	topic    int
	text     string
}

// scriptFragment is one fragment of a speech.
type scriptFragment struct {
	key    string
	speech int
	text   string
}

type scriptStepKind int

const (
	scriptDeliver scriptStepKind = iota
	scriptSpeechStarted
	scriptSaid
	scriptSpeechEnded
	scriptDecided
	scriptNextExchange
	scriptRefuse
	scriptAllow
	scriptDeleteSegments
	scriptDeleteSessions
)

// scriptStep is one step of a script: index is the message delivered, the
// fragment said or decided, or the speech that starts or ends. The clock
// moves advance after it; at is when it ran.
type scriptStep struct {
	kind    scriptStepKind
	index   int
	outcome Outcome
	advance time.Duration
	at      time.Time
}

// noticeScript is one meeting: what the agents send, what the voice says
// and decides, what the store refuses, the deletes of another session, and
// how the meeting ends after its steps (cut). next says whether the next
// meeting starts during the end: 1 before the end's hook, 2 after it, before
// the clearing write.
type noticeScript struct {
	trial     int
	messages  []scriptMessage
	speeches  []scriptSpeech
	fragments []scriptFragment
	steps     []scriptStep
	end       string
	next      int
}

// newNoticeScript generates trial's script.
func newNoticeScript(trial int) *noticeScript {
	rng := rand.New(rand.NewPCG(scriptSeed, uint64(trial)))
	s := &noticeScript{trial: trial}
	s.generateMessages(rng)
	s.generateSpeeches(rng)
	var steps []scriptStep
	hasSecond := rng.IntN(2) == 0
	firstSecond := len(s.speeches)
	if hasSecond {
		firstSecond = rng.IntN(len(s.speeches) + 1)
	}
	for i := range s.speeches {
		if i == firstSecond {
			steps = append(steps, scriptStep{kind: scriptNextExchange})
		}
		s.speeches[i].exchange = 1
		if i >= firstSecond {
			s.speeches[i].exchange = 2
		}
		steps = append(steps, scriptStep{kind: scriptSpeechStarted, index: i})
		for f := range s.fragments {
			if s.fragments[f].speech == i {
				steps = append(steps, scriptStep{kind: scriptSaid, index: f})
			}
		}
		steps = append(steps, scriptStep{kind: scriptSpeechEnded, index: i})
	}
	if hasSecond && firstSecond == len(s.speeches) {
		steps = append(steps, scriptStep{kind: scriptNextExchange})
	}
	firstSaid := func(message int) int {
		return slices.IndexFunc(steps, func(st scriptStep) bool {
			return st.kind == scriptSaid && s.speeches[s.fragments[st.index].speech].topic == message
		})
	}
	// Half the messages come before the first words that say them, so the
	// voice says most of them after they came.
	for i := range s.messages {
		at := rng.IntN(len(steps) + 1)
		if first := firstSaid(i); first >= 0 && rng.IntN(2) == 0 {
			at = rng.IntN(first + 1)
		}
		steps = slices.Insert(steps, at, scriptStep{kind: scriptDeliver, index: i})
	}
	outcomes := []Outcome{OutcomeConfirmed, OutcomeConfirmed, OutcomeUnknown, OutcomeUnknown, OutcomeHeld, OutcomeHeld, 0, 0}
	for f := range s.fragments {
		outcome := outcomes[rng.IntN(len(outcomes))]
		if outcome == 0 {
			continue
		}
		said := slices.IndexFunc(steps, func(st scriptStep) bool { return st.kind == scriptSaid && st.index == f })
		steps = slices.Insert(steps, said+1+rng.IntN(len(steps)-said), scriptStep{kind: scriptDecided, index: f, outcome: outcome})
	}
	if windows := rng.IntN(4); windows > 0 {
		marks := make([]int, 2*windows)
		for i := range marks {
			marks[i] = rng.IntN(len(steps) + 1)
		}
		slices.Sort(marks)
		lifted := rng.IntN(3) > 0
		for i := len(marks) - 1; i >= 0; i-- {
			kind := scriptRefuse
			if i%2 == 1 {
				kind = scriptAllow
				if i == len(marks)-1 && !lifted {
					continue
				}
			}
			steps = slices.Insert(steps, marks[i], scriptStep{kind: kind})
		}
	}
	if rng.IntN(2) == 0 {
		steps = slices.Insert(steps, rng.IntN(len(steps)+1), scriptStep{kind: scriptDeleteSegments})
	}
	if rng.IntN(3) == 0 {
		steps = slices.Insert(steps, rng.IntN(len(steps)+1), scriptStep{kind: scriptDeleteSessions})
	}
	for i := range steps {
		if rng.IntN(6) > 0 {
			steps[i].advance = time.Duration(1+rng.IntN(40)) * time.Millisecond
		}
	}
	s.steps = steps
	return s
}

// generateMessages makes one to three messages from distinct agents, each of
// two to four words no other message has, and some a number whose digits no
// other message has.
func (s *noticeScript) generateMessages(rng *rand.Rand) {
	pool := slices.Clone(scriptMessageWords)
	rng.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	s.messages = make([]scriptMessage, 1+rng.IntN(3))
	for i := range s.messages {
		k := 2 + rng.IntN(3)
		words := slices.Clone(pool[:k])
		pool = pool[k:]
		var tokens []string
		for _, w := range words {
			if rng.IntN(2) == 0 {
				tokens = append(tokens, "the")
			}
			tokens = append(tokens, w)
			if rng.IntN(3) == 0 {
				tokens = append(tokens, scriptSentenceWords[1+rng.IntN(len(scriptSentenceWords)-1)])
			}
		}
		if rng.IntN(3) == 0 {
			digits := rng.Perm(3)[:1+rng.IntN(2)]
			var number strings.Builder
			for _, d := range digits {
				digit := 3*i + 1 + d
				number.WriteString(strconv.Itoa(digit))
				words = append(words, scriptDigitNames[digit])
			}
			tokens = slices.Insert(tokens, rng.IntN(len(tokens)+1), number.String())
		}
		text := strings.Join(tokens, " ") + "."
		s.messages[i] = scriptMessage{
			event: fmt.Sprintf("evt-%d", i+1), agent: fmt.Sprintf("agent-%d", i+1),
			text: strings.ToUpper(text[:1]) + text[1:], words: words,
		}
	}
}

// generateSpeeches makes one to four speeches, most of them about a message:
// all of its words, or some, among other words, in any order. Each is cut
// into one to four fragments anywhere, inside words too.
func (s *noticeScript) generateSpeeches(rng *rand.Rand) {
	s.speeches = make([]scriptSpeech, 1+rng.IntN(4))
	for i := range s.speeches {
		topic := -1
		if rng.IntN(5) > 0 {
			topic = rng.IntN(len(s.messages))
		}
		var tokens []string
		if topic >= 0 {
			words := slices.Clone(s.messages[topic].words)
			rng.Shuffle(len(words), func(a, b int) { words[a], words[b] = words[b], words[a] })
			if rng.IntN(2) == 0 {
				words = words[:1+rng.IntN(len(words)-1)]
			}
			var number strings.Builder
			for _, w := range words {
				if digit := slices.Index(scriptDigitNames, w); digit >= 0 {
					number.WriteString(strconv.Itoa(digit))
					continue
				}
				tokens = append(tokens, w)
			}
			if number.Len() > 0 {
				tokens = append(tokens, number.String())
			}
		}
		for range rng.IntN(3) + boolInt(topic < 0) {
			tokens = append(tokens, scriptVoiceWords[rng.IntN(len(scriptVoiceWords))])
		}
		for range rng.IntN(3) {
			tokens = append(tokens, scriptSentenceWords[rng.IntN(len(scriptSentenceWords))])
		}
		rng.Shuffle(len(tokens), func(a, b int) { tokens[a], tokens[b] = tokens[b], tokens[a] })
		text := " " + strings.Join(tokens, " ") + "."
		s.speeches[i] = scriptSpeech{id: uint64(1000 + i), topic: topic, text: text}
		cuts := []int{0, len(text)}
		for range rng.IntN(4) {
			if at := 1 + rng.IntN(len(text)-1); !slices.Contains(cuts, at) {
				cuts = append(cuts, at)
			}
		}
		slices.Sort(cuts)
		for c := 1; c < len(cuts); c++ {
			s.fragments = append(s.fragments, scriptFragment{
				key: fmt.Sprintf("s%d-f%d", i, c), speech: i, text: text[cuts[c-1]:cuts[c]],
			})
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *noticeScript) crash() bool { return strings.HasPrefix(s.end, "crash") }

// describe is the script as it ran, for a failure to name.
func (s *noticeScript) describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed (%d, %d), end %q, next meeting %d\n", scriptSeed, s.trial, s.end, s.next)
	for i := range s.messages {
		fmt.Fprintf(&b, "  message %s from %s: %q, words %v\n", s.messages[i].event, s.messages[i].agent, s.messages[i].text, s.messages[i].words)
	}
	for i := range s.steps {
		st := &s.steps[i]
		fmt.Fprintf(&b, "  %8s ", st.at.Sub(loopBase))
		switch st.kind {
		case scriptDeliver:
			fmt.Fprintf(&b, "deliver %s", s.messages[st.index].event)
		case scriptSpeechStarted:
			fmt.Fprintf(&b, "speech %d starts in exchange %d", s.speeches[st.index].id, s.speeches[st.index].exchange)
		case scriptSaid:
			f := &s.fragments[st.index]
			fmt.Fprintf(&b, "said %s of speech %d: %q", f.key, s.speeches[f.speech].id, f.text)
		case scriptSpeechEnded:
			fmt.Fprintf(&b, "speech %d ends", s.speeches[st.index].id)
		case scriptDecided:
			fmt.Fprintf(&b, "decided %s: %s", s.fragments[st.index].key, map[Outcome]string{OutcomeConfirmed: "confirmed", OutcomeHeld: "held", OutcomeUnknown: "unknown"}[st.outcome])
		case scriptNextExchange:
			b.WriteString("the exchange ends; the next opens")
		case scriptRefuse:
			b.WriteString("the store refuses said rows")
		case scriptAllow:
			b.WriteString("the store takes said rows")
		case scriptDeleteSegments:
			b.WriteString("segments of session other deleted")
		case scriptDeleteSessions:
			b.WriteString("session other deleted")
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// dropRefusals drops refuseSaidRows' triggers from store.
func dropRefusals(t *testing.T, store *storage.SQLiteStore) {
	t.Helper()
	for _, trigger := range []string{"refuse_said_insert", "refuse_said_update"} {
		if _, err := store.DB().Exec(`DROP TRIGGER IF EXISTS ` + trigger); err != nil {
			t.Fatal(err)
		}
	}
}

// scriptSend hands e to the voice's conversation and fails the test unless
// the loop took it.
func scriptSend(t *testing.T, m *midSpeech, e *TalkEvent) {
	t.Helper()
	if !m.c.send(*e) {
		t.Fatalf("control: the loop did not take %+v", *e)
	}
}

// cut is s ended after its first k steps as end says, the next meeting
// starting during the end as next says; a crash has no next meeting.
func (s *noticeScript) cut(k int, end string, next int) *noticeScript {
	c := *s
	c.steps = slices.Clone(s.steps[:k])
	c.end, c.next = end, next
	if c.crash() {
		c.next = 0
	}
	return &c
}

// run runs s's steps on m and ends the meeting as s says. It returns the
// agents the store owes a notice, as the store that ends the meeting holds
// them: the crash image's for a crash.
func (s *noticeScript) run(t *testing.T, m *midSpeech) []string {
	s.play(t, m, nil)
	return s.finish(t, m)
}

// play runs s's steps on m, noting when each ran, and calls after, if set,
// after each: after(k) follows the first k steps.
func (s *noticeScript) play(t *testing.T, m *midSpeech, after func(k int)) {
	refused := false
	for i := range s.steps {
		st := &s.steps[i]
		st.at = m.r.clock.Now()
		switch st.kind {
		case scriptDeliver:
			msg := &s.messages[st.index]
			m.deliver(msg.event, msg.agent, msg.text)
		case scriptSpeechStarted:
			scriptSend(t, m, &TalkEvent{Kind: SpeechStarted, Speech: s.speeches[st.index].id})
		case scriptSaid:
			f := &s.fragments[st.index]
			scriptSend(t, m, &TalkEvent{Kind: Said, Speech: s.speeches[f.speech].id, Fragment: f.key, Text: f.text})
		case scriptSpeechEnded:
			scriptSend(t, m, &TalkEvent{Kind: SpeechEnded, Speech: s.speeches[st.index].id})
		case scriptDecided:
			f := &s.fragments[st.index]
			scriptSend(t, m, &TalkEvent{Kind: Delivered, Speech: s.speeches[f.speech].id, Fragments: []string{f.key}, Outcome: st.outcome})
		case scriptNextExchange:
			m.openExchange(2)
		case scriptRefuse:
			if !refused {
				m.refuseSaidRows()
			}
			refused = true
		case scriptAllow:
			dropRefusals(t, m.store)
			refused = false
		case scriptDeleteSegments:
			m.r.l.SegmentsDeleted("other")
		case scriptDeleteSessions:
			m.r.l.SessionsDeleted([]string{"other"})
		}
		m.r.clock.Advance(st.advance)
		if after != nil {
			after(i + 1)
		}
	}
}

// crashImage is what a crash at this instant leaves: a copy of m's store
// with the writes the loop has queued done, and nothing else, as no pause,
// no end and no time passes first. It returns the agents to whom the next
// start's recovery of the copy owes a notice.
func crashImage(t *testing.T, m *midSpeech) []string {
	t.Helper()
	m.c.barrier(t)
	drainRecord(t, m.r)
	image := filepath.Join(t.TempDir(), "crash.db")
	if _, err := m.store.DB().Exec(`VACUUM INTO ?`, image); err != nil {
		t.Fatal(err)
	}
	next, err := storage.NewSQLiteStore(image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()
	// The disk that refused the rows before the crash takes the start's
	// writes.
	dropRefusals(t, next)
	ended, err := next.RecoverStaleSessions(t.TempDir(), "")
	if err != nil || !slices.Equal(ended, []string{"sess-1"}) {
		t.Fatalf("control: the recovery ended %v, %v; want the meeting sess-1", ended, err)
	}
	var owed []string
	for _, notice := range owedNotices(t, next) {
		owed = append(owed, notice.Target)
	}
	slices.Sort(owed)
	return owed
}

// finish ends the meeting on m as s says, once its steps ran, and returns
// the agents the store owes a notice: the crash image's for a crash.
func (s *noticeScript) finish(t *testing.T, m *midSpeech) []string {
	m.c.barrier(t)
	startNext := func() {
		recordMeeting(t, m.store, "sess-2")
		m.r.startSession("sess-2")
	}
	switch s.end {
	case "pause", "crash after a pause wrote the rows":
		m.r.closeGate()
	case "stop":
		m.r.l.Close()
	}
	store := m.store
	if s.crash() {
		eventually(t, "the voice closed", func() bool {
			m.r.l.mu.Lock()
			defer m.r.l.mu.Unlock()
			return len(m.r.l.talks) == 0
		})
		drainRecord(t, m.r)
		image := filepath.Join(t.TempDir(), "crash.db")
		if _, err := m.store.DB().Exec(`VACUUM INTO ?`, image); err != nil {
			t.Fatal(err)
		}
		next, err := storage.NewSQLiteStore(image)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = next.Close() })
		// The disk that refused the rows before the crash takes the start's
		// writes.
		dropRefusals(t, next)
		ended, err := next.RecoverStaleSessions(t.TempDir(), "")
		if err != nil || !slices.Equal(ended, []string{"sess-1"}) {
			t.Fatalf("control: the recovery ended %v, %v; want the meeting sess-1", ended, err)
		}
		store = next
	} else {
		if s.next == 1 {
			startNext()
		}
		m.r.l.BeforeSessionEnd("sess-1")
		if s.next == 2 {
			startNext()
		}
		// The refusals are of the voice's said rows: the end's clearing write
		// also changes said rows, and the triggers would refuse all of it.
		dropRefusals(t, m.store)
		if err := m.store.EndSession("sess-1", loopBase.Add(time.Hour), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	var owed []string
	for _, notice := range owedNotices(t, store) {
		owed = append(owed, notice.Target)
	}
	slices.Sort(owed)
	return owed
}

// scriptHeard is what the script says once its steps ran: when each
// fragment was said and its outcome (0 for none), the fragments in the order
// they were said, and when each message came, if it did.
type scriptHeard struct {
	at      []time.Time
	outcome []Outcome
	order   []int
	came    []time.Time
	sent    []bool
}

func (s *noticeScript) heard() *scriptHeard {
	h := &scriptHeard{
		at: make([]time.Time, len(s.fragments)), outcome: make([]Outcome, len(s.fragments)),
		came: make([]time.Time, len(s.messages)), sent: make([]bool, len(s.messages)),
	}
	for i := range s.steps {
		st := &s.steps[i]
		switch st.kind {
		case scriptSaid:
			h.at[st.index] = st.at
			h.order = append(h.order, st.index)
		case scriptDecided:
			h.outcome[st.index] = st.outcome
		case scriptDeliver:
			h.came[st.index], h.sent[st.index] = st.at, true
		}
	}
	return h
}

// says is the oracle: whether, by the script alone, the voice said message
// msg. In some one exchange, the fragments said after the message came that
// count (confirmed, unknown, and, with undecided, those not decided), joined
// within each run of one speech that no fragment that does not count breaks,
// hold more than half of its content words. why says what each exchange
// held.
func (s *noticeScript) says(x *scriptTexts, h *scriptHeard, msg int, undecided bool) (said bool, why string) {
	words := s.messages[msg].words
	var reasons []string
	for _, exchange := range []int{1, 2} {
		heard := make(map[string]bool)
		var run strings.Builder
		speech, open := -1, false
		flush := func() {
			for w := range x.words(run.String()) {
				heard[w] = true
			}
			run.Reset()
			open = false
		}
		for _, f := range h.order {
			frag := &s.fragments[f]
			if s.speeches[frag.speech].exchange != exchange {
				continue
			}
			switch o := h.outcome[f]; {
			case o == OutcomeConfirmed, o == OutcomeUnknown, o == 0 && undecided:
			default:
				flush()
				continue
			}
			if open && frag.speech != speech {
				flush()
			}
			speech, open = frag.speech, true
			if h.at[f].After(h.came[msg]) {
				run.WriteString(frag.text)
			}
		}
		flush()
		var matched []string
		for _, w := range words {
			if heard[w] {
				matched = append(matched, w)
			}
		}
		reasons = append(reasons, fmt.Sprintf("exchange %d holds %v of %v", exchange, matched, words))
		if 2*len(matched) > len(words) {
			said = true
		}
	}
	return said, strings.Join(reasons, "; ")
}

// scriptCounts are the cases trials reached.
type scriptCounts struct {
	texts, notices, said, unsaid, saidSecond, saidUndecided, limit4                  int
	refusedSaid, deleteBeforeSaid, next, held, heldLateRefused, ties, cutInsideWords int
	refusedOnly                                                                      int
}

// scriptTally sums the counts of every trial.
type scriptTally struct {
	mu     sync.Mutex
	trials int
	ends   map[string]int
	scriptCounts
}

// TestTheNoticesTheEndOwesMatchTheScript fails if the notices the store owes
// once a meeting ends differ from those an oracle computes from the script
// alone: a held message the voice never said owes its agent one, and one it
// said owes none. Each trial is a script from a fixed seed: one to three
// held messages from distinct agents, each with words no other has, coming
// before, during or after the voice's speech; the voice's speeches, in one
// exchange or two, saying a message whole, in part, not at all, or before it
// came, cut into fragments anywhere; the voice's outcome for each fragment,
// in any order, or none; refusals of the said rows the loop writes; and
// deletes of another session. The meeting ends after every step of the
// script, each time in a run of its own, in each of three ways: with the
// gate open, at a pause and at a stop, with the next meeting starting before
// the end's hook, after it, or not at all, in turn. A crash after a pause
// ends it once, after a step that the seed picks. One more run takes a crash
// image after every step, as a crash there leaves the store, with no pause
// and no end first, and the next start recovers each image.
//
// The oracle never asks the loop or the store what it decided. A message is
// said when, in some one exchange, the counted fragments said after it came,
// joined within each run, hold more than half its content words. The one
// exclusion the spec names that a script can reach is counted, not failed:
// after a crash, a message said only by words still undecided may get a
// notice.
func TestTheNoticesTheEndOwesMatchTheScript(t *testing.T) {
	assertScriptWords(t)
	tally := &scriptTally{ends: make(map[string]int)}
	t.Cleanup(func() { tally.check(t) })
	for _, trial := range scriptTrials {
		t.Run(fmt.Sprintf("seed_%02d", trial), func(t *testing.T) {
			t.Parallel() // its runs take the slots (runParallel): a seed that held one while they wait would deadlock
			script := newNoticeScript(trial)
			tally.seed()
			t.Run("a crash image after each step", func(t *testing.T) {
				runParallel(t)
				s := script.cut(len(script.steps), scriptCrashImage, 0)
				m := newMidSpeech(t)
				s.play(t, m, func(k int) {
					owed := crashImage(t, m)
					c := s.cut(k, scriptCrashImage, 0)
					failed := t.Failed()
					c.compare(t, tally, owed)
					if !failed && t.Failed() {
						t.Fatalf("the crash image after step %d of the script:\n%s", k, c.describe())
					}
				})
			})
			crashAt := (7*trial + 3) % (len(script.steps) + 1)
			for k := range len(script.steps) + 1 {
				for e, end := range midSpeechEnds {
					if strings.HasPrefix(end, "crash") && k != crashAt {
						continue
					}
					t.Run(fmt.Sprintf("ended after step %02d by %s", k, end), func(t *testing.T) {
						runParallel(t)
						s := script.cut(k, end, (trial+k+e)%3)
						t.Cleanup(func() {
							if t.Failed() {
								t.Logf("the script:\n%s", s.describe())
							}
						})
						m := newMidSpeech(t)
						owed := s.run(t, m)
						s.compare(t, tally, owed)
					})
				}
			}
		})
	}
}

// scriptCrashImage names the end of a script that a crash image cuts short.
const scriptCrashImage = "crash image after a step"

// compare fails the trial where the owed notices differ from the oracle's.
func (s *noticeScript) compare(t *testing.T, tally *scriptTally, owed []string) {
	x := &scriptTexts{t: t}
	h := s.heard()
	for i := range s.messages {
		msg := &s.messages[i]
		if got := x.words(msg.text); !mapsEqualBool(got, wordSet(msg.words)) {
			t.Fatalf("control: message %s was built of %v, its text holds %v", msg.event, msg.words, sortedKeys(got))
		}
	}
	for _, agent := range owed {
		if !slices.ContainsFunc(s.messages, func(msg scriptMessage) bool { return msg.agent == agent }) {
			t.Errorf("the store owes a notice to %s, who sent no message", agent)
		}
	}
	if len(slices.Compact(slices.Clone(owed))) != len(owed) {
		t.Errorf("the store owes %q: an agent twice", owed)
	}
	var counts scriptCounts
	for i := range s.messages {
		msg := &s.messages[i]
		owes := slices.Contains(owed, msg.agent)
		if !h.sent[i] {
			if owes {
				t.Errorf("the store owes a notice to %s, whose message never came", msg.agent)
			}
			continue
		}
		said, why := s.says(x, h, i, true)
		decided, _ := s.says(x, h, i, false)
		switch {
		case !said:
			counts.unsaid++
		case !decided:
			counts.said++
			counts.saidUndecided++
		default:
			counts.said++
		}
		if said && s.saidOnlyInSecond(x, h, i) {
			counts.saidSecond++
		}
		if said && (decided || !s.crash()) && !s.saysInStore(x, h, i) {
			counts.refusedOnly++
		}
		if owes == !said {
			continue
		}
		if owes && s.crash() && !decided {
			counts.limit4++
			t.Logf("excluded (a crash, words undecided): the store owes %s a notice; %s\n%s", msg.agent, why, s.describe())
			continue
		}
		t.Errorf("the store owes %s a notice: %v; the oracle says %v: %s", msg.agent, owes, !said, why)
	}
	s.coverage(h, &counts)
	counts.notices, counts.texts = len(owed), x.read
	tally.add(s, &counts)
}

// saysInStore is the oracle for msg with only the fragments that the store
// took: it drops those said since the refusal still in force once the steps
// ran. An end that read the voice's words from the said rows would miss the
// rest.
func (s *noticeScript) saysInStore(x *scriptTexts, h *scriptHeard, msg int) bool {
	from := -1
	for i := range s.steps {
		switch s.steps[i].kind {
		case scriptRefuse:
			if from < 0 {
				from = i
			}
		case scriptAllow:
			from = -1
		}
	}
	if from < 0 {
		return true
	}
	refused := make(map[int]bool)
	for _, st := range s.steps[from:] {
		if st.kind == scriptSaid {
			refused[st.index] = true
		}
	}
	stored := *h
	stored.order = slices.DeleteFunc(slices.Clone(h.order), func(f int) bool { return refused[f] })
	said, _ := s.says(x, &stored, msg, true)
	return said
}

func wordSet(words []string) map[string]bool {
	set := make(map[string]bool, len(words))
	for _, w := range words {
		set[w] = true
	}
	return set
}

// saidOnlyInSecond reports whether message msg is said by the words of the
// second exchange and not by the first's.
func (s *noticeScript) saidOnlyInSecond(x *scriptTexts, h *scriptHeard, msg int) bool {
	first := *s
	first.speeches = slices.Clone(s.speeches)
	for i := range first.speeches {
		if first.speeches[i].exchange == 2 {
			first.speeches[i].exchange = 0
		}
	}
	said, _ := first.says(x, h, msg, true)
	return !said
}

// coverage counts the cases the trial reached that the controls depend on.
func (s *noticeScript) coverage(h *scriptHeard, c *scriptCounts) {
	refused, deleted, ended := false, false, false
	for i := range s.steps {
		st := &s.steps[i]
		switch st.kind {
		case scriptRefuse:
			refused = true
		case scriptAllow:
			refused = false
		case scriptDeleteSegments:
			deleted = true
		case scriptNextExchange:
			ended = true
		case scriptSaid:
			if refused {
				c.refusedSaid++
			}
			if deleted {
				c.deleteBeforeSaid++
				deleted = false
			}
			if text := s.fragments[st.index].text; st.index+1 < len(s.fragments) &&
				s.fragments[st.index+1].speech == s.fragments[st.index].speech && unicode.IsLetter(rune(text[len(text)-1])) &&
				unicode.IsLetter(rune(s.fragments[st.index+1].text[0])) {
				c.cutInsideWords++
			}
			for m := range s.messages {
				if h.sent[m] && h.came[m].Equal(st.at) {
					c.ties++
				}
			}
		case scriptDecided:
			if st.outcome == OutcomeHeld {
				c.held++
				if refused && ended && s.speeches[s.fragments[st.index].speech].exchange == 1 {
					c.heldLateRefused++
				}
			}
		}
	}
	c.next = boolInt(s.next > 0)
}

// seed counts a trial's script.
func (tally *scriptTally) seed() {
	tally.mu.Lock()
	defer tally.mu.Unlock()
	tally.trials++
}

// add counts what one run of a trial's script, cut at a step, reached.
func (tally *scriptTally) add(s *noticeScript, c *scriptCounts) {
	tally.mu.Lock()
	defer tally.mu.Unlock()
	tally.ends[s.end]++
	tally.texts += c.texts
	tally.said += c.said
	tally.unsaid += c.unsaid
	tally.saidSecond += c.saidSecond
	tally.saidUndecided += c.saidUndecided
	tally.limit4 += c.limit4
	tally.refusedSaid += c.refusedSaid
	tally.deleteBeforeSaid += c.deleteBeforeSaid
	tally.next += c.next
	tally.held += c.held
	tally.heldLateRefused += c.heldLateRefused
	tally.ties += c.ties
	tally.notices += c.notices
	tally.cutInsideWords += c.cutInsideWords
	tally.refusedOnly += c.refusedOnly
}

// check reports what the trials covered, and fails a full run that missed a
// case the controls depend on: a script that never reaches a case cannot
// fail on it.
func (tally *scriptTally) check(t *testing.T) {
	tally.mu.Lock()
	defer tally.mu.Unlock()
	t.Logf("%d trials (seeds (%d, t) for t in %v); ends %v; messages said %d (only by the second exchange %d, only with undecided words %d), unsaid %d; notices owed %d; "+
		"crash exclusions %d; fragments said while the store refused said rows %d; messages said only by words the store refused %d; other-session deletes before words %d; "+
		"next meeting during the end %d; held outcomes %d (after their exchange ended, the store refusing said rows, %d); words cut across fragments %d; "+
		"words said at the instant a message came %d; texts checked against contentWords %d",
		tally.trials, scriptSeed, scriptTrials, tally.ends, tally.said, tally.saidSecond, tally.saidUndecided, tally.unsaid, tally.notices,
		tally.limit4, tally.refusedSaid, tally.refusedOnly, tally.deleteBeforeSaid, tally.next, tally.held, tally.heldLateRefused, tally.cutInsideWords, tally.ties, tally.texts)
	if tally.trials < len(scriptTrials) {
		return
	}
	for _, end := range append(slices.Clone(midSpeechEnds), scriptCrashImage) {
		if tally.ends[end] == 0 {
			t.Errorf("control: no run ended by %q", end)
		}
	}
	for name, n := range map[string]int{
		"a message said": tally.said, "a message unsaid": tally.unsaid, "a message said only by the second exchange": tally.saidSecond,
		"a message said only with undecided words": tally.saidUndecided, "a fragment said while the store refused said rows": tally.refusedSaid,
		"a message said only by words the store refused": tally.refusedOnly, "an other-session delete before words": tally.deleteBeforeSaid,
		"a next meeting during the end": tally.next, "a held outcome": tally.held, "a word cut across fragments": tally.cutInsideWords,
	} {
		if n == 0 {
			t.Errorf("control: no trial reached %s", name)
		}
	}
}

// assertScriptWords fails if a word a message can hold is part of a longer
// word the voice can say (scriptMessageWords).
func assertScriptWords(t *testing.T) {
	t.Helper()
	spoken := slices.Concat(scriptMessageWords, scriptVoiceWords, scriptSentenceWords)
	for _, w := range slices.Concat(scriptMessageWords, scriptDigitNames) {
		for _, longer := range spoken {
			if longer != w && strings.Contains(longer, w) {
				t.Fatalf("control: the message word %q is part of the word %q the voice can say", w, longer)
			}
		}
	}
}
