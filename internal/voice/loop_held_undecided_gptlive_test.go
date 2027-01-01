package voice_test

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// GPT-Live decides a word only once its stream had 2 s with no loud audio and
// no text, so a wake during a late answer, or just after it, finds words not
// decided. These tests run its real session and delivery rule under the loop,
// on a scripted stream and a clock of their own: every time is exact.

// lateLive is a GPT-Live conversation whose exchange ended while it worked, so
// that what it says next is held. Its times are ms from there.
type lateLive struct {
	t    *testing.T
	r    *liveRig
	c    *liveConn
	rec  *liveHeldRecord
	zero time.Time
	cues []liveCue
	// sounds are when an answer sound played.
	sounds []int
}

type liveCue struct {
	at int
	do func()
}

// newLateLive is one; change, if set, changes its rig before the loop starts.
func newLateLive(t *testing.T, change ...func(*liveRig)) *lateLive {
	t.Helper()
	l := &lateLive{t: t, rec: &liveHeldRecord{}}
	l.r = newLiveRig(t, func(r *liveRig) {
		r.bubble, r.rec, r.waiting = true, l.rec, &liveHeldLight{}
		for _, f := range change {
			f(r)
		}
	})
	l.c = l.r.wake("check the bridge")
	l.c.DelegationCreated("d1", "r1")
	time.Sleep(time.Second)
	l.r.quietPastWork()
	synctest.Wait()
	if !l.c.obs.held() {
		t.Fatal("control: the voice's audio is not held after its exchange")
	}
	l.c.ResponseCompleted("d1")
	l.zero = time.Now()
	l.run(3000)
	l.zero = time.Now()
	return l
}

func (l *lateLive) now() int { return int(time.Since(l.zero) / time.Millisecond) }

// say has GPT-Live say words from at: each word's text comes 250 ms after the
// one before, and its audio, 250 ms of it, starts 300 ms after its text.
func (l *lateLive) say(at int, words string) (end int) {
	stamp := int64(at) + 20000 // the transcript's own clock
	for i, word := range strings.Fields(words) {
		n, key := at+250*i, fmt.Sprintf("word-%d-%d", at, i)
		start := stamp + int64(250*i)
		l.cues = append(l.cues,
			liveCue{n, func() { l.c.OutputTranscriptAt(" "+word, start, start+250, key) }},
			liveCue{n + 300, func() { l.c.QueueAudio(tone(250 * time.Millisecond)) }})
		end = n + 550
	}
	return end
}

// run moves the stream and the loop's clock together to ms, doing each cue at
// its time.
func (l *lateLive) run(ms int) {
	slices.SortStableFunc(l.cues, func(a, b liveCue) int { return a.at - b.at })
	for {
		for len(l.cues) > 0 && l.cues[0].at <= l.now() {
			l.cues[0].do()
			l.cues = l.cues[1:]
			synctest.Wait()
		}
		sounds := 0
		for _, event := range l.r.timing() {
			if event == "answer_chime" {
				sounds++
			}
		}
		for len(l.sounds) < sounds {
			l.sounds = append(l.sounds, l.now())
		}
		if l.now() >= ms {
			return
		}
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		l.r.clock.Advance(10 * time.Millisecond)
		synctest.Wait()
	}
}

// goAhead has the room say "Wispr, go ahead" and returns what the voice is
// told then.
func (l *lateLive) goAhead() string {
	l.t.Helper()
	before := len(l.c.contexts())
	l.r.hear("Wispr, go ahead")
	synctest.Wait()
	var told []string
	for _, text := range l.c.contexts()[before:] {
		// A message that reaches the open session is told with the answer's own
		// text after it (Loop.deliverContext), and is no part of the wake's
		// telling.
		if !strings.HasPrefix(text, voice.HeldAnswerContext) {
			told = append(told, text)
		}
	}
	if len(told) != 1 {
		l.t.Fatalf("the wake told the voice %q, want one text", told)
	}
	if strings.Contains(told[0], "heard everything") {
		l.t.Errorf("the wake told the voice %q, and the record cannot show that", told[0])
	}
	return told[0]
}

func (l *lateLive) held() []string {
	l.t.Helper()
	items, err := l.rec.VoiceItems("sess-1")
	if err != nil {
		l.t.Fatal(err)
	}
	return storage.HeldResultTexts(items)
}

