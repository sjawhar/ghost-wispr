package voice

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// Three meetings with session ids as the session manager makes them, each
// its start time to the second: A's sorts before B's, and B's before C's.
const (
	meetingA = "20270101100000"
	meetingB = "20270101110000"
	meetingC = "20270101120000"
)

// letter is the name a meeting's words carry in these tests.
func letter(id string) string {
	if id == meetingA {
		return "A"
	}
	return "B"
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

// loopHolds reports whether the loop holds a room final with text among the
// words it gives new conversations' seeds.
func loopHolds(r *loopRig, text string) bool {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	for _, x := range r.l.recent {
		if strings.Contains(x.Text, text) {
			return true
		}
	}
	return false
}

// savedTurns is which of id's saved turns, its user turn and its reply, are
// in the saved conversation the loop holds for id, apart from the turns an
// older meeting's end kept.
func savedTurns(r *loopRig, id string) string {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	var user, reply bool
	if r.l.savedFor == id {
		for _, turn := range r.l.saved {
			user = user || strings.HasPrefix(turn.Text, "SAVED-"+letter(id)+"-USER ")
			reply = reply || strings.HasPrefix(turn.Text, "SAVED-"+letter(id)+"-REPLY ")
		}
	}
	return fmt.Sprintf("user=%v reply=%v", user, reply)
}

// The saved conversation the loop keeps, in three forms: B's, saved by a talk
// seeded with B's own words only; B's, saved by a talk seeded with A's words
// as well; and A's, saved before B started.
const (
	savedOfBSeededByB   = "saved by B seeded with B's words"
	savedOfBSeededWithA = "saved by B seeded with A's words"
	savedOfA            = "saved by A"
)

// twoSessions is a loop that holds words of two meetings, A and then B, each
// learned by its start hook. Of each, a room final heard after the loop
// learned of its start, an exchange of its kept conversation whose voice said
// an answer that is still undecided, its said row stored pending, and an
// agent's reply delivered while it recorded, stored held and announced. A
// ended in the session manager but its end has not reached the loop, and its
// conversation is still closing; B has the waiting light on for its reply.
// form says which saved conversation the loop keeps. The loop also holds a
// final of A that the session manager handled before B started but whose
// callback reached the loop only after B's start did, except in the form
// whose saving talk is seeded with B's words only, where no word of A is
// recent when B's talks open.
type twoSessions struct {
	r     *loopRig
	store *storage.SQLiteStore
	conv  map[string]*fakeTalk
	ex    map[string]*loopExchange
	form  string
}

// sessionItems is what the loop holds of one meeting.
type sessionItems struct {
	runs   int      // its exchange's runs of the voice's speech
	linked bool     // its answer's fragment is in a run
	heard  bool     // its exchange holds its heard span
	recent bool     // its room final is among the words the loop holds
	saved  string   // which turns of its saved conversation the loop holds
	rows   []string // its said rows in the store, text and delivery status
	notice string   // its agent's reply in the store, and the waiting light for it
}

func newTwoSessions(t *testing.T, form string) *twoSessions {
	t.Helper()
	s := &twoSessions{store: scopeStore(t, meetingA, meetingB), conv: map[string]*fakeTalk{}, ex: map[string]*loopExchange{}, form: form}
	s.r = newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
		c.Recorder = s.store
		c.Red = func() bool { return true }
		// With no waiting light the loop lights none, and the notice
		// column would compare nothing.
		c.Waiting = &fakeWaitingLight{}
	})
	r := s.r
	r.startSession(meetingA)
	// Each meeting's words come strictly after the loop learned of its
	// start: the session manager handled them while it recorded.
	r.clock.Advance(time.Millisecond)
	if form != savedOfBSeededByB {
		r.hear("ROOM-A the budget is due.", true)
	}
	if form == savedOfA {
		s.saveEarlier(t, meetingA, r.wake("when is the budget due?"))
	}
	s.answer(t, meetingA, r.wake("what is happening?"))
	s.deliver(t, meetingA)
	old := s.conv[meetingA]
	t.Cleanup(old.gate(func(g chan struct{}) { old.closeGate = g }))
	var late *Transcript
	if form == savedOfBSeededByB {
		r.clock.Advance(recentKept + time.Millisecond)
	} else {
		late = r.result("LATE-A the last words before the stop.", true)
	}
	r.clock.Advance(time.Millisecond)
	r.startSession(meetingB)
	if late != nil {
		r.l.OnTranscript(late)
	}
	r.clock.Advance(time.Millisecond)
	r.hear("ROOM-B the launch is on Friday.", true)
	if form != savedOfA {
		s.saveEarlier(t, meetingB, r.wake("when is the launch?"))
	}
	s.answer(t, meetingB, r.wake("and who presents?"))
	s.deliver(t, meetingB)
	for _, id := range []string{meetingA, meetingB} {
		if got, want := s.items(t, id), s.want(id); !sessionItemsEqual(got, want) {
			t.Fatalf("control: the loop holds %+v of %s, want %+v", got, id, want)
		}
	}
	if late != nil && !loopHolds(r, "LATE-A") {
		t.Fatal("control: the loop does not hold the final whose callback came late")
	}
	return s
}

