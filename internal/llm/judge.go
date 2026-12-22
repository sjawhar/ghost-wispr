package llm

import (
	"errors"
	"net/url"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/providers"
)

// NewJudge returns the client of a model judge on ref, a provider/model of
// cfg resolved as summarization.model is, on set's provider of it, and how
// it asks, for a report's header. It asks at temperature 0, so an input
// gets the same verdict each run, except on an OpenAI API provider, which
// it asks at its default: the model gateway's reasoning models there refuse
// any temperature but 1 (HTTP 400, "Only temperature=1 is supported"), as
// cmd/ear-corpus's judge found. Some models refuse temperature 0 on the
// Anthropic API as well (the gateway's claude-sonnet-5-5 answers that 400):
// such a judge fails every call, so a caller reports no verdict, and the
// judge needs a model that takes temperature 0.
func NewJudge(cfg *config.Config, set *providers.Set, ref string) (Client, string, error) {
	p, model, err := set.Model(cfg, config.RoleSummarization, ref)
	if err != nil {
		return nil, "", err
	}
	if err := p.Ready(); err != nil {
		return nil, "", err
	}
	var opts []Option
	asks := "at its provider's default temperature: an OpenAI API provider's reasoning models take none but 1"
	if p.API != config.APIOpenAI {
		opts, asks = append(opts, WithTemperature(0)), "at temperature 0"
	}
	client, err := NewClient(p, model, opts...)
	if err != nil {
		return nil, "", err
	}
	return client, asks, nil
}

// QuietError is a model error without a URL, which can hold a key: a
// transport error loses it. The clients' own errors keep none of the
// provider's words (providererr).
func QuietError(err error) error {
	var transport *url.Error
	if errors.As(err, &transport) {
		return transport.Err
	}
	return err
}
