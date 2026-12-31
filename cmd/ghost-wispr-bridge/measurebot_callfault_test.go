//go:build callfault

package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/memnet"
)

// measureSend is one send of the measuring bot's output: the clock's time
// when it began, the time by which it had to end, and its samples.
type measureSend struct {
	at, by time.Time
	pcm    []int16
}

// measureOutput is the measuring bot's audio socket as the measuring bot
// uses it: the nonces registered and retired, and every send. A send that
// begins at or after its deadline fails at once, sends nothing and is
// counted late, as the socket's write fails (audioSocket.SendBotOutput): the
// bot checks the clock before it sends, but the test's clock can move between
// that check and the send. From blockFrom on (zero: never), each send waits
// until the clock reaches its deadline and then fails, as a write to a bot
// that reads nothing does; entered closes at the first such send. A send
// whose deadline the test's clock never reaches gives up after
// clockWaitLimit, so a row that fails ends instead of holding
// the package until its timeout.
type measureOutput struct {
	clk       *fakeClock
	blockFrom time.Time
	entered   chan struct{}

	mu         sync.Mutex
	registered []string
	retired    []string
	sends      []measureSend
	late       int
	enterOnce  sync.Once
}

func newMeasureOutput(clk *fakeClock) *measureOutput {
	return &measureOutput{clk: clk, entered: make(chan struct{})}
}

func (o *measureOutput) Register(nonce string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.registered = append(o.registered, nonce)
}

func (o *measureOutput) Retire(nonce string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.retired = append(o.retired, nonce)
}

var errMeasureWriteDeadline = errors.New("write bot output: deadline passed")

func (o *measureOutput) SendBotOutput(pcm []int16, by time.Time) error {
	at := o.clk.Now()
	if !at.Before(by) {
		o.mu.Lock()
		o.late++
		o.mu.Unlock()
		return errMeasureWriteDeadline
	}
	o.mu.Lock()
	o.sends = append(o.sends, measureSend{at: at, by: by, pcm: slices.Clone(pcm)})
	o.mu.Unlock()
	if o.blockFrom.IsZero() || at.Before(o.blockFrom) {
		return nil
	}
	o.enterOnce.Do(func() { close(o.entered) })
	select {
	case <-o.clk.Until(by):
	case <-time.After(clockWaitLimit):
	}
	return errMeasureWriteDeadline
}

// got gives every send so far.
func (o *measureOutput) got() []measureSend {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.sends)
}

// lateSends counts the sends so far that began at or after their deadline.
func (o *measureOutput) lateSends() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.late
}

// measureSlot gives slot k of the measuring bot's output in the test's own
// model: 2,400 samples a slot of 100 ms from the play's start, the mix in a
// loop, with spoken put in at the start of each slot of lines, which shifts
// the mix after it. Every slot takes its samples whether it is sent or not.
func measureSlot(mix, spoken []int16, lines []int, k int) []int16 {
	out := make([]int16, 0, 2400)
	before := 0
	for _, s := range lines {
		if s < k {
			before++
		}
	}
	if slices.Contains(lines, k) {
		out = append(out, spoken...)
	}
	for m := k*2400 - before*len(spoken); len(out) < 2400; m++ {
		out = append(out, mix[m%len(mix)])
	}
	return out
}

// measureCheckSends fails the test unless every send of out kept the clock,
// from the play's start from to the end time end: each in its own 100 ms
// slot, begun before the slot's end and bounded by it or by the end time,
// whichever is sooner; none at or after the end time; at most one in a slot.
// With mix, each send's samples are its slot's in measureSlot's model. It
// gives the sends by slot.
func measureCheckSends(t *testing.T, sends []measureSend, from, end time.Time, mix, spoken []int16, lines []int) map[int]measureSend {
	t.Helper()
	bySlot := map[int]measureSend{}
	for _, s := range sends {
		k := int(s.at.Sub(from) / measureChunk)
		slotEnd := from.Add(time.Duration(k+1) * measureChunk)
		if slotEnd.After(end) {
			slotEnd = end
		}
		if s.at.Before(from) || !s.at.Before(end) {
			t.Fatalf("a send at %v, outside the play from %v to the end time %v", s.at, from, end)
		}
		if !s.by.Equal(slotEnd) {
			t.Fatalf("the send at %v (slot %d) must end by %v, want %v: its slot's end or the end time, whichever is sooner", s.at, k, s.by, slotEnd)
		}
		if _, ok := bySlot[k]; ok {
			t.Fatalf("two sends in slot %d (%v): a burst", k, from.Add(time.Duration(k)*measureChunk))
		}
		bySlot[k] = s
		if mix != nil && !slices.Equal(s.pcm, measureSlot(mix, spoken, lines, k)) {
			t.Fatalf("the send at %v holds other samples than slot %d's", s.at, k)
		}
	}
	return bySlot
}

