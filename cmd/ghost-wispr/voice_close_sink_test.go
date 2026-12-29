package main

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// closeSink is the live client at the far end of the capture fanout, as the
// Deepgram socket is: it takes every chunk the resilient client sends it and
// counts the bytes, so a test can wait until the live path holds audio the
// recorder has not taken yet.
type closeSink struct{ bytes atomic.Int64 }

func (s *closeSink) Write(p []byte) (int, error) {
	s.bytes.Add(int64(len(p)))
	return len(p), nil
}

func (*closeSink) Close() error { return nil }

var _ io.WriteCloser = (*closeSink)(nil)

// leadingStream is the live stream under the recorder's writer, wired as the
// capture wires it: the real resilient client behind the real async queue.
// Its Write hands the chunk to the queue, which is what the live count
// counts, and then, while hold is set, waits on release before it returns,
// so the recorder has not written that chunk yet and the live count leads
// the recording by it. The gap is legal: the writer fans each chunk out to
// the live stream first.
type leadingStream struct {
	*transcribe.ResilientClient
	queue   *transcribe.AsyncSender
	hold    atomic.Bool
	counted chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *leadingStream) Write(p []byte) (int, error) {
	n, err := s.queue.Write(p)
	if s.hold.Load() {
		s.once.Do(func() {
			close(s.counted)
			<-s.release
		})
	}
	return n, err
}

// TestAWordAcrossTheCloseIsFiledWhereItIsStoredWhenTheLiveCountLeadsTheRecorder
// fails if the meeting a word across the close is filed in is not the meeting
// that stores it, or if the next meeting's voice opens without a word that
// meeting stores, when the word is heard in the gap between the live count of
// a chunk and the recorder's write of it. A word is placed by its middle
// against the close of the recording, and the close is read from the live
// count and the audio the recorder took since: in that gap the two readings
// of the close differ, so the filing the callback carries and the store the
// end makes can place one word in two meetings. The meeting must be decided
// once. The word is heard while the old meeting's end holds between the close
// of its recording and the seal of the meeting; its middle is after the
// close, so the next meeting, which holds its audio, stores it. The control
// lets the recorder take the chunk before the word is filed.
func TestAWordAcrossTheCloseIsFiledWhereItIsStoredWhenTheLiveCountLeadsTheRecorder(t *testing.T) {
	const (
		opening = "Good morning."
		edge    = "Across the close."
	)
	for _, gap := range []bool{false, true} {
		name := "the recorder takes the chunk before the word is filed"
		if gap {
			name = "the live count leads the recorder by the chunk across the close"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			rec := audio.NewRecorder(t.TempDir())
			r := newFilingRigOn(t, rec)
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

			// Hold the old meeting's end between the close of its recording
			// and the seal of the meeting, where a word across the close
			// comes.
			sealed, finish := make(chan struct{}), make(chan struct{})
			freeEnd := sync.OnceFunc(func() { close(finish) })
			defer freeEnd()
			r.manager.SetBeforeSessionEndHook(func(string) {
				close(sealed)
				<-finish
			})
			ended := make(chan error, 1)
			go func() { ended <- r.manager.ForceEndSessionOf(t.Context(), old) }()
			nextOn(t, sealed, "the old meeting's end, with its recording closed")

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

			if err := r.callback.Message(finalAt(t, edge, 2.9, false)); err != nil {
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
				for _, id := range []string{old, next} {
					for _, segment := range r.storedText(t, id) {
						if strings.Contains(segment, text) {
							return id
						}
					}
				}
				return ""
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
		})
	}
}
