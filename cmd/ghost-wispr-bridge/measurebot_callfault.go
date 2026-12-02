//go:build callfault

package main

import (
	"context"
	_ "embed" // mix.wav
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// mixWAV is the measuring client's mix.wav (s3-meet-client/meet-client.sh:
// flite speech, "Test sentence number N. This is the measuring client.",
// over pink noise), its first 2 minutes at 24 kHz mono PCM16, the bot
// output's format: the call's sound that measure_bot's bot plays. Only the
// callfault build embeds it.
//
//go:embed mix.wav
var mixWAV []byte

// measure_bot (plan T3.34; spec v16, "The bridge's faults"): a second bot in
// the call, signed in as the same bot user, that plays mix.wav as its bot
// output and types and speaks the run's sentinel, so a live check needs no
// person and no laptop in the call.
const (
	measureAfterCheck = 30 * time.Second // from the bot's chat check to the measuring bot
	measureRetry      = 30 * time.Second // between tries to make it
	measurePoll       = 5 * time.Second  // its reads until it joins, and after its leave
	measureFirstLine  = 60 * time.Second // from its join to its first chat line
	measureLineEvery  = 10 * time.Minute // between its chat lines
	// measureChunk is one bot output message: Attendee plays bot output in
	// chunks of 100 ms and drops what it holds after 150 ms with none
	// (bots/bot_controller/realtime_audio_output_manager.py:44-58).
	measureChunk        = 100 * time.Millisecond
	measureChunkSamples = botMixedRate / 10
	measureBotName      = "Ghost Wispr test measurer"
	// measureSocketPath is the measuring bot's own audio socket, on the
	// bridge's audio socket port beside the call's bot's.
	measureSocketPath = "/attendee/measure/"
)

// newMeasureSocket is the measuring bot's socket: it takes its bot's
// connection by its own socket secret, sends its bot output, and drops the
// call's mix that Attendee sends on it.
func newMeasureSocket(bridgeKey []byte, now func() time.Time) *audioSocket {
	s := newAudioSocket(bridgeKey, nil, now)
	s.path = measureSocketPath
	return s
}

// measureBot is measure_bot's bot from the chat check to its data's
// deletion. It runs beside the bridge's loop on the bridge's clock; the
// bridge runs no chat check, no link and no command for it, and its
// metadata names no event, so a restarted bridge does not take it for the
// call's bot (restore).
type measureBot struct {
	api      attendeeAPI
	clock    clock
	log      *slog.Logger
	out      botOutput
	key      []byte // BRIDGE_KEY, of its socket secret
	port     int    // BRIDGE_AUDIO_PORT
	meetURL  string
	useLogin bool
	line     string  // the sentinel's words joined by single spaces
	spoken   []int16 // the sentinel spoken, at 24 kHz
	mix      []int16
	leaveAt  time.Time
	passed   chan time.Time

	// The audio pacer's own (pace), which only it touches while it runs.
	mixAt  int     // the next sample of the mix
	queued []int16 // what is left to play of the spoken sentinel
	chunk  []int16
	sent   int // chunks the socket took
	unsent int // chunks it did not: its bot was not connected

	done bool // its record reads ended, fatal_error or data_deleted
}

// newMeasureBot makes the run spec's measuring bot, for the bridge whose
// deps hold its socket.
func newMeasureBot(s *settings, spec *runSpec, deps *bridgeDeps) (*measureBot, error) {
	if deps.Measure == nil {
		return nil, errors.New("measure_bot: the bridge has no measuring socket")
	}
	mix, err := wavPCM(mixWAV)
	if err != nil {
		return nil, fmt.Errorf("measure_bot: mix.wav: %w", err)
	}
	words, err := spec.sentinelWords()
	if err != nil {
		return nil, err
	}
	return &measureBot{
		api: deps.API, clock: deps.Clock, log: deps.Log, out: deps.Measure,
		key: s.BridgeKey, port: s.AudioPort, meetURL: spec.MeetURL, useLogin: spec.useLogin(),
		line: strings.Join(words, " "), spoken: ulawTo24k(spec.spoken), mix: mix,
		leaveAt: spec.EndTime, passed: make(chan time.Time, 1), chunk: make([]int16, measureChunkSamples),
	}, nil
}

// checkPassed takes the time of a chat check that passed; the first one
// counts.
func (m *measureBot) checkPassed(at time.Time) {
	select {
	case m.passed <- at:
	default:
	}
}

// run makes a measuring bot that an earlier process of the run left leave,
// then waits for the chat check and makes the measuring bot 30 s after it,
// trying again every 30 s, plays its call until the end time or its end,
// makes it leave and deletes its data.
func (m *measureBot) run(ctx context.Context) {
	m.leaveLeftovers(ctx)
	var passed time.Time
	select {
	case <-ctx.Done():
		return
	case <-m.clock.After(m.leaveAt.Sub(m.clock.Now())):
		return
	case passed = <-m.passed:
	}
	at := passed.Add(measureAfterCheck)
	for tries := 0; ; tries++ {
		if !m.waitUntil(ctx, at) {
			return
		}
		if tries > 0 {
			m.leaveLeftovers(ctx) // a creation that failed may have made its bot
		}
		if id, nonce, ok := m.create(ctx, at); ok {
			if joined, from, ok := m.awaitJoin(ctx, id, at); ok {
				m.play(ctx, id, joined, from)
			}
			m.finish(ctx, id, nonce)
			return
		}
		at = at.Add(measureRetry)
	}
}

// sleepUntil waits on the clock until t; false when ctx ends first.
func (m *measureBot) sleepUntil(ctx context.Context, t time.Time) bool {
	return sleepUntil(ctx, m.clock, t)
}

// waitUntil is sleepUntil, no later than the end time: it reports whether
// t came before the end time.
func (m *measureBot) waitUntil(ctx context.Context, t time.Time) bool {
	if t.After(m.leaveAt) {
		t = m.leaveAt
	}
	return m.sleepUntil(ctx, t) && m.clock.Now().Before(m.leaveAt)
}

// leaveLeftovers makes each measuring bot Attendee still holds in the call
// leave: one an earlier process of the run made, which no process plays or
// makes leave any more.
func (m *measureBot) leaveLeftovers(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, callLimit)
	bots, err := m.api.Bots(cctx)
	cancel()
	if err != nil {
		m.log.Warn("MEASURE-BOT-LEFTOVER-READ-FAILED", "error", errorClass(err))
		return
	}
	for i := range bots {
		bt := &bots[i]
		if !bt.Measuring || finalState(bt.State) || leavingState(bt.State) {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, callLimit)
		_, err := departBot(cctx, m.api, bt.ID, bt.State == stateScheduled)
		cancel()
		if err != nil {
			m.log.Warn("MEASURE-BOT-LEFTOVER-LEAVE-FAILED bot="+logID(bt.ID), "error", errorClass(err))
			continue
		}
		m.log.Info("MEASURE-BOT-LEFTOVER bot=" + logID(bt.ID) + " state=" + logID(bt.State))
	}
}

