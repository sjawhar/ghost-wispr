package envoy

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
)

// The payloads below have the fields of the payloads Dispatch's server sends
// (read on 2027-01-02): a delivery is {"event":{...},"delivery":{...}}, whose
// delivery names the attempt and the mode, and for a comment also the comment
// and the mention (the listener client's DispatchTargetedFrameSchema); an event
// the session only follows is the stored event itself, with "quiet" beside it
// (Dispatch's outbox publisher), as the issue's event log returns it. The
// values are made up.
const (
	liveMessageID = "5b3f0a52-8c1e-4f7d-9a2b-3c4d5e6f7a81"
	liveCommentID = "c2d4e6f8-1a3b-4c5d-8e9f-0a1b2c3d4e5f"
	liveVoice     = "session:0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"

	// A person's direct message to the voice, from its conversation on
	// Dispatch's Agents page: no issue, and the writer as actor and author.
	liveDirectMessage = `{"event":{"id":10893804,"issue_key":null,"artifact_id":null,"project":null,"seq":1,` +
		`"type":"message.created","actor":{"kind":"user","id":"ada@example.test","proven":true},"notify":true,` +
		`"created_at":"2027-01-02T09:00:00.000000Z","payload":{"id":"` + liveMessageID + `","issue_key":null,` +
		`"author":{"kind":"user","id":"ada@example.test"},"body":"Wispr, is anyone there?","target":"` + liveVoice + `",` +
		`"in_reply_to":null,"broadcast_id":null,"deliveries":[],"created_at":"2027-01-02T09:00:00.000000Z"}},` +
		`"delivery":{"attempt":1,"mode":"steer"}}`

	// A comment on an issue that mentions the voice.
	liveMention = `{"event":{"id":10893900,"issue_key":"ABC-12","artifact_id":null,"project":"ABC","seq":7,` +
		`"type":"comment.created","actor":{"kind":"user","id":"ada@example.test","proven":true},"notify":true,` +
		`"created_at":"2027-01-02T09:05:00.000000Z","payload":{"id":"` + liveCommentID + `","issue_key":"ABC-12",` +
		`"artifact_id":null,"author":{"kind":"user","id":"ada@example.test"},"body":"Wispr, please read this out.",` +
		`"reply_to":null,"ask_id":null,"mentions":[{"target":"` + liveVoice + `"}],"deliveries":[],` +
		`"created_at":"2027-01-02T09:05:00.000000Z","artifact_name":""}},` +
		`"delivery":{"attempt":1,"mode":"steer","comment_id":"` + liveCommentID + `","target":"` + liveVoice + `"}}`

	// A comment on an issue the voice filed, which mentions nobody: the voice
	// only follows it.
	liveFollowedComment = `{"id":10894001,"issue_key":"ABC-12","artifact_id":null,"project":"ABC","seq":8,` +
		`"type":"comment.created","actor":{"kind":"user","id":"ada@example.test","proven":true},"notify":true,` +
		`"created_at":"2027-01-02T09:10:00.000000Z","payload":{"id":"d3e5f7a9-2b4c-4d6e-9f0a-1b2c3d4e5f60",` +
		`"body":"The rollout waits for the review.","turn":null,"anchor":null,"ask_id":null,` +
		`"author":{"kind":"user","id":"ada@example.test"},"answers":null,"mentions":[],"reply_to":null,` +
		`"resolved":false,"edited_at":null,"issue_key":"ABC-12","created_at":"2027-01-02T09:10:00.000000Z",` +
		`"deleted_at":null,"deleted_by":null,"deliveries":[],"suggestion":null,"artifact_id":null},"quiet":false}`

	// An event the voice follows that carries no body.
	liveFollowedNoBody = `{"id":10894002,"issue_key":"ABC-12","artifact_id":null,"project":"ABC","seq":9,` +
		`"type":"issue.claimed","actor":{"kind":"session","id":"7a8b9c0d-1e2f-4a3b-8c4d-5e6f7a8b9c0d"},"notify":true,` +
		`"created_at":"2027-01-02T09:15:00.000000Z","payload":{"reason":"claimed"},"quiet":false}`
)

// TestDispatchsPayloadsAreDeliveredAsTheirWords fails if a payload of the
// shapes Dispatch's server sends reaches the host as anything but the words
// in it: the body of a delivery addressed to the session, the body of an
// event the session only follows, and for an event with no body the summary
// Dispatch wrote beside it. Ghost Wispr's voice says what it is given, so a
// payload given raw would be said as JSON (INFRA-9984).
func TestDispatchsPayloadsAreDeliveredAsTheirWords(t *testing.T) {
	_, server := newFakeListener(t)
	var got []Message
	session := testSession(t, server, func(_ context.Context, m *Message) error { got = append(got, *m); return nil }, nil)
	for seq, row := range []struct {
		name, payload, summary, want string
	}{
		{"a direct message", liveDirectMessage, "message.created: Wispr, is anyone there?", "Wispr, is anyone there?"},
		{"a comment that mentions the voice", liveMention, "ABC-12 comment.created: Wispr, please read this out.", "Wispr, please read this out."},
		{"a comment the voice only follows", liveFollowedComment, "ABC-12 comment.created: The rollout waits for the review.", "The rollout waits for the review."},
		{"an event the voice follows with no body", liveFollowedNoBody, "ABC-12 issue.claimed: claimed", "ABC-12 issue.claimed: claimed"},
	} {
		envelope, err := json.Marshal(map[string]any{
			"event_id": "dispatch-" + strconv.Itoa(seq+1), "source": "dispatch", "payload_summary": row.summary, "payload": row.payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		session.handle(frame(strconv.Itoa(seq+1), "stream-L"), envelope, func(string) {})
		if len(got) != seq+1 {
			t.Fatalf("%s: the host was given %d messages, want %d", row.name, len(got), seq+1)
		}
		if text := got[seq].Text; text != row.want {
			t.Errorf("%s: the host was given %q, want %q", row.name, text, row.want)
		}
	}
}
