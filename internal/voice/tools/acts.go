package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// Act is a write waiting for the room's cancellation window.
type Act struct {
	ID, CallID, Kind, Target, For, Body, SessionID string
	Exchange                                       int
	RowID                                          int64
	Project, Title, Parent, Requester              string
	At                                             time.Time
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
}

// WriteControlGuidance describes the room's control over a requested write,
// and what the voice says when it is refused.
const WriteControlGuidance = "Ghost Wispr gives a one-sentence read-back and 10 seconds to cancel before writing. Ask only for missing or ambiguous required information. Do not say that a write or undo is under way: the read-back says so. If a write or undo is refused or fails, tell the room in one sentence that it was not done, and why."

// WriteGuidance tells the backend how to start a requested write.
const WriteGuidance = "When a requested Dispatch write or undo has all required information, call the write function without asking for confirmation; do not repeat the content. " + WriteControlGuidance

func registerActHandlers(s *Set, cfg *Config) {
	if cfg.Writer != nil {
		definitions := []struct{ name, description, properties, required string }{
			{"file_issue", "File an unassigned issue in a project. Supply requester only when the room identified the person who asked.", `"project":{"type":"string"},"title":{"type":"string"},"body":{"type":"string"},"parent":{"type":"string"},"requester":{"type":"string"}`, `"project","title","body"`},
			{"comment", "Write a comment on an issue. Supply requester only when the room identified the person who asked.", `"issue":{"type":"string"},"body":{"type":"string"},"requester":{"type":"string"}`, `"issue","body"`},
			{"ask_person", "Open an ask for a person on an issue. Give the person's name as said in the room, or their email. If the match is missing or ambiguous, ask the room to clarify. Supply requester only when known.", `"issue":{"type":"string"},"person":{"type":"string","description":"The person's name as said in the room, or their email"},"question":{"type":"string"},"requester":{"type":"string"}`, `"issue","person","question"`},
			{"put_notes", "Put a summary of this meeting on an issue. Supply requester only when known.", `"issue":{"type":"string"},"requester":{"type":"string"}`, `"issue"`},
		}
		for _, d := range definitions {
			d := d
			s.handlers[d.name] = handler{function: Function{Name: d.name, Description: d.description + " " + WriteGuidance, Parameters: json.RawMessage(`{"type":"object","properties":{` + d.properties + `},"required":[` + d.required + `],"additionalProperties":false}`), Writes: true}, run: func(ctx context.Context, c *Call) Result { return s.holdAct(ctx, c) }}
		}
	}
	if cfg.Writer != nil || cfg.Agents != nil {
		s.handlers["undo"] = handler{function: Function{Name: "undo", Description: "Take back an act from this recorder session. " + WriteGuidance, Parameters: json.RawMessage(`{"type":"object","properties":{"act":{"type":"string"}},"required":["act"],"additionalProperties":false}`), Writes: true}, run: func(ctx context.Context, c *Call) Result { return s.holdAct(ctx, c) }}
	}
}

// resolveAskPerson reads the directory before a write is admitted or read back.
func (s *Set) resolveAskPerson(ctx context.Context, c *Call) (string, Result) {
	var args actArgs
	if decodeArgs(c, &args) != nil || c.SessionID == "" {
		return "", refusedResult("A recorder session and valid arguments are required.")
	}
	person := strings.TrimSpace(args.Person)
	if strings.TrimSpace(args.Issue) == "" || strings.TrimSpace(args.Question) == "" || person == "" {
		return "", refusedResult("An issue, person and question are required.")
	}
	if strings.Contains(person, "@") {
		address, err := mail.ParseAddress(person)
		if err != nil || address.Address != person {
			return "", refusedResult("Give the person's name or email.")
		}
	}
	if s.actConfig.Records == nil {
		return "", errorResult(errors.New("the people directory is unavailable"))
	}
	matches, err := s.actConfig.Records.People(ctx, person)
	if err != nil {
		return "", resultFromError("the Dispatch people request", err)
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
		return "", result
	}
	address, err := mail.ParseAddress(matches[0].Email)
	if err != nil || address.Address != matches[0].Email || !strings.Contains(matches[0].Email, "@") {
		return "", errorResult(errors.New("the matched person has no valid email"))
	}
	return matches[0].Email, Result{Status: StatusOK}
}

