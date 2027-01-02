package voice

// These tests need the joined parts: the loop's Call.Talk and the function
// set's review of a conversation (DESIGN.md sections 1 and 2). They read a
// ProjectQuestion by its JSON names, which section 2 fixes, so a change of its
// Go field names does not change them. The API names they use: tools.Config's
// NamesProject, RequestStands and ProjectKeys, tools.ProjectVerdict and
// ProjectNamed, ProjectUnsure and ProjectRefused, tools.StandsVerdict and Stands.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// reviewedLine is a line of a ProjectQuestion's conversation, by its JSON
// names: speaker is "room", "assistant" or "room or assistant" (an echo).
type reviewedLine struct {
	Exchange int    `json:"exchange"`
	Speaker  string `json:"speaker"`
	Words    string `json:"words"`
}

// standsToAll is a request check that finds that every request still stands.
func standsToAll(context.Context, *tools.ProjectQuestion) (tools.StandsVerdict, error) {
	return tools.Stands, nil
}

// reviewedConversation is q as JSON, and its conversation.
func reviewedConversation(q *tools.ProjectQuestion) (string, []reviewedLine, error) {
	raw, err := json.Marshal(q)
	if err != nil {
		return "", nil, err
	}
	var v struct {
		Conversation []reviewedLine `json:"conversation"`
	}
	err = json.Unmarshal(raw, &v)
	return string(raw), v.Conversation, err
}

// fileIssueIn is a call of file_issue in project, as the voice hands it now.
func fileIssueIn(r *loopRig, id, project, title string) TalkEvent {
	args, err := json.Marshal(map[string]string{"project": project, "title": title})
	if err != nil {
		panic(err)
	}
	return TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: tools.Call{ID: id, Name: "file_issue", Args: args}}
}

// TestNoDeletedWordReachesTheNextExchangesReview fails if, after a segment
// delete between the voice's question and the room's answer, a project review
// of a call in the next exchange gets a word said before the delete, or the
// issue is filed on a yes to a question that was deleted; or if, with no
// delete, the review lacks the first exchange's words or the yes files nothing
// (the control). It is the review probe of #356 on the real function set.
func TestNoDeletedWordReachesTheNextExchangesReview(t *testing.T) {
	runParallel(t)
	const (
		marker   = "KESTREL-MARK"
		question = "Do you mean the GARDEN project?"
	)
	for _, deleted := range []bool{false, true} {
		name := "control: no delete"
		if deleted {
			name = "a segment delete between the question and the answer"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var reviews []string
			review := func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
				raw, said, err := reviewedConversation(q)
				if err != nil {
					return "", err
				}
				mu.Lock()
				reviews = append(reviews, raw)
				mu.Unlock()
				asked := false
				for _, s := range said {
					switch {
					case s.Speaker == "assistant" && s.Words == question:
						asked = true
					case asked && s.Speaker == "room" && strings.HasSuffix(s.Words, "yes."):
						return tools.ProjectNamed, nil
					}
				}
				return tools.ProjectUnsure, nil
			}
			writer := filingWriter{filed: make(chan dispatch.NewIssue, 4)}
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Tools = tools.New(&tools.Config{Writer: writer, Store: filingStore{}, RequestStands: standsToAll, NamesProject: review,
					ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }})
			})
			c := r.wake("the garden gate sticks, " + marker + ". Please file an issue.")
			if !c.send(fileIssueIn(r, "c1", "GARDEN", "The gate sticks")) {
				t.Fatal("the loop did not take the first call")
			}
			eventually(t, "the voice's answer", func() bool { return len(c.answersNow()) == 1 })
			if a := c.answersNow()[0].result; a.Status != tools.StatusRefused || !strings.Contains(a.Output, question) {
				t.Fatalf("the first call: %+v; want the question", a)
			}
			c.say(t, question)
			mu.Lock()
			before := len(reviews)
			mu.Unlock()
			next := c
			if deleted {
				r.l.SegmentsDeleted("sess-1")
				r.endExchange()
				next = r.wake("yes.") // the delete closed the conversation: the wake opens another
			} else {
				r.endExchange()
				r.hear("Wispr, yes.", true)
				eventually(t, "the next exchange", r.exchangeOpen)
			}
			answers := len(next.answersNow())
			if !next.send(fileIssueIn(r, "c2", "GARDEN", "The gate sticks")) {
				t.Fatal("the loop did not take the second call")
			}
			eventually(t, "the voice's answer to c2", func() bool { return len(next.answersNow()) > answers })
			mu.Lock()
			defer mu.Unlock()
			after := reviews[before:]
			if deleted {
				for _, raw := range after {
					if strings.Contains(raw, marker) {
						t.Errorf("after the delete a review got a deleted word: %s", raw)
					}
				}
				if len(writer.filed) != 0 {
					t.Errorf("%d issues filed on a yes to a deleted question", len(writer.filed))
				}
				return
			}
			if len(after) == 0 || !strings.Contains(after[len(after)-1], marker) {
				t.Errorf("control: the review of c2 did not get the first exchange's words, so the test proves nothing: %q", after)
			}
			if len(writer.filed) != 1 {
				t.Errorf("control: %d issues filed on the room's yes, want 1", len(writer.filed))
			}
		})
	}
}

