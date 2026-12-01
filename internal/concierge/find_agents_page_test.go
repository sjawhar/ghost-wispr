package concierge

import (
	"fmt"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestFindAgentsReachesEverySessionAPageAtATime fails if find_agents, read
// from offset 0 and then from each offset its note gives, does not list
// every session Envoy lists but the unit's own, each once, live ones first;
// or if a page with sessions after it does not say how many are left, or the
// last page does.
func TestFindAgentsReachesEverySessionAPageAtATime(t *testing.T) {
	r := newRig(t)
	for i := range 45 {
		state := envoy.StateLive
		if i%3 == 0 {
			state = envoy.StateUnresponsive
		}
		r.agents.listed = append(r.agents.listed, envoy.ListedSession{SessionID: fmt.Sprintf("agent-%02d", 44-i), State: state, Title: "Worker"})
	}
	r.agents.listed = append(r.agents.listed, envoy.ListedSession{SessionID: r.agents.id, State: envoy.StateLive, Title: "Office recorder"})
	seen := map[string]bool{}
	var states []string
	offset := 0
	for _, left := range []int{25, 5, 0} {
		found := r.run(t, "find_agents", map[string]any{"title": "Worker", "offset": offset})
		sessions := listOf(t, found, "sessions")
		for _, s := range sessions {
			id := s["session"].(string)
			if seen[id] || id == r.agents.id {
				t.Fatalf("offset %d listed %s again, or the unit itself: %v", offset, id, sessions)
			}
			seen[id] = true
			states = append(states, s["state"].(string))
		}
		note, _ := found["note"].(string)
		if left == 0 {
			if note != "" {
				t.Errorf("the last page, from offset %d, says %q; want no note", offset, note)
			}
			break
		}
		if want := fmt.Sprintf("%d more", left); !strings.Contains(note, want) || !strings.Contains(note, fmt.Sprintf("offset %d", offset+len(sessions))) {
			t.Fatalf("from offset %d the note is %q; want %q and the next offset", offset, note, want)
		}
		offset += len(sessions)
	}
	if len(seen) != 45 {
		t.Fatalf("the pages listed %d sessions, want all 45", len(seen))
	}
	for i := 1; i < len(states); i++ {
		if states[i-1] == string(envoy.StateUnresponsive) && states[i] == string(envoy.StateLive) {
			t.Fatalf("a live session came after an unresponsive one: %v", states)
		}
	}
}
