package tools

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// heldChecks holds the checks of a rig's calls, the review and the request
// check, until open, and keeps those that go out after it.
type heldChecks struct {
	mu           sync.Mutex
	isOpen       bool
	gate         chan struct{}
	first, later []*ProjectQuestion // the checks that went out before open, and after
}

// holdChecks has g's checks wait in a heldChecks and then answer as review and
// stands.
func holdChecks(g *filedRig, review func(*ProjectQuestion) ProjectVerdict, stands func(context.Context, *ProjectQuestion) (StandsVerdict, error)) *heldChecks {
	h := &heldChecks{gate: make(chan struct{})}
	wait := func(q *ProjectQuestion) {
		h.mu.Lock()
		if h.isOpen {
			h.later = append(h.later, q)
		} else {
			h.first = append(h.first, q)
		}
		h.mu.Unlock()
		<-h.gate
	}
	g.use(func(q *ProjectQuestion) ProjectVerdict { wait(q); return review(q) },
		func(ctx context.Context, q *ProjectQuestion) (StandsVerdict, error) { wait(q); return stands(ctx, q) })
	return h
}

func (h *heldChecks) open() {
	h.mu.Lock()
	h.isOpen = true
	h.mu.Unlock()
	close(h.gate)
}

// sent is how many checks went out.
func (h *heldChecks) sent() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.first) + len(h.later)
}

// withMark is how many of qs hold mark in the words that were said.
func withMark(qs []*ProjectQuestion, mark string) (n int) {
	for _, q := range qs {
		if slices.ContainsFunc(q.Conversation, func(s Said) bool { return strings.Contains(s.Words, mark) }) {
			n++
		}
	}
	return n
}

// Words deleted while a call is judged go to no model after that: the reading
// with the other project of an open question, and the judgment again after an
// undo, read the meeting as it is then. The call files nothing after the delete,
// since its title can hold the words. The controls: with no delete, those
// checks do go out, with the words, and the call files with one judgment after
// the undo.
func TestNoLaterCheckCarriesDeletedWords(t *testing.T) {
	const mark = "KESTREL"
	for _, deleted := range []bool{false, true} {
		name := "control: nothing is deleted"
		if deleted {
			name = "the words are deleted"
		}
		t.Run("the other project, "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				unsureOfGarden := func(q *ProjectQuestion) ProjectVerdict {
					if q.Chosen == "GARDEN" {
						return ProjectUnsure
					}
					return ProjectNotNamed
				}
				g := newFiledRig(unsureOfGarden, standsToAll)
				g.m.room("Wispr, the sink drips, " + mark + ". Please file an issue.")
				if r := g.file(context.Background(), "call-1", "The sink drips"); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
					t.Fatalf("control: the first call: %s; want the question", r.Output)
				}
				g.m.room("No, docs.")
				h := holdChecks(g, unsureOfGarden, standsToAll)
				done := make(chan Result, 1)
				go func() { done <- g.set.Run(context.Background(), g.m.call("call-2", "DOCS", "The sink drips")) }()
				synctest.Wait() // the checks of the call for DOCS are out
				if deleted {
					g.m.erase()
				}
				h.open()
				if r := <-done; r.Status != StatusRefused || len(g.writer.titles()) != 0 || strings.Contains(r.Output, "words of this meeting were deleted") != deleted {
					t.Errorf("%+v, filed %q; want nothing filed, and the delete named %v", r, g.writer.titles(), deleted)
				}
				if log := g.log(); slices.ContainsFunc(log, func(l string) bool { return strings.Contains(l, "review the other project") }) {
					t.Errorf("the log holds a model that failed: %q", log)
				}
				if withMark(h.first, mark) == 0 {
					t.Errorf("control: no check held the words before the delete")
				}
				if later := withMark(h.later, mark); (later == 0) != deleted {
					t.Errorf("%d later checks hold the words; deleted %v", later, deleted)
				}
			})
		})
		t.Run("judged again after an undo, "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g, _ := newUndoRig(sameThing)
				ctx := context.Background()
				g.m.room("Wispr, file an issue in garden: the gate squeaks.")
				first := g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks"))
				act := actRe.FindStringSubmatch(first.Output)
				if first.Status != StatusOK || act == nil {
					t.Fatalf("control: the gate: %s; want it filed", first.Output)
				}
				g.m.room("Undo that, and file it in garden as: " + mark + " gate")
				h := holdChecks(g, yesToAll, sameThing)
				done := make(chan Result, 1)
				go func() { done <- g.set.Run(ctx, g.m.call("call-2", "GARDEN", "Squeaky gate")) }()
				synctest.Wait() // the checks are out, told of the issue filed
				if u := g.set.Run(ctx, undoCall("undo-1", act[1])); u.Status != StatusOK {
					t.Fatalf("control: the undo: %s", u.Output)
				}
				if deleted {
					g.m.erase()
					g.m.room("Wispr, file it in garden: the squeaky gate.")
				} else {
					g.m.room("It is loud.")
				}
				h.open()
				r := <-done
				want := []string{"The gate squeaks", "Squeaky gate"}
				if deleted {
					want = want[:1]
				}
				if (r.Status == StatusOK) == deleted || !slices.Equal(g.writer.titles(), want) || strings.Contains(r.Output, "were deleted while the issue was checked") != deleted {
					t.Errorf("%+v, filed %q; want %q, and the delete named %v", r, g.writer.titles(), want, deleted)
				}
				if withMark(h.first, mark) == 0 {
					t.Errorf("control: no check held the words before the delete")
				}
				if later := withMark(h.later, mark); (later == 0) != deleted {
					t.Errorf("%d of %d later checks hold the words; deleted %v", later, len(h.later), deleted)
				}
				whole := 0 // the later reviews of every line
				for _, q := range h.later {
					if len(q.Conversation) > 0 && q.Conversation[len(q.Conversation)-1].Words == "It is loud." && !slices.ContainsFunc(q.Conversation, func(s Said) bool { return s.Words == checkingTheRequest }) {
						whole++
					}
				}
				if !deleted && whole != 1 {
					t.Errorf("%d reviews of the whole meeting after the undo; want one", whole)
				}
			})
		})
	}
}

