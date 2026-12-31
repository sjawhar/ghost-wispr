package main

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// closeWindowHold is where the old meeting's end waits while a word across
// the close of its recording is heard.
type closeWindowHold int

const (
	// holdAfterTheRecorder holds the end after the real recorder's
	// EndSession returns: the recording is closed and saved, and the
	// manager has not gone on with the end (closingRecorder.runAfterClose).
	holdAfterTheRecorder closeWindowHold = iota
	// holdInTheEncode holds the end inside the save of the closed
	// recording (audio.Recorder.WrapEncode), which a real encoder can take
	// a minute and more for.
	holdInTheEncode
	// holdAtTheSeal is the control for holdInTheEncode: the encode is
	// wrapped as there and does not wait, and the end holds at the
	// before-end hook, after the manager has gone on with the end, as S5's
	// test holds it. The wrap alone then changes nothing.
	holdAtTheSeal
)

// closeWindowEdge is the word across the close: the recording closes at 3 s,
// and the word spans 2.9 s to 3.2 s, so its middle is after the close.
const closeWindowEdge = `{"type":"Results","is_final":true,"speech_final":false,"channel":{"alternatives":[{"transcript":"Amber.","words":[{"word":"amber","punctuated_word":"Amber.","start":2.9,"end":3.2}]}]}}`

