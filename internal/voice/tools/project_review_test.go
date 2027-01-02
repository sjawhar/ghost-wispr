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
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// roomNamedIt is the review of a filing whose project the room named, for the
// tests of what a filing does.
func roomNamedIt(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
	return ProjectNamed, nil
}

// waitsForGarden reports whether out has another issue wait for the answer about
// GARDEN, and sends no question itself: the voice is told that this call adds
// none, and to call again once the room has answered.
func waitsForGarden(out string) bool {
	return strings.Contains(out, "at a time, and first about GARDEN. This call adds no question. When they have answered, call file_issue again for the GARDEN issue") && !strings.Contains(out, "Do you mean")
}

// byKeyAlone reports whether out has the room say key, in the review's refused
// text or in the unit's sentence, and sends no question.
func byKeyAlone(out, key string) bool {
	return (strings.Contains(out, "saying the project's key, "+key+",") || sentenceTold(out, key)) && !strings.Contains(out, "Do you mean")
}

// sentenceTold reports whether out, a result's output, has the voice say the
// unit's sentence about key as it is written.
func sentenceTold(out, key string) bool {
	return strings.Contains(out, `Tell the room exactly this: \"`+KeySentence(key)+`\"`)
}

// toldIn reports whether out holds want. A want that has the room say a key,
// "saying the project's key, KEY", holds in either text that does (byKeyAlone).
func toldIn(out, want string) bool {
	if key, ok := strings.CutPrefix(want, "saying the project's key, "); ok {
		return byKeyAlone(out, strings.TrimSuffix(key, ","))
	}
	return strings.Contains(out, want)
}

// always is a review that gives every filing the same verdict.
func always(v ProjectVerdict) func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
	return func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return v, nil }
}

// reviewedCall runs one file_issue call on a unit whose reviewer is review
// (nil: none), with what the room said, and returns what came of it.
func reviewedCall(t *testing.T, review func(context.Context, *ProjectQuestion) (ProjectVerdict, error), heard, args string) (Result, *actWriter, *actStore) {
	t.Helper()
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{Writer: writer, Store: store, RequestStands: standsToAll, NamesProject: review, Logf: t.Logf, ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }})
	result := set.Run(context.Background(), Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(args), SessionID: "meeting-1", Exchange: 1,
		At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Heard: heard})
	return result, writer, store
}

// toldTo is what call n was told in told, as playOrder gives it.
func toldTo(told []string, n int) string {
	for _, line := range told {
		if strings.HasPrefix(line, strconv.Itoa(n)+" ") {
			return line
		}
	}
	return ""
}

// byLastAnswer is a review that reads the conversation as the voice's last
// question and the room's words after it (lastAnswer): a yes files when the
// answer ends with "Yes." to the question about the project chosen, or when the
// answer has the key in any form, a longer word included.
func byLastAnswer(q *ProjectQuestion) ProjectVerdict {
	asked, answer, _ := lastAnswer(q)
	if asked == q.Chosen && strings.HasSuffix(answer, "Yes.") || strings.Contains(strings.ToUpper(answer), q.Chosen) {
		return ProjectNamed
	}
	return ProjectUnsure
}

// A project the voice chose is filed in only when the review says that the room
// named it. On a no the voice is sent to ask which project, and on a refusal it
// is told that only the key files there; when the review is unsure, to ask
// whether the room means this one, by its key. A unit with no review set, or
// whose review gives none of the verdicts, files nothing. For the latter the
// voice is told that the check gave no verdict: the model did answer. The first
// case is the control: a review that says yes files the same guess.
func TestFileIssueFilesOnlyWhereTheReviewSaysTheRoomNamedTheProject(t *testing.T) {
	const heard, guess = "Wispr, the garden gate sticks. Please file an issue.", `{"project":"garden","title":"The gate sticks"}`
	for _, tc := range []struct {
		name   string
		review func(context.Context, *ProjectQuestion) (ProjectVerdict, error)
		status Status
		filed  int
		told   string
	}{
		{"control: yes", roomNamedIt, StatusOK, 1, ""},
		{"no", always(ProjectNotNamed), StatusRefused, 0, "which project"},
		{"refused", always(ProjectRefused), StatusRefused, 0, "only saying the project's key, GARDEN, files the issue there"},
		{"unsure", always(ProjectUnsure), StatusRefused, 0, "Do you mean the GARDEN project?"},
		{"no verdict", always(""), StatusError, 0, "the check whether the room named this project gave no verdict"},
		{"no review is set", nil, StatusError, 0, "nothing was filed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, writer, store := reviewedCall(t, tc.review, heard, guess)
			if result.Status != tc.status || len(writer.issues) != tc.filed {
				t.Fatalf("result %+v, writes %+v; want status %s and %d issues", result, writer.issues, tc.status, tc.filed)
			}
			if len(store.rows) != 1 || store.rows[0].Status != string(tc.status) {
				t.Fatalf("record %+v; want one row with status %s", store.rows, tc.status)
			}
			if !strings.Contains(result.Output, tc.told) {
				t.Fatalf("the voice is told %s; want %q in it", result.Output, tc.told)
			}
		})
	}
}

// After an unsure review the issue is filed once, on the room's yes, and on
// nothing else. The review reads the request, the voice's question and what the
// room said after it, in order. The yes is spent once its issue is filed: a call
// for another issue in the project gets a question of its own.
func TestAnUnsureProjectIsFiledOnceAndOnlyOnTheRoomsYes(t *testing.T) {
	const request, question = "Wispr, the garden gate sticks. Please file an issue.", "Do you mean the GARDEN project?"
	for _, tc := range []struct {
		name   string
		answer func(m *meeting)
		filed  int
	}{
		{"yes", func(m *meeting) { m.room("Yes.") }, 1},
		{"yes, and the recorder rewrote the request", func(m *meeting) {
			m.rewrite(1, "Wispr, the Garden gate sticks, please file an issue.")
			m.room("Yes.")
		}, 1},
		{"yes, in the next exchange", func(m *meeting) { m.next(); m.room("Wispr, yes.") }, 1},
		{"no", func(m *meeting) { m.room("No.") }, 0},
		{"another topic", func(m *meeting) { m.room("So, who books the room?") }, 0},
		{"the room has not answered", func(*meeting) {}, 0},
		{"a yes two exchanges later answers something else", func(m *meeting) { m.next(); m.next(); m.room("Wispr, yes.") }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []*ProjectQuestion
			writer, m := &actWriter{}, newMeeting()
			var mu sync.Mutex // a call's readings are reviewed side by side
			set := New(&Config{Writer: writer, Store: &actStore{}, RequestStands: standsToAll, NamesProject: func(ctx context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				mu.Lock()
				asked = append(asked, q)
				mu.Unlock()
				return idealReview(ctx, q)
			}})
			m.room(request)
			first := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
			if first.Status != StatusRefused || !strings.Contains(first.Output, question) || len(writer.issues) != 0 {
				t.Fatalf("the first call: %+v, writes %+v; want the question %q and no write", first, writer.issues, question)
			}
			m.wispr(spoken(first))
			tc.answer(m)
			second := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks"))
			if len(writer.issues) != tc.filed || (second.Status == StatusOK) != (tc.filed == 1) {
				t.Fatalf("the second call: %+v, writes %+v; want %d issues", second, writer.issues, tc.filed)
			}
			var want []Said
			for _, l := range m.talk(1).Lines {
				want = append(want, Said{l.Exchange, []string{"room", "assistant"}[l.Speaker], l.Words})
			}
			if len(asked) != 2 || !slices.Equal(asked[1].Conversation, want) {
				t.Fatalf("the reviewer was asked %+v; want, the second time, the conversation %+v", asked, want)
			}
			if tc.filed == 0 {
				return
			}
			m.wispr(spoken(second))
			if again := set.Run(context.Background(), m.call("call-3", "GARDEN", "The gate sticks")); again.Status != StatusRefused || !strings.Contains(again.Output, "TEST-9") || len(asked) != 2 {
				t.Fatalf("the same call again: %+v, after %d reviews; want the issue that is filed, and no review", again, len(asked))
			}
			other := set.Run(context.Background(), m.call("call-4", "GARDEN", "The lamp is out"))
			if other.Status != StatusRefused || len(writer.issues) != 1 || !strings.Contains(other.Output, question) {
				t.Fatalf("a call for another issue: %+v, writes %+v; want no second issue on the same yes, and the question", other, writer.issues)
			}
		})
	}
}

// GPT-Live's backend can call twice at once. Two calls that are both reviewed
// on the room's one yes file one issue.
func TestTwoCallsAtOnceOnOneYesFileOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		both, writer, m := make(chan struct{}), &actWriter{}, newMeeting()
		set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			if _, answer, _ := lastAnswer(q); answer == "" {
				return ProjectUnsure, nil
			}
			<-both
			return ProjectNamed, nil
		}})
		m.room("Wispr, the garden gate sticks. Please file an issue.")
		first := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
		if first.Status != StatusRefused {
			t.Fatalf("the first call: %+v; want the question", first)
		}
		m.wispr(spoken(first))
		m.room("Yes.")
		results := make(chan Result, 2)
		for _, id := range []string{"call-2", "call-3"} {
			c := m.call(id, "GARDEN", "The gate sticks")
			go func() { results <- set.Run(context.Background(), c) }()
		}
		synctest.Wait() // both are in their reviews
		close(both)
		got := []Status{(<-results).Status, (<-results).Status}
		slices.Sort(got)
		if len(writer.issues) != 1 || !slices.Equal(got, []Status{StatusOK, StatusRefused}) {
			t.Fatalf("two calls on one yes: statuses %q, writes %+v; want one issue and one refusal", got, writer.issues)
		}
	})
}

