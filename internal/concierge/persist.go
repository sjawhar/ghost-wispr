package concierge

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// A sent message's task row has two writes left after the send: the holder
// a role's publish reached, when it is not the one the role's read named,
// and the rekey that gives the task its Envoy event as its id, as a reply
// names it. They are the send's persistence: it runs inside the send's own
// admitted work (enter), which Stop waits for, after the tool's answer has
// gone back to the model, and it tries again until both land. While it is
// pending, a reply to the task comes again (errStillWriting), and nothing
// reads the task's row by an id or a holder the persistence may still change
// (persistMu). Once it lands, the row is the only truth.

// persistence is the writes the row of the task of local id local still has
// to take after its send, of meeting sessionID: holder ("session:<id>"),
// when the publish reached another holder than the row names, and event,
// the id it takes ("" for a message Envoy held already, whose task keeps its
// local id). holderWritten and tries are persistOnce's, under persistMu and
// c.mu.
type persistence struct {
	local, event, holder, sessionID string
	holderWritten                   bool
	tries                           int
}

// errStillWriting is a reply to a task whose writes after its send are still
// pending: it comes again once they land.
var errStillWriting = errors.New("concierge: the reply's task is still being written after its send; it comes again")

// Retry bounds of the writes after a send: the first retry comes after
// retryWriteFirst, and each wait doubles up to retryWriteMax.
const (
	retryWriteFirst = 50 * time.Millisecond
	retryWriteMax   = 2 * time.Second
)

