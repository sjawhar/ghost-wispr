package native

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// SessionSendRefused is a message that the form does not take. Nothing of it went out. Reason is one of the
// SessionSendRefusal words, and the text never holds the message's own.
type SessionSendRefused struct {
	Reason string
	fault  string
}

func (e *SessionSendRefused) Error() string {
	return "native: session send: " + e.Reason + ": " + e.fault
}

func refuseSend(reason, format string, args ...any) error {
	return &SessionSendRefused{Reason: reason, fault: fmt.Sprintf(format, args...)}
}

// SessionSender is the session that sends. Rights is the authority of its token. Subagent is the address of
// its task subagent where that one speaks.
//
// The rest is what the reader sees of the sender. A message says it only where its subject names every
// project of the rights, so that whoever copies it can keep the name of a private project from a reader. A
// machine, a directory or a title that is not UTF-8 stays out.
type SessionSender struct {
	Session  string
	Subagent string
	Rights   CanonicalScope
	Machine  string
	Cwd      string
	Title    string
	Roles    []string
}

// SessionSendText is what the agent says. A text of more than one line, or of more than 160 characters, goes
// out whole beside its summary. ExpectsReply is empty, "false", "optional" or "required".
type SessionSendText struct {
	Text         string
	InReplyTo    string
	Supersedes   string
	Urgency      string
	ExpectsReply string
	ExpiresAt    *int64
}

// SessionSendNames are the names of one message. ID is random, 32 lowercase hexadecimal digits, and stays
// with the message for every try: the stream drops a second message with it for 72 hours, and nobody else
// can know it before the first is stored. Key is the sender's own name for the message; nil stands for ID.
// At is the time in milliseconds.
//
// A key alone makes no repeat of a message to an agent or a team: under another ID the stream stores it once
// more. So a program that is given a key for the second time sends with the ID of the first time. The role
// service goes by the key alone.
type SessionSendNames struct {
	ID  string
	Key *string
	At  int64
}

// SessionSend is one message as it goes out, the same bytes at every try. The subject and the body of a
// message to a role name the session's rights, so when those change, the program forms the message anew with
// RoleSend, from the same text and the same names, and sends that.
type SessionSend struct {
	ID            string
	PublicationID string
	Subject       string
	Headers       Headers
	Body          []byte
}

// AgentSendTarget is the agent that gets a message. Project is one of the sender's own projects or "_".
// Where it is empty it is the only project of the sender's rights, and "_" for a sender with none or with
// several. It changes nothing for the agent that gets the message.
type AgentSendTarget struct {
	Session string
	Project string
}

// RoleSendTarget is the role that gets a message. An empty DeliveryMode is RoleDeliveryOrdinary.
type RoleSendTarget struct {
	Project      string
	Role         string
	DeliveryMode string
}

const (
	summaryMaxRunes   = 160
	takeoverTarget    = "takeover"
	expectsReplyFalse = "false"
)

// FirstNonEmptyLine is the first line of s that holds more than whitespace, without its leading spaces,
// tabs and carriage returns.
func FirstNonEmptyLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimLeft(line, " \t\r")
		if strings.TrimSpace(line) != "" {
			return line
		}
	}
	return ""
}

// OneLineSummary is FirstNonEmptyLine of s, at most 160 runes with its ellipsis.
func OneLineSummary(s string) string {
	line := FirstNonEmptyLine(s)
	runes := []rune(line)
	if len(runes) <= summaryMaxRunes {
		return line
	}
	return string(runes[:summaryMaxRunes-1]) + "…"
}

func (s SessionSender) check() error {
	if !ValidNativeSessionID(s.Session) {
		return refuseSend(SessionSendRefusalSender, "the session id is none of the native path")
	}
	if s.Subagent != "" {
		if owner, ok := TaskSubagentOwner(s.Subagent); !ok || owner != s.Session {
			return refuseSend(SessionSendRefusalSender, "the subagent is none of the session")
		}
	}
	if !s.Rights.MaySend() {
		return refuseSend(SessionSendRefusalNotAllowed, "the token gives no right to send")
	}
	return nil
}