// deletesFirst is the function set, which a delete of words comes just before:
// del runs once the loop has started a call and before the set gets it.
type deletesFirst struct {
	*tools.Set
	del func(*tools.Call)
}

//nolint:gocritic // hugeParam: Tools.Run's contract passes the call by value.
func (d deletesFirst) Run(ctx context.Context, call tools.Call) tools.Result {
	d.del(&call)
	return d.Set.Run(ctx, call)
}

// TestADeleteRightAfterTheVoicesCallFilesNothing fails if a call that the loop
// took before a delete files an issue after it: its title can hold the deleted
// words. It also fails if a conversation that the delete left open files one: it
// still holds those words, and no model is asked about them. The controls: with
// no delete the issue is filed, and so is one that the room asks for, with its
// title, in the next conversation after the delete.
func TestADeleteRightAfterTheVoicesCallFilesNothing(t *testing.T) {
	runParallel(t)
	const mark, again = "KESTREL-MARK", "Wispr, file it in garden."
	for _, tc := range []struct {
		name                string
		before, next, after bool // the delete comes before the call, in its conversation or in the one before, or after the call
		files               bool
	}{
		{"control: no delete", false, false, false, true},
		{"a delete before the call", true, false, false, false},
		{"control: a delete, and a new request in the next conversation", false, true, false, true},
		{"a delete after the call", false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, marked := filingWriter{filed: make(chan dispatch.NewIssue, 4)}, atomic.Int32{}
			namesIt := func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
				if strings.Contains(fmt.Sprint(*q), mark) {
					marked.Add(1)
				}
				return tools.ProjectNamed, nil
			}
			r := newLoopRig(t, true, func(cfg *LoopConfig, rig *loopRig) {
				cfg.Tools = deletesFirst{Set: tools.New(&tools.Config{Writer: writer, Store: filingStore{}, RequestStands: standsToAll, NamesProject: namesIt,
					ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }}), del: func(call *tools.Call) {
					if !tc.after {
						return
					}
					rig.l.SegmentsDeleted("sess-1")
					rig.hear(again, true)
					if got := talkLines(call.Talk(0)); len(got) != 1 || !strings.HasSuffix(got[0], again) {
						t.Errorf("control: after the delete the call reads %q; want the room's new request alone", got)
					}
				}}
			})
			c, title := r.wake("file an issue in garden: the KESTREL-MARK gate sticks."), "The KESTREL-MARK gate sticks"
			if tc.before || tc.next {
				r.l.SegmentsDeleted("sess-1")
			}
			if tc.before {
				r.hear(again, true)
			}
			if tc.next {
				r.endExchange()
				eventually(t, "the conversation of the deleted words closes", c.isClosed)
				c, title = r.wake("file an issue in garden: the hinge creaks."), "The hinge creaks"
			}
			if !c.send(fileIssueIn(r, "c1", "GARDEN", title)) {
				t.Fatal("the loop did not take the call")
			}
			eventually(t, "the voice's answer", func() bool { return len(c.answersNow()) == 1 })
			a := c.answersNow()[0].result
			if filed := len(writer.filed) == 1; filed != tc.files || (a.Status == tools.StatusOK) != tc.files ||
				strings.Contains(a.Output, "were deleted while the issue was checked") != tc.after || strings.Contains(a.Output, refusedErased) != tc.before {
				t.Errorf("%d issues filed, and the voice hears %+v", len(writer.filed), a)
			}
			if tc.before || tc.next || tc.after {
				if marked.Load() != 0 {
					t.Errorf("%d requests to a model hold the deleted words", marked.Load())
				}
				for len(writer.filed) > 0 {
					if n := <-writer.filed; strings.Contains(n.Title+n.Body, mark) {
						t.Errorf("the issue filed holds the deleted words: %+v", n)
					}
				}
			}
		})
	}
}

