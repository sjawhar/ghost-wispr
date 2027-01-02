package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/embedding"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/providers"
	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/tts"
)

type recordingRestoreInProgress interface {
	RecordingRestoreInProgress()
}

func isRecordingRestoreInProgress(err error) bool {
	var restoring recordingRestoreInProgress
	return errors.As(err, &restoring)
}

type SessionStore interface {
	GetSessionsByDate(date string, includeDiscarded bool) ([]storage.Session, error)
	GetSession(id string) (storage.Session, error)
	// RefinementMarks returns the refinement mark of each of ids that
	// carries one (storage.RefinementMarkHolds): a response reads a pending
	// refinement on a unit that does not refine recordings from it
	// (readRefinements).
	RefinementMarks(ids []string) (map[string]string, error)
	GetAllEmbeddings() ([]storage.StoredEmbedding, error)
	GetSegments(sessionID string) ([]transcribe.Segment, error)
	GetSegmentsInTimeRange(sessionID string, startTime, endTime float64) ([]transcribe.Segment, error)
	SegmentsInRange(sessionID string, sinceMs, untilMs int64) ([]transcribe.Segment, error)
	GetDates() ([]string, error)
	UpdateTitle(sessionID, title string) error
	// DeleteSession deletes the session and returns the audio_path its row
	// had when it went. It first records the directory of each recording the
	// row names, found as recording.Resolve finds it in audioDir, and
	// deletes nothing if it cannot.
	// ReserveRawSessionErase commits the raw microphone capture's original
	// and hidden paths before the API hides it. It returns the persisted hidden
	// path, reusing one a prior failed recovery reserved.
	ReserveRawSessionErase(id, originalPath, hiddenPath string) (string, error)
	CancelRawSessionErase(id, hiddenPath string) error
	SourceSessionIDs(sessionID string) ([]string, error)
	// NamedAudio lists, absolute, every audio file a session names, the
	// recordings a restored session's Drive folder holds in the audio
	// directory included: a session delete leaves those files.
	NamedAudio(audioDir string) ([]string, error)
	// DeletedSessionAudio lists the delete records: a session delete erases
	// the files its records list, the recordings a restored folder held
	// included. ClearDeletedSessionAudio forgets one once every file of the
	// session is off its name.
	DeletedSessionAudio() ([]storage.DeletedSessionAudio, error)
	ClearDeletedSessionAudio(id string) error
	// DeleteSession deletes the session and those merged into it, and
	// writes the SESSION-DELETED journal line of each row it removed.
	DeleteSession(id, audioDir string) (string, error)
	MergeSessions(newID string, sourceIDs []string, startedAt, endedAt time.Time, opts ...storage.EndOption) error
	Search(query string, opts storage.SearchOptions) ([]storage.SearchResult, error)
	AggregateSessions(opts storage.AggregateOptions) (storage.AggregateResult, error)
	GetEventsSince(cursor int64, limit int) ([]storage.StoredEvent, error)
	GetSessionsForBackfill() ([]string, error)
	// VoiceItems lists the meeting voice's record of a session, by exchange.
	VoiceItems(sessionID string) ([]storage.VoiceItem, error)
}

