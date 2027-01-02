package voice

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

func decided(id string) meeting.Owner { return meeting.Owner{Kind: meeting.Decided, Session: id} }

func undecided(id string, epoch uint64) meeting.Owner {
	return meeting.Owner{Kind: meeting.Undecided, Session: id, Epoch: epoch}
}

// locked runs f with the loop's lock held, and returns what f panicked with,
// or nil.
func (r *loopRig) locked(f func()) (panicked any) {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	defer func() { panicked = recover() }()
	f()
	return nil
}

// TestAnOwnerIsWhatTheFactsTheLoopGotMakeIt fails if the loop resolves an
// owner other than from the facts it got: a decided owner is itself whatever
// the loop forgot, an undecided one is its epoch's decision once one came and
// itself until then, and an epoch decided twice or no longer kept is a broken
// claim of the stream that panics in tests and, logged, goes to no meeting in
// production.
func TestAnOwnerIsWhatTheFactsTheLoopGotMakeIt(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	resolve := func(t *testing.T, o meeting.Owner) (got meeting.Owner) {
		t.Helper()
		if p := r.locked(func() { got = r.l.resolveLocked(o) }); p != nil {
			t.Fatalf("resolving %+v panicked: %v", o, p)
		}
		return got
	}
	if got := resolve(t, undecided("sess-1", 100)); got != undecided("sess-1", 100) {
		t.Errorf("an epoch with no fact resolved to %+v, want it undecided as it was", got)
	}
	r.l.Apply(meeting.Settled{Session: "sess-2", Epoch: 100, Why: meeting.SettleFailed})
	r.l.Apply(meeting.Settled{Session: "", Epoch: 101, Why: meeting.SettleDropped})
	settledAt := loopBase.Add(3 * time.Second)
	r.l.Apply(meeting.Started{Session: "sess-3", Seq: 2, SettledAt: settledAt, Epochs: []uint64{102}})
	for _, c := range []struct {
		owner meeting.Owner
		want  meeting.Owner
	}{
		{undecided("sess-1", 100), decided("sess-2")},
		{undecided("", 101), decided("")},
		{undecided("sess-2", 102), decided("sess-3")},
		{undecided("", 103), undecided("", 103)},
		{decided("sess-9"), decided("sess-9")},
	} {
		if got := resolve(t, c.owner); got != c.want {
			t.Errorf("%+v resolved to %+v, want %+v", c.owner, got, c.want)
		}
	}
	var d decision
	var ok bool
	r.locked(func() { d, ok = r.l.decisionOfLocked(undecided("", 102)) })
	if !ok || d.session != "sess-3" || !d.started || !d.settledAt.Equal(settledAt) {
		t.Errorf("epoch 102's decision is %+v (%v), want sess-3's start, settled at %v", d, ok, settledAt)
	}
	r.locked(func() { d, ok = r.l.decisionOfLocked(undecided("", 100)) })
	if !ok || d.session != "sess-2" || d.started {
		t.Errorf("epoch 100's decision is %+v (%v), want sess-2's failed end, no start", d, ok)
	}

	t.Run("an epoch decided twice keeps its first fate", func(t *testing.T) {
		p := r.locked(func() { r.l.decideLocked(100, decision{session: "sess-4"}) })
		if p == nil || !strings.Contains(fmt.Sprint(p), "epoch 100 was decided twice") {
			t.Fatalf("a second decision of epoch 100 panicked with %v, want the broken claim named", p)
		}
		r.locked(func() { r.l.faultPanics = false })
		r.l.Apply(meeting.Settled{Session: "sess-4", Epoch: 100, Why: meeting.SettlePaused})
		r.locked(func() { r.l.faultPanics = true })
		if got := resolve(t, undecided("", 100)); got != decided("sess-2") {
			t.Errorf("epoch 100 resolved to %+v after a second decision, want its first, sess-2", got)
		}
		if logs := r.logsNow(); !slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, "epoch 100 was decided twice") }) {
			t.Errorf("the log holds %q, want the second decision logged", logs)
		}
	})

	t.Run("epochs at the end of the counter", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		r.l.Apply(meeting.Started{Session: "sess-6", Seq: 2, SettledAt: settledAt, Epochs: []uint64{math.MaxUint64 - 1, math.MaxUint64}})
		for _, e := range []uint64{math.MaxUint64 - 1, math.MaxUint64} {
			var got meeting.Owner
			if p := r.locked(func() { got = r.l.resolveLocked(undecided("", e)) }); p != nil || got != decided("sess-6") {
				t.Errorf("epoch %d resolved to %+v (panic %v), want sess-6", e, got, p)
			}
		}
	})

	t.Run("an epoch no longer kept goes to no meeting", func(t *testing.T) {
		for e := uint64(1000); e < 1000+epochsKept; e++ {
			r.l.Apply(meeting.Settled{Session: "sess-5", Epoch: e, Why: meeting.SettlePaused})
		}
		if got := resolve(t, undecided("", 1000)); got != decided("sess-5") {
			t.Fatalf("control: epoch 1000 resolved to %+v while kept, want sess-5", got)
		}
		if got := resolve(t, decided("sess-9")); got != decided("sess-9") {
			t.Errorf("a decided owner resolved to %+v once epochs were forgotten, want itself", got)
		}
		var got meeting.Owner
		p := r.locked(func() { got = r.l.resolveLocked(undecided("", 100)) })
		if p == nil || !strings.Contains(fmt.Sprint(p), "epoch 100 is no longer kept") {
			t.Fatalf("a forgotten epoch resolved to %+v with panic %v, want the broken claim named", got, p)
		}
		r.locked(func() { r.l.faultPanics = false })
		got = resolve(t, undecided("", 101))
		r.locked(func() { r.l.faultPanics = true })
		if got != decided("") {
			t.Errorf("a forgotten epoch resolved to %+v in production, want no meeting", got)
		}
		if logs := r.logsNow(); !slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, "epoch 101 is no longer kept") }) {
			t.Errorf("the log holds %q, want the forgotten epoch logged", logs)
		}
		if got := resolve(t, undecided("", 1000+epochsKept)); got != undecided("", 1000+epochsKept) {
			t.Errorf("an epoch after every forgotten one resolved to %+v, want it undecided", got)
		}
	})
}

