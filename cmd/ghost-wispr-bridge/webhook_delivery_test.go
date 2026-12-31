package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// observedWebhookContext signals when the handler reaches its blocking
// delivery select, without sleeping or inspecting receiver internals.
type observedWebhookContext struct {
	context.Context
	once  sync.Once
	ready chan struct{}
}

func (c *observedWebhookContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.ready) })
	return c.Context.Done()
}

func TestAWebhookRetryIsNotAcknowledgedBeforeDelivery(t *testing.T) {
	events := make(chan webhookEvent)
	r, err := newWebhookReceiver(webhookTestSecret, events, newLogger(io.Discard, "bridge", slog.LevelDebug))
	if err != nil {
		t.Fatal(err)
	}
	body, signature := webhookSignedLog(t, "overlapping-attempts")
	firstCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	post := func(ctx context.Context) (<-chan int, <-chan struct{}) {
		observed := &observedWebhookContext{Context: ctx, ready: make(chan struct{})}
		result := make(chan int, 1)
		go func() {
			req := httptest.NewRequestWithContext(observed, http.MethodPost, webhookPath, bytes.NewReader(body))
			req.Header.Set("X-Webhook-Signature", signature)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			result <- w.Code
		}()
		return result, observed.ready
	}
	first, ready := post(firstCtx)
	clockRecv(t, ready, time.Second, "the first attempt to reach delivery")
	second, waiting := post(t.Context())
	clockRecv(t, waiting, time.Second, "the retry to reach delivery")
	select {
	case code := <-second:
		t.Fatalf("retry returned %d before either request delivered its event", code)
	default:
	}
	// The canceled attempt returns before the test takes an event: with a
	// reader on the events at the same time, its delivery select could take
	// the send as well as the cancel.
	cancel()
	if code := clockRecv(t, first, time.Second, "the canceled attempt to return"); code != http.StatusServiceUnavailable {
		t.Errorf("canceled attempt returned %d, want 503", code)
	}
	clockRecv(t, events, time.Second, "the retry's delivery after the original request was canceled")
	if code := <-second; code != http.StatusOK {
		t.Errorf("delivered retry returned %d, want 200", code)
	}
}
