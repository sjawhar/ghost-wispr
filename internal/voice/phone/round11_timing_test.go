package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The round 11 timing tests (INFRA-10431, #361): Sol's tenth review,
// findings 2, 3, 8, 9, 14 and 16. They build on the round 10 harness
// (timing_test.go) and reach the code through
// round11_timing_adapter_test.go, so that the same cases run on the code
// before this round (the red control).

// r11From and r11E are the prompt clip of the finding 2 model cases, as in
// Sol's probe: audible from 9.5 s, its real end at 10.000 s, and its
// audible end E as the page reported it, whose upper bound is 10.020 s.
var (
	r11From = pageTime(9500 * time.Millisecond)
	r11E    = pageEnd{lo: pageTime(10000 * time.Millisecond), hi: pageTime(10020 * time.Millisecond), ok: true}
)

// r11MicSpec is a model microphone: a 20 ms frame stamped at each multiple
// of 20 ms from 8.5 s up to end (12 s when 0), but for those in holes,
// which never came; silence, or a 200 Hz tone at about -20 dBFS where a
// span holds speech, by the stamps. A capture delay moves a span's stamps
// by that much.
type r11MicSpec struct {
	end   time.Duration
	spans [][2]time.Duration
	holes [][2]time.Duration
}

// r11MicOf is the microphone s gives.
func r11MicOf(s r11MicSpec) *micSpeech {
	m := newMicSpeech(micRule)
	end := s.end
	if end == 0 {
		end = 12 * time.Second
	}
	in := func(spans [][2]time.Duration, at time.Duration) bool {
		return slices.ContainsFunc(spans, func(sp [2]time.Duration) bool { return at >= sp[0] && at < sp[1] })
	}
	for at := 8500 * time.Millisecond; at < end; at += micFrameTime {
		if in(s.holes, at) {
			continue
		}
		pcm := make([]int16, micFrame)
		for i := range pcm {
			if sample := at + time.Duration(i)*time.Second/MicRate; in(s.spans, sample) {
				pcm[i] = int16(4634 * math.Sin(2*math.Pi*200*sample.Seconds()))
			}
		}
		m.take(pageTime(at), true, pcm)
	}
	return m
}

// r11Mode names the post mode of a heard check: at once (true) or
// confirm.
func r11Mode(atOnce bool) string {
	if atOnce {
		return PostAtOnce.String()
	}
	return PostConfirm.String()
}

// TestSpeechTheCaptureDelayMovesPastTheEndIsSpeechOverTheClip fails if the
// check that Sami heard a prompt clip with no speech of his over it misses
// speech said over the clip that the capture delay moved past its audible
// end E on the microphone's clock (Sol's tenth review, finding 2: speech
// from 40 ms before the real end, stamped 100 ms late, began after E). The
// clip could be audible to him until E.hi + A on that clock, A the capture
// allowance (timingRule): in at-once mode a speech run that begins
// anywhere from the clip's audible start to E.hi + A fails the clip, for
// each capture delay from 0 to A and each start up to E.hi + A + 100 ms;
// in confirm mode one that begins before E.hi does, and a later one is
// judged as his answer (TestSpeechInTheAllowanceIsNoYes). A run past
// E.hi + A passes: the controls.
func TestSpeechTheCaptureDelayMovesPastTheEndIsSpeechOverTheClip(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	routes := []struct {
		name string
		r    timingRoute
	}{
		{"no latency reported", timingNone},
		{"a 100 ms input latency, no output latency", timingRoute{input: 100 * ms, base: -1, out: -1, echo: -1}},
	}
	for _, rt := range routes {
		route, _ := timingRouteOf(rt.r)
		_, a, _ := timingRule(rt.r)
		until := time.Duration(r11E.hi) + a
		for _, delay := range []time.Duration{0, 20 * ms, 100 * ms, 200 * ms, a} {
			for said := time.Duration(r11From); said+delay <= until+100*ms; said += 20 * ms {
				at := said + delay
				m := r11MicOf(r11MicSpec{spans: [][2]time.Duration{{at, at + 160*ms}}})
				for _, atOnce := range []bool{true, false} {
					over := at < time.Duration(r11E.hi)
					if atOnce {
						over = at <= until
					}
					why := r11Over(m, r11From, r11E, route, atOnce)
					if (why != "") != over {
						t.Errorf("%s, %s, a capture %v late: speech said at %.3f s, stamped at %.3f s (E.hi + A = %.3f s): heard check %q; want over the clip %t",
							rt.name, r11Mode(atOnce), delay, said.Seconds(), at.Seconds(), until.Seconds(), why, over)
					}
				}
			}
		}
	}
}

// TestAHoleThatCanHideSpeechFailsTheClip fails if the heard check of a
// prompt clip passes when the microphone frames over [its audible start,
// E.hi + A] have a hole that could hide a speech run (Sol's tenth review,
// finding 2: a 200 ms hole wholly inside the clip hid a whole short
// interruption), or when they do not reach E.hi + A, in either mode; or
// misses Sol's case in at-once mode. The detector finds speech only in two
// frames in a row above -50 dBFS, so a hole of two frames, or of one
// frame beside a loud frame, can hide a run. The controls: no speech, a
// 20 ms hole between quiet frames, and speech before the clip pass.
func TestAHoleThatCanHideSpeechFailsTheClip(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	span := func(from, to int) [][2]time.Duration {
		return [][2]time.Duration{{time.Duration(from) * ms, time.Duration(to) * ms}}
	}
	route, _ := timingRouteOf(timingNone)
	cases := []struct {
		name            string
		spec            r11MicSpec
		atOnce, confirm bool // heard in each mode
	}{
		{"Sol's case: speech from 40 ms before the real end, stamped 100 ms late", r11MicSpec{spans: span(10060, 10360)}, false, true},
		{"a 200 ms hole that holds a whole short interruption", r11MicSpec{spans: span(9720, 9860), holes: span(9700, 9900)}, false, false},
		{"a 40 ms hole between quiet frames", r11MicSpec{holes: span(9700, 9740)}, false, false},
		{"a one-frame hole beside one loud frame", r11MicSpec{spans: span(9700, 9720), holes: span(9720, 9740)}, false, false},
		{"a 200 ms hole in the capture allowance after the end", r11MicSpec{holes: span(10100, 10300)}, false, false},
		{"microphone frames that stop 180 ms after E.hi", r11MicSpec{end: 10200 * ms}, false, false},
		{"control: a steady 100 ms capture delay, no speech", r11MicSpec{}, true, true},
		{"control: a 20 ms hole between quiet frames, outside any speech", r11MicSpec{holes: span(9800, 9820)}, true, true},
		{"control: speech before the clip's audible start", r11MicSpec{spans: span(9000, 9300)}, true, true},
	}
	for i := range cases {
		c := &cases[i]
		m := r11MicOf(c.spec)
		for _, atOnce := range []bool{true, false} {
			heard := c.confirm
			if atOnce {
				heard = c.atOnce
			}
			if why := r11Over(m, r11From, r11E, route, atOnce); (why == "") != heard {
				t.Errorf("%s, %s: heard check %q; want heard %t", c.name, r11Mode(atOnce), why, heard)
			}
		}
	}
}

// TestSpeechInTheAllowanceIsNoYes fails if, in confirm mode, an answer of
// Sami's after a speech run that began in (E.hi, E.hi + A] can commit
// (Sol's tenth review, finding 2): that run may be speech over the clip
// the capture delay moved past the end. A plain yes that begins anywhere
// in that window must be unsure (the program asks again), other words
// must drop the proposal, and a plain yes past T after a run that began
// anywhere in it must be unsure, with A of each route (timingRule: 300 ms,
// 400 ms with a 100 ms input latency and no output latency). The controls:
// a yes past T with no run in the window is a yes, and a no is no yes.
func TestSpeechInTheAllowanceIsNoYes(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	end := time.Duration(r11E.hi)
	routes := []timingRoute{timingNone, {input: 100 * ms, base: -1, out: -1, echo: -1}}
	for _, r := range routes {
		route, _ := timingRouteOf(r)
		tt, a, _ := timingRule(r)
		late := end + tt + 400*ms
		for start := end + 20*ms; start <= end+a; start += 20 * ms {
			answer := r11MicOf(r11MicSpec{spans: [][2]time.Duration{{start, start + 300*ms}}})
			if got := r11Verdict(answer, r11E, judgeWords("Yes.", start, false), route); got != answerUnsure {
				t.Errorf("T = %v: a plain yes begun %v after E.hi is %s; want unsure", tt, start-end, got)
			}
			if got := r11Verdict(answer, r11E, judgeWords("No.", start, false), route); got != answerOther {
				t.Errorf("T = %v: a no begun %v after E.hi is %s; want another answer", tt, start-end, got)
			}
			then := r11MicOf(r11MicSpec{spans: [][2]time.Duration{{start, start + 100*ms}, {late, late + 300*ms}}})
			if got := r11Verdict(then, r11E, judgeWords("Yes.", late, false), route); got != answerUnsure {
				t.Errorf("T = %v: speech begun %v after E.hi, then a plain yes %v after it, is %s; want unsure", tt, start-end, late-end, got)
			}
		}
		quiet := r11MicOf(r11MicSpec{spans: [][2]time.Duration{{late, late + 300*ms}}})
		if got := r11Verdict(quiet, r11E, judgeWords("Yes.", late, false), route); got != answerYes {
			t.Errorf("control: T = %v: a plain yes %v after E.hi, no speech before it, is %s; want a yes", tt, late-end, got)
		}
		if got := r11Verdict(quiet, r11E, judgeWords("No.", late, false), route); got != answerOther {
			t.Errorf("control: T = %v: a no %v after E.hi is %s; want another answer", tt, late-end, got)
		}
	}
}

// TestSpeechJustPastTheClipsEndKeepsItFromSending fails if, in a call,
// speech of Sami's that begins 100 ms after the clip's last loud frame,
// inside the capture allowance, with no transcript, lets the proposal be
// sent (Sol's tenth review, finding 2): in at-once mode the clip is not
// heard, the proposal drops, and "Not sent." plays; in confirm mode a
// plain yes 1.2 s after the end, past T, is unsure and sends nothing. The
// controls: with no such speech, the clip is heard and the proposal sent.
func TestSpeechJustPastTheClipsEndKeepsItFromSending(t *testing.T) {
	t.Parallel()
	for _, mode := range timingModes {
		for _, speaks := range []bool{true, false} {
			name := mode.String() + ", speech 100 ms after the end"
			if !speaks {
				name = "control: " + mode.String() + ", no speech after the end"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				tc := timingStart(t, &timingSetup{mode: mode, route: true, outcomes: outMade(t)})
				act := tc.propose()
				a := tc.f.cfg.Audit
				end := tc.loudAt() + gateClipLen.Seconds()
				if speaks {
					tc.speak(gateSpan{end + 0.1, end + 0.3})
				}
				if mode == PostConfirm {
					tc.yes(end + 1.2)
				}
				if !speaks {
					if !r8Within(8*time.Second, func() bool { return tc.sends() == 1 }) {
						t.Errorf("control: %d answers sent (state %s); want 1", tc.sends(), tc.f.ActState(act))
					}
					return
				}
				if mode == PostAtOnce {
					if !r8Within(6*time.Second, func() bool { return tc.f.ActState(act) == StateDropped }) {
						t.Errorf("the proposal Sami spoke just after is %s; want dropped", tc.f.ActState(act))
					}
					if n := timingCount(a, "proposal_heard", act); n != 0 {
						t.Errorf("the clip Sami spoke just after was heard %d times; want none", n)
					}
					tc.notSent("Not sent.")
				}
				tc.settled(act, "speech just after the clip's end")
			})
		}
	}
}

