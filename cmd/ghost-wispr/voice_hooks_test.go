package main

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/server"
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

func (f *forgetting) BeforeSessionEnd(id string, _ <-chan struct{}) {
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

// TestSessionAndSegmentChangesReachTheVoice fails if a session start, the
// wait before a session end's clearing write, a session end, a session delete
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

	controls := &server.ControlHooks{
		DeleteSegment:     func(context.Context, string, int64, int) error { return nil },
		DeleteSegmentText: func(context.Context, string, int64, int) error { return nil },
	}
	wireVoiceSegmentDeletion(controls, &link)
	if err := controls.DeleteSegment(t.Context(), "s3", 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := controls.DeleteSegmentText(t.Context(), "s4", 1, 0); err != nil {
		t.Fatal(err)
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
