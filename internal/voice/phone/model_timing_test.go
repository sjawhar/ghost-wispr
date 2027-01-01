package phone

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The timing family of the model test (model_core_test.go), for Sol's
// eleventh review, findings 2, 3, 8, 9, 14 and 16. A world is one call
// whose page is a scripted r12Page: the world proposes a write and plays
// its prompt clip frame by frame, plays outcome notes' lines the same
// way, renders the page in 10 ms units (with underruns and pauses),
// flushes and closes the stream, changes and reads the audio route, has
// Sami speak over a clip or answer it, runs the clip's heard check and
// mark through the round's adapter (round12_timing_adapter_test.go), and
// holds the drain of his answers at the hook timing.drain until a step
// releases it. Each line meets at most one event that may break it (its
// plan, r12Plan), at the point of its play where that event tests a
// finding, so that most lines play far enough to be checked. It records the ground truth as it goes: when each frame
// was rendered, with the true output latency then, the stream's flushes
// and closes, the route's changes and readings, and what Sami said when.
// The invariants check the program's audit and notes against that truth,
// never against the program's own account of it:
//
//	M1  a prompt clip is marked heard only when it played whole in one
//	    stream, with its line still on and the route it came up on, and
//	    no speech of Sami's over it (findings 2, 3 and 8);
//	M2  in confirm mode a yes commits only when it began at or after E
//	    and the highest T of its route's readings (finding 14);
//	M3  no answer is decided while an older one waits to be judged
//	    (finding 9);
//	M7  an outcome note is settled only when its line played whole in one
//	    stream, with its line still on and no change or reading of the
//	    route while it played (findings 3, 8 and 16);
//	M0  the call's drains settle after each step.

// r12Pinned are seeds that failed on the call of round 11, one or more
// for each finding; TestModelTiming runs them first: 220 and 449 (finding
// 2, M1), 62 (finding 3, M1) and 3 (finding 3, M7), 215 and 8 (finding 8,
// M1), 94 (finding 9, M3), 458 and 989 (finding 14, M2), and 9 (finding
// 16, M7).
var r12Pinned = []int{220, 449, 62, 3, 215, 8, 94, 458, 989, 9}

// TestModelTiming runs the timing family over the pinned seeds, then over
// 200 more (MODEL_SEED, MODEL_SEEDS choose others).
func TestModelTiming(t *testing.T) {
	restore := setModelHandler("timing.", r12Hook)
	defer restore()
	fam := r12Family()
	for _, seed := range r12Pinned {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) { runModelSeed(t, fam, seed) })
	}
	runModel(t, fam, 200)
}

// TestModelTimingLong runs the timing family over 2000 seeds when
// MODEL_LONG is 1.
func TestModelTimingLong(t *testing.T) {
	if os.Getenv("MODEL_LONG") != "1" {
		t.Skip("the long run of the timing model: MODEL_LONG=1")
	}
	restore := setModelHandler("timing.", r12Hook)
	defer restore()
	runModel(t, r12Family(), 2000)
}

// r12Comment is a comment a model world proposes. Its proposals all sound
// alike and do the same, so none is refused as sounding like another that
// does something else.
func r12Comment() *act {
	return &act{Kind: "comment", Title: "An ask", Summary: "comment", Sentence: "Ready to post this comment.",
		send: func(context.Context) error { return nil }}
}

// r12Propose has the voice of call c propose a, in its function call id,
// and returns the act, or "" when nothing was proposed.
func r12Propose(c *Call, id string, a *act) string {
	ctx := context.WithValue(c.ctx, callRefKey{}, callRef{conv: c.fc.key, id: id})
	return actOf(c.cfg.Functions.propose(ctx, &tools.Call{ID: id, Name: "comment"}, a))
}

// r12Lead is the silent frames a world's line begins with.
const r12Lead = 5

// r12Frame is one frame of a line: 10 ms.
const r12Frame = 10 * time.Millisecond

// r12Plan is what may break a line as it plays, chosen when it begins:
// each line meets at most one such event, at the point of its play where
// it tests a finding.
type r12Plan int

const (
	r12PlanClean         r12Plan = iota
	r12PlanOver                  // Sami speaks as the clip's first loud frame waits to render
	r12PlanPause                 // the page pauses while the line plays
	r12PlanFlushMid              // the stream flushes after its first loud frame rendered
	r12PlanFlushLate             // the stream flushes after its check, or after all of it rendered
	r12PlanCloseLate             // the stream closes idle then
	r12PlanDeadlineEarly         // its deadline passes while it plays
	r12PlanDeadlineLate          // its deadline passes after its check, or after all of it rendered
	r12PlanLateMark              // the prompt's mark waits for an answer heard and one still said
	r12PlanReading               // the route's latencies are read again while it plays
	r12PlanSink                  // the sink changes while it plays
	r12PlanSinkLate              // the sink changes after all of it rendered
)

// r12Plans are the plans of prompt clips and of notes' lines, and their
// weights.
var r12Plans = map[string][]struct {
	plan   r12Plan
	weight int
}{
	"prompt": {{r12PlanClean, 25}, {r12PlanOver, 15}, {r12PlanPause, 10}, {r12PlanFlushMid, 10}, {r12PlanFlushLate, 5}, {r12PlanCloseLate, 5},
		{r12PlanDeadlineEarly, 3}, {r12PlanDeadlineLate, 10}, {r12PlanLateMark, 15}, {r12PlanSink, 2}},
	"note": {{r12PlanClean, 25}, {r12PlanPause, 5}, {r12PlanFlushMid, 10}, {r12PlanFlushLate, 5}, {r12PlanCloseLate, 5}, {r12PlanDeadlineLate, 10},
		{r12PlanReading, 20}, {r12PlanSink, 10}, {r12PlanSinkLate, 10}},
}

// r12PlanOf chooses the plan of a line of kind.
func r12PlanOf(kind string, rng *rand.Rand) r12Plan {
	total := 0
	for _, p := range r12Plans[kind] {
		total += p.weight
	}
	k := rng.IntN(total)
	for _, p := range r12Plans[kind] {
		if k < p.weight {
			return p.plan
		}
		k -= p.weight
	}
	return r12PlanClean
}

