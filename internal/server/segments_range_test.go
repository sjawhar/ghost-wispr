package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/logtest"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

func rangeTestStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "segments-range.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func readSegmentsRange(t *testing.T, store SessionStore, sessionID string, sinceMs, untilMs int64) []transcribe.Segment {
	t.Helper()
	return readSegmentsRangeAs(t, store, sessionID, sinceMs, untilMs, "")
}

func readSegmentsRangeAs(t *testing.T, store SessionStore, sessionID string, sinceMs, untilMs int64, reader string) []transcribe.Segment {
	t.Helper()
	handler, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	url := "/api/sessions/" + sessionID + "/segments?since=" + strconv.FormatInt(sinceMs, 10) + "&until=" + strconv.FormatInt(untilMs, 10)
	if reader != "" {
		url += "&reader=" + reader
	}
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, url, nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("range read %s = %d %s", url, resp.Code, resp.Body.String())
	}
	var segs []transcribe.Segment
	if err := json.Unmarshal(resp.Body.Bytes(), &segs); err != nil {
		t.Fatalf("decode segments: %v", err)
	}
	return segs
}

func segmentTexts(segs []transcribe.Segment) []string {
	texts := make([]string, len(segs))
	for i := range segs {
		texts[i] = segs[i].Text
	}
	return texts
}

func segmentsHoldText(segs []transcribe.Segment, text string) bool {
	for i := range segs {
		if strings.Contains(segs[i].Text, text) {
			return true
		}
	}
	return false
}

// TestARangeOfAMergedSourceGivesNoLines fails if a range read of a session
// that was merged away answers a row left behind under its id, as the
// whole-session read already refuses to (TestMergedSourceSegmentsRouteHidesStaleRows).
func TestARangeOfAMergedSourceGivesNoLines(t *testing.T) {
	store := rangeTestStore(t)
	base := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	for i, id := range []string{"a", "b"} {
		at := base.Add(time.Duration(i) * time.Hour)
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), "/audio/"+id+".mp3", ""); err != nil {
			t.Fatal(err)
		}
	}
	stale := func() {
		t.Helper()
		if _, err := store.DB().Exec(`INSERT INTO segments(session_id, speaker, text, start_time, end_time, timestamp) VALUES('a', 0, 'stale source words', 0, 1, ?)`,
			base.Add(100*time.Millisecond).UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	stale()

	from, to := base.UnixMilli(), base.Add(time.Hour).UnixMilli()
	before := readSegmentsRange(t, store, "a", from, to)
	if len(before) != 1 {
		t.Fatalf("before the merge the range = %v, want the row (control)", segmentTexts(before))
	}

	if err := store.MergeSessions("merged", []string{"a", "b"}, base, base.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	stale() // the merge moved the rows; this one stays under the source's id

	after := readSegmentsRange(t, store, "a", from, to)
	if len(after) != 0 {
		t.Fatalf("the merged-away source's range = %v, want none", segmentTexts(after))
	}
}

// TestARangeBoundThatIsNoTimestampIsRefused fails if the route reads a range
// from a bound it could not parse, instead of refusing it: a bound that is no
// integer, and a bound the query string could not even decode, which would
// otherwise drop out and widen the read to the whole session.
func TestARangeBoundThatIsNoTimestampIsRefused(t *testing.T) {
	store := rangeTestStore(t)
	base := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s", base); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("s", transcribe.Segment{Speaker: 0, Text: "spoken words", StartTime: 0, EndTime: 2, Timestamp: base}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s", base.Add(time.Second), "r.mp3", ""); err != nil {
		t.Fatal(err)
	}
	handler, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, says string }{
		{"?since=yesterday&until=1", "since"},
		{"?since=1&until=soon", "until"},
		{"?since=1.5", "since"},
		{"?since=%ZZ", "the query could not be read"}, // the query string cannot decode this bound
		{"?until=%2", "the query could not be read"},  // nor this one
	} {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/sessions/s/segments"+tc.query, nil))
		if resp.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", tc.query, resp.Code, resp.Body.String())
		}
		if !strings.Contains(resp.Body.String(), tc.says) {
			t.Errorf("%s = %s, want a refusal naming %q", tc.query, resp.Body.String(), tc.says)
		}
		if strings.Contains(resp.Body.String(), "spoken words") {
			t.Errorf("%s answered words: %s", tc.query, resp.Body.String())
		}
	}

	// An empty bound is no bound, so the whole session is served.
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/sessions/s/segments?until=", nil))
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), "spoken words") {
		t.Errorf("?until= = %d %s, want the whole session", resp.Code, resp.Body.String())
	}
}

