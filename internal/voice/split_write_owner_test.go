package voice

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// The tests here are the B3 test of split_write_end_test.go with the splits
// a close really makes: a rest decided under another speech, under a speech
// that has started, in three fragments decided one at a time, and in a later
// exchange of the same talk. Each sends the meeting's end at every point of
// the loop's writes, so a pass is not a pass by chance. They came from the
// round's reviewer, who found that a write group keyed by speech left the
// first three of these as two writes again.

// saidRowsOfSession lists the said rows of sess-1 as text/status@exchange.
func saidRowsOfSession(t *testing.T, store *storage.SQLiteStore) []string {
	t.Helper()
	items, err := store.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for i := range items {
		if items[i].Kind == "said" {
			rows = append(rows, items[i].Text+"/"+items[i].Status+"@"+string(rune('0'+items[i].Exchange)))
		}
	}
	return rows
}

// TestThreeFragmentsOfOneSpeechDecidedOneAtATimeAreOneWrite is the B3 test with the voice's answer in three fragments of ONE speech, which the
// closing voice decides one at a time, as a close does. The message's words
// are in the second and third fragments. The first delivery splits the row;
// the second splits the run that has no row yet. Every row the shortening
// needs must be in the shortening's write, or the end after the loop's first
// write finds the message's last words in no row and owes a notice.
// Controls: the end before the loop's first write and after every write.
func TestThreeFragmentsOfOneSpeechDecidedOneAtATimeAreOneWrite(t *testing.T) {
	const speech = uint64(907)
	for _, point := range []string{afterFirstWrite, beforeFirstWrite, afterEveryWrite} {
		t.Run(point, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			cut := &endBetweenWritesStore{SQLiteStore: store, point: point}
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
				c.Recorder = cut
				c.Red = func() bool { return true }
			})
			c := r.wake("check the bridge")
			if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			r.clock.Advance(time.Second)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
			c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "a", Text: "One moment. "})
			c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "b", Text: "The bridge "})
			c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "c", Text: "is ready."})
			c.barrier(t)

			release := c.gate(func(g chan struct{}) { c.closeGate = g })
			defer release()
			r.closeGate()
			r.l.BeforeSessionEnd("sess-1")
			before := saidRowsOfSession(t, store)
			if len(before) != 1 || !strings.HasPrefix(before[0], "One moment. The bridge is ready./") {
				t.Fatalf("control: the record does not hold the whole answer in one row after the end's wait: %q", before)
			}
			ended := make(chan error, 1)
			cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
			cut.mu.Lock()
			cut.armed = true
			cut.mu.Unlock()
			for _, fragment := range []string{"a", "b", "c"} {
				c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: []string{fragment}, Outcome: OutcomeUnknown})
			}
			release()
			if point == afterEveryWrite {
				drainRecord(t, r)
				waitForLoopWrites(t, cut)
				cut.end()
			}
			select {
			case err := <-ended:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("control: the end's write never ran at this point")
			}
			drainRecord(t, r)
			owed := owedNotices(t, store)
			t.Logf("rows before %q; the loop wrote %q; said rows after: %q; the store owes %d notices, want 0", before, cut.wrote, saidRowsOfSession(t, store), len(owed))
			if len(owed) != 0 {
				t.Errorf("the store owes %d notices for a message the voice said, want 0", len(owed))
			}
		})
	}
}

