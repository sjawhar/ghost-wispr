package voice

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
	l.mu.Lock()
	l.heldChanged = map[string]bool{}
	l.mu.Unlock()
	// The map is let go while heldMu is still held, so the next delivery's
	// map is never the one let go.
	release := func() {
		l.mu.Lock()
		l.heldChanged = nil
		l.mu.Unlock()
		l.heldMu.Unlock()
	}
	locked := true
	defer func() {
		if locked {
			release()
		}
	}()
	unlock := func() { locked = false; release() }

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
			if err := l.announceReply(&existing); err != nil {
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
	id, inserted, err := rec.AddVoiceItem(item)
	if errors.Is(err, storage.ErrVoiceItemErased) {
		return nil
	}
	if inserted && item.Held {
		// Words the voice said after the message came, before its row was
		// written, say it too.
		l.mu.Lock()
		l.markSaidLaterLocked(item.SessionID)
		l.unlock()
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
			if err := l.announceReply(&item); err != nil {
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
		if err := l.announceReply(&existing); err != nil {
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
// The caller holds heldMu, which serializes delivery of replies in this loop,
// and heldChanged is its delivery's.
func (l *Loop) announceReply(item *storage.VoiceItem) error {
	l.mu.Lock()
	pending, alreadyScheduled := l.pendingAnnouncements[item.ID]
	if !alreadyScheduled {
		if !item.Held || item.AnnouncedAt != nil || l.closed || l.sessionNow() != item.SessionID || l.offLocked() || l.cfg.Red == nil || !l.cfg.Red() {
			l.unlock()
			return nil
		}
		if l.heldChanged[item.SessionID] {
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

// heldChangedLocked records, for the delivery under way, that sessionIDs
// ended or were deleted: its reply in one of them is then not announced.
func (l *Loop) heldChangedLocked(sessionIDs ...string) {
	if l.heldChanged == nil {
		return
	}
	for _, id := range sessionIDs {
		l.heldChanged[id] = true
	}
}

func (l *Loop) clearPendingAnnouncementsLocked(sessionID string) {
	for id, pending := range l.pendingAnnouncements {
		if pending.sessionID == sessionID {
			delete(l.pendingAnnouncements, id)
		}
	}
}

// cancelHeldSessionLocked cuts queued answer sounds and the waiting light
// belonging to this session, without waiting for the recorder, and no other
// session's sound.
func (l *Loop) cancelHeldSessionLocked(sessionID string) {
	if l.heldFor == sessionID {
		l.clearHeldLightLocked()
	}
	if sessionID != "" {
		l.cutSoundsLocked(func(s *loopSound) bool { return s.sessionID == sessionID })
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

// heardFragment is a fragment of the voice's words, and when it came.
type heardFragment struct {
	at   time.Time
	text string
}

// saidStatus says which of the voice's runs count as said, by their delivery
// status: the runs the room heard (confirmed), the runs whose hearing it
// never confirmed (unknown), and the runs not decided yet (pending): GPT-Live
// confirms words only after 2 s with no sound, so a meeting can end, or the
// unit stop, before it decides the last words. A held run's words never
// played.
func saidStatus(status string) bool {
	return status == "" || status == storage.VoiceDeliveryUnknown || status == storage.VoiceDeliveryPending
}

// voiceRuns are the words of runs whose fragments count, each by its
// delivery status (deliveryStatus): adjacent fragments of one speech join,
// since GPT-Live decides each fragment on its own and a word can span two. A
// fragment that does not count ends a run.
func voiceRuns(runs []*loopSaid, counts func(status string) bool) [][]heardFragment {
	var joined [][]heardFragment
	var run []heardFragment
	speech := uint64(0)
	flush := func() {
		if len(run) > 0 {
			joined = append(joined, run)
		}
		run = nil
	}
	for _, said := range runs {
		for _, f := range said.fragments {
			if !counts(deliveryStatus(f.outcome)) {
				flush()
				continue
			}
			if len(run) > 0 && f.speech != speech {
				flush()
			}
			speech = f.speech
			run = append(run, heardFragment{at: f.at, text: f.text})
		}
	}
	flush()
	return joined
}

// holdsMessage reports whether the words of runs that came after at hold the
// content of text (holdsContent), joined within each run. The runs are one
// exchange's: the words of separate answers never add up to a message.
func holdsMessage(runs [][]heardFragment, text string, at time.Time) bool {
	said := make(map[string]bool)
	for _, run := range runs {
		var joined strings.Builder
		for _, f := range run {
			if f.at.After(at) {
				joined.WriteString(f.text)
			}
		}
		for w := range contentWords(joined.String()) {
			said[w] = true
		}
	}
	return holdsContent(said, contentWords(text))
}

// heardSpeech is what the room heard of one speech of the voice, and when the
// voice began the speech, with words that the room heard or not.
type heardSpeech struct {
	began time.Time
	words []heardFragment
}

// heardHeldLocked ends, once the writes queued before are done, each held
// result of ex's recorder session that the room has now heard from the
// voice: the words of ex confirmed heard hold its content (heardRows), whether
// the voice said it on "Wispr, go ahead" or told it in an answer. An ended
// result waits for nobody: the voice is no longer told of it, and with none
// left waiting LED 2 stops.
// Adjacent confirmed runs of one speech are one run: GPT-Live decides each
// fragment on its own, and a word can span two.
func (l *Loop) heardHeldLocked(ex *loopExchange) {
	rec, sessionID := l.cfg.Recorder, l.sessionOfExchangeLocked(ex)
	if rec == nil || sessionID == "" || ex.deleted {
		return
	}
	began := make(map[uint64]time.Time)
	var heard []heardSpeech
	var last *loopSaid // the run before, if the next can go on in it
	for _, said := range ex.said {
		if _, ok := began[said.speech]; !ok {
			began[said.speech] = said.at
		}
		if said.status != "" || len(said.fragments) == 0 {
			last = nil
			continue
		}
		if last == nil || last.speech != said.speech {
			heard = append(heard, heardSpeech{began: began[said.speech]})
		}
		last = said
		for _, f := range said.fragments {
			words := &heard[len(heard)-1].words
			*words = append(*words, heardFragment{at: f.at, text: f.text})
		}
	}
	if len(heard) == 0 {
		return
	}
	told := ex.talk.tellings
	l.effects.push(func() {
		l.storeOwed()
		l.endHeardResults(rec, sessionID, heard, told)
	})
}

// endHeardResults ends each held result of sessionID (storage.HeldResults) that
// the speeches in heard, of one exchange, told the room (heardRows), and stops
// LED 2 when no announced result of the session waits any more and none was
// announced meanwhile. The room can hear a result before its voice has said all
// of it: then only what it heard ends, and the rest waits. told are the reads of
// the record for that exchange's conversation, nil for none known.
func (l *Loop) endHeardResults(rec Recorder, sessionID string, heard []heardSpeech, told *tellings) {
	l.mu.Lock()
	generation := l.heldGeneration
	var reads []*telling
	if told != nil {
		reads = slices.Clone(told.reads)
	}
	l.mu.Unlock()
	items, err := rec.VoiceItems(sessionID)
	if err != nil {
		l.logf("voice: read the held results the room may have heard: %v", err)
		return
	}
	ended, waiting := false, false
	for _, result := range storage.HeldResults(items) {
		var rows, answer []*storage.VoiceItem // result's rows, and with those of its answer that ended
		for i := range items {
			if slices.Contains(result.IDs, items[i].ID) {
				rows = append(rows, &items[i])
			}
		}
		for i := range items {
			if it := &items[i]; it.ID == rows[0].ID || it.Kind == "said" && rows[0].Kind == "said" &&
				it.Exchange == rows[0].Exchange && it.Speech == rows[0].Speech {
				answer = append(answer, it)
			}
		}
		n := 0 // how many of rows end
		// One that begins no word goes with the row before it, which ended.
		if i := slices.Index(answer, rows[0]); i > 0 && answer[i-1].Status == storage.VoiceDeliveryHeld && !beginsWord(answer[i-1].Text, rows[0].Text) {
			n = 1
		}
		for more := 1; more > 0 && n < len(rows); n += more {
			more = heardRows(rows[n:], answer, heard, reads)
		}
		// LED 2 is not lit for an answer with nothing decided: it lights when
		// the answer is decided to wait.
		waiting = waiting || slices.ContainsFunc(rows[n:], func(row *storage.VoiceItem) bool { return row.Status != storage.VoiceDeliveryPending })
		if n == 0 {
			continue
		}
		if err := rec.ClearHeldResult(result.IDs[:n]); err != nil {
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

// spokenRunsLocked are the runs of the voice's words that say a held message
// of sessionID (saidStatus), one list for each exchange of the meeting: those
// of conversations gone (spoken), and those of each exchange bound to it of a
// conversation the loop still holds. Runs a deletion took out of their
// exchange (gone) count too: the voice said their words.
func (l *Loop) spokenRunsLocked(sessionID string) [][][]heardFragment {
	exchanges := slices.Clone(l.spoken[sessionID])
	for _, tk := range l.talks {
		for _, ex := range tk.exchanges {
			if !ex.bound || ex.sessionID != sessionID {
				continue
			}
			if runs := voiceRuns(slices.Concat(ex.gone, ex.said), saidStatus); len(runs) > 0 {
				exchanges = append(exchanges, runs)
			}
		}
	}
	return exchanges
}

// markSaidLaterLocked queues a write of the said marks of sessionID's held
// messages (markSaidNow), so that a start that recovers the meeting after a
// crash decides as its end would have. A write queued that has not read the
// voice's words yet reads them as they are when it runs, so it takes no
// second one.
func (l *Loop) markSaidLaterLocked(sessionID string) {
	rec := l.cfg.Recorder
	if _, kept := l.spoken[sessionID]; rec == nil || !kept || l.markQueued[sessionID] {
		return
	}
	if l.markQueued == nil {
		l.markQueued = make(map[string]bool)
	}
	l.markQueued[sessionID] = true
	l.effects.push(func() { l.markSaidNow(rec, sessionID) })
}

// markSaidNow sets the said mark of each held message of sessionID to whether
// the voice's words say it now (spokenRunsLocked, markSaid), and reports
// whether the write succeeded. markMu orders the writers, so words read later
// are never overwritten by words read before them.
func (l *Loop) markSaidNow(rec Recorder, sessionID string) bool {
	l.markMu.Lock()
	defer l.markMu.Unlock()
	l.mu.Lock()
	delete(l.markQueued, sessionID)
	exchanges := l.spokenRunsLocked(sessionID)
	// This leaves l.later to the code that queued it: run here, it would
	// hold markMu, which the end's hook waits for.
	l.mu.Unlock()
	var err error
	for range 2 {
		if err = l.markSaid(rec, sessionID, exchanges); err == nil {
			return true
		}
		l.logf("voice: mark the held messages the voice said in session %s: %v", sessionID, err)
	}
	return false
}

// markSaid sets the said mark of each held message of sessionID to whether
// the counted runs of one of exchanges hold it (holdsMessage), each list an
// exchange's: the end's write queues a notice for each held message still
// unmarked (storage.SQLiteStore.SetHeldSaid). A message whose stored time
// cannot be read is compared with every word of each exchange, so that no
// notice says nobody heard a message the voice said. It writes nothing when
// no mark changes.
func (l *Loop) markSaid(rec Recorder, sessionID string, exchanges [][][]heardFragment) error {
	replies, err := rec.HeldReplies(sessionID)
	if err != nil {
		return err
	}
	var said []int64
	changed := false
	for _, reply := range replies {
		if reply.AtErr != nil && len(exchanges) > 0 {
			l.logf("voice: held message %d of session %s has a stored time that cannot be read, so every word the voice said counts for it: %v",
				reply.ID, sessionID, reply.AtErr)
		}
		saysIt := slices.ContainsFunc(exchanges, func(runs [][]heardFragment) bool {
			return holdsMessage(runs, reply.Text, reply.At)
		})
		if saysIt {
			said = append(said, reply.ID)
		}
		changed = changed || saysIt != reply.Said
	}
	if !changed {
		return nil
	}
	return rec.SetHeldSaid(sessionID, said)
}

// heardRows is how many of rows, the rows of one answer that wait in their
// order, the room heard: the first ones whose content the words in heard hold
// (holdsContent), of the speeches whose voice can have said them. A voice says
// what it was told: of an answer that it was told (told) before it began a
// speech, the speech can end the words that the last such telling had, and none
// that the answer's own voice said later. A voice that was not told any word of
// answer can give the same answer by itself: its speech can end the rows that
// came before its first word after the answer began. The words that one speech
// can end are judged together: most of them end them all.
func heardRows(rows, answer []*storage.VoiceItem, heard []heardSpeech, told []*telling) int {
	began := answer[0].At
	content := false // answer has words that carry content
	for _, row := range answer {
		if row.At.Before(began) {
			began = row.At
		}
		content = content || len(contentWords(row.Text)) > 0
	}
	ends := make([]int, len(heard)) // how many of rows each speech can end
	for i := range heard {
		can := heard[i].canEnd(answer, began, told)
		for n := ends[i]; n < len(rows) && (can(rows[n]) || n > 0 && !beginsWord(rows[n-1].Text, rows[n].Text)); n++ {
			ends[i] = n + 1
		}
	}
	for n := slices.Max(ends); n > 0; n-- {
		if !slices.Contains(ends, n) {
			continue
		}
		var said, text strings.Builder
		for i := range heard {
			if ends[i] < n {
				continue
			}
			for _, f := range heard[i].words {
				if f.at.After(began) {
					said.WriteString(f.text)
				}
			}
			said.WriteString(" ")
		}
		for _, row := range rows[:n] {
			text.WriteString(row.Text)
		}
		held := contentWords(text.String())
		if len(held) == 0 && content {
			// The rest of an answer that says more: "at" alone has to be heard.
			held = spokenWords(text.String())
		}
		if holdsContent(spokenWords(said.String()), held) {
			return n
		}
	}
	return 0
}

// canEnd reports which rows of answer, which began at began, the speech can end
// when the room hears it: what its voice was told of answer by the last telling
// before the speech, or else what came before its first word after began.
func (speech *heardSpeech) canEnd(answer []*storage.VoiceItem, began time.Time, told []*telling) func(row *storage.VoiceItem) bool {
	for _, read := range slices.Backward(told) {
		if read.at.After(speech.began) {
			continue
		}
		if slices.ContainsFunc(answer, func(row *storage.VoiceItem) bool { _, ok := read.rows[row.ID]; return ok }) {
			return func(row *storage.VoiceItem) bool { return read.told(answer, row) }
		}
	}
	first := slices.IndexFunc(speech.words, func(f heardFragment) bool { return f.at.After(began) })
	return func(row *storage.VoiceItem) bool { return first >= 0 && row.At.Before(speech.words[first].at) }
}

// holdsContent reports whether said holds more than half of held's words,
// or any word when held has none: no words can hold most of none.
func holdsContent(said, held map[string]bool) bool {
	if len(held) == 0 {
		return len(said) > 0
	}
	matched := 0
	for w := range held {
		if said[w] {
			matched++
		}
	}
	return 2*matched > len(held)
}

// contentWords are the words of text (spokenWords) that carry its content: none
// of the words any sentence has (fillerWords).
func contentWords(text string) map[string]bool {
	words := spokenWords(text)
	maps.DeleteFunc(words, func(w string, _ bool) bool { return fillerWords[w] })
	return words
}

// spokenWords are the words of text in lower case, split at whatever is no
// letter or digit, each digit spelled as a word of its own ("4592" is four,
// five, nine and two, as the voice writes a key it says).
func spokenWords(text string) map[string]bool {
	words := make(map[string]bool)
	var word strings.Builder
	flush := func() {
		if word.Len() > 0 {
			words[word.String()] = true
		}
		word.Reset()
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= '0' && r <= '9':
			flush()
			words[digitWords[r-'0']] = true
		case unicode.IsLetter(r):
			word.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return words
}

// beginsWord reports whether a word begins in text, which comes after before in
// an answer: not in a full stop, nor in the end of a word that before begins, as
// "oke," after " artich".
func beginsWord(before, text string) bool {
	inWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	last, _ := utf8.DecodeLastRuneInString(before)
	in := inWord(last)
	for _, r := range text {
		if r == '\'' || r == '\u2019' { // "'s" goes on in the word before
			continue
		}
		if inWord(r) && !in {
			return true
		}
		in = inWord(r)
	}
	return false
}

var digitWords = [...]string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine"}

// fillerWords are words a sentence has whatever it says: they carry none of its
// content.
var fillerWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "but": true, "so": true, "of": true,
	"to": true, "in": true, "on": true, "at": true, "by": true, "for": true, "with": true, "from": true,
	"as": true, "is": true, "are": true, "was": true, "were": true, "be": true, "been": true, "it": true,
	"its": true, "s": true, "this": true, "that": true, "i": true, "you": true, "we": true, "they": true,
	"he": true, "she": true, "there": true, "has": true, "have": true, "had": true, "will": true, "now": true,
}