func (s *Set) holdAct(ctx context.Context, c *Call) Result {
	var args actArgs
	if decodeArgs(c, &args) != nil || c.SessionID == "" {
		return refusedResult("A recorder session and valid arguments are required.")
	}
	a := Act{ID: c.act, CallID: c.ID, Kind: c.Name, SessionID: c.SessionID, Exchange: c.Exchange, Body: strings.TrimSpace(args.Body), For: strings.TrimSpace(args.Person), Project: strings.TrimSpace(args.Project), Title: strings.TrimSpace(args.Title), Parent: strings.TrimSpace(args.Parent), Requester: strings.TrimSpace(args.Requester), At: c.At}
	if a.At.IsZero() {
		a.At = s.clock()
	}
	switch a.Kind {
	case "file_issue":
		if a.Project == "" || a.Title == "" || a.Body == "" {
			return refusedResult("A project key, title and body are required.")
		}
		var keys []string
		if s.actConfig.ProjectKeys != nil {
			keys = s.actConfig.ProjectKeys()
		}
		project := a.Project
		if len(keys) == 0 {
			project = args.Project
		}
		key, ok := projectKey(project, keys)
		if !ok {
			return refusedResult("The project does not match exactly one current project key. Ask the room which project key they mean.")
		}
		a.Project, a.Target = key, key
	case "comment":
		a.Target = strings.TrimSpace(args.Issue)
		if a.Target == "" || a.Body == "" {
			return refusedResult("An issue and body are required.")
		}
	case "ask_person":
		a.Target = strings.TrimSpace(args.Issue)
		a.Body = strings.TrimSpace(args.Question)
		a.For = c.resolvedPerson
	case "put_notes":
		a.Target = strings.TrimSpace(args.Issue)
		if a.Target == "" {
			return refusedResult("An issue is required.")
		}
		if s.actConfig.Summarize == nil {
			return errorResult(errors.New("the meeting summarizer is unavailable"))
		}
	case "undo":
		a.Target = strings.TrimSpace(args.Act)
		if _, err := s.undoTarget(a.SessionID, a.Target, s.liveActsLocked(a.SessionID, a.ID)); err != nil {
			var refusal *undoRefusal
			if errors.As(err, &refusal) {
				return refusal.result()
			}
			return refusedResult(err.Error())
		}
	}
	if s.actConfig.Store == nil {
		return errorResult(errors.New("the voice record is unavailable; nothing was written"))
	}
	if err := ctx.Err(); err != nil {
		return Result{Status: StatusCancelled}
	}
	text := ""
	if a.Kind != "put_notes" && a.Kind != "undo" {
		text = actText(&a, a.Body)
	}
	arguments := string(c.Args)
	id, inserted, err := s.actConfig.Store.AddVoiceItem(storage.VoiceItem{SessionID: a.SessionID, Exchange: a.Exchange, At: a.At, Kind: "write", Name: a.Kind, Act: a.ID, Status: string(StatusHeld), Target: a.Target, Text: text, Arguments: &arguments})
	if err != nil {
		return errorResult(err)
	}
	if !inserted {
		return errorResult(errors.New("the held write was not recorded"))
	}
	a.RowID = id
	s.acts = append(s.acts, a)
	waitsOn := ""
	if a.Kind == "ask_person" {
		waitsOn = a.For
	}
	result := jsonResult(struct {
		Status  string `json:"status"`
		Act     string `json:"act"`
		Note    string `json:"note"`
		WaitsOn string `json:"waits_on,omitempty"`
	}{"held for 10 s", a.ID, "Wispr reads this write back to the room and says its key itself. Do not read it back or say a key.", waitsOn})
	result.Status = StatusHeld
	return result
}

// dequeueAct takes the next admitted write. The runner owns it until completion.
func (s *Set) dequeueAct() (Act, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dequeueActLocked()
}

func (s *Set) dequeueActLocked() (Act, bool) {
	if len(s.acts) == 0 {
		return Act{}, false
	}
	a := s.acts[0]
	s.acts[0] = Act{}
	s.acts = s.acts[1:]
	return a, true
}

// liveActs is what the function set knows now of a session's acts, which a
// record update that failed cannot leave stale.
type liveActs struct {
	running map[string]bool   // each act queued, running or sending
	undoing map[string]string // by act, the undo queued or running that takes it back
	undone  map[string]string // by act, the undo whose destructive call took it back
}

