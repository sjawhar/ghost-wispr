package phone

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func TestPhoneFilesAndUndoesATitleOnlyIssue(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	c := tools.Call{ID: "file", Name: "file_issue", Heard: "File an issue in WORK titled Broken latch.", Args: json.RawMessage(`{"project":"WORK","title":"Broken latch"}`)}
	if r := f.Run(t.Context(), &c); r.Status != tools.StatusOK || !strings.Contains(r.Output, "WORK-7") {
		t.Fatalf("file a title-only issue: %+v", r)
	}
	if r := call(t, f, "undo", `{}`); r.Status != tools.StatusOK {
		t.Fatalf("undo the filing: %+v", r)
	}
	if got := s.took(); len(got) != 3 || got[0].Path != "/issues" || got[0].Body["spec"] != f.cfg.Signature || got[0].Body["unassigned"] != nil ||
		got[1].Path != "/comments" || got[1].Body["issue"] != "WORK-7" || got[1].Body["body"] != "Filed by mistake and taken back.\n\n"+f.cfg.Signature ||
		got[2].Method != http.MethodPatch || got[2].Path != "/issues/WORK-7" || got[2].Body["status"] != "done" {
		t.Fatalf("Dispatch took %+v, want a signed filing using the default assignee, a signed reason and closure", got)
	}
}

func TestPhoneClosesAnIssueAsTheVoiceSession(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	if err := (personWriter{f}).CloseIssue(t.Context(), "WORK-7", "Withdrawn."); err != nil {
		t.Fatalf("close the issue: %v", err)
	}
	got := s.took()
	if len(got) != 2 || got[0].Path != "/comments" || got[0].Body["issue"] != "WORK-7" || got[1].Method != http.MethodPatch || got[1].Path != "/issues/WORK-7" {
		t.Fatalf("close sent %+v, want a withdrawal comment followed by a status change", got)
	}
	const want = `{"id":"ghost-wispr-phone","kind":"session","origin":{"session_title":"(by voice)"}}`
	for _, write := range got {
		if actor, _ := json.Marshal(write.Body["actor"]); string(actor) != want {
			t.Errorf("%s actor = %s, want %s", write.Path, actor, want)
		}
	}
}

func TestPhoneSentIncludesRefusedAndUnknownWrites(t *testing.T) {
	s := newStandIn()
	s.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"issue":"WORK-1"`) {
			w.WriteHeader(http.StatusForbidden)
		} else {
			w.WriteHeader(http.StatusBadGateway)
		}
		return true
	}
	f := testFunctions(t, s)
	call(t, f, "comment", `{"issue":"WORK-1","body":"first"}`)
	call(t, f, "comment", `{"issue":"WORK-2","body":"second"}`)
	if got, want := sentStates(t, f), []string{"comment refused", "comment unknown"}; !slices.Equal(got, want) {
		t.Fatalf("sent = %q, want %q", got, want)
	}
}

func TestPhoneMakesAnUnsentWriteAfterInterruption(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	call(t, f, "inbox", `{}`)
	ctx, cancel := context.WithCancel(t.Context())
	s.beforeRead = func(path string) {
		if path == "/asks/ask-0001" {
			cancel()
		}
	}
	c := tools.Call{ID: "held", Name: "comment", Args: json.RawMessage(`{"ask":"a1","body":"Please check."}`)}
	if r := f.Run(ctx, &c); r.Status != tools.StatusOK || len(s.took()) != 1 {
		t.Fatalf("comment interrupted before its send: %+v; writes %+v", r, s.took())
	}
}

func TestPhoneReportsUnknownWhenTheRetryIsStillInFlight(t *testing.T) {
	s := newStandIn()
	keys := make(chan string, 2)
	s.fail = func(w http.ResponseWriter, r *http.Request) bool {
		keys <- r.Header.Get("Idempotency-Key")
		if len(keys) == 1 {
			w.WriteHeader(http.StatusBadGateway)
		} else {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"KEY_IN_FLIGHT"}`))
		}
		return true
	}
	r := call(t, testFunctions(t, s), "comment", `{"issue":"WORK-1","body":"Please check."}`)
	if r.Status != tools.StatusUnknown {
		t.Fatalf("retry is still in flight: %+v, want unknown", r)
	}
	if len(keys) != 2 {
		t.Fatalf("attempts = %d, want 2", len(keys))
	}
	if first, second := <-keys, <-keys; first == "" || first != second {
		t.Fatalf("attempt keys = %q, %q, want the same nonempty key", first, second)
	}
}

