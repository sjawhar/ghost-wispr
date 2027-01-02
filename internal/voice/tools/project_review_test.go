package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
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
// GARDEN, and sends no question itself.
func waitsForGarden(out string) bool {
	return strings.Contains(out, "at a time, and first about GARDEN") && !strings.Contains(out, "Do you mean")
}

// byKeyAlone reports whether out has the room say key, and sends no question.
func byKeyAlone(out, key string) bool {
	return strings.Contains(out, "saying the project's key, "+key+",") && !strings.Contains(out, "Do you mean")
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
	set := New(&Config{Writer: writer, Store: store, NamesProject: review, Logf: t.Logf, ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }})
	result := set.Run(context.Background(), Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(args), SessionID: "meeting-1", Exchange: 1,
		At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Heard: heard})
	return result, writer, store
}

// A project the voice chose is filed in only when the review says that the room
// named it. On a no the voice is sent to ask which project; when the review is
// unsure, to ask whether the room means this one, by its key. A unit with no
// review set, or whose review gives none of the three verdicts, files nothing.
// The first case is the control: a review that says yes files the same guess.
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
		{"unsure", always(ProjectUnsure), StatusRefused, 0, "Do you mean the GARDEN project?"},
		{"no verdict", always(""), StatusError, 0, "nothing was filed"},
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
// nothing else. The unit gives the reviewer the question and only what the room
// said since, and takes no yes when the room said nothing since. The reviewer
// here takes "Yes." for a yes, and an empty answer too, which the unit must not.
func TestAnUnsureProjectIsFiledOnceAndOnlyOnTheRoomsYes(t *testing.T) {
	const request, args = "Wispr, the garden gate sticks. Please file an issue.", `{"project":"GARDEN","title":"The gate sticks"}`
	const question = "Do you mean the GARDEN project?"
	for _, tc := range []struct {
		name     string
		heard    string // what the room had said in the exchange by the second call
		exchange int
		asked    string // the question and the answer that the reviewer gets then
		answer   string
		filed    int
	}{
		{"yes", request + " Yes.", 1, question, "Yes.", 1},
		{"yes, and the recorder rewrote the request", "Wispr, the Garden gate sticks, please file an issue. Yes.", 1, question, "Yes.", 1},
		{"yes, in the next exchange", "Yes.", 2, question, "Yes.", 1},
		{"no", request + " No.", 1, question, "No.", 0},
		{"another topic", request + " So, who books the room?", 1, question, "So, who books the room?", 0},
		{"the room has not answered", request, 1, question, "", 0},
		{"a yes two exchanges later answers something else", "Yes.", 3, "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []ProjectQuestion
			writer := &actWriter{}
			set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				asked = append(asked, *q)
				if q.Asked != "" && (q.Answer == "Yes." || q.Answer == "") {
					return ProjectNamed, nil
				}
				return ProjectUnsure, nil
			}})
			call := func(id, args, heard string, exchange int) Result {
				return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(args), SessionID: "meeting-1", Exchange: exchange, Heard: heard})
			}
			if first := call("call-1", args, request, 1); first.Status != StatusRefused || !strings.Contains(first.Output, question) || len(writer.issues) != 0 {
				t.Fatalf("the first call: %+v, writes %+v; want the question %q and no write", first, writer.issues, question)
			}
			second := call("call-2", args, tc.heard, tc.exchange)
			if len(writer.issues) != tc.filed || (second.Status == StatusOK) != (tc.filed == 1) {
				t.Fatalf("the second call: %+v, writes %+v; want %d issues", second, writer.issues, tc.filed)
			}
			if len(asked) != 2 || asked[1].Asked != tc.asked || asked[1].Answer != tc.answer {
				t.Fatalf("the reviewer was asked %+v; want, the second time, the question %q and the answer %q", asked, tc.asked, tc.answer)
			}
			if tc.asked != "" && asked[1].Room != request {
				t.Fatalf("the reviewer got the room's words %q; want those before the question, %q", asked[1].Room, request)
			}
			if tc.filed == 0 {
				return
			}
			// The same call again is not reviewed: its issue is there.
			if again := call("call-3", args, tc.heard, tc.exchange); again.Status != StatusRefused || !strings.Contains(again.Output, "TEST-9") || len(asked) != 2 {
				t.Fatalf("the same call again: %+v, after %d reviews; want the issue that is filed, and no review", again, len(asked))
			}
			// The yes is spent: a call for another issue is a new question.
			other := call("call-4", `{"project":"GARDEN","title":"The lamp is out"}`, tc.heard, tc.exchange)
			if other.Status != StatusRefused || len(writer.issues) != 1 || asked[2].Asked != "" {
				t.Fatalf("a call for another issue: %+v, writes %+v, asked %+v; want no second issue on the same yes", other, writer.issues, asked[2])
			}
		})
	}
}

// GPT-Live's backend can call twice at once. Two calls that are both reviewed
// on the room's one yes file one issue.
func TestTwoCallsAtOnceOnOneYesFileOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const request = "Wispr, the garden gate sticks. Please file an issue."
		both := make(chan struct{})
		writer := &actWriter{}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			if q.Asked == "" {
				return ProjectUnsure, nil
			}
			<-both
			return ProjectNamed, nil
		}})
		call := func(id, heard string) Result {
			return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard})
		}
		if first := call("call-1", request); first.Status != StatusRefused {
			t.Fatalf("the first call: %+v; want the question", first)
		}
		results := make(chan Result, 2)
		for _, id := range []string{"call-2", "call-3"} {
			go func() { results <- call(id, request+" Yes.") }()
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

// A yes still files its issue when a call for another issue ends while the yes
// is in its review. The other issue gets no question: a yes could then be to
// either one.
func TestAYesHoldsWhenAnotherCallAsksMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const request = "Wispr, the garden gate sticks and the kitchen tap drips. Please file two issues."
		review := make(chan struct{})
		writer := &actWriter{}
		set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			if q.Asked == "" || q.Chosen != "GARDEN" {
				return ProjectUnsure, nil
			}
			<-review
			return ProjectNamed, nil
		}})
		call := func(id, args, heard string) Result {
			return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(args), SessionID: "meeting-1", Exchange: 1, Heard: heard})
		}
		const garden, kitchen = `{"project":"GARDEN","title":"The gate sticks"}`, `{"project":"KITCHEN","title":"The tap drips"}`
		if first := call("call-1", garden, request); first.Status != StatusRefused {
			t.Fatalf("the first call: %+v; want the question", first)
		}
		call("call-2", kitchen, request) // waits for the answer about GARDEN
		yes := make(chan Result, 1)
		go func() { yes <- call("call-3", garden, request+" Yes.") }()
		synctest.Wait() // the yes is in its review
		if other := call("call-4", kitchen, request+" Yes."); !byKeyAlone(string(other.Output), "KITCHEN") {
			t.Fatalf("the other issue: %+v; want its key asked for, and no question", other)
		}
		close(review)
		if got := <-yes; got.Status != StatusOK || len(writer.issues) != 1 || writer.issues[0].Project != "GARDEN" {
			t.Fatalf("the yes: %+v, writes %+v; want the GARDEN issue filed", got, writer.issues)
		}
	})
}

