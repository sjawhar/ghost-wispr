package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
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
	queueUnheardNotice(t, store, "meeting", "worker", "event-1")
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
	notices := voice.NewUnheardNotices(store, agents.noticeOnce, nil, nil)
	wireUnheardNotices(lifetime, runNow{}, notices)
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

// runNow runs background work in the caller's goroutine, as
// session.Manager.Go runs it in its own.
type runNow struct{}

func (runNow) Go(f func(context.Context)) { f(context.Background()) }

// TestAClosedEnvoySessionHoldsTheNotices fails if the unit keeps sending
// queued notices after its Envoy session closed, which turning the voice off
// does: each send would fail and the queue would be read for nothing.
func TestAClosedEnvoySessionHoldsTheNotices(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	session := &adapterSession{id: "pi"}
	lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: voiceStore(t), logger: discardLogger,
		opener: envoyOpener{open: func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
			return session, nil
		}}}
	t.Cleanup(func() { lifetime.Stop(context.Background()) })
	queue := &readCountingQueue{SQLiteStore: store}
	notices := voice.NewUnheardNotices(queue, (&unitAgents{lifetime: lifetime}).noticeOnce, nil, nil)
	wireUnheardNotices(lifetime, runNow{}, notices)
	lifetime.followEnabled(true)
	waitUntil(t, "the Envoy session open", func() bool { return lifetime.current() != nil })
	// The voice is turned off, so the unit has no session to send with: a
	// round must not even read the queue.
	lifetime.followEnabled(false)
	queueUnheardNotice(t, store, "meeting", "worker", "event-1")
	read := queue.reads.Load()
	notices.Send(t.Context())
	if queue.reads.Load() != read {
		t.Fatalf("the closed session read the queue %d times, want none after %d", queue.reads.Load()-read, read)
	}
	if sends := session.sends(); len(sends) != 0 {
		t.Fatalf("the closed session sent %+v, want nothing", sends)
	}
	// Control: the voice turned on again opens the session, and the notice
	// goes then.
	lifetime.followEnabled(true)
	waitUntil(t, "the notice sent once the session is open again", func() bool { return len(session.sends()) == 1 })
}

// TestAnOldRunsCloseLeavesTheNewSessionSending fails if the close of the run
// a turn-off ended shuts the gate of the run the turn-on that followed
// opened: the unit would hold every later notice although its session is
// live. The close is held until the new run is open, as a slow stop holds
// it.
func TestAnOldRunsCloseLeavesTheNewSessionSending(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	session := &adapterSession{id: "pi"}
	lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: voiceStore(t), logger: discardLogger,
		opener: envoyOpener{open: func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
			return session, nil
		}}}
	t.Cleanup(func() { lifetime.Stop(context.Background()) })
	notices := voice.NewUnheardNotices(store, (&unitAgents{lifetime: lifetime}).noticeOnce, nil, nil)
	wireUnheardNotices(lifetime, runNow{}, notices)
	opened := make(chan uint64, 2)
	lifetime.whenOpened(func(generation uint64) { opened <- generation })
	holding, release := make(chan struct{}), make(chan struct{})
	var closes atomic.Int64
	lifetime.whenClosed(func(uint64) {
		if closes.Add(1) == 1 {
			close(holding)
			// The test's end releases a close it never got to release, so
			// a failure ends the test instead of hanging it.
			select {
			case <-release:
			case <-t.Context().Done():
			}
		}
	})
	lifetime.followEnabled(true)
	waitUntil(t, "the first run open", func() bool { return len(opened) == 1 })
	off := make(chan struct{})
	go func() { lifetime.followEnabled(false); close(off) }()
	select {
	case <-holding:
	case <-time.After(testWait):
		t.Fatal("the turn-off ran no close hook for the first run")
	}
	lifetime.followEnabled(true)
	waitUntil(t, "the second run open", func() bool { return len(opened) == 2 })
	close(release)
	select {
	case <-off:
	case <-time.After(testWait):
		t.Fatal("the turn-off did not return once its close hook was released")
	}
	if lifetime.current() == nil {
		t.Fatal("control: the second run's session is not open")
	}
	queueUnheardNotice(t, store, "meeting", "worker", "event-1")
	notices.Send(t.Context())
	if sends := session.sends(); len(sends) != 1 {
		t.Fatalf("the live session sent %+v, want the notice the old run's close must not have held", sends)
	}
}

