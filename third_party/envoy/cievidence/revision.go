package cievidence

import (
	"bytes"
	"compress/flate"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const revisionKind = "ci-revision"

const DecodedRevisionBytes = 16 << 20

const revisionCompression = 6

var revisionWriters sync.Pool

type bufferSink struct {
	buf *bytes.Buffer
}

func (s *bufferSink) Write(p []byte) (int, error) {
	return s.buf.Write(p)
}

type revisionWriter struct {
	sink   *bufferSink
	writer *flate.Writer
}

type Revision struct {
	Seq         uint64 `json:"seq"`
	LowestSeq   uint64 `json:"lowest_seq"`
	Settled     bool   `json:"settled"`
	Complete    bool   `json:"complete"`
	AnswersRead bool   `json:"answers_read"`
	Record      Record `json:"record"`
}

type revisionText struct {
	Kind string `json:"kind"`
	Revision
}

func (r Revision) Head() Head { return r.Record.Head }

func (r Revision) Covers(head Head, seq uint64) bool {
	return r.Head() == head && r.LowestSeq <= seq && seq <= r.Seq
}

func (r Revision) problem() string {
	switch {
	case r.Seq == 0:
		return "its sequence is 0"
	case r.LowestSeq == 0 || r.LowestSeq > r.Seq:
		return fmt.Sprintf("its covered range %d to %d is no range of record changes", r.LowestSeq, r.Seq)
	}
	return r.Record.problem()
}

func EncodeRevision(r Revision) ([]byte, error) {
	if reason := r.problem(); reason != "" {
		return nil, fmt.Errorf("cievidence: the revision %d of %s: %s", r.Seq, r.Head(), reason)
	}
	text, err := json.Marshal(revisionText{Kind: revisionKind, Revision: r})
	if err != nil {
		return nil, err
	}
	if len(text) > DecodedRevisionBytes {
		return nil, fmt.Errorf("cievidence: the revision %d of %s: its JSON is %d bytes, above %d", r.Seq, r.Head(), len(text), DecodedRevisionBytes)
	}
	var compressed bytes.Buffer
	pooled, _ := revisionWriters.Get().(*revisionWriter)
	if pooled == nil {
		sink := &bufferSink{buf: &compressed}
		writer, err := flate.NewWriter(sink, revisionCompression)
		if err != nil {
			return nil, err
		}
		pooled = &revisionWriter{sink: sink, writer: writer}
	} else {
		pooled.sink.buf = &compressed
		pooled.writer.Reset(pooled.sink)
	}
	defer func() {
		pooled.sink.buf = nil
		revisionWriters.Put(pooled)
	}()
	if _, err := pooled.writer.Write(text); err != nil {
		return nil, err
	}
	if err := pooled.writer.Close(); err != nil {
		return nil, err
	}
	return compressed.Bytes(), nil
}

type NotARevisionError struct {
	Subject string
	Reason  string
}

func (e *NotARevisionError) Error() string {
	return fmt.Sprintf("cievidence: the message on %s is no revision of its head: %s", e.Subject, e.Reason)
}

func DecodeRevision(subject string, data []byte) (Revision, error) {
	refuse := func(format string, args ...any) (Revision, error) {
		return Revision{}, &NotARevisionError{Subject: subject, Reason: fmt.Sprintf(format, args...)}
	}
	plain, reason := inflateRevision(data)
	if reason != "" {
		return refuse("%s", reason)
	}
	text, textErr := decodeRevisionText(plain)
	var (
		problem      string
		own          string
		canonical    []byte
		canonicalErr error
	)
	if textErr == nil && text.Kind == revisionKind {
		problem = text.problem()
		if problem == "" {
			own = HeadSubject(text.Head())
			if own == subject {
				canonical, canonicalErr = json.Marshal(text)
				if canonicalErr == nil && bytes.Equal(canonical, plain) {
					return text.Revision, nil
				}
			}
		}
	}
	given, repeated, err := decodeUniqueJSON(plain)
	if err != nil {
		return refuse("it is not one JSON value: %v", err)
	}
	if repeated != "" {
		return refuse("its member %s is repeated", repeated)
	}
	if _, ok := given.(map[string]any); !ok {
		return refuse("it is not a JSON object")
	}
	if textErr != nil {
		return refuse("%v", textErr)
	}
	if text.Kind != revisionKind {
		return refuse("its kind is %q, not %q", text.Kind, revisionKind)
	}
	if problem != "" {
		return refuse("%s", problem)
	}
	if canonical == nil && canonicalErr == nil {
		canonical, canonicalErr = json.Marshal(text)
	}
	if canonicalErr != nil {
		return refuse("%v", canonicalErr)
	}
	var want any
	if err := json.Unmarshal(canonical, &want); err != nil {
		return refuse("%v", err)
	}
	if member := firstDifference("", given, want); member != "" {
		return refuse("its member %s is not as the contract writes it", member)
	}
	if own != subject {
		return refuse("it is a revision of %s, whose subject is %s", text.Head(), own)
	}
	return text.Revision, nil
}

func inflateRevision(data []byte) ([]byte, string) {
	compressed := bytes.NewReader(data)
	plain, err := io.ReadAll(io.LimitReader(flate.NewReader(compressed), DecodedRevisionBytes+1))
	switch {
	case err != nil:
		return nil, fmt.Sprintf("it does not decompress: %v", err)
	case len(plain) > DecodedRevisionBytes:
		return nil, fmt.Sprintf("it decompresses to more than %d bytes", DecodedRevisionBytes)
	case compressed.Len() > 0:
		return nil, fmt.Sprintf("it holds bytes after the end of its compressed stream (%d)", compressed.Len())
	}
	return plain, ""
}

const maxRevisionJSONDepth = 10000

type revisionJSONPath struct {
	parent *revisionJSONPath
	name   string
	index  int
}

func (path *revisionJSONPath) writeTo(dst *strings.Builder) {
	if path == nil {
		return
	}
	path.parent.writeTo(dst)
	if path.index < 0 {
		dst.WriteByte('.')
		dst.WriteString(path.name)
	} else {
		var index [20]byte
		dst.WriteByte('[')
		dst.Write(strconv.AppendInt(index[:0], int64(path.index), 10))
		dst.WriteByte(']')
	}
}

func decodeUniqueJSON(data []byte) (value any, repeated string, err error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	value, repeated, err = decodeUniqueJSONValue(decoder, nil, 0)
	if err != nil || repeated != "" {
		return nil, repeated, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("more than one JSON value")
		}
		return nil, "", err
	}
	return value, "", nil
}

