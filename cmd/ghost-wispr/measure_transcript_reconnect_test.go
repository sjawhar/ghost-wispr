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
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
// reconnectSample(i), so a fake Deepgram reads from a connection's first three samples where in
// the corpus it starts (reconnectIndex), even inside a file. The boundary between files 1 and 2, at
// 4.030 s, falls inside call 100 (4.020 to 4.040 s).
const (
	reconnectFiles       = 4
	reconnectFileSamples = 32240
)

// reconnectSample is corpus sample i's value: a hash of i (splitmix64's finalizer), so that three
// samples in a row name where they are in the corpus.
func reconnectSample(i int) int16 {
	x := uint64(i) + 0x9e3779b97f4a7c15
	x = (x ^ x>>30) * 0xbf58476d1ce4e5b9
	x = (x ^ x>>27) * 0x94d049bb133111eb
	return int16((x ^ x>>31) >> 48)
}

// reconnectIndex maps each run of three corpus samples to the index of its first; no two runs are
// the same.
var reconnectIndex = sync.OnceValue(func() map[[3]int16]int {
	samples := reconnectFiles * reconnectFileSamples
	index := make(map[[3]int16]int, samples)
	for i := 0; i+2 < samples; i++ {
		key := [3]int16{reconnectSample(i), reconnectSample(i + 1), reconnectSample(i + 2)}
		if _, seen := index[key]; seen {
			panic(fmt.Sprintf("corpus samples %d to %d repeat an earlier run", i, i+2))
		}
		index[key] = i
	}
	return index
})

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
// which only the position-off rule hears; each call first as an interim result of its first 5 ms;
// a false wake between calls 101 and 102; and the ordinary "whisper" that is the position-off
// control's false wake. Call 124's final is "Hey," alone, ending at 5.0 s, the keyterms-on
// stream's last final before its drop, and its interim "Hey, Whisper." runs past that final's end,
// as Deepgram's interims can: its wake, at "Whisper." (5.005 s), has its context before the final's
// end, lies outside every call and is heard only in that interim. A replacement that started after
// "Hey," would not hear it.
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
			result.Text = "Hey,"
			result.Words = []timedWord{{From: call.From, To: call.To, Text: "Hey,"}}
		}
		interim := timedText{From: call.From, To: call.From + .005, Text: result.Text,
			Words: []timedWord{{From: call.From, To: call.From + .005, Text: result.Words[0].Text}}}
		if k == 124 {
			interim = timedText{From: call.From, To: call.To + .025, Text: "Hey, Whisper.", Words: []timedWord{
				{From: call.From, To: call.From + .01, Text: "Hey,"}, {From: call.To + .005, To: call.To + .015, Text: "Whisper."}}}
		}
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
			pcm[j] = reconnectSample(i*reconnectFileSamples + j)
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
// connection hears nothing of the corpus before its first sample, which it reads from its first
// three samples' values (reconnectIndex): like Deepgram, it starts with no context.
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
}

func startResettingDeepgram(t *testing.T, drops map[string][]float64) (*resettingDeepgram, string) {
	t.Helper()
	fake := &resettingDeepgram{drops: drops, resetOnClose: map[string]bool{}, neverClose: map[string]bool{}, dialed: map[string]int{},
		starts: map[string][]int{}}
	script := reconnectScript()
	reconnectIndex() // built here, so a repeated run of samples fails the test, not the handler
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
			waitPeerHasRead(c.UnderlyingConn())
			if tcp, ok := c.UnderlyingConn().(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = c.UnderlyingConn().Close()
		}
		start, received, next, finalTo := -1.0, 0, 0, 0.0
		var head []byte // the connection's first bytes of audio, until they hold three samples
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
				if head = append(head, message...); len(head) < 6 {
					continue
				}
				var key [3]int16
				for k := range key {
					key[k] = int16(binary.LittleEndian.Uint16(head[2*k:]))
				}
				first, found := reconnectIndex()[key]
				if !found {
					t.Errorf("keyterms=%s connection %d: its first samples %v are no run of corpus samples", mode, n, key)
					return
				}
				start = float64(first) / local.SampleRate
				finalTo = start
				received = len(head)/2 - len(message)/2 // the earlier messages', counted with this one's below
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

// waitPeerHasRead waits until the peer of conn, a TCP connection on this host, has read every byte
// this side sent it: this side's send queue and the peer's receive queue in /proc/net/tcp are both
// empty. A reset discards what the peer has not read, so a fake resets only then: a fixed wait of
// 200 ms lost the results to a client a loaded machine had not run in time, and the test read a
// stream that dropped where the results said it did not. Where /proc/net/tcp does not show the
// sockets it waits 200 ms; past testWait it returns.
func waitPeerHasRead(conn net.Conn) {
	self, okSelf := conn.LocalAddr().(*net.TCPAddr)
	peer, okPeer := conn.RemoteAddr().(*net.TCPAddr)
	if !okSelf || !okPeer || self.IP.To4() == nil || peer.IP.To4() == nil {
		time.Sleep(200 * time.Millisecond)
		return
	}
	for deadline := time.Now().Add(testWait); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		sending, okSending := tcpQueue(self, peer, 0)
		unread, okUnread := tcpQueue(peer, self, 1)
		if !okSending || !okUnread {
			time.Sleep(200 * time.Millisecond)
			return
		}
		if sending == 0 && unread == 0 {
			return
		}
	}
}

