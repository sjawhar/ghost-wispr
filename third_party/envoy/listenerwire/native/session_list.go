package native

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
)

// SessionListBase is a list's log identity, first-writing number and 32-lowercase-hex id, saved with the list
// and its gap. A base from before recovery can still count if the log kept that list.
type SessionListBase struct {
	LogID   string
	ListSeq uint64
	Write   string
}

// SessionListRequest says what a session follows, or, with End, ends its list for good.
//
// Base is the list on which the change rests, kept after no_list and an own end, or nil for none. Add and Remove
// are topics whose change was never answered. With Whole, only beside Start after no_list, Add is the list saved
// under Base, unless no_list's CameBy differs from the saved list's: then it is what the agent follows now.
// Unanswered changes follow it. LastWrite and CameBy are those of the no_list which the whole list answers, and
// stand only beside Whole: the service takes the list only while both still hold, so a late one undoes no end and
// counts for no other stay on the path. LastWrite is empty for the null of a session without an entry, and CameBy
// is 0 for the null of one that never moved. Start is a program's first list, with its Presence. Saved names
// topics saved now.
// NewSession is true from a program that starts the session for the first time, on an empty conversation
// and with no earlier start in its record, whoever
// made the session's id. Replaces are the sessions that this one replaced, the newest first and at most
// SessionListMaxReplaces. It stands beside Start, and without it where the session names one again after
// SessionReplacedStatusTryAgain. It is nil where the request has none, and an empty one is not the same: only a
// request that has it gets Replaced in its answer. PathChange is the number of the session's newest move between
// its two paths, as its sign-in named it, and 0 if it never moved. It is nil where the sign-in named none, and
// stands only beside Start. So does PathChangeSaved, the newest one of an answer that the host has saved, sent
// back as it came, and empty where there is none.
// After changed to Whole, or to Start while the host still records that whole-list request, the library adds
// what it alone has if Base was nil, in another log or higher in the same log. After any other call only a
// higher Base in the same log leads to that. A Base over 1,000,000 above the service's highest known number
// counts as nil, and an answer below such a Base is taken on nil too.
//
// End is the id of the session's last sign-in, and a request with it has nothing else.
//
// A topic is any text here. The service judges each one and answers a wrong one in Refused, so one wrong topic
// does not cost a session its whole list.
type SessionListRequest struct {
	RequestID       string
	Start           bool
	Base            *SessionListBase
	Add             []string
	Remove          []string
	Whole           bool
	LastWrite       string
	CameBy          uint64
	Saved           []string
	NewSession      bool
	Replaces        []string
	Presence        *Presence
	PathChange      *uint64
	PathChangeSaved string
	End             string
}

// SessionTopicGap is what a followed topic leaves out, each a SessionTopicGap constant or a later release's word.
type SessionTopicGap struct {
	Topic string
	What  []string
}

// SessionList is the list in force. Write is new for each list taken, but survives renewal, a rewrite after
// loss and a handover; ListSeq can change while it stays. ListID is new at each sign-in. TakenOff names topics
// taken off that the host has not saved. LeftOut counts replaced sessions no longer counted. Where nonzero,
// LeftOutSince is when the newest of them was replaced, in milliseconds. CameBy is the move that began this stay
// on the path, 0 if the session never moved. Only lists with equal CameBy are compared for topics taken on and off.
type SessionList struct {
	SessionListBase
	ListID       string
	Topics       []string
	LeavesOut    []SessionTopicGap
	TakenOff     map[string][]string
	LeftOut      uint64
	LeftOutSince uint64
	CameBy       uint64
}

// SessionListLacks names missing mail of projects the caller may see, including lists between Base and this
// one. Others names missing mail beyond those projects too. The whole value is absent when nothing was left
// out and before the first list after a move. The host saves both with the list and tells its agent once,
// from its newest saved time for those rights or its first connection on this path.
type SessionListLacks struct {
	Projects []string
	Others   bool
}

// SessionTopicRefusal is a topic of the request, or of the path before, that is not followed, and in Instead the
// one to follow in its place, where there is one. A session gives its host a Reason of a later release as it stands.
type SessionTopicRefusal struct {
	Topic   string
	Reason  string
	Instead string
}

// SessionTopicsLater are topics of the request, or of the path before, that cannot be judged now.
type SessionTopicsLater struct {
	Topics       []string
	RetryAfterMs uint64
}

