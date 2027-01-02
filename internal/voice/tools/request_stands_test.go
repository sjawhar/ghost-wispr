package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// standsToAll is a request check that finds that every request still stands.
func standsToAll(context.Context, *ProjectQuestion) (StandsVerdict, error) { return Stands, nil }

// standing is a request check that answers v to every question.
func standing(v StandsVerdict) func(context.Context, *ProjectQuestion) (StandsVerdict, error) {
	return func(context.Context, *ProjectQuestion) (StandsVerdict, error) { return v, nil }
}

// saidLater is what q holds after the line checkingTheRequest that is not the
// assistant's, in order.
func saidLater(q *ProjectQuestion) []string {
	i := slices.IndexFunc(q.Conversation, func(s Said) bool { return s.Speaker == "assistant" && s.Words == checkingTheRequest })
	if i < 0 {
		return nil
	}
	var words []string
	for _, s := range q.Conversation[i+1:] {
		if s.Speaker != "assistant" {
			words = append(words, s.Words)
		}
	}
	return words
}

// fallsOn is a request check that answers v when the last words said after the
// line checkingTheRequest are words, and finds that the request stands
// otherwise.
func fallsOn(words string, v StandsVerdict) func(context.Context, *ProjectQuestion) (StandsVerdict, error) {
	return func(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
		if later := saidLater(q); len(later) > 0 && later[len(later)-1] == words {
			return v, nil
		}
		return Stands, nil
	}
}

// holds reports whether q has a line with words.
func holds(q *ProjectQuestion, words string) bool {
	return slices.ContainsFunc(q.Conversation, func(s Said) bool { return s.Words == words })
}

// heldTold reports whether out has the voice tell the room the unit's sentence
// that nothing was filed and that saying the project's key files the issue
// there, and sends no question.
func heldTold(out, key string) bool {
	return sentenceTold(out, key) && !strings.Contains(out, "Do you mean")
}

// standsRig is a set in a meeting, with a review and a request check that a
// test can change. It keeps what both were asked, and what the set logged.
// during runs once, at the review's first reading. Its writer refuses the
// parent of a filing that names one, and first runs its own during.
type standsRig struct {
	set               *Set
	writer            *parentRefuser
	m                 *meeting
	mu                sync.Mutex
	review            func(*ProjectQuestion) ProjectVerdict
	stands            func(context.Context, *ProjectQuestion) (StandsVerdict, error)
	during            func(*meeting)
	reviewed, checked []*ProjectQuestion
	logged            []string
}

func newStandsRig(review func(*ProjectQuestion) ProjectVerdict, stands func(context.Context, *ProjectQuestion) (StandsVerdict, error)) *standsRig {
	g := &standsRig{writer: &parentRefuser{}, m: newMeeting(), review: review, stands: stands}
	g.set = New(&Config{Writer: g.writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} },
		Logf: func(format string, args ...any) {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.logged = append(g.logged, fmt.Sprintf(format, args...))
		},
		NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			g.mu.Lock()
			g.reviewed = append(g.reviewed, q)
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
			g.checked = append(g.checked, q)
			stands := g.stands
			g.mu.Unlock()
			return stands(ctx, q)
		}})
	return g
}

// use has the rig's review and request check answer as review and stands from
// now on; nil keeps one as it is.
func (g *standsRig) use(review func(*ProjectQuestion) ProjectVerdict, stands func(context.Context, *ProjectQuestion) (StandsVerdict, error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if review != nil {
		g.review = review
	}
	if stands != nil {
		g.stands = stands
	}
}

// file has the voice file the gate in GARDEN now, as call id, and say what it
// was told.
func (g *standsRig) file(ctx context.Context, id string) Result {
	r := g.set.Run(ctx, g.m.call(id, "GARDEN", "The gate squeaks"))
	if said := spoken(r); said != "" {
		g.m.wispr(said)
	}
	return r
}

// log is what the set logged so far.
func (g *standsRig) log() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.logged)
}

// counts is how often the review and the request check were asked so far.
func (g *standsRig) counts() (reviews, checks int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.reviewed), len(g.checked)
}

// A request that no longer stands after what the room said later files
// nothing, also with the review's yes. The voice is told to tell the room that
// nothing was filed and that saying the project's key files it there, and to
// ask no question. The set logs one line, with the verdict, the project and the
// call, and no words of the room's. A bare yes after that files nothing and
// logs nothing more; the key said after it files once. The control: a request
// that stands files once and logs nothing.
func TestARequestThatNoLongerStandsFilesNothingUntilTheKey(t *testing.T) {
	const later = "Hmm, let's see if the oil helps first."
	for _, v := range []StandsVerdict{Falls, StandsUnsure, Stands} {
		t.Run(string(v), func(t *testing.T) {
			ctx := context.Background()
			g := newStandsRig(yesToAll, fallsOn(later, v))
			g.m.room("Wispr, file an issue in garden: the gate squeaks.")
			g.m.room(later)
			r := g.file(ctx, "call-1")
			if v == Stands {
				if r.Status != StatusOK || len(g.writer.issues) != 1 || len(g.log()) != 0 {
					t.Fatalf("a request that stands: %s, filed %d, logged %q; want one issue and nothing logged", r.Output, len(g.writer.issues), g.log())
				}
				return
			}
			want := []string{"voice: held a write: request " + string(v) + " project GARDEN call call-1"}
			if len(g.writer.issues) != 0 || !heldTold(r.Output, "GARDEN") || !slices.Equal(g.log(), want) {
				t.Fatalf("a request that %s: %s, filed %d, logged %q; want nothing filed, the room told that nothing was filed and that the key files it, and %q logged", v, r.Output, len(g.writer.issues), g.log(), want)
			}
			g.m.room("Yes, file it.")
			if r := g.file(ctx, "call-2"); len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") || !slices.Equal(g.log(), want) {
				t.Fatalf("a bare yes after that: %s, filed %d, logged %q; want nothing filed, the key asked for, and no more logged", r.Output, len(g.writer.issues), g.log())
			}
			g.m.room("Garden.")
			if r := g.file(ctx, "call-3"); r.Status != StatusOK || len(g.writer.issues) != 1 || !slices.Equal(g.log(), want) {
				t.Fatalf("the key after that: %s, filed %d, logged %q; want one issue and no more logged", r.Output, len(g.writer.issues), g.log())
			}
		})
	}
}