// tcpQueue is the send (which 0) or receive (which 1) queue, in bytes, of the IPv4 socket from
// local to remote in /proc/net/tcp, and whether that socket is there.
func tcpQueue(local, remote *net.TCPAddr, which int) (int64, bool) {
	data, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return 0, false
	}
	// /proc/net/tcp writes an address as its four bytes in the host's (little-endian) order and its
	// port, in hex; each line is sl local_address rem_address st tx_queue:rx_queue ...
	addr := func(a *net.TCPAddr) string {
		ip := a.IP.To4()
		return fmt.Sprintf("%02X%02X%02X%02X:%04X", ip[3], ip[2], ip[1], ip[0], a.Port)
	}
	from, to := addr(local), addr(remote)
	for _, line := range strings.Split(string(data), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[1] != from || fields[2] != to {
			continue
		}
		queues := strings.Split(fields[4], ":")
		if len(queues) != 2 {
			return 0, false
		}
		n, err := strconv.ParseInt(queues[which], 16, 64)
		return n, err == nil
	}
	return 0, false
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

// reconnectSeamGap is less than the fake corpus's pause between calls (20 ms), so a seam can lie
// between two of them.
const reconnectSeamGap = .015

// reconnectStreamer is the live streamer on the fake Deepgram at host, sending as fast as the
// socket takes the audio, reconnecting at once, and starting a new connection in a pause between
// two calls.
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
		seamGap:  reconnectSeamGap,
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

// TestMeasureTranscriptScoresADroppedStreamAsOneThatNeverDropped is the reconnect's control, the
// test that decides it: the same corpus, once with no reset and once with each stream's first
// connection reset, gives the same lines and exit code but for one reconnect line each. Each new
// connection starts at a seam no result of its predecessor splits, in the pause before the last
// result that does, inside its file. The keyterms-on stream drops at 5.0 s, in file 2 (4.030 to
// 6.045 s), after call 124's final "Hey,", which ends at 5.0 s, and its interim "Hey, Whisper.",
// which runs past it (reconnectScript): its new connection starts in the pause before call 124,
// at 4.970 s (sample 79520), and hears that interim again. A seam at 5.0 s would lose its false
// wake. The keyterms-off stream drops once it heard file 1's last 100 ms frame, at 4.030 s, with
// call 100 (4.020 to 4.040 s, across the boundary of files 1 and 2) heard only in an interim: its
// last final is call 99's, which ends at 4.0 s, so its seam is the pause before call 99, 3.970 s
// (sample 63520), and its new connection hears calls 99 and 100 whole.
func TestMeasureTranscriptScoresADroppedStreamAsOneThatNeverDropped(t *testing.T) {
	runParallel(t)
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
		!strings.HasPrefix(lines[0], "reconnect keyterms=on n=1 ") || !strings.Contains(lines[0], " cut=4.970 cut_sample=79520 resume_file=2.wav ") ||
		!strings.HasPrefix(lines[1], "reconnect keyterms=off n=1 ") || !strings.Contains(lines[1], " cut=3.970 cut_sample=63520 resume_file=1.wav ") {
		t.Fatalf("reconnect lines:\n%s\nwant one for each stream, cut in the pause before the last final result:\n%s", strings.Join(lines, "\n"), got)
	}
	for _, line := range lines {
		if !strings.Contains(line, ` error="`) || strings.Contains(line, ` error=""`) || !strings.Contains(line, " resend_seconds=") || !strings.Contains(line, " sent_to=") {
			t.Fatalf("reconnect line %q lacks the error or the audio to send again", line)
		}
	}
	for mode, wantStart := range map[string]int{"on": 79520, "off": 63520} {
		if n, starts := fake.connections(mode); n != 2 || len(starts) != 2 || starts[0] != 0 || starts[1] != wantStart {
			t.Fatalf("keyterms=%s connections = %d starting at samples %v, want 2, the second at %d", mode, n, starts, wantStart)
		}
	}
}

