package tools

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// Act is a Dispatch write or undo the room asked for.
type Act struct {
	ID, Kind, Target, For, Body, SessionID string
	Exchange                               int
	RowID                                  int64
	Project, Title, Parent, Requester      string
	At                                     time.Time
	// Meeting is the meeting whose notes put_notes puts on Target, or whose
	// item file_item files; Item is that item. meetingStart is that
	// meeting's start, which dates the act's text, in zone, the office's
	// time zone when the act was admitted.
	Meeting      string
	Item         int64
	meetingStart time.Time
	zone         *time.Location
	// sent says its request to Dispatch or Envoy went out: stopped after
	// that, whether it was made is not known.
	sent bool
	// note tells the voice what a write that succeeded will still do.
	note string
}

type actArgs struct {
	Project   string `json:"project"`
	Title     string `json:"title"`
	Parent    string `json:"parent"`
	Issue     string `json:"issue"`
	Body      string `json:"body"`
	Person    string `json:"person"`
	Question  string `json:"question"`
	Act       string `json:"act"`
	Requester string `json:"requester"`
	Meeting   string `json:"meeting"`
	Item      int64  `json:"item"`
}

// WriteControlGuidance says what the voice asks before a requested write, and
// what it says once the write is done: only that it was refused or failed.
const WriteControlGuidance = "Ask only for missing or ambiguous required information. If a write or undo is refused or fails, tell the room in one sentence that it was not done, and why. If it succeeds, say nothing about it."

// WriteGuidance tells the backend how to start a requested write.
const WriteGuidance = "When a requested Dispatch write or undo has all required information, call the write function without asking for confirmation; do not repeat the content. " + WriteControlGuidance

func registerActHandlers(s *Set, cfg *Config) {
	if cfg.Writer != nil {
		definitions := []struct{ name, description, properties, required string }{
			{"file_issue", "File an unassigned issue in a project. Supply requester only when the room identified the person who asked.", `"project":{"type":"string"},"title":{"type":"string"},"body":{"type":"string"},"parent":{"type":"string"},"requester":{"type":"string"}`, `"project","title","body"`},
			{"comment", "Write a comment on an issue. Supply requester only when the room identified the person who asked.", `"issue":{"type":"string"},"body":{"type":"string"},"requester":{"type":"string"}`, `"issue","body"`},
			{"ask_person", "Open an ask for a person on an issue. Give the person's name as said in the room, or their email. If the match is missing or ambiguous, ask the room to clarify. Supply requester only when known.", `"issue":{"type":"string"},"person":{"type":"string","description":"The person's name as said in the room, or their email"},"question":{"type":"string"},"requester":{"type":"string"}`, `"issue","person","question"`},
		}
		if cfg.Meetings != nil {
			definitions = append(definitions,
				struct{ name, description, properties, required string }{"put_notes", "Put a meeting's notes on an issue as the document meeting-YYYY-MM-DD: the version the meeting's notes run has made or makes next, and each new version of them. Give meeting only for an earlier meeting: its id, or the id past_meetings gives. Supply requester only when known.", `"issue":{"type":"string"},"meeting":{"type":"string"},"requester":{"type":"string"}`, `"issue"`},
				struct{ name, description, properties, required string }{"file_item", "File one issue for one item of this meeting, for its owner, with no assignee: an action item whose owner said yes and that has a date, or an open question with who finds out. It goes under this meeting's issue unless parent names another, or in project when the meeting names no issue. Call it once for each item the room asks to file. Supply requester only when known.", `"item":{"type":"integer"},"parent":{"type":"string"},"project":{"type":"string"},"requester":{"type":"string"}`, `"item"`},
			)
		}
		// Each prepare reads what its write needs before the write is
		// admitted, outside the function set's lock.
		prepare := map[string]func(context.Context, *Call) Result{"ask_person": s.resolveAskPerson, "put_notes": s.prepareNotes, "file_item": s.prepareItem}
		for _, d := range definitions {
			s.handlers[d.name] = handler{function: Function{Name: d.name, Description: d.description + " " + WriteGuidance, Parameters: json.RawMessage(`{"type":"object","properties":{` + d.properties + `},"required":[` + d.required + `],"additionalProperties":false}`), Writes: true}, prepare: prepare[d.name], run: s.runAct}
		}
	}
	if cfg.Writer != nil || cfg.Agents != nil {
		s.handlers["undo"] = handler{function: Function{Name: "undo", Description: "Take back an act from this recorder session. Supply requester only when known. " + WriteGuidance, Parameters: json.RawMessage(`{"type":"object","properties":{"act":{"type":"string"},"requester":{"type":"string"}},"required":["act"],"additionalProperties":false}`), Writes: true}, run: s.runAct}
	}
}

func (s *Set) resolveAskPerson(ctx context.Context, c *Call) Result {
	var args actArgs
	if decodeArgs(c, &args) != nil || c.SessionID == "" {
		return refusedResult("A recorder session and valid arguments are required.")
	}
	person := strings.TrimSpace(args.Person)
	if strings.TrimSpace(args.Issue) == "" || strings.TrimSpace(args.Question) == "" || person == "" {
		return refusedResult("An issue, person and question are required.")
	}
	if strings.Contains(person, "@") {
		address, err := mail.ParseAddress(person)
		if err != nil || address.Address != person {
			return refusedResult("Give the person's name or email.")
		}
	}
	if s.actConfig.Records == nil {
		return errorResult(errors.New("the people directory is unavailable"))
	}
	matches, err := s.actConfig.Records.People(ctx, person)
	if err != nil {
		return resultFromError("the Dispatch people request", err)
	}
	if strings.Contains(person, "@") {
		exact := matches[:0]
		for _, match := range matches {
			if strings.EqualFold(match.Email, person) {
				exact = append(exact, match)
			}
		}
		matches = exact
	}
	if len(matches) != 1 {
		if matches == nil {
			matches = []dispatch.Person{}
		}
		message := "No person matched. Ask the room who they mean."
		if len(matches) > 1 {
			message = "Several people matched. Ask the room who they mean."
		}
		result := jsonResult(struct {
			Error      string            `json:"error"`
			Candidates []dispatch.Person `json:"candidates"`
		}{message, matches})
		result.Status = StatusRefused
		result.reason = message
		return result
	}
	address, err := mail.ParseAddress(matches[0].Email)
	if err != nil || address.Address != matches[0].Email || !strings.Contains(matches[0].Email, "@") {
		return errorResult(errors.New("the matched person has no valid email"))
	}
	c.resolvedPerson = matches[0].Email
	return Result{Status: StatusOK}
}

