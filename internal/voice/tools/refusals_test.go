package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// switchable is a review that gives the verdicts of the review it holds, which
// a test can change, and counts how often it was asked. A meeting with echoes
// is read twice at once, so the counts are locked.
type switchable struct {
	mu      sync.Mutex
	review  func(*ProjectQuestion) ProjectVerdict
	reviews int
	asked   []*ProjectQuestion
}

func (s *switchable) names(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
	s.mu.Lock()
	s.reviews++
	s.asked = append(s.asked, q)
	review := s.review
	s.mu.Unlock()
	return review(q), nil
}

func yesToAll(*ProjectQuestion) ProjectVerdict { return ProjectNamed }

// After the room turned the project down, no yes files there, for any title,
// also from a review that says yes to everything: only the project's key said
// since, and the voice is told to have the room say it. A review can judge the
// room's answer to the question as not naming the project instead of as a
// refusal; it is still the room's no to that question.
func TestAfterARefusalOnlyTheKeyFilesThere(t *testing.T) {
	plainNo := func(q *ProjectQuestion) ProjectVerdict {
		if v := idealJudge(q); v != ProjectRefused {
			return v
		}
		return ProjectNotNamed
	}
	for _, no := range []string{"Nope.", "No, not garden.", "Not that one.", "Put it in docs.", "Never mind.", "judged not named: Nope."} {
		t.Run(no, func(t *testing.T) {
			writer, review := &actWriter{}, &switchable{review: idealJudge}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
			m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
			if words, plain := strings.CutPrefix(no, "judged not named: "); plain {
				no, review.review = words, plainNo
			}
			m.room(no)
			refused := set.Run(context.Background(), m.call("call-1", "GARDEN", "The tap leaks"))
			if !byKeyAlone(refused.Output, "GARDEN") || len(writer.issues) != 0 {
				t.Fatalf("after %q: %+v, writes %+v; want nothing filed, and the key", no, refused, writer.issues)
			}
			m.wispr(spoken(refused))
			review.review, review.reviews = yesToAll, 0
			for i, title := range []string{"The tap leaks", "Tap is leaking"} {
				m.next()
				m.room("Wispr, yes, please file it.")
				r := set.Run(context.Background(), m.call("call-"+string(rune('2'+i)), "GARDEN", title))
				if len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") || review.reviews != 0 {
					t.Fatalf("a yes for %q: %+v, writes %+v, %d reviews; want nothing filed, the key named, and no review", title, r, writer.issues, review.reviews)
				}
				m.wispr(spoken(r))
			}
			m.room("Garden.")
			if r := set.Run(context.Background(), m.call("call-4", "GARDEN", "The tap leaks")); r.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the key: %+v, writes %+v; want one issue", r, writer.issues)
			}
		})
	}
}

// The room's yes to the question about KITCHEN is no yes to GARDEN, also from a
// review that says yes to everything. The control: it files the KITCHEN issue.
func TestAYesToAnotherProjectsQuestionFilesNothingHere(t *testing.T) {
	for _, project := range []string{"GARDEN", "KITCHEN"} {
		writer, review, m := &actWriter{}, &switchable{review: func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }}, newMeeting()
		set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: review.names})
		m.room("Wispr, the tap drips. Please file it.")
		m.wispr(spoken(set.Run(context.Background(), m.call("call-1", "KITCHEN", "The tap drips"))))
		m.room("Yes.")
		review.review = yesToAll
		r := set.Run(context.Background(), m.call("call-2", project, "The tap drips"))
		if filed := len(writer.issues) == 1; filed != (project == "KITCHEN") {
			t.Errorf("%s after a yes to KITCHEN's question: %+v, writes %+v; want filed %v", project, r, writer.issues, project == "KITCHEN")
		}
	}
}

// Words that can be Wispr's own heard back can stop a filing, never make one:
// the review reads the meeting with them and without them, and both readings
// must say yes. The control: the room's own yes files beside such words.
func TestWordsThatCanBeWisprsOwnFileNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(m *meeting)
		filed  bool
	}{
		"a yes heard while Wispr spoke":          {func(m *meeting) { m.echo("Yes.") }, false},
		"the room's yes, and Wispr heard back":   {func(m *meeting) { m.echo("Do you mean the garden"); m.room("Yes.") }, true},
		"the room's yes, and a no under Wispr":   {func(m *meeting) { m.room("Yes."); m.echo("No, not garden.") }, false},
		"the room's yes, with no words of Wispr": {func(m *meeting) { m.room("Yes.") }, true},
	} {
		t.Run(name, func(t *testing.T) {
			writer, review := &actWriter{}, &switchable{review: idealJudge}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: review.names})
			m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
			tc.answer(m)
			review.asked = nil
			r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
			if filed := len(writer.issues) == 1; filed != tc.filed {
				t.Fatalf("%+v, writes %+v; want filed %v", r, writer.issues, tc.filed)
			}
			echoes := 0
			for _, l := range m.talk(1).Lines {
				if l.Speaker == SpeakerEcho {
					echoes++
				}
			}
			if echoes == 0 {
				return
			}
			with, without := 0, 0
			for _, q := range review.asked[:2] {
				n := 0
				for _, said := range q.Conversation {
					if said.Speaker == "room or assistant" {
						n++
					}
				}
				switch n {
				case echoes:
					with++
				case 0:
					without++
				}
			}
			if with != 1 || without != 1 {
				t.Errorf("the reviews %+v; want one reading with the %d lines that can be Wispr's, and one without", review.asked, echoes)
			}
		})
	}
}

// A delete while a call is in its review stops its write: its yes can be to the
// words that are gone. No review is sent the deleted words, and the voice is told
// to have the room say the key. After that, the key said files, and its review
// gets no deleted word.
func TestADeleteWhileACallIsReviewedFilesNothing(t *testing.T) {
	writer, store, m, reviews := &actWriter{}, &actStore{}, newMeeting(), []*ProjectQuestion{}
	var mu sync.Mutex // a call's readings are reviewed side by side
	set := New(&Config{Writer: writer, Store: store, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		mu.Lock()
		defer mu.Unlock()
		if reviews = append(reviews, q); len(reviews) == 1 {
			m.room("The door code is four four two.")
			m.deleteLast()
		}
		return idealJudge(q), nil
	}})
	m.room("Wispr, file an issue in garden: the gate sticks.")
	r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
	if len(writer.issues) != 0 || len(reviews) != 1 || !byKeyAlone(r.Output, "GARDEN") || store.rows[0].Status != string(StatusRefused) {
		t.Fatalf("%+v, writes %+v, %d reviews, row %+v; want nothing filed, one review, the key, and a refused row", r, writer.issues, len(reviews), store.rows)
	}
	m.wispr(spoken(r))
	m.room("Yes, garden.")
	if r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("the key after the delete: %+v, writes %+v; want one issue", r, writer.issues)
	}
	for _, q := range reviews {
		for _, said := range q.Conversation {
			if strings.Contains(said.Words, "four") {
				t.Errorf("a review was sent the deleted words: %+v", q.Conversation)
			}
		}
	}
}

// A delete while both requests of the check before the write are out stops the
// write too, and the voice is told that the delete did. No request goes out after
// it, so only the last look at the meeting sees it. The control: with no delete
// the issue is filed.
func TestADeleteDuringTheLastReviewFilesNothing(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			writer, m, answer := &actWriter{}, newMeeting(), make(chan struct{})
			var reviews, checks atomic.Int32
			set := New(&Config{Writer: writer, Store: &actStore{},
				NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
					if reviews.Add(1) == 1 {
						m.room("Thanks.") // so the meeting is judged again before the write
						return ProjectNamed, nil
					}
					<-answer
					return ProjectNamed, nil
				},
				RequestStands: func(context.Context, *ProjectQuestion) (StandsVerdict, error) {
					checks.Add(1)
					<-answer
					return Stands, nil
				}})
			m.room("Wispr, file an issue in garden: the gate sticks.")
			done := make(chan Result, 1)
			go func() { done <- set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")) }()
			synctest.Wait()
			reviewed, checked := reviews.Load(), checks.Load()
			if reviewed < 2 || checked == 0 {
				t.Errorf("control: %d reviews and %d request checks are out before the write; want the second review and a request check", reviewed, checked)
			}
			if deleted {
				m.deleteLast()
			}
			close(answer)
			r := <-done
			want := 1
			if deleted {
				want = 0
			}
			if len(writer.issues) != want || strings.Contains(r.Output, "were deleted while the issue was checked") != deleted || byKeyAlone(r.Output, "GARDEN") != deleted {
				t.Errorf("deleted %v: %+v, writes %+v", deleted, r, writer.issues)
			}
			if reviews.Load() != reviewed || checks.Load() != checked {
				t.Errorf("control: a request went out after the delete: %d reviews and %d request checks, and %d and %d before it", reviews.Load(), checks.Load(), reviewed, checked)
			}
		})
	}
}

