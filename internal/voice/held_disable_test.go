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
	runParallel(t)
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
	case <-time.After(testWait):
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
	case <-time.After(testWait):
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
	runParallel(t)
	r, rec, light := heldRig(t)
	conversation := r.wake("check the bridge")
	conversation.toldAtOpen(t)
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
	runParallel(t)
	r, rec, light := heldRig(t)
	conversation := r.wake("check the bridge")
	// The reply below is stored before Deliver fails, so the open's own tell,
	// run late, would tell it.
	conversation.toldAtOpen(t)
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

type blockedAnnouncementRecorder struct {
	*heldRecorder
	entered chan struct{}
	release chan struct{}
}

func (r *blockedAnnouncementRecorder) MarkVoiceReplyAnnounced(id int64, at time.Time) (bool, error) {
	close(r.entered)
	<-r.release
	return r.heldRecorder.MarkVoiceReplyAnnounced(id, at)
}

func TestBlockedAnnouncementMarkerDoesNotBlockVoiceOff(t *testing.T) {
	r, rec, light := heldRig(t)
	var enabled atomic.Bool
	enabled.Store(true)
	r.l.cfg.Enabled = enabled.Load
	blocked := &blockedAnnouncementRecorder{heldRecorder: rec, entered: make(chan struct{}), release: make(chan struct{})}
	r.l.cfg.Recorder = blocked
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(blocked.release) }) })
	done := make(chan error, 1)
	m := message()
	go func() { done <- r.l.Deliver(context.Background(), m) }()
	select {
	case <-blocked.entered:
	case <-time.After(testWait):
		t.Fatal("control: marker did not block")
	}
	if !light.lit() || r.count("answer_ready") != 1 {
		t.Fatal("control: reply was not announced before marker write")
	}
	// The announcement's answer sound plays out while the marker write stays
	// blocked, so that voice-off cuts none and the sound logs once.
	r.waitSounds()
	if n := r.count("answer_chime"); n != 1 {
		t.Fatalf("the announcement played %d answer sounds, want one", n)
	}
	enabled.Store(false)
	stopped := make(chan struct{})
	go func() { r.l.EnabledChanged(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(testWait):
		t.Fatal("voice-off was blocked by the recorder")
	}
	if light.lit() {
		t.Fatal("voice-off did not extinguish the light")
	}
	release.Do(func() { close(blocked.release) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(testWait):
		t.Fatal("delivery did not finish")
	}
	rows := heldRows(rec)
	if len(rows) != 1 || rows[0].AnnouncedAt == nil {
		t.Fatalf("announced reply was not marked: %+v", rows)
	}
	enabled.Store(true)
	r.l.cfg.Recorder = rec
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.waitSounds() // a second answer sound logs only once it plays
	if r.count("answer_ready") != 1 || r.count("answer_chime") != 1 || light.lit() {
		t.Fatalf("redelivery repeated the prior announcement: ready %d, sounds %d, light %v", r.count("answer_ready"), r.count("answer_chime"), light.lit())
	}
}

func TestRedGateClosesDuringReplyInsert(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	var red atomic.Bool
	red.Store(true)
	r.l.cfg.Red = red.Load
	blocked := &blockedReplyRecorder{heldRecorder: rec, entered: make(chan struct{}), release: make(chan struct{})}
	r.l.cfg.Recorder = blocked
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(blocked.release) }) })
	done := make(chan error, 1)
	m := message()
	go func() { done <- r.l.Deliver(context.Background(), m) }()
	select {
	case <-blocked.entered:
	case <-time.After(testWait):
		t.Fatal("control: reply insert did not block")
	}
	red.Store(false)
	release.Do(func() { close(blocked.release) })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	rows := heldRows(rec)
	if len(rows) != 1 || rows[0].AnnouncedAt != nil || light.lit() || r.count("answer_ready") != 0 {
		t.Fatalf("reply was announced with the red gate closed: %+v", rows)
	}
	red.Store(true)
	r.l.cfg.Recorder = rec
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	eventually(t, "answer after red gate reopens", func() bool { return r.count("answer_chime") == 1 })
	r.waitSounds() // a second answer sound logs only once it plays
	if n := r.count("answer_chime"); n != 1 {
		t.Fatalf("the redelivery played %d answer sounds, want one", n)
	}
	if !light.lit() {
		t.Fatal("redelivery did not announce")
	}
}

