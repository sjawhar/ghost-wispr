package phone

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The tests of round 7, lane B, of sjawhar/ghost-wispr #361 (INFRA-10431):
// a drop or a cancel Sami heard is said again after a disconnect; the
// confirmed words of a reply that continues another are in the echo record;
// a withdrawal is done only once it was delivered; shutdown waits for the
// outcome note of a send its timer started. Their helpers start with r7.

// r7Functions is the functions of Dispatch h in post mode mode, whose
// queued writes wait wait, with the outcome lines outcomes, keeping the
// notes Sami has not heard in the file notes.
func r7Functions(t *testing.T, h http.Handler, mode PostMode, wait time.Duration, outcomes *Outcomes, notes string) *Functions {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: wait, Mode: mode,
		Outcomes: outcomes, NotesPath: notes, Logf: t.Logf})
	t.Cleanup(f.Close)
	return f
}

// r7File is the notes the notes file at path keeps.
func r7File(t *testing.T, path string) []Note {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var notes []Note
	if err := json.Unmarshal(data, &notes); err != nil {
		t.Fatalf("the notes file %s: %v", path, err)
	}
	return notes
}

// r7Kept is the note of act the notes file at path keeps, once it is
// there, or nil after 5 s.
func r7Kept(t *testing.T, path, act string) *Note {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		notes := r7File(t, path)
		for i := range notes {
			if notes[i].Act == act {
				return &notes[i]
			}
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// r7Propose has Sami ask for an answer on the nightly rollout checklist,
// and the voice propose it; it returns the proposal's result.
func r7Propose(t *testing.T, c *Call, conv *fakeConv, id string) (act, sentence string) {
	t.Helper()
	r6Inbox(t, conv)
	propUtter(t, c, conv, "Answer the nightly rollout checklist with option two.")
	conv.call(id, "answer_ask", `{"ask":"a2","option":"2"}`)
	r := conv.answer(t, id)
	act, sentence = actOf(r), propSentence(r)
	if sentence == "" {
		t.Fatalf("answer_ask = %+v; want a proposal", r)
	}
	return act, sentence
}

// r7PageNote is the note of act the page was sent, once it has one.
func r7PageNote(t *testing.T, pg *outPage, act string) Note {
	t.Helper()
	var n Note
	outWait(t, "the page to show the note of "+act, func() bool {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		for i := range pg.notes {
			if pg.notes[i].Act == act {
				n = pg.notes[i]
				return true
			}
		}
		return false
	})
	return n
}

// TestADropOrUndoSamiHeardIsSaidAfterADisconnect fails if Sami can miss
// that a write he heard did not go out because the call ended (Sol's sixth
// review, high): a proposal he heard to its end and the call dropped before
// his answer, or an undo whose "Not sent." the page showed but whose line
// only partly played as the call ended, must be kept in the notes file and
// said on the next call after "While you were away:". The controls: a
// proposal never heard gives no note at the call's end, and a note whose
// line was heard to its end, with the page's acknowledgement, is not said
// again.
func TestADropOrUndoSamiHeardIsSaidAfterADisconnect(t *testing.T) {
	const ended = "Not sent: the call ended first."
	t.Run("a heard proposal the call ended", func(t *testing.T) {
		t.Parallel()
		notes := filepath.Join(t.TempDir(), "notes.json")
		f := r7Functions(t, newPropStandIn(), PostConfirm, propWait, outMade(t), notes)
		first, conv, _ := outCall(t, f)
		id, sentence := r7Propose(t, first, conv, "c2")
		propSay(conv, 1, sentence)
		waitFor(t, "Sami to hear the proposal", func() bool { p, ok := f.proposalOf(first.fc.key); return ok && p.heard })
		first.Close()
		waitFor(t, "the proposal to be dropped", func() bool { return f.ActState(id) == StateDropped })
		n := r7Kept(t, notes, id)
		if n == nil {
			t.Fatalf("the proposal Sami heard to its end and the call ended is in no note of the notes file %+v: the next call cannot say it", r7File(t, notes))
		}
		if n.Kind != "undone" || n.ID == "" || n.Reason != "ended" {
			t.Errorf("the kept note is %+v; want undone, with an id, its reason the call's end (ended)", *n)
		}
		next, nextConv, nextPage := outCall(t, f)
		for _, line := range []string{"While you were away:", ended} {
			outWait(t, fmt.Sprintf("the line %q heard to its end on the next call", line), func() bool { return outHeardToEnd(f.cfg.Audit, line) })
		}
		outWait(t, "the next call's engine to be told the program said it", func() bool { return nextConv.told(`"`+ended+`"`) > 0 })
		// The control: heard to its end, and the page has it: done.
		outAck(t, next, nextPage)
		if again := outReplayed(t, f); len(again) != 0 {
			t.Errorf("control: after its line was heard and the page has it, the note is replayed again: %+v", again)
		}
	})
	t.Run("control: a proposal never heard", func(t *testing.T) {
		t.Parallel()
		notes := filepath.Join(t.TempDir(), "notes.json")
		f := r7Functions(t, newPropStandIn(), PostConfirm, propWait, outMade(t), notes)
		first, conv, _ := outCall(t, f)
		id, _ := r7Propose(t, first, conv, "c2")
		first.Close()
		waitFor(t, "the proposal to be dropped", func() bool { return f.ActState(id) == StateDropped })
		time.Sleep(300 * time.Millisecond)
		kept := r7File(t, notes)
		for i := range kept {
			if kept[i].Act == id {
				t.Errorf("control: a proposal Sami never heard gave the kept note %+v at the call's end; want none", kept[i])
			}
		}
		if again := outReplayed(t, f); len(again) != 0 {
			t.Errorf("control: the next call gets %+v; want nothing", again)
		}
	})
	// undo has Sami hear an at-once write, then say undo in its undo time;
	// it returns the write's act once its "Not sent." starts to play.
	undo := func(t *testing.T, f *Functions, c *Call, conv *fakeConv) string {
		t.Helper()
		id, sentence := r7Propose(t, c, conv, "c2")
		propSay(conv, 1, sentence)
		waitFor(t, "the write to wait in its undo time", func() bool { return f.ActState(id) == StateQueued })
		propUtter(t, c, conv, "Undo.")
		waitFor(t, "the write to be cancelled", func() bool { return f.ActState(id) == StateCancelled })
		outWait(t, "the undo's line to start", func() bool { return len(outEvents(f.cfg.Audit, "outcome_played", lineNotSent)) > 0 })
		return id
	}
	t.Run("an undo line the call ended", func(t *testing.T) {
		t.Parallel()
		notes := filepath.Join(t.TempDir(), "notes.json")
		f := r7Functions(t, newPropStandIn(), PostAtOnce, 5*time.Second, outMade(t), notes)
		first, conv, firstPage := outCall(t, f)
		id := undo(t, f, first, conv)
		// The page shows the note, and acknowledges it as the page does.
		n := r7PageNote(t, firstPage, id)
		if n.Kind != "undone" {
			t.Fatalf("the page was shown %+v; want the undone note", n)
		}
		if n.ID == "" {
			t.Fatalf("the undone note %+v has no id: it is not kept until its line is heard, so a disconnect loses it", n)
		}
		first.Ack(n.ID)
		// "Not sent." is 280 ms after 250 ms of lead: 350 ms in, it plays.
		time.Sleep(350 * time.Millisecond)
		first.Close()
		if fields := outHeard(t, f.cfg.Audit, lineNotSent); fields["heard"] != false {
			t.Fatalf("the line ended %v before the call; want it cut by the call's end, or the test proves nothing", fields)
		}
		if kept := r7Kept(t, notes, id); kept == nil {
			t.Errorf("the undone note whose line was cut is not in the notes file %+v", r7File(t, notes))
		}
		next, _, nextPage := outCall(t, f)
		for _, line := range []string{"While you were away:", lineNotSent} {
			outWait(t, fmt.Sprintf("the line %q heard to its end on the next call", line), func() bool { return outHeardToEnd(f.cfg.Audit, line) })
		}
		outAck(t, next, nextPage)
		if again := outReplayed(t, f); len(again) != 0 {
			t.Errorf("control: after its line was heard on the next call and the page has it, the note is replayed again: %+v", again)
		}
	})
	t.Run("control: an undo line heard to its end", func(t *testing.T) {
		t.Parallel()
		notes := filepath.Join(t.TempDir(), "notes.json")
		f := r7Functions(t, newPropStandIn(), PostAtOnce, 5*time.Second, outMade(t), notes)
		first, conv, firstPage := outCall(t, f)
		id := undo(t, f, first, conv)
		if fields := outHeard(t, f.cfg.Audit, lineNotSent); fields["heard"] != true {
			t.Fatalf("control: the undo's line ended unheard: %v", fields)
		}
		if n := r7PageNote(t, firstPage, id); n.ID != "" {
			first.Ack(n.ID)
		}
		first.Close()
		outCall(t, f)
		time.Sleep(time.Second)
		if n := len(outEvents(f.cfg.Audit, "outcome_played", lineNotSent)); n != 1 {
			t.Errorf("control: \"Not sent.\" played %d times; want once: the line heard to its end is not said again", n)
		}
		if n := len(outEvents(f.cfg.Audit, "outcome_played", "While you were away:")); n != 0 {
			t.Errorf("control: \"While you were away:\" played %d times on the next call; want none", n)
		}
		kept := r7File(t, notes)
		for i := range kept {
			if kept[i].Act == id {
				t.Errorf("control: the notes file still keeps %+v, though its line was heard and the page has it", kept[i])
			}
		}
	})
}

// TestAnEchoOfAContinuationsConfirmedWordsIsTheVoices fails if the words of
// a reply that continues another (two reply ids, one audio speech: the
// Output joins the continuation's audio to the speech playing, so it has no
// SpeechStarted of its own), which the engine confirmed played, are not in
// the echo record, so their echo counts as Sami's words (Sol's sixth
// review, medium). The engine confirms them only when their audio settled,
// longer than the echo window after their words came: the window runs from
// the confirmation. The controls: the same words with unknown delivery are
// not compared, since no start places what of them played; and confirmed
// words of a speech with no start that came while no speech played joined
// no audio, so they are not compared either (a request of Sami's that
// repeats them is his).
func TestAnEchoOfAContinuationsConfirmedWordsIsTheVoices(t *testing.T) {
	const continued = "The rollback plan waits for your review."
	for _, tc := range []struct {
		name    string
		outcome voice.Outcome
		playing bool // a speech plays as the continuation's words come
		echo    bool
	}{
		{"confirmed", voice.OutcomeConfirmed, true, true},
		{"control: unknown", voice.OutcomeUnknown, true, false},
		{"control: confirmed, joined no speech", voice.OutcomeConfirmed, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, conv, _ := rcptCall(t, 5*time.Second)
			if tc.playing {
				playStart(t, c, conv, 1)
				rcptSaid(conv, 1, "1.0", "Here is what I found.")
			}
			// The continuation's words: no start of their own.
			rcptSaid(conv, 2, "2.0", continued)
			// The joined audio plays, then ends, then settles.
			time.Sleep(echoWindow + 500*time.Millisecond)
			if tc.playing {
				conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
				rcptDelivered(conv, 1, tc.outcome, "1.0")
			}
			rcptDelivered(conv, 2, tc.outcome, "2.0")
			if got := rcptEchoed(t, c, conv, continued); got != tc.echo {
				t.Errorf("%q heard after the continuation that said it was delivered %v (a speech playing: %t): echo %t, want %t",
					continued, tc.outcome, tc.playing, got, tc.echo)
			}
		})
	}
}

// TestAWithdrawalIsDoneOnlyOnceDelivered fails if a withdrawal Dispatch
// took but has not delivered (its delivery queued for a session that is
// not running, or pending) is said as done, "Message withdrawn.", or marks
// the message taken back (Sol's sixth review, medium): the agent has not
// got it yet. Its line must say it is kept and not delivered yet, and be
// one the program makes at start. The control: a delivered withdrawal says
// "Message withdrawn." and marks the message taken back.
func TestAWithdrawalIsDoneOnlyOnceDelivered(t *testing.T) {
	for _, tc := range []struct {
		state, line string
		takenBack   bool
	}{
		{"queued", "Withdrawal kept, not delivered yet.", false},
		{"pending", "Withdrawal kept, not delivered yet.", false},
		{"sent", "Message withdrawn.", true},
	} {
		name := "delivery " + tc.state
		if tc.takenBack {
			name = "control: " + name
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newPropStandIn()
			f := testFunctionsMode(t, s, PostConfirm, propWait)
			notes := r6Notes(t, f)
			run(t, f, "c1", "inbox", `{}`)
			m := run(t, f, "c2", "tell_agent", `{"target":"`+propSession+`","text":"Pause the backfill."}`)
			if propSentence(m) == "" {
				t.Fatalf("tell_agent = %+v; want a proposal", m)
			}
			propYes(t, f, m)
			msg := actOf(m)
			waitFor(t, "the message to be sent", func() bool { return f.ActState(msg) == StateSent })
			s.standIn.mu.Lock()
			s.delivery = tc.state
			s.standIn.mu.Unlock()
			u := run(t, f, "u1", "undo", `{"act":"`+msg+`"}`)
			if propSentence(u) == "" {
				t.Fatalf("undo = %+v; want the withdrawal proposed", u)
			}
			propYes(t, f, u)
			wd := actOf(u)
			var got []Note
			waitFor(t, "the withdrawal's outcome note", func() bool {
				r6Drain(notes, wd, &got)
				return len(got) > 0
			})
			line, _ := outcomeLine(&got[0])
			if line != tc.line {
				t.Errorf("a withdrawal whose delivery is %s says %q (note %+v); want %q", tc.state, line, got[0], tc.line)
			}
			if !slices.Contains(outcomeLines(), line) {
				t.Errorf("the line %q is not one the program makes at start: it would play nothing", line)
			}
			f.mu.Lock()
			w := f.findLocked(msg)
			taken := w != nil && w.TakenBack
			f.mu.Unlock()
			if taken != tc.takenBack {
				t.Errorf("a withdrawal whose delivery is %s marks the message taken back: %t, want %t", tc.state, taken, tc.takenBack)
			}
		})
	}
}

