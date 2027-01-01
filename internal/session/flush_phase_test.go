package session

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestAFlushInAPhaseNoCaseNamesPanicsAndStoresNothing fails if flushBuffer,
// in a phase its switch does not decide (a phase added to phase.go without
// a rule for the words heard in it), stores the words in whichever session
// is current instead of panicking: that is the mistake the phase type was
// made to stop. TestEveryPhaseSwitchNamesEveryPhase fails on such a phase at
// build time; the panic is the second line of defence, and this test is the
// only one that reaches it. No state of the manager gives such a phase, so
// the test sets the one phaseLocked reports (phaseOverride).
func TestAFlushInAPhaseNoCaseNamesPanicsAndStoresNothing(t *testing.T) {
	store := newStoreMock()
	manager := NewManager(store, &recorderMock{}, nil, &hubMock{}, NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	sessionID := manager.currentSession()
	undecided := Phase(len(phases))
	manager.mu.Lock()
	manager.phaseOverride = &undecided
	manager.mu.Unlock()
	manager.buffer.AddWords(spokenWord("a word heard in a phase no rule decides"))

	recovered := func() (recovered any) {
		defer func() {
			if recovered = recover(); recovered != nil {
				// flushBuffer panics with the manager's lock held.
				manager.mu.Unlock()
			}
		}()
		_ = manager.flushBuffer(context.Background())
		return nil
	}()
	if recovered == nil {
		t.Errorf("a flush in %s, which no case of flushBuffer's switch names, did not panic; the session stored %q", undecided, segmentText(t, store, sessionID))
	} else if want := fmt.Sprintf("no rule for the words heard in %s", undecided); !strings.Contains(fmt.Sprint(recovered), want) {
		t.Errorf("a flush in %s panicked with %q; want it to say %q", undecided, recovered, want)
	}
	if text := segmentText(t, store, sessionID); text != "" {
		t.Errorf("a flush in %s stored %q in the current session; want nothing stored", undecided, text)
	}

	manager.mu.Lock()
	manager.phaseOverride = nil
	manager.mu.Unlock()
	if err := manager.flushBuffer(context.Background()); err != nil {
		t.Fatalf("control: flush once the phase is the meeting's own: %v", err)
	}
	if text := segmentText(t, store, sessionID); !strings.Contains(text, "a word heard in a phase no rule decides") {
		t.Errorf("control: a flush while the session records stored %q; want the word heard", text)
	}
}
