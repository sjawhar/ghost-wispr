package nativeclient

import (
	"context"
	"time"

	"github.com/sjawhar/envoy/listenerwire"
	"github.com/sjawhar/envoy/listenerwire/native"
)

// SessionMailHost is a Host that takes the session's own mail too. A session with a Config.Mail needs one. The
// package's documentation says what the host stores, and when.
//
// Give and Tell are those of Host. An item of the session's own mail has the zero Role and stands in Item.Mail.
// Handled says that the host's record of it is durable: of a message, of the notice that a message cannot be
// read, or of a gap with all that the host has to tell of it. NotNow puts it off, and so does an error. Never
// refuses a message for good, and counts as NotNow for a gap and for a message that cannot be read.
//
// Save has the host store news in one durable write: all of it or nothing. stored(nil) says that the write is
// durable. With an error nothing is stored, and the same news comes again after five seconds. One Save is out at a
// time.
//
// WholeList asks for every topic that the host's agent follows. The host first stores each of them as a change
// without an answer, in the order in which it names them, and then answers with these changes. That write stores
// nothing else, and above all not ListWasAsked. known is false where the host has no record of its topics. An
// error is no answer: the session asks again after five seconds.
//
// Each method returns at once. The host answers later, or before the call returns, from any goroutine. The
// first answer to a call counts, and a later one changes nothing. ctx ends with the session.
type SessionMailHost interface {
	Host
	Save(ctx context.Context, news SessionNews, stored func(error))
	WholeList(ctx context.Context, answer func(changes []TopicChange, known bool, err error))
}

// SessionMail is what a host gives a session of its own mail at the start, each value as the host stored it last.
//
// Changes are the changes that never had an answer, in the order in which the host stored them. List is the List of
// the last Save that had one, unchanged. It is nil under an id that has none.
//
// ListConfirmedAt is the newest SessionMailStatus.ListConfirmedAt that the host has stored. A host without one
// gives the time at which it found its record lost, or else the time at which this session first connected on this
// path. It is never zero, and it is durable before the session starts.
//
// PathChangeSaved is the newest SessionNews.PathChangeSaved. ListWasAsked is true from a stored
// SessionNews.ListWasAsked until a stored ListAskIsOver.
//
// ProjectRecord is the newest SessionNews.ProjectRecord. ProjectRecordLost says that there was one and the host has
// it no more. Both are empty where there never was one. The session takes its Config.Rights as newer than all that the
// record says, so the host asks for them at each start.
//
// IsNew says that the session's id starts for the first time: with an empty conversation, and with no list that the
// service has stored for it.
//
// Replaced are the sessions that this one replaced, and those that these had replaced, the newest first, each with its
// stored answer. The host stores the name of a session before it starts the new one, and keeps the newest 1,000. A
// Config.PreviousSession that is missing here counts as the first of them, without an answer. LeftOut is the newest
// SessionNews.LeftOut.
//
// HandledBefore gives once what Session.HandOver of the session before this one has returned, unchanged, since not each
// value is the id of a message alone. It is nil where there was none in this program. The first list waits for that
// value, or for the channel's close, however long it takes. The channel has room for one value: a session that closes
// before it has read the value leaves it there.
type SessionMail struct {
	Changes           []TopicChange
	List              *SavedList
	ListConfirmedAt   time.Time
	PathChangeSaved   string
	ListWasAsked      bool
	ProjectRecord     string
	ProjectRecordLost bool
	IsNew             bool
	Replaced          []ReplacedSession
	LeftOut           LeftOutSessions
	HandledBefore     <-chan []string
}

// TopicChange is one wish of the agent: to follow Topic, or with Ends to follow it no more. The host makes ID and
// stores the change before it hands it on, by Session.Change or as an answer to WholeList. It hands every change
// on in the order in which it has stored it, and one that it stored before a Save before it answers that Save.
//
// WasFollowed says that the topic was followed before: an earlier follow of it had an answer. The host sets it on
// a change that it makes for WholeList and on a follow of a topic that it has already. While another follow of
// that topic waits, the new one has it only if that one has it. A Save that names the topic in TakenOn takes it
// off every waiting follow of that topic, in the same write.
type TopicChange struct {
	ID          string
	Topic       string
	Ends        bool
	WasFollowed bool
}

