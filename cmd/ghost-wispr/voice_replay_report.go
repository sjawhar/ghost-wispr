package main

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// requestSpanMax is how long after its to a request owns what happened, on
// the recording's clock, unless the next request of its session begins
// sooner.
const requestSpanMax = 60 * time.Second

// judgeContext is how much of the transcript before a request the judge reads.
const judgeContext = 2 * time.Minute

// replayUnmeasured says, for the header, which outcomes cannot match: an act
// of a kind the replay does not record (replayActs), as the Concierge takes
// no other.
var replayUnmeasured = "an act other than " + strings.Join(replayActs, " and ") + " cannot match: the Concierge takes no other, and a send that asks no reply is a notice that ends, replaces or cancels a question, never an act"

// replayDocument is a replay's report: --json prints it as it is.
type replayDocument struct {
	// Unknown is why no request could be marked, "" when they were.
	Unknown  string          `json:"unknown"`
	Header   replayHeader    `json:"header"`
	Requests []requestReport `json:"requests"`
	// Outside are the Dispatch calls in no request's span, such as the
	// project list the Concierge reads before the meeting.
	Outside []dispatchReport `json:"dispatch_outside_requests"`
	// Tasks are the scratch ledger's questions to agents at the end.
	Tasks   []taskReport  `json:"tasks"`
	Replies []replyReport `json:"replies"`
	Summary replaySummary `json:"summary"`
}

type replayHeader struct {
	Commit      string          `json:"commit"`
	Sessions    []sessionReport `json:"sessions"`
	From        string          `json:"from,omitempty"`
	To          string          `json:"to,omitempty"`
	Input       string          `json:"input"`
	Voice       string          `json:"voice"`
	Audio       string          `json:"audio"`
	Clock       string          `json:"clock"`
	Jumps       []jumpReport    `json:"clock_jumps"`
	MaxGap      string          `json:"max_gap"`
	Tail        string          `json:"tail"`
	SpeechFinal string          `json:"speech_final"`
	Model       string          `json:"model"`
	Judge       string          `json:"judge"`
	Envoy       string          `json:"envoy"`
	Joined      []joinedHeader  `json:"joined_agents"`
	Unmeasured  string          `json:"unmeasured"`
	Acts        string          `json:"acts"`
	// Stopped is where an interrupt or an error stopped the replay, "" when
	// every session played to its end.
	Stopped string `json:"stopped,omitempty"`
}

// sessionReport is a replayed session: Audio is its recording, and the
// stretch of it that played, or why none played.
type sessionReport struct {
	ID       string `json:"id"`
	Source   string `json:"source"`
	Segments int    `json:"segments"`
	Played   int    `json:"played"`
	Audio    string `json:"audio"`
}

// jumpReport is a clock jump (clockJump): the segment stored at RecordedAt
// may play up to Size off, AfterStart into its session's replay.
type jumpReport struct {
	Session    string  `json:"session"`
	RecordedAt string  `json:"recorded_at"`
	Size       float64 `json:"size_s"`
	AfterStart float64 `json:"after_start_s"`
}

// joinedHeader is the joined agents a session was given, for the
// Concierge's joined hook.
type joinedHeader struct {
	Session string `json:"session"`
	Agents  string `json:"agents"`
}

// requestReport is one request: its times are seconds after its to, on the
// playback's clock.
type requestReport struct {
	ID             string           `json:"id"`
	Session        string           `json:"session"`
	From           string           `json:"from"`
	To             string           `json:"to"`
	Needs          string           `json:"needs"`
	Said           string           `json:"said"`
	ClockUncertain bool             `json:"clock_uncertain"`
	Heard          []heardReport    `json:"heard"`
	Dispatch       []dispatchReport `json:"dispatch"`
	Envoy          []envoyReport    `json:"envoy"`
	Spoken         []spokenReport   `json:"spoken"`
	Held           heldReport       `json:"held"`
	FirstAudio     *float64         `json:"first_audio_after_to"`
	Outcomes       []corpusOutcome  `json:"outcomes"`
	CodeCheck      verdict          `json:"code_check"`
	Judge          *judgeReport     `json:"judge"`
	Useful         bool             `json:"useful"`
	Result         string           `json:"result"`
}

