package native

import "strconv"

// RolePush tells the holder of a role that the role's mailbox holds mail. The holder reads the
// mailbox and ignores a push for an epoch that it does not hold. A push is the body of a message
// with no header on the session's live subject (SessionLiveSubject). A message there with
// HeaderMailboxID is a live copy of the session's mail (DecodeSessionLiveCopy), and any other with
// HeaderNatsStream a frame (DecodeFrame). Both have HeaderNatsStream, so HeaderMailboxID
// comes first. Neither goes to DecodeRolePush, also where its own reader refuses it: that one sees
// the body alone and can read a session's mail as a push.
type RolePush struct {
	Role        string
	HolderEpoch uint64
}

// DecodeRolePush reads a push and passes over each field that RolePush does not name.
func DecodeRolePush(body []byte) (RolePush, error) {
	r := readRecord("role push", body, 0)
	r.protocol(RolePushProtocol)
	push := RolePush{
		Role:        r.matching("role", ValidRole, "a role"),
		HolderEpoch: r.integerWithin("holder_epoch", 1, JSONSequenceMax),
	}
	if err := r.failed(); err != nil {
		return RolePush{}, err
	}
	return push, nil
}

func EncodeRolePush(p RolePush) ([]byte, error) {
	out := strconv.AppendInt([]byte(`{"protocol":`), RolePushProtocol, 10)
	out = appendJSONString(append(out, `,"role":`...), p.Role)
	out = strconv.AppendUint(append(out, `,"holder_epoch":`...), p.HolderEpoch, 10)
	out = append(out, '}')
	if _, err := DecodeRolePush(out); err != nil {
		return nil, err
	}
	return out, nil
}
