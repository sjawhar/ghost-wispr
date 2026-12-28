package voice

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// sentNotice is one send a fake Envoy saw.
type sentNotice struct{ to, inReplyTo, text, key string }

// noticeEnvoy is Envoy as a notice's send meets it: it stores one message
// for every send under one idempotency key, and answers a repeat as it
// answers the send it stored. fail, when set, fails every send.
type noticeEnvoy struct {
	stored []sentNotice
	sends  []sentNotice
	fail   error
}

func (e *noticeEnvoy) send(_ context.Context, to, inReplyTo, text, key string) error {
	e.sends = append(e.sends, sentNotice{to, inReplyTo, text, key})
	if e.fail != nil {
		return e.fail
	}
	for _, held := range e.stored {
		if held.key == key {
			return nil
		}
	}
	e.stored = append(e.stored, sentNotice{to, inReplyTo, text, key})
	return nil
}

// noticeStore is a store on its own file, with path so a test can reopen it.
func noticeStore(t *testing.T, path string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// recordMeeting starts recorder session id.
func recordMeeting(t *testing.T, store *storage.SQLiteStore, id string) {
	t.Helper()
	if err := store.CreateSession(id, loopBase); err != nil {
		t.Fatal(err)
	}
}

// holdAgentMessage records the message Envoy event eventID carried from
// agent session target as a held result of recorder session sessionID, as a
// delivery does (Loop.Deliver), and returns its row id.
func holdAgentMessage(t *testing.T, store *storage.SQLiteStore, sessionID, target, eventID string) int64 {
	t.Helper()
	id, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: sessionID, Kind: "reply", At: loopBase, Text: "The bridge is ready.",
		EventID: eventID, Target: target, Held: true,
	})
	if err != nil || !inserted {
		t.Fatalf("hold the message of %s: inserted %v, %v", target, inserted, err)
	}
	return id
}

// endMeeting ends recorder session id, as the session manager does.
func endMeeting(t *testing.T, store *storage.SQLiteStore, id string) {
	t.Helper()
	if err := store.EndSession(id, loopBase.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
}

// openNotices is the outbox of the queued notices, with its Envoy session
// already open.
func openNotices(t *testing.T, store NoticeStore, envoy *noticeEnvoy) *Outbox {
	t.Helper()
	return openNoticesOn(t, store, envoy, nil)
}

// openNoticesOn is openNotices on clock, for a test that moves time. The
// gate closes when the test ends, so no retry round outlives it.
func openNoticesOn(t *testing.T, store NoticeStore, envoy *noticeEnvoy, clock LoopTime) *Outbox {
	t.Helper()
	notices := NewUnheardNotices(store, envoy.send, clock, nil, t.Logf)
	t.Cleanup(func() { notices.EnvoyClosed(^uint64(0)) })
	notices.EnvoyOpened(context.Background(), 1)
	return notices
}

// workingNotices is the outbox of the queued notices, sent through send, with
// its work (OutboxConfig.Go) run on goroutines apart from their caller, as
// the unit's session.Manager.Go runs it: a round SendSoon or a retry starts
// does not run in the caller. settle waits for the work started so far. The
// caller opens the Envoy session; when the test ends the session closes and
// the work settles, so no round outlives the store.
func workingNotices(t *testing.T, store NoticeStore, send MessageSender, clock LoopTime) (notices *Outbox, settle func()) {
	t.Helper()
	var work sync.WaitGroup
	notices = NewUnheardNotices(store, send, clock, func(f func(context.Context)) {
		work.Add(1)
		go func() {
			defer work.Done()
			f(context.Background())
		}()
	}, t.Logf)
	t.Cleanup(func() {
		notices.EnvoyClosed(^uint64(0))
		work.Wait()
	})
	return notices, work.Wait
}

// owedNotices are the notices the store still owes.
func owedNotices(t *testing.T, store *storage.SQLiteStore) []storage.UnheardNotice {
	t.Helper()
	notices, err := store.PendingUnheardNotices()
	if err != nil {
		t.Fatal(err)
	}
	return notices
}

// heldKinds are the kinds of the rows of recorder session sessionID that are
// still held.
func heldKinds(t *testing.T, store *storage.SQLiteStore, sessionID string) []string {
	t.Helper()
	items, err := store.VoiceItems(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for i := range items {
		if items[i].Held {
			kinds = append(kinds, items[i].Kind)
		}
	}
	return kinds
}

// TestAFailedSendKeepsItsNoticeUntilItsAgeRetiresIt fails if the unit sends
// a notice for ever, or gives up on one an agent that comes back could still
// take. Envoy reports a session gone an hour after it last registered, and a
// session resumed under that id registers again, so only the time the unit
// has been trying retires a notice whose agent is away.
func TestAFailedSendKeepsItsNoticeUntilItsAgeRetiresIt(t *testing.T) {
	runParallel(t)
	for name, fail := range map[string]error{
		"the agent's session is gone":   &envoy.ListenerError{Path: "/v1/messages/send", Status: http.StatusNotFound, State: string(envoy.StateGone)},
		"the send failed on the way":    errors.New("the listener did not answer"),
		"the listener refused the send": &envoy.ListenerError{Path: "/v1/messages/send", Status: http.StatusTooManyRequests},
	} {
		t.Run(name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
			endMeeting(t, store, "sess-1")
			envoyFake := &noticeEnvoy{fail: fail}
			clock := fakeclock.New(t, loopBase)
			openNoticesOn(t, store, envoyFake, clock)
			if len(envoyFake.sends) != 1 {
				t.Fatalf("control: the round sent %v, want the one notice", envoyFake.sends)
			}
			if owed := owedNotices(t, store); len(owed) != 1 {
				t.Fatalf("after %s the store owes %v, want the notice kept for the agent's return", name, owed)
			}
			// The unit keeps trying while the three days run, on its own
			// retry timer.
			clock.Advance(71 * time.Hour)
			tries := len(envoyFake.sends)
			if tries < 2 || len(owedNotices(t, store)) != 1 {
				t.Fatalf("at 71 hours the unit sent %d notices and owes %v, want more tries and the notice kept", tries, owedNotices(t, store))
			}
			// Three days into the trying it gives up.
			clock.Advance(2 * time.Hour)
			if owed := owedNotices(t, store); len(owed) != 0 {
				t.Fatalf("at 73 hours the store still owes %v, want the notice retired", owed)
			}
			retired := len(envoyFake.sends)
			clock.Advance(10 * unheardNoticeRetry)
			if len(envoyFake.sends) != retired {
				t.Errorf("after the notice was retired the unit sent %d more, want none", len(envoyFake.sends)-retired)
			}
		})
	}
}

// TestANoticeQueuedWhileTheVoiceWasOffIsNotRetiredUnsent fails if a notice
// is retired before its first send: one queued more than three days before
// the voice came on, or one whose stored time cannot be read, would be
// dropped before any agent could be told. Both bounds apply only after a
// failed send (unheardNoticeKept).
func TestANoticeQueuedWhileTheVoiceWasOffIsNotRetiredUnsent(t *testing.T) {
	runParallel(t)
	for name, queuedAt := range map[string]string{
		"a week before the voice came on": loopBase.Add(-7 * 24 * time.Hour).Format("2006-01-02T15:04:05.000000000Z07:00"),
		"no time a clock wrote":           "not a time",
	} {
		t.Run(name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
			endMeeting(t, store, "sess-1")
			if _, err := store.DB().Exec(`UPDATE unheard_notices SET queued_at = ?`, queuedAt); err != nil {
				t.Fatal(err)
			}
			envoyFake := &noticeEnvoy{}
			openNoticesOn(t, store, envoyFake, fakeclock.New(t, loopBase))
			if len(envoyFake.stored) != 1 || envoyFake.stored[0].to != "agent-1" {
				t.Fatalf("with %s the open stored %v, want the agent's notice", name, envoyFake.stored)
			}
		})
	}
}

