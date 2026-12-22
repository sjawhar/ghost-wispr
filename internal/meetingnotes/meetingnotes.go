// Package meetingnotes holds what a meeting's notes must be (Check) and how
// a person reads them (Markdown): on the unit's page and API, in its Drive
// folder, and as the document on an issue someone asked to hold them.
package meetingnotes

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// quoteRun is how many words in a row a notes text may share with the
// transcript before it counts as a quote: a run that long is someone's
// sentence, not a summary of it.
const quoteRun = 10

// quotationMarks are the marks that set off a quote; an apostrophe is not
// one, since it is in words ("don't", "Sami's").
const quotationMarks = "\"“”„‟«»‹›「」『』"

// Check reports why n is not notes in R8's shape, or nil: a bottom line of
// 3 to 5 statements; each decision with one of storage.DecisionStatuses;
// every item and decision with text and a time (storage.ParseNotesTime);
// each attendee named, with how; each topic with a title and a body; and no
// quote anywhere, neither a quotation mark nor a run of quoteRun words of
// the transcript lines (MeetingText.Lines).
func Check(n *storage.Notes, lines []string) error {
	var problems []error
	if len(n.BottomLine) < 3 || len(n.BottomLine) > 5 {
		problems = append(problems, fmt.Errorf("the bottom line has %d statements, not 3 to 5", len(n.BottomLine)))
	}
	texts := slices.Clone(n.BottomLine)
	for i, line := range n.BottomLine {
		if strings.TrimSpace(line) == "" {
			problems = append(problems, fmt.Errorf("bottom line statement %d is empty", i+1))
		}
	}
	for i := range n.Attendees {
		a := &n.Attendees[i]
		if strings.TrimSpace(a.Name) == "" || (a.HowNamed != storage.NamedMentioned && a.HowNamed != storage.NamedInferred) {
			problems = append(problems, fmt.Errorf("attendee %d has no name, or no way it was named", i+1))
		}
		texts = append(texts, a.Name)
	}
	timed := func(what string, i int, text, at string) {
		if strings.TrimSpace(text) == "" {
			problems = append(problems, fmt.Errorf("%s %d has no text", what, i+1))
		}
		if _, ok := storage.ParseNotesTime(at); !ok {
			problems = append(problems, fmt.Errorf("%s %d has no time in the meeting (H:MM:SS), but %q", what, i+1, at))
		}
		texts = append(texts, text)
	}
	for i := range n.Decisions {
		d := &n.Decisions[i]
		timed("decision", i, d.Text, d.Time)
		if !slices.Contains(storage.DecisionStatuses, d.Status) {
			problems = append(problems, fmt.Errorf("decision %d has the status %q, not one of %s", i+1, d.Status, strings.Join(storage.DecisionStatuses, ", ")))
		}
	}
	for i := range n.ActionItems {
		a := &n.ActionItems[i]
		timed("action item", i, a.Text, a.Time)
		texts = append(texts, a.Owner, a.Due)
	}
	for i := range n.OpenQuestions {
		q := &n.OpenQuestions[i]
		timed("open question", i, q.Text, q.Time)
		texts = append(texts, q.Owner)
	}
	for i := range n.Topics {
		t := &n.Topics[i]
		if strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" {
			problems = append(problems, fmt.Errorf("topic %d has no title or no body", i+1))
		}
		texts = append(texts, t.Title, t.Body)
	}
	spoken := runsOf(lines)
	for _, text := range texts {
		if strings.ContainsAny(text, quotationMarks) {
			problems = append(problems, fmt.Errorf("the notes quote: a quotation mark in %q", text))
			continue
		}
		if run := sharedRun(text, spoken); run != "" {
			problems = append(problems, fmt.Errorf("the notes quote the transcript: %q", run))
		}
	}
	return errors.Join(problems...)
}

// words is text's words in lower case, without punctuation.
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	})
}

