package phone

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The program's outcome lines: after a committed write's POST returns, the
// program itself says a fixed short line of its outcome through the call's
// speaker, so Sami hears whether it went out without the engine choosing
// to say so. The lines are made once, at start (MakeOutcomes), and writes
// run only when every line was made (FunctionsConfig.Outcomes).

// The reasons a failed or undone write was not sent (Note.Reason), each
// with its own line (failedLines). A failed note with no reason was never
// sent at all, such as a proposal dropped before it was committed: its line
// is lineNotSent, as an undone write's with no reason is.
const (
	reasonEdited      = "edited"      // the ask changed since it was read (ASK_EDITED and the other edit codes)
	reasonClosed      = "closed"      // the ask closed (ASK_CLOSED)
	reasonRefused     = "refused"     // Dispatch, or the program's own check before the request, refused it otherwise
	reasonStopped     = "stopped"     // the voice stopped before the write's undo time ended
	reasonUndelivered = "undelivered" // Dispatch made and keeps the message, but could not deliver it (errUndelivered)
	reasonEnded       = "ended"       // the call ended, or the voice stopped, before Sami answered a proposal (callEndedLocked)
	reasonRoute       = "route"       // the page reported no audio route when the proposal's clip came up to play (Functions.routeStart)
)

// sentLines is a sent write's line, by its kind; a review's by its kind and
// verdict. The answer's line names what was sent: Deepgram heard the one
// word "Sent." as "Set." on a live call, and a person on a loudspeaker may
// too. The deletion's and withdrawal's lines name theirs to match.
var sentLines = map[string]string{
	"answer_ask":               "Answer sent.",
	"review/" + verdictApprove: "Approved.",
	"review/" + verdictChanges: "Changes requested.",
	"comment":                  "Comment posted.",
	"ask_agent":                "Message sent.",
	"tell_agent":               "Message sent.",
	kindDelete:                 "Comment deleted.",
	kindWithdraw:               "Message withdrawn.",
	"decline_ask":              "Declined.",
}

// failedLines is the one table of a failed or undone write's line, by its
// reason code; a withdrawal Dispatch keeps undelivered has its own
// (lineWithdrawKept). No text from Dispatch is ever spoken.
var failedLines = map[string]string{
	reasonEdited:      "Not sent: the ask changed.",
	reasonClosed:      "Not sent: the ask is closed.",
	reasonStopped:     "Not sent: the voice stopped before the undo time ended.",
	reasonRefused:     "Not sent: it was refused.",
	reasonUndelivered: "Message kept, not delivered yet.",
	reasonEnded:       "Not sent: the call ended first.",
	reasonRoute:       "Not sent. I cannot time a yes on this audio route.",
}

const (
	lineSent    = "Sent."
	lineNotSent = "Not sent."
	lineUnknown = "Maybe not sent. Check it in Dispatch."
	// lineWithdrawKept is a withdrawal's line when Dispatch keeps it but
	// has not delivered it (reasonUndelivered): sent, but its session is
	// not running now or its delivery is not settled, or failed, as the
	// relay could not deliver it. Either way the agent has not got it, so
	// the message is not withdrawn yet.
	lineWithdrawKept = "Withdrawal kept, not delivered yet."
	// lineAway leads, once a call, the lines of the notes replayed to it:
	// outcomes that came while no call was on (Note.Replayed).
	lineAway = "While you were away:"
	// The lines of a turn of Sami's that nothing answered (watchTurn): a
	// plain yes or a plain no with nothing waiting, and any other turn.
	lineNoYes    = "Nothing is waiting for a yes."
	lineNoAnswer = "Nothing is waiting for an answer."
	lineAgain    = "Say that again?"
)

// watchLines are the lines of an unanswered turn, by its kind.
var watchLines = map[string]string{turnYes: lineNoYes, turnNo: lineNoAnswer, turnOther: lineAgain}

