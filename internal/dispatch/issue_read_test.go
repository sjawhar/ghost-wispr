package dispatch

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The bound and the cut marker a read of an issue keeps, as the voice reads
// them (MaxIssueReadBytes, cutMarker). The tests read the JSON the voice gets
// and name no type of the digest, so that they build where the digest does
// not exist and fail there.
const (
	issueReadCap = 6 << 10
	cutMark      = " …[cut]"
)

type (
	viewSub     struct{ Key, Title, Status string }
	viewPR      struct{ Ref, State string }
	viewComment struct{ Ref, Author, At, Excerpt string }
	viewAsk     struct {
		Ref       string `json:"ref"`
		WaitingOn string `json:"waiting_on"`
		Asked     string `json:"asked"`
		Question  string `json:"question"`
	}
)

// issueView is a read of an issue as its JSON gives it.
type issueView struct {
	Kind, Ref, Title, Status, Text string
	Issue                          *struct {
		Assignee string `json:"assignee"`
		Holder   string `json:"holder"`
		Spec     *struct {
			Ref     string `json:"ref"`
			Version int    `json:"version"`
			Opening string `json:"opening"`
		} `json:"spec"`
		SubIssues *struct {
			Done  int       `json:"done"`
			Items []viewSub `json:"items"`
			More  int       `json:"more"`
		} `json:"sub_issues"`
		PullRequests *struct {
			Items []viewPR `json:"items"`
			More  int      `json:"more"`
		} `json:"pull_requests"`
		OpenAsks *struct {
			Items []viewAsk `json:"items"`
			More  int       `json:"more"`
		} `json:"open_asks"`
		RecentComments *struct {
			Items []viewComment `json:"items"`
			More  int           `json:"more"`
		} `json:"recent_comments"`
		Unread []string `json:"unread"`
	} `json:"issue"`
}

