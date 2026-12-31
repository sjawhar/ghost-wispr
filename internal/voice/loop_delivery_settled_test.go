package voice

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

var errRowInsert = errors.New("injected row insert failure")

// insertFailingRecorder fails the first failures inserts of a said row with
// text, and holds that row's inserts while block is set; fails the first
// unknownFailures decisions to delivery_unknown; holds heard rows' inserts
// after holdHeard; and fails call status updates after failCallStatus. Every
// other call reaches the fake recorder unchanged.
type insertFailingRecorder struct {
	*fakeLoopRecorder

	mu       sync.Mutex
	text     string
	failures int
	failed   int
	attempts int
	release  chan struct{}
	entered  chan struct{}

	unknownFailures int
	unknownCalls    int

	heardRelease   chan struct{}
	heardEntered   chan struct{}
	failStatus     bool
	statusCalls    int
	statusStored   bool
	statusStoredAt int64 // monoclock nanoseconds when the last call status was stored
}

// holdHeard holds each heard row's insert until the returned release runs;
// entered closes once the first one waits.
func (r *insertFailingRecorder) holdHeard() (entered <-chan struct{}, release func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heardEntered, r.heardRelease = make(chan struct{}), make(chan struct{})
	gate := r.heardRelease
	return r.heardEntered, sync.OnceFunc(func() { close(gate) })
}

// failCallStatus fails every later status update of a call row while fail.
func (r *insertFailingRecorder) failCallStatus(fail bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failStatus, r.statusCalls, r.statusStored = fail, 0, false
}

// callStatusStored says whether a call status was stored since
// failCallStatus, and when, on the clock of timing lines' At.
func (r *insertFailingRecorder) callStatusStored() (bool, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusStored, r.statusStoredAt
}

func (r *insertFailingRecorder) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	r.mu.Lock()
	call, fail := false, false
	if u.Status != "" && slices.ContainsFunc(r.rows("call"), func(row storage.VoiceItem) bool { return row.ID == id }) {
		r.statusCalls++
		call, fail = true, r.failStatus
	}
	r.mu.Unlock()
	if fail {
		return errRowInsert
	}
	err := r.fakeLoopRecorder.SetVoiceItem(id, u)
	if call && err == nil {
		r.mu.Lock()
		r.statusStored, r.statusStoredAt = true, monoclock.Now().Mono
		r.mu.Unlock()
	}
	return err
}

// failUnknown fails the next failures decisions to delivery_unknown.
func (r *insertFailingRecorder) failUnknown(failures int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unknownFailures, r.unknownCalls = failures, 0
}

func (r *insertFailingRecorder) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	r.mu.Lock()
	fail := false
	if status == storage.VoiceDeliveryUnknown {
		r.unknownCalls++
		fail = r.unknownCalls <= r.unknownFailures
	}
	r.mu.Unlock()
	if fail {
		return false, errRowInsert
	}
	return r.fakeLoopRecorder.SetVoiceDelivery(id, text, status, held, exchange, speech, from, to)
}

func (r *insertFailingRecorder) unknownTries() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unknownCalls
}

func (r *insertFailingRecorder) configure(text string, failures int, block bool) (entered <-chan struct{}, release func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text, r.failures, r.failed, r.attempts = text, failures, 0, 0
	r.entered, r.release = make(chan struct{}), nil
	if block {
		r.release = make(chan struct{})
	}
	gate := r.release
	return r.entered, sync.OnceFunc(func() {
		if gate != nil {
			close(gate)
		}
	})
}

//nolint:gocritic // hugeParam: voice.Recorder passes the item by value
func (r *insertFailingRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	r.mu.Lock()
	match := item.Kind == "said" && item.Text == r.text
	fail := false
	var gate chan struct{}
	if match {
		r.attempts++
		fail = r.failed < r.failures
		if fail {
			r.failed++
		}
		if r.release != nil {
			gate = r.release
			select {
			case <-r.entered:
			default:
				close(r.entered)
			}
		}
	}
	if item.Kind == "heard" && r.heardRelease != nil {
		gate = r.heardRelease
		select {
		case <-r.heardEntered:
		default:
			close(r.heardEntered)
		}
	}
	r.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if fail {
		return 0, false, errRowInsert
	}
	return r.fakeLoopRecorder.AddVoiceItem(item)
}

