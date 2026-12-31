package main

import (
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

// statsInt reads a whole number at path in GET /api/status's call.stats, and
// fails the test when there is none.
func statsInt(t *testing.T, stats map[string]any, path ...string) int64 {
	t.Helper()
	var v any = stats
	for _, key := range path {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("call.stats has no object at %v: %v", path, stats)
		}
		v = m[key]
	}
	f, ok := v.(float64)
	if !ok || f != float64(int64(f)) {
		t.Fatalf("call.stats.%v = %v, want a whole number", path, v)
	}
	return int64(f)
}

// callToOffice is call.stats.delay_ms.call_to_office's p50, p99 and p999,
// or nil when it is null.
func callToOffice(t *testing.T, stats map[string]any) []int64 {
	t.Helper()
	delay, ok := stats["delay_ms"].(map[string]any)
	if !ok {
		t.Fatalf("call.stats has no delay_ms object: %v", stats)
	}
	v, present := delay["call_to_office"]
	if !present {
		t.Fatalf("call.stats.delay_ms has no call_to_office: %v", stats)
	}
	if v == nil {
		return nil
	}
	return []int64{
		statsInt(t, stats, "delay_ms", "call_to_office", "p50"),
		statsInt(t, stats, "delay_ms", "call_to_office", "p99"),
		statsInt(t, stats, "delay_ms", "call_to_office", "p999"),
	}
}

// linkDownGaps is call.stats.link_down_gaps_ms, which must be a list.
func linkDownGaps(t *testing.T, stats map[string]any) []int {
	t.Helper()
	gaps, ok := statusInts(stats["link_down_gaps_ms"])
	if !ok {
		t.Fatalf("call.stats.link_down_gaps_ms = %v, want a list of whole numbers", stats["link_down_gaps_ms"])
	}
	return gaps
}

// sendDelays sends the call mix's frames to the Pi, one for each delay in
// ms, each received at the fake clock's present: its header's sender clock
// is the present less its delay, plus ahead, the sender clock's offset from
// the Pi's. It waits until in holds them all.
func (r *linkRig) sendDelays(b *linkBridge, in *fakeCallInput, ahead time.Duration, delaysMS []int) {
	r.t.Helper()
	want := len(in.frames()) + len(delaysMS)
	now := r.clock.Now()
	for i, d := range delaysMS {
		sent := now.Add(-time.Duration(d) * time.Millisecond).Add(ahead)
		b.frameSent(call.StreamCallMix, 0, uint32(i+1), sent.UnixMicro(), mixPCM(int16(i)))
	}
	r.waitFor("the frames in the call input", func() bool { return len(in.frames()) == want })
}

