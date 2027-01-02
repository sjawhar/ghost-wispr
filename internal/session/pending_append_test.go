package session

import (
	"errors"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// spokenWord is one word for the buffer, as Deepgram's live result gives it.
func spokenWord(text string) []transcribe.Word {
	return []transcribe.Word{{PunctuatedWord: text, Start: 0, End: 1}}
}

// TestTheEarliestPendingAppendIsTheOldestStampNotYetStored fails if a
// segment's stamp is not pending while the flush that took it is between its
// stamp and the insert that stores it, if a newer flush moves the oldest
// pending stamp, or if a stamp stays pending once the store has it: a reader
// caps its range below this, and a line stamped before that cap but stored
// after it would be named by no pointer at all. It breaks if flushBuffer
// stamps a segment outside beginAppend, and if endAppend drops the wrong
// stamp.
func TestTheEarliestPendingAppendIsTheOldestStampNotYetStored(t *testing.T) {
	runParallel(t)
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

	manager.buffer.AddWords(spokenWord("the first line"))
	first := make(chan error, 1)
	go func() { first <- manager.flushBuffer() }()
	<-entered
	oldest := manager.EarliestPendingAppend()
	if oldest.IsZero() {
		t.Fatal("nothing is pending while a flush is between its stamp and its insert")
	}

	manager.buffer.AddWords(spokenWord("the second line"))
	second := make(chan error, 1)
	go func() { second <- manager.flushBuffer() }()
	<-entered
	if again := manager.EarliestPendingAppend(); !again.Equal(oldest) {
		t.Errorf("a newer flush moved the oldest pending stamp from %s to %s",
			oldest.Format(time.RFC3339Nano), again.Format(time.RFC3339Nano))
	}

	close(release)
	if err := <-first; err != nil {
		t.Fatalf("the held flush: %v", err)
	}
	if err := <-second; err != nil {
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
	runParallel(t)
	store := &appendRefusingStore{storeMock: newStoreMock(), err: errors.New("the card is full")}
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	manager.buffer.AddWords(spokenWord("a line the store refuses"))
	if err := manager.flushBuffer(); err == nil {
		t.Fatal("control: the refusing store took the segment")
	}
	if at := manager.EarliestPendingAppend(); !at.IsZero() {
		t.Errorf("the refused segment left %s pending; want the zero time", at.Format(time.RFC3339Nano))
	}
}
