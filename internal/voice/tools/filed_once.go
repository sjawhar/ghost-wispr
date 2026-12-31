package tools

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// issueKey is an issue that the room asked for in a recorder session. Capitals
// and spaces make no other project or title.
type issueKey struct{ session, project, title string }

func issueOf(session, project, title string) issueKey {
	return issueKey{session, strings.ToLower(project), strings.ToLower(strings.Join(strings.Fields(title), " "))}
}

// filing is the call that files an issue. done is closed when that call has
// ended, and created is then the issue there is, if any.
type filing struct {
	issue   issueKey
	done    chan struct{}
	act     string
	created dispatch.Created
}

// filedAlready is what c is told when another call has filed issue: that issue.
// It waits for a call that is filing it now. When there is none, or it filed
// nothing, or the room had it undone, ok is false, and with claim c is the call
// that files it, until endFiling.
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
		s.mu.Lock()
		_, undone := s.undone[issue.session][f.act]
		if f.created.Key != "" && !undone {
			s.mu.Unlock()
			return alreadyFiled(f), true
		}
		if s.filings[issue] == f {
			delete(s.filings, issue)
		}
		s.mu.Unlock()
	}
}

// endFiling records what c, which has ended with result, has filed. It returns
// what the voice is told: result, and the issue with the same title that there is
// in another project, since the room can have said no to that one just after it
// was filed.
func (s *Set) endFiling(c *Call, result Result) Result {
	if c.filing == nil {
		return result
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.filing.act, c.filing.created = c.act, c.created
	close(c.filing.done)
	if result.Status != StatusOK {
		return result
	}
	for issue, f := range s.filings {
		if _, undone := s.undone[issue.session][f.act]; undone || f.created.Key == "" || issue.session != c.filing.issue.session || issue.title != c.filing.issue.title || issue.project == c.filing.issue.project {
			continue
		}
		return jsonResult(struct {
			Act  string `json:"act"`
			Key  string `json:"key"`
			Link string `json:"link"`
			Also string `json:"also_filed"`
		}{c.act, c.created.Key, c.created.Link, "An issue with this title is also in another project, as " + f.created.Key + " (act " + f.act + "). Tell the room both keys."})
	}
	return result
}

// alreadyFiled is a refusal, since its call files nothing, that tells the voice
// no error: the room has its issue.
func alreadyFiled(f *filing) Result {
	why := "This issue is filed already, as " + f.created.Key + ". This call filed nothing more. Tell the room that it is filed as " + f.created.Key + "."
	out, err := json.Marshal(struct {
		Filed string `json:"already_filed"`
		Act   string `json:"act"`
		Key   string `json:"key"`
		Link  string `json:"link"`
	}{why, f.act, f.created.Key, f.created.Link})
	if err != nil {
		return errorResult(err)
	}
	return Result{Status: StatusRefused, Output: string(out), reason: why}
}
