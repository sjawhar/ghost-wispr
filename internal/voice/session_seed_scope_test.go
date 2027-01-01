package voice

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// newSeed closes B's kept conversation, which saves no turn of its own, and
// opens a new conversation of B with a wake: the seed a new conversation of
// the current meeting gets.
func (s *twoSessions) newSeed(t *testing.T) Seed {
	t.Helper()
	c := s.conv[meetingB]
	s.r.l.mu.Lock()
	tk := s.ex[meetingB].talk
	s.r.l.mu.Unlock()
	c.send(TalkEvent{Kind: Closed, Err: errors.New("session expired")})
	c.endEvents()
	eventually(t, "B's kept conversation to go", func() bool {
		s.r.l.mu.Lock()
		defer s.r.l.mu.Unlock()
		return !slices.Contains(s.r.l.talks, tk)
	})
	return s.r.wake("what comes next?").start.Seed
}

// seedRecentHas reports whether s holds text in its recent words.
func seedRecentHas(s Seed, text string) bool {
	return slices.ContainsFunc(s.Recent, func(x TurnText) bool { return strings.Contains(x.Text, text) })
}

// seedTurnsOf is which of id's saved turns, its user turn and its reply, s
// holds.
func seedTurnsOf(s Seed, id string) string {
	var user, reply bool
	for _, turn := range s.Turns {
		user = user || strings.HasPrefix(turn.Text, "SAVED-"+letter(id)+"-USER ")
		reply = reply || strings.HasPrefix(turn.Text, "SAVED-"+letter(id)+"-REPLY ")
	}
	return fmt.Sprintf("user=%v reply=%v", user, reply)
}

// TestAnOlderMeetingsEventLeavesTheCurrentMeetingsWordsInItsSeed fails if,
// after an end, a delete, a line delete or an erased decision of the older
// meeting A, a new conversation of the current meeting B lacks B's room
// final or the turns of B's saved conversation the loop kept, or holds A's
// words or the final whose callback came late. A new conversation's seed is
// where the loop gives the voice what it holds of a meeting: each form of
// the saved conversation is as TestASessionEventLeavesAnotherSessionsItems
// has it.
func TestAnOlderMeetingsEventLeavesTheCurrentMeetingsWordsInItsSeed(t *testing.T) {
	runParallel(t)
	for _, event := range scopeEvents {
		for _, form := range []string{savedOfBSeededByB, savedOfBSeededWithA, savedOfA} {
			t.Run(event.name+" "+form, func(t *testing.T) {
				s := newTwoSessions(t, form)
				event.run(t, s, meetingA)
				seed := s.newSeed(t)
				if !seedRecentHas(seed, "ROOM-B ") {
					t.Errorf("after %s of A, a new conversation of B lacks B's room final: %+v", event.name, seed.Recent)
				}
				for _, gone := range []string{"ROOM-A ", "LATE-A "} {
					if seedRecentHas(seed, gone) {
						t.Errorf("after %s of A, a new conversation of B holds %q: %+v", event.name, gone, seed.Recent)
					}
				}
				want := "user=false reply=false"
				switch {
				case form == savedOfA:
				case form == savedOfBSeededWithA && event.name == "an end":
					want = "user=true reply=false"
				default:
					want = "user=true reply=true"
				}
				if got := seedTurnsOf(seed, meetingB); got != want {
					t.Errorf("after %s of A, a new conversation of B holds B's saved turns %s, want %s", event.name, got, want)
				}
				if got := seedTurnsOf(seed, meetingA); got != "user=false reply=false" {
					t.Errorf("after %s of A, a new conversation of B holds A's saved turns %s", event.name, got)
				}
			})
		}
	}
}