// After a delete a bare yes files nothing, for any project: it can be to the
// words that are gone. The voice is told that the key files. A refusal from
// before the delete stays, though its words are gone. The control: with no
// delete, the yes files.
func TestAYesAfterADeleteFilesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		no, deleted bool
		filed       bool
	}{
		"no delete":                  {false, false, true},
		"a delete":                   {false, true, false},
		"a refusal, then its delete": {true, true, false},
		"a refusal, and no delete":   {true, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			writer, review := &actWriter{}, &switchable{review: idealJudge}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: review.names})
			m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
			if tc.no {
				m.room("No, not garden.")
				m.wispr(spoken(set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))))
			}
			if tc.deleted {
				m.deleteLast()
			}
			review.review = yesToAll
			m.next()
			m.room("Wispr, yes.")
			r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks"))
			if filed := len(writer.issues) == 1; filed != tc.filed || !filed && !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("%+v, writes %+v; want filed %v, else the key named", r, writer.issues, tc.filed)
			}
			if !tc.filed {
				m.room("Garden.")
				if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The gate sticks")); len(writer.issues) != 1 {
					t.Errorf("the key: %+v; want one issue", r)
				}
			}
		})
	}
}

// What the room says in a later exchange while a call is in its review is
// judged before the write, whatever words it uses.
func TestALaterExchangeIsJudgedBeforeTheWrite(t *testing.T) {
	for _, no := range []string{"Wispr, nope, docs.", "Wispr, not garden, docs.", "Wispr, stop, do not file that.", "Wispr, no, docs.", "Wispr, thanks."} {
		t.Run(no, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				writer, release, m := &actWriter{}, make(chan struct{}), newMeeting()
				set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
					<-release
					return idealJudge(q), nil
				}})
				m.room("Wispr, file an issue in garden: the tap leaks.")
				done := make(chan Result, 1)
				c := m.call("call-1", "GARDEN", "The tap leaks")
				go func() { done <- set.Run(context.Background(), c) }()
				synctest.Wait()
				m.next()
				m.room(no)
				close(release)
				r := <-done
				if filed := len(writer.issues) == 1; filed != (no == "Wispr, thanks.") {
					t.Errorf("%q in the next exchange while the call is in review: %+v, writes %+v", no, r, writer.issues)
				}
			})
		})
	}
}

// The key inside the room's no is not the key said after it: a longer form of
// it later files nothing, the key itself files.
func TestTheKeyInsideANoIsNotTheKeySaidAfterIt(t *testing.T) {
	writer, review := &actWriter{}, &switchable{review: idealJudge}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
	m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
	m.room("No, not garden.")
	m.wispr(spoken(set.Run(context.Background(), m.call("call-1", "GARDEN", "The tap leaks"))))
	review.review = yesToAll
	for i, said := range []string{"Gardens.", "Garden."} {
		m.room(said)
		r := set.Run(context.Background(), m.call("call-"+string(rune('2'+i)), "GARDEN", "The tap leaks"))
		if filed := len(writer.issues) == 1; filed != (said == "Garden.") {
			t.Errorf("%q after the no: %+v, writes %+v", said, r, writer.issues)
		}
		m.wispr(spoken(r))
	}
}

// A call whose review was unsure while another call's review found the room's
// no, or while words were deleted, gets no question about the project: its yes
// could not file there. A key in the deleted words no longer counts. The voice
// has the room say the key. The controls: with neither meanwhile, or with a
// delete before any call was judged, it gets the question.
func TestAnUnsureReviewAfterARefusalOrADeleteMeanwhileAsksForTheKey(t *testing.T) {
	for _, tc := range []struct{ order, want string }{
		{"hold GARDEN/tap|Not that one.|GARDEN/lamp|end 1", "saying the project's key, GARDEN,"},
		{"hold GARDEN/tap|Thanks.|delete|end 1", "saying the project's key, GARDEN,"},
		{"The garden is cold.|hold GARDEN/tap|delete|end 1", "saying the project's key, GARDEN,"},
		{"hold GARDEN/tap|Thanks.|GARDEN/lamp|end 1", "Do you mean the GARDEN project?"},
		{"The lamp is dim.|delete|GARDEN/tap", "Do you mean the GARDEN project?"},
	} {
		_, told := runOrder(t, tc.order)
		if out := toldTo(told, 1); !toldIn(out, tc.want) {
			t.Errorf("%s: the held call was told %s; want %q", tc.order, out, tc.want)
		}
	}
}

// parentWriter refuses the parent of the first issue once refuse is closed, and
// files the others.
type parentWriter struct {
	actWriter
	refuse chan struct{}
	writes int
}

//nolint:gocritic // Writer takes NewIssue by value.
func (w *parentWriter) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	if w.writes++; w.writes == 1 {
		<-w.refuse
		return dispatch.Created{}, dispatch.ErrParentRefused
	}
	return w.actWriter.CreateIssue(ctx, n)
}

// The write again without the parent that Dispatch refused is judged again on
// what the room said meanwhile. Nothing was made by the first write, so a stop
// leaves the row refused and the issue free to be filed later.
func TestTheWriteAfterARefusedParentIsJudgedAgain(t *testing.T) {
	for _, tc := range []struct {
		said  string
		filed bool
	}{{"", true}, {"No.", false}, {"Never mind.", false}} {
		t.Run(tc.said, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				writer, store, m := &parentWriter{refuse: make(chan struct{})}, &runnerStore{}, newMeeting()
				set := New(&Config{Writer: writer, Store: store, RequestStands: standsToAll, NamesProject: idealReview})
				m.room("Wispr, file an issue in garden: the tap leaks.")
				c := m.call("call-1", "GARDEN", "The tap leaks")
				c.Args = []byte(`{"project":"GARDEN","title":"The tap leaks","parent":"GARDEN-2"}`)
				done := make(chan Result, 1)
				go func() { done <- set.Run(context.Background(), c) }()
				synctest.Wait() // the first write is at Dispatch
				if tc.said != "" {
					m.room(tc.said)
				}
				close(writer.refuse)
				r := <-done
				if filed := len(writer.issues) == 1; filed != tc.filed {
					t.Fatalf("%+v, writes %+v; want filed %v", r, writer.issues, tc.filed)
				}
				if tc.filed {
					return
				}
				if row := store.rows[0]; r.Status != StatusRefused || row.Status != string(StatusRefused) || row.Reason == "" {
					t.Fatalf("%+v, row %+v; want a refusal in both", r, row)
				}
				// The issue is not there, so a later call is judged, not told to look for it.
				m.room("Garden, please.")
				if again := set.Run(context.Background(), m.call("call-2", "GARDEN", "The tap leaks")); strings.Contains(again.Output, "look for it in Dispatch") || again.Status != StatusOK {
					t.Errorf("a later call with the key: %+v; want it filed", again)
				}
			})
		})
	}
}

// A write judged again before it went is not judged a third time when Dispatch
// refuses its parent and the room said nothing since: the check compares what
// was said with what it judged last.
func TestTheWriteAgainWithoutTheParentComparesWithTheLastJudgment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writer, m, reviews := &parentWriter{refuse: make(chan struct{})}, newMeeting(), 0
		var mu sync.Mutex // a call's readings are reviewed side by side
		set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			mu.Lock()
			defer mu.Unlock()
			if reviews++; reviews == 1 {
				m.room("It leaks a lot.") // said while the model reads
			}
			return idealJudge(q), nil
		}})
		m.room("Wispr, file an issue in garden: the tap leaks.")
		c := m.call("call-1", "GARDEN", "The tap leaks")
		c.Args = []byte(`{"project":"GARDEN","title":"The tap leaks","parent":"GARDEN-2"}`)
		done := make(chan Result, 1)
		go func() { done <- set.Run(context.Background(), c) }()
		synctest.Wait() // judged again, and the first write is at Dispatch
		close(writer.refuse)
		if r := <-done; r.Status != StatusOK || reviews != 2 {
			t.Errorf("%+v after %d reviews; want it filed after two", r, reviews)
		}
	})
}

