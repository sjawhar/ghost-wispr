package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/embedding"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/providers"
)

var (
	ErrDeepgramNotConfigured = errors.New("deepgram not configured")

	// ErrSummariesOff is what Resummarize returns when no summarization model
	// is configured: no summary starts.
	ErrSummariesOff = errors.New("summarization not configured")
	// ErrSyncNotConfigured is what RetrySync returns when Google Drive sync is off.
	ErrSyncNotConfigured = errors.New("google drive sync is not configured")
	// ErrDriveUnavailable is what RetrySync wraps when Google Drive did not
	// answer a question the retry needs answered first: the retry may work once
	// Drive answers.
	ErrDriveUnavailable = errors.New("google drive did not answer")
	// ErrSegmentRawAudioKept means a recoverable raw recording still holds the audio.
	ErrSegmentRawAudioKept = errors.New("a kept raw recording prevents segment deletion")
	// ErrSegmentRefinementFailed refuses a segment deletion in a session whose
	// refinement failed; a retried refinement makes it deletable.
	ErrSegmentRefinementFailed = errors.New("this conversation's refinement failed; retry refinement before deleting")
	// ErrSegmentRecordingRestoring refuses a segment deletion in a session with
	// no recording on this unit while its recording is restored from Drive and
	// refined.
	ErrSegmentRecordingRestoring = errors.New("no recording is on this unit; restoring it from Drive before deletion")
)

// SegmentRecordingUnavailableError refuses a segment deletion in a session
// whose recording is neither on this unit nor restorable from Drive; Reason
// says why, and is the answer's text.
type SegmentRecordingUnavailableError struct{ Reason error }

func (e *SegmentRecordingUnavailableError) Error() string { return e.Reason.Error() }

func (e *SegmentRecordingUnavailableError) Unwrap() error { return e.Reason }

// The modes a segment deletion takes (DELETE
// /api/sessions/{id}/segments/{segmentID}?mode=): "Delete text" and "Delete
// text and audio".
const (
	segmentDeleteText         = "text"
	segmentDeleteTextAndAudio = "text_and_audio"
)

// KeptRawRecordings are the raw recordings the app keeps in the audio
// directory: Count of them, Bytes in all, of three kinds. Unsaved are of
// sessions that ended without a recording, which the app tries again to save
// after every Drive sync sweep. AwaitingDrive are saved, and the app erases
// each once Drive has its saved recording. ByHand names the sessions of the
// ones the app neither saves nor erases, which wait for a person.
type KeptRawRecordings struct {
	Count         int
	Bytes         int64
	WarnBytes     int64 // GET /api/status warns once Bytes exceeds this
	Unsaved       int
	AwaitingDrive int
	ByHand        []string
}

// keptRawWarning tells the user in GET /api/status how many raw recordings
// the app keeps and what happens to each kind: the ones it tries again to
// save, the ones it erases once Drive has their saved recording, and, by
// session, the ones it leaves for a person to recover or delete.
func keptRawWarning(kept KeptRawRecordings) string {
	plural := func(n int, one, many string) string {
		if n == 1 {
			return one
		}
		return many
	}
	var parts []string
	if n := kept.Unsaved; n > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", n, plural(n,
			"is not saved yet, and the app tries again to save it after every Drive sync sweep",
			"are not saved yet, and the app tries again to save them after every Drive sync sweep")))
	}
	if n := kept.AwaitingDrive; n > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", n, plural(n,
			"is saved, and is erased once Drive has its saved recording",
			"are saved, and are erased once Drive has their saved recordings")))
	}
	if n := len(kept.ByHand); n > 0 {
		parts = append(parts, fmt.Sprintf("%d the app does not save or erase, of %s %s: recover or delete %s by hand",
			n, plural(n, "session", "sessions"), strings.Join(kept.ByHand, ", "), plural(n, "it", "them")))
	}
	return fmt.Sprintf("%d raw %s (%.1f MB) %s kept in the audio directory: %s.",
		kept.Count, plural(kept.Count, "recording", "recordings"), float64(kept.Bytes)/(1024*1024),
		plural(kept.Count, "is", "are"), strings.Join(parts, "; "))
}