// endExchange runs the clock past the wait that ends an exchange nothing
// followed and waits for the current exchange to end, so the next wake
// opens a conversation rather than joining that exchange. A voice that keeps
// its session keeps the exchange's conversation, muted.
func endExchange(t *testing.T, r *loopRig) {
	t.Helper()
	r.l.mu.Lock()
	ex := r.l.ex
	r.l.mu.Unlock()
	if ex == nil {
		t.Fatal("control: no exchange is open")
	}
	r.quiet()
	eventually(t, "the exchange to end", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return ex.ended && r.l.ex == nil
	})
}

// keptOfB has the loop keep, across A's end, B's room final and the user
// turn of B's saved conversation. A's conversation's close waits on the
// returned release, so a conversation that opens meanwhile reads its seed
// only once the caller releases it, or loopSaveWait passed.
func keptOfB(t *testing.T) (r *loopRig, release func()) {
	t.Helper()
	r = newLoopRig(t, true, nil)
	r.startSession(meetingA)
	r.clock.Advance(time.Millisecond)
	r.hear("ROOM-A the budget is due.", true)
	old := r.wake("what is happening?")
	r.l.mu.Lock()
	oldTalk := r.l.ex.talk
	r.l.mu.Unlock()
	release = old.gate(func(g chan struct{}) { old.closeGate = g })
	t.Cleanup(release)
	endExchange(t, r)
	r.startSession(meetingB)
	r.clock.Advance(time.Millisecond)
	r.hear("ROOM-B the launch is on Friday.", true)
	c := r.wake("when is the launch?")
	// B's wake closes A's conversation, whose close waits on the gate.
	eventually(t, "A's conversation to close", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return oldTalk.closing
	})
	c.setSaved(turn("user", "SAVED-B-USER an earlier question."))
	r.quiet()
	c.send(TalkEvent{Kind: Closed, Err: errors.New("session expired")})
	c.endEvents()
	eventually(t, "the talk of B saved", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return r.l.savedFor == meetingB && len(r.l.saved) == 1
	})
	r.l.SessionEnded(meetingA)
	return r, release
}

// TestKeptWordsReachOnlyALaterConversationOfTheirMeeting fails if B's room
// final or saved turn, which the loop kept across A's end, reaches the seed
// of a conversation of the next start, C, or the seed of a conversation of
// B read after the loop learned of C's start: the session manager stores
// what it handles after C settled in C, and the loop cannot tell which of
// B's kept words came after that. The control of the late read finds in that
// seed a word the loop heard after C's start hook, so the seed was read after
// it.
func TestKeptWordsReachOnlyALaterConversationOfTheirMeeting(t *testing.T) {
	runParallel(t)
	t.Run("a conversation of C", func(t *testing.T) {
		r, release := keptOfB(t)
		release()
		r.startSession(meetingC)
		r.clock.Advance(time.Millisecond)
		seed := r.wake("what is next?").start.Seed
		if seedRecentHas(seed, "ROOM-B ") || seedTurnsOf(seed, meetingB) != "user=false reply=false" {
			t.Errorf("a new conversation of C holds B's kept words: %+v", seed)
		}
	})
	t.Run("a conversation of B read after C's start", func(t *testing.T) {
		r, release := keptOfB(t)
		r.clock.Advance(time.Millisecond)
		r.hear("Wispr, and who presents?", true) // its open waits on A's closing conversation
		r.startSession(meetingC)
		r.clock.Advance(time.Millisecond)
		r.hear("AFTER-C the room after C's start.", true)
		release()
		seed := r.waitOpen().start.Seed
		if !seedRecentHas(seed, "AFTER-C ") {
			t.Fatalf("control: the seed lacks a word heard after C's start hook, so it was read before it: %+v", seed.Recent)
		}
		if seedRecentHas(seed, "ROOM-B ") || seedTurnsOf(seed, meetingB) != "user=false reply=false" {
			t.Errorf("a conversation of B whose seed was read after C's start hook holds B's kept words: %+v", seed)
		}
	})
}

