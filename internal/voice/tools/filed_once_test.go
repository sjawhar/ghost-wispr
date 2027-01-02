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
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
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
	if err := readyNow(&n); err != nil {
		return dispatch.Created{}, err
	}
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
	return fileIssueCall(id, project, title, exchange, "Wispr, file it in garden and in kitchen.")
}

// An issue is filed once in a meeting: a later call for the same project and
// title files nothing, and the voice gets the issue that is there, with the
// first issue's key to tell the room.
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
			set := New(&Config{Writer: tc.writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: roomNamedIt})
			var last Result
			for i, call := range tc.calls {
				call.ID = "call-" + strconv.Itoa(i)
				last = set.Run(context.Background(), call)
			}
			if len(tc.writer.issues) != tc.filed || last.Status != tc.status || !strings.Contains(last.Output, `"key":"`+tc.key+`"`) {
				t.Errorf("issues %+v, the last call: %+v; want %d issues, status %s and %s", tc.writer.issues, last, tc.filed, tc.status, tc.key)
			}
			if tell := "This call filed nothing more. Tell the room that it is filed as " + tc.key + "."; tc.status == StatusRefused && !strings.Contains(last.Output, tell) {
				t.Errorf("the last call: %s; want it to hold %q", last.Output, tell)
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
			set := New(&Config{Writer: &countingWriter{}, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: roomNamedIt})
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

// After a filing, a later call for its title reads the meeting from the exchange
// before its own, as one for a new issue does: the words that filed it in one
// project are not read again for another.
func TestAfterAFilingItsTitleIsReadFromTheNewExchange(t *testing.T) {
	review, m := &switchable{review: idealJudge}, newMeeting()
	set := New(&Config{Writer: &countingWriter{}, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: review.names})
	m.room("Wispr, the tap in garden.")
	if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The tap")); r.Status != StatusOK {
		t.Fatalf("the tap in GARDEN: %+v; want it filed", r)
	}
	m.next()
	m.next()
	m.room("Wispr, and the tap in kitchen.")
	set.Run(context.Background(), m.call("call-2", "KITCHEN", "The tap"))
	for _, said := range review.asked[len(review.asked)-1].Conversation {
		if said.Exchange < 2 {
			t.Errorf("the KITCHEN call read %+v; want nothing before exchange 2", said)
		}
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
				set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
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
		set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: roomNamedIt})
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

// A call whose filing is judged again before its write, since the room said
// more, keeps its claim on the issue: another call for it waits, and gets the
// key that the first one files.
func TestACallJudgedAgainBeforeItsWriteHoldsItsIssue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMeeting()
		m.room("Wispr, file the gate in garden.")
		writer, again, reviews := &countingWriter{}, make(chan struct{}), 0
		var mu sync.Mutex // a call's readings are reviewed side by side
		set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			mu.Lock()
			reviews++
			n := reviews
			mu.Unlock()
			switch n {
			case 1:
				m.room("It sticks a lot.") // said while the model reads
			case 2:
				<-again
			}
			return idealJudge(q), nil
		}})
		results := make(chan Result, 2)
		go func() { results <- set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")) }()
		synctest.Wait() // the first call is judged again before its write
		go func() { results <- set.Run(context.Background(), m.call("call-2", "GARDEN", "The gate sticks")) }()
		synctest.Wait()
		if len(writer.issues) != 0 || reviews != 2 {
			t.Fatalf("issues %+v after %d reviews; want none while the first call is judged again, and no review of the second", writer.issues, reviews)
		}
		close(again)
		first, second := <-results, <-results
		if len(writer.issues) != 1 || first.Status != StatusOK || second.Status != StatusRefused || !strings.Contains(second.Output, "GARDEN-1") {
			t.Errorf("issues %+v, the first call %+v, the second %+v; want one issue, filed by the first, and its key told to the second", writer.issues, first, second)
		}
	})
}

