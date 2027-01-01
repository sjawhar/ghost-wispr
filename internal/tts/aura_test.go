package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/providererr"
)

// fakeSpeak is Deepgram's /v1/speak WebSocket as a test sees it: it keeps each
// connection's query and Authorization header and every message the client
// sent, and answers through onMessage. Its url is the http:// URL a provider
// names, which the engine dials as ws://.
type fakeSpeak struct {
	url       string
	onMessage func(c *speakConn, typ, text string)

	mu      sync.Mutex
	queries []url.Values
	auths   []string
	got     []string // "Speak <text>", "Flush", "Clear", "Close", across connections in order
	ended   []chan struct{}
}

// speakConn is one connection to the fake, safe for concurrent writes.
type speakConn struct {
	n   int // 1 for the first connection
	ws  *websocket.Conn
	wmu sync.Mutex
}

func (c *speakConn) audio(pcm []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws.WriteMessage(websocket.BinaryMessage, pcm)
}

func (c *speakConn) send(msg string) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws.WriteMessage(websocket.TextMessage, []byte(msg))
}

func (c *speakConn) closeWith(code int, reason string) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	_ = c.ws.Close()
}

func startSpeak(t *testing.T, onMessage func(c *speakConn, typ, text string)) *fakeSpeak {
	t.Helper()
	f := &fakeSpeak{onMessage: onMessage}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ended := make(chan struct{})
		f.mu.Lock()
		f.queries = append(f.queries, r.URL.Query())
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		f.ended = append(f.ended, ended)
		n := len(f.queries)
		f.mu.Unlock()
		defer close(ended)
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		c := &speakConn{n: n, ws: ws}
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var m struct{ Type, Text string }
			_ = json.Unmarshal(data, &m)
			entry := m.Type
			if m.Type == "Speak" {
				entry += " " + m.Text
			}
			f.mu.Lock()
			f.got = append(f.got, entry)
			f.mu.Unlock()
			if m.Type == "Close" {
				return
			}
			f.onMessage(c, m.Type, m.Text)
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *fakeSpeak) received() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

func (f *fakeSpeak) connections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

func (f *fakeSpeak) waitEnded(t *testing.T, n int) {
	t.Helper()
	f.mu.Lock()
	ended := f.ended[n-1]
	f.mu.Unlock()
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatalf("connection %d still open 2 s later", n)
	}
}

// speakBack is a Deepgram that, on each Flush, sends the audio of the text
// spoken since the last one, in two messages split mid-sample, then Flushed.
// The fake serves each connection on its own goroutine, and a test can open
// more than one, so its state is behind a lock.
func speakBack(audioOf map[string][]byte) func(c *speakConn, typ, text string) {
	var mu sync.Mutex
	var pending string
	seq := 0
	return func(c *speakConn, typ, text string) {
		mu.Lock()
		defer mu.Unlock()
		switch typ {
		case "Speak":
			pending = text
		case "Flush":
			if pcm := audioOf[pending]; len(pcm) > 0 {
				half := len(pcm)/2 | 1
				_ = c.audio(pcm[:half])
				_ = c.audio(pcm[half:])
			}
			_ = c.send(fmt.Sprintf(`{"type":"Flushed","sequence_id":%d}`, seq))
			seq++
		}
	}
}

// deepgramAt is a Deepgram provider at url, signed in with testKey.
func deepgramAt(url string) *config.Provider {
	return &config.Provider{API: config.APIDeepgram, URL: url, Auth: keyAuth()}
}

// newTestAura is the Aura-2 engine of the fake's Deepgram, in Harmonia's
// voice.
func newTestAura(t *testing.T, f *fakeSpeak) Engine {
	t.Helper()
	a, err := NewEngine(testProvider(t, deepgramAt(f.url), nil), "aura-2-harmonia-en", "")
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return a
}

