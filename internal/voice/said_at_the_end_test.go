package voice_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// loudDevice is the paced speaker, noting when it took its last loud frame
// and how many samples of loud frames it took.
type loudDevice struct {
	voice.PacedDevice
	mu   sync.Mutex
	last time.Time
	loud int
}

func (d *loudDevice) Write(frame []int16) error {
	err := d.PacedDevice.Write(frame)
	for _, s := range frame {
		if s > 500 || s < -500 {
			d.mu.Lock()
			d.last = time.Now()
			d.loud += len(frame)
			d.mu.Unlock()
			break
		}
	}
	return err
}

// heard is when the speaker took its last loud frame, and how many samples
// of loud frames it took.
func (d *loudDevice) heard() (time.Time, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.last, d.loud
}

// meetingEnd is a way a meeting ends: close is what the unit does to the
// voice before the session manager ends the meeting, given the rig's gate
// closing and its loop.
type meetingEnd struct {
	name  string
	close func(closeGate func(), l *voice.Loop)
}

// meetingEnds are the three ways a meeting ends with a voice in it: a pause
// closes the capture gate first, a stop closes the loop first, and an end
// with the gate open (a new meeting, or the end of a quiet one) closes
// nothing first.
var meetingEnds = []meetingEnd{
	{"pause", func(closeGate func(), _ *voice.Loop) { closeGate() }},
	{"stop", func(_ func(), l *voice.Loop) { l.Close() }},
	{"end with the gate open", func(func(), *voice.Loop) {}},
}

// startedMeeting is a real store and a real session.Manager on it, with a
// meeting started.
func startedMeeting(t *testing.T) (*storage.SQLiteStore, *session.Manager, string) {
	t.Helper()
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
	return store, manager, id
}

// recordRows are the rows of session sessionID's voice record but its
// agents' messages, as kind:text/status.
func recordRows(t *testing.T, store *storage.SQLiteStore, sessionID string) []string {
	t.Helper()
	items, err := store.VoiceItems(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for i := range items {
		if items[i].Kind != "reply" {
			rows = append(rows, items[i].Kind+":"+items[i].Text+"/"+items[i].Status)
		}
	}
	return rows
}

// saidAtTheEnd is one meeting that ends after an agent's message reached the
// voice: the message's row in the store, the speaker, the voice's session,
// and whether the row was held as the end began its write.
type saidAtTheEnd struct {
	t       *testing.T
	store   *storage.SQLiteStore
	manager *session.Manager
	id      string
	device  *loudDevice
	r       *liveRig
	c       *liveConn
	atEnd   *heldAtTheEnd
}

// heldAtTheEnd is the session manager's hook before the end's write: the
// loop's BeforeSessionEnd, then a read of whether the message's row is still
// held, which is what the end's write decides on. A case that finds it
// cleared does not reach the end's rule. The hook can run off the test's
// goroutine, so it keeps the read's error for the test to report.
type heldAtTheEnd struct {
	mu   sync.Mutex
	held []bool // one read per end that ran the hook
	err  error
}

// hook is the session manager's hook: before, then the read of the message's
// row in store.
func (h *heldAtTheEnd) hook(store *storage.SQLiteStore, before func(string)) func(string) {
	return func(sessionID string) {
		before(sessionID)
		held, err := replyHeld(store, sessionID)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.held = append(h.held, held)
		if err != nil && h.err == nil {
			h.err = err
		}
	}
}

// reads are the hook's reads, one per end that ran it, in order. It fails t
// if a read failed.
func (h *heldAtTheEnd) reads(t *testing.T) []bool {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		t.Fatalf("read the message's row as the end began its write: %v", h.err)
	}
	return slices.Clone(h.held)
}

// last is whether the message's row was held as the last end began its
// write. It fails t if no end ran the hook.
func (h *heldAtTheEnd) last(t *testing.T) bool {
	t.Helper()
	reads := h.reads(t)
	if len(reads) == 0 {
		t.Fatal("control: the meeting's end ran no hook before its write")
	}
	return reads[len(reads)-1]
}

