package nativeclient

import (
	"encoding/json"
	"slices"
	"strings"
)

func mailModeAllowed(payload string, capabilities []string) bool {
	var top map[string]json.RawMessage
	if json.Unmarshal([]byte(payload), &top) != nil {
		return true
	}
	raw, has := top["delivery"]
	if !has {
		return true
	}
	unambiguous := func(fields map[string]json.RawMessage, exact string) bool {
		for key := range fields {
			if key != exact && strings.EqualFold(key, exact) {
				return false
			}
		}
		return true
	}
	var delivery map[string]json.RawMessage
	if !unambiguous(top, "delivery") || json.Unmarshal(raw, &delivery) != nil {
		return false
	}
	var mode string
	if !unambiguous(delivery, "mode") || json.Unmarshal(delivery["mode"], &mode) != nil {
		return false
	}
	return (mode == "aside" || mode == "btw" || mode == "steer") && slices.Contains(capabilities, mode)
}