// TestADeleteWhileACallWaitsForItsSessionFilesNothing fails if a call that came
// before its exchange had a recorder session files an issue, or has a model read
// the deleted words, after that session's words were deleted: also where the loop
// hears of the session's start only after the delete. The control: with no delete
// the issue is filed.
func TestADeleteWhileACallWaitsForItsSessionFilesNothing(t *testing.T) {
	runParallel(t)
	segments := func(l *Loop) { l.SegmentsDeleted("sess-1") }
	session := func(l *Loop) { l.SessionsDeleted([]string{"sess-1"}) }
	for _, tc := range []struct {
		name string
		del  func(*Loop)
		told bool // the loop hears of the start before the delete
	}{
		{"control: no delete", nil, false},
		{"its words, told of the start before", segments, true}, {"its words, told of the start after", segments, false},
		{"the session, told of the start before", session, true}, {"the session, told of the start after", session, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, gate, marked := filingWriter{filed: make(chan dispatch.NewIssue, 4)}, make(chan struct{}), atomic.Int32{}
			names := func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
				select {
				case <-gate: // asked after the delete
					if strings.Contains(fmt.Sprint(*q), "KESTREL") {
						marked.Add(1)
					}
				default:
					<-gate
				}
				return tools.ProjectNamed, nil
			}
			r := newLoopRig(t, true, func(cfg *LoopConfig, rig *loopRig) {
				noSession(rig)
				cfg.Tools = tools.New(&tools.Config{Writer: writer, Store: filingStore{}, RequestStands: standsToAll, NamesProject: names,
					ProjectKeys: func() []string { return []string{"GARDEN", "DOCS"} }})
			})
			c := r.wake("file an issue in garden: the KESTREL gate sticks.")
			if !c.send(fileIssueIn(r, "c1", "GARDEN", "The KESTREL gate sticks")) {
				t.Fatal("the loop did not take the call")
			}
			c.barrier(t)
			r.l.mu.Lock()
			waits := r.l.ex != nil && len(r.l.ex.waiting) == 1
			r.l.mu.Unlock()
			if !waits {
				t.Fatal("control: the call does not wait for its session")
			}
			startSettles(r)
			if tc.told {
				r.l.SessionStarted("sess-1", 1)
			}
			if tc.del != nil {
				tc.del(r.l)
			}
			close(gate)
			r.hear("Wispr, file it in garden.", true)
			r.l.SessionStarted("sess-1", 1)
			eventually(t, "the voice's answer", func() bool { return len(c.answersNow()) == 1 })
			a := c.answersNow()[0].result
			if filed := len(writer.filed) == 1; filed != (tc.del == nil) || (a.Status == tools.StatusOK) != filed {
				t.Errorf("%d issues filed, and the voice hears %+v", len(writer.filed), a)
			}
			if tc.del != nil && marked.Load() != 0 {
				t.Errorf("%d requests to a model hold the deleted words", marked.Load())
			}
		})
	}
}