// outcomeLine is the line the program says of note n's outcome, and false
// for a note that is no write's outcome (an agent's reply).
func outcomeLine(n *Note) (string, bool) {
	if n.Write == kindWithdraw && n.Reason == reasonUndelivered && (n.Kind == "sent" || n.Kind == "failed") {
		return lineWithdrawKept, true
	}
	switch n.Kind {
	case "sent":
		key := n.Write
		if key == "review" {
			key += "/" + n.Verdict
		}
		if line, ok := sentLines[key]; ok {
			return line, true
		}
		return lineSent, true
	case "failed", "undone":
		if line, ok := failedLines[n.Reason]; ok {
			return line, true
		}
		return lineNotSent, true
	case "unknown":
		return lineUnknown, true
	}
	return "", false
}

// outcomeLines is every line the program says, each once, sorted: each
// line outcomeLine can give, lineAway, the lines that ask Sami to say yes
// again (againLines), and those of a turn nothing answered (watchLines).
func outcomeLines() []string {
	lines := []string{lineSent, lineNotSent, lineUnknown, lineWithdrawKept, lineAway}
	lines = slices.AppendSeq(lines, maps.Values(sentLines))
	lines = slices.AppendSeq(lines, maps.Values(failedLines))
	lines = slices.AppendSeq(lines, maps.Values(againLines))
	lines = slices.AppendSeq(lines, maps.Values(watchLines))
	slices.Sort(lines)
	return slices.Compact(lines)
}

// failReason is the reason code of a write that failed: a message
// Dispatch keeps but could not deliver, the ask edited or closed (by
// Dispatch's codes, refusalReason), or else refused, by Dispatch or by the
// program's own check before the request.
func failReason(err error) string {
	if errors.Is(err, errUndelivered) {
		return reasonUndelivered
	}
	var h *HTTPError
	if errors.As(err, &h) {
		if why := refusalReason(h); why != "" {
			return why
		}
	}
	return reasonRefused
}

// refusalReason is the one list of Dispatch's refusal codes the program
// tells apart: reasonClosed for a closed ask, reasonEdited for an ask
// changed since it was read, or "". failReason and speakableError use it.
func refusalReason(h *HTTPError) string {
	switch {
	case h.Code == "ASK_CLOSED":
		return reasonClosed
	case h.Code == "STALE_EDIT" || h.Code == "ASK_EDITED" || h.Code == "EDITED_AT_MISMATCH" ||
		h.Status == 409 && strings.Contains(strings.ToLower(h.Code), "edit"):
		return reasonEdited
	}
	return ""
}

// errUndelivered marks a message Dispatch made and keeps but could not
// deliver to its session: no refusal, and the message is there.
var errUndelivered = errors.New("the message is kept in Dispatch, but it could not reach the session")

// undelivered is the error of a message Dispatch keeps but could not
// deliver, for why.
func undelivered(why string) error {
	return fmt.Errorf("%w: %w: %s", errNotSent, errUndelivered, why)
}

// Synthesize speaks text: PCM16 mono at rate.
type Synthesize func(ctx context.Context, text string) (pcm []byte, rate int, err error)

// synthWorkers bounds the lines MakeOutcomes makes at once.
const synthWorkers = 4

// Outcomes is the program's outcome lines as audio: PCM16 mono at
// SpeakerRate, by line.
type Outcomes struct {
	clips map[string][]byte
	off   string        // why writes are off: a line was not made
	took  time.Duration // how long making the lines took
}

// MakeOutcomes makes every outcome line with synth, a few at once. A line
// that fails, comes at another rate than SpeakerRate or comes silent turns
// writes off (Off), as no synth does.
func MakeOutcomes(ctx context.Context, synth Synthesize) *Outcomes {
	start := time.Now()
	if synth == nil {
		return &Outcomes{off: "nothing makes the outcome lines"}
	}
	lines := outcomeLines()
	clips := make([][]byte, len(lines))
	errs := make([]error, len(lines))
	slots := make(chan struct{}, synthWorkers)
	var wg sync.WaitGroup
	for i, line := range lines {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			clips[i], errs[i] = makeLine(ctx, synth, line)
		})
	}
	wg.Wait()
	o := &Outcomes{clips: make(map[string][]byte, len(lines)), took: time.Since(start)}
	for i, line := range lines {
		if errs[i] != nil {
			return &Outcomes{off: fmt.Sprintf("the outcome line %q could not be made: %v", line, errs[i]), took: o.took}
		}
		o.clips[line] = clips[i]
	}
	return o
}

