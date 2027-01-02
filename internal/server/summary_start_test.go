package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/stopping"
)

// TestTheSummaryRoutesAnswerTheStartsError fails if POST
// /api/sessions/{id}/resummarize or /retry-summary answers before its hook
// has started the summary, or answers a start that failed with anything but
// its error: 503 for summaries off and for a stopping app, 404 for a session
// that is merged or gone (sql.ErrNoRows), 500 for any other error, each with
// the start's error text and no summary work run (decision D5). A summary
// that started answers 202 and 200 and runs its work after the answer,
// through GoStoreWork, which is each route's control.
func TestTheSummaryRoutesAnswerTheStartsError(t *testing.T) {
	t.Parallel()
	for _, route := range []struct {
		action, body string
		started      int
	}{
		{"resummarize", `{"preset":"brief"}`, http.StatusAccepted},
		{"retry-summary", "", http.StatusOK},
	} {
		for _, c := range []struct {
			name   string
			err    error
			status int
		}{
			{"summaries off", ErrSummariesOff, http.StatusServiceUnavailable},
			{"stopping", fmt.Errorf("start the summary: %w", stopping.ErrStopped), http.StatusServiceUnavailable},
			{"merged or gone", fmt.Errorf("start summary of session s: %w", sql.ErrNoRows), http.StatusNotFound},
			{"store error", errors.New("planted: the summary start failed"), http.StatusInternalServerError},
			{"control: started", nil, route.started},
		} {
			t.Run(route.action+"/"+c.name, func(t *testing.T) {
				var ran, handed atomic.Int32
				var gotPreset string
				controls := &ControlHooks{
					Resummarize: func(_ context.Context, _, preset string) (func(context.Context), error) {
						gotPreset = preset
						if c.err != nil {
							return nil, c.err
						}
						return func(context.Context) { ran.Add(1) }, nil
					},
					GoStoreWork: func(work func(context.Context)) {
						handed.Add(1)
						work(context.Background())
					},
				}
				mux := http.NewServeMux()
				registerAPIRoutes(mux, &apiStoreStub{}, controls, nil, nil, nil)
				req := httptest.NewRequest(http.MethodPost, "/api/sessions/20261120080131/"+route.action, strings.NewReader(route.body))
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, req)
				if rr.Code != c.status {
					t.Fatalf("answered %d %s; want %d", rr.Code, rr.Body.String(), c.status)
				}
				if route.action == "resummarize" && gotPreset != "brief" || route.action == "retry-summary" && gotPreset != "" {
					t.Errorf("the hook was given preset %q", gotPreset)
				}
				if c.err == nil {
					if handed.Load() != 1 || ran.Load() != 1 {
						t.Fatalf("control: the started summary's work was handed to GoStoreWork %d times and ran %d times; want once each", handed.Load(), ran.Load())
					}
					return
				}
				if handed.Load() != 0 || ran.Load() != 0 {
					t.Errorf("a failed start handed work to GoStoreWork %d times and ran it %d times; want none", handed.Load(), ran.Load())
				}
				var answer struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal(rr.Body.Bytes(), &answer); err != nil || answer.Error != c.err.Error() {
					t.Errorf("the answer %q holds error %q (%v); want the start's error %q", rr.Body.String(), answer.Error, err, c.err.Error())
				}
			})
		}
	}
}