// replyHeld reports whether the first reply row of session sessionID, the
// delivered message, is held.
func replyHeld(store *storage.SQLiteStore, sessionID string) (bool, error) {
	items, err := store.VoiceItems(sessionID)
	if err != nil {
		return false, err
	}
	for i := range items {
		if items[i].Kind == "reply" {
			return items[i].Held, nil
		}
	}
	return false, errors.New("the delivered message has no row")
}

// newSaidAtTheEnd starts a meeting (startSaidAtTheEnd), delivers agent-1's
// message (deliver), and waits until 600 ms of the voice's stream have gone.
func newSaidAtTheEnd(t *testing.T) *saidAtTheEnd {
	t.Helper()
	s := startSaidAtTheEnd(t)
	s.deliver()
	s.r.clock.Advance(time.Second)
	waitUntil(t, "the primary clock to reach 600 ms", func() bool { return s.c.PrimarySamples() >= 600*24 })
	return s
}

// startSaidAtTheEnd starts a meeting with a real session.Manager on a real
// store, the loop's BeforeSessionEnd in its hook (heldAtTheEnd), and wakes
// GPT-Live's real session over the fake Live server.
func startSaidAtTheEnd(t *testing.T) *saidAtTheEnd {
	t.Helper()
	store, manager, id := startedMeeting(t)
	device := &loudDevice{}
	r := newLiveRig(t, func(r *liveRig) {
		r.rec, r.device = store, device
		r.session, r.starts = id, map[uint64]string{1: id}
	})
	s := &saidAtTheEnd{t: t, store: store, manager: manager, id: id, device: device, r: r, atEnd: &heldAtTheEnd{}}
	manager.SetBeforeSessionEndHook(s.atEnd.hook(store, r.l.BeforeSessionEnd))
	s.c = r.wake("check the bridge")
	return s
}

// deliver delivers agent-1's message "The bridge is ready.", which is held,
// as the room has not asked for it, and waits until the voice has it.
func (s *saidAtTheEnd) deliver() {
	s.t.Helper()
	if err := s.r.l.Deliver(context.Background(), &envoy.Message{
		EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: s.r.clock.Now(),
	}); err != nil {
		s.t.Fatal(err)
	}
	if !s.held() {
		s.t.Fatal("control: the delivered message is not held")
	}
	waitUntil(s.t, "the voice to get the message", func() bool {
		for _, text := range s.c.contexts() {
			if strings.Contains(text, "The bridge is ready.") {
				return true
			}
		}
		return false
	})
}

// held reports whether the message's row is still held.
func (s *saidAtTheEnd) held() bool {
	s.t.Helper()
	held, err := replyHeld(s.store, s.id)
	if err != nil {
		s.t.Fatal(err)
	}
	return held
}

// end ends the meeting the way end does, and returns the notices the store
// owes after it and the rows of the voice's record, as kind:text/status.
func (s *saidAtTheEnd) end(end meetingEnd) (owed []storage.UnheardNotice, record []string) {
	s.t.Helper()
	end.close(s.r.closeGate, s.r.l)
	if err := s.manager.ForceEndSession(context.Background()); err != nil {
		s.t.Fatal(err)
	}
	owed, err := s.store.PendingUnheardNotices()
	if err != nil {
		s.t.Fatal(err)
	}
	return owed, recordRows(s.t, s.store, s.id)
}

