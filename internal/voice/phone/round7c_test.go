package phone

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The tests of Sol's seventh review, lane C (round 7 of sjawhar/ghost-wispr
// #361, INFRA-10431), that still hold: the page's input latency widens the
// margin a plain yes must begin after the end. The timing of a yes and the
// line that asks Sami to say yes again are round 9's (gate_test.go,
// prompt_test.go). Their helpers start with r7c.

// r7cWrite writes n frames to sp, 10 ms a write: a loud 200 Hz tone, or
// samples of 1 and -1, which are audio but no loud audio.
func r7cWrite(t *testing.T, sp *Speaker, n int, loud bool) {
	t.Helper()
	frame := make([]int16, SpeakerRate/100)
	for k := 0; k < n; k += len(frame) {
		for i := range frame {
			frame[i] = int16(1 - 2*(i%2))
			if loud {
				frame[i] = int16(4634 * math.Sin(2*math.Pi*200*float64(k+i)/SpeakerRate))
			}
		}
		if err := sp.Write(frame); err != nil {
			t.Fatal(err)
		}
	}
}

// r7cCount is how many audit events are named event.
func r7cCount(a *Audit, event string) int {
	n := 0
	for _, e := range a.Events() {
		if e.Event == event {
			n++
		}
	}
	return n
}

// r7cLast is the fields of the last audit event named event, or nil.
func r7cLast(a *Audit, event string) map[string]any {
	var fields map[string]any
	for _, e := range a.Events() {
		if e.Event == event {
			fields = e.Fields
		}
	}
	return fields
}

// TestThePagesInputLatencyWidensTheYesMargin fails if the microphone's
// input latency the page reports over its socket does not set the
// threshold a plain yes must begin after the end (thresholdOf: 300 ms and
// the larger of 300 ms and the latency, with no cap since Sol's ninth
// review, finding 4), or if a negative or missing latency is taken as
// given, or replaces a good one. A huge one counts up to pageLatencyMax.
// The control: with no latency message, the threshold is 600 ms.
func TestThePagesInputLatencyWidensTheYesMargin(t *testing.T) {
	const good = `{"type":"latency","input":0.1,"output":0.02,"base":0.01}`
	for _, tc := range []struct {
		name    string
		sent    []string
		margin  int64
		latency any
		logged  map[string]any // the page_latency audit of the last message, when set
	}{
		{"a headset's 100 ms", []string{good}, 600, int64(100), map[string]any{"input_ms": int64(100), "output_ms": int64(20), "base_ms": int64(10)}},
		{"500 ms, past the old cap", []string{`{"type":"latency","input":0.5,"output":0.02,"base":0.01}`}, 800, int64(500), nil},
		{"a negative latency", []string{`{"type":"latency","input":-0.1,"output":0.02,"base":0.01}`}, 600, "none", nil},
		{"no latency the browser gives", []string{`{"type":"latency","input":null,"output":null,"base":null}`}, 600, "none",
			map[string]any{"input_ms": "none", "output_ms": "none", "base_ms": "none"}},
		{"a huge latency", []string{`{"type":"latency","input":1e300,"output":0.02,"base":0.01}`}, 10300, int64(10000), nil},
		{"a good latency, then a negative one", []string{good, `{"type":"latency","input":-0.1,"output":0.02,"base":0.01}`}, 600, int64(100), nil},
		{"control: no latency message", nil, 600, "none", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, testOutcomes())
			conv := newFakeConv()
			var mu sync.Mutex
			var call *Call
			s, err := NewServer(ServerConfig{PathToken: testToken, Logins: []string{testLogin}, Engine: "test", Logf: t.Logf,
				NewCall: func(ctx context.Context, send func(bool, []byte) error, seed voice.Seed) (*Call, error) {
					c, err := StartCall(ctx, &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit, Send: send, Seed: seed,
						SessionID: "test", Logf: t.Logf})
					mu.Lock()
					call = c
					mu.Unlock()
					return c, err
				}})
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(s)
			t.Cleanup(srv.Close)
			h := http.Header{}
			h.Set(LoginHeader, testLogin)
			h.Set("Origin", srv.URL)
			conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/"+testToken+"/ws", h)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			t.Cleanup(func() { _ = conn.Close() })
			go func() {
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			}()
			waitFor(t, "the call to start", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return call != nil
			})
			for i, msg := range tc.sent {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "the call to take the page's latencies", func() bool { return r7cCount(f.cfg.Audit, "page_latency") > i })
			}
			if tc.logged != nil {
				got := r7cLast(f.cfg.Audit, "page_latency")
				for k, v := range tc.logged {
					if got[k] != v {
						t.Errorf("page_latency %s = %v; want %v (%v)", k, got[k], v, got)
					}
				}
			}
			mu.Lock()
			c := call
			mu.Unlock()
			c.mu.Lock()
			route := c.route
			c.mu.Unlock()
			got := any("none")
			if route.inputOK {
				got = route.input.Milliseconds()
			}
			if margin := thresholdOf(route, echoFound{}).t.Milliseconds(); margin != tc.margin || got != tc.latency {
				t.Errorf("threshold %d ms, input latency %v; want %d ms, %v", margin, got, tc.margin, tc.latency)
			}
		})
	}
}

// TestThePageReportsItsLatencies fails if the page does not send the
// server, as each socket opens, the microphone track's input latency and
// the audio context's output and base latencies, which widen the margin a
// yes must begin after the end (Call.Latency). The control: the page's play
// report, which the same reading must find.
func TestThePageReportsItsLatencies(t *testing.T) {
	js, err := page.ReadFile("page/app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	if !strings.Contains(src, `send({ type: "played"`) {
		t.Fatal("control: the page's play report is not in app.js")
	}
	for _, want := range []string{`type: "latency"`, "track.getSettings()", "settings.latency", "audio.baseLatency", "latency(sock, audio, track);",
		"connect(node, audio, stream.getAudioTracks()[0])"} {
		if !strings.Contains(src, want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
}
