package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/mail"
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
	// sent says its request to Dispatch or Envoy went out: stopped after
	// that, whether it was made is not known.
	sent bool
	// review is what the review of a filing judged (reviewProject), which
	// recheck compares with what was said by the time of each write.
	review *review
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

// WriteControlGuidance says what the voice asks before a requested write, and
// what it says when the write is refused.
const WriteControlGuidance = "Ask only for missing or ambiguous required information. If a write or undo is refused or fails, tell the room in one sentence that it was not done, and why."

// WriteGuidance tells the backend how to start a requested write.
const WriteGuidance = "When a requested Dispatch write or undo has all required information, call the write function without asking for confirmation; do not repeat the content. " + WriteControlGuidance

// IssueGuidance says what a request to file an issue needs. Every model that
// can ask the room for more is told it: the one that speaks, and the one that
// calls file_issue, in its prompt and in the function's description. It has the
// model call file_issue for every word that is like a project's key, and leaves
// to the unit's review of the project (Config.NamesProject) whether that word
// says where the issue goes: a model that has to judge both guesses at times,
// and sometimes ends its turn without a word.
const IssueGuidance = "To file an issue, a project and a title are enough: file it at once, and do not ask the room for a description. A word " +
	"of the room's that is like a project's key, or a longer, shorter or plural form of it, gives the project: 'file an " +
	"issue in gardening: the gate sticks', 'open a garden ticket, the title is gate sticks', 'garden bug, the gate sticks' " +
	"and 'put gate sticks on the garden board' are all for GARDEN. Call file_issue with that key also when the word may " +
	"mean something else: file_issue checks it, files nothing while it is unclear, and says what to ask the room. When no " +
	"word is like a key, ask which project, and never choose one yourself."

func registerActHandlers(s *Set, cfg *Config) {
	if cfg.Writer != nil {
		definitions := []struct{ name, description, properties, required string }{
			{"file_issue", "File an unassigned issue in a project. " + IssueGuidance + " Put what the room said about the issue in body, in the room's own words rather than your summary of them, and leave body out when the room said nothing more. Supply requester only when the room identified the person who asked.", `"project":{"type":"string"},"title":{"type":"string"},"body":{"type":"string"},"parent":{"type":"string"},"requester":{"type":"string"}`, `"project","title"`},
			{"comment", "Write a comment on an issue. Supply requester only when the room identified the person who asked.", `"issue":{"type":"string"},"body":{"type":"string"},"requester":{"type":"string"}`, `"issue","body"`},
			{"ask_person", "Open an ask for a person on an issue. Give the person's name as said in the room, or their email. If the match is missing or ambiguous, ask the room to clarify. Supply requester only when known.", `"issue":{"type":"string"},"person":{"type":"string","description":"The person's name as said in the room, or their email"},"question":{"type":"string"},"requester":{"type":"string"}`, `"issue","person","question"`},
			{"put_notes", "Put a summary of this meeting on an issue. Supply requester only when known.", `"issue":{"type":"string"},"requester":{"type":"string"}`, `"issue"`},
		}
		for _, d := range definitions {
			d := d
			s.handlers[d.name] = handler{function: Function{Name: d.name, Description: d.description + " " + WriteGuidance, Parameters: json.RawMessage(`{"type":"object","properties":{` + d.properties + `},"required":[` + d.required + `],"additionalProperties":false}`), Writes: true}, run: s.runAct}
		}
	}
	if cfg.Writer != nil || cfg.Agents != nil {
		s.handlers["undo"] = handler{function: Function{Name: "undo", Description: "Take back an act from this recorder session. " + WriteGuidance, Parameters: json.RawMessage(`{"type":"object","properties":{"act":{"type":"string"}},"required":["act"],"additionalProperties":false}`), Writes: true}, run: s.runAct}
	}
}

