package concierge

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// Sol's sixth review of #187 at c22c6498
// (https://github.com/sjawhar/ghost-wispr/pull/187#pullrequestreview-6038975281):
// a key said letter by letter fails safe.

// projectsState sets what r's Concierge knows of Dispatch's projects.
type projectsState int

const (
	// projectsReadFails: never read, and the read fails (503).
	projectsReadFails projectsState = iota
	// projectsNeverRead: never read, and the read hangs.
	projectsNeverRead
	// projectsRefreshFailed: a list is cached, and its last refresh failed.
	projectsRefreshFailed
	// projectsStale: a list is cached and stale, and the refresh hangs.
	projectsStale
)

// readKeys is words as the Concierge reads a turn where it enters (answer,
// Heard), its project list known (newRig waits for it): a key said letter by
// letter written.
func readKeys(r *rig, words string) string {
	return r.concierge.viewProjects().readSpelledKeys(words)
}

func (s projectsState) set(t *testing.T, r *rig) {
	t.Helper()
	r.records.mu.Lock()
	switch s {
	case projectsReadFails:
		r.records.projects = nil
	case projectsNeverRead, projectsStale:
		block := make(chan struct{})
		t.Cleanup(func() { close(block) })
		r.records.projectsBlock = block
	}
	r.records.mu.Unlock()
	r.concierge.mu.Lock()
	switch s {
	case projectsReadFails, projectsNeverRead:
		r.concierge.projects, r.concierge.projectsRead = nil, time.Time{}
	case projectsRefreshFailed:
		r.concierge.projects, r.concierge.projectsDown = map[string]bool{"ABC": true}, true
	case projectsStale:
		r.concierge.projects, r.concierge.projectsRead = map[string]bool{"ABC": true}, time.Time{}
	}
	r.concierge.mu.Unlock()
}

// TestReview187R6ASpelledKeyFailsClosed (the O): letters said one by one
// read as a key only from the cached project list, and Answer never waits
// for a read of it. When the list cannot tell (never read, or its read
// failed), a run of letters that could be a key is not read as one: no
// record of it is read for the model. A stale list, or one whose refresh
// failed, that holds the project still reads it, at once.
func TestReview187R6ASpelledKeyFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state projectsState
		turn  string
		read  bool
	}{
		{"a Records failure, a reply", projectsReadFails, "A B C thirteen", false},
		{"a Records failure, a question", projectsReadFails, "what is happening with A B C thirteen", false},
		{"an empty cache, a reply", projectsNeverRead, "A B C thirteen", false},
		{"an empty cache, a question", projectsNeverRead, "what is happening with A B C thirteen", false},
		{"control: a failed refresh of a cached list that holds the project", projectsRefreshFailed, "A B C thirteen", true},
		{"control: a stale list that holds the project", projectsStale, "A B C thirteen", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.records.mu.Lock()
			r.records.issues["ABC-13"] = &dispatch.Issue{Key: "ABC-13", Title: "Wake word", Status: "todo", UpdatedAt: testNow}
			r.records.mu.Unlock()
			tc.state.set(t, r)
			r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("Nothing is known."))}}
			start := time.Now()
			var spoken []said
			_ = r.concierge.Answer(context.Background(), &r.exchange, tc.turn, recorder(&spoken))
			took := time.Since(start)
			if read := slices.Contains(r.records.calls(), "ABC-13"); read != tc.read {
				t.Errorf("ABC-13 read %v, want %v; spoken %+v", read, tc.read, spoken)
			}
			if took > time.Second {
				t.Errorf("the answer took %v: it waited for the project list", took)
			}
		})
	}
}

// TestReview187R6HeardReadsNoUnreadKey: the read-ahead reads no run of
// letters that could be a key while the project list cannot tell.
func TestReview187R6HeardReadsNoUnreadKey(t *testing.T) {
	r := newRig(t)
	projectsReadFails.set(t, r)
	r.concierge.Heard(context.Background(), &r.exchange, "what is happening with A B C thirteen")
	time.Sleep(300 * time.Millisecond)
	if calls := r.records.calls(); len(calls) != 0 {
		t.Errorf("the read-ahead read %q; want nothing", calls)
	}
}
