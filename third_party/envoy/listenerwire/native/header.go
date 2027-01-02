package native

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type HeaderField struct {
	Name  string
	Value string
}

type Headers []HeaderField

func (h Headers) Map() map[string][]string {
	m := make(map[string][]string, len(h))
	for _, field := range h {
		m[field.Name] = append(m[field.Name], field.Value)
	}
	return m
}

const (
	headerPreamble      = "NATS/1.0\r\n"
	headerNameSeparator = ": "
	headerLineEnd       = "\r\n"
)

func headerLineBytes(name string, valueBytes int) int {
	return len(name) + len(headerNameSeparator) + valueBytes + len(headerLineEnd)
}

func EncodeHeaderBlock(h Headers) ([]byte, error) {
	size := len(headerPreamble) + len(headerLineEnd)
	for _, field := range h {
		size += headerLineBytes(field.Name, len(field.Value))
	}
	block := make([]byte, 0, size)
	block = append(block, headerPreamble...)
	for _, field := range h {
		if !validHeaderName(field.Name) {
			return nil, fmt.Errorf("native: %q is no header name", field.Name)
		}
		if strings.ContainsAny(field.Value, "\r\n") {
			return nil, fmt.Errorf("native: header %s holds a line break", field.Name)
		}
		block = append(block, field.Name...)
		block = append(block, headerNameSeparator...)
		block = append(block, field.Value...)
		block = append(block, headerLineEnd...)
	}
	return append(block, headerLineEnd...), nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		if c := name[i]; c < '!' || c > '~' || c == ':' {
			return false
		}
	}
	return true
}

func sessionContextsLineBytes(ids int) int {
	return headerLineBytes(HeaderSessionContexts, ids*(digestHexLength+len(SessionContextsSeparator))-len(SessionContextsSeparator))
}

func checkContextCap(contextCap int) error {
	if contextCap < 1 || contextCap > SessionContextsMaxIDs {
		return fmt.Errorf("native: context cap %d is not from 1 to %d", contextCap, SessionContextsMaxIDs)
	}
	return nil
}

func FanoutCopyHeaderMaxBytes(contextCap int) (int, error) {
	if err := checkContextCap(contextCap); err != nil {
		return 0, err
	}
	return FanoutCopyHeaderBaseBytes + sessionContextsLineBytes(contextCap), nil
}

func CopyHeaderMaxBytes(contextCap int) (int, error) {
	fanout, err := FanoutCopyHeaderMaxBytes(contextCap)
	if err != nil {
		return 0, err
	}
	return max(fanout, RoleCopyHeaderMaxBytes), nil
}

func CopyHeaderFits(size, contextCap int) bool {
	bound, err := CopyHeaderMaxBytes(contextCap)
	return err == nil && size <= bound
}

func SessionContextsHeaderValue(contexts []string, contextCap int) (string, error) {
	if err := checkContextCap(contextCap); err != nil {
		return "", err
	}
	if len(contexts) < 1 || len(contexts) > contextCap {
		return "", fmt.Errorf("native: %d context ids, not from 1 to the cap %d", len(contexts), contextCap)
	}
	for _, ctx := range contexts {
		if !ValidContextID(ctx) {
			return "", fmt.Errorf("native: %q is no context id", ctx)
		}
	}
	sorted := slices.Sorted(slices.Values(contexts))
	for i := 1; i < len(sorted); i++ {
		if sorted[i] == sorted[i-1] {
			return "", fmt.Errorf("native: context id %s is named twice", sorted[i])
		}
	}
	return strings.Join(sorted, SessionContextsSeparator), nil
}

func ParseSessionContextsHeader(value string, contextCap int) ([]string, error) {
	if err := checkContextCap(contextCap); err != nil {
		return nil, err
	}
	contexts := strings.Split(value, SessionContextsSeparator)
	if len(contexts) > contextCap {
		return nil, fmt.Errorf("native: %s names %d context ids, past the cap %d", HeaderSessionContexts, len(contexts), contextCap)
	}
	for i, ctx := range contexts {
		if !ValidContextID(ctx) || (i > 0 && contexts[i-1] >= ctx) {
			return nil, fmt.Errorf("native: %s %q is not context ids once each in bytewise order", HeaderSessionContexts, value)
		}
	}
	return contexts, nil
}