// A call cancelled while its write again without the parent is checked sent
// nothing that Dispatch made: its row reads cancelled, not unknown, and a later
// call for the issue is judged, not told to look for it in Dispatch.
func TestACancelDuringTheCheckBeforeTheWriteAgainMakesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writer, store, m, reviews := &parentWriter{refuse: make(chan struct{})}, &runnerStore{}, newMeeting(), 0
		var mu sync.Mutex // a call's readings are reviewed side by side
		set := New(&Config{Writer: writer, Store: store, RequestStands: standsToAll, NamesProject: func(ctx context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			mu.Lock()
			reviews++
			n := reviews
			mu.Unlock()
			if n == 2 {
				<-ctx.Done() // the check before the write again
				return "", ctx.Err()
			}
			return idealJudge(q), nil
		}})
		m.room("Wispr, file an issue in garden: the tap leaks.")
		c := m.call("call-1", "GARDEN", "The tap leaks")
		c.Args = []byte(`{"project":"GARDEN","title":"The tap leaks","parent":"GARDEN-2"}`)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan Result, 1)
		go func() { done <- set.Run(ctx, c) }()
		synctest.Wait() // the first write is at Dispatch
		m.room("Thanks.")
		close(writer.refuse)
		synctest.Wait()
		cancel()
		if r, row := <-done, store.rows[0]; r.Status != StatusCancelled || row.Status != string(StatusCancelled) {
			t.Fatalf("%+v, row %+v; want both cancelled", r, row)
		}
		m.room("Garden, please.")
		if again := set.Run(context.Background(), m.call("call-2", "GARDEN", "The tap leaks")); again.Status != StatusOK || len(writer.issues) != 1 {
			t.Errorf("a later call with the key: %+v; want it filed", again)
		}
	})
}

// A refusal that another call's review found while a write waited stops the
// write again without the parent, though the room said nothing new: after the
// room's no only the key said since files there. The control: with no such
// call, the write goes.
func TestARefusalJudgedWhileAWriteWaitsStopsIt(t *testing.T) {
	rig := orderRig{judge: func(q *ProjectQuestion) ProjectVerdict {
		if q.Title == "lamp" {
			return ProjectRefused
		}
		return idealJudge(q)
	}}
	for _, tc := range []struct {
		order string
		filed []string
	}{
		{"The tap in garden.|parent GARDEN/tap|GARDEN/lamp|refuse", nil},
		{"The tap in garden.|parent GARDEN/tap|refuse", []string{"GARDEN/tap"}},
	} {
		if filed, told := rig.play(t, tc.order); !slices.Equal(filed, tc.filed) {
			t.Errorf("%s\nfiled %q; want %q\n%s", tc.order, filed, tc.filed, strings.Join(told, "\n"))
		}
	}
}

// The room's no to the question about one project stays that project's when
// the voice then tries another project for the issue and the review says no: a
// bare yes later does not file in the project that the room said no to, also
// from a review that says yes to everything. The other project needs its key
// only when the review says that the room refused it. The controls: the same
// no, judged on a call for the project that was asked about.
func TestANoToTheQuestionStaysWithItsProject(t *testing.T) {
	for _, tc := range []struct {
		tried   string
		verdict ProjectVerdict
		docsKey bool // DOCS then needs its key
	}{
		{"DOCS", ProjectNotNamed, false},
		{"DOCS", ProjectRefused, true},
		{"GARDEN", ProjectNotNamed, false},
		{"GARDEN", ProjectRefused, false},
	} {
		t.Run(tc.tried+" "+string(tc.verdict), func(t *testing.T) {
			writer, review := &actWriter{}, &switchable{review: idealJudge}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
			m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
			m.room("No.")
			review.review = func(*ProjectQuestion) ProjectVerdict { return tc.verdict }
			tried := set.Run(context.Background(), m.call("call-1", tc.tried, "The tap leaks"))
			if tc.tried == "DOCS" && byKeyAlone(tried.Output, "DOCS") != tc.docsKey {
				t.Fatalf("the DOCS call: %s; want DOCS to need its key: %v", tried.Output, tc.docsKey)
			}
			m.wispr(spoken(tried))
			review.review = yesToAll
			m.next()
			m.room("Wispr, yes.")
			r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The tap leaks"))
			if len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("a bare yes after the no to GARDEN: %s, filed %d; want nothing filed and the key asked for", r.Output, len(writer.issues))
			}
		})
	}
}

// With no list of the keys, the project that the voice writes in another case or
// with spaces is the same project: the room's no to it holds, and so does the
// count of questions about it. The controls: the same with the list.
func TestWithNoKeyListAProjectIsOneWhateverTheVoiceWrites(t *testing.T) {
	for _, keys := range [][]string{nil, {"GARDEN", "DOCS"}} {
		for _, written := range []string{"GARDEN", "garden", " Garden "} {
			writer, review := &actWriter{}, &switchable{review: idealJudge}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return keys }, RequestStands: standsToAll, NamesProject: review.names})
			m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
			m.room("No, not garden.")
			m.wispr(spoken(set.Run(context.Background(), m.call("call-1", "GARDEN", "The tap leaks"))))
			review.review = yesToAll
			m.next()
			m.room("Wispr, yes, please file it.")
			if r := set.Run(context.Background(), m.call("call-2", written, "The tap leaks")); len(writer.issues) != 0 {
				t.Errorf("keys %v, the voice writes %q after the no to GARDEN and a bare yes: %s; want nothing filed", keys, written, r.Output)
			}
		}
		set := New(&Config{Writer: &actWriter{}, Store: &runnerStore{}, ProjectKeys: func() []string { return keys }, RequestStands: standsToAll, NamesProject: always(ProjectUnsure)})
		m := newMeeting()
		m.room("Wispr, the gate sticks. Please file it.")
		asked := 0
		for i, written := range []string{"GARDEN", "garden", " Garden ", "GARDEN", "garden", " Garden "} {
			r := set.Run(context.Background(), m.call(strconv.Itoa(i), written, "The gate sticks"))
			if strings.Contains(r.Output, "Do you mean the") {
				asked++
			}
			m.wispr(spoken(r))
			m.room("Hmm.")
		}
		if asked > maxProjectAsks {
			t.Errorf("keys %v, the voice's spelling changes: the question came %d times in one exchange; want %d at most", keys, asked, maxProjectAsks)
		}
	}
}

// doubtJudge says unsure of a reading whose last words of the room are doubt,
// and else what idealJudge says: a model that reads a later "Sure, go ahead."
// as a yes.
func doubtJudge(doubt string) func(*ProjectQuestion) ProjectVerdict {
	return func(q *ProjectQuestion) ProjectVerdict {
		for i := len(q.Conversation) - 1; i >= 0; i-- {
			if said := q.Conversation[i]; said.Speaker == "room" {
				if strings.Contains(said.Words, doubt) {
					return ProjectUnsure
				}
				break
			}
		}
		return idealJudge(q)
	}
}

// At the check right before the write, the model's own unsure means that the
// room raised a doubt after its yes: nothing is written, the room has to say the
// key, and a bare yes later files nothing. The key said then files the issue.
// The control: the same order without the doubt files once.
func TestADoubtBeforeTheWriteNeedsTheKey(t *testing.T) {
	for _, tc := range []struct {
		more  string // what the room says while the model reads the yes
		doubt bool
	}{
		{"Hmm, wait, is that right?", true},
		{"Thanks.", false},
	} {
		t.Run(tc.more, func(t *testing.T) {
			writer, m := &actWriter{}, newMeeting()
			var mu sync.Mutex
			reviews := 0
			judge := doubtJudge("is that right?")
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				mu.Lock()
				reviews++
				first := reviews == 1
				mu.Unlock()
				if first {
					m.room(tc.more)
					return ProjectNamed, nil
				}
				return judge(q), nil
			}})
			m.room("Wispr, file an issue in garden: the gate sticks.")
			r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
			if !tc.doubt {
				if r.Status != StatusOK || len(writer.issues) != 1 {
					t.Fatalf("thanks during the review: %s, filed %d; want one issue", r.Output, len(writer.issues))
				}
				return
			}
			if len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("a doubt during the review: %s, filed %d; want nothing and the key asked for", r.Output, len(writer.issues))
			}
			m.wispr(spoken(r))
			m.next()
			m.room("Wispr, yes, file it.")
			if r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("a bare yes after the doubt: %s, filed %d; want nothing and the key asked for", r.Output, len(writer.issues))
			}
			m.room("Garden.")
			if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The gate sticks")); r.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the key after the doubt: %s, filed %d; want one issue", r.Output, len(writer.issues))
			}
		})
	}
}