// resolveAskPerson reads the directory before a write is admitted, and sets the
// person c asks.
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
	a = Act{ID: c.act, Kind: c.Name, SessionID: c.SessionID, Exchange: c.Exchange, Body: strings.TrimSpace(args.Body), For: strings.TrimSpace(args.Person), Project: strings.TrimSpace(args.Project), Title: strings.TrimSpace(args.Title), Parent: strings.TrimSpace(args.Parent), Requester: strings.TrimSpace(args.Requester), At: c.At}
	if a.At.IsZero() {
		a.At = s.clock()
	}
	switch a.Kind {
	case "file_issue":
		if a.Project == "" || a.Title == "" {
			return Act{}, refusedResult("A project key and a title are required."), false
		}
		key, found := s.projectOf(c, args.Project)
		if !found {
			return Act{}, refusedResult("The project does not match exactly one current project key. Ask the room which project key they mean."), false
		}
		a.Project, a.Target, a.review = key, key, c.review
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
		a.Target = strings.TrimSpace(args.Issue)
		if a.Target == "" {
			return Act{}, refusedResult("An issue is required."), false
		}
		if s.actConfig.Summarize == nil {
			return Act{}, errorResult(errors.New("the meeting summarizer is unavailable")), false
		}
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
	return a, Result{}, true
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
	created, err := dispatch.Created{}, ctx.Err()
	if err == nil {
		created, err = s.executeAct(ctx, a)
	}
	c.created, c.unanswered = created, a.sent && created.Link == "" && unanswered(ctx, err)
	var stopped *writeStopped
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
	if errors.As(err, &stopped) {
		s.setActRow(a, string(stopped.result.Status), "", stopped.result.reason)
		return stopped.result
	}
	if err != nil {
		// The voice is told the error and Dispatch's code as they came; the
		// record keeps only actReason, as another service's text can echo
		// what it was sent.
		code := err.Error()
		var refusal *dispatch.Refusal
		if errors.As(err, &refusal) && refusal.Code != "" {
			code = refusal.Code
		}
		message := "Dispatch refused the write: " + code
		switch {
		case a.Kind == "undo" && created.Link != "":
			message = undoFailed(ctx, err, created.Link)
		case created.Link != "":
			message = "Dispatch created " + created.Link + " but the write was not confirmed: " + code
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
	waitsOn := ""
	if a.Kind == "ask_person" {
		waitsOn = a.For
	}
	// A filing and the undo of an issue start with what the voice tells the
	// room, so the room hears the project's key, and that it is undone: a
	// result that starts with the act, key and link often gets no word of
	// the voice's. The undo of a comment, notes, an ask or a message keeps
	// that result, since the issue stays open and a message already received
	// is not erased.
	var filed, undone string
	switch a.Kind {
	case "file_issue":
		filed = "The issue is filed as " + key + ", and the room has not heard it. Tell the room exactly this: \"Filed as " + key + ".\""
	case "undo":
		if created.Link != "" && !strings.Contains(strings.TrimPrefix(created.Link, "dispatch://"), "/") {
			undone = key + " is undone, and the room has not heard it. Tell the room exactly this: \"Undone.\""
		}
	}
	return jsonResult(struct {
		Filed   string `json:"filed,omitempty"`
		Undone  string `json:"undone,omitempty"`
		Act     string `json:"act"`
		Key     string `json:"key"`
		Link    string `json:"link,omitempty"`
		WaitsOn string `json:"waits_on,omitempty"`
	}{filed, undone, a.ID, key, created.Link, waitsOn})
}

func (s *Set) setActRow(a *Act, status, link, note string) {
	if err := s.actConfig.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Status: status, Link: link, Reason: note}); err != nil {
		s.logError("voice: recording act status", a.ID, err)
	}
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

// logf logs a line through Config.Logf when it is set, else at info on slog's
// default logger.
func (s *Set) logf(format string, args ...any) {
	if s.actConfig.Logf != nil {
		s.actConfig.Logf(format, args...)
		return
	}
	slog.Info(fmt.Sprintf(format, args...))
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
// made it, and its excerpt the start of what it wrote or sent (undoText).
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
			undoable = append(undoable, undoCandidate{Act: row.Act, Kind: row.Name, Target: row.Target, Excerpt: undoExcerpt(undoText(row))})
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
	case row.Kind != "write" || (row.Name != "file_issue" && row.Name != "comment" && row.Name != "put_notes" && row.Name != "ask_person"):
		return "Undo does not take back act " + row.Act + ": it is of kind " + row.Name + "."
	case s.actConfig.Writer == nil:
		return act + " is a Dispatch write, and Dispatch writes are unavailable."
	case row.Link == "":
		return act + " has no Dispatch link in the record, so undo cannot take it back."
	}
	return ""
}