// TestTheStatusGivesTheCallToOfficeDelayLateFramesAndLinkDowns fails if GET
// /api/status's call.stats does not give, for the call: delay_ms.call_to_office
// (null before the call's first frame of the call mix, then the p50, p99 and
// p999 of the frames' delay change, each frame's receive time less its
// header's sender clock, less the call's smallest, kept through a lost link),
// delay_out_of_range (the frames more than 2 s from the first's
// difference), late_frames.call_input (the late frames of each of the
// call's inputs of the speaker, the closed ones too), link_down_count (the
// link's downs in the call, none outside it); and if they do not start again
// at the next call.
func TestTheStatusGivesTheCallToOfficeDelayLateFramesAndLinkDowns(t *testing.T) {
	r := newLinkRig(t)
	empty := func(what string) {
		t.Helper()
		stats := r.statusStats()
		if got := callToOffice(t, stats); got != nil {
			t.Errorf("%s: call_to_office = %v, want null", what, got)
		}
		if got := statsInt(t, stats, "delay_out_of_range"); got != 0 {
			t.Errorf("%s: delay_out_of_range = %d, want 0", what, got)
		}
		if got := statsInt(t, stats, "late_frames", "call_input"); got != 0 {
			t.Errorf("%s: late_frames.call_input = %d, want 0", what, got)
		}
		if got := statsInt(t, stats, "link_down_count"); got != 0 {
			t.Errorf("%s: link_down_count = %d, want 0", what, got)
		}
	}
	empty("before any call")
	b := r.liveCall()
	empty("in the call before its first frame")
	first := r.speaker.made()[0]

	// 100 frames, delayed 1 ms to 100 ms, from a sender whose clock is 5 s
	// ahead. The first, 1 ms, is the smallest: the 50th is 49 ms above it,
	// the 99th 98 ms and the 100th 99 ms.
	delays := make([]int, 100)
	for i := range delays {
		delays[i] = i + 1
	}
	r.sendDelays(b, first, 5*time.Second, delays)
	stats := r.statusStats()
	if got := callToOffice(t, stats); !slices.Equal(got, []int64{49, 98, 99}) {
		t.Errorf("after 100 frames delayed 1 to 100 ms: call_to_office p50, p99, p999 = %v, want [49 98 99]", got)
	}
	// One more, 2,501 ms later than the first: past the buckets' 2 s, so it
	// counts in the last bucket, 1,999 ms above the first's and the
	// smallest's, and in delay_out_of_range. Of 101 frames the 51st is now
	// 50 ms, the 100th 99 ms, and the 101st that last bucket.
	r.sendDelays(b, first, 5*time.Second, []int{2502})
	stats = r.statusStats()
	if got := callToOffice(t, stats); !slices.Equal(got, []int64{50, 99, 1999}) {
		t.Errorf("after a frame 2.5 s later: call_to_office = %v, want [50 99 1999]", got)
	}
	if got := statsInt(t, stats, "delay_out_of_range"); got != 1 {
		t.Errorf("delay_out_of_range = %d after one frame past the buckets, want 1", got)
	}
	first.setLate(3)
	if got := statsInt(t, r.statusStats(), "late_frames", "call_input"); got != 3 {
		t.Errorf("late_frames.call_input = %d with 3 late in the call input, want 3", got)
	}

	b.drop()
	r.waitHeld()
	if got := statsInt(t, r.statusStats(), "link_down_count"); got != 1 {
		t.Errorf("link_down_count = %d after the call's link was lost, want 1", got)
	}
	b2 := r.linkUp(linkCallAccount, []int{1}, "in_call")
	r.waitCallInput(2).setLate(2)
	stats = r.statusStats()
	if got := statsInt(t, stats, "late_frames", "call_input"); got != 5 {
		t.Errorf("late_frames.call_input = %d with 3 late in the closed input and 2 in the open one, want 5", got)
	}
	if got := callToOffice(t, stats); !slices.Equal(got, []int64{50, 99, 1999}) {
		t.Errorf("after the link came back: call_to_office = %v, want the call's [50 99 1999]", got)
	}

	b2.send(callControl("left"))
	r.waitState(call.CallNone)
	stats = r.statusStats()
	if got := statsInt(t, stats, "late_frames", "call_input"); got != 5 {
		t.Errorf("after the call: late_frames.call_input = %d, want the call's 5", got)
	}
	if got := statsInt(t, stats, "link_down_count"); got != 1 {
		t.Errorf("after the call: link_down_count = %d, want the call's 1", got)
	}
	b2.drop()
	r.waitLink(call.LinkDown)
	if got := statsInt(t, r.statusStats(), "link_down_count"); got != 1 {
		t.Errorf("link_down_count = %d after a link lost outside a call, want still 1", got)
	}

	b3 := r.linkUp(linkCallAccount, []int{1}, "")
	r.waitLink(call.LinkUp)
	b3.send(nextCallControl("joining"))
	r.waitState(call.CallChecking)
	empty("at the next call")
}

