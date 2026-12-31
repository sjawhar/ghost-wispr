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
	"regexp"
	"slices"
	"strconv"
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

// keepConfirmed is how many speeches Sami heard to their end are kept, for
// the proposal a "yes" agrees to.
const keepConfirmed = 10

// announceWordTime is how long the page takes to speak one word of an
// announcement: the echo check holds its text that long.
const announceWordTime = 400 * time.Millisecond

// receiptMark is what a receipt says besides what it names: that the write
// is queued, waits, or can be undone. Such a word never makes a receipt by
// itself ("the CI job took twelve seconds").
var receiptMark = regexp.MustCompile(`\b(?:queued|will wait|seconds|undo)\b`)

// receiptGeneric are words every receipt says (receiptText): they name no
// write, so they never count among its distinctive words.
var receiptGeneric = map[string]bool{"queued": true, "queue": true, "leaves": true, "leave": true, "seconds": true,
	"unless": true, "undo": true, "few": true, "six": true, "seven": true, "eight": true, "nine": true, "ten": true}

// receiptGrace is how long a receipt still holds its write after the speech
// that says it ended, for the engine's word whether Sami heard it to its
// end: an engine decides a speech's last words once their samples have
// played, within a second or two of its end. A speech that ended with no
// such word holds it no longer (Release).
const receiptGrace = 3 * time.Second

// What receiptHeard found of a receipt.
const (
	receiptPending = iota // a word of it is still to be decided
	receiptWhole          // Sami heard it to its end
	receiptCut            // he did not: cut, held back, or it may not have played
)

// titleKey is an issue's key in a title ("ABC-12"): an id the voice never
// says, so a receipt leaves it out.
var titleKey = regexp.MustCompile(`\b[A-Z][A-Z0-9]*-[0-9]+\b`)

// emptyBrackets are what a title keeps of "(ABC-12)" without its key.
var emptyBrackets = regexp.MustCompile(`\(\s*\)|\[\s*\]`)

// turnAct is a write made in Sami's current turn: the act it made (q1, c1,
// m1), the function, the ask it acted on, and for a write whose outcome is
// settled in its result (one that failed, an undo), that outcome.
type turnAct struct {
	act, kind, ask, state string
}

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
	// grace is receiptGrace: tests shorten it.
	grace time.Duration
	// engineCuts is set for an engine that cuts its own speech when Sami
	// talks over it, and then reports the speech playing unknown:
	// Deepgram's UserStartedSpeaking. GPT-Live cuts only for the call
	// (onHeard), and a word of its speech can be unknown with no cut at
	// all (one it could not time).
	engineCuts bool

	mu         sync.Mutex
	pcm        []int16 // microphone samples short of a frame
	heard      string  // Sami's words since the voice last spoke
	heardAt    time.Time
	voiceSince bool // the voice spoke since Sami's last words
	speaking   bool
	speech     uint64
	cutSpeech  uint64
	inFlight   int // write calls running
	// turnActs is each write made since Sami's last words.
	turnActs    []turnAct
	speechText  map[uint64]string    // what each speech said so far
	speechFirst map[uint64]time.Time // when each speech's first words came
	speechLast  map[uint64]time.Time // when each speech's latest words came
	// speechFrags is each speech's fragments, in the order said, with when
	// each came; fragOutcome is each fragment's delivery, once decided.
	speechFrags map[uint64][]saidFrag
	fragOutcome map[string]voice.Outcome
	// speechStarted is where the audio of each speech that began on the
	// speaker (SpeechStarted) began in its play order (Speaker.Position),
	// speechEnd when each ended, and cutAt when the call cut each for Sami's
	// words: what each played, for the echo check.
	speechStarted map[uint64]int64
	speechEnd     map[uint64]time.Time
	cutAt         map[uint64]time.Time
	// receipts is, for each speech, the queued writes whose receipt it says
	// (receiptText), held (Queue.Hold) until Sami has heard the receipt to
	// its end (Arm), or it is cut or ends unheard (Release).
	receipts map[uint64][]string
	// confirmed is each recent speech Sami heard to its end, with when its
	// last words came: the last one before his words is what a "yes" says
	// yes to.
	confirmed []saidAt
	// presented is the ask the voice last presented to Sami (read_ask, or a
	// speech that names it), and when.
	presented   string
	presentedAt time.Time
	flagged     map[uint64]bool      // speeches the claim check flagged
	skipped     map[uint64]bool      // speeches not checked while a write ran
	fragments   map[string]string    // fragment to text, until delivered
	fragmentAt  map[string]time.Time // when each fragment's words came, until delivered
	// recentSaid is what the page itself said (Announced), until when.
	recentSaid  []saidAt
	lastHeardAt time.Time
	// lastNoteAt is when the program last told the engine something (an
	// agent's reply, a write's outcome, a correction): words Sami did not
	// say, which a write must not follow without his.
	lastNoteAt time.Time
	firstAudio bool
	closed     bool
	saved      []voice.SeedTurn
}

