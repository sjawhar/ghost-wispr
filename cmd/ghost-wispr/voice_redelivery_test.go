package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

var (
	errCommittedReply = errors.New("connection lost after commit")
	errReplyReread    = errors.New("reply reread failed")
)

type committedErrorStore struct {
	*storage.SQLiteStore
	failed     atomic.Bool
	failedRead atomic.Bool
	failReread bool
}

//nolint:gocritic // Recorder takes VoiceItem by value.
func (s *committedErrorStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	id, inserted, err := s.SQLiteStore.AddVoiceItem(item)
	if err == nil && item.Kind == "reply" && inserted && s.failed.CompareAndSwap(false, true) {
		return id, inserted, errCommittedReply
	}
	return id, inserted, err
}

func (s *committedErrorStore) VoiceReplyByEvent(eventID string) (storage.VoiceItem, bool, error) {
	if s.failReread && s.failed.Load() && s.failedRead.CompareAndSwap(false, true) {
		return storage.VoiceItem{}, false, errReplyReread
	}
	return s.SQLiteStore.VoiceReplyByEvent(eventID)
}

type countingWaitingLight struct{ on atomic.Int32 }

func (l *countingWaitingLight) On() { l.on.Add(1) }
func (*countingWaitingLight) Off()  {}

func TestCommittedRecorderErrorRedeliveryAnnouncesOneReply(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name       string
		failReread bool
	}{
		{name: "reread succeeds"},
		{name: "reread fails", failReread: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := voiceStore(t)
			if err := db.CreateSession("meeting", time.Now()); err != nil {
				t.Fatal(err)
			}
			store := &committedErrorStore{SQLiteStore: db, failReread: tc.failReread}
			light := &countingWaitingLight{}
			var redChecks, announcements atomic.Int32
			loop := voice.NewLoop(&voice.LoopConfig{
				Recorder:             store,
				Waiting:              light,
				SessionMarkAndStarts: settledMark("meeting", 0),
				Red: func() bool {
					redChecks.Add(1)
					return true
				},
				// The voice's journal writes the timing lines from its own
				// goroutine, after Deliver returns; the sleep makes each one
				// late every time, as a busy machine can, so a check that
				// read the count before the journal wrote it fails every
				// run, not 5 runs in 500 (INFRA-1027).
				Timing: func(event, _ string, _ monoclock.Stamp, _ ...any) {
					if event == "answer_ready" {
						time.Sleep(50 * time.Millisecond)
						announcements.Add(1)
					}
				},
			})
			t.Cleanup(loop.Close)
			message := &envoy.Message{EventID: "reply", SourceSession: "agent-7", Text: "Ready"}
			wantErr := errCommittedReply
			if tc.failReread {
				wantErr = errReplyReread
			}
			if err := loop.Deliver(context.Background(), message); !errors.Is(err, wantErr) {
				t.Fatalf("control: delivery error = %v, want %v", err, wantErr)
			}
			check := func(stage string, announced bool) {
				t.Helper()
				if !voice.FlushJournal(testWait) {
					t.Fatalf("%s: the voice's journal did not write its lines within testWait", stage)
				}
				rows, err := db.VoiceItems("meeting")
				if err != nil || len(rows) != 1 || !rows[0].Held || rows[0].EventID != message.EventID || rows[0].Text != message.Text || (rows[0].AnnouncedAt != nil) != announced {
					t.Fatalf("%s: reply record = %+v, error %v; want one held reply with announced=%t", stage, rows, err, announced)
				}
				want := int32(0)
				if announced {
					want = 1
				}
				if got := announcements.Load(); got != want {
					t.Fatalf("%s: got %d announcements, want %d", stage, got, want)
				}
				if got := light.on.Load(); got != want {
					t.Fatalf("%s: waiting light activated %d times, want %d", stage, got, want)
				}
			}
			check("after commit error", !tc.failReread)
			for i := 1; i <= 2; i++ {
				if err := loop.Deliver(context.Background(), message); err != nil {
					t.Fatalf("redelivery %d: %v", i, err)
				}
				check("after redelivery", true)
			}
			if redChecks.Load() == 0 {
				t.Fatal("consent red callback was not checked")
			}
		})
	}
}