// TestAReadIsLoggedEvenAtErrorLevel fails if the segments-read record is lost
// when the unit's log level is above info. The spec requires each served read
// to leave one record, whatever the level, so the record goes through a logger
// that the level does not gate.
func TestAReadIsLoggedEvenAtErrorLevel(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	store := rangeTestStore(t)
	base := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s", base); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("s", transcribe.Segment{Speaker: 0, Text: "spoken words", StartTime: 0, EndTime: 2, Timestamp: base}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s", base.Add(time.Second), "r.mp3", ""); err != nil {
		t.Fatal(err)
	}

	// Control: a plain Info line is dropped at error level, so a surviving
	// read record shows that the read's logger ignores the level, not that the
	// level let info through.
	slog.Info("a plain info line the error level drops")

	readSegmentsRangeAs(t, store, "s", base.UnixMilli()-1, base.UnixMilli()+1, "ses-7")

	reads := 0
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		if record["msg"] == "a plain info line the error level drops" {
			t.Fatal("a plain info line survived error level: the control cannot fail")
		}
		if record["msg"] == "segments read" {
			reads++
			if record["reader"] != "ses-7" || record["session_id"] != "s" {
				t.Errorf("the read record = %v, want reader ses-7 and session s", record)
			}
		}
	}
	if reads != 1 {
		t.Fatalf("%d \"segments read\" records at error level, want one", reads)
	}
	if strings.Contains(buf.String(), "spoken words") {
		t.Errorf("the log holds the line's words: %s", buf.String())
	}
}

// TestABoundedReadIsOrderedByStoredTime fails if a bounded read gives two
// lines less than a millisecond apart in insertion order instead of
// stored-time order. SQLite's time parser rounds both to the same
// millisecond, so an order computed in SQL falls back to the id and reverses
// them when the later line was stored first, as a restore's reinsertion can
// leave them. Control: order by julianday(timestamp), id alone, and they come
// back newest-first.
func TestABoundedReadIsOrderedByStoredTime(t *testing.T) {
	store := rangeTestStore(t)
	base := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s", base); err != nil {
		t.Fatal(err)
	}
	// The later line is appended first, so it takes the smaller id, and both
	// round to base+1 ms in SQLite's parser.
	if err := store.AppendSegment("s", transcribe.Segment{Speaker: 0, Text: "later-1400us", StartTime: 0, EndTime: 1, Timestamp: base.Add(1400 * time.Microsecond)}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("s", transcribe.Segment{Speaker: 0, Text: "earlier-1100us", StartTime: 1, EndTime: 2, Timestamp: base.Add(1100 * time.Microsecond)}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s", base.Add(time.Second), "r.mp3", ""); err != nil {
		t.Fatal(err)
	}

	got := segmentTexts(readSegmentsRange(t, store, "s", base.UnixMilli(), base.UnixMilli()+1))
	if len(got) != 2 || got[0] != "earlier-1100us" || got[1] != "later-1400us" {
		t.Fatalf("bounded read order = %v, want oldest-first [earlier-1100us later-1400us]", got)
	}
}

