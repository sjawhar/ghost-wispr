package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// notice is what Notice gives in g's meeting now.
func (g *filedRig) notice(replied bool) Notice {
	n, _ := g.set.Notice("meeting-1", g.m.exchange, g.m.talk(0), replied)
	return n
}

// fileGate has the room ask for the gate's issue in GARDEN, and files it.
func (g *filedRig) fileGate(t *testing.T) Result {
	t.Helper()
	g.m.room("Wispr, the gate sticks. Please file it in garden.")
	r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate sticks"))
	if r.Status != StatusOK {
		t.Fatalf("the filing: %+v; want it filed", r)
	}
	return r
}

// TestAFilingWhoseKeyTheVoiceDidNotSayIsOwed fails if Notice does not give
// an issue filed when no words of the voice since its result hold the issue's
// key, as a word or as the project's word and its number, or gives it when
// they do. Words of the voice before the result, "Done.", and the project's
// key alone, as in a question about another issue there, do not say it. A
// reply of the voice does not change it.
func TestAFilingWhoseKeyTheVoiceDidNotSayIsOwed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before string // the voice's words before the call
		after  func(m *meeting)
		owed   bool
	}{
		{"the voice said nothing", "", func(*meeting) {}, true},
		{"the voice said Done.", "", func(m *meeting) { m.wispr("Done.") }, true},
		{"the room spoke after it", "", func(m *meeting) { m.room("Thanks.") }, true},
		{"the voice named the project before the result only", "I'll put it in GARDEN.", func(*meeting) {}, true},
		{"the voice said the issue's key", "", func(m *meeting) { m.wispr("Filed as GARDEN-1.") }, false},
		{"the voice said the key in words", "", func(m *meeting) { m.wispr("That's garden 1.") }, false},
		{"the voice's transcript spelled the number", "", func(m *meeting) { m.wispr("Filed as garden one.") }, false},
		{"the voice's transcript spelled the number after a hyphen", "", func(m *meeting) { m.wispr("Filed as Garden-one.") }, false},
		{"the voice said the dash too", "", func(m *meeting) { m.wispr("Filed as GARDEN dash one.") }, false},
		{"the voice's transcript spelled another issue's number", "", func(m *meeting) { m.wispr("Filed as garden twenty-one.") }, true},
		{"the voice named the project", "", func(m *meeting) { m.wispr("It's in the garden project.") }, true},
		{"the voice asked about another issue there", "", func(m *meeting) { m.wispr("Do you mean the GARDEN project?") }, true},
		{"the voice said another issue's key", "", func(m *meeting) { m.wispr("Filed as GARDEN-12.") }, true},
		{"the voice spoke before the result, then said the key", "One moment.", func(m *meeting) { m.wispr("Filed as GARDEN-1.") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFiledRig(yesToAll, standsToAll)
			g.m.room("Wispr, the gate sticks. Please file it in garden.")
			if tc.before != "" {
				g.m.wispr(tc.before)
			}
			if r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate sticks")); r.Status != StatusOK {
				t.Fatalf("the filing: %+v; want it filed", r)
			}
			tc.after(g.m)
			var want []string
			if tc.owed {
				want = []string{"GARDEN-1"}
			}
			for _, replied := range []bool{false, true} {
				if n := g.notice(replied); !slices.Equal(n.Filed, want) || n.Key != "" {
					t.Errorf("replied %v: %+v; want filed %q and no key", replied, n, want)
				}
			}
		})
	}
}

// TestTheNumberThatWordsBeginWith fails if spokenNumber does not read an
// issue's number as GPT-Live's transcript can spell it: as a count, or in
// groups, with words after it that are none of it.
func TestTheNumberThatWordsBeginWith(t *testing.T) {
	for said, want := range map[string]string{
		"12 is filed":                       "12",
		"one":                               "1",
		"twenty":                            "20",
		"twenty one is filed":               "21",
		"one hundred":                       "100",
		"three hundred and five":            "305",
		"three oh five":                     "305",
		"three fifty six":                   "356",
		"twelve hundred":                    "1200",
		"two thousand":                      "2000",
		"ten twenty seven":                  "1027",
		"one oh two seven":                  "1027",
		"one zero two seven":                "1027",
		"one thousand twenty seven":         "1027",
		"one thousand and twenty seven":     "1027",
		"two thousand three hundred eleven": "2311",
		"one and the gate":                  "1",
		"project one":                       "",
		"":                                  "",
	} {
		if got := spokenNumber(strings.Fields(said)); got != want {
			t.Errorf("%q: %q; want %q", said, got, want)
		}
	}
}

