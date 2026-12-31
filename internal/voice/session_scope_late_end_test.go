package voice

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// replyWriteGate holds a delivered reply's write, so that another meeting's
// end can come while the delivery is under way.
type replyWriteGate struct {
	*storage.SQLiteStore
	adding  chan struct{}
	release chan struct{}
}

//nolint:gocritic // Recorder's AddVoiceItem method takes a value.
func (s *replyWriteGate) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Kind == "reply" {
		close(s.adding)
		<-s.release
	}
	return s.SQLiteStore.AddVoiceItem(item)
}

// TestAnotherSessionsEndDoesNotRefuseADeliveryUnderWay fails if an old
// meeting's end or delete, reaching the loop while it stores an agent's
// message for the current meeting, makes that delivery fail as though the
// current meeting had changed: an event of one meeting touches no other. The
// control is a delete of the current meeting at the same moment, which must
// refuse the announcement.
func TestAnotherSessionsEndDoesNotRefuseADeliveryUnderWay(t *testing.T) {
	for _, c := range []struct {
		name    string
		event   func(l *Loop)
		refused bool
	}{
		{"the old meeting's end", func(l *Loop) { l.SessionEnded("sess-1") }, false},
		{"the old meeting's delete", func(l *Loop) { l.SessionsDeleted([]string{"sess-1"}) }, false},
		{"control: the current meeting's delete", func(l *Loop) { l.SessionsDeleted([]string{"sess-2"}) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := &replyWriteGate{SQLiteStore: scopeStore(t, "sess-1", "sess-2"), adding: make(chan struct{}), release: make(chan struct{})}
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Recorder = store
				cfg.Red = func() bool { return true }
			})
			r.startSession("sess-2")
			done := make(chan error, 1)
			go func() {
				done <- r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()})
			}()
			select {
			case <-store.adding:
			case <-time.After(10 * time.Second):
				t.Fatal("the delivery never wrote its reply")
			}
			c.event(r.l)
			close(store.release)
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the delivery did not return")
			}
			if (err != nil) != c.refused {
				t.Fatalf("the delivery returned %v, want refused %v", err, c.refused)
			}
			item, found, readErr := store.VoiceReplyByEvent("evt-1")
			if readErr != nil || !found {
				t.Fatalf("read the reply: found %v, %v", found, readErr)
			}
			if announced := item.AnnouncedAt != nil; announced == c.refused {
				t.Errorf("the reply was announced %v, want %v", announced, !c.refused)
			}
		})
	}
}

// TestANewConversationGetsNoWordsOfAMeetingWhoseEndIsLate fails if the seed
// a conversation of the current meeting gets, before an old meeting's end
// reaches the loop, holds the old meeting's words. The control is the current
// meeting's own words, which it gets. A real open's seed is checked by
// TestAConversationOpenedBeforeItsStartSettledGetsItsOwnQuestion.
func TestANewConversationGetsNoWordsOfAMeetingWhoseEndIsLate(t *testing.T) {
	s := newTwoSessions(t)
	s.r.l.mu.Lock()
	seed := s.r.l.seedLocked("sess-2")
	s.r.l.mu.Unlock()
	has := func(prefix string) bool {
		return slices.ContainsFunc(seed.Recent, func(turn TurnText) bool { return strings.HasPrefix(turn.Text, prefix) })
	}
	if !has("ROOM-sess-2 ") {
		t.Fatalf("control: the seed of sess-2 lacks its own room words: %+v", seed.Recent)
	}
	if has("ROOM-sess-1 ") {
		t.Errorf("the seed of sess-2 holds the old meeting's words before its end came: %+v", seed.Recent)
	}
}