// TestResolveOwner fails if the resolver gives any owner, of each kind, under
// each fact that can decide an epoch, another owner than the one the table
// gives it: a decided owner is itself under every fact; an undecided one is
// the session of the one fact that named its epoch (a start among several
// epochs, a failed end, a pause, a drop to no meeting), whatever meeting its
// ending named, and itself while none has, also near the end of the counter.
// An owner of no kind panics, naming it: the resolver has no default arm.
func TestResolveOwner(t *testing.T) {
	runParallel(t)
	at := loopBase.Add(time.Second)
	start := func(id string, epochs ...uint64) any {
		return meeting.Started{Session: id, Seq: 2, SettledAt: at, Epochs: epochs}
	}
	settle := func(id string, epoch uint64, why meeting.Why) any {
		return meeting.Settled{Session: id, Epoch: epoch, Why: why}
	}
	const top = math.MaxUint64
	for _, c := range []struct {
		name  string
		facts []any
		owner meeting.Owner
		want  meeting.Owner
	}{
		{"decided, no fact", nil, decided("sess-1"), decided("sess-1")},
		{"decided to no meeting, no fact", nil, decided(""), decided("")},
		{"decided, a start of another meeting", []any{start("sess-2", 7)}, decided("sess-1"), decided("sess-1")},
		{"decided, a failed end of another meeting", []any{settle("sess-2", 7, meeting.SettleFailed)}, decided("sess-1"), decided("sess-1")},
		{"decided, a drop", []any{settle("", 7, meeting.SettleDropped)}, decided("sess-1"), decided("sess-1")},
		{"undecided, no fact", nil, undecided("sess-1", 7), undecided("sess-1", 7)},
		{"undecided, a start of other epochs", []any{start("sess-2", 6, 8)}, undecided("", 7), undecided("", 7)},
		{"undecided, a fact of another epoch", []any{settle("sess-1", 8, meeting.SettleFailed)}, undecided("sess-1", 7), undecided("sess-1", 7)},
		{"undecided, a start of its epoch alone", []any{start("sess-2", 7)}, undecided("sess-1", 7), decided("sess-2")},
		{"undecided, a start of its epoch among others", []any{start("sess-2", 6, 7, 8)}, undecided("", 7), decided("sess-2")},
		{"undecided, a failed end", []any{settle("sess-1", 7, meeting.SettleFailed)}, undecided("sess-1", 7), decided("sess-1")},
		{"undecided, a pause", []any{settle("sess-1", 7, meeting.SettlePaused)}, undecided("", 7), decided("sess-1")},
		{"undecided, a drop", []any{settle("", 7, meeting.SettleDropped)}, undecided("sess-1", 7), decided("")},
		{"undecided, its ending named another meeting", []any{settle("sess-3", 7, meeting.SettleFailed)}, undecided("sess-1", 7), decided("sess-3")},
		{"undecided, a later start of the next epoch", []any{settle("sess-1", 7, meeting.SettleFailed), start("sess-2", 8)}, undecided("sess-1", 7), decided("sess-1")},
		{"undecided, the counter's last epoch", []any{start("sess-6", top-1, top)}, undecided("", top), decided("sess-6")},
		{"undecided, the first epoch after the counter's last", []any{start("sess-6", top-1, top)}, undecided("", 0), undecided("", 0)},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			for _, f := range c.facts {
				r.l.Apply(f)
			}
			var got meeting.Owner
			if p := r.locked(func() { got = r.l.resolveLocked(c.owner) }); p != nil {
				t.Fatalf("resolving %+v panicked: %v", c.owner, p)
			}
			if got != c.want {
				t.Errorf("%+v resolved to %+v, want %+v", c.owner, got, c.want)
			}
		})
	}
	t.Run("undecided, its decision no longer kept, in production", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		for e := uint64(1000); e <= 1000+epochsKept; e++ {
			r.l.Apply(settle("sess-5", e, meeting.SettlePaused))
		}
		var got meeting.Owner
		p := r.locked(func() {
			r.l.faultPanics = false
			got = r.l.resolveLocked(undecided("sess-1", 1000))
		})
		if p != nil || got != decided("") {
			t.Errorf("a forgotten epoch resolved to %+v (panic %v), want no meeting", got, p)
		}
		if p := r.locked(func() { got = r.l.resolveLocked(undecided("sess-1", 1001)) }); p != nil || got != decided("sess-5") {
			t.Errorf("control: the oldest kept epoch resolved to %+v (panic %v), want sess-5", got, p)
		}
	})
	t.Run("an owner of no kind", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		for _, o := range []meeting.Owner{{}, {Kind: meeting.Undecided + 1, Session: "sess-1"}} {
			p := r.locked(func() { r.l.resolveLocked(o) })
			if p == nil || !strings.Contains(fmt.Sprint(p), "an owner of no kind") {
				t.Errorf("resolving %+v panicked with %v, want the owner of no kind named", o, p)
			}
		}
	})
}

