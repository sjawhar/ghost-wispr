package native

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
)

// RoleLeaseReadRequest is a lease read's request: the role mailbox whose role's lease the caller
// reads. The role service takes the caller from the request's subject, so the body names none.
type RoleLeaseReadRequest struct {
	Role    string
	Project string
}

// MailboxSubject is the role mailbox the request names (RoleMailboxSubject).
func (r RoleLeaseReadRequest) MailboxSubject() (string, error) {
	return RoleMailboxSubject(r.Project, r.Role)
}

func appendRoleLeaseReadRequest(dst []byte, r RoleLeaseReadRequest) []byte {
	dst = fmt.Appendf(dst, `{"protocol":%d,"role":`, RoleLeaseReadProtocol)
	dst = appendJSONString(dst, r.Role)
	dst = append(dst, `,"project":`...)
	dst = appendJSONString(dst, r.Project)
	return append(dst, '}')
}

// EncodeRoleLeaseReadRequest is the JSON text of r, which DecodeRoleLeaseReadRequest takes back.
// It refuses a request the decoder refuses.
func EncodeRoleLeaseReadRequest(r RoleLeaseReadRequest) ([]byte, error) {
	raw := appendRoleLeaseReadRequest(nil, r)
	if _, err := DecodeRoleLeaseReadRequest(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// DecodeRoleLeaseReadRequest reads a lease read's request, refusing one the role service must not
// act on: text that is not UTF-8 or not a JSON object, another protocol, a missing, unknown or
// malformed field, a role or project RoleMailboxSubject refuses, and any text but the one
// EncodeRoleLeaseReadRequest writes for what it holds.
func DecodeRoleLeaseReadRequest(data []byte) (RoleLeaseReadRequest, error) {
	r := readRecord("role lease read request", data, 0)
	r.keys([]string{"protocol", "role", "project"})
	r.protocol(RoleLeaseReadProtocol)
	var req RoleLeaseReadRequest
	if r.decode("role", &req.Role, "a string") && r.decode("project", &req.Project, "a string") {
		if _, err := req.MailboxSubject(); err != nil {
			r.fail("role %q and project %q name no role mailbox", req.Role, req.Project)
		}
	}
	if r.failed() == nil && !bytes.Equal(appendRoleLeaseReadRequest(make([]byte, 0, len(data)), req), data) {
		r.fail(notWrittenText)
	}
	if err := r.failed(); err != nil {
		return RoleLeaseReadRequest{}, err
	}
	return req, nil
}

// RoleLeaseHolder is a held lease's holder.
type RoleLeaseHolder struct {
	Session string
	// ClientInstanceID is the client instance the holder's presence names, "" for the session's
	// connections that sent no instance id.
	ClientInstanceID string
	HolderState      HolderState
	// LastSeen is when the holder was last seen, in Unix milliseconds. It is nil where the holder has no
	// presence, and where the private-project rule withholds the registration that the time is of.
	LastSeen *int64
	// HandedBack reports whether the holder gave the role back, which frees it after one live window.
	HandedBack bool
}

func (h RoleLeaseHolder) equal(o RoleLeaseHolder) bool {
	if (h.LastSeen == nil) != (o.LastSeen == nil) || (h.LastSeen != nil && *h.LastSeen != *o.LastSeen) {
		return false
	}
	h.LastSeen, o.LastSeen = nil, nil
	return h == o
}

// RoleLeaseRead is a lease read's answer. A LeaseResultLease read sets HolderEpoch, and Holder for
// a held lease: a release leaves the lease with no holder and with its epoch as it is, and the next
// holder gets a higher epoch. A LeaseResultUnavailable read sets RetryAfterMs, and a
// LeaseResultNoLease or LeaseResultNotAllowed read sets none of them.
type RoleLeaseRead struct {
	Result       LeaseResult
	Holder       *RoleLeaseHolder
	HolderEpoch  uint64
	RetryAfterMs uint64
}

// Equal reports whether r and o are one read: each field alike, the holder and its LastSeen
// compared by what they point to.
func (r RoleLeaseRead) Equal(o RoleLeaseRead) bool {
	if (r.Holder == nil) != (o.Holder == nil) || (r.Holder != nil && !r.Holder.equal(*o.Holder)) {
		return false
	}
	r.Holder, o.Holder = nil, nil
	return r == o
}

func appendRoleLeaseHolder(dst []byte, h *RoleLeaseHolder) []byte {
	dst = append(dst, `{"session":`...)
	dst = appendJSONString(dst, h.Session)
	dst = append(dst, `,"client_instance_id":`...)
	dst = appendJSONString(dst, h.ClientInstanceID)
	dst = append(dst, `,"holder_state":`...)
	dst = appendJSONString(dst, string(h.HolderState))
	dst = append(dst, `,"last_seen":`...)
	if h.LastSeen == nil {
		dst = append(dst, "null"...)
	} else {
		dst = strconv.AppendInt(dst, *h.LastSeen, 10)
	}
	dst = append(dst, `,"handed_back":`...)
	dst = strconv.AppendBool(dst, h.HandedBack)
	return append(dst, '}')
}

func appendRoleLeaseRead(dst []byte, r RoleLeaseRead) []byte {
	dst = fmt.Appendf(dst, `{"protocol":%d,"result":`, RoleLeaseReadProtocol)
	dst = appendJSONString(dst, string(r.Result))
	switch r.Result {
	case LeaseResultLease:
		dst = append(dst, `,"holder":`...)
		if r.Holder == nil {
			dst = append(dst, "null"...)
		} else {
			dst = appendRoleLeaseHolder(dst, r.Holder)
		}
		dst = append(dst, `,"holder_epoch":`...)
		dst = strconv.AppendUint(dst, r.HolderEpoch, 10)
	case LeaseResultUnavailable:
		dst = append(dst, `,"retry_after_ms":`...)
		dst = strconv.AppendUint(dst, r.RetryAfterMs, 10)
	}
	return append(dst, '}')
}

// EncodeRoleLeaseRead is the JSON text of r, which DecodeRoleLeaseRead takes back. It refuses a
// read the decoder refuses and one that sets a field its result does not carry, which the text
// could not hold.
func EncodeRoleLeaseRead(r RoleLeaseRead) ([]byte, error) {
	raw := appendRoleLeaseRead(nil, r)
	read, err := DecodeRoleLeaseRead(raw)
	if err != nil {
		return nil, err
	}
	if !read.Equal(r) {
		return nil, fmt.Errorf("native: a role lease read of result %s sets a field its result does not carry: %+v", r.Result, r)
	}
	return raw, nil
}

// DecodeRoleLeaseRead reads a lease read, refusing one the library must not act on: text that is
// not UTF-8 or not a JSON object, another protocol, an unknown result, a missing, unknown or
// malformed field, a field of another result, and any text but the one EncodeRoleLeaseRead writes
// for what it holds.
func DecodeRoleLeaseRead(data []byte) (RoleLeaseRead, error) {
	r := readRecord("role lease read", data, 0)
	r.protocol(RoleLeaseReadProtocol)
	var read RoleLeaseRead
	if r.decode("result", &read.Result, "a string") && !slices.Contains(leaseResults, read.Result) {
		r.fail("result %q is no lease result", read.Result)
	}
	if err := r.failed(); err != nil {
		return RoleLeaseRead{}, err
	}
	switch read.Result {
	case LeaseResultLease:
		r.keys([]string{"protocol", "result", "holder", "holder_epoch"})
		if r.failed() == nil && !isJSONNull(r.fields["holder"]) {
			read.Holder = readHolder(r)
		}
		read.HolderEpoch = r.integerWithin("holder_epoch", 1, JSONSequenceMax)
	case LeaseResultNoLease, LeaseResultNotAllowed:
		r.keys([]string{"protocol", "result"})
	case LeaseResultUnavailable:
		r.keys([]string{"protocol", "result", "retry_after_ms"})
		read.RetryAfterMs = r.integerWithin("retry_after_ms", 1, JSONSequenceMax)
	}
	if r.failed() == nil && !bytes.Equal(appendRoleLeaseRead(make([]byte, 0, len(data)), read), data) {
		r.fail(notWrittenText)
	}
	if err := r.failed(); err != nil {
		return RoleLeaseRead{}, err
	}
	return read, nil
}

func readHolder(r *recordReader) *RoleLeaseHolder {
	h := r.object("holder", r.fields["holder"])
	h.keys([]string{"session", "client_instance_id", "holder_state", "last_seen", "handed_back"})
	holder := &RoleLeaseHolder{Session: h.session("session")}
	holder.ClientInstanceID = h.text("client_instance_id", PresenceClientInstanceIDMaxBytes, false)
	if h.decode("holder_state", &holder.HolderState, "a string") && !slices.Contains(holderStates, holder.HolderState) {
		h.fail("holder_state %q is no holder state", holder.HolderState)
	}
	if h.failed() == nil && !isJSONNull(h.fields["last_seen"]) {
		holder.LastSeen = new(int64(h.integer("last_seen", JSONSequenceMax)))
	}
	holder.HandedBack = h.boolean("handed_back")
	return holder
}
