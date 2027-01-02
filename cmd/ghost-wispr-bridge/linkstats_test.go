package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/calendar"
	"github.com/sjawhar/ghost-wispr/internal/call"
)

// statsPi is the Pi's side of one connection in the LINK-STATS tests: it
// sends its hello, pings every 100 ms, and reads all the bridge sends,
// counting its audio frames by stream and its control messages by type, and
// keeping each message with the time it came, the seq of each pong, the
// bridge's hellos, and the bot's state of each call message. sentAt is when
// it sent its hello, and helloAt and pongAt when the bridge's first hello and
// first pong came.
type statsPi struct {
	c      *linkConn
	stop   func()
	sentAt moment

	mu       sync.Mutex
	frames   [call.StreamWisprChime + 1]int
	got      []liveEntry // all of it
	controls map[string]int
	pongs    map[uint64]bool
	hellos   []call.Hello
	helloAt  moment
	pongAt   moment
	states   []string
}

func serveStatsPi(t *testing.T, c *linkConn) *statsPi {
	t.Helper()
	p := &statsPi{c: c, controls: map[string]int{}, pongs: map[uint64]bool{}}
	p.sentAt = momentNow() // before the send, which can wait until the bridge reads it
	c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
	p.stop = c.keepAlive()
	t.Cleanup(p.stop)
	go func() {
		for {
			kind, data, err := c.ws.ReadMessage()
			if err != nil {
				return
			}
			at := momentNow()
			p.mu.Lock()
			if kind == websocket.BinaryMessage {
				var f call.Frame
				if call.ParseFrame(data, &f) == nil {
					p.frames[f.Stream]++
					p.got = append(p.got, liveEntry{moment: at, typ: "frame", stream: f.Stream, seq: f.Seq, clockUS: f.ClockUS})
				}
			} else if ctrl, err := call.ParseControl(data); err == nil {
				p.controls[ctrl.Type]++
				e := liveEntry{moment: at}
				e.of(&ctrl)
				p.got = append(p.got, e)
				switch ctrl.Type {
				case call.TypePong:
					p.pongs[ctrl.Pong.Seq] = true
					if p.pongAt.at.IsZero() {
						p.pongAt = at
					}
				case call.TypeHello:
					p.hellos = append(p.hellos, *ctrl.Hello)
					if p.helloAt.at.IsZero() {
						p.helloAt = at
					}
				case call.TypeCall:
					p.states = append(p.states, ctrl.Call.BotState)
				}
			}
			p.mu.Unlock()
		}
	}()
	return p
}

// bridgeHellos gives the bridge's hellos on this connection, and when the
// first one and the first pong came; zero for none.
func (p *statsPi) bridgeHellos() (hellos []call.Hello, helloAt, pongAt moment) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.hellos), p.helloAt, p.pongAt
}

// callStates gives the bot's state of each call message on this connection.
func (p *statsPi) callStates() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.states)
}

func (p *statsPi) framesOf(stream uint8) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.frames[stream]
}

// messages gives all that the bridge sent so far, each with when it came.
func (p *statsPi) messages() []liveEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

func (p *statsPi) controlsOf(typ string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.controls[typ]
}

func (p *statsPi) ponged(seq uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pongs[seq]
}

// botLeft tells whether the bridge told this connection that its bot left.
func (p *statsPi) botLeft() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.states, botLeft)
}

// statsRig is runBridge with the release link client, a fake Attendee and a
// fake calendar with one event, and a Pi the test drives. The event's bot is
// made at the first link-up; the test admits it.
type statsRig struct {
	*linkBridge
	t         *testing.T
	side      *statsPi // the Pi's open connection
	id, nonce string
	marks     uint64 // marker pings so far
	seq       [call.StreamWisprChime + 1]uint32
}

// newStatsRig makes the rig on the in-memory network (startMemLinkAs,
// through newLinkBridge): call it inside a testing/synctest bubble, where a
// host that stops the process cannot end the link (linkSilence).
func newStatsRig(t *testing.T) *statsRig {
	t.Helper()
	return startStatsRig(t, newLinkBridge(t, nil, statsEvent()))
}

func statsEvent() calendar.Event {
	return botCalEvent("ev1", botT0.Add(2*time.Minute), botT0.Add(32*time.Minute))
}

// startStatsRig runs b's bridge, and serves its first connection.
func startStatsRig(t *testing.T, b *linkBridge) *statsRig {
	t.Helper()
	b.run(t)
	r := &statsRig{t: t, linkBridge: b}
	r.connect()
	clockWaitFor(t, func() bool { return len(r.api.createdSettings()) == 1 }, "the event's bot")
	r.id, r.nonce = r.api.callsOf("CreateBot")[0].ID, r.api.createdSettings()[0].Nonce
	return r
}

