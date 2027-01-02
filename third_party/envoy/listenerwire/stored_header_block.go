package listenerwire

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
)

const (
	headerStatusLine                  = "NATS/1.0"
	headerLineEnd                     = "\r\n"
	headerBlockEnd                    = headerLineEnd + headerLineEnd
	headerKeySeparator                = ": "
	expectedLastSubjectSequenceHeader = "Nats-Expected-Last-Subject-Sequence"
)

var directGetHeaders = []string{"Nats-Stream", "Nats-Subject", "Nats-Sequence", "Nats-Time-Stamp"}

func directGetHeader(key string) bool {
	return slices.ContainsFunc(directGetHeaders, func(header string) bool { return strings.EqualFold(key, header) })
}

// HeaderLine is one line of a stored header block after its NATS/1.0 line: its key, and its value
// after the ": " that follows the key.
type HeaderLine struct {
	Key   string
	Value string
}

// ParseStoredHeaderBlock reads block, a header block as a stream stores it, into its lines. An empty
// block, which is that of a message with no header, has no lines. Any
// other block is refused unless it is a NATS/1.0 line and then "Key: value" lines up to its first
// empty line, with no byte after that empty line: each line ends in CRLF and holds no other CR or
// LF, each key is printable ASCII but a colon, and one space follows its colon, before a value that
// starts with neither a space nor a tab. nats-server writes a direct get's answer's four headers
// after the block it stores, past any empty line inside it, and nats.go's decoder stops at the
// first empty line, reads a bare LF as a line end and trims the spaces before a value, so each block
// this refuses is one that nats.go and the stream can read differently.
func ParseStoredHeaderBlock(block []byte) ([]HeaderLine, error) {
	if len(block) == 0 {
		return nil, nil
	}
	end := bytes.Index(block, []byte(headerBlockEnd))
	if end < 0 {
		return nil, fmt.Errorf("listenerwire: the header block %q holds no empty line", block)
	}
	if past := len(block) - end - len(headerBlockEnd); past != 0 {
		return nil, fmt.Errorf("listenerwire: the header block %q holds %d bytes past its first empty line", block, past)
	}
	rows := strings.Split(string(block[:end]), headerLineEnd)
	if rows[0] != headerStatusLine {
		return nil, fmt.Errorf("listenerwire: the header block opens with %q, not %s", rows[0], headerStatusLine)
	}
	lines := make([]HeaderLine, 0, len(rows)-1)
	for _, row := range rows[1:] {
		key, value, found := strings.Cut(row, headerKeySeparator)
		if !found || !headerKey(key) || strings.ContainsAny(value, "\r\n") || strings.HasPrefix(value, " ") || strings.HasPrefix(value, "\t") {
			return nil, fmt.Errorf("listenerwire: the header line %q is no %q line", row, "Key: value")
		}
		lines = append(lines, HeaderLine{Key: key, Value: value})
	}
	return lines, nil
}

func headerKey(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		if c := key[i]; c < '!' || c > '~' || c == ':' {
			return false
		}
	}
	return true
}

// CheckStoredHeaderBlock reads block as ParseStoredHeaderBlock does and refuses, beside its
// refusals, a block that holds any of Nats-Stream, Nats-Subject, Nats-Sequence and Nats-Time-Stamp
// (the headers of a direct get's answer, in any case), a key outside allowed, or a key more than
// once. It answers the header the block holds, each key with its one value, in which its caller
// checks the presence of its own key; an empty block answers an empty header.
func CheckStoredHeaderBlock(block []byte, allowed []string) (map[string][]string, error) {
	lines, err := ParseStoredHeaderBlock(block)
	if err != nil {
		return nil, err
	}
	header := make(map[string][]string, len(lines))
	for _, line := range lines {
		switch {
		case directGetHeader(line.Key):
			return nil, fmt.Errorf("listenerwire: the stored header block holds %s, a header of a direct get's answer", line.Key)
		case !slices.Contains(allowed, line.Key):
			return nil, fmt.Errorf("listenerwire: the stored header block holds %q, which is not among %q", line.Key, allowed)
		case header[line.Key] != nil:
			return nil, fmt.Errorf("listenerwire: the stored header block holds %s more than once", line.Key)
		}
		header[line.Key] = []string{line.Value}
	}
	return header, nil
}

// CheckOperatorEndKey refuses block unless it is the stored header block of a conditional write: it
// passes CheckStoredHeaderBlock with Nats-Expected-Last-Subject-Sequence the one allowed key, and
// holds that key with nonempty ASCII decimal digits whose value is at most 2^62-1, the highest
// sequence of a file store. Leading zeroes are allowed. It says nothing of who wrote: JetStream
// removes Nats-Request-Info before it stores any message.
func CheckOperatorEndKey(block []byte) error {
	header, err := CheckStoredHeaderBlock(block, []string{expectedLastSubjectSequenceHeader})
	if err != nil {
		return err
	}
	values := header[expectedLastSubjectSequenceHeader]
	if len(values) == 0 {
		return fmt.Errorf("listenerwire: the conditional write's header block holds no %s", expectedLastSubjectSequenceHeader)
	}
	value := values[0]
	if value == "" {
		return fmt.Errorf("listenerwire: the conditional write's %s is empty", expectedLastSubjectSequenceHeader)
	}
	const maxSequence = uint64(1<<62 - 1)
	var sequence uint64
	for i := range len(value) {
		digit := value[i]
		if digit < '0' || digit > '9' || sequence > (maxSequence-uint64(digit-'0'))/10 {
			return fmt.Errorf("listenerwire: the conditional write's %s %q is not a decimal sequence from 0 through %d", expectedLastSubjectSequenceHeader, value, maxSequence)
		}
		sequence = sequence*10 + uint64(digit-'0')
	}
	return nil
}