func TestPhoneSentNamesTheAgentWhoGotTheMessage(t *testing.T) {
	f := testFunctions(t, newStandIn())
	if r := call(t, f, "tell_agent", `{"agent":"11111111-aaaa-bbbb-cccc-000000000001","text":"Please check."}`); r.Status != tools.StatusOK {
		t.Fatalf("send: %+v", r)
	}
	var history struct {
		Writes []struct{ On, What string }
	}
	if r := call(t, f, "sent", `{}`); json.Unmarshal([]byte(r.Output), &history) != nil ||
		len(history.Writes) != 1 || history.Writes[0].On != "the agent" || history.Writes[0].What != "Please check." {
		t.Fatalf("sent = %s, want the agent's title and the caller's words", r.Output)
	}
}

func TestPhoneUndoClaimsItsTargetInRequestOrder(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	for _, body := range []string{`{"issue":"WORK-1","body":"first"}`, `{"issue":"WORK-2","body":"second"}`} {
		if r := call(t, f, "comment", body); r.Status != tools.StatusOK {
			t.Fatalf("comment: %+v", r)
		}
	}
	first := tools.Call{ID: "first", Name: "undo", Args: json.RawMessage(`{}`)}
	second := tools.Call{ID: "second", Name: "undo", Args: json.RawMessage(`{"act":"w2"}`)}
	for _, c := range []*tools.Call{&first, &second} {
		if err := f.reserve(c); err != nil {
			t.Fatal(err)
		}
	}
	if r := f.Run(t.Context(), &second); r.Status != tools.StatusRefused {
		t.Errorf("second undo: %+v, want the earlier undo to own its target", r)
	}
	if r := f.Run(t.Context(), &first); r.Status != tools.StatusOK {
		t.Errorf("first undo: %+v, want it to take back the second comment", r)
	}
	writes := s.took()
	if len(writes) != 3 || writes[2].Path != "/comments/comment-2" {
		t.Fatalf("writes: %+v, want only the second comment deleted", writes)
	}
}

func TestPhoneUndoAfterARepeatedFilingTakesBackTheIssue(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	const args = `{"project":"WORK","title":"Broken latch"}`
	if r := call(t, f, "file_issue", args); r.Status != tools.StatusOK {
		t.Fatalf("original file_issue: %+v", r)
	}
	if r := call(t, f, "file_issue", args); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "already_filed") {
		t.Fatalf("repeated file_issue: %+v", r)
	}
	if r := call(t, f, "undo", `{}`); r.Status != tools.StatusOK {
		t.Fatalf("undo after repeated filing: %+v", r)
	}
	if got := s.took(); len(got) != 3 || got[2].Method != http.MethodPatch || got[2].Path != "/issues/WORK-7" {
		t.Fatalf("writes: %+v, want one filing and its closure", got)
	}
}

func TestPhoneFilingAcceptsTheDispatchDefaultAssignee(t *testing.T) {
	s := newStandIn()
	requests := make(chan string, 4)
	s.fail = func(w http.ResponseWriter, r *http.Request) bool {
		requests <- r.URL.Path
		_, _ = w.Write([]byte(`{"key":"WORK-7","assignee":"recipient@example.test","route":null}`))
		return true
	}
	f := testFunctions(t, s)
	const args = `{"project":"WORK","title":"Broken latch"}`
	if r := call(t, f, "file_issue", args); r.Status != tools.StatusOK || !strings.Contains(r.Output, "dispatch://WORK-7") {
		t.Errorf("assigned issue result: %+v, want success and the created issue link", r)
	}
	if r := call(t, f, "file_issue", args); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "already_filed") || len(requests) != 1 {
		t.Fatalf("repeated filing: %+v, after %d requests, want one POST", r, len(requests))
	}
}

