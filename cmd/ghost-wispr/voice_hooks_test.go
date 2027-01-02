package main

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// forgetting is a voice that records what it is told to forget, and the
// sessions it is told started.
type forgetting struct {
	closingsHeard
	mu       sync.Mutex
	started  []string
	ended    []string
	ending   []string
	deleted  []string
	segments []string
}

func (f *forgetting) SessionStarted(id string, _ uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, id)
}

func (f *forgetting) SessionEnded(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = append(f.ended, id)
}

func (f *forgetting) BeforeSessionEnd(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ending = append(f.ending, id)
}

func (f *forgetting) SessionsDeleted(ids []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, ids...)
}

func (f *forgetting) SegmentsDeleted(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.segments = append(f.segments, id)
}

var _ voiceControl = (*forgetting)(nil)

// sessionHookHolder is a session manager as wireVoiceSessionHooks wires it:
// it keeps the hooks.
type sessionHookHolder struct {
	started   func(string, uint64)
	ended     func(string)
	beforeEnd func(string)
}

func (h *sessionHookHolder) SetSessionStartedHook(hook func(string, uint64)) { h.started = hook }

func (h *sessionHookHolder) SetSessionEndedHook(hook func(string)) { h.ended = hook }

func (h *sessionHookHolder) SetBeforeSessionEndHook(hook func(string)) { h.beforeEnd = hook }

// erasedNotices stands in for the store and the hub, so the test can send
// the notice a segment delete's commit sends and see what the pages are told.
type erasedNotices struct {
	notify    func(string)
	broadcast []string
}

func (e *erasedNotices) SetVoiceRecordErased(notify func(string)) { e.notify = notify }

func (e *erasedNotices) BroadcastVoiceEvent(kind, sessionID string) {
	e.broadcast = append(e.broadcast, kind+":"+sessionID)
}