// TestAYesIsTimedByTheOutputLatencyThePageDidNotReport fails if a plain
// yes commits when it began within 300 ms plus the reported input latency
// after E, with no output latency reported (Sol's tenth review, finding 3:
// with 240 ms of output latency unreported and 200 ms of input latency
// reported, a yes 198 ms after the real end was stamped 610 ms after E,
// past T = 600 ms). T = 300 ms + A, A = the input latency + M, M = 300 ms
// with no output latency reported (timingRule). The controls: each route
// with its output latency reported, and a yes at its T + 60 ms, commits.
func TestAYesIsTimedByTheOutputLatencyThePageDidNotReport(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	cases := []struct {
		name string
		r    timingRoute
		yes  time.Duration // after E.hi
		want answerKind
	}{
		{"Sol's trace: a 200 ms input latency, 20 ms base, no output latency, a yes 620 ms after E", timingRoute{input: 200 * ms, base: 20 * ms, out: -1, echo: -1}, 620 * ms, answerUnsure},
		{"a 100 ms input latency, no output latency, a yes 620 ms after E", timingRoute{input: 100 * ms, base: -1, out: -1, echo: -1}, 620 * ms, answerUnsure},
		{"a 250 ms input latency, no output latency, a yes 620 ms after E", timingRoute{input: 250 * ms, base: -1, out: -1, echo: -1}, 620 * ms, answerUnsure},
		{"a 500 ms input latency, no output latency, a yes 820 ms after E", timingRoute{input: 500 * ms, base: -1, out: -1, echo: -1}, 820 * ms, answerUnsure},
		{"control: Sol's route with its 240 ms output latency reported, a yes at T + 60 ms", timingRoute{input: 200 * ms, base: 20 * ms, out: 240 * ms, echo: -1}, 660 * ms, answerYes},
		{"control: a 100 ms input latency, a 40 ms output latency, a yes at T + 60 ms", timingRoute{input: 100 * ms, base: -1, out: 40 * ms, echo: -1}, 660 * ms, answerYes},
		{"control: a 500 ms input latency, a 40 ms output latency, a yes at T + 60 ms", timingRoute{input: 500 * ms, base: -1, out: 40 * ms, echo: -1}, 860 * ms, answerYes},
	}
	for i := range cases {
		c := &cases[i]
		at := time.Duration(judgeE.hi) + c.yes
		m := timingMicOf(&timingMicSpec{end: 6 * time.Second, spans: [][2]time.Duration{{at, at + 300*ms}}})
		if got, why := timingJudge(m, judgeE, judgeWords("Yes.", at, false), false, c.r); got != c.want {
			t.Errorf("%s: %s (%s); want %s (T = %v by the rule)", c.name, got, why, c.want, timingThreshold(c.r))
		}
	}
}