// SessionReplaced is what became of a session that the request named in Replaces. Status is a SessionReplacedStatus
// constant or a later release's word. By is SessionReplacedStatusHeld's alone, the session to which its mail leads,
// and RetryAfterMs SessionReplacedStatusTryAgain's.
type SessionReplaced struct {
	Status       string
	By           string
	RetryAfterMs uint64
}

// SessionListResult is what became of a request. SessionListStatusStored says that the change stands, and has List,
// Added, Refused, and Later only where there are such topics. SessionListStatusChanged says that another change came
// first, and has List and ContextID, the hash of the rights under which that list was stored: they can be other ones
// than the caller's. SessionListStatusNoList says that the service has no list on which the request could rest. Both
// have Lacks, which is nil where nothing was left out. SessionListStatusEnded has nothing else.
//
// Added are topics that the path before had and the request did not name. Replaced has a word on each session of the
// request's Replaces, and is nil where the request had none. PathChangeSaved says to the service alone which move the
// answer covers: the host saves it with the answer, and nobody else reads it. It is empty where there is none.
//
// Gap belongs only to stored and changed, where the base list was found lost or the stored whole list ends
// a request to restore it. The host saves it with the list and Base, and tells its agent once per list
// taken with that gap, even if a page already showed it. CameBy of no_list is the move of the next list,
// 0 if the session never moved. If different from the saved list's, the whole list comes from what the
// agent follows now, not that saved list. LastWrite of no_list names the session's last entry in the log, and is
// empty for the null of a session without one.
type SessionListResult struct {
	Status          string
	List            *SessionList
	ContextID       string
	Lacks           *SessionListLacks
	CameBy          uint64
	LastWrite       string
	Gap             *SessionMailPageGap
	Added           []string
	Refused         []SessionTopicRefusal
	Later           *SessionTopicsLater
	Replaced        map[string]SessionReplaced
	PathChangeSaved string
}

func (r *recordReader) texts(key string) []string {
	values := r.array(key)
	texts := make([]string, 0, len(values))
	for i, value := range values {
		item := &recordReader{what: r.what, fields: map[string]json.RawMessage{key: value}, err: new(error)}
		var text string
		if !item.decode(key, &text, "a string") {
			r.fail("%s %d is not a string", key, i)
		}
		texts = append(texts, text)
	}
	return texts
}

func (r *recordReader) words(key string) []string {
	words := r.texts(key)
	for i, word := range words {
		if !sessionWordPattern.MatchString(word) {
			r.fail("%s %d is not %s", key, i, sessionWordForm)
		}
	}
	return words
}

func (r *recordReader) takenOff() map[string][]string {
	topics := r.object("taken_off", r.fields["taken_off"])
	takenOff := make(map[string][]string, len(topics.fields))
	for _, reason := range slices.Sorted(maps.Keys(topics.fields)) {
		if !sessionWordPattern.MatchString(reason) {
			topics.fail("a reason is not %s", sessionWordForm)
		}
		takenOff[reason] = topics.texts(reason)
	}
	return takenOff
}

func (o *markObject) texts(name string, values []string) *markObject {
	return o.raw(name, markList(values, func(value string) []byte { return appendJSONString(nil, value) }))
}

func (r *recordReader) listBase() SessionListBase {
	return SessionListBase{LogID: r.storeID("log_id"), ListSeq: r.integerWithin("list_seq", 1, JSONSequenceMax), Write: r.hexID("write")}
}

func (o *markObject) listBase(b SessionListBase) *markObject {
	return o.text("log_id", b.LogID).number("list_seq", b.ListSeq).text("write", b.Write)
}

// DecodeSessionListRequest reads a change or the end of a session's list.
func DecodeSessionListRequest(raw []byte) (SessionListRequest, error) {
	r := readRecord("session list request", raw, 0)
	c := SessionListRequest{RequestID: r.requestID()}
	if r.has("end") {
		if !r.boolean("end") {
			r.fail("end is not true")
		}
		c.End = r.storeID("list_id")
	} else {
		r.listChange(&c)
	}
	if err := r.failed(); err != nil {
		return SessionListRequest{RequestID: c.RequestID}, err
	}
	return c, nil
}

func (r *recordReader) pathChangeSaved() string {
	if !r.has("path_change_saved") {
		return ""
	}
	return r.matching("path_change_saved", sessionPathChangeSavedPattern.MatchString,
		fmt.Sprintf("1 to %d letters, digits, dots, hyphens and underscores", SessionPathChangeSavedMaxBytes))
}

