package voice

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// The manager tells the loop, in one ordered stream, which meeting owns the
// words it hears: each result comes with its placement (Heard), and each
// decision, start, end, close, discard, loss and barrier as a fact (Apply).
// The loop keeps an owner on everything it stores or sends, and resolves it
// from the facts it received: it reads the manager nowhere else.

// epochsKept is how many epoch decisions the loop keeps. Epochs advance only
// at a take, give or drop of undecided words, or a start, so this is hours of
// speech; an owner whose decision is no longer kept goes to no meeting.
const epochsKept = 4096

// ownerFaultPanics makes a broken claim of the stream panic in the loops made
// after it is set, as tests set it: an epoch decided twice, or an owner whose
// decision is no longer kept. In production the loop logs it and goes on.
var ownerFaultPanics bool

// lostSlack widens a lost word's span on each side, as the store widens a
// deleted segment's span (storage's questionHeardSlack): words heard at its
// edge go with it.
const lostSlack = time.Second

// The journal lines of a refusal. None holds a word.
const (
	wakeRefusedDeleted = "voice: refused a wake of deleted meeting %s"
	wakeRefused        = "voice: refused a wake of meeting %s: %s"
	callRefused        = "voice: refused a call of exchange %d of meeting %s: %s"
)

// decision is the fact that decided an epoch: the meeting it gave the words
// to, and, for a start, when that start settled on the manager's clock.
type decision struct {
	session   string
	started   bool
	settledAt time.Time
}

// heardPart is words of one result that an exchange heard or the room said,
// with their owner and their capture span.
type heardPart struct {
	text     string
	owner    meeting.Owner
	from, to time.Time
}

// recentTurn is a final of the room the loop keeps for the next seeds, with
// the owner and capture span of its words.
type recentTurn struct {
	TurnText
	owner    meeting.Owner
	from, to time.Time
}

// pendingSave is a closed conversation's turns whose meeting was not decided
// when it closed: they join that meeting's saved conversation once it is
// decided, if it is the one recording then.
type pendingSave struct {
	owner meeting.Owner
	turns []SeedTurn
}

// noKind is the panic of a switch over an owner's kind that met neither.
func noKind(o meeting.Owner) string {
	return fmt.Sprintf("voice: an owner of no kind: %+v", o)
}

// ownerName names o for a panic or a log line: a decided meeting's id, or an
// undecided epoch. It holds no word.
func ownerName(o meeting.Owner) string {
	switch o.Kind {
	case meeting.Decided:
		return fmt.Sprintf("decided %q", o.Session)
	case meeting.Undecided:
		return fmt.Sprintf("undecided %q epoch %d", o.Session, o.Epoch)
	}
	panic(noKind(o))
}

// ownerFaultLocked reports a broken claim of the stream: a panic in tests, a
// log line in production.
func (l *Loop) ownerFaultLocked(format string, args ...any) {
	if l.faultPanics {
		panic(fmt.Sprintf(format, args...))
	}
	l.logf(format, args...)
}

// resolveLocked is o as the facts received so far decide it: a decided owner
// as it is, an undecided one as the fact of its epoch gave it, or as it is
// while no fact has.
func (l *Loop) resolveLocked(o meeting.Owner) meeting.Owner {
	switch o.Kind {
	case meeting.Decided:
		return o
	case meeting.Undecided:
		if d, ok := l.decided[o.Epoch]; ok {
			return meeting.Owner{Kind: meeting.Decided, Session: d.session}
		}
		if l.forgotAny && o.Epoch <= l.forgotten {
			l.ownerFaultLocked("voice: the decision of epoch %d is no longer kept; its words go to no meeting", o.Epoch)
			return meeting.Owner{Kind: meeting.Decided}
		}
		return o
	}
	panic(noKind(o))
}

