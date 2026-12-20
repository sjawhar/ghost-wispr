package main

import (
	"cmp"
	"fmt"
	"io"
	"strings"
)

// line is the call as the text report and the judge read it.
func (e *envoyReport) line() string {
	if e.Act == "" {
		text := fmt.Sprintf("%+.2f s Envoy registry %s of %s: %s", e.AfterTo, e.Call, e.Session, e.State)
		if e.Title != "" {
			text += fmt.Sprintf(" %q", e.Title)
		}
		if e.Error != "" {
			text += " (error: " + e.Error + ")"
		}
		return text
	}
	return fmt.Sprintf("%+.2f s Envoy %s %s to %s [dry] event %s: %s", e.AfterTo, e.Act, e.Call, e.Session, e.EventID, oneLine(e.Text))
}

// line is the act as the text report and the judge read it.
func (a *actReport) line() string {
	text := fmt.Sprintf("%+.2f s %s %s to %s [dry]", a.AfterTo, a.Name, a.Kind, a.Target)
	if a.Title != "" {
		text += fmt.Sprintf(" titled %q", a.Title)
	}
	if a.For != "" {
		text += " for " + a.For
	}
	if a.Link != "" {
		text += " " + a.Link
	}
	if a.EventID != "" {
		text += " event " + a.EventID
	}
	if a.InReplyTo != "" {
		text += " in reply to " + a.InReplyTo
	}
	return text + ": " + oneLine(a.Text)
}

// oneLine is text with its line breaks as " / ".
func oneLine(text string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(text, "\n", " / ")), " ")
}

