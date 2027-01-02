package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// spokenWord is one word for the buffer, as Deepgram's live result gives it.
func spokenWord(text string) []transcribe.Word {
	return []transcribe.Word{{PunctuatedWord: text, Start: 0, End: 1}}
}

// plant puts words in the manager's buffer as the take of a final does:
// placed in the meeting's phase (placeLocked), with no carry.
func plant(m *Manager, words []transcribe.Word) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.buffer.Add(placedWords(words, m.placeLocked(words), nil))
}

// TestTheEarliestPendingAppendIsTheOldestStampNotYetStored fails if a
// segment's stamp is not pending while the flush that took it is between its
// stamp and the insert that stores it, if a newer flush moves the oldest
// pending stamp, or if a stamp stays pending once the store has it: a reader
// caps its range below this, and a line stamped before that cap but stored
// after it would be named by no pointer at all. It breaks if flushBuffer
// stamps a segment outside beginAppend, and if endAppend drops the wrong
// stamp.
//
// Flushes store one at a time, in the order they took their words: only the
// words at the head of the flush queue are stored, and a segment is stamped
// only as its store begins (storeWords). So the newer flush here waits
// behind the held one without entering the store or stamping its segment,
// and no two stamps are ever pending at once: this test cannot show that
// EarliestPendingAppend picks the oldest of several pending stamps. What it
// checks is that the one pending stamp stays the held flush's while the newer
// flush waits, that the newer flush does not enter the store before the held
// one returns, that the newer line is stamped only once the line ahead of it
// is stored (a stamp taken while it waited, before the line ahead was stored,
// could fall under a cursor issued between the two stores), and that no stamp
// is pending once both are stored.
func TestTheEarliestPendingAppendIsTheOldestStampNotYetStored(t *testing.T) {
	store := newStoreMock()
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	store.appendHook = func() {
		entered <- struct{}{}
		<-release
	}
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	if at := manager.EarliestPendingAppend(); !at.IsZero() {
		t.Fatalf("a manager that has stamped nothing reports %s pending; want the zero time", at.Format(time.RFC3339Nano))
	}
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	sessionID := manager.currentSession()

	plant(manager, spokenWord("the first line"))
	first := make(chan error, 1)
	go func() { first <- manager.flushBuffer(context.Background()) }()
	<-entered
	oldest := manager.EarliestPendingAppend()
	if oldest.IsZero() {
		t.Fatal("nothing is pending while a flush is between its stamp and its insert")
	}

	plant(manager, spokenWord("the second line"))
	second := make(chan error, 1)
	go func() { second <- manager.flushBuffer(context.Background()) }()
	if !waitForManager(manager, func() bool { return len(manager.flushQueue) == 2 }) {
		t.Fatal("the second flush never queued its words behind the held one")
	}
	select {
	case <-entered:
		t.Error("the second flush entered the store while the first flush's insert was held; flushes store one at a time, in the order taken")
	case <-time.After(100 * time.Millisecond):
	}
	if again := manager.EarliestPendingAppend(); !again.Equal(oldest) {
		t.Errorf("a newer flush moved the oldest pending stamp from %s to %s",
			oldest.Format(time.RFC3339Nano), again.Format(time.RFC3339Nano))
	}

	released := time.Now().UTC()
	close(release)
	if err := receive(t, first, "the held flush"); err != nil {
		t.Fatalf("the held flush: %v", err)
	}
	if err := receive(t, second, "the second flush"); err != nil {
		t.Fatalf("the second flush: %v", err)
	}
	if at := manager.EarliestPendingAppend(); !at.IsZero() {
		t.Errorf("%s is still pending once the store has both lines; want the zero time", at.Format(time.RFC3339Nano))
	}
	stored, err := store.GetSegments(sessionID)
	if err != nil {
		t.Fatalf("read the stored lines: %v", err)
	}
	if len(stored) != 2 {
		t.Fatalf("the store has %d lines; want 2", len(stored))
	}
	if stored[0].Text != "the first line" || stored[1].Text != "the second line" {
		t.Errorf("the store has %q then %q; want the first line, then the second", stored[0].Text, stored[1].Text)
	}
	for i := range stored {
		if stored[i].Timestamp.Before(oldest) {
			t.Errorf("the line %q is stamped %s, before the oldest pending stamp %s",
				stored[i].Text, stored[i].Timestamp.Format(time.RFC3339Nano), oldest.Format(time.RFC3339Nano))
		}
	}
	if !stored[0].Timestamp.Equal(oldest) && !stored[1].Timestamp.Equal(oldest) {
		t.Errorf("neither stored line carries the stamp %s that was pending; they carry %s and %s",
			oldest.Format(time.RFC3339Nano), stored[0].Timestamp.Format(time.RFC3339Nano), stored[1].Timestamp.Format(time.RFC3339Nano))
	}
	if stored[1].Timestamp.Before(released) {
		t.Errorf("the second line is stamped %s, before the line ahead of it was released at %s: it was stamped while it waited",
			stored[1].Timestamp.Format(time.RFC3339Nano), released.Format(time.RFC3339Nano))
	}
}

