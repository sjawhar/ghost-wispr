package main

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"runtime/debug"
	"slices"
	"sort"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// judgeContext is how much of the transcript before a request the judge reads.
const judgeContext = 2 * time.Minute

// replayDocument is a replay's report: --json prints it as it is.
type replayDocument struct {
	// Unknown is why no request could be marked, "" when they were.
	Unknown string       `json:"unknown"`
	Header  replayHeader `json:"header"`
	// Runs are the replay's runs, one for each voice engine and model it
	// compares (voiceRuns), in order.
	Runs []*replayRun `json:"runs"`
	// judged says a judge marks the requests too.
	judged bool
}

type replayHeader struct {
	Commit     string          `json:"commit"`
	Sessions   []sessionHeader `json:"sessions"`
	From       string          `json:"from,omitempty"`
	To         string          `json:"to,omitempty"`
	Input      string          `json:"input"`
	Audio      string          `json:"audio"`
	Clock      string          `json:"clock"`
	Jumps      []jumpReport    `json:"clock_jumps"`
	Tail       string          `json:"tail"`
	Judge      string          `json:"judge"`
	Envoy      string          `json:"envoy"`
	Unmeasured string          `json:"unmeasured"`
	Acts       string          `json:"acts"`
	Bars       string          `json:"bars"`
	// JudgeControl is the judge's control (runControl), nil when none was
	// given; JudgeControlRule says which.
	JudgeControl     *controlReport `json:"judge_control"`
	JudgeControlRule string         `json:"judge_control_rule"`
}

// sessionHeader is a replayed session: where it was read from, and its
// segments.
type sessionHeader struct {
	ID       string `json:"id"`
	Source   string `json:"source"`
	Segments int    `json:"segments"`
}

// sessionPlayed is a session as a run played it: how many of its segments
// played, and its room audio with the stretch of it that played.
type sessionPlayed struct {
	ID     string `json:"id"`
	Played int    `json:"played"`
	Audio  string `json:"audio"`
}

// replayRun is one run of the replay: the voice, built from the config
// with the model the run compares, and what it did with each request.
type replayRun struct {
	// Voice names the voice and its models, as the run built it.
	Voice  string `json:"voice"`
	Engine string `json:"engine"`
	// Model is the model the run compares: GPT-Live's backend model, or
	// Deepgram's think model.
	Model string `json:"model"`
	// SharedMaker is the maker the run's model shares with the judge, which
	// the report names beside the run's score: "unknown" when the replay
	// cannot tell the model's maker, "" when the judge is another maker's or
	// there is no judge. Only a model the run compares can share it: the
	// judge of a default model's maker is refused (newReplayJudge).
	SharedMaker string `json:"shared_maker,omitempty"`
	// Unknown is why the run could mark no request, "" when it could.
	Unknown string `json:"unknown"`
	// Stopped is where an interrupt or an error stopped the run, or why it
	// did not run; "" when every session played to its end.
	Stopped  string          `json:"stopped,omitempty"`
	Sessions []sessionPlayed `json:"sessions"`
	Requests []requestReport `json:"requests"`
	// Acts are every dry act of the run: each send, publish and Dispatch
	// write the voice's functions made, and each notice the loop sent, none
	// of which left the replay.
	Acts []actReport `json:"acts"`
	// Outside are the Dispatch calls in no request's span, such as the
	// project list the unit reads before the meeting.
	Outside []dispatchReport `json:"dispatch_outside_requests"`
	Replies []replyReport    `json:"replies"`
	// LateAnswers is the run's late-answer count (countLateAnswers), nil
	// when the run did not play.
	LateAnswers *lateAnswerReport `json:"late_answers"`
	Summary     replaySummary     `json:"summary"`
	// Bars is whether the run meets the replay's bars (barsOf), nil when
	// it did not play or its verdict is UNKNOWN (Unknown says why).
	Bars *barsReport `json:"bars"`
}

// jumpReport is a clock jump (clockJump): the segment stored at RecordedAt
// may lie up to Size off.
type jumpReport struct {
	Session    string  `json:"session"`
	RecordedAt string  `json:"recorded_at"`
	Size       float64 `json:"size_s"`
}

