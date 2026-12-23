package summary

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/cenkalti/backoff/v5"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/meetingnotes"
	"github.com/sjawhar/ghost-wispr/internal/retry"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// MeetingNotesResult is a meeting's notes as the model made them: a title,
// the notes (storage.Notes, whose action items' ItemID names the item of the
// meeting each one is, 0 for a new one), and the model the provider reports.
type MeetingNotesResult struct {
	Title string
	Notes storage.Notes
	Model string
}

// errNotesOutOfShape is an answer that is not notes in R8's shape
// (meetingnotes.Check), or that quotes someone. The summarizer asks again,
// and fails with it when every attempt answers so.
var errNotesOutOfShape = errors.New("the model's notes are not in the notes' shape")

// MeetingNotes asks the summarization model (summarization.model) for the
// notes of a meeting, from its MeetingText, in R8's shape and quoting
// nobody. An answer whose title or notes fail meetingnotes.Check, or that
// does not parse, is asked again; when every attempt fails the notes fail.
// Nothing of the answer is logged or returned in an error: it holds the
// meeting's words.
func (s *Summarizer) MeetingNotes(ctx context.Context, text *storage.MeetingText) (result MeetingNotesResult, err error) {
	defer func() {
		if s.OnResult != nil {
			s.OnResult(err)
		}
	}()
	provider, modelName, err := config.ParseModelRef(s.cfg.Model)
	if err != nil {
		return MeetingNotesResult{}, err
	}
	client, err := s.factory(provider, modelName)
	if err != nil {
		return MeetingNotesResult{}, fmt.Errorf("create llm client: %w", err)
	}
	logger := logging.WithModule(logging.FromContext(ctx, nil), "summary")
	prompt := BuildNotesMessages(text)
	messages := prompt
	err = retry.Do(ctx, func() error {
		var raw json.RawMessage
		callErr := withCallTimeout(ctx, s.callTimeout, func(ctx context.Context) (err error) {
			raw, err = client.CompleteJSON(ctx, messages, NotesSchema())
			return err
		})
		if callErr != nil {
			if isContextOverflow(callErr) {
				return backoff.Permanent(callErr)
			}
			return callErr
		}
		var answer notesAnswer
		if err := json.Unmarshal(raw, &answer); err != nil {
			logger.Warn("the model's notes do not parse; asking again", "answer_bytes", len(raw))
			return errBrokenJSONAnswer
		}
		notes := answer.notes(text)
		if err := meetingnotes.Check(answer.Title, &notes, text.Lines); err != nil {
			logger.Warn("the model's notes are not in the notes' shape; asking again", "problems", err.Error())
			// Check names fields, never the notes' words, so the correction
			// carries none of the meeting; told nothing, a model tends to
			// repeat the same too-close paraphrase. The client keeps no
			// conversation, so the answer the correction names goes back
			// as the model's own turn, in this request only.
			messages = append(slices.Clip(prompt),
				llm.Message{Role: "assistant", Content: string(raw)},
				llm.Message{Role: "user", Content: "Your last answer was not in the notes' shape: " + err.Error() + ". Answer again in the shape: restate each sentence named there in your own words, and quote nobody."})
			return fmt.Errorf("%w: %w", errNotesOutOfShape, err)
		}
		result = MeetingNotesResult{Title: strings.TrimSpace(answer.Title), Notes: notes}
		return nil
	}, retry.DefaultMaxRetries)
	if err != nil {
		return MeetingNotesResult{}, fmt.Errorf("meeting notes failed after retries: %w", err)
	}
	result.Model = reportedModel(client)
	return result, nil
}