// connect serves the bridge's next connection as the Pi, until the bridge's
// hello came on it.
func (r *statsRig) connect() {
	r.t.Helper()
	r.side = serveStatsPi(r.t, r.pi.next(r.t))
	clockWaitFor(r.t, func() bool { return r.side.controlsOf(call.TypeHello) == 1 }, "the bridge's hello")
}

// sync waits until the bridge has read all the Pi sent so far and written all
// it queued before: the Pi pings with a marker seq, which the link answers
// after the messages before it, and the bridge's writer sends after its
// earlier frames.
func (r *statsRig) sync() {
	r.t.Helper()
	r.marks++
	seq := 1<<40 + r.marks
	r.side.c.ping(r.t, seq, 0)
	clockWaitFor(r.t, func() bool { return r.side.ponged(seq) }, "the pong of marker ping %d", seq)
}

// stepTo moves the bridge's clock to at, one tick a second, each after the
// loop waits for its next tick, and returns once the last tick ran.
func (r *statsRig) stepTo(at time.Time) {
	r.t.Helper()
	for r.clk.Now().Before(at) {
		r.clk.BlockUntil(r.t, 1)
		r.clk.Advance(time.Second)
	}
	r.clk.BlockUntil(r.t, 1)
}

// participant joins a person to the call, through Attendee's webhook.
func (r *statsRig) participant(id, name string) {
	p := participantEvent{ID: id, Name: name, Join: true, At: r.clk.Now()}
	r.api.mu.Lock()
	r.api.participants[r.id] = append(r.api.participants[r.id], p)
	r.api.mu.Unlock()
	r.webhooks <- webhookEvent{Trigger: "participant_events.join_leave", BotID: r.id, Participant: &p}
}

// chat writes a line in the call's chat, through Attendee's webhook.
func (r *statsRig) chat(sender, text string) {
	r.api.mu.Lock()
	m := chatMessage{ID: "chat-" + strconv.Itoa(len(r.api.chats[r.id])+1), SenderID: sender, Text: text, At: r.clk.Now()}
	r.api.chats[r.id] = append(r.api.chats[r.id], m)
	r.api.mu.Unlock()
	r.webhooks <- webhookEvent{Trigger: "chat_messages.update", BotID: r.id, Chat: &m}
}

// admit admits the bot, then before calls between the admission and the
// notice's echo, which passes the chat check.
func (r *statsRig) admit(before func()) {
	r.t.Helper()
	r.api.setBot(r.id, "joined_recording", botEvent{Type: "joined_meeting", At: r.clk.Now()})
	r.webhooks <- webhookEvent{Trigger: "bot.state_change", BotID: r.id, State: &stateChange{New: "joined_recording", Old: "joining", EventType: "joined_meeting"}}
	if before != nil {
		before()
	}
	r.chat("bot-device", botTexts().Consent)
	clockWaitFor(r.t, func() bool { return r.side.controlsOf(call.TypeChatCheck) == 1 }, "the chat check at the Pi")
}

// mix sends n frames of the call mix to the Pi, and waits for them there.
func (r *statsRig) mix(n int) {
	r.t.Helper()
	want := r.side.framesOf(call.StreamCallMix) + n
	for range n {
		r.audio <- *mixChunk(r.nonce, 1, callMixSamples, r.clk.Now())
	}
	clockWaitFor(r.t, func() bool { return r.side.framesOf(call.StreamCallMix) == want }, "%d frames of the call mix at the Pi", want)
	r.sync()
}

// send sends the Pi's frames of stream, each delay before now on the
// bridge's clock, on a sender clock shift ahead of the bridge's, and waits
// until the bridge read them.
func (r *statsRig) send(stream uint8, shift time.Duration, delays ...time.Duration) {
	r.t.Helper()
	pcm := make([]int16, call.FrameSamples(stream))
	for _, d := range delays {
		f := call.Frame{Stream: stream, Seq: r.seq[stream], ClockUS: r.clk.Now().Add(shift - d).UnixMicro(), PCM: pcm}
		r.seq[stream]++
		if err := r.side.c.write(websocket.BinaryMessage, call.AppendFrame(nil, f)); err != nil {
			r.t.Fatalf("the Pi's write of a frame of stream %d: %v", stream, err)
		}
		time.Sleep(time.Millisecond) // the work for thousands of frames is not one moment of the bubble's clock
	}
	r.sync()
}

// linkDownFor closes the Pi's connection and refuses the bridge's dials for
// d on its clock, then links again.
func (r *statsRig) linkDownFor(d time.Duration) {
	r.t.Helper()
	r.pi.setRefuse(http.StatusServiceUnavailable)
	r.side.stop()
	r.side.c.close(websocket.CloseNormalClosure, "")
	clockWaitFor(r.t, func() bool { return !r.link.Up() }, "the link down")
	for left := d; left > 0; left -= time.Second {
		r.clk.BlockUntil(r.t, 2) // the loop's next tick and the link's next dial
		if left == time.Second {
			r.pi.setRefuse(0)
		}
		r.clk.Advance(time.Second)
	}
	r.connect()
	r.clk.BlockUntil(r.t, 1)
}

