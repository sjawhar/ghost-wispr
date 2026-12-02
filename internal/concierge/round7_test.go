package concierge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// askHolder is the model's rounds that find ABC-12's holder and ask agent-7,
// then say fact.
func askHolder(fact string) [][]*genai.GenerateContentResponse {
	return [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "issue_agents", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(call("c2", "ask_agent", map[string]any{"session": "agent-7", "question": "is the tap merged", "issue_key": "ABC-12"}, ""))},
		{chunk(text(fact))},
	}
}

// TestASlowSearchIsNoOutage (R6, R10): Dispatch's full search took 12 to 15
// s on 2026-11-30, so a search past a read's bound is slow, not out of
// reach. One within its own bound is used; one past it, beside a keyword
// search that found nothing, is no outage.
func TestASlowSearchIsNoOutage(t *testing.T) {
	if keywordBound != 5*time.Second || searchBound != 20*time.Second {
		t.Fatalf("bounds = %v and %v, want 5 s and 20 s", keywordBound, searchBound)
	}
	r := newRig(t)
	r.concierge.callBound, r.concierge.searchBound = 100*time.Millisecond, 600*time.Millisecond
	heldIssue(r, "session", false)
	r.records.hits = []dispatch.SearchHit{{Kind: "issue", IssueKey: "ABC-12", Title: "Realtime voice", Score: 0.9}}
	r.records.searchDelay = 300 * time.Millisecond
	result := r.run(t, "search_issues", map[string]string{"query": "realtime voice"})
	if issues, _ := result["issues"].([]any); len(issues) != 1 || result["by"] != nil || outOfReach(result) {
		t.Fatalf("a search slower than a read's bound = %v; want the full search's issue", result)
	}

	r = newRig(t)
	r.concierge.callBound, r.concierge.searchBound = 100*time.Millisecond, 300*time.Millisecond
	heldIssue(r, "session", false)
	r.records.searchDelay = time.Hour
	if result := r.run(t, "search_issues", map[string]string{"query": "realtime voice"}); result["error"] != nil || outOfReach(result) {
		t.Fatalf("a search past its bound = %v; want no outage", result)
	}
}

// TestBothSearchesHungIsSlowNotAnOutage (R6, R10): the keyword search
// answers in about 0.2 to 1.0 s; when it and the full search both run past
// their bound, the search is slow, not out of reach: the model is told that
// the search found nothing in its time, and no error sound plays. Only a
// failure of Dispatch itself (refused, not reached, server fault) triggers
// the error sound.
func TestBothSearchesHungIsSlowNotAnOutage(t *testing.T) {
	r := newRig(t)
	r.concierge.keywordBound, r.concierge.searchBound = 200*time.Millisecond, 200*time.Millisecond
	heldIssue(r, "session", false)
	r.records.kwDelay, r.records.searchDelay = time.Hour, time.Hour
	if result := r.run(t, "search_issues", map[string]string{"query": "realtime voice"}); result["note"] != searchIsSlow || outOfReach(result) {
		t.Fatalf("search_issues = %v; want %q and no outage", result, searchIsSlow)
	}
}