// heardReport is a question log row of the request's span: what the
// Supervisor handed the Concierge, and how it ended.
type heardReport struct {
	AfterTo      float64 `json:"after_to"`
	Heard        string  `json:"heard"`
	Vendor       string  `json:"vendor_wording,omitempty"`
	Outcome      string  `json:"outcome"`
	IssueKey     string  `json:"issue_key,omitempty"`
	Answer       string  `json:"answer"`
	FirstAudioMS *int64  `json:"first_audio_ms"`
	TookMS       int64   `json:"took_ms"`
}

type dispatchReport struct {
	AfterTo  float64 `json:"after_to"`
	Method   string  `json:"method"`
	Argument string  `json:"argument"`
	TookMS   int64   `json:"took_ms"`
	Error    string  `json:"error,omitempty"`
}

// envoyReport is a registry lookup or a dry send: a question (act
// ask_agent) or a notice, to Session, or to Role, whose holder Session was.
type envoyReport struct {
	AfterTo float64 `json:"after_to"`
	Call    string  `json:"call"` // lookup or send
	Act     string  `json:"act,omitempty"`
	Session string  `json:"session"`
	Role    string  `json:"role,omitempty"`
	Text    string  `json:"text,omitempty"`
	Dry     bool    `json:"dry,omitempty"`
	EventID string  `json:"event_id,omitempty"`
	State   string  `json:"state,omitempty"`
	Title   string  `json:"title,omitempty"`
	Error   string  `json:"error,omitempty"`
}

// spokenReport is a text voice A synthesised in the span, or a speech of
// voice B or C with its own words (mode "own words"), at when its first
// frame played, or, never played, when it was synthesised or begun.
type spokenReport struct {
	AfterTo float64 `json:"after_to"`
	Mode    string  `json:"mode"`
	Text    string  `json:"text"`
	State   string  `json:"state"` // played, cut or never played
}

// heldReport is the held answers of the request's span: the recorded replies
// delivered in it, the ledger's answers spoken in it, and the replies it owns
// that were not delivered.
type heldReport struct {
	Delivered []replyReport `json:"delivered"`
	Spoken    []heldSpoken  `json:"spoken"`
	Unused    []replyReport `json:"unused"`
}

type heldSpoken struct {
	AfterTo  float64 `json:"after_to"`
	Task     string  `json:"task"`
	IssueKey string  `json:"issue_key"`
}

type taskReport struct {
	ID            string `json:"id"`
	SessionID     string `json:"session_id"`
	IssueKey      string `json:"issue_key"`
	Holder        string `json:"holder"`
	State         string `json:"state"`
	AskedAt       string `json:"asked_at"`
	AnswerWritten string `json:"answer_written"`
	SpokenAt      string `json:"spoken_at,omitempty"`
}

// replyReport is a recorded reply and what became of it (replyEntry): its
// recorded arrival (At) and, delivered, when the replay delivered it.
type replyReport struct {
	Session    string `json:"session"`
	At         string `json:"at"`
	Issue      string `json:"issue"`
	From       string `json:"from"`
	Text       string `json:"text"`
	Delivered  bool   `json:"delivered"`
	ReplayedAt string `json:"replayed_at,omitempty"`
	Task       string `json:"task,omitempty"`
	AsFrom     string `json:"as_from,omitempty"`
	How        string `json:"how,omitempty"`
	Why        string `json:"why,omitempty"`
}

type replaySummary struct {
	Useful        int `json:"useful"`
	Requests      int `json:"requests"`
	UsefulNoNeeds int `json:"useful_no_needs"`
	NoNeeds       int `json:"no_needs"`
	// JudgeFailed counts the requests the judge gave no verdict on; with
	// any, Judgment says the judgment is incomplete.
	JudgeFailed int    `json:"judge_failed"`
	Judgment    string `json:"judgment"`
}

