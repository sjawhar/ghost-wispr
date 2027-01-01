package phone

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// The round 12 timing tests: each finding of Sol's eleventh review that
// the timing lane answers (2, 3, 8, 9, 14, 16) is closed as a class, and
// each test runs the trace Sol gave and other members of its class. The
// tests that set a hook handler (setModelHandler) do not run in parallel.
// Their helpers start with r12; the adapter is
// round12_timing_adapter_test.go.

// r12Page is a test's page for a call's speaker: it keeps how much it
// was sent of its generation, renders it in 10 ms units on its own clock
// (render), idle when it holds less than a unit (an underrun) or is
// paused (the local pause), reports every fourth unit, about as often as
// the page's player does (r12Report: the raw count, its clock, the
// audible time with its output latency out, and its idle time), and
// answers a flush at once. onRender, when set, takes each unit it
// rendered: its generation, where in it the unit begins, and when on its
// clock; onReport each report, with the audible time it gave. Only the
// goroutine that renders sets or reads what they touch.
type r12Page struct {
	mu       sync.Mutex
	sp       *Speaker
	gen      int64
	received int64
	frames   int64
	units    int
	now      float64
	idle     float64
	fed      bool
	paused   bool
	out      float64
	onRender func(gen, from int64, at float64)
	onReport func(gen, frames int64, at float64)
}

func (p *r12Page) send(text bool, data []byte) error {
	if !text {
		p.mu.Lock()
		p.received += int64(len(data) / 2)
		p.fed = true
		p.mu.Unlock()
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
	old, played, sp := p.gen, p.frames, p.sp
	p.gen, p.received, p.frames, p.idle, p.fed, p.paused = m.Gen, 0, 0, 0, false, false
	p.mu.Unlock()
	if sp != nil {
		sp.Flushed(old, played)
	}
	return nil
}

// render has the page render n units of 10 ms.
func (p *r12Page) render(n int) {
	for range n {
		p.mu.Lock()
		if !p.paused && p.received-p.frames >= speakerFrame {
			if p.onRender != nil {
				p.onRender(p.gen, p.frames, p.now)
			}
			p.frames += speakerFrame
		} else if p.fed {
			p.idle += 0.01
		}
		p.now += 0.01
		p.units++
		report := p.units%4 == 0
		sp, gen, frames, now, idle, out := p.sp, p.gen, p.frames, p.now, p.idle, p.out
		p.mu.Unlock()
		if report {
			r12Report(sp, gen, frames, now+out, now, idle)
			if p.onReport != nil {
				p.onReport(gen, frames, now+out)
			}
		}
	}
}

// clock is the page's clock.
func (p *r12Page) clock() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.now
}

// r12Call is a call on f whose page is a test's r12Page, its clock at
// start seconds, with no output latency.
func r12Call(t *testing.T, f *Functions, start float64) (*Call, *fakeConv, *r12Page) {
	t.Helper()
	conv := newFakeConv()
	pg := &r12Page{now: start}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit,
		Send: pg.send, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	pg.mu.Lock()
	pg.sp = c.Speaker()
	pg.mu.Unlock()
	t.Cleanup(c.Close)
	return c, conv, pg
}

// r12Proposal opens a call on f with an r12Page whose clock is at start
// seconds, has Sami ask for an answer on the hosted query service ask and
// the voice propose it, and has the page report the audio route r (a live
// microphone with no latency when nil) and the clip come up to play on it.
// It returns the call, its page and the act.
func r12Proposal(t *testing.T, f *Functions, r *routeReport, start float64) (*Call, *r12Page, string) {
	t.Helper()
	c, conv, pg := r12Call(t, f, start)
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Answer the hosted query service ask with option two.")
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	id := actOf(conv.answer(t, "c2"))
	if id == "" {
		t.Fatal("answer_ask made no proposal")
	}
	if r == nil {
		r = &routeReport{InputID: "mic", Live: true}
	}
	c.Route(r)
	if line := c.cfg.Functions.routeStart(c.fc.key, id); line != "" {
		t.Fatalf("the proposal's clip came up to play on no route: %s", line)
	}
	return c, pg, id
}

