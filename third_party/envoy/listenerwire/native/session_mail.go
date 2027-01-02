package native

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
)

// SessionPlace is how far a mailbox is read or handled. Both numbers are 0 before its first copy. LogSeq alone is 0
// behind a gap that names no message of the log, where no copy came before it. Seq counts the copies of the mailbox,
// and LogSeq the messages in the log LogID.
//
// After a restore of the log of all messages a mailbox still holds copies from the log before, so a place, a
// copy and the handled copy each have a LogID. The text has it only where it is not the one of the whole
// page or receipt, and a decoder gives it always.
type SessionPlace struct {
	Seq    uint64
	LogID  string
	LogSeq uint64
}

// SessionCallRefusal is why a session call has no result. RetryAfterMs is unavailable's alone, with GapsFull
// where the record has no room for another gap. MailboxID is other_mailbox's alone. A code from a later
// release is treated as bad_request.
type SessionCallRefusal struct {
	Code         string
	RetryAfterMs uint64
	MailboxID    string
	GapsFull     bool
}

// SessionCallAnswer answers RequestID with Result or Refusal. A library takes the first and drops later answers.
type SessionCallAnswer[T any] struct {
	RequestID string
	Result    *T
	Refusal   *SessionCallRefusal
}

// SessionMailRequest reads the next page of a session's mail. After has, for each mailbox, the last copy
// that this connection got, and a mailbox that it does not name is read from the session's place. Reach is
// the highest number that the session has heard of in its own mailbox, or 0. MailboxID is the mailbox in
// which they count, and is written and read only beside a number.
type SessionMailRequest struct {
	RequestID string
	MailboxID string
	After     map[string]uint64
	Reach     uint64
}

// SessionMailCopy is one copy of a session's mailbox. Before is the number of the copy before it, and a page is
// not checked for it. FirstAt is in milliseconds, and Body is the text of the message's envelope. For
// SessionMailCopyKindTooLarge, Body is an envelope of envoy that says so, and every other field is the
// message's own. A copy of the kind SessionMailCopyKindProjectRemoved says that the session may no longer see
// OriginProject, and has no digest, publisher, mentions, subject or body. HandledElsewhere is empty in a live
// copy, since only a page knows it, and another word than its constants is read as SessionHandledElsewhereMaybe.
//
// A Kind that is none of the SessionMailCopyKind constants comes from a later release. Such a copy has its
// name alone, the fields up to Kind, and a session refuses it as RefuseKindNewerFormat.
//
// Fault is why a copy that could be named could not be read, and a session refuses that copy alone, but for a
// live copy with a wrong header (DecodeSessionLiveCopy), and for one of GivenAgain, which a receipt names. It has
// its Kind where that could be read, and nothing that follows it. Before and ListSeq are 0 where they could not
// be read.
type SessionMailCopy struct {
	Session           string
	Seq               uint64
	Before            uint64
	LogID             string
	LogSeq            uint64
	ListSeq           uint64
	MessageID         string
	Kind              string
	HandledElsewhere  string
	FirstAt           uint64
	PublicationDigest string
	Publisher         string
	MentionDedupeKeys map[string]string
	OriginSubject     string
	OriginProject     string
	Body              string
	Fault             string
}

// SessionLiveCopy is a copy as fan-out sends it, in the mailbox MailboxID. One of the kind SessionLiveGap
// says that mail may be missing: it has its Seq alone, and stands in no page.
type SessionLiveCopy struct {
	MailboxID string
	SessionMailCopy
}

// SessionGivenID names a copy given again in a receipt. GivenAt is when it was given, in milliseconds.
type SessionGivenID struct {
	GivenAt uint64
	Session string
	Seq     uint64
}

// SessionGivenCopy is a copy that a page gives again, at GivenAt in milliseconds. A host shows it once for each pair
// of MessageID and GivenAt.
type SessionGivenCopy struct {
	GivenAt uint64
	SessionMailCopy
}

// SessionGapID names a gap that the host saved, in a receipt by its session and id alone.
type SessionGapID struct {
	Session string
	GapID   string
}

// SessionMailPageGap is mail a session does not get here, in a page or a list answer. GapID is its name alone,
// 32 lowercase hexadecimal digits drawn anew whenever a gap is noted or two are joined. A host tells a page's
// gap only for a new id, and a list's gap once for each list taken with it, by number and Write.
// Session is whose mail it is, which can differ from the reader. LastLost is a mailbox number, 0 where
// unknown or where went_back or went_to lost nothing. Since is in milliseconds; To is went_to's alone.
// OpenStart says the loss can begin before Since; a gap that lost nothing has none. A later kind is
// shown and confirmed like lost.
type SessionMailPageGap struct {
	GapID     string
	Kind      string
	Session   string
	MailboxID string
	LastLost  uint64
	Since     uint64
	To        string
	OpenStart bool
}