// TestAHungEnvoyOrDispatchEndsAtItsBound (R6, R10): an Envoy lookup or a
// Dispatch read that takes the connection and never answers ends at its own
// bound, well inside the answer's: the model is told it cannot reach it, its
// answer is spoken, and the error wraps voice.ErrUnreachable.
func TestAHungEnvoyOrDispatchEndsAtItsBound(t *testing.T) {
	if lookupBound != 2*time.Second || callBound != 3*time.Second {
		t.Fatalf("bounds = %v and %v, want 2 s and 3 s", lookupBound, callBound)
	}
	r := newRig(t)
	r.concierge.lookupBound = 200 * time.Millisecond
	heldIssue(r, "session", false)
	r.agents.lookupHang = true
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "issue_agents", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(text("ABC-12: PR 80 is in review. I cannot reach the agents yet."))},
	}
	var spoken []said
	start := time.Now()
	err := r.concierge.Answer(context.Background(), &r.exchange, "what is happening with ABC-12", recorder(&spoken))
	if took := time.Since(start); took > 1500*time.Millisecond || !errors.Is(err, voice.ErrUnreachable) {
		t.Fatalf("a hung Envoy: Answer = %v after %v, want voice.ErrUnreachable at the 200 ms bound", err, took)
	}
	if !slices.Contains(spoken, said{"ABC-12: PR 80 is in review.", voice.Fact}) {
		t.Fatalf("a hung Envoy: spoken = %+v, want the fact", spoken)
	}

	r = newRig(t)
	r.concierge.callBound = 200 * time.Millisecond
	heldIssue(r, "none", false)
	r.records.block = make(chan struct{})
	defer close(r.records.block)
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "read_issue", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(text(cannotReachDispatch))},
	}
	spoken = nil
	start = time.Now()
	err = r.concierge.Answer(context.Background(), &r.exchange, "what is happening with ABC-12", recorder(&spoken))
	if took := time.Since(start); took > 1500*time.Millisecond || !errors.Is(err, voice.ErrUnreachable) {
		t.Fatalf("a hung Dispatch: Answer = %v after %v, want voice.ErrUnreachable at the 200 ms bound", err, took)
	}
	if len(spoken) == 0 || spoken[0].text != cannotReachDispatch {
		t.Fatalf("a hung Dispatch: spoken = %+v, want %q", spoken, cannotReachDispatch)
	}
}

// TestARefusedQuestionIsNoOutage (R10): Envoy that answers and refuses the
// question is reachable: the model is told the question was refused, and the
// answer carries no error, so no error sound plays.
func TestARefusedQuestionIsNoOutage(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "session", false)
	r.agents.sendErr = &envoy.ListenerError{Path: "/v1/messages/send", Status: 403, Message: "refused"}
	r.model.turns = askHolder("ABC-12: PR 80 is in review.")
	answerTurn(t, r, "ask the agent on ABC-12 whether the tap is merged")
	if last := contentsOf(r.model.requests[len(r.model.requests)-1]); !strings.Contains(last, questionRefused) {
		t.Fatalf("the model was not told %q:\n%s", questionRefused, last)
	}
}

// contentsOf is every function response of a model request, as JSON-ish
// text.
func contentsOf(contents []*genai.Content) string {
	var b strings.Builder
	for _, c := range contents {
		for _, p := range c.Parts {
			if p.FunctionResponse != nil {
				for key, value := range p.FunctionResponse.Response {
					b.WriteString(key)
					b.WriteString("=")
					if s, ok := value.(string); ok {
						b.WriteString(s)
					}
					b.WriteString("\n")
				}
			}
		}
	}
	return b.String()
}

// TestAnEnvoyFaultIsAnOutage (R10): Envoy that answers a send with a server
// fault is out of service: the error sound plays. A refusal (4xx) is not.
func TestAnEnvoyFaultIsAnOutage(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "session", false)
	r.agents.sendErr = &envoy.ListenerError{Path: "/v1/messages/send", Status: 503, Message: "bus unanswered"}
	r.model.turns = askHolder("ABC-12: PR 80 is in review.")
	var spoken []said
	err := r.concierge.Answer(context.Background(), &r.exchange, "ask the agent on ABC-12 whether the tap is merged", recorder(&spoken))
	if !errors.Is(err, voice.ErrUnreachable) {
		t.Fatalf("Answer on Envoy's 503 = %v, want voice.ErrUnreachable", err)
	}
}

// TestAFastAnswerChecksANameAfterAnAbbreviation (R8): a fast answer's
// sentences are cut where earCheck cuts them, so a name after "e.g." is
// checked like any other.
func TestAFastAnswerChecksANameAfterAnAbbreviation(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "none", false)
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(text("ABC-12 is in review, e.g. Alex saw it."))},
		{chunk(text("ABC-12: PR 80 is in review."))},
	}
	spoken := answerTurn(t, r, "what is happening with ABC-12")
	for _, s := range spoken {
		if strings.Contains(s.text, "Alex") {
			t.Fatalf("a name the record does not hold was spoken after an abbreviation: %q", s.text)
		}
	}
	if !slices.Contains(spoken, said{"ABC-12: PR 80 is in review.", voice.Fact}) {
		t.Fatalf("control: spoken = %+v, want the retry's fact", spoken)
	}
}

