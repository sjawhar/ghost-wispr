package voice

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// refusingSplitStore is endBetweenWritesStore whose first refusals splits,
// once the test armed it, SQLite refuses: a real BEFORE INSERT trigger
// refuses the insert of the rest, as a full disk or a busy database refuses
// a write. A refused split counts as no write of the loop. It checks that
// each refusal left the row it was to shorten whole, and keeps what it found.
type refusingSplitStore struct {
	*endBetweenWritesStore
	refusals int
	refused  int
	control  []string
}

//nolint:gocritic // hugeParam: Recorder's contract passes the change by value.
func (s *refusingSplitStore) SplitSaidRow(change storage.SaidRowChange, rest []storage.VoiceItem) (storage.SplitSaidRowResult, error) {
	s.mu.Lock()
	refuse := s.armed && s.refused < s.refusals
	if refuse {
		s.refused++
	}
	s.mu.Unlock()
	if !refuse {
		return s.endBetweenWritesStore.SplitSaidRow(change, rest)
	}
	fail := func(format string, args ...any) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.control = append(s.control, fmt.Sprintf(format, args...))
	}
	if _, err := s.DB().Exec(`CREATE TEMP TRIGGER refuse_split BEFORE INSERT ON voice_record WHEN NEW.kind = 'said'
		BEGIN SELECT RAISE(ABORT, 'refused insert of the rest'); END`); err != nil {
		return storage.SplitSaidRowResult{}, err
	}
	before := s.rowText(change.ID)
	result, err := s.SQLiteStore.SplitSaidRow(change, rest)
	after := s.rowText(change.ID)
	if _, dropErr := s.DB().Exec(`DROP TRIGGER refuse_split`); dropErr != nil {
		fail("drop the trigger: %v", dropErr)
	}
	if err == nil || !strings.Contains(err.Error(), "refused insert of the rest") {
		fail("SQLite did not refuse the split: %v", err)
	}
	if before == "" || before != after {
		fail("the refused split left row %d %q, want it whole, %q", change.ID, after, before)
	}
	return result, err
}

// rowText is the text of row id of sess-1, or "" for none.
func (s *refusingSplitStore) rowText(id int64) string {
	items, err := s.VoiceItems("sess-1")
	if err != nil {
		return ""
	}
	for i := range items {
		if items[i].ID == id {
			return items[i].Text
		}
	}
	return ""
}

// endsOf returns the meeting's end as the test writes it: the end's own
// write, or, with recovery, a crash at that moment and the next start's
// recovery (RecoverStaleSessions) of the database as it was committed then,
// copied with VACUUM INTO and opened on its own. recovered gives the store
// whose notices the test reads.
func endsOf(t *testing.T, store *storage.SQLiteStore, recovery bool, ended chan<- error) (end func(), recovered func() *storage.SQLiteStore) {
	if !recovery {
		return func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") },
			func() *storage.SQLiteStore { return store }
	}
	var copied *storage.SQLiteStore
	snapshot := filepath.Join(t.TempDir(), "crash.db")
	end = func() {
		if _, err := store.DB().Exec(`VACUUM INTO ?`, snapshot); err != nil {
			ended <- err
			return
		}
		next, err := storage.NewSQLiteStore(snapshot)
		if err != nil {
			ended <- err
			return
		}
		t.Cleanup(func() { _ = next.Close() })
		ids, err := next.RecoverStaleSessions(t.TempDir(), "")
		if err == nil && len(ids) != 1 {
			err = fmt.Errorf("control: the recovery ended %v, want the one meeting", ids)
		}
		copied = next
		ended <- err
	}
	return end, func() *storage.SQLiteStore {
		if copied == nil {
			t.Fatal("control: no crash was recovered")
		}
		return copied
	}
}

