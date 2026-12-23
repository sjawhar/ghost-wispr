package session

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/meetingnotes"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

var runnerClock = time.Date(2026, 11, 19, 15, 0, 0, 0, time.UTC)

func meetingRunnerStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// recordedMeeting opens a meeting at runnerClock and records session id in
// it with texts, one segment a minute, then ends the session; the meeting
// stays open.
func recordedMeeting(t *testing.T, store *storage.SQLiteStore, id string, texts ...string) storage.Meeting {
	t.Helper()
	m, err := store.OpenMeeting(t.Context(), runnerClock, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(id, runnerClock); err != nil {
		t.Fatal(err)
	}
	for i, text := range texts {
		if err := store.AppendSegment(id, transcribe.Segment{Speaker: i % 2, Text: text, StartTime: float64(60 * i), EndTime: float64(60*i + 5), Timestamp: runnerClock.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession(id, runnerClock.Add(time.Duration(len(texts))*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	return m
}

func closedMeeting(t *testing.T, store *storage.SQLiteStore, id string, texts ...string) storage.Meeting {
	t.Helper()
	m := recordedMeeting(t, store, id, texts...)
	if err := store.CloseMeeting(t.Context(), m.ID, runnerClock.Add(time.Duration(len(texts))*time.Minute), storage.MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	return readRunnerMeeting(t, store, m.ID)
}

func readRunnerMeeting(t *testing.T, store *storage.SQLiteStore, id string) storage.Meeting {
	t.Helper()
	m, err := store.Meeting(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// fakeNotesMaker answers each meeting with notes, or err, and keeps the
// lines and attendees' notes it was given.
type fakeNotesMaker struct {
	calls         int
	lines         []string
	attendeeNotes []storage.AttendeeNote
	err           error
}

func (f *fakeNotesMaker) MeetingNotes(_ context.Context, text *storage.MeetingText) (summary.MeetingNotesResult, error) {
	f.calls++
	f.lines = text.Lines
	f.attendeeNotes = text.AttendeeNotes
	if f.err != nil {
		return summary.MeetingNotesResult{}, f.err
	}
	return summary.MeetingNotesResult{Title: "Release train", Model: "notes-model-1", Notes: storage.Notes{
		BottomLine:  []string{"The train leaves Thursday.", "Ben owns the checklist.", "Nothing blocks it."},
		Decisions:   []storage.NotesDecision{{Text: "Ship on Thursday", Status: storage.DecisionDecided, Time: "0:00:00"}},
		ActionItems: []storage.NotesActionItem{{Text: "Write the release checklist", Owner: "Ben", Due: "2026-11-20", Time: "0:01:00"}},
	}}, nil
}

type documentPut struct{ key, slug, body string }

type fakeDocuments struct {
	puts []documentPut
	err  error
}

func (f *fakeDocuments) PutDocument(_ context.Context, key, slug, body string) (dispatch.Created, error) {
	if f.err != nil {
		return dispatch.Created{}, f.err
	}
	f.puts = append(f.puts, documentPut{key, slug, body})
	return dispatch.Created{ID: "doc", Key: key, Link: "dispatch://" + key + "/artifact/" + slug}, nil
}

type peopleNotesRead struct {
	key  string
	skip []string
}

// fakePeopleNotes answers each issue's read with notes, or err.
type fakePeopleNotes struct {
	notes map[string][]dispatch.PersonNote
	err   error
	reads []peopleNotesRead
}

func (f *fakePeopleNotes) PeopleNotes(_ context.Context, key string, _, _ time.Time, skip []string) ([]dispatch.PersonNote, error) {
	f.reads = append(f.reads, peopleNotesRead{key, skip})
	if f.err != nil {
		return nil, f.err
	}
	return f.notes[key], nil
}

// runnerRig is a MeetingRunner over a real store whose announcements send
// each pending notes version in order, as the Envoy publisher does,
// recording the version each one announced, and fail while failAnnounce is
// set.
type runnerRig struct {
	store        *storage.SQLiteStore
	runner       *MeetingRunner
	notes        *fakeNotesMaker
	docs         *fakeDocuments
	announced    []int
	failAnnounce bool
	syncs        int
	now          time.Time
}

func newRunnerRig(t *testing.T) *runnerRig {
	t.Helper()
	r := &runnerRig{store: meetingRunnerStore(t), notes: &fakeNotesMaker{}, docs: &fakeDocuments{}, now: runnerClock}
	r.runner = &MeetingRunner{
		Store:     r.store,
		Notes:     func() MeetingNotesMaker { return r.notes },
		Documents: func() DocumentWriter { return r.docs },
		Announce: func(ctx context.Context, id string) error {
			if r.failAnnounce {
				return errors.New("the hub is down")
			}
			pending, err := r.store.PendingAnnouncementsOfMeeting(ctx, id)
			if err != nil {
				return err
			}
			for _, a := range pending {
				r.announced = append(r.announced, a.NotesVersion)
				if err := r.store.SetMeetingAnnouncementStatus(ctx, id, a.NotesVersion, storage.EnvoyPublishPublished); err != nil {
					return err
				}
			}
			return nil
		},
		Sync: func(context.Context) error {
			r.syncs++
			return nil
		},
		Now: func() time.Time { return r.now },
	}
	return r
}

// deleteIn makes a deletion in session id, as "Delete text" does: a new
// generation of its meeting, which empties the notes as a version.
func (r *runnerRig) deleteIn(t *testing.T, id string) {
	t.Helper()
	if _, err := r.store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
}

// TestMeetingRunnerClosesASilentMeeting fails if the open meeting is closed
// before 10 minutes pass with no new segment, is not closed once they have,
// or does not end at its last speech for silence.
func TestMeetingRunnerClosesASilentMeeting(t *testing.T) {
	r := newRunnerRig(t)
	m := recordedMeeting(t, r.store, "s1", "Shall we start?", "The train leaves Thursday.")
	last := runnerClock.Add(time.Minute)

	r.now = last.Add(MeetingSilence - time.Second)
	r.runner.Pass(t.Context())
	if got := readRunnerMeeting(t, r.store, m.ID); got.EndAt != nil {
		t.Fatalf("closed %s after the last speech, before %s of silence: %+v", r.now.Sub(last), MeetingSilence, got)
	}
	r.now = last.Add(MeetingSilence)
	r.runner.Pass(t.Context())
	got := readRunnerMeeting(t, r.store, m.ID)
	if got.EndAt == nil || !got.EndAt.Equal(last) || got.EndReason != storage.MeetingEndSilence {
		t.Fatalf("after %s of silence the meeting is %+v; want it ended at its last speech %s for silence", MeetingSilence, got, last)
	}
	r.runner.Pass(t.Context())
}

// TestMeetingRunnerMakesAnnouncesAndSyncsNotes fails if a meeting that owes
// notes does not get them made from its transcript and stored as a version,
// then announced and synced; if a meeting with no words calls the model; or
// if notes are made, failed or dropped while summaries are off.
func TestMeetingRunnerMakesAnnouncesAndSyncsNotes(t *testing.T) {
	r := newRunnerRig(t)
	m := closedMeeting(t, r.store, "s1", "Shall we start?", "The train leaves Thursday.")
	r.now = runnerClock.Add(3 * time.Hour)

	off := r.runner.Notes
	r.runner.Notes = func() MeetingNotesMaker { return nil }
	r.runner.Pass(t.Context())
	if got := readRunnerMeeting(t, r.store, m.ID); got.NotesVersion != 0 || got.NotesStatus != storage.NotesPending {
		t.Fatalf("with summaries off the meeting is %+v; want its notes still pending", got)
	}
	r.runner.Notes = off

	r.runner.Pass(t.Context())
	got := readRunnerMeeting(t, r.store, m.ID)
	if got.NotesVersion != 1 || got.NotesStatus != storage.NotesCompleted || got.Title != "Release train" {
		t.Fatalf("after a pass the meeting is %+v; want version 1 of its notes, completed", got)
	}
	if r.notes.calls != 1 || len(r.notes.lines) != 2 || !slices.Equal(r.announced, []int{1}) || r.syncs != 1 {
		t.Fatalf("model calls %d over %d lines, announced %v, syncs %d; want 1 call over 2 lines, version 1 announced, 1 sync", r.notes.calls, len(r.notes.lines), r.announced, r.syncs)
	}
	var model string
	if err := r.store.DB().QueryRow(`SELECT summary_model FROM meeting_announcements WHERE meeting_id = ? AND notes_version = 1`, m.ID).Scan(&model); err != nil || model != "notes-model-1" {
		t.Fatalf("version 1's recorded model = %q, %v; want the model that made it, notes-model-1", model, err)
	}
	r.runner.Pass(t.Context())
	if r.notes.calls != 1 {
		t.Fatalf("a second pass called the model again: %d calls", r.notes.calls)
	}

	silent := closedMeeting(t, r.store, "s2")
	r.runner.Pass(t.Context())
	if got := readRunnerMeeting(t, r.store, silent.ID); got.NotesStatus != storage.NotesCompleted || got.NotesVersion != 0 || r.notes.calls != 1 {
		t.Fatalf("a meeting with no words is %+v after %d model calls; want it completed with no version and no call", got, r.notes.calls)
	}
}

// TestMeetingRunnerMakesNotesWhileEnvoyRefuses fails if the runner waits
// for Envoy before it makes a meeting's next notes, so that an Envoy outage
// keeps notes a deletion emptied from being made again; or if a version
// made during the outage is not announced, in order, once Envoy takes
// announcements again.
func TestMeetingRunnerMakesNotesWhileEnvoyRefuses(t *testing.T) {
	r := newRunnerRig(t)
	m := closedMeeting(t, r.store, "s1", "Shall we start?", "The train leaves Thursday.")
	r.now = runnerClock.Add(3 * time.Hour)
	r.runner.Pass(t.Context())
	r.deleteIn(t, "s1")
	if got := readRunnerMeeting(t, r.store, m.ID); got.NotesVersion != 2 || got.NotesJSON != "" {
		t.Fatalf("control: the deletion made no emptied version: %+v", got)
	}

	r.failAnnounce = true
	r.runner.Pass(t.Context())
	if got := readRunnerMeeting(t, r.store, m.ID); got.NotesVersion != 3 || got.NotesJSON == "" || r.notes.calls != 2 {
		t.Fatalf("while Envoy refuses, the meeting is at version %d after %d model calls; want its next notes made as version 3", got.NotesVersion, r.notes.calls)
	}
	r.failAnnounce = false
	if err := r.runner.Announce(t.Context(), m.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.announced, []int{1, 2, 3}) {
		t.Fatalf("announced versions = %v; want each of 1, 2 and 3, in order", r.announced)
	}
}

// TestMeetingRunnerFailsNotesTheModelCannotMake fails if notes the model
// does not make are not recorded failed, or a failure is announced.
func TestMeetingRunnerFailsNotesTheModelCannotMake(t *testing.T) {
	r := newRunnerRig(t)
	m := closedMeeting(t, r.store, "s1", "Shall we start?")
	r.now = runnerClock.Add(3 * time.Hour)
	r.notes.err = errors.New("the model answered out of shape")
	r.runner.Pass(t.Context())
	if got := readRunnerMeeting(t, r.store, m.ID); got.NotesStatus != storage.NotesFailed || got.NotesVersion != 0 || len(r.announced) != 0 || r.syncs != 0 {
		t.Fatalf("after the model failed the meeting is %+v, announced %v, syncs %d; want its notes failed, nothing announced or synced", got, r.announced, r.syncs)
	}
}

// TestMeetingRunnerWritesTheNotesToEachIssue fails if an issue someone
// asked to hold the notes does not get each version once, with its
// requester's attribution; if a withdrawn issue gets a further version, or
// does not get the one version saying so after it had notes; if an issue
// withdrawn before any version gets anything; or if a write the unit cannot
// make is recorded as made.
func TestMeetingRunnerWritesTheNotesToEachIssue(t *testing.T) {
	r := newRunnerRig(t)
	ctx := t.Context()
	m := closedMeeting(t, r.store, "s1", "Shall we start?", "The train leaves Thursday.")
	slug := "meeting-" + runnerClock.Format("2006-01-02")
	if err := r.store.AddNoteTarget(ctx, m.ID, "OPS-12", "Ada", runnerClock); err != nil {
		t.Fatal(err)
	}
	if err := r.store.AddNoteTarget(ctx, m.ID, "OPS-13", "Ada", runnerClock); err != nil {
		t.Fatal(err)
	}
	if err := r.store.RemoveNoteTarget(ctx, m.ID, "OPS-13", "Ada", runnerClock); err != nil {
		t.Fatal(err)
	}
	r.now = runnerClock.Add(3 * time.Hour)

	off := r.runner.Documents
	r.runner.Documents = func() DocumentWriter { return nil }
	r.runner.Pass(ctx)
	if targets, err := r.store.NoteTargets(ctx, m.ID); err != nil || targets[0].WrittenVersion != 0 {
		t.Fatalf("with no Dispatch writer the targets are %+v, %v; want nothing written", targets, err)
	}
	r.runner.Documents = off
	r.docs.err = dispatch.ErrNoActor
	r.runner.Pass(ctx)
	if targets, err := r.store.NoteTargets(ctx, m.ID); err != nil || targets[0].WrittenVersion != 0 {
		t.Fatalf("after a refused write the targets are %+v, %v; want nothing recorded written", targets, err)
	}
	r.docs.err = nil

	r.runner.Pass(ctx)
	stored := readRunnerMeeting(t, r.store, m.ID)
	notes, err := storage.ParseNotes(stored.NotesJSON)
	if err != nil {
		t.Fatal(err)
	}
	want := []documentPut{{"OPS-12", slug, meetingnotes.Document(&stored, notes, "Ada")}}
	if !slices.Equal(r.docs.puts, want) {
		t.Fatalf("documents written = %+v, want version 1 on OPS-12 alone", r.docs.puts)
	}
	r.runner.Pass(ctx)
	if len(r.docs.puts) != 1 {
		t.Fatalf("a second pass wrote again: %+v", r.docs.puts)
	}

	r.deleteIn(t, "s1")
	r.runner.Pass(ctx)
	if got := readRunnerMeeting(t, r.store, m.ID); got.NotesVersion != 3 || len(r.docs.puts) != 2 || r.docs.puts[1].key != "OPS-12" {
		t.Fatalf("after a deletion and new notes (version %d) the documents are %+v; want version 3 written to OPS-12, and the emptied version to no issue", got.NotesVersion, r.docs.puts)
	}

	if err := r.store.RemoveNoteTarget(ctx, m.ID, "OPS-12", "Ben", runnerClock.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	r.runner.Pass(ctx)
	withdrawn := readRunnerMeeting(t, r.store, m.ID)
	if len(r.docs.puts) != 3 || r.docs.puts[2] != (documentPut{"OPS-12", slug, meetingnotes.Withdrawal(&withdrawn, "Ben")}) {
		t.Fatalf("after the withdrawal the documents are %+v; want one last version on OPS-12 saying Ben withdrew the notes", r.docs.puts)
	}
	r.deleteIn(t, "s1")
	r.runner.Pass(ctx)
	r.runner.Pass(ctx)
	if got := readRunnerMeeting(t, r.store, m.ID); got.NotesVersion != 5 || len(r.docs.puts) != 3 {
		t.Fatalf("after the withdrawal and version %d the documents are %+v; want nothing more written", got.NotesVersion, r.docs.puts)
	}
}

// TestMeetingRunnerReadsTheAttendeesNotes fails if a meeting's notes are
// made without the notes people wrote on its issues, if the read does not
// skip the documents Ghost Wispr writes the notes in, or if a failed read,
// or no Dispatch reader, keeps the notes from being made.
func TestMeetingRunnerReadsTheAttendeesNotes(t *testing.T) {
	r := newRunnerRig(t)
	ctx := t.Context()
	m := closedMeeting(t, r.store, "s1", "Shall we start?", "The train leaves Thursday.")
	if err := r.store.AddMeetingIssue(ctx, m.ID, "OPS-12", storage.MeetingIssueSpoken); err != nil {
		t.Fatal(err)
	}
	if err := r.store.AddNoteTarget(ctx, m.ID, "OPS-12", "Ben", runnerClock); err != nil {
		t.Fatal(err)
	}
	note := dispatch.PersonNote{Ref: "dispatch://OPS-12/comment/c-1", Author: "wen@example.com", At: runnerClock.Add(time.Hour), Text: "Ben owns the checklist."}
	reader := &fakePeopleNotes{notes: map[string][]dispatch.PersonNote{"OPS-12": {note}}}
	r.runner.AttendeeNotes = func() meetingnotes.NotesReader { return reader }
	r.now = runnerClock.Add(3 * time.Hour)

	r.runner.Pass(ctx)
	want := []storage.AttendeeNote{{Ref: note.Ref, Author: note.Author, At: note.At, Text: note.Text}}
	if !slices.Equal(r.notes.attendeeNotes, want) {
		t.Fatalf("the notes were made with attendees' notes %+v, want %+v", r.notes.attendeeNotes, want)
	}
	if len(reader.reads) != 1 || reader.reads[0].key != "OPS-12" || !slices.Equal(reader.reads[0].skip, []string{"meeting-2026-11-19"}) {
		t.Fatalf("reads = %+v; want OPS-12 read once, skipping its notes document", reader.reads)
	}

	reader.err = errors.New("dispatch: comments answered 503")
	r.deleteIn(t, "s1")
	r.runner.Pass(ctx)
	r.runner.AttendeeNotes = func() meetingnotes.NotesReader { return nil }
	r.deleteIn(t, "s1")
	r.runner.Pass(ctx)
	if got := readRunnerMeeting(t, r.store, m.ID); r.notes.calls != 3 || got.NotesStatus != storage.NotesCompleted {
		t.Fatalf("after a failed read and with no reader the notes were made %d times, meeting %+v; want 3, completed", r.notes.calls, got)
	}
}