// TestTheCallToOfficeP999IsOverTheWholeCall fails if call.stats'
// call_to_office is not taken over the whole call: an hour of 10,000 frames,
// 30 of them 640 ms late in its first minute, one 20 ms early in its middle,
// and every other 40 ms late, has a p99.9 of 640 ms, the 9,990th, which is
// 620 ms above the smallest, and a p50 and p99 of 40 ms, 20 ms above it. Its
// last minute held only 40 ms frames, so a window of the last minute would
// give a p99.9 of 0.
func TestTheCallToOfficeP999IsOverTheWholeCall(t *testing.T) {
	clock := &fakeLinkClock{now: linkT0}
	speaker := &fakeSpeaker{}
	settings := linkCallSettings()
	s := newCallState(t.Context(), &callLinkConfig{
		Build: call.BuildRelease, Call: settings, DataDir: t.TempDir(), Clock: clock,
		Gate: newCaptureGate(nil, nil, nil), Speaker: speaker.callInput, Log: discardLogger,
	})
	t.Cleanup(s.waitKept) // the call's file is written before its directory is removed
	ev := linkEvent
	if !s.helloFrom(server.CallBridge{Account: linkCallAccount, Preferred: true}, &call.Hello{Build: call.BuildRelease, LinkVersions: []int{1}, BotState: "in_call", Event: &ev}) {
		t.Fatal("the bridge's hello named no common version")
	}
	if !s.live() {
		t.Fatalf("the call is %+v, want live", s.status())
	}
	pcm := mixPCM(0)
	ahead := -3 * time.Second // the sender's clock 3 s behind the Pi's
	for i := range 10000 {
		clock.Advance(360 * time.Millisecond)
		delay := 40 * time.Millisecond
		switch {
		case i >= 100 && i < 130:
			delay = 640 * time.Millisecond
		case i == 5000:
			delay = 20 * time.Millisecond
		}
		s.callMix(uint32(i), pcm, delay-ahead)
	}
	if elapsed := clock.Now().Sub(linkT0); elapsed != time.Hour {
		t.Fatalf("the frames came over %v, want an hour", elapsed)
	}
	got := s.status().Stats.DelayMS.CallToOffice
	if got == nil || got.P50 != 20 || got.P99 != 20 || got.P999 != 620 {
		t.Fatalf("over the hour: call_to_office = %+v, want p50 20, p99 20, p999 620", got)
	}
}

// TestTheDelayChangeIsLessTheMinimumWithAnyClockOffset fails if call.stats'
// call_to_office depends on the offset between the bridge's clock and the
// Pi's: the same frames from a sender whose clock is 5 s ahead, so that
// every raw difference is below 0, and then 5 s behind must give the same
// p50, p99 and p999, each the known delay change less the call's smallest.
// The frames: one of 80 ms first, then one of 55 ms, the smallest, 49 of
// 60 ms, 44 of 80 ms and 5 of 230 ms. The 50th is 60 ms, 5 ms above the
// smallest; the 99th and the 100th 230 ms, 175 ms above it.
func TestTheDelayChangeIsLessTheMinimumWithAnyClockOffset(t *testing.T) {
	delays := []int{80, 55}
	for _, run := range []struct{ ms, n int }{{60, 49}, {80, 44}, {230, 5}} {
		for range run.n {
			delays = append(delays, run.ms)
		}
	}
	got := map[time.Duration][]int64{}
	for _, ahead := range []time.Duration{5 * time.Second, -5 * time.Second} {
		r := newLinkRig(t)
		b := r.liveCall()
		r.sendDelays(b, r.speaker.made()[0], ahead, delays)
		got[ahead] = callToOffice(t, r.statusStats())
	}
	want := []int64{5, 175, 175}
	for ahead, g := range got {
		if !slices.Equal(g, want) {
			t.Errorf("with the sender's clock %v from the Pi's: call_to_office p50, p99, p999 = %v, want %v", ahead, g, want)
		}
	}
}

