package voice_test

import (
	"context"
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

// dgMeeting is one meeting with the Deepgram voice, which ends as the unit
// ends it: a real session.Manager on the real store, the loop's
// BeforeSessionEnd in its hook before the end's write (heldAtTheEnd).
type dgMeeting struct {
	t      *testing.T
	store  *storage.SQLiteStore
	mgr    *session.Manager
	id     string
	device *loudDevice
	r      *dgRig
	atEnd  *heldAtTheEnd
	c      *dgConn
}

// newDGMeeting starts the meeting and wakes the Deepgram voice in it.
func newDGMeeting(t *testing.T) *dgMeeting {
	t.Helper()
	store, mgr, id := startedMeeting(t)
	device := &loudDevice{}
	r := newDGRig(t, func(r *dgRig) { r.rec, r.device, r.session = store, device, id })
	atEnd := &heldAtTheEnd{}
	mgr.SetBeforeSessionEndHook(atEnd.hook(store, r.l.BeforeSessionEnd))
	return &dgMeeting{t: t, store: store, mgr: mgr, id: id, device: device, r: r, atEnd: atEnd, c: r.wake("check the bridge")}
}

// deliver delivers agent-1's message "The bridge is ready.", which is held,
// as the room has not asked for it, and waits until the voice's prompt has
// it.
func (m *dgMeeting) deliver() {
	m.t.Helper()
	message := &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: m.r.clock.Now()}
	if err := m.r.l.Deliver(context.Background(), message); err != nil {
		m.t.Fatal(err)
	}
	if held, err := replyHeld(m.store, m.id); err != nil || !held {
		m.t.Fatalf("control: the delivered message is held %v, %v; want held", held, err)
	}
	waitUntil(m.t, "the message in UpdatePrompt", func() bool {
		return slices.ContainsFunc(m.c.got(dgagenttest.UpdatePrompt), func(f dgagenttest.Frame) bool {
			return strings.Contains(string(f.Raw), message.Text)
		})
	})
}

// reply has the voice say words, with audio of length long, ends the reply
// there if done (AgentAudioDone), and waits until the loop took the words.
func (m *dgMeeting) reply(words string, long time.Duration, done bool) {
	m.t.Helper()
	n := m.c.obs.count(voice.Said)
	m.c.ConversationText("assistant", words)
	m.c.Samples(tone(long))
	if done {
		m.c.AgentAudioDone()
	}
	waitUntil(m.t, "the loop to take the reply's words", func() bool { return m.c.obs.count(voice.Said) > n })
}

// end ends the meeting the way end does, and checks that the message was
// still held as the end began its write and that the store owes want
// notices.
func (m *dgMeeting) end(end meetingEnd, want int) {
	m.t.Helper()
	_, loud := m.device.heard()
	end.close(m.r.closeGate, m.r.l)
	if err := m.mgr.ForceEndSession(context.Background()); err != nil {
		m.t.Fatal(err)
	}
	heldAtEnd := m.atEnd.last(m.t)
	owed, err := m.store.PendingUnheardNotices()
	if err != nil {
		m.t.Fatal(err)
	}
	record := recordRows(m.t, m.store, m.id)
	m.t.Logf("the speaker took %d loud samples before the end; the message held %v as the end began its write; the store owes %+v; the record holds %q", loud, heldAtEnd, owed, record)
	if !heldAtEnd {
		m.t.Error("the message's row was cleared as the end began its write, want it held: the case does not reach the end's rule")
	}
	if len(owed) != want {
		m.t.Errorf("the store owes %d notices %+v, want %d", len(owed), owed, want)
	}
}

// TestADeepgramReplyTheEndCutGetsNoNotice fails if an agent whose held
// message the Deepgram voice was saying when the meeting ended is told that
// nobody heard it. Deepgram confirms a reply's words only once all of its
// audio has played (README, "With the Deepgram voice"), so a reply the end
// cuts is never confirmed: its words reach the record through the loop as
// pending, or unknown once the voice closes. The end's write counts them
// said. The control is the message never said, which owes one notice. Every
// case must find the message still held as the end begins its write.
func TestADeepgramReplyTheEndCutGetsNoNotice(t *testing.T) {
	for _, end := range meetingEnds {
		for _, said := range []bool{false, true} {
			name := end.name + "/control: the voice never said it"
			if said {
				name = end.name + "/the end cut the reply's sound"
			}
			t.Run(name, func(t *testing.T) {
				voice.RunParallel(t)
				m := newDGMeeting(t)
				m.deliver()
				m.r.clock.Advance(time.Second)
				want := 1
				if said {
					want = 0
					_, before := m.device.heard()
					m.reply("The bridge is ready.", 2*time.Second, true)
					waitUntil(t, "the speaker to play a quarter second of the reply", func() bool {
						_, loud := m.device.heard()
						return loud-before >= 48000/4
					})
				}
				m.end(end, want)
			})
		}
	}
}

// TestADeepgramReplyThatSaidAMessageThatCameMidReplyGetsNoNotice fails if an
// agent whose held message came while the Deepgram voice was saying a reply,
// and which that same reply then said, is told that nobody heard it when the
// meeting ends before all of the reply's audio played. Deepgram sends a
// reply's words a sentence at a time, and decides all of them together once
// its audio has played, so the sentence before the message and the
// message's own are undecided together as the end comes. The control is the
// reply's next sentence not the message, which owes one notice.
func TestADeepgramReplyThatSaidAMessageThatCameMidReplyGetsNoNotice(t *testing.T) {
	for _, end := range meetingEnds {
		for _, said := range []bool{false, true} {
			name := end.name + "/control: the reply never said it"
			if said {
				name = end.name + "/the reply said it, and the end cut the reply's sound"
			}
			t.Run(name, func(t *testing.T) {
				voice.RunParallel(t)
				m := newDGMeeting(t)
				_, before := m.device.heard()
				m.reply("One moment, let me look.", 3*time.Second, false)
				waitUntil(t, "the speaker to play a quarter second of the reply", func() bool {
					_, loud := m.device.heard()
					return loud-before >= 48000/4
				})
				m.r.clock.Advance(time.Second)
				m.deliver()
				m.r.clock.Advance(time.Second)
				next, want := "I am still looking.", 1
				if said {
					next, want = "The bridge is ready.", 0
				}
				m.reply(next, 2*time.Second, true)
				m.end(end, want)
			})
		}
	}
}
