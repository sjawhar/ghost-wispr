package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// tableJudge is the tests' judge: two entries are the same when their texts
// are equal, or when pairs holds them as (listed, notes); a pair in fail gets
// no verdict. It keeps each pair it was asked, by the listed entry's kind.
type tableJudge struct {
	pairs map[[2]string]bool
	fail  map[[2]string]bool
	mu    sync.Mutex
	asked map[kind][][2]string
}

func (j *tableJudge) same(_ context.Context, listedKind, _ kind, listed, notes string) (bool, error) {
	pair := [2]string{listed, notes}
	j.mu.Lock()
	if j.asked == nil {
		j.asked = map[kind][][2]string{}
	}
	j.asked[listedKind] = append(j.asked[listedKind], pair)
	j.mu.Unlock()
	if j.fail[pair] {
		return false, errors.New("the model answered 503 Service Unavailable")
	}
	return listed == notes || j.pairs[pair], nil
}

// stalled is a judge whose calls never answer before their context ends.
type stalled struct{}

func (stalled) same(ctx context.Context, _, _ kind, _, _ string) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// TestAStalledJudgeCallHasNoVerdict fails if a judge call that never
// answers holds the check up past judgeCallTimeout, instead of becoming a
// pair with no verdict, which makes the check UNKNOWN.
func TestAStalledJudgeCallHasNoVerdict(t *testing.T) {
	was := judgeCallTimeout
	judgeCallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { judgeCallTimeout = was })
	list := items{ActionItems: []entry{action("Map the spring beds", "Ines")}}
	done := make(chan *result, 1)
	go func() {
		done <- score(t.Context(), stalled{}, []meeting{{from: "n.json", list: "l.json", listed: list, notes: list}})
	}()
	select {
	case r := <-done:
		if len(r.noVerdict) != 1 || r.unknown() == "" || r.passed() {
			t.Errorf("%d pairs with no verdict, UNKNOWN %q, passed %v; want the one pair with no verdict and the check UNKNOWN", len(r.noVerdict), r.unknown(), r.passed())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the check still waits on a judge call that never answers")
	}
}

// crossTexts is each pair of a listed entry's text and a notes entry's
// text, sorted.
func crossTexts(listed, notes []entry) [][2]string {
	var pairs [][2]string
	for _, l := range listed {
		for _, n := range notes {
			pairs = append(pairs, [2]string{l.Text, n.Text})
		}
	}
	slices.SortFunc(pairs, comparePairs)
	return pairs
}

func comparePairs(a, b [2]string) int {
	if c := strings.Compare(a[0], b[0]); c != 0 {
		return c
	}
	return strings.Compare(a[1], b[1])
}

func decision(text, status string) entry { return entry{Text: text, Status: status} }
func action(text, owner string) entry    { return entry{Text: text, Owner: owner} }
func question(text, owner string) entry  { return entry{Text: text, Owner: owner} }