// decisionOfLocked is the fact that decided o, and whether one has. A decided
// owner is its own decision.
func (l *Loop) decisionOfLocked(o meeting.Owner) (decision, bool) {
	r := l.resolveLocked(o)
	switch r.Kind {
	case meeting.Decided:
		if o.Kind == meeting.Undecided {
			if d, ok := l.decided[o.Epoch]; ok {
				return d, true
			}
		}
		return decision{session: r.Session}, true
	case meeting.Undecided:
		return decision{}, false
	}
	panic(noKind(r))
}

// meetingOfLocked is the meeting o resolves to, and whether it is decided.
func (l *Loop) meetingOfLocked(o meeting.Owner) (string, bool) {
	r := l.resolveLocked(o)
	switch r.Kind {
	case meeting.Decided:
		return r.Session, true
	case meeting.Undecided:
		return "", false
	}
	panic(noKind(r))
}

// sameMeetingLocked reports whether a and b are one meeting's: decided to the
// same one, or undecided in the same epoch, which gives them one fate.
func (l *Loop) sameMeetingLocked(a, b meeting.Owner) bool {
	ra, rb := l.resolveLocked(a), l.resolveLocked(b)
	switch ra.Kind {
	case meeting.Decided:
		return rb.Kind == meeting.Decided && ra.Session == rb.Session
	case meeting.Undecided:
		return rb.Kind == meeting.Undecided && ra.Epoch == rb.Epoch
	}
	panic(noKind(ra))
}

// partOfLocked reports whether a part owned by part belongs to an exchange of
// exchange: one meeting's, or a part still undecided
// between A and the next start in an exchange of A, said while A was saved.
func (l *Loop) partOfLocked(exchange, part meeting.Owner) bool {
	re, rp := l.resolveLocked(exchange), l.resolveLocked(part)
	switch rp.Kind {
	case meeting.Decided:
		return re.Kind == meeting.Decided && re.Session == rp.Session
	case meeting.Undecided:
		switch re.Kind {
		case meeting.Decided:
			return rp.Session != "" && rp.Session == re.Session
		case meeting.Undecided:
			return rp.Epoch == re.Epoch
		}
		panic(noKind(re))
	}
	panic(noKind(rp))
}

// joinsLocked reports whether a result placed p joins the open exchange ex.
// A decided result was taken while its meeting was current,
// ending or failed in its end, so the start of that meeting came before it,
// decided every epoch still open and ended every open exchange of another
// meeting: the open exchange is its meeting's. Any other case is a broken
// claim, and panics. An undecided result joins an exchange of its own epoch.
func (l *Loop) joinsLocked(ex *loopExchange, p *meeting.Placement) bool {
	rm, re := l.resolveLocked(p.Meeting), l.resolveLocked(ex.meeting)
	switch rm.Kind {
	case meeting.Decided:
		if re.Kind == meeting.Decided && re.Session == rm.Session {
			return true
		}
		panic(fmt.Sprintf("voice: a result of meeting %s met the open exchange of meeting %s", ownerName(rm), ownerName(re)))
	case meeting.Undecided:
		return re.Kind == meeting.Undecided && re.Epoch == rm.Epoch
	}
	panic(noKind(rm))
}

// dropReasonLocked is why words owned by o, captured from from to to, are no
// meeting's words any more: no meeting stores them, their meeting was
// deleted, or their lines were deleted or lost. "" while they stand, or are
// not decided yet.
func (l *Loop) dropReasonLocked(o meeting.Owner, from, to time.Time) string {
	r := l.resolveLocked(o)
	switch r.Kind {
	case meeting.Decided:
		switch {
		case r.Session == "":
			return refusedUnbound
		case l.deleted[r.Session]:
			return refusedDeleted
		case inAnySpan(from, to, l.erased[r.Session]):
			return refusedErased
		case inAnySpan(from, to, l.lostSpans[r.Session]):
			return refusedLost
		}
		return ""
	case meeting.Undecided:
		return ""
	}
	panic(noKind(r))
}