// SessionHandled is a copy that a session's host handled, by its message and its number in a log.
type SessionHandled struct {
	LogID     string
	LogSeq    uint64
	MessageID string
}

// SessionMailPage is one page. Through is how far it reaches in each mailbox, with the copies that it
// passed over, and is the After of the next request. MoreMailboxes is not 0 where more mailboxes than Through can
// name are not finished, and says how many more: then one that it does not name can still be unfinished.
// RetryAfterMs is not 0 before an unjudgeable copy, while older mail is fetched or where a gap cannot fit,
// never beside More. GapsFull says the record has no room for another gap: the library confirms its gaps
// alone regardless of the other page fields. GivenAgain numbers move no place and nobody compares their
// Before. HostHandled is the last host-handled copy in an answer without After, where there is one.
type SessionMailPage struct {
	MailboxID     string
	LogID         string
	Through       map[string]SessionPlace
	MoreMailboxes uint64
	More          bool
	RetryAfterMs  uint64
	GapsFull      bool
	Gaps          []SessionMailPageGap
	GivenAgain    []SessionGivenCopy
	HostHandled   *SessionHandled
	Copies        []SessionMailCopy
}

// SessionReceiptRequest says how far all is handled. Places has, for each mailbox, the last copy up to
// which every copy is handled. Handled is the highest copy that the host itself handled, or nil for nothing
// new. Gaps name those the host saved by Session and GapID alone; an unknown id ends nothing and is no error.
// After GapsFull the receipt has its gaps alone, empty Places and nil Handled. GivenAgain names copies shown
// again or confirmed without showing them.
type SessionReceiptRequest struct {
	RequestID  string
	MailboxID  string
	LogID      string
	Places     map[string]SessionPlace
	Handled    *SessionHandled
	Gaps       []SessionGapID
	GivenAgain []SessionGivenID
}

// SessionPlaces is the places that stand, for every mailbox that a session still reads.
type SessionPlaces struct {
	MailboxID string
	LogID     string
	Places    map[string]SessionPlace
}

// SessionRefuseReason is why a host can never take a copy. Kind is AgentInputRefused, one of the RefuseKind
// constants or a word of a later release. Case stands beside AgentInputRefused alone, and may be one of a later
// release too. Format is the number of the copy's format beside RefuseKindNewerFormat, and 0 where the copy has
// none.
type SessionRefuseReason struct {
	DeadLetterReason
	Format uint64
}

// SessionRefuseRequest says that the host can never take one copy.
type SessionRefuseRequest struct {
	RequestID string
	MailboxID string
	Session   string
	Seq       uint64
	Reason    SessionRefuseReason
}

// SessionRefuseResult is what became of a refusal. A Status of a later release is read as
// SessionRefuseStatusNotHere.
type SessionRefuseResult struct {
	Status string
}

func (r *recordReader) storeID(key string) string {
	return r.matching(key, sessionStoreIDPattern.MatchString,
		fmt.Sprintf("1 to %d letters, digits, dots, hyphens and underscores", SessionStoreIDMaxBytes))
}

const sessionWordForm = "one lowercase word of at most 64 bytes"

func (r *recordReader) sessionWord(key string) string {
	return r.matching(key, sessionWordPattern.MatchString, sessionWordForm)
}

func (r *recordReader) sessionWordOr(key string, known []string, other string) string {
	if word := r.sessionWord(key); slices.Contains(known, word) {
		return word
	}
	return other
}

func (r *recordReader) hexID(key string) string {
	return r.matching(key, isRandomID, "32 lowercase hexadecimal characters")
}

func (r *recordReader) gapsFull() bool {
	return r.has("gaps_full") && r.boolean("gaps_full")
}

func mailboxesOf[T any](r *recordReader, key string, read func(mailboxes *recordReader, session string) T) map[string]T {
	mailboxes := r.object(key, r.fields[key])
	values := make(map[string]T, len(mailboxes.fields))
	for _, session := range slices.Sorted(maps.Keys(mailboxes.fields)) {
		if !ValidNativeSessionID(session) {
			mailboxes.fail("names no session id of the native path")
		}
		values[session] = read(mailboxes, session)
	}
	return values
}

func (r *recordReader) ownLogID(logID string) string {
	if r.has("log_id") {
		return r.storeID("log_id")
	}
	return logID
}

func (o *markObject) ownLogID(own, logID string) *markObject {
	if own != logID {
		o.text("log_id", own)
	}
	return o
}

func (r *recordReader) sessionHandled(key, logID string) *SessionHandled {
	handled := r.object(key, r.fields[key])
	return &SessionHandled{
		LogID: handled.ownLogID(logID), LogSeq: handled.integerWithin("log_seq", 1, JSONSequenceMax), MessageID: handled.digest("message_id"),
	}
}

