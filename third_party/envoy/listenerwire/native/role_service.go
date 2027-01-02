package native

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	RoleServiceName = "envoy-roles"
	RolePassSubject = "envoy.roles.v1.pass.send"
	RolePassQueue   = "envoy-role-pass"
)

const rolePassProtocol = 1

// CanonicalScope is the authority that a role request states: the same object as in a session's token
// answer. A client reads that answer's values and states them in the one text of EncodeTokenAnswer.
type CanonicalScope = TokenAnswer

// MaySend reports whether the authority permits a role send. Authentication does not imply it.
func (a TokenAnswer) MaySend() bool {
	return slices.Contains([]string{RoleScopeNamed, RoleScopePerson, RoleScopePublic, RoleScopeAll}, a.Scope) && !a.ReadOnly && !a.ApproveOnly
}

// VerifiedDelegatedCaller holds the selected fields of a caller, as its sign-in proved them. A listener
// alone states a caller of kind RoleCallerUnnamed, whose send names no session and whose Identity is
// RoleUnnamedIdentity, or one whose OnBehalfOf is RoleUnverified, which nobody proved. A delegated
// caller holds no caller of its own, so a delegation cannot delegate again.
type VerifiedDelegatedCaller struct {
	Kind     string         `json:"kind"`
	Identity string         `json:"identity"`
	Session  string         `json:"session"`
	Process  string         `json:"process"`
	Scope    CanonicalScope `json:"scope"`
}

// RoleServiceOnBehalfOf is the OnBehalfOf of a service that sends as itself, and of a listener's
// ceiling.
func RoleServiceOnBehalfOf(kind, identity string) string {
	return kind + ":" + identity
}

// RoleServiceDispatchScope is what the Dispatch of machineID states with each role send: every
// project, in its own name. It refuses a machine id that a send subject or the authority cannot hold.
func RoleServiceDispatchScope(machineID string) (CanonicalScope, error) {
	if _, err := RoleSendSubject(RoleCallerDispatch, machineID, ""); err != nil {
		return CanonicalScope{}, err
	}
	scope := CanonicalScope{Scope: RoleScopeAll, Projects: []string{}, OnBehalfOf: RoleServiceOnBehalfOf(RoleCallerDispatch, machineID)}
	if _, err := EncodeTokenAnswer(scope); err != nil {
		return CanonicalScope{}, err
	}
	return scope, nil
}

// RoleRequestAuthority is the scope metadata of a role service request: a direct caller's Scope, or
// a listener's Ceiling with the caller that it delegates, if any. A listener's authority holds no
// Member, in neither of the two: its context id covers none, so nothing would prove the word.
type RoleRequestAuthority struct {
	Scope     *CanonicalScope          `json:"scope,omitempty"`
	Ceiling   *CanonicalScope          `json:"ceiling,omitempty"`
	Delegated *VerifiedDelegatedCaller `json:"delegated,omitempty"`
}

// RoleServiceCaller is the identity that a request subject states. ContextID is empty for every
// kind but a session and a listener.
type RoleServiceCaller struct {
	Kind      string
	Identity  string
	ContextID string
}

// RoleSendRequest is a role send. PublicationID is the id that the stream drops a repeat by. It is
// the envelope's dedupe_key, where one that begins with "publish." is the listener's publish
// route's idempotency_key without that prefix and any other is the route's dedupe_key; or, from a
// caller of kind dispatch alone, the message id of a second or later kept attempt of that key. The
// role service holds this rule, since a decoder does not know the caller. Whoever passes on a send of a
// caller of kind RoleCallerUnnamed puts a digest of its text into the id, because all such callers whom
// nobody verified are one sender to the role service, which takes a second text under one id for a
// repeat. Projects are projects that the message names, sorted by their bytes, each once, at most
// RoleSendProjectsMax: of an item of Dispatch, its own project and the second one that an event of two
// projects names. The Envelope can name more, such as the private projects that protect the item, and the
// role service judges by each that the Envelope names, however many they are. Projects is no right: the
// caller's rights are in Authority alone. The Envelope bytes are carried unchanged; the stored message
// keeps the envelope's event_id for a caller of kind dispatch alone, and for every other caller the
// listener makes one, which the answer names.
type RoleSendRequest struct {
	PublicationID string
	Role          string
	Project       string
	Projects      []string
	Envelope      []byte
	DeliveryMode  string
	Authority     RoleRequestAuthority
}

