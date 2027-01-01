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
	// Speech opens the socket the program says its proposals on, in clips
	// of its own (Call.present); Listen opens the program's own
	// speech-to-text of the microphone audio, which hears Sami's answer to
	// them (Call.listen). A call with no Speech says no proposal, and one
	// with no Listen hears no answer: no proposal of either commits in
	// confirm mode.
	Speech func(ctx context.Context) (SpeechConn, error)
	Listen Listener
}

// SpeechConn is one open text-to-speech socket of the program's own
// (tts.AuraConn): Speak streams text's audio, PCM16 at SpeakerRate, to emit
// as it comes, and returns once all of it came.
type SpeechConn interface {
	Speak(ctx context.Context, text string, emit func([]byte) error) error
	Close() error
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

	mu sync.Mutex
	// pcm is the microphone samples short of a frame; pcmAt is the page's
	// stamp of its first sample, pcmOK whether it has one. micStamped is
	// set once the page said each microphone message begins with its stamp
	// (StampMic).
	pcm        []int16
	pcmAt      pageTime
	pcmOK      bool
	micStamped bool
	heard      string // Sami's words since the voice last spoke
	heardAt    time.Time
	voiceSince bool // the voice spoke since Sami's last words
	speaking   bool
	speech     uint64
	cutSpeech  uint64
	inFlight   int // write calls running
	// turnActs is each write proposed since Sami's last words, or committed
	// by them.
	turnActs   []turnAct
	speechText map[uint64]string    // what each speech said so far
	speechLast map[uint64]time.Time // when each speech's latest words came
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
	// when; saidSeq numbers them (said).
	recentSaid  []saidAt
	saidSeq     uint64
	lastHeardAt time.Time
	// lastTick is the last reading of the call's clock (tickLocked).
	lastTick time.Time
	// micRuns is the frames of the page's microphone audio and their speech
	// runs, on the page's clock (micSpeech): they place Sami's answer
	// (judgeYes). The page's audio route is its conversation's, in
	// Functions (setRoute), under the lock of its proposals. Its latencies
	// and each prompt clip's echo (echoes, by act: measureEcho) set the
	// threshold a yes must begin after (thresholdOf). held is set while the
	// engine's audio is held (holdEngine). holdHook, a test's, runs in
	// onUtterance before it queues the utterance for the proposal's answers
	// (Functions.queueAnswer).
	micRuns  *micSpeech
	echoes   map[string]*clipEcho
	held     bool
	holdHook func()
	// fragDone is when each fragment's delivery was decided, by the
	// engine's time (Delivered.At), as fragOutcome holds it: the echo check
	// holds a confirmed fragment for echoWindow after it (playedLocked).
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
	// Sami hears (Sol's eighth review), but never past watchMost after the
	// turn. watchText, watchKind and watchWait are the turn's, to arm it
	// again. clock is the watch's clock (watchClockLocked): nil for the
	// time package's. answeredAt is when the voice's speech last began: a
	// watch line still waiting to play then is skipped. madeUp is the
	// newest speech that said a proposal the program never made
	// (checkMadeUp). tookAnswer is the last answer of Sami's the program
	// took itself as his answer to a prompt and acted on (Call.decide).
	// coverFrom is the first microphone frame a speech run must begin at to
	// be covered by the engine's next transcript of his speech
	// (coverRunsLocked). prefix is the plain yes held while the words after
	// it may still come (holdPrefix). heldFor is each write proposed in
	// at-once mode that the engine's audio is held for, with whether its
	// outcome line waits to play (holdFor, holdNote).
	watch      watchTimer
	watchGen   uint64
	watchCalls map[string]bool
	watchText  string
	watchKind  string
	watchWait  time.Duration
	clock      watchClock
	answeredAt time.Time
	madeUp     uint64
	tookAnswer takenAnswer
	coverFrom  int64
	prefix     *answerPrefix
	heldFor    map[string]bool
	turnAt     time.Time // when the watch last took a turn of Sami's
	firstAudio bool
	closed     bool
	saved      []voice.SeedTurn

	// lines is the outcome lines that wait to play, in their notes' order,
	// and linePlaying is set while playLines plays them (sayOutcome);
	// awaySaid once lineAway was queued (sayAway).
	// playing is the line playing now, which a cut stops (linePlay).
	lineMu      sync.Mutex
	lines       []outcomeSay
	linePlaying bool
	awaySaid    bool
	playing     *linePlay

	// listening is the program's speech-to-text stream open now (listen).
	listenMu  sync.Mutex
	listening *listenOn
	// talk is the open socket the program says its proposals on (speech).
	talkMu sync.Mutex
	talk   SpeechConn
}

// saidAt is a line the program said (playLine), in the echo record until
// at, with the act it is of, its kind (clipProposal, clipAgain, or an
// outcome's) and its number (Call.saidSeq).
type saidAt struct {
	text, act, kind string
	at              time.Time
	seq             uint64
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
		speechText: map[uint64]string{}, speechLast: map[uint64]time.Time{},
		speechFrags: map[uint64][]saidFrag{}, fragOutcome: map[string]voice.Outcome{}, fragDone: map[string]time.Time{}, joined: map[uint64]uint64{},
		speechStarted: map[uint64]int64{}, speechEndPos: map[uint64]int64{}, speechEnd: map[uint64]time.Time{}, cutAt: map[uint64]time.Time{},
		flagged: map[uint64]bool{}, skipped: map[uint64]bool{}, fragments: map[string]string{}, fragmentAt: map[string]time.Time{}, logf: cfg.Logf,
		micRuns: newMicSpeech(micRule)}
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
	if cfg.Listen != nil {
		go c.listen()
	}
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