// TestAWordThatCameAfterTheWakeIsNotInItsConversationsSeed fails if a room
// final that reached the loop after B's wake, with C settled and C's start
// hook not yet at the loop, is in the seed of that wake's conversation after
// A's end kept it. The wake's mark named B, so C settled after the wake, and
// such a final may be one the session manager stored in C. The control finds
// A's room final absent from the seed: it was read after A's end.
func TestAWordThatCameAfterTheWakeIsNotInItsConversationsSeed(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.startSession(meetingA)
	r.clock.Advance(time.Millisecond)
	r.hear("ROOM-A the budget is due.", true)
	old := r.wake("what is happening?")
	r.l.mu.Lock()
	oldTalk := r.l.ex.talk
	r.l.mu.Unlock()
	release := old.gate(func(g chan struct{}) { old.closeGate = g })
	t.Cleanup(release)
	endExchange(t, r)
	r.startSession(meetingB)
	r.clock.Advance(time.Millisecond)
	r.hear("Wispr, and who presents?", true) // it closes A's conversation, and its open waits for it
	eventually(t, "A's conversation to close", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return oldTalk.closing
	})
	r.setSession(meetingC) // C settles; its start hook has not reached the loop
	r.clock.Advance(time.Millisecond)
	r.hear("AFTER-WAKE words C's recording holds.", true)
	r.l.SessionEnded(meetingA)
	release()
	seed := r.waitOpen().start.Seed
	if seedRecentHas(seed, "ROOM-A ") {
		t.Fatalf("control: the seed holds A's room final, so it was read before A's end: %+v", seed.Recent)
	}
	if seedRecentHas(seed, "AFTER-WAKE ") {
		t.Errorf("the seed of B's conversation holds a final that reached the loop after its wake: %+v", seed.Recent)
	}
}

// meetingBetween is a meeting that started after A and before B.
const meetingBetween = "20270101103000"

// saveTurns has c, a conversation of the current meeting, close and save
// turns; want is how many turns the saved conversation then holds, apart
// from the turns an older meeting's end kept.
func saveTurns(t *testing.T, r *loopRig, c *fakeTalk, want int, turns ...SeedTurn) {
	t.Helper()
	c.setSaved(turns...)
	r.quiet()
	c.send(TalkEvent{Kind: Closed, Err: errors.New("session expired")})
	c.endEvents()
	eventually(t, "the conversation's turns saved", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return r.l.savedFor == meetingB && len(r.l.saved) == want
	})
}

// seedOfNext opens a conversation of the current meeting with a wake, and
// closes it again saving nothing; it returns that conversation's seed.
func seedOfNext(t *testing.T, r *loopRig, question string) Seed {
	t.Helper()
	c := r.wake(question)
	seed := c.start.Seed
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()
	r.quiet()
	c.send(TalkEvent{Kind: Closed, Err: errors.New("session expired")})
	c.endEvents()
	eventually(t, "the conversation to go", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return !slices.Contains(r.l.talks, tk)
	})
	return seed
}

// hearsLate has the loop hear late, a final that entered before it learned of
// B's start, in the open exchange, and checks that the exchange heard it.
func hearsLate(t *testing.T, r *loopRig, late *Transcript) {
	t.Helper()
	r.l.OnTranscript(late)
	r.l.mu.Lock()
	heard, _, _ := r.l.ex.heardText()
	r.l.mu.Unlock()
	if !strings.Contains(heard, "LATE-A") {
		t.Fatalf("control: B's exchange did not hear the late final: %q", heard)
	}
}

