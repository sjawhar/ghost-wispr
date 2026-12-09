package main

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/drive/v3"

	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// The recordings tests' rate: one marker block is 1600 samples.
const recordingsRate = 16000

// markedBlocks is the test recording's PCM16 LE mono at recordingsRate, of
// the marker blocks blocks, in order.
func markedBlocks(blocks ...int) []byte {
	per := int(markerBlock.Seconds() * recordingsRate)
	pcm := make([]byte, 0, 2*per*len(blocks))
	for _, b := range blocks {
		for range per {
			pcm = binary.LittleEndian.AppendUint16(pcm, uint16(markerValue(b)))
		}
	}
	return pcm
}

// span is the blocks from first to last.
func span(first, last int) []int {
	var blocks []int
	for b := first; b <= last; b++ {
		blocks = append(blocks, b)
	}
	return blocks
}

// silent is n silent blocks, as timelineBlocks reads them.
func silent(n int) []int { return slices.Repeat([]int{-1}, n) }

// timelineBlocks reads the whole of a's timeline through its reader, a
// block at a time, and gives the marker block each holds at its middle,
// -1 for silence.
func timelineBlocks(t *testing.T, a *roomAudio) []int {
	t.Helper()
	if a.rate != recordingsRate {
		t.Fatalf("the room audio is at %d Hz, want %d", a.rate, recordingsRate)
	}
	r := a.reader()
	defer r.close()
	per := int(markerBlock.Seconds() * recordingsRate)
	buf := make([]int16, per)
	var blocks []int
	for at := 0; at < a.length; at += per {
		if err := r.samples(at, buf); err != nil {
			t.Fatal(err)
		}
		b := markerOf(buf[per/2])
		if buf[per/2] == 0 {
			b = -1
		}
		blocks = append(blocks, b)
	}
	return blocks
}

// recordingsUnit is a unit's database and audio folder, and the store that
// writes the test's sessions into it; close it before the replay reads it.
type recordingsUnit struct {
	dbPath, audioDir, scratch string
	store                     *storage.SQLiteStore
}

