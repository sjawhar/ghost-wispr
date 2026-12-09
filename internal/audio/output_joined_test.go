package audio

import (
	"slices"
	"testing"
	"time"
)

// TestASpeechNamesThePlaybacksThatJoinedIt fails if a speech's end does not
// name, in SpeechEvent.Joined, the owner of a playback whose audio the
// speech took after the playback that started it, or names one the stream
// took no audio of in it: the starter itself, a playback begun with no
// audio, or one that starts a speech of its own later. Such a joined
// playback has no start of its own, and without Joined a listener could not
// tell it from one cut before its first frame, which has no events at all.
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
	if end.Started || end.Owner != "first" || !slices.Equal(end.Joined, []any{"second"}) {
		t.Errorf("the speech ended with %+v; want the end of \"first\"'s speech, joined by \"second\" alone", end)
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
	if e := next("end of the third speech"); e.Started || e.Owner != "third" || len(e.Joined) != 0 {
		t.Errorf("the third speech ended with %+v; want its end, joined by nothing", e)
	}
}
