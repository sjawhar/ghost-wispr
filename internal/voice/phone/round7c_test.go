package phone

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The tests of Sol's seventh review, lane C (round 7 of sjawhar/ghost-wispr
// #361, INFRA-10431): a plain yes is timed by Sami's speech run in the
// page's microphone audio against the page's report that it played the
// proposal's last loud audio, both on the server's clock; the line that
// asks him to say yes again asks only about its own proposal, asks at most
// twice, and drops the proposal when it cannot play; and the page's input
// latency widens the window. Their helpers start with r7c.

// r7cLine is the length, in frames, of the line r7Again as the fake
// synthesizer makes it (outClip): every frame of it is loud.
const r7cLine = int64(SpeakerRate/10 + len(r7Again)*SpeakerRate/50)

// r7cPage is a call's page that plays what it is sent in real time, 10 ms
// of it every 10 ms, reports what it played every 10 ms as the page does,
// and answers a flush at once. While held (hold) it plays nothing more, and
// reports what it played before; report has it play at once all it was
// sent. failNext has its socket fail that many messages of audio.
type r7cPage struct {
	mu     sync.Mutex
	sp     *Speaker
	gen    int64 // the generation it plays, as the flushes set it
	played int64 // the frames it played of gen
	held   bool
	fail   int
}

