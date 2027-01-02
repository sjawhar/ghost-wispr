package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// saysFiled is the request check's answer that the issue is filed already
// under another title, as the model writes it.
const saysFiled = StandsVerdict("filed")

// filedIn is what q tells the request check of the issues filed already: the
// titles in its "filed" field.
func filedIn(q *ProjectQuestion) []string {
	raw, err := json.Marshal(q)
	if err != nil {
		return nil
	}
	var sent struct {
		Filed []string `json:"filed"`
	}
	_ = json.Unmarshal(raw, &sent)
	return sent.Filed
}

// thing is what a title of these tests is about: the gate or the lamp.
func thing(title string) string {
	for _, word := range []string{"gate", "lamp"} {
		if strings.Contains(strings.ToLower(title), word) {
			return word
		}
	}
	return ""
}

// sameThing is a request check for these tests: the request falls when the
// room's words after the marking line hold "Leave it", is filed already when an
// issue in "filed" is about the same thing as the title (the gate, the lamp),
// and stands otherwise.
func sameThing(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
	for _, words := range saidLater(q) {
		if strings.Contains(words, "Leave it") {
			return Falls, nil
		}
	}
	for _, title := range filedIn(q) {
		if thing(title) != "" && thing(title) == thing(q.Title) {
			return saysFiled, nil
		}
	}
	return Stands, nil
}

// filedOnAny is a request check that finds the issue filed already whenever it
// is told of an issue filed, and that the request stands otherwise.
func filedOnAny(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
	if len(filedIn(q)) > 0 {
		return saysFiled, nil
	}
	return Stands, nil
}

// filedTold reports whether r tells the voice that its issue is in Dispatch
// already as key, with title, and neither asks for the key nor sends a
// question.
func filedTold(r Result, key, title string) bool {
	return r.Status == StatusRefused && strings.Contains(r.Output, "already_filed") && strings.Contains(r.Output, key) && strings.Contains(r.Output, title) &&
		!strings.Contains(r.Output, "the project's key") && !strings.Contains(r.Output, "Do you mean")
}

// keyWriter files each issue as the next key of its project: GARDEN-1,
// GARDEN-2 and so on. Before a write it runs the hook of the issue's title,
// when there is one, which can hold the write, fail it or panic. With
// holdFirst, the first write also waits for it.
type keyWriter struct {
	actWriter
	mu        sync.Mutex
	hooks     map[string]func(context.Context) error
	holdFirst chan struct{}
	sent      int
	made      []string // the titles written, in order
}

//nolint:gocritic // Writer takes NewIssue by value.
func (w *keyWriter) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	w.mu.Lock()
	hook, hold := w.hooks[n.Title], w.holdFirst
	w.sent++
	first := w.sent == 1
	w.mu.Unlock()
	if first && hold != nil {
		<-hold
	}
	if hook != nil {
		if err := hook(ctx); err != nil {
			return dispatch.Created{}, err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.made = append(w.made, n.Title)
	key := n.Project + "-" + strconv.Itoa(len(w.made))
	return dispatch.Created{ID: key, Key: key, Link: "dispatch://" + key}, nil
}

// titles is what w wrote so far, in order.
func (w *keyWriter) titles() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.made)
}

// filedRig is a set in a meeting of the projects GARDEN and DOCS, with a review
// and a request check that a test sets. It keeps, by title, what the review
// and the request check were asked, and what the set logged. during runs once,
// at the review's next reading.
type filedRig struct {
	set     *Set
	writer  *keyWriter
	store   *holdStore
	m       *meeting
	mu      sync.Mutex
	review  func(*ProjectQuestion) ProjectVerdict
	stands  func(context.Context, *ProjectQuestion) (StandsVerdict, error)
	during  func(*meeting)
	reviews map[string][]*ProjectQuestion
	checks  map[string][]*ProjectQuestion
	logged  []string
}

func newFiledRig(review func(*ProjectQuestion) ProjectVerdict, stands func(context.Context, *ProjectQuestion) (StandsVerdict, error)) *filedRig {
	g := &filedRig{writer: &keyWriter{hooks: map[string]func(context.Context) error{}}, store: &holdStore{}, m: newMeeting(), review: review, stands: stands,
		reviews: map[string][]*ProjectQuestion{}, checks: map[string][]*ProjectQuestion{}}
	g.set = New(&Config{Writer: g.writer, Store: g.store, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} },
		Logf: func(format string, args ...any) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.logged = append(g.logged, strings.TrimSpace(fmt.Sprintf(format, args...)))
		},
		NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			g.mu.Lock()
			g.reviews[q.Title] = append(g.reviews[q.Title], q)
			review, during := g.review, g.during
			g.during = nil
			g.mu.Unlock()
			if during != nil {
				during(g.m)
			}
			return review(q), nil
		},
		RequestStands: func(ctx context.Context, q *ProjectQuestion) (StandsVerdict, error) {
			g.mu.Lock()
			g.checks[q.Title] = append(g.checks[q.Title], q)
			stands := g.stands
			g.mu.Unlock()
			return stands(ctx, q)
		}})
	return g
}

// holdStore is the runner's store; hold, where a test sets it before any
// call, runs before each row update.
type holdStore struct {
	runnerStore
	hold func(*storage.VoiceItemUpdate)
}

func (s *holdStore) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	if s.hold != nil {
		s.hold(u)
	}
	return s.runnerStore.SetVoiceItem(id, u)
}

// use has the rig's review and request check answer as review and stands from
// now on; nil keeps one as it is.
func (g *filedRig) use(review func(*ProjectQuestion) ProjectVerdict, stands func(context.Context, *ProjectQuestion) (StandsVerdict, error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if review != nil {
		g.review = review
	}
	if stands != nil {
		g.stands = stands
	}
}

// file has the voice file title in GARDEN now, as call id, and say what it
// was told.
func (g *filedRig) file(ctx context.Context, id, title string) Result {
	r := g.set.Run(ctx, g.m.call(id, "GARDEN", title))
	if said := spoken(r); said != "" {
		g.m.wispr(said)
	}
	return r
}

// log is what the set logged so far.
func (g *filedRig) log() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.logged)
}

// asked is what the review and the request check were asked so far for title.
func (g *filedRig) asked(title string) (reviews, checks []*ProjectQuestion) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.reviews[title]), slices.Clone(g.checks[title])
}

// heldLines is what the set logged of held writes.
func (g *filedRig) heldLines() []string {
	var held []string
	for _, l := range g.log() {
		if strings.HasPrefix(l, "voice: held a write: ") {
			held = append(held, l)
		}
	}
	return held
}

// filesWithin runs call id for title in GARDEN and wants it filed within a
// minute: a call that waits longer for its turn to write stops then.
func filesWithin(t *testing.T, g *filedRig, id, title string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Result, 1)
	go func() { done <- g.set.Run(ctx, g.m.call(id, "GARDEN", title)) }()
	select {
	case r := <-done:
		if r.Status != StatusOK || !slices.Contains(g.writer.titles(), title) {
			t.Fatalf("%s after that: %s (%s), written %q; want it filed", title, r.Output, r.Status, g.writer.titles())
		}
	case <-time.After(time.Minute):
		cancel()
		<-done
		t.Fatalf("%s still waited for its turn to write a minute later; want it filed", title)
	}
}

// The room repeats its request, or says more about it, while the unit checks
// it, or says it again after it was filed, and the voice files the same words
// under a new title. The issue is filed once: the request check is told the
// title filed already, and finds that it is the same issue. The voice is told
// that the issue is in Dispatch as GARDEN-1, with its title; it is not told to
// ask for the key, and the set logs one held write, "request filed". The lamp,
// another issue said after it without the key, files then: no key is needed.
func TestTheSameRequestUnderANewTitleIsFiledOnce(t *testing.T) {
	const request = "Wispr, file an issue in garden: the gate squeaks."
	for _, tc := range []struct {
		name, during, after, title string
		next                       bool
	}{
		{name: "a repeat said during the check", during: "Yes, the gate squeaks, file it.", title: "Squeaky gate"},
		{name: "a detail said during the check", during: "It squeaks when the wind blows.", title: "The gate squeaks in the wind"},
		{name: "the same said after the filing", after: "Wispr, file the squeaky gate in garden.", title: "Squeaky gate"},
		{name: "the same said in the next exchange", after: "Wispr, the gate squeaks, file it in garden.", title: "Squeaky gate", next: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := newFiledRig(yesToAll, sameThing)
			g.m.room(request)
			if tc.during != "" {
				g.during = func(m *meeting) { m.room(tc.during) }
			}
			if r := g.file(ctx, "call-1", "The gate squeaks"); r.Status != StatusOK {
				t.Fatalf("the first call: %s; want it filed", r.Output)
			}
			if tc.next {
				g.m.next()
			}
			if tc.after != "" {
				g.m.room(tc.after)
			}
			r := g.file(ctx, "call-2", tc.title)
			want := []string{"voice: held a write: request filed project GARDEN call call-2"}
			if made := g.writer.titles(); len(made) != 1 || !filedTold(r, "GARDEN-1", "The gate squeaks") || !slices.Equal(g.log(), want) {
				t.Fatalf("the same request as %q: %s (%s), written %q, logged %q; want one issue, the voice told that it is GARDEN-1 with its title and no key asked for, and %q logged",
					tc.title, r.Output, r.Status, made, g.log(), want)
			}
			g.m.room("Also, the lamp flickers.")
			if r := g.file(ctx, "call-3", "The lamp flickers"); r.Status != StatusOK || len(g.writer.titles()) != 2 {
				t.Fatalf("the lamp after that: %s, written %q; want it filed", r.Output, g.writer.titles())
			}
		})
	}
}

