package audio

// MicCaptureRate is the rate, in frames a second, that m's capture clock
// times buffers by (CaptureClock.Rate).
func MicCaptureRate(m *Mic) float64 { return m.capture.Rate() }

// MicCaptureLeastRise is the least the count of m's capture rose by since
// its stream's start (CaptureClock's step).
func MicCaptureLeastRise(m *Mic) int {
	c := m.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.step
}
