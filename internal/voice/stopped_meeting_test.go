package voice

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// lateFinal is a final the loop reads after meeting sess-1 stopped and before
// sess-2 started: one the session manager stored in sess-1, or for a control,
// one it holds for the next meeting.
func lateFinal(r *loopRig, text string, inSess1 bool) *Transcript {
	tr := r.result(text, true)
	tr.Placement = &Placement{Starts: 1}
	if inSess1 {
		tr.Placement = &Placement{Split: len(tr.Words), Session: "sess-1", Starts: 1}
	}
	return tr
}

// deleteSess1 deletes sess-1's words, or sess-1, as del names.
func deleteSess1(l *Loop, del string) {
	switch del {
	case "segment delete":
		l.SegmentsDeleted("sess-1")
	case "session delete":
		l.SessionsDeleted([]string{"sess-1"})
	}
}

// TestAStoppedMeetingsLateFinalIsInNoSeedOfTheNext fails if a final the
// session manager stored in meeting sess-1, read after sess-1 stopped and
// before sess-2 started, before or after sess-1's end reached the loop, is in
// sess-2's seed, with or without a delete of sess-1 or of its words: sess-2
// does not store it, and a delete of sess-1 must find it wherever the loop
// holds it. The control is a final the manager holds for the next meeting,
// read at the same time: sess-2's seed holds it, also after a delete of
// sess-1.
func TestAStoppedMeetingsLateFinalIsInNoSeedOfTheNext(t *testing.T) {
	for _, inSess1 := range []bool{true, false} {
		for _, order := range []string{"end hook, then the final", "the final, then the end hook"} {
			for _, del := range []string{"no delete", "segment delete", "session delete"} {
				name := "stored in sess-1/" + order + "/" + del
				if !inSess1 {
					name = "control: stored in the next meeting/" + order + "/" + del
				}
				t.Run(name, func(t *testing.T) {
					runParallel(t)
					r := newLoopRig(t, true, nil)
					r.setSession("")
					late := lateFinal(r, "LATE-FINAL words the room said.", inSess1)
					if order == "end hook, then the final" {
						r.l.SessionEnded("sess-1")
					}
					r.l.OnTranscript(late)
					if order != "end hook, then the final" {
						r.l.SessionEnded("sess-1")
					}
					r.startSession("sess-2")
					deleteSess1(r.l, del)
					r.l.mu.Lock()
					seed := r.l.seedLocked("sess-2", 0)
					r.l.mu.Unlock()
					has := seedHas(seed, "LATE-FINAL")
					if inSess1 && has {
						t.Errorf("sess-2's seed holds a final sess-1 stored: %+v", seed.Recent)
					}
					if !inSess1 && !has {
						t.Errorf("control: sess-2's seed lacks a final sess-2 stores: %+v", seed.Recent)
					}
				})
			}
		}
	}
}

// TestAStoppedMeetingsLateFinalReachesNoCallOfTheNext fails if a final the
// session manager stored in meeting sess-1, read by an exchange that opened
// after sess-1 stopped, is in the heard text of a function call that
// exchange makes once sess-2 started, with or without a delete of sess-1 or
// of its words: the exchange is sess-2's, and a delete of sess-1 does not
// look in it. The control is a final the manager holds for the next meeting:
// the call carries it, also after a delete of sess-1.
func TestAStoppedMeetingsLateFinalReachesNoCallOfTheNext(t *testing.T) {
	for _, inSess1 := range []bool{true, false} {
		for _, del := range []string{"no delete", "segment delete", "session delete"} {
			name := "stored in sess-1/" + del
			if !inSess1 {
				name = "control: stored in the next meeting/" + del
			}
			t.Run(name, func(t *testing.T) {
				runParallel(t)
				r := newLoopRig(t, true, nil)
				r.setSession("")
				r.l.SessionEnded("sess-1")
				c := r.wake("BETWEEN-QUESTION what was decided?")
				c.toldAtOpen(t)
				r.l.OnTranscript(lateFinal(r, "LATE-FINAL words the room said.", inSess1))
				r.startSession("sess-2")
				deleteSess1(r.l, del)
				c.call(t, "c1", r.clock.Now())
				run := r.tools.waitRun(t)
				if !strings.Contains(run.Heard, "BETWEEN-QUESTION") {
					t.Fatalf("control: the call heard %q, want the exchange's own question", run.Heard)
				}
				has := strings.Contains(run.Heard, "LATE-FINAL")
				if inSess1 && has {
					t.Errorf("a call of sess-2's exchange heard %q, which holds a final sess-1 stored", run.Heard)
				}
				if !inSess1 && !has {
					t.Errorf("control: the call heard %q, want the final sess-2 stores", run.Heard)
				}
			})
		}
	}
}

