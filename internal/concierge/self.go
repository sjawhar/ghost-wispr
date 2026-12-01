package concierge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	ghostwispr "github.com/sjawhar/ghost-wispr"
	"github.com/sjawhar/ghost-wispr/internal/earcheck"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Wispr's own state and help (R24): what the light and the floor hold, the
// agents' answers held in the ledger, the questions that wait, the meeting's
// transcript, and the voice's own documentation. So "What did the architect
// say?", "What is the green light?" and "Does it only react to your voice?"
// are answered from these, not from a Dispatch search.

// wisprHelp is the voice's help: the README's "Meeting voice" section, as
// the binary carries it.
var wisprHelp = readmeSection(ghostwispr.README, "Meeting voice")

// readmeSection is the section of readme under the level-two heading
// title, through its subsections, up to the next level-two heading.
func readmeSection(readme, title string) string {
	heading := "## " + title + "\n"
	start := strings.Index(readme, heading)
	if start < 0 {
		return ""
	}
	rest := readme[start:]
	if end := strings.Index(rest[len(heading):], "\n## "); end >= 0 {
		rest = rest[:len(heading)+end+1]
	}
	return strings.TrimSpace(rest)
}

const (
	// maxStateAnswers is how many of a meeting's answers wisprState lists:
	// every one not spoken yet, and spoken ones, the newest, up to this.
	maxStateAnswers = 8
	// maxTranscriptLines and maxTranscriptChars bound what transcript
	// gives, the newest lines kept.
	maxTranscriptLines = 200
	maxTranscriptChars = 12000
	// maxPastMeetings is how many meetings past_meetings gives, and
	// pastSummaryChars how much of each one's summary, at most.
	maxPastMeetings  = 8
	pastSummaryChars = 300
)

// wisprState is wispr_state for exchange x (R24): whether the meeting is
// recorded, what the light shows and means now, what each of Wispr's sounds
// means and which may sound now, the agents' answers the meeting holds
// (every one not spoken yet, then the newest spoken), the raised hands, the
// questions to agents that wait, the joined agents, and the voice in use.
// An answer is held while its meeting records: one of an ended meeting, or
// of none, is never listed. A question that waits names its issue and its
// agent only: what kind of question it is and the session or role it went
// to come with Envoy to any session or role, which keeps them in the
// ledger; and an agent sends no partial answer, so none is listed.
func (c *Concierge) wisprState(x *voice.Exchange) map[string]any {
	var floor voice.Floor
	if x.Floor != nil {
		floor = x.Floor()
	}
	now := c.now()
	lit := map[string]bool{}
	hands := []map[string]any{}
	for _, w := range floor.Waiting {
		if w.Hand {
			hands = append(hands, map[string]any{"agent": w.Agent, "issue_key": w.IssueKey, "raised": ago(now, w.Arrived)})
			continue
		}
		lit[w.TaskID] = true
	}
	state := map[string]any{
		"recording":     floor.Recording,
		"light":         lightMeaning(floor),
		"sounds":        soundMeanings,
		"may_sound_now": soundsNow(floor),
		"raised_hands":  hands,
	}
	if floor.Engine != "" {
		state["voice"] = floor.Engine
	}
	answers, notListed, asked := c.meetingTasks(x.SessionID, lit, now)
	state["answers"], state["questions_to_agents"] = answers, asked
	if notListed > 0 {
		state["answers_not_listed"] = notListed // older answers already spoken
	}
	joined := []map[string]any{}
	if c.joined != nil {
		for _, agent := range c.joined() {
			joined = append(joined, map[string]any{"title": sessionName(agent.Title, agent.IssueKey), "issue_key": agent.IssueKey})
		}
	}
	state["joined_agents"] = joined
	return state
}

// lightMeaning says what the light shows now and why.
func lightMeaning(floor voice.Floor) string {
	led1 := "LED 1 is red: the meeting is recorded, and you hear the room."
	if !floor.Recording {
		led1 = "LED 1 is off: nothing is recorded, and you hear nothing."
	}
	if len(floor.Waiting) == 0 || !floor.Recording {
		return led1 + " LED 2 shows what LED 1 shows: no answer or raised hand waits."
	}
	return led1 + " LED 2 flashes green: an agent's answer or a raised hand waits for someone to say \"Wispr, go ahead\". It stops when the answer is spoken or dropped, and at the latest 60 seconds after it came."
}