// TestAnOldMeetingsEndCutsNoSoundOfTheCurrentOne fails if an old meeting's
// end or delete, reaching the loop after the next meeting started, cuts the
// current meeting's sound along with the old meeting's own. Both sounds have
// begun and wait for the speaker to open, as with a slow device, so neither
// has played when the old meeting's event comes. The control ends both meetings, and the
// speaker then plays nothing.
func TestAnOldMeetingsEndCutsNoSoundOfTheCurrentOne(t *testing.T) {
	for _, event := range []string{"the old meeting's end", "the old meeting's delete", "control: both meetings' ends"} {
		t.Run(event, func(t *testing.T) {
			r, _, _ := heldRig(t)
			dev := &loudDevice{}
			opening, release := make(chan struct{}), make(chan struct{})
			var openingOnce, releaseOnce sync.Once
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				openingOnce.Do(func() { close(opening) })
				<-release
				return dev, 48000, nil
			}})
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(release) })
				_ = out.Close()
			})
			r.l.mu.Lock()
			r.l.cfg.Output = out
			r.l.playWhenLocked(AnswerChime(), func(monoclock.Stamp) {}, nil, "sess-1")
			r.l.mu.Unlock()
			waitFor(t, opening, "the old meeting's sound opening the speaker")
			r.startSession("sess-2")
			// The sound asks whether it may play its first frame once its
			// playback has begun.
			begun := make(chan struct{})
			var begunOnce sync.Once
			r.l.mu.Lock()
			r.l.playWhenLocked(AnswerChime(), func(monoclock.Stamp) {}, func() bool {
				begunOnce.Do(func() { close(begun) })
				return true
			}, "sess-2")
			r.l.mu.Unlock()
			waitFor(t, begun, "the current meeting's sound to begin")
			switch event {
			case "the old meeting's end":
				r.l.SessionEnded("sess-1")
			case "the old meeting's delete":
				r.l.SessionsDeleted([]string{"sess-1"})
			default:
				r.l.SessionEnded("sess-1")
				r.l.SessionEnded("sess-2")
			}
			releaseOnce.Do(func() { close(release) })
			eventually(t, "the sounds to finish", func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return len(r.l.sounds) == 0
			})
			played := dev.loudSamples() > 0
			if want := !strings.HasPrefix(event, "control"); played != want {
				t.Errorf("after %s the speaker played a sound: %v, want %v", event, played, want)
			}
		})
	}
}

// loudDevice tells whether a sound played: a cut sound leaves the speaker
// only silence.
type loudDevice struct {
	pacedDevice
	mu   sync.Mutex
	loud int
}

func (d *loudDevice) Write(frame []int16) error {
	n := 0
	for _, s := range frame {
		if s != 0 {
			n++
		}
	}
	d.mu.Lock()
	d.loud += n
	d.mu.Unlock()
	return d.pacedDevice.Write(frame)
}

func (d *loudDevice) loudSamples() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.loud
}

// TestADeleteBeforeItsStartReachesTheLoopDropsTheWordsHeardInIt fails if a
// meeting's words, heard by a conversation that opened before the meeting
// started, survive a delete of that meeting that comes after the start
// settled and before SessionStarted reaches the loop. The control is a
// delete of another meeting, which keeps them.
func TestADeleteBeforeItsStartReachesTheLoopDropsTheWordsHeardInIt(t *testing.T) {
	for _, event := range []string{"its words deleted", "it deleted", "control: another meeting deleted"} {
		t.Run(event, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.setSession("")
			c := r.wake("words heard before the start")
			c.toldAtOpen(t)
			r.l.mu.Lock()
			ex := r.l.ex
			if ex == nil || ex.bound {
				r.l.mu.Unlock()
				t.Fatalf("setup: want an open exchange with no session settled, got %+v", ex)
			}
			r.l.mu.Unlock()
			r.setSession("sess-2")
			switch event {
			case "its words deleted":
				r.l.SegmentsDeleted("sess-2")
			case "it deleted":
				r.l.SessionsDeleted([]string{"sess-2"})
			default:
				r.l.SessionsDeleted([]string{"sess-3"})
			}
			r.l.SessionStarted("sess-2", 2)
			r.l.mu.Lock()
			text, from, to := ex.heardText()
			deleted, noRows, sessionID := ex.deleted, ex.talk.noRows, ex.sessionID
			r.l.mu.Unlock()
			if sessionID != "sess-2" {
				t.Fatalf("setup: the exchange settled on %q, want sess-2", sessionID)
			}
			kept := strings.Contains(text, "words heard before the start") && !from.IsZero() && !to.IsZero()
			if strings.HasPrefix(event, "control") {
				if !kept || deleted || noRows {
					t.Errorf("another meeting's delete dropped this meeting's words: heard %q, deleted %v, noRows %v", text, deleted, noRows)
				}
				return
			}
			if kept || text != "" || !from.IsZero() || !to.IsZero() {
				t.Errorf("after %s the exchange still holds heard %q with span %v-%v", event, text, from, to)
			}
			if !noRows {
				t.Errorf("after %s the conversation may still record what it says", event)
			}
			if event == "it deleted" && !deleted {
				t.Errorf("after the meeting's delete the exchange is not marked deleted, so its rows can still be written")
			}
		})
	}
}