// TestOnlyTheIssuesOwnNumberSaysItsKey fails if words that say the issue's
// key do not count as saying it, whatever follows them, or if a number that
// belongs to other words after the project's counts as the issue's.
func TestOnlyTheIssuesOwnNumberSaysItsKey(t *testing.T) {
	for _, tc := range []struct {
		key, words string
		said       bool
	}{
		{"GARDEN-1", "Filed as garden one. One more thing: the lamp?", true},
		{"GARDEN-1", "Filed as garden one. Oh, and the lamp?", true},
		{"GARDEN-3", "Filed as GARDEN three, two minutes ago.", true},
		{"GARDEN-1", "Filed as **GARDEN-1**.", true},
		{"GARDEN-1", "It is at dispatch://GARDEN-1", true},
		{"GARDEN-10431", "Filed as GARDEN 10,431.", true},
		{"GARDEN-10431", "Filed as garden ten thousand four hundred thirty-one.", true},
		{"GARDEN-10431", "Filed as garden ten four thirty-one.", true},
		{"GARDEN-1", "I filed it in GARDEN. One more question: who owns it?", false},
		{"GARDEN-2", "Both are in GARDEN, two issues.", false},
		{"GARDEN-2", "It is in garden — two people asked for it.", false},
		{"GARDEN-1", "It went to garden; one moment.", false},
		{"GARDEN-1", "It is in garden\none moment", false},
	} {
		if got := voiceSaidKey(Talk{Lines: []Line{{Seq: 2, Speaker: SpeakerWispr, Words: tc.words}}}, &filedRoom{key: tc.key, seq: 1}); got != tc.said {
			t.Errorf("%s in %q: said %v; want %v", tc.key, tc.words, got, tc.said)
		}
	}
}

// TestAFilingIsOwedUntilItIsSaid fails if a filing that Notice gave is not
// given again until the loop said it (Said), or is given after it.
func TestAFilingIsOwedUntilItIsSaid(t *testing.T) {
	g := newFiledRig(yesToAll, standsToAll)
	g.fileGate(t)
	n := g.notice(false)
	if again := g.notice(false); !slices.Equal(again.Filed, []string{"GARDEN-1"}) {
		t.Fatalf("asked again before it was said: %+v; want GARDEN-1", again)
	}
	g.set.Said("meeting-1", n)
	if after := g.notice(false); len(after.Filed) != 0 {
		t.Fatalf("after the loop said it: %+v; want nothing", after)
	}
}

// TestAFilingIsOwedInItsExchangeAndTheNext fails if Notice gives a filing
// two exchanges after its result, after a delete of the meeting's words, or
// at the end of an exchange before the result's, or does not give it in the
// next exchange, or later in its own. An issue filed already files nothing
// more and is owed once.
func TestAFilingIsOwedInItsExchangeAndTheNext(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(g *filedRig)
		want  []string
	}{
		{"the next exchange", func(g *filedRig) { g.m.next(); g.m.room("And the lamp?") }, []string{"GARDEN-1"}},
		{"two exchanges later", func(g *filedRig) { g.m.next(); g.m.next(); g.m.room("And the lamp?") }, nil},
		{"a delete", func(g *filedRig) { g.m.erase() }, nil},
		{"the same issue asked again", func(g *filedRig) {
			g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The gate sticks"))
		}, []string{"GARDEN-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFiledRig(yesToAll, standsToAll)
			g.fileGate(t)
			tc.after(g)
			if n := g.notice(false); !slices.Equal(n.Filed, tc.want) {
				t.Errorf("%+v; want filed %q", n, tc.want)
			}
		})
	}
	t.Run("an earlier exchange's end", func(t *testing.T) {
		g := newFiledRig(yesToAll, standsToAll)
		g.m.next()
		g.fileGate(t)
		if n, ok := g.set.Notice("meeting-1", g.m.exchange-1, g.m.talk(0), false); ok || len(n.Filed) != 0 {
			t.Fatalf("at the end of the exchange before the result's: %+v; want nothing", n)
		}
		if n := g.notice(false); !slices.Equal(n.Filed, []string{"GARDEN-1"}) {
			t.Fatalf("at the end of the result's exchange: %+v; want GARDEN-1", n)
		}
	})
}

