package tools

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// An undo that Dispatch refuses tells the voice that the undo failed and that
// the issue is still open; one that Dispatch gives no clear answer to tells it
// that the issue can still be open, and to have the room look in Dispatch.
// Neither says that anything was created. The control: an undo that ends well
// closes the issue.
func TestAFailedUndoTellsTheVoiceThatItFailed(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"control: the undo ends well", nil, `"key":"GARDEN-1"`},
		{"Dispatch refuses it", &dispatch.Refusal{Status: http.StatusForbidden}, "The undo failed: Dispatch refused it (403). dispatch://GARDEN-1 is still open."},
		{"no clear answer", &dispatch.Refusal{Status: http.StatusGatewayTimeout}, "Dispatch gave no clear answer to the undo. dispatch://GARDEN-1 can still be open. Tell the room to look in Dispatch."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g, w := newUndoRig(sameThing)
				ctx := context.Background()
				g.m.room("Wispr, file an issue in garden: the gate squeaks.")
				first := g.file(ctx, "call-1", "The gate squeaks")
				act := actRe.FindStringSubmatch(first.Output)
				if first.Status != StatusOK || act == nil {
					t.Fatalf("control: the gate: %s; want it filed", first.Output)
				}
				w.close = func() error { return tc.err }
				g.m.room("Undo that.")
				u := g.set.Run(ctx, undoCall("undo-1", act[1]))
				if ok := tc.err == nil; (u.Status == StatusOK) != ok || !strings.Contains(u.Output, tc.want) || strings.Contains(u.Output, "created") {
					t.Fatalf("the undo: %s (%s); want %q", u.Output, u.Status, tc.want)
				}
			})
		})
	}
}