// What the room says while the unit reviews the request is checked right before
// the write: a request that no longer stands then files nothing, the voice asks
// for the key, and the set logs the held write once. The first review read one
// line of the room's, so only the check before the write asks whether the
// request stands.
func TestWordsSaidDuringTheReviewAreCheckedForTheRequestBeforeTheWrite(t *testing.T) {
	const later = "Oh, it was oiled this morning."
	g := newStandsRig(yesToAll, fallsOn(later, Falls))
	g.during = func(m *meeting) { m.room(later) }
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	r := g.file(context.Background(), "call-1")
	want := []string{"voice: held a write: request falls project GARDEN call call-1"}
	if reviews, checks := g.counts(); len(g.writer.issues) != 0 || !heldTold(r.Output, "GARDEN") || !slices.Equal(g.log(), want) || reviews != 2 || checks != 2 {
		t.Fatalf("%s, filed %d, logged %q, %d readings of the review and %d request checks; want nothing filed, the key asked for, %q logged, 2 and 2 (one reading, asked twice)", r.Output, len(g.writer.issues), g.log(), reviews, checks, want)
	}
}

// A review that is unsure of the project, of a request that no longer stands,
// has the room say the key, and sends no question; a bare yes then files
// nothing. It logs no held write: the review said no yes to hold. The control:
// with the request standing, the unsure review sends the question.
func TestAnUnsureReviewOfARequestThatNoLongerStandsAsksForTheKey(t *testing.T) {
	unsure := func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }
	for _, v := range []StandsVerdict{Falls, StandsUnsure, Stands} {
		t.Run(string(v), func(t *testing.T) {
			ctx := context.Background()
			g := newStandsRig(unsure, standing(v))
			g.m.room("Wispr, the gate squeaks, the garden one.")
			g.m.room("Let's see if the oil helps first.")
			r := g.file(ctx, "call-1")
			if v == Stands {
				if !strings.Contains(r.Output, "Do you mean the GARDEN project?") || len(g.writer.issues) != 0 || len(g.log()) != 0 {
					t.Fatalf("an unsure review of a request that stands: %s, filed %d, logged %q; want the question, nothing filed and nothing logged", r.Output, len(g.writer.issues), g.log())
				}
				return
			}
			if len(g.writer.issues) != 0 || !heldTold(r.Output, "GARDEN") || len(g.log()) != 0 {
				t.Fatalf("an unsure review of a request that %s: %s, filed %d, logged %q; want nothing filed, the key asked for and nothing logged", v, r.Output, len(g.writer.issues), g.log())
			}
			g.use(yesToAll, nil)
			g.m.room("Yes.")
			if r := g.file(ctx, "call-2"); len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("a bare yes after that: %s, filed %d; want nothing filed and the key asked for", r.Output, len(g.writer.issues))
			}
		})
	}
}

// A first call whose request does not stand, after a doubt of the room's and an
// unsure review, needs the project's key before anything files there: a
// "Mm-hm" for someone else after it gets no question and files nothing, also
// with a review and a request check that it fools. The voice is told the key.
func TestAFirstCallsRequestThatDoesNotStandNeedsTheKeyBeforeAnyYes(t *testing.T) {
	ctx := context.Background()
	g := newStandsRig(func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }, standing(StandsUnsure))
	g.m.room("Wispr, the gate squeaks, the garden one.")
	g.m.room("Hmm, wait, is it the gate?")
	if r := g.file(ctx, "call-1"); len(g.writer.issues) != 0 || !heldTold(r.Output, "GARDEN") {
		t.Fatalf("a doubt and an unsure review: %s, filed %d; want nothing filed and the key asked for", r.Output, len(g.writer.issues))
	}
	g.use(yesToAll, standsToAll)
	g.m.room("Mm-hm, can you pass the oil?")
	if r := g.file(ctx, "call-2"); len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("a Mm-hm for someone else after that: %s, filed %d; want nothing filed, no question and the key asked for", r.Output, len(g.writer.issues))
	}
}

// A review that says no or unasked keeps its own answer and its own text,
// whatever the request check says, and logs no held write. (A refused gets the
// unit's sentence where the request falls or is unsure.)
func TestAReviewsNoKeepsItsOwnAnswerWhateverTheRequestCheckSays(t *testing.T) {
	for _, tc := range []struct {
		verdict ProjectVerdict
		told    string
	}{
		{ProjectNotNamed, "or named another project or none"},
		{ProjectUnasked, "because you did not hear it ask for this issue"},
	} {
		for _, v := range []StandsVerdict{Falls, StandsUnsure} {
			g := newStandsRig(func(*ProjectQuestion) ProjectVerdict { return tc.verdict }, standing(v))
			g.m.room("Wispr, the gate squeaks.")
			g.m.room("Let's see if the oil helps first.")
			r := g.file(context.Background(), "call-1")
			if len(g.writer.issues) != 0 || !strings.Contains(r.Output, tc.told) || strings.Contains(r.Output, "the room said more after the request") || len(g.log()) != 0 {
				t.Errorf("review %s, request %s: %s, filed %d, logged %q; want nothing filed, the review's own text (%q) and nothing logged", tc.verdict, v, r.Output, len(g.writer.issues), g.log(), tc.told)
			}
		}
	}
}

