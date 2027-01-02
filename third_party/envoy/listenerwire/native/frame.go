package native

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

type FrameError struct {
	Reason string
	Header string
}

func (e *FrameError) Error() string {
	return fmt.Sprintf("native: frame refused: %s %s", e.Reason, e.Header)
}

type Frame struct {
	Kind             string    `json:"kind"`
	Mailbox          string    `json:"mailbox"`
	Subject          string    `json:"subject"`
	MailboxSession   string    `json:"mailbox_session"`
	MailboxContext   string    `json:"mailbox_context"`
	Sequence         uint64    `json:"sequence,string"`
	StoredAtNs       int64     `json:"stored_at_ns,string"`
	LastSequence     uint64    `json:"last_sequence,string"`
	MailboxStreamID  string    `json:"mailbox_stream_id"`
	CatchupRequestID string    `json:"catchup_request_id,omitempty"`
	GapBefore        *FrameGap `json:"gap_before,omitempty"`
	Item             FrameItem `json:"item"`
}

func (f Frame) StoredAt() time.Time {
	return time.Unix(0, f.StoredAtNs).UTC()
}

type FrameItem struct {
	Type         string        `json:"type"`
	Copy         *FrameCopy    `json:"copy,omitempty"`
	Marker       string        `json:"marker,omitempty"`
	MarkerSource *MarkerSource `json:"marker_source,omitempty"`
	Gap          *FrameGap     `json:"gap,omitempty"`
}

type MarkerSource struct {
	StreamID string `json:"stream_id"`
	Seq      uint64 `json:"seq,string"`
}

type FrameCopy struct {
	PublicationDigest string   `json:"publication_digest"`
	OriginSubject     string   `json:"origin_subject"`
	OriginProject     string   `json:"origin_project"`
	SourceStreamID    string   `json:"source_stream_id"`
	SourceSeq         *uint64  `json:"source_seq,string"`
	SessionContexts   []string `json:"session_contexts"`
}

type FrameGap struct {
	Kind     string  `json:"kind"`
	FirstSeq *uint64 `json:"first_seq,omitempty,string"`
	Context  string  `json:"context,omitempty"`
	Loss     string  `json:"loss,omitempty"`
}

var (
	republishKept = []string{
		HeaderNatsTTL,
		HeaderNatsMsgID,
		HeaderNatsExpectedLastSubjectSequence,
		HeaderNatsExpectedLastSubjectSequenceSubject,
	}
	frameHeaders = append([]string{
		HeaderNatsStream,
		HeaderNatsSubject,
		HeaderNatsSequence,
		HeaderNatsTimeStamp,
		HeaderNatsLastSequence,
	}, republishKept...)
	lossHeaders        = []string{HeaderGapContext, HeaderGapLoss}
	gapHeaders         = append([]string{HeaderGapKind, HeaderGapSeq, HeaderGapFrom, HeaderGapThrough}, lossHeaders...)
	gapBeforeForbidden = gapHeaders[1:]
	itemHeaders        = append([]string{
		HeaderPublicationDigest,
		HeaderOriginSubject,
		HeaderOriginProject,
		HeaderSourceStreamID,
		HeaderSourceSeq,
		HeaderSessionContexts,
		HeaderRolePredecessor,
		HeaderMarker,
	}, gapHeaders...)
	withheldForbidden            = slices.DeleteFunc(slices.Clone(itemHeaders), func(name string) bool { return name == HeaderGapKind })
	copyOnlyHeaders              = []string{HeaderOriginSubject, HeaderOriginProject, HeaderSourceStreamID, HeaderSourceSeq, HeaderSessionContexts}
	registrationForbiddenHeaders = []string{HeaderOriginSubject, HeaderOriginProject, HeaderSessionContexts}
)

type frameReader struct {
	headers map[string]string
}

