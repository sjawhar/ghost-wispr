package tools

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

type callNumber struct{}

// orderWriter files what it is sent in order and names each issue by its
// project. A write with a parent waits for refuse, and Dispatch refuses its
// parent then.
type orderWriter struct {
	actWriter
	mu     sync.Mutex
	filed  []string
	refuse chan struct{}
}

//nolint:gocritic // Writer takes NewIssue by value.
func (w *orderWriter) CreateIssue(_ context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	if n.Parent != "" {
		<-w.refuse
		return dispatch.Created{}, dispatch.ErrParentRefused
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.filed = append(w.filed, n.Project+"/"+n.Title)
	key := n.Project + "-" + strconv.Itoa(len(w.filed))
	return dispatch.Created{ID: key, Key: key, Link: "dispatch://" + key}, nil
}

// spoken is what Wispr says when it was told result: the question it was sent,
// or a few words on what came of the call. A call that waits for another
// question makes it say nothing.
func spoken(result Result) string {
	out := result.Output
	_, question, asks := strings.Cut(out, "Ask the room only this: ")
	switch {
	case result.Status == StatusOK:
		return "Filed."
	case asks:
		question, _, _ = strings.Cut(question, "?")
		return question + "?"
	case strings.Contains(out, "already_filed"):
		return "That is filed already."
	case strings.Contains(out, "the project's key"):
		return "Nothing was filed. Say the project's key to file it."
	case strings.Contains(out, "ask which project they mean"):
		return "Nothing was filed. Which project do you mean?"
	}
	return ""
}

// runOrder plays order, steps between bars, and returns the issues filed, in
// order, and what the voice was told after each call that ended. The steps:
//   - "SHED/gate" is a call to file the gate in SHED. Wispr says what it was
//     told when the call ends (spoken). Before it, "hold " keeps the call in its
//     review until "end N", N being its number among the calls; "gate " keeps it
//     in the review before its write, if it has one, until then; "quiet " has
//     Wispr say what it was told only at "say N"; "parent " files the issue
//     under a parent, which Dispatch refuses at "refuse", and the write goes
//     again without it.
//   - "next" opens an exchange; "delete" deletes the room's last words, "erase"
//     all of the meeting's.
//   - "Wispr: ..." is what Wispr says, "echo: ..." what the recorder took for
//     Wispr's own words, "~..." the room's interim, which its next words replace.
//   - All else is what the room says.
//
// The review makes no mistake (idealJudge).
func runOrder(t *testing.T, order string) (filed, told []string) {
	return orderRig{}.play(t, order)
}

// orderRig is what runOrder plays an order with: the project keys, the review,
// and what the room says first. Empty fields are runOrder's.
type orderRig struct {
	keys    []string
	judge   func(*ProjectQuestion) ProjectVerdict
	request string
}

func (o orderRig) play(t *testing.T, order string) (filed, told []string) {
	keys, judge, request := o.keys, o.judge, o.request
	if keys == nil {
		keys = []string{"GARDEN", "KITCHEN", "SHED", "DOCS"}
	}
	if judge == nil {
		judge = idealJudge
	}
	if request == "" {
		request = "Wispr, please file them."
	}
	synctest.Test(t, func(t *testing.T) {
		writer, m := &orderWriter{refuse: make(chan struct{})}, newMeeting()
		release, ended, results, blockAt := map[int]chan struct{}{}, map[int]chan struct{}{}, map[int]Result{}, map[int]int{}
		quiet, spokenLater := map[int]bool{}, map[int]string{}
		var mu sync.Mutex
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return keys }, RequestStands: standsToAll, NamesProject: func(ctx context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			n := ctx.Value(callNumber{}).(int)
			mu.Lock()
			at, wait := blockAt[n], release[n]
			blockAt[n] = at - 1
			mu.Unlock()
			if at == 1 {
				<-wait
			}
			return judge(q), nil
		}})
		m.room(request)
		wake := false
		say := func(words string) {
			if words != "" {
				m.wispr(words)
			}
		}
		end := func(n int) {
			if done := ended[n]; done != nil {
				mu.Lock()
				blockAt[n] = 0
				mu.Unlock()
				close(release[n])
				<-done
				delete(ended, n)
				if quiet[n] {
					spokenLater[n] = spoken(results[n])
				} else {
					say(spoken(results[n]))
				}
			}
		}
		for _, step := range strings.Split(order, "|") {
			how, call, _ := strings.Cut(step, " ")
			if !slices.Contains([]string{"hold", "gate", "quiet", "parent"}, how) {
				how, call = "", step
			}
			project, title, isCall := strings.Cut(call, "/")
			isCall = isCall && project != "" && strings.ToUpper(project) == project && !strings.Contains(project, " ")
			number, isEnd := strings.CutPrefix(step, "end ")
			later, isSay := strings.CutPrefix(step, "say ")
			switch {
			case isCall:
				if wake {
					m.room("Wispr,")
					wake = false
				}
				n := len(release) + 1
				release[n], ended[n] = make(chan struct{}), make(chan struct{})
				c := m.call(strconv.Itoa(n), project, title)
				switch how {
				case "hold":
					blockAt[n] = 1
				case "gate":
					blockAt[n] = 2
				case "quiet":
					quiet[n] = true
				case "parent":
					c.Args = []byte(`{"project":"` + project + `","title":"` + title + `","parent":"` + project + `-100"}`)
				}
				go func(done chan struct{}) {
					defer close(done)
					result := set.Run(context.WithValue(context.Background(), callNumber{}, n), c)
					mu.Lock()
					results[n] = result
					told = append(told, strconv.Itoa(n)+" "+call+": "+result.Output)
					mu.Unlock()
				}(ended[n])
				synctest.Wait()
				select {
				case <-ended[n]:
					end(n)
				default:
					if how == "" || how == "quiet" {
						end(n)
					}
				}
			case isEnd:
				n, _ := strconv.Atoi(number)
				end(n)
			case isSay:
				n, _ := strconv.Atoi(later)
				say(spokenLater[n])
			case step == "refuse":
				close(writer.refuse)
				synctest.Wait()
				for n := range ended {
					select {
					case <-ended[n]:
						end(n)
					default:
					}
				}
			case step == "next":
				m.next()
				wake = true
			case step == "delete":
				m.deleteLast()
			case step == "erase":
				m.erase()
			case strings.HasPrefix(step, "Wispr: "):
				say(strings.TrimPrefix(step, "Wispr: "))
			case strings.HasPrefix(step, "echo: "):
				m.echo(strings.TrimPrefix(step, "echo: "))
			case strings.HasPrefix(step, "~"):
				m.interimOf(strings.TrimPrefix(step, "~"))
			default:
				if wake {
					step, wake = "Wispr, "+step, false
				}
				m.room(step)
			}
		}
		for n := range ended {
			end(n)
		}
		filed = writer.filed
	})
	return filed, told
}

