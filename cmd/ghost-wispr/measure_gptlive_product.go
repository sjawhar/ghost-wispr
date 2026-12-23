package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// timelineProductFile is where a -product run keeps the names of the functions its first
// session declared, which its report gives.
const timelineProductFile = "product.json"

// timelineRefusal is why -product refuses each function GPT-Live calls: a measurement runs none.
const timelineRefusal = "This is a measurement of the voice's timing: no function runs, and nothing was read or written."

// timelineTellWait bounds telling GPT-Live a context, as the loop's loopVoiceWait does.
const timelineTellWait = 10 * time.Second

// timelineProduct is how the unit opens GPT-Live, for -product (timelineProductFor): the
// functions the unit's function set declares, read at each open as the loop reads them.
type timelineProduct struct {
	functions func() []tools.Function
}

// timelineProductFor builds -product's sessions from the unit's config as main.go builds the
// unit's voice functions: voiceFunctions over its Dispatch client (unitDispatch), a record, a
// state, its Envoy agents (newUnitAgents) and Dispatch's project keys (unitProjectKeys), read
// until ctx ends. Which of those a config gives decides what the set declares (tools.New), and the
// unit's record and state are never absent, so the set declares what the unit's does. No function
// runs: each call is refused (timelinePlay.events), so the record and the state here are stand-ins
// that are never read.
func timelineProductFor(ctx context.Context, cfg *config.Config, logger *slog.Logger) *timelineProduct {
	keys := &projectKeys{}
	unitProjectKeys(ctx, cfg, logger, keys)
	set := voiceFunctions(unitDispatch(cfg, logger), timelineNoRecord{}, timelineNoRecord{}, timelineNoRecord{}, newUnitAgents(cfg, &envoyLifetime{}, logger),
		voiceFunctionOptions{projectKeys: keys.Get})
	return &timelineProduct{functions: set.Functions}
}

// timelineNoRecord is -product's record, meeting store and state: present, so that the function
// set declares what the unit's declares, and never read, as no function runs.
type timelineNoRecord struct{}

var errTimelineNoRecord = errors.New("a measurement keeps no meeting record")

func (timelineNoRecord) SegmentsBetween(string, time.Time, time.Time) ([]transcribe.Segment, error) {
	return nil, errTimelineNoRecord
}
func (timelineNoRecord) PastMeetings(string, int) ([]storage.PastMeeting, error) {
	return nil, errTimelineNoRecord
}
func (timelineNoRecord) AddVoiceItem(storage.VoiceItem) (int64, bool, error) {
	return 0, false, errTimelineNoRecord
}
func (timelineNoRecord) SetVoiceItem(int64, *storage.VoiceItemUpdate) error {
	return errTimelineNoRecord
}
func (timelineNoRecord) SetVoiceItemText(int64, string) error { return errTimelineNoRecord }
func (timelineNoRecord) VoiceItems(string) ([]storage.VoiceItem, error) {
	return nil, errTimelineNoRecord
}
func (timelineNoRecord) MeetingForSession(context.Context, string) (storage.Meeting, error) {
	return storage.Meeting{}, errTimelineNoRecord
}
func (timelineNoRecord) AddMeetingIssue(context.Context, string, string, string) error {
	return errTimelineNoRecord
}
func (timelineNoRecord) State() tools.WisprState { return tools.WisprState{} }
func (timelineNoRecord) Meeting(context.Context, string) (storage.Meeting, error) {
	return storage.Meeting{}, errTimelineNoRecord
}
func (timelineNoRecord) MeetingTranscript(context.Context, string) (storage.MeetingText, error) {
	return storage.MeetingText{}, errTimelineNoRecord
}
func (timelineNoRecord) MeetingOrigin(context.Context, string) (time.Time, error) {
	return time.Time{}, errTimelineNoRecord
}
func (timelineNoRecord) MeetingsNamingIssues(context.Context, []string, time.Time) ([]storage.Meeting, error) {
	return nil, errTimelineNoRecord
}
func (timelineNoRecord) MeetingItems(context.Context, string) ([]storage.Item, error) {
	return nil, errTimelineNoRecord
}

