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
			"People", "/api/v2/users", "users", "items",
			func(c *Client) (any, error) { return c.People(ctx, "person-") },
			[]Person{{Name: "Ada Park", Email: "person-1@example.test"}, {Name: "Ben Ode", Email: "person-2@example.test"}, {Email: "person-3@example.test"}},
		},
		{
			"Search", "/api/v2/search-results", "search-results", "items",
			func(c *Client) (any, error) { return c.Search(ctx, "words", 5) },
			[]SearchHit{
				{Kind: "issue", IssueKey: "ABC-1", Title: "text 1", Status: "in_progress", Snippet: "the words 2", Href: "/issues/ABC-1/comments/c-1", Score: 0.032266459495966696},
				{Kind: "document", IssueKey: "ABC-1", Title: "text 1", Status: "in_progress", Document: "notes-md", Snippet: "the words 2", Href: "/issues/ABC-1/comments/c-2", Score: 0.032266458495966696},
			},
		},
		{
			"Events", "/api/v2/issues/ABC-1/events", "events", "items",
			func(c *Client) (any, error) {
				events, err := c.Events(ctx, "ABC-1", 0, 2)
				var heads []string
				for _, event := range events {
					heads = append(heads, fmt.Sprintf("%d %s %s %s %t", event.Seq, event.Type, event.CreatedAt.Format(time.RFC3339), event.Actor.Title(), json.Valid(event.Payload)))
				}
				return heads, err
			},
			[]string{"86 comment.delivery 2027-01-02T06:28:43Z text 3 true", "85 comment.created 2027-01-02T06:28:43Z text 3 true"},
		},
		{
			"RoleHolders", "/api/v2/issues/ABC-1/runs", "runs", "holders",
			func(c *Client) (any, error) { return c.RoleHolders(ctx, "ABC-1") },
			[]RoleHolder{{Role: "architect", Session: architect}, {Role: "implementer", Session: implementer}, {Role: "reviewer", Session: reviewer}},
		},
		{
			"DocumentText", "/api/v2/issues/ABC-1/artifacts", "artifacts", "items",
			func(c *Client) (any, error) { return c.DocumentText(ctx, "ABC-1", "plan-md") },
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

// pagedUsers answers n people in pages, each by the form of the request it
// gets: by offset, or by the address in next once withNext is set.
func pagedUsers(fake *fakeDispatch, n int, withNext bool) {
	fake.routes["/api/v2/users"] = func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		limit, _ := strconv.Atoi(query.Get("limit"))
		from, _ := strconv.Atoi(query.Get("offset"))
		rows := []map[string]any{}
		for i := from; i < min(from+limit, n); i++ {
			rows = append(rows, map[string]any{"login": fmt.Sprintf("p%d@example.test", i), "name": nil})
		}
		answer := map[string]any{"items": rows, "total": n, "limit": limit, "offset": from}
		if withNext {
			answer["next"] = nil
			if from+limit < n {
				answer["next"] = fmt.Sprintf("/api/v2/users?limit=%d&offset=%d", limit, from+limit)
			}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}
}

// TestAWholeListIsReadToItsEnd fails if a read of a whole list stops at a
// page that Dispatch says has others after it, by total or by next.
func TestAWholeListIsReadToItsEnd(t *testing.T) {
	for _, withNext := range []bool{false, true} {
		t.Run(fmt.Sprintf("next=%t", withNext), func(t *testing.T) {
			fake, client := newFakeDispatch(t)
			pagedUsers(fake, 450, withNext)
			people, err := client.People(context.Background(), "example.test")
			if err != nil || len(people) != 0 {
				t.Fatalf("control: a domain alone matches nobody with no name: %d, %v", len(people), err)
			}
			for _, login := range []string{"p0@example.test", "p200@example.test", "p449@example.test"} {
				if people, err := client.People(context.Background(), login); err != nil || len(people) != 1 {
					t.Errorf("People(%q) = %+v, %v; want that one person", login, people, err)
				}
			}
			if first := fake.requestsTo("/api/v2/users")[0].URL.Query(); first.Has("offset") || first.Get("limit") != "200" {
				t.Errorf("the first request = %v, want limit 200 and no offset", first)
			}
			if got := len(fake.requestsTo("/api/v2/users")); got != 4*3 {
				t.Errorf("%d requests for four reads of 450 people, want three each", got)
			}
		})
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
		"a next on another host":         {first: `{"items":["a","b"],"total":5,"next":"@other.example/api/v2/things"}`},
		"a next that is no text":         {first: `{"items":["a","b"],"total":5,"next":7}`},
		"a next with no end":             {first: `{"items":["a","b"],"total":5,"next":"` + first + `"}`},
	} {
		if rows, err := ReadList(context.Background(), first, func(row *string) string { return *row }, pageOf(pages)); err == nil {
			t.Errorf("%s: rows = %q, want an error", name, rows)
		}
	}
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
			fake.answer("/api/v2/issues/ABC-1/comment-threads", `{"items":[],"total":0}`)
			fake.documents("/api/v2/issues/ABC-1/artifacts")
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
			fake.answer("/api/v2/issues/ABC-1", string(body))
			if item, err := client.Read(context.Background(), "dispatch://ABC-1"); err == nil {
				t.Errorf("Read = %+v, want an error", item)
			}
			_, err = client.Issue(context.Background(), "ABC-1")
			if reads := member == "open_asks" || member == "reach"; (err != nil) != reads {
				t.Errorf("Issue = %v; it reads the member: %t", err, reads)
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
