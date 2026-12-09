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
	fmt.Fprintf(&b, "tail: %s\njudge: %s\nEnvoy: %s\nunmeasured: %s\nacts: %s\n", h.Tail, h.Judge, h.Envoy, h.Unmeasured, h.Acts)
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
	fmt.Fprintf(b, "\nsummary: %d of %d requests useful; %d of %d with no needs useful; judgment: %s%s\n",
		r.Summary.Useful, r.Summary.Requests, r.Summary.UsefulNoNeeds, r.Summary.NoNeeds, r.Summary.Judgment, r.sharedNote())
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
	fmt.Fprintf(b, "\nrequest %s, session %s, %s to %s, needs %s%s\n  said: %q\n", r.ID, r.Session, r.From, r.To, needs, uncertain, r.Said)
	b.WriteString("  heard (times after its to):\n")
	for _, h := range r.Heard {
		fmt.Fprintf(b, "    %+.2f s speaker %d: %q\n", h.AfterTo, h.Speaker, h.Text)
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
	for _, s := range r.Spoken {
		fmt.Fprintf(b, "    %+.2f s %q [%s]\n", s.AfterTo, s.Text, s.State)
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
	outcomes := make([]string, 0, len(r.Outcomes))
	for i := range r.Outcomes {
		outcomes = append(outcomes, r.Outcomes[i].String())
	}
	fmt.Fprintf(b, "  accepted outcomes: %s\n  code check: %s, %s\n", strings.Join(outcomes, " | "), mark(r.CodeCheck.Useful), r.CodeCheck.Why)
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

func mark(useful bool) string {
	if useful {
		return resultUseful
	}
	return resultNotUseful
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
