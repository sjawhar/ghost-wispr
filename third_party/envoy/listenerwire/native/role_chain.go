package native

import (
	"fmt"
	"slices"
	"strconv"
)

type RoleChainRequest struct {
	Kind         string
	Session      string
	Continuation string
}

type RoleChainRow struct {
	Successor   string
	Predecessor string
	State       string
}

type RoleChainAnswer struct {
	Outcome      string
	Rows         []RoleChainRow
	Continuation string
	RetryAfterMs uint64
	Reason       string
}

type RoleChainRequestError struct {
	Reason string
	Err    error
}

func (e *RoleChainRequestError) Error() string {
	return fmt.Sprintf("%v (%s)", e.Err, e.Reason)
}

func (e *RoleChainRequestError) Unwrap() error { return e.Err }

var roleChainRequestFields = []string{"protocol", "kind", "session", "continuation"}

var roleChainOutcomeFields = map[string][]string{
	RoleChainOutcomePage:        {"rows", "continuation"},
	RoleChainOutcomeRestart:     nil,
	RoleChainOutcomeUnavailable: {"retry_after_ms"},
	RoleChainOutcomeRefused:     {"reason"},
}

const roleChainRowBlank = `{"successor":"","predecessor":"","state":""}`

func (r *recordReader) roleChainContinuation() string {
	if r.failed() != nil || isJSONNull(r.fields["continuation"]) {
		return ""
	}
	return r.matching("continuation", roleChainContinuationPattern.MatchString, "a continuation")
}

func appendRoleChainContinuation(out []byte, continuation string) []byte {
	if continuation == "" {
		return append(out, "null"...)
	}
	return appendJSONString(out, continuation)
}

func DecodeRoleChainRequest(raw []byte) (RoleChainRequest, error) {
	refuse := func(reason string, err error) (RoleChainRequest, error) {
		return RoleChainRequest{}, &RoleChainRequestError{Reason: reason, Err: err}
	}
	r := readRecord("role chain request", raw, RoleChainRequestMaxBytes)
	protocol := r.integer("protocol", JSONSequenceMax)
	if err := r.failed(); err != nil {
		return refuse(RoleChainRefusalMalformed, err)
	}
	if protocol != RoleChainProtocol {
		return refuse(RoleChainRefusalUnknownProtocol, fmt.Errorf("native: role chain request: protocol %d", protocol))
	}
	var kind string
	if !r.decode("kind", &kind, "a string") {
		return refuse(RoleChainRefusalMalformed, r.failed())
	}
	if !slices.Contains(roleChainKinds, kind) {
		return refuse(RoleChainRefusalUnknownKind, fmt.Errorf("native: role chain request: kind %q", kind))
	}
	r.keys(roleChainRequestFields)
	request := RoleChainRequest{Kind: kind, Session: r.session("session"), Continuation: r.roleChainContinuation()}
	if err := r.failed(); err != nil {
		return refuse(RoleChainRefusalMalformed, err)
	}
	return request, nil
}