// One request can ask for two issues whose projects are both unclear. The room
// is asked about one at a time, so its yes has one meaning.
func TestTheRoomIsAskedAboutOneProjectAtATime(t *testing.T) {
	const request = "Wispr, the garden gate sticks and the kitchen tap drips. Please file two issues."
	writer := &actWriter{}
	set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		switch {
		case q.Answer == "":
			return ProjectUnsure, nil
		case strings.Contains(q.Asked, q.Chosen):
			return ProjectNamed, nil
		}
		return ProjectNotNamed, nil
	}})
	call := func(id, project, title, heard string) Result {
		args := `{"project":"` + project + `","title":"` + title + `"}`
		return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(args), SessionID: "meeting-1", Exchange: 1, Heard: heard})
	}
	garden := call("call-1", "GARDEN", "The gate sticks", request)
	kitchen := call("call-2", "KITCHEN", "The tap drips", request)
	if out := string(garden.Output); garden.Status != StatusRefused || !strings.Contains(out, "Do you mean the GARDEN project?") {
		t.Errorf("the GARDEN call: %+v; want its question", garden)
	}
	if out := string(kitchen.Output); kitchen.Status != StatusRefused || !waitsForGarden(out) {
		t.Errorf("the KITCHEN call: %+v; want it to wait for GARDEN, with no question", kitchen)
	}
	// The room says yes, and the voice calls for the other issue first.
	if r := call("call-3", "KITCHEN", "The tap drips", request+" Yes."); r.Status != StatusRefused || len(writer.issues) != 0 {
		t.Fatalf("a yes to GARDEN on the KITCHEN call: %+v, writes %+v; want nothing filed", r, writer.issues)
	}
	if r := call("call-4", "GARDEN", "The gate sticks", request+" Yes."); r.Status != StatusOK || len(writer.issues) != 1 || writer.issues[0].Project != "GARDEN" {
		t.Fatalf("a yes to GARDEN on the GARDEN call: %+v, writes %+v; want one GARDEN issue", r, writer.issues)
	}
	if r := call("call-5", "KITCHEN", "The tap drips", request+" Yes."); r.Status != StatusRefused || !strings.Contains(string(r.Output), "Do you mean the KITCHEN project?") {
		t.Fatalf("the KITCHEN call after GARDEN was filed: %+v; want its question", r)
	}
}

// Of two unclear calls made at once, the one whose review ends last does not
// replace the question of the other, also when the room spoke in between: the
// voice has been told to ask the first, and the room has not heard it yet.
func TestACallMadeBeforeTheQuestionDoesNotReplaceIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const request = "Wispr, the garden gate sticks and the kitchen tap drips. Please file two issues."
		review := make(chan struct{})
		writer := &actWriter{}
		set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			if q.Chosen == "KITCHEN" {
				<-review
			}
			return ProjectUnsure, nil
		}})
		heard := request
		call := func(id, project, title string) Result {
			args := `{"project":"` + project + `","title":"` + title + `"}`
			return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(args), SessionID: "meeting-1", Exchange: 1, Heard: request, HeardNow: func() string { return heard }})
		}
		kitchen := make(chan Result, 1)
		go func() { kitchen <- call("call-2", "KITCHEN", "The tap drips") }()
		synctest.Wait() // it is in its review
		garden := call("call-1", "GARDEN", "The gate sticks")
		heard = request + " Thanks."
		close(review)
		if out := string(garden.Output); !strings.Contains(out, "Do you mean the GARDEN project?") {
			t.Errorf("the GARDEN call: %s; want its question", out)
		}
		if out := string((<-kitchen).Output); !waitsForGarden(out) {
			t.Errorf("the KITCHEN call: %s; want it to wait for GARDEN, with no question", out)
		}
	})
}

// Two unclear issues whose calls come one after the other: a late word of the
// request between the calls is no answer to the first question, so the second
// call waits for it too. The second issue gets its own question once the first
// was filed. While the first is open, only the key files the second.
func TestALateWordBetweenTwoCallsDoesNotReplaceTheQuestion(t *testing.T) {
	const request = "Wispr, the garden gate sticks and the kitchen tap drips. Please file two issues."
	for _, tc := range []struct {
		answer string
		filed  []string
	}{{" Yes.", []string{"GARDEN"}}, {" No, leave the gate.", []string{"KITCHEN"}}} {
		t.Run(tc.answer, func(t *testing.T) {
			writer := &actWriter{}
			set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				if strings.Contains(q.Asked, q.Chosen) && q.Answer == "Yes." || strings.HasSuffix(q.Answer, "Kitchen.") && q.Chosen == "KITCHEN" {
					return ProjectNamed, nil
				}
				return ProjectUnsure, nil
			}})
			call := func(id, project, title, heard string) string {
				args := `{"project":"` + project + `","title":"` + title + `"}`
				return string(set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(args), SessionID: "meeting-1", Exchange: 1, Heard: heard}).Output)
			}
			call("call-1", "GARDEN", "The gate sticks", request)
			heard := request + " Thanks."
			for _, id := range []string{"call-2", "call-3"} {
				if out := call(id, "KITCHEN", "The tap drips", heard); !waitsForGarden(out) {
					t.Fatalf("%s, for KITCHEN with no answer yet: %s; want it to wait for GARDEN, with no question", id, out)
				}
			}
			if tc.answer == " Yes." {
				call("call-4", "GARDEN", "The gate sticks", request+tc.answer)
				if out := call("call-5", "KITCHEN", "The tap drips", heard+tc.answer); !strings.Contains(out, "Do you mean the KITCHEN project?") {
					t.Errorf("KITCHEN after GARDEN was filed: %s; want its question", out)
				}
			} else {
				if out := call("call-4", "KITCHEN", "The tap drips", heard+tc.answer); !byKeyAlone(out, "KITCHEN") {
					t.Errorf("KITCHEN after the answer %q: %s; want its key asked for, and no question", tc.answer, out)
				}
				call("call-5", "KITCHEN", "The tap drips", heard+tc.answer+" Kitchen.")
			}
			var filed []string
			for _, issue := range writer.issues {
				filed = append(filed, issue.Project)
			}
			if !slices.Equal(filed, tc.filed) {
				t.Errorf("after %q filed in %q; want %q", tc.answer, filed, tc.filed)
			}
		})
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
		{"a third", "OPS", "Wispr, open it in the Opsgenie project, the rule skips the weekend.", true},
		{"a name with a hyphen", "ZLIB", "Wispr, add it to the zlib-ng project, inflate is slow.", true},
		{"a hyphen the recorder writes otherwise", "ZLIB", "Wispr, add it to the zlib\u2011ng project, inflate is slow.", true},
		{"another form of the key", "GARDEN", "Wispr, put a ticket in the gardening project, a gate sticks.", true},
		{"an issue's key", "GARDEN", "Wispr, file one like the GARDEN-12 issue, a gate sticks.", true},
		{"the key", "SMOKE", "Wispr, put a ticket in the SMOKE project, the sensor is off.", false},
		{"the key inside a longer sentence", "SMOKE", "Wispr, so the sensor in the Smokehouse is off again, and um, could you put that in smoke, please, when you have a moment?", false},
		{"the key before a mark", "SMOKE", "Wispr, file under Smoke: the sensor is off.", false},
		{"the key's own", "SMOKE", "Wispr, put it in Smoke's project, the sensor is off.", false},
		{"the key said another way", "OPS", "Wispr, put it in operations, the rule skips the weekend.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := &actWriter{}
			set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: roomNamedIt})
			call := func(id, heard string) Result {
				return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + tc.project + `","title":"It is broken"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard})
			}
			first := call("call-1", tc.room)
			if asks := strings.Contains(string(first.Output), "Do you mean the "+tc.project+" project?"); asks != tc.asks || (len(writer.issues) == 0) != tc.asks {
				t.Fatalf("%q: %+v, writes %+v; want a question %v", tc.room, first, writer.issues, tc.asks)
			}
			if !tc.asks {
				return
			}
			// The review can take the same name in the answer for a yes too.
			again := tc.room + " No, I mean " + strings.Fields(tc.room[strings.Index(tc.room, " the ")+5:])[0] + "."
			if r := call("call-2", again); r.Status != StatusRefused || len(writer.issues) != 0 {
				t.Fatalf("%q: %+v, writes %+v; want nothing filed", again, r, writer.issues)
			}
			if r := call("call-3", again+" Yes."); r.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the yes: %+v, writes %+v; want one issue", r, writer.issues)
			}
		})
	}
}

// A longer form of a key files when the room said the key too: "The garden gate
// sticks. Gardens." is for GARDEN. It files neither project when that form is, or
// starts, another project's key: the room can mean either.
func TestALongerFormThatCanBeAnotherKeyFilesNeither(t *testing.T) {
	const said = " The garden gate sticks. Gardens."
	for name, tc := range map[string]struct {
		keys, calls []string // the projects that there are, and those that a call names
		said        string
		files       bool
	}{
		"no other key":                     {[]string{"GARDEN", "DOCS"}, []string{"GARDEN"}, said, true},
		"the form is another key":          {[]string{"GARDEN", "GARDENS"}, []string{"GARDEN", "GARDENS"}, said, false},
		"the form starts another key":      {[]string{"GARDEN", "GARDENSHED"}, []string{"GARDEN", "GARDENSHED"}, said, false},
		"another key that the form is not": {[]string{"GARDEN", "GARDENING"}, []string{"GARDEN"}, said, true},
		"a correction to the other key":    {[]string{"GARDEN", "GARDENS"}, []string{"GARDENS"}, " In garden. Hmm, no, gardens.", true},
		"the key that was corrected":       {[]string{"GARDEN", "GARDENS"}, []string{"GARDEN"}, " In garden. Hmm, no, gardens.", false},
	} {
		for _, answers := range []bool{false, true} {
			for _, project := range tc.calls {
				t.Run(fmt.Sprintf("%s, %s, an answer %v", name, project, answers), func(t *testing.T) {
					writer, unsure := &actWriter{}, answers
					set := New(&Config{Writer: writer, Store: &actStore{}, ProjectKeys: func() []string { return tc.keys }, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
						if unsure {
							unsure = false
							return ProjectUnsure, nil
						}
						return ProjectNamed, nil
					}})
					heard := "Wispr, please file it."
					call := func(id string) Result {
						return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + project + `","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard})
					}
					if answers {
						call("call-1")
					}
					heard += tc.said
					r := call("call-2")
					if filed := len(writer.issues) == 1; filed != tc.files {
						t.Errorf("filed %v; want %v: %+v", filed, tc.files, r)
					}
				})
			}
		}
	}
}