func (h SessionHandled) object(logID string) *markObject {
	return newMarkObject().ownLogID(h.LogID, logID).number("log_seq", h.LogSeq).text("message_id", h.MessageID)
}

func (r *recordReader) sessionPlaces(key, logID string) map[string]SessionPlace {
	return mailboxesOf(r, key, func(mailboxes *recordReader, session string) SessionPlace {
		place := mailboxes.object(session, mailboxes.fields[session])
		p := SessionPlace{Seq: place.integer("seq", JSONSequenceMax), LogID: place.ownLogID(logID), LogSeq: place.integer("log_seq", JSONSequenceMax)}
		if p.Seq == 0 && p.LogSeq != 0 {
			place.fail("log_seq beside a seq of 0")
		}
		return p
	})
}

func (o *markObject) object(name string, value *markObject) *markObject {
	return o.raw(name, value.bytes())
}

func mapObject[T any](values map[string]T, write func(o *markObject, name string, value T)) *markObject {
	o := newMarkObject()
	for _, name := range slices.Sorted(maps.Keys(values)) {
		write(o, name, values[name])
	}
	return o
}

func placesObject(places map[string]SessionPlace, logID string) *markObject {
	return mapObject(places, func(o *markObject, session string, p SessionPlace) {
		o.object(session, newMarkObject().number("seq", p.Seq).ownLogID(p.LogID, logID).number("log_seq", p.LogSeq))
	})
}

func sessionGaps[T any](r *recordReader, values []json.RawMessage, read func(gap *recordReader) T) []T {
	gaps := []T{}
	for i, value := range values {
		if r.failed() != nil {
			break
		}
		gaps = append(gaps, read(r.object("gap "+strconv.Itoa(i), value)))
	}
	return gaps
}

func (r *recordReader) sessionPageGap() SessionMailPageGap {
	g := SessionMailPageGap{GapID: r.hexID("gap_id"), Kind: r.sessionWord("kind"), Session: r.session("session"), MailboxID: r.storeID("mailbox_id")}
	if !g.losesNothing() && r.has("last_lost") {
		g.LastLost = r.integerWithin("last_lost", 1, JSONSequenceMax)
	}
	g.Since = r.integerWithin("since", 1, JSONSequenceMax)
	if g.Kind == SessionMailGapKindWentTo {
		g.To = r.session("to")
	}
	g.OpenStart = !g.losesNothing() && r.has("open_start") && r.boolean("open_start")
	return g
}

func (g SessionMailPageGap) losesNothing() bool {
	return g.Kind == SessionMailGapKindWentBack || g.Kind == SessionMailGapKindWentTo
}

func (g SessionMailPageGap) object() *markObject {
	o := newMarkObject().text("gap_id", g.GapID).text("kind", g.Kind).text("session", g.Session).text("mailbox_id", g.MailboxID)
	if g.LastLost != 0 {
		o.number("last_lost", g.LastLost)
	}
	o.number("since", g.Since)
	if g.To != "" {
		o.text("to", g.To)
	}
	if g.OpenStart {
		o.boolean("open_start", true)
	}
	return o
}

func (g SessionMailPageGap) check() error {
	switch {
	case g.To != "" && g.Kind != SessionMailGapKindWentTo:
		return fmt.Errorf("native: to beside a gap of the kind %s", g.Kind)
	case g.LastLost != 0 && g.losesNothing():
		return fmt.Errorf("native: last_lost beside a gap of the kind %s", g.Kind)
	case g.OpenStart && g.losesNothing():
		return fmt.Errorf("native: open_start beside a gap of the kind %s", g.Kind)
	}
	return nil
}

func decodeSessionAnswer[T any](what string, raw []byte, read func(result *recordReader) T) (SessionCallAnswer[T], error) {
	r := readRecord(what, raw, 0)
	a := SessionCallAnswer[T]{RequestID: r.requestID()}
	if r.form("an answer", "result", "refusal") == "refusal" {
		reason := r.object("refusal", r.fields["refusal"])
		a.Refusal = &SessionCallRefusal{Code: reason.sessionWord("code")}
		switch a.Refusal.Code {
		case SessionCallRefusalUnavailable:
			a.Refusal.RetryAfterMs = reason.integerWithin("retry_after_ms", 1, JSONSequenceMax)
			a.Refusal.GapsFull = reason.gapsFull()
		case SessionCallRefusalOtherMailbox:
			a.Refusal.MailboxID = reason.storeID("mailbox_id")
		}
	} else {
		result := read(r.object("result", r.fields["result"]))
		a.Result = &result
	}
	if err := r.failed(); err != nil {
		return SessionCallAnswer[T]{RequestID: a.RequestID}, err
	}
	return a, nil
}

