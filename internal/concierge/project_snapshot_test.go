package concierge

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// Sol's review of #190 at 46c74247
// (https://github.com/sjawhar/ghost-wispr/pull/190#pullrequestreview-6040980666).

// TestARefreshMidTurnChangesNoDecision (the R): a turn reads the cached
// project list once, where it begins, and reads its keys from that one
// reading. The list unknown when the turn began, the turn reads no key, even
// when the background read the turn started lands, successfully, before the
// turn reads its keys. The next turn reads the key from the list that read
// brought in.
func TestARefreshMidTurnChangesNoDecision(t *testing.T) {
	const turn = "what is happening with ABC-1234"
	for i := range 20 {
		r := newRig(t)
		r.records.mu.Lock()
		r.records.issues["ABC-1234"] = &dispatch.Issue{Key: "ABC-1234", Title: "Realtime voice", Status: "in_progress", UpdatedAt: testNow}
		r.records.mu.Unlock()
		// Never read: the turn's own read of the list succeeds at once.
		r.concierge.mu.Lock()
		r.concierge.projects, r.concierge.projectsRead = nil, time.Time{}
		r.concierge.mu.Unlock()
		r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("Nothing is known."))}, {chunk(text("ABC-1234 is in progress."))}}
		var spoken []said
		_ = r.concierge.Answer(context.Background(), &r.exchange, turn, recorder(&spoken))
		if calls := r.records.calls(); len(calls) != 0 || r.exchange.IssueKey != "" {
			t.Fatalf("call %d: read %q, named %q, spoken %+v; want no key read from a list the turn could not tell", i, calls, r.exchange.IssueKey, spoken)
		}
		eventually(t, "the turn's read of the list landed", func() bool {
			r.concierge.mu.Lock()
			defer r.concierge.mu.Unlock()
			return r.concierge.projects != nil
		})
		spoken = nil
		_ = r.concierge.Answer(context.Background(), &r.exchange, turn, recorder(&spoken))
		if !slices.Contains(r.records.calls(), "ABC-1234") {
			t.Fatalf("call %d, next turn: read %q, spoken %+v; want ABC-1234 read from the list the read brought in", i, r.records.calls(), spoken)
		}
	}
}