// The question about one project does not come a third time, whatever keeps the
// answers unclear. The voice then has the room say the project's key. A plain
// yes files nothing then, and the key files once.
func TestTheRoomIsAskedAboutAProjectAtMostTwice(t *testing.T) {
	const request = "Wispr, put it in the gardening project: a gate sticks."
	unsure := func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		if strings.HasSuffix(q.Answer, "Garden.") || strings.HasSuffix(q.Answer, "Yes.") {
			return ProjectNamed, nil
		}
		return ProjectUnsure, nil
	}
	for _, tc := range []struct {
		name, answer, last string
		review             func(context.Context, *ProjectQuestion) (ProjectVerdict, error)
	}{
		{"a yes with a longer word, then the key", " Yes, gardening.", " Garden.", roomNamedIt},
		{"a yes with a longer word, then a plain one, and the key", " Yes, gardening.", " Yes. Garden.", roomNamedIt},
		{"a doubt, then the key", " Hmm, well.", " Garden.", unsure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := &actWriter{}
			set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: tc.review})
			heard, calls := request, 0
			call := func() string {
				calls++
				return string(set.Run(context.Background(), Call{ID: "call-" + strconv.Itoa(calls), Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"A gate sticks"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard}).Output)
			}
			const question = "Do you mean the GARDEN project?"
			for asked := 1; asked <= 2; asked++ {
				// A second call with no answer in between is not one more question to the room.
				for range 2 {
					if out := call(); !strings.Contains(out, question) {
						t.Fatalf("after %d questions: %s; want the question", asked-1, out)
					}
				}
				heard += tc.answer
			}
			for _, more := range []string{"", tc.answer, " Yes."} {
				heard += more
				if out := call(); strings.Contains(out, question) || !strings.Contains(out, "key, GARDEN") || len(writer.issues) != 0 {
					t.Fatalf("after two answers%s: %s, writes %+v; want no question, the key and nothing filed", more, out, writer.issues)
				}
			}
			heard += tc.last
			if out := call(); len(writer.issues) != 1 {
				t.Errorf("after %q: %s, writes %+v; want one issue", tc.last, out, writer.issues)
			}
		})
	}
}

