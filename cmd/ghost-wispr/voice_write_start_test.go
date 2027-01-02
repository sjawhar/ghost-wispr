package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// filesAll is a transport that answers each request with an issue and counts them.
type filesAll struct{ requests int }

func (a *filesAll) RoundTrip(*http.Request) (*http.Response, error) {
	a.requests++
	return &http.Response{StatusCode: http.StatusCreated, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"one","key":"GARDEN-1","assignee":null,"route":null}`))}, nil
}

// heldSession is an Envoy session whose ID runs first before it answers.
type heldSession struct {
	*adapterSession
	first func()
}

func (s heldSession) ID() string {
	s.first()
	return s.adapterSession.ID()
}

// Words deleted while the unit's write waits for its actor, the ID of the Envoy
// session, which takes a lock of its own, are in no request. The control: with no
// delete the issue is sent once.
func TestADeleteWhileTheWriteWaitsForItsActorSendsNothing(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		store := voiceStore(t)
		if err := store.CreateSession("meeting", time.Now()); err != nil {
			t.Fatal(err)
		}
		transport := &filesAll{}
		client, err := dispatch.NewClient("http://dispatch.example.test", "synthetic", &http.Client{Transport: transport})
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex // the lock of the loop
		words, erased, asked := "Wispr, file the KESTREL hatch in garden.", 0, 0
		session := heldSession{&adapterSession{id: "synthetic"}, func() {
			mu.Lock()
			defer mu.Unlock()
			if asked++; deleted && asked == 1 {
				words, erased = "Wispr, file it in garden.", 1
			}
		}}
		set := voiceFunctions(client, store, nil, nil, &unitAgents{lifetime: &envoyLifetime{run: &envoyRun{session: session}}}, voiceFunctionOptions{
			namesProject: func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
				return tools.ProjectNamed, nil
			},
			requestStands: func(context.Context, *tools.ProjectQuestion) (tools.StandsVerdict, error) { return tools.Stands, nil },
		})
		r := set.Run(t.Context(), tools.Call{
			ID: "call-1", Name: "file_issue", SessionID: "meeting", Exchange: 1, At: time.Now(), Heard: words,
			Args: json.RawMessage(`{"project":"GARDEN","title":"The KESTREL hatch"}`),
			Talk: func(int) tools.Talk {
				mu.Lock()
				defer mu.Unlock()
				return tools.Talk{Erased: erased, Lines: []tools.Line{{Seq: 1, Exchange: 1, Speaker: tools.SpeakerRoom, Words: words}}}
			},
			Deleted: func() bool {
				mu.Lock()
				defer mu.Unlock()
				return erased != 0
			},
		})
		want := 1
		if deleted {
			want = 0
		}
		if asked == 0 || transport.requests != want || (r.Status == tools.StatusOK) == deleted {
			t.Errorf("deleted %v: %d requests, want %d, after %d looks for the actor: %+v", deleted, transport.requests, want, asked, r)
		}
	}
}
