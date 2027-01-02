package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type mergedHookStore struct {
	session storage.Session
	err     error
}

func (s *mergedHookStore) GetSession(string) (storage.Session, error) {
	return s.session, s.err
}

// mergeAttempt is the context the merge hook runs onSessionMerged with once
// it has started the merge's attempt at session id's refinement
// (mergedSessionHook): it carries that attempt's claim.
func mergeAttempt(id string) context.Context {
	return session.WithRefinementClaim(context.Background(), id, storage.RefinementClaim{})
}

func TestOnSessionMergedRefinesAudioAndSummarizesOnce(t *testing.T) {
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	var summaries int
	onSessionMerged(
		mergeAttempt("merged"),
		&mergedHookStore{session: storage.Session{ID: "merged", AudioPath: "/audio/a.mp3,/audio/b.mp3", StartedAt: started}},
		func(_ context.Context, id, audioPath string, gotStarted time.Time) error {
			if id != "merged" || audioPath != "/audio/a.mp3,/audio/b.mp3" || !gotStarted.Equal(started) {
				t.Fatalf("refine = id:%q audio:%q started:%s", id, audioPath, gotStarted)
			}
			// RefineSession regenerates the merged summary after it publishes.
			summaries++
			return nil
		},
		func(context.Context, string, time.Time) error {
			t.Fatal("hook summarized again after successful refinement")
			return nil
		},
		func(context.Context, string) error { return nil },
		"merged",
	)
	if summaries != 1 {
		t.Fatalf("merged summary calls = %d, want one", summaries)
	}
}

// TestOnSessionMergedSummarizesWithoutAudioOrAfterRefinementFailure: a
// merge that started no attempt at the refinement (the merged session has
// no recording, so the hook's start is refused as not owed) makes its
// summary at once; one whose refinement ended in an error before any commit
// makes it after; one whose attempt recorded its failure
// (session.ErrRefinementFailed) makes none, since that commit made it.
func TestOnSessionMergedSummarizesWithoutAudioOrAfterRefinementFailure(t *testing.T) {
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name      string
		audioPath string
		refineErr error
		summaries int
	}{
		{name: "without audio", summaries: 1},
		{name: "refinement failure before any commit", audioPath: "/audio/a.mp3", refineErr: errors.New("batch unavailable"), summaries: 1},
		{name: "refinement failure the attempt recorded", audioPath: "/audio/a.mp3", refineErr: fmt.Errorf("refine session merged: %w: batch unavailable", session.ErrRefinementFailed)},
	} {
		t.Run(test.name, func(t *testing.T) {
			refined, summarized := 0, 0
			ctx := context.Background()
			if test.audioPath != "" {
				ctx = mergeAttempt("merged")
			}
			onSessionMerged(
				ctx,
				&mergedHookStore{session: storage.Session{ID: "merged", AudioPath: test.audioPath, StartedAt: started}},
				func(context.Context, string, string, time.Time) error {
					refined++
					return test.refineErr
				},
				func(_ context.Context, id string, gotStarted time.Time) error {
					if id != "merged" || !gotStarted.Equal(started) {
						t.Fatalf("summarize = id:%q started:%s", id, gotStarted)
					}
					summarized++
					return nil
				},
				func(context.Context, string) error { return nil },
				"merged",
			)
			if test.audioPath == "" && refined != 0 {
				t.Fatalf("refine calls = %d, want none without audio", refined)
			}
			if summarized != test.summaries {
				t.Fatalf("summary calls = %d, want %d", summarized, test.summaries)
			}
		})
	}
}

// TestOnSessionMergedRestoresRemovedAudioBeforeRefining: a merge that took a
// recording removed from this unit restores it (retryRefinement) and does
// not refine it first. A restore that fails is the merge attempt's outcome,
// which its commit records with the summary (session.ErrRefinementFailed),
// so the hook makes no second summary.
func TestOnSessionMergedRestoresRemovedAudioBeforeRefining(t *testing.T) {
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	retried, summarized := 0, 0
	onSessionMerged(
		mergeAttempt("merged"),
		&mergedHookStore{session: storage.Session{ID: "merged", AudioPath: "/audio/available.mp3", AudioRemovedAt: "2026-11-13T12:00:00Z", StartedAt: started}},
		func(context.Context, string, string, time.Time) error {
			t.Fatal("merge hook refined removed audio without restoring it")
			return nil
		},
		func(_ context.Context, id string, gotStarted time.Time) error {
			if id != "merged" || !gotStarted.Equal(started) {
				t.Fatalf("summary = id:%q started:%s", id, gotStarted)
			}
			summarized++
			return nil
		},
		func(_ context.Context, id string) error {
			if id != "merged" {
				t.Fatalf("retry session = %q", id)
			}
			retried++
			return fmt.Errorf("refine session merged: %w: Drive restore failed", session.ErrRefinementFailed)
		},
		"merged",
	)
	if retried != 1 || summarized != 0 {
		t.Fatalf("removed merge retry=%d summarized=%d, want one retry and no second summary", retried, summarized)
	}
}

// TestOnSessionMergedMakesNoSummaryWhenItsRefinementGaveWay fails if the
// merge hook makes its fallback summary when the merged session's
// refinement, run where its recording is, gave way to a newer attempt at it
// (session.ErrRefinementSuperseded): the newer attempt's outcome stands,
// and it makes the summary.
func TestOnSessionMergedMakesNoSummaryWhenItsRefinementGaveWay(t *testing.T) {
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	refined, summaries := 0, 0
	onSessionMerged(
		mergeAttempt("merged"),
		&mergedHookStore{session: storage.Session{ID: "merged", AudioPath: "/audio/a.mp3", StartedAt: started}},
		func(context.Context, string, string, time.Time) error {
			refined++
			return fmt.Errorf("refine session merged: %w", session.ErrRefinementSuperseded)
		},
		func(context.Context, string, time.Time) error { summaries++; return nil },
		func(context.Context, string) error {
			t.Fatal("the merge restored a recording this unit still has")
			return nil
		},
		"merged",
	)
	if refined != 1 {
		t.Fatalf("control: the merge refined %d times; want once", refined)
	}
	if summaries != 0 {
		t.Errorf("the merge, whose refinement gave way to a newer attempt, made %d fallback summary(ies); want none: the newer attempt summarizes", summaries)
	}
}