// admitAct checks the write or undo c asks for and records it, held while
// it runs. ok is false, with the refusal, when it is not admitted. s.mu is
// held.
func (s *Set) admitAct(ctx context.Context, c *Call) (a Act, refusal Result, ok bool) {
	var args actArgs
	if decodeArgs(c, &args) != nil || c.SessionID == "" {
		return Act{}, refusedResult("A recorder session and valid arguments are required."), false
	}
	a = Act{ID: c.act, Kind: c.Name, SessionID: c.SessionID, Exchange: c.Exchange, Body: strings.TrimSpace(args.Body), For: strings.TrimSpace(args.Person), Project: strings.TrimSpace(args.Project), Title: strings.TrimSpace(args.Title), Parent: strings.TrimSpace(args.Parent), Requester: strings.TrimSpace(args.Requester), At: c.At, zone: s.zone()}
	if a.At.IsZero() {
		a.At = s.clock()
	}
	switch a.Kind {
	case "file_issue":
		if a.Project == "" || a.Title == "" || a.Body == "" {
			return Act{}, refusedResult("A project key, title and body are required."), false
		}
		key, refused := s.projectOf(a.Project, args.Project)
		if refused != "" {
			return Act{}, refusedResult(refused), false
		}
		a.Project, a.Target = key, key
	case "file_item":
		if refusal, ok := s.admitItem(c, &a, &args); !ok {
			return Act{}, refusal, false
		}
	case "comment":
		a.Target = strings.TrimSpace(args.Issue)
		if a.Target == "" || a.Body == "" {
			return Act{}, refusedResult("An issue and body are required."), false
		}
	case "ask_person":
		a.Target = strings.TrimSpace(args.Issue)
		a.Body = strings.TrimSpace(args.Question)
		a.For = c.resolvedPerson
	case "put_notes":
		key, err := dispatch.NormalizeIssueKey(args.Issue)
		if err != nil {
			return Act{}, refusedResult("An issue key is required."), false
		}
		a.Target, a.Meeting, a.meetingStart = key, c.meeting.ID, c.meeting.StartAt
	case "undo":
		a.Target = strings.TrimSpace(args.Act)
		if _, err := s.undoTarget(a.SessionID, a.Target, s.liveActsLocked(a.SessionID, a.ID)); err != nil {
			var refused *undoRefusal
			if errors.As(err, &refused) {
				return Act{}, refused.result(), false
			}
			return Act{}, refusedResult(err.Error()), false
		}
	}
	if s.actConfig.Store == nil {
		return Act{}, errorResult(errors.New("the voice record is unavailable; nothing was written")), false
	}
	if err := ctx.Err(); err != nil {
		return Act{}, Result{Status: StatusCancelled}, false
	}
	text := ""
	if a.Kind != "put_notes" && a.Kind != "undo" {
		text = actText(&a, a.Body)
	}
	arguments := string(c.Args)
	id, inserted, err := s.actConfig.Store.AddVoiceItem(storage.VoiceItem{SessionID: a.SessionID, Exchange: a.Exchange, At: a.At, Kind: "write", Name: a.Kind, Act: a.ID, Status: string(StatusHeld), Target: a.Target, Text: text, Arguments: &arguments})
	if err != nil {
		return Act{}, errorResult(err), false
	}
	if !inserted {
		return Act{}, errorResult(errors.New("the held write was not recorded")), false
	}
	a.RowID = id
	if a.Kind == "file_item" {
		s.filing[a.Item] = a.ID
	}
	return a, Result{}, true
}

// projectOf is the current project key project names, or why it names
// none. Without a snapshot of the keys, the key goes as the room gave it
// (raw), for Dispatch to check.
func (s *Set) projectOf(project, raw string) (key, refused string) {
	var keys []string
	if s.actConfig.ProjectKeys != nil {
		keys = s.actConfig.ProjectKeys()
	}
	if len(keys) == 0 {
		project = raw
	}
	key, found := projectKey(project, keys)
	if !found {
		return "", "The project does not match exactly one current project key. Ask the room which project key they mean."
	}
	return key, ""
}

// prepareItem reads the meeting and the item a file_item call files, before
// the call is admitted. It first sends again the item's filings whose answer
// was lost (recoverFilings). A filing the meeting record did not keep it
// records again: a key Dispatch filed the item as, or that undo closed it,
// as Set.filed holds it, or, after a restart, the voice record
// (recordedFilings).
func (s *Set) prepareItem(ctx context.Context, c *Call) Result {
	var args actArgs
	if decodeArgs(c, &args) != nil || c.SessionID == "" {
		return refusedResult("A recorder session and valid arguments are required.")
	}
	m, refusal, ok := s.callMeeting(ctx, c)
	if !ok {
		return refusal
	}
	it, refusal, ok := s.meetingItemOf(ctx, &m, args.Item)
	if !ok {
		return refusal
	}
	if err := s.recoverFilings(ctx, it.ID); err != nil {
		return resultFromError("the voice record read", err)
	}
	s.mu.Lock()
	key, known := s.filed[it.ID]
	s.mu.Unlock()
	if !known {
		filings, err := s.recordedFilings(m.SessionIDs)
		if err != nil {
			return resultFromError("the voice record read", err)
		}
		if key, known = filings[it.ID]; known {
			s.mu.Lock()
			if filed, set := s.filed[it.ID]; set {
				key = filed
			} else {
				s.filed[it.ID] = key
			}
			s.mu.Unlock()
		}
	}
	switch {
	case !known || key == it.FiledKey:
	case key == "":
		if err := s.actConfig.Meetings.UnmarkFiled(ctx, it.ID, it.FiledKey); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return errorResult(fmt.Errorf("undo closed %s, but the meeting record still holds item %d filed as it: %w", it.FiledKey, it.ID, err))
		}
	default:
		if err := s.actConfig.Meetings.MarkFiled(ctx, it.ID, key); err != nil {
			s.logError("voice: recording a filed item", "", err)
		}
	}
	c.meeting, c.item = &m, &it
	return Result{Status: StatusOK}
}