// TestTheLoopTakesOnlyTheMeetingFacts fails if Apply takes a value that is
// no meeting fact as though it were one, or runs a barrier's function with
// the loop's lock held, where a barrier that reads the loop would wait for
// itself.
func TestTheLoopTakesOnlyTheMeetingFacts(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	var free bool
	r.l.Apply(meeting.Barrier{Run: func() {
		if free = r.l.mu.TryLock(); free {
			r.l.mu.Unlock()
		}
	}})
	if !free {
		t.Error("a barrier ran with the loop's lock held")
	}
	for _, f := range []any{&meeting.Started{Session: "sess-2"}, "sess-2", nil} {
		func() {
			defer func() {
				if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), "no meeting fact") {
					t.Errorf("Apply(%#v) panicked with %v, want it named no meeting fact", f, p)
				}
			}()
			r.l.Apply(f)
		}()
	}
}

// TestAResultsWordsGoToTheOwnersItsPlacementGives fails if the loop gives a
// word of a result to an owner other than the one its placement gives it:
// the words before the split to one, those from it to the other, a result with
// no timed word to the owner after the split. It also fails if a wake phrase
// is looked for past the words a result has.
func TestAResultsWordsGoToTheOwnersItsPlacementGives(t *testing.T) {
	a, b := decided("sess-1"), undecided("sess-1", 5)
	at := func(s float64) time.Time { return loopBase.Add(time.Duration(s * float64(time.Second))) }
	words := []Word{{Text: "Wispr,", Start: 0, End: 0.25, At: at(1)}, {Text: "what", Start: 0.3, End: 0.5, At: at(1.3)}, {Text: "now?", Start: 0.6, End: 0.9, At: at(1.6)}}
	tr := func(split int) *Transcript {
		return &Transcript{Text: "Wispr, what now?", Words: words, At: at(2), Placement: meeting.Placement{Meeting: a, Before: a, After: b, Split: split}}
	}
	for _, c := range []struct {
		name  string
		t     *Transcript
		from  int
		parts []heardPart
	}{
		{"split after the wake word", tr(1), 0, []heardPart{
			{text: "Wispr,", owner: a, from: at(1), to: at(1.25)},
			{text: "what now?", owner: b, from: at(1.3), to: at(1.6).Add(300 * time.Millisecond)},
		}},
		{"split before every word", tr(0), 0, []heardPart{{text: "Wispr, what now?", owner: b, from: at(1), to: at(1.9)}}},
		{"split past every word", tr(3), 0, []heardPart{{text: "Wispr, what now?", owner: a, from: at(1), to: at(1.9)}}},
		{"split before the words taken", tr(1), 1, []heardPart{{text: "what now?", owner: b, from: at(1.3), to: at(1.9)}}},
		{"no timed word", &Transcript{Text: "Wispr, what now?", At: at(2), Placement: meeting.Placement{Meeting: a, Before: a, After: b}}, 0, []heardPart{{text: "Wispr, what now?", owner: b, from: at(2), to: at(2)}}},
	} {
		text := c.t.Text
		if c.from > 0 {
			text = "what now?"
		}
		if got := partsOf(c.t, c.from, text); !slices.EqualFunc(got, c.parts, func(x, y heardPart) bool {
			return x.text == y.text && x.owner == y.owner && x.from.Equal(y.from) && x.to.Equal(y.to)
		}) {
			t.Errorf("%s: the parts are %+v, want %+v", c.name, got, c.parts)
		}
	}
	text, from, to := joinParts([]heardPart{{text: "what now?", from: at(1.3), to: at(1.9)}, {text: "Wispr,", from: at(1), to: at(1.25)}})
	if text != "what now? Wispr," || !from.Equal(at(1)) || !to.Equal(at(1.9)) {
		t.Errorf("joined parts are %q from %v to %v, want both texts from the first word's start to the last's end", text, from, to)
	}
	short := &Transcript{Text: "so Ghost Wispr, what now?", Words: words[:2]}
	if i := wakeIndex(short, transcript.Match{Phrase: "Ghost Wispr", Rest: "what now?"}); i != 0 {
		t.Errorf("the wake phrase of a result with fewer words than its text was looked for at word %d, want 0", i)
	}
	if i := wakeIndex(tr(0), transcript.Match{Phrase: "what", Rest: "now?"}); i != 1 {
		t.Errorf("control: the wake phrase was found at word %d, want 1", i)
	}
}