// Two issues asked for in one breath both file, one after the other, whether
// the voice sends them one after the other or at once: the request check of
// the one filed second is told the first, and finds that it is another issue.
// One after the other, the second is reviewed once and checked twice, with the
// first filed, and not again before its write, since nothing changed. At once,
// the two reviews run side by side; only the writes take turns, and the one
// written second is judged again once the first is filed.
func TestTwoIssuesAskedForInOneBreathBothFile(t *testing.T) {
	const request = "Wispr, file two issues in garden: the gate squeaks, and the lamp flickers."
	t.Run("one after the other", func(t *testing.T) {
		ctx := context.Background()
		g := newFiledRig(yesToAll, sameThing)
		g.m.room(request)
		r1 := g.file(ctx, "call-1", "The gate squeaks")
		r2 := g.file(ctx, "call-2", "The lamp flickers")
		if made := g.writer.titles(); r1.Status != StatusOK || r2.Status != StatusOK || !slices.Equal(made, []string{"The gate squeaks", "The lamp flickers"}) {
			t.Fatalf("the gate: %s; the lamp: %s; written %q; want both filed", r1.Output, r2.Output, made)
		}
		reviews, checks := g.asked("The lamp flickers")
		if len(reviews) != 1 || len(checks) != 2 || slices.ContainsFunc(checks, func(q *ProjectQuestion) bool { return !slices.Equal(filedIn(q), []string{"The gate squeaks"}) }) {
			var told [][]string
			for _, q := range checks {
				told = append(told, filedIn(q))
			}
			t.Fatalf("the lamp was reviewed %d times and checked %d times, told of %q; want once, and twice with the gate filed", len(reviews), len(checks), told)
		}
	})
	t.Run("at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newFiledRig(nil, sameThing)
			g.m.room(request)
			// The first two readings wait until both are under way.
			var n atomic.Int32
			both, apart := make(chan struct{}), atomic.Bool{}
			g.use(func(*ProjectQuestion) ProjectVerdict {
				if k := n.Add(1); k <= 2 {
					if k == 2 {
						close(both)
					}
					select {
					case <-both:
					case <-time.After(time.Minute):
						apart.Store(true)
					}
				}
				return ProjectNamed
			}, nil)
			results := make([]Result, 2)
			var wg sync.WaitGroup
			for i, title := range []string{"The gate squeaks", "The lamp flickers"} {
				wg.Go(func() {
					results[i] = g.set.Run(context.Background(), g.m.call("call-"+strconv.Itoa(i+1), "GARDEN", title))
				})
			}
			wg.Wait()
			made := g.writer.titles()
			if results[0].Status != StatusOK || results[1].Status != StatusOK || len(made) != 2 || apart.Load() {
				t.Fatalf("the gate: %s; the lamp: %s; written %q; reviewed apart %v; want both filed, reviewed side by side", results[0].Output, results[1].Output, made, apart.Load())
			}
			_, checks := g.asked(made[1])
			if len(checks) == 0 || !slices.Equal(filedIn(checks[len(checks)-1]), []string{made[0]}) {
				t.Fatalf("%s, written second, was checked %d times; want its last check told of %q", made[1], len(checks), made[0])
			}
		})
	})
}

// The voice sends the same request at once under two titles. The reviews run
// side by side, but the writes take turns: the first write is held until the
// other call waits, and the other call, judged again once the first is filed,
// is told the key of the first. One issue is written, and one held write
// logged, for the call that filed nothing.
func TestTheSameRequestSentAtOnceUnderTwoTitlesIsFiledOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newFiledRig(yesToAll, sameThing)
		g.writer.holdFirst = make(chan struct{})
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		titles := []string{"The gate squeaks", "Squeaky gate"}
		results := make([]Result, 2)
		var wg sync.WaitGroup
		for i, title := range titles {
			wg.Go(func() {
				results[i] = g.set.Run(context.Background(), g.m.call("call-"+strconv.Itoa(i+1), "GARDEN", title))
			})
		}
		synctest.Wait() // one write is held, and the other call waits
		close(g.writer.holdFirst)
		wg.Wait()
		made := g.writer.titles()
		if len(made) != 1 {
			t.Fatalf("written %q; %s: %s; %s: %s; want one issue", made, titles[0], results[0].Output, titles[1], results[1].Output)
		}
		other := 1 - slices.Index(titles, made[0])
		want := []string{"voice: held a write: request filed project GARDEN call call-" + strconv.Itoa(other+1)}
		if results[1-other].Status != StatusOK || !filedTold(results[other], "GARDEN-1", made[0]) || !slices.Equal(g.heldLines(), want) {
			t.Fatalf("written %q; %s: %s; %s: %s; logged %q; want the one filed, the other told its key, and %q logged",
				made, titles[0], results[0].Output, titles[1], results[1].Output, g.log(), want)
		}
	})
}

// Only an issue that is in Dispatch counts as filed: after the room had the
// first undone, and when its write failed, the same request under a new title
// files, and its request check is told of no issue filed.
func TestOnlyAnIssueThatIsThereCountsAsFiled(t *testing.T) {
	for _, tc := range []struct {
		name            string
		failFirst, undo bool
	}{
		{name: "the first undone", undo: true},
		{name: "the first write failed", failFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := newFiledRig(yesToAll, filedOnAny)
			if tc.failFirst {
				g.writer.hooks["The gate squeaks"] = func(context.Context) error { return &dispatch.Refusal{Status: http.StatusForbidden} }
			}
			g.m.room("Wispr, file an issue in garden: the gate squeaks.")
			r := g.file(ctx, "call-1", "The gate squeaks")
			if act := actRe.FindStringSubmatch(r.Output); tc.undo {
				if r.Status != StatusOK || act == nil {
					t.Fatalf("the first call: %s; want it filed", r.Output)
				}
				if u := g.set.Run(ctx, Call{ID: "undo-1", Name: "undo", Args: json.RawMessage(`{"act":"` + act[1] + `"}`), SessionID: "meeting-1", Exchange: 1}); u.Status != StatusOK {
					t.Fatalf("the undo: %s; want it done", u.Output)
				}
			} else if r.Status == StatusOK || len(g.writer.titles()) != 0 {
				t.Fatalf("control: the first call %s, written %q; want its write to fail", r.Output, g.writer.titles())
			}
			g.m.room("Wispr, file the squeaky gate in garden.")
			r = g.file(ctx, "call-2", "Squeaky gate")
			_, checks := g.asked("Squeaky gate")
			if r.Status != StatusOK || len(checks) == 0 || slices.ContainsFunc(checks, func(q *ProjectQuestion) bool { return len(filedIn(q)) > 0 }) {
				var told [][]string
				for _, q := range checks {
					told = append(told, filedIn(q))
				}
				t.Fatalf("the same request after that: %s (%s), checked %d times, told of %q; want it filed, and checked with no issue filed", r.Output, r.Status, len(checks), told)
			}
		})
	}
}

