package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

var equalInts = slices.Equal[[]int]

// statusInts reads a list of whole numbers from a decoded JSON value, and
// says whether it was one.
func statusInts(v any) ([]int, bool) {
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]int, 0, len(list))
	for _, x := range list {
		f, ok := x.(float64)
		if !ok || f != float64(int(f)) {
			return nil, false
		}
		out = append(out, int(f))
	}
	return out, true
}

// TestALinkWithNoCommonVersionCarriesNothing fails if, when the bridge's
// hello names no link version the Pi accepts, the Pi sends it anything but
// its hello and a close with code 4001 and reason link_version, or if
// GET /api/status does not then show the link as version_mismatch with the
// bridge's list and the Pi's.
func TestALinkWithNoCommonVersionCarriesNothing(t *testing.T) {
	r := newLinkRig(t)
	b, hello := r.dial(linkCallAccount) // the Pi's hello, its first message
	if !equalInts(hello.LinkVersions, []int{1}) {
		t.Fatalf("the Pi's hello names versions %v, want [1]", hello.LinkVersions)
	}
	b.hello([]int{2}, "")
	ce := b.closed()
	if ce == nil || ce.Code != 4001 || ce.Text != "link_version" {
		t.Fatalf("after a hello with no common version the Pi's next message is %v, want a close 4001 link_version", ce)
	}
	r.waitLink(call.LinkVersionMismatch)
	got := r.statusCall()
	bridge, bridgeOK := statusInts(got["link_versions"])
	pi, piOK := statusInts(got["pi_link_versions"])
	if got["link"] != call.LinkVersionMismatch || !bridgeOK || !equalInts(bridge, []int{2}) || !piOK || !equalInts(pi, []int{1}) {
		t.Errorf("GET /api/status's call = %v, want link version_mismatch, link_versions [2] and pi_link_versions [1]", got)
	}
	if r.speaker.made() != nil || r.gate.isClosed() {
		t.Error("a link with no common version made a call input or closed the gate")
	}
}

// TestThePiKeepsTheBridgesLastVersions fails if the Pi does not keep the
// list the call pool's bridge named at its last link across a restart, in
// <data dir>/call-link-versions.json, also from a link with no common
// version; or if the test pool's bridge changes it.
func TestThePiKeepsTheBridgesLastVersions(t *testing.T) {
	dir := t.TempDir()
	first := newLinkRigWith(t, linkRigOptions{dir: dir})
	if got := first.link.State().LinkVersions; got != nil {
		t.Fatalf("before any link the call pool's versions = %v, want none", got)
	}
	b := first.linkUp(linkCallAccount, []int{1, 4}, "")
	first.waitFor("the call pool's versions", func() bool { return equalInts(first.link.State().LinkVersions, []int{1, 4}) })
	b.drop()
	first.waitLink(call.LinkDown)
	first.linkUp(linkTestAccount, []int{1, 9}, "")
	first.waitLink(call.LinkUp)
	if got := first.link.State().LinkVersions; !equalInts(got, []int{1, 4}) {
		t.Errorf("after the test pool's link the call pool's versions = %v, want [1 4]", got)
	}

	restarted := newLinkRigWith(t, linkRigOptions{dir: dir})
	if got := restarted.link.State().LinkVersions; !equalInts(got, []int{1, 4}) {
		t.Fatalf("after a restart the call pool's versions = %v, want [1 4]", got)
	}
	m, _ := restarted.dial(linkCallAccount)
	m.hello([]int{2, 3}, "")
	if ce := m.closed(); ce == nil || ce.Code != 4001 {
		t.Fatalf("control: a hello with no common version was not refused: %v", ce)
	}
	again := newLinkRigWith(t, linkRigOptions{dir: dir})
	if got := again.link.State().LinkVersions; !equalInts(got, []int{2, 3}) {
		t.Errorf("after a restart that followed a link with no common version, the versions = %v, want [2 3]", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "call-link-versions.json")); err != nil {
		t.Errorf("the versions are not in the data directory: %v", err)
	}
}

// inACall makes r's call pool bridge's call checking (its bot admitted) or
// live (its chat check passed too), and stops r's app, as a Pi restart
// does: the link ends, and only the data directory is left for the next
// start.
func (r *linkRig) inACall(state string) {
	r.t.Helper()
	if state == call.CallLive {
		r.liveCall()
	} else {
		r.linkUp(linkCallAccount, []int{1}, "admitted")
		r.waitState(call.CallChecking)
	}
	r.stopApp()
	r.waitLink(call.LinkDown)
}