// What the room's words file when calls overlap and questions come again. Each
// of these orders filed something else at some point.
func TestWhatIsFiledInTheseOrders(t *testing.T) {
	for name, tc := range map[string]struct {
		order string
		filed []string
	}{
		"a yes to SHED's key, KITCHEN's question sent again before it, the lamp files after it": {
			"hold KITCHEN/tap|KITCHEN/lamp|SHED/gate|Yes.|hold KITCHEN/lamp|end 1|SHED/gate|Hmm.|SHED/gate|end 4|Yes.|KITCHEN/tap", []string{"KITCHEN/lamp"}},
		"the same, the lamp files before the key is asked for": {
			"hold KITCHEN/tap|KITCHEN/lamp|SHED/gate|Yes.|hold KITCHEN/lamp|end 1|SHED/gate|Hmm.|end 4|SHED/gate|Yes.|KITCHEN/tap", []string{"KITCHEN/lamp"}},
		// The tap's call is judged yes first, and takes the answer.
		"the same, the lamp's call from the exchange before": {
			"KITCHEN/lamp|SHED/gate|Yes.|hold KITCHEN/lamp|next|Hmm.|KITCHEN/tap|SHED/gate|Hmm.|SHED/gate|end 3|Yes.|KITCHEN/tap", []string{"KITCHEN/tap"}},
		"the same, KITCHEN in passing": {
			"hold KITCHEN/tap|KITCHEN/lamp|SHED/gate|Yes.|hold KITCHEN/lamp|end 1|SHED/gate|The kitchen is cold.|SHED/gate|end 4|Yes.|KITCHEN/tap", []string{"KITCHEN/lamp"}},
		"the same, the room says KITCHEN's key": {
			"hold KITCHEN/tap|KITCHEN/lamp|SHED/gate|Yes.|hold KITCHEN/lamp|end 1|SHED/gate|Hmm.|SHED/gate|end 4|Kitchen.|KITCHEN/tap", []string{"KITCHEN/lamp", "KITCHEN/tap"}},
		"the same, the room says SHED's key": {
			"hold KITCHEN/tap|KITCHEN/lamp|SHED/gate|Yes.|hold KITCHEN/lamp|end 1|SHED/gate|Hmm.|SHED/gate|end 4|Shed.|SHED/gate|KITCHEN/tap", []string{"KITCHEN/lamp", "SHED/gate"}},
		"two calls for an issue while another question is open": {
			"GARDEN/tap|hold KITCHEN/gate|The gate in kitchen.|KITCHEN/gate|end 2", []string{"KITCHEN/gate"}},
		"the key, and then a no": {
			"GARDEN/tap|Garden. No, docs.|GARDEN/tap|DOCS/tap", []string{"DOCS/tap"}},
		"a no while the yes is in its review": {
			"GARDEN/tap|Yes.|hold GARDEN/tap|No, docs.|end 2|DOCS/tap", []string{"DOCS/tap"}},
		"a no after the filing": {
			"GARDEN/tap|Yes.|GARDEN/tap|No, docs.|DOCS/tap", []string{"GARDEN/tap", "DOCS/tap"}},
		"a no while a call that no question was about is in its review": {
			"hold GARDEN/gate|GARDEN/tap|The gate in garden. No, docs.|end 1", nil},
		"a no in the next exchange, while the yes is in its review": {
			"GARDEN/tap|Yes.|hold GARDEN/tap|next|No, docs.|end 2", nil},
		"a no in the next exchange, with one more after it": {
			"GARDEN/tap|Yes.|hold GARDEN/tap|next|No, docs.|next|Hmm.|end 2", nil},
		"a no in the next exchange, and then the key for another issue": {
			"GARDEN/tap|Yes.|hold GARDEN/tap|next|No, docs. The lamp in garden.|end 2", nil},
		"a no after a call of the exchange before had its key asked for": {
			"hold GARDEN/gate|next|end 1|The tap in garden.|hold GARDEN/tap|No, docs.|end 2", nil},
		"a no to a key that was asked for late, two exchanges on": {
			"hold SHED/lamp|next|end 1|next|Shed.|hold SHED/lamp|No, garden.|end 2", nil},
		"the same, with a filing in another exchange between": {
			"hold GARDEN/lamp|next|GARDEN/tap|Yes.|hold GARDEN/tap|next|end 1|end 3|next|Garden.|hold GARDEN/lamp|No, docs.|end 4", []string{"GARDEN/tap"}},
		// The review held through the yes judged the words before it.
		"a yes to a key that is asked for again after a filing": {
			"GARDEN/tap|Hmm.|GARDEN/tap|Hmm.|hold GARDEN/tap|GARDEN/lamp|Yes.|end 3|Yes.|GARDEN/lamp", nil},
		"the same, the voice calls again after the yes, a key asked for": {
			"GARDEN/tap|Hmm.|GARDEN/tap|Hmm.|hold GARDEN/tap|Yes.|GARDEN/tap|end 3|GARDEN/lamp|Yes.|GARDEN/lamp", nil},
		"a second yes, to a question sent again for the issue that is filed": {
			"GARDEN/tap|hold GARDEN/tap|GARDEN/tap|Yes.|end 2|Yes.|GARDEN/lamp", []string{"GARDEN/lamp"}},
		"the same, the voice calls again after the yes, a question sent again": {
			"GARDEN/tap|hold GARDEN/tap|GARDEN/tap|Yes.|end 2|Yes.|GARDEN/tap|GARDEN/lamp", []string{"GARDEN/tap"}},
		"a yes to the question about one issue, and a call for another first": {
			"GARDEN/tap|Yes.|GARDEN/lamp|GARDEN/tap|GARDEN/lamp", []string{"GARDEN/lamp"}},
		"a yes, and a call with the title reworded": {
			"GARDEN/Page does not load|Yes.|GARDEN/The page doesn't load|GARDEN/Page does not load", []string{"GARDEN/The page doesn't load"}},
		"a yes held in its review while the voice calls again for the issue": {
			"GARDEN/gate|Yes.|hold GARDEN/lamp|Thanks.|GARDEN/gate|end 2|KITCHEN/tap|Yes.|KITCHEN/tap|GARDEN/gate", []string{"GARDEN/gate"}},
		"a yes, and two calls for other issues at once": {
			"GARDEN/tap|Yes.|gate GARDEN/lamp|GARDEN/gate|end 2", []string{"GARDEN/lamp"}},
		"a yes to the question about one issue, and the key for another": {
			"GARDEN/tap|Yes.|GARDEN/tap|The lamp in garden.|GARDEN/lamp", []string{"GARDEN/tap", "GARDEN/lamp"}},
		"a no in the next exchange, to an issue that no question was about": {
			"The tap in garden.|hold GARDEN/tap|next|No, docs.|end 1", nil},
		"the next exchange is about something else": {
			"The tap in garden.|hold GARDEN/tap|next|The lamp in docs.|end 1", []string{"GARDEN/tap"}},
		"the key, and then a no, in the exchange after the question": {
			"GARDEN/tap|next|Garden. No, docs.|GARDEN/tap", nil},
		"a no after the question, and a yes in the next exchange": {
			"GARDEN/tap|No.|next|Yes.|GARDEN/tap", nil},
		"a nope after the question, and a yes in the next exchange": {
			"GARDEN/tap|Nope.|next|Yes.|GARDEN/tap", nil},
		"not the project, and a yes in the next exchange": {
			"GARDEN/tap|No, not garden.|next|Yes.|GARDEN/tap", nil},
		"not that one, and a yes in the next exchange": {
			"GARDEN/tap|Not that one.|next|Yes.|GARDEN/tap", nil},
		"another project for it, and a yes in the next exchange": {
			"GARDEN/tap|Put it in docs.|next|Yes.|GARDEN/tap", nil},
		"a take-back, and a yes in the next exchange": {
			"GARDEN/tap|Never mind.|next|Yes.|GARDEN/tap", nil},
		"a no while the voice still has the question to say, and a yes after it": {
			"quiet GARDEN/tap|No.|say 1|Yes.|GARDEN/tap", []string{"GARDEN/tap"}},
		"a no to the project while the voice still has the question to say, then another project's question and its yes": {
			"quiet GARDEN/tap|No, not garden.|GARDEN/tap|KITCHEN/tap|Yes.|KITCHEN/tap", []string{"KITCHEN/tap"}},
		"a no while the room hears the question, and a yes in the next exchange": {
			"GARDEN/tap|echo: No.|next|Yes.|GARDEN/tap", nil},
		"a yes while the room hears the question": {
			"GARDEN/tap|echo: Yes.|GARDEN/tap", nil},
		"an interim yes that the recorder makes a no": {
			"GARDEN/tap|~Yes.|No.|GARDEN/tap|next|Yes.|GARDEN/tap", nil},
		"an interim no that the recorder makes a yes": {
			"GARDEN/tap|~No.|Yes.|GARDEN/tap", []string{"GARDEN/tap"}},
		"the room's words deleted, and a yes": {
			"GARDEN/tap|delete|next|Yes.|GARDEN/tap|Garden.|GARDEN/tap", []string{"GARDEN/tap"}},
		"a no, and a write again without the parent that Dispatch refused": {
			"The tap in garden.|parent GARDEN/tap|No.|refuse|GARDEN/tap", nil},
		"the write again without the parent": {
			"The tap in garden.|parent GARDEN/tap|refuse", []string{"GARDEN/tap"}},
		"words during the review before the write": {
			"The tap in garden.|gate GARDEN/tap|Thanks.|end 1", []string{"GARDEN/tap"}},
		"a no after the question, and the key in the next exchange": {
			"GARDEN/tap|No, docs.|next|Garden.|GARDEN/tap", []string{"GARDEN/tap"}},
		"a no before the question, and a yes in the next exchange": {
			"GARDEN/tap|No.|GARDEN/tap|next|Yes.|GARDEN/tap", nil},
		"a no that answers nothing": {
			"The lamp in garden. It gives no light.|GARDEN/lamp", []string{"GARDEN/lamp"}},
		"a yes to the question sent again, in one turn with the wish for another key": {
			"GARDEN/tap|KITCHEN/lamp|Hmm.|hold GARDEN/tap|GARDEN/tap|KITCHEN/lamp|Yes.|end 3", nil},
		"the same, the voice calls again after the yes, another key wished for": {
			"GARDEN/tap|KITCHEN/lamp|Hmm.|hold GARDEN/tap|GARDEN/tap|KITCHEN/lamp|Yes.|GARDEN/tap|end 3", []string{"GARDEN/tap"}},
		"a no to another project, and then the key": {
			"DOCS/tap|No, garden.|GARDEN/tap", []string{"GARDEN/tap"}},
		"a no, and a yes to the next question": {
			"GARDEN/tap|No.|GARDEN/tap|Yes.|GARDEN/tap", nil},
		"an unclear answer, and a yes to the next question": {
			"GARDEN/tap|Hmm.|GARDEN/tap|Yes.|GARDEN/tap", []string{"GARDEN/tap"}},
		"a longer form of the key in the answer to another project's question": {
			"The tap in kitchen.|GARDEN/lamp|No, kitchens.|KITCHEN/tap", nil},
		"one yes files one issue, also before the room answers the next question": {
			"GARDEN/tap|Yes.|GARDEN/tap|GARDEN/lamp|GARDEN/lamp", []string{"GARDEN/tap"}},
		"another issue named by its key, and the room's yes to the question it did not answer": {
			"The lamp in garden.|GARDEN/tap|quiet GARDEN/lamp|Yes.|GARDEN/tap", []string{"GARDEN/lamp", "GARDEN/tap"}},
		"a yes taken by a call for an issue filed already, and then by its own issue": {
			"The tap in garden.|GARDEN/tap|GARDEN/lamp|Yes.|GARDEN/tap|GARDEN/lamp", []string{"GARDEN/tap", "GARDEN/lamp"}},
		"two questions answered in one exchange, and a third issue in the next": {
			"KITCHEN/tap|Yes.|KITCHEN/tap|KITCHEN/lamp|Yes.|KITCHEN/lamp|next|KITCHEN/door|Yes.|KITCHEN/door", []string{"KITCHEN/tap", "KITCHEN/lamp", "KITCHEN/door"}},
		"a project asked about too often, and another that the room named": {
			"The tap in kitchen.|GARDEN/lamp|Hmm.|GARDEN/lamp|Hmm.|GARDEN/lamp|KITCHEN/tap", []string{"KITCHEN/tap"}},
		"a question for the issue sent while its write waits, and another project's question": {
			"hold GARDEN/tap|The tap in garden.|parent GARDEN/tap|end 1|refuse|KITCHEN/lamp|Yes.|KITCHEN/lamp", []string{"GARDEN/tap"}},
		"the same, the issue filed in another project": {
			"hold GARDEN/tap|The tap in kitchen.|parent KITCHEN/tap|end 1|echo: Thanks.|refuse|SHED/lamp|Yes.|SHED/lamp", []string{"KITCHEN/tap"}},
	} {
		t.Run(name, func(t *testing.T) {
			if filed, told := runOrder(t, tc.order); !slices.Equal(filed, tc.filed) {
				t.Errorf("%s\nfiled %q; want %q\n%s", tc.order, filed, tc.filed, strings.Join(told, "\n"))
			}
		})
	}
}