// TestTheReceiptIsOnlyTheClipsOwnStream fails if the speaker takes a
// clip's last frame as audible on a report of another stream than the
// one that played it, or once the call ended (Sol's tenth review, finding
// 3: the Output's idle close began a new generation, whose report passed
// as the receipt). The page reports the frame rendered at 1.0 s, audible
// at 1.3 s; 100 ms later the stream closes and opens again and the next
// generation reports a clock past 1.3 s; or it closes and a late report of
// the old generation does; or the page flushes. The call's end is checked
// first: with the passing report already in, a call that ended is not
// heard. The control: a report of the same generation made at 1.31 s.
func TestTheReceiptIsOnlyTheClipsOwnStream(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T) *Speaker {
		t.Helper()
		s := NewSpeaker(func(bool, []byte) error { return nil })
		frame := make([]int16, 240)
		for k := range frame {
			frame[k] = 1000
		}
		if err := s.Write(frame); err != nil {
			t.Fatal(err)
		}
		timingPlayed(s, 0, 240, 1.3, 1.0)
		return s
	}
	cases := []struct {
		name string
		then func(s *Speaker)
		ok   bool
	}{
		{"the stream closes and opens again, and its next generation reports a clock past the audible time", func(s *Speaker) {
			_ = s.Close()
			s.reopen()
			timingPlayed(s, 1, 0, 1.4, 1.35)
		}, false},
		{"the stream closes, and a late report of its generation shows a clock past the audible time", func(s *Speaker) {
			_ = s.Close()
			timingPlayed(s, 0, 240, 1.4, 1.35)
		}, false},
		{"the page flushes, and its next generation reports a clock past the audible time", func(s *Speaker) {
			_, _ = s.Drop()
			timingPlayed(s, 1, 0, 1.4, 1.35)
		}, false},
		{"control: a report of the same generation made past the audible time", func(s *Speaker) { timingPlayed(s, 0, 240, 1.35, 1.31) }, true},
	}
	for i := range cases {
		c := &cases[i]
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := start(t)
			time.AfterFunc(100*time.Millisecond, func() { c.then(s) })
			if err := timingReceipt(context.Background(), s, 240, 500*time.Millisecond); (err == nil) != c.ok {
				t.Errorf("the receipt of the last frame: %v; want heard %t", err, c.ok)
			}
		})
	}
	t.Run("the call ended, with the passing report already in", func(t *testing.T) {
		t.Parallel()
		s := start(t)
		timingPlayed(s, 0, 240, 1.35, 1.31)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := timingReceipt(ctx, s, 240, 500*time.Millisecond); err == nil {
			t.Error("the receipt of the last frame after the call ended: heard; want not heard")
		}
	})
}

