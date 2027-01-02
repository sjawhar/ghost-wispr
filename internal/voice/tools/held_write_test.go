package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

// lastRoomWords is what the room said last in q.
func lastRoomWords(q *ProjectQuestion) string {
	for i := len(q.Conversation) - 1; i >= 0; i-- {
		if q.Conversation[i].Speaker == "room" {
			return q.Conversation[i].Words
		}
	}
	return ""
}

// onLast is a review that says v where the room's last words in the question
// hold words, and yes otherwise.
func onLast(words string, v ProjectVerdict) func(*ProjectQuestion) ProjectVerdict {
	return func(q *ProjectQuestion) ProjectVerdict {
		if strings.Contains(lastRoomWords(q), words) {
			return v
		}
		return ProjectNamed
	}
}

// Each write that the unit holds back after the review's yes on the whole
// meeting (every line, the voice's own words and the lines that can be them
// heard back among them) logs exactly one line: "voice: held a write: ", what
// held it, the project and the call, and no words of the room's. What held it
// is one of: request falls, request unsure, review <verdict> (a reading
// without the words that can be the voice's own), reading before later words,
// doubt, words changed, words deleted and key needed; at the first review and
// at the check right before the write. No line comes for a call that files,
// for a first review that says no, unsure or unasked on the whole meeting, also
// of a request that no longer stands, or for a model that fails: its own line
// is the only one.
func TestEachHeldWriteLogsOneLineWithWhatHeldIt(t *testing.T) {
	const (
		request = "Wispr, file an issue in garden: the gate squeaks."
		later   = "Hmm, let's see if the oil helps first."
	)
	is := func(v ProjectVerdict) func(*ProjectQuestion) ProjectVerdict {
		return func(*ProjectQuestion) ProjectVerdict { return v }
	}
	// A review that the room turned the tap down for, and that says yes to
	// anything else.
	noTap := func(q *ProjectQuestion) ProjectVerdict {
		if q.Title == "The tap leaks" {
			return ProjectRefused
		}
		return ProjectNamed
	}
	// A review that reads a yes only in a line that can be the voice's own
	// words heard back.
	echoYes := func(q *ProjectQuestion) ProjectVerdict {
		if slices.ContainsFunc(q.Conversation, func(s Said) bool { return s.Speaker == "room or assistant" }) {
			return ProjectNamed
		}
		return ProjectNotNamed
	}
	down := func(context.Context, *ProjectQuestion) (StandsVerdict, error) {
		return "", errors.New("the request check is down")
	}
	// The tap, refused, filed by another call while this one runs.
	tapRefused := func(g *standsRig) { g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The tap leaks")) }
	for _, tc := range []struct {
		name   string
		review func(*ProjectQuestion) ProjectVerdict
		stands func(context.Context, *ProjectQuestion) (StandsVerdict, error)
		say    func(g *standsRig) // the meeting before the call, and what is said while it runs
		parent bool               // the call names a parent, which Dispatch refuses
		held   string             // what the line says held the write; no line when empty
		logged string             // the one other line, of a model that failed
		filed  int
	}{
		{name: "the request falls", review: yesToAll, stands: fallsOn(later, Falls), held: "request falls",
			say: func(g *standsRig) { g.m.room(request); g.m.room(later) }},
		{name: "the request is unsure right before the write", review: yesToAll, stands: fallsOn(later, StandsUnsure), held: "request unsure",
			say: func(g *standsRig) { g.m.room(request); g.during = func(m *meeting) { m.room(later) } }},
		{name: "a yes to the voice's own offer", review: offerJudge(ProjectUnasked), stands: standsToAll, held: "review unasked",
			say: func(g *standsRig) {
				g.m.room("Wispr, the gate squeaks when it opens.")
				g.m.wispr("Want me to put that in GARDEN?")
				g.m.room("Sure, go on.")
			}},
		{name: "a yes to the voice's own offer, of a request that falls", review: offerJudge(ProjectUnasked), stands: standing(Falls), held: "request falls",
			say: func(g *standsRig) {
				g.m.room("Wispr, the gate squeaks when it opens.")
				g.m.wispr("Want me to put that in GARDEN?")
				g.m.room("Sure, go on.")
			}},
		{name: "a yes only in what can be the voice's words heard back", review: echoYes, stands: standsToAll, held: "review no",
			say: func(g *standsRig) {
				g.m.room("Wispr, the gate squeaks when it opens. Please file it.")
				g.m.echo("Put it in garden.")
			}},
		{name: "a reading before the room's later words", review: is(ProjectUnsure), stands: standsToAll, held: "reading before later words",
			say: func(g *standsRig) {
				g.m.room("Wispr, the gate squeaks. Please file it.")
				g.file(context.Background(), "call-0")
				g.m.room("Hang on, are we sure?")
				g.m.room("Yes, go ahead.")
				g.use(onLast("are we sure?", ProjectUnsure), nil)
			}},
		{name: "a reading before the room's later words right before the write", review: onLast("are we sure?", ProjectUnsure), stands: standsToAll, held: "reading before later words",
			say: func(g *standsRig) {
				g.m.room(request)
				g.during = func(m *meeting) { m.room("Hang on, are we sure?"); m.room("Sure, go ahead.") }
			}},
		{name: "a longer word than the key", review: yesToAll, stands: standsToAll, held: "doubt",
			say: func(g *standsRig) { g.m.room("Wispr, put a ticket in the gardening project: the gate squeaks.") }},
		{name: "an unsure review right before the write", review: onLast("is that right?", ProjectUnsure), stands: standsToAll, held: "doubt",
			say: func(g *standsRig) {
				g.m.room(request)
				g.during = func(m *meeting) { m.room("Hmm, wait, is that right?") }
			}},
		{name: "a no right before the write", review: onLast("No, don't", ProjectRefused), stands: standsToAll, held: "words changed",
			say: func(g *standsRig) { g.m.room(request); g.during = func(m *meeting) { m.room("No, don't file that.") } }},
		{name: "words said while the model reads right before the write", review: yesToAll, stands: standsToAll, held: "words changed",
			say: func(g *standsRig) {
				g.m.room(request)
				g.during = func(m *meeting) {
					m.room("Thanks.")
					g.mu.Lock()
					g.during = func(m *meeting) { m.room("Great.") }
					g.mu.Unlock()
				}
			}},
		{name: "a delete while the model reads", review: yesToAll, stands: standsToAll, held: "words deleted",
			say: func(g *standsRig) { g.m.room(request); g.during = func(m *meeting) { m.deleteLast() } }},
		{name: "a delete before the write", review: yesToAll, stands: standsToAll, parent: true, held: "words deleted",
			say: func(g *standsRig) { g.m.room(request); g.writer.during = g.m.erase }},
		{name: "a refusal while the model reads", review: noTap, stands: standsToAll, held: "key needed",
			say: func(g *standsRig) { g.m.room(request); g.during = func(*meeting) { tapRefused(g) } }},
		{name: "a refusal before the write", review: noTap, stands: standsToAll, parent: true, held: "key needed",
			say: func(g *standsRig) { g.m.room(request); g.writer.during = func() { tapRefused(g) } }},
		{name: "a call that files", review: yesToAll, stands: standsToAll, filed: 1,
			say: func(g *standsRig) { g.m.room(request) }},
		{name: "a first review that says no", review: is(ProjectNotNamed), stands: standsToAll,
			say: func(g *standsRig) { g.m.room(request) }},
		{name: "a first review that is unsure", review: is(ProjectUnsure), stands: standsToAll,
			say: func(g *standsRig) { g.m.room(request) }},
		{name: "a first review that says unasked", review: is(ProjectUnasked), stands: standsToAll,
			say: func(g *standsRig) { g.m.room(request) }},
		{name: "a first review that is unsure of a request that falls", review: is(ProjectUnsure), stands: fallsOn(later, Falls),
			say: func(g *standsRig) { g.m.room(request); g.m.room(later) }},
		{name: "a review with no verdict", review: is("maybe"), stands: standsToAll, logged: "gave no verdict",
			say: func(g *standsRig) { g.m.room(request) }},
		{name: "a request check that fails", review: yesToAll, stands: down, logged: "the request check is down",
			say: func(g *standsRig) { g.m.room(request); g.m.room(later) }},
		{name: "a review with no verdict right before the write", review: onLast("Thanks.", "maybe"), stands: standsToAll, logged: "gave no verdict",
			say: func(g *standsRig) { g.m.room(request); g.during = func(m *meeting) { m.room("Thanks.") } }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandsRig(tc.review, tc.stands)
			tc.say(g)
			c := g.m.call("call-1", "GARDEN", "The gate squeaks")
			if tc.parent {
				c.Args = json.RawMessage(`{"project":"GARDEN","title":"The gate squeaks","parent":"GARDEN-2"}`)
			}
			r := g.set.Run(context.Background(), c)
			var held, other, want []string
			for _, l := range g.log() {
				if strings.HasPrefix(l, "voice: held a write: ") {
					held = append(held, l)
				} else {
					other = append(other, l)
				}
			}
			if tc.held != "" {
				want = []string{"voice: held a write: " + tc.held + " project GARDEN call call-1"}
			}
			failed := tc.logged != ""
			if len(g.writer.issues) != tc.filed || !slices.Equal(held, want) || failed != (len(other) == 1) || len(other) > 1 || failed && !strings.Contains(other[0], tc.logged) {
				t.Errorf("%s (%s), filed %d, held lines %q, other lines %q; want %d filed, the held lines %q, and the other line %q", r.Output, r.Status, len(g.writer.issues), held, other, tc.filed, want, tc.logged)
			}
		})
	}
}

