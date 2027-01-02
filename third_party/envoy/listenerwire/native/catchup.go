package native

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type PredecessorSeq struct {
	Session string
	LastSeq uint64
}

type ProgressReport []PredecessorSeq

type PredecessorMail bool

type InheritedReadRequest struct {
	Request  string
	Progress ProgressReport
	From     string
}

type InheritedReadAnswer struct {
	Request string
	Covered []PredecessorSeq
	Next    string
}

type PendingCatchupRequest struct {
	Kind    string
	Request string
	Covered []string
}

type FrameAcceptanceContext struct {
	Session string
	Pending *PendingCatchupRequest
}

func readPredecessorSeqs(r *recordReader, what string, raw json.RawMessage, least uint64) []PredecessorSeq {
	if r.failed() != nil {
		return nil
	}
	var values []json.RawMessage
	if isJSONNull(raw) || json.Unmarshal(raw, &values) != nil {
		r.fail("%s is not a list", what)
		return nil
	}
	entries := make([]PredecessorSeq, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for i, value := range values {
		entry := r.object(what+" entry "+strconv.Itoa(i), value)
		entry.keys([]string{"session", "last_seq"})
		session := entry.session("session")
		lastSeq := entry.integer("last_seq", JSONSequenceMax)
		if r.failed() == nil && lastSeq < least {
			entry.fail("last_seq is not a whole number from %d to %d", least, uint64(JSONSequenceMax))
		}
		if _, named := seen[session]; named && r.failed() == nil {
			r.fail("%s names predecessor %s twice", what, session)
		}
		if r.failed() != nil {
			return nil
		}
		seen[session] = struct{}{}
		entries = append(entries, PredecessorSeq{Session: session, LastSeq: lastSeq})
	}
	return entries
}

func appendPredecessorSeqs(out []byte, entries []PredecessorSeq) ([]byte, error) {
	out = append(out, '[')
	var err error
	for i, entry := range entries {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, `{"session":`...)
		out = appendJSONString(out, entry.Session)
		out = append(out, `,"last_seq":`...)
		if out, err = appendJSONSequence(out, entry.LastSeq); err != nil {
			return nil, err
		}
		out = append(out, '}')
	}
	return append(out, ']'), nil
}

func appendOptionalSession(out []byte, session string) []byte {
	if session == "" {
		return append(out, "null"...)
	}
	return appendJSONString(out, session)
}

func (r *recordReader) optionalSession(key string) string {
	if r.failed() != nil || isJSONNull(r.fields[key]) {
		return ""
	}
	return r.session(key)
}

func DecodeProgressReport(raw []byte) (ProgressReport, error) {
	r := &recordReader{what: "progress report", err: new(error)}
	if err := checkJSONText(raw); err != nil {
		r.fail("%v", err)
	}
	report := readPredecessorSeqs(r, "the report", raw, 1)
	if err := r.failed(); err != nil {
		return nil, err
	}
	return report, nil
}

