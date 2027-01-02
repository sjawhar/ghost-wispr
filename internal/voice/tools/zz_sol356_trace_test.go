package tools

import (
	"context"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
)

func TestSol356DeleteAfterReadyBeforeHTTPWrite(t *testing.T) {
	for _, del := range []bool{false, true} {
		var bytes, creates atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			bytes.Add(int32(len(b)))
			creates.Add(1)
			_, _ = io.WriteString(w, `{"id":"one","key":"GARDEN-1","assignee":null,"route":null}`)
		}))
		tr := &http.Transport{}
		client, e := dispatch.NewClient(srv.URL, "synthetic", &http.Client{Transport: tr})
		if e != nil {
			t.Fatal(e)
		}
		client.SetActorSource(func() string { return "synthetic" })
		m := newMeeting()
		m.room("Wispr, file the ORIOLE hatch in garden.")
		s := New(&Config{Writer: client, Store: &runnerStore{}, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectNamed, nil }, RequestStands: standsToAll})
		enter, release := make(chan struct{}), make(chan struct{})
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { close(enter); <-release }})
		done := make(chan Result, 1)
		go func() { done <- s.Run(ctx, m.call("one", "GARDEN", "The ORIOLE hatch")) }()
		<-enter
		if bytes.Load() != 0 {
			t.Fatal("control: body arrived before trace release")
		}
		if del {
			m.erase()
		}
		close(release)
		r := <-done
		tr.CloseIdleConnections()
		srv.Close()
		t.Logf("post-ready trace deleted=%v bytes=%d creates=%d result=%s", del, bytes.Load(), creates.Load(), r.Status)
		if del && (bytes.Load() != 0 || creates.Load() != 0 || r.Status != StatusRefused) {
			t.Error("delete after ready before write still sent issue")
		}
		if !del && (r.Status != StatusOK || creates.Load() != 1) {
			t.Fatal("no-delete control failed")
		}
	}
}
