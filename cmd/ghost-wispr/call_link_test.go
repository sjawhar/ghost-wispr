package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/session"
)

// TestThePisHelloCarriesItsCallTexts fails if the Pi's first message is not
// its hello, with its build, its link versions, the texts of its call
// settings, the jitter target and the gate's state; if it gives texts while
// its settings withhold them (the bridge must then make no bot); or if it
// pings before the bridge's hello names a version both accept.
func TestThePisHelloCarriesItsCallTexts(t *testing.T) {
	r := newLinkRig(t)
	conn, _, err := r.dialRaw(linkCallAccount)
	if err != nil {
		t.Fatal(err)
	}
	b := &linkBridge{t: t, conn: conn}
	t.Cleanup(func() { _ = conn.Close() })
	kind, data, err := b.readRaw()
	if err != nil || kind != websocket.TextMessage {
		t.Fatalf("the Pi's first message: %d %q %v; want its hello as text", kind, data, err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	closings, _ := r.gate.voiceStamp()
	want := map[string]any{
		"type": "hello", "build": "release", "link_versions": []any{1.0}, "jitter_target_ms": 80.0,
		"texts": map[string]any{
			"bot_name": "Test bot (recording)", "consent": "The test bot records this meeting.",
			"paused_open": "The test bot is paused.", "paused_closed": "The test bot is paused, the room closed.",
			"starts_paused": "The room is paused.", "starts_closed": "The room is closed.",
			"resume_hint": "Type resume to resume.", "office_only": "Only the room can open.",
			"resumed": "The test bot records again.", "lost": "The test bot lost the room.",
		},
		"state": map[string]any{"state": "recording", "closings": float64(closings), "pause_source": "none", "hears_room": false},
	}
	if gotJSON, wantJSON := mustJSON(t, got), mustJSON(t, want); gotJSON != wantJSON {
		t.Errorf("the Pi's hello =\n%s\nwant\n%s", gotJSON, wantJSON)
	}
	// No ping before the bridge's hello: with none within 750 ms, the link
	// ends.
	r.clock.Advance(time.Second)
	if ce := b.closed(); ce == nil {
		t.Error("the link with no bridge hello ended with no close")
	}

	withheld := config.Call{JitterTargetMS: 80} // Load withholds every text when one is missing
	r2 := newLinkRigWith(t, linkRigOptions{call: &withheld})
	conn2, _, err := r2.dialRaw(linkCallAccount)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn2.Close() })
	_, data, err = (&linkBridge{t: t, conn: conn2}).readRaw()
	if err != nil {
		t.Fatal(err)
	}
	var hello map[string]json.RawMessage
	if err := json.Unmarshal(data, &hello); err != nil {
		t.Fatal(err)
	}
	if string(hello["texts"]) != "null" {
		t.Errorf("with the texts withheld, the hello's texts = %s, want null", hello["texts"])
	}
}

