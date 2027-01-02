package contracts

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sjawhar/envoy/listenerwire"
)

// DecodeFault is the error of a JSON decode without the text that was read, for a caller that logs
// it: the listener's log holds no message's text, and a decoder quotes the number, the character,
// the escape or the time it stopped at. The fault keeps what was wrong and, where the decoder says
// so, at which byte. Of any other error it keeps only an envelope's own refusals, which name no
// value.
func DecodeFault(err error) error {
	if malformed, ok := errors.AsType[*json.SyntaxError](err); ok {
		return fmt.Errorf("the JSON is malformed at byte %d", malformed.Offset)
	}
	if mistyped, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		kind, _, _ := strings.Cut(mistyped.Value, " ")
		return fmt.Errorf("the JSON %s at byte %d is no %s", kind, mistyped.Offset, mistyped.Type)
	}
	for _, refusal := range []error{listenerwire.ErrExpectsReply, listenerwire.ErrEnvelopeFormat} {
		if errors.Is(err, refusal) {
			return refusal
		}
	}
	return errors.New("the JSON holds a value that its field does not take")
}
