package envoy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Sessions lists live and unresponsive Envoy sessions that match title and dir.
func (l *Listener) Sessions(ctx context.Context, title, dir string) ([]ListedSession, error) {
	query := url.Values{"include": {string(StateUnresponsive)}}
	if title != "" {
		query.Set("title", title)
	}
	if dir != "" {
		query.Set("dir", dir)
	}
	var rows []struct {
		SessionID string   `json:"session_id"`
		State     string   `json:"state"`
		Title     string   `json:"title"`
		Dir       string   `json:"dir"`
		Roles     []string `json:"roles"`
		LastSeen  int64    `json:"last_seen"`
	}
	if err := l.do(ctx, http.MethodGet, "/v1/sessions", query, nil, &rows); err != nil {
		return nil, err
	}
	sessions := make([]ListedSession, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		session := ListedSession{SessionID: row.SessionID, State: SessionState(row.State), Title: row.Title, Dir: row.Dir, Roles: row.Roles}
		if row.LastSeen > 0 {
			session.LastSeen = time.UnixMilli(row.LastSeen)
		}
		sessions = append(sessions, session)
	}
	return sessions, nil
}

// Live reports whether the role has a live holder.
func (h *RoleHolder) Live() bool { return h.Holder != "" && h.HolderState == StateLive }

var (
	roleToken  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	projectKey = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,9}$`)
)

const noProject = "_"

// ValidRole validates a role name accepted by the Envoy listener.
func ValidRole(role string) error {
	project, name, qualified := strings.Cut(role, ".")
	if !qualified || (!projectKey.MatchString(project) && project != noProject) || name == "" || strings.Contains(name, ".") {
		project, name = "", role
	}
	own := legionRoleProject(name)
	if !roleToken.MatchString(name) || (project != "" && own != noProject && project != own) {
		return errors.New("envoy: no role: a role is a role name (lower-case letters, digits, - and _), alone or after its project's key and a dot")
	}
	return nil
}

func legionRoleProject(role string) string {
	rest, found := strings.CutPrefix(role, "legion-")
	if !found {
		return noProject
	}
	token, after, found := strings.Cut(rest, "-")
	if !found || after == "" || token == "" || strings.Trim(token, "abcdefghijklmnopqrstuvwxyz0123456789") != "" || !projectKey.MatchString(strings.ToUpper(token)) {
		return noProject
	}
	return strings.ToUpper(token)
}

// Role reads the current or last holder of a role.
func (l *Listener) Role(ctx context.Context, role string) (RoleHolder, error) {
	if err := ValidRole(role); err != nil {
		return RoleHolder{}, err
	}
	var answer struct {
		Role        string `json:"role"`
		Holder      string `json:"holder"`
		HolderState string `json:"holder_state"`
		Title       string `json:"title"`
		Reason      string `json:"reason"`
		LastSeen    *int64 `json:"last_seen"`
	}
	err := l.do(ctx, http.MethodGet, "/v1/roles/"+role, nil, nil, &answer)
	var listenerErr *ListenerError
	if errors.As(err, &listenerErr) && listenerErr.Status == http.StatusNotFound {
		if decodeErr := json.Unmarshal(listenerErr.Body, &answer); decodeErr != nil {
			return RoleHolder{}, fmt.Errorf("envoy: decode the 404 of role %s: %w", role, decodeErr)
		}
	} else if err != nil {
		return RoleHolder{}, err
	}
	holder := RoleHolder{Role: role, Holder: answer.Holder, HolderState: SessionState(answer.HolderState), Title: answer.Title, Reason: answer.Reason}
	if answer.LastSeen != nil && *answer.LastSeen > 0 {
		holder.LastSeen = time.UnixMilli(*answer.LastSeen)
	}
	return holder, nil
}

func (r Reply) fields() (any, string) {
	switch r {
	case ReplyOptional:
		return "optional", "med"
	case ReplyNone:
		return false, "med"
	default:
		return "required", "high"
	}
}

// Publish sends a message to a live role holder without retaining it for a later holder.
func (s *Session) Publish(ctx context.Context, request *PublishRequest) (PublishResult, error) {
	return s.Listener.publish(ctx, s.cfg.SessionID, request)
}

// publish sends a message from session from to a live role holder without
// retaining it for a later holder.
func (l *Listener) publish(ctx context.Context, from string, request *PublishRequest) (PublishResult, error) {
	if err := ValidRole(request.Role); err != nil {
		return PublishResult{}, err
	}
	expectsReply, urgency := request.Reply.fields()
	body := map[string]any{
		"source": "agent", "source_session": from,
		"topic": "notifications.role." + request.Role, "message": request.Message,
		"idempotency_key": request.IdempotencyKey, "expects_reply": expectsReply,
		"urgency": urgency, "keep": false,
	}
	if request.Supersedes != "" {
		body["supersedes"] = request.Supersedes
	}
	var answer struct {
		EventID     string `json:"event_id"`
		Holder      string `json:"holder"`
		HolderState string `json:"holder_state"`
		Recipient   string `json:"recipient"`
		Duplicate   bool   `json:"duplicate"`
	}
	if err := l.do(ctx, http.MethodPost, "/v1/messages/publish", nil, body, &answer); err != nil {
		return PublishResult{}, err
	}
	if answer.EventID == "" {
		return PublishResult{}, fmt.Errorf("envoy: the publish to role %s answered no event id", request.Role)
	}
	return PublishResult{EventID: answer.EventID, Holder: cmp.Or(answer.Holder, answer.Recipient), HolderState: SessionState(answer.HolderState), Duplicate: answer.Duplicate}, nil
}

// Caller is the unit's session on the listener's HTTP API alone: it looks
// up, sends and publishes as the session, as a Session does, and registers
// nothing, so it holds no delivery and Close has nothing to remove. It is
// the session while the unit takes its mail on Envoy's native path, where a
// program does not register at the listener (internal/envoynative).
type Caller struct {
	*Listener
	id string
}

// Caller is the session id on l's HTTP API alone (Caller).
func (l *Listener) Caller(id string) (*Caller, error) {
	if err := ValidSessionID(id); err != nil {
		return nil, err
	}
	return &Caller{Listener: l, id: id}, nil
}

// ID is the session's id.
func (c *Caller) ID() string { return c.id }

// Send sends a message from the session, as Session.Send does.
func (c *Caller) Send(ctx context.Context, request *SendRequest) (SendResult, error) {
	return c.send(ctx, c.id, request)
}

// Publish sends a message from the session to a live role holder, as
// Session.Publish does.
func (c *Caller) Publish(ctx context.Context, request *PublishRequest) (PublishResult, error) {
	return c.publish(ctx, c.id, request)
}

// Close does nothing: a Caller registered nothing.
func (c *Caller) Close(context.Context) error { return nil }