// TestAuraAsksForLinear16At24kHzOptedOutWithTheKey fails if the socket does
// not ask for headerless PCM16 at 24 kHz in the model's voice, does not
// keep the text out of Deepgram's model training (mip_opt_out=true), or does
// not present the provider's key as a Deepgram token.
func TestAuraAsksForLinear16At24kHzOptedOutWithTheKey(t *testing.T) {
	f := startSpeak(t, speakBack(nil))
	a := newTestAura(t, f)
	if a.Format() != mono24k {
		t.Fatalf("Format = %+v, want PCM16 mono at 24 kHz", a.Format())
	}
	if _, err := streamed(context.Background(), a, "hello"); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queries) == 0 {
		t.Fatal("no connection reached Deepgram")
	}
	q := f.queries[0]
	for key, want := range map[string]string{
		"model":       "aura-2-harmonia-en",
		"encoding":    "linear16",
		"sample_rate": "24000",
		"mip_opt_out": "true",
	} {
		if got := q.Get(key); got != want {
			t.Errorf("query %s = %q, want %q", key, got, want)
		}
	}
	if f.auths[0] != "Token "+testKey {
		t.Errorf("Authorization = %q, want the provider's key as a Deepgram token", f.auths[0])
	}
}

// TestAuraSpeaksInTheVoiceItIsGiven fails if a voice given to an Aura engine
// does not replace the model on the socket: each Aura-2 voice is a model.
func TestAuraSpeaksInTheVoiceItIsGiven(t *testing.T) {
	f := startSpeak(t, speakBack(nil))
	a, err := NewEngine(testProvider(t, deepgramAt(f.url), nil), "aura-2-harmonia-en", "aura-2-thalia-en")
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := streamed(context.Background(), a, "hello"); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queries) != 1 || f.queries[0].Get("model") != "aura-2-thalia-en" {
		t.Fatalf("queries %v, want one socket asking for model aura-2-thalia-en", f.queries)
	}
}

// TestAuraStreamsEachTextOnASocketOfItsOwn fails if a Stream does not dial a
// socket of its own, send its text and a Flush on it, emit the audio Deepgram
// sends back, then tell Deepgram with Close and end the socket.
func TestAuraStreamsEachTextOnASocketOfItsOwn(t *testing.T) {
	audioOf := map[string][]byte{"Twelve open issues.": ramp(0, 2001), "Three are blocked.": ramp(90, 1501)}
	f := startSpeak(t, speakBack(audioOf))
	a := newTestAura(t, f)
	for i, text := range []string{"Twelve open issues.", "Three are blocked."} {
		got, err := streamed(context.Background(), a, text)
		if err != nil {
			t.Fatalf("Stream %q: %v", text, err)
		}
		if !bytes.Equal(got, audioOf[text]) {
			t.Fatalf("Stream %q emitted %d bytes, want the %d Deepgram sent", text, len(got), len(audioOf[text]))
		}
		f.waitEnded(t, i+1)
	}
	want := []string{"Speak Twelve open issues.", "Flush", "Close", "Speak Three are blocked.", "Flush", "Close"}
	if got := f.received(); !slices.Equal(got, want) {
		t.Fatalf("Deepgram got %q, want %q", got, want)
	}
	if n := f.connections(); n != 2 {
		t.Fatalf("Deepgram had %d connections, want one for each Stream", n)
	}
}