// TestANoticeAnAgentNeverTakesIsRetiredAcrossRestarts fails if every start
// gives a notice three days again: the unit would send one to an agent that
// never comes back for ever, five minutes apart, and the queue would hold a
// row for each. The notice's queued time bounds the trying, and a restart
// does not move it.
func TestANoticeAnAgentNeverTakesIsRetiredAcrossRestarts(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	endMeeting(t, store, "sess-1")
	// The unit has been owed this notice for four days, and this start is
	// its newest: the time it has been trying in this run says nothing.
	if _, err := store.DB().Exec(`UPDATE unheard_notices SET queued_at = ?`,
		time.Now().UTC().Add(-4*24*time.Hour).Format("2006-01-02T15:04:05.000000000Z07:00")); err != nil {
		t.Fatal(err)
	}
	envoyFake := &noticeEnvoy{fail: errors.New("the listener did not answer")}
	openNoticesOn(t, store, envoyFake, fakeclock.New(t, time.Now().UTC()))
	if len(envoyFake.sends) != 1 {
		t.Fatalf("control: the start sent %v, want one try before it gives up", envoyFake.sends)
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("after a try four days on the store still owes %v, want the notice retired", owed)
	}
}

// TestAFailedNoticeIsTriedAgainOnATimer fails if a notice whose send failed
// waits for the next meeting's end or the next Envoy open: a single outage
// would then leave an agent unnotified for as long as the room is quiet.
func TestAFailedNoticeIsTriedAgainOnATimer(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	endMeeting(t, store, "sess-1")
	envoyFake := &noticeEnvoy{fail: errors.New("the listener did not answer")}
	clock := fakeclock.New(t, loopBase)
	openNoticesOn(t, store, envoyFake, clock)
	if len(envoyFake.sends) != 1 || len(envoyFake.stored) != 0 {
		t.Fatalf("control: the first round sent %v and stored %v, want one failed send", envoyFake.sends, envoyFake.stored)
	}
	// Envoy answers again, and nothing else happens in the room.
	envoyFake.fail = nil
	clock.Advance(unheardNoticeRetry)
	if len(envoyFake.stored) != 1 || envoyFake.stored[0].to != "agent-1" {
		t.Fatalf("after the retry the unit stored %v, want the agent's notice", envoyFake.stored)
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the store still owes %v, want none", owed)
	}
	// With nothing owed the timer stops, so the unit does not read the queue
	// for ever.
	armed := clock.Started(unheardNoticeRetry)
	clock.Advance(10 * unheardNoticeRetry)
	if clock.Started(unheardNoticeRetry) != armed {
		t.Errorf("an empty queue armed %d more retries, want none", clock.Started(unheardNoticeRetry)-armed)
	}
}

// readFailsOnce is the store with one read of its notice queue failing: the
// read numbered failAt, counting from one.
type readFailsOnce struct {
	*storage.SQLiteStore
	reads  int
	failAt int
}

func (s *readFailsOnce) PendingUnheardNotices() ([]storage.UnheardNotice, error) {
	s.reads++
	if s.reads == s.failAt {
		return nil, errors.New("the store could not read its notice queue")
	}
	return s.SQLiteStore.PendingUnheardNotices()
}

// TestANoticeWhoseQueueReadFailedIsTriedAgainOnATimer fails if a round that
// cannot read the queue leaves no retry: the notices it holds would wait for
// the next meeting's end or Envoy open, though the store answers again and
// the room stays quiet. A read fails at the open's round, or at the round of
// the retry an earlier failed send armed.
func TestANoticeWhoseQueueReadFailedIsTriedAgainOnATimer(t *testing.T) {
	runParallel(t)
	for name, failAt := range map[string]int{"the open's read": 1, "a retry's read": 2} {
		t.Run(name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
			endMeeting(t, store, "sess-1")
			queue := &readFailsOnce{SQLiteStore: store, failAt: failAt}
			envoyFake := &noticeEnvoy{}
			if failAt == 2 {
				// The open's send fails, so it arms a retry, whose read fails.
				envoyFake.fail = errors.New("the listener did not answer")
			}
			clock := fakeclock.New(t, loopBase)
			openNoticesOn(t, queue, envoyFake, clock)
			if failAt == 2 {
				clock.Advance(unheardNoticeRetry)
				envoyFake.fail = nil
			}
			if queue.reads != failAt || len(envoyFake.stored) != 0 {
				t.Fatalf("control: the unit read the queue %d times and stored %v, want %d reads, the last one failed, and nothing stored", queue.reads, envoyFake.stored, failAt)
			}
			// The store answers again, and nothing else happens in the room.
			clock.Advance(unheardNoticeRetry)
			if len(envoyFake.stored) != 1 || envoyFake.stored[0].to != "agent-1" {
				t.Fatalf("after the failed read and one retry interval the unit stored %v after %d reads, want the agent's notice", envoyFake.stored, queue.reads)
			}
			if owed := owedNotices(t, store); len(owed) != 0 {
				t.Fatalf("the store still owes %v, want none", owed)
			}
		})
	}
}

