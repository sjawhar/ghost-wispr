// Package tools declares the functions Ghost Wispr gives to a voice.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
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
	ID, Name  string
	Args      json.RawMessage
	SessionID string
	Exchange  int
	At        time.Time
	Heard     string
	HeardFrom time.Time
	HeardTo   time.Time
	// ReviewTurns is the caller's recent turns for a filing review. Nil uses
	// the room's current exchange and any stored project question.
	ReviewTurns []string
	// HeardNow is Heard with the room's words that came since the call; nil:
	// none came. HeardLater is what the room has said in later exchanges of
	// this recording and whether there is one, open or ended; nil: there is none.
	HeardNow       func() string
	HeardLater     func() (said string, followed bool)
	act            string
	rowID          int64
	undoClaim      string
	undoRefused    *Result
	resolvedPerson string
	admitted       *Act             // the Dispatch write or undo admitAct admitted, for runAct
	created        dispatch.Created // what runAct made, also when Dispatch did not confirm it
	unanswered     bool             // Dispatch can have made it: runAct sent it and got no answer
	filing         *filing          // the issue that this call files (filedAlready)

	// Record, when set, reads the rows of recorder session SessionID as the
	// caller would tell them: the voice loop first writes what its exchanges
	// hold and have not written, then reads in its queue of writes, as a wake
	// does before it tells the voice. It gives an error, not an empty record,
	// when ctx ends before the read. Unset, wispr_state reads Config.Store.
	Record func(context.Context) ([]storage.VoiceItem, error)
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
	// StatusUnknown is a write or undo stopped after its request was sent:
	// whether it was made is not known.
	StatusUnknown Status = "unknown"
)

// Result is what a function returns to its voice.
type Result struct {
	Output   string
	Status   Status
	repeated *filing
	// reason is why a write or message was not made, as its record row
	// keeps it: refusal text the function set wrote where it refused, an
	// error of its own, or remoteReason of a call to another service; never
	// text another service answered.
	reason string
}

// Config supplies the dependencies individual functions need. Logf, when
// set, is where a write's failures to update its record are logged (a
// replay's redacted output); nil logs them at error on slog's default
// logger, as the unit does.
type Config struct {
	Records   Records
	Writer    Writer
	Agents    Agents
	Store     Store
	State     StateReader
	Summarize func(ctx context.Context, sessionID, transcript string) (string, error)
	// ProjectKeys returns the latest snapshot of Dispatch project keys.
	ProjectKeys func() []string
	// NamesProject is asked before file_issue files: whether the room named
	// the project the voice chose. The voice's own instructions do not keep it
	// from choosing one. Only ProjectNamed files. With nil no issue is filed.
	NamesProject func(context.Context, *ProjectQuestion) (ProjectVerdict, error)
	GitHub       GitHub
	Clock        func() time.Time
	Logf         func(format string, args ...any)
	// KeepWrites lets a requested write finish after the speaker interrupts.
	KeepWrites bool
	// UndoLastWrite lets undo without an act name the last requested write.
	UndoLastWrite bool
	// Signature is the person's attribution line, when the voice acts for a person.
	Signature string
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
	DeleteComment(context.Context, string) error
	CloseIssue(context.Context, string, string) error
}

type roomWriter interface {
	Writer
	OpenAsk(context.Context, string, dispatch.NewAsk) (dispatch.Created, error)
	RetractAsk(context.Context, string) error
}

// ThreadWriter can resolve an ask reference or reply to a comment as a person.
type ThreadWriter interface {
	Writer
	ResolveComment(context.Context, *CommentTarget) error
	CommentThread(context.Context, *CommentTarget, string) (dispatch.Created, error)
}

type CommentTarget struct {
	Issue, Ask, ReplyTo, Title string
}

// WriteError is a write outcome interpreted from its transport's receipt.
type WriteError struct {
	Status  Status
	Message string
}

func (e *WriteError) Error() string { return e.Message }

// Agents sends a message to a session.
type Agents interface {
	Send(context.Context, *envoy.SendRequest) (envoy.SendResult, error)
}

