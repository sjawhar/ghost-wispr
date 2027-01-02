package listenerwire

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// The query keys of GET /v1/sessions.
const (
	SessionsIDsKey        = "ids"
	SessionsIncludeKey    = "include"
	SessionsDirKey        = "dir"
	SessionsTitleKey      = "title"
	SessionsMachineKey    = "machine"
	SessionsSubagentsKey  = "subagents"
	SessionsUntitledKey   = "untitled"
	SessionsExcludeIDsKey = "exclude_ids"
	SessionsLimitKey      = "limit"
)

// SessionsIncludeUnresponsive is the include value that lists the unresponsive sessions beside the
// live ones.
const SessionsIncludeUnresponsive = "unresponsive"

// MaxSessionPageLimit is the largest limit GET /v1/sessions takes.
const MaxSessionPageLimit = 1000

// SessionsTotalHeader is the header of a GET /v1/sessions answer to a request with a limit that
// holds total: how many sessions the selectors and the caller's view kept, before the limit cut
// them.
const SessionsTotalHeader = "Envoy-Total"

// SessionsQuery is the query of GET /v1/sessions. Its zero value asks for every live session, as a
// client that sends no query does.
//
// IDs nil lists every session, and a non-nil IDs only the sessions it names, so an empty non-nil
// IDs lists none. Dir and Title match a substring of the session's dir and title, and Machine the
// session's host or machine_id exactly. OmitSubagents leaves out a session whose title ends
// "(@<name> subagent)", OmitUntitled one whose title is empty, and ExcludeIDs the sessions it
// names, such as the caller's own. IDs apply before the listener hides the sessions of private
// projects the caller may not see, and Dir and Title once it has judged a session's own projects,
// before its roles and topics; Machine, OmitSubagents, OmitUntitled and ExcludeIDs apply after the
// caller's view, so what they keep tells nothing of a hidden session.
//
// Limit 0 asks for every matching session in one answer, from one read of the listener's session
// copy: the complete set, each session once. IncludeUnresponsive adds the sessions that run with no
// entry in that copy, which name no directory and no machine, and those of them that the listener
// had no time to ask whether they run. Both kinds come from that one read, so a session that
// registers again during the request is not lost between them. One that registers while the listener
// waits for its answer is still left out where nobody answers for it. A Limit from 1 to
// MaxSessionPageLimit asks for the first Limit matching sessions in the order of their session_id, and the answer's
// SessionsTotalHeader holds how many matched (SessionsTotal). An answer holds every matching
// session when its query has no Limit, or when its total equals its row count. No answer continues
// another.
type SessionsQuery struct {
	IDs                 []string
	IncludeUnresponsive bool
	Dir                 string
	Title               string
	Machine             string
	OmitSubagents       bool
	OmitUntitled        bool
	ExcludeIDs          []string
	Limit               int
}

// SessionsQueryError is ParseSessionsRawQuery's refusal of a query: Key names the query key at
// fault, or is empty for a query of more than 10,000 parameters, and Reason says what is wrong.
type SessionsQueryError struct {
	Key    string
	Reason string
}

func (e *SessionsQueryError) Error() string { return e.Reason }

// Values is the query a client sends for q: one key for each field q sets. It sends every Limit but
// 0, so the listener refuses a negative one rather than answer every session.
func (q SessionsQuery) Values() url.Values {
	values := url.Values{}
	if q.IDs != nil {
		values.Set(SessionsIDsKey, strings.Join(q.IDs, ","))
	}
	if q.IncludeUnresponsive {
		values.Set(SessionsIncludeKey, SessionsIncludeUnresponsive)
	}
	for key, value := range map[string]string{SessionsDirKey: q.Dir, SessionsTitleKey: q.Title, SessionsMachineKey: q.Machine} {
		if value != "" {
			values.Set(key, value)
		}
	}
	if q.OmitSubagents {
		values.Set(SessionsSubagentsKey, "false")
	}
	if q.OmitUntitled {
		values.Set(SessionsUntitledKey, "false")
	}
	if len(q.ExcludeIDs) > 0 {
		values.Set(SessionsExcludeIDsKey, strings.Join(q.ExcludeIDs, ","))
	}
	if q.Limit != 0 {
		values.Set(SessionsLimitKey, strconv.Itoa(q.Limit))
	}
	return values
}

const maxSessionsQueryParams = 10000

// ParseSessionsRawQuery reads GET /v1/sessions's raw query as the listener does: pair by pair, as
// url.ParseQuery does. Its refusal is nil for a query it reads. It refuses a query of more than
// 10,000 parameters, Go's default bound for a query (net/url), past which url.ParseQuery reads no
// pair at all. It refuses a limit, machine, subagents, untitled or exclude_ids whose escape does not
// decode or that an unescaped semicolon joins to another pair, which url.ParseQuery would drop and
// so widen the list. It refuses a limit, machine, subagents, untitled, ids or exclude_ids sent more
// than once, an empty limit or one outside 1 to MaxSessionPageLimit, an empty machine, a subagents
// or untitled other than true or false, and an ids or exclude_ids of more than MaxSessionQueryIDs
// sessions. A pair of any other key that does not decode is dropped, and a key it does not know is
// ignored.
func ParseSessionsRawQuery(raw string) (SessionsQuery, *SessionsQueryError) {
	if strings.Count(raw, "&") >= maxSessionsQueryParams {
		return SessionsQuery{}, &SessionsQueryError{Reason: fmt.Sprintf("the query holds more than %d parameters", maxSessionsQueryParams)}
	}
	values := url.Values{}
	for pair := range strings.SplitSeq(raw, "&") {
		key, value, _ := strings.Cut(pair, "=")
		name, keyErr := url.QueryUnescape(key)
		decoded, valueErr := url.QueryUnescape(value)
		if keyErr == nil && valueErr == nil && !strings.Contains(pair, ";") {
			if pair != "" {
				values[name] = append(values[name], decoded)
			}
			continue
		}
		if strict := strictKeyIn(pair); strict != "" {
			return SessionsQuery{}, &SessionsQueryError{Key: strict, Reason: strict + " is not one query value: its escape does not decode, or a semicolon joins it to another pair"}
		}
	}
	return parseSessionsValues(values)
}