// TestTheUnitsNoticesFollowItsEnvoySession fails if the wiring the unit
// itself uses — the outbox over the store and the agent sender, bound to the
// Envoy session's runs — does not send a queued notice when that session
// opens. It drives `startUnheardNotices`, the one call `main` makes. That
// the closed session holds later notices is pinned by
// TestAClosedEnvoySessionHoldsTheNotices, which counts the queue's reads: a
// send here would fail on the missing session either way.
func TestTheUnitsNoticesFollowItsEnvoySession(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	queueUnheardNotice(t, store, "meeting", "worker", "event-1")
	session := &adapterSession{id: "pi"}
	lifetime := &envoyLifetime{ctx: t.Context(), url: "http://127.0.0.1:1", store: voiceStore(t), logger: discardLogger,
		opener: envoyOpener{open: func(context.Context, *envoy.Listener, *envoy.SessionConfig) (envoySession, error) {
			return session, nil
		}}}
	t.Cleanup(func() { lifetime.Stop(context.Background()) })
	notices := startUnheardNotices(store, &unitAgents{lifetime: lifetime}, lifetime, runNow{})
	// Control: the outbox holds the notice while the unit has no session.
	notices.Send(t.Context())
	if sends := session.sends(); len(sends) != 0 {
		t.Fatalf("the notice went out before the session opened: %+v", sends)
	}
	lifetime.followEnabled(true)
	waitUntil(t, "the notice sent on the open session", func() bool { return len(session.sends()) == 1 })
	if sent := session.sends()[0]; sent.Target != "worker" || sent.InReplyTo != "event-1" {
		t.Errorf("the notice = %+v, want it to worker in reply to its own message", sent)
	}
	// The voice turned off closes the session, and the next meeting's end
	// sends nothing.
	lifetime.followEnabled(false)
	queueUnheardNotice(t, store, "meeting-2", "worker-2", "event-2")
	notices.Send(t.Context())
	if sends := session.sends(); len(sends) != 1 {
		t.Fatalf("the closed session sent %+v, want only the first notice", sends)
	}
}

// readCountingQueue counts the reads of the notice queue, so a test can see
// whether a round ran at all.
type readCountingQueue struct {
	*storage.SQLiteStore
	reads atomic.Int64
}

func (q *readCountingQueue) PendingUnheardNotices() ([]storage.UnheardNotice, error) {
	q.reads.Add(1)
	return q.SQLiteStore.PendingUnheardNotices()
}

// queueUnheardNotice records a held message from agent session target in a
// new meeting and ends it, which queues the notice the room owes it.
func queueUnheardNotice(t *testing.T, store *storage.SQLiteStore, meeting, target, eventID string) {
	t.Helper()
	if err := store.CreateSession(meeting, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: meeting, Kind: "reply", At: time.Now().UTC(), Text: "The bridge is ready.",
		EventID: eventID, Target: target, Held: true,
	}); err != nil || !inserted {
		t.Fatalf("hold %s's message: inserted %v, %v", target, inserted, err)
	}
	if err := store.EndSession(meeting, time.Now().UTC(), "", ""); err != nil {
		t.Fatal(err)
	}
}

// TestAMeetingsEndSendsTheQueuedNoticesThroughTheStartedVoice fails if the
// exchange loop the unit starts does not carry the notice sender, so a
// meeting's end tells no agent that the room never heard its message.
func TestAMeetingsEndSendsTheQueuedNoticesThroughTheStartedVoice(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	session := &adapterSession{id: "pi"}
	notices := voice.NewUnheardNotices(store, (&unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: session}}}).noticeOnce, nil, nil)
	notices.EnvoyOpened(t.Context(), 1)
	out := audio.NewOutput(audio.OutputConfig{Open: noSpeaker})
	defer func() { _ = out.Close() }()
	var link voiceLink
	if err := startVoice(&voiceDeps{
		output: out, link: &link, recorder: store, notices: notices,
		enabled: func() bool { return true }, session: func() string { return "" },
	}); err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	// Control: nothing is owed yet, so the first end tells nobody.
	link.SessionEnded("meeting-0")
	if sends := session.sends(); len(sends) != 0 {
		t.Fatalf("an end with nothing queued sent %+v, want nothing", sends)
	}
	queueUnheardNotice(t, store, "meeting-1", "worker", "event-1")
	link.SessionEnded("meeting-1")
	sends := session.sends()
	if len(sends) != 1 || sends[0].Target != "worker" || sends[0].InReplyTo != "event-1" {
		t.Fatalf("the end sent %+v, want one notice to worker in reply to its own message", sends)
	}
}
