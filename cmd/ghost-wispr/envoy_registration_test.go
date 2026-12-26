package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestTheVoiceRegistersInADeliveryMode fails if the unit's registration does
// not advertise steer. Envoy answers a send to a session that advertises no
// delivery mode with the state no_receiver, so an agent that messages the
// voice is told that the voice takes no message, although the message reaches
// the room (deploy/pi/accept-voice.sh, the agent-send-state step).
func TestTheVoiceRegistersInADeliveryMode(t *testing.T) {
	runParallel(t)
	natsURL, _ := localNATS(t)
	registered := make(chan []string, 4)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/interests/subscribe" {
			var body struct {
				Capabilities []string `json:"capabilities"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("the registration body: %v", err)
			}
			select {
			case registered <- body.Capabilities:
			default:
			}
		}
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer hub.Close()
	open := func(ctx context.Context, l *envoy.Listener, cfg *envoy.SessionConfig) (envoySession, error) {
		local := *cfg
		local.NATSURL = natsURL
		return envoy.OpenSession(ctx, l, &local)
	}
	stop, err := startEnvoySession(context.Background(), hub.URL, envoy.EnvoyState{SessionID: "steer-test"}, discardLogger,
		envoyOpener{open: open}, nil, func(envoySession) {})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		stop(ctx)
	}()
	select {
	case capabilities := <-registered:
		if !slices.Contains(capabilities, "steer") {
			t.Fatalf("the voice registered with capabilities %q, which do not name steer: Envoy answers a send to a session with no delivery mode no_receiver", capabilities)
		}
	case <-time.After(testWait):
		t.Fatal("the voice never registered")
	}
}