// TestThePisHelloCarriesTheJitterTargetItsCallInputUses fails if the jitter
// target the Pi's hello gives the bridge is not the one its call input's
// jitter buffer plays at: the bridge paces the office stream at the hello's
// target (spec "The call input"), so the two sides would hold different
// delays. A setting outside the target's bounds, 40 to 260 ms, which config
// refuses, gives both the default 80 ms.
func TestThePisHelloCarriesTheJitterTargetItsCallInputUses(t *testing.T) {
	for _, tc := range []struct {
		setting int
		want    time.Duration
	}{
		{120, 120 * time.Millisecond},
		{300, call.DefaultJitterTarget},
		{20, call.DefaultJitterTarget},
	} {
		t.Run(fmt.Sprintf("jitter_target_ms %d", tc.setting), func(t *testing.T) {
			settings := linkCallSettings()
			settings.JitterTargetMS = tc.setting
			r := newLinkRigWith(t, linkRigOptions{call: &settings})
			b, hello := r.dial(linkCallAccount)
			b.hello([]int{1}, "admitted")
			b.send(chatCheck("passed", linkEventID))
			r.waitFor("the live call's call input", func() bool { return len(r.speaker.made()) == 1 })
			// The call input's jitter buffer, as audio.Output.CallInput makes
			// it for the call mix's 24 kHz.
			plays := call.NewJitterBuffer(24000, call.FrameSamples(call.StreamCallMix), r.speaker.made()[0].cfg.TargetDepth).Target()
			if sent := time.Duration(hello.JitterTargetMS) * time.Millisecond; sent != tc.want || plays != tc.want {
				t.Errorf("the hello's jitter target = %v and the call input plays at %v; want both %v", sent, plays, tc.want)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestMainWiresTheCallLink fails if the link main wires (wireCallLink) does
// not serve /call with the settings' texts, does not give GET /api/status
// its call with this build's name (piBuild: release, or callfault in the
// callfault build), or keeps the call pool's versions anywhere but the data
// directory.
func TestMainWiresTheCallLink(t *testing.T) {
	dir := t.TempDir()
	r := newLinkRigWith(t, linkRigOptions{dir: dir, wired: true})
	b, hello := r.dial(linkCallAccount)
	if hello.Build != piBuild || hello.Texts == nil || hello.Texts.BotName != "Test bot (recording)" {
		t.Errorf("the wired link's hello = %+v, want this build's name %q and the settings' texts", hello, piBuild)
	}
	b.hello([]int{1, 2}, "")
	r.waitFor("the call pool's versions kept", func() bool {
		data, err := os.ReadFile(filepath.Join(dir, "call-link-versions.json"))
		return err == nil && string(data) == "[1,2]\n"
	})
	if got := r.statusCall(); got["build"] != piBuild {
		t.Errorf("GET /api/status's call = %v, want build %q", got, piBuild)
	}
}

// TestThePiPingsEvery250ms fails if the Pi's pings do not come every 250 ms
// from the link-up, with one more seq each and the Pi's clock: the bridge's
// pongs echo them, and keep the link up.
func TestThePiPingsEvery250ms(t *testing.T) {
	r := newLinkRig(t)
	b := r.linkUp(linkCallAccount, []int{1}, "")
	r.waitLink(call.LinkUp)
	for k := 1; k <= 4; k++ {
		r.clock.Advance(250 * time.Millisecond)
		p := b.ping()
		at := linkT0.Add(time.Duration(k) * 250 * time.Millisecond)
		if p.Seq != uint64(k) || p.PiClockUS != at.UnixMicro() {
			t.Fatalf("ping %d = seq %d at %v, want seq %d at %v", k, p.Seq, time.UnixMicro(p.PiClockUS).UTC(), k, at)
		}
		b.pong(p)
		// A frame after the pong: once it reaches Frames, the Pi has read the
		// pong before the clock moves on.
		b.frame(call.StreamParticipant, 0, uint32(k), make([]int16, call.FrameSamples(call.StreamParticipant)))
		select {
		case <-r.link.Frames():
		case <-time.After(testWait):
			t.Fatal("control: the frame after the pong never reached Frames")
		}
	}
	if got := r.link.State().Link; got != call.LinkUp {
		t.Errorf("after 1 s of answered pings the link is %q, want up", got)
	}
}

// TestALostLinkHoldsTheGate fails if a lost link in a call, after the chat
// check or before it, leaves the capture gate open, or holds it any way
// but the link's hold (a pause, or the light's); or if a lost link outside a
// call touches the gate.
func TestALostLinkHoldsTheGate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		botState string
		pass     bool
		want     string
	}{
		{"in a call after the chat check", "admitted", true, call.CallLive},
		{"in a call before the chat check", "admitted", false, call.CallChecking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLinkRig(t)
			b := r.linkUp(linkCallAccount, []int{1}, tc.botState)
			if tc.pass {
				b.send(chatCheck("passed", linkEventID))
			}
			r.waitState(tc.want)
			if r.gate.isClosed() {
				t.Fatal("control: the gate is closed before the loss")
			}
			b.drop()
			r.waitHeld()
			if r.gate.IsPaused() || r.gate.isLightHeld() {
				t.Errorf("a lost link held the gate as a pause (%t) or for the light (%t)", r.gate.IsPaused(), r.gate.isLightHeld())
			}
			if got := r.gate.captureState(fakeMicState(false)); got != captureLinkLost {
				t.Errorf("capture state with the link lost = %q, want %q", got, captureLinkLost)
			}
			if s := r.link.State(); s.Link != call.LinkDown || s.State != tc.want {
				t.Errorf("the call after the loss = %+v, want the link down and the call still %s", s, tc.want)
			}
		})
	}
	t.Run("control: outside a call", func(t *testing.T) {
		r := newLinkRig(t)
		b := r.linkUp(linkCallAccount, []int{1}, "")
		r.waitLink(call.LinkUp)
		b.drop()
		r.waitLink(call.LinkDown)
		r.link.state.waitKept() // the gate's part of the link's end is carried out
		if r.gate.isClosed() || r.gate.isLinkHeld() {
			t.Errorf("a lost link outside a call closed the gate (%t) or held it (%t)", r.gate.isClosed(), r.gate.isLinkHeld())
		}
	})
}

// TestInACallTheLinkIsDownAfter250ms fails if, in a call after the chat
// check, the Pi counts the link down later than 250 ms after the bridge's
// last message, or sooner; or if before the chat check it counts it down
// sooner than 750 ms, when the call mix does not yet come every 20 ms.
func TestInACallTheLinkIsDownAfter250ms(t *testing.T) {
	t.Run("after the chat check: 250 ms", func(t *testing.T) {
		r := newLinkRig(t)
		b := r.liveCall()
		inputs := r.speaker.made()
		if len(inputs) != 1 {
			t.Fatalf("call inputs at the chat check = %d, want 1", len(inputs))
		}
		r.clock.Advance(10 * time.Millisecond)
		b.frame(call.StreamCallMix, 0, 1, mixPCM(0)) // the bridge's last message, at 10 ms
		r.waitFor("the frame in the call input", func() bool { return len(inputs[0].frames()) == 1 })
		r.clock.Advance(240 * time.Millisecond)
		b.ping() // the Pi's wake at 250 ms has run: 240 ms of silence
		if r.gate.isLinkHeld() || r.link.State().Link != call.LinkUp {
			t.Fatalf("after 240 ms of silence in a call the link is %q and the gate held %t; want up and open", r.link.State().Link, r.gate.isLinkHeld())
		}
		r.clock.Advance(10 * time.Millisecond)
		r.waitHeld()
		r.waitLink(call.LinkDown)
		if !inputs[0].isClosed() {
			t.Error("the call input still plays after the link went down")
		}
	})
	t.Run("before the chat check: 750 ms", func(t *testing.T) {
		r := newLinkRig(t)
		b := r.linkUp(linkCallAccount, []int{1}, "admitted")
		r.waitState(call.CallChecking)
		for k := 1; k <= 2; k++ {
			r.clock.Advance(250 * time.Millisecond)
			b.ping() // unanswered
			if r.gate.isLinkHeld() || r.link.State().Link != call.LinkUp {
				t.Fatalf("after %d ms of silence before the chat check the link is %q; want up", 250*k, r.link.State().Link)
			}
		}
		r.clock.Advance(250 * time.Millisecond)
		r.waitHeld()
		r.waitLink(call.LinkDown)
		if ce := b.closed(); ce == nil {
			t.Error("the Pi ended the silent link with no close")
		}
	})
}

// TestTheHoldEndsOnlyAfterTheBridgesPauseState fails if the gate a lost link
// held opens before the bridge's own hello, which gives its pause state:
// at the new connection, or at the Pi's hello on it.
func TestTheHoldEndsOnlyAfterTheBridgesPauseState(t *testing.T) {
	r := newLinkRig(t)
	b := r.liveCall()
	b.drop()
	r.waitHeld()
	b2, _ := r.dial(linkCallAccount) // the Pi took the new connection and sent its hello
	if !r.gate.isLinkHeld() || !r.gate.isClosed() || r.link.State().Link != call.LinkDown {
		t.Fatalf("at the reconnect, before the bridge's hello: the gate held %t, closed %t, link %q; want held, closed and down",
			r.gate.isLinkHeld(), r.gate.isClosed(), r.link.State().Link)
	}
	b2.hello([]int{1}, "in_call")
	r.waitFor("the hold released at the bridge's hello", func() bool { return !r.gate.isLinkHeld() })
	waitOpen(t, r.gate)
	if s := r.link.State(); s.Link != call.LinkUp || s.State != call.CallLive {
		t.Errorf("after the bridge's hello the call is %+v, want the link up and live", s)
	}
	r.waitFor("a new call input for the live call", func() bool { return len(r.speaker.made()) == 2 })
}

// TestAPongWithItsPauseStateEndsTheHold fails if, once the Pi counted a
// silent link down in a call, a message without the bridge's pause state (a
// frame) releases the hold, or the next pong does not.
func TestAPongWithItsPauseStateEndsTheHold(t *testing.T) {
	r := newLinkRig(t)
	b := r.liveCall()
	r.clock.Advance(250 * time.Millisecond)
	p := b.ping() // the silence check ran before the ping
	r.waitHeld()
	b.frame(call.StreamCallMix, 0, 9, mixPCM(9))
	b.frame(call.StreamParticipant, 1, 1, make([]int16, call.FrameSamples(call.StreamParticipant)))
	select {
	case <-r.link.Frames(): // both frames were read, in order
	case <-time.After(testWait):
		t.Fatal("control: the participant's frame never reached Frames")
	}
	if !r.gate.isLinkHeld() || r.link.State().Link != call.LinkDown {
		t.Fatalf("a frame ended the hold: held %t, link %q", r.gate.isLinkHeld(), r.link.State().Link)
	}
	if inputs := r.speaker.made(); len(inputs) != 1 || len(inputs[0].frames()) != 0 {
		t.Fatalf("the frame that came while the link was down reached a call input: %d inputs", len(inputs))
	}
	b.pong(p)
	r.waitFor("the hold released at the pong", func() bool { return !r.gate.isLinkHeld() })
	waitOpen(t, r.gate)
	r.waitLink(call.LinkUp)
	r.waitFor("a new call input for the live call", func() bool { return len(r.speaker.made()) == 2 })
	b.frame(call.StreamCallMix, 0, 10, mixPCM(10))
	in := r.speaker.made()[1]
	r.waitFor("the frame after the pong in the new call input", func() bool { return len(in.frames()) == 1 })
}

// TestACallWhoseBridgeNeverComesBackEndsAfterItsLeave fails if a call whose
// link stays down past the bridge's 2-minute leave keeps call.state live, or
// the gate held, which would hold a nightly update and the office's
// recording for ever; or if it ends the call before the bridge has left, or
// one whose link came back.
func TestACallWhoseBridgeNeverComesBackEndsAfterItsLeave(t *testing.T) {
	runParallel(t)
	t.Run("the bridge never comes back", func(t *testing.T) {
		r := newLinkRig(t)
		b := r.liveCall()
		b.drop()
		r.waitHeld()
		r.clock.Advance(2 * time.Minute) // the bridge posts the lost notice and leaves now; an end rule due by now has run
		r.link.state.waitKept()
		if s := r.link.State(); s.State != call.CallLive || !r.gate.isLinkHeld() {
			t.Fatalf("at the bridge's leave the call is %+v and the gate held %t; want it live and held until the leave is done", s, r.gate.isLinkHeld())
		}
		r.clock.Advance(callLostAfter - 2*time.Minute)
		r.waitState(call.CallNone)
		if s := r.link.State(); s.Event != "" || s.Link != call.LinkDown {
			t.Errorf("the ended call = %+v, want no event and the link down", s)
		}
		r.waitFor("the hold released", func() bool { return !r.gate.isLinkHeld() })
		waitOpen(t, r.gate)
	})
	t.Run("control: a bridge back before its leave", func(t *testing.T) {
		r := newLinkRig(t)
		b := r.liveCall()
		b.drop()
		r.waitHeld()
		r.clock.Advance(119 * time.Second)
		b2 := r.linkUp(linkCallAccount, []int{1}, "in_call")
		r.waitLink(call.LinkUp)
		r.waitFor("a new call input for the live call", func() bool { return len(r.speaker.made()) == 2 })
		in := r.speaker.made()[1]
		// Past the loss's end, the call mix keeps the link up: each frame
		// is read before the clock moves on.
		for seq := uint32(1); r.clock.Now().Before(linkT0.Add(callLostAfter + time.Second)); seq++ {
			r.clock.Advance(200 * time.Millisecond)
			b2.frame(call.StreamCallMix, 0, seq, mixPCM(0))
			r.waitFor("the frame in the call input", func() bool { return len(in.frames()) == int(seq) })
		}
		r.link.state.waitKept()
		if s := r.link.State(); s.State != call.CallLive || s.Link != call.LinkUp || r.gate.isLinkHeld() {
			t.Errorf("a call whose bridge came back = %+v, held %t; want it live with the link up", s, r.gate.isLinkHeld())
		}
	})
}

// TestACallMixFrameOnTheLinkReachesTheCallInput fails if a frame of the call
// mix that comes after the chat check does not reach the speaker's call
// input as it came, if one before the chat check or after the call's end
// does, or if the call input is not made at the jitter target of the Pi's
// settings, or is left open after the call.
func TestACallMixFrameOnTheLinkReachesTheCallInput(t *testing.T) {
	r := newLinkRig(t)
	b := r.linkUp(linkCallAccount, []int{1}, "admitted")
	r.waitState(call.CallChecking)
	b.frame(call.StreamCallMix, 0, 5, mixPCM(5)) // before the chat check
	b.send(chatCheck("passed", linkEventID))
	r.waitState(call.CallLive)
	r.waitFor("the live call's call input", func() bool { return len(r.speaker.made()) >= 1 })
	inputs := r.speaker.made()
	if len(inputs) != 1 {
		t.Fatalf("call inputs once live = %d, want 1", len(inputs))
	}
	if got := inputs[0].cfg.TargetDepth; got != 80*time.Millisecond {
		t.Errorf("the call input's target depth = %v, want call.jitter_target_ms's 80 ms", got)
	}
	if n := len(inputs[0].frames()); n != 0 {
		t.Fatalf("frames in the call input from before the chat check = %d, want 0", n)
	}
	b.frame(call.StreamCallMix, 0, 6, mixPCM(6))
	r.waitFor("the frame after the chat check", func() bool { return len(inputs[0].frames()) == 1 })
	if f := inputs[0].frames()[0]; f.Seq != 6 || !slices.Equal(f.PCM, mixPCM(6)) {
		t.Errorf("the call input got seq %d, want the frame as sent, seq 6", f.Seq)
	}
	b.send(callControl("left"))
	r.waitState(call.CallNone)
	r.waitFor("the call input closed at the call's end", inputs[0].isClosed)
	b.frame(call.StreamCallMix, 0, 7, mixPCM(7))
	b.send(callControl("joining")) // read after the frame
	r.waitState(call.CallChecking)
	if n := len(inputs[0].frames()); n != 1 || len(r.speaker.made()) != 1 {
		t.Errorf("after the call's end: %d frames, %d call inputs; want the one frame and no new input", n, len(r.speaker.made()))
	}
}

// TestAParticipantFrameReachesFrames fails if a participant's frame (stream
// 2) does not reach CallLink's Frames as it came, or if a frame of the call
// mix does.
func TestAParticipantFrameReachesFrames(t *testing.T) {
	runParallel(t)
	r := newLinkRig(t)
	b := r.liveCall()
	b.frame(call.StreamCallMix, 0, 1, mixPCM(1))
	pcm := make([]int16, call.FrameSamples(call.StreamParticipant))
	pcm[7] = 77
	b.frame(call.StreamParticipant, 3, 42, pcm)
	select {
	case f := <-r.link.Frames():
		if f.Stream != call.StreamParticipant || f.Index != 3 || f.Seq != 42 || !slices.Equal(f.PCM, pcm) {
			t.Errorf("Frames gave stream %d index %d seq %d, want the participant's frame: stream 2, index 3, seq 42", f.Stream, f.Index, f.Seq)
		}
	case <-time.After(testWait):
		t.Fatal("the participant's frame never reached Frames")
	}
}

// TestCallLinkSendNeedsAnOpenLink fails if CallLink's Send queues a message
// while no link is up, or does not put one on an open link.
func TestCallLinkSendNeedsAnOpenLink(t *testing.T) {
	r := newLinkRig(t)
	state := call.Control{Type: call.TypeState, State: &call.State{State: "listening", PauseSource: "office_control"}}
	if err := r.link.Send(state); err == nil {
		t.Fatal("Send with no link returned no error")
	}
	b := r.linkUp(linkCallAccount, []int{1}, "")
	r.waitLink(call.LinkUp)
	if err := r.link.Send(state); err != nil {
		t.Fatal(err)
	}
	if m := b.read(); m.Control == nil || m.Control.Type != call.TypeState || m.Control.State.State != "listening" {
		t.Fatalf("the bridge read %+v, want the state sent", m)
	}
	b.drop()
	r.waitLink(call.LinkDown)
	r.waitFor("Send to fail once the link ended", func() bool { return r.link.Send(state) != nil })
}

// TestAFailedLinkWriteIsLoggedByItsClass fails if a write of the Pi's link
// that fails ends the link with no line saying why, or with a line that
// holds more than the error's class, such as its text, which names the
// connection's addresses: the line's whole message is checked. The bridge
// reads nothing, so the Pi's messages fill both sockets' buffers, and a
// write waits out its bound. The messages are chat lines, which the Pi
// never sends: the one control message of any length its queue takes.
func TestAFailedLinkWriteIsLoggedByItsClass(t *testing.T) {
	runParallel(t)
	logs := &linkLog{}
	r := newLinkRigWith(t, linkRigOptions{log: logs.logger()})
	b := r.linkUp(linkCallAccount, []int{1}, "")
	r.waitLink(call.LinkUp)
	if tcp, ok := b.conn.UnderlyingConn().(*net.TCPConn); ok {
		_ = tcp.SetReadBuffer(4096)
	}
	line := call.Control{Type: call.TypeChat, Chat: &call.Chat{SenderID: "filler", Text: strings.Repeat("x", 60<<10), ChatTime: linkT0.Format(time.RFC3339)}}
	// 12 MB, more than both sockets' buffers hold. The queue refuses more
	// once the link has ended, which a failed write may do before the last.
	for range 200 {
		if r.link.Send(line) != nil {
			break
		}
	}
	want := `"msg":"CALL-LINK write_failed bridge=` + linkCallAccount + ` error=timeout"`
	r.waitFor("the failed write's line", func() bool { return strings.Contains(logs.String(), want) })
	r.waitLink(call.LinkDown)
}

// TestCallSocketDoesNotHoldTheStop fails if the store's stop waits for an
// open /call socket, as it waits for each request it admitted; or if the
// socket outlives the app's stop.
func TestCallSocketDoesNotHoldTheStop(t *testing.T) {
	runParallel(t)
	db := openResumeStore(t, filepath.Join(t.TempDir(), "call.db"))
	manager := session.NewManager(db, nil, nil, nil, session.NewDetector(time.Hour), 0)
	r := newLinkRigWith(t, linkRigOptions{hooks: func(h *server.ControlHooks) { h.AdmitRequest = admitRequestsThrough(manager) }})
	b := r.linkUp(linkCallAccount, []int{1}, "")
	r.waitLink(call.LinkUp)
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	stopped := goDone(func() { recoverAtStart(db).stop(ctx, manager, lifecyclePublishWait) })
	if !returnedWithin(stopped, 2*time.Second) {
		t.Fatal("the store's stop waited for the open /call socket")
	}
	resp, err := r.server.Client().Get(r.server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("control: after the store's stop, GET /api/status answered %d, want 503: the stop does not admit requests", resp.StatusCode)
	}
	r.clock.Advance(250 * time.Millisecond)
	b.pong(b.ping()) // the socket is still open after the store's stop
	r.stopApp()
	if ce := b.closed(); ce == nil || ce.Code != websocket.CloseGoingAway {
		t.Errorf("at the app's stop the link ended with %v, want a close going away", ce)
	}
}

// TestTheLinkCountsEachMessageItDrops fails if a second hello on one
// connection, or a frame the Pi cannot read, is left out of the link's end
// line (dropped=), or if two goroutines count them with no lock: the loop
// took each later hello while the reader counted the frames, which go test
// -race reports. The bridge sends a hello and then a frame, again and again,
// so the reader counts a frame while the loop may still count the hello
// before it; one pair finds that order about one time in three.
func TestTheLinkCountsEachMessageItDrops(t *testing.T) {
	const pairs = 50
	logs := &linkLog{}
	r := newLinkRigWith(t, linkRigOptions{log: logs.logger()})
	b := r.linkUp(linkCallAccount, []int{1}, "")
	r.waitLink(call.LinkUp)
	for range pairs {
		b.hello([]int{1}, "") // a later hello on the same connection
		if err := b.conn.WriteMessage(websocket.BinaryMessage, []byte{0xff}); err != nil {
			t.Fatal(err)
		}
	}
	// A frame after them all: once it reaches Frames, the Pi has read them.
	b.frame(call.StreamParticipant, 0, 1, make([]int16, call.FrameSamples(call.StreamParticipant)))
	select {
	case <-r.link.Frames():
	case <-time.After(testWait):
		t.Fatal("control: the frame after the dropped ones never reached Frames")
	}
	b.drop()
	var ended string
	r.waitFor("the link's end line", func() bool {
		for line := range strings.Lines(logs.String()) {
			var record struct{ Msg string }
			if json.Unmarshal([]byte(line), &record) == nil && strings.HasPrefix(record.Msg, "CALL-LINK ended ") {
				ended = record.Msg
				return true
			}
		}
		return false
	})
	if want := fmt.Sprintf(" dropped=%d ", 2*pairs); !strings.Contains(ended+" ", want) {
		t.Errorf("the link's end line = %q, want%s: each later hello and each unreadable frame", ended, strings.TrimRight(want, " "))
	}
}

// TestTheLinkPingsWhileAnotherHolderHasTheGate fails if the Pi's pings stop
// while another holder has the capture gate's control for 1 s, as a slow
// light confirm or a store write does, and the link has the gate's hold to
// change meanwhile: the bridge counts the Pi silent after 750 ms and drops
// the link. In a live call the bridge goes quiet for 250 ms at each step, so
// the Pi counts the link down and asks the gate for its hold, and the
// bridge's pong brings the link back; the gate holds and releases once its
// control is free, and ends open.
func TestTheLinkPingsWhileAnotherHolderHasTheGate(t *testing.T) {
	runParallel(t)
	r := newLinkRig(t)
	b := r.liveCall()
	r.gate.control.Lock() // another holder, for 1 s
	held := time.Now()
	free := make(chan struct{})
	go func() {
		time.Sleep(time.Second)
		r.gate.control.Unlock()
		close(free)
	}()
	t.Cleanup(func() { <-free })
	for k := 1; k <= 3; k++ {
		r.clock.Advance(250 * time.Millisecond)
		_ = b.conn.SetReadDeadline(held.Add(900 * time.Millisecond))
		kind, data, err := b.conn.ReadMessage()
		if err != nil {
			t.Fatalf("ping %d did not come while another holder had the gate's control: %v; the call is %+v", k, err, r.link.State())
		}
		c, err := call.ParseControl(data)
		if kind != websocket.TextMessage || err != nil || c.Ping == nil {
			t.Fatalf("the Pi's message %d = %q, want a ping", k, data)
		}
		b.pong(c.Ping)
		// A frame after the pong: once it reaches Frames, the Pi has read the
		// pong before the clock moves on.
		b.frame(call.StreamParticipant, 0, uint32(k), make([]int16, call.FrameSamples(call.StreamParticipant)))
		select {
		case <-r.link.Frames():
		case <-time.After(testWait):
			t.Fatal("control: the frame after the pong never reached Frames")
		}
	}
	if time.Since(held) >= time.Second {
		t.Fatalf("UNKNOWN: the pings took %v, longer than the gate's control was held", time.Since(held))
	}
	<-free
	r.waitLink(call.LinkUp)
	r.waitFor("the hold released once the gate's control was free", func() bool { return !r.gate.isLinkHeld() })
	waitOpen(t, r.gate)
}

// linkMessages are the messages of the link's log lines that start with
// prefix, and the lines whole.
func linkMessages(logs *linkLog, prefix string) (messages, lines []string) {
	for line := range strings.Lines(logs.String()) {
		var record struct{ Msg string }
		if json.Unmarshal([]byte(line), &record) == nil && strings.HasPrefix(record.Msg, prefix) {
			messages = append(messages, record.Msg)
			lines = append(lines, line)
		}
	}
	return messages, lines
}

// TestTheLinkLogWritesAnAccountAsTheAuthLogDoes fails if a CALL-LINK line
// names a bridge's account other than as the authorization's log does
// (server.LogName): quoted when it holds anything but letters, digits and
// @._+-, so an account cannot pass for another field. The account here holds
// a space and a quote. The lines: the link up at the hello and at a pong
// after a silence in a call, the holder of a call that keeps another bridge
// out, and the link's end.
func TestTheLinkLogWritesAnAccountAsTheAuthLogDoes(t *testing.T) {
	const odd = "o'neil bridge@example-project.iam.gserviceaccount.com"
	quoted := strconv.Quote(odd)
	table := linkTable()
	table.Rows = append(table.Rows, config.AuthRow{Kind: config.PrincipalAccount, Email: odd, Routes: config.RoutesCall})
	logs := &linkLog{}
	r := newLinkRigWith(t, linkRigOptions{log: logs.logger(), hooks: func(h *server.ControlHooks) {
		h.Authorizer = server.NewAuthorizer(table, linkAudience, linkTokens{}, discardLogger, time.Now)
	}})
	b := r.linkUp(odd, []int{1}, "admitted")
	b.send(chatCheck("passed", linkEventID))
	r.waitState(call.CallLive)
	r.clock.Advance(250 * time.Millisecond)
	p := b.ping()
	r.waitHeld()
	b.pong(p)
	r.waitFor("the hold released at the pong", func() bool { return !r.gate.isLinkHeld() })
	b.drop()
	r.waitHeld()
	tb := r.dialConn(linkTestAccount)
	if ce := tb.closed(); ce == nil || ce.Code != websocket.CloseTryAgainLater {
		t.Fatalf("control: the test pool's link in the odd bridge's call ended with %v, want 1013", ce)
	}
	want := []string{
		"CALL-LINK up bridge=" + quoted + " versions=1",
		"CALL-LINK up bridge=" + quoted,
		"CALL-LINK ended bridge=" + quoted + " reason=ended ",
		"CALL-LINK call_held bridge=" + linkTestAccount + " holder=" + quoted + " ",
	}
	// The test pool's refused link ends last: its end line follows every
	// line the test reads.
	r.waitFor("the test pool's end line", func() bool {
		ended, _ := linkMessages(logs, "CALL-LINK ended bridge="+linkTestAccount+" ")
		return len(ended) > 0
	})
	messages, _ := linkMessages(logs, "CALL-LINK ")
	for _, w := range want {
		if !slices.ContainsFunc(messages, func(m string) bool { return m == w || strings.HasPrefix(m, w) && strings.HasSuffix(w, " ") }) {
			t.Errorf("no line %q in the link's lines %q", w, messages)
		}
	}
	for _, m := range messages {
		if strings.Contains(m, "="+odd) {
			t.Errorf("a line names the account unquoted: %q", m)
		}
	}
}

// TestTheLinksEndLineNamesItsReadErrorByClass fails if the CALL-LINK ended
// line, at a link the Pi ended or one the bridge dropped, holds the read
// error's text, which names the connection's addresses, or does not name
// its class: closed for the Pi's own close, close_1006 for a connection the
// bridge dropped with no close message.
func TestTheLinksEndLineNamesItsReadErrorByClass(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*linkRig, *linkBridge)
		want string
	}{
		{"the Pi ends a silent link", func(r *linkRig, _ *linkBridge) { r.clock.Advance(linkSilence) }, "reason=silent dropped=0 error=closed"},
		{"the bridge drops the link", func(_ *linkRig, b *linkBridge) { b.drop() }, "reason=ended dropped=0 error=close_1006"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &linkLog{}
			r := newLinkRigWith(t, linkRigOptions{log: logs.logger()})
			b := r.linkUp(linkCallAccount, []int{1}, "")
			r.waitLink(call.LinkUp)
			tc.end(r, b)
			var messages, lines []string
			r.waitFor("the link's end line", func() bool {
				messages, lines = linkMessages(logs, "CALL-LINK ended ")
				return len(messages) > 0
			})
			if want := "CALL-LINK ended bridge=" + linkCallAccount + " " + tc.want; messages[0] != want {
				t.Errorf("the end line = %q, want %q", messages[0], want)
			}
			if strings.Contains(lines[0], "127.0.0.1") {
				t.Errorf("the end line holds an address: %s", lines[0])
			}
		})
	}
}