// TestTheNextMeetingsWordsJoinNoExchangeOfTheOldOne fails if the next
// meeting's words, read while the session manager names no session and the
// old meeting's end has not reached the loop, join the old meeting's open
// exchange: its voice record then holds them, and a wake among them opens no
// exchange of the next meeting. The manager settles a start only at the end
// of its first speech. The control is the old meeting's end reaching the loop
// first.
func TestTheNextMeetingsWordsJoinNoExchangeOfTheOldOne(t *testing.T) {
	for _, keeps := range []bool{true, false} {
		for _, order := range []string{"control: the old meeting's end first", "an interim", "a final that does not end its speech", "a wake"} {
			t.Run(fmt.Sprintf("kept=%v/%s", keeps, order), func(t *testing.T) {
				runParallel(t)
				r := newLoopRig(t, keeps, nil)
				c := r.wake("OLD-QUESTION")
				c.barrier(t)
				r.setSession("")
				if strings.HasPrefix(order, "control") {
					r.l.SessionEnded("sess-1")
				}
				switch order {
				case "an interim":
					r.hear("NEXT-WORDS the offer", false)
				case "a wake":
					r.hear("Wispr, NEXT-WORDS the offer is", true)
				default:
					r.hear("NEXT-WORDS the offer is", true)
				}
				r.setSession("sess-2")
				r.hear("NEXT-REST two million.", true)
				r.l.SessionStarted("sess-2", 2)
				r.l.SessionEnded("sess-1")
				drainRecord(t, r)
				var heard []string
				for _, item := range r.rec.rows("heard") {
					if item.SessionID == "sess-1" {
						heard = append(heard, item.Text)
					}
				}
				if len(heard) != 1 || !strings.Contains(heard[0], "OLD-QUESTION") {
					t.Fatalf("control: sess-1's heard rows are %q, want one with its question", heard)
				}
				if strings.Contains(heard[0], "NEXT-") {
					t.Errorf("sess-1's voice record holds the next meeting's words: %q", heard[0])
				}
				if order == "a wake" && !r.exchangeOpen() {
					t.Error("the next meeting's wake opened no exchange")
				}
			})
		}
	}
}

// managerRig is the loop with the session manager and store, as main wires
// them, but for the session hooks, which only report, so a test hands the
// loop each start and end in the order it means to.
type managerRig struct {
	*loopRig
	m      *session.Manager
	store  *storage.SQLiteStore
	starts chan managerStart
	ends   chan string
	at     float64
}

type managerStart struct {
	id  string
	seq uint64
}

func newManagerRig(t *testing.T) *managerRig {
	t.Helper()
	f := &managerRig{store: scopeStore(t), starts: make(chan managerStart, 16), ends: make(chan string, 16), at: 1}
	f.m = session.NewManager(f.store, nil, nil, nil, nil, 0)
	f.m.PauseCapture()
	if err := f.m.ArmTestSessions(); err != nil {
		t.Fatal(err)
	}
	f.m.ResumeCapture()
	f.m.SetSessionStartedHook(func(id string, seq uint64) { f.starts <- managerStart{id, seq} })
	f.m.SetSessionEndedHook(func(id string) { f.ends <- id })
	t.Cleanup(func() { _ = f.m.StopBackground(context.Background()) })
	f.loopRig = newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
		c.Session, c.SessionMark, c.SessionOfStart, c.SessionMarkAndStarts, c.Recorder = f.m.SettledSession, f.m.SessionMark, f.m.SessionOfStart, f.m.SessionMarkAndStarts, f.store
	})
	return f
}

