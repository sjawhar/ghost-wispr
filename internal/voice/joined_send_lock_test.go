package voice

import "testing"

// TestASendLockStaysWhileAnotherSenderHoldsIt fails if an agent's send lock
// is dropped while a second sender of that agent still holds it or waits for
// it, or if two senders of one agent get two locks. A lock dropped too soon
// lets a third sender make a lock of its own and send beside the second, and
// two senders of one agent write one flight over the other (sendAgent). The
// control is the same lock dropped once the last of its senders is done.
func TestASendLockStaysWhileAnotherSenderHoldsIt(t *testing.T) {
	runParallel(t)
	r := NewJoinedAgents(&JoinedAgentsConfig{Logf: t.Logf})
	first := r.senderOf("a1")
	second := r.senderOf("a1")
	if first != second {
		t.Fatal("two senders of a1 got two send locks")
	}
	// The first sender has held the lock, sent and given it back, which
	// the second waited for all that time (sendAgent gives the lock back
	// before it releases its count).
	r.releaseSender("a1", first)
	if held, _ := sendLocks(r, "a1"); !held {
		t.Fatal("the send lock of a1 was dropped when its first sender gave it up, while a second sender waited for it")
	}
	third := r.senderOf("a1")
	if third != second {
		t.Fatal("a third sender of a1 got a lock of its own while the second still held one")
	}
	r.releaseSender("a1", second)
	r.releaseSender("a1", third)
	if held, all := sendLocks(r, "a1"); held || all != 0 {
		t.Errorf("control: once every sender of a1 is done the roster holds a send lock for a1: %t, and %d in all; want none", held, all)
	}
}