// keySent records what the task of a sent message is now known by, and
// returns the task's id, the event Envoy named ("" for a message it held
// already), and the writes its row still has to take (nil for none), which
// are pending from here until persist lands them. A message Envoy already
// held, from a send it did not confirm, keeps the task's local id: its agent
// has it under an event the unit never learned, and is asked at once to
// reply to a request the unit can name. Until the rekey lands, the event
// leads to the task's local id (sentAs).
func (c *Concierge) keySent(x *voice.Exchange, localID, readHolder, reached string, sent *envoy.SendResult) (taskID, event string, p *persistence) {
	p = &persistence{local: localID, sessionID: x.SessionID}
	if reached != readHolder {
		p.holder = "session:" + reached
	}
	taskID = localID
	if sent.Duplicate {
		c.logger.Info("concierge's message was already with the agent", "task", localID, "session", reached)
	} else if sent.EventID != "" {
		taskID, event, p.event = sent.EventID, sent.EventID, sent.EventID
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionOf[localID] = x.SessionID
	if sent.EventID != "" {
		c.sentAs[sent.EventID] = localID
		c.sessionOf[sent.EventID] = x.SessionID
	}
	if p.holder == "" && p.event == "" {
		return taskID, event, nil
	}
	c.persisting[localID] = p
	if p.event != "" {
		c.persisting[p.event] = p
	}
	return taskID, event, p
}

// persist makes p's writes (persistOnce) until they land, each retry later
// than the one before; when Stop ends ctx it makes one last attempt and
// returns. leave ends the send's admitted work, which Stop waits for. A
// database that takes no write from the send until the process ends keeps
// neither: then the row keeps its local id and the holder the role's read
// named, and a reply after a restart finds nothing.
func (c *Concierge) persist(ctx context.Context, leave func(), p *persistence) {
	defer leave()
	wait := retryWriteFirst
	for !c.persistOnce(p) {
		select {
		case <-ctx.Done():
			c.persistOnce(p)
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, retryWriteMax)
	}
}

// persistOnce tries p's writes once, under persistMu: the holder, then the
// rekey, and reports whether nothing is left to write. Once both land it
// moves every reference to the task's local id to its event, and ends p, in
// one step under c.mu (landedLocked). A task whose row is gone, its meeting
// deleted, ends p with nothing written.
func (c *Concierge) persistOnce(p *persistence) bool {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	c.mu.Lock()
	live := c.persisting[p.local] == p
	c.mu.Unlock()
	if !live {
		return true
	}
	if p.holder != "" && !p.holderWritten {
		if err := c.store.SetVoiceTaskHolder(p.local, p.holder); err != nil {
			return c.writeFailed(p, "record the holder a message reached", err)
		}
		c.mu.Lock()
		p.holderWritten = true
		c.mu.Unlock()
	}
	if p.event != "" {
		if err := c.store.RekeyVoiceTask(p.local, p.event); err != nil {
			return c.writeFailed(p, "key a task by its Envoy event", err)
		}
	}
	c.mu.Lock()
	c.landedLocked(p)
	c.mu.Unlock()
	if p.event != "" {
		c.logger.Info("concierge keyed a task by its Envoy event", "task", p.local, "event", p.event)
	}
	return true
}

// writeFailed meets a write of p's that failed: a task whose row is gone ends
// p; any other is tried again. persistMu is held.
func (c *Concierge) writeFailed(p *persistence, what string, err error) bool {
	if _, readErr := c.store.VoiceTask(p.local); errors.Is(readErr, sql.ErrNoRows) {
		c.mu.Lock()
		c.endPersistenceLocked(p)
		c.mu.Unlock()
		return true
	}
	c.mu.Lock()
	p.tries++
	tries := p.tries
	c.mu.Unlock()
	c.logger.Warn("concierge could not "+what+"; it tries again", "task", p.local, "try", tries, "error", err)
	return false
}

// landedLocked ends p once its writes landed: the event no longer leads to
// the local id, which the row no longer has, and every reference to the
// local id, a request to reply again included, names the event. No answer or
// announcement names the local id: no reply is taken while p is pending.
// c.mu is held.
func (c *Concierge) landedLocked(p *persistence) {
	if c.persisting[p.local] != p {
		return
	}
	c.endPersistenceLocked(p)
	if p.event == "" {
		return
	}
	delete(c.sentAs, p.event)
	delete(c.sessionOf, p.local)
	if request, asked := c.askedAgain[p.local]; asked {
		delete(c.askedAgain, p.local)
		c.askedAgain[p.event] = request
		if request != "" {
			c.againFor[request] = p.event
		}
	}
	if key, unconfirmed := c.againKey[p.local]; unconfirmed {
		delete(c.againKey, p.local)
		c.againKey[p.event] = key
	}
}

// endPersistenceLocked drops p, so a reply to its task is taken again, and
// counts it (persisted). c.mu is held.
func (c *Concierge) endPersistenceLocked(p *persistence) {
	if c.persisting[p.local] == p {
		delete(c.persisting, p.local)
	}
	if p.event != "" && c.persisting[p.event] == p {
		delete(c.persisting, p.event)
	}
	c.persisted++
}

// unsettled reports whether a read of task ids made since persisted was
// settled read anything a send's writes changed or may still change: a
// persistence ended since, or one of ids is pending. "" ids are skipped.
func (c *Concierge) unsettled(settled uint64, ids ...string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.persisted != settled {
		return true
	}
	for _, id := range ids {
		if id != "" && c.persisting[id] != nil {
			return true
		}
	}
	return false
}

// settledCount is persisted, read under c.mu, for unsettled.
func (c *Concierge) settledCount() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.persisted
}

// addressOf is task's address: the id the unit names it by, its event once
// a pending rekey lands, and the holder its message reached, which a pending
// holder write still has to give its row. With persistMu held from the read
// of task, both stay true after the writes land.
func (c *Concierge) addressOf(task *storage.VoiceTask) (id, holder string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, holder = task.ID, task.Holder
	if p := c.persisting[task.ID]; p != nil {
		if p.event != "" {
			id = p.event
		}
		if p.holder != "" {
			holder = p.holder
		}
	}
	return id, holder
}

// addressed gives each of tasks its address (addressOf) as its id and its
// holder, for telling and listing: never for a write. persistMu is held
// from the read of tasks.
func (c *Concierge) addressed(tasks []storage.VoiceTask) []storage.VoiceTask {
	for i := range tasks {
		tasks[i].ID, tasks[i].Holder = c.addressOf(&tasks[i])
	}
	return tasks
}
