package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/meetingnotes"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// meetingView is GET /api/meetings/{id}'s body, and POST /api/meetings':
// the meeting's fields, its notes as an object (nil, null in JSON, before
// the first version and for a version a deletion emptied) and as markdown,
// its items, and the issues asked to hold its notes.
type meetingView struct {
	storage.Meeting
	Notes         *storage.Notes       `json:"notes"`
	NotesMarkdown string               `json:"notes_markdown"`
	Items         []storage.Item       `json:"items"`
	NoteTargets   []storage.NoteTarget `json:"note_targets"`
}

// meetingDetail is m as GET /api/meetings/{id} serves it (meetingView), its
// markdown dated in zone, the office's time zone.
func meetingDetail(ctx context.Context, store SessionStore, m *storage.Meeting, zone *time.Location) (meetingView, error) {
	notes, err := storage.ParseNotes(m.NotesJSON)
	if err != nil {
		return meetingView{}, fmt.Errorf("meeting %s: %w", m.ID, err)
	}
	items, err := store.MeetingItems(ctx, m.ID)
	if err != nil {
		return meetingView{}, err
	}
	targets, err := store.NoteTargets(ctx, m.ID)
	if err != nil {
		return meetingView{}, err
	}
	return meetingView{Meeting: *m, Notes: notes, NotesMarkdown: meetingnotes.Markdown(m, notes, zone), Items: items, NoteTargets: targets}, nil
}

// officeZone is the office's time zone of the settings saved last
// (meetings.time_zone); nil, UTC, with no settings.
func officeZone(cs *config.Store) *time.Location {
	if cs == nil {
		return nil
	}
	cfg := cs.Get()
	return cfg.Meetings.Location()
}

// registerMeetingRoutes serves the meetings: GET /api/meetings?date= (the
// meetings that started on date, today in UTC by default, as GET
// /api/sessions reads a date), GET /api/meetings/{id}, and POST
// /api/meetings, which makes an ended meeting over the sessions that
// started in its bounds: a recording replayed for a quality check, or a
// meeting held without "Wispr". A meeting's notes are dated in the office's
// time zone of cs.
func registerMeetingRoutes(mux routeMux, store SessionStore, cs *config.Store) {
	mux.HandleFunc("GET /api/meetings", func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		if date == "" {
			date = time.Now().UTC().Format("2006-01-02")
		}
		meetings, err := store.MeetingsByDate(r.Context(), date)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("list meetings: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, meetings)
	})

	mux.HandleFunc("GET /api/meetings/{id}", func(w http.ResponseWriter, r *http.Request) {
		m, err := store.Meeting(r.Context(), r.PathValue("id"))
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, sql.ErrNoRows) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, fmt.Sprintf("get meeting: %v", err))
			return
		}
		view, err := meetingDetail(r.Context(), store, &m, officeZone(cs))
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get meeting: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, view)
	})

	mux.HandleFunc("POST /api/meetings", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var body struct {
			StartAt string `json:"start_at"`
			EndAt   string `json:"end_at"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		start, startErr := time.Parse(time.RFC3339, body.StartAt)
		end, endErr := time.Parse(time.RFC3339, body.EndAt)
		if startErr != nil || endErr != nil {
			writeJSONError(w, http.StatusBadRequest, "start_at and end_at must be RFC 3339 times")
			return
		}
		if !end.After(start) {
			writeJSONError(w, http.StatusBadRequest, "end_at must come after start_at")
			return
		}
		m, err := store.CreateMeetingOver(r.Context(), start, end)
		if err != nil {
			switch {
			case errors.Is(err, storage.ErrMeetingOverlap):
				writeJSONError(w, http.StatusConflict, err.Error())
			case errors.Is(err, storage.ErrNoSessionsInBounds):
				writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
			default:
				writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("make meeting: %v", err))
			}
			return
		}
		view, err := meetingDetail(r.Context(), store, &m, officeZone(cs))
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("read the meeting made: %v", err))
			return
		}
		writeJSON(w, http.StatusCreated, view)
	})
}