// requestReport is one request: its times are seconds after its to, on the
// replay's clock. WakeWord says its words hold the wake word, which a bar
// reads (barsOf).
type requestReport struct {
	ID             string           `json:"id"`
	Session        string           `json:"session"`
	From           string           `json:"from"`
	To             string           `json:"to"`
	Needs          string           `json:"needs"`
	Said           string           `json:"said"`
	WakeWord       bool             `json:"wake_word"`
	ClockUncertain bool             `json:"clock_uncertain"`
	Heard          []heardReport    `json:"heard"`
	Calls          []callReport     `json:"calls"`
	Dispatch       []dispatchReport `json:"dispatch"`
	Envoy          []envoyReport    `json:"envoy"`
	Acts           []actReport      `json:"acts"`
	Spoken         []spokenReport   `json:"spoken"`
	Replies        []replyReport    `json:"replies"`
	FirstAudio     *float64         `json:"first_audio_after_to"`
	Held           []heldReport     `json:"held_past_exchange"`
	SpokenFacts    []spokenFact     `json:"spoken_facts"`
	Outcomes       []corpusOutcome  `json:"outcomes"`
	CodeCheck      verdict          `json:"code_check"`
	Judge          *judgeReport     `json:"judge"`
	Useful         bool             `json:"useful"`
	Result         string           `json:"result"`
}

// callReport is one function call the loop ran in the request's span: the
// exchange it belongs to, the function, its arguments, and its result.
type callReport struct {
	AfterTo  float64 `json:"after_to"`
	Exchange int     `json:"exchange"`
	Name     string  `json:"name"`
	Args     string  `json:"args"`
	Status   string  `json:"status"`
	Output   string  `json:"output"`
	TookMS   int64   `json:"took_ms"`
}

// heldReport is an answer of the voice whose words it said in the request's
// span, in exchange SaidIn, and whose audio the speaker started only in a
// later exchange, PlayedIn, WaitS seconds after its words; or never (WaitS
// nil): held to the replay's end, or cut before its first frame.
type heldReport struct {
	AfterTo  float64  `json:"after_to"`
	Text     string   `json:"text"`
	SaidIn   int      `json:"said_in_exchange"`
	PlayedIn int      `json:"played_in_exchange,omitempty"`
	WaitS    *float64 `json:"wait_s"`
	State    string   `json:"state"`
}

// heardReport is a final the live transcription gave in the request's span.
type heardReport struct {
	AfterTo float64 `json:"after_to"`
	Speaker int     `json:"speaker"`
	Text    string  `json:"text"`
}

type dispatchReport struct {
	AfterTo  float64 `json:"after_to"`
	Method   string  `json:"method"`
	Argument string  `json:"argument"`
	TookMS   int64   `json:"took_ms"`
	Error    string  `json:"error,omitempty"`
}

// envoyReport is a registry read (call lookup, sessions or role) or a dry
// send or publish (act ask_agent, tell_agent or undo).
type envoyReport struct {
	AfterTo float64 `json:"after_to"`
	Call    string  `json:"call"`
	Act     string  `json:"act,omitempty"`
	Session string  `json:"session"`
	Text    string  `json:"text,omitempty"`
	Dry     bool    `json:"dry,omitempty"`
	EventID string  `json:"event_id,omitempty"`
	State   string  `json:"state,omitempty"`
	Title   string  `json:"title,omitempty"`
	Error   string  `json:"error,omitempty"`
}

// actReport is one dry act: a send or a publish (kind send, publish), a
// Dispatch write (write), or a notice of the loop's (notice); by the
// function that made it (name), to its target, with what it would have
// written or sent, and the event or link it answered with.
type actReport struct {
	At        string  `json:"at"`
	AfterTo   float64 `json:"after_to,omitempty"`
	Session   string  `json:"session"`
	Kind      string  `json:"kind"`
	Name      string  `json:"name"`
	Target    string  `json:"target"`
	Title     string  `json:"title,omitempty"`
	For       string  `json:"for,omitempty"`
	Text      string  `json:"text"`
	EventID   string  `json:"event_id,omitempty"`
	InReplyTo string  `json:"in_reply_to,omitempty"`
	Link      string  `json:"link,omitempty"`
	at        time.Time
}

