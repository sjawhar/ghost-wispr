package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/drive/v3"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// streamSegment is a segment said from to to seconds of a live stream whose
// audio clock began with the voice B test recording (voiceBStart), stored as
// its words ended.
func streamSegment(text string, from, to float64) transcribe.Segment {
	return transcribe.Segment{Speaker: 1, Text: text, StartTime: from, EndTime: to, Timestamp: voiceBStart.Add(seconds(to))}
}

// wakeUnit is a unit's config whose voice is voice B at liveURL, with one
// session of segments in its database, which is made read-only, and its
// recording of length at 16 kHz in its audio folder.
func wakeUnit(t *testing.T, liveURL string, segments []transcribe.Segment, length time.Duration) string {
	t.Helper()
	configPath, dir, audioDir := voiceBUnit(t, liveURL)
	unit, err := storage.NewSQLiteStore(filepath.Join(dir, "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := unit.CreateSession(voiceBSession, voiceBStart); err != nil {
		t.Fatal(err)
	}
	for _, seg := range segments {
		if err := unit.AppendSegment(voiceBSession, seg); err != nil {
			t.Fatal(err)
		}
	}
	saved := recordSession(t, audioDir, voiceBSession, markedRecording(length, 16000), 16000, false)
	if err := unit.EndSession(voiceBSession, voiceBStart.Add(length), saved, ""); err != nil {
		t.Fatal(err)
	}
	if err := unit.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "ghost-wispr.db"), 0o400); err != nil {
		t.Fatal(err)
	}
	return configPath
}

// lateLeadClock is the wall clock, but for its first sleep for a time more
// than 500 ms past, which it makes 350 ms late: the recording's first
// buffers of the 2 s before the first result, which go at once, go late.
type lateLeadClock struct{ delayed atomic.Bool }

func (*lateLeadClock) Now() time.Time { return time.Now() }

func (c *lateLeadClock) Sleep(ctx context.Context, d time.Duration) error {
	if d < -500*time.Millisecond && c.delayed.CompareAndSwap(false, true) {
		if err := (wallClock{}).Sleep(ctx, 350*time.Millisecond); err != nil {
			return err
		}
	}
	return (wallClock{}).Sleep(ctx, d)
}

// unitTapFirstBlock is the first marker block a running unit's tap gives a
// wake at recording time wake whose first result comes at first: every
// 250 ms buffer that ended by first is in its ring, and it gives the voice
// first - wake of it, rounded up to whole buffers' worth of leeway by the
// caller.
func unitTapFirstBlock(first, wake float64) int {
	tap := voice.NewTap()
	end := int(first/0.25) * 4000
	_, _ = tap.Write(markedRecording(time.Duration(end)*time.Second/16000, 16000))
	frames := tap.Open(seconds(first - wake))
	defer tap.CloseOut()
	lowest := -1
	for {
		select {
		case frame := <-frames:
			for _, v := range frame.PCM {
				if b := markerOf(v); b >= 0 && (lowest < 0 || b < lowest) {
					lowest = b
				}
			}
		default:
			return lowest
		}
	}
}

