//go:build callfault

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/mail"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/calendar"
)

// The bridge's faults (plan C8): slice 3's, slice 4's alert_lines_once, and
// the measuring bot of the test bot's sign-in (plan T3.34).
const (
	faultFakePi                = "fake_pi"
	faultProbeNetwork          = "probe_network"
	faultExitBridge            = "exit_bridge"
	faultChatCheckAlwaysPasses = "chat_check_always_passes"
	faultNoticeJoinOnly        = "notice_join_only"
	faultLongLines             = "long_lines"
	faultAlertLinesOnce        = "alert_lines_once"
	faultMeasureBot            = "measure_bot"
)

var knownFaults = []string{
	faultFakePi, faultProbeNetwork, faultExitBridge,
	faultChatCheckAlwaysPasses, faultNoticeJoinOnly, faultLongLines,
	faultAlertLinesOnce, faultMeasureBot,
}

// runSpecLongest is the longest run: the end time is at most this long
// after the bridge's start.
const runSpecLongest = 2 * time.Hour

// runSpecLogLevel is the only log level of the test pool's worker in a run
// without fake_pi: a run that carries no Pi's audio may log more.
const runSpecLogLevel = "ERROR"

// sentinelAudioLongest is the longest sentinel_audio: 4 s of 8 kHz μ-law, a
// byte a sample (the sign-in contract, section 3).
const sentinelAudioLongest = 32000

// runSpec is the test pool's run spec (plan C8; the sign-in contract,
// section 3), which the bridge reads once at its start from
// BRIDGE_RUN_SPEC_FILE. The bridge refuses a field it does not know at the
// top level; worker and upkeep belong to the other containers, and the
// bridge reads only the worker's log level and upkeep's sentinel words.
type runSpec struct {
	MeetURL     string          `json:"meet_url"`
	EndTime     time.Time       `json:"end_time"`
	Fault       faultNames      `json:"fault"`
	FaultAfterS int             `json:"fault_after_s"`
	Worker      json.RawMessage `json:"worker"`
	Upkeep      json.RawMessage `json:"upkeep"`

	// OwnSpace: the run joins a Meet space of its own, which the test bridge
	// makes (ownspace_callfault.go), in place of MeetURL; exactly one of the
	// two.
	OwnSpace bool `json:"own_space"`
	// RunID is the live-check workflow's run id, digits, which names the
	// run's own space in the instance's Redis; own_space requires it.
	RunID string `json:"run_id"`
	// Members are the accounts that the test bridge adds to the run's own
	// space, each one email address; only with own_space.
	Members []string `json:"members"`
	// UseLogin goes into each bot's google_meet_settings.use_login; true when
	// unset.
	UseLogin *bool `json:"use_login"`
	// SentinelAudio is the sentinel's words spoken, standard base64 of raw
	// 8 kHz mono μ-law, at most sentinelAudioLongest bytes, which
	// measure_bot's bot plays after each of its chat lines.
	SentinelAudio string `json:"sentinel_audio"`

	spoken []byte // SentinelAudio decoded
}

// faultNames is the run spec's fault: one name, or a list of names, so one
// run can name several faults (contract A4).
type faultNames []string