// wordAcrossTheCloseIn runs one meeting's end with a word across the close
// heard while the end waits at hold, and fails if the meeting the word is
// filed in is not the meeting that stores it, or if the next meeting's voice
// opens without that word. With gap, the live count leads the recorder by
// one chunk captured after the close, as the capture fanout allows: it
// counts each chunk before the recorder takes it.
func wordAcrossTheCloseIn(t *testing.T, hold closeWindowHold, gap bool) {
	const (
		opening = "Old meeting opening."
		edge    = "Amber."
	)
	rec := audio.NewRecorder(t.TempDir())
	var recorder session.Recorder = rec
	held, finish := make(chan struct{}), make(chan struct{})
	freeEnd := sync.OnceFunc(func() { close(finish) })
	defer freeEnd()
	waitHere := sync.OnceFunc(func() {
		close(held)
		<-finish
	})
	var encodes atomic.Int32
	if hold == holdAfterTheRecorder {
		closing := &closingRecorder{Recorder: rec}
		closing.runAfterClose(waitHere)
		recorder = closing
	} else {
		rec.WrapEncode(func(next audio.Encoder) audio.Encoder {
			return func(ctx context.Context, rawPath, name string, rate int) (string, error) {
				encodes.Add(1)
				if hold == holdInTheEncode {
					waitHere()
				}
				return next(ctx, rawPath, name, rate)
			}
		})
	}
	r := newFilingRigOn(t, recorder)
	if hold == holdAtTheSeal {
		r.manager.SetBeforeSessionEndHook(func(string) { waitHere() })
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := transcribe.NewResilientClient(ctx, nil, transcribe.ResilientConfig{SampleRate: reconnectBytesPerSecond / 2}, nil, nil)
	defer func() { _ = client.Close() }()
	sink := &closeSink{}
	client.Client = sink
	stream := &leadingStream{
		ResilientClient: client,
		queue:           transcribe.NewAsyncSender(ctx, client, 16, nil),
		counted:         make(chan struct{}),
		release:         make(chan struct{}),
	}
	writer := rec.Writer(stream)
	r.manager.SetLiveStream(stream)
	r.letOn()
	r.letStarts()
	r.letEnds()

	const beforeClose = 3
	for range beforeClose {
		if _, err := writer.Write(reconnectSecond(1)); err != nil {
			t.Fatal(err)
		}
	}
	r.handOn(t, r.hearResult(t, finalAt(t, opening, 0, true)))
	old := nextOn(t, r.started, "start hook of the meeting the opening words opened")
	nextOn(t, r.heard, "the opening words handed to the voice")

	ended := make(chan error, 1)
	go func() { ended <- r.manager.ForceEndSessionOf(t.Context(), old) }()
	nextOn(t, held, "the old meeting's end, with its recording closed")
	if hold == holdAtTheSeal && encodes.Load() != 1 {
		t.Fatalf("control: the wrapped encode ran %d times before the seal, want once", encodes.Load())
	}

	chunk := reconnectSecond(1)
	chunk = chunk[:len(chunk)/4]
	afterClose := time.Duration(len(chunk)) * time.Second / reconnectBytesPerSecond
	freeChunk := sync.OnceFunc(func() { close(stream.release) })
	defer freeChunk()
	written := make(chan error, 1)
	if gap {
		stream.hold.Store(true)
		go func() {
			_, err := writer.Write(chunk)
			written <- err
		}()
		nextOn(t, stream.counted, "the chunk handed to the live queue")
	} else if _, err := writer.Write(chunk); err != nil {
		t.Fatal(err)
	}
	captured := int64(beforeClose*len(reconnectSecond(1)) + len(chunk))
	waitUntil(t, "the live client to take every captured chunk", func() bool {
		return sink.bytes.Load() == captured
	})

	if err := r.callback.Message(deepgramResult(t, closeWindowEdge)); err != nil {
		t.Fatal(err)
	}
	heard := nextOn(t, r.heard, "the word across the close handed to the voice")
	if gap {
		freeChunk()
		if err := nextOn(t, written, "the chunk recorded"); err != nil {
			t.Fatal(err)
		}
	}
	since, closed := rec.SinceClose()
	if !closed || since != afterClose {
		t.Fatalf("control: the recording reports closed %v with %v taken since, want closed with the chunk %v", closed, since, afterClose)
	}
	freeEnd()
	if err := nextOn(t, ended, "the old meeting's end to return"); err != nil {
		t.Fatal(err)
	}
	next := nextOn(t, r.started, "start hook of the next meeting")
	opened, recent := r.wake(t)

	storedIn := func(text string) string {
		deadline := time.Now().Add(testWait)
		for {
			for _, id := range []string{old, next} {
				for _, segment := range r.storedText(t, id) {
					if strings.Contains(segment, text) {
						return id
					}
				}
			}
			if time.Now().After(deadline) {
				return ""
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if got := storedIn(opening); got != old {
		t.Fatalf("control: %q was stored in %q, want the old meeting %s", opening, got, old)
	}
	if opened != next {
		t.Fatalf("control: the wake opened the voice in %q, want the next meeting %s", opened, next)
	}
	edgeIn := storedIn(edge)
	tag := heard.FiledIn
	if tag == "" {
		tag, _ = r.manager.SessionOfFiling(heard.FiledAfter)
	}
	t.Logf("old=%s next=%s taken since the close=%v filed in=%q resolved=%q stored in=%q seed=%q",
		old, next, since, heard.FiledIn, tag, edgeIn, recent)
	if edgeIn == "" {
		t.Fatalf("control: no meeting stores the word across the close (old %s, next %s)", old, next)
	}
	if tag != edgeIn {
		t.Errorf("the word across the close reached the voice tagged with meeting %q, but meeting %q stores it (old %s, next %s)", tag, edgeIn, old, next)
	}
	if edgeIn != next {
		t.Errorf("the word whose middle is after the close is stored in meeting %q, want the next meeting %s, which holds the audio after the close", edgeIn, next)
	}
	switch {
	case edgeIn == old && slices.Contains(recent, edge):
		t.Errorf("the next meeting's voice opened with the old meeting's word %q in its seed: %q", edge, recent)
	case edgeIn == next && !slices.Contains(recent, edge):
		t.Errorf("the next meeting's voice opened without its own word %q in its seed: %q", edge, recent)
	}
}

// TestAWordHeardAfterTheRecorderClosesIsFiledWhereItIsStored fails if a
// final heard after the real recorder closed and saved the old meeting's
// recording, before the end goes on, is filed in one meeting and stored in
// another. The close must be read as the recording closes: a reading taken
// later, once the recorder returns, lets a callback in between file the word
// by the live count, which leads the recorder by the chunk it has not taken
// yet. The control lets the recorder take the chunk before the word is
// filed. Ported from Sol's probe at 506f3160.
func TestAWordHeardAfterTheRecorderClosesIsFiledWhereItIsStored(t *testing.T) {
	for _, gap := range []bool{false, true} {
		name := "control: the recorder takes the chunk before the word is filed"
		if gap {
			name = "the live count leads the recorder by one chunk after the close"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			wordAcrossTheCloseIn(t, holdAfterTheRecorder, gap)
		})
	}
}

// TestAWordAcrossTheCloseHeardWhileTheRecordingEncodesIsFiledWhereItIsStored
// is the same with the word heard while the old meeting's end saves its
// closed recording: inside the encode, which can take a minute and more.
// The controls let the recorder take the chunk before the word is filed, and
// let the wrapped encode run without waiting while the end holds after the
// manager went on with it, as S5's test holds it. Ported from the review's
// probe at 506f3160.
func TestAWordAcrossTheCloseHeardWhileTheRecordingEncodesIsFiledWhereItIsStored(t *testing.T) {
	cases := []struct {
		name string
		hold closeWindowHold
		gap  bool
	}{
		{"control: the recorder takes the chunk before the word is filed", holdInTheEncode, false},
		{"the live count leads the recorder by one chunk while the recording encodes", holdInTheEncode, true},
		{"control: the encode does not wait, and the end holds at the seal", holdAtTheSeal, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runParallel(t)
			wordAcrossTheCloseIn(t, c.hold, c.gap)
		})
	}
}