// r11Functions is the functions on a stand-in Dispatch in post mode mode,
// with the test's silent outcome lines.
func r11Functions(t *testing.T, mode PostMode) *Functions {
	t.Helper()
	srv := httptest.NewServer(newStandIn())
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: 5 * time.Second,
		Mode: mode, Outcomes: testOutcomes(), Logf: t.Logf})
	t.Cleanup(f.Close)
	return f
}

// r11Proposal opens a call on f whose page plays in real time, has Sami
// ask for an answer on the hosted query service ask and the voice propose
// it, and has the page report the audio route r (a live microphone with
// no latency when nil), the clip come up to play on it, and the
// microphone send 5 s of silence. It returns the call and the act.
func r11Proposal(t *testing.T, f *Functions, r *routeReport) (*Call, string) {
	t.Helper()
	c, conv, _ := outCall(t, f)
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
	for k := range int64(250) {
		c.micRuns.take(pageTime(time.Duration(k)*micFrameTime), true, make([]int16, micFrame))
	}
	return c, id
}

// TestAClipHeardAsItsCallEndsMarksNothing fails if a prompt clip heard to
// its end marks its proposal heard once its call ended (Sol's tenth
// review, finding 3: the call's end is checked under the lock that marks
// it): in at-once mode the write must not be queued, and in confirm mode
// no answer awaited. The control: the same clip on a call that is up.
func TestAClipHeardAsItsCallEndsMarksNothing(t *testing.T) {
	t.Parallel()
	for _, mode := range timingModes {
		for _, up := range []bool{false, true} {
			name := mode.String() + ", the call ended"
			if up {
				name = "control: " + mode.String() + ", the call is up"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := r11Functions(t, mode)
				c, id := r11Proposal(t, f, nil)
				prompt := r11ClipHeard(f, c.fc.key, id, clipProposal, judgeE, func() bool { return up })
				heard := timingCount(f.cfg.Audit, "proposal_heard", id)
				committed := timingCount(f.cfg.Audit, "proposal_committed", id)
				if up {
					if heard != 1 || (mode == PostAtOnce) != (committed == 1) || (mode == PostConfirm) != (prompt == 1) {
						t.Errorf("control: heard %d, committed %d, prompt %d", heard, committed, prompt)
					}
					return
				}
				if heard != 0 || committed != 0 || prompt != 0 {
					t.Errorf("a clip heard after its call ended: heard %d, committed %d, prompt %d; want none", heard, committed, prompt)
				}
			})
		}
	}
}