// makeLine is line's audio from synth: whole PCM16 at SpeakerRate, not all
// of it silence.
func makeLine(ctx context.Context, synth Synthesize, line string) ([]byte, error) {
	pcm, rate, err := synth(ctx, line)
	switch {
	case err != nil:
		return nil, err
	case rate != SpeakerRate:
		return nil, fmt.Errorf("it came at %d Hz, not the speaker's %d Hz", rate, SpeakerRate)
	case len(pcm) < 2 || len(pcm)%2 != 0:
		return nil, fmt.Errorf("it came as %d bytes, which is no PCM16 audio", len(pcm))
	case !slices.ContainsFunc(pcm, func(b byte) bool { return b != 0 }):
		return nil, errors.New("it came silent")
	}
	return pcm, nil
}

// Off is why writes are off, or "" when every outcome line was made.
func (o *Outcomes) Off() string {
	if o == nil {
		return "no outcome lines were made"
	}
	if o.off != "" {
		return o.off
	}
	for _, line := range outcomeLines() {
		if _, ok := o.clips[line]; !ok {
			return fmt.Sprintf("the outcome line %q is missing", line)
		}
	}
	return ""
}

// clip is line's audio, or nil.
func (o *Outcomes) clip(line string) []byte {
	if o == nil {
		return nil
	}
	return o.clips[line]
}

// String says what was made, for the start log: the lines, their audio's
// length and size, the longest, and how long making them took.
func (o *Outcomes) String() string {
	if o == nil {
		return "no outcome lines"
	}
	size, longest := 0, ""
	for line, pcm := range o.clips {
		size += len(pcm)
		if len(pcm) > len(o.clips[longest]) {
			longest = line
		}
	}
	length := func(bytes int) time.Duration {
		return (time.Duration(bytes/2) * time.Second / SpeakerRate).Round(10 * time.Millisecond)
	}
	return fmt.Sprintf("%d outcome lines, %v of audio in %d KiB at %d Hz (the longest %v: %q), made in %v",
		len(o.clips), length(size), size/1024, SpeakerRate, length(len(o.clips[longest])), longest, o.took.Round(10*time.Millisecond))
}

// writesOff is every write's refusal while writes are off.
func writesOff() tools.Result {
	return jsonOut(tools.StatusRefused, map[string]string{
		"error": "Writes are off on this voice: the program could not make the lines it says after each write, so nothing was proposed or sent.",
		"say":   "Tell Sami that writes are off on this voice, so nothing was proposed or sent; he can do it in Dispatch.",
	})
}

// lineLead is the silence played before a line: the page's chime for the
// note (240 ms) sounds first.
const lineLead = 250 * time.Millisecond

// outcomeSay is one line to play: the note's act, kind and write kind, and
// its id, which the line heard to its end settles (Heard); "" for lineAway.
// skip, if set, is asked when the line comes up to play: a reason it gives
// skips it (a turn the voice answered while the line waited: watchFired; a
// prompt whose proposal no longer waits: present, sayAgain). A prompt clip
// (present, sayAgain) sets the rest: stream has the line's audio made as it
// plays, from its text on the call's warm speech socket (Call.streamLine);
// begun is called once its audio starts to queue; heard takes its audible
// end on the page's clock (lineAudible), its stream record and its
// context once its check found it played to its end, and returns why its
// mark did not take it as heard after all (Call.heardClip), or "";
// failed takes why it ended before that, while the call is up.
type outcomeSay struct {
	act, kind, write, line, id string
	pcm                        []byte
	stream                     bool
	skip                       func() string
	begun                      func()
	heard                      func(h *clipHeardAt) string
	failed                     func(why string)
}

// linePlay is the line playing now (Call.playing): cut cuts it, for why.
// lead is the frames of silence before its audio. loud is where in its
// audio, in frames, its first loud window begins (-1 until one came;
// sawAudio), rec its stream record, with a lower bound of its audible
// start on the page's clock, once placed (Call.lineStartOf), and end a
// prompt clip's audible end, once its heard check placed it
// (Call.promptCheck).
type linePlay struct {
	say    *outcomeSay
	pb     *audio.Playback
	cancel context.CancelCauseFunc
	out    *audio.Output
	lead   int

	mu      sync.Mutex
	loud    int
	scanned int // the frames of its audio sawAudio judged, in whole windows
	rec     streamRecord
	end     pageEnd
}

