package native

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const legionTokenAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// The subjects of an operator's three calls to the catch-up service.
const (
	CatchupOperatorReportSubject    = CatchupPrefix + "report.operator"
	CatchupOperatorGiveAgainSubject = CatchupPrefix + "give_again.operator"
	CatchupOperatorSetPlaceSubject  = CatchupPrefix + "set_place.operator"
)

func ValidSubjectToken(token string) bool {
	return token != "" && utf8.ValidString(token) && !strings.ContainsFunc(token, func(r rune) bool {
		return r == '.' || r == '*' || r == '>' || unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

// RefusedSubjectPart returns the first part of subject between two dots that ValidSubjectToken refuses.
func RefusedSubjectPart(subject string) (part string, refused bool) {
	for part := range strings.SplitSeq(subject, ".") {
		if !ValidSubjectToken(part) {
			return part, true
		}
	}
	return "", false
}

// ValidRole reports whether role is one subject token of at most RoleMaxBytes bytes, a role that
// some project's mailbox subject can name.
func ValidRole(role string) bool {
	return len(role) <= RoleMaxBytes && ValidSubjectToken(role)
}

func ValidNativeSessionID(sid string) bool {
	return len(sid) <= NativeSessionIDMaxBytes && sessionIDPattern.MatchString(sid)
}

func checkNativeSessionID(sid string) error {
	if !ValidNativeSessionID(sid) {
		return fmt.Errorf("native: %q is not a session id of the native path", sid)
	}
	return nil
}

func ValidContextID(ctx string) bool {
	return isDigestHex(ctx)
}

func validLegionToken(token string) bool {
	return token != "" && strings.Trim(token, legionTokenAlphabet) == ""
}

func legionTokenProject(token string) (string, bool) {
	if !validLegionToken(token) {
		return "", false
	}
	project := strings.ToUpper(token)
	return project, projectKeyPattern.MatchString(project)
}

func underContext(prefix, sid, ctx string) (string, error) {
	if err := checkNativeSessionID(sid); err != nil {
		return "", err
	}
	if !ValidContextID(ctx) {
		return "", fmt.Errorf("native: %q is not a context id", ctx)
	}
	return prefix + sid + "." + ctx, nil
}

func bounded(subject string) (string, error) {
	if len(subject) > SubjectMaxBytes {
		return "", fmt.Errorf("native: a subject of %d bytes, past %d", len(subject), SubjectMaxBytes)
	}
	return subject, nil
}

func SessionMailboxSubject(sid, ctx string) (string, error) {
	return underContext(SessionMailboxPrefix, sid, ctx)
}

// ParseSessionMailbox reads the session and the context of a subject in a session's mailbox.
func ParseSessionMailbox(subject string) (session, contextID string, ok bool) {
	rest, found := strings.CutPrefix(subject, SessionMailboxPrefix)
	if !found {
		return "", "", false
	}
	session, contextID, found = strings.Cut(rest, ".")
	return session, contextID, found && ValidNativeSessionID(session) && ValidContextID(contextID)
}

func underRole(prefix, project, role string) (string, error) {
	if project != noProject && !projectKeyPattern.MatchString(project) {
		return "", fmt.Errorf("native: %q is not a project key", project)
	}
	if !ValidSubjectToken(role) {
		return "", fmt.Errorf("native: role %q is not one subject token", role)
	}
	return bounded(prefix + project + "." + role)
}

// RoleMailboxStream is the stream that holds the unread messages of every role, and MailboxStream
// those of every session.
const RoleMailboxStream = "ENVOY_ROLE_MAILBOXES"

func RoleMailboxSubject(project, role string) (string, error) {
	return underRole(RoleMailboxPrefix, project, role)
}

func SessionLiveSubject(sid, ctx string) (string, error) {
	return underContext(SessionLivePrefix, sid, ctx)
}

func repositoryToken(part string, lowerASCII bool) (string, error) {
	if !utf8.ValidString(part) {
		return "", fmt.Errorf("native: repository part %q is not UTF-8", part)
	}
	token := strings.Map(func(r rune) rune {
		switch {
		case strings.ContainsRune(subjectSegmentReplaced, r):
			return '_'
		case lowerASCII && 'A' <= r && r <= 'Z':
			return r + ('a' - 'A')
		}
		return r
	}, part)
	if !ValidSubjectToken(token) {
		return "", fmt.Errorf("native: repository part %q is not one subject token", part)
	}
	return token, nil
}

func RepositoryAuthoritySubject(owner, repo string) (string, error) {
	ownerToken, err := repositoryToken(owner, true)
	if err != nil {
		return "", err
	}
	repoToken, err := repositoryToken(repo, true)
	if err != nil {
		return "", err
	}
	return bounded(AuthorityRecordPrefix + ownerToken + "." + repoToken)
}

func ContextSubject(sid, ctx string) (string, error) {
	return underContext(ContextPrefix, sid, ctx)
}

func RetirementRequestSubject(partition uint64) string {
	return RetirePrefix + strconv.FormatUint(partition, 10)
}

func SessionServiceSubject(verb, sid, ctx string) (string, error) {
	if !catchupVerbPattern.MatchString(verb) {
		return "", fmt.Errorf("native: %q is not a catch-up verb", verb)
	}
	subject, err := underContext(CatchupPrefix+verb+".session.", sid, ctx)
	if err != nil {
		return "", err
	}
	return bounded(subject)
}

// RoleCallSubject is the subject of a session's call to the role service: a RoleCallVerb of a session
// that holds a role or claims one.
func RoleCallSubject(verb, sid, ctx string) (string, error) {
	if !slices.Contains(roleCallVerbs, verb) {
		return "", fmt.Errorf("native: %q is not a role call", verb)
	}
	return underContext(RoleServicePrefix+verb+".session.", sid, ctx)
}

// RoleHoldersSubject is the subject on which Dispatch, signed in as identity, reads the held roles that
// the service serves.
func RoleHoldersSubject(identity string) (string, error) {
	if !ValidSubjectToken(identity) {
		return "", fmt.Errorf("native: identity %q is not one subject token", identity)
	}
	return bounded(RoleHoldersPrefix + identity)
}

const roleChainPrefix = RoleServicePrefix + RoleChainVerb + "."

func validRoleChainIdentity(identity string) bool {
	return len(identity) <= RoleChainIdentityMaxBytes && ValidSubjectToken(identity)
}

func underRoleChain(prefix, caller, identity string) (string, error) {
	if !slices.Contains(roleChainCallers, caller) {
		return "", fmt.Errorf("native: %q is not a chain caller", caller)
	}
	if !validRoleChainIdentity(identity) {
		return "", fmt.Errorf("native: identity %q is not one subject token of at most %d bytes", identity, RoleChainIdentityMaxBytes)
	}
	return prefix + caller + "." + identity, nil
}

func RoleChainSubject(caller, identity string) (string, error) {
	return underRoleChain(roleChainPrefix, caller, identity)
}

func RoleChainReplyPrefix(caller, identity string) (string, error) {
	return underRoleChain(inboxRoot, caller, identity)
}

func ParseRoleChainSubject(subject string) (caller, identity string, ok bool) {
	rest, ok := strings.CutPrefix(subject, roleChainPrefix)
	if !ok {
		return "", "", false
	}
	caller, identity, _ = strings.Cut(rest, ".")
	if !slices.Contains(roleChainCallers, caller) || !validRoleChainIdentity(identity) {
		return "", "", false
	}
	return caller, identity, true
}

// DispatchEndpoints is every endpoint that the listener serves for Dispatch.
func DispatchEndpoints() []string { return slices.Clone(dispatchEndpoints) }

// DispatchEndpointPrefix is the request subject of one of DispatchEndpoints up to the identity.
func DispatchEndpointPrefix(endpoint string) string { return dispatchEndpointPrefixes[endpoint] }

func DispatchEndpointSubject(endpoint, identity string) (string, error) {
	prefix, known := dispatchEndpointPrefixes[endpoint]
	if !known {
		return "", fmt.Errorf("native: %q is not an endpoint for Dispatch", endpoint)
	}
	if len(identity) > DispatchIdentityMaxBytes || !ValidSubjectToken(identity) {
		return "", fmt.Errorf("native: identity %q is not one subject token of at most %d bytes", identity, DispatchIdentityMaxBytes)
	}
	return prefix + identity, nil
}

func SessionReplyPrefix(sid, ctx string) (string, error) {
	return underContext(SessionInboxPrefix, sid, ctx)
}

// SessionServiceReplyPrefix is the prefix of the replies that a session's context takes from the read
// service, whose requests SessionServiceSubject names. The read service may publish none of the
// context's other replies.
func SessionServiceReplyPrefix(sid, ctx string) (string, error) {
	prefix, err := SessionReplyPrefix(sid, ctx)
	if err != nil {
		return "", err
	}
	return prefix + "." + CatchupReplyToken, nil
}

func CopyFenceSubject(partition uint64) string {
	return CopyFencePrefix + strconv.FormatUint(partition, 10)
}

func MailboxFenceSubject(partition uint64) string {
	return MailboxFencePrefix + strconv.FormatUint(partition, 10)
}

func DeadLetterSubject(sid, ctx string) (string, error) {
	return underContext(DeadLetterPrefix, sid, ctx)
}

func RoleDeadLetterSubject(project, role string) (string, error) {
	return underRole(RoleDeadLetterPrefix, project, role)
}

func keySubject(bucket, key string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return "$KV." + bucket + "." + key, nil
}

func TransferKeySubject(sid string) (string, error) {
	key, err := TransferKey(sid)
	return keySubject(TransfersBucket, key, err)
}

func PresenceKeySubject(sid, clientInstanceID string) (string, error) {
	key, err := PresenceKey(sid, clientInstanceID)
	return keySubject(PresenceBucket, key, err)
}

func legionToken(token string) (string, error) {
	if !validLegionToken(token) {
		return "", fmt.Errorf("native: %q is not a Legion project token", token)
	}
	return token, nil
}

func DaemonReadSubject(token string) (string, error) {
	token, err := legionToken(token)
	if err != nil {
		return "", err
	}
	return CatchupPrefix + "read.daemon." + token, nil
}

func DaemonReplyPrefix(token string) (string, error) {
	token, err := legionToken(token)
	if err != nil {
		return "", err
	}
	return DaemonInboxPrefix + token, nil
}

func Families() []string {
	return []string{
		SessionMailboxPrefix + ">",
		RoleMailboxPrefix + ">",
		MailboxFencePrefix + ">",
		ContextPrefix + ">",
		AuthorityRecordPrefix + ">",
		AuthorityPassSubject,
		AuthorityIndexSubject,
		CopyFencePrefix + ">",
		DeadLetterPrefix + ">",
		AgentInputCutSubject,
		CatchupVisibilitySubject,
		RetirePrefix + ">",
	}
}

// BrokerWakeSubject is the secrets broker's wake of session sid; only the broker publishes it.
func BrokerWakeSubject(sid string) (string, error) {
	if err := checkNativeSessionID(sid); err != nil {
		return "", err
	}
	return BrokerWakePrefix + sid, nil
}

func ParseBrokerWakeSubject(subject string) (sid string, ok bool) {
	sid, ok = strings.CutPrefix(subject, BrokerWakePrefix)
	if !ok || !ValidNativeSessionID(sid) {
		return "", false
	}
	return sid, true
}

func checkProjectSession(project, sid string) error {
	if project != noProject && !projectKeyPattern.MatchString(project) {
		return fmt.Errorf("native: %q is not a project key", project)
	}
	return checkNativeSessionID(sid)
}

func NoticeSubject(project, sid string) (string, error) {
	if err := checkProjectSession(project, sid); err != nil {
		return "", err
	}
	return NoticePrefix + project + "." + sid, nil
}

func ParseNoticeSubject(subject string) (project, sid string, ok bool) {
	rest, ok := strings.CutPrefix(subject, NoticePrefix)
	if !ok {
		return "", "", false
	}
	project, sid, ok = strings.Cut(rest, ".")
	if !ok || (project != noProject && !projectKeyPattern.MatchString(project)) || !ValidNativeSessionID(sid) {
		return "", "", false
	}
	return project, sid, true
}

// DispatchAgentSubject is Dispatch's copy for session sid under project.
func DispatchAgentSubject(project, sid string) (string, error) {
	if err := checkProjectSession(project, sid); err != nil {
		return "", err
	}
	return dispatchAgentSubject(project, sid), nil
}

func ParseDispatchAgentSubject(subject string) (project, sid string, ok bool) {
	rest, ok := strings.CutPrefix(subject, DispatchAgentPrefix)
	if !ok {
		return "", "", false
	}
	project, sid, ok = strings.Cut(rest, ".")
	if !ok || (project != noProject && !projectKeyPattern.MatchString(project)) || !ValidNativeSessionID(sid) {
		return "", "", false
	}
	return project, sid, true
}

func validPullRequestNumber(n string) bool {
	return n != "" && n[0] != '0' && strings.Trim(n, "0123456789") == ""
}

// MergeStateSubject is the subject of the merge-state copy for session sid of pull request
// pullRequest of owner/repo.
func MergeStateSubject(owner, repo, pullRequest, sid string) (string, error) {
	ownerToken, err := repositoryToken(owner, false)
	if err != nil {
		return "", err
	}
	repoToken, err := repositoryToken(repo, false)
	if err != nil {
		return "", err
	}
	if !validPullRequestNumber(pullRequest) {
		return "", fmt.Errorf("native: %q is not a pull request number", pullRequest)
	}
	if err := checkNativeSessionID(sid); err != nil {
		return "", err
	}
	return bounded(GithubMergeStatePrefix + sid + "." + ownerToken + "." + repoToken + "." + pullRequest)
}

func ParseMergeStateSubject(subject string) (owner, repo, pullRequest, sid string, ok bool) {
	rest, ok := strings.CutPrefix(subject, GithubMergeStatePrefix)
	if !ok || len(subject) > SubjectMaxBytes {
		return "", "", "", "", false
	}
	tokens := strings.Split(rest, ".")
	if len(tokens) != 4 || !ValidNativeSessionID(tokens[0]) || !ValidSubjectToken(tokens[1]) || !ValidSubjectToken(tokens[2]) || !validPullRequestNumber(tokens[3]) {
		return "", "", "", "", false
	}
	return tokens[1], tokens[2], tokens[3], tokens[0], true
}