func TestPhoneNotesWhenUndoWasRefused(t *testing.T) {
	s := newStandIn()
	s.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodDelete {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	f := testFunctions(t, s)
	call(t, f, "comment", `{"issue":"WORK-1","body":"first"}`)
	var notes []Note
	stop := f.Listen(func(n *Note) bool { notes = append(notes, *n); return true })
	defer stop()
	count := len(notes)
	if r := call(t, f, "undo", `{}`); r.Status != tools.StatusRefused || len(notes) != count+1 || notes[count].Kind != "failed" {
		t.Fatalf("undo: %+v, notes %+v, want a failure note", r, notes[count:])
	}
}

func TestPhoneRetriedUndoUsesTheOriginalWithdrawalKey(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	const recipient = "11111111-aaaa-bbbb-cccc-000000000001"
	if r := call(t, f, "tell_agent", `{"agent":"`+recipient+`","text":"Please check."}`); r.Status != tools.StatusOK {
		t.Fatalf("send: %+v", r)
	}
	keys := make(chan string, 4)
	s.mu.Lock()
	s.fail = func(w http.ResponseWriter, r *http.Request) bool {
		keys <- r.Header.Get("Idempotency-Key")
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	s.mu.Unlock()
	for range 2 {
		if r := call(t, f, "undo", `{}`); r.Status != tools.StatusUnknown {
			t.Fatalf("undo without receipt: %+v, want unknown", r)
		}
	}
	close(keys)
	var used []string
	for key := range keys {
		used = append(used, key)
	}
	if len(used) != 4 || used[0] == "" || len(slices.Compact(slices.Clone(used))) != 1 {
		t.Fatalf("two undos of the same message used keys %q, want one key for all four tries", used)
	}
}

func TestPhoneCanConfirmAProjectAfterReconnecting(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	review := func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
		if q.Asked != "" && strings.EqualFold(q.Answer, "Yes.") {
			return tools.ProjectNamed, nil
		}
		return tools.ProjectUnsure, nil
	}
	f.set = tools.New(&tools.Config{Writer: personWriter{f}, Store: &tools.MemoryStore{}, NamesProject: review, KeepWrites: true})
	start := func(id string, seed voice.Seed) (*fakeConv, *Call) {
		c := &fakeConv{events: make(chan voice.TalkEvent, 16), answers: make(map[string]tools.Result)}
		p, err := StartCall(t.Context(), &CallConfig{Voice: &fakeVoice{conv: c}, Functions: f, Audit: f.cfg.Audit, Seed: seed,
			Send: func(bool, []byte) error { return nil }, SessionID: id, Logf: t.Logf})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return c, p
	}
	const args = `{"project":"WORK","title":"Broken latch"}`
	first, p := start("first", voice.Seed{})
	first.hear("Good morning.")
	first.hear("I have an issue with the latch.")
	first.hear("File it under work.")
	first.call("file", "file_issue", args)
	if r := first.answer(t, "file"); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "Do you mean") {
		t.Fatalf("before reconnect: %+v", r)
	}
	p.Close()
	second, _ := start("second", voice.Seed{Turns: []voice.SeedTurn{{Role: "user", Text: "File it under work."}}})
	second.hear("Yes.")
	second.call("file", "file_issue", args)
	if r := second.answer(t, "file"); r.Status != tools.StatusOK || len(s.took()) != 1 {
		t.Fatalf("answer after reconnect: %+v, writes %+v", r, s.took())
	}
}

