package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// countingWriter gives each issue a key of its own. It makes each after hold,
// when that is set, and refuses or does not confirm the first when told to.
type countingWriter struct {
	actWriter
	hold        chan struct{}
	first       error
	unconfirmed bool
}

//nolint:gocritic // Writer takes NewIssue by value.
func (w *countingWriter) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	if w.hold != nil {
		<-w.hold
	}
	err := w.first
	w.first = nil
	if err != nil && !w.unconfirmed {
		return dispatch.Created{}, err
	}
	if _, err := w.actWriter.CreateIssue(ctx, n); err != nil {
		return dispatch.Created{}, err
	}
	key := n.Project + "-" + strconv.Itoa(len(w.issues))
	return dispatch.Created{ID: key, Key: key, Link: "dispatch://" + key}, err
}

// fileCall is a call in meeting-1 in a room that names both projects.
func fileCall(id, project, title string, exchange int) Call {
	return Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"` + project + `","title":"` + title + `"}`), SessionID: "meeting-1", Exchange: exchange, Heard: "Wispr, file it in garden and in kitchen."}
}

// An issue is filed once in a meeting: a later call for the same project and
// title files nothing, and the voice gets the issue that is there.
func TestAnIssueIsFiledOnceInAMeeting(t *testing.T) {
	gate := fileCall("", "GARDEN", "The gate sticks", 1)
	other := gate
	other.SessionID = "meeting-2"
	undo := Call{Name: "undo", Args: json.RawMessage(`{"act":"a1"}`), SessionID: "meeting-1", Exchange: 1}
	for name, tc := range map[string]struct {
		writer *countingWriter
		calls  []Call
		filed  int    // how many issues there are
		key    string // the issue that the last call gets
		status Status // of the last call
	}{
		"the same call again":             {&countingWriter{}, []Call{gate, gate}, 1, "GARDEN-1", StatusRefused},
		"other capitals and spaces":       {&countingWriter{}, []Call{gate, fileCall("", "garden", " the gate  Sticks", 1)}, 1, "GARDEN-1", StatusRefused},
		"after another issue":             {&countingWriter{}, []Call{gate, fileCall("", "GARDEN", "The lamp is out", 1), gate}, 2, "GARDEN-1", StatusRefused},
		"after one that is not confirmed": {&countingWriter{first: dispatch.ErrAssigned, unconfirmed: true}, []Call{gate, gate}, 1, "GARDEN-1", StatusRefused},
		"after one that failed":           {&countingWriter{first: dispatch.ErrNoActor}, []Call{gate, gate}, 1, "GARDEN-1", StatusOK},
		"after an undo":                   {&countingWriter{}, []Call{gate, undo, gate}, 2, "GARDEN-2", StatusOK},
		"another title":                   {&countingWriter{}, []Call{gate, fileCall("", "GARDEN", "The lamp is out", 1)}, 2, "GARDEN-2", StatusOK},
		"another project":                 {&countingWriter{}, []Call{gate, fileCall("", "KITCHEN", "The gate sticks", 1)}, 2, "KITCHEN-2", StatusOK},
		"in a later exchange":             {&countingWriter{}, []Call{gate, fileCall("", "GARDEN", "The gate sticks", 3)}, 1, "GARDEN-1", StatusRefused},
		"in another meeting":              {&countingWriter{}, []Call{gate, other}, 2, "GARDEN-2", StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			set := New(&Config{Writer: tc.writer, Store: &runnerStore{}, NamesProject: roomNamedIt})
			var last Result
			for i, call := range tc.calls {
				call.ID = "call-" + strconv.Itoa(i)
				last = set.Run(context.Background(), call)
			}
			if len(tc.writer.issues) != tc.filed || last.Status != tc.status || !strings.Contains(last.Output, `"key":"`+tc.key+`"`) {
				t.Errorf("issues %+v, the last call: %+v; want %d issues, status %s and %s", tc.writer.issues, last, tc.filed, tc.status, tc.key)
			}
		})
	}
}

func TestForgettingFilingsDoesNotWaitForActStorage(t *testing.T) {
	set := New(&Config{Writer: &countingWriter{}, Store: &runnerStore{}, NamesProject: roomNamedIt})
	first := fileCall("first", "GARDEN", "The gate sticks", 1)
	other := first
	other.ID, other.SessionID = "other", "meeting-2"
	for _, call := range []Call{first, other} {
		if result := set.Run(t.Context(), call); result.Status != StatusOK {
			t.Fatalf("initial filing in %s: %+v", call.SessionID, result)
		}
	}

	// Act admission can hold this lock while writing to the recorder.
	set.mu.Lock()
	started, forgotten := make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		set.ForgetSession(first.SessionID)
		close(forgotten)
	}()
	<-started
	select {
	case <-forgotten:
		set.mu.Unlock()
	case <-time.After(500 * time.Millisecond):
		set.mu.Unlock()
		<-forgotten
		t.Fatal("forgetting filings waited for the act lock")
	}

	first.ID, other.ID = "first again", "other again"
	if result := set.Run(t.Context(), first); result.Status != StatusOK {
		t.Errorf("filing after deletion: %+v, want a new filing", result)
	}
	if result := set.Run(t.Context(), other); result.Status != StatusRefused || !strings.Contains(result.Output, "already_filed") {
		t.Errorf("other recording's filing: %+v, want its existing issue", result)
	}
}

// A filing tells the voice of the issue with the same title that it has filed in
// another project, so that the room hears of both: the room can have said no to
// the first project just after it was filed. One that was undone is gone.
func TestAFilingNamesTheSameTitleInAnotherProject(t *testing.T) {
	gate, kitchen := fileCall("", "GARDEN", "The gate sticks", 1), fileCall("", "KITCHEN", "The gate sticks", 2)
	undo := Call{Name: "undo", Args: json.RawMessage(`{"act":"a1"}`), SessionID: "meeting-1", Exchange: 1}
	other := gate
	other.SessionID = "meeting-2"
	for name, tc := range map[string]struct {
		calls []Call
		named bool
	}{
		"filed in GARDEN":             {[]Call{gate, kitchen}, true},
		"filed in GARDEN, and undone": {[]Call{gate, undo, kitchen}, false},
		"another title in GARDEN":     {[]Call{fileCall("", "GARDEN", "The lamp is out", 1), kitchen}, false},
		"in another meeting":          {[]Call{other, kitchen}, false},
	} {
		t.Run(name, func(t *testing.T) {
			set := New(&Config{Writer: &countingWriter{}, Store: &runnerStore{}, NamesProject: roomNamedIt})
			var last Result
			for i, call := range tc.calls {
				call.ID = "call-" + strconv.Itoa(i)
				last = set.Run(context.Background(), call)
			}
			if last.Status != StatusOK || !strings.Contains(last.Output, `"key":"KITCHEN-2"`) || strings.Contains(last.Output, "GARDEN-1") != tc.named {
				t.Errorf("the filing in KITCHEN: %+v; want its key, and GARDEN-1 named %v", last, tc.named)
			}
		})
	}
}

// The second of two calls at once waits for the first one's write: it gets that
// issue, or files its own when the write failed.
func TestTwoCallsAtOnceForOneIssueFileItOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		first  error
		status Status // of the second call
	}{
		"the write succeeds": {nil, StatusRefused},
		"the write fails":    {dispatch.ErrNoActor, StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				writer, reviewed := &countingWriter{hold: make(chan struct{}), first: tc.first}, make(chan struct{})
				set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
					<-reviewed
					return ProjectNamed, nil
				}})
				results := make(chan Result, 2)
				for _, id := range []string{"call-1", "call-2"} {
					go func() { results <- set.Run(context.Background(), fileCall(id, "GARDEN", "The gate sticks", 1)) }()
				}
				synctest.Wait() // both are in their reviews
				close(reviewed)
				synctest.Wait() // one is being written
				close(writer.hold)
				<-results
				second := <-results
				if len(writer.issues) != 1 || second.Status != tc.status || !strings.Contains(second.Output, `"key":"GARDEN-1"`) {
					t.Errorf("issues %+v, the second call: %+v; want one issue, status %s and GARDEN-1", writer.issues, second, tc.status)
				}
			})
		})
	}
}

// A call that stops while it waits for the other one's write files nothing.
func TestACallThatStopsWhileAnotherFilesItsIssueFilesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writer := &countingWriter{hold: make(chan struct{})}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: roomNamedIt})
		results := make(chan Result, 2)
		go func() { results <- set.Run(context.Background(), fileCall("call-1", "GARDEN", "The gate sticks", 1)) }()
		synctest.Wait()
		ctx, cancel := context.WithCancel(context.Background())
		go func() { results <- set.Run(ctx, fileCall("call-2", "GARDEN", "The gate sticks", 1)) }()
		synctest.Wait()
		cancel()
		if second := <-results; second.Status != StatusCancelled {
			t.Errorf("the call that stopped: %+v; want it cancelled", second)
		}
		close(writer.hold)
		if first := <-results; first.Status != StatusOK || len(writer.issues) != 1 {
			t.Errorf("the first call: %+v, issues %+v; want one issue", first, writer.issues)
		}
	})
}

// A call that is reviewed again, since the room said more, holds no other one up.
func TestACallFilesWhileAnotherIsReviewedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writer, again, reviews := &countingWriter{}, make(chan struct{}), 0
		set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
			if reviews++; reviews == 2 {
				<-again
			}
			return ProjectNamed, nil
		}})
		first := fileCall("call-1", "GARDEN", "The gate sticks", 1)
		heard := first.Heard + " It sticks a lot."
		first.HeardNow = func() string { return heard }
		results := make(chan Result, 1)
		go func() { results <- set.Run(context.Background(), first) }()
		synctest.Wait() // it is in its second review
		second := set.Run(context.Background(), fileCall("call-2", "GARDEN", "The gate sticks", 1))
		close(again)
		if told := <-results; len(writer.issues) != 1 || second.Status != StatusOK || told.Status != StatusRefused || !strings.Contains(told.Output, "GARDEN-1") {
			t.Errorf("issues %+v, the second call %+v, the first %+v; want one issue, filed by the second, and its key told to the first", writer.issues, second, told)
		}
	})
}

// What the room says while a call waits for another one's write counts for it:
// that write fails, and the room has said no to the project.
func TestANoWhileACallWaitsForAnotherFilesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writer, later := &countingWriter{hold: make(chan struct{}), first: dispatch.ErrNoActor}, ""
		set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: roomNamedIt})
		results := make(chan Result, 2)
		for _, id := range []string{"call-1", "call-2"} {
			call := fileCall(id, "GARDEN", "The gate sticks", 1)
			call.HeardLater = func() (string, bool) { return later, later != "" }
			go func() { results <- set.Run(context.Background(), call) }()
			synctest.Wait()
		}
		later = "Wispr, no, docs."
		close(writer.hold)
		first, second := <-results, <-results
		if len(writer.issues) != 0 || first.Status != StatusError || second.Status != StatusRefused {
			t.Errorf("issues %+v, results %+v and %+v; want none, an error and a refusal", writer.issues, first, second)
		}
	})
}

// Dispatch can have made an issue whose answer did not come, so it is not sent
// again. One that never left is.
func TestAnIssueThatCanBeInDispatchIsNotFiledAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		first  error
		filed  int
		status Status
		says   string
	}{
		"no answer":        {fmt.Errorf("%w: read write answer: timeout", dispatch.ErrUnreachable), 0, StatusRefused, "look for it in Dispatch"},
		"a gateway's 504":  {&dispatch.Refusal{Status: http.StatusGatewayTimeout}, 0, StatusRefused, "look for it in Dispatch"},
		"no clear answer":  {dispatch.ErrUnreadable, 0, StatusRefused, "look for it in Dispatch"},
		"refused":          {&dispatch.Refusal{Status: http.StatusForbidden}, 1, StatusOK, "GARDEN-1"},
		"not taken, a 503": {&dispatch.Refusal{Status: http.StatusServiceUnavailable}, 1, StatusOK, "GARDEN-1"},
		"no connection":    {fmt.Errorf("%w: write: %w", dispatch.ErrUnreachable, &net.OpError{Op: "dial", Err: errors.New("connection refused")}), 1, StatusOK, "GARDEN-1"},
	} {
		t.Run(name, func(t *testing.T) {
			writer := &countingWriter{first: tc.first}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, NamesProject: roomNamedIt})
			first := set.Run(context.Background(), fileCall("call-1", "GARDEN", "The gate sticks", 1))
			second := set.Run(context.Background(), fileCall("call-2", "GARDEN", "The gate sticks", 1))
			if first.Status == StatusOK || len(writer.issues) != tc.filed || second.Status != tc.status || !strings.Contains(second.Output, tc.says) {
				t.Errorf("first %+v, second %+v, issues %+v; want %d issues and the second %s with %q", first, second, writer.issues, tc.filed, tc.status, tc.says)
			}
		})
	}
}
