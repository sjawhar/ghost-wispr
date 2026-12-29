package voice

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func TestFailedStoredReplyReadRedeliveryAnnouncesOnce(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	r.l.cfg.Recorder = &failStoredReplyRead{heldRecorder: rec}
	m := message()
	if err := r.l.Deliver(context.Background(), m); err == nil {
		t.Fatal("control: the post-insert read should fail")
	}
	if light.lit() || len(heldRows(rec)) != 1 {
		t.Fatal("control: reply must be stored but not announced")
	}
	for i := range 2 {
		if err := r.l.Deliver(context.Background(), m); err != nil {
			t.Fatalf("redelivery %d: %v", i+1, err)
		}
	}
	eventually(t, "answer sound", func() bool { return r.count("answer_chime") == 1 })
	r.waitSounds() // a second answer sound logs only once it plays
	if !light.lit() || len(light.callsCopy()) != 1 || r.count("answer_ready") != 1 || r.count("answer_chime") != 1 {
		t.Fatalf("redeliveries should announce once: light calls %v, ready %d, sounds %d", light.callsCopy(), r.count("answer_ready"), r.count("answer_chime"))
	}
}

func TestConcurrentRedeliveriesAnnounceStoredReplyOnce(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	r.l.cfg.Recorder = &failStoredReplyRead{heldRecorder: rec}
	m := message()
	if err := r.l.Deliver(context.Background(), m); err == nil {
		t.Fatal("control: the post-insert read should fail")
	}
	const n = 8
	start := make(chan struct{})
	errs := make(chan error, n)
	for range n {
		go func() {
			<-start
			errs <- r.l.Deliver(context.Background(), m)
		}()
	}
	close(start)
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "answer sound", func() bool { return r.count("answer_chime") == 1 })
	r.waitSounds() // a second answer sound logs only once it plays
	if len(heldRows(rec)) != 1 || !light.lit() || len(light.callsCopy()) != 1 || r.count("answer_ready") != 1 || r.count("answer_chime") != 1 {
		t.Fatalf("concurrent deliveries should announce once: light calls %v, ready %d, sounds %d", light.callsCopy(), r.count("answer_ready"), r.count("answer_chime"))
	}
}

func TestStoredReplyAnnouncesAfterStoreRestart(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("sess-1", loopBase); err != nil {
		t.Fatal(err)
	}
	m := message()
	if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: "sess-1", Kind: "reply", EventID: m.EventID, Text: m.Text, At: loopBase, Held: true,
	}); err != nil || !inserted {
		t.Fatalf("control: insert: %v, %v", inserted, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	r, _, light := heldRig(t)
	r.l.cfg.Recorder = store
	for i := range 2 {
		if err := r.l.Deliver(context.Background(), m); err != nil {
			t.Fatalf("delivery after restart %d: %v", i+1, err)
		}
	}
	eventually(t, "answer sound after restart", func() bool { return r.count("answer_chime") == 1 })
	r.waitSounds() // a second answer sound logs only once it plays
	if !light.lit() || len(light.callsCopy()) != 1 || r.count("answer_ready") != 1 || r.count("answer_chime") != 1 {
		t.Fatalf("restart redeliveries should announce once: light calls %v, ready %d, sounds %d", light.callsCopy(), r.count("answer_ready"), r.count("answer_chime"))
	}
}
