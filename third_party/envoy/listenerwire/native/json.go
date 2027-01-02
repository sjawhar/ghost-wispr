package native

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"
)

const notWrittenText = "not the one text of what it holds"

func checkJSONText(raw []byte) error {
	if !utf8.Valid(raw) {
		return errors.New("not UTF-8")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		unit, ok := escapedUnit(raw, i)
		switch {
		case !ok:
			i++
		case unit >= 0xd800 && unit <= 0xdbff:
			if low, ok := escapedUnit(raw, i+6); !ok || low < 0xdc00 || low > 0xdfff {
				return errors.New("an escaped lone surrogate")
			}
			i += 11
		case unit >= 0xdc00 && unit <= 0xdfff:
			return errors.New("an escaped lone surrogate")
		default:
			i += 5
		}
	}
	return nil
}

func escapedUnit(raw []byte, at int) (rune, bool) {
	if at+6 > len(raw) || raw[at] != '\\' || raw[at+1] != 'u' {
		return 0, false
	}
	var unit rune
	for _, c := range raw[at+2 : at+6] {
		switch {
		case '0' <= c && c <= '9':
			unit = unit<<4 | rune(c-'0')
		case 'a' <= c && c <= 'f':
			unit = unit<<4 | rune(c-'a'+10)
		case 'A' <= c && c <= 'F':
			unit = unit<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return unit, true
}

func skipJSONSpace(raw []byte, i int) int {
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
		i++
	}
	return i
}

func jsonStringEnd(raw []byte, i int) int {
	for i++; raw[i] != '"'; i++ {
		if raw[i] == '\\' {
			i++
		}
	}
	return i + 1
}

func jsonName(raw []byte) string {
	var name string
	_ = json.Unmarshal(raw, &name)
	return name
}

func scanJSONValue(raw []byte, i int) (end int, repeated string, found bool) {
	switch raw[i] {
	case '"':
		return jsonStringEnd(raw, i), "", false
	case '{', '[':
	default:
		for i < len(raw) && strings.IndexByte(",]} \t\n\r", raw[i]) < 0 {
			i++
		}
		return i, "", false
	}
	object := raw[i] == '{'
	closing := byte(']')
	if object {
		closing = '}'
	}
	names := map[string]bool{}
	i = skipJSONSpace(raw, i+1)
	if raw[i] == closing {
		return i + 1, "", false
	}
	for {
		if object {
			nameEnd := jsonStringEnd(raw, i)
			name := jsonName(raw[i:nameEnd])
			if names[name] && !found {
				repeated, found = name, true
			}
			names[name] = true
			i = skipJSONSpace(raw, skipJSONSpace(raw, nameEnd)+1)
		}
		valueEnd, inner, innerFound := scanJSONValue(raw, i)
		if innerFound && !found {
			repeated, found = inner, true
		}
		i = skipJSONSpace(raw, valueEnd)
		if raw[i] == closing {
			return i + 1, repeated, found
		}
		i = skipJSONSpace(raw, i+1)
	}
}

type jsonMember struct {
	name string
	// repeated names a member that the value holds twice, where repeats is true.
	repeated string
	repeats  bool
}

func jsonMembers(raw []byte) []jsonMember {
	var members []jsonMember
	i := skipJSONSpace(raw, skipJSONSpace(raw, 0)+1)
	if raw[i] == '}' {
		return members
	}
	for {
		nameEnd := jsonStringEnd(raw, i)
		name := jsonName(raw[i:nameEnd])
		start := skipJSONSpace(raw, skipJSONSpace(raw, nameEnd)+1)
		end, repeated, repeats := scanJSONValue(raw, start)
		members = append(members, jsonMember{name: name, repeated: repeated, repeats: repeats})
		i = skipJSONSpace(raw, end)
		if raw[i] == '}' {
			return members
		}
		i = skipJSONSpace(raw, i+1)
	}
}

func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

func wholeNumber(raw json.RawMessage, max uint64) (uint64, bool) {
	var number uint64
	if isJSONNull(raw) || json.Unmarshal(raw, &number) != nil || number > max {
		return 0, false
	}
	return number, true
}

func appendJSONString(dst []byte, s string) []byte {
	const hexDigits = "0123456789abcdef"
	dst = append(dst, '"')
	for i := range len(s) {
		switch c := s[i]; c {
		case '"', '\\':
			dst = append(dst, '\\', c)
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			if c < 0x20 {
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			} else {
				dst = append(dst, c)
			}
		}
	}
	return append(dst, '"')
}

type markObject struct {
	out []byte
}

func newMarkObject() *markObject {
	return &markObject{out: []byte{'{'}}
}

func (o *markObject) key(name string) *markObject {
	if len(o.out) > 1 {
		o.out = append(o.out, ',')
	}
	o.out = append(appendJSONString(o.out, name), ':')
	return o
}

func (o *markObject) text(name, value string) *markObject {
	o.key(name).out = appendJSONString(o.out, value)
	return o
}

func (o *markObject) number(name string, value uint64) *markObject {
	o.key(name).out = strconv.AppendUint(o.out, value, 10)
	return o
}

func (o *markObject) boolean(name string, value bool) *markObject {
	o.key(name).out = strconv.AppendBool(o.out, value)
	return o
}

func (o *markObject) raw(name string, value []byte) *markObject {
	o.key(name).out = append(o.out, value...)
	return o
}

func (o *markObject) bytes() []byte {
	return append(o.out, '}')
}

func markList[T any](items []T, write func(T) []byte) []byte {
	out := []byte{'['}
	for i, item := range items {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, write(item)...)
	}
	return append(out, ']')
}

func checked[T any](out []byte, decode func([]byte) (T, error)) ([]byte, error) {
	if _, err := decode(out); err != nil {
		return nil, err
	}
	return out, nil
}