// A yes still files its issue when a call for another project's issue ends
// while the yes is in its review. That call gets its own question: the review
// sees which question a yes follows.
func TestAYesHoldsWhenAnotherCallAsksMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		review, writer, m := make(chan struct{}), &actWriter{}, newMeeting()
		set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: func(ctx context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			if _, answer, _ := lastAnswer(q); q.Chosen == "GARDEN" && answer == "Yes." {
				<-review
			}
			return idealReview(ctx, q)
		}})
		m.room("Wispr, the gate sticks and the tap drips. Please file two issues.")
		if first := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")); first.Status != StatusRefused {
			t.Fatalf("the first call: %+v; want the question", first)
		} else {
			m.wispr(spoken(first))
		}
		if out := set.Run(context.Background(), m.call("call-2", "KITCHEN", "The tap drips")).Output; !waitsForGarden(out) {
			t.Fatalf("KITCHEN before the answer: %s; want it to wait for GARDEN", out)
		}
		m.room("Yes.")
		yes := make(chan Result, 1)
		garden := m.call("call-3", "GARDEN", "The gate sticks")
		go func() { yes <- set.Run(context.Background(), garden) }()
		synctest.Wait() // the yes is in its review
		other := set.Run(context.Background(), m.call("call-4", "KITCHEN", "The tap drips"))
		if !strings.Contains(other.Output, "Do you mean the KITCHEN project?") {
			t.Fatalf("the other issue: %+v; want its question", other)
		}
		m.wispr(spoken(other))
		close(review)
		if got := <-yes; got.Status != StatusOK || len(writer.issues) != 1 || writer.issues[0].Project != "GARDEN" {
			t.Fatalf("the yes: %+v, writes %+v; want the GARDEN issue filed", got, writer.issues)
		}
	})
}

// One request can ask for two issues whose projects are both unclear. The room
// is asked about one at a time, so its yes has one meaning.
func TestTheRoomIsAskedAboutOneProjectAtATime(t *testing.T) {
	rig := orderRig{request: "Wispr, the garden gate sticks and the kitchen tap drips. Please file two issues."}
	// The room says yes, and the voice calls for the other issue first.
	filed, told := rig.play(t, "GARDEN/The gate sticks|KITCHEN/The tap drips|Yes.|KITCHEN/The tap drips|GARDEN/The gate sticks|KITCHEN/The tap drips")
	if !strings.Contains(toldTo(told, 1), "Do you mean the GARDEN project?") || !waitsForGarden(toldTo(told, 2)) {
		t.Errorf("before the answer: %q; want the question about GARDEN, and KITCHEN waiting for it", told[:2])
	}
	if out := toldTo(told, 3); strings.Contains(out, `"key"`) {
		t.Errorf("a yes to GARDEN on the KITCHEN call: %s; want nothing filed", out)
	}
	if out := toldTo(told, 5); !strings.Contains(out, "Do you mean the KITCHEN project?") {
		t.Errorf("the KITCHEN call after GARDEN was filed: %s; want its question", out)
	}
	if !slices.Equal(filed, []string{"GARDEN/The gate sticks"}) {
		t.Errorf("filed %q; want the GARDEN issue alone\n%s", filed, strings.Join(told, "\n"))
	}
}

// Of two unclear calls made at once, the one whose review ends last does not
// replace the question of the other, also when the room spoke in between: the
// voice has been told to ask the first, and the room has not heard it yet.
func TestACallMadeBeforeTheQuestionDoesNotReplaceIt(t *testing.T) {
	rig := orderRig{judge: func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }}
	_, told := rig.play(t, "hold KITCHEN/The tap drips|quiet GARDEN/The gate sticks|Thanks.|end 1|say 2")
	if out := toldTo(told, 2); !strings.Contains(out, "Do you mean the GARDEN project?") {
		t.Errorf("the GARDEN call: %s; want its question", out)
	}
	if out := toldTo(told, 1); !waitsForGarden(out) {
		t.Errorf("the KITCHEN call: %s; want it to wait for GARDEN, with no question", out)
	}
}

// Two unclear issues whose calls come one after the other: a late word of the
// request, before the voice said the first question, is no answer to it, so the
// second call waits for it too. The second issue gets its own question once the
// first was filed, or once the room has answered the first question.
func TestALateWordBetweenTwoCallsDoesNotReplaceTheQuestion(t *testing.T) {
	rig := orderRig{request: "Wispr, the garden gate sticks and the kitchen tap drips. Please file two issues."}
	const waiting = "quiet GARDEN/The gate sticks|Thanks.|KITCHEN/The tap drips|KITCHEN/The tap drips|say 1"
	for _, tc := range []struct {
		order string
		filed []string
	}{
		{waiting + "|Yes.|GARDEN/The gate sticks|KITCHEN/The tap drips", []string{"GARDEN/The gate sticks"}},
		{waiting + "|No, leave the gate.|KITCHEN/The tap drips|Kitchen.|KITCHEN/The tap drips", []string{"KITCHEN/The tap drips"}},
	} {
		filed, told := rig.play(t, tc.order)
		for _, n := range []int{2, 3} {
			if out := toldTo(told, n); !waitsForGarden(out) {
				t.Errorf("%s: call %d: %s; want it to wait for GARDEN, with no question", tc.order, n, out)
			}
		}
		if out := toldTo(told, 5); !strings.Contains(out, "Do you mean the KITCHEN project?") && !strings.Contains(toldTo(told, 4), "Do you mean the KITCHEN project?") {
			t.Errorf("%s: KITCHEN after the answer about GARDEN: %q; want its question", tc.order, told)
		}
		if !slices.Equal(filed, tc.filed) {
			t.Errorf("%s: filed %q; want %q", tc.order, filed, tc.filed)
		}
	}
}

// A longer word that starts with the key can be the name of something else.
// When the room said the key in no other way, the voice asks, whatever the
// review says; a yes then files once. The names are of things that no project
// here is called after.
func TestALongerWordThanTheKeyIsAskedAbout(t *testing.T) {
	for _, tc := range []struct {
		name, project, room string
		asks                bool
	}{
		{"a name that starts with the key", "SMOKE", "Wispr, put a ticket in the Smokehouse project, the sensor is off.", true},
		{"a second such name", "SMOKE", "Wispr, put a ticket in the Smokeping project, the graphs are empty.", true},
		{"a third", "LAMP", "Wispr, open it in the Lampshade project, the rule skips the weekend.", true},
		{"a name with a hyphen", "MESH", "Wispr, add it to the mesh-ng project, the join is slow.", true},
		{"a hyphen the recorder writes otherwise", "MESH", "Wispr, add it to the mesh\u2011ng project, the join is slow.", true},
		{"another form of the key", "GARDEN", "Wispr, put a ticket in the gardening project, a gate sticks.", true},
		{"an issue's key", "GARDEN", "Wispr, file one like the GARDEN-12 issue, a gate sticks.", true},
		{"the key", "SMOKE", "Wispr, put a ticket in the SMOKE project, the sensor is off.", false},
		{"the key inside a longer sentence", "SMOKE", "Wispr, so the sensor in the Smokehouse is off again, and um, could you put that in smoke, please, when you have a moment?", false},
		{"the key before a mark", "SMOKE", "Wispr, file under Smoke: the sensor is off.", false},
		{"the key's own", "SMOKE", "Wispr, put it in Smoke's project, the sensor is off.", false},
		{"the key said another way", "LAMP", "Wispr, put it in lighting, the rule skips the weekend.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, m := &actWriter{}, newMeeting()
			set := New(&Config{Writer: writer, Store: &actStore{}, RequestStands: standsToAll, NamesProject: roomNamedIt})
			m.room(tc.room)
			first := set.Run(context.Background(), m.call("call-1", tc.project, "It is broken"))
			if asks := strings.Contains(first.Output, "Do you mean the "+tc.project+" project?"); asks != tc.asks || (len(writer.issues) == 0) != tc.asks {
				t.Fatalf("%q: %+v, writes %+v; want a question %v", tc.room, first, writer.issues, tc.asks)
			}
			if !tc.asks {
				return
			}
			m.wispr(spoken(first))
			// The review can take the same name in the answer for a yes too.
			m.room("No, I mean " + strings.Fields(tc.room[strings.Index(tc.room, " the ")+5:])[0] + ".")
			again := set.Run(context.Background(), m.call("call-2", tc.project, "It is broken"))
			if again.Status != StatusRefused || len(writer.issues) != 0 {
				t.Fatalf("the same name in the answer: %+v, writes %+v; want nothing filed", again, writer.issues)
			}
			m.wispr(spoken(again))
			m.room("Yes.")
			if r := set.Run(context.Background(), m.call("call-3", tc.project, "It is broken")); r.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the yes: %+v, writes %+v; want one issue", r, writer.issues)
			}
		})
	}
}

// A yes of the review files nothing when the room said the key only as the start
// of a longer word: "website" is not the WEB project, so the voice asks whether
// the room means it. The control: "web" files once.
func TestAYesForAWordThatStartsWithTheKeyFilesNothing(t *testing.T) {
	for _, tc := range []struct {
		said  string
		filed int
	}{
		{"website", 0},
		{"web", 1},
	} {
		writer, m := &actWriter{}, newMeeting()
		set := New(&Config{Writer: writer, Store: &actStore{}, ProjectKeys: func() []string { return []string{"WEB", "DOCS"} }, RequestStands: standsToAll, NamesProject: roomNamedIt})
		m.room("Wispr, the login page is slow. File it in " + tc.said + ".")
		r := set.Run(context.Background(), m.call("call-1", "WEB", "The login page is slow"))
		if len(writer.issues) != tc.filed || tc.filed == 0 && !strings.Contains(r.Output, "Do you mean the WEB project?") {
			t.Errorf("%q: %s, filed %d; want %d, and the question where nothing is filed", tc.said, r.Output, len(writer.issues), tc.filed)
		}
	}
}