// Which question a call sends the voice to ask, with more than one unclear
// project in an exchange. The review here is sure of a yes to the question about
// its own project, and of another project that the answer names.
func TestTheNextQuestionWithSeveralUnclearProjects(t *testing.T) {
	const request, garden, kitchen, key = "Wispr, the gate sticks, the tap drips and the light is out. Please file them.", "Do you mean the GARDEN project?", "Do you mean the KITCHEN project?", "saying the project's key, GARDEN"
	const waits, kitchenKey = "at a time, and first about GARDEN", "saying the project's key, KITCHEN"
	type step struct{ project, title, said, want string }
	for name, tc := range map[string]struct {
		steps []step
		filed []string
	}{
		"a second issue in the waiting project waits too": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The light is out", " Thanks.", waits},
			{"GARDEN", "The gate sticks", " Yes.", ""},
		}, []string{"GARDEN"}},
		"a question asked twice does not come for another issue, nor again after its question": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"GARDEN", "The gate sticks", " Hmm.", garden},
			{"GARDEN", "The gate sticks", " Well.", key},
			{"KITCHEN", "The tap drips", "", kitchenKey},
			{"GARDEN", "The gate sticks", " So.", key},
			{"GARDEN", "The gate sticks", " Yes.", key},
			{"GARDEN", "The gate sticks", " Garden.", ""},
		}, []string{"GARDEN"}},
		"after two questions another issue's call does not send a third": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"GARDEN", "The gate sticks", " Hmm.", garden},
			{"KITCHEN", "The tap drips", " Well.", waits},
			{"KITCHEN", "The light is out", "", waits},
			{"GARDEN", "The gate sticks", "", key},
			{"KITCHEN", "The tap drips", "", kitchenKey},
			{"KITCHEN", "The tap drips", " Yes.", kitchenKey},
			{"KITCHEN", "The tap drips", " Kitchen.", ""},
		}, []string{"KITCHEN"}},
		"the other one is no name of the other issue's project": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", " No, but do file the other one.", kitchenKey},
			{"KITCHEN", "The tap drips", " Kitchen.", ""},
		}, []string{"KITCHEN"}},
		"the other one is no name of another project for the same issue": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The gate sticks", " No, the other one.", kitchen},
			{"KITCHEN", "The gate sticks", " Yes.", ""},
		}, []string{"KITCHEN"}},
		"a yes to the wish for a key files neither issue": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", " Hmm.", kitchenKey},
			{"KITCHEN", "The tap drips", " Yes.", kitchenKey},
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", " Kitchen.", ""},
			{"GARDEN", "The gate sticks", " Yes.", ""},
		}, []string{"KITCHEN", "GARDEN"}},
		"a yes after a project given up for one with no question left": {[]step{
			{"KITCHEN", "The tap drips", "", kitchen},
			{"KITCHEN", "The tap drips", " Hmm.", kitchen},
			{"KITCHEN", "The tap drips", " Kitchen.", ""},
			{"GARDEN", "The light is out", "", garden},
			{"KITCHEN", "The light is out", " No, kitchens.", kitchenKey},
			{"KITCHEN", "The light is out", " Yes.", kitchenKey},
			{"KITCHEN", "The light is out", " Kitchen.", ""},
		}, []string{"KITCHEN", "KITCHEN"}},
		"a yes to the question holds beside the wish for a key": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"GARDEN", "The gate sticks", " Hmm.", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", " Yes.", kitchenKey},
			{"GARDEN", "The gate sticks", "", ""},
		}, []string{"GARDEN"}},
		"with two keys to say, a yes files neither issue": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"GARDEN", "The gate sticks", " Hmm.", garden},
			{"GARDEN", "The gate sticks", " Well.", key},
			{"KITCHEN", "The tap drips", "", kitchenKey},
			{"GARDEN", "The gate sticks", " Yes.", key},
			{"KITCHEN", "The tap drips", "", kitchenKey},
			{"GARDEN", "The gate sticks", " Garden.", ""},
		}, []string{"GARDEN"}},
		"with two keys to say, in the other order": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"GARDEN", "The gate sticks", " Hmm.", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", " Well.", kitchenKey},
			{"GARDEN", "The gate sticks", "", key},
			{"GARDEN", "The gate sticks", " Yes.", key},
			{"GARDEN", "The gate sticks", " Garden.", ""},
		}, []string{"GARDEN"}},
		"a key said before the wish for another key makes a later yes no clearer": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", " The garden is cold.", kitchenKey},
			{"GARDEN", "The gate sticks", " Yes.", garden},
			{"GARDEN", "The gate sticks", " Garden.", ""},
		}, []string{"GARDEN"}},
		"a key said before another question makes a later yes no clearer": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", " Hmm.", kitchenKey},
			{"GARDEN", "The gate sticks", " The kitchen is cold.", garden},
			{"KITCHEN", "The tap drips", " Yes.", waits},
			{"GARDEN", "The gate sticks", "", ""},
		}, []string{"GARDEN"}},
		"a key said between two wishes for another key makes a later yes no clearer": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", " Hmm.", kitchenKey},
			{"KITCHEN", "The tap drips", " The garden is cold.", kitchenKey},
			{"GARDEN", "The gate sticks", " Yes.", garden},
		}, nil},
		"a key said before the wish for a third one makes a later yes no clearer": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"DOCS", "The guide is old", "", waits},
			{"KITCHEN", "The tap drips", " Hmm.", kitchenKey},
			{"DOCS", "The guide is old", " The kitchen is cold.", "saying the project's key, DOCS"},
			{"KITCHEN", "The tap drips", " Yes.", kitchenKey},
			{"GARDEN", "The gate sticks", "", garden},
		}, nil},
		"a wish for a key outlives the filing of the issue that was asked about": {[]step{
			{"GARDEN", "The light is out", "", garden},
			{"GARDEN", "The gate sticks", " Um.", garden},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", " No, in docs.", kitchenKey},
			{"DOCS", "The gate sticks", "", ""},
			{"GARDEN", "The light is out", "", key},
			{"GARDEN", "The light is out", " Yes.", key},
			{"GARDEN", "The light is out", " Garden.", ""},
		}, []string{"DOCS", "GARDEN"}},
		"another issue named in the answer leaves the question open": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"DOCS", "The guide is old", " The guide in docs.", ""},
			{"KITCHEN", "The tap drips", "", waits},
			{"KITCHEN", "The tap drips", " Yes.", kitchenKey},
			{"GARDEN", "The gate sticks", "", ""},
		}, []string{"DOCS", "GARDEN"}},
		"a filing in another project does not start the count again": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"GARDEN", "The gate sticks", " Hmm.", garden},
			{"DOCS", "The guide is old", " The guide in docs.", ""},
			{"GARDEN", "The gate sticks", "", key},
			{"GARDEN", "The gate sticks", " Garden.", ""},
		}, []string{"DOCS", "GARDEN"}},
		"a project the room gave up for another is not asked about again": {[]step{
			{"GARDEN", "The tap drips", "", garden},
			{"KITCHEN", "The tap drips", " No, kitchens.", kitchen},
			{"KITCHEN", "The tap drips", " Yes.", ""},
		}, []string{"KITCHEN"}},
		"the late end of the request does not give up the first issue": {[]step{
			{"GARDEN", "The gate sticks", "", garden},
			{"KITCHEN", "The tap drips", " The tap in kitchens.", waits},
			{"GARDEN", "The gate sticks", " Yes.", ""},
		}, []string{"GARDEN"}},
	} {
		t.Run(name, func(t *testing.T) {
			writer, heard := &actWriter{}, request
			set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				if strings.Contains(q.Asked, q.Chosen) && strings.HasSuffix(q.Answer, "Yes.") || strings.Contains(strings.ToUpper(q.Answer), q.Chosen) ||
					q.Asked == "" && strings.Contains(strings.ToUpper(q.Room), "IN "+q.Chosen) || strings.HasSuffix(q.Answer, "the other one.") { // the model says yes to that
					return ProjectNamed, nil
				}
				return ProjectUnsure, nil
			}})
			for i, st := range tc.steps {
				heard += st.said
				r := set.Run(context.Background(), Call{ID: "call-" + strconv.Itoa(i), Name: "file_issue", Args: json.RawMessage(`{"project":"` + st.project + `","title":"` + st.title + `"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard})
				out := string(r.Output)
				if (st.want == "") != (r.Status == StatusOK) || !strings.Contains(out, st.want) || strings.Contains(out, garden) && st.want != garden || strings.Contains(out, kitchen) && st.want != kitchen {
					t.Errorf("call %d, %s %q after %q: %s; want %q", i+1, st.project, st.title, st.said, out, st.want)
				}
			}
			var filed []string
			for _, issue := range writer.issues {
				filed = append(filed, issue.Project)
			}
			if !slices.Equal(filed, tc.filed) {
				t.Errorf("filed in %q; want %q", filed, tc.filed)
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
		set := New(&Config{Writer: &actWriter{}, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			if q.Chosen == "DOCS" && strings.Contains(q.Room+q.Answer, "Hmm.") || strings.Contains(q.Asked, q.Chosen) && strings.HasSuffix(q.Answer, "Yes.") {
				return ProjectNamed, nil
			}
			return ProjectUnsure, nil
		}})
		heard, last, sent := "Wispr, please file these.", "", 0
		// A yes means the project that Wispr asked about in its last turn, or
		// else the one it named there first.
		asked, meant, spoke, confirmed := "", "", false, map[string]bool{}
		var script []string
		for i, rest := 0, order; i < steps; i, rest = i+1, rest/5 {
			step := []string{"GARDEN", "KITCHEN", "DOCS", " Hmm.", " Yes."}[rest%5]
			script = append(script, step)
			if strings.HasPrefix(step, " ") {
				if step == " Yes." {
					confirmed[meant] = true
				}
				heard += step
				asked, spoke = "", false
				continue
			}
			r := set.Run(context.Background(), Call{ID: strconv.Itoa(i), Name: "file_issue", Args: json.RawMessage(`{"project":"` + step + `","title":"About ` + step + `"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard})
			out := string(r.Output)
			switch {
			case r.Status == StatusOK:
				if step != "DOCS" && !confirmed[step] {
					t.Fatalf("%q: %s is filed, and the room said no yes to that", script, step)
				}
				confirmed[step] = false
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
			if heard != last {
				sent, last = sent+1, heard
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

// The question holds in the next exchange, and so does its count.
func TestTheCountOfAQuestionHoldsInTheNextExchange(t *testing.T) {
	set := New(&Config{Writer: &actWriter{}, Store: &actStore{}, NamesProject: always(ProjectUnsure)})
	const request = "Wispr, the garden gate sticks. Please file an issue."
	for i, tc := range []struct {
		exchange int
		heard    string
		asks     bool
	}{{1, request, true}, {1, request + " Hmm.", true}, {2, "Wispr, well.", false}, {4, request, true}} {
		out := string(set.Run(context.Background(), Call{ID: strconv.Itoa(i), Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: tc.exchange, Heard: tc.heard}).Output)
		if strings.Contains(out, "Do you mean the GARDEN project?") != tc.asks {
			t.Errorf("call %d, in exchange %d: %s; want the question %v", i+1, tc.exchange, out, tc.asks)
		}
	}
}

// The room gives up GARDEN for two others at once, and the voice calls for the
// issue in both. The second call to end does not replace the question of the
// first: only GARDEN's question is given up.
func TestAProjectNamedInsteadDoesNotReplaceANewerQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const request, answer = "Wispr, the tap drips. Please file it.", " No, kitchens, or the docsite."
		set, release := heldReview(&actWriter{}, "KITCHEN", "The tap drips")
		call := func(id, project, heard string) string {
			return string(set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + project + `","title":"The tap drips"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard}).Output)
		}
		call("call-1", "GARDEN", request)
		kitchen := make(chan string, 1)
		go func() { kitchen <- call("call-2", "KITCHEN", request+answer) }()
		synctest.Wait()
		if out := call("call-3", "DOCS", request+answer); !strings.Contains(out, "Do you mean the DOCS project?") {
			t.Errorf("the DOCS call: %s; want its question", out)
		}
		close(release)
		if out := <-kitchen; !strings.Contains(out, "first about DOCS") || strings.Contains(out, "Do you mean") {
			t.Errorf("the KITCHEN call: %s; want it to wait for DOCS, with no question", out)
		}
	})
}

// A call can still be in its review when the room answers a later question.
// That yes files what the later question was about, once, and nothing else. A
// project's key files at any time.
func TestAYesFilesOnlyWhatTheLastQuestionWasAbout(t *testing.T) {
	const request = "Wispr, the gate sticks and the lamp is out. Please file them."
	type issue struct{ project, title string }
	for name, tc := range map[string]struct {
		answer    string // to the question about GARDEN and the gate
		held, now issue  // the call in review, and the one that is sent the later question
		reply     string // to that one
		filed     []string
	}{
		"another project's question": {" No, sheds.", issue{"GARDEN", "The lamp is out"}, issue{"SHED", "The gate sticks"}, " Yes.", []string{"SHED"}},
		"another, and then the key":  {" No, sheds.", issue{"GARDEN", "The lamp is out"}, issue{"SHED", "The gate sticks"}, " The lamp in garden.", []string{"GARDEN"}},
		"the same question again":    {" Hmm.", issue{"GARDEN", "The lamp is out"}, issue{"GARDEN", "The gate sticks"}, " Yes.", []string{"GARDEN"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				writer := &actWriter{}
				set, release := heldReview(writer, tc.held.project, tc.held.title)
				heard := request
				call := func(id string, is issue) string {
					return string(set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + is.project + `","title":"` + is.title + `"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard, HeardNow: func() string { return heard }}).Output)
				}
				call("call-1", issue{"GARDEN", "The gate sticks"})
				heard += tc.answer
				held := make(chan string, 1)
				go func() { held <- call("call-2", tc.held) }()
				synctest.Wait()
				if out := call("call-3", tc.now); !strings.Contains(out, "Do you mean the "+tc.now.project+" project?") {
					t.Errorf("the later call: %s; want its question", out)
				}
				heard += tc.reply
				close(release)
				first := <-held
				second := call("call-4", tc.now)
				var filed []string
				for _, is := range writer.issues {
					filed = append(filed, is.Project)
				}
				if !slices.Equal(filed, tc.filed) {
					t.Errorf("filed in %q; want %q\nthe held call: %s\nthe later one: %s", filed, tc.filed, first, second)
				}
				if tc.now.project == "GARDEN" && !strings.Contains(second, "key, GARDEN") {
					t.Errorf("after the question came twice: %s; want the key", second)
				}
			})
		})
	}
}

