package dispatch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/sjawhar/ghost-wispr/internal/tempdirtest"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M)                   { os.Exit(tempdirtest.InMemory(m).Run()) }
func TestSol356DispatchTempDirs(t *testing.T) { tempdirtest.CheckTempDirs(t) }
func TestSol356RawHTTP1Refusal(t *testing.T) {
	for _, kept := range []bool{false, true} {
		for _, refused := range []bool{false, true} {
			t.Run(fmt.Sprintf("kept=%v/refused=%v", kept, refused), func(t *testing.T) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				var mu sync.Mutex
				var raw, body []byte
				var creates int
				var conns []net.Conn
				var wg sync.WaitGroup
				acceptDone := make(chan struct{})
				go func() {
					defer close(acceptDone)
					for {
						c, e := ln.Accept()
						if e != nil {
							return
						}
						mu.Lock()
						conns = append(conns, c)
						mu.Unlock()
						wg.Add(1)
						go func() {
							defer wg.Done()
							defer c.Close()
							_ = c.SetDeadline(time.Now().Add(10 * time.Second))
							br := bufio.NewReader(io.TeeReader(c, solRawWriter{func(b []byte) { mu.Lock(); raw = append(raw, b...); mu.Unlock() }}))
							for {
								req, e := http.ReadRequest(br)
								if e != nil {
									return
								}
								b, _ := io.ReadAll(req.Body)
								_ = req.Body.Close()
								mu.Lock()
								body = append(body, b...)
								if strings.Contains(string(b), "ORIOLE") {
									creates++
								}
								mu.Unlock()
								reply := `{"id":"one","key":"GARDEN-1","assignee":null,"route":null}`
								_, _ = fmt.Fprintf(c, "HTTP/1.1 201 Created\r\nContent-Length: %d\r\nContent-Type: application/json\r\n\r\n%s", len(reply), reply)
							}
						}()
					}
				}()
				tr := &http.Transport{}
				client, e := NewClient("http://"+ln.Addr().String(), "synthetic", &http.Client{Transport: tr})
				if e != nil {
					t.Fatal(e)
				}
				client.SetActorSource(func() string { return "synthetic" })
				if kept {
					if _, e = client.CreateIssue(t.Context(), NewIssue{Project: "GARDEN", Title: "warm"}); e != nil {
						t.Fatal(e)
					}
				}
				mu.Lock()
				raw = nil
				body = nil
				creates = 0
				mu.Unlock()
				asks := 0
				no := errors.New("refused by independent probe")
				_, e = client.CreateIssue(context.Background(), NewIssue{Project: "GARDEN", Title: "ORIOLE", Body: "ORIOLE body", Ready: func() error {
					asks++
					if refused && asks == 2 {
						return no
					}
					return nil
				}})
				tr.CloseIdleConnections()
				_ = ln.Close()
				<-acceptDone
				mu.Lock()
				closeThese := append([]net.Conn(nil), conns...)
				mu.Unlock()
				for _, c := range closeThese {
					_ = c.Close()
				}
				wg.Wait()
				mu.Lock()
				defer mu.Unlock()
				t.Logf("kept=%v refused=%v readyAsks=%d rawBytes=%d bodyBytes=%d creates=%d err=%v", kept, refused, asks, len(raw), len(body), creates, e)
				if refused {
					if !errors.Is(e, no) || len(body) != 0 || creates != 0 || strings.Contains(string(raw), "ORIOLE") {
						t.Errorf("refusal flushed body or did not return refusal: %q", raw)
					}
				} else if e != nil || creates != 1 || len(body) == 0 {
					t.Fatal("no-refusal control did not send body")
				}
			})
		}
	}
}

type solRawWriter struct{ f func([]byte) }

func (w solRawWriter) Write(p []byte) (int, error) { w.f(p); return len(p), nil }
