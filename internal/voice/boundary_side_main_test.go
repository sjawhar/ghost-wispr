//go:build boundarymain

package voice

import (
	"slices"
	"sync"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// The floor commit's side of the meeting boundary's differential test
// (boundary_diff_test.go). It uses that commit's API alone: the loop reads
// the manager's session mark and start sequence, and hears of each start and
// end through the manager's hooks, whose items the driver delivers in the
// order its letters ask for. Copy this file and boundary_diff_test.go into
// the commit's internal/voice and run with -tags boundarymain.

type boundaryMainSide struct {
	mu      sync.Mutex
	n       int
	items   []boundaryItem
	settled map[uint64]time.Time // when each start settled, on the loop's clock
}

func newBoundarySide() boundarySide { return &boundaryMainSide{settled: map[uint64]time.Time{}} }

func (*boundaryMainSide) name() string { return "main" }

// add appends it. The caller holds s.mu.
func (s *boundaryMainSide) add(it boundaryItem) {
	s.n++
	it.n = s.n
	s.items = append(s.items, it)
}

// wire wires the loop to the manager as cmd does, but for StartSettledAt:
// the manager stamps a start on the time package's clock, and the loop runs
// on its fake clock, so the start hook stamps it on the loop's clock, in the
// step that settled it.
func (s *boundaryMainSide) wire(c *LoopConfig, m *session.Manager, clock *fakeclock.Clock) {
	c.Session, c.SessionMark, c.SessionOfStart = m.SettledSession, m.SessionMark, m.SessionOfStart
	c.StartSettledAt = func(seq uint64) time.Time {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.settled[seq]
	}
	m.SetSessionStartedHook(func(id string, seq uint64) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.settled[seq] = clock.Now()
		s.add(boundaryItem{kind: bItemStarted, session: id, seq: seq})
	})
	m.SetSessionEndedHook(func(id string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.add(boundaryItem{kind: bItemEnded, session: id})
	})
}

// bRefusedLost is the head's refusedLost, the reason a wake or call among
// words that were never stored is refused. Main has no such refusal, so
// the lost rows' outcomes fail there.
const bRefusedLost = "words of its meeting were not stored"

// CreateSession and EndSession have the floor commit's session.Store
// signatures; the gate's work is in boundary_diff_test.go.
func (s *boundaryStore) CreateSession(id string, startedAt time.Time) error {
	if err := s.holdCreate(); err != nil {
		return err
	}
	if err := s.SQLiteStore.CreateSession(id, startedAt); err != nil {
		return err
	}
	s.createdSession(id)
	return nil
}

func (s *boundaryStore) EndSession(id string, endedAt time.Time, audioPath, queueEvent string) error {
	if err := s.refuseEnd(); err != nil {
		return err
	}
	if err := s.SQLiteStore.EndSession(id, endedAt, audioPath, queueEvent); err != nil {
		return err
	}
	s.wroteEnd(id)
	return nil
}

func (s *boundaryMainSide) take(m *session.Manager, mr *api.MessageResponse, st boundaryStamp) error {
	kept, err := m.MessageKeptOn(nil, mr)
	if tr := boundaryTranscript(kept, st); tr != nil {
		s.mu.Lock()
		s.add(boundaryItem{kind: bItemResult, tr: tr, text: tr.Text})
		s.mu.Unlock()
	}
	return err
}

func (s *boundaryMainSide) pending() []boundaryItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.items)
}

func (s *boundaryMainSide) deliver(l *Loop, it boundaryItem) ([]boundaryItem, bool) {
	s.mu.Lock()
	s.items = slices.DeleteFunc(s.items, func(x boundaryItem) bool { return x.n == it.n })
	s.mu.Unlock()
	switch it.kind {
	case bItemResult:
		l.OnTranscript(it.tr)
		return []boundaryItem{it}, true
	case bItemStarted:
		l.SessionStarted(it.session, it.seq)
	case bItemEnded:
		l.SessionEnded(it.session)
	}
	return nil, true
}

func (*boundaryMainSide) deleteSession(l *Loop, id string) { l.SessionsDeleted([]string{id}) }

func (*boundaryMainSide) deleteLines(l *Loop, _ *storage.SQLiteStore, id string) {
	l.SegmentsDeleted(id)
}

func (*boundaryMainSide) meetingOf(_ *Loop, ex *loopExchange) (string, bool) {
	return ex.sessionID, ex.sessionID != ""
}

func (*boundaryMainSide) meetingOfTalk(_ *Loop, tk *talk) (string, bool) {
	return tk.sessionID, tk.sessionID != ""
}

func (*boundaryMainSide) placed(*Loop, boundaryItem) ([]string, int) { return nil, -1 }

// Main keeps no delivery counts: its facts carry no epochs.
func (*boundaryMainSide) counts() *bCounts { return nil }

func (*boundaryMainSide) owners(boundaryItem) ([]bool, []uint64) { return nil, nil }

func (*boundaryMainSide) exchangeOwner(*loopExchange) (bool, uint64) { return true, 0 }