// measureMix reads the committed mix.wav as its header says, with no code of
// the bridge: 24 kHz mono PCM16 (`ffprobe` of the file), a 44-byte header
// whose data chunk holds 2 minutes, 5,760,000 bytes.
func measureMix(t *testing.T) []int16 {
	t.Helper()
	b, err := os.ReadFile("mix.wav")
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != 44+5_760_000 || string(b[0:4]) != "RIFF" || string(b[8:16]) != "WAVEfmt " ||
		binary.LittleEndian.Uint16(b[20:]) != 1 || binary.LittleEndian.Uint16(b[22:]) != 1 ||
		binary.LittleEndian.Uint32(b[24:]) != 24000 || binary.LittleEndian.Uint16(b[34:]) != 16 ||
		string(b[36:40]) != "data" || binary.LittleEndian.Uint32(b[40:]) != 5_760_000 {
		t.Fatalf("mix.wav is not 2 minutes of 24 kHz mono PCM16 behind a 44-byte header (%d bytes)", len(b))
	}
	pcm := make([]int16, 2_880_000)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(b[44+2*i:]))
	}
	return pcm
}

// measureHeld is Attendee whose answer to one call waits until the test
// frees it, as a slow answer does: the first chat call of line, or the read
// of the bot readOf after readSkip earlier reads of it. entered closes when
// that call begins. With withCtx, the held call also ends when its context
// ends, as an HTTP call does, and closes ended.
type measureHeld struct {
	*fakeAttendee
	line, readOf            string
	readSkip                int
	withCtx                 bool
	entered, release, ended chan struct{}
	holdOnce, freeOnce      sync.Once

	mu    sync.Mutex
	reads int
}

// newMeasureHeld holds the first chat call of line; with line "", the read
// of readOf after readSkip earlier reads.
func newMeasureHeld(t *testing.T, a *fakeAttendee, line, readOf string, readSkip int, withCtx bool) *measureHeld {
	h := &measureHeld{fakeAttendee: a, line: line, readOf: readOf, readSkip: readSkip, withCtx: withCtx,
		entered: make(chan struct{}), release: make(chan struct{}), ended: make(chan struct{})}
	t.Cleanup(h.free)
	return h
}

// hold waits for the test or, with withCtx, for ctx; false when ctx ended
// first.
func (a *measureHeld) hold(ctx context.Context) bool {
	held := false
	a.holdOnce.Do(func() { held = true })
	if !held {
		return true
	}
	close(a.entered)
	if !a.withCtx {
		<-a.release
		return true
	}
	select {
	case <-a.release:
		return true
	case <-ctx.Done():
		close(a.ended)
		return false
	}
}

func (a *measureHeld) Chat(ctx context.Context, botID, text string) error {
	if a.line != "" && text == a.line && !a.hold(ctx) {
		return ctx.Err()
	}
	return a.fakeAttendee.Chat(ctx, botID, text)
}

func (a *measureHeld) Bot(ctx context.Context, botID string) (bot, error) {
	if a.readOf != "" && botID == a.readOf {
		a.mu.Lock()
		a.reads++
		this := a.reads
		a.mu.Unlock()
		if this == a.readSkip+1 && !a.hold(ctx) {
			return bot{}, ctx.Err()
		}
	}
	return a.fakeAttendee.Bot(ctx, botID)
}

// free lets the held call have its answer.
func (a *measureHeld) free() { a.freeOnce.Do(func() { close(a.release) }) }

// waitEntered waits for the held call to begin.
func (a *measureHeld) waitEntered(t *testing.T, what string) {
	t.Helper()
	clockRecv(t, a.entered, clockWaitLimit, "%s", what)
}

// measureWaitLine waits for the measuring bot's n-th MEASURE-BOT-LINE line,
// which it writes once its spoken sentinel is handed to its audio.
func measureWaitLine(t *testing.T, h *botHarness, botID string, n int) {
	t.Helper()
	prefix := "MEASURE-BOT-LINE bot=" + botID + " n=" + strconv.Itoa(n) + " "
	clockWaitFor(t, func() bool {
		return slices.ContainsFunc(h.logs.messages(t), func(m string) bool { return strings.HasPrefix(m, prefix) })
	}, "the measuring bot's line %d", n)
}

