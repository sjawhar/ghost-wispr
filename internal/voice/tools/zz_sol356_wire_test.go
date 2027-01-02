package tools

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type sol356WriteGate struct {
	net.Conn
	gate *sol356Gate
}
type sol356Gate struct {
	armed            atomic.Bool
	once             sync.Once
	entered, release chan struct{}
}

func (g *sol356Gate) wait() {
	if g.armed.Load() {
		g.once.Do(func() { close(g.entered); <-g.release })
	}
}
func (c *sol356WriteGate) Write(b []byte) (int, error) { c.gate.wait(); return c.Conn.Write(b) }
func TestSol356RealHTTPWaitDeletes(t *testing.T) {
	for _, where := range []string{"actor", "dial", "tls", "pool", "first TCP write", "kept TCP write"} {
		for _, del := range []bool{false, true} {
			t.Run(where+map[bool]string{false: "/no delete", true: "/delete"}[del], func(t *testing.T) {
				var bodyBytes, creates, requests atomic.Int32
				var headersMu sync.Mutex
				var headers []string
				holdPool, poolEntered := make(chan struct{}), make(chan struct{})
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/hold" {
						close(poolEntered)
						<-holdPool
						_, _ = io.WriteString(w, "held")
						return
					}
					if r.URL.Path == "/warm" {
						_, _ = io.WriteString(w, "warm")
						return
					}
					requests.Add(1)
					headersMu.Lock()
					headers = append(headers, r.Method+" "+r.URL.String()+" "+r.Header.Get("Content-Type"))
					headersMu.Unlock()
					raw, _ := io.ReadAll(r.Body)
					bodyBytes.Add(int32(len(raw)))
					var n map[string]any
					if json.Unmarshal(raw, &n) == nil && n["title"] == "The ORIOLE hatch" {
						creates.Add(1)
					}
					_, _ = io.WriteString(w, `{"id":"one","key":"GARDEN-1","assignee":null,"route":null}`)
				})
				srv := httptest.NewUnstartedServer(handler)
				entered, release := make(chan struct{}), make(chan struct{})
				var once sync.Once
				armed := atomic.Bool{}
				wait := func() {
					if armed.Load() {
						once.Do(func() { close(entered); <-release })
					}
				}
				if where == "tls" {
					srv.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { wait(); return nil, nil }}
					srv.StartTLS()
				} else {
					srv.Start()
				}
				defer srv.Close()
				gate := &sol356Gate{entered: entered, release: release}
				tr := &http.Transport{MaxConnsPerHost: 1}
				defer tr.CloseIdleConnections()
				if where == "tls" {
					tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				}
				tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
					if where == "dial" {
						wait()
					}
					c, e := (&net.Dialer{}).DialContext(ctx, network, address)
					if e == nil && (where == "first TCP write" || where == "kept TCP write") {
						return &sol356WriteGate{c, gate}, nil
					}
					return c, e
				}
				httpClient := &http.Client{Transport: tr, Timeout: 10 * time.Second}
				client, err := dispatch.NewClient(srv.URL, "synthetic", httpClient)
				if err != nil {
					t.Fatal(err)
				}
				client.SetActorSource(func() string {
					if where == "actor" {
						wait()
					}
					return "synthetic"
				})
				m := newMeeting()
				m.room("Wispr, file the ORIOLE hatch in garden.")
				set := New(&Config{Writer: client, Store: &runnerStore{}, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectNamed, nil }, RequestStands: standsToAll})
				poolDone := make(chan struct{})
				if where == "pool" {
					go func() {
						resp, e := httpClient.Get(srv.URL + "/hold")
						if e == nil {
							_, _ = io.Copy(io.Discard, resp.Body)
							_ = resp.Body.Close()
						}
						close(poolDone)
					}()
					select {
					case <-poolEntered:
					case <-time.After(10 * time.Second):
						t.Fatal("UNKNOWN: pool warmup did not reach server")
					}
				}
				if where == "kept TCP write" {
					resp, e := httpClient.Get(srv.URL + "/warm")
					if e != nil {
						t.Fatal(e)
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
				armed.Store(true)
				gate.armed.Store(true)
				var reused atomic.Bool
				gotConn, gotStart := make(chan struct{}, 4), make(chan struct{}, 4)
				trace := &httptrace.ClientTrace{GetConn: func(string) {
					select {
					case gotStart <- struct{}{}:
					default:
					}
				}, GotConn: func(i httptrace.GotConnInfo) {
					reused.Store(i.Reused)
					select {
					case gotConn <- struct{}{}:
					default:
					}
				}}
				ctx := httptrace.WithClientTrace(t.Context(), trace)
				c := m.call("call-1", "GARDEN", "The ORIOLE hatch")
				done := make(chan Result, 1)
				go func() { done <- set.Run(ctx, c) }()
				waiting := entered
				if where == "pool" {
					waiting = gotStart
				}
				select {
				case <-waiting:
				case <-time.After(10 * time.Second):
					t.Fatal("UNKNOWN: intended wait not reached")
				}
				if where == "pool" {
					select {
					case <-gotConn:
						t.Fatal("control: pool already yielded a connection")
					default:
					}
				}
				if creates.Load() != 0 || bodyBytes.Load() != 0 {
					t.Fatal("control: request body arrived before release")
				}
				deleteCompletedBeforeRelease := false
				var deleteDone chan struct{}
				if del {
					deleteDone = make(chan struct{})
					go func() { m.erase(); m.room("Wispr, file it in garden."); close(deleteDone) }()
					select {
					case <-deleteDone:
						deleteCompletedBeforeRelease = true
					case <-time.After(50 * time.Millisecond):
					}
				}
				if where == "pool" {
					close(holdPool)
					<-poolDone
				} else {
					close(release)
				}
				var r Result
				select {
				case r = <-done:
				case <-time.After(15 * time.Second):
					t.Fatal("UNKNOWN: filing did not finish")
				}
				if deleteDone != nil {
					<-deleteDone
				}
				tr.CloseIdleConnections()
				srv.Close()
				if where == "kept TCP write" && !reused.Load() {
					t.Error("control: connection was not reused")
				}
				headersMu.Lock()
				headerText := strings.Join(headers, "\n")
				headersMu.Unlock()
				t.Logf("wait=%s deleted=%v deleteCompletedBeforeRelease=%v bodyBytes=%d creates=%d requests=%d result=%s reused=%v", where, del, deleteCompletedBeforeRelease, bodyBytes.Load(), creates.Load(), requests.Load(), r.Status, reused.Load())
				if strings.Contains(headerText, "ORIOLE") {
					t.Error("room words in headers")
				}
				if del && deleteCompletedBeforeRelease {
					if bodyBytes.Load() != 0 || creates.Load() != 0 || r.Status != StatusRefused {
						t.Errorf("delete crossed wait: %+v; body=%d creates=%d", r, bodyBytes.Load(), creates.Load())
					}
				} else if creates.Load() != 1 || r.Status != StatusOK || bodyBytes.Load() == 0 {
					t.Errorf("no-delete control did not file exactly once: %+v", r)
				}
			})
		}
	}
}
