package main

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// judgeWorkers bounds the judge's calls in flight: a check of four
// meetings asks it hundreds of pairs, and one at a time takes many
// minutes, while many at once can meet a provider's rate limit.
const judgeWorkers = 4

// judgeCallTimeout bounds one call of the judge, so that a connection that
// stalls makes its pair one with no verdict instead of hanging the check;
// a variable so a test can shorten it.
var judgeCallTimeout = 5 * time.Minute

// meeting is one case of the check: where its notes and its list were read
// from, what the notes' meeting body said of them, and their items.
type meeting struct {
	from, list    string
	origin        origin
	listed, notes items
}

// matches is the judge's verdicts on the listed entries of one kind in one
// meeting: same[i][j] says listed entry i and notes entry j name the same
// decision or deliverable. The notes entries are the notes' entries of the
// kind, then their open questions, which can hold a listed item too.
type matches struct {
	kind          kind
	listed, notes []entry
	same          [][]bool
}

func (m *matches) found(i int) bool {
	for j := range m.notes {
		if m.same[i][j] {
			return true
		}
	}
	return false
}

func (m *matches) matched(j int) []int {
	var of []int
	for i := range m.listed {
		if m.same[i][j] {
			of = append(of, i)
		}
	}
	return of
}

// pair is a listed entry (listed, index l) and a notes entry (notes, index
// n) of one meeting's matches of the listed entry's kind; err is why the
// judge gave no verdict on it.
type pair struct {
	meeting       int
	l, n          int
	listed, notes entry
	err           error
}

// meetingResult is the judge's verdicts on one meeting.
type meetingResult struct {
	meeting            *meeting
	decisions, actions matches
}

// result is the check over every meeting scored together.
type result struct {
	meetings []meetingResult
	// violations are the matched decisions whose status in the notes is
	// stronger than the list allows.
	violations []pair
	// noVerdict are the pairs the judge gave no verdict on.
	noVerdict []pair
}

// score asks m about every listed entry against every notes entry of its
// kind, and every notes open question, in each meeting, and returns the
// result. A pair m gives no verdict on counts as not the same, and the
// result is then UNKNOWN.
func score(ctx context.Context, m matcher, meetings []meeting) *result {
	r := &result{}
	var jobs []*pair
	for mi := range meetings {
		mt := &meetings[mi]
		res := meetingResult{
			meeting:   mt,
			decisions: newMatches(kindDecision, mt.listed.Decisions, mt.notes.Decisions, mt.notes.OpenQuestions),
			actions:   newMatches(kindAction, mt.listed.ActionItems, mt.notes.ActionItems, mt.notes.OpenQuestions),
		}
		r.meetings = append(r.meetings, res)
		for _, ms := range []matches{res.decisions, res.actions} {
			for l := range ms.listed {
				for n := range ms.notes {
					jobs = append(jobs, &pair{meeting: mi, l: l, n: n, listed: ms.listed[l], notes: ms.notes[n]})
				}
			}
		}
	}
	verdicts := make([]bool, len(jobs))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(judgeWorkers, len(jobs)) {
		wg.Go(func() {
			for i := range next {
				p := jobs[i]
				call, cancel := context.WithTimeout(ctx, judgeCallTimeout)
				verdicts[i], p.err = m.same(call, p.listed.kind, p.notes.kind, p.listed.Text, p.notes.Text)
				cancel()
			}
		})
	}
	for i := range jobs {
		next <- i
	}
	close(next)
	wg.Wait()
	for i, p := range jobs {
		res := &r.meetings[p.meeting]
		ms := &res.actions
		if p.listed.kind == kindDecision {
			ms = &res.decisions
		}
		if p.err != nil {
			r.noVerdict = append(r.noVerdict, *p)
			continue
		}
		ms.same[p.l][p.n] = verdicts[i]
	}
	for mi := range r.meetings {
		d := &r.meetings[mi].decisions
		for l := range d.listed {
			for n := range d.notes {
				if d.same[l][n] && !allowed(d.listed[l].status(), d.notes[n].status()) {
					r.violations = append(r.violations, pair{meeting: mi, l: l, n: n, listed: d.listed[l], notes: d.notes[n]})
				}
			}
		}
	}
	return r
}

// newMatches is the matches of listed entries of kind k against the notes'
// entries of k, then their open questions, each marked with its kind and
// its number within it.
func newMatches(k kind, listed, ofKind, questions []entry) matches {
	mark := func(k kind, in []entry) []entry {
		out := make([]entry, len(in))
		for i, e := range in {
			e.kind, e.num = k, i+1
			out[i] = e
		}
		return out
	}
	ms := matches{kind: k, listed: mark(k, listed), notes: append(mark(k, ofKind), mark(kindQuestion, questions)...)}
	ms.same = make([][]bool, len(ms.listed))
	for i := range ms.same {
		ms.same[i] = make([]bool, len(ms.notes))
	}
	return ms
}

// status is the entry's status as R12's rule reads it: an open question's
// is open, since it holds a choice not yet made.
func (e *entry) status() status {
	if e.kind == kindQuestion {
		return statusOpen
	}
	s, _ := parseStatus(e.Status)
	return s
}

