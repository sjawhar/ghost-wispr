package main

import (
	"path/filepath"
	"slices"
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
	started func(string, uint64)
	ended   func(string)
}

func (h *sessionHookHolder) SetSessionStartedHook(hook func(string, uint64)) { h.started = hook }

func (h *sessionHookHolder) SetSessionEndedHook(hook func(string)) { h.ended = hook }

// erasedNotices is a store as wireVoiceRecordErased wires it, which keeps
// the notice a segment delete sends, and a hub that records the voice events
// it broadcasts.
type erasedNotices struct {
	notify    func(string)
	broadcast []string
}

func (e *erasedNotices) SetVoiceRecordErased(notify func(string)) { e.notify = notify }

func (e *erasedNotices) BroadcastVoiceEvent(kind, sessionID string) {
	e.broadcast = append(e.broadcast, kind+":"+sessionID)
}

// TestSessionAndSegmentChangesReachTheVoice fails if a session start, a
// session end, a session delete (the API's and the GC's) or a segment
// delete, wired as main wires them, does not reach the voice.
func TestSessionAndSegmentChangesReachTheVoice(t *testing.T) {
	var link voiceLink
	v := &forgetting{}
	link.set(v)
	manager := &sessionHookHolder{}

	forgotten := wireVoiceSessionHooks(manager, &link)
	if manager.started == nil || manager.ended == nil {
		t.Fatal("no session-started or session-ended hook on the manager")
	}
	manager.started("s0", 1)
	manager.ended("s1")
	forgotten([]string{"s2"})

	erased := &erasedNotices{}
	wireVoiceRecordErased(erased, erased, &link)
	erased.notify("s3")
	erased.notify("s4")
	if want := []string{"voice_record_erased:s3", "voice_record_erased:s4"}; !slices.Equal(erased.broadcast, want) {
		t.Errorf("web clients told %v, want %v", erased.broadcast, want)
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	want := map[string][]string{
		"voice started": {"s0"}, "voice ended": {"s1"}, "voice deleted": {"s2"}, "voice segments": {"s3", "s4"},
	}
	for name, got := range map[string][]string{
		"voice started": v.started, "voice ended": v.ended, "voice deleted": v.deleted, "voice segments": v.segments,
	} {
		if !slices.Equal(got, want[name]) {
			t.Errorf("%s: %v, want %v", name, got, want[name])
		}
	}
}

// TestASegmentDeleteInAMergedSessionReachesTheVoiceForTheSourceItCameFrom
// fails if a delete of one source's words in a merged session does not make
// the voice forget that source's meeting, or makes it forget the other
// source's. The voice keeps a meeting's items under the session it was
// recorded in, not under the merged one.
func TestASegmentDeleteInAMergedSessionReachesTheVoiceForTheSourceItCameFrom(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	at := time.Now().UTC().Add(-time.Hour)
	for _, id := range []string{"a", "b"} {
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendSegment(id, transcribe.Segment{Text: "words of " + id, Timestamp: at}); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MergeSessions("merged", []string{"a", "b"}, at, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var link voiceLink
	v := &forgetting{}
	link.set(v)
	wireVoiceRecordErased(store, &erasedNotices{}, &link)
	var segmentID int64
	if err := store.DB().QueryRow(`SELECT id FROM segments WHERE session_id = 'merged' AND untimed_source_id = 'a' AND untimed = 1`).Scan(&segmentID); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRefinedSegmentText("merged", segmentID, 0); err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	got := slices.Clone(v.segments)
	v.mu.Unlock()
	if !slices.Contains(got, "merged") || !slices.Contains(got, "a") || slices.Contains(got, "b") {
		t.Errorf("the voice was told to forget %v, want merged and a, not b", got)
	}
}