// message is a final Deepgram result of text, its words 0.2 s apart, that
// ends its speech when speechFinal is set.
func (f *managerRig) message(text string, speechFinal bool) *api.MessageResponse {
	speaker := 0
	alt := api.Alternative{Transcript: text}
	for i, w := range strings.Fields(text) {
		at := f.at + 0.2*float64(i)
		alt.Words = append(alt.Words, api.Word{Word: w, PunctuatedWord: w, Start: at, End: at + 0.15, Speaker: &speaker})
	}
	mr := &api.MessageResponse{Type: "Results", IsFinal: true, SpeechFinal: speechFinal, Start: f.at, Channel: api.Channel{Alternatives: []api.Alternative{alt}}}
	f.at += 5
	return mr
}

// placed hands the manager a final of text that ends its speech, and returns
// what the loop is to read of it, with where the manager stores its words,
// as the unit's transcript callback hands it on.
func (f *managerRig) placed(t *testing.T, text string) *Transcript {
	t.Helper()
	kept, p, err := f.m.MessagePlacedOn(nil, f.message(text, true))
	if err != nil || kept == nil {
		t.Fatalf("the manager kept %v of %q: %v", kept, text, err)
	}
	tr := f.result(kept.Channel.Alternatives[0].Transcript, true)
	placement := Placement(p)
	tr.Placement = &placement
	return tr
}

func (f *managerRig) started(t *testing.T) managerStart {
	t.Helper()
	select {
	case s := <-f.starts:
		return s
	case <-time.After(testWait):
		t.Fatal("no session started")
		return managerStart{}
	}
}

// stop stops session id and returns once its end hook ran, without telling
// the loop.
func (f *managerRig) stop(t *testing.T, id string) {
	t.Helper()
	if err := f.m.StopSession(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-f.ends:
		if got != id {
			t.Fatalf("the end hook ran for %s, want %s", got, id)
		}
	case <-time.After(testWait):
		t.Fatalf("the end hook of %s did not run", id)
	}
}

// storesText fails the test unless session id stores text.
func (f *managerRig) storesText(t *testing.T, id, text string) {
	t.Helper()
	segments, err := f.store.GetSegments(id)
	if err != nil || !strings.Contains(fmt.Sprint(segments), text) {
		t.Fatalf("control: session %s stores %+v (%v), want %q", id, segments, err, text)
	}
}

