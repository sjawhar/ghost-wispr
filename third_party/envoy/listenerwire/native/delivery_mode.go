package native

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// IsDeliveryMode reports whether value is one of the three delivery modes, which a message's delivery.mode
// names and a session's capabilities declare.
func IsDeliveryMode(value string) bool {
	return value == "aside" || value == "btw" || value == "steer"
}

// DeliveryMode reads how a message asks to be given to its session, from the member delivery.mode of its
// payload. It is empty for a payload that asks for nothing: one that is no JSON object or has no such member.
// A mode that cannot be read, or is none of the three, is an error, and so is a second member whose name differs
// in case alone, since another decoder could take that one.
func DeliveryMode(payload string) (string, error) {
	var top map[string]json.RawMessage
	if json.Unmarshal([]byte(payload), &top) != nil {
		return "", nil
	}
	raw, asks := top["delivery"]
	if !asks {
		return "", nil
	}
	if hasCaseVariant(top, "delivery") {
		return "", errors.New("delivery key has an ambiguous case-variant sibling")
	}
	var delivery map[string]json.RawMessage
	if err := json.Unmarshal(raw, &delivery); err != nil {
		return "", fmt.Errorf("delivery is present but not a JSON object: %w", err)
	}
	if hasCaseVariant(delivery, "mode") {
		return "", errors.New("delivery.mode key has an ambiguous case-variant sibling")
	}
	raw, asks = delivery["mode"]
	if !asks {
		return "", errors.New("delivery is present but has no mode")
	}
	var mode string
	if err := json.Unmarshal(raw, &mode); err != nil {
		return "", fmt.Errorf("delivery.mode is present but not a JSON string: %w", err)
	}
	if !IsDeliveryMode(mode) {
		return "", fmt.Errorf("delivery.mode %q is not a delivery mode", mode)
	}
	return mode, nil
}

func hasCaseVariant(members map[string]json.RawMessage, exact string) bool {
	for name := range members {
		if name != exact && strings.EqualFold(name, exact) {
			return true
		}
	}
	return false
}