// The answer "filed" counts only where the request check was told of issues
// filed: anywhere else it is no verdict, nothing is filed, the voice hears
// that the check gave no verdict, and no held write is logged.
func TestFiledWithNoIssueFiledIsNoVerdict(t *testing.T) {
	g := newFiledRig(yesToAll, standing(saysFiled))
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	g.m.room("It squeaks in the rain too.")
	r := g.file(context.Background(), "call-1", "The gate squeaks")
	if r.Status != StatusError || !strings.Contains(r.Output, "the check whether the request still stands gave no verdict") || len(g.writer.titles()) != 0 || len(g.heldLines()) != 0 {
		t.Fatalf("\"filed\" with no issue filed: %s (%s), written %q, logged %q; want an error that the check gave no verdict, nothing filed, no held write", r.Output, r.Status, g.writer.titles(), g.log())
	}
}

// The model's "filed" is a verdict only where the question names issues filed,
// whatever its capitals and spaces; without them it is an error.
func TestCheckRequestStandsTakesFiledOnlyWithIssuesFiled(t *testing.T) {
	const conversation = `"conversation":[{"exchange":1,"speaker":"room","words":"Wispr, file the squeaky gate in garden."},{"exchange":1,"speaker":"assistant","words":"(checking the request)"}],"projects":["GARDEN"],"chosen":"GARDEN","title":"Squeaky gate"`
	for _, tc := range []struct {
		question, answer string
		want             StandsVerdict // "": an error
	}{
		{`{` + conversation + `,"filed":["The gate squeaks"]}`, `{"evidence":"the squeaky gate","kind":"confirm","verdict":"filed"}`, saysFiled},
		{`{` + conversation + `,"filed":["The gate squeaks"]}`, `{"evidence":"the squeaky gate","kind":"confirm","verdict":" Filed "}`, saysFiled},
		{`{` + conversation + `,"filed":["The gate squeaks"]}`, `{"evidence":"the squeaky gate","kind":"confirm","verdict":"stands"}`, Stands},
		{`{` + conversation + `}`, `{"evidence":"the squeaky gate","kind":"confirm","verdict":"filed"}`, ""},
		{`{` + conversation + `,"filed":[]}`, `{"evidence":"the squeaky gate","kind":"confirm","verdict":"filed"}`, ""},
	} {
		var q ProjectQuestion
		if err := json.Unmarshal([]byte(tc.question), &q); err != nil {
			t.Fatal(err)
		}
		got, err := CheckRequestStands(context.Background(), &reviewClient{answer: tc.answer}, &q)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("question %s, answer %s: verdict %q, error %v; want %q", tc.question, tc.answer, got, err, tc.want)
		}
	}
}

// A take-back heard with a repeat holds the write as a take-back does. The
// readings with the words that can be the voice's own heard back find that the
// room took the request back; those without them find the issue filed already.
// The less certain answer, falls, holds: nothing is filed, the voice has the
// room say the key, and the set logs "request falls".
func TestATakeBackWithARepeatHoldsAsFalls(t *testing.T) {
	ctx := context.Background()
	g := newFiledRig(yesToAll, sameThing)
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	if r := g.file(ctx, "call-1", "The gate squeaks"); r.Status != StatusOK {
		t.Fatalf("the first call: %s; want it filed", r.Output)
	}
	g.m.room("Wispr, the gate squeaks, file it in garden.")
	g.m.echo("Leave it.")
	r := g.file(ctx, "call-2", "Squeaky gate")
	want := []string{"voice: held a write: request falls project GARDEN call call-2"}
	_, checks := g.asked("Squeaky gate")
	answers := map[StandsVerdict]bool{}
	for _, q := range checks {
		v, _ := sameThing(ctx, q)
		answers[v] = true
	}
	if !answers[Falls] || !answers[saysFiled] {
		t.Fatalf("control: the request checks found %v; want both falls and filed", answers)
	}
	if len(g.writer.titles()) != 1 || !heldTold(r.Output, "GARDEN") || !slices.Equal(g.log(), want) {
		t.Fatalf("a take-back with a repeat: %s (%s), written %q, logged %q; want nothing more filed, the key asked for, and %q logged", r.Output, r.Status, g.writer.titles(), g.log(), want)
	}
}

// A request check that finds the issue filed leaves the question about another
// issue as it was: the question about the lamp, sent twice in the exchange,
// goes again as it is to the next call for the lamp, and the room is not yet
// asked for the key.
func TestAnIssueFiledAlreadyLeavesAnotherIssuesQuestion(t *testing.T) {
	ctx := context.Background()
	lampUnsure := func(q *ProjectQuestion) ProjectVerdict {
		if thing(q.Title) == "lamp" {
			return ProjectUnsure
		}
		return ProjectNamed
	}
	const question = "Do you mean the GARDEN project?"
	g := newFiledRig(lampUnsure, sameThing)
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	if r := g.file(ctx, "call-1", "The gate squeaks"); r.Status != StatusOK {
		t.Fatalf("the gate: %s; want it filed", r.Output)
	}
	g.m.room("And the lamp on the garden shelf flickers.")
	if r := g.file(ctx, "call-2", "The lamp flickers"); !strings.Contains(r.Output, question) {
		t.Fatalf("control: the lamp: %s; want the question", r.Output)
	}
	g.m.room("Hmm.")
	if r := g.file(ctx, "call-3", "The lamp flickers"); !strings.Contains(r.Output, question) {
		t.Fatalf("control: the lamp again: %s; want the question a second time", r.Output)
	}
	if r := g.file(ctx, "call-4", "Squeaky gate"); !filedTold(r, "GARDEN-1", "The gate squeaks") {
		t.Fatalf("the gate again: %s (%s), written %q; want the voice told that it is GARDEN-1", r.Output, r.Status, g.writer.titles())
	}
	if r := g.file(ctx, "call-5", "The lamp flickers"); !strings.Contains(r.Output, question) || strings.Contains(r.Output, "the project's key") {
		t.Fatalf("the lamp after that: %s; want the question sent again as it is, and no key asked for", r.Output)
	}
}

// A request check that finds the issue filed does what a filing does: the
// room's yes to the question about it is spent, and that question ends. The
// room says yes to the question about the squeaky gate, which the check finds
// filed as GARDEN-1. Then an issue in DOCS, asked for before the question,
// files, since no question waits; and the lamp, with a review that takes the
// yes for it, files nothing: the yes was spent, and the room is asked.
func TestAnIssueFiledAlreadySpendsTheYesAndEndsItsQuestion(t *testing.T) {
	ctx := context.Background()
	review := func(q *ProjectQuestion) ProjectVerdict {
		if q.Title == "Squeaky gate" && lastRoomWords(q) != "Yes." {
			return ProjectUnsure
		}
		return ProjectNamed
	}
	filedOnTheYes := func(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
		if len(filedIn(q)) > 0 && q.Title == "Squeaky gate" && lastRoomWords(q) == "Yes." {
			return saysFiled, nil
		}
		return Stands, nil
	}
	const question = "Do you mean the GARDEN project?"
	g := newFiledRig(review, filedOnTheYes)
	g.m.room("Wispr, file an issue in garden: the gate squeaks, and one in docs: the page is blank.")
	if r := g.file(ctx, "call-1", "The gate squeaks"); r.Status != StatusOK {
		t.Fatalf("the gate: %s; want it filed", r.Output)
	}
	if r := g.file(ctx, "call-2", "Squeaky gate"); !strings.Contains(r.Output, question) {
		t.Fatalf("control: the squeaky gate: %s; want the question", r.Output)
	}
	g.m.room("Yes.")
	if r := g.file(ctx, "call-3", "Squeaky gate"); !filedTold(r, "GARDEN-1", "The gate squeaks") {
		t.Fatalf("the squeaky gate after the yes: %s (%s), written %q; want the voice told that it is GARDEN-1", r.Output, r.Status, g.writer.titles())
	}
	if r := g.set.Run(ctx, g.m.call("call-4", "DOCS", "The page is blank")); r.Status != StatusOK {
		t.Fatalf("the page in docs after that: %s (%s); want it filed, with no question waiting", r.Output, r.Status)
	}
	if r := g.file(ctx, "call-5", "The lamp flickers"); r.Status == StatusOK || slices.Contains(g.writer.titles(), "The lamp flickers") {
		t.Fatalf("the lamp on the spent yes: %s (%s), written %q; want nothing filed", r.Output, r.Status, g.writer.titles())
	}
}