// r12Worlds is the world the hook points go to (r12Hook): the one a seed
// runs now.
var r12Worlds struct {
	sync.Mutex
	cur *r12World
}

// r12Hook takes the call's hook points for the world a seed runs now.
func r12Hook(point string) {
	r12Worlds.Lock()
	w := r12Worlds.cur
	r12Worlds.Unlock()
	if w != nil {
		w.hook(point)
	}
}

// r12Line is a line the world plays: a prompt clip or a note's line, its
// frames, where it is, and the truth of how they played.
type r12Line struct {
	kind   string // "prompt" or "note"
	id     string // the act or the note
	ctx    context.Context
	cancel context.CancelFunc
	frames int
	// written is the next frame to write; first and last are when the
	// stream took its first loud frame and its last frame, firstGen the
	// page's generation then, breaks the world's flushes and closes then.
	written     int
	first, last time.Time
	firstGen    int64
	breaks      int64
	begin       r12Begin
	gens, moves int // the world's route changes, and readings too, at its start
	// For each frame: rendered, when (page seconds), in which generation,
	// with what true output latency, and with what latency the page
	// stamped its reports.
	rendered  []bool
	renderAt  []float64
	renderGen []int64
	lat, out  []float64
	// Where the last frame was rendered, and the audible time the page's
	// first report past it gave (E).
	lastDone         bool
	lastGen, lastEnd int64
	eRep             float64
	eRepOK           bool
	checked, cut     bool
	place            r12Place
	// plan is what may break it, and broken is set once that happened.
	// With r12PlanOver, no frame is written after its first loud frame
	// until the page's clock passes holdUntil, 150 ms after that frame
	// rendered: the page underruns just after the clip's opening.
	plan      r12Plan
	broken    bool
	holdUntil float64
	// firstKey is the page's generation and place of its first loud
	// frame's write.
	firstKey [2]int64
}

// allRendered reports whether each frame of line l was rendered.
func (l *r12Line) allRendered() bool { return !slices.Contains(l.rendered, false) }

// playing reports whether line l's first loud frame was rendered and not
// all of it.
func (l *r12Line) playing() bool { return l.rendered[r12Lead] && !l.allRendered() }

// late reports whether line l is past its play: a prompt clip that
// passed its check, or a note's line that rendered whole and was
// reported.
func (l *r12Line) late() bool {
	if l.kind == "prompt" {
		return l.checked
	}
	return l.eRepOK && l.allRendered()
}

// planned reports whether line l, with plan p, may meet its event now.
func (w *r12World) planned(p r12Plan, now bool) bool {
	l := w.line
	return w.on() && l != nil && l.plan == p && !l.broken && !l.cut && now
}

// r12FrameRef is a frame of a line.
type r12FrameRef struct {
	line *r12Line
	idx  int
}

// r12Say is what Sami said: its words from start to end, the speech the
// microphone holds of it from start to spoke (voiced), and the act
// pending when it was delivered.
type r12Say struct {
	text              string
	start, end, spoke time.Duration
	voiced            bool
	delivered         bool
	act               string
}

// r12MarkStep is a mark step: the line it marked, and why the truth says it
// was not heard ("" when it was).
type r12MarkStep struct {
	id, truth string
}

// r12Inject has the route's input latency read by over the highest
// reading of act's route at the next commit: one a release step sets
// (r12World.inject), or one planned for some proposals (r12World.raise),
// once a deliver step armed it (armRaise).
type r12Inject struct {
	act   string
	by    float64
	armed bool
}

// r12World is one seed's world.
type r12World struct {
	t     *testing.T
	mode  PostMode
	f     *Functions
	c     *Call
	s     *Speaker
	pg    *r12Page
	audit *Audit
	seen  int
	steps int

	micFed   time.Duration
	spans    [][2]time.Duration
	trueLat  float64
	pgOut    float64
	routeOut float64
	outputOK bool
	changing bool
	outs     int
	gens     int
	drops    int64
	paused   bool
	ended    bool

	frameAt map[[2]int64]r12FrameRef
	line    *r12Line
	act     string
	nActs   int
	nNotes  int
	eRep    map[string]float64
	says    []*r12Say
	lastSay time.Duration

	notes       map[string]bool
	marking     *r12MarkStep
	noteMarking *r12MarkStep
	v1, v2, v7  string

	// Shared with the hook points, under mu.
	mu       sync.Mutex
	cond     *sync.Cond
	live     int
	waiting  int
	gate     chan struct{}
	closed   bool
	settles  int
	lateFor  int
	stuck    string
	m3       string
	inject   *r12Inject
	raise    *r12Inject
	input    float64
	moves    int
	readings map[string][]pageRoute
}

