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
	// The word is heard while the session records, and waits in the buffer.
	plant(manager, spokenWord("a word heard in a phase no rule decides"))
	undecided := Phase(len(phases))
	manager.mu.Lock()
	manager.phaseOverride = &undecided
	manager.mu.Unlock()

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

// TestATakeOrAResumeInAPhaseNoCaseNamesPanics fails if the take of a result
// (placeLocked) or a resume, in a phase its switch does not decide, goes on
// instead of panicking: the take would place the words with an owner no rule
// gave, which the meeting voice keeps, and the resume would send the buffer
// where no rule says. TestEveryPhaseSwitchNamesEveryPhase fails on such a
// phase at build time; the panic is the second line of defence. No state of
// the manager gives such a phase (phaseOverride). The control is the same
// call in the meeting's own phase.
func TestATakeOrAResumeInAPhaseNoCaseNamesPanics(t *testing.T) {
	for _, reader := range []struct {
		name, want string
		run        func(t *testing.T, m *Manager)
		unlocks    bool // the reader's own defer lets go of the lock as it panics
	}{
		{
			name: "the take of a result", want: "no owner for the words heard in",
			run: func(t *testing.T, m *Manager) { _, _ = m.MessageKept(liveResult(t, true, false, "word")) },
		},
		{
			name: "a resume", want: "no rule for the words a resume finds in", unlocks: true,
			run: func(_ *testing.T, m *Manager) {
				m.PauseCapture()
				m.ResumeCapture()
			},
		},
	} {
		t.Run(reader.name, func(t *testing.T) {
			manager := NewManager(newStoreMock(), nil, nil, &hubMock{}, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
				t.Fatalf("start session: %v", err)
			}
			undecided := Phase(len(phases))
			manager.mu.Lock()
			manager.phaseOverride = &undecided
			manager.mu.Unlock()
			recovered := func() (recovered any) {
				defer func() {
					if recovered = recover(); recovered != nil && !reader.unlocks {
						manager.mu.Unlock()
					}
				}()
				reader.run(t, manager)
				return nil
			}()
			if want := fmt.Sprintf("%s %s", reader.want, undecided); recovered == nil {
				t.Errorf("%s in %s, which no case of its switch names, did not panic", reader.name, undecided)
			} else if !strings.Contains(fmt.Sprint(recovered), want) {
				t.Errorf("%s in %s panicked with %q; want it to say %q", reader.name, undecided, recovered, want)
			}

			manager.mu.Lock()
			manager.phaseOverride = nil
			manager.mu.Unlock()
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Errorf("control: %s in the meeting's own phase panicked: %v", reader.name, p)
					}
				}()
				reader.run(t, manager)
			}()
		})
	}
}
