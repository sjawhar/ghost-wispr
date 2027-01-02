// Package listenerwire holds the bodies of the Envoy listener's HTTP API that its Go clients send
// and read: the requests of POST /v1/interests/subscribe, POST /v1/messages/send, POST
// /v1/messages/publish, POST /v1/interests/unsubscribe, POST /v1/roles/set, the PUT routes of
// /v1/legion/agents and PUT /v1/legion/projects/<legion_project>, the answers of those but POST
// /v1/roles/set, whose answer no Go client reads, and of GET /v1/sessions, GET
// /v1/registry/<session_id>, GET /v1/interests/, GET /v1/roles/<role>, the GET routes of
// /v1/legion/agents and DELETE /v1/sessions/<session_id>, the refusals those routes share (the
// starting 503 and the sender limit's 429 among them), GET /healthz's readiness answer, the
// subscribe answer's uncaptured-topic warning, the hand-off the listener publishes for a stopped
// Legion agent's daemon (LegionHandoff) and the subject it publishes it on (LegionHandoffSubject),
// the delivery_ready wake report that says a session's deliveries reach it again (DeliveryReady)
// and its reader (DecodeDeliveryReady), and the envelope and the states they carry. The listener
// (cmd/listener) writes and reads these types, and so does each of its Go clients. Two of them call
// the listener through listenerclient: Dispatch (internal/dispatch/envoy) and the load-test harness
// (loadtest). The others make requests of their own: the broker's wake (internal/cipher/wake), the
// refill rig (internal/testnats/cmd/refillrig), the delivery probe (cmd/envoy-probe/probe), and the
// Legion daemon's publisher, controller probe and agent registry writer, which are another module
// and so need this package public. LegionHandoff and DeliveryReady are not HTTP bodies: the
// listener publishes LegionHandoff on the bus for a prospective daemon hand-off reader, and
// DeliveryReady is a wake report on the wake subject of the session's project (ProjectWakeSubject);
// no daemon acts on either yet. The bodies of the listener's endpoints for Dispatch
// (dispatch_endpoints.go) are not HTTP bodies either: they are NATS requests and their answers.
//
// It imports the standard library, httpoutage and listenerwire/native, and those two import the
// standard library alone, so a client links nothing of the server by reading its bodies. No test
// holds the package to those imports, or a client to encoding and decoding its bodies with these
// types: a change keeps both by hand.
//
// A request's fields are omitempty but where the listener reads an absent field differently from
// an empty one: the listener only decodes a request, so each client sends the fields it sets. A
// field whose absence the listener reads differently is a pointer, written whenever the client
// sets it (MessageBody.Payload and Handoff, PublishRequest.Keep and DispatchPost,
// SubscribeDelivery.Resume, SubscribeResume.Seq, RoleSetRequest.IfClaimRevision and
// LegionProjectRequest.Answering), raw JSON that is nil when the client sets nothing
// (RoleSetRequest.IfHolderSessionID, where an explicit null differs from an absent field), or
// carries no omitempty, so an empty value arrives as the empty value it is
// (SubscribeRequest.Topics and Capabilities). An answer's fields carry the tags the listener has
// always written them with.
// LegionAgentEntry is both: the daemon's registry writes send it and the registry's reads answer
// it, so its fields the daemon leaves out are omitempty, and the listener writes each of them on
// every answer it gives (recorded_at).
//
// It also judges NATS header blocks, as maps and raw bytes so it takes no NATS client:
// CheckMoveBackSender a move-back request's decoded header against its raw length, and
// ParseStoredHeaderBlock, CheckStoredHeaderBlock and CheckOperatorEndKey a block as a stream stores
// it (bus.ReadExactValue reads one whole), since nats.go's decoder stops at a block's
// first empty line, past which nats-server appends a direct get's headers.
//
// It also holds GET /v1/sessions's query (SessionsQuery), which a client sends with
// SessionsQuery.Values and the listener reads with ParseSessionsRawQuery, and reads the total of an
// answer to a request with a limit from its header (SessionsTotal).
package listenerwire

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/sjawhar/envoy/httpoutage"
	"github.com/sjawhar/envoy/listenerwire/native"
)

// IsDeliveryMode reports whether value is one of the targeted delivery modes - aside, btw and
// steer - which a frame's delivery.mode names and a session's capabilities declare. Dispatch judges
// the delivery that a message or a mention names with it, and the listener the modes that a session's
// record declares (DeclaresDeliveryMode). native.DeliveryMode reads a frame's mode.
// DELIVERY_CAPABILITIES in packages/contracts/src/dispatch-api-constants.ts names the same three
// for the TypeScript clients.
func IsDeliveryMode(value string) bool {
	return native.IsDeliveryMode(value)
}

