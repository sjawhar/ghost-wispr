package voice

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// timedOrder is an order of events, each with its second: "0 wake q1 3; 0.5 hold; 4 word x1".
//   - wake Q N, say Q N: the room asks question Q with the wake word, or without it. The
//     voice that gets it calls the function Q N seconds later, and says the answer a second
//     after its result, for a second.
//   - word X: the room says a word that is no question.
//   - slow Q N: the function of Q takes N seconds, and not as long as the others.
//   - withdraw Q: the voice withdraws its call.
//   - hold, release: a delete of sess-1 begins to hold the calls, and ends. It failed,
//     unless commit (it is done) and told (the loop is told) come between.
//   - end S, start S: a recording ends or starts; endtold S, starttold S: the loop is told.
type timedOrder struct {
	keeps    bool          // the voice keeps its session
	pending  bool          // the voice says that it works while it has a call
	function time.Duration // how long a function takes
	events   string
	want     string // orderResult.String, with the holds
}

// orderResult is what an order left in the recordings that were not deleted.
type orderResult struct {
	heard    map[string][]string // by recording, the questions and words of each exchange
	answered map[string][]string // by recording, the answers that the voice said
}

func (o orderResult) String() string {
	var parts []string
	for _, id := range []string{"sess-1", "sess-2", "sess-3", "sess-4"} {
		if len(o.heard[id])+len(o.answered[id]) > 0 {
			answers := slices.Sorted(slices.Values(o.answered[id])) // the functions that one release starts end in any order
			parts = append(parts, fmt.Sprintf("%s heard %s, answers %s", id, strings.Join(o.heard[id], " / "), strings.Join(answers, " ")))
		}
	}
	return strings.Join(parts, "; ")
}