// TestAPromptClipWhoseAudioNeverEndsDropsItsProposal fails if a proposal
// whose clip's speech never ends, its first 500 ms drained by the page,
// which goes on reporting, and no more audio or end coming, is not
// dropped by the clip's deadline, with "Not sent.", in either mode (Sol's
// tenth review, finding 8: an Aura socket that sent a Warning every 4 s and
// no Flushed kept the proposal waiting with no deadline). The deadline is
// the text's spoken length at 100 ms a character, the chime's 250 ms lead,
// and 5 s; the test allows 3 s more. The control: the clip's speech ends,
// and the clip is heard.
func TestAPromptClipWhoseAudioNeverEndsDropsItsProposal(t *testing.T) {
	t.Parallel()
	for _, mode := range timingModes {
		for _, stuck := range []bool{true, false} {
			name := mode.String() + ", the speech stops after 500 ms and never ends"
			if !stuck {
				name = "control: " + mode.String() + ", the speech ends"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				talk := &timingTalk{}
				if stuck {
					talk.stuckAfter = 5
				}
				tc := timingStart(t, &timingSetup{mode: mode, talk: talk, route: true, outcomes: outMade(t)})
				act := tc.propose()
				a := tc.f.cfg.Audit
				line := ""
				outWait(t, "the proposal's clip to start", func() bool {
					for _, e := range a.Events() {
						if e.Event == "outcome_played" && e.Fields["act"] == act && e.Fields["kind"] == clipProposal {
							line, _ = e.Fields["line"].(string)
							return true
						}
					}
					return false
				})
				if !stuck {
					if !r8Within(8*time.Second, func() bool { return timingCount(a, "proposal_heard", act) > 0 }) {
						t.Errorf("control: the clip whose speech ended was not heard (state %s)", tc.f.ActState(act))
					}
					return
				}
				most := 250*time.Millisecond + time.Duration(utf8.RuneCountInString(line))*100*time.Millisecond + 5*time.Second
				if !r8Within(most+3*time.Second, func() bool { return tc.f.ActState(act) == StateDropped }) {
					t.Errorf("the proposal whose clip never ended is %s %v after it began; want dropped", tc.f.ActState(act), most+3*time.Second)
				}
				if n := timingCount(a, "proposal_heard", act); n != 0 {
					t.Errorf("the clip that never ended was heard %d times; want none", n)
				}
				tc.notSent("Not sent.")
				tc.settled(act, "a clip whose speech never ended")
			})
		}
	}
}

// r11Step is one step of the held answer's race (finding 9).
type r11Step byte

const (
	r11Hold   r11Step = 'H' // Sami's timely yes to the line that asks again comes while that line waits, and is held
	r11Start  r11Step = 'S' // the first prompt's hand-over of what was held for it starts
	r11Again  r11Step = 'R' // the line that asks again is heard to its end, and its own hand-over of what was held is done
	r11Resume r11Step = 'E' // the first prompt's hand-over goes on
)

// r11Orders is every order of the four steps with S before E.
func r11Orders() [][]r11Step {
	var out [][]r11Step
	steps := []r11Step{r11Hold, r11Start, r11Again, r11Resume}
	var build func(order []r11Step)
	build = func(order []r11Step) {
		if len(order) == len(steps) {
			if slices.Index(order, r11Start) < slices.Index(order, r11Resume) {
				out = append(out, slices.Clone(order))
			}
			return
		}
		for _, s := range steps {
			if !slices.Contains(order, s) {
				build(append(order, s))
			}
		}
	}
	build(nil)
	return out
}

// TestAHeldYesIsJudgedOnceInEveryOrder fails if a timely plain yes to the
// line that asks again, held while that line waited, is not judged exactly
// once, committing the proposal once, in any order of: its hold (H), the
// start of the first prompt's hand-over of what was held for it (S), the
// line that asks again heard (R), and the rest of that hand-over (E), S
// before E (Sol's tenth review, finding 9: in the order H S R E the first
// hand-over took the yes, found the line asking, and put it back after
// the line's own hand-over found nothing, and "Not sent." played). The
// control is H S E R, where the yes is back before R takes it.
func TestAHeldYesIsJudgedOnceInEveryOrder(t *testing.T) {
	t.Parallel()
	for _, order := range r11Orders() {
		name := string(order)
		if name == "HSER" {
			name = "control: " + name
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, testOutcomes())
			c, id := r11Proposal(t, f, nil)
			start, resume := r11HeardFirst(c, id, pageEnd{lo: pageTime(990 * time.Millisecond), hi: pageTime(time.Second), ok: true})
			if out := f.answered(c.fc.key, id, 1, &yesVerdict{kind: answerUnsure, text: "Yes."}); out.again == "" {
				t.Fatalf("an unsure yes did not have the program ask again: %+v", out)
			}
			for _, s := range order {
				switch s {
				case r11Hold:
					c.onUtterance(utterance{words: judgeWords("Yes.", 3200*time.Millisecond, false)})
				case r11Start:
					start()
				case r11Again:
					r11AgainHeard(c, id, judgeE)
				case r11Resume:
					resume()
				}
			}
			r8Within(3*time.Second, func() bool { return f.ActState(id) != StateProposed })
			time.Sleep(200 * time.Millisecond)
			if n := timingCount(f.cfg.Audit, "proposal_committed", id); n != 1 {
				t.Errorf("the held yes committed the proposal %d times (state %s); want once", n, f.ActState(id))
			}
		})
	}
}

