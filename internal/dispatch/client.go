// Package dispatch reads and writes a Dispatch server's records using the
// unit's bearer token. Writes also name the unit's current Envoy session.
package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrBadIssueKey is a key that is not PROJECT-NUMBER. A key comes from a
// model's tool call, so it is checked before it goes into a path.
var ErrBadIssueKey = errors.New("dispatch: an issue key is a project key, a dash and a number, such as ABC-12")

// ErrUnreachable is a call that got no answer from Dispatch: no route, no
// name, a refused connection or a timeout.
var ErrUnreachable = errors.New("dispatch: no answer")

var (
	issueKeyPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*-[0-9]+$`)
	slugPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	markTags        = strings.NewReplacer("<mark>", "", "</mark>", "")
)

// maxAnswerBytes bounds an answer the client reads. An issue with many
// documents answers some tens of kilobytes.
const maxAnswerBytes = 8 << 20

// Client calls one Dispatch server.
type Client struct {
	base        *url.URL
	token       string
	userAgent   string
	http        *http.Client
	actorSource func() string
}

// NewClient returns a client for the server at baseURL (scheme and host, such
// as https://dispatch.example) with the bearer token. userAgent is the
// User-Agent of every call, such as ghost-wispr/<commit>, so Dispatch's
// request log can tell which program called; empty sends Go's default.
// httpClient nil uses a client with a 15 s timeout.
func NewClient(baseURL, token, userAgent string, httpClient *http.Client) (*Client, error) {
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("dispatch: the server URL %q names no scheme and host", baseURL)
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("dispatch: no token")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{base: base, token: token, userAgent: userAgent, http: httpClient}, nil
}

// APIError is an answer that is no success. Code is Dispatch's error code
// (NOT_FOUND, NO_IDENTITY, ...), which callers branch on. Route names the
// call (search, issue, events, role_holders, document). An error reaches the
// log, and both Dispatch's own text and the request's path can hold words
// said in the room (a search's words; a key such as LAST-24 heard in "the
// last 24 hours"), so Error gives neither.
type APIError struct {
	Status  int
	Code    string
	Message string
	Route   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("dispatch: %s answered %d %s", e.Route, e.Status, e.Code)
}

// IsNotFound reports whether err is Dispatch's 404.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

// SearchHit is one result of a search: the issue it belongs to (empty for a
// result that belongs to none), the document slug when the hit is in a
// document, and the matched text without Dispatch's <mark> tags.
type SearchHit struct {
	Kind     string `json:"kind"`
	IssueKey string `json:"issue_key,omitempty"`
	Title    string `json:"title,omitempty"`
	Status   string `json:"status,omitempty"`
	Document string `json:"document,omitempty"`
	Snippet  string `json:"snippet,omitempty"`
	Href     string `json:"href,omitempty"`
	// Score is Dispatch's rank of the result, higher for a better match.
	Score float64 `json:"score,omitempty"`
}

// Projects lists Dispatch's project keys.
func (c *Client) Projects(ctx context.Context) ([]string, error) {
	var projects []struct {
		Key string `json:"key"`
	}
	if err := c.get(ctx, "projects", "/api/v1/projects", nil, &projects); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(projects))
	for _, project := range projects {
		keys = append(keys, project.Key)
	}
	return keys, nil
}

// People matches names and emails case-insensitively. A person without a name
// matches the email's local part or the complete email, not its domain alone.
func (c *Client) People(ctx context.Context, query string) ([]Person, error) {
	var people []Person
	if err := c.get(ctx, "people", "/api/v1/people", nil, &people); err != nil {
		return nil, err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	matches := make([]Person, 0)
	for _, person := range people {
		email := strings.ToLower(person.Email)
		if person.Name == "" {
			local, _, _ := strings.Cut(email, "@")
			if strings.Contains(local, query) || email == query {
				matches = append(matches, person)
			}
		} else if strings.Contains(strings.ToLower(person.Name), query) || strings.Contains(email, query) {
			matches = append(matches, person)
		}
	}
	return matches, nil
}

// Search runs Dispatch's normal search, words and meaning, and returns up to
// limit hits, best first. Its meaning leg sends the query to Dispatch's
// embedding model, outside Dispatch.
func (c *Client) Search(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	return c.search(ctx, query, limit, false)
}

// SearchKeywords runs Dispatch's words leg alone, which reaches no embedding
// model and answers in about 0.15 s, against 1 to 6 s for Search.
func (c *Client) SearchKeywords(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	return c.search(ctx, query, limit, true)
}

func (c *Client) search(ctx context.Context, query string, limit int, keywordsOnly bool) ([]SearchHit, error) {
	params := url.Values{"q": {query}}
	if limit > 0 {
		params.Set("limit", strconv.Itoa(limit))
	}
	route, path := "search", "/api/v1/search"
	if keywordsOnly {
		// The route that declares keywords_only: an older Dispatch answers
		// the plain route 200 with the member dropped, a full search.
		params.Set("keywords_only", "true")
		route, path = "search_keywords", "/api/v1/search/results"
	}
	var answer struct {
		Results []struct {
			Kind  string `json:"kind"`
			Issue *struct {
				Key    string `json:"key"`
				Title  string `json:"title"`
				Status string `json:"status"`
			} `json:"issue"`
			Artifact *struct {
				Slug string `json:"slug"`
			} `json:"artifact"`
			Snippet string  `json:"snippet"`
			Href    string  `json:"href"`
			Rank    float64 `json:"rank"`
		} `json:"results"`
	}
	if err := c.get(ctx, route, path, params, &answer); err != nil {
		return nil, err
	}
	hits := make([]SearchHit, 0, len(answer.Results))
	for _, result := range answer.Results {
		hit := SearchHit{Kind: result.Kind, Snippet: markTags.Replace(result.Snippet), Href: result.Href, Score: result.Rank}
		if result.Issue != nil {
			hit.IssueKey, hit.Title, hit.Status = result.Issue.Key, result.Issue.Title, result.Issue.Status
		}
		if result.Artifact != nil {
			hit.Document = result.Artifact.Slug
		}
		hits = append(hits, hit)
	}
	return hits, nil
}

// Actor is who made an event or holds a claim: a session (ID is its session
// id), a person (ID is their email), or another kind Dispatch names.
type Actor struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Owner  string `json:"owner,omitempty"`
	Origin struct {
		SessionTitle string `json:"session_title,omitempty"`
		Machine      string `json:"machine,omitempty"`
	} `json:"origin"`
}

// Title is a session actor's title, else its id.
func (a *Actor) Title() string {
	if a.Origin.SessionTitle != "" {
		return a.Origin.SessionTitle
	}
	return a.ID
}

// Claim is an issue's claim: who took it and when.
type Claim struct {
	Actor Actor     `json:"actor"`
	At    time.Time `json:"at"`
}

// Issue is what the Concierge reads of an issue. HolderState is Dispatch's
// judgment of a session claim's holder, named as Envoy names a session's
// state: live, unresponsive, or gone when the session is in no list the
// listener gave Dispatch; or unknown when the listener gave it no list. It
// is empty for no claim and for a person's claim. LastSeen is when the
// listener last saw that session, nil when it is in no list.
type Issue struct {
	Key         string     `json:"key"`
	Title       string     `json:"title"`
	Status      string     `json:"status"`
	Priority    int        `json:"priority"`
	Assignee    string     `json:"assignee"`
	Parent      string     `json:"parent"`
	UpdatedAt   time.Time  `json:"updated_at"`
	Claim       *Claim     `json:"claim"`
	HolderState string     `json:"holder_state"`
	LastSeen    *time.Time `json:"last_seen"`
	// OpenAsks counts the asks still open on the issue.
	OpenAsks          int
	PrimaryArtifactID string `json:"primary_artifact_id"`
	Artifacts         []struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	} `json:"artifacts"`
}

// PrimaryDocument is the slug of the issue's primary document (its spec),
// empty when it has none.
func (i *Issue) PrimaryDocument() string {
	for _, artifact := range i.Artifacts {
		if artifact.ID == i.PrimaryArtifactID && i.PrimaryArtifactID != "" {
			return artifact.Slug
		}
	}
	return ""
}

// Issue reads one issue. The key is checked (ErrBadIssueKey) and upper-cased.
func (c *Client) Issue(ctx context.Context, key string) (*Issue, error) {
	key, err := NormalizeIssueKey(key)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Issue
		OpenAsks []json.RawMessage `json:"open_asks"`
	}
	if err := c.get(ctx, "issue", "/api/v1/issues/"+key, nil, &answer); err != nil {
		return nil, err
	}
	issue := answer.Issue
	issue.OpenAsks = len(answer.OpenAsks)
	return &issue, nil
}

// Event is one event of an issue's log. Seq is its place in the issue's
// event sequence, from 1.
type Event struct {
	Seq       int64           `json:"seq"`
	Type      string          `json:"type"`
	CreatedAt time.Time       `json:"created_at"`
	Actor     Actor           `json:"actor"`
	Payload   json.RawMessage `json:"payload"`
}

// Events reads an issue's newest limit events, newest first, before the
// event whose sequence number is before; 0 is the newest of all. Dispatch
// gives at most 200 a read.
func (c *Client) Events(ctx context.Context, key string, before int64, limit int) ([]Event, error) {
	key, err := NormalizeIssueKey(key)
	if err != nil {
		return nil, err
	}
	params := url.Values{"order": {"desc"}}
	if limit > 0 {
		params.Set("limit", strconv.Itoa(limit))
	}
	if before > 0 {
		params.Set("before", strconv.FormatInt(before, 10))
	}
	var events []Event
	if err := c.get(ctx, "events", "/api/v1/issues/"+key+"/events", params, &events); err != nil {
		return nil, err
	}
	return events, nil
}

// RoleHolder is the session that holds one Legion role of an issue
// (architect, planner, implementer, tester, reviewer or merger).
type RoleHolder struct {
	Role    string `json:"role"`
	Session string `json:"session"`
}

// RoleHolders reads the sessions that hold an issue's Legion roles, as the
// Legion daemon last published them, in workflow order; none when no session
// holds a role, as for an issue Legion does not run.
func (c *Client) RoleHolders(ctx context.Context, key string) ([]RoleHolder, error) {
	key, err := NormalizeIssueKey(key)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Holders []RoleHolder `json:"holders"`
	}
	if err := c.get(ctx, "role_holders", "/api/v1/issues/"+key+"/role-holders", nil, &answer); err != nil {
		return nil, err
	}
	return answer.Holders, nil
}

// DocumentText reads an issue document's markdown by its slug.
func (c *Client) DocumentText(ctx context.Context, key, slug string) (string, error) {
	key, err := NormalizeIssueKey(key)
	if err != nil {
		return "", err
	}
	if !slugPattern.MatchString(slug) || strings.Contains(slug, "..") {
		return "", fmt.Errorf("dispatch: %q is no document slug", slug)
	}
	var answer struct {
		Markdown string `json:"markdown"`
	}
	if err := c.get(ctx, "document", "/api/v1/issues/"+key+"/artifacts/"+slug+"/text", nil, &answer); err != nil {
		return "", err
	}
	return answer.Markdown, nil
}

// NormalizeIssueKey checks that key is PROJECT-NUMBER (ErrBadIssueKey) and
// upper-cases it.
func NormalizeIssueKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if !issueKeyPattern.MatchString(key) {
		return "", ErrBadIssueKey
	}
	return strings.ToUpper(key), nil
}

// setHeaders sets the headers every call carries: the bearer token, the JSON
// Accept and the client's User-Agent. An empty User-Agent header would send
// none at all; with no header Go sends its default.
func (c *Client) setHeaders(request *http.Request) {
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Accept", "application/json")
	if c.userAgent != "" {
		request.Header.Set("User-Agent", c.userAgent)
	}
}

// get reads path into into. Its errors name route, never path. The status
// is read before the body: an answer that is no success is an APIError even
// when its body never comes (a 503 whose body stalls to the call's end), so
// a refusal is never taken for an answer that did not come.
func (c *Client) get(ctx context.Context, route, path string, params url.Values, into any) error {
	target := c.base.JoinPath(path)
	target.RawQuery = params.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return fmt.Errorf("dispatch: build the %s call: %w", route, withoutURL(err))
	}
	c.setHeaders(request)
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrUnreachable, route, withoutURL(err))
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		refused := &APIError{Status: response.StatusCode, Route: route}
		// The code is read when the body comes; the status is the answer
		// either way.
		if body, err := io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes)); err == nil {
			var refusal struct {
				Code  string `json:"code"`
				Error string `json:"error"`
			}
			_ = json.Unmarshal(body, &refusal)
			refused.Code, refused.Message = refusal.Code, refusal.Error
		}
		return refused
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes))
	if err != nil {
		return fmt.Errorf("%w: read the %s answer: %w", ErrUnreachable, route, withoutURL(err))
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("dispatch: decode the %s answer: %w", route, err)
	}
	return nil
}

// withoutURL is err without the URL a *url.Error names: a search's URL holds
// its words, which come from the room, and an error reaches the log.
func withoutURL(err error) error {
	var withURL *url.Error
	if errors.As(err, &withURL) {
		return withURL.Err
	}
	return err
}
