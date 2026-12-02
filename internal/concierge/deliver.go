package concierge

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// earTimeout bounds the rewrite of one answer for the ear.
const earTimeout = 30 * time.Second

// errAskStillSending is a reply that names a question still on its way: its
// task cannot be found until the send returns, so the reply comes again.
var errAskStillSending = errors.New("concierge: the reply names a question still being sent; it comes again")

// Deliver takes one message from the unit's Envoy session: an agent's reply
// to a question the voice asked. The reply names the question's event in
// in_reply_to, which is its task's id (or leads to it, while the task still
// holds its local id, or when it names the request to reply again). A message
// that names nothing is never taken as an answer: its sender is asked once,
// per question, to reply with in_reply_to. The written answer is stored at
// once, and announced on Answers once rewritten for the ear; its log line
// carries at_mono_ns, CLOCK_MONOTONIC read right after the store took it, which
// the acceptance driver compares with its own reads of that clock. A message
// that is no answer to a task of a meeting the unit still holds changes nothing.
// An error answers the frame nak, so Envoy delivers it again: a store that
// could not be written, a reply to a question still being sent, or one to a
// task whose row still takes writes after its send (errStillWriting).
func (c *Concierge) Deliver(_ context.Context, message *envoy.Message) error {
	task, ok, err := c.taskOf(message)
	if err != nil || !ok {
		return err
	}
	answered, err := c.store.AnswerVoiceTask(task.ID, message.Text, c.now())
	at := monoclock.Read()
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	c.tellChanged(task.SessionID)
	c.forget(message.SourceSession, task.ID, message.InReplyTo)
	if !answered {
		return nil
	}
	attrs := []any{"task", task.ID, "session", task.SessionID}
	if at > 0 {
		attrs = append(attrs, "at_mono_ns", at)
	}
	c.logger.Info("concierge took an agent's answer", attrs...)
	c.background(func(life context.Context) { c.announce(life, &task, message.Text) })
	return nil
}

// taskOf finds the task message answers. A reply to a task whose row still
// takes writes after its send (persistence), or one read while such writes
// landed, is errStillWriting: it comes again once the row is the only truth,
// and is never judged by a row or a lead the writes change. A reply that
// names an event the ledger does not hold while a message to its sender, or
// to a role, is still being sent is errAskStillSending: that event is the
// message's, which its task takes once the send returns. A reply that names
// an event the unit never learned, such as a question Envoy stored from a
// send it did not confirm, is met like a message that names nothing. A reply
// from another session than the one the message reached answers nothing.
func (c *Concierge) taskOf(message *envoy.Message) (storage.VoiceTask, bool, error) {
	if message.InReplyTo == "" {
		return storage.VoiceTask{}, false, c.askAgain(message)
	}
	settled := c.settledCount()
	task, err := c.task(message.InReplyTo)
	if c.unsettled(settled, message.InReplyTo, task.ID) {
		return storage.VoiceTask{}, false, errStillWriting
	}
	if errors.Is(err, sql.ErrNoRows) {
		c.mu.Lock()
		sending := c.inflight[message.SourceSession] > 0 || c.inflight[roleSend] > 0
		c.mu.Unlock()
		if sending {
			return storage.VoiceTask{}, false, errAskStillSending
		}
		c.logger.Info("concierge took a reply to no question it holds", "in_reply_to", message.InReplyTo, "from", message.SourceSession)
		return storage.VoiceTask{}, false, c.askAgain(message)
	}
	if err != nil {
		return storage.VoiceTask{}, false, err
	}
	if task.Holder != "session:"+message.SourceSession {
		c.logger.Warn("concierge dropped a reply from a session the question did not go to", "task", task.ID, "from", message.SourceSession)
		return storage.VoiceTask{}, false, nil
	}
	return task, true, nil
}

// askAgain meets a message that names no question it answers. It is never
// taken as an answer by guess: the sender gets, once per question still
// waiting on it, a request to reply with in_reply_to. A reply to that request
// names it, and so lands on its question's task. While one of those tasks'
// rows still takes writes after its send, the message is errStillWriting: it
// comes again, and its request names the task by the id its row keeps.
func (c *Concierge) askAgain(message *envoy.Message) error {
	agents := c.currentAgents()
	c.mu.Lock()
	pending := slices.Clone(c.working[message.SourceSession])
	writing := slices.ContainsFunc(pending, func(id string) bool { return c.persisting[id] != nil })
	c.mu.Unlock()
	if writing {
		return errStillWriting
	}
	if agents == nil || message.SourceSession == "" || len(pending) == 0 {
		c.logger.Info("concierge took an Envoy message that answers no question", "from", message.SourceSession)
		return nil
	}
	for _, id := range pending {
		task, err := c.task(id)
		if err != nil {
			c.logger.Warn("concierge could not read a task it may ask about again", "task", id, "error", err)
			continue
		}
		if task.State != storage.VoiceTaskWorking {
			continue
		}
		c.mu.Lock()
		_, asked := c.askedAgain[task.ID]
		if !asked {
			c.askedAgain[task.ID] = ""
		}
		c.mu.Unlock()
		if asked {
			continue
		}
		c.sendAgainRequest(agents, message.SourceSession, &task, message.EventID, c.askAgainMessage(&task))
	}
	return nil
}