func (s *Set) prepareNotes(ctx context.Context, c *Call) Result {
	var args actArgs
	if decodeArgs(c, &args) != nil || c.SessionID == "" {
		return refusedResult("A recorder session and valid arguments are required.")
	}
	m, refusal, ok := s.notesMeeting(ctx, c.SessionID, args.Meeting)
	if !ok {
		return refusal
	}
	c.meeting = &m
	return Result{Status: StatusOK}
}

// admitItem checks a file_item call and fills a from the meeting's item
// prepareItem read: its text is the title, its owner and date the body, and
// it goes under the meeting's first issue, the parent the room named, or in
// the project it named. Only an item whose owner took it is filed: an
// action item settled in the wrap-up, or an open question with who finds
// out. A filing since the read, which Set.filed holds, counts over the
// read's. s.mu is held.
func (s *Set) admitItem(c *Call, a *Act, args *actArgs) (Result, bool) {
	m, it := c.meeting, c.item
	filedKey := it.FiledKey
	if key, known := s.filed[it.ID]; known {
		filedKey = key
	}
	switch {
	case filedKey != "":
		return refusedResult(fmt.Sprintf("Item %d is filed already, as %s.", it.ID, filedKey)), false
	case s.filing[it.ID] != "":
		return refusedResult(fmt.Sprintf("Item %d is being filed now, by act %s.", it.ID, s.filing[it.ID])), false
	case it.Kind == storage.ItemDecision:
		return refusedResult(fmt.Sprintf("Item %d is a decision, not work to file.", it.ID)), false
	case it.Kind == storage.ItemAction && it.SettledAt == nil:
		return refusedResult(fmt.Sprintf("Item %d is not settled: its owner has not said yes to it with a date. Ask its owner \"Yours?\" and \"By when?\" first.", it.ID)), false
	case it.Kind == storage.ItemQuestion && it.Owner == "":
		return refusedResult(fmt.Sprintf("Nobody finds out item %d yet. Ask the room who finds out.", it.ID)), false
	}
	if a.Parent == "" && len(m.Issues) > 0 {
		a.Parent = m.Issues[0].Key
	}
	if a.Parent != "" {
		parent, err := dispatch.NormalizeIssueKey(a.Parent)
		if err != nil {
			return refusedResult(a.Parent + " is no issue key. Ask the room which issue to file it under."), false
		}
		a.Parent = parent
		a.Project, _, _ = strings.Cut(parent, "-")
	} else {
		if a.Project == "" {
			return refusedResult("This meeting names no issue to file under. Ask the room which issue or project to file it in."), false
		}
		key, refused := s.projectOf(a.Project, args.Project)
		if refused != "" {
			return refusedResult(refused), false
		}
		a.Project = key
	}
	a.Target, a.Title, a.Body = a.Project, it.Text, itemBody(it, storage.MeetingDay(m.StartAt, a.zone))
	a.Meeting, a.Item, a.meetingStart = m.ID, it.ID, m.StartAt
	return Result{}, true
}

func itemBody(it *storage.Item, meetingDate string) string {
	if it.Kind == storage.ItemQuestion {
		body := "Open question from the meeting of " + meetingDate + ". " + it.Owner + " finds out."
		if it.Due != "" {
			body += "\nDue: " + it.Due + "."
		}
		return body
	}
	return "Action item from the meeting of " + meetingDate + ".\nOwner: " + it.Owner + ", who said yes to it in the meeting.\nDue: " + it.Due + "."
}

// notesMeeting is the meeting whose notes put_notes puts on an issue: the
// meeting of recording session sessionID, or the one meeting names, by its
// id or by a session of it (past_meetings gives session ids).
func (s *Set) notesMeeting(ctx context.Context, sessionID, meeting string) (storage.Meeting, Result, bool) {
	meeting = strings.TrimSpace(meeting)
	if meeting == "" {
		return s.callMeeting(ctx, &Call{SessionID: sessionID})
	}
	var m storage.Meeting
	var err error
	if strings.HasPrefix(meeting, "meeting-") {
		m, err = s.actConfig.Meetings.Meeting(ctx, meeting)
	} else {
		m, err = s.actConfig.Meetings.MeetingForSession(ctx, meeting)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return storage.Meeting{}, refusedResult("No meeting is " + meeting + ". Find the meeting with past_meetings, or ask the room which meeting they mean."), false
	}
	if err != nil {
		return storage.Meeting{}, resultFromError("the meeting read", err), false
	}
	return m, Result{}, true
}

// runAct makes the write or undo c's call admitted, at once, and tells the
// voice its outcome. A call cancelled before the write is sent makes
// nothing: a pause, a light hold, a press of the Jabra's Mute button or the
// voice turned off closes the conversation, which cancels it. A call
// cancelled after its request went out may have been made: its row reads
// unknown, and undo says so.
func (s *Set) runAct(ctx context.Context, c *Call) Result {
	a := c.admitted
	if a == nil {
		return errorResult(errors.New("the write was not admitted"))
	}
	if a.Kind == "file_item" {
		defer func() {
			s.mu.Lock()
			delete(s.filing, a.Item)
			s.mu.Unlock()
		}()
	}
	created, err := dispatch.Created{}, ctx.Err()
	if err == nil {
		created, err = s.executeAct(ctx, a)
	}
	var made *madeError
	if errors.As(err, &made) {
		s.setActRow(a, string(StatusOK), created.Link, made.Error())
		return Result{Status: StatusError, Output: errorOutput(err), reason: made.Error()}
	}
	if err != nil && ctx.Err() != nil && created.Link == "" {
		if a.sent {
			s.setActRow(a, string(StatusUnknown), "", "stopped after its request was sent")
			return Result{Status: StatusCancelled}
		}
		reason := "paused"
		s.mu.Lock()
		if running := s.calls[c.ID]; running != nil && running.cancelled {
			reason = ""
		}
		s.mu.Unlock()
		s.setActRow(a, string(StatusCancelled), "", reason)
		return Result{Status: StatusCancelled}
	}
	if err != nil {
		// The voice is told the error, and of another service's answer its
		// code, as they came; the record keeps only actReason, as another
		// service's text can echo what it was sent. An error of the function
		// set's own, such as the meeting record's, is no refusal of Dispatch's.
		message := err.Error()
		var failed *remoteError
		if errors.As(err, &failed) {
			code := err.Error()
			var refusal *dispatch.Refusal
			if errors.As(err, &refusal) && refusal.Code != "" {
				code = refusal.Code
			}
			message = "Dispatch refused the write: " + code
			if created.Link != "" {
				message = "Dispatch created " + created.Link + " but the write was not confirmed: " + code
			}
		}
		result := Result{Status: StatusError, Output: errorOutput(errors.New(message)), reason: actReason(err)}
		s.setActRow(a, string(StatusError), created.Link, result.reason)
		return result
	}
	s.setActRow(a, string(StatusOK), created.Link, "")
	key := created.Key
	if key == "" {
		key = a.Target
	}
	if a.Kind != "undo" {
		s.nameWrittenIssue(ctx, a.SessionID, key, a.ID)
	}
	waitsOn := ""
	if a.Kind == "ask_person" {
		waitsOn = a.For
	}
	return jsonResult(struct {
		Act     string `json:"act"`
		Key     string `json:"key"`
		Link    string `json:"link,omitempty"`
		WaitsOn string `json:"waits_on,omitempty"`
		Note    string `json:"note,omitempty"`
	}{a.ID, key, created.Link, waitsOn, a.note})
}

