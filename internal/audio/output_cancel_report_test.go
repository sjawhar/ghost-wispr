package audio

import (
	"slices"
	"testing"
)

// TestCancelReportsOnlyThePlaybacksItEnded fails if Cancel reports a
// playback it did not end: one an earlier Cancel of its input ended, one on
// another input, or one Begin made after the Output closed. A caller tells
// its own cut from another's by it (the Deepgram voice's plain hold). Each
// playback of the input's running generation is reported, so the check sees
// a report at all.
func TestCancelReportsOnlyThePlaybacksItEnded(t *testing.T) {
	o := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { return nil, 0, ErrOutputClosed }})
	t.Cleanup(func() { _ = o.Close() })
	first, second := o.Begin(InputVoice, 1), o.Begin(InputVoice, 2)
	chime := o.Begin(InputChime, 3)
	if got := o.Cancel(InputVoice, first, second, chime); !slices.Equal(got, []*Playback{first, second}) {
		t.Fatalf("the first Cancel reports %v, want the voice input's two playbacks", got)
	}
	later := o.Begin(InputVoice, 4)
	if got := o.Cancel(InputVoice, first, second, later); !slices.Equal(got, []*Playback{later}) {
		t.Fatalf("a second Cancel reports %v, want only the playback begun since the first", got)
	}
	if got := o.Cancel(InputVoice, later); len(got) != 0 {
		t.Fatalf("a Cancel of an ended playback reports %v, want none", got)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	closed := o.Begin(InputVoice, 5)
	if got := o.Cancel(InputVoice, closed); len(got) != 0 {
		t.Fatalf("a Cancel after Close reports %v, want none: Close ended it", got)
	}
	if got := o.Cancel("no such input", first); got != nil {
		t.Fatalf("a Cancel of an input never begun reports %v, want none", got)
	}
}
