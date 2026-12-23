package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	interfaces "github.com/deepgram/deepgram-go-sdk/v3/pkg/client/interfaces"
	"github.com/dvonthenen/websocket"
)

// dialEndpoint is a Deepgram live endpoint that records the query of each
// dial.
type dialEndpoint struct {
	mu      sync.Mutex
	queries []url.Values
}

func startDialEndpoint(t *testing.T) (*dialEndpoint, string) {
	t.Helper()
	fake := &dialEndpoint{}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.queries = append(fake.queries, r.URL.Query())
		fake.mu.Unlock()
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return fake, "ws://" + srv.Listener.Addr().String()
}

func (f *dialEndpoint) keyterms(n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queries[n]["keyterm"]
}

// TestEachDialCarriesTheLiveKeyterms fails if a dial of the live Deepgram
// stream, as the unit dials it with newLiveKeyterms, does not carry the live
// keyterms as they are at that dial: the wake phrases, then Dispatch's
// project keys, read at each dial, so project keys read after one dial reach
// the next (R4).
func TestEachDialCarriesTheLiveKeyterms(t *testing.T) {
	runParallel(t)
	fake, host := startDialEndpoint(t)
	var mu sync.Mutex
	projects := []string{"INFRA"}
	cfg := deepgramKeyConfig("")
	cfg.Transcription.Model = "deepgram/nova-3"
	cfg.SpeakerEnabled, cfg.Voice.WakePhrases = true, []string{"Wispr", "Ghost Wispr"}
	keyterms := newLiveKeyterms(&cfg, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(projects)
	})
	if keyterms == nil {
		t.Fatal("newLiveKeyterms gave no keyterms for a unit with a speaker on Nova-3")
	}
	factory := makeDeepgramClientFactory(context.Background(), fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcriptCallback{keyterms: keyterms}, time.Second)
	dial := func() {
		t.Helper()
		socket, err := factory(context.Background())
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = socket.Close() })
	}
	dial()
	if got, want := fake.keyterms(0), []string{"Wispr", "Whisper", "Ghost Wispr", "INFRA"}; !slices.Equal(got, want) {
		t.Fatalf("the dial carried keyterms %q, want %q", got, want)
	}
	mu.Lock()
	projects = []string{"INFRA", "OEDGE"}
	mu.Unlock()
	dial()
	if got, want := fake.keyterms(1), []string{"Wispr", "Whisper", "Ghost Wispr", "INFRA", "OEDGE"}; !slices.Equal(got, want) {
		t.Fatalf("the next dial, after a project key arrived, carried keyterms %q, want %q", got, want)
	}
}