// TestANoticeTheStoreCouldNotQueryIsTriedAgainOnATimer fails if a failed
// query of the store's own notice queue leaves no retry: the failure above,
// through SQLite, with the queue's table out of reach for the open's round.
func TestANoticeTheStoreCouldNotQueryIsTriedAgainOnATimer(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	endMeeting(t, store, "sess-1")
	if _, err := store.DB().Exec(`ALTER TABLE unheard_notices RENAME TO unheard_notices_away`); err != nil {
		t.Fatal(err)
	}
	envoyFake := &noticeEnvoy{}
	clock := fakeclock.New(t, loopBase)
	openNoticesOn(t, store, envoyFake, clock)
	if len(envoyFake.sends) != 0 {
		t.Fatalf("control: the open sent %v with the queue's table out of reach, want nothing", envoyFake.sends)
	}
	if _, err := store.DB().Exec(`ALTER TABLE unheard_notices_away RENAME TO unheard_notices`); err != nil {
		t.Fatal(err)
	}
	clock.Advance(unheardNoticeRetry)
	if len(envoyFake.stored) != 1 || envoyFake.stored[0].to != "agent-1" {
		t.Fatalf("after the failed query and one retry interval the unit stored %v, want the agent's notice", envoyFake.stored)
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the store still owes %v, want none", owed)
	}
}

// TestANoticeTheStoreCouldNotForgetIsForgottenOnATimer fails if a round whose
// delete of a sent notice fails leaves no retry: the row would stay owed until
// the next meeting's end or Envoy open. The retry sends it again under its
// own key, which Envoy stores once, and then deletes it.
func TestANoticeTheStoreCouldNotForgetIsForgottenOnATimer(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	endMeeting(t, store, "sess-1")
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_forget BEFORE DELETE ON unheard_notices BEGIN SELECT RAISE(FAIL, 'forget refused'); END`); err != nil {
		t.Fatal(err)
	}
	envoyFake := &noticeEnvoy{}
	clock := fakeclock.New(t, loopBase)
	openNoticesOn(t, store, envoyFake, clock)
	if owed := owedNotices(t, store); len(envoyFake.stored) != 1 || len(owed) != 1 {
		t.Fatalf("control: the open stored %v and the store owes %v, want the notice stored and its row kept by the refused delete", envoyFake.stored, owed)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_forget`); err != nil {
		t.Fatal(err)
	}
	clock.Advance(unheardNoticeRetry)
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("after the store recovered and one retry interval the store still owes %v, want the notice deleted", owed)
	}
	if len(envoyFake.sends) != 2 || len(envoyFake.stored) != 1 {
		t.Errorf("the unit sent %v and Envoy stored %v, want the retry's send under the same key stored once", envoyFake.sends, envoyFake.stored)
	}
}

// TestARetiredNoticeTheStoreCouldNotForgetIsNotTriedAfresh fails if a round
// whose delete of a retired notice fails also forgets how long the unit has
// been trying it: the retry would find the notice new and send it for three
// more days. The queued time of this one cannot be read, so the trying time
// is its only bound. The retry's attempt finds it still retired and deletes
// it, and no send follows.
func TestARetiredNoticeTheStoreCouldNotForgetIsNotTriedAfresh(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	endMeeting(t, store, "sess-1")
	if _, err := store.DB().Exec(`UPDATE unheard_notices SET queued_at = 'not a time'`); err != nil {
		t.Fatal(err)
	}
	envoyFake := &noticeEnvoy{fail: errors.New("the listener did not answer")}
	clock := fakeclock.New(t, loopBase)
	openNoticesOn(t, store, envoyFake, clock)
	// At three days of trying the rule still keeps it; the next round
	// retires it, and the store refuses that round's delete.
	clock.Advance(unheardNoticeKept)
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_forget BEFORE DELETE ON unheard_notices BEGIN SELECT RAISE(FAIL, 'forget refused'); END`); err != nil {
		t.Fatal(err)
	}
	clock.Advance(unheardNoticeRetry)
	if owed := owedNotices(t, store); len(owed) != 1 {
		t.Fatalf("control: after the retiring round's refused delete the store owes %v, want the notice kept", owed)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_forget`); err != nil {
		t.Fatal(err)
	}
	retired := len(envoyFake.sends)
	clock.Advance(unheardNoticeRetry)
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("after the store recovered and one retry interval the store still owes %v, want the retired notice deleted", owed)
	}
	clock.Advance(10 * unheardNoticeRetry)
	if sent := len(envoyFake.sends) - retired; sent != 1 {
		t.Errorf("after the refused delete the unit sent %d more, want the retry's one attempt, which retires it again", sent)
	}
}

// TestTheShutdownsEndStillSendsItsNotices fails if the notice of the meeting
// the shutdown ends waits for the next start: the shutdown closes the voice
// before it forces the recorder session to end, while the unit's Envoy
// session is still open, so the loop's own cancelled context must not cut
// the send off.
func TestTheShutdownsEndStillSendsItsNotices(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	envoyFake := &noticeEnvoy{}
	loop := NewLoop(&LoopConfig{Recorder: store, Unheard: openNotices(t, store, envoyFake)})
	loop.Close()
	endMeeting(t, store, "sess-1")
	loop.SessionEnded("sess-1")
	if len(envoyFake.stored) != 1 || envoyFake.stored[0].to != "agent-1" {
		t.Fatalf("the shutdown's end stored %v, want the agent's notice", envoyFake.stored)
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the store still owes %v, want none", owed)
	}
}

