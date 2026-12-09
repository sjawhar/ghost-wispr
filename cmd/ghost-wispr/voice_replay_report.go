package main

import (
	"context"
	"fmt"
	"math"
	"runtime/debug"
	"sort"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// judgeContext is how much of the transcript before a request the judge reads.
const judgeContext = 2 * time.Minute

// replayDocument is a replay's report: --json prints it as it is.
type replayDocument struct {
	// Unknown is why no request could be marked, "" when they were.
	Unknown  string          `json:"unknown"`
	Header   replayHeader    `json:"header"`
	Requests []requestReport `json:"requests"`
	// Acts are every dry act of the replay: each send, publish and Dispatch
	// write the voice's functions made, and each notice the loop sent, none
	// of which left the replay.
	Acts []actReport `json:"acts"`
	// Outside are the Dispatch calls in no request's span, such as the
	// project list the unit reads before the meeting.
	Outside []dispatchReport `json:"dispatch_outside_requests"`
	Replies []replyReport    `json:"replies"`
	Summary replaySummary    `json:"summary"`
}

type replayHeader struct {
	Commit     string          `json:"commit"`
	Voice      string          `json:"voice"`
	Sessions   []sessionReport `json:"sessions"`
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
	// Stopped is where an interrupt or an error stopped the replay, "" when
	// every session played to its end.
	Stopped string `json:"stopped,omitempty"`
}

// sessionReport is a replayed session: its segments, how many of them
// played, and its room audio with the stretch of it that played.
type sessionReport struct {
	ID       string `json:"id"`
	Source   string `json:"source"`
	Segments int    `json:"segments"`
	Played   int    `json:"played"`
	Audio    string `json:"audio"`
}

// jumpReport is a clock jump (clockJump): the segment stored at RecordedAt
// may lie up to Size off.
type jumpReport struct {
	Session    string  `json:"session"`
	RecordedAt string  `json:"recorded_at"`
	Size       float64 `json:"size_s"`
}

// requestReport is one request: its times are seconds after its to, on the
// replay's clock.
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
	Acts           []actReport      `json:"acts"`
	Spoken         []spokenReport   `json:"spoken"`
	Replies        []replyReport    `json:"replies"`
	FirstAudio     *float64         `json:"first_audio_after_to"`
	Outcomes       []corpusOutcome  `json:"outcomes"`
	CodeCheck      verdict          `json:"code_check"`
	Judge          *judgeReport     `json:"judge"`
	Useful         bool             `json:"useful"`
	Result         string           `json:"result"`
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
// audio played, or, never played, when the voice said it.
type spokenReport struct {
	AfterTo float64 `json:"after_to"`
	Text    string  `json:"text"`
	State   string  `json:"state"` // played, cut or never played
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
	// JudgeFailed counts the requests the judge gave no verdict on; with
	// any, Judgment says the judgment is incomplete.
	JudgeFailed int    `json:"judge_failed"`
	Judgment    string `json:"judgment"`
}

// newReplayDocument is the report's header, before anything played.
func newReplayDocument(opts *replayOptions, cfg *config.Config, sessions []*replaySession, tail time.Duration) *replayDocument {
	doc := &replayDocument{Header: replayHeader{
		Commit:     replayCommit(),
		Voice:      opts.engine,
		Input:      replayInputRule,
		Audio:      replayAudioRule,
		Clock:      replayClockRule,
		Tail:       fmt.Sprintf("%v of the recording's clock after each session's last segment", tail),
		Judge:      "not run: no --judge, so the code check alone decides",
		Envoy:      "none configured: the voice has no agent functions",
		Unmeasured: replayUnmeasured,
		Acts:       "dry: no Envoy message was sent or published, no notice sent, and nothing was written to Dispatch; Dispatch's and Envoy's reads are live",
	}, Summary: replaySummary{Judgment: "the code check alone: no --judge"}}
	if cfg.Concierge.EnvoyURL != "" {
		doc.Header.Envoy = "the live registry; every send and publish dry"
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
	for _, s := range sessions {
		doc.Header.Sessions = append(doc.Header.Sessions, sessionReport{ID: s.ID, Source: s.Source, Segments: len(s.Segments)})
	}
	return doc
}

// played notes how many of session's segments played, and its audio as it
// played.
func (d *replayDocument) played(session string, n int, audio string) {
	for i := range d.Header.Sessions {
		if d.Header.Sessions[i].ID == session {
			d.Header.Sessions[i].Played, d.Header.Sessions[i].Audio = n, audio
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

// fill marks each request and writes what it saw in its span, and lists
// every dry act and every recorded reply.
func (d *replayDocument) fill(ctx context.Context, requests []*corpusRequest, owned map[*corpusRequest][]int, plans map[string]*replayPlan, log *replayLog, record *replayRecord, judge *replayJudge) {
	for _, s := range d.Header.Sessions {
		p := plans[s.ID]
		if p == nil {
			continue
		}
		for _, j := range p.jumps {
			d.Header.Jumps = append(d.Header.Jumps, jumpReport{Session: s.ID, RecordedAt: utcText(p.segments[j.Segment].Timestamp), Size: seconds2(j.Size)})
		}
	}
	// The spans of the requests whose first segment played.
	spans := requestSpans(requests, owned, plans)
	for req := range spans {
		if p := plans[req.Session]; owned[req][0] >= p.played {
			delete(spans, req)
		}
	}
	d.Acts = actsOf(log, record)
	d.Replies = repliesOf(log, record)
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
			// this request, whatever its time.
			run := &requestRun{from: span[0], to: span[1],
				sends:   ofRecording(log.sends, req.Session, func(s *envoySend) string { return s.Recording }),
				lookups: ofRecording(log.lookups, req.Session, func(l *envoyLookup) string { return l.Recording }),
				writes:  ofRecording(log.writes, req.Session, func(w *dispatchWrite) string { return w.Recording }),
				spoken:  ofRecording(log.spoken, req.Session, func(s *spokenText) string { return s.Recording }),
			}
			report.ClockUncertain = p.uncertain(span)
			report.describe(run, p.wall(req.To), log, d.Acts, d.Replies, req.Session)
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

// actsOf is every dry act of log, in the order they began: a comment's
// function is the one whose write row in the voice record holds the text it
// wrote, as comment and put_notes both comment.
func actsOf(log *replayLog, record *replayRecord) []actReport {
	var acts []actReport
	for i := range log.sends {
		s := &log.sends[i]
		acts = append(acts, actReport{at: s.At, Session: s.Recording, Kind: s.kind(), Name: s.act(), Target: s.Target, Text: s.Text, EventID: s.EventID, InReplyTo: s.InReplyTo})
	}
	for i := range log.writes {
		w := &log.writes[i]
		name := w.Name
		if w.Method == "comment" {
			for j := range record.writes {
				if row := &record.writes[j]; row.Text == w.Text && row.SessionID == w.Recording {
					name = row.Name
				}
			}
		}
		acts = append(acts, actReport{at: w.At, Session: w.Recording, Kind: "write", Name: name, Target: w.Target, Title: w.Title, For: w.For, Text: w.Text, Link: w.Link})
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

// describe writes what run saw in its span, its times after to.
func (r *requestReport) describe(run *requestRun, to time.Time, log *replayLog, acts []actReport, replies []replyReport, session string) {
	after := func(t time.Time) float64 { return math.Round(t.Sub(to).Seconds()*1000) / 1000 }
	for _, s := range log.segments {
		if s.Session == session && run.holds(s.At) {
			r.Heard = append(r.Heard, heardReport{AfterTo: after(s.At), Speaker: s.Speaker, Text: s.Text})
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
		at := s.Played
		if at.IsZero() {
			at = s.At
		}
		if run.holds(at) {
			r.Spoken = append(r.Spoken, spokenReport{AfterTo: after(at), Text: s.Text, State: s.state()})
		}
	}
	for i := range replies {
		if reply := &replies[i]; reply.Delivered && reply.Session == session && run.holds(reply.arrived) {
			r.Replies = append(r.Replies, *reply)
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
// Wispr said, whether each speech played, and what it did.
func (r *requestReport) judgeInput(req *corpusRequest, log *replayLog, from time.Time) *judgeInput {
	in := &judgeInput{Said: req.Said, Outcomes: req.Outcomes, Facts: req.Facts, Note: req.Note}
	for _, s := range log.segments {
		if s.Session == req.Session && !s.At.Before(from.Add(-judgeContext)) && s.At.Before(from) {
			in.Before = append(in.Before, fmt.Sprintf("%+.1f s, speaker %d: %s", s.At.Sub(from).Seconds(), s.Speaker, s.Text))
		}
	}
	for _, s := range r.Spoken {
		in.Spoken = append(in.Spoken, fmt.Sprintf("%+.2f s (%s): %s", s.AfterTo, s.State, s.Text))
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
