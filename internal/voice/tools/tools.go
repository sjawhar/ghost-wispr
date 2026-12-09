// Package tools declares the functions Ghost Wispr gives to a voice.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// Function is one function a voice can call.
type Function struct {
	Name, Description string
	Parameters        json.RawMessage
	Writes            bool
}

// Call is one request from a voice to run a Function.
type Call struct {
	ID, Name       string
	Args           json.RawMessage
	SessionID      string
	Exchange       int
	At             time.Time
	Heard          string
	HeardFrom      time.Time
	HeardTo        time.Time
	act            string
	resolvedPerson string
}

// Status is a function call's outcome.
type Status string

const (
	StatusOK          Status = "ok"
	StatusError       Status = "error"
	StatusRefused     Status = "refused"
	StatusHeld        Status = "held"
	StatusUnreachable Status = "unreachable"
	StatusCancelled   Status = "cancelled"
)

// Result is what a function returns to its voice.
type Result struct {
	Output string
	Status Status
	// reason is why a write or message was not made, as its record row
	// keeps it: refusal text the function set wrote where it refused, an
	// error of its own, or remoteReason of a call to another service; never
	// text another service answered.
	reason string
}

// Config supplies the dependencies individual functions need. Logf, when
// set, is where the act runner logs its failures (a replay's redacted
// output); nil logs them at error on slog's default logger, as the unit
// does.
type Config struct {
	Records   Records
	Writer    Writer
	Agents    Agents
	Store     Store
	State     StateReader
	Summarize func(ctx context.Context, sessionID, transcript string) (string, error)
	// ProjectKeys returns the latest snapshot of Dispatch project keys.
	ProjectKeys func() []string
	Speak       Speaker
	GitHub      GitHub
	Clock       func() time.Time
	Logf        func(format string, args ...any)
}

// Records reads the Dispatch record.
type Records interface {
	Search(context.Context, string, int) ([]dispatch.SearchHit, error)
	Read(context.Context, string) (dispatch.Item, error)
	Issue(context.Context, string) (*dispatch.Issue, error)
	RoleHolders(context.Context, string) ([]dispatch.RoleHolder, error)
	People(context.Context, string) ([]dispatch.Person, error)
}

// Writer changes the Dispatch record.
type Writer interface {
	CreateIssue(context.Context, dispatch.NewIssue) (dispatch.Created, error)
	Comment(context.Context, string, string) (dispatch.Created, error)
	OpenAsk(context.Context, string, dispatch.NewAsk) (dispatch.Created, error)
	DeleteComment(context.Context, string) error
	RetractAsk(context.Context, string) error
	CloseIssue(context.Context, string, string) error
}

// Agents reaches the Pi's Envoy session and listener.
type Agents interface {
	ID() string
	Lookup(context.Context, string) (envoy.SessionInfo, error)
	Sessions(context.Context, string, string) ([]envoy.ListedSession, error)
	Role(context.Context, string) (envoy.RoleHolder, error)
	Send(context.Context, *envoy.SendRequest) (envoy.SendResult, error)
	Publish(context.Context, *envoy.PublishRequest) (envoy.PublishResult, error)
}

// Store reads and writes the local meeting record.
type Store interface {
	SegmentsBetween(string, time.Time, time.Time) ([]transcribe.Segment, error)
	PastMeetings(string, int) ([]storage.PastMeeting, error)
	AddVoiceItem(storage.VoiceItem) (int64, bool, error)
	SetVoiceItem(int64, *storage.VoiceItemUpdate) error
	SetVoiceItemText(int64, string) error
	VoiceItems(string) ([]storage.VoiceItem, error)
}

// WisprState is the state exposed by wispr_state.
type WisprState struct {
	Capture string
	Light   string
	Engine  string
}

// StateReader reads the capture, light, and voice-engine state.
type StateReader interface {
	State() WisprState
}

// Speaker reads one sentence to the room.
type Speaker interface {
	Say(context.Context, string) (monoclock.Stamp, error)
}

