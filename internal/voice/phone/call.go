// Package phone is Ghost Wispr's voice on a phone: a browser page and a
// voice (Deepgram's Voice Agent or GPT-Live) that acts as Sami's agent in
// Dispatch (INFRA-10431). One call is one conversation: the page's
// microphone is the voice's input, a Speaker is its Output's stream, and
// each function call runs on Functions, as soon as the voice makes it.
package phone

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"slices"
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

const (
	// answerWait bounds a message's delivery to the voice.
	answerWait = 10 * time.Second
	// echoWindow is how long after the voice's words a heard text that
	// repeats them counts as its echo.
	echoWindow = 2 * time.Second
	// quietWait is how long nobody spoke and nothing ran before the voice
	// is given a note to say.
	quietWait = time.Second
	// talkWait is how long after Sami began to speak their words may come.
	talkWait = 5 * time.Second
	// replyWait is how long the voice may leave something unanswered before
	// it is asked again.
	replyWait = 6 * time.Second
	// repeatWait is how long after the voice took a write back the same
	// write counts as its repeat, and not as a new order.
	repeatWait = 20 * time.Second
	// drainWait bounds the wait for an ended conversation's last events.
	drainWait = 30 * time.Second
	// maxTries is how often the voice is asked to say one note.
	maxTries = 3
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
	review  *reviewTurns

	mu           sync.Mutex
	pcm          []int16 // microphone samples short of a frame
	heard        string  // the caller's last words
	heards       int     // the number of caller turns
	exchangeBase int     // the last write's exchange before this call resumed
	speaking     bool
	speech       uint64
	newest       uint64 // the newest speech the voice has words of
	cutSpeech    uint64
	fragments    map[string]string // fragment to text, until delivered
	recent       []saidAt
	runs         map[string]*callRun
	running      int // the runs not done
	// busyUntil is when the call counts as quiet again (attend). due is
	// what the voice has not answered yet, since dueAt: Sami's words, or a
	// note; asked says it was asked for the answer again.
	busyUntil time.Time
	due       string
	dueAt     time.Time
	asked     bool
	notes     []*Note // what the voice is to say once it is quiet
	telling   []*Note // the notes it was asked to say, until Sami heard of them
	ended     bool    // the call takes no more notes
	saved     []voice.SeedTurn
}

type saidAt struct {
	text string
	at   time.Time
}

// reviewTurns keeps the latest caller turns across connections to the same
// conversation. Each write remembers the turn at which it was requested.
type reviewTurns struct {
	mu    sync.Mutex
	heard int
	turns []string
}

func (r *reviewTurns) add(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	const limit = 10
	r.heard++
	if len(r.turns) == limit {
		r.turns = slices.Delete(r.turns, 0, 1)
	}
	r.turns = append(r.turns, text)
}

func (r *reviewTurns) snapshot(filing bool) (int, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !filing {
		return r.heard, nil
	}
	return r.heard, append([]string{}, r.turns...)
}

func (r *reviewTurns) wrote(through int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// A caller can speak again while a write is in flight.
	covered := len(r.turns) - (r.heard - through)
	r.turns = slices.Delete(r.turns, 0, max(0, covered))
}

// callRun is one function call the voice made.
type callRun struct {
	key       string // its function and arguments
	writes    bool
	cancel    context.CancelFunc
	withdrawn bool // the voice took the call back: Sami spoke on
	heards    int  // Call.heards when it did, and when that was
	at        time.Time
	reused    bool // a repeat of it took its result
	answered  bool // the voice was given its result
	done      chan struct{}
	result    tools.Result // once done is closed
}

// pageMessage is one JSON message to the page.
type pageMessage struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Speech   uint64 `json:"speech,omitempty"`
	ID       string `json:"id,omitempty"`
	Name     string `json:"name,omitempty"`
	Args     string `json:"args,omitempty"`
	Status   string `json:"status,omitempty"`
	Output   string `json:"output,omitempty"`
	Note     *Note  `json:"note,omitempty"`
	Speaking *bool  `json:"speaking,omitempty"`
	Engine   string `json:"engine,omitempty"`
}

