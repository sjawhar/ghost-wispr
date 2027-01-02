package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestRetryRefinementAnswersItsStart fails if a press of Retry refinement
// is answered before its start ran, or with a status that does not tell
// the start's outcome (decision D2): the start runs in the handler, so a
// press while another attempt's refinement runs is answered 409 with the
// text the page shows, and starts no work; a stop that has run answers
// 503, a session that is gone 404, any other error 500. A start that
// succeeds answers 202, and its work runs once through GoStoreWork.
func TestRetryRefinementAnswersItsStart(t *testing.T) {
	t.Parallel()
	const id = "20261231093000"
	for _, test := range []struct {
		name   string
		err    error
		status int
		text   string
	}{
		{name: "another attempt's refinement runs", err: fmt.Errorf("start the refinement of session %s: %w", id, storage.ErrRefinementRunning), status: http.StatusConflict,
			text: "Session " + id + "'s refinement is running. Retry refinement is offered again when it ends."},
		{name: "the stop ran", err: fmt.Errorf("refine session %s: %w", id, stopping.ErrStopped), status: http.StatusServiceUnavailable},
		{name: "the session is gone", err: fmt.Errorf("start the refinement of session %s: %w", id, sql.ErrNoRows), status: http.StatusNotFound},
		{name: "the start failed", err: errors.New("synthetic failure of the start"), status: http.StatusInternalServerError, text: "synthetic failure of the start"},
		{name: "control: the start succeeds", status: http.StatusAccepted},
	} {
		t.Run(test.name, func(t *testing.T) {
			var started, handed, ran int
			store := &apiStoreStub{
				sessionsByDate: map[string][]storage.Session{},
				sessions:       map[string]storage.Session{id: {ID: id, Status: storage.SessionEnded, RefinementStatus: storage.RefinementFailed}},
				segments:       map[string][]transcribe.Segment{},
			}
			handler, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{
				StartRetryRefinement: func(_ context.Context, sessionID string) (func(context.Context), error) {
					started++
					if sessionID != id {
						t.Errorf("the start was given session %q; want %q", sessionID, id)
					}
					if test.err != nil {
						return nil, test.err
					}
					return func(context.Context) { ran++ }, nil
				},
				GoStoreWork: func(work func(context.Context)) {
					handed++
					work(context.Background())
				},
			}, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/sessions/"+id+"/retry-refinement", nil))
			t.Logf("answered %d %s", response.Code, response.Body.String())
			if response.Code != test.status {
				t.Errorf("answered %d; want %d", response.Code, test.status)
			}
			if started != 1 {
				t.Errorf("the handler ran the start %d times before it answered; want once", started)
			}
			if test.text != "" {
				var body map[string]string
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body["error"] != test.text {
					t.Errorf("the answer %q; want the error %q (%v)", response.Body.String(), test.text, err)
				}
			}
			wantRuns := 0
			if test.err == nil {
				wantRuns = 1
			}
			if handed != wantRuns || ran != wantRuns {
				t.Errorf("the press's work was handed to GoStoreWork %d times and ran %d times; want %d each", handed, ran, wantRuns)
			}
		})
	}
}