// A longer form of a key files when the room said the key too: "The garden gate
// sticks. Gardens." is for GARDEN. It files neither project when that form is, or
// starts, another project's key, or the other way round: the room can mean
// either. A correction after a no is no surer.
func TestALongerFormThatCanBeAnotherKeyFilesNeither(t *testing.T) {
	const said = "The garden gate sticks. Gardens."
	for name, tc := range map[string]struct {
		keys, calls []string // the projects that there are, and those that a call names
		said        string
		files       bool
	}{
		"no other key":                      {[]string{"GARDEN", "DOCS"}, []string{"GARDEN"}, said, true},
		"the form is another key":           {[]string{"GARDEN", "GARDENS"}, []string{"GARDEN", "GARDENS"}, said, false},
		"the form starts another key":       {[]string{"GARDEN", "GARDENSHED"}, []string{"GARDEN", "GARDENSHED"}, said, false},
		"another key that the form is not":  {[]string{"GARDEN", "GARDENING"}, []string{"GARDEN"}, said, true},
		"a correction to the other key":     {[]string{"GARDEN", "GARDENS"}, []string{"GARDENS"}, "In garden. Hmm, no, gardens.", false},
		"the key that was corrected":        {[]string{"GARDEN", "GARDENS"}, []string{"GARDEN"}, "In garden. Hmm, no, gardens.", false},
		"a word that starts the longer key": {[]string{"KIT", "KITCHEN"}, []string{"KIT"}, "The kit is broken. Kitchens.", false},
		"a word after the longer key":       {[]string{"KIT", "KITCHEN"}, []string{"KIT"}, "The kit is broken. Kitchenware.", false},
		"the longer key itself":             {[]string{"KIT", "KITCHEN"}, []string{"KIT"}, "The kit is broken. File an issue in kitchen.", false},
	} {
		for _, answers := range []bool{false, true} {
			for _, project := range tc.calls {
				t.Run(fmt.Sprintf("%s, %s, an answer %v", name, project, answers), func(t *testing.T) {
					writer, m, unsure := &actWriter{}, newMeeting(), answers
					var mu sync.Mutex // a call's readings are reviewed side by side
					set := New(&Config{Writer: writer, Store: &actStore{}, ProjectKeys: func() []string { return tc.keys }, RequestStands: standsToAll, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
						mu.Lock()
						defer mu.Unlock()
						if unsure {
							unsure = false
							return ProjectUnsure, nil
						}
						return ProjectNamed, nil
					}})
					m.room("Wispr, please file it.")
					if answers {
						m.wispr(spoken(set.Run(context.Background(), m.call("call-1", project, "The gate sticks"))))
					}
					m.room(tc.said)
					r := set.Run(context.Background(), m.call("call-2", project, "The gate sticks"))
					if filed := len(writer.issues) == 1; filed != tc.files {
						t.Errorf("filed %v; want %v: %+v", filed, tc.files, r)
					}
				})
			}
		}
	}
}

// The doubt reads the room's words since the last question about this issue
// that the room answered, also when that question was about another project:
// a form of either key said before it does not doubt the key in the answer.
// The control: after a question about another issue, the same words doubt it.
func TestTheDoubtReadsFromTheLastQuestionAboutTheIssue(t *testing.T) {
	rig := orderRig{keys: []string{"GARDEN", "KIT", "KITCHEN"}}
	for _, tc := range []struct {
		order string
		filed []string
	}{
		{"The tap drips by the kitchens.|GARDEN/tap|No, kit.|KIT/tap", []string{"KIT/tap"}},
		{"The tap drips by the kitchens.|GARDEN/lamp|No, kit.|KIT/tap", nil},
	} {
		if filed, told := rig.play(t, tc.order); !slices.Equal(filed, tc.filed) {
			t.Errorf("%s\nfiled %q; want %q\n%s", tc.order, filed, tc.filed, strings.Join(told, "\n"))
		}
	}
}

// The question about one project does not come a third time, whatever keeps the
// answers unclear. The voice then has the room say the project's key. A plain
// yes files nothing then, and the key files once.
func TestTheRoomIsAskedAboutAProjectAtMostTwice(t *testing.T) {
	const request = "Wispr, put it in the gardening project: a gate sticks."
	unsure := func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		last := q.Conversation[len(q.Conversation)-1]
		if last.Speaker == "room" && (strings.HasSuffix(last.Words, "Garden.") || strings.HasSuffix(last.Words, "Yes.")) {
			return ProjectNamed, nil
		}
		return ProjectUnsure, nil
	}
	for _, tc := range []struct {
		name, answer, last string
		review             func(context.Context, *ProjectQuestion) (ProjectVerdict, error)
	}{
		{"a yes with a longer word, then the key", "Yes, gardening.", "Garden.", roomNamedIt},
		{"a yes with a longer word, then a plain one, and the key", "Yes, gardening.", "Yes. Garden.", roomNamedIt},
		{"a doubt, then the key", "Hmm, well.", "Garden.", unsure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, m, calls := &actWriter{}, newMeeting(), 0
			set := New(&Config{Writer: writer, Store: &actStore{}, RequestStands: standsToAll, NamesProject: tc.review})
			m.room(request)
			call := func() string {
				calls++
				r := set.Run(context.Background(), m.call("call-"+strconv.Itoa(calls), "GARDEN", "A gate sticks"))
				m.wispr(spoken(r))
				return r.Output
			}
			const question = "Do you mean the GARDEN project?"
			for asked := 1; asked <= 2; asked++ {
				// A second call with no answer in between is not one more question to the room.
				for range 2 {
					if out := call(); !strings.Contains(out, question) {
						t.Fatalf("after %d questions: %s; want the question", asked-1, out)
					}
				}
				m.room(tc.answer)
			}
			for _, more := range []string{"", tc.answer, "Yes."} {
				if more != "" {
					m.room(more)
				}
				if out := call(); strings.Contains(out, question) || !byKeyAlone(out, "GARDEN") || len(writer.issues) != 0 {
					t.Fatalf("after two answers and %q: %s, writes %+v; want no question, the key and nothing filed", more, out, writer.issues)
				}
			}
			m.room(tc.last)
			if out := call(); len(writer.issues) != 1 {
				t.Errorf("after %q: %s, writes %+v; want one issue", tc.last, out, writer.issues)
			}
		})
	}
}

// The question's limit holds in a later exchange, and for another issue in the
// project: after the room was asked twice about GARDEN for the gate and it is
// still not clear, a call for the tap in GARDEN two exchanges later gets no
// question, and the voice has the room say the key. A bare yes then files
// nothing, also with a review that says yes to everything; the key files once.
func TestTheQuestionsLimitHoldsInALaterExchangeForAnotherIssue(t *testing.T) {
	const question = "Do you mean the GARDEN project?"
	writer, review := &actWriter{}, &switchable{review: func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, NamesProject: review.names, RequestStands: standsToAll})
	m, calls := newMeeting(), 0
	call := func(title string) Result {
		calls++
		r := set.Run(context.Background(), m.call("call-"+strconv.Itoa(calls), "GARDEN", title))
		if said := spoken(r); said != "" {
			m.wispr(said)
		}
		return r
	}
	m.room("Wispr, the gate and the tap by the garden need work. Please file them.")
	for range 2 {
		if r := call("The gate squeaks"); !strings.Contains(r.Output, question) {
			t.Fatalf("call %d for the gate: %s; want the question", calls, r.Output)
		}
		m.room("Hmm, which one was that?")
	}
	if r := call("The gate squeaks"); !byKeyAlone(r.Output, "GARDEN") || !strings.Contains(r.Output, "still not clear") {
		t.Fatalf("the third call for the gate: %s; want the question's limit, and the key", r.Output)
	}
	// Two exchanges later, the tap's review reads none of the gate's lines.
	m.next()
	m.next()
	m.room("Wispr, and the tap drips.")
	if r := call("The tap drips"); !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("the tap in GARDEN two exchanges later: %s; want no question, and the key", r.Output)
	}
	review.mu.Lock()
	review.review = yesToAll
	review.mu.Unlock()
	m.room("Yes.")
	if r := call("The tap drips"); len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("a bare yes after that: %s, filed %d; want nothing filed, and the key", r.Output, len(writer.issues))
	}
	m.room("Garden.")
	if r := call("The tap drips"); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("the key after that: %s, filed %d; want one issue", r.Output, len(writer.issues))
	}
}

// The question's limit needs the key by itself: here the voice says each
// question without the key, "Should I put it there?", and the room answers
// only "Yes.", which the review is unsure of. After the limit, a call for the
// tap in GARDEN two exchanges later gets no question, and the voice has the
// room say the key.
func TestTheQuestionsLimitNeedsTheKeyAfterAYesToAQuestionSaidWithoutIt(t *testing.T) {
	writer := &actWriter{}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll,
		NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectUnsure, nil }})
	m, calls := newMeeting(), 0
	call := func(title string) Result {
		calls++
		return set.Run(context.Background(), m.call("call-"+strconv.Itoa(calls), "GARDEN", title))
	}
	m.room("Wispr, the gate and the tap by the garden need work. Please file them.")
	for range 2 {
		if r := call("The gate squeaks"); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
			t.Fatalf("call %d for the gate: %s; want the question", calls, r.Output)
		}
		m.wispr("Should I put it there?")
		m.room("Yes.")
	}
	if r := call("The gate squeaks"); !byKeyAlone(r.Output, "GARDEN") || !strings.Contains(r.Output, "still not clear") {
		t.Fatalf("the third call for the gate: %s; want the question's limit, and the key", r.Output)
	}
	m.next()
	m.next()
	m.room("Wispr, and the tap drips.")
	if r := call("The tap drips"); len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("the tap in GARDEN two exchanges later: %s, filed %d; want no question, nothing filed, and the key", r.Output, len(writer.issues))
	}
}