// TestTheEarliestPendingAppendIsTheOldestOfSeveralPendingStamps fails if
// EarliestPendingAppend, with two stamps pending, reports any but the older,
// or, once the older is no longer pending, any but the newer: a reader caps
// its range below it, and a cap above a pending stamp would leave that line
// behind. No flush makes two stamps pending at once, as flushes store one at
// a time (TestTheEarliestPendingAppendIsTheOldestStampNotYetStored), so the
// test takes the stamps itself (beginAppend, endAppend).
func TestTheEarliestPendingAppendIsTheOldestOfSeveralPendingStamps(t *testing.T) {
	manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
	older := manager.beginAppend()
	newer := manager.beginAppend()
	for !newer.After(older) {
		// Two stamps taken in the same instant: one cannot be the older.
		manager.endAppend(newer)
		newer = manager.beginAppend()
	}
	if got := manager.EarliestPendingAppend(); !got.Equal(older) {
		t.Errorf("with %s and %s pending, EarliestPendingAppend reports %s; want the older",
			older.Format(time.RFC3339Nano), newer.Format(time.RFC3339Nano), got.Format(time.RFC3339Nano))
	}
	manager.endAppend(older)
	if got := manager.EarliestPendingAppend(); !got.Equal(newer) {
		t.Errorf("once the older stamp is stored, EarliestPendingAppend reports %s; want the one still pending, %s",
			got.Format(time.RFC3339Nano), newer.Format(time.RFC3339Nano))
	}
	manager.endAppend(newer)
	if got := manager.EarliestPendingAppend(); !got.IsZero() {
		t.Errorf("once both stamps are stored, EarliestPendingAppend reports %s; want the zero time", got.Format(time.RFC3339Nano))
	}
}

// appendRefusingStore refuses every segment, as a store on a full card does.
type appendRefusingStore struct {
	*storeMock
	err error
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *appendRefusingStore) AppendSegment(string, transcribe.Segment) error {
	return s.err
}

// TestARefusedAppendLeavesNoStampPending fails if the stamp of a segment the
// store refused stays pending: no later line carries it, so every reader's
// range would stay capped below it for the rest of the run. It breaks if
// flushBuffer returns from a refused insert without endAppend.
func TestARefusedAppendLeavesNoStampPending(t *testing.T) {
	store := &appendRefusingStore{storeMock: newStoreMock(), err: errors.New("the card is full")}
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	plant(manager, spokenWord("a line the store refuses"))
	if err := manager.flushBuffer(context.Background()); err == nil {
		t.Fatal("control: the refusing store took the segment")
	}
	if at := manager.EarliestPendingAppend(); !at.IsZero() {
		t.Errorf("the refused segment left %s pending; want the zero time", at.Format(time.RFC3339Nano))
	}
}