// TestMeasureTranscriptHearsTheCallsAtTheCut fails if a call at the cut is lost: the audio from the
// seam, before the dropped connection's last final result, is sent again, so a call it had heard
// only in an interim result when it dropped is heard on the new connection, and Deepgram's new
// connection starts with no context, so a call within a second after the last final is heard there
// too. The keyterms-on stream drops at 5.0 s: call 125 (5.020 to 5.040 s) is then only in an
// interim, and call 126 (5.060 s) has reached no result.
func TestMeasureTranscriptHearsTheCallsAtTheCut(t *testing.T) {
	runParallel(t)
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

// seamWords is a result's words from triples of text, start and end.
func seamWords(spans ...any) []timedWord {
	var words []timedWord
	for i := 0; i < len(spans); i += 3 {
		words = append(words, timedWord{Text: spans[i].(string), From: spans[i+1].(float64), To: spans[i+2].(float64)})
	}
	return words
}

// TestTheSeamSplitsNoResult fails if a replacement could start where a result of the dropped
// connection has words on both sides, which would leave that result's words to two connections
// (Sol's reviews of #253 at a610e294, 910fdfb7, 1b80b1ba and f27e1da6 each found a score that
// changed at such a seam), or anywhere but the latest pause of at least the gap at or before the
// end of the last final result: then the file's start, and with that split too, the connection's
// start. The cases are the shapes those reviews found, each with a final "Okay." before it, on a
// connection that starts at 3.0 s in a file that starts at 2.0 s, with a 0.1 s gap; and the
// fallbacks. The test checks on its own that no result has words on both sides of each seam.
func TestTheSeamSplitsNoResult(t *testing.T) {
	okay := timedText{From: 3.0, To: 4.3, Text: "Okay.", Final: true, Words: seamWords("Okay.", 4.0, 4.3)}
	for _, tc := range []struct {
		name                 string
		results              []timedText
		fileStart, end, want float64
	}{
		{name: `an interim past the last final, its wake's context before the final's end ("Hey, Whisper. Sorry.")`, results: []timedText{okay,
			{From: 4.6, To: 5.6, Text: "Hey, Whisper. Sorry.", Words: seamWords("Hey,", 4.6, 4.8, "Whisper.", 5.1, 5.35, "Sorry.", 5.4, 5.6)},
			{From: 4.6, To: 5.0, Text: "Hey,", Final: true, Words: seamWords("Hey,", 4.6, 4.8)}}, fileStart: 2.0, end: 5.0, want: 4.45},
		{name: `an interim with two addresses ("Hey, Whisper. Sorry. Wispr, status?")`, results: []timedText{okay,
			{From: 4.6, To: 6.6, Text: "Hey, Whisper. Sorry. Wispr, status?", Words: seamWords("Hey,", 4.6, 4.8, "Whisper.", 5.1, 5.35, "Sorry.", 5.4, 5.6, "Wispr,", 6.0, 6.2, "status?", 6.2, 6.6)},
			{From: 4.6, To: 5.0, Text: "Hey,", Final: true, Words: seamWords("Hey,", 4.6, 4.8)}}, fileStart: 2.0, end: 5.0, want: 4.45},
		{name: `an interim whose words run past the final ("Whisper isn't")`, results: []timedText{okay,
			{From: 4.7, To: 5.15, Text: "Whisper isn't", Words: seamWords("Whisper", 4.8, 4.98, "isn't", 5.01, 5.15)},
			{From: 4.7, To: 5.0, Text: "Whisper isn't", Final: true, Words: seamWords("Whisper", 4.8, 4.9, "isn't", 4.91, 5.0)}}, fileStart: 2.0, end: 5.0, want: 4.55},
		{name: `an interim whose wake has its context in the final ("LINUX, Whisper. Go ahead.")`, results: []timedText{okay,
			{From: 4.5, To: 5.6, Text: "LINUX, Whisper. Go ahead.", Words: seamWords("LINUX,", 4.5, 4.6, "Whisper.", 4.7, 4.9, "Go", 5.2, 5.4, "ahead.", 5.4, 5.6)},
			{From: 4.5, To: 5.0, Text: "LINUX, Whisper.", Final: true, Words: seamWords("LINUX,", 4.5, 4.6, "Whisper.", 4.7, 4.9)}}, fileStart: 2.0, end: 5.0, want: 4.4},
		{name: `a phrase across the final's end ("Ghost Wispr, status?")`, results: []timedText{okay,
			{From: 4.9, To: 5.6, Text: "Ghost Wispr, status?", Words: seamWords("Ghost", 4.9, 5.0, "Wispr,", 5.05, 5.2, "status?", 5.35, 5.6)},
			{From: 4.9, To: 5.0, Text: "Ghost", Final: true, Words: seamWords("Ghost", 4.9, 5.0)}}, fileStart: 2.0, end: 5.0, want: 4.6},
		{name: `an interim wholly after a pause before the final's end ("Wispr.")`, results: []timedText{okay,
			{From: 4.5, To: 5.0, Text: "So.", Final: true, Words: seamWords("So.", 4.5, 4.7)},
			{From: 4.9, To: 5.5, Text: "Wispr.", Words: seamWords("Wispr.", 5.2, 5.3)}}, fileStart: 2.0, end: 5.0, want: 4.85},
		{name: "a pause that reaches the final's end", results: []timedText{okay,
			{From: 4.3, To: 5.0, Text: "Thanks.", Final: true, Words: seamWords("Thanks.", 4.4, 4.6)}}, fileStart: 2.0, end: 5.0, want: 4.8},
		{name: "no pause in the file: its start", results: []timedText{okay,
			{From: 4.5, To: 5.0, Text: "a b c d", Final: true, Words: seamWords("a", 4.5, 4.6, "b", 4.65, 4.75, "c", 4.8, 4.9, "d", 4.95, 5.0)}},
			fileStart: 4.5, end: 5.0, want: 4.5},
		{name: "no pause in the file, a word across its start: the connection's start", results: []timedText{okay,
			{From: 4.5, To: 5.0, Text: "a b c d", Final: true, Words: seamWords("a", 4.5, 4.6, "b", 4.65, 4.75, "c", 4.8, 4.9, "d", 4.95, 5.0)}},
			fileStart: 4.55, end: 5.0, want: 3.0},
	} {
		seam := transcriptSeam(tc.results, 3.0, tc.end, tc.fileStart, .1)
		if math.Abs(seam-tc.want) > 1e-9 {
			t.Errorf("%s: seam %.3f s, want %.3f s", tc.name, seam, tc.want)
		}
		for _, result := range tc.results {
			before := slices.ContainsFunc(result.Words, func(w timedWord) bool { return w.From < seam })
			after := slices.ContainsFunc(result.Words, func(w timedWord) bool { return w.To > seam })
			if before && after {
				t.Errorf("%s: the seam at %.3f s splits %q", tc.name, seam, result.Text)
			}
		}
	}
}

// TestAScoreCountsEachResultForOneConnection fails if a result counts for a connection it does not
// lie wholly in, or the new connection's hearing of the audio from the seam does not replace the
// dropped connection's: with the seam at 4.45 s, the dropped connection's "Okay." counts and its
// "Hey," and "Hey, Whisper. Sorry." do not, interim included; the new connection's results from the
// seam count, and one before it, which a connection that starts at the seam cannot return, does
// not. The score is then that of the counted results alone. With no reconnect every result counts.
func TestAScoreCountsEachResultForOneConnection(t *testing.T) {
	results := []timedText{
		{From: 3.0, To: 4.3, Text: "Okay.", Final: true, Words: seamWords("Okay.", 4.0, 4.3)},
		{From: 4.6, To: 5.6, Text: "Hey, Whisper. Sorry.", Words: seamWords("Hey,", 4.6, 4.8, "Whisper.", 5.1, 5.35, "Sorry.", 5.4, 5.6)},
		{From: 4.6, To: 5.0, Text: "Hey,", Final: true, Words: seamWords("Hey,", 4.6, 4.8)},
		{From: 4.0, To: 4.3, Text: "Wispr, stop.", Final: true, Segment: 1, Words: seamWords("Wispr,", 4.0, 4.2, "stop.", 4.2, 4.3)},
		{From: 4.45, To: 5.6, Text: "Hey, Whisper. Sorry.", Final: true, Segment: 1, Words: seamWords("Hey,", 4.62, 4.8, "Whisper.", 5.12, 5.35, "Sorry.", 5.4, 5.6)},
	}
	heard := heardResults(results, []float64{4.45})
	same := func(a, b timedText) bool { return a.Text == b.Text && a.Segment == b.Segment && a.From == b.From }
	if want := []timedText{results[0], results[4]}; !slices.EqualFunc(heard, want, same) {
		t.Fatalf("counted results %+v, want the dropped connection's \"Okay.\" and the new one's \"Hey, Whisper. Sorry.\"", heard)
	}
	for _, position := range []bool{true, false} {
		if score := scoreTranscriptWake(heard, nil, position); score.FalseWakes != 1 {
			t.Errorf("position %t: false wakes=%d, want 1, the new connection's", position, score.FalseWakes)
		}
	}
	if all := heardResults(results, nil); len(all) != len(results) {
		t.Fatalf("with no reconnect, %d of %d results count, want all", len(all), len(results))
	}
}

// TestMeasureTranscriptEndsUnknownAfterTooManyReconnects fails if a stream reconnects without
// bound: one that drops a fourth time, after three reconnects, ends UNKNOWN.
func TestMeasureTranscriptEndsUnknownAfterTooManyReconnects(t *testing.T) {
	runParallel(t)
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
	runParallel(t)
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
	runParallel(t)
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
	runParallel(t)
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
// recording as Deepgram receives the keyterms-on stream's CloseStream, the stream the verdict reads.
// With a clean close, the control, the read after the close ends the run UNKNOWN, as on main; with a
// reset after Finalize's reply, the run reads the status again before it accepts the drop, and ends
// UNKNOWN the same, with no final_drop, no reconnect and no keyterms-off stream. (Until #261 the
// keyterms-off stream met the recorder here; a comparison stream's UNKNOWN no longer ends the run,
// so the verdict's stream meets it.)
func TestMeasureTranscriptReadsTheStatusBeforeAFinalDrop(t *testing.T) {
	runParallel(t)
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
		fake.resetOnClose["on"] = reset
		fake.onCloseStream = func(mode string) {
			if mode == "on" {
				recording.Store(true)
			}
		}
		fake.mu.Unlock()
		out, code := runReconnect(t, status.URL, host)
		on, _ := fake.connections("on")
		off, _ := fake.connections("off")
		if code != 1 || on != 1 || off != 0 || !strings.Contains(out, "\nUNKNOWN: refusing to run while recording") ||
			strings.Contains(out, "final_drop ") || len(reconnectLines(out)) != 0 {
			t.Fatalf("reset on close %t: exit %d, %d keyterms=on and %d keyterms=off connections:\n%s\nwant exit 1, one keyterms=on connection and none without, the recorder's UNKNOWN, no final_drop and no reconnect",
				reset, code, on, off, out)
		}
	}
}

// TestMeasureTranscriptDoesNotCompleteAStreamCancelledAtItsLastStatusRead fails if a stream whose
// context is cancelled during the fresh status read before a final drop counts as complete (Sol's
// review of #253 at 593891be): the keyterms-on stream's first connection is reset on CloseStream
// after Deepgram's reply to Finalize, and the recorder, still safe, answers the next status read
// as the stream's context is cancelled. With a clean close, the control, the same cancellation
// during completeMeasurementStream's read after the close leaves the stream incomplete, with the
// cancellation as its error, as on main. Both end so, with no final drop and no reconnect.
func TestMeasureTranscriptDoesNotCompleteAStreamCancelledAtItsLastStatusRead(t *testing.T) {
	runParallel(t)
	audio, _ := reconnectInputs(t)
	files, err := filepath.Glob(filepath.Join(audio, "*.wav"))
	if err != nil || len(files) != reconnectFiles {
		t.Fatalf("corpus files %v (%v), want %d", files, err, reconnectFiles)
	}
	for _, reset := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		var closing atomic.Bool
		status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if closing.Load() {
				cancel()
			}
			_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
		}))
		t.Cleanup(status.Close)
		fake, host := startResettingDeepgram(t, nil)
		fake.mu.Lock()
		fake.resetOnClose["on"] = reset
		fake.onCloseStream = func(string) { closing.Store(true) }
		fake.mu.Unlock()
		run, err := reconnectStreamer(host).Stream(ctx, files, transcriptKeyterms(true), newMeasurementStatus(status.URL))
		cancel()
		if !closing.Load() || !errors.Is(err, context.Canceled) || run.final || run.finalDrop != nil || len(run.reconnects) != 0 {
			t.Fatalf("reset on close %t: CloseStream reached %t; err=%v final=%t final_drop=%v reconnects=%d; want the cancellation, incomplete, no final drop and no reconnect",
				reset, closing.Load(), err, run.final, run.finalDrop, len(run.reconnects))
		}
	}
}