// The readings before the room's later words start where the voice said the
// question, not where the unit sent it: the room says "Garden." before the
// voice says the question, without the key, and then doubts it, says yes and
// goes on. The reading up to the room's first line after the question is the
// doubt, which is no yes: nothing is filed, and the room has to say the key.
// The key then files.
func TestTheReadingsBeforeLaterWordsStartWhereTheVoiceSaidTheQuestion(t *testing.T) {
	judge := func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		for i := len(q.Conversation) - 1; i >= 0; i-- {
			if said := q.Conversation[i]; said.Speaker == "room" {
				switch said.Words {
				case "Garden.", "Yes.":
					return ProjectNamed, nil
				case "Hmm, are we sure?":
					return ProjectUnsure, nil
				}
			}
		}
		return ProjectUnsure, nil
	}
	writer := &actWriter{}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }, NamesProject: judge, RequestStands: standsToAll})
	m := newMeeting()
	m.room("Wispr, the tap drips. Please file it.")
	if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The tap drips")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the first call: %s; want the question", r.Output)
	}
	m.room("Garden.")
	m.wispr("Should I put it there?")
	m.room("Hmm, are we sure?")
	m.room("Yes.")
	m.room("The kitchen is cold.")
	if r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The tap drips")); len(writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
		t.Fatalf("after a doubt of the question that the voice said late: %s, filed %d; want nothing filed, and the key", r.Output, len(writer.issues))
	}
	m.room("Garden.")
	if r := set.Run(context.Background(), m.call("call-3", "GARDEN", "The tap drips")); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("the key after that: %s, filed %d; want one issue", r.Output, len(writer.issues))
	}
}

// Which question a call sends the voice to ask, with more than one unclear
// project in an exchange. One question waits for the room at a time: until the
// voice said it and the room spoke after it. The review here reads only the
// answer to the last question (byLastAnswer), so it takes a key said in passing
// for a yes; with no question it is sure of "in" and the key, and it takes "the
// other one" for a yes.
func TestTheNextQuestionWithSeveralUnclearProjects(t *testing.T) {
	const garden, kitchen, key = "Do you mean the GARDEN project?", "Do you mean the KITCHEN project?", "saying the project's key, GARDEN"
	const waits, kitchenKey, kitchenFirst = "at a time, and first about GARDEN", "saying the project's key, KITCHEN", "at a time, and first about KITCHEN"
	judge := func(q *ProjectQuestion) ProjectVerdict {
		asked, answer, before := lastAnswer(q)
		if byLastAnswer(q) == ProjectNamed || asked == "" && strings.Contains(strings.ToUpper(before), "IN "+q.Chosen) || strings.HasSuffix(answer, "the other one.") {
			return ProjectNamed
		}
		return ProjectUnsure
	}
	rig := orderRig{request: "Wispr, the gate sticks, the tap drips and the light is out. Please file them.", judge: judge}
	type step struct{ project, title, said, want string }
	for name, tc := range map[string]struct {
		steps []step
		filed []string
	}{
		"a second issue in the waiting project waits too": {[]step{
			{"quiet GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The light is out", "Thanks.", waits},
			{"GARDEN", "The gate sticks", "say 1|Yes.", ""},
		}, []string{"GARDEN"}},
		"a question asked twice does not come for another issue, nor again after its question": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"GARDEN", "The gate sticks", "Hmm.", garden},
			{"GARDEN", "The gate sticks", "Well.", key},
			{"KITCHEN", "The tap drips", "", kitchen},
			{"GARDEN", "The gate sticks", "So.", key},
			{"GARDEN", "The gate sticks", "Yes.", key},
			{"GARDEN", "The gate sticks", "Garden.", ""},
		}, []string{"GARDEN"}},
		"after two questions another issue's call does not send a third": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"GARDEN", "The gate sticks", "Hmm.", garden},
			{"KITCHEN", "The tap drips", "Well.", kitchen},
			{"KITCHEN", "The light is out", "", kitchen},
			{"GARDEN", "The gate sticks", "", kitchenFirst},
			{"KITCHEN", "The tap drips", "", kitchen},
			{"KITCHEN", "The tap drips", "Yes.", ""},
			{"KITCHEN", "The tap drips", "Kitchen.", "already_filed"},
		}, []string{"KITCHEN"}},
		"the other one is no name of the other issue's project": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", "No, but do file the other one.", kitchen},
			{"KITCHEN", "The tap drips", "Kitchen.", ""},
		}, []string{"KITCHEN"}},
		"the other one is no name of another project for the same issue": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The gate sticks", "No, the other one.", kitchen},
			{"KITCHEN", "The gate sticks", "Yes.", ""},
		}, []string{"KITCHEN"}},
		"a yes to the next question files its issue": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", "Hmm.", kitchen},
			{"KITCHEN", "The tap drips", "Yes.", ""},
			// The room said "Hmm." to GARDEN's question and more after it.
			{"GARDEN", "The gate sticks", "", key},
			{"KITCHEN", "The tap drips", "Kitchen.", "already_filed"},
			{"GARDEN", "The gate sticks", "Yes.", key},
		}, []string{"KITCHEN"}},
		"a project given up for one with no question left": {[]step{
			{"KITCHEN", "The tap drips", "", kitchen},
			{"KITCHEN", "The tap drips", "Hmm.", kitchen},
			{"KITCHEN", "The tap drips", "Kitchen.", ""},
			{"GARDEN", "The light is out", "", garden},
			{"KITCHEN", "The light is out", "No, kitchens.", kitchenKey},
			{"KITCHEN", "The light is out", "Yes.", kitchenKey},
			{"KITCHEN", "The light is out", "Kitchen.", ""},
		}, []string{"KITCHEN", "KITCHEN"}},
		"a yes to a question that the voice then replaced": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"GARDEN", "The gate sticks", "Hmm.", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", "Yes.", kitchen},
			{"GARDEN", "The gate sticks", "", kitchenFirst},
		}, nil},
		"with two keys to say, a yes to the last question": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"GARDEN", "The gate sticks", "Hmm.", garden},
			{"GARDEN", "The gate sticks", "Well.", key},
			{"KITCHEN", "The tap drips", "", kitchen},
			{"GARDEN", "The gate sticks", "Yes.", key},
			{"KITCHEN", "The tap drips", "", ""},
			{"GARDEN", "The gate sticks", "Garden.", ""},
		}, []string{"KITCHEN", "GARDEN"}},
		"with two keys to say, in the other order": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"GARDEN", "The gate sticks", "Hmm.", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", "Well.", kitchen},
			{"GARDEN", "The gate sticks", "", kitchenFirst},
			{"GARDEN", "The gate sticks", "Yes.", key},
			{"GARDEN", "The gate sticks", "Garden.", ""},
		}, []string{"GARDEN"}},
		// The reading up to the voice's KITCHEN question is no yes to GARDEN.
		"a key said before the next question makes a later yes no clearer": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", "The garden is cold.", kitchen},
			{"GARDEN", "The gate sticks", "Yes.", key},
			{"GARDEN", "The gate sticks", "Garden.", ""},
		}, []string{"GARDEN"}},
		"a key said before another question makes a later yes no clearer": {[]step{
			{"KITCHEN", "The tap drips", "", kitchen},
			{"DOCS", "The guide is old", "", "at a time, and first about KITCHEN"},
			{"DOCS", "The guide is old", "The kitchen is cold.", "Do you mean the DOCS project?"},
			{"KITCHEN", "The tap drips", "Yes.", kitchenKey},
		}, nil},
		"a key said between two questions makes a later yes no clearer": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", "Hmm.", kitchen},
			{"KITCHEN", "The tap drips", "The garden is cold.", kitchen},
			{"GARDEN", "The gate sticks", "Yes.", key},
		}, nil},
		"a key said before the question about a third makes a later yes no clearer": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"DOCS", "The guide is old", "", waits},
			{"KITCHEN", "The tap drips", "Hmm.", kitchen},
			{"DOCS", "The guide is old", "The kitchen is cold.", "Do you mean the DOCS project?"},
			{"KITCHEN", "The tap drips", "Yes.", kitchenKey},
			{"GARDEN", "The gate sticks", "", key},
		}, nil},
		"the key asked for outlives the filing of the issue that was asked about": {[]step{
			{"GARDEN", "The light is out", "", garden},
			{"GARDEN", "The gate sticks", "Um.", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", "No, in docs.", kitchen},
			{"DOCS", "The gate sticks", "", kitchenFirst},
			{"GARDEN", "The light is out", "", kitchenFirst},
			{"GARDEN", "The light is out", "Yes.", key},
			{"GARDEN", "The light is out", "Garden.", ""},
		}, []string{"GARDEN"}},
		"another issue named in the answer ends the wait for it": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"DOCS", "The guide is old", "The guide in docs.", ""},
			{"KITCHEN", "The tap drips", "", kitchen},
			{"KITCHEN", "The tap drips", "Yes.", ""},
			{"GARDEN", "The gate sticks", "", key},
		}, []string{"DOCS", "KITCHEN"}},
		"a filing in another project does not start the count again": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"GARDEN", "The gate sticks", "Hmm.", garden},
			{"DOCS", "The guide is old", "The guide in docs.", ""},
			{"GARDEN", "The gate sticks", "", key},
			{"GARDEN", "The gate sticks", "Garden.", ""},
		}, []string{"DOCS", "GARDEN"}},
		"a project the room gave up for another is not asked about again": {[]step{
			{"GARDEN", "The tap drips", "", garden},
			{"KITCHEN", "The tap drips", "No, kitchens.", kitchen},
			{"KITCHEN", "The tap drips", "Yes.", ""},
		}, []string{"KITCHEN"}},
		"the late end of the request does not give up the first issue": {[]step{
			{"quiet GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "The tap in kitchens.", waits},
			{"GARDEN", "The gate sticks", "say 1|Yes.", ""},
		}, []string{"GARDEN"}},
	} {
		t.Run(name, func(t *testing.T) {
			var order []string
			for _, st := range tc.steps {
				if st.said != "" {
					order = append(order, st.said)
				}
				order = append(order, st.project+"/"+st.title)
			}
			filed, told := rig.play(t, strings.Join(order, "|"))
			for i, st := range tc.steps {
				out := toldTo(told, i+1)
				ok := strings.Contains(out, `"key"`) && !strings.Contains(out, "already_filed")
				if (st.want == "") != ok || !toldIn(out, st.want) || strings.Contains(out, garden) && st.want != garden || strings.Contains(out, kitchen) && st.want != kitchen {
					t.Errorf("call %d, %s %q after %q: %s; want %q", i+1, st.project, st.title, st.said, out, st.want)
				}
			}
			var projects []string
			for _, is := range filed {
				project, _, _ := strings.Cut(is, "/")
				projects = append(projects, project)
			}
			if !slices.Equal(projects, tc.filed) {
				t.Errorf("filed in %q; want %q", projects, tc.filed)
			}
		})
	}
}