// GCHold is a GC pass that held back, deleting and removing nothing more,
// because it could not check that Drive still has the sessions (Drive sync on
// but not running, or Drive not answering), and the disk use of the audio
// directory's filesystem at that pass.
type GCHold struct {
	Reason         string
	Since          time.Time // the first pass of this hold
	DiskUsedBytes  int64
	DiskTotalBytes int64
}

// gcHoldWarning tells the user in GET /api/status that GC is on hold and the
// disk fills, so a broken sync is noticed before the disk is full.
func gcHoldWarning(hold *GCHold) string {
	const gb = 1024 * 1024 * 1024
	disk := "disk use unknown"
	if hold.DiskTotalBytes > 0 {
		disk = fmt.Sprintf("the disk is %d%% full (%.1f of %.1f GB)", hold.DiskUsedBytes*100/hold.DiskTotalBytes,
			float64(hold.DiskUsedBytes)/gb, float64(hold.DiskTotalBytes)/gb)
	}
	return fmt.Sprintf("Garbage collection is on hold since %s: %s. No session is deleted and no audio removed, so the disk fills; %s. Fix Google Drive sync.",
		hold.Since.UTC().Format("2006-01-02 15:04 UTC"), hold.Reason, disk)
}

// unverifiedWarning tells the user in GET /api/status how many older sessions
// GC keeps until a sync re-checks their documents on Drive.
func unverifiedWarning(n int) string {
	if n == 1 {
		return "1 older session is kept until its Drive documents are re-checked, the next time it is synced (when its title or summary changes)."
	}
	return fmt.Sprintf("%d older sessions are kept until their Drive documents are re-checked, each the next time it is synced (when its title or summary changes).", n)
}

// unitOnlyWarning tells the user in GET /api/status how many sessions are
// kept on this unit only, their Drive folder gone or unreadable, and how the
// warning clears.
func unitOnlyWarning(n int) string {
	if n == 1 {
		return "1 session is kept on this unit only, because its Drive folder is gone or unreadable; retry sync once the folder is back, or, if its Drive folder was deleted on purpose, remove the session from this unit"
	}
	return fmt.Sprintf("%d sessions are kept on this unit only, because their Drive folder is gone or unreadable; retry sync once the folder is back, or, if a session's Drive folder was deleted on purpose, remove the session from this unit", n)
}

// envoyOffNotice is the GET /api/status notice of a config that names an
// Envoy hub with Envoy off, and "" otherwise. Nothing goes out, and a start
// with Envoy on again publishes each summary completed meanwhile. A notice, not
// a warning: the rollout's check and the acceptance scripts need warnings
// empty, and Envoy off is on purpose.
func envoyOffNotice(cfg *config.Config) string {
	if cfg.EnvoyEnabled || strings.TrimSpace(cfg.EnvoyHubURL) == "" {
		return ""
	}
	notice := "Envoy is off (envoy_enabled: false): no session event goes to the Envoy hub, and each completed summary waits until Envoy is on again."
	if strings.TrimSpace(cfg.Voice.EnvoyURL) == "" {
		notice += " The voice cannot ask an agent: no voice.envoy_url."
	}
	return notice
}

// JoinedAgent is an agent that joined a meeting, as the meeting's page lists
// it: its Envoy session, that session's title, when it joined, and, once it
// has left, when and why. A page lists an agent for the one recorder session
// it listens to, so a reader of a past meeting sees who listened to it.
//
// Every key is written, open join or not: left_at is null and leave_reason
// empty while the agent still listens, so a reader tells an open join from
// one whose fields a change left out.
type JoinedAgent struct {
	Agent       string     `json:"agent"`
	Title       string     `json:"title"`
	JoinedAt    time.Time  `json:"joined_at"`
	LeftAt      *time.Time `json:"left_at"`
	LeaveReason string     `json:"leave_reason"`
}