// TestAMessageTheVoiceSaidJustBeforeTheMeetingEndedGetsNoNotice fails if an
// agent whose held message the voice said, to its last sound on the speaker,
// is told that nobody heard it because the meeting ended before GPT-Live
// confirmed the words (2 s with no sound and no text), or while the voice
// still talked. The end's write counts the message said when the said words
// of the voice's record hold its content, confirmed or not (heard, pending
// or unknown). Each way to end runs with two controls: the message never
// said, which owes one notice, and the message whose row the confirmed words
// had already cleared, which owes none.
func TestAMessageTheVoiceSaidJustBeforeTheMeetingEndedGetsNoNotice(t *testing.T) {
	const (
		never   = time.Duration(-1)
		cleared = time.Duration(-2)
		talksOn = time.Duration(-3)
	)
	for _, end := range meetingEnds {
		for _, after := range []time.Duration{never, cleared, talksOn, 100 * time.Millisecond, time.Second, 1800 * time.Millisecond} {
			name := end.name + "/" + after.String() + " after the last sound"
			switch after {
			case never:
				name = end.name + "/control: the voice never said it"
			case cleared:
				name = end.name + "/control: the confirmed words cleared it first"
			case talksOn:
				name = end.name + "/the voice said it and still talks"
			}
			t.Run(name, func(t *testing.T) {
				voice.RunParallel(t)
				s := newSaidAtTheEnd(t)
				if after != never {
					_, before := s.device.heard()
					s.c.timedText(" The bridge is ready.", 600)
					s.c.QueueAudio(tone(600 * time.Millisecond))
					if after == talksOn {
						waitUntil(t, "the speaker to play the message", func() bool { _, n := s.device.heard(); return n-before >= 48000/2 })
						s.c.timedText(" The team also moved the review to Friday.", 0)
						s.c.QueueAudio(tone(6 * time.Second))
						waitUntil(t, "3.5 s of talk after the message began", func() bool { _, n := s.device.heard(); return n-before >= 48000*41/10 })
					} else {
						s.c.WaitSent(t)
						// The last loud frame is the last sound once none came for 100 ms.
						waitUntil(t, "the speaker to play the message to its last sound", func() bool {
							last, n := s.device.heard()
							return n > before && time.Since(last) > 100*time.Millisecond
						})
						if after == cleared {
							waitUntil(t, "the confirmed words to clear the message", func() bool { return !s.held() })
						} else {
							last, _ := s.device.heard()
							time.Sleep(time.Until(last.Add(after)))
						}
					}
				}
				last, loud := s.device.heard()
				since := time.Since(last)
				owed, record := s.end(end)
				heldAtEnd := s.atEnd.last(t)
				t.Logf("the end came %v after the last sound (%d loud samples), the message held %v as the end began its write; the store owes %+v; the record holds %q",
					since.Round(time.Millisecond), loud, heldAtEnd, owed, record)
				// Every case but the cleared control reaches the end's rule
				// only with the message still held as the end's write begins.
				if wantHeld := after != cleared; heldAtEnd != wantHeld {
					t.Errorf("the message's row was held %v as the end began its write, want %v", heldAtEnd, wantHeld)
				}
				want := 0
				if after == never {
					want = 1
				}
				if len(owed) != want {
					t.Errorf("the store owes %d notices %+v, want %d", len(owed), owed, want)
				}
			})
		}
	}
}