// ended reads until b's link ends, past any ping the Pi sends meanwhile, and
// fails the test unless it ends within testWait.
func (b *linkBridge) ended() {
	b.t.Helper()
	_ = b.conn.SetReadDeadline(time.Now().Add(testWait))
	for {
		if _, _, err := b.conn.ReadMessage(); err != nil {
			var ne interface{ Timeout() bool }
			if errors.As(err, &ne) && ne.Timeout() {
				b.t.Fatalf("the link did not end within %v", testWait)
			}
			return
		}
	}
}

// dialStatus is the status a dial of /call as account answers: 101 when it
// takes /call, else the refusal's.
func (r *linkRig) dialStatus(account string) int {
	r.t.Helper()
	conn, resp, err := r.dialRaw(account)
	if err == nil {
		r.t.Cleanup(func() { _ = conn.Close() })
		return http.StatusSwitchingProtocols
	}
	if resp == nil {
		r.t.Fatalf("dial /call as %s: %v", account, err)
	}
	return resp.StatusCode
}

// heardAfter has the bridge send a participant's frame, and waits until it
// reaches Frames: the Pi has heard everything the bridge sent before it.
func (r *linkRig) heardAfter(b *linkBridge, seq uint32) {
	r.t.Helper()
	b.frame(call.StreamParticipant, 0, seq, make([]int16, call.FrameSamples(call.StreamParticipant)))
	select {
	case <-r.link.Frames():
	case <-time.After(testWait):
		r.t.Fatal("the bridge's frame never reached Frames")
	}
}