// TestASavedConversationThatHeardALateFinalKeepsNoTurnAtTheOlderEnd fails
// if a new conversation of B gets, after A's end, a turn B's saved
// conversation got from a talk that heard a result that entered before the
// loop learned of B's start: that result may be A's, and any turn of the
// talk may repeat it. This order runs the loop's interface harder than the
// session manager's callbacks are known to: a later result overtakes the
// late one. The control finds both turns saved before A's end.
func TestASavedConversationThatHeardALateFinalKeepsNoTurnAtTheOlderEnd(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.startSession(meetingA)
	r.clock.Advance(time.Millisecond)
	late := r.result("LATE-A the last words before the stop.", true)
	r.clock.Advance(time.Millisecond)
	r.startSession(meetingB)
	r.clock.Advance(time.Millisecond)
	c := r.wake("when is the launch?")
	hearsLate(t, r, late)
	saveTurns(t, r, c, 2, turn("user", "SAVED-B-USER an earlier question."), turn("assistant", "SAVED-B-REPLY an earlier answer."))
	r.l.SessionEnded(meetingA)
	if got := seedTurnsOf(seedOfNext(t, r, "what comes next?"), meetingB); got != "user=false reply=false" {
		t.Errorf("after A's end a new conversation of B holds turns of a talk that heard A's late final: %s", got)
	}
}

// TestKeptAndNewSavedTurnsKeepTheirOrderAndTheirProof fails if a turn of B
// that A's end kept and a later unproven turn of B with an earlier time are
// not both in a new conversation of B, in the order they were said, or if
// the end of another older meeting then keeps the unproven turn or drops
// the proven one. The saved conversation orders its turns by time, so a kept
// turn is not known by its place in it.
func TestKeptAndNewSavedTurnsKeepTheirOrderAndTheirProof(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.startSession(meetingA)
	r.clock.Advance(time.Millisecond)
	late := r.result("LATE-A the last words before the stop.", true)
	r.clock.Advance(time.Millisecond)
	r.startSession(meetingB)
	r.clock.Advance(time.Millisecond)
	at := r.clock.Now()
	proven := SeedTurn{Role: "user", Text: "PROVEN-TURN of B.", At: at.Add(10 * time.Second)}
	unproven := SeedTurn{Role: "user", Text: "UNPROVEN-TURN of B.", At: at.Add(5 * time.Second)}
	saveTurns(t, r, r.wake("when is the launch?"), 1, proven)
	r.l.SessionEnded(meetingA)
	c := r.wake("and who presents?")
	hearsLate(t, r, late)
	saveTurns(t, r, c, 1, unproven)
	order := func(seed Seed) []string {
		var texts []string
		for _, turn := range seed.Turns {
			if turn.Text == proven.Text || turn.Text == unproven.Text {
				texts = append(texts, turn.Text)
			}
		}
		return texts
	}
	if got, want := order(seedOfNext(t, r, "what comes next?")), []string{unproven.Text, proven.Text}; !slices.Equal(got, want) {
		t.Errorf("a new conversation of B holds its saved turns %q, want %q, in the order they were said", got, want)
	}
	r.l.SessionEnded(meetingBetween)
	if got, want := order(seedOfNext(t, r, "and then?")), []string{proven.Text}; !slices.Equal(got, want) {
		t.Errorf("after another older meeting's end a new conversation of B holds its saved turns %q, want only the proven one %q", got, want)
	}
}

