package voice

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// midSpeech is one meeting on a real store with the fake keeping voice,
// whose speech the test sends event by event.
type midSpeech struct {
	t     *testing.T
	store *storage.SQLiteStore
	r     *loopRig
	c     *fakeTalk
}

func newMidSpeech(t *testing.T) *midSpeech {
	t.Helper()
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
		c.Recorder = store
		c.Red = func() bool { return true }
	})
	return &midSpeech{t: t, store: store, r: r, c: r.wake("check the bridge")}
}

// deliver delivers agent's message text as Envoy event event, and fails the
// test unless the record holds it held.
func (m *midSpeech) deliver(event, agent, text string) {
	m.t.Helper()
	if err := m.r.l.Deliver(context.Background(), &envoy.Message{EventID: event, SourceSession: agent, Text: text, IssuedAt: m.r.clock.Now()}); err != nil {
		m.t.Fatal(err)
	}
	if !m.held(event) {
		m.t.Fatalf("control: the message of %s is not held after its delivery", event)
	}
}

// held reports whether the message of Envoy event event is still held.
func (m *midSpeech) held(event string) bool {
	m.t.Helper()
	item, found, err := m.store.VoiceReplyByEvent(event)
	if err != nil || !found {
		m.t.Fatalf("read the message of %s: found %v, %v", event, found, err)
	}
	return item.Held
}

// said sends words of speech as fragment key.
func (m *midSpeech) said(speech uint64, key, text string) {
	m.c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: key, Text: text})
}

// decided sends the voice's outcome for the fragments keys of speech.
func (m *midSpeech) decided(speech uint64, outcome Outcome, keys ...string) {
	m.c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: keys, Outcome: outcome})
}

// midSpeechEnds are the ways the meeting ends: the three of a running unit,
// and a crash after a pause wrote the voice's rows, whose meeting the next
// start ends (RecoverStaleSessions).
var midSpeechEnds = []string{"pause", "stop", "end with the gate open", "crash after a pause wrote the rows"}

// end ends the meeting as how says, and returns the agents the store owes a
// notice and the said and reply rows of the record, as at kind text/status.
func (m *midSpeech) end(how string) (owed, record []string) {
	m.t.Helper()
	m.c.barrier(m.t)
	switch how {
	case "pause", "crash after a pause wrote the rows":
		m.r.closeGate()
	case "stop":
		m.r.l.Close()
	}
	if strings.HasPrefix(how, "crash") {
		drainRecord(m.t, m.r)
		ended, err := m.store.RecoverStaleSessions(m.t.TempDir(), "")
		if err != nil || !slices.Equal(ended, []string{"sess-1"}) {
			m.t.Fatalf("control: the recovery ended %v, %v; want the meeting sess-1", ended, err)
		}
	} else {
		m.r.l.BeforeSessionEnd("sess-1")
		if err := m.store.EndSession("sess-1", loopBase.Add(time.Hour), "", ""); err != nil {
			m.t.Fatal(err)
		}
	}
	for _, notice := range owedNotices(m.t, m.store) {
		owed = append(owed, notice.Target)
	}
	items, err := m.store.VoiceItems("sess-1")
	if err != nil {
		m.t.Fatal(err)
	}
	for i := range items {
		if items[i].Kind == "said" || items[i].Kind == "reply" {
			record = append(record, items[i].At.Format("15:04:05")+" "+items[i].Kind+" "+items[i].Text+"/"+items[i].Status)
		}
	}
	return owed, record
}

