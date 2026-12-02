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
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// measureOutput is the measuring bot's audio socket as the measuring bot
// uses it: the nonces registered and retired, and every sample sent as its
// bot_output, the first measureOutputKept of them kept.
type measureOutput struct {
	mu         sync.Mutex
	registered []string
	retired    []string
	pcm        []int16
	samples    int
}

const measureOutputKept = 16_000_000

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

func (o *measureOutput) SendBotOutput(pcm []int16) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.samples += len(pcm)
	if room := measureOutputKept - len(o.pcm); room > 0 {
		o.pcm = append(o.pcm, pcm[:min(room, len(pcm))]...)
	}
	return nil
}

func (o *measureOutput) sent() (samples int, kept []int16) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.samples, o.pcm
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

// measureEqual fails the test unless got[from:from+len(want)] is want.
func measureEqual(t *testing.T, what string, got []int16, from int, want []int16) {
	t.Helper()
	if from+len(want) > len(got) {
		t.Fatalf("%s: %d samples were sent, want at least %d", what, len(got), from+len(want))
	}
	for i, w := range want {
		if got[from+i] != w {
			t.Fatalf("%s: sample %d is %d, want %d", what, from+i, got[from+i], w)
		}
	}
}

// measureHeld is Attendee whose answer to one call waits until the test
// frees it, as a slow answer does: the first chat call of line, or the
// first read of the bot readOf. entered closes when that call begins. With
// withCtx, the held call also ends when its context ends, as an HTTP call
// does, and closes ended.
type measureHeld struct {
	*fakeAttendee
	line, readOf            string
	withCtx                 bool
	entered, release, ended chan struct{}
	holdOnce, freeOnce      sync.Once
}