// fixtureList is testdata/list.json, read as notes-eval reads a list.
func fixtureList(t *testing.T) items {
	t.Helper()
	list, err := readList("testdata/list.json")
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// barOf is the bar of r named by its metric.
func barOf(t *testing.T, r *result, m metric) bar {
	t.Helper()
	for _, b := range r.bars() {
		if b.metric == m {
			return b
		}
	}
	t.Fatalf("no bar %v in %+v", m, r.bars())
	return bar{}
}

// TestScoreCountsEachMeasureOfTheQualityCheck fails if score, over notes
// that find some listed items, miss others, add one of their own, name a
// wrong owner and raise two statuses, does not count each measure as R12
// defines it: listed action items found (9 of 10, exactly the bar), listed
// decisions found (4 of 6), notes items that match no listed item (2 of
// 14), matched action items that name the listed owner (7 of 8: a full
// name stands for its first name, "Speaker 2" for nobody), and the two
// decisions whose status is stronger than the list allows (decided for an
// agreed direction; open for a disputed one), while a weaker status (agreed
// direction for decided) passes. One notes item that names two listed
// items finds both. Each bar must pass or fail by its count.
func TestScoreCountsEachMeasureOfTheQualityCheck(t *testing.T) {
	list := fixtureList(t)
	a, d := list.ActionItems, list.Decisions
	notes := items{
		ActionItems: []entry{
			action("Map the spring beds", "ines"),
			action("Request another water tap from the city", "Tobin R."),
			action("Look over the seed catalogues", "Speaker 2"),
			action("Check the nursery's delivery and sketch the pumpkin trellis", "Ines"),
			action("Buy a new wheelbarrow", "Marisol"),
			action(a[4].Text, a[4].Owner),
			action(a[5].Text, a[5].Owner),
			action(a[6].Text, a[6].Owner),
			action(a[7].Text, a[7].Owner),
		},
		Decisions: []entry{
			decision("The garden will put the tomatoes in the south raised beds", "decided"),
			decision(d[1].Text, "proposed"),
			decision(d[2].Text, "agreed direction"),
			decision(d[3].Text, "open"),
			decision("Hold a seed swap in May", "decided"),
		},
	}
	judge := &tableJudge{pairs: map[[2]string]bool{
		{a[0].Text, notes.ActionItems[0].Text}: true,
		{a[1].Text, notes.ActionItems[1].Text}: true,
		{a[2].Text, notes.ActionItems[2].Text}: true,
		{a[3].Text, notes.ActionItems[3].Text}: true,
		{a[9].Text, notes.ActionItems[3].Text}: true,
		{d[0].Text, notes.Decisions[0].Text}:   true,
	}}
	r := score(t.Context(), judge, []meeting{{from: "notes.json", list: "list.json", listed: list, notes: notes}})
	for k, want := range map[kind][][2]string{kindAction: crossTexts(a, notes.ActionItems), kindDecision: crossTexts(d, notes.Decisions)} {
		got := slices.Clone(judge.asked[k])
		slices.SortFunc(got, comparePairs)
		if !slices.Equal(got, want) {
			t.Errorf("the judge was asked %d %s pairs %q; want each listed entry's words against each notes entry's words, and nothing else, once: %q", len(got), k, got, want)
		}
	}
	for _, c := range []struct {
		metric      metric
		part, whole int
		pass        bool
	}{
		{metricActionsFound, 9, 10, true},
		{metricDecisionsFound, 4, 6, false},
		{metricUnmatched, 2, 14, false},
		{metricOwners, 7, 8, false},
		{metricStatuses, 2, 4, false},
	} {
		b := barOf(t, r, c.metric)
		if b.part != c.part || b.whole != c.whole || b.pass != c.pass || b.unknown {
			t.Errorf("%v: %d of %d, pass %v, unknown %v; want %d of %d, pass %v", c.metric, b.part, b.whole, b.pass, b.unknown, c.part, c.whole, c.pass)
		}
	}
	var raised []string
	for _, v := range r.violations {
		raised = append(raised, v.notes.Text+" as "+v.notes.Status+" for "+v.listed.Status)
	}
	want := []string{
		"The garden will put the tomatoes in the south raised beds as decided for agreed direction",
		d[3].Text + " as open for disputed",
	}
	if !slices.Equal(raised, want) {
		t.Errorf("the decisions whose status is too strong are %q; want %q", raised, want)
	}
	if r.passed() || r.unknown() != "" {
		t.Errorf("passed %v, unknown %q; want a failed check", r.passed(), r.unknown())
	}
}

// TestTheNegativeControlFails is the quality check's negative control: the
// list scored against a copy of itself with three items removed and one
// status raised must fail. Each half fails it alone (the removal by the
// found bars, the raise by the status bar), and the list scored against an
// exact copy of itself, the control's control, passes every bar, so the
// failure comes from the change and not from the scorer.
func TestTheNegativeControlFails(t *testing.T) {
	list := fixtureList(t)
	removed := func(in items) items {
		out := items{ActionItems: slices.Clone(in.ActionItems), Decisions: slices.Clone(in.Decisions)}
		out.ActionItems = slices.Delete(out.ActionItems, 2, 4)
		out.Decisions = slices.Delete(out.Decisions, 5, 6)
		return out
	}
	raised := func(in items) items {
		out := items{ActionItems: slices.Clone(in.ActionItems), Decisions: slices.Clone(in.Decisions)}
		out.Decisions[1].Status = "decided"
		return out
	}
	for _, c := range []struct {
		name   string
		notes  items
		pass   bool
		failed []metric
	}{
		{"three items removed and one status raised", raised(removed(list)), false, []metric{metricActionsFound, metricDecisionsFound, metricStatuses}},
		{"three items removed", removed(list), false, []metric{metricActionsFound, metricDecisionsFound}},
		{"one status raised", raised(list), false, []metric{metricStatuses}},
		{"control: an exact copy", list, true, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := score(t.Context(), &tableJudge{}, []meeting{{from: "copy.json", list: "list.json", listed: list, notes: c.notes}})
			var failed []metric
			for _, b := range r.bars() {
				if b.unknown {
					t.Errorf("%v is UNKNOWN; want a count", b.metric)
				}
				if !b.pass {
					failed = append(failed, b.metric)
				}
			}
			if r.passed() != c.pass || !slices.Equal(failed, c.failed) {
				t.Errorf("passed %v, failed bars %v; want passed %v, failed %v", r.passed(), failed, c.pass, c.failed)
			}
		})
	}
}

