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

// The Concierge reaches any agent session Envoy lists, and any Envoy role
// (R7 of dispatch://INFRA-4592): Sessions reads the listener's session list,
// Role a role's holder, and Publish sends one message to a role.

// ListedSession is one session of the listener's list (GET /v1/sessions).
type ListedSession struct {
	SessionID string
	State     SessionState
	Title     string
	Dir       string
	Roles     []string
	LastSeen  time.Time
}

// Sessions lists the sessions the listener knows as live or unresponsive
// whose title holds title and whose directory holds dir; "" matches every
// one. An unresponsive session is still sent to: Envoy keeps its messages.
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

// RoleHolder is a role's holder as the listener reads it (GET
// /v1/roles/<role>): its session and that session's state, its title and its
// last registration. A role no live session holds names its last holder, if
// any, with that holder's state, and Reason says why: "unclaimed" for a role
// no claim holds, "holder_lapsed" for one whose holder is not live.
type RoleHolder struct {
	Role        string
	Holder      string
	HolderState SessionState
	Title       string
	Reason      string
	LastSeen    time.Time
}

// Live reports whether a live session holds the role.
func (h *RoleHolder) Live() bool { return h.Holder != "" && h.HolderState == StateLive }

// roleToken is a role's own name, and projectKey a project's key, as the
// listener reads them: roles.PatternString and contracts.ProjectKeyPattern
// of sjawhar/legion's packages/envoy. noProject is contracts.NoProject, the
// project of a role under none.
var (
	roleToken  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	projectKey = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,9}$`)
)

const noProject = "_"

// ValidRole refuses a role name the listener holds no claim of, so that no
// lookup or publish names one. It follows the listener's one reading of a
// role name, contracts.RoleClaimOf (with CanonicalRole and ClaimProject)
// and roles.Valid, as POST /v1/roles/set applies them; GET
// /v1/roles/<role> (store.Registry.ReadRole) and the publish route
// (roleLaneProjectError) read a role through the same RoleClaimOf. A name
// is its project's key or "_", a dot, and a role token (DEMO.research,
// _.lead-reviewer), or a role token alone (wispr-research); a Legion role
// (legion-<token>-…) works only for its own project, so ABC's
// legion-abc-controller is never named under XYZ. Every such name is
// safe in a URL path and a NATS subject. Its error does not quote the name,
// which may come from a model's tool call.
func ValidRole(role string) error {
	project, name, qualified := strings.Cut(role, ".")
	if !qualified || (!projectKey.MatchString(project) && project != noProject) || name == "" || strings.Contains(name, ".") {
		project, name = "", role // the old form, the role's name alone
	}
	own := legionRoleProject(name)
	if !roleToken.MatchString(name) || (project != "" && own != noProject && project != own) {
		return errors.New("envoy: no role: a role is a role name (lower-case letters, digits, - and _), alone or after its project's key and a dot")
	}
	return nil
}

// legionRoleProject is the project a role works for by its own name, as
// contracts.RoleProject reads it: a Legion role, legion-<token>-…, works for
// the project whose key is its token in upper case, and every other role for
// none.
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

// Role reads role's holder. A role no live session holds is no error: its
// answer says so (RoleHolder.Live).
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
		// The 404 is a role with no live holder: its body names the last
		// holder, if any, its state and when it was last seen.
		if decodeErr := json.Unmarshal(listenerErr.body, &answer); decodeErr != nil {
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

// Reply is what a message asks of its recipient: a reply it requires (the
// zero value), one it takes when the recipient sends one, or none.
type Reply int

const (
	// ReplyRequired asks the recipient for a reply: a question.
	ReplyRequired Reply = iota
	// ReplyOptional takes a reply when the recipient sends one: a notice
	// the recipient may answer.
	ReplyOptional
	// ReplyNone asks for no reply.
	ReplyNone
)

// fields are a message's expects_reply and urgency, as the listener reads
// them: the JSON literal false, never the string, for none.
func (r Reply) fields() (expectsReply any, urgency string) {
	switch r {
	case ReplyOptional:
		return "optional", "med"
	case ReplyNone:
		return false, "med"
	default:
		return "required", "high"
	}
}

// PublishRequest is a message to the session that holds a role.
type PublishRequest struct {
	Role    string
	Message string
	Reply   Reply
	// IdempotencyKey names this message: a resend under it is dropped as a
	// repeat.
	IdempotencyKey string
	// Supersedes is the event id of an earlier message this one replaces.
	Supersedes string
}

// PublishResult is the listener's answer to a publish: the message's event
// id and the holder it reached. Duplicate: the stream already held a message
// under the request's idempotency key, so it stored nothing new, and EventID
// names that message.
type PublishResult struct {
	EventID     string
	Holder      string
	HolderState SessionState
	Duplicate   bool
}

// Publish sends one message from this session to the session that holds
// role, on notifications.role.<role>, with keep false: with no live holder
// the listener refuses it with a 404 (a ListenerError) and keeps no copy for
// a later holder.
func (s *Session) Publish(ctx context.Context, request *PublishRequest) (PublishResult, error) {
	if err := ValidRole(request.Role); err != nil {
		return PublishResult{}, err
	}
	expectsReply, urgency := request.Reply.fields()
	body := map[string]any{
		"source":          "agent",
		"source_session":  s.cfg.SessionID,
		"topic":           "notifications.role." + request.Role,
		"message":         request.Message,
		"idempotency_key": request.IdempotencyKey,
		"expects_reply":   expectsReply,
		"urgency":         urgency,
		"keep":            false,
	}
	if request.Supersedes != "" {
		body["supersedes"] = request.Supersedes
	}
	// A publish the listener hands to a stopped Legion agent, as no live
	// session holds the role, names that agent in recipient, not holder
	// (listenerwire.PublishResponse); its reply comes from it.
	var answer struct {
		EventID     string `json:"event_id"`
		Holder      string `json:"holder"`
		HolderState string `json:"holder_state"`
		Recipient   string `json:"recipient"`
		Duplicate   bool   `json:"duplicate"`
	}
	if err := s.do(ctx, http.MethodPost, "/v1/messages/publish", nil, body, &answer); err != nil {
		return PublishResult{}, err
	}
	if answer.EventID == "" {
		return PublishResult{}, fmt.Errorf("envoy: the publish to role %s answered no event id", request.Role)
	}
	return PublishResult{EventID: answer.EventID, Holder: cmp.Or(answer.Holder, answer.Recipient), HolderState: SessionState(answer.HolderState), Duplicate: answer.Duplicate}, nil
}
