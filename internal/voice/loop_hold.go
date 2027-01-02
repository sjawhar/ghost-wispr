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

// heldPause is how long a voice can do nothing within an answer that a hold delayed: before
// its first word, and between what it says and its next call.
const heldPause = 2 * time.Second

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
	last    time.Time     // the quiet counts from here, if the voice was late with all it did
	may     time.Time     // and from here, if it was not
	sees    bool          // it ran out as the voice worked, and goes on with that work
	said    []heardSpan   // what came since, and it is not known yet if it was in time
	idle    time.Time     // since when the voice does nothing, zero while it does
	owed    time.Time     // until then the voice can still answer a question that had waited
	ends    time.Time     // when the exchange's recording was told to have ended, zero if it was not
	now     tooLate       // what the room would say now
	unsure  bool          // that is in time only if what the voice said did not answer a word that was not
}

// heardSpan is something that the room or the voice said.
type heardSpan struct {
	from, to time.Time
	wake     *waitingWake // the wake that it is, nil for none
	asks     bool         // the voice can answer it, and only what it says from now on can put it in time
}

// unheldNow is ex's unheldQuiet, which starts as the quiet is now.
func (ex *loopExchange) unheldNow() *unheldQuiet {
	if ex.unheld == nil {
		last := ex.deadline().Add(-ExchangeQuietWait)
		ex.unheld = &unheldQuiet{last: last, may: last, sees: ex.working}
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
	q.said = append(q.said, heardSpan{t, t, w, voiced && q.quietAt(t)})
}

// spoke takes in what the voice said. If a hold goes on, or none made it late, it said
// that when it would have.
func (q *unheldQuiet) spoke(from, to time.Time) {
	if q.heldFor == 0 || !q.heldAt.IsZero() {
		q.said = append(q.said, heardSpan{from: from, to: to})
		return
	}
	q.last, q.may = later(q.last, to.Add(-q.heldFor)), later(q.may, to)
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
func (q *unheldQuiet) caughtUp() { q.heldFor, q.behind = 0, 0 }

// quietAt reports whether the quiet had run out at t, if nothing came since last.
func (q *unheldQuiet) quietAt(t time.Time) bool { return !t.Before(q.last.Add(ExchangeQuietWait)) }

// look brings q up to now, as the voice speaks, works, or does neither. It sees work as
// quietWaited does: only work that goes on as the quiet runs out keeps it from ending.
func (q *unheldQuiet) look(now time.Time, speaks, works bool) {
	busy := speaks || works
	switch {
	case busy && !q.idle.IsZero(): // it begins
		q.settle(now, false)
		if q.rested(now) {
			q.caughtUp()
		}
		if at := q.at(now); q.quietAt(at) {
			q.take(heardSpan{from: at, to: at})
		}
		q.idle = time.Time{}
	case !busy && q.idle.IsZero():
		q.idle = now
	}
	at := q.at(now)
	switch {
	case speaks && q.heldAt.IsZero():
		q.last, q.may = later(q.last, at), now
	case q.sees:
		q.last, q.sees = later(q.last, at), works
	case works && q.quietAt(at):
		q.last, q.sees = at, true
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

// take takes in s, as nothing else can have put off the end of the quiet before it.
func (q *unheldQuiet) take(s heardSpan) {
	switch {
	case q.now == inTime && !q.quietAt(s.from):
		q.last = later(q.last, s.to)
		q.unsure = q.unsure || s.asks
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

// rested reports whether the voice is done with what a hold delayed.
func (q *unheldQuiet) rested(now time.Time) bool {
	return !q.idle.IsZero() && now.Sub(q.idle) >= heldPause && !now.Before(q.owed)
}

// asked says that the voice gets only at now a question that came at t.
func (q *unheldQuiet) asked(t, now time.Time) {
	q.heldFor, q.behind, q.owed = max(q.heldFor, now.Sub(t)), max(q.behind, now.Sub(t)), now.Add(ExchangeQuietWait)
}

// ended reports whether the exchange, whose recording was told to have ended, would have
// ended by now if the voice were not late.
func (q *unheldQuiet) ended(now time.Time) bool {
	return !q.ends.IsZero() && (q.rested(now) || !q.saidTo(now).Before(q.ends))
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
// known, or if the delete succeeds, it opens its own exchange. So it waits for the end of the delete, and then until the function that was
// held ran and its answer is said, or from is known to go on.
// It has no time limit of its own. Meanwhile from's voice does not hear the room, or two
// voices could answer one question, and the room's audio is kept for the voice that will.
type waitingWake struct {
	from      *loopExchange
	next      *waitingWake // one that came after it, and waits for what it does
	m         transcript.Match
	heard     []heardResult // the wake, and what the room said since
	sessionID string        // the recorder's session and count of starts at the wake
	starts    uint64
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

// mustWaitLocked reports whether a wake at now, outside ex's recording, waits.
func (l *Loop) mustWaitLocked(ex *loopExchange, now time.Time) bool {
	if l.deleting[ex.sessionID] > 0 {
		return true
	}
	q := ex.unheld
	return q != nil && (q.now != inTime || q.unsure && l.sessionNow() != "" || !q.ends.IsZero() || len(q.said) > 0 || q.quietAt(now))
}

// waitLocked makes the wake m in t wait for what becomes of ex. The room hears at once
// that Wispr heard it (R4).
func (l *Loop) waitLocked(ex *loopExchange, t *Transcript, m transcript.Match, now time.Time) {
	w := &waitingWake{from: ex, m: m, heard: []heardResult{{t, now}}, tapDrops: l.cfg.Tap.Dropped(), wakePlace: placeOf(t, m), late: perhapsLate}
	w.sessionID, w.starts = l.sessionMark()
	replay := replayOf(t, m, now)
	if l.wake == nil {
		l.wake, w.heardBy = w, replay
		ex.talk.muteLocked()
	} else {
		last := l.wake.last()
		last.next, last.audio.cut, w.afterEnd = w, replay, !last.ends.IsZero()
	}
	w.audio = l.roomAudioLocked(replay)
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
// wake's, and is set before the tap opens for that one.
type roomAudio struct {
	to  chan hearingVoice
	cut time.Duration
}

// roomAudioLocked opens the tap with replay of its ring.
func (l *Loop) roomAudioLocked(replay time.Duration) *roomAudio {
	stream, a := l.cfg.Tap.Open(replay), &roomAudio{to: make(chan hearingVoice, 1)}
	l.gs.spawn(func() {
		var early []audio.Frame
		var v hearingVoice
		for live := stream; v.tk == nil; {
			select {
			case f, ok := <-live:
				if ok {
					early = append(early, f)
					continue
				}
				live = nil // the tap is another wake's, or closed
				for cut := a.cut; cut > 0 && len(early) > 0; early = early[:len(early)-1] {
					cut -= lasts(early[len(early)-1])
				}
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
		for _, f := range early {
			if v.heard > 0 {
				v.heard -= lasts(f)
				continue
			}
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

func lasts(f audio.Frame) time.Duration {
	return time.Duration(len(f.PCM)) * time.Second / time.Duration(f.Rate*f.Channels)
}

// lookSoonLocked looks what becomes of ex once mu is released.
func (l *Loop) lookSoonLocked(ex *loopExchange) {
	l.later = append(l.later, func() { l.quietWaited(ex) })
}

// lookLocked brings ex's quiet without the holds up to now, and ends the wait of a wake
// once it is known where that goes. While a delete goes on, it can still succeed.
func (l *Loop) lookLocked(ex *loopExchange, works bool) {
	q := ex.unheld
	if q == nil {
		return
	}
	now, speaks := l.now(), ex.talk != nil && ex.talk.speaking
	q.look(now, speaks, works)
	w := l.wake
	if w == nil {
		if !ex.ended && q.ended(now) {
			l.recordingEndedLocked(ex)
		}
		return
	}
	done := !speaks && !works && !now.Before(q.owed)
	over := !q.at(now).Before(w.heard[0].at) // without the hold, ex ends at the wake, or as its recording's end is told
	joins := w.late == inTime
	if joins && !q.ends.IsZero() {
		over = !q.saidTo(now).Before(q.ends)
		id := l.sessionOfWakeLocked(w)
		joins = id == "" || id == ex.sessionID // else its words belong in its own recording
	}
	switch {
	case ex.deleted:
		l.openWaitingLocked()
	case l.deleting[ex.sessionID] > 0 || slices.ContainsFunc(q.said, func(s heardSpan) bool { return s.wake == w }):
		// It can still succeed, or what the voice says can still show that w was in time.
	case joins:
		l.joinWaitingLocked(done)
	case w.late == perhapsLate && l.sessionOfWakeLocked(w) == "" && now.Before(w.asked().Add(heldPause)):
		// Its words can still start a recording.
	case done || !ex.apart && over:
		l.openWaitingLocked()
	}
}

// behindLocked reports whether the voice of the open exchange ex is late because of a
// hold, and has not said all that it would have said without it.
func (l *Loop) behindLocked(ex *loopExchange, now time.Time) bool {
	q := ex.unheld
	return l.wake != nil || q != nil && q.saidTo(now).Before(now) && !q.rested(now)
}

// recordingEndedLocked ends ex as its recording has ended, and its conversation with it
// if the voice keeps that.
func (l *Loop) recordingEndedLocked(ex *loopExchange) {
	const reason = "its recording session ended"
	if tk := ex.talk; tk.keeps {
		l.closeTalkLocked(tk, closeHow{reason: reason, pending: rowDropped})
	}
	l.endExchangeLocked(ex, reason)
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
	l.closeEndedLocked(ex)
}

// closeEndedLocked closes the room's audio of ex, which got a question that had waited,
// if its recording has ended: it goes on only for an answer. Then it looks what becomes of
// ex, and of the next wake that waits.
func (l *Loop) closeEndedLocked(ex *loopExchange) {
	ended := ex.unheld != nil && !ex.unheld.ends.IsZero()
	if ended && l.wake == nil {
		l.cfg.Tap.CloseOut()
	}
	if ended || l.wake != nil {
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
	ex.lastRoom = w.asked()
	if first := w.heard[0].at; now.After(first) {
		ex.unheldNow().asked(first, now)
	}
	ex.lastRoom, ex.tapDrops = now, w.tapDrops
	l.talkLocked(v, ex, w.audio)
	l.borrowLocked(ex, w)
	l.followLocked(ex, w)
	if !w.ends.IsZero() {
		ex.unheldNow().ends = w.ends
	}
	l.closeEndedLocked(ex)
}

// followLocked makes the wakes that came after w wait for w's own exchange ex. They join
// it, but for one that came once the recording of ex had ended.
func (l *Loop) followLocked(ex *loopExchange, w *waitingWake) {
	for next := w.next; next != nil; next = next.next {
		ex.unheldNow()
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
	l.hearAllLocked(ex, w.heard[1:])
	return ex
}

// borrowLocked lends ex, the exchange of w, the recording of the one before it, if none
// has started for w and w was perhaps in time for that one. The end of that recording
// does not end ex.
func (l *Loop) borrowLocked(ex *loopExchange, w *waitingWake) {
	if from := w.from; !ex.bound && w.late != late && !from.deleted && (from.talk == nil || !from.talk.noRows) {
		ex.apart = true
		l.settleLocked(ex, from.sessionID)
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
		joins := l.sessionOfWakeLocked(w) == "" || from != own && l.deleting[from.sessionID] == 0 && w.late == inTime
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
