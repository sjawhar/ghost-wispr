package native

import (
	"encoding/json"
	"slices"
	"time"
)

// TransferBack is what a move back to the old side leaves to tell the agent or to do. Each part is absent
// where there is nothing of it. UnreadSince is when the first message was stored that the session had not
// finished on the new side.
type TransferBack struct {
	EndOwed     *TransferEndOwed
	UnreadSince time.Time
	Left        *TransferLeft
	WentTo      *TransferWentTo
	Places      *TransferPlaces
}

// TransferEndOwed is the end of the session's list on the new side, which the move still has to ask for. Stay is
// the number of the change that the list came by, and 0 where the session began there. It is not the number of
// the way back, which that request names too. LogID and LogSeq are the entry to end, and empty where the log
// has none.
type TransferEndOwed struct {
	Stay   uint64
	LogID  string
	LogSeq uint64
}

// TransferLeft is the mail that waits unread on the new side and does not go back with the session. Where Known
// is false nobody could count it, and only the subagents may be named. The others are the number of the
// messages, when the oldest was stored, and whose mail it is, with the number of the sessions that are not
// named and whether senders are not named. Subagents are addresses of the session's own subagents.
type TransferLeft struct {
	Known         bool
	Messages      uint64
	OldestAt      time.Time
	Sessions      []string
	MoreSessions  uint64
	Senders       []string
	MoreSenders   bool
	Subagents     []string
	MoreSubagents uint64
}

// TransferWentTo is the session to which this session's mail went while it was replaced, and since when.
type TransferWentTo struct {
	SessionID string
	Since     time.Time
}

// TransferPlaces is a comparison that the move still owes: whether the new side had copied all before the start.
// Until it is done, mail since Since may be missing. Nobody waits for it past Until, which is set when the
// record that made the start is closed.
type TransferPlaces struct {
	Since time.Time
	Until time.Time
}

// MissingSince gives the two times by which one letter about a move back to the old side differs from another:
// since when mail of the session can be missing, and since when its mail went to another session. A comparison of
// places that is still owed counts for the first. Each is zero where the start names none.
func (s *TransferStart) MissingSince() (lost, wentTo time.Time) {
	if len(s.Lost) > 0 {
		lost = s.Lost[0].Since
	}
	if s.Back == nil {
		return lost, wentTo
	}
	if places := s.Back.Places; places != nil && (lost.IsZero() || places.Since.Before(lost)) {
		lost = places.Since
	}
	if s.Back.WentTo != nil {
		wentTo = s.Back.WentTo.Since
	}
	return lost, wentTo
}

// TellsMore reports whether the start names mail that a letter with the times lost and wentTo did not tell of: a
// time that the letter did not have, or an earlier one.
func (s *TransferStart) TellsMore(lost, wentTo time.Time) bool {
	nowLost, nowWentTo := s.MissingSince()
	more := func(now, told time.Time) bool { return !now.IsZero() && (told.IsZero() || now.Before(told)) }
	return more(nowLost, lost) || more(nowWentTo, wentTo)
}

type transferBackWire struct {
	EndOwed     *transferEndOwedWire `json:"end_owed,omitempty"`
	UnreadSince string               `json:"unread_since,omitempty"`
	Left        *transferLeftWire    `json:"left,omitempty"`
	WentTo      *transferWentToWire  `json:"went_to,omitempty"`
	Places      *transferPlacesWire  `json:"places,omitempty"`
}

type transferEndOwedWire struct {
	Stay   uint64 `json:"stay"`
	LogID  string `json:"log_id,omitempty"`
	LogSeq uint64 `json:"log_seq,omitempty"`
}

type transferLeftWire struct {
	Known         bool     `json:"known"`
	Messages      *uint64  `json:"messages,omitempty"`
	OldestAt      string   `json:"oldest_at,omitempty"`
	Sessions      []string `json:"sessions,omitempty"`
	MoreSessions  uint64   `json:"more_sessions,omitempty"`
	Senders       []string `json:"senders,omitempty"`
	MoreSenders   bool     `json:"more_senders,omitempty"`
	Subagents     []string `json:"subagents,omitempty"`
	MoreSubagents uint64   `json:"more_subagents,omitempty"`
}

type transferWentToWire struct {
	Session string `json:"session"`
	Since   string `json:"since"`
}

type transferPlacesWire struct {
	Since string `json:"since"`
	Until string `json:"until,omitempty"`
}