// TestEarCheckReadsHyphensYearsAndTimes (R8): "three-hour" is a figure; a
// unit after a unit starts a new figure ("seven, eight" is 7 and 8); a year
// and a time said in words are held by their digits.
func TestEarCheckReadsHyphensYearsAndTimes(t *testing.T) {
	const source = "A 4-hour outage at 5:30 in 2026, over two-week sprints; rows 7, 8 failed."
	for _, c := range []struct {
		text  string
		fails bool
	}{
		{"It was a three-hour outage.", true},
		{"It was a four-hour outage.", false},
		{"It started at five thirty.", false},
		{"It was in twenty twenty-six.", false},
		{"Rows seven, eight failed.", false},
		{"It ran over two week sprints.", false},
	} {
		if reason := earCheck(c.text, source, ""); (reason != "") != c.fails {
			t.Errorf("earCheck(%q) = %q, want failing %v", c.text, reason, c.fails)
		}
	}
}

// TestARewriteIsToldTheKeyAndKeepsTheForm (R8 as written): the rewrite is
// told the question's key, and the spoken text, key included, has R8's form:
// a 20-word rewrite that the key would push to 21 words is written again.
func TestARewriteIsToldTheKeyAndKeepsTheForm(t *testing.T) {
	r := newRig(t)
	twenty := "The " + strings.Repeat("tap ", 18) + "merged."
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text(twenty))}, {chunk(text("ABC-12: the tap merged."))}}
	spoken := r.concierge.forEar(context.Background(), "The tap merged.", "ABC-12")
	if spoken != "ABC-12: the tap merged." || earForm(spoken) != "" {
		t.Fatalf("spoken = %q (form %q), want the second rewrite", spoken, earForm(spoken))
	}
	if !strings.Contains(r.model.requests[0][0].Parts[0].Text, "ABC-12") {
		t.Fatalf("the rewrite was not told the question's key")
	}
}

// TestAFailedSayKeepsTheOutage (R10): when Dispatch is out of reach and the
// voice fails to say so, Answer's error still wraps voice.ErrUnreachable.
func TestAFailedSayKeepsTheOutage(t *testing.T) {
	r := newRig(t)
	r.records.err = dispatch.ErrUnreachable
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "read_issue", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(text(cannotReachDispatch))},
	}
	failing := func(context.Context, string, voice.SayMode) error { return errors.New("voice: session failed") }
	if err := r.concierge.Answer(context.Background(), &r.exchange, "what about ABC-12", failing); !errors.Is(err, voice.ErrUnreachable) {
		t.Fatalf("Answer = %v, want it to wrap voice.ErrUnreachable", err)
	}
}

// TestAReplaceLogsAReplace: the notice for a replaced question logs that it
// was replaced, not cancelled.
func TestAReplaceLogsAReplace(t *testing.T) {
	r := newRig(t)
	logs := r.captureLogs()
	r.name(t, "agent-7")
	r.run(t, "ask_agent", map[string]string{"session": "agent-7", "question": "is the tap merged"})
	r.run(t, "ask_agent", map[string]string{"session": "agent-7", "question": "who reviews it"})
	if !strings.Contains(logs.String(), `msg="concierge told an agent its question was replaced"`) {
		t.Fatalf("the log lacks the replace line:\n%s", logs)
	}
}