// TestAPiRestartInACallHoldsTheGate fails if, after a Pi restart in the
// middle of a call, checking or live, the gate is not held from the start,
// before any link (spec "Keepalive and a lost link", step 1: a chat pause
// cannot reach the Pi while the link is down); if the hold ends before the
// bridge's hello gives its pause state (step 3); if it outlasts the call's
// end rule (callLostAfter) with no bridge; or if a start after the call
// ended holds the gate. The link main wires (wireCallLink) holds it at once
// too, which main makes before the microphone starts.
func TestAPiRestartInACallHoldsTheGate(t *testing.T) {
	for _, tc := range []struct{ state, botState string }{
		{call.CallChecking, "admitted"},
		{call.CallLive, "in_call"},
	} {
		t.Run("the bridge's hello ends the hold of a "+tc.state+" call", func(t *testing.T) {
			dir := t.TempDir()
			newLinkRigWith(t, linkRigOptions{dir: dir}).inACall(tc.state)
			r := newLinkRigWith(t, linkRigOptions{dir: dir})
			if !r.gate.isClosed() || !r.gate.isLinkHeld() {
				t.Fatalf("at the start after the restart: the gate closed %t, held %t; want held", r.gate.isClosed(), r.gate.isLinkHeld())
			}
			if s := r.link.State(); s.State != tc.state || s.Event != linkEventID || s.Link != call.LinkDown {
				t.Fatalf("at the start after the restart the call is %+v; want %s, event %s, link down", s, tc.state, linkEventID)
			}
			b, _ := r.dial(linkCallAccount)
			if !r.gate.isLinkHeld() {
				t.Fatal("the link's connection ended the hold before the bridge's hello")
			}
			b.hello([]int{1}, tc.botState)
			r.waitFor("the hold released at the bridge's hello", func() bool { return !r.gate.isLinkHeld() })
			waitOpen(t, r.gate)
			if s := r.link.State(); s.State != tc.state || s.Link != call.LinkUp {
				t.Errorf("after the bridge's hello the call is %+v; want %s with the link up", s, tc.state)
			}
		})
	}
	t.Run("the call's end rule ends the hold", func(t *testing.T) {
		dir := t.TempDir()
		newLinkRigWith(t, linkRigOptions{dir: dir}).inACall(call.CallLive)
		r := newLinkRigWith(t, linkRigOptions{dir: dir})
		r.clock.Advance(callLostAfter - time.Second)
		if s := r.link.State(); s.State != call.CallLive || !r.gate.isLinkHeld() {
			t.Fatalf("a second before the end rule the call is %+v and the gate held %t; want live and held", s, r.gate.isLinkHeld())
		}
		r.clock.Advance(time.Second)
		r.waitState(call.CallNone)
		r.waitFor("the hold released at the end rule", func() bool { return !r.gate.isLinkHeld() })
		waitOpen(t, r.gate)
		again := newLinkRigWith(t, linkRigOptions{dir: dir})
		if s := again.link.State(); s.State != call.CallNone || again.gate.isClosed() || again.gate.isLinkHeld() {
			t.Errorf("control: a start after the call ended: the call is %+v, the gate closed %t, held %t; want none and open", s, again.gate.isClosed(), again.gate.isLinkHeld())
		}
	})
	t.Run("the link main wires holds at once", func(t *testing.T) {
		dir := t.TempDir()
		newLinkRigWith(t, linkRigOptions{dir: dir}).inACall(call.CallLive)
		r := newLinkRigWith(t, linkRigOptions{dir: dir, wired: true})
		if !r.gate.isClosed() || !r.gate.isLinkHeld() || r.link.State().State != call.CallLive {
			t.Errorf("as wireCallLink returns after a restart in a live call: the gate closed %t, held %t, the call %+v; want held and live",
				r.gate.isClosed(), r.gate.isLinkHeld(), r.link.State())
		}
	})
}