// notesAnswer is the model's answer in NotesSchema.
type notesAnswer struct {
	Title       string                  `json:"title"`
	Attendees   []storage.NotesAttendee `json:"attendees"`
	BottomLine  []string                `json:"bottom_line"`
	Decisions   []storage.NotesDecision `json:"decisions"`
	ActionItems []struct {
		ItemID int64  `json:"item_id"`
		Text   string `json:"text"`
		Owner  string `json:"owner"`
		Due    string `json:"due"`
		Time   string `json:"time"`
	} `json:"action_items"`
	OpenQuestions []storage.NotesQuestion `json:"open_questions"`
	Topics        []storage.NotesTopic    `json:"topics"`
	Issues        []string                `json:"issues"`
	Speakers      []struct {
		Part     int    `json:"part"`
		Speaker  int    `json:"speaker"`
		Name     string `json:"name"`
		HowNamed string `json:"how_named"`
		Source   string `json:"source"`
		Evidence string `json:"evidence"`
	} `json:"speakers"`
}

// notes is the answer as notes; an action item's settlement and filed key
// are the store's to fill (storage.StoreMeetingNotes). A speaker's proposed
// name is kept only with its evidence, and with a source exactly when it
// comes from an attendee's note, one of text's: a name the run cannot back
// stays unproposed, and the voice unknown.
func (a *notesAnswer) notes(text *storage.MeetingText) storage.Notes {
	n := storage.Notes{
		Attendees: a.Attendees, BottomLine: a.BottomLine, Decisions: a.Decisions,
		OpenQuestions: a.OpenQuestions, Topics: a.Topics, Issues: a.Issues,
	}
	for _, item := range a.ActionItems {
		n.ActionItems = append(n.ActionItems, storage.NotesActionItem{ItemID: item.ItemID, Text: item.Text, Owner: item.Owner, Due: item.Due, Time: item.Time})
	}
	for _, s := range a.Speakers {
		fromNote := slices.ContainsFunc(text.AttendeeNotes, func(note storage.AttendeeNote) bool { return note.Ref == s.Source })
		if strings.TrimSpace(s.Evidence) == "" || fromNote != (s.HowNamed == storage.NamedAttendeeNotes) || (!fromNote && s.Source != "") {
			continue
		}
		n.Speakers = append(n.Speakers, storage.SpeakerProposal{
			Part: s.Part, Speaker: s.Speaker, Name: strings.TrimSpace(s.Name), HowNamed: s.HowNamed,
			Source: s.Source, Evidence: strings.TrimSpace(s.Evidence),
		})
	}
	return n
}