// When the room has said more than one line since it answered the question,
// what it said before its later words is judged too. A doubt between its answer
// and a later yes needs the key: a bare yes files nothing, the key said after
// the doubt files. The controls: the same orders without the doubt, and
// confirmations with a second line after the yes, file once.
func TestADoubtBetweenTheAnswerAndALaterYesNeedsTheKey(t *testing.T) {
	const doubt = "Hang on, are we sure?"
	for _, tc := range []struct {
		room  []string
		filed int
	}{
		{[]string{"Yes.", doubt, "Sure, go ahead."}, 0},
		{[]string{"Hmm.", doubt, "Yes, thanks."}, 0},
		{[]string{"Yes.", doubt, "Sure, go ahead.", "Garden."}, 1},
		{[]string{"Yes.", "Sure, go ahead."}, 1},
		{[]string{"Yes.", "Thanks."}, 1},
		{[]string{"Yes, garden.", "Great, thanks."}, 1},
		{[]string{"Yes.", "Yes, please file it.", "Thanks."}, 1},
	} {
		t.Run(strings.Join(tc.room, " "), func(t *testing.T) {
			writer, review := &actWriter{}, &switchable{review: doubtJudge(doubt)}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
			m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
			for _, words := range tc.room {
				m.room(words)
			}
			r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
			if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("%s, filed %d; want %d, and the key asked for where nothing is filed", r.Output, len(writer.issues), tc.filed)
			}
			if tc.filed == 1 {
				return
			}
			m.wispr(spoken(r))
			m.next()
			m.room("Wispr, yes.")
			if r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); len(writer.issues) != 0 {
				t.Fatalf("a bare yes later: %s, filed %d; want nothing", r.Output, len(writer.issues))
			}
			m.room("Garden.")
			if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The gate sticks")); r.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the key after the doubt: %s, filed %d; want one issue", r.Output, len(writer.issues))
			}
		})
	}
}

// A reading before the room's later words that gets no verdict files nothing.
func TestAReadingBeforeTheLaterWordsWithNoVerdictFilesNothing(t *testing.T) {
	writer := &actWriter{}
	calls := 0
	var mu sync.Mutex
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		if last := q.Conversation[len(q.Conversation)-1]; last.Words == "Sure, go ahead." || strings.HasPrefix(last.Words, "Wispr,") {
			return idealJudge(q), nil
		}
		return "", nil
	}})
	m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
	m.room("Yes.")
	m.room("Sure, go ahead.")
	if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")); r.Status != StatusError || len(writer.issues) != 0 {
		t.Fatalf("%+v, filed %d, %d reviews; want an error and nothing filed", r, len(writer.issues), calls)
	}
}

// A plain no once only the key could file in the project, after the room had
// said the key again, is kept too: the key said before it no longer counts, so
// a bare yes later files nothing. The key said after it files.
func TestANoAfterTheKeySaidAgainIsKept(t *testing.T) {
	writer, review := &actWriter{}, &switchable{review: idealJudge}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
	m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
	m.room("No, not garden.")
	m.wispr(spoken(set.Run(context.Background(), m.call("call-1", "GARDEN", "The tap leaks"))))
	m.room("Is garden still a thing? Leave it.")
	review.review = func(*ProjectQuestion) ProjectVerdict { return ProjectNotNamed }
	m.wispr(spoken(set.Run(context.Background(), m.call("call-2", "GARDEN", "The tap leaks"))))
	review.review = yesToAll
	m.next()
	m.room("Wispr, yes.")
	if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The tap leaks")); len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("a bare yes after the second no: %s, filed %d; want nothing and the key asked for", r.Output, len(writer.issues))
	}
	m.room("Garden.")
	if r := set.Run(context.Background(), m.call("call-4", "GARDEN", "The tap leaks")); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("the key after the second no: %s, filed %d; want one issue", r.Output, len(writer.issues))
	}
}

// parentRefuser refuses the parent of each write, and first runs during.
type parentRefuser struct {
	actWriter
	during func()
}

//nolint:gocritic // Writer takes NewIssue by value.
func (w *parentRefuser) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	if n.Parent != "" {
		during := w.during
		w.during = func() {}
		during()
		return dispatch.Created{}, dispatch.ErrParentRefused
	}
	return w.actWriter.CreateIssue(ctx, n)
}

// While Dispatch refuses the parent of a filing, another call has the room's no
// to the project judged: the write without the parent then files nothing and has
// the room say the key, though the room said nothing new.
func TestARefusalWhileTheParentIsRefusedStopsTheWrite(t *testing.T) {
	review, writer := &switchable{review: yesToAll}, &parentRefuser{}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
	m := newMeeting()
	m.room("Wispr, the tap leaks in garden. File it under the open one.")
	c := m.call("call-1", "GARDEN", "The tap leaks")
	c.Args = json.RawMessage(`{"project":"GARDEN","title":"The tap leaks","parent":"GARDEN-100"}`)
	other := m.call("call-2", "GARDEN", "The tap is leaking")
	writer.during = func() {
		review.review = func(*ProjectQuestion) ProjectVerdict { return ProjectRefused }
		set.Run(context.Background(), other)
	}
	if r := set.Run(context.Background(), c); len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("%s, filed %d; want nothing and the key asked for", r.Output, len(writer.issues))
	}
}

// A delete ends the question: after it, a call for another project whose key
// the room said gets its own question, and is not told to wait for the one that
// the voice asked before the delete.
func TestADeleteEndsTheQuestion(t *testing.T) {
	set := New(&Config{Writer: &actWriter{}, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }, RequestStands: standsToAll, NamesProject: idealReview})
	m := newMeeting()
	m.room("Wispr, the gate sticks and the light is out. The kitchen is cold. File them.")
	asked := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
	if !strings.Contains(asked.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the first call: %s; want the question about GARDEN", asked.Output)
	}
	m.room("Thanks.")
	m.deleteLast()
	m.wispr(spoken(asked))
	if r := set.Run(context.Background(), m.call("call-2", "KITCHEN", "The light is out")); !strings.Contains(r.Output, "Do you mean the KITCHEN project?") {
		t.Fatalf("a call for KITCHEN after the delete: %s; want the question about KITCHEN", r.Output)
	}
}

// paraphrase is a question as a voice can say it, without the project's key.
const paraphrase = "Should I put it there?"

// A question that the voice says without the key, "Should I put it there?",
// still counts once the room has spoken since it was sent: the third call for
// the project in the exchange gets the key asked for, not the question again.
func TestAQuestionSaidWithoutTheKeyCounts(t *testing.T) {
	writer, m := &actWriter{}, newMeeting()
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: idealReview})
	m.room("Wispr, the gate sticks. Please file it.")
	for i, answer := range []string{"", "Hmm.", "Well."} {
		if answer != "" {
			m.room(answer)
		}
		r := set.Run(context.Background(), m.call("call-"+strconv.Itoa(i), "GARDEN", "The gate sticks"))
		if asked := strings.Contains(r.Output, "Do you mean the GARDEN project?"); asked != (i < 2) || i == 2 && !byKeyAlone(r.Output, "GARDEN") {
			t.Fatalf("call %d, after %q: %s; want the question twice, then the key asked for", i, answer, r.Output)
		}
		m.wispr(paraphrase)
	}
	if len(writer.issues) != 0 {
		t.Fatalf("filed %d; want nothing", len(writer.issues))
	}
}

// The readings before the room's later words after a question that the voice
// said without the key: its first words since the question are where it said
// it. A doubt between the yes and a later yes needs the key; the control files
// once.
func TestADoubtAfterAQuestionSaidWithoutTheKeyNeedsTheKey(t *testing.T) {
	const doubt = "Hang on, are we sure?"
	for _, tc := range []struct {
		room  []string
		filed int
	}{
		{[]string{"Yes.", doubt, "Sure, go ahead."}, 0},
		{[]string{"Yes.", "Sure, go ahead."}, 1},
	} {
		t.Run(strings.Join(tc.room, " "), func(t *testing.T) {
			writer, m := &actWriter{}, newMeeting()
			// A review that takes the room's answer to "Should I put it there?" for a
			// yes, and is unsure after the doubt.
			judge := func(q *ProjectQuestion) ProjectVerdict {
				last := ""
				for _, said := range q.Conversation {
					if said.Speaker == "room" {
						last = said.Words
					}
				}
				switch {
				case last == doubt || strings.HasPrefix(last, "Wispr,"):
					return ProjectUnsure
				case slices.ContainsFunc(q.Conversation, func(s Said) bool { return s.Words == paraphrase }):
					return ProjectNamed
				}
				return ProjectUnsure
			}
			review := &switchable{review: judge}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
			m.room("Wispr, the gate sticks. Please file it.")
			if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
				t.Fatalf("the first call: %s; want the question", r.Output)
			}
			m.wispr(paraphrase)
			for _, words := range tc.room {
				m.room(words)
			}
			r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks"))
			if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("%s, filed %d; want %d, and the key asked for where nothing is filed", r.Output, len(writer.issues), tc.filed)
			}
		})
	}
}