// The question about GARDEN is sent again after the room's yes, and then
// another call files on that yes. The question sent again is still open, so
// KITCHEN waits for it, also when the room has said something in between. The
// room's next yes files its issue, unless that is the one that was just filed.
func TestAQuestionSentAgainAfterAYesStaysOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		held  string // the issue of the call that takes the first yes
		more  string // what the room says before that call files
		filed []string
	}{
		"for another issue":                   {"The lamp is out", "", []string{"GARDEN, The lamp is out", "GARDEN, The gate sticks"}},
		"for another issue, and words":        {"The lamp is out", " Um.", []string{"GARDEN, The lamp is out", "GARDEN, The gate sticks"}},
		"for the issue then filed":            {"The gate sticks", "", []string{"GARDEN, The gate sticks"}},
		"for the issue then filed, and words": {"The gate sticks", " Um.", []string{"GARDEN, The gate sticks"}},
		"for the issue then filed, and a key": {"The gate sticks", " Garden.", []string{"GARDEN, The gate sticks"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				writer, heard, release := &actWriter{}, "Wispr, the gate sticks, the lamp is out and the tap drips. Please file them.", make(chan struct{})
				set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
					if q.Answer == "Yes." {
						<-release
					}
					if strings.Contains(q.Asked, q.Chosen) && (strings.HasSuffix(q.Answer, "Yes.") || tc.more != "" && q.Answer == "Yes. Thanks."+tc.more) {
						return ProjectNamed, nil
					}
					return ProjectUnsure, nil
				}})
				call := func(id, project, title string) string {
					c := Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + project + `","title":"` + title + `"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard}
					if tc.more != "" {
						c.HeardNow = func() string { return heard }
					}
					return string(set.Run(context.Background(), c).Output)
				}
				call("call-1", "GARDEN", "The gate sticks")
				heard += " Yes."
				held := make(chan string, 1)
				go func() { held <- call("call-2", "GARDEN", tc.held) }()
				synctest.Wait()
				heard += " Thanks."
				if out := call("call-3", "GARDEN", "The gate sticks"); !strings.Contains(out, "Do you mean the GARDEN project?") {
					t.Fatalf("the gate, after more words: %s; want its question again", out)
				}
				heard += tc.more
				close(release)
				<-held
				if out := call("call-4", "KITCHEN", "The tap drips"); !strings.Contains(out, "first about GARDEN") || strings.Contains(out, "Do you mean") {
					t.Errorf("KITCHEN: %s; want it to wait for GARDEN, with no question", out)
				}
				heard += " Yes."
				call("call-5", "KITCHEN", "The tap drips")
				call("call-6", "GARDEN", "The gate sticks")
				var filed []string
				for _, is := range writer.issues {
					filed = append(filed, is.Project+", "+is.Title)
				}
				if !slices.Equal(filed, tc.filed) {
					t.Errorf("filed %q; want %q", filed, tc.filed)
				}
			})
		})
	}
}

// Where only the project's key counts, the review gets the question that the
// voice was told to ask there. With "Do you mean the GARDEN project?" it takes
// a yes to something else for one to GARDEN, and a key said in passing makes
// that count.
func TestWhereOnlyTheKeyCountsTheReviewIsAskedForIt(t *testing.T) {
	const ask, which = "Do you mean the GARDEN project?", "Which project does the issue go in? Say the project's key."
	type step struct{ said, project, asked string } // asked: what the review gets
	for name, tc := range map[string]struct {
		steps []step
		filed []string
	}{
		"another key was asked for": {[]step{
			{"", "GARDEN", ""}, {"", "KITCHEN", ""}, {" Hmm.", "KITCHEN", ""},
			{" Yes. The garden is cold.", "GARDEN", which}, // once more asked about, since it is not clear
			{" Yes.", "GARDEN", ask},
		}, []string{"GARDEN"}},
		"this key was asked for": {[]step{
			{"", "GARDEN", ""}, {" Hmm.", "GARDEN", ask}, {" Hmm.", "GARDEN", ask},
			{" Yes. The garden is cold.", "GARDEN", which}, {" Garden.", "GARDEN", which},
		}, []string{"GARDEN"}},
		"the issue that waits, by its key": {[]step{
			{"", "KITCHEN", ""}, {"", "GARDEN", ""}, {" Hmm.", "GARDEN", ""},
			{" Yes. The garden is cold.", "GARDEN", which}, {" Garden.", "GARDEN", which},
		}, []string{"GARDEN"}},
		"no answer yet": {[]step{{"", "GARDEN", ""}, {"", "GARDEN", ask}}, nil},
		"a yes to the question, the key in passing": {[]step{
			{"", "GARDEN", ""}, {" Yes. The garden is cold.", "GARDEN", ask},
		}, []string{"GARDEN"}},
	} {
		t.Run(name, func(t *testing.T) {
			var got *ProjectQuestion
			writer, heard := &actWriter{}, "Wispr, the gate sticks and the tap drips. Please file them."
			set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				got = q
				if strings.Contains(q.Asked, q.Chosen) && strings.Contains(q.Answer, "Yes.") || strings.HasSuffix(q.Answer, "Garden.") {
					return ProjectNamed, nil
				}
				return ProjectUnsure, nil
			}})
			for i, step := range tc.steps {
				heard += step.said
				out := set.Run(context.Background(), Call{ID: "call-" + strconv.Itoa(i), Name: "file_issue", Args: json.RawMessage(`{"project":"` + step.project + `","title":"An issue for ` + step.project + `"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard}).Output
				if got.Asked != step.asked {
					t.Errorf("step %d, %s after %q: the review was asked %q; want %q\n%s", i+1, step.project, step.said, got.Asked, step.asked, out)
				}
				if last := i == len(tc.steps)-1; !last && len(writer.issues) != 0 {
					t.Fatalf("step %d, %s after %q filed: %s", i+1, step.project, step.said, out)
				}
			}
			var filed []string
			for _, is := range writer.issues {
				filed = append(filed, is.Project)
			}
			if !slices.Equal(filed, tc.filed) {
				t.Errorf("filed in %q; want %q", filed, tc.filed)
			}
		})
	}
}