// cut ends the line before its end, for why: its writes and its wait stop,
// and the Output drops what it holds of it.
func (p *linePlay) cut(why string) {
	p.cancel(errors.New(why))
	p.out.CancelPlaybacks(p.pb)
}

// sawAudio takes pcm, the line's audio queued so far (all of it when
// whole), and finds its first loud window (loud) as loudEnd judges them:
// only whole windows until the audio is whole.
func (p *linePlay) sawAudio(pcm []byte, whole bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(pcm) / 2
	for p.loud < 0 && p.scanned < n {
		to := p.scanned + speakerLoudWindow
		if to > n {
			if !whole {
				return
			}
			to = n
		}
		if windowLoud(pcm, p.scanned, to) {
			p.loud = p.scanned
		}
		p.scanned = to
	}
}

// sayOutcome queues line, the outcome of note n, to play after the lines
// before it, and reports whether it has audio to play. Only a test's
// silent lines (testOutcomes) have none.
func (c *Call) sayOutcome(n *Note, line string) bool {
	pcm := c.cfg.Functions.cfg.Outcomes.clip(line)
	if len(pcm) == 0 {
		return false
	}
	id := n.ID
	if line == lineAway {
		id = ""
	}
	c.queueLine(&outcomeSay{act: n.Act, kind: n.Kind, write: n.Write, line: line, id: id, pcm: pcm})
	return true
}

// queueLine queues say to play after the lines before it.
func (c *Call) queueLine(say *outcomeSay) {
	c.lineMu.Lock()
	c.lines = append(c.lines, *say)
	start := !c.linePlaying
	c.linePlaying = true
	c.lineMu.Unlock()
	if start {
		go c.playLines()
	}
}

// playLines plays the queued lines, one after the other, until none is
// left.
func (c *Call) playLines() {
	for {
		c.lineMu.Lock()
		if len(c.lines) == 0 {
			c.linePlaying = false
			c.lineMu.Unlock()
			return
		}
		say := c.lines[0]
		c.lines = c.lines[1:]
		c.lineMu.Unlock()
		if say.skip != nil {
			if why := say.skip(); why != "" {
				c.cfg.Audit.Write("", "outcome_skipped", map[string]any{"act": say.act, "line": say.line, "kind": say.kind, "why": why})
				continue
			}
		}
		c.playLine(&say)
	}
}

