package tools

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// issueKey is an issue that the room asked for in a recorder session. Capitals,
// spaces, points and hyphens make no other project or title (plainWords), also
// where there is no snapshot of the project keys to find the key in.
type issueKey struct{ session, project, title string }

func issueOf(session, project, title string) issueKey {
	return issueKey{session, sameAs(project), sameAs(title)}
}

// sameAs is what tells text apart from others of its kind: its plain words, or,
// when it has none, as "?!" has none, its own marks. Titles of marks alone are
// then no one issue.
func sameAs(text string) string {
	if words := plainWords(text); words != "" {
		return words
	}
	return "\x00" + strings.Join(strings.Fields(text), " ")
}

// filing is the call that files an issue. done is closed when that call has
// ended, and created is then the issue there is, if any. With unanswered,
// Dispatch can have made it. title and exchange are the issue's title as the
// voice wrote it and the call's exchange, once Dispatch gave it a key or no
// clear answer (noteFiled).
type filing struct {
	issue      issueKey
	done       chan struct{}
	act        string
	created    dispatch.Created
	unanswered bool
	title      string
	exchange   int
}

// unanswered reports whether Dispatch can have done a write that was sent and
// ended with err: no answer came, or none that says, as with a 408 or most 5xx.
// Without a connection, or with a 503, nothing took the write.
func unanswered(ctx context.Context, err error) bool {
	var network *net.OpError
	if errors.As(err, &network) && network.Op == "dial" {
		return false
	}
	var refusal *dispatch.Refusal
	if errors.As(err, &refusal) {
		return refusal.Status == http.StatusRequestTimeout || refusal.Status >= http.StatusInternalServerError && refusal.Status != http.StatusServiceUnavailable
	}
	return errors.Is(err, dispatch.ErrUnreachable) || errors.Is(err, dispatch.ErrUnreadable) || err != nil && ctx.Err() != nil
}

// filedAlready is what c is told when another call has filed issue: that issue.
// It waits for a call that is filing it now. While an undo of that issue is
// open, c is told so and files nothing: the filing stays, as the undo can fail.
// When there is none, or it filed nothing, or the room had it undone, ok is
// false, and with claim c is the call that files it, until endFiling.
func (s *Set) filedAlready(ctx context.Context, c *Call, issue issueKey, claim bool) (told Result, ok bool) {
	for {
		s.mu.Lock()
		f := s.filings[issue]
		if f == nil {
			if claim {
				c.filing = &filing{issue: issue, done: make(chan struct{})}
				s.filings[issue] = c.filing
			}
			s.mu.Unlock()
			return Result{}, false
		}
		s.mu.Unlock()
		select {
		case <-f.done:
		case <-ctx.Done():
			return Result{Status: StatusCancelled}, true
		}
		if f.unanswered {
			return refusedResult("This call filed nothing: Dispatch gave no answer when this issue was sent to it before, so the issue can be there. Tell the room to look for it in Dispatch. If it is not there, they can add it in Dispatch themselves."), true
		}
		s.mu.Lock()
		if s.filedLocked(f) {
			s.mu.Unlock()
			return alreadyFiled(f), true
		}
		if _, undone := s.undone[f.issue.session][f.act]; f.created.Key != "" && !undone && s.undoingLocked(f) {
			s.mu.Unlock()
			return refusedResult("This call filed nothing: " + f.created.Key + ", the same issue, is being undone now. Call file_issue again when the undo has ended."), true
		}
		if s.filings[issue] == f {
			delete(s.filings, issue)
		}
		s.mu.Unlock()
	}
}

// filedLocked reports whether f filed its issue: Dispatch gave it a key, and
// the room has not had it undone, nor has an undo of it open. Where that undo
// then fails, the issue stays open beside any issue filed meanwhile under
// another title (filedAlready files no same title while the undo is open), and
// the voice is told that the undo failed. s.mu is held.
func (s *Set) filedLocked(f *filing) bool {
	_, undone := s.undone[f.issue.session][f.act]
	return f.created.Key != "" && !undone && !s.undoingLocked(f)
}

