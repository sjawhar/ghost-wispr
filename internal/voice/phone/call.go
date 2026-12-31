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
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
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

// The states of a write in turnWrites.
const (
	writeQueued = "queued" // an answer, review or decline waiting its undo time
	writeDone   = "done"   // a write made at once: a comment, a message, an undo
	writeSent   = "sent"   // a queued write Dispatch took
)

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
	speaker *Speaker
	out     *audio.Output
	mic     chan audio.Frame
	conv    voice.Conversation
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	remove  func()
	logf    func(string, ...any)

	mu         sync.Mutex
	pcm        []int16 // microphone samples short of a frame
	heard      string  // Sami's words since the voice last spoke
	heardAt    time.Time
	voiceSince bool // the voice spoke since Sami's last words
	speaking   bool
	speech     uint64
	cutSpeech  uint64
	inFlight   int // write calls running
	// turnWrites is each ask written since Sami's last words ("" for a
	// write on no ask), by its state: writeQueued, writeDone or writeSent.
	turnWrites  map[string]string
	speechText  map[uint64]string    // what each speech said so far
	speechLast  map[uint64]time.Time // when each speech's latest words came
	flagged     map[uint64]bool      // speeches the claim check flagged
	skipped     map[uint64]bool      // speeches not checked while a write ran
	fragments   map[string]string    // fragment to text, until delivered
	fragmentAt  map[string]time.Time // when each fragment's words came, until delivered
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
	text string
	at   time.Time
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
	c := &Call{cfg: *cfg, mic: make(chan audio.Frame, micQueue), done: make(chan struct{}),
		turnWrites: map[string]string{}, speechText: map[uint64]string{}, speechLast: map[uint64]time.Time{}, flagged: map[uint64]bool{},
		skipped: map[uint64]bool{}, fragments: map[string]string{}, fragmentAt: map[string]time.Time{}, logf: cfg.Logf}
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
			c.mu.Lock()
			c.speaking, c.speech, c.voiceSince = true, e.Speech, true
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
			// can end cut, or end before the receipt is said.
			c.mu.Lock()
			c.speaking = false
			for s := range c.speechLast {
				if s+20 < e.Speech {
					delete(c.speechLast, s)
				}
			}
			c.mu.Unlock()
			off := false
			c.page(&pageMessage{Type: "state", Speaking: &off, Speech: e.Speech})
		case voice.Call:
			call := e.Call
			// Registered before it runs: a cancel that comes next stops it,
			// and an id seen before is not run again.
			if !c.cfg.Functions.Begin(c.ctx, call.ID) {
				c.cfg.Audit.Write(call.ID, "call_repeated", map[string]any{"function": call.Name})
				go c.answer(&call, refused("A function call with this id was already run or cancelled."))
				continue
			}
			go c.runCall(&call)
		case voice.Cancelled:
			c.cfg.Functions.Cancel(e.CallID)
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
	// Echo is judged first, against the words the voice is saying now and
	// those it said in the last echoWindow: a text judged echo is not
	// Sami's, so it is not taken as his words for a write.
	c.mu.Lock()
	var said []string
	if c.speaking {
		said = append(said, c.speechText[c.speech])
	}
	for _, s := range c.recentSaid {
		if now.Sub(s.at) <= echoWindow {
			said = append(said, s.text)
		}
	}
	speaking, speech, cut := c.speaking, c.speech, c.cutSpeech
	c.mu.Unlock()
	share, words := echoShare(text, strings.Join(said, " "))
	echo := words >= 2 && share >= echoAt
	c.page(&pageMessage{Type: "heard", Text: text})
	c.cfg.Audit.Write("", "heard", map[string]any{"text": text, "while_speaking": speaking, "echo_share": share})
	if echo {
		c.cfg.Audit.Write("", "echo_suspect", map[string]any{"text": text, "share": share})
		return
	}
	c.mu.Lock()
	if c.voiceSince {
		c.heard, c.voiceSince = "", false
		clear(c.turnWrites)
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
	if speaking && speech != cut {
		c.mu.Lock()
		c.cutSpeech = speech
		c.mu.Unlock()
		c.out.Cancel(audio.InputVoice)
		c.cfg.Audit.Write("", "barge_in", map[string]any{"speech": speech, "text": text})
	}
}

