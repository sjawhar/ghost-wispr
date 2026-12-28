package voice

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestTheEndWritesNoOpenWordsOfAVoiceWhoseAudioIsHeld fails if the write
// before a meeting's end (BeforeSessionEnd, writeOpenSaidLocked) writes the
// words of an exchange that has not ended while its talk's audio is held or
// shut: those words may never have played, and the end's write would count
// the held message they hold as said and give its agent no notice. The
// loop's own steps leave no exchange open in such a talk, so the test
// plants one: an open exchange whose voice wrote "The bridge is ready.",
// pending, after agent-1's held message of the same words. The control is
// the same talk with its audio playing, whose words the end must count.
func TestTheEndWritesNoOpenWordsOfAVoiceWhoseAudioIsHeld(t *testing.T) {
	for _, c := range []struct {
		name          string
		held, closing bool
		said, owed    int // said rows written; notices the end queues
	}{
		{"control: its audio plays", false, false, 1, 0},
		{"its audio is held", true, false, 0, 1},
		{"its audio is shut as the talk closes", false, true, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			runParallel(t)
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			message := time.Now().UTC()
			if err := store.CreateSession("sess-1", message.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			l := NewLoop(&LoopConfig{Recorder: store, Session: func() string { return "sess-1" }})
			t.Cleanup(l.Close)
			if _, _, err := store.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "reply", At: message,
				Text: "The bridge is ready.", EventID: "evt-1", Target: "agent-1", Held: true}); err != nil {
				t.Fatal(err)
			}
			said := message.Add(time.Second)
			tk := &talk{held: c.held, inExchange: !c.held, closing: c.closing}
			ex := &loopExchange{n: 1, bound: true, sessionID: "sess-1", talk: tk, openedAt: message.Add(-2 * time.Second),
				heardFrom: message.Add(-2 * time.Second), heardTo: message.Add(-time.Second)}
			ex.said = []*loopSaid{{speech: 1, at: said, status: storage.VoiceDeliveryPending, dirty: true,
				fragments: []*loopFragment{{key: "f1", text: " The bridge is ready.", at: said, speech: 1, ex: ex}}}}
			ex.said[0].fragments[0].row = ex.said[0]
			tk.exchanges = []*loopExchange{ex}
			l.mu.Lock()
			l.talks = append(l.talks, tk)
			l.mu.Unlock()
			// Before the loop's Close, which would close the planted talk.
			t.Cleanup(func() {
				l.mu.Lock()
				defer l.mu.Unlock()
				l.talks = slices.DeleteFunc(l.talks, func(k *talk) bool { return k == tk })
			})

			l.BeforeSessionEnd("sess-1")
			if err := store.EndSession("sess-1", said.Add(time.Second), "", ""); err != nil {
				t.Fatal(err)
			}
			items, err := store.VoiceItems("sess-1")
			if err != nil {
				t.Fatal(err)
			}
			var rows []string
			for i := range items {
				if items[i].Kind == "said" {
					rows = append(rows, items[i].Text+"/"+items[i].Status)
				}
			}
			owed, err := store.PendingUnheardNotices()
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("the record holds said rows %q; the store owes %+v", rows, owed)
			if len(rows) != c.said {
				t.Errorf("the write before the end wrote said rows %q, want %d", rows, c.said)
			}
			if len(owed) != c.owed {
				t.Errorf("the end queued %d notices %+v, want %d", len(owed), owed, c.owed)
			}
		})
	}
}
