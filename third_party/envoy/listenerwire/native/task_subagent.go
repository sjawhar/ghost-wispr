package native

import (
	"encoding/base64"
	"strings"
	"unicode/utf8"
)

// TaskSubagentPrefix begins the address of a session's task subagent, subagent~<parent>~<child>,
// with the parent's session id in unpadded base64url.
const TaskSubagentPrefix = "subagent~"

// TaskSubagentOwner is the session whose task subagent address names, and false for an address that
// is no task subagent's.
func TaskSubagentOwner(address string) (string, bool) {
	rest, ok := strings.CutPrefix(address, TaskSubagentPrefix)
	if !ok {
		return "", false
	}
	encoded, child, ok := strings.Cut(rest, "~")
	if !ok || len(encoded) == 0 || len(encoded) > base64.RawURLEncoding.EncodedLen(255) || len(child) == 0 || len(child) > 128 {
		return "", false
	}
	for i := range len(child) {
		c := child[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return "", false
		}
	}
	parent, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || !utf8.Valid(parent) || base64.RawURLEncoding.EncodeToString(parent) != encoded || strings.HasPrefix(string(parent), TaskSubagentPrefix) {
		return "", false
	}
	return string(parent), true
}