// The request check gets the review's question with one line of the unit's,
// "(checking the request)", right after the room's first line, with that line's
// exchange: what was said later follows it. Each reading of the review is
// checked, twice: with the words that can be Wispr's own and without them, and
// with the voice's own words and without them, the line put in after those are
// left out. The review's own readings have no such line.
func TestTheRequestCheckMarksWhereTheRoomsFirstLineEnds(t *testing.T) {
	g := newStandsRig(yesToAll, standsToAll)
	g.m.wispr("Good morning.")
	g.m.next()
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	g.m.wispr("One moment.")
	g.m.echo("Sure.")
	g.m.room("It squeaks in the rain too.")
	if r := g.set.Run(context.Background(), fileIssueCallFrom(g.m, "call-1", 1)); r.Status != StatusOK || len(g.writer.issues) != 1 {
		t.Fatalf("a request that stands: %s, filed %d; want one issue", r.Output, len(g.writer.issues))
	}
	mark := Said{2, "assistant", checkingTheRequest}
	hello, request, moment, echo, later := Said{1, "assistant", "Good morning."}, Said{2, "room", "Wispr, file an issue in garden: the gate squeaks."},
		Said{2, "assistant", "One moment."}, Said{2, "room or assistant", "Sure."}, Said{2, "room", "It squeaks in the rain too."}
	want := [][]Said{
		{hello, request, mark, moment, echo, later},
		{hello, request, mark, moment, later},
		{request, mark, echo, later},
		{request, mark, later},
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.checked) != 2*len(want) {
		t.Fatalf("%d questions to the request check; want %d, each reading twice", len(g.checked), 2*len(want))
	}
	for _, w := range want {
		if !slices.ContainsFunc(g.checked, func(q *ProjectQuestion) bool { return slices.Equal(q.Conversation, w) }) {
			t.Errorf("no question to the request check has %v", w)
		}
	}
	for _, q := range g.checked {
		if q.Chosen != "GARDEN" || q.Title != "The gate squeaks" || !slices.Equal(q.Projects, []string{"GARDEN", "DOCS"}) {
			t.Errorf("the request check was asked about %q in %q of %q; want the review's project, title and keys", q.Title, q.Chosen, q.Projects)
		}
	}
	for _, q := range g.reviewed {
		if holds(q, checkingTheRequest) {
			t.Errorf("a reading of the review has the line %q: %v", checkingTheRequest, q.Conversation)
		}
	}
}

// fileIssueCallFrom is a file_issue call for the gate in GARDEN made now in m,
// whose review reads m from exchange from on.
func fileIssueCallFrom(m *meeting, id string, from int) Call {
	c := m.call(id, "GARDEN", "The gate squeaks")
	c.Talk = func(int) Talk { return m.talk(from) }
	return c
}

// Every reading of the request check must find that the request stands: one
// that does not, with or without the words that can be Wispr's own, or with or
// without the voice's own words, holds the write. The least sure answer is
// logged: falls before unsure.
func TestEveryReadingOfTheRequestCheckMustStand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stands func(*ProjectQuestion) StandsVerdict
		logged string
	}{
		{"falls with the echo", func(q *ProjectQuestion) StandsVerdict {
			if holds(q, "Sure.") {
				return Falls
			}
			return Stands
		}, "falls"},
		{"falls without the echo", func(q *ProjectQuestion) StandsVerdict {
			if !holds(q, "Sure.") {
				return Falls
			}
			return Stands
		}, "falls"},
		{"unsure with the voice's words", func(q *ProjectQuestion) StandsVerdict {
			if holds(q, "One moment.") {
				return StandsUnsure
			}
			return Stands
		}, "unsure"},
		{"falls without the voice's words", func(q *ProjectQuestion) StandsVerdict {
			if !holds(q, "One moment.") {
				return Falls
			}
			return Stands
		}, "falls"},
		{"unsure with the echo, falls without the voice's words", func(q *ProjectQuestion) StandsVerdict {
			switch {
			case !holds(q, "One moment."):
				return Falls
			case holds(q, "Sure."):
				return StandsUnsure
			}
			return Stands
		}, "falls"},
		{"stands in each", func(*ProjectQuestion) StandsVerdict { return Stands }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandsRig(yesToAll, func(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) { return tc.stands(q), nil })
			g.m.room("Wispr, file an issue in garden: the gate squeaks.")
			g.m.wispr("One moment.")
			g.m.echo("Sure.")
			g.m.room("It squeaks in the rain too.")
			r := g.file(context.Background(), "call-1")
			if tc.logged == "" {
				if r.Status != StatusOK || len(g.writer.issues) != 1 || len(g.log()) != 0 {
					t.Fatalf("%s, filed %d, logged %q; want one issue and nothing logged", r.Output, len(g.writer.issues), g.log())
				}
				return
			}
			want := []string{"voice: held a write: request " + tc.logged + " project GARDEN call call-1"}
			if len(g.writer.issues) != 0 || !heldTold(r.Output, "GARDEN") || !slices.Equal(g.log(), want) {
				t.Fatalf("%s, filed %d, logged %q; want nothing filed, the key asked for and %q logged", r.Output, len(g.writer.issues), g.log(), want)
			}
		})
	}
}

