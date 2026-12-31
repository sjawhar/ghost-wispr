package tools

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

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