func (s *Set) setActRow(a *Act, status, link, note string) {
	s.setRow(a.RowID, a.ID, &storage.VoiceItemUpdate{Status: status, Link: link, Reason: note})
}

// logError logs msg, of act when it names one, with err: through
// Config.Logf when it is set, else at error on slog's default logger.
func (s *Set) logError(msg, act string, err error) {
	switch {
	case s.actConfig.Logf != nil && act != "":
		s.actConfig.Logf("%s (act %s): %v", msg, act, err)
	case s.actConfig.Logf != nil:
		s.actConfig.Logf("%s: %v", msg, err)
	case act != "":
		slog.Error(msg, "act", act, "error", err)
	default:
		slog.Error(msg, "error", err)
	}
}

// liveActs is what the function set knows now of a session's acts, which a
// record update that failed cannot leave stale.
type liveActs struct {
	running map[string]bool   // each act running or sending
	undoing map[string]string // by act, the undo running that takes it back
	undone  map[string]string // by act, the undo whose destructive call took it back
}

// liveActsLocked reads session's live acts other than self, with s.mu held.
func (s *Set) liveActsLocked(session, self string) liveActs {
	live := liveActs{running: make(map[string]bool), undoing: make(map[string]string), undone: maps.Clone(s.undone[session])}
	for _, call := range s.calls {
		if call.session != session || call.act == "" || call.act == self {
			continue
		}
		live.running[call.act] = true
		if _, found := live.undoing[call.undoes]; call.undoes != "" && !found {
			live.undoing[call.undoes] = call.act
		}
	}
	return live
}

// markUndone records that undo took back act with its destructive call.
func (s *Set) markUndone(session, act, undo string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.undone[session] == nil {
		s.undone[session] = make(map[string]string)
	}
	s.undone[session][act] = undo
}

// undoRefusal says why undo cannot take back the act it names, and lists the
// acts it can, so the voice can pick one or ask the room.
type undoRefusal struct {
	reason   string
	undoable []undoCandidate
}

func (r *undoRefusal) Error() string { return r.reason }

func (r *undoRefusal) result() Result {
	message := r.reason + " No act in this recorder session can be undone."
	if len(r.undoable) != 0 {
		message = r.reason + " Undo can take back the acts in undoable, newest first. Call undo with the one the room means, or ask the room which one."
	}
	result := jsonResult(struct {
		Error    string          `json:"error"`
		Undoable []undoCandidate `json:"undoable"`
	}{message, r.undoable})
	result.Status = StatusRefused
	result.reason = message
	return result
}

// undoCandidate is an act undo can take back: its kind is the function that
// made it, and its excerpt the start of what it wrote or sent.
type undoCandidate struct {
	Act     string `json:"act"`
	Kind    string `json:"kind"`
	Target  string `json:"target"`
	Excerpt string `json:"excerpt"`
}

// undoTarget returns the row of act id that undo takes back. For an act undo
// cannot take back, the error is an *undoRefusal. live holds the session's
// acts other than the undo that asks.
func (s *Set) undoTarget(session, id string, live liveActs) (storage.VoiceItem, error) {
	if s.actConfig.Store == nil {
		return storage.VoiceItem{}, errors.New("the voice record is unavailable; nothing was undone")
	}
	rows, err := s.actConfig.Store.VoiceItems(session)
	if err != nil {
		return storage.VoiceItem{}, err
	}
	// undone holds, by the act it took back, each undo the record shows done.
	undone := make(map[string]string)
	for i := range rows {
		row := &rows[i]
		if _, found := undone[row.Target]; row.SessionID == session && row.Kind == "write" && row.Name == "undo" && row.Status == string(StatusOK) && !found {
			undone[row.Target] = row.Act
		}
	}
	reason := "No act was named."
	if id != "" {
		reason = "This recorder session has no act " + id + "."
		for i := range rows {
			row := &rows[i]
			if row.SessionID != session || row.Act != id {
				continue
			}
			if reason = s.undoBlock(row, undone, live); reason == "" {
				return *row, nil
			}
		}
	}
	undoable := []undoCandidate{}
	for i := len(rows) - 1; i >= 0; i-- {
		row := &rows[i]
		if row.SessionID == session && row.Act != "" && s.undoBlock(row, undone, live) == "" {
			undoable = append(undoable, undoCandidate{Act: row.Act, Kind: row.Name, Target: row.Target, Excerpt: undoExcerpt(row.Text)})
		}
	}
	return storage.VoiceItem{}, &undoRefusal{reason: reason, undoable: undoable}
}

