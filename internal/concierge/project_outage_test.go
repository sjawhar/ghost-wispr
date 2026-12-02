package concierge

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestAKeyQuestionDoesNotWaitForAStaleList (Sol's I on #187): a fresh key
// question reads its key from the cached project list at once, while the
// list's refresh runs in the background, rather than wait up to a read's
// bound for it.
func TestAKeyQuestionDoesNotWaitForAStaleList(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "session", false)
	projectsStale.set(t, r)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12: PR 80 is in review."))}}
	var spoken []said
	start := time.Now()
	err := r.concierge.Answer(context.Background(), &r.exchange, "what is happening with ABC-12", recorder(&spoken))
	elapsed := time.Since(start)
	if r.exchange.IssueKey != "ABC-12" || errors.Is(err, voice.ErrUnreachable) {
		t.Errorf("took %q, Answer = %v, spoken %+v; want ABC-12 read from the cached list", r.exchange.IssueKey, err, spoken)
	}
	if elapsed > time.Second {
		t.Errorf("the answer took %v: it waited for the stale list's refresh", elapsed)
	}
}