// VersionInfo holds build metadata exposed via /api/version.
type VersionInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`
}

var versionInfo VersionInfo

// SetVersionInfo sets the build metadata for the /api/version endpoint.
func SetVersionInfo(v VersionInfo) { versionInfo = v }

// hasSegmentForSpeaker checks if any segment in the list matches the speaker filter.
// speaker can be a numeric index (e.g., "0", "1") or a speaker name (e.g., "Ben").
// speakerNames is a JSON string like {"0": {"name": "Ben", ...}, ...}
func hasSegmentForSpeaker(segments []transcribe.Segment, speaker string, speakerNames string) bool {
	if speaker == "" {
		return true
	}

	// Try to parse as numeric index first
	if idx, err := strconv.Atoi(speaker); err == nil {
		// Numeric speaker index
		for i := range segments {
			if segments[i].Speaker == idx {
				return true
			}
		}
		return false
	}

	// Parse as speaker name (case-insensitive)
	speakerIndex := getSpeakerIndexByName(speakerNames, speaker)
	if speakerIndex == -1 {
		return false
	}

	for i := range segments {
		if segments[i].Speaker == speakerIndex {
			return true
		}
	}
	return false
}

// getSpeakerIndexByName looks up a speaker index by name in the speakerNames JSON.
// Returns -1 if not found. Matching is case-insensitive.
func getSpeakerIndexByName(speakerNames string, name string) int {
	if speakerNames == "" || speakerNames == "{}" {
		return -1
	}

	var speakers map[string]map[string]interface{}
	if err := json.Unmarshal([]byte(speakerNames), &speakers); err != nil {
		return -1
	}

	for idxStr, speakerMap := range speakers {
		if nameVal, ok := speakerMap["name"]; ok {
			if speakerName, ok := nameVal.(string); ok {
				if strings.EqualFold(speakerName, name) {
					if idx, err := strconv.Atoi(idxStr); err == nil {
						return idx
					}
				}
			}
		}
	}

	return -1
}

// configuredAudioDir returns the audio directory a recording is read from
// when it is not where its entry points (recording.Resolve), as configured
// now.
func configuredAudioDir(cfgStore *config.Store) func() string {
	return func() string {
		if cfgStore == nil {
			return ""
		}
		return cfgStore.Get().AudioDir
	}
}

// maxLoggedReader bounds the reader a segments read records. An Envoy session
// id is far shorter.
const maxLoggedReader = 200

// auditLogger is the logger of the segments-read record, which logging.Unleveled
// writes at every log_level.
func auditLogger() *slog.Logger {
	return logging.Audit()
}

func registerAPIRoutes(mux routeMux, store SessionStore, controls *ControlHooks, healthChecker HealthChecker, cfgStore *config.Store, embeddingClient embedding.Client) {
	audioDir := configuredAudioDir(cfgStore)

	// Health check endpoints
	mux.HandleFunc("GET /healthz/live", func(w http.ResponseWriter, r *http.Request) {
		handleHealthzLive(w, r, healthChecker)
	})
	mux.HandleFunc("GET /healthz/ready", func(w http.ResponseWriter, r *http.Request) {
		handleHealthzReady(w, r, healthChecker)
	})

	// Fault injection endpoint — only available in test mode
	mux.HandleFunc("POST /api/test/fault/deepgram-disconnect", func(w http.ResponseWriter, r *http.Request) {
		if os.Getenv("GHOST_WISPR_TEST_MODE") != "true" {
			writeJSONError(w, http.StatusForbidden, "test mode not enabled")
			return
		}
		if controls.FaultDeepgramDisconnect == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "deepgram not configured")
			return
		}
		if err := controls.FaultDeepgramDisconnect(); err != nil {
			if errors.Is(err, ErrDeepgramNotConfigured) {
				writeJSONError(w, http.StatusServiceUnavailable, err.Error())
				return
			}
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("fault injection failed: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"triggered": true})
	})

	// Mic diagnostic endpoint
	mux.HandleFunc("POST /api/diagnostic/mic", func(w http.ResponseWriter, r *http.Request) {
		if controls.DiagnoseMic == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "mic diagnostic not available")
			return
		}
		report, err := controls.DiagnoseMic(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("mic diagnostic failed: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, report)
	})

	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, versionInfo)
	})

	mux.HandleFunc("GET /api/openapi.json", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, OpenAPISpec())
	})

	mux.HandleFunc("GET /api/search/semantic", func(w http.ResponseWriter, r *http.Request) {
		if embeddingClient == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]string{
				"error":      "semantic search unavailable",
				"suggestion": "use /api/search for keyword search",
			})
			return
		}

		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			writeJSONError(w, http.StatusBadRequest, "q parameter is required")
			return
		}

		limit := 10
		if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
			parsedLimit, err := strconv.Atoi(rawLimit)
			if err != nil || parsedLimit <= 0 {
				writeJSONError(w, http.StatusBadRequest, "limit must be a positive integer")
				return
			}
			limit = parsedLimit
		}

		var dateFrom, dateTo *time.Time
		if rawDateFrom := strings.TrimSpace(r.URL.Query().Get("date_from")); rawDateFrom != "" {
			parsed, err := time.Parse(time.RFC3339, rawDateFrom)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "date_from must be RFC3339")
				return
			}
			dateFrom = &parsed
		}
		if rawDateTo := strings.TrimSpace(r.URL.Query().Get("date_to")); rawDateTo != "" {
			parsed, err := time.Parse(time.RFC3339, rawDateTo)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "date_to must be RFC3339")
				return
			}
			dateTo = &parsed
		}

		vectors, err := embeddingClient.Embed(r.Context(), []string{q}, embedding.TaskTypeQuery)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("embed query: %v", err))
			return
		}
		if len(vectors) == 0 {
			writeJSONError(w, http.StatusInternalServerError, "embed query: no vectors returned")
			return
		}

		model := ""
		if reporter, ok := embeddingClient.(interface{ ReportedModel() string }); ok {
			model = reporter.ReportedModel()
		}

		allEmbeddings, err := store.GetAllEmbeddings()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("load embeddings: %v", err))
			return
		}
		if len(allEmbeddings) == 0 {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "no embeddings indexed yet"})
			return
		}

		type scoredEmbedding struct {
			sessionID  string
			title      string
			similarity float32
			chunkIndex int
		}

		// Build a session cache and pre-filter embeddings by date
		sessionCache := make(map[string]*storage.Session)
		queryVector := vectors[0]
		scored := make([]scoredEmbedding, 0, len(allEmbeddings))
		for _, emb := range allEmbeddings {
			sess, ok := sessionCache[emb.SessionID]
			if !ok {
				s, err := store.GetSession(emb.SessionID)
				if err != nil {
					continue
				}
				sess = &s
				sessionCache[emb.SessionID] = sess
			}
			if dateFrom != nil && sess.StartedAt.Before(*dateFrom) {
				continue
			}
			if dateTo != nil && sess.StartedAt.After(*dateTo) {
				continue
			}
			scored = append(scored, scoredEmbedding{
				sessionID:  emb.SessionID,
				title:      sess.Title,
				similarity: cosineSimilarity(queryVector, emb.Vector),
				chunkIndex: emb.ChunkIndex,
			})
		}

		sort.Slice(scored, func(i, j int) bool {
			return scored[i].similarity > scored[j].similarity
		})

		if limit > len(scored) {
			limit = len(scored)
		}
		top := scored[:limit]

		results := make([]map[string]any, 0, len(top))
		for _, item := range top {
			results = append(results, map[string]any{
				"session_id":  item.sessionID,
				"title":       item.title,
				"similarity":  item.similarity,
				"chunk_index": item.chunkIndex,
			})
		}

		writeJSON(w, http.StatusOK, map[string]any{"model": model, "results": results})
	})

	// Full-text search endpoint
	mux.HandleFunc("GET /api/search", func(w http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			writeJSON(w, http.StatusOK, []storage.SearchResult{})
			return
		}
		opts := storage.SearchOptions{
			DateFrom: strings.TrimSpace(r.URL.Query().Get("date_from")),
			DateTo:   strings.TrimSpace(r.URL.Query().Get("date_to")),
			Preset:   strings.TrimSpace(r.URL.Query().Get("preset")),
			Speaker:  strings.TrimSpace(r.URL.Query().Get("speaker")),
		}
		results, err := store.Search(q, opts)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("search failed: %v", err))
			return
		}

		// Filter results by speaker if specified
		if opts.Speaker != "" {
			filtered := make([]storage.SearchResult, 0, len(results))
			for _, result := range results {
				sess, err := store.GetSession(result.SessionID)
				if err != nil {
					slog.Warn("speaker filter: failed to load session", "session_id", result.SessionID, "error", err)
					continue
				}

				// Get segments for this session
				segs, err := store.GetSegments(result.SessionID)
				if err != nil {
					slog.Warn("speaker filter: failed to load segments", "session_id", result.SessionID, "error", err)
					continue
				}

				// Check if any segment matches the speaker filter
				if hasSegmentForSpeaker(segs, opts.Speaker, sess.SpeakerNames) {
					filtered = append(filtered, result)
				}
			}
			results = filtered
		}

		writeJSON(w, http.StatusOK, results)
	})

	// Event polling endpoint
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		// Parse cursor (default 0)
		cursor := int64(0)
		if rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor")); rawCursor != "" {
			parsedCursor, err := strconv.ParseInt(rawCursor, 10, 64)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "cursor must be a valid integer")
				return
			}
			cursor = parsedCursor
		}

		// Parse limit (default 50, max 200)
		limit := 50
		if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
			parsedLimit, err := strconv.Atoi(rawLimit)
			if err != nil || parsedLimit <= 0 {
				writeJSONError(w, http.StatusBadRequest, "limit must be a positive integer")
				return
			}
			if parsedLimit > 200 {
				parsedLimit = 200
			}
			limit = parsedLimit
		}

		// Parse types filter (comma-separated)
		var typeFilter map[string]bool
		if rawTypes := strings.TrimSpace(r.URL.Query().Get("types")); rawTypes != "" {
			typeFilter = make(map[string]bool)
			for _, t := range strings.Split(rawTypes, ",") {
				if trimmed := strings.TrimSpace(t); trimmed != "" {
					typeFilter[trimmed] = true
				}
			}
		}

		// Fetch events with limit+1 to detect has_more
		events, err := store.GetEventsSince(cursor, limit+1)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("fetch events: %v", err))
			return
		}

		// Determine has_more and trim to limit
		hasMore := len(events) > limit
		if hasMore {
			events = events[:limit]
		}

		// Filter by types if specified
		if len(typeFilter) > 0 {
			filtered := make([]storage.StoredEvent, 0, len(events))
			for _, ev := range events {
				if typeFilter[ev.EventType] {
					filtered = append(filtered, ev)
				}
			}
			events = filtered
		}

		// Calculate next_cursor (ID of last event, or cursor if no events)
		nextCursor := cursor
		if len(events) > 0 {
			nextCursor = events[len(events)-1].ID
		}

		// Parse payloads into map[string]any
		type EventResponse struct {
			ID        int64                  `json:"id"`
			EventType string                 `json:"event_type"`
			Payload   map[string]interface{} `json:"payload"`
			CreatedAt time.Time              `json:"created_at"`
		}

		responseEvents := make([]EventResponse, 0, len(events))
		for _, ev := range events {
			var payload map[string]interface{}
			if err := json.Unmarshal([]byte(ev.Payload), &payload); err != nil {
				// If payload is not valid JSON, use empty map
				payload = make(map[string]interface{})
			}
			responseEvents = append(responseEvents, EventResponse{
				ID:        ev.ID,
				EventType: ev.EventType,
				Payload:   payload,
				CreatedAt: ev.CreatedAt,
			})
		}

		response := map[string]interface{}{
			"events":      responseEvents,
			"next_cursor": nextCursor,
			"has_more":    hasMore,
		}

		writeJSON(w, http.StatusOK, response)
	})
	registerRestoreRoutes(mux, controls)
	registerLogRoutes(mux, controls)

	// Manual session control endpoints
	mux.HandleFunc("POST /api/sessions/start", func(w http.ResponseWriter, r *http.Request) {
		if controls.StartSession == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "session management not available")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var body struct {
			TitleHint string `json:"title_hint"`
		}
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		sessionID, err := controls.StartSession(ctx, body.TitleHint)
		if err != nil {
			switch {
			case errors.Is(err, session.ErrSessionAlreadyActive):
				writeJSONError(w, http.StatusConflict, "session already active")
			case errors.Is(err, session.ErrCapturePaused):
				writeJSONError(w, http.StatusConflict, "capture is paused; resume before starting a session")
			default:
				writeJSONError(w, http.StatusInternalServerError, "internal error")
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"session_id": sessionID})
	})

	// POST /api/sessions/current/stop must be registered before POST /api/sessions/{id}/stop
	// to avoid the ServeMux matching "current" as an {id}.
	mux.HandleFunc("POST /api/sessions/current/stop", func(w http.ResponseWriter, r *http.Request) {
		if controls.EndSession == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "session management not available")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := controls.EndSession(ctx); err != nil {
			if errors.Is(err, session.ErrNoActiveSession) {
				writeJSONError(w, http.StatusConflict, "no active session")
			} else {
				writeJSONError(w, http.StatusInternalServerError, "internal error")
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
	})

	mux.HandleFunc("POST /api/sessions/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}
		if controls.StopSession == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "session management not available")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := controls.StopSession(ctx, sessionID); err != nil {
			if errors.Is(err, session.ErrNoActiveSession) {
				writeJSONError(w, http.StatusNotFound, fmt.Sprintf("session %s is not active", sessionID))
			} else {
				writeJSONError(w, http.StatusInternalServerError, "internal error")
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		if date == "" {
			date = time.Now().UTC().Format("2006-01-02")
		}

		sessions, err := store.GetSessionsByDate(date, r.URL.Query().Get("include_discarded") == "true")
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("list sessions: %v", err))
			return
		}
		if sessions, err = readRefinements(store, controls, sessions); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("list sessions: %v", err))
			return
		}

		writeJSON(w, http.StatusOK, sessions)
	})

	mux.HandleFunc("GET /api/sessions/aggregate", func(w http.ResponseWriter, r *http.Request) {
		opts := storage.AggregateOptions{
			DateFrom: strings.TrimSpace(r.URL.Query().Get("date_from")),
			DateTo:   strings.TrimSpace(r.URL.Query().Get("date_to")),
			Preset:   strings.TrimSpace(r.URL.Query().Get("preset")),
			GroupBy:  strings.TrimSpace(r.URL.Query().Get("group_by")),
		}
		if opts.GroupBy == "" {
			opts.GroupBy = "date"
		}
		if opts.GroupBy != "date" && opts.GroupBy != "preset" {
			writeJSONError(w, http.StatusBadRequest, "group_by must be 'date' or 'preset'")
			return
		}
		result, err := store.AggregateSessions(opts)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("aggregate sessions: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, result)
	})

	mux.HandleFunc("GET /api/sessions/current/transcript", func(w http.ResponseWriter, r *http.Request) {
		if controls.ActiveSession == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "active session tracking not available")
			return
		}

		sessionID, _ := controls.ActiveSession()
		if sessionID == "" {
			writeJSONError(w, http.StatusNotFound, "no active session")
			return
		}

		sessionData, err := store.GetSession(sessionID)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, fmt.Sprintf("get session: %v", err))
			return
		}

		if err := readRefinement(store, controls, &sessionData); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get session: %v", err))
			return
		}

		segments, err := store.GetSegments(sessionID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get segments: %v", err))
			return
		}

		// Filter by ?since= query parameter for incremental polling
		since := strings.TrimSpace(r.URL.Query().Get("since"))
		if since != "" {
			sinceTime, err := strconv.ParseInt(since, 10, 64)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "since must be a valid Unix timestamp")
				return
			}
			sinceTimeObj := time.Unix(0, sinceTime*int64(time.Millisecond))
			filtered := make([]transcribe.Segment, 0, len(segments))
			for i := range segments {
				if segments[i].Timestamp.After(sinceTimeObj) {
					filtered = append(filtered, segments[i])
				}
			}
			segments = filtered
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"session":  sessionData,
			"segments": segments,
		})
	})

	mux.HandleFunc("GET /api/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}

		sessionData, err := store.GetSession(sessionID)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, fmt.Sprintf("get session: %v", err))
			return
		}

		segments, err := store.GetSegments(sessionID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get session segments: %v", err))
			return
		}
		if err := readRefinement(store, controls, &sessionData); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get session: %v", err))
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"session":  sessionData,
			"segments": segments,
		})
	})

	mux.HandleFunc("GET /api/sessions/{id}/segments", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}

		query := r.URL.Query()
		// The log sink keeps its newest entries in memory, so a caller cannot
		// hold the unit's memory with one long reader.
		reader := strings.TrimSpace(query.Get("reader"))
		if len(reader) > maxLoggedReader {
			reader = reader[:maxLoggedReader]
		}

		// Absent bounds leave the whole session: 0 drops nothing below it, and
		// no upper bound caps it.
		var sinceMs int64
		untilMs := int64(math.MaxInt64)
		sinceStr := strings.TrimSpace(query.Get("since"))
		untilStr := strings.TrimSpace(query.Get("until"))
		if sinceStr != "" {
			v, err := strconv.ParseInt(sinceStr, 10, 64)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "since must be a Unix millisecond timestamp")
				return
			}
			sinceMs = v
		}
		if untilStr != "" {
			v, err := strconv.ParseInt(untilStr, 10, 64)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "until must be a Unix millisecond timestamp")
				return
			}
			untilMs = v
		}

		// Get session to access speaker names
		sess, err := store.GetSession(sessionID)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, fmt.Sprintf("get session: %v", err))
			return
		}

		// reader names the reader for the record and grants nothing.
		auditLogger().Info("segments read", "reader", reader, "session_id", sessionID, "since", sinceMs, "until", untilMs)

		var segments []transcribe.Segment
		if sinceStr != "" || untilStr != "" {
			segments, err = store.SegmentsInRange(sessionID, sinceMs, untilMs)
		} else {
			segments, err = store.GetSegments(sessionID)
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get segments: %v", err))
			return
		}

		// Filter by speaker if specified
		speaker := strings.TrimSpace(query.Get("speaker"))
		if speaker != "" {
			filtered := make([]transcribe.Segment, 0, len(segments))
			for i := range segments {
				if hasSegmentForSpeaker(segments[i:i+1], speaker, sess.SpeakerNames) {
					filtered = append(filtered, segments[i])
				}
			}
			segments = filtered
		}

		writeJSON(w, http.StatusOK, segments)
	})

	mux.HandleFunc("DELETE /api/sessions/{id}/segments/{segmentID}", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}
		// The two deletion actions (Sami, 2026-11-12,
		// dispatch://INFRA-2961/ask/8dcb4d3f-a256-45dd-b0ac-ed4b06fe2a05): no
		// client gets one by default.
		var deleteSegment func(context.Context, string, int64, int) error
		textOnly := false
		switch modes := r.URL.Query()["mode"]; {
		case len(modes) == 1 && modes[0] == segmentDeleteText:
			deleteSegment = controls.DeleteSegmentText
			textOnly = true
		case len(modes) == 1 && modes[0] == segmentDeleteTextAndAudio:
			deleteSegment = controls.DeleteSegment
		default:
			writeJSONError(w, http.StatusBadRequest, `mode must be "text" (Delete text: the words only; the recording and the Drive files stay) or "text_and_audio" (Delete text and audio: the words, their audio, and the Drive files replaced)`)
			return
		}
		segmentID, err := strconv.ParseInt(r.PathValue("segmentID"), 10, 64)
		if err != nil || segmentID <= 0 {
			writeJSONError(w, http.StatusNotFound, "segment not found")
			return
		}
		revisions := r.URL.Query()["revision"]
		if len(revisions) != 1 {
			writeJSONError(w, http.StatusBadRequest, "transcript revision is required")
			return
		}
		revision, err := strconv.Atoi(revisions[0])
		if err != nil || revision < 0 || (revision == 0 && !textOnly) {
			writeJSONError(w, http.StatusBadRequest, "transcript revision must be a positive integer, except 0 for an untimed Delete text segment")
			return
		}
		sessionData, err := store.GetSession(sessionID)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, fmt.Sprintf("get session: %v", err))
			return
		}
		if sessionData.Status == storage.SessionActive {
			writeJSONError(w, http.StatusConflict, "This conversation is still being recorded. Delete the segment after it ends.")
			return
		}
		if deleteSegment == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "segment deletion is not configured")
			return
		}
		if err := deleteSegment(r.Context(), sessionID, segmentID, revision); err != nil {
			switch {
			case errors.Is(err, storage.ErrSegmentNotFound):
				writeJSONError(w, http.StatusNotFound, "segment not found")
			case errors.Is(err, storage.ErrSegmentSessionActive):
				writeJSONError(w, http.StatusConflict, "This conversation is still being recorded. Delete the segment after it ends.")
			case isRecordingRestoreInProgress(err):
				writeJSONError(w, http.StatusConflict, "Restoring the recording; try again shortly.")
			case errors.Is(err, storage.ErrSegmentSplicePending):
				writeJSONError(w, http.StatusConflict, "A previous segment deletion is still being recovered. Try again after it completes.")
			case errors.Is(err, storage.ErrStaleTranscriptRevision):
				writeJSONError(w, http.StatusConflict, "the transcript changed; refresh and try again")
			case errors.Is(err, storage.ErrMergeProvenanceUnavailable):
				writeJSONError(w, http.StatusConflict, "part of this conversation's merge history can't be traced, so nothing in it can be deleted safely")
			case errors.Is(err, storage.ErrRefinedSegmentsUnavailable):
				writeJSONError(w, http.StatusConflict, "this conversation is still being refined; delete once it finishes")
			case errors.Is(err, ErrSegmentRefinementFailed), errors.Is(err, ErrSegmentRecordingRestoring):
				writeJSONError(w, http.StatusConflict, err.Error())
			case errors.As(err, new(*SegmentRecordingUnavailableError)):
				writeJSONError(w, http.StatusConflict, err.Error())
			case errors.Is(err, ErrSegmentRawAudioKept):
				writeJSONError(w, http.StatusUnprocessableEntity, err.Error())
			default:
				writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("delete segment: %v", err))
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("PATCH /api/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var body struct {
			Title *string `json:"title"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}

		if body.Title != nil && len(*body.Title) > 500 {
			writeJSONError(w, http.StatusBadRequest, "title too long (max 500 characters)")
			return
		}

		if body.Title != nil {
			if err := store.UpdateTitle(sessionID, *body.Title); err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
					status = http.StatusNotFound
				}
				writeJSONError(w, status, fmt.Sprintf("update session title: %v", err))
				return
			}
		}

		sessionData, err := store.GetSession(sessionID)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, fmt.Sprintf("get session: %v", err))
			return
		}
		if err := readRefinement(store, controls, &sessionData); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get session: %v", err))
			return
		}

		writeJSON(w, http.StatusOK, sessionData)
	})

	mux.HandleFunc("POST /api/sessions/merge", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var body struct {
			SessionIDs []string `json:"session_ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if len(body.SessionIDs) < 2 {
			writeJSONError(w, http.StatusBadRequest, "at least 2 session IDs required")
			return
		}

		var earliest time.Time
		var latest time.Time
		for _, id := range body.SessionIDs {
			if !storage.ValidSessionID(id) {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid session id: %s", id))
				return
			}

			sess, err := store.GetSession(id)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("session not found: %s", id))
				return
			}

			if earliest.IsZero() || sess.StartedAt.Before(earliest) {
				earliest = sess.StartedAt
			}
			if sess.EndedAt != nil && (latest.IsZero() || sess.EndedAt.After(latest)) {
				latest = *sess.EndedAt
			}
		}

		newID, err := nextMergedSessionID(store, earliest)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("choose merged session id: %v", err))
			return
		}
		if err := store.MergeSessions(newID, body.SessionIDs, earliest, latest, refinementOwed(controls)...); err != nil {
			if errors.Is(err, storage.ErrMergeReplacementPending) || errors.Is(err, storage.ErrMergeSessionActive) || errors.Is(err, storage.ErrMergeSourceUnavailable) || errors.Is(err, storage.ErrMergeSessionExists) || errors.Is(err, storage.ErrSessionAudioPending) {
				writeJSONError(w, http.StatusConflict, err.Error())
				return
			}
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("merge sessions: %v", err))
			return
		}
		if controls.OnSessionsMerged != nil {
			controls.OnSessionsMerged(body.SessionIDs)
		}

		if controls.OnSessionMerged != nil {
			go controls.OnSessionMerged(context.Background(), newID)
		}

		merged, err := store.GetSession(newID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get merged session: %v", err))
			return
		}
		if err := readRefinement(store, controls, &merged); err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get merged session: %v", err))
			return
		}

		writeJSON(w, http.StatusOK, merged)
	})

	mux.HandleFunc("POST /api/sessions/auto-merge", func(w http.ResponseWriter, r *http.Request) {
		gapStr := r.URL.Query().Get("gap")
		if gapStr == "" {
			gapStr = "300"
		}
		gapSec, err := strconv.Atoi(gapStr)
		if err != nil || gapSec <= 0 {
			writeJSONError(w, http.StatusBadRequest, "gap must be a positive integer (seconds)")
			return
		}
		gap := time.Duration(gapSec) * time.Second

		dateStr := r.URL.Query().Get("date")
		if dateStr == "" {
			writeJSONError(w, http.StatusBadRequest, "date parameter required (YYYY-MM-DD)")
			return
		}

		sessions, err := store.GetSessionsByDate(dateStr, false)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get sessions: %v", err))
			return
		}

		sort.Slice(sessions, func(i, j int) bool {
			return sessions[i].StartedAt.Before(sessions[j].StartedAt)
		})

		var groups [][]string
		var currentGroup []string
		var prevEnded *time.Time

		for i := range sessions {
			sess := &sessions[i]
			if sess.Status == storage.SessionMerged {
				if len(currentGroup) >= 2 {
					groups = append(groups, currentGroup)
				}
				currentGroup = nil
				prevEnded = nil
				continue
			}
			if sess.Status == storage.SessionActive {
				slog.Warn("auto-merge skipped recording session", "session_id", sess.ID)
				if len(currentGroup) >= 2 {
					groups = append(groups, currentGroup)
				}
				currentGroup = nil
				prevEnded = nil
				continue
			}
			if sess.TestSession {
				// A test session never merges (storage's CreateTestSession), and
				// a group that holds one would be refused whole: it ends the
				// group, so its ordinary neighbours still merge.
				if len(currentGroup) >= 2 {
					groups = append(groups, currentGroup)
				}
				currentGroup = nil
				prevEnded = nil
				continue
			}
			if len(currentGroup) == 0 {
				currentGroup = []string{sess.ID}
				prevEnded = sess.EndedAt
				continue
			}
			if prevEnded != nil && sess.StartedAt.Sub(*prevEnded) < gap {
				currentGroup = append(currentGroup, sess.ID)
			} else {
				if len(currentGroup) >= 2 {
					groups = append(groups, currentGroup)
				}
				currentGroup = []string{sess.ID}
			}
			prevEnded = sess.EndedAt
		}
		if len(currentGroup) >= 2 {
			groups = append(groups, currentGroup)
		}

		var mergedIDs []string
		for _, group := range groups {
			var earliest, latest time.Time
			for _, id := range group {
				sess, err := store.GetSession(id)
				if err != nil {
					continue
				}
				if earliest.IsZero() || sess.StartedAt.Before(earliest) {
					earliest = sess.StartedAt
				}
				if sess.EndedAt != nil && (latest.IsZero() || sess.EndedAt.After(latest)) {
					latest = *sess.EndedAt
				}
			}
			newID, err := nextMergedSessionID(store, earliest)
			if err != nil {
				slog.Error("choose auto-merge session id", "group", group, "error", err)
				continue
			}
			if err := store.MergeSessions(newID, group, earliest, latest, refinementOwed(controls)...); err != nil {
				slog.Error("auto-merge failed", "group", group, "error", err)
				continue
			}
			mergedIDs = append(mergedIDs, newID)
			if controls.OnSessionsMerged != nil {
				controls.OnSessionsMerged(group)
			}
			if controls.OnSessionMerged != nil {
				go controls.OnSessionMerged(context.Background(), newID)
			}
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"merged_sessions":  mergedIDs,
			"groups_found":     len(groups),
			"sessions_scanned": len(sessions),
		})
	})

	// The sessions whose summary is missing, failed or never ended, each
	// summarized online as the start's backlog does: only once it claims the
	// summary, so a session another backlog claimed is summarized once. A
	// session's own Resummarize stays unconditional.
	mux.HandleFunc("POST /api/sessions/backfill", func(w http.ResponseWriter, r *http.Request) {
		sessionIDs, err := store.GetSessionsForBackfill()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("query sessions: %v", err))
			return
		}

		queued := 0
		if controls.SummarizeBacklog != nil && len(sessionIDs) > 0 {
			queued = len(sessionIDs)
			go controls.SummarizeBacklog(sessionIDs)
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"queued": queued,
			"found":  len(sessionIDs),
		})
	})

	mux.HandleFunc("POST /api/sessions/repair-summaries", func(w http.ResponseWriter, r *http.Request) {
		if controls.RepairSummaries == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "summary repair not configured")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		defer cancel()

		repaired, err := controls.RepairSummaries(ctx)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("repair summaries: %v", err))
			return
		}

		writeJSON(w, http.StatusOK, map[string]int{"repaired": repaired})
	})

	mux.HandleFunc("POST /api/sessions/batch-backfill", func(w http.ResponseWriter, r *http.Request) {
		if controls.BatchBackfill == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "batch backfill not configured")
			return
		}
		batchName, count, err := controls.BatchBackfill(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("batch backfill: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"batch_job": batchName,
			"sessions":  count,
		})
	})

	mux.HandleFunc("GET /api/batches/{name...}", func(w http.ResponseWriter, r *http.Request) {
		batchName := r.PathValue("name")
		if batchName == "" {
			writeJSONError(w, http.StatusBadRequest, "batch name is required")
			return
		}
		if controls.BatchPoll == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "batch polling not configured")
			return
		}
		result, err := controls.BatchPoll(r.Context(), batchName)
		if errors.Is(err, storage.ErrUnknownSummaryBatch) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("batch job %s not found: this unit submitted no summary batch job of that name", batchName))
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("batch poll: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, result)
	})

	mux.HandleFunc("GET /api/sessions/{id}/audio", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}

		sessionData, err := store.GetSession(sessionID)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, "session not found")
			return
		}

		if sessionData.AudioPath == "" {
			writeJSONError(w, http.StatusNotFound, "audio not available")
			return
		}

		cleanPath := filepath.Clean(sessionData.AudioPath)
		if cleanPath == "" || cleanPath == "." || cleanPath == ".." || strings.Contains(cleanPath, "..") {
			writeJSONError(w, http.StatusForbidden, "invalid audio path")
			return
		}
		if filepath.IsAbs(cleanPath) {
			writeJSONError(w, http.StatusForbidden, "invalid audio path")
			return
		}
		// Read where every reader of a recording finds it: as written, else
		// its name in the audio directory.
		recordingPath := recordingname.Resolve(cleanPath, audioDir())

		f, err := os.Open(recordingPath)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, "audio file not found")
			return
		}
		defer func() { _ = f.Close() }()

		info, err := f.Stat()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("stat audio: %v", err))
			return
		}

		w.Header().Set("Accept-Ranges", "bytes")
		// No browser keeps a copy: a segment deletion splices this file, and
		// the spliced recording is served at this same URL (noStoreAPI).
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", contentTypeForAudio(recordingPath))
		http.ServeContent(w, r, filepath.Base(recordingPath), info.ModTime(), f)
	})

	mux.HandleFunc("GET /api/sessions/{id}/context", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}

		// Verify session exists
		if _, err := store.GetSession(sessionID); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, fmt.Sprintf("session not found: %v", err))
			return
		}

		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			writeJSONError(w, http.StatusBadRequest, "q parameter is required")
			return
		}

		windowSeconds := 300.0
		if s := r.URL.Query().Get("seconds"); s != "" {
			parsed, err := strconv.ParseFloat(s, 64)
			if err != nil || parsed <= 0 {
				writeJSONError(w, http.StatusBadRequest, "seconds must be a positive number")
				return
			}
			windowSeconds = parsed
		}

		// Load all segments to find the first text match
		segments, err := store.GetSegments(sessionID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get segments: %v", err))
			return
		}

		qLower := strings.ToLower(q)
		var matchTime float64
		found := false
		for i := range segments {
			if strings.Contains(strings.ToLower(segments[i].Text), qLower) {
				matchTime = segments[i].StartTime
				found = true
				break
			}
		}

		if !found {
			writeJSONError(w, http.StatusUnprocessableEntity, fmt.Sprintf("no match found for query %q", q))
			return
		}

		// Get segments within the time window around the match
		half := windowSeconds / 2
		contextSegments, err := store.GetSegmentsInTimeRange(sessionID, matchTime-half, matchTime+half)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get context segments: %v", err))
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"session_id":     sessionID,
			"query":          q,
			"match_time":     matchTime,
			"segments":       contextSegments,
			"window_seconds": windowSeconds,
		})
	})

	mux.HandleFunc("GET /api/dates", func(w http.ResponseWriter, r *http.Request) {
		dates, err := store.GetDates()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("get dates: %v", err))
			return
		}
		if dates == nil {
			dates = []string{}
		}
		writeJSON(w, http.StatusOK, dates)
	})

	mux.HandleFunc("POST /api/pause", func(w http.ResponseWriter, r *http.Request) {
		var pauseErr error
		if controls.Pause != nil {
			pauseErr = controls.Pause()
		}
		// A Pause error still leaves capture paused, so clients must hear of it.
		if controls.OnStatusChanged != nil {
			controls.OnStatusChanged(true)
		}
		if pauseErr != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("pause capture: %v", pauseErr))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /api/close", func(w http.ResponseWriter, r *http.Request) {
		if controls.Close == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "closing the microphone is not available")
			return
		}
		closeErr := controls.Close()
		// A Close error still leaves the microphone closed, so clients must
		// hear of it.
		if controls.OnStatusChanged != nil {
			controls.OnStatusChanged(true)
		}
		if closeErr != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("close the microphone: %v", closeErr))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /api/resume", func(w http.ResponseWriter, r *http.Request) {
		test, err := testSessionAsked(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if test {
			resumeTestSession(w, r, controls)
			return
		}
		if controls.Resume != nil {
			if err := controls.Resume(); err != nil {
				writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("resume capture: %v", err))
				return
			}
		}
		if controls.OnStatusChanged != nil {
			controls.OnStatusChanged(false)
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /api/session/end", func(w http.ResponseWriter, r *http.Request) {
		if controls.EndSession == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "session management not available")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := controls.EndSession(ctx); err != nil {
			if errors.Is(err, session.ErrNoActiveSession) {
				writeJSONError(w, http.StatusConflict, "no active session")
			} else {
				writeJSONError(w, http.StatusInternalServerError, "internal error")
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		paused := false
		if controls.IsPaused != nil {
			paused = controls.IsPaused()
		}
		capturing := false
		if controls.IsCapturing != nil {
			capturing = controls.IsCapturing()
		}
		var warnings []string
		if controls.Warnings != nil {
			warnings = controls.Warnings()
		}
		captureState := ""
		if controls.CaptureState != nil {
			captureState = controls.CaptureState()
		}
		listenerReady := controls.ListenerReady != nil && controls.ListenerReady()
		switch captureState {
		case storage.ComponentStatusStalled:
			// Clip first: the hook may hand out a slice it keeps.
			warnings = append(slices.Clip(warnings), "Microphone capture has not resumed: the paused session is still being saved")
		case "no_audio":
			warnings = append(slices.Clip(warnings), "The microphone delivers no audio to the recording; the unit is not recording and its light is off")
		}
		var kept KeptRawRecordings
		if controls.KeptRawRecordings != nil {
			kept = controls.KeptRawRecordings()
		}
		if kept.Count > 0 && kept.Bytes > kept.WarnBytes {
			warnings = append(slices.Clip(warnings), keptRawWarning(kept))
		}
		var gcHold any
		if controls.GCHold != nil {
			if hold := controls.GCHold(); hold != nil {
				warnings = append(slices.Clip(warnings), gcHoldWarning(hold))
				gcHold = map[string]any{
					"reason":           hold.Reason,
					"since":            hold.Since.UTC().Format(time.RFC3339),
					"disk_used_bytes":  hold.DiskUsedBytes,
					"disk_total_bytes": hold.DiskTotalBytes,
				}
			}
		}
		unverified := 0
		if controls.UnverifiedSessions != nil {
			unverified = controls.UnverifiedSessions()
		}
		if unverified > 0 {
			warnings = append(slices.Clip(warnings), unverifiedWarning(unverified))
		}
		unitOnly := 0
		if controls.UnitOnlySessions != nil {
			unitOnly = controls.UnitOnlySessions()
		}
		if unitOnly > 0 {
			warnings = append(slices.Clip(warnings), unitOnlyWarning(unitOnly))
		}
		if warnings == nil {
			warnings = []string{}
		}
		notices := []string{}
		if cfgStore != nil {
			cfg := cfgStore.Get()
			if notice := envoyOffNotice(&cfg); notice != "" {
				notices = append(notices, notice)
			}
		}
		var activeSessionID string
		var activeSessionStartedAt string
		if controls.ActiveSession != nil {
			id, startedAt := controls.ActiveSession()
			activeSessionID = id
			if id != "" {
				activeSessionStartedAt = startedAt.UTC().Format(time.RFC3339Nano)
			}
		}
		keptByHand := append([]string{}, kept.ByHand...)
		status := map[string]any{
			"paused":                    paused,
			"capturing":                 capturing,
			"capture_state":             captureState,
			"listener_ready":            listenerReady,
			"warnings":                  warnings,
			"notices":                   notices,
			"kept_raw_recordings":       kept.Count,
			"kept_raw_bytes":            kept.Bytes,
			"kept_raw_by_hand":          keptByHand,
			"gc_hold":                   gcHold,
			"unverified_sessions":       unverified,
			"unit_only_sessions":        unitOnly,
			"active_session_id":         activeSessionID,
			"active_session_started_at": activeSessionStartedAt,
		}
		// The call's state, link and both sides' link versions: the Pi's
		// update waits while a call runs, and holds a release the call
		// pool's bridge shares no link version with.
		if controls.CallStatus != nil {
			status["call"] = controls.CallStatus()
		}
		// The meeting voice's counts: a mid-answer gap can record words as
		// heard before they played (README, Meeting voice).
		if controls.MidAnswerGaps != nil {
			status["voice"] = map[string]any{"mid_answer_gaps": controls.MidAnswerGaps()}
		}
		writeJSON(w, http.StatusOK, status)
	})

	mux.HandleFunc("GET /api/presets", func(w http.ResponseWriter, r *http.Request) {
		if controls.Presets == nil {
			writeJSON(w, http.StatusOK, map[string]any{})
			return
		}
		presets := controls.Presets()
		result := make(map[string]string, len(presets))
		for name, p := range presets {
			result[name] = p.Description
		}
		writeJSON(w, http.StatusOK, result)
	})

	mux.HandleFunc("POST /api/sessions/{id}/resummarize", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}

		var body struct {
			Preset string `json:"preset"`
		}
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
		}

		if controls.Resummarize == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "summarization not configured")
			return
		}

		if !startSummary(w, r, controls, sessionID, body.Preset) {
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	mux.HandleFunc("POST /api/sessions/{id}/retry-summary", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}

		if controls.Resummarize == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "summarization not configured")
			return
		}

		if !startSummary(w, r, controls, sessionID, "") {
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"triggered": true})
	})

	mux.HandleFunc("POST /api/sessions/{id}/retry-sync", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}

		if controls.RetrySync == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "sync not configured")
			return
		}

		// RetrySync starts the sync in the background and says at once if
		// none can start.
		if err := controls.RetrySync(r.Context(), sessionID); err != nil {
			status := http.StatusConflict
			switch {
			case errors.Is(err, ErrSyncNotConfigured), errors.Is(err, ErrDriveUnavailable):
				status = http.StatusServiceUnavailable
			case errors.Is(err, sql.ErrNoRows), errors.Is(err, os.ErrNotExist):
				status = http.StatusNotFound
			}
			writeJSONError(w, status, err.Error())
			return
		}

		writeJSON(w, http.StatusOK, map[string]bool{"triggered": true})
	})

	mux.HandleFunc("POST /api/sessions/{id}/retry-refinement", func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if !storage.ValidSessionID(sessionID) {
			writeJSONError(w, http.StatusForbidden, "invalid session id")
			return
		}

		if controls.StartRetryRefinement == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "refinement not configured")
			return
		}

		if controls.RefinementRecordingAvailable != nil {
			if err := controls.RefinementRecordingAvailable(r.Context(), sessionID); err != nil {
				writeJSONError(w, http.StatusConflict, err.Error())
				return
			}
		}
		// The start runs now (decision D2), so a press the store refuses is
		// told at once; the restore and the refinement run in the background.
		retry, err := controls.StartRetryRefinement(r.Context(), sessionID)
		if err != nil {
			status, text := http.StatusInternalServerError, err.Error()
			switch {
			case errors.Is(err, storage.ErrRefinementRunning):
				status, text = http.StatusConflict, fmt.Sprintf("Session %s's refinement is running. Retry refinement is offered again when it ends.", sessionID)
			case errors.Is(err, storage.ErrSplicePending):
				status, text = http.StatusConflict, fmt.Sprintf("Session %s's recording is still being cut for a deletion, and still holds the deleted words. The deletion refines the session when the cut is done.", sessionID)
			case errors.Is(err, stopping.ErrStopped):
				status = http.StatusServiceUnavailable
			case errors.Is(err, sql.ErrNoRows):
				status = http.StatusNotFound
			}
			writeJSONError(w, status, text)
			return
		}
		if controls.GoStoreWork != nil {
			controls.GoStoreWork(retry)
		} else {
			go retry(context.Background())
		}

		writeJSON(w, http.StatusAccepted, map[string]bool{"triggered": true})
	})

	// Config endpoints — only registered if cfgStore is provided.
	if cfgStore != nil {
		mux.HandleFunc("GET /api/config", handleGetConfig(cfgStore))
		mux.HandleFunc("PATCH /api/config", handlePatchConfig(cfgStore))
		mux.HandleFunc("GET /api/providers", handleGetProviders(cfgStore, controls))
		if controls.TestPreset != nil {
			mux.HandleFunc("POST /api/config/presets/{name}/test", handleTestPreset(cfgStore, controls.TestPreset))
		}
		if controls.GeneratePreset != nil {
			mux.HandleFunc("POST /api/config/presets/generate", handleGeneratePreset(controls.GeneratePreset))
		}
		if controls.RefinePreset != nil {
			mux.HandleFunc("POST /api/config/presets/refine", handleRefinePreset(cfgStore, controls.RefinePreset))
		}
	}

	// TTS speak endpoints — always registered; return 501/503 when not configured.
	{
		mux.HandleFunc("POST /api/tts/speak", func(w http.ResponseWriter, r *http.Request) {
			// Pre-flight: check if TTS is wired at all.
			if controls.TTSSpeak == nil {
				writeJSONError(w, http.StatusNotImplemented, "TTS not configured")
				return
			}
			// Pre-flight: check speaker availability.
			if controls.TTSHasSpeaker != nil && !controls.TTSHasSpeaker() {
				writeJSONError(w, http.StatusServiceUnavailable, "speaker not available")
				return
			}
			// Pre-flight: check TTS provider availability.
			if controls.TTSHasProvider != nil && !controls.TTSHasProvider() {
				writeJSONError(w, http.StatusNotImplemented, "no TTS provider configured")
				return
			}

			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			var body struct {
				Text  string `json:"text"`
				Voice string `json:"voice,omitempty"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid request body")
				return
			}
			if body.Text == "" {
				writeJSONError(w, http.StatusBadRequest, "text is required")
				return
			}

			id, err := controls.TTSSpeak(body.Text, body.Voice)
			if err != nil {
				switch {
				case errors.Is(err, tts.ErrQueueFull):
					writeJSONError(w, http.StatusTooManyRequests, "TTS queue is full")
				case errors.Is(err, tts.ErrRateLimited):
					writeJSONError(w, http.StatusTooManyRequests, "rate limit exceeded")
				default:
					writeJSONError(w, http.StatusInternalServerError, err.Error())
				}
				return
			}

			var speechStatus map[string]any
			if controls.TTSWaitForSynthesis != nil {
				var waitErr error
				speechStatus, waitErr = controls.TTSWaitForSynthesis(r.Context(), id)
				if waitErr != nil {
					writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("TTS synthesis failed: %v", waitErr))
					return
				}
			} else if controls.TTSStatus != nil {
				speechStatus, _ = controls.TTSStatus(id)
			}
			if state, _ := speechStatus["status"].(string); state == tts.StatusFailed {
				// The status names the step that failed ("synthesis failed: …"). A
				// speech that was synthesized and then did not play is the
				// speaker's failure, as when there is none, not the provider's.
				message, _ := speechStatus["error"].(string)
				code := http.StatusBadGateway
				if strings.HasPrefix(message, tts.PlaybackFailed) {
					code = http.StatusServiceUnavailable
				}
				writeJSONError(w, code, "TTS "+message)
				return
			}
			if model, ok := speechStatus["model"].(string); ok && model != "" {
				w.Header().Set("X-Ghost-Wispr-TTS-Model", model)
			}
			if voice, ok := speechStatus["voice"].(string); ok && voice != "" {
				w.Header().Set("X-Ghost-Wispr-TTS-Voice", voice)
			}

			writeJSON(w, http.StatusAccepted, map[string]string{"id": id, "status": "synthesized"})
		})

		mux.HandleFunc("GET /api/tts/status/{id}", func(w http.ResponseWriter, r *http.Request) {
			requestID := r.PathValue("id")
			if requestID == "" {
				writeJSONError(w, http.StatusBadRequest, "id is required")
				return
			}

			if controls.TTSStatus == nil {
				writeJSONError(w, http.StatusNotImplemented, "TTS status not available")
				return
			}

			status, ok := controls.TTSStatus(requestID)
			if !ok {
				writeJSONError(w, http.StatusNotFound, "unknown request id")
				return
			}

			writeJSON(w, http.StatusOK, status)
		})
	}
}