func EncodeRoleChainRequest(req RoleChainRequest) ([]byte, error) {
	if req.Kind != RoleChainKindChain {
		return nil, fmt.Errorf("native: role chain request: kind %q", req.Kind)
	}
	out := strconv.AppendInt([]byte(`{"protocol":`), RoleChainProtocol, 10)
	out = appendJSONString(append(out, `,"kind":`...), req.Kind)
	out = appendJSONString(append(out, `,"session":`...), req.Session)
	out = append(appendRoleChainContinuation(append(out, `,"continuation":`...), req.Continuation), '}')
	if _, err := DecodeRoleChainRequest(out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *recordReader) roleChainRow(i int, value []byte) RoleChainRow {
	row := r.object("row "+strconv.Itoa(i), value)
	return RoleChainRow{Successor: row.session("successor"), Predecessor: row.session("predecessor"), State: row.word("state", roleChainStates)}
}

func checkRoleChainPage(r *recordReader, a RoleChainAnswer, req RoleChainRequest) {
	switch {
	case req.Session == "":
		r.fail("a page answers no request")
		return
	case a.Continuation != "" && len(a.Rows) == 0:
		r.fail("a continuation beside no row")
		return
	}
	named := map[string]bool{req.Session: true}
	for i, row := range a.Rows {
		if !named[row.Successor] {
			if req.Continuation == "" {
				r.fail("row %d goes on from %s, which neither the request nor an earlier row names", i, row.Successor)
				return
			}
			named[row.Successor] = true
		}
		if named[row.Predecessor] {
			r.fail("row %d names %s again", i, row.Predecessor)
			return
		}
		named[row.Predecessor] = true
	}
}

func checkRoleChainAnswered(req RoleChainRequest) error {
	if req == (RoleChainRequest{}) {
		return nil
	}
	if _, err := EncodeRoleChainRequest(req); err != nil {
		return fmt.Errorf("native: role chain answer: the request it answers: %w", err)
	}
	return nil
}

func DecodeRoleChainAnswer(raw []byte, req RoleChainRequest) (RoleChainAnswer, error) {
	if err := checkRoleChainAnswered(req); err != nil {
		return RoleChainAnswer{}, err
	}
	r := readRecord("role chain answer", raw, RoleChainAnswerMaxBytes)
	r.protocol(RoleChainProtocol)
	answer := RoleChainAnswer{Outcome: r.word("outcome", roleChainOutcomes)}
	if r.failed() == nil {
		switch answer.Outcome {
		case RoleChainOutcomePage:
			values := r.array("rows")
			answer.Rows = make([]RoleChainRow, 0, len(values))
			for i, value := range values {
				answer.Rows = append(answer.Rows, r.roleChainRow(i, value))
			}
			answer.Continuation = r.roleChainContinuation()
			if r.failed() == nil {
				checkRoleChainPage(r, answer, req)
			}
		case RoleChainOutcomeRestart:
			if req.Session == "" || req.Continuation == "" {
				r.fail("a restart answers no continued request")
			}
		case RoleChainOutcomeUnavailable:
			answer.RetryAfterMs = r.integerWithin("retry_after_ms", 1, JSONSequenceMax)
		case RoleChainOutcomeRefused:
			r.decode("reason", &answer.Reason, "a string")
		}
	}
	if err := r.failed(); err != nil {
		return RoleChainAnswer{}, err
	}
	return answer, nil
}

func appendRoleChainRow(out []byte, row RoleChainRow) []byte {
	out = appendJSONString(append(out, `{"successor":`...), row.Successor)
	out = appendJSONString(append(out, `,"predecessor":`...), row.Predecessor)
	out = appendJSONString(append(out, `,"state":`...), row.State)
	return append(out, '}')
}

func EncodeRoleChainAnswer(a RoleChainAnswer, req RoleChainRequest) ([]byte, error) {
	fields, ok := roleChainOutcomeFields[a.Outcome]
	if !ok {
		return nil, fmt.Errorf("native: role chain answer: unknown outcome %q", a.Outcome)
	}
	for _, extra := range []struct {
		field string
		given bool
	}{
		{"rows", a.Rows != nil},
		{"continuation", a.Continuation != ""},
		{"retry_after_ms", a.RetryAfterMs != 0},
		{"reason", a.Reason != ""},
	} {
		if extra.given && !slices.Contains(fields, extra.field) {
			return nil, fmt.Errorf("native: role chain answer: %s beside %s", extra.field, a.Outcome)
		}
	}
	out := strconv.AppendInt([]byte(`{"protocol":`), RoleChainProtocol, 10)
	out = appendJSONString(append(out, `,"outcome":`...), a.Outcome)
	switch a.Outcome {
	case RoleChainOutcomePage:
		out = append(out, `,"rows":[`...)
		for i, row := range a.Rows {
			if i > 0 {
				out = append(out, ',')
			}
			out = appendRoleChainRow(out, row)
		}
		out = appendRoleChainContinuation(append(out, `],"continuation":`...), a.Continuation)
	case RoleChainOutcomeUnavailable:
		out = strconv.AppendUint(append(out, `,"retry_after_ms":`...), a.RetryAfterMs, 10)
	case RoleChainOutcomeRefused:
		if !slices.Contains(roleChainRefusalReasons, a.Reason) {
			return nil, fmt.Errorf("native: role chain answer: unknown refusal %q", a.Reason)
		}
		out = appendJSONString(append(out, `,"reason":`...), a.Reason)
	}
	out = append(out, '}')
	if _, err := DecodeRoleChainAnswer(out, req); err != nil {
		return nil, err
	}
	return out, nil
}

func RoleChainRowBytes(row RoleChainRow) (int, error) {
	if !ValidNativeSessionID(row.Successor) || !ValidNativeSessionID(row.Predecessor) {
		return 0, fmt.Errorf("native: role chain row: a session id is not of the native path")
	}
	if !slices.Contains(roleChainStates, row.State) {
		return 0, fmt.Errorf("native: role chain row: unknown state %q", row.State)
	}
	return len(roleChainRowBlank) + len(row.Successor) + len(row.Predecessor) + len(row.State), nil
}

func RoleChainPageTake(rowBytes []int) int {
	return pageTake(rowBytes, RoleChainPageMetadataMaxBytes, RoleChainAnswerMaxBytes, len(rowBytes))
}