// playLine plays one line through the call's Output, on the chime input,
// and audits it: outcome_played when it starts, then outcome_heard, heard
// once the page's clock showed its last frame audible (a prompt clip:
// promptCheck; a note's line: lineReceipt), or not, with why. A note's
// line heard to its end settles its note (Functions.lineHeard) before
// outcome_heard is written; a line cut, by the call's end or the stream's,
// or whose receipt did not come, leaves it for the next call. A prompt
// clip has an absolute deadline from its start to heard or lost
// (promptMost), which no message of the speech provider or the page can
// extend: past it, the clip is cut, and its proposal drops (Sol's tenth
// review, finding 8).
//
// The chime input is the line's: its sound never waits behind the
// voice's, and while it plays the Output ducks the voice input 15 dB
// (audio.duckGain), so the line is never under the voice's words at full
// level. Neither the call's barge-in (a Cancel of the voice input) nor an
// engine's cut (CancelPlaybacks of its own playbacks) cuts it, and the
// Output plays again what a flush took back of it, so it is heard whole.
// Only the call cuts a line, and only a prompt clip whose proposal no
// longer waits for it (cutStalePrompt). Its owner is no engine's speech id: the engines take no
// SpeechEvent of it, and the call no TalkEvent. Its words are in the echo
// record while it plays and for echoWindow after.
func (c *Call) playLine(say *outcomeSay) {
	ctx, cancel := context.WithCancelCause(c.ctx)
	defer cancel(nil)
	pb := c.out.Begin(audio.InputChime, "outcome "+say.act)
	lead := int(lineLead * SpeakerRate / time.Second)
	play := &linePlay{say: say, pb: pb, cancel: cancel, out: c.out, lead: lead, loud: -1}
	c.lineMu.Lock()
	c.playing = play
	c.lineMu.Unlock()
	unplay := func() {
		c.lineMu.Lock()
		if c.playing == play {
			c.playing = nil
		}
		c.lineMu.Unlock()
	}
	// Asked again once the line is the one playing, so a change of the
	// proposal in between cuts it (cutStalePrompt) or skips it here.
	if say.skip != nil {
		if why := say.skip(); why != "" {
			unplay()
			c.cfg.Audit.Write("", "outcome_skipped", map[string]any{"act": say.act, "line": say.line, "kind": say.kind, "why": why})
			return
		}
	}
	// A line whose hearing counts waits for the page's clock receipt of
	// its last frame, which only reports of the same stream generation
	// give: the Output must not close the stream while it waits, as its
	// idle close would (Speaker.heardThrough; Sol's tenth review, finding
	// 3). A silent call input holds the stream open until the line ends.
	if say.heard != nil || say.id != "" {
		hold := c.out.CallInput(audio.CallInputConfig{})
		defer hold.Close()
	}
	if say.heard != nil {
		most := promptMost(say.line)
		deadline := time.AfterFunc(most, func() {
			play.cut(fmt.Sprintf("it was not heard to its end within %.1f s of its start", most.Seconds()))
		})
		defer deadline.Stop()
	}
	defer c.watchStall(play)()
	start := time.Now()
	// A line of the program's answers Sami's last turn: the watch on it
	// ends (watchTurn).
	c.disarmWatch()
	length := any("streamed")
	until := start.Add(lineMost)
	if !say.stream {
		d := time.Duration(lead+len(say.pcm)/2) * time.Second / SpeakerRate
		length, until = d.Milliseconds(), start.Add(d+speakerHold)
	}
	c.cfg.Audit.Write("", "outcome_played", map[string]any{"act": say.act, "line": say.line, "kind": say.kind, "write": say.write,
		"at": start.UTC(), "ms": length})
	seq := c.said(say, until)
	// A note's line is heard only if the page's audio route stayed as it
	// is now until its receipt (lineNow).
	route := c.cfg.Functions.routeMark(c.fc.key)
	format := audio.AudioFormat{SampleRate: SpeakerRate, Channels: 1, Encoding: audio.EncodingPCM16}
	err := pb.WriteAll(ctx, make([]byte, 2*lead), format)
	if err == nil && say.begun != nil {
		say.begun()
	}
	pcm := say.pcm
	if err == nil {
		if say.stream {
			pcm, err = c.streamLine(ctx, pb, say.line, format, play)
		} else {
			play.sawAudio(pcm, true)
			err = pb.WriteAll(ctx, pcm, format)
		}
	}
	if err == nil {
		err = pb.WaitSettled(ctx, int64(lead+len(pcm)/2))
	}
	// A prompt clip is heard only once the page reported its last frame
	// audible, in the clip's own unbroken stream, with no speech of Sami's
	// over it (promptCheck); a note's line once the page reported it
	// audible in its own unbroken stream (lineReceipt). Each is marked
	// heard only if its conditions still hold in the hold of the
	// proposals' lock that marks it: a check done before is no licence
	// (Sol's eleventh review, findings 8 and 16).
	var pl clipPlace
	switch {
	case err == nil && say.heard != nil:
		var why string
		if pl, why = c.promptCheck(ctx, play, pcm); why != "" {
			err = errors.New(why)
		}
	case err == nil && say.id != "":
		pl, err = c.lineReceipt(ctx, play, pcm)
	}
	if h := modelHook; h != nil {
		h("timing.heard")
	}
	unplay()
	refused := false
	switch {
	case err == nil && say.id != "":
		if why := c.cfg.Functions.lineHeard(say.id, c.lineNow(ctx, &pl.rec, route)); why != "" {
			err = errors.New(why)
		}
	case err == nil && say.heard != nil:
		if why := say.heard(&clipHeardAt{e: pl.e, rec: pl.rec, ctx: ctx}); why != "" {
			err, refused = errors.New(why), true
		}
	}
	end := time.Now()
	c.saidUntil(seq, end)
	fields := map[string]any{"act": say.act, "line": say.line, "kind": say.kind, "heard": err == nil, "played_ms": pb.Played().Milliseconds(),
		"took_ms": end.Sub(start).Milliseconds()}
	why := ""
	if err != nil {
		why = c.unheard(ctx, err)
		fields["why"] = why
	}
	if err == nil && say.heard != nil {
		fields["end_ok"], fields["end_lo"], fields["end_hi"] = pl.e.ok, pl.e.lo.sec(), pl.e.hi.sec()
	}
	c.cfg.Audit.Write("", "outcome_heard", fields)
	// A clip its mark refused was dealt with there (Call.heardClip).
	if err != nil && !refused && say.failed != nil && c.ctx.Err() == nil {
		say.failed(why)
	}
}

