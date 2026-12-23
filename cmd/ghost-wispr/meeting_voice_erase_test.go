package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// voiceEraseStore records each EraseMeetingVoices call: its before, and
// whether it ran inside the work the stop waits for.
type voiceEraseStore struct {
	bg      *watchedBackground
	mu      sync.Mutex
	befores []time.Time
	outside int
	err     error
}

func (s *voiceEraseStore) EraseMeetingVoices(_ context.Context, before time.Time) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.befores = append(s.befores, before)
	if !s.bg.inside() {
		s.outside++
	}
	return []string{"a"}, s.err
}

func (s *voiceEraseStore) calls() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.befores...)
}

// TestTheVoiceEraseRunsSevenDaysBehindAsWorkTheStopWaitsFor fails if the
// voice erase does not run at once and then every interval, erasing the
// meetings that ended 7 days or more before each run (R6), runs outside the
// work the stop cuts off and waits for, stops after a pass that failed, or
// keeps running once the stop refuses its passes.
func TestTheVoiceEraseRunsSevenDaysBehindAsWorkTheStopWaitsFor(t *testing.T) {
	bg := &watchedBackground{}
	store := &voiceEraseStore{bg: bg, err: errors.New("disk full")}
	now := time.Date(2026, 12, 22, 21, 0, 0, 0, time.UTC)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	done := goDone(func() {
		eraseMeetingVoices(context.Background(), bg, store, logger, time.Millisecond, func() time.Time { return now })
	})
	waitUntil(t, "two erase passes", func() bool { return len(store.calls()) >= 2 })
	bg.refuse.Store(true)
	if !returnedWithin(done, 5*time.Second) {
		t.Fatal("the voice erase kept running once the stop refused its passes")
	}
	want := time.Date(2026, 12, 15, 21, 0, 0, 0, time.UTC)
	for i, before := range store.calls() {
		if !before.Equal(want) {
			t.Errorf("pass %d erased the meetings ended by %s, want by %s", i, before, want)
		}
	}
	if store.outside != 0 {
		t.Errorf("%d passes ran outside the work the stop waits for", store.outside)
	}
}