// TestMeasureTranscriptEndsUnknownWhenDeepgramClosesWithoutFinalizing fails if a stream that
// Deepgram closed normally with no reply to Finalize counts as complete or reconnects (Sol's
// reviews of #253 at ab1dacb1, 910fdfb7 and f27e1da6): no connection failed, and main rejects such
// a stream, so it ends UNKNOWN with main's message, with no final_drop and no reconnect. Deepgram
// closes after CloseStream; or right after the last audio, before Finalize; or so, and the socket
// answers the close, Finalize then fails on the answered socket ("websocket: close sent"), which
// aborts it, and only then does the reader return the close (closeHold). Each with and without a
// final reaching the corpus's end.
func TestMeasureTranscriptEndsUnknownWhenDeepgramClosesWithoutFinalizing(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	for _, order := range []string{"after CloseStream", "before Finalize", "answered before Finalize, read after it"} {
		for _, atEnd := range []bool{true, false} {
			early := order != "after CloseStream"
			fake, host := startResettingDeepgram(t, nil)
			fake.mu.Lock()
			fake.noFinalizeReply, fake.closeAfterAudio, fake.finalAtEnd = !early, early, atEnd
			fake.mu.Unlock()
			streamer := reconnectStreamer(host)
			mains := []string{"\nUNKNOWN: deepgram stream ended before final completion\n"}
			var held *closeHold
			switch order {
			case "before Finalize": // Deepgram's close reaches the socket before its Finalize goes out
				wrapFirstOnSocket(streamer, func(s *deepgramSocket, _ api.LiveMessageCallback) measurementSocket { return finalizeLate{s} })
				// main's message for a socket already closed at Finalize, or, closed after it, the same
				mains = append(mains, "\nUNKNOWN: finalize Deepgram stream: deepgram socket closed\n")
			case "answered before Finalize, read after it":
				held = holdCloseAnswer(t)
				wrapFirstOnSocket(streamer, func(s *deepgramSocket, _ api.LiveMessageCallback) measurementSocket {
					return finalizeAfterAnswer{s, held}
				})
				mains = []string{"\nUNKNOWN: finalize Deepgram stream: deepgram write: "} // main's, for the failed write
			}
			audio, calls := reconnectInputs(t)
			var buf bytes.Buffer
			code := runMeasureTranscriptFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-calls", calls}, &buf, &buf, streamer)
			out := buf.String()
			if held != nil && (!held.ordered || held.err == nil) {
				t.Fatalf("%s, last final at the end %t: Finalize ran after the answer %t, and failed with %v; want it after the answer and failed:\n%s",
					order, atEnd, held.ordered, held.err, out)
			}
			asMain := slices.ContainsFunc(mains, func(m string) bool { return strings.Contains(out, m) })
			if n, _ := fake.connections("on"); code != 1 || n != 1 || !asMain || strings.Contains(out, "final_drop ") || len(reconnectLines(out)) != 0 {
				t.Fatalf("close %s, last final at the end %t: exit %d, %d connections:\n%s\nwant exit 1, one connection, main's UNKNOWN, no final_drop and no reconnect",
					order, atEnd, code, n, out)
			}
		}
	}
}

