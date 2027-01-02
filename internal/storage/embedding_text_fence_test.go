package storage

import (
	"database/sql"
	"errors"
	"maps"
	"path/filepath"
	"testing"
	"time"
)

// TestAnIndexWritesOnlyWhileTheSessionHasItsTextAtItsGeneration fails if an
// index run's chunk write, or its removal of the chunks past its text's end,
// is made once the session's canonical transcript is no longer the text the
// run read, or once its transcript generation is no longer the one the run
// read with that text (a deletion), the text being the same; or if either
// refusal does not return sql.ErrNoRows, which tells the run to read the text
// again. The first case is the control: a run of the session's text at its
// generation writes, and a removal with nothing left to remove returns nil.
func TestAnIndexWritesOnlyWhileTheSessionHasItsTextAtItsGeneration(t *testing.T) {
	runParallel(t)
	const read = "alpha bravo charlie delta"
	for _, tc := range []struct {
		name   string
		change string // the statement run after the index read its text; "" for none
		writes bool
	}{
		{"the session still has the text at the generation", "", true},
		{"the session's text changed", `UPDATE sessions SET canonical_transcript = 'echo foxtrot golf' WHERE id = 's'`, false},
		{"the session's generation moved and its text did not", `UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's'`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "fence.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if err := store.CreateSession("s", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.Exec(`UPDATE sessions SET canonical_transcript = ? WHERE id = 's'`, read); err != nil {
				t.Fatal(err)
			}
			text := IndexedText{Transcript: read}
			if err := store.db.QueryRow(`SELECT deletion_generation FROM sessions WHERE id = 's'`).Scan(&text.Generation); err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				if err := store.StoreEmbeddingAtText("s", i, []float32{1}, "before", "model", text); err != nil {
					t.Fatalf("store chunk %d before the change: %v", i, err)
				}
			}
			if tc.change != "" {
				if _, err := store.db.Exec(tc.change); err != nil {
					t.Fatal(err)
				}
			}

			storeErr := store.StoreEmbeddingAtText("s", 0, []float32{2}, "after", "model", text)
			removeErr := store.DeleteEmbeddingChunksAtOrAfterText("s", 1, text)
			embeddings, err := store.GetEmbeddings("s")
			if err != nil {
				t.Fatal(err)
			}
			got := map[int]string{}
			for _, e := range embeddings {
				got[e.ChunkIndex] = e.TextHash
			}
			want := map[int]string{0: "before", 1: "before", 2: "before"}
			if tc.writes {
				want = map[int]string{0: "after"}
				if storeErr != nil {
					t.Fatalf("a chunk write of the session's text at its generation: %v", storeErr)
				}
				if removeErr != nil {
					t.Fatalf("a removal of the chunks past chunk 0 of the session's text at its generation: %v", removeErr)
				}
				if err := store.DeleteEmbeddingChunksAtOrAfterText("s", 1, text); err != nil {
					t.Fatalf("a removal with nothing left to remove, of the session's text at its generation, returned %v; want nil", err)
				}
			} else {
				if !errors.Is(storeErr, sql.ErrNoRows) {
					t.Fatalf("a chunk write after the change returned %v; want sql.ErrNoRows", storeErr)
				}
				if !errors.Is(removeErr, sql.ErrNoRows) {
					t.Fatalf("a removal of the chunks past chunk 0 after the change returned %v; want sql.ErrNoRows", removeErr)
				}
			}
			if !maps.Equal(got, want) {
				t.Fatalf("the session has chunks %v; want %v", got, want)
			}
		})
	}
}
