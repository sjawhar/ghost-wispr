package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/api/drive/v3"

	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// cutGuard is the unit's ledger in the given-up download test: every
// recording was cut, its latest hash hash.
type cutGuard struct{ hash string }

func (g cutGuard) LatestRecordingSHA256(string) (string, bool, error) { return g.hash, true, nil }

func (cutGuard) RefinementRecordingSources(string) ([]storage.RefinementRecordingSource, error) {
	return nil, nil
}

// TestAReplaysGivenUpDownloadIsErased fails if a recording the replay read
// from Drive (replayDownloads), whole or in part, is only unlinked when the
// restore gives it up, its audio left in the file's blocks: a download that
// fails part way, an earlier download given up when a later one fails, and
// a download whose hash the latest cut refuses. Each must read as zeros
// through a descriptor held on it, its name gone. Its control, the unit's
// own restore (a source that is no replayDownloads), unlinks the same
// copies with their bytes in place: a segment deletion zeroes no whole
// recording.
func TestAReplaysGivenUpDownloadIsErased(t *testing.T) {
	recording := bytes.Repeat([]byte("original audio bytes of a meeting "), 512)
	for _, c := range []struct {
		name       string
		recordings int
		fail       bool
		guard      recordingRestoreGuard
	}{
		{"a download that fails part way", 1, true, noCutsGuard{}},
		{"an earlier download given up when a later one fails", 2, true, noCutsGuard{}},
		{"a download the latest cut's hash refuses", 1, false, cutGuard{hash: "the-latest-cut"}},
	} {
		for _, replay := range []bool{true, false} {
			name := c.name
			if !replay {
				name = "control, the unit's restore: " + name
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				source := &keptDownload{deletionDriveFake: &deletionDriveFake{downloads: map[string][]byte{}}}
				for i := range c.recordings {
					driveName := recordingname.FileName(filepath.Join(dir, fmt.Sprintf("2026113010000%d.mp3", i)))
					source.files = append(source.files, &drive.File{Name: driveName, MimeType: "audio/mpeg", Sha256Checksum: "the-latest-cut"})
					source.downloads[driveName] = recording
					if c.fail {
						source.failName = driveName
					}
				}
				var from deletionRecordingSource = source
				if replay {
					from = replayDownloads{source}
				}
				session := storage.Session{ID: "s1", GDriveFolderID: "folder"}
				if _, err := restoreDeletionRecordings(context.Background(), c.guard, &session, dir, from, ""); err == nil {
					t.Fatal("the restore succeeded; want it to give its downloads up")
				}
				if len(source.held) != c.recordings {
					t.Fatalf("the restore downloaded %d recordings, want %d", len(source.held), c.recordings)
				}
				for _, f := range source.held {
					left, err := io.ReadAll(io.NewSectionReader(f, 0, int64(len(recording))))
					_ = f.Close()
					switch {
					case err != nil:
						t.Fatal(err)
					case len(left) == 0:
						t.Fatalf("the copy %s held no bytes: the test cannot see its blocks", f.Name())
					case replay && len(bytes.Trim(left, "\x00")) != 0:
						t.Errorf("the copy %s holds %d bytes not zero once it is gone; want it erased", filepath.Base(f.Name()), len(bytes.Trim(left, "\x00")))
					case !replay && len(bytes.Trim(left, "\x00")) == 0:
						t.Errorf("the unit's copy %s was erased; want it only unlinked", filepath.Base(f.Name()))
					}
				}
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
					t.Errorf("the restore left %v in its folder (%v)", entries, err)
				}
			})
		}
	}
}

// partialSource is a Drive whose download, as gdrive.Syncer's, writes a
// partial copy of data beside its destination and, failing, removes it as
// its caller asks (DownloadRecordingDiscarding), or unlinks it
// (DownloadRecording). It holds the copy open in held.
type partialSource struct {
	*deletionDriveFake
	data []byte
	held *os.File
}

func (s *partialSource) DownloadRecording(ctx context.Context, folder, name, destination string) error {
	return s.DownloadRecordingDiscarding(ctx, folder, name, destination, os.Remove)
}

func (s *partialSource) DownloadRecordingDiscarding(_ context.Context, _, _, destination string, discard func(string) error) error {
	partial := filepath.Join(filepath.Dir(destination), ".download-partial.mp3")
	if err := os.WriteFile(partial, s.data, 0o600); err != nil {
		return err
	}
	var err error
	if s.held, err = os.Open(partial); err != nil {
		return err
	}
	_ = discard(partial)
	return context.Canceled
}

// TestTheReplaysDriveErasesAPartialCopy fails if the replay's Drive
// (replayDownloads) lets a source that writes its own partial copy, as
// gdrive.Syncer does, unlink it when the download fails, rather than asking
// it to erase it: the copy must read as zeros through a descriptor held on
// it. Its control, the unit's restore of the same source, unlinks it with
// its bytes in place.
func TestTheReplaysDriveErasesAPartialCopy(t *testing.T) {
	data := bytes.Repeat([]byte("original audio bytes of a meeting "), 512)
	for _, replay := range []bool{true, false} {
		t.Run(map[bool]string{true: "the replay's restore", false: "control: the unit's restore"}[replay], func(t *testing.T) {
			dir := t.TempDir()
			driveName := recordingname.FileName(filepath.Join(dir, "20261130100000.mp3"))
			source := &partialSource{deletionDriveFake: &deletionDriveFake{files: []*drive.File{{Name: driveName, MimeType: "audio/mpeg"}}}, data: data}
			var from deletionRecordingSource = source
			if replay {
				from = replayDownloads{source}
			}
			session := storage.Session{ID: "s1", GDriveFolderID: "folder"}
			if _, err := restoreDeletionRecordings(context.Background(), noCutsGuard{}, &session, dir, from, ""); err == nil {
				t.Fatal("the restore succeeded; want its download to fail")
			}
			if source.held == nil {
				t.Fatal("the source wrote no partial copy")
			}
			defer func() { _ = source.held.Close() }()
			left, err := io.ReadAll(io.NewSectionReader(source.held, 0, int64(len(data))))
			switch {
			case err != nil:
				t.Fatal(err)
			case len(left) != len(data):
				t.Fatalf("the partial copy holds %d bytes; want %d: the test cannot see its blocks", len(left), len(data))
			case replay && len(bytes.Trim(left, "\x00")) != 0:
				t.Errorf("the partial copy holds %d bytes not zero once it is gone; want it erased", len(bytes.Trim(left, "\x00")))
			case !replay && !bytes.Equal(left, data):
				t.Error("the unit's partial copy was rewritten; want it only unlinked")
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Errorf("the restore left %v in its folder (%v)", entries, err)
			}
		})
	}
}
