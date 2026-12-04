package voice

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type blockedReplyRecorder struct {
	*heldRecorder
	entered chan struct{}
	release chan struct{}
}

//nolint:gocritic // The Recorder interface takes VoiceItem by value.
func (r *blockedReplyRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Kind == "reply" {
		close(r.entered)
		<-r.release
	}
	return r.heldRecorder.AddVoiceItem(item)
}

type endedReplyRecorder struct {
	*storage.SQLiteStore
	entered chan bool
	release chan struct{}
}

//nolint:gocritic // The Recorder interface takes VoiceItem by value.
func (r *endedReplyRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Kind == "reply" {
		r.entered <- item.Held
		<-r.release
	}
	return r.SQLiteStore.AddVoiceItem(item)
}

func TestReplyInsertedAfterSessionEndsIsNotAnnouncedOrSentToVoice(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("sess-1", loopBase); err != nil {
		t.Fatal(err)
	}
	r, _, light := heldRig(t)
	ended := &endedReplyRecorder{SQLiteStore: store, entered: make(chan bool, 1), release: make(chan struct{})}
	r.l.cfg.Recorder = ended
	conversation := r.wake("check the bridge")
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(ended.release) }) })
	done := make(chan error, 1)
	m := message()
	go func() { done <- r.l.Deliver(context.Background(), m) }()
	select {
	case held := <-ended.entered:
		if !held {
			t.Fatal("control: delivery did not consider the session active before insertion")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("control: reply write did not start")
	}
	// Storage ends the session, while the loop's session callback still names it.
	if err := store.EndSession("sess-1", loopBase.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	release.Do(func() { close(ended.release) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delivery did not finish")
	}
	row, found, err := store.VoiceReplyByEvent(m.EventID)
	if err != nil || !found || row.Held {
		t.Fatalf("reply after session end: %+v, found %t, error %v", row, found, err)
	}
	if light.lit() || r.count("answer_ready") != 0 {
		t.Fatal("reply to an ended session was announced")
	}
	for _, text := range conversation.contextsNow() {
		if strings.Contains(text, m.Text) {
			t.Fatal("reply to an ended session was sent to the voice")
		}
	}
}

func TestReplyWithoutEventIDIsAnnouncedFromItsStoredRow(t *testing.T) {
	r, rec, light := heldRig(t)
	conversation := r.wake("check the bridge")
	m := message()
	m.EventID = ""
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if rows := heldRows(rec); len(rows) != 1 || rows[0].Text != m.Text {
		t.Fatalf("held replies: %+v", rows)
	}
	if !light.lit() {
		t.Fatal("held reply was not announced")
	}
	if !slices.ContainsFunc(conversation.contextsNow(), func(text string) bool { return strings.Contains(text, m.Text) }) {
		t.Fatal("held reply was not sent to the voice")
	}
}

type failStoredReplyRead struct {
	*heldRecorder
	reads int
}

func (r *failStoredReplyRead) VoiceReplyByEvent(id string) (storage.VoiceItem, bool, error) {
	r.reads++
	if r.reads == 2 {
		return storage.VoiceItem{}, false, errors.New("stored reply read failed")
	}
	return r.heldRecorder.VoiceReplyByEvent(id)
}

func TestDeliveryDoesNotAnnounceWhenStoredHeldStateCannotBeRead(t *testing.T) {
	r, rec, light := heldRig(t)
	conversation := r.wake("check the bridge")
	r.l.cfg.Recorder = &failStoredReplyRead{heldRecorder: rec}
	m := message()
	if err := r.l.Deliver(context.Background(), m); err == nil {
		t.Fatal("failed read after insert was acknowledged")
	}
	if rows := heldRows(rec); len(rows) != 1 {
		t.Fatalf("control: reply was not stored: %+v", rows)
	}
	if light.lit() || r.count("answer_ready") != 0 {
		t.Fatal("reply was announced without its stored held state")
	}
	for _, text := range conversation.contextsNow() {
		if strings.Contains(text, m.Text) {
			t.Fatal("reply reached the voice without its stored held state")
		}
	}
}

func TestDeliveryCannotAnnounceAfterVoiceIsDisabled(t *testing.T) {
	r, rec, light := heldRig(t)
	var enabled atomic.Bool
	enabled.Store(true)
	r.l.cfg.Enabled = enabled.Load
	blocked := &blockedReplyRecorder{heldRecorder: rec, entered: make(chan struct{}), release: make(chan struct{})}
	r.l.cfg.Recorder = blocked
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(blocked.release) }) })
	done := make(chan error, 1)
	go func() { done <- r.l.Deliver(context.Background(), message()) }()
	select {
	case <-blocked.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("control: reply write did not start")
	}
	enabled.Store(false)
	r.l.EnabledChanged()
	release.Do(func() { close(blocked.release) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delivery did not finish after the store was released")
	}
	if len(heldRows(rec)) != 1 {
		t.Fatal("the delivered result was not held")
	}
	if light.lit() {
		t.Fatal("the disabled voice restarted the waiting light")
	}
	// A mistakenly queued chime plays on a separate goroutine.
	time.Sleep(100 * time.Millisecond)
	if n := r.count("answer_chime"); n != 0 {
		t.Fatalf("the disabled voice restarted the answer sound %d times", n)
	}
}

func TestTurningVoiceOffExtinguishesHeldResult(t *testing.T) {
	r, rec, light := heldRig(t)
	var enabled atomic.Bool
	enabled.Store(true)
	r.l.cfg.Enabled = enabled.Load
	if err := r.l.Deliver(context.Background(), message()); err != nil {
		t.Fatal(err)
	}
	if !light.lit() {
		t.Fatal("control: held result did not light the indicator")
	}
	enabled.Store(false)
	r.l.EnabledChanged()
	if light.lit() {
		t.Fatal("turning voice off left the held-result indication on")
	}
	if len(heldRows(rec)) != 1 {
		t.Fatal("turning voice off removed the held result")
	}
}