// newReplayDocument is the report's header, before anything played.
func newReplayDocument(opts *replayOptions, cfg *config.Config, sessions []*replaySession, scripted bool, tail time.Duration) *replayDocument {
	doc := &replayDocument{Header: replayHeader{
		Commit:      replayCommit(),
		Input:       replayInputRule,
		Clock:       replayClockRule,
		MaxGap:      "off",
		Tail:        fmt.Sprintf("%v of the recording's clock after each session's last final", tail),
		SpeechFinal: speechFinalRule,
		Model:       replayConfigModel(cfg, scripted),
		Judge:       "not run: no --judge, so the code check alone decides",
		Envoy:       "none configured",
		Unmeasured:  replayUnmeasured,
		Acts:        "dry: no Envoy message was sent and nothing was written to Dispatch",
	}, Summary: replaySummary{Judgment: "the code check alone: no --judge"}}
	if cfg.Concierge.EnvoyURL != "" {
		doc.Header.Envoy = "the live registry; every send dry"
	}
	if opts.maxGap > 0 {
		doc.Header.MaxGap = fmt.Sprintf("every gap longer than %v shortened to %v, the tail and the deadlines too", opts.maxGap, opts.maxGap)
	}
	if opts.judge != "" {
		doc.Header.Judge = opts.judge + ": a request is useful when the code check and the judge both say so"
		doc.Summary.Judgment = "complete"
	}
	if !opts.from.IsZero() {
		doc.Header.From = utcText(opts.from)
	}
	if !opts.to.IsZero() {
		doc.Header.To = utcText(opts.to)
	}
	doc.Header.Voice = replayVoiceName(cfg)
	doc.Header.Audio = "none: voice A hears only the transcript"
	if roomVoice(cfg.Voice.Engine) != "" {
		doc.Header.Audio = replayAudioRule
	}
	for _, s := range sessions {
		report := sessionReport{ID: s.ID, Source: s.Source, Segments: len(s.Segments), Audio: "none"}
		if s.audio != nil {
			report.Audio = s.audio.describe(0, 0)
		}
		doc.Header.Sessions = append(doc.Header.Sessions, report)
		joined := "none given"
		if n := len(s.Joined); n > 0 {
			joined = fmt.Sprintf("%d given, each from its join time", n)
		}
		doc.Header.Joined = append(doc.Header.Joined, joinedHeader{Session: s.ID, Agents: joined})
	}
	return doc
}

// replayVoiceName is the voice a replay plays through (replayVoiceOf), as
// the report names it.
func replayVoiceName(cfg *config.Config) string {
	const dry = "built as the unit builds it; its speech plays on no device, and what it said is its own transcript"
	switch cfg.Voice.Engine {
	case config.VoiceEngineTTS:
		return "voice A (tts), over the replay's silent text voice: no text-to-speech provider is called"
	case config.VoiceEngineGPTLive:
		return fmt.Sprintf("voice B (gptlive): the real GPT-Live, %s, %s", cfg.Voice.GPTLive.Model, dry)
	case config.VoiceEngineDGAgent:
		return fmt.Sprintf("voice C (dgagent): Deepgram's real Voice Agent on %s, think model %s, %s; a speech's words that come after its audio go with the next speech", cfg.Voice.DGAgent.Provider, cmp.Or(cfg.Voice.DGAgent.ThinkModel, "Deepgram's default"), dry)
	}
	return fmt.Sprintf("voice.engine %q", cfg.Voice.Engine)
}

// played notes how many of session's segments played, and the stretch of
// its recording that played.
func (d *replayDocument) played(session *replaySession, n int, fed [2]time.Duration) {
	for i := range d.Header.Sessions {
		if d.Header.Sessions[i].ID != session.ID {
			continue
		}
		d.Header.Sessions[i].Played = n
		if session.audio != nil {
			d.Header.Sessions[i].Audio = session.audio.describe(fed[0], fed[1])
		}
	}
}

// replayCommit is the commit the binary was built from: the release's, else
// the one Go recorded, else unknown.
func replayCommit() string {
	if Commit != "unknown" {
		return Commit
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" {
				return s.Value
			}
		}
	}
	return Commit
}

