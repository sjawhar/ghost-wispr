package voice_test

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// TestANewSessionHearsTheRoomOnlyOnceToldItsHeldResults fails if a GPT-Live
// session opened by a wake gets the room's audio before it is told its held
// results: it can then answer "Wispr, go ahead" before it knows what the room
// has not heard (Sol's review of #316, finding 6). The open waits at the
// loop's installation, where the session already reads its audio.
func TestANewSessionHearsTheRoomOnlyOnceToldItsHeldResults(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, func(r *liveRig) {
		r.installing = make(chan voice.Conversation, 1)
		r.installGate = make(chan struct{})
	})
	release := sync.OnceFunc(func() { close(r.installGate) })
	defer release()
	r.hear("Wispr, go ahead")
	conn := r.server.Connection(t)
	c := &liveConn{Conn: conn, start: conn.Start(t)}
	go c.collect()
	select {
	case <-r.installing:
	case <-time.After(liveWait):
		t.Fatal("the conversation did not reach the installation gate")
	}
	r.writeTap(voice.TapRate/4, 20000) // the room speaks while the session opens
	c.noneOf(t, "the room's audio before the session was told its held results", gptlivetest.SessionAudioAppend, 300*time.Millisecond)
	release()
	c.waitFor(t, "the held results told", gptlivetest.SessionThinking, 1)
	c.waitFor(t, "the room's audio", gptlivetest.SessionAudioAppend, 1)
	c.mu.Lock()
	thinking := slices.IndexFunc(c.events, func(e gptlivetest.ClientEvent) bool { return e.Type == gptlivetest.SessionThinking })
	appended := slices.IndexFunc(c.events, func(e gptlivetest.ClientEvent) bool { return e.Type == gptlivetest.SessionAudioAppend })
	c.mu.Unlock()
	if appended < thinking {
		t.Fatalf("the room's audio (event %d) reached the session before its held results (event %d)", appended, thinking)
	}
	if !hasMarker(c.samples(t), 20000) {
		t.Fatal("control: the room's words said while the session opened never reached it")
	}
}