// r12Mic has microphone m take 20 ms frames stamped at each multiple of
// 20 ms in [from, to): silence, or a 200 Hz tone at about -17 dBFS where
// a span holds speech.
func r12Mic(m *micSpeech, from, to time.Duration, spans ...[2]time.Duration) {
	for at := from.Truncate(micFrameTime); at < to; at += micFrameTime {
		pcm := make([]int16, micFrame)
		for i := range pcm {
			sample := at + time.Duration(i)*time.Second/MicRate
			for _, sp := range spans {
				if sample >= sp[0] && sample < sp[1] {
					pcm[i] = int16(4634 * math.Sin(2*math.Pi*200*float64(i)/MicRate))
				}
			}
		}
		m.take(pageTime(at), true, pcm)
	}
}

// r12Write has speaker s take n 10 ms frames, loud or silent, and returns
// when the stream took the first and the last of them: as the Output
// reads it, just after the write returns.
func r12Write(t *testing.T, s *Speaker, n int, loud bool) (first, last time.Time) {
	t.Helper()
	for k := range n {
		frame := make([]int16, speakerFrame)
		if loud {
			for i := range frame {
				frame[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(k*speakerFrame+i)/SpeakerRate))
			}
		}
		if err := s.Write(frame); err != nil {
			t.Fatalf("the speaker's write: %v", err)
		}
		at := time.Now()
		if k == 0 {
			first = at
		}
		last = at
	}
	return first, last
}

// r12Sec is sec seconds as a duration.
func r12Sec(sec float64) time.Duration { return time.Duration(math.Round(sec * float64(time.Second))) }

// r12Heard is how many times act was marked heard (proposal_heard) and
// committed (proposal_committed).
func r12Heard(a *Audit, act string) (heard, committed int) {
	return timingCount(a, "proposal_heard", act), timingCount(a, "proposal_committed", act)
}

// r12Opening is a case of finding 2: how the page plays a clip's
// opening. lead is the frames of silence before the clip, reported before
// its first loud frame when more than 0; first the loud frames of its
// opening; then the page is idle for idle seconds, paused when paused;
// then the rest of the clip plays on. over is Sami's speech on the
// microphone, in seconds of the page clock, and heard whether the clip is
// heard.
type r12Opening struct {
	name        string
	lead, first int
	idle        float64
	paused      bool
	over        [2]float64
	heard       bool
}

// TestAnIdlePageCannotMoveAClipsStartPastSpeechOverIt fails if a page
// that played nothing for a while early in a prompt clip (an underrun, a
// provider stall, the local pause) moves the start the heard check takes
// past Sami's speech over the clip's opening, so the clip is heard (Sol's
// eleventh review, finding 2: a 10 ms voiced frame at 10.000 s, then an
// underrun; the first report, 240 frames at 10.042667 s, placed the start
// at 10.032667 s, after a run that ended at 10.020 s). The start must be a
// bound no idle time of the page can move: the clip is not heard, in
// either mode. The controls: the same speech over a clip the page played
// on without a break is not heard, and speech that ended before an idle
// page's clip began leaves it heard.
func TestAnIdlePageCannotMoveAClipsStartPastSpeechOverIt(t *testing.T) {
	t.Parallel()
	cases := []r12Opening{
		{"a 10 ms frame opens the generation, then a provider underrun", 0, 1, 0.032667, false, [2]float64{9.6, 10.02}, false},
		{"a 10 ms frame opens the generation, then the page's local pause", 0, 1, 0.5, true, [2]float64{9.6, 10.02}, false},
		{"a 20 ms opening, then a 1.5 s provider stall", 0, 2, 1.5, false, [2]float64{9.7, 10.02}, false},
		{"silence before the clip reported, a 10 ms frame, then an underrun", 25, 1, 0.032667, false, [2]float64{9.6, 10.02}, false},
		{"control: the page plays on without a break", 0, 1, 0, false, [2]float64{9.6, 10.02}, false},
		{"control: speech that ended before an idle page's clip began", 0, 1, 0.5, false, [2]float64{9.0, 9.5}, true},
	}
	for _, mode := range timingModes {
		for i := range cases {
			tc := &cases[i]
			t.Run(mode.String()+", "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := r11Functions(t, mode)
				start := 10.0 - float64(tc.lead)*0.01
				c, pg, id := r12Proposal(t, f, nil, start)
				s := c.Speaker()
				r12Mic(c.micRuns, 8*time.Second, 13*time.Second, [2]time.Duration{r12Sec(tc.over[0]), r12Sec(tc.over[1])})
				if tc.lead > 0 {
					r12Write(t, s, tc.lead, false)
					pg.render(tc.lead)
				}
				first, _ := r12Write(t, s, tc.first, true)
				pg.render(tc.first)
				pg.mu.Lock()
				pg.paused = tc.paused
				pg.mu.Unlock()
				pg.render(int(math.Round(tc.idle * 100)))
				pg.mu.Lock()
				pg.paused = false
				pg.mu.Unlock()
				var last time.Time
				for range 49 - tc.first + 1 {
					_, last = r12Write(t, s, 1, true)
					pg.render(1)
				}
				pg.render(40)
				pl := r12PlaceAt(s, first, last)
				if !pl.ok {
					t.Fatalf("the clip is not placed: %+v", pl)
				}
				if tc.idle > 0 && !tc.heard && pl.from > pageTime(10*time.Second) {
					t.Errorf("the start the check takes is %.6f s, after the clip's first frame began at 10.000 s", pl.from.sec())
				}
				why := r12Check(context.Background(), c, &pl, id, echoFound{})
				if (why == "") != tc.heard {
					t.Errorf("the heard check: %q; want heard %t (start %.6f s, end %.6f s)", why, tc.heard, pl.from.sec(), pl.e.hi.sec())
				}
			})
		}
	}
}