// TestTheRouteAYesIsTimedByCannotLowerItsThreshold fails if a reading of
// the page's audio route within routeLatencySlack of the last that moves
// the threshold T, with no other change, leaves the pending proposal to be
// committed by a yes past the new T (Sol's tenth review, finding 14: a
// 305 ms output latency, then 296 ms, moved T from 905 ms to 600 ms): a
// reading that moves T past the slack drops it, and one within the slack
// never lowers its T (T + 60 ms for a yes no speech run holds). The
// controls: on a stable route, and on output latencies from 40 to 45 ms,
// which leave T at 600 ms, a yes 750 ms after E commits.
func TestTheRouteAYesIsTimedByCannotLowerItsThreshold(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	cases := []struct {
		name          string
		first         *routeReport
		input, output *float64 // the latency message after the clip is heard
		yes           time.Duration
		commits       bool
	}{
		{"a 305 ms output latency, then 296 ms", &routeReport{InputID: "mic", Live: true, Input: new(0.1), Output: new(0.305)},
			new(0.1), new(0.296), 750 * ms, false},
		{"a 105 ms input latency with no output latency, then 100 ms, a yes 762 ms after E", &routeReport{InputID: "mic", Live: true, Input: new(0.105)},
			new(0.1), nil, 762 * ms, false},
		{"a 100 ms input latency with no output latency, then 105 ms, a yes 762 ms after E", &routeReport{InputID: "mic", Live: true, Input: new(0.1)},
			new(0.105), nil, 762 * ms, false},
		{"control: a stable route", &routeReport{InputID: "mic", Live: true, Input: new(0.1), Output: new(0.04)},
			nil, nil, 750 * ms, true},
		{"control: a 40 ms output latency, then 45 ms", &routeReport{InputID: "mic", Live: true, Input: new(0.1), Output: new(0.04)},
			new(0.1), new(0.045), 750 * ms, true},
	}
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, testOutcomes())
			c, id := r11Proposal(t, f, tc.first)
			c.clipHeard(id, clipProposal, judgeE)
			if tc.input != nil || tc.output != nil {
				c.Latency(tc.input, tc.output, nil)
			}
			c.onUtterance(utterance{words: judgeWords("Yes.", time.Duration(judgeE.hi)+tc.yes, false)})
			r8Within(2*time.Second, func() bool { return f.ActState(id) != StateProposed })
			time.Sleep(200 * time.Millisecond)
			if n := timingCount(f.cfg.Audit, "proposal_committed", id); (n == 1) != tc.commits {
				t.Errorf("a yes %v after E committed the proposal %d times (state %s); want committed %t", tc.yes, n, f.ActState(id), tc.commits)
			}
		})
	}
}

// TestARouteChangeIsTakenWithItsGenerationAtOnce fails if a yes judged
// while the page's new audio route is being taken reads the new route's
// lower threshold and commits under the old route's generation (Sol's
// tenth review, finding 14: the route was published under one lock and its
// generation under another): a Bluetooth output of 200 ms (T = 800 ms)
// changes to a plain speaker (T = 600 ms), and a plain yes 700 ms after E
// is judged between the two steps. The proposal must drop and nothing
// commit. The control: the same report of the Bluetooth route again, and
// a yes 910 ms after E, past its T + 60 ms, commits.
func TestARouteChangeIsTakenWithItsGenerationAtOnce(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	headset := &routeReport{InputID: "mic", OutputLabel: "Test headset (Bluetooth)", Live: true, Output: new(0.2)}
	speaker := &routeReport{InputID: "mic", OutputLabel: "Test speaker", Live: true, Output: new(0.02)}
	cases := []struct {
		name    string
		next    *routeReport
		yes     time.Duration
		commits bool
	}{
		{"the output changes from a Bluetooth headset to a speaker", speaker, 700 * ms, false},
		{"control: the same Bluetooth headset again", headset, 910 * ms, true},
	}
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, testOutcomes())
			c, id := r11Proposal(t, f, headset)
			c.clipHeard(id, clipProposal, judgeE)
			r11RouteRace(c, tc.next, func() {
				c.onUtterance(utterance{words: judgeWords("Yes.", time.Duration(judgeE.hi)+tc.yes, false)})
			})
			r8Within(2*time.Second, func() bool { return f.ActState(id) != StateProposed })
			time.Sleep(200 * time.Millisecond)
			if n := timingCount(f.cfg.Audit, "proposal_committed", id); (n == 1) != tc.commits {
				t.Errorf("a yes %v after E committed the proposal %d times (state %s); want committed %t", tc.yes, n, f.ActState(id), tc.commits)
			}
			if !tc.commits && f.ActState(id) != StateDropped {
				t.Errorf("the proposal is %s after its route changed; want dropped", f.ActState(id))
			}
		})
	}
}

// TestThePagesWordThatTheRouteIsChangingDropsTheProposal fails if the
// page's word that its audio route is changing, which it sends before it
// looks the new route up, leaves the pending proposal to be committed by a
// yes under the old route (Sol's tenth review, finding 14: a play report
// came while the lookup was pending, under the old route). The proposal
// must drop, and a yes 750 ms after E commit nothing. The control: with no
// such word, the same yes commits.
func TestThePagesWordThatTheRouteIsChangingDropsTheProposal(t *testing.T) {
	t.Parallel()
	for _, changing := range []bool{true, false} {
		name := "the page says its route is changing"
		if !changing {
			name = "control: the route does not change"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, testOutcomes())
			c, id := r11Proposal(t, f, nil)
			c.clipHeard(id, clipProposal, judgeE)
			if changing {
				r11Changing(c)
			}
			c.onUtterance(utterance{words: judgeWords("Yes.", time.Duration(judgeE.hi)+750*time.Millisecond, false)})
			r8Within(2*time.Second, func() bool { return f.ActState(id) != StateProposed })
			time.Sleep(200 * time.Millisecond)
			n := timingCount(f.cfg.Audit, "proposal_committed", id)
			if !changing {
				if n != 1 {
					t.Errorf("control: the yes committed the proposal %d times (state %s); want once", n, f.ActState(id))
				}
				return
			}
			if n != 0 || f.ActState(id) != StateDropped {
				t.Errorf("after the page said its route is changing, a yes committed the proposal %d times (state %s); want dropped", n, f.ActState(id))
			}
		})
	}
}

