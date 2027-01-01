package session

import (
	"context"
	"regexp"
	"testing"
	"time"
)

// TestSessionIDsSortInStartOrder fails if a session started in the same
// second as the one before it, or after the clock stepped back, gets an id
// that is not 14 digits or does not sort after every id the manager gave
// before. The voice loop relies on it: it keeps a word across another
// meeting's end or delete only when the word's meeting sorts after the
// event's, as a later start of the same manager does.
func TestSessionIDsSortInStartOrder(t *testing.T) {
	manager := NewManager(openIDStore(t), nil, nil, nil, NewDetector(time.Hour), 0)
	at := time.Date(2027, 1, 1, 10, 0, 0, 500_000_000, time.UTC)
	plain := regexp.MustCompile(`^[0-9]{14}$`)
	var ids []string
	for _, start := range []struct {
		name string
		at   time.Time
	}{
		{"the first start", at},
		{"a start in the same second", at.Add(100 * time.Millisecond)},
		{"a start after the clock stepped back an hour", at.Add(-time.Hour)},
		{"a start after the clock came back", at.Add(2 * time.Second)},
	} {
		if err := manager.ensureSessionStarted(start.at); err != nil {
			t.Fatalf("%s: %v", start.name, err)
		}
		id, _ := manager.ActiveSession()
		if !plain.MatchString(id) {
			t.Errorf("%s got id %q, want 14 digits", start.name, id)
		}
		if n := len(ids); n > 0 && id <= ids[n-1] {
			t.Errorf("%s got id %q, which does not sort after %q, the id before it", start.name, id, ids[n-1])
		}
		ids = append(ids, id)
		if err := manager.ForceEndSession(context.Background()); err != nil {
			t.Fatalf("end %s: %v", id, err)
		}
	}
	t.Logf("ids in start order: %v", ids)
}