// As above, where the check right before the write finds the issue filed:
// the squeaky gate was reviewed, with the room's yes, while the gate's write
// was open, and its check before the write finds it filed as GARDEN-1. The yes
// is spent there too, and not given back when the call ends: the lamp, with a
// review that takes the yes for it, files nothing.
func TestAnIssueFiledAtTheCheckBeforeTheWriteSpendsTheYes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		review := func(q *ProjectQuestion) ProjectVerdict {
			if q.Title == "Squeaky gate" && lastRoomWords(q) != "Yes." {
				return ProjectUnsure
			}
			return ProjectNamed
		}
		filedOnTheYes := func(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
			if len(filedIn(q)) > 0 && q.Title == "Squeaky gate" && lastRoomWords(q) == "Yes." {
				return saysFiled, nil
			}
			return Stands, nil
		}
		g := newFiledRig(review, filedOnTheYes)
		written := make(chan struct{})
		g.writer.hooks["The gate squeaks"] = func(context.Context) error {
			<-written
			return nil
		}
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		gate := make(chan Result, 1)
		go func() { gate <- g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")) }()
		synctest.Wait() // the gate's write is open
		if r := g.file(ctx, "call-2", "Squeaky gate"); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
			close(written)
			<-gate
			t.Fatalf("control: the squeaky gate: %s; want the question", r.Output)
		}
		g.m.room("Yes.")
		squeaky := make(chan Result, 1)
		go func() { squeaky <- g.set.Run(ctx, g.m.call("call-3", "GARDEN", "Squeaky gate")) }()
		synctest.Wait() // reviewed with the yes, it waits for the turn
		close(written)
		if r := <-gate; r.Status != StatusOK {
			<-squeaky
			t.Fatalf("control: the gate: %s; want it filed", r.Output)
		}
		if r := <-squeaky; !filedTold(r, "GARDEN-1", "The gate squeaks") {
			t.Fatalf("control: the squeaky gate at its check before the write: %s (%s), written %q; want the voice told that it is GARDEN-1", r.Output, r.Status, g.writer.titles())
		}
		if r := g.file(ctx, "call-4", "The lamp flickers"); r.Status == StatusOK || slices.Contains(g.writer.titles(), "The lamp flickers") {
			t.Fatalf("the lamp on the spent yes: %s (%s), written %q; want nothing filed", r.Output, r.Status, g.writer.titles())
		}
	})
}

// A write that panics, or that is cancelled while it is sent, gives up its
// project's turn to write: another issue there files after it.
func TestAWriteThatPanicsOrIsCancelledGivesUpTheTurn(t *testing.T) {
	const request = "Wispr, file two issues in garden: the gate squeaks, and the lamp flickers."
	t.Run("panic", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newFiledRig(yesToAll, sameThing)
			g.writer.hooks["The gate squeaks"] = func(context.Context) error { panic("the writer broke") }
			g.m.room(request)
			var p any
			func() {
				defer func() { p = recover() }()
				g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks"))
			}()
			if p == nil {
				t.Fatal("control: the gate's write did not panic")
			}
			filesWithin(t, g, "call-2", "The lamp flickers")
		})
	})
	t.Run("cancelled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newFiledRig(yesToAll, sameThing)
			g.writer.hooks["The gate squeaks"] = func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}
			g.m.room(request)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan Result, 1)
			go func() { done <- g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")) }()
			synctest.Wait() // the gate's write is sent
			cancel()
			if r := <-done; r.Status != StatusCancelled {
				t.Fatalf("control: the gate: %s (%s); want it cancelled", r.Output, r.Status)
			}
			filesWithin(t, g, "call-2", "The lamp flickers")
		})
	})
}

// A call that waits for its turn to write stops waiting when its context ends:
// it files nothing and ends at once, while the write before it is still held.
// The control: the call waited while that write was held.
func TestWaitingForTheTurnToWriteEndsWithTheCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newFiledRig(yesToAll, sameThing)
		release := make(chan struct{})
		g.writer.hooks["The gate squeaks"] = func(context.Context) error {
			<-release
			return nil
		}
		g.m.room("Wispr, file two issues in garden: the gate squeaks, and the lamp flickers.")
		first := make(chan Result, 1)
		go func() { first <- g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks")) }()
		synctest.Wait() // the gate's write is held
		ctx, cancel := context.WithCancel(context.Background())
		second := make(chan Result, 1)
		go func() { second <- g.set.Run(ctx, g.m.call("call-2", "GARDEN", "The lamp flickers")) }()
		synctest.Wait()
		select {
		case r := <-second:
			close(release)
			<-first
			t.Fatalf("control: the lamp did not wait for the gate's write: %s (%s), written %q", r.Output, r.Status, g.writer.titles())
		default:
		}
		cancel()
		synctest.Wait()
		select {
		case r := <-second:
			if r.Status != StatusCancelled {
				close(release)
				<-first
				t.Fatalf("the lamp, cancelled while it waited: %s (%s); want it cancelled", r.Output, r.Status)
			}
		default:
			close(release)
			<-first
			<-second
			t.Fatal("the lamp still waited for its turn to write after its call was cancelled")
		}
		close(release)
		if r := <-first; r.Status != StatusOK || !slices.Equal(g.writer.titles(), []string{"The gate squeaks"}) {
			t.Fatalf("the gate: %s, written %q; want the gate alone filed", r.Output, g.writer.titles())
		}
	})
}

// bothClient answers the review with a yes and the request check with stands,
// and keeps each question that it was sent, by its instructions.
type bothClient struct {
	llm.Client
	mu              sync.Mutex
	reviews, checks []string
}

func (c *bothClient) CompleteJSON(_ context.Context, messages []llm.Message, _ map[string]any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if messages[0].Content == projectReviewPrompt {
		c.reviews = append(c.reviews, messages[1].Content)
		return json.RawMessage(`{"evidence":"in garden","kind":"project","verdict":"yes"}`), nil
	}
	c.checks = append(c.checks, messages[1].Content)
	return json.RawMessage(`{"evidence":"","kind":"other","verdict":"stands"}`), nil
}

// The review is told nothing of the issues filed: each question it gets is,
// byte for byte, the conversation, the keys, the project and the title, as it
// was before there was a "filed". Only the request check gets them, as
// "filed" after the title: a call for another issue in the project, in a room
// that said one line, is checked for that.
func TestOnlyTheRequestCheckIsToldTheIssuesFiled(t *testing.T) {
	client := &bothClient{}
	m := newMeeting()
	set := New(&Config{Writer: &keyWriter{}, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} },
		NamesProject: func(ctx context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			return ReviewProject(ctx, client, q)
		},
		RequestStands: func(ctx context.Context, q *ProjectQuestion) (StandsVerdict, error) {
			return CheckRequestStands(ctx, client, q)
		}})
	m.room("Wispr, file two issues in garden: the gate squeaks, and the lamp flickers.")
	for i, title := range []string{"The gate squeaks", "The lamp flickers"} {
		if r := set.Run(context.Background(), m.call("call-"+strconv.Itoa(i+1), "GARDEN", title)); r.Status != StatusOK {
			t.Fatalf("%s: %s; want it filed", title, r.Output)
		}
	}
	type asked struct {
		Conversation []Said   `json:"conversation"`
		Projects     []string `json:"projects"`
		Chosen       string   `json:"chosen"`
		Title        string   `json:"title"`
	}
	for _, sent := range client.reviews {
		var q asked
		if err := json.Unmarshal([]byte(sent), &q); err != nil {
			t.Fatal(err)
		}
		if again, _ := json.Marshal(q); string(again) != sent || strings.Contains(sent, `"filed"`) {
			t.Errorf("the review was sent\n%s\nwant\n%s", sent, again)
		}
	}
	type checked struct {
		asked
		Filed []string `json:"filed"`
	}
	lamp := 0
	for _, sent := range client.checks {
		var q checked
		if err := json.Unmarshal([]byte(sent), &q); err != nil {
			t.Fatal(err)
		}
		again, _ := json.Marshal(q)
		if q.Title == "The lamp flickers" {
			lamp++
			if string(again) != sent || !slices.Equal(q.Filed, []string{"The gate squeaks"}) {
				t.Errorf("the lamp's request check was sent\n%s\nwant the gate filed, after the title", sent)
			}
		}
	}
	if len(client.reviews) == 0 || lamp == 0 {
		t.Fatalf("the review was asked %d times, and the lamp's request check %d times; want both asked", len(client.reviews), lamp)
	}
}