// TestARestWhoseFinalOwnerIsInALaterExchangeIsOneWrite is the B3 test
// with the answer's second fragment decided under a final owner that started
// in a LATER exchange of the same talk, as
// TestAClosingDeliveryMovesToItsFinalOwnersExchange sets up: the split moves
// that run to the later exchange (splitDeliveryLocked appends it to the
// target's said runs). The end after the loop's first write must still find
// the message's words in a row. Controls: the end before the loop's first
// write and after every write; and the move itself (the rows after).
func TestARestWhoseFinalOwnerIsInALaterExchangeIsOneWrite(t *testing.T) {
	const arrival, owner = uint64(907), uint64(908)
	for _, point := range []string{afterFirstWrite, beforeFirstWrite, afterEveryWrite} {
		t.Run(point, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			cut := &endBetweenWritesStore{SQLiteStore: store, point: point}
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
				c.Recorder = cut
				c.Red = func() bool { return true }
			})
			c := r.wake("check the bridge")
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			r.clock.Advance(time.Second)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: arrival})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "a", Text: "One moment. "})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "b", Text: "The bridge is ready."})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: arrival})
			c.barrier(t)
			r.quietPastWork()
			drainRecord(t, r)
			first := saidRowsOfSession(t, store)
			r.hear("Wispr, another question", true)
			eventually(t, "second exchange", r.exchangeOpen)
			r.l.mu.Lock()
			ex2 := r.l.ex
			onTalk := ex2 != nil && ex2.talk == tk
			n2 := 0
			if ex2 != nil {
				n2 = ex2.n
			}
			startAt := r.clock.Now()
			r.l.mu.Unlock()
			if !onTalk || n2 != 2 {
				t.Fatalf("control: second exchange %d on the kept talk %v, want exchange 2 on it; rows %q", n2, onTalk, first)
			}
			c.send(TalkEvent{Kind: SpeechStarted, Speech: owner, At: startAt})
			c.barrier(t)

			release := c.gate(func(g chan struct{}) { c.closeGate = g })
			defer release()
			r.closeGate()
			r.l.BeforeSessionEnd("sess-1")
			before := saidRowsOfSession(t, store)
			whole := false
			for _, row := range before {
				whole = whole || strings.HasPrefix(row, "One moment. The bridge is ready./")
			}
			if !whole {
				t.Fatalf("control: the record does not hold the whole answer after the end's wait: %q", before)
			}
			ended := make(chan error, 1)
			cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
			cut.mu.Lock()
			cut.armed = true
			cut.mu.Unlock()
			c.send(TalkEvent{Kind: Delivered, Speech: arrival, Fragments: []string{"a"}, Outcome: OutcomeUnknown})
			c.send(TalkEvent{Kind: Delivered, Speech: owner, Fragments: []string{"b"}, Outcome: OutcomeUnknown})
			release()
			if point == afterEveryWrite {
				drainRecord(t, r)
				waitForLoopWrites(t, cut)
				cut.end()
			}
			select {
			case err := <-ended:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("control: the end's write never ran at this point")
			}
			drainRecord(t, r)
			owed := owedNotices(t, store)
			after := saidRowsOfSession(t, store)
			t.Logf("rows before %q; the loop wrote %q; said rows after: %q; the store owes %d notices, want 0", before, cut.wrote, after, len(owed))
			moved := false
			for _, row := range after {
				moved = moved || row == "The bridge is ready./delivery_unknown@2"
			}
			if !moved {
				t.Errorf("control: the rest did not move to exchange 2: %q", after)
			}
			if len(owed) != 0 {
				t.Errorf("the store owes %d notices for a message the voice said, want 0", len(owed))
			}
		})
	}
}

// TestASplitWhoseRestIsDecidedUnderAnotherSpeechIsOneWrite is
// TestAMessageTheVoiceSaidGetsNoNoticeWhenTheEndWritesBetweenTheRowsOfASplit
// with one change: the closing voice decides the second fragment under a
// final owner other than the speech it arrived in (TalkEvent: "Delivered's
// speech is its final owner"), as GPT-Live does when held text plays in a
// later speech. The run splits by speech as well as by outcome, so the
// shortened row and the rest's row belong to two speeches. If the flush
// writes them as two writes, the end between them finds the message's words
// in no row and owes a notice. Controls: the end before the loop's first
// write and after every write, and the same final owner as the arrival
// (the PR's own case), each with a message the voice said.
func TestASplitWhoseRestIsDecidedUnderAnotherSpeechIsOneWrite(t *testing.T) {
	const arrival, other = uint64(907), uint64(908)
	for _, tc := range []struct {
		point string
		owner uint64
	}{
		{afterFirstWrite, other},
		{beforeFirstWrite, other},
		{afterEveryWrite, other},
		{afterFirstWrite, arrival},
	} {
		name := tc.point
		if tc.owner == arrival {
			name = "control: the arrival speech is the final owner/" + tc.point
		}
		t.Run(name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			cut := &endBetweenWritesStore{SQLiteStore: store, point: tc.point}
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
				c.Recorder = cut
				c.Red = func() bool { return true }
			})
			c := r.wake("check the bridge")
			if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			r.clock.Advance(time.Second)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: arrival})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "a", Text: "One moment. "})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "b", Text: "The bridge is ready."})
			c.barrier(t)

			release := c.gate(func(g chan struct{}) { c.closeGate = g })
			defer release()
			r.closeGate()
			r.l.BeforeSessionEnd("sess-1")
			before, err := store.VoiceItems("sess-1")
			if err != nil {
				t.Fatal(err)
			}
			whole := false
			for i := range before {
				whole = whole || before[i].Kind == "said" && before[i].Text == "One moment. The bridge is ready."
			}
			if !whole {
				t.Fatalf("control: the record does not hold the whole answer after the end's wait: %+v", before)
			}
			ended := make(chan error, 1)
			cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
			cut.mu.Lock()
			cut.armed = true
			cut.mu.Unlock()
			c.send(TalkEvent{Kind: Delivered, Speech: arrival, Fragments: []string{"a"}, Outcome: OutcomeUnknown})
			c.send(TalkEvent{Kind: Delivered, Speech: tc.owner, Fragments: []string{"b"}, Outcome: OutcomeUnknown})
			release()
			if tc.point == afterEveryWrite {
				drainRecord(t, r)
				waitForLoopWrites(t, cut)
				cut.end()
			}
			select {
			case err := <-ended:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("control: the end's write never ran at this point")
			}
			drainRecord(t, r)
			owed := owedNotices(t, store)
			after, err := store.VoiceItems("sess-1")
			if err != nil {
				t.Fatal(err)
			}
			var rows []string
			for i := range after {
				if after[i].Kind == "said" {
					rows = append(rows, after[i].Text+"/"+after[i].Status)
				}
			}
			t.Logf("the loop wrote %q; said rows after: %q; the store owes %d notices, want 0", cut.wrote, rows, len(owed))
			if len(owed) != 0 {
				t.Errorf("the store owes %d notices for a message the voice said, want 0", len(owed))
			}
		})
	}
}

