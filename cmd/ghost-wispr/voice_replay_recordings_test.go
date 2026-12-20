package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/drive/v3"

	"github.com/sjawhar/ghost-wispr/internal/erase"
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

// keptDownload is Drive in the erase tests: each recording it downloads, it
// holds open, as a reader of the device's blocks could, so the test reads
// what the replay left in the file's blocks once its name is gone. The
// download of failName writes the first half of the recording, then fails
// as an interrupted one does.
type keptDownload struct {
	*deletionDriveFake
	failName string
	held     []*os.File
}

func (d *keptDownload) DownloadRecording(_ context.Context, _, name, destination string) error {
	d.downloaded = append(d.downloaded, name)
	data := d.downloads[name]
	if name == d.failName {
		data = data[:len(data)/2]
	}
	if err := os.WriteFile(destination, data, 0o600); err != nil {
		return err
	}
	f, err := os.Open(destination)
	if err != nil {
		return err
	}
	d.held = append(d.held, f)
	if name == d.failName {
		return context.Canceled
	}
	return nil
}

// aReplayWhoseDownloadFailsErasesItsPartialCopy fails if the part of a
// recording a replay's failed download wrote into its scratch folder is
// only unlinked when the restore gives it up, its audio left in the file's
// blocks: it must read as zeros through a descriptor held on it, and the
// replay must stop, its recording unread, and leave nothing in its
// temporary folder. The instrument's check: the held copy holds bytes.
func aReplayWhoseDownloadFailsErasesItsPartialCopy(t *testing.T) {
	replaySlot(t)
	_, recognizerURL := startFakeRecognizer(t)
	configPath, dir, _, saved := loopUnit(t, recognizerURL, startReplayDispatch(t), "")
	raw, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	name := recordingname.FileName(saved)
	source := &keptDownload{deletionDriveFake: &deletionDriveFake{files: []*drive.File{{Name: name, MimeType: "audio/wav"}}, downloads: map[string][]byte{name: raw}}, failName: name}
	if err := os.Remove(saved); err != nil {
		t.Fatal(err)
	}
	unit, err := storage.NewSQLiteStore(filepath.Join(dir, "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unit.DB().Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = ?, gdrive_folder_id = 'folder-1', sync_state = ?, sync_status = ? WHERE id = ?`,
		loopStart.Add(time.Hour).Format(time.RFC3339Nano), storage.SyncStateSynced, storage.SyncSynced, loopSession); err != nil {
		t.Fatal(err)
	}
	if err := unit.Close(); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	deps := &replayDeps{tail: time.Millisecond, loopback: newFakeLoopback(), voice: (&replayTestVoice{}).of, speak: &replayTestSpeaker{}, tempDir: tmp,
		openDrive: func(context.Context) (deletionRecordingSource, error) { return source, nil }}
	var stdout, stderr cliOutput
	code := runVoiceReplay(t.Context(), []string{"--session", loopSession, "--corpus", loopCorpus(t), "--engine", "gptlive", "--backend-model", "gpt-6-luna", "--dry-run-acts"}, configPath, deps, &stdout, &stderr)
	if len(source.held) != 1 {
		t.Fatalf("exit %d: the replay downloaded %d recordings, want 1\nstderr %s", code, len(source.held), stderr.String())
	}
	defer func() { _ = source.held[0].Close() }()
	left, err := io.ReadAll(io.NewSectionReader(source.held[0], 0, int64(len(raw))))
	switch {
	case err != nil:
		t.Fatal(err)
	case len(left) == 0:
		t.Fatal("the partial copy held no bytes: the test cannot see its blocks")
	case len(bytes.Trim(left, "\x00")) != 0:
		t.Errorf("exit %d: the replay's partial copy holds %d bytes not zero once it is gone; want it erased", code, len(bytes.Trim(left, "\x00")))
	}
	if code == 0 {
		t.Errorf("exit 0; want the replay to stop, its recording unread\nstdout %s", stdout.String())
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Errorf("the replay left %v in its temporary folder (%v)", entries, err)
	}
}

// heldFile is a file of the replay's scratch folder, held open by the test
// from while the replay ran, by its path under the folder.
type heldFile struct {
	name string
	f    *os.File
}

// holdScratch opens every regular file of the replay's scratch folders
// under tmp (replayDeps.tempDir), as a reader of the device's blocks could,
// so the test can read what the replay left in each once its name is gone.
func holdScratch(tmp string) []heldFile {
	var held []heldFile
	roots, _ := filepath.Glob(filepath.Join(tmp, "ghost-wispr-replay-*"))
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			if f, err := os.Open(path); err == nil {
				rel, _ := filepath.Rel(root, path)
				held = append(held, heldFile{name: rel, f: f})
			}
			return nil
		})
	}
	return held
}