func (n SessionSendNames) key() (string, error) {
	if !isRandomID(n.ID) {
		return "", refuseSend(SessionSendRefusalID, "the id is not 32 lowercase hexadecimal digits")
	}
	if n.Key == nil {
		return n.ID, nil
	}
	key := *n.Key
	if !utf8.ValidString(key) || strings.TrimSpace(key) == "" || strings.ContainsFunc(key, unicode.IsControl) || len(key) > SessionSendKeyMaxBytes {
		return "", refuseSend(SessionSendRefusalID, "the key is blank, has a control character or is over %d bytes", SessionSendKeyMaxBytes)
	}
	return key, nil
}

func sendProject(rights CanonicalScope, named string) (string, error) {
	switch {
	case named == "" && len(rights.Projects) == 1:
		return rights.Projects[0], nil
	case named == "" || named == noProject:
		return noProject, nil
	case !slices.Contains(rights.Projects, named):
		return "", refuseSend(SessionSendRefusalProject, "the token does not name the project")
	}
	return named, nil
}

func (s SessionSender) stamp(project string) []byte {
	stamp := newMarkObject().text("session_id", s.Session)
	if slices.ContainsFunc(s.Rights.Projects, func(own string) bool { return own != project }) {
		return stamp.bytes()
	}
	for _, field := range [][2]string{{"machine", s.Machine}, {"cwd", s.Cwd}, {"title", s.Title}} {
		if field[1] != "" && utf8.ValidString(field[1]) {
			stamp.text(field[0], field[1])
		}
	}
	if len(s.Roles) > 0 {
		stamp.raw("roles", markList(s.Roles, func(role string) []byte { return appendJSONString(nil, role) }))
	}
	return stamp.bytes()
}

func (s SessionSender) envelope(said SessionSendText, names SessionSendNames, topic, dedupeKey string, stamp []byte) ([]byte, error) {
	summary := OneLineSummary(said.Text)
	source := s.Session
	if s.Subagent != "" {
		source = s.Subagent
	}
	text := newMarkObject().
		text("event_id", names.ID).
		text("source", "agent").
		text("source_event_id", names.ID).
		text("source_session", source).
		text("topic", topic).
		text("dedupe_key", dedupeKey)
	text.raw("issued_at", fmt.Append(nil, names.At))
	if said.ExpiresAt != nil {
		text.raw("expires_at", fmt.Append(nil, *said.ExpiresAt))
	}
	text.text("payload_summary", summary)
	if said.Text != summary {
		text.text("payload", said.Text)
	}
	text.text("trace_id", names.ID).raw("sender", stamp)
	for _, field := range [][2]string{{"in_reply_to", said.InReplyTo}, {"supersedes", said.Supersedes}, {"urgency", said.Urgency}} {
		if field[1] != "" {
			text.text(field[0], field[1])
		}
	}
	switch said.ExpectsReply {
	case "":
	case expectsReplyFalse:
		text.boolean("expects_reply", false)
	default:
		text.text("expects_reply", said.ExpectsReply)
	}
	body := text.bytes()
	if _, err := ReadEnvelope(body); err != nil {
		return nil, refuseSend(SessionSendRefusalMessage, "no reader takes the envelope")
	}
	return body, nil
}

func sessionSendSubjectMaxBytes(session string) int {
	reply := len(SessionInboxPrefix) + len(session) + len(".") + digestHexLength + NativeReplySuffixMaxBytes
	return min(SubjectMaxBytes, NatsMaxControlLineBytes-len("HPUB    \r\n")-reply-2*NatsSizeFieldMaxDigits)
}

func (s SessionSender) stored(said SessionSendText, names SessionSendNames, project, subject, dedupeKey string) (SessionSend, error) {
	if len(subject) > sessionSendSubjectMaxBytes(s.Session) {
		return SessionSend{}, refuseSend(SessionSendRefusalTarget, "the address is too long")
	}
	body, err := s.envelope(said, names, subject, dedupeKey, s.stamp(project))
	if err != nil {
		return SessionSend{}, err
	}
	if size := len(appendJSONString(nil, string(body))); size > CopyTextMaxBytes {
		return SessionSend{}, refuseSend(SessionSendRefusalTooLarge, "%d bytes as its reader gets it, more than %d", size, CopyTextMaxBytes)
	}
	publicationID := dedupeKey + ":" + subject + ":" + names.ID
	return SessionSend{
		ID: names.ID, PublicationID: publicationID, Subject: subject, Body: body,
		Headers: Headers{{HeaderNatsMsgID, publicationID}, {HeaderNatsExpectedStream, SessionSendStream}},
	}, nil
}