// newMeasureHeld holds the first chat call of line, or with line "", the
// first read of readOf.
func newMeasureHeld(t *testing.T, a *fakeAttendee, line, readOf string, withCtx bool) *measureHeld {
	h := &measureHeld{fakeAttendee: a, line: line, readOf: readOf, withCtx: withCtx,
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
	if a.readOf != "" && botID == a.readOf && !a.hold(ctx) {
		return bot{}, ctx.Err()
	}
	return a.fakeAttendee.Bot(ctx, botID)
}

// free lets the held call have its answer.
func (a *measureHeld) free() { a.freeOnce.Do(func() { close(a.release) }) }

// waitEntered waits for the held call to begin.
func (a *measureHeld) waitEntered(t *testing.T, what string) {
	t.Helper()
	select {
	case <-a.entered:
	case <-time.After(clockWaitLimit):
		t.Fatalf("waited %v for %s", clockWaitLimit, what)
	}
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
// sends mix.wav as its bot output in a loop at real time, and 60 s after its
// join and every 10 minutes after, it types the run spec's sentinel words as
// one chat line and then, from the first chunk after the chat call's
// answer, plays sentinel_audio, decoded from μ-law and resampled to 24 kHz,
// in place of the mix for its length. A chat call that waits 1 s for its
// answer holds no chunk back: the output keeps one chunk each 100 ms. It runs
// no chat check, no link and no command for that bot, and makes it leave at
// the end time, then deletes its data. A measuring bot that an earlier
// process of the run left in the call leaves at the start. The release build
// embeds no mix.wav. Controls: a measuring bot that sends no chat line, one
// whose chat call holds its audio, and one that plays the spoken sentinel
// before its chat call's answer each fail this test.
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

	h := newBotHarness(t)
	held := newMeasureHeld(t, h.api, line, "", false)
	h.attendee = held
	h.api.bots = append(h.api.bots, &bot{ID: "bot_old", State: "joined_recording", Nonce: "old-nonce", Measuring: true,
		Events: []botEvent{{Type: "join_requested", At: start.Add(-time.Hour)}}})
	out := &measureOutput{}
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
	// its read 5 s after the creation, and plays from then.
	h.advance(3 * time.Second)
	joined := h.clk.Now()
	h.api.setBot(measuring, "joined_not_recording", botEvent{Type: "joined_meeting", At: joined})
	h.advance(2 * time.Second)
	// The bridge sees the join at its read 5 s after the creation; the audio
	// runs from that read's return.
	clockWaitFor(t, func() bool {
		return slices.ContainsFunc(h.logs.messages(t), func(m string) bool { return strings.HasPrefix(m, "MEASURE-BOT-JOINED bot="+measuring+" ") })
	}, "the measuring bot's join")
	playFrom := h.clk.Now()
	firstLine := joined.Add(60 * time.Second)
	chunk := func(at time.Time) int { return int(at.Sub(playFrom)/(100*time.Millisecond)) * 2400 }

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
	// mix plays on through it, one chunk each 100 ms, with no burst after.
	h.advanceTo(firstLine)
	held.waitEntered(t, "the measuring bot's chat line 60 s after its join")
	for range 10 {
		h.clk.Advance(100 * time.Millisecond)
		want := chunk(h.clk.Now()) + 2400
		clockWaitFor(t, func() bool { n, _ := out.sent(); return n >= want },
			"the bot output %v after the line's chat call began, before its answer: one chunk each 100 ms", h.clk.Now().Sub(firstLine))
		if n, _ := out.sent(); n != want {
			t.Fatalf("%d samples sent %v after the line's chat call began, want %d", n, h.clk.Now().Sub(firstLine), want)
		}
	}
	answered := h.clk.Now()
	held.free()
	measureWaitLine(t, h, measuring, 1)
	h.advance(2 * time.Second)
	clockWaitFor(t, func() bool { n, _ := out.sent(); return n >= chunk(answered)+20*2400 }, "the bot output past the first line")

	t.Run("60 s after its join it types the sentinel, then plays it from the chunk after the chat call's answer, then the mix again", func(t *testing.T) {
		lines := chatsTo()
		if len(lines) != 1 || lines[0].Text != line {
			t.Fatalf("the measuring bot's chat lines = %+v, want the one line %q", lines, line)
		}
		_, got := out.sent()
		at := chunk(answered) + 2400
		measureEqual(t, "the mix up to the chat call's answer", got, 0, mix[:at])
		measureEqual(t, "the spoken sentinel after the answer", got, at, spoken)
		measureEqual(t, "the mix after the spoken sentinel", got, at+len(spoken), mix[at:at+2400])
	})

	// The mix plays its 2 minutes and starts again.
	wrap := len(mix) + len(spoken) // where its first loop ends in what was sent
	h.advanceTo(playFrom.Add(126 * time.Second))
	due := chunk(h.clk.Now()) + 2400 // the chunks due from the play's start to now, both ends included
	clockWaitFor(t, func() bool { n, _ := out.sent(); return n >= due }, "the bot output past the mix's first loop")
	t.Run("the mix plays in a loop at real time", func(t *testing.T) {
		n, got := out.sent()
		if n != due || due < wrap+2400 {
			t.Fatalf("%d samples sent by %v after the play's start, want %d: one 100 ms chunk of 2,400 each 100 ms", n, h.clk.Now().Sub(playFrom), due)
		}
		measureEqual(t, "the end of the mix's first loop", got, wrap-2400, mix[len(mix)-2400:])
		measureEqual(t, "the mix's second loop", got, wrap, mix[:2400])
	})

	secondLine := firstLine.Add(10 * time.Minute)
	h.advanceTo(secondLine)
	measureWaitLine(t, h, measuring, 2)
	h.advanceTo(secondLine.Add(2 * time.Second))
	clockWaitFor(t, func() bool { n, _ := out.sent(); return n >= chunk(secondLine)+2*2400 }, "the bot output past the second line")
	t.Run("every 10 minutes after, it types and plays the sentinel again", func(t *testing.T) {
		lines := chatsTo()
		if len(lines) != 2 || lines[1].Text != line || !lines[1].At.Equal(secondLine) {
			t.Fatalf("the measuring bot's chat lines = %+v, want a second %q at %v", lines, line, secondLine)
		}
		_, got := out.sent()
		measureEqual(t, "the spoken sentinel from the chunk after the second line's answer", got, chunk(secondLine)+2400, spoken)
	})

	h.advanceTo(end.Add(time.Second))
	clockWaitFor(t, func() bool {
		for _, c := range h.api.callsOf("Leave") {
			if c.ID == measuring {
				return true
			}
		}
		return false
	}, "the measuring bot's leave at the end time")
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
			got, err := exec.Command("go", "list", "-tags", tc.tags, "-f", "{{.EmbedFiles}}", ".").Output()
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
// Attendee as api, and the output it sends. Its mix is a second of a ramp.
func measureUnit(api attendeeAPI, clk *fakeClock, end time.Time) (*measureBot, *measureOutput) {
	out := &measureOutput{}
	mix := make([]int16, botMixedRate)
	for i := range mix {
		mix[i] = int16(i)
	}
	return &measureBot{
		api: api, clock: clk, log: newLogger(io.Discard, "bridge", slog.LevelDebug), out: out,
		line: "quokka-7731", spoken: []int16{1, 2, 3}, mix: mix, leaveAt: end, chunk: make([]int16, measureChunkSamples),
	}, out
}

// measureRun runs do on a goroutine of its own until the test ends: then it
// ends ctx, frees the held call, and waits for do. It gives a channel that
// closes when do returns.
func measureRun(t *testing.T, held *measureHeld, do func(ctx context.Context)) <-chan struct{} {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		do(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		held.free()
		<-done
	})
	return done
}

// TestTheMeasuringBotsAudioKeepsTimeAroundSlowCalls holds measure_bot's audio
// against Attendee calls that take time on the clock (GPT-6.1 Sol's second
// reading of #229). The audio starts when the join read returns: one chunk
// then and one each 100 ms after, none for the time the read took. No chunk
// goes out at or after the end time while a chat call waits past it. A read
// that waits past the end time ends at it, and play, after which the bot
// leaves, returns then. Controls: audio timed from the join read's start, a
// pacer with no end time, and calls with no end-time bound each fail this
// test.
func TestTheMeasuringBotsAudioKeepsTimeAroundSlowCalls(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	const id = "bot_9"
	chunks := func(out *measureOutput) int { n, _ := out.sent(); return n / measureChunkSamples }

	t.Run("a join read that takes 1 s starts the audio when it returns, with no burst", func(t *testing.T) {
		clk := newFakeClock(t0)
		api := newFakeAttendee(clk)
		api.bots = append(api.bots, &bot{ID: id, State: "joined_not_recording", Events: []botEvent{{Type: "joined_meeting", At: t0.Add(3 * time.Second)}}})
		held := newMeasureHeld(t, api, "", id, false)
		m, out := measureUnit(held, clk, t0.Add(10*time.Minute))
		measureRun(t, held, func(ctx context.Context) {
			if joined, seen, ok := m.awaitJoin(ctx, id, t0); ok {
				m.play(ctx, id, joined, seen)
			}
		})
		clk.BlockUntil(t, 1)
		clk.Advance(5 * time.Second) // the first read, 5 s after the creation
		held.waitEntered(t, "the join read 5 s after the creation")
		for range 10 {
			clk.Advance(100 * time.Millisecond)
		}
		if n := chunks(out); n != 0 {
			t.Fatalf("%d chunks sent before the join read returned", n)
		}
		returned := clk.Now()
		held.free()
		for i := range 4 {
			if i > 0 {
				clk.Advance(100 * time.Millisecond)
			}
			next := clk.Now().Add(100 * time.Millisecond)
			clockWaitFor(t, func() bool { at, ok := clk.Next(); return ok && at.Equal(next) }, "the pacer's wait for its chunk %v after the join read returned", next.Sub(returned))
			if n := chunks(out); n != i+1 {
				t.Fatalf("%d chunks sent %v after the join read returned, want %d: one at its return and one each 100 ms after, none for the 1 s the read took", n, clk.Now().Sub(returned), i+1)
			}
		}
	})

	t.Run("a chat call that waits past the end time lets no chunk out at or after it", func(t *testing.T) {
		clk := newFakeClock(t0)
		api := newFakeAttendee(clk)
		held := newMeasureHeld(t, api, "quokka-7731", "", false)
		end := t0.Add(61 * time.Second) // the first line comes 60 s after the join
		m, out := measureUnit(held, clk, end)
		done := measureRun(t, held, func(ctx context.Context) { m.play(ctx, id, t0, t0) })
		clk.BlockUntil(t, 1)
		clk.Advance(60 * time.Second)
		held.waitEntered(t, "the chat line 60 s after the join")
		for range 16 {
			clk.Advance(100 * time.Millisecond)
		}
		want := int(end.Sub(t0) / measureChunk)
		clockWaitFor(t, func() bool { return chunks(out) >= want }, "the %d chunks before the end time", want)
		time.Sleep(200 * time.Millisecond) // room for a chunk the pacer should not send
		if n := chunks(out); n != want {
			t.Fatalf("%d chunks sent by %v after the end time while the chat call waited, want %d: none at or after the end time", n, clk.Now().Sub(end), want)
		}
		held.free()
		select {
		case <-done:
		case <-time.After(clockWaitLimit):
			t.Fatal("play did not return after the chat call's answer")
		}
		if n := chunks(out); n != want {
			t.Fatalf("%d chunks sent in all, want %d", n, want)
		}
	})

	t.Run("a read that waits past the end time ends at it, and so does play", func(t *testing.T) {
		clk := newFakeClock(t0)
		api := newFakeAttendee(clk)
		api.bots = append(api.bots, &bot{ID: id, State: "joined_not_recording"})
		held := newMeasureHeld(t, api, "", id, true)
		end := t0.Add(31 * time.Second) // the first read comes 30 s after the audio's start
		m, out := measureUnit(held, clk, end)
		done := measureRun(t, held, func(ctx context.Context) { m.play(ctx, id, t0, t0) })
		// Each step waits for the chunks due by its time, as a pacer on a
		// real clock sends them, before the next.
		for clk.Now().Before(t0.Add(30*time.Second + 900*time.Millisecond)) {
			step := time.Second
			if !clk.Now().Before(t0.Add(30 * time.Second)) {
				step = measureChunk
			}
			clk.BlockUntil(t, 1)
			clk.Advance(step)
			due := int(clk.Now().Sub(t0)/measureChunk) + 1
			clockWaitFor(t, func() bool { return chunks(out) >= due }, "the %d chunks due by %v", due, clk.Now().Sub(t0))
		}
		held.waitEntered(t, "the read 30 s after the audio's start")
		select {
		case <-held.ended:
			t.Fatal("the read ended before the end time")
		case <-done:
			t.Fatal("play returned before the end time")
		default:
		}
		clk.Advance(100 * time.Millisecond) // the end time
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("play did not return within 3 s of the end time while its read waited: the read is not bounded by the end time")
		}
		select {
		case <-held.ended:
		default:
			t.Fatal("play returned, but the read's context did not end")
		}
		if n, want := chunks(out), int(end.Sub(t0)/measureChunk); n != want {
			t.Fatalf("%d chunks sent, want %d: one each 100 ms up to the end time", n, want)
		}
	})
}