// TestTheBarsAreR12s fails if a bar passes below its threshold or fails at
// it: action items found at least 90 %, decisions found at least 85 %,
// notes items that match nothing at most 10 %, matched action items naming
// the listed owner at least 90 %, and no status stronger than the list
// allows. Counts are summed over the meetings scored together.
func TestTheBarsAreR12s(t *testing.T) {
	for _, c := range []struct {
		metric      metric
		part, whole int
		pass        bool
	}{
		{metricActionsFound, 9, 10, true},
		{metricActionsFound, 26, 29, false},
		{metricDecisionsFound, 17, 20, true},
		{metricDecisionsFound, 16, 19, false},
		{metricUnmatched, 1, 10, true},
		{metricUnmatched, 2, 19, false},
		{metricOwners, 9, 10, true},
		{metricOwners, 8, 9, false},
	} {
		if got := c.metric.passes(c.part, c.whole); got != c.pass {
			t.Errorf("%v at %d of %d passes %v; want %v", c.metric, c.part, c.whole, got, c.pass)
		}
	}
	list := fixtureList(t)
	two := []meeting{
		{from: "a.json", list: "a-list.json", listed: list, notes: list},
		{from: "b.json", list: "b-list.json", listed: list, notes: items{ActionItems: list.ActionItems[1:], Decisions: list.Decisions}},
	}
	r := score(t.Context(), &tableJudge{}, two)
	if b := barOf(t, r, metricActionsFound); b.part != 19 || b.whole != 20 || !b.pass {
		t.Errorf("two meetings' action items found: %d of %d, pass %v; want 19 of 20 summed, a pass", b.part, b.whole, b.pass)
	}
}