// GitHub reads one GitHub path through the airlock.
type GitHub interface {
	Get(context.Context, string, string) ([]byte, error)
}

// ActHooks lets the loop control a read-back act.
type ActHooks struct {
	Context          context.Context
	ErrorSound       func(sessionID, actID string)
	HoldVoiceAudio   func(bool)
	HoldCancelWindow func(bool) // holds model audio without marking room words as app speech
	OwnSpeech        func(text string)
	Tell             func(context.Context, string) error
	Timing           func(event, sessionID, actID string, at monoclock.Stamp)
}

type handler struct {
	function Function
	run      func(context.Context, *Call) Result
}

type runningCall struct {
	cancel    context.CancelFunc
	cancelled bool
	// session and act name the message a running send makes; act is empty
	// for a read.
	session, act string
}

// Set owns the voice functions and their active calls.
type Set struct {
	handlers map[string]handler

	mu           sync.Mutex
	hooks        ActHooks
	calls        map[string]*runningCall
	clock        func() time.Time
	actNumbers   map[string]int
	sending      int
	acts         []Act
	actHooks     map[string]ActHooks
	actCancelled map[string]bool
	activeAct    *runningAct
	actRunning   bool
	actAfter     func(time.Duration) <-chan time.Time
	actConfig    *Config
	// undone holds, by session and then act, the undo whose destructive call
	// took the act back, whatever its record says.
	undone map[string]map[string]string
}

// New returns the S1 read functions configured with their dependencies.
func New(cfg *Config) *Set {
	if cfg == nil {
		cfg = &Config{}
	}
	set := &Set{
		handlers: make(map[string]handler), calls: make(map[string]*runningCall),
		actNumbers: make(map[string]int), undone: make(map[string]map[string]string),
		actHooks: make(map[string]ActHooks), actCancelled: make(map[string]bool),
		actAfter:  time.After,
		clock:     cfg.Clock,
		actConfig: cfg,
	}
	if set.clock == nil {
		set.clock = time.Now
	}
	registerReadHandlers(set, cfg)
	registerTranscriptHandlers(set, cfg)
	registerStateHandler(set, cfg)
	registerAgentHandlers(set, cfg)
	registerActHandlers(set, cfg)
	return set
}