// spokenReport is a speech of the voice in the span, at when its first
// audio played, or, never played, when the voice said it: all its words
// (Text), those the room heard (Heard: the voice delivered them confirmed),
// what the speaker did with it (State) and how the voice delivered its words
// (Delivery: heard, partly heard, held, not confirmed heard).
type spokenReport struct {
	AfterTo  float64 `json:"after_to"`
	Text     string  `json:"text"`
	Heard    string  `json:"heard"`
	State    string  `json:"state"` // played, cut or never played
	Delivery string  `json:"delivery"`
}

// line is the speech as the judge reads it: when, what the speaker did with
// it, how its words were delivered, the words, and, when only some were
// heard, those.
func (s *spokenReport) line() string {
	line := fmt.Sprintf("%+.2f s (%s; words %s): %s", s.AfterTo, s.State, s.Delivery, s.Text)
	if s.Delivery == deliveryPartly {
		line += fmt.Sprintf("; the room heard only: %s", s.Heard)
	}
	return line
}

// replyReport is a recorded reply and what became of it: its recorded
// arrival (At); delivered, when it arrived on the replay's clock and
// whether the loop held it; the dry send that went to its sender before it
// arrived, if any; and why it was not delivered, or why no dry send names
// it.
type replyReport struct {
	Session   string `json:"session"`
	At        string `json:"at"`
	Issue     string `json:"issue"`
	From      string `json:"from"`
	Text      string `json:"text"`
	Delivered bool   `json:"delivered"`
	ArrivedAt string `json:"arrived_at,omitempty"`
	Held      bool   `json:"held"`
	DrySend   string `json:"dry_send,omitempty"`
	Why       string `json:"why,omitempty"`
	arrived   time.Time
}

type replaySummary struct {
	Useful        int `json:"useful"`
	Requests      int `json:"requests"`
	UsefulNoNeeds int `json:"useful_no_needs"`
	NoNeeds       int `json:"no_needs"`
	// Unknown counts the requests the code check could not mark
	// (resultUnknown); with any, the run fails.
	Unknown int `json:"unknown"`
	// JudgeFailed counts the requests the judge gave no verdict on; with
	// any, Judgment says the judgment is incomplete.
	JudgeFailed int    `json:"judge_failed"`
	Judgment    string `json:"judgment"`
}

// newReplayDocument is the report's header, before anything played.
func newReplayDocument(opts *replayOptions, cfg *config.Config, sessions []*replaySession, tail time.Duration) *replayDocument {
	doc := &replayDocument{Header: replayHeader{
		Commit:     replayCommit(),
		Input:      replayInputRule,
		Audio:      replayAudioRule,
		Clock:      replayClockRule,
		Tail:       fmt.Sprintf("%v of the recording's clock after each session's last segment", tail),
		Judge:      "not run: no --judge, so the code check alone decides",
		Envoy:      "none configured: the voice has no agent functions",
		Unmeasured: replayUnmeasured,
		Acts:       "dry: no Envoy message was sent or published, no notice sent, and nothing was written to Dispatch; Dispatch's and Envoy's reads are live",
		Bars:       replayBarsRule,
	}}
	switch {
	case opts.judge == "":
		doc.Header.JudgeControlRule = "none: no --judge"
	case opts.judgeControl == "":
		doc.Header.JudgeControlRule = "none: no --judge-control, so nothing shows the judge can tell a bad answer"
	default:
		doc.Header.JudgeControlRule = fmt.Sprintf("the judge, on what Wispr said on the replayed day (%s), may mark at most %d of the requests useful, else the replay prints UNKNOWN", opts.judgeControl, opts.controlMax)
	}
	if cfg.Concierge.EnvoyURL != "" {
		doc.Header.Envoy = "the live registry, read without a credential, as the hub's credential-free user (the unit reads it with its broker token); every send and publish dry"
	}
	if opts.judge != "" {
		doc.Header.Judge = opts.judge + ": a request is useful when the code check and the judge both say so"
		doc.judged = true
	}
	if !opts.from.IsZero() {
		doc.Header.From = utcText(opts.from)
	}
	if !opts.to.IsZero() {
		doc.Header.To = utcText(opts.to)
	}
	for _, s := range sessions {
		doc.Header.Sessions = append(doc.Header.Sessions, sessionHeader{ID: s.ID, Source: s.Source, Segments: len(s.Segments)})
		for _, j := range clockJumps(s.bases) {
			doc.Header.Jumps = append(doc.Header.Jumps, jumpReport{Session: s.ID, RecordedAt: utcText(s.Segments[j.Segment].Timestamp), Size: seconds2(j.Size)})
		}
	}
	return doc
}