// StartCall opens the voice's conversation for a call.
func StartCall(ctx context.Context, cfg *CallConfig) (*Call, error) {
	c := &Call{cfg: *cfg, mic: make(chan audio.Frame, micQueue), done: make(chan struct{}),
		fragments: map[string]string{}, runs: map[string]*callRun{}, logf: cfg.Logf}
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
	c.exchangeBase, c.review = cfg.Functions.begin(cfg.SessionID, len(cfg.Seed.Turns) > 0)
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
	cfg.Audit.Write("", "call_started", map[string]any{"session": cfg.SessionID, "engine": cfg.Voice.Engine()})
	c.page(&pageMessage{Type: "ready", Engine: cfg.Voice.Engine()})
	c.remove = cfg.Functions.Listen(c.onNote)
	go c.events()
	go c.attend()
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

// tell gives the voice a fact with no answer wanted, and reports whether
// it took it.
func (c *Call) tell(text string) bool {
	ctx, cancel := context.WithTimeout(c.ctx, answerWait)
	defer cancel()
	c.cfg.Audit.Write("", "told", map[string]any{"text": text})
	if err := c.conv.Context(ctx, voice.ProgramNote+text); err != nil {
		c.logf("phone: context: %v", err)
		return false
	}
	return true
}

// prompt has the voice act on text now, as on a turn of Sami's. A voice
// with no such message is told it (voice.Prompter).
func (c *Call) prompt(text string) {
	p, ok := c.conv.(voice.Prompter)
	if !ok {
		c.tell(text)
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, answerWait)
	defer cancel()
	c.cfg.Audit.Write("", "prompted", map[string]any{"text": text})
	if err := p.Prompt(ctx, text); err != nil {
		c.logf("phone: prompt: %v", err)
	}
}

// busyLocked keeps the call from counting as quiet for d. c.mu is held.
func (c *Call) busyLocked(d time.Duration) {
	if until := time.Now().Add(d); until.After(c.busyUntil) {
		c.busyUntil = until
	}
}

// dueLocked says the voice owes an answer to text. c.mu is held.
func (c *Call) dueLocked(text string) {
	c.due, c.dueAt, c.asked = text, time.Now(), false
}

// againLocked has the notes the voice was asked to say and Sami did not
// hear wait for the next quiet. c.mu is held.
func (c *Call) againLocked() {
	again := slices.DeleteFunc(c.telling, func(n *Note) bool { return n.tries >= maxTries })
	c.notes, c.telling = append(again, c.notes...), nil
}

// attend speaks to the voice when the call is quiet: it gives it the notes
// it is to say, and asks it again for an answer it left out.
func (c *Call) attend() {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			if text := c.nextPrompt(); text != "" {
				c.prompt(text)
			}
		}
	}
}

// nextPrompt is what the voice is to act on now, or "".
func (c *Call) nextPrompt() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	switch {
	case c.speaking || c.running > 0 || now.Before(c.busyUntil):
		return ""
	case c.due != "":
		if now.Sub(c.dueAt) < replyWait {
			return ""
		}
		text := c.due
		if c.asked {
			c.due = ""
			c.againLocked()
			go c.page(&pageMessage{Type: "warning", Text: "The voice did not answer. Say it again."})
			c.cfg.Audit.Write("", "no_answer", map[string]any{"to": text})
			return ""
		}
		c.asked, c.dueAt = true, now
		return "You have not answered yet. " + text
	case len(c.notes) > 0:
		var says []string
		for _, n := range c.notes {
			n.tries++
			n.after = c.newest
			says = append(says, n.Say)
		}
		text := strings.Join(says, "\n")
		c.telling, c.notes = c.notes, nil
		c.dueLocked(text)
		return text
	}
	return ""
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
		case voice.UserSpeechStarted:
			c.mu.Lock()
			c.busyLocked(talkWait)
			c.mu.Unlock()
		case voice.Heard:
			c.onHeard(&e)
		case voice.Said:
			c.onSaid(&e)
		case voice.Delivered:
			c.onDelivered(&e)
		case voice.SpeechStarted:
			c.mu.Lock()
			c.speaking, c.speech, c.due = true, e.Speech, ""
			c.newest = max(c.newest, e.Speech)
			c.mu.Unlock()
			on := true
			c.page(&pageMessage{Type: "state", Speaking: &on, Speech: e.Speech})
			c.cfg.Audit.Write("", "speech_started", map[string]any{"speech": e.Speech})
		case voice.SpeechEnded:
			c.mu.Lock()
			c.speaking = false
			c.busyLocked(quietWait)
			c.againLocked()
			c.mu.Unlock()
			off := false
			c.page(&pageMessage{Type: "state", Speaking: &off, Speech: e.Speech})
		case voice.Call:
			c.onCall(&e.Call)
		case voice.Cancelled:
			c.withdraw(e.CallID)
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
	c.mu.Lock()
	var said []string
	for _, s := range c.recent {
		if now.Sub(s.at) <= echoWindow || c.speaking {
			said = append(said, s.text)
		}
	}
	share, words := echoShare(text, strings.Join(said, " "))
	echo := words >= 2 && share >= 0.6
	speaking := c.speaking
	cut := speaking && !echo && c.speech != c.cutSpeech
	if cut {
		c.cutSpeech = c.speech
	}
	c.heard = text
	c.busyUntil = now.Add(quietWait)
	if !echo {
		c.heards++
		c.review.add(text)
		// A note given as Sami began to speak may go unsaid: it waits for
		// the next quiet.
		c.againLocked()
		c.dueLocked("Sami said: " + text)
	}
	c.mu.Unlock()
	c.page(&pageMessage{Type: "heard", Text: text})
	c.cfg.Audit.Write("", "heard", map[string]any{"text": text, "while_speaking": speaking, "echo_share": share})
	// Sami talks over the voice: the engine yields by itself; what the
	// Output still holds of the speech is taken back at once, and the page
	// flushes.
	if cut {
		c.out.Cancel(audio.InputVoice)
		c.cfg.Audit.Write("", "barge_in", map[string]any{"text": text})
	}
}