// TestASecondConnectionOfOneAccountTakesCallOnlyFromASilentLink fails if a
// dial of the account that holds /call takes it while the Pi still hears
// that account's link, as two instances of one pool would from each other;
// or if it does not take /call once the link has been silent for the bound
// that counts it down in its state: 250 ms in a call after the chat check,
// where the call mix comes every 20 ms, else 750 ms, where the bridge sends
// only a pong each 250 ms and is silent for nearly that long before each.
func TestASecondConnectionOfOneAccountTakesCallOnlyFromASilentLink(t *testing.T) {
	runParallel(t)
	t.Run("outside a call: 750 ms", func(t *testing.T) {
		r := newLinkRig(t)
		b := r.linkUp(linkCallAccount, []int{1}, "")
		r.waitLink(call.LinkUp)
		r.clock.Advance(pingEvery)
		b.pong(b.ping())
		r.heardAfter(b, 1) // the last message, at 250 ms
		for _, step := range []time.Duration{240 * time.Millisecond, 20 * time.Millisecond} {
			r.clock.Advance(step)
			silence := r.clock.Now().Sub(linkT0.Add(pingEvery))
			if status := r.dialStatus(linkCallAccount); status != http.StatusConflict {
				t.Fatalf("outside a call, a dial of the holder's account %v after its last message answered %d, want 409", silence, status)
			}
		}
		r.clock.Advance(500 * time.Millisecond) // 760 ms of silence
		if status := r.dialStatus(linkCallAccount); status != http.StatusSwitchingProtocols {
			t.Fatalf("outside a call, a dial of the holder's account 760 ms after its last message answered %d, want the socket", status)
		}
	})
	t.Run("in a call after the chat check: 250 ms", func(t *testing.T) {
		r := newLinkRig(t)
		b := r.liveCall() // the last message, the chat check, at 0 ms
		r.clock.Advance(240 * time.Millisecond)
		if status := r.dialStatus(linkCallAccount); status != http.StatusConflict {
			t.Fatalf("in a call, a dial of the holder's account 240 ms after its last message answered %d, want 409", status)
		}
		r.clock.Advance(20 * time.Millisecond)
		if status := r.dialStatus(linkCallAccount); status != http.StatusSwitchingProtocols {
			t.Fatalf("in a call, a dial of the holder's account 260 ms after its last message answered %d, want the socket", status)
		}
		b.ended()
	})
}