// TestThePagesWorkletGivesTheIdleTimeThatBoundsAClipsStart fails if the
// page's own player worklet, run on Sol's trace of finding 2 (a 10 ms
// voiced frame at the start of a generation, then an underrun to the end
// of the report's 16 render blocks at 48 kHz), does not report what the
// start of the clip can be bounded by: the server, given its report,
// must place the clip's start at or before the frame's start. The
// control: the worklet's raw count is the 240 frames it played. The
// worklet runs in node, when the runner has it.
func TestThePagesWorkletGivesTheIdleTimeThatBoundsAClipsStart(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to run the page's worklet")
	}
	src, err := page.ReadFile("page/worklet.js")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "worklet.js")
	if err := os.WriteFile(path, src, 0o600); err != nil {
		t.Fatal(err)
	}
	const script = `
const fs = require("fs");
const vm = require("vm");
const src = fs.readFileSync(process.argv[1], "utf8");
const g = { sampleRate: 48000, currentTime: 0, procs: {} };
g.AudioWorkletProcessor = class {
  constructor() {
    this.port = { posted: [], postMessage(m) { this.posted.push(m); } };
  }
};
g.registerProcessor = (name, cls) => { g.procs[name] = cls; };
vm.createContext(g);
vm.runInContext(src, g);
const p = new g.procs.player();
p.port.onmessage({ data: { type: "pcm", data: new Int16Array(240).fill(8000).buffer } });
for (let b = 0; b < 16; b++) {
  g.currentTime = (b * 128) / 48000;
  p.process([], [[new Float32Array(128)]]);
}
console.log(JSON.stringify(p.port.posted.filter((m) => m.type === "played")));
`
	out, err := exec.Command(node, "-e", script, path).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v: %s", err, out)
	}
	var reports []struct {
		Frames int64   `json:"frames"`
		Now    float64 `json:"now"`
		At     float64 `json:"at"`
		Idle   float64 `json:"idle"`
	}
	if err := json.Unmarshal(out, &reports); err != nil || len(reports) != 1 {
		t.Fatalf("the worklet's play reports %s: %v; want one", out, err)
	}
	r := reports[0]
	if r.Frames != speakerFrame {
		t.Fatalf("control: the worklet counts %d frames; want the %d it played", r.Frames, speakerFrame)
	}
	s := NewSpeaker(func(bool, []byte) error { return nil })
	first, last := r12Write(t, s, 1, true)
	// The page's clock is 10 s ahead of the worklet's run.
	r12Report(s, 0, r.Frames, 10+r.At, 10+r.Now, r.Idle)
	// One report places the start, not the end.
	if pl := r12PlaceAt(s, first, last); pl.from == 0 || pl.from > pageTime(10*time.Second) {
		t.Errorf("the clip's start is placed at %.6f s from the worklet's report %+v; want at or before 10.000 s", pl.from.sec(), r)
	}
}