// count adds r to the summary.
func (d *replayDocument) count(r *requestReport) {
	d.Summary.Requests++
	if r.Needs == "" {
		d.Summary.NoNeeds++
	}
	switch r.Result {
	case resultUseful:
		d.Summary.Useful++
		if r.Needs == "" {
			d.Summary.UsefulNoNeeds++
		}
	case resultJudgeFailed:
		d.Summary.JudgeFailed++
		d.Summary.Judgment = fmt.Sprintf("incomplete: the judge gave no verdict on %d requests", d.Summary.JudgeFailed)
	}
}

// exitCode is the run's exit status: 1 when it marked nothing (UNKNOWN), was
// stopped, has a request the judge gave no verdict on, or has fewer useful
// requests than minUseful (when it is 0 or more); else 0.
func (d *replayDocument) exitCode(minUseful int) int {
	if d.Unknown != "" || d.Header.Stopped != "" || d.Summary.JudgeFailed > 0 || (minUseful >= 0 && d.Summary.Useful < minUseful) {
		return 1
	}
	return 0
}

// fill marks each request and writes what it saw in its span.
func (d *replayDocument) fill(ctx context.Context, requests []*corpusRequest, owned map[*corpusRequest][]int, plans map[string]*replayPlan, log *replayLog, ledger *ledgerOutcome, judge *replayJudge) {
	var tasks []storage.VoiceTask
	for _, of := range ledger.tasks {
		tasks = append(tasks, of...)
	}
	sort.SliceStable(tasks, func(a, b int) bool { return tasks[a].AskedAt.Before(tasks[b].AskedAt) })
	for i := range tasks {
		d.Tasks = append(d.Tasks, newTaskReport(&tasks[i]))
	}
	for _, s := range d.Header.Sessions {
		p := plans[s.ID]
		if p == nil {
			continue
		}
		for _, j := range p.jumps {
			d.Header.Jumps = append(d.Header.Jumps, jumpReport{Session: s.ID, RecordedAt: utcText(p.segments[j.Segment].Timestamp), Size: seconds2(j.Size), AfterStart: seconds2(j.to)})
		}
	}
	// The spans of the requests whose first segment played.
	spans := requestSpans(requests, owned, plans)
	for req := range spans {
		if p := plans[req.Session]; owned[req][0] >= p.played {
			delete(spans, req)
		}
	}
	unused := map[*corpusRequest][]replyReport{}
	for i := range log.replies {
		entry := &log.replies[i]
		report := newReplyReport(&entry.Reply, entry)
		d.Replies = append(d.Replies, report)
		if !entry.Delivered {
			if owner := ownerAt(requests, spans, entry.Reply.Session, entry.At); owner != nil {
				unused[owner] = append(unused[owner], report)
			}
		}
	}
	for _, s := range d.Header.Sessions {
		p := plans[s.ID]
		if p == nil {
			continue
		}
		for _, r := range p.late {
			report := newReplyReport(r, &replyEntry{Why: "not delivered: it arrived after its session's tail ended"})
			d.Replies = append(d.Replies, report)
			if owner := ownerStored(requests, r.Session, r.At); owner != nil {
				unused[owner] = append(unused[owner], report)
			}
		}
	}
	for _, c := range log.dispatch {
		if !inAnySpan(spans, c.At) {
			d.Outside = append(d.Outside, dispatchReport{Method: c.Method, Argument: c.Argument, TookMS: c.Took.Milliseconds(), Error: c.Err})
		}
	}
	for _, req := range requests {
		report := requestReport{ID: req.ID, Session: req.Session, From: utcText(req.From), To: utcText(req.To), Needs: req.Needs, Said: req.Said, Outcomes: req.Outcomes}
		span, played := spans[req]
		if !played {
			report.CodeCheck = verdict{Why: "its segments did not play"}
		} else {
			p := plans[req.Session]
			// What another recorder session's meeting did is no evidence for
			// this request, whatever its time. A held answer spoken again
			// counts only for a task of this session's ledger (heldSpoken).
			run := &requestRun{from: span[0], to: span[1], tasks: ledger.tasks[req.Session],
				sends:      ofRecording(log.sends, req.Session, func(s *envoySend) string { return s.Recording }),
				lookups:    ofRecording(log.lookups, req.Session, func(l *envoyLookup) string { return l.Recording }),
				spoken:     ofRecording(log.spoken, req.Session, func(s *spokenText) string { return s.Recording }),
				heldSpeaks: log.held,
				heard:      log.heardAnswers,
			}
			report.ClockUncertain = p.uncertain(span)
			report.describe(run, p.wall(req.To), log, ledger, req.Session)
			report.Held.Unused = unused[req]
			report.CodeCheck = codeCheck(req, run)
			if judge != nil {
				report.Judge = &judgeReport{}
				v, err := judge.judge(ctx, report.judgeInput(req, log, span[0]))
				if err != nil {
					report.Judge.Error = err.Error()
				} else {
					report.Judge.verdict = v
				}
			}
		}
		report.Result = requestResult(report.CodeCheck, report.Judge)
		report.Useful = report.Result == resultUseful
		d.count(&report)
		d.Requests = append(d.Requests, report)
	}
}