// print writes the report for a person.
func (d *replayDocument) print(w io.Writer) error {
	var b strings.Builder
	h := &d.Header
	fmt.Fprintf(&b, "ghost-wispr voice replay, commit %s\n", h.Commit)
	for _, s := range h.Sessions {
		fmt.Fprintf(&b, "session %s (%s): %d segments\n", s.ID, s.Source, s.Segments)
	}
	if h.From != "" || h.To != "" {
		fmt.Fprintf(&b, "window: %s to %s\n", dash(h.From), dash(h.To))
	}
	fmt.Fprintf(&b, "input: %s\naudio: %s\nclock: %s\n", h.Input, h.Audio, h.Clock)
	for _, j := range h.Jumps {
		fmt.Fprintf(&b, "clock jump: session %s, the segment stored %s may lie up to %.3f s off\n", j.Session, j.RecordedAt, j.Size)
	}
	fmt.Fprintf(&b, "tail: %s\njudge: %s\nEnvoy: %s\nunmeasured: %s\nacts: %s\nbars: %s\njudge control: %s\n", h.Tail, h.Judge, h.Envoy, h.Unmeasured, h.Acts, h.Bars, h.JudgeControlRule)
	if c := h.JudgeControl; c != nil {
		fmt.Fprintf(&b, "judge control: %d of the %d requests marked useful on what Wispr said that day (at most %d)\n", c.Useful, c.Requests, c.MaxUseful)
		for _, v := range c.Verdicts {
			fmt.Fprintf(&b, "  request %s, %d question-log rows: %s\n", v.ID, v.Rows, v.line())
		}
	}
	if d.Unknown != "" {
		fmt.Fprintf(&b, "\nUNKNOWN: %s\n", d.Unknown)
		_, err := io.WriteString(w, b.String())
		return err
	}
	for i, r := range d.Runs {
		fmt.Fprintf(&b, "\n== run %d of %d: %s\n", i+1, len(d.Runs), cmp.Or(r.Voice, r.Engine+" with "+r.Model))
		r.print(&b)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// print writes the run for a person.
func (r *replayRun) print(b *strings.Builder) {
	for _, s := range r.Sessions {
		fmt.Fprintf(b, "session %s: %d segments played; audio %s\n", s.ID, s.Played, dash(s.Audio))
	}
	if r.Stopped != "" {
		fmt.Fprintf(b, "STOPPED %s\n", r.Stopped)
	}
	if r.Unknown != "" {
		fmt.Fprintf(b, "UNKNOWN: %s\n", r.Unknown)
		return
	}
	for i := range r.Requests {
		r.Requests[i].print(b)
	}
	if len(r.Acts) > 0 {
		b.WriteString("\ndry acts:\n")
		for i := range r.Acts {
			a := &r.Acts[i]
			fmt.Fprintf(b, "  %s session %s: %s\n", a.At, dash(a.Session), strings.TrimPrefix(a.line(), fmt.Sprintf("%+.2f s ", a.AfterTo)))
		}
	}
	if len(r.Outside) > 0 {
		b.WriteString("\nDispatch calls in no request's span:\n")
		for _, c := range r.Outside {
			fmt.Fprintf(b, "  %s %s (%d ms)%s\n", c.Method, c.Argument, c.TookMS, errNote(c.Error))
		}
	}
	if len(r.Replies) > 0 {
		b.WriteString("\nrecorded replies:\n")
		for i := range r.Replies {
			reply := &r.Replies[i]
			fmt.Fprintf(b, "  %s from %s about %s: %s\n    text: %q\n", reply.At, reply.From, dash(reply.Issue), reply.outcome(), oneLine(reply.Text))
		}
	}
	unmarked := ""
	if r.Summary.Unknown > 0 {
		unmarked = fmt.Sprintf("; %d the code check could not mark (UNKNOWN)", r.Summary.Unknown)
	}
	fmt.Fprintf(b, "\nsummary: %d of %d requests useful; %d of %d with no needs useful%s; judgment: %s%s\n",
		r.Summary.Useful, r.Summary.Requests, r.Summary.UsefulNoNeeds, r.Summary.NoNeeds, unmarked, r.Summary.Judgment, r.sharedNote())
	r.LateAnswers.print(b)
	if r.Bars != nil {
		if r.Bars.Met {
			fmt.Fprintf(b, "bars: met (%d of %d requests with the wake word useful, %d needed; %d of %d others)\n", r.Bars.WakeUseful, r.Bars.WakeRows, r.Bars.WakeNeeded, r.Bars.OtherUseful, r.Bars.OtherRows)
		} else {
			fmt.Fprintf(b, "bars: MISSED: %s\n", strings.Join(r.Bars.Missed, "; "))
		}
	}
}

// print writes the late-answer count for a person: the count, or UNKNOWN
// and why, then each speech that started inside an exchange.
func (l *lateAnswerReport) print(b *strings.Builder) {
	if l == nil {
		return
	}
	if l.Count != nil {
		fmt.Fprintf(b, "late answers: %d\n", *l.Count)
	} else {
		fmt.Fprintf(b, "late answers: UNKNOWN: %s\n", l.Unknown)
	}
	for i := range l.Speeches {
		s := &l.Speeches[i]
		tie := ""
		switch {
		case s.Late:
			tie = fmt.Sprintf("LATE: answers exchange %d, unasked", s.Answers[0])
		case len(s.Answers) == 1:
			tie = fmt.Sprintf("answers exchange %d (%s)", s.Answers[0], s.Tied)
			if s.Asked && s.Answers[0] < s.Exchange {
				tie += ", asked for"
			}
		}
		if s.Why != "" {
			tie = strings.TrimPrefix(tie+"; "+s.Why, "; ")
		}
		fmt.Fprintf(b, "  session %s, exchange %d, speech %d %q: %s\n", s.Session, s.Exchange, s.Speech, oneLine(s.Text), tie)
	}
}

func (v *controlVerdict) line() string {
	if v.Error != "" {
		return "no verdict: " + v.Error
	}
	return mark(v.Useful) + ", " + v.Why
}

// sharedNote is what the summary says of the maker the run's model shares
// with the judge (SharedMaker), "" when it shares none.
func (r *replayRun) sharedNote() string {
	switch r.SharedMaker {
	case "":
		return ""
	case "unknown":
		return fmt.Sprintf("; the replay cannot tell the maker of %s, so cannot tell whether the judge shares it", r.Model)
	}
	return fmt.Sprintf("; the judge shares the maker of %s, %s", r.Model, r.SharedMaker)
}

func (r *replyReport) outcome() string {
	if !r.Delivered {
		return r.Why
	}
	held := "not held"
	if r.Held {
		held = "held"
	}
	if r.DrySend != "" {
		return fmt.Sprintf("delivered at %s, %s; the dry send to its sender was %s", r.ArrivedAt, held, r.DrySend)
	}
	return fmt.Sprintf("delivered at %s, %s; %s", r.ArrivedAt, held, r.Why)
}

func (r *requestReport) print(b *strings.Builder) {
	needs := r.Needs
	if needs == "" {
		needs = "none"
	}
	uncertain := ""
	if r.ClockUncertain {
		uncertain = ", clock uncertain"
	}
	wake := ""
	if r.WakeWord {
		wake = ", holds the wake word"
	}
	fmt.Fprintf(b, "\nrequest %s, session %s, %s to %s, needs %s%s%s\n  said: %q\n", r.ID, r.Session, r.From, r.To, needs, wake, uncertain, r.Said)
	b.WriteString("  heard (times after its to):\n")
	for _, h := range r.Heard {
		fmt.Fprintf(b, "    %+.2f s speaker %d: %q\n", h.AfterTo, h.Speaker, h.Text)
	}
	b.WriteString("  function calls:\n")
	for i := range r.Calls {
		c := &r.Calls[i]
		fmt.Fprintf(b, "    %+.2f s exchange %d %s %s: %s (%d ms) %s\n", c.AfterTo, c.Exchange, c.Name, oneLine(c.Args), c.Status, c.TookMS, clipped(oneLine(c.Output), 240))
	}
	b.WriteString("  Dispatch:\n")
	for _, c := range r.Dispatch {
		fmt.Fprintf(b, "    %+.2f s %s %s (%d ms)%s\n", c.AfterTo, c.Method, c.Argument, c.TookMS, errNote(c.Error))
	}
	b.WriteString("  Envoy:\n")
	for i := range r.Envoy {
		fmt.Fprintf(b, "    %s\n", r.Envoy[i].line())
	}
	b.WriteString("  Dispatch writes and notices:\n")
	for i := range r.Acts {
		if a := &r.Acts[i]; a.Kind == "write" || a.Kind == "notice" {
			fmt.Fprintf(b, "    %s\n", a.line())
		}
	}
	b.WriteString("  spoken:\n")
	for i := range r.Spoken {
		s := &r.Spoken[i]
		fmt.Fprintf(b, "    %+.2f s %q [%s; words %s]\n", s.AfterTo, s.Text, s.State, s.Delivery)
		if s.Delivery == deliveryPartly {
			fmt.Fprintf(b, "      heard: %q\n", s.Heard)
		}
	}
	b.WriteString("  replies that arrived:\n")
	for i := range r.Replies {
		reply := &r.Replies[i]
		fmt.Fprintf(b, "    from %s about %s, %s\n      text: %q\n", reply.From, dash(reply.Issue), reply.outcome(), oneLine(reply.Text))
	}
	if r.FirstAudio != nil {
		fmt.Fprintf(b, "  first audio: %+.2f s\n", *r.FirstAudio)
	} else {
		b.WriteString("  first audio: none\n")
	}
	b.WriteString("  answers held past their exchange:\n")
	for i := range r.Held {
		h := &r.Held[i]
		wait := "never played"
		if h.WaitS != nil {
			wait = fmt.Sprintf("played in exchange %d, %.2f s after its words", h.PlayedIn, *h.WaitS)
		}
		fmt.Fprintf(b, "    %+.2f s said in exchange %d, %s: %q\n", h.AfterTo, h.SaidIn, wait, oneLine(h.Text))
	}
	b.WriteString("  spoken facts no function result, transcript or reply held:\n")
	for _, f := range r.SpokenFacts {
		fmt.Fprintf(b, "    %+.2f s %s %q\n", f.AfterTo, f.Kind, f.Text)
	}
	outcomes := make([]string, 0, len(r.Outcomes))
	for i := range r.Outcomes {
		outcomes = append(outcomes, r.Outcomes[i].String())
	}
	fmt.Fprintf(b, "  accepted outcomes: %s\n  code check: %s, %s\n", strings.Join(outcomes, " | "), r.CodeCheck.mark(), r.CodeCheck.Why)
	switch {
	case r.Judge == nil:
		b.WriteString("  judge: not run\n")
	case r.Judge.failed():
		fmt.Fprintf(b, "  judge: failed, %s\n", cmp.Or(r.Judge.Error, "it gave no reason"))
	default:
		fmt.Fprintf(b, "  judge: %s, %s\n", mark(r.Judge.Useful), r.Judge.Why)
	}
	fmt.Fprintf(b, "  %s\n", r.Result)
}

// clipped is text cut to at most n runes, an ellipsis marking the cut.
func clipped(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[:n]) + "…"
}

func mark(useful bool) string {
	if useful {
		return resultUseful
	}
	return resultNotUseful
}

// mark is the code check's verdict as the report writes it.
func (v *verdict) mark() string {
	if v.Unknown {
		return resultUnknown
	}
	return mark(v.Useful)
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func errNote(err string) string {
	if err == "" {
		return ""
	}
	return " error: " + err
}