// r12Family is the timing family.
func r12Family() modelFamily[*r12World] {
	return modelFamily[*r12World]{
		name:   "timing",
		steps:  400,
		setup:  r12Setup,
		settle: (*r12World).settle,
		done:   (*r12World).done,
		events: []modelEvent[*r12World]{
			{"propose", 6, (*r12World).canPropose, (*r12World).propose},
			{"note", 3, (*r12World).canNote, (*r12World).note},
			{"write", 60, (*r12World).canWrite, (*r12World).write},
			{"render", 60, (*r12World).on, (*r12World).render},
			{"pause", 10, (*r12World).canPause, (*r12World).pause},
			{"resume", 6, func(w *r12World) bool { return w.on() && w.paused }, (*r12World).pause},
			{"flush", 20, (*r12World).canFlush, (*r12World).flush},
			{"close", 1, func(w *r12World) bool { return w.on() && w.line == nil }, (*r12World).closeStream},
			{"closeLate", 20, (*r12World).canCloseLate, (*r12World).closeStream},
			{"deadline", 20, (*r12World).canDeadline, (*r12World).deadline},
			{"check", 8, (*r12World).canCheck, (*r12World).check},
			{"mark", 8, (*r12World).canMark, (*r12World).mark},
			{"noteMark", 8, (*r12World).canNoteMark, (*r12World).noteMark},
			{"say", 6, (*r12World).canSay, (*r12World).say},
			{"sayOver", 30, (*r12World).canSayOver, (*r12World).sayOver},
			{"deliver", 10, (*r12World).canDeliver, (*r12World).deliver},
			{"release", 8, func(w *r12World) bool { return w.waitingNow() > 0 }, (*r12World).release},
			{"reading", 3, (*r12World).canRead, (*r12World).reading},
			{"noteReading", 20, (*r12World).canNoteRead, (*r12World).reading},
			{"sink", 1, func(w *r12World) bool { return w.on() && !w.changing && w.line == nil }, (*r12World).sink},
			{"lineSink", 20, (*r12World).canLineSink, (*r12World).sink},
			{"routeReport", 10, func(w *r12World) bool { return w.on() && w.changing }, (*r12World).routeReport},
			{"hangup", 1, func(w *r12World) bool { return w.on() && w.steps > 300 }, (*r12World).hangup},
		},
		invs: []modelInvariant[*r12World]{
			{"M0 the call settles", func(w *r12World) string { return w.stuck }},
			{"M1 a prompt clip is marked heard only as it played", func(w *r12World) string { return w.v1 }},
			{"M2 a yes commits only past E and the highest T of its route's readings", func(w *r12World) string { return w.v2 }},
			{"M3 no answer is decided while an older one waits", func(w *r12World) string {
				w.mu.Lock()
				defer w.mu.Unlock()
				return w.m3
			}},
			{"M7 a note is settled only as its line played", func(w *r12World) string { return w.v7 }},
		},
	}
}

// r12Setup makes a seed's world: a call in confirm or at-once mode on a
// live route whose page stamps its reports with an output latency of 20
// ms, or reports none, with 2 s of silence on the microphone.
func r12Setup(t *testing.T, rng *rand.Rand) *r12World {
	noop := func(string, ...any) {}
	audit, err := OpenAudit("", noop)
	if err != nil {
		t.Fatal(err)
	}
	mode := PostConfirm
	if rng.IntN(2) == 0 {
		mode = PostAtOnce
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch("http://127.0.0.1:1", "token", nil), Audit: audit, QueueWait: time.Hour,
		Mode: mode, Outcomes: testOutcomes(), Logf: noop})
	pg := &r12Page{now: 2}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: newFakeConv()}, Functions: f, Audit: audit,
		Send: pg.send, SessionID: "test", Logf: noop})
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	// The world plays each note's line itself: the call's own listener
	// would settle a silent line at once.
	c.remove()
	w := &r12World{t: t, mode: mode, f: f, c: c, s: c.Speaker(), pg: pg, audit: audit, trueLat: 0.02, input: 0.1,
		frameAt: map[[2]int64]r12FrameRef{}, eRep: map[string]float64{}, notes: map[string]bool{}, lastSay: -time.Hour,
		gate: make(chan struct{}), lateFor: -1, readings: map[string][]pageRoute{}}
	w.cond = sync.NewCond(&w.mu)
	r := &routeReport{InputID: "mic", OutputID: "speaker", Live: true, Input: new(0.1)}
	if rng.IntN(2) == 0 {
		r.Output = new(0.02)
		w.outputOK, w.pgOut, w.routeOut = true, 0.02, 0.02
	}
	pg.mu.Lock()
	pg.sp, pg.out = w.s, w.pgOut
	pg.onRender, pg.onReport = w.rendered, w.reported
	pg.mu.Unlock()
	c.Route(r)
	r12Mic(c.micRuns, 0, 2*time.Second)
	w.micFed = 2 * time.Second
	r12Worlds.Lock()
	r12Worlds.cur = w
	r12Worlds.Unlock()
	return w
}

// hook takes a hook point of the call: a drain of its answers begins
// (spawn), is about to judge one (held until a release step), ends
// (idle); a decision is made (commit), where a reading the release step
// set is given. A point from another test's goroutine finds no drain of
// this world's and changes nothing.
func (w *r12World) hook(point string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.cond.Broadcast()
	switch point {
	case "timing.drain.spawn":
		w.live++
	case "timing.drain":
		if w.closed {
			return
		}
		w.waiting++
		gate := w.gate
		w.cond.Broadcast()
		w.mu.Unlock()
		<-gate
		w.mu.Lock()
		w.waiting--
	case "timing.drain.idle":
		if w.live > 0 {
			w.live--
		}
	case "timing.commit":
		if w.waiting > 0 && w.m3 == "" {
			w.m3 = fmt.Sprintf("an answer was decided while %d older answers waited to be judged", w.waiting)
		}
		in := w.inject
		w.inject = nil
		if in == nil && w.raise != nil && w.raise.armed {
			in, w.raise = w.raise, nil
		}
		if in == nil {
			return
		}
		// The input latency reads by over the highest reading of the
		// act's route.
		var most time.Duration
		for _, r := range w.readings[in.act] {
			most = max(most, r.input)
		}
		input := most.Seconds() + in.by
		if input > 0.25 {
			return
		}
		w.input = input
		w.mu.Unlock()
		w.c.Latency(new(input), nil, nil)
		r, ok := w.c.routeNow()
		w.mu.Lock()
		w.moves++
		if ok {
			w.readings[in.act] = append(w.readings[in.act], r)
		}
	}
}

// settle waits until each drain of the call's answers ended or waits at
// the hook, at most 3 s, then reads what the step did.
func (w *r12World) settle() {
	w.steps++
	w.mu.Lock()
	w.settles++
	n := w.settles
	timer := time.AfterFunc(3*time.Second, func() {
		w.mu.Lock()
		w.lateFor = n
		w.cond.Broadcast()
		w.mu.Unlock()
	})
	for w.live != w.waiting && w.lateFor != n {
		w.cond.Wait()
	}
	if w.live != w.waiting && w.stuck == "" {
		w.stuck = fmt.Sprintf("3 s after the step, %d drains of the call's answers ran and %d waited at the hook", w.live, w.waiting)
	}
	w.inject = nil
	w.mu.Unlock()
	timer.Stop()
	w.scan()
}