// TestTwoFilingsAreOwedInTheirOrder fails if Notice does not give both
// issues filed in an exchange, in order, or still gives the one whose key the
// voice said.
func TestTwoFilingsAreOwedInTheirOrder(t *testing.T) {
	g := newFiledRig(yesToAll, standsToAll)
	g.fileGate(t)
	g.m.room("And the docs have a typo, file that in docs.")
	if r := g.set.Run(context.Background(), g.m.call("call-2", "DOCS", "The docs have a typo")); r.Status != StatusOK {
		t.Fatalf("the second filing: %+v; want it filed", r)
	}
	if n := g.notice(false); !slices.Equal(n.Filed, []string{"GARDEN-1", "DOCS-2"}) || n.Words() != "Filed as GARDEN-1 and DOCS-2." {
		t.Fatalf("%+v (%q); want both, in order", n, n.Words())
	}
	g.m.wispr("Filed as GARDEN-1.")
	if n := g.notice(false); !slices.Equal(n.Filed, []string{"DOCS-2"}) {
		t.Fatalf("after the voice said GARDEN-1: %+v; want DOCS-2", n)
	}
}

// TestSayingDropsWhatTheVoiceSaidMeanwhile fails if Saying, just before the
// loop speaks, still gives a filing whose key the voice said after Notice
// gave it, or after a delete, or gives one that Notice did not, or drops the
// key of the notice.
func TestSayingDropsWhatTheVoiceSaidMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(t *testing.T, g *filedRig)
		want  []string
	}{
		{"control: nothing came", func(*testing.T, *filedRig) {}, []string{"GARDEN-1"}},
		{"the voice said the key", func(_ *testing.T, g *filedRig) { g.m.wispr("Filed as GARDEN-1.") }, nil},
		{"a delete", func(_ *testing.T, g *filedRig) { g.m.erase() }, nil},
		{"another filing", func(t *testing.T, g *filedRig) {
			g.m.room("And the docs have a typo, file that in docs.")
			if r := g.set.Run(context.Background(), g.m.call("call-2", "DOCS", "The docs have a typo")); r.Status != StatusOK {
				t.Fatalf("the second filing: %+v; want it filed", r)
			}
		}, []string{"GARDEN-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFiledRig(yesToAll, standsToAll)
			g.fileGate(t)
			n := g.notice(false)
			n.Key = "KITCHEN"
			tc.after(t, g)
			if now := g.set.Saying("meeting-1", g.m.talk(0), n); !slices.Equal(now.Filed, tc.want) || now.Key != "KITCHEN" {
				t.Errorf("%+v; want filed %q and the key", now, tc.want)
			}
		})
	}
}