// closeHold holds a socket's reader once it has answered Deepgram's close, until Finalize has run
// (Sol's review of #253 at f27e1da6): answered closes once the answer went out, and release once
// Finalize returned; ordered says Finalize went out after the answer, and err is what it returned.
type closeHold struct {
	answered, release chan struct{}
	ordered           bool
	err               error
}

// holdCloseAnswer makes every socket's answer to Deepgram's close wait, after it went out, for the
// hold's release, for this test.
func holdCloseAnswer(t *testing.T) *closeHold {
	held := &closeHold{answered: make(chan struct{}), release: make(chan struct{})}
	answer := answerDeepgramClose
	var once sync.Once
	answerDeepgramClose = func(conn *websocket.Conn, code int) {
		answer(conn, code)
		once.Do(func() { close(held.answered) })
		select {
		case <-held.release:
		case <-time.After(5 * time.Second):
		}
	}
	t.Cleanup(func() { answerDeepgramClose = answer })
	return held
}

// finalizeAfterAnswer is a real Deepgram socket whose Finalize waits for the socket to answer
// Deepgram's close, goes out while the reader is held, and then lets the reader go on.
type finalizeAfterAnswer struct {
	*deepgramSocket
	held *closeHold
}

func (s finalizeAfterAnswer) Finalize() error {
	select {
	case <-s.held.answered:
		s.held.ordered = true
	case <-time.After(5 * time.Second):
	}
	s.held.err = s.deepgramSocket.Finalize()
	close(s.held.release)
	return s.held.err
}