// r12Split is a case of finding 3: how the stream breaks inside a clip
// of 50 frames, after the first opening frames were written and played.
// flush flushes the stream then (an engine-input cancellation: the
// Output plays the rest again in the new generation); closes closes it
// idle and opens it again; late flushes it only after the page reported
// the clip's last frame, before its clock passed the audible time.
type r12Split struct {
	name                string
	opening             int
	flush, closes, late bool
}

// r12Splits are the cases of finding 3, with the control last.
var r12Splits = []r12Split{
	{"the opening in generation 0, a flush, the rest in generation 1", 20, true, false, false},
	{"an engine-input cancellation flushes the stream after the opening's first frame", 1, true, false, false},
	{"an idle close and a new stream after the opening", 20, false, true, false},
	{"a flush after the report of the last frame, before the receipt", 50, false, false, true},
	{"control: one generation throughout", 50, false, false, false},
}

// r12PlaySplit plays the clip of case sp on call c's page pg, and returns
// where it played. The clip's last frame is audible at about 10.5 s, and
// the page's clock passes that.
func r12PlaySplit(t *testing.T, c *Call, pg *r12Page, sp *r12Split) r12Place {
	t.Helper()
	s := c.Speaker()
	r12Write(t, s, 5, false)
	pg.render(5)
	var first, last time.Time
	for k := range sp.opening {
		a, b := r12Write(t, s, 1, true)
		if k == 0 {
			first = a
		}
		last = b
		pg.render(1)
	}
	switch {
	case sp.flush:
		if _, err := s.Drop(); err != nil {
			t.Fatal(err)
		}
	case sp.closes:
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s.reopen()
	}
	for range 50 - sp.opening {
		_, last = r12Write(t, s, 1, true)
		pg.render(1)
	}
	if sp.late {
		if _, err := s.Drop(); err != nil {
			t.Fatal(err)
		}
	}
	pg.render(40)
	// A clip the call cannot place is not heard; only one that played in
	// one stream must be placed.
	pl := r12PlaceAt(s, first, last)
	if !pl.ok && !sp.flush && !sp.closes && !sp.late {
		t.Fatalf("the clip is not placed: %+v", pl)
	}
	return pl
}

// TestAClipSplitAcrossStreamGenerationsIsNotHeard fails if a prompt clip
// whose stream broke after its first loud frame (a flush, an
// engine-input cancellation that plays the rest again, an idle close) is
// heard on the receipt of the new stream (Sol's eleventh review, finding
// 3: the opening, the last frame and the clock report came from
// generations 0, 1 and 1, and the clip was heard): the receipt must come
// from the stream of the clip's first loud frame, unbroken. In at-once
// mode nothing may be queued. The control: a clip in one generation is
// heard.
func TestAClipSplitAcrossStreamGenerationsIsNotHeard(t *testing.T) {
	t.Parallel()
	for _, mode := range timingModes {
		for i := range r12Splits {
			sp := &r12Splits[i]
			t.Run(mode.String()+", "+sp.name, func(t *testing.T) {
				t.Parallel()
				f := r11Functions(t, mode)
				c, pg, id := r12Proposal(t, f, nil, 9.75)
				r12Mic(c.micRuns, 8*time.Second, 13*time.Second)
				pl := r12PlaySplit(t, c, pg, sp)
				ok := !sp.flush && !sp.closes && !sp.late
				why := "its place is not known"
				if pl.ok {
					why = r12Check(context.Background(), c, &pl, id, echoFound{})
				}
				if (why == "") != ok {
					t.Fatalf("the heard check: %q; want heard %t", why, ok)
				}
				if ok {
					r12Mark(context.Background(), c, id, clipProposal, &pl)
					if heard, _ := r12Heard(f.cfg.Audit, id); heard != 1 {
						t.Errorf("control: the clip was marked heard %d times; want once", heard)
					}
				}
			})
		}
	}
}

