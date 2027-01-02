package native

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type recordReader struct {
	what          string
	fields        map[string]json.RawMessage
	err           *error
	ignoreUnknown bool
}

func readRecord(what string, raw []byte, maxBytes int) *recordReader {
	r := &recordReader{what: what, err: new(error)}
	if maxBytes > 0 && len(raw) > maxBytes {
		r.fail("an encoding of %d bytes, past %d", len(raw), maxBytes)
		return r
	}
	if err := checkJSONText(raw); err != nil {
		r.fail("%v", err)
		return r
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&r.fields); err != nil {
		r.fail("not a JSON object: %v", err)
		return r
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		r.fail("more than one JSON value")
	}
	if r.fields == nil {
		r.fail("not a JSON object")
	}
	return r
}

func (r *recordReader) object(what string, value json.RawMessage) *recordReader {
	sub := &recordReader{what: r.what + " " + what, err: r.err, ignoreUnknown: r.ignoreUnknown}
	if err := json.Unmarshal(value, &sub.fields); err != nil || sub.fields == nil {
		sub.fail("not a JSON object")
	}
	return sub
}

func (r *recordReader) apart() *recordReader {
	return &recordReader{what: r.what, fields: r.fields, err: new(error), ignoreUnknown: r.ignoreUnknown}
}

func (r *recordReader) refuseRepeatedMember(raw []byte, apart ...string) {
	if r.failed() != nil {
		return
	}
	named := map[string]bool{}
	for _, member := range jsonMembers(raw) {
		name, found := member.name, named[member.name]
		if !found && !slices.Contains(apart, name) {
			name, found = member.repeated, member.repeats
		}
		if found {
			r.fail("repeated member %s", name)
			return
		}
		named[member.name] = true
	}
}

func (r *recordReader) failed() error {
	return *r.err
}

func (r *recordReader) fail(format string, args ...any) {
	if *r.err == nil {
		*r.err = fmt.Errorf("native: %s: %s", r.what, fmt.Sprintf(format, args...))
	}
}

func (r *recordReader) keys(required []string, optional ...string) {
	var unknown string
	found := false
	for key := range r.fields {
		if !slices.Contains(required, key) && !slices.Contains(optional, key) && (!found || key < unknown) {
			unknown, found = key, true
		}
	}
	if found && !r.ignoreUnknown {
		r.fail("unknown field %s", unknown)
	}
	r.required(required...)
}

func (r *recordReader) required(keys ...string) {
	for _, key := range keys {
		if !r.has(key) {
			r.fail("missing field %s", key)
		}
	}
}

func (r *recordReader) has(key string) bool {
	_, ok := r.fields[key]
	return ok
}

func (r *recordReader) form(what string, forms ...string) string {
	var present []string
	for _, form := range forms {
		if r.has(form) {
			present = append(present, form)
		}
	}
	switch len(present) {
	case 1:
		return present[0]
	case 0:
		r.fail("%s of no form", what)
	default:
		r.fail("%s of more than one form", what)
	}
	return ""
}

func (r *recordReader) decode(key string, v any, what string) bool {
	if r.failed() != nil {
		return false
	}
	if isJSONNull(r.fields[key]) || json.Unmarshal(r.fields[key], v) != nil {
		r.fail("%s is not %s", key, what)
		return false
	}
	return true
}

func (r *recordReader) protocol(version int) {
	var got int
	if r.decode("protocol", &got, "a protocol version") && got != version {
		r.fail("unknown protocol version %d", got)
	}
}

func (r *recordReader) version(version uint64) {
	if v := r.integer("v", JSONSequenceMax); r.failed() == nil && v != version {
		r.fail("unknown version %d", v)
	}
}

func (r *recordReader) text(key string, max int, nonEmpty bool) string {
	var value string
	if !r.decode(key, &value, "a string") {
		return ""
	}
	switch {
	case strings.ContainsFunc(value, unicode.IsControl):
		r.fail("%s holds a control character", key)
	case len(value) > max:
		r.fail("%s is longer than %d bytes", key, max)
	case nonEmpty && value == "":
		r.fail("%s is empty", key)
	}
	return value
}

func (r *recordReader) word(key string, words []string) string {
	return oneOf(r, key, words)
}

func (r *recordReader) matching(key string, valid func(string) bool, what string) string {
	var value string
	if r.decode(key, &value, what) && !valid(value) {
		r.fail("%s is not %s", key, what)
	}
	return value
}

func (r *recordReader) visibleText(key string, max int, what string) string {
	return r.matching(key, func(value string) bool { return len(value) <= max && visibleASCII.MatchString(value) }, what)
}

func (r *recordReader) streamIdentity(key string) string {
	return r.matching(key, ValidStreamID, "a stream identity")
}

func (r *recordReader) session(key string) string {
	return r.matching(key, ValidNativeSessionID, "a session id of the native path")
}

func (r *recordReader) integer(key string, max uint64) uint64 {
	if r.failed() != nil {
		return 0
	}
	value, ok := wholeNumber(r.fields[key], max)
	if !ok {
		r.fail("%s is not a whole number from 0 to %d", key, max)
	}
	return value
}

func (r *recordReader) boolean(key string) bool {
	var value bool
	r.decode(key, &value, "true or false")
	return value
}

func (r *recordReader) time(key string) time.Time {
	var value string
	if !r.decode(key, &value, "a time") {
		return time.Time{}
	}
	t, err := parseCanonicalTime(value)
	if err != nil || t.IsZero() {
		r.fail("%s is not a canonical RFC 3339 time in UTC other than the zero time", key)
	}
	return t
}

func (r *recordReader) array(key string) []json.RawMessage {
	var values []json.RawMessage
	r.decode(key, &values, "a list")
	return values
}

func canonicalTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseCanonicalTime(text string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, err
	}
	if canonicalTime(t) != text {
		return time.Time{}, fmt.Errorf("native: %q is not the canonical text of its time", text)
	}
	return t.UTC(), nil
}

func encodeRecord(v any, texts ...string) ([]byte, error) {
	for _, text := range texts {
		if !utf8.ValidString(text) {
			return nil, fmt.Errorf("native: a record field is not UTF-8: %q", text)
		}
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
