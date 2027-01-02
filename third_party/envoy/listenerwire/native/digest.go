package native

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"strconv"
	"unicode/utf8"
)

var errInvalidUTF8 = errors.New("native: a digest input is not valid UTF-8")

type digestWriter struct {
	hash hash.Hash
	err  error
}

func newDigestWriter(tag string) *digestWriter {
	w := &digestWriter{hash: sha256.New()}
	w.text(tag)
	return w
}

func (w *digestWriter) length(n int) {
	w.seq(uint64(n))
}

func (w *digestWriter) text(s string) {
	if !utf8.ValidString(s) {
		w.err = errInvalidUTF8
	}
	w.length(len(s))
	w.hash.Write([]byte(s))
}

func (w *digestWriter) raw(b []byte) {
	w.length(len(b))
	w.hash.Write(b)
}

func (w *digestWriter) seq(v uint64) {
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], v)
	w.hash.Write(encoded[:])
}

func (w *digestWriter) kind(k byte) {
	w.hash.Write([]byte{k})
}

func (w *digestWriter) sum() ([32]byte, error) {
	var out [32]byte
	if w.err != nil {
		return out, w.err
	}
	w.hash.Sum(out[:0])
	return out, nil
}

func (w *digestWriter) hexSum() (string, error) {
	sum, err := w.sum()
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(sum[:]), nil
}

func plainDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

type PublicationID struct {
	Kind PublicationIDKind
	Text string
}

func MsgIDPublicationID(msgID string) PublicationID {
	return PublicationID{Kind: PublicationIDKindMsgID, Text: msgID}
}

func PositionPublicationID(sourceStreamID string, sourceSeq uint64) PublicationID {
	return PublicationID{
		Kind: PublicationIDKindPosition,
		Text: sourceStreamID + PublicationPositionSeparator + strconv.FormatUint(sourceSeq, 10),
	}
}

func SourcePublicationID(msgID, sourceStreamID string, sourceSeq uint64) (PublicationID, bool) {
	if msgID == "" {
		return PositionPublicationID(sourceStreamID, sourceSeq), false
	}
	if !utf8.ValidString(msgID) {
		return PositionPublicationID(sourceStreamID, sourceSeq), true
	}
	return MsgIDPublicationID(msgID), false
}

func StatedSender(body []byte) string {
	fields, _ := ReadEnvelope(body)
	raw, present := fields["sender"]
	if !present {
		return ""
	}
	var sender map[string]json.RawMessage
	var sessionID string
	if json.Unmarshal(raw, &sender) != nil || checkJSONText(sender["session_id"]) != nil ||
		json.Unmarshal(sender["session_id"], &sessionID) != nil {
		return ""
	}
	return sessionID
}

type PublicationDigest [32]byte

func ComputePublicationDigest(sender string, publicationID PublicationID, destinationSubject string) (PublicationDigest, error) {
	if publicationID.Kind != PublicationIDKindMsgID && publicationID.Kind != PublicationIDKindPosition {
		return PublicationDigest{}, fmt.Errorf("native: %d is no publication id kind", publicationID.Kind)
	}
	w := newDigestWriter(PublicationDigestTag)
	w.text(sender)
	w.kind(byte(publicationID.Kind))
	w.text(publicationID.Text)
	w.text(destinationSubject)
	sum, err := w.sum()
	return PublicationDigest(sum), err
}

func (d PublicationDigest) String() string {
	return hex.EncodeToString(d[:])
}

func ParsePublicationDigest(value string) (PublicationDigest, error) {
	var d PublicationDigest
	if !isDigestHex(value) {
		return d, fmt.Errorf("native: %s %q is not 64 lowercase hex characters", HeaderPublicationDigest, value)
	}
	_, _ = hex.Decode(d[:], []byte(value))
	return d, nil
}

func isDigestHex(value string) bool {
	return isLowerHex(value, digestHexLength)
}

func isRandomID(value string) bool {
	return isLowerHex(value, randomIDHexLength)
}

func isChecksum(value string) bool {
	return isLowerHex(value, checksumHexLength)
}

func isLowerHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for i := range len(value) {
		if c := value[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func CopyID(digest PublicationDigest, mailboxSubject string) (string, error) {
	w := newDigestWriter(CopyIDTag)
	w.raw(digest[:])
	w.text(mailboxSubject)
	return w.hexSum()
}