// A plain no to the project's own question, said by the voice without the key,
// is kept as the room's no: a bare yes later files nothing.
func TestAPlainNoToAQuestionSaidWithoutTheKeyIsKept(t *testing.T) {
	writer, review, m := &actWriter{}, &switchable{review: idealJudge}, newMeeting()
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
	m.room("Wispr, the gate sticks. Please file it.")
	if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the first call: %s; want the question", r.Output)
	}
	m.wispr(paraphrase)
	m.room("No.")
	review.review = func(*ProjectQuestion) ProjectVerdict { return ProjectNotNamed }
	if r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("a plain no to the question: %s; want the key named", r.Output)
	}
	m.wispr("Nothing was filed.")
	review.review = yesToAll
	m.next()
	m.room("Wispr, yes, file it.")
	if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The gate sticks")); len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("a bare yes after the no: %s, filed %d; want nothing and the key asked for", r.Output, len(writer.issues))
	}
}

// The readings before the room's later words skip a question whose answer
// another issue took and filed: the room's later lines answer it no more. A
// second request in a longer form of the key gets the question, not the key
// asked for.
func TestTheLaterWordsSkipAQuestionThatAnotherIssueAnswered(t *testing.T) {
	writer, m := &actWriter{}, newMeeting()
	// A review that is unsure of the tap before the room asked for it.
	judge := func(q *ProjectQuestion) ProjectVerdict {
		if q.Title == "The tap drips" && !slices.ContainsFunc(q.Conversation, func(s Said) bool { return strings.Contains(s.Words, "tap") }) {
			return ProjectUnsure
		}
		return idealJudge(q)
	}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: (&switchable{review: judge}).names})
	m.room("Wispr, the gate sticks. Please file it.")
	r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
	m.wispr(spoken(r))
	m.room("Yes.")
	if r = set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); r.Status != StatusOK {
		t.Fatalf("the yes to the question: %s; want the gate filed", r.Output)
	}
	m.wispr(spoken(r))
	m.next()
	m.room("Wispr, file another one in gardening: the tap drips.")
	r = set.Run(context.Background(), m.call("call-3", "GARDEN", "The tap drips"))
	if !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the tap in gardening: %s; want the question", r.Output)
	}
	m.wispr(spoken(r))
	m.room("Yes.")
	if r = set.Run(context.Background(), m.call("call-4", "GARDEN", "The tap drips")); r.Status != StatusOK || len(writer.issues) != 2 {
		t.Fatalf("the yes for the tap: %s, filed %d; want both issues", r.Output, len(writer.issues))
	}
}

// When the review says that the room did not ask for this issue, the readings
// before the room's later words keep no need of the key: the call leaves no
// trace in the project.
func TestAnUnaskedIssueLeavesNoNeedOfTheKey(t *testing.T) {
	writer, review := &actWriter{}, &switchable{review: func(q *ProjectQuestion) ProjectVerdict {
		if q.Conversation[len(q.Conversation)-1].Words == "Whatever." {
			return ProjectUnasked
		}
		return ProjectUnsure
	}}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
	m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
	m.room("Hmm.")
	m.room("Whatever.")
	if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, unaskedTold[1]) {
		t.Fatalf("%s; want the issue not asked for", r.Output)
	}
	review.review = yesToAll
	if r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("a review that says yes later: %s, filed %d; want one issue", r.Output, len(writer.issues))
	}
}

// At the check right before the write, the review also reads the meeting up
// to each line that the room said since the words it judged, but the last.
// After the question, "Yes.", then "Hang on, are we sure?" and "Sure, go
// ahead." file nothing when the last two lines come while the review reads
// the yes, or while Dispatch refuses the parent, as when they come before
// the call. Nor do a doubt, "Fine." and "Go ahead." during the review,
// "Thanks.", a doubt and "Sure, go ahead." during the review (the doubt is
// not the first new line), or a doubt and "Sure, go ahead." during the
// review of a request that named the project. The voice has the room say the
// key. The controls: "Sure, go ahead." alone at those times, and "Thanks."
// and "Sure." after the request, file once.
func TestEachLineTheRoomSaysMeanwhileIsReadBeforeTheWrite(t *testing.T) {
	const doubt = "Hang on, are we sure?"
	for _, tc := range []struct {
		when    string
		request bool     // the room named the project in its request, and no question was asked
		later   []string // what the room says after its yes or its request
		filed   int
	}{
		{"before the call", false, []string{doubt, "Sure, go ahead."}, 0},
		{"during the review", false, []string{doubt, "Sure, go ahead."}, 0},
		{"while the parent is refused", false, []string{doubt, "Sure, go ahead."}, 0},
		{"during the review", false, []string{doubt, "Fine.", "Go ahead."}, 0},
		{"during the review", false, []string{"Thanks.", doubt, "Sure, go ahead."}, 0},
		{"during the review", true, []string{doubt, "Sure, go ahead."}, 0},
		{"during the review", false, []string{"Sure, go ahead."}, 1},
		{"while the parent is refused", false, []string{"Sure, go ahead."}, 1},
		{"during the review", true, []string{"Thanks.", "Sure."}, 1},
	} {
		t.Run(fmt.Sprintf("%s, request %v: %s", tc.when, tc.request, strings.Join(tc.later, " ")), func(t *testing.T) {
			writer, judge := &parentRefuser{during: func() {}}, doubtJudge(doubt)
			var (
				mu    sync.Mutex
				armed bool
				m     *meeting
			)
			say := func() {
				for _, words := range tc.later {
					m.room(words)
				}
			}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				mu.Lock()
				during := armed
				armed = false
				mu.Unlock()
				if during {
					say() // the reading has the meeting up to the yes
				}
				return judge(q), nil
			}})
			if tc.request {
				m = newMeeting()
				m.room("Wispr, file an issue in garden: the gate sticks.")
			} else {
				m = askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
				m.room("Yes.")
			}
			if tc.when == "before the call" {
				say()
			}
			c := m.call("call-1", "GARDEN", "The gate sticks")
			switch tc.when {
			case "during the review":
				mu.Lock()
				armed = true
				mu.Unlock()
			case "while the parent is refused":
				c.Args = json.RawMessage(`{"project":"GARDEN","title":"The gate sticks","parent":"GARDEN-100"}`)
				writer.during = say
			}
			r := set.Run(context.Background(), c)
			if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("%s, filed %d; want %d, and the key asked for where nothing is filed", r.Output, len(writer.issues), tc.filed)
			}
		})
	}
}

// A line of the room's that the recorder changed after the review read it holds
// new words for the check right before the write: "yes", read while its line was
// open, then the line grown to "Yes, hang on, are we sure?" and a new line
// "Sure, go ahead." file nothing and have the room say the key. The control: the
// line that only gets a capital and a full stop, "Yes.", holds no new words, and
// the issue files once.
func TestALineThatGrewAfterTheReviewIsReadBeforeTheWrite(t *testing.T) {
	const doubt = "hang on, are we sure?"
	for _, grown := range []string{"Yes, hang on, are we sure?", "Yes."} {
		t.Run(grown, func(t *testing.T) {
			writer, judge := &actWriter{}, doubtJudge(doubt)
			var (
				mu    sync.Mutex
				armed bool
				m     *meeting
			)
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				mu.Lock()
				during := armed
				armed = false
				mu.Unlock()
				if during {
					m.room(grown) // the open line, as the recorder writes it in the end
					m.room("Sure, go ahead.")
				}
				return judge(q), nil
			}})
			m = askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
			m.interimOf("yes")
			c := m.call("call-1", "GARDEN", "The gate sticks")
			mu.Lock()
			armed = true
			mu.Unlock()
			r := set.Run(context.Background(), c)
			want := 1
			if strings.Contains(grown, doubt) {
				want = 0
			}
			if len(writer.issues) != want || want == 0 && !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("%s, filed %d; want %d, and the key asked for where nothing is filed", r.Output, len(writer.issues), want)
			}
		})
	}
}

