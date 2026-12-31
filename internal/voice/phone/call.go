// Package phone is Ghost Wispr's voice on a phone: the glue between a
// browser page and a voice (GPT-Live or Deepgram's Voice Agent) with the
// function set and the Inbox functions (INFRA-10431 design v3). One call is
// one conversation: the page's microphone is the voice's input, a Speaker is
// its Output's stream, and each function call runs on Functions.
package phone

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// MicRate is the rate of the page's microphone audio: the voices' input.
const MicRate = 16000

// micFrame is the voices' input frame: 20 ms.
const micFrame = MicRate / 50

// micQueue is how many frames of microphone audio wait for the voice: 10 s.
const micQueue = 500

// answerWait bounds a function result's delivery to the voice.
const answerWait = 10 * time.Second

// echoWindow is how long after the voice's words a heard text that repeats
// them counts as its echo (version 2's echo test held 0.3 s past playback;
// the network and the page's buffer add more).
const echoWindow = 2 * time.Second

// echoAt is the share of a heard text's words, in order, that the voice's
// words must hold for the text to count as its echo.
const echoAt = 0.8

// writeGateWait is how long a write call waits for Sami's words to come,
// when none came since the last program note: a transcript can come after
// the call it led to.
const writeGateWait = 1500 * time.Millisecond

// noWrite is a write call's refusal when Sami said nothing since the last
// program note: such a write was not his.
const noWrite = "No write without Sami's own words since the last program note: ask him, and act when he says so."

// noWriteSay is what the voice is told to do after noWrite.
const noWriteSay = "Nothing was written. Ask Sami what he wants, and act when he says so."

// readOnly is a write call's refusal on a voice that gives Sami's words in
// pieces with no end of his turn (TakesWrites): the call only reads.
const readOnly = "This voice only reads: its engine gives Sami's words in pieces, so the program cannot tell when his answer ends, and it makes no write."

// readOnlySay is what the voice is told to do after readOnly.
const readOnlySay = "Tell Sami: this voice only reads, so he can make that change in Dispatch."

// turnAct is a write proposed in Sami's current turn, or committed by his
// yes: its act (w1, …), its kind (the function that proposed it), a
// review's verdict (verdictApprove, verdictChanges), the ask it is on, the
// asks it is on (for a comment those on its issue, for a message those its
// session wrote), and a settled outcome, when one is given instead of the
// act's own state.
type turnAct struct {
	act, kind, verdict, ask, state string
	asks                           []string
}

// on reports whether a is a write on ask.
func (a *turnAct) on(ask string) bool { return a.ask == ask || slices.Contains(a.asks, ask) }

// CallConfig is what one call uses.
type CallConfig struct {
	Voice     voice.Voice
	Functions *Functions
	Audit     *Audit
	// Send sends the page a JSON message (text) or PCM16 audio. It must be
	// safe for concurrent use.
	Send      func(text bool, data []byte) error
	SessionID string
	Seed      voice.Seed
	Logf      func(string, ...any)
}

// Call is one phone call.
type Call struct {
	cfg     CallConfig
	fc      *Conversation
	speaker *Speaker
	out     *audio.Output
	mic     chan audio.Frame
	conv    voice.Conversation
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	remove  func()
	logf    func(string, ...any)
	// engineCuts is set for an engine that cuts its own speech when Sami
	// talks over it, and then reports the speech playing unknown:
	// Deepgram's UserStartedSpeaking. GPT-Live cuts only for the call
	// (onHeard), and a word of its speech can be unknown with no cut at
	// all (one it could not time).
	engineCuts bool
	// writes is set for a voice that gives each of Sami's turns whole
	// (TakesWrites): only such a call is offered writes.
	writes bool

	mu         sync.Mutex
	pcm        []int16 // microphone samples short of a frame
	heard      string  // Sami's words since the voice last spoke
	heardAt    time.Time
	voiceSince bool // the voice spoke since Sami's last words
	speaking   bool
	speech     uint64
	cutSpeech  uint64
	inFlight   int // write calls running
	// turnActs is each write proposed since Sami's last words, or committed
	// by them.
	turnActs    []turnAct
	speechText  map[uint64]string    // what each speech said so far
	speechFirst map[uint64]time.Time // when each speech's first words came
	speechLast  map[uint64]time.Time // when each speech's latest words came
	// speechFrags is each speech's fragments, in the order said, with when
	// each came; fragOutcome is each fragment's delivery, once decided (when:
	// fragDone).
	speechFrags map[uint64][]saidFrag
	fragOutcome map[string]voice.Outcome
	// joined is, of each speech with no start of its own whose words came
	// while another speech played, that speech: its audio joined it (a
	// reply that continues another).
	joined map[uint64]uint64
	// speechStarted is where the audio of each speech that began on the
	// speaker (SpeechStarted) began in its play order (Speaker.Position),
	// speechEnd when each ended, and cutAt when the call cut each for Sami's
	// words: what each played, for the echo check.
	speechStarted map[uint64]int64
	speechEnd     map[uint64]time.Time
	cutAt         map[uint64]time.Time
	// speechEndPos is where the audio of each speech that ended
	// (SpeechEnded) ended in the play order: what the speaker took after,
	// such as a program line, is not its audio.
	speechEndPos map[uint64]int64
	flagged      map[uint64]bool      // speeches the claim check flagged
	skipped      map[uint64]bool      // speeches not checked while a write ran
	fragments    map[string]string    // fragment to text, until delivered
	fragmentAt   map[string]time.Time // when each fragment's words came, until delivered
	// recentSaid is each outcome line the program said (playLine), until
	// when.
	recentSaid  []saidAt
	lastHeardAt time.Time
	// onset is the earliest time the engine reported Sami began to speak
	// (UserSpeechStarted.At) since his last words (onHeard), which take it;
	// onsetUntimed is set when a report since came with no time. They are
	// audited beside his speech run in the microphone audio (timeTurn), and
	// decide nothing. lastTick is the last reading of the call's clock
	// (tickLocked).
	onset, lastTick time.Time
	onsetUntimed    bool
	// micRuns is the speech runs of the page's microphone audio, on the
	// server's clock (micOnset): they time Sami's plain yes (timeTurn).
	// inputLatency is the microphone's input latency the page reported
	// (Latency), which widens the audio window (windowLocked).
	micRuns      *micOnset
	inputLatency time.Duration
	// fragDone is when each fragment's delivery was decided, by the
	// engine's time (Delivered.At), as fragOutcome holds it: a proposal was
	// heard to its end when its last fragment was delivered confirmed.
	fragDone map[string]time.Time
	// lastNoteAt is when the program last told the engine something (an
	// agent's reply, a write's outcome, a correction): words Sami did not
	// say, which a write must not follow without his.
	lastNoteAt time.Time
	// watch is the timer of the watch on Sami's last turn (watchTurn), or
	// nil; watchGen counts the watches armed and ended, so the fire of one
	// that ended does nothing. watchCalls are the voice's calls that came
	// while the watch was armed or held: it is held until each one's result
	// was given, then armed again (releaseWatch), for a call is nothing
	// Sami hears (Sol's eighth review). watchText, watchKind and watchWait
	// are the turn's, to arm it again. answeredAt is when the voice's speech
	// last began: a watch line still waiting to play then is skipped.
	// madeUp is the newest speech that said a proposal the program never
	// made (checkMadeUp).
	watch      *time.Timer
	watchGen   uint64
	watchCalls map[string]bool
	watchText  string
	watchKind  string
	watchWait  time.Duration
	answeredAt time.Time
	madeUp     uint64
	turnAt     time.Time // when the watch last took a turn of Sami's
	firstAudio bool
	closed     bool
	saved      []voice.SeedTurn

	// lines is the outcome lines that wait to play, in their notes' order,
	// and linePlaying is set while playLines plays them (sayOutcome);
	// awaySaid once lineAway was queued (sayAway).
	lineMu      sync.Mutex
	lines       []outcomeSay
	linePlaying bool
	awaySaid    bool
}

// saidAt is a line the program said (playLine), in the echo record until
// at, with the act it is of and its kind: "again" for the line that asks
// Sami to say yes again (sayAgain).
type saidAt struct {
	text, act, kind string
	at              time.Time
}

// saidFrag is one fragment of a speech: its key, its text, and when it came.
type saidFrag struct {
	key, text string
	at        time.Time
}

// pageMessage is one JSON message to the page.
type pageMessage struct {
	Type      string     `json:"type"`
	Text      string     `json:"text,omitempty"`
	Speech    uint64     `json:"speech,omitempty"`
	Fragment  string     `json:"fragment,omitempty"`
	Fragments []string   `json:"fragments,omitempty"`
	Outcome   string     `json:"outcome,omitempty"`
	ID        string     `json:"id,omitempty"`
	Name      string     `json:"name,omitempty"`
	Args      string     `json:"args,omitempty"`
	Status    string     `json:"status,omitempty"`
	Output    string     `json:"output,omitempty"`
	Note      *Note      `json:"note,omitempty"`
	Speaking  *bool      `json:"speaking,omitempty"`
	Engine    string     `json:"engine,omitempty"`
	Queue     []queueRow `json:"queue,omitempty"`
}

