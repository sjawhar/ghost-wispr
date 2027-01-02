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
	// A join and a leave are read before every other rule for a message:
	// before the no-recording notice, so an agent can join while nothing
	// records, and before the reply path, so a join sent as a reply to the
	// voice's own request is still a join. Neither is a held result: no
	// sound plays, LED 2 does not flash, and the meeting record keeps no
	// row of it.
	//
	// Only an agent's own session can join, so a message that names no
	// sender takes the ordinary path: a person's Dispatch message names
	// none (internal/envoy, dispatchText), and the room is meant to hear
	// it, whatever its words are.
	//
	// The sender names itself in source_session, and the Envoy listener
	// checks that name only for some callers (theorem-labs/legion,
	// packages/envoy/cmd/listener, brokerauth.go sessionNotBound, as of
	// 3b112e3c): a caller that proves a broker access token may send only
	// as the session the token names. A caller the listener admits by its
	// shared token, by OIDC or Google, or with no credential where it allows
	// that, may name any session, and this unit cannot tell which kind of
	// caller sent a message. So a join is as trusted as the least-checked
	// way onto the Envoy network: whoever takes it can join as any session,
	// or end that session's join with a LEAVE. The unit has no other
	// identity to use, and nothing here is a secret: a pointer holds no word
	// of the meeting, and the lines it names are served by the unit's API,
	// whose own rules decide who may read them.
	if command, ok := joinCommand(message.Text); ok && message.SourceSession != "" {
		return l.cfg.Joined.deliver(ctx, command, message.SourceSession, storage.MessageOrder{StreamID: message.StreamID, Seq: message.Seq})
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
		l.logf("voice: message %s from %s arrived with no recording meeting", message.EventID, message.SourceSession)
		return l.notice(ctx, message, "No meeting is recording on the office recorder, so nobody heard this message")
	}
	if rec == nil {
		return errors.New("voice: no recorder for delivered message")
	}
	// A reply is timed when it reached the unit, on the unit's clock, as the
	// room's words and the voice's are: its IssuedAt is the sender's clock,
	// and a few seconds of skew would count words said before it arrived as
	// its hearing, or miss those said just after (endHeardResults).
	item := storage.VoiceItem{SessionID: sessionID, Kind: "reply", At: l.now(), Text: message.Text, EventID: message.EventID, Target: message.SourceSession}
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

func (l *Loop) retryHeldContext(ctx context.Context, item *storage.VoiceItem) error {
	if item.Held && item.SessionID == l.sessionNow() {
		return l.deliverContext(ctx, item.SessionID, item.Text)
	}
	return nil
}

func (l *Loop) notice(ctx context.Context, m *envoy.Message, text string) error {
	if m.SourceSession == "" {
		// A person's Dispatch message names no sender session, so there is
		// nobody to tell. A notice to nobody fails, and a message the voice
		// does not take comes again for ever, with the Envoy session's resume
		// point pinned below it.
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