func encodeSessionAnswer[T any](a SessionCallAnswer[T], result func(T) *markObject, decode func([]byte) (SessionCallAnswer[T], error)) ([]byte, error) {
	o := newMarkObject().text("request_id", a.RequestID)
	if a.Result != nil {
		o.object("result", result(*a.Result))
	}
	if refusal := a.Refusal; refusal != nil {
		switch {
		case !slices.Contains(sessionCallRefusals, refusal.Code):
			return nil, fmt.Errorf("native: a refusal's code %q is none of %v", refusal.Code, sessionCallRefusals)
		case refusal.RetryAfterMs != 0 && refusal.Code != SessionCallRefusalUnavailable:
			return nil, fmt.Errorf("native: retry_after_ms beside the code %s", refusal.Code)
		case refusal.MailboxID != "" && refusal.Code != SessionCallRefusalOtherMailbox:
			return nil, fmt.Errorf("native: mailbox_id beside the code %s", refusal.Code)
		case refusal.GapsFull && refusal.Code != SessionCallRefusalUnavailable:
			return nil, fmt.Errorf("native: gaps_full beside the code %s", refusal.Code)
		}
		reason := newMarkObject().text("code", refusal.Code)
		if refusal.RetryAfterMs != 0 {
			reason.number("retry_after_ms", refusal.RetryAfterMs)
		}
		if refusal.MailboxID != "" {
			reason.text("mailbox_id", refusal.MailboxID)
		}
		if refusal.GapsFull {
			reason.boolean("gaps_full", true)
		}
		o.object("refusal", reason)
	}
	return checked(o.bytes(), decode)
}

// DecodeSessionMailRequest reads a read of a session's mail. This and every other decoder of a session's
// call passes over a field that it does not know, since the other side can be a later release. Beside the
// error for a request, each gives the request's id where the body has a valid one, since the answer to a
// wrong request names it.
func DecodeSessionMailRequest(raw []byte) (SessionMailRequest, error) {
	r := readRecord("session mail request", raw, 0)
	c := SessionMailRequest{RequestID: r.requestID()}
	c.After = mailboxesOf(r, "after", func(mailboxes *recordReader, session string) uint64 {
		return mailboxes.integer(session, JSONSequenceMax)
	})
	if r.has("reach") {
		c.Reach = r.integer("reach", JSONSequenceMax)
	}
	if len(c.After) > 0 || c.Reach != 0 {
		c.MailboxID = r.storeID("mailbox_id")
	}
	if err := r.failed(); err != nil {
		return SessionMailRequest{RequestID: c.RequestID}, err
	}
	return c, nil
}

// EncodeSessionMailRequest is the text of c, which DecodeSessionMailRequest reads. This and every other
// encoder of a session's call writes one text for one value, and refuses a value that its decoder refuses.
func EncodeSessionMailRequest(c SessionMailRequest) ([]byte, error) {
	o := newMarkObject().text("request_id", c.RequestID)
	if len(c.After) > 0 || c.Reach != 0 {
		o.text("mailbox_id", c.MailboxID)
	}
	o.object("after", mapObject(c.After, func(o *markObject, session string, seq uint64) { o.number(session, seq) }))
	if c.Reach != 0 {
		o.number("reach", c.Reach)
	}
	return checked(o.bytes(), DecodeSessionMailRequest)
}

func (r *recordReader) atMost(most int, what string, items int) {
	if items > most {
		r.fail("%d %s, more than %d", items, what, most)
	}
}

func (r *recordReader) sessionCopyID(logID string) SessionMailCopy {
	return SessionMailCopy{
		Session: r.session("session"), Seq: r.integerWithin("seq", 1, JSONSequenceMax), LogID: r.ownLogID(logID),
		LogSeq: r.integerWithin("log_seq", 1, JSONSequenceMax), MessageID: r.digest("message_id"),
	}
}

func (r *recordReader) sessionCopyName(c *SessionMailCopy) {
	before := r.integer("before", JSONSequenceMax)
	list := r.integerWithin("list_seq", 1, JSONSequenceMax)
	if r.failed() == nil {
		c.Before, c.ListSeq = before, list
	}
}

func (r *recordReader) sessionCopy(logID string) SessionMailCopy {
	c := r.sessionCopyID(logID)
	own, named := r.apart(), r.apart()
	own.sessionCopyName(&c)
	if kind := named.sessionWord("kind"); named.failed() == nil {
		c.Kind = kind
	}
	return own.orFault(c, func(c *SessionMailCopy) {
		own.sessionWord("kind")
		if slices.Contains(sessionMailCopyKinds, c.Kind) {
			c.HandledElsewhere = own.sessionWordOr("handled_elsewhere", sessionHandledElsewhere, SessionHandledElsewhereMaybe)
		}
		own.sessionContent(c)
	})
}