// DeclaresDeliveryMode reports whether capabilities declare a delivery mode (IsDeliveryMode).
// Capabilities are an open list - ["send", "subscribe"] is one - so a list that holds none of the
// modes declares none, as an empty one does.
func DeclaresDeliveryMode(capabilities []string) bool {
	return slices.ContainsFunc(capabilities, IsDeliveryMode)
}

const MaxSessionQueryIDs = 200

const FaultStatus = http.StatusInternalServerError

func Outage(status int) bool {
	return httpoutage.Is(status) && status != FaultStatus
}

type SessionState string

// The values of SessionState, which the listener computes from a registration record's own age: a
// session is live inside the live window, unresponsive past it and inside the gone horizon, and gone
// past the horizon or with no record. A send's recipient_state carries one.
const (
	SessionLive         = "live"
	SessionUnresponsive = "unresponsive"
	SessionGone         = "gone"
)

// The values of SendResponse.State. SendConnected: the session's relay subscriber answered the
// listener's probe or, where the listener holds the session's entry, kept silent. SendStopped: the
// listener knows the session only by its record and nothing answered the probe, so the message
// waits for the session's own consumer. SendNoReceiver: the probe passed, but the session
// advertises no delivery mode and the payload names none; that answer names no recipient_state.
// SendStopped is also the state a registry read that includes stopped sessions (?include=stopped)
// gives a session that it knows only by its record and that does not answer the probe.
const (
	SendConnected  = "connected"
	SendStopped    = "stopped"
	SendNoReceiver = "no_receiver"
)

type RoleState string

type TmuxPlace struct {
	Socket      string `json:"socket"`
	ServerPID   string `json:"server_pid"`
	SessionName string `json:"session_name"`
	WindowID    string `json:"window_id"`
	WindowIndex int    `json:"window_index"`
	WindowName  string `json:"window_name"`
	PaneID      string `json:"pane_id"`
	PaneIndex   int    `json:"pane_index"`
	Layout      string `json:"layout,omitempty"`
	Zoomed      bool   `json:"zoomed"`
}

type APIError struct {
	Code     string   `json:"code,omitempty"`
	Error    string   `json:"error"`
	Expected []string `json:"expected,omitempty"`
}

// ServiceStarting is the error of the 503 APIError a listener pod answers while it starts: every
// /v1 and webhook route until the pod serves them, and a broker access token's check until the pod
// can introspect one. Its code is CodeServiceStarting, except on POST /v1/roles/set and
// /v1/roles/set-if-holder, where it is CodeRoleClaimNotWritten; a caller sends the request again.
// A list read the gate holds answers CodeRefilling instead.
const ServiceStarting = "service starting"

type SenderRateLimited struct {
	Error             string `json:"error"`
	Reason            string `json:"reason"`
	RetryAfterSeconds int    `json:"retry_after_seconds"`
	MessagesPerMinute int    `json:"messages_per_minute"`
	Burst             int    `json:"burst"`
}

const PublishDeniedPrefix = "envoy: the message bus denied the publish under this listener's own permissions"

const CodeMaybeStored = "maybe_stored"

const CodeIdentityUnchecked = "identity_unchecked"

const CodeHandoverUnrecorded = "handover_unrecorded"

const CodeRoleClaimNotWritten = "role_claim_not_written"

const CodeRoleNotKept = "role_not_kept"

// CodeHolderConditionFailed (409): POST /v1/roles/set-if-holder found the role held by another
// session the caller may see, which the answer names.
const CodeHolderConditionFailed = "holder_condition_failed"

const CodeMalformedRecord = "malformed_record"

// CodeStillRegistered is the code of the 409 a Dispatch-only stopped-move view
// (StoppedMoveOwnerView, StoppedMoveRegistrationView) answers for a session the session bucket
// still holds an entry for, live, unresponsive or gone but not yet removed: while the entry stays
// there is no stopped record to read, and the same read can be answered once the listener removes
// it. A 404 is a session with no stopped record.
const CodeStillRegistered = "still_registered"

const CodeRefilling = "refilling"

// The codes of the listener's refusals of a request's broker access token, in the upper-case form
// the secrets broker writes its own refusals in.
const (
	// CodeBrokerTokenNotActive (401): the token is not live; the client trades for a new one.
	CodeBrokerTokenNotActive = "BROKER_TOKEN_NOT_ACTIVE"
	// CodeMembershipHeld (401): Dispatch holds the credentials of the token's person until it
	// confirms them again.
	CodeMembershipHeld = "MEMBERSHIP_HELD"
	// CodeBrokerUnavailable (503): whether the token's person may still act could not be read.
	CodeBrokerUnavailable = "BROKER_UNAVAILABLE"
)