// TestAHungProjectListBlocksNoAnswer (R10): the read of Dispatch's projects
// ends at a read's bound, and no answer waits for it: with an older list
// kept, the key is read from it, and a read of the record that hangs ends at
// its own bound, with the error sound, well inside the answer's.
func TestAHungProjectListBlocksNoAnswer(t *testing.T) {
	r := newRig(t)
	r.concierge.callBound = 200 * time.Millisecond
	heldIssue(r, "none", false)
	r.records.mu.Lock()
	r.records.projectsBlock = make(chan struct{})
	r.records.block = make(chan struct{})
	r.records.mu.Unlock()
	r.concierge.mu.Lock()
	r.concierge.projectsRead = time.Time{}
	r.concierge.mu.Unlock()
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "read_issue", map[string]any{"key": "ABC-12"}, ""))},
		{chunk(text(cannotReachDispatch))},
	}
	var spoken []said
	start := time.Now()
	err := r.concierge.Answer(context.Background(), &r.exchange, "what about ABC-12", recorder(&spoken))
	took := time.Since(start)
	close(r.records.projectsBlock)
	close(r.records.block)
	if took > 1500*time.Millisecond || !errors.Is(err, voice.ErrUnreachable) {
		t.Fatalf("Answer = %v after %v, want voice.ErrUnreachable within the bounds", err, took)
	}
	if !slices.Contains(r.records.calls(), "ABC-12") || len(spoken) == 0 || spoken[len(spoken)-1].text != cannotReachDispatch {
		t.Fatalf("read %q, spoken = %+v; want ABC-12 read from the older list and %q", r.records.calls(), spoken, cannotReachDispatch)
	}
}

// TestEarCheckReadsClockTimesAndListsOfTeens (R8): "ten thirty" is 10:30,
// and "twelve, thirteen" is 12 and 13, not the years 1030 and 1213.
func TestEarCheckReadsClockTimesAndListsOfTeens(t *testing.T) {
	const source = "It starts at 10:30 and 11:15; rows 12, 13 failed in 2026."
	for _, c := range []struct {
		text  string
		fails bool
	}{
		{"It starts at ten thirty.", false},
		{"It starts at eleven fifteen.", false},
		{"Rows twelve, thirteen failed.", false},
		{"It failed in twenty twenty-six.", false},
		{"It starts at ten forty.", true},
	} {
		if reason := earCheck(c.text, source, ""); (reason != "") != c.fails {
			t.Errorf("earCheck(%q) = %q, want failing %v", c.text, reason, c.fails)
		}
	}
	if earForm("It runs on Node.js and Next.js.") != "" {
		t.Error("a product name read as a file name")
	}
}

// TestADocumentIsNamedForTheEar (R8): an event names a document without its
// file extension, so the model never says "spec.md".
func TestADocumentIsNamedForTheEar(t *testing.T) {
	if got := eventText([]byte(`{"name":"spec.md"}`)); got != "spec" {
		t.Fatalf("eventText = %q, want spec", got)
	}
	if got := eventText([]byte(`{"name":"Node.js notes"}`)); got != "Node.js notes" {
		t.Fatalf("eventText = %q, want a name with no file extension kept", got)
	}
}

// TestARetryRepeatsNoSentence (R6): when a sentence fails R8's check and the
// model writes again, a sentence the room already heard is not said twice.
func TestARetryRepeatsNoSentence(t *testing.T) {
	r := newRig(t)
	heldIssue(r, "none", false)
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(text("ABC-12 is in review. It went to Alex."))},
		{chunk(text("ABC-12 is in review. PR 80 is in review."))},
	}
	times := 0
	spoken := answerTurn(t, r, "what is happening with ABC-12")
	for _, s := range spoken {
		if s.text == "ABC-12 is in review." {
			times++
		}
	}
	if times != 1 || !slices.Contains(spoken, said{"PR 80 is in review.", voice.Fact}) {
		t.Fatalf("spoken %+v: a sentence was said %d times, want once, and the retry's new sentence", spoken, times)
	}
}

// TestARetriedQuestionKeepsItsFirstTime (R7): a question sent again after a
// send Envoy did not confirm keeps the time it was first asked, which the
// stored question and the request to reply again both name.
func TestARetriedQuestionKeepsItsFirstTime(t *testing.T) {
	r := newRig(t)
	clock := testNow
	r.concierge.now = func() time.Time { return clock }
	r.name(t, "agent-7")
	ask := map[string]string{"session": "agent-7", "question": "is the tap merged"}
	r.agents.landedErr = errors.New("envoy: context deadline exceeded")
	r.run(t, "ask_agent", ask)
	r.agents.landedErr = nil
	clock = clock.Add(3 * time.Second)
	result := r.run(t, "ask_agent", ask)
	taskID, _ := result["task_id"].(string)
	task, err := r.store.VoiceTask(taskID)
	if err != nil || !task.AskedAt.Equal(testNow) {
		t.Fatalf("the retried task = %+v, %v; want it asked at %v", task, err, testNow)
	}
}