// AgentSend is a message to an agent, which the session stores in the log itself.
//
// It refuses a message whose reader could not be handed it whole: what counts is its text as the one JSON
// string of a mailbox copy, at most CopyTextMaxBytes. It refuses a text with a delivery mode that DeliveryMode
// cannot read, since the reader drops that message and tells nobody, and any mode to or from a subagent, as the
// listener does. It cannot know whether the agent takes a mode that can be read. An agent that does not drops
// the message too, and the sender hears nothing of it.
func AgentSend(sender SessionSender, to AgentSendTarget, said SessionSendText, names SessionSendNames) (SessionSend, error) {
	if err := sender.check(); err != nil {
		return SessionSend{}, err
	}
	key, err := names.key()
	if err != nil {
		return SessionSend{}, err
	}
	project, err := sendProject(sender.Rights, to.Project)
	if err != nil {
		return SessionSend{}, err
	}
	owner, _ := TaskSubagentOwner(to.Session)
	toSubagent := strings.HasPrefix(to.Session, TaskSubagentPrefix)
	if !ValidSubjectToken(to.Session) || to.Session == takeoverTarget || toSubagent && !ValidSubjectToken(owner) {
		return SessionSend{}, refuseSend(SessionSendRefusalTarget, "the target is no address of an agent")
	}
	if OneLineSummary(said.Text) != said.Text {
		mode, err := DeliveryMode(said.Text)
		if err != nil {
			return SessionSend{}, refuseSend(SessionSendRefusalMessage, "its delivery mode cannot be read")
		}
		if mode != "" && (toSubagent || sender.Subagent != "") {
			return SessionSend{}, refuseSend(SessionSendRefusalMessage, "a message to or from a subagent asks for no delivery mode")
		}
	}
	return sender.stored(said, names, project, agentTopicPrefix+project+"."+to.Session, "agent."+to.Session+"."+key)
}

// IsTeamTopic reports whether topic is one that an agent can write to for every agent that follows it: a
// team's, and no program's.
func IsTeamTopic(topic string) bool {
	parts, ok := strings.CutPrefix(topic, TeamTopicPrefix)
	_, refused := RefusedSubjectPart(parts)
	return ok && !refused && !strings.HasPrefix(topic, ProgramTopicPrefix)
}

// MaySendToTeams reports whether the authority lets a session write to a team's topic: only whoever may
// follow one.
func (a TokenAnswer) MaySendToTeams() bool {
	return a.MaySend() && a.Member == TokenMemberFull
}

// TeamSend is a message to all who follow topic, which the session stores in the log itself. The topic is a
// team's, notifications.team.<name> with more parts behind it where the team has them. A subagent sends to
// none. AgentSendOutcome reads the answer, and the size is bound as in AgentSend.
func TeamSend(sender SessionSender, topic string, said SessionSendText, names SessionSendNames) (SessionSend, error) {
	if err := sender.check(); err != nil {
		return SessionSend{}, err
	}
	if sender.Subagent != "" {
		return SessionSend{}, refuseSend(SessionSendRefusalSender, "a subagent sends to no team")
	}
	if !sender.Rights.MaySendToTeams() {
		return SessionSend{}, refuseSend(SessionSendRefusalNotAllowed, "the token gives no right to send to a team's topic")
	}
	key, err := names.key()
	if err != nil {
		return SessionSend{}, err
	}
	if !IsTeamTopic(topic) {
		return SessionSend{}, refuseSend(SessionSendRefusalTarget, "the topic is no team's")
	}
	return sender.stored(said, names, noProject, topic, "publish."+key)
}