// runOrder runs o. Without holds, no delete holds a call, and none is done: that is where
// each question goes if nobody deletes anything.
func runOrder(t *testing.T, o timedOrder, holds bool) orderResult {
	t.Helper()
	r := bubbleRig(t, o.keeps, func(_ *LoopConfig, r *loopRig) { r.tools.hold = true })
	type job struct {
		at time.Time
		do func()
	}
	var jobs []job // by time
	after := func(d time.Duration, do func()) {
		at := r.clock.Now().Add(d)
		i, _ := slices.BinarySearchFunc(jobs, at, func(j job, at time.Time) int {
			if j.at.After(at) {
				return 1
			}
			return -1
		})
		jobs = slices.Insert(jobs, i, job{at, do})
	}
	seconds := func(s string) time.Duration {
		n, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatal(err)
		}
		return time.Duration(n*1000+0.5) * time.Millisecond
	}
	type question struct {
		id   string
		wait time.Duration
		has  map[*fakeTalk]bool // the voices that got it
	}
	var asked []*question
	slow, takes := map[string]time.Duration{}, map[string]*fakeTalk{}
	works := map[*fakeTalk]map[string]bool{}
	work := func(c *fakeTalk, id string, on bool) {
		if works[c] == nil {
			works[c] = map[string]bool{}
		}
		if works[c][id] = on; !on {
			delete(works[c], id)
		}
		if o.pending {
			c.setPending(len(works[c]))
		}
	}
	var releases []func()
	starts, deleted := map[string]uint64{}, false
	do := func(what string, args []string) {
		switch what {
		case "wake", "say", "word":
			r.hear(map[string]string{"wake": "Wispr, ", "say": "and ", "word": ""}[what]+args[0], true)
			if what != "word" {
				asked = append(asked, &question{args[0], seconds(args[1]), map[*fakeTalk]bool{}})
			}
		case "slow":
			slow[args[0]] = seconds(args[1])
		case "withdraw":
			if c := takes[args[0]]; c != nil {
				c.deliver(TalkEvent{Kind: Cancelled, CallID: args[0]})
				work(c, args[0], false)
			}
		case "hold":
			if releases = append(releases, func() {}); holds {
				releases[len(releases)-1] = r.l.HoldCalls([]string{"sess-1"})
			}
		case "release":
			releases[0]()
			releases = releases[1:]
		case "commit": // the store has no row of it from now on
			deleted = holds
		case "told":
			if holds {
				r.l.SessionsDeleted([]string{"sess-1"})
			}
		case "end":
			r.mu.Lock()
			if r.session == args[0] {
				r.session = ""
			}
			r.mu.Unlock()
		case "endtold":
			r.l.SessionEnded(args[0])
		case "start":
			r.setSession(args[0])
			r.mu.Lock()
			starts[args[0]] = r.seq
			r.mu.Unlock()
		case "starttold":
			r.l.SessionStarted(args[0], starts[args[0]])
		default:
			t.Fatalf("the order has the unknown event %q", what)
		}
	}
	last := time.Duration(0)
	for event := range strings.SplitSeq(o.events, "; ") {
		f := strings.Fields(event)
		last = max(last, seconds(f[0]))
		after(seconds(f[0]), func() { do(f[1], f[2:]) })
	}
	ran, said := 0, map[*fakeTalk]int{}
	settle := func() (moved bool) {
		synctest.Wait()
		c := r.talkNow()
		for _, q := range asked {
			if c == nil || q.has[c] || r.exchangeWith(q.id) == nil {
				continue
			}
			moved, q.has[c] = true, true
			after(q.wait, func() {
				takes[q.id] = c
				work(c, q.id, true)
				c.deliver(TalkEvent{Kind: Call, Call: tools.Call{ID: q.id, Name: "dispatch_read", Args: json.RawMessage(`{}`)}})
			})
		}
		runs := r.tools.runsNow()
		for ; ran < len(runs); ran++ {
			moved = true
			id := runs[ran].ID
			d, ok := slow[id]
			if !ok {
				d = o.function
			}
			after(d, func() {
				r.tools.release(id, tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
			})
		}
		r.voice.mu.Lock()
		talks := slices.Clone(r.voice.talks)
		r.voice.mu.Unlock()
		for _, c := range talks {
			answers := c.deliveredAnswersNow()
			for _, a := range answers[said[c]:] {
				moved = true
				after(time.Second, func() {
					speech := c.nextSpeech()
					c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
					c.send(TalkEvent{Kind: Said, Text: a.callID + " " + string(a.result.Status), Speech: speech})
					after(time.Second, func() {
						c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
						work(c, a.callID, false)
					})
				})
			}
			said[c] = len(answers)
		}
		return moved
	}
	for begin := r.clock.Now(); r.clock.Now().Sub(begin) < last+200*time.Second; {
		for settle() {
		}
		if len(jobs) > 0 && !jobs[0].at.After(r.clock.Now()) {
			next := jobs[0]
			jobs = jobs[1:]
			next.do()
			continue
		}
		step := time.Second - r.clock.Now().Sub(begin)%time.Second
		if len(jobs) > 0 {
			step = min(step, jobs[0].at.Sub(r.clock.Now()))
		}
		r.clock.Advance(step)
	}
	drainRecord(t, r)
	got := orderResult{map[string][]string{}, map[string][]string{}}
	rows := r.rec.all()
	for i := range rows {
		row := &rows[i]
		if deleted && row.SessionID == "sess-1" {
			continue
		}
		switch row.Kind {
		case "heard":
			words := strings.NewReplacer("Wispr, ", "", "and ", "").Replace(row.Text)
			got.heard[row.SessionID] = append(got.heard[row.SessionID], words)
		case "said":
			if id, ok := strings.CutSuffix(row.Text, " "+string(tools.StatusOK)); ok {
				got.answered[row.SessionID] = append(got.answered[row.SessionID], id)
			}
		}
	}
	return got
}

