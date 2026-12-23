package meetingnotes

import (
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

var transcript = []string{
	"[0:00:05] Speaker 0: We should try the canary rollout plan on billing and see whether it holds this week.",
	"[0:10:00] Speaker 1: Aditya, you take the load test report, plan by tomorrow?",
}

const goodTitle = "Billing rollout planning"

func goodNotes() *storage.Notes {
	return &storage.Notes{
		Attendees:     []storage.NotesAttendee{{Name: "Aditya", HowNamed: storage.NamedMentioned}},
		BottomLine:    []string{"The team will try the canary-rollout plan on billing.", "Aditya plans the load-test report.", "Pager rotas need names."},
		Decisions:     []storage.NotesDecision{{Text: "Try the canary-rollout plan on billing and watch whether it holds", Status: storage.DecisionAgreedDirection, Time: "0:00:05"}},
		ActionItems:   []storage.NotesActionItem{{ItemID: 3, Text: "Plan for the load-test report", Owner: "Aditya", Due: "2026-11-20", Time: "0:10:00", Settled: true}},
		OpenQuestions: []storage.NotesQuestion{{Text: "Does a vendor contract allow weekend deploys?", Owner: "Aditya", Time: "0:20:00"}},
		Topics:        []storage.NotesTopic{{Title: "Canary rollout", Body: "The plan sends traffic slowly toward the new build."}},
		Issues:        []string{"LINUX-2718"},
	}
}

// TestCheckTakesNotesInTheirShape fails if Check refuses a title and notes
// in R8's shape that quote nobody.
func TestCheckTakesNotesInTheirShape(t *testing.T) {
	if err := Check(goodTitle, goodNotes(), transcript); err != nil {
		t.Fatalf("Check of good notes: %v", err)
	}
}

// TestCheckRefusesNotesOutOfShape fails if Check takes notes that quote
// someone (a quoted sentence, the c-notes check's planted control, or a
// sentence of the transcript), or that break R8's shape, or if its error
// repeats the notes' words, which a log or a stored failure would keep.
func TestCheckRefusesNotesOutOfShape(t *testing.T) {
	for name, change := range map[string]func(n *storage.Notes){
		"a planted quoted sentence": func(n *storage.Notes) {
			n.BottomLine[1] = `Sami said "we ship it on Friday".`
		},
		"curly quotes in a topic": func(n *storage.Notes) { n.Topics[0].Body = "He called it “the loop”." },
		"a transcript sentence without marks": func(n *storage.Notes) {
			n.Decisions[0].Text = "We should try the canary rollout plan on billing and see whether it holds"
		},
		"two bottom line statements": func(n *storage.Notes) { n.BottomLine = n.BottomLine[:2] },
		"six bottom line statements": func(n *storage.Notes) {
			n.BottomLine = append(n.BottomLine, "d", "e", "f")
		},
		"an unknown status":          func(n *storage.Notes) { n.Decisions[0].Status = "agreed on Friday" },
		"no time":                    func(n *storage.Notes) { n.ActionItems[0].Time = "" },
		"a time in another form":     func(n *storage.Notes) { n.OpenQuestions[0].Time = "Friday at 23:15" },
		"an attendee with no how":    func(n *storage.Notes) { n.Attendees[0].HowNamed = "" },
		"a topic with no body":       func(n *storage.Notes) { n.Topics[0].Body = " " },
		"an item with no text":       func(n *storage.Notes) { n.ActionItems[0].Text = "" },
		"a quote in an owner field":  func(n *storage.Notes) { n.ActionItems[0].Owner = `"Aditya"` },
		"a quote in a contact field": func(n *storage.Notes) { n.ActionItems[0].Contact = `"Aditya"` },
		"a transcript run in a contact field": func(n *storage.Notes) {
			n.ActionItems[0].Contact = "We should try the canary rollout plan on billing and see whether it holds"
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := goodNotes()
			change(n)
			err := Check(goodTitle, n, transcript)
			if err == nil {
				t.Fatalf("Check took notes with %s", name)
			}
			for _, word := range []string{"Friday", "loop", "holds", "Aditya"} {
				if strings.Contains(err.Error(), word) {
					t.Fatalf("Check's error repeats the notes' word %q: %v", word, err)
				}
			}
		})
	}
}

