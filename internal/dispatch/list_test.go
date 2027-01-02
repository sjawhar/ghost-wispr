package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

// TestEveryListIsReadAsProductionAnswersIt reads answers recorded from
// production, with their words and names replaced. The same answer without its
// list is an error: read as an empty list, it would tell the room that there
// is nothing.
func TestEveryListIsReadAsProductionAnswersIt(t *testing.T) {
	ctx := context.Background()
	const architect, implementer, reviewer = "00000000-0000-7000-8000-000000000003", "00000000-0000-7000-8000-000000000004", "00000000-0000-7000-8000-000000000005"
	for _, tc := range []struct {
		name, path, recorded, list string
		read                       func(*Client) (any, error)
		want                       any
	}{
		{
			"Projects", "/api/v2/projects", "projects", "items",
			func(c *Client) (any, error) { return c.Projects(ctx) },
			[]string{"P1", "P2"},
		},
		{
			"People", "/api/v2/people", "people", "items",
			func(c *Client) (any, error) { return c.People(ctx, "person-") },
			[]Person{{Name: "Ada Park", Email: "person-1@example.test"}, {Name: "Ben Ode", Email: "person-2@example.test"}, {Email: "person-3@example.test"}},
		},
		{
			"Search", "/api/v2/search", "search", "items",
			func(c *Client) (any, error) { return c.Search(ctx, "words", 5) },
			[]SearchHit{
				{Kind: "issue", IssueKey: "ABC-1", Title: "text 1", Status: "in_progress", Snippet: "the words 2", Href: "/issues/ABC-1/comments/c-1", Score: 0.032266459495966696},
				{Kind: "document", IssueKey: "ABC-1", Title: "text 1", Status: "in_progress", Document: "notes-md", Snippet: "the words 2", Href: "/issues/ABC-1/comments/c-2", Score: 0.032266458495966696},
			},
		},
		{
			"RoleHolders", "/api/v2/issues/ABC-1/runs", "runs", "holders",
			func(c *Client) (any, error) { return c.RoleHolders(ctx, "ABC-1") },
			[]RoleHolder{{Role: "architect", Session: architect}, {Role: "implementer", Session: implementer}, {Role: "reviewer", Session: reviewer}},
		},
		{
			"documents of an issue", "/api/v2/artifacts?issue=ABC-1", "artifacts", "items",
			func(c *Client) (any, error) {
				return c.documentText(ctx, &reference{issue: "ABC-1", slug: "plan-md"}, "")
			},
			"# Plan\n\nA café note.\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorded, err := os.ReadFile("testdata/v2/" + tc.recorded + ".json")
			if err != nil {
				t.Fatal(err)
			}
			fake, client := newFakeDispatch(t)
			fake.answer(tc.path, string(recorded))
			if got, err := tc.read(client); err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("read = %+v, %v; want %+v", got, err, tc.want)
			}
			var answer map[string]json.RawMessage
			if err := json.Unmarshal(recorded, &answer); err != nil {
				t.Fatal(err)
			}
			for form, change := range map[string]func(){
				"null":   func() { answer[tc.list] = json.RawMessage("null") },
				"absent": func() { delete(answer, tc.list) },
			} {
				change()
				body, err := json.Marshal(answer)
				if err != nil {
					t.Fatal(err)
				}
				fake.answer(tc.path, string(body))
				if got, err := tc.read(client); err == nil {
					t.Errorf("read of an answer whose %s is %s = %+v, want an error", tc.list, form, got)
				}
			}
		})
	}
}

// paged answers the list at path in pages. It has n rows, which member names.
// place is the query key of a page's place: page_token for a list that gives
// the address of its next page, offset for one that gives its total alone.
func paged(fake *fakeDispatch, path, member string, n int, place string) {
	fake.routes[path] = func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		limit, _ := strconv.Atoi(query.Get("limit"))
		from, _ := strconv.Atoi(query.Get(place))
		rows := []map[string]any{}
		for i := from; i < min(from+limit, n); i++ {
			rows = append(rows, map[string]any{member: fmt.Sprintf("p%d@example.test", i), "name": nil})
		}
		answer := map[string]any{"items": rows, "total": n}
		if place == "page_token" {
			answer["next"] = nil
			if from+limit < n {
				answer["next"] = fmt.Sprintf("%s?limit=%d&page_token=%d", path, limit, from+limit)
			}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}
}