// TestAnUndoneFilingIsOwedNothing fails if Notice or Saying gives an issue
// that the room had undone, or one whose undo runs, or does not give it once
// its undo failed or got no clear answer from Dispatch: the issue can then
// still be open in Dispatch.
func TestAnUndoneFilingIsOwedNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error // what the undo's close returns
	}{
		{"the undo failed", errors.New("dispatch is away")},
		{"the undo got no clear answer", &dispatch.Refusal{Status: http.StatusGatewayTimeout}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g, w := newUndoRig(sameThing)
				r := g.fileGate(t)
				act := actRe.FindStringSubmatch(r.Output)
				owed := g.notice(false)
				entered, release := make(chan struct{}), make(chan struct{})
				w.close = func() error {
					close(entered)
					<-release
					return tc.err
				}
				g.m.room("Undo that.")
				done := make(chan Result, 1)
				go func() { done <- g.set.Run(context.Background(), undoCall("undo-1", act[1])) }()
				<-entered
				if n := g.notice(false); len(n.Filed) != 0 {
					t.Fatalf("while its undo runs: %+v; want nothing", n)
				}
				if now := g.set.Saying("meeting-1", g.m.talk(0), owed); len(now.Filed) != 0 {
					t.Fatalf("Saying while its undo runs: %+v; want nothing", now)
				}
				close(release)
				if u := <-done; u.Status == StatusOK {
					t.Fatalf("the undo: %+v; want it failed", u)
				}
				if n := g.notice(false); !slices.Equal(n.Filed, []string{"GARDEN-1"}) {
					t.Fatalf("after the undo: %+v; want GARDEN-1", n)
				}
				if now := g.set.Saying("meeting-1", g.m.talk(0), owed); !slices.Equal(now.Filed, []string{"GARDEN-1"}) {
					t.Fatalf("Saying after the undo: %+v; want GARDEN-1", now)
				}
				w.close = nil
				if u := g.set.Run(context.Background(), undoCall("undo-2", act[1])); u.Status != StatusOK {
					t.Fatalf("the second undo: %+v; want it done", u)
				}
				if n := g.notice(false); len(n.Filed) != 0 {
					t.Fatalf("after the second undo: %+v; want nothing", n)
				}
				if now := g.set.Saying("meeting-1", g.m.talk(0), owed); len(now.Filed) != 0 {
					t.Fatalf("Saying after the second undo: %+v; want nothing", now)
				}
			})
		})
	}
}

// TestAnIssueTheVoicePassedOverIsStillOwed fails if the room does not hear
// that one issue was not filed when the voice, which got that and another
// issue's filing with no words between, said only the other's key. The voice
// told the room itself where its words name the held issue's project outside
// an issue's key.
// After the notice only the project's key files the held issue.
func TestAnIssueTheVoicePassedOverIsStillOwed(t *testing.T) {
	const gate, lamp, sentence = "The gate sticks", "The lamp flickers", "The other issue was not filed. If you still want it, say the project's key: GARDEN."
	for _, tc := range []struct {
		name  string
		in    string // the lamp's project
		first bool   // the lamp is filed before the gate is held
		words []string
		owed  bool
	}{
		{"the gate held, then the lamp filed", "DOCS", false, []string{"Filed as DOCS-1."}, true},
		{"the lamp filed, then the gate held", "DOCS", true, []string{"Filed as DOCS-1."}, true},
		{"both in one project", "GARDEN", false, []string{"Filed as GARDEN-1."}, true},
		{"both in one project, its number spelled out", "GARDEN", false, []string{"Filed as garden one."}, true},
		{"the voice asked about the gate too", "GARDEN", false, []string{"Filed as GARDEN-1. Do you mean the GARDEN project for the gate?"}, false},
		{"the voice asked about the gate in its next words", "DOCS", false, []string{"Filed as DOCS-1.", "Is the gate for the garden?"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := true
			g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
				if q.Title == gate && held {
					return ProjectUnsure
				}
				return ProjectNamed
			}, standsToAll)
			g.m.room("Wispr, two things: the gate sticks, and the lamp flickers. Please file both.")
			file := func(project, title string) Result {
				return g.set.Run(context.Background(), g.m.call("call-"+title, project, title))
			}
			if tc.first {
				file(tc.in, lamp)
			}
			if r := file("GARDEN", gate); !strings.Contains(r.Output, gardenQuestion) {
				t.Fatalf("the gate: %+v; want its question", r)
			}
			if !tc.first {
				file(tc.in, lamp)
			}
			if n := len(g.writer.titles()); n != 1 {
				t.Fatalf("%d issues filed; want the lamp's only", n)
			}
			for i, words := range tc.words {
				if i > 0 {
					g.m.room("Hm.")
				}
				g.m.wispr(words)
			}
			n := g.notice(true)
			if !tc.owed {
				if n.Key != "" || len(n.Filed) != 0 {
					t.Fatalf("%+v; want nothing owed", n)
				}
				return
			}
			if n.Key != "GARDEN" || len(n.Filed) != 0 || n.Words() != sentence || g.set.Saying("meeting-1", g.m.talk(0), n).Words() != sentence {
				t.Fatalf("%+v, %q; want %q", n, n.Words(), sentence)
			}
			if again := g.notice(true); again.Key != "" {
				t.Fatalf("a second time: %+v; want nothing", again)
			}
			g.m.wispr(sentence)
			held = false
			g.m.room("Yes.")
			if r := file("GARDEN", gate); r.Status == StatusOK {
				t.Fatalf("a yes after the notice: %+v; want nothing filed", r)
			}
			g.m.room("Garden.")
			if r := file("GARDEN", gate); r.Status != StatusOK || len(g.writer.titles()) != 2 {
				t.Fatalf("the key after the notice: %+v, %d issues; want the gate filed", r, len(g.writer.titles()))
			}
		})
	}
}