// TestAnEventNamingOnlyAMergeLeavesNoKeptWordInASeed fails if, after an
// event that names a merged session and none of its sources, a conversation
// of B gets a room final or a saved turn of B that the loop held: the store
// tells the voice of the merge's sources only in later notices. One form
// reads the seed of a new conversation after the words and turn were kept
// across A's end. The other is a conversation woken before the event whose
// open waits on A's closing conversation, so it reads its seed between the
// merge's notice and its sources'; its control, with no event, finds B's
// final in that seed.
func TestAnEventNamingOnlyAMergeLeavesNoKeptWordInASeed(t *testing.T) {
	runParallel(t)
	merged := meetingA + "-merged"
	t.Run("kept across A's end", func(t *testing.T) {
		r, release := keptOfB(t)
		release()
		r.l.SegmentsDeleted(merged)
		seed := r.wake("what comes next?").start.Seed
		if seedRecentHas(seed, "ROOM-B ") || seedTurnsOf(seed, meetingB) != "user=false reply=false" {
			t.Errorf("after a line delete of a merge a new conversation of B holds B's words or saved turns: %+v", seed)
		}
	})
	for _, event := range []string{"a line delete of the merge", "control: no event"} {
		t.Run("an open that waited/"+event, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.startSession(meetingA)
			r.clock.Advance(time.Millisecond)
			old := r.wake("what is happening?")
			r.l.mu.Lock()
			oldTalk := r.l.ex.talk
			r.l.mu.Unlock()
			release := old.gate(func(g chan struct{}) { old.closeGate = g })
			t.Cleanup(release)
			endExchange(t, r)
			r.startSession(meetingB)
			r.clock.Advance(time.Millisecond)
			r.hear("ROOM-B the launch is on Friday.", true)
			r.clock.Advance(time.Millisecond)        // the final comes before the wake, so a seed may hold it
			r.hear("Wispr, and who presents?", true) // it closes A's conversation, and its open waits for it
			eventually(t, "A's conversation to close", func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return oldTalk.closing
			})
			if event != "control: no event" {
				r.l.SegmentsDeleted(merged)
			}
			select {
			case c := <-r.voice.opened:
				t.Fatalf("control: B's conversation opened before A's closing conversation let it: %+v", c.start.Seed)
			default:
			}
			release()
			seed := r.waitOpen().start.Seed
			if got, want := seedRecentHas(seed, "ROOM-B "), event == "control: no event"; got != want {
				t.Errorf("after %s the seed of B's waiting conversation holds B's room final: %v, want %v: %+v", event, got, want, seed.Recent)
			}
		})
	}
}

// TestATurnSavedAroundAnEventNamingOnlyAMergeIsNotKeptAtAnOlderEnd fails if
// a new conversation of B, after A's late end, gets a turn of B's saved
// conversation that was saved before an event naming only a merge, or that a
// talk open at that event saved after it with words it heard before it. The
// merge's event may have deleted what those turns hold, and its sources'
// notices may still be on their way, so the turns lose their proof and A's
// end keeps none of them. A delete of B itself closes B's talks unsaved, so
// only a notice that names no meeting the loop can place leaves such a talk
// open.
func TestATurnSavedAroundAnEventNamingOnlyAMergeIsNotKeptAtAnOlderEnd(t *testing.T) {
	runParallel(t)
	merged := meetingA + "-merged"
	t.Run("saved before the event", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		r.startSession(meetingA)
		r.clock.Advance(time.Millisecond)
		r.startSession(meetingB)
		r.clock.Advance(time.Millisecond)
		r.hear("ROOM-B the launch is on Friday.", true)
		saveTurns(t, r, r.wake("when is the launch?"), 2, turn("user", "SAVED-B-USER an earlier question."), turn("assistant", "SAVED-B-REPLY an earlier answer."))
		r.l.SegmentsDeleted(merged)
		r.l.SessionEnded(meetingA)
		if got := seedTurnsOf(seedOfNext(t, r, "what comes next?"), meetingB); got != "user=false reply=false" {
			t.Errorf("after a line delete of a merge and A's end a new conversation of B holds B's saved turns %s", got)
		}
	})
	t.Run("saved after the event by a talk open at it", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		r.startSession(meetingA)
		r.clock.Advance(time.Millisecond)
		r.startSession(meetingB)
		r.clock.Advance(time.Millisecond)
		c := r.wake("when is the launch?")
		r.hear("X-WORD the budget moved to March.", true)
		r.l.SegmentsDeleted(merged)
		saveTurns(t, r, c, 1, turn("user", "SAVED-B-USER X-WORD the budget moved to March."))
		r.l.SessionEnded(meetingA)
		if seed := seedOfNext(t, r, "what comes next?"); seedHas(seed, "X-WORD") {
			t.Errorf("after a line delete of a merge and A's end a new conversation of B holds a turn with a word its talk heard before the delete: %+v", seed.Turns)
		}
	})
}