// TestACheckThatCountedNothingIsUnknown fails if a bar whose count has no
// item passes: no listed action item or decision, no notes item, no
// matched action item to read an owner of, or no matched decision to read
// a status of. Such a bar is UNKNOWN, and the check does not pass; when no
// other bar fails, the check itself is UNKNOWN, not a failure. Its control,
// lists and notes with items, passes.
func TestACheckThatCountedNothingIsUnknown(t *testing.T) {
	list := fixtureList(t)
	for _, c := range []struct {
		name          string
		listed, notes items
		unknown       []metric
		checkUnknown  bool
	}{
		{"no listed action item", items{Decisions: list.Decisions}, items{Decisions: list.Decisions}, []metric{metricActionsFound, metricOwners}, true},
		{"no listed decision", items{ActionItems: list.ActionItems}, items{ActionItems: list.ActionItems}, []metric{metricDecisionsFound, metricStatuses}, true},
		{"empty notes, so the found bars fail", list, items{}, []metric{metricUnmatched, metricOwners, metricStatuses}, false},
		{"control: lists and notes with items", list, list, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := score(t.Context(), &tableJudge{}, []meeting{{from: "n.json", list: "l.json", listed: c.listed, notes: c.notes}})
			var unknown []metric
			for _, b := range r.bars() {
				if b.unknown {
					unknown = append(unknown, b.metric)
					if b.pass {
						t.Errorf("%v is UNKNOWN and passes", b.metric)
					}
				}
			}
			if !slices.Equal(unknown, c.unknown) || r.passed() != (c.unknown == nil) || (r.unknown() != "") != c.checkUnknown {
				t.Errorf("UNKNOWN bars %v, passed %v, check UNKNOWN %q; want %v, passed %v, check UNKNOWN %v", unknown, r.passed(), r.unknown(), c.unknown, c.unknown == nil, c.checkUnknown)
			}
		})
	}
}

// TestAnOpenQuestionCanHoldAListedItem fails if a listed action item or
// decision that the notes hold as an open question is not found, as the
// spec's example meeting keeps a "who finds out" item among its open
// questions while an attendee can list it as that person's action item.
// Such an action item must name the listed owner, and one that names
// another does not; such a decision has the status open, so it may stand
// for a listed open or decided one, not a disputed one. An open question
// is one of the notes' items like any other, so one that matches no listed
// item counts against the notes, once, and notes of open questions alone
// can be counted.
func TestAnOpenQuestionCanHoldAListedItem(t *testing.T) {
	listed := items{
		ActionItems: []entry{action("Find out whether the nursery delivers seedlings", "Ines"), action("Ask the city for a second water tap", "Tobin"), action("Ask the nursery for a discount", "Tobin")},
		Decisions:   []entry{decision("Which plot gets the new pumpkin patch", "open"), decision("Replace the hand-watering rota with drip hoses", "disputed")},
	}
	notes := items{
		ActionItems: []entry{action("Ask the city for a second water tap", "Tobin")},
		Decisions:   []entry{decision("Replace the hand-watering rota with drip hoses", "disputed")},
		OpenQuestions: []entry{
			question("Does the nursery deliver seedlings?", "Ines"),
			question("Which plot should get the new pumpkin patch?", ""),
			question("Should drip hoses replace the hand-watering rota?", ""),
			question("Is the shed lock fixed?", "Marisol"),
			question("Will the nursery give us a discount?", "Marisol"),
		},
	}
	judge := &tableJudge{pairs: map[[2]string]bool{
		{listed.ActionItems[0].Text, notes.OpenQuestions[0].Text}: true,
		{listed.ActionItems[2].Text, notes.OpenQuestions[4].Text}: true,
		{listed.Decisions[0].Text, notes.OpenQuestions[1].Text}:   true,
		{listed.Decisions[1].Text, notes.OpenQuestions[2].Text}:   true,
	}}
	r := score(t.Context(), judge, []meeting{{from: "n.json", list: "l.json", listed: listed, notes: notes}})
	for _, c := range []struct {
		metric      metric
		part, whole int
	}{
		{metricActionsFound, 3, 3},
		{metricDecisionsFound, 2, 2},
		{metricUnmatched, 1, 7},
		{metricOwners, 2, 3},
		{metricStatuses, 1, 3},
	} {
		if b := barOf(t, r, c.metric); b.part != c.part || b.whole != c.whole {
			t.Errorf("%v: %d of %d; want %d of %d", c.metric, b.part, b.whole, c.part, c.whole)
		}
	}
	questionsOnly := items{OpenQuestions: notes.OpenQuestions[:3]}
	only := score(t.Context(), &tableJudge{pairs: judge.pairs}, []meeting{{from: "n.json", list: "l.json", listed: items{ActionItems: listed.ActionItems[:1], Decisions: listed.Decisions[:1]}, notes: questionsOnly}})
	if b := barOf(t, only, metricUnmatched); b.unknown || b.part != 1 || b.whole != 3 {
		t.Errorf("notes of open questions alone: unmatched %d of %d (UNKNOWN %v); want 1 of 3, the question about the drip hoses", b.part, b.whole, b.unknown)
	}
	if len(r.violations) != 1 || r.violations[0].notes.Text != notes.OpenQuestions[2].Text {
		t.Errorf("the statuses too strong are %+v; want the open question that stands for the disputed decision alone", r.violations)
	}
	if want := len(listed.ActionItems)*(len(notes.ActionItems)+len(notes.OpenQuestions)) + len(listed.Decisions)*(len(notes.Decisions)+len(notes.OpenQuestions)); len(judge.asked[kindAction])+len(judge.asked[kindDecision]) != want {
		t.Errorf("the judge was asked %d pairs; want %d, each listed entry against the notes entries of its kind and each open question", len(judge.asked[kindAction])+len(judge.asked[kindDecision]), want)
	}
}