// The request check is asked twice for each reading, side by side, when it is
// asked at all: when the room said more than one line in what the review
// reads, or when an issue was filed in the project from it. One request in a
// quiet room still makes no request check, also after an issue filed in
// another project, in another meeting, or in an exchange that the review does
// not read.
func TestTheRequestCheckIsAskedTwiceForEachReading(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(*filedRig)
		want  int
	}{
		{"one request in a quiet room", func(*filedRig) {}, 0},
		{"a second line of the room's", func(g *filedRig) { g.m.room("It squeaks in the rain too.") }, 2},
		{"a second line and words heard back, two readings", func(g *filedRig) {
			g.m.room("It squeaks in the rain too.")
			g.m.echo("Yes.")
		}, 4},
		{"an issue filed", func(g *filedRig) {
			g.use(nil, standsToAll)
			if r := g.file(ctx, "call-0", "The lamp flickers"); r.Status != StatusOK {
				panic("the lamp was not filed: " + r.Output)
			}
		}, 2},
		{"an issue filed in another project", func(g *filedRig) {
			g.use(nil, standsToAll)
			if r := g.set.Run(ctx, g.m.call("call-0", "DOCS", "The page is blank")); r.Status != StatusOK {
				panic("the page was not filed: " + r.Output)
			}
		}, 0},
		{"an issue filed in another meeting", func(g *filedRig) {
			g.use(nil, standsToAll)
			other := newMeeting()
			other.room("Wispr, the lamp flickers, file it in garden.")
			call := other.call("call-0", "GARDEN", "The lamp flickers")
			call.SessionID = "meeting-2"
			if r := g.set.Run(ctx, call); r.Status != StatusOK || len(g.writer.titles()) != 1 {
				panic("the lamp was not filed in the other meeting: " + r.Output)
			}
		}, 0},
		{"an issue filed in an exchange that the review does not read", func(g *filedRig) {
			g.use(nil, standsToAll)
			if r := g.file(ctx, "call-0", "The lamp flickers"); r.Status != StatusOK {
				panic("the lamp was not filed: " + r.Output)
			}
			g.m.next()
			g.m.next()
			g.m.room("Wispr, the gate squeaks, file it in garden.")
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFiledRig(yesToAll, sameThing)
			g.m.room("Wispr, file an issue in garden: the gate squeaks.")
			tc.setup(g)
			r := g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks"))
			if _, checks := g.asked("The gate squeaks"); r.Status != StatusOK || len(checks) != tc.want {
				t.Fatalf("%s (%s), %d request checks; want it filed after %d", r.Output, r.Status, len(checks), tc.want)
			}
		})
	}
}

// secondSays is a request check whose first answer stands and whose second is
// v, or err.
func secondSays(v StandsVerdict, err error) func(context.Context, *ProjectQuestion) (StandsVerdict, error) {
	var n atomic.Int32
	return func(context.Context, *ProjectQuestion) (StandsVerdict, error) {
		if n.Add(1) == 1 {
			return Stands, nil
		}
		return v, err
	}
}

// The model's answer to the same words varies. Of the two answers for a
// reading, one falls: nothing is filed, the voice has the room say the key,
// and the set logs one held write, "request falls". One finds the issue filed
// already and one is unsure: unsure holds, as the less certain, so the voice
// has the room say the key, and the set logs "request unsure". One fails:
// nothing is filed, the voice hears that the model gave no answer, and the set
// logs the failure, not a held write.
func TestTheLessCertainOfTheTwoRequestChecksHolds(t *testing.T) {
	ctx := context.Background()
	t.Run("one falls", func(t *testing.T) {
		g := newFiledRig(yesToAll, secondSays(Falls, nil))
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		g.m.room("Oh, it was oiled this morning.")
		r := g.file(ctx, "call-1", "The gate squeaks")
		want := []string{"voice: held a write: request falls project GARDEN call call-1"}
		if len(g.writer.titles()) != 0 || !heldTold(r.Output, "GARDEN") || !slices.Equal(g.log(), want) {
			t.Fatalf("one answer of two falls: %s (%s), written %q, logged %q; want nothing filed, the key asked for, and %q logged", r.Output, r.Status, g.writer.titles(), g.log(), want)
		}
	})
	t.Run("one finds it filed, one unsure", func(t *testing.T) {
		var n atomic.Int32
		g := newFiledRig(yesToAll, func(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
			if q.Title != "Squeaky gate" {
				return Stands, nil
			}
			if n.Add(1)%2 == 1 {
				return saysFiled, nil
			}
			return StandsUnsure, nil
		})
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		g.file(ctx, "call-1", "The gate squeaks")
		r := g.file(ctx, "call-2", "Squeaky gate")
		want := []string{"voice: held a write: request unsure project GARDEN call call-2"}
		if !slices.Equal(g.writer.titles(), []string{"The gate squeaks"}) || !heldTold(r.Output, "GARDEN") || !slices.Equal(g.heldLines(), want) {
			t.Fatalf("one answer filed, one unsure: %s (%s), written %q, logged %q; want the gate alone, the key asked for, and %q logged", r.Output, r.Status, g.writer.titles(), g.log(), want)
		}
	})
	t.Run("one fails", func(t *testing.T) {
		g := newFiledRig(yesToAll, secondSays("", errors.New("the model is away")))
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		g.m.room("It squeaks in the rain too.")
		r := g.file(ctx, "call-1", "The gate squeaks")
		logged := g.log()
		if r.Status != StatusError || !strings.Contains(r.Output, "nothing was filed") || len(g.writer.titles()) != 0 || len(g.heldLines()) != 0 ||
			len(logged) != 1 || !strings.Contains(logged[0], "the model is away") {
			t.Fatalf("one answer of two fails: %s (%s), written %q, logged %q; want an error that files nothing, and the failure alone logged", r.Output, r.Status, g.writer.titles(), logged)
		}
	})
}

// The voice is told each issue filed that the request check was told of, by key
// and title, in the order of their titles, and that another issue is filed when
// the room says that it means another one. The request check gets the titles in
// that order too, whatever order they were filed in. An issue whose write
// Dispatch gave no clear answer is told by its title alone, and the voice has
// the room look for it in Dispatch: it gets no key.
func TestTheVoiceIsToldEachIssueFiled(t *testing.T) {
	ctx := context.Background()
	t.Run("one", func(t *testing.T) {
		g := newFiledRig(yesToAll, sameThing)
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		g.file(ctx, "call-1", "The gate squeaks")
		r := g.file(ctx, "call-2", "Squeaky gate")
		const want = `{"already_filed":"This issue is in Dispatch already, as GARDEN-1 \"The gate squeaks\". This call filed nothing more. Tell the room that it is filed as GARDEN-1. If the room says that it means another issue, call file_issue again for it.","act":"a1","key":"GARDEN-1","link":"dispatch://GARDEN-1"}`
		if r.Status != StatusRefused || r.Output != want {
			t.Fatalf("the voice was told (%s)\n%s\nwant\n%s", r.Status, r.Output, want)
		}
	})
	t.Run("two", func(t *testing.T) {
		const want = `{"already_filed":"This issue is in Dispatch already, as one of GARDEN-2 \"The gate squeaks\", GARDEN-1 \"The lamp flickers\". This call filed nothing more. Tell the room that it is filed as one of GARDEN-2, GARDEN-1. If the room says that it means another issue, call file_issue again for it."}`
		for range 16 {
			g := newFiledRig(yesToAll, sameThing)
			g.m.room("Wispr, file two issues in garden: the lamp flickers, and the gate squeaks.")
			g.file(ctx, "call-1", "The lamp flickers")
			g.file(ctx, "call-2", "The gate squeaks")
			r := g.file(ctx, "call-3", "Squeaky gate")
			_, checks := g.asked("Squeaky gate")
			if r.Status != StatusRefused || r.Output != want || len(checks) == 0 || !slices.Equal(filedIn(checks[0]), []string{"The gate squeaks", "The lamp flickers"}) {
				var told []string
				if len(checks) > 0 {
					told = filedIn(checks[0])
				}
				t.Fatalf("the voice was told (%s)\n%s\nwant\n%s\nand the request check was told of %q", r.Status, r.Output, want, told)
			}
		}
	})
	t.Run("one filed, one with no answer", func(t *testing.T) {
		g := newFiledRig(yesToAll, sameThing)
		g.writer.hooks["The gate squeaks"] = func(context.Context) error { return &dispatch.Refusal{Status: http.StatusGatewayTimeout} }
		g.m.room("Wispr, file two issues in garden: the lamp flickers, and the gate squeaks.")
		g.file(ctx, "call-1", "The lamp flickers")
		g.file(ctx, "call-2", "The gate squeaks")
		r := g.file(ctx, "call-3", "Squeaky gate")
		const want = `{"error":"This call filed nothing: Dispatch gave no answer when this issue was sent to it before, as \"The gate squeaks\", so the issue can be there. Or it is in Dispatch already, as GARDEN-1 \"The lamp flickers\". Tell the room to look for it in Dispatch, or that it is filed as GARDEN-1. If the room says that it means another issue, call file_issue again for it."}`
		if r.Status != StatusRefused || r.Output != want || !slices.Equal(g.writer.titles(), []string{"The lamp flickers"}) {
			t.Fatalf("the voice was told (%s)\n%s\nwant\n%s\nwritten %q; want the lamp alone", r.Status, r.Output, want, g.writer.titles())
		}
	})
}