// TestAMessageThatCameWhileGPTLiveTalkedAndThatItSaidGetsNoNotice fails if an
// agent whose held message came while GPT-Live was talking, and which the
// voice then said in the same speech, to its last sound on the speaker, is
// told that nobody heard it because the meeting ended 100 ms after that
// sound. GPT-Live decides no word of the speech before 2 s of quiet, so the
// words before the message and the message's own are undecided together as
// the meeting ends. The controls: the message never said, which owes one
// notice, and the message whose row the confirmed words had already cleared.
//
// A pause escapes the fault on this path: GPT-Live's close decides each
// fragment in an event of its own, which splits the row at the message. The
// same fault through a close that decides them together is pinned with the
// fake voice (TestAMessageTheVoiceSaidInTheSpeechUnderWayWhenItCameGetsNoNotice).
func TestAMessageThatCameWhileGPTLiveTalkedAndThatItSaidGetsNoNotice(t *testing.T) {
	const (
		said    = "the voice said it in the speech under way"
		never   = "control: the voice never said it"
		cleared = "control: the confirmed words cleared it first"
	)
	for _, end := range meetingEnds {
		for _, how := range []string{said, never, cleared} {
			t.Run(end.name+"/"+how, func(t *testing.T) {
				voice.RunParallel(t)
				s := startSaidAtTheEnd(t)
				waitUntil(t, "the primary clock to reach 600 ms", func() bool { return s.c.PrimarySamples() >= 600*24 })
				// The wake's start sound ends before the words come, so the
				// loud frames after them are theirs.
				waitUntil(t, "the speaker to end the start sound", func() bool {
					last, n := s.device.heard()
					return n > 0 && time.Since(last) > 100*time.Millisecond
				})
				_, before := s.device.heard()
				saids := s.c.obs.count(voice.Said)
				s.c.timedText(" One moment, let me look.", 0)
				s.c.QueueAudio(tone(1500 * time.Millisecond))
				waitUntil(t, "the loop to take the first words", func() bool { return s.c.obs.count(voice.Said) > saids })
				waitUntil(t, "the speaker to play half a second of the first words", func() bool {
					_, n := s.device.heard()
					return n-before >= 48000/2
				})
				s.r.clock.Advance(time.Second)
				s.deliver()
				s.r.clock.Advance(time.Second)
				_, mid := s.device.heard()
				if how != never {
					s.c.timedText(" The bridge is ready.", 0)
					s.c.QueueAudio(tone(600 * time.Millisecond))
				}
				s.c.WaitSent(t)
				// The last loud frame is the last sound once none came for 100 ms.
				waitUntil(t, "the speaker to play to its last sound", func() bool {
					last, n := s.device.heard()
					return (how == never || n > mid) && time.Since(last) > 100*time.Millisecond
				})
				if how == cleared {
					waitUntil(t, "the confirmed words to clear the message", func() bool { return !s.held() })
				}
				last, loud := s.device.heard()
				since := time.Since(last)
				owed, record := s.end(end)
				heldAtEnd := s.atEnd.last(t)
				t.Logf("the end came %v after the last sound (%d loud samples of the voice), the message held %v as the end began its write; the store owes %+v; the record holds %q",
					since.Round(time.Millisecond), loud-before, heldAtEnd, owed, record)
				if wantHeld := how != cleared; heldAtEnd != wantHeld {
					t.Errorf("the message's row was held %v as the end began its write, want %v", heldAtEnd, wantHeld)
				}
				want := 0
				if how == never {
					want = 1
				}
				if len(owed) != want {
					t.Errorf("the store owes %d notices %+v, want %d", len(owed), owed, want)
				}
			})
		}
	}
}

// TestAMessageWhoseSoundTheEndCutBeforeAnyPlayedGetsNoNotice pins a known
// limit of the end's rule: GPT-Live wrote the message's words, but the
// meeting ended before any of their sound reached the speaker, and the agent
// gets no notice, though nobody heard the message. The record holds the
// words (said, not confirmed), which is all the end's write reads.
func TestAMessageWhoseSoundTheEndCutBeforeAnyPlayedGetsNoNotice(t *testing.T) {
	for _, end := range meetingEnds {
		t.Run(end.name, func(t *testing.T) {
			voice.RunParallel(t)
			s := newSaidAtTheEnd(t)
			// The wake's start sound ends before the words come, so any loud
			// frame after them would be theirs.
			waitUntil(t, "the speaker to end the start sound", func() bool {
				last, n := s.device.heard()
				return n > 0 && time.Since(last) > 100*time.Millisecond
			})
			_, before := s.device.heard()
			saids := s.c.obs.count(voice.Said)
			s.c.timedText(" The bridge is ready.", 600)
			waitUntil(t, "the loop to take the message's words", func() bool { return s.c.obs.count(voice.Said) > saids })
			owed, record := s.end(end)
			_, loud := s.device.heard()
			heldAtEnd := s.atEnd.last(t)
			t.Logf("the speaker took %d loud samples after the words; the message held %v as the end began its write; the store owes %+v; the record holds %q", loud-before, heldAtEnd, owed, record)
			if !heldAtEnd {
				t.Error("the message's row was cleared as the end began its write, want it held: the case does not reach the end's rule")
			}
			if loud != before {
				t.Fatalf("control: the speaker played %d loud samples after the words, want none", loud-before)
			}
			if len(owed) != 0 {
				t.Errorf("the store owes %d notices %+v, want none: the record holds the message's words", len(owed), owed)
			}
			said := false
			for _, row := range record {
				said = said || strings.HasPrefix(row, "said: The bridge is ready./")
			}
			if !said {
				t.Errorf("the record holds %q, want the message's words as said", record)
			}
		})
	}
}

