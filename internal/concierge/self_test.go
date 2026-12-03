package concierge

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// listOf is a decoded tool result's list of objects under name.
func listOf(t *testing.T, result map[string]any, name string) []map[string]any {
	t.Helper()
	raw, ok := result[name].([]any)
	if !ok {
		t.Fatalf("the result's %s is %T: %v", name, result[name], result[name])
	}
	listed := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		object, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("the result's %s holds %T: %v", name, item, item)
		}
		listed = append(listed, object)
	}
	return listed
}

// answersOf is the answers a state lists, by id.
func answersOf(t *testing.T, state map[string]any) map[string]map[string]any {
	t.Helper()
	byID := map[string]map[string]any{}
	for _, answer := range listOf(t, state, "answers") {
		byID[answer["id"].(string)] = answer
	}
	return byID
}

// TestStateNamesHeldAnswersTasksAndTheLight fails if wispr_state leaves out
// a held answer, with whether it lights LED 2 now; a question that waits; a
// raised hand; a joined agent; the voice; or what the light means. Negative
// control: leave the held answers out of the state, and this fails, naming
// the missing answer.
func TestStateNamesHeldAnswersTasksAndTheLight(t *testing.T) {
	r := newRig(t)
	r.concierge.joined = func() []JoinedAgent {
		return []JoinedAgent{{SessionID: "agent-3", Title: "Worker · DEF-3", IssueKey: "DEF-3"}}
	}
	heldTask(t, r.store, "evt-1", "meeting-1", "ABC-12", "ABC-12 ships tomorrow.", testNow.Add(-30*time.Second))
	if err := r.store.CreateVoiceTask(&storage.VoiceTask{ID: "evt-2", SessionID: "meeting-1", AskedAt: testNow.Add(-2 * time.Minute), IssueKey: "XYZ-4", Holder: "session:agent-4"}); err != nil {
		t.Fatal(err)
	}
	r.exchange.Floor = func() voice.Floor {
		return voice.Floor{Recording: true, Engine: "tts", Waiting: []voice.Waiting{
			{TaskID: "evt-1", IssueKey: "ABC-12", Arrived: testNow.Add(-30 * time.Second), Expires: testNow.Add(30 * time.Second), NeedsInvite: true},
			{Hand: true, Agent: "DEF-3", IssueKey: "DEF-3", Arrived: testNow.Add(-10 * time.Second), Expires: testNow.Add(50 * time.Second), NeedsInvite: true},
		}}
	}
	state := r.run(t, "wispr_state", map[string]any{})
	answer := answersOf(t, state)["evt-1"]
	if answer == nil || answer["issue_key"] != "ABC-12" || answer["lights_led_2"] != true || answer["spoken"] != false || answer["came"] != "just now" {
		t.Errorf("the held answer evt-1 is listed as %v", answer)
	}
	// The state names a held answer, never its words (R24): the model
	// speaks it with speak_held, which takes it off the floor, not as words
	// of its own, which leave the light flashing (the review of 2026-11-30).
	if encoded, _ := json.Marshal(state); strings.Contains(string(encoded), "ships tomorrow") {
		t.Errorf("the state holds a held answer's words: %s", encoded)
	}
	if asked := listOf(t, state, "questions_to_agents"); len(asked) != 1 || asked[0]["id"] != "evt-2" || asked[0]["agent"] != "the agent on XYZ-4" {
		t.Errorf("questions to agents = %v, want evt-2 waiting", asked)
	}
	if hands := listOf(t, state, "raised_hands"); len(hands) != 1 || hands[0]["issue_key"] != "DEF-3" {
		t.Errorf("raised hands = %v", hands)
	}
	if joined := listOf(t, state, "joined_agents"); len(joined) != 1 || joined[0]["issue_key"] != "DEF-3" {
		t.Errorf("joined agents = %v", joined)
	}
	if state["voice"] != "tts" || state["recording"] != true || !strings.Contains(state["light"].(string), "LED 2 flashes green") {
		t.Errorf("state = %v", state)
	}
}