// saveEarlier has c, a conversation of id, close and save a user turn and a
// reply.
func (s *twoSessions) saveEarlier(t *testing.T, id string, c *fakeTalk) {
	t.Helper()
	c.setSaved(turn("user", "SAVED-"+letter(id)+"-USER an earlier question."), turn("assistant", "SAVED-"+letter(id)+"-REPLY an earlier answer."))
	s.r.quiet()
	c.send(TalkEvent{Kind: Closed, Err: errors.New("session expired")})
	c.endEvents()
	eventually(t, "the earlier conversation of "+id+" saved", func() bool {
		s.r.l.mu.Lock()
		defer s.r.l.mu.Unlock()
		return s.r.l.savedFor == id && len(s.r.l.saved) == 2
	})
}

// want is what the loop holds of id once newTwoSessions made it.
func (s *twoSessions) want(id string) sessionItems {
	saved := (id == meetingB) != (s.form == savedOfA)
	return sessionItems{runs: 1, linked: true, heard: true, recent: id == meetingB || s.form != savedOfBSeededByB,
		saved: fmt.Sprintf("user=%v reply=%v", saved, saved),
		rows:  []string{"ANSWER-" + letter(id) + " " + storage.VoiceDeliveryPending}, notice: fmt.Sprintf("held=true announced=true light=%v", id == meetingB)}
}

