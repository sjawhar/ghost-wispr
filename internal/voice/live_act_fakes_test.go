package voice_test

import (
	"context"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// liveActWriter is the function set's Dispatch in the live-rig tests: each
// write lands on writes.
type liveActWriter struct{ writes chan struct{} }

func (w *liveActWriter) CreateIssue(context.Context, dispatch.NewIssue) (dispatch.Created, error) {
	w.writes <- struct{}{}
	return dispatch.Created{Key: "LINUX-1622"}, nil
}
func (w *liveActWriter) Comment(context.Context, string, string) (dispatch.Created, error) {
	w.writes <- struct{}{}
	return dispatch.Created{Key: "LINUX-1622"}, nil
}
func (w *liveActWriter) OpenAsk(context.Context, string, dispatch.NewAsk) (dispatch.Created, error) {
	w.writes <- struct{}{}
	return dispatch.Created{Key: "LINUX-1622"}, nil
}
func (*liveActWriter) DeleteComment(context.Context, string) error      { return nil }
func (*liveActWriter) RetractAsk(context.Context, string) error         { return nil }
func (*liveActWriter) CloseIssue(context.Context, string, string) error { return nil }