func cosineSimilarity(a, b []float32) float32 {
	if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
		return 0
	}

	var dot, normA, normB float64
	for i := range a {
		av := float64(a[i])
		bv := float64(b[i])
		dot += av * bv
		normA += av * av
		normB += bv * bv
	}
	if normA == 0 || normB == 0 {
		return 0
	}

	return float32(dot / (math.Sqrt(normA) * math.Sqrt(normB)))
}

// refinementOwed is what a write that leaves a session's refinement pending
// records about it: with a recording, on a unit that refines one
// (ControlHooks.RefinesRecordings), the refinement is owed to the next
// start, and the write marks it in its own statement
// (storage.OwesRefinement), so a process exit or a stop before the app
// claims it leaves it the next start's automatic retry. An app that refines
// no recording, or says nothing, owes none: the refinement stays pending
// with no retry, as every refinement does on such a unit.
func refinementOwed(controls *ControlHooks) []storage.EndOption {
	return storage.RefinementOwed(controls.RefinesRecordings != nil && controls.RefinesRecordings())
}

func nextMergedSessionID(store SessionStore, earliest time.Time) (string, error) {
	base := earliest.UTC().Format("20060102150405") + "-merged"
	for suffix := 1; ; suffix++ {
		id := base
		if suffix > 1 {
			id = fmt.Sprintf("%s-%d", base, suffix)
		}
		if _, err := store.GetSession(id); err == nil {
			continue
		} else if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
			return id, nil
		} else {
			return "", fmt.Errorf("check merged session id %s: %w", id, err)
		}
	}
}

