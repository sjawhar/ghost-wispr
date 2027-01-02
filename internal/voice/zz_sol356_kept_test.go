package voice

import (
	"context"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"testing"
)

func TestSol356KeptDeleteThenNewTitledExchange(t *testing.T) {
	writer := filingWriter{filed: make(chan dispatch.NewIssue, 4)}
	r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
		cfg.Tools = tools.New(&tools.Config{Writer: writer, Store: filingStore{}, NamesProject: func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			return tools.ProjectNamed, nil
		}, RequestStands: standsToAll})
	})
	c := r.wake("file an issue in garden: the ORIOLE hatch.")
	r.l.SegmentsDeleted("sess-1")
	r.hear("Wispr, file it in garden.", true)
	if !c.send(fileIssueIn(r, "old-call", "GARDEN", "The ORIOLE hatch")) {
		t.Fatal("call not taken")
	}
	eventually(t, "refusal", func() bool { return len(c.answersNow()) == 1 })
	a := c.answersNow()[0].result
	t.Logf("same kept conversation result=%s writes=%d", a.Status, len(writer.filed))
	if a.Status != tools.StatusRefused || len(writer.filed) != 0 {
		t.Error("kept conversation filed old title after delete")
	}
	r.endExchange()
	eventually(t, "old conversation closed", c.isClosed)
	c = r.wake("file an issue in garden: the latch hums.")
	if !c.send(fileIssueIn(r, "new-call", "GARDEN", "The latch hums")) {
		t.Fatal("new call not taken")
	}
	eventually(t, "new filing", func() bool { return len(c.answersNow()) == 1 })
	a = c.answersNow()[0].result
	t.Logf("new titled exchange result=%s writes=%d", a.Status, len(writer.filed))
	if a.Status != tools.StatusOK || len(writer.filed) != 1 {
		t.Error("new titled exchange did not file once")
	}
}