func (c *Call) onSaid(e *voice.TalkEvent) {
	now := time.Now()
	c.mu.Lock()
	c.voiceSince = true
	if e.Fragment != "" {
		c.fragments[e.Fragment] = e.Text
		c.fragmentAt[e.Fragment] = now
	}
	c.speechText[e.Speech] += e.Text
	c.speechLast[e.Speech] = now
	c.recentSaid = append(c.recentSaid, saidAt{text: e.Text, at: now})
	for len(c.recentSaid) > 0 && now.Sub(c.recentSaid[0].at) > 30*time.Second {
		c.recentSaid = c.recentSaid[1:]
	}
	c.mu.Unlock()
	c.page(&pageMessage{Type: "said", Text: e.Text, Speech: e.Speech, Fragment: e.Fragment})
	c.checkClaim(e.Speech)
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
	written := maps.Clone(c.turnWrites)
	c.mu.Unlock()
	why, queued := c.falseClaim(text, written)
	if why == "" {
		return
	}
	c.mu.Lock()
	if c.flagged[speech] {
		c.mu.Unlock()
		return
	}
	c.flagged[speech] = true
	c.mu.Unlock()
	c.cfg.Audit.Write("", "false_claim", map[string]any{"speech": speech, "text": text, "why": why})
	if queued {
		c.page(&pageMessage{Type: "warning", Text: "The voice said it was sent; " + why})
		go c.context("Correction from the program: you said it was sent, but " + why + " Tell Sami plainly in one sentence that it is queued and not sent yet.")
		return
	}
	c.page(&pageMessage{Type: "warning", Text: "The voice said something was done that was not: " + why})
	go c.context("Correction from the program: you said that something was posted, sent, answered, approved or declined, but " + why + " Tell Sami plainly at once that it was not done, and ask what he wants.")
}

// falseClaim says why text claims a write that the record does not hold,
// or "". written holds the asks written since Sami's last words, by state.
// queued is set when the claim is that a write still queued was sent.
func (c *Call) falseClaim(text string, written map[string]string) (why string, queued bool) {
	labels := c.cfg.Functions.Labels()
	var all []string
	for _, l := range labels {
		all = append(all, l...)
	}
	sent := ClaimsSent(text)
	if !sent && !ClaimsWrite(text, all) {
		return "", false
	}
	if len(written) == 0 {
		return "no write was made since Sami last spoke.", false
	}
	// A claim that names another ask's option is about that ask.
	t := " " + norm(text) + " "
	for ask, ls := range labels {
		if _, ok := written[ask]; ok {
			continue
		}
		for _, l := range ls {
			if n := norm(strings.ReplaceAll(strings.ToLower(l), "(recommended)", "")); len(n) >= 4 && strings.Contains(t, " "+n+" ") {
				return "nothing was written on the ask whose option it named.", false
			}
		}
	}
	if sent {
		for _, state := range written {
			if state != writeQueued {
				return "", false
			}
		}
		return "it is queued, not sent yet: it leaves a few seconds after you finish speaking, unless Sami says undo.", true
	}
	return "", false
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
	c.mu.Lock()
	var texts []string
	var toldAt time.Time
	for _, f := range frags {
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
	c.mu.Unlock()
	text := strings.Join(texts, "")
	c.page(&pageMessage{Type: "delivered", Fragments: frags, Outcome: outcome, Speech: e.Speech})
	if strings.TrimSpace(text) != "" {
		c.cfg.Audit.Write("", "said_"+outcome, map[string]any{"speech": e.Speech, "text": text})
	}
	if e.Outcome == voice.OutcomeConfirmed && !toldAt.IsZero() {
		// Sami heard these words to their end: they can tell him of each
		// write queued before them, so his time to undo starts now (again,
		// for a receipt after a "let me check").
		c.cfg.Functions.Queue().Arm(toldAt)
		c.sendQueue()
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
	allowed := !writes || c.writeAllowed()
	c.mu.Lock()
	call.Heard, call.HeardFrom = c.heard, c.heardAt
	call.SessionID = c.cfg.SessionID
	call.At = time.Now()
	if writes && allowed {
		c.inFlight++
	}
	c.mu.Unlock()
	c.page(&pageMessage{Type: "call", ID: call.ID, Name: call.Name, Args: cut(string(call.Args), 300)})
	if !allowed {
		r := c.cfg.Functions.Refuse(call, noWrite)
		c.page(&pageMessage{Type: "result", ID: call.ID, Name: call.Name, Status: string(r.Status), Output: cut(r.Output, 400)})
		c.answer(call, r)
		return
	}
	r := c.cfg.Functions.Run(c.ctx, call)
	var recheck []uint64
	if writes {
		ask := c.cfg.Functions.AskOf(call, r)
		state := writeDone
		switch call.Name {
		case "answer_ask", "review", "decline_ask":
			state = writeQueued
		}
		c.mu.Lock()
		c.inFlight--
		if r.Status == tools.StatusOK {
			c.turnWrites[ask] = state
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
		c.mu.Lock()
		if _, ok := c.turnWrites[n.Ask]; ok && n.Ask != "" {
			c.turnWrites[n.Ask] = writeSent
		}
		c.mu.Unlock()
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
	c.mu.Unlock()
	c.cancel()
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