// Words deleted after a call read them and before its first check goes out are
// in no check: neither the review nor the request check. The control: with no
// delete, both go out with the words.
func TestNoFirstCheckCarriesDeletedWords(t *testing.T) {
	const mark = "KESTREL"
	// play files with the meeting deleted right after the call's read number
	// after, or never; reads is how often the call read the meeting before its
	// first checks went out, less the read that each check makes itself.
	play := func(t *testing.T, after int) (reviews, checks, reads int) {
		synctest.Test(t, func(t *testing.T) {
			g := newFiledRig(yesToAll, standsToAll)
			g.m.room("Wispr, the sink drips, " + mark + ".")
			g.m.room("File it in garden.")
			h := holdChecks(g, yesToAll, standsToAll)
			c := g.m.call("call-1", "GARDEN", "The sink drips")
			talk, n := c.Talk, 0
			var mu sync.Mutex
			c.Talk = func(from int) Talk {
				mu.Lock()
				defer mu.Unlock()
				read := talk(from)
				if n++; n == after {
					g.m.erase()
				}
				return read
			}
			done := make(chan Result, 1)
			go func() { done <- g.set.Run(context.Background(), c) }()
			synctest.Wait()
			mu.Lock()
			reads = n - len(h.first)
			mu.Unlock()
			h.open()
			r := <-done
			if filed := len(g.writer.titles()) == 1; filed != (after == 0) || (r.Status == StatusOK) != filed || strings.Contains(r.Output, "words of this meeting were deleted") == filed {
				t.Errorf("deleted after read %d: %+v, filed %q", after, r, g.writer.titles())
			}
			asked, stands := g.asked("The sink drips")
			reviews, checks = withMark(asked, mark), withMark(stands, mark)
		})
		return reviews, checks, reads
	}
	reviews, checks, reads := play(t, 0)
	if reviews == 0 || checks == 0 || reads == 0 {
		t.Fatalf("control: %d reviews and %d request checks hold the words, after %d reads; want some of each", reviews, checks, reads)
	}
	for after := 1; after <= reads; after++ {
		if reviews, checks, _ := play(t, after); reviews != 0 || checks != 0 {
			t.Errorf("deleted after read %d of %d: %d reviews and %d request checks hold the words", after, reads, reviews, checks)
		}
	}
}