// RoomAgents adds the Envoy directory and role operations.
type RoomAgents interface {
	Agents
	Lookup(context.Context, string) (envoy.SessionInfo, error)
	Sessions(context.Context, string, string) ([]envoy.ListedSession, error)
	Role(context.Context, string) (envoy.RoleHolder, error)
	Publish(context.Context, *envoy.PublishRequest) (envoy.PublishResult, error)
}

// PersonAgents adds the Dispatch directory used by a person.
type PersonAgents interface {
	Agents
	Find(context.Context, string) (matches, named []NamedAgent, err error)
	Resolve(context.Context, string) (NamedAgent, Result)
	Title(session string) string
}

type NamedAgent struct {
	Session string `json:"session"`
	Title   string `json:"title"`
	State   string `json:"state"`
	Active  string `json:"last_activity,omitempty"`
}

// Store records writes within a conversation.
type Store interface {
	AddVoiceItem(storage.VoiceItem) (int64, bool, error)
	SetVoiceItem(int64, *storage.VoiceItemUpdate) error
	VoiceItems(string) ([]storage.VoiceItem, error)
}

type meetingStore interface {
	Store
	SegmentsBetween(string, time.Time, time.Time) ([]transcribe.Segment, error)
	PastMeetings(string, int) ([]storage.PastMeeting, error)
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

// GitHub reads one GitHub path through the airlock.
type GitHub interface {
	Get(context.Context, string, string) ([]byte, error)
}

type handler struct {
	function Function
	run      func(context.Context, *Call) Result
}

type runningCall struct {
	cancel    context.CancelFunc
	cancelled bool
	keep      bool
	// session and act name the act a running write or send makes; act is
	// empty for a read. undoes is the act a running undo takes back.
	session, act, undoes string
}

// Set owns the voice functions and their active calls.
type Set struct {
	handlers map[string]handler

	mu         sync.Mutex
	calls      map[string]*runningCall
	clock      func() time.Time
	actNumbers map[string]int
	sending    int
	actConfig  *Config
	// undone holds, by session and then act, the undo whose destructive call
	// took the act back, whatever its record says.
	undone map[string]map[string]string

	// projectMu protects the project questions and filings. Take it after mu
	// when both are needed. Erasure takes only projectMu so it can run under
	// the voice loop's lock without waiting for act storage.
	projectMu sync.Mutex
	// asked holds, by session, the question whether the room means a project
	// (reviewProject), until a yes or, by its key, a filing of the same
	// issue, and then how often each question was sent.
	asked map[string]*projectAsk
	// filings holds, by issue, the call that files or has filed it.
	filings map[issueKey]*filing
}

// New declares the functions supported by the supplied dependencies.
func New(cfg *Config) *Set {
	if cfg == nil {
		cfg = &Config{}
	}
	set := &Set{
		handlers: make(map[string]handler), calls: make(map[string]*runningCall),
		actNumbers: make(map[string]int), undone: make(map[string]map[string]string),
		asked:     make(map[string]*projectAsk),
		filings:   make(map[issueKey]*filing),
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
	registerSent(set, cfg)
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
			_, person := s.actConfig.Writer.(ThreadWriter)
			function.Description += " " + projectKeyInstructions(keys, person)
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
	return s.endFiling(&call, s.runCall(ctx, &call))
}

// ForgetSession drops the session's project questions and duplicate-filing
// history. The loop cancels its old filing calls before forgetting them.
func (s *Set) ForgetSession(sessionID string) {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	delete(s.asked, sessionID)
	maps.DeleteFunc(s.filings, func(issue issueKey, _ *filing) bool {
		return issue.session == sessionID
	})
}

// Writes reports whether the named function makes an act.
func (s *Set) Writes(name string) bool { return s.handlers[name].function.Writes }

func (s *Set) runCall(ctx context.Context, call *Call) Result {
	h := s.handlers[call.Name]
	keep := h.function.Writes && s.actConfig.KeepWrites
	if keep {
		ctx = context.WithoutCancel(ctx)
		call.HeardNow, call.HeardLater = nil, nil
	}
	if err := ctx.Err(); err != nil {
		s.mu.Lock()
		handler, ok := s.handlers[call.Name]
		if ok && handler.function.Writes {
			call.act = s.nextAct(call.SessionID)
			result := s.recordRejected(call, Result{Status: StatusCancelled})
			s.mu.Unlock()
			return result
		}
		s.mu.Unlock()
		return Result{Status: StatusCancelled}
	}

	// What a call must wait for before it is admitted, off the lock.
	var prepare func(context.Context, *Call) Result
	switch call.Name {
	case "ask_person":
		prepare = s.resolveAskPerson
	case "file_issue":
		prepare = s.reviewProject
	}
	var preparation *Result
	if prepare != nil {
		s.mu.Lock()
		handler, ok := s.handlers[call.Name]
		if !ok || handler.run == nil {
			s.mu.Unlock()
			return Result{Status: StatusError}
		}
		if s.callInFlightLocked(call.ID) {
			result := s.refuseDuplicateLocked(call, handler.function.Writes)
			s.mu.Unlock()
			return result
		}
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		running := &runningCall{cancel: cancel, keep: keep}
		s.calls[call.ID] = running
		s.mu.Unlock()

		result := prepare(callCtx, call)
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
		result := s.recordRejected(call, *preparation)
		s.mu.Unlock()
		return result
	}
	if s.callInFlightLocked(call.ID) {
		result := s.refuseDuplicateLocked(call, handler.function.Writes)
		s.mu.Unlock()
		return result
	}
	if handler.function.Writes && call.act == "" {
		call.act = s.nextAct(call.SessionID)
	}
	if preparation != nil {
		result := s.recordRejected(call, *preparation)
		s.mu.Unlock()
		return result
	}
	// A Dispatch write or undo is checked, recorded and counted as running
	// under the lock that allocates its act id, so an undo always finds it.
	undoes := ""
	if handler.function.Writes && call.Name != "ask_agent" && call.Name != "tell_agent" {
		a, refused, ok := s.admitAct(ctx, call)
		if !ok {
			result := s.recordRejected(call, refused)
			s.mu.Unlock()
			return result
		}
		call.admitted = &a
		if a.Kind == "undo" {
			undoes = a.Target
		}
	}
	callCtx, cancel := context.WithCancel(ctx)
	running := &runningCall{cancel: cancel, session: call.SessionID, act: call.act, undoes: undoes, keep: keep}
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
	result := handler.run(callCtx, call)
	if callCtx.Err() != nil {
		return Result{Status: StatusCancelled}
	}
	return result
}

// callInFlightLocked reports whether a call with id runs, a write or undo
// among them.
func (s *Set) callInFlightLocked(id string) bool {
	_, ok := s.calls[id]
	return ok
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

// recordRejected retains write and message attempts that were not made, with
// the result's reason.
func (s *Set) recordRejected(call *Call, result Result) Result {
	if call.SessionID == "" || s.actConfig.Store == nil {
		return result
	}
	update := storage.VoiceItemUpdate{Status: string(result.Status), Reason: result.reason}
	if f := result.repeated; call.rowID != 0 && f != nil {
		update.Target, update.Link = f.act, f.created.Link
	}
	var err error
	if call.rowID != 0 {
		err = s.actConfig.Store.SetVoiceItem(call.rowID, &update)
	} else {
		_, err = s.addActRow(call, &update)
	}
	if err != nil {
		return errorResult(err)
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

// actReason is what the record keeps of an admitted act's failure: remoteReason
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

// Sending reports whether an Envoy send is awaiting its message record.
func (s *Set) Sending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sending > 0
}

// Cancel withdraws a running function call: a write or undo not yet sent is
// not made.
func (s *Set) Cancel(callID string) {
	s.mu.Lock()
	running := s.calls[callID]
	if running != nil && running.keep {
		running = nil
	}
	if running != nil {
		running.cancelled = true
	}
	s.mu.Unlock()
	if running != nil {
		running.cancel()
	}
}