// done ends the world: the drains go on, the call and the functions close.
func (w *r12World) done() {
	if w.line != nil {
		w.line.cancel()
	}
	w.mu.Lock()
	w.closed = true
	close(w.gate)
	w.mu.Unlock()
	if !w.ended {
		w.c.Close()
	}
	w.mu.Lock()
	w.settles++
	n := w.settles
	timer := time.AfterFunc(3*time.Second, func() {
		w.mu.Lock()
		w.lateFor = n
		w.cond.Broadcast()
		w.mu.Unlock()
	})
	for w.live > 0 && w.lateFor != n {
		w.cond.Wait()
	}
	w.mu.Unlock()
	timer.Stop()
	w.f.Close()
	r12Worlds.Lock()
	if r12Worlds.cur == w {
		r12Worlds.cur = nil
	}
	r12Worlds.Unlock()
}

// on reports whether the call is up.
func (w *r12World) on() bool { return !w.ended }

// waitingNow is how many drains wait at the hook.
func (w *r12World) waitingNow() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.waiting
}

// movesNow is how many times the world changed or read the route.
func (w *r12World) movesNow() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.moves
}

// pending reports whether the act the world proposed last still waits.
func (w *r12World) pending() bool {
	return w.act != "" && w.f.ActState(w.act) == StateProposed
}

// now is the page's clock, as a duration.
func (w *r12World) now() time.Duration { return r12Sec(w.pg.clock()) }

// r12PageTime is sec seconds as the program takes a page's stamp
// (pageAt).
func r12PageTime(sec float64) time.Duration { return time.Duration(sec * float64(time.Second)) }

// r12Ceil is d rounded up to a microphone frame.
func r12Ceil(d time.Duration) time.Duration {
	return (d + micFrameTime - 1).Truncate(micFrameTime)
}

func (w *r12World) canPropose() bool {
	return w.on() && w.line == nil && !w.changing && !w.pending() && w.waitingNow() == 0
}

// propose has the voice propose a comment, and its clip come up to play.
func (w *r12World) propose(rng *rand.Rand) string {
	w.nActs++
	a := r12Propose(w.c, fmt.Sprintf("m%d", w.nActs), r12Comment())
	if a == "" {
		return "nothing was proposed"
	}
	w.act = a
	w.mu.Lock()
	w.raise = nil
	if w.mode == PostConfirm && !w.outputOK && rng.IntN(2) == 0 {
		w.raise = &r12Inject{act: a}
	}
	w.mu.Unlock()
	if line := w.f.routeStart(w.c.fc.key, a); line != "" {
		return a + ": its clip came up to play on no route"
	}
	r, _ := w.c.routeNow()
	w.mu.Lock()
	w.readings[a] = []pageRoute{r}
	w.mu.Unlock()
	n := 20 + rng.IntN(41)
	w.begin("prompt", a, r12Lead+n, rng)
	return fmt.Sprintf("%s in %s mode, a clip of %d loud frames, plan %d", a, w.mode, n, w.line.plan)
}

func (w *r12World) canNote() bool {
	if !w.on() || w.line != nil || len(w.notes) >= 3 {
		return false
	}
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	return len(w.f.pending) < 12
}

// note has the functions send an outcome note, the page acknowledge it,
// and its line begin.
func (w *r12World) note(rng *rand.Rand) string {
	w.nNotes++
	n := &Note{Kind: "undone", Act: fmt.Sprintf("x%d", w.nNotes), Title: "An ask", Text: "the proposed comment was not sent"}
	w.f.note(n)
	if n.ID == "" {
		return "no note was kept"
	}
	w.f.Ack(n.ID)
	w.notes[n.ID] = true
	n2 := 10 + rng.IntN(31)
	w.begin("note", n.ID, r12Lead+n2, rng)
	return fmt.Sprintf("note %s, a line of %d loud frames, plan %d", n.ID, n2, w.line.plan)
}

// begin begins a line, and chooses its plan.
func (w *r12World) begin(kind, id string, frames int, rng *rand.Rand) {
	ctx, cancel := context.WithCancel(w.c.ctx)
	w.line = &r12Line{kind: kind, id: id, ctx: ctx, cancel: cancel, frames: frames, plan: r12PlanOf(kind, rng), begin: r12LineBegin(w.c), gens: w.gens,
		moves: w.movesNow(), rendered: make([]bool, frames), renderAt: make([]float64, frames), renderGen: make([]int64, frames),
		lat: make([]float64, frames), out: make([]float64, frames)}
}

func (w *r12World) canWrite() bool {
	l := w.line
	if !w.on() || l == nil || l.cut || l.written >= l.frames {
		return false
	}
	if l.plan == r12PlanOver && l.written > r12Lead && (!l.rendered[r12Lead] || w.pg.clock() < l.holdUntil) {
		return false
	}
	d, _ := w.s.Delay()
	return d+r12Frame <= speakerHold
}

// write has the stream take the line's next frame.
func (w *r12World) write(*rand.Rand) string {
	l := w.line
	k := l.written
	w.pg.mu.Lock()
	key := [2]int64{w.pg.gen, w.pg.received}
	w.pg.mu.Unlock()
	w.frameAt[key] = r12FrameRef{l, k}
	first, last := r12Write(w.t, w.s, 1, k >= r12Lead)
	if k == r12Lead {
		l.first, l.firstGen, l.breaks, l.firstKey = first, key[0], w.drops, key
	}
	if k == l.frames-1 {
		l.last = last
	}
	l.written++
	return fmt.Sprintf("frame %d of %d of %s, in generation %d", k, l.frames, l.id, key[0])
}