// inAnySpan reports whether words captured from from to to overlap one of
// spans, as the store matches a heard row against an erased span. A span with
// no From (the zero time) has no lower bound.
func inAnySpan(from, to time.Time, spans []meeting.Span) bool {
	return slices.ContainsFunc(spans, func(s meeting.Span) bool {
		return !to.Before(s.From) && !from.After(s.To)
	})
}

// decideLocked records that d decided epoch. An epoch has one fate: a second
// decision is a broken claim, and the first stands.
func (l *Loop) decideLocked(epoch uint64, d decision) {
	if _, twice := l.decided[epoch]; twice {
		l.ownerFaultLocked("voice: epoch %d was decided twice", epoch)
		return
	}
	l.decided[epoch] = d
	l.decidedOrder = append(l.decidedOrder, epoch)
	if len(l.decidedOrder) > epochsKept {
		old := l.decidedOrder[0]
		l.decidedOrder = slices.Delete(l.decidedOrder, 0, 1)
		delete(l.decided, old)
		l.forgotAny, l.forgotten = true, max(l.forgotten, old)
	}
}

// --- the facts ---

// Apply takes one fact of the manager's stream, in the stream's order: a
// start, a settle, an end, a close, a discard, a loss or a barrier. A barrier
// runs its function with the loop's lock free: every fact sent before it has
// been applied.
func (l *Loop) Apply(f any) {
	if b, ok := f.(meeting.Barrier); ok {
		b.Run()
		return
	}
	l.mu.Lock()
	defer l.unlock()
	switch f := f.(type) {
	case meeting.Started:
		l.startedLocked(&f)
	case meeting.Settled:
		l.decideLocked(f.Epoch, decision{session: f.Session})
	case meeting.Ended:
		l.endedLocked(f.Session)
	case meeting.Closed:
		l.closedIDs[f.Session] = true
	case meeting.Deleted:
		l.sessionsDeletedLocked([]string{f.Session})
	case meeting.Lost:
		l.lostLocked(&f)
	default:
		panic(fmt.Sprintf("voice: Apply of %T, which is no meeting fact", f))
	}
	l.walkLocked()
}

// startedLocked takes a start: it decides every epoch it names, makes its
// meeting the current one, and ends the open exchange if that is another
// meeting's: its calls run on, are answered and told, its voice has until
// the exchange's quiet to begin to answer its wake (cutShort), and it joins
// nothing more. The start decided every epoch still open, so no open exchange
// is undecided after it.
func (l *Loop) startedLocked(f *meeting.Started) {
	for _, e := range f.Epochs {
		l.decideLocked(e, decision{session: f.Session, started: true, settledAt: f.SettledAt})
	}
	l.current = f.Session
	ex := l.ex
	if ex == nil {
		return
	}
	r := l.resolveLocked(ex.meeting)
	switch r.Kind {
	case meeting.Decided:
		if r.Session != f.Session {
			ex.cutShort = true
			l.endExchangeLocked(ex, "another meeting started")
		}
		return
	case meeting.Undecided:
		l.ownerFaultLocked("voice: the open exchange is still %s after meeting %s started", ownerName(r), f.Session)
		return
	}
	panic(noKind(r))
}

