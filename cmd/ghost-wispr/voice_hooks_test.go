package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// forgetting is a voice that records the starts and ends the session
// manager's stream of meeting facts tells it, and what it is told to forget:
// the sessions deleted, and each line delete with the spans it erased.
type forgetting struct {
	closingsHeard
	mu       sync.Mutex
	started  []string
	ended    []string
	deleted  []string
	segments []string
	spans    [][]storage.ErasedSpan
}

// Apply runs a barrier in its place, as the loop does, and records each start
// and end.
func (f *forgetting) Apply(fact any) {
	if b, ok := fact.(meeting.Barrier); ok {
		b.Run()
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch fact := fact.(type) {
	case meeting.Started:
		f.started = append(f.started, fact.Session)
	case meeting.Ended:
		f.ended = append(f.ended, fact.Session)
	}
}

func (f *forgetting) SessionsDeleted(ids []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, ids...)
}

func (f *forgetting) SegmentsDeleted(id string, spans []storage.ErasedSpan) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.segments = append(f.segments, id)
	f.spans = append(f.spans, spans)
}

var _ voiceControl = (*forgetting)(nil)

// erasuresOf is a store's read of the spans its line deletes erased, by
// session (storage.SQLiteStore.VoiceErasures); a session it does not hold
// cannot be read.
type erasuresOf map[string][]storage.ErasedSpan

func (e erasuresOf) VoiceErasures(sessionID string) ([]storage.ErasedSpan, error) {
	spans, ok := e[sessionID]
	if !ok {
		return nil, errors.New("the store cannot read the erased spans")
	}
	return spans, nil
}

// TestSessionAndSegmentChangesReachTheVoice fails if a session start, a
// session end, a session delete (the API's and the GC's) or a segment
// delete, wired as main wires them, does not reach the voice: the start and
// the end through the session manager's stream of meeting facts, the start
// also when the session started before the voice was built, and each segment
// delete with the spans the store says its session's line deletes erased, or
// with none when the store cannot read them.
func TestSessionAndSegmentChangesReachTheVoice(t *testing.T) {
	var link voiceLink
	v := &forgetting{}
	manager := meetingManager(t)

	tell := wireVoiceMeetingFacts(manager, &link)
	s0, err := manager.ManualStartSession(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	// The voice is built after the session started, as main can build it:
	// a pump that already ran would have handed the start on to no voice by
	// then.
	time.Sleep(100 * time.Millisecond)
	link.set(v)
	tell()
	if err := manager.StopSession(t.Context(), s0); err != nil {
		t.Fatal(err)
	}
	link.SessionsDeleted([]string{"s2"})
	waitUntil(t, "the voice to hear the session's end", func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return len(v.ended) > 0
	})

	at := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	erased := erasuresOf{
		"s3": {{From: at, To: at.Add(time.Second)}},
		"s4": {{To: at.Add(2 * time.Second)}, {From: at.Add(3 * time.Second), To: at.Add(4 * time.Second)}},
	}
	controls := &server.ControlHooks{
		DeleteSegment:     func(context.Context, string, int64, int) error { return nil },
		DeleteSegmentText: func(context.Context, string, int64, int) error { return nil },
	}
	wireVoiceSegmentDeletion(controls, &link, erased)
	if err := controls.DeleteSegment(t.Context(), "s3", 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := controls.DeleteSegmentText(t.Context(), "s4", 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := controls.DeleteSegment(t.Context(), "s5", 1, 0); err != nil {
		t.Fatal(err)
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	want := map[string][]string{
		"voice started": {s0}, "voice ended": {s0}, "voice deleted": {"s2"}, "voice segments": {"s3", "s4", "s5"},
	}
	for name, got := range map[string][]string{
		"voice started": v.started, "voice ended": v.ended, "voice deleted": v.deleted, "voice segments": v.segments,
	} {
		if !slices.Equal(got, want[name]) {
			t.Errorf("%s: %v, want %v", name, got, want[name])
		}
	}
	if len(v.spans) != 3 || !slices.Equal(v.spans[0], erased["s3"]) || !slices.Equal(v.spans[1], erased["s4"]) || v.spans[2] != nil {
		t.Errorf("the line deletes reached the voice with the spans %v, want s3's %v, s4's %v, then none for s5, whose spans the store cannot read", v.spans, erased["s3"], erased["s4"])
	}
}