func (f *faultNames) UnmarshalJSON(b []byte) error {
	var one *string
	if err := json.Unmarshal(b, &one); err == nil {
		*f = nil
		if one != nil && *one != "" {
			*f = faultNames{*one}
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("fault is neither a name nor a list of names")
	}
	*f = many
	return nil
}

func (r *runSpec) has(fault string) bool { return slices.Contains(r.Fault, fault) }

// runSpecRefusal is why the bridge refuses its run spec: a fixed reason for
// the log line, never a value the run spec or its path supplied (C9).
type runSpecRefusal struct{ reason string }

func refuse(reason string) *runSpecRefusal { return &runSpecRefusal{reason: reason} }

// readRunSpec reads the run spec at path for a bridge that starts at now,
// and refuses one that is missing, unreadable or malformed, one with not
// exactly one of a Meet link and its own space or with a bad run id or
// member, one whose end time has passed or is more than 2 hours away, one
// that asks for a fault this build lacks, a measuring bot with no sentinel
// words or a sentinel_audio that is not 4 s of base64 at most, or a log
// level that only fake_pi may have.
func readRunSpec(path string, now time.Time) (runSpec, *runSpecRefusal) {
	var spec runSpec
	if path == "" {
		return spec, refuse("missing") // BRIDGE_RUN_SPEC_FILE is not set
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return spec, refuse("missing")
	}
	if err != nil {
		return spec, refuse("unreadable")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return spec, refuse("malformed") // not one valid JSON object of the run spec's fields
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return spec, refuse("malformed") // more than one JSON value
	}
	if reason := spec.checkPlace(); reason != "" {
		return spec, refuse(reason)
	}
	switch {
	case spec.EndTime.IsZero():
		return spec, refuse("end_time")
	case !now.Before(spec.EndTime):
		return spec, refuse("expired")
	case spec.EndTime.Sub(now) > runSpecLongest:
		return spec, refuse("too_long")
	}
	for _, f := range spec.Fault {
		if !slices.Contains(knownFaults, f) {
			return spec, refuse("unknown_fault") // this build does not support a requested fault
		}
	}
	if spec.has(faultExitBridge) && (spec.FaultAfterS <= 0 || spec.FaultAfterS > int(spec.EndTime.Sub(now)/time.Second)) {
		return spec, refuse("fault_after_s") // exit_bridge needs fault_after_s above 0 and within the run
	}
	if reason := spec.checkSentinel(); reason != "" {
		return spec, refuse(reason)
	}
	level, err := spec.workerLogLevel()
	if err != nil {
		return spec, refuse("malformed")
	}
	if level != runSpecLogLevel && !spec.has(faultFakePi) {
		return spec, refuse("log_level") // a log_level other than ERROR needs fake_pi
	}
	return spec, nil
}

// checkPlace gives why the run spec's call is refused, "" when it is not:
// own_space beside a Meet link, no Meet link with no own space (the
// program's empty version, {}, too), a run_id that is not digits or none
// beside own_space, members with no own space or a member that is not one
// bare address.
func (r *runSpec) checkPlace() string {
	switch {
	case r.OwnSpace && r.MeetURL != "":
		return "own_space"
	case !r.OwnSpace && !isMeetLink(r.MeetURL):
		return "meet_url" // not an https://meet.google.com/ link
	case r.RunID != "" && !isRunID(r.RunID), r.OwnSpace && r.RunID == "":
		return "run_id"
	case len(r.Members) > 0 && !r.OwnSpace:
		return "members"
	}
	for _, m := range r.Members {
		if a, err := mail.ParseAddress(m); err != nil || a.Name != "" || a.Address != m {
			return "members"
		}
	}
	return ""
}

// isRunID reports whether s is a GitHub run id: 1 to 20 digits.
func isRunID(s string) bool {
	return len(s) <= 20 && s != "" && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

// checkSentinel decodes sentinel_audio, and gives why the run spec's
// sentinel is refused, "" when it is not: a sentinel_audio that is not
// standard base64 or longer than 4 s, or measure_bot with no sentinel
// words, or one that is empty or holds a space, for its chat line.
func (r *runSpec) checkSentinel() string {
	if r.SentinelAudio != "" {
		b, err := base64.StdEncoding.DecodeString(r.SentinelAudio)
		if err != nil || len(b) > sentinelAudioLongest {
			return "sentinel_audio"
		}
		r.spoken = b
	}
	if !r.has(faultMeasureBot) {
		return ""
	}
	words, err := r.sentinelWords()
	if err != nil {
		return "malformed"
	}
	if len(words) == 0 || slices.ContainsFunc(words, func(w string) bool { return w == "" || strings.ContainsAny(w, " \t\r\n") }) {
		return "sentinel"
	}
	return ""
}

// sentinelWords are upkeep's sentinel words, which measure_bot's bot types.
func (r *runSpec) sentinelWords() ([]string, error) {
	var u struct {
		Sentinel []string `json:"sentinel"`
	}
	if len(r.Upkeep) > 0 {
		if err := json.Unmarshal(r.Upkeep, &u); err != nil {
			return nil, fmt.Errorf("upkeep: %w", err)
		}
	}
	return u.Sentinel, nil
}

// useLogin is use_login, true when unset.
func (r *runSpec) useLogin() bool { return r.UseLogin == nil || *r.UseLogin }

// workerLogLevel is the worker's log_level, ERROR when unset.
func (r *runSpec) workerLogLevel() (string, error) {
	var w struct {
		LogLevel *string `json:"log_level"`
	}
	if len(r.Worker) > 0 {
		if err := json.Unmarshal(r.Worker, &w); err != nil {
			return "", fmt.Errorf("worker: %w", err)
		}
	}
	if w.LogLevel == nil {
		return runSpecLogLevel, nil
	}
	return *w.LogLevel, nil
}

// isMeetLink reports whether s is a Google Meet link over HTTPS.
func isMeetLink(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host == "meet.google.com" && len(u.Path) > 1
}

// runSpecCalendar is the test bridge's calendar: one event, the run spec's
// Meet link from the bridge's start to the run spec's end time, so the
// bridge's own join rules apply to it. Its record (done, joins, pending)
// lives in the bridge's memory, so a restart of the test bridge starts it
// again.
type runSpecCalendar struct {
	mu    sync.Mutex
	event calendar.Event
}

// runSpecOrganizer is the organizer of the run spec's event. A test run has
// no calendar event, so no organizer, and C2's event needs one: every call
// message and the hello name the call's event. The address is under the
// reserved .invalid domain, so it names no person and reaches nobody.
const runSpecOrganizer = "live-check@run-spec.invalid"

// newRunSpecCalendar holds spec's event from start. The event's id comes
// from the end time, so a restarted bridge of the same run finds its bot's
// event again.
func newRunSpecCalendar(spec *runSpec, start time.Time) *runSpecCalendar {
	return &runSpecCalendar{event: calendar.Event{
		ID:        "run-spec-" + strconv.FormatInt(spec.EndTime.Unix(), 10),
		Organizer: runSpecOrganizer,
		MeetURL:   spec.MeetURL,
		Start:     start,
		End:       spec.EndTime,
	}}
}

// Events gives the event when it overlaps [from, to), as the Calendar API's
// timeMin and timeMax do.
func (c *runSpecCalendar) Events(_ context.Context, from, to time.Time) ([]calendar.Event, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.event.End.After(from) && c.event.Start.Before(to) {
		return []calendar.Event{c.event}, nil
	}
	return nil, nil
}

// MarkDone marks the run's event done. It has no other event: the event of
// an earlier run's bot is gone, so that bot's end is done at once.
func (c *runSpecCalendar) MarkDone(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != c.event.ID {
		return errEventGone
	}
	c.event.Done = true
	return nil
}

func (c *runSpecCalendar) AddJoin(_ context.Context, id string) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != c.event.ID {
		return 0, errEventGone
	}
	c.event.Joins++
	return c.event.Joins, nil
}

func (c *runSpecCalendar) SetPending(_ context.Context, id string, p calendar.Pending) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != c.event.ID {
		return errEventGone
	}
	c.event.Pending = p
	return nil
}