// rendered takes a unit the page rendered (r12Page.onRender, under its
// lock).
func (w *r12World) rendered(gen, from int64, at float64) {
	ref, ok := w.frameAt[[2]int64{gen, from}]
	if !ok || ref.line != w.line {
		return
	}
	l, k := ref.line, ref.idx
	l.rendered[k], l.renderAt[k], l.renderGen[k], l.lat[k], l.out[k] = true, at, gen, w.trueLat, w.pgOut
	if k == r12Lead && l.plan == r12PlanOver {
		l.holdUntil = at + 0.15
	}
	if k == l.frames-1 {
		l.lastDone, l.lastGen, l.lastEnd = true, gen, from+speakerFrame
	}
}

// reported takes a report of the page's (r12Page.onReport): the first
// past the line's last frame gives its E.
func (w *r12World) reported(gen, frames int64, at float64) {
	l := w.line
	if l == nil || !l.lastDone || l.eRepOK || gen != l.lastGen || frames < l.lastEnd {
		return
	}
	l.eRep, l.eRepOK = at, true
}

// render has the page render 1 to 8 units, and the microphone take its
// frames through the page's clock.
func (w *r12World) render(rng *rand.Rand) string {
	n := 1 + rng.IntN(8)
	w.pg.render(n)
	if to := w.now().Truncate(micFrameTime); to > w.micFed {
		r12Mic(w.c.micRuns, w.micFed, to, w.spans...)
		w.micFed = to
	}
	return fmt.Sprintf("%d units, the page's clock at %.3f s", n, w.pg.clock())
}

func (w *r12World) canPause() bool {
	return !w.paused && w.planned(r12PlanPause, w.line != nil && w.line.written > r12Lead && !w.line.allRendered())
}

func (w *r12World) canFlush() bool {
	l := w.line
	return l != nil && (w.planned(r12PlanFlushMid, l.playing()) || w.planned(r12PlanFlushLate, l.late()))
}

func (w *r12World) canCloseLate() bool {
	l := w.line
	return l != nil && w.planned(r12PlanCloseLate, l.late() && l.written == l.frames)
}

func (w *r12World) canDeadline() bool {
	l := w.line
	return l != nil && (w.planned(r12PlanDeadlineEarly, l.written > r12Lead && !l.checked) || w.planned(r12PlanDeadlineLate, l.late()))
}

func (w *r12World) canRead() bool {
	return w.on() && !w.changing && (w.line == nil || w.line.kind == "prompt")
}

func (w *r12World) canNoteRead() bool {
	return !w.changing && w.line != nil && w.planned(r12PlanReading, w.line.playing())
}

func (w *r12World) canLineSink() bool {
	l := w.line
	return !w.changing && l != nil && (w.planned(r12PlanSink, l.playing()) || w.planned(r12PlanSinkLate, l.kind == "note" && l.late()))
}

// breaks marks the line's planned event as met when it is one of plans.
func (w *r12World) breaks(plans ...r12Plan) {
	if l := w.line; l != nil && slices.Contains(plans, l.plan) {
		l.broken = true
	}
}

// pause has the page pause its playback, or resume it.
func (w *r12World) pause(*rand.Rand) string {
	w.breaks(r12PlanPause)
	w.paused = !w.paused
	w.pg.mu.Lock()
	w.pg.paused = w.paused
	w.pg.mu.Unlock()
	w.s.Pause(w.paused)
	return fmt.Sprintf("paused %t", w.paused)
}

// flush flushes the stream; the line's frames the page did not render
// are written again.
func (w *r12World) flush(*rand.Rand) string {
	w.breaks(r12PlanFlushMid, r12PlanFlushLate)
	if _, err := w.s.Drop(); err != nil {
		w.t.Fatalf("the flush: %v", err)
	}
	w.drops++
	w.paused = false
	l := w.line
	if l.cut {
		return "the stream flushed"
	}
	k := slices.Index(l.rendered, false)
	if k < 0 {
		k = l.frames
	}
	l.written = min(l.written, k)
	return fmt.Sprintf("the stream flushed; %s goes on from frame %d", l.id, l.written)
}

// closeStream closes the stream, as the Output does when idle, and opens
// the next.
func (w *r12World) closeStream(*rand.Rand) string {
	w.breaks(r12PlanCloseLate)
	if err := w.s.Close(); err != nil {
		w.t.Fatalf("the stream's close: %v", err)
	}
	w.s.reopen()
	w.drops++
	w.paused = false
	return "the stream closed and opened again"
}

// deadline has the line's deadline pass: its context ends. A prompt clip
// not checked yet is lost, and a line that cannot be placed ends; one
// that was checked or placed waits for its mark.
func (w *r12World) deadline(*rand.Rand) string {
	w.breaks(r12PlanDeadlineEarly, r12PlanDeadlineLate)
	l := w.line
	l.cut = true
	l.cancel()
	if l.late() {
		return l.id + "'s deadline passed; it waits for its mark"
	}
	if l.kind == "prompt" {
		w.c.clipLost(l.id, clipProposal, "the prompt's deadline passed")
	}
	w.line = nil
	return l.id + "'s deadline passed; its line ended"
}

func (w *r12World) canCheck() bool {
	l := w.line
	return w.on() && l != nil && l.kind == "prompt" && !l.checked && !l.cut && l.eRepOK && l.allRendered() &&
		w.now() >= r12PageTime(l.eRep)+time.Second
}

// check runs the prompt clip's heard check.
func (w *r12World) check(*rand.Rand) string {
	l := w.line
	pl := r12PlaceAt(w.s, l.first, l.last)
	why := "its place is not known"
	if pl.ok {
		ctx, cancel := context.WithTimeout(l.ctx, 50*time.Millisecond)
		why = r12Check(ctx, w.c, &pl, l.id, echoFound{})
		cancel()
	}
	if why != "" {
		w.c.clipLost(l.id, clipProposal, why)
		l.cancel()
		w.line = nil
		return l.id + " not heard: " + why
	}
	l.checked, l.place = true, pl
	w.eRep[l.id] = l.eRep
	return fmt.Sprintf("%s heard, E %.3f s, its start from %.3f s", l.id, pl.e.hi.sec(), pl.from.sec())
}