func (c *Call) onSaid(e *voice.TalkEvent) {
	now := time.Now()
	c.mu.Lock()
	c.due = ""
	c.newest = max(c.newest, e.Speech)
	c.busyLocked(quietWait)
	if e.Fragment != "" {
		c.fragments[e.Fragment] = e.Text
	}
	c.recent = append(c.recent, saidAt{text: e.Text, at: now})
	for now.Sub(c.recent[0].at) > 30*time.Second {
		c.recent = c.recent[1:]
	}
	c.mu.Unlock()
	c.page(&pageMessage{Type: "said", Text: e.Text, Speech: e.Speech})
}

// onDelivered audits the voice's words with whether Sami heard them.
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
	for _, f := range frags {
		texts = append(texts, c.fragments[f])
		delete(c.fragments, f)
	}
	text := strings.TrimSpace(strings.Join(texts, " "))
	if e.Outcome == voice.OutcomeConfirmed {
		// Only words the voice said after it was asked can tell a note, and
		// "Let me check." tells nothing of one.
		told := func(n *Note) bool {
			if n.tries == 0 || e.Speech <= n.after {
				return false
			}
			n.heard += " " + text
			return speaksOf(n.heard, n.about)
		}
		c.telling, c.notes = slices.DeleteFunc(c.telling, told), slices.DeleteFunc(c.notes, told)
	} else {
		c.againLocked()
	}
	c.mu.Unlock()
	if text != "" {
		c.cfg.Audit.Write("", "said_"+outcome, map[string]any{"speech": e.Speech, "text": text})
	}
}

// sameArgs is args with its keys in order and no space between them, so
// that two calls with the same arguments have the same text.
func sameArgs(args json.RawMessage) string {
	var v any
	if json.Unmarshal(args, &v) != nil {
		return string(args)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(args)
	}
	return string(b)
}

// onCall runs a function call of the voice's. A call it makes twice runs
// once: one that repeats an id, or a write it took back and makes again on
// the words that interrupted it, gets the first one's result. The same
// write on later words is a new order.
func (c *Call) onCall(call *tools.Call) {
	r := &callRun{key: call.Name + " " + sameArgs(call.Args), writes: c.cfg.Functions.Writes(call), done: make(chan struct{})}
	c.mu.Lock()
	again := c.runs[call.ID]
	for _, x := range c.runs {
		if again == nil && r.writes && x.withdrawn && !x.reused && x.key == r.key && c.heards-x.heards <= 1 && time.Since(x.at) < repeatWait {
			again, x.reused = x, true
		}
	}
	ctx, cancel := context.WithCancel(c.ctx)
	r.cancel = cancel
	c.runs[call.ID] = r
	c.running++
	c.due = ""
	call.Heard, call.SessionID = c.heard, c.cfg.SessionID
	if call.At.IsZero() {
		call.At = time.Now()
	}
	call.Exchange = c.exchangeBase + c.heards
	var callerTurn int
	if r.writes && again == nil {
		callerTurn, call.ReviewTurns = c.review.snapshot(call.Name == "file_issue")
	}
	c.mu.Unlock()
	if r.writes && again == nil {
		if err := c.cfg.Functions.reserve(call); err != nil {
			c.logf("phone: reserve %s: %v", call.Name, err)
		}
	}
	c.page(&pageMessage{Type: "call", ID: call.ID, Name: call.Name, Args: cut(string(call.Args), 300)})
	c.cfg.Functions.Go(func() {
		defer r.cancel()
		c.run(ctx, call, r, again, callerTurn)
	})
}