// A call that took the room's yes while another call filed its issue files
// nothing, so it gives the yes back: the lamp, whose question the yes answered,
// files on it after.
func TestAYesTakenByACallThatFiledNothingIsGivenBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMeeting()
		m.room("Wispr, the tap in garden. And the lamp.")
		writer, reviews := &countingWriter{}, 0
		gates := map[int]chan struct{}{2: make(chan struct{}), 3: make(chan struct{}), 4: make(chan struct{})}
		var mu sync.Mutex // a call's readings are reviewed side by side
		set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: func(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
			mu.Lock()
			reviews++
			n := reviews
			mu.Unlock()
			if gate := gates[n]; gate != nil {
				<-gate
			}
			return idealJudge(q), nil
		}})
		lamp := set.Run(context.Background(), m.call("call-1", "GARDEN", "The lamp"))
		if !strings.Contains(lamp.Output, "Do you mean the GARDEN project?") {
			t.Fatalf("the lamp: %+v; want the question about GARDEN", lamp)
		}
		m.wispr(spoken(lamp))
		results := make(chan Result, 2)
		tap := func(id string) {
			call := m.call(id, "GARDEN", "The tap")
			go func() { results <- set.Run(context.Background(), call) }()
			synctest.Wait()
		}
		tap("call-2") // its review reads the words before the yes
		m.room("Yes.")
		tap("call-3") // its review reads the yes
		close(gates[2])
		synctest.Wait() // the first tap is judged again before its write
		close(gates[3])
		synctest.Wait() // the second takes the yes and waits for the first one's write
		close(gates[4])
		filed, other := <-results, <-results
		if filed.Status != StatusOK {
			filed, other = other, filed
		}
		if filed.Status != StatusOK || !strings.Contains(other.Output, "filed already") {
			t.Fatalf("the taps: %+v and %+v; want one filed, and the other told that it is filed", filed, other)
		}
		if r := set.Run(context.Background(), m.call("call-4", "GARDEN", "The lamp")); r.Status != StatusOK || len(writer.issues) != 2 {
			t.Errorf("the lamp on its yes: %+v, issues %+v; want it filed", r, writer.issues)
		}
	})
}

// What the room says while a call waits for another one's write counts for it:
// that write fails, and the room has said no to the project.
func TestANoWhileACallWaitsForAnotherFilesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMeeting()
		m.room("Wispr, file the gate in garden.")
		writer := &countingWriter{hold: make(chan struct{}), first: dispatch.ErrNoActor}
		set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: idealReview})
		results := make(chan Result, 2)
		for _, id := range []string{"call-1", "call-2"} {
			call := m.call(id, "GARDEN", "The gate sticks")
			go func() { results <- set.Run(context.Background(), call) }()
			synctest.Wait()
		}
		m.next()
		m.room("Wispr, no, docs.")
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
		"a 408":            {&dispatch.Refusal{Status: http.StatusRequestTimeout}, 0, StatusRefused, "look for it in Dispatch"},
		"a gateway's 504":  {&dispatch.Refusal{Status: http.StatusGatewayTimeout}, 0, StatusRefused, "look for it in Dispatch"},
		"no clear answer":  {dispatch.ErrUnreadable, 0, StatusRefused, "look for it in Dispatch"},
		"refused":          {&dispatch.Refusal{Status: http.StatusForbidden}, 1, StatusOK, "GARDEN-1"},
		"not taken, a 503": {&dispatch.Refusal{Status: http.StatusServiceUnavailable}, 1, StatusOK, "GARDEN-1"},
		"no connection":    {fmt.Errorf("%w: write: %w", dispatch.ErrUnreachable, &net.OpError{Op: "dial", Err: errors.New("connection refused")}), 1, StatusOK, "GARDEN-1"},
	} {
		t.Run(name, func(t *testing.T) {
			writer := &countingWriter{first: tc.first}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: roomNamedIt})
			first := set.Run(context.Background(), fileCall("call-1", "GARDEN", "The gate sticks", 1))
			second := set.Run(context.Background(), fileCall("call-2", "GARDEN", "The gate sticks", 1))
			if first.Status == StatusOK || len(writer.issues) != tc.filed || second.Status != tc.status || !strings.Contains(second.Output, tc.says) {
				t.Errorf("first %+v, second %+v, issues %+v; want %d issues and the second %s with %q", first, second, writer.issues, tc.filed, tc.status, tc.says)
			}
		})
	}
}

// An issue is the same whatever the capitals, spaces, points and hyphens of its
// project and title, also without a snapshot of the project keys. Titles of
// marks alone are not all one issue.
func TestAnIssueIsTheSameWhateverItsSpacesAndMarks(t *testing.T) {
	for _, tc := range []struct {
		project, title string
		same           bool
	}{
		{" garden ", "The gate sticks", true},
		{"GARDEN", "The gate sticks.", true},
		{"GARDEN", "The gate-sticks", true},
		{"garden", "the gate, sticks", true},
		{"GARDEN", "The gate sticks again", false},
	} {
		for _, keys := range [][]string{nil, {"GARDEN"}} {
			writer := &actWriter{}
			set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: roomNamedIt, ProjectKeys: func() []string { return keys }})
			for i, is := range [][2]string{{"GARDEN", "The gate sticks"}, {tc.project, tc.title}} {
				set.Run(context.Background(), fileIssueCall("call-"+strconv.Itoa(i), is[0], is[1], 1, "File in GARDEN: the gate sticks."))
			}
			if same := len(writer.issues) == 1; same != tc.same {
				t.Errorf("%q %q after GARDEN %q, keys %v: %d issues; want the same issue %v", tc.project, tc.title, "The gate sticks", keys, len(writer.issues), tc.same)
			}
		}
	}
	writer := &actWriter{}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, RequestStands: standsToAll, NamesProject: roomNamedIt})
	for i, title := range []string{"?!", "..."} {
		set.Run(context.Background(), fileIssueCall("marks-"+strconv.Itoa(i), "GARDEN", title, 1, "File in GARDEN."))
	}
	if len(writer.issues) != 2 {
		t.Errorf("the titles %q and %q: %d issues; want two", "?!", "...", len(writer.issues))
	}
}