func contentTypeForAudio(path string) string {
	ext := filepath.Ext(path)
	switch ext {
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	default:
		return "application/octet-stream"
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// configResponse is the shape returned by GET /api/config. It holds no
// secret: a provider's key stays in the environment or the .env file.
type configResponse struct {
	SilenceTimeout     string                      `json:"silence_timeout"`
	MinSessionSegments int                         `json:"min_session_segments"`
	Summarization      configSummarizationResponse `json:"summarization"`
	Transcription      configTranscriptionResponse `json:"transcription"`
	GDrive             configGDriveResponse        `json:"gdrive"`
	GC                 configGCResponse            `json:"gc"`
	TTS                configTTSResponse           `json:"tts"`
	// Models is the provider/model of each role, and the tts voice and
	// voice C's provider, as the running process resolved its configuration
	// (environment overrides included). Read-only.
	Models map[string]string `json:"models"`
	// Providers are the model providers the config names, each with its
	// endpoint, wire API and sign-in. Read-only.
	Providers map[string]config.Provider `json:"providers"`
	// RecordingRules are the rules the page shows under Recording rules, each
	// as written in recording_rules; empty when there are none. Read-only.
	RecordingRules []string            `json:"recording_rules"`
	Voice          configVoiceResponse `json:"voice"`
	// LocalSettings is the store's report of the local settings file,
	// ghost-wispr.local.yaml: the settings the running config took from it
	// (only the keys the config reads, and each provider's auth left out),
	// {"applied": false, "error": ...} for a file the start did not apply, or
	// null for none. Read-only.
	LocalSettings any `json:"local_settings"`
	// Revision is the state of the config this answer holds. Read-only: a
	// page that sends two saves keeps the answer with the later revision,
	// whichever order the answers land in.
	Revision config.Revision `json:"revision"`
}

// localSettingsResponse is local_settings of GET /api/config for local, the
// store's report: the applied settings, the form of a file not applied, or
// nil, which JSON writes as null.
func localSettingsResponse(local config.AppliedLocalSettings) any {
	switch {
	case local.Err != nil:
		return map[string]any{"applied": false, "error": local.Err.Error()}
	case local.Settings != nil:
		return local.Settings
	default:
		return nil
	}
}

type configSummarizationResponse struct {
	Model   string                   `json:"model"`
	Presets map[string]config.Preset `json:"presets"`
}

type configTranscriptionResponse struct {
	Endpointing    string `json:"endpointing"`
	UtteranceEndMs string `json:"utterance_end_ms"`
}

type configGDriveResponse struct {
	FolderID       string `json:"folder_id"`
	HasCredentials bool   `json:"has_credentials"`
	SyncEnabled    bool   `json:"sync_enabled"`
}

type configGCResponse struct {
	Enabled        bool `json:"enabled"`
	MaxAgeDays     int  `json:"max_age_days"`
	MaxAudioSizeMB int  `json:"max_audio_size_mb"`
}

// configTTSResponse is the text-to-speech role: the provider/model that POST
// /api/tts/speak speaks with, and its voice.
type configTTSResponse struct {
	Model string `json:"model"`
	Voice string `json:"voice"`
}

// configVoiceResponse is the meeting voice as the settings page changes it:
// whether it is on, and which voice answers.
type configVoiceResponse struct {
	Enabled bool   `json:"enabled"`
	Engine  string `json:"engine"`
}

func handleGetConfig(cfgStore *config.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg, revision, local := cfgStore.GetWithLocalSettings()
		resp := configResponse{
			SilenceTimeout:     cfg.SilenceTimeout,
			MinSessionSegments: cfg.MinSessionSegments,
			Summarization: configSummarizationResponse{
				Model:   cfg.Summarization.Model,
				Presets: cfg.Summarization.Presets,
			},
			Transcription: configTranscriptionResponse{
				Endpointing:    cfg.Transcription.Endpointing,
				UtteranceEndMs: cfg.Transcription.UtteranceEndMs,
			},
			GDrive: configGDriveResponse{
				FolderID:       cfg.GDriveFolderID,
				HasCredentials: cfg.GoogleCredentialsFile != "" && fileExists(cfg.GoogleCredentialsFile),
				SyncEnabled:    cfg.GDriveSyncEnabled,
			},
			GC: configGCResponse{
				Enabled:        cfg.GCEnabled,
				MaxAgeDays:     cfg.GCMaxAgeDays,
				MaxAudioSizeMB: cfg.GCMaxAudioSizeMB,
			},
			TTS: configTTSResponse{Model: cfg.TTS.Model, Voice: cfg.TTS.Voice},
			Models: map[string]string{
				"live_transcription":  cfg.Transcription.Model,
				"batch_transcription": cfg.BatchTranscription.Model,
				"summarization":       cfg.Summarization.Model,
				"embedding":           cfg.Embedding.Model,
				"tts":                 cfg.TTS.Model,
				"tts_voice":           cfg.TTS.Voice,
				"gptlive":             cfg.Voice.GPTLive.Model,
				"dgagent_provider":    cfg.Voice.DGAgent.Provider,
			},
			Providers:      cfg.Providers,
			RecordingRules: cfg.RecordingRules,
			Voice: configVoiceResponse{
				Enabled: cfg.Voice.Enabled,
				Engine:  cfg.Voice.Engine,
			},
			LocalSettings: localSettingsResponse(local),
			Revision:      revision,
		}
		if resp.Summarization.Presets == nil {
			resp.Summarization.Presets = map[string]config.Preset{}
		}
		if resp.RecordingRules == nil {
			resp.RecordingRules = []string{}
		}
		if resp.Providers == nil {
			resp.Providers = map[string]config.Provider{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// configPatch represents the JSON merge-patch body for PATCH /api/config.
type configPatch struct {
	SilenceTimeout     *string             `json:"silence_timeout,omitempty"`
	MinSessionSegments *int                `json:"min_session_segments,omitempty"`
	Summarization      *summarizationPatch `json:"summarization,omitempty"`
	Transcription      *transcriptionPatch `json:"transcription,omitempty"`
	// ProviderKeys sets the key of each named api_key provider.
	ProviderKeys map[string]string `json:"provider_keys,omitempty"`
	TTS          *ttsPatch         `json:"tts,omitempty"`
	GDrive       *gdrivePatch      `json:"gdrive,omitempty"`
	GC           *gcPatch          `json:"gc,omitempty"`
	Voice        *voicePatch       `json:"voice,omitempty"`
}

type summarizationPatch struct {
	Model   *string                 `json:"model,omitempty"`
	Presets map[string]*presetPatch `json:"presets,omitempty"` // null value = delete
}

// presetPatch is one preset's fields in a PATCH. A field it leaves out keeps
// the preset's value. The model or description it names replaces the
// preset's, "" included: an empty model takes the override off, so the preset
// uses summarization.model. "" for the system prompt or user template keeps
// the preset's.
type presetPatch struct {
	Description  *string `json:"description,omitempty"`
	SystemPrompt *string `json:"system_prompt,omitempty"`
	UserTemplate *string `json:"user_template,omitempty"`
	Model        *string `json:"model,omitempty"`
}

// creates reports whether the patch names all four of a preset's fields,
// with a user template, as the settings page's new preset does. A patch to a
// preset the config does not hold creates it only then: the page sends only
// a preset's changed fields, so anything less is an update to a preset
// deleted elsewhere. The template carries the transcript; the system prompt
// may be empty (the built-in default's is, and the summarizer has its own).
func (p *presetPatch) creates() bool {
	return p.Description != nil && p.SystemPrompt != nil && p.Model != nil &&
		p.UserTemplate != nil && *p.UserTemplate != ""
}

type transcriptionPatch struct {
	Endpointing    *string `json:"endpointing,omitempty"`
	UtteranceEndMs *string `json:"utterance_end_ms,omitempty"`
}

type ttsPatch struct {
	Model *string `json:"model,omitempty"`
	Voice *string `json:"voice,omitempty"`
}

type gdrivePatch struct {
	FolderID          *string `json:"folder_id,omitempty"`
	CredentialsBase64 *string `json:"credentials_base64,omitempty"`
	SyncEnabled       *bool   `json:"sync_enabled,omitempty"`
}

type gcPatch struct {
	Enabled        *bool `json:"enabled,omitempty"`
	MaxAgeDays     *int  `json:"max_age_days,omitempty"`
	MaxAudioSizeMB *int  `json:"max_audio_size_mb,omitempty"`
}

type voicePatch struct {
	Enabled *bool   `json:"enabled,omitempty"`
	Engine  *string `json:"engine,omitempty"`
}

func handlePatchConfig(cfgStore *config.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
			return
		}
		var patch configPatch
		// A field the settings do not have is refused rather than ignored,
		// so a page or script that sends one is told nothing was saved.
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&patch); err != nil {
			// A removed setting is refused as any unknown field is, but
			// named, with what replaced it: the start's warning for it,
			// which the journal gets too.
			if removed := removedSettingWarnings(body); len(removed) > 0 {
				for _, warning := range removed {
					slog.Warn(warning)
				}
				writeJSONError(w, http.StatusBadRequest, "invalid request body: "+strings.Join(removed, " "))
				return
			}
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
			return
		}
		// One object and nothing after it: a second object would otherwise
		// go unread while the first one is saved.
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, "invalid request body: input after the JSON object")
			return
		}

		// A patch it refuses changes nothing: not the config, not its file.
		if err := cfgStore.TryUpdate(func(c *config.Config) error {
			if err := checkPresetsHeld(c, &patch); err != nil {
				return err
			}
			return applyConfigPatch(c, &patch)
		}); err != nil {
			status := http.StatusBadRequest
			var notHeld presetNotHeldError
			if errors.As(err, &notHeld) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, err.Error())
			return
		}

		// Return updated config.
		handleGetConfig(cfgStore)(w, r)
	}
}

