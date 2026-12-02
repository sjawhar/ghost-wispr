package concierge

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// refusedBy is Dispatch's HTTP refusal of route, an outage (R10).
func refusedBy(route string) error {
	return &dispatch.APIError{Status: http.StatusServiceUnavailable, Code: "UNAVAILABLE", Route: route}
}

// moreOf is search_more on full, already completed or not, in a runner of
// r's exchange: its result, and whether the runner took it as an outage.
func moreOf(t *testing.T, r *rig, ctx context.Context, full *fullSearch) (map[string]any, bool) {
	t.Helper()
	run := &runner{c: r.concierge, x: &r.exchange}
	result, err := run.call(ctx, "search_more", map[string]any{"handle": run.keepSearch(full)})
	if err != nil {
		t.Fatal(err)
	}
	return result, run.unreachable
}

// TestACompletedFullSearchIsTheAnswerOfSearchMore fails if search_more on a
// full search that already completed gives anything but its result: its
// issues when it answered, or its own failure (slow, or an outage when either
// search was refused), also when the turn has only its reserve for speech
// left, where a timer of no time raced the completed search (Sol's third
// review of #225, finding 7). Each case runs 128 times, as the race is one of
// two ready channels. The controls: with time left, every case holds.
func TestACompletedFullSearchIsTheAnswerOfSearchMore(t *testing.T) {
	hits := []dispatch.SearchHit{{Kind: "issue", IssueKey: "ABC-12", Title: "Meeting voice", Score: 1}}
	for _, atReserve := range []bool{false, true} {
		for _, tc := range []struct {
			name       string
			full, kw   error
			wantIssue  string
			wantError  any
			wantOutage bool
		}{
			{"answered, keywords answered", nil, nil, "ABC-12", nil, false},
			{"answered, keywords slow", nil, errSearchSlow, "ABC-12", nil, false},
			{"answered, keywords refused", nil, refusedBy("search_keywords"), "ABC-12", nil, false},
			{"slow, keywords answered", errSearchSlow, nil, "", searchIsSlow, false},
			{"slow, keywords slow", errSearchSlow, errSearchSlow, "", searchIsSlow, false},
			{"slow, keywords refused", errSearchSlow, refusedBy("search_keywords"), "", cannotReachDispatch, true},
			{"refused, keywords answered", refusedBy("search"), nil, "", cannotReachDispatch, true},
			{"refused, keywords refused", refusedBy("search"), refusedBy("search_keywords"), "", cannotReachDispatch, true},
		} {
			name := "control: with time left, " + tc.name
			if atReserve {
				name = "at the reserve, " + tc.name
			}
			t.Run(name, func(t *testing.T) {
				r := newRig(t)
				r.concierge.searchMoreWait = time.Second
				ctx := context.Background()
				if atReserve {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, wordsMargin/2)
					defer cancel()
				}
				full := &fullSearch{done: make(chan struct{}), err: tc.full, kwErr: tc.kw}
				if tc.full == nil {
					full.hits = hits
				}
				close(full.done)
				wrong := 0
				var last map[string]any
				for range 128 {
					result, outage := moreOf(t, r, ctx, full)
					issues, _ := result["issues"].([]map[string]any)
					issue := ""
					if len(issues) > 0 {
						issue, _ = issues[0]["key"].(string)
					}
					if issue != tc.wantIssue || result["error"] != tc.wantError || outage != tc.wantOutage {
						wrong++
						last = result
					}
				}
				if wrong > 0 {
					t.Fatalf("search_more lost the completed search's result %d of 128 times, e.g. %v; want issue %q, error %v, outage %v", wrong, last, tc.wantIssue, tc.wantError, tc.wantOutage)
				}
			})
		}
	}
}