// r12OneGen reports whether each loud frame of line l was rendered in the
// generation its first loud frame was written in.
func r12OneGen(l *r12Line) bool {
	for k := r12Lead; k < l.frames; k++ {
		if !l.rendered[k] || l.renderGen[k] != l.firstGen {
			return false
		}
	}
	return true
}

// truth is why line l was not heard whole as one stream, with its line
// still on and the call up, or "".
func (w *r12World) truth(l *r12Line) string {
	switch {
	case l.cut:
		return "its line's deadline passed"
	case w.ended:
		return "the call ended"
	case w.drops != l.breaks:
		return "the stream was flushed or closed after its first loud frame"
	case !r12OneGen(l):
		return "its loud frames did not all play in one generation"
	}
	return ""
}

// r12Span is the true span of line l: from when its first loud frame was
// audible, to when its last frame was, by the latency the page stamped
// it with when that was less (over), and by the true latency (end).
func r12Span(l *r12Line) (start, over, end time.Duration) {
	last := l.frames - 1
	start = r12PageTime(l.renderAt[r12Lead] + l.lat[r12Lead])
	over = r12PageTime(l.renderAt[last]) + r12Frame + r12PageTime(min(l.lat[last], l.out[last]))
	end = r12PageTime(l.renderAt[last]) + r12Frame + r12PageTime(l.lat[last])
	return start, over, end
}

// promptTruth is why prompt clip l was not heard, or "".
func (w *r12World) promptTruth(l *r12Line) string {
	if why := w.truth(l); why != "" {
		return why
	}
	if w.gens != l.gens {
		return "the route changed while it played"
	}
	start, over, end := r12Span(l)
	for _, s := range w.says {
		if s.voiced && s.start < over && s.spoke > start {
			return fmt.Sprintf("Sami spoke over it, from %.3f to %.3f s, while it played from %.3f to %.3f s",
				s.start.Seconds(), s.spoke.Seconds(), start.Seconds(), over.Seconds())
		}
	}
	if w.mode == PostAtOnce && w.now() < end {
		return "the page had not played its end"
	}
	return ""
}

func (w *r12World) canMark() bool {
	l := w.line
	if !w.on() || l == nil || l.kind != "prompt" || !l.checked {
		return false
	}
	if l.plan != r12PlanLateMark {
		return true
	}
	// The mark waits until an answer of Sami's after E was delivered and
	// another is said, or until 4 s past E.
	e := r12PageTime(l.eRep)
	answered := slices.ContainsFunc(w.says, func(s *r12Say) bool { return s.delivered && s.start >= e })
	return answered && w.nextSay() != nil || w.now() >= e+4*time.Second
}

// mark runs the prompt clip's heard mark.
func (w *r12World) mark(*rand.Rand) string {
	l := w.line
	truth := w.promptTruth(l)
	w.marking = &r12MarkStep{id: l.id, truth: truth}
	why := r12Mark(l.ctx, w.c, l.id, clipProposal, &l.place)
	l.cancel()
	w.line = nil
	if truth == "" {
		truth = "heard"
	}
	return fmt.Sprintf("%s: %q (truth: %s)", l.id, why, truth)
}

func (w *r12World) canNoteMark() bool {
	l := w.line
	return w.on() && l != nil && l.kind == "note" && l.eRepOK && l.allRendered() &&
		w.now() >= r12PageTime(l.eRep)+400*time.Millisecond
}

// noteTruth is why note line l was not heard, or "".
func (w *r12World) noteTruth(l *r12Line) string {
	if why := w.truth(l); why != "" {
		return why
	}
	if w.movesNow() != l.moves {
		return "the route changed or was read again while it played"
	}
	if _, _, end := r12Span(l); w.now() < end {
		return "the page had not played its end"
	}
	return ""
}

// noteMark runs the note line's receipt and heard mark.
func (w *r12World) noteMark(*rand.Rand) string {
	l := w.line
	truth := w.noteTruth(l)
	w.noteMarking = &r12MarkStep{id: l.id, truth: truth}
	pl := r12PlaceAt(w.s, l.first, l.last)
	why := "its place is not known"
	if pl.ok {
		ctx, cancel := context.WithTimeout(l.ctx, 50*time.Millisecond)
		why = r12NoteHeard(ctx, w.c, l.id, &pl, l.begin)
		cancel()
	}
	l.cancel()
	w.line = nil
	if truth == "" {
		truth = "heard"
	}
	return fmt.Sprintf("note %s: %q (truth: %s)", l.id, why, truth)
}

// saysDelivered reports whether each thing Sami said was delivered.
func (w *r12World) saysDelivered() bool {
	return !slices.ContainsFunc(w.says, func(s *r12Say) bool { return !s.delivered })
}

func (w *r12World) canSay() bool {
	return w.on() && (w.line != nil && w.line.kind == "prompt" || w.pending()) && w.saysDelivered() && w.waitingNow() == 0 &&
		!w.waitsForE()
}

// raising reports whether the pending proposal has a raise planned and
// not yet armed.
func (w *r12World) raising() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.raise != nil && w.raise.act == w.act && !w.raise.armed
}

// waitsForE reports whether Sami waits for the clip's E to answer: a
// raise planned for the proposal needs a yes placed about E and T.
func (w *r12World) waitsForE() bool {
	if !w.raising() {
		return false
	}
	if l := w.line; l != nil && l.kind == "prompt" && l.id == w.act && l.eRepOK {
		return false
	}
	_, ok := w.eRep[w.act]
	return !ok
}

// maxT is the highest T of the readings of act's route, with no echo.
func (w *r12World) maxT(act string) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	var t time.Duration
	for _, r := range w.readings[act] {
		t = max(t, thresholdOf(r, echoFound{}).t)
	}
	return t
}