// sendAgainRequest sends agent the request to send task's answer as a reply
// to it, in reply to inReplyTo when set, and leads the request's event to the
// task. It keeps the task's kind: a question's request asks for a reply, a
// notice's takes one when the agent sends one. A request Envoy did not
// confirm keeps its key, so its retry is one message to the agent. A retry
// that Envoy answers it held already, under an event the unit never learned,
// is sent once more under a key of its own: the agent may have answered the
// one the unit cannot name.
func (c *Concierge) sendAgainRequest(agents Agents, agent string, task *storage.VoiceTask, inReplyTo, message string) {
	c.mu.Lock()
	key := c.againKey[task.ID]
	c.mu.Unlock()
	reused := key != ""
	if !reused {
		key = uuid.NewString()
	}
	reply := envoy.ReplyRequired
	if task.Kind == storage.VoiceTaskNotice {
		reply = envoy.ReplyOptional
	}
	for {
		ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
		sent, err := agents.Send(ctx, &envoy.SendRequest{Target: agent, Message: message, Reply: reply, IdempotencyKey: key, InReplyTo: inReplyTo})
		cancel()
		c.mu.Lock()
		closed, deleted := c.closedLocked(task.SessionID)
		again := false
		switch {
		case err != nil && !closed:
			delete(c.askedAgain, task.ID)
			c.againKey[task.ID] = key
		case err != nil || deleted:
			// A deleted meeting's request adds nothing back, and an ended
			// one's gets no retry.
			delete(c.askedAgain, task.ID)
			delete(c.againKey, task.ID)
		case sent.Duplicate && reused:
			delete(c.againKey, task.ID)
			again = true
		default:
			delete(c.againKey, task.ID)
			c.askedAgain[task.ID] = sent.EventID
			c.againFor[sent.EventID] = task.ID
		}
		c.mu.Unlock()
		switch {
		case err != nil:
			c.logger.Warn("concierge could not ask an agent to reply with in_reply_to", "task", task.ID, "error", err)
		case again:
			key, reused = uuid.NewString(), false
			continue
		default:
			c.logger.Info("concierge asked an agent to reply with in_reply_to", "task", task.ID, "request", sent.EventID)
		}
		return
	}
}

// askAgainMessage asks the agent to send its reply to task's message again
// as a reply to this one. It names the message by its kind, issue and time,
// not its words, and ends with the information line (R22).
func (c *Concierge) askAgainMessage(task *storage.VoiceTask) string {
	return "Ghost Wispr here. I cannot tell which of my messages your message answers, so nobody in the room heard it. " +
		"If it answers " + messageAbout(task) + ", reply to this message (envoy_send with in_reply_to) with that answer, in three sentences or fewer. Your reply is read aloud in the room.\n\n" + informationLine
}

// answerAgainMessage asks the agent for its reply to task's message as a
// reply to this one, whether it replied already or not yet: the unit cannot
// name the message that carried it. A notice's asks no reply. It ends with
// the information line (R22).
func (c *Concierge) answerAgainMessage(task *storage.VoiceTask) string {
	about := messageAbout(task)
	if task.Kind == storage.VoiceTaskNotice {
		return "Ghost Wispr here. You need not reply to " + about + ". If you already replied, send that reply again as a reply to this message (envoy_send with in_reply_to); if you reply later, reply to this message. " +
			"Three sentences or fewer: your reply is read aloud in the room.\n\n" + informationLine
	}
	return "Ghost Wispr here. If you already answered " + about + ", send that answer again as a reply to this message (envoy_send with in_reply_to); if not, reply to this message when you do. " +
		"Three sentences or fewer: your reply is read aloud in the room.\n\n" + informationLine
}

// messageAbout names task's message by its kind, issue and time, not its
// words.
func messageAbout(task *storage.VoiceTask) string {
	about, when := "my question", "asked"
	if task.Kind == storage.VoiceTaskNotice {
		about, when = "my notice", "sent"
	}
	if task.IssueKey != "" {
		about += " about " + task.IssueKey
	}
	return about + " (" + when + " " + task.AskedAt.UTC().Format("15:04:05") + " UTC)"
}

// forget drops answered task ids, local or event, from the agent's
// unanswered tasks, and the request to reply again that it got for them.
func (c *Concierge) forget(agent string, ids ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.working[agent] = slices.DeleteFunc(c.working[agent], func(id string) bool { return slices.Contains(ids, id) })
	if len(c.working[agent]) == 0 {
		delete(c.working, agent)
	}
	for _, id := range ids {
		if request, ok := c.askedAgain[id]; ok {
			delete(c.againFor, request)
			delete(c.askedAgain, id)
		}
		delete(c.againKey, id)
	}
}

// announce rewrites an answer for the ear, keeps that text for the model's
// state and speak_held, and queues its announcement; the queue hands it to
// Answers unless its meeting ends or is deleted first. An answer whose
// meeting no longer records goes to no model: it will not be spoken. It runs
// under the Concierge's life: Stop ends its rewrite.
func (c *Concierge) announce(life context.Context, task *storage.VoiceTask, written string) {
	c.mu.Lock()
	closed, _ := c.closedLocked(task.SessionID)
	c.mu.Unlock()
	if closed || !c.stillOwed(&voice.PendingAnswer{TaskID: task.ID}) {
		return
	}
	ctx, cancel := context.WithTimeout(life, earTimeout)
	defer cancel()
	spoken := c.forEar(ctx, strings.TrimSpace(written), task.IssueKey)
	if life.Err() != nil {
		return // stopped: the answer stays in the ledger, for its page
	}
	c.keepEarText(task, spoken)
	c.enqueue(&voice.PendingAnswer{TaskID: task.ID, SessionID: task.SessionID, IssueKey: task.IssueKey, Text: spoken, AskedAt: task.AskedAt})
}