// liveActsLocked reads session's live acts other than self, with s.mu held.
func (s *Set) liveActsLocked(session, self string) liveActs {
	live := liveActs{running: make(map[string]bool), undoing: make(map[string]string), undone: maps.Clone(s.undone[session])}
	add := func(a *Act) {
		if a.SessionID != session || a.ID == self {
			return
		}
		live.running[a.ID] = true
		if _, found := live.undoing[a.Target]; a.Kind == "undo" && !found {
			live.undoing[a.Target] = a.ID
		}
	}
	if s.activeAct != nil {
		add(&s.activeAct.act)
	}
	for i := range s.acts {
		add(&s.acts[i])
	}
	for _, call := range s.calls {
		if call.session == session && call.act != "" {
			live.running[call.act] = true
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
	case row.Kind != "write" || (row.Name != "file_issue" && row.Name != "comment" && row.Name != "put_notes" && row.Name != "ask_person"):
		return "Undo does not take back act " + row.Act + ": it is of kind " + row.Name + "."
	case s.actConfig.Writer == nil:
		return act + " is a Dispatch write, and Dispatch writes are unavailable."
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

func attribution(a *Act) string {
	name := a.Requester
	if name == "" {
		name = "a person in the meeting"
	}
	date := a.At
	if started, err := time.Parse("20060102150405", a.SessionID); err == nil {
		date = started
	}
	return "written by Ghost Wispr at the request of " + name + ", in the meeting of " + date.Format("2006-01-02")
}

func actText(a *Act, body string) string {
	if a.Kind == "ask_person" {
		body = a.For + ": " + body
	}
	return body + "\n\n" + attribution(a)
}

// executeAct performs a queued operation after the runner's cancellation
// window. Each error a call to another service returns is marked with remote,
// so the record keeps only its remoteReason (actReason).
func (s *Set) executeAct(ctx context.Context, a *Act) (dispatch.Created, error) {
	cfg := s.actConfig
	if a.Kind == "undo" {
		return s.executeUndo(ctx, a)
	}
	body := a.Body
	if a.Kind == "put_notes" {
		segments, err := cfg.Store.SegmentsBetween(a.SessionID, time.Time{}, s.clock())
		if err != nil {
			return dispatch.Created{}, err
		}
		body, err = cfg.Summarize(ctx, a.SessionID, strings.Join(transcriptLines(segments, ""), "\n"))
		if err != nil {
			return dispatch.Created{}, remote("the meeting summarizer", err)
		}
	}
	body = actText(a, body)
	if err := cfg.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: body}); err != nil {
		return dispatch.Created{}, err
	}
	switch a.Kind {
	case "file_issue":
		n := dispatch.NewIssue{Project: a.Project, Title: a.Title, Parent: a.Parent, Body: body}
		created, err := cfg.Writer.CreateIssue(ctx, n)
		if errors.Is(err, dispatch.ErrParentRefused) && n.Parent != "" {
			n.Body = a.Body + "\n\nRequested parent: " + n.Parent + "\n\n" + attribution(a)
			n.Parent = ""
			if err := cfg.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: n.Body}); err != nil {
				return dispatch.Created{}, err
			}
			created, err = cfg.Writer.CreateIssue(ctx, n)
		}
		return created, remote("the Dispatch write", err)
	case "comment", "put_notes":
		created, err := cfg.Writer.Comment(ctx, a.Target, body)
		return created, remote("the Dispatch write", err)
	case "ask_person":
		created, err := cfg.Writer.OpenAsk(ctx, a.Target, dispatch.NewAsk{Text: body, AskedOf: a.For})
		return created, remote("the Dispatch write", err)
	default:
		return dispatch.Created{}, errors.New("unknown act kind")
	}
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
	parts := strings.Split(strings.TrimPrefix(row.Link, "dispatch://"), "/")
	if len(parts) == 0 || parts[0] == "" {
		return dispatch.Created{}, errors.New("the act has no Dispatch link")
	}
	key := parts[0]
	switch row.Name {
	case "file_issue":
		reason := "filed in error by Wispr, undone in the room"
		if err := s.actConfig.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: reason}); err != nil {
			return dispatch.Created{}, err
		}
		err = remote("the Dispatch write", s.actConfig.Writer.CloseIssue(ctx, key, reason))
	case "comment", "put_notes":
		if len(parts) != 3 || parts[1] != "comment" || parts[2] == "" {
			return dispatch.Created{}, errors.New("the comment link has no id")
		}
		err = remote("the Dispatch write", s.actConfig.Writer.DeleteComment(ctx, parts[2]))
	case "ask_person":
		if len(parts) != 3 || parts[1] != "ask" || parts[2] == "" {
			return dispatch.Created{}, errors.New("the ask link has no id")
		}
		err = remote("the Dispatch write", s.actConfig.Writer.RetractAsk(ctx, parts[2]))
	default:
		return dispatch.Created{}, fmt.Errorf("cannot undo %s", row.Name)
	}
	if err == nil {
		s.markUndone(a.SessionID, row.Act, a.ID)
	}
	return dispatch.Created{Key: key, Link: row.Link}, err
}