// TestAWholeListIsReadToItsEnd fails if a read of a whole list stops at a
// page that Dispatch says has others after it, by total or by next.
func TestAWholeListIsReadToItsEnd(t *testing.T) {
	fake, client := newFakeDispatch(t)
	paged(fake, "/api/v2/projects", "key", 450, "offset")
	paged(fake, "/api/v2/people", "email", 450, "page_token")
	if projects, err := client.Projects(context.Background()); err != nil || len(projects) != 450 || projects[449] != "p449@example.test" {
		t.Errorf("Projects = %d of them, %v; want all 450", len(projects), err)
	}
	if people, err := client.People(context.Background(), "@example.test"); err != nil || len(people) != 0 {
		t.Errorf("control: a domain alone matches nobody with no name: %d, %v", len(people), err)
	}
	if people, err := client.People(context.Background(), "p449@example.test"); err != nil || len(people) != 1 {
		t.Errorf("People of the last one = %+v, %v; want that one person", people, err)
	}
	for path, reads := range map[string]int{"/api/v2/projects": 1, "/api/v2/people": 2} {
		requests := fake.requestsTo(path)
		if len(requests) != 3*reads {
			t.Errorf("%d requests to %s for %d reads of 450 rows, want three each", len(requests), path, reads)
		}
		if got := requests[0].URL.RawQuery; got != "limit=200" {
			t.Errorf("the first request to %s = %q, want limit=200 alone", path, got)
		}
	}
}

// TestAListKeepsOneRowOfEachKey: a row that comes onto the list as it is read
// moves the last row of a page to the next one, where it stands again.
func TestAListKeepsOneRowOfEachKey(t *testing.T) {
	pages := map[string]string{
		"/api/v2/things?limit=2":          `{"items":["a","b"],"total":3}`,
		"/api/v2/things?limit=2&offset=2": `{"items":["b","c"],"total":4}`,
	}
	rows, err := ReadList(context.Background(), "/api/v2/things?limit=2", func(row *string) string { return *row }, pageOf(pages))
	if err != nil || !reflect.DeepEqual(rows, []string{"a", "b", "c"}) {
		t.Errorf("rows = %q, %v; want a, b and c once", rows, err)
	}
}

// TestAListWithoutAQueryIsReadToItsEnd: the index of routes is asked for with
// no query.
func TestAListWithoutAQueryIsReadToItsEnd(t *testing.T) {
	pages := map[string]string{
		"/api/v2":          `{"items":["a","b"],"total":3}`,
		"/api/v2?offset=2": `{"items":["c"],"total":3}`,
	}
	rows, err := ReadList(context.Background(), "/api/v2", func(row *string) string { return *row }, pageOf(pages))
	if err != nil || !reflect.DeepEqual(rows, []string{"a", "b", "c"}) {
		t.Errorf("rows = %q, %v; want a, b and c", rows, err)
	}
}

// pageOf reads the answers in pages by their address.
func pageOf(pages map[string]string) func(context.Context, string, any) error {
	return func(_ context.Context, path string, into any) error {
		body, ok := pages[path]
		if !ok {
			return fmt.Errorf("no page at %s", path)
		}
		return json.Unmarshal([]byte(body), into)
	}
}

// TestAListThatCannotBeReadWholeIsAnError: each of these answers would
// otherwise pass as a shorter list than Dispatch holds.
func TestAListThatCannotBeReadWholeIsAnError(t *testing.T) {
	const first = "/api/v2/things?limit=2"
	for name, pages := range map[string]map[string]string{
		"no list":                        {first: `{"total":0}`},
		"neither total nor next":         {first: `{"items":["a"]}`},
		"an empty page before the total": {first: `{"items":["a","b"],"total":5}`, first + "&offset=2": `{"items":[],"total":5}`},
		"a page that fails":              {first: `{"items":["a","b"],"total":5}`},
		"a next that is no text":         {first: `{"items":["a","b"],"total":5,"next":7}`},
		"a next with no end":             {first: `{"items":["a","b"],"total":5,"next":"` + first + `"}`},
	} {
		if rows, err := ReadList(context.Background(), first, func(row *string) string { return *row }, pageOf(pages)); err == nil {
			t.Errorf("%s: rows = %q, want an error", name, rows)
		}
	}
}