// TestASplitSQLiteRefusesStaysOneWriteAndOwesNoFalseNotice fails if an
// agent is told nobody heard a message the voice said because SQLite refused
// the one write that splits the row holding its words. The message came
// first and the voice said it in the second fragment of one speech; the
// closing voice decides each fragment alone, so the loop shortens the row
// and stores the rest of the words. A refused split must not fall back to
// two writes, between which the words are in no row: it is tried once more,
// as one write, as the loop tries its other writes, and the record holds
// the whole answer until it goes through. The meeting's end, or a crash and
// the next start's recovery, is written before the loop's first write,
// after it, and after every write. Refused once, the retry stores the
// split; refused on both tries, the record keeps the whole answer, the loop
// logs each refusal and counts one delivery it could not store. Each case
// is run with a message the voice never said too, which owes its notice.
// Ported from Sol's probe and recovery witness at 506f3160.
//
// At 506f3160 every refused case fails but the end before the loop's first
// write: the refused split fell back to separate writes. After every write
// the end owes the right notice there, but the writes are not one split
// and, refused twice, the record is no longer whole and the loop logged one
// refusal and lost nothing; so in this test that point is part of the red,
// not a control. The control is the split SQLite refuses nothing of, which
// is one write at both commits and owes the same notices.
func TestASplitSQLiteRefusesStaysOneWriteAndOwesNoFalseNotice(t *testing.T) {
	type schedule struct {
		refusals int
		point    string
	}
	schedules := []schedule{
		{0, beforeFirstWrite},
		{0, afterFirstWrite},
		{0, afterEveryWrite},
		{1, beforeFirstWrite},
		{1, afterFirstWrite},
		{1, afterEveryWrite},
		{2, afterEveryWrite},
	}
	for _, recovery := range []bool{false, true} {
		for _, said := range []bool{true, false} {
			for _, s := range schedules {
				refused := fmt.Sprintf("refused %d times", s.refusals)
				if s.refusals == 0 {
					refused = "control: SQLite refuses nothing"
				}
				name := "the end/" + refused + "/" + refusedPointName(s.point)
				if recovery {
					name = "a crash and its recovery/" + refused + "/" + refusedPointName(s.point)
				}
				second, want := "The bridge is ready.", 0
				if !said {
					name, second, want = "the voice never said it/"+name, "I am still looking.", 1
				}
				t.Run(name, func(t *testing.T) {
					runRefusedSplit(t, recovery, s.refusals, s.point, second, want)
				})
			}
		}
	}
}