type queueRow struct {
	Act     string `json:"act"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	State   string `json:"state"`
	LeftMS  int64  `json:"left_ms"`
	// Waits is what a proposal waits for: "heard", Sami hearing it to its
	// end, or "yes", his yes (confirm mode).
	Waits string `json:"waits,omitempty"`
}

// TakesWrites reports whether voice v gives each of Sami's turns whole and
// says when he begins one (voice.WholeTurns): only then can the program
// tell that a yes, a no or an undo is his whole answer, begun after a
// proposal ended. A voice that gives his words in pieces (GPT-Live) is
// offered no write: it only reads.
func TakesWrites(v voice.Voice) bool {
	w, ok := v.(voice.WholeTurns)
	return ok && w.WholeTurns()
}

// StartCall opens the voice's conversation for a call. A voice that does
// not take writes (TakesWrites) is offered none of the write functions.
func StartCall(ctx context.Context, cfg *CallConfig) (*Call, error) {
	c := &Call{cfg: *cfg, mic: make(chan audio.Frame, micQueue), done: make(chan struct{}),
		engineCuts: cfg.Voice.Engine() == config.VoiceEngineDGAgent, writes: TakesWrites(cfg.Voice),
		speechText: map[uint64]string{}, speechFirst: map[uint64]time.Time{}, speechLast: map[uint64]time.Time{},
		speechFrags: map[uint64][]saidFrag{}, fragOutcome: map[string]voice.Outcome{}, fragDone: map[string]time.Time{}, joined: map[uint64]uint64{},
		speechStarted: map[uint64]int64{}, speechEndPos: map[uint64]int64{}, speechEnd: map[uint64]time.Time{}, cutAt: map[uint64]time.Time{},
		flagged: map[uint64]bool{}, skipped: map[uint64]bool{}, fragments: map[string]string{}, fragmentAt: map[string]time.Time{}, logf: cfg.Logf,
		micRuns: newMicOnset(micRule)}
	if c.logf == nil {
		c.logf = logf
	}
	c.ctx, c.cancel = context.WithCancel(ctx)
	c.speaker = NewSpeaker(cfg.Send)
	c.out = audio.NewOutput(audio.OutputConfig{
		Device: "phone",
		Open: func(string) (audio.PlaybackStream, int, error) {
			c.speaker.reopen()
			return c.speaker, SpeakerRate, nil
		},
	})
	fns := cfg.Functions.Functions()
	if !c.writes {
		fns = slices.DeleteFunc(fns, func(fn tools.Function) bool { return fn.Writes })
		c.logf("phone: the %s voice gives Sami's words in pieces, with no end of his turn, so the call only reads: it is offered no write", cfg.Voice.Engine())
	}
	conv, err := cfg.Voice.Open(c.ctx, &voice.Start{SessionID: cfg.SessionID, Seed: cfg.Seed, Functions: fns, Audio: c.mic, Out: c.out})
	if err != nil {
		c.cancel()
		_ = c.out.Close()
		return nil, err
	}
	c.conv = conv
	// The call's function calls are its own: an id the engine used in an
	// earlier conversation runs here.
	c.fc = cfg.Functions.Conversation()
	// A new conversation holds its playback until its owner releases it
	// (voice.Voice).
	conv.HoldAudio(false)
	c.remove = cfg.Functions.Listen(c.onNote)
	cfg.Audit.Write("", "call_started", map[string]any{"session": cfg.SessionID, "engine": cfg.Voice.Engine(), "writes": c.writes})
	c.page(&pageMessage{Type: "ready", Engine: cfg.Voice.Engine()})
	go c.events()
	go c.ticks()
	return c, nil
}

// Speaker is the call's page speaker.
func (c *Call) Speaker() *Speaker { return c.speaker }

// Done is closed when the call has ended.
func (c *Call) Done() <-chan struct{} { return c.done }

func (c *Call) page(m *pageMessage) {
	data, err := json.Marshal(m)
	if err != nil {
		return
	}
	_ = c.cfg.Send(true, data)
}

// Mic takes PCM16 at MicRate from the page and gives the voice 20 ms frames.
// When the voice falls 10 s behind, the oldest frame is dropped. Each frame
// goes to the speech runs (micOnset) before the voice has it, stamped by
// when its message came: the voice can hear no words the runs have not.
func (c *Call) Mic(data []byte) {
	at := time.Now()
	c.mu.Lock()
	for i := 0; i+1 < len(data); i += 2 {
		c.pcm = append(c.pcm, int16(binary.LittleEndian.Uint16(data[i:])))
	}
	var frames [][]int16
	for len(c.pcm) >= micFrame {
		frame := make([]int16, micFrame)
		copy(frame, c.pcm[:micFrame])
		c.pcm = c.pcm[micFrame:]
		frames = append(frames, frame)
	}
	c.mu.Unlock()
	c.micRuns.take(at, frames)
	for _, pcm := range frames {
		frame := audio.Frame{PCM: pcm, Rate: MicRate, Channels: 1}
		select {
		case c.mic <- frame:
		default:
			select {
			case <-c.mic:
			default:
			}
			select {
			case c.mic <- frame:
			default:
			}
		}
	}
}

// Mute stops or restarts the voice's input. The page sends no microphone
// audio while muted, so its stream starts again on unmute (micOnset.restart).
func (c *Call) Mute(on bool) {
	if !on {
		c.micRuns.restart()
	}
	if err := c.conv.Mute(on); err != nil {
		c.logf("phone: mute: %v", err)
	}
}

// Latency takes the latencies the page reported, in seconds (nil for one
// the browser did not give): the microphone's input latency widens the
// audio window (windowLocked); the output latency, which the page takes off
// its play reports, and the base latency are only audited. A negative, NaN
// or infinite value is ignored.
func (c *Call) Latency(input, output, base *float64) {
	if d, ok := latencyOf(input); ok {
		c.mu.Lock()
		c.inputLatency = d
		c.mu.Unlock()
	}
	ms := func(v *float64) any {
		if d, ok := latencyOf(v); ok {
			return d.Milliseconds()
		}
		return "none"
	}
	c.cfg.Audit.Write("", "page_latency", map[string]any{"input_ms": ms(input), "output_ms": ms(output), "base_ms": ms(base)})
}

// latencyOf is a latency the page reported, in seconds, up to
// pageLatencyMax, and whether it is one.
func latencyOf(v *float64) (time.Duration, bool) {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return 0, false
	}
	return time.Duration(min(*v, pageLatencyMax.Seconds()) * float64(time.Second)), true
}

// windowLocked is how long after the audible end Sami's speech run must
// begin for his plain yes to commit (micOnset.judge): the audio window
// (Functions.audioWait) and the microphone's input latency the page
// reported, up to inputLatencyCap. c.mu is held.
func (c *Call) windowLocked() time.Duration {
	return c.cfg.Functions.audioWait + min(c.inputLatency, inputLatencyCap)
}

// Undo drops the pending proposal, or cancels a write in its undo time,
// from the page's button, and tells the voice.
func (c *Call) Undo(act string) {
	p, err := c.cfg.Functions.PageUndo(act)
	if err != nil {
		c.page(&pageMessage{Type: "warning", Text: err.Error()})
		return
	}
	c.cfg.Audit.Write("", "undone", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "by": "page"})
	c.context("Sami pressed undo on the screen: the " + p.Summary + " on " + p.Title + " was dropped and nothing was sent.")
	c.sendQueue()
}

// context gives the engine a note from the program: words Sami did not
// say, which a write must not follow without his (writeAllowed).
func (c *Call) context(text string) {
	c.mu.Lock()
	c.lastNoteAt = time.Now()
	c.mu.Unlock()
	c.tell(text)
}

// tell gives the engine words from the program about Sami's answer to a
// proposal: they follow his words, and do not count as a note that his
// next request must come after (context).
func (c *Call) tell(text string) {
	ctx, cancel := context.WithTimeout(c.ctx, answerWait)
	defer cancel()
	if err := c.conv.Context(ctx, text); err != nil {
		c.logf("phone: context: %v", err)
	}
}

func (c *Call) events() {
	defer close(c.done)
	defer c.end()
	for {
		var e voice.TalkEvent
		select {
		case <-c.ctx.Done():
			return
		case ev, ok := <-c.conv.Events():
			if !ok {
				return
			}
			e = ev
		}
		switch e.Kind {
		case voice.Heard:
			c.onHeard(&e)
		case voice.Said:
			c.onSaid(&e)
		case voice.Delivered:
			c.onDelivered(&e)
		case voice.SpeechStarted:
			// The stream took the speech's first frame before this came, so
			// the place read here is that frame's or later: what the stream
			// took since counts as before the speech, and fewer of its words
			// count as played, never more.
			began := c.speaker.Position().Queued
			c.mu.Lock()
			c.speaking, c.speech, c.voiceSince = true, e.Speech, true
			c.answeredAt = time.Now()
			c.disarmWatchLocked()
			c.speechStarted[e.Speech] = began
			first := !c.firstAudio
			c.firstAudio = true
			since := time.Since(c.lastHeardAt)
			heard := !c.lastHeardAt.IsZero()
			c.mu.Unlock()
			on := true
			c.page(&pageMessage{Type: "state", Speaking: &on, Speech: e.Speech})
			fields := map[string]any{"speech": e.Speech, "first": first}
			if heard {
				fields["after_heard_ms"] = since.Milliseconds()
			}
			c.cfg.Audit.Write("", "speech_started", fields)
			// Its audio is the voice speaking again: a proposal Sami heard
			// in an earlier speech is dropped (voiceSpoke).
			c.voiceSpoke(e.Speech, -1)
		case voice.UserSpeechStarted:
			// Sami began a turn: the engine's time for it is audited beside
			// his speech run in the microphone audio, which times his yes
			// (timeTurn). It decides nothing: the report comes any time
			// after he began (Sol's seventh review).
			c.mu.Lock()
			switch {
			case e.At.IsZero():
				c.onsetUntimed = true
			case c.onset.IsZero() || e.At.Before(c.onset):
				c.onset = e.At
			}
			c.mu.Unlock()
		case voice.SpeechEnded:
			// A proposal counts as heard when the engine confirms the
			// fragment holding its last words (onDelivered), not here: a
			// speech can end cut, or end before the proposal is said. One
			// whose speech ended short of it, with each fragment delivered,
			// can never be heard, and is dropped (checkHeard).
			//
			// Where its audio ended in the play order bounds what of it
			// played (playedLocked): the Output gives the speaker each frame
			// of a speech before its end is reported, and what the speaker
			// takes after, such as a program line, is not its audio.
			ended := c.speaker.Position().Queued
			c.mu.Lock()
			c.speaking = false
			c.speechEnd[e.Speech] = time.Now()
			c.speechEndPos[e.Speech] = ended
			c.pruneLocked(e.Speech)
			c.mu.Unlock()
			off := false
			c.page(&pageMessage{Type: "state", Speaking: &off, Speech: e.Speech})
			c.checkHeard()
		case voice.Call:
			call := e.Call
			// Registered before it runs: a cancel that comes next stops it,
			// and an id seen before in this conversation is not run again.
			if !c.fc.Begin(c.ctx, call.ID) {
				c.cfg.Audit.Write(call.ID, "call_repeated", map[string]any{"function": call.Name})
				go c.answer(&call, refused("A function call with this id was already run or cancelled."))
				continue
			}
			// A call is nothing Sami hears: the watch on his turn waits
			// for its result, then for the voice's speech (releaseWatch).
			c.holdWatch(call.ID)
			// A worker the functions count: shutdown waits for it before it
			// drops the proposal and sends the queue.
			if !c.cfg.Functions.Go(func() { c.runCall(&call); c.releaseWatch(call.ID) }) {
				r := c.fc.Refuse(&call, "The voice is stopping: nothing was run.", "Tell Sami the voice is stopping and nothing was done.")
				go func() { c.answer(&call, r); c.releaseWatch(call.ID) }()
			}
		case voice.Cancelled:
			// A write the call proposed before the cancel came is taken
			// back: the engine takes no answer of a call it withdrew.
			if p, ok := c.fc.Cancel(e.CallID); ok {
				c.sendQueue()
				go c.context("Program note: a function call was withdrawn, so the " + p.Summary + " on " + p.Title + " was dropped and nothing was sent.")
			}
			c.page(&pageMessage{Type: "cancelled", ID: e.CallID})
		case voice.Err:
			msg := ""
			if e.Err != nil {
				msg = e.Err.Error()
			}
			c.logf("phone: the voice failed: %s", msg)
			c.cfg.Audit.Write("", "voice_error", map[string]any{"error": msg})
			c.page(&pageMessage{Type: "error", Text: msg})
		case voice.Closed:
			msg := ""
			if e.Err != nil {
				msg = e.Err.Error()
			}
			c.cfg.Audit.Write("", "voice_closed", map[string]any{"error": msg})
			c.page(&pageMessage{Type: "closed", Text: msg})
			return
		}
	}
}

func (c *Call) onHeard(e *voice.TalkEvent) {
	text := strings.TrimSpace(e.Text)
	if text == "" {
		return
	}
	c.mu.Lock()
	now := c.tickLocked()
	engine, untimed := c.onset, c.onsetUntimed
	c.onset, c.onsetUntimed = time.Time{}, false
	c.mu.Unlock()
	timing := c.timeTurn(text, now, engine, untimed)
	// Echo is judged next, against the words the voice played (the speech
	// playing now, and those that ended in the last echoWindow) and the
	// program's own lines of that window: a text judged echo is not Sami's,
	// so it is not taken as his words for a write, nor as his answer to a
	// proposal, nor as an undo. Words whose audio never played are not
	// compared: Sami saying them is no echo. The line that asked him to say
	// yes again to the pending proposal is judged on its own (own).
	played := c.speaker.Position().Played
	own := func(s saidAt) bool { return timing.retry && s.kind == "again" && s.act == timing.id }
	c.mu.Lock()
	recent := c.recentSaid
	saidAll := c.playedLocked(now, played)
	c.recentSaid = slices.DeleteFunc(slices.Clone(recent), own)
	said := c.playedLocked(now, played)
	c.recentSaid = recent
	var lines, again []string
	for _, s := range recent {
		switch {
		case now.Sub(s.at) > echoWindow:
		case own(s):
			again = append(again, s.text)
		default:
			lines = append(lines, s.text)
		}
	}
	speaking, speech, cut := c.speaking, c.speech, c.cutSpeech
	c.mu.Unlock()
	// A negation the voice did not say before the same word ("don't
	// approve it") is Sami's.
	echo, share := echoOf(text, said)
	c.page(&pageMessage{Type: "heard", Text: text})
	c.cfg.Audit.Write("", "heard", map[string]any{"text": text, "while_speaking": speaking, "echo_share": share})
	if echo {
		c.cfg.Audit.Write("", "echo_suspect", map[string]any{"text": text, "share": share})
		return
	}
	// A program line can be one word ("Sent."), which echoOf never judges:
	// heard words that are a run of one line's words are that line's echo.
	if lineEcho(text, lines) {
		c.cfg.Audit.Write("", "echo_suspect", map[string]any{"text": text, "why": "a program line's words"})
		return
	}
	// The line that asked Sami to say yes again holds "yes". Words it holds
	// are his when his one speech run began the audio window after the
	// line's audible end (timing.ok), or at or after that end but inside
	// the window: then they are his yes begun too early, which the program
	// asks again for (timing.early; VoiceAgentFull's change 5). A run begun
	// before that end, or none it can place, leaves them the line's echo.
	if againEcho, _ := echoOf(text, saidAll); (againEcho || lineEcho(text, again)) && !timing.ok && !timing.early {
		c.cfg.Audit.Write("", "echo_suspect", map[string]any{"text": text, "why": "the words of the line that asked Sami to say yes again", "timing": timing.why})
		return
	}
	c.mu.Lock()
	if c.voiceSince {
		c.heard, c.voiceSince = "", false
		c.turnActs = nil
	}
	if c.heard == "" {
		c.heardAt = now
	}
	c.heard = strings.TrimSpace(c.heard + " " + text)
	c.lastHeardAt = now
	c.mu.Unlock()
	// Sami talks over the voice: the engine yields by itself (GPT-Live) or
	// cuts its reply (Deepgram's UserStartedSpeaking); what the Output still
	// holds of the speech is taken back too, at once, and the page flushes.
	// A Write the paused page holds does not keep the mixer from it: the
	// cancel frees that Write (Speaker.Interrupt).
	if speaking && speech != cut {
		c.mu.Lock()
		c.cutSpeech = speech
		c.cutAt[speech] = now
		c.mu.Unlock()
		c.out.Cancel(audio.InputVoice)
		c.cfg.Audit.Write("", "barge_in", map[string]any{"speech": speech, "text": text})
	}
	// A turn of Sami's that nothing answers gets a line of the program's
	// (watchTurn). It is judged before the turn is taken, as the taking
	// can drop the proposal it answers; a line the taking plays ends the
	// watch.
	if c.writes {
		c.watchTurn(text)
	}
	// A plain spoken undo ("Undo.", "Don't send it.") takes back the
	// proposal waiting, or the newest write in its undo time, at once: the
	// model's undo call for the same words can come after the undo time
	// ended, and takes nothing more (Functions.spokenUndo). The write it
	// dropped, cancelled or could not take back is one this turn speaks of,
	// as for the undo call (run): the voice's "it already went out" is then
	// no false claim.
	if c.writes && plainUndo(text) {
		if line, act, done := c.cfg.Functions.spokenUndo(c.fc.key, text, now); done {
			if a, ok := c.cfg.Functions.turnActOf(act); ok {
				c.mu.Lock()
				c.turnActs = append(c.turnActs, a)
				c.mu.Unlock()
			}
			c.sendQueue()
			go c.tell(line)
			return
		}
	}
	c.reply(text, now, timing)
}

// yesTiming is how a turn of Sami's was timed against the pending
// proposal's audible end (Call.timeTurn): ok when his plain yes may commit
// it, early when its one speech run began at or after that end but inside
// the audio window (micVerdict.early), retry when that end is the line's
// that asked him to say yes again; id is the proposal, end the audible end
// (zero when unknown), and why what keeps it from committing.
type yesTiming struct {
	ok, early, retry bool
	id, why          string
	end              time.Time
}

// timeTurn times the turn whose words came at now against the pending
// proposal's audible end (audibleEnd), by the speech runs of the
// microphone audio (micOnset.judge), spends those runs, and audits the
// onset event: for each turn, the end, the runs, the window, and the
// engine's time for the turn's start (engine; untimed when a report came
// with no time), which decides nothing.
func (c *Call) timeTurn(text string, now, engine time.Time, untimed bool) yesTiming {
	var t yesTiming
	why := ""
	p, pending := c.cfg.Functions.proposalOf(c.fc.key)
	if pending {
		t.id, t.retry = p.id, p.asked
		t.end, why = c.audibleEnd(&p)
	}
	c.mu.Lock()
	window := c.windowLocked()
	latency := c.inputLatency
	c.mu.Unlock()
	v := c.micRuns.judge(t.end, now, window)
	c.micRuns.spend()
	decision := "no proposal waits"
	switch {
	case !pending:
	case t.end.IsZero():
		t.why = "its audible end is not known: " + why
	case v.ok:
		t.ok = true
	default:
		t.why, t.early = v.why, v.early
	}
	if pending {
		decision = "a yes commits"
		if !t.ok {
			decision = "a yes asks again: " + t.why
		}
	}
	at := func(x time.Time) any {
		if x.IsZero() {
			return "none"
		}
		return x.UTC()
	}
	fields := map[string]any{"text": text, "proposal": "none", "retry": t.retry, "end": at(t.end), "end_why": why, "runs": v.runs,
		"run_start": at(v.start), "window_ms": window.Milliseconds(), "input_latency_ms": "none", "engine_at": at(engine), "decision": decision}
	if pending {
		fields["proposal"] = p.id
	}
	if latency > 0 {
		fields["input_latency_ms"] = latency.Milliseconds()
	}
	if untimed {
		fields["engine_at"] = "untimed"
	}
	c.cfg.Audit.Write("", "onset", fields)
	return t
}

// audibleEnd is the audible end of proposal p, which Sami's plain yes must
// begin the audio window after, or zero and why it is not known. Once he
// was asked to say yes again, it is the line's that asked him: when the
// page played its last loud audio (againEnd), once it was heard to its
// end. Else it is when the page reported it played the last loud audio of
// the speech that holds the proposal's last words (Speaker.lastLoud), by
// its place in the play order: from where the speech began to where it
// ended (SpeechStarted and SpeechEnded; a speech whose audio joined another
// takes that one's).
func (c *Call) audibleEnd(p *heldProposal) (time.Time, string) {
	if p.asked {
		switch {
		case !p.againDone:
			return time.Time{}, "the line that asks again is still to be heard to its end"
		case p.againEnd.IsZero():
			return time.Time{}, "the page's reports did not reach the last loud audio of the line that asked again"
		}
		return p.againEnd, ""
	}
	if !p.heard {
		return time.Time{}, "the proposal was not heard to its end"
	}
	c.mu.Lock()
	s := p.speech
	if _, ok := c.speechStarted[s]; !ok {
		if host, ok := c.joined[s]; ok {
			s = host
		}
	}
	start, started := c.speechStarted[s]
	end, ended := c.speechEndPos[s]
	c.mu.Unlock()
	switch {
	case !started:
		return time.Time{}, "the speech that holds it never began on the speaker"
	case !ended:
		return time.Time{}, "the speech that holds it has not ended"
	}
	loud, ok := c.speaker.lastLoud(end)
	if !ok || loud <= start {
		return time.Time{}, "the speech that holds it had no loud audio"
	}
	at, ok := c.speaker.audibleAt(loud)
	if !ok {
		return time.Time{}, "the page's reports did not reach its last loud audio"
	}
	return at, ""
}

// reply takes Sami's words, judged no echo, timed by timing (timeTurn), as
// his answer to the pending proposal (Functions.replyTo): a plain yes whose
// speech run began the audio window after its audible end commits it; one
// that cannot be timed so has the program ask him to say yes again
// (sayAgain), at most againMost times; other words drop it. The voice is
// told what came of it.
func (c *Call) reply(text string, at time.Time, timing yesTiming) {
	p, ok := c.cfg.Functions.proposalOf(c.fc.key)
	if !ok {
		return
	}
	c.mu.Lock()
	play := c.proposalSaidLocked(p.words, p.lead, p.places, p.unplaced, p.at)
	done := c.voiceDoneLocked(p.at)
	newest := c.speech
	for s := range c.speechFrags {
		newest = max(newest, s)
	}
	for s := range c.speechStarted {
		newest = max(newest, s)
	}
	c.mu.Unlock()
	out := c.cfg.Functions.replyTo(c.fc.key, p.id, text, at, timing, play.said, done)
	if out.committed != "" {
		if a, ok := c.cfg.Functions.turnActOf(out.committed); ok {
			c.mu.Lock()
			c.turnActs = append(c.turnActs, a)
			c.mu.Unlock()
		}
	}
	if out.tell != "" {
		c.sendQueue()
		go c.tell(out.tell)
	}
	if out.again != "" {
		c.sayAgain(p.id, out.again, newest)
	}
}

// sayAgain has the program itself ask Sami to say yes again to proposal
// id, in line (againLines), after the lines queued before it, on the
// chime input like an outcome line (playLine): no speech of the voice's
// can say it in other words, or be cut short of it. from is the newest
// speech of the voice's when it was asked. The line plays only while the
// proposal still waits for it (Functions.againWaits); one that ends before
// it was heard to its end drops the proposal (againFailed). Its timing
// stays the proposal's (Functions.againHeard). A test's silent line counts
// as heard at once, and audible then.
func (c *Call) sayAgain(id, line string, from uint64) {
	pcm := c.cfg.Functions.cfg.Outcomes.clip(line)
	if len(pcm) == 0 {
		now := time.Now()
		c.againHeard(id, now, now, from)
		return
	}
	c.lineMu.Lock()
	c.lines = append(c.lines, outcomeSay{act: id, kind: "again", line: line, pcm: pcm,
		skip: func() string {
			// A line that asks Sami about a proposal replaced, dropped or
			// answered while it waited asks about no proposal (Sol's
			// seventh review).
			if c.cfg.Functions.againWaits(c.fc.key, id) {
				return ""
			}
			return "the proposal it asks about no longer waits for it"
		},
		heard:  func(end, audible time.Time) { c.againHeard(id, end, audible, from) },
		failed: func(why string) { c.againFailed(id, why) }})
	start := !c.linePlaying
	c.linePlaying = true
	c.lineMu.Unlock()
	if start {
		go c.playLines()
	}
}

// againHeard takes the line that asked Sami to say yes again to proposal
// id as heard to its end, at end, with its last loud audio audible at
// audible (Functions.againHeard). A speech of the voice's begun after he
// was asked (after from) that has not ended may say words after the line,
// which his yes could answer: the proposal is dropped, and the voice told.
func (c *Call) againHeard(id string, end, audible time.Time, from uint64) {
	c.mu.Lock()
	open := false
	for s := range c.speechFrags {
		_, ended := c.speechEnd[s]
		open = open || s > from && !ended
	}
	for s := range c.speechStarted {
		_, ended := c.speechEnd[s]
		open = open || s > from && !ended
	}
	c.mu.Unlock()
	if line := c.cfg.Functions.againHeard(c.fc.key, id, end, audible, open); line != "" {
		c.sendQueue()
		go c.tell(line)
	}
}

// againFailed takes the line that asked Sami to say yes again to proposal
// id as ended, for why, before he heard it to its end, while the call is up
// (Sol's seventh review: the proposal waited for it for ever): the proposal
// is dropped (Functions.againFailed), and the voice told.
func (c *Call) againFailed(id, why string) {
	if line := c.cfg.Functions.againFailed(c.fc.key, id, why); line != "" {
		c.sendQueue()
		go c.tell(line)
	}
}

// The kinds of a turn of Sami's that the watch takes (watchTurn).
const (
	turnYes   = "yes"
	turnNo    = "no"
	turnOther = "other"
)

// How long the watch on a turn of Sami's waits: for a plain yes or a plain
// no with nothing waiting, and for any other turn.
const (
	watchNothing = 3 * time.Second
	watchOther   = 6 * time.Second
)

// watchTurn arms the watch on text, a turn of Sami's judged no echo: if no
// speech of the voice's begins and no line of the program's starts before
// it ends (a call holds it until its result was given: releaseWatch),
// the program says one line of its own
// (watchFired). A plain yes with no proposal waiting in the conversation,
// or a plain no with none waiting and no write in its undo time, waits
// watchNothing: a yes or a no that answers the voice's own question is
// answered by the voice first. After a speech that said a proposal the
// program never made (checkMadeUp), either gets its line at once. Any
// other turn waits watchOther. In the recorded calls, 10 of 423 turns got
// no answer within 5 s, and 6 of those waited about a minute in silence
// (WRANGL's count, INFRA-10431).
func (c *Call) watchTurn(text string) {
	fns := c.cfg.Functions
	_, waiting := fns.proposalOf(c.fc.key)
	kind, wait := turnOther, watchOther
	switch {
	case waiting:
	case plainYes(text, anyVerbs):
		kind, wait = turnYes, watchNothing
	case plainNo(text) && !fns.Queue().Queued():
		kind, wait = turnNo, watchNothing
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if kind != turnOther && c.madeUp != 0 && c.madeUp == c.newestSpeechLocked() {
		wait = 0
	}
	c.disarmWatchLocked()
	c.watchText, c.watchKind, c.watchWait = text, kind, wait
	c.turnAt = time.Now()
	c.armWatchLocked()
}

// armWatchLocked arms the watch on the turn watchText, of watchKind, to
// fire watchWait from now; its audit counts the wait from the turn.
// c.mu is held.
func (c *Call) armWatchLocked() {
	gen, armed, text, kind := c.watchGen, c.turnAt, c.watchText, c.watchKind
	c.watch = time.AfterFunc(c.watchWait, func() { c.watchFired(gen, text, kind, armed) })
}

// holdWatch holds the watch on Sami's turn, if one is armed or held, while
// the voice's call id runs: the call itself is nothing he hears.
func (c *Call) holdWatch(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.watch == nil && len(c.watchCalls) == 0 {
		return
	}
	if c.watch != nil {
		c.watch.Stop()
		c.watch = nil
	}
	if c.watchCalls == nil {
		c.watchCalls = map[string]bool{}
	}
	c.watchCalls[id] = true
}

// releaseWatch takes call id off the watch it held, once its result was
// given: when no other call holds it, the watch is armed again, its full
// wait from now, so that a turn the voice answers with a call and then
// with no speech still gets its line (Sol's eighth review, medium). The
// voice's speech, or a new turn of Sami's, ends it as before.
func (c *Call) releaseWatch(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.watchCalls[id] || c.ctx.Err() != nil || c.closed {
		return
	}
	delete(c.watchCalls, id)
	if len(c.watchCalls) == 0 {
		c.armWatchLocked()
	}
}

// disarmWatch ends the watch on Sami's last turn, if one is armed: the
// turn was answered, or the call ended.
func (c *Call) disarmWatch() {
	c.mu.Lock()
	c.disarmWatchLocked()
	c.mu.Unlock()
}

// disarmWatchLocked is disarmWatch with c.mu held. A watch the voice's
// calls hold ends too.
func (c *Call) disarmWatchLocked() {
	if c.watch != nil {
		c.watch.Stop()
		c.watch = nil
	}
	clear(c.watchCalls)
	c.watchGen++
}

// newestSpeechLocked is the newest speech of the voice's the call knows.
// c.mu is held.
func (c *Call) newestSpeechLocked() uint64 {
	newest := c.speech
	for s := range c.speechFrags {
		newest = max(newest, s)
	}
	return newest
}

// watchFired ends watch gen on text, a turn of kind armed at armed, which
// nothing answered: it is audited (turn_unanswered), and its line
// (watchLines) queued on the outcome path, never given to the voice, whose
// words could come back as a turn of Sami's. The line is skipped if the
// voice's speech begins or Sami speaks again before it
// plays. It is no proposal, and makes no write. While a write waits in its
// undo time or is being sent, its own outcome line answers the turn, and
// the watch says nothing.
func (c *Call) watchFired(gen uint64, text, kind string, armed time.Time) {
	c.mu.Lock()
	if gen != c.watchGen || c.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	c.watch = nil
	fired := time.Now()
	c.mu.Unlock()
	if c.cfg.Functions.Queue().inFlight() {
		c.cfg.Audit.Write("", "turn_watch_held", map[string]any{"text": text, "kind": kind, "why": "a write is on its way, and its outcome line answers the turn"})
		return
	}
	line := watchLines[kind]
	c.cfg.Audit.Write("", "turn_unanswered", map[string]any{"text": text, "kind": kind, "line": line, "waited_ms": fired.Sub(armed).Milliseconds()})
	pcm := c.cfg.Functions.cfg.Outcomes.clip(line)
	if len(pcm) == 0 {
		return
	}
	c.queueLine(&outcomeSay{kind: "unanswered", line: line, pcm: pcm, skip: func() string {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case c.answeredAt.After(fired):
			return "the voice answered the turn while the line waited"
		case c.turnAt.After(fired):
			return "Sami spoke again while the line waited"
		}
		return ""
	}})
}

// numberWord is a word of a number as the program says one (spokenNumber).
const numberWord = `(?:zero|one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|thirteen|fourteen|fifteen|sixteen|` +
	`seventeen|eighteen|nineteen|twenty|thirty|forty|fifty|sixty|seventy|eighty|ninety|hundred|thousand)`

// proposalMarkers are words only a proposal in the program's form says:
// its number ("Proposal ten."), and the question or the undo time that
// ends it (Functions.ending).
var proposalMarkers = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bproposal\s+(?:\d+|` + numberWord + `(?:[\s-]+` + numberWord + `)*)\s*[.:]`),
	regexp.MustCompile(`(?i)\bdo you want it (?:sent|deleted|withdrawn)\?`),
	regexp.MustCompile(`(?i)\bsay undo within\b`),
}