// deleteMeeting deletes session id's words, or with session set, session id.
func (f *managerRig) deleteMeeting(t *testing.T, id string, session bool) {
	t.Helper()
	if !session {
		f.l.SegmentsDeleted(id)
		return
	}
	if _, err := f.store.DeleteSession(id, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	f.l.SessionsDeleted([]string{id})
}

// TestADeletedMeetingsLastWordsReachNoSeedOfTheNext fails if, with the
// session manager, a final the manager stored in meeting A that the loop
// reads after A stopped, before or after A's end reached the loop, is in the
// seed of the next meeting's first conversation, with or without a delete of
// A. The final is A's last, or A's first, which the manager took before it
// started A for it. The control is the same final read before A stopped,
// which A's end drops; B's own words are in its seed in every case.
func TestADeletedMeetingsLastWordsReachNoSeedOfTheNext(t *testing.T) {
	for _, first := range []bool{false, true} {
		for _, order := range []string{"control: read before the stop", "read, then the end", "the end, then read"} {
			for _, deleted := range []bool{false, true} {
				name := fmt.Sprintf("%s/deleted=%v", order, deleted)
				if first {
					name = "A's first final/" + name
				}
				t.Run(name, func(t *testing.T) {
					lastWordsOfADeletedMeeting(t, first, order, deleted)
				})
			}
		}
	}
}

func lastWordsOfADeletedMeeting(t *testing.T, first bool, order string, deleted bool) {
	runParallel(t)
	f := newManagerRig(t)
	l := f.l
	var late *Transcript
	if first {
		late = f.placed(t, "A-LATE the room's first words.")
	} else {
		l.OnTranscript(f.placed(t, "A-FIRST words."))
	}
	a := f.started(t)
	l.SessionStarted(a.id, a.seq)
	if !first {
		late = f.placed(t, "A-LATE the room's last words.")
	}
	if strings.HasPrefix(order, "control") {
		l.OnTranscript(late)
	}
	f.stop(t, a.id)
	switch order {
	case "read, then the end":
		l.OnTranscript(late)
		l.SessionEnded(a.id)
	case "the end, then read":
		l.SessionEnded(a.id)
		l.OnTranscript(late)
	default:
		l.SessionEnded(a.id)
	}
	f.storesText(t, a.id, "A-LATE")
	if deleted {
		f.deleteMeeting(t, a.id, true)
	}
	l.OnTranscript(f.placed(t, "B-FIRST words."))
	b := f.started(t)
	l.SessionStarted(b.id, b.seq)
	l.OnTranscript(f.placed(t, "Wispr, B-QUESTION please."))
	c := f.waitOpen()
	if c.start.SessionID != b.id || !seedHas(c.start.Seed, "B-QUESTION") || !seedHas(c.start.Seed, "B-FIRST") {
		t.Fatalf("control: the conversation opened in %q seeded with %+v, want one of %s with its own words", c.start.SessionID, c.start.Seed.Recent, b.id)
	}
	if seedHas(c.start.Seed, "A-LATE") {
		t.Errorf("the next meeting's conversation was seeded with A's words: %+v", c.start.Seed.Recent)
	}
}

// TestAFinalReadAfterItsMeetingStoppedIsKeptInNoMeeting fails if the loop
// keeps the words of a final that the session manager stored in meeting A
// and that the loop reads once A stopped, before A's end reaches the loop:
// the end may come before the final, and nothing would drop those words
// then. The final is A's last, or A's first, which the manager took before it
// started A for it. The control is the same final read before A stopped,
// which the loop keeps until A's end.
func TestAFinalReadAfterItsMeetingStoppedIsKeptInNoMeeting(t *testing.T) {
	for _, first := range []bool{false, true} {
		for _, control := range []bool{false, true} {
			name := fmt.Sprintf("A's first final=%v/", first)
			if control {
				name += "control: read before the stop"
			} else {
				name += "read once A stopped"
			}
			t.Run(name, func(t *testing.T) {
				runParallel(t)
				f := newManagerRig(t)
				l := f.l
				var late *Transcript
				if first {
					late = f.placed(t, "A-LATE the room's first words.")
				} else {
					l.OnTranscript(f.placed(t, "A-FIRST words."))
				}
				a := f.started(t)
				l.SessionStarted(a.id, a.seq)
				if late == nil {
					late = f.placed(t, "A-LATE the room's last words.")
				}
				if control {
					l.OnTranscript(late)
				}
				f.stop(t, a.id)
				if !control {
					l.OnTranscript(late)
				}
				l.mu.Lock()
				kept := slices.ContainsFunc(l.recent, func(r recentTurn) bool { return strings.Contains(r.Text, "A-LATE") })
				l.mu.Unlock()
				if control && !kept {
					t.Fatal("control: the loop kept nothing of A's final read before A stopped")
				}
				if !control && kept {
					t.Errorf("the loop keeps the words of %s's final read once %s stopped", a.id, a.id)
				}
			})
		}
	}
}

// placedMidSpeech is placed for a final that does not end its speech: the
// session manager settles no start on it.
func (f *managerRig) placedMidSpeech(t *testing.T, text string) *Transcript {
	t.Helper()
	kept, p, err := f.m.MessagePlacedOn(nil, f.message(text, false))
	if err != nil || kept == nil {
		t.Fatalf("the manager kept %v of %q: %v", kept, text, err)
	}
	tr := f.result(kept.Channel.Alternatives[0].Transcript, true)
	tr.SpeechFinal = false
	placement := Placement(p)
	tr.Placement = &placement
	return tr
}

// TestWordsPlacedBeforeTheirStartSettledAreHeardByItsExchange fails if an
// exchange whose wake came before its meeting's start settled misses the
// words of a later final that the session manager placed in that start
// before it settled, when the loop reads the final once the start settled on
// the meeting, before or after SessionStarted reaches the loop: those words
// are that meeting's. The control is the wake's own words.
func TestWordsPlacedBeforeTheirStartSettledAreHeardByItsExchange(t *testing.T) {
	for _, startedFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("SessionStarted first=%v", startedFirst), func(t *testing.T) {
			runParallel(t)
			f := newManagerRig(t)
			l := f.l
			l.OnTranscript(f.placedMidSpeech(t, "Wispr, HEAR-ONE what was decided"))
			f.waitOpen().toldAtOpen(t)
			more := f.placed(t, "HEAR-TWO about the budget?")
			a := f.started(t)
			if p := more.Placement; p.Session != "" || p.Gone != 0 {
				t.Fatalf("control: the second final is placed %+v; want every word in the start still to settle", *p)
			}
			if startedFirst {
				l.SessionStarted(a.id, a.seq)
			}
			l.OnTranscript(more)
			if !startedFirst {
				l.SessionStarted(a.id, a.seq)
			}
			l.mu.Lock()
			ex, heard := l.ex, ""
			if ex != nil {
				heard, _, _ = ex.heardText()
			}
			l.mu.Unlock()
			if !strings.Contains(heard, "HEAR-ONE") {
				t.Fatalf("control: the exchange is open %t, hearing %q; want its wake", ex != nil, heard)
			}
			if !strings.Contains(heard, "HEAR-TWO") {
				t.Errorf("the exchange of %s heard %q; want the words placed in its start", a.id, heard)
			}
		})
	}
}