type ControlHooks struct {
	// Pause stops capture. A non-nil error means capture stopped but the
	// stopped state was not persisted.
	Pause func() error
	// Close closes the microphone from every state (POST /api/close). As
	// with Pause, a non-nil error means the microphone closed but its state
	// was not persisted.
	Close func() error
	// Resume restarts capture. A non-nil error means capture stayed paused.
	Resume func() error
	// ResumeTestSession is Resume for a test span (POST /api/resume with
	// test_session=true, from a process on the unit only): every session of
	// the capture it opens is a test session, whose words never leave the
	// unit, until a resume that is not a test resume. It returns as Resume
	// does; session's ErrCaptureNotPaused means it changed nothing because
	// capture is not paused.
	ResumeTestSession func() error
	IsPaused          func() bool
	IsCapturing       func() bool
	CaptureState      func() string
	// ListenerReady reports whether a pause would go to listening now: the
	// paused listener is on, its spotter has loaded and the Jabra's button is
	// attached. GET /api/status's listener_ready; false when nil.
	ListenerReady     func() bool
	OnStatusChanged   func(paused bool)
	Warnings          func() []string
	KeptRawRecordings func() KeptRawRecordings
	// RefreshRawEraseWarnings updates GET /api/status after a delete leaves a
	// raw erase reservation for startup recovery.
	RefreshRawEraseWarnings func()
	// GCHold is the hold of the last GC pass, nil when it did not hold back.
	GCHold func() *GCHold
	// UnverifiedSessions is how many sessions GC keeps until a sync verifies
	// their documents on Drive.
	UnverifiedSessions func() int
	// UnitOnlySessions is how many sessions are kept on this unit only:
	// REMOTE_DELETED, with their audio still here.
	UnitOnlySessions func() int
	ActiveSession    func() (string, time.Time)
	Presets          func() map[string]config.Preset
	// Resummarize starts session sessionID's summary again, with preset (""
	// for the one the summarizer picks), as work the app's stop waits for,
	// and returns the summary's work, which reads the text and makes the
	// summary under the start's claim, or the start's error: ErrSummariesOff
	// when summaries are off, stopping.ErrStopped once the stop has run,
	// sql.ErrNoRows when the session is merged or gone, or a store error. A
	// failed start writes nothing and calls no model. The resummarize and
	// retry-summary routes answer with that error, or run the work after
	// the answer (GoStoreWork).
	Resummarize      func(ctx context.Context, sessionID, preset string) (summarize func(ctx context.Context), err error)
	OnSessionDeleted func(sessionIDs []string) // the deleted session, then those merged into it
	// HoldSessionAudio keeps the app's own writers off the audio files of
	// sessionIDs (a session and those merged into it) until release is
	// called: a session delete takes it before it hides any file, and
	// releases it once the files have left their names.
	HoldSessionAudio func(sessionIDs []string) (release func())
	// GoStoreWork starts work that writes the store after a request has
	// been answered, as work the app's stop cuts off and waits for
	// (session.Manager.Go): a session delete's erase of its raw recordings,
	// which then clears their reservations. Once the stop has run it starts
	// nothing, and the start's recovery finishes the erase. nil starts the
	// work on a goroutine of its own, which nothing waits for (tests).
	GoStoreWork func(work func(ctx context.Context))
	// AdmitRequest runs each request but a socket's (socketRoutes) as work the
	// app's stop cuts off and waits for (session.Manager.Run), since a
	// handler may write the store, and refuses it once the stop has run: the
	// request is then answered 503. Closing a connection does not end its
	// handler, so the HTTP server's shutdown alone does not keep a handler
	// from writing the store after it closed. nil serves each request as it
	// comes (tests).
	AdmitRequest func(ctx context.Context, serve func(ctx context.Context)) error
	// Authorizer is the API's authorization: each request's principal,
	// checked against the table before any route runs. nil builds one from
	// the config store's auth and public_url (no store: no table), with
	// Google's key lists; main sets it to run the authorizer's hourly count.
	Authorizer *Authorizer
	// ServeCall serves the call bridge's link on conn, an upgraded /call
	// socket of bridge, until ctx ends or the link ends, and closes conn
	// before it returns. /call serves one bridge at a time, so it runs once
	// at a time. nil answers /call with 503.
	ServeCall func(ctx context.Context, conn *websocket.Conn, bridge CallBridge)
	// CallSilent reports whether the call link has heard nothing from the
	// bridge it serves for the bound that counts the link down in the call's
	// state, or serves none: a dial of the account that holds /call takes it
	// only then. nil counts as silent.
	CallSilent func() bool
	// CallStatus is GET /api/status's call object; nil leaves it out.
	CallStatus func() call.Status
	// MidAnswerGaps is GET /api/status's voice.mid_answer_gaps: how many
	// times since the service started GPT-Live's audio resumed after a
	// quiet of 2 s or more in the middle of an answer whose text had all
	// come (voice.MidAnswerGap). nil leaves the voice object out.
	MidAnswerGaps func() int64
	// RouteHandler, when set, is given each route as it registers, with its
	// handler, and its result serves the route: a test lists the routes the
	// server registers, and which of them it reached. nil serves each route
	// as registered.
	RouteHandler     func(pattern string, handler http.Handler) http.Handler
	OnSessionsMerged func(sessionIDs []string)
	OnSessionMerged  func(ctx context.Context, sessionID string)
	// RefinesRecordings reports whether this unit refines a recording it
	// keeps (session.Manager.RefinesRecordings). The two merges, the merge
	// route and the automatic merge, read it: their write leaves the merged
	// session's refinement pending, and it says whether that refinement is
	// owed to the next start (storage.OwesRefinement). nil refines nothing,
	// and such a refinement stays pending with no retry owed. Each response
	// that carries a session reads it too (readRefinements): on a unit that
	// does not refine, a pending refinement no attempt holds reads off.
	RefinesRecordings       func() bool
	EndSession              func(ctx context.Context) error
	StartSession            func(ctx context.Context, titleHint string) (string, error)
	StopSession             func(ctx context.Context, sessionID string) error
	TestPreset              func(ctx context.Context, presetName, sessionID string) (string, error)
	GeneratePreset          func(ctx context.Context, description string) (config.Preset, error)
	RefinePreset            func(ctx context.Context, current config.Preset, feedback string) (config.Preset, error)
	RestoreFromGDrive       func(ctx context.Context) (map[string]any, error)
	FaultDeepgramDisconnect func() error
	GetLogs                 func(level string, limit int, since time.Time) []logging.LogEntry
	// RetrySync starts a sync of the session in the background and returns
	// at once: ErrSyncNotConfigured when sync is off, or why no sync can
	// start for the session.
	RetrySync                    func(ctx context.Context, sessionID string) error
	RefinementRecordingAvailable func(ctx context.Context, sessionID string) error
	// StartRetryRefinement is a person's press of Retry refinement
	// (decision D2): it starts the attempt at the session's refinement now
	// and returns the start's error (storage.ErrRefinementRunning while
	// another attempt's refinement runs, stopping.ErrStopped once the app
	// stops, sql.ErrNoRows for a session that is gone), or else the rest of
	// the retry, the restore and the refinement, which the route runs as
	// store work (GoStoreWork).
	StartRetryRefinement func(ctx context.Context, sessionID string) (retry func(ctx context.Context), err error)
	RepairSummaries      func(ctx context.Context) (int, error)
	DiagnoseMic          func(ctx context.Context) (map[string]any, error)
	// DeleteSegment is "Delete text and audio" (mode=text_and_audio) for a
	// specific batch transcript revision.
	DeleteSegment func(ctx context.Context, sessionID string, segmentID int64, revision int) error
	// DeleteSegmentText is "Delete text" (mode=text) for a specific batch
	// transcript revision.
	DeleteSegmentText func(ctx context.Context, sessionID string, segmentID int64, revision int) error
	BatchBackfill     func(ctx context.Context) (batchName string, sessionCount int, err error)
	// SummarizeBacklog summarizes each of sessionIDs online, in the
	// background, as the start's backlog does: each only once it claims the
	// summary (storage's StartBackfillSummary), so a session another backlog
	// claimed is summarized once.
	SummarizeBacklog func(sessionIDs []string)
	BatchPoll        func(ctx context.Context, batchName string) (map[string]any, error)
	// TTSSpeak speaks text with the tts role, in voice, or tts.voice when
	// voice is "".
	TTSSpeak            func(text, voice string) (string, error)
	TTSStatus           func(id string) (map[string]any, bool)
	TTSWaitForSynthesis func(ctx context.Context, id string) (map[string]any, error)
	TTSHasProvider      func() bool
	TTSHasSpeaker       func() bool
	// ProviderStatuses is GET /api/providers: each configured provider's
	// sign-in and its last check, checked again when older than maxAge
	// (maxAge 0 checks every one now). Unset, the route answers 501.
	ProviderStatuses func(ctx context.Context, maxAge time.Duration) []providers.Status
	// JoinedAgents are the agents that listen or listened to a recorder
	// session, as its page lists them. An error is a list the unit could
	// not read, which a page must say rather than show as empty. The read
	// asks Envoy whether each agent still listening is there (Envoy sends
	// no event when an agent's session ends), each ask for at most 15 s,
	// and ends with ctx: the route passes its request's context.
	//
	// The unit must set it: a nil hook is a fault, not an empty list, and
	// the route that reads it must answer 500 when it is nil. A page that
	// shows "no agents" because nobody wired the reader tells its reader
	// the opposite of the truth, and no check can see the difference; an
	// answer of 500 makes the omission loud wherever it happens.
	JoinedAgents func(ctx context.Context, sessionID string) ([]JoinedAgent, error)
}