// TestShutdownWaitsForATimersOutcomeNote fails if Functions.Close returns
// while a send its timer started has ended but not yet published its
// outcome (Queue.done: the audit, the note, the notes file), so the
// program can stop after Dispatch took the write with no note of it kept
// (Sol's sixth review, medium). Once the outcome is published, Close
// returns, and the note is in the notes file. The control: with the
// outcome published before Close, Close returns at once.
func TestShutdownWaitsForATimersOutcomeNote(t *testing.T) {
	for _, blocked := range []bool{true, false} {
		name := "publication blocked"
		if !blocked {
			name = "control: published before the close"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			notes := filepath.Join(t.TempDir(), "notes.json")
			f := r7Functions(t, newPropStandIn(), PostConfirm, propWait, testOutcomes(), notes)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			publish := f.queue.done
			f.queue.done = func(p *Pending) {
				once.Do(func() { close(entered) })
				if blocked {
					<-release
				}
				publish(p)
			}
			run(t, f, "c1", "inbox", `{}`)
			r := run(t, f, "c2", "answer_ask", `{"ask":"a2","option":"2"}`)
			propYes(t, f, r)
			id := actOf(r)
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("the timer's send never ended")
			}
			if !blocked {
				if r7Kept(t, notes, id) == nil {
					t.Fatal("control: the outcome note never reached the notes file")
				}
			}
			closed := make(chan struct{})
			go func() {
				f.Close()
				close(closed)
			}()
			if blocked {
				select {
				case <-closed:
					t.Error("Functions.Close returned while the send its timer started had not published its outcome: the program can stop with no note of it")
				case <-time.After(time.Second):
				}
				close(release)
			}
			select {
			case <-closed:
			case <-time.After(10 * time.Second):
				t.Fatal("Functions.Close did not return after the outcome was published")
			}
			n := r7Kept(t, notes, id)
			if n == nil || n.Kind != "sent" {
				t.Errorf("after Close the notes file keeps %+v; want the sent note of %s", r7File(t, notes), id)
			}
		})
	}
}
