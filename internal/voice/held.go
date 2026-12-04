package voice

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

const heldFlashTime = time.Minute

var errReplyStillSending = errors.New("voice: reply names a message still being sent")

// Deliver acknowledges a message only after its record and any current voice
// context have been accepted, or after the sender was notified of its loss.
func (l *Loop) Deliver(ctx context.Context, message *envoy.Message) error {
	if message == nil {
		return errors.New("voice: cannot deliver a nil message")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.heldMu.Lock()
	locked := true
	defer func() {
		if locked {
			l.heldMu.Unlock()
		}
	}()
	unlock := func() { locked = false; l.heldMu.Unlock() }

	rec := l.cfg.Recorder
	if rec != nil && message.EventID != "" {
		existing, found, err := rec.VoiceReplyByEvent(message.EventID)
		if errors.Is(err, storage.ErrVoiceItemErased) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("voice: find delivered reply: %w", err)
		}
		if found {
			unlock()
			return l.retryHeldContext(ctx, &existing)
		}
	}
	var original storage.VoiceItem
	var found bool
	if message.InReplyTo != "" {
		if rec == nil {
			return errors.New("voice: no recorder for delivered reply")
		}
		// Read Sending first: the message row can commit immediately after a
		// send finishes, between these two reads.
		sending := l.cfg.Tools != nil && l.cfg.Tools.Sending()
		var err error
		original, found, err = rec.VoiceItemByEvent(message.InReplyTo)
		if err != nil {
			return fmt.Errorf("voice: find replied-to message: %w", err)
		}
		if !found {
			if sending {
				return errReplyStillSending
			}
			return l.notice(ctx, message, "Nobody in the room heard this message. Its meeting was deleted or the original message is unknown; do not quote a deleted meeting.")
		}
	}

	sessionID := l.sessionNow()
	if !found && sessionID == "" {
		l.logf("voice: message %s from %s arrived with no recording meeting", message.EventID, message.SourceSession)
		return l.notice(ctx, message, "No meeting is recording on the office recorder, so nobody heard this message")
	}
	if rec == nil {
		return errors.New("voice: no recorder for delivered message")
	}
	item := storage.VoiceItem{SessionID: sessionID, Kind: "reply", At: message.IssuedAt, Text: message.Text, EventID: message.EventID, Target: message.SourceSession}
	if item.At.IsZero() {
		item.At = l.now()
	}
	if found {
		item.SessionID, item.Exchange = original.SessionID, original.Exchange
		id := original.ID
		item.ReplyTo = &id
	} else {
		l.mu.Lock()
		if l.ex != nil && l.ex.bound && l.ex.sessionID == sessionID {
			item.Exchange = l.ex.n
		} else {
			item.Exchange = l.numbers[sessionID]
		}
		l.mu.Unlock()
	}
	item.Held = item.SessionID == sessionID && sessionID != ""
	id, inserted, err := rec.AddVoiceItem(item)
	if errors.Is(err, storage.ErrVoiceItemErased) {
		return nil
	}
	if inserted {
		if l.cfg.Notify != nil {
			l.cfg.Notify(EventRecordUpdated, item.SessionID)
		}
		if item.Held {
			// The recorder may have ended the session after sessionNow was
			// read and stored this reply with Held cleared.
			var persisted storage.VoiceItem
			var found bool
			var readErr error
			if item.EventID != "" {
				persisted, found, readErr = rec.VoiceReplyByEvent(item.EventID)
			} else {
				var items []storage.VoiceItem
				items, readErr = rec.VoiceItems(item.SessionID)
				for i := range items {
					if items[i].ID == id && items[i].Kind == "reply" {
						persisted, found = items[i], true
						break
					}
				}
			}
			if errors.Is(readErr, storage.ErrVoiceItemErased) {
				return nil
			}
			if readErr != nil {
				return fmt.Errorf("voice: read delivered reply: %w", readErr)
			}
			if !found {
				return errors.New("voice: stored reply disappeared")
			}
			item = persisted
			if item.Held {
				l.announceHeld(item.SessionID)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("voice: record delivered message: %w", err)
	}
	if !inserted {
		existing, found, err := rec.VoiceReplyByEvent(message.EventID)
		if errors.Is(err, storage.ErrVoiceItemErased) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("voice: read delivered reply: %w", err)
		}
		if !found {
			return errors.New("voice: stored reply disappeared")
		}
		unlock()
		return l.retryHeldContext(ctx, &existing)
	}
	unlock()
	if item.Held && l.sessionNow() == item.SessionID {
		return l.deliverContext(ctx, item.SessionID, item.Text)
	}
	return nil
}

func (l *Loop) retryHeldContext(ctx context.Context, item *storage.VoiceItem) error {
	if item.Held && item.SessionID == l.sessionNow() {
		return l.deliverContext(ctx, item.SessionID, item.Text)
	}
	return nil
}

func (l *Loop) notice(ctx context.Context, m *envoy.Message, text string) error {
	if l.cfg.Notice == nil {
		return errors.New("voice: no Envoy notice sender")
	}
	if err := l.cfg.Notice(ctx, m.SourceSession, m.EventID, text); err != nil {
		return fmt.Errorf("voice: send delivery notice: %w", err)
	}
	return nil
}

// deliverContext joins the conversation's ordered operation queue and waits
// for its result: an Envoy retry repeats this step without another announcement.
func (l *Loop) deliverContext(ctx context.Context, sessionID, text string) error {
	l.mu.Lock()
	var target *talk
	for _, tk := range l.talks {
		if !tk.closing && !tk.ended && !tk.noRows && l.sessionOfTalkLocked(tk) == sessionID {
			target = tk
			if tk.inExchange {
				break
			}
		}
	}
	if target == nil {
		l.mu.Unlock()
		return nil
	}
	result := make(chan error, 1)
	callCtx, cancel := context.WithTimeout(ctx, loopVoiceWait)
	defer cancel()
	target.ops.push(func() {
		l.mu.Lock()
		invalid := target.closing || target.ended || target.noRows || l.sessionNow() != sessionID
		l.mu.Unlock()
		if invalid {
			result <- errors.New("voice: meeting changed before held context was delivered")
			return
		}
		result <- target.conv.Context(callCtx, heldAnswerContext+"\n"+text)
	})
	l.mu.Unlock()
	select {
	case err := <-result:
		if err != nil {
			return fmt.Errorf("voice: deliver held context: %w", err)
		}
		return nil
	case <-callCtx.Done():
		return callCtx.Err()
	case <-target.stopped:
		return errors.New("voice: conversation closed before held context was delivered")
	}
}

func (l *Loop) announceHeld(sessionID string) {
	l.mu.Lock()
	defer l.unlock()
	if l.closed || l.sessionNow() != sessionID || l.offLocked() {
		return
	}
	l.heldGeneration++
	l.heldFor = sessionID
	generation := l.heldGeneration
	if l.heldTimer != nil {
		l.heldTimer.Stop()
	}
	if !l.heldLit && l.cfg.Waiting != nil {
		l.cfg.Waiting.On()
		l.heldLit = true
	}
	l.heldTimer = l.after(heldFlashTime, func() {
		l.mu.Lock()
		defer l.unlock()
		if l.heldGeneration == generation {
			l.clearHeldLightLocked()
		}
	})
	if l.cfg.Red != nil && l.cfg.Red() {
		l.playWhenLocked(AnswerChime(), func(at monoclock.Stamp) {
			l.mu.Lock()
			defer l.unlock()
			l.timingLocked("answer_chime", sessionID, at)
		}, l.cfg.Red)
	}
	l.timingLocked("answer_ready", sessionID, monoclock.Now())
	l.notifyLocked(EventAnswerReady, sessionID)
}

func (l *Loop) clearHeldLightLocked() {
	l.heldGeneration++
	l.heldFor = ""
	if l.heldTimer != nil {
		l.heldTimer.Stop()
		l.heldTimer = nil
	}
	if l.heldLit && l.cfg.Waiting != nil {
		l.cfg.Waiting.Off()
		l.heldLit = false
	}
}