func (r *insertFailingRecorder) tries() (attempts, failed int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts, r.failed
}

// settledLine is one delivery_settled line: its session, its kv, and the
// record as it stood when the line was logged.
type settledLine struct {
	sessionID string
	exchanges string
	complete  any
	at        int64
	rows      []storage.VoiceItem
}

// newSettledRig is a loop rig whose recorder fails inserts on request, and
// whose timing hook sends each delivery_settled line with the record read
// inside the hook: a write that lands after the line cannot hide a partial
// record.
func newSettledRig(t *testing.T) (*loopRig, *insertFailingRecorder, <-chan settledLine) {
	t.Helper()
	var rec *insertFailingRecorder
	lines := make(chan settledLine, 8)
	r := newLoopRig(t, true, func(cfg *LoopConfig, rig *loopRig) {
		rec = &insertFailingRecorder{fakeLoopRecorder: rig.rec}
		cfg.Recorder = rec
		timing := cfg.Timing
		cfg.Timing = func(event, sessionID string, at monoclock.Stamp, kv ...any) {
			timing(event, sessionID, at, kv...)
			if event != "delivery_settled" {
				return
			}
			line := settledLine{sessionID: sessionID, at: at.Mono}
			for i := 0; i+1 < len(kv); i += 2 {
				switch kv[i] {
				case "exchanges":
					line.exchanges = fmt.Sprint(kv[i+1])
				case "complete":
					line.complete = kv[i+1]
				}
			}
			line.rows, _ = rig.rec.VoiceItems(sessionID)
			lines <- line
		}
	})
	return r, rec, lines
}

func nextSettled(t *testing.T, lines <-chan settledLine) settledLine {
	t.Helper()
	select {
	case line := <-lines:
		return line
	case <-time.After(testWait):
		t.Fatal("no delivery_settled line")
		return settledLine{}
	}
}

const (
	unknownRun   = "First run is unknown."
	confirmedRun = "Second run is confirmed."
)

// twoDecidedRuns opens a conversation whose exchange holds two decided runs
// under two speeches, an unknown one and a confirmed one, neither written yet.
func twoDecidedRuns(t *testing.T, r *loopRig) (*fakeTalk, *talk) {
	t.Helper()
	r.voice.lingers = true
	c := r.wake("what happened?")
	t.Cleanup(c.endEvents)
	c.setPending(1)
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()
	events := []TalkEvent{
		{Kind: Said, Speech: 21, Fragment: "first", Text: unknownRun},
		{Kind: Delivered, Speech: 21, Fragments: []string{"first"}, Outcome: OutcomeUnknown},
		{Kind: SpeechStarted, Speech: 22},
		{Kind: Said, Speech: 22, Fragment: "second", Text: confirmedRun},
		{Kind: Delivered, Speech: 22, Fragments: []string{"second"}, Outcome: OutcomeConfirmed},
		{Kind: SpeechEnded, Speech: 22},
	}
	for i := range events {
		if !c.send(events[i]) {
			t.Fatalf("control: the loop did not take %+v", events[i])
		}
	}
	drainRecord(t, r)
	if rows := r.rec.rows("said"); len(rows) != 0 {
		t.Fatalf("control: the runs were written before the conversation ended: %+v", rows)
	}
	return c, tk
}

func saidTexts(rows []storage.VoiceItem) []string {
	var out []string
	for i := range rows {
		if rows[i].Kind == "said" {
			out = append(out, rows[i].Text+"/"+rows[i].Status)
		}
	}
	slices.Sort(out)
	return out
}