// TestAWakeDuringAGPTLiveLateAnswerLosesNoWord fails if a wake while GPT-Live
// says a late answer, or in the 2 s after it, does not tell it every word that
// came, tells it that the room heard everything, or leaves a word that came
// before the wake and never waits again: the wake lets the rest of the answer
// play, so GPT-Live cannot place the words around it. Its control is a wake
// after the answer was decided. A word that comes after the wake plays aloud
// and does not wait.
func TestAWakeDuringAGPTLiveLateAnswerLosesNoWord(t *testing.T) {
	const short = "Posted XYZ three is done."
	const long = "Apple banana cherry dragon eagle falcon grape hammer island jacket kettle lemon marble needle orange pepper quartz rocket saddle timber."
	for _, tc := range []struct {
		name, answer string
		wake         int
		told         string
		unfinished   bool
	}{
		{"before its last words", short, 700, "Posted XYZ three", true},
		{"after its last word", short, 1010, short, true},
		{"as its audio ends", short, 1500, short, true},
		{"after its audio", short, 2500, short, true},
		{"in the middle of a long answer", long, 3510, "Apple banana cherry dragon eagle falcon grape hammer island jacket kettle lemon marble needle orange", true},
		{"control: after its decision", short, 4000, short, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLateLive(t)
				l.say(0, tc.answer)
				l.run(tc.wake)
				told := l.goAhead()
				if !strings.HasSuffix(told, "\n- "+tc.told) {
					t.Errorf("the wake told the voice %q, want the result %q", told, tc.told)
				}
				if got := strings.Contains(told, "You may have been in the middle"); got != tc.unfinished {
					t.Errorf("the wake told the voice %q: it says that the voice may not have finished: %v, want %v", told, got, tc.unfinished)
				}
				l.run(12000)
				if got := l.held(); !slices.Equal(got, []string{tc.told}) {
					t.Errorf("once the answer was decided, the held results are %q, want %q", got, tc.told)
				}
				if len(l.sounds) != 1 {
					t.Errorf("answer sounds at %v ms, want one", l.sounds)
				}
				l.r.quiet()
				synctest.Wait()
				if told := l.goAhead(); !strings.HasSuffix(told, "\n- "+tc.told) {
					t.Errorf("the next wake told the voice %q, want the result %q again", told, tc.told)
				}
			})
		})
	}
}

// changingRecord is a record that changes, from when it is armed, once the loop
// has read it asIs times to tell the voice what it holds: no answer that waited
// does, and changedTo does. The reads that only end the results the room heard
// do not count, and see the record as it is.
type changingRecord struct {
	voice.Recorder
	asIs  int64
	armed atomic.Bool
	reads atomic.Int64
}

const changedTo = "The deploy failed at noon."

func (r *changingRecord) VoiceItems(session string) ([]storage.VoiceItem, error) {
	if !r.armed.Load() || endsHeard() || r.reads.Add(1) <= r.asIs {
		return r.Recorder.VoiceItems(session)
	}
	return []storage.VoiceItem{{ID: 1000, SessionID: session, Kind: "said", Status: storage.VoiceDeliveryHeld, Held: true, Text: changedTo}}, nil
}

// endsHeard reports whether the caller's read is one that ends the results the
// room heard (Loop.endHeardLocked, Loop.endHeardResults). A new name for those
// makes readAsIs fail.
func endsHeard() bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, ".endHeard") {
			return true
		}
		if !more {
			return false
		}
	}
}

// readAsIs fails the test unless the loop read the record, to tell the voice,
// as often as it stays the same. One more read could give the voice another
// record than the first.
func (r *changingRecord) readAsIs(t *testing.T) {
	t.Helper()
	if n := r.reads.Load(); n != r.asIs {
		t.Errorf("the wake read the record %d times to tell the voice, want %d", n, r.asIs)
	}
}

// claimsHeard reports whether told says that the room heard something: the
// record cannot show that of every word the voice said.
func claimsHeard(told string) bool {
	return strings.Contains(strings.ReplaceAll(told, "not heard", ""), "heard")
}

// wakeToldLine is the wake_told timing line of a wake that told engine's voice
// n held results.
func wakeToldLine(engine string, n int) string {
	text := "held"
	if n == 0 {
		text = "nothing-held"
	}
	return fmt.Sprintf("sess-1: [voice %s text %s held %d]", engine, text, n)
}

