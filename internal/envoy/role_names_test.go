package envoy

import (
	"context"
	"net/http"
	"testing"
)

// TestEveryRoleNameTheListenerTakesIsReached fails if Role or Publish
// refuses a role name the listener reads, its project first or its name
// alone, or sends one the listener cannot hold a claim of. The names are the
// listener's own examples and their edges: a role token, a project key or
// "_", and a Legion role only under its own project.
func TestEveryRoleNameTheListenerTakesIsReached(t *testing.T) {
	fake, server := newFakeListener(t)
	listener, err := NewListener(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	session := testSession(t, server, nil, nil)
	for _, role := range []string{
		"wispr-research", "0desk", "legion-abc-controller",
		"DEMO.research", "AB.desk_2", "ABCDEFGHIJ.research", "_.lead-reviewer", "ABC.legion-abc-controller",
	} {
		fake.answer("/v1/roles/"+role, http.StatusOK, `{"holder":"desk-1","holder_state":"live"}`)
		holder, err := listener.Role(context.Background(), role)
		if err != nil || !holder.Live() || holder.Role != role {
			t.Errorf("Role(%q) = %+v, %v; want its live holder", role, holder, err)
		}
		fake.answer("/v1/messages/publish", http.StatusOK, `{"event_id":"evt-1","holder":"desk-1","holder_state":"live"}`)
		if _, err := session.Publish(context.Background(), &PublishRequest{Role: role, Message: "x", IdempotencyKey: "k-" + role}); err != nil {
			t.Errorf("Publish to %q: %v", role, err)
		} else if topic := fake.lastBody(t, "/v1/messages/publish")["topic"]; topic != "notifications.role."+role {
			t.Errorf("Publish to %q went to %v", role, topic)
		}
	}
	for _, role := range []string{
		"", "a/b", "a b", "Research", "-desk", "desk.", ".desk", "demo.research", "DEMO.", "DEMO.a.b", "DEMO.Research",
		"A.desk", "ABCDEFGHIJK.desk", "D-1.desk", "XYZ.legion-abc-controller", "_.legion-abc-controller", "desk%2f", "desk*", "desk>",
	} {
		fake.mu.Lock()
		before := len(fake.headers)
		fake.mu.Unlock()
		if _, err := listener.Role(context.Background(), role); err == nil {
			t.Errorf("Role(%q) read a name the listener holds no claim of", role)
		}
		if _, err := session.Publish(context.Background(), &PublishRequest{Role: role, Message: "x", IdempotencyKey: "k"}); err == nil {
			t.Errorf("Publish sent to %q, a name the listener holds no claim of", role)
		}
		fake.mu.Lock()
		after := len(fake.headers)
		fake.mu.Unlock()
		if after != before {
			t.Errorf("%q reached the listener", role)
		}
	}
}
