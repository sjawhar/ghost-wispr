package listenerwire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// SendsResolveForm is a request of the resolve endpoint in the one form that its read_only names.
type SendsResolveForm struct {
	Act  *SendsResolveRequest
	Read *SendsResolveReadRequest
	Move *SendsResolveMoveRequest
}

// DecodeSendsResolveForm reads a request of the resolve endpoint in the form that its read_only
// names. A body that names no form is refused as a request to act, whose read_only is false.
func DecodeSendsResolveForm(raw []byte) (SendsResolveForm, error) {
	var mark struct {
		ReadOnly any `json:"read_only"`
	}
	_ = json.Unmarshal(raw, &mark)
	switch mark.ReadOnly {
	case ResolveReadSend:
		read, err := DecodeSendsResolveReadRequest(raw)
		return SendsResolveForm{Read: &read}, err
	case ResolveReadLiveMove, ResolveReadStoppedMove, ResolveReadStoppedMoveRegistration:
		move, err := DecodeSendsResolveMoveRequest(raw)
		return SendsResolveForm{Move: &move}, err
	}
	act, err := DecodeSendsResolveRequest(raw)
	return SendsResolveForm{Act: &act}, err
}

// DispatchRequestNames is what a request to an endpoint for Dispatch names, each part empty where the
// body holds none that reads. Acts is whether it asks the resolve endpoint to act.
type DispatchRequestNames struct {
	RequestID string
	SessionID string
	Asker     string
	Acts      bool
}

// ReadDispatchRequestNames reads the names of any body, so that a request which its endpoint refuses,
// or never decodes, is still answered under its id and logged by its session and asker.
func ReadDispatchRequestNames(raw []byte) DispatchRequestNames {
	var body struct {
		RequestID any `json:"request_id"`
		SessionID any `json:"session_id"`
		Asker     any `json:"asker"`
		ReadOnly  any `json:"read_only"`
	}
	_ = json.Unmarshal(raw, &body)
	names := DispatchRequestNames{Acts: body.ReadOnly == false}
	if id, _ := body.RequestID.(string); dispatchRequestIDPattern.MatchString(id) {
		names.RequestID = id
	}
	names.SessionID, _ = body.SessionID.(string)
	asker, _ := body.Asker.(map[string]any)
	if kind := asker["kind"]; kind == UnfollowAskerPerson || kind == UnfollowAskerSession {
		names.Asker = kind.(string)
	}
	return names
}

// NoLoginForPost is the reason of a send to a session of which no login gives it the post. The listener and Dispatch both
// answer it in these words.
const NoLoginForPost = "not sent: no login of this session names a project that gives it this post"

type bodyKind uint8

const (
	bodyObject bodyKind = iota + 1
	bodyUnion
	bodyArray
	bodyString
	bodyInteger
	bodyBoolean
	bodyWord
	bodyEnvelope
)

type bodyShape struct {
	kind     bodyKind
	null     bool
	closed   bool
	required []string
	fields   map[string]bodyShape
	tag      string
	arms     []bodyShape
	items    *bodyShape
	words    []string
	pattern  *regexp.Regexp
	least    int64
	most     int
}

// A refusal says where the body is wrong and how, and quotes no value of it: the listener logs the
// refusal, and a body can hold a message.
func decodeBody[T any](what string, shape bodyShape, raw []byte) (T, error) {
	var body, none T
	if err := shape.check("the body", raw); err != nil {
		return none, fmt.Errorf("%s: %w", what, err)
	}
	if json.Unmarshal(raw, &body) != nil {
		return none, fmt.Errorf("%s: the body does not decode", what)
	}
	return body, nil
}

func (s bodyShape) check(at string, raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if string(raw) == "null" {
		if s.null {
			return nil
		}
		return fmt.Errorf("%s is null", at)
	}
	switch s.kind {
	case bodyObject, bodyUnion:
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return fmt.Errorf("%s is not a JSON object", at)
		}
		return s.checkFields(at, fields)
	case bodyArray:
		var values []json.RawMessage
		if json.Unmarshal(raw, &values) != nil {
			return fmt.Errorf("%s is not a list", at)
		}
		if int64(len(values)) < s.least || (s.most > 0 && len(values) > s.most) {
			return fmt.Errorf("%s holds %d items", at, len(values))
		}
		for i, value := range values {
			if err := s.items.check(at+"["+strconv.Itoa(i)+"]", value); err != nil {
				return err
			}
		}
	case bodyString:
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return fmt.Errorf("%s is not a string", at)
		}
		if int64(len(value)) < s.least || (s.pattern != nil && !s.pattern.MatchString(value)) {
			return fmt.Errorf("%s is empty or holds what it may not", at)
		}
	case bodyInteger:
		value, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil || value < s.least {
			return fmt.Errorf("%s is not a whole number of at least %d", at, s.least)
		}
	case bodyBoolean:
		if string(raw) != "true" && string(raw) != "false" {
			return fmt.Errorf("%s is not true or false", at)
		}
	case bodyWord:
		if !slices.Contains(s.words, wordText(raw)) {
			return fmt.Errorf("%s is not one of %v", at, s.words)
		}
	case bodyEnvelope:
		if _, err := DecodeEnvelope(raw); err != nil {
			return fmt.Errorf("%s does not decode as a message", at)
		}
	}
	return nil
}

func (s bodyShape) checkFields(at string, fields map[string]json.RawMessage) error {
	if s.kind == bodyUnion {
		word := wordText(fields[s.tag])
		for _, arm := range s.arms {
			if slices.Contains(arm.fields[s.tag].words, word) {
				return arm.checkFields(at, fields)
			}
		}
		return fmt.Errorf("%s has a %s that names no form", at, s.tag)
	}
	for _, key := range s.required {
		if _, held := fields[key]; !held {
			return fmt.Errorf("%s has no %s", at, key)
		}
	}
	for key, value := range fields {
		field, known := s.fields[key]
		if !known {
			if s.closed {
				return fmt.Errorf("%s has an unknown field %q", at, key)
			}
			// encoding/json reads a name without regard to case, so this value would take the checked one's place.
			for name := range s.fields {
				if strings.EqualFold(name, key) {
					return fmt.Errorf("%s has a field %q, which reads as %s", at, key, name)
				}
			}
			continue
		}
		if err := field.check(key, value); err != nil {
			return err
		}
	}
	return nil
}

func wordText(raw json.RawMessage) string {
	var word string
	if json.Unmarshal(raw, &word) != nil {
		return string(bytes.TrimSpace(raw))
	}
	return strconv.Quote(word)
}
