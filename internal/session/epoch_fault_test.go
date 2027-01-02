package session

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
)

// defaultEpochFault is the app's report of a broken rule of the epochs,
// taken before init makes every test of the package panic on one.
var defaultEpochFault = epochFault

func init() {
	epochFault = func(_ *Manager, fault string) { panic("session: " + fault) }
}

// TestABrokenEpochRulePanicsInTests fails if a second fact for one epoch, or
// words stored in a session with no fact that decides their epoch, go
// unreported: the meeting voice would hold a word with two owners, or none.
// Every test of the package panics on one; the app logs it, and the control
// is that its report logs and does not panic.
func TestABrokenEpochRulePanicsInTests(t *testing.T) {
	t.Run("an epoch decided twice", func(t *testing.T) {
		m := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
		var facts []Fact
		m.SetMeetingSink(func(f Fact) { facts = append(facts, f) })
		m.mu.Lock()
		m.epochUsed = true
		sealed := m.sealEpochLocked()
		m.dropSealedLocked(sealed)
		func() {
			defer func() {
				if recover() == nil {
					t.Error("a second drop of one sealed epoch did not panic in a test")
				}
			}()
			m.dropSealedLocked(sealed)
		}()
		m.mu.Unlock()
		settled := 0
		for _, f := range facts {
			if s, ok := f.(meeting.Settled); ok && s.Epoch == sealed.epoch {
				settled++
			}
		}
		if !sealed.ok || settled != 1 {
			t.Errorf("the sealed epoch %+v got %d facts (%v); want one", sealed, settled, describeFacts(facts))
		}
	})
	t.Run("a claim of the current session that finds its epoch undecided", func(t *testing.T) {
		m := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
		m.mu.Lock()
		m.currentSessionID = "20310304050607"
		m.epochUsed = true
		sealed := m.sealEpochLocked()
		panicked := func() (panicked bool) {
			defer func() {
				if recover() != nil {
					panicked = true
					m.mu.Unlock() // the fault panicked before the claim let go
				}
			}()
			_, _ = m.claimSessionLocked(time.Now(), sealed)
			return false
		}()
		if !panicked {
			t.Error("a claim that returned the current session for words whose epoch no fact decided did not panic in a test")
		}
	})
	t.Run("control: the app logs the fault and goes on", func(t *testing.T) {
		var log lockedBuffer
		m := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0, slog.New(slog.NewTextHandler(&log, nil)))
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("the app's report of a broken epoch rule panicked: %v", p)
				}
			}()
			defaultEpochFault(m, "a planted fault")
		}()
		if !strings.Contains(log.String(), "a planted fault") {
			t.Errorf("the app's report logged %q; want the fault in it", log.String())
		}
	})
}