// Functions returns each declared function once, ordered by name.
func (s *Set) Functions() []Function {
	functions := make(map[string]Function, len(s.handlers))
	for _, handler := range s.handlers {
		function := handler.function
		if function.Name == "file_issue" && s.actConfig != nil {
			var keys []string
			if s.actConfig.ProjectKeys != nil {
				keys = s.actConfig.ProjectKeys()
			}
			function.Description += " " + projectKeyInstructions(keys)
		}
		if function.Name != "" {
			functions[function.Name] = function
		}
	}
	out := make([]Function, 0, len(functions))
	for _, function := range functions {
		out = append(out, function)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Run invokes the named function, or reports an unknown function to the voice.
//
//nolint:gocritic // hugeParam: K2 passes Call by value
func (s *Set) Run(ctx context.Context, call Call) Result {
	if err := ctx.Err(); err != nil {
		s.mu.Lock()
		handler, ok := s.handlers[call.Name]
		if ok && handler.function.Writes {
			call.act = s.nextAct(call.SessionID)
			result := s.recordRejected(&call, Result{Status: StatusCancelled})
			s.mu.Unlock()
			return result
		}
		s.mu.Unlock()
		return Result{Status: StatusCancelled}
	}

	var preparation *Result
	if call.Name == "ask_person" {
		s.mu.Lock()
		handler, ok := s.handlers[call.Name]
		if !ok || handler.run == nil {
			s.mu.Unlock()
			return Result{Status: StatusError}
		}
		if s.callInFlightLocked(call.ID) {
			result := s.refuseDuplicateLocked(&call, handler.function.Writes)
			s.mu.Unlock()
			return result
		}
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		running := &runningCall{cancel: cancel}
		s.calls[call.ID] = running
		s.mu.Unlock()

		person, result := s.resolveAskPerson(callCtx, &call)
		s.mu.Lock()
		owned := s.calls[call.ID] == running
		if owned {
			delete(s.calls, call.ID)
		}
		if !owned || running.cancelled || callCtx.Err() != nil {
			result = Result{Status: StatusCancelled}
		}
		if result.Status != StatusOK {
			preparation = &result
		} else {
			call.resolvedPerson = person
		}
	} else {
		s.mu.Lock()
	}
	handler, ok := s.handlers[call.Name]
	if !ok || handler.run == nil {
		s.mu.Unlock()
		return Result{Status: StatusError}
	}
	if preparation != nil && preparation.Status == StatusCancelled {
		call.act = s.nextAct(call.SessionID)
		result := s.recordRejected(&call, *preparation)
		s.mu.Unlock()
		return result
	}
	if s.callInFlightLocked(call.ID) {
		result := s.refuseDuplicateLocked(&call, handler.function.Writes)
		s.mu.Unlock()
		return result
	}
	if handler.function.Writes {
		call.act = s.nextAct(call.SessionID)
	}
	if preparation != nil {
		result := s.recordRejected(&call, *preparation)
		s.mu.Unlock()
		return result
	}
	// Admit held writes and record them under the same lock that allocates
	// their IDs, so concurrent calls enter the runner in allocation order.
	if handler.function.Writes && call.Name != "ask_agent" && call.Name != "tell_agent" {
		result := handler.run(ctx, &call)
		if result.Status != StatusHeld {
			result = s.recordRejected(&call, result)
		}
		if result.Status == StatusHeld && s.actConfig.Speak != nil {
			s.actHooks[call.ID] = s.hooks
			if !s.actRunning {
				s.actRunning = true
				go s.runActs()
			}
		}
		s.mu.Unlock()
		return result
	}
	callCtx, cancel := context.WithCancel(ctx)
	running := &runningCall{cancel: cancel, session: call.SessionID, act: call.act}
	s.calls[call.ID] = running
	s.mu.Unlock()

	defer func() {
		cancel()
		s.mu.Lock()
		if s.calls[call.ID] == running {
			delete(s.calls, call.ID)
		}
		s.mu.Unlock()
	}()
	result := handler.run(callCtx, &call)
	if callCtx.Err() != nil {
		return Result{Status: StatusCancelled}
	}
	return result
}

// callInFlightLocked includes a write while it waits for or speaks its read-back.
func (s *Set) callInFlightLocked(id string) bool {
	if _, ok := s.calls[id]; ok {
		return true
	}
	if _, ok := s.actHooks[id]; ok {
		return true
	}
	if s.activeAct != nil && s.activeAct.id == id {
		return true
	}
	for i := range s.acts {
		if s.acts[i].CallID == id {
			return true
		}
	}
	return false
}

// refuseDuplicateLocked leaves the original call's cancellation handle intact.
func (s *Set) refuseDuplicateLocked(call *Call, writes bool) Result {
	result := refusedResult("A function call with this ID is already running.")
	if writes {
		call.act = s.nextAct(call.SessionID)
		return s.recordRejected(call, result)
	}
	return result
}

// recordRejected retains attempts that did not reach the held-write queue,
// with the result's reason.
func (s *Set) recordRejected(call *Call, result Result) Result {
	if call.SessionID == "" || s.actConfig.Store == nil {
		return result
	}
	at := call.At
	if at.IsZero() {
		at = s.clock()
	}
	kind := "write"
	if call.Name == "ask_agent" || call.Name == "tell_agent" {
		kind = "message"
	}
	arguments := string(call.Args)
	_, inserted, err := s.actConfig.Store.AddVoiceItem(storage.VoiceItem{
		SessionID: call.SessionID, Exchange: call.Exchange, At: at, Kind: kind,
		Name: call.Name, Act: call.act, Status: string(result.Status), Reason: result.reason, Arguments: &arguments,
	})
	if err != nil {
		return errorResult(err)
	}
	if !inserted {
		return errorResult(errors.New("the refused write was not recorded"))
	}
	return result
}

// machineCode is a backend's error code the record keeps: Dispatch's codes
// are upper snake case (NOT_FOUND, PARENT_STATUS_CONFLICT).
var machineCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// remoteError is an error that call (such as "the Dispatch write") to
// another service returned. Its text is the error's own, for the voice; the
// record keeps remoteReason of it.
type remoteError struct {
	call string
	err  error
}

func (e *remoteError) Error() string { return e.err.Error() }
func (e *remoteError) Unwrap() error { return e.err }

// remote marks err as returned by call to another service; nil stays nil.
func remote(call string, err error) error {
	if err == nil {
		return nil
	}
	return &remoteError{call: call, err: err}
}

// remoteReason is what the record keeps of err, which call to another
// service returned. Of a Dispatch or Envoy answer it keeps a fixed
// description, the HTTP status, and the code when that is a machine code; of
// an error the Dispatch client defines, that error's fixed text; of any other
// failure only that call failed. A service's own text, and an HTTP client's
// error, can quote what the service answered or was sent, a credential among
// it, so none is kept.
func remoteReason(call string, err error) string {
	var refusal *dispatch.Refusal
	var answer *dispatch.APIError
	var listener *envoy.ListenerError
	switch {
	case errors.As(err, &refusal):
		return "Dispatch refused the write" + httpDetail(refusal.Status, refusal.Code)
	case errors.As(err, &answer):
		return "the Dispatch " + answer.Route + " request failed" + httpDetail(answer.Status, answer.Code)
	case errors.As(err, &listener):
		return "the Envoy request failed" + httpDetail(listener.Status, listener.Reason)
	case errors.Is(err, dispatch.ErrUnreachable):
		return "Dispatch did not answer"
	}
	for _, defined := range []error{dispatch.ErrAssigned, dispatch.ErrRecipientUnconfirmed, dispatch.ErrNoActor, dispatch.ErrBadIssueKey} {
		if errors.Is(err, defined) {
			return defined.Error()
		}
	}
	return call + " failed"
}

// actReason is what the record keeps of a held act's failure: remoteReason
// of an error a call to another service returned (each such call in
// executeAct and executeUndo is marked with remote), and the text of any
// other, which the function set wrote: a check of the act, or the voice
// record's own error.
func actReason(err error) string {
	var failed *remoteError
	if errors.As(err, &failed) {
		return remoteReason(failed.call, failed.err)
	}
	return err.Error()
}

func httpDetail(status int, code string) string {
	if machineCode.MatchString(code) {
		return fmt.Sprintf(" (HTTP %d, %s)", status, code)
	}
	return fmt.Sprintf(" (HTTP %d)", status)
}

// Heard reports a room word with its capture time to the active act.
func (s *Set) Heard(text string, spokenAt time.Time) {
	if !containsCancel(text) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.activeAct
	if a == nil || a.executing {
		return
	}
	if a.ended.IsZero() {
		a.pending = append(a.pending, spokenAt)
		return
	}
	if !spokenAt.Before(a.ended) && !spokenAt.After(a.ended.Add(10*time.Second)) {
		a.cancelled = true
		select {
		case a.wake <- struct{}{}:
		default:
		}
	}
}

// Busy reports whether an act is queued or active.
func (s *Set) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.actRunning
}

// Sending reports whether an Envoy send is awaiting its message record.
func (s *Set) Sending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sending > 0
}

// SetActHooks installs the loop hooks for the current exchange.
func (s *Set) SetActHooks(hooks ActHooks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks = hooks
}

// Cancel withdraws a function call or a write that has not run.
func (s *Set) Cancel(callID string) {
	s.mu.Lock()
	running := s.calls[callID]
	if running != nil {
		running.cancelled = true
	}
	if a := s.activeAct; a != nil && a.id == callID && !a.executing {
		a.cancelled = true
		select {
		case a.wake <- struct{}{}:
		default:
		}
	} else if _, ok := s.actHooks[callID]; ok {
		s.actCancelled[callID] = true
	}
	s.mu.Unlock()
	if running != nil {
		running.cancel()
	}
}