// TestAnIssueAskedAboutAfterItsFilingIsNotOwed fails if the room hears that
// the other issue was not filed when it spoke between a filing and the call
// that was held: that call can be for the filed issue, under another title.
// The control is the same with no words between the calls.
func TestAnIssueAskedAboutAfterItsFilingIsNotOwed(t *testing.T) {
	for _, tc := range []struct{ name, room, key string }{
		{"control: no words between", "", "GARDEN"},
		{"the room spoke between", "Is it in?", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
				if q.Title == "Gate is sticking" {
					return ProjectUnsure
				}
				return ProjectNamed
			}, standsToAll)
			g.fileGate(t)
			g.m.wispr("Filed as GARDEN-1.")
			if tc.room != "" {
				g.m.room(tc.room)
			}
			if r := g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "Gate is sticking")); !strings.Contains(r.Output, gardenQuestion) {
				t.Fatalf("the gate under other words: %+v; want its question", r)
			}
			g.m.wispr("It is filed as GARDEN-1.")
			if n := g.notice(true); n.Key != tc.key || len(n.Filed) != 0 {
				t.Fatalf("%+v; want the key %q", n, tc.key)
			}
		})
	}
}

// TestAnotherAnswerAboutTheFiledIssueKeepsTheHeldOneOwed fails if the room
// does not hear that the gate was not filed where the voice called for the
// lamp more than once: an answer about the lamp, in the gate's project too, is
// none about the gate. Where the room spoke between the calls, and the lamp was
// not filed beside the gate, the lamp can be the gate under other words.
func TestAnotherAnswerAboutTheFiledIssueKeepsTheHeldOneOwed(t *testing.T) {
	const gate, lamp = "The gate sticks", "The lamp flickers"
	for _, tc := range []struct {
		name  string
		calls []string // the titles, in order, and the room's words between them
		fails int      // the lamp's call whose review says nothing was asked, from 1
		owed  string
	}{
		{"the lamp again, once it was filed", []string{gate, lamp, lamp}, 0, "GARDEN"},
		{"the lamp again, after more words of the room", []string{gate, lamp, "Thanks.", lamp}, 0, "GARDEN"},
		{"the lamp twice before it was filed", []string{gate, lamp, lamp}, 1, "GARDEN"},
		{"the gate again, once it was filed", []string{gate, lamp, "Garden.", gate}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lamps, named := 0, false
			g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
				switch {
				case q.Title == lamp && lamps == tc.fails:
					return ProjectUnasked
				case q.Title == gate && !named:
					return ProjectUnsure
				}
				return ProjectNamed
			}, standsToAll)
			g.m.room("Wispr, two things: the gate sticks, and the lamp flickers. Please file both.")
			for i, title := range tc.calls {
				if title != gate && title != lamp {
					g.m.room(title)
					named = title == "Garden."
					continue
				}
				if title == lamp {
					lamps++
				}
				g.set.Run(context.Background(), g.m.call(fmt.Sprintf("call-%d", i), "GARDEN", title))
			}
			if got := g.writer.titles(); !slices.Contains(got, lamp) || slices.Contains(got, gate) != (tc.owed == "") {
				t.Fatalf("filed %q; want the lamp, and the gate only once it was named", got)
			}
			g.m.wispr("Filed as GARDEN-1.")
			if n := g.notice(true); n.Key != tc.owed || n.Other != (tc.owed != "") {
				t.Fatalf("%+v; want the key %q for the other issue", n, tc.owed)
			}
		})
	}
}