// endedLocked takes the end of sessionID: its held results and what its
// voices were told are cleared. The next meeting's seed gets none of its
// words, as a seed takes only its own meeting's (seedLocked). A conversation
// of it joins no saved conversation. A kept one that serves the
// open exchange goes on as any other conversation does once its exchange
// ends, so an answer under way reaches the room, and so does one still
// opening for a wake of the meeting: the room asked it; any other kept one
// closes.
// Its exchange ends: its calls run on until they are done, its voice has
// until the exchange's quiet to begin to answer its wake (cutShort), and it
// joins nothing. What is not decided yet stays: its epoch's fact decides it.
func (l *Loop) endedLocked(sessionID string) {
	if sessionID == l.current {
		l.current = ""
	}
	l.heldChangedLocked(sessionID)
	l.cancelHeldSessionLocked(sessionID)
	l.clearPendingAnnouncementsLocked(sessionID)
	l.forgetTellingsLocked(sessionID)
	if rec := l.cfg.Recorder; rec != nil && sessionID != "" {
		l.effects.push(func() {
			l.heldMu.Lock()
			defer l.heldMu.Unlock()
			if err := rec.ClearHeld(sessionID); err != nil {
				l.logf("voice: clear held results for session %s: %v", sessionID, err)
				return
			}
			if l.cfg.Notify != nil {
				l.cfg.Notify(EventRecordUpdated, sessionID)
			}
		})
	}
	for _, tk := range slices.Clone(l.talks) {
		if l.sessionOfTalkLocked(tk) != sessionID {
			continue
		}
		tk.ended = true
		if tk.keeps && !tk.inExchange {
			l.closeTalkLocked(tk, closeHow{reason: "its recording session ended", pending: rowDropped})
		}
	}
	if ex := l.ex; ex != nil && l.sameMeetingLocked(ex.meeting, meeting.Owner{Kind: meeting.Decided, Session: sessionID}) {
		ex.cutShort = true
		l.endExchangeLocked(ex, "its recording session ended")
	}
}

// forgetTellingsLocked forgets what the voices of sessionID's exchanges were
// told.
func (l *Loop) forgetTellingsLocked(sessionIDs ...string) {
	for key := range l.tellings {
		if slices.Contains(sessionIDs, key.sessionID) {
			delete(l.tellings, key)
		}
	}
}

// lostLocked takes words that the store of f.Session failed to keep: no
// meeting stores them. It keeps their spans, widened as the store widens a
// deleted line's, for the loop's life: every read of the meeting's words drops
// those in them (a seed, a heard row, a wake), whenever they came or were
// decided, and the walk that follows refuses each call that heard them and is
// not yet answered. A conversation whose seed already holds them keeps them,
// and rows already written stay.
func (l *Loop) lostLocked(f *meeting.Lost) {
	spans := make([]meeting.Span, 0, len(f.Spans))
	for _, s := range f.Spans {
		spans = append(spans, meeting.Span{From: s.From.Add(-lostSlack), To: s.To.Add(lostSlack)})
	}
	l.lostSpans[f.Session] = append(l.lostSpans[f.Session], spans...)
}

// walkLocked runs what waited for a decision, once a fact came: each exchange
// whose meeting is decided now takes it, the oldest first, with what it held
// (timing lines, /ws events, rows, its number) and the calls that waited for
// it; heard rows and saved turns that waited are written or dropped, and the
// calls that heard words no meeting keeps now are refused. An exchange the
// walk does not find waits for the next fact; it cannot take a wrong meeting.
func (l *Loop) walkLocked() {
	var took []*talk
	for {
		var d decision
		i := slices.IndexFunc(l.unbound, func(ex *loopExchange) bool {
			var decided bool
			d, decided = l.decisionOfLocked(ex.meeting)
			return decided && !l.tooLateFor(ex.talk, d)
		})
		if i < 0 {
			break
		}
		ex := l.unbound[i]
		l.settleLocked(ex, d.session) // takes ex out of unbound
		// A talk let go is not settled again (letGoLocked).
		if ex.talk != nil && !slices.Contains(took, ex.talk) {
			took = append(took, ex.talk)
		}
	}
	for _, tk := range took {
		if tk.settled {
			l.deliverySettledLocked(tk)
		}
	}
	l.letGoStartedLocked()
	for _, ex := range slices.Clone(l.heardWaiting) {
		l.heardRowLocked(ex)
	}
	var still []pendingSave
	for _, p := range l.pendingSaved {
		id, decided := l.meetingOfLocked(p.owner)
		if !decided {
			still = append(still, p)
			continue
		}
		l.joinSavedLocked(id, p.turns)
	}
	l.pendingSaved = still
	l.refuseDroppedLocked()
}

