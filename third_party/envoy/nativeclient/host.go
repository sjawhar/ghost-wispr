package nativeclient

import (
	"context"
	"time"

	"github.com/sjawhar/envoy/listenerwire"
	"github.com/sjawhar/envoy/listenerwire/native"
)

// Role names a role in its project: {"ACME", "reviewer"}, never "ACME.reviewer".
type Role struct {
	Project string
	Name    string
}

func (r Role) String() string { return r.Project + "." + r.Name }

// Host is the program that a Session gives its mail to. The package's documentation says what a host has to
// do. The session calls both methods for one role from one goroutine, one after the other, so their order is
// the order of what they say.
//
// Give hands the host one item and returns at once. The host answers later, or before it returns, by answer,
// from any goroutine. The first answer to each call counts, and a later one changes nothing. What answer
// returns is the number of "not now"s that Item.PutOffs counts, this one among them where it counts: from then
// on the host answers NotNow to each item whose PutOffs is lower. An error counts as a "not now". ctx ends with
// the session, and not when the role is lost or given up.
//
// A role's message can ask for a delivery mode that the host does not take, and comes without a mark. The host does
// with it what Item.RecordOnly says.
//
// Tell tells the host what became of a role or of the session, and returns at once. It does not wait for the
// answers to items that the host has. Words about the session itself come from one more
// goroutine, so one that does not return delays no role and no heartbeat.
//
// A call that does not return for Times.Still is logged, one of Config.Presence too, and for a role that is held
// Session.Status names the host as the reason. End and Close wait for it.
type Host interface {
	Give(ctx context.Context, item Item, answer func(Answer) (putOffs uint64)) error
	Tell(Word)
}

// Item is a copy of a message, a message that cannot be read, a gap in the role's mail, or an item of the session's
// own mail: exactly one of Copy, Unreadable, Gap and Mail is set.
//
// Gap is when mail of the role last expired unread or can have been lost. A gap comes again until the host has
// answered Handled, also under a later hold of the role and after a restart: any other answer puts it off.
//
// Unreadable comes again in the same way. The session refuses that message once the host has answered Handled, and
// not before, since after the refusal nothing brings the word again. What is behind it waits for it like behind any
// item that the host puts off.
//
// Mail is an item of the session's own mail, which only a SessionMailHost gets. Role, Copy and Gap are zero then.
//
// RecordOnly says that the host's record alone answers this message, and that the agent gets nothing: it asks for a
// delivery mode that the host does not take, but an earlier program of the session may have handled it. The host
// answers Handled where its record has the message, and Never where it does not. It is set for no other item.
//
// PutOffs is how many "not now"s of the role, or of the session's own mail, the session had taken in when it
// started this call. Those of messages with a SessionMessage.GivenAt do not count. A new Session counts from 0, so
// the host then forgets the number that the one before gave it.
type Item struct {
	Role       Role
	Copy       *Copy
	Unreadable *UnreadableMessage
	Gap        time.Time
	Mail       *SessionItem
	RecordOnly bool
	PutOffs    uint64
}

func (i Item) isGap() bool { return !i.Gap.IsZero() }

// UnreadableMessage is a message that could not be read. MessageID names it, and a repeat has the same one.
type UnreadableMessage struct {
	MessageID string
}

// Copy is one stored message of a role.
//
// ID names the message, and a repeat has the same one. Repeat says that an earlier holder of the role may have
// handled it. Digest is its publication digest. Body is the stored text, byte for byte, and Envelope is what it
// says.
type Copy struct {
	ID            string
	StoredAt      time.Time
	Repeat        bool
	Digest        string
	OriginSubject string
	OriginProject string
	Body          string
	Envelope      listenerwire.Envelope
}

// Answer is a host's answer to an item. The zero Answer is NotNow.
type Answer struct {
	handled bool
	reason  native.DeadLetterReason
}

// NotNow puts the item off: it comes again, before every later one.
var NotNow Answer

// Handled says that the host's own record of the item is durable, now or since an earlier time.
var Handled = Answer{handled: true}

// Never refuses the item for good. Its sender hears that the message was refused, and not why.
var Never = Answer{reason: native.DeadLetterReason{Kind: hostRefused}}

// NeverRun refuses for good an instruction that the host may not run. Its sender hears the refusal's Case, which
// is one of native's AgentInputRefusal constants.
func NeverRun(refusal native.AgentInputRefusal) Answer {
	return Answer{reason: native.DeadLetterReason{Kind: native.AgentInputRefused, Case: refusal.Case}}
}

// WordKind is what a Word says.
type WordKind string