// A call is not in doubt of the room's yes that its own issue took: a call for
// the tap still in its review when the tap is filed is told that it is filed,
// also when the lamp has filed on a yes of its own meanwhile. That yes takes
// only the lamp's answer.
func TestAYesTakesNoAnswerThatAnotherIssueTook(t *testing.T) {
	filed, told := runOrder(t, "GARDEN/tap|Yes.|hold GARDEN/tap|GARDEN/tap|GARDEN/lamp|Yes.|GARDEN/lamp|end 2")
	if !slices.Equal(filed, []string{"GARDEN/tap", "GARDEN/lamp"}) || !strings.Contains(toldTo(told, 2), "filed already") {
		t.Errorf("filed %q; want the tap and the lamp, and the held call told that the tap is filed\n%s", filed, strings.Join(told, "\n"))
	}
}

// A question is said once Wispr speaks after it was sent. A line of Wispr's that
// was open when it was sent, and did not grow, is no sign of it: until then the
// question waits, and the call for another project gets none. With both
// questions said anyway, one yes does not file the other project's issue. The
// controls: with nothing said before the question, and with the question said.
func TestAQuestionWaitsUntilWisprSpeaksAfterIt(t *testing.T) {
	unsure := func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }
	for _, tc := range []struct {
		order string
		held  bool // KITCHEN's call gets no question while GARDEN's waits
	}{
		{"Wispr: One moment.|quiet GARDEN/gate|Thanks.|quiet KITCHEN/tap", true},
		{"quiet GARDEN/gate|Thanks.|quiet KITCHEN/tap", true},
		{"Wispr: One moment.|quiet GARDEN/gate|say 1|Thanks.|quiet KITCHEN/tap", false},
	} {
		rig := orderRig{request: "Wispr, the garden gate sticks and the kitchen tap drips. Please file two issues.", judge: unsure}
		_, told := rig.play(t, tc.order)
		kitchen := told[len(told)-1]
		if held := strings.Contains(kitchen, "one project at a time"); held != tc.held || !held && !strings.Contains(kitchen, "Do you mean the KITCHEN project?") {
			t.Errorf("%s: %s; want KITCHEN held %v", tc.order, strings.Join(told, "\n  "), tc.held)
		}
	}
	rig := orderRig{request: "Wispr, the garden gate sticks and the kitchen tap drips. Please file two issues."}
	order := "Wispr: One moment.|quiet GARDEN/gate|Thanks.|quiet KITCHEN/tap|say 1|say 2|Yes.|KITCHEN/tap|GARDEN/gate"
	if filed, told := rig.play(t, order); slices.Contains(filed, "KITCHEN/tap") {
		t.Errorf("%s: filed %q\n  %s; want no KITCHEN issue", order, filed, strings.Join(told, "\n  "))
	}
}

