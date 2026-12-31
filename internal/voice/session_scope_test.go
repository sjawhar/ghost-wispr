package voice

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// scopeStore is a record on its own file that holds recorder sessions ids.
func scopeStore(t *testing.T, ids ...string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, id := range ids {
		if err := store.CreateSession(id, loopBase.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// eraseSpan records, as a segment delete of session does, that the words said
// from from to to were erased: the store refuses a said row's decision into
// that span with storage.ErrVoiceItemErased.
func eraseSpan(t *testing.T, store *storage.SQLiteStore, session string, from, to time.Time) {
	t.Helper()
	const layout = "2006-01-02T15:04:05.000000000Z07:00"
	if _, err := store.DB().Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES (?, ?, ?)`,
		session, from.UTC().Format(layout), to.UTC().Format(layout)); err != nil {
		t.Fatal(err)
	}
}

// saidRows is the text of each said row of session in the store.
func saidRows(t *testing.T, store *storage.SQLiteStore, session string) []string {
	t.Helper()
	items, err := store.VoiceItems(session)
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for i := range items {
		if items[i].Kind == "said" {
			said = append(said, items[i].Text)
		}
	}
	return said
}

// TestAnOldSessionsErasedDecisionKeepsTheCurrentSessionsSpeech: an old
// recorder session's kept conversation is still closing when the next session
// starts, and the next session's voice says an agent's message. The old
// voice's last decision moves a said row of the old session into a span a
// segment delete erased, so the store refuses it and the loop drops the old
// session's words. The current session's speech keeps its run and its
// fragment's row link, and the record stores its said row. The control is the
// same sessions with nothing erased.
func TestAnOldSessionsErasedDecisionKeepsTheCurrentSessionsSpeech(t *testing.T) {
	runParallel(t)
	for _, erase := range []bool{false, true} {
		name := "the old session's decision lands in an erased span"
		if !erase {
			name = "control: nothing erased"
		}
		t.Run(name, func(t *testing.T) {
			oldErasedDecisionThroughEvents(t, erase)
		})
	}
}

func oldErasedDecisionThroughEvents(t *testing.T, erase bool) {
	store := scopeStore(t, "sess-1")
	r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
		c.Recorder = store
		c.Red = func() bool { return true }
	})
	c := r.wake("old first question")
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()
	c.send(TalkEvent{Kind: SpeechStarted, Speech: 905})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 905})
	c.barrier(t)
	r.quietPastWork()
	drainRecord(t, r)
	open := func(n int) time.Time {
		t.Helper()
		r.hear("Wispr, another old question", true)
		eventually(t, "the next exchange", func() bool {
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			return r.l.ex != nil && r.l.ex.n == n && r.l.ex.talk == tk
		})
		return r.clock.Now()
	}
	at2 := open(2)
	if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-old", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(time.Second)
	c.send(TalkEvent{Kind: SpeechStarted, Speech: 907, At: at2})
	c.send(TalkEvent{Kind: Said, Speech: 907, Fragment: "a", Text: "Old prefix. "})
	c.send(TalkEvent{Kind: Said, Speech: 907, Fragment: "b", Text: "The bridge is ready."})
	c.send(TalkEvent{Kind: Said, Speech: 907, Fragment: "c", Text: " Old suffix."})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 907})
	c.barrier(t)
	r.quietPastWork()
	drainRecord(t, r)
	at3 := open(3)
	c.send(TalkEvent{Kind: SpeechStarted, Speech: 909, At: at3})
	c.barrier(t)
	r.l.mu.Lock()
	erasedFrom, erasedTo := r.l.ex.heardFrom, r.l.ex.heardTo
	r.l.mu.Unlock()
	release := c.gate(func(g chan struct{}) { c.closeGate = g })
	defer release()
	r.closeGate()
	if erase {
		eraseSpan(t, store, "sess-1", erasedFrom, erasedTo)
	}
	// The old session ends before its voice's last delivery events, and the
	// next session starts while the old conversation is still closing.
	if err := store.EndSession("sess-1", loopBase.Add(time.Hour), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("sess-2", loopBase); err != nil {
		t.Fatal(err)
	}
	r.startSession("sess-2")
	r.clock.Advance(time.Second)
	next := r.wake("new session question")
	if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-new", SourceSession: "agent-2", Text: "Current session answer.", IssuedAt: r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(time.Second)
	next.send(TalkEvent{Kind: SpeechStarted, Speech: 1001})
	next.send(TalkEvent{Kind: Said, Speech: 1001, Fragment: "new", Text: "Current session answer."})
	next.barrier(t)
	r.l.mu.Lock()
	current := r.l.ex
	before := len(current.said)
	r.l.mu.Unlock()
	if before != 1 {
		t.Fatalf("control: the current exchange holds %d runs, want 1", before)
	}
	// The old voice's last decisions: the one of speech 909 moves fragment
	// "a" to the third exchange, whose span the segment delete erased.
	c.send(TalkEvent{Kind: Delivered, Speech: 909, Fragments: []string{"a"}, Outcome: OutcomeUnknown})
	c.send(TalkEvent{Kind: Delivered, Speech: 905, Fragments: []string{"b"}, Outcome: OutcomeUnknown})
	c.send(TalkEvent{Kind: Delivered, Speech: 907, Fragments: []string{"c"}, Outcome: OutcomeUnknown})
	release()
	eventually(t, "the old conversation closed", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return tk.isGone
	})
	drainRecord(t, r)
	r.l.mu.Lock()
	after := len(current.said)
	linked := current.talk.fragments["new"].row != nil
	r.l.mu.Unlock()
	// The old row's decision took the erased path only when its span was
	// erased: then it is decided at its own exchange, else at the third.
	oldItems, err := store.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	want := 3
	if erase {
		want = 2
	}
	decided := false
	for i := range oldItems {
		item := &oldItems[i]
		decided = decided || item.Kind == "said" && item.Text == "Old prefix. " && item.Status == storage.VoiceDeliveryUnknown && item.Exchange == want
	}
	if !decided {
		t.Fatalf("control: the old session's rows are %+v, want its moved row decided unknown in exchange %d", oldItems, want)
	}
	next.send(TalkEvent{Kind: Delivered, Speech: 1001, Fragments: []string{"new"}, Outcome: OutcomeConfirmed})
	next.send(TalkEvent{Kind: SpeechEnded, Speech: 1001})
	next.barrier(t)
	r.quietPastWork()
	drainRecord(t, r)
	said := saidRows(t, store, "sess-2")
	t.Logf("erased=%v: the current exchange's runs %d -> %d, its fragment in a run %v, its said rows %q", erase, before, after, linked, said)
	if after != before || !linked || !slices.Contains(said, "Current session answer.") {
		t.Error("an old session's erased decision dropped the current session's said words")
	}
}

// decideOldRow has the loop decide, late, a pending said row of session
// sess-old that it no longer holds a conversation of: the effect it queues is
// the decision flushSaidLocked writes, unknown, into a span of sess-old that
// a segment delete erased when erase is set. The store refuses that decision,
// and the row is decided at its own span; with nothing erased, at the new one.
func decideOldRow(t *testing.T, r *loopRig, store *storage.SQLiteStore, erase bool) {
	t.Helper()
	from, to := loopBase.Add(-10*time.Second), loopBase.Add(-9*time.Second)
	targetFrom, targetTo := loopBase.Add(-8*time.Second), loopBase.Add(-7*time.Second)
	id, ok, err := store.AddVoiceItem(storage.VoiceItem{SessionID: "sess-old", Exchange: 1, Kind: "said", At: from, HeardFrom: &from, HeardTo: &to,
		Text: "Old prefix. Old rest.", Status: storage.VoiceDeliveryPending, Speech: 907})
	if err != nil || !ok {
		t.Fatalf("control: insert the old row: %v %v", ok, err)
	}
	if erase {
		eraseSpan(t, store, "sess-old", targetFrom, targetTo)
	}
	old := &loopExchange{talk: &talk{sessionID: "sess-old"}, n: 2, sessionID: "sess-old", bound: true, ended: true, heardFrom: targetFrom, heardTo: targetTo}
	old.said = []*loopSaid{{
		speech: 908, status: storage.VoiceDeliveryUnknown, dirty: true,
		row:             &loopRow{id: id, originExchange: 1, originSpeech: 907, originFrom: from, originTo: to},
		publishedStatus: storage.VoiceDeliveryPending, publishedText: "Old prefix. Old rest.",
		fragments: []*loopFragment{{key: "old", text: "Old prefix. Old rest.", outcome: OutcomeUnknown}},
	}}
	r.l.mu.Lock()
	r.l.flushSaidLocked(old)
	r.l.unlock()
	drainRecord(t, r)
	items, err := store.VoiceItems("sess-old")
	if err != nil {
		t.Fatal(err)
	}
	want := 2
	if erase {
		want = 1
	}
	if len(items) != 1 || items[0].Status != storage.VoiceDeliveryUnknown || items[0].Exchange != want {
		t.Fatalf("control: the old rows are %+v, want one decided unknown in exchange %d", items, want)
	}
}

// TestAnOldSessionsDeletionKeepsTheCurrentExchangesSpeech: while the current
// session's exchange holds its voice's speech, still undecided, a late
// decision of an old session's said row into a span a segment delete erased,
// or a segment delete of the old session, drops none of the current session's
// words: its exchange keeps its run and its fragment's row link, and the
// record stores its said row. The control is the same decision with nothing
// erased.
func TestAnOldSessionsDeletionKeepsTheCurrentExchangesSpeech(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		event func(t *testing.T, r *loopRig, store *storage.SQLiteStore)
	}{
		{"control: the old row's decision lands in no erased span", func(t *testing.T, r *loopRig, store *storage.SQLiteStore) {
			decideOldRow(t, r, store, false)
		}},
		{"the old row's decision lands in an erased span", func(t *testing.T, r *loopRig, store *storage.SQLiteStore) {
			decideOldRow(t, r, store, true)
		}},
		{"a segment delete of the old session", func(_ *testing.T, r *loopRig, _ *storage.SQLiteStore) {
			r.l.SegmentsDeleted("sess-old")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := scopeStore(t, "sess-old", "sess-2")
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) { c.Recorder = store })
			r.startSession("sess-2")
			c := r.wake("check the bridge")
			c.send(TalkEvent{Kind: SpeechStarted, Speech: 999})
			c.send(TalkEvent{Kind: Said, Speech: 999, Fragment: "new", Text: "The current session's answer."})
			c.barrier(t)
			r.l.mu.Lock()
			ex := r.l.ex
			before := len(ex.said)
			r.l.mu.Unlock()
			if before != 1 {
				t.Fatalf("control: the current exchange holds %d runs, want 1", before)
			}
			tc.event(t, r, store)
			drainRecord(t, r)
			r.l.mu.Lock()
			after := len(ex.said)
			linked := ex.talk.fragments["new"].row != nil
			r.l.mu.Unlock()
			c.send(TalkEvent{Kind: Delivered, Speech: 999, Fragments: []string{"new"}, Outcome: OutcomeConfirmed})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 999})
			c.barrier(t)
			r.quietPastWork()
			drainRecord(t, r)
			said := saidRows(t, store, "sess-2")
			t.Logf("the current exchange's runs %d -> %d, its fragment in a run %v, its said rows %q", before, after, linked, said)
			if after != before || !linked || !slices.Contains(said, "The current session's answer.") {
				t.Error("an old session's deletion dropped the current session's speech")
			}
		})
	}
}

// twoSessions is a loop that holds words of two recorder sessions. Of each,
// a room final heard while it recorded, and an exchange of its kept
// conversation whose voice said an answer that is still undecided, its said
// row stored pending. The old one, sess-1, ended in the session manager but
// its end has not reached the loop, and its conversation is still closing;
// the current one, sess-2, saved an earlier conversation, the one saved
// conversation the loop keeps.
type twoSessions struct {
	r     *loopRig
	store *storage.SQLiteStore
	conv  map[string]*fakeTalk
	ex    map[string]*loopExchange
}

// sessionItems is what the loop holds of one recorder session.
type sessionItems struct {
	runs   int      // its exchange's runs of the voice's speech
	linked bool     // its answer's fragment is in a run
	heard  bool     // its exchange holds its heard span
	recent bool     // its room final is in the seed of a new conversation
	saved  bool     // its saved conversation is in the seed of a new conversation of it
	rows   []string // its said rows in the store, text and delivery status
}

func newTwoSessions(t *testing.T) *twoSessions {
	t.Helper()
	s := &twoSessions{store: scopeStore(t, "sess-1", "sess-2"), conv: map[string]*fakeTalk{}, ex: map[string]*loopExchange{}}
	s.r = newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) { c.Recorder = s.store })
	r := s.r
	r.hear("ROOM-sess-1 the budget is due.", true)
	s.answer(t, "sess-1", r.wake("what is happening?"))
	old := s.conv["sess-1"]
	t.Cleanup(old.gate(func(g chan struct{}) { old.closeGate = g }))
	r.startSession("sess-2")
	r.hear("ROOM-sess-2 the launch is on Friday.", true)
	earlier := r.wake("when is the launch?")
	earlier.setSaved(turn("user", "SAVED-sess-2 when is the launch?"))
	r.quiet()
	earlier.send(TalkEvent{Kind: Closed, Err: errors.New("session expired")})
	earlier.endEvents()
	eventually(t, "the earlier conversation of sess-2 saved", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return r.l.savedFor == "sess-2"
	})
	s.answer(t, "sess-2", r.wake("and who presents?"))
	for _, id := range []string{"sess-1", "sess-2"} {
		got := s.items(t, id)
		if got.runs != 1 || !got.linked || !got.heard || !got.recent || got.saved != (id == "sess-2") ||
			!slices.Equal(got.rows, []string{"ANSWER-" + id + " " + storage.VoiceDeliveryPending}) {
			t.Fatalf("control: the loop holds %+v of %s, want each of its items", got, id)
		}
	}
	return s
}

// answer has c's voice say an answer it does not decide, and ends c's
// exchange, so its said row is stored pending.
func (s *twoSessions) answer(t *testing.T, id string, c *fakeTalk) {
	t.Helper()
	s.r.l.mu.Lock()
	s.ex[id] = s.r.l.ex
	s.r.l.mu.Unlock()
	s.conv[id] = c
	c.send(TalkEvent{Kind: SpeechStarted, Speech: 1})
	c.send(TalkEvent{Kind: Said, Speech: 1, Fragment: "answer-" + id, Text: "ANSWER-" + id})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 1})
	s.r.quiet()
	eventually(t, "the exchange of "+id+" to end", func() bool {
		s.r.l.mu.Lock()
		defer s.r.l.mu.Unlock()
		return s.ex[id].ended
	})
	drainRecord(t, s.r)
}

func (s *twoSessions) items(t *testing.T, id string) sessionItems {
	t.Helper()
	drainRecord(t, s.r)
	var got sessionItems
	s.r.l.mu.Lock()
	ex := s.ex[id]
	got.runs = len(ex.said)
	f := ex.talk.fragments["answer-"+id]
	got.linked = f != nil && f.row != nil
	got.heard = !ex.heardFrom.IsZero() && !ex.heardTo.IsZero()
	seed := s.r.l.seedLocked(id)
	s.r.l.mu.Unlock()
	got.recent = slices.ContainsFunc(seed.Recent, func(turn TurnText) bool { return strings.HasPrefix(turn.Text, "ROOM-"+id+" ") })
	got.saved = slices.ContainsFunc(seed.Turns, func(turn SeedTurn) bool { return strings.HasPrefix(turn.Text, "SAVED-"+id+" ") })
	items, err := s.store.VoiceItems(id)
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		if items[i].Kind == "said" {
			got.rows = append(got.rows, items[i].Text+" "+items[i].Status)
		}
	}
	return got
}

// eraseDecision has the voice of id decide its answer heard, into its
// exchange's span, which a segment delete of id erased: the store refuses
// the decision, and the loop drops id's words as it would after the delete.
func (s *twoSessions) eraseDecision(t *testing.T, id string) {
	t.Helper()
	s.r.l.mu.Lock()
	ex := s.ex[id]
	from, to := ex.heardFrom, ex.heardTo
	s.r.l.mu.Unlock()
	eraseSpan(t, s.store, id, from, to)
	s.conv[id].send(TalkEvent{Kind: Delivered, Speech: 1, Fragments: []string{"answer-" + id}, Outcome: OutcomeConfirmed})
	s.r.clock.Advance(loopSaidSettle)
	eventually(t, "the refused decision to drop the runs of "+id, func() bool {
		s.r.l.mu.Lock()
		defer s.r.l.mu.Unlock()
		return len(ex.said) == 0
	})
}

// TestASessionEventLeavesAnotherSessionsItems fails if an end, a session
// delete, a segment delete or an erased decision of one recorder session
// changes what the loop holds of the other (sessionItems), or leaves its own
// session's room words or saved conversation in a new conversation's seed.
// Each event is of the old session, and of the current one, which alone has a
// saved conversation: the drop of the session an event is about is the
// control that shows each check can see a change. A delete or an erased
// decision drops its session's runs too; an end leaves them to settle as its
// conversation closes. After an event of the old session, the current one's
// answer, decided heard, is stored as heard.
func TestASessionEventLeavesAnotherSessionsItems(t *testing.T) {
	runParallel(t)
	for _, event := range []struct {
		name      string
		dropsRuns bool
		run       func(t *testing.T, s *twoSessions, id string)
	}{
		{"an end", false, func(_ *testing.T, s *twoSessions, id string) {
			s.r.mu.Lock()
			if s.r.session == id {
				s.r.session = ""
			}
			s.r.mu.Unlock()
			s.r.l.SessionEnded(id)
		}},
		{"a session delete", true, func(_ *testing.T, s *twoSessions, id string) { s.r.l.SessionsDeleted([]string{id}) }},
		{"a segment delete", true, func(_ *testing.T, s *twoSessions, id string) { s.r.l.SegmentsDeleted(id) }},
		{"an erased decision", true, func(t *testing.T, s *twoSessions, id string) { s.eraseDecision(t, id) }},
	} {
		for _, of := range []struct{ name, id, other string }{
			{"of the old session", "sess-1", "sess-2"},
			{"of the current session", "sess-2", "sess-1"},
		} {
			t.Run(event.name+" "+of.name, func(t *testing.T) {
				s := newTwoSessions(t)
				other := s.items(t, of.other)
				event.run(t, s, of.id)
				if got := s.items(t, of.other); !sessionItemsEqual(got, other) {
					t.Errorf("%s of %s changed what the loop holds of %s: %+v, was %+v", event.name, of.id, of.other, got, other)
				}
				got := s.items(t, of.id)
				if got.recent || got.saved {
					t.Errorf("%s of %s left its room words or saved conversation in a new conversation's seed: %+v", event.name, of.id, got)
				}
				if event.dropsRuns && (got.runs != 0 || got.linked || got.heard) {
					t.Errorf("%s of %s left its exchange's runs or heard span: %+v", event.name, of.id, got)
				}
				if of.other != "sess-2" {
					return
				}
				s.conv["sess-2"].send(TalkEvent{Kind: Delivered, Speech: 1, Fragments: []string{"answer-sess-2"}, Outcome: OutcomeConfirmed})
				s.r.clock.Advance(loopSaidSettle) // the decision's write is queued as its burst settles
				if rows := s.items(t, "sess-2").rows; !slices.Equal(rows, []string{"ANSWER-sess-2 "}) {
					t.Errorf("after %s of sess-1, the current session's answer decided heard is stored as %q, want it heard", event.name, rows)
				}
			})
		}
	}
}

func sessionItemsEqual(a, b sessionItems) bool {
	return a.runs == b.runs && a.linked == b.linked && a.heard == b.heard && a.recent == b.recent && a.saved == b.saved && slices.Equal(a.rows, b.rows)
}

// TestARoomWordHeardBeforeItsSessionSettledGoesWithThatSession: a final heard
// while no recorder session has settled belongs to the start that settles
// next, as an exchange that opens then does. A late end of the session before
// keeps it in a new conversation's seed, and the end of the session it
// belongs to drops it. The control finds it in the seed before either end.
func TestARoomWordHeardBeforeItsSessionSettledGoesWithThatSession(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	inSeed := func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return seedHas(r.l.seedLocked("sess-2"), "BEFORE-START")
	}
	r.setSession("")
	r.hear("BEFORE-START the room talks as the recording starts.", true)
	r.startSession("sess-2")
	if !inSeed() {
		t.Fatal("control: the room's word is in no new conversation's seed")
	}
	r.l.SessionEnded("sess-1")
	if !inSeed() {
		t.Error("the late end of the session before dropped a word of the session that settled after it")
	}
	r.l.SessionEnded("sess-2")
	if inSeed() {
		t.Error("the end of the session that settled after the word left it in a new conversation's seed")
	}
}
