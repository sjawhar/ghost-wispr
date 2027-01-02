package listenerwire

import "github.com/sjawhar/envoy/listenerwire/native"

// ReasonExpired and ReasonRecipientRefused are the final reasons of a stored notice
// (RoleLaneException.Reason): the message's keep window ended with no read of it, and the session
// that held the role took it and refused it.
const (
	ReasonExpired          = native.RoleEndedExpired
	ReasonRecipientRefused = native.RoleEndedRecipientRefused
)

// RoleLaneException is the one body of a report that a message was not delivered: the payload of
// the exception envelope the listener publishes on notifications.envoy.exceptions.<the original
// topic> for a role lane's forward or a followed topic's fan-out it could not complete
// (cmd/listener's deliveryExceptionEnvelope), and the body of a stored notice to a project's
// daemon (bus.KeptDaemonSubject). The Legion daemon reads the stored notice alone
// (packages/daemon/internal/daemon, stored_notices.go): a role lane's exception carries the text of
// any project's message, so no daemon may subscribe to it. The writers and the reader share this
// declaration, so a tag that drifts on one side cannot decode as a zero value on the other.
//
// It names the original message - its topic, event id, summary, payload, dedupe key, source and
// source session - the session the forward went to, and why the message was not delivered. A
// reader decides what the report does by Reason alone.
type RoleLaneException struct {
	OriginalTopic    string `json:"original_topic"`
	EventID          string `json:"event_id"`
	Reason           string `json:"reason"`
	RecipientSession string `json:"recipient_session,omitempty"`
	PayloadSummary   string `json:"payload_summary"`
	Payload          string `json:"payload"`
	DedupeKey        string `json:"dedupe_key"`
	Source           string `json:"source"`
	SourceSession    string `json:"source_session"`
}
