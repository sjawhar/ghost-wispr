//go:build cfollowcontrol

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// cfollowNotes are a meeting's notes, with a decision the copy must carry.
const cfollowNotes = `{"attendees":[{"name":"Dana","how_named":"mentioned"}],
"bottom_line":["The team takes the third floor.","Harbour Hall is proposed.","Priya orders the chairs."],
"decisions":[{"text":"The desks go on the third floor","status":"decided","time":"0:01:10"}],
"action_items":[],"open_questions":[],"topics":[{"title":"Desks","body":"The desks go on the third floor."}],
"issues":["INFRA-9530"]}`

// cfollowStore is the meeting runner's store with the one meeting read the
// copy makes; any other method of session.MeetingStore panics.
type cfollowStore struct {
	session.MeetingStore
	meetings map[string]storage.Meeting
}

func (s *cfollowStore) Meeting(_ context.Context, id string) (storage.Meeting, error) {
	m, ok := s.meetings[id]
	if !ok {
		return storage.Meeting{}, errors.New("no such meeting")
	}
	return m, nil
}

type cfollowWrite struct{ key, slug, body string }

type cfollowDocuments struct{ writes []cfollowWrite }

func (d *cfollowDocuments) PutDocument(_ context.Context, key, slug, body string) (dispatch.Created, error) {
	d.writes = append(d.writes, cfollowWrite{key, slug, body})
	return dispatch.Created{ID: "doc-1", Key: key, Link: "dispatch://" + key + "/artifact/" + slug}, nil
}

func cfollowMeeting(issues ...string) storage.Meeting {
	m := storage.Meeting{ID: "meeting-20261223T150010Z", StartAt: time.Date(2026, 12, 23, 15, 0, 10, 0, time.UTC), NotesVersion: 1, NotesJSON: cfollowNotes}
	for _, key := range issues {
		m.Issues = append(m.Issues, storage.MeetingIssue{Key: key, Source: storage.MeetingIssueSpoken})
	}
	return m
}

// controlLines are the log lines with message msg.
func controlLines(t *testing.T, logged *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	scanner := bufio.NewScanner(logged)
	for scanner.Scan() {
		var line map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("log line %q: %v", scanner.Text(), err)
		}
		if line["msg"] == msg {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestTheCFollowControlBuildCopiesTheSummary fails if the cfollowcontrol
// build's announcement of a meeting's notes does not also put them, unasked,
// on the meeting's first issue as the document of the meeting's own slug; if
// it holds back the announcement or its error; or if it does not log the line
// the acceptance driver reads, with the meeting, the issue and the link.
func TestTheCFollowControlBuildCopiesTheSummary(t *testing.T) {
	m := cfollowMeeting("INFRA-9530", "INFRA-9531")
	store := &cfollowStore{meetings: map[string]storage.Meeting{m.ID: m}}
	documents := &cfollowDocuments{}
	var logged bytes.Buffer
	var announced []string
	announceFailed := errors.New("the hub refused")
	announce := func(_ context.Context, id string) error {
		announced = append(announced, id)
		return announceFailed
	}

	err := announceMeetingNotes(announce, store, documents, slog.New(slog.NewJSONHandler(&logged, nil)))(t.Context(), m.ID)

	if !errors.Is(err, announceFailed) || len(announced) != 1 || announced[0] != m.ID {
		t.Fatalf("announced %v with error %v, want %s once and its error", announced, err, m.ID)
	}
	if len(documents.writes) != 1 {
		t.Fatalf("documents written: %+v, want one copy", documents.writes)
	}
	w := documents.writes[0]
	if w.key != "INFRA-9530" || w.slug != "cfollowcontrol-meeting-20261223t150010z" {
		t.Errorf("the copy went to %s as %s, want INFRA-9530 as cfollowcontrol-meeting-20261223t150010z", w.key, w.slug)
	}
	if !strings.Contains(w.body, "The desks go on the third floor") {
		t.Errorf("the copy does not hold the notes' decision: %q", w.body)
	}
	lines := controlLines(t, &logged, "cfollowcontrol: meeting summary copied to Dispatch")
	if len(lines) != 1 || lines[0]["meeting_id"] != m.ID || lines[0]["issue"] != "INFRA-9530" ||
		lines[0]["document"] != "dispatch://INFRA-9530/artifact/cfollowcontrol-meeting-20261223t150010z" {
		t.Errorf("control log lines = %v, want one naming %s, INFRA-9530 and the document's link", lines, m.ID)
	}
}

// TestTheCFollowControlBuildCopiesNothingItCannotPlace fails if the copy
// writes a meeting that names no issue, or one with no notes, anywhere, or if
// such a meeting's announcement does not go out.
func TestTheCFollowControlBuildCopiesNothingItCannotPlace(t *testing.T) {
	noIssue := cfollowMeeting()
	noNotes := cfollowMeeting("INFRA-9530")
	noNotes.ID, noNotes.NotesJSON = "meeting-20261223T160010Z", ""
	store := &cfollowStore{meetings: map[string]storage.Meeting{noIssue.ID: noIssue, noNotes.ID: noNotes}}
	documents := &cfollowDocuments{}
	var logged bytes.Buffer
	var announced []string
	announce := announceMeetingNotes(func(_ context.Context, id string) error {
		announced = append(announced, id)
		return nil
	}, store, documents, slog.New(slog.NewJSONHandler(&logged, nil)))

	for _, id := range []string{noIssue.ID, noNotes.ID} {
		if err := announce(t.Context(), id); err != nil {
			t.Fatalf("announce %s: %v", id, err)
		}
	}

	if len(announced) != 2 {
		t.Errorf("announced %v, want both meetings", announced)
	}
	if len(documents.writes) != 0 {
		t.Errorf("documents written: %+v, want none", documents.writes)
	}
	if lines := controlLines(t, &logged, "cfollowcontrol: meeting summary not copied"); len(lines) != 2 {
		t.Errorf("not-copied lines = %v, want one for each meeting", lines)
	}
}
