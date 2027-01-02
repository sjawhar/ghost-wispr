package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDispatch serves one handler per path and records the requests. An
// issue read sends its requests at once, so the record is locked. As Dispatch
// does, it refuses an address outside /api/v2 and a query key that the route
// does not declare.
type fakeDispatch struct {
	t        *testing.T
	mu       sync.Mutex
	routes   map[string]func(w http.ResponseWriter, r *http.Request)
	requests []*http.Request
}

// queryKeys are the query keys that each list and read of /api/v2 that the
// client calls declares; a route that is not here takes none.
var queryKeys = map[*regexp.Regexp][]string{
	regexp.MustCompile(`^/api/v2/(projects|users)$`):                   {"limit", "offset"},
	regexp.MustCompile(`^/api/v2/search-results$`):                     {"limit", "offset", "q", "keywords_only"},
	regexp.MustCompile(`^/api/v2/issues/[^/]+$`):                       {"include"},
	regexp.MustCompile(`^/api/v2/issues/[^/]+/events$`):                {"limit", "offset", "before", "sort"},
	regexp.MustCompile(`^/api/v2/issues/[^/]+/comment-threads$`):       {"limit", "offset"},
	regexp.MustCompile(`^/api/v2/issues/[^/]+/artifacts$`):             {"limit", "offset", "slug", "include"},
	regexp.MustCompile(`^/api/v2/projects/[^/]+/artifacts$`):           {"limit", "offset", "slug", "include", "issue"},
	regexp.MustCompile(`^/api/v2/artifacts/[^/]+(/versions/[0-9]+)?$`): {"include"},
}

func refusedQueryKey(r *http.Request) string {
	var declared []string
	for route, keys := range queryKeys {
		if route.MatchString(r.URL.EscapedPath()) {
			declared = keys
		}
	}
	for key := range r.URL.Query() {
		if !slices.Contains(declared, key) {
			return key
		}
	}
	return ""
}

