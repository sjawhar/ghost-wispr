package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// relinkOnHello is the release link client, whose Hello, the last read of
// the call mix's check that the link is ready, first drops the link and
// opens the next link-up, once: the call mix's goroutine paused between its
// check and its send for as long as a dial takes.
type relinkOnHello struct {
	*linkClient
	once   sync.Once
	relink func()
}

func (r *relinkOnHello) Hello() call.Hello {
	r.once.Do(r.relink)
	return r.linkClient.Hello()
}

// The spec's table of streams: a frame goes to the Pi only on the link-up
// whose hello the bridge answered, so no frame holds audio of both sides of
// a time down. The call mix checks the link-up and then queues the frame;
// when the link drops and comes back between the two, the frame must not go
// out on the new link-up. The frame of the next link-up's audio, sent after
// the bridge's answer, must.
func TestTheCallMixQueuesAFrameOnlyOnTheLinkUpItChecked(t *testing.T) {
	bubble(t, func(t *testing.T) {
		m := startMemLink(t)
		clk := newFakeClock(botT0)
		l, _ := startTestLink(t, m, clk)
		up := func() *linkConn {
			c := m.pi.next(t)
			c.send(t, call.Control{Type: call.TypeHello, Hello: linkPiHello(call.BuildRelease, 1)})
			linkRecvHello(t, l)
			if err := l.Send(linkBridgeHello()); err != nil {
				t.Fatalf("Send(the bridge's hello): %v", err)
			}
			if got := c.nextControl(t); got.Type != call.TypeHello {
				t.Fatalf("the bridge's first message = %+v, want its hello", got)
			}
			return c
		}
		first := up()
		var second *linkConn
		link := &relinkOnHello{linkClient: l, relink: func() {
			first.close(websocket.CloseNormalClosure, "")
			clockWaitFor(t, func() bool { return !l.Up() }, "link-up 1 down")
			clk.BlockUntil(t, 1)
			clk.Advance(time.Second)
			second = up()
		}}
		mix := &callMix{link: link, clock: clk, log: newLogger(io.Discard, "bridge", slog.LevelDebug)}
		mix.gate.Store(&mixGate{nonce: "n", answered: 1, since: botT0})
		mix.take(mixChunk("n", 1, callMixSamples, clk.Now()))
		if second == nil || l.Generation() != 2 {
			t.Fatalf("the link did not come back during the call mix's send: generation %d", l.Generation())
		}

		mix.gate.Store(&mixGate{nonce: "n", answered: 2, since: clk.Now()})
		mix.take(mixChunk("n", 9, callMixSamples, clk.Now()))
		for {
			kind, data := second.next(t)
			if kind != websocket.BinaryMessage {
				continue
			}
			var f call.Frame
			if err := call.ParseFrame(data, &f); err != nil {
				t.Fatalf("the bridge sent a frame the Pi cannot read: %v", err)
			}
			if !mixSamples(&f, 9) {
				t.Fatalf("link-up 2's first frame holds %d…, the audio checked against link-up 1; want link-up 2's audio, all 9", f.PCM[0])
			}
			return
		}
	})
}

// runBridge's loop gives the call mix and the link their state at the end of
// every turn, many times a second in a call (each webhook, each result of a
// call beside it, each tick): a turn that changes nothing they read
// allocates nothing. The bridge here has a bot in the call, its gate open,
// and the release link client, which takes the bridge's hello.
func TestALoopTurnThatChangesNothingAllocatesNothingToPublish(t *testing.T) {
	h, _ := joinOneBot(t)
	h.inCall()
	h.b.link = newLinkClient(&settings{}, nil, h.clk, newLogger(io.Discard, "bridge", slog.LevelDebug))
	h.b.publish()
	if g := h.b.mix.gate.Load(); g == nil || g.nonce == "" {
		t.Fatalf("the call mix's gate = %+v, want it open for the bot in the call", g)
	}
	if h.b.helloPub == nil || h.b.helloPub.BotState != botInCall {
		t.Fatalf("the hello the link takes = %+v, want the bot in the call", h.b.helloPub)
	}
	if allocs := testing.AllocsPerRun(100, h.b.publish); allocs != 0 {
		t.Fatalf("a turn's publish allocates %v times, want 0", allocs)
	}
}