func Handler(staticFS fs.FS, hub *Hub, store SessionStore, controls *ControlHooks, authToken string, healthChecker HealthChecker, cfgStore ...*config.Store) (http.Handler, error) {
	return HandlerWithLogger(staticFS, hub, store, controls, authToken, healthChecker, slog.Default(), nil, cfgStore...)
}

func HandlerWithLogger(staticFS fs.FS, hub *Hub, store SessionStore, controls *ControlHooks, authToken string, healthChecker HealthChecker, logger *slog.Logger, embeddingClient embedding.Client, cfgStore ...*config.Store) (http.Handler, error) {
	moduleLogger := logging.WithModule(logger, "server")
	if healthChecker == nil {
		healthChecker = &DefaultHealthChecker{}
	}
	mux := http.NewServeMux()
	var routes routeMux = mux
	if controls != nil && controls.RouteHandler != nil {
		routes = handledRoutes{mux: mux, handler: controls.RouteHandler}
	}

	var cs *config.Store
	if len(cfgStore) > 0 {
		cs = cfgStore[0]
	}
	// The authorization wraps the whole mux below; /call reads the call
	// preference from its table.
	authz := controlsAuthorizer(controls)
	if authz == nil {
		var auth config.Auth
		var audience string
		if cs != nil {
			cfg := cs.Get()
			auth, audience = cfg.Auth, cfg.PublicURL
		}
		authz = NewAuthorizer(auth, audience, GoogleTokenValidator(), moduleLogger, time.Now)
	}
	origins := originPolicy{cfg: cs, logger: moduleLogger}
	registerWSRoute(routes, hub, moduleLogger)
	registerCallRoute(routes, controls, authz, moduleLogger)
	registerAPIRoutes(routes, store, controls, healthChecker, cs, embeddingClient)
	registerSessionDeleteRoute(routes, store, controls, hub, configuredAudioDir(cs))
	registerVoiceRecordRoute(routes, store)
	registerJoinedAgentsRoute(routes, store, controls)

	fileServer := http.FileServer(http.FS(staticFS))
	routes.HandleFunc("/", serveSPA(staticFS, fileServer, moduleLogger))

	// The authorization sits inside the origin check and Basic auth, and
	// outside the stop's wait, so a refused request is never work the stop
	// waits for. It wraps the whole mux, so no route is outside it. The query
	// check sits between the authorization and the stop's wait: a caller the
	// table refuses still gets its 401 or 403, and a query the check refuses
	// is no work the stop waits for.
	withAuth := BasicAuthMiddleware(authToken)(authz.Wrap(mux, refuseUndecodableQuery(admitRequests(controls, mux))))
	withRequestID := logging.RequestIDMiddleware(moduleLogger, nil)(noStoreAPI(origins.guard(withAuth)))
	return withRequestID, nil
}

