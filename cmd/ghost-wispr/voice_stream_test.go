package main

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// meetingManager is a session manager over a scratch store, as the voice's
// tests need one: no recorder, summarizer or hub, a detector that ends no
// session in a test's time, and its background work, the stream of meeting
// facts' pump included, stopped with the test.
func meetingManager(t *testing.T) *session.Manager {
	t.Helper()
	manager := session.NewManager(voiceStore(t), nil, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	return manager
}

// voiceThroughAManager is meetingManager with v told its stream of meeting
// facts as main wires it (wireVoiceMeetingFacts, then tell): each result a
// transcript callback hands the manager reaches v as the manager kept and
// placed it, with the carry the callback gave it.
func voiceThroughAManager(t *testing.T, v voiceControl) *session.Manager {
	t.Helper()
	manager := meetingManager(t)
	link := &voiceLink{}
	link.set(v)
	wireVoiceMeetingFacts(manager, link)()
	return manager
}

// steadyStream is a live stream with no reconnect and no lag: a point of the
// stream is the audio captured before it, and captured is all of it so far.
type steadyStream struct{ captured time.Duration }

func (s steadyStream) CapturedSince(at time.Duration) time.Duration { return s.captured - at }
func (s steadyStream) Captured() time.Duration                      { return s.captured }
func (steadyStream) CapturedBefore(at time.Duration) time.Duration  { return at }
func (steadyStream) MaxBehind() time.Duration                       { return 0 }

var _ session.LiveStream = steadyStream{}

// factsHeard is a voice that keeps each result it hears and each fact of the
// meeting stream applied to it, in the order they came, and runs each barrier
// in its place, as the loop does.
type factsHeard struct {
	closingsHeard
	mu    sync.Mutex
	got   []voice.Transcript
	facts []any
}

func (h *factsHeard) Heard(t *voice.Transcript) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append(h.got, *t)
	h.facts = append(h.facts, t)
}

func (h *factsHeard) Apply(f any) {
	if b, ok := f.(meeting.Barrier); ok {
		b.Run()
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.facts = append(h.facts, f)
}

// applied is every fact applied so far, results left out.
func (h *factsHeard) applied() []any {
	h.mu.Lock()
	defer h.mu.Unlock()
	var facts []any
	for _, f := range h.facts {
		if _, ok := f.(*voice.Transcript); !ok {
			facts = append(facts, f)
		}
	}
	return facts
}

// heard is every result heard so far.
func (h *factsHeard) heard() []voice.Transcript {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]voice.Transcript(nil), h.got...)
}

// TestALostWordIsTimedOnTheCaptureClock fails if a store's loss of a
// meeting's words reaches the voice as spans other than those the voice
// times the words in: from when the word's start was captured, as the socket
// that heard its result times it (rounded to the nanosecond, as the voice's
// own word times are), through the carry the transcript callback gave the
// result; or, where the socket cannot time it, from when the result reached
// the callback; for the word's length; sorted, and joined where they overlap
// or touch. A word whose carry is not the voice's never reached the voice and
// is left out, and a loss of no word the voice heard tells it nothing.
func TestALostWordIsTimedOnTheCaptureClock(t *testing.T) {
	base := time.Date(2031, 3, 4, 5, 6, 0, 0, time.UTC)
	timedArrived := base.Add(time.Hour)
	timed := &voiceCarry{entered: monoclock.Stamp{Wall: timedArrived}, heardAt: func(at time.Duration) (time.Time, bool, bool) {
		return base.Add(at), true, at < time.Minute
	}}
	untimedArrived := base.Add(2 * time.Hour)
	untimed := &voiceCarry{entered: monoclock.Stamp{Wall: untimedArrived}}
	v := &factsHeard{}
	var link voiceLink
	link.set(v)
	deliver := deliverMeetingFact(&link)
	deliver(session.LostFact{Session: "A", Words: []session.LostWord{
		{Start: 4, End: 4.5, Carry: timed},
		{Start: 1, End: 1.25, Carry: timed},
		{Start: 1.25, End: 2, Carry: timed},   // touches the word before
		{Start: 1.5, End: 1.75, Carry: timed}, // inside those
		// 2.002 s in nanoseconds is a little under 2002000000 as a float:
		// rounded, not truncated.
		{Start: 2.002, End: 2.5, Carry: timed},
		{Start: 90, End: 90.5, Carry: timed}, // past what the socket can time
		{Start: 7, End: 7.75, Carry: untimed},
		{Start: 3, End: 3.5, Carry: "a carry the voice never gave"},
		{Start: 3, End: 3.5},
	}})
	deliver(session.LostFact{Session: "B", Words: []session.LostWord{{Start: 1, End: 2}}})
	want := []any{meeting.Lost{Session: "A", Spans: []meeting.Span{
		{From: base.Add(time.Second), To: base.Add(2 * time.Second)},
		{From: base.Add(2002 * time.Millisecond), To: base.Add(2500 * time.Millisecond)},
		{From: base.Add(4 * time.Second), To: base.Add(4500 * time.Millisecond)},
		{From: timedArrived, To: timedArrived.Add(500 * time.Millisecond)},
		{From: untimedArrived, To: untimedArrived.Add(750 * time.Millisecond)},
	}}}
	if got := v.applied(); !reflect.DeepEqual(got, want) {
		t.Errorf("the voice was told %+v, want %+v", got, want)
	}
}