// TestAListByKeyGoesOnFromTheLastKey: the walk ends at the page that is not
// full, whatever the total says, and no row is missed when one of an earlier
// page leaves.
func TestAListByKeyGoesOnFromTheLastKey(t *testing.T) {
	full := make([]string, pageRows)
	for i := range full {
		full[i] = fmt.Sprintf("k%03d", i)
	}
	encoded, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	const first = "/api/v2/things?limit=200"
	pages := map[string]string{
		first:                 `{"items":` + string(encoded) + `,"total":202}`,
		first + "&after=k199": `{"items":["k200","k201"],"total":203}`,
	}
	rows, err := ReadListByKey(context.Background(), "/api/v2/things", func(row *string) string { return *row }, pageOf(pages))
	if err != nil || !reflect.DeepEqual(rows, append(full, "k200", "k201")) {
		t.Errorf("%d rows, %v; want all 202", len(rows), err)
	}
	pages[first] = `{"items":[],"total":0}`
	if rows, err := ReadListByKey(context.Background(), "/api/v2/things", func(row *string) string { return *row }, pageOf(pages)); err != nil || len(rows) != 0 {
		t.Errorf("an empty list = %q, %v", rows, err)
	}
}

// TestAWalkEnds: each page that comes late enough could make a list take
// minutes, and a caller waits for the whole list.
func TestAWalkEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		slow := func(ctx context.Context, _ string, into any) error {
			select {
			case <-time.After(15 * time.Second):
				return json.Unmarshal([]byte(`{"items":["a"],"next":"/api/v2/things?page_token=1"}`), into)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		_, err := ReadList(t.Context(), "/api/v2/things", func(row *string) string { return *row }, slow)
		if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took > 20*time.Second {
			t.Errorf("the walk took %s and gave %v, want its end after 20 s", took, err)
		}
	})
}

// TestAnEmptyPageWithANextIsNotTheEnd: with next, only null ends a list.
func TestAnEmptyPageWithANextIsNotTheEnd(t *testing.T) {
	pages := map[string]string{
		"/api/v2/things?limit=2":               `{"items":[],"total":9,"next":"/api/v2/things?limit=2&page_token=t1"}`,
		"/api/v2/things?limit=2&page_token=t1": `{"items":["a"],"total":9,"next":null}`,
	}
	rows, err := ReadList(context.Background(), "/api/v2/things?limit=2", func(row *string) string { return *row }, pageOf(pages))
	if err != nil || !reflect.DeepEqual(rows, []string{"a"}) {
		t.Errorf("rows = %q, %v; want a", rows, err)
	}
}

// TestAnIssueWithoutAMemberItWasAskedForIsAnError: Dispatch answers each of
// these members only to an include that names it, so a member that is not
// there says nothing: read as none, the voice would say that an issue has no
// open asks.
func TestAnIssueWithoutAMemberItWasAskedForIsAnError(t *testing.T) {
	for member, none := range optional {
		if none == "" {
			continue
		}
		t.Run(member, func(t *testing.T) {
			fake, client := newFakeDispatch(t)
			fake.answer("/api/v2/comments?issue=ABC-1", `{"items":[],"total":0}`)
			fake.documents("/api/v2/artifacts?issue=ABC-1")
			issue := map[string]json.RawMessage{"key": json.RawMessage(`"ABC-1"`), "title": json.RawMessage(`"Voice work"`)}
			for other, none := range optional {
				if other != member && none != "" {
					issue[other] = json.RawMessage(none)
				}
			}
			body, err := json.Marshal(issue)
			if err != nil {
				t.Fatal(err)
			}
			issue[member] = json.RawMessage("null")
			null, err := json.Marshal(issue)
			if err != nil {
				t.Fatal(err)
			}
			for _, answer := range [][]byte{body, null} {
				fake.answer("/api/v2/issues/ABC-1", string(answer))
				if item, err := client.Read(context.Background(), "dispatch://ABC-1"); err == nil {
					t.Errorf("Read of %s = %+v, want an error", answer, item)
				}
			}
			if _, err := client.Issue(context.Background(), "ABC-1"); err != nil {
				t.Errorf("Issue = %v; it reads no such member", err)
			}
		})
	}
}

// TestEveryRequestNamesTheProgram: Dispatch's log tells by the User-Agent
// which program, at which commit, still calls an address.
func TestEveryRequestNamesTheProgram(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.UserAgent = "ghost-wispr/abc1234"
	client.SetActorSource(func() string { return "pi" })
	_, _ = client.Projects(context.Background())
	if _, err := client.Comment(context.Background(), "ABC-1", "words"); errors.Is(err, ErrNoActor) {
		t.Fatal(err)
	}
	if len(fake.requests) != 2 {
		t.Fatalf("%d requests, want a read and a write", len(fake.requests))
	}
	for _, request := range fake.requests {
		if got := request.Header.Get("User-Agent"); got != "ghost-wispr/abc1234" {
			t.Errorf("%s: User-Agent = %q", request.Method, got)
		}
	}
}