// promptMost is a prompt clip's deadline, from its start to heard or lost
// (playLine): the chime's lead, the text's spoken length at a slow rate
// (100 ms a character), and 5 s for the page's receipt and the microphone
// checks (promptCheck), at most promptMostCap.
func promptMost(text string) time.Duration {
	return min(lineLead+time.Duration(utf8.RuneCountInString(text))*100*time.Millisecond+5*time.Second, promptMostCap)
}

// promptMostCap bounds a prompt clip's deadline: a proposal's sentence
// holds free text of up to maxFreeText characters, about 70 s at the slow
// rate.
const promptMostCap = 90 * time.Second

// lineReceipt waits for the page's clock receipt of line play's last
// frame, pcm its audio (noteReceipt), and returns where it played
// (placeLine), or why it was not heard. The Output's settlement of the
// line is no receipt: rendered frames wait in the output's buffer, where
// a hang-up loses them (Sol's tenth review, finding 16).
func (c *Call) lineReceipt(ctx context.Context, play *linePlay, pcm []byte) (clipPlace, error) {
	pl, why := c.placeLine(play, pcm)
	if why != "" {
		return pl, errors.New(why)
	}
	err := c.noteReceipt(ctx, &pl)
	return pl, err
}

// noteReceipt waits for the page's clock receipt of the last frame of a
// note's line placed at pl (Speaker.heardThrough): a report of the
// generation of the line's first loud frame made at or past the time that
// frame is audible, with receiptMore more when the page reported no
// output latency, while the call is up and with no flush, close or
// underrun since that frame (Sol's eleventh review, finding 16). It
// returns why the line was not heard, or nil.
func (c *Call) noteReceipt(ctx context.Context, pl *clipPlace) error {
	route, _ := c.routeNow()
	if _, err := c.speaker.heardThrough(ctx, pl.pos, thresholdOf(route, echoFound{}).m, receiptWait, &pl.rec); err != nil {
		return fmt.Errorf("the page did not report it audible to its end: %w", err)
	}
	return nil
}

// lineNow is the check of a note's line heard mark that the proposals'
// lock runs in the hold that makes it (Functions.lineHeard): heardNow's
// (the call up, the line not cut, its stream unbroken since its first
// loud frame), and the page's audio route as it was when the line began
// (mark): no route_changing, no new generation and no latency reading
// since, as a sink that changed may not have played the line's end by
// the receipt the page's old latencies gave (Sol's eleventh review,
// finding 16). It returns why the line is not heard, or "": it stays for
// the next call.
func (c *Call) lineNow(ctx context.Context, rec *streamRecord, mark routeMark) func() string {
	now := c.heardNow(ctx, rec)
	return func() string {
		if why := now(); why != "" {
			return why
		}
		if r := c.cfg.Functions.routeMarkLocked(c.fc.key); r != mark || r.changing {
			return "the page's audio route changed, or was changing, while it played"
		}
		return ""
	}
}

// lineMost bounds how long a streamed line is taken to last in the echo
// record before it ends (said): its length is not known until then.
const lineMost = time.Minute

