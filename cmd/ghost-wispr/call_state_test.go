package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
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