func TestPhoneReviewsTheProjectAcrossCallerTurns(t *testing.T) {
	for _, tc := range []struct {
		name, order string
		beforeTitle func(*testing.T, *fakeConv)
		want        tools.Status
	}{
		{name: "project in the first turn", order: "File an issue in the WORK project.", want: tools.StatusOK},
		{name: "project never named", order: "File an issue.", want: tools.StatusRefused},
		{name: "a successful write ends the earlier order", order: "File an issue in the WORK project.", want: tools.StatusRefused,
			beforeTitle: func(t *testing.T, c *fakeConv) {
				c.call("comment", "comment", `{"issue":"WORK-1","body":"Update the note."}`)
				if r := c.answer(t, "comment"); r.Status != tools.StatusOK {
					t.Fatalf("comment before the title: %+v", r)
				}
			}},
		{name: "project outside the ten-turn window", order: "File an issue in the WORK project.", want: tools.StatusRefused,
			beforeTitle: func(_ *testing.T, c *fakeConv) {
				for range 9 {
					c.hear("The latch is loose.")
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStandIn()
			f := testFunctions(t, s)
			f.set = tools.New(&tools.Config{Writer: personWriter{f}, Store: &tools.MemoryStore{}, KeepWrites: true,
				NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
					if q.Chosen == "WORK" && strings.Contains(q.Room, "in the WORK project") && strings.Contains(q.Room, "The title is broken latch.") {
						return tools.ProjectNamed, nil
					}
					return tools.ProjectNotNamed, nil
				}})
			c, _ := testCall(t, f)
			c.hear(tc.order)
			if tc.beforeTitle != nil {
				tc.beforeTitle(t, c)
			}
			c.hear("The title is broken latch.")
			c.call("file", "file_issue", `{"project":"WORK","title":"Broken latch"}`)
			r := c.answer(t, "file")
			if r.Status != tc.want || tc.want == tools.StatusRefused && !strings.Contains(r.Output, "which project") {
				t.Errorf("filing = %+v, want %s", r, tc.want)
			}
			var filed bool
			for _, write := range s.took() {
				filed = filed || write.Path == "/issues"
			}
			if filed != (tc.want == tools.StatusOK) {
				t.Errorf("Dispatch reached for filing = %t, after result %+v", filed, r)
			}
		})
	}
}