// kitchenHeld plays order with a review that is unsure of everything, and
// reports whether the last call, for KITCHEN, waits for the question about
// GARDEN (held), or gets its own question (asked), with what the calls were
// told.
func kitchenHeld(t *testing.T, order string) (held, asked bool, told string) {
	unsure := func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }
	_, calls := orderRig{request: "Wispr, the gate sticks and the tap drips. Please file two issues.", judge: unsure}.play(t, order)
	kitchen := calls[len(calls)-1]
	return strings.Contains(kitchen, "one project at a time"), strings.Contains(kitchen, "Do you mean the KITCHEN project?"), strings.Join(calls, "\n  ")
}

// Wispr's words since a question was sent say it only when they hold its key:
// "One moment." after the question about GARDEN was sent, and then the room's
// "Thanks.", leave it waiting, and a call for KITCHEN gets no question. The
// control: with the question said, KITCHEN gets its own.
func TestWisprsOtherWordsDoNotSayTheQuestion(t *testing.T) {
	for _, tc := range []struct {
		order string
		held  bool
	}{
		{"quiet GARDEN/gate|Wispr: One moment.|Thanks.|quiet KITCHEN/tap", true},
		{"quiet GARDEN/gate|Wispr: One moment.|say 1|Thanks.|quiet KITCHEN/tap", false},
	} {
		if held, asked, told := kitchenHeld(t, tc.order); held != tc.held || asked == tc.held {
			t.Errorf("%s: %s; want KITCHEN held %v", tc.order, told, tc.held)
		}
	}
}

// The line of Wispr's that was open when a question was sent says it only by
// the words it grew by: "Let me look at the garden project.", said before the
// question about GARDEN was sent, leaves it waiting after the room's "Thanks.",
// and a call for KITCHEN gets no question. The control: with the question said
// in the same line after it, KITCHEN gets its own.
func TestTheKeyInTheLineOpenWhenTheQuestionWasSentDoesNotSayIt(t *testing.T) {
	for _, tc := range []struct {
		order string
		held  bool
	}{
		{"Wispr: Let me look at the garden project.|quiet GARDEN/gate|Thanks.|quiet KITCHEN/tap", true},
		{"Wispr: Let me look at the garden project.|quiet GARDEN/gate|say 1|Thanks.|quiet KITCHEN/tap", false},
	} {
		if held, asked, told := kitchenHeld(t, tc.order); held != tc.held || asked == tc.held {
			t.Errorf("%s: %s; want KITCHEN held %v", tc.order, told, tc.held)
		}
	}
}