// soundMeanings is what each of Wispr's sounds means, as the README's
// "Meeting voice" section says.
var soundMeanings = []map[string]any{
	{"sound": "wake", "means": "A short two-note sound: Wispr heard its name and listens."},
	{"sound": "answer", "means": "A rising three-note sound, played twice: an agent's answer came, and waits for someone to say \"Wispr, go ahead\"."},
	{"sound": "hand", "means": "A short two-tap sound: an agent that joined the meeting raised its hand, and waits for someone to say \"Wispr, go ahead\"."},
	{"sound": "error", "means": "A falling two-note sound: Wispr could not do what was asked, as Dispatch or Envoy was out of reach or a voice failed."},
	{"sound": "start", "means": "A single high note: capture started to record."},
}

// soundsNow names the sounds that may sound now, by the Supervisor's own
// notification state (Floor): the answer sound while an answer waits that it
// has not sounded for, the hand sound while such a hand is up, unless the
// Supervisor holds that sound back now; none while nothing is recorded.
func soundsNow(floor voice.Floor) []string {
	now := []string{}
	if !floor.Recording {
		return now
	}
	due := func(hand bool) bool {
		return slices.ContainsFunc(floor.Waiting, func(w voice.Waiting) bool { return w.Hand == hand && !w.Sounded })
	}
	if !floor.AnswerSoundHeld && due(false) {
		now = append(now, "answer")
	}
	if !floor.HandSoundHeld && due(true) {
		now = append(now, "hand")
	}
	return now
}

// meetingTasks is the answers of meeting sessionID, newest first: every one
// nobody heard yet, then the newest spoken, maxStateAnswers in all, and how
// many spoken ones that leaves out; and the questions that still wait for an
// answer. None while the meeting does not record. A reply to a question
// cancelled or replaced before it came is no answer held, and a dropped one
// is held no more. lit names the answers whose light flashes now.
func (c *Concierge) meetingTasks(sessionID string, lit map[string]bool, now time.Time) (answers []map[string]any, notListed int, asked []map[string]any) {
	answers, asked = []map[string]any{}, []map[string]any{}
	if !c.recording(sessionID) {
		return answers, 0, asked
	}
	// Read with no write after a send between (persistMu), each task named
	// by its address: the id its writes give it.
	c.persistMu.Lock()
	tasks, err := c.store.VoiceTasks(sessionID)
	tasks = c.addressed(tasks)
	c.persistMu.Unlock()
	if err != nil {
		c.logger.Warn("concierge could not read a meeting's questions for its state", "session", sessionID, "error", err)
		return answers, 0, asked
	}
	var spoken []map[string]any
	for i := range slices.Backward(tasks) {
		task := &tasks[i]
		switch {
		case task.State == storage.VoiceTaskWorking:
			asked = append(asked, map[string]any{"id": task.ID, "kind": string(task.Kind), "to": task.Target, "issue_key": task.IssueKey, "agent": agentOf(task), "asked": ago(now, task.AskedAt)})
		case task.State == storage.VoiceTaskDone && task.AnswerWritten != "" && task.DroppedAt == nil:
			came := task.AskedAt
			if task.AnsweredAt != nil {
				came = *task.AnsweredAt
			}
			// The answer's words are not in the state (R24): the model
			// speaks a held answer with speak_held, which takes it off the
			// floor, or reads it with held_answer.
			answer := map[string]any{
				"id": task.ID, "issue_key": task.IssueKey, "from": agentOf(task), "came": ago(now, came),
				"spoken": task.SpokenAt != nil, "lights_led_2": lit[task.ID],
			}
			if task.SpokenAt == nil {
				answers = append(answers, answer)
			} else {
				spoken = append(spoken, answer)
			}
		}
	}
	kept := min(len(spoken), max(maxStateAnswers-len(answers), 0))
	return append(answers, spoken[:kept]...), len(spoken) - kept, asked
}

// agentOf names the agent a task asked, for the model: by its issue, never
// by its session id.
func agentOf(task *storage.VoiceTask) string {
	if task.IssueKey != "" {
		return "the agent on " + task.IssueKey
	}
	return "an agent"
}

// recording reports whether meeting sessionID records now: it exists, is
// active, and has not ended or been deleted for the Concierge.
func (c *Concierge) recording(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	c.mu.Lock()
	closed, _ := c.closedLocked(sessionID)
	c.mu.Unlock()
	if closed {
		return false
	}
	session, err := c.store.GetSession(sessionID)
	return err == nil && session.Status == storage.SessionActive
}

