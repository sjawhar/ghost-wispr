package audio

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// TestASpeechNamesThePlaybacksThatJoinedIt fails if, after a speech's end,
// no join event (OnJoin) names the owner of a playback whose audio the
// speech took after the playback that started it, or one names a playback
// the stream took no audio of in another's speech: the starter itself, a
// playback begun with no audio, or one that starts a speech of its own.
// Such a joined playback has no start of its own, and without its join a
// listener could not tell it from one cut before its first frame, which has
// no events at all.
func TestASpeechNamesThePlaybacksThatJoinedIt(t *testing.T) {
	const rate = 48000
	stream := newFakeStream(rate)
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	events := make(chan SpeechEvent, 16)
	defer out.OnSpeech(func(e SpeechEvent) {
		if e.Input == InputVoice {
			events <- e
		}
	})()
	var mu sync.Mutex
	var joins []JoinEvent
	defer out.OnJoin(func(e JoinEvent) {
		mu.Lock()
		defer mu.Unlock()
		joins = append(joins, e)
	})()
	next := func(what string) SpeechEvent {
		t.Helper()
		select {
		case e := <-events:
			return e
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s came", what)
		}
		return SpeechEvent{}
	}
	joined := func() []JoinEvent {
		out.FlushSpeech()
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(joins)
	}

	// A second of audio, so the speech is still under way however late
	// its start reaches the listener.
	first := out.Begin(InputVoice, "first")
	go func() { _ = first.WriteAll(testContext(t), constant(rate, time.Second, 1000), mono48k) }()
	if e := next("start of the first speech"); !e.Started || e.Owner != "first" {
		t.Fatalf("the first event is %+v, want the start of the speech of \"first\"", e)
	}
	// Begun while the speech is under way: one with no audio, and one whose
	// audio queues behind the first's and plays in the same speech.
	_ = out.Begin(InputVoice, "silent")
	second := out.Begin(InputVoice, "second")
	if err := second.WriteAll(testContext(t), constant(rate, 100*time.Millisecond, 2000), mono48k); err != nil {
		t.Fatal(err)
	}
	end := next("end of the first speech")
	if end.Started || end.Owner != "first" {
		t.Fatalf("the next event is %+v; want the end of \"first\"'s speech", end)
	}
	if got, want := joined(), []JoinEvent{{Input: InputVoice, Speech: end.Speech, Owner: "second"}}; !slices.Equal(got, want) {
		t.Errorf("the joins are %+v; want %+v, \"second\" alone", got, want)
	}

	// A playback that starts a speech of its own, the control: it joined
	// nothing, and nothing joined it.
	third := out.Begin(InputVoice, "third")
	if err := third.WriteAll(testContext(t), constant(rate, 100*time.Millisecond, 3000), mono48k); err != nil {
		t.Fatal(err)
	}
	if e := next("start of the third speech"); !e.Started || e.Owner != "third" {
		t.Fatalf("the next event is %+v, want the start of \"third\"'s speech", e)
	}
	if e := next("end of the third speech"); e.Started || e.Owner != "third" {
		t.Errorf("the next event is %+v; want the end of \"third\"'s speech", e)
	}
	if got := joined(); len(got) != 1 {
		t.Errorf("the joins are %+v; want the first speech's one alone", got)
	}
}