// RoleSend is a message to a role, which the session asks the role service to store. The service judges the
// role's project by the session's rights, and writes the sender, the times and the ids of the message
// itself.
func RoleSend(sender SessionSender, to RoleSendTarget, said SessionSendText, names SessionSendNames) (SessionSend, error) {
	if err := sender.check(); err != nil {
		return SessionSend{}, err
	}
	if sender.Subagent != "" {
		return SessionSend{}, refuseSend(SessionSendRefusalSender, "a subagent sends to no role")
	}
	key, err := names.key()
	if err != nil {
		return SessionSend{}, err
	}
	if _, err := RoleMailboxSubject(to.Project, to.Role); err != nil {
		return SessionSend{}, refuseSend(SessionSendRefusalTarget, "the project and the role name no mailbox of a role")
	}
	publicationID := "publish." + key
	stamp := newMarkObject().text("session_id", sender.Session).bytes()
	envelope, err := sender.envelope(said, names, roleTopicPrefix+to.Project+"."+to.Role, publicationID, stamp)
	if err != nil {
		return SessionSend{}, err
	}
	request := RoleSendRequest{
		PublicationID: publicationID, Role: to.Role, Project: to.Project, Envelope: envelope, DeliveryMode: to.DeliveryMode,
		Authority: RoleRequestAuthority{Scope: &sender.Rights},
	}
	if to.Project != noProject {
		request.Projects = []string{to.Project}
	}
	if to.DeliveryMode == "" {
		request.DeliveryMode = RoleDeliveryOrdinary
	}
	if size := RoleSendRequestBytes(request); size > RoleServiceRequestMaxBytes {
		return SessionSend{}, refuseSend(SessionSendRefusalTooLarge, "a request of %d bytes, more than %d", size, RoleServiceRequestMaxBytes)
	}
	body, err := EncodeRoleSendRequest(request)
	if err != nil {
		return SessionSend{}, err
	}
	contextID, err := sender.Rights.ContextID(sender.Session)
	if err != nil {
		return SessionSend{}, err
	}
	subject, err := RoleSendSubject(RoleCallerSession, sender.Session, contextID)
	if err != nil {
		return SessionSend{}, err
	}
	return SessionSend{ID: names.ID, PublicationID: publicationID, Subject: subject, Body: body}, nil
}

// SessionSendReply is what came back for one try. Status is the NATS status of an answer without a body, and
// ErrorCode is a service's error code.
type SessionSendReply struct {
	Status    string
	ErrorCode string
	Body      []byte
}

// SessionSendState is what became of one try.
type SessionSendState string

const (
	// SessionSendStored is a message that the log holds. The program forgets it.
	SessionSendStored SessionSendState = "stored"
	// SessionSendRefusedForGood is a try that stored nothing, and no later one will. The program forgets
	// the message and tells the agent. Where an earlier try of it had no answer, that one can have stored
	// it, so the agent hears that the message may be stored; else it hears that it is not.
	//
	// The hub tells SessionSendRefusalOutsideGrant as an error of the connection, never as an answer, so
	// the program finds the message by its subject. It happens to a message that was kept while the
	// session's rights became fewer.
	SessionSendRefusedForGood SessionSendState = "refused"
	// SessionSendAgain is a try that says nothing of the message. The program keeps the message and sends
	// the same bytes again.
	SessionSendAgain SessionSendState = "again"
)

// SessionSendOutcome is what became of one try. Reason is set for SessionSendRefusedForGood and
// SessionSendAgain, and AfterMs is the least wait that the answer asks for, 0 for none. Repeat says that an
// earlier try had stored the message. Sequence is set for a stored message to an agent, EventID for one to a
// role, and Holder where the role service names the role's holder.
type SessionSendOutcome struct {
	State    SessionSendState
	Reason   string
	AfterMs  uint64
	Repeat   bool
	Sequence uint64
	EventID  string
	Holder   *RoleSendHolder
}

func sendAgain(reason string) SessionSendOutcome {
	return SessionSendOutcome{State: SessionSendAgain, Reason: reason}
}

const noRespondersStatus = "503"

var limitsReached = []string{
	"maximum messages exceeded",
	"maximum bytes exceeded",
	"maximum messages per subject exceeded",
}

// PublishErrorReason is what JetStream's error code with its description means for a publish: a refusal for
// good, one of the SessionSendRefusal words, or else one of the SessionSendWait words.
func PublishErrorReason(code int, description string) (reason string, refused bool) {
	switch code {
	case 10054, 10097:
		return SessionSendRefusalTooLarge, true
	case 10060:
		return SessionSendRefusalUncaptured, true
	case 10077:
		if description == "message too large" {
			return SessionSendRefusalTooLarge, true
		}
		if slices.Contains(limitsReached, description) {
			return SessionSendWaitStreamFull, false
		}
	case 10158:
		return SessionSendWaitInProcess, false
	}
	return SessionSendWaitStreamError, false
}