//nolint:gocritic // tools.Meetings takes Item by value.
func (timelineNoRecord) RecordItem(context.Context, string, storage.Item) (int64, error) {
	return 0, errTimelineNoRecord
}
func (timelineNoRecord) RecordItemAtItsTime(context.Context, string, *storage.Item) (int64, error) {
	return 0, errTimelineNoRecord
}
func (timelineNoRecord) SettleItem(context.Context, int64, string, string, time.Time) error {
	return errTimelineNoRecord
}
func (timelineNoRecord) MarkFiled(context.Context, int64, string) error   { return errTimelineNoRecord }
func (timelineNoRecord) UnmarkFiled(context.Context, int64, string) error { return errTimelineNoRecord }
func (timelineNoRecord) CloseMeeting(context.Context, string, time.Time, string) error {
	return errTimelineNoRecord
}
func (timelineNoRecord) AddNoteTarget(context.Context, string, string, string, time.Time, *time.Location) error {
	return errTimelineNoRecord
}
func (timelineNoRecord) NoteTargets(context.Context, string) ([]storage.NoteTarget, error) {
	return nil, errTimelineNoRecord
}
func (timelineNoRecord) RemoveNoteTarget(context.Context, string, string, string, time.Time) error {
	return errTimelineNoRecord
}
func (timelineNoRecord) SourceSessionIDs(string) ([]string, error) { return nil, errTimelineNoRecord }

// timelineRoom is what a -product run's room said and kept, as the loop keeps it: the room's
// finals (the questions and interrupt.wav as Deepgram hears them, each when it was played), the
// conversation the run's closed sessions saved, joined as the loop joins them (voice.JoinSaved),
// and interrupt.wav's words.
type timelineRoom struct {
	finals    []voice.TurnText
	saved     []voice.SeedTurn
	interrupt string
}

// hear keeps text as one of the room's finals, said now.
func (r *timelineRoom) hear(text string) {
	if text != "" {
		r.finals = append(r.finals, voice.TurnText{Speaker: 0, Text: text, At: time.Now()})
	}
}

// start is a new session's start as the loop's open makes it for a wake: the function set's
// functions, and the seed of the conversation saved and the room's finals of the last two
// minutes (voice.NewSeed); woken, the words of the wake's question about to play, among them when
// not "", as the loop keeps a final before it wakes on it. -burst wakes, as the unit does on a
// question, before its final, and gives none: its seed holds the room's finals before it.
func (r *timelineRoom) start(start *voice.Start, p *timelineProduct, woken string) {
	now := time.Now()
	finals := slices.Clone(r.finals)
	if woken != "" {
		finals = append(finals, voice.TurnText{Speaker: 0, Text: woken, At: now})
	}
	start.Functions = p.functions()
	start.Seed = voice.NewSeed(r.saved, finals, now)
}

// timelineQuestionTexts gives each question its text in the room, Deepgram's words for its clip,
// which -product's seeds hold as the unit's hold the room's finals, and the start of its first
// word, the wake word, from which -burst replays (openExchange); and gives interrupt.wav's text
// when a barge question will play it. Only a clip that will play, and holds audio, is sent: a run
// with no barge question needs no interrupt.wav (readTimelineQuestions).
func timelineQuestionTexts(ctx context.Context, dg *timelineDeepgram, questions []timelineQuestionClip, interrupt []int16) (interruptText string, err error) {
	heard := func(pcm []int16) ([]deepgramWord, error) {
		if len(pcm) == 0 {
			return nil, nil
		}
		raw := make([]byte, 2*len(pcm))
		for j, v := range pcm {
			binary.LittleEndian.PutUint16(raw[2*j:], uint16(v))
		}
		return dg.wordsAt(ctx, raw, timelineQuestionRate)
	}
	text := func(words []deepgramWord) string {
		texts := make([]string, len(words))
		for k, w := range words {
			texts[k] = w.Word
		}
		return strings.Join(texts, " ")
	}
	for i := range questions {
		q := &questions[i]
		words, err := heard(q.pcm)
		if err != nil {
			return "", fmt.Errorf("%s: %w", q.name, err)
		}
		q.text = text(words)
		if len(words) > 0 {
			q.wakeStart = min(len(q.pcm), int(math.Round(words[0].Start*timelineQuestionRate)))
		}
	}
	if !slices.ContainsFunc(questions, func(q timelineQuestionClip) bool { return q.kind == kindBarge }) {
		return "", nil
	}
	words, err := heard(interrupt)
	if err != nil {
		return "", fmt.Errorf("%s: %w", timelineInterruptName, err)
	}
	return text(words), nil
}