// removedSettingWarnings is the start's warning for each removed setting the
// first JSON value of a PATCH /api/config body sets
// (config.RemovedSettingWarnings).
func removedSettingWarnings(body []byte) []string {
	var values map[string]any
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&values); err != nil {
		return nil
	}
	return config.RemovedSettingWarnings(values)
}

func applyConfigPatch(c *config.Config, p *configPatch) error {
	if p.SilenceTimeout != nil {
		c.SilenceTimeout = *p.SilenceTimeout
	}
	if p.MinSessionSegments != nil {
		if *p.MinSessionSegments < 0 {
			return fmt.Errorf("min_session_segments must be non-negative")
		}
		c.MinSessionSegments = *p.MinSessionSegments
	}

	if p.Summarization != nil {
		if p.Summarization.Model != nil {
			c.Summarization.Model = *p.Summarization.Model
		}
		if p.Summarization.Presets != nil {
			if c.Summarization.Presets == nil {
				c.Summarization.Presets = make(map[string]config.Preset)
			}
			for name, preset := range p.Summarization.Presets {
				if preset == nil {
					// null = delete per RFC 7386
					delete(c.Summarization.Presets, name)
				} else {
					existing := c.Summarization.Presets[name]
					if preset.Description != nil {
						existing.Description = *preset.Description
					}
					if preset.SystemPrompt != nil && *preset.SystemPrompt != "" {
						existing.SystemPrompt = *preset.SystemPrompt
					}
					if preset.UserTemplate != nil && *preset.UserTemplate != "" {
						existing.UserTemplate = *preset.UserTemplate
					}
					if preset.Model != nil {
						existing.Model = *preset.Model
					}
					c.Summarization.Presets[name] = existing
				}
			}
		}
	}

	if p.Transcription != nil {
		if p.Transcription.Endpointing != nil {
			c.Transcription.Endpointing = *p.Transcription.Endpointing
		}
		if p.Transcription.UtteranceEndMs != nil {
			c.Transcription.UtteranceEndMs = *p.Transcription.UtteranceEndMs
		}
	}

	// Only a provider that signs in with a key takes one; the others sign
	// in by a Google or OpenAI workload identity and hold none.
	for _, name := range slices.Sorted(maps.Keys(p.ProviderKeys)) {
		if err := c.SetAPIKey(name, p.ProviderKeys[name]); err != nil {
			return fmt.Errorf("provider_keys: %w", err)
		}
	}

	if p.TTS != nil {
		// A voice belongs to its model (Aura's voice is its model): a new
		// model speaks in its own default voice unless the patch names one.
		if p.TTS.Model != nil && *p.TTS.Model != c.TTS.Model {
			c.TTS.Model, c.TTS.Voice = *p.TTS.Model, ""
		}
		if p.TTS.Voice != nil {
			c.TTS.Voice = *p.TTS.Voice
		}
	}

	if p.GDrive != nil {
		if p.GDrive.FolderID != nil {
			c.GDriveFolderID = *p.GDrive.FolderID
		}
		if p.GDrive.SyncEnabled != nil {
			c.GDriveSyncEnabled = *p.GDrive.SyncEnabled
		}
		// credentials_base64 handling deferred to GDrive integration task
	}

	if p.GC != nil {
		if p.GC.Enabled != nil {
			c.GCEnabled = *p.GC.Enabled
		}
		// 0 is each limit's "no limit".
		if p.GC.MaxAgeDays != nil {
			if *p.GC.MaxAgeDays < 0 {
				return fmt.Errorf("gc.max_age_days must be 0 (no age limit) or positive")
			}
			c.GCMaxAgeDays = *p.GC.MaxAgeDays
		}
		if p.GC.MaxAudioSizeMB != nil {
			if *p.GC.MaxAudioSizeMB < 0 {
				return fmt.Errorf("gc.max_audio_size_mb must be 0 (no audio budget) or positive")
			}
			c.GCMaxAudioSizeMB = *p.GC.MaxAudioSizeMB
		}
	}

	if p.Voice != nil {
		if p.Voice.Enabled != nil {
			c.Voice.Enabled = *p.Voice.Enabled
		}
		if p.Voice.Engine != nil {
			// Voice A (tts) is gone: a page or script that still saves it
			// gets GPT-Live, with the load's warning in the journal.
			engine, removed := config.NormalizeVoiceEngine(*p.Voice.Engine)
			switch engine {
			case config.VoiceEngineGPTLive, config.VoiceEngineDGAgent:
				if removed != "" {
					slog.Warn(removed)
				}
				c.Voice.Engine = engine
			default:
				return fmt.Errorf("invalid voice.engine %q: supported engines are gptlive, dgagent", *p.Voice.Engine)
			}
		}
	}
	return nil
}