// mixChunk is one of Attendee's mixed audio messages from the bot of nonce:
// n samples, each v, received at at.
func mixChunk(nonce string, v int16, n int, at time.Time) *audioIn {
	pcm := make([]int16, n)
	for i := range pcm {
		pcm[i] = v
	}
	return &audioIn{Mixed: true, PCM: pcm, At: at, Nonce: nonce}
}

// mixFeed gives one audio message to the call mix, as callMix.run does.
func mixFeed(h *botHarness, a *audioIn) {
	h.t.Helper()
	h.b.mix.take(a)
}

// mixSamples tells whether every sample of f is v.
func mixSamples(f *call.Frame, v int16) bool {
	return !slices.ContainsFunc(f.PCM, func(s int16) bool { return s != v })
}

// The spec's table of streams: the call mix flows bridge to Pi in a call,
// after the chat check, in every state of the Pi. Attendee's mixed audio of
// the call's bot goes out in 20 ms frames of stream 1, 480 samples at
// 24 kHz, one sequence for the stream, each timed on the bridge's clock at
// the message that completed it. Nothing goes before the chat check passed,
// nothing of another bot or of a participant's own audio, and nothing after
// the bot's end.
func TestTheCallMixGoesToThePiOnlyAfterTheChatCheckInEveryState(t *testing.T) {
	h, id := joinOneBot(t)
	nonce := h.api.createdSettings()[0].Nonce
	t0 := h.clk.Now()
	mixFeed(h, mixChunk(nonce, 1, 480, t0)) // before the admission
	h.admit(id)
	mixFeed(h, mixChunk(nonce, 2, 480, t0)) // admitted, the check pending
	if f := h.link.sentFrames(); len(f) != 0 {
		t.Fatalf("frames before the chat check passed = %d, want 0", len(f))
	}
	h.chat(id, "bot-device", botTexts().Consent)
	if n := len(h.link.sentOf(call.TypeChatCheck)); n != 1 {
		t.Fatalf("chat_check messages = %d, want the passed one", n)
	}
	// Audio received before the pass, which the call mix takes only now, as
	// after a wait behind a busy loop.
	mixFeed(h, mixChunk(nonce, 2, 480, t0.Add(-time.Millisecond)))
	if f := h.link.sentFrames(); len(f) != 0 {
		t.Fatalf("frames of audio received before the chat check passed = %d, want 0", len(f))
	}

	for i, v := range []int16{3, 4, 5, 6} {
		mixFeed(h, mixChunk(nonce, v, 240, t0.Add(time.Duration(i+1)*10*time.Millisecond)))
	}
	frames := h.link.sentFrames()
	if len(frames) != 2 {
		t.Fatalf("frames from 40 ms of the call mix = %d, want 2", len(frames))
	}
	for i, want := range []struct {
		first, second int16
		at            time.Time
	}{{3, 4, t0.Add(20 * time.Millisecond)}, {5, 6, t0.Add(40 * time.Millisecond)}} {
		f := frames[i]
		if f.Stream != call.StreamCallMix || f.Index != 0 || f.Generation != 0 || f.Seq != uint32(i) || f.ClockUS != want.at.UnixMicro() || len(f.PCM) != 480 {
			t.Fatalf("frame %d = stream %d index %d generation %d seq %d clock %d with %d samples; want stream 1, 0, 0, seq %d, clock %d, 480 samples",
				i, f.Stream, f.Index, f.Generation, f.Seq, f.ClockUS, len(f.PCM), i, want.at.UnixMicro())
		}
		if first, second := (call.Frame{PCM: f.PCM[:240]}), (call.Frame{PCM: f.PCM[240:]}); !mixSamples(&first, want.first) || !mixSamples(&second, want.second) {
			t.Fatalf("frame %d holds %d…%d then %d…%d, want 240 samples of %d then 240 of %d",
				i, f.PCM[0], f.PCM[239], f.PCM[240], f.PCM[479], want.first, want.second)
		}
	}

	other := mixChunk("another-bots-nonce", 7, 480, t0)
	mixFeed(h, other)
	own := mixChunk(nonce, 7, 480, t0)
	own.Mixed, own.ParticipantID = false, "spaces/s/devices/7"
	mixFeed(h, own)
	if n := len(h.link.sentFrames()); n != 2 {
		t.Fatalf("frames after another bot's audio and a participant's own = %d, want still 2", n)
	}

	for i, st := range []call.State{
		{State: "listening", PauseSource: "office_control", HearsRoom: true},
		{State: "closed", PauseSource: "office_close"},
		{State: "recording", PauseSource: "none", HearsRoom: true},
	} {
		h.turn(func() {
			h.b.onLink(h.ctx, call.Message{Control: &call.Control{Type: call.TypeState, State: &st}})
		})
		mixFeed(h, mixChunk(nonce, 8, 480, t0.Add(time.Second)))
		frames = h.link.sentFrames()
		if f := frames[len(frames)-1]; len(frames) != 3+i || f.Seq != uint32(2+i) || !mixSamples(&f, 8) {
			t.Fatalf("in the Pi's state %s: %d frames, the last seq %d; want %d, seq %d, of the audio fed in that state",
				st.State, len(frames), f.Seq, 3+i, 2+i)
		}
	}

	h.end(id, "ended", botRecord(h.clk.Now(), "meeting_ended", "post_processing_completed")...)
	mixFeed(h, mixChunk(nonce, 9, 480, t0.Add(2*time.Second)))
	if n := len(h.link.sentFrames()); n != 5 {
		t.Fatalf("frames after the bot's end = %d, want still 5", n)
	}
}

