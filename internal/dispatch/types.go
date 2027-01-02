package dispatch

// Item is one Dispatch item read by a voice function.
type Item struct {
	Kind   string `json:"kind"`
	Ref    string `json:"ref"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Text   string `json:"text"`
	// Issue is the rest of a read of an issue, nil for every other kind.
	Issue *IssueDigest `json:"issue,omitempty"`
}

// IssueDigest is what a person needs to talk about an issue, beside its title
// and status. Dispatch keeps an issue's description as its spec, the primary
// document, so Spec carries its opening. A part cut short ends its text with
// the cut marker or counts what it leaves out in More, and Unread names each
// part Dispatch did not answer, so that a missing part never reads as none.
type IssueDigest struct {
	Assignee       string          `json:"assignee,omitempty"`
	Holder         string          `json:"holder,omitempty"`
	Spec           *SpecOpening    `json:"spec,omitempty"`
	SubIssues      *SubIssues      `json:"sub_issues,omitempty"`
	PullRequests   *PullRequests   `json:"pull_requests,omitempty"`
	OpenAsks       *OpenAsks       `json:"open_asks,omitempty"`
	RecentComments *RecentComments `json:"recent_comments,omitempty"`
	Unread         []string        `json:"unread,omitempty"`
}

// SpecOpening is the start of an issue's spec, at Version.
type SpecOpening struct {
	Ref     string `json:"ref"`
	Version int    `json:"version,omitempty"`
	Opening string `json:"opening"`
}

// SubIssues lists an issue's children, open ones first; Done counts the done
// ones, listed or not.
type SubIssues struct {
	Done  int        `json:"done"`
	Items []SubIssue `json:"items"`
	More  int        `json:"more,omitempty"`
}

// SubIssue is one child issue.
type SubIssue struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

// PullRequests lists the pull requests an issue links. Dispatch tracks the
// state of the issue's own pull request; another linked one has none.
type PullRequests struct {
	Items []PullRequest `json:"items"`
	More  int           `json:"more,omitempty"`
}

// PullRequest is one GitHub pull request, named owner/repo#number.
type PullRequest struct {
	Ref   string `json:"ref"`
	State string `json:"state,omitempty"`
}

// OpenAsks lists the asks still open on an issue.
type OpenAsks struct {
	Items []OpenAsk `json:"items"`
	More  int       `json:"more,omitempty"`
}

// OpenAsk is one open ask: who it waits on, when it was asked, and the start
// of its question.
type OpenAsk struct {
	Ref       string `json:"ref"`
	WaitingOn string `json:"waiting_on,omitempty"`
	Asked     string `json:"asked"`
	Question  string `json:"question"`
}

// RecentComments lists recent comments of an issue, newest first: the
// newest that are not deleted among the comment threads with the latest
// activity. A comment on an ask is not one of them; the open asks are listed
// beside them. More counts the issue's other comments, as Dispatch's comment
// count gives them.
type RecentComments struct {
	Items []Comment `json:"items"`
	More  int       `json:"more,omitempty"`
}

// Comment is one comment: its author, when it was written, and its start.
type Comment struct {
	Ref     string `json:"ref"`
	Author  string `json:"author"`
	At      string `json:"at"`
	Excerpt string `json:"excerpt"`
}

// Person is an existing Dispatch person available as an ask recipient.
type Person struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// NewIssue is an issue the Pi creates in Dispatch.
type NewIssue struct {
	Project string `json:"project"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Parent  string `json:"parent"`
	Actor   string `json:"actor"`
}

// NewAsk is an ask the Pi opens in Dispatch.
type NewAsk struct {
	Text    string `json:"text"`
	AskedOf string `json:"asked_of"`
	Actor   string `json:"actor"`
}

// Created is Dispatch's identity for a newly created item. A write may return
// this identity with an error when creation succeeded but its result is unconfirmed.
type Created struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Link string `json:"link"`
}

// Refusal is a non-success Dispatch answer without its body text.
type Refusal struct {
	Status int
	Code   string
}

// RouteGone reports whether Dispatch refused the address, not the request:
// the route has ended (410 API_ROUTE_ENDED, or API_V1_ENDED for a route of
// /api/v1) or Dispatch serves no such route (404 NO_ROUTE). Dispatch stored
// nothing, and the route that took its place may take the same request.
func (r *Refusal) RouteGone() bool {
	switch r.Status {
	case 410:
		return r.Code == "API_ROUTE_ENDED" || r.Code == "API_V1_ENDED"
	case 404:
		return r.Code == "NO_ROUTE"
	default:
		return false
	}
}