// Every 503 refusal of the listener's /v1 routes names its cause in its code, so a client tells the
// causes apart without reading the error, which is written for a person and quotes what failed. A
// code never changes. The codes above that a 503 can carry are CodeMaybeStored,
// CodeIdentityUnchecked, CodeHandoverUnrecorded, CodeRoleClaimNotWritten, CodeMalformedRecord,
// CodeRefilling and CodeBrokerUnavailable; these are the others.
const (
	// CodeServiceStarting: the pod serves no route yet, or cannot check a broker access token yet.
	CodeServiceStarting = "service_starting"
	// CodeBrokerUnreachable: the secrets broker gave no usable answer to the check of the broker
	// access token: none, a status other than 200 (its own 503 among them), or a 200 the listener
	// cannot use.
	CodeBrokerUnreachable = "broker_unreachable"
	// CodeTokenUnchecked: the check of the broker access token failed, and neither the token nor
	// the broker is known to be at fault.
	CodeTokenUnchecked = "token_unchecked"
	// CodeBusUnanswered: the message bus, or a bucket on it, did not answer or failed. A message the
	// stream may hold is CodeMaybeStored instead.
	CodeBusUnanswered = "bus_unanswered"
	// CodeRoleViewNotReady: the listener's copy of the role claims cannot be served, since its
	// watch of the bucket ended or has not filled; the role claims were not read.
	CodeRoleViewNotReady = "role_view_not_ready"
	// CodeStoreConflict: a bucket answered that the record changed under the listener's write, or
	// is gone, or the record changed under every attempt of a write that then gave up.
	CodeStoreConflict = "store_conflict"
	// CodeStreamFull: the stream is full and stored nothing.
	CodeStreamFull = "stream_full"
	// CodeNotSent: nothing was sent, since the deployed stream does not capture the subject of the
	// message, or the lookup of a copy stored under the message's key did not answer; the same
	// message may be sent again, for an uncaptured subject once the stream captures it.
	CodeNotSent = "not_sent"
	// CodeStoredCopyUnread: the stream already knew this message's id, and the listener has no copy
	// it can answer with: it could not read one, found none at the sequence the stream named, or,
	// for a kept role publish, found one whose keep had ended and then failed to keep the message
	// again. It does not say that a deliverable copy exists; the sender sends again under the same
	// key. CodeMaybeStored is the code instead where an earlier send of the same message went
	// unanswered, so the copy may be this message's own.
	CodeStoredCopyUnread = "stored_copy_unread"
	// CodePrivateProjectsUnknown: the listener has not read the list of private projects, or its
	// last read is too old, so it acts for no project the access token does not name.
	CodePrivateProjectsUnknown = "private_projects_unknown"
	// CodeRepositoriesUnknown: an edge listener could not read the repositories of the session's
	// projects.
	CodeRepositoriesUnknown = "repositories_unknown"
	// CodeRegistrationRepairFailed: the listener could not hold the session's stored topics and its
	// consumer to the private projects the access token names.
	CodeRegistrationRepairFailed = "registration_repair_failed"
	// CodeConsumerError: the session consumer could not be read or created.
	CodeConsumerError = "consumer_error"
	// CodeNoGrant: the listener may not manage session consumers.
	CodeNoGrant = "no_grant"
	// CodeConsumerLimit: the stream holds as many consumers as its max_consumers allows.
	CodeConsumerLimit = "consumer_limit"
	// CodeRegistrationLockHeld: another registration of the same session held the listener's lock
	// on it until this request's wait ended; the bus was not asked.
	CodeRegistrationLockHeld = "registration_lock_held"
	// CodeAnswerUnrecorded: the registration's answer could not be recorded.
	CodeAnswerUnrecorded = "answer_unrecorded"
	// CodeKnownRecordUnreadable: the session's known-session record could not be read.
	CodeKnownRecordUnreadable = "known_record_unreadable"
	// CodeEdgeReleaseFailed: the bus answered the release of the session's claim of a role the
	// access token may not hold (another project's at an edge listener, or a private project's the
	// token does not name) with a failure.
	CodeEdgeReleaseFailed = "edge_release_failed"
	// CodeLegionRegistryUnavailable: the listener holds no usable open handle on the Legion agent
	// registry: it has not opened the bucket, or it opened it and then could not move it to a new
	// NATS connection.
	CodeLegionRegistryUnavailable = "legion_registry_unavailable"
	// CodeListenerStopping: the listener is stopping. A send or publish it refused for that sent
	// nothing, and the client sends it again; a relay socket it refused the client opens on another
	// replica.
	CodeListenerStopping = "listener_stopping"
	// CodeRolePassBusy: the listener serves as many role sends that the role service handed over as
	// it takes at once, so it sent nothing of this one.
	CodeRolePassBusy = "role_pass_busy"
	// CodeRolePassUnavailable: the listener takes no role send that the role service hands over now,
	// because the NATS connection that it took this one on has ended or because the NATS server asks
	// its clients for no credential, so it sent nothing of this one.
	CodeRolePassUnavailable = "role_pass_unavailable"
	// CodeRelaySocketsFull: the replica holds the most relay sockets it serves; the client opens its
	// socket on another replica.
	CodeRelaySocketsFull = "relay_sockets_full"
	// CodeBodyBudgetFull: a webhook delivery's body found no room in the listener's webhook body
	// budget within the route's wait for room, so the delivery was not taken and nothing published.
	CodeBodyBudgetFull = "body_budget_full"
	// CodePathElsewhere: the session moves to another path, or is on one, so this listener serves it
	// nothing and stops what it ran for it.
	CodePathElsewhere = "path_elsewhere"
	// CodePathUnknown: which path serves the session is not known now, so the listener keeps what stands
	// for the session and makes nothing new. The message says whether the record of the session's moves
	// or the sign-in service's answer is missing.
	CodePathUnknown = "path_unknown"
	// CodeCheckWaitUnavailable: GET /v1/github/checks/wait could not set its write deadline, check
	// the caller's authorization, establish the current CI attempt, or make, read or keep its check
	// subscription, so it returned no settlement; the caller waits again.
	CodeCheckWaitUnavailable = "check_wait_unavailable"
)