func runRefusedSplit(t *testing.T, recovery bool, refusals int, point, second string, want int) {
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	cut := &refusingSplitStore{endBetweenWritesStore: &endBetweenWritesStore{SQLiteStore: store, point: point}, refusals: refusals}
	r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
		c.Recorder = cut
		c.Red = func() bool { return true }
	})
	c := r.wake("check the bridge")
	if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(time.Second)
	const speech = 907
	c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
	c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "a", Text: "One moment. "})
	c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "b", Text: second})
	c.barrier(t)
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()

	// A pause: the gate's close ends the exchange and writes its row; the
	// voice's close waits, as for the server's last word.
	release := c.gate(func(g chan struct{}) { c.closeGate = g })
	defer release()
	r.closeGate()
	r.l.BeforeSessionEnd("sess-1")
	whole := []string{"One moment. " + second + "/delivery_pending@1"}
	if before := saidRowsOfSession(t, store); !slices.Equal(before, whole) {
		t.Fatalf("control: the record does not hold the whole answer after the end's wait: %q, want %q", before, whole)
	}
	ended := make(chan error, 1)
	end, notices := endsOf(t, store, recovery, ended)
	cut.end = end
	cut.mu.Lock()
	cut.armed = true
	cut.mu.Unlock()
	for _, fragment := range []string{"a", "b"} {
		c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: []string{fragment}, Outcome: OutcomeUnknown})
	}
	release() // the voice's events end, and the loop writes its decisions
	if point == afterEveryWrite {
		drainRecord(t, r)
		eventually(t, "the loop's writes or refusals of the split", func() bool {
			cut.mu.Lock()
			defer cut.mu.Unlock()
			return len(cut.wrote) > 0 || refusals > 0 && cut.refused == refusals
		})
		drainRecord(t, r)
		cut.end()
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("control: the end's write never ran at this point")
	}
	drainRecord(t, r)
	cut.mu.Lock()
	refused, wrote, control := cut.refused, slices.Clone(cut.wrote), slices.Clone(cut.control)
	cut.mu.Unlock()
	for _, line := range control {
		t.Errorf("control: %s", line)
	}
	if refusals > 0 && refused == 0 {
		t.Fatal("control: SQLite refused no split")
	}
	if refusals == 0 && refused != 0 {
		t.Fatalf("control: SQLite refused %d splits, want none", refused)
	}
	owed := owedNotices(t, notices())
	after := saidRowsOfSession(t, store)
	var refusalLogs int
	for _, line := range r.logsNow() {
		if strings.Contains(line, "voice: write the rows of a split speech:") {
			refusalLogs++
		}
	}
	r.l.mu.Lock()
	lost := tk.lostDeliveries
	r.l.mu.Unlock()
	t.Logf("SQLite refused %d splits; the loop wrote %q, logged %d refusals, lost %d deliveries; said rows after %q; the store owes %d notices, want %d",
		refused, wrote, refusalLogs, lost, after, len(owed), want)
	for _, w := range wrote {
		if !strings.HasPrefix(w, "split:") {
			t.Errorf("the loop wrote %q: a refused split fell back to separate writes", wrote)
			break
		}
	}
	// Before the loop's first write the end disarms the store, which then
	// records none of the loop's writes.
	if refusals < 2 && point != beforeFirstWrite && len(wrote) != 1 {
		t.Errorf("the loop wrote %q, want the split as one write", wrote)
	}
	if refusals == 2 {
		stillWhole := []string{"One moment. " + second + "/delivery_pending@1"}
		if !slices.Equal(after, stillWhole) {
			t.Errorf("after the last refusal the record holds %q, want it as it was before the split, %q", after, stillWhole)
		}
		if refusalLogs != 2 || lost != 1 {
			t.Errorf("the loop logged %d refusals and lost %d deliveries, want 2 and 1, as for its other writes", refusalLogs, lost)
		}
	} else if refusalLogs != refusals || lost != 0 {
		t.Errorf("the loop logged %d refusals and lost %d deliveries, want %d and 0: the split was stored", refusalLogs, lost, refusals)
	}
	if len(owed) != want {
		t.Errorf("the store owes %d notices, want %d", len(owed), want)
	}
}

// TestASplitWithAnErasedRestRowOwesNoFalseNotice: the row lives in the
// middle exchange of a talk of three, and a close sends its rest to the
// first exchange and to the third, whose span a segment deletion erased
// before the loop writes. The split is still one write: the store does not
// store the erased row and stores the rest, in that write, so the message
// the voice said in the first exchange keeps its row at every moment. The
// meeting's end, or a crash and the next start's recovery, is written
// before the loop's first write, after it, and after every write. Each case
// is run with a message the voice never said too, which owes its notice.
//
// At 506f3160 the store refused the split whole for its erased row and the
// loop fell back to separate writes: the end after every write owes the
// right notice there but finds those writes, so that point is part of the
// red, not a control. The control is the same split with nothing erased,
// which is one write at both commits and owes the same notices.
func TestASplitWithAnErasedRestRowOwesNoFalseNotice(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		for _, said := range []bool{true, false} {
			for _, erase := range []bool{true, false} {
				for _, point := range []string{beforeFirstWrite, afterFirstWrite, afterEveryWrite} {
					name := refusedPointName(point)
					if !erase {
						name = "control: nothing erased/" + name
					}
					if recovery {
						name = "a crash and its recovery/" + name
					} else {
						name = "the end/" + name
					}
					second, want := "The bridge is ready.", 0
					if !said {
						name, second, want = "the voice never said it/"+name, "I am still looking.", 1
					}
					t.Run(name, func(t *testing.T) {
						runErasedRestSplit(t, recovery, erase, point, second, want)
					})
				}
			}
		}
	}
}