func newFrameReader(headers map[string][]string) (*frameReader, error) {
	r := &frameReader{headers: make(map[string]string, len(headers))}
	duplicate := ""
	for name, values := range headers {
		if len(values) == 0 {
			continue
		}
		if len(values) > 1 && (duplicate == "" || name < duplicate) {
			duplicate = name
		}
		r.headers[name] = values[len(values)-1]
	}
	if duplicate != "" {
		return nil, refusal(RefusalDuplicateHeader, duplicate)
	}
	return r, nil
}

func refusal(reason, header string) error {
	return &FrameError{Reason: reason, Header: header}
}

func (r *frameReader) has(name string) bool {
	_, ok := r.headers[name]
	return ok
}

func (r *frameReader) required(name string) (string, error) {
	value, ok := r.headers[name]
	if !ok {
		return "", refusal(RefusalMissingHeader, name)
	}
	return value, nil
}

func (r *frameReader) forbid(names ...string) error {
	for _, name := range names {
		if r.has(name) {
			return refusal(RefusalForbiddenHeader, name)
		}
	}
	return nil
}

func (r *frameReader) requiredValue(name string, valid func(string) bool) (string, error) {
	value, err := r.required(name)
	if err != nil {
		return "", err
	}
	if !valid(value) {
		return "", refusal(RefusalInvalidHeader, name)
	}
	return value, nil
}

func (r *frameReader) requiredSequence(name string) (uint64, error) {
	value, err := r.required(name)
	if err != nil {
		return 0, err
	}
	seq, ok := ParseSequence(value)
	if !ok {
		return 0, refusal(RefusalInvalidHeader, name)
	}
	return seq, nil
}

func (r *frameReader) gapBefore(f *Frame) error {
	if !r.has(HeaderGapKind) && !r.has(HeaderGapFirstSeq) {
		return nil
	}
	if _, err := r.requiredValue(HeaderGapKind, func(value string) bool { return value == GapKindRetention }); err != nil {
		return err
	}
	firstSeq, err := r.requiredSequence(HeaderGapFirstSeq)
	if err != nil {
		return err
	}
	if firstSeq != f.Sequence {
		return refusal(RefusalInvalidHeader, HeaderGapFirstSeq)
	}
	f.GapBefore = &FrameGap{Kind: GapKindRetention, FirstSeq: &firstSeq}
	return nil
}

func (r *frameReader) withheld(f *Frame, body []byte) (FrameItem, error) {
	if err := r.forbid(withheldForbidden...); err != nil {
		return FrameItem{}, err
	}
	firstSeq, err := r.requiredSequence(HeaderGapFirstSeq)
	if err != nil {
		return FrameItem{}, err
	}
	if firstSeq != f.Sequence {
		return FrameItem{}, refusal(RefusalInvalidHeader, HeaderGapFirstSeq)
	}
	if len(body) > 0 {
		return FrameItem{}, refusal(RefusalForbiddenBody, HeaderGapKind)
	}
	return FrameItem{Type: ItemTypeGap, Gap: &FrameGap{Kind: GapKindWithheld, FirstSeq: &firstSeq}}, nil
}

func (r *frameReader) item(f *Frame) (FrameItem, error) {
	marker, isMarker := r.headers[HeaderMarker]
	if !isMarker {
		return r.copyItem(f)
	}
	if !slices.Contains(markerKinds, marker) {
		return FrameItem{}, refusal(RefusalInvalidHeader, HeaderMarker)
	}
	forbidden := copyOnlyHeaders
	if marker == MarkerRegistration {
		forbidden = registrationForbiddenHeaders
	}
	if err := r.forbid(forbidden...); err != nil {
		return FrameItem{}, err
	}
	if err := r.forbid(HeaderPublicationDigest); err != nil {
		return FrameItem{}, err
	}
	if marker != MarkerGap {
		if err := r.forbid(gapHeaders...); err != nil {
			return FrameItem{}, err
		}
		item := FrameItem{Type: ItemTypeMarker, Marker: marker}
		if marker == MarkerRegistration {
			source, err := r.markerSource()
			if err != nil {
				return FrameItem{}, err
			}
			item.MarkerSource = source
		}
		return item, nil
	}
	gap, err := r.gap()
	if err != nil {
		return FrameItem{}, err
	}
	return FrameItem{Type: ItemTypeGap, Gap: gap}, nil
}