// deliver has an agent's reply reach the loop while id records.
func (s *twoSessions) deliver(t *testing.T, id string) {
	t.Helper()
	if err := s.r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-" + id, SourceSession: "agent-" + letter(id), Text: "REPLY-" + letter(id) + " the deck is ready.", IssuedAt: s.r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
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
	c.send(TalkEvent{Kind: Said, Speech: 1, Fragment: "answer-" + id, Text: "ANSWER-" + letter(id)})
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
	light := s.r.l.heldFor == id && s.r.l.heldLit
	s.r.l.mu.Unlock()
	got.recent = loopHolds(s.r, "ROOM-"+letter(id)+" ")
	got.saved = savedTurns(s.r, id)
	reply, found, err := s.store.VoiceReplyByEvent("evt-" + id)
	if err != nil {
		t.Fatal(err)
	}
	got.notice = fmt.Sprintf("none light=%v", light)
	if found {
		got.notice = fmt.Sprintf("held=%v announced=%v light=%v", reply.Held, reply.AnnouncedAt != nil, light)
	}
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

// scopeEvent is an event of one meeting that reaches the loop.
type scopeEvent struct {
	name      string
	dropsRuns bool
	run       func(t *testing.T, s *twoSessions, id string)
}

var scopeEvents = []scopeEvent{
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
}

// TestASessionEventLeavesAnotherSessionsItems fails if an end, a session
// delete, a segment delete or an erased decision of one meeting changes what
// the loop holds of the other (sessionItems) beyond the words the event may
// hold, or leaves the meeting's own room words, saved conversation or runs.
// Each event is of the older meeting, A, and of the current one, B, with each
// saved conversation form: the drop of the meeting an event is about is the
// control that shows each check can see a change. After an event of A, B's
// answer, decided heard, is stored as heard.
//
// The loop keeps a word across another meeting's event only when it can
// prove the word is a later meeting's: the latest start it learned, not
// ended, tagged the word, the word's result entered after the loop learned
// that start, and that start's id sorts after the event's. So B's room final
// outlives A's event, and A's final goes at B's event. So does the final
// whose callback came late: it entered before the loop learned of B's start.
// Every end clears the saved conversation, and a delete or line delete of
// another meeting keeps it. What an older meeting's end keeps of it apart
// goes only to new conversations' seeds.
func TestASessionEventLeavesAnotherSessionsItems(t *testing.T) {
	runParallel(t)
	for _, event := range scopeEvents {
		for _, of := range []struct{ name, id, other string }{
			{"of the older meeting", meetingA, meetingB},
			{"of the current meeting", meetingB, meetingA},
		} {
			for _, form := range []string{savedOfBSeededByB, savedOfBSeededWithA, savedOfA} {
				t.Run(event.name+" "+of.name+" "+form, func(t *testing.T) {
					s := newTwoSessions(t, form)
					other := s.items(t, of.other)
					event.run(t, s, of.id)
					want := other
					if of.id == meetingB {
						want.recent = false
					}
					if event.name == "an end" {
						want.saved = "user=false reply=false"
					}
					if got := s.items(t, of.other); !sessionItemsEqual(got, want) {
						t.Errorf("%s of %s changed what the loop holds of %s: %+v, want %+v", event.name, of.id, of.other, got, want)
					}
					if loopHolds(s.r, "LATE-A") {
						t.Errorf("%s of %s left the final whose callback came late, which the loop cannot place", event.name, of.id)
					}
					if event.name == "an end" && of.id == meetingB {
						// B's row is decided as its conversation's close ends: read it at
						// the settle barrier, as a reader of a closed conversation does.
						eventually(t, "the ended meeting's conversation to settle", func() bool {
							s.r.l.mu.Lock()
							defer s.r.l.mu.Unlock()
							return s.ex[of.id].talk.settled
						})
					}
					got := s.items(t, of.id)
					if want := ownItems(event.name, of.id); !sessionItemsEqual(got, want) {
						t.Errorf("%s of %s left the loop holding of it %+v, want %+v", event.name, of.id, got, want)
					}
					if of.other != meetingB {
						return
					}
					s.conv[meetingB].send(TalkEvent{Kind: Delivered, Speech: 1, Fragments: []string{"answer-" + meetingB}, Outcome: OutcomeConfirmed})
					s.r.clock.Advance(loopSaidSettle) // the decision's write is queued as its burst settles
					if rows := s.items(t, meetingB).rows; !slices.Equal(rows, []string{"ANSWER-B "}) {
						t.Errorf("after %s of A, the current meeting's answer decided heard is stored as %q, want it heard", event.name, rows)
					}
				})
			}
		}
	}
}

func sessionItemsEqual(a, b sessionItems) bool {
	return a.runs == b.runs && a.linked == b.linked && a.heard == b.heard && a.recent == b.recent && a.saved == b.saved && slices.Equal(a.rows, b.rows) && a.notice == b.notice
}

// ownItems is what the loop holds of meeting id after one of its own events:
// every room word and the saved conversation go, and a delete or an erased
// decision drops the exchange's runs and heard span. A segment delete, or an
// end of the current meeting, leaves its answer's row unknown; an end lets go
// of the held reply; only a session delete or an end puts out the current
// meeting's light.
func ownItems(event, id string) sessionItems {
	current := id == meetingB
	items := sessionItems{saved: "user=false reply=false", rows: []string{"ANSWER-" + letter(id) + " " + storage.VoiceDeliveryPending}}
	light := current
	held := true
	switch event {
	case "an end":
		items.runs, items.linked, items.heard = 1, true, true
		held, light = false, false
		if current {
			items.rows = []string{"ANSWER-B " + storage.VoiceDeliveryUnknown}
		}
	case "a session delete":
		light = false
	case "a segment delete":
		items.rows = []string{"ANSWER-" + letter(id) + " " + storage.VoiceDeliveryUnknown}
	}
	items.notice = fmt.Sprintf("held=%v announced=true light=%v", held, light)
	return items
}

// TestAGapWordGoesAtEveryMeetingsEvent fails if a room final heard while no
// recorder session is settled outlives an end, a delete or a line delete of
// any meeting. Which meeting stores such a word is the session manager's to
// say, and the loop does not know it, so every such event drops it. The
// control finds it held before the event.
func TestAGapWordGoesAtEveryMeetingsEvent(t *testing.T) {
	runParallel(t)
	for _, event := range []struct {
		name string
		run  func(l *Loop)
	}{
		{"the older meeting's end", func(l *Loop) { l.SessionEnded(meetingA) }},
		{"the older meeting's delete", func(l *Loop) { l.SessionsDeleted([]string{meetingA}) }},
		{"the older meeting's line delete", func(l *Loop) { l.SegmentsDeleted(meetingA) }},
	} {
		t.Run(event.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.setSession("")
			r.hear("GAP-WORD the room talks between meetings.", true)
			r.startSession(meetingB)
			if !loopHolds(r, "GAP-WORD") {
				t.Fatal("control: the loop does not hold the room's word")
			}
			event.run(r.l)
			if loopHolds(r, "GAP-WORD") {
				t.Errorf("%s left a word heard while no meeting was settled among the words the loop holds", event.name)
			}
		})
	}
}

