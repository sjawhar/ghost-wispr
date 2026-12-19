package envoy

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func TestLoadStateKeepsIDAndResumeAcrossStarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit.db")
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	first, err := LoadEnvoyState(store)
	if err != nil {
		t.Fatal(err)
	}
	if ValidSessionID(first.SessionID) != nil || first.Resume != nil {
		t.Fatalf("first start = %+v", first)
	}
	if err := first.SaveResume(ResumePoint{StreamID: "stream-A", Seq: 41}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	second, err := LoadEnvoyState(store)
	if err != nil {
		t.Fatal(err)
	}
	if second.SessionID != first.SessionID {
		t.Errorf("session id changed across starts: %q then %q", first.SessionID, second.SessionID)
	}
	if second.Resume == nil || *second.Resume != (ResumePoint{StreamID: "stream-A", Seq: 41}) {
		t.Errorf("resume point = %+v", second.Resume)
	}
}

// racingState is an AppState whose every read answers what read holds, as two
// callers that read before either wrote both see it, and whose SwapAppState
// answers the value another caller stored first, after checking it was asked
// to replace exactly what was read.
type racingState struct {
	t      *testing.T
	read   *string // nil: the key is unset
	winner string
	set    []string
}

func (s *racingState) GetAppState(string) (string, bool, error) {
	if s.read == nil {
		return "", false, nil
	}
	return *s.read, true, nil
}
func (s *racingState) SetAppState(_, value string) error {
	s.set = append(s.set, value)
	return nil
}
func (s *racingState) SwapAppState(_, old, _ string) (string, error) {
	want := ""
	if s.read != nil {
		want = *s.read
	}
	if old != want {
		s.t.Errorf("SwapAppState replaces %q, want what was read, %q", old, want)
	}
	return s.winner, nil
}

// TestTwoLoadsThatBothFoundNoSessionIDGetTheStoredOne fails if a load that
// found no session id, or an invalid one, keeps an id of its own instead of
// the one another load stored first: the voice would register under one id
// while the broker token acts as the other, and the hub refuses that.
func TestTwoLoadsThatBothFoundNoSessionIDGetTheStoredOne(t *testing.T) {
	const winner = "6f9619ff-8b86-4d01-b42d-00cf4fc964ff"
	invalid := "not a session id"
	for name, read := range map[string]*string{"unset": nil, "invalid": &invalid} {
		state := &racingState{t: t, read: read, winner: winner}
		id, err := LoadSessionID(state)
		if err != nil {
			t.Fatal(err)
		}
		if id != winner || len(state.set) != 0 {
			t.Fatalf("%s: LoadSessionID = %q after setting %q, want the stored %q and no overwrite", name, id, state.set, winner)
		}
	}

	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "unit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const loads = 8
	ids := make([]string, loads)
	var group sync.WaitGroup
	for i := range loads {
		group.Go(func() {
			id, loadErr := LoadSessionID(store)
			ids[i] = id
			if loadErr != nil {
				t.Error(loadErr)
			}
		})
	}
	group.Wait()
	stored, err := LoadSessionID(store)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if id != stored {
			t.Errorf("load %d got %q, want the stored %q", i, id, stored)
		}
	}
}