const (
	// WordHeld says that the session holds the role.
	WordHeld WordKind = "held"
	// WordPending says that the role is not free yet: another process of the session still counts as its holder, or
	// another session has handed it back, which Word.Holder then names. The session claims the role again by
	// itself.
	WordPending WordKind = "pending"
	// WordLost says that the session does not hold the role, and claims it again only where the host asks,
	// or has asked and has no answer yet.
	// Word.Holder says who holds it, where the session may know it. The word comes again where it names another
	// holder, and where it answers a new Claim.
	WordLost WordKind = "lost"
	// WordNotAllowed says that the session's rights do not reach the role's project, or that it may not
	// claim roles.
	WordNotAllowed WordKind = "not_allowed"
	// WordNewerFormat says that a message of the role waits for a newer release of this library.
	WordNewerFormat WordKind = "newer_format"
	// WordStill says that nothing of the role, or the session's heartbeat, has had an answer since
	// Word.Since, two minutes ago or longer.
	WordStill WordKind = "still"
	// WordMoves ends a WordStill. WordLost, WordNotAllowed and the host's own Release or HandBack end it as well:
	// WordMoves then comes in the same moment or not at all.
	WordMoves WordKind = "moves"
	// WordNoRights says that the session was given no rights, so no role of it gets mail until SetRights
	// gives it some.
	WordNoRights WordKind = "no_rights"
	// WordHeartbeatRefused says that the session is not present, since the read service refuses its
	// heartbeat. Word.Reason is the service's code.
	WordHeartbeatRefused WordKind = "heartbeat_refused"
	// WordLastHandled names in Word.MessageID the last message of the session's own mail that any host has
	// handled, as the service has it. It comes once at most, before the first message. Where a message comes
	// first, the service knows of none. A host whose record lacks that message has gone back to an older state.
	WordLastHandled WordKind = "last_handled"
	// WordMailStill says that the session's own mail has stood still since Word.Since, two minutes ago or longer:
	// a call has no answer or is told to wait, or the host puts an item off again and again.
	WordMailStill WordKind = "mail_still"
	// WordMailMoves ends a WordMailStill.
	WordMailMoves WordKind = "mail_moves"
	// WordTopicsWait says that the changes of Word.Topics have had no answer since Word.Since, two minutes ago or
	// longer.
	WordTopicsWait WordKind = "topics_wait"
	// WordTopicsAnswered says that Word.Topics, which a WordTopicsWait has named, wait no longer.
	WordTopicsAnswered WordKind = "topics_answered"
	// WordCallRefused says that the read service refuses a call of the session's own mail as malformed.
	// Word.Reason is the call: list, mail, receipt, refuse or read. It comes again only after such a call was taken.
	WordCallRefused WordKind = "call_refused"
	// WordRightsWanted says that the session's rights can be older than what the service says of them: another
	// program of the session has stored its topics under other rights, or a project was taken away. The host asks
	// for new rights after this word, for the same projects as before, and calls SetRights, also where the rights are
	// the same. Where a request for a token is already out when the word comes, it asks once more. Until then the
	// session changes no topic.
	WordRightsWanted WordKind = "rights_wanted"
	// WordProjectGone says that the session may see nothing of Word.Project any more. It comes at once, beside the
	// open calls. The host puts off each message of the project that its agent has not seen, and gets none until the
	// project is back, but for one at most that was already on its way.
	WordProjectGone WordKind = "project_gone"
	// WordOldPath says that the session is back on the old path, so its connection is the last one. It comes once that
	// one has ended, and mail and receipts have gone on until then. The host closes the session, and hands each change
	// that it has stored without an answer to the old side. What its agent says there of the same topic takes the
	// place of such a change. Once a token names this path again the host starts a new session, with the changes that
	// still have no answer.
	WordOldPath WordKind = "old_path"
	// WordSignInRefused says that the session is not let in, since an older connection of it still stands under
	// another list of projects (ListHeldError). Word.Reason is the first part that differs: projects, access or
	// identity, and empty where this library knows none of them. The session dials again by itself. The word comes
	// again only after a connection has stood.
	WordSignInRefused WordKind = "sign_in_refused"
	// WordPathUnknown says that nobody can tell on which path the session is (ErrPathUnknown), so it has no connection.
	// Word.Reason is the one that the host's own Dial gives (PathUnknownError), and empty where it gives none. The
	// session asks again by itself. The word comes once for each reason, and again only after a connection has stood.
	WordPathUnknown WordKind = "path_unknown"
)

// Word is one thing that a host is told, once for each time that it becomes true. A word about the session
// itself has the zero Role. Holder is the other session that has the role: it comes with WordLost where the session
// may know it, and with WordPending where that session has handed the role back. Since comes with WordStill,
// WordMailStill and WordTopicsWait, Reason with WordNotAllowed, WordHeartbeatRefused, WordCallRefused,
// WordSignInRefused and WordPathUnknown, MessageID with WordLastHandled, Topics with WordTopicsWait and
// WordTopicsAnswered, and Project with WordProjectGone.
type Word struct {
	Kind      WordKind
	Role      Role
	Holder    *native.RoleLeaseHolder
	Since     time.Time
	Reason    string
	MessageID string
	Topics    []string
	Project   string
}