// saidRows are the ids and words of the said rows of session sessionID.
func saidRows(t *testing.T, store *storage.SQLiteStore, sessionID string) (ids []int64, words []string) {
	t.Helper()
	items, err := store.VoiceItems(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		if items[i].Kind == "said" {
			ids, words = append(ids, items[i].ID), append(words, items[i].Text+"/"+items[i].Status)
		}
	}
	return ids, words
}

// TestAFailedEndsRetryQueuesTheNoticesTheEndWould fails if a meeting's end
// that fails after the loop wrote the said words of its open exchange
// (BeforeSessionEnd), and is then retried by the session manager, changes
// which agents are told that nobody heard their message, or writes the said
// words twice. The meeting ends with the capture gate open, the end in which
// that write comes first. agent-1's message, which the voice said to its
// last sound, gets no notice; agent-2's, which the voice never said, gets
// one. The store refuses the first end's clearing write, as a full disk
// would; the retry runs the hook again, and the record must hold the same
// said rows.
func TestAFailedEndsRetryQueuesTheNoticesTheEndWould(t *testing.T) {
	voice.RunParallel(t)
	s := newSaidAtTheEnd(t)
	if err := s.r.l.Deliver(context.Background(), &envoy.Message{
		EventID: "evt-2", SourceSession: "agent-2", Text: "The deploy finished.", IssuedAt: s.r.clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	_, before := s.device.heard()
	s.c.timedText(" The bridge is ready.", 600)
	s.c.QueueAudio(tone(600 * time.Millisecond))
	s.c.WaitSent(t)
	waitUntil(t, "the speaker to play the message to its last sound", func() bool {
		last, n := s.device.heard()
		return n > before && time.Since(last) > 100*time.Millisecond
	})

	if _, err := s.store.DB().Exec(`CREATE TRIGGER refuse_held_clear BEFORE UPDATE OF held ON voice_record
		BEGIN SELECT RAISE(ABORT, 'held clear refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.manager.ForceEndSession(context.Background()); err == nil {
		t.Fatal("control: the end succeeded although the store refused its clearing write")
	}
	if _, err := s.store.DB().Exec(`DROP TRIGGER refuse_held_clear`); err != nil {
		t.Fatal(err)
	}
	firstIDs, firstWords := saidRows(t, s.store, s.id)
	owed, err := s.store.PendingUnheardNotices()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after the failed end the record holds said rows %q; the store owes %+v", firstWords, owed)
	if len(owed) != 0 {
		t.Errorf("the failed end queued %+v, want nothing: its write did not commit", owed)
	}
	if !slices.ContainsFunc(firstWords, func(w string) bool { return strings.HasPrefix(w, " The bridge is ready./") }) {
		t.Fatalf("control: the failed end's hook left said rows %q, want agent-1's message's words", firstWords)
	}

	if err := s.manager.ForceEndSession(context.Background()); err != nil {
		t.Fatalf("the retry of the end: %v", err)
	}
	ids, words := saidRows(t, s.store, s.id)
	owed, err = s.store.PendingUnheardNotices()
	if err != nil {
		t.Fatal(err)
	}
	reads := s.atEnd.reads(t)
	t.Logf("after the retry the record holds said rows %q; the store owes %+v; agent-1's message held %v as each end began its write", words, owed, reads)
	if !slices.Equal(reads, []bool{true, true}) {
		t.Errorf("agent-1's message was held %v as each end began its write, want held at both: each must reach the end's rule", reads)
	}
	if !slices.Equal(ids, firstIDs) {
		t.Errorf("the retry left said rows %v %q, want the failed end's %v %q", ids, words, firstIDs, firstWords)
	}
	if len(owed) != 1 || owed[0].Target != "agent-2" || owed[0].EventID != "evt-2" {
		t.Errorf("the retried end queued %+v, want only agent-2's notice for evt-2", owed)
	}
}
