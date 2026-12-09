package tts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/auth"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/googleauth"
	"github.com/sjawhar/ghost-wispr/internal/providers"
)

// liveSentences are ten sentences of the kind the unit speaks in a meeting.
var liveSentences = []string{
	"Twelve issues are open, and three of them are blocked.",
	"The build on main passed twenty minutes ago.",
	"Nobody holds that issue right now; it was last updated yesterday.",
	"I asked the agent working on it, and I will tell you when it answers.",
	"The release went out this morning at nine fifteen.",
	"That pull request has two approvals and one open comment.",
	"The deploy is waiting for a review from the platform team.",
	"Three tests failed in the last run, all in the audio package.",
	"The meeting notes from Tuesday mention that decision.",
	"I could not find an issue with that name.",
}

// streamConns notes whether each streaming request went out on a connection
// that was already open.
type streamConns struct {
	base   http.RoundTripper
	reused atomic.Bool
	seen   atomic.Bool
}

func (c *streamConns) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost {
		r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				c.reused.Store(info.Reused)
				c.seen.Store(true)
			},
		}))
	}
	return c.base.RoundTrip(r)
}

// describe says how the last streaming request got its connection.
func (c *streamConns) describe() string {
	switch {
	case c == nil:
		return "a socket of its own"
	case !c.seen.Load():
		return "no stream request seen"
	case c.reused.Load():
		return "a reused connection"
	default:
		return "a new connection"
	}
}

// liveEngine builds the engine GHOST_WISPR_LIVE_TTS names, with nothing
// shared with an earlier one: Gemini gets credentials and a connection pool
// of its own, so its first request pays the token and the dial as the first
// speech after a long quiet does, and the pool is traced (nil for Aura).
// It skips the test when no engine is named.
func liveEngine(t *testing.T, logCredentials bool) (Engine, *streamConns) {
	t.Helper()
	model, voice := os.Getenv("GHOST_WISPR_LIVE_TTS_MODEL"), os.Getenv("GHOST_WISPR_LIVE_TTS_VOICE")
	switch name := os.Getenv("GHOST_WISPR_LIVE_TTS"); name {
	case "":
		t.Skip("set GHOST_WISPR_LIVE_TTS=aura or gemini to measure time to first audio against the real service")
	case "aura":
		const keyEnv = "GHOST_WISPR_DEEPGRAM_API_KEY"
		p := liveProvider(t, &config.Provider{API: config.APIDeepgram, Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: keyEnv}}, nil)
		a, err := NewEngine(p, cmp.Or(model, "aura-2-harmonia-en"), voice)
		if err != nil {
			t.Fatal(err)
		}
		return a, nil
	case "gemini":
		credentials, err := googleauth.Detect(context.Background(), os.Getenv("GHOST_WISPR_GOOGLE_CREDENTIALS_FILE"), googleauth.CloudPlatformScope)
		if err != nil {
			t.Fatalf("Google credentials: %v", err)
		}
		if logCredentials {
			// Name the kind of credential, never its contents: a run must
			// show which identity spoke, as the metadata server's is the
			// only one these runs may use off the Pi.
			var kind struct {
				Type string `json:"type"`
			}
			if data := credentials.JSON(); len(data) == 0 {
				t.Log("gemini: Google credentials from the metadata server")
			} else if err := json.Unmarshal(data, &kind); err == nil {
				t.Logf("gemini: Google credentials of type %q from a file", kind.Type)
			}
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		t.Cleanup(transport.CloseIdleConnections)
		conns := &streamConns{base: transport}
		p := liveProvider(t, &config.Provider{
			API:      config.APIVertex,
			Project:  os.Getenv("GHOST_WISPR_LIVE_GCP_PROJECT"),
			Location: cmp.Or(os.Getenv("GHOST_WISPR_LIVE_TTS_LOCATION"), "us"),
			Auth:     config.ProviderAuth{Kind: config.AuthGoogle},
		}, credentials)
		g, err := NewEngine(p, cmp.Or(model, "gemini-3.8-flash-tts"), voice, WithHTTPClient(&http.Client{Transport: conns}))
		if err != nil {
			t.Fatal(err)
		}
		return g, conns
	default:
		t.Fatalf("GHOST_WISPR_LIVE_TTS=%q, want aura or gemini", name)
	}
	return nil, nil
}