// TestCheckRefusesATitleThatQuotes fails if Check takes a title that
// quotes someone (a quotation mark, or a run of the transcript's words),
// or if its error does not name the title or repeats the title's words.
func TestCheckRefusesATitleThatQuotes(t *testing.T) {
	for name, title := range map[string]string{
		"a quotation mark": `Sami said "we ship it on Friday"`,
		"a transcript run": "We should try the canary rollout plan on billing and see",
	} {
		t.Run(name, func(t *testing.T) {
			err := Check(title, goodNotes(), transcript)
			if err == nil {
				t.Fatalf("Check took a title with %s", name)
			}
			if !strings.Contains(err.Error(), "the title") {
				t.Errorf("Check's error does not name the title: %v", err)
			}
			for _, word := range []string{"Friday", "ship", "canary", "billing"} {
				if strings.Contains(err.Error(), word) {
					t.Fatalf("Check's error repeats the title's word %q: %v", word, err)
				}
			}
		})
	}
}

// officeEvening is the office's time zone and a meeting's start at 21:00
// there on 2026-12-20, which is 2026-12-21 in UTC.
func officeEvening(t *testing.T) (*time.Location, time.Time) {
	t.Helper()
	office, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	return office, time.Date(2026, 12, 20, 21, 0, 0, 0, office).UTC()
}

// TestMarkdown fails if the notes a person reads lose a section, put them
// out of R8's order, or do not show a status, an owner, a date, a time or
// a filed key; if notes not made yet read as notes; or if an untitled
// meeting at 21:00 in the office is titled with the next UTC day.
func TestMarkdown(t *testing.T) {
	office, evening := officeEvening(t)
	end := time.Date(2026, 11, 20, 0, 20, 0, 0, time.UTC)
	m := &storage.Meeting{Title: "billing planning", StartAt: time.Date(2026, 11, 19, 23, 10, 0, 0, time.UTC), EndAt: &end}
	n := goodNotes()
	n.ActionItems = append(n.ActionItems, storage.NotesActionItem{Text: "Ask for a second pager name", Time: "0:30:00", FiledKey: "LINUX-2720"})
	got := Markdown(m, n, office)
	order := []string{
		"# billing planning", "2026-11-19 23:10 to 00:20 UTC. Issues: LINUX-2718.",
		"## Attendees", "- Aditya (named in the meeting)",
		"## Bottom line", "- The team will try the canary-rollout plan on billing.",
		"## Decisions", "- **Agreed direction** (0:00:05): Try the canary-rollout plan",
		"## Action items", "- Aditya: Plan for the load-test report, by 2026-11-20 (0:10:00). Owner said yes.",
		"- No owner yet: Ask for a second pager name (0:30:00). Filed as LINUX-2720.",
		"## Open questions", "- Does a vendor contract allow weekend deploys? (0:20:00). Aditya finds out.",
		"## Canary rollout", "The plan sends traffic slowly",
	}
	at := 0
	for _, want := range order {
		i := strings.Index(got[at:], want)
		if i < 0 {
			t.Fatalf("Markdown lacks %q after byte %d:\n%s", want, at, got)
		}
		at += i + len(want)
	}
	empty := Markdown(&storage.Meeting{StartAt: m.StartAt}, nil, office)
	if !strings.HasPrefix(empty, "# Meeting of 2026-11-19\n") || strings.Contains(empty, "## ") || !strings.Contains(empty, "not made yet") {
		t.Fatalf("Markdown with no notes:\n%s", empty)
	}
	if late := Markdown(&storage.Meeting{StartAt: evening}, nil, office); !strings.HasPrefix(late, "# Meeting of 2026-12-20\n") {
		t.Fatalf("Markdown of an untitled meeting at 21:00 in the office:\n%s", late)
	}
}