func newFakeDispatch(t *testing.T) (*fakeDispatch, *Client) {
	t.Helper()
	fake := &fakeDispatch{t: t, routes: map[string]func(http.ResponseWriter, *http.Request){}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.requests = append(fake.requests, r)
		handler, ok := fake.routes[r.URL.EscapedPath()]
		fake.mu.Unlock()
		if !strings.HasPrefix(r.URL.Path, "/api/v2/") {
			t.Errorf("%s %s is no address of /api/v2", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"code":"API_V1_ENDED","error":"Dispatch does not serve this address"}`))
			return
		}
		if key := refusedQueryKey(r); key != "" {
			t.Errorf("%s %s does not take the query key %s", r.Method, r.URL.Path, key)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"QUERY_KEY_UNKNOWN","error":"unknown query key"}`))
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"NOT_FOUND","error":"not found"}`))
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "test-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return fake, client
}

func (f *fakeDispatch) answer(path, body string) {
	f.routes[path] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

// optional are the members of an issue that Dispatch answers only to an
// include that names them, each as an issue with none of it has it: "" where
// Dispatch then leaves the member out.
var optional = map[string]string{
	"open_asks": "[]", "children": "[]", "comment_count": "0", "pull_request": "",
	"reach": `{"route_status":null,"route_holder":null,"route_status_reason":null,"holder_state":null,"last_seen":null,"takeable_at":null}`,
}

// issue answers a read of issue key with body and the optional members that
// the read includes.
func (f *fakeDispatch) issue(key, body string) {
	f.routes["/api/v2/issues/"+key] = func(w http.ResponseWriter, r *http.Request) {
		answerIssue(f.t, w, r, body)
	}
}

func answerIssue(t *testing.T, w http.ResponseWriter, r *http.Request, body string) {
	var issue map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &issue); err != nil {
		t.Errorf("the issue's fixture: %v", err)
	}
	included := strings.Split(r.URL.Query().Get("include"), ",")
	for member, none := range optional {
		if !slices.Contains(included, member) {
			delete(issue, member)
		} else if issue[member] == nil && none != "" {
			issue[member] = json.RawMessage(none)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(issue)
}

// documents answers the list of documents at path, each of rows a JSON
// object: the rows at the slug or of the file name the read asks for, their
// text and their blocks only when it includes them.
func (f *fakeDispatch) documents(path string, rows ...string) {
	f.routes[path] = func(w http.ResponseWriter, r *http.Request) { answerDocuments(f.t, w, r, rows) }
}

func answerDocuments(t *testing.T, w http.ResponseWriter, r *http.Request, rows []string) {
	included := strings.Split(r.URL.Query().Get("include"), ",")
	found := []map[string]any{}
	for _, row := range rows {
		var document map[string]any
		if err := json.Unmarshal([]byte(row), &document); err != nil {
			t.Errorf("the document's fixture: %v", err)
		}
		if at := r.URL.Query().Get("slug"); document["slug"] != at && document["name"] != at {
			continue
		}
		if !slices.Contains(included, "text") {
			delete(document, "markdown")
		}
		if !slices.Contains(included, "blocks") {
			delete(document, "blocks")
		}
		found = append(found, document)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": found, "total": len(found), "limit": 20, "offset": 0})
}

func (f *fakeDispatch) last() *http.Request {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		f.t.Fatal("no request reached the fake Dispatch")
	}
	return f.requests[len(f.requests)-1]
}

// requestsTo is each request to path, in arrival order.
func (f *fakeDispatch) requestsTo(path string) []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	var requests []*http.Request
	for _, request := range f.requests {
		if request.URL.EscapedPath() == path {
			requests = append(requests, request)
		}
	}
	return requests
}

func TestNewClientRefusesNoURLOrNoToken(t *testing.T) {
	if _, err := NewClient("", "token", nil); err == nil {
		t.Error("a client was made with no URL")
	}
	if _, err := NewClient("https://dispatch.example", " ", nil); err == nil {
		t.Error("a client was made with no token")
	}
	if _, err := NewClient("dispatch.example", "token", nil); err == nil {
		t.Error("a client was made with a URL that names no scheme")
	}
}

func TestSearchSendsTheQueryAndTheBearerToken(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/search-results", `{"items":[
		{"kind":"issue","issue":{"key":"ABC-12","title":"Realtime voice","status":"backlog"},"snippet":"<mark>realtime</mark> voice","href":"/issues/ABC-12","rank":0.00655},
		{"kind":"document","issue":{"key":"ABC-12","title":"Realtime voice","status":"backlog"},"artifact":{"slug":"spec"},"snippet":"the <mark>spec</mark>"},
		{"kind":"comment","snippet":"no issue at all"}
	]}`)

	hits, err := client.Search(context.Background(), "realtime voice & co", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	request := fake.last()
	if got := request.Header.Get("Authorization"); got != "Bearer test-token" {
		t.Errorf("Authorization = %q", got)
	}
	if got := request.URL.Query().Get("q"); got != "realtime voice & co" {
		t.Errorf("q = %q", got)
	}
	if got := request.URL.Query().Get("limit"); got != "5" {
		t.Errorf("limit = %q", got)
	}
	// A search is Dispatch's normal one, words and meaning: the unit sends
	// it the question said in the room (searchQuestion).
	if _, set := request.URL.Query()["keywords_only"]; set {
		t.Errorf("keywords_only = %q, want Dispatch's normal search", request.URL.Query().Get("keywords_only"))
	}
	if len(hits) != 3 {
		t.Fatalf("hits = %+v, want 3", hits)
	}
	if hits[0].Kind != "issue" || hits[0].IssueKey != "ABC-12" || hits[0].Title != "Realtime voice" || hits[0].Status != "backlog" || hits[0].Snippet != "realtime voice" || hits[0].Href != "/issues/ABC-12" || hits[0].Score != 0.00655 {
		t.Errorf("first hit = %+v", hits[0])
	}
	if hits[1].Document != "spec" || hits[1].Snippet != "the spec" {
		t.Errorf("document hit = %+v", hits[1])
	}
	if hits[2].IssueKey != "" {
		t.Errorf("a hit with no issue names one: %+v", hits[2])
	}
}

// TestSearchKeywordsAsksForWordsOnly: the keyword-only search asks Dispatch
// for its words leg alone, which reaches no embedding model.
func TestSearchKeywordsAsksForWordsOnly(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/search-results", `{"items":[{"kind":"issue","issue":{"key":"ABC-12","title":"Realtime voice","status":"backlog"},"rank":0.5}]}`)
	hits, err := client.SearchKeywords(context.Background(), "realtime voice", 5)
	if err != nil {
		t.Fatalf("SearchKeywords: %v", err)
	}
	query := fake.last().URL.Query()
	if query.Get("keywords_only") != "true" || query.Get("q") != "realtime voice" || query.Get("limit") != "5" {
		t.Errorf("query = %v, want keywords_only=true with q and limit", query)
	}
	if len(hits) != 1 || hits[0].IssueKey != "ABC-12" || hits[0].Score != 0.5 {
		t.Errorf("hits = %+v", hits)
	}
}

func TestProjectsListsTheKeys(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/projects", `{"items":[{"key":"ABC","name":"A project"},{"key":"INFRA","name":"Another"}],"total":2,"limit":200,"offset":0}`)
	keys, err := client.Projects(context.Background())
	if err != nil {
		t.Fatalf("Projects: %v", err)
	}
	if len(keys) != 2 || keys[0] != "ABC" || keys[1] != "INFRA" {
		t.Fatalf("keys = %q", keys)
	}
}

func TestIssueReadsItsClaimAndHolder(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.issue("ABC-12", `{"key":"ABC-12","title":"Realtime voice","status":"in_progress","priority":2,
		"assignee":"person@example.com","updated_at":"2026-11-19T05:44:31.379816Z","parent":"ABC-1","open_asks":[{"id":"x"}],
		"primary_artifact_id":"doc-1","artifacts":[{"id":"doc-1","slug":"spec","kind":"doc"},{"id":"doc-2","slug":"notes","kind":"doc"}],
		"claim":{"actor":{"kind":"session","id":"01a1f178","origin":{"session_title":"Legion architect","machine":"box"}},"at":"2026-11-19T01:45:30.270611Z"},
		"reach":{"holder_state":"live","last_seen":"2026-11-19T06:10:28.392Z"}}`)

	issue, err := client.Issue(context.Background(), "abc-12")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if issue.Key != "ABC-12" || issue.Status != "in_progress" || issue.Assignee != "person@example.com" || issue.OpenAsks != 1 || issue.Parent != "ABC-1" {
		t.Errorf("issue = %+v", issue)
	}
	if issue.Claim == nil || issue.Claim.Actor.Kind != "session" || issue.Claim.Actor.ID != "01a1f178" || issue.Claim.Actor.Title() != "Legion architect" {
		t.Errorf("claim = %+v", issue.Claim)
	}
	if issue.Reach.HolderState != "live" || issue.Reach.LastSeen == nil || !issue.Reach.LastSeen.Equal(time.Date(2026, 11, 19, 6, 10, 28, 392000000, time.UTC)) {
		t.Errorf("holder = %q, %v", issue.Reach.HolderState, issue.Reach.LastSeen)
	}
	if issue.PrimaryDocument() != "spec" {
		t.Errorf("primary document = %q, want spec", issue.PrimaryDocument())
	}
}

func TestIssueWithNoClaimHasNoHolder(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.issue("ABC-13", `{"key":"ABC-13","status":"backlog","claim":null,"reach":{"holder_state":null,"last_seen":null}}`)
	issue, err := client.Issue(context.Background(), "ABC-13")
	if err != nil {
		t.Fatal(err)
	}
	if issue.Claim != nil || issue.Reach.HolderState != "" || issue.Reach.LastSeen != nil {
		t.Errorf("issue with no claim = %+v", issue)
	}
}

func TestAnIssueKeyMustLookLikeOne(t *testing.T) {
	fake, client := newFakeDispatch(t)
	for _, key := range []string{"", "ABC", "ABC-", "../admin", "ABC-1/events", "ABC-1?x=1", "abc 12"} {
		if _, err := client.Issue(context.Background(), key); !errors.Is(err, ErrBadIssueKey) {
			t.Errorf("Issue(%q) = %v, want ErrBadIssueKey", key, err)
		}
	}
	if len(fake.requests) != 0 {
		t.Errorf("a bad key reached Dispatch: %d requests", len(fake.requests))
	}
}

func TestEventsAsksForTheNewestFirst(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/issues/ABC-12/events", `{"items":[
		{"seq":7,"type":"comment.created","created_at":"2026-11-19T05:44:31Z","actor":{"kind":"session","id":"s-2","origin":{"session_title":"Worker"},"owner":"person@example.com"},"payload":{"body":"Merged PR 80."}},
		{"seq":6,"type":"issue.updated","created_at":"2026-11-19T05:40:00Z","actor":{"kind":"user","id":"person@example.com"},"payload":{}}
	],"total":7,"limit":20,"offset":0}`)

	events, err := client.Events(context.Background(), "ABC-12", 0, 20)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	query := fake.last().URL.Query()
	if query.Get("sort") != "-seq" || query.Get("limit") != "20" || query.Has("before") {
		t.Errorf("events query = %v", query)
	}
	if len(events) != 2 || events[0].Type != "comment.created" || events[0].Actor.ID != "s-2" || events[0].Actor.Kind != "session" || events[1].Actor.Kind != "user" {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Seq != 7 || events[1].Seq != 6 {
		t.Errorf("sequence numbers = %d, %d, want 7, 6", events[0].Seq, events[1].Seq)
	}
	if !strings.Contains(string(events[0].Payload), "Merged PR 80.") {
		t.Errorf("payload = %s", events[0].Payload)
	}
}

// TestEventsPagesBeforeASequenceNumber fails if a read of the events older
// than an event does not ask Dispatch for those before its sequence number,
// newest first, as GET /api/v2/issues/{key}/events pages them.
func TestEventsPagesBeforeASequenceNumber(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/issues/ABC-12/events", `{"items":[],"total":0,"limit":50,"offset":0}`)
	if _, err := client.Events(context.Background(), "ABC-12", 51, 50); err != nil {
		t.Fatalf("Events: %v", err)
	}
	if query := fake.last().URL.Query(); query.Get("sort") != "-seq" || query.Get("limit") != "50" || query.Get("before") != "51" {
		t.Errorf("events query = %v, want sort -seq, limit 50, before 51", query)
	}
}

// TestRoleHoldersReadsTheLegionRoles fails if RoleHolders does not read the
// session that holds each of an issue's roles, in the order Dispatch gives
// them, or reads an issue with none as an error. Of two sessions with one
// role, the holder is the one whose step works, then the one recorded last.
func TestRoleHoldersReadsTheLegionRoles(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.answer("/api/v2/issues/ABC-12/runs", `{"issue":"ABC-12","tasks":[],"runs":[],"holders":[
		{"role":"architect","session":"s-1","works_step":true,"recorded_at":"2026-11-24T18:02:56Z"},
		{"role":"architect","session":"s-9","works_step":false,"recorded_at":"2026-11-25T18:02:56Z"},
		{"role":"implementer","session":"s-3","works_step":false,"recorded_at":"2026-11-24T17:03:00Z"},
		{"role":"implementer","session":"s-2","works_step":false,"recorded_at":"2026-11-24T18:03:00Z"}]}`)
	fake.answer("/api/v2/issues/ABC-13/runs", `{"issue":"ABC-13","tasks":[],"runs":[],"holders":[]}`)
	holders, err := client.RoleHolders(context.Background(), "abc-12")
	if err != nil {
		t.Fatalf("RoleHolders: %v", err)
	}
	if want := []RoleHolder{{Role: "architect", Session: "s-1"}, {Role: "implementer", Session: "s-2"}}; !slices.Equal(holders, want) {
		t.Errorf("holders = %+v, want %+v", holders, want)
	}
	if holders, err := client.RoleHolders(context.Background(), "ABC-13"); err != nil || len(holders) != 0 {
		t.Errorf("an issue no session holds a role of = %+v, %v; want none", holders, err)
	}
	if _, err := client.RoleHolders(context.Background(), "ABC-1/events"); !errors.Is(err, ErrBadIssueKey) {
		t.Errorf("RoleHolders of a bad key = %v, want ErrBadIssueKey", err)
	}
}

func TestDocumentTextReadsTheMarkdown(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.documents("/api/v2/issues/ABC-12/artifacts", `{"id":"doc-1","slug":"spec","markdown":"## Summary\n\nBuild it.","token":"t","version":3}`)
	text, err := client.DocumentText(context.Background(), "ABC-12", "spec")
	if err != nil {
		t.Fatalf("DocumentText: %v", err)
	}
	if text != "## Summary\n\nBuild it." {
		t.Errorf("text = %q", text)
	}
	if _, err := client.DocumentText(context.Background(), "ABC-12", "../../me"); err == nil {
		t.Error("a slug with a path in it was sent")
	}
}

func TestAnAnswerThatIsNoSuccessCarriesDispatchsCode(t *testing.T) {
	_, client := newFakeDispatch(t)
	_, err := client.Issue(context.Background(), "ABC-404")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || apiErr.Code != "NOT_FOUND" {
		t.Fatalf("err = %v, want a 404 APIError with code NOT_FOUND", err)
	}
	if !IsNotFound(err) {
		t.Error("IsNotFound is false for a 404")
	}
	if strings.Contains(err.Error(), "test-token") {
		t.Error("the error carries the token")
	}
}

// TestAFailedSearchCarriesNoQueryWords: a search that never reaches Dispatch
// fails with an error that does not hold the query, which comes from the room
// and would otherwise reach the log.
func TestAFailedSearchCarriesNoQueryWords(t *testing.T) {
	client, err := NewClient("http://127.0.0.1:1", "test-token", &http.Client{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Search(context.Background(), "private room words", 5)
	if err == nil {
		t.Fatal("control: a search of a closed port did not fail")
	}
	if !errors.Is(err, ErrUnreachable) {
		t.Errorf("a search of a closed port = %v, want ErrUnreachable", err)
	}
	if strings.Contains(err.Error(), "private") {
		t.Fatalf("the error holds the query: %v", err)
	}
}

// TestARefusalCarriesNoQueryWords: Dispatch's refusal text may echo the
// query; the error keeps the status and code and drops the text.
func TestARefusalCarriesNoQueryWords(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.routes["/api/v2/search-results"] = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"BAD_QUERY","error":"cannot search for private room words"}`))
	}
	_, err := client.Search(context.Background(), "private room words", 5)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Code != "BAD_QUERY" {
		t.Fatalf("err = %v, want the 400 with its code", err)
	}
	if strings.Contains(err.Error(), "private") {
		t.Fatalf("the error holds the query: %v", err)
	}
}