// The spec, "Keepalive and a lost link", step 2, and c-bridge-drops: while
// the link is down the bridge sends the Pi nothing, not even a try the link
// refuses, though the call mix comes and a control falls due (a rate fault).
// At the next link-up the bridge's hello comes first, and nothing of the
// time down follows: no rate_fault, and no frame that holds audio from then.
func TestBridgeSendsNothingWhileTheLinkIsDown(t *testing.T) {
	h, id := joinOneBot(t)
	h.inCall()
	nonce := h.api.createdSettings()[0].Nonce
	mixFeed(h, mixChunk(nonce, 1, 480, h.clk.Now()))
	if n := len(h.link.sentFrames()); n != 1 {
		t.Fatalf("frames while the link is up = %d, want 1", n)
	}

	sent, frames := len(h.link.sent), len(h.link.sentFrames())
	h.linkDown()
	start := h.clk.Now()
	for i := 0; i <= 500; i++ { // 10 s at 22,050 a second, and one message more
		mixFeed(h, mixChunk(nonce, 7, 441, start.Add(time.Duration(i)*20*time.Millisecond)))
	}
	h.join(id, "p1", "Person One")
	h.advance(20 * time.Second)
	if !slices.ContainsFunc(h.logs.messages(t), func(m string) bool { return strings.HasPrefix(m, "RATE-FAULT") }) {
		t.Fatalf("no RATE-FAULT line, so no control fell due while the link was down: %q", h.logs.messages(t))
	}
	if n := h.link.refusedSends(); n != 0 {
		t.Fatalf("the bridge tried %d sends while the link was down, want none", n)
	}
	if len(h.link.sent) != sent || len(h.link.sentFrames()) != frames {
		t.Fatalf("while the link was down: controls %d → %d, frames %d → %d; want no change",
			sent, len(h.link.sent), frames, len(h.link.sentFrames()))
	}

	h.linkUp(botPiHello(botTexts()))
	after := h.link.sent[sent:]
	if len(after) == 0 || after[0].Type != call.TypeHello {
		t.Fatalf("the messages after the link-up = %+v, want the bridge's hello first", after)
	}
	for _, c := range after {
		if c.Type == call.TypeRateFault {
			t.Fatalf("the link-up carried the rate_fault from the time down: %+v", after)
		}
	}
	// Audio received while the link was down, which the call mix takes only
	// now, as after a wait behind a busy loop.
	mixFeed(h, mixChunk(nonce, 7, 480, start.Add(5*time.Second)))
	mixFeed(h, mixChunk(nonce, 9, 480, h.clk.Now()))
	newFrames := h.link.sentFrames()[frames:]
	if len(newFrames) != 1 || !mixSamples(&newFrames[0], 9) {
		t.Fatalf("frames after the link-up = %d, the first all 9 = %v; want one frame of the audio after the link-up alone",
			len(newFrames), len(newFrames) > 0 && mixSamples(&newFrames[0], 9))
	}
}