// TestANoteLineSplitAcrossStreamGenerationsIsNotHeard fails if an
// outcome note's line whose stream broke after its first loud frame is
// taken as heard on the receipt of the new stream, so its note, which the
// page acknowledged, is not kept for the next call (Sol's eleventh
// review, finding 3, for the note's line). The control: a line in one
// generation is heard, and its note goes.
func TestANoteLineSplitAcrossStreamGenerationsIsNotHeard(t *testing.T) {
	t.Parallel()
	for i := range r12Splits {
		sp := &r12Splits[i]
		t.Run(sp.name, func(t *testing.T) {
			t.Parallel()
			f := r11Functions(t, PostConfirm)
			c, _, pg := r12Call(t, f, 9.75)
			// The note reaches the call only as this test plays its line:
			// the call's own listener would settle a silent line at once.
			c.remove()
			c.Route(&routeReport{InputID: "mic", Live: true, Output: new(0.02)})
			n := &Note{Kind: "undone", Act: "w9", Title: "the hosted query service", Text: "the proposed answer was not sent"}
			f.note(n)
			f.Ack(n.ID)
			begin := r12LineBegin(c)
			pl := r12PlaySplit(t, c, pg, sp)
			ok := !sp.flush && !sp.closes && !sp.late
			why := "its place is not known"
			if pl.ok {
				why = r12NoteHeard(context.Background(), c, n.ID, &pl, begin)
			}
			f.mu.Lock()
			kept := slices.ContainsFunc(f.pending, func(p Note) bool { return p.ID == n.ID })
			f.mu.Unlock()
			if (why == "") != ok || kept == ok {
				t.Errorf("the note's line: %q, its note kept %t; want heard %t", why, kept, ok)
			}
		})
	}
}

// r12After is a case of finding 8: what happens after a prompt clip's
// heard check passed, before its mark.
type r12After struct {
	name string
	then func(c *Call, cancel context.CancelCauseFunc)
	ok   bool
}

// TestAClipWhoseLineEndedAfterItsCheckIsNotMarkedHeard fails if a prompt
// clip's heard mark takes it as heard once its line ended after the check
// passed, or its stream or route changed: the mark must check each again
// under the lock that makes it (Sol's eleventh review, finding 8: the
// prompt's deadline fired after the check, and the mark, which checked
// only the call, queued the write in at-once mode). The clip must not be
// marked heard, and in at-once mode nothing queued. The control: nothing
// changes, and the clip is marked heard once.
func TestAClipWhoseLineEndedAfterItsCheckIsNotMarkedHeard(t *testing.T) {
	t.Parallel()
	cases := []r12After{
		{"the prompt's deadline fires", func(_ *Call, cancel context.CancelCauseFunc) {
			cancel(errors.New("the prompt's deadline passed"))
		}, false},
		{"Sami's barge-in cuts the line", func(_ *Call, cancel context.CancelCauseFunc) { cancel(errors.New("cut")) }, false},
		{"the stream flushes", func(c *Call, _ context.CancelCauseFunc) { _, _ = c.Speaker().Drop() }, false},
		{"the stream closes idle and opens again", func(c *Call, _ context.CancelCauseFunc) {
			_ = c.Speaker().Close()
			c.Speaker().reopen()
		}, false},
		{"the page's audio route changes to a headset", func(c *Call, _ context.CancelCauseFunc) { timingMove(c) }, false},
		{"control: nothing changes", func(*Call, context.CancelCauseFunc) {}, true},
	}
	for _, mode := range timingModes {
		for i := range cases {
			tc := &cases[i]
			t.Run(mode.String()+", "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := r11Functions(t, mode)
				c, pg, id := r12Proposal(t, f, nil, 9.75)
				r12Mic(c.micRuns, 8*time.Second, 13*time.Second)
				pl := r12PlaySplit(t, c, pg, &r12Splits[len(r12Splits)-1])
				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				if why := r12Check(ctx, c, &pl, id, echoFound{}); why != "" {
					t.Fatalf("the heard check before the change: %q; want heard", why)
				}
				tc.then(c, cancel)
				r12Mark(ctx, c, id, clipProposal, &pl)
				heard, committed := r12Heard(f.cfg.Audit, id)
				want := 0
				if tc.ok {
					want = 1
				}
				if heard != want || mode == PostAtOnce && committed != want {
					t.Errorf("the clip was marked heard %d times and committed %d times (state %s); want %d", heard, committed, f.ActState(id), want)
				}
			})
		}
	}
}