func (r *recordReader) replaces() []string {
	if !r.has("replaces") {
		return nil
	}
	replaces := r.texts("replaces")
	r.atMost(SessionListMaxReplaces, "replaced sessions", len(replaces))
	for i, session := range replaces {
		if !ValidNativeSessionID(session) {
			r.fail("replaces %d is not a session id of the native path", i)
		}
	}
	return replaces
}

func (r *recordReader) lastWrite() string {
	if r.has("last_write") && isJSONNull(r.fields["last_write"]) {
		return ""
	}
	return r.hexID("last_write")
}

func (r *recordReader) stay() uint64 {
	if r.has("came_by") && isJSONNull(r.fields["came_by"]) {
		return 0
	}
	return r.integerWithin("came_by", 1, JSONSequenceMax)
}

func (o *markObject) lastWrite(write string) *markObject {
	if write == "" {
		return o.raw("last_write", []byte("null"))
	}
	return o.text("last_write", write)
}

func (r *recordReader) listChange(c *SessionListRequest) {
	c.Start, c.Whole = r.boolean("start"), r.boolean("whole")
	if r.failed() == nil && !isJSONNull(r.fields["base"]) {
		base := r.object("base", r.fields["base"]).listBase()
		c.Base = &base
	}
	switch {
	case c.Whole && !c.Start:
		r.fail("a whole list without start")
	case c.Whole != r.has("last_write"):
		r.fail("only one of whole and last_write")
	case c.Whole != r.has("came_by"):
		r.fail("only one of whole and came_by")
	case c.Start != r.has("presence"):
		r.fail("only one of start and presence")
	case !c.Start && r.has("path_change"):
		r.fail("path_change without start")
	case !c.Start && r.has("path_change_saved"):
		r.fail("path_change_saved without start")
	}
	c.Add, c.Remove, c.Saved, c.NewSession = r.texts("add"), r.texts("remove"), r.texts("saved"), r.boolean("new_session")
	c.Replaces = r.replaces()
	if c.Whole {
		c.LastWrite, c.CameBy = r.lastWrite(), r.stay()
	}
	if c.Start && r.failed() == nil {
		presence := r.object("presence", r.fields["presence"]).presence()
		c.Presence = &presence
	}
	if r.has("path_change") {
		change := r.integer("path_change", JSONSequenceMax)
		c.PathChange = &change
	}
	c.PathChangeSaved = r.pathChangeSaved()
}

// EncodeSessionListRequest is the text of c. It refuses a request with End and anything else.
func EncodeSessionListRequest(c SessionListRequest) ([]byte, error) {
	o := newMarkObject().text("request_id", c.RequestID)
	if c.End != "" {
		if c.Start || c.Whole || c.LastWrite != "" || c.CameBy != 0 || c.NewSession || c.Base != nil || c.Replaces != nil || c.Presence != nil || c.PathChange != nil || c.PathChangeSaved != "" || len(c.Add)+len(c.Remove)+len(c.Saved) != 0 {
			return nil, fmt.Errorf("native: the end of a list beside a change")
		}
		return checked(o.boolean("end", true).text("list_id", c.End).bytes(), DecodeSessionListRequest)
	}
	o.boolean("start", c.Start)
	if c.Base == nil {
		o.raw("base", []byte("null"))
	} else {
		o.object("base", newMarkObject().listBase(*c.Base))
	}
	o.texts("add", c.Add).texts("remove", c.Remove).boolean("whole", c.Whole)
	if c.Whole || c.LastWrite != "" || c.CameBy != 0 {
		o.lastWrite(c.LastWrite)
		if c.CameBy == 0 {
			o.raw("came_by", []byte("null"))
		} else {
			o.number("came_by", c.CameBy)
		}
	}
	o.texts("saved", c.Saved).boolean("new_session", c.NewSession)
	if c.Replaces != nil {
		o.texts("replaces", c.Replaces)
	}
	if c.Presence != nil {
		presence, err := EncodePresence(*c.Presence)
		if err != nil {
			return nil, err
		}
		o.raw("presence", presence)
	}
	if c.PathChange != nil {
		o.number("path_change", *c.PathChange)
	}
	if c.PathChangeSaved != "" {
		o.text("path_change_saved", c.PathChangeSaved)
	}
	return checked(o.bytes(), DecodeSessionListRequest)
}

