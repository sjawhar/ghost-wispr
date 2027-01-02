package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

type personWriter struct{ f *Functions }

//nolint:gocritic // Writer takes NewIssue by value.
func (p personWriter) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	key, err := sendWrite(ctx, p.f, "", false, func(ctx context.Context) (string, error) {
		return p.f.cfg.Dispatch.CreateIssue(ctx, &n, p.f.cfg.Signature)
	})
	if key == "" {
		return dispatch.Created{}, err
	}
	return dispatch.Created{Key: key, Link: "dispatch://" + key}, err
}

func (p personWriter) ResolveComment(ctx context.Context, on *tools.CommentTarget) error {
	on.Issue = strings.ToUpper(on.Issue)
	on.Title = on.Issue
	if on.Ask == "" {
		return nil
	}
	id, err := p.f.askID(on.Ask)
	if err != nil {
		return &tools.WriteError{Status: tools.StatusRefused, Message: err.Error()}
	}
	a, err := p.f.cfg.Dispatch.ReadAsk(ctx, id)
	if err != nil {
		return &tools.WriteError{Status: tools.StatusError, Message: err.Error()}
	}
	if a.IssueKey == "" {
		return &tools.WriteError{Status: tools.StatusRefused, Message: "This ask is on a project's document. Use tell_agent to send the caller's words to the agent that asked."}
	}
	on.Ask, on.Issue, on.Title = id, a.IssueKey, Plain(a.Title())
	return nil
}

func (p personWriter) Comment(ctx context.Context, issue, text string) (dispatch.Created, error) {
	return p.CommentThread(ctx, &tools.CommentTarget{Issue: issue}, text)
}

func (p personWriter) CommentThread(ctx context.Context, on *tools.CommentTarget, text string) (dispatch.Created, error) {
	var replySession string
	if on.Ask == "" && on.ReplyTo != "" {
		head, err := p.f.cfg.Dispatch.commentHead(ctx, on.ReplyTo)
		if err != nil {
			return dispatch.Created{}, &tools.WriteError{Status: tools.StatusError, Message: err.Error()}
		}
		if head.IssueKey != on.Issue {
			return dispatch.Created{}, &tools.WriteError{Status: tools.StatusRefused, Message: fmt.Sprintf("That comment is not on %s, so nothing was written. Read the issue again and reply to one of its comments.", on.Issue)}
		}
		if head.Author.Kind == "session" && head.Author.ID != phoneSessionID {
			replySession = head.Author.ID
		}
	}
	id, err := sendWrite(ctx, p.f, "", false, func(ctx context.Context) (string, error) {
		return p.f.cfg.Dispatch.Comment(ctx, on.Issue, text, on.Ask, on.ReplyTo, p.f.cfg.Signature, replySession)
	})
	if err != nil {
		return dispatch.Created{}, err
	}
	return dispatch.Created{ID: id, Key: on.Issue, Link: "dispatch://" + on.Issue + "/comment/" + id}, nil
}

func (p personWriter) DeleteComment(ctx context.Context, id string) error {
	_, err := sendWrite(ctx, p.f, "", true, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, p.f.cfg.Dispatch.DeleteComment(ctx, id, p.f.cfg.Signature)
	})
	return err
}

func (p personWriter) CloseIssue(ctx context.Context, key, reason string) error {
	if !issueKey(key) {
		return errors.New("an issue key is a project key, a dash and a number")
	}
	d := p.f.cfg.Dispatch
	path := "/api/v2/issues/" + key
	noteKey := uuid.NewSHA1(uuid.NameSpaceURL, []byte("dispatch://"+key+"/voice-withdrawal-reason")).String()
	actor := voiceActor(p.f.cfg.Signature)
	_, err := sendWrite(ctx, p.f, noteKey, false, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, d.call(ctx, http.MethodPost, "comment", "/api/v2/comments", map[string]any{"issue": key, "body": reason, "actor": actor}, nil)
	})
	if err != nil {
		return err
	}
	_, err = sendWrite(ctx, p.f, "", false, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, d.call(ctx, http.MethodPatch, "issue", path, map[string]any{"status": "done", "actor": actor}, nil)
	})
	return err
}

func (f *Functions) noteWrite(call *tools.Call, r *tools.Result) {
	row, on, ok := f.set.RecordedWrite(call)
	if !ok || (row.Text == "" && r.Status != tools.StatusOK) {
		return
	}
	var out struct {
		To, On, Title, Error string
		Waits                string `json:"not_delivered_yet"`
	}
	if json.Unmarshal([]byte(r.Output), &out) != nil {
		return
	}
	n := Note{Kind: "sent", Title: on, Text: strings.TrimSuffix(row.Text, "\n\n"+f.cfg.Signature), Waits: out.Waits}
	for _, title := range []string{out.To, out.On, out.Title} {
		if title != "" {
			n.Title = title
			break
		}
	}
	switch r.Status {
	case tools.StatusOK:
		switch call.Name {
		case "comment":
			n.Text = "commented: " + n.Text
		case "file_issue":
			n.Text = "created the issue"
		case "undo":
			n.Text = "took back the write"
		}
	case tools.StatusUnknown:
		n.Kind, n.Text = "unknown", out.Error
	default:
		n.Kind, n.Text = "failed", out.Error
	}
	f.note(&n)
}
