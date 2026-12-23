package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// replayBarsRule says, for the header, what each run must meet on its own
// (c-replay's bars, barsOf).
const replayBarsRule = "each run on its own: at least 9 in 10 of the requests whose words hold the wake word useful (rounded up), every request whose words hold none useful, and on Deepgram a late-answer count of 0, counted: an UNKNOWN count misses it"

// barsReport is whether a run meets the bars: at least 9 in 10 of the
// requests whose words hold the wake word useful, rounded up (9 of the 10
// of 2026-11-30); every request whose words hold none useful (rows 4, 6 and
// 7 of the review, which GPT-Live heard only because it kept the exchange
// open); and, on Deepgram, whose conversation names the exchange, a
// late-answer count of 0, as counted: an UNKNOWN count is no 0, and misses
// it. Missed says each bar the run misses.
type barsReport struct {
	Met         bool     `json:"met"`
	WakeRows    int      `json:"wake_word_rows"`
	WakeUseful  int      `json:"wake_word_useful"`
	WakeNeeded  int      `json:"wake_word_needed"`
	OtherRows   int      `json:"other_rows"`
	OtherUseful int      `json:"other_useful"`
	Missed      []string `json:"missed,omitempty"`
}

// barsOf is whether r, which played, meets the bars (barsReport); nil when
// it marked nothing. A request the code check could not mark (UNKNOWN)
// misses them: it may or may not be useful.
func barsOf(r *replayRun) *barsReport {
	if r.Unknown != "" {
		return nil
	}
	b := &barsReport{}
	var notUseful, unknown []string
	for i := range r.Requests {
		req := &r.Requests[i]
		if req.Result == resultUnknown {
			unknown = append(unknown, req.ID)
		}
		switch {
		case req.WakeWord:
			b.WakeRows++
			if req.Useful {
				b.WakeUseful++
			}
		default:
			b.OtherRows++
			if req.Useful {
				b.OtherUseful++
			} else {
				notUseful = append(notUseful, req.ID)
			}
		}
	}
	if len(unknown) > 0 {
		b.Missed = append(b.Missed, fmt.Sprintf("the code check could not mark requests %s (UNKNOWN), so the bars cannot be shown met", strings.Join(unknown, ", ")))
	}
	b.WakeNeeded = int(math.Ceil(float64(9*b.WakeRows) / 10))
	if b.WakeUseful < b.WakeNeeded {
		b.Missed = append(b.Missed, fmt.Sprintf("%d of the %d requests that hold the wake word are useful, fewer than %d", b.WakeUseful, b.WakeRows, b.WakeNeeded))
	}
	if len(notUseful) > 0 {
		b.Missed = append(b.Missed, fmt.Sprintf("of the requests that hold no wake word, %s not useful", strings.Join(notUseful, ", ")))
	}
	if late := r.LateAnswers; r.Engine == config.VoiceEngineDGAgent {
		switch {
		case late == nil || late.Count == nil:
			why := "the run counted none"
			if late != nil {
				why = late.Unknown
			}
			b.Missed = append(b.Missed, fmt.Sprintf("Deepgram's late-answer count is UNKNOWN (%s); its bar needs a count of 0", why))
		case *late.Count > 0:
			b.Missed = append(b.Missed, fmt.Sprintf("Deepgram's late-answer count is %d; its conversation names the exchange, so it must be 0", *late.Count))
		}
	}
	b.Met = len(b.Missed) == 0
	return b
}

// holdsWakeWord reports whether said, a request's words, holds the wake
// word, as detector names it (transcript.Detector.IsName: as configured, or
// a sound-alike spelling, as "Whisper").
func holdsWakeWord(detector *transcript.Detector, said string) bool {
	for _, word := range strings.Fields(said) {
		if detector.IsName(strings.TrimFunc(word, func(r rune) bool { return !unicode.IsLetter(r) })) {
			return true
		}
	}
	return false
}

// questionRow is one row of the unit's question log as ghost-wispr voice
// questions --json prints it (S5-3's export of 2026-11-30): a turn of the
// meeting and what Wispr said and did with it. The replay reads the export,
// not the log: S6 drops the log.
type questionRow struct {
	SessionID     string    `json:"session_id"`
	HeardFrom     time.Time `json:"heard_from"`
	HeardTo       time.Time `json:"heard_to"`
	Heard         string    `json:"heard"`
	VendorWording string    `json:"vendor_wording"`
	Engine        string    `json:"engine"`
	IssueKey      string    `json:"issue_key"`
	Outcome       string    `json:"outcome"`
	Answer        string    `json:"answer"`
	FirstAudioMS  *int64    `json:"first_audio_ms"`
}

// readQuestionRows reads the question-log export at path.
func readQuestionRows(path string) ([]questionRow, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rows []questionRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("%s is no export of ghost-wispr voice questions --json: %w", path, err)
	}
	for i := range rows {
		if rows[i].SessionID == "" || rows[i].HeardTo.IsZero() {
			return nil, fmt.Errorf("%s: row %d names no session_id or no heard_to", path, i+1)
		}
	}
	return rows, nil
}

