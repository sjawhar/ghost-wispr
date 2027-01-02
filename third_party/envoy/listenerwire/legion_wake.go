package listenerwire

// LegionWakeReport is what the Legion daemons read on their wake lanes: a role or a session that has a
// message and no running agent, or a listener that has started. The listener and the role service write it.
type LegionWakeReport struct {
	Kind    string `json:"kind"`
	Role    string `json:"role,omitempty"`
	Session string `json:"session,omitempty"`
	Topic   string `json:"topic,omitempty"`
	At      int64  `json:"at"`
	Kept    bool   `json:"kept,omitempty"`
}

// WakeKindRole is the kind of a report about a role with a message.
const WakeKindRole = "role_message"
