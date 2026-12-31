package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// The program's own speech-to-text (round 9 of sjawhar/ghost-wispr #361,
// lane AB, INFRA-10431): Sami's answer to a proposal is judged on words the
// program transcribes itself from the microphone audio it stamped, so that
// each word's start falls on the page's clock (Call.listen). The engine's
// transcript gives no time a word began, only when its text came, so it
// decides no consent (Sol's eighth review, finding 1).

// Listener opens one stream of the program's own speech-to-text of the
// call's microphone audio: PCM16 mono at MicRate in, final words out.
type Listener func(ctx context.Context) (ListenStream, error)

// ListenStream is one speech-to-text stream. Send never blocks: when the
// stream cannot take the frame at once it fails, and the caller closes the
// stream, as its words would be timed against audio it never had. Results
// is closed when the stream ends.
type ListenStream interface {
	Send(pcm []byte) error
	Results() <-chan ListenResult
	Close() error
}

// ListenResult is the stream's final words since its last result, and
// whether Sami's utterance ended with them (End).
type ListenResult struct {
	Words []ListenWord
	End   bool
}

// ListenWord is one word, its start and end in seconds of the stream's
// audio from its first sample.
type ListenWord struct {
	Text       string
	Start, End float64
}

// listenURL is Deepgram's streaming speech-to-text of PCM16 at MicRate:
// nova-3, with word times (each result's), interim results and an end of
// each utterance (speech_final after 400 ms of silence, UtteranceEnd after
// 1 s). mip_opt_out keeps Sami's audio out of Deepgram's model improvement.
const listenURL = "wss://api.deepgram.com/v1/listen?model=nova-3&encoding=linear16&sample_rate=16000&channels=1" +
	"&interim_results=true&endpointing=400&utterance_end_ms=1000&punctuate=true&mip_opt_out=true"

// listenBuffer is how many frames a stream holds unsent: 5 s.
const listenBuffer = 250

// listenKeepAlive is how long a stream sends no audio before it sends a
// KeepAlive: Deepgram closes a stream after 10 s with neither.
const listenKeepAlive = 5 * time.Second

// listenWriteWait bounds one write to the stream's socket.
const listenWriteWait = 5 * time.Second

// errListenFull is Send's failure when the stream holds listenBuffer
// frames unsent.
var errListenFull = errors.New("the speech-to-text stream is behind")

// errListenClosed is Send's failure once the stream ended.
var errListenClosed = errors.New("the speech-to-text stream ended")

// DeepgramListener is Deepgram's streaming speech-to-text, signed in with
// key, at url (listenURL when "").
func DeepgramListener(key, url string) Listener {
	if url == "" {
		url = listenURL
	}
	return func(ctx context.Context) (ListenStream, error) {
		if key == "" {
			return nil, errors.New("no Deepgram key is set")
		}
		header := http.Header{"Authorization": []string{"Token " + key}}
		dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
		conn, resp, err := dialer.DialContext(ctx, url, header)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			if resp != nil {
				return nil, fmt.Errorf("listen: connect: HTTP %d", resp.StatusCode)
			}
			return nil, fmt.Errorf("listen: connect: %w", err)
		}
		s := &dgListen{conn: conn, audio: make(chan []byte, listenBuffer), results: make(chan ListenResult, 64), done: make(chan struct{})}
		go s.write()
		go s.read()
		return s, nil
	}
}

// dgListen is one Deepgram speech-to-text socket.
type dgListen struct {
	conn    *websocket.Conn
	audio   chan []byte
	results chan ListenResult
	done    chan struct{}
	once    sync.Once
}

func (s *dgListen) Send(pcm []byte) error {
	select {
	case <-s.done:
		return errListenClosed
	default:
	}
	select {
	case s.audio <- pcm:
		return nil
	default:
		return errListenFull
	}
}

func (s *dgListen) Results() <-chan ListenResult { return s.results }

// Close ends the stream: its writer tells Deepgram and closes the socket,
// and Results closes with it.
func (s *dgListen) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

// write sends the audio as it comes, and a KeepAlive after listenKeepAlive
// with none. It is the socket's one writer: once the stream ends it sends
// CloseStream and closes the socket, which ends the reader.
func (s *dgListen) write() {
	idle := time.NewTimer(listenKeepAlive)
	defer idle.Stop()
	defer func() { _ = s.conn.Close() }()
	for {
		var msg []byte
		kind := websocket.BinaryMessage
		select {
		case <-s.done:
			_ = s.conn.SetWriteDeadline(time.Now().Add(time.Second))
			_ = s.conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"CloseStream"}`))
			return
		case msg = <-s.audio:
		case <-idle.C:
			msg, kind = []byte(`{"type":"KeepAlive"}`), websocket.TextMessage
		}
		idle.Reset(listenKeepAlive)
		_ = s.conn.SetWriteDeadline(time.Now().Add(listenWriteWait))
		if err := s.conn.WriteMessage(kind, msg); err != nil {
			_ = s.Close()
			return
		}
	}
}

// read hands on each final result until the socket ends.
func (s *dgListen) read() {
	defer close(s.results)
	defer func() { _ = s.Close() }()
	for {
		kind, data, err := s.conn.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			continue
		}
		r, ok := parseListen(data)
		if !ok {
			continue
		}
		select {
		case s.results <- r:
		case <-s.done:
			return
		}
	}
}

// parseListen is one Deepgram message as a result: a final Results
// message's words, ended when it is speech_final, or an UtteranceEnd. A
// result that is not final, and every other message, is none: an interim
// result's words may still change.
func parseListen(data []byte) (ListenResult, bool) {
	var m struct {
		Type        string          `json:"type"`
		IsFinal     bool            `json:"is_final"`
		SpeechFinal bool            `json:"speech_final"`
		Channel     json.RawMessage `json:"channel"`
	}
	if json.Unmarshal(data, &m) != nil {
		return ListenResult{}, false
	}
	switch m.Type {
	case "UtteranceEnd":
		return ListenResult{End: true}, true
	case "Results":
	default:
		return ListenResult{}, false
	}
	if !m.IsFinal {
		return ListenResult{}, false
	}
	var ch struct {
		Alternatives []struct {
			Words []struct {
				Word       string  `json:"word"`
				Punctuated string  `json:"punctuated_word"`
				Start      float64 `json:"start"`
				End        float64 `json:"end"`
			} `json:"words"`
		} `json:"alternatives"`
	}
	if json.Unmarshal(m.Channel, &ch) != nil {
		return ListenResult{}, false
	}
	r := ListenResult{End: m.SpeechFinal}
	if len(ch.Alternatives) > 0 {
		for _, w := range ch.Alternatives[0].Words {
			text := strings.TrimSpace(w.Punctuated)
			if text == "" {
				text = strings.TrimSpace(w.Word)
			}
			if text != "" {
				r.Words = append(r.Words, ListenWord{Text: text, Start: w.Start, End: w.End})
			}
		}
	}
	if len(r.Words) == 0 && !r.End {
		return ListenResult{}, false
	}
	return r, true
}
