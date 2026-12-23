// Package meetingnotes holds what a meeting's notes must be (Check) and how
// a person reads them (Markdown): on the unit's page and API, in its Drive
// folder, and as the document on an issue someone asked to hold them
// (Document).
package meetingnotes

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// Document is the text of the document a meeting's notes are on an issue
// as: the notes as Markdown writes them, then the attribution every text
// Ghost Wispr writes to Dispatch ends with, naming requester ("" when no
// name was heard) and the meeting's day in zone, the office's time zone
// (storage.MeetingDay). It is the one renderer of that document, and the
// meeting runner (session.MeetingRunner) its one writer.
func Document(m *storage.Meeting, n *storage.Notes, requester string, zone *time.Location) string {
	return strings.TrimRight(Markdown(m, n, zone), "\n") + "\n\n" + dispatch.Attribution(requester, storage.MeetingDay(m.StartAt, zone)) + "\n"
}

// Withdrawal is the last version of the notes document on an issue whose
// notes someone withdrew (storage.RemoveNoteTarget), naming by ("" when no
// name was heard) and the meeting's day in zone. Dispatch keeps every
// version of a document and lets the unit delete none, so this version is
// how the issue stops showing the notes.
func Withdrawal(m *storage.Meeting, by string, zone *time.Location) string {
	if by == "" {
		by = "a person in the meeting"
	}
	return "These notes were withdrawn at the request of " + by + ", in the meeting of " + storage.MeetingDay(m.StartAt, zone) + ".\n"
}

// quoteRun is how many words in a row a notes text may share with the
// transcript before it counts as a quote: a run that long is someone's
// sentence, not a summary of it.
const quoteRun = 10

// quotationMarks are the marks that set off a quote; an apostrophe is not
// one, since it is in words ("don't", "Sami's").
const quotationMarks = "\"“”„‟«»‹›「」『』"

// Check reports why title and n are not a meeting's title and notes in R8's
// shape, or nil: a bottom line of 3 to 5 statements; each decision with one
// of storage.DecisionStatuses; every item and decision with text and a time
// (storage.ParseNotesTime); each attendee named, with how; each topic with
// a title and a body; and no quote anywhere, the title included, neither a
// quotation mark nor a run of quoteRun words of the transcript lines
// (MeetingText.Lines). The title is checked here, with the notes, because
// every document of the notes shows it as their heading. Its errors name
// the field that is wrong and never hold the notes' text: a log or a stored
// failure keeps them, and the text can hold the meeting's words.
func Check(title string, n *storage.Notes, lines []string) error {
	var problems []error
	type field struct{ name, text string }
	texts := []field{{"the title", title}}
	if len(n.BottomLine) < 3 || len(n.BottomLine) > 5 {
		problems = append(problems, fmt.Errorf("the bottom line has %d statements, not 3 to 5", len(n.BottomLine)))
	}
	for i, line := range n.BottomLine {
		name := fmt.Sprintf("bottom line statement %d", i+1)
		if strings.TrimSpace(line) == "" {
			problems = append(problems, errors.New(name+" is empty"))
		}
		texts = append(texts, field{name, line})
	}
	for i := range n.Attendees {
		a := &n.Attendees[i]
		name := fmt.Sprintf("attendee %d", i+1)
		if strings.TrimSpace(a.Name) == "" || (a.HowNamed != storage.NamedMentioned && a.HowNamed != storage.NamedInferred) {
			problems = append(problems, errors.New(name+" has no name, or no way it was named"))
		}
		texts = append(texts, field{name, a.Name})
	}
	timed := func(name, text, at string) {
		if strings.TrimSpace(text) == "" {
			problems = append(problems, errors.New(name+" has no text"))
		}
		if _, ok := storage.ParseNotesTime(at); !ok {
			problems = append(problems, errors.New(name+" has no time in the meeting as H:MM:SS"))
		}
		texts = append(texts, field{name, text}, field{name + "'s time", at})
	}
	for i := range n.Decisions {
		d := &n.Decisions[i]
		name := fmt.Sprintf("decision %d", i+1)
		timed(name, d.Text, d.Time)
		if !slices.Contains(storage.DecisionStatuses, d.Status) {
			problems = append(problems, errors.New(name+" has no status of the six: "+strings.Join(storage.DecisionStatuses, ", ")))
		}
	}
	for i := range n.ActionItems {
		a := &n.ActionItems[i]
		name := fmt.Sprintf("action item %d", i+1)
		timed(name, a.Text, a.Time)
		texts = append(texts, field{name + "'s owner", a.Owner}, field{name + "'s contact", a.Contact}, field{name + "'s date", a.Due})
	}
	for i := range n.OpenQuestions {
		q := &n.OpenQuestions[i]
		name := fmt.Sprintf("open question %d", i+1)
		timed(name, q.Text, q.Time)
		texts = append(texts, field{name + "'s owner", q.Owner})
	}
	for i := range n.Topics {
		t := &n.Topics[i]
		name := fmt.Sprintf("topic %d", i+1)
		if strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" {
			problems = append(problems, errors.New(name+" has no title or no body"))
		}
		texts = append(texts, field{name + "'s title", t.Title}, field{name, t.Body})
	}
	for i, key := range n.Issues {
		texts = append(texts, field{fmt.Sprintf("issue %d", i+1), key})
	}
	spoken := runsOf(lines)
	for _, f := range texts {
		switch {
		case strings.ContainsAny(f.text, quotationMarks):
			problems = append(problems, errors.New("the notes quote: a quotation mark in "+f.name))
		case sharedRun(f.text, spoken):
			problems = append(problems, fmt.Errorf("the notes quote: %s repeats %d or more words in a row of the transcript", f.name, quoteRun))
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

// sharedRun reports whether text has a run of quoteRun words that the
// transcript also has.
func sharedRun(text string, spoken map[string]bool) bool {
	w := words(text)
	for i := 0; i+quoteRun <= len(w); i++ {
		if spoken[strings.Join(w[i:i+quoteRun], " ")] {
			return true
		}
	}
	return false
}

// howNamed is how the notes write an attendee's HowNamed.
var howNamed = map[string]string{
	storage.NamedMentioned: "named in the meeting",
	storage.NamedInferred:  "name inferred",
}

// Markdown is meeting m's notes n as a person reads them: its title (for a
// meeting with none, its day in zone, the office's time zone), when it was
// and the issues it is about, then its attendees, bottom line, decisions,
// action items, open questions and a section for each topic. With no notes
// (n nil: not made yet, or emptied by a deletion, a merge or a later
// refinement) it says so.
func Markdown(m *storage.Meeting, n *storage.Notes, zone *time.Location) string {
	var b strings.Builder
	title := m.Title
	if title == "" {
		title = "Meeting of " + storage.MeetingDay(m.StartAt, zone)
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
		b.WriteString("\nThese notes are not made yet, or a merge, a later refinement or a deletion emptied them; the next version replaces this.\n")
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
		switch {
		case owner != "" && a.Contact != "":
			owner += " (outside Theorem; contact: " + a.Contact + ")"
		case a.Contact != "":
			owner = "No owner yet (contact: " + a.Contact + ")"
		case owner == "":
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