// seedReadGate holds the first record read of a conversation's open until
// released, so an event reaches the loop after the open built the seed and
// before the voice opens with it.
type seedReadGate struct {
	Recorder
	read, release chan struct{}
	once          sync.Once
}

func (g *seedReadGate) VoiceItems(id string) ([]storage.VoiceItem, error) {
	g.once.Do(func() { close(g.read); <-g.release })
	return g.Recorder.VoiceItems(id)
}

// TestAKeptItemDeletedWhileItsConversationOpensIsNotInItsSeed fails if B's
// room final or saved turn, which the loop kept across A's late end, is in
// the seed the voice opens B's next conversation with when an event naming
// only a merge reached the loop while that open read the record. The open
// took the kept items into the seed before the event, which may have deleted
// them. The control, with no event, finds each in the seed.
func TestAKeptItemDeletedWhileItsConversationOpensIsNotInItsSeed(t *testing.T) {
	runParallel(t)
	for _, form := range []string{"a kept room final", "a kept saved turn"} {
		for _, event := range []string{"a line delete of the merge", "control: no event"} {
			t.Run(form+"/"+event, func(t *testing.T) {
				r := newLoopRig(t, true, nil)
				r.startSession(meetingA)
				r.clock.Advance(time.Millisecond)
				r.startSession(meetingB)
				r.clock.Advance(time.Millisecond)
				if form == "a kept room final" {
					r.hear("ROOM-B the launch is on Friday.", true)
				} else {
					saveTurns(t, r, r.wake("when is the launch?"), 2, turn("user", "SAVED-B-USER an earlier question."), turn("assistant", "SAVED-B-REPLY an earlier answer."))
				}
				r.l.SessionEnded(meetingA)
				r.clock.Advance(time.Millisecond)
				g := &seedReadGate{Recorder: r.rec, read: make(chan struct{}), release: make(chan struct{})}
				release := sync.OnceFunc(func() { close(g.release) })
				t.Cleanup(release)
				r.l.mu.Lock()
				r.l.cfg.Recorder = g
				r.l.mu.Unlock()
				r.hear("Wispr, what comes next?", true)
				waitFor(t, g.read, "the open's record read")
				select {
				case c := <-r.voice.opened:
					t.Fatalf("setup: the voice opened before the open's record read returned: %+v", c.start.Seed)
				default:
				}
				if event != "control: no event" {
					r.l.SegmentsDeleted(meetingA + "-merged")
				}
				release()
				seed := r.waitOpen().start.Seed
				want := event == "control: no event"
				if form == "a kept room final" {
					if got := seedRecentHas(seed, "ROOM-B "); got != want {
						t.Errorf("after %s during the open's record read the seed of B's conversation holds B's kept room final: %v, want %v: %+v", event, got, want, seed.Recent)
					}
				} else if got, wantTurns := seedTurnsOf(seed, meetingB), fmt.Sprintf("user=%v reply=%v", want, want); got != wantTurns {
					t.Errorf("after %s during the open's record read the seed of B's conversation holds B's kept saved turns %s, want %s: %+v", event, got, wantTurns, seed.Turns)
				}
			})
		}
	}
}

// mergedLineDeleteNotices is the notices a line delete in a merged session
// sends the voice, in the store's order: the merged session first, then the
// source that held the line.
func mergedLineDeleteNotices(source string) []string {
	return []string{meetingA + "-merged", source}
}

// openSettleWait bounds how long TestAMergedLineDeleteClosesTheOpeningConversationOfItsSource
// waits for B's conversation to close or its open to end: the loop does
// either at the notices, on its own goroutines, in far less.
const openSettleWait = 5 * time.Second