// undoBlock says why undo cannot take back row's act, or is empty when it
// can. undone holds the undos the record shows done, by the act each took
// back. A held row blocks only while its act is live: a row left held by a
// record update that failed reserves nothing.
func (s *Set) undoBlock(row *storage.VoiceItem, undone map[string]string, live liveActs) string {
	act := "Act " + row.Act
	done := "written"
	if row.Kind == "message" {
		done = "sent"
	}
	switch row.Status {
	case string(StatusOK):
	case string(StatusHeld):
		if live.running[row.Act] {
			return act + " is not finished yet."
		}
		return act + " has no recorded outcome, so undo cannot take it back."
	case string(StatusCancelled):
		if row.Reason == "paused" {
			return act + " stopped when Wispr paused, before it finished."
		}
		return act + " was cancelled, so nothing was " + done + "."
	case string(StatusUnknown):
		check := ""
		if row.Name != "undo" && row.Target != "" {
			check = " Check " + row.Target + " in Dispatch."
		}
		return act + " stopped after its request was sent, so Wispr cannot tell whether it was " + done + ", and undo cannot take it back." + check
	case string(StatusRefused):
		return act + " was refused, so nothing was " + done + "."
	default:
		if row.Link != "" {
			return act + " was not confirmed, so undo cannot take it back."
		}
		return act + " failed."
	}
	if undo, found := undone[row.Act]; found {
		return act + " was already undone by " + undo + "."
	}
	if undo, found := live.undone[row.Act]; found {
		return act + " was already undone by " + undo + "."
	}
	if undo, found := live.undoing[row.Act]; found {
		return act + " is already being undone by " + undo + "."
	}
	switch {
	case row.Kind == "message" && s.actConfig.Agents == nil:
		return act + " is an agent message, and agent messages are unavailable."
	case row.Kind == "message" && (row.EventID == "" || row.Target == ""):
		return act + " has no Envoy event in the record, so undo cannot withdraw it."
	case row.Kind == "message":
		return ""
	case row.Kind != "write" || !slices.Contains([]string{"file_issue", "file_item", "comment", "put_notes", "ask_person"}, row.Name):
		return "Undo does not take back act " + row.Act + ": it is of kind " + row.Name + "."
	case s.actConfig.Writer == nil:
		return act + " is a Dispatch write, and Dispatch writes are unavailable."
	case row.Name == "put_notes" && s.actConfig.Meetings == nil:
		return act + " asked for a meeting's notes, and the meeting record is unavailable."
	case row.Name == "put_notes":
		return ""
	case row.Link == "":
		return act + " has no Dispatch link in the record, so undo cannot take it back."
	}
	return ""
}

// undoExcerpt is the start of text's first paragraph, which holds what an act
// wrote or sent: at most 80 characters, cut at a space.
func undoExcerpt(text string) string {
	first, _, _ := strings.Cut(text, "\n\n")
	excerpt := []rune(strings.Join(strings.Fields(first), " "))
	if len(excerpt) <= 80 {
		return string(excerpt)
	}
	cut := string(excerpt[:80])
	if i := strings.LastIndexByte(cut, ' '); i > 0 && excerpt[80] != ' ' {
		cut = cut[:i]
	}
	return cut + "…"
}

// attribution is the line a's text ends with, dated by its meeting's start
// for an act of a meeting's items or notes, else by its recording session's
// start, each on its day in the office.
func attribution(a *Act) string {
	date := a.meetingStart
	if date.IsZero() {
		date = a.At
		if started, err := time.Parse("20060102150405", a.SessionID); err == nil {
			date = started
		}
	}
	return dispatch.Attribution(a.Requester, storage.MeetingDay(date, a.zone))
}

func actText(a *Act, body string) string {
	if a.Kind == "ask_person" {
		body = a.For + ": " + body
	}
	return body + "\n\n" + attribution(a)
}

// filingStore is the meeting store's claim on an item for filing, which the
// follow-up of a meeting's items takes too, so the two never both file an
// item, and its record of each filing the voice sent until Dispatch's answer
// to it is recorded (storage.SQLiteStore.ClaimFiling, BeginVoiceFiling):
// while a filing has no recorded answer, no other claim is taken.
type filingStore interface {
	ClaimFiling(ctx context.Context, itemID int64, token string, at time.Time) (bool, error)
	ReleaseFiling(ctx context.Context, itemID int64, token string) error
	BeginVoiceFiling(ctx context.Context, f *storage.VoiceFiling) error
	VoiceFilings(ctx context.Context) ([]storage.VoiceFiling, error)
	EndVoiceFiling(ctx context.Context, voiceItem int64) error
}

// filingToken is the claim of the file_item act of voice record row row. Act
// ids start again in each session and at each start of the unit; the
// record's row ids are never reused.
func filingToken(row int64) string { return "voice:" + strconv.FormatInt(row, 10) }

// writeKey is the Idempotency-Key of request n of act a, from its voice
// record row, its session and its time, so no other request gets it: a
// request changed after Dispatch refused the one before goes as the next n,
// since Dispatch refuses a changed request under a key it holds.
func writeKey(a *Act, n int) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, fmt.Appendf(nil, "ghost-wispr voice write %s %d %d %d", a.SessionID, a.RowID, a.At.UnixNano(), n)).String()
}

// executeAct makes admitted write a. Each error a call to another service
// returns is marked with remote, so the record keeps only its remoteReason
// (actReason). A file_item's request is kept, as it goes, before it is sent
// (BeginVoiceFiling), so one whose answer is lost is sent again exactly
// (RecoverFilings).
func (s *Set) executeAct(ctx context.Context, a *Act) (dispatch.Created, error) {
	cfg := s.actConfig
	switch a.Kind {
	case "undo":
		return s.executeUndo(ctx, a)
	case "put_notes":
		return s.putNotes(ctx, a)
	}
	body := actText(a, a.Body)
	if err := cfg.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: body}); err != nil {
		return dispatch.Created{}, err
	}
	var n dispatch.NewIssue
	var filing storage.VoiceFiling
	if a.Kind == "file_issue" || a.Kind == "file_item" {
		n = dispatch.NewIssue{Project: a.Project, Title: a.Title, Parent: a.Parent, Body: body}
		filing = storage.VoiceFiling{VoiceItem: a.RowID, ItemID: a.Item, IdempotencyKey: writeKey(a, 1), Project: n.Project, Title: n.Title, Parent: n.Parent, Body: n.Body}
	}
	filings, files := cfg.Meetings.(filingStore)
	files = files && a.Kind == "file_item"
	if files {
		claimed, err := filings.ClaimFiling(ctx, a.Item, filingToken(a.RowID), s.clock())
		if err != nil {
			return dispatch.Created{}, err
		}
		if !claimed {
			return dispatch.Created{}, fmt.Errorf("item %d is being filed now, by Ghost Wispr's follow-up of the meeting or by an earlier filing Dispatch has not answered", a.Item)
		}
		if err := filings.BeginVoiceFiling(ctx, &filing); err != nil {
			if err := filings.ReleaseFiling(context.WithoutCancel(ctx), a.Item, filingToken(a.RowID)); err != nil {
				s.logError("voice: releasing an item's filing claim", a.ID, err)
			}
			return dispatch.Created{}, err
		}
	}
	a.sent = true
	switch a.Kind {
	case "file_issue", "file_item":
		created, err := cfg.Writer.CreateIssue(dispatch.WithIdempotencyKey(ctx, filing.IdempotencyKey), n)
		if files && created.Key == "" && nothingMade(err, false) {
			s.forgetFiling(ctx, filings, &filing, a.ID)
		}
		// An item goes under its meeting's issue or nowhere, so only an
		// issue the room asked for goes without the parent Dispatch refused.
		if errors.Is(err, dispatch.ErrParentRefused) && a.Kind == "file_issue" && n.Parent != "" {
			n.Body = a.Body + "\n\nRequested parent: " + n.Parent + "\n\n" + attribution(a)
			n.Parent = ""
			if err := cfg.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: n.Body}); err != nil {
				return dispatch.Created{}, err
			}
			created, err = cfg.Writer.CreateIssue(dispatch.WithIdempotencyKey(ctx, writeKey(a, 2)), n)
		}
		if a.Kind == "file_item" && created.Key != "" && s.markFiled(ctx, a, created.Key) && files {
			s.endFiling(ctx, filings, a.RowID, a.ID)
		}
		return created, remote("the Dispatch write", err)
	case "comment":
		created, err := cfg.Writer.Comment(ctx, a.Target, body)
		return created, remote("the Dispatch write", err)
	case "ask_person":
		created, err := cfg.Writer.OpenAsk(ctx, a.Target, dispatch.NewAsk{Text: body, AskedOf: a.For})
		return created, remote("the Dispatch write", err)
	default:
		return dispatch.Created{}, errors.New("unknown act kind")
	}
}