// TestMarkdownShowsAnOutsideOwnersContact fails if an action item's line
// does not name, with its owner outside Theorem, the Theorem person who
// deals with them; if it calls an item nobody took an outside owner's; or
// if an item with no contact names one.
func TestMarkdownShowsAnOutsideOwnersContact(t *testing.T) {
	m := &storage.Meeting{Title: "vendor order", StartAt: time.Date(2027, 1, 4, 15, 0, 0, 0, time.UTC)}
	n := goodNotes()
	n.ActionItems = append(n.ActionItems,
		storage.NotesActionItem{Text: "Send the signed order form", Owner: "Dana", Contact: "Priya", Due: "2027-01-08", Time: "0:12:00"},
		storage.NotesActionItem{Text: "Confirm the delivery window", Contact: "Omar", Time: "0:14:00"})
	got := Markdown(m, n, time.UTC)
	ownerOf := func(text string) string {
		t.Helper()
		for line := range strings.SplitSeq(got, "\n") {
			if owner, _, ok := strings.Cut(line, ": "+text); ok {
				return owner
			}
		}
		t.Fatalf("Markdown has no line for %q:\n%s", text, got)
		return ""
	}
	if owner := ownerOf("Send the signed order form"); !strings.Contains(owner, "Dana") || !strings.Contains(owner, "Priya") || !strings.Contains(owner, "outside Theorem") {
		t.Errorf("the outside promise's owner reads %q, want Dana, outside Theorem, with contact Priya", owner)
	}
	if owner := ownerOf("Confirm the delivery window"); !strings.Contains(owner, "No owner yet") || !strings.Contains(owner, "Omar") || strings.Contains(owner, "outside Theorem") {
		t.Errorf("the item nobody took reads %q, want no owner yet, with contact Omar and no outside owner", owner)
	}
	if owner := ownerOf("Plan for the load-test report"); owner != "- Aditya" {
		t.Errorf("the item with no contact reads %q, want its owner alone", owner)
	}
}

// TestDocument fails if the document on an issue is not the notes as
// Markdown writes them followed by the attribution naming its requester
// and the meeting's day in the office, or names nobody when no name was
// heard.
func TestDocument(t *testing.T) {
	office, evening := officeEvening(t)
	m := &storage.Meeting{Title: "billing planning", StartAt: time.Date(2026, 11, 19, 23, 10, 0, 0, time.UTC)}
	n := goodNotes()
	got := Document(m, n, "Jason", office)
	notes := strings.TrimRight(Markdown(m, n, office), "\n")
	if !strings.HasPrefix(got, notes+"\n\n") || !strings.HasSuffix(strings.TrimSpace(got), "at the request of Jason, in the meeting of 2026-11-19") {
		t.Fatalf("Document:\n%s", got)
	}
	if anonymous := Document(m, n, "", office); !strings.Contains(anonymous, "at the request of a person in the meeting,") {
		t.Fatalf("Document with no requester:\n%s", anonymous)
	}
	if late := Document(&storage.Meeting{StartAt: evening}, n, "Jason", office); !strings.HasSuffix(strings.TrimSpace(late), "in the meeting of 2026-12-20") {
		t.Fatalf("Document of a meeting at 21:00 in the office:\n%s", late)
	}
}

// TestWithdrawal fails if the last version of a withdrawn notes document
// holds anything of the notes, or does not name who withdrew them and the
// meeting's day in the office, or names nobody when no name was heard.
func TestWithdrawal(t *testing.T) {
	office, evening := officeEvening(t)
	m := &storage.Meeting{Title: "billing planning", StartAt: time.Date(2026, 11, 19, 23, 10, 0, 0, time.UTC)}
	got := Withdrawal(m, "Ben", office)
	if got != "These notes were withdrawn at the request of Ben, in the meeting of 2026-11-19.\n" {
		t.Fatalf("Withdrawal = %q", got)
	}
	if strings.Contains(got, m.Title) {
		t.Fatalf("Withdrawal names the meeting's title: %q", got)
	}
	if anonymous := Withdrawal(m, "", office); !strings.Contains(anonymous, "at the request of a person in the meeting,") {
		t.Fatalf("Withdrawal with no name = %q", anonymous)
	}
	if late := Withdrawal(&storage.Meeting{StartAt: evening}, "Ben", office); late != "These notes were withdrawn at the request of Ben, in the meeting of 2026-12-20.\n" {
		t.Fatalf("Withdrawal of a meeting at 21:00 in the office = %q", late)
	}
}