// hearTimelineRoom gives a -product run its room (timelineQuestionTexts) under the guard, which
// reads the recorder's status as the run goes on and whose context the requests take, so that a
// meeting that starts stops them; and reads the status once more after them, before any session
// opens. A refusal ends it with no stop of its own: the guard's decides the run.
func hearTimelineRoom(guard *timelineGuard, dg *timelineDeepgram, run *timelineRun, questions []timelineQuestionClip, interrupt []int16) timelineStop {
	said, err := timelineQuestionTexts(guard.ctx, dg, questions, interrupt)
	if guard.read() != nil || guard.ctx.Err() != nil {
		return timelineStop{}
	}
	if err != nil {
		return timelineStop{abort: fmt.Sprintf("-product: the questions' words: %v", err)}
	}
	run.room = &timelineRoom{interrupt: said}
	return timelineStop{}
}

// wake opens an exchange on the session as the loop's wake does on a kept one: its audio is
// released, its input unmuted, it is told that no earlier result is held, and the room's audio
// goes to it again, with -input-buffer in the exchange's way (beginExchange).
func (p *timelinePlay) wake() {
	p.conv.HoldAudio(false)
	_ = p.conv.Mute(false)
	p.tell(voice.HeldResultsContext(nil))
	p.beginExchange()
	p.feeding.Store(true)
	p.exchange = true
}

// endExchange ends the exchange as the loop's endExchangeLocked does: the room's audio stops
// going to the session (with -burst, the tap's stream ends), its audio is held, and its input
// muted.
func (p *timelinePlay) endExchange() {
	p.feeding.Store(false)
	if p.tap != nil {
		p.tap.CloseOut()
	}
	p.conv.HoldAudio(true)
	_ = p.conv.Mute(true)
	p.exchange = false
}

// tell gives the session text as a context, as the loop's contextLocked does.
func (p *timelinePlay) tell(text string) {
	ctx, cancel := context.WithTimeout(context.Background(), timelineTellWait)
	defer cancel()
	if err := p.conv.Context(ctx, text); err != nil {
		_, _ = fmt.Fprintf(p.stderr, "measure gptlive-timeline: tell GPT-Live: %v\n", err)
	}
}

// refuse answers GPT-Live's call c refused (voice.Refusal): -product runs no function.
func refuse(ctx context.Context, conv voice.Conversation, c *tools.Call, stderr io.Writer) {
	_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: refused GPT-Live's call of %s\n", c.Name)
	answerCtx, cancel := context.WithTimeout(ctx, timelineTellWait)
	defer cancel()
	if err := conv.Answer(answerCtx, c.ID, voice.Refusal(timelineRefusal)); err != nil {
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: refuse GPT-Live's call of %s: %v\n", c.Name, err)
	}
}

// timelineProductLine is product.json: the functions -product's first session declared, whether
// the run alternated the ways its exchanges' questions reached GPT-Live (-burst), and the buffer
// -input-buffer sent the room's audio in, in ms (0 for none).
type timelineProductLine struct {
	Functions     []string `json:"functions"`
	Burst         bool     `json:"burst,omitempty"`
	InputBufferMS int      `json:"input_buffer_ms,omitempty"`
}

// writeTimelineProduct writes product.json in dir with the names of functions, burst and
// inputBufferMS.
func writeTimelineProduct(dir string, functions []tools.Function, burst bool, inputBufferMS int) ([]string, error) {
	line := timelineProductLine{Functions: []string{}, Burst: burst, InputBufferMS: inputBufferMS}
	for _, f := range functions {
		line.Functions = append(line.Functions, f.Name)
	}
	data, err := json.Marshal(line)
	if err != nil {
		return nil, err
	}
	return line.Functions, os.WriteFile(filepath.Join(dir, timelineProductFile), append(data, '\n'), 0o600)
}

// setProduct keeps the functions the run's first session declared, burst and inputBufferMS: in
// product.json, and in its trace, which the live report reads as -score reads product.json.
func (r *timelineRecorder) setProduct(functions []tools.Function, burst bool, inputBufferMS int) error {
	names, err := writeTimelineProduct(r.dir, functions, burst, inputBufferMS)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.product, r.functions, r.burst, r.inputBufferMS = true, names, burst, inputBufferMS
	return nil
}