func (r *recordReader) sessionList() *SessionList {
	l := &SessionList{SessionListBase: r.listBase(), ListID: r.storeID("list_id"), Topics: r.texts("topics"), TakenOff: r.takenOff()}
	for i, value := range r.array("leaves_out") {
		gap := r.object("leaves_out "+strconv.Itoa(i), value)
		l.LeavesOut = append(l.LeavesOut, SessionTopicGap{Topic: gap.anyText("topic"), What: gap.words("what")})
	}
	if r.has("left_out") {
		l.LeftOut = r.integer("left_out", JSONSequenceMax)
	}
	if l.LeftOut != 0 {
		l.LeftOutSince = r.integerWithin("left_out_since", 1, JSONSequenceMax)
	}
	l.CameBy = r.cameBy()
	return l
}

func (r *recordReader) cameBy() uint64 {
	if !r.has("came_by") {
		return 0
	}
	return r.integerWithin("came_by", 1, JSONSequenceMax)
}

func (r *recordReader) lacks() *SessionListLacks {
	if !r.has("lacks") {
		return nil
	}
	left := r.object("lacks", r.fields["lacks"])
	return (&SessionListLacks{Projects: left.texts("projects"), Others: left.boolean("others")}).orNil()
}

func (l *SessionListLacks) orNil() *SessionListLacks {
	if l == nil || len(l.Projects) == 0 && !l.Others {
		return nil
	}
	return l
}

func (l *SessionTopicsLater) orNil() *SessionTopicsLater {
	if l == nil || len(l.Topics) == 0 {
		return nil
	}
	return l
}

func (r *recordReader) anyText(key string) string {
	var text string
	r.decode(key, &text, "a string")
	return text
}

func (l SessionList) object() *markObject {
	o := newMarkObject().listBase(l.SessionListBase).text("list_id", l.ListID).texts("topics", l.Topics).
		raw("leaves_out", markList(l.LeavesOut, func(g SessionTopicGap) []byte {
			return newMarkObject().text("topic", g.Topic).texts("what", g.What).bytes()
		})).
		object("taken_off", mapObject(l.TakenOff, func(o *markObject, reason string, topics []string) { o.texts(reason, topics) }))
	if l.LeftOut != 0 {
		o.number("left_out", l.LeftOut).number("left_out_since", l.LeftOutSince)
	}
	if l.CameBy != 0 {
		o.number("came_by", l.CameBy)
	}
	return o
}

func (r *recordReader) listResult() SessionListResult {
	result := SessionListResult{Status: r.word("status", sessionListStatuses)}
	if r.failed() != nil || result.Status == SessionListStatusEnded {
		return result
	}
	if result.Status == SessionListStatusNoList {
		result.LastWrite, result.Lacks, result.CameBy = r.lastWrite(), r.lacks(), r.cameBy()
		return result
	}
	result.List = r.object("list", r.fields["list"]).sessionList()
	if result.Status == SessionListStatusChanged {
		result.ContextID, result.Lacks = r.matching("context_id", ValidContextID, "a context id"), r.lacks()
		if r.has("gap") {
			gap := r.object("gap", r.fields["gap"]).sessionPageGap()
			result.Gap = &gap
		}
		return result
	}
	result.Added = r.texts("added")
	for i, value := range r.array("refused") {
		topic := r.object("refused "+strconv.Itoa(i), value)
		refusal := SessionTopicRefusal{Topic: topic.anyText("topic")}
		refusal.Reason, refusal.Instead = topic.topicReason()
		result.Refused = append(result.Refused, refusal)
	}
	if r.has("later") {
		later := r.object("later", r.fields["later"])
		result.Later = (&SessionTopicsLater{Topics: later.texts("topics"), RetryAfterMs: later.integerWithin("retry_after_ms", 1, JSONSequenceMax)}).orNil()
	}
	if r.has("replaced") {
		result.Replaced = mailboxesOf(r, "replaced", func(replaced *recordReader, session string) SessionReplaced {
			return replaced.object(session, replaced.fields[session]).sessionReplaced()
		})
	}
	if r.has("gap") {
		gap := r.object("gap", r.fields["gap"]).sessionPageGap()
		result.Gap = &gap
	}
	result.PathChangeSaved = r.pathChangeSaved()
	return result
}

func (r *recordReader) topicReason() (reason, instead string) {
	reason = r.sessionWord("reason")
	if r.has("instead") {
		if instead = r.anyText("instead"); instead == "" {
			r.fail("instead is empty")
		}
	}
	return reason, instead
}

