package phone

import "context"

// The API of the program's outcome lines, with no line player yet: the
// tests of outcome_test.go compile against it and fail.

// reasonStopped is a failed note's reason when the voice stopped before
// the write's undo time ended.
const reasonStopped = "stopped"

// Synthesize speaks text: PCM16 mono at rate.
type Synthesize func(ctx context.Context, text string) (pcm []byte, rate int, err error)

// Outcomes is the program's outcome lines as audio.
type Outcomes struct {
	clips map[string][]byte
}

// MakeOutcomes makes every outcome line with synth.
func MakeOutcomes(_ context.Context, _ Synthesize) *Outcomes { return &Outcomes{} }

// Off is why writes are off, or "".
func (o *Outcomes) Off() string { return "" }