// offerJudge is a review that a yes to any words of the voice's with GARDEN
// fools: a line of the room's right after such words that starts with "Sure",
// "Yes" or "Mm-hm" is a yes to GARDEN, as is GARDEN said by the room. A line of
// the room's that starts with "No" is a refusal. With neither, the verdict is
// otherwise.
func offerJudge(otherwise ProjectVerdict) func(*ProjectQuestion) ProjectVerdict {
	return func(q *ProjectQuestion) ProjectVerdict {
		verdict := otherwise
		for i, said := range q.Conversation {
			if said.Speaker != "room" {
				continue
			}
			if strings.HasPrefix(said.Words, "No") {
				return ProjectRefused
			}
			whole, _ := keyIn(said.Words, "GARDEN")
			offered := i > 0 && q.Conversation[i-1].Speaker == "assistant" && strings.Contains(q.Conversation[i-1].Words, "GARDEN")
			if whole || offered && (strings.HasPrefix(said.Words, "Sure") || strings.HasPrefix(said.Words, "Yes") || strings.HasPrefix(said.Words, "Mm-hm")) {
				verdict = ProjectNamed
			}
		}
		return verdict
	}
}

// A yes that the review hears only with the voice's own words kept is a yes to
// the voice's own offer, which names no project: nothing is filed, and the unit
// asks its own question, once, also when the reading without those words says
// unasked or no. A yes to that question files once. A yes for someone else
// after the offer gets the question too and files nothing. Each logs one held
// write, with the verdict of the reading without the voice's words. A refusal
// keeps its no: "No, leave it." in every reading logs nothing, and a refusal in
// the reading without the voice's words logs the held write.
func TestAYesToTheVoicesOwnOfferGetsTheUnitsQuestion(t *testing.T) {
	for _, tc := range []struct {
		answer    string
		otherwise ProjectVerdict
		refused   bool
		yesFiles  bool
		logged    string
	}{
		{"Sure, go on.", ProjectUnasked, false, true, "unasked"},
		{"Sure, go on.", ProjectNotNamed, false, true, "no"},
		{"Mm-hm, can you look at it after lunch?", ProjectUnasked, false, false, "unasked"},
		{"No, leave it.", ProjectUnasked, true, false, ""},
		{"Sure, go on.", ProjectRefused, true, false, "refused"},
	} {
		t.Run(tc.answer+" "+string(tc.otherwise), func(t *testing.T) {
			ctx := context.Background()
			g := newStandsRig(offerJudge(tc.otherwise), standsToAll)
			g.m.room("Wispr, the gate squeaks when it opens.")
			g.m.wispr("Want me to put that in GARDEN?")
			g.m.room(tc.answer)
			r := g.file(ctx, "call-1")
			var want []string
			if tc.logged != "" {
				want = []string{"voice: held a write: review " + tc.logged + " project GARDEN call call-1"}
			}
			if tc.refused {
				if len(g.writer.issues) != 0 || !strings.Contains(r.Output, "the room said no to it or named another project") || !slices.Equal(g.log(), want) {
					t.Fatalf("%q after the offer: %s, filed %d, logged %q; want the refusal's text, nothing filed and %q logged", tc.answer, r.Output, len(g.writer.issues), g.log(), want)
				}
				return
			}
			if len(g.writer.issues) != 0 || !strings.Contains(r.Output, "Ask the room only this: Do you mean the GARDEN project?") || !slices.Equal(g.log(), want) {
				t.Fatalf("%q after the offer: %s, filed %d, logged %q; want nothing filed, the unit's question and %q logged", tc.answer, r.Output, len(g.writer.issues), g.log(), want)
			}
			if !tc.yesFiles {
				return
			}
			g.m.room("Yes.")
			if r := g.file(ctx, "call-2"); r.Status != StatusOK || len(g.writer.issues) != 1 || !slices.Equal(g.log(), want) {
				t.Fatalf("a yes to the unit's question: %s, filed %d, logged %q; want one issue and no more logged", r.Output, len(g.writer.issues), g.log())
			}
		})
	}
}

// Words of the voice's between the room's lines hold back no answer that names
// the project, and no request that did: "Which project?" and "The GARDEN
// one." file, as does a request in GARDEN with "One moment." and "Thanks."
// after it. Neither logs a held write.
func TestAnAnswerThatNamesTheProjectFilesAfterTheVoicesOwnWords(t *testing.T) {
	for _, lines := range [][]string{
		{"Wispr, the gate squeaks when it opens. Please file it.", "Which project?", "The GARDEN one."},
		{"Wispr, file an issue in garden: the gate squeaks when it opens.", "One moment.", "Thanks."},
	} {
		g := newStandsRig(offerJudge(ProjectUnasked), standsToAll)
		g.m.room(lines[0])
		g.m.wispr(lines[1])
		g.m.room(lines[2])
		if r := g.file(context.Background(), "call-1"); r.Status != StatusOK || len(g.writer.issues) != 1 || len(g.log()) != 0 {
			t.Errorf("%q: %s, filed %d, logged %q; want one issue and nothing logged", lines, r.Output, len(g.writer.issues), g.log())
		}
	}
}

// A question of the unit's that the voice said in other words, without the key
// ("Should I put it there?"), is the unit's question, not the voice's own words:
// a yes to it files once, and logs no held write. The review here takes a yes
// right after any words of the voice's for a yes.
func TestAQuestionTheVoiceSaidWithoutTheKeyIsTheUnitsQuestion(t *testing.T) {
	ctx := context.Background()
	g := newStandsRig(func(q *ProjectQuestion) ProjectVerdict {
		for i, said := range q.Conversation {
			if i > 0 && said.Speaker == "room" && said.Words == "Yes." && q.Conversation[i-1].Speaker == "assistant" {
				return ProjectNamed
			}
		}
		return ProjectUnsure
	}, standsToAll)
	g.m.room("Wispr, the gate squeaks, the garden one.")
	if r := g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the first call: %s; want the question", r.Output)
	}
	g.m.wispr("Should I put it there?")
	g.m.room("Yes.")
	if r := g.file(ctx, "call-2"); r.Status != StatusOK || len(g.writer.issues) != 1 || len(g.log()) != 0 {
		t.Fatalf("a yes to the question said without the key: %s, filed %d, logged %q; want one issue and nothing logged", r.Output, len(g.writer.issues), g.log())
	}
}