// settleAfterRead settles the start that waits in f's session manager right
// after the loop's read of the manager that after counts, once it is armed.
type settleAfterRead struct {
	f       *managerRig
	after   int
	mu      sync.Mutex
	armed   bool
	reads   int
	settled bool
	err     error
}

// hook has every read the loop makes of f's session manager count, and
// settle the start right after the read that after counts. The loop is not
// told of the start: the test hands it SessionStarted.
func (s *settleAfterRead) hook() {
	read := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.armed || s.settled {
			return
		}
		if s.reads++; s.reads == s.after {
			s.settle()
		}
	}
	cfg := &s.f.l.cfg
	s.f.l.mu.Lock()
	defer s.f.l.mu.Unlock()
	session, mark, ofStart := cfg.Session, cfg.SessionMark, cfg.SessionOfStart
	cfg.Session = func() string { id := session(); read(); return id }
	cfg.SessionMark = func() (string, uint64) { id, starts := mark(); read(); return id, starts }
	cfg.SessionOfStart = func(seq uint64) string { id := ofStart(seq); read(); return id }
	if markAndStarts := cfg.SessionMarkAndStarts; markAndStarts != nil {
		cfg.SessionMarkAndStarts = func(seqs ...uint64) (string, uint64, []string) {
			id, starts, of := markAndStarts(seqs...)
			read()
			return id, starts, of
		}
	}
}

func (s *settleAfterRead) settle() {
	s.settled = true
	_, s.err = s.f.m.ManualStartSession(context.Background(), "")
}

func (s *settleAfterRead) arm(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed = on
}

// settleNow settles the start unless a read did, and reports whether one did.
func (s *settleAfterRead) settleNow(t *testing.T) (byRead bool) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	byRead = s.settled
	if !s.settled {
		s.settle()
	}
	if s.err != nil {
		t.Fatalf("settling the start: %v", s.err)
	}
	return byRead
}

