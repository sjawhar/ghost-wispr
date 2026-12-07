package main

// The transcript measurement's reconnect (liveTranscriptStreamer): on the office Pi on 2026-12-07,
// Deepgram reset the connection 5.6 h into a 10.65 h stream, and the whole measurement ended
// UNKNOWN. A stream that drops now resumes on a new connection at a file boundary, and its score is
// the score of a stream that never dropped. These tests run the measurement against a fake
// Deepgram that answers each corpus file's audio with scripted results and resets the TCP
// connection at a set point of the corpus.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"
	interfaces "github.com/deepgram/deepgram-go-sdk/v3/pkg/client/interfaces"
	"github.com/dvonthenen/websocket"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// The reconnect corpus: four files of reconnectFileSamples (2.015 s), file i's every sample
// 1000*(i+1), so a fake Deepgram reads from a connection's first sample which file it starts with.
// The boundary between files 1 and 2, at 4.030 s, falls inside call 100 (4.020 to 4.040 s).
const (
	reconnectFiles       = 4
	reconnectFileSamples = 32240
)

// reconnectFileStart is the corpus second where file starts.
func reconnectFileStart(file int) float64 {
	return float64(file*reconnectFileSamples) / local.SampleRate
}

func reconnectCalls() []expectedCall {
	calls := make([]expectedCall, transcriptMinimumCalls)
	for k := range calls {
		from := .02 + .04*float64(k)
		calls[k] = expectedCall{From: from, To: from + .02}
	}
	return calls
}

// reconnectScript is what the fake Deepgram hears in the corpus, in corpus seconds, in the order it
// answers: each call "Wispr, status?", but every seventh from the fourth "Whisper isn't for 40.",
// which only the position-off rule hears, and call 124, which ends at the keyterms-on stream's cut
// (5.0 s), "Wispr, status? Ghost"; a false wake between calls 101 and 102; and the ordinary
// "whisper" that is the position-off control's false wake.
func reconnectScript() []timedText {
	var script []timedText
	for k, call := range reconnectCalls() {
		result := timedText{From: call.From, To: call.To, Text: "Wispr, status?", Final: true,
			Words: []timedWord{{From: call.From, To: call.To, Text: "Wispr,"}}}
		switch {
		case k%7 == 3:
			result.Text = "Whisper isn't for 40."
			result.Words = []timedWord{{From: call.From, To: call.From + .01, Text: "Whisper"}, {From: call.From + .01, To: call.To, Text: "isn't"}}
		case k == 124:
			result.Text = "Wispr, status? Ghost"
			result.Words = []timedWord{{From: call.From, To: call.From + .01, Text: "Wispr,"},
				{From: call.From + .01, To: call.From + .015, Text: "status?"}, {From: call.From + .015, To: call.To, Text: "Ghost"}}
		}
		script = append(script, result)
	}
	script = append(script,
		timedText{From: 4.081, To: 4.095, Text: "Wispr, what time is it?", Final: true, Words: []timedWord{{From: 4.081, To: 4.09, Text: "Wispr,"}}},
		timedText{From: 6.041, To: 6.058, Text: "We should whisper it quietly.", Final: true, Words: []timedWord{{From: 6.045, To: 6.05, Text: "whisper"}}})
	slices.SortStableFunc(script, func(a, b timedText) int {
		switch {
		case a.To < b.To:
			return -1
		case a.To > b.To:
			return 1
		}
		return 0
	})
	return script
}