// Each of the two requests to a model, asked on a meeting read before a delete,
// goes out on none of its readings. The control: with no delete both go out.
func TestNeitherRequestGoesOutAfterADelete(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		var reviews, checks atomic.Int32
		set := New(&Config{Writer: &actWriter{}, Store: &runnerStore{},
			NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
				reviews.Add(1)
				return ProjectNamed, nil
			},
			RequestStands: func(context.Context, *ProjectQuestion) (StandsVerdict, error) {
				checks.Add(1)
				return Stands, nil
			}})
		m := newMeeting()
		m.room("Wispr, the sink drips.")
		m.room("File it in garden.")
		c := m.call("call-1", "GARDEN", "The sink drips")
		r := &review{key: "GARDEN", title: "The sink drips", talk: c.Talk, heard: c.Heard}
		before, _ := r.read()
		if deleted {
			m.erase()
		}
		_, _, _, err := set.ask(context.Background(), r, before, nil)
		if errors.Is(err, errErased) != deleted || (reviews.Load() == 0) != deleted {
			t.Errorf("deleted %v: %d reviews went out, %v", deleted, reviews.Load(), err)
		}
		_, err = set.requestStands(context.Background(), r, before, nil, nil)
		if errors.Is(err, errErased) != deleted || (checks.Load() == 0) != deleted {
			t.Errorf("deleted %v: %d request checks went out, %v", deleted, checks.Load(), err)
		}
	}
}

// A call that waits for another call for its issue while words are deleted
// files nothing, though the room asks for an issue after that: its title can
// hold the deleted words. The control: with no delete it files, once the other
// call was refused.
func TestACallThatWaitsWhileWordsAreDeletedFilesNothing(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			const title = "The KESTREL gate"
			g := newFiledRig(yesToAll, standsToAll)
			g.m.room("Wispr, file an issue in garden: the KESTREL gate.")
			refuse, writes := make(chan struct{}), 0
			g.writer.hooks[title] = func(context.Context) error {
				if writes++; writes == 1 {
					<-refuse
					return &dispatch.Refusal{Status: http.StatusBadRequest}
				}
				return nil
			}
			first, second := make(chan Result, 1), make(chan Result, 1)
			go func() { first <- g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", title)) }()
			synctest.Wait() // the first write is at Dispatch
			go func() { second <- g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", title)) }()
			synctest.Wait() // the second call waits for the first
			if deleted {
				g.m.erase()
				g.m.room("Wispr, file it in garden.")
			}
			close(refuse)
			if r := <-first; r.Status == StatusOK {
				t.Fatalf("control: the first call: %+v; want it refused", r)
			}
			r := <-second
			if filed := writes == 2; filed == deleted || (r.Status == StatusOK) == deleted || strings.Contains(r.Output, "were deleted while the issue was checked") != deleted {
				t.Errorf("deleted %v: %+v after %d writes", deleted, r, writes)
			}
		})
	}
}

// A call that the voice made before a delete files nothing, also when the set
// first reads the meeting after it and the room asks for an issue again: its
// title and text can hold the deleted words. The controls: with no delete it
// files, and so does a call made after the delete.
func TestACallMadeBeforeADeleteFilesNothing(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after bool // the delete comes before the call, or after it
	}{{"no delete", false, false}, {"a delete before the call", true, false}, {"a delete after the call", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFiledRig(yesToAll, standsToAll)
			erase := func() {
				g.m.erase()
				g.m.room("Wispr, file it in garden.")
			}
			g.m.room("Wispr, file an issue in garden: the KESTREL gate.")
			if tc.before {
				erase()
			}
			c := g.m.call("call-1", "GARDEN", "The KESTREL gate")
			if tc.after {
				erase()
			}
			r := g.set.Run(context.Background(), c)
			if filed := len(g.writer.titles()) == 1; filed == tc.after || (r.Status == StatusOK) == tc.after || strings.Contains(r.Output, "were deleted while the issue was checked") != tc.after {
				t.Errorf("%+v, filed %q", r, g.writer.titles())
			}
		})
	}
}

