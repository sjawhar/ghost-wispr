package voice_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/session"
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
// meeting ends as the unit ends it: a real session.Manager on the real
// store, the loop's BeforeSessionEnd in its hook before the end's write
// (heldAtTheEnd), where every case must find the message still held.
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
				manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
				t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
				id, err := manager.ManualStartSession(context.Background(), "")
				if err != nil {
					t.Fatal(err)
				}
				device := &loudDevice{}
				r := newDGRig(t, func(r *dgRig) { r.rec, r.device, r.session = store, device, id })
				atEnd := &heldAtTheEnd{}
				manager.SetBeforeSessionEndHook(atEnd.hook(store, r.l.BeforeSessionEnd))
				c := r.wake("check the bridge")
				m := &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}
				if err := r.l.Deliver(context.Background(), m); err != nil {
					t.Fatal(err)
				}
				if held, err := replyHeld(store, id); err != nil || !held {
					t.Fatalf("control: the delivered message is held %v, %v; want held", held, err)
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
				if err := manager.ForceEndSession(context.Background()); err != nil {
					t.Fatal(err)
				}
				heldAtEnd := atEnd.last(t)
				owed, err := store.PendingUnheardNotices()
				if err != nil {
					t.Fatal(err)
				}
				items, err := store.VoiceItems(id)
				if err != nil {
					t.Fatal(err)
				}
				var record []string
				for i := range items {
					if items[i].Kind != "reply" {
						record = append(record, items[i].Kind+":"+items[i].Text+"/"+items[i].Status)
					}
				}
				t.Logf("the speaker took %d loud samples before the end; the message held %v as the end began its write; the store owes %+v; the record holds %q", loud, heldAtEnd, owed, record)
				if !heldAtEnd {
					t.Error("the message's row was cleared as the end began its write, want it held: the case does not reach the end's rule")
				}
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