// TestSessionAndSegmentChangesReachTheVoice fails if a session start, the
// call before a session end's clearing write, a session end, a session delete
// (the API's and the GC's) or a segment delete, wired as main wires them,
// does not reach the voice.
func TestSessionAndSegmentChangesReachTheVoice(t *testing.T) {
	var link voiceLink
	v := &forgetting{}
	link.set(v)
	manager := &sessionHookHolder{}

	forgotten := wireVoiceSessionHooks(manager, &link)
	if manager.started == nil || manager.ended == nil || manager.beforeEnd == nil {
		t.Fatal("no session-started, session-ended or before-session-end hook on the manager")
	}
	manager.started("s0", 1)
	manager.beforeEnd("s1")
	manager.ended("s1")
	forgotten([]string{"s2"})

	erased := &erasedNotices{}
	wireVoiceRecordErased(erased, erased, &link)
	if erased.notify == nil {
		t.Error("no notice installed on the store for a segment delete's erased words")
	} else {
		erased.notify("s3")
		erased.notify("s4")
	}
	if want := []string{"voice_record_erased:s3", "voice_record_erased:s4"}; !slices.Equal(erased.broadcast, want) {
		t.Errorf("web clients told %v, want %v", erased.broadcast, want)
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	want := map[string][]string{
		"voice started": {"s0"}, "voice ending": {"s1"}, "voice ended": {"s1"}, "voice deleted": {"s2"}, "voice segments": {"s3", "s4"},
	}
	for name, got := range map[string][]string{
		"voice started": v.started, "voice ending": v.ending, "voice ended": v.ended, "voice deleted": v.deleted, "voice segments": v.segments,
	} {
		if !slices.Equal(got, want[name]) {
			t.Errorf("%s: %v, want %v", name, got, want[name])
		}
	}
}

// TestASegmentDeleteInAMergedSessionReachesTheVoiceForTheSourceItCameFrom
// fails if a delete of a line in a merged session does not make the voice
// forget each meeting the store erased words of, or makes it forget another.
// The voice keeps a meeting's items under the session it was recorded in,
// not under the merged one. A line with no recording time came from one
// source; a line with a recording time is cut from the merged recording,
// and the store tells every source. The pages are told the same meetings.
func TestASegmentDeleteInAMergedSessionReachesTheVoiceForTheSourceItCameFrom(t *testing.T) {
	for _, tc := range []struct {
		name  string
		timed bool
		want  []string
	}{
		{"a line with no recording time", false, []string{"a", "merged"}},
		{"a line with a recording time", true, []string{"a", "b", "merged"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			startA := time.Now().UTC().Add(-2 * time.Hour)
			starts := map[string]time.Time{"a": startA, "b": startA.Add(time.Hour)}
			for _, id := range []string{"a", "b"} {
				segment, recording := transcribe.Segment{Text: "words of " + id, Timestamp: starts[id]}, ""
				if tc.timed {
					segment.EndTime, recording = 2, "recording-"+id+".mp3"
				}
				if err := store.CreateSession(id, starts[id]); err != nil {
					t.Fatal(err)
				}
				if err := store.AppendSegment(id, segment); err != nil {
					t.Fatal(err)
				}
				if err := store.EndSession(id, starts[id].Add(time.Minute), recording, ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.MergeSessions("merged", []string{"a", "b"}, startA, starts["b"].Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			var link voiceLink
			v := &forgetting{}
			link.set(v)
			pages := &erasedNotices{}
			wireVoiceRecordErased(store, pages, &link)
			if tc.timed {
				deleteMergedTimedLine(t, store, "a")
			} else {
				var segmentID int64
				if err := store.DB().QueryRow(`SELECT id FROM segments WHERE session_id = 'merged' AND untimed_source_id = 'a' AND untimed = 1`).Scan(&segmentID); err != nil {
					t.Fatal(err)
				}
				if err := store.DeleteRefinedSegmentText("merged", segmentID, 0); err != nil {
					t.Fatal(err)
				}
			}
			v.mu.Lock()
			got := slices.Compact(slices.Sorted(slices.Values(v.segments)))
			v.mu.Unlock()
			if !slices.Equal(got, tc.want) {
				t.Errorf("the voice was told to forget %v, want %v", got, tc.want)
			}
			var told []string
			for _, notice := range pages.broadcast {
				told = append(told, strings.TrimPrefix(notice, "voice_record_erased:"))
			}
			if told = slices.Compact(slices.Sorted(slices.Values(told))); !slices.Equal(told, tc.want) {
				t.Errorf("the pages were told %v, want %v", told, tc.want)
			}
		})
	}
}

// deleteMergedTimedLine publishes a refinement of the merged session of
// sources a and b, one timed line from each source's recording, and deletes
// source's line through the store, as a cut from the web page does once
// the recording is spliced.
func deleteMergedTimedLine(t *testing.T, store *storage.SQLiteStore, source string) {
	t.Helper()
	var words []storage.RefinedWord
	var segments []storage.RefinedSegment
	for i, id := range []string{"a", "b"} {
		recording, sha := "recording-"+id+".mp3", id+"-sha"
		words = append(words, storage.RefinedWord{RecordingPath: recording, RecordingSHA256: sha, RecordingOrdinal: i, Text: "words of " + id, Start: 0, End: 2})
		segments = append(segments, storage.RefinedSegment{RecordingPath: recording, RecordingSHA256: sha, RecordingOrdinal: i, Text: "words of " + id, Start: 0, End: 2})
	}
	revision, err := store.PublishRefinementAtGeneration("merged", storage.RefinedTranscript(words), "test", words, segments, 0)
	if err != nil {
		t.Fatal(err)
	}
	refined, err := store.GetSegments("merged")
	if err != nil {
		t.Fatal(err)
	}
	for i := range refined {
		if refined[i].Text == "words of "+source {
			span := storage.DeletedSpan{AudioPath: "recording-" + source + ".mp3", Start: 0, End: 2, SHA256Before: source + "-sha", SHA256After: "spliced"}
			if err := store.DeleteRefinedSegmentAudio("merged", refined[i].ID, revision, &span); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("control: no refined line of the merged session is %q", "words of "+source)
}