// TestTheStateListsEveryUnspokenAnswer fails if an answer nobody heard yet
// drops out of wispr_state behind newer answers already spoken, or the state
// does not say how many it left out: it lists every unspoken answer, then
// the newest spoken ones, maxStateAnswers in all (Sol's first review of
// #225, finding 10). The controls: alone, the answer is listed, and with
// nothing left out the state says none was.
func TestTheStateListsEveryUnspokenAnswer(t *testing.T) {
	r := newRig(t)
	heldTask(t, r.store, "held-old", "meeting-1", "ABC-12", "ABC-12 is ready.", testNow.Add(-15*time.Minute))
	state := r.run(t, "wispr_state", map[string]any{})
	if answersOf(t, state)["held-old"] == nil {
		t.Fatal("control: the only held answer is not listed")
	}
	if _, ok := state["answers_not_listed"]; ok {
		t.Errorf("control: the state says answers were left out of %v", state["answers"])
	}
	for i := range maxStateAnswers {
		id := fmt.Sprintf("spoken-%d", i)
		heldTask(t, r.store, id, "meeting-1", "DEF-23", "DEF-23 is ready.", testNow.Add(time.Duration(i-10)*time.Minute))
		if err := r.store.MarkVoiceTaskSpoken(id, testNow); err != nil {
			t.Fatal(err)
		}
	}
	state = r.run(t, "wispr_state", map[string]any{})
	answers := answersOf(t, state)
	if answers["held-old"] == nil {
		t.Fatalf("the unspoken answer is not listed behind %d newer spoken ones: %v", maxStateAnswers, slices.Collect(maps.Keys(answers)))
	}
	if len(answers) != maxStateAnswers || answers["spoken-0"] != nil || answers[fmt.Sprintf("spoken-%d", maxStateAnswers-1)] == nil {
		t.Errorf("listed %v, want the unspoken answer and the %d newest spoken ones", slices.Collect(maps.Keys(answers)), maxStateAnswers-1)
	}
	if got := state["answers_not_listed"]; got != float64(1) {
		t.Errorf("answers_not_listed = %v, want 1: the oldest spoken answer", got)
	}
}

// TestTheStateSaysWhatEachSoundMeansAndWhichMaySoundNow fails if
// wispr_state (R24) does not say what each of Wispr's sounds means, the wake
// sound, the answer sound, the hand sound, the error sound and the start
// sound, or which may sound now, by the Supervisor's own notification state
// (Floor): the answer sound while an answer waits that it has not sounded
// for, the hand sound while such a hand is up; none for one it sounded for
// already, none it holds back (an exchange runs, or a never mind holds the
// answers), and none while nothing is recorded (Sol's first review of #225,
// finding 13, and its second, finding 8).
func TestTheStateSaysWhatEachSoundMeansAndWhichMaySoundNow(t *testing.T) {
	answer := voice.Waiting{TaskID: "evt-1", IssueKey: "ABC-12", Arrived: testNow, Expires: testNow.Add(time.Minute)}
	hand := voice.Waiting{Hand: true, Agent: "DEF-3", IssueKey: "DEF-3", Arrived: testNow, Expires: testNow.Add(time.Minute)}
	sounded := func(w voice.Waiting) voice.Waiting { w.Sounded = true; return w }
	for _, tc := range []struct {
		name  string
		floor voice.Floor
		want  []string
	}{
		{"nothing waits", voice.Floor{Recording: true}, nil},
		{"an answer waits", voice.Floor{Recording: true, Waiting: []voice.Waiting{answer}}, []string{"answer"}},
		{"a hand is up", voice.Floor{Recording: true, Waiting: []voice.Waiting{hand}}, []string{"hand"}},
		{"both", voice.Floor{Recording: true, Waiting: []voice.Waiting{answer, hand}}, []string{"answer", "hand"}},
		{"both, nothing recorded", voice.Floor{Waiting: []voice.Waiting{answer, hand}}, nil},
		{"both sounded already", voice.Floor{Recording: true, Waiting: []voice.Waiting{sounded(answer), sounded(hand)}}, nil},
		{"a sounded answer and a new one", voice.Floor{Recording: true, Waiting: []voice.Waiting{sounded(answer), answer}}, []string{"answer"}},
		{"both, held back by an exchange", voice.Floor{Recording: true, Waiting: []voice.Waiting{answer, hand}, AnswerSoundHeld: true, HandSoundHeld: true}, nil},
		{"both, the answers held by a never mind", voice.Floor{Recording: true, Waiting: []voice.Waiting{answer, hand}, AnswerSoundHeld: true}, []string{"hand"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.exchange.Floor = func() voice.Floor { return tc.floor }
			state := r.run(t, "wispr_state", map[string]any{})
			means := map[string]string{}
			for _, s := range listOf(t, state, "sounds") {
				means[s["sound"].(string)], _ = s["means"].(string)
			}
			for sound, word := range map[string]string{"wake": "name", "answer": "answer", "hand": "hand", "error": "could not", "start": "record"} {
				if !strings.Contains(means[sound], word) {
					t.Errorf("the %s sound means %q, want it to say %q", sound, means[sound], word)
				}
			}
			var now []string
			if list, ok := state["may_sound_now"].([]any); ok {
				for _, s := range list {
					now = append(now, s.(string))
				}
			} else {
				t.Fatalf("may_sound_now = %#v, want a list", state["may_sound_now"])
			}
			if !slices.Equal(now, tc.want) {
				t.Errorf("may_sound_now = %q, want %q", now, tc.want)
			}
		})
	}
}