// TestAPromptDeadlineAfterItsCheckQueuesNothing fails if, in at-once
// mode, the prompt's deadline that fires in playLine after the clip's
// heard check passed and before its mark (the hook timing.heard) leaves
// the write queued (Sol's eleventh review, finding 8, end to end: the
// deadline cut the line, and the mark took it as heard). "Not sent." must
// play. The control: with no deadline, the clip is heard and the write
// queued.
func TestAPromptDeadlineAfterItsCheckQueuesNothing(t *testing.T) {
	for _, deadline := range []bool{true, false} {
		name := "the deadline fires after the check"
		if !deadline {
			name = "control: no deadline"
		}
		t.Run(name, func(t *testing.T) {
			tc := timingStart(t, &timingSetup{mode: PostAtOnce, route: true, outcomes: outMade(t)})
			act := tc.propose()
			c := tc.c
			var once sync.Once
			restore := setModelHandler("timing.", func(point string) {
				if point != "timing.heard" || !deadline {
					return
				}
				c.lineMu.Lock()
				play := c.playing
				c.lineMu.Unlock()
				if play == nil || play.say.act != act || play.say.kind != clipProposal {
					return
				}
				once.Do(func() { play.cut("the prompt's deadline passed") })
			})
			defer restore()
			fields := tc.clipDone(act)
			if !deadline {
				if fields["heard"] != true {
					t.Fatalf("control: the clip was not heard: %v", fields)
				}
				if !r8Within(3*time.Second, func() bool { return timingCount(tc.f.cfg.Audit, "proposal_committed", act) == 1 }) {
					t.Errorf("control: the heard clip did not queue the write (state %s)", tc.f.ActState(act))
				}
				return
			}
			tc.settled(act, "a clip whose deadline fired after its check")
			tc.notSent("Not sent.")
		})
	}
}

// r12Step is one step of finding 9's race: N, Sami's older "No, leave it
// open" ends; M, the prompt clip is marked heard; Y, his newer plain
// "Yes." ends; R, the judge of what was held for the prompt goes on (the
// hook timing.drain holds it until then).
type r12Step byte

const (
	r12No      r12Step = 'N'
	r12Marked  r12Step = 'M'
	r12Yes     r12Step = 'Y'
	r12Release r12Step = 'R'
)

// r12Orders is every order of N, M, Y and R with N before Y and M before
// R.
func r12Orders() []string {
	var out []string
	var build func(order []r12Step)
	build = func(order []r12Step) {
		if len(order) == 4 {
			if slices.Index(order, r12No) < slices.Index(order, r12Yes) && slices.Index(order, r12Marked) < slices.Index(order, r12Release) {
				out = append(out, string(order))
			}
			return
		}
		for _, s := range []r12Step{r12No, r12Marked, r12Yes, r12Release} {
			if !slices.Contains(order, s) {
				build(append(order, s))
			}
		}
	}
	build(nil)
	return out
}

// TestAnOlderAnswerIsDecidedBeforeANewerOne fails if a newer answer of
// Sami's is decided before an older one to the same prompt, in any order
// of: the older "No, leave it open" (N), the clip's heard mark (M), the
// newer plain "Yes." (Y), and the judge of what was held for the prompt
// going on (R) (Sol's eleventh review, finding 9: in the order N M Y R the
// yes went to the judge at once and committed while the held no waited).
// Both answers begin past E and T. The older no must drop the proposal,
// and the yes commit nothing. The control: the yes alone commits once.
func TestAnOlderAnswerIsDecidedBeforeANewerOne(t *testing.T) {
	orders := append(r12Orders(), "control: MYR")
	for _, order := range orders {
		t.Run(order, func(t *testing.T) {
			f := outFunctions(t, testOutcomes())
			c, id := r11Proposal(t, f, nil)
			r12Mic(c.micRuns, 5*time.Second, 8*time.Second)
			gate := make(chan struct{})
			var closeGate sync.Once
			release := func() { closeGate.Do(func() { close(gate) }) }
			defer release()
			restore := setModelHandler("timing.", func(point string) {
				if point == "timing.drain" {
					<-gate
				}
			})
			defer restore()
			steps := order
			if len(order) > 4 {
				steps = order[len(order)-3:]
			}
			for _, s := range steps {
				switch r12Step(s) {
				case r12No:
					c.onUtterance(utterance{words: judgeWords("No, leave it open.", time.Duration(judgeE.hi)+800*time.Millisecond, false)})
				case r12Marked:
					c.clipHeard(id, clipProposal, judgeE)
				case r12Yes:
					c.onUtterance(utterance{words: judgeWords("Yes.", time.Duration(judgeE.hi)+1600*time.Millisecond, false)})
				case r12Release:
					release()
				}
			}
			r8Within(3*time.Second, func() bool { return f.ActState(id) != StateProposed })
			time.Sleep(300 * time.Millisecond)
			n := timingCount(f.cfg.Audit, "proposal_committed", id)
			if len(order) > 4 {
				if n != 1 {
					t.Errorf("control: the yes alone committed the proposal %d times (state %s); want once", n, f.ActState(id))
				}
				return
			}
			if n != 0 || f.ActState(id) != StateDropped {
				t.Errorf("the newer yes committed the proposal %d times (state %s); want the older no to drop it", n, f.ActState(id))
			}
		})
	}
}