// BuildNotesMessages is the prompt of a meeting's notes: the rules of R8's
// shape and of the voices' names, then the meeting's date, issues, speaker
// names, items so far and the notes attendees wrote on its issues (each cut
// to attendeeNoteBytes, attendeeNotesBytes in all), and its transcript, each
// line timed from the meeting's start.
func BuildNotesMessages(text *storage.MeetingText) []llm.Message {
	system := strings.Join([]string{
		"You write the notes of a meeting from its transcript, for people who were there and people who were not.",
		"",
		"Rules:",
		"- Quote nobody. Never copy a sentence or a run of words from the transcript, and use no quotation marks. Say what was meant in your own words.",
		"- title: 4 to 10 words naming what the meeting was about.",
		"- attendees: each person who spoke or was addressed in the meeting, by name. how_named is \"mentioned\" when the name was said in the meeting, \"attendee_notes\" when you take it from a note an attendee wrote, \"inferred\" when you take it from context. Leave out a voice you cannot name.",
		"- bottom_line: 3 to 5 short statements of what the meeting settled and what happens next, most important first.",
		"- decisions: each thing the meeting decided or discussed deciding, with exactly one status:",
		"  \"decided\": the room settled it;",
		"  \"agreed direction\": the room agreed on a direction, with details still open;",
		"  \"proposed\": someone put it forward and the room did not agree to it yet;",
		"  \"disputed\": people disagreed and it was not settled;",
		"  \"set aside\": the room dropped it or put it off;",
		"  \"open\": raised, with no decision yet.",
		"  Never give a decision a stronger status than the transcript shows.",
		"- action_items: each piece of work someone is to do. text names the deliverable. owner is the one person who is to do it, \"\" when nobody took it. due is the date or time said for it, \"\" when none was said; write a date the meeting makes clear (\"tomorrow\", \"Friday\") as YYYY-MM-DD from the meeting's date. item_id is the id of the known item it is, from the list of the meeting's items, else 0.",
		"- open_questions: each question the meeting left open, with owner the person who is to find out, \"\" when nobody is.",
		"- topics: one section for each topic the meeting covered, a title and a short body in plain sentences.",
		"- issues: each Dispatch issue key the meeting named, such as LINUX-2718, in capitals.",
		"- time: the time of the transcript line where the decision, item or question was said, as that line writes it (H:MM:SS, the time inside the square brackets).",
		"- When a known item is the same as one you write, reuse its text, so the two stay one item.",
		"- speakers: a name for each voice of the transcript that you can name, which the transcript then shows as proposed. part is the number after \"Part\" in the voice's labels, 1 when its labels name no part; speaker is the number after \"Speaker\". how_named is as for attendees. source is the reference of the attendee's note the name comes from (dispatch://...), \"\" unless how_named is \"attendee_notes\". evidence says in a few words of your own why this voice is this person: what the voice said or took on, and where the name comes from. Give again each proposed name you hold to, with its evidence. Leave out a voice you cannot name; never guess one. Names come from what was said and written, never from how a voice sounds.",
		"",
		"Return only JSON matching the provided schema.",
	}, "\n")
	var user strings.Builder
	user.WriteString("The meeting began on " + text.Origin.UTC().Format("2006-01-02 at 15:04") + " UTC; each line's time is from then.\n")
	if len(text.Meeting.Issues) > 0 {
		keys := make([]string, 0, len(text.Meeting.Issues))
		for _, issue := range text.Meeting.Issues {
			keys = append(keys, issue.Key)
		}
		user.WriteString("The meeting is about: " + strings.Join(keys, ", ") + ".\n")
	}
	if len(text.Speakers) > 0 {
		user.WriteString("\nNames proposed for its speakers, which may be wrong:\n")
		for _, line := range text.Speakers {
			user.WriteString("- " + line + "\n")
		}
	}
	if len(text.Items) > 0 {
		user.WriteString("\nThe meeting's items so far, which people in the meeting recorded or earlier notes held:\n")
		for i := range text.Items {
			user.WriteString("- " + itemLine(&text.Items[i]) + "\n")
		}
	}
	writeAttendeeNotes(&user, text.AttendeeNotes)
	user.WriteString("\nTranscript:\n")
	user.WriteString(strings.Join(text.Lines, "\n"))
	return []llm.Message{{Role: "system", Content: system}, {Role: "user", Content: user.String()}}
}

// itemLine is a meeting item as the notes' prompt lists it.
func itemLine(it *storage.Item) string {
	line := "id " + strconv.FormatInt(it.ID, 10) + ", " + it.Kind
	if it.Status != "" {
		line += " (" + it.Status + ")"
	}
	line += ": " + it.Text
	if it.Owner != "" {
		line += "; owner " + it.Owner
	}
	if it.Due != "" {
		line += "; due " + it.Due
	}
	if it.SettledAt != nil {
		line += "; its owner said yes"
	}
	return line
}

// What of the attendees' notes the prompt holds: one note's text is cut at
// attendeeNoteBytes, and notes past attendeeNotesBytes in all are left out,
// so a long spec or a busy issue does not crowd out the transcript.
const (
	attendeeNoteBytes  = 4 << 10
	attendeeNotesBytes = 16 << 10
)

