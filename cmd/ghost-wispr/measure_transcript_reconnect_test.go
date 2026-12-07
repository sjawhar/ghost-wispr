package main

// The transcript measurement's reconnect (liveTranscriptStreamer): on the office Pi on 2026-12-07,
// Deepgram reset the connection 5.6 h into a 10.65 h stream, and the whole measurement ended
// UNKNOWN. A stream that drops now resumes on a new connection at the cut, where its last final
// result ended, and its score is the score of a stream that never dropped. These tests run the
// measurement against a fake Deepgram that answers each corpus file's audio with scripted results
// and resets the TCP connection at a set point of the corpus.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"
	interfaces "github.com/deepgram/deepgram-go-sdk/v3/pkg/client/interfaces"
	"github.com/dvonthenen/websocket"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// The reconnect corpus: four files of reconnectFileSamples (2.015 s), corpus sample i of value
// i mod reconnectMark, so a fake Deepgram reads from a connection's first sample where in the
// corpus it starts, even inside a file. The boundary between files 1 and 2, at 4.030 s, falls
// inside call 100 (4.020 to 4.040 s).
const (
	reconnectFiles       = 4
	reconnectFileSamples = 32240
	reconnectMark        = 30011 // a prime, over 1.8 s of samples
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
// (5.0 s), "Wispr, status? Ghost"; each call first as an interim result of its first 5 ms; a false
// wake between calls 101 and 102; and the ordinary "whisper" that is the position-off control's
// false wake.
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
		interim := timedText{From: call.From, To: call.From + .005, Text: result.Text,
			Words: []timedWord{{From: call.From, To: call.From + .005, Text: result.Words[0].Text}}}
		script = append(script, interim, result)
	}
	script = append(script,
		timedText{From: 4.081, To: 4.095, Text: "Wispr, what time is it?", Final: true, Words: []timedWord{{From: 4.081, To: 4.09, Text: "Wispr,"}}},
		timedText{From: 6.041, To: 6.058, Text: "We should whisper it quietly.", Final: true, Words: []timedWord{{From: 6.045, To: 6.05, Text: "whisper"}}})
	slices.SortStableFunc(script, func(a, b timedText) int { return cmp.Compare(a.To, b.To) })
	return script
}