// TestTheQuestionsOwnWordsAreNoInvention (R6, R8; run 8g): a name the asker
// said, such as Deepgram's "SliceOne", is no name the model invented when
// the fast answer says it back.
func TestTheQuestionsOwnWordsAreNoInvention(t *testing.T) {
	const turn = "please ask the agent who holds the issue about real time spoken conversation when SliceOne will be ready to try"
	if reason := earCheckAsked("The record does not say when SliceOne will be ready to try.", "INFRA-4592 is in progress.", turn, ""); reason != "" {
		t.Fatalf("a name from the question was refused: %q", reason)
	}
	if earCheckAsked("It says Blake will try SliceOne.", "INFRA-4592 is in progress.", turn, "") == "" {
		t.Fatal("control: a name neither the record nor the question holds passed")
	}
	r := newRig(t)
	heldIssue(r, "session", false)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12: The record does not say when SliceOne will be ready to try."))}}
	spoken := answerTurn(t, r, "please ask the agent on ABC-12 when SliceOne will be ready to try")
	if len(spoken) == 0 || spoken[0].text != "ABC-12: The record does not say when SliceOne will be ready to try." {
		t.Fatalf("spoken = %+v, want the keyed sentence that says the question's name back", spoken)
	}
}

// TestAStoppedProjectReadMarksNothingDown (R10): a read of the projects that
// a stop ended is no failure of Dispatch's.
func TestAStoppedProjectReadMarksNothingDown(t *testing.T) {
	r := newRig(t)
	r.records.mu.Lock()
	r.records.projectsBlock = make(chan struct{})
	r.records.mu.Unlock()
	defer close(r.records.projectsBlock)
	r.concierge.mu.Lock()
	r.concierge.projectsBusy = true
	readBefore := r.concierge.projectsRead
	r.concierge.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.concierge.readProjects(ctx)
	r.concierge.mu.Lock()
	down := r.concierge.projectsDown
	r.concierge.mu.Unlock()
	if down {
		t.Fatal("a stopped read marked the projects down")
	}
	r.concierge.mu.Lock()
	readAfter := r.concierge.projectsRead
	r.concierge.mu.Unlock()
	if !readAfter.Equal(readBefore) {
		t.Fatalf("a stopped read set the next read's time from %v to %v", readBefore, readAfter)
	}
}

// TestAnAskNamedBeforeTheSessionExistedGoesOut (R7; PR #89's review,
// finding 4): issue_agents run in an exchange heard before the recording
// session existed keeps Dispatch's judgment of the holder with no session
// id; the answer, with the id, takes it, and the record read ahead then is
// the answer's. Envoy calls the holder gone, as for a Legion session that
// restarts, so only that judgment sends the question. Exactly one question
// goes either way.
func TestAnAskNamedBeforeTheSessionExistedGoesOut(t *testing.T) {
	const turn = "ask the agent on ABC-12 whether the tap is merged"
	for _, early := range []bool{false, true} {
		r := newRig(t)
		heldIssue(r, "session", false)
		judgedLiveByDispatchAlone(r)
		x := r.exchange
		if early {
			x.SessionID = ""
		}
		r.concierge.Heard(context.Background(), &x, turn)
		eventually(t, "the read-ahead of ABC-12", func() bool { return slices.Contains(r.records.calls(), "ABC-12") })
		// issue_agents gives Dispatch's judgment in the exchange the room
		// heard: the early one, under no session id, or the session's.
		if _, err := r.concierge.tools(&x).Run(context.Background(), voice.ToolCall{Name: "issue_agents", Args: []byte(`{"key":"ABC-12"}`)}); err != nil {
			t.Fatal(err)
		}
		r.model.turns = [][]*genai.GenerateContentResponse{
			{chunk(call("c1", "ask_agent", map[string]any{"session": "agent-7", "question": "is the tap merged", "issue_key": "ABC-12"}, ""))},
			{chunk(text("ABC-12: PR 80 is in review."))},
		}
		spoken := answerTurn(t, r, turn)
		r.agents.mu.Lock()
		sent := len(r.agents.sent)
		r.agents.mu.Unlock()
		if sent != 1 || !strings.Contains(promptOf(t, r.model), "Realtime voice") {
			t.Fatalf("early %v: %d questions went to the holder, want 1; the voice said %+v", early, sent, spoken)
		}
	}
}

