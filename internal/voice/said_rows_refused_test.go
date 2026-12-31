package voice

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// refuseSaidRows makes the store refuse every write of a said row from now
// on, as a full disk or a damaged table would.
func (m *midSpeech) refuseSaidRows() {
	m.t.Helper()
	for _, trigger := range []string{
		`CREATE TRIGGER refuse_said_insert BEFORE INSERT ON voice_record WHEN NEW.kind = 'said'
			BEGIN SELECT RAISE(ABORT, 'said row refused'); END`,
		`CREATE TRIGGER refuse_said_update BEFORE UPDATE ON voice_record WHEN OLD.kind = 'said'
			BEGIN SELECT RAISE(ABORT, 'said row refused'); END`,
	} {
		if _, err := m.store.DB().Exec(trigger); err != nil {
			m.t.Fatal(err)
		}
	}
}

// TestTheNoticeOfAHeldMessageDoesNotHangOnTheSaidRowsTheStoreTakes fails if
// whether an agent is told that nobody heard its held message depends on
// whether the store took the voice's said rows: the loop decides from its
// own words. The store refuses every said row from the moment the case says,
// as a full disk would, and each case runs at each way a meeting ends,
// including the start's recovery after a crash. The controls are the same
// cases with every row taken, which owe the same notices, and the message
// the voice never said, which owes one.
func TestTheNoticeOfAHeldMessageDoesNotHangOnTheSaidRowsTheStoreTakes(t *testing.T) {
	const speech = 905
	for _, how := range midSpeechEnds {
		for _, c := range []struct {
			name string
			say  func(m *midSpeech, refuse func())
			owed int
		}{
			{"said, every row of it refused", func(m *midSpeech, refuse func()) {
				refuse()
				m.say(voiceWord{"a", " The bridge is ready.", speech, OutcomeUnknown})
			}, 0},
			{"said by a later fragment of the speech, after the refusals began", func(m *midSpeech, refuse func()) {
				m.say(voiceWord{"a", " One moment.", speech, OutcomeUnknown})
				drainRecord(m.t, m.r)
				refuse()
				m.say(voiceWord{"b", " The bridge is ready.", speech, OutcomeUnknown})
			}, 0},
			{"its words held after a prefix of the speech, the held row refused", func(m *midSpeech, refuse func()) {
				m.say(voiceWord{"a", " One moment.", speech, 0}, voiceWord{"b", " The bridge is ready.", speech, 0})
				drainRecord(m.t, m.r)
				refuse()
				m.decided(speech, OutcomeUnknown, "a")
				m.decided(speech, OutcomeHeld, "b")
			}, 1},
			{"control: never said", func(m *midSpeech, refuse func()) {
				refuse()
				m.say(voiceWord{"a", " The review moved to Friday.", speech, OutcomeUnknown})
			}, 1},
		} {
			for _, refused := range []bool{true, false} {
				name := how + "/" + c.name
				if !refused {
					name += "/control: every row taken"
				}
				t.Run(name, func(t *testing.T) {
					runParallel(t)
					m := newMidSpeech(t)
					m.deliver("evt-1", "agent-1", "The bridge is ready.")
					m.r.clock.Advance(time.Second)
					c.say(m, func() {
						if refused {
							m.refuseSaidRows()
						}
					})
					owed, record := m.end(how)
					t.Logf("the store owes notices to %q; the record holds %q", owed, record)
					if len(owed) != c.owed {
						t.Errorf("the store owes %d notices, want %d", len(owed), c.owed)
					}
				})
			}
		}
	}
}

// TestAHeldMessageWhoseHeldWordsTheStoreRefusesStillGetsItsNotice fails if
// an agent whose message the voice held back is told nothing because the
// store refused the row that would have stored those words held: the
// meeting's end begins with the words of the message not decided yet, the
// voice then decides them held, and the store refuses each new said row
// from then on. The end's write, and the start's recovery of the record as
// the disk held it once the voice closed, owe the message its notice. The
// control is the same end with every row taken.
func TestAHeldMessageWhoseHeldWordsTheStoreRefusesStillGetsItsNotice(t *testing.T) {
	const speech = 907
	for _, refused := range []bool{true, false} {
		for _, recovery := range []bool{false, true} {
			name := fmt.Sprintf("recovery=%v", recovery)
			if !refused {
				name = "control: every row taken/" + name
			}
			t.Run(name, func(t *testing.T) {
				runParallel(t)
				m := newMidSpeech(t)
				m.deliver("evt-1", "agent-1", "The bridge is ready.")
				m.r.clock.Advance(time.Second)
				m.c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
				m.said(speech, "a", "One moment. ")
				m.said(speech, "b", "The bridge is ready.")
				m.c.barrier(t)
				release := m.c.gate(func(g chan struct{}) { m.c.closeGate = g })
				defer release()
				m.r.closeGate()
				m.r.l.BeforeSessionEnd("sess-1")
				if refused {
					if _, err := m.store.DB().Exec(`CREATE TRIGGER refuse_said_insert BEFORE INSERT ON voice_record WHEN NEW.kind = 'said'
						BEGIN SELECT RAISE(ABORT, 'said row refused'); END`); err != nil {
						t.Fatal(err)
					}
				}
				m.decided(speech, OutcomeUnknown, "a")
				m.decided(speech, OutcomeHeld, "b")
				release()
				drainRecord(t, m.r)
				eventually(t, "the conversation gone", func() bool {
					m.r.l.mu.Lock()
					defer m.r.l.mu.Unlock()
					return len(m.r.l.talks) == 0
				})
				drainRecord(t, m.r)
				store := m.store
				if recovery {
					image := filepath.Join(t.TempDir(), "crash.db")
					if _, err := store.DB().Exec(`VACUUM INTO ?`, image); err != nil {
						t.Fatal(err)
					}
					next, err := storage.NewSQLiteStore(image)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = next.Close() }()
					if _, err := next.RecoverStaleSessions(t.TempDir(), ""); err != nil {
						t.Fatal(err)
					}
					store = next
				} else if err := store.EndSession("sess-1", loopBase.Add(time.Hour), "", ""); err != nil {
					t.Fatal(err)
				}
				if owed := owedNotices(t, store); len(owed) != 1 {
					t.Errorf("the store owes %+v, want agent-1's one notice: a message the voice held back got none", owed)
				}
			})
		}
	}
}