// loadTimelineProduct reads product.json in dir: the line a -product run kept, and whether it was
// one (a run kept with none was not). A buffer -input-buffer could not have sent, or one beside
// -burst, is a timelineKeptError.
func loadTimelineProduct(dir string) (line timelineProductLine, product bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, timelineProductFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return timelineProductLine{}, false, nil
	case err != nil:
		return timelineProductLine{}, false, err
	}
	if err := json.Unmarshal(data, &line); err != nil || line.Functions == nil {
		return timelineProductLine{}, false, keptErrorf("%s holds no list of functions: %s", timelineProductFile, strings.TrimSpace(string(data)))
	}
	if buffer := time.Duration(line.InputBufferMS) * time.Millisecond; line.InputBufferMS != 0 && (line.Burst || buffer <= timelineFeedDuration || buffer > time.Second) {
		return timelineProductLine{}, false, keptErrorf("%s: input_buffer_ms %d is no buffer -input-buffer sends (more than 20, at most 1000, and never with -burst)", timelineProductFile, line.InputBufferMS)
	}
	return line, true, nil
}

// reportTimelineProduct says how the run opened its sessions.
func reportTimelineProduct(rep *timelineReport, tr *timelineTrace) {
	if !tr.product {
		rep.printf("sessions: opened with no functions and no seed, unmuted once (without -product)")
		return
	}
	rep.printf("sessions: opened as the unit opens them (-product): %d functions declared (%s), the room's words of the questions as their seed, told at each wake that no earlier result is held, muted %d s after each answer that ends its exchange, each call refused",
		len(tr.functions), strings.Join(tr.functions, ", "), int(voice.ExchangeQuietWait/time.Second))
	switch {
	case tr.burst:
		rep.printf("sessions: -burst: a session for each exchange, its question sent in turn as the unit's tap sends it (%s: the session opens %.2f s after the question's first word starts, as the unit hears the wake, and gets the replay from that word and what queued while it connected at once, then live) or in real time into a session opened first (%s); the seed holds the room's words before the question",
			wayBurst, timelineWakeHeard.Seconds(), wayRealTime)
	case tr.inputBufferMS > 0:
		buffered := timelineBufferWay(tr.inputBufferMS, 0)
		rep.printf("sessions: -input-buffer: -product's one session, a new one only after a short end; each exchange's room audio goes to it in %s buffers through the unit's tap, each written once it has played, the tap opened with no replay at the exchange's wake, or in %s frames; by exchange in pairs from the first: %s, %s, %s, %s, and on",
			buffered, wayFrames, buffered, buffered, wayFrames, wayFrames)
	}
}

// timelinePacing is one answer's pacing: the way its exchange's question or room audio reached
// GPT-Live ("" without -burst or -input-buffer), and with -input-buffer its exchange's number;
// whether text of its own arrived, and its first and last arrival on the primary stream; its
// first loud frame's start and last one's end; the largest gap from the latest text of the
// session to one of its loud frames' end, the gap G-b tests (-1 when no text came before any of
// them); how many of its loud frames G-b fired on, over the session's continuous stream; its
// measured words and those G-b made unknown; and the session's own G-b (guard.jsonl): the loud
// frames it fired on in the answer, and the words they made unknown, every word then undecided,
// measured or not, which the analysis's count of measured words bounds from below.
type timelinePacing struct {
	question                 int
	way                      string
	exchange                 int
	text                     bool
	firstText, lastText      int64
	firstLoud, lastLoud, gap int64
	fired                    int
	measured, guarded        int
	ownFired, ownWords       int
}

// after is how much loud audio the answer had after its own last text.
func (a *timelinePacing) after() float64 { return samplesMS(a.lastLoud-a.lastText) / 1000 }

// ratio is how long the answer's own text took to arrive over how long its audio is.
func (a *timelinePacing) ratio() float64 {
	return float64(a.lastText-a.firstText) / float64(a.lastLoud-a.firstLoud)
}