// TestTheStatusGivesTheLongestPingAndEachLinkDownGap fails if call.stats does
// not give ping_rtt_ms, the p50, p999 and longest round trip of the Pi's
// pings in the call alone (null before one), and link_down_gaps_ms, the
// length of each of the call's link-downs once it has ended, in order: from
// a silence in the call to the next pong, from a lost connection to the next
// hello, and from a lost connection to the call's end 2 min 15 s later.
func TestTheStatusGivesTheLongestPingAndEachLinkDownGap(t *testing.T) {
	r := newLinkRig(t)
	if v, present := r.statusStats()["ping_rtt_ms"]; !present || v != nil {
		t.Fatalf("before any call: ping_rtt_ms = %v (present %v), want null", v, present)
	}
	b := r.liveCall()

	// 250 ms with no message in the call: the link is down, and the first
	// ping goes out at once; its pong, 100 ms later, ends the down.
	r.clock.Advance(250 * time.Millisecond)
	r.waitHeld()
	p1 := b.ping()
	stats := r.statusStats()
	if got := statsInt(t, stats, "link_down_count"); got != 1 {
		t.Errorf("in the first link-down: link_down_count = %d, want 1", got)
	}
	if got := linkDownGaps(t, stats); len(got) != 0 {
		t.Errorf("in the first link-down: link_down_gaps_ms = %v, want none until it ends", got)
	}
	r.clock.Advance(100 * time.Millisecond)
	b.pong(p1)
	r.waitLink(call.LinkUp)
	// Each return of the link waits until the gate's release is carried out,
	// so the waitHeld at the next loss waits for that loss's hold, not for
	// the hold this return releases.
	r.link.state.waitKept()
	// Two more pings, answered in 20 ms and 15 ms. The clock moves only once
	// the Pi has read each pong, which it times by its clock when it reads it.
	r.clock.Advance(150 * time.Millisecond)
	p2 := b.ping()
	r.clock.Advance(20 * time.Millisecond)
	b.pong(p2)
	r.readAll(b)
	r.clock.Advance(230 * time.Millisecond)
	p3 := b.ping()
	r.clock.Advance(15 * time.Millisecond)
	b.pong(p3)
	r.readAll(b)
	pings := func() []int64 {
		stats := r.statusStats()
		if stats["ping_rtt_ms"] == nil {
			return nil
		}
		return []int64{statsInt(t, stats, "ping_rtt_ms", "p50"), statsInt(t, stats, "ping_rtt_ms", "p999"), statsInt(t, stats, "ping_rtt_ms", "max")}
	}
	// 100, 20 and 15 ms: the median is 20 ms, the p99.9 and the longest 100.
	r.waitFor("the three round trips", func() bool { return slices.Equal(pings(), []int64{20, 100, 100}) })

	// The connection lost, and a new one 1.5 s later.
	b.drop()
	r.waitHeld()
	r.clock.Advance(1500 * time.Millisecond)
	b2 := r.linkUp(linkCallAccount, []int{1}, "in_call")
	r.waitLink(call.LinkUp)
	// As at the pong: the gate's release is carried out before the next loss.
	r.link.state.waitKept()
	stats = r.statusStats()
	if got := linkDownGaps(t, stats); !equalInts(got, []int{100, 1500}) {
		t.Errorf("link_down_gaps_ms = %v, want [100 1500]", got)
	}
	if got := statsInt(t, stats, "link_down_count"); got != 2 {
		t.Errorf("link_down_count = %d, want 2", got)
	}

	// Lost again, never back: the call ends 2 min 15 s later, and so does
	// the down.
	b2.drop()
	r.waitHeld()
	r.clock.Advance(callLostAfter)
	r.waitState(call.CallNone)
	stats = r.statusStats()
	if got := linkDownGaps(t, stats); !equalInts(got, []int{100, 1500, 135000}) {
		t.Errorf("after the call ended down: link_down_gaps_ms = %v, want [100 1500 135000]", got)
	}

	// Outside a call, neither a ping nor a lost link counts: a pong 400 ms
	// after its ping, then the connection lost.
	b3 := r.linkUp(linkCallAccount, []int{1}, "")
	r.waitLink(call.LinkUp)
	r.clock.Advance(250 * time.Millisecond)
	p4 := b3.ping()
	r.clock.Advance(400 * time.Millisecond)
	b3.pong(p4)
	r.readAll(b3)
	if got := pings(); !slices.Equal(got, []int64{20, 100, 100}) {
		t.Errorf("after a ping outside the call: ping_rtt_ms = %v, want the call's [20 100 100]", got)
	}
	b3.drop()
	r.waitLink(call.LinkDown)
	stats = r.statusStats()
	if got := statsInt(t, stats, "link_down_count"); got != 3 {
		t.Errorf("after a link lost outside the call: link_down_count = %d, want the call's 3", got)
	}
	if got := linkDownGaps(t, stats); !equalInts(got, []int{100, 1500, 135000}) {
		t.Errorf("after a link lost outside the call: link_down_gaps_ms = %v, want [100 1500 135000]", got)
	}
}

// readAll waits until the Pi has read every message b sent so far: it sends
// a participant's frame, which the Pi reads after them, in order, and gives
// to Frames.
func (r *linkRig) readAll(b *linkBridge) {
	r.t.Helper()
	b.frame(call.StreamParticipant, 0, 0, make([]int16, call.FrameSamples(call.StreamParticipant)))
	select {
	case <-r.link.Frames():
	case <-time.After(testWait):
		r.t.Fatal("the Pi never read a participant's frame sent after the messages before it")
	}
}