func controlsAuthorizer(controls *ControlHooks) *Authorizer {
	if controls == nil {
		return nil
	}
	return controls.Authorizer
}

// callRoute is the call bridge's link, the one route of the table's call
// routes.
const callRoute = "/call"

// socketRoutes are the server's WebSocket routes: the page's live events and
// the call bridge's link. A page on another site must not open either
// (checksOrigin); each lasts as long as its client, so neither is work the
// stop waits for (admitRequests); and neither is a page of the web app
// (serveSPA).
var socketRoutes = []string{"/ws", callRoute}

func isSocketRoute(urlPath string) bool { return slices.Contains(socketRoutes, urlPath) }

// isAPIPath reports whether urlPath is under the API, also where no route
// serves it.
func isAPIPath(urlPath string) bool { return strings.HasPrefix(urlPath, "/api/") }

// routeMux is where a route registers: the server's *http.ServeMux, or
// handledRoutes over it.
type routeMux interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
	Handle(pattern string, handler http.Handler)
}

// handledRoutes registers each route on mux through handler
// (ControlHooks.RouteHandler).
type handledRoutes struct {
	mux     *http.ServeMux
	handler func(pattern string, handler http.Handler) http.Handler
}

func (r handledRoutes) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	r.mux.Handle(pattern, r.handler(pattern, http.HandlerFunc(handler)))
}

