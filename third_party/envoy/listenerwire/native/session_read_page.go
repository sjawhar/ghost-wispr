package native

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
)

var storedMessageKinds = []string{SessionMailCopyKindMessage, SessionMailCopyKindTooLarge}

// SessionLogPlace is a number of the log LogID.
type SessionLogPlace struct {
	LogID  string
	LogSeq uint64
}

// SessionReadRequest asks for stored messages of Topic, in stored order: those behind After, those since the time
// Since in milliseconds, or with neither those from the oldest one that still stands. A decoder gives Limit always. A
// topic is any text here: the service judges it, and answers a wrong one with SessionReadPageStatusRefused. Only messages
// that the page gives or names count toward Limit; a hidden or forged message takes no place.
//
// With One it asks for that one message, and has none of the other fields. The request is then written under its own
// RequestID, and a decoder gives One the same.
type SessionReadRequest struct {
	RequestID string
	Topic     string
	After     *SessionLogPlace
	Since     uint64
	Limit     uint64
	One       *SessionReadOneRequest
}

// SessionLogRange is the numbers of the log from From to To, both among them.
type SessionLogRange struct {
	From uint64
	To   uint64
}

// SessionReadPageResult is the answer to a request for a page. Reached is how far the service has looked, and the After
// of the next request. Only a page without More says that nothing else is there, and a page can be empty and have More.
// Expired names the numbers behind After that the log has let go. Unreadable names those up to Reached at which the log
// has no message, damaged or deleted, or one that the session may see and of which no copy can be made. LeavesOut says
// what the topic could match and a read does not bring, each a SessionTopicGap constant or a later release's word. It
// rests on the topic and the rights alone, so it never says that such a message is there.
//
// Messages are copies without all that only a mailbox knows: Session, Seq, Before, ListSeq and HandledElsewhere are
// empty. So is LogID, since their numbers count in the log of the page. A Kind other than SessionMailCopyKindMessage and
// SessionMailCopyKindTooLarge comes from a later release, and such a message has its LogSeq, its MessageID and its Kind
// alone. So has one with a Fault, and its Kind only where that could be read.
//
// With SessionReadPageStatusRefused it has Reason, one of the SessionTopicReason constants, and in Instead the topic to
// ask for in its place, where there is one. SessionReadPageStatusOtherLog means that After counts under another log than
// that of now. Neither has a field of a page.
type SessionReadPageResult struct {
	Status     string
	LogID      string
	Reached    uint64
	More       bool
	Expired    *SessionLogRange
	Unreadable []SessionLogRange
	LeavesOut  []string
	Messages   []SessionMailCopy
	Reason     string
	Instead    string
}

// DecodeSessionReadRequest reads a request of a session for stored messages, in either form.
func DecodeSessionReadRequest(raw []byte) (SessionReadRequest, error) {
	r := readRecord("session read request", raw, 0)
	c := SessionReadRequest{RequestID: r.requestID()}
	if r.form("a read", "topic", "one") == "one" {
		one, err := DecodeSessionReadOneRequest(raw)
		if err != nil {
			return c, err
		}
		c.One = &one
		return c, nil
	}
	if r.has("after") && r.has("since") {
		r.fail("since beside after")
	}
	c.Topic, c.Limit = r.anyText("topic"), SessionReadDefaultLimit
	if r.has("after") {
		after := r.object("after", r.fields["after"])
		c.After = &SessionLogPlace{LogID: after.storeID("log_id"), LogSeq: after.integer("log_seq", JSONSequenceMax)}
	}
	if r.has("since") {
		c.Since = r.integerWithin("since", 1, JSONSequenceMax)
	}
	if r.has("limit") {
		c.Limit = r.integerWithin("limit", 1, SessionReadMaxLimit)
	}
	if err := r.failed(); err != nil {
		return SessionReadRequest{RequestID: c.RequestID}, err
	}
	return c, nil
}

// EncodeSessionReadRequest is the text of c.
func EncodeSessionReadRequest(c SessionReadRequest) ([]byte, error) {
	if c.One != nil {
		if c.Topic != "" || c.After != nil || c.Since != 0 || c.Limit != 0 {
			return nil, errors.New("native: a read of one message has a field of a page")
		}
		one := *c.One
		one.RequestID = c.RequestID
		return EncodeSessionReadOneRequest(one)
	}
	o := newMarkObject().text("request_id", c.RequestID).text("topic", c.Topic)
	if c.After != nil {
		o.object("after", newMarkObject().text("log_id", c.After.LogID).number("log_seq", c.After.LogSeq))
	}
	if c.Since != 0 {
		o.number("since", c.Since)
	}
	return checked(o.number("limit", c.Limit).bytes(), DecodeSessionReadRequest)
}

func (r *recordReader) storedMessage() SessionMailCopy {
	m := SessionMailCopy{LogSeq: r.integerWithin("log_seq", 1, JSONSequenceMax), MessageID: r.digest("message_id")}
	own, named := r.apart(), r.apart()
	if kind := named.sessionWord("kind"); named.failed() == nil {
		m.Kind = kind
	}
	return own.orFault(m, func(m *SessionMailCopy) {
		own.sessionWord("kind")
		if slices.Contains(storedMessageKinds, m.Kind) {
			own.sessionContent(m)
		}
	})
}