// RoleAuthorityError is a send whose authority alone is at fault: missing, unreadable, without a
// member, with one that this build does not know, or that of a caller that names no session beside an
// envelope that names one. The rest of the request was read. Its text names the member and the rule,
// and never a value of the authority, since services log it.
type RoleAuthorityError struct{ fault error }

func (e *RoleAuthorityError) Error() string { return e.fault.Error() }

// RoleSendHolder is the holder that a send answer names. Process, HolderEpoch and HolderState are
// zero where the answer does not state them.
type RoleSendHolder struct {
	Session     string
	Process     string
	HolderEpoch uint64
	HolderState string
}

// RoleSendAnswer is a role send's answer. EventID is the stored message's event_id, set for delivered
// and stored alone, and on a repeat that of the first try. A delivered answer has no Holder only
// where the listener hides the holder from the caller. RoleUnavailableMaybeStored says that the
// message may be stored: the caller repeats the send under the same id. RoleSendRefusalKeyTaken
// says that the id already holds another sender's message. RoleSendOutcomeEnded says that the first
// message under this id has ended unread, so the caller must not send it again; it has a Reason and
// no Holder, EventID or RetryAfterMS.
type RoleSendAnswer struct {
	PublicationID string
	Outcome       string
	EventID       string
	Reason        string
	Holder        *RoleSendHolder
	RetryAfterMS  uint64
}

// RolePassRequest is a role send that the role service hands to a listener. PublicationID, Envelope
// and DeliveryMode are the send request's, and Caller is the caller that the role service verified,
// which is never a listener: a listener names the caller that it delegates.
type RolePassRequest struct {
	PublicationID string
	Envelope      []byte
	DeliveryMode  string
	Caller        VerifiedDelegatedCaller
}

// RolePassAnswer is the listener's answer to a RolePassRequest, as its publish route would have
// answered: the HTTP status, the JSON object of the body, and the Retry-After in milliseconds, 0
// for none.
type RolePassAnswer struct {
	Status       int
	Body         json.RawMessage
	RetryAfterMS uint64
}

var roleServiceVerbPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

var roleDelegatedKinds = []string{RoleCallerSession, RoleCallerDispatch, RoleCallerDaemon, RoleCallerOperator, RoleCallerUnnamed}

func roleCallerSuffix(kind, identity, contextID string) (string, error) {
	if kind == RoleCallerUnnamed || !slices.Contains(roleCallerKinds, kind) || !ValidSubjectToken(identity) ||
		kind == RoleCallerSession && !ValidNativeSessionID(identity) {
		return "", fmt.Errorf("native: %q %q is no role service caller", kind, identity)
	}
	if kind == RoleCallerSession || kind == RoleCallerListener {
		if !ValidContextID(contextID) {
			return "", fmt.Errorf("native: a %s caller's subject ends in its context id", kind)
		}
		return kind + "." + identity + "." + contextID, nil
	}
	if contextID != "" {
		return "", fmt.Errorf("native: a %s caller's subject has no context id", kind)
	}
	return kind + "." + identity, nil
}

// RoleServiceSubject is envoy.roles.v1.<verb>.<kind>.<identity>, followed by the context id of a
// session or a listener.
func RoleServiceSubject(verb, kind, identity, contextID string) (string, error) {
	if !roleServiceVerbPattern.MatchString(verb) {
		return "", fmt.Errorf("native: %q is no role service verb", verb)
	}
	suffix, err := roleCallerSuffix(kind, identity, contextID)
	if err != nil {
		return "", err
	}
	return bounded(RoleServicePrefix + verb + "." + suffix)
}

// RoleSendSubject is a caller's role send subject.
func RoleSendSubject(kind, identity, contextID string) (string, error) {
	return RoleServiceSubject(RoleSendVerb, kind, identity, contextID)
}