// TestAWakeTellsGPTLiveWhatOneReadOfTheRecordHolds fails if what GPT-Live
// receives at a wake, in the session it has or in one that the wake opens, does
// not give the late answer that waits, or gives one that the room heard; if it
// says that the voice may have been in the middle of an answer when the wake cut
// none, or does not when it did; if it says that the room heard anything; or if
// any of it comes from one more read of the record, which can say something
// else. It fails too unless the wake writes one timing line that says which of
// the two texts it was, and how many results it gave.
func TestAWakeTellsGPTLiveWhatOneReadOfTheRecordHolds(t *testing.T) {
	const answer = "Posted XYZ three is done."
	for _, tc := range []struct {
		name  string
		wake  int  // when, in ms of the late answer
		heard bool // the room heard the answer before the wake
		cut   bool // the wake comes before the answer is decided
	}{
		{"an answer is held", 4000, false, false},
		{"the wake cuts the answer", 1010, false, true},
		{"nothing is held", 4000, true, false},
	} {
		for _, opens := range []bool{false, true} {
			name := tc.name + ", in the open session"
			// An opening also reads the record for the seed, from which GPT-Live
			// takes no held result (seedInput).
			rec := &changingRecord{asIs: 1}
			if opens {
				name = tc.name + ", in a session that the wake opens"
				rec.asIs = 2
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateLive(t, func(r *liveRig) { rec.Recorder, r.rec = r.rec, rec })
					l.say(0, answer)
					l.run(tc.wake)
					if tc.heard {
						l.goAhead()
						l.run(l.now() + 1000)
						l.run(l.say(l.now(), answer) + 4000)
						if held := l.held(); len(held) != 0 {
							t.Fatalf("control: the room heard the answer, and the held results are %q", held)
						}
						l.r.quiet()
						synctest.Wait()
					}
					rec.armed.Store(true)
					lines := len(l.r.wakeTold())
					var told string
					if opens {
						l.cues = nil // the old session ends: it says no more
						l.r.setVoice()
						l.c = l.r.wake("go ahead")
						synctest.Wait()
						contexts := l.c.contexts()
						if len(contexts) != 1 {
							t.Fatalf("the new session received %q, want one context", contexts)
						}
						told = contexts[0]
					} else {
						told = l.goAhead()
					}
					if got := strings.Contains(told, answer); got == tc.heard {
						t.Errorf("GPT-Live received %q: it gives the late answer: %v, want %v", told, got, !tc.heard)
					}
					if got := strings.Contains(told, "in the middle"); got != tc.cut {
						t.Errorf("GPT-Live received %q: it says that the voice may have been in the middle: %v, want %v", told, got, tc.cut)
					}
					if got := strings.Contains(told, "No result"); got != tc.heard {
						t.Errorf("GPT-Live received %q: it says that no result is held: %v, want %v", told, got, tc.heard)
					}
					if strings.Contains(told, changedTo) {
						t.Errorf("GPT-Live received %q: %q came after the wake read the record", told, changedTo)
					}
					if claimsHeard(told) {
						t.Errorf("GPT-Live received %q: the record cannot show that the room heard all it said", told)
					}
					held := 1
					if tc.heard {
						held = 0
					}
					if got, want := l.r.wakeTold()[lines:], []string{wakeToldLine(config.VoiceEngineGPTLive, held)}; !slices.Equal(got, want) {
						t.Errorf("the wake wrote the wake_told lines %q, want %q", got, want)
					}
					rec.readAsIs(t)
				})
			})
		}
	}
}

