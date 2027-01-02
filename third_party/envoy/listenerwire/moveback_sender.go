package listenerwire

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/textproto"
	"strings"
)

// moveBackRequestInfo is the header nats-server appends to the end of a request's header block
// when it carries the request across an import: the identity of the client that sent it.
const moveBackRequestInfo = "Nats-Request-Info"

// moveBackOperator is what a move-back request's Nats-Request-Info names for the operator entry of
// BROKER_NATS_SERVICES, the cohort move tool's credential: the CLIENTS account, a name tag under the
// entry's kind, a user equal to that name tag and no service import's account. A CLIENTS client's
// answer aimed at the subject reaches fan-out as a request too, under its own name tag.
const (
	moveBackAccount       = "CLIENTS"
	moveBackNameTagPrefix = "operator/"
)

// CheckMoveBackSender refuses a request on envoy.fanout.v1.moveback that the operator entry of
// BROKER_NATS_SERVICES did not send: h is its header block as nats.go decoded it, and rawHeaderLen
// the raw block's length, Msg.Size() less the subject, the reply and the payload. A nats.Header
// passes as h unconverted. nats.go keeps no raw block on a core subscription and stops decoding at
// the block's first empty line, while the server appends its own Nats-Request-Info at the block's
// end, so a block whose raw length is not the length nats.go would encode h in may hide that line
// behind a planted empty line, and is refused. So is a block with any key but one
// Nats-Request-Info, whose value names another account, a name tag outside operator/, a user
// other than that name tag or a service import's account, or does not decode: nats-server writes
// the name in the auth callout's answer as both the user and the name tag.
func CheckMoveBackSender(h map[string][]string, rawHeaderLen int) error {
	if canonical := canonicalHeaderLen(h); canonical != rawHeaderLen {
		return fmt.Errorf("listenerwire: the raw header block holds %d bytes, and its decoded headers encode in %d", rawHeaderLen, canonical)
	}
	for key := range h {
		if key != moveBackRequestInfo {
			return fmt.Errorf("listenerwire: a move-back request carries the header %q", key)
		}
	}
	values := h[moveBackRequestInfo]
	if len(values) != 1 {
		return fmt.Errorf("listenerwire: a move-back request carries %d %s lines, and the server appends one", len(values), moveBackRequestInfo)
	}
	var info struct {
		Account string `json:"acc"`
		Service string `json:"svc"`
		User    string `json:"user"`
		NameTag string `json:"name_tag"`
	}
	if err := json.Unmarshal([]byte(values[0]), &info); err != nil {
		return fmt.Errorf("listenerwire: the %s of a move-back request does not decode: %w", moveBackRequestInfo, err)
	}
	if info.Account != moveBackAccount || !strings.HasPrefix(info.NameTag, moveBackNameTagPrefix) || info.User != info.NameTag || info.Service != "" {
		return errors.New("listenerwire: a move-back request's sender is not the operator entry of BROKER_NATS_SERVICES")
	}
	return nil
}

// canonicalHeaderLen is the length nats.go encodes h in: its status line and closing empty line,
// and a "key: value" line for each value, trimmed, with its line end. An empty h encodes in none.
func canonicalHeaderLen(h map[string][]string) int {
	if len(h) == 0 {
		return 0
	}
	n := len("NATS/1.0\r\n") + len("\r\n")
	for key, values := range h {
		for _, value := range values {
			n += len(key) + len(": ") + len(textproto.TrimString(value)) + len("\r\n")
		}
	}
	return n
}