// TestEarlyStateGoesWithTheMeetingOrTheGate (PR #89's review): what the
// Concierge read or kept for an exchange heard before its session existed
// holds room words: it goes on any session's end or delete, and on the gate
// closing. The agents Dispatch judged there are only session ids and
// states: they go with the gate, or after their hour.
func TestEarlyStateGoesWithTheMeetingOrTheGate(t *testing.T) {
	const turn = "ask the agent on ABC-12 whether the tap is merged"
	for _, how := range []string{"end", "delete", "gate"} {
		r := newRig(t)
		heldIssue(r, "session", false)
		judgedLiveByDispatchAlone(r)
		x := r.exchange
		x.SessionID = ""
		r.concierge.Heard(context.Background(), &x, turn)
		eventually(t, "the early read", func() bool { return slices.Contains(r.records.calls(), "ABC-12") })
		if _, err := r.concierge.tools(&x).Run(context.Background(), voice.ToolCall{Name: "issue_agents", Args: []byte(`{"key":"ABC-12"}`)}); err != nil {
			t.Fatal(err)
		}
		if r.concierge.dispatchState(&x, "agent-7") != envoy.StateLive {
			t.Fatal("control: the early issue_agents kept no judgment of the holder")
		}
		r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12: PR 80 is in review."))}}
		var spoken []said
		if err := r.concierge.Answer(context.Background(), &x, turn, recorder(&spoken)); err != nil {
			t.Fatal(err)
		}
		switch how {
		case "end":
			_ = r.concierge.SessionEnded("meeting-1")
		case "delete":
			r.concierge.SessionDeleted("meeting-1")
		case "gate":
			r.concierge.GateClosed()
		}
		r.concierge.mu.Lock()
		words := len(r.concierge.prefetches) + len(r.concierge.histories)
		names := len(r.concierge.judged)
		r.concierge.mu.Unlock()
		if words != 0 || (how == "gate") != (names == 0) {
			t.Errorf("%s: %d early reads and turns left, %d names; want none of the first, and names gone with the gate only", how, words, names)
		}
	}
}

// TestAnotherMeetingsEndKeepsAnEarlyAsk (the fourth review): an exchange
// heard before its session existed, then given it, still takes Dispatch's
// early judgment of the holder when another meeting ends or is deleted in
// between.
func TestAnotherMeetingsEndKeepsAnEarlyAsk(t *testing.T) {
	const turn = "ask the agent on ABC-12 whether the tap is merged"
	r := newRig(t)
	heldIssue(r, "session", false)
	judgedLiveByDispatchAlone(r)
	early := r.exchange
	early.SessionID = ""
	if _, err := r.concierge.tools(&early).Run(context.Background(), voice.ToolCall{Name: "issue_agents", Args: []byte(`{"key":"ABC-12"}`)}); err != nil {
		t.Fatal(err)
	}
	r.concierge.SessionDeleted("an-older-meeting")
	r.model.turns = [][]*genai.GenerateContentResponse{
		{chunk(call("c1", "ask_agent", map[string]any{"session": "agent-7", "question": "is the tap merged", "issue_key": "ABC-12"}, ""))},
		{chunk(text("ABC-12: PR 80 is in review."))},
	}
	spoken := answerTurn(t, r, turn)
	r.agents.mu.Lock()
	sent := len(r.agents.sent)
	r.agents.mu.Unlock()
	if sent != 1 {
		t.Fatalf("%d questions went to the holder, want 1; the voice said %+v", sent, spoken)
	}
}

// judgedLiveByDispatchAlone makes Dispatch judge ABC-12's holder, agent-7,
// live, while Envoy's registry calls it gone, as for a Legion session that
// restarts: only Dispatch's judgment sends to it.
func judgedLiveByDispatchAlone(r *rig) {
	r.records.issues["ABC-12"].HolderState = string(envoy.StateLive)
	delete(r.agents.states, "agent-7")
}