// TestTheMeasuringBotPlaysTheMixAndTypesTheSentinel holds the callfault
// build's fault measure_bot (plan T3.34; spec v16, "The bridge's faults"): 30
// s after the bot's chat check passes, the bridge makes a second bot of the
// same Meet link with the same google_meet_settings, its own socket secret on
// its own socket, that takes only the call's mix; once it joins, the bridge
// sends mix.wav as its bot output in a loop at real time, a slot of 100 ms
// each, never two in a slot and none late, and 60 s after its join and every
// 10 minutes after, it types the run spec's sentinel words as one chat line
// and then, from the first slot after the chat call's answer, plays
// sentinel_audio, decoded from μ-law and resampled to 24 kHz, in place of the
// mix for its length. A chat call that waits 1 s for its answer holds no
// chunk back: the output keeps one chunk each 100 ms. It runs no chat check,
// no link and no command for that bot, and makes it leave at the end time,
// then deletes its data. A measuring bot that an earlier process of the run
// left in the call leaves at the start. The release build embeds no mix.wav.
// The clock moves a second at a time except where the test steps it by 100
// ms, so the bot drops the slots it was late for. Controls: a measuring bot
// that sends no chat line, one whose chat call holds its audio, and one that
// plays the spoken sentinel before its chat call's answer each fail this
// test.
func TestTheMeasuringBotPlaysTheMixAndTypesTheSentinel(t *testing.T) {
	mix := measureMix(t)
	const line = "quokka-7731 marmot-2204"
	// μ-law 0x80, 0xFF, 0x00 are 32124, 0 and -32124 (G.711); at 24 kHz each
	// sample is followed by two steps toward the next one, and the last is
	// held.
	spoken := []int16{32124, 21416, 10708, 0, -10708, -21416, -32124, -32124, -32124}

	start := botT0
	end := start.Add(15 * time.Minute)
	spec := faultSpec(end, "measure_bot")
	spec["upkeep"] = map[string]any{"sentinel": []string{"quokka-7731", "marmot-2204"}, "skip_delete": false}
	spec["sentinel_audio"] = base64.StdEncoding.EncodeToString([]byte{0x80, 0xFF, 0x00})
	spec["meet_url"] = botMeetURL

	source, err := os.Getwd() // faultWriteSpec leaves it
	if err != nil {
		t.Fatal(err)
	}
	h := newBotHarness(t)
	held := newMeasureHeld(t, h.api, line, "", 0, false)
	h.attendee = held
	h.api.bots = append(h.api.bots, &bot{ID: "bot_old", State: "joined_recording", Nonce: "old-nonce", Measuring: true,
		Events: []botEvent{{Type: "join_requested", At: start.Add(-time.Hour)}}})
	out := newMeasureOutput(h.clk)
	s := botSettingsForTest()
	s.RunSpecFile = faultWriteSpec(t, spec)
	d := h.deps()
	d.Measure = out
	if stop, err := applyRunSpec(h.ctx, &s, &d, faultEnv{exit: func(int) { t.Error("the bridge exited") }}); stop || err != nil {
		t.Fatalf("applyRunSpec = stop %v, err %v; want false, nil; log %q", stop, err, h.logs.messages(t))
	}
	h.b = newBridge(&s, &d)
	h.b.start(h.ctx)
	h.settle()

	clockWaitFor(t, func() bool {
		left := h.api.callsOf("Leave")
		return len(left) == 1 && left[0].ID == "bot_old"
	}, "the leave of the measuring bot an earlier process left")

	h.linkUp(botPiHello(botTexts()))
	measured := h.inCall()
	passed := h.clk.Now()
	clockWaitFor(t, func() bool { next, ok := h.clk.Next(); return ok && next.Equal(passed.Add(30*time.Second)) }, "the measuring bot's wait of 30 s")
	h.advance(29 * time.Second)
	if n := len(h.api.createdSettings()); n != 1 {
		t.Fatalf("%d bots made 29 s after the chat check, want only the measured one", n)
	}
	h.advance(time.Second)
	clockWaitFor(t, func() bool { return len(h.api.createdSettings()) == 2 }, "the measuring bot 30 s after the chat check")
	created := h.api.callsOf("CreateBot")
	measuring := created[1].ID
	if !created[1].At.Equal(passed.Add(30 * time.Second)) {
		t.Fatalf("the measuring bot was made at %v, want 30 s after the chat check at %v", created[1].At, passed)
	}

	t.Run("the measuring bot is a second bot of the same call on its own socket", func(t *testing.T) {
		settings := h.api.createdSettings()
		first, second := settings[0], settings[1]
		if second.MeetingURL != first.MeetingURL || second.MeetingURL != botMeetURL {
			t.Fatalf("the measuring bot's Meet link = %q, want the measured bot's %q", second.MeetingURL, first.MeetingURL)
		}
		if !first.UseLogin || second.UseLogin != first.UseLogin {
			t.Fatalf("use_login: measured %v, measuring %v; want both the run spec's default, true", first.UseLogin, second.UseLogin)
		}
		if !second.Measuring || first.Measuring || second.EventID != "" || second.WebhookURL != "" {
			t.Fatalf("the measuring bot = %+v, want one marked measuring, with no event and no webhook", second)
		}
		if second.Nonce == "" || second.Nonce == first.Nonce {
			t.Fatalf("the measuring bot's nonce %q, want its own beside %q", second.Nonce, first.Nonce)
		}
		mac := hmac.New(sha256.New, s.BridgeKey)
		mac.Write([]byte(second.Nonce))
		if want := "wss://localhost:9443/attendee/measure/" + hex.EncodeToString(mac.Sum(nil)); second.SocketURL != want {
			t.Fatalf("the measuring bot's socket = %q, want %q", second.SocketURL, want)
		}
		out.mu.Lock()
		registered := slices.Clone(out.registered)
		out.mu.Unlock()
		if !slices.Equal(registered, []string{second.Nonce}) {
			t.Fatalf("the measuring socket took %q, want the measuring bot's nonce alone", registered)
		}
		if current, _ := h.sockets.taken(); current != first.Nonce {
			t.Fatalf("the call's socket takes %q, want the measured bot's %q", current, first.Nonce)
		}
		if h.b.bot == nil || h.b.bot.id != measured || len(h.b.others) != 0 {
			t.Fatalf("the bridge holds %+v and %v, want the measured bot alone", h.b.bot, h.b.others)
		}
	})

	// The measuring bot joins 3 s after its creation; the bridge sees it at
	// its read 5 s after the creation, and its audio runs from that read's
	// return.
	h.advance(3 * time.Second)
	joined := h.clk.Now()
	h.api.setBot(measuring, "joined_not_recording", botEvent{Type: "joined_meeting", At: joined})
	h.advance(2 * time.Second)
	clockWaitFor(t, func() bool {
		return slices.ContainsFunc(h.logs.messages(t), func(m string) bool { return strings.HasPrefix(m, "MEASURE-BOT-JOINED bot="+measuring+" ") })
	}, "the measuring bot's join")
	playFrom := h.clk.Now()
	slotOf := func(at time.Time) int { return int(at.Sub(playFrom) / measureChunk) }
	sentIn := func(k int) bool {
		return slices.ContainsFunc(out.got(), func(s measureSend) bool { return slotOf(s.at) == k })
	}
	clockWaitFor(t, func() bool { return sentIn(0) }, "the first chunk at the join read's return")
	firstLine := joined.Add(60 * time.Second)

	chatsTo := func() []botCall {
		var out []botCall
		for _, c := range h.api.callsOf("Chat") {
			if c.ID == measuring {
				out = append(out, c)
			}
		}
		return out
	}
	h.advanceTo(firstLine.Add(-time.Second))
	if n := len(chatsTo()); n != 0 {
		t.Fatalf("%d chat lines of the measuring bot before 60 s after its join", n)
	}
	// The first line's chat call gets its answer 1 s later on the clock. The
	// mix plays on through it, one chunk in each 100 ms.
	h.advanceTo(firstLine)
	held.waitEntered(t, "the measuring bot's chat line 60 s after its join")
	for range 10 {
		h.clk.Advance(100 * time.Millisecond)
		k := slotOf(h.clk.Now())
		clockWaitFor(t, func() bool { return sentIn(k) },
			"the chunk of slot %d, %v after the line's chat call began, before its answer", k, h.clk.Now().Sub(firstLine))
	}
	answered := h.clk.Now()
	held.free()
	measureWaitLine(t, h, measuring, 1)
	h.clk.Advance(100 * time.Millisecond)
	first := slotOf(answered.Add(100 * time.Millisecond)) // the first slot after the answer
	clockWaitFor(t, func() bool { return sentIn(first) }, "the first chunk after the chat call's answer")
	h.clk.Advance(900 * time.Millisecond) // back on whole seconds, where the second line and the end time fall

	t.Run("60 s after its join it types the sentinel, then plays it from the first slot after the chat call's answer", func(t *testing.T) {
		lines := chatsTo()
		if len(lines) != 1 || lines[0].Text != line {
			t.Fatalf("the measuring bot's chat lines = %+v, want the one line %q", lines, line)
		}
		bySlot := measureCheckSends(t, out.got(), playFrom, end, mix, spoken, []int{first})
		if got := bySlot[first].pcm[:len(spoken)]; !slices.Equal(got, spoken) {
			t.Fatalf("slot %d begins %v, want the spoken sentinel %v", first, got, spoken)
		}
		if got := bySlot[first-1].pcm; !slices.Equal(got, mix[(first-1)*2400:first*2400]) {
			t.Fatal("the slot of the answer holds other samples than the mix's")
		}
	})

	// The mix plays its 2 minutes and starts again.
	h.advanceTo(playFrom.Add(126 * time.Second))
	looped := slotOf(h.clk.Now())
	clockWaitFor(t, func() bool { return sentIn(looped) }, "the chunk of slot %d, in the mix's second loop", looped)
	t.Run("the mix plays in a loop, a slot of 100 ms each, never two in one", func(t *testing.T) {
		bySlot := measureCheckSends(t, out.got(), playFrom, end, mix, spoken, []int{first})
		if looped*2400 < len(mix)+len(spoken) {
			t.Fatalf("slot %d is not past the mix's first loop", looped)
		}
		if got := bySlot[looped].pcm[0]; got != mix[(looped*2400-len(spoken))%len(mix)] {
			t.Fatalf("slot %d begins %d, want the looped mix's sample", looped, got)
		}
	})

	secondLine := firstLine.Add(10 * time.Minute)
	h.advanceTo(secondLine)
	measureWaitLine(t, h, measuring, 2)
	h.clk.Advance(100 * time.Millisecond)
	second := slotOf(secondLine.Add(100 * time.Millisecond))
	clockWaitFor(t, func() bool { return sentIn(second) }, "the first chunk after the second line's answer")
	t.Run("every 10 minutes after, it types and plays the sentinel again", func(t *testing.T) {
		lines := chatsTo()
		if len(lines) != 2 || lines[1].Text != line || !lines[1].At.Equal(secondLine) {
			t.Fatalf("the measuring bot's chat lines = %+v, want a second %q at %v", lines, line, secondLine)
		}
		bySlot := measureCheckSends(t, out.got(), playFrom, end, mix, spoken, []int{first, second})
		if got := bySlot[second].pcm[:len(spoken)]; !slices.Equal(got, spoken) {
			t.Fatalf("slot %d begins %v, want the spoken sentinel %v", second, got, spoken)
		}
	})

	h.advanceTo(end.Add(time.Second))
	var left time.Time
	clockWaitFor(t, func() bool {
		for _, c := range h.api.callsOf("Leave") {
			if c.ID == measuring {
				left = c.At
				return true
			}
		}
		return false
	}, "the measuring bot's leave at the end time")
	// Once its leave returns, the bot reads the clock, at a time from the
	// leave's to now, and reads its record measurePoll later
	// (deleteWhenEnded). The clock must not move until that wait is on it: a
	// wait set after the clock moved is for a time the test never reaches.
	clockWaitFor(t, func() bool { return h.clk.WaitsBetween(left.Add(measurePoll), h.clk.Now().Add(measurePoll)) },
		"the measuring bot's read %v after its leave", measurePoll)
	h.api.setBot(measuring, "ended", botEvent{Type: "bot_left_meeting", At: h.clk.Now()})
	h.advance(5 * time.Second)
	clockWaitFor(t, func() bool {
		for _, c := range h.api.callsOf("DeleteData") {
			if c.ID == measuring {
				return true
			}
		}
		return false
	}, "delete_data of the measuring bot after its end")

	t.Run("it leaves at the end time, its data is deleted, and it got no chat check, link or command", func(t *testing.T) {
		var ops []string
		for _, c := range h.api.allCalls() {
			if c.ID != measuring {
				continue
			}
			if c.Op == "Leave" && c.At.Before(end) {
				t.Fatalf("the measuring bot was asked to leave at %v, before the end time %v", c.At, end)
			}
			ops = append(ops, c.Op)
		}
		for _, op := range ops {
			if !slices.Contains([]string{"CreateBot", "Bot", "Chat", "Leave", "DeleteData"}, op) {
				t.Fatalf("the bridge called %s for the measuring bot (calls %q): it runs no chat check and no command for it", op, ops)
			}
		}
		if n := len(chatsTo()); n != 2 {
			t.Fatalf("%d chat lines of the measuring bot, want the two sentinel lines alone", n)
		}
		out.mu.Lock()
		retired := slices.Clone(out.retired)
		out.mu.Unlock()
		if !slices.Equal(retired, []string{h.api.createdSettings()[1].Nonce}) {
			t.Fatalf("the measuring socket retired %q, want the measuring bot's nonce at its end", retired)
		}
		sends := out.got()
		measureCheckSends(t, sends, playFrom, end, mix, spoken, []int{first, second})
		var sent, unsent, dropped int
		output := "MEASURE-BOT-OUTPUT bot=" + measuring + " "
		for _, m := range h.logs.messages(t) {
			if strings.HasPrefix(m, output) {
				if _, err := fmt.Sscanf(m[len(output):], "chunks_sent=%d chunks_unsent=%d chunks_dropped=%d", &sent, &unsent, &dropped); err != nil {
					t.Fatalf("%q: %v", m, err)
				}
			}
		}
		// The clock moved a second at a time for most of the call: the bot
		// was late for nine slots in ten, and dropped them. A send the clock
		// overtook between the bot's check and the send failed, as a write
		// past its deadline does, and counts as unsent.
		late := out.lateSends()
		if slots := int(end.Sub(playFrom) / measureChunk); sent != len(sends) || unsent != late || dropped == 0 || sent+unsent+dropped > slots {
			t.Fatalf("the output line counts %d sent, %d unsent and %d dropped; want the %d sends, the %d begun past their deadline unsent, and drops, all within the %d slots", sent, unsent, dropped, len(sends), late, slots)
		}
		for _, raw := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatalf("a line is not JSON: %s", raw)
			}
			if err := loglineMark(m, "bridge"); err != nil {
				t.Fatalf("an unmarked line %s: %v", raw, err)
			}
			if strings.Contains(raw, "quokka-7731") || strings.Contains(raw, "marmot-2204") {
				t.Fatalf("a line holds the sentinel's words: %s", raw)
			}
		}
	})

	t.Run("the release build embeds no mix.wav", func(t *testing.T) {
		for _, tc := range []struct{ tags, want string }{
			{"callfault", "[mix.wav]"}, // control: go list sees the callfault build's embed
			{"", "[]"},
		} {
			list := exec.Command("go", "list", "-tags", tc.tags, "-f", "{{.EmbedFiles}}", ".")
			list.Dir = source
			got, err := list.Output()
			if err != nil {
				t.Fatalf("go list -tags %q: %v", tc.tags, err)
			}
			if strings.TrimSpace(string(got)) != tc.want {
				t.Fatalf("go list -tags %q -f {{.EmbedFiles}} = %q, want %q", tc.tags, got, tc.want)
			}
		}
	})
}