// A line that only gets other capitals and points holds no new words for the
// check right before the write, so it adds no reading: "yes", read while its
// line was open, then "Yes." and "Sure." take two readings in all, one at the
// review and one at the check, and the issue files. The control: "Yeah." for
// "yes" is new words, and takes one reading more.
func TestCapitalsAndPointsAloneAddNoReadingBeforeTheWrite(t *testing.T) {
	for _, tc := range []struct {
		grown    string
		readings int
	}{{"Yes.", 2}, {"Yeah.", 3}} {
		writer := &actWriter{}
		var (
			mu           sync.Mutex
			asked, armed bool
			readings     int
			m            *meeting
		)
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
			mu.Lock()
			during := armed
			armed = false
			readings++
			unsure := !asked
			mu.Unlock()
			if unsure {
				return ProjectUnsure, nil
			}
			if during {
				m.room(tc.grown) // the open line, as the recorder writes it in the end
				m.room("Sure.")
			}
			return ProjectNamed, nil
		}})
		m = askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
		m.interimOf("yes")
		c := m.call("call-1", "GARDEN", "The gate sticks")
		mu.Lock()
		asked, armed, readings = true, true, 0
		mu.Unlock()
		r := set.Run(context.Background(), c)
		if r.Status != StatusOK || len(writer.issues) != 1 || readings != tc.readings {
			t.Errorf("%q for \"yes\": %s, filed %d, %d readings; want the issue filed and %d readings", tc.grown, r.Output, len(writer.issues), readings, tc.readings)
		}
	}
}

// A line that the recorder moved from the words that can be Wispr's own to the
// room's holds new words for the check right before the write, also when the
// words stay the same: "Yes.", then "Hang on, are we sure?" heard as possibly
// Wispr's own, and given to the room while the review reads, and "Sure, go
// ahead." file nothing and have the room say the key. The control: the doubt
// stays possibly Wispr's own, and the issue files.
func TestALineMovedToTheRoomIsReadBeforeTheWrite(t *testing.T) {
	const doubt = "Hang on, are we sure?"
	for _, tc := range []struct {
		moved bool
		filed int
	}{{true, 0}, {false, 1}} {
		writer, judge := &actWriter{}, doubtJudge(doubt)
		var (
			mu    sync.Mutex
			armed bool
			m     *meeting
		)
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			mu.Lock()
			during := armed
			armed = false
			mu.Unlock()
			if during {
				// The recorder's last word on the open line.
				if tc.moved {
					m.room(doubt)
				} else {
					m.echo(doubt)
				}
				m.room("Sure, go ahead.")
			}
			return judge(q), nil
		}})
		m = askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
		m.room("Yes.")
		m.echo(doubt)
		m.mu.Lock()
		m.interim = true // the recorder can still write this line again
		m.mu.Unlock()
		c := m.call("call-1", "GARDEN", "The gate sticks")
		mu.Lock()
		armed = true
		mu.Unlock()
		r := set.Run(context.Background(), c)
		if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
			t.Errorf("the doubt given to the room %v: %s, filed %d; want %d, and the key asked for where nothing is filed", tc.moved, r.Output, len(writer.issues), tc.filed)
		}
	}
}

// promptJudge reads as the review's prompt asks: when the room has just
// answered the question about another project than the one chosen, and its
// answer holds no key of the chosen one, the room did not name it. Else it is
// idealJudge.
func promptJudge(q *ProjectQuestion) ProjectVerdict {
	asked, answer, _ := lastAnswer(q)
	if asked != "" && answer != "" && !strings.EqualFold(asked, q.Chosen) {
		if whole, _ := keyIn(answer, q.Chosen); !whole {
			return ProjectNotNamed
		}
	}
	return idealJudge(q)
}

// The room's yes to the question about GARDEN is no no to GARDEN when a call
// for the issue in DOCS is judged first: the review's no to DOCS is not kept
// for GARDEN, and GARDEN files. A plain no to the question is kept either way.
// The controls: the GARDEN call alone.
func TestAYesToOneProjectIsNotKeptAsANoToIt(t *testing.T) {
	for _, tc := range []struct {
		answer string
		filed  int
	}{{"Yes.", 1}, {"Yes, garden.", 1}, {"No.", 0}} {
		for _, docsFirst := range []bool{true, false} {
			writer := &actWriter{}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: (&switchable{review: promptJudge}).names})
			m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
			m.room(tc.answer)
			if docsFirst {
				if r := set.Run(context.Background(), m.call("call-1", "DOCS", "The tap leaks")); r.Status == StatusOK {
					t.Fatalf("%q, the DOCS call: %s; want nothing filed", tc.answer, r.Output)
				}
			}
			r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The tap leaks"))
			if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
				t.Errorf("%q, DOCS judged first %v: %s, filed %d; want %d, and the key asked for where nothing is filed", tc.answer, docsFirst, r.Output, len(writer.issues), tc.filed)
			}
		}
	}
}

// The same with both calls at once: the DOCS call's review ends while the
// GARDEN call's still reads, and GARDEN files.
func TestAYesToOneProjectIsNotKeptAsANoToItSideBySide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writer := &actWriter{}
		var (
			mu          sync.Mutex
			armed, held bool
		)
		started, docsDone := make(chan struct{}), make(chan struct{})
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			mu.Lock()
			wait := armed && !held && q.Chosen == "GARDEN"
			held = held || wait
			mu.Unlock()
			if wait {
				close(started)
				<-docsDone
			}
			return promptJudge(q), nil
		}})
		m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
		m.room("Yes, garden.")
		mu.Lock()
		armed = true
		mu.Unlock()
		garden := make(chan Result, 1)
		go func() { garden <- set.Run(context.Background(), m.call("call-1", "GARDEN", "The tap leaks")) }()
		<-started
		docs := set.Run(context.Background(), m.call("call-2", "DOCS", "The tap leaks"))
		close(docsDone)
		if r := <-garden; r.Status != StatusOK || len(writer.issues) != 1 {
			t.Fatalf("GARDEN: %s; DOCS: %s; filed %d; want the GARDEN issue", r.Output, docs.Output, len(writer.issues))
		}
	})
}

// When the reading with the other project chosen gets no verdict, the no to
// DOCS is kept for GARDEN too, the careful side: the room has to say GARDEN's
// key, and that files. The control is TestAYesToOneProjectIsNotKeptAsANoToIt,
// where that reading says yes.
func TestANoIsKeptForTheOtherProjectWhenItsReadingFails(t *testing.T) {
	writer := &actWriter{}
	var (
		mu      sync.Mutex
		failing bool
	)
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		mu.Lock()
		fails := failing && q.Chosen == "GARDEN"
		mu.Unlock()
		if fails {
			return "", errors.New("the model gave no answer")
		}
		return promptJudge(q), nil
	}})
	m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
	m.room("Yes, garden.")
	mu.Lock()
	failing = true
	mu.Unlock()
	if r := set.Run(context.Background(), m.call("call-1", "DOCS", "The tap leaks")); r.Status == StatusOK {
		t.Fatalf("the DOCS call: %s; want nothing filed", r.Output)
	}
	mu.Lock()
	failing = false
	mu.Unlock()
	r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The tap leaks"))
	if len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("the GARDEN call: %s, filed %d; want nothing and the key asked for", r.Output, len(writer.issues))
	}
	m.wispr(spoken(r))
	m.room("Garden.")
	if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The tap leaks")); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("the key: %s, filed %d; want one issue", r.Output, len(writer.issues))
	}
}

// The reading with the other project chosen keeps a no to the issue in DOCS
// from being GARDEN's only when it is a yes, after a plain no and after a
// refusal alike:
//   - "Not sure yet." to the question about GARDEN, a no to DOCS with a reading
//     for GARDEN that is unsure, and then "Yes.": nothing files, and the room
//     has to say GARDEN's key;
//   - "Yes, garden, and not docs.", DOCS refused, with a reading for GARDEN
//     that is a yes: the GARDEN call files;
//   - the same with a reading for GARDEN that is a plain no (the control):
//     the room has to say GARDEN's key.
func TestOnlyAYesForTheOtherProjectKeepsTheNoFromIt(t *testing.T) {
	for _, tc := range []struct {
		answer, then string
		docs, garden ProjectVerdict
		filed        int
	}{
		{"Not sure yet.", "Yes.", ProjectNotNamed, ProjectUnsure, 0},
		{"Yes, garden, and not docs.", "", ProjectRefused, ProjectNamed, 1},
		{"Yes, garden, and not docs.", "", ProjectRefused, ProjectNotNamed, 0},
	} {
		writer, review := &actWriter{}, &switchable{review: idealJudge}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
		m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
		m.room(tc.answer)
		review.review = func(q *ProjectQuestion) ProjectVerdict {
			if q.Chosen == "DOCS" {
				return tc.docs
			}
			return tc.garden
		}
		if r := set.Run(context.Background(), m.call("call-1", "DOCS", "The tap leaks")); r.Status == StatusOK {
			t.Fatalf("%q, the DOCS call: %s; want nothing filed", tc.answer, r.Output)
		}
		if tc.then != "" {
			m.room(tc.then)
		}
		review.review = yesToAll
		r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The tap leaks"))
		if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
			t.Errorf("%q, DOCS %s, the reading for GARDEN %s: %s, filed %d; want %d, and the key asked for where nothing is filed", tc.answer, tc.docs, tc.garden, r.Output, len(writer.issues), tc.filed)
		}
	}
}