func newRecordingsUnit(t *testing.T) *recordingsUnit {
	t.Helper()
	dir := t.TempDir()
	store, err := storage.NewSQLiteStore(filepath.Join(dir, "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	audioDir := filepath.Join(dir, "audio")
	if err := os.MkdirAll(audioDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return &recordingsUnit{dbPath: filepath.Join(dir, "ghost-wispr.db"), audioDir: audioDir, scratch: t.TempDir(), store: store}
}

// session makes session id, started at startedAt, with one segment, and
// ends it naming the recording audioPath.
func (u *recordingsUnit) session(t *testing.T, id string, startedAt time.Time, audioPath string) {
	t.Helper()
	if err := u.store.CreateSession(id, startedAt); err != nil {
		t.Fatal(err)
	}
	if err := u.store.AppendSegment(id, transcribe.Segment{Text: "Wispr, what is new?", StartTime: 1, EndTime: 2, Timestamp: startedAt.Add(2 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := u.store.EndSession(id, startedAt.Add(time.Minute), audioPath, ""); err != nil {
		t.Fatal(err)
	}
}

// record saves pcm as session id's recording in the unit's audio folder, as
// the recorder saves it (WAV), and returns the name the unit's audio_path
// gives it: relative to the unit's working directory.
func (u *recordingsUnit) record(t *testing.T, id string, pcm []byte) string {
	t.Helper()
	saved := recordSession(t, t.TempDir(), id, pcm, recordingsRate, false)
	if err := os.Rename(saved, filepath.Join(u.audioDir, filepath.Base(saved))); err != nil {
		t.Fatal(err)
	}
	return filepath.Join("data", "audio", filepath.Base(saved))
}

// roomAudioOf reads session id's room audio as the replay does, with drive
// as its Drive (nil: none).
func (u *recordingsUnit) roomAudioOf(t *testing.T, id string, drive deletionRecordingSource) (*roomAudio, string) {
	t.Helper()
	if err := u.store.Close(); err != nil {
		t.Fatal(err)
	}
	session, err := loadReplaySession(id, u.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	env := &roomEnv{dbPath: u.dbPath, audioDir: u.audioDir, scratch: u.scratch, openDrive: func(context.Context) (deletionRecordingSource, error) {
		if drive == nil {
			return nil, errors.New("the test has no Drive")
		}
		return drive, nil
	}}
	a, why, err := sessionRoomAudio(t.Context(), session, "", env)
	if err != nil {
		t.Fatal(err)
	}
	return a, why
}

// cut records that a segment deletion cut start to end seconds out of the
// recording audioPath of session id, its splice complete or not.
func (u *recordingsUnit) cut(t *testing.T, id, audioPath string, start, end float64, complete bool) {
	t.Helper()
	if _, err := u.store.DB().Exec(`INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, splice_complete, deleted_at)
		VALUES (?, ?, ?, ?, 'before', 'after', ?, ?)`, id, audioPath, start, end, complete, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}

// TestACutRecordingPlaysOnItsUncutTimes fails if a recording that segment
// deletions cut does not play each of its stretches where it was recorded,
// with silence where each cut was: the cuts' times are the recording's as it
// was just before each, so they are put back from the last to the first. It
// fails if a cut still waiting for its splice is not refused: the recording
// may or may not hold it yet.
func TestACutRecordingPlaysOnItsUncutTimes(t *testing.T) {
	u := newRecordingsUnit(t)
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	// 20 s were recorded, blocks 0 to 199. The first cut took 3 s to 4 s
	// (blocks 30 to 39); the second, 10 s to 11 s of what was left: blocks
	// 110 to 119 as recorded.
	audioPath := u.record(t, "S1", markedBlocks(slices.Concat(span(0, 29), span(40, 109), span(120, 199))...))
	u.session(t, "S1", at, audioPath)
	u.cut(t, "S1", audioPath, 3, 4, true)
	u.cut(t, "S1", audioPath, 10, 11, true)
	a, why := u.roomAudioOf(t, "S1", nil)
	if why != "" {
		t.Fatalf("refused: %s", why)
	}
	want := slices.Concat(span(0, 29), silent(10), span(40, 109), silent(10), span(120, 199))
	if got := timelineBlocks(t, a); !slices.Equal(got, want) {
		t.Fatalf("the timeline reads blocks\n%v\nwant\n%v", got, want)
	}
	if !a.startedAt.Equal(at) {
		t.Errorf("the timeline starts at %v, want the session's start %v", a.startedAt, at)
	}

	t.Run("a cut waiting for its splice", func(t *testing.T) {
		u := newRecordingsUnit(t)
		audioPath := u.record(t, "S2", markedBlocks(span(0, 49)...))
		u.session(t, "S2", at, audioPath)
		u.cut(t, "S2", audioPath, 1, 2, false)
		if _, why := u.roomAudioOf(t, "S2", nil); !strings.Contains(why, "splice") {
			t.Fatalf("refused with %q, want the pending splice named", why)
		}
	})
}

// TestAMergedSessionPlaysEachSourcesRecording fails if a merged session does
// not play each of its sources' recordings from that source's start, with
// silence between them.
func TestAMergedSessionPlaysEachSourcesRecording(t *testing.T) {
	u := newRecordingsUnit(t)
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	u.session(t, "S1", at, u.record(t, "S1", markedBlocks(span(0, 29)...)))
	u.session(t, "S2", at.Add(10*time.Second), u.record(t, "S2", markedBlocks(span(100, 129)...)))
	if err := u.store.MergeSessions("M", []string{"S2", "S1"}, at, at.Add(13*time.Second)); err != nil {
		t.Fatal(err)
	}
	a, why := u.roomAudioOf(t, "M", nil)
	if why != "" {
		t.Fatalf("refused: %s", why)
	}
	if want := slices.Concat(span(0, 29), silent(70), span(100, 129)); !slices.Equal(timelineBlocks(t, a), want) {
		t.Fatalf("the timeline reads blocks\n%v\nwant\n%v", timelineBlocks(t, a), want)
	}
}

// TestARecordingNeverSavedPlaysFromItsRawFile fails if a session whose
// recording was never saved, which keeps its raw recording, does not play
// that at the rate the unit kept for it, or plays one with no rate kept.
func TestARecordingNeverSavedPlaysFromItsRawFile(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, rate := range []int{recordingsRate, 0} {
		u := newRecordingsUnit(t)
		u.session(t, "S1", at, "")
		if err := os.WriteFile(recordingname.RawPath(u.audioDir, "S1"), markedBlocks(span(0, 19)...), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := u.store.SetSessionSampleRate("S1", rate); err != nil {
			t.Fatal(err)
		}
		a, why := u.roomAudioOf(t, "S1", nil)
		switch {
		case rate == 0 && !strings.Contains(why, "rate"):
			t.Errorf("a raw recording with no rate kept: refused with %q, want its rate named", why)
		case rate != 0 && why != "":
			t.Errorf("refused: %s", why)
		case rate != 0 && !slices.Equal(timelineBlocks(t, a), span(0, 19)):
			t.Errorf("the raw recording reads blocks %v, want 0 to 19", timelineBlocks(t, a))
		}
	}
}

// TestARemovedRecordingIsReadFromDrive fails if a synced session whose
// recording the unit's GC removed does not play it from its Drive folder,
// read into the replay's scratch folder and nowhere in the unit's; or if a
// session whose recording is neither on the unit nor in a Drive folder is
// not refused, saying so.
func TestARemovedRecordingIsReadFromDrive(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	u := newRecordingsUnit(t)
	audioPath := u.record(t, "S1", markedBlocks(span(0, 19)...))
	local := filepath.Join(u.audioDir, filepath.Base(audioPath))
	wav, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	u.session(t, "S1", at, audioPath)
	// The GC removed the recording once Drive held a copy.
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	if _, err := u.store.DB().Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = ?, gdrive_folder_id = 'folder-1', sync_state = ?, sync_status = ? WHERE id = 'S1'`,
		at.Add(time.Hour).Format(time.RFC3339Nano), storage.SyncStateSynced, storage.SyncSynced); err != nil {
		t.Fatal(err)
	}
	name := recordingname.FileName(local)
	fake := &deletionDriveFake{files: []*drive.File{{Name: name, MimeType: "audio/wav"}}, downloads: map[string][]byte{name: wav}}
	a, why := u.roomAudioOf(t, "S1", fake)
	if why != "" {
		t.Fatalf("refused: %s", why)
	}
	if !slices.Equal(timelineBlocks(t, a), span(0, 19)) {
		t.Errorf("the Drive copy reads blocks %v, want 0 to 19", timelineBlocks(t, a))
	}
	if len(a.files) != 1 || filepath.Dir(a.files[0].path) != u.scratch || !slices.Equal(fake.downloaded, []string{name}) {
		t.Errorf("read %+v, downloaded %v; want the one recording, downloaded into the scratch folder %s", a.files, fake.downloaded, u.scratch)
	}
	if entries, err := os.ReadDir(u.audioDir); err != nil || len(entries) != 0 {
		t.Errorf("the unit's audio folder holds %v (%v); want it left empty", entries, err)
	}

	t.Run("kept neither on the unit nor in Drive", func(t *testing.T) {
		u := newRecordingsUnit(t)
		audioPath := u.record(t, "S2", markedBlocks(span(0, 9)...))
		if err := os.Remove(filepath.Join(u.audioDir, filepath.Base(audioPath))); err != nil {
			t.Fatal(err)
		}
		u.session(t, "S2", at, audioPath)
		if _, why := u.roomAudioOf(t, "S2", nil); !strings.Contains(why, "neither on the unit nor in a Drive folder") {
			t.Fatalf("refused with %q, want it said that the recording is kept neither on the unit nor in a Drive folder", why)
		}
	})
}