// TestAuraStreamEndsWhenEmitFails fails if a Stream whose emit refuses the
// audio waits for the rest of the text, or leaves its socket open, instead of
// returning emit's error at once and closing the socket with Close alone.
func TestAuraStreamEndsWhenEmitFails(t *testing.T) {
	var streaming sync.WaitGroup
	t.Cleanup(streaming.Wait)
	f := startSpeak(t, func(c *speakConn, typ, _ string) {
		if typ != "Flush" {
			return
		}
		streaming.Go(func() {
			for c.audio(ramp(0, 960)) == nil {
				time.Sleep(10 * time.Millisecond)
			}
		})
	})
	refused := errors.New("the speaker refused the audio")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	said := make(chan error, 1)
	go func() {
		said <- newTestAura(t, f).Stream(ctx, "a long answer", func([]byte) error { return refused })
	}()
	var err error
	select {
	case err = <-said:
	case <-time.After(3 * time.Second):
		// End the Stream, so its socket and the fake's sender end too.
		cancel()
		t.Fatalf("Stream still streaming 3 s after emit failed; cancelled, it returned %v", <-said)
	}
	if !errors.Is(err, refused) {
		t.Fatalf("Stream = %v, want emit's error", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Stream took %v to return after emit failed", took)
	}
	f.waitEnded(t, 1)
	if want := []string{"Speak a long answer", "Flush", "Close"}; !slices.Equal(f.received(), want) {
		t.Fatalf("Deepgram got %q, want %q", f.received(), want)
	}
}

// TestAuraFailureFailsTheStream fails if a socket Deepgram ends with an error
// does not fail the Stream with Deepgram's close code, or keeps Deepgram's
// reason, which can quote the text spoken.
func TestAuraFailureFailsTheStream(t *testing.T) {
	f := startSpeak(t, func(c *speakConn, typ, _ string) {
		if typ == "Flush" {
			c.closeWith(websocket.CloseInternalServerErr, "synthesis unavailable for "+auraPlanted)
		}
	})
	_, err := streamed(context.Background(), newTestAura(t, f), "hello")
	if err == nil || !strings.Contains(err.Error(), "code 1011") || strings.Contains(err.Error(), "synthesis unavailable") {
		t.Fatalf("Stream = %v, want Deepgram's close code and not its reason", err)
	}
}

// auraPlanted stands for a meeting's words in what Deepgram answers.
const auraPlanted = "quokkaplantedroomword"

// TestAuraStallFailsTheStreamWithDeepgramsWarning fails if a Stream waits
// for good on a Flush Deepgram never answers, or its error does not name the
// warning's code Deepgram sent instead, or keeps the warning's text.
func TestAuraStallFailsTheStreamWithDeepgramsWarning(t *testing.T) {
	stall := auraStallTimeout
	auraStallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { auraStallTimeout = stall })
	f := startSpeak(t, func(c *speakConn, typ, _ string) {
		if typ == "Flush" {
			_ = c.send(`{"type":"Warning","description":"Too many Flush messages for ` + auraPlanted + `","code":"FLUSH_LIMIT"}`)
		}
	})
	a := newTestAura(t, f)
	said := make(chan error, 1)
	go func() {
		_, err := streamed(context.Background(), a, "hello")
		said <- err
	}()
	select {
	case err := <-said:
		if err == nil || !strings.Contains(err.Error(), "FLUSH_LIMIT") || strings.Contains(err.Error(), "Too many Flush") {
			t.Fatalf("Stream = %v, want an error naming Deepgram's warning code and not its text", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stream still waiting 3 s on a Flush Deepgram never answered")
	}
}

// TestAuraRefusedHandshakeKeepsOnlyItsStatus fails if Deepgram's refusal of
// the socket keeps its status text or its dg-error header, which can quote
// the text asked for, instead of the status code alone; or is no
// providererr.Error of the provider's answer, named as the config names the
// provider, which the speak API's tts warning reads.
func TestAuraRefusedHandshakeKeepsOnlyItsStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("dg-error", "Could not speak "+auraPlanted)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	a, err := NewEngine(testProvider(t, deepgramAt(server.URL), nil), "aura-2-harmonia-en", "")
	if err != nil {
		t.Fatal(err)
	}
	err = a.Stream(context.Background(), "hello", func([]byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || strings.Contains(err.Error(), auraPlanted) || strings.Contains(err.Error(), "Bad Request") {
		t.Fatalf("Stream = %v, want the refusal's status code alone", err)
	}
	var refusal *providererr.Error
	if !errors.As(err, &refusal) || refusal.Provider != "tts" || refusal.Status != http.StatusBadRequest {
		t.Fatalf("Stream = %v (%#v), want a providererr.Error of the provider tts's HTTP 400", err, refusal)
	}
}

// TestAuraWithoutItsKeyDoesNotDial fails if a Stream dials a Deepgram
// provider whose key is not set, or its failure does not say so.
func TestAuraWithoutItsKeyDoesNotDial(t *testing.T) {
	f := startSpeak(t, speakBack(nil))
	p := deepgramAt(f.url)
	p.Auth.Env = "EXAMPLE_UNSET_KEY"
	a, err := NewEngine(testProvider(t, p, nil), "aura-2-harmonia-en", "")
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if _, err := streamed(context.Background(), a, "hello"); err == nil || !strings.Contains(err.Error(), "not set") {
		t.Fatalf("Stream = %v, want a failure saying the key is not set", err)
	}
	if n := f.connections(); n != 0 {
		t.Fatalf("Deepgram had %d connections, want none without a key", n)
	}
}

// TestAnOpenAuraSocketSpeaksEachTextOverOneConnection fails if an AuraConn
// dials more than once for two texts, or does not emit each text's audio,
// whole and in order, before Speak returns: the phone keeps one socket warm
// for a call, and plays a proposal as its audio comes (INFRA-10431). The
// control is Stream, which dials a socket for each text.
func TestAnOpenAuraSocketSpeaksEachTextOverOneConnection(t *testing.T) {
	audioOf := map[string][]byte{"Proposal one.": ramp(0, 2001), "Proposal two.": ramp(90, 1501)}
	f := startSpeak(t, speakBack(audioOf))
	a, ok := newTestAura(t, f).(*Aura)
	if !ok {
		t.Fatal("the Deepgram engine is not an *Aura")
	}
	conn, err := a.Open(context.Background())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, text := range []string{"Proposal one.", "Proposal two."} {
		var got []byte
		if err := conn.Speak(context.Background(), text, func(pcm []byte) error { got = append(got, pcm...); return nil }); err != nil {
			t.Fatalf("Speak(%q): %v", text, err)
		}
		if !bytes.Equal(got, audioOf[text]) {
			t.Fatalf("Speak(%q) emitted %d bytes, want its %d", text, len(got), len(audioOf[text]))
		}
	}
	if n := f.connections(); n != 1 {
		t.Fatalf("two texts took %d connections, want one", n)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.waitEnded(t, 1)
	for _, text := range []string{"Proposal one.", "Proposal two."} {
		if _, err := streamed(context.Background(), a, text); err != nil {
			t.Fatalf("control: Stream(%q): %v", text, err)
		}
	}
	if n := f.connections(); n != 3 {
		t.Fatalf("control: two Streams after the socket took %d connections in all, want 3", n)
	}
}

// auraEndless streams a text on a fake Deepgram whose answer to the Flush,
// after one audio message, is send every 200 ms for ever and no Flushed:
// it returns the Stream's error, or fails the test when the Stream still
// runs 3 s later, as no Warning or audio may keep it waiting (Sol's tenth
// review of #361, finding 8).
func auraEndless(t *testing.T, send func(c *speakConn) error) error {
	t.Helper()
	var streaming sync.WaitGroup
	t.Cleanup(streaming.Wait)
	f := startSpeak(t, func(c *speakConn, typ, _ string) {
		if typ != "Flush" {
			return
		}
		streaming.Go(func() {
			if c.audio(ramp(0, 960)) != nil {
				return
			}
			for {
				time.Sleep(200 * time.Millisecond)
				if send(c) != nil {
					return
				}
			}
		})
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	said := make(chan error, 1)
	go func() {
		_, err := streamed(ctx, newTestAura(t, f), "hello")
		said <- err
	}()
	select {
	case err := <-said:
		return err
	case <-time.After(3 * time.Second):
		// End the Stream, so its socket and the fake's sender end too.
		cancel()
		t.Fatalf("Stream still waiting 3 s after its Flush; cancelled, it returned %v", <-said)
		return nil
	}
}

// TestAWarningDoesNotKeepAStreamWaiting fails if a Deepgram that, after the
// first audio of a text, sends a Warning every 200 ms and never its audio's
// end keeps the Stream waiting: a Warning must not restart the wait for
// audio, auraStallTimeout, here 300 ms (Sol's tenth review of #361, finding
// 8: a Warning every 4 s kept a proposal's clip waiting for good). The
// error must name the warning's code.
func TestAWarningDoesNotKeepAStreamWaiting(t *testing.T) {
	stall := auraStallTimeout
	auraStallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { auraStallTimeout = stall })
	err := auraEndless(t, func(c *speakConn) error {
		return c.send(`{"type":"Warning","description":"Slow synthesis for ` + auraPlanted + `","code":"SLOW"}`)
	})
	if err == nil || !strings.Contains(err.Error(), "SLOW") {
		t.Fatalf("Stream = %v; want it to fail, naming Deepgram's warning code", err)
	}
}

// TestAudioWithNoEndDoesNotKeepAStreamWaiting fails if a Deepgram that sends
// audio every 200 ms for ever, and never its Flushed, keeps the Stream
// waiting past its deadline (auraDeadline: 5 characters at 10 a second and
// auraStallTimeout, here 300 ms, 0.8 s in all), which no message extends
// (Sol's tenth review of #361, finding 8).
func TestAudioWithNoEndDoesNotKeepAStreamWaiting(t *testing.T) {
	stall := auraStallTimeout
	auraStallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { auraStallTimeout = stall })
	if err := auraEndless(t, func(c *speakConn) error { return c.audio(ramp(0, 960)) }); err == nil {
		t.Fatal("Stream of audio that never ended returned no error")
	}
}

// TestAStreamWithAWarningAndASlowOutputEnds fails if a normal text's
// Stream fails: the controls of the deadlines above. Deepgram sends audio,
// a Warning, more audio and its Flushed; with an emit of 400 ms a message
// (a slow Output, whose pace is not Deepgram's and does not count against
// auraDeadline, here 0.8 s), it sends three audio messages 200 ms apart.
func TestAStreamWithAWarningAndASlowOutputEnds(t *testing.T) {
	stall := auraStallTimeout
	auraStallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { auraStallTimeout = stall })
	t.Run("control: a Warning inside the audio", func(t *testing.T) {
		f := startSpeak(t, func(c *speakConn, typ, _ string) {
			if typ != "Flush" {
				return
			}
			_ = c.audio(ramp(0, 960))
			_ = c.send(`{"type":"Warning","description":"Slow synthesis","code":"SLOW"}`)
			_ = c.audio(ramp(64, 960))
			_ = c.send(`{"type":"Flushed","sequence_id":0}`)
		})
		got, err := streamed(context.Background(), newTestAura(t, f), "hello")
		if err != nil || len(got) != 2*960 {
			t.Fatalf("Stream = %d bytes, %v; want both audio messages and no error", len(got), err)
		}
	})
	t.Run("control: a slow Output", func(t *testing.T) {
		var streaming sync.WaitGroup
		t.Cleanup(streaming.Wait)
		f := startSpeak(t, func(c *speakConn, typ, _ string) {
			if typ != "Flush" {
				return
			}
			streaming.Go(func() {
				for i := range 3 {
					if i > 0 {
						time.Sleep(200 * time.Millisecond)
					}
					if c.audio(ramp(0, 960)) != nil {
						return
					}
				}
				_ = c.send(`{"type":"Flushed","sequence_id":0}`)
			})
		})
		n := 0
		err := newTestAura(t, f).Stream(context.Background(), "hello", func([]byte) error {
			time.Sleep(400 * time.Millisecond)
			n++
			return nil
		})
		if err != nil || n != 3 {
			t.Fatalf("Stream emitted %d audio messages, %v; want 3 and no error", n, err)
		}
	})
}