// The request check runs beside the review, not after it: here each waits
// until the other has been asked, which only checks side by side get past.
func TestTheRequestCheckRunsBesideTheReview(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reviewed, checked := make(chan struct{}), make(chan struct{})
		var review, check sync.Once
		writer, m := &actWriter{}, newMeeting()
		set := New(&Config{Writer: writer, Store: &runnerStore{},
			NamesProject: func(ctx context.Context, _ *ProjectQuestion) (ProjectVerdict, error) {
				review.Do(func() { close(reviewed) })
				select {
				case <-checked:
					return ProjectNamed, nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
			RequestStands: func(ctx context.Context, _ *ProjectQuestion) (StandsVerdict, error) {
				check.Do(func() { close(checked) })
				select {
				case <-reviewed:
					return Stands, nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}})
		m.room("Wispr, file an issue in garden: the gate squeaks.")
		m.room("It squeaks in the rain too.")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan Result, 1)
		go func() { done <- set.Run(ctx, m.call("call-1", "GARDEN", "The gate squeaks")) }()
		synctest.Wait()
		select {
		case r := <-done:
			if r.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("%s, filed %d; want one issue", r.Output, len(writer.issues))
			}
		default:
			cancel()
			<-done
			t.Fatal("the review and the request check each wait for the other: they run one after the other")
		}
	})
}

// Right before the write, a yes that the review hears only with the voice's own
// words kept has the room say the key: the room answered the voice's own offer
// after the review's yes. The set logs the held write once.
func TestRightBeforeTheWriteAYesOnlyToTheVoicesOwnOfferAsksForTheKey(t *testing.T) {
	const offer = "Shall I use GARDEN then?"
	g := newStandsRig(func(q *ProjectQuestion) ProjectVerdict {
		if holds(q, "Sure.") && !holds(q, offer) {
			return ProjectNotNamed
		}
		return ProjectNamed
	}, standsToAll)
	g.during = func(m *meeting) {
		m.wispr(offer)
		m.room("Sure.")
	}
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	r := g.file(context.Background(), "call-1")
	want := []string{"voice: held a write: review no project GARDEN call call-1"}
	if len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") || !slices.Equal(g.log(), want) {
		t.Fatalf("%s, filed %d, logged %q; want nothing filed, the key asked for and %q logged", r.Output, len(g.writer.issues), g.log(), want)
	}
}

// Only a second line of the room's in what the review reads asks whether the
// request stands, and only words of the room's since the review ask anything
// right before the write. One line of the room's, a quiet room and Wispr's own
// words during the review or before the call: one reading of the review, no request check. Words
// that can be Wispr's own during the review: the review reads them twice right
// before the write, and asks no request check. A second line of the room's,
// before the call or during the review: one reading, asked twice. Each files.
func TestOnlyASecondLineOfTheRoomsAsksWhetherTheRequestStands(t *testing.T) {
	for _, tc := range []struct {
		name            string
		before, during  func(*meeting)
		reviews, checks int
	}{
		{"one line of the room's", nil, nil, 1, 0},
		{"a quiet room during the review", nil, func(*meeting) {}, 1, 0},
		{"Wispr's own words during the review", nil, func(m *meeting) { m.wispr("One moment.") }, 1, 0},
		{"Wispr's words before the call", func(m *meeting) { m.wispr("One moment.") }, nil, 1, 0},
		{"words that can be Wispr's own during the review", nil, func(m *meeting) { m.echo("Sure.") }, 3, 0},
		{"a second line of the room's during the review", nil, func(m *meeting) { m.room("Thanks.") }, 2, 2},
		{"a second line of the room's before the call", func(m *meeting) { m.room("Thanks.") }, nil, 1, 2},
	} {
		g := newStandsRig(yesToAll, standsToAll)
		g.during = tc.during
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		if tc.before != nil {
			tc.before(g.m)
		}
		r := g.file(context.Background(), "call-1")
		if reviews, checks := g.counts(); r.Status != StatusOK || len(g.writer.issues) != 1 || reviews != tc.reviews || checks != tc.checks {
			t.Errorf("%s: %s, filed %d, %d readings of the review and %d request checks; want one issue, %d and %d", tc.name, r.Output, len(g.writer.issues), reviews, checks, tc.reviews, tc.checks)
		}
	}
}