// TestTheShutdownsEndWaitsForTheRoundInFlight fails if the notice of the
// meeting the shutdown ends is left to a round already in flight: that round
// read the queue before the end's write, and the stop has cancelled the work
// it runs as. The end's send must wait for it, then send the notice itself
// before it returns, while the unit's Envoy session is still open.
func TestTheShutdownsEndWaitsForTheRoundInFlight(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	// An earlier meeting's notice is the one the open's round is sending.
	recordMeeting(t, store, "sess-0")
	holdAgentMessage(t, store, "sess-0", "agent-0", "evt-0")
	endMeeting(t, store, "sess-0")
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	var mu sync.Mutex
	var stored []string
	sending, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	notices := NewUnheardNotices(store, func(_ context.Context, to, _, _, _ string) error {
		if to == "agent-0" && !held.Swap(true) {
			close(sending)
			select {
			case <-release:
			case <-t.Context().Done(): // the test's end lets go a send it never released
				return t.Context().Err()
			}
		}
		mu.Lock()
		stored = append(stored, to)
		mu.Unlock()
		return nil
	}, nil, nil, t.Logf)
	found := make(chan struct{})
	notices.roundInFlight = func() { close(found) }
	t.Cleanup(func() { notices.EnvoyClosed(^uint64(0)) })
	working, stopWork := context.WithCancel(context.Background())
	opened := make(chan struct{})
	go func() { notices.EnvoyOpened(working, 1); close(opened) }()
	waitFor(t, sending, "the open's round to send agent-0's notice")
	// The stop cancels the work the open runs as, closes the voice and ends
	// the meeting.
	stopWork()
	loop := NewLoop(&LoopConfig{Recorder: store, Unheard: notices})
	loop.Close()
	endMeeting(t, store, "sess-1")
	returned := make(chan []string, 1)
	go func() {
		loop.SessionEnded("sess-1")
		mu.Lock()
		returned <- slices.Clone(stored)
		mu.Unlock()
	}()
	waitFor(t, found, "the end's send to find the open's round in flight")
	close(release)
	var atReturn []string
	select {
	case atReturn = <-returned:
	case <-time.After(testWait):
		t.Fatal("the end did not return")
	}
	waitFor(t, opened, "the open's round to end")
	if !slices.Contains(atReturn, "agent-1") {
		t.Fatalf("when the end returned the unit had stored %v, want agent-1's notice among them", atReturn)
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the store still owes %v, want none", owed)
	}
}

// readCountingNotices is a notice store that counts the reads of its queue.
type readCountingNotices struct {
	*storage.SQLiteStore
	reads atomic.Int64
}

func (s *readCountingNotices) PendingUnheardNotices() ([]storage.UnheardNotice, error) {
	s.reads.Add(1)
	return s.SQLiteStore.PendingUnheardNotices()
}

// TestTheCloseCutsTheRoundInFlightAndKeepsItsMessage fails if a send in
// flight runs on once the unit's Envoy session has closed, if the send the
// close cut off is taken for a notice the agent will never want, or if
// anything reads the queue after the close. The unit is stopping, not giving
// up, and the next start owes the notice.
func TestTheCloseCutsTheRoundInFlightAndKeepsItsMessage(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	endMeeting(t, store, "sess-1")
	queue := &readCountingNotices{SQLiteStore: store}
	clock := fakeclock.New(t, loopBase)
	sending, giveUp := make(chan struct{}), make(chan struct{})
	var sends atomic.Int64
	notices := NewUnheardNotices(queue, func(ctx context.Context, _, _, _, _ string) error {
		sends.Add(1)
		// The close comes long past the time the unit keeps a notice, so
		// only the rule for a send cut off can keep it.
		clock.Advance(2 * unheardNoticeKept)
		close(sending)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-giveUp:
			return errors.New("the test gave up on the send")
		}
	}, clock, nil, t.Logf)
	t.Cleanup(func() { notices.EnvoyClosed(^uint64(0)) })
	opened := make(chan struct{})
	go func() { notices.EnvoyOpened(context.Background(), 1); close(opened) }()
	waitFor(t, sending, "the open's round to send the notice")
	notices.EnvoyClosed(1)
	select {
	case <-opened:
	case <-time.After(testWait):
		close(giveUp)
		<-opened
		t.Fatal("the close did not cut off the send in flight")
	}
	if owed := owedNotices(t, store); len(owed) != 1 {
		t.Fatalf("the close left %v queued, want the notice kept for the next start", owed)
	}
	reads := queue.reads.Load()
	clock.Advance(10 * unheardNoticeRetry)
	if queue.reads.Load() != reads || sends.Load() != 1 {
		t.Fatalf("after the close the unit read the queue %d more times and sent %d more, want none", queue.reads.Load()-reads, sends.Load()-1)
	}
}

// TestANoticeNamingNoEnvoySessionIsDropped fails if a notice whose sender is
// no address Envoy carries is kept: no send of it can ever leave the unit.
func TestANoticeNamingNoEnvoySessionIsDropped(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent/one", "evt-1")
	holdAgentMessage(t, store, "sess-1", "agent-2", "evt-2")
	endMeeting(t, store, "sess-1")
	envoyFake := &noticeEnvoy{}
	openNotices(t, store, envoyFake).Send(context.Background())
	// The second agent's notice is the control: a sender Envoy can carry is
	// sent, and the one it cannot is dropped without a send.
	if len(envoyFake.sends) != 1 || envoyFake.sends[0].to != "agent-2" {
		t.Fatalf("the round sent %v, want agent-2's notice alone", envoyFake.sends)
	}
	if left := owedNotices(t, store); len(left) != 0 {
		t.Fatalf("the store still owes %v, want none", left)
	}
}

