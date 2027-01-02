package native

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// Transfer is a session's record of its last move between the two paths. A record in
// TransferUnknown holds its session alone. Delete permits the listener to delete the session's old
// consumer. From then on the move goes only forward, so Delete stands at TransferStepDelete and at no
// other step, in a move to SideNative alone, and beside no request to SideLegacy.
//
// A move to SideLegacy only goes forward once it has changed the path, so it never requests SideNative.
// Before is the change before this move, as long as the move's own change has no start: without it nobody
// could tell any more where that stay began and which topics it served.
type Transfer struct {
	State      TransferState
	SessionID  string
	TransferID string
	To         Side
	OpenedAt   time.Time
	Run        string
	Log        string
	Step       TransferStep
	StepSince  time.Time
	Request    *TransferRequest
	PathLink   string
	Delete     bool
	Change     *TransferChange
	Before     *TransferChange
	Kept       bool
}

// TransferRequest is a change of path that the sign-in service has been asked for and has not
// answered: to To, in place of the path whose link is After, which is the record's PathLink. A move
// asks for the side that it leaves only after it has changed the path itself.
type TransferRequest struct {
	To    Side
	After string
}

// TransferChange is a change of path that the sign-in service recorded for the move TransferID.
//
// Continues is set in a change to SideLegacy that only takes back a move to SideNative: the session goes on
// with the stay that began with the change of that number, and Start is that stay's.
type TransferChange struct {
	TransferID string
	Place      uint64
	Link       string
	At         time.Time
	Side       Side
	Continues  uint64
	Start      *TransferStart
}

// Stay is the number of the stay on its side that the change begins or goes on with. The old side counts its
// consumer, its note and its letter to the agent by it.
func (c TransferChange) Stay() uint64 {
	if c.Continues != 0 {
		return c.Continues
	}
	return c.Place
}

// TransferStart is where the side of a change starts to serve the session, and the topics it serves. Seq is
// the last number of the log that the other side settled, so this side serves from the number after it.
// Reason is empty where that number is known. Otherwise Seq is the number before the first message that the
// log still keeps, or, with FloorUnknownUnreadable, it can be a later number before which this session has
// nothing to get.
//
// At stands in a start that an earlier record held first: the earlier of the change's time and the opening of
// that record. Lost is mail that ended or may be missing and that the session has not been told of, and Back
// what a move back to the old side leaves to tell or to do.
type TransferStart struct {
	Seq    uint64
	At     time.Time
	Source StartSource
	Log    string
	Reason FloorUnknownReason
	Topics []string
	Lost   []TransferLoss
	Back   *TransferBack
}

// TransferLoss is such mail of one set of access facts. Since is when the oldest of it was stored, and
// OpenStart says that older mail can be missing too. AccessFacts are the facts by which a reader judges
// whether the session may know of the loss. They are not decoded here, so that a fact that a build does
// not know leaves the record readable. A loss without them names no mail, and any session may know of it. A
// change to SideLegacy holds one loss at most, without access facts.
type TransferLoss struct {
	Since       time.Time
	OpenStart   bool
	AccessFacts json.RawMessage
}

type transferRequestWire struct {
	To    Side   `json:"to"`
	After string `json:"after"`
}

type transferStartWire struct {
	Start        uint64             `json:"start"`
	StartAt      string             `json:"start_at,omitempty"`
	Source       StartSource        `json:"source"`
	Log          string             `json:"log"`
	FloorUnknown bool               `json:"floor_unknown"`
	Reason       FloorUnknownReason `json:"reason,omitempty"`
	Topics       []string           `json:"topics"`
	Lost         []transferLossWire `json:"lost,omitempty"`
	Back         *transferBackWire  `json:"back,omitempty"`
}

type transferLossWire struct {
	Since       string          `json:"since"`
	OpenStart   bool            `json:"open_start,omitempty"`
	AccessFacts json.RawMessage `json:"access_facts,omitempty"`
}