// checkMadeUp checks what speech said so far, with no proposal waiting in
// the conversation, for a proposal the program never made: words of a
// proposal's form (proposalMarkers) that no sentence of a proposal made in
// the last half hour (Functions.sentences) holds there, as the words
// around them show. One is audited (proposal_unregistered), the voice is
// told, and a plain yes or no after it gets its line at once (watchTurn).
// Nothing it said can be committed: only a proposal the program made can.
// A live call had this: the voice said "Proposal ten. … Do you want it
// sent?" and never called review (WRANGL, INFRA-10431).
func (c *Call) checkMadeUp(speech uint64) {
	if !c.writes {
		return
	}
	c.mu.Lock()
	text, flagged := c.speechText[speech], c.madeUp >= speech
	c.mu.Unlock()
	if flagged {
		return
	}
	if _, waiting := c.cfg.Functions.proposalOf(c.fc.key); waiting {
		return
	}
	if !saysMadeUp(text, c.cfg.Functions.sentences()) {
		return
	}
	c.mu.Lock()
	if c.madeUp >= speech {
		c.mu.Unlock()
		return
	}
	c.madeUp = speech
	c.mu.Unlock()
	c.cfg.Audit.Write("", "proposal_unregistered", map[string]any{"speech": speech, "text": text})
	go c.context("Program note: You said a proposal the program never made: nothing is waiting, and nothing will be sent. To propose, call the function.")
}