func (r *recordReader) orFault(name SessionMailCopy, read func(c *SessionMailCopy)) SessionMailCopy {
	c := name
	read(&c)
	if err := r.failed(); err != nil {
		name.Fault = err.Error()
		return name
	}
	return c
}

func (r *recordReader) sessionContent(c *SessionMailCopy) {
	if !slices.Contains(sessionMailCopyKinds, c.Kind) {
		return
	}
	c.FirstAt = r.integerWithin("first_at", 1, JSONSequenceMax)
	if c.Kind == SessionMailCopyKindProjectRemoved {
		c.OriginProject = r.matching("origin_project", func(project string) bool {
			return project != "" && validOriginProject(project)
		}, "a project key")
		return
	}
	c.PublicationDigest = r.digest("publication_digest")
	c.Publisher = r.text("publisher", SubjectMaxBytes, true)
	mentions := r.object("mention_dedupe_keys", r.fields["mention_dedupe_keys"])
	c.MentionDedupeKeys = make(map[string]string, len(mentions.fields))
	for _, name := range slices.Sorted(maps.Keys(mentions.fields)) {
		var key string
		mentions.decode(name, &key, "a string")
		c.MentionDedupeKeys[name] = key
	}
	c.OriginSubject = r.matching("origin_subject", validOriginSubject, "a subject")
	c.OriginProject = r.matching("origin_project", validOriginProject, "a project key or empty")
	r.decode("body", &c.Body, "a string")
}

func (c SessionMailCopy) whole() error {
	switch {
	case c.Fault != "":
		return fmt.Errorf("native: a copy that could not be read: %s", c.Fault)
	case !slices.Contains(sessionMailCopyKinds, c.Kind):
		return fmt.Errorf("native: a copy of the kind %q, which this release does not know", c.Kind)
	}
	return nil
}

func (c SessionMailCopy) json(o *markObject, logID string) []byte {
	o.text("session", c.Session).number("seq", c.Seq)
	if c.ListSeq != 0 {
		o.number("before", c.Before)
	}
	o.ownLogID(c.LogID, logID).number("log_seq", c.LogSeq)
	if c.ListSeq != 0 {
		o.number("list_seq", c.ListSeq)
	}
	o.text("message_id", c.MessageID)
	if c.Kind != "" {
		o.text("kind", c.Kind)
	}
	if c.whole() != nil {
		return o.bytes()
	}
	return c.content(o.text("handled_elsewhere", c.HandledElsewhere))
}

func (c SessionMailCopy) content(o *markObject) []byte {
	o.number("first_at", c.FirstAt)
	if c.Kind == SessionMailCopyKindProjectRemoved {
		return o.text("origin_project", c.OriginProject).bytes()
	}
	return o.text("publication_digest", c.PublicationDigest).text("publisher", c.Publisher).
		object("mention_dedupe_keys", mapObject(c.MentionDedupeKeys, func(o *markObject, name, key string) { o.text(name, key) })).
		text("origin_subject", c.OriginSubject).text("origin_project", c.OriginProject).text("body", c.Body).bytes()
}

func (r *recordReader) sessionPage() SessionMailPage {
	p := SessionMailPage{LogID: r.storeID("log_id")}
	p.Through = r.sessionPlaces("through", p.LogID)
	r.atMost(SessionMaxMailboxes, "mailboxes", len(p.Through))
	if r.has("more_mailboxes") {
		p.MoreMailboxes = r.integerWithin("more_mailboxes", 1, JSONSequenceMax)
	}
	p.More = r.boolean("more")
	if r.has("retry_after_ms") {
		if p.More {
			r.fail("retry_after_ms beside more")
		}
		p.RetryAfterMs = r.integerWithin("retry_after_ms", 1, JSONSequenceMax)
	}
	p.GapsFull = r.gapsFull()
	p.MailboxID = r.storeID("mailbox_id")
	gaps := r.array("gaps")
	r.atMost(SessionMailPageMaxGaps, "gaps", len(gaps))
	p.Gaps = sessionGaps(r, gaps, (*recordReader).sessionPageGap)
	again := r.array("given_again")
	r.atMost(SessionMailPageMaxGivenAgain, "copies given again", len(again))
	for i, value := range again {
		if r.failed() != nil {
			break
		}
		given := r.object(fmt.Sprintf("copy %d given again", i), value)
		p.GivenAgain = append(p.GivenAgain, SessionGivenCopy{GivenAt: given.integerWithin("given_at", 1, JSONSequenceMax), SessionMailCopy: given.sessionCopy(p.LogID)})
	}
	if r.has("host_handled") {
		p.HostHandled = r.sessionHandled("host_handled", p.LogID)
	}
	if len(p.Through) == 0 && !p.More && !r.has("retry_after_ms") {
		r.fail("the page names no mailbox, and neither more nor a wait")
	}
	values := r.array("copies")
	r.atMost(SessionMailPageMaxCopies, "copies", len(values))
	last := map[string]uint64{}
	for i, value := range values {
		c := r.object("copy "+strconv.Itoa(i), value).sessionCopy(p.LogID)
		if c.Seq <= last[c.Session] {
			r.fail("copy %d does not follow the copy before it", i)
		}
		if c.Seq > p.Through[c.Session].Seq {
			r.fail("copy %d lies behind the end of the page", i)
		}
		if r.failed() != nil {
			break
		}
		last[c.Session] = c.Seq
		p.Copies = append(p.Copies, c)
	}
	return p
}

