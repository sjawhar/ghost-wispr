package gdrive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"

	"github.com/sjawhar/ghost-wispr/internal/erase"
)

// partialDownload lists a folder holding recording.mp3 and answers its
// download with part of the recording, then a read that fails. Before it
// fails, it opens the partial copy the download wrote beside its
// destination in dir, and keeps it in held, as a reader of the device's
// blocks could.
type partialDownload struct {
	dir  string
	part []byte
	held *os.File
}

func (d *partialDownload) RoundTrip(r *http.Request) (*http.Response, error) {
	body := io.NopCloser(strings.NewReader(`{"files":[{"id":"rec-1","name":"recording.mp3","mimeType":"audio/mpeg"}]}`))
	if r.URL.Query().Get("alt") == "media" {
		body = io.NopCloser(io.MultiReader(bytes.NewReader(d.part), readerFunc(d.fail)))
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: body, Request: r}, nil
}

func (d *partialDownload) fail([]byte) (int, error) {
	if d.held == nil {
		if partial, _ := filepath.Glob(filepath.Join(d.dir, ".download-*")); len(partial) == 1 {
			d.held, _ = os.Open(partial[0])
		}
	}
	return 0, errors.New("the connection broke")
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestAFailedDownloadsPartialCopyIsDiscardedAsAsked fails if a download
// that fails part way leaves the part of the recording it copied in the
// partial copy's blocks when its caller asked for it to be erased
// (DownloadRecordingDiscarding, as the replay asks), or if DownloadRecording
// does other than unlink it, as the unit's segment deletions do. Either way
// no partial copy keeps a name. The instrument's check: the partial copy,
// held open before the failure, held the recording's bytes.
func TestAFailedDownloadsPartialCopyIsDiscardedAsAsked(t *testing.T) {
	part := bytes.Repeat([]byte("original audio bytes of a meeting "), 64)
	for _, c := range []struct {
		name   string
		erased bool
	}{
		{"the caller erases it", true},
		{"control: DownloadRecording unlinks it", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			wire := &partialDownload{dir: dir, part: part}
			svc, err := drive.NewService(context.Background(), option.WithEndpoint("https://drive.example/drive/v3/"), option.WithHTTPClient(&http.Client{Transport: wire}))
			if err != nil {
				t.Fatal(err)
			}
			s := &Syncer{service: svc, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			destination := filepath.Join(dir, "recording.mp3")
			if c.erased {
				err = s.DownloadRecordingDiscarding(context.Background(), "folder", "recording.mp3", destination, erase.Remove)
			} else {
				err = s.DownloadRecording(context.Background(), "folder", "recording.mp3", destination)
			}
			if err == nil {
				t.Fatal("the download succeeded; want it to fail part way")
			}
			if wire.held == nil {
				t.Fatal("no partial copy was open when the download failed: the test cannot see its blocks")
			}
			defer func() { _ = wire.held.Close() }()
			left, err := io.ReadAll(io.NewSectionReader(wire.held, 0, int64(len(part))))
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case len(left) != len(part):
				t.Fatalf("the partial copy holds %d bytes; want the %d the download copied", len(left), len(part))
			case c.erased && len(bytes.Trim(left, "\x00")) != 0:
				t.Errorf("the partial copy holds %d bytes not zero once it is gone; want it erased", len(bytes.Trim(left, "\x00")))
			case !c.erased && !bytes.Equal(left, part):
				t.Errorf("DownloadRecording rewrote the partial copy; want it unlinked, as the unit's restores unlink theirs")
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Errorf("the download left %v in its folder (%v)", entries, err)
			}
		})
	}
}