// r12Reading is a case of finding 14: the route the clip came up to play
// on, the echo of the clip (none when lag is 0), a reading of the route
// the page gives before the yes is judged (before, nil for none) and one
// it gives after the yes was judged, before its commit (atCommit), and
// when the yes begins after E.
type r12Reading struct {
	name             string
	first            *routeReport
	lag              time.Duration
	before, atCommit *[3]*float64 // input, output, base
	yes              time.Duration
	commits          bool
}

// TestAYesIsTimedByTheHighestThresholdOfItsRoutesReadings fails if a yes
// commits the pending proposal though it began inside the threshold T of
// a reading of the route its clip came up to play on: no reading of the
// same route may lower T for it, and one that raises T after the yes was
// judged, before its commit, must hold the commit (Sol's eleventh review,
// finding 14: with no output latency, an input latency of 105 then 110 ms
// raised T from 705 to 710 ms after a yes at 707 ms was judged, and it
// committed; with a 540 ms echo, base and output latencies of 20 and 40,
// then 29 and 49 ms, and an input latency of 310 then 315 ms lowered T
// with the echo from 800 to 782 ms, and a yes at 790 ms committed). No
// speech run of the microphone holds the yes, so T takes wordAlign (60
// ms) more. The controls: on a stable route, and after a reading that
// would lower T, a yes past the highest T commits.
func TestAYesIsTimedByTheHighestThresholdOfItsRoutesReadings(t *testing.T) {
	const ms = time.Millisecond
	in := func(v float64) *[3]*float64 { return &[3]*float64{new(v), nil, nil} }
	cases := []r12Reading{
		{"no output latency, an input latency of 105 then 110 ms at the commit, a yes at 767 ms",
			&routeReport{InputID: "mic", Live: true, Input: new(0.105)}, 0, nil, in(0.110), 767 * ms, false},
		{"a 540 ms echo, base and output of 20 and 40 then 29 and 49 ms, input of 310 then 315 ms, a yes at 850 ms",
			&routeReport{InputID: "mic", Live: true, Input: new(0.31), Output: new(0.04), Base: new(0.02)}, 540 * ms,
			&[3]*float64{new(0.315), new(0.049), new(0.029)}, nil, 850 * ms, false},
		{"no output latency, input of 105, 110 before the judge, then 115 ms at the commit, a yes at 772 ms",
			&routeReport{InputID: "mic", Live: true, Input: new(0.105)}, 0, in(0.110), in(0.115), 772 * ms, false},
		{"no output latency, an input latency of 400 then 420 ms at the commit, a yes at 1070 ms",
			&routeReport{InputID: "mic", Live: true, Input: new(0.4)}, 0, nil, in(0.42), 1070 * ms, false},
		{"control: a stable route, a yes at 770 ms",
			&routeReport{InputID: "mic", Live: true, Input: new(0.11)}, 0, nil, nil, 770 * ms, true},
		{"control: an input latency of 110 then 105 ms at the commit, a yes at 772 ms",
			&routeReport{InputID: "mic", Live: true, Input: new(0.11)}, 0, nil, in(0.105), 772 * ms, true},
	}
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			f := outFunctions(t, testOutcomes())
			c, id := r11Proposal(t, f, tc.first)
			if tc.lag > 0 {
				r12Echo(c, id, judgeE, echoFound{ok: true, lag: tc.lag})
			}
			var once sync.Once
			restore := setModelHandler("timing.", func(point string) {
				if point == "timing.commit" && tc.atCommit != nil {
					once.Do(func() { c.Latency(tc.atCommit[0], tc.atCommit[1], tc.atCommit[2]) })
				}
			})
			defer restore()
			c.clipHeard(id, clipProposal, judgeE)
			if tc.before != nil {
				c.Latency(tc.before[0], tc.before[1], tc.before[2])
			}
			c.onUtterance(utterance{words: judgeWords("Yes.", time.Duration(judgeE.hi)+tc.yes, false)})
			r8Within(3*time.Second, func() bool { return f.ActState(id) != StateProposed })
			time.Sleep(300 * time.Millisecond)
			if n := timingCount(f.cfg.Audit, "proposal_committed", id); (n == 1) != tc.commits {
				t.Errorf("a yes %v after E committed the proposal %d times (state %s); want committed %t", tc.yes, n, f.ActState(id), tc.commits)
			}
		})
	}
}