// TestHelpIsTheReadmesVoiceSection fails if wispr_help's text is not the
// README's "Meeting voice" section, as the binary carries it: the voice's
// commands, sounds and light, whole, and no other section.
func TestHelpIsTheReadmesVoiceSection(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	want := readmeSection(string(readme), "Meeting voice")
	if !strings.HasPrefix(want, "## Meeting voice\n") || !strings.Contains(want, "### Agents in a meeting") || strings.Contains(want, "## Deployment") {
		t.Fatalf("control: the README's section reads wrongly: starts %q", want[:min(len(want), 40)])
	}
	r := newRig(t)
	if got := r.run(t, "wispr_help", map[string]any{})["help"]; got != want {
		t.Fatalf("wispr_help is not the README's Meeting voice section (%d characters, want %d)", len(got.(string)), len(want))
	}
}

// TestAHeldAnswerIsReadableAfterItsMinute fails if an answer that no longer
// waits on the floor, its 60 s past, drops out of the state, or cannot be
// read whole (R10, R24): it stays the meeting's until the session ends.
func TestAHeldAnswerIsReadableAfterItsMinute(t *testing.T) {
	r := newRig(t)
	heldTask(t, r.store, "evt-1", "meeting-1", "ABC-12", "ABC-12 ships tomorrow, after the review.", testNow.Add(-5*time.Minute))
	r.exchange.Floor = func() voice.Floor { return voice.Floor{Recording: true} }
	answer := answersOf(t, r.run(t, "wispr_state", map[string]any{}))["evt-1"]
	if answer == nil || answer["lights_led_2"] != false || answer["came"] != "5 minutes ago" {
		t.Fatalf("the answer past its minute is listed as %v", answer)
	}
	if got := r.run(t, "held_answer", map[string]any{"id": "evt-1"}); got["answer"] != "ABC-12 ships tomorrow, after the review." || got["spoken"] != false {
		t.Fatalf("held_answer = %v", got)
	}
}