// heldTask is the task id names of x's meeting that holds an agent's
// answer, or a told error that says why not. A reply to a question that was
// cancelled or replaced before it came is no held answer: the ledger keeps
// it for the session's page only, and nobody is told of it. Nor is one the
// room dropped ("Wispr, never mind", drop_held): it is never spoken, and its
// written answer stays on the page.
func (r *runner) heldTask(id string) (storage.VoiceTask, error) {
	if !r.c.recording(r.x.SessionID) {
		return storage.VoiceTask{}, tell("No meeting is recording now, so I hold no answer.")
	}
	task, err := r.c.task(id)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && task.SessionID != r.x.SessionID:
		return storage.VoiceTask{}, tell("This meeting holds no answer with that id.")
	case err != nil:
		return storage.VoiceTask{}, fmt.Errorf("read task %s: %w", id, err)
	case task.State == storage.VoiceTaskCancelled:
		return storage.VoiceTask{}, tell("That question was cancelled before its agent answered, so I hold no answer for it.")
	case task.State == storage.VoiceTaskReplaced:
		return storage.VoiceTask{}, tell("A later question to that agent replaced that one, so I hold no answer for it.")
	case task.AnswerWritten == "":
		return storage.VoiceTask{}, tell("That agent has not answered yet.")
	case task.DroppedAt != nil:
		return storage.VoiceTask{}, tell("The room dropped that answer unheard, so I hold it no more. It stays in writing on the meeting's page.")
	}
	return task, nil
}

// heldAnswer is held_answer: the agent's whole written answer, held or
// already spoken.
func (r *runner) heldAnswer(id string) (map[string]any, error) {
	task, err := r.heldTask(id)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id": task.ID, "issue_key": task.IssueKey, "from": agentOf(&task), "spoken": task.SpokenAt != nil,
		"answer": statusesInWords(task.AnswerWritten),
	}, nil
}

// SpokeHeldMessage is the log line of each held answer the model speaks,
// with its task and the text queued for it: the ledger keeps only when one
// was first heard, and the replay reads this line for each time after, and
// counts one whose text played (cmd/ghost-wispr).
const SpokeHeldMessage = "concierge spoke a held answer"