var strictSessionsKeys = []string{SessionsLimitKey, SessionsMachineKey, SessionsSubagentsKey, SessionsUntitledKey, SessionsExcludeIDsKey}

func strictKeyIn(pair string) string {
	for part := range strings.SplitSeq(pair, ";") {
		key, _, _ := strings.Cut(part, "=")
		if name, err := url.QueryUnescape(key); err == nil && slices.Contains(strictSessionsKeys, name) {
			return name
		}
	}
	return ""
}

func parseSessionsValues(values url.Values) (SessionsQuery, *SessionsQueryError) {
	q := SessionsQuery{
		IncludeUnresponsive: slices.Contains(strings.Split(values.Get(SessionsIncludeKey), ","), SessionsIncludeUnresponsive),
		Dir:                 values.Get(SessionsDirKey),
		Title:               values.Get(SessionsTitleKey),
	}
	var refusal *SessionsQueryError
	if q.Machine, refusal = sessionsValue(values, SessionsMachineKey); refusal != nil {
		return SessionsQuery{}, refusal
	}
	if values.Has(SessionsMachineKey) && q.Machine == "" {
		return SessionsQuery{}, &SessionsQueryError{Key: SessionsMachineKey, Reason: SessionsMachineKey + " takes a host or machine_id, not an empty value"}
	}
	if values.Has(SessionsIDsKey) {
		if q.IDs, refusal = sessionIDList(values, SessionsIDsKey); refusal != nil {
			return SessionsQuery{}, refusal
		}
	}
	if values.Has(SessionsExcludeIDsKey) {
		excluded, refusal := sessionIDList(values, SessionsExcludeIDsKey)
		if refusal != nil {
			return SessionsQuery{}, refusal
		}
		if len(excluded) > 0 {
			q.ExcludeIDs = excluded
		}
	}
	keepSubagents, refusal := sessionsFlag(values, SessionsSubagentsKey)
	if refusal != nil {
		return SessionsQuery{}, refusal
	}
	keepUntitled, refusal := sessionsFlag(values, SessionsUntitledKey)
	if refusal != nil {
		return SessionsQuery{}, refusal
	}
	q.OmitSubagents, q.OmitUntitled = !keepSubagents, !keepUntitled
	if values.Has(SessionsLimitKey) {
		limit, refusal := sessionsValue(values, SessionsLimitKey)
		if refusal != nil {
			return SessionsQuery{}, refusal
		}
		var err error
		if q.Limit, err = strconv.Atoi(limit); err != nil || q.Limit < 1 || q.Limit > MaxSessionPageLimit {
			return SessionsQuery{}, &SessionsQueryError{Key: SessionsLimitKey, Reason: fmt.Sprintf("%s takes a whole number from 1 to %d", SessionsLimitKey, MaxSessionPageLimit)}
		}
	}
	return q, nil
}

func sessionsValue(values url.Values, key string) (string, *SessionsQueryError) {
	sent := values[key]
	if len(sent) > 1 {
		return "", &SessionsQueryError{Key: key, Reason: fmt.Sprintf("send the %s parameter once", key)}
	}
	if len(sent) == 0 {
		return "", nil
	}
	return sent[0], nil
}

func sessionIDList(values url.Values, key string) ([]string, *SessionsQueryError) {
	sent, refusal := sessionsValue(values, key)
	if refusal != nil {
		return nil, refusal
	}
	ids := []string{}
	seen := map[string]bool{}
	for field := range strings.SplitSeq(sent, ",") {
		id := strings.TrimSpace(field)
		if id == "" || seen[id] {
			continue
		}
		if len(ids) == MaxSessionQueryIDs {
			return nil, &SessionsQueryError{Key: key, Reason: fmt.Sprintf("%s may name at most %d sessions", key, MaxSessionQueryIDs)}
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

func sessionsFlag(values url.Values, key string) (bool, *SessionsQueryError) {
	if !values.Has(key) {
		return true, nil
	}
	sent, refusal := sessionsValue(values, key)
	if refusal != nil {
		return false, refusal
	}
	switch sent {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, &SessionsQueryError{Key: key, Reason: key + " takes true or false"}
}

// SessionsTotal reads total from the header of a GET /v1/sessions answer to a request with a
// limit: how many sessions the selectors and the caller's view kept. ok is false for an answer with
// no total, which a request without a limit gets, and for a header that holds anything but one
// whole number.
func SessionsTotal(header http.Header) (total int, ok bool) {
	values := header.Values(SessionsTotalHeader)
	if len(values) != 1 || values[0] == "" || strings.Trim(values[0], "0123456789") != "" {
		return 0, false
	}
	total, err := strconv.Atoi(values[0])
	return total, err == nil
}