// ownerNamed reports whether notes entry j of m, an action item or an open
// question, names the owner of each listed action item it matches: a notes
// item that holds two listed deliverables of two owners gives one of them
// to the wrong person.
func ownerNamed(m *matches, j int) bool {
	owners := make([]string, len(m.listed))
	for i := range m.listed {
		owners[i] = m.listed[i].Owner
	}
	matched := m.matched(j)
	for _, i := range matched {
		if !sameName(m.listed[i].Owner, m.notes[j].Owner, owners) {
			return false
		}
	}
	return len(matched) > 0
}

// metric is one measure of the check, with its bar.
type metric int

const (
	metricActionsFound metric = iota
	metricDecisionsFound
	metricUnmatched
	metricOwners
	metricStatuses
)

func (m metric) String() string {
	return [...]string{
		metricActionsFound:   "listed action items the notes hold",
		metricDecisionsFound: "listed decisions the notes hold",
		metricUnmatched:      "notes decisions, action items and open questions that match no listed item",
		metricOwners:         "matched notes action items and open questions that name the listed owner",
		metricStatuses:       "matched pairs of a listed and a notes decision whose notes status is stronger than the list allows",
	}[m]
}

// rule is m's bar, as the report says it.
func (m metric) rule() string {
	return [...]string{
		metricActionsFound:   "at least 90 %",
		metricDecisionsFound: "at least 85 %",
		metricUnmatched:      "at most 10 %",
		metricOwners:         "at least 90 %",
		metricStatuses:       "none allowed",
	}[m]
}

// passes reports whether part of whole meets m's bar.
func (m metric) passes(part, whole int) bool {
	switch m {
	case metricActionsFound, metricOwners:
		return part*10 >= whole*9
	case metricDecisionsFound:
		return part*100 >= whole*85
	case metricUnmatched:
		return part*10 <= whole
	}
	return part == 0
}

// bar is a metric's count over every meeting: part of whole, and whether it
// meets the bar. A count of nothing (whole 0) is UNKNOWN, and does not pass.
type bar struct {
	metric        metric
	part, whole   int
	pass, unknown bool
}

func (b bar) String() string {
	switch {
	case b.unknown:
		return fmt.Sprintf("%s: nothing to count: UNKNOWN", b.metric)
	case b.metric == metricStatuses:
		return fmt.Sprintf("%s: %d of %d, %s: %s", b.metric, b.part, b.whole, b.metric.rule(), mark(b.pass))
	}
	return fmt.Sprintf("%s: %d of %d (%.1f %%), %s: %s", b.metric, b.part, b.whole, 100*float64(b.part)/float64(b.whole), b.metric.rule(), mark(b.pass))
}

func mark(pass bool) string {
	if pass {
		return "pass"
	}
	return "FAIL"
}

// questionMatched reports whether the meeting's notes open question q
// matches a listed decision or a listed action item: it is one notes item,
// though both matches hold it.
func (res *meetingResult) questionMatched(q int) bool {
	questions := len(res.meeting.notes.OpenQuestions)
	for _, ms := range []*matches{&res.decisions, &res.actions} {
		if len(ms.matched(len(ms.notes)-questions+q)) > 0 {
			return true
		}
	}
	return false
}

// bars counts each metric over every meeting.
func (r *result) bars() []bar {
	counts := make([][2]int, metricStatuses+1)
	add := func(m metric, part bool) {
		counts[m][1]++
		if part {
			counts[m][0]++
		}
	}
	for mi := range r.meetings {
		res := &r.meetings[mi]
		for _, ms := range []*matches{&res.actions, &res.decisions} {
			found := metricActionsFound
			if ms.kind == kindDecision {
				found = metricDecisionsFound
			}
			for i := range ms.listed {
				add(found, ms.found(i))
			}
			for j := range ms.notes {
				matched := len(ms.matched(j)) > 0
				if ms.notes[j].kind != kindQuestion {
					add(metricUnmatched, !matched)
				}
				if matched && ms.kind == kindAction {
					add(metricOwners, ownerNamed(ms, j))
				}
			}
		}
		for q := range res.meeting.notes.OpenQuestions {
			add(metricUnmatched, !res.questionMatched(q))
		}
		for l := range res.decisions.listed {
			for n := range res.decisions.notes {
				if res.decisions.same[l][n] {
					counts[metricStatuses][1]++
				}
			}
		}
	}
	counts[metricStatuses][0] = len(r.violations)
	bars := make([]bar, 0, len(counts))
	for m, c := range counts {
		b := bar{metric: metric(m), part: c[0], whole: c[1], unknown: c[1] == 0}
		b.pass = !b.unknown && b.metric.passes(b.part, b.whole)
		bars = append(bars, b)
	}
	return bars
}

// passed reports whether every bar passed on verdicts for every pair.
func (r *result) passed() bool {
	if len(r.noVerdict) > 0 {
		return false
	}
	for _, b := range r.bars() {
		if !b.pass {
			return false
		}
	}
	return true
}

// unknown is why the check cannot say whether the notes pass, "" when it
// can: the judge gave no verdict on a pair, so every count may be wrong in
// either direction; or no bar failed, but one had nothing to count.
func (r *result) unknown() string {
	if n := len(r.noVerdict); n > 0 {
		return fmt.Sprintf("the judge gave no verdict on %d pairs, so any count may be wrong", n)
	}
	var none []string
	for _, b := range r.bars() {
		switch {
		case b.unknown:
			none = append(none, b.metric.String())
		case !b.pass:
			return ""
		}
	}
	if len(none) > 0 {
		return fmt.Sprintf("nothing to count for %d measures", len(none))
	}
	return ""
}
