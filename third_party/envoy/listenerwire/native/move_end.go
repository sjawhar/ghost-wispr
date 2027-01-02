package native

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// CatchupMoveEndPrefix stands before the session's id in the subject on which the tool that moves sessions between the
// two paths asks the catch-up service to end a session's list. The body never names the session.
const CatchupMoveEndPrefix = CatchupPrefix + "move_end.tool."

// What an end by a move can come to. MoveEndStatusEnded also answers a repeat, and a session of which the log has no
// entry. MoveEndStatusCounted is its word for a request with CountOnly.
const (
	MoveEndStatusEnded     = "ended"
	MoveEndStatusCounted   = "counted"
	MoveEndStatusChanged   = "changed"
	MoveEndStatusLaterStay = "later_stay"
)

// MoveEndMaxNames is how many sessions and how many senders a MoveEndLeft names.
const MoveEndMaxNames = 20

const moveEndNameMaxBytes = 256

var moveEndStatuses = []string{MoveEndStatusEnded, MoveEndStatusCounted, MoveEndStatusChanged, MoveEndStatusLaterStay}

// LogPlace is a number of the log under the log's identity. For an entry it is the entry's own number, never that of
// the list's first writing.
type LogPlace struct {
	LogID  string
	LogSeq uint64
}

// MoveEndRequest asks for the end of one session's list by a move back to the old path.
//
// Entry is the last entry that the tool has read, or nil where it has found none. Move is the number of the change, and
// is 0 only beside CountOnly, since the tool asks for the count before the change has a number. OldSideFrom is the place
// at which the old side begins, or nil where that is the end's own place. With CountOnly the service writes no end.
type MoveEndRequest struct {
	RequestID   string
	Entry       *LogPlace
	Move        uint64
	OldSideFrom *LogPlace
	CountOnly   bool
}

// MoveEndResult is what became of the end. End stands beside MoveEndStatusEnded, and is nil where the log has no entry of
// the session. Newer stands beside MoveEndStatusChanged alone, and is the entry that stands there. Left stands beside
// MoveEndStatusEnded and MoveEndStatusCounted. WentTo is nil unless another session got this one's mail, and also where
// it cannot be read now which one did: then Left is not Known. Lost stands beside MoveEndStatusEnded alone, and is nil
// unless the agent may not have heard yet that mail is lost. A loss that the session's record still names as move_lost is
// not in Lost, since the old path tells it.
type MoveEndResult struct {
	Status string
	End    *LogPlace
	Newer  *LogPlace
	Left   *MoveEndLeft
	WentTo *MoveEndWentTo
	Lost   *MoveEndLost
}

// MoveEndLeft is what waits unread and does not go back with the session. While Known is false nothing else is set, and
// the same request again brings the count. OldestAt is in milliseconds since 1970, and 0 where Messages is. Sessions are
// the newest replaced sessions whose mail it is, and Senders some of those who sent it.
type MoveEndLeft struct {
	Known        bool
	Messages     uint64
	OldestAt     uint64
	Sessions     []string
	MoreSessions uint64
	Senders      []string
	MoreSenders  bool
}

// MoveEndWentTo is the session that got the mail, and since when, in milliseconds since 1970.
type MoveEndWentTo struct {
	Session string
	Since   uint64
}

// MoveEndLost says that mail may be missing since Since, in milliseconds since 1970, and with OpenStart since before it.
type MoveEndLost struct {
	Since     uint64
	OpenStart bool
}

// CatchupMoveEndSubject is the subject on which the tool asks for the end of session's list.
func CatchupMoveEndSubject(session string) (string, error) {
	if err := checkNativeSessionID(session); err != nil {
		return "", err
	}
	return CatchupMoveEndPrefix + session, nil
}

// MoveEndNames reports whether a MoveEndLeft can name name. One that it cannot name counts among the others.
func MoveEndNames(name string) bool {
	return name != "" && len(name) <= moveEndNameMaxBytes && !strings.ContainsFunc(name, unicode.IsControl)
}

// DecodeMoveEndRequest reads a request of the tool, and keeps its id beside an error as DecodeSessionMailRequest does.
func DecodeMoveEndRequest(raw []byte) (MoveEndRequest, error) {
	r := readRecord("move end request", raw, 0)
	c := MoveEndRequest{RequestID: r.requestID(), Entry: r.logPlace("entry"), OldSideFrom: r.logPlace("old_side_from")}
	if r.has("count_only") {
		if c.CountOnly = r.boolean("count_only"); !c.CountOnly {
			r.fail("count_only is not true")
		}
	}
	if r.has("move") || !c.CountOnly {
		c.Move = r.integerWithin("move", 1, JSONSequenceMax)
	}
	if err := r.failed(); err != nil {
		return MoveEndRequest{RequestID: c.RequestID}, err
	}
	return c, nil
}

// EncodeMoveEndRequest is the text of c.
func EncodeMoveEndRequest(c MoveEndRequest) ([]byte, error) {
	o := newMarkObject().text("request_id", c.RequestID).logPlace("entry", c.Entry)
	if c.Move != 0 {
		o.number("move", c.Move)
	}
	o.logPlace("old_side_from", c.OldSideFrom)
	if c.CountOnly {
		o.boolean("count_only", true)
	}
	return checked(o.bytes(), DecodeMoveEndRequest)
}

