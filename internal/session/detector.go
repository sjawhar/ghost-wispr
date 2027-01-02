package session

import (
	"sync"
	"time"
)

type Detector struct {
	timeout      time.Duration
	mu           sync.Mutex
	timer        *time.Timer
	onSessionEnd func(session string)
}

func NewDetector(timeout time.Duration) *Detector {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Detector{timeout: timeout}
}

// OnSessionEnd sets the callback a silence timer that runs out calls, with
// the session it was armed for (OnUtteranceEnd).
func (d *Detector) OnSessionEnd(callback func(session string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onSessionEnd = callback
}

func (d *Detector) OnSpeech() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
}

// OnUtteranceEnd starts the silence timer for session, in place of any
// timer running.
func (d *Detector) OnUtteranceEnd(session string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.timer != nil {
		d.timer.Stop()
	}

	d.timer = time.AfterFunc(d.timeout, func() {
		d.mu.Lock()
		callback := d.onSessionEnd
		d.timer = nil
		d.mu.Unlock()

		if callback != nil {
			callback(session)
		}
	})
}

// SetTimeout updates the silence timeout duration.
// The new timeout takes effect on the next OnUtteranceEnd call.
func (d *Detector) SetTimeout(timeout time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if timeout > 0 {
		d.timeout = timeout
	}
}

// Timeout returns the silence timeout duration.
func (d *Detector) Timeout() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.timeout
}