// refuseDroppedLocked refuses each call under way that heard words of its
// meeting that were deleted or not stored: at the notice of their delete or
// loss, or once a fact decided them into such a span after it.
// One that waits for its exchange's meeting is refused as it would start.
func (l *Loop) refuseDroppedLocked() {
	for _, tk := range slices.Concat(l.talks, l.unstarted) {
		for _, c := range tk.callsNow() {
			if c.answer != nil || !c.ex.bound {
				continue
			}
			if why := l.callRefusalLocked(c); why == refusedErased || why == refusedLost {
				l.refuseCallLocked(c, why)
			}
		}
	}
}

// tooLateFor reports whether d, which decided words that wait in tk, gone and
// waiting for a start (awaitStartLocked), settled too late for them: a start
// that settled at or after its startBy. Once the limit dropped what waited in
// tk, the rest of it takes its meeting as any exchange does.
func (l *Loop) tooLateFor(tk *talk, d decision) bool {
	return tk != nil && !tk.startBy.IsZero() && d.started && !d.settledAt.Before(tk.startBy) && slices.Contains(l.unstarted, tk)
}

// --- what the room said ---

// partsOf are the words of t from word i on, one part for each owner: at most
// two, split where t's placement splits its words. text is the part's text
// when they are not split there, as t has it; split, each part's text is its
// words'.
func partsOf(t *Transcript, i int, text string) []heardPart {
	p := t.Placement
	n := len(t.Words)
	if n == 0 { // an untimed result: no word to split at
		return []heardPart{{text: text, owner: p.After, from: t.At, to: t.At}}
	}
	if p.Split <= i || p.Split >= n {
		owner := p.Before
		if p.Split <= i {
			owner = p.After
		}
		from, to := t.wordSpan(i, n)
		return []heardPart{{text: text, owner: owner, from: from, to: to}}
	}
	beforeFrom, beforeTo := t.wordSpan(i, p.Split)
	afterFrom, afterTo := t.wordSpan(p.Split, n)
	return []heardPart{
		{text: wordsText(t.Words[i:p.Split]), owner: p.Before, from: beforeFrom, to: beforeTo},
		{text: wordsText(t.Words[p.Split:]), owner: p.After, from: afterFrom, to: afterTo},
	}
}

// wordSpan is when t's words a to b-1 were said, by capture: from the first's
// start to the last's end, as endsAt times a result's end.
func (t *Transcript) wordSpan(a, b int) (time.Time, time.Time) {
	first, last := &t.Words[a], &t.Words[b-1]
	return t.heardAt(first), t.heardAt(last).Add(time.Duration(math.Round((last.End - last.Start) * float64(time.Second))))
}

func wordsText(words []Word) string {
	texts := make([]string, 0, len(words))
	for i := range words {
		texts = append(texts, words[i].Text)
	}
	return strings.Join(texts, " ")
}

// wakeIndex is the index of the wake phrase's first word in t (wakeWord).
func wakeIndex(t *Transcript, m transcript.Match) int {
	i := len(t.Words) - len(strings.Fields(m.Rest)) - len(strings.Fields(m.Phrase))
	if i < 0 || i >= len(t.Words) {
		return 0
	}
	return i
}

// joinParts is the text of parts and the span they were said in.
func joinParts(parts []heardPart) (string, time.Time, time.Time) {
	var texts []string
	var from, to time.Time
	for _, p := range parts {
		texts = append(texts, p.text)
		if from.IsZero() || p.from.Before(from) {
			from = p.from
		}
		if p.to.After(to) {
			to = p.to
		}
	}
	return strings.Join(texts, " "), from, to
}

// heardParts is what the room said in ex: its finals, then the interim that
// stands for what follows them.
func (ex *loopExchange) heardParts() []heardPart {
	return slices.Concat(ex.finals, ex.interim)
}