// TestAPairWithNoVerdictMakesTheCheckUnknown fails if a pair the judge gave
// no verdict on is read as "not the same", which would score notes on a
// judgment never made: the check must be UNKNOWN, naming the pair, and not
// pass, even when every bar's count passes.
func TestAPairWithNoVerdictMakesTheCheckUnknown(t *testing.T) {
	list := fixtureList(t)
	notes := items{ActionItems: list.ActionItems, Decisions: list.Decisions}
	judge := &tableJudge{fail: map[[2]string]bool{{list.Decisions[0].Text, list.Decisions[1].Text}: true}}
	r := score(t.Context(), judge, []meeting{{from: "n.json", list: "l.json", listed: list, notes: notes}})
	if r.passed() || r.unknown() == "" || len(r.noVerdict) != 1 {
		t.Fatalf("passed %v, unknown %q, %d pairs with no verdict; want UNKNOWN for the one pair", r.passed(), r.unknown(), len(r.noVerdict))
	}
	if p := r.noVerdict[0]; p.listed.Text != list.Decisions[0].Text || p.notes.Text != list.Decisions[1].Text || p.err == nil {
		t.Errorf("the pair with no verdict is %+v; want listed decision 1 against notes decision 2, with the judge's error", p)
	}
	for _, b := range r.bars() {
		if !b.pass {
			t.Errorf("%v fails; want every count to pass, so only the missing verdict stops the check", b.metric)
		}
	}
}

// TestTheStatusRuleIsR12s fails if a notes status is allowed for a listed
// status where R12 forbids it, or forbidden where R12 allows it: for decided
// any status; for agreed direction any but decided; for proposed neither
// decided nor agreed direction; disputed, open and set aside must keep
// their status. A status that is none of R8's six is never allowed.
func TestTheStatusRuleIsR12s(t *testing.T) {
	all := []string{"decided", "agreed direction", "proposed", "disputed", "set aside", "open"}
	allowedFor := map[string][]string{
		"decided":          all,
		"agreed direction": {"agreed direction", "proposed", "disputed", "set aside", "open"},
		"proposed":         {"proposed", "disputed", "set aside", "open"},
		"disputed":         {"disputed"},
		"set aside":        {"set aside"},
		"open":             {"open"},
	}
	for _, listed := range all {
		ls, ok := parseStatus(listed)
		if !ok {
			t.Fatalf("%q is not read as a status", listed)
		}
		for _, notes := range append(slices.Clone(all), "settled", "") {
			ns, _ := parseStatus(notes)
			if got, want := allowed(ls, ns), slices.Contains(allowedFor[listed], notes); got != want {
				t.Errorf("notes %q for listed %q allowed %v; want %v", notes, listed, got, want)
			}
		}
	}
	for _, written := range []string{"Agreed Direction", " set_aside ", "agreed-direction"} {
		if _, ok := parseStatus(written); !ok {
			t.Errorf("%q is not read as a status; letter case, an underscore or a hyphen for a space should not matter", written)
		}
	}
}

