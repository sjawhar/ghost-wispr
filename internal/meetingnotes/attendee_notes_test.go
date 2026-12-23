package meetingnotes

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type readCall struct {
	key      string
	from, to time.Time
	skip     []string
}

type fakeNotesReader struct {
	notes map[string][]dispatch.PersonNote
	fails map[string]error
	calls []readCall
}

func (f *fakeNotesReader) PeopleNotes(_ context.Context, key string, from, to time.Time, skip []string) ([]dispatch.PersonNote, error) {
	f.calls = append(f.calls, readCall{key, from, to, skip})
	if err := f.fails[key]; err != nil {
		return nil, err
	}
	return f.notes[key], nil
}

type fakeNotesDocuments map[string][]string

func (f fakeNotesDocuments) NotesDocuments(_ context.Context, key string) ([]string, error) {
	return f[key], nil
}

// TestReadAttendeeNotes fails if the notes people wrote on each of a
// meeting's issues, from its start to a day after its end, are not put in
// its text in the issues' order; if Ghost Wispr's own notes documents on an
// issue are not skipped; or if an issue that could not be read loses the
// others' notes or goes unreported.
func TestReadAttendeeNotes(t *testing.T) {
	start := time.Date(2026, 11, 19, 23, 4, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	text := &storage.MeetingText{
		Meeting: storage.Meeting{EndAt: &end, Issues: []storage.MeetingIssue{{Key: "OPS-41"}, {Key: "OPS-9"}, {Key: "OPS-7"}}},
		Origin:  start.Add(-time.Minute),
	}
	note := func(ref, author, words string, after time.Duration) dispatch.PersonNote {
		return dispatch.PersonNote{Ref: ref, Author: author, At: start.Add(after), Text: words}
	}
	reader := &fakeNotesReader{
		notes: map[string][]dispatch.PersonNote{
			"OPS-41": {note("dispatch://OPS-41/comment/c-1", "tomas@example.com", "Priya took the load test.", 10*time.Minute)},
			"OPS-7":  {note("dispatch://OPS-7/artifact/standup", "dana@example.com", "Attendees: Dana, Priya.", 70*time.Minute)},
		},
		fails: map[string]error{"OPS-9": errors.New("dispatch: comments answered 503")},
	}
	err := ReadAttendeeNotes(context.Background(), reader, fakeNotesDocuments{"OPS-41": {"meeting-2026-11-19"}}, text)
	if err == nil || !strings.Contains(err.Error(), "OPS-9") {
		t.Errorf("ReadAttendeeNotes = %v, want the failure of OPS-9 named", err)
	}
	want := []storage.AttendeeNote{
		{Ref: "dispatch://OPS-41/comment/c-1", Author: "tomas@example.com", At: start.Add(10 * time.Minute), Text: "Priya took the load test."},
		{Ref: "dispatch://OPS-7/artifact/standup", Author: "dana@example.com", At: start.Add(70 * time.Minute), Text: "Attendees: Dana, Priya."},
	}
	if !slices.Equal(text.AttendeeNotes, want) {
		t.Errorf("attendee notes = %+v, want %+v", text.AttendeeNotes, want)
	}
	if len(reader.calls) != 3 {
		t.Fatalf("read %d issues, want 3", len(reader.calls))
	}
	first := reader.calls[0]
	if first.key != "OPS-41" || !first.from.Equal(text.Origin) || !first.to.Equal(end.Add(24*time.Hour)) || !slices.Equal(first.skip, []string{"meeting-2026-11-19"}) {
		t.Errorf("the read of OPS-41 = %+v, want from the meeting's origin to a day after its end, skipping its notes document", first)
	}
}
