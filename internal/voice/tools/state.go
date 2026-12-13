package tools

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func registerStateHandler(set *Set, cfg *Config) {
	if cfg.State == nil || cfg.Store == nil {
		return
	}
	set.handlers["wispr_state"] = handler{
		function: Function{
			Name:        "wispr_state",
			Description: "Read Wispr's capture and light state, held results, pending replies, and meeting-voice help.",
			Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false}`),
		},
		run: func(ctx context.Context, call *Call) Result { return wisprState(ctx, cfg, call) },
	}
}

type replyPending struct {
	Text    string `json:"text"`
	Target  string `json:"target"`
	EventID string `json:"event_id"`
}

func wisprState(_ context.Context, cfg *Config, call *Call) Result {
	if cfg.State == nil || cfg.Store == nil {
		return errorResult(errors.New("wispr state is unavailable"))
	}
	if err := decodeArgs(call, &struct{}{}); err != nil {
		return refusedResult("wispr_state arguments must be an object")
	}
	items, err := cfg.Store.VoiceItems(call.SessionID)
	if err != nil {
		return errorResult(err)
	}
	state := cfg.State.State()
	held, pending := voiceRecordState(items)
	return jsonResult(struct {
		Capture      string         `json:"capture"`
		Light        string         `json:"light"`
		Engine       string         `json:"engine"`
		HeldResults  []string       `json:"held_results"`
		ReplyPending []replyPending `json:"reply_pending"`
		Help         string         `json:"help"`
	}{
		Capture: state.Capture, Light: state.Light, Engine: state.Engine,
		HeldResults: held, ReplyPending: pending, Help: wisprHelp,
	})
}

func voiceRecordState(items []storage.VoiceItem) ([]string, []replyPending) {
	held := make([]string, 0, len(items))
	replied := make(map[int64]bool, len(items))
	for i := range items {
		item := &items[i]
		if item.Kind == "reply" && item.ReplyTo != nil {
			replied[*item.ReplyTo] = true
		}
	}
	pending := make([]replyPending, 0, len(items))
	for i := range items {
		item := &items[i]
		if item.Held && item.Status != storage.VoiceDeliveryUnknown && item.Text != "" {
			held = append(held, item.Text)
		}
		if item.Kind == "message" && item.Name == "ask_agent" && item.Status == string(StatusOK) && item.EventID != "" && !replied[item.ID] {
			pending = append(pending, replyPending{Text: item.Text, Target: item.Target, EventID: item.EventID})
		}
	}
	return held, pending
}