func (c *Call) run(ctx context.Context, call *tools.Call, r, again *callRun, callerTurn int) {
	var result tools.Result
	if again != nil {
		<-again.done
		result = again.result
	} else {
		result = c.cfg.Functions.run(ctx, call, func() { c.review.wrote(callerTurn) })
	}
	r.result = result
	close(r.done)
	c.page(&pageMessage{Type: "result", ID: call.ID, Name: call.Name, Status: string(result.Status), Output: cut(result.Output, 400)})
	c.mu.Lock()
	withdrawn := r.withdrawn
	c.mu.Unlock()
	if !withdrawn {
		actx, cancel := context.WithTimeout(c.ctx, answerWait)
		err := c.conv.Answer(actx, call.ID, result)
		if err == nil {
			err = c.ctx.Err()
		}
		cancel()
		if err != nil {
			// The voice took the call back meanwhile, or the call ended.
			c.logf("phone: answer %s: %v", call.Name, err)
			withdrawn = true
		}
		// The time is the one after the send: a call the voice made while it
		// was under way does not know the result.
		c.cfg.Functions.Given(call, err == nil, time.Now())
	}
	c.mu.Lock()
	withdrawn = withdrawn || r.withdrawn // as it was answered
	r.answered = !withdrawn
	reused := r.reused // the repeat's answer tells the voice
	c.running--
	c.busyLocked(quietWait)
	if !withdrawn {
		c.dueLocked("Sami said: " + c.heard + " The result of " + call.Name + " came; go on with it.")
	}
	c.mu.Unlock()
	if withdrawn && r.writes && !reused {
		c.untold(r)
	}
}

// untold tells the voice how write r ended, which it took back and does not
// know of: to the voice the call was cancelled. It is told at once, so that
// it does not say so to Sami, and asked at the next quiet to go on.
func (c *Call) untold(r *callRun) {
	text := r.key + " finished with: " + cut(r.result.Output, 1000)
	if r.result.Status == tools.StatusOK {
		if c.ctx.Err() == nil {
			c.tell("Sami spoke as you made a call, so it shows as cancelled. It was made all the same: " + text + " Do not make it again, and do not say that it was cancelled.")
		}
		text += " It is done: do not make it again."
	}
	c.cfg.Functions.deliver(&Note{about: text, Say: "Sami was not told how this ended. " + text +
		" If Sami's order had more parts that are not done, do them now, unless Sami took it back. Then tell Sami in a few words what was done."})
}

// withdraw takes the voice's word that it took call id back, which it does
// when Sami speaks on. A read stops. A write goes on, and the voice is told
// how it ended: also when it was answered as the voice took the call back,
// as the voice then never read the answer.
func (c *Call) withdraw(id string) {
	c.mu.Lock()
	r := c.runs[id]
	crossed := false
	if r != nil {
		crossed = r.writes && r.answered && !r.withdrawn
		r.withdrawn, r.heards, r.at = true, c.heards, time.Now()
		if !r.writes {
			r.cancel()
		}
	}
	c.mu.Unlock()
	c.cfg.Audit.Write(id, "withdrawn", nil)
	if crossed {
		c.cfg.Functions.Go(func() { c.untold(r) })
	}
}

// onNote shows the page a note, and has the voice say one that Sami is to
// hear. It reports whether the call took it: an ended one does not.
func (c *Call) onNote(n *Note) bool {
	if n.Kind == "agent_reply" {
		n.Say = n.Title + " replied to Sami's message: \"" + n.Text + "\" Tell Sami in one or two sentences."
		n.about = n.Title + " " + n.Text
	}
	c.mu.Lock()
	ended := c.ended
	if !ended && n.Say != "" {
		c.notes = append(c.notes, n)
	}
	c.mu.Unlock()
	if !ended && n.Kind != "" {
		c.page(&pageMessage{Type: "note", Note: n})
	}
	return !ended
}

// Close ends the call.
func (c *Call) Close() {
	c.cancel()
	<-c.done
}

func (c *Call) end() {
	c.cancel()
	c.remove()
	// The Functions' Close waits for the drain, so that no write it still
	// takes is lost when the process ends.
	c.cfg.Functions.Go(c.drain)
	saved := c.conv.Saved()
	_ = c.conv.Close()
	_ = c.out.Close()
	c.mu.Lock()
	c.saved, c.ended = saved, true
	c.againLocked()
	unsaid := c.notes
	c.notes = nil
	c.mu.Unlock()
	for _, n := range unsaid {
		c.cfg.Functions.deliver(n)
	}
	c.cfg.Audit.Write("", "call_ended", map[string]any{"session": c.cfg.SessionID})
}

// drain makes the writes the voice had asked for when the call ended, and
// takes the rest of its events so that it can close. What says that a write
// is the repeat of another (onCall) counts here as it did in the call.
func (c *Call) drain() {
	late := time.After(drainWait)
	for {
		select {
		case e, ok := <-c.conv.Events():
			if !ok {
				return
			}
			switch {
			case e.Kind == voice.Heard:
				c.onHeard(&e)
			case e.Kind == voice.Cancelled:
				c.withdraw(e.CallID)
			case e.Kind == voice.Call && c.cfg.Functions.Writes(&e.Call):
				c.onCall(&e.Call)
			}
		case <-late:
			return
		}
	}
}

// Saved is the conversation's saved turns (heard words only), once it ended.
func (c *Call) Saved() []voice.SeedTurn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saved
}