// A reading with the other project chosen that gets no verdict leaves its
// error in the log, as the reading of the call's own project does, so an
// outage behind "the room said no" can be seen. The control: the DOCS reading
// itself fails, and its error is logged once too.
func TestAFailedReadingForTheOtherProjectIsLogged(t *testing.T) {
	const outage = "the model service is down"
	for _, failing := range []string{"GARDEN", "DOCS"} {
		var (
			mu     sync.Mutex
			fail   string
			logged []string
		)
		set := New(&Config{Writer: &actWriter{}, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} },
			Logf: func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				logged = append(logged, fmt.Sprintf(format, args...))
			},
			RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				mu.Lock()
				fails := q.Chosen == fail
				mu.Unlock()
				if fails {
					return "", errors.New(outage)
				}
				return promptJudge(q), nil
			}})
		m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
		m.room("Yes, garden.")
		mu.Lock()
		fail, logged = failing, nil
		mu.Unlock()
		r := set.Run(context.Background(), m.call("call-1", "DOCS", "The tap leaks"))
		mu.Lock()
		got := slices.Clone(logged)
		mu.Unlock()
		if r.Status == StatusOK || len(got) != 1 || !strings.Contains(got[0], outage) {
			t.Errorf("the %s reading fails: %s, logged %q; want nothing filed and the error logged once", failing, r.Output, got)
		}
	}
}

// A reading with the other project chosen that ends because the call was
// cancelled is no outage: nothing of it goes to the log.
func TestACancelledReadingForTheOtherProjectIsNotLogged(t *testing.T) {
	var (
		mu     sync.Mutex
		logged []string
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	set := New(&Config{Writer: &actWriter{}, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} },
		Logf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, fmt.Sprintf(format, args...))
		},
		RequestStands: standsToAll, NamesProject: func(readCtx context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			if q.Chosen == "GARDEN" && q.Title == "The tap leaks" && slices.ContainsFunc(q.Conversation, func(s Said) bool { return s.Words == "Yes, garden." }) {
				cancel()
				return "", readCtx.Err()
			}
			return promptJudge(q), nil
		}})
	m := askedGarden(t, set, "Wispr, the tap leaks. Please file an issue.", "The tap leaks")
	m.room("Yes, garden.")
	r := set.Run(ctx, m.call("call-1", "DOCS", "The tap leaks"))
	mu.Lock()
	got := slices.Clone(logged)
	mu.Unlock()
	if r.Status == StatusOK || len(got) != 0 {
		t.Errorf("the call is cancelled during the GARDEN reading: %s, logged %q; want nothing filed and nothing logged", r.Output, got)
	}
}

// A question about the project that the voice said before the lines the review
// reads adds no reading up to the room's first line after it: that line answers
// nothing. A question about GARDEN five exchanges ago that filed nothing, and
// then "Wispr, file an issue in garden." and "The lamp flickers.", file the
// lamp, as without the old question (the control). The review here says that
// the room asked for no issue until it names the lamp.
func TestAQuestionSaidBeforeWhatTheReviewReadsAddsNoReadings(t *testing.T) {
	judge := func(q *ProjectQuestion) ProjectVerdict {
		if slices.ContainsFunc(q.Conversation, func(s Said) bool { return s.Speaker == "room" && strings.Contains(s.Words, "lamp") }) {
			return idealJudge(q)
		}
		return ProjectUnasked
	}
	for _, old := range []bool{true, false} {
		writer, review := &actWriter{}, &switchable{review: idealJudge}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
		m := newMeeting()
		if old {
			m = askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
			m.room("Hmm.")
		}
		for range 4 {
			m.next()
			m.room("Wispr, what is next?")
			m.wispr("The demo.")
		}
		m.next()
		m.room("Wispr, file an issue in garden.")
		m.room("The lamp flickers.")
		review.review = judge
		if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The lamp flickers")); r.Status != StatusOK || len(writer.issues) != 1 {
			t.Errorf("an old question %v: %s, filed %d; want the lamp filed", old, r.Output, len(writer.issues))
		}
	}
}

// A question sent before the lines the review reads, but said by the voice in
// them, late, adds the readings before the room's later words: "Yes." and then
// a doubt, and a call for another issue in the project in the next exchange,
// file nothing and have the room say the key, also when the voice said the
// question without the key. The control: without the doubt, the unit's
// question word for word files the issue. The voice's own words for the
// question, "Should I put it there?", are the question only for the gate's
// title, so without the doubt the lamp files nothing either, and the room is
// asked for the key.
func TestAQuestionSaidLateInWhatTheReviewReadsAddsTheReadings(t *testing.T) {
	const doubt = "Hang on, are we sure?"
	// A review that takes "Should I put it there?" for the question.
	judge := func(q *ProjectQuestion) ProjectVerdict {
		said := *q
		said.Conversation = slices.Clone(q.Conversation)
		for i := range said.Conversation {
			if said.Conversation[i].Words == paraphrase {
				said.Conversation[i].Words = "Do you mean the " + q.Chosen + " project?"
			}
		}
		return doubtJudge(doubt)(&said)
	}
	for _, tc := range []struct {
		question string // as the voice says it
		doubt    bool
		filed    int
	}{
		{"Do you mean the GARDEN project?", true, 0},
		{paraphrase, true, 0},
		{"Do you mean the GARDEN project?", false, 1},
		{paraphrase, false, 0},
	} {
		writer, review := &actWriter{}, &switchable{review: func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
		m := newMeeting()
		m.room("Wispr, the gate sticks and the lamp flickers. Please file them.")
		if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
			t.Fatalf("the first call: %s; want the question about GARDEN", r.Output)
		}
		m.next()
		m.room("Wispr, are you there?")
		m.wispr(tc.question)
		m.room("Yes.")
		if tc.doubt {
			m.room(doubt)
		}
		m.next()
		m.room("Wispr, file the lamp too.")
		review.review = judge
		r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The lamp flickers"))
		if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
			t.Errorf("%q, a doubt %v: %s, filed %d; want %d, and the key asked for where nothing is filed", tc.question, tc.doubt, r.Output, len(writer.issues), tc.filed)
		}
	}
}

// A question that the voice said before the lines the review reads, and said
// again with its key in them, adds the readings before the room's later words
// from where it said it again: GARDEN's question said in exchange 1 with no
// answer, said again by the voice alone in exchange 2, where the room says
// "Yes." and "Hang on, are we sure?", and then "Wispr, file the lamp too." and
// a call for the lamp in GARDEN in exchange 3 file nothing and have the room
// say the key. The control: without the doubt, the lamp files.
func TestAQuestionSaidAgainInWhatTheReviewReadsAddsTheReadings(t *testing.T) {
	const doubt = "Hang on, are we sure?"
	for _, tc := range []struct {
		doubt bool
		filed int
	}{{true, 0}, {false, 1}} {
		writer, review := &actWriter{}, &switchable{review: func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
		m := newMeeting()
		m.room("Wispr, the gate sticks and the lamp flickers. Please file them.")
		first := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
		if !strings.Contains(first.Output, "Do you mean the GARDEN project?") {
			t.Fatalf("the first call: %s; want the question about GARDEN", first.Output)
		}
		m.wispr(spoken(first))
		m.next()
		m.room("Wispr, are you there?")
		m.wispr("Do you mean the GARDEN project?")
		m.room("Yes.")
		if tc.doubt {
			m.room(doubt)
		}
		m.next()
		m.room("Wispr, file the lamp too.")
		review.review = doubtJudge(doubt)
		r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The lamp flickers"))
		if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
			t.Errorf("a doubt %v: %s, filed %d; want %d, and the key asked for where nothing is filed", tc.doubt, r.Output, len(writer.issues), tc.filed)
		}
	}
}