// presetNotHeldError is a patch to a preset the config does not hold that does
// not create it: an update to a preset deleted elsewhere, or an incomplete new
// preset.
type presetNotHeldError struct{ name string }

func (e presetNotHeldError) Error() string {
	return fmt.Sprintf("summarization preset %q does not exist; a new preset names its description, system_prompt, user_template and model, with a user_template", e.name)
}

// checkPresetsHeld refuses a patch that changes a preset c does not hold
// without creating it (presetPatch.creates).
func checkPresetsHeld(c *config.Config, p *configPatch) error {
	if p.Summarization == nil {
		return nil
	}
	for name, preset := range p.Summarization.Presets {
		if _, held := c.Summarization.Presets[name]; preset == nil || held || preset.creates() {
			continue
		}
		return presetNotHeldError{name: name}
	}
	return nil
}

// providerStatusMaxAge is how long GET /api/providers keeps a provider's
// check: a check signs in, which can mint or exchange a token and ask the
// provider, so a page that opens often does not do it each time.
const providerStatusMaxAge = 5 * time.Minute

// providerStatusResponse is one provider of GET /api/providers: its sign-in
// and last check, and the roles in use that call it, by their config keys.
type providerStatusResponse struct {
	providers.Status
	Roles []string `json:"roles"`
}