func reconnectInputs(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	audio := filepath.Join(root, "audio")
	for i := range reconnectFiles {
		pcm := make([]int16, reconnectFileSamples)
		for j := range pcm {
			pcm[j] = int16((i*reconnectFileSamples + j) % reconnectMark)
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
// CloseStream as Deepgram does: Finalize with a final result from the connection's last final to
// the end of its audio (from_finalize), and none for a connection that heard no audio, as Deepgram
// documents that it need not when no significant audio remains. drops["on"] and drops["off"] give,
// for the streams with and without keyterms, the corpus second at which each of their connections
// in turn is reset (a TCP reset, as Deepgram reset the Pi's); a connection past the list is never
// reset. resetOnClose resets a stream's first connection on CloseStream, after its reply to
// Finalize; untimedFinalize sends that reply with no start or duration; and finalAtEnd sends a
// final result from the connection's last final to the corpus's end once its audio reaches it. A
// connection hears nothing of the corpus before its first sample, which it reads from the sample's
// value (reconnectMark), near where its predecessor's last final result ended: like Deepgram, it
// starts with no context.
type resettingDeepgram struct {
	mu              sync.Mutex
	drops           map[string][]float64
	resetOnClose    map[string]bool
	neverClose      map[string]bool // a stream's first connection does not answer CloseStream
	untimedFinalize bool
	noFinalizeReply bool // no reply to Finalize, and a normal close on CloseStream
	closeAfterAudio bool // a normal close as soon as the audio reaches the corpus's end, before Finalize
	finalAtEnd      bool
	onCloseStream   func(mode string) // called as a connection receives CloseStream, before it answers
	dialed          map[string]int
	starts          map[string][]int // each connection's first corpus sample, in dial order
	lastFinal       map[string]float64
}

func startResettingDeepgram(t *testing.T, drops map[string][]float64) (*resettingDeepgram, string) {
	t.Helper()
	fake := &resettingDeepgram{drops: drops, resetOnClose: map[string]bool{}, neverClose: map[string]bool{}, dialed: map[string]int{},
		starts: map[string][]int{}, lastFinal: map[string]float64{}}
	script := reconnectScript()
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
		near := int(fake.lastFinal[mode] * local.SampleRate) // where a replacing connection should start
		resetClose := n == 0 && fake.resetOnClose[mode]
		hang := n == 0 && fake.neverClose[mode]
		untimed, noReply, atEnd, closeEarly, onClose := fake.untimedFinalize, fake.noFinalizeReply, fake.finalAtEnd, fake.closeAfterAudio, fake.onCloseStream
		fake.mu.Unlock()
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		reset := func() {
			// Deepgram's results reach the client before its reset, as they reached the Pi's.
			time.Sleep(200 * time.Millisecond)
			if tcp, ok := c.UnderlyingConn().(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = c.UnderlyingConn().Close()
		}
		start, received, next, finalTo := -1.0, 0, 0, 0.0
		for {
			kind, message, err := c.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.TextMessage {
				switch {
				case strings.Contains(string(message), `"Finalize"`) && received > 0 && !noReply:
					heard := start + float64(received)/local.SampleRate
					reply := fmt.Appendf(nil, `{"type":"Results","is_final":true,"from_finalize":true,"start":%.6f,"duration":%.6f,"channel":{"alternatives":[{"transcript":""}]}}`,
						finalTo-start, heard-finalTo)
					if untimed {
						reply = []byte(`{"type":"Results","is_final":true,"from_finalize":true,"channel":{"alternatives":[{"transcript":""}]}}`)
					}
					_ = c.WriteMessage(websocket.TextMessage, reply)
				case strings.Contains(string(message), `"CloseStream"`):
					if onClose != nil {
						onClose(mode)
					}
					if hang { // read on until the client gives up and closes
						continue
					}
					if resetClose {
						reset()
						return
					}
					_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
					return
				}
				continue
			}
			if len(message) < 2 {
				continue
			}
			if start < 0 {
				// The first sample is the corpus sample's index mod reconnectMark: the index nearest
				// the predecessor's last final end with that remainder.
				value := int(int16(binary.LittleEndian.Uint16(message)))
				d := ((value-near)%reconnectMark + reconnectMark) % reconnectMark
				if d > reconnectMark/2 {
					d -= reconnectMark
				}
				first := near + d
				start = float64(first) / local.SampleRate
				finalTo = start
				fake.mu.Lock()
				fake.starts[mode] = append(fake.starts[mode], first)
				fake.mu.Unlock()
			}
			received += len(message) / 2
			heard := start + float64(received)/local.SampleRate
			for ; next < len(script) && script[next].To <= heard; next++ {
				result := script[next]
				if result.From < start-1e-9 {
					continue
				}
				_ = c.WriteMessage(websocket.TextMessage, fakeDeepgramResult(result, start))
				if result.Final {
					finalTo = result.To
					fake.mu.Lock()
					fake.lastFinal[mode] = result.To
					fake.mu.Unlock()
				}
			}
			if end := reconnectFileStart(reconnectFiles); atEnd && heard >= end && finalTo < end {
				_ = c.WriteMessage(websocket.TextMessage, fakeDeepgramResult(timedText{From: finalTo, To: end, Text: "Okay.", Final: true,
					Words: []timedWord{{From: end - .01, To: end, Text: "Okay."}}}, start))
				finalTo = end
			}
			if closeEarly && heard >= reconnectFileStart(reconnectFiles) { // a normal close before Finalize
				_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				return
			}
			if dropAt >= 0 && heard >= dropAt {
				reset()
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

func (f *resettingDeepgram) connections(mode string) (int, []int) {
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
// same lines and exit code but for one reconnect line each, and each new connection starts at the
// cut, the end of the last final result its predecessor returned, inside its file. The keyterms-on
// stream drops at 5.0 s, in file 2 (4.030 to 6.045 s), after call 124's final, which ends at 5.0 s,
// and call 125's interim: its new connection starts at 5.0 s (sample 80000). The keyterms-off
// stream drops once it heard file 1's last 100 ms frame, at 4.030 s, with call 100 (4.020 to 4.040
// s, across the boundary of files 1 and 2) heard only in an interim: its cut is call 99's end, 4.0
// s (sample 64000), and its new connection hears call 100 whole.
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
		!strings.HasPrefix(lines[0], "reconnect keyterms=on n=1 ") || !strings.Contains(lines[0], " cut=5.000 cut_sample=80000 resume_file=2.wav ") ||
		!strings.HasPrefix(lines[1], "reconnect keyterms=off n=1 ") || !strings.Contains(lines[1], " cut=4.000 cut_sample=64000 resume_file=1.wav ") {
		t.Fatalf("reconnect lines:\n%s\nwant one for each stream, cut at the last final result:\n%s", strings.Join(lines, "\n"), got)
	}
	for _, line := range lines {
		if !strings.Contains(line, ` error="`) || strings.Contains(line, ` error=""`) || !strings.Contains(line, " resend_seconds=") || !strings.Contains(line, " sent_to=") {
			t.Fatalf("reconnect line %q lacks the error or the audio to send again", line)
		}
	}
	for mode, wantStart := range map[string]int{"on": 80000, "off": 64000} {
		if n, starts := fake.connections(mode); n != 2 || len(starts) != 2 || starts[0] != 0 || starts[1] != wantStart {
			t.Fatalf("keyterms=%s connections = %d starting at samples %v, want 2, the second at %d", mode, n, starts, wantStart)
		}
	}
}

// TestMeasureTranscriptHearsTheCallsAtTheCut fails if a call at the cut is lost: the audio after
// the dropped connection's last final result is sent again, so a call it had heard only in an
// interim result when it dropped is heard on the new connection, and Deepgram's new connection
// starts at the cut with no context, so a call within a second after it is heard there too. The
// keyterms-on stream drops at 5.0 s: call 125 (5.020 to 5.040 s) is then only in an interim, and
// call 126 (5.060 s) has reached no result.
func TestMeasureTranscriptHearsTheCallsAtTheCut(t *testing.T) {
	_, host := startResettingDeepgram(t, map[string][]float64{"on": {5.0}})
	saved := filepath.Join(t.TempDir(), "saved")
	out, _ := runReconnect(t, safeMeasureStatus(t), host, "-save", saved)
	var run savedTranscriptRun
	if err := readSaved(filepath.Join(saved, "keyterms-on.json"), &run); err != nil {
		t.Fatal(err)
	}
	heardBy := func(from float64) (interims, finals []int) {
		for _, result := range run.Results {
			if result.From > from-1e-6 && result.From < from+1e-6 {
				if result.Final {
					finals = append(finals, result.Segment)
				} else {
					interims = append(interims, result.Segment)
				}
			}
		}
		return interims, finals
	}
	calls := reconnectCalls()
	if interims, finals := heardBy(calls[125].From); !slices.Equal(interims, []int{0, 1}) || !slices.Equal(finals, []int{1}) {
		t.Fatalf("call 125: interims from connections %v and finals from %v, want an interim from each and the final from the new one", interims, finals)
	}
	if interims, finals := heardBy(calls[126].From); !slices.Equal(interims, []int{1}) || !slices.Equal(finals, []int{1}) {
		t.Fatalf("call 126: interims from connections %v and finals from %v, want both from the new one", interims, finals)
	}
	for k := 125; k < 150; k++ { // the second after the cut
		if k%7 != 3 && strings.Contains(out, fmt.Sprintf("missed_call keyterms=on position=on call=%d ", k)) {
			t.Fatalf("call %d, in the second after the cut, is missed:\n%s", k, out)
		}
	}
}

// TestASeamCountsWhatTheOwningConnectionHeard fails if a wake is owned by anything but where it
// starts: the dropped connection (segment 0) owns every wake that starts before the cut, and the
// new one (segment 1) only those from it on. The new connection starts at the cut, so its results
// should hold nothing before it; were one to, as here a call the dropped connection missed and a
// false wake it did not hear, neither counts, and the score is the dropped connection's, as it
// would be had it never dropped.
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

// TestADroppedConnectionsInterimPastTheCutKeepsItsContext fails if a result of the dropped
// connection that runs past the cut is scored on a cropped text, or loses or doubles a wake that
// starts past the cut (Sol's reviews of #253 at a610e294, 910fdfb7 and 1b80b1ba): Deepgram's
// interim results can end after the final that follows them and revise its words' times, so the
// dropped connection's interims can cross the cut. Its wakes are found in the whole result.
// "Whisper isn't" cropped to "Whisper" would wake; "LINUX, Whisper. Go ahead." cropped to "LINUX,
// Whisper." would not; a wake past the cut that the new connection hears again counts once; "Hey,
// Whisper. Sorry.", whose "Hey," lies before the cut, is a wake the new connection cannot hear, as
// it hears only "Whisper. Sorry."; and in "Hey, Whisper. Sorry. Wispr, status?" the new
// connection's wake at "Wispr," is the second address, not the first. Each scores as one
// connection that never dropped, with no call there and with the calls there.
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
		nodrop         []timedText    // what one connection that never dropped returns; dropped if nil
		calls          []expectedCall // the calls there; one over dropped[0] if nil
	}{
		{name: "an interim no wake in context", dropped: []timedText{
			{From: 4.7, To: 5.15, Text: "Whisper isn't", Words: words("Whisper", 4.8, 4.98, "isn't", 5.01, 5.15)},
			{From: 4.7, To: 5.0, Text: "Whisper isn't", Final: true, Words: words("Whisper", 4.8, 4.9, "isn't", 4.91, 5.0)},
		}},
		{name: "an interim a wake only in context", dropped: []timedText{
			{From: 4.5, To: 5.6, Text: "LINUX, Whisper. Go ahead.", Words: words("LINUX,", 4.5, 4.6, "Whisper.", 4.7, 4.9, "Go", 5.2, 5.4, "ahead.", 5.4, 5.6)},
			{From: 4.5, To: 5.0, Text: "LINUX, Whisper.", Final: true, Words: words("LINUX,", 4.5, 4.6, "Whisper.", 4.7, 4.9)},
		}, again: []timedText{
			{From: 5.0, To: 5.6, Text: "Go ahead.", Final: true, Segment: 1, Words: words("Go", 5.2, 5.4, "ahead.", 5.4, 5.6)},
		}},
		{name: "an interim a wake past the cut", dropped: []timedText{
			{From: 4.9, To: 5.5, Text: "Wispr, what time is it?", Words: words("Wispr,", 5.2, 5.3, "what", 5.3, 5.5)},
		}, again: []timedText{
			{From: 5.31, To: 5.6, Text: "Wispr, what time is it?", Final: true, Segment: 1, Words: words("Wispr,", 5.31, 5.4, "what", 5.4, 5.6)},
		}},
		{name: "an interim a wake past the cut only with its context before it", dropped: []timedText{
			{From: 4.6, To: 5.6, Text: "Hey, Whisper. Sorry.", Words: words("Hey,", 4.6, 4.8, "Whisper.", 5.1, 5.35, "Sorry.", 5.4, 5.6)},
			{From: 4.6, To: 5.0, Text: "Hey,", Final: true, Words: words("Hey,", 4.6, 4.8)},
		}, again: []timedText{
			{From: 5.1, To: 5.6, Text: "Whisper. Sorry.", Final: true, Segment: 1, Words: words("Whisper.", 5.1, 5.35, "Sorry.", 5.4, 5.6)},
		}},
		{name: "an interim with two addresses, the first only with its context before the cut", dropped: []timedText{
			{From: 4.6, To: 6.6, Text: "Hey, Whisper. Sorry. Wispr, status?", Words: words("Hey,", 4.6, 4.8, "Whisper.", 5.1, 5.35, "Sorry.", 5.4, 5.6, "Wispr,", 6.0, 6.2, "status?", 6.2, 6.6)},
			{From: 4.6, To: 5.0, Text: "Hey,", Final: true, Words: words("Hey,", 4.6, 4.8)},
		}, again: []timedText{
			{From: 5.1, To: 5.6, Text: "Whisper. Sorry.", Final: true, Segment: 1, Words: words("Whisper.", 5.1, 5.35, "Sorry.", 5.4, 5.6)},
			{From: 6.0, To: 6.6, Text: "Wispr, status?", Final: true, Segment: 1, Words: words("Wispr,", 6.0, 6.2, "status?", 6.2, 6.6)},
		}, nodrop: []timedText{
			{From: 4.6, To: 6.6, Text: "Hey, Whisper. Sorry. Wispr, status?", Words: words("Hey,", 4.6, 4.8, "Whisper.", 5.1, 5.35, "Sorry.", 5.4, 5.6, "Wispr,", 6.0, 6.2, "status?", 6.2, 6.6)},
			{From: 4.6, To: 5.6, Text: "Hey, Whisper. Sorry.", Final: true, Words: words("Hey,", 4.6, 4.8, "Whisper.", 5.1, 5.35, "Sorry.", 5.4, 5.6)},
			{From: 6.0, To: 6.6, Text: "Wispr, status?", Final: true, Words: words("Wispr,", 6.0, 6.2, "status?", 6.2, 6.6)},
		}, calls: []expectedCall{{From: 4.6, To: 5.6}, {From: 6.0, To: 6.6}}},
	} {
		across := append(slices.Clone(tc.dropped), tc.again...)
		nodrop, calls := tc.nodrop, tc.calls
		if nodrop == nil {
			nodrop = tc.dropped
		}
		if calls == nil {
			calls = []expectedCall{{From: tc.dropped[0].From, To: tc.dropped[0].To}}
		}
		for _, position := range []bool{true, false} {
			want := scoreTranscriptWake(nodrop, nil, nil, position).FalseWakes
			if got := scoreTranscriptWake(across, []float64{5.0}, nil, position).FalseWakes; got != want {
				t.Errorf("%s, position %t: false wakes=%d across the cut, want %d as with no drop", tc.name, position, got, want)
			}
			want = scoreTranscriptWake(nodrop, nil, calls, position).MissedCalls
			if got := scoreTranscriptWake(across, []float64{5.0}, calls, position).MissedCalls; got != want {
				t.Errorf("%s, position %t, calls there: missed=%d across the cut, want %d as with no drop", tc.name, position, got, want)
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

// TestMeasureTranscriptCompletesAStreamDroppedAfterItsFinalResults fails if a stream that Deepgram
// dropped after it had sent all the corpus, with no audio left without a final result, ends UNKNOWN
// (Sol's review of #253 at a4da5782). A replacement would send no audio, for which Deepgram need
// not reply to Finalize, so none opens: the run prints the same lines and exit code as with no
// reset but for one final_drop line, and -saved replays it. The keyterms-on stream's first
// connection is reset on CloseStream after Deepgram's reply to Finalize, which covers the audio to
// the corpus's end; after a reply with no times, so that its last final, call 199's, ends at 8.0 s;
// and at the corpus's end with no reply to Finalize, after a final result that ends there.
func TestMeasureTranscriptCompletesAStreamDroppedAfterItsFinalResults(t *testing.T) {
	_, steady := startResettingDeepgram(t, nil)
	want, wantCode := runReconnect(t, safeMeasureStatus(t), steady)
	end := reconnectFileStart(reconnectFiles)
	for _, tc := range []struct {
		name     string
		drops    map[string][]float64
		set      func(*resettingDeepgram)
		wantDrop string
	}{
		{name: "reset on close after Finalize's reply", set: func(f *resettingDeepgram) { f.resetOnClose["on"] = true },
			wantDrop: "final_drop keyterms=on sent_to=8.060 cut=8.060 cut_sample=128960 error=\""},
		{name: "reset on close after an untimed reply", set: func(f *resettingDeepgram) { f.resetOnClose["on"], f.untimedFinalize = true, true },
			wantDrop: "final_drop keyterms=on sent_to=8.060 cut=8.000 cut_sample=128000 error=\""},
		{name: "reset at the end after a final there", drops: map[string][]float64{"on": {end}}, set: func(f *resettingDeepgram) { f.finalAtEnd = true },
			wantDrop: "final_drop keyterms=on sent_to=8.060 cut=8.060 cut_sample=128960 error=\""},
	} {
		fake, host := startResettingDeepgram(t, tc.drops)
		fake.mu.Lock()
		tc.set(fake)
		fake.mu.Unlock()
		saved := filepath.Join(t.TempDir(), "saved")
		got, gotCode := runReconnect(t, safeMeasureStatus(t), host, "-save", saved)

		var kept, drops []string
		for _, line := range strings.Split(got, "\n") {
			if strings.HasPrefix(line, "final_drop ") {
				drops = append(drops, line)
			} else {
				kept = append(kept, line)
			}
		}
		if gotCode != wantCode || strings.Join(kept, "\n") != want {
			t.Fatalf("%s: exit %d:\n%s\nwant, as with no reset, exit %d:\n%s", tc.name, gotCode, got, wantCode, want)
		}
		if len(drops) != 1 || !strings.HasPrefix(drops[0], tc.wantDrop) || strings.HasSuffix(drops[0], `error=""`) || len(reconnectLines(got)) != 0 {
			t.Fatalf("%s: drop lines %q and reconnect lines %q, want one %q… and no reconnect", tc.name, drops, reconnectLines(got), tc.wantDrop)
		}
		if n, _ := fake.connections("on"); n != 1 {
			t.Fatalf("%s: keyterms=on opened %d connections, want 1: nothing was left to send", tc.name, n)
		}
		_, calls := reconnectInputs(t)
		var second bytes.Buffer
		secondCode := runMeasureTranscriptFor([]string{"-calls", calls, "-saved", saved}, &second, &second, nil)
		if secondCode != gotCode || second.String() != got {
			t.Fatalf("%s: rescored = exit %d:\n%s\nwant exit %d:\n%s", tc.name, secondCode, second.String(), gotCode, got)
		}
	}
}

// TestMeasureTranscriptReadsTheStatusBeforeAFinalDrop fails if a stream dropped after its final
// results completes on a cached status read (Sol's review of #253 at 1b80b1ba): the recorder starts
// recording as Deepgram receives the keyterms-off stream's CloseStream, the last status change
// before the run ends. With a clean close, the control, the read after the close ends the run
// UNKNOWN, as on main; with a reset after Finalize's reply, the run reads the status again before it
// accepts the drop, and ends UNKNOWN the same, with no final_drop and no reconnect.
func TestMeasureTranscriptReadsTheStatusBeforeAFinalDrop(t *testing.T) {
	for _, reset := range []bool{false, true} {
		var recording atomic.Bool
		status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if recording.Load() {
				_, _ = w.Write([]byte(`{"paused":false,"capturing":true,"active_session_id":"meeting-1"}`))
				return
			}
			_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
		}))
		t.Cleanup(status.Close)
		fake, host := startResettingDeepgram(t, nil)
		fake.mu.Lock()
		fake.resetOnClose["off"] = reset
		fake.onCloseStream = func(mode string) {
			if mode == "off" {
				recording.Store(true)
			}
		}
		fake.mu.Unlock()
		out, code := runReconnect(t, status.URL, host)
		if n, _ := fake.connections("off"); code != 1 || n != 1 || !strings.Contains(out, "\nUNKNOWN: refusing to run while recording") ||
			strings.Contains(out, "final_drop ") || len(reconnectLines(out)) != 0 {
			t.Fatalf("reset on close %t: exit %d, %d keyterms=off connections:\n%s\nwant exit 1, one connection, the recorder's UNKNOWN, no final_drop and no reconnect",
				reset, code, n, out)
		}
	}
}

// TestMeasureTranscriptEndsUnknownWhenDeepgramClosesWithoutFinalizing fails if a stream that
// Deepgram closed normally with no reply to Finalize counts as complete or reconnects (Sol's
// reviews of #253 at ab1dacb1 and 910fdfb7): no connection failed, and main rejects such a stream,
// so it ends UNKNOWN with main's message, with no final_drop and no reconnect. Deepgram closes after
// CloseStream, or right after the last audio, before Finalize; each with and without a final
// reaching the corpus's end.
func TestMeasureTranscriptEndsUnknownWhenDeepgramClosesWithoutFinalizing(t *testing.T) {
	for _, early := range []bool{false, true} {
		for _, atEnd := range []bool{true, false} {
			fake, host := startResettingDeepgram(t, nil)
			fake.mu.Lock()
			fake.noFinalizeReply, fake.closeAfterAudio, fake.finalAtEnd = !early, early, atEnd
			fake.mu.Unlock()
			streamer := reconnectStreamer(host)
			if early { // Deepgram's close reaches the socket before its Finalize goes out
				wrapFirstOnSocket(streamer, func(s *deepgramSocket) measurementSocket { return finalizeLate{s} })
			}
			audio, calls := reconnectInputs(t)
			var buf bytes.Buffer
			code := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", calls}, &buf, &buf, streamer)
			out := buf.String()
			mains := []string{"\nUNKNOWN: deepgram stream ended before final completion\n"}
			if early { // main's message for a socket already closed at Finalize, or, closed after it, the same
				mains = append(mains, "\nUNKNOWN: finalize Deepgram stream: deepgram socket closed\n")
			}
			asMain := slices.ContainsFunc(mains, func(m string) bool { return strings.Contains(out, m) })
			if n, _ := fake.connections("on"); code != 1 || n != 1 || !asMain || strings.Contains(out, "final_drop ") || len(reconnectLines(out)) != 0 {
				t.Fatalf("close before Finalize %t, last final at the end %t: exit %d, %d connections:\n%s\nwant exit 1, one connection, main's UNKNOWN, no final_drop and no reconnect",
					early, atEnd, code, n, out)
			}
		}
	}
}

// TestAWakeAcrossTheCutCountsOnce fails if "Ghost Wispr" said across the cut, "Ghost" in the
// dropped connection's last final and "Wispr" at the new connection's start, counts other than
// once: as the call it is, or, with no call there, as one false wake.
func TestAWakeAcrossTheCutCountsOnce(t *testing.T) {
	results := []timedText{
		{From: 4.6, To: 5.0, Text: "Let me ask. Ghost", Final: true, Words: []timedWord{
			{From: 4.6, To: 4.7, Text: "Let"}, {From: 4.7, To: 4.8, Text: "me"}, {From: 4.8, To: 4.9, Text: "ask."}, {From: 4.9, To: 5.0, Text: "Ghost"}}},
		{From: 5.0, To: 5.4, Text: "Wispr, status?", Final: true, Segment: 1, Words: []timedWord{
			{From: 5.0, To: 5.2, Text: "Wispr,"}, {From: 5.2, To: 5.4, Text: "status?"}}},
	}
	cuts := []float64{5.0}
	for _, position := range []bool{true, false} {
		if score := scoreTranscriptWake(results, cuts, []expectedCall{{From: 4.9, To: 5.4}}, position); score.MissedCalls != 0 || score.FalseWakes != 0 {
			t.Errorf("position %t, a call across the cut: missed=%d false wakes=%d, want it heard once", position, score.MissedCalls, score.FalseWakes)
		}
		if score := scoreTranscriptWake(results, cuts, nil, position); score.FalseWakes != 1 {
			t.Errorf("position %t, no call: false wakes=%d, want 1", position, score.FalseWakes)
		}
	}
}

// finalizeFails is a real Deepgram socket whose Finalize fails as a failed write does: the socket
// aborts itself, so its reader ends without reporting a close cause, and the write's error returns.
// It waits for the results Deepgram had sent to arrive first, as they would before a write failed.
type finalizeFails struct{ *deepgramSocket }

func (s finalizeFails) Finalize() error {
	time.Sleep(200 * time.Millisecond)
	s.abort()
	return errors.New("deepgram write: i/o timeout")
}

// finalizeLate is a real Deepgram socket whose Finalize goes out only after what Deepgram had sent
// arrived, so a close Deepgram sent right after the last audio reaches the socket before Finalize.
type finalizeLate struct{ *deepgramSocket }

func (s finalizeLate) Finalize() error {
	time.Sleep(200 * time.Millisecond)
	return s.deepgramSocket.Finalize()
}

// wrapFirstOnSocket hands the keyterms-on stream's first socket of streamer to wrap.
func wrapFirstOnSocket(streamer *liveTranscriptStreamer, wrap func(*deepgramSocket) measurementSocket) {
	open := streamer.open
	first := true
	streamer.open = func(ctx context.Context, keyterms []string) (measurementSocketOpener, error) {
		opener, err := open(ctx, keyterms)
		if err != nil || len(keyterms) == 0 {
			return opener, err
		}
		return func(ctx context.Context, callback api.LiveMessageCallback) (measurementSocket, error) {
			socket, err := opener(ctx, callback)
			if err != nil || !first {
				return socket, err
			}
			first = false
			return wrap(socket.(*deepgramSocket)), nil
		}, nil
	}
}

// TestMeasureTranscriptCompletesAStreamLocallyAbortedAfterItsFinalResults fails if a socket that
// aborted itself, after all the corpus was sent and finalized, is taken for Deepgram's normal close
// (Sol's review of #253 at d0b7bf73): its reader ends without a close cause, so the stream looks
// closed with no error, though Deepgram never closed it. Its keyterms-on stream's first connection
// has a final reaching the corpus's end and then either fails its Finalize write, or gets Deepgram's
// reply to Finalize and no answer to CloseStream until the graceful close's 10 s deadline aborts
// it. Each prints the same lines and exit code as with no failure but for one final_drop line.
func TestMeasureTranscriptCompletesAStreamLocallyAbortedAfterItsFinalResults(t *testing.T) {
	_, steady := startResettingDeepgram(t, nil)
	want, wantCode := runReconnect(t, safeMeasureStatus(t), steady)
	for _, tc := range []struct {
		name      string
		set       func(*resettingDeepgram)
		failWrite bool
	}{
		{name: "a failed Finalize write", set: func(f *resettingDeepgram) { f.finalAtEnd = true }, failWrite: true},
		{name: "the graceful close's deadline", set: func(f *resettingDeepgram) { f.neverClose["on"] = true }},
	} {
		fake, host := startResettingDeepgram(t, nil)
		fake.mu.Lock()
		tc.set(fake)
		fake.mu.Unlock()
		streamer := reconnectStreamer(host)
		if tc.failWrite {
			wrapFirstOnSocket(streamer, func(s *deepgramSocket) measurementSocket { return finalizeFails{s} })
		}
		audio, calls := reconnectInputs(t)
		var out bytes.Buffer
		code := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", calls}, &out, &out, streamer)
		got := out.String()

		var kept, drops []string
		for _, line := range strings.Split(got, "\n") {
			if strings.HasPrefix(line, "final_drop ") {
				drops = append(drops, line)
			} else {
				kept = append(kept, line)
			}
		}
		if code != wantCode || strings.Join(kept, "\n") != want {
			t.Fatalf("%s: exit %d:\n%s\nwant, as with no failure, exit %d:\n%s", tc.name, code, got, wantCode, want)
		}
		if len(drops) != 1 || !strings.HasPrefix(drops[0], "final_drop keyterms=on sent_to=8.060 cut=8.060 cut_sample=128960 error=\"") ||
			len(reconnectLines(got)) != 0 {
			t.Fatalf("%s: drop lines %q and reconnect lines %q, want one final_drop for keyterms=on at the corpus end and no reconnect",
				tc.name, drops, reconnectLines(got))
		}
		if n, _ := fake.connections("on"); n != 1 {
			t.Fatalf("%s: keyterms=on opened %d connections, want 1", tc.name, n)
		}
	}
}