// measureUnit is a measuring bot whose call ends at end, on clk, with
// Attendee as api and its audio on out, logging to logs. Its mix is a second
// of a ramp.
func measureUnit(api attendeeAPI, out botOutput, clk *fakeClock, end time.Time, logs *botLogs) *measureBot {
	mix := make([]int16, botMixedRate)
	for i := range mix {
		mix[i] = int16(i)
	}
	return &measureBot{
		api: api, clock: clk, log: newLogger(logs, "bridge", slog.LevelDebug), out: out,
		line: "quokka-7731", spoken: []int16{1, 2, 3}, mix: mix, leaveAt: end, chunk: make([]int16, measureChunkSamples),
	}
}

// measureRun runs do on a goroutine of its own until the test ends, when it
// ends do's context and waits for it.
func measureRun(t *testing.T, do func(ctx context.Context)) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		do(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// measureSpy is an output that keeps each send's deadline and closes
// entered when its first send begins.
type measureSpy struct {
	botOutput
	once    sync.Once
	entered chan struct{}

	mu sync.Mutex
	by []time.Time
}

func (s *measureSpy) SendBotOutput(pcm []int16, by time.Time) error {
	s.mu.Lock()
	s.by = append(s.by, by)
	s.mu.Unlock()
	s.once.Do(func() { close(s.entered) })
	return s.botOutput.SendBotOutput(pcm, by)
}

// deadlines gives the deadline of each send so far.
func (s *measureSpy) deadlines() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.by)
}