// readIssueView reads ref and gives its JSON and the view of it; a read with
// no issue part fails the test.
func readIssueView(t *testing.T, client *Client, ref string) (issueView, []byte) {
	t.Helper()
	item, err := client.Read(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var view issueView
	if err := json.Unmarshal(encoded, &view); err != nil {
		t.Fatal(err)
	}
	if view.Issue == nil {
		t.Fatalf("a read of %s gave no more than %s", ref, encoded)
	}
	return view, encoded
}

const abcIssue = `{
	"key":"ABC-1","title":"One search tool","status":"in_progress","assignee":"person@example.com",
	"claim":{"actor":{"kind":"session","id":"01a1","origin":{"session_title":"Legion architect · ABC-1"}},"at":"2026-12-01T10:00:00Z"},
	"reach":{"holder_state":"live","last_seen":"2026-12-11T12:00:00Z"},
	"primary_artifact_id":"doc-1","artifacts":[{"id":"doc-1","slug":"spec"},{"id":"doc-2","slug":"notes"}],
	"children":[
		{"key":"ABC-3","title":"Old tool removed","status":"done"},
		{"key":"ABC-2","title":"Rows for Rocq","status":"in_progress"}
	],
	"pull_request":{"repo":"acme/tools","number":42,"state":"merged","url":"https://github.com/acme/tools/pull/42"},
	"external_links":[
		{"url":"https://github.com/acme/tools/pull/42","kind":"url"},
		{"url":"https://github.com/acme/infra/pull/7","kind":"url"},
		{"url":"https://example.com/notes","kind":"url"}
	],
	"open_asks":[{"id":"ask-1","question":"Which runner runs the nightly build?","waiting_on_person":"person@example.com","created_at":"2026-12-02T08:00:00Z"}],
	"comment_count":5
}`

// abcComments are in no order: Dispatch gives them as the read asks.
const abcComments = `[
	{"id":"c-1","author":{"kind":"session","id":"01a1","origin":{"session_title":"Legion architect · ABC-1"}},"created_at":"2026-12-01T09:00:00Z","deleted_at":null,"body":"First   note\n\nover two lines."},
	{"id":"c-2","author":{"kind":"user","id":"person@example.com"},"created_at":"2026-12-05T12:00:00Z","deleted_at":null,"body":"Second thoughts."},
	{"id":"c-3","reply_to":"c-1","author":{"kind":"session","id":"01a2","origin":{"session_title":"Legion tester · ABC-1"}},"created_at":"2026-12-10T09:30:00Z","deleted_at":null,"body":"Tests **pass**; see [the plan](dispatch://ABC-1/spec)."},
	{"id":"c-4","reply_to":"c-2","author":{"kind":"user","id":"person@example.com"},"created_at":"2026-12-11T12:00:00Z","deleted_at":"2026-12-11T12:05:00Z","body":""},
	{"id":"c-5","ask_id":"ask-1","author":{"kind":"user","id":"person@example.com"},"created_at":"2026-12-12T12:00:00Z","deleted_at":null,"body":"A word under the question."}
]`

// comments answers the list of issue key's comments, rows a JSON list of
// them, as Dispatch does: the oldest first unless the read asks for the
// newest, and 50 unless it asks for another number.
func (f *fakeDispatch) comments(key, rows string) {
	f.routes["/api/v2/comments?issue="+key] = func(w http.ResponseWriter, r *http.Request) {
		var comments []map[string]any
		if err := json.Unmarshal([]byte(rows), &comments); err != nil {
			f.t.Errorf("the comments' fixture: %v", err)
		}
		slices.SortFunc(comments, func(a, b map[string]any) int {
			return cmp.Compare(a["created_at"].(string), b["created_at"].(string))
		})
		switch sort := r.URL.Query().Get("sort"); sort {
		case "", "created_at":
		case "-created_at":
			slices.Reverse(comments)
		default:
			f.t.Errorf("sort = %q is no order of the comments", sort)
		}
		limit, err := strconv.Atoi(cmp.Or(r.URL.Query().Get("limit"), "50"))
		if err != nil {
			f.t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": comments[:min(limit, len(comments))], "total": len(comments), "next": nil})
	}
}

// together answers each path's body only once every path has been asked, and
// fails the test when a request waits 3 s for the others: a read that sends
// its requests one after another takes a round trip for each.
func together(t *testing.T, fake *fakeDispatch) {
	t.Helper()
	var arrived sync.WaitGroup
	arrived.Add(len(fake.routes))
	all := make(chan struct{})
	go func() {
		arrived.Wait()
		close(all)
	}()
	for path, answer := range fake.routes {
		fake.routes[path] = func(w http.ResponseWriter, r *http.Request) {
			arrived.Done()
			select {
			case <-all:
			case <-time.After(3 * time.Second):
				t.Errorf("%s waited 3 s for the read's other requests: the read does not send them at once", r.URL.Path)
			}
			answer(w, r)
		}
	}
}

// TestAnIssueReadCarriesWhatAPersonNeedsWithinTheCap: a read of an issue
// gives its holder, the opening of its spec (Dispatch keeps an issue's
// description as its spec), its sub-issues, its pull requests with the state
// Dispatch tracks, its open asks and its recent comments, within 6 KiB, from
// requests sent at once. At 09a3c9ae it gave the title and the status alone.
func TestAnIssueReadCarriesWhatAPersonNeedsWithinTheCap(t *testing.T) {
	fake, client := newFakeDispatch(t)
	spec := "## Summary\n\nThe one search tool replaces four tools. " + strings.Repeat("It reads compiled proofs. ", 200)
	encodedSpec, err := json.Marshal(map[string]any{"id": "doc-1", "slug": "spec", "markdown": spec, "version": 4})
	if err != nil {
		t.Fatal(err)
	}
	fake.issue("ABC-1", abcIssue)
	fake.comments("ABC-1", abcComments)
	fake.documents("/api/v2/artifacts?issue=ABC-1", string(encodedSpec))
	together(t, fake)

	view, encoded := readIssueView(t, client, "dispatch://ABC-1")
	if view.Kind != "issue" || view.Ref != "dispatch://ABC-1" || view.Title != "One search tool" || view.Status != "in_progress" {
		t.Errorf("read = %s", encoded)
	}
	digest := view.Issue
	if digest.Assignee != "person@example.com" || digest.Holder != "Legion architect · ABC-1 (live)" {
		t.Errorf("assignee %q, holder %q", digest.Assignee, digest.Holder)
	}
	if s := digest.Spec; s == nil || s.Ref != "dispatch://ABC-1/spec" || s.Version != 4 ||
		!strings.HasPrefix(s.Opening, "## Summary The one search tool replaces four tools. It reads") ||
		!strings.HasSuffix(s.Opening, cutMark) || len(s.Opening) > 1500 {
		t.Errorf("spec = %+v, want its opening as plain words, at most 1,500 bytes, with the cut marker", s)
	}
	wantSubs := []viewSub{{"ABC-2", "Rows for Rocq", "in_progress"}, {"ABC-3", "Old tool removed", "done"}}
	if s := digest.SubIssues; s == nil || s.Done != 1 || !slices.Equal(s.Items, wantSubs) || s.More != 0 {
		t.Errorf("sub-issues = %+v, want %+v, the open one first, one done", s, wantSubs)
	}
	wantPRs := []viewPR{{Ref: "acme/tools#42", State: "merged"}, {Ref: "acme/infra#7"}}
	if p := digest.PullRequests; p == nil || !slices.Equal(p.Items, wantPRs) || p.More != 0 {
		t.Errorf("pull requests = %+v, want %+v", p, wantPRs)
	}
	wantAsk := viewAsk{Ref: "dispatch://ABC-1/ask/ask-1", WaitingOn: "person@example.com", Asked: "2026-12-02 08:00Z", Question: "Which runner runs the nightly build?"}
	if a := digest.OpenAsks; a == nil || len(a.Items) != 1 || a.Items[0] != wantAsk || a.More != 0 {
		t.Errorf("open asks = %+v, want %+v", a, wantAsk)
	}
	wantComments := []viewComment{
		{Ref: "dispatch://ABC-1/comment/c-3", Author: "Legion tester · ABC-1", At: "2026-12-10 09:30Z", Excerpt: "Tests pass; see the plan."},
		{Ref: "dispatch://ABC-1/comment/c-2", Author: "person@example.com", At: "2026-12-05 12:00Z", Excerpt: "Second thoughts."},
		{Ref: "dispatch://ABC-1/comment/c-1", Author: "Legion architect · ABC-1", At: "2026-12-01 09:00Z", Excerpt: "First note over two lines."},
	}
	if c := digest.RecentComments; c == nil || !slices.Equal(c.Items, wantComments) || c.More != 2 {
		t.Errorf("recent comments = %+v, want the newest three of five, newest first, none deleted or under a question", c)
	}
	if len(digest.Unread) != 0 {
		t.Errorf("unread = %v, want none", digest.Unread)
	}
	if len(encoded) > issueReadCap {
		t.Errorf("the read is %d bytes, want at most %d", len(encoded), issueReadCap)
	}
}

// TestAnIssueReadCutsEachPartWithAMark: an issue whose every part overflows
// is read within 6 KiB, and each part shows that it was cut: a text ends with
// the cut marker and a list counts what it leaves out. The comments and asks
// are cut before the spec's opening goes under 600 bytes.
func TestAnIssueReadCutsEachPartWithAMark(t *testing.T) {
	fake, client := newFakeDispatch(t)
	long := func(words string, bytes int) string { return strings.Repeat(words+" ", bytes/(len(words)+1)) }
	type object = map[string]any
	issue := object{
		"key": "ABC-1", "title": "Big issue", "status": "in_progress",
		"primary_artifact_id": "doc-1", "artifacts": []object{{"id": "doc-1", "slug": "spec"}},
		"comment_count": 300,
	}
	var children, links, asks, comments []object
	for i := range 40 {
		children = append(children, object{"key": fmt.Sprintf("ABC-%d", 100+i), "title": long("a child with a long title", 300), "status": []string{"todo", "done"}[i%2]})
		links = append(links, object{"url": fmt.Sprintf("https://github.com/acme/tools/pull/%d", 1000+i), "kind": "url"})
	}
	for i := range 10 {
		// Quotes, < and & take more bytes in JSON than in the text.
		asks = append(asks, object{"id": fmt.Sprintf("ask-%d", i), "question": long(`is "x" < y & z?`, 2000), "created_at": "2026-12-02T08:00:00Z"})
	}
	for i := range 3 {
		comments = append(comments, object{
			"id": fmt.Sprintf("c-%d", i), "author": object{"kind": "user", "id": "person@example.com"}, "created_at": fmt.Sprintf("2026-12-0%dT09:00:00Z", i+1), "body": long("a <long> comment", 5000),
		})
	}
	issue["children"], issue["external_links"], issue["open_asks"] = children, links, asks
	encode := func(body any) string {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	fake.issue("ABC-1", encode(issue))
	fake.comments("ABC-1", encode(comments))
	fake.documents("/api/v2/artifacts?issue=ABC-1", encode(object{"id": "doc-1", "slug": "spec", "markdown": long("the spec says much", 50000), "version": 9}))

	view, encoded := readIssueView(t, client, "dispatch://ABC-1")
	t.Logf("the read is %d bytes: %s", len(encoded), encoded)
	if len(encoded) > issueReadCap {
		t.Fatalf("the read is %d bytes, want at most %d", len(encoded), issueReadCap)
	}
	digest := view.Issue
	if digest.Spec == nil || !strings.HasSuffix(digest.Spec.Opening, cutMark) || len(digest.Spec.Opening) < 600-len(cutMark) {
		t.Errorf("spec = %+v, want a cut opening of at least 600 bytes", digest.Spec)
	}
	if s := digest.SubIssues; s == nil || s.Done != 20 || len(s.Items) == 0 || len(s.Items)+s.More != 40 || s.Items[0].Status == "done" {
		t.Errorf("sub-issues = %+v, want open ones first and every one listed or counted", s)
	}
	if p := digest.PullRequests; p == nil || len(p.Items) == 0 || len(p.Items)+p.More != 40 {
		t.Errorf("pull requests = %+v, want every one listed or counted", p)
	}
	if a := digest.OpenAsks; a == nil || len(a.Items) == 0 || len(a.Items)+a.More != 10 {
		t.Errorf("open asks = %+v, want every one listed or counted", a)
	}
	if c := digest.RecentComments; c == nil || len(c.Items) == 0 || len(c.Items)+c.More != 300 {
		t.Errorf("recent comments = %+v, want every one listed or counted", c)
	}
	if t.Failed() {
		return
	}
	var texts []string
	for _, sub := range digest.SubIssues.Items {
		texts = append(texts, sub.Title)
	}
	for _, ask := range digest.OpenAsks.Items {
		texts = append(texts, ask.Question)
	}
	for _, comment := range digest.RecentComments.Items {
		texts = append(texts, comment.Excerpt)
	}
	for _, text := range texts {
		if !strings.HasSuffix(text, cutMark) {
			t.Errorf("a text cut short has no cut marker: %q", text)
		}
	}
}

// TestAnIssueReadFindsAPrimaryDocumentWithAnotherSlug: the spec is read at
// the slug spec beside the issue; an issue whose primary document has
// another slug has that document read after.
func TestAnIssueReadFindsAPrimaryDocumentWithAnotherSlug(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.issue("ABC-1", `{"key":"ABC-1","title":"Voice work","status":"todo","primary_artifact_id":"doc-2","artifacts":[{"id":"doc-1","slug":"spec"},{"id":"doc-2","slug":"design-v2"}]}`)
	fake.documents("/api/v2/artifacts?issue=ABC-1", `{"id":"doc-1","slug":"spec","markdown":"not the primary document","version":1}`)
	fake.answer("/api/v2/artifacts/doc-2", `{"id":"doc-2","markdown":"the design","version":3}`)
	fake.answer("/api/v2/comments?issue=ABC-1", `{"items":[],"total":0,"next":null}`)
	view, encoded := readIssueView(t, client, "dispatch://ABC-1")
	if s := view.Issue.Spec; s == nil || s.Opening != "the design" || s.Version != 3 {
		t.Errorf("read = %s, want the opening of the primary document design-v2", encoded)
	}
	if view.Issue.RecentComments != nil || len(view.Issue.Unread) != 0 {
		t.Errorf("read = %s, want no recent comments for an issue with none, and nothing unread", encoded)
	}
}

// TestAnIssueReadNamesThePartsDispatchDidNotAnswer: a comment list or a spec
// that Dispatch does not answer is named in unread, not read as none; an
// issue with no primary document has no spec and nothing unread for it. A
// missing issue is Dispatch's 404, as before.
func TestAnIssueReadNamesThePartsDispatchDidNotAnswer(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.issue("ABC-1", `{"key":"ABC-1","title":"Voice work","status":"todo","primary_artifact_id":"doc-1","artifacts":[{"id":"doc-1","slug":"spec"}]}`)
	for name, answer := range map[string]func(w http.ResponseWriter, _ *http.Request){
		"a refusal":                  func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"an answer without its list": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"threads":[],"rows":[]}`)) },
	} {
		fake.routes["/api/v2/comments?issue=ABC-1"] = answer
		fake.routes["/api/v2/artifacts?issue=ABC-1"] = answer
		view, encoded := readIssueView(t, client, "dispatch://ABC-1")
		if !slices.Equal(view.Issue.Unread, []string{"spec", "recent_comments"}) || view.Issue.Spec != nil || view.Issue.RecentComments != nil {
			t.Errorf("%s: read = %s, want spec and recent comments unread", name, encoded)
		}
	}

	fake.issue("ABC-2", `{"key":"ABC-2","title":"No spec","status":"todo","primary_artifact_id":null,"artifacts":[]}`)
	fake.answer("/api/v2/comments?issue=ABC-2", `{"items":[],"total":0,"next":null}`)
	fake.documents("/api/v2/artifacts?issue=ABC-2")
	view, encoded := readIssueView(t, client, "dispatch://ABC-2")
	if view.Issue.Spec != nil || len(view.Issue.Unread) != 0 {
		t.Errorf("read = %s, want no spec and nothing unread for an issue with no primary document", encoded)
	}

	if _, err := client.Read(context.Background(), "dispatch://ABC-9"); !IsNotFound(err) {
		t.Errorf("a missing issue = %v, want Dispatch's 404", err)
	}
}

// TestEveryTextOfAnIssueReadIsCutToTheCap: a holder, an assignee, a comment's
// author and whom an ask waits on are texts too, each cut with the marker,
// and the read never comes back over 6 KiB: an issue whose identifiers alone
// take more is an error.
func TestEveryTextOfAnIssueReadIsCutToTheCap(t *testing.T) {
	fake, client := newFakeDispatch(t)
	huge := strings.Repeat("x", 7000)
	type object = map[string]any
	issue := object{
		"key": "ABC-1", "title": strings.Repeat("A long title ", 250), "status": "in_progress", "assignee": huge,
		"claim":         object{"actor": object{"kind": "session", "id": "01a1", "origin": object{"session_title": huge}}, "at": "2026-12-01T10:00:00Z"},
		"reach":         object{"holder_state": "live", "last_seen": nil},
		"open_asks":     []object{{"id": "ask-1", "question": "Which runner?", "waiting_on_person": huge, "created_at": "2026-12-02T08:00:00Z"}},
		"comment_count": 1,
	}
	comments := []object{{
		"id": "c-1", "author": object{"kind": "session", "id": "01a2", "origin": object{"session_title": huge}}, "created_at": "2026-12-01T09:00:00Z", "body": "A note.",
	}}
	encodedIssue, err := json.Marshal(issue)
	if err != nil {
		t.Fatal(err)
	}
	encodedComments, err := json.Marshal(comments)
	if err != nil {
		t.Fatal(err)
	}
	fake.issue("ABC-1", string(encodedIssue))
	fake.comments("ABC-1", string(encodedComments))

	view, encoded := readIssueView(t, client, "dispatch://ABC-1")
	if len(encoded) > issueReadCap {
		t.Errorf("the read is %d bytes, want at most %d", len(encoded), issueReadCap)
	}
	digest := view.Issue
	if !strings.HasSuffix(view.Title, cutMark) || !strings.HasSuffix(digest.Assignee, cutMark) ||
		!strings.Contains(digest.Holder, cutMark) || !strings.HasSuffix(digest.Holder, " (live)") {
		t.Errorf("title %q, assignee %q, holder %q; want each cut with the marker, and the holder's state kept", view.Title, digest.Assignee, digest.Holder)
	}
	if a := digest.OpenAsks; a == nil || len(a.Items) != 1 || !strings.HasSuffix(a.Items[0].WaitingOn, cutMark) {
		t.Errorf("open asks = %+v, want whom the ask waits on cut with the marker", a)
	}
	if c := digest.RecentComments; c == nil || len(c.Items) != 1 || !strings.HasSuffix(c.Items[0].Author, cutMark) {
		t.Errorf("recent comments = %+v, want the author cut with the marker", c)
	}

	// A key is never cut: an issue whose key alone overflows is an error,
	// which does not name the key, and no read over the cap.
	key := "ABC-" + strings.Repeat("7", 7000)
	fake.issue(key, `{"key":"`+key+`","title":"Big key","status":"todo"}`)
	item, err := client.Read(context.Background(), "dispatch://"+key)
	if err == nil || strings.Contains(err.Error(), key[:40]) || item.Issue != nil || item.Ref != "" {
		encoded, _ := json.Marshal(item)
		t.Errorf("Read of an issue whose key overflows = %d bytes, %v; want an error that names no key, and no item", len(encoded), err)
	}
}

// TestRecentCommentsAreFoundBehindOthers: the newest comments of an issue can
// all be deleted, or stand under a question that the read gives elsewhere. The
// newest of the others are still its recent comments.
func TestRecentCommentsAreFoundBehindOthers(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.issue("ABC-1", `{"key":"ABC-1","title":"Voice work","status":"todo","comment_count":44}`)
	var comments []map[string]any
	for i := range 44 {
		comment := map[string]any{"id": fmt.Sprintf("c-%d", i), "author": map[string]any{"kind": "user", "id": "person@example.com"}, "created_at": fmt.Sprintf("2026-12-10T09:%02d:00Z", i), "body": "words"}
		switch {
		case i < 4:
		case i%2 == 0:
			comment["deleted_at"] = "2026-12-11T09:00:00Z"
		default:
			comment["ask_id"] = "ask-1"
		}
		comments = append(comments, comment)
	}
	rows, err := json.Marshal(comments)
	if err != nil {
		t.Fatal(err)
	}
	fake.comments("ABC-1", string(rows))
	view, encoded := readIssueView(t, client, "dispatch://ABC-1")
	var refs []string
	if view.Issue.RecentComments != nil {
		for _, comment := range view.Issue.RecentComments.Items {
			refs = append(refs, comment.Ref)
		}
	}
	if want := []string{"dispatch://ABC-1/comment/c-3", "dispatch://ABC-1/comment/c-2", "dispatch://ABC-1/comment/c-1"}; !slices.Equal(refs, want) {
		t.Errorf("recent comments = %v, want %v (read %s)", refs, want, encoded)
	}
}

// TestTheIssueReadBoundsAreTheTestsOwn: the bound and the marker the tests
// read are the read's own.
func TestTheIssueReadBoundsAreTheTestsOwn(t *testing.T) {
	if MaxIssueReadBytes != issueReadCap || cutMarker != cutMark {
		t.Errorf("MaxIssueReadBytes %d, cutMarker %q; the tests read %d and %q", MaxIssueReadBytes, cutMarker, issueReadCap, cutMark)
	}
}