// theReplayErasesEveryFileOfItsScratchFolder fails if a file the
// replay made in its scratch folder, a recording it read from Drive or a
// run's scratch ledger (which holds the meeting's words), its write-ahead
// log included, is only unlinked, its bytes left in the file's blocks: each
// must be overwritten with zeros and flushed before it goes (internal/erase),
// after a replay that played to its end, one stopped part way (an
// interrupt), and one that stopped before anything played; and the scratch
// folder must be gone. The unit's own recording, which the replay plays from
// its audio folder, must be left whole: the control. The instrument's
// control: erase.Remove on a file reads as zeros through a descriptor held
// open on it.
func theReplayErasesEveryFileOfItsScratchFolder(t *testing.T) {
	t.Parallel()
	_, recognizerURL := startFakeRecognizer(t)
	playThrough := loopCorpusAccepting(t, map[string]any{"say_nothing": true})
	stopBefore := writeJSON(t, "corpus.json", map[string]any{"requests": []any{
		map[string]any{"id": "1", "session": loopSession, "from": loopSegments()[1].Timestamp, "to": loopSegments()[1].Timestamp, "said": loopQuestion, "outcomes": []any{}},
	}})
	for _, c := range []struct {
		name      string
		fromDrive bool
		corpus    string
		played    bool // the voice opens, and the test holds the scratch's files then
		interrupt bool // the replay is stopped once the test holds them
	}{
		{"a replay played to its end", true, playThrough, true, false},
		{"a replay stopped part way", true, playThrough, true, true},
		{"a replay stopped before anything played", true, stopBefore, false, false},
		{"control: the unit's own recording", false, stopBefore, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			replaySlot(t)
			configPath, dir, _, saved := loopUnit(t, recognizerURL, startReplayDispatch(t), "")
			raw, err := os.ReadFile(saved)
			if err != nil {
				t.Fatal(err)
			}
			tmp := t.TempDir()
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			var mu sync.Mutex
			var held []heldFile
			v := &replayTestVoice{script: func(*replayTestConversation) {
				// The meeting's question is in the ledger once the voice
				// opens on it.
				time.Sleep(300 * time.Millisecond)
				mu.Lock()
				held = holdScratch(tmp)
				mu.Unlock()
				if c.interrupt {
					interrupt()
				}
			}}
			deps := &replayDeps{tail: 3 * time.Second, loopback: newFakeLoopback(), voice: v.of, speak: &replayTestSpeaker{}, tempDir: tmp}
			download := &keptDownload{deletionDriveFake: &deletionDriveFake{}}
			var own *os.File
			if c.fromDrive {
				name := recordingname.FileName(saved)
				download.files, download.downloads = []*drive.File{{Name: name, MimeType: "audio/wav"}}, map[string][]byte{name: raw}
				deps.openDrive = func(context.Context) (deletionRecordingSource, error) { return download, nil }
				if err := os.Remove(saved); err != nil {
					t.Fatal(err)
				}
				unit, err := storage.NewSQLiteStore(filepath.Join(dir, "ghost-wispr.db"))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := unit.DB().Exec(`UPDATE sessions SET audio_path = '', audio_removed_at = ?, gdrive_folder_id = 'folder-1', sync_state = ?, sync_status = ? WHERE id = ?`,
					loopStart.Add(time.Hour).Format(time.RFC3339Nano), storage.SyncStateSynced, storage.SyncSynced, loopSession); err != nil {
					t.Fatal(err)
				}
				if err := unit.Close(); err != nil {
					t.Fatal(err)
				}
			} else if own, err = os.Open(saved); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr cliOutput
			code := runVoiceReplay(ctx, []string{"--session", loopSession, "--corpus", c.corpus, "--engine", "gptlive", "--backend-model", "gpt-6-luna", "--dry-run-acts"}, configPath, deps, &stdout, &stderr)
			t.Logf("exit %d", code)
			mu.Lock()
			files := slices.Clone(held)
			mu.Unlock()
			for _, f := range download.held {
				files = append(files, heldFile{name: "the Drive download " + filepath.Base(f.Name()), f: f})
			}
			defer func() {
				for _, h := range files {
					_ = h.f.Close()
				}
			}()
			var names []string
			for _, h := range files {
				names = append(names, h.name)
			}
			switch {
			case c.fromDrive && len(download.held) != 1:
				t.Fatalf("the replay downloaded %d recordings, want 1\nstderr %s", len(download.held), stderr.String())
			case c.played && (!slices.Contains(names, filepath.Join("run-1", "ledger.db")) || !slices.Contains(names, filepath.Join("run-1", "ledger.db-wal"))):
				t.Fatalf("the test held %q of the scratch folder; want the run's ledger and its write-ahead log among them\nstderr %s", names, stderr.String())
			}
			for _, h := range files {
				left, err := io.ReadAll(io.NewSectionReader(h.f, 0, 1<<40))
				if err != nil {
					t.Fatal(err)
				}
				if rest := bytes.Trim(left, "\x00"); len(rest) != 0 {
					t.Errorf("the scratch file %s holds %d of its %d bytes not zero once it is gone; want it overwritten with zeros", h.name, len(rest), len(left))
				}
			}
			if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
				t.Errorf("the replay left %v in its temporary folder (%v)", left, err)
			}
			if own != nil {
				defer func() { _ = own.Close() }()
				if left, err := io.ReadAll(own); err != nil || !bytes.Equal(left, raw) {
					t.Errorf("the unit's own recording changed (%v): the replay erased or rewrote a recording it did not make", err)
				}
				if _, err := os.Stat(saved); err != nil {
					t.Errorf("the unit's own recording is gone: %v", err)
				}
			}
		})
	}
	t.Run("the instrument: erase.Remove reads as zeros through a held descriptor", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "copy.wav")
		if err := os.WriteFile(path, markedRecording(time.Second, loopRate), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if err := erase.Remove(path); err != nil {
			t.Fatal(err)
		}
		if left, err := io.ReadAll(f); err != nil || len(left) == 0 || len(bytes.Trim(left, "\x00")) != 0 {
			t.Fatalf("erase.Remove left %d bytes, not all zero (%v)", len(left), err)
		}
	})
}