// The release wiring end to end: runBridge with the release link client to a
// fake Pi over TLS carries the call mix of its bot to the Pi after the chat
// check, as 20 ms frames of stream 1, and counts it for the rate count.
func TestTheBridgeCarriesTheCallMixToThePi(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := startLinkBridge(t, linkPiHello(call.BuildRelease, 1), botCalEvent("ev1", botT0.Add(2*time.Minute), botT0.Add(32*time.Minute)))
		clockWaitFor(t, func() bool { return len(r.api.createdSettings()) == 1 }, "the event's bot")
		nonce := r.api.createdSettings()[0].Nonce
		id := r.api.callsOf("CreateBot")[0].ID
		for range 10 {
			r.audio <- *mixChunk(nonce, 1, 240, botT0) // the call's, before its chat check
		}
		// The check passes a second later on the bridge's clock: audio of before
		// it stays off the link, also when the call mix takes it late.
		r.clk.BlockUntil(t, 1)
		r.clk.Advance(time.Second)
		passAt := r.clk.Now()

		r.api.setBot(id, "joined_recording", botEvent{Type: "joined_meeting", At: botT0})
		r.webhooks <- webhookEvent{Trigger: "bot.state_change", BotID: id, State: &stateChange{New: "joined_recording", EventType: "joined_meeting"}}
		echo := chatMessage{ID: "c1", SenderID: "bot-device", Text: botTexts().Consent, At: botT0}
		r.api.mu.Lock()
		r.api.chats[id] = append(r.api.chats[id], echo)
		r.api.mu.Unlock()
		r.webhooks <- webhookEvent{Trigger: "chat_messages.update", BotID: id, Chat: &echo}
		clockWaitFor(t, func() bool { return len(r.pi.controlsOf(t, call.TypeChatCheck)) == 1 }, "the chat check at the Pi")

		clockWaitFor(t, func() bool {
			r.audio <- *mixChunk(nonce, 2, 240, passAt)
			return len(r.pi.frames(t)) >= 4
		}, "four frames of the call mix at the Pi")
		frames := r.pi.frames(t)
		for i := range frames {
			f := &frames[i]
			if f.Stream != call.StreamCallMix || len(f.PCM) != 480 || f.Seq != frames[0].Seq+uint32(i) || f.ClockUS != passAt.UnixMicro() || !mixSamples(f, 2) {
				t.Fatalf("frame %d at the Pi = stream %d seq %d clock %d with %d samples, all 2: %v; want stream 1, seq %d, clock %d, 480 samples of the audio after the check",
					i, f.Stream, f.Seq, f.ClockUS, len(f.PCM), mixSamples(f, 2), frames[0].Seq+uint32(i), passAt.UnixMicro())
			}
		}

		// 11 s of the call's audio, continuous from the check's pass, gives the
		// rate count's first window. The messages above all came at one time, a
		// burst, so the window starts at the first that comes at the audio's pace.
		for i := range 1101 {
			r.audio <- *mixChunk(nonce, 2, 240, passAt.Add(time.Duration(i)*10*time.Millisecond))
		}
		clockWaitFor(t, func() bool { return strings.Contains(r.logs.String(), "RATE samples_per_second=") }, "the rate count's first window")
	})
}

