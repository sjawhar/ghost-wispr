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
	set := voiceFunctions(unitDispatch(cfg, logger), timelineNoRecord{}, nil, timelineNoRecord{}, newUnitAgents(cfg, &envoyLifetime{}, logger), nil,
		voiceFunctionOptions{projectKeys: keys.Get})
	return &timelineProduct{functions: set.Functions}
}

// timelineNoRecord is -product's record and state: present, so that the function set declares
// what the unit's declares, and never read, as no function runs.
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
func (timelineNoRecord) State() tools.WisprState { return tools.WisprState{} }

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
// minutes (voice.NewSeed), the wake's question, about to play, among them, as the loop keeps a
// final before it wakes on it.
func (r *timelineRoom) start(start *voice.Start, p *timelineProduct, next timelineQuestionClip) {
	now := time.Now()
	finals := slices.Clone(r.finals)
	if next.text != "" {
		finals = append(finals, voice.TurnText{Speaker: 0, Text: next.text, At: now})
	}
	start.Functions = p.functions()
	start.Seed = voice.NewSeed(r.saved, finals, now)
}

// timelineQuestionTexts gives each question its text in the room, Deepgram's words for its clip,
// which -product's seeds hold as the unit's hold the room's finals, and gives interrupt.wav's
// when a barge question will play it. Only a clip that will play, and holds audio, is sent: a
// run with no barge question needs no interrupt.wav (readTimelineQuestions).
func timelineQuestionTexts(ctx context.Context, dg *timelineDeepgram, questions []timelineQuestionClip, interrupt []int16) (interruptText string, err error) {
	text := func(pcm []int16) (string, error) {
		if len(pcm) == 0 {
			return "", nil
		}
		raw := make([]byte, 2*len(pcm))
		for j, v := range pcm {
			binary.LittleEndian.PutUint16(raw[2*j:], uint16(v))
		}
		words, err := dg.wordsAt(ctx, raw, timelineQuestionRate)
		if err != nil {
			return "", err
		}
		texts := make([]string, len(words))
		for k, w := range words {
			texts[k] = w.Word
		}
		return strings.Join(texts, " "), nil
	}
	for i := range questions {
		if questions[i].text, err = text(questions[i].pcm); err != nil {
			return "", fmt.Errorf("%s: %w", questions[i].name, err)
		}
	}
	if !slices.ContainsFunc(questions, func(q timelineQuestionClip) bool { return q.kind == kindBarge }) {
		return "", nil
	}
	if interruptText, err = text(interrupt); err != nil {
		return "", fmt.Errorf("%s: %w", timelineInterruptName, err)
	}
	return interruptText, nil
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
// released, its input unmuted, it is told that earlier results are held, and the room's audio
// goes to it again.
func (p *timelinePlay) wake() {
	p.conv.HoldAudio(false)
	_ = p.conv.Mute(false)
	p.tell(voice.HeldResultsContext)
	p.feeding.Store(true)
	p.exchange = true
}

// endExchange ends the exchange as the loop's endExchangeLocked does: the room's audio stops
// going to the session, its audio is held, and its input muted.
func (p *timelinePlay) endExchange() {
	p.feeding.Store(false)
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

// timelineProductLine is product.json: the functions -product's first session declared.
type timelineProductLine struct {
	Functions []string `json:"functions"`
}

// writeTimelineProduct writes product.json in dir with the names of functions.
func writeTimelineProduct(dir string, functions []tools.Function) ([]string, error) {
	line := timelineProductLine{Functions: []string{}}
	for _, f := range functions {
		line.Functions = append(line.Functions, f.Name)
	}
	data, err := json.Marshal(line)
	if err != nil {
		return nil, err
	}
	return line.Functions, os.WriteFile(filepath.Join(dir, timelineProductFile), append(data, '\n'), 0o600)
}

// setProduct keeps the functions the run's first session declared: in product.json, and in its
// trace, which the live report reads as -score reads product.json.
func (r *timelineRecorder) setProduct(functions []tools.Function) error {
	names, err := writeTimelineProduct(r.dir, functions)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.product, r.functions = true, names
	return nil
}

// loadTimelineProduct reads product.json in dir: the functions a -product run declared, and
// whether it was one (a run kept with none was not).
func loadTimelineProduct(dir string) (functions []string, product bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, timelineProductFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	var line timelineProductLine
	if err := json.Unmarshal(data, &line); err != nil || line.Functions == nil {
		return nil, false, keptErrorf("%s holds no list of functions: %s", timelineProductFile, strings.TrimSpace(string(data)))
	}
	return line.Functions, true, nil
}

// reportTimelineProduct says how the run opened its sessions.
func reportTimelineProduct(rep *timelineReport, tr *timelineTrace) {
	if !tr.product {
		rep.printf("sessions: opened with no functions and no seed, unmuted once (without -product)")
		return
	}
	rep.printf("sessions: opened as the unit opens them (-product): %d functions declared (%s), the room's words of the questions as their seed, told at each wake that earlier results are held, muted %d s after each answer that ends its exchange, each call refused",
		len(tr.functions), strings.Join(tr.functions, ", "), int(voice.ExchangeQuietWait/time.Second))
}

// timelinePacing is one answer's pacing: whether text of its own arrived, and its first and
// last arrival on the primary stream; its first loud frame's start and last one's end; the
// largest gap from the latest text of the session to one of its loud frames' end, the gap G-b
// tests (-1 when no text came before any of them); how many of its loud frames G-b fired on,
// over the session's continuous stream; and its measured words and those G-b made unknown.
type timelinePacing struct {
	question                 int
	text                     bool
	firstText, lastText      int64
	firstLoud, lastLoud, gap int64
	fired                    int
	measured, guarded        int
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
// of the loud frames G-b fired on over the session's stream (timelineRule).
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
		a := timelinePacing{question: i, firstLoud: frames[0].Start, lastLoud: frames[len(frames)-1].End, gap: -1}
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
		out = append(out, a)
	}
	return out
}

// sortSearch is the index of the first of sorted at or past at.
func sortSearch(sorted []int64, at int64) int {
	i, _ := slices.BinarySearch(sorted, at)
	return i
}

// reportTimelinePacing reports each answer's pacing, and each kind's: how much loud audio came
// after the answer's own last text, how long its text took to arrive over how long its audio is,
// how many answers had a loud frame G-b fired on, and how many of their measured words G-b made
// unknown.
func reportTimelinePacing(rep *timelineReport, tr *timelineTrace, answers []timelinePacing, kinds []string) {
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
		rep.printf("pacing %s (%s): %s, loud audio %.2f to %.2f s%s; %s; G-b fired on %d loud frames, %d of %d measured words unknown",
			q.name, q.kind, text, samplesMS(a.firstLoud)/1000, samplesMS(a.lastLoud)/1000, pace, gap, a.fired, a.guarded, a.measured)
	}
	for _, kind := range kinds {
		var after, ratios []float64
		answered, fired, measured, guarded := 0, 0, 0, 0
		for k := range answers {
			a := &answers[k]
			if tr.questions[a.question].kind != kind {
				continue
			}
			answered++
			if a.text {
				after, ratios = append(after, a.after()), append(ratios, a.ratio())
			}
			if a.fired > 0 {
				fired++
			}
			measured, guarded = measured+a.measured, guarded+a.guarded
		}
		if answered == 0 {
			rep.printf("pacing %s: no answer with loud audio", kind)
			continue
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
		rep.printf("pacing %s: %d answers; %s; %d answers with a loud frame more than %d ms after the latest text, which G-b fired on%s; G-b %d of %d measured words",
			kind, answered, pace, fired, gptlive.DeliveryRule.GuardMS, ratio, guarded, measured)
	}
}