// TestAnIssueFiledBeforeKeepsTheQuestion fails if the room, which did not
// answer the question about the gate, does not hear that only its key files it
// where the voice called for the lamp right after that question: the lamp was
// filed before the room spoke of the gate, and the answer that it is filed is
// none about the gate.
func TestAnIssueFiledBeforeKeepsTheQuestion(t *testing.T) {
	g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
		if q.Title == "The gate sticks" {
			return ProjectUnsure
		}
		return ProjectNamed
	}, standsToAll)
	g.m.room("Wispr, the lamp flickers. Put it in garden.")
	g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The lamp flickers"))
	g.m.wispr("Filed as GARDEN-1.")
	g.m.room("And the gate sticks. File that too.")
	g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The gate sticks"))
	if r := g.set.Run(context.Background(), g.m.call("call-3", "GARDEN", "The lamp flickers")); !strings.Contains(r.Output, `"already_filed"`) || len(g.writer.titles()) != 1 {
		t.Fatalf("the lamp again: %+v, %d issues; want it told as filed", r, len(g.writer.titles()))
	}
	g.m.wispr("Do you mean the GARDEN project for the gate?")
	g.m.room("Hmm.")
	if n := g.notice(false); n.Key != "GARDEN" || n.Other {
		t.Fatalf("%+v; want GARDEN's key", n)
	}
}

// unconfirmedWriter makes each issue, and answers for the title unsure as
// Dispatch does when it did not confirm the write.
type unconfirmedWriter struct {
	*keyWriter
	unsure string
}

//nolint:gocritic // hugeParam: Writer takes NewIssue by value
func (w unconfirmedWriter) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	c, err := w.keyWriter.CreateIssue(ctx, n)
	if err == nil && n.Title == w.unsure {
		err = dispatch.ErrAssigned
	}
	return c, err
}

// TestAWriteWithNoClearAnswerCanBeTheHeldIssue fails if the room hears that
// the gate was not filed once it answered for the gate and the voice's call
// for it under other words made the issue, or can have made it: the lamp,
// filed beside the gate before, changes nothing there. A write that Dispatch
// refused made no issue, so the gate is still owed. None of them is an issue
// that the room has to hear of as filed.
func TestAWriteWithNoClearAnswerCanBeTheHeldIssue(t *testing.T) {
	const (
		again     = "Gate is sticking"
		cancelled = -1
	)
	for _, tc := range []struct {
		name, project string
		status        int // what Dispatch answers the gate's write with, if it does; 0: made, not confirmed
		owed          string
	}{
		{"made and not confirmed", "GARDEN", 0, ""},
		{"made and not confirmed, in another project", "DOCS", 0, ""},
		{"no clear answer", "GARDEN", http.StatusGatewayTimeout, ""},
		{"no clear answer, in another project", "DOCS", http.StatusGatewayTimeout, ""},
		{"its call cancelled once it was sent", "GARDEN", cancelled, ""},
		{"refused", "GARDEN", http.StatusBadRequest, "GARDEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
				if q.Title == "The gate sticks" {
					return ProjectUnsure
				}
				return ProjectNamed
			}, standsToAll)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch tc.status {
			case 0:
				g.set.actConfig.Writer = unconfirmedWriter{g.writer, again}
			case cancelled:
				g.writer.hooks[again] = func(ctx context.Context) error {
					cancel()
					return ctx.Err()
				}
			default:
				g.writer.hooks[again] = func(context.Context) error { return &dispatch.Refusal{Status: tc.status} }
			}
			g.m.room("Wispr, two things: the gate sticks, and the lamp flickers. Please file both.")
			g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate sticks"))
			if r := g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The lamp flickers")); r.Status != StatusOK {
				t.Fatalf("the lamp: %+v; want it filed", r)
			}
			g.m.wispr("Filed as GARDEN-1.")
			g.m.room("And the gate, in the " + strings.ToLower(tc.project) + " project.")
			if r := g.set.Run(ctx, g.m.call("call-3", tc.project, again)); r.Status == StatusOK || (r.Status == StatusCancelled) != (tc.status == cancelled) {
				t.Fatalf("the gate: %+v; want no confirmed filing", r)
			}
			g.m.wispr("That did not go well.")
			if n := g.notice(true); n.Key != tc.owed || len(n.Filed) != 0 {
				t.Fatalf("%+v; want the key %q, and no issue told as filed", n, tc.owed)
			}
		})
	}
}

