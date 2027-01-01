package phone

import (
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/audio/audiotest"
)

// TestMain refuses real audio devices: this package's tests link
// internal/audio through the call's Output, and may not open a microphone or
// a speaker (audiotest).
func TestMain(m *testing.M) { audiotest.Main(m) }
