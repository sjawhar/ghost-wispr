package voice

import (
	"context"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// LoopConfig wires the exchange loop.
type LoopConfig struct {
	Voice          func() (Voice, error)
	Enabled        func() bool
	Tools          Tools
	Recorder       Recorder
	Tap            *Tap
	Output         *audio.Output
	Detector       *transcript.Detector
	Session        func() string
	SessionMark    func() (string, uint64)
	SessionOfStart func(uint64) string
	Projects       func() []string
	Waiting        WaitingLight
	Timing         func(event, sessionID string, at monoclock.Stamp, kv ...any)
	Notify         func(kind, sessionID string)
	Notice         func(context.Context, string, string, string) error
	Clock          func() time.Time
}

// Tools is the function-set surface the loop uses.
type Tools interface {
	Functions() []tools.Function
	Run(context.Context, tools.Call) tools.Result
	Heard(string, time.Time)
	Busy() bool
	Sending() bool
	SetActHooks(tools.ActHooks)
	Cancel(string)
}

// Loop will drive conversations in S1-4.
type Loop struct{}

// NewLoop returns an empty loop until S1-4 supplies its behavior.
func NewLoop(*LoopConfig) *Loop { return &Loop{} }