// newSessionTold checks what the session a wake just opened is told of the late
// answer waits, whose session is gone: the whole of it, with unfinished whether
// it may have been in the middle, and never that the room heard everything. The
// next wake tells it again, with no middle, until the room hears it.
func (l *lateLive) newSessionTold(waits string, unfinished bool) {
	l.t.Helper()
	const middle = "You may have been in the middle"
	told := l.c.contexts()
	if len(told) != 1 {
		l.t.Fatalf("the new session was told %q, want one context", told)
	}
	if !strings.HasSuffix(told[0], "\n- "+waits) || strings.Contains(told[0], "heard everything") {
		l.t.Errorf("the new session was told %q, want the result %q", told[0], waits)
	}
	if got := strings.Contains(told[0], middle); got != unfinished {
		l.t.Errorf("the new session was told %q: it says that the voice may not have finished: %v, want %v", told[0], got, unfinished)
	}
	l.r.quiet()
	synctest.Wait()
	if told := l.goAhead(); !strings.HasSuffix(told, "\n- "+waits) || strings.Contains(told, middle) {
		l.t.Errorf("the next wake told the new session %q, want the result %q again, and no middle", told, waits)
	}
	if got := l.held(); !slices.Equal(got, []string{waits}) {
		l.t.Errorf("before the room hears it, the held results are %q, want %q", got, waits)
	}
	l.run(l.now() + 1000)
	l.run(l.say(l.now(), waits) + 4000)
	if got := l.held(); len(got) != 0 {
		l.t.Errorf("the room heard the new session say the answer, and the held results are still %q", got)
	}
}

// lateEnds are the times, in ms of a late answer, at which its session ends:
// what of the answer had come, and whether GPT-Live had not decided it.
var lateEnds = []struct {
	name       string
	at         int
	waits      string
	unfinished bool
}{
	{"before its last words", 700, "Posted XYZ three", true},
	{"after its last word", 1010, "Posted XYZ three is done.", true},
	{"after its audio", 2500, "Posted XYZ three is done.", true},
	{"control: after its decision", 4000, "Posted XYZ three is done.", false},
}

// TestAChangeOfVoiceDuringAGPTLiveLateAnswerLosesNoWord fails if a wake that
// opens another voice, while GPT-Live's last words are undecided, does not tell
// that voice every word that came and that it may have been in the middle,
// tells it that the room heard everything, or lets those words stop waiting
// before the room hears them. GPT-Live's own close decides them unknown, before
// the new voice is told what waits. Its control is a change after the answer
// was decided.
func TestAChangeOfVoiceDuringAGPTLiveLateAnswerLosesNoWord(t *testing.T) {
	for _, tc := range lateEnds {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLateLive(t)
				l.say(0, "Posted XYZ three is done.")
				l.run(tc.at)
				l.cues = nil // the old session ends: it says no more
				old := l.c
				l.r.setVoice()
				l.c = l.r.wake("go ahead")
				synctest.Wait()
				if n := old.obs.count(voice.Closed); n != 1 {
					t.Fatalf("control: the old session ended %d times before the new one was told, want once", n)
				}
				l.newSessionTold(tc.waits, tc.unfinished)
			})
		})
	}
}

// TestAGPTLiveSessionThatEndsDuringALateAnswerLosesNoWord fails if a GPT-Live
// session that ends with no wake, while its last words are undecided, takes
// them with it: they wait at once, with their answer sound, and the next
// session is told them and that it may have been in the middle. OpenAI ends
// it, also after a wake that told it so, the connection is lost, or the loop
// closes it as the capture gate closes, which no sound follows (on the unit the
// recording session ends then too). Its control is an end after the answer was
// decided.
func TestAGPTLiveSessionThatEndsDuringALateAnswerLosesNoWord(t *testing.T) {
	for _, end := range []struct {
		name   string
		silent bool // no answer sound comes after it
		do     func(*lateLive)
	}{
		{"OpenAI ends it", false, func(l *lateLive) { l.c.SessionClosed() }},
		{"its connection is lost", false, func(l *lateLive) { l.c.Drop() }},
		{"OpenAI ends it after a wake", false, func(l *lateLive) {
			l.goAhead()
			l.run(l.now() + 300)
			l.c.SessionClosed()
		}},
		{"the capture gate closes", true, func(l *lateLive) { l.r.closeGate() }},
	} {
		for _, tc := range lateEnds {
			t.Run(end.name+", "+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateLive(t)
					l.say(0, "Posted XYZ three is done.")
					l.run(tc.at)
					l.cues = nil // it says no more
					if n := len(l.sounds); n != 0 && tc.unfinished || n != 1 && !tc.unfinished {
						t.Fatalf("control: %d answer sounds before the end", n)
					}
					end.do(l)
					synctest.Wait()
					if n := l.c.obs.count(voice.Closed); n != 1 {
						t.Fatalf("control: the session ended %d times, want once", n)
					}
					if got := l.held(); !slices.Equal(got, []string{tc.waits}) {
						t.Errorf("once the session ended, the held results are %q, want %q", got, tc.waits)
					}
					l.run(l.now() + 100)
					if want := !tc.unfinished || !end.silent; (len(l.sounds) == 1) != want {
						t.Errorf("answer sounds at %v ms, want one: %v", l.sounds, want)
					}
					l.c = l.r.wake("go ahead")
					synctest.Wait()
					l.newSessionTold(tc.waits, tc.unfinished)
				})
			})
		}
	}
}