// endFiling records what c, which has ended with result, has filed. It returns
// what the voice is told: result, or, where an issue with the same title is in
// another project, a result that starts with both keys for the room, since the
// room can have said no to that one just after it was filed. A filed issue
// answers the question about it, and later calls for its title read the
// meeting from their own exchange.
func (s *Set) endFiling(c *Call, result Result) Result {
	if c.filing == nil {
		return result
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.filing.act, c.filing.created, c.filing.unanswered = c.act, c.created, c.unanswered
	close(c.filing.done)
	if r := c.review; r != nil {
		// What can be in Dispatch has spent the room's answers.
		written := result.Status == StatusOK || c.unanswered || c.created.Link != ""
		if st := s.stateLocked(r.session); result.Status == StatusOK {
			delete(st.first, r.issue.title)
			if q := st.question; q != nil && answeredBy(q, r) {
				st.question = nil
			}
		}
		s.settleAsksLocked(r, written)
	}
	if result.Status != StatusOK {
		return result
	}
	for issue, f := range s.filings {
		if !s.filedLocked(f) || issue.session != c.filing.issue.session || issue.title != c.filing.issue.title || issue.project == c.filing.issue.project {
			continue
		}
		key := c.created.Key
		filed := "The issue is filed as " + key + ", and the room has not heard it. Tell the room exactly this: \"Filed as " + key + ". An issue with this title is also filed as " + f.created.Key + ".\""
		return jsonResult(struct {
			Filed string `json:"filed"`
			Act   string `json:"act"`
			Key   string `json:"key"`
			Link  string `json:"link"`
			Also  string `json:"also_filed"`
		}{filed, c.act, key, c.created.Link, "An issue with this title is also in another project, as " + f.created.Key + " (act " + f.act + ")."})
	}
	return result
}

// alreadyFiled is a refusal, since its call files nothing, that tells the voice
// no error: the room has its issue.
func alreadyFiled(f *filing) Result {
	why := "This issue is filed already, as " + f.created.Key + ". This call filed nothing more. Tell the room that it is filed as " + f.created.Key + "."
	result := jsonResult(struct {
		Filed string `json:"already_filed"`
		Act   string `json:"act"`
		Key   string `json:"key"`
		Link  string `json:"link"`
	}{why, f.act, f.created.Key, f.created.Link})
	result.Status, result.reason = StatusRefused, why
	return result
}

// filedInLocked is the issues that calls of r's session filed in r's project,
// in the exchanges that r reads, and that the room has not had undone, or
// whose write Dispatch gave no clear answer to (unanswered), in the order of
// their titles. s.mu is held.
func (s *Set) filedInLocked(r *review) []*filing {
	var filed []*filing
	for issue, f := range s.filings {
		if issue.session == r.session && issue.project == r.issue.project && f.exchange >= r.from && (s.filedLocked(f) || f.unanswered) {
			filed = append(filed, f)
		}
	}
	slices.SortFunc(filed, func(a, b *filing) int { return strings.Compare(a.title, b.title) })
	return filed
}

// undoingLocked reports whether a running call of f's session undoes f's
// act. s.mu is held.
func (s *Set) undoingLocked(f *filing) bool {
	for _, call := range s.calls {
		if call.undoes != "" && call.undoes == f.act && call.session == f.issue.session {
			return true
		}
	}
	return false
}

// titlesOf is the titles of filed, or nil.
func titlesOf(filed []*filing) []string {
	var titles []string
	for _, f := range filed {
		titles = append(titles, f.title)
	}
	return titles
}

// filedResult is a refusal, as alreadyFiled is, for a call whose issue the
// request check finds among filed (not empty), under another title: it is in
// Dispatch already, as which key and title, and another issue is filed when
// the room says that it means another one. Where Dispatch gave a write among
// them no clear answer, the voice is given no key: it has the room look in
// Dispatch, as for the same title (filedAlready). s.mu is held.
func filedResult(filed []*filing) Result {
	var as, keys, lost []string
	for _, f := range filed {
		if f.unanswered {
			lost = append(lost, strconv.Quote(f.title))
			continue
		}
		as = append(as, f.created.Key+" "+strconv.Quote(f.title))
		keys = append(keys, f.created.Key)
	}
	const another = " If the room says that it means another issue, call file_issue again for it."
	if len(lost) > 0 {
		why := "This call filed nothing: Dispatch gave no answer when this issue was sent to it before, as " + oneOf(lost) + ", so the issue can be there."
		tell := "Tell the room to look for it in Dispatch."
		if len(keys) > 0 {
			why += " Or it is in Dispatch already, as " + oneOf(as) + "."
			tell = "Tell the room to look for it in Dispatch, or that it is filed as " + oneOf(keys) + "."
		}
		return refusedResult(why + " " + tell + another)
	}
	why := "This issue is in Dispatch already, as " + oneOf(as) + ". This call filed nothing more. Tell the room that it is filed as " + oneOf(keys) + "." + another
	out := struct {
		Filed string `json:"already_filed"`
		Act   string `json:"act,omitempty"`
		Key   string `json:"key,omitempty"`
		Link  string `json:"link,omitempty"`
	}{Filed: why}
	if len(filed) == 1 {
		out.Act, out.Key, out.Link = filed[0].act, filed[0].created.Key, filed[0].created.Link
	}
	result := jsonResult(out)
	result.Status, result.reason = StatusRefused, why
	return result
}

// oneOf is the one of items, or "one of" them all.
func oneOf(items []string) string {
	if len(items) == 1 {
		return items[0]
	}
	return "one of " + strings.Join(items, ", ")
}

// takeTurn waits for the turn to write a filing in project (as issueKey has
// it) of session, and holds it until release: one filing there at a time, so
// the check right before each write sees every issue filed there before it.
// The wait ends with ctx. s.mu is not held.
func (s *Set) takeTurn(ctx context.Context, session, project string) (release func(), err error) {
	at := issueKey{session: session, project: project}
	s.mu.Lock()
	turn := s.writing[at]
	if turn == nil {
		turn = make(chan struct{}, 1)
		s.writing[at] = turn
	}
	s.mu.Unlock()
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-turn
		return nil, err
	}
	return func() { <-turn }, nil
}

// noteFiled records in the filing of a's issue what its write created, or
// that Dispatch gave it no clear answer (unanswered), before the turn to
// write passes on, so the next check is told of it. s.mu is not held.
func (s *Set) noteFiled(ctx context.Context, a *Act, created dispatch.Created, err error) {
	r := a.review
	lost := a.sent && created.Link == "" && unanswered(ctx, err)
	if r == nil || created.Key == "" && !lost {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.filings[r.issue]; f != nil {
		f.created, f.act, f.title, f.exchange, f.unanswered = created, a.ID, a.Title, a.Exchange, lost
	}
}