// writeAttendeeNotes writes the notes attendees wrote on the meeting's
// issues into the prompt, each under its reference, author and time, and
// says how many it left out.
func writeAttendeeNotes(user *strings.Builder, notes []storage.AttendeeNote) {
	if len(notes) == 0 {
		return
	}
	user.WriteString("\nNotes people wrote on the meeting's issues since it began, which can say who was there and who took on what:\n")
	left := attendeeNotesBytes
	for i, note := range notes {
		text := strings.TrimSpace(note.Text)
		if len(text) > attendeeNoteBytes {
			text = strings.ToValidUTF8(text[:attendeeNoteBytes], "") + " …[cut]"
		}
		if len(text) > left {
			user.WriteString("(" + strconv.Itoa(len(notes)-i) + " more notes left out)\n")
			return
		}
		left -= len(text)
		user.WriteString("- " + note.Ref + " by " + note.Author + " at " + note.At.UTC().Format("2006-01-02 15:04") + " UTC:\n")
		user.WriteString("  " + strings.ReplaceAll(text, "\n", "\n  ") + "\n")
	}
}

// NotesSchema is the schema a meeting's notes are asked in: storage.Notes'
// fields and a title, an action item with its item_id and without the
// settlement and filed key the store fills, and the names proposed for the
// voices (storage.SpeakerProposal). Strict structured output takes it
// (jsonschema.Strict): every object lists each of its properties as required
// and allows no other. internal/providers' check asks a summarization model
// in a copy of it (notesShapedSchema).
func NotesSchema() map[string]any {
	str := func(description string) map[string]any {
		if description == "" {
			return map[string]any{"type": "string"}
		}
		return map[string]any{"type": "string", "description": description}
	}
	object := func(properties map[string]any) map[string]any {
		required := make([]string, 0, len(properties))
		for name := range properties {
			required = append(required, name)
		}
		slices.Sort(required)
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	}
	list := func(description string, items map[string]any) map[string]any {
		return map[string]any{"type": "array", "description": description, "items": items}
	}
	timeField := str("The time of the transcript line it was said in, H:MM:SS.")
	howNamed := func() map[string]any {
		return map[string]any{"type": "string", "enum": []string{storage.NamedMentioned, storage.NamedInferred, storage.NamedAttendeeNotes}}
	}
	return object(map[string]any{
		"title": str("What the meeting was about, in 4 to 10 words."),
		"attendees": list("Each person in the meeting, by name.", object(map[string]any{
			"name":      str(""),
			"how_named": howNamed(),
		})),
		"bottom_line": list("3 to 5 statements, most important first.", str("")),
		"decisions": list("Each decision, with one status.", object(map[string]any{
			"text":   str(""),
			"status": map[string]any{"type": "string", "enum": storage.DecisionStatuses},
			"time":   timeField,
		})),
		"action_items": list("Each piece of work someone is to do.", object(map[string]any{
			"item_id": map[string]any{"type": "integer", "description": "The id of the known item it is, else 0."},
			"text":    str("The deliverable."),
			"owner":   str("The one person who is to do it; empty when nobody took it."),
			"due":     str("The date said for it; empty when none was."),
			"time":    timeField,
		})),
		"open_questions": list("Each question the meeting left open.", object(map[string]any{
			"text":  str(""),
			"owner": str("Who is to find out; empty when nobody is."),
			"time":  timeField,
		})),
		"topics": list("One section for each topic.", object(map[string]any{
			"title": str(""),
			"body":  str(""),
		})),
		"issues": list("Each Dispatch issue key the meeting named.", str("")),
		"speakers": list("A name for each voice you can name.", object(map[string]any{
			"part":      map[string]any{"type": "integer", "description": "The number after Part in the voice's labels; 1 when they name no part."},
			"speaker":   map[string]any{"type": "integer", "description": "The number after Speaker in the voice's labels."},
			"name":      str(""),
			"how_named": howNamed(),
			"source":    str("The reference of the attendee's note the name comes from; empty unless how_named is attendee_notes."),
			"evidence":  str("Why this voice is this person, in a few words."),
		})),
	})
}