// r12Sink is a case of finding 16: what the page's audio route does
// while an outcome note's line plays, or after its last frame (late),
// before its receipt.
type r12Sink struct {
	name string
	late bool
	then func(c *Call)
	ok   bool
}

// TestANoteLineIsNotHeardWhenItsRouteChangedWhileItPlayed fails if an
// outcome note's line is taken as heard, and its acknowledged note
// dropped, when the page's audio route changed or was changing while it
// played: the page's stamps may still add the old output latency, so the
// receipt can come before the new sink played the line's end (Sol's
// eleventh review, finding 16: a sink change from 20 to 240 ms, the page
// said its route was changing and reported the new one, the worklet kept
// 20 ms, the receipt came at 10.171 s for audio the sink finished at
// 10.360 s, and the call ended at 10.200 s with the note gone). The note
// must stay for the next call. The control: with no change the line is
// heard, and the note goes.
func TestANoteLineIsNotHeardWhenItsRouteChangedWhileItPlayed(t *testing.T) {
	t.Parallel()
	speaker := &routeReport{InputID: "mic", OutputID: "speaker", Live: true, Output: new(0.02)}
	headset := &routeReport{InputID: "mic", OutputID: "headset", Live: true, Output: new(0.24)}
	change := func(c *Call) {
		c.RouteChanging()
		c.Route(headset)
	}
	cases := []r12Sink{
		{"the sink changes from 20 to 240 ms: route_changing, then the new route", false, change, false},
		{"the page says its route is changing, and its lookup has not ended", false, func(c *Call) { c.RouteChanging() }, false},
		{"the same sink's output latency reads 240 ms", false, func(c *Call) { c.Latency(nil, new(0.24), nil) }, false},
		{"the new route comes after the line's last frame, before the receipt", true, change, false},
		{"control: the route stays", false, func(*Call) {}, true},
	}
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := r11Functions(t, PostConfirm)
			c, _, pg := r12Call(t, f, 9.75)
			// The note reaches the call only as this test plays its line:
			// the call's own listener would settle a silent line at once.
			c.remove()
			pg.mu.Lock()
			pg.out = 0.02
			pg.mu.Unlock()
			c.Route(speaker)
			n := &Note{Kind: "undone", Act: "w9", Title: "the hosted query service", Text: "the proposed answer was not sent"}
			f.note(n)
			f.Ack(n.ID)
			begin := r12LineBegin(c)
			s := c.Speaker()
			r12Write(t, s, 5, false)
			pg.render(5)
			var first, last time.Time
			for k := range 30 {
				a, b := r12Write(t, s, 1, true)
				if k == 0 {
					first = a
				}
				last = b
				pg.render(1)
				if k == 10 && !tc.late {
					tc.then(c)
				}
			}
			pg.render(4)
			if tc.late {
				tc.then(c)
			}
			pg.render(8)
			pl := r12PlaceAt(s, first, last)
			if !pl.ok {
				t.Fatalf("the line is not placed: %+v", pl)
			}
			why := r12NoteHeard(context.Background(), c, n.ID, &pl, begin)
			c.Close()
			f.mu.Lock()
			kept := slices.ContainsFunc(f.pending, func(p Note) bool { return p.ID == n.ID })
			f.mu.Unlock()
			if (why == "") != tc.ok || kept == tc.ok {
				t.Errorf("the note's line: %q, its note kept for the next call %t; want heard %t", why, kept, tc.ok)
			}
		})
	}
}
