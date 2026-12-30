package voice

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestASplitAcrossThreeExchangesIsOneWrite: the row lives in the middle
// exchange of a talk of three, and a close sends its runs both ways: to a
// final owner that started in the first exchange and to one that started in
// the third. In "the row moves forward" the run that keeps the row moves to
// exchange 3, so the run that left it, now in exchange 1, waits for a run of
// a later exchange that is not the row's own. In "three ways" the row stays
// in exchange 2 and its rest goes to exchanges 1 and 3. Each is one write of
// the record, with the meeting's end written after the loop's first write.
// (Written by the round's tester.)
func TestASplitAcrossThreeExchangesIsOneWrite(t *testing.T) {
	const first, arrival, third = uint64(905), uint64(907), uint64(909)
	for _, tc := range []struct {
		name      string
		said      []TalkEvent
		delivered []TalkEvent
		want      []string
	}{
		{
			name: "the row moves forward and the rest moves back",
			said: []TalkEvent{
				{Kind: Said, Speech: arrival, Fragment: "a", Text: "One moment. "},
				{Kind: Said, Speech: arrival, Fragment: "b", Text: "The bridge is ready."},
			},
			delivered: []TalkEvent{
				{Kind: Delivered, Speech: third, Fragments: []string{"a"}, Outcome: OutcomeUnknown},
				{Kind: Delivered, Speech: first, Fragments: []string{"b"}, Outcome: OutcomeUnknown},
			},
			want: []string{"One moment. /delivery_unknown@3", "The bridge is ready./delivery_unknown@1"},
		},
		{
			name: "three ways across three exchanges",
			said: []TalkEvent{
				{Kind: Said, Speech: arrival, Fragment: "a", Text: "One moment. "},
				{Kind: Said, Speech: arrival, Fragment: "b", Text: "The bridge is ready."},
				{Kind: Said, Speech: arrival, Fragment: "c", Text: " Anything else?"},
			},
			delivered: []TalkEvent{
				{Kind: Delivered, Speech: arrival, Fragments: []string{"a"}, Outcome: OutcomeUnknown},
				{Kind: Delivered, Speech: first, Fragments: []string{"b"}, Outcome: OutcomeUnknown},
				{Kind: Delivered, Speech: third, Fragments: []string{"c"}, Outcome: OutcomeUnknown},
			},
			want: []string{"One moment. /delivery_unknown@2", "The bridge is ready./delivery_unknown@1", " Anything else?/delivery_unknown@3"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			cut := &endBetweenWritesStore{SQLiteStore: store, point: afterFirstWrite}
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
				c.Recorder = cut
				c.Red = func() bool { return true }
			})
			c := r.wake("check the bridge")
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			c.send(TalkEvent{Kind: SpeechStarted, Speech: first})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: first})
			c.barrier(t)
			r.quietPastWork()
			drainRecord(t, r)
			open := func(n int) time.Time {
				t.Helper()
				r.hear("Wispr, another question", true)
				eventually(t, "the next exchange of the kept talk", func() bool {
					r.l.mu.Lock()
					defer r.l.mu.Unlock()
					return r.l.ex != nil && r.l.ex.n == n
				})
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				if r.l.ex.talk != tk {
					t.Fatalf("control: exchange %d left the kept talk", n)
				}
				return r.clock.Now()
			}
			at2 := open(2)
			if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			r.clock.Advance(time.Second)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: arrival, At: at2})
			whole := ""
			for _, e := range tc.said {
				c.send(e)
				whole += e.Text
			}
			c.send(TalkEvent{Kind: SpeechEnded, Speech: arrival})
			c.barrier(t)
			r.quietPastWork()
			drainRecord(t, r)
			at3 := open(3)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: third, At: at3})
			c.barrier(t)

			release := c.gate(func(g chan struct{}) { c.closeGate = g })
			defer release()
			r.closeGate()
			r.l.BeforeSessionEnd("sess-1")
			before := saidRowsOfSession(t, store)
			held := false
			for _, row := range before {
				held = held || strings.HasPrefix(row, whole+"/")
			}
			if !held {
				t.Fatalf("control: the record does not hold the whole answer after the end's wait: %q", before)
			}
			ended := make(chan error, 1)
			cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
			cut.mu.Lock()
			cut.armed = true
			cut.mu.Unlock()
			for _, e := range tc.delivered {
				c.send(e)
			}
			release()
			select {
			case err := <-ended:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("control: the end's write never ran")
			}
			drainRecord(t, r)
			owed := owedNotices(t, store)
			after := saidRowsOfSession(t, store)
			cut.mu.Lock()
			wrote := append([]string(nil), cut.wrote...)
			cut.mu.Unlock()
			t.Logf("rows before %q; the loop wrote %q; said rows after %q; the store owes %d notices", before, wrote, after, len(owed))
			for _, w := range tc.want {
				found := false
				for _, row := range after {
					found = found || row == w
				}
				if !found {
					t.Errorf("control: no row %q after the close: %q", w, after)
				}
			}
			splits, alone := 0, 0
			for _, w := range wrote {
				if strings.HasPrefix(w, "split:") {
					splits++
				} else {
					alone++
				}
			}
			if splits != 1 || alone != 0 {
				t.Errorf("the loop wrote %q: want the shortening and every row its rest needs as one split write", wrote)
			}
			if len(owed) != 0 {
				t.Errorf("the store owes %d notices for a message the voice said, want 0", len(owed))
			}
		})
	}
}
