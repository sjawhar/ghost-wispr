package nativeclient

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nats-io/nats.go"

	"github.com/sjawhar/envoy/listenerwire/native"
)

// ErrNoAnswer is the error of a request that nobody answered in time, or that nobody listened for.
var ErrNoAnswer = errors.New("nativeclient: no answer")

// Connection is one connection of the session under one set of rights. It ends for good when it breaks. It
// knows nothing of roles.
//
// Send puts one request on its way, behind every request that was sent before it, and does not wait for the
// network. id, 32 lowercase hexadecimal characters and new for each request, is the last word of the address at
// which its answer comes. Close ends the connection and every open request, and does not call Events.Lost.
type Connection interface {
	Send(subject string, header nats.Header, body []byte, id string) (Pending, error)
	Close()
}

// Pending is a request that has no answer yet. Answer waits for its one answer and returns the body. The error
// is ErrNoAnswer once ctx ends. The request is given up when Answer returns.
type Pending interface {
	Answer(ctx context.Context) ([]byte, error)
}

// Events are what a Connection tells the session, each from a goroutine of the connection's. Push is a message
// on the session's live subject that comes from no stream, and Live one that a stream has stored, with its headers.
// Live is nil for a session without mail of its own. Lost says once that the connection has broken. Failed is an
// error that ends neither the connection nor a request, such as a subject that the rights do not allow: its request
// only gets no answer.
type Events struct {
	Push   func(body []byte)
	Live   func(header nats.Header, body []byte)
	Lost   func(error)
	Failed func(error)
}

// Dial opens a connection under rights. It has subscribed the session's own subjects, and the server
// has taken the subscriptions, when it returns. After an error the session dials again by itself, with pauses that
// grow.
//
// A host's own Dial, around that of NATS, is where it gets the token for each try. It asks for a new one where NATS
// has refused the last one, always for the same projects, also for one that was taken away: a shorter list is another
// list, and NATS lets no second list of a session in beside the first. The answer to that request says why a token
// is refused. Dial returns that as a ListHeldError, ErrPathUnknown, a PathUnknownError or ErrOldPath, and the session
// tells the host a Word for each. A new token can lack a project that the session had. The host then calls
// SetRights and returns an error, and the session dials again under the new rights.
type Dial func(ctx context.Context, rights Rights, events Events) (Connection, error)

// Rights are what one sign-in gave the session, as the contracts write them (NewRights). The zero Rights are
// those of a session that no sign-in has given any. Context is the session's context under them, the last part
// of each subject. Authority is the text that states them in each call. Projects are the projects that they name.
// NamesProjects says that they hold those alone, also where none is left. Without it nobody can see which projects
// they hold, as with the rights of a person or of the public. NATS are the options that sign a connection in under
// them.
//
// PathChange is the number of the session's newest move between the two paths, as the answer to the token's request
// names it, and nil where it names none. The host sets it, and never sets 0 for a number that it does not know. Another
// number alone makes no other rights.
type Rights struct {
	Context       string
	Authority     string
	Projects      []string
	NamesProjects bool
	NATS          []nats.Option
	PathChange    *uint64
}

// ErrOldPath is what a host's own Dial returns where the answer to its token's request names the old path, or neither
// a path nor a reason. A path that is missing with a reason is no such case: any other error has the session dial
// again. The session then opens no connection any more and tells WordOldPath.
var ErrOldPath = errors.New("nativeclient: the session is on the old path")

// ErrPathUnknown is what a host's own Dial returns where the answer to its token's request names no path and says why.
// The session then dials again after 5, 10, 20 and from then on 30 seconds, each up to a quarter longer, and tells the
// host WordPathUnknown. A PathUnknownError is the same with that reason.
var ErrPathUnknown = errors.New("nativeclient: the path of the session is not known")

// PathUnknownError is an ErrPathUnknown with the reason that the answer to the token's request gives.
type PathUnknownError struct{ Reason string }

func (e *PathUnknownError) Error() string { return ErrPathUnknown.Error() + ": " + e.Reason }

// Is says that e is an ErrPathUnknown.
func (e *PathUnknownError) Is(target error) bool { return target == ErrPathUnknown }

// ListHeldError is what a host's own Dial returns where the session is not let in because an older connection of it
// still stands under another list of projects. Differs are the parts in which the two lists differ, with a space
// between them, as the answer to the token's request has them: "projects", "access" and "identity". The session then
// dials again after the same pauses as after ErrPathUnknown, and tells WordSignInRefused once until a connection has
// stood.
type ListHeldError struct{ Differs string }

func (e *ListHeldError) Error() string {
	return fmt.Sprintf("nativeclient: another connection of the session holds another list of projects, which differs in %q", e.Differs)
}

func (e *ListHeldError) reason() string {
	parts := strings.Fields(e.Differs)
	for _, part := range []string{"projects", "access", "identity"} {
		if slices.Contains(parts, part) {
			return part
		}
	}
	return ""
}

// NewRights are the rights that a sign-in's answer states for session, whose connection signs in with
// options.
func NewRights(session string, answer native.TokenAnswer, options ...nats.Option) (Rights, error) {
	id, err := answer.ContextID(session)
	if err != nil {
		return Rights{}, fmt.Errorf("nativeclient: the session's context: %w", err)
	}
	authority, err := native.EncodeRoleRequestAuthority(native.RoleRequestAuthority{Scope: &answer})
	if err != nil {
		return Rights{}, fmt.Errorf("nativeclient: the session's rights: %w", err)
	}
	return Rights{
		Context: id, Authority: string(authority), Projects: slices.Clone(answer.Projects),
		NamesProjects: !slices.Contains([]string{native.RoleScopeAll, native.RoleScopePerson, native.RoleScopePublic}, answer.Scope),
		NATS:          options,
	}, nil
}

func (r Rights) heldProjects() heldProjects {
	if !r.NamesProjects {
		return heldProjects{}
	}
	return heldProjects{areNamed: true, names: slices.Clone(r.Projects)}
}