// TestAWordThatComesAfterTheWakeDoesNotWait pins a limit: the text of a late
// answer's last words comes after a wake, so they play aloud, GPT-Live leaves
// them unknown, and they are no held result, while the words from before the
// wake are. Its control is a wake after the answer was decided: every word
// waits.
func TestAWordThatComesAfterTheWakeDoesNotWait(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wake  int
		waits []string
		after []string // unknown, and not held
	}{
		{"two words come after the wake", 700, []string{" Posted", " XYZ", " three"}, []string{" is", " done."}},
		{"control: a wake after the decision", 4000, []string{" Posted", " XYZ", " three", " is", " done."}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLateLive(t)
				l.say(0, "Posted XYZ three is done.")
				l.run(tc.wake)
				l.goAhead()
				l.run(12000)
				items, err := l.rec.VoiceItems("sess-1")
				if err != nil {
					t.Fatal(err)
				}
				var waits, after []string
				for i := range items {
					switch item := &items[i]; {
					case item.Kind != "said":
					case item.Held:
						waits = append(waits, item.Text)
					case item.Status == storage.VoiceDeliveryUnknown:
						after = append(after, item.Text)
					default:
						t.Errorf("%q was decided %q and does not wait, want it unknown", item.Text, item.Status)
					}
				}
				slices.Sort(after) // the two can be in two exchanges
				want := slices.Sorted(slices.Values(tc.after))
				if !slices.Equal(waits, tc.waits) || !slices.Equal(after, want) {
					t.Errorf("%q wait, and %q are unknown and do not; want %q and %q", waits, after, tc.waits, want)
				}
			})
		})
	}
}

// TestAReplyAfterAWakeIsNoPartOfTheLateAnswer fails if words GPT-Live says to
// the room 0.8 s after a wake during its late answer wait as a held result, or
// change the one that waits, when the wake leaves both unknown.
func TestAReplyAfterAWakeIsNoPartOfTheLateAnswer(t *testing.T) {
	const answer = "Posted XYZ three is done."
	for _, wake := range []int{1010, 1500, 2000} {
		t.Run(fmt.Sprintf("a wake at %d ms", wake), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLateLive(t)
				l.say(0, answer)
				l.run(wake)
				l.goAhead()
				l.say(wake+800, "The budget is fine.")
				l.run(14000)
				if got := l.held(); !slices.Equal(got, []string{answer}) {
					t.Errorf("held results = %q, want %q", got, answer)
				}
			})
		})
	}
}

// TestTheAnswerSoundCanFollowTheReplyThatGaveTheAnswer pins a known limit: a
// wake finds a late answer undecided, GPT-Live gives it 0.8 s later, and the
// answer sound still plays, about 2 s after that reply, because the reply puts
// off the 2 s of quiet that the decision needs. The answer waits no more: the
// room heard it. Its control is a wake after the decision: the sound came first.
func TestTheAnswerSoundCanFollowTheReplyThatGaveTheAnswer(t *testing.T) {
	const answer = "Posted XYZ three is done."
	for _, tc := range []struct {
		name string
		wake int
		late bool // the sound follows the reply
	}{
		{"the words are placed", 2000, true},
		{"the wake leaves the words unknown", 1500, true},
		{"control: a wake after the decision", 4000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLateLive(t)
				l.say(0, answer)
				l.run(tc.wake)
				l.goAhead()
				end := l.say(tc.wake+800, answer)
				l.run(14000)
				if len(l.sounds) != 1 {
					t.Fatalf("answer sounds at %v ms, want one", l.sounds)
				}
				if after := l.sounds[0] - end; tc.late != (after > 0) || tc.late && (after < 1900 || after > 2900) {
					t.Errorf("the answer sound played %d ms after the reply's end, want about 2 s after it: %v", after, tc.late)
				}
				if got := l.held(); len(got) != 0 {
					t.Errorf("the room heard the answer, and %q still waits", got)
				}
			})
		})
	}
}