// streamLine speaks text on the call's warm speech socket (talkConn), and
// queues its audio on pb as it comes, whole frames at a time: no wait for
// the whole clip (Aura's first audio comes about 130 ms after the text on a
// warm socket, and a proposal's 6 to 8 s of audio in about 3 s). It returns
// the audio queued, which play sees as it is queued (linePlay.sawAudio). A
// socket that fails before any audio came is opened again, once: a warm
// socket may have been closed while idle.
func (c *Call) streamLine(ctx context.Context, pb *audio.Playback, text string, format audio.AudioFormat, play *linePlay) ([]byte, error) {
	var pcm []byte
	var odd []byte
	emit := func(chunk []byte) error {
		chunk = append(odd, chunk...)
		odd = nil
		if len(chunk)%2 != 0 {
			odd = []byte{chunk[len(chunk)-1]}
			chunk = chunk[:len(chunk)-1]
		}
		if len(chunk) == 0 {
			return nil
		}
		if err := pb.WriteAll(ctx, chunk, format); err != nil {
			return err
		}
		pcm = append(pcm, chunk...)
		play.sawAudio(pcm, false)
		return nil
	}
	for try := 0; ; try++ {
		conn, err := c.talkConn(ctx)
		if err != nil {
			return pcm, err
		}
		err = conn.Speak(ctx, text, emit)
		if err == nil {
			if len(pcm) == 0 {
				return pcm, errors.New("the speech came silent")
			}
			return pcm, nil
		}
		// The socket may still hold the rest of the text's audio: it is
		// closed, and the next text opens another.
		c.dropSpeech(conn)
		if ctx.Err() != nil || len(pcm) > 0 || try > 0 {
			return pcm, err
		}
	}
}

// talkConn is the call's warm speech socket (CallConfig.Speech), opened
// when there is none.
func (c *Call) talkConn(ctx context.Context) (SpeechConn, error) {
	c.talkMu.Lock()
	defer c.talkMu.Unlock()
	if c.talk != nil {
		return c.talk, nil
	}
	if c.cfg.Speech == nil {
		return nil, errors.New("the program has no speech of its own")
	}
	conn, err := c.cfg.Speech(ctx)
	if err != nil {
		return nil, err
	}
	c.talk = conn
	return conn, nil
}

// dropSpeech closes conn, the call's speech socket, which failed: the next
// line opens another.
func (c *Call) dropSpeech(conn SpeechConn) {
	c.talkMu.Lock()
	if c.talk == conn {
		c.talk = nil
	}
	c.talkMu.Unlock()
	_ = conn.Close()
}

// lineAudible is when, on the page's clock, the last loud audio of a line,
// pcm, that pb played after lead frames of silence was audible: the stream
// took the frame that holds the line's last loud frame (loudEnd) at a time
// (Playback.SampleTaken), the speaker's play order had queued to a place by
// then (Speaker.queuedAt), and the page's stamped play reports around that
// place bound when it was audible (Speaker.audibleAt). It is not ok when a
// step cannot tell.
func (c *Call) lineAudible(pb *audio.Playback, pcm []byte, lead int) pageEnd {
	last := loudEnd(pcm)
	if last == 0 {
		return pageEnd{}
	}
	at, _, ok := pb.SampleTaken(int64(lead + last - 1))
	if !ok {
		return pageEnd{}
	}
	pos, ok := c.speaker.queuedAt(at)
	if !ok {
		return pageEnd{}
	}
	return c.speaker.audibleAt(pos)
}

// loudEnd is where, in frames, the last loud window of pcm (PCM16 at
// SpeakerRate, in windows of speakerLoudWindow from its start; the last may
// be shorter) ends: 0 when none is loud (speakerLoudDB).
func loudEnd(pcm []byte) int {
	n := len(pcm) / 2
	end := 0
	for from := 0; from < n; from += speakerLoudWindow {
		to := min(from+speakerLoudWindow, n)
		if windowLoud(pcm, from, to) {
			end = to
		}
	}
	return end
}

// windowLoud reports whether frames [from, to) of pcm (PCM16 at
// SpeakerRate) are loud: their level passes speakerLoudDB.
func windowLoud(pcm []byte, from, to int) bool {
	var sum float64
	for i := from; i < to; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
		sum += v * v
	}
	return levelDB(sum, to-from) > speakerLoudDB
}

// unheard is why a line played under ctx ended before the page played it
// all.
func (c *Call) unheard(ctx context.Context, err error) string {
	switch {
	case c.ctx.Err() != nil:
		return "the call ended"
	case ctx.Err() != nil:
		return "the call cut it: " + context.Cause(ctx).Error()
	case errors.Is(err, audio.ErrCancelled):
		return "a cancellation of the chime input cut it"
	default:
		return "it ended: " + err.Error()
	}
}