func FormatSequence(seq uint64) string {
	return strconv.FormatUint(seq, 10)
}

func ParseSequence(value string) (uint64, bool) {
	if len(value) > 1 && value[0] == '0' {
		return 0, false
	}
	seq, err := strconv.ParseUint(value, 10, 64)
	return seq, err == nil
}

var (
	unixEpoch   = time.Unix(0, 0)
	latestStore = time.Unix(0, math.MaxInt64)
)

func FormatNatsTimeStamp(t time.Time) (string, error) {
	if t.Before(unixEpoch) || t.After(latestStore) {
		return "", fmt.Errorf("native: %s is no stored time", t)
	}
	return canonicalTime(t), nil
}

func ParseNatsTimeStamp(value string) (time.Time, bool) {
	t, err := parseCanonicalTime(value)
	if err != nil || t.Before(unixEpoch) || t.After(latestStore) {
		return time.Time{}, false
	}
	return t, true
}

func ValidStreamID(value string) bool {
	return streamIDPattern.MatchString(value)
}

func ValidGapContextHeader(value string) bool {
	return ValidContextID(value)
}

func ValidGapLossHeader(value string) bool {
	return isDigestHex(value)
}

func validOriginSubject(value string) bool {
	if len(value) > SubjectMaxBytes {
		return false
	}
	_, refused := RefusedSubjectPart(value)
	return !refused
}

func validOriginProject(value string) bool {
	return value == "" || projectKeyPattern.MatchString(value)
}

func isRoleMailboxSubject(subject string) bool {
	rest, found := strings.CutPrefix(subject, RoleMailboxPrefix)
	if !found || len(subject) > SubjectMaxBytes {
		return false
	}
	project, role, ok := strings.Cut(rest, ".")
	return ok && ValidSubjectToken(project) && ValidSubjectToken(role)
}

type FanoutCopy struct {
	SourceSubject   string
	SourceStreamID  string
	SourceSeq       uint64
	Sender          string
	PublicationID   PublicationID
	OriginProject   string
	MailboxSubject  string
	MailboxStreamID string
	SessionContexts []string
	ContextCap      int
	FencePartition  uint64
	FenceSeq        uint64
	Nonce           string
}

type RoleCopy struct {
	OriginSubject               string
	Sender                      string
	PublicationID               PublicationID
	OriginProject               string
	MailboxSubject              string
	MailboxStreamID             string
	ExpectedLastSubjectSequence uint64
}

func checkCopyCommon(originSubject, originProject, mailboxStreamID string) error {
	switch {
	case !validOriginSubject(originSubject):
		return errors.New("native: the origin subject is no subject")
	case !validOriginProject(originProject):
		return errors.New("native: the origin project is neither empty nor a project key")
	case !ValidStreamID(mailboxStreamID):
		return errors.New("native: the mailbox stream id is no stream id")
	}
	return nil
}

func appendFanoutWriterHeaders(headers Headers, id, nonce string, fencePartition, fenceSeq uint64) Headers {
	msgID := FanoutMsgIDPrefix + id
	if nonce != "" {
		msgID += ":" + nonce
	}
	return append(headers,
		HeaderField{HeaderNatsTTL, FanoutCopyTTL},
		HeaderField{HeaderNatsMsgID, msgID},
		HeaderField{HeaderNatsExpectedLastSubjectSequence, FormatSequence(fenceSeq)},
		HeaderField{HeaderNatsExpectedLastSubjectSequenceSubject, MailboxFenceSubject(fencePartition)},
	)
}

