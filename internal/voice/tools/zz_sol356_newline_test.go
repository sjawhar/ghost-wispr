package tools

import (
	"context"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSol356RoomNoDuringActorWaitIsRejudged(t *testing.T) {
	for _, no := range []bool{false, true} {
		var writes atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writes.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, `{"id":"one","key":"GARDEN-1","assignee":null,"route":null}`)
		}))
		enter, release := make(chan struct{}), make(chan struct{})
		var once atomic.Bool
		tr := &http.Transport{}
		client, e := dispatch.NewClient(srv.URL, "synthetic", &http.Client{Transport: tr})
		if e != nil {
			t.Fatal(e)
		}
		client.SetActorSource(func() string {
			if once.CompareAndSwap(false, true) {
				close(enter)
				<-release
			}
			return "synthetic"
		})
		m := newMeeting()
		m.room("Wispr, file the ORIOLE hatch in garden.")
		s := New(&Config{Writer: client, Store: &runnerStore{}, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			for _, l := range q.Conversation {
				if strings.Contains(l.Words, "No, not") {
					return ProjectRefused, nil
				}
			}
			return ProjectNamed, nil
		}, RequestStands: standsToAll})
		done := make(chan Result, 1)
		go func() { done <- s.Run(t.Context(), m.call("one", "GARDEN", "The ORIOLE hatch")) }()
		<-enter
		if no {
			m.room("No, not in garden.")
		}
		close(release)
		r := <-done
		tr.CloseIdleConnections()
		srv.Close()
		t.Logf("new room no=%v writes=%d result=%s", no, writes.Load(), r.Status)
		if no && (writes.Load() != 0 || r.Status != StatusRefused) {
			t.Error("new room line before final check was not counted")
		}
		if !no && (writes.Load() != 1 || r.Status != StatusOK) {
			t.Fatal("no-delete control failed")
		}
	}
}