func jsWholeNumber(raw json.RawMessage) (uint64, bool) {
	number, ok := jsNumber(raw)
	if !ok || number != math.Trunc(number) || number < 0 || number > JSONSequenceMax {
		return 0, false
	}
	return uint64(number), true
}

// AgentSendOutcome reads the stream's answer to AgentSend or TeamSend. An answer that is not the stream's
// says nothing of the message.
func AgentSendOutcome(reply SessionSendReply) SessionSendOutcome {
	if reply.Status == noRespondersStatus && len(reply.Body) == 0 {
		return sendAgain(SessionSendWaitUnconfirmed)
	}
	if !json.Valid(reply.Body) {
		return sendAgain(SessionSendWaitNoAcknowledgement)
	}
	answer, _ := jsObjectMembers(reply.Body)
	if stated, ok := answer["error"]; ok {
		fault, _ := jsObjectMembers(stated.value)
		code, _ := jsWholeNumber(fault["err_code"].value)
		var description string
		_ = json.Unmarshal(fault["description"].value, &description)
		if reason, refused := PublishErrorReason(int(code), description); refused {
			return SessionSendOutcome{State: SessionSendRefusedForGood, Reason: reason}
		} else {
			return sendAgain(reason)
		}
	}
	var stream string
	sequence, whole := jsWholeNumber(answer["seq"].value)
	if json.Unmarshal(answer["stream"].value, &stream) != nil || stream != SessionSendStream || !whole || sequence == 0 {
		return sendAgain(SessionSendWaitNoAcknowledgement)
	}
	return SessionSendOutcome{State: SessionSendStored, Sequence: sequence, Repeat: string(answer["duplicate"].value) == "true"}
}

var refusedRequestCodes = []string{"400", "403", "409"}

// RoleSendOutcome reads the role service's answer to the RoleSend whose PublicationID is publicationID. An
// answer about another message says nothing of this one.
func RoleSendOutcome(publicationID string, reply SessionSendReply) SessionSendOutcome {
	if reply.ErrorCode != "" {
		if slices.Contains(refusedRequestCodes, reply.ErrorCode) {
			return SessionSendOutcome{State: SessionSendRefusedForGood, Reason: SessionSendRefusalRoleService}
		}
		return sendAgain(SessionSendWaitServiceError)
	}
	if reply.Status == noRespondersStatus && len(reply.Body) == 0 {
		return sendAgain(SessionSendWaitUnconfirmed)
	}
	answer, err := DecodeRoleSendAnswer(reply.Body)
	if err != nil || answer.PublicationID != publicationID {
		return sendAgain(SessionSendWaitNoAcknowledgement)
	}
	switch answer.Outcome {
	case RoleSendOutcomeDelivered, RoleSendOutcomeStored:
		return SessionSendOutcome{State: SessionSendStored, EventID: answer.EventID, Holder: answer.Holder}
	case RoleSendOutcomeRefused, RoleSendOutcomeEnded:
		return SessionSendOutcome{State: SessionSendRefusedForGood, Reason: answer.Reason, Holder: answer.Holder}
	case RoleSendOutcomeUnavailable:
		return SessionSendOutcome{State: SessionSendAgain, Reason: cmp.Or(answer.Reason, SessionSendWaitUnavailable), AfterMs: answer.RetryAfterMS}
	}
	return sendAgain(SessionSendWaitNoAcknowledgement)
}

// SessionSendPause is the pause before the next try, after tries tries without a word and an answer that
// asked for afterMs.
func SessionSendPause(tries int, afterMs uint64) time.Duration {
	pause := time.Duration(SessionSendPauseFirstMs) * time.Millisecond
	most := time.Duration(SessionSendPauseMaxMs) * time.Millisecond
	for range tries - 1 {
		if pause = 2 * pause; pause >= most {
			break
		}
	}
	asked := time.Duration(min(afterMs, uint64(math.MaxInt64/time.Millisecond))) * time.Millisecond
	return max(min(pause, most), asked)
}

// SessionSendFits reports whether a program that has kept messages of keptBytes bytes in all has room for
// one of size bytes more.
func SessionSendFits(kept, keptBytes, size int) bool {
	return kept < SessionSendKeptMax && keptBytes+size <= SessionSendKeptMaxBytes
}