// measurePipeBot connects to sock, at path, a bot that reads nothing, over
// an in-memory connection (memnet), which holds each write until its other
// end reads.
func measurePipeBot(t *testing.T, sock *audioSocket, path string) {
	t.Helper()
	ln := memnet.Listen()
	srv := &http.Server{Handler: sock, ReadHeaderTimeout: clockWaitLimit}
	go func() { _ = srv.Serve(ln) }()
	d := websocket.Dialer{NetDialContext: ln.Dial, HandshakeTimeout: clockWaitLimit}
	conn, resp, err := d.Dial("ws://measure.test"+path, nil)
	if err != nil {
		t.Fatalf("connect the bot that reads nothing: %v", err)
	}
	_ = resp.Body.Close()
	t.Cleanup(func() {
		_ = conn.Close()
		_ = srv.Close()
	})
}

// measureOutputLine gives the counts of the bot's MEASURE-BOT-OUTPUT line.
func measureOutputLine(t *testing.T, logs *botLogs, id string) (sent, unsent, dropped int) {
	t.Helper()
	prefix := "MEASURE-BOT-OUTPUT bot=" + id + " "
	for _, m := range logs.messages(t) {
		if rest, ok := strings.CutPrefix(m, prefix); ok {
			if _, err := fmt.Sscanf(rest, "chunks_sent=%d chunks_unsent=%d chunks_dropped=%d", &sent, &unsent, &dropped); err != nil {
				t.Fatalf("%q: %v", m, err)
			}
			return sent, unsent, dropped
		}
	}
	t.Fatalf("no %s line in %q", prefix, logs.messages(t))
	return 0, 0, 0
}

