package meetingnotes

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// NotesReader reads what people wrote on an issue
// (dispatch.Client.PeopleNotes).
type NotesReader interface {
	PeopleNotes(ctx context.Context, key string, from, to time.Time, skip []string) ([]dispatch.PersonNote, error)
}

// NotesDocuments lists the documents on an issue that Ghost Wispr writes a
// meeting's notes in (storage.SQLiteStore.NotesDocuments).
type NotesDocuments interface {
	NotesDocuments(ctx context.Context, key string) ([]string, error)
}

// attendeeNotesAfter is how long after a meeting's end what people write on
// its issues still counts as their notes of it; later writing is about
// other work.
const attendeeNotesAfter = 24 * time.Hour

// ReadAttendeeNotes puts in text the notes people wrote on each of its
// meeting's issues (storage.AttendeeNote), in the issues' order, from the
// meeting's start (text.Origin) to attendeeNotesAfter after its end, leaving
// out the documents Ghost Wispr writes notes in. An issue it cannot read
// adds its error, naming the issue, to the one returned; the notes of the
// others stay in text, so the notes run proposes names from what it read.
func ReadAttendeeNotes(ctx context.Context, reader NotesReader, docs NotesDocuments, text *storage.MeetingText) error {
	end := text.Origin
	if text.Meeting.EndAt != nil {
		end = *text.Meeting.EndAt
	}
	var errs []error
	for _, issue := range text.Meeting.Issues {
		skip, err := docs.NotesDocuments(ctx, issue.Key)
		if err != nil {
			errs = append(errs, fmt.Errorf("read the notes on %s: %w", issue.Key, err))
			continue
		}
		notes, err := reader.PeopleNotes(ctx, issue.Key, text.Origin, end.Add(attendeeNotesAfter), skip)
		if err != nil {
			errs = append(errs, fmt.Errorf("read the notes on %s: %w", issue.Key, err))
			continue
		}
		for _, n := range notes {
			text.AttendeeNotes = append(text.AttendeeNotes, storage.AttendeeNote{Ref: n.Ref, Author: n.Author, At: n.At, Text: n.Text})
		}
	}
	return errors.Join(errs...)
}