type saidAt struct {
	text   string
	at     time.Time
	speech uint64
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
}

// StartCall opens the voice's conversation for a call.
func StartCall(ctx context.Context, cfg *CallConfig) (*Call, error) {
	c := &Call{cfg: *cfg, mic: make(chan audio.Frame, micQueue), done: make(chan struct{}), grace: receiptGrace,
		engineCuts: cfg.Voice.Engine() == config.VoiceEngineDGAgent,
		speechText: map[uint64]string{}, speechFirst: map[uint64]time.Time{}, speechLast: map[uint64]time.Time{}, receipts: map[uint64][]string{},
		speechFrags: map[uint64][]saidFrag{}, fragOutcome: map[string]voice.Outcome{},
		speechStarted: map[uint64]int64{}, speechEnd: map[uint64]time.Time{}, cutAt: map[uint64]time.Time{},
		flagged: map[uint64]bool{}, skipped: map[uint64]bool{}, fragments: map[string]string{}, fragmentAt: map[string]time.Time{}, logf: cfg.Logf}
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
	conv, err := cfg.Voice.Open(c.ctx, &voice.Start{SessionID: cfg.SessionID, Seed: cfg.Seed, Functions: cfg.Functions.Functions(), Audio: c.mic, Out: c.out})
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
	cfg.Audit.Write("", "call_started", map[string]any{"session": cfg.SessionID, "engine": cfg.Voice.Engine()})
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
// When the voice falls 10 s behind, the oldest frame is dropped.
func (c *Call) Mic(data []byte) {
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

// Mute stops or restarts the voice's input.
func (c *Call) Mute(on bool) {
	if err := c.conv.Mute(on); err != nil {
		c.logf("phone: mute: %v", err)
	}
}

// Undo cancels a queued write from the page's button, and tells the voice.
func (c *Call) Undo(act string) {
	p, err := c.cfg.Functions.Queue().Undo(act)
	if err != nil {
		c.page(&pageMessage{Type: "warning", Text: err.Error()})
		return
	}
	c.cfg.Audit.Write("", "undone", map[string]any{"act": p.Act, "kind": p.Kind, "ask": p.AskID, "title": p.Title, "by": "page"})
	c.context("Sami pressed undo on the screen: the queued " + p.Summary + " on " + p.Title + " was cancelled and nothing was sent.")
	c.sendQueue()
}

func (c *Call) context(text string) {
	c.mu.Lock()
	c.lastNoteAt = time.Now()
	c.mu.Unlock()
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
		case voice.SpeechEnded:
			// A queued write's undo time starts when Sami has heard the
			// words that tell him of it (onDelivered), not here: a speech
			// can end cut, or end before the receipt is said. A receipt
			// it said holds its write receiptGrace more at most, for the
			// engine's word on its delivery (endReceipts).
			c.mu.Lock()
			c.speaking = false
			c.speechEnd[e.Speech] = time.Now()
			c.pruneLocked(e.Speech)
			grace := c.grace
			c.mu.Unlock()
			ended := e.Speech
			time.AfterFunc(grace, func() { c.endReceipts(ended) })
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
			// A worker the functions count: shutdown waits for it before it
			// sends the queue.
			if !c.cfg.Functions.Go(func() { c.runCall(&call) }) {
				r := c.fc.Refuse(&call, "The voice is stopping: nothing was run.", "Tell Sami the voice is stopping and nothing was done.")
				go c.answer(&call, r)
			}
		case voice.Cancelled:
			// A write the call queued before the cancel came is undone: the
			// engine takes no answer of a call it withdrew.
			if p, ok := c.fc.Cancel(e.CallID); ok {
				c.sendQueue()
				go c.context("Program note: a function call was withdrawn, so the queued " + p.Summary + " on " + p.Title + " was cancelled and nothing was sent.")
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
	now := time.Now()
	// Echo is judged first, against the words the voice played (the speech
	// playing now, and those that ended in the last echoWindow): a text
	// judged echo is not Sami's, so it is not taken as his words for a
	// write. Words whose audio never played are not compared: Sami saying
	// them is no echo.
	played := c.speaker.Position().Played
	c.mu.Lock()
	said := c.playedLocked(now, played)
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
// That audio runs from where the speech began to played, or to where a
// later speech began: a flush gives the places of what it took back to
// what comes after, so a later start can lie before an earlier one. It
// holds too what the page itself said (Announced). Words of a speech whose
// audio never began, that came after its cut, or that its played audio
// cannot hold never played. A speech's fragments join as the engine split
// them (a word can be two fragments), speeches with a space. c.mu is held.
func (c *Call) playedLocked(now time.Time, played int64) string {
	starts := slices.Sorted(maps.Keys(c.speechStarted))
	until := make(map[uint64]int64, len(starts))
	bound := played
	for i := len(starts) - 1; i >= 0; i-- {
		until[starts[i]] = bound
		bound = min(bound, c.speechStarted[starts[i]])
	}
	var parts []string
	for _, s := range slices.Sorted(maps.Keys(c.speechFrags)) {
		start, started := c.speechStarted[s]
		if !started {
			continue
		}
		room := echoRunes(until[s] - start)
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
			outcome := c.fragOutcome[f.key]
			switch {
			case cut && f.at.After(cutAt) || outcome == voice.OutcomeHeld || !playing && now.Sub(at) > echoWindow:
				b.WriteByte(' ')
			case outcome == voice.OutcomeConfirmed:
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
			}
			delete(c.speechFrags, x)
		}
	}
	maps.DeleteFunc(c.speechStarted, func(x uint64, _ int64) bool { return old(x) })
	maps.DeleteFunc(c.speechEnd, func(x uint64, _ time.Time) bool { return old(x) })
	maps.DeleteFunc(c.cutAt, func(x uint64, _ time.Time) bool { return old(x) })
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
	if _, ok := c.speechFirst[e.Speech]; !ok {
		c.speechFirst[e.Speech] = now
	}
	first, text := c.speechFirst[e.Speech], c.speechText[e.Speech]
	held := slices.Clone(c.receipts[e.Speech])
	c.mu.Unlock()
	// A speech that says a queued write's receipt holds its fallback until
	// Sami has heard the receipt to its end (onDelivered), or the speech
	// ends unheard (endReceipts), so its undo time is never over before.
	q := c.cfg.Functions.Queue()
	items, wait := q.Items(), q.Wait()
	var hold []string
	for i := range items {
		p := &items[i]
		if p.State == StateQueued && !p.armed && !slices.Contains(held, p.Act) && isReceipt(p, wait, first, text) {
			q.Hold(p.Act)
			hold = append(hold, p.Act)
		}
	}
	if len(hold) > 0 {
		c.mu.Lock()
		c.receipts[e.Speech] = append(c.receipts[e.Speech], hold...)
		c.mu.Unlock()
	}
	c.page(&pageMessage{Type: "said", Text: e.Text, Speech: e.Speech, Fragment: e.Fragment})
	c.checkClaim(e.Speech)
}

// isReceipt reports whether a speech whose first words came at first and
// that says text says the receipt of queued write p (receiptText, for a
// queue that waits wait): it began after p was queued, and holds most of
// the receipt's distinctive words in its order, with a word that it is
// queued or can be undone (receiptEnd). A word every receipt says
// ("queued", "seconds", "undo") never makes one by itself.
func isReceipt(p *Pending, wait time.Duration, first time.Time, text string) bool {
	if !first.After(p.At) {
		return false
	}
	_, ok := receiptEnd(receiptText(p, wait), text)
	return ok
}

// receiptText is the receipt of queued write p, which the voice is given to
// say (Functions.queued): what the write sends, on which ask, and that it
// leaves wait after Sami heard this unless he says undo. It names no id:
// an issue key or "(an id)" is left out.
func receiptText(p *Pending, wait time.Duration) string {
	text := "Queued: " + speakable(strings.ReplaceAll(p.Summary, "his words", "your words"))
	if title := speakable(p.Title); title != "" {
		text += " on " + title
	}
	when := "in a few seconds"
	if n := int(wait.Round(time.Second) / time.Second); n >= 2 {
		when = "in " + strconv.Itoa(n) + " seconds"
	}
	return text + ". It leaves " + when + " unless you say undo."
}

// speakable is s without the ids it holds (an issue key, Plain's "(an
// id)"), the brackets they leave, and end marks.
func speakable(s string) string {
	s = strings.ReplaceAll(titleKey.ReplaceAllString(s, ""), "(an id)", "")
	s = strings.Join(strings.Fields(emptyBrackets.ReplaceAllString(s, "")), " ")
	return strings.Trim(s, " .?!:;,-")
}

// receiptKeys are receipt's words (norm), and its distinctive ones among
// them, in order, each once: three letters or more, and no stopword, no
// number and no word every receipt says (receiptGeneric).
func receiptKeys(receipt string) (keys, words []string) {
	words = strings.Fields(norm(receipt))
	seen := map[string]bool{}
	for _, w := range words {
		if len(w) < 3 || stopwords[w] || receiptGeneric[w] || strings.Trim(w, "0123456789") == "" || seen[w] {
			continue
		}
		seen[w] = true
		keys = append(keys, w)
	}
	return keys, words
}

// receiptEnd reports whether said says receipt, and the index of the
// receipt's last word among said's words (norm): it holds two in three of
// the receipt's distinctive words or more (receiptKeys; with none, four in
// five of all its words), in their order, and by its end a word that it
// is queued or can be undone (receiptMark). Its end is its last
// distinctive word said, or, when the rest of the receipt follows it ("It
// leaves in 8 seconds unless you say undo."), the last word of that rest.
func receiptEnd(receipt, said string) (end int, ok bool) {
	keys, words := receiptKeys(receipt)
	s := strings.Fields(norm(said))
	need := (2*len(keys) + 2) / 3
	var rest []string
	if len(keys) == 0 {
		keys, need = words, (4*len(words)+4)/5
	} else {
		i := len(words) - 1
		for words[i] != keys[len(keys)-1] {
			i--
		}
		rest = words[i+1:]
	}
	n, end := matchEnd(keys, s)
	if n == 0 || n < need {
		return 0, false
	}
	if next := s[end+1:]; len(rest) > 0 {
		next = next[:min(len(next), len(rest)+3)]
		if m, last := matchEnd(rest, next); m > 0 {
			end += 1 + last
		}
	}
	return end, receiptMark.MatchString(strings.Join(s[:end+1], " "))
}

// matchEnd is how many of a's words s holds in a's order (their longest
// common subsequence), and the index in s at which the earliest such match
// ends, or -1 for none.
func matchEnd(a, s []string) (n, end int) {
	row := make([]int, len(a)+1) // row[i]: the match of a[:i] in s so far
	end = -1
	for j, w := range s {
		diag := 0
		for i := 1; i <= len(a); i++ {
			up := row[i]
			if a[i-1] == w {
				row[i] = diag + 1
			} else if row[i-1] > row[i] {
				row[i] = row[i-1]
			}
			diag = up
		}
		if row[len(a)] > n {
			n, end = row[len(a)], j
		}
	}
	return n, end
}

// receiptHeardLocked says whether Sami heard to its end the receipt of
// queued write p (for a queue that waits wait) that speech s says: each
// fragment of s up to the receipt's last word delivered confirmed
// (receiptWhole); one of them held back, cut or maybe not played
// (receiptCut); or one of them still undecided (receiptPending). GPT-Live
// confirms a speech a fragment at a time: a confirmation that does not
// reach the receipt's end arms nothing. c.mu is held.
func (c *Call) receiptHeardLocked(s uint64, p *Pending, wait time.Duration) int {
	end, ok := receiptEnd(receiptText(p, wait), c.speechText[s])
	if !ok {
		return receiptCut
	}
	var text strings.Builder
	for _, f := range c.speechFrags[s] {
		switch c.fragOutcome[f.key] {
		case 0:
			return receiptPending
		case voice.OutcomeConfirmed:
		default:
			return receiptCut
		}
		text.WriteString(f.text)
		if len(strings.Fields(norm(text.String()))) > end {
			return receiptWhole
		}
	}
	return receiptPending
}

// holdsLocked reports whether a speech still holds act's receipt. c.mu is
// held.
func (c *Call) holdsLocked(act string) bool {
	for _, acts := range c.receipts {
		if slices.Contains(acts, act) {
			return true
		}
	}
	return false
}

// endReceipts lets go of the writes whose receipts speeches up to s still
// hold, receiptGrace after s ended: the engine never said whether Sami
// heard them to their end, so the fallback may send them (Release).
func (c *Call) endReceipts(s uint64) {
	c.mu.Lock()
	var acts []string
	for x, held := range c.receipts {
		if x <= s {
			acts = append(acts, held...)
			delete(c.receipts, x)
		}
	}
	acts = slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(acts))), c.holdsLocked)
	c.mu.Unlock()
	if len(acts) == 0 {
		return
	}
	for _, act := range acts {
		c.cfg.Functions.Queue().Release(act)
	}
	c.cfg.Audit.Write("", "receipt_released", map[string]any{"acts": acts, "speech": s, "why": "the speech ended with no word that Sami heard the receipt to its end"})
	c.sendQueue()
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
// whether the write it speaks of is still queued.
type claimFault struct {
	why, warn, tell string
	queued          bool
}

// notDone is a claim of a write that was not made: Sami is told so.
func notDone(why string) claimFault {
	return claimFault{why: why, warn: "The voice said something was done that was not: ", tell: "Tell Sami plainly at once that it was not done, and ask what he wants."}
}

// falseClaim says why text claims a write that the record does not hold,
// or "". acts are the writes made since Sami's last words. A claim that a
// write was sent holds only when every write it can speak of (by its words'
// kind, and by the ask whose option it names) settled sent; queued is set
// when one of them is still queued.
func (c *Call) falseClaim(text string, acts []turnAct) (why string, queued bool) {
	f := c.claimFaultOf(text, acts)
	return f.why, f.queued
}

// claimFaultOf is falseClaim with what the voice must tell Sami: that the
// write was not done, that it is queued, or, when Dispatch gave no clear
// answer for one of the writes the claim speaks of, that it may or may not
// have reached Dispatch, never that it was not done.
func (c *Call) claimFaultOf(text string, acts []turnAct) claimFault {
	labels := c.cfg.Functions.Labels()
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
	written := map[string]bool{}
	for _, a := range acts {
		written[a.ask] = true
	}
	// A claim that names an ask's option is about that ask.
	t := " " + norm(text) + " "
	named := map[string]bool{}
	for ask, ls := range labels {
		for _, l := range ls {
			if n := norm(strings.ReplaceAll(strings.ToLower(l), "(recommended)", "")); len(n) >= 4 && strings.Contains(t, " "+n+" ") {
				if !written[ask] {
					return notDone("nothing was written on the ask whose option it named.")
				}
				named[ask] = true
			}
		}
	}
	if !sent {
		return claimFault{}
	}
	kinds := claimKinds(text)
	var states []string
	for _, a := range acts {
		if len(kinds) > 0 && !slices.Contains(kinds, a.kind) || len(named) > 0 && !named[a.ask] {
			continue
		}
		state := a.state
		if state == "" {
			state = c.cfg.Functions.ActState(a.act)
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
	}
	for _, state := range states {
		if state != StateSent {
			return claimFault{why: "it is queued, not sent yet: it leaves a few seconds after you finish speaking, unless Sami says undo.",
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
	confirmed := e.Outcome == voice.OutcomeConfirmed
	frags := e.Fragments
	if len(frags) == 0 && e.Fragment != "" {
		frags = []string{e.Fragment}
	}
	paused := c.speaker.Paused()
	c.mu.Lock()
	// The engine cut the speech playing (engineCuts), and the page paused
	// for Sami holds the mixer in a Write, away from the engine's cancel,
	// unless the Speaker knows of the cut: a Cut lets that Write go now,
	// and the Drop the engine's cancel brings follows (the end-to-end run
	// int-3: with the stall alone, old audio played 600 ms past the cut).
	engineCut := c.engineCuts && e.Outcome == voice.OutcomeUnknown && paused &&
		e.Speech != 0 && c.speaking && e.Speech == c.speech && c.cutSpeech != e.Speech
	if engineCut {
		c.cutSpeech = e.Speech
		c.cutAt[e.Speech] = time.Now()
	}
	var texts []string
	var toldAt time.Time
	for _, f := range frags {
		if _, ok := c.fragments[f]; ok {
			c.fragOutcome[f] = e.Outcome
		}
		texts = append(texts, c.fragments[f])
		if at := c.fragmentAt[f]; at.After(toldAt) {
			toldAt = at
		}
		delete(c.fragments, f)
		delete(c.fragmentAt, f)
	}
	if toldAt.IsZero() {
		toldAt = c.speechLast[e.Speech]
	}
	text := strings.Join(texts, "")
	heard := ""
	if confirmed && strings.TrimSpace(text) != "" {
		// What Sami heard of this speech so far.
		if n := len(c.confirmed); n > 0 && c.confirmed[n-1].speech == e.Speech {
			c.confirmed[n-1].text += text
			c.confirmed[n-1].at = toldAt
		} else {
			c.confirmed = append(c.confirmed, saidAt{text: text, at: toldAt, speech: e.Speech})
			if len(c.confirmed) > keepConfirmed {
				c.confirmed = c.confirmed[len(c.confirmed)-keepConfirmed:]
			}
		}
		heard = c.confirmed[len(c.confirmed)-1].text
	}
	held := map[uint64][]string{}
	for s, acts := range c.receipts {
		held[s] = slices.Clone(acts)
	}
	first := c.speechFirst[e.Speech]
	c.mu.Unlock()
	if engineCut {
		c.speaker.Cut()
		c.cfg.Audit.Write("", "engine_cut", map[string]any{"speech": e.Speech, "why": "the engine reported the speech playing unknown while the page paused for Sami"})
	}
	c.page(&pageMessage{Type: "delivered", Fragments: frags, Outcome: outcome, Speech: e.Speech})
	if strings.TrimSpace(text) != "" {
		c.cfg.Audit.Write("", "said_"+outcome, map[string]any{"speech": e.Speech, "text": text})
	}
	// A receipt Sami heard to its end starts its write's undo time, once
	// (Arm). One cut, held back or maybe not played lets the fallback send
	// the write (Release), unless another speech still says its receipt.
	// One with a word still undecided holds it on, until the engine
	// decides it, its speech ends (endReceipts), or the queue's bound.
	q := c.cfg.Functions.Queue()
	items, wait := q.Items(), q.Wait()
	type heldAct struct {
		speech uint64
		act    string
	}
	var armed []string
	var cut []heldAct
	for s, acts := range held {
		for _, act := range acts {
			got := receiptCut
			for i := range items {
				if items[i].Act == act && items[i].State == StateQueued {
					c.mu.Lock()
					got = c.receiptHeardLocked(s, &items[i], wait)
					c.mu.Unlock()
				}
			}
			switch got {
			case receiptWhole:
				armed = append(armed, act)
			case receiptCut:
				cut = append(cut, heldAct{s, act})
			}
		}
	}
	if len(armed) > 0 || len(cut) > 0 {
		c.mu.Lock()
		for _, h := range cut {
			c.receipts[h.speech] = slices.DeleteFunc(c.receipts[h.speech], func(act string) bool { return act == h.act })
		}
		for s := range c.receipts {
			c.receipts[s] = slices.DeleteFunc(c.receipts[s], func(act string) bool { return slices.Contains(armed, act) })
			if len(c.receipts[s]) == 0 {
				delete(c.receipts, s)
			}
		}
		var release []string
		for _, h := range cut {
			if !slices.Contains(armed, h.act) && !slices.Contains(release, h.act) && !c.holdsLocked(h.act) {
				release = append(release, h.act)
			}
		}
		c.mu.Unlock()
		for _, act := range slices.Compact(slices.Sorted(slices.Values(armed))) {
			q.Arm(act)
		}
		for _, act := range release {
			q.Release(act)
		}
		if len(armed) > 0 {
			c.cfg.Audit.Write("", "receipt_heard", map[string]any{"acts": armed, "speech": e.Speech})
		}
		c.sendQueue()
	}
	if heard != "" {
		c.presentedBy(heard, first, toldAt)
	}
}

// presentedBy takes words of a speech Sami heard, whose first words came
// at began and last at at, as the voice presenting the ask they carry
// (Functions.Heard): the ask they name best, or the one a read_ask read
// before the speech began. A read counts as told to Sami from then on, not
// when it returned, and "approve it" acts on that ask.
func (c *Call) presentedBy(text string, began, at time.Time) {
	id := c.cfg.Functions.Heard(text, began)
	if id == "" {
		return
	}
	c.mu.Lock()
	c.presented, c.presentedAt = id, at
	c.mu.Unlock()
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

// turnLocked is the turn a write in Sami's current words is bound to. c.mu
// is held.
func (c *Call) turnLocked() Turn {
	t := Turn{Words: c.heard, Since: c.heardAt}
	for i := len(c.confirmed) - 1; i >= 0; i-- {
		if c.confirmed[i].at.Before(c.heardAt) {
			t.Proposal = c.confirmed[i].text
			break
		}
	}
	if c.presented != "" && c.presentedAt.Before(c.heardAt) {
		t.Presented = c.presented
	}
	return t
}

func (c *Call) runCall(call *tools.Call) {
	writes := c.cfg.Functions.Writes(call.Name)
	allowed := !writes || c.writeAllowed()
	c.mu.Lock()
	call.Heard, call.HeardFrom = c.heard, c.heardAt
	call.SessionID = c.cfg.SessionID
	call.At = time.Now()
	turn := c.turnLocked()
	c.mu.Unlock()
	c.page(&pageMessage{Type: "call", ID: call.ID, Name: call.Name, Args: cut(string(call.Args), 300)})
	why, say := "", ""
	switch {
	case !allowed:
		why, say = noWrite, noWriteSay
	case writes:
		// The write must be what Sami's own words ask for, on what they
		// name or the ask the voice presented to him.
		why, say = c.cfg.Functions.Authorize(call, turn)
	}
	if why != "" {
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
	// A read_ask read presents its ask only once Sami has heard the speech
	// that carries it (presentedBy), not when it returns.
	var recheck []uint64
	if writes {
		a := turnAct{act: actOf(r), kind: call.Name, ask: c.cfg.Functions.AskOf(call, r)}
		switch {
		case r.Status == tools.StatusUnknown:
			a.state = StateUnknown
		case r.Status == tools.StatusError:
			a.state = StateFailed
		case r.Status == tools.StatusOK && call.Name == "undo":
			a.act, a.state = "", StateSent // the undo is made; its act is the write undone
		}
		c.mu.Lock()
		c.inFlight--
		if a.act != "" || a.state != "" {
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

func (c *Call) onNote(n *Note) {
	c.page(&pageMessage{Type: "note", Note: n})
	c.sendQueue()
	switch n.Kind {
	case "sent":
		go c.context("Program note: the queued " + n.Text + " on " + n.Title + " was sent to Dispatch.")
	case "failed":
		go c.context("Program note: the queued write on " + n.Title + " did NOT go through: " + n.Text + ". Tell Sami at once, in one sentence.")
	case "unknown":
		go c.context("Program note: the queued write on " + n.Title + " may or may not have been made: " + n.Text + ". Tell Sami at once, in one sentence, to check it in Dispatch.")
	case "agent_reply":
		go c.context("Program note: " + n.Title + " replied to Sami's message: " + n.Text + "\nTell Sami a reply came; read it when he asks.")
	}
}

// sendQueue shows the page the queued writes.
func (c *Call) sendQueue() {
	items := c.cfg.Functions.Queue().Items()
	rows := make([]queueRow, 0, len(items))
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

// Announced takes the text the page speaks itself (a failure's note) into
// the echo check, for as long as the page takes to speak it.
func (c *Call) Announced(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	until := time.Now().Add(time.Duration(len(strings.Fields(text))) * announceWordTime)
	c.mu.Lock()
	c.recentSaid = slices.DeleteFunc(c.recentSaid, func(s saidAt) bool { return time.Since(s.at) > 30*time.Second })
	c.recentSaid = append(c.recentSaid, saidAt{text: text, at: until})
	c.mu.Unlock()
}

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
	var held []string
	for _, acts := range c.receipts {
		held = append(held, acts...)
	}
	clear(c.receipts)
	c.mu.Unlock()
	c.cancel()
	// No speech plays now: the fallback may send what one held.
	for _, act := range held {
		c.cfg.Functions.Queue().Release(act)
	}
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
