package tools

import (
	"context"
	"crypto/tls"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestSol356RealTLSOutputMutexAfterReady(t *testing.T) {
	for _, del := range []bool{false, true} {
		t.Run(map[bool]string{false: "no delete", true: "delete in TLS output mutex"}[del], func(t *testing.T) {
			var bytes, creates atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				bytes.Add(int32(len(b)))
				creates.Add(1)
				_, _ = io.WriteString(w, `{"id":"one","key":"GARDEN-1","assignee":null,"route":null}`)
			}))
			defer srv.Close()
			hc := srv.Client()
			hc.Timeout = 15 * time.Second
			tr := hc.Transport.(*http.Transport)
			defer tr.CloseIdleConnections()
			c, e := dispatch.NewClient(srv.URL, "synthetic", hc)
			if e != nil {
				t.Fatal(e)
			}
			c.SetActorSource(func() string { return "synthetic" })
			m := newMeeting()
			m.room("Wispr, file the ORIOLE hatch in garden.")
			s := New(&Config{Writer: c, Store: &runnerStore{}, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectNamed, nil }, RequestStands: standsToAll})
			locked := make(chan *sync.Mutex, 1)
			trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
				tc, ok := i.Conn.(*tls.Conn)
				if !ok {
					panic("control: not TLS")
				}
				out := reflect.ValueOf(tc).Elem().FieldByName("out")
				mu := (*sync.Mutex)(unsafe.Pointer(out.UnsafeAddr()))
				mu.Lock()
				locked <- mu
			}}
			done := make(chan Result, 1)
			go func() {
				done <- s.Run(httptrace.WithClientTrace(t.Context(), trace), m.call("one", "GARDEN", "The ORIOLE hatch"))
			}()
			var mu *sync.Mutex
			select {
			case mu = <-locked:
			case <-time.After(10 * time.Second):
				t.Fatal("UNKNOWN: GotConn not reached")
			}
			blocked := false
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				b := make([]byte, 1<<20)
				n := runtime.Stack(b, true)
				for _, g := range strings.Split(string(b[:n]), "\n\n") {
					if strings.Contains(g, "crypto/tls.(*Conn).Write") && strings.Contains(g, "sync.(*Mutex).Lock") {
						blocked = true
					}
				}
				if blocked {
					break
				}
				runtime.Gosched()
			}
			if !blocked {
				mu.Unlock()
				t.Fatal("UNKNOWN: TLS output mutex was not observed blocking writer")
			}
			if bytes.Load() != 0 {
				mu.Unlock()
				t.Fatal("control: body byte arrived before lock release")
			}
			deletedBeforeRelease := false
			var deletedDone chan struct{}
			if del {
				deletedDone = make(chan struct{})
				go func() { m.erase(); m.room("Wispr, file it in garden."); close(deletedDone) }()
				select {
				case <-deletedDone:
					deletedBeforeRelease = true
				case <-time.After(50 * time.Millisecond):
				}
			}
			mu.Unlock()
			r := <-done
			if deletedDone != nil {
				<-deletedDone
			}
			tr.CloseIdleConnections()
			srv.Close()
			t.Logf("TLS output mutex deleted=%v deleteCompletedBeforeFirstByte=%v bodyBytes=%d creates=%d result=%s", del, deletedBeforeRelease, bytes.Load(), creates.Load(), r.Status)
			if del && deletedBeforeRelease {
				if bytes.Load() != 0 || creates.Load() != 0 || r.Status != StatusRefused {
					t.Errorf("delete in real post-ready TLS mutex still sent issue")
				}
			} else if creates.Load() != 1 || r.Status != StatusOK {
				t.Fatal("no-delete control did not file")
			}
		})
	}
}
