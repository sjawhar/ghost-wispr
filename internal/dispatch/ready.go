package dispatch

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
)

// whenReady is client with every request held to ready (readyTransport).
func whenReady(client *http.Client, ready func() error) *http.Client {
	if ready == nil {
		return client
	}
	held := *client
	held.Transport = readyTransport{next: client.Transport, ready: ready}
	return &held
}

// readyTransport sends a request only where ready gives no error, and else
// returns that error with no byte sent. It asks before the request waits for a
// connection, so that a stopped one opens none, and again once the request has
// its connection, a new one or a kept one: net/http then waits for nothing more
// before it writes.
type readyTransport struct {
	next  http.RoundTripper
	ready func() error
}

func (t readyTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	data, err := io.ReadAll(request.Body)
	_ = request.Body.Close()
	if err != nil {
		return nil, err
	}
	if err := t.ready(); err != nil {
		return nil, err
	}
	// The body is the one that is sent, also when net/http tries again on
	// another connection.
	var body *bytes.Reader
	fresh := func() (io.ReadCloser, error) {
		body = bytes.NewReader(data)
		return io.NopCloser(body), nil
	}
	ctx, stop := context.WithCancelCause(request.Context())
	// HTTP/2 writes nothing of a request whose context has ended, and HTTP/1
	// nothing of one whose body is shorter than its Content-Length.
	got := func(httptrace.GotConnInfo) {
		if err := t.ready(); err != nil {
			stop(err)
			body.Reset(nil)
		}
	}
	request = request.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: got}))
	request.Body, _ = fresh()
	request.GetBody = fresh
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	response, err := next.RoundTrip(request)
	if err != nil && ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return response, err
}
