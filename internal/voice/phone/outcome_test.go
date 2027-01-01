package phone

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests of the outcome-line lane (round 6): the program says each
// write's outcome itself, through the call's own speaker. Their helpers
// start with out.

// outLines is the fixed set of outcome lines.
func outLines() []string {
	return []string{
		"Sent.", "Answer sent.", "Approved.", "Changes requested.", "Comment posted.", "Message sent.", "Comment deleted.",
		"Message withdrawn.", "Withdrawal kept, not delivered yet.", "Declined.",
		"Not sent: the ask changed.", "Not sent: the ask is closed.", "Not sent: the voice stopped before the undo time ended.",
		"Not sent: it was refused.", "Not sent: the call ended first.", "Maybe not sent. Check it in Dispatch.", "Not sent.",
		"Not sent. I cannot time a yes on this audio route.",
		"Message kept, not delivered yet.", "While you were away:",
		"Say yes again to send it.", "Say yes again to delete it.", "Say yes again to withdraw it.",
		"Nothing is waiting for a yes.", "Nothing is waiting for an answer.", "Say that again?",
	}
}

// testOutcomes is every outcome line with no audio, for the tests of the
// functions and calls that do not listen for the lines: their writes stay
// on, and a note plays nothing. It takes the program's own set of lines, so
// that a line renamed turns writes off in no unrelated test; the control
// of TestAFailingSynthesizerTurnsWritesOff checks that set against
// outLines.
func testOutcomes() *Outcomes {
	clips := map[string][]byte{}
	for _, line := range outcomeLines() {
		clips[line] = nil
	}
	return &Outcomes{clips: clips}
}

// outClip is the fake synthesizer's audio of text: PCM16 at SpeakerRate,
// 100 ms and 20 ms a character long, with no sample zero, and other for
// each text.
func outClip(text string) []byte {
	h := fnv.New32a()
	_, _ = h.Write([]byte(text))
	seed := int(h.Sum32() % 1000)
	n := SpeakerRate/10 + len(text)*SpeakerRate/50
	pcm := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(1000+(seed+7*i)%2000)))
	}
	return pcm
}

// outSamples is pcm's samples.
func outSamples(pcm []byte) []int16 {
	out := make([]int16, len(pcm)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(pcm[2*i:]))
	}
	return out
}

// outSynth is a fake synthesizer: each line's audio is outClip's, at
// rate (SpeakerRate when 0), and it keeps the lines it was asked for. It
// fails on the line fail.
type outSynth struct {
	fail string
	rate int

	mu    sync.Mutex
	asked []string
}

func (s *outSynth) synth(_ context.Context, text string) ([]byte, int, error) {
	s.mu.Lock()
	s.asked = append(s.asked, text)
	s.mu.Unlock()
	if text == s.fail {
		return nil, 0, errors.New("the synthesizer refused the text")
	}
	return outClip(text), cmpRate(s.rate), nil
}

func cmpRate(rate int) int {
	if rate == 0 {
		return SpeakerRate
	}
	return rate
}

// outMade is the outcome lines the fake synthesizer makes.
func outMade(t *testing.T) *Outcomes {
	t.Helper()
	o := MakeOutcomes(context.Background(), (&outSynth{}).synth)
	if why := o.Off(); why != "" {
		t.Fatalf("the outcome lines were not made: %s", why)
	}
	return o
}

// outFunctions is the functions on a stand-in Dispatch, with outcomes.
func outFunctions(t *testing.T, outcomes *Outcomes) *Functions {
	t.Helper()
	return outFunctionsAt(t, outcomes, "")
}

// outFunctionsAt is outFunctions keeping the notes Sami has not heard in
// the file notes ("" keeps them in memory only).
func outFunctionsAt(t *testing.T, outcomes *Outcomes, notes string) *Functions {
	t.Helper()
	srv := httptest.NewServer(newStandIn())
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: 5 * time.Second,
		Outcomes: outcomes, NotesPath: notes, Logf: t.Logf})
	t.Cleanup(f.Close)
	return f
}