// TestTheFirstWakeHearsNoMoreThanTheUnitWould (Sol's fourth review of the
// audio replay, finding 1) fails if a wake that is the replay's first result
// opens the tap before the recording's 2 s before it are in the tap's ring:
// those buffers then reach GPT-Live as live audio, from before the wake. A
// running unit's tap holds them already, and gives the voice only its wake
// lead. It runs on the wall clock, and on one that makes those buffers 350 ms
// late. Its control, a room segment before the wake, fills the ring long
// before the wake.
func TestTheFirstWakeHearsNoMoreThanTheUnitWould(t *testing.T) {
	wake := streamSegment("Wispr, what is new on ABC-12?", 4, 5)
	for _, c := range []struct {
		name     string
		late     bool
		segments []transcribe.Segment
	}{
		{"the wall clock", false, []transcribe.Segment{wake}},
		{"the buffers before the wake late", true, []transcribe.Segment{wake}},
		{"the control: a room segment before the wake", false, []transcribe.Segment{streamSegment("The room talks about the tap.", 1, 2), wake}},
	} {
		t.Run(c.name, func(t *testing.T) {
			live, liveURL := startLiveFake(t, 1000) // it never delegates
			configPath := wakeUnit(t, liveURL, c.segments, 8*time.Second)
			corpus := writeJSON(t, "corpus.json", map[string]any{"requests": []any{withOutcomes(
				map[string]any{"id": "wake", "session": voiceBSession, "from": wake.Timestamp, "to": wake.Timestamp},
				map[string]any{"say_nothing": true})}})
			deps := &replayDeps{tail: 800 * time.Millisecond, generator: replayGenerator{}}
			clock := &lateLeadClock{}
			if c.late {
				deps.clock = clock
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			var stdout, stderr cliOutput
			code := runVoiceReplay(ctx, []string{"--session", voiceBSession, "--corpus", corpus, "--dry-run-acts", "--json"}, configPath, deps, &stdout, &stderr)
			heard := live.heard()
			if len(heard) == 0 {
				t.Fatalf("UNKNOWN: GPT-Live heard no block of the recording; exit %d, stderr %s", code, stderr.String())
			}
			if c.late && !clock.delayed.Load() {
				t.Fatal("the late clock made no buffer late: the case tests nothing")
			}
			// The first interim of the wake's segment, its first of 6 words,
			// comes 1/6 s into it and interimDelay after.
			first := 4 + 1.0/6 + interimDelay
			unit := unitTapFirstBlock(first, 4)
			t.Logf("GPT-Live first heard block %d; the unit's tap gives from block %d", heard[0], unit)
			if heard[0]+1 < unit {
				t.Errorf("GPT-Live heard block %d, %.1f s into the recording: the unit's tap gives the wake no audio before block %d", heard[0], float64(heard[0])/10, unit)
			}
		})
	}
}

// recorderBytes is pcm, captured at recordingsRate, as the unit's recorder
// saves it for session id (a WAV), kept nowhere of the unit's.
func recorderBytes(t *testing.T, id string, pcm []byte) []byte {
	t.Helper()
	data, err := os.ReadFile(recordSession(t, t.TempDir(), id, pcm, recordingsRate, false))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestARestoredRecordingMatchesItsLatestCutWhoeverMadeIt (Sol's fourth review
// of the audio replay, finding 5) fails if a merged session's recording that
// the unit no longer keeps is read from Drive as it was before a segment
// deletion cut it, because the cut was made under the other session: under
// its source before the merge, with the copy in the merged session's folder,
// or under the merged session after it, with the copy in its source's
// folder. The silence the replay puts back would then push the deleted audio
// later, not leave it out. Its control, the copy as the cut left it, in the
// merged session's folder, reads with the cut back as silence.
func TestARestoredRecordingMatchesItsLatestCutWhoeverMadeIt(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	stale := markedBlocks(span(0, 39)...)
	cut := markedBlocks(slices.Concat(span(0, 9), span(20, 39))...)
	for _, c := range []struct {
		name, cutUnder, folder string
		copyCut                bool
	}{
		{"cut under the source, copy in the merged session's folder", "A", "merge-folder", false},
		{"cut under the merged session, copy in the source's folder", "M", "source-folder", false},
		{"the control: the cut copy in the merged session's folder", "A", "merge-folder", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := newRecordingsUnit(t)
			pathA := u.record(t, "A", cut) // the recording as the cut left it
			cutHash := hashBytesForDeleteTest(recorderBytes(t, "A", cut))
			pathB := u.record(t, "B", markedBlocks(span(100, 109)...))
			u.session(t, "A", at, pathA)
			u.session(t, "B", at.Add(10*time.Second), pathB)
			cutRow := func(session string) {
				if _, err := u.store.DB().Exec(`INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, splice_complete, deleted_at)
					VALUES (?, ?, 1, 2, 'before', ?, 1, ?)`, session, pathA, cutHash, at.Format(time.RFC3339Nano)); err != nil {
					t.Fatal(err)
				}
			}
			if c.cutUnder == "A" {
				cutRow("A")
			}
			if err := u.store.MergeSessions("M", []string{"A", "B"}, at, at.Add(11*time.Second)); err != nil {
				t.Fatal(err)
			}
			if c.cutUnder == "M" {
				cutRow("M")
			}
			// The unit's GC removed A's recording; B's stays.
			if err := os.Remove(filepath.Join(u.audioDir, "A.wav")); err != nil {
				t.Fatal(err)
			}
			mergedFolder := map[string]string{"merge-folder": "merge-folder", "source-folder": ""}[c.folder]
			if _, err := u.store.DB().Exec(`UPDATE sessions SET audio_path = ?, audio_removed_at = ?, gdrive_folder_id = ? WHERE id = 'M'`, pathB, at.Add(time.Hour).Format(time.RFC3339Nano), mergedFolder); err != nil {
				t.Fatal(err)
			}
			if _, err := u.store.DB().Exec(`UPDATE sessions SET gdrive_folder_id = 'source-folder' WHERE id = 'A'`); err != nil {
				t.Fatal(err)
			}
			copied := recorderBytes(t, "A", stale)
			if c.copyCut {
				copied = recorderBytes(t, "A", cut)
			}
			name := recordingname.FileName("A.wav")
			fake := &deletionDriveFake{files: []*drive.File{{Name: name, MimeType: "audio/wav", Sha256Checksum: hashBytesForDeleteTest(copied)}}, downloads: map[string][]byte{name: copied}}
			a, why := u.roomAudioOf(t, "M", fake)
			if c.copyCut {
				if why != "" {
					t.Fatalf("the cut copy was refused: %s", why)
				}
				if got, want := timelineBlocks(t, a)[:40], slices.Concat(span(0, 9), silent(10), span(20, 39)); !slices.Equal(got, want) {
					t.Fatalf("A's stretch reads blocks\n%v\nwant\n%v", got, want)
				}
				return
			}
			if why == "" {
				t.Fatalf("the copy from before the cut was read, blocks %v: block 10 to 19, deleted, play again", timelineBlocks(t, a)[:50])
			}
			if !strings.Contains(why, "SHA-256") {
				t.Fatalf("refused with %q, want the cut's hash named", why)
			}
		})
	}
}

// blockAt is the marker block the timeline of a holds at time at of the
// recording's clock, -1 for silence.
func blockAt(t *testing.T, a *roomAudio, at time.Time) int {
	t.Helper()
	sample := make([]int16, 1)
	r := a.reader()
	defer r.close()
	if err := r.samples(int(math.Round(at.Sub(a.startedAt).Seconds()*float64(a.rate))), sample); err != nil {
		t.Fatal(err)
	}
	if sample[0] == 0 {
		return -1
	}
	return markerOf(sample[0])
}

// firstResultBlock is the marker block of s's room audio where its segment
// whose text holds words gives its first result, as the replay plays it
// alone.
func firstResultBlock(t *testing.T, s *replaySession, words string) int {
	t.Helper()
	i := slices.IndexFunc(s.Segments, func(seg transcribe.Segment) bool { return strings.Contains(seg.Text, words) })
	if i < 0 {
		t.Fatalf("UNKNOWN: no segment holds %q in %+v", words, s.Segments)
	}
	plan := newReplayPlanOn(s.Segments[i:i+1], s.bases[i:i+1], nil, 0, time.Second)
	first, ok := plan.first()
	if !ok {
		t.Fatal("UNKNOWN: the plan has no result")
	}
	return blockAt(t, s.audio, first)
}

// TestARefinedSegmentPlaysOnTheRecordingsTimeline (Sol's fourth review of
// the audio replay, finding 4) fails if a refined segment's results do not
// come where its words are in the recording the replay plays. Its times are
// offsets into its recording, which starts at its session's start; after a
// segment deletion's splice they are the spliced recording's, and go back
// through the cut as the recording does. Its first interim, of "Wispr,", the
// first of its 2 words, comes 0.2 s into it and interimDelay after: 3.45 s
// into the recording, block 34. Its control, a live segment of a stream that
// began 3.4 s into the recording, places its first result by its stored
// lag, at 7.05 s, block 70.
func TestARefinedSegmentPlaysOnTheRecordingsTimeline(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, cut := range []bool{false, true} {
		t.Run(fmt.Sprintf("a cut before it %v", cut), func(t *testing.T) {
			if cut {
				requireMP3Encoder(t) // the splice is ffmpeg's
			}
			bin := os.Getenv("PATH")
			u := newRecordingsUnit(t)
			path := filepath.Join(u.audioDir, filepath.Base(u.record(t, "REF", markedBlocks(span(0, 59)...))))
			t.Setenv("PATH", bin) // the recorder's WAV took ffmpeg off it
			u.session(t, "REF", at, path)
			before, err := fileSHA256(path)
			if err != nil {
				t.Fatal(err)
			}
			words := []storage.RefinedWord{
				{RecordingPath: path, RecordingSHA256: before, Ordinal: 0, Text: "Delete.", Start: 1, End: 2},
				{RecordingPath: path, RecordingSHA256: before, Ordinal: 1, Text: "Wispr,", Start: 3, End: 3.2},
				{RecordingPath: path, RecordingSHA256: before, Ordinal: 2, Text: "answer?", Start: 3.2, End: 3.4},
			}
			revision, err := u.store.PublishRefinementAtGeneration("REF", storage.RefinedTranscript(words), "synthetic", words, storage.BuildRefinedSegments(words), 0)
			if err != nil {
				t.Fatal(err)
			}
			if cut {
				segments, err := u.store.GetSegments("REF")
				if err != nil {
					t.Fatal(err)
				}
				after, err := audio.Splice(t.Context(), path, 1, 2)
				if err != nil {
					t.Fatal(err)
				}
				removed := &storage.DeletedSpan{SessionID: "REF", AudioPath: path, Start: 1, End: 2, SHA256Before: before, SHA256After: after}
				if err := u.store.DeleteRefinedSegmentAudio("REF", segments[0].ID, revision, removed); err != nil {
					t.Fatal(err)
				}
				if err := u.store.MarkSpliceComplete(removed); err != nil {
					t.Fatal(err)
				}
			}
			a, why := u.roomAudioOf(t, "REF", nil)
			if why != "" {
				t.Fatal(why)
			}
			session, err := loadReplaySession("REF", u.dbPath)
			if err != nil {
				t.Fatal(err)
			}
			session.followAudio(a)
			if got := firstResultBlock(t, session, "Wispr"); got != 34 {
				t.Errorf("the refined segment's first interim hears block %d, want block 34, where its word is in the recording", got)
			}
		})
	}
	t.Run("the control: a live segment", func(t *testing.T) {
		u := newRecordingsUnit(t)
		path := u.record(t, "LIVE", markedBlocks(span(0, 119)...))
		if err := u.store.CreateSession("LIVE", at); err != nil {
			t.Fatal(err)
		}
		if err := u.store.AppendSegment("LIVE", transcribe.Segment{Text: "Wispr, answer?", StartTime: 3.2, EndTime: 3.6, Timestamp: at.Add(7 * time.Second)}); err != nil {
			t.Fatal(err)
		}
		if err := u.store.EndSession("LIVE", at.Add(time.Minute), path, ""); err != nil {
			t.Fatal(err)
		}
		a, why := u.roomAudioOf(t, "LIVE", nil)
		if why != "" {
			t.Fatal(why)
		}
		session, err := loadReplaySession("LIVE", u.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		session.followAudio(a)
		if got := firstResultBlock(t, session, "Wispr"); got != 70 {
			t.Errorf("the live segment's first interim hears block %d, want block 70", got)
		}
	})
}

// TestAMergeOverlapIsNamedAndItsSegmentsMoveWithItsAudio (Sol's fourth
// review of the audio replay, finding 8) fails if a merged session whose
// second source's recording begins, by its session's start, before the
// first's ends, by up to 1 s, plays that recording later without saying so:
// its audio then lies that much after its session's start, and its segments
// must move with it and be marked clock uncertain, and the report must name
// the overlap and its size. A gap and an exact boundary move nothing and name
// nothing; an overlap over 1 s is refused.
func TestAMergeOverlapIsNamedAndItsSegmentsMoveWithItsAudio(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		offset, overlap time.Duration
		refused         bool
	}{
		{3500 * time.Millisecond, 0, false},
		{3 * time.Second, 0, false},
		{2500 * time.Millisecond, 500 * time.Millisecond, false},
		{2 * time.Second, time.Second, false},
		{1999 * time.Millisecond, 0, true},
	} {
		t.Run(c.offset.String(), func(t *testing.T) {
			u := newRecordingsUnit(t)
			u.session(t, "A", at, u.record(t, "A", markedBlocks(span(0, 29)...))) // 3 s
			u.session(t, "B", at.Add(c.offset), u.record(t, "B", markedBlocks(span(100, 119)...)))
			if err := u.store.MergeSessions("M", []string{"B", "A"}, at, at.Add(c.offset+2*time.Second)); err != nil {
				t.Fatal(err)
			}
			a, why := u.roomAudioOf(t, "M", nil)
			if c.refused {
				if !strings.Contains(why, "before") {
					t.Fatalf("an overlap over 1 s: refused with %q, want it refused", why)
				}
				return
			}
			if why != "" {
				t.Fatal(why)
			}
			if got := blockAt(t, a, at.Add(c.offset+c.overlap+500*time.Millisecond)); got != 105 {
				t.Errorf("B's audio 0.5 s after its start and the overlap holds block %d, want block 105", got)
			}
			described := a.describe(0, 0)
			named := strings.Contains(described, "overlap") && strings.Contains(described, fmt.Sprintf("%.2f s", c.overlap.Seconds()))
			if named != (c.overlap > 0) {
				t.Errorf("the audio reads %q; want an overlap of %v named: %v", described, c.overlap, c.overlap > 0)
			}
			session, err := loadReplaySession("M", u.dbPath)
			if err != nil {
				t.Fatal(err)
			}
			session.followAudio(a)
			for i, seg := range session.Segments {
				fromB := seg.Timestamp.After(at.Add(c.offset))
				wantBase, wantShifted := at, false
				if fromB {
					wantBase, wantShifted = at.Add(c.offset+c.overlap), c.overlap > 0
				}
				if !session.bases[i].Equal(wantBase) || session.shifted[i] != wantShifted {
					t.Errorf("segment %d (B's: %v) lies from %v, clock uncertain %v; want from %v, uncertain %v", i, fromB, session.bases[i].Sub(at), session.shifted[i], wantBase.Sub(at), wantShifted)
				}
			}
		})
	}
}