// TestAClosedEnvoySessionSendsNoNotice fails if a round runs after the unit's
// Envoy session closed, which the voice turned off does: each send would fail
// and log, and the queue would be read for nothing.
func TestAClosedEnvoySessionSendsNoNotice(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	envoyFake := &noticeEnvoy{}
	notices := openNotices(t, store, envoyFake)
	notices.EnvoyClosed(1)
	endMeeting(t, store, "sess-1")
	notices.Send(context.Background())
	if len(envoyFake.sends) != 0 {
		t.Fatalf("the closed session sent %v, want nothing", envoyFake.sends)
	}
	if owed := owedNotices(t, store); len(owed) != 1 {
		t.Fatalf("the store owes %v while the session is closed, want the one notice", owed)
	}
	// Control: the same round sends once the session is open again.
	notices.EnvoyOpened(context.Background(), 2)
	if len(envoyFake.stored) != 1 {
		t.Fatalf("the reopened session stored %v, want the one notice", envoyFake.stored)
	}
}

// TestTheNoticeSaysNobodyHeardTheMessage fails if the words the agent reads
// are not the ones the approved spec fixes (INFRA-9984, Design, "A message
// that nobody heard").
func TestTheNoticeSaysNobodyHeardTheMessage(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	endMeeting(t, store, "sess-1")
	envoyFake := &noticeEnvoy{}
	openNotices(t, store, envoyFake).Send(context.Background())
	const spoken = "Nobody in the room asked for this message before the meeting ended, so nobody heard it."
	if len(envoyFake.stored) != 1 || envoyFake.stored[0].text != spoken {
		t.Fatalf("the agent read %v, want %q", envoyFake.stored, spoken)
	}
}

// TestAHeldMessageAtTheSessionsEndGetsANotice fails if the agent whose held
// message the room never heard is not told so when the meeting ends: the
// agent is left believing the room has its answer. A meeting too short to
// keep is discarded after its end, and its sender is owed the notice all
// the same, since it has no page to read either (R7).
func TestAHeldMessageAtTheSessionsEndGetsANotice(t *testing.T) {
	runParallel(t)
	for _, discarded := range []bool{false, true} {
		name := "kept"
		if discarded {
			name = "discarded as too short"
		}
		t.Run(name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
			envoy := &noticeEnvoy{}
			loop := NewLoop(&LoopConfig{Recorder: store, Unheard: openNotices(t, store, envoy)})
			defer loop.Close()
			// Control: the voice's Envoy session is open and its sender
			// works, and while the meeting records nobody is told anything.
			loop.SessionEnded("another-meeting")
			if len(envoy.sends) != 0 {
				t.Fatalf("control: the recording meeting sent %v, want nothing", envoy.sends)
			}
			endMeeting(t, store, "sess-1")
			if discarded {
				if err := store.DiscardSession("sess-1"); err != nil {
					t.Fatal(err)
				}
			}
			loop.SessionEnded("sess-1")
			if len(envoy.stored) != 1 {
				t.Fatalf("the end stored %v, want one notice", envoy.stored)
			}
			got := envoy.stored[0]
			if got.to != "agent-1" || got.inReplyTo != "evt-1" {
				t.Errorf("the notice went to %q in reply to %q, want agent-1 and its own message evt-1", got.to, got.inReplyTo)
			}
			if got.text == "" {
				t.Error("the notice carried no words")
			}
			if left := owedNotices(t, store); len(left) != 0 {
				t.Errorf("the store still owes %v, want none", left)
			}
		})
	}
}

// endsAtTheInsert is the store with the meeting's end committed just before
// the voice's insert of a delivered message, after Deliver read the
// recording session: end, when set, runs once, before that insert.
type endsAtTheInsert struct {
	*storage.SQLiteStore
	end func()
}

func (s *endsAtTheInsert) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if end := s.end; end != nil {
		s.end = nil
		end()
	}
	return s.SQLiteStore.AddVoiceItem(item)
}

// TestADeliveredMessageGetsAWordWhenTheMeetingEnds fails if an agent whose
// message reaches the unit while a meeting records, and that the room never
// hears, is told nothing once the meeting ends: Loop.Deliver holds it under
// the agent's own session, so the end's write queues the notice to that
// session in reply to the message (R7). A message the end beats to the
// insert is stored unheld, which no end's write names: the insert's own
// write queues its notice (storage, AddVoiceItem), and the outbox sends it.
func TestADeliveredMessageGetsAWordWhenTheMeetingEnds(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name string
		// endsFirst ends the meeting between Deliver's read of the
		// recording session and its insert.
		endsFirst bool
		text      string
	}{
		{name: "the end commits after the insert", text: "Nobody in the room asked for this message before the meeting ended, so nobody heard it."},
		{name: "the end commits before the insert", endsFirst: true, text: "No meeting is recording on the office recorder, so nobody heard this message"},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			rec := &endsAtTheInsert{SQLiteStore: store}
			if c.endsFirst {
				rec.end = func() { endMeeting(t, store, "sess-1") }
			}
			envoyFake := &noticeEnvoy{}
			notices, settle := workingNotices(t, store, envoyFake.send, nil)
			notices.EnvoyOpened(context.Background(), 1)
			var direct []sentNotice
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Recorder = rec
				cfg.Unheard = notices
				cfg.Notice = func(_ context.Context, to, inReplyTo, text string) error {
					direct = append(direct, sentNotice{to: to, inReplyTo: inReplyTo, text: text})
					return nil
				}
			})
			if err := r.l.Deliver(context.Background(), message()); err != nil {
				t.Fatalf("Deliver = %v, want the message taken", err)
			}
			if !c.endsFirst {
				endMeeting(t, store, "sess-1")
			}
			r.endSession()
			settle()
			var queued []sentNotice
			for _, notice := range envoyFake.stored {
				queued = append(queued, sentNotice{to: notice.to, inReplyTo: notice.inReplyTo, text: notice.text})
			}
			want := []sentNotice{{to: "agent-1", inReplyTo: "reply-1", text: c.text}}
			if !slices.Equal(queued, want) || len(direct) != 0 {
				t.Fatalf("the agent got %v through the queue and %v at once, want %v and nothing at once", queued, direct, want)
			}
			if owed := owedNotices(t, store); len(owed) != 0 {
				t.Errorf("the store still owes %v, want none", owed)
			}
		})
	}
}