func (r handledRoutes) Handle(pattern string, handler http.Handler) {
	r.mux.Handle(pattern, r.handler(pattern, handler))
}

// admitRequests serves each request but a socket's (socketRoutes) through
// controls.AdmitRequest, as work the app's stop waits for, and answers 503
// to one it refuses because the app is stopping. A socket's handler writes
// no store and lasts as long as its client, which the stop would wait for;
// the HTTP server's shutdown does not close it either. The hook is read at
// each request, so hooks set after the handler was built still apply.
func admitRequests(controls *ControlHooks, next http.Handler) http.Handler {
	if controls == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		admit := controls.AdmitRequest
		if admit == nil || isSocketRoute(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		served := false
		err := admit(r.Context(), func(ctx context.Context) {
			served = true
			next.ServeHTTP(w, r.WithContext(ctx))
		})
		if err != nil && !served {
			writeJSONError(w, http.StatusServiceUnavailable, "the app is stopping")
		}
	})
}

// noStoreAPI keeps every API response out of the browser's caches
// (Cache-Control: no-store): transcripts, summaries and recordings. A segment
// deleted on the unit must not stay in a browser's disk cache, and a spliced
// recording is served at the URL the unspliced one had.
func noStoreAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAPIPath(r.URL.Path) {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// refuseUndecodableQuery answers 400 to an admitted API request that reaches
// the unit with a query string the URL decoder refuses, before any route
// runs. r.URL.Query() drops each pair it cannot read without a word, and
// above 10,000 parameters the whole query, so a route would answer as if they
// had not been sent: /api/sessions/aggregate?date_from=%ZZ would count every
// session. One check here, rather than one in each route, is what a route
// added later cannot forget. It sees only what arrives: Tailscale Serve
// forwards through a proxy (httputil.ReverseProxy with Rewrite) that has
// already dropped the same pairs, so a caller through Serve gets no refusal.
func refuseUndecodableQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAPIPath(r.URL.Path) {
			if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
				writeJSONError(w, http.StatusBadRequest, "the query could not be read: percent-escape each value, and separate parameters with &")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// serveSPA serves the web app; logger names the module already.
func serveSPA(staticFS fs.FS, fileServer http.Handler, logger *slog.Logger) func(http.ResponseWriter, *http.Request) {
	// Read index.html once at startup for SPA fallback
	indexHTML, err := fs.ReadFile(staticFS, "index.html")
	if err != nil {
		logger.Error("failed to read index.html from static assets", "operation", "load_static_index", "error", err)
		panic(err)
	}

	return func(w http.ResponseWriter, r *http.Request) {
		if isAPIPath(r.URL.Path) || isSocketRoute(r.URL.Path) {
			http.NotFound(w, r)
			return
		}

		if r.URL.Path == "/manifest.json" || r.URL.Path == "/manifest.webmanifest" {
			w.Header().Set("Content-Type", "application/manifest+json")
		}
		if r.URL.Path == "/sw.js" {
			w.Header().Set("Service-Worker-Allowed", "/")
			w.Header().Set("Cache-Control", "no-cache")
		}

		cleanPath := path.Clean(strings.TrimPrefix(r.URL.Path, "/"))
		if cleanPath == "." || cleanPath == "" || !strings.Contains(cleanPath, ".") {
			// SPA route: serve index.html directly (avoids FileServer redirect loop)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if _, err := w.Write(indexHTML); err != nil {
				logging.FromContext(r.Context(), logger).Warn("failed to write index.html", "operation", "write_index", "error", err)
				return
			}
			return
		}

		r.URL.Path = "/" + cleanPath
		fileServer.ServeHTTP(w, r)
	}
}
