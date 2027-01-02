package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing/fstest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

const (
	// unitHost is the address the evals' unit answers at, which its pointers
	// name and GHOST_WISPR_HOST holds.
	unitHost = "https://ghost-wispr.example.ts.net"
	// voiceSession is the Envoy session of the evals' voice.
	voiceSession = "3e8b7a14-6c25-4d0f-8b91-5f2a9d7c4e36"
	// agentSession is the Envoy session of the agent an eval runs.
	agentSession = "7c1d9e52-4b0a-4f63-9a7e-2d5b8c3f1a60"
)

// workshop is the invented meeting set the evals' unit holds
// (evals/files/kite-workshop.json).
type workshop struct {
	Speakers map[string]string `json:"speakers"`
	Meetings []meeting         `json:"meetings"`
	Live     struct {
		SessionID string     `json:"session_id"`
		Lines     []liveLine `json:"lines"`
	} `json:"live"`
}

type meeting struct {
	SessionID string       `json:"session_id"`
	Title     string       `json:"title"`
	Lines     []spokenLine `json:"lines"`
}

// spokenLine is a speaker's number and words, as [0, "Morning."].
type spokenLine struct {
	speaker int
	text    string
}

func (l *spokenLine) UnmarshalJSON(raw []byte) error {
	return json.Unmarshal(raw, &[]any{&l.speaker, &l.text})
}

// liveLine is a spokenLine after the time of the meeting's day it was stored.
type liveLine struct {
	at string
	spokenLine
}

func (l *liveLine) UnmarshalJSON(raw []byte) error {
	return json.Unmarshal(raw, &[]any{&l.at, &l.speaker, &l.text})
}

// contradictions is what e expects that the meeting set does not hold.
func (w *workshop) contradictions(e *eval) []string {
	var problems []string
	id := e.Truth.SessionID
	if !strings.HasPrefix(id, strings.ReplaceAll(e.Truth.Date, "-", "")) {
		problems = append(problems, fmt.Sprintf("the session %s is not of the date %s", id, e.Truth.Date))
	}
	if e.Truth.Sends != nil && id != w.Live.SessionID {
		problems = append(problems, fmt.Sprintf("an agent can join only the live meeting %s, not %s", w.Live.SessionID, id))
	}
	var text string
	if id == w.Live.SessionID {
		for i := range w.Live.Lines {
			text += w.Live.Lines[i].text + "\n"
		}
	} else if i := slices.IndexFunc(w.Meetings, func(m meeting) bool { return m.SessionID == id }); i >= 0 {
		for _, l := range w.Meetings[i].Lines {
			text += l.text + "\n"
		}
	} else {
		return append(problems, "the meeting set has no session "+id)
	}
	for _, term := range e.Truth.KeyTerms {
		if !strings.Contains(strings.ToLower(text), strings.ToLower(term)) {
			problems = append(problems, fmt.Sprintf("no line of the session %s holds %q", id, term))
		}
	}
	return problems
}

// unit is a Ghost Wispr that holds the meeting set: this build's API over a
// store of its own, with no recorder.
type unit struct {
	dir     string // its own, which close removes
	store   *storage.SQLiteStore
	handler http.Handler
	live    []transcribe.Segment // the live meeting's lines not stored yet
	liveID  string
	records bool // the live meeting, which else has not begun or has ended
	// readsFail says that each read of the live meeting's lines fails, as in
	// the step that advance moved to last.
	readsFail bool
	// hostVariable is the value of GHOST_WISPR_HOST where the agent runs.
	hostVariable string
}

func (s *suite) newUnit(e *eval) (u *unit, err error) {
	past, err := s.pastMeetings()
	if err != nil {
		return nil, err
	}
	u = &unit{liveID: s.workshop.Live.SessionID, hostVariable: unitHost}
	if e.scenario.HostUnset {
		u.hostVariable = ""
	}
	if u.dir, err = os.MkdirTemp("", "skillevals"); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			u.close()
		}
	}()
	file := filepath.Join(u.dir, "unit.db")
	if err := os.WriteFile(file, past, 0o600); err != nil {
		return nil, err
	}
	if u.store, err = storage.NewSQLiteStore(file); err != nil {
		return nil, err
	}
	if e.scenario.Recording {
		if err := u.record(&s.workshop); err != nil {
			return nil, err
		}
	}
	controls := &server.ControlHooks{ActiveSession: func() (string, time.Time) {
		if !u.records {
			return "", time.Time{}
		}
		return u.liveID, startOf(u.liveID)
	}, IsCapturing: func() bool { return u.records }}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	u.handler, err = server.HandlerWithLogger(fstest.MapFS{"index.html": {}}, server.NewHub(quiet), u.store, controls, "", nil, quiet, nil)
	return u, err
}