// The spec, "Keepalive and a lost link": in a call after the chat check the
// call mix is the Pi's keepalive, which it counts down after 250 ms with no
// message. The loop waits up to 5 s on each chat post, leave or removal
// (loopCallLimit); the call mix must not wait on it. With the loop held 5 s
// on a consent post, Attendee's 10 ms messages still reach the Pi as a frame
// every 20 ms, and the rate count (R10) still counts every sample: 10 s at
// 24,000 a second reports 24,000, and no fault.
func TestTheCallMixDoesNotWaitOnALoopHeld5sByAChatPost(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newStatsRig(t)
		r.admit(nil)
		// No audio yet, so no rate window runs. 11 s after the admission's
		// consent notice, a join posts the next one at once.
		r.stepTo(r.clk.Now().Add(noticeWindow + time.Second))
		start := r.clk.Now()
		held, released := make(chan moment, 1), make(chan moment, 1)
		hold := func(ctx context.Context) {
			held <- momentNow()
			<-ctx.Done()
			released <- momentNow()
		}
		r.api.fail(func(a *fakeAttendee) { a.chatHold = hold })
		r.participant("spaces/s/devices/p1", "Person One")
		heldAt := clockRecv(t, held, clockWaitLimit, "the join's consent notice")

		// 10 s and one message of the call mix, timed on the bridge's clock from
		// start, a message every 10 ms; the first 5 s of it while the loop waits.
		const messages = 1001
		for i := range messages {
			time.Sleep(time.Until(heldAt.at.Add(time.Duration(i) * 10 * time.Millisecond)))
			r.audio <- *mixChunk(r.nonce, 1, callMixSamples/2, start.Add(time.Duration(i)*10*time.Millisecond))
		}
		releasedAt := clockRecv(t, released, clockWaitLimit, "the held consent post to end with its 5 s")
		r.sync()

		// Each frame that came while the loop waited, between the hold's two ends.
		times := []moment{heldAt}
		var mix []liveEntry
		for _, at := range r.side.mixTimes() {
			mix = append(mix, liveEntry{moment: at})
			if at.at.After(heldAt.at) && at.at.Before(releasedAt.at) {
				times = append(times, at)
			}
		}
		times = append(times, releasedAt)
		var gap time.Duration
		for i := 1; i < len(times); i++ {
			gap = max(gap, times[i].after(t, times[i-1], 250*time.Millisecond))
		}
		judgeMix(t, mix, func(mix []liveEntry) string {
			if n, _ := framesIn(mix, heldAt.at, releasedAt.at.Add(-1)); gap >= 250*time.Millisecond || n < 200 {
				return fmt.Sprintf("while the loop waited %v on a chat post, the Pi got %d frames of the call mix, the longest gap %v; want one every 20 ms, no gap of 250 ms",
					releasedAt.at.Sub(heldAt.at), n, gap)
			}
			return ""
		})

		// The send of the last message returns once it is in the audio queue;
		// the call mix counts it, which closes the window, a moment later.
		rateLinesOf := func() []string {
			var out []string
			for _, m := range r.logs.messages(t) {
				if strings.HasPrefix(m, "RATE") {
					out = append(out, m)
				}
			}
			return out
		}
		clockWaitFor(t, func() bool { return len(rateLinesOf()) > 0 }, "the window's RATE line")
		r.stepTo(r.clk.Now().Add(tickEvery))
		rates := rateLinesOf()
		if want := []string{"RATE samples_per_second=24000"}; !slices.Equal(rates, want) {
			t.Fatalf("rate lines = %q, want %q: every sample counted, though the loop waited", rates, want)
		}

		// The same while the loop waits once more, on the notice of another join. As
		// above, a fifth of the frames may be lost.
		r.api.fail(func(a *fakeAttendee) { a.chatHold = nil })
		r.stepTo(r.clk.Now().Add(noticeWindow + time.Second))
		r.api.fail(func(a *fakeAttendee) { a.chatHold = hold })
		r.participant("spaces/s/devices/p2", "Person Two")
		clockRecv(t, held, clockWaitLimit, "the second join's consent notice")
		next := r.clk.Now()
		hurried(t, "Attendee's audio", mixHurried*mixBeat*5/4, r.relay, func() int { return r.side.framesOf(call.StreamCallMix) }, func() {
			giveFrame(r.audio, r.nonce, next)
			next = next.Add(mixBeat)
		})
		if len(released) > 0 {
			t.Fatal("the second hold ended before its frames came: the test cannot show them during it")
		}
		clockRecv(t, released, clockWaitLimit, "the second held post to end")
	})
}

// selfAnsweredLink is the tests' fake link, which answered its open link-up
// itself with hello at upAt (helloAnswerer).
type selfAnsweredLink struct {
	*fakeLink
	hello call.Hello
	upAt  time.Time
}

func (l *selfAnsweredLink) answerWith(*call.Hello) {}

func (l *selfAnsweredLink) answeredWith(gen uint64) (call.Hello, time.Time, bool) {
	return l.hello, l.upAt, gen == l.Generation()
}