// TestWordsOfTheRoomDuringTheLastCallChangeNothing fails if the room does not
// hear that the gate was not filed when it spoke only after both calls came,
// while the lamp's ran: the lamp's call cannot be the gate's under other words
// that answer the room.
func TestWordsOfTheRoomDuringTheLastCallChangeNothing(t *testing.T) {
	const asked = "Wispr, two things: the gate sticks, and the lamp flickers."
	newLine := func(m *meeting) { m.room("Please file both.") }
	grown := func(m *meeting) { m.rewrite(1, asked+" Please file both.") }
	for _, tc := range []struct {
		name, project string
		more          func(*meeting)
	}{
		{"a new line", "GARDEN", newLine},
		{"its line grew", "GARDEN", grown},
		{"its line grew, the lamp in another project", "DOCS", grown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
				if q.Title == "The gate sticks" {
					return ProjectUnsure
				}
				return ProjectNamed
			}, standsToAll)
			g.m.room(asked)
			g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate sticks"))
			g.during = tc.more
			if r := g.set.Run(context.Background(), g.m.call("call-2", tc.project, "The lamp flickers")); r.Status != StatusOK {
				t.Fatalf("the lamp: %+v; want it filed", r)
			}
			g.m.wispr("Filed as " + tc.project + "-1.")
			if n := g.notice(true); n.Key != "GARDEN" || !n.Other || len(n.Filed) != 0 {
				t.Fatalf("%+v; want GARDEN's key for the other issue", n)
			}
		})
	}
}

// TestAQuestionTheVoiceAskedOutlivesAFilingBesideIt fails if the room does not
// hear that the gate was not filed when the voice asked about it, filed the
// lamp before the room spoke, and then let the room's answer pass.
func TestAQuestionTheVoiceAskedOutlivesAFilingBesideIt(t *testing.T) {
	for _, project := range []string{"GARDEN", "DOCS"} {
		t.Run(project, func(t *testing.T) {
			g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
				if q.Title == "The gate sticks" {
					return ProjectUnsure
				}
				return ProjectNamed
			}, standsToAll)
			g.m.room("Wispr, two things: the gate sticks, and the lamp flickers. Please file both.")
			g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate sticks"))
			g.m.wispr(gardenQuestion)
			g.set.Run(context.Background(), g.m.call("call-2", project, "The lamp flickers"))
			g.m.wispr("Filed as " + project + "-1.")
			if n := g.notice(true); n.Key != "" || len(n.Filed) != 0 {
				t.Fatalf("before the room's answer: %+v; want nothing owed", n)
			}
			g.m.room("Spot on.")
			if n := g.notice(false); n.Key != "GARDEN" || len(n.Filed) != 0 {
				t.Fatalf("after the room's answer: %+v; want GARDEN's key", n)
			}
		})
	}
}

// TestAReplyThatNamesNeitherIssueOwesBoth fails if the room hears only that
// the lamp's issue was filed, and nothing of the gate's that was held, when the
// voice got both results with nobody speaking between them and then said
// "Done.". A question of its own about the gate that names the gate's project
// tells the room of it.
func TestAReplyThatNamesNeitherIssueOwesBoth(t *testing.T) {
	const both = "Filed as DOCS-1. The other issue was not filed. If you still want it, say the project's key: GARDEN."
	for _, tc := range []struct{ words, want string }{
		{"Done.", both},
		{"Okay, I filed it.", both},
		{"Done. Is the gate for the garden?", "Filed as DOCS-1."},
	} {
		for _, lampFirst := range []bool{false, true} {
			g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
				if q.Title == "The gate sticks" {
					return ProjectUnsure
				}
				return ProjectNamed
			}, standsToAll)
			g.m.room("Wispr, two things: the gate sticks, and the lamp flickers. Please file both.")
			calls := []Call{g.m.call("call-1", "GARDEN", "The gate sticks"), g.m.call("call-2", "DOCS", "The lamp flickers")}
			if lampFirst {
				slices.Reverse(calls)
			}
			for _, c := range calls {
				g.set.Run(context.Background(), c)
			}
			g.m.wispr(tc.words)
			if got := g.notice(true).Words(); got != tc.want {
				t.Errorf("%q, the lamp first %v: %q; want %q", tc.words, lampFirst, got, tc.want)
			}
		}
	}
}

