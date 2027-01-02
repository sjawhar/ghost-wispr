package voice_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
)

// TestADuplicateCallLeavesTheOriginalsResultOnTheWire fails if Deepgram,
// repeating the ID of a call still running, gets anything but the original's
// result for that ID: a refusal of the duplicate under the same ID takes the
// one response Deepgram keeps for it, and the original's real result, a
// write's link among them, is then refused as already answered (a reviewer's fix
// check of #316, finding 3).
func TestADuplicateCallLeavesTheOriginalsResultOnTheWire(t *testing.T) {
	voice.RunParallel(t)
	r := newDGRig(t, nil)
	c := r.wake("what is happening with INFRA-1027?")
	c.call("fc_1")
	r.tools.waitRun(t)
	c.call("fc_1")
	waitUntil(t, "the loop to take the duplicate", func() bool { return c.obs.count(voice.Call) >= 2 })
	r.tools.answer("fc_1")
	var first dgagenttest.Response
	waitUntil(t, "a response to fc_1 at Deepgram", func() bool {
		frames := c.got(dgagenttest.FunctionCallResponse)
		if len(frames) == 0 {
			return false
		}
		_ = json.Unmarshal(frames[0].Raw, &first)
		return true
	})
	if first.ID != "fc_1" || !strings.Contains(first.Content, "in review") {
		t.Fatalf("Deepgram's first response to fc_1 is %+v, want the original's result", first)
	}
}