// providersResponse is the answer of GET /api/providers.
type providersResponse struct {
	Providers []providerStatusResponse `json:"providers"`
}

// handleGetProviders is GET /api/providers: each configured provider, how it
// signs in and whether that worked, checked within providerStatusMaxAge, or
// now with refresh=1.
func handleGetProviders(cfgStore *config.Store, controls *ControlHooks) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if controls.ProviderStatuses == nil {
			writeJSONError(w, http.StatusNotImplemented, "provider checks are not configured")
			return
		}
		maxAge := providerStatusMaxAge
		if r.URL.Query().Get("refresh") == "1" {
			maxAge = 0
		}
		// The checks outlive the page that asked: one the page cut short
		// would be kept for maxAge as a failure. The app's stop still cuts
		// them off (stopping.ErrStopped), as it does each request's work: it
		// waits for this request.
		ctx, cancel := context.WithCancelCause(context.WithoutCancel(r.Context()))
		defer cancel(nil)
		defer context.AfterFunc(r.Context(), func() {
			if stopping.CutOff(r.Context()) {
				cancel(stopping.ErrStopped)
			}
		})()
		statuses := controls.ProviderStatuses(ctx, maxAge)
		cfg := cfgStore.Get()
		roles := cfg.ProviderRoles()
		out := make([]providerStatusResponse, len(statuses))
		for i := range statuses {
			out[i].Status = statuses[i]
			out[i].Roles = roles[statuses[i].Name]
			if out[i].Roles == nil {
				out[i].Roles = []string{}
			}
		}
		writeJSON(w, http.StatusOK, providersResponse{Providers: out})
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func handleTestPreset(cfgStore *config.Store, testFn func(ctx context.Context, presetName, sessionID string) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		presetName := r.PathValue("name")
		if presetName == "" {
			writeJSONError(w, http.StatusBadRequest, "preset name is required")
			return
		}

		// Verify preset exists.
		cfg := cfgStore.Get()
		if _, ok := cfg.Summarization.Presets[presetName]; !ok {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("preset %q not found", presetName))
			return
		}

		var body struct {
			SessionID string `json:"session_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if body.SessionID == "" {
			writeJSONError(w, http.StatusBadRequest, "session_id is required")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()

		summary, err := testFn(ctx, presetName, body.SessionID)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]string{"summary": "", "error": err.Error()})
			return
		}

		writeJSON(w, http.StatusOK, map[string]string{"summary": summary, "error": ""})
	}
}

func handleGeneratePreset(generateFn func(ctx context.Context, description string) (config.Preset, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var body struct {
			Description string `json:"description"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if body.Description == "" {
			writeJSONError(w, http.StatusBadRequest, "description is required")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()

		preset, err := generateFn(ctx, body.Description)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}

		writeJSON(w, http.StatusOK, preset)
	}
}

