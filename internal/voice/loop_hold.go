package voice

import (
	"cmp"
	"slices"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// What a delete that holds calls (Loop.HoldCalls) does to the exchange of these calls:
// when its quiet would have run out without the hold, and a wake that waits to know it.

// heldPause is how long a voice can do nothing and then go on with what a hold delayed: what
// it does after a longer pause is not late. wordsStart is how long the words of a wake can
// take to start a recording.
const (
	heldPause  = 3 * time.Second
	wordsStart = 2 * time.Second
)

// tooLate says whether words came once an exchange would have ended without the holds.
type tooLate int

const (
	inTime      tooLate = iota
	perhapsLate         // it depends on what the holds delayed, and the loop cannot know that
	late
)

// unheldQuiet follows the quiet of an exchange as it would be if no delete had held a
// call of it: its voice would have worked and spoken sooner, by as long as the holds
// lasted, and the room's words came when they came.
type unheldQuiet struct {
	heldFor time.Duration // how long the holds that ended lasted: the voice is late by that
	heldAt  time.Time     // when the last call that waits now came, zero for none
	behind  time.Duration // and how long for the first call of each hold: its answer is late by that
	firstAt time.Time     // when the first call that waits now came, zero for none
	before  time.Duration // how much of behind was before the voice got its last question
	last    time.Time     // the quiet counts from here, if the voice was late with all it did
	may     time.Time     // and from here, if it was not
	sees    bool          // it ran out as the voice worked, and goes on with that work
	said    []heardSpan   // what came since, and it is not known yet if it was in time
	idle    time.Time     // since when the voice does nothing, zero while it does
	owed    time.Time     // until then the voice can still answer a question that had waited
	ends    time.Time     // when the exchange's recording was told to have ended, zero if it was not
	now     tooLate       // what the room would say now
	sure    time.Time     // the quiet counts from here at least (surely)
	unsure  bool          // a word came in time by last, but not by sure
	alone   bool          // the voice speaks with no work before it, soon after an answer
	given   bool          // since the last look, the voice got a question that had waited, and another wake waits
}

// heardSpan is something that the room or the voice said.
type heardSpan struct {
	from, to time.Time
	wake     *waitingWake  // the wake that it is, nil for none
	asks     bool          // the voice can answer it, and it is not sure that it came in time
	behind   time.Duration // how late the voice said it, by the holds before it
}

// unheldNow is ex's unheldQuiet, which starts as the quiet is now.
func (ex *loopExchange) unheldNow() *unheldQuiet {
	if ex.unheld == nil {
		last := ex.deadline().Add(-ExchangeQuietWait)
		ex.unheld = &unheldQuiet{last: last, may: last, sure: last, sees: ex.working}
	}
	return ex.unheld
}

// hold makes a call of the voice wait from now on. That it came says that no call before
// it held the voice up. But what was said since can have come after that one's answer.
func (q *unheldQuiet) hold(now time.Time) {
	if q.firstAt.IsZero() {
		q.firstAt = now
	}
	if q.heldAt.IsZero() || len(q.said) == 0 {
		q.heldAt = now
	}
}

func (q *unheldQuiet) release(now time.Time) {
	if !q.heldAt.IsZero() {
		q.behind, q.firstAt = q.behind+now.Sub(q.firstAt), time.Time{}
		q.heldFor, q.heldAt = q.heldFor+now.Sub(q.heldAt), time.Time{}
	}
}

// heard takes in that the room spoke at t, with the waiting wake w or nil. voiced says that
// the exchange's voice hears it.
func (q *unheldQuiet) heard(t time.Time, w *waitingWake, voiced bool) {
	if w != nil && !q.ends.IsZero() && !t.Before(q.ends) {
		w.late = late
		return
	}
	q.said = append(q.said, heardSpan{from: t, to: t, wake: w, asks: voiced && !q.surelyOpen(t)})
}

// spoke takes in what the voice said. If a hold goes on, or none made it late, it said
// that when it would have.
func (q *unheldQuiet) spoke(from, to time.Time) {
	if q.heldFor == 0 || !q.heldAt.IsZero() {
		q.said = append(q.said, heardSpan{from: from, to: to, behind: q.behind})
		return
	}
	q.last, q.may = later(q.last, to.Add(-q.heldFor)), later(q.may, to)
	q.surely(to.Add(-q.behind))
}

// at is how far the voice would have come by now with its work.
func (q *unheldQuiet) at(now time.Time) time.Time {
	held := q.heldFor
	if !q.heldAt.IsZero() {
		held += now.Sub(q.heldAt)
	}
	return now.Add(-held)
}

// saidTo is up to when the voice, with every answer that a hold delayed, would have come
// by now.
func (q *unheldQuiet) saidTo(now time.Time) time.Time {
	behind := q.behind
	if !q.firstAt.IsZero() {
		behind += now.Sub(q.firstAt)
	}
	return now.Add(-behind)
}

// caughtUp says that what the voice does from now on is not late.
func (q *unheldQuiet) caughtUp() { q.heldFor, q.behind, q.before = 0, 0, 0 }

// surely takes in that the voice worked or spoke at t at the earliest. That does not count
// if it can be the answer to a word that came too late, or nobody asked for it: without
// the hold, the exchange was perhaps over by then.
func (q *unheldQuiet) surely(t time.Time) {
	if !q.alone && !slices.ContainsFunc(q.said, func(s heardSpan) bool { return s.asks }) {
		q.sure = later(q.sure, t)
	}
}

func (q *unheldQuiet) surelyOpen(t time.Time) bool { return t.Before(q.sure.Add(ExchangeQuietWait)) }

// quietAt reports whether the quiet had run out at t, if nothing came since last.
func (q *unheldQuiet) quietAt(t time.Time) bool { return !t.Before(q.last.Add(ExchangeQuietWait)) }

// look brings q up to now, as the voice speaks, works, or does neither. It sees work as
// quietWaited does: only work that goes on as the quiet runs out keeps it from ending.
func (q *unheldQuiet) look(now time.Time, speaks, works bool) {
	busy := speaks || works
	switch {
	case busy && !q.idle.IsZero(): // it begins
		if now.Sub(q.idle) >= heldPause && !now.Before(q.owed) {
			q.caughtUp()
		} else if q.heldFor > 0 && !works {
			q.alone = true
		}
		q.settle(now, false) // what was said before it comes first
		if at := q.at(now); q.quietAt(at) {
			q.take(heardSpan{from: at, to: at})
		}
		q.idle = time.Time{}
	case !busy && q.idle.IsZero():
		q.idle = now
	}
	q.alone = q.alone && !works
	at := q.at(now)
	switch {
	case speaks && q.heldAt.IsZero():
		q.last, q.may = later(q.last, at), now
		q.surely(q.saidTo(now))
	case q.sees:
		q.last, q.sees = later(q.last, at), works
		q.surely(q.saidTo(now))
	case works && q.quietAt(at):
		q.last, q.sees = at, true
		q.surely(q.saidTo(now))
	}
	if works && q.heldAt.IsZero() && q.quietAt(now) {
		q.may = now
	}
	q.may = later(q.may, q.last)
	q.settle(now, busy)
}

// settle takes in what was said since, as far as it is known if it was in time: until the
// voice is done, it could have spoken or worked on.
func (q *unheldQuiet) settle(now time.Time, busy bool) {
	for len(q.said) > 0 {
		done := q.now != inTime || q.rested(now) || !busy && q.quietAt(q.at(now))
		if !done && q.quietAt(q.said[0].from) {
			return
		}
		q.take(q.said[0])
		q.said = q.said[1:]
	}
}

// take takes in s, as nothing else can have put off the end of the quiet before it. Four
// things hold here. The quiet counts from last if the voice was late with all it did: that
// is the time without the holds. It counts from may if the voice was not late: that is the
// real time, so may is never before last. What is in said has no place on either yet. And
// now only goes from inTime to perhapsLate to late, as no later word reopens an exchange.
func (q *unheldQuiet) take(s heardSpan) {
	switch {
	case q.now == inTime && !q.quietAt(s.from):
		q.last = later(q.last, s.to)
		if q.unsure = q.unsure || !q.surelyOpen(s.from); !q.unsure {
			q.sure = later(q.sure, s.to.Add(-s.behind))
		}
	case q.now != late && s.from.Before(q.may.Add(ExchangeQuietWait)):
		q.now = perhapsLate
	default:
		q.now = late
	}
	q.may = later(q.may, s.to)
	if s.wake != nil {
		s.wake.late = q.now
		if q.now == inTime && q.unsure && s.wake.sessionID != "" {
			s.wake.late = perhapsLate // its own recording runs: its words belong there
		}
	}
}

// rested reports whether the voice is done with what a hold delayed: it did nothing for as
// long as ends any other exchange.
func (q *unheldQuiet) rested(now time.Time) bool {
	return !q.idle.IsZero() && now.Sub(q.idle) >= ExchangeQuietWait && !now.Before(q.owed)
}

// asked says that the voice gets only at now a question that came at t.
func (q *unheldQuiet) asked(t, now time.Time) {
	q.heldFor, q.behind, q.owed = max(q.heldFor, now.Sub(t)), max(q.behind, now.Sub(t)), now.Add(ExchangeQuietWait)
	q.before = q.behind
}

// runsOut is when the quiet runs out, as the voice is late: zero if the exchange would be
// over, or while a hold goes on.
func (q *unheldQuiet) runsOut() time.Time {
	if q.now == late || !q.heldAt.IsZero() {
		return time.Time{}
	}
	return later(q.last.Add(q.heldFor), q.may).Add(ExchangeQuietWait)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// waitingWake is a wake outside the recording of the open exchange from, as a delete of
// that recording is under way, or held a call of from. If from would still be open
// without the hold, the wake is one more question in it. If not, or if that cannot be
// known, or if the delete succeeds, its recording's end was told since, or its words were
// deleted and the wake has a recording, it opens its own exchange. So it waits for the end
// of the delete, and then until the function that was held ran and its answer is said, or
// from is known to go on.
// It has no time limit of its own. Meanwhile from's voice does not hear the room, or two
// voices could answer one question, and the room's audio is kept for the voice that will.
type waitingWake struct {
	from      *loopExchange
	next      *waitingWake // one that came after it, and waits for what it does
	m         transcript.Match
	heard     []heardResult // the wake, and what the room said since
	sessionID string        // the recorder's session and count of starts at the wake
	starts    uint64
	saving    string // the session that was ending then (loopExchange.saving)
	tapDrops  uint64
	audio     *roomAudio
	heardBy   time.Duration // how much of its audio from's voice heard before the wait
	wakePlace
	late     tooLate   // for from, once from.unheld has taken it in
	ends     time.Time // when its own recording was told to have ended, zero if it was not
	afterEnd bool      // the recording of the wake before it was told to have ended by then
}

// heardResult is a result of the room's words, and when it came.
type heardResult struct {
	t  *Transcript
	at time.Time
}

// hearingVoice is the conversation that gets a wake's room audio, once unmuted closes,
// or at once if that is nil. It heard the first part of it, heard, before.
type hearingVoice struct {
	tk      *talk
	unmuted <-chan struct{}
	heard   time.Duration
}

// mustWaitLocked reports whether a wake at now waits, whose words are in the recording own,
// or in the next one if that is "". One in ex's own recording does not.
func (l *Loop) mustWaitLocked(ex *loopExchange, own string, now time.Time) bool {
	if own == ex.sessionID {
		return false
	}
	if ex.deleted || l.deleting[ex.sessionID] > 0 {
		return true // for a deleted one not at all: lookLocked opens the wake's own at once
	}
	if ex.endedBefore(own, l.sessionNow()) {
		return true
	}
	q := ex.unheld
	return q != nil && (q.now != inTime || own != "" && (q.unsure || !q.surelyOpen(now)) || !q.ends.IsZero() || len(q.said) > 0 || q.quietAt(now))
}

// endedBefore reports whether words in the recording own, said as the recorder's session was
// now, show that the recording of ex had ended, though the loop is perhaps not told of that
// yet. It is so only for an exchange that opened after a wait, as its recording can have
// ended in that wait. Any other one takes the room's words until the loop is told.
func (ex *loopExchange) endedBefore(own, now string) bool {
	return ex.waited && !ex.apart && own != "" && own != ex.sessionID && now != ex.sessionID
}

// endsAt says that the recording of ex ended, by now: ex goes on only for an answer that is
// still to come, and its conversation with it.
func (ex *loopExchange) endsAt(now time.Time) {
	ex.unheldNow().ends = now
	ex.talk.ending = true
	ex.talk.muteLocked()
}

// waitLocked makes the wake m in t wait for what becomes of ex. The room hears at once
// that Wispr heard it (R4).
func (l *Loop) waitLocked(ex *loopExchange, t *Transcript, m transcript.Match, now time.Time) {
	w := &waitingWake{from: ex, m: m, heard: []heardResult{{t, now}}, tapDrops: l.cfg.Tap.Dropped(), wakePlace: placeOf(t, m), late: perhapsLate, saving: l.sessionNow()}
	w.sessionID, w.starts = l.sessionMark(t)
	replay := replayOf(t, m, now)
	w.audio = l.roomAudioLocked(replay)
	given := max(replay-l.cfg.Tap.Unsent(), 0) // how much of it went out before it
	if l.wake == nil {
		l.wake, w.heardBy = w, given
		ex.talk.muteLocked()
	} else {
		last := l.wake.last()
		last.next, last.audio.cut, w.afterEnd = w, given, !last.ends.IsZero()
	}
	ex.unheldNow().heard(now, w, false)
	l.notifyLocked(EventWakeHeard, w.sessionID)
	l.playLocked(WakeChime(), func(at monoclock.Stamp) {
		l.mu.Lock()
		defer l.unlock()
		l.timingLocked("wake_chime_queued", w.sessionID, at)
	})
	l.lookSoonLocked(ex)
}

// add keeps a result that came after the wake. An interim one gives way to the next, but
// for the wake itself: an exchange opens with it.
func (w *waitingWake) add(t *Transcript, now time.Time) {
	if last := len(w.heard) - 1; last > 0 && !w.heard[last].t.IsFinal {
		w.heard = w.heard[:last]
	}
	w.heard = append(w.heard, heardResult{t, now})
}

// last is the newest of the wakes that wait.
func (w *waitingWake) last() *waitingWake {
	for w.next != nil {
		w = w.next
	}
	return w
}

// asked is when the room last spoke to w. Words that come once the quiet of w's own
// exchange would have run out do not count.
func (w *waitingWake) asked() time.Time {
	last := w.heard[0].at
	for _, h := range w.heard[1:] {
		if h.at.Before(last.Add(ExchangeQuietWait)) {
			last = h.at
		}
	}
	return last
}

// roomAudio is the room's audio from a wake on. It waits for the conversation that gets
// it, which comes on to; a close of to drops it. cut is how much of its end is the next
// wake's too, and is set before the conversation comes.
type roomAudio struct {
	to  chan hearingVoice
	cut time.Duration
}

// waitingSound is the most of it that is kept until then, about 4 MB. It only keeps a delete
// that hangs from filling the memory: nothing on a delete's path has a time limit but
// SQLite's wait for a lock, 5 s a statement, and no wait that ends should reach it. What
// comes after is dropped, so the question itself is kept, and the journal says so.
const waitingSound = 2 * time.Minute

// roomAudioLocked opens the tap with replay of its ring.
func (l *Loop) roomAudioLocked(replay time.Duration) *roomAudio {
	stream, a := l.cfg.Tap.Open(replay), &roomAudio{to: make(chan hearingVoice, 1)}
	l.gs.spawn(func() {
		var early []audio.Frame
		var has, lost time.Duration // how much of the sound early has, and how much came after it was full
		var v hearingVoice
		for live := stream; v.tk == nil; {
			select {
			case f, ok := <-live:
				if ok {
					if d := samplesDuration(len(f.PCM)); has+d > waitingSound {
						if lost == 0 {
							l.logf("voice: a question has waited %v for a delete to end: its conversation will not hear what the room says from now until it opens", waitingSound)
						}
						lost += d
					} else {
						early, has = append(early, f), has+d
					}
					continue
				}
				live = nil // the tap is another wake's, or closed
			case v = <-a.to:
				if v.tk == nil {
					return
				}
			}
		}
		if v.unmuted != nil {
			select {
			case <-v.unmuted:
			case <-v.tk.stopped:
				return
			}
		}
		for _, f := range cutSound(early, v.heard, a.cut-lost) {
			for !v.tk.push(f) { // it can be more than the voice's queue takes
				select {
				case <-time.After(TapFrameEvery):
				case <-v.tk.stopped:
					return
				}
			}
		}
		for f := range stream {
			v.tk.push(f)
		}
	})
	return a
}

// cutSound is frames of one channel without the first and the last part of their sound.
func cutSound(frames []audio.Frame, first, last time.Duration) []audio.Frame {
	samples := func(f audio.Frame, d time.Duration) int {
		return min(int(d*time.Duration(f.Rate)/time.Second), len(f.PCM))
	}
	lasts := func(f audio.Frame) time.Duration {
		return time.Duration(len(f.PCM)) * time.Second / time.Duration(f.Rate)
	}
	for len(frames) > 0 && first > 0 {
		f := &frames[0]
		n := samples(*f, first)
		first -= lasts(*f)
		if f.PCM = f.PCM[n:]; len(f.PCM) == 0 {
			frames = frames[1:]
		}
	}
	for len(frames) > 0 && last > 0 {
		f := &frames[len(frames)-1]
		n := samples(*f, last)
		last -= lasts(*f)
		if f.PCM = f.PCM[:len(f.PCM)-n]; len(f.PCM) == 0 {
			frames = frames[:len(frames)-1]
		}
	}
	return frames
}

// lookSoonLocked looks what becomes of ex once mu is released, if a hold or a wait
// touched it. For any other exchange the timer of its quiet is enough.
func (l *Loop) lookSoonLocked(ex *loopExchange) {
	if ex.unheld == nil {
		return
	}
	l.later = append(l.later, func() { l.quietWaited(ex) })
}

// lookLocked brings ex's quiet without the holds up to now, and ends the wait of a wake
// once it is known where that goes. While a delete goes on, it can still succeed.
func (l *Loop) lookLocked(ex *loopExchange, works bool) {
	q := ex.unheld
	if q == nil {
		return
	}
	now, speaks, given := l.now(), ex.talk != nil && ex.talk.speaking, q.given
	q.given = false
	q.look(now, speaks, works)
	w := l.wake
	if w == nil {
		if !ex.ended && !q.ends.IsZero() && q.rested(now) {
			l.recordingEndedLocked(ex)
		}
		return
	}
	if q.ends.IsZero() && ex.endedBefore(w.sessionID, w.saving) { // as if its end was told
		isLate := (given || q.saidTo(now).Before(now)) && !q.rested(now)
		ex.endsAt(now)
		if !isLate {
			l.openWaitingLocked()
			return
		}
	}
	switch {
	case ex.deleted:
		l.openWaitingLocked()
	case l.deleting[ex.sessionID] > 0 || slices.ContainsFunc(q.said, func(s heardSpan) bool { return s.wake == w }):
		// It can still succeed, or what the voice says can still show that w was in time.
	case w.late == inTime && q.ends.IsZero() && (!ex.talk.noRows || l.sessionOfWakeLocked(w) == ""):
		// An exchange with noRows would not record w's words, so it takes them only if w has
		// no recording.
		l.joinWaitingLocked(!speaks && !works && !now.Before(q.owed))
	case w.late == perhapsLate && l.sessionOfWakeLocked(w) == "" && now.Before(w.asked().Add(wordsStart)):
		// Its words can still start a recording.
	case q.rested(now):
		l.openWaitingLocked()
	}
}

// behindLocked reports whether the voice of the open exchange ex is late because of a
// hold, and has not said all that it would have said without it.
func (l *Loop) behindLocked(ex *loopExchange, now time.Time) bool {
	q := ex.unheld
	return l.wake != nil || q != nil && q.saidTo(now).Before(now) && !q.rested(now)
}

// recordingEndedLocked ends ex, whose recording has ended (endsAt). Its conversation closes
// once its work is done.
func (l *Loop) recordingEndedLocked(ex *loopExchange) {
	l.endExchangeLocked(ex, "its recording session ended")
}

// joinWaitingLocked gives the waiting wake to the exchange it waits for, whose voice is
// done with what came before it or not.
func (l *Loop) joinWaitingLocked(done bool) {
	w, now := l.wake, l.now()
	ex := w.from
	l.wake = w.next
	l.hearAllLocked(ex, w.heard)
	ex.lastRoom = now // its voice hears it only now
	if done {
		ex.unheld.caughtUp()
	}
	ex.unheld.asked(w.heard[0].at, now)
	w.audio.to <- hearingVoice{tk: ex.talk, unmuted: ex.talk.unmuteLocked(), heard: w.heardBy}
	l.armQuietLocked(ex)
	if l.wake != nil {
		ex.unheld.given = true
		l.lookSoonLocked(ex)
	}
}

// openWaitingLocked ends the exchange that the waiting wake waits for, and opens the
// wake's own.
func (l *Loop) openWaitingLocked() {
	w, now := l.wake, l.now()
	if q := w.from.unheld; !w.from.ended && !q.ends.IsZero() {
		l.recordingEndedLocked(w.from)
	}
	l.endExchangeLocked(w.from, "a wake outside its recording")
	l.wake = w.next
	l.cutAnswerSoundsLocked()
	v := l.voiceLocked()
	if v == nil {
		l.dropWaitingLocked()
		close(w.audio.to)
		return
	}
	ex := l.ownExchangeLocked(w)
	if first := w.heard[0].at; now.After(first) {
		ex.lastRoom = w.asked() // its quiet without the wait counts from there
		ex.unheldNow().asked(first, now)
	}
	ex.lastRoom, ex.tapDrops = now, w.tapDrops
	l.talkLocked(v, ex, w.audio)
	l.borrowLocked(ex, w)
	l.followLocked(ex, w)
	if !w.ends.IsZero() {
		ex.unheldNow().ends, ex.talk.ending = w.ends, true // it goes on only for an answer
		if l.wake == nil {
			l.cfg.Tap.CloseOut()
		}
	}
	l.lookSoonLocked(ex)
}

// followLocked makes the wakes that came after w wait for w's own exchange ex. They join
// it, but for one that came once the recording of ex had ended.
func (l *Loop) followLocked(ex *loopExchange, w *waitingWake) {
	for next := w.next; next != nil; next = next.next {
		ex.unheldNow().given = true
		next.from = ex
		if next.afterEnd || ex.apart && (next.late == late || l.sessionOfWakeLocked(next) != "") {
			next.late = late
		} else {
			next.late = inTime
		}
	}
}

// dropWaitingLocked forgets the wakes that wait, and their audio.
func (l *Loop) dropWaitingLocked() {
	for w := l.wake; w != nil; w = w.next {
		close(w.audio.to)
	}
	l.wake = nil
	l.cfg.Tap.CloseOut()
}

// ownExchangeLocked opens the exchange that w would have opened at once, had it not
// waited.
func (l *Loop) ownExchangeLocked(w *waitingWake) *loopExchange {
	wake := w.heard[0]
	ex := l.newExchangeLocked(wake.t, w.m, wake.at, l.sessionOfWakeLocked(w), w.starts)
	ex.saving, ex.waited = w.saving, true
	l.hearAllLocked(ex, w.heard[1:])
	return ex
}

// borrowLocked lends ex, the exchange of w, the recording of the one before it, if none
// has started for w and w was perhaps in time for that one. The end of that recording
// does not end ex.
func (l *Loop) borrowLocked(ex *loopExchange, w *waitingWake) {
	from := w.from
	if ex.bound || w.late == late || from.deleted || from.talk != nil && from.talk.noRows {
		return
	}
	if !from.bound { // it waits too
		ex.saving = cmp.Or(ex.saving, from.saving)
		return
	}
	ex.apart = true
	l.settleLocked(ex, from.sessionID)
}

// lendLocked lends ex, which waits for a start, the session that was ending at its wake, once
// that end is done and no start has been on its way for wordsStart: the final of the wake
// can have no words, or none that end a sentence, and a start can fail. If one comes later,
// and ex is still open, ex gets that.
func (l *Loop) lendLocked(ex *loopExchange, now time.Time) {
	if ex.bound || ex.saving == "" || l.sessionNow() == ex.saving || l.startComing() {
		return
	}
	if ex.savedAt.IsZero() {
		ex.savedAt = now
	}
	switch {
	case now.Before(ex.savedAt.Add(wordsStart)):
	case ex.ended:
		l.endUnboundLocked(ex)
	case l.lenderLocked(ex) != "":
		ex.apart = true
		l.settleLocked(ex, ex.saving)
	}
}

// lenderLocked is the session that was ending at the wake of ex, "" if none was or if it is
// deleted.
func (l *Loop) lenderLocked(ex *loopExchange) string {
	if l.gone[ex.saving] {
		return ""
	}
	return ex.saving
}

// settleEndedLocked looks again for the session of each exchange of tk that ended as it
// waited for one: the start that follows the end under way, or if none comes, the session
// that ended. The calls that waited for it then run.
func (l *Loop) settleEndedLocked(tk *talk) {
	for _, ex := range tk.exchanges {
		if ex.ended && (!ex.bound || len(ex.waiting) > 0) {
			l.bindLocked(ex)
			l.lendLocked(ex, l.now())
		}
	}
}

// closeAfterWaitLocked closes tk, which gets no more exchanges, as how says. If something in
// it waits, that comes first: the delete that holds a call can fail, and then the call runs.
func (l *Loop) closeAfterWaitLocked(tk *talk, how closeHow) {
	if !l.awaitsLocked(tk) {
		l.closeTalkLocked(tk, how)
		return
	}
	tk.ending = true
	if ex := l.ex; ex != nil && ex.talk == tk {
		l.endExchangeLocked(ex, how.reason)
	} else {
		l.armTalkLocked(tk)
	}
}

// endUnboundLocked settles ex, which ends or has ended, if no start came for it: it gets the
// session that was ending at its wake, or none.
func (l *Loop) endUnboundLocked(ex *loopExchange) {
	if ex.bound {
		return
	}
	if l.lenderLocked(ex) != "" {
		l.endInSavingLocked(ex)
		return
	}
	if len(ex.unsent) > 0 {
		l.logf("voice: the exchange ended before its recording session (start %d) settled; its %d held timing lines name no session, as its session is unknown", ex.openSeq+1, len(ex.unsent))
	}
	ex.noCalls = true
	l.settleLocked(ex, "")
}

// endInSavingLocked gives ex, which ends with no start, the session that was ending at its
// wake. Its calls run for that one, but not if its conversation closes.
func (l *Loop) endInSavingLocked(ex *loopExchange) {
	closes := ex.talk != nil && ex.talk.closing
	waiting := ex.waiting
	if closes {
		ex.waiting = nil
	}
	l.settleLocked(ex, ex.saving)
	if closes {
		for _, c := range waiting {
			l.callRowLocked(c, rowDropped) // the close writes what it reads in the end
		}
	}
}

// giveBackLocked takes the borrowed recording from ex, as its own has started or the
// borrowed one is deleted. What ex did before stays in the record of that one.
func (l *Loop) giveBackLocked(ex *loopExchange) {
	if tk := ex.talk; tk != nil && tk.sessionID == ex.sessionID && tk.openSeq == ex.openSeq {
		tk.sessionID = ""
	}
	ex.apart, ex.bound, ex.sessionID, ex.n = false, false, "", 0
	if q := ex.unheld; q != nil {
		q.release(l.now()) // a call that the delete held waits for the start now
	}
}

func (l *Loop) hearAllLocked(ex *loopExchange, heard []heardResult) {
	for _, h := range heard {
		m, wake := l.wakeOf(h.t)
		ex.hearResult(h.t, m, wake)
	}
}

// sessionOfWakeLocked is the recorder's session of w's words: the one at the wake, or
// that of the start after it, if it has settled.
func (l *Loop) sessionOfWakeLocked(w *waitingWake) string {
	return cmp.Or(w.sessionID, l.sessionOfStart(w.starts+1))
}

// openEnded opens the waiting wake's own exchange if the one it waits for has ended. But
// one that would take the recording of that one waits for the end of the delete.
func (l *Loop) openEnded() {
	l.mu.Lock()
	defer l.unlock()
	w := l.wake
	if w == nil || !w.from.ended || l.closed {
		return
	}
	if from := w.from; l.sessionOfWakeLocked(w) != "" || from.deleted || w.late == late || l.deleting[from.sessionID] == 0 {
		l.openWaitingLocked()
	}
}

// settleWaitingLocked ends the wait of each wake as the voice closes, for reason: no voice
// answers it any more, and its words go to the record of its own recording. If it has
// none, or if it is known that it is one more question in the exchange that it waits
// for, they go to that of the exchange.
func (l *Loop) settleWaitingLocked(reason string) {
	w := l.wake
	var own *loopExchange
	if w != nil {
		l.dropWaitingLocked()
	}
	for ; w != nil; w = w.next {
		from := w.from
		joins := l.sessionOfWakeLocked(w) == "" || from != own && l.deleting[from.sessionID] == 0 && w.late == inTime && !from.endedBefore(w.sessionID, w.saving)
		if joins && !from.ended && !from.deleted {
			l.hearAllLocked(from, w.heard)
			continue
		}
		l.endExchangeLocked(from, reason)
		own = l.ownExchangeLocked(w)
		l.borrowLocked(own, w)
		l.followLocked(own, w)
	}
	if own != nil {
		l.endExchangeLocked(own, reason)
	}
}

// forgetWaitingLocked forgets a waiting wake whose own words are deleted with sessionIDs.
// The exchange that it waited for goes on, with none of its audio.
func (l *Loop) forgetWaitingLocked(sessionIDs ...string) {
	if l.wake == nil {
		return
	}
	from, first := l.wake.from, l.wake
	var kept *waitingWake
	l.wake = nil
	for w := first; w != nil; w = w.next {
		switch {
		case slices.Contains(sessionIDs, l.sessionOfWakeLocked(w)):
			close(w.audio.to)
		case kept == nil:
			l.wake, kept = w, w
		default:
			kept.next, kept = w, w
		}
	}
	switch {
	case kept != nil:
		kept.next = nil
	case from.ended:
		l.cfg.Tap.CloseOut()
	default:
		l.roomAudioLocked(0).to <- hearingVoice{tk: from.talk, unmuted: from.talk.unmuteLocked()}
	}
}
