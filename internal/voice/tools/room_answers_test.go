package tools

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// askedGarden is a meeting in which the room asked for an issue with request,
// and the voice asked whether it means the GARDEN project for the issue of
// title, which is what set was told.
func askedGarden(t *testing.T, set *Set, request, title string) *meeting {
	t.Helper()
	m := newMeeting()
	m.room(request)
	told := set.Run(context.Background(), m.call("call-0", "GARDEN", title))
	if !strings.Contains(told.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the first call: %s; want the question about GARDEN", told.Output)
	}
	m.wispr(spoken(told))
	return m
}

// One yes files one issue, whatever the title of the call that takes it. A
// write that Dispatch gave no clear answer to can have filed it, and one that
// Dispatch made but did not confirm did, so the yes stays spent and a call with
// the title reworded files nothing. A write that nothing took gives it back.
func TestAYesStaysSpentWhenItsWriteCanHaveFiled(t *testing.T) {
	for name, tc := range map[string]struct {
		first       error
		unconfirmed bool
		filed       int // issues made, the first write's among them
	}{
		"no clear answer, a 504": {&dispatch.Refusal{Status: http.StatusGatewayTimeout}, false, 0},
		"nothing taken, a 503":   {&dispatch.Refusal{Status: http.StatusServiceUnavailable}, false, 1},
		"made, not confirmed":    {dispatch.ErrAssigned, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			writer := &countingWriter{first: tc.first, unconfirmed: tc.unconfirmed}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: idealReview})
			m := askedGarden(t, set, "Wispr, the page does not load. Please file it.", "Page does not load")
			m.room("Yes.")
			if first := set.Run(context.Background(), m.call("call-1", "GARDEN", "Page does not load")); first.Status == StatusOK {
				t.Fatalf("the first write: %+v; want it to fail", first)
			}
			again := set.Run(context.Background(), m.call("call-2", "GARDEN", "The page doesn't load"))
			if len(writer.issues) != tc.filed {
				t.Errorf("the title reworded: %+v, issues %+v; want %d", again, writer.issues, tc.filed)
			}
		})
	}
}

// When a call with the title reworded takes the room's yes to the question, the
// question is answered: a project that the request named for another issue
// files then.
func TestAQuestionAnsweredForARewordedTitleIsClosed(t *testing.T) {
	writer := &actWriter{}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: idealReview})
	m := askedGarden(t, set, "Wispr, the page does not load. Also the tap in kitchen.", "Page does not load")
	m.room("Yes.")
	page := set.Run(context.Background(), m.call("call-1", "GARDEN", "The page doesn't load"))
	if page.Status != StatusOK {
		t.Fatalf("the title reworded: %+v; want it filed on the yes", page)
	}
	m.wispr(spoken(page))
	if tap := set.Run(context.Background(), m.call("call-2", "KITCHEN", "The tap drips")); tap.Status != StatusOK || len(writer.issues) != 2 {
		t.Errorf("the tap, which the request put in kitchen: %+v, issues %+v; want it filed", tap, writer.issues)
	}
}

// The room's answer to the question can come so soon after it that the
// recorder takes it for Wispr's own words. The voice then asks again, and that
// question counts: past the limit it is told to have the room say the key. The
// control: the room's unclear "Hmm." counts the same way.
func TestAnAnswerHeardAsWisprsOwnWordsCountsTheQuestion(t *testing.T) {
	for name, answer := range map[string]func(m *meeting){
		"the answer is taken for Wispr's words": func(m *meeting) { m.echo("Yes, the garden project.") },
		"control: the room is unclear":          func(m *meeting) { m.room("Hmm.") },
	} {
		t.Run(name, func(t *testing.T) {
			writer := &actWriter{}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: idealReview})
			m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
			asked, key := 1, false
			for i := range 6 {
				answer(m)
				r := set.Run(context.Background(), m.call(strconv.Itoa(i+1), "GARDEN", "The gate sticks"))
				switch {
				case strings.Contains(r.Output, "Do you mean the GARDEN project?"):
					asked++
				case byKeyAlone(r.Output, "GARDEN"):
					key = true
				}
				m.wispr(spoken(r))
			}
			if asked > maxProjectAsks || !key || len(writer.issues) != 0 {
				t.Fatalf("the question came %d times in one exchange, the key was asked for: %v, filed %d; want %d at most, the key, nothing filed", asked, key, len(writer.issues), maxProjectAsks)
			}
		})
	}
}