func handleRefinePreset(cfgStore *config.Store, refineFn func(ctx context.Context, current config.Preset, feedback string) (config.Preset, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var body struct {
			Name     string `json:"name"`
			Feedback string `json:"feedback"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if body.Name == "" {
			writeJSONError(w, http.StatusBadRequest, "name is required")
			return
		}
		if body.Feedback == "" {
			writeJSONError(w, http.StatusBadRequest, "feedback is required")
			return
		}

		// One read of the preset: the same value goes to the model and comes
		// back as from.
		cfg := cfgStore.Get()
		current, ok := cfg.Summarization.Presets[body.Name]
		if !ok {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("preset %q not found", body.Name))
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()

		refined, err := refineFn(ctx, current, body.Feedback)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}

		writeJSON(w, http.StatusOK, refineResponse{Preset: refined, From: current})
	}
}

// refineResponse is a refined preset, and the preset the refinement started
// from, as the unit held it. A field the refinement returns as it is in From
// is one it did not change: the settings page makes no edit of it, though its
// own config may be older than From.
type refineResponse struct {
	config.Preset
	From config.Preset `json:"from"`
}

func registerRestoreRoutes(mux routeMux, controls *ControlHooks) {
	mux.HandleFunc("POST /api/restore/gdrive", func(w http.ResponseWriter, r *http.Request) {
		if controls.RestoreFromGDrive == nil {
			writeJSONError(w, http.StatusServiceUnavailable, "Google Drive sync is not configured")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
		defer cancel()

		result, err := controls.RestoreFromGDrive(ctx)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("restore: %v", err))
			return
		}

		writeJSON(w, http.StatusOK, result)
	})
}

// testSessionAsked reports whether POST /api/resume asks for a test span
// (test_session=true), and refuses any other value of test_session.
func testSessionAsked(r *http.Request) (bool, error) {
	values, named := r.URL.Query()["test_session"]
	switch {
	case !named:
		return false, nil
	case len(values) == 1 && values[0] == "true":
		return true, nil
	default:
		return false, errors.New("test_session takes one value, true")
	}
}

// resumeTestSession is POST /api/resume?test_session=true: a resume whose
// capture span is a test span (ControlHooks.ResumeTestSession), whose
// sessions' words never leave the unit. Only a process on the unit may ask
// for one: a request on the loopback with no X-Forwarded-For, the Pi's own
// source (sourceOf), which the connection's address decides and a header can
// only take away. Any other caller is refused 403, whatever the
// authorization table admits, so no one off the unit can make a meeting's
// sessions skip their summary and upload.
func resumeTestSession(w http.ResponseWriter, r *http.Request, controls *ControlHooks) {
	if !sourceOf(r).pi {
		writeJSONError(w, http.StatusForbidden, "a test session starts only from a process on the unit")
		return
	}
	if controls.ResumeTestSession == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "test sessions are not available")
		return
	}
	if err := controls.ResumeTestSession(); err != nil {
		if errors.Is(err, session.ErrCaptureNotPaused) {
			writeJSONError(w, http.StatusConflict, "capture is not paused: a test span starts only from a paused unit")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("resume capture as a test span: %v", err))
		return
	}
	if controls.OnStatusChanged != nil {
		controls.OnStatusChanged(false)
	}
	w.WriteHeader(http.StatusNoContent)
}

// startSummary starts session sessionID's summary with preset through
// controls.Resummarize before the route answers (decision D5): a start that
// failed is answered with its error, and nothing is written or summarized;
// 503 when summaries are off or the app is stopping, 404 when the session is
// merged or gone (sql.ErrNoRows), and 500 for any other error. A summary
// that started is made after the answer, as work the app's stop waits for
// (GoStoreWork), and startSummary reports true.
func startSummary(w http.ResponseWriter, r *http.Request, controls *ControlHooks, sessionID, preset string) bool {
	summarize, err := controls.Resummarize(r.Context(), sessionID, preset)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, ErrSummariesOff), errors.Is(err, stopping.ErrStopped):
			status = http.StatusServiceUnavailable
		case errors.Is(err, sql.ErrNoRows):
			status = http.StatusNotFound
		}
		writeJSONError(w, status, err.Error())
		return false
	}
	if controls.GoStoreWork != nil {
		controls.GoStoreWork(summarize)
	} else {
		go summarize(context.Background())
	}
	return true
}