// said puts say's line, which the program says, in the echo record until
// until, with the act and the kind it is of, and returns its entry's
// number, which saidUntil moves.
func (c *Call) said(say *outcomeSay, until time.Time) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recentSaid = slices.DeleteFunc(c.recentSaid, func(s saidAt) bool { return time.Since(s.at) > 30*time.Second })
	c.saidSeq++
	c.recentSaid = append(c.recentSaid, saidAt{text: say.line, act: say.act, kind: say.kind, at: until, seq: c.saidSeq})
	return c.saidSeq
}

// saidUntil moves the echo record's entry seq (said) to end at until: the
// line ended then.
func (c *Call) saidUntil(seq uint64, until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.recentSaid {
		if c.recentSaid[i].seq == seq {
			c.recentSaid[i].at = until
		}
	}
}

// sayAway queues lineAway before the line of note n, a note replayed to
// the call, once a call: what follows came while no call was on.
func (c *Call) sayAway(n *Note) {
	c.lineMu.Lock()
	said := c.awaySaid
	c.awaySaid = true
	c.lineMu.Unlock()
	if !said {
		c.sayOutcome(n, lineAway)
	}
}

// loadNotes takes the notes no page acknowledged from the notes file
// (FunctionsConfig.NotesPath), the newest maxPending of them, and goes on
// from their ids. A file that cannot be read is logged, and none are kept.
func (f *Functions) loadNotes() {
	path := f.cfg.NotesPath
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var notes []Note
	if err == nil {
		err = json.Unmarshal(data, &notes)
	}
	if err != nil {
		f.logf("phone: the notes Sami has not heard, in %s, are lost: %v", path, err)
		return
	}
	if len(notes) > maxPending {
		notes = notes[len(notes)-maxPending:]
	}
	for i := range notes {
		if k, err := strconv.Atoi(strings.TrimPrefix(notes[i].ID, "n")); err == nil {
			f.nNotes = max(f.nNotes, k)
		}
	}
	f.pending = notes
}

// saveNotesLocked writes the notes no page acknowledged to the notes file,
// whole, at each change: a note kept, or one acknowledged. The caller
// holds f.mu.
func (f *Functions) saveNotesLocked() {
	path := f.cfg.NotesPath
	if path == "" {
		return
	}
	data, err := json.Marshal(f.pending)
	if err == nil {
		tmp := path + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, path)
		}
	}
	if err != nil {
		f.logf("phone: keep the notes Sami has not heard in %s: %v", path, err)
	}
}

// Heard takes the call's word that the line of note id was heard to its
// end: once the page has it too (Ack), it is done. A line the program
// played is heard only on the page's clock receipt (Call.playLine,
// lineHeard); this is for a line with no audio.
func (f *Functions) Heard(id string) { f.doneWith(id, func(n *Note) { n.heard = true }) }

// lineHeard takes the page's clock receipt of the line of note id, heard
// to its end (Call.noteReceipt), and marks it heard if check, the call's
// (Call.lineNow), finds every condition of it true now: the check and the
// mark are under one hold of f.mu, so a call that ended, a line cut, a
// stream broken or a route changed marks nothing (Sol's tenth review,
// findings 3 and 16, and eleventh, finding 16). It returns why it marked
// nothing, or "".
func (f *Functions) lineHeard(id string, check func() string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if why := check(); why != "" {
		return why
	}
	f.doneWithLocked(id, func(n *Note) { n.heard = true })
	return ""
}

// doneWith marks kept note id with mark, and drops it once the page has
// it and its line was heard, and writes the notes file.
func (f *Functions) doneWith(id string, mark func(*Note)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.doneWithLocked(id, mark)
}

// doneWithLocked is doneWith with f.mu held.
func (f *Functions) doneWithLocked(id string, mark func(*Note)) {
	for i := range f.pending {
		if n := &f.pending[i]; n.ID == id {
			mark(n)
			if n.acked && n.heard {
				f.pending = slices.Delete(f.pending, i, i+1)
				f.saveNotesLocked()
			}
			return
		}
	}
}
