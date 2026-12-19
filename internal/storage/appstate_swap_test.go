package storage

import (
	"path/filepath"
	"testing"
)

// TestSwapAppStateReplacesOnlyWhatTheCallerRead fails if SwapAppState does not
// store its value under an unset key or one holding old, replaces any other
// value, or does not answer the value the key holds: two callers that read the
// same unset or old value would then keep different values.
func TestSwapAppStateReplacesOnlyWhatTheCallerRead(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "unit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, step := range []struct{ old, value, want string }{
		{"", "first", "first"},      // unset: stored
		{"", "second", "first"},     // set, and not to "": kept
		{"other", "third", "first"}, // set to another value than the caller read: kept
		{"first", "fourth", "fourth"},
	} {
		if got, err := store.SwapAppState("unit_key", step.old, step.value); err != nil || got != step.want {
			t.Fatalf("SwapAppState(old %q, %q) = %q, %v; want %q", step.old, step.value, got, err, step.want)
		}
	}
	if got, ok, err := store.GetAppState("unit_key"); err != nil || !ok || got != "fourth" {
		t.Fatalf("GetAppState = %q, %t, %v; want fourth", got, ok, err)
	}
}
