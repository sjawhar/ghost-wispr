package storage

import (
	"path/filepath"
	"testing"
	"time"
)

// TestTheEnvoyNativeRecordOutlivesAReopen fails if an answer or the session
// mail state written to the store is not there on a new handle of the same
// file, if a second answer for the same item replaces the first, if the
// confirmed list time goes back, or if a prune deletes a Never or a recent
// Handled. Its controls: an item given again at another time has no answer,
// and an old Handled is deleted.
func TestTheEnvoyNativeRecordOutlivesAReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ghost-wispr.db")
	store := newStoreAt(t, path)
	const session = "01a2a80a-e8ad-7241-9081-1218b905fe01"
	first := time.UnixMilli(1_800_000_000_000)
	if err := store.SaveEnvoyNativeMail(session, `{"format":1}`, first); err != nil {
		t.Fatal(err)
	}
	old := first.Add(-100 * time.Hour)
	for _, a := range []struct {
		kind, item, answer string
		givenAt            uint64
		at                 time.Time
	}{
		{"message", "m1", EnvoyNativeHandled, 0, first},
		{"message", "m1", EnvoyNativeNever, 0, first},
		{"message", "m2", EnvoyNativeNever, 0, old},
		{"gap", "g1", EnvoyNativeHandled, 0, old},
	} {
		if err := store.RecordEnvoyNativeAnswer(session, a.kind, a.item, a.givenAt, a.answer, a.at, first.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SaveEnvoyNativeMail(session, `{"format":1,"follows":["a"]}`, first.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = newStoreAt(t, path)
	state, confirmed, ok, err := store.EnvoyNativeMail(session)
	if err != nil || !ok || state != `{"format":1,"follows":["a"]}` {
		t.Fatalf("the mail state after the reopen is %q (%v, %v)", state, ok, err)
	}
	if want := first.Add(time.Minute); !confirmed.Equal(want) {
		t.Errorf("the confirmed list time is %s, want the newest written, %s", confirmed, want)
	}
	if answer, ok, err := store.EnvoyNativeAnswer("message", "m1", 0); err != nil || !ok || answer != EnvoyNativeHandled {
		t.Errorf("m1's answer is %q (%v, %v), want the first one, handled", answer, ok, err)
	}
	if _, ok, err := store.EnvoyNativeAnswer("message", "m1", 7); err != nil || ok {
		t.Errorf("m1 given again at 7 has an answer (%v, %v), want none", ok, err)
	}
	n, err := store.PruneEnvoyNativeAnswers(first.Add(-96 * time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("the prune deleted %d answers (%v), want the old handled gap alone", n, err)
	}
	if _, ok, _ := store.EnvoyNativeAnswer("gap", "g1", 0); ok {
		t.Error("the old handled gap is still recorded after the prune")
	}
	if answer, ok, _ := store.EnvoyNativeAnswer("message", "m2", 0); !ok || answer != EnvoyNativeNever {
		t.Errorf("the old never of m2 is %q (%v) after the prune, want kept", answer, ok)
	}
}
