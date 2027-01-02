package listenerwire

import (
	"encoding/json"
	"errors"
)

type ExpectsReply string

const (
	ExpectsReplyUnset    ExpectsReply = ""
	ExpectsReplyNone     ExpectsReply = "no-reply"
	ExpectsReplyOptional ExpectsReply = "optional"
	ExpectsReplyRequired ExpectsReply = "required"
)

const ExpectsReplyVocabulary = "false, optional, required"

const expectsReplyLegacyNone = "none"

// ErrExpectsReply is the refusal of an expects_reply outside its vocabulary. It names no value.
var ErrExpectsReply = errors.New("expects_reply must be one of: " + ExpectsReplyVocabulary)

func (e ExpectsReply) MarshalJSON() ([]byte, error) {
	switch e {
	case ExpectsReplyNone:
		return []byte("false"), nil
	case ExpectsReplyOptional:
		return []byte(`"optional"`), nil
	case ExpectsReplyRequired:
		return []byte(`"required"`), nil
	case ExpectsReplyUnset:
		return nil, errors.New("expects_reply is absent and must be omitted, not written")
	default:
		return nil, ErrExpectsReply
	}
}

func (e *ExpectsReply) UnmarshalJSON(raw []byte) error {
	parsed, err := ParseExpectsReply(raw)
	if err != nil {
		return err
	}
	*e = parsed
	return nil
}

func ParseExpectsReply(raw json.RawMessage) (ExpectsReply, error) {
	if len(raw) == 0 {
		return ExpectsReplyUnset, nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return ExpectsReplyUnset, ErrExpectsReply
	}
	switch read := value.(type) {
	case nil:
		return ExpectsReplyUnset, nil
	case bool:
		if !read {
			return ExpectsReplyNone, nil
		}
	case string:
		if read == expectsReplyLegacyNone {
			return ExpectsReplyNone, nil
		}
		switch ExpectsReply(read) {
		case ExpectsReplyOptional, ExpectsReplyRequired:
			return ExpectsReply(read), nil
		}
	}
	return ExpectsReplyUnset, ErrExpectsReply
}

func (e ExpectsReply) Validate() error {
	switch e {
	case ExpectsReplyUnset, ExpectsReplyNone, ExpectsReplyOptional, ExpectsReplyRequired:
		return nil
	}
	return ErrExpectsReply
}