// saysMadeUp reports whether text holds words of a proposal's form
// (proposalMarkers) that none of sentences, the words of the proposals
// made, holds there: a run of text's words that covers the marker's words
// and is a sentence's words from its first, whole or, at the end of text,
// cut short (a speech still saying it).
func saysMadeUp(text string, sentences [][]string) bool {
	ws := normWords(text)
	firstFrom := func(p int) int {
		i := 0
		for i < len(ws) && ws[i].start < p {
			i++
		}
		return i
	}
	covered := func(a, b int) bool {
		for _, s := range sentences {
			for i := 0; i <= a && i < len(ws); i++ {
				k := min(len(s), len(ws)-i)
				if i+k < b {
					continue
				}
				match := true
				for j := range k {
					if ws[i+j].text != s[j] {
						match = false
						break
					}
				}
				if match {
					return true
				}
			}
		}
		return false
	}
	for _, re := range proposalMarkers {
		for _, m := range re.FindAllStringIndex(text, -1) {
			if a, b := firstFrom(m[0]), firstFrom(m[1]); b > a && !covered(a, b) {
				return true
			}
		}
	}
	return false
}

// proposalPlay is what the voice's speeches did with a proposal's words:
// began them (a speech after the proposal held its number: begun), said
// them whole, with its quoted texts exact (said), and Sami heard them to
// their end (heard), in speech speech, whose fragment last (its index)
// held their last word; more is set when that speech said words after
// them. at is when Sami heard them to their end: the latest delivery of
// their fragments, by the engine's time (fragDone). lost is why Sami can
// never hear them to their end, or "": each speech that began them was
// cut, or ended before it said them whole, and none may still give them.
type proposalPlay struct {
	said, heard, begun bool
	speech             uint64
	last               int
	more               bool
	at                 time.Time
	lost               string
}

