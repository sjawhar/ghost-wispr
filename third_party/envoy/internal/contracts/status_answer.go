package contracts

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// StatusListAnswer is the body of a repair or backfill answer of one status context (plan D7's need
// 5, D15, D17): the context's newest status GitHub gave, none where it gave none. The answer's
// CIRepair names the context (ObjectName) and the commit (HeadSHA); a status here carries neither
// Owner, Repo nor SHA.
type StatusListAnswer struct {
	Statuses []StatusObservation
}

// StatusListEntry holds the fields the status readers publish. A nil field is absent; a non-nil
// Description or TargetURL that points to nil is JSON null, as the GraphQL reader answers it.
// Fields follow JSON member-name order so the answer's bytes are stable.
type StatusListEntry struct {
	AvatarURL   *string  `json:"avatar_url,omitempty"`
	Context     *string  `json:"context,omitempty"`
	CreatedAt   *string  `json:"created_at,omitempty"`
	Description **string `json:"description,omitempty"`
	ID          *int64   `json:"id,omitempty"`
	NodeID      *string  `json:"node_id,omitempty"`
	Required    *bool    `json:"required,omitempty"`
	State       *string  `json:"state,omitempty"`
	TargetURL   **string `json:"target_url,omitempty"`
	UpdatedAt   *string  `json:"updated_at,omitempty"`
	URL         *string  `json:"url,omitempty"`
}

type statusListBody struct {
	Statuses []StatusListEntry `json:"statuses"`
}

// StatusListAnswerBody is the JSON body of a status answer. A nil list is an empty statuses array.
func StatusListAnswerBody(statuses []StatusListEntry) json.RawMessage {
	if statuses == nil {
		statuses = []StatusListEntry{}
	}
	body, _ := json.Marshal(statusListBody{Statuses: statuses})
	return body
}

// DecodeStatusListAnswer reads a status answer's body (StatusListAnswerBody). Each status maps as
// a delivery's does (GithubStatusEventObservation): every state, each text capped, a context past
// the cap kept as its digest, and no creator. A status with no context, no state or no created_at is
// an error.
func DecodeStatusListAnswer(body json.RawMessage) (StatusListAnswer, error) {
	var decoded struct {
		Statuses *[]map[string]any `json:"statuses"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return StatusListAnswer{}, fmt.Errorf("decode a status list answer: %w", DecodeFault(err))
	}
	if decoded.Statuses == nil {
		return StatusListAnswer{}, errors.New("decode a status list answer: it holds no statuses member")
	}
	answer := StatusListAnswer{Statuses: make([]StatusObservation, 0, len(*decoded.Statuses))}
	for i, status := range *decoded.Statuses {
		observation := StatusObservation{
			ID:          nestedNumberString(status, "id"),
			Context:     checkName(stringValue(status["context"])),
			State:       strings.ToLower(stringValue(status["state"])),
			CreatedAt:   truncateWithEllipsis(stringValue(status["created_at"]), maxEnvelopeTextRunes),
			URL:         truncateWithEllipsis(stringValue(status["target_url"]), maxEnvelopeTextRunes),
			Description: truncateWithEllipsis(stringValue(status["description"]), maxEnvelopeTextRunes),
		}
		if observation.Context == "" || observation.State == "" || observation.CreatedAt == "" {
			return StatusListAnswer{}, fmt.Errorf("decode a status list answer: status %d names no context, state or created_at", i)
		}
		answer.Statuses = append(answer.Statuses, observation)
	}
	return answer, nil
}