// DecodeSessionMailAnswer reads the answer to a session's read of its mail. Two faults only the session can
// see, since they rest on its request: More with no Through above its After, and a page that does not name
// the session's own mailbox and has neither More nor a wait. A copy that cannot be read takes nothing from
// the others: it has a Fault. The whole answer is refused for a text that is no strict JSON, as one with a lone
// surrogate, for a copy without its session, its numbers or its ids, which no refusal could name, and for one given
// again without its time, which no receipt could name.
func DecodeSessionMailAnswer(raw []byte) (SessionCallAnswer[SessionMailPage], error) {
	return decodeSessionAnswer("session mail answer", raw, (*recordReader).sessionPage)
}

// EncodeSessionMailAnswer is the text of a. A copy that has a Fault, or whose Kind is none of the
// SessionMailCopyKind constants, is written by its name and its Kind alone, so that a session refuses that one
// and gets the others. A copy without a Fault that a session could not read is an error, and so is a field of a gap
// that its kind does not have.
func EncodeSessionMailAnswer(a SessionCallAnswer[SessionMailPage]) ([]byte, error) {
	if a.Result != nil {
		for _, g := range a.Result.Gaps {
			if err := g.check(); err != nil {
				return nil, err
			}
		}
	}
	return encodeSessionAnswer(a, SessionMailPage.object, func(raw []byte) (SessionCallAnswer[SessionMailPage], error) {
		read, err := DecodeSessionMailAnswer(raw)
		if err != nil || a.Result == nil {
			return read, err
		}
		for i, given := range a.Result.GivenAgain {
			if got := read.Result.GivenAgain[i]; given.Fault == "" && got.Fault != "" {
				return read, got.whole()
			}
		}
		for i, given := range a.Result.Copies {
			if got := read.Result.Copies[i]; given.Fault == "" && got.Fault != "" {
				return read, got.whole()
			}
		}
		return read, nil
	})
}

func (p SessionMailPage) object() *markObject {
	o := newMarkObject().text("mailbox_id", p.MailboxID).text("log_id", p.LogID).
		object("through", placesObject(p.Through, p.LogID))
	if p.MoreMailboxes != 0 {
		o.number("more_mailboxes", p.MoreMailboxes)
	}
	o.boolean("more", p.More)
	if p.RetryAfterMs != 0 {
		o.number("retry_after_ms", p.RetryAfterMs)
	}
	if p.GapsFull {
		o.boolean("gaps_full", true)
	}
	o.raw("gaps", markList(p.Gaps, func(g SessionMailPageGap) []byte { return g.object().bytes() }))
	o.raw("given_again", markList(p.GivenAgain, func(c SessionGivenCopy) []byte {
		return c.json(newMarkObject().number("given_at", c.GivenAt), p.LogID)
	}))
	if h := p.HostHandled; h != nil {
		o.object("host_handled", h.object(p.LogID))
	}
	return o.raw("copies", markList(p.Copies, func(c SessionMailCopy) []byte { return c.json(newMarkObject(), p.LogID) }))
}