func EncodeProgressReport(report ProgressReport) ([]byte, error) {
	raw, err := appendPredecessorSeqs(nil, report)
	if err != nil {
		return nil, err
	}
	if _, err := DecodeProgressReport(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func ProgressReportWithin(report ProgressReport, before *InheritedReadAnswer) bool {
	sent := make(map[string]uint64)
	if before != nil {
		for _, entry := range before.Covered {
			sent[entry.Session] = entry.LastSeq
		}
	}
	for _, entry := range report {
		last, ok := sent[entry.Session]
		if !ok || entry.LastSeq > last {
			return false
		}
	}
	return true
}

func DecodePredecessorMail(raw []byte) (PredecessorMail, error) {
	var value any
	if err := checkJSONText(raw); err != nil {
		return false, fmt.Errorf("native: predecessor mail: %w", err)
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, fmt.Errorf("native: predecessor mail: not JSON: %w", err)
	}
	held, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("native: predecessor mail: %s is not true or false", raw)
	}
	return PredecessorMail(held), nil
}

func EncodePredecessorMail(held PredecessorMail) []byte {
	return strconv.AppendBool(nil, bool(held))
}

func appendFormHead(request string) []byte {
	out := append([]byte(`{"v":`), strconv.Itoa(CatchupFormVersion)...)
	out = append(out, `,"request":`...)
	return appendJSONString(out, request)
}

func DecodeInheritedReadRequest(raw []byte) (InheritedReadRequest, error) {
	r := readRecord("inherited-read request", raw, 0)
	r.keys([]string{"v", "request", ProgressReportField, "from"})
	r.version(CatchupFormVersion)
	request := InheritedReadRequest{
		Request:  r.matching("request", isRandomID, "32 lowercase hexadecimal characters"),
		Progress: readPredecessorSeqs(r, ProgressReportField, r.fields[ProgressReportField], 1),
		From:     r.optionalSession("from"),
	}
	if err := r.failed(); err != nil {
		return InheritedReadRequest{}, err
	}
	return request, nil
}

func EncodeInheritedReadRequest(r InheritedReadRequest) ([]byte, error) {
	out := append(appendFormHead(r.Request), `,"`+ProgressReportField+`":`...)
	out, err := appendPredecessorSeqs(out, r.Progress)
	if err != nil {
		return nil, err
	}
	out = append(out, `,"from":`...)
	out = append(appendOptionalSession(out, r.From), '}')
	if _, err := DecodeInheritedReadRequest(out); err != nil {
		return nil, err
	}
	return out, nil
}

func DecodeInheritedReadAnswer(raw []byte) (InheritedReadAnswer, error) {
	r := readRecord("inherited-read answer", raw, 0)
	r.keys([]string{"v", "request", "covered", "next"})
	r.version(CatchupFormVersion)
	answer := InheritedReadAnswer{
		Request: r.matching("request", isRandomID, "32 lowercase hexadecimal characters"),
		Covered: readPredecessorSeqs(r, "covered", r.fields["covered"], 0),
		Next:    r.optionalSession("next"),
	}
	if r.failed() == nil && answer.Next != "" {
		switch {
		case len(answer.Covered) == 0:
			r.fail("next beside no covered predecessor")
		case slices.ContainsFunc(answer.Covered, func(entry PredecessorSeq) bool { return entry.Session == answer.Next }):
			r.fail("next %s is a covered predecessor", answer.Next)
		}
	}
	if err := r.failed(); err != nil {
		return InheritedReadAnswer{}, err
	}
	return answer, nil
}

func EncodeInheritedReadAnswer(a InheritedReadAnswer) ([]byte, error) {
	out := append(appendFormHead(a.Request), `,"covered":`...)
	out, err := appendPredecessorSeqs(out, a.Covered)
	if err != nil {
		return nil, err
	}
	out = append(out, `,"next":`...)
	out = append(appendOptionalSession(out, a.Next), '}')
	if _, err := DecodeInheritedReadAnswer(out); err != nil {
		return nil, err
	}
	return out, nil
}

var inheritedReadPageRequest = strings.Repeat("0", randomIDHexLength)

func InheritedReadPageTake(predecessors []PredecessorSeq, sourceLimit int64) (int, error) {
	budget, err := StoredReadPageBudgetBytes(sourceLimit)
	if err != nil {
		return 0, err
	}
	seen := make(map[string]struct{}, len(predecessors))
	for _, entry := range predecessors {
		if !ValidNativeSessionID(entry.Session) || entry.LastSeq > JSONSequenceMax {
			return 0, fmt.Errorf("native: inherited-read page: invalid predecessor entry")
		}
		if _, exists := seen[entry.Session]; exists {
			return 0, fmt.Errorf("native: inherited-read page: a predecessor is named twice")
		}
		seen[entry.Session] = struct{}{}
	}
	fits := func(taken int) (bool, error) {
		answer := InheritedReadAnswer{Request: inheritedReadPageRequest, Covered: predecessors[:taken]}
		if taken < len(predecessors) {
			answer.Next = predecessors[taken].Session
		}
		raw, err := EncodeInheritedReadAnswer(answer)
		return int64(len(raw)) <= budget, err
	}
	fitting, past := 0, len(predecessors)+1
	for taken := 1; taken < past; taken *= 2 {
		ok, err := fits(taken)
		if err != nil {
			return 0, err
		}
		if !ok {
			past = taken
			break
		}
		fitting = taken
	}
	for past-fitting > 1 {
		taken := fitting + (past-fitting)/2
		ok, err := fits(taken)
		if err != nil {
			return 0, err
		}
		if ok {
			fitting = taken
		} else {
			past = taken
		}
	}
	return fitting, nil
}

func BuildInheritedReadAnswer(request string, predecessors []PredecessorSeq, sourceLimit int64) (InheritedReadAnswer, error) {
	if !isRandomID(request) {
		return InheritedReadAnswer{}, fmt.Errorf("native: inherited-read answer: invalid request id")
	}
	taken, err := InheritedReadPageTake(predecessors, sourceLimit)
	if err != nil {
		return InheritedReadAnswer{}, err
	}
	answer := InheritedReadAnswer{Request: request, Covered: predecessors[:taken]}
	if taken < len(predecessors) {
		answer.Next = predecessors[taken].Session
	}
	return answer, nil
}

func AcceptFrameMailbox(f Frame, c FrameAcceptanceContext) bool {
	switch {
	case f.Mailbox != MailboxKindSession || f.MailboxSession == "":
		return false
	case f.MailboxSession == c.Session:
		return true
	}
	p := c.Pending
	return f.Kind == FrameKindCatchup &&
		p != nil && p.Kind == CatchupRequestInheritedRead &&
		f.CatchupRequestID == p.Request &&
		slices.Contains(p.Covered, f.MailboxSession)
}

func (r *recordReader) integerWithin(key string, least, max uint64) uint64 {
	if r.failed() != nil {
		return 0
	}
	value, ok := wholeNumber(r.fields[key], max)
	if !ok || value < least {
		r.fail("%s is not a whole number from %d to %d", key, least, max)
	}
	return value
}
