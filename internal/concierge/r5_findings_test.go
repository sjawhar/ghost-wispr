package concierge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Defects found by reading main at c57adc3 against R5's rewrite, as the
// model loop keeps them: a failed search is an outage of Dispatch's, a
// read-ahead told late reads nothing, and a Concierge with no Dispatch says
// so with the error sound.

// TestAFailedKeywordSearchAndASlowFullSearchAreAnOutage (R10): when the
// keyword search fails and the full search answers nothing in its bound,
// Dispatch failed a search: search_issues answers that Dispatch is out of
// reach, for the error sound, as for any other outage of Dispatch's. A
// keyword search that answered, with nothing, beside a slow full one is a
// slow search: no outage (#194's rule: a slow search is no outage, a failed
// one is).
func TestAFailedKeywordSearchAndASlowFullSearchAreAnOutage(t *testing.T) {
	for name, kwErr := range map[string]error{
		"out of reach": fmt.Errorf("dispatch: %w", dispatch.ErrUnreachable),
		"refused":      &dispatch.APIError{Status: 503, Code: "UNAVAILABLE", Route: "search"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			voiceIssue(r)
			r.concierge.searchBound = 100 * time.Millisecond
			r.records.kwErr = kwErr
			r.records.searchDelay = time.Hour
			if result := r.run(t, "search_issues", map[string]string{"query": "realtime voice"}); result["error"] != cannotReachDispatch {
				t.Errorf("search_issues = %v, want %q", result, cannotReachDispatch)
			}
		})
	}
	t.Run("control: the keyword search answered nothing", func(t *testing.T) {
		r := newRig(t)
		voiceIssue(r)
		r.concierge.searchBound = 100 * time.Millisecond
		r.records.kwHits = nil
		r.records.searchDelay = time.Hour
		if result := r.run(t, "search_issues", map[string]string{"query": "realtime voice"}); result["error"] != nil || outOfReach(result) {
			t.Errorf("search_issues = %v, want no outage", result)
		}
	})
}

// TestALateReadAheadReadsNothingForSideTalk (Main on #191): the Supervisor
// hands a turn to the Concierge (Answer) and tells the read-ahead (Heard) of
// its words apart, so Heard can come after the answer took the reply. For a
// turn the model ended in silence it must read nothing then either: no
// issue, no holder and no search, before the exchange's end cancels it.
func TestALateReadAheadReadsNothingForSideTalk(t *testing.T) {
	const reply = "okay, on to ABC-99 and the rollout then"
	r := newRig(t)
	heldIssue(r, "session", false)
	r.exchange.FollowUpTurn = true
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(call("q", "end_quietly", map[string]any{}, ""))}}
	ctx := context.Background() // the exchange has not ended yet
	if err := r.concierge.Answer(ctx, &r.exchange, reply, recorder(new([]said))); !errors.Is(err, voice.ErrSideTalk) {
		t.Fatalf("Answer = %v, want voice.ErrSideTalk", err)
	}
	answered := r.records.calls()
	r.concierge.Heard(ctx, &r.exchange, reply)
	time.Sleep(200 * time.Millisecond)
	r.records.mu.Lock()
	searched := len(r.records.queries) + len(r.records.kwQueries)
	r.records.mu.Unlock()
	if calls := r.records.calls(); !slices.Equal(calls, answered) || searched != 0 || r.agents.lookupCount() != 0 {
		t.Errorf("the late read-ahead read %q after the answer's %q, searched %d times, looked up %d holders; want nothing", calls, answered, searched, r.agents.lookupCount())
	}
}

// TestANumberWithNoDispatchClientIsAnOutage (Sol's review of #191 at
// 1cbcb494): with no Dispatch client (no token or address, a supported
// state), a key cannot be read: the tool answers that Dispatch is out of
// reach, and Answer's error wraps voice.ErrUnreachable for the error sound.
func TestANumberWithNoDispatchClientIsAnOutage(t *testing.T) {
	r := newRig(t)
	c, err := New(&Config{Generator: r.model, Store: r.store, Now: func() time.Time { return testNow }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Stop)
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "read_issue", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(text(cannotReachDispatch))},
	}
	var spoken []said
	err = c.Answer(context.Background(), &r.exchange, "ABC-12", recorder(&spoken))
	if !errors.Is(err, voice.ErrUnreachable) || !slices.Contains(spoken, said{cannotReachDispatch, voice.Fact}) {
		t.Errorf("Answer = %v, spoken %+v; want %q and voice.ErrUnreachable", err, spoken, cannotReachDispatch)
	}
}