// The line of a held write names the project by its key alone: without a list
// of keys, the project the voice wrote is not logged, as it can hold any words.
func TestAHeldWriteNamesItsProjectOnlyByAKey(t *testing.T) {
	for _, tc := range []struct {
		keys            []string
		project, logged string
	}{
		{[]string{"GARDEN"}, "garden", "project GARDEN"},
		{nil, "where the broken gate is kept\nvoice: held a write: words", "project (not a key)"},
	} {
		var (
			mu     sync.Mutex
			logged []string
		)
		writer := &actWriter{}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return tc.keys }, RequestStands: standing(Falls),
			NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectNamed, nil },
			Logf: func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				logged = append(logged, fmt.Sprintf(format, args...))
			}})
		m := newMeeting()
		m.room("Wispr, file it where the broken gate is kept.")
		m.room("Or not.")
		r := set.Run(context.Background(), m.call("call-1", tc.project, "The gate squeaks"))
		mu.Lock()
		got := slices.Clone(logged)
		mu.Unlock()
		if want := []string{"voice: held a write: request falls " + tc.logged + " call call-1"}; len(writer.issues) != 0 || !slices.Equal(got, want) {
			t.Errorf("keys %q, the voice's project %q: %s, filed %d, logged %q; want nothing filed and %q", tc.keys, tc.project, r.Output, len(writer.issues), got, want)
		}
	}
}