// refusedPointName is point as the two tests above name it: the end after
// every write is a control in the tests of the split's two writes, and part
// of the red here.
func refusedPointName(point string) string {
	if point == afterEveryWrite {
		return "the end writes after every write of the loop"
	}
	return point
}

func runErasedRestSplit(t *testing.T, recovery, erase bool, point, second string, want int) {
	const first, arrival, third = uint64(905), uint64(907), uint64(909)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	cut := &endBetweenWritesStore{SQLiteStore: store, point: point}
	r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
		c.Recorder = cut
		c.Red = func() bool { return true }
	})
	c := r.wake("check the bridge")
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()
	c.send(TalkEvent{Kind: SpeechStarted, Speech: first})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: first})
	c.barrier(t)
	r.quietPastWork()
	drainRecord(t, r)
	open := func(n int) (at, heardFrom, heardTo time.Time) {
		t.Helper()
		r.hear("Wispr, another question", true)
		eventually(t, "the next exchange of the kept talk", func() bool {
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			return r.l.ex != nil && r.l.ex.n == n
		})
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		if r.l.ex.talk != tk {
			t.Fatalf("control: exchange %d left the kept talk", n)
		}
		return r.clock.Now(), r.l.ex.heardFrom, r.l.ex.heardTo
	}
	at2, _, _ := open(2)
	if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(time.Second)
	c.send(TalkEvent{Kind: SpeechStarted, Speech: arrival, At: at2})
	whole := ""
	spoken := []TalkEvent{
		{Kind: Said, Speech: arrival, Fragment: "a", Text: "One moment. "},
		{Kind: Said, Speech: arrival, Fragment: "b", Text: second},
		{Kind: Said, Speech: arrival, Fragment: "c", Text: " Anything else?"},
	}
	for i := range spoken {
		c.send(spoken[i])
		whole += spoken[i].Text
	}
	c.send(TalkEvent{Kind: SpeechEnded, Speech: arrival})
	c.barrier(t)
	r.quietPastWork()
	drainRecord(t, r)
	at3, erasedFrom, erasedTo := open(3)
	c.send(TalkEvent{Kind: SpeechStarted, Speech: third, At: at3})
	c.barrier(t)

	release := c.gate(func(g chan struct{}) { c.closeGate = g })
	defer release()
	r.closeGate()
	r.l.BeforeSessionEnd("sess-1")
	before := saidRowsOfSession(t, store)
	if !slices.ContainsFunc(before, func(row string) bool { return strings.HasPrefix(row, whole+"/") }) {
		t.Fatalf("control: the record does not hold the whole answer after the end's wait: %q", before)
	}
	// A segment deletion of the third exchange's question: its span is
	// erased, and no row of it may be stored from now on.
	const layout = "2006-01-02T15:04:05.000000000Z07:00"
	if erase {
		if _, err := store.DB().Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES(?, ?, ?)`,
			"sess-1", erasedFrom.UTC().Format(layout), erasedTo.UTC().Format(layout)); err != nil {
			t.Fatal(err)
		}
	}
	ended := make(chan error, 1)
	end, notices := endsOf(t, store, recovery, ended)
	cut.end = end
	cut.mu.Lock()
	cut.armed = true
	cut.mu.Unlock()
	decided := []TalkEvent{
		{Kind: Delivered, Speech: arrival, Fragments: []string{"a"}, Outcome: OutcomeUnknown},
		{Kind: Delivered, Speech: first, Fragments: []string{"b"}, Outcome: OutcomeUnknown},
		{Kind: Delivered, Speech: third, Fragments: []string{"c"}, Outcome: OutcomeUnknown},
	}
	for i := range decided {
		c.send(decided[i])
	}
	release()
	if point == afterEveryWrite {
		drainRecord(t, r)
		waitForLoopWrites(t, cut)
		cut.end()
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("control: the end's write never ran at this point")
	}
	drainRecord(t, r)
	owed := owedNotices(t, notices())
	after := saidRowsOfSession(t, store)
	cut.mu.Lock()
	wrote := slices.Clone(cut.wrote)
	cut.mu.Unlock()
	r.l.mu.Lock()
	lost := tk.lostDeliveries
	r.l.mu.Unlock()
	t.Logf("rows before %q; the loop wrote %q, lost %d deliveries; said rows after %q; the store owes %d notices, want %d",
		before, wrote, lost, after, len(owed), want)
	if point != beforeFirstWrite {
		if len(wrote) != 1 || !strings.HasPrefix(wrote[0], "split:") {
			t.Errorf("the loop wrote %q: want the shortening and every row its rest needs as one split write", wrote)
		}
	}
	wantRows := []string{"One moment. /delivery_unknown@2", second + "/delivery_unknown@1"}
	for _, w := range wantRows {
		if !slices.Contains(after, w) {
			t.Errorf("control: no row %q after the close: %q", w, after)
		}
	}
	thirdRow := slices.ContainsFunc(after, func(row string) bool { return strings.HasPrefix(row, " Anything else?/") })
	if erase && thirdRow {
		t.Errorf("the row whose span a deletion erased was stored: %q", after)
	}
	if !erase && !thirdRow {
		t.Errorf("control: with nothing erased, no row of the third exchange after the close: %q", after)
	}
	if lost != 0 {
		t.Errorf("the loop lost %d deliveries: a row an erasure refused is gone, not lost", lost)
	}
	if len(owed) != want {
		t.Errorf("the store owes %d notices, want %d", len(owed), want)
	}
}

// TestALaterDecisionOfARestRowLandsOnThatRow: the first fragment of a
// speech is decided and the second is not yet, so the loop splits the row:
// the first fragment keeps it and the second takes a rest row, still
// pending. The second fragment's decision, later, must land on that rest
// row: the split gives the row its id. A rest row left with no id takes no
// later write at all, and stays pending, "not confirmed heard yet", for
// good. The speech's exchange ended as the next question opened another, so
// each decision is a late transcript the loop writes once it settles. The
// control reads the record after the split, before the second decision.
func TestALaterDecisionOfARestRowLandsOnThatRow(t *testing.T) {
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
		c.Recorder = store
		c.Red = func() bool { return true }
	})
	c := r.wake("check the bridge")
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()
	const speech = 907
	c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
	c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "a", Text: "One moment. "})
	c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "b", Text: "The bridge is ready."})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
	c.barrier(t)
	r.quietPastWork()
	drainRecord(t, r)
	r.hear("Wispr, another question", true)
	eventually(t, "the next exchange of the kept talk", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return r.l.ex != nil && r.l.ex.n == 2 && r.l.ex.talk == tk
	})
	settle := func() []string {
		t.Helper()
		c.barrier(t)
		r.quietPastWork()
		drainRecord(t, r)
		return saidRowsOfSession(t, store)
	}
	whole := []string{"One moment. The bridge is ready./delivery_pending@1"}
	if rows := settle(); !slices.Equal(rows, whole) {
		t.Fatalf("control: the record holds %q once the exchange ended, want %q", rows, whole)
	}

	c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: []string{"a"}, Outcome: OutcomeUnknown})
	split := settle()
	wantSplit := []string{"One moment. /delivery_unknown@1", "The bridge is ready./delivery_pending@1"}
	if !slices.Equal(split, wantSplit) {
		t.Fatalf("control: after the first decision the record holds %q, want the split %q", split, wantSplit)
	}

	c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: []string{"b"}, Outcome: OutcomeConfirmed})
	after := settle()
	t.Logf("after the split %q; after the rest row's decision %q", split, after)
	want := []string{"One moment. /delivery_unknown@1", "The bridge is ready./@1"}
	if !slices.Equal(after, want) {
		t.Errorf("after the rest row's decision the record holds %q, want %q: the decision did not land on the rest row", after, want)
	}
}
