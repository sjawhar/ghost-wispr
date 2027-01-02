package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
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
	l.mu.Lock()
	epoch := l.heldEpoch
	l.mu.Unlock()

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
			if err := l.announceReply(&existing, epoch); err != nil {
				return err
			}
			unlock()
			return l.retryHeldContext(ctx, &existing)
		}
	}
	var original storage.VoiceItem
	var found, answersAsk bool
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
			// A person's answer to an ask the voice opened (ask_person)
			// comes in reply to the ask, which no message of the record
			// names: the write that opened it keeps the ask in its link. It
			// is taken as a person's Dispatch message is, for the meeting
			// recording now, whichever meeting opened the ask.
			_, answersAsk, err = rec.VoiceAskByID(message.InReplyTo)
			if err != nil {
				return fmt.Errorf("voice: find the ask an answer is to: %w", err)
			}
		}
		if !found && !answersAsk {
			if sending {
				return errReplyStillSending
			}
			unlock() // telling a sender, either way, is a network call
			return l.notice(ctx, message, "Nobody in the room heard this message. Its meeting was deleted or the original message is unknown; do not quote a deleted meeting.")
		}
		// A moved question keeps its first answer; a message the voice sent
		// takes each reply by event ID.
		if original.MovedQuestion() {
			answered, err := hasReply(rec, &original)
			if err != nil {
				return fmt.Errorf("voice: find the replies to a moved question: %w", err)
			}
			if answered {
				l.logf("voice: message %s from %s answers a question the Concierge asked, which keeps its first answer", message.EventID, message.SourceSession)
				return nil
			}
		}
	}

	sessionID := l.sessionNow()
	if !found && sessionID == "" {
		if answersAsk {
			l.logf("voice: message %s answers the ask %s that the voice opened, and arrived with no recording meeting", message.EventID, message.InReplyTo)
		} else {
			l.logf("voice: message %s from %s arrived with no recording meeting", message.EventID, message.SourceSession)
		}
		unlock() // telling a sender, either way, is a network call
		return l.notice(ctx, message, storage.NoMeetingNotice)
	}
	if rec == nil {
		return errors.New("voice: no recorder for delivered message")
	}
	// A reply is timed when it reached the unit, on the unit's clock, as the
	// room's words and the voice's are: its IssuedAt is the sender's clock,
	// and a few seconds of skew would count words said before it arrived as
	// its hearing, or miss those said just after (endHeardResults).
	item := storage.VoiceItem{SessionID: sessionID, Kind: "reply", At: l.now(), Text: message.Text, EventID: message.EventID, Target: message.SourceSession}
	if message.Followed {
		item.Target = "" // the agent that caused the event sent the voice nothing
	} else if to := message.Dispatch; to != nil {
		// Its sender is told there, if its meeting ends with nobody having
		// asked for it (storage, queueUnheardNotices).
		item.Dispatch = &storage.DispatchAddress{Comment: to.Comment, ID: to.ID, Attempt: to.Attempt, Target: to.Target}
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
	if item.Held {
		// Before the insert: the voice can say the message only once its row
		// is stored, so each word it says of it begins a said run after it
		// (saidLocked).
		l.mu.Lock()
		l.heldAt = item.At
		l.mu.Unlock()
	}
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
			if !item.Held {
				// The end committed after sessionNow was read: the write
				// stored the message unheld in the ended meeting and queued
				// its notice (storage, AddVoiceItem). The outbox sends it
				// on its own time, so this delivery does not wait behind a
				// round in flight.
				l.logf("voice: message %s from %s arrived as its meeting ended", message.EventID, message.SourceSession)
				unlock()
				l.cfg.Unheard.SendSoon()
				return nil
			}
			if err := l.announceReply(&item, epoch); err != nil {
				return err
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
		if err := l.announceReply(&existing, epoch); err != nil {
			return err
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

// hasReply reports whether the record holds a reply to message.
func hasReply(rec Recorder, message *storage.VoiceItem) (bool, error) {
	items, err := rec.VoiceItems(message.SessionID)
	if err != nil {
		return false, err
	}
	for i := range items {
		if items[i].Kind == "reply" && items[i].ReplyTo != nil && *items[i].ReplyTo == message.ID {
			return true, nil
		}
	}
	return false, nil
}

// retryHeldContext repeats a delivery of item, which the record already
// holds. A held item goes to its meeting's voice again. One stored unheld
// may owe its agent a notice that no round has sent: the write that stored
// it queued the notice, and the delivery that made that write can have
// failed before it started the send (a read of the stored message that
// failed), so this one starts it, as that delivery would have.
func (l *Loop) retryHeldContext(ctx context.Context, item *storage.VoiceItem) error {
	if !item.Held {
		l.cfg.Unheard.SendSoon()
		return nil
	}
	if item.SessionID == l.sessionNow() {
		return l.deliverContext(ctx, item.SessionID, item.Text)
	}
	return nil
}

// notice tells whoever sent m that nobody heard it: in Dispatch for a message
// Dispatch delivered, else in the sender's Envoy session. Either is a network
// call, so the caller has released heldMu before it.
func (l *Loop) notice(ctx context.Context, m *envoy.Message, text string) error {
	if m.Followed {
		l.logf("voice: message %s is a Dispatch event the voice only follows, so nobody is told that nobody heard it", m.EventID)
		return nil
	}
	if m.Dispatch != nil {
		if l.cfg.Answer == nil {
			return errors.New("voice: no Dispatch answer sender")
		}
		if err := l.cfg.Answer(ctx, m.Dispatch, text); err != nil {
			return fmt.Errorf("voice: answer in Dispatch: %w", err)
		}
		return nil
	}
	if m.SourceSession == "" {
		// Nobody is named to tell. A notice to nobody fails, and a message
		// the voice does not take comes again for ever, with the Envoy
		// session's resume point pinned below it.
		l.logf("voice: message %s names no sender, so nobody can be told that nobody heard it", m.EventID)
		return nil
	}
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

type pendingReplyAnnouncement struct {
	sessionID string
	at        time.Time
}

// announceReply schedules the notification before persisting its marker, so
// consent never waits on storage. A failed marker write is retried without a
// second notification in this process; a crash before that write can repeat it.
// The caller holds heldMu, which serializes delivery of replies in this loop.
func (l *Loop) announceReply(item *storage.VoiceItem, epoch uint64) error {
	l.mu.Lock()
	pending, alreadyScheduled := l.pendingAnnouncements[item.ID]
	if !alreadyScheduled {
		if !item.Held || item.AnnouncedAt != nil || l.closed || l.sessionNow() != item.SessionID || l.offLocked() || l.cfg.Red == nil || !l.cfg.Red() {
			l.unlock()
			return nil
		}
		if l.heldEpoch != epoch {
			l.unlock()
			return errors.New("voice: meeting changed while reading the held reply")
		}
		pending = pendingReplyAnnouncement{sessionID: item.SessionID, at: l.now()}
		if l.pendingAnnouncements == nil {
			l.pendingAnnouncements = make(map[int64]pendingReplyAnnouncement)
		}
		l.pendingAnnouncements[item.ID] = pending
		l.signalHeldLocked(item.SessionID, true)
	}
	l.unlock()

	_, err := l.cfg.Recorder.MarkVoiceReplyAnnounced(item.ID, pending.at)
	if err != nil {
		return fmt.Errorf("voice: mark reply announced: %w", err)
	}
	l.mu.Lock()
	delete(l.pendingAnnouncements, item.ID)
	l.unlock()
	return nil
}

func (l *Loop) clearPendingAnnouncementsLocked(sessionID string) {
	for id, pending := range l.pendingAnnouncements {
		if pending.sessionID == sessionID {
			delete(l.pendingAnnouncements, id)
		}
	}
}

// cancelHeldSessionLocked cuts queued answer sounds and the waiting light
// belonging to this session, without waiting for the recorder.
func (l *Loop) cancelHeldSessionLocked(sessionID string) {
	if l.heldFor == sessionID {
		l.clearHeldLightLocked()
	}
	cancelled := false
	for sound := range l.sounds {
		if sound.sessionID == sessionID && sessionID != "" {
			sound.cancel()
			delete(l.sounds, sound)
			cancelled = true
		}
	}
	if cancelled && l.cfg.Output != nil {
		l.cfg.Output.Cancel(audio.InputChime)
	}
}

func (l *Loop) announceHeld(sessionID string) {
	l.mu.Lock()
	defer l.unlock()
	l.announceHeldLocked(sessionID)
}

func (l *Loop) announceHeldLocked(sessionID string) {
	if l.closed || l.sessionNow() != sessionID || l.offLocked() {
		return
	}
	l.signalHeldLocked(sessionID, l.cfg.Red != nil && l.cfg.Red())
}

func (l *Loop) signalHeldLocked(sessionID string, sound bool) {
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
	if sound {
		if s := l.playWhenLocked(AnswerChime(), func(at monoclock.Stamp) {
			l.mu.Lock()
			defer l.unlock()
			l.timingLocked("answer_chime", sessionID, at)
		}, l.cfg.Red, sessionID); s != nil {
			s.answer = true
		}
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

// heardFragment is a fragment of the voice's words that the room heard, and
// when it came.
type heardFragment struct {
	at   time.Time
	text string
}

// heardHeldLocked ends, once the writes queued before are done, each held
// result of ex's recorder session that the room has now heard from the
// voice: the words of ex confirmed heard that came after the result was held
// hold its content (storage.HoldsContent), whether the voice said it on
// "Wispr, go ahead" or told it in an answer. An ended result waits for
// nobody: the voice is no longer told of it, and with none left waiting
// LED 2 stops.
// Adjacent confirmed runs of one speech are one run: GPT-Live decides each
// fragment on its own, and a word can span two.
func (l *Loop) heardHeldLocked(ex *loopExchange) {
	rec := l.cfg.Recorder
	if rec == nil || !ex.bound || ex.sessionID == "" || ex.deleted {
		return
	}
	var heard [][]heardFragment
	var run []heardFragment
	speech := uint64(0)
	flush := func() {
		if len(run) > 0 {
			heard = append(heard, run)
		}
		run = nil
	}
	for _, said := range ex.said {
		if said.status != "" || len(said.fragments) == 0 {
			flush()
			continue
		}
		if len(run) > 0 && said.speech != speech {
			flush()
		}
		speech = said.speech
		for _, f := range said.fragments {
			run = append(run, heardFragment{at: f.at, text: f.text})
		}
	}
	flush()
	if len(heard) == 0 {
		return
	}
	sessionID := ex.sessionID
	l.effects.push(func() { l.endHeardResults(rec, sessionID, heard) })
}

// endHeardResults ends each held result of sessionID (storage.HeldResults)
// whose content the fragments of the runs in heard that came after it hold,
// joined within each run, and stops LED 2 when no result of the session waits
// any more and none was announced meanwhile.
func (l *Loop) endHeardResults(rec Recorder, sessionID string, heard [][]heardFragment) {
	l.mu.Lock()
	generation := l.heldGeneration
	l.mu.Unlock()
	items, err := rec.VoiceItems(sessionID)
	if err != nil {
		l.logf("voice: read the held results the room may have heard: %v", err)
		return
	}
	ended, waiting := false, false
	for _, result := range storage.HeldResults(items) {
		said := make(map[string]bool)
		for _, run := range heard {
			var text strings.Builder
			for _, f := range run {
				if f.at.After(result.At) {
					text.WriteString(f.text)
				}
			}
			for w := range storage.ContentWords(text.String()) {
				said[w] = true
			}
		}
		if !storage.HoldsContent(said, storage.ContentWords(result.Text)) {
			waiting = true
			continue
		}
		if err := rec.ClearHeldResult(result.IDs); err != nil {
			l.logf("voice: end a held result the room heard: %v", err)
			waiting = true
			continue
		}
		ended = true
	}
	if !ended {
		return
	}
	if l.cfg.Notify != nil {
		l.cfg.Notify(EventRecordUpdated, sessionID)
	}
	if waiting {
		return
	}
	l.mu.Lock()
	defer l.unlock()
	if l.heldGeneration == generation && l.heldFor == sessionID {
		l.clearHeldLightLocked()
	}
}