// TestMainMakesTheCallLinkBeforeTheMicrophoneStarts fails if main calls
// wireCallLink, which holds the gate after a restart in a call
// (TestAPiRestartInACallHoldsTheGate), after it calls startMicrophone: the
// microphone would open the gate and record the office before the hold.
// Only calls in main's own body count, not in a function literal that may
// run later.
func TestMainMakesTheCallLinkBeforeTheMicrophoneStarts(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string][]token.Pos{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "main" || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && (id.Name == "wireCallLink" || id.Name == "startMicrophone") {
					calls[id.Name] = append(calls[id.Name], n.Pos())
				}
			}
			return true
		})
	}
	link, mic := calls["wireCallLink"], calls["startMicrophone"]
	if len(link) != 1 || len(mic) != 1 {
		t.Fatalf("UNKNOWN: main's body calls wireCallLink %d times and startMicrophone %d times, want once each", len(link), len(mic))
	}
	if link[0] > mic[0] {
		t.Errorf("main calls wireCallLink at %s, after startMicrophone at %s: a restart in a call would record before the gate's hold", fset.Position(link[0]), fset.Position(mic[0]))
	}
}

// TestADeferredStartSaysWhatHoldsTheGate fails if the start-up status of a
// microphone whose start waits for the gate does not say what holds the
// gate, as the microphone's row does once the unit runs (closedMicStatus):
// after a restart in a call it is the call's link, not a pause.
func TestADeferredStartSaysWhatHoldsTheGate(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		close                 func(*captureGate)
		status, mic, deepgram string
	}{
		{"paused", (*captureGate).Pause, storage.ComponentStatusPaused, "paused", "when capture resumes"},
		{"held for the light", (*captureGate).HoldForLight, captureLightUnavailable, "recording light", "recording light is confirmed red"},
		{"held for the call's link", (*captureGate).HoldForLink, captureLinkLost, "call's link", "call's bridge links again"},
		{"paused and held for the call's link", func(g *captureGate) { g.Pause(); g.HoldForLink() }, storage.ComponentStatusPaused, "paused", "when capture resumes"},
	} {
		g := newCaptureGate(nil, nil, nil)
		tc.close(g)
		mic, deepgram := deferredStartStatus(g)
		if mic.Name != "mic" || mic.Status != tc.status || !strings.Contains(mic.Message, tc.mic) {
			t.Errorf("%s: the microphone's start-up status = %+v, want %s and a message naming %q", tc.name, mic, tc.status, tc.mic)
		}
		if deepgram.Name != "deepgram" || deepgram.Status != tc.status || !strings.Contains(deepgram.Message, tc.deepgram) {
			t.Errorf("%s: Deepgram's start-up status = %+v, want %s and a message naming %q", tc.name, deepgram, tc.status, tc.deepgram)
		}
	}
}

// TestTheStatusShowsBothSidesVersions fails if GET /api/status's call does
// not give the Pi's link versions (call.Accepted) at all times, and the call
// pool's bridge's list only once that bridge has linked.
func TestTheStatusShowsBothSidesVersions(t *testing.T) {
	r := newLinkRig(t)
	before := r.statusCall()
	if pi, ok := statusInts(before["pi_link_versions"]); !ok || !equalInts(pi, []int{1}) {
		t.Errorf("before any link, pi_link_versions = %v, want [1]", before["pi_link_versions"])
	}
	if v, present := before["link_versions"]; present {
		t.Errorf("before any link, link_versions = %v, want it absent", v)
	}
	r.linkUp(linkCallAccount, []int{1, 3}, "")
	r.waitLink(call.LinkUp)
	after := r.statusCall()
	bridge, bridgeOK := statusInts(after["link_versions"])
	pi, piOK := statusInts(after["pi_link_versions"])
	if !bridgeOK || !equalInts(bridge, []int{1, 3}) || !piOK || !equalInts(pi, []int{1}) {
		t.Errorf("after the call pool's link, the call = %v, want link_versions [1 3] and pi_link_versions [1]", after)
	}
}