// ListAt names a list in the service's log and the stay of the session that it belongs to. The host stores it
// whole and compares nothing in it. CameBy is 0 for a session that has never moved between the two paths. Write is
// empty where the service speaks version 58 of the calls.
type ListAt struct {
	LogID   string
	ListSeq uint64
	Write   string
	CameBy  uint64
}

// SavedList is a list of the service as the session took it in. The host stores it whole in place of the one
// before, and tells of nothing in it: what the agent has to hear stands in the other fields of SessionNews.
//
// LeavesOut names, for a topic, the kinds of message that following it does not bring. TakenOff names every topic
// that the service still reports as ended, with its reason. Untold names the topics of this list that the agent has
// not heard of.
type SavedList struct {
	At        ListAt
	Topics    []string
	LeavesOut map[string][]string
	TakenOff  map[string]string
	Untold    []string
}

// SessionNews is what the host stores in one write. A zero field is no news and changes nothing.
//
// Answered are the ids of changes that have their answer, or that a removal in TakenOff ends. The host strikes
// these, and the follows that TakenOff ends without naming them here. List takes the place of the stored one.
//
// Changes are changes that the session has made itself. The host stores each as one of its own without an answer,
// under the id that it has here, before all others that have none. Refused are the follows that the service refuses.
//
// TakenOff are topics that ended without a word of this host's agent, and TakenOn are topics that the session
// follows without a new one. The List of the same news lacks a topic of TakenOff already. The package's documentation
// says which follows the write strikes with it.
//
// FollowsGone says that nobody has a list of this session any more, so it follows nothing. The same write takes every
// topic out of the saved list, with all that stands there of it, and keeps the list's At. Without a saved list it
// writes none. Waiting changes stay.
//
// Gap is a gap that came with the answer to a list. The host tells of it for each Save that has one, also if it has
// heard of the same gap before.
//
// ListWasAsked says that the service has no list of this session, and ListAskIsOver that this is over. The host keeps
// the mark between the two, and sets or ends it on no other occasion.
//
// PathChangeSaved and ProjectRecord each take the place of the one before. The host reads nothing in them. Missing are
// the times in which mail can be missing. The host tells of each once.
//
// Replaced are answers for sessions of SessionMail.Replaced, and for Config.PreviousSession. The host stores each with
// its session, which it adds where it has none of that name. It tells its agent of ReplacedHeld, with By, and of
// ReplacedUnknown: then mail of that session can be missing since the last message that it handled, or since it first
// connected. It tells nothing of a session that never connected. LeftOut takes the place of the one before, and the
// agent hears of it.
type SessionNews struct {
	Answered        []string
	List            *SavedList
	Changes         []TopicChange
	Refused         []TopicRefusal
	TakenOff        []TopicNotice
	TakenOn         []TopicNotice
	FollowsGone     bool
	Gap             *SessionGap
	ListWasAsked    bool
	ListAskIsOver   bool
	PathChangeSaved string
	ProjectRecord   string
	Missing         []MissingMail
	Replaced        []ReplacedSession
	LeftOut         *LeftOutSessions
}

// TopicRefusal is a follow that the service refuses, with its reason and the topic to follow instead, if it names one.
type TopicRefusal struct {
	Topic   string
	Reason  string
	Instead string
}

// TopicNotice is a topic that changed without the host. Reason is the service's word, "changed_elsewhere" where the
// change shows only in a list that this session did not make, or in TakenOn "move".
type TopicNotice struct {
	Topic  string
	Reason string
}

// MissingMail is a time in which mail of Project can be missing, or of projects that nobody can name where it is
// empty. Without Since and Until it is the last 72 hours, since the record of projects was lost. Without Until alone
// the project was taken away at Since and is still gone. Since can be the service's time and Until is the program's,
// so where Until is not the later one the host shows Since alone. A project can come twice, the second time with an
// earlier Since.
type MissingMail struct {
	Project string
	Since   time.Time
	Until   time.Time
}

// SessionItem is an item of the session's own mail: exactly one of the three is set.
type SessionItem struct {
	Message    *SessionMessage
	Unreadable *UnreadableSessionMessage
	Gap        *SessionGap
}