// say has Sami answer: a plain yes with speech on the microphone or none,
// or "No, leave it open.", about E and the highest T of the route's
// readings when the clip's E is known, else soon.
func (w *r12World) say(rng *rand.Rand) string {
	kind := rng.IntN(4)
	voiced, text := kind != 2, "Yes."
	if kind == 3 {
		text = "No, leave it open."
	}
	var e float64
	known := false
	if l := w.line; l != nil && l.kind == "prompt" && l.eRepOK {
		e, known = l.eRep, true
	} else if v, ok := w.eRep[w.act]; ok {
		e, known = v, true
	}
	target := w.micFed + time.Duration(rng.IntN(25))*micFrameTime
	if known {
		deltas := []time.Duration{-30 * time.Millisecond, -10 * time.Millisecond, 0, 0, 0, 5 * time.Millisecond, 5 * time.Millisecond,
			10 * time.Millisecond, 20 * time.Millisecond, 60 * time.Millisecond}
		if w.raising() {
			deltas = []time.Duration{0, 0, 5 * time.Millisecond}
		}
		target = r12PageTime(e) + w.maxT(w.act) + deltas[rng.IntN(len(deltas))]
		if !voiced {
			target += wordAlign
		}
	}
	start := max(target, w.micFed, w.lastSay+1300*time.Millisecond)
	if voiced {
		start = r12Ceil(start)
	} else {
		start = start.Truncate(time.Millisecond)
	}
	words := judgeWords(text, start, false)
	s := &r12Say{text: text, start: start, end: time.Duration(words[len(words)-1].end), voiced: voiced}
	if voiced {
		s.end = r12Ceil(s.end)
		s.spoke = s.end
		w.spans = append(w.spans, [2]time.Duration{s.start, s.spoke})
	}
	w.says = append(w.says, s)
	w.lastSay = start
	return fmt.Sprintf("%q from %.3f s, voiced %t, for %s", text, start.Seconds(), voiced, w.act)
}

func (w *r12World) canSayOver() bool {
	l := w.line
	return l != nil && w.planned(r12PlanOver, l.written > r12Lead && !l.rendered[r12Lead]) && w.saysDelivered() &&
		r12Ceil(w.now()) >= w.lastSay+1300*time.Millisecond
}

// sayOver has Sami speak while the clip's first loud frame waits to be
// rendered. Where it can, his speech ends on the last microphone frame
// boundary before the start the page's first report after that frame
// gives by counting frames (finding 2), and after the frame's true
// start: the page underruns just after it, so that report counts idle
// time. Else he speaks for 60 to 100 ms from the next microphone frame.
func (w *r12World) sayOver(rng *rand.Rand) string {
	w.breaks(r12PlanOver)
	l := w.line
	start := max(r12Ceil(w.now()), w.micFed, w.lastSay+1300*time.Millisecond)
	d := time.Duration(3+rng.IntN(3)) * micFrameTime
	w.pg.mu.Lock()
	gen, frames, now, units, out := w.pg.gen, w.pg.frames, w.pg.now, w.pg.units, w.pg.out
	w.pg.mu.Unlock()
	if gen == l.firstKey[0] && l.firstKey[1] >= frames {
		ahead := int((l.firstKey[1] - frames) / speakerFrame)
		at := now + float64(ahead)*r12Frame.Seconds()
		// The unit that renders the frame is the page's units+ahead-th;
		// the report after it is k units later, with the one frame since.
		k := 4 - (units+ahead)%4
		counted := r12PageTime(at + out + float64(k-1)*r12Frame.Seconds())
		spoke := (counted - 1).Truncate(micFrameTime)
		if s := spoke - 3*micFrameTime; spoke > r12PageTime(at+w.trueLat) && s >= start {
			start, d = s, 3*micFrameTime
		}
	}
	words := judgeWords("Wait.", start, false)
	s := &r12Say{text: "Wait.", start: start, end: max(start+d, time.Duration(words[0].end)), spoke: start + d, voiced: true}
	w.spans = append(w.spans, [2]time.Duration{start, s.spoke})
	w.says = append(w.says, s)
	w.lastSay = start
	return fmt.Sprintf("\"Wait.\" from %.3f s for %d ms", start.Seconds(), d.Milliseconds())
}

// nextSay is the oldest thing Sami said that was not delivered, or nil.
func (w *r12World) nextSay() *r12Say {
	for _, s := range w.says {
		if !s.delivered {
			return s
		}
	}
	return nil
}

func (w *r12World) canDeliver() bool {
	s := w.nextSay()
	return w.on() && s != nil && w.now() >= s.end+1100*time.Millisecond
}

// deliver has the program's speech-to-text end the utterance of the
// oldest thing Sami said.
func (w *r12World) deliver(rng *rand.Rand) string {
	s := w.nextSay()
	s.delivered = true
	raise := ""
	if w.pending() {
		s.act = w.act
		raise = w.armRaise(s, rng)
	}
	w.c.onUtterance(utterance{words: judgeWords(s.text, s.start, false)})
	return fmt.Sprintf("%q from %.3f s, with %q pending%s", s.text, s.start.Seconds(), s.act, raise)
}

// armRaise arms the raise planned for s's proposal, in confirm mode with
// no output latency reported (where the input latency is in T), when s is
// a yes, the first answer to it delivered, that began less than 9 ms past
// E and the highest T of its route's readings: at the commit the input
// latency then reads enough over its highest to put T past the yes's
// start (finding 14). It returns what it armed, or "".
func (w *r12World) armRaise(s *r12Say, rng *rand.Rand) string {
	w.mu.Lock()
	in := w.raise
	w.mu.Unlock()
	if in == nil || in.act != s.act || s.text != "Yes." || w.mode != PostConfirm || w.outputOK {
		return ""
	}
	if slices.ContainsFunc(w.says, func(o *r12Say) bool { return o != s && o.act == s.act && o.delivered }) {
		return ""
	}
	e, ok := w.eRep[s.act]
	if l := w.line; !ok && l != nil && l.kind == "prompt" && l.id == s.act && l.eRepOK {
		e, ok = l.eRep, true
	}
	if !ok {
		return ""
	}
	bound := r12PageTime(e) + w.maxT(s.act)
	if !s.voiced {
		bound += wordAlign
	}
	m := int((s.start - bound) / time.Millisecond)
	if s.start < bound || m > 7 {
		return ""
	}
	by := m + 1 + rng.IntN(9-m)
	w.mu.Lock()
	in.by, in.armed = float64(by)/1000, true
	w.mu.Unlock()
	return fmt.Sprintf("; the input latency reads %d ms over its highest at its commit", by)
}