// TestADeliveryAsItsMeetingEndsDoesNotWaitForARound fails if Deliver sends
// the notice of a message that arrived as its meeting ended and waits for
// it: a send waits behind the round in flight, and Deliver runs on Envoy's
// one path for the unit's messages, so every later message would wait for a
// send that hangs. Deliver returns, and the outbox sends the notice once the
// round ahead of it ends.
func TestADeliveryAsItsMeetingEndsDoesNotWaitForARound(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	// An earlier meeting's notice, whose send hangs until it is released.
	recordMeeting(t, store, "sess-0")
	holdAgentMessage(t, store, "sess-0", "agent-0", "evt-0")
	endMeeting(t, store, "sess-0")
	recordMeeting(t, store, "sess-1")
	sending, release := make(chan struct{}), make(chan struct{})
	var hung sync.Once
	var mu sync.Mutex
	var stored []sentNotice
	notices, settle := workingNotices(t, store, func(ctx context.Context, to, inReplyTo, text, key string) error {
		if to == "agent-0" {
			hung.Do(func() { close(sending) })
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		mu.Lock()
		defer mu.Unlock()
		stored = append(stored, sentNotice{to: to, inReplyTo: inReplyTo, text: text})
		return nil
	}, nil)
	opened := make(chan struct{})
	go func() {
		defer close(opened)
		notices.EnvoyOpened(context.Background(), 1)
	}()
	waitFor(t, sending, "the open's round to send the earlier notice")
	var endErr error
	rec := &endsAtTheInsert{SQLiteStore: store, end: func() {
		endErr = store.EndSession("sess-1", loopBase.Add(time.Minute), "", "")
	}}
	r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
		cfg.Recorder = rec
		cfg.Unheard = notices
	})
	delivered := make(chan error, 1)
	go func() { delivered <- r.l.Deliver(context.Background(), message()) }()
	select {
	case err := <-delivered:
		if err != nil {
			t.Fatalf("Deliver = %v, want the message taken", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Deliver of a message that arrived as its meeting ended waited for the round in flight")
	}
	if endErr != nil {
		t.Fatal(endErr)
	}
	if owed := owedNotices(t, store); len(owed) != 2 || owed[1].Target != "agent-1" {
		t.Fatalf("with the round in flight the store owes %v, want the earlier notice and agent-1's", owed)
	}
	close(release)
	<-opened
	settle()
	mu.Lock()
	defer mu.Unlock()
	want := []sentNotice{
		{to: "agent-0", inReplyTo: "evt-0", text: "Nobody in the room asked for this message before the meeting ended, so nobody heard it."},
		{to: "agent-1", inReplyTo: "reply-1", text: "No meeting is recording on the office recorder, so nobody heard this message"},
	}
	if !slices.Equal(stored, want) {
		t.Fatalf("once the round ahead ended the unit sent %v, want %v", stored, want)
	}
}

// TestANoticeOfAMessageAtTheEndsInstantIsTriedAgain fails if the notice of a
// message that arrived as its meeting ended is lost when its first send
// fails: it is queued with the message (storage, AddVoiceItem), so the
// outbox tries it again on its timer, and Envoy stores it once, under the
// key the end's write gives the notice of that message.
func TestANoticeOfAMessageAtTheEndsInstantIsTriedAgain(t *testing.T) {
	runParallel(t)
	// The key the end's write gives the notice of the same message.
	other := noticeStore(t, filepath.Join(t.TempDir(), "other.db"))
	recordMeeting(t, other, "sess-1")
	holdAgentMessage(t, other, "sess-1", "agent-1", "reply-1")
	endMeeting(t, other, "sess-1")
	endsKey := owedNotices(t, other)[0].Key

	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	envoyFake := &noticeEnvoy{fail: errors.New("the listener did not answer")}
	clock := fakeclock.New(t, loopBase)
	notices, settle := workingNotices(t, store, envoyFake.send, clock)
	notices.EnvoyOpened(context.Background(), 1)
	rec := &endsAtTheInsert{SQLiteStore: store, end: func() { endMeeting(t, store, "sess-1") }}
	r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
		cfg.Recorder = rec
		cfg.Unheard = notices
	})
	if err := r.l.Deliver(context.Background(), message()); err != nil {
		t.Fatalf("Deliver = %v, want the message taken", err)
	}
	settle()
	if len(envoyFake.sends) != 1 || len(envoyFake.stored) != 0 {
		t.Fatalf("control: after the delivery the unit sent %v and Envoy stored %v, want one failed send", envoyFake.sends, envoyFake.stored)
	}
	envoyFake.fail = nil
	clock.Advance(unheardNoticeRetry)
	settle()
	want := sentNotice{to: "agent-1", inReplyTo: "reply-1", text: "No meeting is recording on the office recorder, so nobody heard this message", key: endsKey}
	if len(envoyFake.stored) != 1 || envoyFake.stored[0] != want {
		t.Fatalf("after one retry interval Envoy stored %v, want %v", envoyFake.stored, want)
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the store still owes %v, want none", owed)
	}
	clock.Advance(10 * unheardNoticeRetry)
	settle()
	if len(envoyFake.sends) != 2 {
		t.Errorf("the unit sent %v, want the failed send and the retry's, and no more", envoyFake.sends)
	}
}

// TestASpokenMessageGetsNoNotice fails if the agent whose message the voice
// said in the room is told that nobody heard it (R7).
func TestASpokenMessageGetsNoNotice(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	said := holdAgentMessage(t, store, "sess-1", "agent-said", "evt-said")
	holdAgentMessage(t, store, "sess-1", "agent-unheard", "evt-unheard")
	// The room heard one of them on "Wispr, go ahead" (Loop.endHeardResults).
	if err := store.ClearHeldResult([]int64{said}); err != nil {
		t.Fatal(err)
	}
	envoy := &noticeEnvoy{}
	loop := NewLoop(&LoopConfig{Recorder: store, Unheard: openNotices(t, store, envoy)})
	defer loop.Close()
	endMeeting(t, store, "sess-1")
	loop.SessionEnded("sess-1")
	// The unheard message's notice is the control: the end does tell an
	// agent that was owed a notice.
	if len(envoy.stored) != 1 || envoy.stored[0].to != "agent-unheard" {
		t.Fatalf("the end stored %v, want one notice, for agent-unheard", envoy.stored)
	}
}