// TestAnIssueFiledUnderOtherWordsIsNotStillOwed fails if the room hears that
// another issue was not filed when the voice's second call for the gate, with
// other words for its title, filed it after the room spoke again: there is no
// other issue. The room can have answered the voice's question, or have gone
// on by itself before the voice asked, also in the same line, with another
// project, and while the first call still ran; and the recorder can write its
// words only once the second call has come.
func TestAnIssueFiledUnderOtherWordsIsNotStillOwed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		asked   string // the voice's words after the held call
		room    string
		grows   bool   // the room's words go on in its line
		when    string // the room spoke between the calls (""), while the "first" ran, its words came "late", once the second had come, or can be an "echo" of Wispr's
		project string
	}{
		{"the room answered the voice", "Should I put it there?", "Yes.", false, "", "GARDEN"},
		{"the room went on before the voice asked", "", "Put it in garden.", false, "", "GARDEN"},
		{"the room's line went on", "", "Put it in garden.", true, "", "GARDEN"},
		{"the room gave another project", "", "No, put it in docs.", false, "", "DOCS"},
		{"the room's line gave another project", "", "No, put it in docs.", true, "", "DOCS"},
		{"the room went on while the first call ran", "", "In garden.", false, "first", "GARDEN"},
		{"the room's line went on while the first call ran", "", "In garden.", true, "first", "GARDEN"},
		{"the room's words came after the second call", "", "In garden.", false, "late", "GARDEN"},
		{"the room's answer came after the second call", "Should I put it there?", "Yes.", false, "late", "GARDEN"},
		{"the room's answer can be Wispr's own voice", "Should I put it there?", "Yes, there.", false, "echo", "GARDEN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
				if q.Title == "The gate sticks" {
					return ProjectUnsure
				}
				return ProjectNamed
			}, standsToAll)
			goOn := func(m *meeting) {
				switch {
				case tc.grows:
					m.rewrite(1, "Wispr, the gate sticks. Please file it. "+tc.room)
				case tc.when == "echo":
					m.echo(tc.room)
				default:
					m.room(tc.room)
				}
			}
			g.m.room("Wispr, the gate sticks. Please file it.")
			if tc.when == "first" {
				g.during = goOn
			}
			if r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, gardenQuestion) {
				t.Fatalf("the gate: %+v; want its question", r)
			}
			if tc.asked != "" {
				g.m.wispr(tc.asked)
			}
			switch tc.when {
			case "", "echo":
				goOn(g.m)
			case "late":
				// The unit looks up the project keys before its review reads.
				keys := g.set.actConfig.ProjectKeys
				g.set.actConfig.ProjectKeys = func() []string {
					goOn(g.m)
					return keys()
				}
			}
			if r := g.set.Run(context.Background(), g.m.call("call-2", tc.project, "Gate is sticking")); r.Status != StatusOK {
				t.Fatalf("the gate under other words: %+v; want it filed", r)
			}
			g.m.wispr("Filed as " + tc.project + "-1.")
			if n := g.notice(true); n.Key != "" || len(n.Filed) != 0 {
				t.Fatalf("%+v; want nothing owed", n)
			}
			g.m.room("Thanks. Now, the budget.")
			if n := g.notice(false); n.Key != "" || len(n.Filed) != 0 {
				t.Fatalf("after the room's next words: %+v; want nothing owed", n)
			}
		})
	}
}