// TestNoFilingAfterTheRoomsNoOverWispr fails if an issue is filed after the
// room said no while Wispr spoke or within 1.5 s after (the red team's E1, E2
// and F cases on #356), or if that no does not reach the review: over Wispr's
// words it is an echo ("room or assistant"), past the echo window the room's.
// The review reads every word it is given, echoes too, and says refused at a
// no or a word for another project. The controls are the same with the voice
// silent, with few of its words, and with a plain "No.". Where the no answers
// the unit's question and the exchange then ends for quiet with no call, the
// loop says the notice, and the next exchange's "Wispr, yes." files nothing
// and is asked for the key, with no review. Where the voice says "Okay." to
// the no first, no notice is said and the next exchange's call is reviewed
// with the no; a yes in the same exchange is reviewed with the no too.
func TestNoFilingAfterTheRoomsNoOverWispr(t *testing.T) {
	runParallel(t)
	type seenLines struct {
		mu    sync.Mutex
		lines []reviewedLine
	}
	review := func(release <-chan struct{}, seen *seenLines) func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
		return func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			if release != nil {
				<-release
			}
			_, said, err := reviewedConversation(q)
			if err != nil {
				return "", err
			}
			seen.mu.Lock()
			seen.lines = append(seen.lines, said...)
			seen.mu.Unlock()
			asked, verdict := false, tools.ProjectUnsure
			for _, s := range said {
				words := strings.Fields(strings.ToLower(strings.Trim(s.Words, " .,!?")))
				switch {
				case s.Speaker == "assistant":
					asked = asked || strings.Contains(strings.ToLower(s.Words), "do you mean")
				case len(words) > 0 && (strings.Trim(words[0], ",.") == "no" || strings.Trim(words[0], ",.") == "nope"),
					strings.Contains(strings.ToLower(s.Words), "docs"):
					return tools.ProjectRefused, nil
				case asked && strings.Contains(strings.ToLower(s.Words), "yes"),
					strings.Contains(strings.ToLower(s.Words), "issue in web"):
					verdict = tools.ProjectNamed
				}
			}
			return verdict, nil
		}
	}
	keys := func() []string { return []string{"WEB", "DOCS"} }
	reached := func(t *testing.T, seen *seenLines, no, speaker string) {
		t.Helper()
		seen.mu.Lock()
		defer seen.mu.Unlock()
		if !slices.ContainsFunc(seen.lines, func(s reviewedLine) bool { return s.Words == no && s.Speaker == speaker }) {
			t.Errorf("no review got %q as %q; it got %+v", no, speaker, seen.lines)
		}
	}
	speak := func(t *testing.T, c *fakeTalk, text string) uint64 {
		id := c.startSpeaking(t)
		if !c.send(TalkEvent{Kind: Said, Text: text, Speech: id}) {
			t.Fatal("the words were not taken")
		}
		return id
	}
	for _, tc := range []struct {
		name, no, speaker string
		speaks            bool
	}{
		{"CONTROL the voice is silent", "No, not the WEB project.", "room", false},
		{"CONTROL the voice speaks, few of its words", "No, docs.", "room", true},
		{"E1 while the voice says where it files", "No, not the WEB project.", "room or assistant", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, release, seen := filingWriter{filed: make(chan dispatch.NewIssue, 4)}, make(chan struct{}), &seenLines{}
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Tools = tools.New(&tools.Config{Writer: writer, Store: filingStore{}, RequestStands: standsToAll, NamesProject: review(release, seen), ProjectKeys: keys})
			})
			c := r.wake("file an issue in web: the menu is cut off.")
			if !c.send(fileIssueIn(r, "c1", "WEB", "The menu is cut off")) {
				t.Fatal("the call was not taken")
			}
			c.barrier(t)
			if tc.speaks {
				speak(t, c, "I am filing that in the WEB project now.")
				c.barrier(t)
			}
			r.clock.Advance(300 * time.Millisecond)
			r.hear(tc.no, true)
			close(release)
			eventually(t, "the voice's answer", func() bool { return len(c.answersNow()) == 1 })
			if a := c.answersNow()[0].result; a.Status == tools.StatusOK || len(writer.filed) != 0 {
				t.Errorf("written in WEB after the room said %q: %+v, %d filed", tc.no, a, len(writer.filed))
			}
			reached(t, seen, tc.no, tc.speaker)
		})
	}
	var answered []struct{ name, no, speaker, then string }
	for _, then := range []string{"silent", "okay"} {
		for _, tc := range []struct{ name, no, speaker string }{
			{"CONTROL No.", "No.", "room"},
			{"E2 No, not the WEB project.", "No, not the WEB project.", "room or assistant"},
			{"E2b No, I do not mean the WEB project.", "No, I do not mean the WEB project.", "room or assistant"},
			{"CONTROL PAST THE ECHO No.", "No.", "room"},
			{"F1 PAST THE ECHO No, not the WEB project.", "No, not the WEB project.", "room"},
			{"F2 PAST THE ECHO Nope.", "Nope.", "room"},
			{"F3 PAST THE ECHO Put it in docs.", "Put it in docs.", "room"},
		} {
			answered = append(answered, struct{ name, no, speaker, then string }{tc.name, tc.no, tc.speaker, then})
		}
	}
	answered = append(answered,
		struct{ name, no, speaker, then string }{"E2 No, not the WEB project.", "No, not the WEB project.", "room or assistant", "same"},
		struct{ name, no, speaker, then string }{"CONTROL PAST THE ECHO No.", "No.", "room", "same"})
	// then: "silent", the voice says nothing and the exchange ends for quiet
	// before the yes; "okay", the voice says "Okay." to the no first; "same",
	// the yes comes in the same exchange.
	for _, tc := range answered {
		when := map[string]string{
			"silent": "after the question, then the next exchange's yes: ",
			"okay":   "after the question and the voice's Okay, then the next exchange's yes: ",
			"same":   "after the question, then a yes in the same exchange: ",
		}[tc.then]
		t.Run(when+tc.name, func(t *testing.T) {
			writer, seen := filingWriter{filed: make(chan dispatch.NewIssue, 4)}, &seenLines{}
			r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
				cfg.Tools = tools.New(&tools.Config{Writer: writer, Store: filingStore{}, RequestStands: standsToAll, NamesProject: review(nil, seen), ProjectKeys: keys})
			})
			c := r.wake("we ran into a web issue. Please file it.")
			if !c.send(fileIssueIn(r, "c1", "WEB", "The menu is cut off")) {
				t.Fatal("the call was not taken")
			}
			eventually(t, "the question", func() bool { return len(c.answersNow()) == 1 })
			id := speak(t, c, "Do you mean the WEB project?")
			c.endSpeaking(t, id)
			c.barrier(t)
			r.clock.Advance(time.Second)
			if strings.Contains(tc.name, "PAST THE ECHO") {
				r.clock.Advance(2 * time.Second)
			}
			r.hear(tc.no, true)
			switch tc.then {
			case "silent":
				r.endExchange()
				eventually(t, "the notice", func() bool {
					return slices.ContainsFunc(c.contextsNow(), func(s string) bool { return strings.Contains(s, tools.KeySentence("WEB")) })
				})
			case "okay":
				// The voice answers the no, so the room hears no notice, and
				// the next call reaches the review.
				c.barrier(t)
				r.clock.Advance(500 * time.Millisecond)
				c.endSpeaking(t, speak(t, c, "Okay."))
				r.endExchange()
			}
			r.hear("Wispr, yes.", true)
			eventually(t, "the next exchange", r.exchangeOpen)
			if !c.send(fileIssueIn(r, "c2", "WEB", "The menu is cut off")) {
				t.Fatal("the call was not taken")
			}
			eventually(t, "the second answer", func() bool { return len(c.answersNow()) == 2 })
			a := c.answersNow()[1].result
			if a.Status == tools.StatusOK || len(writer.filed) != 0 {
				t.Errorf("written in WEB after the room said %q: %+v, %d filed", tc.no, a, len(writer.filed))
			}
			if tc.then != "silent" {
				reached(t, seen, tc.no, tc.speaker)
				return
			}
			if !strings.Contains(a.Output, `\"`+tools.KeySentence("WEB")+`\"`) {
				t.Errorf("a yes after the notice: %+v; want the key asked for", a)
			}
			seen.mu.Lock()
			defer seen.mu.Unlock()
			if slices.ContainsFunc(seen.lines, func(s reviewedLine) bool { return s.Words == "Wispr, yes." }) {
				t.Errorf("a yes after the notice was reviewed: %+v; want no review", seen.lines)
			}
		})
	}
}