// A request check that fails, gives no verdict, or does not answer in the
// review's time files nothing: the voice is told an error that says nothing was
// filed, and the set logs one line, as the request check's, which is not a held
// write. One that ends
// because the call was cancelled (a pause, the Mute button) files nothing and
// logs nothing.
func TestARequestCheckThatFailsFilesNothingAndIsLoggedOnce(t *testing.T) {
	const what = "voice: check that the request of an issue still stands: "
	failed := func(t *testing.T, g *standsRig, r Result, logged string) {
		t.Helper()
		got := g.log()
		if r.Status != StatusError || !strings.Contains(strings.ToLower(r.Output), "nothing was filed") || len(g.writer.issues) != 0 || len(got) != 1 || !strings.HasPrefix(got[0], what) || !strings.Contains(got[0], logged) {
			t.Errorf("%s (%s), filed %d, logged %q; want an error that says nothing was filed, nothing filed, and one line logged that starts %q and has %q", r.Output, r.Status, len(g.writer.issues), got, what, logged)
		}
	}
	meeting := func(g *standsRig) {
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		g.m.room("It squeaks in the rain too.")
	}
	for _, tc := range []struct {
		name, logged string
		stands       func(context.Context, *ProjectQuestion) (StandsVerdict, error)
	}{
		{"an error", "the model is down", func(context.Context, *ProjectQuestion) (StandsVerdict, error) {
			return "", errors.New("the model is down")
		}},
		{"no verdict", "gave no verdict", standing("maybe")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandsRig(yesToAll, tc.stands)
			meeting(g)
			failed(t, g, g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks")), tc.logged)
		})
	}
	t.Run("timed out", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newStandsRig(yesToAll, func(ctx context.Context, q *ProjectQuestion) (StandsVerdict, error) {
				return CheckRequestStands(ctx, waitingClient{}, q)
			})
			meeting(g)
			failed(t, g, g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks")), context.DeadlineExceeded.Error())
		})
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		g := newStandsRig(yesToAll, func(checkCtx context.Context, _ *ProjectQuestion) (StandsVerdict, error) {
			cancel()
			<-checkCtx.Done()
			return "", checkCtx.Err()
		})
		meeting(g)
		if r := g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")); r.Status != StatusCancelled || len(g.writer.issues) != 0 || len(g.log()) != 0 {
			t.Errorf("a call cancelled during the request check: %s (%s), filed %d, logged %q; want it cancelled, nothing filed and nothing logged", r.Output, r.Status, len(g.writer.issues), g.log())
		}
	})
}

// A review whose reading gives no verdict files nothing, and is logged once, as
// a reading that fails is.
func TestAReviewWithNoVerdictIsLogged(t *testing.T) {
	g := newStandsRig(func(*ProjectQuestion) ProjectVerdict { return "maybe" }, standsToAll)
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	r := g.file(context.Background(), "call-1")
	if got := g.log(); r.Status != StatusError || len(g.writer.issues) != 0 || len(got) != 1 || !strings.Contains(got[0], "gave no verdict") {
		t.Errorf("a reading with no verdict: %s (%s), filed %d, logged %q; want an error, nothing filed and one line logged", r.Output, r.Status, len(g.writer.issues), got)
	}
}

// A review that says no keeps its own answer when the request check beside it
// fails or gives no verdict: the refusal's text comes back, the check's error
// is logged once, and a later bare yes files nothing in that project. The
// check decides only where the review would let the call file or ask.
func TestARefusalIsKeptWhenTheRequestCheckFails(t *testing.T) {
	for _, tc := range []struct {
		name, logged string
		stands       func(context.Context, *ProjectQuestion) (StandsVerdict, error)
	}{
		{"an error", "the model is down", func(context.Context, *ProjectQuestion) (StandsVerdict, error) {
			return "", errors.New("the model is down")
		}},
		{"no verdict", "gave no verdict", standing("maybe")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := newStandsRig(func(*ProjectQuestion) ProjectVerdict { return ProjectRefused }, tc.stands)
			g.m.room("Wispr, file an issue in garden: the gate squeaks.")
			g.m.room("No, not garden, leave it.")
			r := g.file(ctx, "call-1")
			if got := g.log(); r.Status == StatusError || len(g.writer.issues) != 0 || !strings.Contains(r.Output, "the room said no to it or named another project") || len(got) != 1 || !strings.Contains(got[0], tc.logged) {
				t.Fatalf("a refusal beside a request check that failed: %s (%s), filed %d, logged %q; want the refusal's text, nothing filed, and one line logged with %q", r.Output, r.Status, len(g.writer.issues), got, tc.logged)
			}
			g.use(yesToAll, standsToAll)
			g.m.room("Yes, file it.")
			if r := g.file(ctx, "call-2"); len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("a bare yes after that refusal: %s, filed %d; want nothing filed, and the key", r.Output, len(g.writer.issues))
			}
		})
	}
}

// A write held because the request no longer stands ends the question about the
// project, as a doubt there does: a later no to the issue in DOCS answers no
// question about GARDEN, and the key said after the held write files there.
func TestAWriteHeldBecauseTheRequestNoLongerStandsEndsTheQuestion(t *testing.T) {
	const later = "Let's leave it for now."
	writer, review := &actWriter{}, &switchable{review: idealJudge}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} },
		NamesProject: review.names, RequestStands: fallsOn(later, Falls)})
	m := askedGarden(t, set, "Wispr, the gate squeaks. Please file it.", "The gate squeaks")
	m.room("Yes.")
	var mu sync.Mutex
	first := true
	review.mu.Lock()
	review.review = func(*ProjectQuestion) ProjectVerdict {
		mu.Lock()
		during := first
		first = false
		mu.Unlock()
		if during {
			m.room(later)
		}
		return ProjectNamed
	}
	review.mu.Unlock()
	r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate squeaks"))
	if len(writer.issues) != 0 || !heldTold(r.Output, "GARDEN") {
		t.Fatalf("%q while the unit checks: %s, filed %d; want nothing, and the key asked for", later, r.Output, len(writer.issues))
	}
	m.wispr(spoken(r))
	m.room("Garden, then.")
	review.mu.Lock()
	review.review = func(*ProjectQuestion) ProjectVerdict { return ProjectNotNamed }
	review.mu.Unlock()
	set.Run(context.Background(), m.call("call-2", "DOCS", "The gate squeaks"))
	review.mu.Lock()
	review.review = yesToAll
	review.mu.Unlock()
	if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The gate squeaks")); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("the key after the held write, and a no to DOCS: %s, filed %d; want one issue", r.Output, len(writer.issues))
	}
}