// TestAWordOfTheSaveWindowGoesWhenTheNextMeetingIsDeletedFirst fails if a
// delete or line delete of meeting B that reaches the loop before B's start
// hook leaves a word the loop tagged with A, the latest start it learned.
// Once A's recording closed, the session manager stores the words it handles
// in the next start, B, while its mark still names A, so the loop cannot
// tell such a word from A's own: an event of a meeting whose id sorts after
// the word's tag drops it, whether or not the loop learned of that start.
func TestAWordOfTheSaveWindowGoesWhenTheNextMeetingIsDeletedFirst(t *testing.T) {
	runParallel(t)
	for _, event := range []struct {
		name string
		run  func(l *Loop)
	}{
		{"its delete", func(l *Loop) { l.SessionsDeleted([]string{meetingB}) }},
		{"its line delete", func(l *Loop) { l.SegmentsDeleted(meetingB) }},
	} {
		t.Run(event.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.startSession(meetingA)
			r.clock.Advance(time.Millisecond)
			r.hear("WINDOW-WORD said while A's recording is saved.", true)
			r.setSession(meetingB) // B settles; its start hook has not reached the loop
			if !loopHolds(r, "WINDOW-WORD") {
				t.Fatal("control: the loop does not hold the word")
			}
			event.run(r.l)
			if loopHolds(r, "WINDOW-WORD") {
				t.Errorf("%s of the next meeting, before its start hook, left a word the session manager may have stored in it", event.name)
			}
		})
	}
}

// TestTheLatestStartIsFoundAcrossTheCountersWrap fails if, once the start
// counter wraps, the loop takes an older start for the latest one: the start
// hooks reach the loop as the counter's last value (A), its wrap to zero
// (B), and A's hook once more, late. A room final of B heard after that must
// then outlive A's end, as the words of the latest start do.
func TestTheLatestStartIsFoundAcrossTheCountersWrap(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.setSession(meetingA)
	r.l.SessionStarted(meetingA, math.MaxUint64)
	r.clock.Advance(time.Millisecond)
	r.setSession(meetingB)
	r.l.SessionStarted(meetingB, 0)
	r.l.SessionStarted(meetingA, math.MaxUint64)
	r.clock.Advance(time.Millisecond)
	r.hear("ROOM-B the launch is on Friday.", true)
	if !loopHolds(r, "ROOM-B") {
		t.Fatal("control: the loop does not hold B's room final")
	}
	r.l.SessionEnded(meetingA)
	if !loopHolds(r, "ROOM-B") {
		t.Error("A's end dropped B's room final: the loop took A, whose start hook came late, for the latest start")
	}
}

// TestAnEventNamingOnlyAMergeKeepsNoWord fails if an event that names a
// merged session and none of its sources keeps a word of a later meeting, or
// if a delete of a merge together with its sources, all older than that
// meeting, drops it. A merged session's id names no start and sorts nowhere,
// and the store tells the voice of a merge's sources in notices of their own,
// one at a time, so until they come the loop cannot tell whose words went.
func TestAnEventNamingOnlyAMergeKeepsNoWord(t *testing.T) {
	runParallel(t)
	const earlier = "20270101090000" // a meeting before A, merged with A
	merged := earlier + "-merged"
	for _, tc := range []struct {
		name string
		run  func(l *Loop)
		kept bool
	}{
		{"a line delete of the merge", func(l *Loop) { l.SegmentsDeleted(merged) }, false},
		{"a delete of the merge alone", func(l *Loop) { l.SessionsDeleted([]string{merged}) }, false},
		{"a delete of the merge and its older sources", func(l *Loop) { l.SessionsDeleted([]string{merged, earlier, meetingA}) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.startSession(meetingA)
			r.clock.Advance(time.Millisecond)
			r.startSession(meetingB)
			r.clock.Advance(time.Millisecond)
			r.hear("ROOM-B the launch is on Friday.", true)
			if !loopHolds(r, "ROOM-B") {
				t.Fatal("control: the loop does not hold B's room final")
			}
			tc.run(r.l)
			if got := loopHolds(r, "ROOM-B"); got != tc.kept {
				t.Errorf("after %s the loop holds B's room final: %v, want %v", tc.name, got, tc.kept)
			}
		})
	}
}