// TestTheMeasuringBotsWaitsHoldTheirTimeWhenTheClockMoves holds that the
// measuring bot's waits end at the times they wait for, even when the clock
// moves between their reading of it and their wait (steppingClock): the
// end-time context (untilEnd), which bounds every step of the call, and the
// sleep of each step (sleepUntil). A wait made as a span from an earlier
// reading ends late by the move: on CI's loaded runner, the join read's row
// of TestTheMeasuringBotKeepsTimeWhileEachStepBlocks saw its end-time
// context end a whole test step late, and the leave never came. Control:
// either wait made as a span from a reading fails its case.
func TestTheMeasuringBotsWaitsHoldTheirTimeWhenTheClockMoves(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	end := t0.Add(5 * time.Second)

	t.Run("the end-time context ends at the end time", func(t *testing.T) {
		clk := newFakeClock(t0)
		m := &measureBot{clock: &steppingClock{fakeClock: clk, step: time.Second}, leaveAt: end}
		ctx, stop := m.untilEnd(t.Context())
		defer stop()
		clk.Advance(end.Sub(clk.Now()))
		select {
		case <-ctx.Done():
		case <-time.After(clockWaitLimit):
			t.Fatalf("the end-time context did not end at the end time %v, with the clock there", end)
		}
	})

	t.Run("a sleep ends at its time", func(t *testing.T) {
		clk := newFakeClock(t0)
		woke := make(chan bool, 1)
		go func() { woke <- sleepUntil(t.Context(), &steppingClock{fakeClock: clk, step: time.Second}, end) }()
		clockWaitFor(t, func() bool { _, ok := clk.Next(); return ok }, "the sleep's wait")
		clk.Advance(end.Sub(clk.Now()))
		select {
		case ok := <-woke:
			if !ok {
				t.Fatal("the sleep ended without its time")
			}
		case <-time.After(clockWaitLimit):
			t.Fatalf("the sleep for %v did not end with the clock there", end)
		}
	})
}

// TestTheMeasuringBotsDeletionGetsTwice10Minutes holds that the bridge reads the
// measuring bot for 10 minutes for its end, and once it ended tries its
// delete_data for 10 minutes, no more and no less each time. The reads are 5 s
// apart, so the last one is at the 10 minutes. Reads that get no answer take
// 10 s each: the last begins 5 s before the 10 minutes, and ends 5 s after.
func TestTheMeasuringBotsDeletionGetsTwice10Minutes(t *testing.T) {
	const id = "bot_9"
	silent := newAttendeeClient("http://attendee.invalid", attendeeTestKey)
	silent.http.Transport = watchRoundTrip(noAnswer)
	inCall := newFakeAttendee(realClock{})
	inCall.bots = append(inCall.bots, &bot{ID: id, State: "joined_recording"})
	for _, tc := range []struct {
		name, line string
		api        attendeeAPI
		ended      bool
		limit      time.Duration
	}{
		{"a bot that never ends", "DELETE-DATA-FAILED bot=" + id + " reason=not_ended", inCall, false, 10 * time.Minute},
		{"a bot whose reads get no answer", "DELETE-DATA-FAILED bot=" + id + " reason=not_ended", silent, false, 10*time.Minute + 5*time.Second},
		{"a delete_data that gets no answer", "DELETE-DATA-FAILED bot=" + id, silent, true, 10 * time.Minute},
	} {
		runInBubble(t, tc.name, func(t *testing.T) {
			logs := &botLogs{}
			m := &measureBot{api: tc.api, clock: realClock{}, log: newLogger(logs, "bridge", slog.LevelDebug), done: tc.ended}
			clockLimit(t, tc.limit, func(ctx context.Context) error {
				m.deleteWhenEnded(ctx, id)
				got := slices.DeleteFunc(logs.messages(t), func(m string) bool { return m == "MEASURE-BOT-READ-FAILED bot="+id })
				if want := []string{tc.line}; !slices.Equal(got, want) {
					t.Errorf("the measuring bot's deletion logged %q, want %q", got, want)
				}
				return errors.New("the data is not deleted")
			})
		})
	}
}