// TestAWordKeepsItsMeetingOnceTheStartRecordForgetsTheStart fails if a word
// heard before its meeting's start settled loses that meeting once the start
// record forgot the start: another meeting's end drops it, its own meeting's
// seed lacks it, or its own meeting's end keeps it. Words keep coming while
// meetings start, and the next meeting's word pins the earlier one. The
// control is the next meeting's word, which sess-2's end keeps.
func TestAWordKeepsItsMeetingOnceTheStartRecordForgetsTheStart(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	kept := func(prefix string) bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return slices.ContainsFunc(r.l.recent, func(turn recentTurn) bool { return strings.HasPrefix(turn.Text, prefix) })
	}
	r.setSession("")
	r.hear("BEFORE-START the room talks as the recording starts.", true)
	r.setSession("sess-2")
	r.setSession("sess-3")
	r.hear("NEXT-MEETING the room talks on.", true)
	r.mu.Lock()
	delete(r.starts, 2)
	r.mu.Unlock()
	r.l.SessionEnded("sess-1")
	if !kept("BEFORE-START") {
		t.Fatal("another meeting's end dropped the word said waiting for sess-2, after the start record forgot sess-2's start")
	}
	r.l.mu.Lock()
	seed := r.l.seedLocked("sess-2")
	r.l.mu.Unlock()
	if !seedHas(seed, "BEFORE-START") {
		t.Errorf("the seed of sess-2 lacks the word said waiting for its start: %+v", seed.Recent)
	}
	r.l.SessionEnded("sess-2")
	if !kept("NEXT-MEETING") {
		t.Fatal("control: the end of sess-2 dropped the next meeting's word")
	}
	if kept("BEFORE-START") {
		t.Error("the end of sess-2, after the start record forgot its start, kept the word said waiting for it")
	}
}

// TestACallWaitingForItsStartGetsNoneOfTheDeletedWords fails if a call the
// voice made before its meeting's start reached the loop runs with the words
// a delete of that meeting removed meanwhile. A session delete refuses the
// call, as it refuses one that comes after the delete; a segment delete
// leaves it no heard text. The control is a delete of another meeting, after
// which the call runs with the words.
func TestACallWaitingForItsStartGetsNoneOfTheDeletedWords(t *testing.T) {
	for _, event := range []string{"its words deleted", "it deleted", "control: another meeting deleted"} {
		t.Run(event, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.setSession("")
			c := r.wake("words heard before the start")
			c.toldAtOpen(t)
			c.call(t, "waiting", r.clock.Now())
			c.quietBarrier(t)
			r.l.mu.Lock()
			waiting := len(r.l.ex.waiting)
			r.l.mu.Unlock()
			if waiting != 1 {
				t.Fatalf("setup: %d calls wait for the session, want 1", waiting)
			}
			r.setSession("sess-2")
			switch event {
			case "its words deleted":
				r.l.SegmentsDeleted("sess-2")
			case "it deleted":
				r.l.SessionsDeleted([]string{"sess-2"})
			default:
				r.l.SessionsDeleted([]string{"sess-3"})
			}
			r.l.SessionStarted("sess-2", 2)
			eventually(t, "the waiting call to run or be refused", func() bool {
				return len(r.tools.runsNow()) > 0 || len(c.answersNow()) > 0
			})
			runs := r.tools.runsNow()
			heard := ""
			if len(runs) > 0 {
				heard = runs[0].Heard
			}
			withWords := strings.Contains(heard, "words heard before the start")
			switch event {
			case "its words deleted":
				if len(runs) != 1 || withWords {
					t.Errorf("after its words were deleted the waiting call ran %d times with heard %q, want once with none of them", len(runs), heard)
				}
			case "it deleted":
				if len(runs) != 0 {
					t.Errorf("after the meeting's delete the waiting call ran with heard %q, want it refused", heard)
				}
			default:
				if len(runs) != 1 || !withWords {
					t.Errorf("after another meeting's delete the waiting call ran %d times with heard %q, want once with the words", len(runs), heard)
				}
			}
		})
	}
}

// TestAWordWhoseStartTheRecordForgotGoesInNoSeed fails if a word heard
// before a start settled, never pinned to that start's meeting before the
// start record forgot it, goes in a later meeting's seed. Its meeting is one
// no event can name any more. The control is the same word with the start
// still known, which the meeting's end drops.
func TestAWordWhoseStartTheRecordForgotGoesInNoSeed(t *testing.T) {
	for _, forgotten := range []bool{true, false} {
		t.Run(fmt.Sprintf("forgotten_%v", forgotten), func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.setSession("")
			r.hear("BEFORE-START the room talks as the recording starts.", true)
			r.setSession("sess-2")
			r.setSession("sess-3")
			if forgotten {
				r.mu.Lock()
				delete(r.starts, 2)
				r.mu.Unlock()
			} else {
				r.l.SessionEnded("sess-2")
			}
			r.l.mu.Lock()
			seed := r.l.seedLocked("sess-3")
			r.l.mu.Unlock()
			if seedHas(seed, "BEFORE-START") {
				t.Errorf("the seed of sess-3 holds a word of an earlier meeting: %+v", seed.Recent)
			}
		})
	}
}