func (r *frameReader) markerSource() (*MarkerSource, error) {
	streamID, err := r.requiredValue(HeaderSourceStreamID, ValidStreamID)
	if err != nil {
		return nil, err
	}
	seq, err := r.requiredSequence(HeaderSourceSeq)
	if err != nil {
		return nil, err
	}
	if seq < 1 {
		return nil, refusal(RefusalInvalidHeader, HeaderSourceSeq)
	}
	return &MarkerSource{StreamID: streamID, Seq: seq}, nil
}

func (r *frameReader) copyItem(f *Frame) (FrameItem, error) {
	forbidden := gapHeaders
	if f.GapBefore != nil {
		forbidden = gapBeforeForbidden
	}
	if err := r.forbid(forbidden...); err != nil {
		return FrameItem{}, err
	}
	var copy FrameCopy
	var err error
	if copy.PublicationDigest, err = r.requiredValue(HeaderPublicationDigest, isDigestHex); err != nil {
		return FrameItem{}, err
	}
	if copy.OriginSubject, err = r.requiredValue(HeaderOriginSubject, validOriginSubject); err != nil {
		return FrameItem{}, err
	}
	if copy.OriginProject, err = r.requiredValue(HeaderOriginProject, validOriginProject); err != nil {
		return FrameItem{}, err
	}
	if copy.SourceStreamID, err = r.requiredValue(HeaderSourceStreamID, ValidStreamID); err != nil {
		return FrameItem{}, err
	}
	sourceSeq, err := r.requiredSequence(HeaderSourceSeq)
	if err != nil {
		return FrameItem{}, err
	}
	if sourceSeq < 1 {
		return FrameItem{}, refusal(RefusalInvalidHeader, HeaderSourceSeq)
	}
	copy.SourceSeq = &sourceSeq
	contexts, err := r.required(HeaderSessionContexts)
	if err != nil {
		return FrameItem{}, err
	}
	if copy.SessionContexts, err = sessionContextsOf(contexts, f.Subject); err != nil {
		return FrameItem{}, err
	}
	return FrameItem{Type: ItemTypeCopy, Copy: &copy}, nil
}

func sessionContextsOf(value, subject string) ([]string, error) {
	contexts, err := ParseSessionContextsHeader(value, SessionContextsMaxIDs)
	_, ctx, ok := ParseSessionMailbox(subject)
	if err != nil || !ok || !slices.Contains(contexts, ctx) {
		return nil, refusal(RefusalInvalidHeader, HeaderSessionContexts)
	}
	return contexts, nil
}

func (r *frameReader) gap() (*FrameGap, error) {
	kind, err := r.requiredValue(HeaderGapKind, func(value string) bool { return slices.Contains(sessionGapKinds, value) })
	if err != nil {
		return nil, err
	}
	if err := r.forbid(HeaderGapSeq, HeaderGapFrom, HeaderGapThrough); err != nil {
		return nil, err
	}
	if kind != GapKindContextUnknown {
		if err := r.forbid(lossHeaders...); err != nil {
			return nil, err
		}
		return &FrameGap{Kind: kind}, nil
	}
	ctx, err := r.requiredValue(HeaderGapContext, ValidGapContextHeader)
	if err != nil {
		return nil, err
	}
	loss, err := r.requiredValue(HeaderGapLoss, ValidGapLossHeader)
	if err != nil {
		return nil, err
	}
	return &FrameGap{Kind: kind, Context: ctx, Loss: loss}, nil
}