// TestAMessageTheVoiceSaidInTheSpeechUnderWayWhenItCameGetsNoNotice fails if
// an agent whose held message came while the voice was talking, and which
// the voice then said in that same speech, is told that nobody heard it.
// The words of a speech the voice has not decided yet share one said row,
// which takes the time of its first words, and the end counts only the rows
// that began after the message (internal/storage, queueUnheardNotices): the
// words that say the message must begin a row of their own. GPT-Live
// decides no word of a speech before 2 s of quiet, and the Deepgram voice
// none of a reply before all of it played, so a meeting that ends while the
// voice talks, or soon after, finds them undecided, or decides them all
// unknown together as it closes the voice. This holds too for a speech that
// began at the very instant the message came.
//
// The controls: the message said in a speech of its own; the speech's first
// words decided before it came, which split the row; the words decided heard
// together, whose row the loop's own clear ends; the message never said,
// which owes one notice; and the message's words said in that speech before
// it came, which owes one too, as the end must not count words said before
// a message as its saying.
func TestAMessageTheVoiceSaidInTheSpeechUnderWayWhenItCameGetsNoNotice(t *testing.T) {
	const speech = 901
	begin := func(m *midSpeech) {
		m.c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
		m.said(speech, "moment", "One moment, let me look. ")
	}
	// The message comes a second after the words before it, and the voice
	// says it a second later.
	arrive := func(m *midSpeech, event, agent, text string) {
		m.r.clock.Advance(time.Second)
		m.deliver(event, agent, text)
		m.r.clock.Advance(time.Second)
	}
	for _, how := range midSpeechEnds {
		for _, tc := range []struct {
			name  string
			held  []string // the events whose message is still held as the meeting ends
			owed  []string // the agents the end owes a notice
			speak func(m *midSpeech)
		}{
			{
				name: "said in the speech under way, undecided", held: []string{"evt-1"},
				speak: func(m *midSpeech) {
					begin(m)
					arrive(m, "evt-1", "agent-1", "The bridge is ready.")
					m.said(speech, "answer", "The bridge is ready.")
				},
			},
			{
				name: "said in the speech under way, then all its words decided unknown together", held: []string{"evt-1"},
				speak: func(m *midSpeech) {
					begin(m)
					arrive(m, "evt-1", "agent-1", "The bridge is ready.")
					m.said(speech, "answer", "The bridge is ready.")
					m.decided(speech, OutcomeUnknown, "moment", "answer")
					m.c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
				},
			},
			{
				name: "two messages came while it talked, and it said each after it came", held: []string{"evt-1", "evt-2"},
				speak: func(m *midSpeech) {
					begin(m)
					arrive(m, "evt-1", "agent-1", "The bridge is ready.")
					m.said(speech, "answer", "The bridge is ready. ")
					arrive(m, "evt-2", "agent-2", "The tunnel opens on Friday.")
					m.said(speech, "second", "The tunnel opens on Friday.")
				},
			},
			{
				name: "said in the speech under way, which began at the instant it came", held: []string{"evt-1"},
				speak: func(m *midSpeech) {
					begin(m)
					m.deliver("evt-1", "agent-1", "The bridge is ready.")
					m.r.clock.Advance(time.Second)
					m.said(speech, "answer", "The bridge is ready.")
				},
			},
			{
				name: "control: said in a speech of its own", held: []string{"evt-1"},
				speak: func(m *midSpeech) {
					begin(m)
					m.c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
					arrive(m, "evt-1", "agent-1", "The bridge is ready.")
					m.c.send(TalkEvent{Kind: SpeechStarted, Speech: speech + 1})
					m.said(speech+1, "answer", "The bridge is ready.")
				},
			},
			{
				name: "control: the first words decided before it came", held: []string{"evt-1"},
				speak: func(m *midSpeech) {
					begin(m)
					m.decided(speech, OutcomeConfirmed, "moment")
					arrive(m, "evt-1", "agent-1", "The bridge is ready.")
					m.said(speech, "answer", "The bridge is ready.")
				},
			},
			{
				name: "control: all its words decided heard together, which the loop's own clear ends",
				speak: func(m *midSpeech) {
					begin(m)
					arrive(m, "evt-1", "agent-1", "The bridge is ready.")
					m.said(speech, "answer", "The bridge is ready.")
					m.decided(speech, OutcomeConfirmed, "moment", "answer")
				},
			},
			{
				name: "control: never said", held: []string{"evt-1"}, owed: []string{"agent-1"},
				speak: func(m *midSpeech) {
					begin(m)
					arrive(m, "evt-1", "agent-1", "The bridge is ready.")
					m.said(speech, "answer", "I am still looking.")
				},
			},
			{
				name: "control: its words said in the speech before it came", held: []string{"evt-1"}, owed: []string{"agent-1"},
				speak: func(m *midSpeech) {
					m.c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
					m.said(speech, "moment", "The bridge is ready, I think. ")
					arrive(m, "evt-1", "agent-1", "The bridge is ready.")
					m.said(speech, "answer", "I am still looking.")
				},
			},
		} {
			t.Run(how+"/"+tc.name, func(t *testing.T) {
				runParallel(t)
				m := newMidSpeech(t)
				tc.speak(m)
				m.c.barrier(t)
				drainRecord(t, m.r)
				for _, event := range []string{"evt-1", "evt-2"} {
					if _, found, err := m.store.VoiceReplyByEvent(event); err != nil || !found {
						continue
					}
					if held, want := m.held(event), slices.Contains(tc.held, event); held != want {
						t.Fatalf("control: the message of %s is held %v before the end, want %v", event, held, want)
					}
				}
				owed, record := m.end(how)
				t.Logf("the store owes notices to %q; the record holds %q", owed, record)
				if !slices.Equal(owed, tc.owed) {
					t.Errorf("the store owes notices to %q, want %q", owed, tc.owed)
				}
			})
		}
	}
}

// TestAWordAtTheInstantAHeldMessageCameStaysInTheRowUnderWay fails if the
// voice's word at the very instant a held message is stored begins a said row
// of its own. The loop begins a new row only at the voice's first word after
// that instant (saidLocked): the words up to it stay in the row under way, so
// the page shows no line for that word alone, and the message, said after the
// instant, begins the next row and owes no notice. The control has no word at
// that instant.
func TestAWordAtTheInstantAHeldMessageCameStaysInTheRowUnderWay(t *testing.T) {
	const speech = 902
	for _, atInstant := range []bool{true, false} {
		name := "a word at the instant the message came"
		if !atInstant {
			name = "control: no word at that instant"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			m := newMidSpeech(t)
			began := m.r.clock.Now()
			m.c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
			m.said(speech, "moment", "One moment, ")
			m.c.barrier(t)
			m.r.clock.Advance(time.Second)
			m.deliver("evt-1", "agent-1", "The bridge is ready.")
			if atInstant {
				m.said(speech, "look", "let me look. ")
				m.c.barrier(t)
			}
			m.r.clock.Advance(time.Second)
			answered := m.r.clock.Now()
			m.said(speech, "answer", "The bridge is ready.")
			m.c.barrier(t)
			drainRecord(t, m.r)
			owed, record := m.end("end with the gate open")
			t.Logf("the store owes notices to %q; the record holds %q", owed, record)
			var starts []string
			for _, row := range record {
				if fields := strings.Fields(row); len(fields) > 1 && fields[1] == "said" {
					starts = append(starts, fields[0])
				}
			}
			if want := []string{began.Format("15:04:05"), answered.Format("15:04:05")}; !slices.Equal(starts, want) {
				t.Errorf("the said rows begin at %q, want %q: the row under way, and the row the message's words begin", starts, want)
			}
			if len(owed) != 0 {
				t.Errorf("the store owes notices to %q, want none", owed)
			}
		})
	}
}