// RoleServiceReplyPrefix is the prefix of the replies that a caller takes from the role service,
// which each of them extends. It lies below the caller's inbox, whose other replies the role service
// may not publish. A listener's holds RoleReplyToken before its context id: the token after its
// identity can also be the word of a store account (natsgrant.ListenerAccountReplyPattern), so the
// role service's own word stands there.
func RoleServiceReplyPrefix(kind, identity, contextID string) (string, error) {
	suffix, err := roleCallerSuffix(kind, identity, contextID)
	if err != nil {
		return "", err
	}
	if kind == RoleCallerListener {
		return bounded(inboxRoot + kind + "." + identity + "." + RoleReplyToken + "." + contextID)
	}
	return bounded(inboxRoot + suffix + "." + RoleReplyToken)
}

// ParseRoleServiceSubject reads the verb and caller of a subject that RoleServiceSubject builds.
func ParseRoleServiceSubject(subject string) (verb string, caller RoleServiceCaller, ok bool) {
	rest, ok := strings.CutPrefix(subject, RoleServicePrefix)
	if !ok {
		return "", RoleServiceCaller{}, false
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 && len(parts) != 4 {
		return "", RoleServiceCaller{}, false
	}
	caller = RoleServiceCaller{Kind: parts[1], Identity: parts[2]}
	if len(parts) == 4 {
		caller.ContextID = parts[3]
	}
	built, err := RoleServiceSubject(parts[0], caller.Kind, caller.Identity, caller.ContextID)
	if err != nil || built != subject {
		return "", RoleServiceCaller{}, false
	}
	return parts[0], caller, true
}

// ValidRoleServiceReply reports whether reply is a literal subject under caller's own reply prefix.
func ValidRoleServiceReply(reply string, caller RoleServiceCaller) bool {
	prefix, err := RoleServiceReplyPrefix(caller.Kind, caller.Identity, caller.ContextID)
	if err != nil || len(reply) > SubjectMaxBytes || !strings.HasPrefix(reply, prefix+".") {
		return false
	}
	_, refused := RefusedSubjectPart(reply)
	return !refused
}

func readRoleWord(r *recordReader, key string, words []string) string {
	var value string
	if r.decode(key, &value, "a string") && !slices.Contains(words, value) {
		r.fail("%s is none of %s", key, strings.Join(words, ", "))
	}
	return value
}

func readRoleScope(r *recordReader) CanonicalScope {
	scope := readTokenAnswer(r)
	readRoleWord(r, "scope", roleScopeKinds)
	return scope
}

func readProvedScope(r *recordReader) CanonicalScope {
	scope := readRoleScope(r)
	if scope.OnBehalfOf == RoleUnverified {
		r.fail("on_behalf_of is %s, which a listener states of its caller alone", RoleUnverified)
	}
	return scope
}

func readRoleDelegated(r *recordReader) VerifiedDelegatedCaller {
	r.keys([]string{"kind", "identity", "session", "process", "scope"})
	caller := VerifiedDelegatedCaller{
		Kind:     readRoleWord(r, "kind", roleDelegatedKinds),
		Identity: r.matching("identity", ValidSubjectToken, "one identity token"),
		Process:  r.text("process", PresenceClientInstanceIDMaxBytes, false),
		Scope:    readRoleScope(r.object("scope", r.fields["scope"])),
	}
	r.decode("session", &caller.Session, "a string")
	session := ""
	if caller.Kind == RoleCallerSession {
		session = caller.Identity
	}
	if caller.Session != session || session != "" && !ValidNativeSessionID(session) {
		r.fail("session does not match the caller's kind and identity")
	}
	if caller.Kind == RoleCallerUnnamed && caller.Identity != RoleUnnamedIdentity {
		r.fail("identity of a caller of kind %s is not %s", RoleCallerUnnamed, RoleUnnamedIdentity)
	}
	if caller.Scope.OnBehalfOf == RoleUnverified {
		if caller.Kind != RoleCallerSession && caller.Kind != RoleCallerUnnamed {
			r.fail("on_behalf_of is %s for a caller of kind %s", RoleUnverified, caller.Kind)
		}
		if caller.Scope.Scope != RoleScopePublic || len(caller.Scope.Projects) > 0 {
			r.fail("an unverified caller has another scope than public with no projects")
		}
	}
	return caller
}

func readPassedCaller(r *recordReader) VerifiedDelegatedCaller {
	caller := readRoleDelegated(r.object("caller", r.fields["caller"]))
	if caller.Kind == RoleCallerUnnamed || caller.Scope.OnBehalfOf == RoleUnverified {
		r.fail("caller is nobody whom the role service verified")
	}
	return caller
}

func readRoleAuthority(r *recordReader) RoleRequestAuthority {
	r.keys(nil, "scope", "ceiling", "delegated")
	var authority RoleRequestAuthority
	if r.has("scope") {
		if r.has("ceiling") || r.has("delegated") {
			r.fail("a direct scope beside a listener's authority")
		}
		authority.Scope = new(readProvedScope(r.object("scope", r.fields["scope"])))
		return authority
	}
	if !r.has("ceiling") {
		r.fail("missing field scope or ceiling")
		return authority
	}
	authority.Ceiling = new(readProvedScope(r.object("ceiling", r.fields["ceiling"])))
	if r.has("delegated") {
		authority.Delegated = new(readRoleDelegated(r.object("delegated", r.fields["delegated"])))
	}
	if authority.Ceiling.Member != "" || authority.Delegated != nil && authority.Delegated.Scope.Member != "" {
		r.fail("a listener's authority states member")
	}
	return authority
}

func (a RoleRequestAuthority) namesNoSession() bool {
	return a.Delegated != nil && a.Delegated.Kind == RoleCallerUnnamed
}

func decodeRoleAuthority(raw []byte) (RoleRequestAuthority, error) {
	r := readRecord("role authority", raw, RoleAuthorityMaxBytes)
	authority := readRoleAuthority(r)
	if err := r.failed(); err != nil {
		return RoleRequestAuthority{}, err
	}
	return authority, nil
}

func encodeRoleAuthority(authority RoleRequestAuthority, decode func([]byte) (RoleRequestAuthority, error)) ([]byte, error) {
	if authority.Delegated != nil {
		if err := checkRoleCallerText(*authority.Delegated); err != nil {
			return nil, err
		}
	}
	return checkedRoleRecord(authority, decode)
}

// DecodeRoleRequestAuthority strictly decodes the scope metadata of a call other than a send, which
// goes in its header. It refuses a caller of kind RoleCallerUnnamed, which a send alone names, in its
// own body.
func DecodeRoleRequestAuthority(raw []byte) (RoleRequestAuthority, error) {
	authority, err := decodeRoleAuthority(raw)
	if err == nil && authority.namesNoSession() {
		return RoleRequestAuthority{}, fmt.Errorf("native: role authority: delegated is of kind %s, which a send alone names", RoleCallerUnnamed)
	}
	return authority, err
}

// EncodeRoleRequestAuthority encodes scope metadata that DecodeRoleRequestAuthority takes back.
func EncodeRoleRequestAuthority(authority RoleRequestAuthority) ([]byte, error) {
	return encodeRoleAuthority(authority, DecodeRoleRequestAuthority)
}

func checkRoleCallerText(caller VerifiedDelegatedCaller) error {
	for _, text := range []string{caller.Kind, caller.Identity, caller.Session, caller.Process} {
		if !utf8.ValidString(text) {
			return fmt.Errorf("native: a role caller's text is not UTF-8: %q", text)
		}
	}
	return nil
}

func checkedRoleRecord[T any](wire any, decode func([]byte) (T, error), texts ...string) ([]byte, error) {
	body, err := encodeRecord(wire, texts...)
	if err != nil {
		return nil, err
	}
	if _, err := decode(body); err != nil {
		return nil, err
	}
	return body, nil
}

// ListenerContextID is a listener's context id: the lowercase hex SHA-256 of the JSON array
// [RoleListenerContextDomain, id, scope, read_only, approve_only, projects, owner,
// binding_generation, on_behalf_of], whose domain keeps it apart from every session's context id. It
// refuses a ceiling with a Member.
func ListenerContextID(identity string, ceiling CanonicalScope) (string, error) {
	if !ValidSubjectToken(identity) {
		return "", fmt.Errorf("native: listener identity %q is not one subject token", identity)
	}
	if _, err := EncodeRoleRequestAuthority(RoleRequestAuthority{Ceiling: &ceiling}); err != nil {
		return "", err
	}
	text := []byte{'['}
	text = appendJSONString(text, RoleListenerContextDomain)
	text = appendJSONString(append(text, ','), identity)
	text = appendJSONString(append(text, ','), ceiling.Scope)
	text = strconv.AppendBool(append(text, ','), ceiling.ReadOnly)
	text = strconv.AppendBool(append(text, ','), ceiling.ApproveOnly)
	text = append(text, ',', '[')
	for i, project := range ceiling.Projects {
		if i > 0 {
			text = append(text, ',')
		}
		text = appendJSONString(text, project)
	}
	text = appendJSONString(append(text, ']', ','), ceiling.Owner)
	text = strconv.AppendUint(append(text, ','), ceiling.BindingGeneration, 10)
	text = appendJSONString(append(text, ','), ceiling.OnBehalfOf)
	return plainDigest(string(append(text, ']'))), nil
}

func delegatedWithin(ceiling, scope CanonicalScope) bool {
	if scope.Scope == RoleScopeAll || scope.MaySend() && !ceiling.MaySend() {
		return false
	}
	return ceiling.Scope == RoleScopeAll || !slices.ContainsFunc(scope.Projects, func(project string) bool {
		return !slices.Contains(ceiling.Projects, project)
	})
}

// ValidateRoleAuthority proves the scope that a request states against the caller of its subject.
// A session's scope hashes to its context id, and a listener's ceiling to its own; a trusted
// service's scope equals trustedScope, its configured authority. It proves authority only: the
// caller checks CanonicalScope.MaySend before a send. A delegation never exceeds its listener's
// ceiling in the projects that it names, but a scope such as public reaches further than it names.
// So the ceiling comes back too, nil for a caller that is no listener, and whoever decides about a
// project holds the call to it.
func ValidateRoleAuthority(caller RoleServiceCaller, authority RoleRequestAuthority, trustedScope *CanonicalScope) (verified VerifiedDelegatedCaller, ceiling *CanonicalScope, err error) {
	refuse := func() (VerifiedDelegatedCaller, *CanonicalScope, error) {
		return VerifiedDelegatedCaller{}, nil, fmt.Errorf("native: the authority of %s %s does not match its verified context or configured scope", caller.Kind, caller.Identity)
	}
	if _, err := roleCallerSuffix(caller.Kind, caller.Identity, caller.ContextID); err != nil {
		return VerifiedDelegatedCaller{}, nil, err
	}
	body, err := encodeRoleAuthority(authority, decodeRoleAuthority)
	if err != nil {
		return VerifiedDelegatedCaller{}, nil, err
	}
	if authority, err = decodeRoleAuthority(body); err != nil {
		return VerifiedDelegatedCaller{}, nil, err
	}
	verified = VerifiedDelegatedCaller{Kind: caller.Kind, Identity: caller.Identity}
	if caller.Kind == RoleCallerListener {
		if authority.Ceiling == nil {
			return refuse()
		}
		contextID, err := ListenerContextID(caller.Identity, *authority.Ceiling)
		if err != nil || contextID != caller.ContextID {
			return refuse()
		}
		if authority.Delegated == nil {
			verified.Scope = *authority.Ceiling
			return verified, authority.Ceiling, nil
		}
		if !delegatedWithin(*authority.Ceiling, authority.Delegated.Scope) {
			return refuse()
		}
		return *authority.Delegated, authority.Ceiling, nil
	}
	if authority.Scope == nil {
		return refuse()
	}
	verified.Scope = *authority.Scope
	if caller.Kind == RoleCallerSession {
		contextID, err := verified.Scope.ContextID(caller.Identity)
		if err != nil || verified.Scope.Scope == RoleScopeAll || contextID != caller.ContextID {
			return refuse()
		}
		verified.Session = caller.Identity
		return verified, nil, nil
	}
	if trustedScope == nil {
		return refuse()
	}
	if configured, err := EncodeRoleRequestAuthority(RoleRequestAuthority{Scope: trustedScope}); err != nil || !bytes.Equal(configured, body) {
		return refuse()
	}
	return verified, nil, nil
}

// StatedEnvelope is envelope with an envelope's own members alone, each under its exact name, those of
// its sender among them, as a TypeScript reader takes them. A decoder of encoding/json also takes a
// member for a field whose name differs in case, so a program that decodes an envelope into a struct
// decodes this text. It is nil for a body that is no supported envelope.
func StatedEnvelope(envelope []byte) []byte {
	fields, err := ReadEnvelope(envelope)
	if err != nil {
		return nil
	}
	text, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return text
}

func readRoleEnvelope(r *recordReader) []byte {
	var envelope string
	if r.decode("envelope", &envelope, "a string") {
		if _, err := ReadEnvelope([]byte(envelope)); err != nil {
			r.fail("envelope is not a supported envelope: %v", err)
		}
	}
	return []byte(envelope)
}

func namesSourceSession(envelope []byte) bool {
	var session string
	fields, err := ReadEnvelope(envelope)
	return err == nil && json.Unmarshal(fields["source_session"], &session) == nil && session != ""
}

func readStatedAuthority(r *recordReader) RoleRequestAuthority {
	stated := r.fields["authority"]
	switch {
	case !r.has("authority"):
		r.fail("missing field authority")
	case len(stated) > RoleAuthorityMaxBytes:
		r.fail("authority is longer than %d bytes", RoleAuthorityMaxBytes)
	}
	if r.failed() != nil {
		return RoleRequestAuthority{}
	}
	authority := readRoleAuthority(r.object("authority", stated))
	if r.failed() == nil {
		if text, err := encodeRecord(authority); err != nil || !bytes.Equal(text, stated) {
			r.fail("authority is %s", notCanonical)
		}
	}
	return authority
}

// DecodeRoleSendRequest strictly decodes a role send, whose authority has the one text that
// EncodeRoleRequestAuthority writes for what it holds. Where the authority alone is at fault, it
// returns the request that it read, with no Authority, and a *RoleAuthorityError. Any other fault is
// an ordinary error, also beside a fault of the authority.
func DecodeRoleSendRequest(raw []byte) (RoleSendRequest, error) {
	r := readRecord("role send request", raw, RoleServiceRequestMaxBytes)
	r.keys([]string{"publication_id", "role", "project", "projects", "envelope", "delivery_mode"}, "authority")
	var request RoleSendRequest
	r.decode("role", &request.Role, "a string")
	r.decode("project", &request.Project, "a string")
	if _, err := RoleMailboxSubject(request.Project, request.Role); err != nil {
		r.fail("%v", err)
	}
	request.PublicationID = r.text("publication_id", RoleServiceTextMaxBytes, true)
	request.Envelope = readRoleEnvelope(r)
	request.Projects = readProjects(r, "projects", RoleSendProjectsMax)
	request.DeliveryMode = r.word("delivery_mode", roleDeliveryModes)
	if err := r.failed(); err != nil {
		return RoleSendRequest{}, err
	}
	authority := readStatedAuthority(r)
	if r.failed() == nil && authority.namesNoSession() && namesSourceSession(request.Envelope) {
		r.fail("the envelope names a source session, and its caller is of kind %s", RoleCallerUnnamed)
	}
	if err := r.failed(); err != nil {
		return request, &RoleAuthorityError{fault: err}
	}
	request.Authority = authority
	return request, nil
}

// EncodeRoleSendRequest encodes a role send that DecodeRoleSendRequest takes back.
func EncodeRoleSendRequest(request RoleSendRequest) ([]byte, error) {
	wire, err := roleSendWire(request)
	if err != nil {
		return nil, err
	}
	return checkedRoleRecord(wire, DecodeRoleSendRequest, request.PublicationID, request.Role, request.Project, string(request.Envelope))
}

// RoleSendRequestBytes is the size of request as EncodeRoleSendRequest encodes it, also where that is more
// than RoleServiceRequestMaxBytes, and 0 for one that has no encoding at any size.
func RoleSendRequestBytes(request RoleSendRequest) int {
	wire, err := roleSendWire(request)
	if err != nil {
		return 0
	}
	body, err := encodeRecord(wire, request.PublicationID, request.Role, request.Project, string(request.Envelope))
	if err != nil {
		return 0
	}
	return len(body)
}

func roleSendWire(request RoleSendRequest) (map[string]any, error) {
	authority, err := encodeRoleAuthority(request.Authority, decodeRoleAuthority)
	if err != nil {
		return nil, err
	}
	projects := request.Projects
	if projects == nil {
		projects = []string{}
	}
	return map[string]any{
		"publication_id": request.PublicationID,
		"role":           request.Role,
		"project":        request.Project,
		"projects":       projects,
		"envelope":       string(request.Envelope),
		"delivery_mode":  request.DeliveryMode,
		"authority":      json.RawMessage(authority),
	}, nil
}

func wordsOf[T ~string](values []T) []string {
	words := make([]string, len(values))
	for i, value := range values {
		words[i] = string(value)
	}
	return words
}

func readRoleSendHolder(r *recordReader) *RoleSendHolder {
	if !r.has("holder") {
		return nil
	}
	h := r.object("holder", r.fields["holder"])
	h.keys([]string{"session"}, "process", "holder_epoch", "holder_state")
	holder := &RoleSendHolder{Session: h.session("session")}
	if h.has("process") {
		holder.Process = h.text("process", PresenceClientInstanceIDMaxBytes, true)
	}
	if h.has("holder_epoch") {
		holder.HolderEpoch = h.integerWithin("holder_epoch", 1, JSONSequenceMax)
	}
	if h.has("holder_state") {
		holder.HolderState = h.word("holder_state", wordsOf(holderStates))
	}
	return holder
}

// DecodeRoleSendAnswer strictly decodes a send answer. A refusal and an ended message keep a reason
// that this build does not know, since the outcome holds all the same.
func DecodeRoleSendAnswer(raw []byte) (RoleSendAnswer, error) {
	r := readRecord("role send answer", raw, RoleServiceAnswerMaxBytes)
	answer := RoleSendAnswer{
		PublicationID: r.text("publication_id", RoleServiceTextMaxBytes, true),
		Outcome:       r.word("outcome", roleSendOutcomes),
	}
	required, optional := []string{"publication_id", "outcome"}, []string(nil)
	switch answer.Outcome {
	case RoleSendOutcomeDelivered:
		required, optional = append(required, "event_id"), []string{"holder"}
	case RoleSendOutcomeStored:
		required = append(required, "event_id")
	case RoleSendOutcomeRefused:
		answer.Reason = r.text("reason", RoleServiceTextMaxBytes, true)
		required = append(required, "reason")
		switch answer.Reason {
		case RoleSendRefusalHolderLapsed:
			required = append(required, "holder")
		case RoleSendRefusalSessionStopped:
			optional = []string{"holder"}
		}
	case RoleSendOutcomeUnavailable:
		required, optional = append(required, "retry_after_ms"), []string{"reason"}
	case RoleSendOutcomeEnded:
		answer.Reason = r.text("reason", RoleServiceTextMaxBytes, true)
		required = append(required, "reason")
	}
	r.keys(required, optional...)
	answer.Holder = readRoleSendHolder(r)
	if r.has("event_id") {
		answer.EventID = r.text("event_id", RoleServiceTextMaxBytes, true)
	}
	if answer.Outcome == RoleSendOutcomeUnavailable {
		if r.has("reason") {
			answer.Reason = r.word("reason", roleUnavailableReasons)
		}
		answer.RetryAfterMS = r.integerWithin("retry_after_ms", 1, JSONSequenceMax)
		if answer.Reason != RoleUnavailableSenderRateLimited && answer.RetryAfterMS != RoleUnavailableRetryMS {
			r.fail("retry_after_ms is not %d", RoleUnavailableRetryMS)
		}
	}
	if err := r.failed(); err != nil {
		return RoleSendAnswer{}, err
	}
	return answer, nil
}

func setRoleText(wire map[string]any, key, value string) {
	if value != "" {
		wire[key] = value
	}
}

func setRoleNumber(wire map[string]any, key string, value uint64) {
	if value != 0 {
		wire[key] = value
	}
}

// EncodeRoleSendAnswer encodes a send answer. It refuses a reason of a refusal or of an ended message
// outside the contract.
func EncodeRoleSendAnswer(answer RoleSendAnswer) ([]byte, error) {
	if answer.Outcome == RoleSendOutcomeRefused && !slices.Contains(roleSendRefusals, answer.Reason) ||
		answer.Outcome == RoleSendOutcomeEnded && !slices.Contains(roleEndedReasons, answer.Reason) {
		return nil, fmt.Errorf("native: role send answer: %q is no reason of %s", answer.Reason, answer.Outcome)
	}
	wire := map[string]any{"publication_id": answer.PublicationID, "outcome": answer.Outcome}
	setRoleText(wire, "event_id", answer.EventID)
	setRoleText(wire, "reason", answer.Reason)
	setRoleNumber(wire, "retry_after_ms", answer.RetryAfterMS)
	texts := []string{answer.PublicationID, answer.EventID}
	if h := answer.Holder; h != nil {
		holder := map[string]any{"session": h.Session}
		setRoleText(holder, "process", h.Process)
		setRoleNumber(holder, "holder_epoch", h.HolderEpoch)
		setRoleText(holder, "holder_state", h.HolderState)
		wire["holder"] = holder
		texts = append(texts, h.Process)
	}
	return checkedRoleRecord(wire, DecodeRoleSendAnswer, texts...)
}

func readRolePass(what string, raw []byte) *recordReader {
	r := readRecord(what, raw, 0)
	r.ignoreUnknown = true
	r.protocol(rolePassProtocol)
	return r
}

// DecodeRolePassRequest decodes a send that the role service hands over. It ignores a key that it
// does not know, so that a neighbouring release may add one, and refuses a missing or wrong value.
func DecodeRolePassRequest(raw []byte) (RolePassRequest, error) {
	r := readRolePass("role pass request", raw)
	r.keys([]string{"publication_id", "envelope", "delivery_mode", "caller"})
	request := RolePassRequest{
		PublicationID: r.text("publication_id", RoleServiceTextMaxBytes, true),
		Envelope:      readRoleEnvelope(r),
		DeliveryMode:  r.word("delivery_mode", roleDeliveryModes),
		Caller:        readPassedCaller(r),
	}
	if err := r.failed(); err != nil {
		return RolePassRequest{}, err
	}
	return request, nil
}

// EncodeRolePassRequest encodes a hand-over that DecodeRolePassRequest takes back.
func EncodeRolePassRequest(request RolePassRequest) ([]byte, error) {
	if err := checkRoleCallerText(request.Caller); err != nil {
		return nil, err
	}
	return checkedRoleRecord(map[string]any{
		"protocol":       rolePassProtocol,
		"publication_id": request.PublicationID,
		"envelope":       string(request.Envelope),
		"delivery_mode":  request.DeliveryMode,
		"caller":         request.Caller,
	}, DecodeRolePassRequest, request.PublicationID, string(request.Envelope))
}

// DecodeRolePassAnswer decodes a listener's answer to a hand-over. It ignores a key that it does not
// know, so that a neighbouring release may add one, and refuses a missing or wrong value.
func DecodeRolePassAnswer(raw []byte) (RolePassAnswer, error) {
	r := readRolePass("role pass answer", raw)
	r.keys([]string{"status", "body"})
	answer := RolePassAnswer{Status: int(r.integerWithin("status", 200, 599))}
	r.object("body", r.fields["body"])
	answer.Body = r.fields["body"]
	if r.has("retry_after_ms") {
		answer.RetryAfterMS = r.integerWithin("retry_after_ms", 1, JSONSequenceMax)
	}
	if err := r.failed(); err != nil {
		return RolePassAnswer{}, err
	}
	return answer, nil
}

// EncodeRolePassAnswer encodes an answer that DecodeRolePassAnswer takes back.
func EncodeRolePassAnswer(answer RolePassAnswer) ([]byte, error) {
	wire := map[string]any{"protocol": rolePassProtocol, "status": answer.Status, "body": answer.Body}
	setRoleNumber(wire, "retry_after_ms", answer.RetryAfterMS)
	return checkedRoleRecord(wire, DecodeRolePassAnswer)
}