// The unit sends the question about a project at most twice in an exchange,
// whatever is called and filed: here in every order of six calls and answers.
// Calls for other issues send it never, and the voice can still get it twice.
// No order has two projects' questions in one turn, or files on a yes that was
// to something else that Wispr said.
func TestNoOrderOfCallsSendsAQuestionAThirdTime(t *testing.T) {
	const question, orders, steps = "Do you mean the GARDEN project?", 5 * 5 * 5 * 5 * 5 * 5, 6
	most := 0
	for order := range orders {
		m := newMeeting()
		set := New(&Config{Writer: &actWriter{}, Store: &actStore{}, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			asked, answer, before := lastAnswer(q)
			if q.Chosen == "DOCS" && strings.Contains(before+answer, "Hmm.") || asked == q.Chosen && strings.HasSuffix(answer, "Yes.") {
				return ProjectNamed, nil
			}
			return ProjectUnsure, nil
		}})
		m.room("Wispr, please file these.")
		last, sent := -1, 0
		// A yes means the project that Wispr asked about in its last turn, or
		// else the one it named there first.
		asked, meant, spoke, confirmed := "", "", false, map[string]bool{}
		var script []string
		for i, rest := 0, order; i < steps; i, rest = i+1, rest/5 {
			step := []string{"GARDEN", "KITCHEN", "DOCS", "Hmm.", "Yes."}[rest%5]
			script = append(script, step)
			if strings.HasSuffix(step, ".") {
				if step == "Yes." {
					confirmed[meant] = true
				}
				m.room(step)
				asked, spoke = "", false
				continue
			}
			r := set.Run(context.Background(), m.call(strconv.Itoa(i), step, "About "+step))
			out := r.Output
			m.wispr(spoken(r))
			switch {
			case r.Status == StatusOK:
				if step != "DOCS" && !confirmed[step] {
					t.Fatalf("%q: %s is filed, and the room said no yes to that", script, step)
				}
				confirmed[step] = false
				if asked == step {
					asked = "" // its filing answers the question
				}
			case strings.Contains(out, "Do you mean the "+step+" project?"):
				if asked != "" && asked != step {
					t.Fatalf("%q: the question about %s is sent in one turn with the one about %s", script, step, asked)
				}
				asked, meant = step, step
			case !spoke && byKeyAlone(out, step):
				meant = step
			case !spoke:
				_, first, _ := strings.Cut(out, "first about ")
				meant, _, _ = strings.Cut(first, ".")
			}
			spoke = true
			if !strings.Contains(out, question) {
				continue
			}
			if step != "GARDEN" {
				t.Fatalf("%q: the %s call sends the question about GARDEN: %s", script, step, out)
			}
			// A second call before the room has spoken is the same question.
			if n := len(m.talk(1).Lines); n != last {
				sent, last = sent+1, n
			}
		}
		if most = max(most, sent); sent > 2 {
			t.Fatalf("%q: the question about GARDEN was sent %d times; want at most 2", script, sent)
		}
	}
	if most != 2 {
		t.Errorf("the question was sent %d times at most; want 2 in some order", most)
	}
}

// The question holds in the next exchange, and so does its count. Past it, the
// project needs its key for the rest of the meeting.
func TestTheCountOfAQuestionHoldsInTheNextExchange(t *testing.T) {
	set, m := New(&Config{Writer: &actWriter{}, Store: &actStore{}, RequestStands: standsToAll, NamesProject: always(ProjectUnsure)}), newMeeting()
	const request = "Wispr, the garden gate sticks. Please file an issue."
	for i, tc := range []struct {
		exchange int
		heard    string
		asks     bool
	}{{1, request, true}, {1, "Hmm.", true}, {2, "Wispr, well.", false}, {4, "Wispr, the gate sticks. Please file an issue.", false}} {
		for m.exchange < tc.exchange {
			m.next()
		}
		m.room(tc.heard)
		r := set.Run(context.Background(), m.call(strconv.Itoa(i), "GARDEN", "The gate sticks"))
		m.wispr(spoken(r))
		if strings.Contains(r.Output, "Do you mean the GARDEN project?") != tc.asks || !tc.asks && !byKeyAlone(r.Output, "GARDEN") {
			t.Errorf("call %d, in exchange %d: %s; want the question %v, else the key", i+1, tc.exchange, r.Output, tc.asks)
		}
	}
}

// The room gives up GARDEN for two others at once, and the voice calls for the
// issue in both. The second call to end does not replace the question of the
// first: only GARDEN's question is given up.
func TestAProjectNamedInsteadDoesNotReplaceANewerQuestion(t *testing.T) {
	rig := orderRig{request: "Wispr, the tap drips. Please file it.", judge: byLastAnswer}
	_, told := rig.play(t, "GARDEN/The tap drips|No, kitchens, or the docsite.|hold KITCHEN/The tap drips|DOCS/The tap drips|end 2")
	if out := toldTo(told, 3); !strings.Contains(out, "Do you mean the DOCS project?") {
		t.Errorf("the DOCS call: %s; want its question", out)
	}
	if out := toldTo(told, 2); !strings.Contains(out, "first about DOCS") || strings.Contains(out, "Do you mean") {
		t.Errorf("the KITCHEN call: %s; want it to wait for DOCS, with no question", out)
	}
}

// A call can still be in its review when the room answers a later question.
// That review judges the words it read; the room's answer counts for the calls
// that come after it. A project's key files at any time.
func TestAYesCountsForTheCallsThatComeAfterIt(t *testing.T) {
	for name, tc := range map[string]struct {
		order string
		filed []string
	}{
		"another project's question": {"GARDEN/gate|No, sheds.|hold GARDEN/lamp|SHED/gate|Yes.|end 2|SHED/gate", []string{"SHED/gate"}},
		"another, and then the key":  {"GARDEN/gate|No, sheds.|hold GARDEN/lamp|SHED/gate|The lamp in garden.|end 2|SHED/gate|GARDEN/lamp", []string{"SHED/gate", "GARDEN/lamp"}},
		"the same question again":    {"GARDEN/gate|Hmm.|hold GARDEN/lamp|GARDEN/gate|Yes.|GARDEN/gate|end 2", []string{"GARDEN/gate"}},
	} {
		t.Run(name, func(t *testing.T) {
			if filed, told := runOrder(t, tc.order); !slices.Equal(filed, tc.filed) {
				t.Errorf("%s\nfiled %q; want %q\n%s", tc.order, filed, tc.filed, strings.Join(told, "\n"))
			}
		})
	}
}

// The room can answer a question in the next exchange, so while the voice has
// not said it, no other project gets one there. Once the voice said it and the
// room spoke, the next project's question can come. In the exchange after that
// the question has ended.
func TestAQuestionLeftOpenHoldsBackOthersInTheNextExchange(t *testing.T) {
	rig := orderRig{judge: func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }}
	for _, tc := range []struct{ first, next string }{{"quiet ", "first about GARDEN"}, {"", "Do you mean the KITCHEN project?"}} {
		_, told := rig.play(t, tc.first+"GARDEN/The gate sticks|next|The tap drips. Please file it.|KITCHEN/The tap drips|next|KITCHEN/The tap drips")
		if out := toldTo(told, 2); !strings.Contains(out, tc.next) {
			t.Errorf("%sGARDEN, then KITCHEN in the next exchange: %s; want %q", tc.first, out, tc.next)
		}
		if out := toldTo(told, 3); tc.first != "" && !strings.Contains(out, "Do you mean the KITCHEN project?") {
			t.Errorf("KITCHEN in the exchange after that: %s; want its question", out)
		}
	}
}