// Why a proposal Sami can never hear to its end is dropped
// (proposalPlay.lost).
const (
	lostCut   = "the voice's speech of it was cut or not confirmed played, so Sami could not hear it to its end"
	lostEnded = "the voice's speech ended before it said the whole proposal"
)

// proposalSaidLocked is what a speech that began after at did with words,
// a proposal's, the first lead of which are its number, which must come
// whole and in order, with each of its quoted texts said exactly at each of
// places, its places in the proposal (holdsPlaces); unplaced says a quoted
// text is nowhere in the proposal, so its words are never said whole.
// Sami heard them when every fragment from the one that holds their first
// word to the one that holds their last was delivered confirmed. A
// confirmation that came before its fragment's words were known never
// counts (onDelivered records none), and words split across fragments map
// to the fragment that holds their last byte. A fragment delivered held or
// unknown is never played whole, and a speech that ended with each of its
// fragments delivered gives no more (speechDoneLocked): when every speech
// that began the words is one of those, they are lost. c.mu is held.
func (c *Call) proposalSaidLocked(words []string, lead int, places []spanPlace, unplaced bool, at time.Time) proposalPlay {
	var play proposalPlay
	if len(words) == 0 {
		return play
	}
	lead = min(max(lead, 1), len(words))
	open, cut := false, false
	for _, s := range slices.Sorted(maps.Keys(c.speechFrags)) {
		frags := c.speechFrags[s]
		var text strings.Builder
		ends := make([]int, len(frags)) // where each fragment ends in text
		for i := range frags {
			text.WriteString(frags[i].text)
			ends[i] = text.Len()
		}
		full := text.String()
		ws := normWords(full)
		done := c.speechDoneLocked(s)
		for k := 0; k+lead <= len(ws); k++ {
			if !runAt(ws, k, words[:lead]) {
				continue
			}
			first, _ := slices.BinarySearch(ends, ws[k].start+1)
			if frags[first].at.Before(at) {
				continue
			}
			play.begun = true
			end := k + len(words) - 1
			if !runAt(ws, k, words) || unplaced || !holdsPlaces(full, ws, k, places) {
				// Its number alone so far: the rest may still come, unless
				// the speech is done, or a fragment from its number on was
				// delivered held or unknown, which it can never be heard
				// past (Sol's sixth review: a cut prefix waited for an end
				// of its speech that a joined reply never reports).
				held := false
				for i := first; i < len(frags); i++ {
					if o := c.fragOutcome[frags[i].key]; o != 0 && o != voice.OutcomeConfirmed {
						held = true
					}
				}
				cut = cut || held
				open = open || !done && !held
				continue
			}
			play.said = true
			last, _ := slices.BinarySearch(ends, ws[end].end)
			last = min(last, len(frags)-1)
			whole, lost := true, false
			for i := first; i <= last; i++ {
				switch c.fragOutcome[frags[i].key] {
				case voice.OutcomeConfirmed:
				case 0:
					whole = false
				default:
					whole, lost = false, true
				}
			}
			switch {
			case whole:
				var heardAt time.Time
				for i := first; i <= last; i++ {
					if d := c.fragDone[frags[i].key]; d.After(heardAt) {
						heardAt = d
					}
				}
				return proposalPlay{said: true, heard: true, begun: true, speech: s, last: last, more: end+1 < len(ws), at: heardAt}
			case lost:
				cut = true
			default:
				open = open || !done
			}
		}
	}
	switch {
	case !play.begun || open:
	case cut:
		play.lost = lostCut
	default:
		play.lost = lostEnded
	}
	return play
}

// runAt reports whether ws holds want from its k-th word on.
func runAt(ws []wordAt, k int, want []string) bool {
	if k+len(want) > len(ws) {
		return false
	}
	for j := range want {
		if ws[k+j].text != want[j] {
			return false
		}
	}
	return true
}

// speechDoneLocked reports whether speech s ended and each of its
// fragments was delivered: none of its words can still be confirmed
// played, and no more of them come. c.mu is held.
func (c *Call) speechDoneLocked(s uint64) bool {
	if _, ended := c.speechEnd[s]; !ended {
		return false
	}
	for _, f := range c.speechFrags[s] {
		if _, waiting := c.fragments[f.key]; waiting {
			return false
		}
	}
	return true
}