// A call of an exchange that a later one has followed gets no question: the
// room's yes there came before it.
func TestALateCallOfTheExchangeBeforeSendsNoQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const request, answer = "Wispr, the gate sticks and the tap drips. Please file them.", "Wispr, yes."
		writer := &actWriter{}
		set, release := heldReview(writer, "KITCHEN", "The tap drips")
		call := func(id, project, title string, exchange int, heard string) string {
			return string(set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + project + `","title":"` + title + `"}`), SessionID: "meeting-1", Exchange: exchange, Heard: heard}).Output)
		}
		call("call-1", "GARDEN", "The gate sticks", 1, request)
		kitchen := make(chan string, 1)
		go func() { kitchen <- call("call-2", "KITCHEN", "The tap drips", 1, request) }()
		synctest.Wait()
		call("call-3", "GARDEN", "The gate sticks", 2, answer)
		close(release)
		if out := <-kitchen; !byKeyAlone(out, "KITCHEN") {
			t.Errorf("the late KITCHEN call: %s; want its key asked for, and no question", out)
		}
		call("call-4", "KITCHEN", "The tap drips", 2, answer)
		if len(writer.issues) != 1 || writer.issues[0].Project != "GARDEN" {
			t.Errorf("writes %+v; want the GARDEN issue alone", writer.issues)
		}
	})
}

// No call of the later exchange has come yet, but the room has said its yes
// there: the question would come after it. The key that the late call asks for
// instead can be what the yes is to, so it does not file the open issue either.
func TestACallThatEndsWithALaterExchangeOpenSendsNoQuestion(t *testing.T) {
	const request, question = "Wispr, the gate sticks and the tap drips. Please file them.", "Do you mean the GARDEN project?"
	for name, tc := range map[string]struct {
		open   bool // GARDEN's question is open, and the late call is KITCHEN's
		answer string
	}{
		"with no question open":                             {false, "Wispr, yes."},
		"with another project's question open":              {true, "Wispr, yes."},
		"with another project's question open, and its key": {true, "Wispr, the garden is cold. Yes."}, // the key came before the wish
	} {
		t.Run(name, func(t *testing.T) {
			writer := &actWriter{}
			set, _ := heldReview(writer, "", "")
			call := func(id, project string, exchange int, heard string, later bool) string {
				return string(set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + project + `","title":"About ` + project + `"}`), SessionID: "meeting-1", Exchange: exchange, Heard: heard, HeardNow: func() string { return heard }, HeardLater: func() (string, bool) { return "", later }}).Output)
			}
			late := "GARDEN"
			if tc.open {
				late = "KITCHEN"
				call("call-1", "GARDEN", 1, request, false)
			}
			if out := call("call-2", late, 1, request, true); !byKeyAlone(out, late) {
				t.Errorf("the late call: %s; want its key asked for, and no question", out)
			}
			if out := call("call-3", "GARDEN", 2, tc.answer, false); !strings.Contains(out, question) || len(writer.issues) != 0 {
				t.Errorf("the call of the later exchange: %s, writes %+v; want the question, and nothing filed", out, writer.issues)
			}
			if out := call("call-4", "GARDEN", 2, tc.answer+" Yes.", false); len(writer.issues) != 1 {
				t.Errorf("after a yes to that question: %s, writes %+v; want one issue", out, writer.issues)
			}
		})
	}
}

// The room can answer a question in the next exchange, so no other project gets
// one there. In the exchange after that the question has ended.
func TestAQuestionLeftOpenHoldsBackOthersInTheNextExchange(t *testing.T) {
	set, _ := heldReview(&actWriter{}, "", "")
	call := func(id, project, title string, exchange int, heard string) string {
		return string(set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + project + `","title":"` + title + `"}`), SessionID: "meeting-1", Exchange: exchange, Heard: heard}).Output)
	}
	call("call-1", "GARDEN", "The gate sticks", 1, "Wispr, the gate sticks. Please file it.")
	const request = "Wispr, the tap drips. Please file it."
	if out := call("call-2", "KITCHEN", "The tap drips", 2, request); !byKeyAlone(out, "KITCHEN") {
		t.Errorf("KITCHEN in the next exchange: %s; want its key asked for, and no question", out)
	}
	if out := call("call-3", "KITCHEN", "The tap drips", 3, request); !strings.Contains(out, "Do you mean the KITCHEN project?") {
		t.Errorf("KITCHEN in the exchange after that: %s; want its question", out)
	}
}

