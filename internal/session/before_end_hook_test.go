package session

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestTheBeforeEndHookRunsBetweenTheCaptureStopAndTheClearingWrite fails if
// the hook SetBeforeSessionEndHook sets runs before the session's capture
// stops, after the end's clearing write, or with the manager's lock held: a
// wait in it would hold the recording open, come after the write it must
// precede, or stop every call into the manager while it waits.
func TestTheBeforeEndHookRunsBetweenTheCaptureStopAndTheClearingWrite(t *testing.T) {
	t.Parallel()
	store := &orderedStore{storeMock: newStoreMock()}
	recorder := &recorderMock{}
	recorder.endHook = func() { store.note("capture stop") }
	manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
	var hooked string
	manager.SetBeforeSessionEndHook(func(id string) {
		hooked = id
		// A call into the manager, as a loop write the hook waits for makes.
		manager.ActiveSession()
		store.note("before end")
	})
	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- manager.ForceEndSession(context.Background()) }()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the end did not return: its hook waits for the manager's own lock")
	}
	if hooked != id {
		t.Errorf("the hook ran for session %q, want %q", hooked, id)
	}
	if got, want := store.order(), []string{"capture stop", "before end", "end"}; !slices.Equal(got, want) {
		t.Fatalf("the end ran %v, want %v", got, want)
	}
}