// TestAKnownFullRefusalWinsOverAKeywordDecodeFailure fails if a full search
// Dispatch refused (HTTP 503) is reported as a failure on the recorder when
// the keyword search beside it failed otherwise, as on a reply it could not
// decode: a known refusal is an outage (R10; Sol's third review of #225,
// finding 8). The control: a keyword refusal with the full search slow is an
// outage too.
func TestAKnownFullRefusalWinsOverAKeywordDecodeFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		full, kw error
	}{
		{"control: the keywords refused, the full search slow", errSearchSlow, refusedBy("search_keywords")},
		{"the full search refused, the keywords undecodable", refusedBy("search"), errors.New("decode keyword matches: unexpected end of JSON input")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			full := &fullSearch{done: make(chan struct{}), err: tc.full, kwErr: tc.kw}
			close(full.done)
			if result, outage := moreOf(t, r, context.Background(), full); result["error"] != cannotReachDispatch || !outage {
				t.Fatalf("search_more = %v, outage %v; want %q, an outage", result, outage, cannotReachDispatch)
			}
		})
	}
}

// TestOnlyTheFullSearchSlowIsNoNoIssue (R6, R10): the keyword search
// answered with nothing and the full search ran past its bound. The search
// found nothing in its time; Dispatch did not answer that it has no such
// issue, and it is no outage. It fails on main (c57adc3), which says "I
// found no issue for that. What is its key?", unless the model is told the
// issues are the keyword matches alone, with no error.
func TestOnlyTheFullSearchSlowIsNoNoIssue(t *testing.T) {
	r := newRig(t)
	r.concierge.searchBound = 200 * time.Millisecond
	r.records.kwHits = nil
	r.records.hits = []dispatch.SearchHit{}
	r.records.searchDelay = time.Hour
	result := r.run(t, "search_issues", map[string]string{"query": "realtime voice"})
	if result["error"] != nil || outOfReach(result) || result["by"] != "keywords" {
		t.Fatalf("search_issues = %v; want the keyword matches, no error", result)
	}
}

// TestADispatchThatFailsASearchIsAnOutage (R10): a search Dispatch refused,
// not one that ran past its bound, is Dispatch out of reach, for the error
// sound: the keyword search refused (503) with the full search slow. It
// fails on main, which says "I found no issue for that. What is its key?"
// with no error.
func TestADispatchThatFailsASearchIsAnOutage(t *testing.T) {
	r := newRig(t)
	r.concierge.searchBound = 200 * time.Millisecond
	r.records.kwErr = &dispatch.APIError{Status: 503, Code: "UNAVAILABLE", Route: "search"}
	r.records.searchDelay = time.Hour
	if result := r.run(t, "search_issues", map[string]string{"query": "realtime voice"}); result["error"] != cannotReachDispatch {
		t.Fatalf("search_issues = %v; want %q", result, cannotReachDispatch)
	}
}

// TestAModelsSlowSearchIsToldSo (R6, R10): a search the model asks for that
// finds nothing in its time tells the model that Dispatch's search is slow,
// so the model says what is true. It fails on main, whose answer says only
// that the search took too long.
func TestAModelsSlowSearchIsToldSo(t *testing.T) {
	r := newRig(t)
	r.concierge.keywordBound, r.concierge.searchBound = 200*time.Millisecond, 200*time.Millisecond
	r.records.kwDelay, r.records.searchDelay = time.Hour, time.Hour
	result := r.run(t, "search_issues", map[string]string{"query": "realtime voice"})
	if note, _ := result["note"].(string); !strings.HasPrefix(note, searchIsSlow) || result["error"] != nil {
		t.Fatalf("search_issues = %v; want no error and a note that begins %q", result, searchIsSlow)
	}
}