// TestNoHeldAnswerAfterTheSessionEnds fails if an ended meeting's answer is
// listed or readable as held: a past meeting's answer never reaches a new
// room (R10). It stays in writing on its page.
func TestNoHeldAnswerAfterTheSessionEnds(t *testing.T) {
	r := newRig(t)
	heldTask(t, r.store, "evt-1", "meeting-1", "ABC-12", "ABC-12 ships tomorrow.", testNow.Add(-time.Minute))
	if err := r.store.EndSession("meeting-1", testNow, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.concierge.SessionEnded("meeting-1"); err != nil {
		t.Fatal(err)
	}
	if answers := answersOf(t, r.run(t, "wispr_state", map[string]any{})); len(answers) != 0 {
		t.Fatalf("an ended meeting's answers are listed: %v", answers)
	}
	if got := r.run(t, "held_answer", map[string]any{"id": "evt-1"}); got["answer"] != nil || got["error"] == nil {
		t.Fatalf("held_answer of an ended meeting = %v, want an error", got)
	}
}

// TestAPastMeetingsSummaryIsCutWhole fails if a summary longer than
// pastSummaryChars is cut inside a letter, which gives the model invalid
// UTF-8, or inside a word, rather than at the last word boundary inside the
// limit, counted in letters (Sol's second review of #225, finding 10). The
// control: a summary within the limit is given whole.
func TestAPastMeetingsSummaryIsCutWhole(t *testing.T) {
	for _, tc := range []struct {
		name, summary, want string
	}{
		{"control: an ASCII summary within the limit", strings.Repeat("a", pastSummaryChars), strings.Repeat("a", pastSummaryChars)},
		{"letters of two bytes within the limit", "a" + strings.Repeat("é", 200) + " tail", "a" + strings.Repeat("é", 200) + " tail"},
		{"letters of two bytes past the limit", "a" + strings.Repeat("é", 200) + " " + strings.Repeat("ü", 150), "a" + strings.Repeat("é", 200) + " …"},
		{"a word across the limit", strings.Repeat("a", 290) + " cafés résumé", strings.Repeat("a", 290) + " cafés …"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			started := meetingStart.Add(-24 * time.Hour)
			if err := r.store.CreateSession("past-1", started); err != nil {
				t.Fatal(err)
			}
			if err := r.store.EndSession("past-1", started.Add(time.Hour), "", ""); err != nil {
				t.Fatal(err)
			}
			if err := r.store.UpdateSummaryAtGeneration("past-1", "Planning", tc.summary, storage.SummaryCompleted, "default", "{}", "", 0); err != nil {
				t.Fatal(err)
			}
			raw, err := r.concierge.tools(&r.exchange).Run(context.Background(), voice.ToolCall{Name: "past_meetings", Args: json.RawMessage(`{}`)})
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Meetings []struct{ Summary string } `json:"meetings"`
			}
			if err := json.Unmarshal(raw, &result); err != nil || len(result.Meetings) != 1 {
				t.Fatalf("past_meetings = %s, %v", raw, err)
			}
			if got := result.Meetings[0].Summary; got != tc.want || strings.ContainsRune(got, utf8.RuneError) {
				t.Errorf("the summary is given as %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPastMeetingsSearchesEarlierMeetingsSummaries fails if past_meetings
// (R24) does not find an earlier meeting by its title or summary, gives a
// meeting that has not ended (this one), gives no date, title and short part
// of the summary, or with no query does not list the newest meetings first
// (Sol's first review of #225, finding 13).
func TestPastMeetingsSearchesEarlierMeetingsSummaries(t *testing.T) {
	r := newRig(t)
	long := "The tap ships on Friday. " + strings.Repeat("More detail follows here. ", 40)
	for i, m := range []struct{ id, title, summary string }{
		{"past-1", "Budget review", "We cut the travel budget."},
		{"past-2", "Voice planning", long},
	} {
		started := meetingStart.Add(time.Duration(i-3) * 24 * time.Hour)
		if err := r.store.CreateSession(m.id, started); err != nil {
			t.Fatal(err)
		}
		if err := r.store.EndSession(m.id, started.Add(time.Hour), "", ""); err != nil {
			t.Fatal(err)
		}
		if err := r.store.UpdateSummaryAtGeneration(m.id, m.title, m.summary, storage.SummaryCompleted, "default", "{}", "", 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.UpdateSummaryAtGeneration("meeting-1", "Budget now", "The budget, still recording.", storage.SummaryCompleted, "default", "{}", "", 0); err != nil {
		t.Fatal(err)
	}
	found := listOf(t, r.run(t, "past_meetings", map[string]any{"query": "budget"}), "meetings")
	if len(found) != 1 || found[0]["title"] != "Budget review" || found[0]["summary"] != "We cut the travel budget." || found[0]["date"] != meetingStart.Add(-3*24*time.Hour).UTC().Format(time.DateOnly) {
		t.Errorf("past_meetings(budget) = %v, want the budget review alone, with its date and summary", found)
	}
	newest := listOf(t, r.run(t, "past_meetings", map[string]any{}), "meetings")
	if len(newest) != 2 || newest[0]["title"] != "Voice planning" || newest[1]["title"] != "Budget review" {
		t.Fatalf("past_meetings() = %v, want both ended meetings, the newest first", newest)
	}
	if summary, _ := newest[0]["summary"].(string); !strings.HasPrefix(summary, "The tap ships on Friday.") || len(summary) >= len(long) {
		t.Errorf("the long summary is given as %q, want a short part of it", summary)
	}
}

// TestTranscriptReadsOnlyThisSession fails if transcript gives a line of
// another meeting, leaves out one of this one, or its time range or words
// do not choose the lines.
func TestTranscriptReadsOnlyThisSession(t *testing.T) {
	r := newRig(t)
	if err := r.store.CreateSession("meeting-0", meetingStart.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	at := func(clock string) time.Time {
		parsed, err := time.Parse("15:04:05", clock)
		if err != nil {
			t.Fatal(err)
		}
		return time.Date(testNow.Year(), testNow.Month(), testNow.Day(), parsed.Hour(), parsed.Minute(), parsed.Second(), 0, time.UTC)
	}
	for _, s := range []struct {
		session, text, clock string
		speaker              int
	}{
		{"meeting-0", "the other meeting's budget talk", "08:50:00", 0},
		{"meeting-1", "we compile a custom image", "09:45:00", 4},
		{"meeting-1", "the unit tests run in QEMU", "09:50:00", 2},
	} {
		if err := r.store.AppendSegment(s.session, transcribe.Segment{Speaker: s.speaker, Text: s.text, Timestamp: at(s.clock)}); err != nil {
			t.Fatal(err)
		}
	}
	lines := func(got map[string]any) []string {
		t.Helper()
		raw, ok := got["lines"].([]any)
		if !ok {
			t.Fatalf("transcript = %v", got)
		}
		listed := make([]string, 0, len(raw))
		for _, line := range raw {
			listed = append(listed, line.(string))
		}
		return listed
	}
	if got := lines(r.run(t, "transcript", map[string]any{})); !slices.Equal(got, []string{"[09:45:00] Speaker 4: we compile a custom image", "[09:50:00] Speaker 2: the unit tests run in QEMU"}) {
		t.Errorf("the whole transcript = %q", got)
	}
	if got := lines(r.run(t, "transcript", map[string]any{"from": "09:48"})); len(got) != 1 || !strings.Contains(got[0], "QEMU") {
		t.Errorf("from 09:48 = %q", got)
	}
	if got := lines(r.run(t, "transcript", map[string]any{"query": "image budget"})); len(got) != 1 || !strings.Contains(got[0], "custom image") {
		t.Errorf("the lines that hold image or budget = %q", got)
	}
}

// TestSpeakingAHeldAnswerAgainKeepsWhenItWasFirstSpoken fails if a held
// answer spoken a second time (the room asks for it again), which the
// Supervisor records spoken once it played (Concierge.Spoken), moves its
// spoken_at: the ledger keeps when the room first heard it, which the
// session's page and the replay read. Two records of it that run at once,
// each having read the task unspoken before either writes, keep the first
// write's time too (Sol's second review of #225, finding 12). The control:
// one after the other.
func TestSpeakingAHeldAnswerAgainKeepsWhenItWasFirstSpoken(t *testing.T) {
	for _, together := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: one after the other", true: "two at once"}[together], func(t *testing.T) {
			r := newRig(t)
			heldTask(t, r.store, "evt-9", "meeting-1", "ABC-12", "ABC-12 ships tomorrow.", testNow.Add(-time.Minute))
			store := &spokenRace{Store: r.store}
			if together {
				store.met = make(chan struct{})
			}
			r.concierge.store = store
			var tick atomic.Int64
			r.concierge.now = func() time.Time { return testNow.Add(time.Duration(tick.Add(1)) * time.Second) }
			errs := make(chan error, 2)
			for range 2 {
				if together {
					go func() { errs <- r.concierge.Spoken(context.Background(), "evt-9") }()
				} else {
					errs <- r.concierge.Spoken(context.Background(), "evt-9")
				}
			}
			for range 2 {
				select {
				case err := <-errs:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("Spoken did not return")
				}
			}
			task, err := r.store.VoiceTask("evt-9")
			store.mu.Lock()
			first := store.first
			store.mu.Unlock()
			if err != nil || task.SpokenAt == nil || first.IsZero() || !task.SpokenAt.Equal(first) {
				t.Fatalf("spoken_at = %v, %v; want the first write's %v", task.SpokenAt, err, first)
			}
		})
	}
}

// spokenRace is the ledger, on the real store, whose first two task reads
// wait for each other when met is set, as two records of one answer spoken
// that run at once may both read it before either writes; and which keeps
// the time of the first write it makes.
type spokenRace struct {
	Store
	met   chan struct{}
	mu    sync.Mutex
	reads int
	first time.Time
}

func (s *spokenRace) VoiceTask(id string) (storage.VoiceTask, error) {
	task, err := s.Store.VoiceTask(id)
	s.mu.Lock()
	met := s.met
	if met != nil && s.reads < 2 {
		if s.reads++; s.reads == 2 {
			close(met)
		}
	} else {
		met = nil
	}
	s.mu.Unlock()
	if met != nil {
		<-met
	}
	return task, err
}

func (s *spokenRace) MarkVoiceTaskSpoken(id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.Store.MarkVoiceTaskSpoken(id, at); err != nil {
		return err
	}
	if s.first.IsZero() {
		s.first = at
	}
	return nil
}

// TestSpeakHeldGivesTheFloorAnEntryOnlyForAnAnswerNotHeard fails if
// speak_held does not give the Supervisor, with the answer it takes, the
// floor entry of an answer nobody heard yet (its text and when it was
// asked), which an early stop puts back on the floor before its announcement
// came; or gives one for an answer the room heard already, which never goes
// back (Sol's second review of #225, finding 13).
func TestSpeakHeldGivesTheFloorAnEntryOnlyForAnAnswerNotHeard(t *testing.T) {
	for _, heard := range []bool{false, true} {
		t.Run(map[bool]string{false: "not heard", true: "heard already"}[heard], func(t *testing.T) {
			r := newRig(t)
			heldTask(t, r.store, "evt-9", "meeting-1", "ABC-12", "ABC-12 ships tomorrow.", testNow.Add(-time.Minute))
			task, err := r.store.VoiceTask("evt-9")
			if err != nil {
				t.Fatal(err)
			}
			r.concierge.keepEarText(&task, "ABC-12 ships tomorrow.")
			if heard {
				if err := r.store.MarkVoiceTaskSpoken("evt-9", testNow); err != nil {
					t.Fatal(err)
				}
			}
			var taken []voice.PendingAnswer
			r.exchange.TakeHeld = func(a voice.PendingAnswer) bool { taken = append(taken, a); return true }
			var spoken spokenTexts
			run := turnRunner(r, spoken.say)
			if _, err := run.speakHeld(context.Background(), "evt-9"); err != nil {
				t.Fatal(err)
			}
			if err := run.turn.sp.wait(); err != nil {
				t.Fatal(err)
			}
			want := voice.PendingAnswer{TaskID: "evt-9", SessionID: "meeting-1", IssueKey: "ABC-12"}
			if !heard {
				want.Text, want.AskedAt = "ABC-12 ships tomorrow.", task.AskedAt
			}
			if len(taken) != 1 || taken[0] != want {
				t.Errorf("TakeHeld got %+v, want %+v", taken, want)
			}
		})
	}
}

// TestDropHeldDropsTheAnswerForGood fails if drop_held does not take the
// answer off the floor for good (Exchange.DropHeld) and record its drop, or
// takes it as one to speak (TakeHeld), which puts it back on the floor when
// nothing plays it.
func TestDropHeldDropsTheAnswerForGood(t *testing.T) {
	r := newRig(t)
	heldTask(t, r.store, "evt-9", "meeting-1", "ABC-12", "ABC-12 ships tomorrow.", testNow.Add(-time.Minute))
	var taken, dropped []string
	r.exchange.TakeHeld = func(a voice.PendingAnswer) bool { taken = append(taken, a.TaskID); return true }
	r.exchange.DropHeld = func(id string) bool { dropped = append(dropped, id); return true }
	if got := r.run(t, "drop_held", map[string]any{"id": "evt-9"}); got["dropped"] != true {
		t.Fatalf("drop_held = %v", got)
	}
	if !slices.Equal(dropped, []string{"evt-9"}) || len(taken) != 0 {
		t.Errorf("dropped %q and taken %q, want evt-9 dropped and nothing taken", dropped, taken)
	}
	if task, err := r.store.VoiceTask("evt-9"); err != nil || task.DroppedAt == nil {
		t.Fatalf("task = %+v, %v; want its drop recorded", task, err)
	}
}

// TestHoldsReadsTheLedgersDrop fails if Holds, which the invitation reads
// before it speaks a held answer, says the ledger holds an answer the room
// dropped, or does not hold one it did not (Sol's third review of #225,
// finding 5). A task the ledger does not know is held: a failed read loses
// no answer.
func TestHoldsReadsTheLedgersDrop(t *testing.T) {
	r := newRig(t)
	heldTask(t, r.store, "evt-9", "meeting-1", "ABC-12", "ABC-12 ships tomorrow.", testNow.Add(-time.Minute))
	if !r.concierge.Holds(context.Background(), "evt-9") {
		t.Fatal("control: the ledger does not hold an answer nobody dropped")
	}
	if !r.concierge.Holds(context.Background(), "no-such-task") {
		t.Error("a task the ledger does not know is not held")
	}
	if err := r.concierge.Dropped(context.Background(), "evt-9"); err != nil {
		t.Fatal(err)
	}
	if r.concierge.Holds(context.Background(), "evt-9") {
		t.Error("the ledger holds an answer the room dropped")
	}
}

// TestADroppedAnswerIsHeldNoMore fails if an answer the room dropped
// ("Wispr, never mind", or drop_held) can still be spoken with speak_held or
// read as held with held_answer: the tools refuse it and say why, and take
// nothing off the floor. Its written answer stays in the ledger, for the
// session's page (Sol's second review of #225, finding 4). The control: the
// answer before its drop is read and spoken.
func TestADroppedAnswerIsHeldNoMore(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: not dropped", true: "dropped"}[dropped], func(t *testing.T) {
			r := newRig(t)
			heldTask(t, r.store, "evt-9", "meeting-1", "ABC-12", "ABC-12 ships tomorrow.", testNow.Add(-time.Minute))
			task, err := r.store.VoiceTask("evt-9")
			if err != nil {
				t.Fatal(err)
			}
			r.concierge.keepEarText(&task, "ABC-12 ships tomorrow.")
			if dropped {
				if err := r.concierge.Dropped(context.Background(), "evt-9"); err != nil {
					t.Fatal(err)
				}
			}
			taken := 0
			r.exchange.TakeHeld = func(voice.PendingAnswer) bool { taken++; return true }
			read := r.run(t, "held_answer", map[string]any{"id": "evt-9"})
			var spoken spokenTexts
			run := turnRunner(r, spoken.say)
			_, speakErr := run.speakHeld(context.Background(), "evt-9")
			if err := run.turn.sp.wait(); err != nil {
				t.Fatal(err)
			}
			if !dropped {
				if read["answer"] == nil || speakErr != nil || taken != 1 || len(spoken.all()) != 1 {
					t.Fatalf("control: held_answer %v, speak_held %v, taken %d, spoken %q; want it read and spoken", read, speakErr, taken, spoken.all())
				}
				return
			}
			if reason, _ := read["error"].(string); read["answer"] != nil || !strings.Contains(reason, "dropped") {
				t.Errorf("held_answer = %v; want a refusal that says it was dropped", read)
			}
			if speakErr == nil || !strings.Contains(toolError(speakErr), "dropped") || taken != 0 || len(spoken.all()) != 0 {
				t.Errorf("speak_held = %v, taken %d, spoken %q; want a refusal that says it was dropped, and nothing taken or said", speakErr, taken, spoken.all())
			}
			if after, err := r.store.VoiceTask("evt-9"); err != nil || after.AnswerWritten != "ABC-12 ships tomorrow." {
				t.Errorf("the ledger lost the written answer: %+v, %v", after, err)
			}
		})
	}
}

// turnRunner is a runner of x's tools inside a turn whose speech say says,
// as Answer makes one.
func turnRunner(r *rig, say voice.SayFunc) *runner {
	t := &turnRun{c: r.concierge, x: &r.exchange}
	t.sp = newSpeaker(context.Background(), context.Background(), say)
	t.sentences = &sentences{sp: t.sp, source: &t.source}
	t.tools = &runner{c: r.concierge, x: &r.exchange, turn: t}
	return t.tools
}

// TestALateReplyToAnEndedQuestionIsNoHeldAnswer fails if an agent's reply
// that came after its question was cancelled or replaced is listed in
// wispr_state as an answer held, read by held_answer as one, or spoken by
// speak_held: the ledger keeps it for the session's page only, and nobody is
// told of it (Sol's first review of #225, finding 9). The tools say why. The
// control: the answer of a question still asked when it came is listed and
// spoken.
func TestALateReplyToAnEndedQuestionIsNoHeldAnswer(t *testing.T) {
	for _, state := range []storage.VoiceTaskState{storage.VoiceTaskDone, storage.VoiceTaskCancelled, storage.VoiceTaskReplaced} {
		t.Run(string(state), func(t *testing.T) {
			r := newRig(t)
			task := &storage.VoiceTask{ID: "late-1", SessionID: "meeting-1", AskedAt: testNow.Add(-time.Minute), IssueKey: "ABC-12", Holder: "session:agent-7"}
			if err := r.store.CreateVoiceTask(task); err != nil {
				t.Fatal(err)
			}
			if state != storage.VoiceTaskDone {
				if ended, err := r.store.EndVoiceTask(task.ID, state); err != nil || !ended {
					t.Fatalf("end the question: %v, %v", ended, err)
				}
			}
			if _, err := r.store.AnswerVoiceTask(task.ID, "ABC-12 is ready.", testNow); err != nil {
				t.Fatal(err)
			}
			if stored, err := r.store.VoiceTask(task.ID); err != nil || stored.State != state {
				t.Fatalf("control: the task is %+v, %v; want it %s with its reply", stored, err, state)
			}
			r.concierge.keepEarText(task, "ABC-12 is ready.")
			held := state == storage.VoiceTaskDone
			if listed := answersOf(t, r.run(t, "wispr_state", map[string]any{}))[task.ID] != nil; listed != held {
				t.Errorf("wispr_state lists the reply as an answer held: %v, want %v", listed, held)
			}
			read := r.run(t, "held_answer", map[string]any{"id": task.ID})
			if _, refused := read["error"]; refused == held {
				t.Errorf("held_answer = %v; want it read only when the question was still asked", read)
			}
			var spoken spokenTexts
			run := turnRunner(r, spoken.say)
			got, err := run.speakHeld(context.Background(), task.ID)
			if waitErr := run.turn.sp.wait(); waitErr != nil {
				t.Fatal(waitErr)
			}
			switch {
			case held && (err != nil || len(spoken.all()) != 1):
				t.Errorf("control: speak_held = %v, %v, spoke %q; want the answer spoken", got, err, spoken.all())
			case !held && (err == nil || len(spoken.all()) != 0):
				t.Errorf("speak_held = %v, %v, spoke %q; want a told refusal and nothing said", got, err, spoken.all())
			case !held && !strings.Contains(toolError(err), string(state)):
				t.Errorf("speak_held refused with %q, which does not say the question was %s", toolError(err), state)
			}
		})
	}
}

// TestACancelledTurnTakesAndDropsNothing fails if drop_held or speak_held,
// called in a turn already stopped (a stop while the round's reads ran, or
// while the held answer was rewritten for the ear), takes the answer off the
// floor, drops it in the ledger or says it (Sol's first review of #225,
// finding 7). The control: with the turn live, each does.
func TestACancelledTurnTakesAndDropsNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tool    string
		stopped string // "", "before" the call, or "rewrite": during the rewrite for the ear
	}{
		{"control: drop_held", "drop_held", ""},
		{"drop_held, stopped before", "drop_held", "before"},
		{"control: speak_held", "speak_held", ""},
		{"speak_held, stopped before", "speak_held", "before"},
		{"speak_held, stopped during the rewrite", "speak_held", "rewrite"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			heldTask(t, r.store, "evt-9", "meeting-1", "ABC-12", "ABC-12 ships tomorrow.", testNow.Add(-time.Minute))
			task, err := r.store.VoiceTask("evt-9")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch tc.stopped {
			case "before":
				cancel()
			case "rewrite":
				r.model.onCall = func(int) { cancel() }
			}
			if tc.stopped != "rewrite" {
				r.concierge.keepEarText(&task, "ABC-12 ships tomorrow.")
			}
			r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 ships tomorrow."))}}
			var floor []string
			r.exchange.TakeHeld = func(a voice.PendingAnswer) bool { floor = append(floor, "take "+a.TaskID); return true }
			r.exchange.DropHeld = func(id string) bool { floor = append(floor, "drop "+id); return true }
			var spoken spokenTexts
			run := turnRunner(r, spoken.say)
			_, _ = run.call(ctx, tc.tool, map[string]any{"id": "evt-9"})
			_ = run.turn.sp.wait()
			after, err := r.store.VoiceTask("evt-9")
			if err != nil {
				t.Fatal(err)
			}
			did := len(floor) > 0 || after.DroppedAt != nil || len(spoken.all()) > 0
			if did != (tc.stopped == "") {
				t.Errorf("floor %q, dropped_at %v, spoken %q; want a change only in a live turn", floor, after.DroppedAt, spoken.all())
			}
		})
	}
}

