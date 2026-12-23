package summary

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

const noteRef = "dispatch://LINUX-2718/comment/c-1"

func meetingTextWithNotes() *storage.MeetingText {
	text := meetingText()
	text.AttendeeNotes = []storage.AttendeeNote{{
		Ref: noteRef, Author: "tomas@example.com", At: time.Date(2026, 11, 19, 23, 50, 0, 0, time.UTC),
		Text: "Aditya owns the load-test plan; Jason chaired.",
	}}
	return text
}

// TestMeetingNotesProposesSpeakersFromAttendeeNotes fails if a meeting's
// notes are not asked with the notes attendees wrote on its issues (each
// with its reference, author and time) and for a name for each voice, or if
// the names the answer proposes do not come back with the notes, each with
// its part, speaker, how it was named, source and evidence. It also fails if
// a proposal is kept that gives no evidence, that says it comes from an
// attendee's note but names none of the notes read, or that names a note
// for a name said in the meeting.
func TestMeetingNotesProposesSpeakersFromAttendeeNotes(t *testing.T) {
	answer := strings.Replace(goodNotesAnswer, `"how_named":"mentioned"}]`, `"how_named":"mentioned"},{"name":"Aditya","how_named":"attendee_notes"}]`, 1)
	answer = strings.Replace(answer, `"issues":["LINUX-2718"]}`, `"issues":["LINUX-2718"],"speakers":[
		{"part":1,"speaker":1,"name":"Aditya","how_named":"attendee_notes","source":"`+noteRef+`","evidence":"Takes on the load-test plan, which Tomas's note gives Aditya."},
		{"part":1,"speaker":0,"name":"Jason","how_named":"mentioned","source":"","evidence":"Addressed as Jason at 0:20:00."},
		{"part":1,"speaker":2,"name":"Dana","how_named":"attendee_notes","source":"dispatch://LINUX-2718/comment/c-9","evidence":"A note nobody wrote."},
		{"part":1,"speaker":3,"name":"Wen","how_named":"attendee_notes","source":"","evidence":"No note named."},
		{"part":1,"speaker":4,"name":"Priya","how_named":"inferred","source":"","evidence":""},
		{"part":1,"speaker":5,"name":"Chloe","how_named":"mentioned","source":"`+noteRef+`","evidence":"A note for a spoken name."}]}`, 1)
	client := &mockLLMClient{response: answer}
	got, err := notesSummarizer(t, client).MeetingNotes(context.Background(), meetingTextWithNotes())
	if err != nil {
		t.Fatal(err)
	}
	user := client.lastMessages[1].Content
	for _, want := range []string{noteRef, "tomas@example.com", "2026-11-19 23:50 UTC", "Aditya owns the load-test plan; Jason chaired."} {
		if !strings.Contains(user, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, user)
		}
	}
	if system := client.lastMessages[0].Content; !strings.Contains(system, "- speakers:") || !strings.Contains(system, "attendee_notes") {
		t.Errorf("the rules do not ask for the voices' names from the attendees' notes:\n%s", system)
	}
	if _, ok := NotesSchema()["properties"].(map[string]any)["speakers"]; !ok {
		t.Error("NotesSchema asks for no speakers")
	}
	want := []storage.SpeakerProposal{
		{Part: 1, Speaker: 1, Name: "Aditya", HowNamed: storage.NamedAttendeeNotes, Source: noteRef, Evidence: "Takes on the load-test plan, which Tomas's note gives Aditya."},
		{Part: 1, Speaker: 0, Name: "Jason", HowNamed: storage.NamedMentioned, Evidence: "Addressed as Jason at 0:20:00."},
	}
	if !slices.Equal(got.Notes.Speakers, want) {
		t.Errorf("speakers = %+v\nwant %+v", got.Notes.Speakers, want)
	}
	if attendees := got.Notes.Attendees; len(attendees) != 2 || attendees[1] != (storage.NotesAttendee{Name: "Aditya", HowNamed: storage.NamedAttendeeNotes}) {
		t.Errorf("attendees = %+v, want Aditya named from an attendee's notes", attendees)
	}
}

// TestNotesPromptBoundsAttendeeNotes fails if an attendee's long note, or
// many notes, reach the model whole, or if the notes left out go unsaid.
func TestNotesPromptBoundsAttendeeNotes(t *testing.T) {
	text := meetingText()
	long := strings.TrimSpace(strings.Repeat("word ", 2*attendeeNoteBytes/5))
	for i := range 2 * attendeeNotesBytes / attendeeNoteBytes {
		text.AttendeeNotes = append(text.AttendeeNotes, storage.AttendeeNote{Ref: noteRef + string(rune('a'+i)), Author: "tomas@example.com", Text: long})
	}
	user := BuildNotesMessages(text)[1].Content
	if strings.Contains(user, long) {
		t.Error("a note longer than attendeeNoteBytes reached the prompt whole")
	}
	if n := strings.Count(user, "word"); n*5 > attendeeNotesBytes {
		t.Errorf("the prompt holds %d bytes of notes, over attendeeNotesBytes", n*5)
	}
	if !strings.Contains(user, "more notes left out") {
		t.Errorf("the prompt does not say notes were left out:\n%s", user)
	}
}
