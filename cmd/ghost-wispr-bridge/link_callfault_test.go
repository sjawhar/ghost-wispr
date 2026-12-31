//go:build callfault

package main

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// The test pool's bridge links to the Pi's callfault build, which admits the
// test pool alone (spec, "The bridge's identity"): through its own client,
// it answers that Pi's hello, naming its own callfault build, and makes the
// event's bot, where the release bridge makes none
// (TestNoBotWhileThePiRunsAFaultBuild).
func TestTheTestBridgeMakesABotWithAFaultBuildPi(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startLinkBridge(t, linkPiHello(call.BuildCallfault, 1), botCalEvent("ev1", botT0.Add(2*time.Minute), botT0.Add(32*time.Minute)))
		clockWaitFor(t, func() bool { return len(r.pi.controlsOf(t, call.TypeHello)) == 1 }, "the bridge's hello at the Pi")
		if h := r.pi.controlsOf(t, call.TypeHello)[0].Hello; h.Build != call.BuildCallfault {
			t.Fatalf("the test bridge's hello names the build %q, want callfault", h.Build)
		}
		clockWaitFor(t, func() bool { return len(r.api.createdSettings()) == 1 }, "the event's bot")
	})
}

// A test bridge whose run spec's end time has passed makes no link: its
// client never dials the Pi. The control, an end time ahead without
// fake_pi, links through the same client to the Pi.
func TestAnExpiredRunSpecDialsNoPi(t *testing.T) {
	for _, tc := range []struct {
		name  string
		end   time.Time
		dials bool
	}{
		{"an end time ahead (control)", faultStart.Add(time.Hour), true},
		{"an end time that passed", faultStart.Add(-time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := startMemLinkAs(t, linkPiName, linkPiHello(call.BuildCallfault, 1))
				clk := newFakeClock(faultStart)
				log := &faultLog{}
				ls := linkSettings(m.pi, m.md)
				link := newLinkClient(&ls, m.pi.ca.roots, clk, log.logger())
				m.join(link)
				s := settings{RunSpecFile: faultWriteSpec(t, faultSpec(tc.end)), BridgeKey: []byte("bridge-key")}
				deps := bridgeDeps{API: newFakeAttendee(clk), Link: link, Clock: clk, Log: log.logger(), Sockets: &botSockets{}}

				b := faultStartBridge(t, &s, &deps)
				if tc.dials {
					clockWaitFor(t, link.Up, "the link to the Pi")
				} else {
					log.waitLines(t, "RUN-SPEC-REFUSED", 1)
					time.Sleep(200 * time.Millisecond) // a dial would have begun by now
				}
				b.stillRunning(t)
				if err := b.stop(t); err != nil {
					t.Fatalf("startBridge: %v", err)
				}
				if n := m.pi.handshakeCount(); !tc.dials && n != 0 {
					t.Fatalf("TLS handshakes with the Pi = %d after an expired run spec, want none", n)
				}
			})
		})
	}
}

// The test bridge's bot comes from its run spec, whose event has no
// calendar organizer; C2's event needs one, so the bridge gives it a fixed
// one. Its call messages (joining, admitted) and, after the Pi restarts
// while the bot is in the call, its hello naming the event pass the Pi's
// ParseControl and reach the Pi, and no send fails.
func TestTheTestBridgesCallMessagesAndHelloForARunSpecBotReachThePi(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := startMemLinkAs(t, linkPiName, linkPiHello(call.BuildCallfault, 1))
		clk := newFakeClock(faultStart)
		log := &faultLog{}
		ls := linkSettings(m.pi, m.md)
		link := newLinkClient(&ls, m.pi.ca.roots, clk, log.logger())
		m.join(link)
		api := newFakeAttendee(clk)
		webhooks := make(chan webhookEvent)
		s := settings{RunSpecFile: faultWriteSpec(t, faultSpec(faultStart.Add(time.Hour), "chat_check_always_passes")),
			BridgeKey: []byte("bridge-key"), AudioPort: 9443, WebhookPort: 9081}
		deps := bridgeDeps{API: api, Link: link, Clock: clk, Log: log.logger(), Webhooks: webhooks, Sockets: &botSockets{}}
		b := faultStartBridge(t, &s, &deps)

		// states gives the bot's state of each call message at the Pi, which
		// controlsOf has read with ParseControl; each must name an organizer.
		states := func() []string {
			var out []string
			for _, c := range m.pi.controlsOf(t, call.TypeCall) {
				if c.Call.Event.Organizer == "" {
					t.Fatalf("a call message at the Pi names no organizer: %+v", c.Call)
				}
				out = append(out, c.Call.BotState)
			}
			return out
		}
		clockWaitFor(t, func() bool { return slices.Contains(states(), botJoining) }, "the joining call message at the Pi")
		id := api.callsOf("CreateBot")[0].ID
		api.setBot(id, "joined_recording", botEvent{Type: "joined_meeting", At: clk.Now()})
		webhooks <- webhookEvent{Trigger: "bot.state_change", BotID: id, State: &stateChange{New: "joined_recording", Old: "joining", EventType: "joined_meeting"}}
		clockWaitFor(t, func() bool { return slices.Contains(states(), botAdmitted) }, "the admitted call message at the Pi")
		clockWaitFor(t, func() bool { return len(m.pi.controlsOf(t, call.TypeChatCheck)) == 1 }, "the passed chat check at the Pi")

		// The Pi restarts while the bot is in the call: the next link-up's hello
		// names the call.
		m.pi.mu.Lock()
		open := m.pi.open[len(m.pi.open)-1]
		m.pi.mu.Unlock()
		open.close(websocket.CloseGoingAway, "")
		clockWaitFor(t, func() bool { return !link.Up() }, "the link down")
		clk.BlockUntil(t, 2) // the loop's tick and the link's next dial
		clk.Advance(time.Second)
		clockWaitFor(t, func() bool { return len(m.pi.controlsOf(t, call.TypeHello)) == 2 }, "the bridge's hello on the next link-up")
		h := m.pi.controlsOf(t, call.TypeHello)[1].Hello
		if h.BotState != botInCall || h.Event == nil || h.Event.Organizer == "" || !strings.HasPrefix(h.Event.ID, "run-spec-") {
			t.Fatalf("the bridge's hello after the Pi's restart = %+v (event %+v), want the run spec's event with its organizer, in_call", h, h.Event)
		}
		if err := b.stop(t); err != nil {
			t.Fatalf("startBridge: %v", err)
		}
		for _, line := range log.lines(t) {
			if strings.HasPrefix(line.Message, "LINK-SEND-FAILED") {
				t.Fatalf("a send to the Pi failed: %s", line.Raw)
			}
		}
	})
}
