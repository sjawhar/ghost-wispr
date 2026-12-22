package dispatch

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// MaxIssueReadBytes bounds the JSON of a read of an issue. One question can
// name three issues ("what are these three issues about?"): at 6 KiB each the
// three reads stay near 4,500 tokens for the voice's model, where the whole
// issues the Dispatch CLI prints run 62 to 145 KB each. 6 KiB holds every part
// at its own bound below, a spec's opening of 1,500 bytes (the summary
// sections of the three specs measured run 0.5 to 0.9 KB), three comments,
// three asks and a dozen sub-issues, before any part is cut to fit.
const MaxIssueReadBytes = 6 << 10

const (
	// specSlug is the slug Dispatch gives an issue's primary document. All
	// 240 issues sampled on 2026-12-21 had it, so the spec's text is read
	// beside the issue; another slug costs a second round trip.
	specSlug         = "spec"
	specOpeningBytes = 1500
	excerptBytes     = 300
	titleBytes       = 100
	latestComments   = 3
	maxSubIssues     = 12
	maxPullRequests  = 6
	maxOpenAsks      = 3
	// Fitting the cap cuts comments, asks and titles to textFloor first, then
	// the spec's opening to specFloor, then drops list entries, and only then
	// cuts any text to minTextBytes.
	textFloor    = 120
	specFloor    = 600
	minTextBytes = 40
	cutMarker    = " …[cut]"
	dateLayout   = "2006-01-02 15:04Z"
)

var (
	markdownLink = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	boldMarks    = strings.NewReplacer("**", "")
	githubPull   = regexp.MustCompile(`^https://github\.com/([^/]+/[^/]+)/pull/([0-9]+)`)
)

// issueAnswer is what a read takes of GET /api/v1/issues/{key}.
type issueAnswer struct {
	Issue
	OpenAsks []struct {
		ID              string    `json:"id"`
		Question        string    `json:"question"`
		WaitingOnPerson string    `json:"waiting_on_person"`
		CreatedAt       time.Time `json:"created_at"`
	} `json:"open_asks"`
	Children []struct {
		Key    string `json:"key"`
		Title  string `json:"title"`
		Status string `json:"status"`
	} `json:"children"`
	PullRequest *struct {
		Repo   string `json:"repo"`
		Number int    `json:"number"`
		State  string `json:"state"`
	} `json:"pull_request"`
	ExternalLinks []struct {
		URL string `json:"url"`
	} `json:"external_links"`
	CommentCount int `json:"comment_count"`
}

type commentEntry struct {
	ID        string     `json:"id"`
	Author    Actor      `json:"author"`
	CreatedAt time.Time  `json:"created_at"`
	DeletedAt *time.Time `json:"deleted_at"`
	Body      string     `json:"body"`
}

// commentThreads is one page of GET /api/v1/issues/{key}/comments?order=activity:
// the threads with the newest last activity first.
type commentThreads struct {
	Threads []struct {
		Comment commentEntry   `json:"comment"`
		Replies []commentEntry `json:"replies"`
	} `json:"threads"`
}

type specText struct {
	Markdown string `json:"markdown"`
	Version  int    `json:"version"`
}

// readIssue reads the issue, its newest comment threads and its spec's text
// at once, so that the read takes one Dispatch round trip, and digests them
// within MaxIssueReadBytes. Only the issue's own read failing fails it.
func (c *Client) readIssue(ctx context.Context, ref *reference) (Item, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	key := ref.issue
	base := "/api/v1/issues/" + key
	var (
		reads                         sync.WaitGroup
		issue                         issueAnswer
		threads                       commentThreads
		spec                          specText
		issueErr, threadsErr, specErr error
	)
	reads.Go(func() {
		// The read shows no count of the references to the issue, which
		// Dispatch then does not count.
		if issueErr = c.get(ctx, "issue", base, url.Values{"referenced_by_count": {"none"}}, &issue); issueErr != nil {
			cancel()
		}
	})
	reads.Go(func() {
		params := url.Values{"order": {"activity"}, "limit": {strconv.Itoa(latestComments)}}
		threadsErr = c.get(ctx, "comments", base+"/comments", params, &threads)
	})
	reads.Go(func() {
		specErr = c.get(ctx, "document", base+"/artifacts/"+specSlug+"/text", nil, &spec)
	})
	reads.Wait()
	if issueErr != nil {
		return Item{}, issueErr
	}
	switch slug := issue.PrimaryDocument(); slug {
	case specSlug:
	case "":
		spec, specErr = specText{}, nil
	default:
		spec = specText{}
		specErr = c.get(ctx, "document", base+"/artifacts/"+slug+"/text", nil, &spec)
	}

	digest := &IssueDigest{
		Assignee:     issue.Assignee,
		Holder:       holder(&issue.Issue),
		SubIssues:    subIssues(&issue),
		PullRequests: pullRequests(&issue),
		OpenAsks:     openAsks(key, &issue),
	}
	if specErr != nil {
		digest.Unread = append(digest.Unread, "spec")
	} else if strings.TrimSpace(spec.Markdown) != "" {
		digest.Spec = &SpecOpening{Ref: "dispatch://" + key + "/spec", Version: spec.Version, Opening: excerpt(spec.Markdown, specOpeningBytes)}
	}
	if threadsErr != nil {
		digest.Unread = append(digest.Unread, "comments")
	} else {
		digest.Comments = newestComments(key, &threads, issue.CommentCount)
	}
	item := Item{Kind: string(referenceIssue), Ref: ref.ref, Title: issue.Title, Status: issue.Status, Issue: digest}
	fit(&item, MaxIssueReadBytes)
	return item, nil
}