type transferChangeWire struct {
	Transfer  string `json:"transfer"`
	Place     uint64 `json:"place"`
	Link      string `json:"link"`
	At        string `json:"at"`
	Side      Side   `json:"side"`
	Continues uint64 `json:"continues,omitempty"`
	*transferStartWire
}

type transferWire struct {
	V         int                  `json:"v"`
	State     TransferState        `json:"state"`
	Session   string               `json:"session"`
	Transfer  string               `json:"transfer,omitempty"`
	To        Side                 `json:"to,omitempty"`
	OpenedAt  string               `json:"opened_at,omitempty"`
	Run       string               `json:"run,omitempty"`
	Log       string               `json:"log,omitempty"`
	Step      TransferStep         `json:"step,omitempty"`
	StepSince string               `json:"step_since,omitempty"`
	Request   *transferRequestWire `json:"request,omitempty"`
	PathLink  string               `json:"path_link,omitempty"`
	Delete    bool                 `json:"delete,omitempty"`
	Change    *transferChangeWire  `json:"change,omitempty"`
	Before    *transferChangeWire  `json:"before,omitempty"`
	Kept      bool                 `json:"kept,omitempty"`
}

func TransferKey(sid string) (string, error) {
	if err := checkNativeSessionID(sid); err != nil {
		return "", err
	}
	return sid, nil
}

// ValidTransferID reports whether id is a move's id: 32 lower-case hexadecimal characters.
func ValidTransferID(id string) bool {
	return isRandomID(id)
}

// ValidLink reports whether link is the id of a session's stored path: 64 lower-case hexadecimal
// characters.
func ValidLink(link string) bool {
	return isDigestHex(link)
}

func timeIfSet(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return canonicalTime(t)
}

// Version is the version that t is written in: TransferBackVersion where it holds a part of a way back to the
// old side, and TransferVersion otherwise. Such a part is an open move to SideLegacy, a change before the own
// one, a start in a change to SideLegacy, and a start that an earlier record held first, or whose source or
// reason only a way back gives. A program that does not act on these parts can neither serve by them nor go on
// with such a move.
func (t Transfer) Version() int {
	back := t.State == TransferOpen && (t.To == SideLegacy || t.Before != nil)
	if c := t.Change; c != nil && c.Start != nil {
		s := c.Start
		back = back || c.Side == SideLegacy || !s.At.IsZero() ||
			s.Source == StartSourceNewSide || s.Source == StartSourceEnd || s.Reason == FloorUnknownNoList
	}
	if back {
		return TransferBackVersion
	}
	return TransferVersion
}

// LostSize is the bytes that lost takes in a record, which LostMaxBytes bounds: each loss's JSON text and one
// comma.
func LostSize(lost []TransferLoss) int {
	size := 0
	for _, loss := range lost {
		text, _ := encodeRecord(lossWire(loss))
		size += len(text) + 1
	}
	return size
}

func lossWire(loss TransferLoss) transferLossWire {
	return transferLossWire{canonicalTime(loss.Since), loss.OpenStart, loss.AccessFacts}
}

func changeWire(c *TransferChange) (*transferChangeWire, []string) {
	if c == nil {
		return nil, nil
	}
	wire := &transferChangeWire{Transfer: c.TransferID, Place: c.Place, Link: c.Link, At: canonicalTime(c.At), Side: c.Side, Continues: c.Continues}
	s := c.Start
	if s == nil {
		return wire, nil
	}
	topics := append([]string{}, s.Topics...)
	wire.transferStartWire = &transferStartWire{
		Start: s.Seq, StartAt: timeIfSet(s.At), Source: s.Source, Log: s.Log,
		FloorUnknown: s.Reason != "", Reason: s.Reason, Topics: topics,
	}
	for _, loss := range s.Lost {
		wire.Lost = append(wire.Lost, lossWire(loss))
	}
	back, names := backWire(s.Back)
	wire.Back = back
	return wire, slices.Concat(topics, names)
}