// TestAnErrorNamesTheRouteNotTheKey: a key comes from words said in the
// room ("the last 24 hours" reads as LAST-24), so an error that reaches the
// log names the route it failed on, not the issue's path.
func TestAnErrorNamesTheRouteNotTheKey(t *testing.T) {
	_, client := newFakeDispatch(t)
	_, err := client.Issue(context.Background(), "LAST-24")
	if !IsNotFound(err) {
		t.Fatalf("control: Issue of an unknown key = %v, want a 404", err)
	}
	if strings.Contains(err.Error(), "LAST") || strings.Contains(err.Error(), "24") {
		t.Fatalf("the error names the key: %v", err)
	}
	unreachable, err := NewClient("http://127.0.0.1:1", "test-token", &http.Client{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, err = unreachable.Events(context.Background(), "LAST-24", 0, 5)
	if !errors.Is(err, ErrUnreachable) || strings.Contains(err.Error(), "LAST") {
		t.Fatalf("an unreachable read of LAST-24 = %v", err)
	}
}

// TestARefusalWhoseBodyStallsKeepsItsStatus: a Dispatch that answers 503 and
// then holds the body refused the call; its status says so before any body
// comes, and the error is the 503. A success whose body stalls is
// the control: no status said no, so it is an answer that never came.
func TestARefusalWhoseBodyStallsKeepsItsStatus(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusOK} {
		fake, client := newFakeDispatch(t)
		fake.routes["/api/v2/search-results"] = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := client.Search(ctx, "realtime voice", 5)
		cancel()
		var apiErr *APIError
		refused := errors.As(err, &apiErr) && apiErr.Status == status
		switch {
		case status != http.StatusOK && !refused:
			t.Errorf("a %d whose body stalls = %v, want the %d", status, err, status)
		case status == http.StatusOK && (apiErr != nil || !errors.Is(err, ErrUnreachable)):
			t.Errorf("control: a 200 whose body stalls = %v, want ErrUnreachable", err)
		}
	}
}