// DecodeSessionLiveCopy reads a live copy of the mail of session. Its headers and its body together are a copy
// of a page, no field stands in both, and other headers are passed over. A copy that its headers do not name is an
// error, and any other fault gives a copy with a Fault. After a fault of a header, ListSeq is 0 or Kind is empty: a
// session drops that copy, keeps its number as Reach and reads it from a page. With both set the body is at fault,
// and a session refuses the copy.
func DecodeSessionLiveCopy(session string, headers map[string][]string, body []byte) (SessionLiveCopy, error) {
	r := &recordReader{what: "live copy", fields: map[string]json.RawMessage{"session": appendJSONString(nil, session)}, err: new(error)}
	header := func(r *recordReader, name string) string {
		if values := headers[name]; len(values) != 1 {
			r.fail("%s stands %d times", name, len(values))
			return ""
		}
		return headers[name][0]
	}
	text := func(r *recordReader, key, name string) { r.fields[key] = appendJSONString(nil, header(r, name)) }
	number := func(r *recordReader, key, name string) {
		seq, ok := ParseSequence(header(r, name))
		if !ok {
			r.fail("%s is not a decimal number", name)
		}
		r.fields[key] = []byte(FormatSequence(seq))
	}
	number(r, "seq", HeaderNatsSequence)
	text(r, "mailbox_id", HeaderMailboxID)
	live := SessionLiveCopy{MailboxID: r.storeID("mailbox_id")}
	named := r.apart()
	text(named, "kind", HeaderKind)
	kind := named.sessionWord("kind")
	if named.failed() != nil {
		kind = ""
	}
	if kind == SessionLiveGap {
		live.Kind, live.Seq = kind, r.integerWithin("seq", 1, JSONSequenceMax)
		if err := r.failed(); err != nil {
			return SessionLiveCopy{}, err
		}
		return live, nil
	}
	text(r, "log_id", HeaderLogID)
	number(r, "log_seq", HeaderLogSeq)
	text(r, "message_id", HeaderMessageID)
	name := r.sessionCopyID("")
	if err := r.failed(); err != nil {
		return SessionLiveCopy{}, err
	}
	name.Kind = kind
	rest := r.apart()
	number(rest, "before", HeaderMailboxBefore)
	number(rest, "list_seq", HeaderListSeq)
	rest.sessionCopyName(&name)
	fault := rest.failed()
	if fault == nil {
		fault = named.failed()
	}
	live.SessionMailCopy = name
	switch {
	case fault != nil:
		live.Fault = fault.Error()
	case slices.Contains(sessionMailCopyKinds, kind):
		content := readRecord("live copy "+FormatSequence(name.Seq), body, 0)
		live.SessionMailCopy = content.orFault(name, content.sessionContent)
	}
	return live, nil
}

// EncodeSessionLiveCopy is the headers and the body of a live copy, whatever its Seq: NATS gives the number once it
// has stored the copy, and writes HeaderNatsSequence itself. A copy that a session could not read is refused, also
// one with a field that only a page has.
func EncodeSessionLiveCopy(c SessionLiveCopy) (Headers, []byte, error) {
	if err := c.whole(); err != nil {
		return nil, nil, err
	}
	if c.HandledElsewhere != "" {
		return nil, nil, errors.New("native: handled_elsewhere in a live copy")
	}
	headers := Headers{
		{HeaderMailboxID, c.MailboxID}, {HeaderMailboxBefore, FormatSequence(c.Before)}, {HeaderLogID, c.LogID}, {HeaderLogSeq, FormatSequence(c.LogSeq)},
		{HeaderListSeq, FormatSequence(c.ListSeq)}, {HeaderMessageID, c.MessageID}, {HeaderKind, c.Kind},
	}
	body := c.content(newMarkObject())
	stored := append(slices.Clone(headers), HeaderField{HeaderNatsSequence, FormatSequence(c.Before + 1)})
	read, err := DecodeSessionLiveCopy(c.Session, stored.Map(), body)
	if err == nil {
		err = read.whole()
	}
	if err != nil {
		return nil, nil, err
	}
	return headers, body, nil
}

// DecodeSessionReceiptRequest reads a receipt.
func DecodeSessionReceiptRequest(raw []byte) (SessionReceiptRequest, error) {
	r := readRecord("session receipt request", raw, 0)
	c := SessionReceiptRequest{RequestID: r.requestID(), MailboxID: r.storeID("mailbox_id"), LogID: r.storeID("log_id")}
	c.Places = r.sessionPlaces("places", c.LogID)
	if r.failed() == nil && !isJSONNull(r.fields["handled"]) {
		c.Handled = r.sessionHandled("handled", c.LogID)
	}
	c.Gaps = sessionGaps(r, r.array("gaps"), func(g *recordReader) SessionGapID {
		return SessionGapID{Session: g.session("session"), GapID: g.hexID("gap_id")}
	})
	for i, value := range r.array("given_again") {
		if r.failed() != nil {
			break
		}
		given := r.object("given_again "+strconv.Itoa(i), value)
		c.GivenAgain = append(c.GivenAgain, SessionGivenID{
			GivenAt: given.integerWithin("given_at", 1, JSONSequenceMax), Session: given.session("session"), Seq: given.integerWithin("seq", 1, JSONSequenceMax),
		})
	}
	if err := r.failed(); err != nil {
		return SessionReceiptRequest{RequestID: c.RequestID}, err
	}
	return c, nil
}