func (p *r7cPage) send(text bool, data []byte) error {
	if !text {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.fail > 0 {
			p.fail--
			return errors.New("the page's socket failed")
		}
		return nil
	}
	var m struct {
		Type string `json:"type"`
		Gen  int64  `json:"gen"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	if m.Type == "flush" {
		p.mu.Lock()
		old, played, sp := p.gen, p.played, p.sp
		p.gen, p.played = m.Gen, 0
		p.mu.Unlock()
		if sp != nil {
			go sp.Flushed(old, played)
		}
	}
	return nil
}

// play has the page play the speaker's audio until the test ends.
func (p *r7cPage) play(t *testing.T, s *Speaker) {
	t.Helper()
	p.mu.Lock()
	p.sp = s
	p.mu.Unlock()
	stop, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	go func() {
		defer close(done)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			s.mu.Lock()
			gen, written := s.gen, s.written
			s.mu.Unlock()
			p.mu.Lock()
			if p.gen == gen && !p.held {
				p.played = min(p.played+SpeakerRate/100, written)
			}
			gen, played := p.gen, p.played
			p.mu.Unlock()
			s.Played(gen, played)
		}
	}()
}

// hold stops the page's play (on), or lets it go on.
func (p *r7cPage) hold(on bool) {
	p.mu.Lock()
	p.held = on
	p.mu.Unlock()
}

// failNext has the page's socket fail the next n messages of audio.
func (p *r7cPage) failNext(n int) {
	p.mu.Lock()
	p.fail = n
	p.mu.Unlock()
}

// report has the page play at once all it was sent, and report it. The
// report that reached it came between before and after.
func (p *r7cPage) report() (before, after time.Time) {
	before = time.Now()
	p.mu.Lock()
	s := p.sp
	p.mu.Unlock()
	s.mu.Lock()
	gen, written := s.gen, s.written
	s.mu.Unlock()
	p.mu.Lock()
	if p.gen == gen {
		p.played = written
	}
	gen, played := p.gen, p.played
	p.mu.Unlock()
	s.Played(gen, played)
	return before, time.Now()
}

// r7cCall is a call on a fake voice, with f's audit, whose page is an
// r7cPage.
func r7cCall(t *testing.T, f *Functions) (*Call, *fakeConv, *r7cPage) {
	t.Helper()
	conv := newFakeConv()
	pg := &r7cPage{}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit,
		Send: pg.send, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	pg.play(t, c.Speaker())
	t.Cleanup(c.Close)
	return c, conv, pg
}

// r7cMic is a call's page's microphone: from when it starts, it sends the
// call each 20 ms frame of its audio once the frame is whole, checking
// every 5 ms, in one message for the frames due. Its audio is silence, but
// while Sami speaks (say): a 200 Hz tone at about -20 dBFS. A trigger
// (when) has him speak a while after the call first meets a condition;
// hold keeps the frames from the call until a time, then sends them at
// once.
type r7cMic struct {
	c     *Call
	start time.Time

	mu    sync.Mutex
	sent  int64 // the frames sent
	spans [][2]time.Time
	until time.Time
	wants []r7cWant
}

// r7cWant is a trigger of r7cMic.when.
type r7cWant struct {
	cond     func() bool
	delay, d time.Duration
	at       chan time.Time
}

// r7cListen starts call c's microphone, which stops before the call ends.
func r7cListen(t *testing.T, c *Call) *r7cMic {
	t.Helper()
	m := &r7cMic{c: c, start: time.Now()}
	stop, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	go func() {
		defer close(done)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-tick.C:
				m.tick(now)
			}
		}
	}()
	return m
}

// tick fires the triggers whose condition holds, and sends the frames due
// at now, unless held.
func (m *r7cMic) tick(now time.Time) {
	m.mu.Lock()
	for i := 0; i < len(m.wants); {
		w := m.wants[i]
		if !w.cond() {
			i++
			continue
		}
		m.spans = append(m.spans, [2]time.Time{now.Add(w.delay), now.Add(w.delay + w.d)})
		w.at <- now
		m.wants = slices.Delete(m.wants, i, i+1)
	}
	if now.Before(m.until) {
		m.mu.Unlock()
		return
	}
	from, due := m.sent, int64(now.Sub(m.start)/micFrameTime)
	m.sent = max(m.sent, due)
	spans := slices.Clone(m.spans)
	m.mu.Unlock()
	if due <= from {
		return
	}
	data := make([]byte, 0, 2*micFrame*int(due-from))
	for k := from; k < due; k++ {
		at := m.start.Add(time.Duration(k) * micFrameTime)
		loud := slices.ContainsFunc(spans, func(s [2]time.Time) bool { return s[0].Before(at.Add(micFrameTime)) && s[1].After(at) })
		for i := range int64(micFrame) {
			v := 0.0
			if loud {
				v = 4634 * math.Sin(2*math.Pi*200*float64(k*micFrame+i)/MicRate)
			}
			data = binary.LittleEndian.AppendUint16(data, uint16(int16(v)))
		}
	}
	m.c.Mic(data)
}

// say has Sami speak for d from from, which must be after the frames the
// microphone sent.
func (m *r7cMic) say(t *testing.T, from time.Time, d time.Duration) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if sent := m.start.Add(time.Duration(m.sent) * micFrameTime); from.Before(sent) {
		t.Fatalf("Sami's speech at %v is before the end of the frames the microphone sent, %v", from, sent)
	}
	m.spans = append(m.spans, [2]time.Time{from, from.Add(d)})
}

// when has Sami speak for d, delay after the first tick at which cond
// holds; the channel it returns gets that tick's time.
func (m *r7cMic) when(cond func() bool, delay, d time.Duration) <-chan time.Time {
	at := make(chan time.Time, 1)
	m.mu.Lock()
	m.wants = append(m.wants, r7cWant{cond: cond, delay: delay, d: d, at: at})
	m.mu.Unlock()
	return at
}

// hold keeps the microphone's frames from the call until until.
func (m *r7cMic) hold(until time.Time) {
	m.mu.Lock()
	m.until = until
	m.mu.Unlock()
}

// r7cWait is the time trigger at fired at.
func r7cWait(t *testing.T, what string, at <-chan time.Time) time.Time {
	t.Helper()
	select {
	case x := <-at:
		return x
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return time.Time{}
	}
}

// r7cQueued is where the play order's queued end of call c is.
func r7cQueued(c *Call) int64 { return c.Speaker().Position().Queued }

// r7cPlayed reports whether call c's page played to pos in the play order.
func r7cPlayed(c *Call, pos int64) func() bool {
	return func() bool { return c.Speaker().Position().Played >= pos }
}

// r7cIdle reports whether call c plays no line and has none queued.
func r7cIdle(c *Call) bool {
	c.lineMu.Lock()
	defer c.lineMu.Unlock()
	return !c.linePlaying
}

// r7cWrite writes n frames to sp, 10 ms a write: a loud 200 Hz tone, or
// samples of 1 and -1, which are audio but no loud audio.
func r7cWrite(t *testing.T, sp *Speaker, n int, loud bool) {
	t.Helper()
	frame := make([]int16, SpeakerRate/100)
	for k := 0; k < n; k += len(frame) {
		for i := range frame {
			frame[i] = int16(1 - 2*(i%2))
			if loud {
				frame[i] = int16(4634 * math.Sin(2*math.Pi*200*float64(k+i)/SpeakerRate))
			}
		}
		if err := sp.Write(frame); err != nil {
			t.Fatal(err)
		}
	}
}

// r7cPlay is how the voice's proposal plays (r7cProposal): beforeEnd runs
// right before the page reports its last loud audio played, atEnd right
// after, with the time after that report; loudTail makes its last 500 ms
// loud too.
type r7cPlay struct {
	beforeEnd func()
	atEnd     func(after time.Time)
	loudTail  bool
}

// r7cProposal has Sami ask for an answer on the hosted query service ask,
// in call c of page pg, and the voice say its proposal in one speech: 300
// ms of loud audio, which the held page reports played at once, at a time
// between e0 and e1, then 500 ms of quiet audio, 100 ms each 100 ms,
// reported as it comes. Its one fragment is delivered confirmed at
// delivered, then the speech ends, and the page plays on by itself. It
// returns once the call took the proposal as heard to its end.
func r7cProposal(t *testing.T, c *Call, conv *fakeConv, pg *r7cPage, f *Functions, play r7cPlay) (id string, e0, e1, delivered time.Time) {
	t.Helper()
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Answer the hosted query service ask with option two.")
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	r := conv.answer(t, "c2")
	sentence := propSentence(r)
	if sentence == "" {
		t.Fatalf("answer_ask = %+v, want a proposal", r)
	}
	pg.hold(true)
	conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 1}
	waitFor(t, "the voice's speech to start", func() bool { return r7cCount(f.cfg.Audit, "speech_started") > 0 })
	conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "y1", Text: sentence}
	r7cWrite(t, c.Speaker(), 3*SpeakerRate/10, true)
	if play.beforeEnd != nil {
		play.beforeEnd()
	}
	e0, e1 = pg.report()
	if play.atEnd != nil {
		play.atEnd(e1)
	}
	for range 5 {
		time.Sleep(100 * time.Millisecond)
		r7cWrite(t, c.Speaker(), SpeakerRate/10, play.loudTail)
		pg.report()
	}
	delivered = time.Now()
	conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"y1"}, Outcome: voice.OutcomeConfirmed, At: delivered}
	conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
	waitFor(t, "Sami to hear the proposal", func() bool { p, ok := f.proposalOf(c.fc.key); return ok && p.heard })
	pg.hold(false)
	return actOf(r), e0, e1, delivered
}

// r7cYes has Sami say "Yes." in a turn the engine reports began at engine:
// the report and the words come 100 ms after both engine and spoke (zero
// for none), when his speech ended. It returns once the call took them.
func r7cYes(t *testing.T, c *Call, conv *fakeConv, engine, spoke time.Time) {
	t.Helper()
	last := engine
	if spoke.After(last) {
		last = spoke
	}
	time.Sleep(time.Until(last.Add(100 * time.Millisecond)))
	conv.events <- voice.TalkEvent{Kind: voice.UserSpeechStarted, At: engine}
	r6Piece(t, c, conv, "Yes.")
}

// r7cCount is how many audit events are named event.
func r7cCount(a *Audit, event string) int {
	n := 0
	for _, e := range a.Events() {
		if e.Event == event {
			n++
		}
	}
	return n
}

// r7cLast is the fields of the last audit event named event, or nil.
func r7cLast(a *Audit, event string) map[string]any {
	var fields map[string]any
	for _, e := range a.Events() {
		if e.Event == event {
			fields = e.Fields
		}
	}
	return fields
}

// r7cLineFor reports whether event about the line r7Again was audited for
// proposal id.
func r7cLineFor(a *Audit, event, id string) bool {
	return slices.ContainsFunc(outEvents(a, event, r7Again), func(e map[string]any) bool { return e["act"] == id })
}

// r7cHeardAt is when the audit took the word that the line r7Again asking
// about proposal id ended.
func r7cHeardAt(t *testing.T, a *Audit, id string) time.Time {
	t.Helper()
	var at time.Time
	outWait(t, "the line about "+id+" to end", func() bool {
		for _, e := range a.Events() {
			if e.Event == "outcome_heard" && e.Fields["line"] == r7Again && e.Fields["act"] == id {
				at = e.At
				return true
			}
		}
		return false
	})
	return at
}

// TestAYesBegunTooEarlyAfterTheLineAsksAgainAtMostTwice fails if a plain
// yes whose one speech run began after the last loud audio of "Say yes
// again to send it." but inside the audio window is taken for that line's
// echo, so that nothing answers it, or if the program asks again more than
// twice (VoiceAgentFull's change 5): the first such yes must have the line
// play again, and a second must drop the proposal, with "Not sent." played
// and the voice told. The controls: a yes whose run began 500 ms after the
// line commits it; and one whose run began 400 ms before the line's last
// loud audio is its echo, though the engine reports the turn began 1 s
// after the line ended: nothing is sent, and no line plays again.
func TestAYesBegunTooEarlyAfterTheLineAsksAgainAtMostTwice(t *testing.T) {
	const ms = time.Millisecond
	// asked has Sami say "Yes." with no speech run in the microphone audio
	// to a proposal heard to its end, which has the program ask again, and
	// has him speak for d, delay after the page played to lead frames before
	// the line's end; it returns when the page did.
	asked := func(t *testing.T, lead int64, delay, d time.Duration) (*Call, *fakeConv, *Functions, *r7cMic, string, time.Time) {
		t.Helper()
		f := outFunctions(t, outMade(t))
		c, conv, pg := r7cCall(t, f)
		m := r7cListen(t, c)
		id, _, _, delivered := r7cProposal(t, c, conv, pg, f, r7cPlay{})
		line := m.when(r7cPlayed(c, r7cQueued(c)+r7cLine-lead), delay, d)
		r7cYes(t, c, conv, delivered.Add(100*ms), time.Time{})
		return c, conv, f, m, id, r7cWait(t, "the line to play", line)
	}
	t.Run("a yes 150 ms after the line, twice", func(t *testing.T) {
		t.Parallel()
		c, conv, f, m, id, at := asked(t, 0, 150*ms, 400*ms)
		time.Sleep(time.Until(at.Add(600 * ms)))
		second := m.when(r7cPlayed(c, r7cQueued(c)+r7cLine), 150*ms, 400*ms)
		r7cYes(t, c, conv, at.Add(450*ms), at.Add(550*ms))
		at = r7cWait(t, "the line to play a second time, for a yes begun too early", second)
		r7cYes(t, c, conv, at.Add(450*ms), at.Add(550*ms))
		outWait(t, "the third unsure yes to drop the proposal", func() bool { return f.ActState(id) == StateDropped })
		outWait(t, "\"Not sent.\" to play", func() bool {
			return slices.ContainsFunc(outEvents(f.cfg.Audit, "outcome_played", lineNotSent), func(e map[string]any) bool { return e["act"] == id })
		})
		waitFor(t, "the voice to be told", func() bool { return conv.told("could still not be timed") > 0 })
		if n := len(outEvents(f.cfg.Audit, "outcome_played", r7Again)); n != 2 {
			t.Errorf("the line %q played %d times; want twice", r7Again, n)
		}
	})
	t.Run("control: a yes 500 ms after the line", func(t *testing.T) {
		t.Parallel()
		c, conv, f, _, id, at := asked(t, 0, 500*ms, 400*ms)
		r7cYes(t, c, conv, at.Add(800*ms), at.Add(900*ms))
		waitFor(t, "control: the yes 500 ms after the line to send the answer", func() bool { return f.ActState(id) == StateSent })
		if n := len(outEvents(f.cfg.Audit, "outcome_played", r7Again)); n != 1 {
			t.Errorf("control: the line %q played %d times; want once", r7Again, n)
		}
	})
	t.Run("control: a run begun 400 ms before the line's end", func(t *testing.T) {
		t.Parallel()
		c, conv, f, _, id, at := asked(t, 2*SpeakerRate/5, 0, 600*ms)
		r7cYes(t, c, conv, r7cHeardAt(t, f.cfg.Audit, id).Add(time.Second), at.Add(600*ms))
		time.Sleep(propQuiet)
		if st := f.ActState(id); st != StateProposed {
			t.Fatalf("control: after a yes begun before the line's end, the proposal is %s; want it waiting", st)
		}
		if n := len(outEvents(f.cfg.Audit, "outcome_played", r7Again)); n != 1 {
			t.Errorf("control: the line %q played %d times; want once", r7Again, n)
		}
		if !slices.ContainsFunc(f.cfg.Audit.Events(), func(e AuditEvent) bool { return e.Event == "echo_suspect" && e.Fields["text"] == "Yes." }) {
			t.Error("control: the yes begun before the line's end was not taken for its echo")
		}
	})
}

// TestALineThatAsksAgainAsksOnlyAboutItsOwnProposal fails if the line that
// asks Sami to say yes again to a proposal plays after that proposal was
// dropped and another proposed while it waited, or, heard after that, lifts
// the echo of its words for the other proposal or counts as the other's
// line (Sol's seventh review; VoiceAgentFull's change 5). Queued behind a
// held line, it must be skipped (outcome_skipped); heard after its proposal
// was replaced, a "Yes." 500 ms after it, inside its echo window, must
// commit nothing, though the engine reports the turn began 1 s after the
// line ended, and no line plays for the new proposal. The control: the new
// proposal, asked again on its own line, commits on a yes 500 ms after
// that line.
func TestALineThatAsksAgainAsksOnlyAboutItsOwnProposal(t *testing.T) {
	const ms = time.Millisecond
	// replace drops proposal a by Sami's words on the release ask, and has
	// the voice propose an answer on it, heard to its end with no audio; it
	// returns that proposal.
	replace := func(t *testing.T, c *Call, conv *fakeConv, f *Functions, a string) string {
		t.Helper()
		propUtter(t, c, conv, "Answer the release ask with option one.")
		waitFor(t, "Sami's words to drop the first proposal", func() bool { return f.ActState(a) == StateDropped })
		conv.call("c3", "answer_ask", `{"ask":"a2","option":"1"}`)
		r := conv.answer(t, "c3")
		b, sentence := actOf(r), propSentence(r)
		if b == "" || sentence == "" {
			t.Fatalf("answer_ask on the release = %+v, want a proposal", r)
		}
		propSay(conv, 2, sentence)
		waitFor(t, "Sami to hear the second proposal", func() bool { p, ok := f.proposalOf(c.fc.key); return ok && p.id == b && p.heard })
		return b
	}
	t.Run("a line still queued when its proposal is replaced", func(t *testing.T) {
		t.Parallel()
		f := outFunctions(t, outMade(t))
		c, conv, pg := r7cCall(t, f)
		m := r7cListen(t, c)
		a, _, _, delivered := r7cProposal(t, c, conv, pg, f, r7cPlay{})
		pg.hold(true)
		c.sayOutcome(&Note{ID: "n-held", Act: "w-held", Kind: "sent"}, "Answer sent.")
		outWait(t, "the held line to start", func() bool { return len(outEvents(f.cfg.Audit, "outcome_played", "Answer sent.")) > 0 })
		r7cYes(t, c, conv, delivered.Add(100*ms), time.Time{})
		waitFor(t, "the program to ask again", func() bool {
			return slices.ContainsFunc(f.cfg.Audit.Events(), func(e AuditEvent) bool {
				return e.Event == "proposal_yes_unsure" && e.Fields["act"] == a && e.Fields["again"] == r7Again
			})
		})
		b := replace(t, c, conv, f, a)
		pg.hold(false)
		outWait(t, "the line about the first proposal to come up", func() bool {
			return r7cLineFor(f.cfg.Audit, "outcome_skipped", a) || r7cLineFor(f.cfg.Audit, "outcome_played", a)
		})
		if r7cLineFor(f.cfg.Audit, "outcome_played", a) || !r7cLineFor(f.cfg.Audit, "outcome_skipped", a) {
			t.Fatalf("the line %q asking about the dropped proposal %s played after the voice proposed %s; want it skipped", r7Again, a, b)
		}
		outWait(t, "the lines to end", func() bool { return r7cIdle(c) })
		line := m.when(r7cPlayed(c, r7cQueued(c)+r7cLine), 500*ms, 400*ms)
		r7cYes(t, c, conv, time.Now(), time.Time{})
		at := r7cWait(t, "control: the line asking about the second proposal to play", line)
		r7cYes(t, c, conv, at.Add(800*ms), at.Add(900*ms))
		waitFor(t, "control: a yes 500 ms after its own line to send the second proposal", func() bool { return f.ActState(b) == StateSent })
	})
	t.Run("a line heard after its proposal was replaced", func(t *testing.T) {
		t.Parallel()
		f := outFunctions(t, outMade(t))
		c, conv, pg := r7cCall(t, f)
		m := r7cListen(t, c)
		a, _, _, delivered := r7cProposal(t, c, conv, pg, f, r7cPlay{})
		line := m.when(r7cPlayed(c, r7cQueued(c)+r7cLine), 500*ms, 400*ms)
		r7cYes(t, c, conv, delivered.Add(100*ms), time.Time{})
		outWait(t, "the line about the first proposal to start", func() bool { return r7cLineFor(f.cfg.Audit, "outcome_played", a) })
		pg.hold(true)
		b := replace(t, c, conv, f, a)
		pg.hold(false)
		at := r7cWait(t, "the line about the first proposal to play", line)
		r7cYes(t, c, conv, r7cHeardAt(t, f.cfg.Audit, a).Add(time.Second), at.Add(900*ms))
		time.Sleep(propQuiet)
		if st := f.ActState(b); st != StateProposed {
			t.Fatalf("a yes inside the echo window of the line about %s left the proposal %s %s; want it waiting", a, b, st)
		}
		if n := len(outEvents(f.cfg.Audit, "outcome_played", r7Again)); n != 1 {
			t.Errorf("the line %q played %d times; want once, for %s alone", r7Again, n, a)
		}
	})
}

// TestALineThatAsksAgainAndDoesNotPlayDropsTheProposal fails if the
// proposal still waits after the line that asks Sami to say yes again
// ended before he heard it to its end (Sol's seventh review: the proposal
// waited for the line for ever, and no yes could commit it or drop it):
// the page's socket fails the line's audio, and the proposal must be
// dropped, with the voice told. The control: the line plays, and a yes 500
// ms after it commits.
func TestALineThatAsksAgainAndDoesNotPlayDropsTheProposal(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name string
		fail bool
	}{
		{"the page's socket fails the line", true},
		{"control: the line plays", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, outMade(t))
			c, conv, pg := r7cCall(t, f)
			m := r7cListen(t, c)
			id, _, _, delivered := r7cProposal(t, c, conv, pg, f, r7cPlay{})
			if tc.fail {
				pg.failNext(1)
			}
			line := m.when(r7cPlayed(c, r7cQueued(c)+r7cLine), 500*ms, 400*ms)
			r7cYes(t, c, conv, delivered.Add(100*ms), time.Time{})
			heard := outHeard(t, f.cfg.Audit, r7Again)
			if !tc.fail {
				if heard["heard"] != true {
					t.Fatalf("control: the line %q did not play to its end: %v", r7Again, heard)
				}
				at := r7cWait(t, "control: the line to play", line)
				r7cYes(t, c, conv, at.Add(800*ms), at.Add(900*ms))
				waitFor(t, "control: a yes 500 ms after the line to send the answer", func() bool { return f.ActState(id) == StateSent })
				return
			}
			if heard["heard"] != false {
				t.Fatalf("the line %q played to its end though the page's socket failed: %v", r7Again, heard)
			}
			waitFor(t, "the proposal to be dropped", func() bool { return f.ActState(id) == StateDropped })
			waitFor(t, "the voice to be told", func() bool { return conv.told("could not ask Sami to say yes again") > 0 })
		})
	}
}

// TestThePagesInputLatencyWidensTheYesWindow fails if the microphone's
// input latency the page reports over its socket does not widen the window
// a yes's speech run must begin after the end (300 ms and the latency, up
// to 300 ms more), or if a negative, missing or huge latency is taken as
// given, or replaces a good one. The control: with no latency message, the
// window is 300 ms.
func TestThePagesInputLatencyWidensTheYesWindow(t *testing.T) {
	const good = `{"type":"latency","input":0.1,"output":0.02,"base":0.01}`
	for _, tc := range []struct {
		name    string
		sent    []string
		window  int64
		latency any
		logged  map[string]any // the page_latency audit of the last message, when set
	}{
		{"a headset's 100 ms", []string{good}, 400, int64(100), map[string]any{"input_ms": int64(100), "output_ms": int64(20), "base_ms": int64(10)}},
		{"500 ms, past the cap", []string{`{"type":"latency","input":0.5,"output":0.02,"base":0.01}`}, 600, int64(500), nil},
		{"a negative latency", []string{`{"type":"latency","input":-0.1,"output":0.02,"base":0.01}`}, 300, "none", nil},
		{"no latency the browser gives", []string{`{"type":"latency","input":null,"output":null,"base":null}`}, 300, "none",
			map[string]any{"input_ms": "none", "output_ms": "none", "base_ms": "none"}},
		{"a huge latency", []string{`{"type":"latency","input":1e300,"output":0.02,"base":0.01}`}, 600, int64(10000), nil},
		{"a good latency, then a negative one", []string{good, `{"type":"latency","input":-0.1,"output":0.02,"base":0.01}`}, 400, int64(100), nil},
		{"control: no latency message", nil, 300, "none", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, testOutcomes())
			conv := newFakeConv()
			s, err := NewServer(ServerConfig{PathToken: testToken, Logins: []string{testLogin}, Engine: "test", Logf: t.Logf,
				NewCall: func(ctx context.Context, send func(bool, []byte) error, seed voice.Seed) (*Call, error) {
					return StartCall(ctx, &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit, Send: send, Seed: seed,
						SessionID: "test", Logf: t.Logf})
				}})
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(s)
			t.Cleanup(srv.Close)
			h := http.Header{}
			h.Set(LoginHeader, testLogin)
			h.Set("Origin", srv.URL)
			conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/"+testToken+"/ws", h)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			t.Cleanup(func() { _ = conn.Close() })
			go func() {
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			}()
			waitFor(t, "the call to start", func() bool { return r7cCount(f.cfg.Audit, "call_started") > 0 })
			for i, msg := range tc.sent {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "the call to take the page's latencies", func() bool { return r7cCount(f.cfg.Audit, "page_latency") > i })
			}
			if tc.logged != nil {
				got := r7cLast(f.cfg.Audit, "page_latency")
				for k, v := range tc.logged {
					if got[k] != v {
						t.Errorf("page_latency %s = %v; want %v (%v)", k, got[k], v, got)
					}
				}
			}
			conv.events <- voice.TalkEvent{Kind: voice.Heard, Text: "Read me the inbox."}
			var onset map[string]any
			waitFor(t, "the turn's onset audit", func() bool { onset = r7cLast(f.cfg.Audit, "onset"); return onset != nil })
			if onset["window_ms"] != tc.window || onset["input_latency_ms"] != tc.latency {
				t.Errorf("window %v ms, input latency %v; want %v ms, %v (%v)", onset["window_ms"], onset["input_latency_ms"], tc.window, tc.latency, onset)
			}
		})
	}
}

// TestThePageReportsItsLatencies fails if the page does not send the
// server, as each socket opens, the microphone track's input latency and
// the audio context's output and base latencies, which widen the window a
// yes must begin after the end (Call.Latency). The control: the page's play
// report, which the same reading must find.
func TestThePageReportsItsLatencies(t *testing.T) {
	js, err := page.ReadFile("page/app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	if !strings.Contains(src, `send({ type: "played"`) {
		t.Fatal("control: the page's play report is not in app.js")
	}
	for _, want := range []string{`type: "latency"`, "track.getSettings()", "settings.latency", "audio.baseLatency", "latency(sock, audio, track);",
		"connect(node, audio, stream.getAudioTracks()[0])"} {
		if !strings.Contains(src, want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
}