func (r *frameReader) frame(body []byte) (Frame, error) {
	f := Frame{Mailbox: MailboxKindSession}
	if _, err := r.requiredValue(HeaderNatsStream, func(value string) bool { return value == MailboxStream }); err != nil {
		return f, err
	}
	switch kind, ok := r.headers[HeaderFrame]; {
	case !ok:
		f.Kind = FrameKindRepublished
		if err := r.forbid(HeaderFrameRequest); err != nil {
			return f, err
		}
	case kind == FrameKindCatchup:
		f.Kind = kind
		if err := r.forbid(republishKept...); err != nil {
			return f, err
		}
	default:
		return f, refusal(RefusalInvalidHeader, HeaderFrame)
	}
	unknown := ""
	for name := range r.headers {
		if strings.HasPrefix(name, "Envoy-") || slices.Contains(frameHeaders, name) {
			continue
		}
		if unknown == "" || name < unknown {
			unknown = name
		}
	}
	if unknown != "" {
		return f, refusal(RefusalForbiddenHeader, unknown)
	}

	var err error
	if f.Subject, err = r.required(HeaderNatsSubject); err != nil {
		return f, err
	}
	var ok bool
	if f.MailboxSession, f.MailboxContext, ok = ParseSessionMailbox(f.Subject); !ok {
		return f, refusal(RefusalInvalidHeader, HeaderNatsSubject)
	}
	if f.Sequence, err = r.requiredSequence(HeaderNatsSequence); err != nil {
		return f, err
	}
	if f.Sequence < 1 {
		return f, refusal(RefusalInvalidHeader, HeaderNatsSequence)
	}
	stamp, err := r.required(HeaderNatsTimeStamp)
	if err != nil {
		return f, err
	}
	storedAt, ok := ParseNatsTimeStamp(stamp)
	if !ok {
		return f, refusal(RefusalInvalidHeader, HeaderNatsTimeStamp)
	}
	f.StoredAtNs = storedAt.UnixNano()
	if f.LastSequence, err = r.requiredSequence(HeaderNatsLastSequence); err != nil {
		return f, err
	}
	if f.LastSequence >= f.Sequence {
		return f, refusal(RefusalInvalidHeader, HeaderNatsLastSequence)
	}
	if f.MailboxStreamID, err = r.requiredValue(HeaderMailboxStreamID, ValidStreamID); err != nil {
		return f, err
	}
	catchup := f.Kind == FrameKindCatchup
	if catchup {
		if f.CatchupRequestID, err = r.requiredValue(HeaderFrameRequest, isRandomID); err != nil {
			return f, err
		}
	}
	if err := r.forbid(HeaderRolePredecessor); err != nil {
		return f, err
	}
	if catchup && r.headers[HeaderGapKind] == GapKindWithheld {
		if f.Item, err = r.withheld(&f, body); err != nil {
			return f, err
		}
		return f, nil
	}
	if _, isMarker := r.headers[HeaderMarker]; catchup && !isMarker {
		if err := r.gapBefore(&f); err != nil {
			return f, err
		}
	}
	if f.GapBefore == nil {
		if err := r.forbid(HeaderGapFirstSeq); err != nil {
			return f, err
		}
	}
	if f.Item, err = r.item(&f); err != nil {
		return f, err
	}
	return f, nil
}

func DecodeFrame(headers map[string][]string, body []byte) (Frame, error) {
	r, err := newFrameReader(headers)
	if err != nil {
		return Frame{}, err
	}
	return r.frame(body)
}

type StoredCopy struct {
	Subject  string
	Sequence uint64
	StoredAt time.Time
	Headers  map[string][]string
}

type ServiceFrame struct {
	Stored       StoredCopy
	ReadStreamID string
	RequestID    string
	LastSequence uint64
	RetentionGap bool
	Withheld     bool
}

