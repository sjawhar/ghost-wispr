package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

type committedErrorStore struct {
	*storage.SQLiteStore
	failed atomic.Bool
}

//nolint:gocritic // Recorder takes VoiceItem by value.
func (s *committedErrorStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	id, inserted, err := s.SQLiteStore.AddVoiceItem(item)
	if err == nil && item.Kind == "reply" && inserted && s.failed.CompareAndSwap(false, true) {
		return id, inserted, errors.New("connection lost after commit")
	}
	return id, inserted, err
}

type countingWaitingLight struct{ on atomic.Int32 }

func (l *countingWaitingLight) On() { l.on.Add(1) }
func (*countingWaitingLight) Off()  {}

func TestCommittedRecorderErrorRedeliveryAnnouncesOneReply(t *testing.T) {
	db := conciergeStore(t)
	if err := db.CreateSession("meeting", time.Now()); err != nil {
		t.Fatal(err)
	}
	store := &committedErrorStore{SQLiteStore: db}
	light := &countingWaitingLight{}
	loop := voice.NewLoop(&voice.LoopConfig{Recorder: store, Waiting: light, Session: func() string { return "meeting" }})
	t.Cleanup(loop.Close)
	message := &envoy.Message{EventID: "reply", SourceSession: "agent-7", Text: "Ready"}
	if err := loop.Deliver(context.Background(), message); err == nil {
		t.Fatal("control: error after commit was acknowledged")
	}
	rows, err := db.VoiceItems("meeting")
	if err != nil || len(rows) != 1 || !rows[0].Held {
		t.Fatalf("control: reply did not commit: %+v, %v", rows, err)
	}
	if n := light.on.Load(); n != 1 {
		t.Fatalf("committed reply announced %d times, want one", n)
	}
	if err := loop.Deliver(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	rows, err = db.VoiceItems("meeting")
	if err != nil || len(rows) != 1 || !rows[0].Held {
		t.Fatalf("redelivery did not preserve exactly one held reply: %+v, %v", rows, err)
	}
	if n := light.on.Load(); n != 1 {
		t.Fatalf("reply announced %d times after redelivery, want one", n)
	}
}