// holder is the issue's claim holder: a session's title with Dispatch's
// judgment of it, or a person's email.
func holder(issue *Issue) string {
	if issue.Claim == nil {
		return ""
	}
	name := issue.Claim.Actor.Title()
	if issue.HolderState != "" {
		name += " (" + issue.HolderState + ")"
	}
	return name
}

func subIssues(issue *issueAnswer) *SubIssues {
	if len(issue.Children) == 0 {
		return nil
	}
	list := &SubIssues{Items: make([]SubIssue, 0, len(issue.Children))}
	for _, done := range []bool{false, true} {
		for _, child := range issue.Children {
			if (child.Status == "done") != done {
				continue
			}
			if done {
				list.Done++
			}
			list.Items = append(list.Items, SubIssue{Key: child.Key, Title: excerpt(child.Title, titleBytes), Status: child.Status})
		}
	}
	if len(list.Items) > maxSubIssues {
		list.More = len(list.Items) - maxSubIssues
		list.Items = list.Items[:maxSubIssues]
	}
	return list
}

// pullRequests lists the issue's own pull request first, with the state
// Dispatch tracks, then each other GitHub pull request its links name.
func pullRequests(issue *issueAnswer) *PullRequests {
	var items []PullRequest
	if pr := issue.PullRequest; pr != nil && pr.Repo != "" && pr.Number > 0 {
		items = append(items, PullRequest{Ref: pr.Repo + "#" + strconv.Itoa(pr.Number), State: pr.State})
	}
	for _, link := range issue.ExternalLinks {
		match := githubPull.FindStringSubmatch(link.URL)
		if match == nil {
			continue
		}
		ref := match[1] + "#" + match[2]
		if !slices.ContainsFunc(items, func(pr PullRequest) bool { return pr.Ref == ref }) {
			items = append(items, PullRequest{Ref: ref})
		}
	}
	if len(items) == 0 {
		return nil
	}
	list := &PullRequests{Items: items}
	if len(items) > maxPullRequests {
		list.More = len(items) - maxPullRequests
		list.Items = items[:maxPullRequests]
	}
	return list
}

func openAsks(key string, issue *issueAnswer) *OpenAsks {
	if len(issue.OpenAsks) == 0 {
		return nil
	}
	shown := min(len(issue.OpenAsks), maxOpenAsks)
	list := &OpenAsks{Items: make([]OpenAsk, 0, shown), More: len(issue.OpenAsks) - shown}
	for _, ask := range issue.OpenAsks[:shown] {
		list.Items = append(list.Items, OpenAsk{
			Ref: "dispatch://" + key + "/ask/" + ask.ID, WaitingOn: ask.WaitingOnPerson,
			Asked: date(ask.CreatedAt), Question: excerpt(ask.Question, excerptBytes),
		})
	}
	return list
}

// newestComments is the newest comments of the threads read, newest first;
// a deleted comment is none. total is the issue's comment count.
func newestComments(key string, threads *commentThreads, total int) *LatestComments {
	var entries []commentEntry
	for i := range threads.Threads {
		entries = append(entries, threads.Threads[i].Comment)
		entries = append(entries, threads.Threads[i].Replies...)
	}
	entries = slices.DeleteFunc(entries, func(entry commentEntry) bool {
		return entry.DeletedAt != nil || strings.TrimSpace(entry.Body) == ""
	})
	if len(entries) == 0 && total == 0 {
		return nil
	}
	slices.SortStableFunc(entries, func(a, b commentEntry) int { return b.CreatedAt.Compare(a.CreatedAt) })
	entries = entries[:min(len(entries), latestComments)]
	list := &LatestComments{Items: make([]Comment, 0, len(entries)), More: max(total-len(entries), 0)}
	for i := range entries {
		entry := &entries[i]
		list.Items = append(list.Items, Comment{
			Ref: "dispatch://" + key + "/comment/" + entry.ID, Author: entry.Author.Title(),
			At: date(entry.CreatedAt), Excerpt: excerpt(entry.Body, excerptBytes),
		})
	}
	return list
}