// TestAKeywordRefusalOutlivesTheHandle fails if Dispatch's refusal of the
// keyword search is forgotten once search_issues gave a handle for the full
// search: when the full search then fails or runs past its bound, the
// refusal is the answer, an outage (R10), not a slow search (Sol's second
// review of #225, finding 7). The controls: a full search that answers is
// the answer, and a slow one after keyword matches is slow.
func TestAKeywordRefusalOutlivesTheHandle(t *testing.T) {
	refused := &dispatch.APIError{Status: 503, Code: "UNAVAILABLE", Route: "search"}
	for _, tc := range []struct {
		name      string
		kwErr     error
		fullSlow  bool
		want      string // search_more's error, "" for issues
		wantOther string // an outcome the result must not be
	}{
		{"control: the full search answers", refused, false, "", ""},
		{"control: keyword matches, then a slow full search", nil, true, searchIsSlow, cannotReachDispatch},
		{"the keywords refused, then a slow full search", refused, true, cannotReachDispatch, searchIsSlow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.concierge.searchWait, r.concierge.searchBound = 10*time.Millisecond, 300*time.Millisecond
			r.records.hits = []dispatch.SearchHit{{Kind: "issue", IssueKey: "ABC-12", Title: "Realtime voice", Score: 1}}
			r.records.kwHits, r.records.kwErr = nil, tc.kwErr
			r.records.searchDelay = 100 * time.Millisecond
			if tc.fullSlow {
				r.records.searchDelay = time.Hour
			}
			run := r.concierge.tools(&r.exchange)
			first, err := run.call(context.Background(), "search_issues", map[string]any{"query": "realtime voice"})
			if err != nil {
				t.Fatal(err)
			}
			handle, _ := first["more"].(string)
			if handle == "" || outOfReach(first) {
				t.Fatalf("control: search_issues = %v; want a handle for the full search, and no outage yet", first)
			}
			last, err := run.call(context.Background(), "search_more", map[string]any{"handle": handle})
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.want == "" && (last["error"] != nil || len(last["issues"].([]map[string]any)) != 1):
				t.Errorf("search_more = %v; want the full search's issue", last)
			case tc.want != "" && last["error"] != tc.want:
				t.Errorf("search_more = %v; want the error %q, not %q", last, tc.want, tc.wantOther)
			}
			if outage := run.outOfReach(); outage != (tc.want == cannotReachDispatch) {
				t.Errorf("the run's outage = %v, want %v", outage, tc.want == cannotReachDispatch)
			}
		})
	}
}

// keywordsHeldBack is Dispatch whose keyword search waits until release
// closes, once it has begun (started), and whose full search reports when
// it returned (fullDone).
type keywordsHeldBack struct {
	Records
	started, fullDone, release chan struct{}
}

func (f *keywordsHeldBack) Search(ctx context.Context, query string, limit int) ([]dispatch.SearchHit, error) {
	hits, err := f.Records.Search(ctx, query, limit)
	close(f.fullDone)
	return hits, err
}

func (f *keywordsHeldBack) SearchKeywords(ctx context.Context, _ string, _ int) ([]dispatch.SearchHit, error) {
	close(f.started)
	select {
	case <-f.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TestAFullSearchThatAnsweredDoesNotWaitForTheKeywords fails if a full
// search that answered before searchWait waits for a slower keyword search,
// whose own bound is longer (Sol's first review of #225, finding 11): the
// two run at once, and the full search's issues are the answer at once. The
// controls: both searches ran, and the full one returned.
func TestAFullSearchThatAnsweredDoesNotWaitForTheKeywords(t *testing.T) {
	r := newRig(t)
	r.records.hits = []dispatch.SearchHit{{Kind: "issue", IssueKey: "ABC-12", Title: "Build image", Score: 1}}
	held := &keywordsHeldBack{Records: r.records, started: make(chan struct{}), fullDone: make(chan struct{}), release: make(chan struct{})}
	defer close(held.release)
	r.concierge.records = held
	r.concierge.searchWait, r.concierge.keywordBound = 10*time.Millisecond, 5*time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		value map[string]any
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := r.concierge.tools(&r.exchange).searchIssues(ctx, "build image")
		done <- result{value, err}
	}()
	for what, ch := range map[string]chan struct{}{"the keyword search began": held.started, "the full search returned": held.fullDone} {
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("control: %s never", what)
		}
	}
	select {
	case got := <-done:
		if issues, _ := got.value["issues"].([]map[string]any); got.err != nil || len(issues) != 1 || got.value["by"] != nil {
			t.Fatalf("search_issues = %v, %v; want the full search's one issue", got.value, got.err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("the full search's answer waits for the keyword search")
	}
}