// voiceDoneLocked reports whether a speech the voice began at or after at
// has ended: the voice had its turn after a proposal made then. c.mu is
// held.
func (c *Call) voiceDoneLocked(at time.Time) bool {
	for s, first := range c.speechFirst {
		if _, ended := c.speechEnd[s]; ended && !first.Before(at) {
			return true
		}
	}
	return false
}

// checkHeard takes the pending proposal as heard once Sami heard its
// words whole (proposalSaidLocked): in confirm mode his next turn answers
// it, in at-once mode its undo time starts. In confirm mode, when the
// voice already said more after it (words after it in its speech, or a
// later speech), it is dropped instead: a yes could answer those words.
// Once the voice began it, a drop tells Sami (proposalBegun); a proposal
// he can never hear to its end is dropped at once, in both modes
// (proposalLost), and the voice is told. It runs on each of the voice's
// words, each delivery and each end of a speech.
func (c *Call) checkHeard() {
	p, ok := c.cfg.Functions.proposalOf(c.fc.key)
	if !ok || p.heard {
		return
	}
	c.mu.Lock()
	play := c.proposalSaidLocked(p.words, p.lead, p.places, p.unplaced, p.at)
	after := play.heard && (play.more || c.laterSpeechLocked(play.speech))
	var now time.Time
	if play.heard {
		// Heard to its end when its last fragment was delivered, by the
		// engine's time. Sami's yes is timed from when the page played its
		// last loud audio instead (audibleEnd).
		if now = play.at; now.IsZero() {
			now = c.tickLocked()
		}
	}
	c.mu.Unlock()
	if play.begun && !p.begun {
		c.cfg.Functions.proposalBegun(c.fc.key, p.id)
	}
	var line string
	switch {
	case play.heard:
		line = c.cfg.Functions.proposalHeard(c.fc.key, p.id, now, play.speech, play.last, after)
	case play.lost != "":
		line = c.cfg.Functions.proposalLost(c.fc.key, p.id, play.lost)
	default:
		return
	}
	c.sendQueue()
	if line != "" {
		go c.tell(line)
	}
}

// laterSpeechLocked reports whether the voice began a speech after speech
// s: words of it came, or its audio began. c.mu is held.
func (c *Call) laterSpeechLocked(s uint64) bool {
	for x := range c.speechFrags {
		if x > s {
			return true
		}
	}
	for x := range c.speechStarted {
		if x > s {
			return true
		}
	}
	return false
}

// voiceSpoke takes words of the voice's in fragment frag (its index; -1
// for the start of the speech's audio) of speech speech: in confirm mode
// they drop a proposal Sami heard before them (Functions.voiceAfter), and
// the voice is told.
func (c *Call) voiceSpoke(speech uint64, frag int) {
	if line := c.cfg.Functions.voiceAfter(c.fc.key, speech, frag); line != "" {
		c.sendQueue()
		go c.tell(line)
	}
}

// tickLocked is the call's clock: now, but always after the time it gave
// last, so that two events the call takes in order never share a time (a
// proposal heard, and the start of Sami's next turn). c.mu is held.
func (c *Call) tickLocked() time.Time {
	now := time.Now()
	if !now.After(c.lastTick) {
		now = c.lastTick.Add(time.Nanosecond)
	}
	c.lastTick = now
	return now
}

// playedLocked is what the voice played that heard words can be the echo
// of now, with the page at played in the speaker's play order
// (Speaker.Position). Of each speech whose audio began on the speaker
// (SpeechStarted), while it plays and for echoWindow after it ended or
// after its words came, whichever is later, it holds the words that came
// before the call cut it for Sami (barge-in) and that were not held back:
// each fragment the engine confirmed played, whole, and of the others,
// undecided or unknown, only the words that the speech's audio played so
// far can hold (echoRunes), counted from the start of the speech's text.
// That audio runs from where the speech began to played, to where it
// ended (SpeechEnded: what the speaker took after, such as a program line,
// is not its audio), or to where a later speech began, whichever comes
// first: a flush gives the places of what it took back to what comes
// after, so a later start can lie before an earlier one. Of a speech whose
// audio has no start of its own because it joined the speech playing when
// its words came (joined: a reply that continues another, whose audio the
// Output joins to the speech playing), it holds each fragment the engine
// confirmed played, for echoWindow after it was confirmed or after its
// words came, whichever is later; no start places what of its other words
// played, so they are not held. It holds too the outcome lines the program
// said (playLine). Words of a speech whose audio never began and joined
// none, that came after its cut, or that its played audio cannot hold never
// played. A speech's fragments join as the engine split them (a word can be
// two fragments), speeches with a space. c.mu is held.
func (c *Call) playedLocked(now time.Time, played int64) string {
	starts := slices.Sorted(maps.Keys(c.speechStarted))
	until := make(map[uint64]int64, len(starts))
	bound := played
	for i := len(starts) - 1; i >= 0; i-- {
		s := starts[i]
		until[s] = bound
		if end, ended := c.speechEndPos[s]; ended {
			until[s] = min(until[s], end)
		}
		bound = min(bound, c.speechStarted[s])
	}
	var parts []string
	for _, s := range slices.Sorted(maps.Keys(c.speechFrags)) {
		room := 0
		start, started := c.speechStarted[s]
		_, joined := c.joined[s]
		if started {
			room = echoRunes(until[s] - start)
		}
		playing := c.speaking && s == c.speech
		end, ended := c.speechEnd[s]
		cutAt, cut := c.cutAt[s]
		var b strings.Builder
		for _, f := range c.speechFrags[s] {
			heard, left := echoPrefix(f.text, room)
			room = left
			at := f.at
			if ended && end.After(at) {
				at = end
			}
			if decided := c.fragDone[f.key]; !started && decided.After(at) {
				at = decided
			}
			outcome := c.fragOutcome[f.key]
			switch {
			case cut && f.at.After(cutAt) || outcome == voice.OutcomeHeld || !playing && now.Sub(at) > echoWindow:
				b.WriteByte(' ')
			case outcome == voice.OutcomeConfirmed && (started || joined):
				b.WriteString(f.text)
			default:
				b.WriteString(heard)
				if len(heard) < len(f.text) {
					b.WriteByte(' ')
				}
			}
		}
		parts = append(parts, b.String())
	}
	for _, s := range c.recentSaid {
		if now.Sub(s.at) <= echoWindow {
			parts = append(parts, s.text)
		}
	}
	return strings.Join(parts, " ")
}

// pruneLocked forgets the speeches more than 20 before speech s. c.mu is
// held.
func (c *Call) pruneLocked(s uint64) {
	old := func(x uint64) bool { return x+20 < s }
	for x := range c.speechLast {
		if old(x) {
			delete(c.speechLast, x)
			delete(c.speechFirst, x)
		}
	}
	for x, frags := range c.speechFrags {
		if old(x) {
			for _, f := range frags {
				delete(c.fragOutcome, f.key)
				delete(c.fragDone, f.key)
			}
			delete(c.speechFrags, x)
		}
	}
	maps.DeleteFunc(c.speechStarted, func(x uint64, _ int64) bool { return old(x) })
	maps.DeleteFunc(c.speechEnd, func(x uint64, _ time.Time) bool { return old(x) })
	maps.DeleteFunc(c.cutAt, func(x uint64, _ time.Time) bool { return old(x) })
	maps.DeleteFunc(c.speechEndPos, func(x uint64, _ int64) bool { return old(x) })
	maps.DeleteFunc(c.joined, func(x, _ uint64) bool { return old(x) })
}

func (c *Call) onSaid(e *voice.TalkEvent) {
	now := time.Now()
	c.mu.Lock()
	c.voiceSince = true
	if e.Fragment != "" {
		c.fragments[e.Fragment] = e.Text
		c.fragmentAt[e.Fragment] = now
	}
	c.speechFrags[e.Speech] = append(c.speechFrags[e.Speech], saidFrag{key: e.Fragment, text: e.Text, at: now})
	idx := len(c.speechFrags[e.Speech]) - 1
	c.speechText[e.Speech] += e.Text
	c.speechLast[e.Speech] = now
	if _, ok := c.speechFirst[e.Speech]; !ok {
		c.speechFirst[e.Speech] = now
	}
	// Words of a speech with no start of its own are of a reply that
	// continues another: the Output joins its audio to that reply's
	// (playedLocked). The engine names that reply where it knows it
	// (Continues: dgagent's speech.cont), as words can come before any
	// audio began (Sol's seventh review); else words that come while
	// another speech plays are taken as its continuation (GPT-Live).
	if _, started := c.speechStarted[e.Speech]; !started {
		if _, ok := c.joined[e.Speech]; !ok {
			switch {
			case e.Continues != 0 && e.Continues != e.Speech:
				c.joined[e.Speech] = e.Continues
			case c.speaking && c.speech != e.Speech:
				c.joined[e.Speech] = c.speech
			}
		}
	}
	c.mu.Unlock()
	c.page(&pageMessage{Type: "said", Text: e.Text, Speech: e.Speech, Fragment: e.Fragment})
	c.checkClaim(e.Speech)
	c.checkMadeUp(e.Speech)
	// The voice may have begun the pending proposal (checkHeard). Words
	// after one Sami heard drop it (voiceSpoke); marks alone are no words.
	c.checkHeard()
	if len(normWords(e.Text)) > 0 {
		c.voiceSpoke(e.Speech, idx)
	}
}