// TestDeliverySettledMeansEveryDeliveryRowIsStored fails unless
// delivery_settled, which says a closed conversation's delivery rows are
// decided and stored, comes only once they are, and says when one could not
// be (Sol's sixth review of #274): an insert that fails once is tried again
// at once, one that fails twice is tried again before the line, and the line
// says complete with both runs stored; one that fails then too is not stored,
// and the line says incomplete. Control: with no failure the line says complete
// with both runs stored.
func TestDeliverySettledMeansEveryDeliveryRowIsStored(t *testing.T) {
	both := []string{unknownRun + "/" + storage.VoiceDeliveryUnknown, confirmedRun + "/"}
	for _, tc := range []struct {
		name     string
		failures int
		complete bool
		said     []string
	}{
		{name: "control: no failure", complete: true, said: both},
		{name: "one failed insert", failures: 1, complete: true, said: both},
		{name: "two failed inserts", failures: 2, complete: true, said: both},
		{name: "four failed inserts", failures: 4, complete: false, said: []string{unknownRun + "/" + storage.VoiceDeliveryUnknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, lines := newSettledRig(t)
			c, tk := twoDecidedRuns(t, r)
			_, release := rec.configure(confirmedRun, tc.failures, false)
			t.Cleanup(release)
			c.endEvents()
			waitClosed(t, "the talk's event reader", tk.eventsDone)
			line := nextSettled(t, lines)
			waitClosed(t, "the talk", tk.gone)
			if got := saidTexts(line.rows); !slices.Equal(got, tc.said) {
				t.Fatalf("said rows at delivery_settled = %q, want %q", got, tc.said)
			}
			if line.complete != tc.complete {
				t.Fatalf("delivery_settled complete = %v, want %v", line.complete, tc.complete)
			}
			if attempts, failed := rec.tries(); failed != tc.failures || attempts != min(tc.failures+1, 4) {
				t.Fatalf("inserts of the confirmed run: %d attempts, %d failed; want %d attempts", attempts, failed, min(tc.failures+1, 4))
			}
			if tc.failures > 0 && !slices.ContainsFunc(r.logsNow(), func(line string) bool { return strings.Contains(line, errRowInsert.Error()) }) {
				t.Fatalf("the failed insert was not logged: %q", r.logsNow())
			}
		})
	}
}