// finalizeFails is a real Deepgram socket whose Finalize fails as a failed write does: the socket
// aborts itself, so its reader ends without reporting a close cause, and the write's error returns.
// It waits for the final result that reaches the corpus's end to arrive first, as it would before
// a write failed: it waits for the stream's results, not for a time. A 200 ms sleep let the abort
// come first under CI's load, and the run reconnected (sjawhar/ghost-wispr#257's first CI run). A
// wait that expires fails the test (Sol's review of #257 at 7ae74c43): the final could still reach
// the results before the stream's check, and the test would pass without the case it sets up.
type finalizeFails struct {
	*deepgramSocket
	results *measurementResults
	t       *testing.T
}

func (s finalizeFails) Finalize() error {
	end := float64(reconnectFiles*reconnectFileSamples) / local.SampleRate
	for deadline := time.Now().Add(5 * time.Second); s.results.finalTo() < end; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Errorf("finalizeFails: no final result reached the corpus end (%g s) in 5 s; the last ends at %g s", end, s.results.finalTo())
			break
		}
	}
	s.abort()
	return errors.New("deepgram write: i/o timeout")
}

// finalizeLate is a real Deepgram socket whose Finalize goes out only once its reader has returned
// Deepgram's close, so a close Deepgram sent right after the last audio reaches the socket before
// Finalize. It waits for the reader, not for a time: under load, a Finalize sent first can reach
// the closed peer, whose reset discards the close before the reader reads it.
type finalizeLate struct{ *deepgramSocket }

func (s finalizeLate) Finalize() error {
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
	}
	return s.deepgramSocket.Finalize()
}

// wrapFirstOnSocket hands the keyterms-on stream's first socket of streamer, and the results it
// reports to, to wrap.
func wrapFirstOnSocket(streamer *liveTranscriptStreamer, wrap func(*deepgramSocket, api.LiveMessageCallback) measurementSocket) {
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
			return wrap(socket.(*deepgramSocket), callback), nil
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
	runParallel(t)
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
			wrapFirstOnSocket(streamer, func(s *deepgramSocket, results api.LiveMessageCallback) measurementSocket {
				return finalizeFails{s, results.(*measurementResults), t}
			})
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