// TestARecoveredSessionsHeldMessageGetsANoticeOnceEnvoyOpens fails if the
// notice a start queued for a meeting a crash left open is sent before the
// unit has an Envoy session to send it with, or is never sent once it has
// one (R7).
func TestARecoveredSessionsHeldMessageGetsANoticeOnceEnvoyOpens(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store := noticeStore(t, path)
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	// The crash: the meeting is still active when the store closes.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = noticeStore(t, path)
	if ids, err := store.RecoverStaleSessions(t.TempDir(), ""); err != nil || len(ids) != 1 {
		t.Fatalf("the start recovered %v, %v; want the one meeting", ids, err)
	}
	envoy := &noticeEnvoy{}
	notices := NewUnheardNotices(store, envoy.send, nil, nil, t.Logf)
	notices.Send(context.Background())
	if len(envoy.sends) != 0 {
		t.Fatalf("the notice went out before the Envoy session opened: %v", envoy.sends)
	}
	if owed := owedNotices(t, store); len(owed) != 1 {
		t.Fatalf("the store owes %v while it waits, want the one notice", owed)
	}
	notices.EnvoyOpened(context.Background(), 1)
	if len(envoy.stored) != 1 || envoy.stored[0].to != "agent-1" || envoy.stored[0].inReplyTo != "evt-1" {
		t.Fatalf("the open session stored %v, want one notice to agent-1 in reply to evt-1", envoy.stored)
	}
}

// markOnceFails is the store with the write that forgets a sent notice
// failing for one key: a stop between the send and that write leaves the
// notice queued, and the next start sends it again.
type markOnceFails struct {
	*storage.SQLiteStore
	key string
}

func (s *markOnceFails) ForgetUnheardNotice(key string) error {
	if key == s.key {
		return errors.New("the store stopped before it could forget the notice")
	}
	return s.SQLiteStore.ForgetUnheardNotice(key)
}

// TestANoticeIsStoredOnce fails if a notice sent again after a restart
// reaches its agent twice: every send of one notice carries the key the
// queue keeps, which Envoy stores once (R7).
func TestANoticeIsStoredOnce(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	holdAgentMessage(t, store, "sess-1", "agent-2", "evt-2")
	endMeeting(t, store, "sess-1")
	owed := owedNotices(t, store)
	if len(owed) != 2 {
		t.Fatalf("the end queued %v, want a notice for each agent", owed)
	}
	var first storage.UnheardNotice
	for _, notice := range owed {
		if notice.Target == "agent-1" {
			first = notice
		}
	}
	envoy := &noticeEnvoy{}
	openNotices(t, &markOnceFails{SQLiteStore: store, key: first.Key}, envoy).Send(context.Background())
	if len(envoy.stored) != 2 {
		t.Fatalf("the first round stored %v, want a notice for each agent", envoy.stored)
	}
	if left := owedNotices(t, store); len(left) != 1 || left[0].Key != first.Key {
		t.Fatalf("the stop left %v queued, want agent-1's notice alone", left)
	}
	// The next start sends what is still queued.
	openNotices(t, store, envoy).Send(context.Background())
	if len(envoy.stored) != 2 {
		t.Fatalf("the restart stored %v, want the two of the first round", envoy.stored)
	}
	again := envoy.sends[len(envoy.sends)-1]
	if again.to != "agent-1" || again.key != first.Key {
		t.Fatalf("the restart sent %+v, want agent-1's notice under its own key %s", again, first.Key)
	}
	if left := owedNotices(t, store); len(left) != 0 {
		t.Fatalf("the store still owes %v, want none", left)
	}
}