// TestSegmentsSinceUntilGivesTheRange fails if the range is not exclusive at
// since and inclusive at until, both read as the stored time rounded down to
// the millisecond. The line stored at 200.999 ms must fall in the range that
// ends at 200, and the line whose floored time equals since must not.
func TestSegmentsSinceUntilGivesTheRange(t *testing.T) {
	store := rangeTestStore(t)
	base := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s", base); err != nil {
		t.Fatal(err)
	}
	lines := []struct {
		text string
		at   time.Time
	}{
		{"at-100", base.Add(100 * time.Millisecond)},
		{"at-200", base.Add(200*time.Millisecond + 999*time.Microsecond)}, // floors to 200
		{"at-300", base.Add(300 * time.Millisecond)},
	}
	for i, l := range lines {
		if err := store.AppendSegment("s", transcribe.Segment{Speaker: 0, Text: l.text, StartTime: float64(i), EndTime: float64(i) + 1, Timestamp: l.at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession("s", base.Add(time.Second), "r.mp3", ""); err != nil {
		t.Fatal(err)
	}

	baseMs := base.UnixMilli()
	got := readSegmentsRange(t, store, "s", baseMs+100, baseMs+200)
	if len(got) != 1 || got[0].Text != "at-200" {
		t.Fatalf("range (%d,%d] = %v, want only at-200 (since exclusive, until inclusive, floored to ms)", baseMs+100, baseMs+200, segmentTexts(got))
	}
}

// TestTwoRangesThatMeetGiveEachLineOnce fails if a line stored exactly at a
// meeting boundary is given by both the range that ends there and the one
// that starts there. The exclusive-since bound gives it to the earlier range
// alone. Control: make since inclusive, and the boundary line at-200 is given
// twice.
func TestTwoRangesThatMeetGiveEachLineOnce(t *testing.T) {
	store := rangeTestStore(t)
	base := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s", base); err != nil {
		t.Fatal(err)
	}
	lines := []struct {
		text string
		at   time.Time
	}{
		{"at-100", base.Add(100 * time.Millisecond)},
		{"at-200", base.Add(200 * time.Millisecond)}, // the boundary line
		{"at-300", base.Add(300 * time.Millisecond)},
	}
	for i, l := range lines {
		if err := store.AppendSegment("s", transcribe.Segment{Speaker: 0, Text: l.text, StartTime: float64(i), EndTime: float64(i) + 1, Timestamp: l.at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession("s", base.Add(time.Second), "r.mp3", ""); err != nil {
		t.Fatal(err)
	}

	baseMs := base.UnixMilli()
	first := readSegmentsRange(t, store, "s", baseMs, baseMs+200)      // (base, base+200] -> 100, 200
	second := readSegmentsRange(t, store, "s", baseMs+200, baseMs+400) // (base+200, base+400] -> 300

	seen := map[string]int{}
	for _, text := range append(segmentTexts(first), segmentTexts(second)...) {
		seen[text]++
	}
	for _, text := range []string{"at-100", "at-200", "at-300"} {
		if seen[text] != 1 {
			t.Fatalf("line %q appeared %d times across the two meeting ranges, want once; first=%v second=%v", text, seen[text], segmentTexts(first), segmentTexts(second))
		}
	}
	if !segmentsHoldText(first, "at-200") || segmentsHoldText(second, "at-200") {
		t.Fatalf("boundary line at-200: first=%v second=%v, want it in the first range only", segmentTexts(first), segmentTexts(second))
	}
}

// TestARangeHoldsNoDeletedWords fails if a range read gives a segment's words
// after a person deletes its text through the real deletion path. The read
// before the deletion holds the words: that read is the control.
func TestARangeHoldsNoDeletedWords(t *testing.T) {
	store := rangeTestStore(t)
	base := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s", base); err != nil {
		t.Fatal(err)
	}
	segs := []transcribe.Segment{
		{Speaker: 0, Text: "before bridge", StartTime: 0, EndTime: 2, Timestamp: base},
		{Speaker: 1, Text: "secret token", StartTime: 2, EndTime: 4, Timestamp: base.Add(2 * time.Second)},
		{Speaker: 0, Text: "after bridge", StartTime: 4, EndTime: 6, Timestamp: base.Add(4 * time.Second)},
	}
	for i := range segs {
		if err := store.AppendSegment("s", segs[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession("s", base.Add(6*time.Second), "recording.mp3", ""); err != nil {
		t.Fatal(err)
	}
	revision, refined := publishRefinedRangeSession(t, store, "s", "recording.mp3", "recording-sha")

	baseMs := base.UnixMilli()
	until := base.Add(4 * time.Second).UnixMilli()

	before := readSegmentsRange(t, store, "s", baseMs-1, until)
	if !segmentsHoldText(before, "secret token") {
		t.Fatalf("before the deletion the range = %v, want it to hold the words (control)", segmentTexts(before))
	}

	var secretID int64
	for _, s := range refined {
		if s.Text == "secret token" {
			secretID = s.ID
		}
	}
	if secretID == 0 {
		t.Fatal("no refined segment for the secret line")
	}
	if err := store.DeleteRefinedSegmentText("s", secretID, revision); err != nil {
		t.Fatalf("DeleteRefinedSegmentText: %v", err)
	}

	after := readSegmentsRange(t, store, "s", baseMs-1, until)
	if segmentsHoldText(after, "secret token") {
		t.Fatalf("after the deletion the range = %v, want no deleted words", segmentTexts(after))
	}
}

// publishRefinedRangeSession replaces a session's live segments with
// provenance-carrying refined segments through the production publisher, so a
// "Delete text" can remove one through the real deletion path.
func publishRefinedRangeSession(t *testing.T, store *storage.SQLiteStore, id, recordingPath, recordingHash string) (int, []transcribe.Segment) {
	t.Helper()
	live, err := store.GetSegments(id)
	if err != nil {
		t.Fatalf("get live segments: %v", err)
	}
	words := make([]storage.RefinedWord, 0, len(live))
	refined := make([]storage.RefinedSegment, 0, len(live))
	for i := range live {
		segment := &live[i]
		words = append(words, storage.RefinedWord{
			RecordingPath: recordingPath, RecordingSHA256: recordingHash, Ordinal: i,
			Text: segment.Text, Speaker: segment.Speaker, Start: segment.StartTime, End: segment.EndTime,
		})
		refined = append(refined, storage.RefinedSegment{
			RecordingPath: recordingPath, RecordingSHA256: recordingHash, FirstWordOrdinal: i, LastWordOrdinal: i,
			Text: segment.Text, Speaker: segment.Speaker, Start: segment.StartTime, End: segment.EndTime,
		})
	}
	generation, err := store.DeletionGeneration(id)
	if err != nil {
		t.Fatalf("read deletion generation: %v", err)
	}
	revision, err := store.PublishRefinementAtGeneration(id, storage.RefinedTranscript(words), "test", words, refined, generation)
	if err != nil {
		t.Fatalf("publish refinement: %v", err)
	}
	segments, err := store.GetSegments(id)
	if err != nil {
		t.Fatalf("get refined segments: %v", err)
	}
	return revision, segments
}

// TestARangeReadIsLoggedWithItsReaderAndNoWords fails if a range read leaves
// no record of who read what, or if that record holds any of the lines' words.
// The reader is no live Envoy session here: it grants nothing, so the read is
// served and logged all the same.
func TestARangeReadIsLoggedWithItsReaderAndNoWords(t *testing.T) {
	logs := logtest.Capture(t)
	store := rangeTestStore(t)
	base := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s", base); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("s", transcribe.Segment{Speaker: 0, Text: "spoken words", StartTime: 0, EndTime: 2, Timestamp: base.Add(100 * time.Millisecond)}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s", base.Add(time.Second), "r.mp3", ""); err != nil {
		t.Fatal(err)
	}

	baseMs := base.UnixMilli()
	got := readSegmentsRangeAs(t, store, "s", baseMs, baseMs+200, "ses-no-such-session")
	if len(got) != 1 || got[0].Text != "spoken words" {
		t.Fatalf("range read as an unknown reader = %v, want the line: reader grants nothing and changes no range", segmentTexts(got))
	}

	var reads []logtest.Record
	for _, record := range logs.Records() {
		if record.Message == "segments read" {
			reads = append(reads, record)
		}
	}
	if len(reads) != 1 {
		t.Fatalf("%d \"segments read\" records, want one for the read", len(reads))
	}
	want := map[string]any{"reader": "ses-no-such-session", "session_id": "s", "since": float64(baseMs), "until": float64(baseMs + 200)}
	for key, value := range want {
		if reads[0].Attrs[key] != value {
			t.Errorf("the read record's %s = %#v, want %#v", key, reads[0].Attrs[key], value)
		}
	}
	for _, record := range logs.Records() {
		line, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(line), "spoken words") {
			t.Errorf("a log record holds the line's words: %s", line)
		}
	}
}