// newRun adds the report of a run of v, which has yet to play the
// sessions, and returns it.
func (d *replayDocument) newRun(v *voiceRun, sessions int) *replayRun {
	run := &replayRun{Engine: v.engine, Model: v.model, Sessions: make([]sessionPlayed, 0, sessions), Summary: replaySummary{Judgment: "the code check alone: no --judge"}}
	if d.judged {
		run.Summary.Judgment = "complete"
	}
	d.Runs = append(d.Runs, run)
	return run
}

// played notes how many of session's segments played in the run, and its
// audio as it played.
func (r *replayRun) played(session string, n int, audio string) {
	r.Sessions = append(r.Sessions, sessionPlayed{ID: session, Played: n, Audio: audio})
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

// count adds req to the run's summary.
func (r *replayRun) count(req *requestReport) {
	r.Summary.Requests++
	if req.Needs == "" {
		r.Summary.NoNeeds++
	}
	switch req.Result {
	case resultUseful:
		r.Summary.Useful++
		if req.Needs == "" {
			r.Summary.UsefulNoNeeds++
		}
	case resultUnknown:
		r.Summary.Unknown++
	case resultJudgeFailed:
		r.Summary.JudgeFailed++
		r.Summary.Judgment = fmt.Sprintf("incomplete: the judge gave no verdict on %d requests", r.Summary.JudgeFailed)
	}
}

// failed reports whether the run fails the replay: it marked nothing
// (UNKNOWN), was stopped or did not run, has a request the code check could
// not mark or the judge gave no verdict on, misses its bars (barsOf), or has
// fewer useful requests than minUseful (when it is 0 or more).
func (r *replayRun) failed(minUseful int) bool {
	return r.Unknown != "" || r.Stopped != "" || r.Summary.Unknown > 0 || r.Summary.JudgeFailed > 0 || (r.Bars != nil && !r.Bars.Met) || (minUseful >= 0 && r.Summary.Useful < minUseful)
}

// exitCode is the replay's exit status: 1 when it marked nothing (UNKNOWN),
// ran nothing, or a run failed (replayRun.failed); else 0.
func (d *replayDocument) exitCode(minUseful int) int {
	if d.Unknown != "" || len(d.Runs) == 0 {
		return 1
	}
	for _, r := range d.Runs {
		if r.failed(minUseful) {
			return 1
		}
	}
	return 0
}

// fill marks each request and writes what the run saw in its span, lists
// every dry act and every recorded reply of the run, counts its late
// answers, and reads its bars.
func (r *replayRun) fill(ctx context.Context, requests []*corpusRequest, owned map[*corpusRequest][]int, plans map[string]*replayPlan, log *replayLog, record *replayRecord, judge *replayJudge) {
	// The spans of the requests whose first segment played.
	spans := requestSpans(requests, owned, plans)
	for req := range spans {
		if p := plans[req.Session]; owned[req][0] >= p.played {
			delete(spans, req)
		}
	}
	writes := writesOf(log, record)
	r.Acts = actsOf(log, writes)
	r.Replies = repliesOf(log, record)
	for _, c := range log.dispatch {
		if !inAnySpan(spans, c.At) {
			r.Outside = append(r.Outside, dispatchReport{Method: c.Method, Argument: c.Argument, TookMS: c.Took.Milliseconds(), Error: c.Err})
		}
	}
	for _, req := range requests {
		report := requestReport{ID: req.ID, Session: req.Session, From: utcText(req.From), To: utcText(req.To), Needs: req.Needs, Said: req.Said, WakeWord: req.wake, Outcomes: req.Outcomes}
		span, played := spans[req]
		if !played {
			report.CodeCheck = verdict{Why: "its segments did not play"}
		} else {
			p := plans[req.Session]
			// What another recorder session's meeting did is no evidence for
			// this request, whatever its time.
			run := &requestRun{from: span[0], to: span[1],
				sends:   ofRecording(log.sends, req.Session, func(s *envoySend) string { return s.Recording }),
				lookups: ofRecording(log.lookups, req.Session, func(l *envoyLookup) string { return l.Recording }),
				writes:  ofRecording(writes, req.Session, func(w *dispatchWrite) string { return w.Recording }),
				spoken:  ofRecording(log.spoken, req.Session, func(s *spokenText) string { return s.Recording }),
				replies: ofRecording(log.replies, req.Session, func(e *replyEntry) string { return e.Reply.Session }),
			}
			report.ClockUncertain = p.uncertain(span)
			report.describe(run, p.wall(req.To), log, r.Acts, r.Replies, req.Session)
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
		r.count(&report)
		r.Requests = append(r.Requests, report)
	}
	r.countLateAnswers(ctx, log, record, judge)
	// A run the hub refused a registry read is UNKNOWN before its bars are
	// read: an UNKNOWN run has no bars (barsOf), so its report never says
	// them met.
	if why := hubRefusal(log.lookups); why != "" && r.Unknown == "" {
		r.Unknown = why
	}
	r.Bars = barsOf(r)
}

// writesOf is every act of the function set's Dispatch writes in log and
// record: each dry Dispatch write, an issue's named by the function that
// made it, the one whose write row in the voice record holds the link the
// dry writer returned for it, as file_issue and file_item both create
// issues (a link names one write: another write of the same text is never
// named by it; an issue no row holds the link of keeps its name); and, from
// the voice record, as they write nothing to Dispatch, each request for a
// meeting's notes made, and each undo made of one, on its issue. Every
// other undo is its dry write's.
func writesOf(log *replayLog, record *replayRecord) []dispatchWrite {
	writes := slices.Clone(log.writes)
	for i := range writes {
		w := &writes[i]
		if w.Method != "create_issue" || w.Link == "" {
			continue
		}
		for j := range record.writes {
			if row := &record.writes[j]; row.Link == w.Link {
				w.Name = row.Name
				break
			}
		}
	}
	// notes is, by session and act, the issue of a request for notes: an
	// undo names the act, the latest of that id before it.
	notes := map[[2]string]string{}
	for i := range record.writes {
		row := &record.writes[i]
		if row.Status != string(tools.StatusOK) {
			continue
		}
		switch row.Name {
		case "put_notes":
			notes[[2]string{row.SessionID, row.Act}] = row.Target
			writes = append(writes, dispatchWrite{At: row.At, Recording: row.SessionID, Method: "note_target", Name: row.Name, Target: row.Target, Text: row.Text})
		case "undo":
			if issue, found := notes[[2]string{row.SessionID, row.Target}]; found {
				writes = append(writes, dispatchWrite{At: row.At, Recording: row.SessionID, Method: "note_withdrawal", Name: row.Name, Target: issue, Text: row.Text})
			}
		}
	}
	return writes
}

// actsOf is every dry act of log, in the order they began: each send and
// publish, each of writes (writesOf), and each notice.
func actsOf(log *replayLog, writes []dispatchWrite) []actReport {
	var acts []actReport
	for i := range log.sends {
		s := &log.sends[i]
		acts = append(acts, actReport{at: s.At, Session: s.Recording, Kind: s.kind(), Name: s.act(), Target: s.Target, Text: s.Text, EventID: s.EventID, InReplyTo: s.InReplyTo})
	}
	for i := range writes {
		w := &writes[i]
		acts = append(acts, actReport{at: w.At, Session: w.Recording, Kind: "write", Name: w.Name, Target: w.Target, Title: w.Title, For: w.For, Text: w.Text, Link: w.Link})
	}
	for i := range log.notices {
		n := &log.notices[i]
		acts = append(acts, actReport{at: n.At, Session: n.Recording, Kind: "notice", Name: "notice", Target: n.Target, Text: n.Text, InReplyTo: n.InReplyTo})
	}
	sort.SliceStable(acts, func(a, b int) bool { return acts[a].at.Before(acts[b].at) })
	for i := range acts {
		acts[i].At = utcText(acts[i].at)
	}
	return acts
}

// repliesOf is every recorded reply and what became of it: whether the loop
// held a delivered one, and the newest dry send or publish that asked a
// reply of its sender, in its session, before it arrived.
func repliesOf(log *replayLog, record *replayRecord) []replyReport {
	var replies []replyReport
	for i := range log.replies {
		entry := &log.replies[i]
		r := entry.Reply
		report := replyReport{Session: r.Session, At: utcText(r.At), Issue: r.Issue, From: r.From, Text: r.Text, Delivered: entry.Delivered, Why: entry.Why, arrived: entry.At}
		if !entry.Delivered {
			replies = append(replies, report)
			continue
		}
		report.ArrivedAt = utcText(entry.At)
		report.Held = entry.Held
		var newest *envoySend
		for j := range log.sends {
			s := &log.sends[j]
			if s.Recording == r.Session && s.Reply != envoy.ReplyNone && (s.Target == r.From || s.Holder == r.From) && !s.At.After(entry.At) && (newest == nil || !s.At.Before(newest.At)) {
				newest = s
			}
		}
		if newest != nil {
			report.DrySend = newest.EventID
		} else {
			report.Why = fmt.Sprintf("no dry send went to %s before it arrived", r.From)
		}
		replies = append(replies, report)
	}
	return replies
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

// describe writes what run saw in its span, its times after to: what the
// room said, each function call, read and dry act, what the voice said and
// its first audio, its answers held past their exchange, and the facts it
// said that nothing it was given held (spokenFacts).
func (r *requestReport) describe(run *requestRun, to time.Time, log *replayLog, acts []actReport, replies []replyReport, session string) {
	after := func(t time.Time) float64 { return math.Round(t.Sub(to).Seconds()*1000) / 1000 }
	for _, s := range log.segments {
		if s.Session == session && run.holds(s.At) {
			r.Heard = append(r.Heard, heardReport{AfterTo: after(s.At), Speaker: s.Speaker, Text: s.Text})
		}
	}
	for i := range log.calls {
		if c := &log.calls[i]; c.Recording == session && run.holds(c.At) {
			r.Calls = append(r.Calls, callReport{AfterTo: after(c.At), Exchange: c.Exchange, Name: c.Name, Args: c.Args, Status: c.Status, Output: c.Output, TookMS: c.Took.Milliseconds()})
		}
	}
	for _, c := range log.dispatch {
		if run.holds(c.At) && c.Recording == session {
			r.Dispatch = append(r.Dispatch, dispatchReport{AfterTo: after(c.At), Method: c.Method, Argument: c.Argument, TookMS: c.Took.Milliseconds(), Error: c.Err})
		}
	}
	for i := range run.lookups {
		l := &run.lookups[i]
		if run.holds(l.At) {
			of := l.Session
			if l.Holder != "" {
				of += " held by " + l.Holder
			}
			r.Envoy = append(r.Envoy, envoyReport{AfterTo: after(l.At), Call: l.Call, Session: of, State: string(l.State), Title: l.Title, Error: l.Err})
		}
	}
	for i := range run.sends {
		s := &run.sends[i]
		if run.holds(s.At) {
			r.Envoy = append(r.Envoy, envoyReport{AfterTo: after(s.At), Call: s.kind(), Act: s.act(), Session: s.Target, Text: s.Text, Dry: true, EventID: s.EventID, State: string(s.State)})
		}
	}
	sort.SliceStable(r.Envoy, func(a, b int) bool { return r.Envoy[a].AfterTo < r.Envoy[b].AfterTo })
	for i := range acts {
		if a := acts[i]; a.Session == session && run.holds(a.at) {
			a.AfterTo = after(a.at)
			r.Acts = append(r.Acts, a)
		}
	}
	for i := range run.spoken {
		s := &run.spoken[i]
		at, state, in := spokenPlace(run, s)
		if in != holdsNot {
			r.Spoken = append(r.Spoken, spokenReport{AfterTo: after(at), Text: s.Text, Heard: s.Heard, State: state, Delivery: s.delivery()})
			if !s.Played.IsZero() || s.Joined {
				for _, f := range spokenFacts(s.Heard, evidenceBefore(log, session, s.At)) {
					f.AfterTo = after(at)
					r.SpokenFacts = append(r.SpokenFacts, f)
				}
			}
		}
		if !s.Played.IsZero() && run.holds(s.Played) && (r.FirstAudio == nil || after(s.Played) < *r.FirstAudio) {
			first := after(s.Played)
			r.FirstAudio = &first
		}
		if held, ok := heldPast(s, log.exchanges); ok && run.holds(s.At) {
			held.AfterTo = after(s.At)
			r.Held = append(r.Held, held)
		}
	}
	for i := range replies {
		if reply := &replies[i]; reply.Delivered && reply.Session == session && run.holds(reply.arrived) {
			r.Replies = append(r.Replies, *reply)
		}
	}
}

// spokenPlace is where the report puts s in run's span, as the code check
// places it (playedIn): a speech the speaker started, at its first audio; a
// speech that played inside another one (Joined), which has no start of its
// own, by that speech's start and end, in the span when it lay wholly in
// it, UNKNOWN when it lay across the span's edge or its times were never
// seen (which state then says), never by when the voice said its words; a
// speech that never played, at its words.
func spokenPlace(run *requestRun, s *spokenText) (at time.Time, state string, in holding) {
	switch {
	case !s.Played.IsZero():
		at = s.Played
	case s.Joined:
		at = cmp.Or(s.JoinedFrom, s.At)
		in = run.playedIn(s, time.Time{})
		if in == holdsUnknown {
			return at, s.state() + "; UNKNOWN whether in this request's span: the speech it played inside lay across the span's edge, or was never seen", in
		}
		return at, s.state(), in
	default:
		at = s.At
	}
	if run.holds(at) {
		in = holdsYes
	}
	return at, s.state(), in
}

// heldPast is s as an answer held past its exchange: one whose words the
// voice said in an exchange of its session and whose audio the speaker
// started only in a later one, or never started (and that played inside no
// other speech). ok is false for any other speech.
func heldPast(s *spokenText, exchanges []exchangeEntry) (heldReport, bool) {
	saidIn := exchangeAt(exchanges, s.Recording, s.At)
	if saidIn == 0 {
		return heldReport{}, false
	}
	held := heldReport{Text: s.Text, SaidIn: saidIn, State: s.state()}
	switch {
	case s.Played.IsZero() && !s.Joined:
		return held, true
	case s.Played.IsZero():
		return heldReport{}, false
	}
	held.PlayedIn = exchangeAt(exchanges, s.Recording, s.Played)
	if held.PlayedIn <= saidIn {
		return heldReport{}, false
	}
	wait := seconds2(s.Played.Sub(s.At))
	held.WaitS = &wait
	return held, true
}

// judgeInput is what the judge reads of the request: the room's words, the
// transcript of the judgeContext before from, and what the report says
// Wispr said, whether each speech played, and what it did.
func (r *requestReport) judgeInput(req *corpusRequest, log *replayLog, from time.Time) *judgeInput {
	in := &judgeInput{Said: req.Said, Outcomes: req.Outcomes, Facts: req.Facts, Note: req.Note}
	for _, s := range log.segments {
		if s.Session == req.Session && !s.At.Before(from.Add(-judgeContext)) && s.At.Before(from) {
			in.Before = append(in.Before, fmt.Sprintf("%+.1f s, speaker %d: %s", s.At.Sub(from).Seconds(), s.Speaker, s.Text))
		}
	}
	for i := range r.Spoken {
		in.Spoken = append(in.Spoken, r.Spoken[i].line())
	}
	for _, c := range r.Dispatch {
		in.Did = append(in.Did, fmt.Sprintf("%+.2f s Dispatch %s %s", c.AfterTo, c.Method, c.Argument))
	}
	for i := range r.Envoy {
		in.Did = append(in.Did, r.Envoy[i].line())
	}
	for i := range r.Acts {
		if a := &r.Acts[i]; a.Kind == "write" {
			in.Did = append(in.Did, a.line())
		}
	}
	return in
}

func utcText(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// seconds2 is d in seconds, to the millisecond.
func seconds2(d time.Duration) float64 { return math.Round(d.Seconds()*1000) / 1000 }