// outPage is a call's page that plays what it is sent in real time, 10 ms
// of it every 10 ms, reports what it played as the page does, stamped on
// its clock (seconds since it began to play), the last frame audible out
// seconds after it rendered it (an output latency it reports in no
// latency message), and answers a flush at once. It keeps every sample it
// was sent, and the notes. While held (hold), it plays nothing more.
type outPage struct {
	mu      sync.Mutex
	sp      *Speaker
	samples []int16
	notes   []Note
	gen     int64 // the generation it plays, as the flushes set it
	played  int64 // the frames it played of gen
	held    bool
	out     float64
}

// hold stops the page's play (on), or lets it go on.
func (p *outPage) hold(on bool) {
	p.mu.Lock()
	p.held = on
	p.mu.Unlock()
}

// slow gives the page's output a latency of out seconds from now on.
func (p *outPage) slow(out float64) {
	p.mu.Lock()
	p.out = out
	p.mu.Unlock()
}

func (p *outPage) send(text bool, data []byte) error {
	if !text {
		p.mu.Lock()
		p.samples = append(p.samples, outSamples(data)...)
		p.mu.Unlock()
		return nil
	}
	var m struct {
		Type string `json:"type"`
		Gen  int64  `json:"gen"`
		Note *Note  `json:"note"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	switch m.Type {
	case "flush":
		p.mu.Lock()
		old, played, sp := p.gen, p.played, p.sp
		p.gen, p.played = m.Gen, 0
		p.mu.Unlock()
		if sp != nil {
			go sp.Flushed(old, played)
		}
	case "note":
		if m.Note != nil {
			p.mu.Lock()
			p.notes = append(p.notes, *m.Note)
			p.mu.Unlock()
		}
	}
	return nil
}

// play has the page play the speaker's audio until the test ends.
func (p *outPage) play(t *testing.T, s *Speaker) {
	t.Helper()
	p.mu.Lock()
	p.sp = s
	p.mu.Unlock()
	stop, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	begun := time.Now()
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
			gen, played, out := p.gen, p.played, p.out
			p.mu.Unlock()
			now := time.Since(begun).Seconds()
			at := now + out
			s.Report(gen, played, &at, &now)
		}
	}()
}

// voiced is the samples the page was sent that are not silence, in order.
func (p *outPage) voiced() []int16 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(p.samples), func(v int16) bool { return v == 0 })
}

// outCall is a call on a fake voice, with f's audit, whose page plays in
// real time.
func outCall(t *testing.T, f *Functions) (*Call, *fakeConv, *outPage) {
	t.Helper()
	conv := newFakeConv()
	pg := &outPage{}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit,
		Send: pg.send, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	pg.play(t, c.Speaker())
	t.Cleanup(c.Close)
	return c, conv, pg
}

// outWait is waitFor with a longer bound: a line plays in real time, and
// the race detector slows the mixer.
func outWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// outEvents is the audit events named event about line.
func outEvents(a *Audit, event, line string) []map[string]any {
	var out []map[string]any
	for _, e := range a.Events() {
		if e.Event == event && e.Fields["line"] == line {
			out = append(out, e.Fields)
		}
	}
	return out
}

// outHeard waits for the audit's word that line ended, heard or not, and
// returns its fields.
func outHeard(t *testing.T, a *Audit, line string) map[string]any {
	t.Helper()
	var fields map[string]any
	outWait(t, fmt.Sprintf("the outcome line %q to end", line), func() bool {
		events := outEvents(a, "outcome_heard", line)
		if len(events) == 0 {
			return false
		}
		fields = events[0]
		return true
	})
	return fields
}

// outPending is a write the queue settled, for queueDone.
func outPending(kind, verdict, state string, err error) *Pending {
	return &Pending{Act: "w9", Kind: kind, Verdict: verdict, AskID: "ask-1", Title: "the hosted query service",
		Summary: "the write", Call: "c9", State: state, Err: err}
}

// TestEachOutcomePlaysItsLineThroughTheCallsSpeaker fails if a write's
// outcome is not said by the program itself: for each note of a write sent
// (per write kind and verdict), failed (per reason), of unknown outcome, or
// undone, the audio the call's page is sent must be that outcome's line, the
// audit must record the line played and heard, and the engine must be told
// that the program said it (all but undone, whose notes Lane A's undo paths
// tell the engine). The control is the red run: at e9b2dfc no line plays.
func TestEachOutcomePlaysItsLineThroughTheCallsSpeaker(t *testing.T) {
	made := outMade(t)
	queued := func(p *Pending) func(*Functions) { return func(f *Functions) { f.queueDone(p) } }
	note := func(n *Note) func(*Functions) { return func(f *Functions) { f.note(n) } }
	cases := []struct {
		name   string
		settle func(*Functions)
		line   string
		told   bool // the engine is told the line was said
	}{
		{"an answer sent", queued(outPending("answer_ask", "", StateSent, nil)), "Answer sent.", true},
		{"an approval sent", queued(outPending("review", verdictApprove, StateSent, nil)), "Approved.", true},
		{"a request for changes sent", queued(outPending("review", verdictChanges, StateSent, nil)), "Changes requested.", true},
		{"a comment sent", queued(outPending("comment", "", StateSent, nil)), "Comment posted.", true},
		{"a question to an agent sent", queued(outPending("ask_agent", "", StateSent, nil)), "Message sent.", true},
		{"a message to an agent sent", queued(outPending("tell_agent", "", StateSent, nil)), "Message sent.", true},
		{"a deletion sent", queued(outPending(kindDelete, "", StateSent, nil)), "Comment deleted.", true},
		{"a withdrawal sent", queued(outPending(kindWithdraw, "", StateSent, nil)), "Message withdrawn.", true},
		{"a decline sent", queued(outPending("decline_ask", "", StateSent, nil)), "Declined.", true},
		{"the ask edited", queued(outPending("answer_ask", "", StateFailed,
			&HTTPError{Method: "POST", Route: "/answer", Status: 409, Code: "ASK_EDITED"})), "Not sent: the ask changed.", true},
		{"a stale edit", queued(outPending("review", verdictApprove, StateFailed,
			&HTTPError{Method: "POST", Route: "/review", Status: 409, Code: "STALE_EDIT"})), "Not sent: the ask changed.", true},
		{"the ask closed", queued(outPending("answer_ask", "", StateFailed,
			&HTTPError{Method: "POST", Route: "/answer", Status: 409, Code: "ASK_CLOSED"})), "Not sent: the ask is closed.", true},
		{"the token refused", queued(outPending("comment", "", StateFailed,
			&HTTPError{Method: "POST", Route: "/comments", Status: 403, Code: "FORBIDDEN"})), "Not sent: it was refused.", true},
		{"refused before it left", queued(outPending("tell_agent", "", StateFailed,
			fmt.Errorf("%w: a session id is letters, digits and dashes", errNotSent))), "Not sent: it was refused.", true},
		// Dispatch made the message but could not deliver it: it is no
		// refusal, and the message is there.
		{"a message kept, not delivered", queued(outPending("tell_agent", "", StateFailed, undelivered("the session is gone"))),
			"Message kept, not delivered yet.", true},
		{"cancelled as the voice stopped", note(&Note{Kind: "failed", Reason: reasonStopped, Act: "w9", Ask: "ask-1",
			Title: "the hosted query service", Text: "the write was cancelled: the voice stopped"}), "Not sent: the voice stopped before the undo time ended.", true},
		// A failed note with no reason is no refusal: a proposal dropped
		// before it was committed (at-once mode) was never sent at all.
		{"a proposal dropped", note(&Note{Kind: "failed", Act: "w9", Ask: "ask-1", Title: "the hosted query service",
			Text: "the proposed write was not sent: the call ended before it was sent"}), "Not sent.", true},
		{"an unknown outcome", queued(outPending("answer_ask", "", StateUnknown, errors.New("no answer came"))),
			"Maybe not sent. Check it in Dispatch.", true},
		{"undone", note(&Note{Kind: "undone", Act: "w9", Ask: "ask-1", Title: "the hosted query service", Text: "the write"}), "Not sent.", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, made)
			c, conv, pg := outCall(t, f)
			tc.settle(f)
			fields := outHeard(t, c.cfg.Audit, tc.line)
			if fields["heard"] != true {
				t.Errorf("the line %q ended unheard: %v", tc.line, fields)
			}
			played := outEvents(c.cfg.Audit, "outcome_played", tc.line)
			if len(played) != 1 || played[0]["act"] != "w9" || played[0]["at"] == nil {
				t.Errorf("outcome_played of %q = %v; want one, of act w9, with the time it started", tc.line, played)
			}
			if got, want := pg.voiced(), outSamples(outClip(tc.line)); !slices.Equal(got, want) {
				t.Errorf("the page was sent %d samples of audio; want the %d of the line %q, alone", len(got), len(want), tc.line)
			}
			for _, other := range outLines() {
				if other != tc.line && len(outEvents(c.cfg.Audit, "outcome_played", other)) != 0 {
					t.Errorf("the line %q played as well", other)
				}
			}
			if tc.told && conv.told(`"`+tc.line+`"`) == 0 {
				conv.mu.Lock()
				t.Errorf("the engine was not told that the program said %q: %q", tc.line, conv.contexts)
				conv.mu.Unlock()
			}
		})
	}
}

// TestAFailingSynthesizerTurnsWritesOff fails if the program runs writes
// without every outcome line: a line the synthesizer could not make, a
// line at another rate than the speaker's, or no lines at all must refuse
// every write, with nothing proposed. The control: with every line made,
// each asked for once, the same write is proposed.
func TestAFailingSynthesizerTurnsWritesOff(t *testing.T) {
	proposes := func(t *testing.T, o *Outcomes) tools.Result {
		t.Helper()
		f := outFunctions(t, o)
		if r := run(t, f, "c1", "inbox", `{}`); r.Status != tools.StatusOK {
			t.Fatalf("inbox = %+v", r)
		}
		return run(t, f, "c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	}
	off := map[string]*Outcomes{
		"a line failed":       MakeOutcomes(context.Background(), (&outSynth{fail: "Message withdrawn."}).synth),
		"a line at 16 kHz":    MakeOutcomes(context.Background(), (&outSynth{rate: 16000}).synth),
		"no lines were given": nil,
	}
	for name, o := range off {
		t.Run(name, func(t *testing.T) {
			if o != nil && o.Off() == "" {
				t.Error("the outcome lines report writes on")
			}
			r := proposes(t, o)
			if r.Status != tools.StatusRefused || propSentence(r) != "" || !strings.Contains(r.Output, "off") {
				t.Errorf("answer_ask with writes off = %+v; want it refused, as writes are off, and nothing proposed", r)
			}
		})
	}
	t.Run("control: every line made", func(t *testing.T) {
		s := &outSynth{}
		o := MakeOutcomes(context.Background(), s.synth)
		if why := o.Off(); why != "" {
			t.Fatalf("writes off with every line made: %s", why)
		}
		s.mu.Lock()
		asked := slices.Sorted(slices.Values(s.asked))
		s.mu.Unlock()
		if want := slices.Sorted(slices.Values(outLines())); !slices.Equal(asked, want) {
			t.Errorf("the synthesizer was asked for %q; want each outcome line once: %q", asked, want)
		}
		if r := proposes(t, o); r.Status != tools.StatusOK || propSentence(r) == "" {
			t.Errorf("answer_ask with every line made = %+v; want it proposed", r)
		}
	})
}

// TestABargeInDoesNotCutTheOutcomeLine fails if Sami talking over the
// voice while the program says an outcome cuts the line, or ducks it under
// the voice: the line is on the chime input, which the call's barge-in
// (a Cancel of the voice input) does not cut, and the Output plays again
// what the flush took back. The flush starts a new generation of the
// page's stream inside the line, so the line is not taken as heard, and
// its note stays for the page to play again (Sol's eleventh review,
// finding 3: a receipt of the new generation stood for a line that opened
// in the old one). The control: the same barge-in cuts the voice's own
// speech.
func TestABargeInDoesNotCutTheOutcomeLine(t *testing.T) {
	f := outFunctions(t, outMade(t))
	c, conv, _ := outCall(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The voice speaks for 3 s.
	speech := make([]byte, 2*3*SpeakerRate)
	for i := 0; i < len(speech); i += 2 {
		binary.LittleEndian.PutUint16(speech[i:], 500)
	}
	pb := c.out.Begin(audio.InputVoice, uint64(1))
	wrote := make(chan error, 1)
	go func() {
		wrote <- pb.WriteAll(ctx, speech, audio.AudioFormat{SampleRate: SpeakerRate, Channels: 1, Encoding: audio.EncodingPCM16})
	}()
	playStart(t, c, conv, 1)
	outWait(t, "the voice's speech to play", func() bool { return pb.Played() > 200*time.Millisecond })
	// A write's outcome comes while the voice speaks: its line plays over
	// it. The longest of the test's clips, so the barge-in comes well
	// inside it.
	const line = "Maybe not sent. Check it in Dispatch."
	f.queueDone(outPending("answer_ask", "", StateUnknown, errors.New("no answer came")))
	outWait(t, "the line to start", func() bool { return len(outEvents(c.cfg.Audit, "outcome_played", line)) > 0 })
	// The line's 250 ms of lead and 840 ms of words are played in real
	// time: 450 ms in, its words play, and it has not ended.
	time.Sleep(450 * time.Millisecond)
	if events := outEvents(c.cfg.Audit, "outcome_heard", line); len(events) != 0 {
		t.Fatalf("the line ended %v before the barge-in, so the test proves nothing", events)
	}
	// Sami talks over both: the call's barge-in.
	conv.hear("hold on a second please")
	outWait(t, "the call's barge-in", func() bool {
		for _, e := range c.cfg.Audit.Events() {
			if e.Event == "barge_in" {
				return true
			}
		}
		return false
	})
	fields := outHeard(t, c.cfg.Audit, line)
	if why, _ := fields["why"].(string); fields["heard"] != true && !strings.Contains(why, errStreamBroken.Error()) {
		t.Errorf("the barge-in cut the outcome line: %v", fields)
	}
	if fields["heard"] != true {
		f.mu.Lock()
		kept := slices.ContainsFunc(f.pending, func(n Note) bool { return !n.heard })
		f.mu.Unlock()
		if !kept {
			t.Errorf("the outcome line was not heard, and its note is not kept to play again: %v", fields)
		}
	}
	// The barge-in came while the line played, or the test proves nothing.
	order := []string{}
	for _, e := range c.cfg.Audit.Events() {
		if e.Event == "barge_in" || e.Event == "outcome_heard" && e.Fields["line"] == line {
			order = append(order, e.Event)
		}
	}
	if len(order) == 0 || order[0] != "barge_in" {
		t.Fatalf("the audit's order is %q: the line ended before the barge-in, so the test proves nothing", order)
	}
	// The control: the barge-in cut the voice's speech.
	if err := <-wrote; !errors.Is(err, audio.ErrCancelled) {
		t.Errorf("control: the voice's speech after the barge-in = %v; want it cut (%v)", err, audio.ErrCancelled)
	}
}

// TestAWriteSettledWithNoCallIsSaidOnTheNextCall fails if a write that
// went out, or failed, while no call was on is not said on the next call,
// once its speaker is open: its note is replayed to the call, and the
// program says "While you were away:" and then its line, each once. Once
// the page acknowledges the note it is not replayed again. The controls:
// nothing plays while no call is on, and no line but these plays.
func TestAWriteSettledWithNoCallIsSaidOnTheNextCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    *Pending
		line string
	}{
		{"a failure", outPending("answer_ask", "", StateFailed, &HTTPError{Method: "POST", Route: "/answer", Status: 409, Code: "ASK_CLOSED"}),
			"Not sent: the ask is closed."},
		{"a sent comment", outPending("comment", "", StateSent, nil), "Comment posted."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, outMade(t))
			f.queueDone(tc.p)
			time.Sleep(100 * time.Millisecond)
			if n := len(outEvents(f.cfg.Audit, "outcome_played", tc.line)); n != 0 {
				t.Fatalf("control: the line played %d times with no call on", n)
			}
			c, _, pg := outCall(t, f)
			for _, line := range []string{"While you were away:", tc.line} {
				if fields := outHeard(t, c.cfg.Audit, line); fields["heard"] != true {
					t.Errorf("the replayed line %q ended unheard: %v", line, fields)
				}
			}
			want := outSamples(slices.Concat(outClip("While you were away:"), outClip(tc.line)))
			if got := pg.voiced(); !slices.Equal(got, want) {
				t.Errorf("the page was sent %d samples of audio; want the %d of \"While you were away:\" and then %q", len(got), len(want), tc.line)
			}
			time.Sleep(200 * time.Millisecond)
			for _, line := range outLines() {
				n, times := len(outEvents(c.cfg.Audit, "outcome_played", line)), 0
				if line == tc.line || line == "While you were away:" {
					times = 1
				}
				if n != times {
					t.Errorf("the line %q played %d times; want %d", line, n, times)
				}
			}
			pg.mu.Lock()
			notes := slices.Clone(pg.notes)
			pg.mu.Unlock()
			if len(notes) != 1 || notes[0].ID == "" {
				t.Fatalf("the page was shown %+v; want the replayed note, with an id to acknowledge", notes)
			}
			c.Ack(notes[0].ID)
			if again := outReplayed(t, f); len(again) != 0 {
				t.Errorf("after the page acknowledged it, the next call gets %+v again", again)
			}
		})
	}
}

// outReplayed is the notes f replays to a new listener.
func outReplayed(t *testing.T, f *Functions) []Note {
	t.Helper()
	got := make(chan Note, 2*maxPending)
	remove := f.Listen(func(n *Note) { got <- *n })
	defer remove()
	var notes []Note
	for {
		select {
		case n := <-got:
			notes = append(notes, n)
		case <-time.After(300 * time.Millisecond):
			return notes
		}
	}
}

// TestTheNotesSamiHasNotHeardSurviveARestart fails if a write's outcome
// note that no page acknowledged is lost when the program stops: such as
// the note of a write the voice cancelled as it stopped. The next program
// on the same notes file must say them on its first call, in order. The
// control: a program on another notes file says nothing.
func TestTheNotesSamiHasNotHeardSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	notes := dir + "/notes.json"
	before := outFunctionsAt(t, outMade(t), notes)
	before.queueDone(outPending("comment", "", StateSent, nil))
	before.note(&Note{Kind: "failed", Reason: reasonStopped, Act: "w8", Ask: "ask-1", Title: "the hosted query service",
		Text: "the write was cancelled: the voice stopped"})
	lines := []string{"While you were away:", "Comment posted.", "Not sent: the voice stopped before the undo time ended."}

	after := outFunctionsAt(t, outMade(t), notes)
	c, _, pg := outCall(t, after)
	for _, line := range lines {
		if fields := outHeard(t, c.cfg.Audit, line); fields["heard"] != true {
			t.Errorf("the line %q ended unheard: %v", line, fields)
		}
	}
	var want []int16
	for _, line := range lines {
		want = append(want, outSamples(outClip(line))...)
	}
	if got := pg.voiced(); !slices.Equal(got, want) {
		t.Errorf("the page was sent %d samples of audio; want the %d of %q, in order", len(got), len(want), lines)
	}

	other := outFunctionsAt(t, outMade(t), dir+"/other.json")
	oc, _, _ := outCall(t, other)
	time.Sleep(300 * time.Millisecond)
	for _, e := range oc.cfg.Audit.Events() {
		if e.Event == "outcome_played" {
			t.Errorf("control: a program on another notes file played %v", e.Fields)
		}
	}
}

// TestTheNotesFileIsBoundedAndAcknowledged fails if the notes file keeps
// more than maxPending notes, drops a note only the page acknowledged
// (its line was not heard), keeps one the page acknowledged and whose line
// was heard, or if a note after a restart takes the id of one kept from
// before it (the page's acknowledgement of one would drop the other).
func TestTheNotesFileIsBoundedAndAcknowledged(t *testing.T) {
	notes := t.TempDir() + "/notes.json"
	first := outFunctionsAt(t, outMade(t), notes)
	for i := range maxPending + 3 {
		first.note(&Note{Kind: "failed", Title: fmt.Sprintf("ask %d", i), Text: "Dispatch refused it"})
	}
	second := outFunctionsAt(t, outMade(t), notes)
	kept := outReplayed(t, second)
	if len(kept) != maxPending || kept[0].Title != "ask 3" || kept[len(kept)-1].Title != fmt.Sprintf("ask %d", maxPending+2) {
		t.Fatalf("after a restart, %d notes are kept (%+v); want the newest %d, ask 3 to ask %d", len(kept), kept, maxPending, maxPending+2)
	}
	// The page acknowledges a note from the middle: it is kept, as its
	// line was not heard.
	gone := kept[5].ID
	second.Ack(gone)
	if acked := outReplayed(t, outFunctionsAt(t, outMade(t), notes)); len(acked) != maxPending {
		t.Fatalf("after the page acknowledged %s, whose line was not heard, %d notes are kept; want all %d", gone, len(acked), maxPending)
	}
	// Its line is heard to its end: it is gone from the file at once, with
	// no other change to write it.
	second.Heard(gone)
	acked := outReplayed(t, outFunctionsAt(t, outMade(t), notes))
	if len(acked) != maxPending-1 {
		t.Fatalf("after the page acknowledged %s and its line was heard, %d notes are kept (%+v); want the other %d", gone, len(acked), acked, maxPending-1)
	}
	ids := map[string]bool{}
	for i := range acked {
		if acked[i].ID == gone {
			t.Errorf("the acknowledged note %s is kept: %+v", gone, acked[i])
		}
	}
	for i := range kept {
		ids[kept[i].ID] = true
	}
	second.note(&Note{Kind: "failed", Title: "a new ask", Text: "Dispatch refused it"})
	third := outReplayed(t, outFunctionsAt(t, outMade(t), notes))
	if len(third) != maxPending {
		t.Fatalf("after an acknowledgement and a new note, %d notes are kept; want %d", len(third), maxPending)
	}
	if newest := third[len(third)-1]; newest.Title != "a new ask" || newest.ID == "" || ids[newest.ID] {
		t.Errorf("the note after the restart is %+v; want a new ask, with an id none of the kept notes has", newest)
	}
}

// outAck has the call's page acknowledge the first note it has with an id,
// once it has one, as the page does.
func outAck(t *testing.T, c *Call, pg *outPage) {
	t.Helper()
	id := ""
	outWait(t, "the page to have a note", func() bool {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		for i := range pg.notes {
			if pg.notes[i].ID != "" {
				id = pg.notes[i].ID
				return true
			}
		}
		return false
	})
	c.Ack(id)
}

// outHeardToEnd reports whether the audit has line heard to its end.
func outHeardToEnd(a *Audit, line string) bool {
	for _, e := range outEvents(a, "outcome_heard", line) {
		if e["heard"] == true {
			return true
		}
	}
	return false
}

// TestANoteIsKeptUntilItsLineIsHeardToItsEnd fails if a write's outcome
// note is done once the page has it while its line did not play to its
// end: a call that ends during the line must leave the note to be said on
// the next call. The control: a line heard to its end, with the page's
// acknowledgement, leaves nothing to replay.
func TestANoteIsKeptUntilItsLineIsHeardToItsEnd(t *testing.T) {
	// The longest of the test's clips: 1.09 s with its lead.
	const line = "Maybe not sent. Check it in Dispatch."
	unknown := func() *Pending { return outPending("answer_ask", "", StateUnknown, errors.New("no answer came")) }
	t.Run("the call ends during the line", func(t *testing.T) {
		t.Parallel()
		f := outFunctions(t, outMade(t))
		first, _, firstPage := outCall(t, f)
		f.queueDone(unknown())
		outWait(t, "the line to start", func() bool { return len(outEvents(f.cfg.Audit, "outcome_played", line)) > 0 })
		outAck(t, first, firstPage)
		time.Sleep(400 * time.Millisecond)
		first.Close()
		if fields := outHeard(t, f.cfg.Audit, line); fields["heard"] != false {
			t.Fatalf("the line ended %v; want it cut by the call's end, or the test proves nothing", fields)
		}
		next, _, nextPage := outCall(t, f)
		outWait(t, "the line heard to its end on the next call", func() bool { return outHeardToEnd(f.cfg.Audit, line) })
		outAck(t, next, nextPage)
		if again := outReplayed(t, f); len(again) != 0 {
			t.Errorf("after its line was heard on the next call and the page has it, the note is replayed again: %+v", again)
		}
	})
	t.Run("control: the line ends", func(t *testing.T) {
		t.Parallel()
		f := outFunctions(t, outMade(t))
		c, _, pg := outCall(t, f)
		f.queueDone(unknown())
		if fields := outHeard(t, f.cfg.Audit, line); fields["heard"] != true {
			t.Fatalf("control: the line ended unheard: %v", fields)
		}
		outAck(t, c, pg)
		if again := outReplayed(t, f); len(again) != 0 {
			t.Errorf("control: a note whose line was heard and which the page has is replayed: %+v", again)
		}
	})
}

// TestTheOutcomeLineIsInTheEchoRecord fails if the line's words, played by
// the program, come back through the microphone and are taken as Sami's
// words. The control: other words are still his.
func TestTheOutcomeLineIsInTheEchoRecord(t *testing.T) {
	f := outFunctions(t, outMade(t))
	c, conv, _ := outCall(t, f)
	f.queueDone(outPending("comment", "", StateSent, nil))
	outHeard(t, c.cfg.Audit, "Comment posted.")
	if !rcptEchoed(t, c, conv, "Comment posted.") {
		t.Error("the line's echo was taken as Sami's words")
	}
	if rcptEchoed(t, c, conv, "Post another comment on the release.") {
		t.Error("control: Sami's own words were taken as the line's echo")
	}
}

// TestThePageLeavesOutcomesToTheServersLine fails if the page still speaks
// a write's outcome with the browser's own voice (speechSynthesis), now that
// the program says it through the call's speaker. The control: the page
// still shows each note's card and plays its chime.
func TestThePageLeavesOutcomesToTheServersLine(t *testing.T) {
	js, err := page.ReadFile("page/app.js")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(js), "speechSynthesis") {
		t.Error("the page still speaks with the browser's own voice (speechSynthesis)")
	}
	for _, want := range []string{`card("ok"`, `card("bad"`, `chime("ok")`, `chime("error")`} {
		if !strings.Contains(string(js), want) {
			t.Errorf("control: the page no longer has %s", want)
		}
	}
}
