package tools

import (
	"context"
	"fmt"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/tempdirtest"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
)

type solBoundaryWriter struct {
	actWriter
	readCount *int
	atWrite   int
}

func (w *solBoundaryWriter) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	w.atWrite = *w.readCount
	return w.actWriter.CreateIssue(ctx, n)
}
func TestSol356DeleteAfterLastRead(t *testing.T) {
	run := func(eraseAt int) (int, int) {
		m := newMeeting()
		reads := 0
		w := &solBoundaryWriter{readCount: &reads}
		s := New(&Config{Writer: w, Store: &runnerStore{}, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectNamed, nil }, RequestStands: standsToAll})
		m.room("Wispr, file an issue in garden: the ORIOLE hatch.")
		c := m.call(fmt.Sprint("call-", eraseAt), "GARDEN", "The ORIOLE hatch")
		c.Talk = func(from int) Talk {
			v := m.talk(from)
			reads++
			if reads == eraseAt {
				m.erase()
			}
			return v
		}
		r := s.Run(context.Background(), c)
		for _, n := range w.issues {
			if !strings.Contains(n.Title, "ORIOLE") {
				t.Fatal("marker missing")
			}
		}
		t.Logf("eraseAt=%d reads=%d writes=%d result=%s", eraseAt, reads, len(w.issues), r.Status)
		return w.atWrite, len(w.issues)
	}
	reads, writes := run(0)
	if writes != 1 || reads == 0 {
		t.Fatal("positive control never files or reads")
	}
	if _, n := run(1); n != 0 {
		t.Fatal("early-delete control did not stop write")
	}
	if _, n := run(reads); n != 0 {
		t.Fatal("last pre-write read delete still files")
	}
}
func TestSol356NextCallAfterUndoDeleteFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := newUndoRig(sameThing)
		ctx := context.Background()
		g.m.room("Wispr, file an issue in garden: the hinge.")
		first := g.set.Run(ctx, g.m.call("first", "GARDEN", "The hinge"))
		act := actRe.FindStringSubmatch(first.Output)
		if first.Status != StatusOK || act == nil {
			t.Fatalf("positive control %s", first.Output)
		}
		g.m.room("Undo that and file a new garden hinge issue.")
		h := holdChecks(g, yesToAll, sameThing)
		done := make(chan Result, 1)
		go func() { done <- g.set.Run(ctx, g.m.call("waiting", "GARDEN", "The new hinge")) }()
		synctest.Wait()
		if u := g.set.Run(ctx, undoCall("undo", act[1])); u.Status != StatusOK {
			t.Fatalf("undo %s", u.Output)
		}
		g.m.erase()
		g.m.room("Wispr, file the hinge in garden.")
		h.open()
		r := <-done
		if r.Status == StatusOK || len(g.writer.titles()) != 1 {
			t.Fatalf("stale call %+v titles %v", r, g.writer.titles())
		}
		r = g.set.Run(ctx, g.m.call("next", "GARDEN", "The new hinge"))
		t.Logf("next status=%s titles=%v result=%s", r.Status, g.writer.titles(), r.Output)
		if r.Status != StatusOK || len(g.writer.titles()) != 2 {
			t.Fatal("next call did not file")
		}
	})
}

func TestSol356PanicLeavesNoPhantomCalls(t *testing.T) {
	for _, panics := range []bool{false, true} {
		for _, v := range []ProjectVerdict{ProjectNamed, ProjectUnsure} {
			t.Run(fmt.Sprintf("panic=%v/verdict=%v", panics, v), func(t *testing.T) {
				m := newMeeting()
				store := &panickyStore{panicked: !panics}
				w := &actWriter{}
				s := New(&Config{Writer: w, Store: store, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return v, nil }, RequestStands: standsToAll})
				m.room("Wispr, file the hatch in garden.")
				func() {
					defer func() {
						if p := recover(); (p != nil) != panics {
							t.Fatalf("panic control %v", p)
						}
					}()
					s.Run(context.Background(), m.call("panics", "GARDEN", "The hatch"))
				}()
				m.room("And the new latch.")
				r := s.Run(context.Background(), m.call("later", "GARDEN", "A new latch"))
				s.mu.Lock()
				calls := s.reviews["meeting-1"].calls
				s.mu.Unlock()
				if v == ProjectUnsure {
					key, ok := s.Unanswered("meeting-1", m.exchange, m.talk(0))
					t.Logf("panic=%v later=%s phantomCalls=%d unanswered=%s ok=%v", panics, r.Status, calls, key, ok)
					if calls != 0 || key != "GARDEN" || !ok || r.Status == StatusError {
						t.Fatal("later unanswered question lost")
					}
					return
				}
				n, ok := s.Notice("meeting-1", m.exchange, m.talk(0), false)
				t.Logf("panic=%v later=%s phantomCalls=%d notice=%+v ok=%v", panics, r.Status, calls, n, ok)
				if r.Status != StatusOK || calls != 0 || !ok {
					t.Fatal("later filing notice lost")
				}
			})
		}
	}
}
func TestSol356DeleteBeforeFirstRead(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprint(deleted), func(t *testing.T) {
			m := newMeeting()
			w := &actWriter{}
			s := New(&Config{Writer: w, Store: &runnerStore{}, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectNamed, nil }, RequestStands: standsToAll})
			m.room("Wispr, file the ORIOLE hatch in garden.")
			c := m.call("first", "GARDEN", "The ORIOLE hatch")
			if deleted {
				m.erase()
				m.room("Wispr, file it in garden.")
			}
			r := s.Run(context.Background(), c)
			t.Logf("deleted=%v writes=%d result=%s", deleted, len(w.issues), r.Status)
			if (len(w.issues) == 1) == deleted {
				t.Fatal("first-read deletion not enforced")
			}
		})
	}
}

// A real Dispatch client waits in its actor source, which the production agent
// supplies through ID(). No network is used: the transport counts requests.
type solHTTP struct{ writes int }

func (h *solHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	h.writes++
	return &http.Response{StatusCode: 201, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"id","key":"GARDEN-1","assignee":null,"route":null}`))}, nil
}
func TestSol356DeleteDuringActorWait(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprint(deleted), func(t *testing.T) {
			m := newMeeting()
			h := &solHTTP{}
			entered, release := make(chan struct{}), make(chan struct{})
			client, err := dispatch.NewClient("http://dispatch.example.test", "synthetic", &http.Client{Transport: h})
			if err != nil {
				t.Fatal(err)
			}
			client.SetActorSource(func() string { close(entered); <-release; return "synthetic-session" })
			s := New(&Config{Writer: client, Store: &runnerStore{}, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return ProjectNamed, nil }, RequestStands: standsToAll})
			m.room("Wispr, file the ORIOLE hatch in garden.")
			c := m.call("first", "GARDEN", "The ORIOLE hatch")
			done := make(chan Result, 1)
			go func() { done <- s.Run(context.Background(), c) }()
			<-entered
			if deleted {
				m.erase()
				m.room("Wispr, file it in garden.")
			}
			close(release)
			r := <-done
			t.Logf("actor-wait deleted=%v requests=%d result=%s", deleted, h.writes, r.Status)
			if (!deleted && h.writes != 1) || (deleted && h.writes != 0) {
				t.Errorf("delete during actor wait reached transport: %d requests", h.writes)
			}
		})
	}
}

func TestMain(m *testing.M)           { os.Exit(tempdirtest.InMemory(m).Run()) }
func TestSol356TempDirs(t *testing.T) { tempdirtest.CheckTempDirs(t) }
