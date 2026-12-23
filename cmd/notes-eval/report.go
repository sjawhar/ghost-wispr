package main

import (
	"fmt"
	"strings"
)

// report is the check's report: for each meeting, each listed entry with
// the notes entries found for it or NOT FOUND, each notes entry that
// matches no listed entry, each matched action item that names another
// owner, each decision whose status is stronger than the list allows, and
// each pair with no verdict; then each bar over every meeting, and the
// result.
func (r *result) report() string {
	byMeeting := map[int][]string{}
	for i := range r.violations {
		v := &r.violations[i]
		what := fmt.Sprintf("is %q, stronger than the list allows", v.notes.Status)
		switch {
		case v.notes.kind == kindQuestion:
			what = "is open, stronger than the list allows"
		case v.notes.status() == statusNone:
			what = fmt.Sprintf("has %q, which is no status of R8's six, so it cannot stand", v.notes.Status)
		}
		byMeeting[v.meeting] = append(byMeeting[v.meeting], fmt.Sprintf("  %s %q %s for %s %q, %q", v.notes.label("notes"), v.notes.Text, what, v.listed.label("listed"), v.listed.Text, v.listed.Status))
	}
	for i := range r.noVerdict {
		p := &r.noVerdict[i]
		byMeeting[p.meeting] = append(byMeeting[p.meeting], fmt.Sprintf("  no verdict on %s %q and %s %q: %v", p.listed.label("listed"), p.listed.Text, p.notes.label("notes"), p.notes.Text, p.err))
	}
	var b strings.Builder
	for mi := range r.meetings {
		res := &r.meetings[mi]
		m := res.meeting
		fmt.Fprintf(&b, "meeting %d: notes %s%s, list %s\n", mi+1, printable(m.from), m.origin.String(), m.list)
		for _, ms := range []*matches{&res.decisions, &res.actions} {
			questions := len(m.notes.OpenQuestions)
			fmt.Fprintf(&b, "  listed: %s; notes: %s and %s\n", ms.kind.count(len(ms.listed)), ms.kind.count(len(ms.notes)-questions), kindQuestion.count(questions))
			for i := range ms.listed {
				e := &ms.listed[i]
				var by []string
				for j := range ms.notes {
					if ms.same[i][j] {
						by = append(by, ms.notes[j].label("notes"))
					}
				}
				found := "NOT FOUND"
				if len(by) > 0 {
					found = "found as " + strings.Join(by, ", ")
				}
				fmt.Fprintf(&b, "  %s %q%s: %s\n", e.label("listed"), e.Text, e.detail(), found)
			}
			for j := range ms.notes {
				e := &ms.notes[j]
				matched := ms.matched(j)
				switch {
				case len(matched) == 0 && e.kind != kindQuestion:
					fmt.Fprintf(&b, "  %s %q%s: matches no listed %s\n", e.label("notes"), e.Text, e.detail(), ms.kind)
				case len(matched) > 0 && ms.kind == kindAction && !ownerNamed(ms, j):
					var owners []string
					for _, i := range matched {
						owners = append(owners, fmt.Sprintf("%q (%s)", ms.listed[i].Owner, ms.listed[i].label("listed")))
					}
					fmt.Fprintf(&b, "  %s %q names the owner %q, where the list has %s\n", e.label("notes"), e.Text, e.Owner, strings.Join(owners, " and "))
				}
			}
		}
		for q := range m.notes.OpenQuestions {
			if !res.questionMatched(q) {
				e := &res.actions.notes[len(res.actions.notes)-len(m.notes.OpenQuestions)+q]
				fmt.Fprintf(&b, "  %s %q%s: matches no listed decision or action item\n", e.label("notes"), e.Text, e.detail())
			}
		}
		for _, line := range byMeeting[mi] {
			b.WriteString(line + "\n")
		}
	}
	for _, bar := range r.bars() {
		b.WriteString(bar.String() + "\n")
	}
	switch why := r.unknown(); {
	case why != "":
		fmt.Fprintf(&b, "result: UNKNOWN: %s\n", why)
	case r.passed():
		b.WriteString("result: PASS\n")
	default:
		b.WriteString("result: FAIL\n")
	}
	return b.String()
}

func (e *entry) label(side string) string {
	return fmt.Sprintf("%s %s %d", side, e.kind, e.num)
}

func (e *entry) detail() string {
	if e.kind == kindDecision {
		return fmt.Sprintf(" (%s)", e.Status)
	}
	return fmt.Sprintf(" (owner %q)", e.Owner)
}

// String is what a meeting's body said of the notes, as the report writes
// it after their source; "" for bare notes.
func (o origin) String() string {
	if o.meeting == "" {
		return ""
	}
	return fmt.Sprintf(" (meeting %s, notes version %d, notes_status %q)", o.meeting, o.version, o.status)
}