// create makes the measuring bot, at: the call's Meet link, the same
// sign-in as the call's bot, its own nonce, and its socket secret on the
// measuring socket, registered before Attendee makes it.
func (m *measureBot) create(ctx context.Context, at time.Time) (id, nonce string, ok bool) {
	nonce, err := newNonce()
	if err != nil {
		m.log.Error("MEASURE-BOT-CREATE-FAILED", "error", errorClass(err))
		return "", "", false
	}
	m.out.Register(nonce)
	s := botSettings{
		BotName:         measureBotName,
		MeetingURL:      m.meetURL,
		Nonce:           nonce,
		SocketURL:       fmt.Sprintf("wss://localhost:%d%s%s", m.port, measureSocketPath, socketSecret(m.key, nonce)),
		HostWaitSeconds: max(int(m.leaveAt.Sub(at)/time.Second), botHostWaitMinSeconds),
		UseLogin:        m.useLogin,
		Measuring:       true,
	}
	cctx, cancel := context.WithTimeout(ctx, callLimit)
	bt, err := m.api.CreateBot(cctx, s)
	cancel()
	if err != nil {
		m.log.Warn("MEASURE-BOT-CREATE-FAILED", "error", errorClass(err))
		m.out.Retire(nonce)
		return "", "", false
	}
	m.log.Info("MEASURE-BOT-CREATED bot=" + logID(bt.ID))
	return bt.ID, nonce, true
}

// read reads the bot's record, and marks it done at its end.
func (m *measureBot) read(ctx context.Context, id string) (bot, bool) {
	cctx, cancel := context.WithTimeout(ctx, callLimit)
	bt, err := m.api.Bot(cctx, id)
	cancel()
	if err != nil {
		m.log.Warn("MEASURE-BOT-READ-FAILED bot="+logID(id), "error", errorClass(err))
		return bot{}, false
	}
	if finalState(bt.State) && !m.done {
		m.done = true
		m.log.Info("MEASURE-BOT-END bot=" + logID(id) + " state=" + logID(bt.State))
	}
	return bt, true
}