// nothingMade reports whether err, Dispatch's answer to a filing's request
// with no issue, says it made nothing: a refusal (4xx), the parent refused,
// or, for a request sent the first time, no session to send it as. A
// request sent again (resent) gets its first answer replayed, a refusal
// included; its KEY_REUSED refuses only a changed request and says nothing
// of the first. Any other failure, a 5xx among them, leaves what was made
// unknown.
func nothingMade(err error, resent bool) bool {
	var refusal *dispatch.Refusal
	switch {
	case errors.Is(err, dispatch.ErrParentRefused):
		return true
	case errors.As(err, &refusal):
		return refusal.Status >= 400 && refusal.Status < 500 && (!resent || refusal.Code != "KEY_REUSED")
	default:
		return !resent && errors.Is(err, dispatch.ErrNoActor)
	}
}

// forgetFiling ends filing f and then its claim, so the item can be filed
// again under a new key: its request made nothing, or an undo closed the
// issue it made. A filing that stays keeps the claim: the next recovery
// sends it again and frees it.
func (s *Set) forgetFiling(ctx context.Context, filings filingStore, f *storage.VoiceFiling, act string) {
	ctx = context.WithoutCancel(ctx)
	if err := filings.EndVoiceFiling(ctx, f.VoiceItem); err != nil {
		s.logError("voice: forgetting a filing", act, err)
		return
	}
	if err := filings.ReleaseFiling(ctx, f.ItemID, filingToken(f.VoiceItem)); err != nil {
		s.logError("voice: releasing an item's filing claim", act, err)
	}
}

// markFiled records that Dispatch filed a's item as key, confirmed or not,
// so a second "file these" does not file it twice: in Set.filed, and in the
// meeting record. When the record does not take it, the voice is told, and
// the next file_item of the item records it again (prepareItem). It reports
// whether the meeting record took it.
func (s *Set) markFiled(ctx context.Context, a *Act, key string) bool {
	s.mu.Lock()
	s.filed[a.Item] = key
	s.mu.Unlock()
	if err := s.actConfig.Meetings.MarkFiled(context.WithoutCancel(ctx), a.Item, key); err != nil {
		s.logError("voice: recording a filed item", a.ID, err)
		a.note = fmt.Sprintf("The meeting record did not keep item %d as filed as %s, so Wispr keeps it until the record does: the item is not filed again.", a.Item, key)
		return false
	}
	return true
}

// recoveredReason is what the row of an act recovered by RecoverFilings
// keeps: its row read unknown or failed before.
const recoveredReason = "Dispatch's answer was lost; the same request, sent again under its idempotency key, got it"

// RecoverFilings sends again each file_item request whose answer from
// Dispatch was never recorded: the unit stopped, or the answer was lost,
// after it went out. It goes exactly as kept, under its key, so Dispatch
// replays its first answer and makes nothing twice: the issue Dispatch made
// is recorded as the item's filing and the act's link; a refusal frees the
// item to be filed under a new key; any other answer leaves the filing for
// the next pass. A filing whose item an act or another recovery is filing
// now is left to it, and no act files the item while its filing goes again
// (Set.filing). Dispatch keeps a key for a time it does not document, so the
// unit runs this at its start and with each follow-up pass, and a file_item
// runs it for its item first (prepareItem). With nothing to recover it is
// one read of the record.
func (s *Set) RecoverFilings(ctx context.Context) {
	if err := s.recoverFilings(ctx, 0); err != nil {
		s.logError("voice: sending again the filings Dispatch did not answer", "", err)
	}
}

// recoverFilings is RecoverFilings, of item's filings only when item is not
// 0.
func (s *Set) recoverFilings(ctx context.Context, item int64) error {
	filings, ok := s.actConfig.Meetings.(filingStore)
	if !ok || s.actConfig.Writer == nil || s.actConfig.Store == nil {
		return nil
	}
	pending, err := filings.VoiceFilings(ctx)
	if err != nil {
		return err
	}
	for i := range pending {
		if item != 0 && pending[i].ItemID != item {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		s.resendFiling(ctx, filings, &pending[i])
	}
	return nil
}

// resendFiling records filing f's answer, unless its item is being filed
// now: the one its act's row holds, or, when the row holds none, the one
// Dispatch gives its request sent again (RecoverFilings).
func (s *Set) resendFiling(ctx context.Context, filings filingStore, f *storage.VoiceFiling) {
	s.mu.Lock()
	if s.filing[f.ItemID] != "" {
		s.mu.Unlock()
		return
	}
	s.filing[f.ItemID] = f.Act
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.filing, f.ItemID)
		s.mu.Unlock()
	}()
	if key, _, _ := strings.Cut(strings.TrimPrefix(f.Link, "dispatch://"), "/"); key != "" {
		s.recordRowsAnswer(ctx, filings, f, key)
		return
	}
	created, err := s.actConfig.Writer.CreateIssue(dispatch.WithIdempotencyKey(ctx, f.IdempotencyKey), dispatch.NewIssue{Project: f.Project, Title: f.Title, Parent: f.Parent, Body: f.Body})
	switch {
	case created.Key != "":
		s.recordRecovered(ctx, filings, f, created, err)
	case nothingMade(err, true):
		s.setRow(f.VoiceItem, f.Act, &storage.VoiceItemUpdate{Status: string(StatusError), Reason: remoteReason("the Dispatch write", err)})
		s.forgetFiling(ctx, filings, f, f.Act)
	default:
		s.logError("voice: sending again a filing Dispatch did not answer", f.Act, errors.New(remoteReason("the Dispatch write", err)))
	}
}

