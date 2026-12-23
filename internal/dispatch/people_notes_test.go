package dispatch

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"
)

// TestPeopleNotesReadsWhatPeopleWrote fails if PeopleNotes does not give,
// from an issue between from and to and oldest first, each comment a person
// wrote, or an agent wrote for its owner, under that person's email, with its
// reference and time, and each document with a version in that time by such
// an author, at its current text. It also fails if it gives a deleted
// comment, a comment or a version outside the time, writing by an agent with
// no owner or by the system, a text that carries Ghost Wispr's attribution
// line, writing by the unit's own session, a document it was told to skip,
// or a file.
func TestPeopleNotesReadsWhatPeopleWrote(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi-session" })
	from := time.Date(2026, 11, 19, 23, 0, 0, 0, time.UTC)
	to := from.Add(25 * time.Hour)
	at := func(d time.Duration) string { return from.Add(d).Format(time.RFC3339Nano) }
	fake.routes["/api/v1/issues/OPS-41/comments"] = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"id":"c-person","author":{"kind":"user","id":"tomas@example.com"},"created_at":"` + at(10*time.Minute) + `","body":"Priya took the load test."},
			{"id":"c-agent","author":{"kind":"session","id":"s-1","owner":"wen@example.com"},"created_at":"` + at(20*time.Minute) + `","body":"For Wen: Dana chaired."},
			{"id":"c-deleted","author":{"kind":"user","id":"tomas@example.com"},"created_at":"` + at(11*time.Minute) + `","deleted_at":"` + at(12*time.Minute) + `","body":"Gone."},
			{"id":"c-early","author":{"kind":"user","id":"tomas@example.com"},"created_at":"` + at(-time.Hour) + `","body":"Before the meeting."},
			{"id":"c-late","author":{"kind":"user","id":"tomas@example.com"},"created_at":"` + at(26*time.Hour) + `","body":"Long after."},
			{"id":"c-ownerless","author":{"kind":"session","id":"s-2"},"created_at":"` + at(13*time.Minute) + `","body":"A worker's note."},
			{"id":"c-system","author":{"kind":"system","id":"dispatch"},"created_at":"` + at(14*time.Minute) + `","body":"Status moved."},
			{"id":"c-wispr","author":{"kind":"session","id":"s-3","owner":"tomas@example.com"},"created_at":"` + at(15*time.Minute) + `","body":"Filed.\n\nwritten by Ghost Wispr at the request of Priya, in the meeting of 2026-11-19"},
			{"id":"c-pi","author":{"kind":"session","id":"pi-session","owner":"tomas@example.com"},"created_at":"` + at(16*time.Minute) + `","body":"Own words."}
		]`))
	}
	fake.routes["/api/v1/issues/OPS-41/artifacts"] = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"slug":"standup-notes","kind":"doc","versions":[
				{"number":1,"authors":[{"kind":"user","id":"priya@example.com"}],"created_at":"` + at(-2*time.Hour) + `"},
				{"number":2,"authors":[{"kind":"session","id":"s-4","owner":"dana@example.com"}],"created_at":"` + at(30*time.Minute) + `"}]},
			{"slug":"spec","kind":"doc","versions":[{"number":1,"authors":[{"kind":"user","id":"priya@example.com"}],"created_at":"` + at(-48*time.Hour) + `"}]},
			{"slug":"meeting-2026-11-19","kind":"doc","versions":[{"number":1,"authors":[{"kind":"session","id":"s-3","owner":"tomas@example.com"}],"created_at":"` + at(40*time.Minute) + `"}]},
			{"slug":"photo-png","kind":"image","versions":[{"number":1,"authors":[{"kind":"user","id":"priya@example.com"}],"created_at":"` + at(41*time.Minute) + `"}]},
			{"slug":"worker-log","kind":"doc","versions":[{"number":1,"authors":[{"kind":"session","id":"s-2"}],"created_at":"` + at(42*time.Minute) + `"}]},
			{"slug":"copied","kind":"doc","versions":[{"number":1,"authors":[{"kind":"user","id":"priya@example.com"}],"created_at":"` + at(43*time.Minute) + `"}]}
		]`))
	}
	fake.routes["/api/v1/issues/OPS-41/artifacts/standup-notes/text"] = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"markdown":"Attendees: Dana, Priya, Tomas."}`))
	}
	fake.routes["/api/v1/issues/OPS-41/artifacts/copied/text"] = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"markdown":"# Notes\n\nwritten by Ghost Wispr at the request of Wen, in the meeting of 2026-11-19\n"}`))
	}

	notes, err := client.PeopleNotes(context.Background(), "ops-41", from, to, []string{"meeting-2026-11-19"})
	if err != nil {
		t.Fatalf("PeopleNotes: %v", err)
	}
	want := []PersonNote{
		{Ref: "dispatch://OPS-41/comment/c-person", Author: "tomas@example.com", At: from.Add(10 * time.Minute), Text: "Priya took the load test."},
		{Ref: "dispatch://OPS-41/comment/c-agent", Author: "wen@example.com", At: from.Add(20 * time.Minute), Text: "For Wen: Dana chaired."},
		{Ref: "dispatch://OPS-41/artifact/standup-notes", Author: "dana@example.com", At: from.Add(30 * time.Minute), Text: "Attendees: Dana, Priya, Tomas."},
	}
	if !slices.EqualFunc(notes, want, func(a, b PersonNote) bool {
		return a.Ref == b.Ref && a.Author == b.Author && a.At.Equal(b.At) && a.Text == b.Text
	}) {
		t.Fatalf("notes = %+v\nwant %+v", notes, want)
	}
	if read := fake.requestsTo("/api/v1/issues/OPS-41/artifacts/meeting-2026-11-19/text"); len(read) != 0 {
		t.Errorf("PeopleNotes read the document it was told to skip")
	}
}

// TestPeopleNotesRefusals fails if PeopleNotes reads a malformed key, or
// takes a refused read of the comments or of the documents for an issue
// with nothing written.
func TestPeopleNotesRefusals(t *testing.T) {
	fake, client := newFakeDispatch(t)
	ctx := context.Background()
	from := time.Date(2026, 11, 19, 23, 0, 0, 0, time.UTC)
	if _, err := client.PeopleNotes(ctx, "OPS 41", from, from.Add(time.Hour), nil); !errors.Is(err, ErrBadIssueKey) {
		t.Fatalf("a malformed key = %v, want ErrBadIssueKey", err)
	}
	fake.routes["/api/v1/issues/OPS-41/artifacts"] = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) }
	var apiErr *APIError
	if _, err := client.PeopleNotes(ctx, "OPS-41", from, from.Add(time.Hour), nil); !errors.As(err, &apiErr) || apiErr.Route != "comments" {
		t.Fatalf("a refused comments read = %v, want its APIError", err)
	}
	fake.routes["/api/v1/issues/OPS-41/comments"] = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) }
	delete(fake.routes, "/api/v1/issues/OPS-41/artifacts")
	if _, err := client.PeopleNotes(ctx, "OPS-41", from, from.Add(time.Hour), nil); !errors.As(err, &apiErr) || apiErr.Route != "documents" {
		t.Fatalf("a refused documents read = %v, want its APIError", err)
	}
}