// Words said while the model reads are judged before the write. The first
// verdict here is yes or unsure; what was said meanwhile decides.
func TestWordsSaidDuringTheReviewAreJudgedBeforeTheWrite(t *testing.T) {
	const named, unnamed = "Wispr, file an issue in garden: the gate sticks.", "Wispr, the garden gate sticks. Please file an issue."
	for name, tc := range map[string]struct {
		request string
		verdict ProjectVerdict // of the first review
		more    string         // what the room says during it
		status  Status
	}{
		"a correction after a yes":                   {named, ProjectNamed, "No, put it in kitchen.", StatusRefused},
		"a take-back after a yes":                    {named, ProjectNamed, "Never mind.", StatusRefused},
		"no, never mind, after a yes":                {named, ProjectNamed, "No, never mind.", StatusRefused},
		"stop, after a yes":                          {named, ProjectNamed, "Stop, cancel that.", StatusRefused},
		"thanks after a yes":                         {named, ProjectNamed, "Thanks.", StatusOK},
		"a yes to somebody else before the question": {unnamed, ProjectUnsure, "The one by the shed? Yes.", StatusRefused},
	} {
		t.Run(name, func(t *testing.T) {
			writer, store, m := &actWriter{}, &actStore{}, newMeeting()
			var asked []*ProjectQuestion
			var mu sync.Mutex // a call's readings are reviewed side by side
			set := New(&Config{Writer: writer, Store: store, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				mu.Lock()
				defer mu.Unlock()
				if asked = append(asked, q); len(asked) == 1 {
					m.room(tc.more)
					return tc.verdict, nil
				}
				return idealJudge(q), nil
			}})
			m.room(tc.request)
			first := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
			if first.Status != tc.status || (len(writer.issues) == 1) != (tc.status == StatusOK) || store.rows[0].Status != string(tc.status) {
				t.Fatalf("%d reviews, %+v, writes %+v, row %+v; want %s", len(asked), first, writer.issues, store.rows[0], tc.status)
			}
			if tc.verdict == ProjectNamed {
				if len(asked) != 2 || asked[1].Conversation[len(asked[1].Conversation)-1].Words != tc.more {
					t.Fatalf("the reviews %+v; want a second one that ends with %q", asked, tc.more)
				}
				return
			}
			// The question came after the words during the review: they answer none of it.
			m.wispr(spoken(first))
			if again := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); !strings.Contains(again.Output, "Do you mean the GARDEN project?") || len(writer.issues) != 0 {
				t.Fatalf("a call before the room answered: %+v, writes %+v; want the same question", again, writer.issues)
			}
			m.room("Yes.")
			if yes := set.Run(context.Background(), m.call("call-3", "GARDEN", "The gate sticks")); yes.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the yes: %+v, writes %+v; want one issue", yes, writer.issues)
			}
		})
	}
}

// Before each write the unit takes the meeting's words again. With the same
// words from the room, capitals, points and line breaks apart, it writes with no
// more review: Wispr's own words take nothing back. With more words from the
// room, echoes among them, it judges all of them once more, and a yes is unsure
// when the room spoke again during that review. With words deleted it writes
// nothing.
func TestTheWriteWaitsForTheWordsSaidMeanwhile(t *testing.T) {
	const request = "Wispr, file an issue in the garden"
	for _, tc := range []struct {
		name    string
		between func(m *meeting) // after the first review
		during  func(m *meeting) // during the second
		reviews int
		status  Status
		told    string
	}{
		{"nothing said meanwhile", func(*meeting) {}, nil, 1, StatusOK, `"key"`},
		{"the same words, rewritten", func(m *meeting) { m.rewrite(1, "Wispr. File an issue in the Garden.") }, nil, 1, StatusOK, `"key"`},
		{"a longer name came meanwhile", func(m *meeting) { m.rewrite(1, "Wispr, file an issue in the garden shed: the door sticks.") }, nil, 2, StatusRefused, "which project"},
		{"more words during the second review", func(m *meeting) { m.room("The gate sticks.") }, func(m *meeting) { m.room("Thanks.") }, 2, StatusRefused, "Do you mean the GARDEN project?"},
		{"Wispr speaks during the first review", func(m *meeting) { m.wispr("One moment, I am filing that.") }, nil, 1, StatusOK, `"key"`},
		{"Wispr speaks during both, the room too", func(m *meeting) { m.room("The gate sticks."); m.wispr("One moment,") }, func(m *meeting) { m.wispr("I am filing that.") }, 2, StatusOK, `"key"`},
		{"an echo during the first review", func(m *meeting) { m.echo("Thanks.") }, nil, 3, StatusOK, `"key"`},
		{"words the recorder took for Wispr's", func(m *meeting) { m.echo("No, not garden.") }, nil, 3, StatusRefused, "saying the project's key, GARDEN,"},
		{"words deleted meanwhile", func(m *meeting) { m.deleteLast() }, nil, 1, StatusRefused, "saying the project's key, GARDEN,"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex // a meeting with echoes is read twice at once
			writer, store, m, reviews := &actWriter{}, &actStore{}, newMeeting(), 0
			set := New(&Config{Writer: writer, Store: store, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				mu.Lock()
				reviews++
				n := reviews
				mu.Unlock()
				switch {
				case n == 1:
					tc.between(m)
					return ProjectNamed, nil
				case tc.during != nil:
					tc.during(m)
				}
				if strings.Contains(q.Conversation[0].Words, "garden shed") {
					return ProjectNotNamed, nil // the name of another place
				}
				return idealJudge(q), nil
			}})
			m.room(request)
			c := m.call("call-1", "GARDEN", "The door sticks")
			result := set.Run(context.Background(), c)
			if reviews != tc.reviews || result.Status != tc.status || (len(writer.issues) == 1) != (tc.status == StatusOK) || !toldIn(result.Output, tc.told) {
				t.Fatalf("%d reviews, %+v, writes %+v; want %d, status %s and %q", reviews, result, writer.issues, tc.reviews, tc.status, tc.told)
			}
			if row := store.rows[0]; row.Status != string(tc.status) || tc.status != StatusOK && row.Reason == "" {
				t.Fatalf("row %+v; want status %s with a reason", row, tc.status)
			}
		})
	}
}

// The answer to "Do you mean the GARDEN project?" can name another project. The
// reviewer gets the question and the answer with the project chosen now.
func TestTheAnswerToAnUnsureProjectCanNameAnother(t *testing.T) {
	const request = "Wispr, the garden sink drips. Please file an issue."
	var asked []ProjectQuestion
	writer, m := &actWriter{}, newMeeting()
	var mu sync.Mutex // a call's readings are reviewed side by side
	set := New(&Config{Writer: writer, Store: &actStore{}, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		mu.Lock()
		asked = append(asked, *q)
		mu.Unlock()
		if q.Chosen == "KITCHEN" {
			return ProjectNamed, nil
		}
		return ProjectUnsure, nil
	}})
	m.room(request)
	m.wispr(spoken(set.Run(context.Background(), m.call("call-1", "GARDEN", "The sink drips"))))
	m.room("No, kitchen.")
	set.Run(context.Background(), m.call("call-2", "KITCHEN", "The sink drips"))
	want := []Said{{1, "room", request}, {1, "assistant", "Do you mean the GARDEN project?"}, {1, "room", "No, kitchen."}}
	if len(asked) != 2 || !slices.Equal(asked[1].Conversation, want) || asked[1].Chosen != "KITCHEN" {
		t.Fatalf("the reviewer was asked %+v; want, the second time, KITCHEN with %+v", asked, want)
	}
	if len(writer.issues) != 1 || writer.issues[0].Project != "KITCHEN" {
		t.Fatalf("writes %+v; want one issue in KITCHEN", writer.issues)
	}
}

// With no answer from the reviewer nothing is filed, and the voice can say so,
// and why: the model that checks whether the room named the project gave no
// answer. The other service's text is in the log alone: from "no access" the
// voice would tell the room that the project denied it.
func TestFileIssueFilesNothingWhenTheReviewFails(t *testing.T) {
	const vendor = "403: no access to this model"
	var logged []string
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{Writer: writer, Store: store,
		RequestStands: standsToAll, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
			return ProjectNamed, errors.New(vendor)
		},
		Logf: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }})
	result := set.Run(context.Background(), Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1})
	if result.Status != StatusError || len(writer.issues) != 0 || !strings.Contains(result.Output, "nothing was filed: the model that checks whether the room named this project gave no answer") || strings.Contains(result.Output, vendor) {
		t.Fatalf("result %+v, writes %+v; want an error that says that nothing was filed and which check gave no answer, without the other service's text, and no write", result, writer.issues)
	}
	if len(store.rows) != 1 || store.rows[0].Status != string(StatusError) || store.rows[0].Reason == "" || strings.Contains(store.rows[0].Reason, vendor) {
		t.Fatalf("record %+v; want one error row with a reason, without the other service's text", store.rows)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], vendor) {
		t.Fatalf("logged %q; want the other service's text once", logged)
	}
}

// A filing admitted without a review is not sent: the check before the write
// stops it, so no other path can file what the review never let pass.
func TestAFilingThatNoReviewLetPassIsNotSent(t *testing.T) {
	writer := &actWriter{}
	set := New(&Config{Writer: writer, Store: &actStore{}, RequestStands: standsToAll, NamesProject: roomNamedIt})
	c := fileIssueCall("call-1", "GARDEN", "The gate sticks", 1, "Wispr, file the gate in garden.")
	set.mu.Lock()
	a, refused, ok := set.admitAct(context.Background(), &c)
	set.mu.Unlock()
	if !ok {
		t.Fatalf("admitted: %+v; want the act", refused)
	}
	_, err := set.executeAct(context.Background(), &a)
	var stopped *writeStopped
	if !errors.As(err, &stopped) || len(writer.issues) != 0 || !strings.Contains(stopped.result.Output, "not checked") {
		t.Fatalf("err %v, writes %+v; want the write stopped as not checked", err, writer.issues)
	}
}

