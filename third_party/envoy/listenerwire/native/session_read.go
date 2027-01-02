package native

import (
	"fmt"
	"slices"
)

// CIReference is what the reference of a CI event says of it. A mailbox holds only that reference: an envelope of
// Envoy's own on the event's subject. Repository has its owner, and is the repository's name when the event came, also on
// a subject that has a former one. Kind is GitHub's name of the event, also one of a later release. Action is GitHub's action,
// or the state of a status. Context is the name of a check, which only a status has. ObjectID is GitHub's id of the
// check run, suite, job or run, and the number of a pull_request. Context, ObjectID and Attempt are empty where the
// reference has none.
type CIReference struct {
	Repository string
	HeadSHA    string
	Kind       string
	Action     string
	Context    string
	ObjectID   uint64
	Attempt    uint64
}

// SessionCopyPlace is the place of a copy in a mailbox.
type SessionCopyPlace struct {
	MailboxID string
	Session   string
	Seq       uint64
}

// SessionReadOneRequest asks for the message LogSeq of the log LogID, for a CI event whose reference lies in a mailbox.
// Copy is the copy that names it: with it a session gets the event also after it has ended its follow, and without it
// only what it follows now.
type SessionReadOneRequest struct {
	RequestID string
	LogID     string
	LogSeq    uint64
	Copy      *SessionCopyPlace
}

// SessionReadOneResult is what became of a read of one message. Status is a SessionReadOneStatus constant or a later
// release's word, which a session counts as SessionReadOneStatusEnded. Message is SessionReadOneStatusMessage's alone, and
// of the kind SessionMailCopyKindMessage. It lies in no mailbox, so its Session, Seq, Before, LogID, ListSeq,
// HandledElsewhere and Fault are neither read nor written.
type SessionReadOneResult struct {
	Status  string
	Message *SessionMailCopy
}

// DecodeCIReference reads the message body on subject as the reference of a CI event. It gives false for a message that
// is none, as the event itself or a body that is no envelope, and an error for a reference that cannot be read. It does
// not check where the reference says that the event lies, since only the service reads that.
func DecodeCIReference(subject, body string) (CIReference, bool, error) {
	parts := ciReferenceSubjectPattern.FindStringSubmatch(subject)
	if parts == nil {
		return CIReference{}, false, nil
	}
	fields, err := ReadEnvelope([]byte(body))
	if err != nil {
		return CIReference{}, false, nil
	}
	outer := &recordReader{what: "CI reference", fields: fields, err: new(error)}
	if !outer.holds("source", "envoy") {
		return CIReference{}, false, nil
	}
	if !outer.holds("topic", subject) {
		outer.fail("topic is not its subject")
	}
	var payload string
	if outer.decode("payload", &payload, "a string") {
		if err := checkJSONText(fields["payload"]); err != nil {
			outer.fail("%v", err)
		}
	}
	if err := outer.failed(); err != nil {
		return CIReference{}, false, err
	}
	r := readRecord("CI reference", []byte(payload), 0)
	c := CIReference{
		Repository: r.object("repository", r.fields["repository"]).matching("full_name", ciReferenceRepositoryPattern.MatchString, "an owner and a name"),
		HeadSHA:    r.matching("head_sha", commitIDPattern.MatchString, "a whole commit id"),
		Kind:       r.sessionWord("kind"),
		Action:     parts[1],
	}
	if r.has("context") {
		c.Context = r.matching("context", func(name string) bool { return name != "" }, "the name of a check")
	}
	if r.has("object_id") {
		c.ObjectID = r.integerWithin("object_id", 1, JSONSequenceMax)
	}
	if r.has("attempt") {
		c.Attempt = r.integerWithin("attempt", 1, JSONSequenceMax)
	}
	if err := r.failed(); err != nil {
		return CIReference{}, false, err
	}
	return c, true, nil
}

// DecodeSessionReadOneRequest reads a read of one message.
func DecodeSessionReadOneRequest(raw []byte) (SessionReadOneRequest, error) {
	r := readRecord("session read request", raw, 0)
	c := SessionReadOneRequest{RequestID: r.requestID()}
	one := r.object("one", r.fields["one"])
	c.LogID, c.LogSeq = one.storeID("log_id"), one.integerWithin("log_seq", 1, JSONSequenceMax)
	if one.has("mailbox_id") || one.has("session") || one.has("seq") {
		c.Copy = &SessionCopyPlace{MailboxID: one.storeID("mailbox_id"), Session: one.session("session"), Seq: one.integerWithin("seq", 1, JSONSequenceMax)}
	}
	if err := r.failed(); err != nil {
		return SessionReadOneRequest{RequestID: c.RequestID}, err
	}
	return c, nil
}

// EncodeSessionReadOneRequest is the text of c.
func EncodeSessionReadOneRequest(c SessionReadOneRequest) ([]byte, error) {
	one := newMarkObject().text("log_id", c.LogID).number("log_seq", c.LogSeq)
	if at := c.Copy; at != nil {
		one.text("mailbox_id", at.MailboxID).text("session", at.Session).number("seq", at.Seq)
	}
	return checked(newMarkObject().text("request_id", c.RequestID).object("one", one).bytes(), DecodeSessionReadOneRequest)
}

// DecodeSessionReadOneAnswer reads the answer to a read of one message. Where only the request's id can be read, it gives
// that RequestID alone beside the error. A session counts that answer as SessionReadOneStatusEnded.
func DecodeSessionReadOneAnswer(raw []byte) (SessionCallAnswer[SessionReadOneResult], error) {
	return decodeSessionAnswer("session read answer", raw, func(result *recordReader) SessionReadOneResult {
		read := SessionReadOneResult{Status: result.sessionWord("status")}
		if read.Status == SessionReadOneStatusMessage {
			m := result.object("message", result.fields["message"])
			read.Message = &SessionMailCopy{
				LogSeq:    m.integerWithin("log_seq", 1, JSONSequenceMax),
				Kind:      m.word("kind", []string{SessionMailCopyKindMessage}),
				MessageID: m.digest("message_id"),
			}
			m.sessionContent(read.Message)
		}
		return read
	})
}

// EncodeSessionReadOneAnswer is the text of a. It refuses a Message beside another status, and a Status that this
// release does not know.
func EncodeSessionReadOneAnswer(a SessionCallAnswer[SessionReadOneResult]) ([]byte, error) {
	if s := a.Result; s != nil {
		switch {
		case !slices.Contains(sessionReadOneStatuses, s.Status):
			return nil, fmt.Errorf("native: a status %q is none of %v", s.Status, sessionReadOneStatuses)
		case s.Message != nil && s.Status != SessionReadOneStatusMessage:
			return nil, fmt.Errorf("native: message beside the status %s", s.Status)
		}
	}
	return encodeSessionAnswer(a, func(s SessionReadOneResult) *markObject {
		o := newMarkObject().text("status", s.Status)
		if m := s.Message; m != nil {
			o.raw("message", m.content(newMarkObject().number("log_seq", m.LogSeq).text("kind", m.Kind).text("message_id", m.MessageID)))
		}
		return o
	}, DecodeSessionReadOneAnswer)
}
