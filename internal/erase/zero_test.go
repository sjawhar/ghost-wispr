package erase

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestZeroOverwritesAFileAnotherProgramRemoved fails if Zero leaves any of
// the content of a file that another program unlinked plainly, as SQLite
// unlinks a database's write-ahead log, readable through a descriptor opened
// before; or if it gives the file a name. Its control, the same file left
// alone after the unlink, still holds its content: an unlink alone frees the
// blocks with the bytes in them.
func TestZeroOverwritesAFileAnotherProgramRemoved(t *testing.T) {
	for _, zeroed := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "ledger.db-wal")
		if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if zeroed {
			if err := Zero(f); err != nil {
				t.Fatal(err)
			}
		}
		left, err := io.ReadAll(io.NewSectionReader(f, 0, int64(len(secret))))
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case zeroed && (len(left) != len(secret) || len(bytes.Trim(left, "\x00")) != 0):
			t.Errorf("after Zero the file holds %q; want %d zero bytes", left, len(secret))
		case !zeroed && string(left) != secret:
			t.Errorf("the control, a file only unlinked, holds %q; want its content still there", left)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("Zero gave the removed file its name back: %v", err)
		}
	}
}