// undoText is what undo names an act by: the act's written text, except where the room said
// nothing the act could be told apart by. Acts that one person asks for in a meeting end in the same
// line, so two whose text is that line and the unit's own additions read alike, and the room cannot
// pick one. The excerpt then comes from what the room did name: the title for a filing, the issue for
// notes. That cause is shared; the two arms differ only in where the room's words would have been,
// which is why they test for it differently.
//   - file_issue carries the room's words in the call's body, so the body is the test. The text is
//     not: a filing whose parent Dispatch refused keeps a paragraph the unit wrote itself, and the
//     room would not know an issue by it, nor two such filings under one parent from each other.
//   - put_notes has no such argument: its words are the summary, which reaches the text alone,
//     above the unit's line. A summary that came back empty leaves a text with no paragraph above
//     it, and nothing rewrites that text later.
func undoText(row *storage.VoiceItem) string {
	switch row.Name {
	case "file_issue":
		var args actArgs
		if row.Arguments != nil && json.Unmarshal([]byte(*row.Arguments), &args) == nil &&
			strings.TrimSpace(args.Body) == "" && strings.TrimSpace(args.Title) != "" {
			return args.Title
		}
	case "put_notes":
		if !strings.Contains(row.Text, "\n\n") && row.Target != "" {
			return row.Target
		}
	}
	return row.Text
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

// paragraphs joins the parts that hold text, a blank line between them.
func paragraphs(parts ...string) string {
	kept := parts[:0]
	for _, part := range parts {
		if part != "" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "\n\n")
}

// actText is what an act writes: what the room said, then the request line
// under it. With nothing said, as in an issue filed on a title alone, the
// request line is the whole text.
func actText(a *Act, body string) string {
	if a.Kind == "ask_person" {
		body = a.For + ": " + body
	}
	return paragraphs(body, attribution(a))
}

// executeAct makes admitted write a. Each error a call to another service
// returns is marked with remote, so the record keeps only its remoteReason
// (actReason).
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
	if a.Kind == "file_issue" {
		// Each filing of a project waits for its turn to be checked and
		// written (takeTurn), which a panic or a cancelled write also gives up.
		release, err := s.takeTurn(ctx, a.SessionID, sameAs(a.Project))
		if err != nil {
			return dispatch.Created{}, err
		}
		defer release()
		n := &dispatch.NewIssue{Project: a.Project, Title: a.Title, Parent: a.Parent, Body: body}
		created, err := s.writeIssue(ctx, a, n)
		if errors.Is(err, dispatch.ErrParentRefused) && n.Parent != "" {
			n.Body = actText(a, paragraphs(a.Body, "Requested parent: "+n.Parent))
			n.Parent = ""
			if err := cfg.Store.SetVoiceItem(a.RowID, &storage.VoiceItemUpdate{Text: n.Body}); err != nil {
				return dispatch.Created{}, err
			}
			// Dispatch made nothing of the first write.
			created, err = s.writeIssue(ctx, a, n)
		}
		if !a.sent {
			return created, err
		}
		s.noteFiled(ctx, a, created, err)
		return created, remote("the Dispatch write", err)
	}
	a.sent = true
	switch a.Kind {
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

// writeIssue files n for a once what the room said since the review is judged
// (recheck). Words that come, or are deleted, while the write waits for its
// actor or its connection stop it before it is sent, and it is judged again.
func (s *Set) writeIssue(ctx context.Context, a *Act, n *dispatch.NewIssue) (dispatch.Created, error) {
	for {
		a.sent = false
		if err := s.recheck(ctx, a); err != nil {
			return dispatch.Created{}, err
		}
		a.sent, n.Ready = true, a.review.ready()
		created, err := s.actConfig.Writer.CreateIssue(ctx, *n)
		if !errors.Is(err, errUnjudged) {
			return created, err
		}
	}
}

// undoFailed is what the voice is told when the undo of the act at link ended
// with err: that Dispatch refused the undo and the act is still there, or, with
// no clear answer (unanswered), that it can still be there and the room is to
// look in Dispatch. An issue is open; a comment or an ask is unchanged.
func undoFailed(ctx context.Context, err error, link string) string {
	state, maybe := " is still open.", " can still be open."
	if strings.Contains(strings.TrimPrefix(link, "dispatch://"), "/") {
		state, maybe = " is unchanged.", " can be unchanged."
	}
	if unanswered(ctx, err) {
		return "Dispatch gave no clear answer to the undo. " + link + maybe + " Tell the room to look in Dispatch."
	}
	why := err.Error()
	var refusal *dispatch.Refusal
	if errors.As(err, &refusal) {
		why = strconv.Itoa(refusal.Status)
	}
	return "The undo failed: Dispatch refused it (" + why + "). " + link + state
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
		a.sent = true
		err = remote("the Dispatch write", s.actConfig.Writer.CloseIssue(ctx, key, reason))
	case "comment", "put_notes":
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