// A write that panics leaves no later call for its issue waiting, and counts as
// one that Dispatch may have made: the later call files nothing and the room is
// told to look in Dispatch. The control: the same calls with a write that goes
// well.
func TestAWriteThatPanicsLeavesNoCallWaiting(t *testing.T) {
	for _, panics := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			g := newFiledRig(yesToAll, sameThing)
			g.m.room("Wispr, the gate squeaks, file it in garden.")
			writes := 0
			g.writer.hooks["The gate squeaks"] = func(context.Context) error {
				if writes++; panics && writes == 1 {
					panic("the write failed")
				}
				return nil
			}
			recovered := func() (p any) {
				defer func() { p = recover() }()
				g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks"))
				return nil
			}()
			if (recovered != nil) != panics {
				t.Fatalf("control: the first call ended with %v; want a panic %v", recovered, panics)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			r := g.set.Run(ctx, g.m.call("call-2", "GARDEN", "The gate squeaks"))
			if r.Status != StatusRefused || strings.Contains(r.Output, "Tell the room to look for it in Dispatch.") != panics || g.writer.sent != 1 {
				t.Errorf("panics %v: the second call: %+v after %d writes; want it refused after one", panics, r, g.writer.sent)
			}
		})
	}
}

// panickyStore panics at the first row it is to add.
type panickyStore struct {
	runnerStore
	panicked bool
}

//nolint:gocritic // Store takes VoiceItem by value.
func (s *panickyStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if !s.panicked {
		s.panicked = true
		panic("the store failed")
	}
	return s.runnerStore.AddVoiceItem(item)
}

// A store that panics while the set admits a filing, or records one that the
// review refused, leaves the set free: the call ends, and so does the next one.
func TestAStoreThatPanicsLeavesTheSetFree(t *testing.T) {
	for _, verdict := range []ProjectVerdict{ProjectNamed, ProjectNotNamed} {
		t.Run(string(verdict), func(t *testing.T) {
			m, writer := newMeeting(), &actWriter{}
			set := New(&Config{Writer: writer, Store: &panickyStore{}, RequestStands: standsToAll, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return verdict, nil }})
			m.room("Wispr, the gate squeaks, file it in garden.")
			for _, id := range []string{"call-1", "call-2"} {
				c := m.call(id, "GARDEN", "The gate squeaks")
				ended := make(chan any, 1)
				go func() {
					defer func() { ended <- recover() }()
					set.Run(context.Background(), c)
				}()
				select {
				case p := <-ended:
					if (p != nil) != (id == "call-1") {
						t.Fatalf("%s ended with %v; want a panic of the first call alone", id, p)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("%s never ended", id)
				}
			}
			if len(writer.issues) != 0 {
				t.Errorf("writes %+v; want none", writer.issues)
			}
		})
	}
}

// A call that panics counts as running no more: the room still hears of a later
// call's issue, and of its question, where the voice says neither. The control:
// the same with no panic.
func TestAfterAPanicTheRoomHearsOfLaterResults(t *testing.T) {
	for _, panics := range []bool{false, true} {
		for _, verdict := range []ProjectVerdict{ProjectNamed, ProjectUnsure} {
			t.Run(fmt.Sprintf("panics %v, %s", panics, verdict), func(t *testing.T) {
				m := newMeeting()
				set := New(&Config{Writer: &actWriter{}, Store: &panickyStore{panicked: !panics}, RequestStands: standsToAll, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) { return verdict, nil }})
				m.room("Wispr, file the hatch in garden.")
				func() {
					defer func() {
						if p := recover(); (p != nil) != panics {
							t.Fatalf("control: the first call ended with %v", p)
						}
					}()
					set.Run(context.Background(), m.call("call-1", "GARDEN", "The hatch"))
				}()
				m.room("And the latch.")
				set.Run(context.Background(), m.call("call-2", "GARDEN", "The latch"))
				if verdict == ProjectUnsure {
					if key, ok := set.Unanswered("meeting-1", m.exchange, m.talk(0)); !ok || key != "GARDEN" {
						t.Errorf("the question that the voice did not ask is owed: %q, %v; want GARDEN", key, ok)
					}
					return
				}
				want := 2
				if panics {
					want = 1 // the first call filed nothing
				}
				if n, ok := set.Notice("meeting-1", m.exchange, m.talk(0), false); !ok || len(n.Filed) != want {
					t.Errorf("the room is owed %+v, %v; want %d filed", n, ok, want)
				}
			})
		}
	}
}