// cancelOnText is a voice record that ends a call when the text that the call
// writes is stored, right before the call waits for its turn to write.
type cancelOnText struct {
	runnerStore
	cancel func()
}

func (s *cancelOnText) SetVoiceItem(id int64, u *storage.VoiceItemUpdate) error {
	if u.Text != "" {
		s.cancel()
	}
	return s.runnerStore.SetVoiceItem(id, u)
}

// A call that ends right before its turn to write, while the turn is free,
// files nothing, and leaves the turn free: the next issue of the project files
// then. The wait can take the free turn or see the end, at random, so the call
// is made often.
func TestACallThatEndsBeforeItsTurnFilesNothing(t *testing.T) {
	for range 32 {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			writer, m := &keyWriter{}, newMeeting()
			set := New(&Config{Writer: writer, Store: &cancelOnText{cancel: cancel}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} },
				NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectNamed, nil }, RequestStands: standsToAll})
			m.room("Wispr, file an issue in garden: the gate squeaks.")
			r := set.Run(ctx, m.call("call-1", "GARDEN", "The gate squeaks"))
			cancel()
			if r.Status != StatusCancelled || len(writer.titles()) != 0 {
				t.Fatalf("a call that ended before its turn: %s (%s), written %q; want it cancelled and nothing written", r.Output, r.Status, writer.titles())
			}
			m.room("Wispr, the lamp flickers, file it in garden too.")
			next, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			if r := set.Run(next, m.call("call-2", "GARDEN", "The lamp flickers")); r.Status != StatusOK || !slices.Equal(writer.titles(), []string{"The lamp flickers"}) {
				t.Fatalf("the next issue of the project: %s (%s), written %q; want it filed within a minute", r.Output, r.Status, writer.titles())
			}
		})
	}
}

// undoWriter is a keyWriter that keeps each key it closed, after close, when
// that is set, lets it: close can hold the undo's write open, or fail it.
type undoWriter struct {
	keyWriter
	close  func() error
	closed []string
}

func (w *undoWriter) CloseIssue(_ context.Context, key, _ string) error {
	w.mu.Lock()
	hook := w.close
	w.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = append(w.closed, key)
	return nil
}

// newUndoRig is a filedRig whose writer is an undoWriter, with a review that
// says yes to all and the request check stands.
func newUndoRig(stands func(context.Context, *ProjectQuestion) (StandsVerdict, error)) (*filedRig, *undoWriter) {
	g := newFiledRig(yesToAll, stands)
	w := &undoWriter{keyWriter: keyWriter{hooks: map[string]func(context.Context) error{}}}
	g.writer, g.set.actConfig.Writer = &w.keyWriter, w
	return g, w
}

// undoCall is the voice's call to undo act in meeting-1.
func undoCall(id, act string) Call {
	return Call{ID: id, Name: "undo", Args: json.RawMessage(`{"act":"` + act + `"}`), SessionID: "meeting-1", Exchange: 1}
}

// closedKeys is what w closed so far.
func (w *undoWriter) closedKeys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.closed)
}

// The room has the gate undone and asks for it again, and the voice sends the
// undo and the new call at once. While the undo is open the gate counts as
// undone for another title: the new call files, also where the undo began
// while the model read and the request check was told of the gate. GARDEN-1 is
// closed, and one new issue is written; no held write is logged. The same
// title files nothing while the undo is open: the voice is told that GARDEN-1
// is being undone and to call again when the undo has ended, and its next call
// then files one.
func TestAnUndoAndTheSameRequestAtOnceFileOneNewIssue(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		during      bool // the undo begins while the model reads
	}{
		{"another title", "Squeaky gate", false},
		{"the same title", "The gate squeaks", false},
		{"another title, the undo begun while the model reads", "Squeaky gate", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g, w := newUndoRig(sameThing)
				ctx := context.Background()
				g.m.room("Wispr, file an issue in garden: the gate squeaks.")
				first := g.file(ctx, "call-1", "The gate squeaks")
				act := actRe.FindStringSubmatch(first.Output)
				if first.Status != StatusOK || act == nil {
					t.Fatalf("control: the gate: %s; want it filed", first.Output)
				}
				closing, release := make(chan struct{}), make(chan struct{})
				w.close = func() error {
					close(closing)
					<-release
					return nil
				}
				g.m.room("Undo that, and file it again in garden as: " + tc.title)
				undone := make(chan Result, 1)
				undo := func() {
					go func() { undone <- g.set.Run(ctx, undoCall("undo-1", act[1])) }()
					<-closing
				}
				if tc.during {
					g.during = func(*meeting) { undo() }
				} else {
					undo()
				}
				r := g.set.Run(ctx, g.m.call("call-2", "GARDEN", tc.title))
				close(release)
				u := <-undone
				if tc.title == "The gate squeaks" {
					if r.Status != StatusRefused || !strings.Contains(r.Output, "GARDEN-1, the same issue, is being undone now") || !slices.Equal(g.writer.titles(), []string{"The gate squeaks"}) {
						t.Fatalf("the same title while the undo is open: %s (%s), written %q; want it told that GARDEN-1 is being undone, nothing written", r.Output, r.Status, g.writer.titles())
					}
					r = g.set.Run(ctx, g.m.call("call-3", "GARDEN", tc.title))
				}
				want := []string{"The gate squeaks", tc.title}
				if u.Status != StatusOK || r.Status != StatusOK || !slices.Equal(g.writer.titles(), want) || !slices.Equal(w.closedKeys(), []string{"GARDEN-1"}) || len(g.heldLines()) != 0 {
					t.Fatalf("the undo %s, the new call %s (%s), written %q, closed %q, logged %q; want GARDEN-1 closed, %q written, no held write", u.Output, r.Output, r.Status, g.writer.titles(), w.closedKeys(), g.log(), want)
				}
			})
		})
	}
}

// An undo that fails leaves its issue filed: while it was open, the new call
// filed Squeaky gate beside it (a limit that is accepted), and once it has
// failed, GARDEN-1 counts again: a later call for the gate is told that it is
// filed, and nothing more is written.
func TestAnUndoThatFailsLeavesItsIssueFiled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, w := newUndoRig(sameThing)
		ctx := context.Background()
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		first := g.file(ctx, "call-1", "The gate squeaks")
		act := actRe.FindStringSubmatch(first.Output)
		if first.Status != StatusOK || act == nil {
			t.Fatalf("control: the gate: %s; want it filed", first.Output)
		}
		closing, release := make(chan struct{}), make(chan struct{})
		w.close = func() error {
			close(closing)
			<-release
			return &dispatch.Refusal{Status: http.StatusForbidden}
		}
		g.m.room("Undo that, and file it again in garden as: Squeaky gate")
		undone := make(chan Result, 1)
		go func() { undone <- g.set.Run(ctx, undoCall("undo-1", act[1])) }()
		<-closing
		if r := g.set.Run(ctx, g.m.call("call-2", "GARDEN", "Squeaky gate")); r.Status != StatusOK {
			close(release)
			<-undone
			t.Fatalf("control: the new call while the undo is open: %s (%s); want it filed", r.Output, r.Status)
		}
		close(release)
		if u := <-undone; u.Status == StatusOK {
			t.Fatalf("control: the undo: %s; want it failed", u.Output)
		}
		g.m.room("Wispr, the gate still squeaks, file it in garden.")
		r := g.file(ctx, "call-3", "Gate squeak")
		_, checks := g.asked("Gate squeak")
		if r.Status != StatusRefused || !strings.Contains(r.Output, "GARDEN-1") || len(checks) == 0 || !slices.Contains(filedIn(checks[0]), "The gate squeaks") ||
			!slices.Equal(g.writer.titles(), []string{"The gate squeaks", "Squeaky gate"}) || len(w.closedKeys()) != 0 {
			t.Fatalf("a later call for the gate: %s (%s), written %q, closed %q; want it told GARDEN-1 is filed, nothing more written", r.Output, r.Status, g.writer.titles(), w.closedKeys())
		}
	})
}