// A delete after any of a call's reads of the meeting, the last one before the
// write among them, files nothing, though the room asks for an issue again. The
// control: with no delete it files, and counts the reads before the write.
func TestADeleteBeforeTheWriteStartsFilesNothing(t *testing.T) {
	const title = "The KESTREL gate"
	play := func(after int) (r Result, filed, reads int) {
		g := newFiledRig(yesToAll, standsToAll)
		g.m.room("Wispr, file an issue in garden: the KESTREL gate.")
		c := g.m.call("call-1", "GARDEN", title)
		talk, n := c.Talk, atomic.Int32{} // a call's readings are made side by side
		c.Talk = func(from int) Talk {
			said := talk(from)
			if int(n.Add(1)) == after {
				g.m.erase()
				g.m.room("Wispr, file it in garden.")
			}
			return said
		}
		g.writer.hooks[title] = func(context.Context) error {
			reads = int(n.Load())
			return nil
		}
		r = g.set.Run(context.Background(), c)
		return r, len(g.writer.titles()), reads
	}
	r, filed, reads := play(0)
	if r.Status != StatusOK || filed != 1 || reads == 0 {
		t.Fatalf("control: %+v, %d filed after %d reads; want one", r, filed, reads)
	}
	for after := 1; after <= reads; after++ {
		if r, filed, _ := play(after); r.Status == StatusOK || filed != 0 || !strings.Contains(r.Output, "words of this meeting were deleted") {
			t.Errorf("deleted after read %d of %d: %+v, %d filed", after, reads, r, filed)
		}
	}
}

// A call that waits while the room has an issue undone and words are deleted
// files nothing, and the next call, which the voice makes after both, files once:
// the room's request is late, not lost.
func TestTheNextCallAfterAnUndoAndADeleteFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := newUndoRig(sameThing)
		ctx := context.Background()
		g.m.room("Wispr, file an issue in garden: the hinge.")
		first := g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The hinge"))
		act := actRe.FindStringSubmatch(first.Output)
		if first.Status != StatusOK || act == nil {
			t.Fatalf("control: the first call: %+v; want it filed", first)
		}
		g.m.room("Undo that, and file a new garden issue for the hinge.")
		h, waiting := holdChecks(g, yesToAll, sameThing), make(chan Result, 1)
		go func() { waiting <- g.set.Run(ctx, g.m.call("call-2", "GARDEN", "The new hinge")) }()
		synctest.Wait()
		if r := g.set.Run(ctx, undoCall("call-3", act[1])); r.Status != StatusOK {
			t.Fatalf("control: the undo: %+v", r)
		}
		g.m.erase()
		g.m.room("Wispr, file the hinge in garden.")
		h.open()
		if r := <-waiting; r.Status == StatusOK || len(g.writer.titles()) != 1 {
			t.Errorf("the call that waited: %+v, filed %q; want nothing more filed", r, g.writer.titles())
		}
		if r := g.set.Run(ctx, g.m.call("call-4", "GARDEN", "The new hinge")); r.Status != StatusOK || len(g.writer.titles()) != 2 {
			t.Errorf("the next call: %+v, filed %q; want it filed once", r, g.writer.titles())
		}
	})
}

// A line whose words were deleted in place is in no request to a model.
func TestNoRequestHoldsALineWithoutWords(t *testing.T) {
	m := newMeeting()
	m.room("The door code is four four two.")
	m.deleteLast()
	m.room("Wispr, file it in garden.")
	r := &review{key: "GARDEN", title: "The gate sticks", talk: m.talk}
	now, _ := r.read()
	if len(now.Lines) != 2 {
		t.Fatalf("control: the meeting holds %+v; want the cleared line and the request", now.Lines)
	}
	for _, echoes := range []bool{false, true} {
		if said := r.question(now, echoes).Conversation; len(said) != 1 || said[0].Words != "Wispr, file it in garden." {
			t.Errorf("echoes %v: the request holds %+v; want the one line with words", echoes, said)
		}
	}
}

