package main

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// projectKeysEvery is how often the unit reads Dispatch's project keys again.
const projectKeysEvery = 24 * time.Hour

// projectKeys holds Dispatch's project keys, read at start-up and each day:
// keyterms of the live transcript, and the projects whose spoken keys the
// voice writes as keys (R4).
type projectKeys struct {
	mu   sync.RWMutex
	keys []string
}

// Get returns the keys known, nil before the first read answered.
func (p *projectKeys) Get() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.keys
}

func (p *projectKeys) set(keys []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys = slices.Clone(keys)
}

// unitProjectKeys starts the unit's reads of Dispatch's project keys into keys, as the unit does
// at start-up: when the speaker is on and the unit has its Dispatch token and URL, until ctx
// ends. ghost-wispr measure gptlive-timeline -product reads them so too, for file_issue's
// description.
func unitProjectKeys(ctx context.Context, cfg *config.Config, logger *slog.Logger, keys *projectKeys) {
	if !cfg.SpeakerEnabled || cfg.DispatchToken == "" || cfg.Concierge.DispatchURL == "" {
		return
	}
	client, err := dispatch.NewClient(cfg.Concierge.DispatchURL, cfg.DispatchToken, newDispatchHTTP(logger))
	if err != nil {
		slog.Warn("Dispatch's project keys", "error", err)
		return
	}
	watchProjectKeys(ctx, client.Projects, projectKeysEvery, keys)
}

// watchProjectKeys reads the keys at once, then every every, in the
// background until ctx ends, so a Dispatch out of reach never holds the
// start; a live request dialled before the first read answers carries no
// project keys. A read that fails keeps the keys known.
func watchProjectKeys(ctx context.Context, read func(context.Context) ([]string, error), every time.Duration, keys *projectKeys) {
	refresh := func() {
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		got, err := read(readCtx)
		if err != nil {
			if ctx.Err() != nil {
				return // stopped, as at shutdown: nothing to warn of
			}
			slog.Warn("read Dispatch's project keys, for the voice's keyterms", "error", err)
			return
		}
		keys.set(got)
	}
	go func() {
		refresh()
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
}