func (c SessionMailCopy) stored() []byte {
	o := newMarkObject().number("log_seq", c.LogSeq)
	if c.Kind != "" {
		o.text("kind", c.Kind)
	}
	o.text("message_id", c.MessageID)
	if c.Fault != "" || !slices.Contains(storedMessageKinds, c.Kind) {
		return o.bytes()
	}
	return c.content(o)
}

func (c SessionMailCopy) checkStored(read SessionMailCopy) error {
	switch {
	case c.Session != "" || c.Seq != 0 || c.Before != 0 || c.ListSeq != 0 || c.LogID != "" || c.HandledElsewhere != "":
		return errors.New("native: a stored message has a field of a mailbox")
	case c.Fault == "" && read.Fault != "":
		return read.whole()
	}
	return nil
}

func (r *recordReader) logRange(reached, least uint64) SessionLogRange {
	from := r.integerWithin("from", least, reached)
	return SessionLogRange{From: from, To: r.integerWithin("to", from, reached)}
}

func (g SessionLogRange) object() *markObject {
	return newMarkObject().number("from", g.From).number("to", g.To)
}

func (r *recordReader) readPageResult() SessionReadPageResult {
	p := SessionReadPageResult{Status: r.word("status", sessionReadPageStatuses)}
	switch {
	case r.failed() != nil || p.Status == SessionReadPageStatusOtherLog:
		return p
	case p.Status == SessionReadPageStatusRefused:
		p.Reason, p.Instead = r.topicReason()
		return p
	}
	p.LogID, p.Reached, p.More = r.storeID("log_id"), r.integer("reached", JSONSequenceMax), r.boolean("more")
	if r.has("expired") {
		expired := r.object("expired", r.fields["expired"]).logRange(p.Reached, 1)
		p.Expired = &expired
	}
	if r.has("unreadable") {
		least := uint64(1)
		for i, value := range r.array("unreadable") {
			gone := r.object("unreadable "+strconv.Itoa(i), value).logRange(p.Reached, least)
			p.Unreadable, least = append(p.Unreadable, gone), gone.To+1
		}
	}
	if r.has("leaves_out") {
		p.LeavesOut = r.words("leaves_out")
	}
	messages := r.array("messages")
	r.atMost(SessionReadMaxLimit, "messages", len(messages))
	last := uint64(0)
	for i, value := range messages {
		m := r.object("message "+strconv.Itoa(i), value).storedMessage()
		switch {
		case r.failed() != nil:
			return p
		case m.LogSeq <= last:
			r.fail("message %d does not follow the message before it", i)
		case m.LogSeq > p.Reached:
			r.fail("message %d lies behind the end of the page", i)
		}
		p.Messages, last = append(p.Messages, m), m.LogSeq
	}
	return p
}

func (p SessionReadPageResult) object() *markObject {
	o := newMarkObject().text("status", p.Status)
	switch p.Status {
	case SessionReadPageStatusOtherLog:
		return o
	case SessionReadPageStatusRefused:
		return o.topicReason(p.Reason, p.Instead)
	}
	o.text("log_id", p.LogID).number("reached", p.Reached).boolean("more", p.More)
	if p.Expired != nil {
		o.object("expired", p.Expired.object())
	}
	if len(p.Unreadable) > 0 {
		o.raw("unreadable", markList(p.Unreadable, func(g SessionLogRange) []byte { return g.object().bytes() }))
	}
	if len(p.LeavesOut) > 0 {
		o.texts("leaves_out", p.LeavesOut)
	}
	return o.raw("messages", markList(p.Messages, SessionMailCopy.stored))
}

// DecodeSessionReadPageAnswer reads the answer to a request for a page. One fault only the session can see, since it
// rests on its request: More with a Reached that is not above its After. A message that cannot be read takes nothing
// from the others: it has a Fault. The whole answer is refused for a message without its LogSeq or its MessageID, and
// for a Status of a later release.
func DecodeSessionReadPageAnswer(raw []byte) (SessionCallAnswer[SessionReadPageResult], error) {
	return decodeSessionAnswer("session read answer", raw, (*recordReader).readPageResult)
}

// EncodeSessionReadPageAnswer is the text of a. A message that has a Fault, or whose Kind this release does not know, is
// written by its LogSeq, its Kind and its MessageID alone.
func EncodeSessionReadPageAnswer(a SessionCallAnswer[SessionReadPageResult]) ([]byte, error) {
	if p := a.Result; p != nil {
		page := p.LogID != "" || p.Reached != 0 || p.More || p.Expired != nil || len(p.Unreadable)+len(p.LeavesOut)+len(p.Messages) != 0
		if page && p.Status != SessionReadPageStatusPage || p.Reason+p.Instead != "" && p.Status != SessionReadPageStatusRefused {
			return nil, fmt.Errorf("native: the result %q of a read has a field of another one", p.Status)
		}
	}
	return encodeSessionAnswer(a, SessionReadPageResult.object, func(raw []byte) (SessionCallAnswer[SessionReadPageResult], error) {
		read, err := DecodeSessionReadPageAnswer(raw)
		if err != nil || a.Result == nil {
			return read, err
		}
		for i, given := range a.Result.Messages {
			if err := given.checkStored(read.Result.Messages[i]); err != nil {
				return read, err
			}
		}
		return read, nil
	})
}

// SessionReadPageSize is the length of the answer to requestID that holds p.
func SessionReadPageSize(requestID string, p SessionReadPageResult) (int, error) {
	raw, err := EncodeSessionReadPageAnswer(SessionCallAnswer[SessionReadPageResult]{RequestID: requestID, Result: &p})
	return len(raw), err
}