func TestPhoneFilingReviewKeepsTheProjectAfterReconnecting(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	const order = "File an issue in the WORK project."
	const title = "The title is broken latch."
	f.set = tools.New(&tools.Config{Writer: personWriter{f}, Store: &tools.MemoryStore{}, KeepWrites: true,
		NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			if strings.Contains(q.Room, order) && strings.Contains(q.Room, title) {
				return tools.ProjectNamed, nil
			}
			return tools.ProjectNotNamed, nil
		}})
	first, p := testCall(t, f)
	first.hear(order)
	first.call("read", "inbox", `{}`)
	if r := first.answer(t, "read"); r.Status != tools.StatusOK {
		t.Fatalf("inbox before reconnect: %+v", r)
	}
	p.Close()
	second := &fakeConv{events: make(chan voice.TalkEvent, 16), answers: make(map[string]tools.Result)}
	resumed, err := StartCall(t.Context(), &CallConfig{Voice: &fakeVoice{conv: second}, Functions: f, Audit: f.cfg.Audit,
		Seed: voice.Seed{Turns: []voice.SeedTurn{{Role: "user", Text: order}}},
		Send: func(bool, []byte) error { return nil }, SessionID: "reconnected", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(resumed.Close)
	second.hear(title)
	second.call("file", "file_issue", `{"project":"WORK","title":"Broken latch"}`)
	if r := second.answer(t, "file"); r.Status != tools.StatusOK || len(s.took()) != 1 {
		t.Fatalf("file after reconnect: %+v, writes: %+v", r, s.took())
	}
}

func TestPhoneReconnectDoesNotReviveAnExpiredProjectQuestion(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	const order = "File it under work."
	const args = `{"project":"WORK","title":"Broken latch"}`
	f.set = tools.New(&tools.Config{Writer: personWriter{f}, Store: &tools.MemoryStore{}, KeepWrites: true,
		NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			if q.Asked != "" && q.Answer == "Yes." {
				return tools.ProjectNamed, nil
			}
			if q.Room == order {
				return tools.ProjectUnsure, nil
			}
			return tools.ProjectNotNamed, nil
		}})
	first, p := testCall(t, f)
	first.hear(order)
	first.call("file", "file_issue", args)
	if r := first.answer(t, "file"); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "Do you mean") {
		t.Fatalf("first filing should ask a project question: %+v", r)
	}
	first.hear("What is in the inbox?")
	first.hear("Read the first item.")
	first.call("read", "inbox", `{}`)
	if r := first.answer(t, "read"); r.Status != tools.StatusOK {
		t.Fatalf("read before reconnect: %+v", r)
	}
	p.Close()
	second := &fakeConv{events: make(chan voice.TalkEvent, 16), answers: make(map[string]tools.Result)}
	resumed, err := StartCall(t.Context(), &CallConfig{Voice: &fakeVoice{conv: second}, Functions: f, Audit: f.cfg.Audit,
		Seed: voice.Seed{Turns: []voice.SeedTurn{{Role: "user", Text: "Read the first item."}}},
		Send: func(bool, []byte) error { return nil }, SessionID: "reconnected", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(resumed.Close)
	second.hear("Yes.")
	second.call("confirmed", "file_issue", args)
	if r := second.answer(t, "confirmed"); r.Status != tools.StatusRefused || len(s.took()) != 0 {
		t.Fatalf("expired question after reconnect: %+v, writes: %+v", r, s.took())
	}
}

func TestPhoneWriteEndsReviewContextBeforeSendingTheNote(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	f.set = tools.New(&tools.Config{Writer: personWriter{f}, Store: &tools.MemoryStore{}, KeepWrites: true,
		NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			if strings.Contains(q.Room, "the WORK project") {
				return tools.ProjectNamed, nil
			}
			return tools.ProjectNotNamed, nil
		}})
	started, release := make(chan struct{}), make(chan struct{}, 1)
	defer close(release)
	c, _ := testCallPage(t, f, func(text bool, data []byte) error {
		var message pageMessage
		if text && json.Unmarshal(data, &message) == nil && message.Note != nil && strings.HasPrefix(message.Note.Text, "commented:") {
			close(started)
			<-release
		}
		return nil
	})
	c.hear("File an issue in the WORK project.")
	c.call("comment", "comment", `{"issue":"WORK-1","body":"Update the note."}`)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the comment never reached note delivery")
	}
	c.hear("The title is broken latch.")
	c.call("file", "file_issue", `{"project":"WORK","title":"Broken latch"}`)
	if r := c.answer(t, "file"); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "which project") {
		t.Fatalf("filing while the comment note is blocked: %+v", r)
	}
	if got := s.took(); len(got) != 1 || got[0].Path != "/comments" || got[0].Body["issue"] != "WORK-1" {
		t.Fatalf("writes = %+v, want only the comment", got)
	}
	release <- struct{}{}
	if r := c.answer(t, "comment"); r.Status != tools.StatusOK {
		t.Fatalf("comment after releasing its note: %+v", r)
	}
}

func TestPhoneProjectAnswerReviewUsesTheSameTurnWindow(t *testing.T) {
	for _, interveningWrite := range []bool{false, true} {
		name := "old turns fall out when the answer arrives"
		if interveningWrite {
			name = "a successful write clears the earlier turns"
		}
		t.Run(name, func(t *testing.T) {
			f := testFunctions(t, newStandIn())
			questions := make(chan tools.ProjectQuestion, 1)
			f.set = tools.New(&tools.Config{Writer: personWriter{f}, Store: &tools.MemoryStore{}, KeepWrites: true,
				NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
					if q.Asked != "" {
						questions <- *q
						return tools.ProjectNamed, nil
					}
					return tools.ProjectUnsure, nil
				}})
			c, _ := testCall(t, f)
			c.hear("The oldest turn.")
			for range 8 {
				c.hear("The latch is loose.")
			}
			c.hear("File it under work.")
			const args = `{"project":"WORK","title":"Broken latch"}`
			c.call("file", "file_issue", args)
			if r := c.answer(t, "file"); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "Do you mean") {
				t.Fatalf("first filing: %+v", r)
			}
			if interveningWrite {
				c.call("comment", "comment", `{"issue":"WORK-1","body":"Update the note."}`)
				if r := c.answer(t, "comment"); r.Status != tools.StatusOK {
					t.Fatalf("intervening comment: %+v", r)
				}
			}
			c.hear("Yes.")
			c.call("confirmed", "file_issue", args)
			if r := c.answer(t, "confirmed"); r.Status != tools.StatusOK || len(questions) != 1 {
				t.Fatalf("confirmation = %+v, reviews of answer = %d", r, len(questions))
			}
			want := strings.Repeat("The latch is loose.\n", 8) + "File it under work."
			if interveningWrite {
				want = ""
			}
			if q := <-questions; q.Room != want || q.Answer != "Yes." {
				t.Fatalf("review = %+v, want room %q and answer Yes.", q, want)
			}
		})
	}
}