type blockedStoredReplyRead struct {
	*heldRecorder
	reads   int
	entered chan struct{}
	release chan struct{}
}

func (r *blockedStoredReplyRead) VoiceReplyByEvent(id string) (storage.VoiceItem, bool, error) {
	item, found, err := r.heldRecorder.VoiceReplyByEvent(id)
	r.reads++
	if r.reads == 2 {
		close(r.entered)
		<-r.release
	}
	return item, found, err
}

func TestSessionEndOrDeleteDuringStoredReplyReadDoesNotAnnounce(t *testing.T) {
	runParallel(t)
	for _, mode := range []string{"end", "delete"} {
		t.Run(mode, func(t *testing.T) {
			r, rec, light := heldRig(t)
			blocked := &blockedStoredReplyRead{heldRecorder: rec, entered: make(chan struct{}), release: make(chan struct{})}
			r.l.cfg.Recorder = blocked
			var release sync.Once
			t.Cleanup(func() { release.Do(func() { close(blocked.release) }) })
			done := make(chan error, 1)
			go func() { done <- r.l.Deliver(context.Background(), message()) }()
			select {
			case <-blocked.entered:
			case <-time.After(testWait):
				t.Fatal("control: stored reply read did not block")
			}
			if mode == "end" {
				r.l.SessionEnded("sess-1")
			} else {
				rec.eraseReplies()
				r.l.SessionsDeleted([]string{"sess-1"})
			}
			release.Do(func() { close(blocked.release) })
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("delivery acknowledged a reply while its meeting changed")
				}
			case <-time.After(testWait):
				t.Fatal("delivery did not finish")
			}
			r.waitSounds() // a sound logs only once it starts to play
			if light.lit() || r.count("answer_ready") != 0 || r.count("answer_chime") != 0 {
				t.Fatal("stale reply was announced after its session ended or was deleted")
			}
		})
	}
}

func TestUnannouncedReplyRedeliveryRequiresConsent(t *testing.T) {
	runParallel(t)
	for _, gate := range []string{"voice-off", "red-off"} {
		t.Run(gate, func(t *testing.T) {
			r, rec, light := heldRig(t)
			var open atomic.Bool
			if gate == "voice-off" {
				r.l.cfg.Enabled = open.Load
			} else {
				r.l.cfg.Red = open.Load
			}
			m := message()
			if err := r.l.Deliver(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			rows := heldRows(rec)
			if len(rows) != 1 || rows[0].AnnouncedAt != nil || light.lit() || r.count("answer_ready") != 0 {
				t.Fatalf("closed gate must leave the reply unannounced: %+v", rows)
			}
			open.Store(true)
			if err := r.l.Deliver(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			eventually(t, "answer sound after consent", func() bool { return r.count("answer_chime") == 1 })
			r.waitSounds() // a second answer sound logs only once it plays
			if n := r.count("answer_chime"); n != 1 {
				t.Fatalf("the consented redelivery played %d answer sounds, want one", n)
			}
			rows = heldRows(rec)
			if len(rows) != 1 || rows[0].AnnouncedAt == nil || !light.lit() {
				t.Fatalf("open gate did not announce the reply: %+v", rows)
			}
		})
	}
}

func TestUnannouncedReplyFromEndedOrDeletedSessionIsNotAnnounced(t *testing.T) {
	runParallel(t)
	for _, deleted := range []bool{false, true} {
		name := "ended"
		if deleted {
			name = "deleted"
		}
		t.Run(name, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if err := store.CreateSession("sess-1", loopBase); err != nil {
				t.Fatal(err)
			}
			m := message()
			if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "reply", EventID: m.EventID, Text: m.Text, At: loopBase, Held: true}); err != nil || !inserted {
				t.Fatalf("control: insert = %v, %v", inserted, err)
			}
			if deleted {
				_, err = store.DB().Exec(`DELETE FROM sessions WHERE id = ?`, "sess-1")
			} else {
				err = store.EndSession("sess-1", loopBase.Add(time.Minute), "", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			r, _, light := heldRig(t)
			r.l.cfg.Recorder = store
			if err := r.l.Deliver(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			if light.lit() || r.count("answer_ready") != 0 {
				t.Fatalf("reply from %s session was announced", name)
			}
		})
	}
}

func TestDeliveryCannotAnnounceAfterVoiceIsDisabled(t *testing.T) {
	runParallel(t)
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
	case <-time.After(testWait):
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
	case <-time.After(testWait):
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
	runParallel(t)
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