func (o *markObject) topicReason(reason, instead string) *markObject {
	o.text("reason", reason)
	if instead != "" {
		o.text("instead", instead)
	}
	return o
}

func (r *recordReader) sessionReplaced() SessionReplaced {
	replaced := SessionReplaced{Status: r.sessionWord("status")}
	switch replaced.Status {
	case SessionReplacedStatusHeld:
		replaced.By = r.session("by")
	case SessionReplacedStatusTryAgain:
		replaced.RetryAfterMs = r.integerWithin("retry_after_ms", 1, JSONSequenceMax)
	}
	return replaced
}

func (s SessionReplaced) object() *markObject {
	o := newMarkObject().text("status", s.Status)
	if s.By != "" {
		o.text("by", s.By)
	}
	if s.RetryAfterMs != 0 {
		o.number("retry_after_ms", s.RetryAfterMs)
	}
	return o
}

func (s SessionListResult) object() *markObject {
	o := newMarkObject().text("status", s.Status)
	if s.List != nil {
		o.object("list", s.List.object())
	}
	if s.Status == SessionListStatusChanged {
		o.text("context_id", s.ContextID)
	}
	if s.Status == SessionListStatusNoList {
		o.lastWrite(s.LastWrite)
	}
	if lacks := s.Lacks.orNil(); lacks != nil {
		o.object("lacks", newMarkObject().texts("projects", lacks.Projects).boolean("others", lacks.Others))
	}
	if s.CameBy != 0 {
		o.number("came_by", s.CameBy)
	}
	if s.Status == SessionListStatusChanged && s.Gap != nil {
		o.object("gap", s.Gap.object())
	}
	if s.Status != SessionListStatusStored {
		return o
	}
	o.texts("added", s.Added).raw("refused", markList(s.Refused, func(t SessionTopicRefusal) []byte {
		return newMarkObject().text("topic", t.Topic).topicReason(t.Reason, t.Instead).bytes()
	}))
	if later := s.Later.orNil(); later != nil {
		o.object("later", newMarkObject().texts("topics", later.Topics).number("retry_after_ms", later.RetryAfterMs))
	}
	if s.Replaced != nil {
		o.object("replaced", mapObject(s.Replaced, func(o *markObject, session string, r SessionReplaced) { o.object(session, r.object()) }))
	}
	if s.Gap != nil {
		o.object("gap", s.Gap.object())
	}
	if s.PathChangeSaved != "" {
		o.text("path_change_saved", s.PathChangeSaved)
	}
	return o
}

// DecodeSessionListAnswer reads the answer to a request for a session's list.
func DecodeSessionListAnswer(raw []byte) (SessionCallAnswer[SessionListResult], error) {
	return decodeSessionAnswer("session list answer", raw, (*recordReader).listResult)
}

// EncodeSessionListAnswer is the text of a. It refuses a field that the status of the result, or of a replaced
// session, does not have.
func EncodeSessionListAnswer(a SessionCallAnswer[SessionListResult]) ([]byte, error) {
	if s := a.Result; s != nil {
		stored, changed, none := s.Status == SessionListStatusStored, s.Status == SessionListStatusChanged, s.Status == SessionListStatusNoList
		if s.List != nil && !stored && !changed || s.ContextID != "" && !changed || s.Lacks != nil && !changed && !none || s.CameBy != 0 && !none || s.LastWrite != "" && !none || s.Gap != nil && !stored && !changed ||
			!stored && (len(s.Added)+len(s.Refused) != 0 || s.Later != nil || s.Replaced != nil || s.PathChangeSaved != "") {
			return nil, fmt.Errorf("native: the result %q of a list has a field of another one", s.Status)
		}
		if s.Gap != nil {
			if err := s.Gap.check(); err != nil {
				return nil, err
			}
		}
		for _, r := range s.Replaced {
			switch {
			case r.By != "" && r.Status != SessionReplacedStatusHeld:
				return nil, fmt.Errorf("native: by beside the status %s", r.Status)
			case r.RetryAfterMs != 0 && r.Status != SessionReplacedStatusTryAgain:
				return nil, fmt.Errorf("native: retry_after_ms beside the status %s", r.Status)
			}
		}
	}
	if s := a.Result; s != nil && s.List != nil && s.List.LeftOut == 0 && s.List.LeftOutSince != 0 {
		return nil, errors.New("native: left_out_since without left_out")
	}
	return encodeSessionAnswer(a, SessionListResult.object, DecodeSessionListAnswer)
}