// TestEachChangeOfTheCallIsLoggedOnce fails if a message of the bridge that
// leaves the call's state and event as they were writes a CALL line: a bot
// that asks to join and is then admitted is one change, to checking, and a
// chat check that passed followed by the bot in the call is one, to live.
// The control: each real change, and the call's end, writes its line.
func TestEachChangeOfTheCallIsLoggedOnce(t *testing.T) {
	logs := &linkLog{}
	r := newLinkRigWith(t, linkRigOptions{log: logs.logger()})
	b := r.linkUp(linkCallAccount, []int{1}, "")
	r.waitLink(call.LinkUp)
	for _, c := range []*call.Control{callControl("joining"), callControl("admitted"), chatCheck("passed", linkEventID), callControl("in_call"), callControl("left")} {
		b.send(c)
	}
	// The call is none before the first message too, so the test waits for
	// the end's own line: every message before it was taken first.
	r.waitFor("the call's end line", func() bool {
		ended, _ := linkMessages(logs, "CALL state=none ")
		return len(ended) > 0
	})
	got, _ := linkMessages(logs, "CALL state=")
	want := []string{"CALL state=checking event=" + linkEventID, "CALL state=live event=" + linkEventID, "CALL state=none event="}
	if !slices.Equal(got, want) {
		t.Errorf("the call's lines = %q, want %q: one for each change", got, want)
	}
}

// TestAGateHoldNeverWaitsForTheDisk fails if a lost link in a call holds the
// gate only once a save of call-state.json, which syncs the disk, is done:
// an SD card under the recorder's own writes can take hundreds of
// milliseconds to sync, and the office would record meanwhile while a chat
// pause cannot reach the gate. The save here waits in its sync until the
// test ends.
func TestAGateHoldNeverWaitsForTheDisk(t *testing.T) {
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	var armed atomic.Bool
	slowSync := func(f *os.File) error {
		if armed.Load() && strings.HasPrefix(filepath.Base(f.Name()), "."+callStateFile+"-") {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-block
		}
		return f.Sync()
	}
	r := newLinkRigWith(t, linkRigOptions{sync: slowSync})
	t.Cleanup(func() { close(block) }) // before the rig's own cleanup, which waits for the save
	armed.Store(true)
	b := r.linkUp(linkCallAccount, []int{1}, "admitted") // the call starts: its save waits in its sync
	select {
	case <-entered:
	case <-time.After(testWait):
		t.Fatal("UNKNOWN: the call's save never reached its sync")
	}
	b.drop()
	r.waitHeld()
}