func BuildServiceFrame(in ServiceFrame) (Headers, error) {
	stored, err := newFrameReader(in.Stored.Headers)
	if err != nil {
		return nil, err
	}
	stamp, err := FormatNatsTimeStamp(in.Stored.StoredAt)
	if err != nil {
		return nil, err
	}
	sequence := FormatSequence(in.Stored.Sequence)
	headers := make(Headers, 0, 10+len(itemHeaders))
	headers = append(headers,
		HeaderField{HeaderNatsStream, MailboxStream},
		HeaderField{HeaderNatsSubject, in.Stored.Subject},
		HeaderField{HeaderNatsSequence, sequence},
		HeaderField{HeaderNatsTimeStamp, stamp},
		HeaderField{HeaderNatsLastSequence, FormatSequence(in.LastSequence)},
		HeaderField{HeaderMailboxStreamID, in.ReadStreamID},
		HeaderField{HeaderFrame, FrameKindCatchup},
		HeaderField{HeaderFrameRequest, in.RequestID},
	)
	if in.Withheld {
		if _, _, ok := ParseSessionMailbox(in.Stored.Subject); !ok {
			return nil, refusal(RefusalInvalidHeader, HeaderNatsSubject)
		}
		if err := stored.forbid(HeaderMarker); err != nil {
			return nil, err
		}
	} else {
		for _, name := range itemHeaders {
			if value, ok := stored.headers[name]; ok {
				headers = append(headers, HeaderField{name, value})
			}
		}
	}
	if in.RetentionGap {
		headers = append(headers, HeaderField{HeaderGapKind, GapKindRetention}, HeaderField{HeaderGapFirstSeq, sequence})
	}
	if in.Withheld {
		headers = append(headers, HeaderField{HeaderGapKind, GapKindWithheld}, HeaderField{HeaderGapFirstSeq, sequence})
	}
	built, err := newFrameReader(headers.Map())
	if err != nil {
		return nil, err
	}
	if _, err := built.frame(nil); err != nil {
		return nil, err
	}
	return headers, nil
}

type CatchupGap struct {
	Kind     string `json:"kind"`
	FirstSeq uint64 `json:"first_seq"`
}

func DecodeCatchupGap(raw []byte) (*CatchupGap, error) {
	if err := checkJSONText(raw); err != nil {
		return nil, fmt.Errorf("native: a catch-up gap: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("native: a catch-up gap is null or an object: %w", err)
	}
	if fields == nil {
		return nil, nil
	}
	var kind string
	if json.Unmarshal(fields["kind"], &kind) != nil || !slices.Contains(catchupGapKinds, kind) {
		return nil, fmt.Errorf("native: a catch-up gap's kind %s is none of %v", fields["kind"], catchupGapKinds)
	}
	firstSeq, ok := wholeNumber(fields["first_seq"], JSONSequenceMax)
	if !ok || firstSeq < 1 {
		return nil, fmt.Errorf("native: a catch-up gap's first_seq %s is no sequence from 1", fields["first_seq"])
	}
	return &CatchupGap{Kind: kind, FirstSeq: firstSeq}, nil
}

func DecodeRestoredThrough(mailboxStreamID string, tail uint64, raw json.RawMessage) (*uint64, error) {
	if !ValidStreamID(mailboxStreamID) {
		return nil, fmt.Errorf("native: restored_through of %q, which is no stream identity", mailboxStreamID)
	}
	if raw == nil {
		return nil, nil
	}
	if err := checkJSONText(raw); err != nil {
		return nil, fmt.Errorf("native: restored_through: %w", err)
	}
	restoredThrough, ok := wholeNumber(raw, JSONSequenceMax)
	if !ok {
		return nil, fmt.Errorf("native: restored_through %s is no whole number from 0 to %d", raw, uint64(JSONSequenceMax))
	}
	if restoredThrough > tail {
		return nil, fmt.Errorf("native: restored_through %d is above the tail %d", restoredThrough, tail)
	}
	return &restoredThrough, nil
}

func EncodeRestoredThrough(mailboxStreamID string, tail, restoredThrough uint64) ([]byte, error) {
	raw, err := appendJSONSequence(nil, restoredThrough)
	if err != nil {
		return nil, err
	}
	if _, err := DecodeRestoredThrough(mailboxStreamID, tail, raw); err != nil {
		return nil, err
	}
	return raw, nil
}