// TestAStartWhoseEndCameFirstKeepsNoWordAcrossAnOlderEnd fails if the loop
// keeps a word across an older meeting's end, or gives it to a later
// meeting's seed, when the start the word is tagged with had ended before
// its start hook reached the loop. The hooks run on their own goroutines, so
// B's end can reach the loop before B's start does; a word after both may be
// the next meeting's, which the loop has not learned of.
func TestAStartWhoseEndCameFirstKeepsNoWordAcrossAnOlderEnd(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.startSession(meetingA)
	r.clock.Advance(time.Millisecond)
	r.setSession(meetingB)
	r.mu.Lock()
	seqB := r.seq
	r.mu.Unlock()
	r.setSession("")
	r.l.SessionEnded(meetingB)
	r.l.SessionStarted(meetingB, seqB)
	r.clock.Advance(time.Millisecond)
	r.hear("AFTER-B words after B's end.", true)
	if !loopHolds(r, "AFTER-B") {
		t.Fatal("control: the loop does not hold the word")
	}
	r.l.SessionEnded(meetingA)
	if loopHolds(r, "AFTER-B") {
		t.Error("A's end kept a word tagged with B, whose end reached the loop before its start")
	}
	r.startSession(meetingC)
	r.clock.Advance(time.Millisecond)
	if seed := r.wake("what is next?").start.Seed; seedHas(seed, "AFTER-B") {
		t.Errorf("a conversation of C holds a word tagged with B, whose end reached the loop before its start: %+v", seed.Recent)
	}
}

// TestASavedTurnSavedAgainAfterTheOlderEndStaysForItsMeeting fails if a
// turn of B's saved conversation that A's end kept, and that B's talk then
// saves again, is not in B's seed once the loop learned of a later start,
// C. Saved again, the turn is in the saved conversation again, as any turn
// B's talk saves after A's end; only what an end cleared is kept apart. The
// turn saved again is the same one, the same instant written in another
// time zone (JoinSaved compares instants), or the earlier of two turns first
// saved out of order. The control finds it in B's seed before A's end.
func TestASavedTurnSavedAgainAfterTheOlderEndStaysForItsMeeting(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		first func(now time.Time) []SeedTurn
		again func(t *testing.T, first []SeedTurn) []SeedTurn
	}{
		{"the same turn", func(now time.Time) []SeedTurn {
			return []SeedTurn{{Role: "user", Text: "REPEATED-SAVED-TURN", At: now}}
		}, func(_ *testing.T, first []SeedTurn) []SeedTurn { return first }},
		{"the same instant in another time zone", func(now time.Time) []SeedTurn {
			return []SeedTurn{{Role: "user", Text: "REPEATED-SAVED-TURN", At: now}}
		}, func(t *testing.T, first []SeedTurn) []SeedTurn {
			again := first[0]
			again.At = again.At.In(time.FixedZone("an hour east", 3600))
			if again.At == first[0].At || !again.At.Equal(first[0].At) { //nolint:staticcheck // QF1009: an intentional cross-zone control: == compares the location too
				t.Fatal("control: the turn saved again is not the same instant written otherwise")
			}
			return []SeedTurn{again}
		}},
		{"the earlier of two turns saved out of order", func(now time.Time) []SeedTurn {
			return []SeedTurn{{Role: "user", Text: "LATER-SAVED-TURN", At: now}, {Role: "user", Text: "REPEATED-SAVED-TURN", At: now.Add(-time.Second)}}
		}, func(_ *testing.T, first []SeedTurn) []SeedTurn { return first[1:] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.startSession(meetingB)
			r.clock.Advance(time.Millisecond)
			c := r.wake("when is the launch?")
			c.toldAtOpen(t)
			first := tc.first(r.clock.Now())
			seedHolds := func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return seedHas(r.l.seedLocked(meetingB), "REPEATED-SAVED-TURN")
			}
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.saveLocked(tk, first)
			r.l.mu.Unlock()
			if !seedHolds() {
				t.Fatal("control: B's seed lacks its saved turn")
			}
			r.l.SessionEnded(meetingA)
			r.l.mu.Lock()
			r.l.saveLocked(tk, tc.again(t, first))
			r.l.mu.Unlock()
			r.startSession(meetingC)
			if !seedHolds() {
				t.Error("a turn saved again after A's end is not in B's seed once C's start is learned")
			}
		})
	}
}