func reconnectInputs(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	audio := filepath.Join(root, "audio")
	for i := range reconnectFiles {
		pcm := make([]int16, reconnectFileSamples)
		for j := range pcm {
			pcm[j] = int16(1000 * (i + 1))
		}
		writeListenerWAV(t, audio, fmt.Sprintf("%d.wav", i), pcm)
	}
	data, err := json.Marshal(reconnectCalls())
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(root, "calls.json")
	if err := os.WriteFile(calls, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return audio, calls
}

// resettingDeepgram is a fake Deepgram live endpoint. It answers each connection's audio with the
// results of reconnectScript that lie wholly inside what the connection heard, each once the audio
// passed its end, timed from the connection's first sample, and replies to Finalize and
// CloseStream as Deepgram does. drops["on"] and drops["off"] give, for the streams with and
// without keyterms, the corpus second at which each of their connections in turn is reset (a TCP
// reset, as Deepgram reset the Pi's); a connection past the list is never reset. A connection that
// replaces a reset one hears the stretch its predecessor answered differently, as a new connection
// of Deepgram's may: each call written "Whisper isn't for 40." it hears as "Wispr, status?", and it
// hears a false wake there that its predecessor did not (reheard). Scored from both connections,
// that stretch would hear more calls and more false wakes than a stream that never dropped. It
// also ends its results elsewhere: the last result its predecessor answered and the next are one
// result, so one result holds a wake before the cut and a call after it, and in the keyterms-on
// stream "Ghost Wispr" across the cut (call 124's "Ghost" before it, call 125's "Wispr" after).
type resettingDeepgram struct {
	mu       sync.Mutex
	drops    map[string][]float64
	dialed   map[string]int
	starts   map[string][]float64 // each connection's first corpus second, in dial order
	answered map[string]float64   // the end of the last result sent on each stream's last connection
}

// reheard are the false wakes only a connection that hears a stretch again hears: one in the
// stretch each reconnect of TestMeasureTranscriptScoresADroppedStreamAsOneThatNeverDropped sends again.
var reheard = []timedText{
	{From: 3.001, To: 3.015, Text: "Wispr, what's up?", Final: true, Words: []timedWord{{From: 3.001, To: 3.01, Text: "Wispr,"}}},
	{From: 4.481, To: 4.495, Text: "Wispr, what's up?", Final: true, Words: []timedWord{{From: 4.481, To: 4.49, Text: "Wispr,"}}},
}

func startResettingDeepgram(t *testing.T, drops map[string][]float64) (*resettingDeepgram, string) {
	t.Helper()
	fake := &resettingDeepgram{drops: drops, dialed: map[string]int{}, starts: map[string][]float64{}, answered: map[string]float64{}}
	script := append(reconnectScript(), reheard...)
	slices.SortStableFunc(script, func(a, b timedText) int { return cmp.Compare(a.To, b.To) })
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode := "off"
		if r.URL.Query().Has("keyterm") {
			mode = "on"
		}
		fake.mu.Lock()
		n := fake.dialed[mode]
		fake.dialed[mode]++
		dropAt := -1.0
		if n < len(fake.drops[mode]) {
			dropAt = fake.drops[mode][n]
		}
		before := fake.answered[mode] // what the connection this one replaces answered
		fake.mu.Unlock()
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		start, received, next := -1.0, 0, 0
		var held *timedText // the predecessor's last answered result, which a replacing connection joins to the next
		for {
			kind, message, err := c.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.TextMessage {
				switch {
				case strings.Contains(string(message), `"Finalize"`):
					_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"Results","is_final":true,"from_finalize":true,"channel":{"alternatives":[{"transcript":""}]}}`))
				case strings.Contains(string(message), `"CloseStream"`):
					_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
					return
				}
				continue
			}
			if len(message) < 2 {
				continue
			}
			if start < 0 {
				file := int(int16(binary.LittleEndian.Uint16(message)))/1000 - 1
				start = reconnectFileStart(file)
				fake.mu.Lock()
				fake.starts[mode] = append(fake.starts[mode], start)
				fake.mu.Unlock()
			}
			received += len(message) / 2
			heard := start + float64(received)/local.SampleRate
			for ; next < len(script) && script[next].To <= heard; next++ {
				result := script[next]
				again := n > 0 && result.To <= before
				if result.From < start-1e-9 || slices.ContainsFunc(reheard, func(r timedText) bool { return r.From == result.From }) && !again {
					continue
				}
				if again && result.Text == "Whisper isn't for 40." {
					result.Text, result.Words = "Wispr, status?", []timedWord{{From: result.From, To: result.To, Text: "Wispr,"}}
				}
				if n > 0 && held == nil && result.To == before {
					held = &result
					continue
				}
				if held != nil {
					result = timedText{From: held.From, To: result.To, Text: held.Text + " " + result.Text, Final: true,
						Words: append(slices.Clone(held.Words), result.Words...)}
					held = nil
				}
				_ = c.WriteMessage(websocket.TextMessage, fakeDeepgramResult(result, start))
				fake.mu.Lock()
				fake.answered[mode] = result.To
				fake.mu.Unlock()
			}
			if dropAt >= 0 && heard >= dropAt {
				// Deepgram's results reach the client before its reset, as they reached the Pi's.
				time.Sleep(200 * time.Millisecond)
				if tcp, ok := c.UnderlyingConn().(*net.TCPConn); ok {
					_ = tcp.SetLinger(0)
				}
				_ = c.UnderlyingConn().Close()
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return fake, "ws://" + srv.Listener.Addr().String()
}

// fakeDeepgramResult is result as Deepgram sends it on a connection whose audio started at start.
func fakeDeepgramResult(result timedText, start float64) []byte {
	words := make([]map[string]any, 0, len(result.Words))
	for _, word := range result.Words {
		words = append(words, map[string]any{"word": strings.ToLower(strings.Trim(word.Text, ",.?")), "punctuated_word": word.Text,
			"start": word.From - start, "end": word.To - start})
	}
	data, _ := json.Marshal(map[string]any{
		"type": "Results", "is_final": result.Final, "speech_final": result.Final,
		"start": result.From - start, "duration": result.To - result.From,
		"channel": map[string]any{"alternatives": []map[string]any{{"transcript": result.Text, "words": words}}},
	})
	return data
}

func (f *resettingDeepgram) connections(mode string) (int, []float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dialed[mode], slices.Clone(f.starts[mode])
}

// reconnectStreamer is the live streamer on the fake Deepgram at host, sending as fast as the
// socket takes the audio and reconnecting at once.
func reconnectStreamer(host string) *liveTranscriptStreamer {
	return &liveTranscriptStreamer{
		open: func(_ context.Context, keyterms []string) (measurementSocketOpener, error) {
			options := &interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16",
				SampleRate: local.SampleRate, Channels: 1, InterimResults: true, Keyterm: keyterms}
			return func(ctx context.Context, callback api.LiveMessageCallback) (measurementSocket, error) {
				return dialDeepgramLive(ctx, "test-key", &interfaces.ClientOptions{Host: host, EnableKeepAlive: true}, options, callback, time.Second)
			}, nil
		},
		paceFrom: func() time.Time { return time.Time{} },
	}
}

func runReconnect(t *testing.T, statusURL, host string, extra ...string) (string, int) {
	t.Helper()
	audio, calls := reconnectInputs(t)
	var out bytes.Buffer
	code := runMeasureTranscriptFor(append([]string{"-status-url", statusURL, "-audio", audio, "-calls", calls}, extra...), &out, &out, reconnectStreamer(host))
	return out.String(), code
}

// withoutReconnects is out without its reconnect lines.
func withoutReconnects(out string) string {
	var kept []string
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "reconnect ") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

func reconnectLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "reconnect ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestMeasureTranscriptScoresADroppedStreamAsOneThatNeverDropped is the reconnect's control: the
// same corpus, once with no reset and once with each stream's first connection reset, gives the
// same lines and exit code but for one reconnect line each. The keyterms-on stream drops at 5.0 s,
// in file 2 (4.030 to 6.045 s), past call 100, which crosses the boundary at 4.030 s, and past
// the false wake at 4.081 s: its new connection starts at file 2 and hears that false wake again,
// and the old connection's results own all that starts before the cut, so neither counts twice.
// The keyterms-off stream drops once it heard file 1's last 100 ms frame, at 4.030 s, inside call
// 100 and before its result: its cut is call 99's end, and its new connection starts at file 1 and
// hears call 100 whole.
func TestMeasureTranscriptScoresADroppedStreamAsOneThatNeverDropped(t *testing.T) {
	_, steady := startResettingDeepgram(t, nil)
	want, wantCode := runReconnect(t, safeMeasureStatus(t), steady)
	if !strings.Contains(want, "keyterms=on position=on audio_files=4 ") || len(reconnectLines(want)) != 0 {
		t.Fatalf("the run with no reset:\n%s", want)
	}

	fake, dropping := startResettingDeepgram(t, map[string][]float64{"on": {5.0}, "off": {reconnectFileStart(2)}})
	got, gotCode := runReconnect(t, safeMeasureStatus(t), dropping)

	if gotCode != wantCode || withoutReconnects(got) != withoutReconnects(want) {
		t.Fatalf("the run with resets = exit %d:\n%s\nwant, as with no reset, exit %d:\n%s", gotCode, got, wantCode, want)
	}
	lines := reconnectLines(got)
	if len(lines) != 2 ||
		!strings.HasPrefix(lines[0], "reconnect keyterms=on n=1 ") || !strings.Contains(lines[0], " cut=5.000 resume_file=2.wav resume_at=4.030 ") ||
		!strings.HasPrefix(lines[1], "reconnect keyterms=off n=1 ") || !strings.Contains(lines[1], " cut=4.000 resume_file=1.wav resume_at=2.015 ") {
		t.Fatalf("reconnect lines:\n%s\nwant one for each stream, cut at the last final result and resuming at file 2 and at file 1:\n%s", strings.Join(lines, "\n"), got)
	}
	for _, line := range lines {
		if !strings.Contains(line, ` error="`) || strings.Contains(line, ` error=""`) || !strings.Contains(line, " resend_seconds=") || !strings.Contains(line, " sent_to=") {
			t.Fatalf("reconnect line %q lacks the error or the audio to send again", line)
		}
	}
	for mode, wantStart := range map[string]float64{"on": reconnectFileStart(2), "off": reconnectFileStart(1)} {
		if n, starts := fake.connections(mode); n != 2 || len(starts) != 2 || starts[0] != 0 || starts[1] != wantStart {
			t.Fatalf("keyterms=%s connections = %d starting at %v, want 2, the second at %.3f s", mode, n, starts, wantStart)
		}
	}
}

// TestASeamCountsWhatTheOwningConnectionHeard fails if the audio both connections heard is scored
// from both: the new connection (segment 1) starts before the dropped one's cut and hears that
// stretch again, maybe differently, but the dropped connection (segment 0) owns every wake that
// starts before the cut, and the new one only those from it on. Here the new connection hears a
// call the dropped one missed, and a false wake it did not hear, both before the cut: neither
// counts, so the score is the dropped connection's, as it would be had it never dropped.
func TestASeamCountsWhatTheOwningConnectionHeard(t *testing.T) {
	calls := []expectedCall{{From: 4.02, To: 4.04}}
	falseWake := func(segment int, at float64) timedText {
		return timedText{From: at, To: at + .014, Text: "Wispr, what time is it?", Final: true, Segment: segment,
			Words: []timedWord{{From: at, To: at + .009, Text: "Wispr,"}}}
	}
	results := []timedText{
		{From: 4.02, To: 4.04, Text: "Whisper isn't for 40.", Final: true,
			Words: []timedWord{{From: 4.02, To: 4.03, Text: "Whisper"}, {From: 4.03, To: 4.04, Text: "isn't"}}},
		falseWake(0, 4.081),
		{From: 4.02, To: 4.04, Text: "Wispr, status?", Final: true, Segment: 1, Words: []timedWord{{From: 4.02, To: 4.04, Text: "Wispr,"}}},
		falseWake(1, 4.081),
		falseWake(1, 4.5),
		falseWake(1, 5.2),
	}
	score := scoreTranscriptWake(results, []float64{5.0}, calls, true)
	if score.FalseWakes != 2 || score.MissedCalls != 1 {
		t.Fatalf("false wakes=%d missed calls=%d, want 2 (at 4.081 from the dropped connection, at 5.2 from the new one) and 1", score.FalseWakes, score.MissedCalls)
	}
	// The control: scored with no cut to own them by, the same results count the new connection's
	// false wake at 4.5 s and its hearing of the call.
	for i := range results {
		results[i].Segment = 0
	}
	if score := scoreTranscriptWake(results, nil, calls, true); score.FalseWakes != 3 || score.MissedCalls != 0 {
		t.Fatalf("control: false wakes=%d missed calls=%d with no cut, want 3 and 0", score.FalseWakes, score.MissedCalls)
	}
}

// TestAResultAcrossTheCutScoresItsOwnedPart fails if a replacing connection's result that holds
// words on both sides of the cut is scored by its first wake, which may lie before the cut, and not
// by its part from the cut on (Sol's review of #253 at e3caf609): "Ghost" before the cut with
// "Wispr, status?" after it, and an earlier wake before the cut with a call after it. Each part
// from the cut on is what the dropped connection's next result would have held: here, a call.
func TestAResultAcrossTheCutScoresItsOwnedPart(t *testing.T) {
	call := []expectedCall{{From: 4.75, To: 5.95}}
	for name, result := range map[string]timedText{
		"Ghost Wispr across the cut": {From: 4.8, To: 5.95, Text: "Ghost Wispr, status?", Final: true, Segment: 1, Words: []timedWord{
			{From: 4.8, To: 5.0, Text: "Ghost"}, {From: 5.2, To: 5.4, Text: "Wispr,"}, {From: 5.4, To: 5.95, Text: "status?"}}},
		"a wake before the cut, a call after it": {From: 4.5, To: 5.95, Text: "Wispr, ready? Wispr, status?", Final: true, Segment: 1, Words: []timedWord{
			{From: 4.5, To: 4.6, Text: "Wispr,"}, {From: 4.6, To: 4.9, Text: "ready?"}, {From: 5.2, To: 5.4, Text: "Wispr,"}, {From: 5.4, To: 5.95, Text: "status?"}}},
	} {
		for _, position := range []bool{true, false} {
			if score := scoreTranscriptWake([]timedText{result}, []float64{5.0}, call, position); score.MissedCalls != 0 || score.FalseWakes != 0 {
				t.Errorf("%s, position %t: missed calls=%d false wakes=%d, want the call heard and no false wake", name, position, score.MissedCalls, score.FalseWakes)
			}
			if got := heardOver([]timedText{result}, []float64{5.0}, call[0]); got != "Wispr, status?" {
				t.Errorf("%s: heard %q over the call, want the part from the cut on, %q", name, got, "Wispr, status?")
			}
		}
	}
}

// TestADroppedConnectionsInterimPastTheCutKeepsItsContext fails if a result of the dropped
// connection that runs past the cut is scored on a cropped text, or for a wake that starts past the
// cut (Sol's review of #253 at a610e294): Deepgram's interim results can end after the final that
// follows them and revise its words' times, so the dropped connection's interims can cross the
// cut. Its wakes are found in the whole result, and the cut decides only which of them it owns.
// "Whisper isn't" cropped to "Whisper" would wake; "LINUX, Whisper. Go ahead." cropped to "LINUX,
// Whisper." would not; and a wake that starts past the cut is the new connection's, which hears it
// again with its times revised. Each scores as with no drop.
func TestADroppedConnectionsInterimPastTheCutKeepsItsContext(t *testing.T) {
	words := func(spans ...any) []timedWord {
		var w []timedWord
		for i := 0; i < len(spans); i += 3 {
			w = append(w, timedWord{Text: spans[i].(string), From: spans[i+1].(float64), To: spans[i+2].(float64)})
		}
		return w
	}
	for _, tc := range []struct {
		name           string
		dropped, again []timedText
	}{
		{name: "an interim no wake in context", dropped: []timedText{
			{From: 4.7, To: 5.15, Text: "Whisper isn't", Words: words("Whisper", 4.8, 4.98, "isn't", 5.01, 5.15)},
			{From: 4.7, To: 5.0, Text: "Whisper isn't", Final: true, Words: words("Whisper", 4.8, 4.9, "isn't", 4.91, 5.0)},
		}},
		{name: "an interim a wake only in context", dropped: []timedText{
			{From: 4.5, To: 5.6, Text: "LINUX, Whisper. Go ahead.", Words: words("LINUX,", 4.5, 4.6, "Whisper.", 4.7, 4.9, "Go", 5.2, 5.4, "ahead.", 5.4, 5.6)},
			{From: 4.5, To: 5.0, Text: "LINUX, Whisper.", Final: true, Words: words("LINUX,", 4.5, 4.6, "Whisper.", 4.7, 4.9)},
		}, again: []timedText{
			{From: 4.5, To: 5.6, Text: "LINUX, Whisper. Go ahead.", Final: true, Segment: 1, Words: words("LINUX,", 4.5, 4.6, "Whisper.", 4.7, 4.9, "Go", 5.2, 5.4, "ahead.", 5.4, 5.6)},
		}},
		{name: "an interim a wake past the cut", dropped: []timedText{
			{From: 4.9, To: 5.5, Text: "Wispr, what time is it?", Words: words("Wispr,", 5.2, 5.3, "what", 5.3, 5.5)},
		}, again: []timedText{
			{From: 5.31, To: 5.6, Text: "Wispr, what time is it?", Final: true, Segment: 1, Words: words("Wispr,", 5.31, 5.4, "what", 5.4, 5.6)},
		}},
	} {
		for _, position := range []bool{true, false} {
			want := scoreTranscriptWake(tc.dropped, nil, nil, position).FalseWakes
			if got := scoreTranscriptWake(append(slices.Clone(tc.dropped), tc.again...), []float64{5.0}, nil, position).FalseWakes; got != want {
				t.Errorf("%s, position %t: false wakes=%d across the cut, want %d as with no drop", tc.name, position, got, want)
			}
		}
	}
}

// TestMeasureTranscriptEndsUnknownAfterTooManyReconnects fails if a stream reconnects without
// bound: one that drops a fourth time, after three reconnects, ends UNKNOWN.
func TestMeasureTranscriptEndsUnknownAfterTooManyReconnects(t *testing.T) {
	_, host := startResettingDeepgram(t, map[string][]float64{"on": {1.0, 3.0, 5.0, 7.0}})
	out, code := runReconnect(t, safeMeasureStatus(t), host)
	if code != 1 || len(reconnectLines(out)) != transcriptMaxReconnects ||
		!strings.Contains(out, fmt.Sprintf("UNKNOWN: deepgram dropped the stream a %dth time, after %d reconnects: ", transcriptMaxReconnects+1, transcriptMaxReconnects)) {
		t.Fatalf("exit %d:\n%s\nwant exit 1, %d reconnect lines and the bound's UNKNOWN", code, out, transcriptMaxReconnects)
	}
}

// TestMeasureTranscriptEndsUnknownWhenAFileFailsTwice fails if a stream keeps resuming a file that
// drops every connection: a second drop in the same file ends UNKNOWN.
func TestMeasureTranscriptEndsUnknownWhenAFileFailsTwice(t *testing.T) {
	_, host := startResettingDeepgram(t, map[string][]float64{"on": {5.0, 4.5}})
	out, code := runReconnect(t, safeMeasureStatus(t), host)
	if code != 1 || len(reconnectLines(out)) != 1 || !strings.Contains(out, "UNKNOWN: deepgram dropped the stream twice in 2.wav: ") {
		t.Fatalf("exit %d:\n%s\nwant exit 1, one reconnect line and the twice-failed file's UNKNOWN", code, out)
	}
}

// TestMeasureTranscriptSavesAReconnectedRun fails if a reconnected run's saved results lose what
// the dropped connection heard, or replay to other lines: -save keeps both connections' results
// and the reconnect, and -saved prints the same, reconnect line included.
func TestMeasureTranscriptSavesAReconnectedRun(t *testing.T) {
	_, host := startResettingDeepgram(t, map[string][]float64{"on": {5.0}})
	saved := filepath.Join(t.TempDir(), "saved")
	first, firstCode := runReconnect(t, safeMeasureStatus(t), host, "-save", saved)
	var run savedTranscriptRun
	if err := readSaved(filepath.Join(saved, "keyterms-on.json"), &run); err != nil {
		t.Fatal(err)
	}
	before := 0
	for _, result := range run.Results {
		if result.Segment == 0 {
			before++
		}
	}
	if len(run.Reconnects) != 1 || before < 100 {
		t.Fatalf("saved %d reconnects and %d results of the dropped connection, want 1 and at least 100 (5.0 s of calls)", len(run.Reconnects), before)
	}
	_, calls := reconnectInputs(t)
	var second bytes.Buffer
	secondCode := runMeasureTranscriptFor([]string{"-calls", calls, "-saved", saved}, &second, &second, nil)
	if secondCode != firstCode || second.String() != first {
		t.Fatalf("rescored = exit %d:\n%s\nwant exit %d:\n%s", secondCode, second.String(), firstCode, first)
	}
}

// TestMeasureTranscriptDoesNotReconnectAfterAStatusFailure fails if a run reconnects past a
// recorder that stopped being safe to measure on: a failed status read ends it UNKNOWN with one
// connection and no reconnect.
func TestMeasureTranscriptDoesNotReconnectAfterAStatusFailure(t *testing.T) {
	reads := 0
	var mu sync.Mutex
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		reads++
		n := reads
		mu.Unlock()
		if n > 3 {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
	}))
	t.Cleanup(status.Close)
	fake, host := startResettingDeepgram(t, nil)
	out, code := runReconnect(t, status.URL, host)
	if n, _ := fake.connections("on"); code != 1 || n != 1 || len(reconnectLines(out)) != 0 || !strings.Contains(out, "UNKNOWN: status: HTTP 500") {
		t.Fatalf("exit %d, %d connections:\n%s\nwant exit 1, one connection, no reconnect, the status's UNKNOWN", code, n, out)
	}
}
