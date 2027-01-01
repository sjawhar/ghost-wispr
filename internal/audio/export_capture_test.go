package audio

// MicCaptureRate is the rate, in frames a second, that m times buffers by:
// its nominal rate, which the stamps from the count alone take.
func MicCaptureRate(m *Mic) float64 { return float64(m.sampleRate) }

// MicCaptureLeastRise is the least the count of m's stream rose by since its
// start, as the capture clock keeps it: 0, as the stamps from the count
// alone keep none.
func MicCaptureLeastRise(m *Mic) int { return 0 }