// settleSweep has the loop read result, which the session manager placed in
// a start that has not settled, after it read before there, and runs a row
// for each of the loop's reads of the manager from result's read to the
// conversation's open: each row settles the start right after one more of
// those reads, and the last row after them all. The control settles the
// start before the loop reads result. Once the start settled and a call of
// the conversation ran, the loop is to have heard one wake, as a start that
// settles while the loop reads a result is still the exchange's meeting and
// opens no second exchange, and check judges the row.
func settleSweep(t *testing.T, before, result string, check func(t *testing.T, id string, c *fakeTalk, run tools.Call)) {
	const last = 16
	for after := range last + 1 {
		name := fmt.Sprintf("settled after read %d", after)
		if after == 0 {
			name = "control: settled before the loop reads it"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			f := newManagerRig(t)
			s := &settleAfterRead{f: f, after: after}
			s.hook()
			f.l.OnTranscript(f.placedMidSpeech(t, before))
			var c *fakeTalk
			if f.exchangeOpen() {
				c = f.waitOpen()
			}
			if after == 0 {
				s.settleNow(t)
			}
			s.arm(true)
			f.l.OnTranscript(f.placedMidSpeech(t, result))
			if c == nil {
				c = f.waitOpen()
			}
			s.arm(false)
			if byRead := s.settleNow(t); after == last && byRead {
				t.Fatalf("control: the loop read the session manager %d times or more; the rows settle the start after fewer", last)
			}
			a := f.started(t)
			f.l.SessionStarted(a.id, a.seq)
			c.call(t, "c1", f.clock.Now())
			run := f.tools.waitRun(t)
			if !strings.Contains(run.Heard, "PENDING-WAKE") {
				t.Fatalf("the call of %s heard %q; want its wake", a.id, run.Heard)
			}
			check(t, a.id, c, run)
			drainRecord(t, f.loopRig)
			wakes := 0
			for _, n := range f.notesNow() {
				if strings.HasPrefix(n, EventWakeHeard+":") {
					wakes++
				}
			}
			if wakes != 1 {
				t.Errorf("the loop heard %d wakes in %s; want 1, as the start is one meeting at every read", wakes, a.id)
			}
		})
	}
}

// TestAStartThatSettlesWhileTheLoopReadsAResultKeepsItsWordsInItsExchange
// fails if words the session manager placed in a start that has not settled
// are lost to the call of that start's exchange, or open a second exchange,
// when the start settles while the loop reads them (settleSweep): the loop
// asks the manager where a result's words and the exchange belong, and a
// start that waits at one read and has settled at the next is one meeting.
// The result is a final of the exchange's question; a second wake, said 5 s
// after the exchange's, which the exchange hears; or the wake itself, which
// opens the exchange.
func TestAStartThatSettlesWhileTheLoopReadsAResultKeepsItsWordsInItsExchange(t *testing.T) {
	for _, tc := range []struct{ name, before, result, word string }{
		{"the question's final", "Wispr, PENDING-WAKE when is", "LAST-QUESTION the budget due?", "LAST-QUESTION"},
		{"a second wake", "Wispr, PENDING-WAKE when is", "Wispr, SECOND-WAKE is the budget due?", "SECOND-WAKE"},
		{"the wake", "ROOM-BEFORE the budget is due.", "Wispr, PENDING-WAKE when is it due?", "PENDING-WAKE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			settleSweep(t, tc.before, tc.result, func(t *testing.T, id string, _ *fakeTalk, run tools.Call) {
				if !strings.Contains(run.Heard, tc.word) {
					t.Errorf("the call of %s heard %q; want %s, placed in its start", id, run.Heard, tc.word)
				}
			})
		})
	}
}

// TestAConversationThatOpensAsItsStartSettlesIsSeededWithThatStartsWords
// fails if the conversation of a wake the session manager placed in a start
// that has not settled is seeded without the room's words placed in that
// start before the wake, when the start settles while the loop reads the
// wake or opens the conversation (settleSweep): the conversation's meeting
// and each of the room's turns are to be one meeting at every read.
func TestAConversationThatOpensAsItsStartSettlesIsSeededWithThatStartsWords(t *testing.T) {
	settleSweep(t, "ROOM-BEFORE the budget is due.", "Wispr, PENDING-WAKE when is it due?", func(t *testing.T, id string, c *fakeTalk, _ tools.Call) {
		if !seedHas(c.start.Seed, "ROOM-BEFORE") {
			t.Errorf("the conversation of %s is seeded with %+v; want the room's words placed in its start", id, c.start.Seed.Recent)
		}
	})
}