// TestDeliverySettledWaitsForTheLastInsert fails if delivery_settled comes
// while the conversation's last delivery row insert is still held.
func TestDeliverySettledWaitsForTheLastInsert(t *testing.T) {
	r, rec, lines := newSettledRig(t)
	c, tk := twoDecidedRuns(t, r)
	entered, release := rec.configure(confirmedRun, 0, true)
	t.Cleanup(release)
	c.endEvents()
	waitClosed(t, "the talk's event reader", tk.eventsDone)
	waitClosed(t, "the confirmed run's insert", entered)
	select {
	case line := <-lines:
		t.Fatalf("delivery_settled came while the last insert was held: %+v", line)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	line := nextSettled(t, lines)
	if got := saidTexts(line.rows); len(got) != 2 || line.complete != true {
		t.Fatalf("delivery_settled after the insert: rows %q, complete %v", got, line.complete)
	}
}

// TestDeliverySettledNamesTheExchangesItCovers fails unless each
// conversation's delivery_settled names the exchanges whose rows it covers, so that a reader
// waiting for exchange 2's record cannot take an earlier conversation's line
// for it (Sol's sixth review of #274). The first conversation, closed by its
// voice, ends its reader only after the second conversation's stop: its line
// comes after that stop in the same recording session, and names exchange 1;
// the second's names exchange 2.
func TestDeliverySettledNamesTheExchangesItCovers(t *testing.T) {
	r, _, lines := newSettledRig(t)
	r.voice.lingers = true
	first := r.wake("first question")
	t.Cleanup(first.endEvents)
	r.l.mu.Lock()
	old := r.l.ex.talk
	r.l.mu.Unlock()
	if !first.send(TalkEvent{Kind: Closed}) {
		t.Fatal("control: the first reader did not take the voice's close")
	}
	waitClosed(t, "the first conversation", old.gone)
	r.clock.Advance(time.Second)
	second := r.wake("second question")
	t.Cleanup(second.endEvents)
	second.setPending(1)
	r.l.mu.Lock()
	tk, n, session := r.l.ex.talk, r.l.ex.n, r.l.ex.sessionID
	r.l.mu.Unlock()
	if tk == old || n != 2 || session != "sess-1" {
		t.Fatalf("control: second conversation %p exchange %d session %q; first %p", tk, n, session, old)
	}
	if !second.send(TalkEvent{Kind: Said, Speech: 31, Fragment: "a", Text: "Cut words."}) {
		t.Fatal("control: the second reader did not take its text")
	}
	r.l.Stop("button")
	first.endEvents()
	early := nextSettled(t, lines)
	if early.sessionID != session || early.exchanges != "1" {
		t.Fatalf("the first conversation's line: session %q exchanges %q, want %q and \"1\"", early.sessionID, early.exchanges, session)
	}
	second.endEvents()
	own := nextSettled(t, lines)
	if own.sessionID != session || own.exchanges != "2" || own.at < early.at {
		t.Fatalf("the second conversation's line: session %q exchanges %q at %d (first at %d), want %q and \"2\"", own.sessionID, own.exchanges, own.at, early.at, session)
	}
}

// TestAnAbandonedDeliveryThatCannotBeStoredMakesTheRecordIncomplete fails
// unless the write that decides an abandoned pending row unknown counts
// toward delivery_settled's complete (Sol's seventh review of #274). A segment
// delete of sess-1, its recording session, drops the heard words of its
// exchanges, which abandons the pending answer of its conversation. One failed
// write is tried again and the row is unknown, the record complete; two leave
// it pending, and the record incomplete. Control: with no failure the row is
// unknown and the record complete.
func TestAnAbandonedDeliveryThatCannotBeStoredMakesTheRecordIncomplete(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		status   string
		complete bool
	}{
		{name: "control: no failure", status: storage.VoiceDeliveryUnknown, complete: true},
		{name: "one failed write", failures: 1, status: storage.VoiceDeliveryUnknown, complete: true},
		{name: "two failed writes", failures: 2, status: storage.VoiceDeliveryPending, complete: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, lines := newSettledRig(t)
			r.voice.lingers = true
			c := r.wake("first question")
			t.Cleanup(c.endEvents)
			c.setPending(1)
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			if !c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "answer", Text: "The answer."}) ||
				!c.send(TalkEvent{Kind: SpeechEnded, Speech: 11}) {
				t.Fatal("control: the loop did not take the provisional answer")
			}
			r.quietPastWork()
			drainRecord(t, r)
			original := onlySaidRow(t, r.rec)
			if original.Status != storage.VoiceDeliveryPending || original.SessionID != "sess-1" {
				t.Fatalf("control: row = %+v, want pending in sess-1", original)
			}
			rec.failUnknown(tc.failures)
			r.l.SegmentsDeleted("sess-1")
			c.endEvents()
			waitClosed(t, "the talk's event reader", tk.eventsDone)
			line := nextSettled(t, lines)
			waitClosed(t, "the talk", tk.gone)
			var got storage.VoiceItem
			for _, row := range line.rows {
				if row.ID == original.ID {
					got = row
				}
			}
			if got.ID == 0 || got.Status != tc.status || got.Exchange != original.Exchange {
				t.Fatalf("row at delivery_settled = %+v, want row %d %q in exchange %d", got, original.ID, tc.status, original.Exchange)
			}
			if line.complete != tc.complete || line.exchanges != "1" {
				t.Fatalf("delivery_settled complete %v exchanges %q, want %v and \"1\"", line.complete, line.exchanges, tc.complete)
			}
			if want := min(tc.failures+1, 2); rec.unknownTries() != want {
				t.Fatalf("decisions to unknown: %d, want %d", rec.unknownTries(), want)
			}
		})
	}
}