// Without a request check nothing is filed once the room said more than one
// line in what the review reads: the voice is told an error that says so. One
// line of the room's needs none, and files.
func TestWithoutARequestCheckNothingIsFiledAfterASecondLine(t *testing.T) {
	for _, lines := range [][]string{
		{"Wispr, file an issue in garden: the gate squeaks.", "It squeaks in the rain too."},
		{"Wispr, file an issue in garden: the gate squeaks."},
	} {
		writer, m := &actWriter{}, newMeeting()
		set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: roomNamedIt})
		for _, words := range lines {
			m.room(words)
		}
		r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate squeaks"))
		if len(lines) == 1 {
			if r.Status != StatusOK || len(writer.issues) != 1 {
				t.Errorf("one line without a request check: %s, filed %d; want one issue", r.Output, len(writer.issues))
			}
			continue
		}
		if r.Status != StatusError || !strings.Contains(r.Output, "nothing was filed: no model is set to check that the request still stands") || len(writer.issues) != 0 {
			t.Errorf("two lines without a request check: %s (%s), filed %d; want an error that says no model checks the request, and nothing filed", r.Output, r.Status, len(writer.issues))
		}
	}
}

// Only "stands", "falls" and "unsure" are verdicts of the request check,
// whatever their capitals and spaces. Anything else, or no answer, is an error,
// which files nothing.
func TestCheckRequestStandsTakesOnlyAVerdict(t *testing.T) {
	q := &ProjectQuestion{Conversation: []Said{{1, "room", "Wispr, file an issue in garden: the gate squeaks."}, {1, "assistant", checkingTheRequest}, {1, "room", "It squeaks in the rain too."}},
		Projects: []string{"GARDEN"}, Chosen: "GARDEN", Title: "The gate squeaks"}
	for _, tc := range []struct {
		answer string
		want   StandsVerdict // "": an error
	}{
		{`{"evidence":"in the rain","kind":"detail","verdict":"stands"}`, Stands},
		{`{"evidence":"in the rain","kind":"detail","verdict":" Stands "}`, Stands},
		{`{"evidence":"oil first","kind":"ends","verdict":"falls"}`, Falls},
		{`{"evidence":"oil first","kind":"ends","verdict":"FALLS"}`, Falls},
		{`{"evidence":"maybe","kind":"other","verdict":"unsure"}`, StandsUnsure},
		{`{"evidence":"in the rain","kind":"detail","verdict":"yes"}`, ""},
		{`{"evidence":"in the rain","kind":"detail"}`, ""},
		{`stands`, ""},
		{``, ""},
	} {
		got, err := CheckRequestStands(context.Background(), &reviewClient{answer: tc.answer}, q)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("answer %q: verdict %q, error %v; want %q", tc.answer, got, err, tc.want)
		}
	}
}

// The request check gets its own instructions, not the review's, and as data
// the question it was given, with the line that marks the later words, in
// order.
func TestCheckRequestStandsSendsItsOwnInstructionsAndTheQuestion(t *testing.T) {
	q := ProjectQuestion{Conversation: []Said{{1, "room", "Wispr, file an issue in garden: the gate squeaks."}, {1, "assistant", checkingTheRequest}, {2, "room", "It squeaks in the rain too."}},
		Projects: []string{"GARDEN", "KITCHEN"}, Chosen: "GARDEN", Title: "The gate squeaks"}
	client := &reviewClient{answer: `{"evidence":"in the rain","kind":"detail","verdict":"stands"}`}
	if _, err := CheckRequestStands(context.Background(), client, &q); err != nil {
		t.Fatal(err)
	}
	if len(client.messages) != 2 || client.messages[0].Role != "system" || client.messages[0].Content != requestStandsPrompt || requestStandsPrompt == projectReviewPrompt ||
		!strings.Contains(requestStandsPrompt, `"`+checkingTheRequest+`"`) || client.messages[1].Role != "user" {
		t.Fatalf("the request check was sent %+v; want its own instructions, which name the marking line, then the question", client.messages)
	}
	const want = `{"conversation":[{"exchange":1,"speaker":"room","words":"Wispr, file an issue in garden: the gate squeaks."},{"exchange":1,"speaker":"assistant","words":"(checking the request)"},{"exchange":2,"speaker":"room","words":"It squeaks in the rain too."}],"projects":["GARDEN","KITCHEN"],"chosen":"GARDEN","title":"The gate squeaks"}`
	if got := client.messages[1].Content; got != want {
		t.Errorf("the request check was sent\n%s\nwant\n%s", got, want)
	}
}

// The room waits 15 seconds at most for the request check, as for the review.
func TestCheckRequestStandsGivesUpAfter15Seconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		got, err := CheckRequestStands(context.Background(), waitingClient{}, &ProjectQuestion{Chosen: "GARDEN"})
		if took := time.Since(began); err == nil || got != "" || took != 15*time.Second {
			t.Fatalf("a request check that never answers: verdict %q, error %v, after %v; want an error after 15s", got, err, took)
		}
	})
}