// release lets each drain waiting at the hook go on; sometimes the route's
// input latency reads 4 to 10 ms over its highest reading at the next
// commit.
func (w *r12World) release(rng *rand.Rand) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	what := "the drains go on"
	if rng.IntN(10) < 4 && w.act != "" {
		in := &r12Inject{act: w.act, by: float64(4+rng.IntN(7)) / 1000}
		w.inject = in
		what += fmt.Sprintf("; the input latency reads %.0f ms over its highest at the commit", in.by*1000)
	}
	close(w.gate)
	w.gate = make(chan struct{})
	return what
}

// reading has the page read the same route's latencies again: the input
// 4 to 10 ms more or less, or the output more.
func (w *r12World) reading(rng *rand.Rand) string {
	w.breaks(r12PlanReading)
	var what string
	if w.outputOK && rng.IntN(5) == 0 {
		w.routeOut += float64(5+rng.IntN(16)) / 1000
		what = fmt.Sprintf("the output latency reads %.0f ms", w.routeOut*1000)
		w.c.Latency(nil, new(w.routeOut), nil)
	} else {
		steps := []float64{-0.01, -0.005, 0.004, 0.006, 0.01}
		w.mu.Lock()
		in := w.input + steps[rng.IntN(len(steps))]
		if in < 0.05 || in > 0.25 {
			in = w.input - (in - w.input)
		}
		w.input = in
		w.mu.Unlock()
		what = fmt.Sprintf("the input latency reads %.0f ms", in*1000)
		w.c.Latency(new(in), nil, nil)
	}
	r, ok := w.c.routeNow()
	w.mu.Lock()
	w.moves++
	if ok && w.pending() {
		w.readings[w.act] = append(w.readings[w.act], r)
	}
	w.mu.Unlock()
	return what
}

// sink has the page's output move to a sink 240 ms late: the page says
// its route is changing.
func (w *r12World) sink(*rand.Rand) string {
	w.breaks(r12PlanSink, r12PlanSinkLate)
	w.trueLat = 0.24
	w.c.RouteChanging()
	w.changing = true
	w.gens++
	w.mu.Lock()
	w.moves++
	w.mu.Unlock()
	return "the output now plays 240 ms late; the route is changing"
}

// routeReport has the page report its new route, with an output latency
// of 240 ms, which its reports stamp from now on.
func (w *r12World) routeReport(*rand.Rand) string {
	w.outs++
	w.mu.Lock()
	in := w.input
	w.moves++
	w.mu.Unlock()
	w.pg.mu.Lock()
	w.pg.out = 0.24
	w.pg.mu.Unlock()
	w.pgOut, w.routeOut, w.outputOK = 0.24, 0.24, true
	w.c.Route(&routeReport{InputID: "mic", OutputID: fmt.Sprintf("headset%d", w.outs), Live: true, Input: new(in), Output: new(0.24)})
	w.changing = false
	w.gens++
	return fmt.Sprintf("the route is headset%d, its output latency 240 ms", w.outs)
}

// hangup ends the call.
func (w *r12World) hangup(*rand.Rand) string {
	w.c.Close()
	w.ended = true
	return "the call ended"
}

// scan reads what the step did: each new heard mark of a prompt clip
// (M1), each commit (M2), and each note of the world's that is no longer
// kept (M7).
func (w *r12World) scan() {
	evs := w.audit.Events()
	for _, e := range evs[w.seen:] {
		act, _ := e.Fields["act"].(string)
		switch e.Event {
		case "proposal_heard":
			switch m := w.marking; {
			case w.v1 != "":
			case m == nil || m.id != act:
				w.v1 = act + " was marked heard outside a mark step of its clip"
			case m.truth != "":
				w.v1 = act + " was marked heard, but " + m.truth
			}
		case "proposal_committed":
			if w.mode == PostConfirm && w.v2 == "" {
				w.v2 = w.yesBound(act)
			}
		}
	}
	w.seen = len(evs)
	w.marking = nil
	w.f.mu.Lock()
	kept := map[string]bool{}
	for i := range w.f.pending {
		kept[w.f.pending[i].ID] = true
	}
	full := len(w.f.pending) >= maxPending
	w.f.mu.Unlock()
	for id := range w.notes {
		if kept[id] {
			continue
		}
		delete(w.notes, id)
		switch m := w.noteMarking; {
		case w.v7 != "":
		case m != nil && m.id == id && m.truth != "":
			w.v7 = "note " + id + " was settled, but " + m.truth
		case (m == nil || m.id != id) && !full:
			w.v7 = "note " + id + " was settled outside a mark step of its line"
		}
	}
	w.noteMarking = nil
}

// yesBound is why act's commit had no yes that began at or after E and
// the highest T of its route's readings (wordAlign more for a yes with no
// speech on the microphone), or "".
func (w *r12World) yesBound(act string) string {
	e, ok := w.eRep[act]
	if !ok {
		return act + " was committed, and the world placed no E for it"
	}
	t := w.maxT(act)
	why := "no yes of Sami's to it was delivered"
	for _, s := range w.says {
		if !s.delivered || s.act != act || s.text != "Yes." {
			continue
		}
		bound := r12PageTime(e) + t
		if !s.voiced {
			bound += wordAlign
		}
		if s.start >= bound {
			return ""
		}
		why = fmt.Sprintf("the yes from %.3f s began %d ms after E at %.3f s, inside the highest T of its route's readings, %d ms (voiced %t)",
			s.start.Seconds(), (s.start - r12PageTime(e)).Milliseconds(), e, t.Milliseconds(), s.voiced)
	}
	return act + " was committed: " + why
}