// TestADeletedMeetingsLastWakeReachesNoCallOfTheNext fails if, with the
// session manager, a wake the manager stored in meeting A, or by the floor of
// A's closed recording in none, that the loop reads after A stopped, before
// or after A's end reached the loop, opens an exchange, or its words reach
// the seed or a function call of the next meeting's conversation after a
// delete of A or of A's words. The wake stored in A is A's last final, or A's
// first, which the manager took before it started A for it. The control is
// the same wake read before A stopped, which opens a conversation of A.
func TestADeletedMeetingsLastWakeReachesNoCallOfTheNext(t *testing.T) {
	for _, where := range []string{"stored in A", "stored in no meeting", "A's first final"} {
		for _, order := range []string{"control: read before the stop", "read, then the end", "the end, then read"} {
			for _, whole := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/session delete=%v", where, order, whole), func(t *testing.T) {
					runParallel(t)
					f := newManagerRig(t)
					l := f.l
					var late *Transcript
					if where == "A's first final" {
						late = f.placed(t, "Wispr, A-LATE what was the figure?")
					} else {
						l.OnTranscript(f.placed(t, "A-FIRST words."))
					}
					a := f.started(t)
					l.SessionStarted(a.id, a.seq)
					if late == nil {
						late = f.placed(t, "Wispr, A-LATE what was the figure?")
					}
					if where == "stored in no meeting" {
						late.Placement.Gone, late.Placement.Split = len(late.Words), len(late.Words)
					}
					control := strings.HasPrefix(order, "control")
					if control {
						l.OnTranscript(late)
						if c := f.waitOpen(); c.start.SessionID != a.id {
							t.Fatalf("control: the wake read before A stopped opened a conversation of %q, want %s", c.start.SessionID, a.id)
						}
					}
					f.stop(t, a.id)
					switch order {
					case "read, then the end":
						l.OnTranscript(late)
						l.SessionEnded(a.id)
					case "the end, then read":
						l.SessionEnded(a.id)
						l.OnTranscript(late)
					default:
						l.SessionEnded(a.id)
					}
					if !control && f.exchangeOpen() {
						t.Fatal("a wake of A, read after A stopped, opened an exchange")
					}
					f.storesText(t, a.id, "A-LATE")
					f.deleteMeeting(t, a.id, whole)
					l.OnTranscript(f.placed(t, "B-FIRST words."))
					b := f.started(t)
					l.SessionStarted(b.id, b.seq)
					l.OnTranscript(f.placed(t, "Wispr, B-QUESTION please."))
					c := f.waitOpen()
					if c.start.SessionID != b.id || !seedHas(c.start.Seed, "B-QUESTION") {
						t.Fatalf("control: the conversation opened in %q seeded with %+v, want one of %s with its wake", c.start.SessionID, c.start.Seed.Recent, b.id)
					}
					if seedHas(c.start.Seed, "A-LATE") {
						t.Errorf("the next meeting's conversation was seeded with A's wake: %+v", c.start.Seed.Recent)
					}
					c.call(t, "c1", f.clock.Now())
					run := f.tools.waitRun(t)
					if !strings.Contains(run.Heard, "B-QUESTION") {
						t.Fatalf("control: the call of %s's conversation heard %q, want its wake", b.id, run.Heard)
					}
					if strings.Contains(run.Heard, "A-LATE") {
						t.Errorf("a call of %s's conversation heard %q, which holds A's deleted words", b.id, run.Heard)
					}
				})
			}
		}
	}
}