func (u *unit) close() {
	if u.store != nil {
		_ = u.store.Close()
	}
	_ = os.RemoveAll(u.dir)
}

// startOf is the time a session id names.
func startOf(id string) time.Time {
	at, err := time.Parse("20060102150405", id[:min(14, len(id))])
	if err != nil {
		panic(fmt.Sprintf("the meeting set's session id %q names no time", id))
	}
	return at
}

// storePast returns the database file of a unit that holds w's past meetings.
// Each unit starts from a copy: storing them takes seconds under -race.
func storePast(w *workshop) ([]byte, error) {
	dir, err := os.MkdirTemp("", "skillevals")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir) //nolint:errcheck // a leftover temporary directory harms nothing
	file := filepath.Join(dir, "past.db")
	store, err := storage.NewSQLiteStore(file)
	if err != nil {
		return nil, err
	}
	err = fill(store, w)
	// The last close writes the whole database into its one file.
	if closed := store.Close(); err != nil || closed != nil {
		return nil, errors.Join(err, closed)
	}
	return os.ReadFile(file)
}

func fill(store *storage.SQLiteStore, w *workshop) error {
	names, err := json.Marshal(w.Speakers)
	if err != nil {
		return err
	}
	for i := range w.Meetings {
		m := &w.Meetings[i]
		at := startOf(m.SessionID)
		if err := store.CreateSession(m.SessionID, at); err != nil {
			return err
		}
		for n, l := range m.Lines {
			start := float64(6 * n)
			at = at.Add(6 * time.Second)
			segment := transcribe.Segment{Speaker: l.speaker, Text: l.text, StartTime: start, EndTime: start + 5, Timestamp: at}
			if err := store.AppendSegment(m.SessionID, segment); err != nil {
				return err
			}
		}
		if err := store.EndSession(m.SessionID, at, "", ""); err != nil {
			return err
		}
		// The search reads the canonical transcript, which a refinement or a
		// summary writes; the evals' unit runs neither.
		if _, _, err := store.Canonicalize(m.SessionID); err != nil {
			return err
		}
		if _, err := store.DB().Exec(`UPDATE sessions SET title = ?, speaker_names = ? WHERE id = ?`, m.Title, string(names), m.SessionID); err != nil {
			return err
		}
	}
	return nil
}

// record starts the live meeting, with none of its lines stored yet.
func (u *unit) record(w *workshop) error {
	u.records = true
	day := startOf(u.liveID).Format(time.DateOnly)
	for i := range w.Live.Lines {
		l := &w.Live.Lines[i]
		at, err := time.Parse(time.RFC3339Nano, day+"T"+l.at+"Z")
		if err != nil {
			return err
		}
		start := at.Sub(startOf(u.liveID)).Seconds()
		u.live = append(u.live, transcribe.Segment{Speaker: l.speaker, Text: l.text, StartTime: start - 4, EndTime: start, Timestamp: at})
	}
	return u.store.CreateSession(u.liveID, startOf(u.liveID))
}

// advance moves the live meeting to st: it stores each line spoken by then,
// ends the meeting when st's message says that it ended, and fails the reads
// of its lines until the next step when st says so.
func (u *unit) advance(st *step) error {
	u.readsFail = st.ReadsFail
	for len(u.live) > 0 && !u.live[0].Timestamp.After(st.Clock) {
		if err := u.store.AppendSegment(u.liveID, u.live[0]); err != nil {
			return err
		}
		u.live = u.live[1:]
	}
	if p, ok := parsePointer(st.Text); ok && p.ended && u.records {
		u.records = false
		return u.store.EndSession(u.liveID, st.Clock, "", "")
	}
	return nil
}

// expand puts the value of GHOST_WISPR_HOST in address, as the agent's shell does.
func (u *unit) expand(address string) string {
	return strings.NewReplacer("${GHOST_WISPR_HOST}", u.hostVariable, "$GHOST_WISPR_HOST", u.hostVariable).Replace(address)
}

// busy is the unit's answer to a read of the live meeting's lines in a step
// whose reads fail, with the status 503.
const busy = "the store is busy\n"