// TestTwoOwnersAreOneMeetingsOnlyByTheirFate fails if the loop counts two
// owners as one meeting's when their fates differ, or as two when they are
// one: decided to one meeting, or undecided in one epoch. It also fails if a
// part counts as an exchange's other than by the meeting it went to, or, while
// undecided, by the meeting of the ending that may still take it.
func TestTwoOwnersAreOneMeetingsOnlyByTheirFate(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.l.Apply(meeting.Settled{Session: "sess-1", Epoch: 7, Why: meeting.SettleFailed})
	for _, c := range []struct {
		a, b meeting.Owner
		same bool
	}{
		{decided("sess-1"), decided("sess-1"), true},
		{decided("sess-1"), decided("sess-2"), false},
		{decided(""), decided(""), true},
		{undecided("", 8), undecided("sess-1", 8), true},
		{undecided("", 8), undecided("", 9), false},
		{decided("sess-1"), undecided("sess-1", 8), false},
		{undecided("sess-1", 8), decided("sess-1"), false},
		{undecided("", 7), decided("sess-1"), true},
		{decided("sess-1"), undecided("", 7), true},
		{undecided("", 7), undecided("", 8), false},
	} {
		var got bool
		r.locked(func() { got = r.l.sameMeetingLocked(c.a, c.b) })
		if got != c.same {
			t.Errorf("one meeting's %+v and %+v: %v, want %v", c.a, c.b, got, c.same)
		}
	}
	for _, c := range []struct {
		exchange, part meeting.Owner
		of             bool
	}{
		{decided("sess-1"), decided("sess-1"), true},
		{decided("sess-1"), decided("sess-2"), false},
		{undecided("", 8), decided("sess-1"), false},
		{decided("sess-1"), undecided("sess-1", 8), true},  // said while sess-1 was saved
		{decided("sess-1"), undecided("sess-2", 8), false}, // another meeting's ending
		{decided("sess-1"), undecided("", 8), false},       // no ending may take it
		{decided(""), undecided("", 8), false},
		{undecided("", 8), undecided("sess-1", 8), true},
		{undecided("", 8), undecided("", 9), false},
		{decided("sess-1"), undecided("", 7), true}, // decided since into sess-1
	} {
		var got bool
		r.locked(func() { got = r.l.partOfLocked(c.exchange, c.part) })
		if got != c.of {
			t.Errorf("a part of %+v in an exchange of %+v: %v, want %v", c.part, c.exchange, got, c.of)
		}
	}
}