// TestMaySoundNowFollowsTheSupervisorsSounds (a real Supervisor over a real
// Concierge) fails if wispr_state's may_sound_now lists a sound the
// Supervisor holds back while an exchange runs, or one it played already for
// the item that still waits: it reads the Supervisor's own notification state
// (Floor), not what waits (Sol's second review of #225, finding 8). The
// controls: an idle floor lists none, the item waits on the floor, no sound
// plays while the exchange runs, and after it ends the sound plays once.
func TestMaySoundNowFollowsTheSupervisorsSounds(t *testing.T) {
	maySound := func(r *cutRig, x *voice.Exchange) []string {
		got, _ := r.concierge.wisprState(x)["may_sound_now"].([]string)
		return got
	}
	for _, kind := range []string{"answer", "hand"} {
		t.Run(kind, func(t *testing.T) {
			r := newCutRig(t)
			x := r.sess.x
			if got := maySound(r, &x); len(got) != 0 {
				t.Fatalf("control: an idle floor may sound %q", got)
			}
			pcm := voice.AnswerChime()
			if kind == "hand" {
				pcm = voice.HandChime()
				if err := r.sup.RaiseHand(&voice.Hand{ID: "hand-1", SessionID: "meeting-1", Agent: "agent-3", Membership: "membership-3", IssueKey: "DEF-23", Name: "DEF-23", Text: "It is ready.", Expires: time.Now().Add(time.Minute)}); err != nil {
					t.Fatal(err)
				}
			} else {
				heldTask(t, r.store, "sound-answer", "meeting-1", "ABC-12", "ABC-12 is ready.", testNow)
				select {
				case r.concierge.answers <- voice.PendingAnswer{TaskID: "sound-answer", SessionID: "meeting-1", IssueKey: "ABC-12", Text: "ABC-12 is ready."}:
				case <-time.After(2 * time.Second):
					t.Fatal("control: the Supervisor did not take the answer")
				}
			}
			r7Until(t, "the item on the floor", func() bool { return len(x.Floor().Waiting) == 1 })
			if got := maySound(r, &x); slices.Contains(got, kind) {
				t.Errorf("while the exchange runs, may_sound_now = %q; the Supervisor holds the %s sound back", got, kind)
			}
			if got := len(r.speaker.sounds(pcm)); got != 0 {
				t.Fatalf("control: the %s sound played while the exchange ran", kind)
			}
			r.sup.Stop("the exchange ends")
			r7Until(t, "the "+kind+" sound", func() bool { return len(r.speaker.sounds(pcm)) == 1 })
			time.Sleep(600 * time.Millisecond) // several offer ticks: it does not sound again
			if got := len(r.speaker.sounds(pcm)); got != 1 {
				t.Fatalf("control: the %s sound played %d times, want once", kind, got)
			}
			if got := len(x.Floor().Waiting); got != 1 {
				t.Fatalf("control: %d items wait after the sound, want the one", got)
			}
			if got := maySound(r, &x); slices.Contains(got, kind) {
				t.Errorf("after its one sound, may_sound_now = %q; it does not sound again", got)
			}
		})
	}
}