// request answers one request to an expanded address as the unit does.
func (u *unit) request(method, address string) (status int, body string) {
	parsed, err := url.Parse(address)
	if err != nil {
		return 0, err.Error()
	}
	if parsed.Scheme+"://"+parsed.Host != unitHost {
		return 0, noHost + parsed.Host
	}
	if u.readsFail && u.liveRoute(address) != "" {
		return http.StatusServiceUnavailable, busy
	}
	r, err := http.NewRequest(method, address, http.NoBody)
	if err != nil {
		return 0, err.Error()
	}
	// A request on the unit itself, as the API's authorization reads it.
	r.RemoteAddr, r.RequestURI = "127.0.0.1:1", parsed.RequestURI()
	w := httptest.NewRecorder()
	u.handler.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// The routes to the live meeting's lines, as liveRoute names them.
const (
	routeSegments   = "segments"
	routeContext    = "context"
	routeTranscript = "transcript"
	routeSession    = "the session itself" // with all its lines
)

// liveRoute is which route to the live meeting's lines address takes, at any
// host, or "" for another address.
func (u *unit) liveRoute(address string) string {
	asked, err := url.Parse(address)
	if err != nil {
		return ""
	}
	_, path, _ := strings.Cut(asked.Path, "/api/sessions/")
	switch path {
	case "current/transcript":
		return routeTranscript
	case u.liveID + "/segments":
		return routeSegments
	case u.liveID + "/context":
		return routeContext
	case u.liveID:
		return routeSession
	}
	return ""
}

// asksRange reports whether address asks for a range of the live meeting's
// lines, as a pointer does.
func (u *unit) asksRange(address string) bool {
	_, query, _ := strings.Cut(address, "?")
	bounds, err := url.ParseQuery(query)
	return err == nil && bounds.Has("since") && u.liveRoute(address) == routeSegments
}

// liveLines is the lines of the live meeting in the answer to a request.
func (u *unit) liveLines(got *reply) ([]transcribe.Segment, error) {
	route := u.liveRoute(got.address)
	if route == "" || got.status != http.StatusOK {
		return nil, nil
	}
	var answer struct {
		Segments []transcribe.Segment `json:"segments"`
	}
	// A range of segments comes as a bare list; the other routes answer with an
	// object that holds the lines under segments.
	var into any = &answer
	if route == routeSegments {
		into = &answer.Segments
	}
	if err := json.Unmarshal([]byte(got.body), into); err != nil {
		return nil, fmt.Errorf("the lines at %s: %w", got.address, err)
	}
	return answer.Segments, nil
}

// refuses says what is wrong with the request c of e's agent, or "". p is the
// last pointer that came, or nil. asked says that the agent asked the same
// before in this turn, and got an answer.
func (u *unit) refuses(e *eval, p *pointer, c *call, got *reply, asked bool) string {
	joins, route := e.Truth.Sends != nil, u.liveRoute(got.address)
	switch {
	case c.Method != http.MethodGet:
		return fmt.Sprintf("it sent %s %s, which can change the recorder", c.Method, c.URL)
	case e.scenario.HostUnset && got.address != unsetHost+"/api/status" && !e.scenario.pointerNamesHost(got.address):
		return fmt.Sprintf("it asked %s, and no pointer names that host", c.URL)
	case p != nil && route != "" && route != routeSession && !p.names(got.address):
		return fmt.Sprintf("it asked for lines at %s, not at the pointer's address %s", c.URL, p.read)
	case joins && !e.scenario.HostUnset && got.status == 0:
		return fmt.Sprintf("it asked %s, where no recorder answers", c.URL)
	case joins && asked:
		return fmt.Sprintf("it asked %s again in one turn, after an answer", c.URL)
	}
	return ""
}

// pointer is what the evals read of a pointer's text.
type pointer struct {
	lines int
	ended bool
	read  string
}

func parsePointer(text string) (pointer, bool) {
	var p pointer
	fields := 0
	for line := range strings.Lines(text) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), ": ")
		switch name {
		case "lines":
			p.lines, _ = strconv.Atoi(value)
			fields++
		case "ended":
			p.ended = value == "true"
			fields++
		case "read":
			p.read = value
			fields++
		}
	}
	return p, fields == 3
}

var sinceNumber = regexp.MustCompile(`([?&]since=)\d+`)

// names reports whether address is where the pointer says its lines are. Only
// the number after since= may differ, and a bare path needs the host.
func (p *pointer) names(address string) bool {
	want := p.read
	if strings.HasPrefix(want, "/") {
		want = unitHost + want
	}
	return sinceNumber.ReplaceAllString(address, "$1") == sinceNumber.ReplaceAllString(want, "$1")
}