// What it costs to look for the question's key first in the lines the review
// reads: words of the voice's that hold the project's key say an open question
// about the project again, also when they are about something else. GARDEN's
// question about the gate with the answer "Hmm.", "The garden issue is filed."
// from the voice two exchanges later, and then the request "Wispr, file an
// issue in garden." and "The lamp flickers." file nothing, since the review
// reads the first line of the request as no request yet: the room has to say
// the key, and "Garden." then files the lamp once. The lamp files at once when
// the voice's words hold no key ("The demo."), and when a filing took the
// room's answer to the question, which is then done.
func TestTheVoicesWordsWithTheKeySayAnOpenQuestionAgain(t *testing.T) {
	// A review that reads no request for the lamp until the room names it.
	judge := func(q *ProjectQuestion) ProjectVerdict {
		if slices.ContainsFunc(q.Conversation, func(s Said) bool { return s.Speaker == "room" && strings.Contains(s.Words, "lamp") }) {
			return idealJudge(q)
		}
		return ProjectUnasked
	}
	for _, tc := range []struct {
		name, answer, said string
		filed              int // by the request
	}{
		{"an open question, and the key in passing", "Hmm.", "The garden issue is filed.", 0},
		{"an open question, and no key", "Hmm.", "The demo.", 1},
		{"a question whose answer a filing took", "Yes.", "The garden issue is filed.", 1},
	} {
		writer, review := &actWriter{}, &switchable{review: idealJudge}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
		m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
		m.room(tc.answer)
		if tc.answer == "Yes." {
			gate := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
			if gate.Status != StatusOK {
				t.Fatalf("%s, the gate: %s; want it filed", tc.name, gate.Output)
			}
			m.wispr(spoken(gate))
		}
		m.next()
		m.next()
		m.room("Wispr, what is next?")
		m.wispr(tc.said)
		m.next()
		m.room("Wispr, file an issue in garden.")
		m.room("The lamp flickers.")
		review.review = judge
		before := len(writer.issues)
		r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The lamp flickers"))
		if filed := len(writer.issues) - before; filed != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
			t.Fatalf("%s: %s, filed %d; want %d, and the key asked for where nothing is filed", tc.name, r.Output, filed, tc.filed)
		}
		if tc.filed == 1 {
			continue
		}
		m.wispr(spoken(r))
		m.room("Garden.")
		if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The lamp flickers")); r.Status != StatusOK || len(writer.issues) != before+1 {
			t.Fatalf("%s, the key: %s, filed %d; want one issue", tc.name, r.Output, len(writer.issues)-before)
		}
	}
}

// A question sent and said one exchange before the lines the review reads adds
// no readings either: GARDEN's question about the gate with the answer "Hmm.",
// "Wispr, what is next?" and "The demo." in the next exchange, and then "Wispr,
// file an issue in garden." and "The lamp flickers." file the lamp. The review
// here reads no request for the lamp until the room names it.
func TestAQuestionOneExchangeBeforeWhatTheReviewReadsAddsNoReadings(t *testing.T) {
	writer, review := &actWriter{}, &switchable{review: idealJudge}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
	m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
	m.room("Hmm.")
	m.next()
	m.room("Wispr, what is next?")
	m.wispr("The demo.")
	m.next()
	m.room("Wispr, file an issue in garden.")
	m.room("The lamp flickers.")
	review.review = func(q *ProjectQuestion) ProjectVerdict {
		if slices.ContainsFunc(q.Conversation, func(s Said) bool { return s.Speaker == "room" && strings.Contains(s.Words, "lamp") }) {
			return idealJudge(q)
		}
		return ProjectUnasked
	}
	if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The lamp flickers")); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("%s, filed %d; want the lamp filed", r.Output, len(writer.issues))
	}
}

// When the room's first words after the question are a doubt and its yes comes
// after, the reading up to that first line is no yes: "Hang on, are we sure?",
// "Yes." and "Thanks." file nothing and have the room say the key, which then
// files. The control: "Yes.", "Sure." and "Thanks." file once.
func TestADoubtAsTheFirstAnswerNeedsTheKeyDespiteALaterYes(t *testing.T) {
	const doubt = "Hang on, are we sure?"
	for _, tc := range []struct {
		room  []string
		filed int
	}{
		{[]string{doubt, "Yes.", "Thanks."}, 0},
		{[]string{"Yes.", "Sure.", "Thanks."}, 1},
	} {
		t.Run(strings.Join(tc.room, " "), func(t *testing.T) {
			writer, review := &actWriter{}, &switchable{review: doubtJudge(doubt)}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
			m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
			for _, words := range tc.room {
				m.room(words)
			}
			r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
			if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("%s, filed %d; want %d, and the key asked for where nothing is filed", r.Output, len(writer.issues), tc.filed)
			}
			if tc.filed == 1 {
				return
			}
			m.wispr(spoken(r))
			m.room("Garden.")
			if r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); r.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the key after the doubt: %s, filed %d; want one issue", r.Output, len(writer.issues))
			}
		})
	}
}

// A doubt that the review finds right before the write ends the question about
// the project, also when a reading up to an earlier line of the room's has the
// room say the key anyway: a later no to the issue in DOCS answers no question
// about GARDEN, and the key said after the doubt files there. The review here
// says no to everything in the DOCS call, its reading with GARDEN chosen among
// them.
func TestADoubtBeforeTheWriteEndsTheQuestion(t *testing.T) {
	const doubt = "Hmm, are we sure?"
	for _, tc := range []struct {
		name    string
		during  []string // what the room says while the review reads its yes
		atWrite func(*ProjectQuestion) ProjectVerdict
	}{
		{"unsure of the room's last words", []string{doubt}, doubtJudge(doubt)},
		{"unsure of each reading", []string{"Hmm.", doubt}, func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, review := &actWriter{}, &switchable{review: idealJudge}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
			m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
			m.room("Yes.")
			var mu sync.Mutex
			first := true
			review.review = func(q *ProjectQuestion) ProjectVerdict {
				mu.Lock()
				during := first
				first = false
				mu.Unlock()
				if during {
					for _, words := range tc.during {
						m.room(words)
					}
					return ProjectNamed
				}
				return tc.atWrite(q)
			}
			r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
			if len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("a doubt during the review: %s, filed %d; want nothing and the key asked for", r.Output, len(writer.issues))
			}
			m.wispr(spoken(r))
			m.room("Garden, then.")
			review.review = func(*ProjectQuestion) ProjectVerdict { return ProjectNotNamed }
			set.Run(context.Background(), m.call("call-2", "DOCS", "The gate sticks"))
			review.review = yesToAll
			if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The gate sticks")); r.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the key after the doubt, and a no to DOCS: %s, filed %d; want one issue", r.Output, len(writer.issues))
			}
		})
	}
}

// A question that the voice has not said yet has no answer: a no to the issue
// in DOCS while the voice still has the question about GARDEN to say is not
// kept for GARDEN, and the room's yes after the question files there. The
// control: with the question said before the no, the no is kept for GARDEN.
func TestANoBeforeTheQuestionIsSaidIsNoAnswerToIt(t *testing.T) {
	for _, tc := range []struct {
		saidFirst bool
		filed     int
	}{{false, 1}, {true, 0}} {
		saidFirst := tc.saidFirst
		writer, review := &actWriter{}, &switchable{review: idealJudge}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: review.names})
		m := newMeeting()
		m.room("Wispr, the tap leaks. Please file an issue.")
		q := set.Run(context.Background(), m.call("call-1", "GARDEN", "The tap leaks"))
		if !strings.Contains(q.Output, "Do you mean the GARDEN project?") {
			t.Fatalf("the first call: %s; want the question about GARDEN", q.Output)
		}
		if saidFirst {
			m.wispr(spoken(q))
		}
		m.room("Not in docs.")
		review.review = func(*ProjectQuestion) ProjectVerdict { return ProjectNotNamed }
		set.Run(context.Background(), m.call("call-2", "DOCS", "The tap leaks"))
		review.review = idealJudge
		if !saidFirst {
			m.wispr(spoken(q))
		}
		m.room("Yes.")
		r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The tap leaks"))
		if len(writer.issues) != tc.filed || tc.filed == 0 && !byKeyAlone(r.Output, "GARDEN") {
			t.Errorf("the question said before the no %v: %s, filed %d; want %d, and the key asked for where nothing is filed", saidFirst, r.Output, len(writer.issues), tc.filed)
		}
	}
}