// recordRowsAnswer records key, the issue the act's row holds as Dispatch's
// answer to filing f, which the meeting record did not take (markFiled), as
// the item's filing. When this function set holds the item otherwise since,
// undone or filed as another issue (Set.filed), the filing is over.
func (s *Set) recordRowsAnswer(ctx context.Context, filings filingStore, f *storage.VoiceFiling, key string) {
	s.mu.Lock()
	filed, known := s.filed[f.ItemID]
	if !known {
		s.filed[f.ItemID], filed = key, key
	}
	s.mu.Unlock()
	if filed != key {
		s.endFiling(ctx, filings, f.VoiceItem, f.Act)
		return
	}
	s.markRecovered(ctx, filings, f, key, true)
}

// recordRecovered records created, the issue Dispatch made for filing f, as
// runAct records an answer that came: on the act's row, then as the item's
// filing and in the meeting's issues.
func (s *Set) recordRecovered(ctx context.Context, filings filingStore, f *storage.VoiceFiling, created dispatch.Created, err error) {
	s.mu.Lock()
	s.filed[f.ItemID] = created.Key
	s.mu.Unlock()
	update := &storage.VoiceItemUpdate{Status: string(StatusOK), Link: created.Link, Reason: recoveredReason}
	if err != nil {
		update.Status, update.Reason = string(StatusError), remoteReason("the Dispatch write", err)
	}
	s.markRecovered(ctx, filings, f, created.Key, s.setRow(f.VoiceItem, f.Act, update))
	s.nameWrittenIssue(ctx, f.SessionID, created.Key, f.Act)
}

// markRecovered records key in the meeting record as the issue filed for
// filing f's item, and ends the filing once the act's row holds it too
// (rowTook): until both hold it, the next pass records it again.
func (s *Set) markRecovered(ctx context.Context, filings filingStore, f *storage.VoiceFiling, key string, rowTook bool) {
	if err := s.actConfig.Meetings.MarkFiled(context.WithoutCancel(ctx), f.ItemID, key); err != nil {
		s.logError("voice: recording a filed item", f.Act, err)
		return
	}
	if rowTook {
		s.endFiling(ctx, filings, f.VoiceItem, f.Act)
	}
}

// endFiling ends the filing of voice record row row, of act: the meeting
// record holds its answer, or this function set holds the item otherwise.
func (s *Set) endFiling(ctx context.Context, filings filingStore, row int64, act string) {
	if err := filings.EndVoiceFiling(context.WithoutCancel(ctx), row); err != nil {
		s.logError("voice: forgetting an answered filing", act, err)
	}
}

// setRow applies u to voice record row id, of act, and reports whether the
// record took it.
func (s *Set) setRow(id int64, act string, u *storage.VoiceItemUpdate) bool {
	if err := s.actConfig.Store.SetVoiceItem(id, u); err != nil {
		s.logError("voice: recording act status", act, err)
		return false
	}
	return true
}

// putNotes records the request for meeting a.Meeting's notes on issue
// a.Target: the meeting's notes run writes each version of them there.
// Once AddNoteTarget committed it, the request is made, whatever stops the
// call or fails after: the voice is told where the notes go as well as the
// request's record, read back, says. An undo of an earlier request for the
// issue between the record and its read takes the notes off it again, which
// is an error, not a write.
func (s *Set) putNotes(ctx context.Context, a *Act) (dispatch.Created, error) {
	meetings := s.actConfig.Meetings
	if err := meetings.AddNoteTarget(ctx, a.Meeting, a.Target, a.Requester, a.At, a.zone); err != nil {
		return dispatch.Created{}, err
	}
	where, requester := a.Target, a.Requester
	targets, err := meetings.NoteTargets(context.WithoutCancel(ctx), a.Meeting)
	if err != nil {
		s.logError("voice: reading back a request for notes", a.ID, err)
	}
	if i := slices.IndexFunc(targets, func(t storage.NoteTarget) bool { return t.Key == a.Target }); i >= 0 {
		target := targets[i]
		if target.WithdrawnAt != nil {
			by := target.WithdrawnBy
			if by == "" {
				by = "a person in the meeting"
			}
			return dispatch.Created{}, fmt.Errorf("the notes of this meeting were taken off %s at the request of %s", a.Target, by)
		}
		where, requester = a.Target+" as document "+target.ArtifactSlug, target.Requester
	}
	a.note = "The notes go on " + where + ": their current version, or their first once it is made, and each new version after."
	if err := s.actConfig.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: a.note + "\n\n" + dispatch.Attribution(requester, storage.MeetingDay(a.meetingStart, a.zone))}); err != nil {
		s.logError("voice: recording act text", a.ID, err)
	}
	return dispatch.Created{Key: a.Target}, nil
}

