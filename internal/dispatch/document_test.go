package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

// TestPutDocumentUploadsUnderTheSlug fails if PutDocument does not post the
// body under the slug as its name, with the current session as its actor,
// to the issue's documents route, or does not link the document it made.
func TestPutDocumentUploadsUnderTheSlug(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi-session" })
	var got map[string]any
	fake.routes["/api/v1/issues/LINUX-2718/artifacts"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"doc-id","slug":"meeting-2026-11-19","ref_key":"LINUX-2718/meeting-2026-11-19"}`))
	}
	created, err := client.PutDocument(context.Background(), "linux-2718", "meeting-2026-11-19", "# Notes\n\nsee dispatch://agent/abc")
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != "doc-id" || created.Key != "LINUX-2718" || created.Link != "dispatch://LINUX-2718/artifact/meeting-2026-11-19" {
		t.Fatalf("created = %+v", created)
	}
	actor, _ := got["actor"].(map[string]any)
	if got["name"] != "meeting-2026-11-19" || got["content"] != "# Notes\n\nsee `dispatch://agent/abc`" || actor["kind"] != "session" || actor["id"] != "pi-session" {
		t.Fatalf("body = %v, want the slug as the name, party addresses quoted, and the session as actor", got)
	}
}

// TestPutDocumentRefusals fails if PutDocument writes with no session to
// name, to a key or slug that is malformed, or takes a refusal for a write.
func TestPutDocumentRefusals(t *testing.T) {
	fake, client := newFakeDispatch(t)
	ctx := context.Background()
	if _, err := client.PutDocument(ctx, "LINUX-2718", "meeting-2026-11-19", "body"); !errors.Is(err, ErrNoActor) {
		t.Fatalf("with no session = %v, want ErrNoActor", err)
	}
	client.SetActorSource(func() string { return "pi-session" })
	if _, err := client.PutDocument(ctx, "LINUX 2718", "meeting-2026-11-19", "body"); err == nil {
		t.Fatal("PutDocument took a malformed key")
	}
	if _, err := client.PutDocument(ctx, "LINUX-2718", "../x", "body"); err == nil {
		t.Fatal("PutDocument took a malformed slug")
	}
	fake.routes["/api/v1/issues/LINUX-2718/artifacts"] = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"ISSUE_CLOSED"}`))
	}
	var refusal *Refusal
	if _, err := client.PutDocument(ctx, "LINUX-2718", "meeting-2026-11-19", "body"); !errors.As(err, &refusal) || refusal.Code != "ISSUE_CLOSED" {
		t.Fatalf("a refused upload = %v, want the refusal", err)
	}
}

// TestAttribution fails if the attribution line changes its words or does
// not name a requester when no name was heard.
func TestAttribution(t *testing.T) {
	at := time.Date(2026, 11, 19, 23, 10, 0, 0, time.UTC)
	if got := Attribution("Jason", at); got != "written by Ghost Wispr at the request of Jason, in the meeting of 2026-11-19" {
		t.Errorf("Attribution(Jason) = %q", got)
	}
	if got := Attribution("", at); got != "written by Ghost Wispr at the request of a person in the meeting, in the meeting of 2026-11-19" {
		t.Errorf("Attribution(\"\") = %q", got)
	}
}
