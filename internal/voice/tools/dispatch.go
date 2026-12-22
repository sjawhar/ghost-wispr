package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// searchHits is how many hits dispatch_search gives. searchPage is the most
// Dispatch gives a search: an issue's documents, comments and asks are hits of
// their own, so ten issues take more than ten hits, and a page of 50 takes no
// longer than one of 10 (1.4 s either way, measured on 2026-12-21).
const (
	searchHits = 10
	searchPage = 50
)

func registerReadHandlers(set *Set, cfg *Config) {
	if cfg.Records == nil {
		return
	}
	set.handlers["dispatch_search"] = handler{
		function: Function{
			Name:        "dispatch_search",
			Description: "Search Dispatch work and return up to ten matching items. Each issue comes once, with the snippet that matched it best.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		},
		run: func(ctx context.Context, call *Call) Result { return dispatchSearch(ctx, cfg, call) },
	}
	set.handlers["dispatch_read"] = handler{
		function: Function{
			Name:        "dispatch_read",
			Description: "Read an issue, document, comment, ask, or message named by a dispatch:// reference. A read of an issue already includes its holder, sub-issues, pull requests, open asks, recent comments (not those on asks) and the opening of its spec.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"ref":{"type":"string"}},"required":["ref"],"additionalProperties":false}`),
		},
		run: func(ctx context.Context, call *Call) Result { return dispatchRead(ctx, cfg, call) },
	}
	set.handlers["people"] = handler{
		function: Function{
			Name:        "people",
			Description: "Find existing Dispatch people by name or email. Use this to inspect possible recipients.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		},
		run: func(ctx context.Context, call *Call) Result {
			var args struct {
				Query string `json:"query"`
			}
			if err := decodeArgs(call, &args); err != nil || strings.TrimSpace(args.Query) == "" {
				return refusedResult("people needs a name or email query")
			}
			people, err := cfg.Records.People(ctx, args.Query)
			if err != nil {
				return resultFromError("the Dispatch people request", err)
			}
			return jsonResult(people)
		},
	}
}

func dispatchSearch(ctx context.Context, cfg *Config, call *Call) Result {
	var args struct {
		Query string `json:"query"`
	}
	if err := decodeArgs(call, &args); err != nil || strings.TrimSpace(args.Query) == "" {
		return refusedResult("dispatch_search needs a query")
	}
	if cfg.Records == nil {
		return errorResult(errors.New("dispatch reader is unavailable"))
	}
	hits, err := cfg.Records.Search(ctx, args.Query, searchPage)
	if err != nil {
		return resultFromError("the Dispatch search", err)
	}
	return jsonResult(struct {
		Hits []searchResult `json:"hits"`
	}{Hits: oneHitPerIssue(hits, searchHits)})
}

// searchResult is one hit dispatch_search gives. SnippetRef names the item of
// an issue that Snippet comes from, when that is not the issue itself.
type searchResult struct {
	Kind       string `json:"kind"`
	IssueKey   string `json:"issue_key"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	Snippet    string `json:"snippet"`
	Ref        string `json:"ref"`
	SnippetRef string `json:"snippet_ref,omitempty"`
}

// oneHitPerIssue gives up to limit results, best first: one for each issue,
// which keeps the snippet of the issue's best hit (its issue, a document, a
// comment, an ask or a message), and each hit that belongs to no issue, such
// as a project document, as it is.
func oneHitPerIssue(hits []dispatch.SearchHit, limit int) []searchResult {
	results := make([]searchResult, 0, min(len(hits), limit))
	type best struct {
		result int
		score  float64
	}
	issues := map[string]best{}
	for i := range hits {
		hit := &hits[i]
		ref := canonicalSearchReference(hit.Href, hit.Kind)
		if hit.IssueKey == "" {
			if len(results) < limit {
				results = append(results, searchResult{Kind: hit.Kind, Title: hit.Title, Status: hit.Status, Snippet: hit.Snippet, Ref: ref})
			}
			continue
		}
		issueRef := "dispatch://" + strings.ToUpper(hit.IssueKey)
		snippetRef := ""
		if ref != issueRef {
			snippetRef = ref
		}
		if seen, ok := issues[issueRef]; ok {
			if hit.Snippet != "" && (hit.Score > seen.score || results[seen.result].Snippet == "") {
				results[seen.result].Snippet, results[seen.result].SnippetRef = hit.Snippet, snippetRef
				issues[issueRef] = best{seen.result, hit.Score}
			}
			continue
		}
		if len(results) == limit {
			continue
		}
		issues[issueRef] = best{len(results), hit.Score}
		results = append(results, searchResult{
			Kind: "issue", IssueKey: hit.IssueKey, Title: hit.Title, Status: hit.Status,
			Snippet: hit.Snippet, Ref: issueRef, SnippetRef: snippetRef,
		})
	}
	return results
}

func dispatchRead(ctx context.Context, cfg *Config, call *Call) Result {
	var args struct {
		Ref string `json:"ref"`
	}
	if err := decodeArgs(call, &args); err != nil || strings.TrimSpace(args.Ref) == "" {
		return refusedResult("dispatch_read needs a dispatch:// reference")
	}
	if cfg.Records == nil {
		return errorResult(errors.New("dispatch reader is unavailable"))
	}
	item, err := cfg.Records.Read(ctx, args.Ref)
	if err != nil {
		return resultFromError("the Dispatch read", err)
	}
	return jsonResult(item)
}

func decodeArgs(call *Call, into any) error {
	if len(call.Args) == 0 {
		return errors.New("no arguments")
	}
	return json.Unmarshal(call.Args, into)
}

func jsonResult(value any) Result {
	encoded, err := json.Marshal(value)
	if err != nil {
		return errorResult(err)
	}
	return Result{Status: StatusOK, Output: string(encoded)}
}

// errorResult fails with err, an error of the function set's own: the record
// keeps its text. An error a call to another service returned goes through
// resultFromError or envoyErrorResult instead.
func errorResult(err error) Result {
	return Result{Status: StatusError, Output: errorOutput(err), reason: err.Error()}
}

// refusedResult refuses with message, which the function set wrote.
func refusedResult(message string) Result {
	return Result{Status: StatusRefused, Output: errorOutput(errors.New(message)), reason: message}
}

// resultFromError fails with err, which call returned: a Dispatch read or a
// read of the meeting record. The voice is told err; the record keeps only
// remoteReason, as err can quote what Dispatch answered.
func resultFromError(call string, err error) Result {
	result := Result{Status: StatusError, Output: errorOutput(err), reason: remoteReason(call, err)}
	switch {
	case errors.Is(err, dispatch.ErrUnreachable):
		result.Status = StatusUnreachable
	case dispatch.IsRefused(err):
		result.Status = StatusRefused
	}
	return result
}

func errorOutput(err error) string {
	encoded, marshalErr := json.Marshal(struct {
		Error string `json:"error"`
	}{Error: err.Error()})
	if marshalErr != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return string(encoded)
}

func canonicalSearchReference(href, kind string) string {
	parsed, err := url.Parse(href)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	block := ""
	if strings.HasPrefix(parsed.Fragment, "b-") {
		block = "#" + parsed.Fragment
	}
	query := parsed.Query()
	comment, ask := query.Get("comment"), query.Get("ask")
	if parts[0] == "issues" {
		key := strings.ToUpper(parts[1])
		base := "dispatch://" + key
		switch {
		case len(parts) == 2:
			return base
		case len(parts) == 3 && parts[2] == "spec":
			return issueDocumentSearchReference(base, base+"/spec", block, kind, comment, ask)
		case len(parts) == 4 && parts[2] == "artifacts":
			return issueDocumentSearchReference(base, base+"/artifact/"+parts[3], block, kind, comment, ask)
		case len(parts) == 4 && oneOfSearch(parts[2], "comments", "asks", "messages"):
			return base + "/" + strings.TrimSuffix(parts[2], "s") + "/" + parts[3] + block
		}
	}
	if len(parts) >= 4 && parts[0] == "projects" && parts[2] == "documents" {
		base := "dispatch://" + strings.ToUpper(parts[1]) + "/artifact/" + parts[3]
		return documentSearchReference(base, block, kind, comment, ask)
	}
	return ""
}

func issueDocumentSearchReference(issue, document, block, kind, comment, ask string) string {
	if kind == "ask" && block != "" {
		return document + block
	}
	if comment != "" {
		return issue + "/comment/" + comment
	}
	if ask != "" {
		return issue + "/ask/" + ask
	}
	return document + block
}

func documentSearchReference(base, block, kind, comment, ask string) string {
	if kind == "ask" && block != "" {
		return base + block
	}
	if comment != "" {
		return base + "/comment/" + comment
	}
	if ask != "" {
		return base + "/ask/" + ask
	}
	return base + block
}

func oneOfSearch(value string, choices ...string) bool {
	for _, choice := range choices {
		if value == choice {
			return true
		}
	}
	return false
}