// TestANoticeIsQueuedInTheClearingWrite fails if the notice is queued beside
// the write that clears the held message instead of in it: an end that does
// not commit would leave a notice for a message the room can still hear, and
// an end that commits before the queue would lose the notice for good (R7).
func TestANoticeIsQueuedInTheClearingWrite(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	// An answer the voice held for the room has no sender to tell.
	heard := loopBase.Add(time.Second)
	if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: "sess-1", Kind: "said", At: loopBase, Text: "I will ask.",
		HeardFrom: &heard, HeardTo: &heard, Status: storage.VoiceDeliveryHeld, Held: true,
	}); err != nil || !inserted {
		t.Fatalf("hold an answer: inserted %v, %v", inserted, err)
	}
	// A notice the store refuses stops the end whole: the queue runs inside
	// the end's write, so a meeting whose notice is not stored neither ends
	// nor loses the message the room can still hear.
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_notice BEFORE INSERT ON unheard_notices BEGIN SELECT RAISE(ABORT, 'notice refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("sess-1", loopBase.Add(time.Minute), "", ""); err == nil {
		t.Fatal("the end succeeded though its notice could not be queued")
	}
	meeting, err := store.GetSession("sess-1")
	if err != nil || meeting.Status != storage.SessionActive {
		t.Fatalf("the refused notice left the meeting %q, %v; want it recording still", meeting.Status, err)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 2 {
		t.Fatalf("the refused notice left %v held, want the message and the answer", held)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_notice`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_held_clear BEFORE UPDATE OF held ON voice_record BEGIN SELECT RAISE(ABORT, 'held clear refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("sess-1", loopBase.Add(time.Minute), "", ""); err == nil {
		t.Fatal("control: the end must fail while the held clear is refused")
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the end that did not commit queued %v, want nothing", owed)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_held_clear`); err != nil {
		t.Fatal(err)
	}
	endMeeting(t, store, "sess-1")
	owed := owedNotices(t, store)
	if len(owed) != 1 {
		t.Fatalf("the end queued %v, want the agent's notice alone", owed)
	}
	if owed[0].Target != "agent-1" || owed[0].EventID != "evt-1" || owed[0].Text == "" {
		t.Errorf("the queued notice is %+v, want agent-1's message evt-1 with words", owed[0])
	}
	if _, err := uuid.Parse(owed[0].Key); err != nil {
		t.Errorf("the notice's key %q is no UUID, which Envoy needs to count it a repeat: %v", owed[0].Key, err)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 0 {
		t.Errorf("the end left %v held, so a notice names a message the room can still hear", held)
	}
	// The same message keeps its key across a restart, and another message
	// gets a key of its own, so Envoy stores each notice once and no notice
	// hides another.
	next := noticeStore(t, filepath.Join(t.TempDir(), "next.db"))
	recordMeeting(t, next, "sess-2")
	holdAgentMessage(t, next, "sess-2", "agent-1", "evt-1")
	holdAgentMessage(t, next, "sess-2", "agent-2", "evt-2")
	endMeeting(t, next, "sess-2")
	keys := map[string]string{}
	for _, notice := range owedNotices(t, next) {
		keys[notice.EventID] = notice.Key
	}
	if keys["evt-1"] != owed[0].Key {
		t.Errorf("the restart keyed the notice of evt-1 %q, want its first key %q", keys["evt-1"], owed[0].Key)
	}
	if keys["evt-2"] == keys["evt-1"] {
		t.Errorf("two messages share the key %q, so Envoy would drop one notice", keys["evt-2"])
	}
}

// TestARecoveredMeetingsNoticeIsQueuedInItsClearingWrite fails if the start's
// recovery of a meeting a crash left open queues its notices beside the
// write that clears its held rows instead of in it (endStaleSession).
func TestARecoveredMeetingsNoticeIsQueuedInItsClearingWrite(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-1", "evt-1")
	// A notice the store refuses stops the recovery whole: the queue runs
	// inside its write, so the meeting neither ends nor loses the message.
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_notice BEFORE INSERT ON unheard_notices BEGIN SELECT RAISE(ABORT, 'notice refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverStaleSessions(t.TempDir(), ""); err == nil {
		t.Fatal("the recovery succeeded though its notice could not be queued")
	}
	if meeting, err := store.GetSession("sess-1"); err != nil || meeting.Status != storage.SessionActive {
		t.Fatalf("the refused notice left the meeting %q, %v; want it active still", meeting.Status, err)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 1 {
		t.Fatalf("the refused notice left %v held, want the message", held)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_notice`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_held_clear BEFORE UPDATE OF held ON voice_record BEGIN SELECT RAISE(ABORT, 'held clear refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverStaleSessions(t.TempDir(), ""); err == nil {
		t.Fatal("control: the recovery must fail while the held clear is refused")
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the recovery that did not commit queued %v, want nothing", owed)
	}
	meeting, err := store.GetSession("sess-1")
	if err != nil || meeting.Status != storage.SessionActive {
		t.Fatalf("the refused clear left the meeting %q, %v; want it active still", meeting.Status, err)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_held_clear`); err != nil {
		t.Fatal(err)
	}
	if ids, err := store.RecoverStaleSessions(t.TempDir(), ""); err != nil || len(ids) != 1 {
		t.Fatalf("the recovery ended %v, %v; want the one meeting", ids, err)
	}
	owed := owedNotices(t, store)
	if len(owed) != 1 || owed[0].Target != "agent-1" || owed[0].EventID != "evt-1" {
		t.Fatalf("the recovery queued %v, want agent-1's notice for evt-1", owed)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 0 {
		t.Errorf("the recovery left %v held", held)
	}
}

// TestAMessageWithNoSenderOrNoEventEndsTheMeetingAndQueuesNothing fails if a
// held reply that names no agent session or no Envoy event stops the end, or
// is queued as a notice nobody could read. Both columns are nullable
// (voiceRecordSchema): the query leaves such a row out, and the scan reads
// them through sql.NullString, so a row that reached it could not fail the
// end's transaction either. The meeting must end at a pause, a stop and the
// silence timeout whatever an agent sent.
func TestAMessageWithNoSenderOrNoEventEndsTheMeetingAndQueuesNothing(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	for _, item := range []storage.VoiceItem{
		{SessionID: "sess-1", Kind: "reply", At: loopBase, Text: "No event.", Target: "agent-1", Held: true},
		{SessionID: "sess-1", Kind: "reply", At: loopBase, Text: "No sender.", EventID: "evt-2", Held: true},
		{SessionID: "sess-1", Kind: "reply", At: loopBase, Text: "Neither.", Held: true},
	} {
		if _, inserted, err := store.AddVoiceItem(item); err != nil || !inserted {
			t.Fatalf("hold %q: inserted %v, %v", item.Text, inserted, err)
		}
	}
	endMeeting(t, store, "sess-1")
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the end queued %v, want nothing: no notice can name a sender or a message", owed)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 0 {
		t.Errorf("the end left %v held", held)
	}
	// Control: a message with both reaches its agent, so the end does queue.
	recordMeeting(t, store, "sess-2")
	holdAgentMessage(t, store, "sess-2", "agent-2", "evt-3")
	endMeeting(t, store, "sess-2")
	if owed := owedNotices(t, store); len(owed) != 1 || owed[0].Target != "agent-2" {
		t.Fatalf("the control end queued %v, want agent-2's notice", owed)
	}
}

// TestATestMeetingQueuesNoNotice fails if a test recorder session's end
// queues one: nothing of such a meeting leaves the unit, as its other events
// do not (storage, queueLifecycleEvent).
func TestATestMeetingQueuesNoNotice(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	if err := store.CreateTestSession("test-1", loopBase); err != nil {
		t.Fatal(err)
	}
	holdAgentMessage(t, store, "test-1", "agent-1", "evt-1")
	endMeeting(t, store, "test-1")
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the test meeting's end queued %v, want nothing", owed)
	}
	if held := heldKinds(t, store, "test-1"); len(held) != 0 {
		t.Errorf("the test meeting's end left %v held", held)
	}
	// Control: a meeting that is not a test session queues its notice.
	recordMeeting(t, store, "sess-1")
	holdAgentMessage(t, store, "sess-1", "agent-2", "evt-2")
	endMeeting(t, store, "sess-1")
	if owed := owedNotices(t, store); len(owed) != 1 || owed[0].Target != "agent-2" {
		t.Fatalf("the control end queued %v, want agent-2's notice", owed)
	}
}