// checkClaim checks what a speech said so far against the record. While a
// write runs, its outcome is not known yet: the speech is checked again
// when the last write running ends.
func (c *Call) checkClaim(speech uint64) {
	c.mu.Lock()
	if c.flagged[speech] {
		c.mu.Unlock()
		return
	}
	if c.inFlight > 0 {
		c.skipped[speech] = true
		c.mu.Unlock()
		return
	}
	text := c.speechText[speech]
	acts := slices.Clone(c.turnActs)
	c.mu.Unlock()
	// A proposal the voice says is no claim: its words are the server's.
	text = stripSentences(text, c.cfg.Functions.sentences())
	f := c.claimFaultOf(text, acts)
	if f.why == "" {
		return
	}
	c.mu.Lock()
	if c.flagged[speech] {
		c.mu.Unlock()
		return
	}
	c.flagged[speech] = true
	c.mu.Unlock()
	c.cfg.Audit.Write("", "false_claim", map[string]any{"speech": speech, "text": text, "why": f.why})
	c.page(&pageMessage{Type: "warning", Text: f.warn + f.why})
	if f.queued {
		go c.context("Correction from the program: you said it was sent, but " + f.why + " " + f.tell)
		return
	}
	go c.context("Correction from the program: you said that something was posted, sent, answered, approved or declined, but " + f.why + " " + f.tell)
}

// claimFault is why a claim of a write does not hold, what the page shows
// before it (warn), what the voice must tell Sami instead (tell), and
// whether the write it speaks of is still on its way: proposed, queued or
// being sent.
type claimFault struct {
	why, warn, tell string
	queued          bool
}

// notDone is a claim of a write that was not made: Sami is told so.
func notDone(why string) claimFault {
	return claimFault{why: why, warn: "The voice said something was done that was not: ", tell: "Tell Sami plainly at once that it was not done, and ask what he wants."}
}

// falseClaim says why text claims a write that the record does not hold,
// or "". acts are the writes proposed since Sami's last words, or committed
// by them. A claim that names an ask (by its names, or an option only it
// has) holds only when a write on that ask was made. A claim that a write
// was sent holds only when every write it can speak of (by its words'
// kind, and by the asks it names) settled sent; queued is set when one of
// them is still on its way.
func (c *Call) falseClaim(text string, acts []turnAct) (why string, queued bool) {
	f := c.claimFaultOf(text, acts)
	return f.why, f.queued
}

// optionAsks are the asks whose option text names, of the options only
// one ask has: "Approve", which every approval lists, names none.
func optionAsks(text string, labels map[string][]string) []string {
	t := " " + norm(text) + " "
	holders := map[string]int{}
	clean := func(l string) string { return norm(strings.ReplaceAll(strings.ToLower(l), "(recommended)", "")) }
	for _, ls := range labels {
		for _, l := range ls {
			holders[clean(l)]++
		}
	}
	var out []string
	for ask, ls := range labels {
		for _, l := range ls {
			if n := clean(l); len(n) >= 4 && holders[n] == 1 && strings.Contains(t, " "+n+" ") && !slices.Contains(out, ask) {
				out = append(out, ask)
			}
		}
	}
	return out
}

// claimClause splits a claim into its clauses, at punctuation and at the
// words that join two.
var claimClause = regexp.MustCompile(`(?i)[.;!?,]+|\s+(?:and|but|while|then)\s+`)

// askClaim is what one clause of a claim says of an ask it names: the
// kinds of write (claimKinds) and the verdicts (claimVerdicts) it pairs
// with that ask.
type askClaim struct {
	kinds, verdicts []string
}

// askClaims are, for each ask text's claim names (named), what each clause
// that names it says of it: the kinds and the verdicts of that clause, or,
// when it names none, of the clause before it, else the clause after it.
// An ask no one clause names takes one of every kind and verdict of the
// claim, as does a clause whose neighbours name none. Each clause stays a
// claim of its own, which a write must hold: "I approved the release
// checklist, then requested changes on the release checklist" is two
// (Sol's sixth review: a claim's verdicts were pooled across the asks it
// names, so swapped verdicts passed; Sol's seventh: a comment fitted any
// verdict; Sol's eighth: one ask's verdicts were pooled, so one sent
// verdict held both clauses).
func (c *Call) askClaims(text string, named []string, labels map[string][]string) map[string][]askClaim {
	fns := c.cfg.Functions
	parts := claimClause.Split(text, -1)
	asks := make([][]string, len(parts))
	kinds, verdicts := make([][]string, len(parts)), make([][]string, len(parts))
	for i, part := range parts {
		asks[i] = fns.NamedAsks(part)
		for _, ask := range optionAsks(part, labels) {
			if !slices.Contains(asks[i], ask) {
				asks[i] = append(asks[i], ask)
			}
		}
		kinds[i], verdicts[i] = claimKinds(part), claimVerdicts(part)
	}
	near := func(of [][]string, i int) []string {
		v := of[i]
		if len(v) == 0 && i > 0 {
			v = of[i-1]
		}
		if len(v) == 0 && i+1 < len(parts) {
			v = of[i+1]
		}
		return v
	}
	allKinds, allVerdicts := claimKinds(text), claimVerdicts(text)
	out := map[string][]askClaim{}
	for i := range parts {
		k, v := near(kinds, i), near(verdicts, i)
		if len(k) == 0 {
			k = allKinds
		}
		if len(v) == 0 {
			v = allVerdicts
		}
		for _, ask := range asks[i] {
			out[ask] = append(out[ask], askClaim{kinds: k, verdicts: v})
		}
	}
	for _, ask := range named {
		if len(out[ask]) == 0 {
			out[ask] = []askClaim{{kinds: allKinds, verdicts: allVerdicts}}
		}
	}
	return out
}

// claimFaultOf is falseClaim with what the voice must tell Sami: that the
// write was not done, that it is still on its way, or, when Dispatch gave
// no clear answer for one of the writes the claim speaks of, that it may
// or may not have reached Dispatch, never that it was not done.
func (c *Call) claimFaultOf(text string, acts []turnAct) claimFault {
	fns := c.cfg.Functions
	labels := fns.Labels()
	var all []string
	for _, l := range labels {
		all = append(all, l...)
	}
	sent := ClaimsSent(text)
	if !sent && !ClaimsWrite(text, all) {
		return claimFault{}
	}
	if len(acts) == 0 {
		return notDone("no write was made since Sami last spoke.")
	}
	named := fns.NamedAsks(text)
	for _, ask := range optionAsks(text, labels) {
		if !slices.Contains(named, ask) {
			named = append(named, ask)
		}
	}
	// A write is the one a claim speaks of on an ask only when its kind is
	// one the claim's words name for that ask, when they name one, and,
	// for a review, its verdict is one they name for it: "I approved it"
	// is false of a request for changes, and of a comment. Each clause
	// that names an ask is a claim of its own on it, which some write on
	// it must hold (askClaims), the kind and the verdict together. A turn
	// act that gives no verdict is read from its act's record, as its
	// state is.
	verdicts := claimVerdicts(text)
	perAsk := c.askClaims(text, named, labels)
	fits := func(a *turnAct, kinds, verdicts []string) bool {
		if len(kinds) > 0 && !slices.Contains(kinds, a.kind) {
			return false
		}
		if a.kind != "review" || len(verdicts) == 0 {
			return true
		}
		v := a.verdict
		if v == "" && a.act != "" {
			v = fns.verdictOf(a.act)
		}
		return slices.Contains(verdicts, v)
	}
	// fitsAsk reports whether a is on ask and holds one of the claims on
	// it, which is what makes it a write the claim speaks of.
	fitsAsk := func(a *turnAct, ask string) bool {
		return a.on(ask) && slices.ContainsFunc(perAsk[ask], func(cl askClaim) bool { return fits(a, cl.kinds, cl.verdicts) })
	}
	for _, ask := range named {
		on := false
		for i := range acts {
			on = on || acts[i].on(ask)
		}
		if !on {
			return notDone("nothing was written on " + fns.titleOf(ask) + " since Sami last spoke.")
		}
		for _, cl := range perAsk[ask] {
			held := false
			for i := range acts {
				held = held || acts[i].on(ask) && fits(&acts[i], cl.kinds, cl.verdicts)
			}
			if !held {
				return notDone("the write made on " + fns.titleOf(ask) + " since Sami last spoke is not what was said.")
			}
		}
	}
	if !sent {
		return claimFault{}
	}
	kinds := claimKinds(text)
	var states []string
	for i := range acts {
		a := &acts[i]
		// With asks named, an act counts when it is on one of them and
		// fits that ask's kinds and verdicts; with none, when it fits the
		// claim's.
		if len(named) > 0 && !slices.ContainsFunc(named, func(ask string) bool { return fitsAsk(a, ask) }) ||
			len(named) == 0 && !fits(a, kinds, verdicts) {
			continue
		}
		state := a.state
		if state == "" {
			state = fns.ActState(a.act)
		}
		states = append(states, state)
	}
	if len(states) == 0 {
		return notDone("no write of what it named was made since Sami last spoke.")
	}
	switch {
	case slices.Contains(states, StateUnknown):
		return claimFault{why: "Dispatch gave no clear answer, so it may or may not have reached Dispatch: Sami must check it there.",
			warn: "The voice said it was done; ",
			tell: "Tell Sami plainly at once that it may or may not have reached Dispatch, and that he should check it there. Do not say that it was done, or that it was not."}
	case slices.Contains(states, StateFailed):
		return notDone("the write failed: nothing was made.")
	case slices.Contains(states, StateCancelled):
		return notDone("the write was cancelled: nothing was sent.")
	case slices.Contains(states, StateDropped):
		return notDone("the proposal was dropped: nothing was sent.")
	}
	for _, state := range states {
		switch state {
		case StateSent:
		case StateProposed:
			return claimFault{why: "it is only proposed, not sent: nothing leaves before Sami has heard the whole proposal, and the program's outcome line says when it was sent.",
				warn: "The voice said it was sent; ", tell: "Tell Sami plainly in one sentence that it is not sent yet.", queued: true}
		case StateSending:
			return claimFault{why: "it is being sent now, and Dispatch has not answered yet.",
				warn: "The voice said it was sent; ", tell: "Tell Sami plainly in one sentence that it is being sent, and that you will tell him when Dispatch answers.", queued: true}
		default:
			return claimFault{why: "it is queued, not sent yet: it leaves when its undo time ends, unless Sami says undo.",
				warn: "The voice said it was sent; ", tell: "Tell Sami plainly in one sentence that it is queued and not sent yet.", queued: true}
		}
	}
	return claimFault{}
}