// On a link-up the link answered itself, which the loop has not answered
// yet, the call mix sends only when the link's hello told the Pi the bot is
// in the call: a hello that said admitted, from the loop's turn before the
// chat check's pass, leaves the Pi without the call live, and the loop's own
// answer brings the call message first.
func TestTheCallMixGoesOnALinkUpTheLinkAnsweredOnlyWithTheCallInCall(t *testing.T) {
	for _, c := range []struct {
		state string
		sent  int
	}{{botInCall, 1}, {botAdmitted, 0}} {
		t.Run(c.state, func(t *testing.T) {
			clk := newFakeClock(botT0)
			fl := newFakeLink()
			fl.set(true, linkPiHello(call.BuildRelease, 1))
			fl.set(true, linkPiHello(call.BuildRelease, 1)) // link-up 2, which the loop has not answered
			link := &selfAnsweredLink{fakeLink: fl, hello: call.Hello{BotState: c.state}, upAt: botT0}
			m := &callMix{link: link, clock: clk, log: newLogger(io.Discard, "bridge", slog.LevelDebug)}
			m.gate.Store(&mixGate{nonce: "n", answered: 1, since: botT0.Add(-time.Minute)})
			m.take(mixChunk("n", 1, callMixSamples, botT0.Add(time.Millisecond)))
			if got := len(fl.sentFrames()); got != c.sent {
				t.Fatalf("frames on link-up 2, which the link answered with %s = %d, want %d", c.state, got, c.sent)
			}
		})
	}
}

// The call mix's silence frames are not Attendee's audio: the rate count
// counts none of their samples, and they do not hide a gap in Attendee's
// audio from it. Attendee sends 1 s, then nothing for 9.5 s while the beat
// sends silence, then 11 s: the window that held the gap gives no verdict,
// and the window from the audio after it reads 24,000.
func TestSilenceFramesAreNotAttendeesAudioToTheRateCount(t *testing.T) {
	h, _ := joinOneBot(t)
	h.inCall()
	t0 := h.clk.Now()
	feed := func(from time.Time, d time.Duration) {
		for at := from; at.Before(from.Add(d)); at = at.Add(20 * time.Millisecond) {
			h.b.mix.take(rateMixed(h, callMixSamples, at))
		}
	}
	feed(t0, time.Second)
	h.clk.Advance(time.Second)
	for range 475 { // 9.5 s of beats
		h.clk.Advance(20 * time.Millisecond)
		h.b.mix.beat()
	}
	silent := 0
	for _, f := range h.link.sentFrames() {
		if mixSamples(&f, 0) {
			silent++
		}
	}
	if silent < 470 {
		t.Fatalf("silence frames in Attendee's 9.5 s gap = %d, want one each beat after the first 60 ms", silent)
	}
	feed(t0.Add(10500*time.Millisecond), 11*time.Second)
	if got, want := rateLines(h, t), []string{"RATE samples_per_second=24000"}; !slices.Equal(got, want) {
		t.Fatalf("rate lines = %q, want %q: the window from the audio after the gap alone", got, want)
	}
}

// A ticker drops the ticks a busy receiver does not take, so the call mix's
// goroutine can miss beats on a loaded host. Once quiet, a late beat makes up
// the frames the missed beats owed, up to 100 ms of them, so the Pi still
// gets 20 ms of audio for each 20 ms; after a longer stall the beat starts
// again from now, as a burst would only add delay at the Pi.
func TestTheBeatMakesUpTheBeatsItMissed(t *testing.T) {
	h, _ := joinOneBot(t)
	h.inCall()
	t0 := h.clk.Now()
	for at := t0; at.Before(t0.Add(time.Second)); at = at.Add(20 * time.Millisecond) {
		h.b.mix.take(rateMixed(h, callMixSamples, at))
	}
	silent := func() int {
		n := 0
		for _, f := range h.link.sentFrames() {
			if mixSamples(&f, 0) {
				n++
			}
		}
		return n
	}
	for _, step := range []struct {
		after time.Duration
		sent  int
	}{
		{time.Second, 1},            // Attendee's audio stopped long ago: quiet from now
		{20 * time.Millisecond, 1},  // the next beat on time
		{100 * time.Millisecond, 5}, // four beats missed: this one makes them up
		{140 * time.Millisecond, 1}, // six missed, more than it makes up: no burst, the beat starts again
		{300 * time.Millisecond, 1}, // the same for a longer stall
		{20 * time.Millisecond, 1},  // on time again
	} {
		before := silent()
		h.clk.Advance(step.after)
		h.b.mix.beat()
		if got := silent() - before; got != step.sent {
			t.Fatalf("silence frames from a beat %v after the last = %d, want %d", step.after, got, step.sent)
		}
	}
}