// timelineAnswerPacing is each answer's pacing (timelinePacing), from its question's start to
// the next one's; an answer with no loud frame is left out. Its own text is the arrivals in it;
// G-b's gap and firings are the session's: the latest text before a loud frame is the latest of
// the session, as G-b reads it across the answers (DeliveryRule.Guard), and firings are the ends
// of the loud frames G-b fired on over the session's stream (timelineRule). The session's own
// firings are those whose frame ends in the answer.
func timelineAnswerPacing(tr *timelineTrace, scored []timelineScored, loud []gptlive.LoudFrame, arrivals, firings []int64) []timelinePacing {
	var out []timelinePacing
	for i, q := range tr.questions {
		end := tr.n
		if i+1 < len(tr.questions) {
			end = tr.questions[i+1].start
		}
		texts := arrivals[sortSearch(arrivals, q.start):sortSearch(arrivals, end)]
		frames := slices.DeleteFunc(slices.Clone(loud), func(f gptlive.LoudFrame) bool { return f.Start < q.start || f.Start >= end })
		if len(frames) == 0 {
			continue
		}
		a := timelinePacing{question: i, way: q.way, exchange: q.exchange, firstLoud: frames[0].Start, lastLoud: frames[len(frames)-1].End, gap: -1}
		if len(texts) > 0 {
			a.text, a.firstText, a.lastText = true, texts[0], texts[len(texts)-1]
		}
		for _, f := range frames {
			if j := sortSearch(arrivals, f.End+1); j > 0 {
				a.gap = max(a.gap, f.End-arrivals[j-1])
			}
			if _, ok := slices.BinarySearch(firings, f.End); ok {
				a.fired++
			}
		}
		for k := range scored {
			if scored[k].question == i {
				a.measured++
				if scored[k].unknown == unknownGuard {
					a.guarded++
				}
			}
		}
		for _, g := range tr.guards {
			if g.FrameEnd > a.firstLoud && g.FrameEnd <= a.lastLoud {
				a.ownFired, a.ownWords = a.ownFired+1, a.ownWords+g.Words
			}
		}
		out = append(out, a)
	}
	return out
}

// sortSearch is the index of the first of sorted at or past at.
func sortSearch(sorted []int64, at int64) int {
	i, _ := slices.BinarySearch(sorted, at)
	return i
}

// timelineOwnGuard is what a report says of the session's own G-b: the loud frames it fired on and
// the words those firings made unknown, as its "voice delivery guard" lines count them; kept is
// whether the run kept guard.jsonl.
func timelineOwnGuard(kept bool, fired, words int) string {
	if !kept {
		return "the session's own G-b not recorded (a run kept before guard.jsonl)"
	}
	return fmt.Sprintf("the session's own G-b fired on %d loud frames and made %d words unknown", fired, words)
}

// reportTimelinePacing reports each answer's pacing in the run's session-th session, with its
// question's way when -burst or -input-buffer gave one, and with -input-buffer its exchange, its
// session and the session's age when the answer's audio began, as a session a short end reopened
// is new; and each kind's (timelinePacingSummary).
func reportTimelinePacing(rep *timelineReport, tr *timelineTrace, answers []timelinePacing, kinds []string, session int) {
	for k := range answers {
		a := &answers[k]
		q := tr.questions[a.question]
		text := "no text of its own"
		if a.text {
			text = fmt.Sprintf("text %.2f to %.2f s", samplesMS(a.firstText)/1000, samplesMS(a.lastText)/1000)
		}
		pace := ""
		if a.text {
			pace = fmt.Sprintf(" (text over audio %.2f); audio after the last text %.2f s", a.ratio(), a.after())
		}
		gap := "no text before its loud audio"
		if a.gap >= 0 {
			gap = fmt.Sprintf("largest gap from the latest text to a loud frame's end %d ms", int64(math.Round(samplesMS(a.gap))))
		}
		kind := q.kind
		if a.way != "" {
			kind += ", " + a.way
		}
		if a.exchange >= 0 {
			kind += fmt.Sprintf("; exchange %d, session %d %.2f s old", a.exchange, session, samplesMS(a.firstLoud)/1000)
		}
		rep.printf("pacing %s (%s): %s, loud audio %.2f to %.2f s%s; %s; G-b fired on %d loud frames, %d of %d measured words unknown; %s",
			q.name, kind, text, samplesMS(a.firstLoud)/1000, samplesMS(a.lastLoud)/1000, pace, gap, a.fired, a.guarded, a.measured, timelineOwnGuard(tr.guardsKept, a.ownFired, a.ownWords))
	}
	for _, kind := range kinds {
		var of []*timelinePacing
		for k := range answers {
			if tr.questions[answers[k].question].kind == kind {
				of = append(of, &answers[k])
			}
		}
		rep.printf("pacing %s: %s", kind, timelinePacingSummary(of, tr.guardsKept))
	}
}