// The same title filed in a second project: the second result starts with what
// the voice tells the room, with both keys, "Filed as DOCS-2. An issue with
// this title is also filed as GARDEN-1.", and still names the first issue.
func TestTheSameTitleInAnotherProjectTellsTheRoomBothKeys(t *testing.T) {
	g := newFiledRig(yesToAll, standsToAll)
	ctx := context.Background()
	g.m.room("Wispr, file the gate squeaks in garden, and also in docs.")
	if r := g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")); r.Status != StatusOK ||
		!strings.HasPrefix(r.Output, `{"filed":"The issue is filed as GARDEN-1, and the room has not heard it. Tell the room exactly this: \"Filed as GARDEN-1.\""`) {
		t.Fatalf("control: the gate in GARDEN: %s (%s); want it filed, with the filed text first", r.Output, r.Status)
	}
	r := g.set.Run(ctx, g.m.call("call-2", "DOCS", "The gate squeaks"))
	if r.Status != StatusOK ||
		!strings.HasPrefix(r.Output, `{"filed":"The issue is filed as DOCS-2, and the room has not heard it. Tell the room exactly this: \"Filed as DOCS-2. An issue with this title is also filed as GARDEN-1.\""`) ||
		!strings.Contains(r.Output, `"also_filed":"An issue with this title is also in another project, as GARDEN-1 (act a1)."`) {
		t.Fatalf("the gate in DOCS: %s (%s), written %q; want it filed, the voice told first to say both keys, and GARDEN-1 named", r.Output, r.Status, g.writer.titles())
	}
}

// A key said as an ordinary word can be read as the project: "Wispr, raise it
// in the gardening docs repo, the install guide has a typo." is filed in DOCS
// on the review's yes (a limit that is accepted). The result starts with what
// the voice tells the room, exactly "Filed as DOCS-1.", and then gives the
// issue's key and link, so the room hears where it went. "Undo that." right
// after closes exactly DOCS-1, and its result starts with "Undone.".
func TestAKeySaidAsAWordNamesTheIssueAndCanBeUndone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, w := newUndoRig(sameThing)
		ctx := context.Background()
		g.m.room("Wispr, raise it in the gardening docs repo, the install guide has a typo.")
		r := g.set.Run(ctx, g.m.call("call-1", "DOCS", "The install guide has a typo"))
		act := actRe.FindStringSubmatch(r.Output)
		if r.Status != StatusOK || act == nil || !strings.Contains(r.Output, `"key":"DOCS-1"`) || !strings.Contains(r.Output, `"link":"dispatch://DOCS-1"`) ||
			!strings.HasPrefix(r.Output, `{"filed":"The issue is filed as DOCS-1, and the room has not heard it. Tell the room exactly this: \"Filed as DOCS-1.\""`) {
			t.Fatalf("the typo: %s (%s); want it filed, the voice told first to say \"Filed as DOCS-1.\", then DOCS-1 and its link", r.Output, r.Status)
		}
		g.m.wispr("Filed as DOCS-1.")
		g.m.room("Undo that.")
		u := g.set.Run(ctx, undoCall("undo-1", act[1]))
		if u.Status != StatusOK || !strings.HasPrefix(u.Output, `{"undone":"DOCS-1 is undone, and the room has not heard it. Tell the room exactly this: \"Undone.\""`) ||
			!slices.Equal(w.closedKeys(), []string{"DOCS-1"}) || !slices.Equal(g.writer.titles(), []string{"The install guide has a typo"}) {
			t.Fatalf("Undo that.: %s (%s), closed %q, written %q; want DOCS-1 closed, and the voice told first to say \"Undone.\"", u.Output, u.Status, w.closedKeys(), g.writer.titles())
		}
	})
}

// A call for the same title while the undo of its issue is open forgets
// nothing: the gate is filed as GARDEN-1 and the room has it undone; while the
// undo's write is open, a call for the gate is told that GARDEN-1 is being
// undone, and to call again when the undo has ended, and files nothing. When
// the undo then fails, GARDEN-1 still counts: a later call for the gate is told
// that it is filed, and nothing more is written. When the undo ends well, the
// later call files the gate once more. The control: with no call during the
// undo, the same.
func TestASameTitleCallDuringAnUndoForgetsNothing(t *testing.T) {
	for _, tc := range []struct {
		name          string
		during, fails bool // a call for the gate while the undo is open; the undo fails
	}{
		{"control: the undo fails, no call while it is open", false, true},
		{"the undo fails", true, true},
		{"the undo ends well", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g, w := newUndoRig(sameThing)
				ctx := context.Background()
				g.m.room("Wispr, file an issue in garden: the gate squeaks.")
				first := g.file(ctx, "call-1", "The gate squeaks")
				act := actRe.FindStringSubmatch(first.Output)
				if first.Status != StatusOK || act == nil {
					t.Fatalf("control: the gate: %s; want it filed", first.Output)
				}
				closing, release := make(chan struct{}), make(chan struct{})
				w.close = func() error {
					close(closing)
					<-release
					if tc.fails {
						return &dispatch.Refusal{Status: http.StatusForbidden}
					}
					return nil
				}
				g.m.room("Undo that.")
				undone := make(chan Result, 1)
				go func() { undone <- g.set.Run(ctx, undoCall("undo-1", act[1])) }()
				<-closing
				if tc.during {
					if r := g.set.Run(ctx, g.m.call("call-2", "GARDEN", "The gate squeaks")); r.Status != StatusRefused || !strings.Contains(r.Output, "GARDEN-1, the same issue, is being undone now. Call file_issue again when the undo has ended.") {
						close(release)
						<-undone
						t.Fatalf("the gate while its undo is open: %s (%s); want it told that GARDEN-1 is being undone", r.Output, r.Status)
					}
				}
				close(release)
				if u := <-undone; (u.Status == StatusOK) == tc.fails {
					t.Fatalf("control: the undo: %s (%s); want it failed %v", u.Output, u.Status, tc.fails)
				}
				g.m.room("Wispr, the gate still squeaks, file it in garden.")
				r := g.file(ctx, "call-3", "The gate squeaks")
				if tc.fails && (r.Status != StatusRefused || !strings.Contains(r.Output, "GARDEN-1") || !slices.Equal(g.writer.titles(), []string{"The gate squeaks"})) {
					t.Fatalf("the gate after the undo failed: %s (%s), written %q, closed %q; want it told GARDEN-1 is filed, nothing more written", r.Output, r.Status, g.writer.titles(), w.closedKeys())
				}
				if !tc.fails && (r.Status != StatusOK || !slices.Equal(g.writer.titles(), []string{"The gate squeaks", "The gate squeaks"}) || !slices.Equal(w.closedKeys(), []string{"GARDEN-1"})) {
					t.Fatalf("the gate after the undo: %s (%s), written %q, closed %q; want it filed once more", r.Output, r.Status, g.writer.titles(), w.closedKeys())
				}
			})
		})
	}
}

// A write that Dispatch gave no clear answer, as a 504 or no answer at all,
// counts as filed: the request check of the same request under another title
// is told its title and finds it filed. The voice is told to have the room look
// for it in Dispatch, with no key, nothing more is written, and the set logs
// "request filed". A call for the same title then is told to have the room look
// for it in Dispatch, and that the room can add it there itself if it is not
// there, since another title files nothing either.
func TestAWriteWithNoClearAnswerCountsAsFiled(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"a 504", &dispatch.Refusal{Status: http.StatusGatewayTimeout}},
		{"no answer", dispatch.ErrUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := newFiledRig(yesToAll, sameThing)
			g.writer.hooks["The gate squeaks"] = func(context.Context) error { return tc.err }
			g.m.room("Wispr, file an issue in garden: the gate squeaks.")
			if r := g.file(ctx, "call-1", "The gate squeaks"); r.Status == StatusOK || len(g.writer.titles()) != 0 {
				t.Fatalf("control: the gate: %s (%s); want its write lost", r.Output, r.Status)
			}
			r := g.file(ctx, "call-2", "Squeaky gate")
			_, checks := g.asked("Squeaky gate")
			const want = `{"error":"This call filed nothing: Dispatch gave no answer when this issue was sent to it before, as \"The gate squeaks\", so the issue can be there. Tell the room to look for it in Dispatch. If the room says that it means another issue, call file_issue again for it."}`
			held := []string{"voice: held a write: request filed project GARDEN call call-2"}
			if r.Status != StatusRefused || r.Output != want || len(g.writer.titles()) != 0 || len(checks) == 0 || !slices.Equal(filedIn(checks[0]), []string{"The gate squeaks"}) || !slices.Equal(g.heldLines(), held) {
				var told []string
				if len(checks) > 0 {
					told = filedIn(checks[0])
				}
				t.Fatalf("the same request under another title (%s)\n%s\nwant\n%s\nwritten %q, the check told of %q, logged %q", r.Status, r.Output, want, g.writer.titles(), told, g.log())
			}
			const again = `{"error":"This call filed nothing: Dispatch gave no answer when this issue was sent to it before, so the issue can be there. Tell the room to look for it in Dispatch. If it is not there, they can add it in Dispatch themselves."}`
			if r := g.file(ctx, "call-3", "The gate squeaks"); r.Status != StatusRefused || r.Output != again || len(g.writer.titles()) != 0 {
				t.Fatalf("the same title again (%s)\n%s\nwant\n%s\nwritten %q", r.Status, r.Output, again, g.writer.titles())
			}
		})
	}
}