// The check before the write takes the same words from another speaker as new
// words: the room's yes and the same yes taken for Wispr's own voice are read
// differently. Capitals, points and Wispr's own lines change nothing.
func TestTheSameWordsFromAnotherSpeakerAreNewWords(t *testing.T) {
	talk := func(lines ...Line) Talk { return Talk{Lines: lines} }
	yes := Line{Seq: 1, Speaker: SpeakerRoom, Words: "Yes."}
	for _, tc := range []struct {
		a, b Talk
		same bool
	}{
		{talk(yes), talk(Line{Seq: 1, Speaker: SpeakerRoom, Words: "yes"}), true},
		{talk(yes), talk(yes, Line{Seq: 2, Speaker: SpeakerWispr, Words: "It is filed."}), true},
		{talk(yes), talk(Line{Seq: 1, Speaker: SpeakerEcho, Words: "Yes."}), false},
	} {
		if got := sameWords(tc.a, tc.b); got != tc.same {
			t.Errorf("sameWords(%+v, %+v) = %v; want %v", tc.a, tc.b, got, tc.same)
		}
	}
}

// The reviewer judges the room's words, the current keys, and the project and
// title that would be filed. A call the unit refuses anyway does not reach it.
// Without the meeting's lines, the room's words of the call are one line.
func TestTheReviewerGetsWhatWouldBeFiled(t *testing.T) {
	const heard = "Wispr, file an issue in garden: the gate sticks."
	for _, tc := range []struct {
		args string
		want *ProjectQuestion // nil: not asked
	}{
		{`{"project":" garden ","title":" The gate sticks "}`, &ProjectQuestion{Conversation: []Said{{1, "room", heard}}, Projects: []string{"GARDEN", "KITCHEN"}, Chosen: "GARDEN", Title: "The gate sticks"}},
		{`{"project":"SHED","title":"The gate sticks"}`, nil},
		{`{"project":"GARDEN","title":" "}`, nil},
		{`{"title":"The gate sticks"}`, nil},
	} {
		var asked []*ProjectQuestion
		result, writer, _ := reviewedCall(t, func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			asked = append(asked, q)
			return ProjectNamed, nil
		}, heard, tc.args)
		if tc.want == nil {
			if len(asked) != 0 || result.Status != StatusRefused {
				t.Errorf("%s: asked %+v, result %+v; want a refusal before the review", tc.args, asked, result)
			}
			continue
		}
		if len(asked) != 1 || !slices.Equal(asked[0].Conversation, tc.want.Conversation) || !slices.Equal(asked[0].Projects, tc.want.Projects) || asked[0].Chosen != tc.want.Chosen || asked[0].Title != tc.want.Title {
			t.Errorf("%s: the reviewer was asked %+v; want %+v", tc.args, asked, tc.want)
		}
		if len(writer.issues) != 1 || writer.issues[0].Project != tc.want.Chosen || writer.issues[0].Title != tc.want.Title {
			t.Errorf("%s: filed %+v; want the project and title that were reviewed", tc.args, writer.issues)
		}
	}
}

// A pause or a press of Mute during the review files nothing.
func TestFileIssueCancelledDuringTheReviewFilesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{Writer: writer, Store: store, RequestStands: standsToAll, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
		cancel()
		return ProjectNamed, nil
	}})
	result := set.Run(ctx, Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1})
	if result.Status != StatusCancelled || len(writer.issues) != 0 {
		t.Fatalf("result %+v, writes %+v; want a cancelled call and no write", result, writer.issues)
	}
}

// reviewClient answers every request with answer, and keeps what it was asked.
type reviewClient struct {
	llm.Client
	mu       sync.Mutex
	answer   string
	messages []llm.Message
}

func (c *reviewClient) CompleteJSON(_ context.Context, messages []llm.Message, _ map[string]any) (json.RawMessage, error) {
	c.mu.Lock() // a call's readings are reviewed side by side
	defer c.mu.Unlock()
	c.messages = messages
	return json.RawMessage(c.answer), nil
}

// Only a yes about a project is a yes, and only a no of the kind "refused" is a
// refusal. An answer with none of the three verdicts, or no answer, is an
// error, which files nothing.
func TestReviewProjectTakesOnlyAVerdict(t *testing.T) {
	q := &ProjectQuestion{Conversation: []Said{{1, "room", "Wispr, file an issue in garden: the gate sticks."}}, Projects: []string{"GARDEN"}, Chosen: "GARDEN", Title: "The gate sticks"}
	for _, tc := range []struct {
		answer string
		want   ProjectVerdict // "": an error
	}{
		{`{"evidence":"in garden","kind":"project","verdict":"yes"}`, ProjectNamed},
		{`{"evidence":"in garden","kind":"project","verdict":" Yes "}`, ProjectNamed},
		{`{"evidence":"on the garden shelf","kind":"place","verdict":"yes"}`, ProjectUnsure},
		{`{"evidence":"never mind","kind":"refused","verdict":"yes"}`, ProjectUnsure},
		{`{"evidence":"garden gate","kind":"project","verdict":"unsure"}`, ProjectUnsure},
		{`{"evidence":"in kitchen","kind":"project","verdict":"no"}`, ProjectNotNamed},
		{`{"evidence":"","kind":"none","verdict":"no"}`, ProjectNotNamed},
		{`{"evidence":"not garden","kind":"refused","verdict":"no"}`, ProjectRefused},
		{`{"evidence":"not garden","kind":"refused","verdict":"refused"}`, ""},
		{`{"evidence":"in garden","kind":"project","verdict":"maybe"}`, ""},
		{`{"evidence":"in garden","kind":"project"}`, ""},
		{`yes`, ""},
		{``, ""},
	} {
		got, err := ReviewProject(context.Background(), &reviewClient{answer: tc.answer}, q)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("answer %q: verdict %q, error %v; want %q", tc.answer, got, err, tc.want)
		}
	}
}

// The reviewer model gets one set of instructions, and as data the conversation
// in order, the keys, the project and the title, in that order.
func TestReviewProjectSendsTheInstructionsAndTheQuestion(t *testing.T) {
	q := ProjectQuestion{Conversation: []Said{{1, "room", "Wispr, the garden gate sticks. Please file an issue."}, {1, "assistant", "Do you mean the GARDEN project?"}, {2, "room or assistant", "Yes."}}, Projects: []string{"GARDEN", "KITCHEN"}, Chosen: "GARDEN", Title: "The gate sticks"}
	client := &reviewClient{answer: `{"evidence":"","kind":"none","verdict":"no"}`}
	if _, err := ReviewProject(context.Background(), client, &q); err != nil {
		t.Fatal(err)
	}
	if len(client.messages) != 2 || client.messages[0].Role != "system" || client.messages[0].Content != projectReviewPrompt || client.messages[1].Role != "user" {
		t.Fatalf("the reviewer was sent %+v; want its instructions, then the question", client.messages)
	}
	const want = `{"conversation":[{"exchange":1,"speaker":"room","words":"Wispr, the garden gate sticks. Please file an issue."},{"exchange":1,"speaker":"assistant","words":"Do you mean the GARDEN project?"},{"exchange":2,"speaker":"room or assistant","words":"Yes."}],"projects":["GARDEN","KITCHEN"],"chosen":"GARDEN","title":"The gate sticks"}`
	if got := client.messages[1].Content; got != want {
		t.Errorf("the reviewer was sent\n%s\nwant\n%s", got, want)
	}
}

// waitingClient answers no request until its context ends.
type waitingClient struct{ llm.Client }

func (waitingClient) CompleteJSON(ctx context.Context, _ []llm.Message, _ map[string]any) (json.RawMessage, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// The room waits 15 seconds at most for a review, as the README says.
func TestReviewProjectGivesUpAfter15Seconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		got, err := ReviewProject(context.Background(), waitingClient{}, &ProjectQuestion{Chosen: "GARDEN"})
		if took := time.Since(began); err == nil || got != "" || took != 15*time.Second {
			t.Fatalf("a reviewer that never answers: verdict %q, error %v, after %v; want an error after 15s", got, err, took)
		}
	})
}

// The kind is read as the verdict is, whatever its capitals and spaces: a
// refusal in capitals is a refusal, and a yes about a "Project" is a yes.
func TestReviewProjectReadsTheKindAsItReadsTheVerdict(t *testing.T) {
	q := &ProjectQuestion{Conversation: []Said{{1, "room", "Wispr, file an issue in garden: the gate sticks."}}, Projects: []string{"GARDEN"}, Chosen: "GARDEN", Title: "The gate sticks"}
	for _, tc := range []struct {
		answer string
		want   ProjectVerdict
	}{
		{`{"evidence":"not garden","kind":"refused","verdict":"no"}`, ProjectRefused},
		{`{"evidence":"not garden","kind":"Refused","verdict":"no"}`, ProjectRefused},
		{`{"evidence":"not garden","kind":" REFUSED ","verdict":"no"}`, ProjectRefused},
		{`{"evidence":"in garden","kind":"Project","verdict":"yes"}`, ProjectNamed},
		{`{"evidence":"in garden","kind":" project","verdict":"yes"}`, ProjectNamed},
		{`{"evidence":"on the garden shelf","kind":"Place","verdict":"yes"}`, ProjectUnsure},
		{`{"evidence":"in kitchen","kind":"Project","verdict":"no"}`, ProjectNotNamed},
	} {
		got, err := ReviewProject(context.Background(), &reviewClient{answer: tc.answer}, q)
		if got != tc.want || err != nil {
			t.Errorf("answer %q: verdict %q, error %v; want %q", tc.answer, got, err, tc.want)
		}
	}
}