// end ends the bot's call, as Attendee's record and webhook give it, and
// waits until the bridge freed the call: the Pi hears that the bot left.
func (r *statsRig) end() {
	r.t.Helper()
	r.api.setBot(r.id, "ended", botRecord(r.clk.Now(), "leave_requested/user_requested", "left_meeting", "post_processing_completed")...)
	r.webhooks <- webhookEvent{Trigger: "bot.state_change", BotID: r.id, State: &stateChange{New: "ended", Old: "post_processing"}}
	clockWaitFor(r.t, r.side.botLeft, "the bot's end, at the Pi")
}

// lines gives the LINK-STATS lines' messages so far.
func (r *statsRig) lines() []string {
	r.t.Helper()
	var out []string
	for _, m := range r.logs.messages(r.t) {
		if strings.HasPrefix(m, "LINK-STATS ") {
			out = append(out, m)
		}
	}
	return out
}

// wantLines fails the test unless the LINK-STATS lines so far are want.
func (r *statsRig) wantLines(when string, want ...string) {
	r.t.Helper()
	if got := r.lines(); !slices.Equal(got, want) {
		r.t.Fatalf("LINK-STATS lines %s:\n%s\nwant:\n%s", when, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// C9: the bridge logs LINK-STATS each minute while its bot is in a call,
// from its admission, and once at the call's end with final=true, and no line
// before the admission or after the end. A line holds counts alone: no word
// of the meeting, though people's names and chat lines reach the bridge. In
// slice 4 the Pi sends no office frame, so the delay is none, and the bridge
// writes nothing to bot_output, so no frame of it is late.
func TestLinkStatsLogsEachMinuteInACallAndHoldsNoWord(t *testing.T) {
	const (
		person1 = "Person Quokka-4471"
		person2 = "Guest Wombat-8812"
		line1   = "please wispr pause, says quokka-4471"
		line2   = "a line after the check from wombat-8812"
	)
	bubble(t, func(t *testing.T) {
		r := newStatsRig(t)
		r.stepTo(botT0.Add(61 * time.Second))
		r.wantLines("61 s after the bot was made, before its admission")

		r.admit(func() {
			r.participant("spaces/s/devices/p1", person1)
			r.chat("spaces/s/devices/p1", line1)
		})
		r.participant("spaces/s/devices/p2", person2)
		r.chat("spaces/s/devices/p2", line2)
		r.mix(2)
		admitted := r.clk.Now()

		const minute = "LINK-STATS delay_ms_office_to_call=none,none,none delay_out_of_range=0 late_frames_bot_output=0 " +
			"link_down_count=0 link_down_gaps_ms=none sent=1:2,2:0,3:0,4:0,5:0 recv=1:0,2:0,3:0,4:0,5:0 final="
		r.stepTo(admitted.Add(59 * time.Second))
		r.wantLines("59 s into the call")
		r.stepTo(admitted.Add(60 * time.Second))
		r.wantLines("60 s into the call", minute+"false")
		r.stepTo(admitted.Add(119 * time.Second))
		r.wantLines("119 s into the call", minute+"false")
		r.stepTo(admitted.Add(120 * time.Second))
		r.wantLines("120 s into the call", minute+"false", minute+"false")
		r.stepTo(admitted.Add(150 * time.Second))
		r.end()
		r.wantLines("at the call's end, 150 s in", minute+"false", minute+"false", minute+"true")
		r.stepTo(r.clk.Now().Add(3 * time.Minute))
		r.wantLines("3 minutes after the call's end", minute+"false", minute+"false", minute+"true")

		words := []string{person1, person2, line1, line2, "Quokka", "quokka", "wombat", botMeetURL, "organizer@example.com", botTexts().Consent, botTexts().BotName}
		n := 0
		for _, raw := range strings.Split(strings.TrimSpace(r.logs.String()), "\n") {
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatalf("a log line is not one JSON object: %s", raw)
			}
			if msg, _ := m["message"].(string); !strings.HasPrefix(msg, "LINK-STATS ") {
				continue
			}
			n++
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if want := []string{"logging.googleapis.com/labels", "message", "severity", "time"}; !slices.Equal(keys, want) {
				t.Errorf("a LINK-STATS line has the keys %q, want %q alone: %s", keys, want, raw)
			}
			for _, w := range words {
				if strings.Contains(raw, w) {
					t.Errorf("a LINK-STATS line holds %q: %s", w, raw)
				}
			}
		}
		if n != 3 {
			t.Fatalf("LINK-STATS lines read for words = %d, want 3", n)
		}
	})
}

// C9: every figure of LINK-STATS is over the whole call so far, from its
// admission: the office stream's delay change in 1 ms buckets from the
// call's first frame, each quantile less the call's least difference, with
// the differences past 2 s either side counted; each link-down's length, in
// order; and the frames by stream. Frames before the admission, and the
// Wispr streams' frames, are not in the delay. The call's end gives the last
// line, with final=true.
func TestLinkStatsIsCumulativeWithP999AndAFinalLine(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newStatsRig(t)
		// Before the admission: not the call's.
		r.send(call.StreamOffice, 0, repeat(1900*time.Millisecond, 5)...)
		r.admit(nil)
		admitted := r.clk.Now()

		// The first minute: 1,000 frames 30 ms late, three 700 ms, and one
		// 2,500 ms, past the 2 s above the first; Wispr's voice 1 s late, which
		// is not the office stream; 3 frames of the call mix; a link down 3 s.
		first := append(repeat(30*time.Millisecond, 1000), 700*time.Millisecond, 700*time.Millisecond, 700*time.Millisecond, 2500*time.Millisecond)
		r.send(call.StreamOffice, 0, first...)
		r.send(call.StreamWisprVoice, 0, repeat(time.Second, 3)...)
		r.mix(3)
		r.linkDownFor(3 * time.Second)
		line1 := "LINK-STATS delay_ms_office_to_call=0,0,670 delay_out_of_range=1 late_frames_bot_output=0 " +
			"link_down_count=1 link_down_gaps_ms=3000 sent=1:3,2:0,3:0,4:0,5:0 recv=1:0,2:0,3:1004,4:3,5:0 final=false"
		r.stepTo(admitted.Add(60 * time.Second))
		r.wantLines("after the first minute", line1)

		// The second minute: 1,500 frames 10 ms late, 2 of the call mix, a link
		// down 1 s. Over the call: the median is the new least, p99 the 30 ms
		// frames and p99.9 the 700 ms ones, each less 10 ms; one minute alone
		// would give 0,0,0.
		r.send(call.StreamOffice, 0, repeat(10*time.Millisecond, 1500)...)
		r.mix(2)
		r.linkDownFor(time.Second)
		line2 := "LINK-STATS delay_ms_office_to_call=0,20,690 delay_out_of_range=1 late_frames_bot_output=0 " +
			"link_down_count=2 link_down_gaps_ms=3000,1000 sent=1:5,2:0,3:0,4:0,5:0 recv=1:0,2:0,3:2504,4:3,5:0 final="
		r.stepTo(admitted.Add(120 * time.Second))
		r.wantLines("after the second minute", line1, line2+"false")

		r.stepTo(admitted.Add(130 * time.Second))
		r.end()
		r.wantLines("at the call's end", line1, line2+"false", line2+"true")
	})
}