// DecodeMoveEndAnswer reads the answer to a request of the tool. A status of a later release is an error.
func DecodeMoveEndAnswer(raw []byte) (SessionCallAnswer[MoveEndResult], error) {
	return decodeSessionAnswer("move end answer", raw, (*recordReader).moveEndResult)
}

// EncodeMoveEndAnswer is the text of a.
func EncodeMoveEndAnswer(a SessionCallAnswer[MoveEndResult]) ([]byte, error) {
	if a.Result != nil {
		if err := a.Result.check(); err != nil {
			return nil, err
		}
	}
	return encodeSessionAnswer(a, MoveEndResult.object, DecodeMoveEndAnswer)
}

func (r MoveEndResult) check() error {
	counts := r.Status == MoveEndStatusEnded || r.Status == MoveEndStatusCounted
	switch {
	case counts != (r.Left != nil), (r.Status == MoveEndStatusChanged) != (r.Newer != nil), r.WentTo != nil && !counts,
		(r.End != nil || r.Lost != nil) && r.Status != MoveEndStatusEnded:
		return fmt.Errorf("native: the end by a move %q has a field of another one, or lacks its own", r.Status)
	}
	return nil
}

func (r *recordReader) moveEndResult() MoveEndResult {
	out := MoveEndResult{Status: r.matching("status", func(status string) bool { return slices.Contains(moveEndStatuses, status) }, "a word of this release")}
	switch out.Status {
	case MoveEndStatusChanged:
		r.required("newer")
		out.Newer = r.logPlace("newer")
		return out
	case MoveEndStatusLaterStay:
		return out
	case MoveEndStatusEnded:
		out.End = r.logPlace("end")
		if r.has("lost") {
			lost := r.object("lost", r.fields["lost"])
			out.Lost = &MoveEndLost{Since: lost.integerWithin("since", 1, JSONSequenceMax), OpenStart: lost.has("open_start") && lost.boolean("open_start")}
		}
	}
	out.Left = r.object("left", r.fields["left"]).moveEndLeft()
	if r.has("went_to") {
		went := r.object("went_to", r.fields["went_to"])
		out.WentTo = &MoveEndWentTo{Session: went.session("session"), Since: went.integerWithin("since", 1, JSONSequenceMax)}
	}
	return out
}

func (r MoveEndResult) object() *markObject {
	o := newMarkObject().text("status", r.Status).logPlace("end", r.End).logPlace("newer", r.Newer)
	if r.Left != nil {
		o.object("left", r.Left.object())
	}
	if r.WentTo != nil {
		o.object("went_to", newMarkObject().text("session", r.WentTo.Session).number("since", r.WentTo.Since))
	}
	if r.Lost != nil {
		lost := newMarkObject().number("since", r.Lost.Since)
		if r.Lost.OpenStart {
			lost.boolean("open_start", true)
		}
		o.object("lost", lost)
	}
	return o
}

func (r *recordReader) moveEndLeft() *MoveEndLeft {
	left := &MoveEndLeft{Known: r.boolean("known")}
	if !left.Known {
		return left
	}
	left.Messages, left.MoreSessions = r.integer("messages", JSONSequenceMax), r.integer("more_sessions", JSONSequenceMax)
	if left.Messages != 0 {
		left.OldestAt = r.integerWithin("oldest_at", 1, JSONSequenceMax)
	}
	left.Sessions, left.Senders = r.moveEndNames("sessions"), r.moveEndNames("senders")
	left.MoreSenders = r.has("more_senders") && r.boolean("more_senders")
	return left
}

func (l MoveEndLeft) object() *markObject {
	o := newMarkObject().boolean("known", l.Known)
	if !l.Known {
		return o
	}
	o.number("messages", l.Messages)
	if l.Messages != 0 {
		o.number("oldest_at", l.OldestAt)
	}
	quoted := func(name string) []byte { return appendJSONString(nil, name) }
	o.raw("sessions", markList(l.Sessions, quoted)).number("more_sessions", l.MoreSessions).raw("senders", markList(l.Senders, quoted))
	if l.MoreSenders {
		o.boolean("more_senders", true)
	}
	return o
}

func (r *recordReader) moveEndNames(key string) []string {
	names := []string{}
	for i, raw := range r.array(key) {
		var name string
		if isJSONNull(raw) || json.Unmarshal(raw, &name) != nil || !MoveEndNames(name) || i >= MoveEndMaxNames {
			r.fail("%s is not a list of at most %d names of 1 to %d bytes", key, MoveEndMaxNames, moveEndNameMaxBytes)
			return names
		}
		names = append(names, name)
	}
	return names
}

func (r *recordReader) logPlace(key string) *LogPlace {
	if !r.has(key) {
		return nil
	}
	place := r.object(key, r.fields[key])
	return &LogPlace{LogID: place.storeID("log_id"), LogSeq: place.integerWithin("log_seq", 1, JSONSequenceMax)}
}

func (o *markObject) logPlace(name string, place *LogPlace) *markObject {
	if place == nil {
		return o
	}
	return o.object(name, newMarkObject().text("log_id", place.LogID).number("log_seq", place.LogSeq))
}