// A review that says no has the room asked which project it means, so in the
// answer only a key after a "no" counts, also when the review takes one before it.
// The control is the same answer to no question.
func TestANoCountsInTheAnswerToWhichProject(t *testing.T) {
	for name, tc := range map[string]struct {
		asked bool
		want  int
	}{"asked which project": {true, 0}, "asked nothing": {false, 1}} {
		t.Run(name, func(t *testing.T) {
			writer, verdict := &actWriter{}, ProjectNotNamed
			set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return verdict, nil }})
			call := func(id, project, heard string) Result {
				return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + project + `","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1, Heard: heard})
			}
			if tc.asked {
				call("call-1", "KITCHEN", "Wispr, the gate sticks. Please file it.")
			}
			verdict = ProjectNamed
			result := call("call-2", "GARDEN", "Wispr, the gate sticks. Please file it. Garden. No, docs.")
			if len(writer.issues) != tc.want {
				t.Errorf("filed %d, and the voice was told %s; want %d", len(writer.issues), result.Output, tc.want)
			}
		})
	}
}

// The words of an exchange can be forgotten, as after a pause. Then a no to the
// question can be among them, so a yes in the next exchange files nothing.
func TestAYesAfterForgottenWordsFilesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		said string
		want int
	}{"forgotten": {"", 0}, "nothing more was said": {"Wispr, the gate sticks. Please file it.", 1}} {
		t.Run(name, func(t *testing.T) {
			writer := &actWriter{}
			set, _ := heldReview(writer, "", "")
			said := "Wispr, the gate sticks. Please file it."
			call := func(id string, exchange int, heard string) Result {
				return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: exchange, Heard: heard, HeardNow: func() string {
					if exchange == 2 {
						return heard
					}
					return said
				}})
			}
			call("call-1", 1, said)
			said = tc.said
			result := call("call-2", 2, "Wispr, yes.")
			if len(writer.issues) != tc.want {
				t.Errorf("filed %d, and the voice was told %s; want %d", len(writer.issues), result.Output, tc.want)
			}
		})
	}
}

// heldReview is a unit that files with writer, whose review takes a yes for the
// project it was asked about and any word that starts with the project's key. It
// holds the call for title in project until the channel is closed.
func heldReview(writer *actWriter, project, title string) (*Set, chan struct{}) {
	release := make(chan struct{})
	return New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		if q.Chosen == project && q.Title == title {
			<-release
		}
		answer := strings.ToUpper(q.Answer)
		if strings.Contains(q.Asked, q.Chosen) && strings.HasSuffix(answer, "YES.") || strings.Contains(answer, q.Chosen) {
			return ProjectNamed, nil
		}
		return ProjectUnsure, nil
	}}), release
}

// Words that come during the second review have been read by no review. They
// are no answer to a question that the room has not been asked yet, and with
// them a yes of that review is not sure.
func TestWordsDuringTheSecondReviewFileNothing(t *testing.T) {
	const request = "Wispr, the garden gate sticks. Please file an issue."
	for name, tc := range map[string]struct {
		verdict ProjectVerdict // of both reviews of the first call
		more    string         // what the room says during the second
	}{
		"a yes to somebody else before the question": {ProjectUnsure, " The one by the shed? Yes."},
		"a correction after a yes":                   {ProjectNamed, " No, put it in kitchen."},
	} {
		t.Run(name, func(t *testing.T) {
			writer := &actWriter{}
			var heard string
			var asked []*ProjectQuestion
			set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				asked = append(asked, q)
				switch len(asked) {
				case 1:
					heard = request
					return tc.verdict, nil
				case 2:
					heard = request + tc.more
					return tc.verdict, nil
				}
				return ProjectNamed, nil
			}})
			call := func(id, atCall string) Result {
				heard = atCall
				return set.Run(context.Background(), Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1, Heard: atCall, HeardNow: func() string { return heard }})
			}
			first := call("call-1", "Wispr, the garden gate sticks. Please")
			if len(asked) != 2 || first.Status != StatusRefused || !strings.Contains(string(first.Output), "Do you mean the GARDEN project?") || len(writer.issues) != 0 {
				t.Fatalf("%d reviews, %+v, writes %+v; want two and the question", len(asked), first, writer.issues)
			}
			if again := call("call-2", request+tc.more); again.Status != StatusRefused || len(writer.issues) != 0 {
				t.Fatalf("a call before the room answered: %+v, writes %+v; want nothing filed", again, writer.issues)
			}
			if q := asked[2]; q.Answer != "" || q.Room != request+tc.more {
				t.Errorf("before the answer the review gets %+v; want every word in Room and no answer", q)
			}
			if yes := call("call-3", request+tc.more+" Yes."); yes.Status != StatusOK || len(writer.issues) != 1 {
				t.Fatalf("the yes: %+v, writes %+v; want one issue", yes, writer.issues)
			}
		})
	}
}

// The answer to "Do you mean the GARDEN project?" can name another project. The
// reviewer gets the question and the answer with the project chosen now.
func TestTheAnswerToAnUnsureProjectCanNameAnother(t *testing.T) {
	const request = "Wispr, the garden sink drips. Please file an issue."
	var asked []ProjectQuestion
	writer := &actWriter{}
	set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		asked = append(asked, *q)
		if q.Chosen == "KITCHEN" {
			return ProjectNamed, nil
		}
		return ProjectUnsure, nil
	}})
	for i, call := range []Call{
		{Args: json.RawMessage(`{"project":"GARDEN","title":"The sink drips"}`), Heard: request},
		{Args: json.RawMessage(`{"project":"KITCHEN","title":"The sink drips"}`), Heard: request + " No, kitchen."},
	} {
		call.ID, call.Name, call.SessionID, call.Exchange = fmt.Sprintf("call-%d", i), "file_issue", "meeting-1", 1
		set.Run(context.Background(), call)
	}
	if len(asked) != 2 || asked[1].Room != request || asked[1].Asked != "Do you mean the GARDEN project?" || asked[1].Answer != "No, kitchen." || asked[1].Chosen != "KITCHEN" {
		t.Fatalf("the reviewer was asked %+v; want, the second time, KITCHEN with the question about GARDEN and the answer to it", asked)
	}
	if len(writer.issues) != 1 || writer.issues[0].Project != "KITCHEN" {
		t.Fatalf("writes %+v; want one issue in KITCHEN", writer.issues)
	}
}

// With no answer from the reviewer nothing is filed, and the voice can say so.
// The other service's text is in the log alone: from "no access" the voice
// would tell the room that the project denied it.
func TestFileIssueFilesNothingWhenTheReviewFails(t *testing.T) {
	const vendor = "403: no access to this model"
	var logged []string
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{Writer: writer, Store: store,
		NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
			return ProjectNamed, errors.New(vendor)
		},
		Logf: func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }})
	result := set.Run(context.Background(), Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1})
	if result.Status != StatusError || len(writer.issues) != 0 || !strings.Contains(result.Output, "nothing was filed") || strings.Contains(result.Output, vendor) {
		t.Fatalf("result %+v, writes %+v; want an error that says that nothing was filed, without the other service's text, and no write", result, writer.issues)
	}
	if len(store.rows) != 1 || store.rows[0].Status != string(StatusError) || store.rows[0].Reason == "" || strings.Contains(store.rows[0].Reason, vendor) {
		t.Fatalf("record %+v; want one error row with a reason, without the other service's text", store.rows)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], vendor) {
		t.Fatalf("logged %q; want the other service's text once", logged)
	}
}

// The reviewer judges the room's words, the current keys, and the project and
// title that would be filed. A call the unit refuses anyway does not reach it.
func TestTheReviewerGetsWhatWouldBeFiled(t *testing.T) {
	const heard = "Wispr, file an issue in garden: the gate sticks."
	for _, tc := range []struct {
		args string
		want *ProjectQuestion // nil: not asked
	}{
		{`{"project":" garden ","title":" The gate sticks "}`, &ProjectQuestion{Room: heard, Projects: []string{"GARDEN", "KITCHEN"}, Chosen: "GARDEN", Title: "The gate sticks"}},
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
		if len(asked) != 1 || asked[0].Room != tc.want.Room || !slices.Equal(asked[0].Projects, tc.want.Projects) || asked[0].Chosen != tc.want.Chosen || asked[0].Title != tc.want.Title || asked[0].Asked != "" {
			t.Errorf("%s: the reviewer was asked %+v; want %+v", tc.args, asked, tc.want)
		}
		if len(writer.issues) != 1 || writer.issues[0].Project != tc.want.Chosen || writer.issues[0].Title != tc.want.Title {
			t.Errorf("%s: filed %+v; want the project and title that were reviewed", tc.args, writer.issues)
		}
	}
}

// The recorder's last words can come after the call. A verdict on the words so
// far is given once more when others came meanwhile, whichever it was: "in the
// garden" can go on with "shed". It is not given again for the same words with
// other capitals and points, nor a third time.
func TestAFilingIsReviewedAgainWithTheWordsThatCameMeanwhile(t *testing.T) {
	const cut, whole, longer = "Wispr, file an issue: the gate sticks. Put it", "Wispr, file an issue: the gate sticks. Put it in garden.", "Wispr, file an issue: the gate sticks. Put it in garden. Thanks."
	const early, late = "Wispr, file an issue in the garden", "Wispr, file an issue in the garden shed: the door sticks."
	for _, tc := range []struct {
		name    string
		heard   string
		now     []string // what HeardNow gives, one a call, then the last again; nil: no HeardNow
		namedIn string
		asked   []string
		status  Status
	}{
		{"the project came meanwhile", cut, []string{whole}, whole, []string{cut, whole}, StatusOK},
		{"nothing came meanwhile", cut, []string{cut}, whole, []string{cut}, StatusRefused},
		{"more comes after the second verdict", cut, []string{whole, longer}, longer, []string{cut, whole}, StatusRefused},
		{"the words are the call's alone", cut, nil, whole, []string{cut}, StatusRefused},
		{"a longer name came meanwhile", early, []string{late}, early, []string{early, late}, StatusRefused},
		{"the same words, rewritten", early, []string{"Wispr. File an issue in the Garden."}, early, []string{early}, StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			writer := &actWriter{}
			set := New(&Config{Writer: writer, Store: &actStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
				asked = append(asked, q.Room)
				if q.Room == tc.namedIn {
					return ProjectNamed, nil
				}
				return ProjectNotNamed, nil
			}})
			call := Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`), SessionID: "meeting-1", Exchange: 1, Heard: tc.heard}
			if now := tc.now; now != nil {
				call.HeardNow = func() string {
					text := now[0]
					if len(now) > 1 {
						now = now[1:]
					}
					return text
				}
			}
			result := set.Run(context.Background(), call)
			if result.Status != tc.status || (len(writer.issues) == 1) != (tc.status == StatusOK) || !slices.Equal(asked, tc.asked) {
				t.Fatalf("result %+v, writes %+v, asked about %q; want status %s after %q", result, writer.issues, asked, tc.status, tc.asked)
			}
		})
	}
}