func BuildFanoutCopyHeader(in FanoutCopy) (Headers, error) {
	if err := checkCopyCommon(in.SourceSubject, in.OriginProject, in.MailboxStreamID); err != nil {
		return nil, err
	}
	_, ctx, isSession := ParseSessionMailbox(in.MailboxSubject)
	switch {
	case !isSession:
		return nil, errors.New("native: a fan-out copy goes to a session mailbox")
	case !ValidStreamID(in.SourceStreamID):
		return nil, errors.New("native: the source stream id is no stream id")
	case in.SourceSeq < 1:
		return nil, errors.New("native: a source is stored at a sequence above 0")
	case in.Nonce != "" && !isRandomID(in.Nonce):
		return nil, errors.New("native: a retry nonce is 32 lowercase hex characters")
	}
	contexts, err := SessionContextsHeaderValue(in.SessionContexts, in.ContextCap)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(in.SessionContexts, ctx) {
		return nil, errors.New("native: the session's contexts do not name the mailbox's own")
	}
	digest, err := ComputePublicationDigest(in.Sender, in.PublicationID, in.SourceSubject)
	if err != nil {
		return nil, err
	}
	id, err := CopyID(digest, in.MailboxSubject)
	if err != nil {
		return nil, err
	}
	headers := appendFanoutWriterHeaders(make(Headers, 0, 11), id, in.Nonce, in.FencePartition, in.FenceSeq)
	return append(headers,
		HeaderField{HeaderPublicationDigest, digest.String()},
		HeaderField{HeaderOriginSubject, in.SourceSubject},
		HeaderField{HeaderOriginProject, in.OriginProject},
		HeaderField{HeaderMailboxStreamID, in.MailboxStreamID},
		HeaderField{HeaderSourceStreamID, in.SourceStreamID},
		HeaderField{HeaderSourceSeq, FormatSequence(in.SourceSeq)},
		HeaderField{HeaderSessionContexts, contexts},
	), nil
}

type FanoutMarker struct {
	Kind                  string
	MailboxSubject        string
	MailboxStreamID       string
	SourceStreamID        string
	SourceSeq             uint64
	RegistrationOrigin    string
	RegistrationRevision  uint64
	NotificationsStreamID string
	RecoveryID            string
	GapStreamID           string
	GapFirstSeq           uint64
	GapContext            string
	GapLoss               string
	FencePartition        uint64
	FenceSeq              uint64
	Nonce                 string
}

func checkFanoutMarker(m FanoutMarker) error {
	if _, _, isSession := ParseSessionMailbox(m.MailboxSubject); !isSession {
		return errors.New("native: a fan-out marker goes to a session mailbox")
	}
	registration := m.SourceStreamID != "" || m.SourceSeq != 0 || m.RegistrationOrigin != "" || m.RegistrationRevision != 0 || m.NotificationsStreamID != ""
	rebuild := m.RecoveryID != ""
	gap := m.GapStreamID != "" || m.GapFirstSeq != 0
	loss := m.GapContext != "" || m.GapLoss != ""
	switch {
	case m.Kind == MarkerRegistration:
		if !ValidStreamID(m.SourceStreamID) || m.SourceSeq < 1 || !ValidStreamID(m.RegistrationOrigin) || m.RegistrationRevision < 1 || m.RegistrationRevision > JSONSequenceMax || !ValidStreamID(m.NotificationsStreamID) || rebuild || gap || loss {
			return errors.New("native: a registration marker names its registration's resolved pair, a stream identity and a sequence above 0, its registration's origin and a revision from 1 to JSONSequenceMax, and the ENVOY_NOTIFICATIONS identity it was resolved under, and no recovery, gap or loss")
		}
	case m.Kind == MarkerRebuildComplete:
		printable := utf8.ValidString(m.RecoveryID) && !strings.ContainsFunc(m.RecoveryID, func(r rune) bool {
			return unicode.IsSpace(r) || !unicode.IsGraphic(r)
		})
		if m.RecoveryID == "" || !printable || registration || gap || loss {
			return errors.New("native: a rebuild_complete marker names its recovery id, and no registration record, gap or loss")
		}
	case m.Kind == GapKindContextUnknown:
		if !ValidGapContextHeader(m.GapContext) || !ValidGapLossHeader(m.GapLoss) || registration || rebuild || gap {
			return errors.New("native: a context_unknown marker names its context id and its loss identity, each 64 lowercase hex characters, and no registration record, recovery or gap position")
		}
	case slices.Contains(sessionGapKinds, m.Kind):
		if !ValidStreamID(m.GapStreamID) || m.GapFirstSeq < 1 || registration || rebuild || loss {
			return errors.New("native: a gap marker names its stream identity and a first sequence above 0, and no registration record, recovery or loss")
		}
	default:
		return fmt.Errorf("native: %q is no kind of fan-out marker", m.Kind)
	}
	return nil
}