func date(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.UTC().Format(dateLayout)
}

// excerpt is markdown as plain words, each link as its words, no bold marks,
// and each run of white space as one space, cut to limit bytes.
func excerpt(markdown string, limit int) string {
	text := strings.Join(strings.Fields(boldMarks.Replace(markdownLink.ReplaceAllString(markdown, "$1"))), " ")
	if len(text) <= limit {
		return text
	}
	return cut(text, limit)
}

// cut shortens text to at most limit bytes ending with the cut marker, at a
// space when one falls in the last quarter of what it keeps. A text already
// cut is cut again from its own words.
func cut(text string, limit int) string {
	text = strings.TrimSuffix(text, cutMarker)
	keep := min(max(limit-len(cutMarker), 0), len(text))
	for keep > 0 && keep < len(text) && !utf8.RuneStart(text[keep]) {
		keep--
	}
	if space := strings.LastIndexByte(text[:keep], ' '); space > 0 && space >= keep*3/4 {
		keep = space
	}
	return text[:keep] + cutMarker
}

// fit shortens the item until its JSON is at most limit bytes: comments, asks
// and sub-issue titles to textFloor, longest first; then the spec's opening to
// specFloor; then lists, dropping their last entries; then any text, the
// title included, to minTextBytes. A cut text ends with the cut marker and a
// dropped entry counts in its list's More, so no part shrinks without a mark.
func fit(item *Item, limit int) {
	digest := item.Issue
	for {
		encoded, err := json.Marshal(item)
		if err != nil || len(encoded) <= limit {
			return
		}
		over := len(encoded) - limit
		switch {
		case shorten(longestText(item, false), textFloor, over):
		case digest.Spec != nil && shorten(&digest.Spec.Opening, specFloor, over):
		case dropLast(digest):
		case shorten(longestText(item, true), minTextBytes, over):
		default:
			return
		}
	}
}

// shorten cuts text by over bytes, to no fewer than floor, and reports whether
// it was longer than floor. Each byte the cut removes is at least one byte of
// the JSON.
func shorten(text *string, floor, over int) bool {
	if len(*text) <= floor {
		return false
	}
	*text = cut(*text, max(len(*text)-over, floor))
	return true
}

// longestText is the longest comment, ask question or sub-issue title, or,
// with all, of those, the spec's opening and the title.
func longestText(item *Item, all bool) *string {
	none := ""
	longest := &none
	consider := func(text *string) {
		if len(*text) > len(*longest) {
			longest = text
		}
	}
	digest := item.Issue
	if all {
		consider(&item.Title)
		if digest.Spec != nil {
			consider(&digest.Spec.Opening)
		}
	}
	if digest.SubIssues != nil {
		for i := range digest.SubIssues.Items {
			consider(&digest.SubIssues.Items[i].Title)
		}
	}
	if digest.OpenAsks != nil {
		for i := range digest.OpenAsks.Items {
			consider(&digest.OpenAsks.Items[i].Question)
		}
	}
	if digest.Comments != nil {
		for i := range digest.Comments.Items {
			consider(&digest.Comments.Items[i].Excerpt)
		}
	}
	return longest
}

// dropLast drops the last entry of the first list that has one, in the order
// sub-issues, pull requests, open asks, comments, and counts it in More.
func dropLast(digest *IssueDigest) bool {
	return (digest.SubIssues != nil && dropOne(&digest.SubIssues.Items, &digest.SubIssues.More)) ||
		(digest.PullRequests != nil && dropOne(&digest.PullRequests.Items, &digest.PullRequests.More)) ||
		(digest.OpenAsks != nil && dropOne(&digest.OpenAsks.Items, &digest.OpenAsks.More)) ||
		(digest.Comments != nil && dropOne(&digest.Comments.Items, &digest.Comments.More))
}

func dropOne[T any](items *[]T, more *int) bool {
	if len(*items) == 0 {
		return false
	}
	*items = (*items)[:len(*items)-1]
	*more++
	return true
}