func backWire(b *TransferBack) (*transferBackWire, []string) {
	if b == nil {
		return nil, nil
	}
	wire := &transferBackWire{UnreadSince: timeIfSet(b.UnreadSince)}
	if owed := b.EndOwed; owed != nil {
		wire.EndOwed = &transferEndOwedWire{Stay: owed.Stay, LogID: owed.LogID, LogSeq: owed.LogSeq}
	}
	if wentTo := b.WentTo; wentTo != nil {
		wire.WentTo = &transferWentToWire{Session: wentTo.SessionID, Since: canonicalTime(wentTo.Since)}
	}
	if places := b.Places; places != nil {
		wire.Places = &transferPlacesWire{Since: canonicalTime(places.Since), Until: timeIfSet(places.Until)}
	}
	left := b.Left
	if left == nil {
		return wire, nil
	}
	wire.Left = &transferLeftWire{
		Known: left.Known, OldestAt: timeIfSet(left.OldestAt),
		Sessions: left.Sessions, MoreSessions: left.MoreSessions, Senders: left.Senders, MoreSenders: left.MoreSenders,
		Subagents: left.Subagents, MoreSubagents: left.MoreSubagents,
	}
	if left.Known || left.Messages != 0 {
		wire.Left.Messages = &left.Messages
	}
	return wire, slices.Concat(left.Sessions, left.Senders, left.Subagents)
}

type placesRule int

const (
	placesMayEnd placesRule = iota
	placesEnd
	placesDoNotEnd
)

func decodeTransferBack(r *recordReader, ends placesRule) *TransferBack {
	r.keys(nil, "end_owed", "unread_since", "left", "went_to", "places")
	if len(r.fields) == 0 {
		r.fail("back is empty, which its absence says")
	}
	b := &TransferBack{}
	if r.has("end_owed") {
		b.EndOwed = decodeTransferEndOwed(r.object("end_owed", r.fields["end_owed"]))
	}
	if r.has("unread_since") {
		b.UnreadSince = r.time("unread_since")
	}
	if r.has("left") {
		b.Left = decodeTransferLeft(r.object("left", r.fields["left"]))
	}
	if r.has("went_to") {
		wentTo := r.object("went_to", r.fields["went_to"])
		wentTo.keys([]string{"session", "since"})
		b.WentTo = &TransferWentTo{SessionID: wentTo.session("session"), Since: wentTo.time("since")}
	}
	if r.has("places") {
		b.Places = decodeTransferPlaces(r.object("places", r.fields["places"]), ends)
	}
	if len(r.fields["left"]) > LeftMaxBytes {
		r.fail("left of more than %d bytes", LeftMaxBytes)
	}
	return b
}

func decodeTransferEndOwed(r *recordReader) *TransferEndOwed {
	r.keys([]string{"stay"}, "log_id", "log_seq")
	if r.has("log_id") != r.has("log_seq") {
		r.fail("log_id and log_seq come together")
	}
	owed := &TransferEndOwed{Stay: r.integer("stay", JSONSequenceMax)}
	if r.has("log_id") {
		owed.LogID, owed.LogSeq = r.storeID("log_id"), r.integerWithin("log_seq", 1, JSONSequenceMax)
	}
	return owed
}

func decodeTransferPlaces(r *recordReader, ends placesRule) *TransferPlaces {
	r.keys([]string{"since"}, "until")
	switch {
	case ends == placesEnd:
		r.required("until")
	case ends == placesDoNotEnd && r.has("until"):
		r.fail("places with until before the record is closed")
	}
	places := &TransferPlaces{Since: r.time("since")}
	if r.has("until") {
		places.Until = r.time("until")
	}
	return places
}

func decodeTransferLeft(r *recordReader) *TransferLeft {
	counts := []string{"messages", "oldest_at", "sessions", "more_sessions", "senders", "more_senders"}
	r.keys([]string{"known"}, append(counts, "subagents", "more_subagents")...)
	left := &TransferLeft{Known: r.boolean("known"), Subagents: r.leftNames("subagents"), MoreSubagents: r.more("more_subagents")}
	if !left.Known {
		for _, key := range counts {
			if r.has(key) {
				r.fail("%s beside a count that nobody has", key)
			}
		}
		return left
	}
	r.required("messages")
	left.Messages = r.integer("messages", JSONSequenceMax)
	if (left.Messages > 0) != r.has("oldest_at") {
		r.fail("messages and oldest_at do not agree")
	}
	if r.has("oldest_at") {
		left.OldestAt = r.time("oldest_at")
	}
	left.Sessions, left.MoreSessions = r.leftNames("sessions"), r.more("more_sessions")
	left.Senders, left.MoreSenders = r.leftNames("senders"), r.flag("more_senders")
	return left
}

func (r *recordReader) more(key string) uint64 {
	if !r.has(key) {
		return 0
	}
	return r.integerWithin(key, 1, JSONSequenceMax)
}

func (r *recordReader) leftNames(key string) []string {
	if !r.has(key) {
		return nil
	}
	values := r.array(key)
	switch {
	case len(values) == 0:
		r.fail("%s is empty, which its absence says", key)
	case len(values) > LeftNamesMax:
		r.fail("%s names more than %d", key, LeftNamesMax)
	}
	names := make([]string, len(values))
	for i, value := range values {
		item := &recordReader{what: r.what, err: r.err, fields: map[string]json.RawMessage{key: value}}
		names[i] = item.text(key, LeftNameMaxBytes, true)
	}
	return names
}