// controlReport is the judge's control: the judge, on what Wispr said and
// did with each request on the day (the question log's export, File),
// must mark at most MaxUseful of them useful; if it marks more it cannot
// tell a bad answer, and the replay prints UNKNOWN.
type controlReport struct {
	File      string           `json:"file"`
	MaxUseful int              `json:"max_useful"`
	Useful    int              `json:"useful"`
	Requests  int              `json:"requests"`
	Verdicts  []controlVerdict `json:"verdicts"`
}

// controlVerdict is the judge's verdict on one request of the control: how
// many question-log rows answered it that day, and the verdict or why there
// is none.
type controlVerdict struct {
	ID     string `json:"id"`
	Rows   int    `json:"question_rows"`
	Useful bool   `json:"useful"`
	Why    string `json:"why"`
	Error  string `json:"error,omitempty"`
}

// controlRows are the question-log rows of each request: a row goes to the
// request of its session nearest to it, within requestSpanMax, its heard
// words against the request's stored times.
func controlRows(requests []*corpusRequest, rows []questionRow) map[*corpusRequest][]questionRow {
	of := map[*corpusRequest][]questionRow{}
	for i := range rows {
		row := &rows[i]
		var best *corpusRequest
		bestGap := requestSpanMax
		for _, req := range requests {
			if req.Session != row.SessionID {
				continue
			}
			gap := time.Duration(0)
			switch {
			case row.HeardTo.Before(req.From):
				gap = req.From.Sub(row.HeardTo)
			case row.HeardFrom.After(req.To):
				gap = row.HeardFrom.Sub(req.To)
			}
			if gap <= bestGap {
				best, bestGap = req, gap
			}
		}
		if best != nil {
			of[best] = append(of[best], *row)
		}
	}
	return of
}

// controlInput is what the judge reads of req in the control: as a run's
// request reads (judgeInput), with what Wispr said and did that day, from
// rows, in place of what the replay's voice did.
func controlInput(req *corpusRequest, session *replaySession, rows []questionRow) *judgeInput {
	in := &judgeInput{Said: req.Said, Outcomes: req.Outcomes, Facts: req.Facts, Note: req.Note}
	if session != nil {
		for i := range session.Segments {
			seg := &session.Segments[i]
			if !seg.Timestamp.Before(req.From.Add(-judgeContext)) && seg.Timestamp.Before(req.From) {
				in.Before = append(in.Before, fmt.Sprintf("%+.1f s, speaker %d: %s", seg.Timestamp.Sub(req.From).Seconds(), seg.Speaker, seg.Text))
			}
		}
	}
	for i := range rows {
		row := &rows[i]
		at := row.HeardTo.Sub(req.To)
		state := "never played"
		if row.FirstAudioMS != nil {
			state = "played"
			if row.Outcome == "stopped" || row.Outcome == "never_mind" {
				state = "cut"
			}
		}
		if strings.TrimSpace(row.Answer) != "" {
			in.Spoken = append(in.Spoken, fmt.Sprintf("%+.2f s (%s): %s", at.Seconds(), state, oneLine(row.Answer)))
		}
		did := "outcome " + row.Outcome
		if row.IssueKey != "" {
			did += ", about issue " + row.IssueKey
		}
		in.Did = append(in.Did, fmt.Sprintf("%+.2f s %s", at.Seconds(), did))
	}
	return in
}

// runControl judges what Wispr said and did that day with each of requests
// (controlInput), and returns the control's report, and why the replay
// cannot trust the judge, "" when it can: the export holds no row of any of
// requests, so it gives the judge nothing Wispr said that day and shows
// nothing of whether it can tell a bad answer (the report is then nil: the
// judge judged nothing); the judge gave no verdict on one; or it marked more
// than maxUseful useful. A request no row answers is judged as Wispr left it
// that day, with nothing said: no row is made up for it.
func runControl(ctx context.Context, judge *replayJudge, file string, maxUseful int, requests []*corpusRequest, sessions []*replaySession, rows []questionRow) (*controlReport, string) {
	of := controlRows(requests, rows)
	if len(of) == 0 {
		return nil, fmt.Sprintf("the judge's control (--judge-control): %s holds no question-log row of the replayed requests (%d rows; none of a request's session within %v of it), so it gives the judge nothing Wispr said that day, and cannot show the judge tells a bad answer", file, len(rows), requestSpanMax)
	}
	report := &controlReport{File: file, MaxUseful: maxUseful, Requests: len(requests)}
	bySession := map[string]*replaySession{}
	for _, s := range sessions {
		bySession[s.ID] = s
	}
	var failed []string
	for _, req := range requests {
		v := controlVerdict{ID: req.ID, Rows: len(of[req])}
		got, err := judge.judge(ctx, controlInput(req, bySession[req.Session], of[req]))
		if err != nil {
			v.Error = err.Error()
			failed = append(failed, req.ID)
		} else {
			v.Useful, v.Why = got.Useful, got.Why
			if got.Useful {
				report.Useful++
			}
		}
		report.Verdicts = append(report.Verdicts, v)
	}
	switch {
	case len(failed) > 0:
		return report, fmt.Sprintf("the judge's control (--judge-control): the judge gave no verdict on what Wispr said that day with requests %s", strings.Join(failed, ", "))
	case report.Useful > maxUseful:
		return report, fmt.Sprintf("the judge's control (--judge-control): the judge marked %d of the %d requests useful on what Wispr said that day, more than the %d it may: it cannot tell a bad answer", report.Useful, report.Requests, maxUseful)
	}
	return report, ""
}