// TestALineDeleteReachesTheVoiceThroughTheStore fails if a line delete, as
// main wires it (wireSegmentDeletion, then wireVoiceSegmentDeletion over the
// store), does not tell the voice of it once the delete returned, with every
// span the store says the session's line deletes erased its record's words
// in (VoiceErasures): the voice drops what it holds of the session in them.
func TestALineDeleteReachesTheVoiceThroughTheStore(t *testing.T) {
	runParallel(t)
	// A text delete reads no audio: two seconds of silence stand for the
	// recording the words are timed in.
	recording := filepath.Join(t.TempDir(), "recording.wav")
	writePCMWAV(t, recording, 16000, 1, make([]int16, 2*16000))
	hash, err := fileSHA256(recording)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	started := time.Date(2031, 3, 4, 5, 6, 0, 0, time.UTC)
	if err := store.CreateSession("s1", started); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s1", started.Add(time.Minute), recording, ""); err != nil {
		t.Fatal(err)
	}
	words := []storage.RefinedWord{
		{RecordingPath: recording, RecordingSHA256: hash, Ordinal: 0, Text: "Deleted.", Start: 0, End: 0.5},
		{RecordingPath: recording, RecordingSHA256: hash, Ordinal: 1, Text: "Kept.", Start: 1, End: 1.5},
	}
	revision, _, err := storagetest.PublishRefinement(store, "s1", storage.RefinedTranscript(words), "nova-3", words, storage.BuildRefinedSegments(words))
	if err != nil {
		t.Fatal(err)
	}
	segments, err := store.GetSegments("s1")
	if err != nil || len(segments) != 2 {
		t.Fatalf("control: segments %+v, %v; want the two lines", segments, err)
	}
	if spans, err := store.VoiceErasures("s1"); err != nil || len(spans) != 0 {
		t.Fatalf("control: before the delete the store keeps the erased spans %v, %v; want none", spans, err)
	}
	runner := testDeleteRunner(t, &segmentDeleteRunner{store: store, summarize: func(context.Context, string, time.Time) error { return nil }})
	hooks := &server.ControlHooks{}
	wireSegmentDeletion(hooks, newWarningsRegistry(), runner.refused, runner)
	v := &forgetting{}
	var link voiceLink
	link.set(v)
	wireVoiceSegmentDeletion(hooks, &link, store)

	if err := hooks.DeleteSegmentText(t.Context(), "s1", segments[0].ID, revision); err != nil {
		t.Fatal(err)
	}
	want, err := store.VoiceErasures("s1")
	if err != nil || len(want) != 1 {
		t.Fatalf("control: after the delete the store keeps the erased spans %v, %v; want the deleted line's", want, err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if !slices.Equal(v.segments, []string{"s1"}) || len(v.spans) != 1 || !slices.Equal(v.spans[0], want) {
		t.Errorf("the voice was told of line deletes of %v with the spans %v, want one of s1 with the store's %v", v.segments, v.spans, want)
	}
}