func (c *Call) onDelivered(e *voice.TalkEvent) {
	outcome := "unknown"
	switch e.Outcome {
	case voice.OutcomeConfirmed:
		outcome = "confirmed"
	case voice.OutcomeHeld:
		outcome = "held"
	}
	frags := e.Fragments
	if len(frags) == 0 && e.Fragment != "" {
		frags = []string{e.Fragment}
	}
	paused := c.speaker.Paused()
	c.mu.Lock()
	at := e.At
	if at.IsZero() {
		at = c.tickLocked()
	}
	// The engine cut the speech playing (engineCuts) while the page paused
	// for Sami: the engine's cancel interrupts the Speaker's waiting Write
	// (the Output's InterruptiblePlaybackStream), and the call records the
	// cut here for the echo check and the audit.
	engineCut := c.engineCuts && e.Outcome == voice.OutcomeUnknown && paused &&
		e.Speech != 0 && c.speaking && e.Speech == c.speech && c.cutSpeech != e.Speech
	if engineCut {
		c.cutSpeech = e.Speech
		c.cutAt[e.Speech] = time.Now()
	}
	var texts []string
	for _, f := range frags {
		// A delivery of a fragment whose words are not known yet is not
		// recorded: it cannot tell what Sami heard (Sol's finding 8).
		if _, ok := c.fragments[f]; ok {
			c.fragOutcome[f] = e.Outcome
			c.fragDone[f] = at
		}
		texts = append(texts, c.fragments[f])
		delete(c.fragments, f)
		delete(c.fragmentAt, f)
	}
	text := strings.Join(texts, "")
	c.mu.Unlock()
	if engineCut {
		c.cfg.Audit.Write("", "engine_cut", map[string]any{"speech": e.Speech, "why": "the engine reported the speech playing unknown while the page paused for Sami"})
	}
	c.page(&pageMessage{Type: "delivered", Fragments: frags, Outcome: outcome, Speech: e.Speech})
	if strings.TrimSpace(text) != "" {
		c.cfg.Audit.Write("", "said_"+outcome, map[string]any{"speech": e.Speech, "text": text})
	}
	// Each delivery is checked against the pending proposal: a confirmed
	// one may complete it, a held or unknown one make it lost.
	c.checkHeard()
}

// samiSpokeLast reports whether Sami's own words came after the last
// program note.
func (c *Call) samiSpokeLast() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.heard != "" && c.lastHeardAt.After(c.lastNoteAt)
}

// writeAllowed reports whether a write call may run: Sami spoke after the
// last program note, waiting writeGateWait for his words to come. A write
// in a turn the program's words began (an agent's reply, a write's
// outcome) is not his.
func (c *Call) writeAllowed() bool {
	deadline := time.Now().Add(writeGateWait)
	for !c.samiSpokeLast() {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-c.ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return true
}

func (c *Call) runCall(call *tools.Call) {
	writes := c.cfg.Functions.Writes(call.Name)
	// A voice that only reads is offered no write; one it calls anyway is
	// refused before the write gate waits for Sami's words.
	reading := writes && !c.writes
	allowed := !writes || reading || c.writeAllowed()
	c.mu.Lock()
	call.Heard, call.HeardFrom, call.HeardTo = c.heard, c.heardAt, c.lastHeardAt
	call.SessionID = c.cfg.SessionID
	call.At = time.Now()
	c.mu.Unlock()
	c.page(&pageMessage{Type: "call", ID: call.ID, Name: call.Name, Args: cut(string(call.Args), 300)})
	if reading || !allowed {
		why, say := noWrite, noWriteSay
		if reading {
			why, say = readOnly, readOnlySay
		}
		r := c.fc.Refuse(call, why, say)
		c.page(&pageMessage{Type: "result", ID: call.ID, Name: call.Name, Status: string(r.Status), Output: cut(r.Output, 400)})
		c.answer(call, r)
		return
	}
	if writes {
		c.mu.Lock()
		c.inFlight++
		c.mu.Unlock()
	}
	r := c.fc.Run(c.ctx, call)
	var recheck []uint64
	if writes {
		// The write the result names is one Sami's turn speaks of: the one
		// it proposed, or the one an undo dropped, cancelled or could not
		// take back ("the answer already went out" is then no false claim).
		a, made := turnAct{}, false
		if id := actOf(r); id != "" {
			a, made = c.cfg.Functions.turnActOf(id)
		}
		c.mu.Lock()
		c.inFlight--
		if made {
			c.turnActs = append(c.turnActs, a)
		}
		if c.inFlight == 0 {
			for s := range c.skipped {
				recheck = append(recheck, s)
			}
			clear(c.skipped)
		}
		c.mu.Unlock()
	}
	c.page(&pageMessage{Type: "result", ID: call.ID, Name: call.Name, Status: string(r.Status), Output: cut(r.Output, 400)})
	if writes {
		c.sendQueue()
	}
	// What was said while the write ran is checked now its outcome is known.
	for _, s := range recheck {
		c.checkClaim(s)
	}
	c.answer(call, r)
}

// actOf is the act a write's result names, or "".
func actOf(r tools.Result) string {
	var out struct {
		Act string `json:"act"`
	}
	if json.Unmarshal([]byte(r.Output), &out) != nil {
		return ""
	}
	return out.Act
}

// answer gives the engine a call's result.
func (c *Call) answer(call *tools.Call, r tools.Result) {
	ctx, cancel := context.WithTimeout(c.ctx, answerWait)
	defer cancel()
	if err := c.conv.Answer(ctx, call.ID, r); err != nil {
		c.logf("phone: answer %s: %v", call.Name, err)
	}
}

// onNote takes a note of the functions: the page shows it, the program
// says the outcome line of a write's note itself (sayOutcome), and the
// engine is told of it, with the line, so that it need not say it again.
func (c *Call) onNote(n *Note) {
	c.page(&pageMessage{Type: "note", Note: n})
	c.sendQueue()
	said := ""
	if line, ok := outcomeLine(n); ok {
		if n.Replayed {
			c.sayAway(n)
		}
		if c.sayOutcome(n, line) {
			said = " The program says this to Sami itself now, in the words \"" + line + "\": do not say it again; answer what he asks of it."
			if n.Replayed {
				said = " This came while no call was on." + said
			}
		} else {
			// No audio to hear (a test's silent lines): the page alone
			// settles the note.
			c.cfg.Functions.Heard(n.ID)
		}
	}
	tell := func(otherwise string) string {
		if said != "" {
			return said
		}
		return otherwise
	}
	switch n.Kind {
	case "sent":
		line := "Program note: the " + n.Text + " on " + n.Title + " was sent to Dispatch."
		if n.Detail != "" {
			line += " Its delivery: " + n.Detail + "."
		}
		go c.context(line + said)
	case "failed":
		go c.context("Program note: the write on " + n.Title + " did NOT go through: " + n.Text + "." + tell(" Tell Sami at once, in one sentence."))
	case "unknown":
		go c.context("Program note: the write on " + n.Title + " may or may not have been made: " + n.Text + "." +
			tell(" Tell Sami at once, in one sentence, to check it in Dispatch."))
	case "undone":
		// A live undo or drop is told by the path that made it; one that
		// came while no call was on is told here.
		if n.Replayed {
			go c.context("Program note: on " + n.Title + ", " + n.Text + "." + tell(" Tell Sami at once, in one sentence, that it was not sent."))
		}
	case "agent_reply":
		go c.context("Program note: " + n.Title + " replied to Sami's message: " + n.Text + "\nTell Sami a reply came; read it when he asks.")
	}
}

// sendQueue shows the page the pending proposal and the queue's writes.
func (c *Call) sendQueue() {
	items := c.cfg.Functions.Queue().Items()
	rows := make([]queueRow, 0, len(items)+1)
	if row, ok := c.cfg.Functions.pendingRow(); ok {
		rows = append(rows, row)
	}
	for i := range items {
		p := &items[i]
		if time.Since(p.At) > 10*time.Minute {
			continue
		}
		left := int64(0)
		if p.State == StateQueued {
			left = max(0, time.Until(p.Due).Milliseconds())
		}
		rows = append(rows, queueRow{Act: p.Act, Title: p.Title, Summary: p.Summary, State: p.State, LeftMS: left})
	}
	c.page(&pageMessage{Type: "queue", Queue: rows})
}

func (c *Call) ticks() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			if c.cfg.Functions.Queue().Queued() {
				c.sendQueue()
			}
		}
	}
}

// Ack takes the page's word that it shows note id: it is not sent again.
func (c *Call) Ack(id string) { c.cfg.Functions.Ack(id) }

// Close ends the call.
func (c *Call) Close() {
	c.cancel()
	<-c.done
}

func (c *Call) end() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.disarmWatchLocked()
	c.mu.Unlock()
	c.cancel()
	// The conversation's proposal still waiting is dropped with it.
	if c.fc != nil {
		c.fc.End()
	}
	if c.remove != nil {
		c.remove()
	}
	saved := c.conv.Saved()
	_ = c.conv.Close()
	_ = c.out.Close()
	c.mu.Lock()
	c.saved = saved
	c.mu.Unlock()
	c.cfg.Audit.Write("", "call_ended", map[string]any{"session": c.cfg.SessionID})
}

// Saved is the conversation's saved turns (heard words only), once it ended.
func (c *Call) Saved() []voice.SeedTurn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saved
}