// TestTheStatusCallStateIsOneOfTheThree fails if GET /api/status's
// call.state is ever other than none, checking or live (ghost-wispr#201's
// update.sh accepts exactly these), or other than the call's state: none
// with no bot, checking from the bot's join until its chat check, live
// after it, none again once the bot left or its link stayed down past the
// bridge's leave.
func TestTheStatusCallStateIsOneOfTheThree(t *testing.T) {
	r := newLinkRig(t)
	step := func(what, want string) {
		t.Helper()
		r.waitState(want)
		got := r.statusCall()
		state, _ := got["state"].(string)
		switch state {
		case call.CallNone, call.CallChecking, call.CallLive:
		default:
			t.Fatalf("%s: call.state = %q, not one of none, checking, live", what, got["state"])
		}
		if state != want {
			t.Fatalf("%s: call.state = %q, want %q", what, state, want)
		}
		event, _ := got["event"].(string)
		if (want == call.CallNone) != (event == "") {
			t.Errorf("%s: call.event = %q in state %s", what, event, want)
		}
	}
	step("no link", call.CallNone)
	b := r.linkUp(linkCallAccount, []int{1}, "")
	r.waitLink(call.LinkUp)
	step("a bridge with no bot", call.CallNone)
	b.send(callControl("joining"))
	step("the bot asks to join", call.CallChecking)
	b.send(callControl("admitted"))
	step("the bot is admitted", call.CallChecking)
	b.send(chatCheck("passed", "another-event"))
	b.send(callControl("admitted")) // read after it
	step("a chat check of another event", call.CallChecking)
	b.send(chatCheck("passed", linkEventID))
	step("the chat check passed", call.CallLive)
	b.send(callControl("in_call"))
	step("the bot in the call", call.CallLive)
	b.send(callControl("left"))
	step("the bot left", call.CallNone)
	b.send(callControl("joining"))
	step("the next bot asks to join", call.CallChecking)
	b.drop()
	r.waitHeld()
	step("the link lost", call.CallChecking)
	r.clock.Advance(callLostAfter)
	step("the link down past the bridge's leave", call.CallNone)
	b2 := r.linkUp(linkCallAccount, []int{1}, "in_call")
	step("a bridge back with its bot in the call", call.CallLive)
	b2.drop()
	r.waitHeld()
	r.clock.Advance(time.Second)
	r.linkUp(linkCallAccount, []int{1}, "joining")
	step("a bridge back with its bot asking to join", call.CallChecking)
}

// TestARateFaultShowsInTheStatusAndOnThePage fails if GET /api/status's
// call.rate_fault is not null before the bridge reports a rate fault; is not
// the bridge's last rate_fault, {"samples_per_second": n, "at": the time it
// came on the Pi's clock, in RFC 3339}, from then on in that call, through a
// lost link and after the call ends, so the page still warns once the call
// is over; or is not null again once the next call starts. The page's half,
// the warning while it is set, is the test of the same name in
// web/src/components/__tests__/CallBanner.test.ts.
func TestARateFaultShowsInTheStatusAndOnThePage(t *testing.T) {
	r := newLinkRig(t)
	shows := func(what string, samplesPerSecond int, at time.Time) {
		t.Helper()
		var last any
		r.waitFor(what, func() bool {
			last = r.statusCall()["rate_fault"]
			got, ok := last.(map[string]any)
			if !ok || len(got) != 2 || got["samples_per_second"] != float64(samplesPerSecond) {
				return false
			}
			s, _ := got["at"].(string)
			came, err := time.Parse(time.RFC3339, s)
			return err == nil && came.Equal(at)
		})
	}
	none := func(what string) {
		t.Helper()
		got, present := r.statusCall()["rate_fault"]
		if !present || got != nil {
			t.Fatalf("%s: call.rate_fault = %v (present %v), want null", what, got, present)
		}
	}
	none("before any call")
	b := r.liveCall()
	none("in a call with no rate fault")
	r.clock.Advance(100 * time.Millisecond)
	b.send(rateFaultControl(12000))
	shows("the first rate fault", 12000, linkT0.Add(100*time.Millisecond))
	r.clock.Advance(100 * time.Millisecond)
	b.send(rateFaultControl(22050))
	shows("the last rate fault", 22050, linkT0.Add(200*time.Millisecond))

	b.drop()
	r.waitHeld()
	shows("the call's link lost", 22050, linkT0.Add(200*time.Millisecond))
	b2 := r.linkUp(linkCallAccount, []int{1}, "in_call")
	r.waitLink(call.LinkUp)
	shows("the call's bridge back", 22050, linkT0.Add(200*time.Millisecond))
	b2.send(callControl("left"))
	r.waitState(call.CallNone)
	shows("the call over", 22050, linkT0.Add(200*time.Millisecond))

	b2.send(nextCallControl("joining"))
	r.waitState(call.CallChecking)
	none("the next call")
}