// timelinePacingSummary is what answers' pacing gives together: how much loud audio came after
// each answer's own last text, how long its text took to arrive over how long its audio is, how
// many answers had a loud frame G-b fired on, how many of their measured words G-b made unknown,
// and what the session's own G-b made unknown (guardsKept: every answer's session kept
// guard.jsonl).
func timelinePacingSummary(answers []*timelinePacing, guardsKept bool) string {
	if len(answers) == 0 {
		return "no answer with loud audio"
	}
	var after, ratios []float64
	fired, measured, guarded, ownFired, ownWords := 0, 0, 0, 0, 0
	for _, a := range answers {
		if a.text {
			after, ratios = append(after, a.after()), append(ratios, a.ratio())
		}
		if a.fired > 0 {
			fired++
		}
		measured, guarded = measured+a.measured, guarded+a.guarded
		ownFired, ownWords = ownFired+a.ownFired, ownWords+a.ownWords
	}
	pace := "no answer with text of its own"
	if len(after) > 0 {
		slices.Sort(after)
		slices.Sort(ratios)
		pace = fmt.Sprintf("audio after the last text median %.2f s, max %.2f s", timelinePercentile(after, 50), after[len(after)-1])
	}
	ratio := ""
	if len(ratios) > 0 {
		ratio = fmt.Sprintf("; text over audio median %.2f, min %.2f", timelinePercentile(ratios, 50), ratios[0])
	}
	return fmt.Sprintf("%d answers; %s; %d answers with a loud frame more than %d ms after the latest text, which G-b fired on%s; G-b %d of %d measured words; %s",
		len(answers), pace, fired, gptlive.DeliveryRule.GuardMS, ratio, guarded, measured, timelineOwnGuard(guardsKept, ownFired, ownWords))
}

// reportTimelineWays reports, for a run with ways (timelineTrace.ways: -burst, -input-buffer), the
// pacing of all its sessions' answers by way, and by way and kind. With -input-buffer it also
// reports it by way and the way of the exchange before in the same session (timelineExchanges),
// which shows whether an exchange of one way changes the next one's pacing; and, when a short end
// reopened the session, says the ways' answers mix sessions of different ages and seeds, and gives
// each way's pacing in the first session alone. A run with no way reports nothing.
func reportTimelineWays(rep *timelineReport, ways []string, sessions []*timelineSessionResult) {
	type paced struct {
		a       *timelinePacing
		kind    string
		session int
	}
	byWay := map[string][]paced{}
	guardsKept := true
	var kinds []string
	for k, s := range sessions {
		guardsKept = guardsKept && s.tr.guardsKept
		for j := range s.pacing {
			a := &s.pacing[j]
			if a.way == "" {
				continue
			}
			kind := s.tr.questions[a.question].kind
			byWay[a.way] = append(byWay[a.way], paced{a, kind, k})
			if !slices.Contains(kinds, kind) {
				kinds = append(kinds, kind)
			}
		}
	}
	if len(byWay) == 0 {
		return
	}
	slices.SortFunc(kinds, func(a, b string) int { return slices.Index(timelineKinds, a) - slices.Index(timelineKinds, b) })
	buffered := sessions[0].tr.inputBufferMS > 0
	reopened := buffered && len(sessions) > 1
	if reopened {
		rep.printf("pacing by way: the answers of %d sessions: a short end reopened the session, and a new session has a new seed and starts its age again; the lines \"in session 1\" give the first session's answers alone", len(sessions))
	}
	exchanges := timelineExchanges(sessions)
	for _, way := range ways {
		all := byWay[way]
		answers := make([]*timelinePacing, len(all))
		var first []*timelinePacing
		for k, p := range all {
			answers[k] = p.a
			if p.session == 0 {
				first = append(first, p.a)
			}
		}
		if len(answers) > 0 {
			rep.printf("pacing %s: %s", way, timelinePacingSummary(answers, guardsKept))
		}
		if reopened {
			rep.printf("pacing %s in session 1: %s", way, timelinePacingSummary(first, sessions[0].tr.guardsKept))
		}
		for _, kind := range kinds {
			var of []*timelinePacing
			for _, p := range all {
				if p.kind == kind {
					of = append(of, p.a)
				}
			}
			if len(of) > 0 {
				rep.printf("pacing %s %s: %s", way, kind, timelinePacingSummary(of, guardsKept))
			}
		}
		if !buffered {
			continue
		}
		for _, before := range ways {
			var of []*timelinePacing
			for _, p := range all {
				if b, ok := exchanges[p.a.exchange-1]; ok && b.way == before && b.session == p.session {
					of = append(of, p.a)
				}
			}
			if len(of) > 0 {
				rep.printf("pacing %s after a %s exchange: %s", way, before, timelinePacingSummary(of, guardsKept))
			}
		}
	}
}