// IsCode reports whether code is one of the codes above, which are every code a listener writes.
// The listener holds each 503 it answers to such a code, so a code added above belongs in codes
// too: the listener's tests fail on a 503 whose code this set lacks.
func IsCode(code string) bool {
	_, known := codes[code]
	return known
}

var codes = map[string]struct{}{
	CodeMaybeStored:               {},
	CodeIdentityUnchecked:         {},
	CodeHandoverUnrecorded:        {},
	CodeRoleClaimNotWritten:       {},
	CodeRoleNotKept:               {},
	CodeHolderConditionFailed:     {},
	CodeMalformedRecord:           {},
	CodeRefilling:                 {},
	CodeBrokerTokenNotActive:      {},
	CodeMembershipHeld:            {},
	CodeBrokerUnavailable:         {},
	CodeDelegationOnlyToken:       {},
	CodeServiceStarting:           {},
	CodeBrokerUnreachable:         {},
	CodeTokenUnchecked:            {},
	CodeBusUnanswered:             {},
	CodeRoleViewNotReady:          {},
	CodeStoreConflict:             {},
	CodeStreamFull:                {},
	CodeNotSent:                   {},
	CodeStoredCopyUnread:          {},
	CodePrivateProjectsUnknown:    {},
	CodeRepositoriesUnknown:       {},
	CodeRegistrationRepairFailed:  {},
	CodeConsumerError:             {},
	CodeNoGrant:                   {},
	CodeConsumerLimit:             {},
	CodeRegistrationLockHeld:      {},
	CodeAnswerUnrecorded:          {},
	CodeKnownRecordUnreadable:     {},
	CodeEdgeReleaseFailed:         {},
	CodeLegionRegistryUnavailable: {},
	CodeListenerStopping:          {},
	CodeRolePassBusy:              {},
	CodeRolePassUnavailable:       {},
	CodeRelaySocketsFull:          {},
	CodeBodyBudgetFull:            {},
	CodePathElsewhere:             {},
	CodePathUnknown:               {},
	CodeCheckWaitUnavailable:      {},
}

const (
	ReadsHeader   = "Envoy-Reads"
	ReadsKeyTaken = "key-taken"
)

type EdgeRefusal struct {
	Code     string   `json:"code,omitempty"`
	Error    string   `json:"error"`
	Reason   string   `json:"reason"`
	Refused  []string `json:"refused,omitempty"`
	Expected []string `json:"expected,omitempty"`
}