// readsAlone answers the reads of Attendee's bots at once, with bots, and no
// other call.
type readsAlone struct {
	attendeeAPI
	bots []bot
}

func (a readsAlone) Bots(context.Context) ([]bot, error) { return a.bots, nil }

func (a readsAlone) Bot(context.Context, string) (bot, error) { return a.bots[0], nil }

// TestEachCallOfTheMeasuringBotEndsAtItsLimit holds that a call of the
// measuring bot that Attendee never answers ends after 10 s (callLimit), and a
// chat line and its leave after 5 s (loopCallLimit), no more and no less.
func TestEachCallOfTheMeasuringBotEndsAtItsLimit(t *testing.T) {
	const id = "bot_9"
	t0 := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		reads []bot // what the reads answer; nil: they get no answer either
		limit time.Duration
		do    func(ctx context.Context, m *measureBot)
		lines []string
	}{
		{"the list of what an earlier process left", nil, 10 * time.Second,
			func(ctx context.Context, m *measureBot) { m.leaveLeftovers(ctx) }, []string{"MEASURE-BOT-LEFTOVER-READ-FAILED"}},
		{"the leave of a bot that an earlier process left", []bot{{ID: id, State: "joined_recording", Measuring: true}}, 10 * time.Second,
			func(ctx context.Context, m *measureBot) { m.leaveLeftovers(ctx) }, []string{"MEASURE-BOT-LEFTOVER-LEAVE-FAILED bot=" + id}},
		{"the making", nil, 10 * time.Second,
			func(ctx context.Context, m *measureBot) { m.create(ctx, t0) }, []string{"MEASURE-BOT-CREATE-FAILED"}},
		{"a read", nil, 10 * time.Second,
			func(ctx context.Context, m *measureBot) { m.read(ctx, id) }, []string{"MEASURE-BOT-READ-FAILED bot=" + id}},
		{"a chat line", nil, 5 * time.Second,
			func(ctx context.Context, m *measureBot) { m.typeLine(ctx, id, 1, make(chan time.Time, 1)) }, []string{"MEASURE-BOT-LINE bot=" + id + " n=1 spoken_samples=3 chat=failed"}},
		{"the leave of a bot that ends meanwhile", []bot{{ID: id, State: "ended"}}, 5 * time.Second,
			func(ctx context.Context, m *measureBot) { m.leave(ctx, id) }, []string{"MEASURE-BOT-LEAVE-FAILED bot=" + id, "MEASURE-BOT-END bot=" + id + " state=ended"}},
	} {
		runInBubble(t, tc.name, func(t *testing.T) {
			silent := newAttendeeClient("http://attendee.invalid", attendeeTestKey)
			silent.http.Transport = watchRoundTrip(noAnswer)
			var api attendeeAPI = silent
			if tc.reads != nil {
				api = readsAlone{silent, tc.reads}
			}
			clk, logs := newFakeClock(t0), &botLogs{}
			m := measureUnit(api, newMeasureOutput(clk), clk, t0.Add(time.Hour), logs)
			clockLimit(t, tc.limit, func(ctx context.Context) error {
				tc.do(ctx, m)
				if got := logs.messages(t); !slices.Equal(got, tc.lines) {
					t.Errorf("the measuring bot logged %q, want %q", got, tc.lines)
				}
				return errors.New("Attendee did not answer")
			})
		})
	}
}