func decodeUniqueJSONValue(decoder *json.Decoder, path *revisionJSONPath, depth int) (any, string, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, "", err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return token, "", nil
	}
	if depth >= maxRevisionJSONDepth {
		return nil, "", fmt.Errorf("exceeded max depth")
	}
	switch delim {
	case '{':
		object := map[string]any{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, "", err
			}
			name, ok := keyToken.(string)
			if !ok {
				return nil, "", fmt.Errorf("expected object member name, got %T", keyToken)
			}
			member := revisionJSONPath{parent: path, name: name, index: -1}
			if _, exists := object[name]; exists {
				var repeated strings.Builder
				member.writeTo(&repeated)
				return nil, repeated.String(), nil
			}
			value, repeated, err := decodeUniqueJSONValue(decoder, &member, depth+1)
			if err != nil || repeated != "" {
				return nil, repeated, err
			}
			object[name] = value
		}
		end, err := decoder.Token()
		if err != nil {
			return nil, "", err
		}
		if end != json.Delim('}') {
			return nil, "", fmt.Errorf("expected closing brace, got %v", end)
		}
		return object, "", nil
	case '[':
		items := []any{}
		for decoder.More() {
			element := revisionJSONPath{parent: path, index: len(items)}
			value, repeated, err := decodeUniqueJSONValue(decoder, &element, depth+1)
			if err != nil || repeated != "" {
				return nil, repeated, err
			}
			items = append(items, value)
		}
		end, err := decoder.Token()
		if err != nil {
			return nil, "", err
		}
		if end != json.Delim(']') {
			return nil, "", fmt.Errorf("expected closing bracket, got %v", end)
		}
		return items, "", nil
	default:
		return nil, "", fmt.Errorf("unexpected delimiter %q", delim)
	}
}

func decodeRevisionText(data []byte) (revisionText, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var text revisionText
	err := decoder.Decode(&text)
	return text, err
}

func firstDifference(path string, given, want any) string {
	switch want := want.(type) {
	case map[string]any:
		given, ok := given.(map[string]any)
		if !ok {
			return orRoot(path)
		}
		for _, name := range slices.Sorted(maps.Keys(want)) {
			value, ok := given[name]
			if !ok {
				return path + "." + name
			}
			if difference := firstDifference(path+"."+name, value, want[name]); difference != "" {
				return difference
			}
		}
		if len(given) > len(want) {
			for _, name := range slices.Sorted(maps.Keys(given)) {
				if _, ok := want[name]; !ok {
					return path + "." + name
				}
			}
		}
		return ""
	case []any:
		given, ok := given.([]any)
		if !ok || len(given) != len(want) {
			return orRoot(path)
		}
		for i := range want {
			if difference := firstDifference(fmt.Sprintf("%s[%d]", path, i), given[i], want[i]); difference != "" {
				return difference
			}
		}
		return ""
	default:
		if given != want {
			return orRoot(path)
		}
		return ""
	}
}

func orRoot(path string) string {
	if path == "" {
		return "."
	}
	return path
}