// speakHeld is speak_held: it takes the answer for the turn's answer to
// speak (Exchange.TakeHeld), and then speaks its text for the ear as a
// holder's answer (voice.Answer), as one someone invited. The Supervisor
// marks it spoken once its speech played to its end (Concierge.Spoken), and
// puts it back on the floor when it did not play. A turn stopped by then
// takes and says nothing. A held answer names its issue, so the model's
// first sentence after it need not.
func (r *runner) speakHeld(ctx context.Context, id string) (map[string]any, error) {
	t := r.turn
	if t == nil {
		return nil, tell("Only an answer to a turn speaks.")
	}
	if t.fellBack {
		return nil, tell(turnOver)
	}
	if t.sentences.spent() {
		return nil, tell("Not spoken: the answer has said its 3 sentences or 50 words already.")
	}
	task, err := r.heldTask(id)
	if err != nil {
		return nil, err
	}
	text := r.c.earTextOf(ctx, &task, t)
	if t.fellBack {
		return nil, tell(turnOver) // its rewrites failed R8's check: the fixed sentence was said
	}
	// The held answer's sentences and words are the answer's, within R8's
	// bounds with what the turn said: after it, the model says what is left.
	parts := earcheck.Sentences(text)
	if reason := t.sentences.overBudget(parts); reason != "" {
		return nil, tell("Not spoken: the held answer %s.", reason)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.x.TakeHeld != nil {
		answer := voice.PendingAnswer{TaskID: task.ID, SessionID: task.SessionID, IssueKey: task.IssueKey}
		if task.SpokenAt == nil {
			// Not heard yet: if the voice does not play it, it waits on the
			// floor, also before its announcement came.
			answer.Text, answer.AskedAt = text, task.AskedAt
		}
		r.x.TakeHeld(answer)
	}
	if err := t.sp.sayText(ctx, text, voice.Answer); err != nil {
		return nil, err
	}
	r.c.logger.Info(SpokeHeldMessage, "task", task.ID, "issue", task.IssueKey, "text", text)
	t.mu.Lock()
	t.heldKey = task.IssueKey
	t.mu.Unlock()
	if t.sentences.spoken == 0 {
		t.sentences.questionKey = ""
	}
	t.sentences.spoken += len(parts)
	for _, part := range parts {
		t.sentences.words += len(strings.Fields(statusesInWords(part)))
	}
	return map[string]any{"spoken": true, "text": text}, nil
}

// earTextOf is a held answer's text for the ear: the one its announcement
// was rewritten to, else a rewrite made now, kept unless ctx ended first. In
// a turn (t), each rewrite that fails counts toward the turn's failures
// (turnRun.earFailed), with its streamed text's and its say's: when they
// reach earTries, the fixed sentence is said, t falls back, and the text is
// "", kept for nobody.
func (c *Concierge) earTextOf(ctx context.Context, task *storage.VoiceTask, t *turnRun) string {
	c.mu.Lock()
	ear, ok := c.earTexts[task.ID]
	c.mu.Unlock()
	if ok {
		return ear.text
	}
	var failed func(string) bool
	if t != nil {
		failed = func(reason string) bool { return t.earFailed(ctx, reason) != nil || t.fellBack }
	}
	rewrite := c.rewrite(ctx, task.AnswerWritten, task.IssueKey, failed)
	if ctx.Err() == nil && rewrite.Text != "" {
		c.keepEarText(task, rewrite.Text)
	}
	return rewrite.Text
}

// keepEarText keeps task's text for the ear, for its meeting.
func (c *Concierge) keepEarText(task *storage.VoiceTask, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if closed, _ := c.closedLocked(task.SessionID); !closed {
		c.earTexts[task.ID] = earText{sessionID: task.SessionID, text: text}
	}
}

// earText is a held answer's text for the ear, of its meeting.
type earText struct{ sessionID, text string }

// dropHeld is drop_held: the answer is taken off the floor for good
// (Exchange.DropHeld), never spoken, and marked dropped; it stays in writing
// on the meeting's page. A turn stopped by then drops nothing.
func (r *runner) dropHeld(ctx context.Context, id string) (map[string]any, error) {
	task, err := r.heldTask(id)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.x.DropHeld != nil {
		r.x.DropHeld(task.ID)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.c.store.DropVoiceTask(task.ID, r.c.now()); err != nil {
		return nil, fmt.Errorf("drop task %s: %w", task.ID, err)
	}
	r.c.tellChanged(task.SessionID)
	return map[string]any{"dropped": true}, nil
}

// transcript is transcript: this meeting's final segments, oldest first,
// from and to times of the meeting's day in UTC (15:04 or 15:04:05), and
// those that hold a word of query; the newest maxTranscriptLines lines of at
// most maxTranscriptChars when there are more. It reads only x's meeting.
func (r *runner) transcript(from, to, query string) (map[string]any, error) {
	if r.x.SessionID == "" {
		return nil, tell("No meeting is recording, so there is no transcript.")
	}
	segments, err := r.c.store.GetSegments(r.x.SessionID)
	if err != nil {
		return nil, fmt.Errorf("read the transcript: %w", err)
	}
	var day time.Time
	if len(segments) > 0 {
		day = segments[0].Timestamp.UTC()
	}
	start, err := clockOn(day, from)
	if err != nil {
		return nil, err
	}
	end, err := clockOn(day, to)
	if err != nil {
		return nil, err
	}
	words := lowerWords(query)
	var lines []string
	for i := range segments {
		segment := &segments[i]
		at := segment.Timestamp.UTC()
		if !start.IsZero() && at.Before(start) || !end.IsZero() && at.After(end) {
			continue
		}
		text := strings.TrimSpace(segment.Text)
		if len(words) > 0 && !slices.ContainsFunc(lowerWords(text), func(w string) bool { return slices.Contains(words, w) }) {
			continue
		}
		lines = append(lines, fmt.Sprintf("[%s] Speaker %d: %s", at.Format("15:04:05"), segment.Speaker, text))
	}
	result := map[string]any{"lines": lines}
	if len(lines) == 0 {
		result["lines"] = []string{}
	}
	kept, size := 0, 0
	for i := len(lines) - 1; i >= 0 && kept < maxTranscriptLines && size+len(lines[i]) <= maxTranscriptChars; i-- {
		kept++
		size += len(lines[i])
	}
	if kept < len(lines) {
		result["lines"] = lines[len(lines)-kept:]
		result["note"] = fmt.Sprintf("These are the last %d of %d lines; give from and to for others.", kept, len(lines))
	}
	return result, nil
}

// pastMeetings is past_meetings: this unit's ended meetings whose title or
// summary holds every word of query, or the newest with none, newest first,
// each with its date (UTC), its title and the start of its summary.
func (r *runner) pastMeetings(query string) (map[string]any, error) {
	found, err := r.c.store.PastMeetings(query, maxPastMeetings)
	if err != nil {
		return nil, fmt.Errorf("search the past meetings: %w", err)
	}
	meetings := []map[string]any{}
	for _, m := range found {
		meetings = append(meetings, map[string]any{"date": m.StartedAt.UTC().Format(time.DateOnly), "title": m.Title, "summary": summaryStart(m.Summary)})
	}
	return map[string]any{"meetings": meetings}, nil
}

// summaryStart is summary, or, when it has more than pastSummaryChars
// letters, its start: cut at a letter's boundary within them, then at the
// last space before that, and marked cut.
func summaryStart(summary string) string {
	summary = strings.TrimSpace(summary)
	letters := 0
	for i := range summary {
		if letters == pastSummaryChars {
			cut := summary[:i]
			if space := strings.LastIndexByte(cut, ' '); space > 0 {
				cut = cut[:space]
			}
			return cut + " …"
		}
		letters++
	}
	return summary
}

// clockOn is the time said, 15:04 or 15:04:05 in UTC, on day's date, or an
// RFC 3339 time; zero for none.
func clockOn(day time.Time, said string) (time.Time, error) {
	if said == "" {
		return time.Time{}, nil
	}
	if at, err := time.Parse(time.RFC3339, said); err == nil {
		return at, nil
	}
	for _, layout := range []string{"15:04:05", "15:04"} {
		if at, err := time.Parse(layout, said); err == nil {
			return time.Date(day.Year(), day.Month(), day.Day(), at.Hour(), at.Minute(), at.Second(), 0, time.UTC), nil
		}
	}
	return time.Time{}, tell("A time looks like 18:40 or 18:40:30, in UTC.")
}

// turnOver is what a tool that speaks says once the turn fell back on R8's
// fixed sentence (turnRun.fellBack).
const turnOver = "Not spoken: the answer is over, as its sentences failed the check of spoken text twice."

// say is say: a text spoken now, a sentence at a time through R8's check,
// while the model goes on. Its sentences and words count toward the answer's
// 3 and 50 (R8) with everything else the turn said; a text that would pass
// them is not spoken, and the model is told why. A sentence that fails the
// check is not spoken, nor anything after it, and counts toward the turn's
// R8 failures (earFailed).
func (r *runner) say(ctx context.Context, text string) (map[string]any, error) {
	t := r.turn
	if t == nil {
		return nil, tell("Only an answer to a turn speaks.")
	}
	if t.fellBack {
		return map[string]any{"said": false, "error": turnOver}, nil
	}
	parts := earcheck.Sentences(text)
	if reason := t.sentences.overBudget(parts); reason != "" {
		return map[string]any{"said": false, "error": "Not spoken: it " + reason + "."}, nil
	}
	for i, part := range parts {
		var invented *inventedError
		switch err := t.sentences.speak(ctx, part); {
		case errors.As(err, &invented):
			if err := t.earFailed(ctx, invented.reason); err != nil {
				return nil, err
			}
			failed := "Not spoken: it failed the check of spoken text, because it " + invented.reason + "."
			if i > 0 {
				failed = fmt.Sprintf("Only its first %s spoken: the next failed the check of spoken text, because it %s.", plural(i, "sentence"), invented.reason)
			}
			return map[string]any{"said": false, "error": failed}, nil
		case errors.Is(err, errEnough):
			return map[string]any{"said": false, "error": "Not spoken: the answer has its 3 sentences or 50 words."}, nil
		case err != nil:
			return nil, err
		}
	}
	return map[string]any{"said": true}, nil
}

// endQuietly is end_quietly: the turn ends, and nothing more is said.
func (r *runner) endQuietly() (map[string]any, error) {
	t := r.turn
	if t == nil {
		return nil, tell("Only an answer to a turn ends.")
	}
	t.mu.Lock()
	t.quiet = true
	t.mu.Unlock()
	return map[string]any{"ended": true}, nil
}