// awaitJoin reads the bot every 5 s from its creation until it joins, and
// gives its join's time in its record and the time the read that saw it
// returned, from which its audio runs; false at the end time or the bot's
// end.
func (m *measureBot) awaitJoin(ctx context.Context, id string, created time.Time) (joined, seen time.Time, ok bool) {
	for at := created.Add(measurePoll); ; at = at.Add(measurePoll) {
		if !m.waitUntil(ctx, at) {
			return time.Time{}, time.Time{}, false
		}
		bt, read := m.read(ctx, id)
		switch {
		case !read:
		case joinedState(bt.State):
			joined = admission(bt.Events, at)
			m.log.Info(fmt.Sprintf("MEASURE-BOT-JOINED bot=%s seconds=%d", logID(id), int(joined.Sub(created)/time.Second)))
			return joined, m.clock.Now(), true
		case m.done:
			return time.Time{}, time.Time{}, false
		}
	}
}

// play runs the bot's call until the end time or the bot's end. Its audio
// pacer (pace), on a goroutine of its own, sends the bot's output, a chunk
// every 100 ms from seen at real time; no call to Attendee runs on it, so a
// slow answer neither holds the output back nor makes it catch up in a
// burst. Beside it, play types the sentinel's line 60 s after the join and
// every 10 minutes after, each followed by the spoken sentinel in place of
// the mix, and reads the bot every 30 s for its end. The end time comes
// first on a tie, then a line. Each call play makes ends at the end time
// (untilEnd), so a call that waits past it does not hold back the bot's
// leave.
func (m *measureBot) play(ctx context.Context, id string, joined, seen time.Time) {
	pctx, stopPace := context.WithCancel(ctx)
	spoken := make(chan time.Time, 1)
	paced := make(chan struct{})
	go func() {
		defer close(paced)
		m.pace(pctx, seen, spoken)
	}()
	defer func() {
		stopPace()
		<-paced
	}()
	ctx, stopCalls := m.untilEnd(ctx)
	defer stopCalls()
	line, poll := joined.Add(measureFirstLine), seen.Add(pollEvery)
	for n := 1; ; {
		at := poll
		if !line.After(poll) {
			at = line
		}
		if !at.Before(m.leaveAt) {
			m.sleepUntil(ctx, m.leaveAt)
			return
		}
		if !m.sleepUntil(ctx, at) {
			return
		}
		if at.Equal(line) {
			m.typeLine(ctx, id, n, spoken)
			n++
			line = line.Add(measureLineEvery)
			continue
		}
		m.read(ctx, id)
		if m.done {
			return
		}
		poll = poll.Add(pollEvery)
	}
}