// An interim that the recorder ends as two lines of the room's while the model
// reads is checked for the request before the write: the words are the same,
// but the room now said more than one line. "Wispr file an issue in garden the
// gate squeaks hold on a second" heard as one interim, and ended as two lines
// with "hold on a second" as the second, files nothing, with a request check
// that finds that the request falls after that line; as when the two lines
// were there before the call. A line that only grows stays one line of the
// room's: no request check, and it files.
func TestAnInterimThatTheRecorderEndsAsTwoLinesIsCheckedBeforeTheWrite(t *testing.T) {
	const later = "hold on a second"
	split := func(m *meeting) {
		m.room("Wispr file an issue in garden the gate squeaks")
		m.room(later)
	}
	for _, tc := range []struct {
		name           string
		before, during func(*meeting)
		filed, checks  int // checks: request-check calls, two for each reading
	}{
		{"two lines before the call", split, nil, 0, 2},
		{"an interim ended as two lines while the model reads", func(m *meeting) { m.interimOf("Wispr file an issue in garden the gate squeaks " + later) }, split, 0, 2},
		{"an interim that grows while the model reads", func(m *meeting) { m.interimOf("Wispr file an issue in garden the gate squeaks") },
			func(m *meeting) { m.room("Wispr file an issue in garden the gate squeaks " + later) }, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandsRig(yesToAll, fallsOn(later, Falls))
			tc.before(g.m)
			g.during = tc.during
			r := g.file(context.Background(), "call-1")
			if _, checks := g.counts(); len(g.writer.issues) != tc.filed || checks != tc.checks {
				t.Fatalf("%s, filed %d, %d request checks; want %d filed and %d request checks", r.Output, len(g.writer.issues), checks, tc.filed, tc.checks)
			}
		})
	}
}

// After a held write, the key has to come after the room's last line that the
// review read: "Wispr, file the gate.", "In garden." and "Hmm, let's see if the
// oil helps first." hold the write, and a bare "Yes." then files nothing,
// though the room said the key before the doubt.
func TestAKeySaidBeforeTheRoomsLastLineDoesNotCountAfterAHeldWrite(t *testing.T) {
	const later = "Hmm, let's see if the oil helps first."
	g := newStandsRig(yesToAll, fallsOn(later, Falls))
	g.m.room("Wispr, file the gate.")
	g.m.room("In garden.")
	g.m.room(later)
	if r := g.file(context.Background(), "call-1"); len(g.writer.issues) != 0 || !heldTold(r.Output, "GARDEN") {
		t.Fatalf("the doubt: %s, filed %d; want nothing filed, and the key asked for", r.Output, len(g.writer.issues))
	}
	g.m.room("Yes.")
	if r := g.file(context.Background(), "call-2"); len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("a bare yes, with the key said before the doubt: %s, filed %d; want nothing filed, and the key asked for", r.Output, len(g.writer.issues))
	}
}

// The line that marks where the room's first line ends follows the room's
// first line, not a line before it that can be the voice's words heard back.
func TestTheRequestCheckMarksAfterTheRoomsFirstLineNotAnEcho(t *testing.T) {
	g := newStandsRig(yesToAll, standsToAll)
	g.m.echo("Good morning.")
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	g.m.room("It squeaks in the rain too.")
	if r := g.file(context.Background(), "call-1"); r.Status != StatusOK || len(g.writer.issues) != 1 {
		t.Fatalf("a request that stands: %s, filed %d; want one issue", r.Output, len(g.writer.issues))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.checked) == 0 {
		t.Fatal("no request check")
	}
	for _, q := range g.checked {
		i := slices.IndexFunc(q.Conversation, func(s Said) bool { return s.Words == checkingTheRequest })
		if i < 1 || q.Conversation[i-1].Words != "Wispr, file an issue in garden: the gate squeaks." {
			t.Errorf("the marking line is not right after the room's first line: %v", q.Conversation)
		}
	}
}

// A reading that ends before the room's later words is also made without the
// voice's own words: at the check before the write, the voice's "Shall I use
// GARDEN then?", the room's "Sure." and "Go ahead." said while the model read
// file nothing, when the reading up to "Sure." without that offer is unsure.
func TestAReadingBeforeTheRoomsLaterWordsLeavesOutTheVoicesOwnWordsToo(t *testing.T) {
	const offer = "Shall I use GARDEN then?"
	g := newStandsRig(func(q *ProjectQuestion) ProjectVerdict {
		if q.Conversation[len(q.Conversation)-1].Words == "Sure." && !holds(q, offer) {
			return ProjectUnsure
		}
		return ProjectNamed
	}, standsToAll)
	g.during = func(m *meeting) {
		m.wispr(offer)
		m.room("Sure.")
		m.room("Go ahead.")
	}
	g.m.room("Wispr, file an issue: the gate squeaks.")
	if r := g.file(context.Background(), "call-1"); len(g.writer.issues) != 0 {
		t.Fatalf("%s, filed %d; want nothing filed", r.Output, len(g.writer.issues))
	}
}

// A clear request that the recorder ends as two lines while the model reads
// holds no later words: "Wispr file an issue in garden the gate squeaks when
// it opens", heard as one interim and ended as two lines with "when it opens"
// as the second, files once, with a review that is unsure of the first line
// alone. The request check reads the two lines.
func TestAClearRequestThatTheRecorderSplitsWhileTheModelReadsFiles(t *testing.T) {
	const first, rest = "Wispr file an issue in garden the gate squeaks", "when it opens"
	review := func(q *ProjectQuestion) ProjectVerdict {
		if q.Conversation[len(q.Conversation)-1].Words == first {
			return ProjectUnsure
		}
		return ProjectNamed
	}
	g := newStandsRig(review, standsToAll)
	g.m.interimOf(first + " " + rest)
	g.during = func(m *meeting) {
		m.room(first)
		m.room(rest)
	}
	r := g.file(context.Background(), "call-1")
	if _, checks := g.counts(); len(g.writer.issues) != 1 || checks == 0 {
		t.Fatalf("%s, filed %d, %d request checks; want one issue, and the two lines checked", r.Output, len(g.writer.issues), checks)
	}
}
