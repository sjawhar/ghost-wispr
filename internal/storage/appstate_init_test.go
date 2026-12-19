package storage

import (
	"path/filepath"
	"testing"
)

// TestInitAppStateKeepsTheFirstValue fails if InitAppState replaces a value
// the key already holds, or does not answer the value the key holds: two
// callers that both found the key unset would then keep different values.
func TestInitAppStateKeepsTheFirstValue(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "unit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if got, err := store.InitAppState("unit_key", "first"); err != nil || got != "first" {
		t.Fatalf("InitAppState on an unset key = %q, %v; want first", got, err)
	}
	if got, err := store.InitAppState("unit_key", "second"); err != nil || got != "first" {
		t.Fatalf("InitAppState on a set key = %q, %v; want the stored first", got, err)
	}
	if got, ok, err := store.GetAppState("unit_key"); err != nil || !ok || got != "first" {
		t.Fatalf("GetAppState = %q, %t, %v; want first", got, ok, err)
	}
}