// TestASplitWhoseRestIsDecidedUnderASpeechThatStartedIsOneWrite is
// TestAMessageTheVoiceSaidGetsNoNoticeWhenTheEndWritesBetweenTheRowsOfASplit
// with one change: the closing voice decides the second fragment under a
// final owner other than the speech it arrived in (TalkEvent: "Delivered's
// speech is its final owner"), as GPT-Live does when held text plays in a
// later speech. The run splits by speech as well as by outcome, so the
// shortened row and the rest's row belong to two speeches. If the flush
// writes them as two writes, the end between them finds the message's words
// in no row and owes a notice. Controls: the end before the loop's first
// write and after every write, and the same final owner as the arrival
// (the PR's own case), each with a message the voice said.
func TestASplitWhoseRestIsDecidedUnderASpeechThatStartedIsOneWrite(t *testing.T) {
	const arrival, other = uint64(907), uint64(908)
	for _, tc := range []struct {
		point string
		owner uint64
	}{
		{afterFirstWrite, other},
		{beforeFirstWrite, other},
		{afterEveryWrite, other},
		{afterFirstWrite, arrival},
	} {
		name := tc.point
		if tc.owner == arrival {
			name = "control: the arrival speech is the final owner/" + tc.point
		}
		t.Run(name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			cut := &endBetweenWritesStore{SQLiteStore: store, point: tc.point}
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
				c.Recorder = cut
				c.Red = func() bool { return true }
			})
			c := r.wake("check the bridge")
			if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			r.clock.Advance(time.Second)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: arrival})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "a", Text: "One moment. "})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "b", Text: "The bridge is ready."})
			c.barrier(t)

			release := c.gate(func(g chan struct{}) { c.closeGate = g })
			defer release()
			r.closeGate()
			r.l.BeforeSessionEnd("sess-1")
			before, err := store.VoiceItems("sess-1")
			if err != nil {
				t.Fatal(err)
			}
			whole := false
			for i := range before {
				whole = whole || before[i].Kind == "said" && before[i].Text == "One moment. The bridge is ready."
			}
			if !whole {
				t.Fatalf("control: the record does not hold the whole answer after the end's wait: %+v", before)
			}
			ended := make(chan error, 1)
			cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
			cut.mu.Lock()
			cut.armed = true
			cut.mu.Unlock()
			if tc.owner != arrival {
				c.send(TalkEvent{Kind: SpeechStarted, Speech: tc.owner})
			}
			c.send(TalkEvent{Kind: Delivered, Speech: arrival, Fragments: []string{"a"}, Outcome: OutcomeUnknown})
			c.send(TalkEvent{Kind: Delivered, Speech: tc.owner, Fragments: []string{"b"}, Outcome: OutcomeUnknown})
			release()
			if tc.point == afterEveryWrite {
				drainRecord(t, r)
				waitForLoopWrites(t, cut)
				cut.end()
			}
			select {
			case err := <-ended:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("control: the end's write never ran at this point")
			}
			drainRecord(t, r)
			owed := owedNotices(t, store)
			after, err := store.VoiceItems("sess-1")
			if err != nil {
				t.Fatal(err)
			}
			var rows []string
			for i := range after {
				if after[i].Kind == "said" {
					rows = append(rows, after[i].Text+"/"+after[i].Status)
				}
			}
			t.Logf("the loop wrote %q; said rows after: %q; the store owes %d notices, want 0", cut.wrote, rows, len(owed))
			if len(owed) != 0 {
				t.Errorf("the store owes %d notices for a message the voice said, want 0", len(owed))
			}
		})
	}
}