// A pause or a press of Mute during the review files nothing.
func TestFileIssueCancelledDuringTheReviewFilesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{Writer: writer, Store: store, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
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
	answer   string
	messages []llm.Message
}

func (c *reviewClient) CompleteJSON(_ context.Context, messages []llm.Message, _ map[string]any) (json.RawMessage, error) {
	c.messages = messages
	return json.RawMessage(c.answer), nil
}

// Only a yes about a project is a yes. An answer with none of the three
// verdicts, or no answer, is an error, which files nothing.
func TestReviewProjectTakesOnlyAVerdict(t *testing.T) {
	q := &ProjectQuestion{Room: "Wispr, file an issue in garden: the gate sticks.", Projects: []string{"GARDEN"}, Chosen: "GARDEN", Title: "The gate sticks"}
	for _, tc := range []struct {
		answer string
		want   ProjectVerdict // "": an error
	}{
		{`{"evidence":"in garden","kind":"project","verdict":"yes"}`, ProjectNamed},
		{`{"evidence":"in garden","kind":"project","verdict":" Yes "}`, ProjectNamed},
		{`{"evidence":"on the garden shelf","kind":"place","verdict":"yes"}`, ProjectUnsure},
		{`{"evidence":"garden gate","kind":"project","verdict":"unsure"}`, ProjectUnsure},
		{`{"evidence":"in kitchen","kind":"project","verdict":"no"}`, ProjectNotNamed},
		{`{"evidence":"","kind":"none","verdict":"no"}`, ProjectNotNamed},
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

// The reviewer model gets instructions, and as data the room's words, the keys,
// the project and the title. After a question it also gets that question and
// the room's answer, and the same instructions with more of them: what an
// answer to it means.
func TestReviewProjectSendsTheInstructionsAndTheQuestion(t *testing.T) {
	first := ProjectQuestion{Room: "Wispr, the garden gate sticks. Please file an issue.", Projects: []string{"GARDEN", "KITCHEN"}, Chosen: "GARDEN", Title: "The gate sticks"}
	second := first
	second.Asked, second.Answer = "Do you mean the GARDEN project?", "Yes."
	instructions := make([]string, 0, 2)
	for _, q := range []ProjectQuestion{first, second} {
		client := &reviewClient{answer: `{"evidence":"","kind":"none","verdict":"no"}`}
		if _, err := ReviewProject(context.Background(), client, &q); err != nil {
			t.Fatal(err)
		}
		if len(client.messages) != 2 || client.messages[0].Role != "system" || client.messages[1].Role != "user" {
			t.Fatalf("the reviewer was sent %+v; want its instructions, then the question", client.messages)
		}
		instructions = append(instructions, client.messages[0].Content)
		var sent ProjectQuestion
		if err := json.Unmarshal([]byte(client.messages[1].Content), &sent); err != nil {
			t.Fatal(err)
		}
		if sent.Room != q.Room || sent.Chosen != q.Chosen || sent.Title != q.Title || sent.Asked != q.Asked || sent.Answer != q.Answer || !slices.Equal(sent.Projects, q.Projects) {
			t.Errorf("the reviewer was sent %+v; want %+v", sent, q)
		}
	}
	if more, same := strings.CutPrefix(instructions[1], instructions[0]); strings.TrimSpace(instructions[0]) == "" || !same || strings.TrimSpace(more) == "" {
		t.Errorf("the instructions without a question before are %q, and with one %q; want some, and the same with more", instructions[0], instructions[1])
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