// EncodeSessionReceiptRequest is the text of c, with only Session and GapID for each gap.
func EncodeSessionReceiptRequest(c SessionReceiptRequest) ([]byte, error) {
	o := newMarkObject().text("request_id", c.RequestID).text("mailbox_id", c.MailboxID).text("log_id", c.LogID).
		object("places", placesObject(c.Places, c.LogID))
	if c.Handled == nil {
		o.raw("handled", []byte("null"))
	} else {
		o.object("handled", c.Handled.object(c.LogID))
	}
	o.raw("gaps", markList(c.Gaps, func(g SessionGapID) []byte {
		return newMarkObject().text("session", g.Session).text("gap_id", g.GapID).bytes()
	}))
	o.raw("given_again", markList(c.GivenAgain, func(id SessionGivenID) []byte {
		return newMarkObject().number("given_at", id.GivenAt).text("session", id.Session).number("seq", id.Seq).bytes()
	}))
	return checked(o.bytes(), DecodeSessionReceiptRequest)
}

// DecodeSessionReceiptAnswer reads the answer to a receipt.
func DecodeSessionReceiptAnswer(raw []byte) (SessionCallAnswer[SessionPlaces], error) {
	return decodeSessionAnswer("session receipt answer", raw, func(result *recordReader) SessionPlaces {
		p := SessionPlaces{MailboxID: result.storeID("mailbox_id"), LogID: result.storeID("log_id")}
		p.Places = result.sessionPlaces("places", p.LogID)
		return p
	})
}

// EncodeSessionReceiptAnswer is the text of a.
func EncodeSessionReceiptAnswer(a SessionCallAnswer[SessionPlaces]) ([]byte, error) {
	return encodeSessionAnswer(a, func(p SessionPlaces) *markObject {
		return newMarkObject().text("mailbox_id", p.MailboxID).text("log_id", p.LogID).object("places", placesObject(p.Places, p.LogID))
	}, DecodeSessionReceiptAnswer)
}

func (r *recordReader) sessionRefuseReason() SessionRefuseReason {
	reason := SessionRefuseReason{DeadLetterReason: DeadLetterReason{Kind: r.sessionWord("kind")}}
	switch {
	case reason.Kind == AgentInputRefused:
		reason.Case = r.sessionWord("case")
	case reason.Kind == RefuseKindNewerFormat && r.has("format"):
		reason.Format = r.integerWithin("format", 1, JSONSequenceMax)
	}
	return reason
}

// DecodeSessionRefuseRequest reads a refusal of one copy.
func DecodeSessionRefuseRequest(raw []byte) (SessionRefuseRequest, error) {
	r := readRecord("session refusal request", raw, 0)
	c := SessionRefuseRequest{
		RequestID: r.requestID(), MailboxID: r.storeID("mailbox_id"), Session: r.session("session"),
		Seq: r.integerWithin("seq", 1, JSONSequenceMax), Reason: r.object("reason", r.fields["reason"]).sessionRefuseReason(),
	}
	if err := r.failed(); err != nil {
		return SessionRefuseRequest{RequestID: c.RequestID}, err
	}
	return c, nil
}

// EncodeSessionRefuseRequest is the text of c. It refuses a field of the reason that its kind does not have.
func EncodeSessionRefuseRequest(c SessionRefuseRequest) ([]byte, error) {
	if c.Reason.Case != "" && c.Reason.Kind != AgentInputRefused || c.Reason.Format != 0 && c.Reason.Kind != RefuseKindNewerFormat {
		return nil, fmt.Errorf("native: the reason %q has a field of another one", c.Reason.Kind)
	}
	reason := newMarkObject().text("kind", c.Reason.Kind)
	if c.Reason.Case != "" {
		reason.text("case", c.Reason.Case)
	}
	if c.Reason.Format != 0 {
		reason.number("format", c.Reason.Format)
	}
	o := newMarkObject().text("request_id", c.RequestID).text("mailbox_id", c.MailboxID).text("session", c.Session).
		number("seq", c.Seq).object("reason", reason)
	return checked(o.bytes(), DecodeSessionRefuseRequest)
}

// DecodeSessionRefuseAnswer reads the answer to a refusal of one copy.
func DecodeSessionRefuseAnswer(raw []byte) (SessionCallAnswer[SessionRefuseResult], error) {
	return decodeSessionAnswer("session refusal answer", raw, func(result *recordReader) SessionRefuseResult {
		return SessionRefuseResult{Status: result.sessionWordOr("status", sessionRefuseStatuses, SessionRefuseStatusNotHere)}
	})
}

// EncodeSessionRefuseAnswer is the text of a.
func EncodeSessionRefuseAnswer(a SessionCallAnswer[SessionRefuseResult]) ([]byte, error) {
	return encodeSessionAnswer(a, func(r SessionRefuseResult) *markObject { return newMarkObject().text("status", r.Status) }, DecodeSessionRefuseAnswer)
}
