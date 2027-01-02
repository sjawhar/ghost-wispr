package tools

import (
	"context"
	"strings"
	"testing"
)

func TestSol356RefusedTitleKeptAfterDelete(t *testing.T) {
	m := newMeeting()
	s := New(&Config{Writer: &actWriter{}, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectUnsure, nil }})
	m.room("Wispr, file an issue about the ORIOLE hatch.")
	r := s.Run(t.Context(), m.call("first", "GARDEN", "The ORIOLE hatch"))
	if r.Status == StatusOK {
		t.Fatal("control: expected an unfiled question")
	}
	m.erase()
	m.room("Wispr, file the latch in docs.")
	// Trigger normal later-call delete observation on a new, independent title.
	s.Run(t.Context(), m.call("later", "DOCS", "The new latch"))
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.reviews["meeting-1"]
	found := []string{}
	for k := range st.first {
		if strings.Contains(k, "oriole") {
			found = append(found, "first:"+k)
		}
	}
	for _, q := range st.asks {
		if strings.Contains(q.title, "oriole") {
			found = append(found, "ask:"+q.title)
		}
	}
	for _, q := range st.results {
		if strings.Contains(q.title, "oriole") {
			found = append(found, "result:"+q.title)
		}
	}
	for k := range s.filings {
		if strings.Contains(k.title, "oriole") {
			found = append(found, "filing:"+k.title)
		}
	}
	t.Logf("unfiled title retained after delete and later call: %q", found)
	if len(found) > 0 {
		t.Errorf("deleted unfiled title still held for later calls")
	}
}