// A call that read the meeting before a delete does not take back that another
// call saw it.
func TestAnOlderReadDoesNotTakeADeleteBack(t *testing.T) {
	st := &projectState{seen: true, erased: 1, needKey: map[string]int{}}
	seeLocked(st, Talk{Erased: 2})
	if st.erased != 2 || !st.allNeedKey {
		t.Fatalf("control: after the delete: %d, every project needs its key %v", st.erased, st.allNeedKey)
	}
	if seeLocked(st, Talk{Erased: 1}); st.erased != 2 {
		t.Errorf("after an older read the last delete seen is %d, want 2", st.erased)
	}
}

// A line of the room's whose words were deleted is no line of the room's: one
// request with no other words asks no request check, as in a quiet room. The
// control: with its words, the line has the check asked.
func TestALineWithNoWordsIsNotSaid(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		g := newFiledRig(yesToAll, standsToAll)
		g.m.room("Lunch was good.")
		if deleted {
			g.m.deleteLast()
		}
		g.m.room("Wispr, the tap leaks, file it in garden.")
		r := g.file(context.Background(), "call-1", "The tap leaks")
		if _, checks := g.asked("The tap leaks"); r.Status != StatusOK || (len(checks) == 0) != deleted {
			t.Errorf("deleted %v: %+v with %d request checks", deleted, r, len(checks))
		}
	}
	for _, speaker := range []Speaker{SpeakerRoom, SpeakerEcho, SpeakerWispr} {
		said := Line{Speaker: speaker, Words: "Yes."}
		if roomSaid(said) != (speaker == SpeakerRoom) || heardSaid(said) != (speaker != SpeakerWispr) {
			t.Errorf("control: speaker %v with words: the room's %v, heard %v", speaker, roomSaid(said), heardSaid(said))
		}
		for _, words := range []string{"", "  "} {
			if l := (Line{Speaker: speaker, Words: words}); roomSaid(l) || heardSaid(l) {
				t.Errorf("speaker %v with the words %q counts as said", speaker, words)
			}
		}
	}
}

// The room undoes the issue that the check before the write was told of, and
// says more, so the call is judged once more, on what was said by then. When
// Dispatch then refuses its parent and nothing was said since, the write
// without the parent goes out with no further check.
func TestTheWriteWithoutTheParentComparesWithTheJudgmentAfterAnUndo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := newUndoRig(standsToAll)
		ctx := context.Background()
		g.m.room("Wispr, file an issue in garden: the gate squeaks.")
		act := actRe.FindStringSubmatch(g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")).Output)
		if act == nil {
			t.Fatal("control: the gate is not filed")
		}
		g.m.room("Undo that, and file it in garden as: squeaky gate")
		review := holdChecks(g, yesToAll, standsToAll)
		refusedAt := 0
		c := g.m.call("call-2", "GARDEN", "Squeaky gate")
		c.Args = []byte(`{"project":"GARDEN","title":"Squeaky gate","parent":"GARDEN-2"}`)
		done := make(chan Result, 1)
		go func() { done <- g.set.Run(ctx, c) }()
		synctest.Wait() // the review is out
		g.m.room("It is loud.")
		last := holdChecks(g, yesToAll, sameThing)
		g.writer.hooks["Squeaky gate"] = func(context.Context) error {
			if refusedAt == 0 {
				refusedAt = last.sent()
				return dispatch.ErrParentRefused
			}
			return nil
		}
		review.open()
		synctest.Wait() // the check before the write is out, told of the gate
		if u := g.set.Run(ctx, undoCall("undo-1", act[1])); u.Status != StatusOK {
			t.Fatalf("control: the undo: %s", u.Output)
		}
		g.m.room("The gate by the shed.")
		last.open()
		r := <-done
		if want := []string{"The gate squeaks", "Squeaky gate"}; r.Status != StatusOK || !slices.Equal(g.writer.titles(), want) {
			t.Fatalf("%+v, filed %q; want %q", r, g.writer.titles(), want)
		}
		if len(last.first) == 0 || len(last.later) == 0 || refusedAt == 0 {
			t.Fatalf("control: %d checks before the undo, %d after it, the parent refused after %d", len(last.first), len(last.later), refusedAt)
		}
		if sent := last.sent(); sent != refusedAt {
			t.Errorf("%d checks went out after the parent was refused; want none", sent-refusedAt)
		}
	})
}