type MessageBody struct {
	Source         string          `json:"source,omitempty"`
	SourceSession  string          `json:"source_session,omitempty"`
	Message        string          `json:"message,omitempty"`
	Payload        *string         `json:"payload,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	DedupeKey      string          `json:"dedupe_key,omitempty"`
	InReplyTo      *string         `json:"in_reply_to,omitempty"`
	Supersedes     *string         `json:"supersedes,omitempty"`
	Urgency        *string         `json:"urgency,omitempty"`
	ExpectsReply   json.RawMessage `json:"expects_reply,omitempty"`
	ExpiresAt      *int64          `json:"expires_at,omitempty"`
	Handoff        *bool           `json:"handoff,omitempty"`
}

// SendRequest asks for one message to a session. Project is the key of the project that a message of
// Dispatch's belongs to, or _ where it belongs to none. Only Dispatch's principal may send it: the
// listener refuses it with 400 from any other caller. With it the listener stores the copy on
// Dispatch's form for that project and session (native.DispatchAgentSubject), and without it on the
// session's agent subject.
type SendRequest struct {
	MessageBody
	TargetSession string      `json:"target_session,omitempty"`
	ConnectedOnly bool        `json:"connected_only,omitempty"`
	DirectSend    *DirectSend `json:"direct_send,omitempty"`
	Role          string      `json:"role,omitempty"`
	KeepFor       string      `json:"keep_for,omitempty"`
	Project       string      `json:"project,omitempty"`
}

// DirectSend names the exact Dispatch attempt, independently of its mode's deduplication key.
type DirectSend struct {
	MessageID string `json:"message_id"`
	Attempt   int    `json:"attempt"`
}

type PublishRequest struct {
	MessageBody
	Topic         string        `json:"topic,omitempty"`
	Keep          *bool         `json:"keep,omitempty"`
	ConnectedOnly bool          `json:"connected_only,omitempty"`
	KeepFor       string        `json:"keep_for,omitempty"`
	DispatchPost  *DispatchPost `json:"dispatch_post,omitempty"`
}

const (
	DispatchPostComment = "comment"
	DispatchPostMessage = "message"
)

type DispatchPost struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type SendResponse struct {
	Envelope
	ExpectsReply   json.RawMessage `json:"expects_reply,omitempty"`
	Recipient      string          `json:"recipient"`
	RecipientState SessionState    `json:"recipient_state,omitempty"`
	State          string          `json:"state"`
	LastSeen       int64           `json:"last_seen,omitempty"`
	Duplicate      bool            `json:"duplicate,omitempty"`
}

type KeptSendResponse struct {
	Envelope
	ExpectsReply json.RawMessage `json:"expects_reply,omitempty"`
	Recipient    string          `json:"recipient"`
	Holder       string          `json:"holder,omitempty"`
	Kept         bool            `json:"kept"`
	KeptUntil    int64           `json:"kept_until"`
	Duplicate    bool            `json:"duplicate,omitempty"`
}

type NoLiveSessionRefusal struct {
	Error    string       `json:"error"`
	State    SessionState `json:"state"`
	LastSeen int64        `json:"last_seen,omitempty"`
	Handoff  bool         `json:"handoff,omitempty"`
}

type PublishResponse struct {
	Envelope
	ExpectsReply        json.RawMessage `json:"expects_reply,omitempty"`
	Holder              string          `json:"holder,omitempty"`
	HolderState         SessionState    `json:"holder_state,omitempty"`
	Kept                bool            `json:"kept,omitempty"`
	KeptReason          RoleState       `json:"kept_reason,omitempty"`
	Recipient           string          `json:"recipient,omitempty"`
	KeptUntil           int64           `json:"kept_until,omitempty"`
	LastSeen            *int64          `json:"last_seen,omitempty"`
	Recipients          *int            `json:"recipients,omitempty"`
	RecipientsConnected *int            `json:"recipients_connected,omitempty"`
	Duplicate           bool            `json:"duplicate,omitempty"`
	Warnings            []string        `json:"warnings,omitempty"`
}

type SessionInfo struct {
	SessionID        string       `json:"session_id"`
	State            SessionState `json:"state"`
	MachineID        string       `json:"machine_id"`
	Host             string       `json:"host"`
	MachineLabel     string       `json:"machine_label,omitempty"`
	TmuxPlace        *TmuxPlace   `json:"tmux_place,omitempty"`
	Dir              string       `json:"dir"`
	Port             int          `json:"port"`
	Title            string       `json:"title"`
	Capabilities     []string     `json:"capabilities"`
	SelfSubscribed   bool         `json:"self_subscribed"`
	Topics           []string     `json:"topics"`
	Roles            []string     `json:"roles"`
	UpdatedAt        int64        `json:"updated_at"`
	LastSeen         int64        `json:"last_seen"`
	Plugin           string       `json:"plugin,omitempty"`
	PluginVersion    string       `json:"plugin_version,omitempty"`
	Delivery         string       `json:"delivery"`
	ClientInstanceID string       `json:"client_instance_id,omitempty"`
	FromRecord       bool         `json:"from_record,omitempty"`
}

type StoppedSessionInfo struct {
	SessionID    string   `json:"session_id"`
	State        string   `json:"state"`
	LastSeen     int64    `json:"last_seen"`
	Title        string   `json:"title"`
	Capabilities []string `json:"capabilities"`
	Topics       []string `json:"topics"`
	FromRecord   bool     `json:"from_record"`
}

const LiveMoveRegistrationView = "live-move-registration"

type LiveMoveRegistration struct {
	SessionID             string `json:"session_id"`
	KeyThumbprint         string `json:"key_thumbprint,omitempty"`
	ProofHash             string `json:"proof_hash,omitempty"`
	RegistrationPrincipal string `json:"registration_principal,omitempty"`
}

const StoppedMoveOwnerView = "stopped-move-owner"

type StoppedMoveOwner struct {
	SessionID   string `json:"session_id"`
	Person      string `json:"person,omitempty"`
	NonPerson   bool   `json:"non_person,omitempty"`
	Unsupported bool   `json:"unsupported,omitempty"`
}

const StoppedMoveRegistrationView = "stopped-move-registration"

// StoppedMoveRegistration is visible only to Dispatch. An empty principal or key means the
// stopped record has none, not that the listener could not read it.
type StoppedMoveRegistration struct {
	SessionID     string `json:"session_id"`
	Principal     string `json:"principal"`
	KeyThumbprint string `json:"key_thumbprint"`
}

func (r *StoppedMoveRegistration) UnmarshalJSON(data []byte) error {
	type record StoppedMoveRegistration
	var decoded record
	wire := struct {
		*record
		Principal     *string `json:"principal"`
		KeyThumbprint *string `json:"key_thumbprint"`
	}{record: &decoded}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Principal == nil || wire.KeyThumbprint == nil {
		return errors.New("stopped move registration must report both the principal and the key thumbprint")
	}
	decoded.Principal, decoded.KeyThumbprint = *wire.Principal, *wire.KeyThumbprint
	*r = StoppedMoveRegistration(decoded)
	return nil
}

type SessionRegistration struct {
	SessionID        string       `json:"session_id"`
	State            SessionState `json:"state"`
	LastSeen         int64        `json:"last_seen"`
	UpdatedAt        int64        `json:"updated_at"`
	ClientInstanceID string       `json:"client_instance_id,omitempty"`
}

type DeleteSessionResponse struct {
	Deleted *bool  `json:"deleted"`
	Reason  string `json:"reason,omitempty"`
}

type SessionSuccessors struct {
	SessionID   string   `json:"session_id"`
	Principal   string   `json:"principal"`
	Successors  []string `json:"successors"`
	ReadPending bool     `json:"read_pending,omitempty"`
}

type Interest struct {
	SessionID string   `json:"session_id"`
	MachineID string   `json:"machine_id"`
	Dir       string   `json:"dir"`
	Topics    []string `json:"topics"`
	UpdatedAt int64    `json:"updated_at"`
	Stopped   bool     `json:"stopped,omitempty"`
}

type InterestRow struct {
	Interest
	LastSeen int64 `json:"last_seen,omitempty"`
}

type SubscribeRequest struct {
	SessionID         string             `json:"session_id,omitempty"`
	Dir               string             `json:"dir,omitempty"`
	RegistrationProof string             `json:"registration_proof,omitempty"`
	Topics            []string           `json:"topics"`
	Port              int                `json:"port,omitempty"`
	Title             string             `json:"title,omitempty"`
	Capabilities      []string           `json:"capabilities"`
	SelfSubscribed    bool               `json:"self_subscribed,omitempty"`
	Host              string             `json:"host,omitempty"`
	MachineLabel      string             `json:"machine_label,omitempty"`
	TmuxPlace         *TmuxPlace         `json:"tmux_place,omitempty"`
	Plugin            string             `json:"plugin,omitempty"`
	PluginVersion     string             `json:"plugin_version,omitempty"`
	ClientInstanceID  string             `json:"client_instance_id,omitempty"`
	Delivery          *SubscribeDelivery `json:"delivery,omitempty"`
	HolderEpochs      map[string]uint64  `json:"holder_epochs,omitempty"`
}

type SubscribeDelivery struct {
	Consumer     bool             `json:"consumer,omitempty"`
	Epoch        string           `json:"epoch,omitempty"`
	Resume       *SubscribeResume `json:"resume,omitempty"`
	ConfirmsGap  bool             `json:"confirms_gap,omitempty"`
	ConfirmedGap *GapKey          `json:"confirmed_gap,omitempty"`
}

type SubscribeResume struct {
	StreamID string  `json:"stream_id,omitempty"`
	Seq      *uint64 `json:"seq,omitempty"`
}

// GapKey names one gap notice, the same in each repeat of it and in no other notice of the session.
// Compare keys for equality only: neither field names a stream or a message.
type GapKey struct {
	StreamID string `json:"stream_id"`
	Sequence uint64 `json:"sequence"`
}

type SubscribeResponse struct {
	Interest
	Warnings                  []string            `json:"warnings,omitempty"`
	Delivery                  *DeliveryAnswer     `json:"delivery,omitempty"`
	RoleRefusals              []RoleEffectRefusal `json:"role_refusals,omitempty"`
	SubagentDirect            bool                `json:"subagent_direct,omitempty"`
	RegistrationProof         string              `json:"registration_proof,omitempty"`
	RegistrationProofRevision *uint64             `json:"registration_proof_revision,string,omitempty"`
	RegistrationProofBucket   string              `json:"registration_proof_bucket,omitempty"`
}

type RoleEffectRefusal struct {
	Role   string `json:"role"`
	Reason string `json:"reason"`
}

const RoleEffectSuperseded = "superseded"

type DeliveryAnswer struct {
	Mode          string  `json:"mode"`
	Subject       string  `json:"subject,omitempty"`
	StreamID      string  `json:"stream_id,omitempty"`
	Gap           *bool   `json:"gap,omitempty"`
	ConsumerStart uint64  `json:"consumer_start,omitempty"`
	GapKey        *GapKey `json:"gap_key,omitempty"`
}

type DeliveryRefusal struct {
	Code   string `json:"code,omitempty"`
	Error  string `json:"error"`
	Reason string `json:"reason"`
}

type UnsubscribeRequest struct {
	SessionID        string            `json:"session_id,omitempty"`
	Topics           []string          `json:"topics,omitempty"`
	ClientInstanceID string            `json:"client_instance_id,omitempty"`
	HolderEpochs     map[string]uint64 `json:"holder_epochs,omitempty"`
}

type UnsubscribeResponse struct {
	Removed      []string            `json:"removed"`
	RoleRefusals []RoleEffectRefusal `json:"role_refusals,omitempty"`
}

// RoleSetRequest is the body of POST /v1/roles/set and of its conditional route, POST
// /v1/roles/set-if-holder: a session's claim of a role. The listener trims SessionID, Role,
// PreviousSessionID and ClientInstanceID before it reads them, and refuses a claim that names no
// session or no role (400). Its 200 answers the claimant's interest record with the claim's
// warnings, which no Go client reads.
type RoleSetRequest struct {
	SessionID         string          `json:"session_id,omitempty"`
	Role              string          `json:"role,omitempty"`
	Soft              bool            `json:"soft,omitempty"`
	PreviousSessionID string          `json:"previous_session_id,omitempty"`
	IfClaimRevision   *uint64         `json:"if_claim_revision,omitempty"`
	IfHolderSessionID json.RawMessage `json:"if_holder_session_id,omitempty"`
	ClientInstanceID  string          `json:"client_instance_id,omitempty"`
}

type RoleHolder struct {
	Capabilities     []string     `json:"capabilities"`
	ClaimRevision    uint64       `json:"claim_revision"`
	ClaimedAt        int64        `json:"claimed_at,omitempty"`
	ClientInstanceID string       `json:"client_instance_id,omitempty"`
	Dir              string       `json:"dir"`
	HandedBack       bool         `json:"handed_back,omitempty"`
	Holder           string       `json:"holder"`
	HolderEpoch      uint64       `json:"holder_epoch,omitempty"`
	HolderState      SessionState `json:"holder_state"`
	Host             string       `json:"host"`
	LastSeen         *int64       `json:"last_seen"`
	MachineID        string       `json:"machine_id"`
	Role             string       `json:"role"`
	Title            string       `json:"title"`
}

type RoleRefusal struct {
	Code             string       `json:"code,omitempty"`
	Error            string       `json:"error"`
	Reason           RoleState    `json:"reason"`
	Holder           string       `json:"holder,omitempty"`
	HolderEpoch      uint64       `json:"holder_epoch,omitempty"`
	HolderState      SessionState `json:"holder_state,omitempty"`
	ClientInstanceID string       `json:"client_instance_id,omitempty"`
	HandedBack       bool         `json:"handed_back,omitempty"`
	ClaimRevision    uint64       `json:"claim_revision"`
	ClaimedAt        int64        `json:"claimed_at,omitempty"`
	LastSeen         *int64       `json:"last_seen,omitempty"`
	ClaimReleased    *bool        `json:"claim_released,omitempty"`
	Answering        bool         `json:"answering,omitempty"`
}

type RoleSendFailure struct {
	Error     string `json:"error"`
	Reason    string `json:"reason"`
	EventID   string `json:"event_id"`
	DedupeKey string `json:"dedupe_key"`
	Holder    string `json:"holder"`
	Attempts  int    `json:"attempts"`
}

type CapabilityRefusal struct {
	Error  string `json:"error"`
	Reason string `json:"reason"`
	Holder string `json:"holder"`
}

type LegionAgentEntry struct {
	SessionID     string `json:"session_id"`
	LegionProject string `json:"legion_project"`
	Issue         string `json:"issue"`
	Role          string `json:"role"`
	RoleToken     string `json:"role_token"`
	Title         string `json:"title"`
	Harness       string `json:"harness"`
	StartedAt     string `json:"started_at"`
	RecordedAt    string `json:"recorded_at,omitempty"`
}

type LegionAgent struct {
	LegionAgentEntry
	ReplacedBy *string `json:"replaced_by"`
	ReplacedAt *string `json:"replaced_at"`
}

type LegionAgentAnswer struct {
	LegionAgent
	Live      bool `json:"live"`
	Answering bool `json:"answering"`
}

type LegionAgentList struct {
	Entries []LegionAgentAnswer `json:"entries"`
}

type LegionRoleAgentList struct {
	LegionAgentList
	Answering bool `json:"answering"`
}

type LegionAgentBatch struct {
	Entries []LegionAgentEntry `json:"entries"`
}

type LegionProjectRequest struct {
	Answering *bool  `json:"answering,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

type LegionProject struct {
	Answering bool   `json:"answering"`
	UpdatedAt string `json:"updated_at"`
}

type LegionHandoff struct {
	OriginalTopic string   `json:"original_topic"`
	TargetSession string   `json:"target_session"`
	RoleToken     string   `json:"role_token"`
	Project       string   `json:"project"`
	Envelope      Envelope `json:"envelope"`
}

func LegionHandoffSubject(project, session string) string {
	return "notifications.legion." + project + ".agents." + session
}

const (
	// HealthStarting: the pod does not serve yet; the listener answers it with 503.
	HealthStarting = "starting"
	// HealthNotReady (503): the pod is still starting, and its session consumers' selection state
	// refuses every call, so it would serve no registration.
	HealthNotReady = "not_ready"
	// HealthHealthy (200): every dependency answers.
	HealthHealthy = "healthy"
	// HealthDegraded (200): the pod serves, and Error names what it reports.
	HealthDegraded = "degraded"
	// HealthUnhealthy (503): a fault the pod does not repair by serving, named in Error.
	HealthUnhealthy = "unhealthy"
	// HealthWaiting (503): the pod awaits one or more copied buckets, named in MissingBuckets.
	HealthWaiting = "waiting"
)

const (
	// RoleActive is the pod that receives the durable: it holds the delivery lease and is
	// subscribed, or it runs without a lease and receives.
	RoleActive = "active"
	// RoleStandby is every other pod, the lease's holder while it does not receive yet among them.
	RoleStandby = "standby"
)

// The values of Health.Receive: what a pod that holds the lease, or runs without one, waits for
// before it receives.
const (
	// ReceivePreparing: it is reading, creating or correcting the durable.
	ReceivePreparing = "preparing the durable"
	// ReceiveAwaitingBinding: the durable is push-bound by a subscriber without the lease.
	ReceiveAwaitingBinding = "waiting for another subscriber's push binding to end"
)

// LeaseUnavailable is Health.Lease's one value: the listener's NATS user may not use the listener
// state bucket, so it delivers without a lease.
const LeaseUnavailable = "unavailable: missing NATS grant for KV bucket envoy_listener"

type Health struct {
	ActiveInstance       string   `json:"active_instance,omitempty"`
	Bucket               string   `json:"bucket,omitempty"`
	CICache              string   `json:"ci_cache,omitempty"`
	ConsumerNames        string   `json:"consumer_names,omitempty"`
	ConsumerNamesUnknown string   `json:"consumer_names_unknown,omitempty"`
	Cutover              *string  `json:"cutover,omitempty"`
	DispatchEndpoints    *bool    `json:"dispatch_endpoints,omitempty"`
	Error                string   `json:"error,omitempty"`
	Google               *bool    `json:"google"`
	Key                  string   `json:"key,omitempty"`
	Lease                string   `json:"lease,omitempty"`
	MissingBuckets       []string `json:"missing_buckets,omitempty"`
	*DurableLag
	OIDC             *bool            `json:"oidc"`
	Reason           string           `json:"reason,omitempty"`
	Receive          string           `json:"receive,omitempty"`
	ReceiveFailingMS *int64           `json:"receive_failing_ms,omitempty"`
	Role             string           `json:"role,omitempty"`
	RoleClaimRepair  *RoleClaimRepair `json:"role_claim_repair,omitempty"`
	*SessionCache
	Status string `json:"status"`
}

type DurableLag struct {
	NumAckPending int    `json:"num_ack_pending"`
	NumPending    uint64 `json:"num_pending"`
}

type SessionCache struct {
	SessionCacheReady  bool   `json:"session_cache_ready"`
	SessionCacheSize   int    `json:"session_cache_size"`
	SessionGoneHorizon string `json:"session_gone_horizon"`
	SessionMaxAge      string `json:"session_max_age"`
	SessionWatchError  string `json:"session_watch_error"`
}

type RoleClaimRepair struct {
	CompletedAt  *string  `json:"completed_at"`
	AgeSeconds   *float64 `json:"age_seconds"`
	BoundSeconds float64  `json:"bound_seconds"`
	PutBack      int      `json:"put_back"`
	TookOut      int      `json:"took_out"`
}