func (s *Set) executeUndo(ctx context.Context, a *Act) (dispatch.Created, error) {
	s.mu.Lock()
	live := s.liveActsLocked(a.SessionID, a.ID)
	s.mu.Unlock()
	row, err := s.undoTarget(a.SessionID, a.Target, live)
	if err != nil {
		return dispatch.Created{}, err
	}
	if row.Kind == "message" {
		text := "Withdrawn: ignore my message " + row.EventID
		if err := s.actConfig.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: text}); err != nil {
			return dispatch.Created{}, err
		}
		a.sent = true
		if role, ok := strings.CutPrefix(row.Target, "role:"); ok {
			_, err = s.actConfig.Agents.Publish(ctx, &envoy.PublishRequest{Role: role, Message: text, Reply: envoy.ReplyNone, IdempotencyKey: uuid.NewString()})
			err = remote("the Envoy publish", err)
		} else {
			_, err = s.actConfig.Agents.Send(ctx, &envoy.SendRequest{Target: row.Target, Message: text, Reply: envoy.ReplyNone, IdempotencyKey: uuid.NewString()})
			err = remote("the Envoy send", err)
		}
		if err == nil {
			s.markUndone(a.SessionID, row.Act, a.ID)
		}
		return dispatch.Created{Key: row.Target}, err
	}
	if row.Name == "put_notes" {
		return s.undoNotes(ctx, a, &row)
	}
	parts := strings.Split(strings.TrimPrefix(row.Link, "dispatch://"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return dispatch.Created{}, errors.New("the act has no Dispatch link")
	}
	key := parts[0]
	switch row.Name {
	case "file_issue", "file_item":
		reason := "filed in error by Wispr, undone in the room"
		if err := s.actConfig.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: reason}); err != nil {
			return dispatch.Created{}, err
		}
		a.sent = true
		err = remote("the Dispatch write", s.actConfig.Writer.CloseIssue(ctx, key, reason))
		if err == nil && row.Name == "file_item" {
			s.markUndone(a.SessionID, row.Act, a.ID)
			if filings, ok := s.actConfig.Meetings.(filingStore); ok {
				s.forgetFiling(ctx, filings, &storage.VoiceFiling{VoiceItem: row.ID, ItemID: rowArgs(&row).Item}, row.Act)
			}
			if err := s.unfile(ctx, &row, key); err != nil {
				return dispatch.Created{Key: key, Link: row.Link}, &madeError{err}
			}
		}
	case "comment":
		if len(parts) != 3 || parts[1] != "comment" || parts[2] == "" {
			return dispatch.Created{}, errors.New("the comment link has no id")
		}
		a.sent = true
		err = remote("the Dispatch write", s.actConfig.Writer.DeleteComment(ctx, parts[2]))
	case "ask_person":
		if len(parts) != 3 || parts[1] != "ask" || parts[2] == "" {
			return dispatch.Created{}, errors.New("the ask link has no id")
		}
		a.sent = true
		err = remote("the Dispatch write", s.actConfig.Writer.RetractAsk(ctx, parts[2]))
	default:
		return dispatch.Created{}, fmt.Errorf("cannot undo %s", row.Name)
	}
	if err == nil {
		s.markUndone(a.SessionID, row.Act, a.ID)
	}
	return dispatch.Created{Key: key, Link: row.Link}, err
}

func rowArgs(row *storage.VoiceItem) actArgs {
	var args actArgs
	if row.Arguments != nil {
		_ = json.Unmarshal([]byte(*row.Arguments), &args)
	}
	return args
}

// madeError is an act made in Dispatch whose own record the meeting record
// did not take: its row reads ok, with err as its reason, so the voice
// record keeps what Dispatch did (recordedFilings), and the voice is told
// err.
type madeError struct{ err error }

func (e *madeError) Error() string { return e.err.Error() }
func (e *madeError) Unwrap() error { return e.err }

// unfile records that undo closed key, the issue filed for the item of
// row's file_item act, so the item is no longer filed: in Set.filed, and in
// the meeting record. When the record does not take it, the next file_item
// of the item records it again (prepareItem). A record that never kept the
// filing has nothing to take back.
func (s *Set) unfile(ctx context.Context, row *storage.VoiceItem, key string) error {
	item := rowArgs(row).Item
	s.mu.Lock()
	s.filed[item] = ""
	s.mu.Unlock()
	err := s.actConfig.Meetings.UnmarkFiled(context.WithoutCancel(ctx), item, key)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("undo closed %s in Dispatch, but the meeting record still holds item %d filed as it: %w", key, item, err)
	}
	return nil
}

// recordedFilings is, by meeting item, the issue a file_item act of
// sessions, or of a recording merged into one of them, filed it as, from
// their voice record, or "" once an undo closed that issue. The acts of
// every recording are read together, in the order they happened: a merge
// leaves its sources' voice record under their ids, and its sources need not
// be neighbours. The meeting record holds the same unless its update failed
// (markFiled, unfile), which Set.filed knows only until a restart.
func (s *Set) recordedFilings(sessions []string) (map[int64]string, error) {
	filings := map[int64]string{}
	if s.actConfig.Store == nil {
		return filings, nil
	}
	type actOf struct{ session, act string }
	seen := map[actOf]bool{}
	var rows []*storage.VoiceItem
	for _, merged := range sessions {
		sources, err := s.actConfig.Meetings.SourceSessionIDs(merged)
		if err != nil {
			return nil, err
		}
		for _, session := range append(sources, merged) {
			read, err := s.actConfig.Store.VoiceItems(session)
			if err != nil {
				return nil, err
			}
			for i := range read {
				key := actOf{read[i].SessionID, read[i].Act}
				if read[i].Kind == "write" && key.act != "" && !seen[key] {
					seen[key] = true
					rows = append(rows, &read[i])
				}
			}
		}
	}
	slices.SortStableFunc(rows, func(a, b *storage.VoiceItem) int { return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.ID, b.ID)) })
	items := map[actOf]int64{}
	for _, row := range rows {
		switch {
		case row.Name == "file_item" && row.Link != "":
			item := rowArgs(row).Item
			key, _, _ := strings.Cut(strings.TrimPrefix(row.Link, "dispatch://"), "/")
			items[actOf{row.SessionID, row.Act}], filings[item] = item, key
		case row.Name == "undo" && row.Status == string(StatusOK):
			if item, found := items[actOf{row.SessionID, row.Target}]; found {
				filings[item] = ""
			}
		}
	}
	return filings, nil
}

// undoNotes withdraws row's request for a meeting's notes on an issue, at
// the undo's time and at the request of who asked for the undo: the notes
// run writes no further version of them there.
func (s *Set) undoNotes(ctx context.Context, a *Act, row *storage.VoiceItem) (dispatch.Created, error) {
	m, refusal, ok := s.notesMeeting(ctx, row.SessionID, rowArgs(row).Meeting)
	if !ok {
		return dispatch.Created{}, errors.New(refusal.reason)
	}
	text := "taken back: no further version of the notes of " + m.ID + " goes on " + row.Target
	if err := s.actConfig.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: text}); err != nil {
		return dispatch.Created{}, err
	}
	err := s.actConfig.Meetings.RemoveNoteTarget(ctx, m.ID, row.Target, a.Requester, a.At)
	if err == nil {
		s.markUndone(a.SessionID, row.Act, a.ID)
	}
	return dispatch.Created{Key: row.Target}, err
}
