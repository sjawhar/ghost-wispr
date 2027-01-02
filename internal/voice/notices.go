package voice

import (
	"context"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// NoticeStore is the store's queue of the notices the unit owes the agents
// whose held messages the room never heard. A recorder session's end and the
// start's recovery of one a crash left open queue them in the write that
// clears those held rows (storage.SQLiteStore.EndSession).
type NoticeStore interface {
	PendingUnheardNotices() ([]storage.UnheardNotice, error)
	ForgetUnheardNotice(key string) error
}

// unheardNoticeKept bounds how long the unit keeps sending a notice its
// agent does not take, so the queue holds no row for an agent that never
// comes back. Both of its bounds apply after a failed send, so every notice
// is tried at least once, however long it waited for the voice to come on:
// a notice is retired once unheardNoticeKept has passed since it was queued,
// over any number of restarts, and one whose queued time cannot be read is
// retired once this run has been trying it for unheardNoticeKept. The span
// is Envoy's documented retention of a stored message, which README.md
// states twice ("Envoy keeps messages for 72 hours", and "Envoy keeps every
// event for 72 hours"), and which is as long as a notice placed now would
// wait to be read. Envoy's "gone" is no bound: it reports a session gone an
// hour after its last registration, and a session resumed under that id
// registers again (legion-envoy, the registry's gone horizon), so a notice
// dropped on a gone answer would be lost to an agent that comes back.
const unheardNoticeKept = 72 * time.Hour

// unheardNoticeRetry is how long a round that could not place a notice waits
// before it tries again, while the Envoy session stays open: a meeting's end
// and an Envoy open are too rare to carry an agent through one outage.
const unheardNoticeRetry = 5 * time.Minute

// NewUnheardNotices is the outbox of the notices store owes, sent through
// send, or through answer for a message Dispatch delivered, which names no
// Envoy session (OutboxConfig.Answer). A notice is kept while its send
// fails, and dropped once it is stored or a failed send finds it past
// unheardNoticeKept, whichever way it goes. A nil clock is the wall clock,
// which the unit runs on; a test gives its own. goWork runs each retry as a
// piece of work (OutboxConfig.Go); nil runs it on the timer's goroutine.
func NewUnheardNotices(store NoticeStore, send MessageSender, answer DispatchAnswer, clock LoopTime, goWork func(func(context.Context)), logf func(format string, args ...any)) *Outbox {
	return NewOutbox(&OutboxConfig{
		Queue:  noticeQueue{store: store},
		Send:   send,
		Answer: answer,
		Keep: func(message *QueuedMessage, attempt SendAttempt) bool {
			if attempt.Err == nil {
				return false
			}
			// After a failed send, a notice is retired once three days
			// have passed since it was queued, over any restart. A queued
			// time that cannot be read is no bound: the time this run has
			// been trying the notice retires it instead.
			if !message.QueuedAt.IsZero() && attempt.At.Sub(message.QueuedAt) > unheardNoticeKept {
				return false
			}
			return attempt.Trying <= unheardNoticeKept
		},
		Retry: unheardNoticeRetry,
		Clock: clock,
		Go:    goWork,
		Logf:  logf,
	})
}

// noticeQueue is the store's notice queue as an outbox reads it.
type noticeQueue struct{ store NoticeStore }

func (q noticeQueue) PendingMessages() ([]QueuedMessage, error) {
	notices, err := q.store.PendingUnheardNotices()
	if err != nil {
		return nil, err
	}
	messages := make([]QueuedMessage, 0, len(notices))
	for i := range notices {
		notice := &notices[i]
		message := QueuedMessage{
			Key: notice.Key, Target: notice.Target, InReplyTo: notice.EventID,
			Text: notice.Text, QueuedAt: notice.QueuedAt,
		}
		if to := notice.Dispatch; to != nil {
			message.Dispatch = &envoy.DispatchDelivery{Comment: to.Comment, ID: to.ID, Attempt: to.Attempt, Target: to.Target}
		}
		messages = append(messages, message)
	}
	return messages, nil
}

func (q noticeQueue) ForgetMessage(key string) error { return q.store.ForgetUnheardNotice(key) }