// ofRecording is the entries of items kept while session played (or after it,
// before the next began), by recording, the entry's Recording.
func ofRecording[T any](items []T, session string, recording func(*T) string) []T {
	var kept []T
	for i := range items {
		if recording(&items[i]) == session {
			kept = append(kept, items[i])
		}
	}
	return kept
}

// inAnySpan reports whether at falls in some request's span.
func inAnySpan(spans map[*corpusRequest][2]time.Time, at time.Time) bool {
	for _, span := range spans {
		if !at.Before(span[0]) && at.Before(span[1]) {
			return true
		}
	}
	return false
}

// ownerAt is the request of session whose span holds at, a time of the
// playback's clock, else the newest whose span began before it.
func ownerAt(requests []*corpusRequest, spans map[*corpusRequest][2]time.Time, session string, at time.Time) *corpusRequest {
	var newest *corpusRequest
	for _, req := range requests {
		span, ok := spans[req]
		if !ok || req.Session != session || at.Before(span[0]) {
			continue
		}
		if at.Before(span[1]) {
			return req
		}
		if newest == nil || span[0].After(spans[newest][0]) {
			newest = req
		}
	}
	return newest
}

// ownerStored is the newest request of session that began by at, a stored
// time: the owner of a reply too late to be mapped.
func ownerStored(requests []*corpusRequest, session string, at time.Time) *corpusRequest {
	var newest *corpusRequest
	for _, req := range requests {
		if req.Session == session && !req.From.After(at) && (newest == nil || req.From.After(newest.From)) {
			newest = req
		}
	}
	return newest
}