// TestAResultJoinsOnlyAnExchangeOfItsMeeting fails if a result joins the open
// exchange of another meeting, or an undecided one of its own epoch does not.
// A decided result that meets an open exchange of another meeting is a broken
// claim of the stream: that meeting's start ended the exchange first, so it
// panics, naming both.
func TestAResultJoinsOnlyAnExchangeOfItsMeeting(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	for _, c := range []struct {
		result, exchange meeting.Owner
		joins            bool
		panics           string
	}{
		{decided("sess-1"), decided("sess-1"), true, ""},
		{undecided("", 8), undecided("sess-1", 8), true, ""},
		{undecided("", 8), undecided("", 9), false, ""},
		{undecided("sess-1", 8), decided("sess-1"), false, ""},
		{decided("sess-2"), decided("sess-1"), false, `a result of meeting decided "sess-2" met the open exchange of meeting decided "sess-1"`},
		{decided("sess-1"), undecided("sess-1", 8), false, `a result of meeting decided "sess-1" met the open exchange of meeting undecided "sess-1" epoch 8`},
	} {
		var got bool
		p := r.locked(func() {
			got = r.l.joinsLocked(&loopExchange{meeting: c.exchange}, &meeting.Placement{Meeting: c.result, Before: c.result, After: c.result})
		})
		if c.panics != "" {
			if p == nil || !strings.Contains(fmt.Sprint(p), c.panics) {
				t.Errorf("a result of %+v at an exchange of %+v panicked with %v, want %q", c.result, c.exchange, p, c.panics)
			}
			continue
		}
		if p != nil || got != c.joins {
			t.Errorf("a result of %+v at an exchange of %+v joins %v (panic %v), want %v", c.result, c.exchange, got, p, c.joins)
		}
	}
}

// TestWordsAreDroppedOnlyByADecisionOfTheirMeeting fails if the loop drops
// words for any reason but one its facts and notices gave their meeting: no
// meeting stores them, their meeting was deleted, or their lines were deleted
// or lost, the span reaching the words at either edge. Words not yet decided
// are dropped for none of these, whatever the meeting that may take them.
func TestWordsAreDroppedOnlyByADecisionOfTheirMeeting(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	at := func(s float64) time.Time { return loopBase.Add(time.Duration(s * float64(time.Second))) }
	r.l.SessionsDeleted([]string{"sess-d"})
	r.l.SegmentsDeleted("sess-e", []meeting.Span{{From: at(10), To: at(20)}})
	r.lost("sess-l", meeting.Span{From: at(10), To: at(20)})
	r.l.Apply(meeting.Settled{Session: "sess-e", Epoch: 7, Why: meeting.SettleFailed})
	for _, c := range []struct {
		owner    meeting.Owner
		from, to float64
		want     string
	}{
		{decided(""), 0, 1, refusedUnbound},
		{decided("sess-d"), 0, 1, refusedDeleted},
		{decided("sess-e"), 12, 13, refusedErased},
		{decided("sess-e"), 5, 10, refusedErased},  // ends at the span's start
		{decided("sess-e"), 20, 25, refusedErased}, // starts at its end
		{decided("sess-e"), 5, 9.9, ""},            // before it
		{decided("sess-e"), 20.1, 25, ""},          // after it
		{undecided("", 7), 12, 13, refusedErased},  // decided into sess-e since
		{decided("sess-l"), 12, 13, refusedLost},   //
		{decided("sess-l"), 20.5, 21, refusedLost}, // a lost span is widened as the store widens an erased one
		{decided("sess-l"), 8.5, 9.5, refusedLost}, //
		{decided("sess-l"), 21.5, 22, ""},          //
		{decided("sess-1"), 12, 13, ""},            // another meeting's spans
		{undecided("sess-d", 8), 12, 13, ""},       // not decided yet
		{undecided("sess-e", 8), 12, 13, ""},       //
	} {
		var got string
		r.locked(func() { got = r.l.dropReasonLocked(c.owner, at(c.from), at(c.to)) })
		if got != c.want {
			t.Errorf("words of %+v from %vs to %vs: dropped for %q, want %q", c.owner, c.from, c.to, got, c.want)
		}
	}
	r.l.SegmentsDeleted("sess-f", []meeting.Span{{To: at(20)}})
	var got string
	r.locked(func() { got = r.l.dropReasonLocked(decided("sess-f"), at(-3600), at(-3599)) })
	if got != refusedErased {
		t.Errorf("words before a span with no start were dropped for %q, want %q", got, refusedErased)
	}
}
