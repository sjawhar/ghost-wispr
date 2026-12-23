package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

var wakeClock = time.Date(2026, 11, 19, 15, 0, 0, 0, time.UTC)

func wakeStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// waitForMeeting returns the open meeting once one is open, or fails.
func waitForMeeting(t *testing.T, store *storage.SQLiteStore) storage.Meeting {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		m, err := store.CurrentMeeting(t.Context())
		if err == nil {
			return m
		}
		if !errors.Is(err, sql.ErrNoRows) || time.Now().After(deadline) {
			t.Fatalf("no meeting open after the wake: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// settledBackground runs each job at once on its own goroutine, and Wait
// returns once each has ended.
type settledBackground struct{ done chan struct{} }

func (b *settledBackground) Go(f func(context.Context)) {
	go func() {
		defer func() { b.done <- struct{}{} }()
		f(context.Background())
	}()
}

func (*settledBackground) Run(ctx context.Context, f func(context.Context) error) error {
	return f(ctx)
}

// TestTheWakeOpensAMeeting fails if a wake does not open an office meeting
// at the time it was heard, holding the session recording, or if the voice's
// events stop reaching notify.
func TestTheWakeOpensAMeeting(t *testing.T) {
	runParallel(t)
	store := wakeStore(t)
	if err := store.CreateSession("s1", wakeClock.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	var notified []string
	notify := openMeetingOnWake(func(kind, sessionID string) { notified = append(notified, kind+":"+sessionID) },
		directBackground{}, store, func() bool { return false }, func() time.Time { return wakeClock }, slog.Default())

	notify(voice.EventExchangeStarted, "s1")
	if _, err := store.CurrentMeeting(t.Context()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("an event other than the wake opened a meeting: %v", err)
	}
	notify(voice.EventWakeHeard, "s1")
	m := waitForMeeting(t, store)
	if !m.StartAt.Equal(wakeClock) || m.EventID != "" || len(m.SessionIDs) != 1 || m.SessionIDs[0] != "s1" {
		t.Fatalf("the wake opened %+v; want an office meeting from %s holding s1", m, wakeClock)
	}
	if want := []string{voice.EventExchangeStarted + ":s1", voice.EventWakeHeard + ":s1"}; len(notified) != 2 || notified[0] != want[0] || notified[1] != want[1] {
		t.Fatalf("notify got %v, want %v", notified, want)
	}
}

// TestATestWakeOpensNoMeeting fails if a wake in a test session, or in a
// test span before its session starts, opens a meeting, or if a test with
// neither opens none (the control).
func TestATestWakeOpensNoMeeting(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name     string
		session  string
		testSpan bool
		opens    bool
	}{
		{name: "a test session", session: "test"},
		{name: "a test span before its session", testSpan: true},
		{name: "control: an ordinary wake before its session", opens: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := wakeStore(t)
			if err := store.CreateTestSession("test", wakeClock.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			background := &settledBackground{done: make(chan struct{}, 1)}
			notify := openMeetingOnWake(nil, background, store, func() bool { return tc.testSpan }, func() time.Time { return wakeClock }, slog.Default())
			notify(voice.EventWakeHeard, tc.session)
			select {
			case <-background.done:
			case <-time.After(testWait):
				t.Fatal("the wake's work did not end")
			}
			_, err := store.CurrentMeeting(t.Context())
			if opened := err == nil; opened != tc.opens {
				t.Fatalf("a meeting opened = %v (%v), want %v", opened, err, tc.opens)
			}
		})
	}
}

// blockingOpener holds each OpenMeeting until release closes.
type blockingOpener struct {
	entered chan struct{}
	release chan struct{}
}

func (b *blockingOpener) OpenMeeting(context.Context, time.Time, string) (storage.Meeting, error) {
	b.entered <- struct{}{}
	<-b.release
	return storage.Meeting{ID: "m"}, nil
}

func (*blockingOpener) AddWakeSession(context.Context, string, string, time.Time) error { return nil }

func (*blockingOpener) TestSession(string) (bool, error) { return false, nil }

// TestTheWakeDoesNotWaitForTheStore fails if notify waits for the store to
// open the meeting, which would hold the voice, that may notify under its
// own lock, behind a slow disk.
func TestTheWakeDoesNotWaitForTheStore(t *testing.T) {
	runParallel(t)
	store := &blockingOpener{entered: make(chan struct{}, 1), release: make(chan struct{})}
	defer close(store.release)
	returned := make(chan struct{})
	notify := openMeetingOnWake(nil, directBackground{}, store, func() bool { return false }, time.Now, slog.Default())
	go func() {
		notify(voice.EventWakeHeard, "s1")
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(testWait):
		t.Fatal("notify waited for the store to open the meeting")
	}
	select {
	case <-store.entered:
	case <-time.After(testWait):
		t.Fatal("control: the wake never asked the store to open a meeting")
	}
}

// heldBackground keeps each job until run, as a scheduler that starts the
// wake's open late does.
type heldBackground struct{ jobs []func(context.Context) }

func (b *heldBackground) Go(f func(context.Context)) { b.jobs = append(b.jobs, f) }

func (*heldBackground) Run(ctx context.Context, f func(context.Context) error) error {
	return f(ctx)
}

func (b *heldBackground) run(ctx context.Context) {
	for _, f := range b.jobs {
		f(ctx)
	}
	b.jobs = nil
}

// TestTheWakesSessionJoinsItsMeetingAfterAStop fails if the session the wake
// was heard in is left out of the meeting the wake opens when a stop ends
// it before the open runs, or if a session that started after the wake
// joins it.
func TestTheWakesSessionJoinsItsMeetingAfterAStop(t *testing.T) {
	runParallel(t)
	store := wakeStore(t)
	if err := store.CreateSession("s1", wakeClock.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	background := &heldBackground{}
	notify := openMeetingOnWake(nil, background, store, func() bool { return false }, func() time.Time { return wakeClock }, slog.Default())
	notify(voice.EventWakeHeard, "s1")
	if err := store.EndSession("s1", wakeClock.Add(time.Second), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("s2", wakeClock.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("s2", wakeClock.Add(2*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	notify(voice.EventWakeHeard, "s2")
	background.run(t.Context())
	m := waitForMeeting(t, store)
	if len(m.SessionIDs) != 1 || m.SessionIDs[0] != "s1" {
		t.Fatalf("the meeting the wake opened holds %v, want [s1], the session stopped before the open ran", m.SessionIDs)
	}
}
