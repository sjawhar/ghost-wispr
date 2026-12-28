package voice_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
)

// TestADeepgramReplyTheEndCutGetsNoNotice fails if an agent whose held
// message the Deepgram voice was saying when the meeting ended is told that
// nobody heard it. Deepgram confirms a reply's words only once all of its
// audio has played (README, "With the Deepgram voice"), so a reply the end
// cuts is never confirmed: its words reach the record through the loop as
// pending, or unknown once the voice closes. The end's write counts them
// said. The control is the message never said, which owes one notice. The
// meeting ends as the session manager ends it: the loop's BeforeSessionEnd,
// then the end's write.
func TestADeepgramReplyTheEndCutGetsNoNotice(t *testing.T) {
	ends := []struct {
		name  string
		close func(r *dgRig)
	}{
		{"pause", func(r *dgRig) { r.closeGate() }},
		{"stop", func(r *dgRig) { r.l.Close() }},
		{"end with the gate open", func(*dgRig) {}},
	}
	for _, end := range ends {
		for _, said := range []bool{false, true} {
			name := end.name + "/control: the voice never said it"
			if said {
				name = end.name + "/the end cut the reply's sound"
			}
			t.Run(name, func(t *testing.T) {
				voice.RunParallel(t)
				store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				if err := store.CreateSession("sess-1", time.Now()); err != nil {
					t.Fatal(err)
				}
				device := &loudDevice{}
				r := newDGRig(t, func(r *dgRig) { r.rec, r.device = store, device })
				c := r.wake("check the bridge")
				m := &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}
				if err := r.l.Deliver(context.Background(), m); err != nil {
					t.Fatal(err)
				}
				waitUntil(t, "the message in UpdatePrompt", func() bool {
					return slices.ContainsFunc(c.got(dgagenttest.UpdatePrompt), func(f dgagenttest.Frame) bool {
						return strings.Contains(string(f.Raw), m.Text)
					})
				})
				r.clock.Advance(time.Second)
				if said {
					_, before := device.heard()
					n := c.obs.count(voice.Said)
					c.ConversationText("assistant", "The bridge is ready.")
					c.Samples(tone(2 * time.Second))
					c.AgentAudioDone()
					waitUntil(t, "the loop to take the reply's words", func() bool { return c.obs.count(voice.Said) > n })
					waitUntil(t, "the speaker to play a quarter second of the reply", func() bool {
						_, loud := device.heard()
						return loud-before >= 48000/4
					})
				}
				_, loud := device.heard()
				end.close(r)
				r.l.BeforeSessionEnd("sess-1")
				if err := store.EndSession("sess-1", time.Now(), "", ""); err != nil {
					t.Fatal(err)
				}
				owed, err := store.PendingUnheardNotices()
				if err != nil {
					t.Fatal(err)
				}
				items, err := store.VoiceItems("sess-1")
				if err != nil {
					t.Fatal(err)
				}
				var record []string
				for i := range items {
					if items[i].Kind != "reply" {
						record = append(record, items[i].Kind+":"+items[i].Text+"/"+items[i].Status)
					}
				}
				t.Logf("the speaker took %d loud samples before the end; the store owes %+v; the record holds %q", loud, owed, record)
				want := 1
				if said {
					want = 0
				}
				if len(owed) != want {
					t.Errorf("the store owes %d notices %+v, want %d", len(owed), owed, want)
				}
			})
		}
	}
}
