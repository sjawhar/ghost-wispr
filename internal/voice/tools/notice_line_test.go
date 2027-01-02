package tools

import (
	"context"
	"slices"
	"testing"
)

// noticeWords is what the loop says when the room answered and the voice said
// nothing about the key (Unanswered).
var noticeWords = KeySentence("GARDEN")

// The notice that Unanswered has the loop say is the unit's line, as the voice's
// sentence about the key is: every reading keeps it, and "Garden." after it
// answers it. A request held because the room doubted it; the voice says other
// words with the key, and the room speaks after them, so Unanswered gives the
// key; the loop says the notice, and the room says the key. With a request
// check that finds that the request stands only where the key answers the
// notice, and that it falls after the doubt otherwise, the issue files once,
// and every reading of the review and of the request check holds the notice.
// The control: a bare "Mm-hm." after the notice files nothing.
func TestTheNoticeAboutTheKeyIsTheUnitsInEveryReading(t *testing.T) {
	const doubt = "Hmm, let's see if the oil helps first."
	answered := func(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
		i := slices.IndexFunc(q.Conversation, func(s Said) bool { return s.Speaker == "assistant" && s.Words == noticeWords })
		if i >= 0 && slices.ContainsFunc(q.Conversation[i+1:], func(s Said) bool { return s.Speaker == "room" && s.Words == "Garden." }) {
			return Stands, nil
		}
		if slices.Contains(saidLater(q), doubt) {
			return Falls, nil
		}
		return Stands, nil
	}
	for _, tc := range []struct {
		name  string
		after string
		filed int
	}{
		{"the key", "Garden.", 1},
		{"a bare Mm-hm", "Mm-hm.", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandsRig(yesToAll, answered)
			g.m.room("Wispr, file an issue in garden: the gate squeaks.")
			g.m.room(doubt)
			if r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks")); len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("the doubt: %s, filed %d; want nothing filed, and the key asked for", r.Output, len(g.writer.issues))
			}
			g.m.wispr("I could not put that in GARDEN yet.")
			g.m.room("Okay.")
			if key, ok := g.set.Unanswered("meeting-1", g.m.exchange, g.m.talk(0)); !ok || key != "GARDEN" {
				t.Fatalf("Unanswered: %q, %v; want GARDEN", key, ok)
			}
			g.m.wispr(noticeWords)
			g.m.room(tc.after)
			g.mu.Lock()
			g.reviewed, g.checked = nil, nil
			g.mu.Unlock()
			r := g.file(context.Background(), "call-2")
			if len(g.writer.issues) != tc.filed {
				t.Fatalf("%q after the notice: %s, filed %d; want %d", tc.after, r.Output, len(g.writer.issues), tc.filed)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			for _, q := range append(slices.Clone(g.reviewed), g.checked...) {
				if !holds(q, noticeWords) {
					t.Errorf("a reading without the notice: %v", q.Conversation)
				}
			}
			if tc.filed == 1 && len(g.checked) == 0 {
				t.Errorf("no request check; want the notice in each of its readings")
			}
		})
	}
}