// TestOwnersCompareAsNames fails if two owners are compared as anything but
// names: letter case, spacing and punctuation (an apostrophe, a period or
// a hyphen) do not matter, a first name stands for the full name it begins
// unless two listed owners of the meeting share it, and no owner matches
// only no owner. A misheard name ("Oscar" for Oskar), a speaker number, a
// last initial alone or another person's full name is another name.
func TestOwnersCompareAsNames(t *testing.T) {
	for _, c := range []struct {
		listed, notes string
		owners        []string // the meeting's listed owners; nil: listed alone
		same          bool
	}{
		{"Odile", "odile", nil, true},
		{"Lorcan", "Lorcan B.", nil, true},
		{"Lorcan B", "lorcan  b.", nil, true},
		{"Esme V.", "Esme", nil, true},
		{"Na'ima B.", "Naima B.", nil, true},
		{"Rosa-Lee T.", "Rosa Lee T.", nil, true},
		{"Rosa-Lee T.", "Rosa-Lee", nil, true},
		{"Rosa-Lee", "Rosa-Lee T.", nil, true},
		{"Lorcan B.", "Lorcan", []string{"Lorcan B.", "Odile", "Lorcan"}, true},
		{"", "", nil, true},
		{"Lorcan B.", "Lorcan", []string{"Lorcan B.", "Lorcan K."}, false},
		{"Lorcan", "Lorcan K.", []string{"Lorcan", "Lorcan B.", "Lorcan K."}, false},
		{"Lia Mara", "Liam Ara", nil, false},
		{"Oskar", "Oscar", nil, false},
		{"Lorcan", "Speaker 2", nil, false},
		{"Lorcan B.", "B.", nil, false},
		{"Lorcan B.", "Lorcan K.", nil, false},
		{"Odile", "", nil, false},
		{"", "Odile", nil, false},
	} {
		owners := c.owners
		if owners == nil {
			owners = []string{c.listed}
		}
		if got := sameName(c.listed, c.notes, owners); got != c.same {
			t.Errorf("sameName(%q, %q) among %q = %v; want %v", c.listed, c.notes, owners, got, c.same)
		}
	}
}

// TestACombinedActionItemMustNameEachOwner fails if a notes action item
// that the judge matches to two listed action items names the listed owner
// when it names the owner of only one of them: the notes then give one
// person's deliverable to another. Its control, two listed items of one
// owner, names the listed owner.
func TestACombinedActionItemMustNameEachOwner(t *testing.T) {
	notes := items{ActionItems: []entry{action("Label the seed trays and the bulb crates", "Ines")}}
	for _, c := range []struct {
		name      string
		other     string
		named     int
		passOwner bool
	}{
		{"two owners", "Tobin", 0, false},
		{"control: one owner", "Ines", 1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			listed := items{ActionItems: []entry{action("Label the seed trays", "Ines"), action("Label the bulb crates", c.other)}}
			judge := &tableJudge{pairs: map[[2]string]bool{
				{listed.ActionItems[0].Text, notes.ActionItems[0].Text}: true,
				{listed.ActionItems[1].Text, notes.ActionItems[0].Text}: true,
			}}
			r := score(t.Context(), judge, []meeting{{from: "n.json", list: "l.json", listed: listed, notes: notes}})
			if b := barOf(t, r, metricOwners); b.part != c.named || b.whole != 1 || b.pass != c.passOwner {
				t.Errorf("owners: %d of %d, pass %v; want %d of 1, pass %v", b.part, b.whole, b.pass, c.named, c.passOwner)
			}
		})
	}
}