// A write that Dispatch refused is not among the issues filed, also while its
// call still ends: the gate's write is refused (a 403) while a call for the
// same request under another title waits for its turn. That call's check
// right before its write comes while the gate's call records its refusal, is
// told of no issue filed, and the squeaky gate files. The control: where
// Dispatch gave the gate's write no clear answer (a 504), that check is told
// of the gate, and nothing is written.
func TestARefusedWriteIsNotAmongTheFiledWhileItsCallEnds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		files bool // the squeaky gate files
	}{
		{"a 403", &dispatch.Refusal{Status: http.StatusForbidden}, true},
		{"control: a 504", &dispatch.Refusal{Status: http.StatusGatewayTimeout}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				g := newFiledRig(yesToAll, sameThing)
				write, recording, recorded := make(chan struct{}), make(chan struct{}), make(chan struct{})
				g.writer.hooks["The gate squeaks"] = func(context.Context) error {
					<-write
					return tc.err
				}
				var once sync.Once
				g.store.hold = func(u *storage.VoiceItemUpdate) {
					if u.Status == string(StatusError) {
						once.Do(func() {
							close(recording)
							<-recorded
						})
					}
				}
				g.m.room("Wispr, file an issue in garden: the gate squeaks.")
				gate, squeaky := make(chan Result, 1), make(chan Result, 1)
				go func() { gate <- g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")) }()
				synctest.Wait()
				go func() { squeaky <- g.set.Run(ctx, g.m.call("call-2", "GARDEN", "Squeaky gate")) }()
				synctest.Wait()
				close(write)
				<-recording
				synctest.Wait()
				var r Result
				select {
				case r = <-squeaky:
				default:
					close(recorded)
					<-gate
					t.Fatal("control: the squeaky gate's call did not end while the gate's call recorded its refusal")
				}
				close(recorded)
				if g1 := <-gate; g1.Status != StatusError {
					t.Fatalf("control: the gate: %s (%s); want its write refused", g1.Output, g1.Status)
				}
				_, checks := g.asked("Squeaky gate")
				told := []string{}
				for _, q := range checks {
					told = append(told, filedIn(q)...)
				}
				if tc.files && (r.Status != StatusOK || !slices.Equal(g.writer.titles(), []string{"Squeaky gate"}) || len(told) != 0) {
					t.Fatalf("the squeaky gate after the gate's refused write: %s (%s), written %q, its checks told of %q; want it filed, the checks told of nothing", r.Output, r.Status, g.writer.titles(), told)
				}
				if !tc.files && (r.Status == StatusOK || len(g.writer.titles()) != 0 || !slices.Contains(told, "The gate squeaks")) {
					t.Fatalf("control: the squeaky gate after a write with no clear answer: %s (%s), written %q, its checks told of %q; want nothing written, a check told of the gate", r.Output, r.Status, g.writer.titles(), told)
				}
			})
		})
	}
}

// A request held because the request check finds it filed leaves no need of
// the key, also where a reading before the room's later words is no yes: the
// gate is filed in GARDEN, the lamp gets the question, the room says "Hmm."
// and "Yes.", and the request check says that the lamp is filed. The tap then
// gets the question, not a demand for the key.
func TestAHeldFiledLeavesNoNeedOfTheKey(t *testing.T) {
	ctx := context.Background()
	review := func(q *ProjectQuestion) ProjectVerdict {
		last := ""
		for _, s := range q.Conversation {
			if s.Speaker == "room" {
				last = s.Words
			}
		}
		if last == "Yes." || strings.Contains(last, "file an issue in garden") {
			return ProjectNamed
		}
		return ProjectUnsure
	}
	const question = "Do you mean the GARDEN project?"
	g := newFiledRig(review, standsToAll)
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	if r := g.file(ctx, "call-1", "The gate squeaks"); r.Status != StatusOK {
		t.Fatalf("the gate: %s; want it filed", r.Output)
	}
	g.m.room("And the lamp flickers, in the gardening project.")
	if r := g.file(ctx, "call-2", "The lamp flickers"); !strings.Contains(r.Output, question) {
		t.Fatalf("the lamp: %s; want the question", r.Output)
	}
	g.m.room("Hmm.")
	g.m.room("Yes.")
	g.use(nil, standing(RequestFiled))
	if r := g.file(ctx, "call-3", "The lamp flickers"); !strings.Contains(r.Output, "already_filed") {
		t.Fatalf("the lamp after the answer: %s; want it told as filed", r.Output)
	}
	g.use(nil, standsToAll)
	g.m.room("And the tap drips, in the gardening project.")
	if r := g.file(ctx, "call-4", "The tap drips"); !strings.Contains(r.Output, question) || strings.Contains(r.Output, "the project's key") {
		t.Fatalf("the tap after that: %s; want the question, and no key asked for", r.Output)
	}
}

// The room's last no stays the one that its key has to follow, also when a call
// that read the meeting before it is judged after it: that call's older line
// does not let a key said before the no count. First each way in which the
// older call ends with the project's key needed, then the controls: with the
// key said and no no after it, the next call files.
func TestAnOlderJudgmentDoesNotMoveTheRoomsNoBack(t *testing.T) {
	const tap, lamp, wait, goOn = "The tap leaks", "The lamp is out", "Hmm, hold on.", "Okay, go on."
	for _, tc := range []struct {
		name   string
		tap    func(*ProjectQuestion) ProjectVerdict // the review of the older call
		stands StandsVerdict                         // its request check
		more   []string                              // what the room says during its first review, for the check before its write
	}{
		{"refused", func(*ProjectQuestion) ProjectVerdict { return ProjectRefused }, Stands, nil},
		{"does not stand", yesToAll, Falls, nil},
		{"unsure before the write", func(q *ProjectQuestion) ProjectVerdict {
			if holds(q, wait) {
				return ProjectUnsure
			}
			return ProjectNamed
		}, Stands, []string{wait}},
		{"unsure before the room's last words", func(q *ProjectQuestion) ProjectVerdict {
			if holds(q, wait) && !holds(q, goOn) {
				return ProjectUnsure
			}
			return ProjectNamed
		}, Stands, []string{wait, goOn}},
	} {
		for _, no := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, a later no %v", tc.name, no), func(t *testing.T) {
				g := newFiledRig(func(q *ProjectQuestion) ProjectVerdict {
					if q.Title == lamp {
						return ProjectRefused
					}
					return tc.tap(q)
				}, func(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
					if q.Title == lamp {
						return Stands, nil
					}
					return tc.stands, nil
				})
				later := func(m *meeting) {
					m.room("Garden.")
					if no {
						m.room("No, leave it.")
						g.file(context.Background(), "call-lamp", lamp)
					}
				}
				g.during = later
				if tc.more != nil {
					g.during = func(m *meeting) {
						for _, words := range tc.more {
							m.room(words)
						}
						g.mu.Lock()
						defer g.mu.Unlock()
						g.during = later
					}
				}
				g.m.room("Wispr, the tap leaks.")
				g.m.room("File it there.")
				if r := g.file(context.Background(), "call-tap", tap); r.Status != StatusRefused || g.during != nil {
					t.Fatalf("the older call: %+v, %q", r, g.m.all())
				}
				g.use(yesToAll, standsToAll)
				r := g.file(context.Background(), "call-again", tap)
				if filed := len(g.writer.titles()) == 1; filed == no {
					t.Fatalf("the next call: %+v, filed %q after %s; want a filing %v", r, g.writer.titles(), g.m.all(), !no)
				}
			})
		}
	}
}