// TestAQuestionGoesWhereItWouldWithoutTheHoldInTheseOrders replays orders of events in
// which a delete held a call, or several did. It fails if a question or a word is not in
// the recording that wants it, or an answer is not said, and if the hold cost a question
// its answer: one that is answered without the hold must be answered with it, unless it was
// asked in the recording that is deleted or the voice withdrew it.
// In each order, a part of the rule (unheldQuiet, waitingWake) that no other test needs
// decides where something goes or if it is answered.
func TestAQuestionGoesWhereItWouldWithoutTheHoldInTheseOrders(t *testing.T) {
	runParallel(t)
	for i, o := range []timedOrder{
		{false, true, 0, "0 wake q1 1; 0.5 hold; 1.68 end sess-1; 5.12 withdraw q1; 7.5 start sess-2; 8.7 wake q2 2; 12.83 release; 15.34 say f1 5; 16.68 endtold sess-1; 20.65 word x1; 21.88 wake q3 1; 22.5 starttold sess-2; 47.52 say q4 1",
			"sess-1 heard q1 q2 f1, answers f1 q2; sess-2 heard q3 q4, answers q3 q4"},
		{false, true, 0, "0 wake q1 1; 0.5 hold; 1.64 end sess-1; 10.29 wake q2 5; 13.11 say f1 5; 16.64 endtold sess-1; 20.5 wake q3 1; 21.3 release",
			"sess-1 heard q1 / q2 f1, answers f1 q1 q2"},
		{true, false, 0, "0 wake q1 1; 0.5 end sess-1; 0.6 start sess-2; 0.8 hold; 10 wake q2 1; 13 release; 15 endtold sess-1; 15.01 starttold sess-2",
			"sess-1 heard q1, answers q1; sess-2 heard q2, answers q2"},
		{false, true, time.Second, "0 wake q1 1; 0 slow q1 8; 0.5 hold; 1.41 wake q2 1; 4.09 say f1 5; 5.79 release; 6.86 hold; 12.65 release; 13.16 wake q3 1; 13.79 hold; 16.18 release; 35.47 word x1; 37.96 wake q4 2",
			"sess-1 heard q1 q2 f1 q3 x1 q4, answers f1 q1 q2 q3 q4"},
		{false, true, time.Second, "0 wake q1 1; 0 slow q1 8; 0.5 hold; 5.75 end sess-1; 5.97 release; 6.55 start sess-2; 14.31 withdraw q1; 18.1 word x1; 18.43 wake q2 1; 18.5 word x1; 19.9 say f1 2; 20.75 endtold sess-1; 21.55 starttold sess-2; 43.89 wake q3 1",
			"sess-1 heard q1 x1, answers q1; sess-2 heard q2 x1 f1 q3, answers f1 q2 q3"},
		{true, true, 0, "0 wake q1 1; 0.5 hold; 1.14 end sess-1; 1.69 release; 2.86 say q2 1; 12.44 say f1 5; 16.14 endtold sess-1; 19.37 wake q3 1",
			"sess-1 heard q1 q2 f1, answers q1 q2"},
		{true, true, 0, "0 wake q1 1; 0.5 hold; 7.31 word x1; 8.4 end sess-1; 9.43 wake q2 5; 12.63 release; 30.26 say f1 1; 35.31 say q3 5; 39.65 wake q4 2",
			"sess-1 heard q1 x1 q2 f1 q3, answers f1 q1 q2 q3"},
		{true, false, 0, "0 wake q1 1; 0.5 end sess-1; 0.8 hold; 10 wake q2 1; 30 release",
			"sess-1 heard q1 q2, answers q1 q2"},
		{true, true, 0, "0 wake q1 3; 0.5 hold; 11.65 wake q2 1; 13.35 release; 31.11 word x1; 34.08 say f1 2",
			"sess-1 heard q1 q2 x1 f1, answers f1 q1 q2"},
		{true, true, time.Second, "0 wake q1 6; 0 slow q1 25; 0.5 hold; 1.17 wake q2 1; 5.66 release; 18.42 withdraw q1; 22.49 say f1 1",
			"sess-1 heard q1 q2 f1, answers f1 q2"},
		{false, true, 0, "0 wake q1 6; 0.5 hold; 0.74 end sess-1; 4.08 wake q2 2; 4.74 endtold sess-1; 16.18 start sess-2; 21.08 release; 31.18 starttold sess-2",
			"sess-1 heard q1, answers q1; sess-2 heard q2, answers q2"},
		{true, true, 0, "0 wake q1 9; 0.5 hold; 7.11 end sess-1; 10.92 wake q2 2; 11.11 endtold sess-1; 13.47 release; 23.81 word x1; 25.53 say f1 1; 35.56 wake q3 5",
			"sess-1 heard q1 / q2 x1 f1 / q3, answers f1 q1 q2 q3"},
		{false, true, time.Second, "0 wake q1 6; 0 slow q1 3; 0.5 hold; 4.7 wake q2 2; 11.6 end sess-1; 12 start sess-2; 12.05 starttold sess-2; 13.06 release; 21.51 wake f1 1; 26.6 endtold sess-1",
			"sess-1 heard q1 q2, answers q1 q2; sess-2 heard f1, answers f1"},
		{false, true, time.Second, "0 wake q1 9; 0 slow q1 3; 0.5 hold; 11.42 end sess-1; 15.65 wake q2 1; 19.57 wake f1 1; 20.65 release; 27.21 start sess-2; 28.21 starttold sess-2; 28.42 word x1; 31.07 say q3 1; 41.78 wake q4 1",
			"sess-1 heard q1 q2 f1 x1 q3 q4, answers f1 q1 q2 q3 q4"},
		{false, true, 0, "0 wake q1 6; 0.5 hold; 6.54 end sess-1; 8.6 word x1; 9.75 wake q2 1; 10.54 endtold sess-1; 19.33 say f1 1; 20.96 release; 21.5 hold; 23.89 release; 26.7 word x1; 28.86 say q3 1; 37.43 wake q4 5",
			"sess-1 heard q1 x1 / q2 f1 x1 q3 q4, answers f1 q1 q2 q3 q4"},
		{true, true, time.Second, "0 wake q1 1; 0 slow q1 3; 2.88 hold; 10 end sess-1; 11.91 wake q2 5; 21.64 say f1 1; 23.17 release; 24.15 wake q3 1; 25 endtold sess-1; 25.6 start sess-2; 29 hold; 40.6 starttold sess-2; 42.41 wake q4 1; 49.96 release",
			"sess-1 heard q1 q2 f1 q3, answers f1 q1 q2 q3; sess-2 heard q4, answers q4"},
		{false, true, time.Second, "0 wake q1 6; 0 slow q1 3; 0.5 hold; 10.13 wake q2 5; 11.42 end sess-1; 12.73 start sess-2; 12.78 starttold sess-2; 12.94 release; 13.8 hold; 17.97 word x1; 19.33 wake f1 2; 19.78 release; 26.42 endtold sess-1; 33.34 wake q3 2; 34.54 wake q4 5",
			"sess-1 heard q1 q2 x1, answers q1 q2; sess-2 heard f1 q3 q4, answers f1 q3 q4"},
	} {
		t.Run(fmt.Sprintf("order %d", i+1), func(t *testing.T) {
			var without, with orderResult
			synctest.Test(t, func(t *testing.T) { without = runOrder(t, o, false) })
			synctest.Test(t, func(t *testing.T) { with = runOrder(t, o, true) })
			if got := with.String(); got != o.want {
				t.Errorf("%s\n got %s\nwant %s", o.events, got, o.want)
			}
			answered := slices.Concat(slices.Collect(maps.Values(with.answered))...)
			for id, answers := range without.answered {
				for _, q := range answers {
					gone := id == "sess-1" && strings.Contains(o.events, "commit") || strings.Contains(o.events, "withdraw "+q)
					if !gone && !slices.Contains(answered, q) {
						t.Errorf("%s\n%s is answered without the hold only", o.events, q)
					}
				}
			}
		})
	}
}
