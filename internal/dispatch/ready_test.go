package dispatch

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
)

// An issue is sent only where Ready lets it: no byte of it reaches Dispatch when
// Ready refuses it before the request waits for a connection, nor when it does
// once the request has one, a new one or a kept one, over HTTP/1 and HTTP/2. A
// refused issue leaves the client working. The control: with no refusal it is
// sent once, after both asks.
func TestAnIssueThatIsNotReadyIsNotSent(t *testing.T) {
	notReady := errors.New("not ready")
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		for _, kept := range []bool{false, true} {
			for refusedAt := range 3 { // the ask that is refused, or 0 for none
				var requests, active atomic.Int32
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if r.Proto != protocol {
						t.Errorf("the request came over %s, want %s", r.Proto, protocol)
					}
					_, _ = io.WriteString(w, `{"id":"one","key":"ABC-1","assignee":null,"route":null}`)
				}))
				server.EnableHTTP2 = protocol == "HTTP/2.0"
				server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
					if state == http.StateActive { // a byte of a request came
						active.Add(1)
					}
				}
				server.StartTLS()
				client, err := NewClient(server.URL, "token", server.Client())
				if err != nil {
					t.Fatal(err)
				}
				client.SetActorSource(func() string { return "pi" })
				file := func(ctx context.Context, ready func() error) error {
					_, err := client.CreateIssue(ctx, NewIssue{Project: "ABC", Title: "title", Ready: ready})
					return err
				}
				if kept {
					if err := file(t.Context(), nil); err != nil {
						t.Fatalf("control: the issue that opens the connection: %v", err)
					}
				}
				sent, came := requests.Load(), active.Load()
				asks, reused := 0, false
				ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }})
				err = file(ctx, func() error {
					if asks++; asks == refusedAt {
						return notReady
					}
					return nil
				})
				stopped := refusedAt != 0
				if errors.Is(err, notReady) != stopped || (err != nil) != stopped || requests.Load()-sent == 1 == stopped {
					t.Errorf("%s, kept %v, refused at ask %d: %v, and %d requests reached Dispatch", protocol, kept, refusedAt, err, requests.Load()-sent)
				}
				if want := map[int]int{0: 2, 1: 1, 2: 2}[refusedAt]; asks != want || refusedAt != 1 && reused != kept {
					t.Errorf("control: %s, kept %v, refused at ask %d: %d asks, want %d, on a kept connection %v", protocol, kept, refusedAt, asks, want, reused)
				}
				if protocol == "HTTP/1.1" && stopped && active.Load() != came { // an HTTP/2 connection sends its own preface
					t.Errorf("kept %v, refused at ask %d: bytes of the request reached Dispatch", kept, refusedAt)
				}
				if err := file(t.Context(), nil); err != nil {
					t.Errorf("%s, kept %v, refused at ask %d: the next issue: %v", protocol, kept, refusedAt, err)
				}
				server.Close()
			}
		}
	}
}

// connects is a transport that gets a connection for a request, sends its body,
// and then, as net/http does when a kept connection broke, gets another one and
// sends the body again. It keeps what it sent.
type connects struct{ sent []string }

func (c *connects) RoundTrip(request *http.Request) (*http.Response, error) {
	body := request.Body
	for range 2 {
		httptrace.ContextClientTrace(request.Context()).GotConn(httptrace.GotConnInfo{})
		words, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		c.sent = append(c.sent, string(words))
		if body, err = request.GetBody(); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("the connection broke")
}

// A request that net/http sends again on another connection is asked about
// again there. The control: with no refusal both connections get the words.
func TestAnIssueSentAgainIsAskedAboutAgain(t *testing.T) {
	notReady := errors.New("not ready")
	for _, refused := range []bool{false, true} {
		transport := &connects{}
		client, err := NewClient("http://dispatch.example.test", "token", &http.Client{Transport: transport})
		if err != nil {
			t.Fatal(err)
		}
		client.SetActorSource(func() string { return "pi" })
		asks := 0
		_, err = client.CreateIssue(t.Context(), NewIssue{Project: "ABC", Title: "the gate", Ready: func() error {
			if asks++; refused && asks == 3 {
				return notReady
			}
			return nil
		}})
		if errors.Is(err, notReady) != refused || asks != 3 || len(transport.sent) != 2 || !strings.Contains(transport.sent[0], "the gate") || strings.Contains(transport.sent[1], "the gate") == refused {
			t.Errorf("refused %v: %v after %d asks, sent %q", refused, err, asks, transport.sent)
		}
	}
}