// TestTheServerTakesThePagesWordThatTheRouteIsChanging fails if the
// server does not take the page's route_changing message into the call
// (Call.RouteChanging; Sol's tenth review, finding 14), audited as
// page_route_changing, or if the next route report, the same route as
// before it, is not taken as a change. The control: the route report
// before it starts generation 1.
func TestTheServerTakesThePagesWordThatTheRouteIsChanging(t *testing.T) {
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
	a := f.cfg.Audit
	send := func(msg string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	const speaker = `{"type":"route","route":{"input_id":"mic","input_label":"Test microphone","output_id":"default","output_label":"Test speaker",` +
		`"live":true,"input":0.1,"base":0.01,"output":0.02}}`
	send(speaker)
	waitFor(t, "control: the call to take the page's route", func() bool { return r7cCount(a, "page_route") > 0 })
	if got := r7cLast(a, "page_route"); got["gen"] != int64(1) || got["changed"] != true {
		t.Errorf("control: page_route = %v; want gen 1, changed", got)
	}
	send(`{"type":"route_changing"}`)
	if !r8Within(3*time.Second, func() bool { return r7cCount(a, "page_route_changing") > 0 }) {
		t.Fatal("the call did not take the page's word that its route is changing")
	}
	send(speaker)
	waitFor(t, "the call to take the page's route again", func() bool { return r7cCount(a, "page_route") > 1 })
	if got := r7cLast(a, "page_route"); got["changed"] != true {
		t.Errorf("the route report after route_changing: page_route = %v; want it taken as a change", got)
	}
}

// r11PageScript runs page/app.js (its path the first argument) in node on
// a fake browser: a socket that keeps what the page sends, and an
// enumerateDevices whose each lookup waits until the script answers it.
// The call's socket opens and its first route goes; then the output
// changes (sinkchange), and the script reads what the page sent before
// the lookup is answered and after; then the microphone's device changes,
// and the page's poll (route) runs; then the poll runs with no change.
const r11PageScript = `
const fs = require("fs");
const vm = require("vm");
const src = fs.readFileSync(process.argv[1], "utf8");
const el = () => ({ textContent: "", disabled: false, checked: false, onclick: null, className: "", style: {},
  appendChild() {}, append() {}, prepend() {}, remove() {}, addEventListener() {}, scrollIntoView() {},
  classList: { add() {}, remove() {}, toggle() {} } });
const els = {};
const lookups = [];
const sent = [];
const g = {
  console,
  location: { pathname: "/token/", protocol: "http:", host: "example.test" },
  document: { getElementById: (id) => (els[id] = els[id] || el()), createElement: () => el(), addEventListener() {},
    visibilityState: "visible", body: el() },
  navigator: { mediaDevices: { addEventListener() {}, removeEventListener() {},
    enumerateDevices: () => new Promise((resolve) => lookups.push(resolve)) } },
  WebSocket: class { constructor(url) { this.url = url; this.readyState = 0; } send(m) { sent.push(JSON.parse(m)); } close() {} },
  setInterval: () => 1,
  clearInterval: () => {},
  performance: { now: () => 0 },
};
vm.createContext(g);
vm.runInContext(src, g);
const on = {};
const audio = { sinkId: "old", state: "running", sampleRate: 48000, baseLatency: 0.01, outputLatency: 0.02,
  addEventListener(k, f) { on[k] = f; } };
const settings = { deviceId: "mic", groupId: "group", latency: 0.01, sampleRate: 48000 };
const track = { label: "Test microphone", readyState: "live", muted: false, getSettings: () => ({ ...settings }), addEventListener() {} };
g.testAudio = audio;
vm.runInContext("ctx = testAudio;", g);
const devices = [
  { kind: "audiooutput", deviceId: "old", label: "Old speaker" },
  { kind: "audiooutput", deviceId: "new", label: "New headset" },
];
const settle = () => new Promise((resolve) => setImmediate(resolve));
const types = (from) => sent.slice(from).map((m) => m.type);
const routes = (from) => sent.slice(from).filter((m) => m.type === "route").map((m) => m.route);
const answer = async () => {
  if (lookups.length === 0) throw new Error("no lookup waits");
  lookups.shift()(devices);
  await settle();
};
async function main() {
  const out = {};
  const sock = g.connect({ port: { postMessage() {} } }, audio, track);
  sock.readyState = 1;
  sock.onopen();
  await answer();
  out.start = routes(0);
  let mark = sent.length;
  audio.sinkId = "new";
  on.sinkchange();
  out.sinkBefore = types(mark);
  await answer();
  out.sinkAfter = routes(mark);
  mark = sent.length;
  settings.deviceId = "mic2";
  g.route(sock, audio, track);
  out.pollBefore = types(mark);
  await answer();
  out.pollAfter = routes(mark);
  mark = sent.length;
  g.route(sock, audio, track);
  await answer();
  out.quiet = types(mark);
  console.log(JSON.stringify(out));
}
main().catch((e) => { console.error(e); process.exit(1); });
`

// TestThePageSaysItsRouteIsChangingBeforeItLooksItUp fails if the page,
// on an event that can change its audio route (sinkchange), or on a change
// its poll sees (the microphone's device), does not send route_changing at
// once, before the lookup of the new route is answered, and then the full
// route with the new device (Sol's tenth review, finding 14: the page sent
// route:old, played, route:new, so the server took a play report under the
// old route). It runs page/app.js in node, when the runner has it. The
// controls: the first route goes at the start, and a poll that sees no
// change sends nothing.
func TestThePageSaysItsRouteIsChangingBeforeItLooksItUp(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to run the page")
	}
	src, err := page.ReadFile("page/app.js")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app.js")
	if err := os.WriteFile(path, src, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, "-e", r11PageScript, path).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v: %s", err, out)
	}
	type route struct {
		InputID     string `json:"input_id"`
		OutputID    string `json:"output_id"`
		OutputLabel string `json:"output_label"`
	}
	var got struct {
		Start      []route  `json:"start"`
		SinkBefore []string `json:"sinkBefore"`
		SinkAfter  []route  `json:"sinkAfter"`
		PollBefore []string `json:"pollBefore"`
		PollAfter  []route  `json:"pollAfter"`
		Quiet      []string `json:"quiet"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("node's output %q: %v", out, err)
	}
	if len(got.Start) != 1 || got.Start[0].OutputID != "old" || got.Start[0].OutputLabel != "Old speaker" {
		t.Errorf("control: the routes sent at the start = %+v; want the old speaker's", got.Start)
	}
	if !slices.Equal(got.SinkBefore, []string{"route_changing"}) {
		t.Errorf("on sinkchange, before the lookup was answered, the page sent %q; want route_changing alone", got.SinkBefore)
	}
	if len(got.SinkAfter) != 1 || got.SinkAfter[0].OutputID != "new" || got.SinkAfter[0].OutputLabel != "New headset" {
		t.Errorf("after the lookup, the routes sent = %+v; want the new headset's", got.SinkAfter)
	}
	if !slices.Equal(got.PollBefore, []string{"route_changing"}) {
		t.Errorf("on the poll that saw a new microphone, before the lookup was answered, the page sent %q; want route_changing alone", got.PollBefore)
	}
	if len(got.PollAfter) != 1 || got.PollAfter[0].InputID != "mic2" {
		t.Errorf("after the poll's lookup, the routes sent = %+v; want the new microphone's", got.PollAfter)
	}
	if len(got.Quiet) != 0 {
		t.Errorf("control: a poll that saw no change sent %q; want nothing", got.Quiet)
	}
}

// TestAnOutcomeNoteIsKeptUntilItsLineIsAudible fails if a write's outcome
// note is done once the mixer settled its line and the page has it, while
// the line's last frame is not yet audible (Sol's tenth review, finding
// 16): the page's output holds 3 s it does not report, and the call ends
// 2.5 s after the line began, after the mixer settled it and before it is
// audible. The note must be kept, and replayed to the next listener. The
// control: the same line heard to its end, with the page's
// acknowledgement, leaves nothing to replay.
func TestAnOutcomeNoteIsKeptUntilItsLineIsAudible(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, line string
		p          func() *Pending
	}{
		{"a write of unknown outcome", "Maybe not sent. Check it in Dispatch.", func() *Pending {
			return outPending("answer_ask", "", StateUnknown, errors.New("no answer came"))
		}},
		{"a comment sent", "Comment posted.", func() *Pending { return outPending("comment", "", StateSent, nil) }},
	}
	for i := range cases {
		c := &cases[i]
		for _, ends := range []bool{true, false} {
			name := fmt.Sprintf("%s, the call ends before its line is audible", c.name)
			if !ends {
				name = fmt.Sprintf("control: %s, its line is heard to its end", c.name)
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := outFunctions(t, outMade(t))
				call, _, pg := outCall(t, f)
				pg.slow(3)
				f.queueDone(c.p())
				outWait(t, "the line to start", func() bool { return len(outEvents(f.cfg.Audit, "outcome_played", c.line)) > 0 })
				outAck(t, call, pg)
				if !ends {
					if fields := outHeard(t, f.cfg.Audit, c.line); fields["heard"] != true {
						t.Fatalf("control: the line ended unheard: %v", fields)
					}
					if again := outReplayed(t, f); len(again) != 0 {
						t.Errorf("control: a note whose line was heard and which the page has is replayed: %+v", again)
					}
					return
				}
				time.Sleep(2500 * time.Millisecond)
				call.Close()
				if fields := outHeard(t, f.cfg.Audit, c.line); fields["heard"] != false {
					t.Errorf("the line ended %v; want it not heard: its last frame was not audible when the call ended", fields)
				}
				if again := outReplayed(t, f); len(again) != 1 {
					t.Errorf("the note whose line was not audible when the call ended: replayed %+v; want it, once", again)
				}
			})
		}
	}
}
