package contracts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

// GithubLaneControlKind is the payload kind of a lane control message (CILaneControl).
const GithubLaneControlKind = "lane_control"

// The owner and repository tokens of the lane control subject. A GitHub login cannot begin with an
// underscore, so no repository's subject is this one.
const (
	CILaneControlOwner = "_lane"
	CILaneControlRepo  = "_control"
)

// CILaneControlSource is the envelope source of every lane control message.
const CILaneControlSource = "dispatch-ci-control"

// CILaneControlSubject is the subject of every lane control message,
// notifications.github._lane._control.ci.repair: the reserved repair subject, under dispatch-ci's
// filter of every repository's repair subject (DispatchCIFilterSubjects).
func CILaneControlSubject() string {
	return GithubCIRepairSubject(CILaneControlOwner, CILaneControlRepo)
}

// The operations of a lane control.
const (
	LaneActivate = "activate"
	LaneSuspend  = "suspend"
)

// CILaneControl is one lane control: the operation, its generation (the previous control's plus
// one), the operator's fresh id for it, and for an activation the operator's evidence. Its
// canonical form (Canonical) is its JSON with these fields in this order; its digest (Digest) tells
// a repeat of the same request from another request.
type CILaneControl struct {
	Kind       string        `json:"kind"`
	Op         string        `json:"op"`
	Generation int64         `json:"generation"`
	ID         string        `json:"id"`
	Evidence   *LaneEvidence `json:"evidence,omitempty"`
}

// LaneEvidence is the operator's attestation, from their own infrastructure and Kubernetes reads,
// of every GitHub webhook receiver path and its serving replicas when they checked. The command
// checks its shape only; that it names every receiver is the operator's attestation.
type LaneEvidence struct {
	ObservedAt time.Time      `json:"observed_at"`
	Receivers  []LaneReceiver `json:"receivers"`
}

// LaneReceiver is one GitHub webhook receiver path: its name and platform, the ids of the replicas
// its endpoints route to, and each replica that serves it.
type LaneReceiver struct {
	Name      string        `json:"name"`
	Platform  string        `json:"platform"`
	Endpoints []string      `json:"endpoints"`
	Replicas  []LaneReplica `json:"replicas"`
}

// LaneReplica is one replica of a receiver: its id, whether it copies each CI delivery onto the
// lane (ENVOY_GITHUB_CI_COPIES on), and whether it is terminating.
type LaneReplica struct {
	ID          string `json:"id"`
	Copies      bool   `json:"copies"`
	Terminating bool   `json:"terminating"`
}

// Canonical is the control's canonical JSON: its fields in the struct's order, the kind set.
func (c CILaneControl) Canonical() ([]byte, error) {
	c.Kind = GithubLaneControlKind
	return json.Marshal(c)
}

// Digest is the hex SHA-256 of the canonical JSON: two requests are the same request only where
// their digests are equal, whatever their ids.
func (c CILaneControl) Digest() (string, error) {
	canonical, err := c.Canonical()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// MessageID is the control's message id, which the intake claims its apply by and JetStream
// deduplicates its publish by: lane-control:<generation>:<id>.
func (c CILaneControl) MessageID() string {
	return "lane-control:" + strconv.FormatInt(c.Generation, 10) + ":" + c.ID
}

// ErrLaneControl is the error of a control whose shape the contract refuses (Validate).
var ErrLaneControl = errors.New("lane control refused")

// Validate checks the control's shape: a known operation, a positive generation and an id. An
// activation names evidence with at least one receiver, each receiver with at least one replica and
// at least one endpoint, each endpoint a replica's id, each replica copying and none terminating. A
// suspension names no evidence.
func (c CILaneControl) Validate() error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrLaneControl, fmt.Sprintf(format, args...))
	}
	switch {
	case c.Kind != "" && c.Kind != GithubLaneControlKind:
		return refuse("kind %q is not %s", c.Kind, GithubLaneControlKind)
	case c.Generation < 1:
		return refuse("generation %d is not positive", c.Generation)
	case c.ID == "":
		return refuse("no id")
	}
	switch c.Op {
	case LaneSuspend:
		if c.Evidence != nil {
			return refuse("a suspension carries no evidence")
		}
		return nil
	case LaneActivate:
	default:
		return refuse("op %q is neither %s nor %s", c.Op, LaneActivate, LaneSuspend)
	}
	if c.Evidence == nil || len(c.Evidence.Receivers) == 0 {
		return refuse("an activation names no receiver")
	}
	if c.Evidence.ObservedAt.IsZero() {
		return refuse("the evidence names no time it was observed")
	}
	for _, r := range c.Evidence.Receivers {
		if r.Name == "" || r.Platform == "" {
			return refuse("a receiver has no name or no platform")
		}
		if len(r.Replicas) == 0 || len(r.Endpoints) == 0 {
			return refuse("receiver %s names no replica or no endpoint", r.Name)
		}
		ids := make([]string, 0, len(r.Replicas))
		for _, replica := range r.Replicas {
			switch {
			case replica.ID == "" || slices.Contains(ids, replica.ID):
				return refuse("receiver %s has a replica with no id or a repeated id %q", r.Name, replica.ID)
			case !replica.Copies:
				return refuse("receiver %s replica %s does not copy CI deliveries", r.Name, replica.ID)
			case replica.Terminating:
				return refuse("receiver %s replica %s is terminating", r.Name, replica.ID)
			}
			ids = append(ids, replica.ID)
		}
		for _, endpoint := range r.Endpoints {
			if !slices.Contains(ids, endpoint) {
				return refuse("receiver %s routes to %s, which is none of its replicas", r.Name, endpoint)
			}
		}
	}
	return nil
}

// DecodeCILaneControl decodes a lane control payload and validates it (Validate).
func DecodeCILaneControl(payload []byte) (CILaneControl, error) {
	var c CILaneControl
	if err := json.Unmarshal(payload, &c); err != nil {
		return CILaneControl{}, fmt.Errorf("%w: decode: %w", ErrLaneControl, err)
	}
	if c.Kind != GithubLaneControlKind {
		return CILaneControl{}, fmt.Errorf("%w: kind %q is not %s", ErrLaneControl, c.Kind, GithubLaneControlKind)
	}
	return c, c.Validate()
}

// GithubLaneControlEnvelope is the envelope of c on CILaneControlSubject: source
// CILaneControlSource, its message id (MessageID) as its source event id and dedupe key, and its
// canonical JSON as its payload.
func GithubLaneControlEnvelope(c CILaneControl) (Envelope, error) {
	canonical, err := c.Canonical()
	if err != nil {
		return Envelope{}, err
	}
	id := c.MessageID()
	return Envelope{
		Source:         CILaneControlSource,
		SourceEventID:  id,
		Topic:          CILaneControlSubject(),
		DedupeKey:      id,
		IssuedAt:       NowMillis(),
		PayloadSummary: OneLineSummary(fmt.Sprintf("ci lane %s, generation %d (%s)", c.Op, c.Generation, c.ID)),
		Payload:        string(canonical),
	}, nil
}