// TestAMergedLineDeleteClosesTheOpeningConversationOfItsSource fails if B's
// next conversation, opening with B's room final that the loop kept across
// A's late end, stays open after a line delete in a merged session reaches
// the loop as the store sends it: a notice for the merged session, then one
// for the source, B, or if B's talk is not closed with the erased refusal.
// B's own notice closes B's talk and cancels its open, whether the notices
// land while the open reads the record or while the voice opens the
// conversation with the seed the loop fixed. Each form checks the state
// after both notices; neither covers the interval between them, in which a
// conversation already opening may hold the kept word until B's notice.
func TestAMergedLineDeleteClosesTheOpeningConversationOfItsSource(t *testing.T) {
	runParallel(t)
	for _, when := range []string{"during the open's record read", "during the voice's open"} {
		t.Run(when, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.startSession(meetingA)
			r.clock.Advance(time.Millisecond)
			r.startSession(meetingB)
			r.clock.Advance(time.Millisecond)
			r.hear("ROOM-B the launch is on Friday.", true)
			r.l.SessionEnded(meetingA)
			r.clock.Advance(time.Millisecond)
			notices := func() {
				r.l.mu.Lock()
				talks := slices.Clone(r.l.talks)
				r.l.mu.Unlock()
				if len(talks) != 1 {
					t.Fatalf("setup: the loop holds %d conversations before the notices, want B's opening one", len(talks))
				}
				for _, id := range mergedLineDeleteNotices(meetingB) {
					r.l.SegmentsDeleted(id)
				}
				r.l.mu.Lock()
				refusal := talks[0].refusal
				r.l.mu.Unlock()
				if refusal != refusedErased {
					t.Errorf("after the merged line delete's notices %s B's opening conversation was closed with the refusal %q, want %q", when, refusal, refusedErased)
				}
			}
			if when == "during the open's record read" {
				g := &seedReadGate{Recorder: r.rec, read: make(chan struct{}), release: make(chan struct{})}
				release := sync.OnceFunc(func() { close(g.release) })
				t.Cleanup(release)
				r.l.mu.Lock()
				r.l.cfg.Recorder = g
				r.l.mu.Unlock()
				r.hear("Wispr, what comes next?", true)
				waitFor(t, g.read, "the open's record read")
				notices()
				release()
			} else {
				gate := make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				t.Cleanup(release)
				r.voice.mu.Lock()
				r.voice.openGate = gate
				r.voice.mu.Unlock()
				calls := r.voice.calls()
				r.hear("Wispr, what comes next?", true)
				eventually(t, "the voice's open of B's conversation", func() bool { return r.voice.calls() > calls })
				notices()
				select {
				case end := <-r.voice.openEnded:
					if end.err == nil {
						t.Error("after the merged line delete's notices the voice's open of B's conversation ended without an error, so the conversation is kept")
					}
				case <-time.After(openSettleWait):
					release()
					c := r.waitOpen()
					t.Fatalf("after the merged line delete's notices the voice's open of B's conversation went on; it opened a conversation whose seed holds B's kept room final: %v", seedRecentHas(c.start.Seed, "ROOM-B "))
				}
				release()
			}
			var c *fakeTalk
			talks := 0
			for deadline := time.Now().Add(openSettleWait); ; time.Sleep(time.Millisecond) {
				if c == nil {
					select {
					case c = <-r.voice.opened:
					default:
					}
				}
				r.l.mu.Lock()
				talks = len(r.l.talks)
				r.l.mu.Unlock()
				if c != nil && c.isClosed() || c == nil && talks == 0 || time.Now().After(deadline) {
					break
				}
			}
			if c != nil && !c.isClosed() {
				t.Errorf("after the merged line delete's notices %s B's conversation stays open, its seed holding B's kept room final: %v", when, seedRecentHas(c.start.Seed, "ROOM-B "))
			}
			if c == nil && talks != 0 {
				t.Errorf("after the merged line delete's notices %s the loop still holds %d conversations, none opened", when, talks)
			}
		})
	}
}