// untilEnd gives ctx that also ends at the end time on the clock.
func (m *measureBot) untilEnd(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	end := m.clock.After(m.leaveAt.Sub(m.clock.Now()))
	go func() {
		select {
		case <-end:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// pace sends the bot's output from from on, until the end time or until ctx
// ends: at each 100 ms of the clock before the end time, the next chunk. It
// stops at the end time by itself, so a call of play's that waits past it
// lets no audio out after it. A time on spoken is when a line's chat call
// returned: the spoken sentinel takes the place of the mix from the first
// chunk after it.
func (m *measureBot) pace(ctx context.Context, from time.Time, spoken <-chan time.Time) {
	var after time.Time
	owed := false
	for next := from; next.Before(m.leaveAt) && m.sleepUntil(ctx, next); next = next.Add(measureChunk) {
		select {
		case t := <-spoken:
			after, owed = t, true
		default:
		}
		if owed && next.After(after) {
			m.queued, owed = m.spoken, false
		}
		m.sendChunk()
	}
}

// typeLine posts the sentinel's line in the call's chat as the bot, then
// hands the spoken sentinel to the audio pacer. Its log line, written after
// both, names the bot and the count, never the words.
func (m *measureBot) typeLine(ctx context.Context, id string, n int, spoken chan<- time.Time) {
	cctx, cancel := context.WithTimeout(ctx, loopCallLimit)
	err := m.api.Chat(cctx, id, m.line)
	cancel()
	select {
	case spoken <- m.clock.Now():
	case <-ctx.Done():
		return
	}
	msg := fmt.Sprintf("MEASURE-BOT-LINE bot=%s n=%d spoken_samples=%d", logID(id), n, len(m.spoken))
	if err != nil {
		m.log.Warn(msg+" chat=failed", "error", errorClass(err))
		return
	}
	m.log.Info(msg + " chat=posted")
}

// sendChunk sends the next 100 ms: what is left of the spoken sentinel, then
// the mix from where it stopped.
func (m *measureBot) sendChunk() {
	for i := range m.chunk {
		if len(m.queued) > 0 {
			m.chunk[i], m.queued = m.queued[0], m.queued[1:]
			continue
		}
		m.chunk[i] = m.mix[m.mixAt]
		m.mixAt = (m.mixAt + 1) % len(m.mix)
	}
	if m.out.SendBotOutput(m.chunk) != nil {
		m.unsent++
		return
	}
	m.sent++
}

// finish makes the bot leave, unless it ended, retires its socket secret,
// and deletes its data once its record reads ended, as the bridge does for
// its own bots (R7).
func (m *measureBot) finish(ctx context.Context, id, nonce string) {
	m.log.Info(fmt.Sprintf("MEASURE-BOT-OUTPUT bot=%s chunks_sent=%d chunks_unsent=%d", logID(id), m.sent, m.unsent))
	if !m.done {
		m.leave(ctx, id)
	}
	m.out.Retire(nonce)
	m.deleteWhenEnded(ctx, id)
}

// leave asks Attendee to make the bot leave, every 5 s until Attendee takes
// it or the bot's record reads its end.
func (m *measureBot) leave(ctx context.Context, id string) {
	for at := m.clock.Now(); ; at = at.Add(measurePoll) {
		if !m.sleepUntil(ctx, at) {
			return
		}
		cctx, cancel := context.WithTimeout(ctx, loopCallLimit)
		err := m.api.Leave(cctx, id)
		cancel()
		if err == nil {
			m.log.Info("MEASURE-BOT-LEAVE bot=" + logID(id))
			return
		}
		m.log.Warn("MEASURE-BOT-LEAVE-FAILED bot="+logID(id), "error", errorClass(err))
		m.read(ctx, id)
		if m.done {
			return
		}
	}
}

// deleteWhenEnded reads the bot every 5 s until its record reads its end,
// for at most R7's 10 minutes, after which upkeep deletes its rows, then
// calls delete_data.
func (m *measureBot) deleteWhenEnded(ctx context.Context, id string) {
	from := m.clock.Now()
	for at := from.Add(measurePoll); !m.done; at = at.Add(measurePoll) {
		if at.Sub(from) > deleteDataLimit {
			m.log.Warn("DELETE-DATA-FAILED bot=" + logID(id) + " reason=not_ended")
			return
		}
		if !m.sleepUntil(ctx, at) {
			return
		}
		m.read(ctx, id)
	}
	ctx, cancel := context.WithTimeout(ctx, deleteDataLimit)
	defer cancel()
	if err := m.api.DeleteData(ctx, id); err != nil {
		m.log.Warn("DELETE-DATA-FAILED bot="+logID(id), "error", errorClass(err))
		return
	}
	m.log.Info("DATA-DELETED bot=" + logID(id))
}

// wavPCM gives the samples of a WAV file of 24 kHz mono PCM16, the bot
// output's format, and an error for any other.
func wavPCM(b []byte) ([]int16, error) {
	if len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, errors.New("not a WAV file")
	}
	var pcm []int16
	format := false
	for rest := b[12:]; len(rest) >= 8; {
		id, size := string(rest[:4]), int(binary.LittleEndian.Uint32(rest[4:8]))
		rest = rest[8:]
		if size > len(rest) {
			return nil, errors.New("a chunk runs past the file")
		}
		body := rest[:size]
		switch id {
		case "fmt ":
			if size < 16 || binary.LittleEndian.Uint16(body[0:]) != 1 || binary.LittleEndian.Uint16(body[2:]) != 1 ||
				binary.LittleEndian.Uint32(body[4:]) != botMixedRate || binary.LittleEndian.Uint16(body[14:]) != 16 {
				return nil, errors.New("not 24 kHz mono PCM16")
			}
			format = true
		case "data":
			if !format {
				return nil, errors.New("its samples come before their format")
			}
			pcm = make([]int16, size/2)
			for i := range pcm {
				pcm[i] = int16(binary.LittleEndian.Uint16(body[2*i:]))
			}
		}
		rest = rest[min(size+size%2, len(rest)):]
	}
	if len(pcm) == 0 {
		return nil, errors.New("no samples")
	}
	return pcm, nil
}

// ulawTo24k decodes 8 kHz G.711 μ-law, as ffmpeg's pcm_mulaw writes it, to
// 24 kHz PCM16: each sample, then two steps of a straight line to the next
// one; the last is held.
func ulawTo24k(b []byte) []int16 {
	if len(b) == 0 {
		return nil
	}
	out := make([]int16, 0, 3*len(b))
	for i := range b {
		a, next := int(ulawSample(b[i])), int(ulawSample(b[min(i+1, len(b)-1)]))
		out = append(out, int16(a), int16((2*a+next)/3), int16((a+2*next)/3))
	}
	return out
}

// ulawSample decodes one G.711 μ-law byte (ITU-T G.711, table 2a): 0x80 is
// 32124, 0xFF 0, 0x00 -32124.
func ulawSample(b byte) int16 {
	u := ^b
	magnitude := ((int(u&0x0F) << 3) + 0x84) << ((u >> 4) & 0x07)
	if u&0x80 != 0 {
		return int16(0x84 - magnitude)
	}
	return int16(magnitude - 0x84)
}
