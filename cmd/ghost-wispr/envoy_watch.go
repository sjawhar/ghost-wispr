package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

const envoyWatchUsage = "usage: ghost-wispr envoy-watch"

// envoyWatchTopic is what envoy-watch follows: every notification the unit
// publishes.
const envoyWatchTopic = "notifications.ghostwispr.>"

// envoyWatchClose bounds the removal of the watch's topic and registration.
const envoyWatchClose = 10 * time.Second

// runEnvoyWatchCommand is `ghost-wispr envoy-watch`, which prints each
// notification of the unit the Envoy hub delivers (watchEnvoy), with the unit's
// config and .env, until its standard input ends or a signal stops it.
func runEnvoyWatchCommand(ctx context.Context, args []string, configPath string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		_, _ = fmt.Fprintln(stderr, envoyWatchUsage)
		return 2
	}
	store, _, err := loadRuntimeConfig(configPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "envoy-watch: UNKNOWN: the config could not be read: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	cfg := store.Get()
	return watchEnvoy(ctx, &cfg, "", stdin, stdout, stderr, slog.Default())
}

// watchEnvoy opens an Envoy session of its own, apart from the unit's, under a
// broker token traded for the unit's Google identity, as the unit's own calls
// to the hub are: the hub admits no session without one, and a session
// subscribes to no notification topic itself. It registers envoyWatchTopic,
// and once the listener stored it and gave the session a consumer on the
// notification stream it says so on stderr ("envoy-watch: watching ..."),
// then prints each envelope the hub delivers as one JSON line, as it came,
// from then until stdin ends or ctx does; then it removes the topic and the
// registration. A session not admitted, not registered or given no consumer
// is UNKNOWN, on stderr, with exit 1 and nothing on stdout, never an empty
// list of notifications. natsURL is the hub's NATS address; empty is the
// listener's host (envoy.NATSURLFor).
func watchEnvoy(ctx context.Context, cfg *config.Config, natsURL string, stdin io.Reader, stdout, stderr io.Writer, logger *slog.Logger) int {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(stderr, "envoy-watch: "+format+"\n", args...) }
	unknown := func(format string, args ...any) int {
		say("UNKNOWN: "+format, args...)
		return 1
	}
	if cfg.Concierge.EnvoyURL == "" {
		return unknown("no concierge.envoy_url names the Envoy hub's listener")
	}
	if cfg.EnvoyBrokerURL == "" {
		return unknown("no %sENVOY_BROKER_URL, so the watch has no broker token, and the hub admits no session without one", config.EnvPrefix)
	}
	id := uuid.NewString()
	credential, err := envoyBrokerSource(cfg, func() (string, error) { return id, nil }, logger)
	if err != nil {
		return unknown("not admitted: the broker %s cannot be used: %v", config.EnvPrefix+"ENVOY_BROKER_URL", err)
	}
	listener, err := envoy.NewListener(cfg.Concierge.EnvoyURL, newEnvoyHTTP(logger, credential))
	if err != nil {
		return unknown("%v", err)
	}
	life, end := context.WithCancel(ctx)
	defer end()
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		end()
	}()
	var printing sync.Mutex
	host, _ := os.Hostname()
	session, err := envoy.OpenSession(life, listener, &envoy.SessionConfig{
		SessionID: id, NATSURL: natsURL, Title: "ghost-wispr envoy-watch", Dir: "ghost-wispr", Host: host,
		Plugin: "ghost-wispr-envoy-watch", PluginVersion: Version, Topics: []string{envoyWatchTopic},
		Logger: logger, Credential: credential,
		Deliver: func(_ context.Context, message *envoy.Message) error {
			var line bytes.Buffer
			if err := json.Compact(&line, message.Envelope); err != nil {
				return err
			}
			line.WriteByte('\n')
			printing.Lock()
			defer printing.Unlock()
			if _, err := stdout.Write(line.Bytes()); err != nil {
				end()
				return err
			}
			return nil
		},
	})
	if err != nil {
		var refused *envoy.ListenerError
		if errors.As(err, &refused) {
			return unknown("not registered: the listener refused session %s: %v", id, err)
		}
		return unknown("not admitted: the hub did not take session %s: %v", id, err)
	}
	leave := func() error {
		closeCtx, cancel := context.WithTimeout(context.Background(), envoyWatchClose)
		defer cancel()
		return session.Close(closeCtx)
	}
	registration := session.Registration()
	if !slices.Contains(registration.Topics, envoyWatchTopic) {
		_ = leave()
		return unknown("not registered: the listener stored %q for session %s, not %s", registration.Topics, id, envoyWatchTopic)
	}
	if registration.Delivery != "consumer" || registration.StreamID == "" {
		_ = leave()
		return unknown("no delivery stream: the listener gave session %s delivery %q and no consumer on the notification stream, so no stored notification reaches it", id, registration.Delivery)
	}
	say("watching %s as session %s, delivered from stream %s at sequence %d", envoyWatchTopic, id, registration.StreamID, registration.ConsumerStart)
	<-life.Done()
	if err := leave(); err != nil {
		say("session %s did not remove its topic and registration: %v; the listener drops a registration no heartbeat renews within the hour", id, err)
		return 1
	}
	say("left session %s: its topic and its registration are removed", id)
	return 0
}
