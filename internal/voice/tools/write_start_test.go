package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// roundTrip is an http.RoundTripper that runs first before each request.
type roundTrip struct {
	first func(*http.Request)
	next  http.RoundTripper
}

func (r roundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	r.first(request)
	return r.next.RoundTrip(request)
}

// What the room says, and a delete, while the real client waits for its actor or
// its connection count before the issue is sent: a no and a delete stop it, other
// words are judged and then it is sent, once. The control: in a quiet room it is
// sent with no further check.
func TestWhatComesWhileTheWriteWaitsCountsBeforeItIsSent(t *testing.T) {
	const title, request = "The KESTREL gate", "Wispr, file an issue in garden: the KESTREL gate."
	for _, wait := range []string{"its actor", "a new connection", "a kept connection"} {
		for _, tc := range []struct {
			name         string
			comes        func(*meeting)
			files, again bool // the issue is filed; the model is asked again
		}{
			{"control: nothing", func(*meeting) {}, true, false},
			{"other words", func(m *meeting) { m.room("It is loud.") }, true, true},
			{"a no", func(m *meeting) { m.room("No, not in garden.") }, false, true},
			{"a delete", func(m *meeting) { m.erase(); m.room("Wispr, file it in garden.") }, false, false},
			{"a delete, and the same words again", func(m *meeting) { m.erase(); m.room(request) }, false, false},
		} {
			t.Run(wait+", "+tc.name, func(t *testing.T) {
				var mu sync.Mutex
				var filed []string // the titles that reached Dispatch
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var issue struct{ Title string }
					_ = json.NewDecoder(r.Body).Decode(&issue)
					mu.Lock()
					filed = append(filed, issue.Title)
					mu.Unlock()
					_, _ = w.Write([]byte(`{"id":"one","key":"GARDEN-1","assignee":null,"route":null}`))
				}))
				defer server.Close()
				m, calls, came := newMeeting(), 0, false
				comes := func(here bool) { // once, in the wait that the case names
					if here && !came {
						came = true
						mu.Lock()
						calls = 0
						mu.Unlock()
						tc.comes(m)
					}
				}
				waits := false // the call's write, not the one that opens the connection
				client, err := dispatch.NewClient(server.URL, "synthetic", &http.Client{Transport: roundTrip{func(*http.Request) { comes(waits && wait != "its actor") }, &http.Transport{}}})
				if err != nil {
					t.Fatal(err)
				}
				client.SetActorSource(func() string { comes(waits && wait == "its actor"); return "synthetic" })
				ctx, kept := t.Context(), false
				if wait == "a kept connection" {
					if _, err := client.CreateIssue(ctx, dispatch.NewIssue{Project: "DOCS", Title: "first"}); err != nil {
						t.Fatalf("control: the issue that opens the connection: %v", err)
					}
				}
				waits = true
				count := func() {
					mu.Lock()
					defer mu.Unlock()
					calls++
				}
				set := New(&Config{Writer: client, Store: &runnerStore{},
					NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
						count()
						if strings.HasPrefix(q.Conversation[len(q.Conversation)-1].Words, "No,") {
							return ProjectRefused, nil
						}
						return ProjectNamed, nil
					},
					RequestStands: func(context.Context, *ProjectQuestion) (StandsVerdict, error) { count(); return Stands, nil }})
				m.room(request)
				traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { kept = info.Reused }})
				r := set.Run(traced, m.call("call-1", "GARDEN", title))
				if !came || tc.name == "control: nothing" && kept != (wait == "a kept connection") {
					t.Fatalf("control: the write waited for %s %v, on a kept connection %v", wait, came, kept)
				}
				sent := 0
				for _, title := range filed {
					if title != "first" {
						sent++
					}
				}
				want := 0
				if tc.files {
					want = 1
				}
				if sent != want || (r.Status == StatusOK) != tc.files || (calls > 0) != tc.again {
					t.Errorf("%d issues sent, want %d; %d requests to a model after it, want some %v: %+v", sent, want, calls, tc.again, r)
				}
				if strings.HasPrefix(tc.name, "a delete") && !strings.Contains(r.Output, "were deleted while the issue was checked") {
					t.Errorf("the voice is not told of the delete: %+v", r)
				}
			})
		}
	}
}

// A no, or a delete, that takes the loop's lock before any of a call's looks at
// the meeting, the last one before its write among them, stops the write. The
// control: with neither the issue is filed, and the looks before it are counted.
func TestWhatComesBeforeTheLastLookAtTheMeetingStopsTheWrite(t *testing.T) {
	const title = "The KESTREL gate"
	refuses := func(q *ProjectQuestion) ProjectVerdict {
		if strings.HasPrefix(q.Conversation[len(q.Conversation)-1].Words, "No,") {
			return ProjectRefused
		}
		return ProjectNamed
	}
	play := func(before int, comes func(*meeting)) (r Result, filed, looks int) {
		g := newFiledRig(refuses, standsToAll)
		g.m.room("Wispr, file an issue in garden: the KESTREL gate.")
		c := g.m.call("call-1", "GARDEN", title)
		var mu sync.Mutex // a call's readings are made side by side
		n := 0
		look := func() {
			mu.Lock()
			defer mu.Unlock()
			if n++; n == before {
				comes(g.m)
			}
		}
		talk, deleted := c.Talk, c.Deleted
		c.Talk = func(from int) Talk { look(); return talk(from) }
		c.Deleted = func() bool { look(); return deleted() }
		g.writer.hooks[title] = func(context.Context) error {
			mu.Lock()
			defer mu.Unlock()
			looks = n
			return nil
		}
		r = g.set.Run(context.Background(), c)
		return r, len(g.writer.titles()), looks
	}
	r, filed, looks := play(0, nil)
	if r.Status != StatusOK || filed != 1 || looks < 3 {
		t.Fatalf("control: %+v, %d filed after %d looks", r, filed, looks)
	}
	for name, comes := range map[string]func(*meeting){
		"a no":     func(m *meeting) { m.room("No, not in garden.") },
		"a delete": func(m *meeting) { m.erase(); m.room("Wispr, file it in garden.") },
	} {
		for before := 1; before <= looks; before++ {
			if r, filed, _ := play(before, comes); r.Status == StatusOK || filed != 0 {
				t.Errorf("%s before look %d of %d: %+v, %d filed", name, before, looks, r, filed)
			}
		}
	}
}