// heardOfLocked is what the room said in ex that keep takes, and when: its
// whole heard text, as the exchange holds it, when keep takes every part.
func (l *Loop) heardOfLocked(ex *loopExchange, keep func(heardPart) bool) (string, time.Time, time.Time, int) {
	parts := ex.heardParts()
	kept := slices.DeleteFunc(slices.Clone(parts), func(p heardPart) bool { return !keep(p) })
	if len(kept) == len(parts) {
		text, from, to := ex.heardText()
		return text, from, to, len(kept)
	}
	text, from, to := joinParts(kept)
	return text, from, to, len(kept)
}

// saidSpanLocked is the heard span a said row of ex is written with: that of the room's words in ex that are its meeting's, else
// the exchange's.
func (l *Loop) saidSpanLocked(ex *loopExchange) (time.Time, time.Time) {
	_, from, to, n := l.heardOfLocked(ex, func(p heardPart) bool {
		id, decided := l.meetingOfLocked(p.owner)
		return decided && id == ex.sessionID
	})
	if n == 0 {
		return ex.heardFrom, ex.heardTo
	}
	return from, to
}

// heardRowLocked writes ex's heard row once it can: when
// ex ended and its meeting and every part are decided, or once no word can go
// to its meeting any more (Closed), without the parts still undecided. It
// holds only the parts its meeting keeps, and none with no such part. An
// interim it ended with is decided by its final (finalOfInterimLocked): the
// row waits for it, or, at Closed, holds none of the interim's words, as no
// final can take them to the meeting then. The exchange keeps them: a call of
// it still hears what the room said.
func (l *Loop) heardRowLocked(ex *loopExchange) {
	if !ex.ended || ex.heardDone {
		return
	}
	id, decided := l.meetingOfLocked(ex.meeting)
	if !decided {
		return // it waits with the exchange's other rows
	}
	if !ex.bound {
		return // the walk gives ex its meeting first
	}
	done := func() {
		ex.heardDone = true
		l.heardWaiting = slices.DeleteFunc(l.heardWaiting, func(w *loopExchange) bool { return w == ex })
	}
	if id == "" || ex.deleted || ex.rowless() {
		done()
		return
	}
	noInterim := false
	if len(ex.interim) > 0 {
		if !l.closedIDs[id] {
			return // the interim's final may still come, and decides its words
		}
		noInterim = true
	}
	for _, p := range ex.heardParts() {
		if _, pd := l.meetingOfLocked(p.owner); !pd && !l.closedIDs[id] {
			return // a part may still be id's
		}
	}
	text, from, to, n := l.heardOfLocked(ex, func(p heardPart) bool {
		pid, pd := l.meetingOfLocked(p.owner)
		return pd && pid == id && l.dropReasonLocked(p.owner, p.from, p.to) == "" && (!noInterim || !slices.Contains(ex.interim, p))
	})
	done()
	if n > 0 {
		l.rowLocked(ex, &storage.VoiceItem{Kind: "heard", At: ex.openedAt, Text: text, HeardFrom: &from, HeardTo: &to}, nil)
	}
}

// finalOfInterimLocked gives the final t to each exchange that ended with an
// interim of the words t has, said where t's words were, and whose heard row
// waits: t's words, with the owners its placement gives them, stand for the
// interim's from then on, as they do in the open exchange (hear), and the row
// is written if nothing else waits. An exchange's own wake is heard from its
// wake word on.
func (l *Loop) finalOfInterimLocked(t *Transcript) {
	if len(t.Words) == 0 {
		return // an untimed final cannot be placed against an interim
	}
	from, to := t.wordSpan(0, len(t.Words))
	m, wake := l.wakeOf(t)
	for _, ex := range slices.Clone(l.heardWaiting) {
		if !slices.ContainsFunc(ex.interim, func(p heardPart) bool { return !to.Before(p.from) && !from.After(p.to) }) {
			continue
		}
		i, text := 0, t.Text
		if wake && ex.isOwnWake(t, m) && len(ex.finals) == 0 {
			i, text = wakeIndex(t, m), fromWake(t, m)
		}
		ex.hear(t, partsOf(t, i, text))
		l.heardRowLocked(ex)
	}
}