// TestAConversationOpenedBeforeItsStartSettledGetsItsOwnQuestion fails if a
// conversation whose wake came before its meeting's start settled, and whose
// open waited past that start for a closing conversation to save its turns,
// is seeded without its own question, or with the old meeting's words. The
// control is the start settling before the wake.
func TestAConversationOpenedBeforeItsStartSettledGetsItsOwnQuestion(t *testing.T) {
	for _, before := range []bool{false, true} {
		name := "start settles after the wake"
		if before {
			name = "control: start settles before the wake"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.hear("OLD-MEETING the budget is due.", true)
			old := r.wake("what is happening?")
			old.toldAtOpen(t)
			release := old.gate(func(g chan struct{}) { old.closeGate = g })
			t.Cleanup(release)
			r.quietPastWork()
			eventually(t, "the old exchange to end", func() bool { return !r.exchangeOpen() })
			r.setSession("")
			if before {
				r.startSession("sess-2")
			}
			r.hear("Wispr, NEW-QUESTION when is the launch?", true)
			if !before {
				r.startSession("sess-2")
			}
			release() // the old conversation saves its turns, and the new one opens
			current := r.waitOpen()
			current.toldAtOpen(t)
			seed := current.start.Seed
			if !seedHas(seed, "NEW-QUESTION") {
				t.Errorf("the new conversation's seed lacks its own question: %+v", seed.Recent)
			}
			if seedHas(seed, "OLD-MEETING") {
				t.Errorf("the new conversation's seed holds the old meeting's words: %+v", seed.Recent)
			}
		})
	}
}

// TestAWaitingCallTheVoiceWithdrewGetsNoAnswerWhenItsMeetingIsDeleted fails
// if a meeting's delete answers a call that waits for that meeting's start
// although the voice withdrew it: nothing answers a withdrawn call. The
// control is a call it did not withdraw, which the delete refuses.
func TestAWaitingCallTheVoiceWithdrewGetsNoAnswerWhenItsMeetingIsDeleted(t *testing.T) {
	for _, withdrawn := range []bool{true, false} {
		t.Run(fmt.Sprintf("withdrawn=%v", withdrawn), func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.setSession("")
			c := r.wake("a question before the start")
			c.toldAtOpen(t)
			c.call(t, "waiting", r.clock.Now())
			if withdrawn {
				c.send(TalkEvent{Kind: Cancelled, CallID: "waiting"})
			}
			c.quietBarrier(t)
			r.setSession("sess-2")
			r.l.SessionsDeleted([]string{"sess-2"})
			c.barrier(t)
			if withdrawn {
				never(t, "the withdrawn call was answered", 100*time.Millisecond, func() bool { return len(c.answersNow()) > 0 })
				return
			}
			eventually(t, "the delete to refuse the waiting call", func() bool { return len(c.answersNow()) > 0 })
			if a := c.answersNow(); len(a) != 1 || a[0].callID != "waiting" || a[0].result != Refusal(refusedDeleted) {
				t.Errorf("the delete answered %+v, want the waiting call refused as deleted", a)
			}
		})
	}
}

// TestAnExchangeOfAMeetingWhoseEndIsLateHearsNoneOfTheNextMeeting fails if an
// exchange of one meeting hears words said after the next meeting started,
// because the first meeting's end reached the loop late. The words would be
// stored as the first meeting's heard text. In "the next start came first" the
// next meeting's start reaches the loop before the old end; in "the end came
// before its own start" the old end reaches the loop before the old start
// does, and the next start never does; in "opened in its meeting" the
// exchange opened once the old meeting had settled; in "the words came before
// both hooks" the session manager settled the next meeting on its first words,
// which reach the loop before either hook does; in the two interim orders
// the next meeting's interim came while no meeting was current, before the
// final that settled it, and either that final or the start hook ends the old
// exchange. The control is the end in order.
func TestAnExchangeOfAMeetingWhoseEndIsLateHearsNoneOfTheNextMeeting(t *testing.T) {
	for _, keeps := range []bool{true, false} {
		for _, order := range []string{"the next start came first", "the end came before its own start", "opened in its meeting", "the words came before both hooks", "an interim of the next meeting came before its first final", "an interim of the next meeting came before its start hook", "control: the end in order"} {
			t.Run(fmt.Sprintf("kept=%v/%s", keeps, order), func(t *testing.T) {
				lateEndExchange(t, keeps, order)
			})
		}
	}
}

