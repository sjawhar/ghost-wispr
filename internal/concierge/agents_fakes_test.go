package concierge

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// agentsDirectory is the part of fakeAgents that reads Envoy's session list
// and its roles, and publishes to a role. It is guarded by fakeAgents.mu.
type agentsDirectory struct {
	// listed is Envoy's session list, which Sessions filters as the
	// listener does; queries are the title and directory each call asked.
	listed  []envoy.ListedSession
	queries [][2]string
	// roles are the roles' holders by name; a role not here is unclaimed.
	roles map[string]envoy.RoleHolder
	// published is every publish that stored a message; publishErr, when
	// set, is every publish's answer.
	published  []envoy.PublishRequest
	publishErr error
	// reaches is, by role, the holder a publish reaches when it is not the
	// one the role's read gives: a takeover between the read and the publish.
	// reachState is the state the publish names that holder in: live when
	// unset, gone for a stopped Legion agent the listener handed it to.
	reaches    map[string]string
	reachState envoy.SessionState
	// publishLandedErr, when set, is the answer of a publish whose message
	// Envoy stored all the same. A publish under a stored idempotency key
	// stores nothing and answers Duplicate, as Envoy does.
	publishLandedErr error
	publishStored    map[string]bool
	// onPublish runs inside Publish before it answers, with Publish's own
	// context and the event id it is about to answer.
	onPublish func(ctx context.Context, eventID string) error
	// recipients is the recipient state a send to a session answers, by
	// session; live for a session not here. A test sets it before it runs.
	recipients map[string]envoy.SessionState
}

// recipientState is the state a send to session answers.
func (f *fakeAgents) recipientState(session string) envoy.SessionState {
	if state, ok := f.recipients[session]; ok {
		return state
	}
	return envoy.StateLive
}

// Sessions filters listed as the listener does: strings.Contains on the
// title and the directory.
func (f *fakeAgents) Sessions(_ context.Context, title, dir string) ([]envoy.ListedSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, [2]string{title, dir})
	var sessions []envoy.ListedSession
	for i := range f.listed {
		if strings.Contains(f.listed[i].Title, title) && strings.Contains(f.listed[i].Dir, dir) {
			sessions = append(sessions, f.listed[i])
		}
	}
	return sessions, nil
}

// sessionQueries is a copy of the title and directory each Sessions call
// asked.
func (f *fakeAgents) sessionQueries() [][2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]string(nil), f.queries...)
}

func (f *fakeAgents) Role(_ context.Context, role string) (envoy.RoleHolder, error) {
	if err := envoy.ValidRole(role); err != nil {
		return envoy.RoleHolder{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if holder, ok := f.roles[role]; ok {
		return holder, nil
	}
	return envoy.RoleHolder{Role: role, Reason: "unclaimed"}, nil
}

func (f *fakeAgents) Publish(ctx context.Context, request *envoy.PublishRequest) (envoy.PublishResult, error) {
	f.mu.Lock()
	if f.publishErr != nil {
		f.mu.Unlock()
		return envoy.PublishResult{}, f.publishErr
	}
	holder, ok := f.roles[request.Role]
	if !ok || !holder.Live() {
		f.mu.Unlock()
		return envoy.PublishResult{}, fmt.Errorf("fake: publish to role %s with no live holder", request.Role)
	}
	reached, state := cmp.Or(f.reaches[request.Role], holder.Holder), cmp.Or(f.reachState, envoy.StateLive)
	if f.publishStored[request.IdempotencyKey] {
		f.mu.Unlock()
		return envoy.PublishResult{EventID: "unstored-publish", Holder: reached, HolderState: state, Duplicate: true}, nil
	}
	if f.publishStored == nil {
		f.publishStored = map[string]bool{}
	}
	f.publishStored[request.IdempotencyKey] = true
	f.published = append(f.published, *request)
	eventID := fmt.Sprintf("pub-%d", len(f.published))
	onPublish, landedErr := f.onPublish, f.publishLandedErr
	f.mu.Unlock()
	if landedErr != nil {
		return envoy.PublishResult{}, landedErr
	}
	if onPublish != nil {
		if err := onPublish(ctx, eventID); err != nil {
			return envoy.PublishResult{}, err
		}
	}
	return envoy.PublishResult{EventID: eventID, Holder: reached, HolderState: state}, nil
}
