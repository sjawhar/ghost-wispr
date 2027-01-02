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
	held     []string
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

func (f *forgetting) HoldCalls(ids []string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = append(f.held, ids...)
	return func() {}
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

// sessionHookHolder is a session manager and a store as wireVoiceSessionHooks
// wires them: it keeps the hooks.
type sessionHookHolder struct {
	started func(string, uint64)
	ended   func(string)
	hold    func([]string) func()
	deleted func([]string)
}

func (h *sessionHookHolder) SetSessionStartedHook(hook func(string, uint64)) { h.started = hook }

func (h *sessionHookHolder) SetSessionEndedHook(hook func(string)) { h.ended = hook }

func (h *sessionHookHolder) SetSessionDeleteHooks(hold func([]string) func(), deleted func([]string)) {
	h.hold, h.deleted = hold, deleted
}

// TestSessionAndSegmentChangesReachTheVoice fails if a session start, a
// session end, a session delete (the API's and the GC's) or a segment
// delete, wired as main wires them, does not reach the voice.
func TestSessionAndSegmentChangesReachTheVoice(t *testing.T) {
	var link voiceLink
	v := &forgetting{}
	link.set(v)
	manager := &sessionHookHolder{}

	wireVoiceSessionHooks(manager, manager, &link)
	if manager.started == nil || manager.ended == nil || manager.hold == nil || manager.deleted == nil {
		t.Fatal("no session-started, session-ended or session-delete hook")
	}
	manager.started("s0", 1)
	manager.ended("s1")
	release := manager.hold([]string{"s2"})
	manager.deleted([]string{"s2"})
	release()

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
		"voice started": {"s0"}, "voice ended": {"s1"}, "voice held": {"s2"}, "voice deleted": {"s2"}, "voice segments": {"s3", "s4"},
	}
	for name, got := range map[string][]string{
		"voice started": v.started, "voice ended": v.ended, "voice held": v.held, "voice deleted": v.deleted, "voice segments": v.segments,
	} {
		if !slices.Equal(got, want[name]) {
			t.Errorf("%s: %v, want %v", name, got, want[name])
		}
	}
}
