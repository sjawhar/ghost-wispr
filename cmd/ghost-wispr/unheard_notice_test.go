package main

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestAQueuedNoticeGoesOutOnTheOpenedEnvoySession fails if the notices a
// meeting's end queued for the agents the room never heard do not reach them
// when the unit's Envoy session opens, if one goes before it opens, or if its
// send does not carry the key the queue keeps, under which Envoy stores one
// message however often the unit sends it (R7).
func TestAQueuedNoticeGoesOutOnTheOpenedEnvoySession(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	if err := store.CreateSession("meeting", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: "meeting", Kind: "reply", At: time.Now().UTC(), Text: "The bridge is ready.",
		EventID: "event-1", Target: "worker", Held: true,
	}); err != nil || !inserted {
		t.Fatalf("hold the worker's message: inserted %v, %v", inserted, err)
	}
	if err := store.EndSession("meeting", time.Now().UTC(), "", ""); err != nil {
		t.Fatal(err)
	}
	queued, err := store.PendingUnheardNotices()
	if err != nil || len(queued) != 1 {
		t.Fatalf("the end queued %v, %v; want the worker's notice", queued, err)
	}

	session := &adapterSession{id: "pi"}
	lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: voiceStore(t), logger: discardLogger,
		opener: envoyOpener{open: func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
			return session, nil
		}}}
	t.Cleanup(func() { lifetime.Stop(context.Background()) })
	agents := &unitAgents{lifetime: lifetime}
	notices := voice.NewUnheardNotices(store, agents.noticeOnce, nil)
	lifetime.opened = func() { notices.EnvoyOpened(t.Context()) }
	// Control: the notice waits while the voice has no Envoy session, and
	// the unit still owes it.
	notices.Send(t.Context())
	if sends := session.sends(); len(sends) != 0 {
		t.Fatalf("the notice went out before the session opened: %+v", sends)
	}

	lifetime.followEnabled(true)
	waitUntil(t, "the notice sent on the open session", func() bool { return len(session.sends()) == 1 })
	sent := session.sends()[0]
	if sent.Target != "worker" || sent.InReplyTo != "event-1" || sent.Reply != envoy.ReplyNone || sent.Message != queued[0].Text {
		t.Errorf("the notice = %+v, want the queued words to worker in reply to its own message, asking for no answer", sent)
	}
	if sent.IdempotencyKey != queued[0].Key {
		t.Errorf("the notice's key = %q, want the queued key %q, so Envoy counts a repeat", sent.IdempotencyKey, queued[0].Key)
	}
	waitUntil(t, "the sent notice forgotten", func() bool {
		left, err := store.PendingUnheardNotices()
		return err == nil && len(left) == 0
	})
}