// A no of the kind "unasked" says that the room did not ask for this issue:
// nothing is filed, the voice tells the room so and asks nothing, and the unit
// keeps no refusal and no need of the key, so the room's own request later files
// with a yes. Side by side with another reading it is less sure than unsure
// and more sure than a plain no.
func TestAnIssueTheRoomDidNotAskForIsNeitherFiledNorAskedAbout(t *testing.T) {
	q := &ProjectQuestion{Conversation: []Said{{1, "room", "Wispr, the gate sticks."}}, Projects: []string{"GARDEN"}, Chosen: "GARDEN", Title: "The gate sticks"}
	for answer, want := range map[string]ProjectVerdict{
		`{"evidence":"","kind":"unasked","verdict":"no"}`:  ProjectUnasked,
		`{"evidence":"","kind":" Unasked","verdict":"no"}`: ProjectUnasked,
		`{"evidence":"","kind":"unasked","verdict":"yes"}`: ProjectUnsure,
	} {
		if got, err := ReviewProject(context.Background(), &reviewClient{answer: answer}, q); got != want || err != nil {
			t.Errorf("answer %s: %q, %v; want %q", answer, got, err, want)
		}
	}
	writer, judge := &actWriter{}, &switchable{review: func(*ProjectQuestion) ProjectVerdict { return ProjectUnasked }}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: judge.names})
	m := newMeeting()
	m.room("Wispr, the garden gate sticks, somebody should look at it.")
	r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
	if r.Status != StatusRefused || !strings.Contains(r.Output, unaskedTold[1]) || strings.Contains(r.Output, "Do you mean") || strings.Contains(r.Output, "the project's key") || len(writer.issues) != 0 {
		t.Fatalf("an issue the room did not ask for: %+v, filed %d; want nothing filed and no question", r, len(writer.issues))
	}
	m.wispr("Understood.")
	judge.review = idealJudge
	m.next()
	m.room("Wispr, yes, please file it in garden.")
	if r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("the room's own request later: %+v, filed %d; want one issue", r, len(writer.issues))
	}
	for _, tc := range []struct{ with, without, want ProjectVerdict }{
		{ProjectUnsure, ProjectUnasked, ProjectUnasked},
		{ProjectUnasked, ProjectNotNamed, ProjectNotNamed},
		{ProjectNamed, ProjectUnasked, ProjectUnasked},
	} {
		set := New(&Config{Writer: &actWriter{}, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			for _, said := range q.Conversation {
				if said.Speaker == "room or assistant" {
					return tc.with, nil
				}
			}
			return tc.without, nil
		}})
		m := newMeeting()
		m.room("Wispr, the garden gate sticks.")
		m.echo("the garden project")
		got, _, _, err := set.ask(context.Background(), &review{key: "GARDEN", title: "The gate sticks"}, m.talk(0), nil)
		if got != tc.want || err != nil {
			t.Errorf("readings %q and %q: %q, %v; want %q", tc.with, tc.without, got, err, tc.want)
		}
	}
}

// A project that the room names by a name that only begins like a key, and
// holds no whole key, gets the question when the judge's kind is not "project".
// The control: the kind "project" files.
func TestANameThatOnlyBeginsLikeAKeyGetsTheQuestion(t *testing.T) {
	for kind, filed := range map[string]int{"name": 0, "thing": 0, "project": 1} {
		writer, m := &actWriter{}, newMeeting()
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(ctx context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			return ReviewProject(ctx, &reviewClient{answer: `{"evidence":"the Gardner project","kind":"` + kind + `","verdict":"yes"}`}, q)
		}})
		m.room("Wispr, log a ticket in the Gardner project: the gate sticks.")
		r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
		if len(writer.issues) != filed || filed == 0 && !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
			t.Errorf("kind %q: %s, filed %d; want %d, and the question where nothing is filed", kind, r.Output, len(writer.issues), filed)
		}
	}
}

// A refusal of the issue in one project does not end the question about it in
// another, which the voice has not said yet: a call for a third project still
// waits for that question. The control: without the refusal, it waits too.
func TestARefusalElsewhereKeepsAnUnsaidQuestion(t *testing.T) {
	for _, refused := range []bool{true, false} {
		review := &switchable{review: idealJudge}
		set := New(&Config{Writer: &actWriter{}, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS", "KITCHEN"} }, RequestStands: standsToAll, NamesProject: review.names})
		m := newMeeting()
		m.room("Wispr, the tap leaks and the lamp flickers. Please file them.")
		if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The tap leaks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
			t.Fatalf("the first call: %s; want the question about GARDEN", r.Output)
		}
		m.room("Not in docs.")
		if refused {
			review.review = func(*ProjectQuestion) ProjectVerdict { return ProjectRefused }
			set.Run(context.Background(), m.call("call-2", "DOCS", "The tap leaks"))
		}
		review.review = func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }
		if r := set.Run(context.Background(), m.call("call-3", "KITCHEN", "The lamp flickers")); !waitsForGarden(r.Output) {
			t.Errorf("DOCS refused %v, then an unsure KITCHEN call: %s; want it to wait for GARDEN's question", refused, r.Output)
		}
	}
}

// The answer "unasked" leaves the question about another project open: while
// the voice has not said the question about GARDEN, a call for KITCHEN waits
// for it also after a call for the issue in DOCS that the room did not ask
// for. The control: with no such call, it waits too.
func TestAnUnaskedIssueLeavesTheQuestionOpen(t *testing.T) {
	unsure := func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }
	for _, unasked := range []bool{true, false} {
		review := &switchable{review: unsure}
		set := New(&Config{Writer: &actWriter{}, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS", "KITCHEN"} }, RequestStands: standsToAll, NamesProject: review.names})
		m := newMeeting()
		m.room("Wispr, the gate sticks and the tap drips. Please file them.")
		if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
			t.Fatalf("the first call: %s; want the question about GARDEN", r.Output)
		}
		m.room("The lamp is nice.")
		if unasked {
			review.review = func(*ProjectQuestion) ProjectVerdict { return ProjectUnasked }
			if r := set.Run(context.Background(), m.call("call-2", "DOCS", "The gate sticks")); !strings.Contains(r.Output, unaskedTold[1]) {
				t.Fatalf("the DOCS call: %s; want the issue not asked for", r.Output)
			}
			review.review = unsure
		}
		if r := set.Run(context.Background(), m.call("call-3", "KITCHEN", "The tap drips")); !waitsForGarden(r.Output) {
			t.Errorf("an unasked call between %v, then an unsure KITCHEN call: %s; want it to wait for GARDEN's question", unasked, r.Output)
		}
	}
}

// unaskedTold is what the voice is told on a no of the kind "unasked", beside
// that nothing was filed.
var unaskedTold = []string{"Tell the room in one short sentence that you filed nothing", "because you did not hear it ask for this issue", "that it can ask again", "Ask no question."}

// On a no of the kind "unasked" the voice tells the room that nothing was filed,
// why, and that it can ask again, so a request does not go without a word: at
// the review, and at the check right before the write after a yes. It asks no
// question and offers no key. When the room then asks again with the key and
// the review says yes, the issue files once, with no question.
func TestTheRoomHearsThatNothingWasFiledForAnIssueItDidNotAskFor(t *testing.T) {
	for _, atWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("at the check before the write %v", atWrite), func(t *testing.T) {
			writer, m := &actWriter{}, newMeeting()
			var (
				mu       sync.Mutex
				readings int
				unasked  = true
			)
			set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				mu.Lock()
				defer mu.Unlock()
				readings++
				switch {
				case !unasked:
					return ProjectNamed, nil
				case atWrite && readings == 1:
					m.room("Somebody should look at it.") // while the review reads the request
					return ProjectNamed, nil
				}
				return ProjectUnasked, nil
			}})
			m.room("Wispr, the garden gate sticks.")
			r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
			if len(writer.issues) != 0 || r.Status != StatusRefused || !strings.Contains(r.Output, "Nothing was filed") || strings.Contains(r.Output, "Do you mean") || strings.Contains(r.Output, "the project's key") {
				t.Fatalf("%+v, filed %d; want nothing filed, no question and no key", r, len(writer.issues))
			}
			for _, told := range unaskedTold {
				if !strings.Contains(r.Output, told) {
					t.Errorf("%s; want the voice told %q", r.Output, told)
				}
			}
			if atWrite && readings < 2 {
				t.Fatalf("%d readings; want the check before the write to read too", readings)
			}
			m.wispr("I filed nothing: I did not hear you ask for it. You can ask again.")
			m.next()
			m.room("Wispr, please file the gate sticks in garden.")
			mu.Lock()
			unasked = false
			mu.Unlock()
			if r := set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")); r.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the room asks again with the key: %+v, filed %d; want one issue and no question", r, len(writer.issues))
			}
		})
	}
}

// The readings of one review run side by side, not one after another, since
// the room waits for them: the meeting and the two readings before the room's
// later words each wait until all three have started, and the issue files.
func TestTheReadingsOfAReviewRunSideBySide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writer := &actWriter{}
		var (
			mu      sync.Mutex
			armed   bool
			started int
		)
		all := make(chan struct{})
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			mu.Lock()
			wait := armed
			if started++; wait && started == 3 {
				close(all)
			}
			mu.Unlock()
			if wait {
				select {
				case <-all:
				case <-time.After(time.Second):
					return "", errors.New("the other readings did not start")
				}
			}
			return idealJudge(q), nil
		}})
		m := askedGarden(t, set, "Wispr, the gate sticks. Please file it.", "The gate sticks")
		for _, words := range []string{"Yes.", "Thanks.", "Bye."} {
			m.room(words)
		}
		mu.Lock()
		armed, started = true, 0
		mu.Unlock()
		r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks"))
		mu.Lock()
		defer mu.Unlock()
		if r.Status != StatusOK || len(writer.issues) != 1 || started != 3 {
			t.Fatalf("%s, filed %d, %d readings; want three readings at once and one issue", r.Output, len(writer.issues), started)
		}
	})
}