// SessionMessage is a copy as the service names it, and what its text says. Mail.Session is the session in whose
// mailbox it lies: this one, or one that it replaced. Mail.HandledElsewhere says whether another session has handled
// it, and is empty for a copy that came live.
//
// GivenAt is zero but for a message that an operator gives again, or that a server brought late. The host shows such a
// message although it knows the id, once for each GivenAt, so its record keeps the two together. It stands in no order
// with the other mail, a NotNow for it puts off nothing else, and a Never ends it without a word to its sender.
//
// CIEvent is nil but for a CI event whose text cannot be had. The mailbox holds only a reference to such an event, and
// the session fetches the text before it gives the message. Without it the message comes all the same, and Mail and
// Envelope are then those of the reference. A host that has shown the event so knows it by its id, like any message.
type SessionMessage struct {
	Mail     native.SessionMailCopy
	Envelope listenerwire.Envelope
	GivenAt  uint64
	CIEvent  *CIEvent
}

// CIEvent is what a CI event is, and why its text cannot be had.
type CIEvent struct {
	native.CIReference
	Reason CIEventReason
}

// CIEventReason is why the text of a CI event cannot be had.
type CIEventReason string

// The reasons. CIEventUnavailable says that the store of the events did not answer in time, CIEventEnded that it has
// the text no more, or that its answer says something this library does not know, and CIEventTooLarge that the text does
// not fit into an answer.
const (
	CIEventUnavailable CIEventReason = "unavailable"
	CIEventEnded       CIEventReason = "ended"
	CIEventTooLarge    CIEventReason = "too_large"
)

// UnreadableSessionMessage is a copy that this release cannot read. NewerFormat says that a later one can, and Format is
// the number that the text names, 0 if it names none. Mail is the copy as far as it could be read: a field that is
// empty there says nothing.
type UnreadableSessionMessage struct {
	MessageID   string
	NewerFormat bool
	Format      float64
	Mail        native.SessionMailCopy
}

// SessionGap is a gap as the service names it. FollowsSlept says that the topics that the host's agent follows
// brought nothing in that time.
type SessionGap struct {
	Gap          native.SessionMailPageGap
	FollowsSlept bool
}

// SessionMailStatus is how the session's own mail stands. Both times are those of a heartbeat that went out, by the
// program's own clock, and zero before the first of its kind in this run.
//
// ListConfirmedAt is the last one whose answer names the stored list as the one that copies go by, and no gap.
// NothingMissingAt is the last such one that also showed, for a mailbox, nothing that the host does not have. The
// host stores ListConfirmedAt with each write of what it has handled.
//
// Mailboxes says for each mailbox that is read how its mail stands and how it arrives. DroppedLive is how many live
// texts were passed over because nobody could tell what they are, or because they belong to another session's
// mailbox.
type SessionMailStatus struct {
	ListConfirmedAt  time.Time
	NothingMissingAt map[string]time.Time
	Mailboxes        map[string]MailboxStatus
	DroppedLive      uint64
}

// MailboxStatus is how the mail of one mailbox stands. Number is the place up to which the session has read, Reach
// the highest number that it has heard of, and Answered the place that the service has answered last, which moved at
// AnsweredMovedAt. OldestOpenSince is when the host got the item that it has had for longest, the zero time for none.
// HandledAbove is how many handled copies lie above Answered.
//
// CameLive and CameByPage count the copies that went on from a live text and from a page, and Reads the reads that
// went out, by their reason. Where no live text arrives, all mail still comes, by reads: only these numbers show it.
// One read is for every mailbox, so Reads stands with the session's own one alone.
type MailboxStatus struct {
	Number          uint64
	Reach           uint64
	Answered        uint64
	AnsweredMovedAt time.Time
	OldestOpenSince time.Time
	HandledAbove    int
	CameLive        uint64
	CameByPage      uint64
	Reads           map[ReadReason]uint64
}

// ReadReason is why a read of the mail went out. A read with several reasons counts under the first of them here.
type ReadReason string

// The reasons of a read.
const (
	ReadFirstPage    ReadReason = "first page"
	ReadHigherNumber ReadReason = "higher number"
	ReadMore         ReadReason = "more"
	ReadGap          ReadReason = "gap"
	ReadPutOff       ReadReason = "put off"
	ReadGivenAgain   ReadReason = "given again"
	ReadAgain        ReadReason = "again"
)