// TestTheNextMeetingsWordsAreInNoVoiceRecordOfTheOldOne fails if, with the
// session manager, a final the manager stores in the next meeting, read after
// the old meeting stopped while the old meeting's exchange is open and its end
// has not reached the loop, is in the old meeting's voice record. The control
// is the old meeting's end reaching the loop first.
func TestTheNextMeetingsWordsAreInNoVoiceRecordOfTheOldOne(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("the old meeting's end late=%v", late), func(t *testing.T) {
			runParallel(t)
			f := newManagerRig(t)
			l := f.l
			say := func(text string, speechFinal bool) {
				t.Helper()
				kept, err := f.m.MessageKeptOn(nil, f.message(text, speechFinal))
				if err != nil || kept == nil {
					t.Fatalf("the manager kept %v of %q: %v", kept, text, err)
				}
				l.OnTranscript(f.result(kept.Channel.Alternatives[0].Transcript, true))
			}
			say("A-FIRST words.", true)
			a := f.started(t)
			l.SessionStarted(a.id, a.seq)
			say("Wispr, A-QUESTION please.", true)
			c := f.waitOpen()
			c.toldAtOpen(t)
			f.stop(t, a.id)
			if !late {
				l.SessionEnded(a.id)
			}
			say("NEXT-WORDS the offer is", false)
			say("two million.", true)
			b := f.started(t)
			l.SessionStarted(b.id, b.seq)
			if late {
				l.SessionEnded(a.id)
			}
			drainRecord(t, f.loopRig)
			f.storesText(t, b.id, "NEXT-WORDS")
			items, err := f.store.VoiceItems(a.id)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				if item.Kind == "heard" && strings.Contains(item.Text, "NEXT-WORDS") {
					t.Errorf("the old meeting's voice record holds the next meeting's words: %q", item.Text)
				}
			}
		})
	}
}

// TestWordsCapturedAfterTheCloseAreInNoRecordOfTheEndingMeeting fails if a
// final captured after a meeting's recording closed, read while that
// meeting's end is still under way and its exchange is open, is in that
// exchange's voice record: the next meeting stores it, and its seed has it.
// The control is a final captured before the close, which the ending
// meeting's exchange hears.
func TestWordsCapturedAfterTheCloseAreInNoRecordOfTheEndingMeeting(t *testing.T) {
	for _, window := range []endWindow{whileSaved, whileWritten} {
		for _, after := range []bool{true, false} {
			name := string(window) + "/after the close"
			if !after {
				name = string(window) + "/control: before the close"
			}
			t.Run(name, func(t *testing.T) {
				runParallel(t)
				w := newWindowRig(t, window)
				ended := w.startMeeting()
				w.hear(heardWord{"Wispr,", 2.2, 2.5}, heardWord{"OLD-QUESTION", 2.6, 3.0})
				w.waitOpen()
				done := w.endInWindow()
				word := heardWord{"CLOSE-WORDS", 3.2, 3.6}
				if after {
					word = heardWord{"CLOSE-WORDS", 4.3, 4.8}
				}
				w.hear(word)
				w.hear(heardWord{"LATER", 5.3, 5.7}) // opens the next meeting in both rows
				next := w.finishEnd(done, ended)
				drainRecord(t, w.loopRig)
				var heard []string
				for _, item := range w.rec.rows("heard") {
					if item.SessionID == ended {
						heard = append(heard, item.Text)
					}
				}
				if len(heard) != 1 || !strings.Contains(heard[0], "OLD-QUESTION") {
					t.Fatalf("control: %s's heard rows are %q, want one with its question", ended, heard)
				}
				inRecord := strings.Contains(heard[0], "CLOSE-WORDS")
				if after {
					if !strings.Contains(w.storedText(next), "CLOSE-WORDS") || !seedHas(w.seed(next), "CLOSE-WORDS") {
						t.Fatalf("control: %s stores %q and its seed is %+v, want the words captured after the close", next, w.storedText(next), w.seed(next).Recent)
					}
					if inRecord {
						t.Errorf("%s's voice record holds words %s stores: %q", ended, next, heard[0])
					}
				}
				if !after && !inRecord {
					t.Errorf("control: %s's voice record lacks words captured before its close: %q", ended, heard[0])
				}
			})
		}
	}
}