func FanoutMarkerID(m FanoutMarker) (string, error) {
	if err := checkFanoutMarker(m); err != nil {
		return "", err
	}
	if m.Kind == MarkerRegistration {
		w := newDigestWriter(RegistrationMarkerIDTag)
		w.text(m.RegistrationOrigin)
		w.seq(m.RegistrationRevision)
		w.text(m.SourceStreamID)
		w.seq(m.SourceSeq)
		w.text(m.NotificationsStreamID)
		w.text(m.MailboxSubject)
		return w.hexSum()
	}
	w := newDigestWriter(FanoutMarkerIDTag)
	w.text(m.Kind)
	switch m.Kind {
	case MarkerRebuildComplete:
		w.text(m.RecoveryID)
	case GapKindContextUnknown:
		loss, _ := hex.DecodeString(m.GapLoss)
		w.raw(loss)
	default:
		w.text(m.GapStreamID)
		w.seq(m.GapFirstSeq)
	}
	w.text(m.MailboxSubject)
	return w.hexSum()
}

func BuildFanoutMarkerHeader(m FanoutMarker) (Headers, error) {
	id, err := FanoutMarkerID(m)
	if err != nil {
		return nil, err
	}
	if !ValidStreamID(m.MailboxStreamID) {
		return nil, errors.New("native: the mailbox stream id is no stream id")
	}
	if m.Nonce != "" && !isRandomID(m.Nonce) {
		return nil, errors.New("native: a retry nonce is 32 lowercase hex characters")
	}
	marker := m.Kind
	if slices.Contains(sessionGapKinds, m.Kind) {
		marker = MarkerGap
	}
	headers := appendFanoutWriterHeaders(make(Headers, 0, 9), id, m.Nonce, m.FencePartition, m.FenceSeq)
	headers = append(headers,
		HeaderField{HeaderMailboxStreamID, m.MailboxStreamID},
		HeaderField{HeaderMarker, marker},
	)
	switch {
	case m.Kind == MarkerRegistration:
		headers = append(headers,
			HeaderField{HeaderSourceStreamID, m.SourceStreamID},
			HeaderField{HeaderSourceSeq, FormatSequence(m.SourceSeq)},
		)
	case marker == MarkerGap:
		headers = append(headers, HeaderField{HeaderGapKind, m.Kind})
		if m.Kind == GapKindContextUnknown {
			headers = append(headers, HeaderField{HeaderGapContext, m.GapContext}, HeaderField{HeaderGapLoss, m.GapLoss})
		}
	}
	return headers, nil
}

func BuildRoleCopyHeader(in RoleCopy) (Headers, error) {
	if err := checkCopyCommon(in.OriginSubject, in.OriginProject, in.MailboxStreamID); err != nil {
		return nil, err
	}
	if !isRoleMailboxSubject(in.MailboxSubject) {
		return nil, errors.New("native: a role copy goes to a role mailbox")
	}
	digest, err := ComputePublicationDigest(in.Sender, in.PublicationID, in.OriginSubject)
	if err != nil {
		return nil, err
	}
	digestHex := digest.String()
	return Headers{
		{HeaderNatsTTL, RoleCopyTTL},
		{HeaderNatsMsgID, RoleCopyMsgIDPrefix + digestHex},
		{HeaderNatsExpectedLastSubjectSequence, FormatSequence(in.ExpectedLastSubjectSequence)},
		{HeaderPublicationDigest, digestHex},
		{HeaderOriginSubject, in.OriginSubject},
		{HeaderOriginProject, in.OriginProject},
		{HeaderMailboxStreamID, in.MailboxStreamID},
	}, nil
}
