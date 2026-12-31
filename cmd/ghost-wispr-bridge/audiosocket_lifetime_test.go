package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/memnet"
)

// A replacement or shutdown must cancel a reader blocked behind the audio
// consumer, not merely close the network connection it is no longer reading.
func TestReplacingAnAudioSocketReleasesItsBlockedReader(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "shutdown"
		if replace {
			name = "replacement"
		}
		runInBubble(t, name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			parsed := make(chan struct{}, 2)
			finished := make(chan struct{}, 2)
			in := make(chan audioIn)
			defer func() { // a reader that stays blocked fails this test alone
				select {
				case <-in:
				default:
				}
			}()
			sock := newAudioSocket([]byte(audiosocketKey), in, func() time.Time {
				parsed <- struct{}{}
				return audiosocketNow
			})
			sock.Register("nonce-1")
			ln := memnet.Listen()
			srv := memServer(ln)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sock.ServeHTTP(w, r.WithContext(ctx))
				finished <- struct{}{}
			}))
			srv.Start()
			defer srv.Close()
			defer sock.closeConn()
			url := "ws" + strings.TrimPrefix(srv.URL, "http") + audioSocketPath + audiosocketSecret1
			dialer := websocket.Dialer{NetDialContext: peerDial(t, ln)}
			first, _, err := dialer.Dial(url, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = first.Close() }()
			audiosocketWrite(t, first, websocket.TextMessage, `{"trigger":"realtime_audio.mixed","data":{"chunk":"AQACAA=="}}`)
			clockRecv(t, parsed, time.Second, "the first socket to decode its audio")
			if replace {
				second, _, err := dialer.Dial(url, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = second.Close() }()
			} else {
				sock.closeConn()
			}
			clockRecv(t, finished, time.Second, "the old audio reader to end after its connection closed")
			select {
			case a := <-in:
				t.Fatalf("the closed socket delivered stale audio: %v", a.PCM)
			default:
			}
		})
	}
}
