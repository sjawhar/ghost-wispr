package envoy

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// TestAPersonsAnswerToAnAskIsGivenWholeInReplyToTheAsk fails if a person's
// answer to an ask the session opened reaches the host as anything but the
// whole answer, or names no ask it answers. Dispatch sends the answer to the
// ask's author as an ask.answered event the session follows: the event
// itself, the ask in its payload and the answer in the ask, with no delivery
// and no sender session, as a person answered. The summary beside it holds
// the answer in Dispatch's one line, the labels chosen, ", " between them,
// then " - " and the typed text, cut at 120 runes, and the whole summary is
// cut again at 160 runes, with nothing added to show either cut. So the
// host is given that line from the answer itself, never the summary, and
// the summary only where the answer holds neither labels nor text. The
// message answers the ask: the envelope's in_reply_to, which Dispatch sets
// to the ask's id, and else the id of the ask the payload carries. It fails
// too if such an answer, in an event frame with a delivery too, is not an
// event the session only follows, or names an address to answer: the voice
// cannot tell the person who answered (INFRA-9984).
func TestAPersonsAnswerToAnAskIsGivenWholeInReplyToTheAsk(t *testing.T) {
	_, server := newFakeListener(t)
	var got []Message
	session := testSession(t, server, func(_ context.Context, m *Message) error { got = append(got, *m); return nil }, nil)
	ignore := func(string) {}
	const askID = "5d2c8b1e-3f4a-4c6b-9e7d-1a2b3c4d5e6f"
	const unitSession = "7c0e7d1a-2b3c-4d5e-8f90-a1b2c3d4e5f6"
	// The typed text runs past both cuts, with letters of more than one byte
	// in it, so a cut by bytes or by runes would show.
	const typed = "Either day works, but only after lunch: the morning is taken by the release review, " +
		"and the second half of the week is shorter than it looks because of the holiday. " +
		"Please book ninety minutes, not sixty, and send the agenda first — the naïve estimate of the café break runs long."
	if n := len([]rune(typed)); n <= 160 {
		t.Fatalf("control: the typed text is %d runes, want more than 160, past both of Dispatch's cuts", n)
	}
	text, err := json.Marshal(typed)
	if err != nil {
		t.Fatal(err)
	}
	// The event as Dispatch's outbox sends a followed event: the event
	// itself, quiet beside it.
	event := func(kind, answer string) string {
		return `{"id":4711,"issue_key":"ABC-1","project":"ABC","type":"` + kind + `",` +
			`"actor":{"kind":"user","id":"ada@example.test"},"notify":true,"created_at":"2027-01-02T10:00:00Z",` +
			`"payload":{"id":"` + askID + `","issue_key":"ABC-1","author":{"kind":"session","id":"` + unitSession + `"},` +
			`"kind":"question","question":"Which day suits the review?","options":[{"label":"Thursday"},{"label":"Friday"}],` +
			`"multiple":true,"state":"answered","answer":` + answer + `,"asked_of":null},"quiet":false}`
	}
	followed := func(answer string) string { return event("ask.answered", answer) }
	answer := func(selected, text string) string {
		return `{"id":"b4","user":"ada@example.test","selected":` + selected + `,"text":` + text + `,"at":"2027-01-02T10:00:00Z"}`
	}
	whole := "Thursday, Friday - " + typed
	// What Dispatch writes beside it: the line cut at 120 runes, in a summary
	// cut at 160.
	summary := "ABC ask.answered " + string([]rune(whole)[:120])
	const otherAsk = "0b9c8d7e-6f5a-4b3c-8d2e-1f0a9b8c7d6e"
	for seq, row := range []struct {
		name, source, inReplyTo, payload, summary string
		wantText, wantReplyTo                     string
	}{
		{"labels and a text past both cuts", "dispatch", "", followed(answer(`["Thursday","Friday"]`, string(text))), summary, whole, askID},
		{"labels alone, with no text", "dispatch", "", followed(answer(`["Thursday"]`, "null")), summary, "Thursday", askID},
		{"labels alone, with an empty text", "dispatch", "", followed(answer(`["Thursday","Friday"]`, `""`)), summary, "Thursday, Friday", askID},
		{"a text alone, with no labels", "dispatch", "", followed(answer(`[]`, string(text))), summary, typed, askID},
		{"a text alone, with labels null", "dispatch", "", followed(answer("null", string(text))), summary, typed, askID},
		{"an answer with neither", "dispatch", "", followed(answer(`[]`, "null")), summary, summary, askID},
		{"an answer that is null", "dispatch", "", followed("null"), summary, summary, askID},
		{"labels that are not strings", "dispatch", "", followed(answer(`[1,2]`, string(text))), summary, summary, askID},
		{"the envelope's in_reply_to, the ask's id", "dispatch", askID, followed(answer(`["Thursday","Friday"]`, string(text))), summary, whole, askID},
		{"the envelope's in_reply_to, where it names another", "dispatch", otherAsk, followed(answer(`["Thursday"]`, "null")), summary, "Thursday", otherAsk},
		{"the answer inside an event frame", "dispatch", "", `{"event":` + followed(answer(`["Friday"]`, string(text))) + `,"delivery":{"attempt":1,"mode":"steer"}}`, summary, "Friday - " + typed, askID},
		// Controls: only an ask.answered event of Dispatch's is read so.
		{"another ask event that carries the answer", "dispatch", "", event("ask.resolved", answer(`["Thursday"]`, string(text))), "ABC ask.resolved", "ABC ask.resolved", ""},
		{"another source's payload of that shape", "agent", "", followed(answer(`["Thursday"]`, string(text))), summary, followed(answer(`["Thursday"]`, string(text))), ""},
	} {
		fields := map[string]any{
			"event_id": "0d7e6f5a-4b3c-4d2e-9f1a-" + strconv.Itoa(100000000000+seq), "source": row.source,
			"payload_summary": row.summary, "payload": row.payload,
		}
		if row.inReplyTo != "" {
			fields["in_reply_to"] = row.inReplyTo
		}
		envelope, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		session.handle(frame(strconv.Itoa(seq+1), "stream-A"), envelope, ignore)
		if len(got) != seq+1 {
			t.Fatalf("%s: the host was given %d messages, want %d", row.name, len(got), seq+1)
		}
		m := got[seq]
		if m.Text != row.wantText {
			t.Errorf("%s: the host was given %q, want %q", row.name, m.Text, row.wantText)
		}
		if row.source == "dispatch" && strings.HasPrefix(row.payload, "{") && m.Text == row.payload {
			t.Errorf("%s: the host was given the frame raw", row.name)
		}
		if m.InReplyTo != row.wantReplyTo {
			t.Errorf("%s: the message is in reply to %q, want %q", row.name, m.InReplyTo, row.wantReplyTo)
		}
		if row.wantReplyTo != "" && (m.Dispatch != nil || !m.Followed) {
			t.Errorf("%s: the answer names the address %+v and is followed %v, want no address and followed", row.name, m.Dispatch, m.Followed)
		}
	}
}