// Mic takes one microphone message of the page's, PCM16 at MicRate, and
// gives the voice 20 ms frames. Once the page said its messages are stamped
// (StampMic), each begins with the page's AudioContext time of its first
// sample, a little-endian float64 in seconds: each frame is placed on the
// page's clock by it (micSpeech.take), the clock the page's play reports
// and the program's speech-to-text share (judgeYes). A frame with no stamp
// is tied to no time, so no yes in it commits. Each frame goes to the
// speech runs and to the program's speech-to-text (sendListen) before the
// voice has it. When the voice falls 10 s behind, the oldest frame is
// dropped.
func (c *Call) Mic(data []byte) {
	c.mu.Lock()
	at, ok := pageTime(0), false
	if c.micStamped {
		if len(data) < 8 {
			c.mu.Unlock()
			return
		}
		at, ok = pageAt(math.Float64frombits(binary.LittleEndian.Uint64(data)))
		data = data[8:]
	}
	// Sample i of the samples short of a frame and this message's after
	// them is placed by the stamp of the message it came in.
	left, leftAt, leftOK := len(c.pcm), c.pcmAt, c.pcmOK
	stamp := func(i int) (pageTime, bool) {
		if i < left {
			return leftAt.add(time.Duration(i) * time.Second / MicRate), leftOK
		}
		return at.add(time.Duration(i-left) * time.Second / MicRate), ok
	}
	for i := 0; i+1 < len(data); i += 2 {
		c.pcm = append(c.pcm, int16(binary.LittleEndian.Uint16(data[i:])))
	}
	var frames []micFrameAt
	i := 0
	for len(c.pcm)-i >= micFrame {
		frame := make([]int16, micFrame)
		copy(frame, c.pcm[i:i+micFrame])
		fa, fok := stamp(i)
		frames = append(frames, micFrameAt{pcm: frame, at: fa, ok: fok})
		i += micFrame
	}
	c.pcmAt, c.pcmOK = stamp(i)
	c.pcm = slices.Clone(c.pcm[i:])
	c.mu.Unlock()
	for _, f := range frames {
		k := c.micRuns.take(f.at, f.ok, f.pcm)
		c.sendListen(k, f.pcm)
		frame := audio.Frame{PCM: f.pcm, Rate: MicRate, Channels: 1}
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

// micFrameAt is one microphone frame and the page's stamp of its first
// sample, if it has one (Mic).
type micFrameAt struct {
	pcm []int16
	at  pageTime
	ok  bool
}

// StampMic takes the page's word that each microphone message from now on
// begins with its stamp (Mic). A page that never says so sends audio tied
// to no time: no yes in it commits.
func (c *Call) StampMic(on bool) {
	c.mu.Lock()
	c.micStamped = on
	c.pcm, c.pcmOK = nil, false
	c.mu.Unlock()
	c.cfg.Audit.Write("", "mic_format", map[string]any{"stamped": on})
}

// Mute stops or restarts the voice's input. The page sends no microphone
// audio while muted: the pause in its stamps breaks the speech runs
// (micSpeech.take).
func (c *Call) Mute(on bool) {
	if err := c.conv.Mute(on); err != nil {
		c.logf("phone: mute: %v", err)
	}
}

// Latency takes the latencies the page reported, in seconds (nil for one
// the browser did not give), into the call's audio route (setRoute): they
// set the threshold a yes must begin after the prompt's end (thresholdOf),
// and a pending proposal keeps each reading, timing its yes by the highest
// threshold of them (maxThreshold). A negative, NaN or infinite value
// is ignored. A latency message alone makes no route: only the page's
// route report does (Route).
func (c *Call) Latency(input, output, base *float64) {
	gen, changed, _ := c.setRoute(false, func(next pageRoute) pageRoute {
		if d, ok := latencyOf(input); ok {
			next.input, next.inputOK = d, true
		}
		if d, ok := latencyOf(output); ok {
			next.output, next.outputOK = d, true
		}
		if d, ok := latencyOf(base); ok {
			next.base, next.baseOK = d, true
		}
		return next
	})
	ms := func(v *float64) any {
		if d, ok := latencyOf(v); ok {
			return d.Milliseconds()
		}
		return "none"
	}
	c.cfg.Audit.Write("", "page_latency", map[string]any{"input_ms": ms(input), "output_ms": ms(output), "base_ms": ms(base),
		"route_gen": gen, "changed": changed})
}

// Route takes the page's report of its audio route (Sol's ninth review,
// finding 4): its devices, their processing, whether its microphone's
// track is live, its sample rates and its latencies. The page reports it
// at the call's start and on each change it can see (setRoute), after it
// said the route is changing (RouteChanging).
func (c *Call) Route(r *routeReport) {
	next := routeOf(r)
	gen, changed, _ := c.setRoute(true, func(pageRoute) pageRoute { return next })
	fields := map[string]any{"gen": gen, "changed": changed, "live": r.Live, "input_label": r.InputLabel, "output_label": r.OutputLabel}
	putRoute(fields, &next)
	c.cfg.Audit.Write("", "page_route", fields)
}

// RouteChanging takes the page's word that its audio route may be
// changing: it sends it at once on each event that can change the route,
// before it looks the new route up (page/app.js). The pending proposal
// drops, "Not sent." plays, and no clip comes up to play until the page
// reports the new route (Functions.routeChanging; Sol's tenth review,
// finding 14).
func (c *Call) RouteChanging() {
	gen, line := c.cfg.Functions.routeChanging(c.fc.key)
	c.cfg.Audit.Write("", "page_route_changing", map[string]any{"gen": gen})
	if line != "" {
		c.sendQueue()
		go c.tell(line)
	}
}

// setRoute makes next(the route it had) the call's audio route, from a
// route report (report) or a latency message, and returns its generation,
// whether it changed, and the route (Functions.setRoute: the route, its
// generation, the snapshot each proposal takes of them and the drop of a
// proposal whose clip came up to play on another generation are under
// one lock). The page's messages come one at a time, on its socket's
// reader.
func (c *Call) setRoute(report bool, next func(pageRoute) pageRoute) (int64, bool, pageRoute) {
	gen, changed, route, line := c.cfg.Functions.setRoute(c.fc.key, report, next)
	if line != "" {
		c.sendQueue()
		go c.tell(line)
	}
	return gen, changed, route
}

// routeNow is the call's audio route now, and whether the page reported
// one that is not changing (Functions.routeNow).
func (c *Call) routeNow() (pageRoute, bool) {
	return c.cfg.Functions.routeNow(c.fc.key)
}

// latencyOf is a latency the page reported, in seconds, up to
// pageLatencyMax, and whether it is one.
func latencyOf(v *float64) (time.Duration, bool) {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return 0, false
	}
	return time.Duration(min(*v, pageLatencyMax.Seconds()) * float64(time.Second)), true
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
			// Words of Sami's, echo or not, ask whether he spoke over the
			// prompt clip playing (Sol's ninth review, finding 2).
			c.overPrompt("the voice heard words of Sami's")
		case voice.UserSpeechStarted:
			c.overPrompt("the voice heard Sami begin to speak")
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
			// The engine's audio is held while a proposal waits
			// (holdEngine): audio of it now played past the hold, and a yes
			// could answer its words, so the proposal is dropped
			// (Functions.voiceAfter).
			if line := c.cfg.Functions.voiceAfter(c.fc.key); line != "" {
				c.sendQueue()
				go c.tell(line)
			}
		case voice.SpeechEnded:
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

// onHeard takes a turn of Sami's as the engine transcribed it. The
// engine's transcript decides no consent: his answer to a proposal is
// judged on the program's own speech-to-text (onUtterance), and words of
// his over the program's clip of it are early words there (judgeYes). It
// is his words for a write (writeAllowed), his spoken undo, the watch on
// his turn, and a barge-in. The engine's transcript of a turn has no time,
// and can come after a line the program began since, so it cuts no clip of
// the program's.
func (c *Call) onHeard(e *voice.TalkEvent) {
	text := strings.TrimSpace(e.Text)
	if text == "" {
		return
	}
	c.mu.Lock()
	now := c.tickLocked()
	c.mu.Unlock()
	// Echo is judged first, against the words the voice played (the speech
	// playing now, and those that ended in the last echoWindow) and the
	// program's own lines of that window: a text judged echo is not Sami's,
	// so it is not taken as his words for a write, nor as an undo. Words
	// whose audio never played are not compared: Sami saying them is no
	// echo.
	played := c.speaker.Position().Played
	c.mu.Lock()
	said := c.playedLocked(now, played)
	var lines []string
	for _, s := range c.recentSaid {
		if now.Sub(s.at) <= echoWindow {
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
	c.mu.Lock()
	// The voice's transcript of an answer the program took itself is not a
	// new turn of Sami's (answerCopyLocked): the write the answer committed
	// stays his turn's (turnActs), so the voice's true "it was sent" after
	// it is no false claim, and the answer's own line answers it
	// (watchTurn). It is known by the speech runs it covers, which a
	// transcript judged echo above covers none of (coverRunsLocked).
	copied := c.answerCopyLocked(c.coverRunsLocked())
	if c.voiceSince && !copied {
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
	// (watchTurn); a line the taking plays ends the watch.
	if c.writes {
		c.watchTurn(text, copied)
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
		}
	}
}

// The kinds of a turn of Sami's that the watch takes (watchTurn).
const (
	turnYes   = "yes"
	turnNo    = "no"
	turnOther = "other"
)

// How long the watch on a turn of Sami's waits: for a plain yes or a plain
// no with nothing waiting, and for any other turn; and the most it waits
// after the turn, however many of the voice's calls hold it.
const (
	watchNothing = 3 * time.Second
	watchOther   = 6 * time.Second
	watchMost    = 12 * time.Second
)

// watchTimer is a timer of the watch's clock: Stop reports whether it
// stopped the timer before it fired.
type watchTimer interface{ Stop() bool }

// watchClock is the clock of the watch on Sami's turn: the time package's
// (realClock), or a test's, which moves only when the test moves it.
type watchClock interface {
	now() time.Time
	afterFunc(d time.Duration, f func()) watchTimer
}

// realClock is the time package's clock.
type realClock struct{}

func (realClock) now() time.Time                                 { return time.Now() }
func (realClock) afterFunc(d time.Duration, f func()) watchTimer { return time.AfterFunc(d, f) }

// watchClockLocked is the watch's clock. c.mu is held.
func (c *Call) watchClockLocked() watchClock {
	if c.clock == nil {
		return realClock{}
	}
	return c.clock
}

// takenAnswer is an answer of Sami's that the program took itself and
// acted on (Call.decide): the speech run of the microphone that holds its
// first word (run, the index of the run's first frame, if runOK), the end
// of its last word on the page's clock, and whether the voice's transcript
// of it came (answerCopyLocked).
type takenAnswer struct {
	run     int64
	runOK   bool
	lastEnd pageTime
	copied  bool
}

// answerCopyLocked reports whether the voice's transcript that covers the
// speech runs covered (coverRunsLocked) is its copy of the answer the
// program took last (Call.decide), and takes it as that copy: it covers
// the run that holds the answer's first word, once, and no run that began
// after the answer's last word (a run with no stamp may have: it is a new
// turn). Its words and when it came do not count: the voice may hear
// "Yep" for "Yes", and take 8 s to say what it heard. A transcript that
// covers a later run is Sami's new turn, and gets the watch of its own
// (Sol's tenth review, finding 13: a new "Yes" 3 s after a copy that came
// before the program's decision was taken for the copy, and got no line).
// c.mu is held.
func (c *Call) answerCopyLocked(covered []runRef) bool {
	a := &c.tookAnswer
	if !a.runOK || a.copied {
		return false
	}
	holds := false
	for _, r := range covered {
		switch {
		case r.start == a.run:
			holds = true
		case r.start > a.run && (!r.ok || r.startAt > a.lastEnd):
			return false
		}
	}
	a.copied = holds
	return holds
}

// watchTurn arms the watch on text, a turn of Sami's judged no echo, which
// copied tells is the voice's transcript of an answer the program took
// (answerCopyLocked): if no speech of the voice's begins and no line of
// the program's starts before it ends (a call holds it until its result
// was given, but no later than watchMost after the turn: releaseWatch),
// the program says one line of its own
// (watchFired). A plain yes with no proposal waiting in the conversation,
// or a plain no with none waiting and no write in its undo time, waits
// watchNothing: a yes or a no that answers the voice's own question is
// answered by the voice first. After a speech that said a proposal the
// program never made (checkMadeUp), either gets its line at once. Any
// other turn waits watchOther. In the recorded calls, 10 of 423 turns got
// no answer within 5 s, and 6 of those waited about a minute in silence
// (WRANGL's count, INFRA-10431).
func (c *Call) watchTurn(text string, copied bool) {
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
	// The program took a plain yes or no as Sami's answer itself, and its
	// line answers it (Call.decide). The voice's transcript of the same
	// words can come after that line began, with nothing left waiting:
	// without this, "Nothing is waiting for a yes." followed "Approved."
	// (the round 9 smoke call).
	if copied {
		c.cfg.Audit.Write("", "turn_watch_held", map[string]any{"text": text, "kind": kind, "why": "the program took these words as Sami's answer, and its line answers them"})
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if kind != turnOther && c.madeUp != 0 && c.madeUp == c.newestSpeechLocked() {
		wait = 0
	}
	c.disarmWatchLocked()
	c.watchText, c.watchKind, c.watchWait = text, kind, wait
	c.turnAt = c.watchClockLocked().now()
	c.armWatchLocked()
}

// armWatchLocked arms the watch on the turn watchText, of watchKind, to
// fire watchWait from now, or, while the voice's calls hold it
// (watchCalls), when watchMost after the turn has passed; never later
// than that. Its audit counts the wait from the turn. c.mu is held.
func (c *Call) armWatchLocked() {
	clock := c.watchClockLocked()
	gen, armed, text, kind := c.watchGen, c.turnAt, c.watchText, c.watchKind
	wait := armed.Add(watchMost).Sub(clock.now())
	if len(c.watchCalls) == 0 {
		wait = min(wait, c.watchWait)
	}
	c.watch = clock.afterFunc(max(wait, 0), func() { c.watchFired(gen, text, kind, armed) })
}

// holdWatch holds the watch on Sami's turn, if one is armed or held, while
// the voice's call id runs: the call itself is nothing he hears. A held
// watch still fires watchMost after the turn (armWatchLocked).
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
	c.armWatchLocked()
}

// releaseWatch takes call id off the watch it held, once its result was
// given: when no other call holds it, the watch is armed again, its full
// wait from now, so that a turn the voice answers with a call and then
// with no speech still gets its line (Sol's eighth review, medium); but a
// turn's watch fires no later than watchMost after the turn, so a chain of
// silent calls, each released before the next comes, cannot put its line
// off for ever (Sol's ninth review, finding 11). The voice's speech, or a
// new turn of Sami's, ends it as before.
func (c *Call) releaseWatch(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.watchCalls[id] || c.ctx.Err() != nil || c.closed {
		return
	}
	delete(c.watchCalls, id)
	if len(c.watchCalls) == 0 {
		if c.watch != nil {
			c.watch.Stop()
		}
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
// plays. It is no proposal, and makes no write. While a write of this
// turn waits for its yes or in its undo time, is being sent, or its
// outcome line waits to play, that line answers the turn, and the watch
// says nothing (onWay); a write of an earlier turn does not. A watch fires
// once: the calls that held it end with it, and a call's result after it
// arms nothing (releaseWatch).
func (c *Call) watchFired(gen uint64, text, kind string, armed time.Time) {
	c.mu.Lock()
	if gen != c.watchGen || c.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	c.disarmWatchLocked()
	fired := c.watchClockLocked().now()
	acts := slices.Clone(c.turnActs)
	c.mu.Unlock()
	if act := c.onWay(acts); act != "" {
		c.cfg.Audit.Write("", "turn_watch_held", map[string]any{"text": text, "kind": kind, "act": act,
			"why": "a write of this turn is on its way, and its outcome line answers the turn"})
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
	c.speechText[e.Speech] += e.Text
	c.speechLast[e.Speech] = now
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
	// While the engine's audio is held for a write proposed in at-once mode
	// (holdFor), its words do not reach the page either: Sami hears and
	// reads nothing of it before the write's outcome line (Sol's tenth
	// review, finding 15: "It goes out when you say so." of a write in its
	// undo time).
	hidden := c.held && len(c.heldFor) > 0
	c.mu.Unlock()
	if hidden {
		c.cfg.Audit.Write("", "said_held", map[string]any{"speech": e.Speech, "text": e.Text,
			"why": "the engine's audio is held until a write proposed in at-once mode settled and its outcome line played"})
	} else {
		c.page(&pageMessage{Type: "said", Text: e.Text, Speech: e.Speech, Fragment: e.Fragment})
	}
	c.checkClaim(e.Speech)
	c.checkMadeUp(e.Speech)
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
	switch {
	case f.said != "":
		go c.context("Correction from the program: you said " + f.said + ", but " + f.why + " " + f.tell)
		return
	case f.queued:
		go c.context("Correction from the program: you said it was sent, but " + f.why + " " + f.tell)
		return
	}
	go c.context("Correction from the program: you said that something was posted, sent, answered, approved or declined, but " + f.why + " " + f.tell)
}

// claimFault is why a claim of a write does not hold, what the page shows
// before it (warn), what the voice must tell Sami instead (tell), whether
// the write it speaks of is still on its way: proposed, queued or being
// sent, and, for a claim of a state (stateFault), what the voice said.
type claimFault struct {
	why, warn, tell, said string
	queued                bool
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

// claimSentence splits a claim into its sentences.
var claimSentence = regexp.MustCompile(`[.!?]+`)

// claimVerbs are the words that say a write was made (sentWords and
// claimDone, as norm gives them). In a sentence that claims a write, a
// clause that holds one is a claim of its own, whose subject is the
// sentence's: "I requested changes and approved it" claims two verdicts.
var claimVerbs = regexp.MustCompile(`\b(?:` + sentWords + `|` + claimDone + `)\b`)

// claimNegations are the words that, before a claim verb in its clause,
// say the write was not made: "and did not send it", "nothing was sent".
var claimNegations = map[string]bool{"not": true, "never": true, "no": true, "nothing": true, "dont": true, "didnt": true,
	"doesnt": true, "hasnt": true, "havent": true, "hadnt": true, "wasnt": true, "werent": true, "isnt": true, "arent": true,
	"cant": true, "cannot": true, "couldnt": true, "wont": true, "wouldnt": true}

// claimVerbIn reports whether part, one clause, holds a claim verb
// (claimVerbs) that no negation comes before in it.
func claimVerbIn(part string) bool {
	t := norm(part)
	for _, m := range claimVerbs.FindAllStringIndex(t, -1) {
		if !slices.ContainsFunc(strings.Fields(t[:m[0]]), func(w string) bool { return claimNegations[w] }) {
			return true
		}
	}
	return false
}

// claimsIn reports whether text says a write has gone out (ClaimsSent),
// and whether it says one was made (ClaimsWrite, or sent), read whole and
// clause by clause (claimClause): "Changes requested, and approved." says
// two verdicts went out, though no words of a claim hold the whole of it
// (Sol's ninth review, finding 12).
func claimsIn(text string, labels []string) (sent, write bool) {
	sent, write = ClaimsSent(text), ClaimsWrite(text, labels)
	for _, part := range claimClause.Split(text, -1) {
		sent = sent || ClaimsSent(part)
		write = write || ClaimsWrite(part, labels)
	}
	return sent, sent || write
}

// askClaim is one claim of a clause: the kinds of write it names
// (claimKinds), the verdict it names, if any (one at most: claimTuples),
// and the ask it speaks of, or "" for none: then any write of its kinds
// and verdict.
type askClaim struct {
	kinds, verdicts []string
	ask             string
}

// askClaims are the claims of text, for each clause that claims a write
// (ClaimsSent, ClaimsWrite) or, in a sentence that claims one (claimsIn),
// holds a claim verb (claimVerbIn), and for each ask that clause names. A
// clause makes one claim for each verdict word it holds (claimTuples), or
// one of the kinds it names; when it names neither, it takes the claims of
// the clause before it in its sentence, else the clause after it, else the
// claim's. A clause that names no ask speaks of the asks the clause before
// it in its sentence spoke of ("I requested changes on the release
// checklist and I approved it": "it" is the checklist), and with none
// before it of any write ("I requested changes and approved it"). An ask
// named that no claim speaks of takes the claim's claims, as does a claim
// with no clause that claims a write. Each stays a claim of its own, which
// a write must hold (Sol's sixth review: a claim's verdicts were pooled
// across the asks it names, so swapped verdicts passed; Sol's seventh: a
// comment fitted any verdict; Sol's eighth: one ask's verdicts were
// pooled, so one sent verdict held both clauses; Sol's ninth, finding 12:
// a clause that did not repeat its ask's name was no claim, and with no ask
// named any verdict of the claim held every clause; Sol's tenth, finding
// 12: two verdicts in one clause were alternatives, whatever joined them).
func (c *Call) askClaims(text string, named []string, labels map[string][]string) []askClaim {
	fns := c.cfg.Functions
	var all []string
	for _, l := range labels {
		all = append(all, l...)
	}
	whole := claimTuples(text)
	if len(whole) == 0 {
		whole = []askClaim{{}}
	}
	var out []askClaim
	add := func(claims []askClaim, ask string) {
		for _, cl := range claims {
			cl.ask = ask
			if !slices.ContainsFunc(out, func(x askClaim) bool {
				return x.ask == cl.ask && slices.Equal(x.kinds, cl.kinds) && slices.Equal(x.verdicts, cl.verdicts)
			}) {
				out = append(out, cl)
			}
		}
	}
	for _, sentence := range claimSentence.Split(text, -1) {
		_, claims := claimsIn(sentence, all)
		parts := claimClause.Split(sentence, -1)
		asks := make([][]string, len(parts))
		own := make([][]askClaim, len(parts))
		for i, part := range parts {
			asks[i] = fns.NamedAsks(part)
			for _, ask := range optionAsks(part, labels) {
				if !slices.Contains(asks[i], ask) {
					asks[i] = append(asks[i], ask)
				}
			}
			own[i] = claimTuples(part)
		}
		near := func(i int) []askClaim {
			v := own[i]
			if len(v) == 0 && i > 0 {
				v = own[i-1]
			}
			if len(v) == 0 && i+1 < len(parts) {
				v = own[i+1]
			}
			if len(v) == 0 {
				v = whole
			}
			return v
		}
		var spoken []string // the asks the clauses so far spoke of
		for i, part := range parts {
			if len(asks[i]) > 0 {
				spoken = asks[i]
			}
			if !ClaimsSent(part) && !ClaimsWrite(part, all) && (!claims || !claimVerbIn(part)) {
				continue
			}
			if len(spoken) == 0 {
				add(near(i), "")
			}
			for _, ask := range spoken {
				add(near(i), ask)
			}
		}
	}
	for _, ask := range named {
		if !slices.ContainsFunc(out, func(cl askClaim) bool { return cl.ask == ask }) {
			add(whole, ask)
		}
	}
	if len(out) == 0 {
		add(whole, "")
	}
	return out
}

// claimWaiting are words that say a proposal waits for Sami's yes, as norm
// gives them: "The proposal is still waiting for your answer.", "It is
// waiting for your yes.", "Say yes to approve it." claimNotSent are words
// that say a write has not gone out: "It hasn't been sent yet.", "Your
// answer has not gone out.", "The approval is still pending."
var (
	claimWaiting = []*regexp.Regexp{
		regexp.MustCompile(`\bproposals?\s+(?:(?:is|are|s)\s+)?(?:still\s+)?(?:waiting|waits|pending)\b`),
		regexp.MustCompile(`\bwaiting\s+(?:for|on)\s+(?:a|your|samis|his)\s+(?:yes|go ahead)\b`),
		regexp.MustCompile(`\bsay\s+yes\s+to\s+(?:approve|send|post|confirm|answer|submit|decline|delete|withdraw|request|comment|message)\b`),
	}
	claimNotSent = []*regexp.Regexp{
		regexp.MustCompile(`\b(?:it|that|this|(?:your|the|his|samis)\s+(?:` + writeNouns + `|proposal))\s+(?:has not|hasnt|have not|havent|is not|isnt|was not|wasnt|did not|didnt)\s+(?:(?:been|yet|gone|go)\s+)*(?:sent|posted|submitted|out|through)\b`),
		regexp.MustCompile(`\b(?:its|thats)\s+not\s+(?:(?:been|yet)\s+)*(?:sent|posted|submitted|gone out|gone through)\b`),
		regexp.MustCompile(`\bnot\s+(?:sent|posted|submitted)\s+yet\b`),
		regexp.MustCompile(`\b(?:your|the|his|samis|this|that)\s+(?:` + writeNouns + `|proposal)\s+(?:is|s)\s+(?:still\s+)?pending\b`),
	}
)

// stateSays reports whether t, text as norm gives it, holds words of one
// of res that no negation (claimNegations) comes before in the three words
// before them: "There's no proposal waiting." says none waits.
func stateSays(res []*regexp.Regexp, t string) bool {
	for _, re := range res {
		for _, m := range re.FindAllStringIndex(t, -1) {
			before := strings.Fields(t[:m[0]])
			if !slices.ContainsFunc(before[max(0, len(before)-3):], func(w string) bool { return claimNegations[w] }) {
				return true
			}
		}
	}
	return false
}

// stateNow is what the voice must be told of a write in state, when it
// said a proposal waits for Sami's yes and none does.
var stateNow = map[string]string{
	StateProposed:  "no yes is asked for: the write goes into its undo time once its proposal has played to its end, and it is sent when that ends unless Sami says undo.",
	StateQueued:    "nothing waits for Sami's answer: the write is queued, and it is sent when its undo time ends unless Sami says undo.",
	StateSending:   "nothing waits for Sami's answer: the write is being sent now.",
	StateSent:      "nothing waits for Sami's answer: the write was already sent.",
	StateDropped:   "nothing waits for Sami's answer: the proposal was dropped, and nothing was sent.",
	StateCancelled: "nothing waits for Sami's answer: the write was cancelled, and nothing was sent.",
	StateFailed:    "nothing waits for Sami's answer: the write did not go through.",
	StateUnknown:   "nothing waits for Sami's answer: the write may or may not have reached Dispatch, and Sami must check it there.",
}

// stateFault is why text says a proposal or a write is in a state it is
// not in now, with the state it is in, or none: that a proposal waits for
// Sami's yes (claimWaiting), which holds only in confirm mode while one is
// pending that the words can speak of, or that a write has not gone out
// (claimNotSent), which holds until it was sent. Each clause that says so
// is checked against each write it speaks of (stateTargets): of acts, the
// writes of Sami's turn, and of the call's writes not settled yet
// (Functions.liveActsOf), those on the asks it names, or those the clause
// before it named when it speaks of them by a pronoun, else all of them.
// It is false if any of those writes is in another state (Sol's tenth
// review, finding 15: only the newest write of the turn was checked, so
// "On the nightly rollout checklist, it hasn't been sent yet." passed of a
// sent write while a newer one waited). With no such write they are not
// checked: "Say yes to approve it." can be the voice's own question before
// it proposes. A live call in at-once mode had the voice say "The proposal
// is still waiting for your answer. Say yes to approve it or undo to stop
// it." of a write in its undo time: Sami's silence would have let it go.
func (c *Call) stateFault(text string, acts []turnAct) claimFault {
	if t := norm(text); !stateSays(claimWaiting, t) && !stateSays(claimNotSent, t) {
		return claimFault{}
	}
	fns := c.cfg.Functions
	pool := slices.Clone(acts)
	for _, a := range fns.liveActsOf(c.fc.key) {
		if !slices.ContainsFunc(pool, func(x turnAct) bool { return x.act == a.act }) {
			pool = append(pool, a)
		}
	}
	if len(pool) == 0 {
		return claimFault{}
	}
	labels := fns.Labels()
	pending, waits := fns.proposalOf(c.fc.key)
	stateOf := func(a turnAct) string {
		if a.state != "" {
			return a.state
		}
		return fns.ActState(a.act)
	}
	const tell = "Tell Sami plainly at once, in one sentence, what is true."
	var prev []string // the asks the nearest clause before named
	for _, sentence := range claimSentence.Split(text, -1) {
		for _, part := range claimClause.Split(sentence, -1) {
			asks := fns.NamedAsks(part)
			for _, ask := range optionAsks(part, labels) {
				if !slices.Contains(asks, ask) {
					asks = append(asks, ask)
				}
			}
			t := norm(part)
			waiting, notSent := stateSays(claimWaiting, t), stateSays(claimNotSent, t)
			targets := c.stateTargets(part, asks, prev, pool)
			if len(asks) > 0 {
				prev = asks
			}
			if len(targets) == 0 {
				continue
			}
			// In confirm mode the words hold while the proposal pending is
			// among the writes they speak of.
			if waiting && !(fns.Mode() == PostConfirm && waits && slices.ContainsFunc(targets, func(a turnAct) bool { return a.act == pending.id })) {
				why, ok := stateNow[stateOf(targets[len(targets)-1])]
				if !ok {
					why = "nothing waits for Sami's answer."
				}
				return claimFault{why: why, warn: "The voice said a proposal waits for Sami's yes; ", tell: tell, said: "a proposal was waiting for Sami's yes"}
			}
			if !notSent {
				continue
			}
			for i := len(targets) - 1; i >= 0; i-- {
				switch stateOf(targets[i]) {
				case StateSent:
					return claimFault{why: "it was already sent: Dispatch has it.", warn: "The voice said it was not sent; ", tell: tell, said: "it had not gone out"}
				case StateUnknown:
					return claimFault{why: "Dispatch gave no clear answer, so it may or may not have reached Dispatch: Sami must check it there.",
						warn: "The voice said it was not sent; ", tell: tell, said: "it had not gone out"}
				}
			}
		}
	}
	return claimFault{}
}

// claimFaultOf is falseClaim with what the voice must tell Sami: that the
// write was not done, that it is still on its way, or, when Dispatch gave
// no clear answer for one of the writes the claim speaks of, that it may
// or may not have reached Dispatch, never that it was not done; or, for
// words that say a proposal or a write is in a state it is not in, the
// state it is in (stateFault).
func (c *Call) claimFaultOf(text string, acts []turnAct) claimFault {
	if f := c.stateFault(text, acts); f.why != "" {
		return f
	}
	fns := c.cfg.Functions
	labels := fns.Labels()
	var all []string
	for _, l := range labels {
		all = append(all, l...)
	}
	sent, write := claimsIn(text, all)
	if !write {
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
	// A write is the one a claim speaks of only when it is on the claim's
	// ask, when it has one, its kind is one the claim's words name, when
	// they name one, and, for a review, its verdict is one they name: "I
	// approved it" is false of a request for changes, and of a comment.
	// Each clause that claims a write is a claim of its own, which some
	// write must hold (askClaims), the ask, the kind and the verdict
	// together. A turn act that gives no verdict is read from its act's
	// record, as its state is.
	fits := func(a *turnAct, cl *askClaim) bool {
		if cl.ask != "" && !a.on(cl.ask) || len(cl.kinds) > 0 && !slices.Contains(cl.kinds, a.kind) {
			return false
		}
		if a.kind != "review" || len(cl.verdicts) == 0 {
			return true
		}
		v := a.verdict
		if v == "" && a.act != "" {
			v = fns.verdictOf(a.act)
		}
		return slices.Contains(cl.verdicts, v)
	}
	for _, ask := range named {
		on := false
		for i := range acts {
			on = on || acts[i].on(ask)
		}
		if !on {
			return notDone("nothing was written on " + fns.titleOf(ask) + " since Sami last spoke.")
		}
	}
	claims := c.askClaims(text, named, labels)
	spoken := make([]bool, len(acts)) // the writes the claim speaks of
	for k := range claims {
		cl := &claims[k]
		held := false
		for i := range acts {
			if fits(&acts[i], cl) {
				held, spoken[i] = true, true
			}
		}
		switch {
		case held:
		case cl.ask != "":
			return notDone("the write made on " + fns.titleOf(cl.ask) + " since Sami last spoke is not what was said.")
		default:
			return notDone("no write of what it named was made since Sami last spoke.")
		}
	}
	if !sent {
		return claimFault{}
	}
	var states []string
	for i := range acts {
		if !spoken[i] {
			continue
		}
		state := acts[i].state
		if state == "" {
			state = fns.ActState(acts[i].act)
		}
		states = append(states, state)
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
		// A proposal the call made is said by the program itself: its clip
		// is queued, and the engine's audio held, before the engine has
		// the result, so no speech of the engine's comes between the
		// proposal and Sami's answer (present).
		if id := actOf(r); id != "" {
			c.present(id)
		}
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
// For a write the engine's audio is held for in at-once mode (holdFor),
// the engine is told only once its outcome line played, and its audio
// comes back then (releaseFor): what it says of the write before then
// cannot say a state the write left (Sol's tenth review, finding 15).
func (c *Call) onNote(n *Note) {
	c.page(&pageMessage{Type: "note", Note: n})
	hold := c.holdNote(n)
	c.sendQueue()
	said, spoke := "", false
	if line, ok := outcomeLine(n); ok {
		if n.Replayed {
			c.sayAway(n)
		}
		if c.sayOutcome(n, line) {
			spoke = true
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
	msg := ""
	switch n.Kind {
	case "sent":
		msg = "Program note: the " + n.Text + " on " + n.Title + " was sent to Dispatch."
		if n.Detail != "" {
			msg += " Its delivery: " + n.Detail + "."
		}
		msg += said
	case "failed":
		msg = "Program note: the write on " + n.Title + " did NOT go through: " + n.Text + "." + tell(" Tell Sami at once, in one sentence.")
	case "unknown":
		msg = "Program note: the write on " + n.Title + " may or may not have been made: " + n.Text + "." +
			tell(" Tell Sami at once, in one sentence, to check it in Dispatch.")
	case "undone":
		// A live undo or drop is told by the path that made it; one that
		// came while no call was on is told here.
		if n.Replayed {
			msg = "Program note: on " + n.Title + ", " + n.Text + "." + tell(" Tell Sami at once, in one sentence, that it was not sent.")
		}
	case "agent_reply":
		msg = "Program note: " + n.Title + " replied to Sami's message: " + n.Text + "\nTell Sami a reply came; read it when he asks."
	}
	switch {
	case hold && spoke:
		// After the outcome line in the line queue: it comes up once that
		// line played, was cut, or was skipped.
		act := n.Act
		c.queueLine(&outcomeSay{act: act, kind: "engine_release", skip: func() string {
			go c.releaseFor(act, msg)
			return "the write's outcome line is done: the engine is told of it, and its audio comes back"
		}})
	case hold:
		go c.releaseFor(n.Act, msg)
	case msg != "":
		go c.context(msg)
	}
}

// sendQueue shows the page the pending proposal and the queue's writes.
// Each change of the pending proposal (made, heard, answered, asked again,
// dropped, replaced, undone, cancelled, ended) is followed by it, so it
// also releases the engine's audio once no proposal of the call waits and
// no write proposed in at-once mode holds it (holdEngine, holdingFor), and
// cuts a prompt clip whose proposal no longer waits for it
// (cutStalePrompt).
func (c *Call) sendQueue() {
	if _, waiting := c.cfg.Functions.proposalOf(c.fc.key); !waiting && !c.holdingFor() {
		c.holdEngine(false)
	}
	c.cutStalePrompt()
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
	c.talkMu.Lock()
	talk := c.talk
	c.talk = nil
	c.talkMu.Unlock()
	if talk != nil {
		_ = talk.Close()
	}
	c.listenMu.Lock()
	on := c.listening
	c.listening = nil
	c.listenMu.Unlock()
	if on != nil {
		_ = on.s.Close()
	}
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