func TestPhoneProjectAmbiguityUsesAnExplicitFilingOrder(t *testing.T) {
	for _, tc := range []struct {
		order string
		want  tools.Status
	}{
		{"File an issue in Gardens called Broken latch.", tools.StatusOK},
		{"File an issue in Garden or Gardens called Broken latch.", tools.StatusRefused},
	} {
		t.Run(tc.order, func(t *testing.T) {
			s := newStandIn()
			f := testFunctions(t, s)
			f.set = tools.New(&tools.Config{Writer: personWriter{f}, Store: &tools.MemoryStore{}, KeepWrites: true,
				ProjectKeys: func() []string { return []string{"GARDEN", "GARDENS"} },
				NamesProject: func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
					if q.Chosen == "GARDENS" && strings.Contains(q.Room, tc.order) {
						return tools.ProjectNamed, nil
					}
					return tools.ProjectNotNamed, nil
				}})
			c, _ := testCall(t, f)
			c.hear("What is new in Garden?")
			c.call("read", "inbox", `{}`)
			if r := c.answer(t, "read"); r.Status != tools.StatusOK {
				t.Fatalf("read before filing: %+v", r)
			}
			c.hear(tc.order)
			c.call("file", "file_issue", `{"project":"GARDENS","title":"Broken latch"}`)
			if r := c.answer(t, "file"); r.Status != tc.want {
				t.Fatalf("filing = %+v, want %s", r, tc.want)
			}
			if wrote := len(s.took()) == 1; wrote != (tc.want == tools.StatusOK) {
				t.Fatalf("Dispatch writes = %+v after %s filing", s.took(), tc.want)
			}
		})
	}
}

func TestPhoneFailedUndoNoteShowsTheOriginalTarget(t *testing.T) {
	s := newStandIn()
	s.fail = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	}
	f := testFunctions(t, s)
	if r := call(t, f, "comment", `{"issue":"WORK-1","body":"Update the note."}`); r.Status != tools.StatusOK {
		t.Fatalf("original comment: %+v", r)
	}
	notes := make(chan *Note, 2)
	stop := f.Listen(func(n *Note) bool { notes <- n; return true })
	defer stop()
	if len(notes) != 1 {
		t.Fatalf("original comment notes = %d, want one", len(notes))
	}
	if first := <-notes; first.Title != "WORK-1" || first.Kind != "sent" {
		t.Fatalf("original comment note: %+v", first)
	}
	if r := call(t, f, "undo", `{}`); r.Status != tools.StatusRefused || len(notes) != 1 {
		t.Fatalf("undo = %+v, notes = %d, want a refusal note", r, len(notes))
	}
	if note := <-notes; note.Title != "WORK-1" || note.Kind != "failed" {
		t.Fatalf("note = %+v, want the original issue", note)
	}
}