// C9 and c-link: the delay change is each office frame's receive time less
// its sender clock, less the call's least such difference, so the two
// hosts' clock offset cancels in either direction. The same frames, with
// the Pi's clock 5 s ahead of the bridge's (every difference below 0) and
// then 5 s behind, give the same quantiles: frames 1 to 100 ms late give a
// median of 49, a p99 of 98 and a p99.9 of 99.
func TestTheDelayChangeIsLessTheMinimumWithAnyClockOffset(t *testing.T) {
	delays := []time.Duration{50 * time.Millisecond} // the call's first frame is not its least
	for ms := 1; ms <= 100; ms++ {
		if ms != 50 {
			delays = append(delays, time.Duration(ms)*time.Millisecond)
		}
	}
	got := map[string]string{}
	for _, shift := range []time.Duration{5 * time.Second, -5 * time.Second} {
		name := "the Pi's clock " + shift.String() + " ahead"
		runInBubble(t, name, func(t *testing.T) {
			r := newStatsRig(t)
			r.admit(nil)
			r.send(call.StreamOffice, shift, delays...)
			r.end()
			lines := r.lines()
			if len(lines) != 1 || !strings.HasSuffix(lines[0], " final=true") {
				t.Fatalf("LINK-STATS lines = %q, want the call's final line alone", lines)
			}
			field, _, _ := strings.Cut(strings.TrimPrefix(lines[0], "LINK-STATS "), " ")
			got[name] = field
			if want := "delay_ms_office_to_call=49,98,99"; field != want {
				t.Fatalf("with %s: %s, want %s", name, field, want)
			}
		})
	}
	if len(got) != 2 {
		t.Fatalf("delay fields read = %q, want one with each clock offset", got)
	}
}

// repeat is n of d.
func repeat(d time.Duration, n int) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = d
	}
	return out
}
