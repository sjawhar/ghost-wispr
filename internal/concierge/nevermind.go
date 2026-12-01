package concierge

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// QuestionsAsked is the number of the last question the Concierges of this
// process have asked: the mark the voice reads when "Wispr, never mind" is
// said. It reads one counter and never waits.
func (c *Concierge) QuestionsAsked() uint64 {
	return questionsAsked.Load()
}

// NeverMind answers "Wispr, never mind": it cancels meeting sessionID's
// newest working question numbered at most asked (QuestionsAsked when it was
// said), tells its holder (R7) and reports true. Newest and before go by
// each task's asked number, kept in its row from the moment it is recorded,
// never by its time: a question asked after the never mind, as while an
// earlier never mind still told its holder, is not its to cancel, whatever
// the wall clock says. A task with no number, from before numbers were kept,
// counts as asked first. A question that stopped working before its cancel
// landed, as when its answer arrived meanwhile, is passed over for the next
// one. With no such question it does nothing and reports false: the voice
// then drops its newest held answer. It is work Stop waits for; after Stop it
// cancels nothing.
func (c *Concierge) NeverMind(ctx context.Context, sessionID string, asked uint64) (bool, error) {
	ctx, leave, ok := c.enter(ctx)
	if !ok {
		return false, errStopped
	}
	defer leave()
	if err := ctx.Err(); err != nil {
		return false, err // the voice stopped: nothing to cancel for it
	}
	// The rows are read and the cancel written with no write after a send
	// between (persistMu): a row id read here is the row's when it is
	// ended, and the task is told of by its address.
	c.persistMu.Lock()
	task, found, err := c.cancelNewest(sessionID, asked)
	c.persistMu.Unlock()
	if err != nil || !found {
		return false, err
	}
	c.tellChanged(sessionID)
	agent := strings.TrimPrefix(task.Holder, "session:")
	c.forget(agent, task.ID)
	c.tellHolderEnded(ctx, &task, agent, storage.VoiceTaskCancelled, "the room no longer needs it")
	return true, nil
}

// cancelNewest cancels meeting sessionID's newest working question numbered
// at most asked, and returns it by its address (addressOf), or found false
// for none. persistMu is held.
func (c *Concierge) cancelNewest(sessionID string, asked uint64) (task storage.VoiceTask, found bool, err error) {
	tasks, err := c.store.VoiceTasks(sessionID)
	if err != nil {
		return task, false, err
	}
	slices.SortStableFunc(tasks, func(a, b storage.VoiceTask) int { return cmp.Compare(a.AskedNumber, b.AskedNumber) })
	for i := len(tasks) - 1; i >= 0; i-- {
		task = tasks[i]
		if task.State != storage.VoiceTaskWorking || task.AskedNumber > asked {
			continue
		}
		moved, err := c.store.EndVoiceTask(task.ID, storage.VoiceTaskCancelled)
		if err != nil {
			return task, false, err
		}
		if moved {
			task.ID, task.Holder = c.addressOf(&task)
			return task, true, nil
		}
	}
	return storage.VoiceTask{}, false, nil
}

// tellHolderEnded sends agent a short notice, asking no reply, that task's
// question, now ended (cancelled or replaced), is not to be answered, and
// why. It names the question by its time and issue, never its words, and
// logs one line naming how it ended, the task and the notice's event.
func (c *Concierge) tellHolderEnded(ctx context.Context, task *storage.VoiceTask, agent string, ended storage.VoiceTaskState, why string) {
	agents := c.currentAgents()
	if agents == nil || envoy.ValidSessionID(agent) != nil {
		return
	}
	about := ""
	if task.IssueKey != "" {
		about = " about " + task.IssueKey
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	sent, err := agents.Send(sendCtx, &envoy.SendRequest{
		Target:         agent,
		Message:        "Ghost Wispr here. Please do not answer my question" + about + " of " + task.AskedAt.UTC().Format("15:04:05") + " UTC: " + why + ".",
		Reply:          envoy.ReplyNone,
		IdempotencyKey: uuid.NewSHA1(uuid.NameSpaceOID, []byte("ghost-wispr ended "+task.ID)).String(),
		InReplyTo:      c.eventOf(task.ID),
	})
	if err != nil {
		c.logger.Warn("concierge could not tell an agent its question ended", "task", task.ID, "error", err)
		return
	}
	c.logger.Info("concierge told an agent its question was "+string(ended), "task", task.ID, "request", sent.EventID)
}

// eventOf is the Envoy event of task id's question: the id itself, or, while
// the task keeps its local id, the event sentAs leads to it from.
func (c *Concierge) eventOf(id string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for event, local := range c.sentAs {
		if local == id {
			return event
		}
	}
	return id
}