// runsOf is every run of quoteRun words in a row in the transcript lines,
// each line read after its time and label ("[0:01:02] Speaker 1: ").
func runsOf(lines []string) map[string]bool {
	runs := map[string]bool{}
	for _, line := range lines {
		if _, rest, ok := strings.Cut(line, "] "); ok {
			line = rest
		}
		if _, rest, ok := strings.Cut(line, ": "); ok {
			line = rest
		}
		w := words(line)
		for i := 0; i+quoteRun <= len(w); i++ {
			runs[strings.Join(w[i:i+quoteRun], " ")] = true
		}
	}
	return runs
}

// sharedRun is the first run of quoteRun words of text that the transcript
// also has, "" when it has none.
func sharedRun(text string, spoken map[string]bool) string {
	w := words(text)
	for i := 0; i+quoteRun <= len(w); i++ {
		if run := strings.Join(w[i:i+quoteRun], " "); spoken[run] {
			return run
		}
	}
	return ""
}

// howNamed is how the notes write an attendee's HowNamed.
var howNamed = map[string]string{
	storage.NamedMentioned: "named in the meeting",
	storage.NamedInferred:  "name inferred",
}

// Markdown is meeting m's notes n as a person reads them: its title, when
// it was and the issues it is about, then its attendees, bottom line,
// decisions, action items, open questions and a section for each topic.
// With no notes (n nil: not made yet, or emptied by a deletion) it says so.
func Markdown(m *storage.Meeting, n *storage.Notes) string {
	var b strings.Builder
	title := m.Title
	if title == "" {
		title = "Meeting of " + m.StartAt.UTC().Format("2006-01-02")
	}
	b.WriteString("# " + title + "\n\n")
	when := m.StartAt.UTC().Format("2006-01-02 15:04")
	if m.EndAt != nil {
		when += " to " + m.EndAt.UTC().Format("15:04")
	}
	b.WriteString(when + " UTC")
	if n != nil && len(n.Issues) > 0 {
		b.WriteString(". Issues: " + strings.Join(n.Issues, ", "))
	}
	b.WriteString(".\n")
	if n == nil {
		b.WriteString("\nThese notes are not made yet, or a deletion emptied them; the next version replaces this.\n")
		return b.String()
	}
	section := func(heading string, lines []string) {
		if len(lines) == 0 {
			return
		}
		b.WriteString("\n## " + heading + "\n\n")
		for _, line := range lines {
			b.WriteString("- " + line + "\n")
		}
	}
	var lines []string
	for _, a := range n.Attendees {
		lines = append(lines, a.Name+" ("+howNamed[a.HowNamed]+")")
	}
	section("Attendees", lines)
	section("Bottom line", n.BottomLine)
	lines = nil
	for _, d := range n.Decisions {
		lines = append(lines, "**"+capitalized(d.Status)+"** ("+d.Time+"): "+d.Text)
	}
	section("Decisions", lines)
	lines = nil
	for _, a := range n.ActionItems {
		owner := a.Owner
		if owner == "" {
			owner = "No owner yet"
		}
		line := owner + ": " + a.Text
		if a.Due != "" {
			line += ", by " + a.Due
		}
		line += " (" + a.Time + ")"
		switch {
		case a.FiledKey != "":
			line += ". Filed as " + a.FiledKey + "."
		case a.Settled:
			line += ". Owner said yes."
		}
		lines = append(lines, line)
	}
	section("Action items", lines)
	lines = nil
	for _, q := range n.OpenQuestions {
		line := q.Text + " (" + q.Time + ")"
		if q.Owner != "" {
			line += ". " + q.Owner + " finds out."
		}
		lines = append(lines, line)
	}
	section("Open questions", lines)
	for _, t := range n.Topics {
		b.WriteString("\n## " + t.Title + "\n\n" + strings.TrimSpace(t.Body) + "\n")
	}
	return b.String()
}

func capitalized(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}
