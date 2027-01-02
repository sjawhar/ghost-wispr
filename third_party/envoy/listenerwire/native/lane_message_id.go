package native

import (
	"fmt"
	"strings"
)

// LaneMessageIDForm is a lane writer's form of message id, the part before the nonce.
type LaneMessageIDForm string

const (
	LaneMessageIDBrokerWake    LaneMessageIDForm = "brokerwake"
	LaneMessageIDNoticeKept    LaneMessageIDForm = "notice.kept"
	LaneMessageIDNoticeCatchup LaneMessageIDForm = "notice.catchup"
	LaneMessageIDNoticeRole    LaneMessageIDForm = "notice.role"
)

var laneMessageIDForms = []struct {
	form LaneMessageIDForm
	lane string
}{
	{LaneMessageIDBrokerWake, BrokerWakePrefix},
	{LaneMessageIDNoticeKept, NoticePrefix},
	{LaneMessageIDNoticeCatchup, NoticePrefix},
	{LaneMessageIDNoticeRole, NoticePrefix},
}

func laneMessageID(form LaneMessageIDForm, nonce string) (string, error) {
	if !isRandomID(nonce) {
		return "", fmt.Errorf("native: %q is not a lane message id's nonce, 32 lowercase hexadecimal digits", nonce)
	}
	return string(form) + "." + nonce, nil
}

func BrokerWakeMessageID(nonce string) (string, error) {
	return laneMessageID(LaneMessageIDBrokerWake, nonce)
}

func NoticeKeptMessageID(nonce string) (string, error) {
	return laneMessageID(LaneMessageIDNoticeKept, nonce)
}

func NoticeCatchupMessageID(nonce string) (string, error) {
	return laneMessageID(LaneMessageIDNoticeCatchup, nonce)
}

func NoticeRoleMessageID(nonce string) (string, error) {
	return laneMessageID(LaneMessageIDNoticeRole, nonce)
}

func ParseLaneMessageID(msgID string) (LaneMessageIDForm, string, bool) {
	for _, lane := range laneMessageIDForms {
		if nonce, ok := strings.CutPrefix(msgID, string(lane.form)+"."); ok {
			if !isRandomID(nonce) {
				return "", "", false
			}
			return lane.form, nonce, true
		}
	}
	return "", "", false
}

func LaneMessageIDAllowed(laneSubject, msgID string) bool {
	form, _, ok := ParseLaneMessageID(msgID)
	if !ok {
		return false
	}
	for _, lane := range laneMessageIDForms {
		if lane.form == form {
			return len(laneSubject) > len(lane.lane) && strings.HasPrefix(laneSubject, lane.lane)
		}
	}
	return false
}