// describe writes what run saw in its span, its times after to.
func (r *requestReport) describe(run *requestRun, to time.Time, log *replayLog, ledger *ledgerOutcome, session string) {
	after := func(t time.Time) float64 { return math.Round(t.Sub(to).Seconds()*1000) / 1000 }
	for i := range ledger.questions {
		q := &ledger.questions[i]
		if q.SessionID != session || !run.holds(q.AskedAt) {
			continue
		}
		heard := heardReport{AfterTo: after(q.AskedAt), Heard: q.Heard, Vendor: q.VendorWording, Outcome: string(q.Outcome), IssueKey: q.IssueKey, Answer: q.Answer, TookMS: q.Took.Milliseconds()}
		if q.FirstAudio != nil {
			ms := q.FirstAudio.Milliseconds()
			heard.FirstAudioMS = &ms
		}
		r.Heard = append(r.Heard, heard)
	}
	for _, c := range log.dispatch {
		if run.holds(c.At) && c.Recording == session {
			r.Dispatch = append(r.Dispatch, dispatchReport{AfterTo: after(c.At), Method: c.Method, Argument: c.Argument, TookMS: c.Took.Milliseconds(), Error: c.Err})
		}
	}
	for _, l := range run.lookups {
		if run.holds(l.At) {
			r.Envoy = append(r.Envoy, envoyReport{AfterTo: after(l.At), Call: "lookup", Session: l.Session, State: string(l.State), Title: l.Title, Error: l.Err})
		}
	}
	for i := range run.sends {
		s := &run.sends[i]
		if run.holds(s.At) {
			r.Envoy = append(r.Envoy, envoyReport{AfterTo: after(s.At), Call: "send", Act: s.act(), Session: s.Target, Role: s.Role, Text: s.Text, Dry: true, EventID: s.EventID, State: string(s.State)})
		}
	}
	sort.SliceStable(r.Envoy, func(a, b int) bool { return r.Envoy[a].AfterTo < r.Envoy[b].AfterTo })
	for i := range run.spoken {
		s := &run.spoken[i]
		at := s.Played
		if at.IsZero() {
			at = s.At
		}
		if run.holds(at) {
			r.Spoken = append(r.Spoken, spokenReport{AfterTo: after(at), Mode: s.mode(), Text: s.Text, State: s.state()})
		}
	}
	for i := range log.replies {
		entry := &log.replies[i]
		if entry.Delivered && entry.Reply.Session == session && run.holds(entry.At) {
			r.Held.Delivered = append(r.Held.Delivered, newReplyReport(&entry.Reply, entry))
		}
	}
	for i := range run.tasks {
		task := &run.tasks[i]
		if task.SpokenAt != nil && run.holds(*task.SpokenAt) {
			r.Held.Spoken = append(r.Held.Spoken, heldSpoken{AfterTo: after(*task.SpokenAt), Task: task.ID, IssueKey: task.IssueKey})
		}
	}
	for _, e := range log.timings {
		if e.Event == "first_audio" && e.Session == session && run.holds(e.At) {
			first := after(e.At)
			r.FirstAudio = &first
			break
		}
	}
}

// judgeInput is what the judge reads of the request: the room's words, the
// transcript of the judgeContext before from, and what the report says
// Wispr said, whether each text played, and what it did.
func (r *requestReport) judgeInput(req *corpusRequest, log *replayLog, from time.Time) *judgeInput {
	in := &judgeInput{Said: req.Said, Outcomes: req.Outcomes, Facts: req.Facts, Note: req.Note}
	for _, s := range log.segments {
		if s.Session == req.Session && !s.At.Before(from.Add(-judgeContext)) && s.At.Before(from) {
			in.Before = append(in.Before, fmt.Sprintf("%+.1f s, speaker %d: %s", s.At.Sub(from).Seconds(), s.Speaker, s.Text))
		}
	}
	for _, s := range r.Spoken {
		in.Spoken = append(in.Spoken, fmt.Sprintf("%+.2f s %s (%s): %s", s.AfterTo, s.Mode, s.State, s.Text))
	}
	for _, c := range r.Dispatch {
		in.Did = append(in.Did, fmt.Sprintf("%+.2f s Dispatch %s %s", c.AfterTo, c.Method, c.Argument))
	}
	for i := range r.Envoy {
		in.Did = append(in.Did, r.Envoy[i].line())
	}
	return in
}

func newTaskReport(t *storage.VoiceTask) taskReport {
	report := taskReport{ID: t.ID, SessionID: t.SessionID, IssueKey: t.IssueKey, Holder: t.Holder, State: string(t.State), AskedAt: utcText(t.AskedAt), AnswerWritten: t.AnswerWritten}
	if t.SpokenAt != nil {
		report.SpokenAt = utcText(*t.SpokenAt)
	}
	return report
}

func newReplyReport(r *corpusReply, entry *replyEntry) replyReport {
	report := replyReport{Session: r.Session, At: utcText(r.At), Issue: r.Issue, From: r.From, Text: r.Text, Delivered: entry.Delivered, Task: entry.Task, AsFrom: entry.AsFrom, How: entry.How, Why: entry.Why}
	if entry.Delivered {
		report.ReplayedAt = utcText(entry.At)
	}
	return report
}

func utcText(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// seconds2 is d in seconds, to the millisecond.
func seconds2(d time.Duration) float64 { return math.Round(d.Seconds()*1000) / 1000 }