// liveProvider is p, signed in with the key its auth.env names in the
// environment, or with credentials.
func liveProvider(t *testing.T, p *config.Provider, credentials *auth.Credentials) *providers.Provider {
	t.Helper()
	cfg := &config.Config{
		Providers:    map[string]config.Provider{"live": *p},
		ProviderKeys: map[string]string{p.Auth.Env: os.Getenv(p.Auth.Env)},
	}
	got, err := providers.New(cfg, providers.Options{
		GoogleCredentials: func(context.Context, string, ...string) (*auth.Credentials, error) { return credentials, nil },
	}).Get("live")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// errFirstAudio ends a Stream at its first audio: the measure is taken.
var errFirstAudio = errors.New("first audio")

// streamFirstAudio streams text on e and returns the time from the call to
// its first audio.
func streamFirstAudio(t *testing.T, e Engine, text string) time.Duration {
	t.Helper()
	var first time.Time
	start := time.Now()
	err := e.Stream(context.Background(), text, func([]byte) error {
		first = time.Now()
		return errFirstAudio
	})
	if !errors.Is(err, errFirstAudio) {
		t.Fatalf("Stream %q ended with %v before any audio", text, err)
	}
	return first.Sub(start)
}

func logMedian(t *testing.T, name, what string, waits []time.Duration) {
	t.Helper()
	slices.Sort(waits)
	median := (waits[len(waits)/2-1] + waits[len(waits)/2]) / 2
	t.Logf("%s: median %s %v over %d (fastest %v, slowest %v)", name, what,
		median.Round(time.Millisecond), len(waits), waits[0].Round(time.Millisecond), waits[len(waits)-1].Round(time.Millisecond))
}

// TestLiveTimeToFirstAudio measures, against the real service, the time from
// each of ten Streams on one engine to its first audio, and the median. It
// runs only when GHOST_WISPR_LIVE_TTS names an engine:
//
//	GHOST_WISPR_LIVE_TTS=aura GHOST_WISPR_DEEPGRAM_API_KEY=<key> go test -run TestLive -v ./internal/voice/tts
//	GHOST_WISPR_LIVE_TTS=gemini GHOST_WISPR_LIVE_GCP_PROJECT=<project> go test -run TestLive -v ./internal/voice/tts
//
// Gemini, on Vertex AI, reads Application Default Credentials, or the file
// GHOST_WISPR_GOOGLE_CREDENTIALS_FILE names; GHOST_WISPR_LIVE_TTS_LOCATION
// chooses its location ("us" by default; "global" to compare). Each engine
// takes GHOST_WISPR_LIVE_TTS_MODEL (aura-2-harmonia-en and
// gemini-3.8-flash-tts by default) and GHOST_WISPR_LIVE_TTS_VOICE.
func TestLiveTimeToFirstAudio(t *testing.T) {
	engine, _ := liveEngine(t, true)
	waits := make([]time.Duration, 0, len(liveSentences))
	for i, text := range liveSentences {
		wait := streamFirstAudio(t, engine, text)
		waits = append(waits, wait)
		t.Logf("%s: Stream %2d: first audio after %v (%q)", engine.Name(), i+1, wait.Round(time.Millisecond), text)
	}
	logMedian(t, engine.Name(), "time to first audio", waits)
}

// TestLiveFirstStreamTimeToFirstAudio measures, against the real service,
// the first Stream of ten fresh engines, as the first speech after a long
// quiet meets it: it pays the sign-in and the dial. It runs as
// TestLiveTimeToFirstAudio does.
func TestLiveFirstStreamTimeToFirstAudio(t *testing.T) {
	waits := make([]time.Duration, 0, len(liveSentences))
	for i, text := range liveSentences {
		engine, conns := liveEngine(t, i == 0)
		wait := streamFirstAudio(t, engine, text)
		waits = append(waits, wait)
		t.Logf("%s: engine %2d: first audio %v after its first Stream, which went out on %s (%q)",
			engine.Name(), i+1, wait.Round(time.Millisecond), conns.describe(), text)
	}
	logMedian(t, "first Stream", "time to first audio", waits)
}
