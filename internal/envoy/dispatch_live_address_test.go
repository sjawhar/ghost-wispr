package envoy

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
)

// TestDispatchsPayloadsCarryTheAddressOfTheirAnswer fails if a delivery of
// the shape Dispatch's server sends reaches the host without the reply route
// an answer to it takes (the message or the comment, the target it was
// delivered for, and the attempt), or if an event the session only follows is
// not marked as one or names an address. A delivery names no sender session,
// so this address is the only way back to its writer; an event the session
// follows was sent to nobody, and nobody is owed an answer (INFRA-9984).
// Dispatch's answer address names the target for a direct message too: the
// message's own target, as its delivery names none. The payloads are those of
// TestDispatchsPayloadsAreDeliveredAsTheirWords.
func TestDispatchsPayloadsCarryTheAddressOfTheirAnswer(t *testing.T) {
	_, server := newFakeListener(t)
	var got []Message
	session := testSession(t, server, func(_ context.Context, m *Message) error { got = append(got, *m); return nil }, nil)
	for seq, row := range []struct {
		name, payload, sourceSession string
		want                         *DispatchDelivery
		followed                     bool
	}{
		{"a direct message", liveDirectMessage, "", &DispatchDelivery{ID: liveMessageID, Attempt: 1, Target: liveVoice}, false},
		{"a comment that mentions the voice", liveMention, "", &DispatchDelivery{Comment: true, ID: liveCommentID, Attempt: 1, Target: liveVoice}, false},
		{"a comment the voice only follows", liveFollowedComment, "", nil, true},
		{"an event an agent caused, which the voice only follows", liveFollowedNoBody, "7a8b9c0d-1e2f-4a3b-8c4d-5e6f7a8b9c0d", nil, true},
	} {
		envelope, err := json.Marshal(map[string]any{
			"event_id": "dispatch-" + strconv.Itoa(seq+1), "source": "dispatch", "source_session": row.sourceSession,
			"payload_summary": "summary", "payload": row.payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		session.handle(frame(strconv.Itoa(seq+1), "stream-A"), envelope, func(string) {})
		if len(got) != seq+1 {
			t.Fatalf("%s: the host was given %d messages, want %d", row.name, len(got), seq+1)
		}
		address := got[seq].Dispatch
		switch {
		case row.want == nil && address != nil:
			t.Errorf("%s: the host was given the address %+v, want none", row.name, address)
		case row.want != nil && (address == nil || *address != *row.want):
			t.Errorf("%s: the host was given the address %+v, want %+v", row.name, address, row.want)
		}
		if got[seq].Followed != row.followed {
			t.Errorf("%s: marked as an event the session only follows %v, want %v", row.name, got[seq].Followed, row.followed)
		}
	}
}