// lateEndExchange runs one case of
// TestAnExchangeOfAMeetingWhoseEndIsLateHearsNoneOfTheNextMeeting: a kept
// conversation closes at its meeting's end, which ends its exchange too, so
// only a conversation that is not kept shows an end that missed the exchange.
func lateEndExchange(t *testing.T, keeps bool, order string) {
	r := newLoopRig(t, keeps, nil)
	if order == "opened in its meeting" {
		r.startSession("sess-1")
	} else {
		r.setSession("")
	}
	c := r.wake("Wispr, OLD-MEETING question")
	if keeps {
		c.toldAtOpen(t)
	}
	eventually(t, "the conversation to open", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return r.l.ex != nil && r.l.ex.talk != nil && r.l.ex.talk.conv != nil
	})
	r.l.mu.Lock()
	ex := r.l.ex
	oldTo := ex.heardTo
	r.l.mu.Unlock()
	switch order {
	case "the next start came first":
		r.startSession("sess-1")
		r.startSession("sess-2")
	case "the end came before its own start":
		r.setSession("sess-1")
		r.l.SessionEnded("sess-1")
		r.setSession("sess-2")
	case "opened in its meeting":
		r.startSession("sess-2")
	case "the words came before both hooks":
		r.startSession("sess-1")
		r.setSession("sess-2")
	case "an interim of the next meeting came before its first final":
		r.startSession("sess-1")
		r.setSession("")
		r.clock.Advance(time.Second)
		r.hear("NEXT-MEETING words", false)
		r.setSession("sess-2")
	case "an interim of the next meeting came before its start hook":
		r.startSession("sess-1")
		r.setSession("")
		r.clock.Advance(time.Second)
		r.hear("NEXT-MEETING words", false)
		r.startSession("sess-2")
	default:
		r.startSession("sess-1")
		r.l.SessionEnded("sess-1")
		r.startSession("sess-2")
	}
	r.hear("NEXT-MEETING words", true)
	r.l.SessionEnded("sess-1")
	r.l.mu.Lock()
	ended := ex.ended
	r.l.mu.Unlock()
	if !ended {
		t.Fatal("the old meeting's exchange is still open after its end")
	}
	var heard []storage.VoiceItem
	eventually(t, "the old meeting's exchange to store what it heard", func() bool {
		heard = r.rec.rows("heard")
		return len(heard) > 0
	})
	if len(heard) != 1 || heard[0].SessionID != "sess-1" || !strings.Contains(heard[0].Text, "OLD-MEETING") || strings.Contains(heard[0].Text, "NEXT-MEETING") {
		t.Errorf("the old meeting's exchange stored heard rows %+v, want one of sess-1 with its own question and none of the next meeting's words", heard)
	}
	if len(heard) == 1 && (heard[0].HeardTo == nil || !heard[0].HeardTo.Equal(oldTo)) {
		t.Errorf("the old meeting's heard row ends at %v, want %v, where its own words end", heard[0].HeardTo, oldTo)
	}
}

// quietBarrier waits until the loop has read every earlier event of c, as
// barrier does, with an event that binds no exchange: a barrier's own event
// binds the exchange as the loop reads it, which can come after the test's
// next start has settled.
func (c *fakeTalk) quietBarrier(t *testing.T) {
	t.Helper()
	if !c.deliver(TalkEvent{Kind: MidAnswerGap}) {
		t.Fatal("the loop did not read the conversation's events")
	}
}

// TestAStartAfterTheCounterWrapsStillComesAfter fails if the loop orders
// start counts by plain comparison: across the counter's wrap the next start
// would read as older than the exchange, and an older one as newer.
func TestAStartAfterTheCounterWrapsStillComesAfter(t *testing.T) {
	for _, c := range []struct {
		a, b uint64
		want bool
	}{
		{0, math.MaxUint64, true},
		{math.MaxUint64, 0, false},
		{2, 1, true},
		{1, 1, false},
		{1, 2, false},
	} {
		if got := startsAfter(c.a, c.b); got != c.want {
			t.Errorf("startsAfter(%d, %d) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