// TestTheMeasuringBotKeepsTimeWhileEachStepBlocks holds measure_bot's timing
// while one step of its call blocks (GPT-6.1 Sol's three readings of #229):
// the join read, a bot read, a chat call, a send of its output, and a write
// on its socket to a bot that reads nothing. Each row blocks its step from a
// whole second of the call, across the next slots' starts, with the clock
// jumping 250 ms as on a late machine, and on across the end time 350 ms
// later, mid-slot. In every row no chunk is sent at or after the end time
// and none is bounded past it, no slot holds two chunks or a late one (no
// burst), and the bot is asked to leave at the end time with the clock held
// there. A late slot is dropped and counted in the bot's output line.
// Each row runs in a testing/synctest bubble, whose clock moves only while
// every goroutine waits: the leave's 1 s below is measured on it, so a host
// that stops the process cannot reach the bound, and the socket row's bot
// is on the in-memory network (memnet).
// Controls, each failing its row: the join read, a bot read or a chat call
// not bounded by the end time; a pacer that sends a late chunk; a send
// bounded past the end time; a socket write that keeps its own 2 s deadline.
func TestTheMeasuringBotKeepsTimeWhileEachStepBlocks(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC) // the bot's creation
	const id, nonce, line = "bot_9", "nonce-2", "quokka-7731"
	// The bot joined 4 s after its creation: the join read 5 s after the
	// creation sees it, and the audio runs from then; its first read of the
	// call comes 30 s after that, and its first chat line 60 s after its join.
	seen := t0.Add(5 * time.Second)
	newAPI := func(clk *fakeClock) *fakeAttendee {
		api := newFakeAttendee(clk)
		api.bots = append(api.bots, &bot{ID: id, State: "joined_not_recording", Events: []botEvent{{Type: "joined_meeting", At: t0.Add(4 * time.Second)}}})
		return api
	}
	// leaveAt holds that the bot is asked to leave at the end time, and
	// soon on the bubble's clock: a step that waits past the end time on its
	// own call timeout, seconds later, is not bounded by the end time.
	leaveAt := func(t *testing.T, api *fakeAttendee, end time.Time) {
		t.Helper()
		began := time.Now()
		clockWaitFor(t, func() bool { return len(api.callsOf("Leave")) > 0 }, "the leave at the end time, with the clock held there")
		if took := time.Since(began); took > time.Second {
			t.Fatalf("the leave came %v after the clock reached the end time: a step of the call is not bounded by the end time", took)
		}
		if left := api.callsOf("Leave"); len(left) != 1 || left[0].ID != id || !left[0].At.Equal(end) {
			t.Fatalf("leaves %+v, want one of %s at the end time %v", left, id, end)
		}
	}

	for _, tc := range []struct {
		name  string
		block time.Duration // after the creation
		hold  func(t *testing.T, api *fakeAttendee, out *measureOutput, from time.Time) (attendeeAPI, <-chan struct{})
		drops bool // the row's late slot must be counted dropped
	}{
		{"the join read", 5 * time.Second, func(t *testing.T, api *fakeAttendee, _ *measureOutput, _ time.Time) (attendeeAPI, <-chan struct{}) {
			held := newMeasureHeld(t, api, "", id, 0, true)
			return held, held.entered
		}, false},
		{"a bot read", 35 * time.Second, func(t *testing.T, api *fakeAttendee, _ *measureOutput, _ time.Time) (attendeeAPI, <-chan struct{}) {
			held := newMeasureHeld(t, api, "", id, 1, true)
			return held, held.entered
		}, false},
		{"a chat call", 64 * time.Second, func(t *testing.T, api *fakeAttendee, _ *measureOutput, _ time.Time) (attendeeAPI, <-chan struct{}) {
			held := newMeasureHeld(t, api, line, "", 0, true)
			return held, held.entered
		}, false},
		{"a send", 6 * time.Second, func(_ *testing.T, api *fakeAttendee, out *measureOutput, from time.Time) (attendeeAPI, <-chan struct{}) {
			out.blockFrom = from
			return api, out.entered
		}, true},
	} {
		runInBubble(t, tc.name, func(t *testing.T) {
			clk := newFakeClock(t0)
			api := newAPI(clk)
			out := newMeasureOutput(clk)
			from := t0.Add(tc.block)
			end := from.Add(350 * time.Millisecond)
			a, entered := tc.hold(t, api, out, from)
			logs := &botLogs{}
			m := measureUnit(a, out, clk, end, logs)
			measureRun(t, func(ctx context.Context) { m.call(ctx, id, nonce, t0) })

			for clk.Now().Before(from) {
				clk.Advance(time.Second)
				if clk.Now().Equal(seen) && from.After(seen) {
					// The audio runs from the join read's return: hold the
					// clock until then, so the slots start at seen.
					clockWaitFor(t, func() bool {
						return slices.ContainsFunc(logs.messages(t), func(m string) bool { return strings.HasPrefix(m, "MEASURE-BOT-JOINED bot="+id+" ") })
					}, "the join read's return")
				}
			}
			select {
			case <-entered:
			case <-time.After(clockWaitLimit):
				t.Fatalf("the step did not begin at %v", from)
			}
			clk.Advance(250 * time.Millisecond)
			for clk.Now().Before(end) {
				clk.Advance(50 * time.Millisecond)
			}
			leaveAt(t, api, end)
			measureCheckSends(t, out.got(), seen, end, nil, nil, nil)
			if _, _, dropped := measureOutputLine(t, logs, id); tc.drops && dropped == 0 {
				t.Fatal("the output line counts no dropped chunk: the slot the blocked send overran was not dropped")
			}
		})
	}

	runInBubble(t, "a write on its socket", func(t *testing.T) {
		clk := newFakeClock(t0)
		api := newAPI(clk)
		sock := newMeasureSocket([]byte(audiosocketKey), clk.Now)
		sock.Register(nonce)
		measurePipeBot(t, sock, measureSocketPath+audiosocketSecret2)
		clockWaitFor(t, sock.Connected, "the connection of the bot that reads nothing")
		spy := &measureSpy{botOutput: sock, entered: make(chan struct{})}
		end := seen.Add(50 * time.Millisecond)
		m := measureUnit(api, spy, clk, end, &botLogs{})
		measureRun(t, func(ctx context.Context) { m.call(ctx, id, nonce, t0) })

		for clk.Now().Before(seen) {
			clk.Advance(time.Second)
		}
		select {
		case <-spy.entered:
		case <-time.After(clockWaitLimit):
			t.Fatal("no write began at the join read's return")
		}
		clk.Advance(end.Sub(clk.Now()))
		leaveAt(t, api, end)
		// The end time falls in the first slot, so that slot's write is
		// bounded by the end time, not by the slot's end 50 ms later.
		if by := spy.deadlines(); len(by) == 0 || !by[0].Equal(end) {
			t.Fatalf("the writes' deadlines are %v, want the first at the end time %v", by, end)
		}
	})
}