func TestPhoneSentShowsTargetsAndAlreadyFiledIssues(t *testing.T) {
	f := testFunctions(t, newStandIn())
	call(t, f, "comment", `{"issue":"WORK-1","body":"Update the note."}`)
	call(t, f, "undo", `{}`)
	const filing = `{"project":"WORK","title":"Broken latch"}`
	call(t, f, "file_issue", filing)
	call(t, f, "file_issue", filing)
	var history struct {
		Writes []struct{ On, State, Link string }
	}
	r := call(t, f, "sent", `{}`)
	if err := json.Unmarshal([]byte(r.Output), &history); err != nil || len(history.Writes) != 4 {
		t.Fatalf("sent = %s, want four rows: %v", r.Output, err)
	}
	if undo := history.Writes[1]; undo.On != "WORK-1" || undo.State != "done" {
		t.Errorf("undo row = %+v, want the issue it changed", undo)
	}
	if repeat := history.Writes[3]; repeat.On != "WORK-7" || repeat.State != "already filed" || repeat.Link != "dispatch://WORK-7" {
		t.Errorf("repeated filing row = %+v, want the issue that already exists", repeat)
	}
}

func TestPhoneFilingInAnotherProjectKeepsItsReceipt(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	if r := call(t, f, "file_issue", `{"project":"WORK","title":"Broken latch"}`); r.Status != tools.StatusOK {
		t.Fatalf("first filing: %+v", r)
	}
	r := call(t, f, "file_issue", `{"project":"SHOP","title":"Broken latch"}`)
	var receipt struct {
		Done               bool
		Issue, Title, Link string
		Also               string `json:"also_filed"`
	}
	if err := json.Unmarshal([]byte(r.Output), &receipt); err != nil || r.Status != tools.StatusOK ||
		!receipt.Done || receipt.Issue != "SHOP-7" || receipt.Title != "Broken latch" ||
		receipt.Link != "dispatch://SHOP-7" || !strings.Contains(receipt.Also, "WORK-7") {
		t.Fatalf("second filing = %+v, want its receipt and the existing issue: %v", r, err)
	}
}

func TestPhoneDispatchAPICannotFileAnIssue(t *testing.T) {
	for _, route := range []string{"/api/v2/issues", "/api/v2/issues?from=phone", "/api/v2/i%73sues", "/api/v2//issues/", "/api/v2/issues#x", "/api/v1/issues"} {
		t.Run(route, func(t *testing.T) {
			s := newStandIn()
			f := testFunctions(t, s)
			args, err := json.Marshal(map[string]string{"method": "post", "path": route, "body": `{"project":"WORK","title":"Broken latch"}`})
			if err != nil {
				t.Fatal(err)
			}
			r := call(t, f, "dispatch_api", string(args))
			if r.Status != tools.StatusRefused || !strings.Contains(r.Output, "file_issue") || len(s.took()) != 0 {
				t.Fatalf("generic filing = %+v, writes = %+v, want a refusal directing the voice to file_issue", r, s.took())
			}
		})
	}
}

func TestPhoneFailedMessageNoteDoesNotShowASessionID(t *testing.T) {
	s := newStandIn()
	s.fail = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	f := testFunctions(t, s)
	notes := make(chan *Note, 1)
	stop := f.Listen(func(n *Note) bool { notes <- n; return true })
	defer stop()
	r := call(t, f, "tell_agent", `{"agent":"11111111-aaaa-bbbb-cccc-000000000001","text":"Check the result."}`)
	if r.Status != tools.StatusRefused || len(notes) != 1 {
		t.Fatalf("message = %+v, notes = %d, want one failure note", r, len(notes))
	}
	if note := <-notes; note.Title != "the agent" || note.Kind != "failed" {
		t.Fatalf("note = %+v, want a plain recipient label", note)
	}
}

func TestPhoneFilingDeclarationSpeaksToTheCaller(t *testing.T) {
	for _, fn := range testFunctions(t, newStandIn()).Functions() {
		if fn.Name == "file_issue" {
			if strings.Contains(fn.Description, "the room") || !strings.Contains(fn.Description, "caller") ||
				strings.Contains(string(fn.Parameters), `"requester"`) {
				t.Fatalf("phone filing declaration = %+v", fn)
			}
			return
		}
	}
	t.Fatal("file_issue was not declared")
}