// EncodeTransfer is the text of t, or an error where DecodeTransfer would not read t back from it.
func EncodeTransfer(t Transfer) ([]byte, error) {
	if !slices.Contains(transferStates, t.State) {
		return nil, fmt.Errorf("native: transfer: %q is no transfer state", t.State)
	}
	wire := transferWire{
		V:         t.Version(),
		State:     t.State,
		Session:   t.SessionID,
		Transfer:  t.TransferID,
		To:        t.To,
		OpenedAt:  timeIfSet(t.OpenedAt),
		Run:       t.Run,
		Log:       t.Log,
		Step:      t.Step,
		StepSince: timeIfSet(t.StepSince),
		PathLink:  t.PathLink,
		Delete:    t.Delete,
		Kept:      t.Kept,
	}
	if t.Request != nil {
		wire.Request = &transferRequestWire{To: t.Request.To, After: t.Request.After}
	}
	var texts, more []string
	wire.Change, texts = changeWire(t.Change)
	wire.Before, more = changeWire(t.Before)
	raw, err := encodeRecord(wire, append(texts, more...)...)
	if err != nil {
		return nil, err
	}
	if _, err := DecodeTransfer(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// DecodeTransfer reads a session's record. In TransferVersion, a state this build does not know reads as
// TransferUnknown, so its reader treats the session as one whose side nobody can tell.
func DecodeTransfer(raw []byte) (Transfer, error) {
	r := readRecord("transfer", raw, TransferMaxBytes)
	version := uint64(TransferVersion)
	if v, ok := wholeNumber(r.fields["v"], JSONSequenceMax); ok && v == TransferBackVersion {
		version = v
	}
	r.version(version)
	var state TransferState
	r.decode("state", &state, "a string")
	var t Transfer
	switch state {
	case TransferOpen, TransferClosed:
		t = decodeKnownTransfer(r, state)
		if needed := t.Version(); version != uint64(needed) {
			r.fail("version %d of a record that takes version %d", version, needed)
		}
	default:
		if version != TransferVersion {
			r.fail("the state %s in version %d", state, version)
		}
		if state == TransferUnknown {
			r.keys([]string{"v", "state", "session"})
		}
		t = Transfer{State: TransferUnknown, SessionID: r.session("session")}
	}
	if err := r.failed(); err != nil {
		return Transfer{}, err
	}
	return t, nil
}

const linkForm = "a digest of 64 lowercase hexadecimal characters"

func decodeKnownTransfer(r *recordReader, state TransferState) Transfer {
	open := state == TransferOpen
	required := []string{"v", "state", "session", "transfer", "to", "opened_at", "run", "log"}
	optional := []string{"change", "kept"}
	if open {
		required = append(required, "step", "step_since", "path_link")
		optional = append(optional, "request", "delete", "before")
	}
	r.keys(required, optional...)
	t := Transfer{
		State:      state,
		Delete:     r.flag("delete"),
		Kept:       r.flag("kept"),
		SessionID:  r.session("session"),
		TransferID: r.matching("transfer", isRandomID, "a transfer id"),
		To:         oneOf(r, "to", sides),
		OpenedAt:   r.time("opened_at"),
		Run:        r.matching("run", isRandomID, "a run id"),
		Log:        r.streamIdentity("log"),
	}
	if open {
		t.Step = oneOf(r, "step", transferSteps)
	}
	if t.Step == TransferStepEnd && t.To == SideNative {
		r.fail("the step end in a move to the new side")
	}
	if t.Step == TransferStepOldSide && t.To == SideLegacy {
		r.fail("the step old_side in a move to the old side")
	}
	if r.has("change") {
		t.Change = decodeTransferChange(r.object("change", r.fields["change"]), t, false)
	}
	if t.Delete && !t.changedTo(SideNative) {
		r.fail("delete without this move's own change to native")
	}
	if t.Delete && t.To != SideNative {
		r.fail("delete in a move to the old side")
	}
	if t.Kept && t.Change != nil && t.Change.Start != nil {
		r.fail("kept beside a start place")
	}
	if open {
		decodeOpenTransfer(r, &t)
	}
	return t
}

func (t Transfer) changedTo(side Side) bool {
	return t.hasOwnChange() && t.Change.Side == side
}

func (t Transfer) hasOwnChange() bool {
	return t.Change != nil && t.Change.TransferID == t.TransferID
}

func decodeOpenTransfer(r *recordReader, t *Transfer) {
	if (t.Step == TransferStepLogins || t.Step == TransferStepRead || t.Step == TransferStepEnd) && !t.changedTo(t.To) {
		r.fail("the step %s without this move's own change to %s", t.Step, t.To)
	}
	if t.Step == TransferStepEnd && t.Change != nil && t.Change.Start != nil && (t.Change.Start.Back == nil || t.Change.Start.Back.EndOwed == nil) {
		r.fail("the step end without an end that is owed")
	}
	if r.has("before") {
		t.Before = decodeTransferChange(r.object("before", r.fields["before"]), *t, true)
		switch {
		case t.Before.TransferID == t.TransferID:
			r.fail("before is this move's own change")
		case !t.changedTo(t.To):
			r.fail("before without this move's own change to %s", t.To)
		case t.Change.Start != nil:
			r.fail("before beside a start place")
		}
	}
	t.StepSince = r.time("step_since")
	if r.has("request") {
		request := r.object("request", r.fields["request"])
		request.keys([]string{"to", "after"})
		t.Request = &TransferRequest{To: oneOf(request, "to", sides), After: request.matching("after", ValidLink, linkForm)}
	}
	t.PathLink = r.matching("path_link", ValidLink, linkForm)
	if t.Delete != (t.Step == TransferStepDelete) {
		r.fail("delete and the step delete come together")
	}
	if t.Request == nil {
		return
	}
	if t.Delete && t.Request.To == SideLegacy {
		r.fail("delete beside a request to the old side")
	}
	if t.Request.After != t.PathLink {
		r.fail("the request names another path than path_link")
	}
	if t.Request.To == SideNative && t.To == SideLegacy {
		r.fail("a request for the new side in a move to the old side")
	}
	if t.Request.To != t.To && !t.hasOwnChange() {
		r.fail("a request for the other side before this move's own change")
	}
}

var (
	transferChangeFields = []string{"transfer", "place", "link", "at", "side"}
	transferStartFields  = []string{"start", "source", "log", "floor_unknown", "topics"}
	transferStartMore    = []string{"start_at", "reason", "lost", "back"}
)

type startRule int

const (
	startRefused startRule = iota
	startOptional
	startDue
)

func startRuleOf(move Transfer, c *TransferChange) startRule {
	own, open := c.TransferID == move.TransferID, move.State == TransferOpen
	switch {
	case c.Side == SideNative && open && own && !move.Delete:
		return startRefused
	case c.Side == SideNative:
		return startDue
	case !own:
		return startOptional
	case move.To == SideNative:
		return startRefused
	case !open:
		return startOptional
	case move.Step == TransferStepEnd:
		return startDue
	}
	return startRefused
}

func decodeTransferChange(r *recordReader, move Transfer, isBefore bool) *TransferChange {
	r.required(transferChangeFields...)
	c := &TransferChange{
		TransferID: r.matching("transfer", isRandomID, "a transfer id"),
		Place:      r.integerWithin("place", 1, JSONSequenceMax),
		Link:       r.matching("link", ValidLink, linkForm),
		At:         r.time("at"),
		Side:       oneOf(r, "side", sides),
	}
	rule, continues := startRuleOf(move, c), r.has("continues")
	if continues && c.Side == SideNative {
		r.fail("continues in a change to the new side")
	}
	if continues && c.TransferID == move.TransferID && move.To == SideLegacy {
		r.fail("continues in this move's own change to the side it moves to")
	}
	if isBefore || continues {
		rule = startDue
	}
	if rule == startDue || rule == startOptional && r.has("start") {
		r.keys(slices.Concat(transferChangeFields, transferStartFields), append([]string{"continues"}, transferStartMore...)...)
		if continues {
			c.Continues = r.integerWithin("continues", 1, c.Place-1)
		}
		c.Start = decodeTransferStart(r, move, c)
		return c
	}
	for _, key := range slices.Concat(transferStartFields, transferStartMore) {
		if r.has(key) {
			r.fail("a change with no start place yet carries %s", key)
		}
	}
	r.keys(transferChangeFields)
	return c
}

func decodeTransferStart(r *recordReader, move Transfer, c *TransferChange) *TransferStart {
	s := &TransferStart{Source: oneOf(r, "source", startSources)}
	floorUnknown := r.boolean("floor_unknown")
	if floorUnknown != r.has("reason") {
		r.fail("floor_unknown and reason come together")
	}
	if floorUnknown != (s.Source == StartSourceNone) {
		r.fail("floor_unknown is %t beside the source %s", floorUnknown, s.Source)
	}
	open := move.State == TransferOpen
	if r.has("back") {
		if c.Side == SideNative {
			r.fail("back in a change to the new side")
		}
		ends := placesMayEnd
		if c.TransferID == move.TransferID && c.Continues == 0 {
			ends = placesEnd
			if open {
				ends = placesDoNotEnd
			}
		}
		s.Back = decodeTransferBack(r.object("back", r.fields["back"]), ends)
		if s.Source == StartSourceEnd && s.Back.EndOwed != nil && !open {
			r.fail("the source end beside an end that is owed, in a closed record")
		}
	}
	s.Seq = r.integer("start", JSONSequenceMax)
	if r.has("start_at") {
		s.At = r.time("start_at")
	}
	s.Log = r.streamIdentity("log")
	if floorUnknown {
		s.Reason = oneOf(r, "reason", floorUnknownReasons)
	}
	s.Topics = decodeTransferTopics(r)
	if r.has("lost") {
		s.Lost = decodeTransferLost(r, c.Side)
	}
	return s
}

func decodeTransferLost(r *recordReader, side Side) []TransferLoss {
	values := r.array("lost")
	if len(values) == 0 {
		r.fail("lost is empty, which its absence says")
	}
	size, lost := 0, make([]TransferLoss, len(values))
	for i, value := range values {
		each := r.object(fmt.Sprintf("lost[%d]", i), value)
		each.keys([]string{"since"}, "open_start", "access_facts")
		lost[i] = TransferLoss{Since: each.time("since"), OpenStart: each.flag("open_start")}
		if each.has("access_facts") {
			if lost[i].AccessFacts = each.fields["access_facts"]; lost[i].AccessFacts[0] != '{' {
				each.fail("access_facts is not an object")
			}
			if side == SideLegacy {
				each.fail("access_facts in a change to the old side")
			}
		}
		size += len(value) + 1
	}
	if side == SideLegacy && len(lost) > 1 {
		r.fail("lost names more than one loss in a change to the old side")
	}
	if size > LostMaxBytes {
		r.fail("lost of more than %d bytes", LostMaxBytes)
	}
	return lost
}

func decodeTransferTopics(r *recordReader) []string {
	values := r.array("topics")
	topics := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for i, value := range values {
		var topic string
		if isJSONNull(value) || json.Unmarshal(value, &topic) != nil || !ValidFollowedSubject(topic) {
			r.fail("topics[%d] is not a followed subject", i)
			return nil
		}
		if _, named := seen[topic]; named {
			r.fail("topics[%d] is named twice", i)
			return nil
		}
		seen[topic] = struct{}{}
		topics = append(topics, topic)
	}
	if ListedTopicsSize(topics) > ListedTopicsMaxBytes {
		r.fail("topics of more than %d bytes", ListedTopicsMaxBytes)
	}
	return topics
}

func (r *recordReader) flag(key string) bool {
	if !r.has(key) {
		return false
	}
	if !r.boolean(key) {
		r.fail("%s is false, which its absence says", key)
	}
	return true
}

func oneOf[Word ~string](r *recordReader, key string, words []Word) Word {
	var value Word
	if r.decode(key, &value, "a string") && !slices.Contains(words, value) {
		r.fail("%s %q is none of %v", key, value, words)
	}
	return value
}
