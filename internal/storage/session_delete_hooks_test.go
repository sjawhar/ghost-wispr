package storage

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"
)

// TestEverySessionDeleteHoldsTheVoiceAndTellsItAtTheCommit fails if one of the two
// deletes of a session does not hold it, and each session merged into it, while their
// rows still exist, or does not tell which are deleted once they are gone, before it
// erases them from the log and the backup, which can take seconds. A delete that fails
// tells nothing. Each delete lets go of its hold once, at its end.
func TestEverySessionDeleteHoldsTheVoiceAndTellsItAtTheCommit(t *testing.T) {
	runParallel(t)
	const merged = "20261229120000-merged"
	want := []string{"20261229120000", merged, "20261229120100"}
	slices.Sort(want)
	for _, path := range []struct {
		name string
		do   func(*SQLiteStore, string) error
	}{
		{"a person's", func(s *SQLiteStore, _ string) error {
			_, err := s.DeleteSession(merged, "")
			return err
		}},
		{"the GC's", func(s *SQLiteStore, audioPath string) error {
			_, deleted, err := s.DeleteEndedSessionAndSources(merged, audioPath, "")
			if err == nil && !deleted {
				return errors.New("the GC may not delete this session")
			}
			return err
		}},
	} {
		for _, fails := range []bool{false, true} {
			name := path.name + " delete"
			if fails {
				name += " that fails"
			}
			t.Run(name, func(t *testing.T) {
				store := newTestSQLiteStore(t)
				auditedSession(t, store, "20261229120000", false, 1, 1)
				auditedSession(t, store, "20261229120100", false, 1, 1)
				started := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
				if err := store.MergeSessions(merged, []string{"20261229120000", "20261229120100"}, started, started.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				if err := store.UpdateRefinementAtGeneration(merged, "", RefinementCompleted, "", 0); err != nil {
					t.Fatal(err)
				}
				syncTo(t, store, merged, SyncStateSynced, "folder", 0, "")
				session, err := store.GetSession(merged)
				if err != nil {
					t.Fatal(err)
				}
				if fails {
					if _, err := store.DB().Exec(`CREATE TRIGGER no_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'no delete'); END`); err != nil {
						t.Fatal(err)
					}
				}
				owed := func() bool {
					err := store.DB().QueryRow(`SELECT 1 FROM app_state WHERE key = ?`, owedEraseKey).Scan(new(int))
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						t.Fatal(err)
					}
					return err == nil
				}
				var steps []string
				step := func(name string, ids []string, gone bool) {
					steps = append(steps, name)
					if got := slices.Sorted(slices.Values(ids)); !slices.Equal(got, want) {
						t.Errorf("%s: the sessions %q, want %q", name, got, want)
					}
					for _, id := range want {
						if _, err := store.GetSession(id); (err != nil) != gone {
							t.Errorf("%s: session %s is gone: %v, want %v", name, id, err != nil, gone)
						}
					}
					if owed() != gone {
						t.Errorf("%s: an erase from the log and the backup is still to come: %v, want %v", name, !gone, gone)
					}
				}
				store.SetSessionDeleteHooks(func(ids []string) func() {
					step("hold", ids, false)
					return func() { steps = append(steps, "release") }
				}, func(ids []string) { step("deleted", ids, true) })

				err = path.do(store, session.AudioPath)
				wantSteps := []string{"hold", "deleted", "release"}
				if fails {
					wantSteps = []string{"hold", "release"}
				}
				if (err != nil) != fails {
					t.Fatalf("control: the delete returned %v, want an error: %v", err, fails)
				}
				if owed() {
					t.Error("control: the delete returned before it erased the sessions from the log and the backup")
				}
				if !slices.Equal(steps, wantSteps) {
					t.Errorf("the delete's steps were %q, want %q", steps, wantSteps)
				}
			})
		}
	}
}

// TestADeleteThatCannotReadTheMergedSessionsHoldsNothing fails if a delete goes on when
// the store cannot read which sessions are merged into its session: it would hold the
// session alone, and a function of a merged one could start after the delete.
func TestADeleteThatCannotReadTheMergedSessionsHoldsNothing(t *testing.T) {
	runParallel(t)
	const id = "20261229120000"
	store := newTestSQLiteStore(t)
	auditedSession(t, store, id, false, 1, 1)
	held := 0
	store.SetSessionDeleteHooks(func([]string) func() {
		held++
		return func() {}
	}, func(ids []string) { t.Errorf("the voice was told that %q are deleted", ids) })
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteSession(id, ""); err == nil {
		t.Error("a person's delete returned no error")
	}
	if _, _, err := store.DeleteEndedSessionAndSources(id, "/audio/"+id+".mp3", ""); err == nil {
		t.Error("the GC's delete returned no error")
	}
	if held != 0 {
		t.Errorf("the deletes held sessions %d times, want 0", held)
	}
}
