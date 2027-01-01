package tools

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

type callNumber struct{}

// runOrder plays order, steps between bars: "SHED/gate" is a call to file the
// gate in SHED, "hold SHED/gate" one that stays in its review until "end N", N
// being its number among the calls; "next" opens an exchange; all else is what
// the room says. It returns the issues filed, in order, and what the voice was
// told after each call that ended. The review here makes no mistake: a yes is to
// the project in the question, and a key names its project in a sentence of its
// own or after "in", not in passing.
func runOrder(t *testing.T, order string) (filed, told []string) {
	synctest.Test(t, func(t *testing.T) {
		writer, release := &actWriter{}, map[int]chan struct{}{}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN", "SHED", "DOCS"} }, NamesProject: func(ctx context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			<-release[ctx.Value(callNumber{}).(int)]
			said := q.Answer
			if q.Asked == "" {
				said = q.Room
			}
			names := regexp.MustCompile(`(?i)(^|[.,?!] *|\bin )` + q.Chosen + `s?\.`).MatchString(said)
			if names || strings.Contains(q.Asked, q.Chosen) && strings.Contains(said, "Yes") {
				return ProjectNamed, nil
			}
			return ProjectUnsure, nil
		}})
		heard, exchange, held := map[int]string{1: "Wispr, please file them."}, 1, map[int]chan struct{}{}
		end := func(n int) {
			if release[n] != nil && held[n] != nil {
				close(release[n])
				<-held[n]
				delete(held, n)
			}
		}
		for _, step := range strings.Split(order, "|") {
			call, hold := strings.CutPrefix(step, "hold ")
			project, title, isCall := strings.Cut(call, "/")
			number, isEnd := strings.CutPrefix(step, "end ")
			switch {
			case isCall:
				n, ex := len(release)+1, exchange
				release[n], held[n] = make(chan struct{}), make(chan struct{})
				c := Call{ID: strconv.Itoa(n), Name: "file_issue", Args: json.RawMessage(`{"project":"` + project + `","title":"` + title + `"}`), SessionID: "meeting-1", Exchange: ex, Heard: heard[ex], HeardNow: func() string { return heard[ex] }, HeardLater: func() (string, bool) {
					if ex == exchange {
						return "", false
					}
					var later []string
					for n := ex + 1; n <= exchange; n++ {
						later = append(later, heard[n])
					}
					return strings.Join(later, " "), true
				}}
				go func(ended chan struct{}) {
					defer close(ended)
					out := set.Run(context.WithValue(context.Background(), callNumber{}, n), c).Output
					told = append(told, strconv.Itoa(n)+" "+call+": "+out)
				}(held[n])
				synctest.Wait()
				if !hold {
					end(n)
				}
			case isEnd:
				n, _ := strconv.Atoi(number)
				end(n)
			case step == "next":
				exchange++
				heard[exchange] = "Wispr,"
			default:
				heard[exchange] += " " + step
			}
		}
		for _, is := range writer.issues {
			filed = append(filed, is.Project+"/"+is.Title)
		}
		for n := range release {
			end(n)
		}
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
		"the same, the lamp's call from the exchange before": {
			"KITCHEN/lamp|SHED/gate|Yes.|hold KITCHEN/lamp|next|Hmm.|KITCHEN/tap|SHED/gate|Hmm.|SHED/gate|end 3|Yes.|KITCHEN/tap", []string{"KITCHEN/lamp"}},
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
		"a yes to a key that is asked for again after a filing": {
			"GARDEN/tap|Hmm.|GARDEN/tap|Hmm.|hold GARDEN/tap|GARDEN/lamp|Yes.|end 3|Yes.|GARDEN/lamp", []string{"GARDEN/tap"}},
		"a second yes, to a question sent again for the issue that is filed": {
			"GARDEN/tap|hold GARDEN/tap|GARDEN/tap|Yes.|end 2|Yes.|GARDEN/lamp", []string{"GARDEN/tap"}},
		"a no in the next exchange, to an issue that no question was about": {
			"The tap in garden.|hold GARDEN/tap|next|No, docs.|end 1", nil},
		"the next exchange is about something else": {
			"The tap in garden.|hold GARDEN/tap|next|The lamp in docs.|end 1", []string{"GARDEN/tap"}},
		"the key, and then a no, in the exchange after the question": {
			"GARDEN/tap|next|Garden. No, docs.|GARDEN/tap", nil},
		"a no after the question, and a yes in the next exchange": {
			"GARDEN/tap|No.|next|Yes.|GARDEN/tap", nil},
		"a no after the question, and the key in the next exchange": {
			"GARDEN/tap|No, docs.|next|Garden.|GARDEN/tap", []string{"GARDEN/tap"}},
		"a no before the question, and a yes in the next exchange": {
			"GARDEN/tap|No.|GARDEN/tap|next|Yes.|GARDEN/tap", []string{"GARDEN/tap"}},
		"a no that answers nothing": {
			"The lamp in garden. It gives no light.|GARDEN/lamp", []string{"GARDEN/lamp"}},
		"a yes to the question sent again, in one turn with the wish for another key": {
			"GARDEN/tap|KITCHEN/lamp|Hmm.|hold GARDEN/tap|GARDEN/tap|KITCHEN/lamp|Yes.|end 3", []string{"GARDEN/tap"}},
		"a no to another project, and then the key": {
			"DOCS/tap|No, garden.|GARDEN/tap", []string{"GARDEN/tap"}},
		"a no, and a yes to the next question": {
			"GARDEN/tap|No.|GARDEN/tap|Yes.|GARDEN/tap", []string{"GARDEN/tap"}},
	} {
		t.Run(name, func(t *testing.T) {
			if filed, told := runOrder(t, tc.order); !slices.Equal(filed, tc.filed) {
				t.Errorf("%s\nfiled %q; want %q\n%s", tc.order, filed, tc.filed, strings.Join(told, "\n"))
			}
		})
	}
}
