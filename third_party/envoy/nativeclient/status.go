package nativeclient

import (
	"log/slog"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

// Reason says why a role gets no mail at a moment.
type Reason string

const (
	ReasonNotHeld    Reason = "not_held"
	ReasonPending    Reason = "pending"
	ReasonNotAllowed Reason = "not_allowed"
	// ReasonNoRights: the session has no rights to connect under.
	ReasonNoRights Reason = "no_rights"
	// ReasonNoAnswer: a call of the role has no answer yet.
	ReasonNoAnswer Reason = "no_answer"
	// ReasonPause: the service named a time to wait.
	ReasonPause Reason = "pause"
	// ReasonHost: the host has not answered an item of the role, or has not returned from a call for it.
	ReasonHost Reason = "host"
	// ReasonNewerFormat: a message of the role waits for a newer release.
	ReasonNewerFormat Reason = "newer_format"
	// ReasonNothing: the session has nothing to do for the role. It does not say that no mail waits,
	// since the session cannot see mail that its rights hide.
	ReasonNothing Reason = "nothing_to_do"
)

// RoleStatus is what a session knows of one role at a moment.
//
// Epoch and HeldSince are of the present hold. Reason says why the role gets no mail, and Since when that came
// to hold. LastCall is the role's last call that ended, LastAnswer the result that it was answered, "none" or
// "unreadable", and LastAt when. NextTry is when the next call goes by what the session knows at that moment, the
// zero time for none: a heartbeat can bring a look at the holder before it, and the call then waits for that
// look's answer. WithHost is how many items the host has, Unconfirmed how many answers of the host the service has
// not confirmed, and NewerFormat how many messages wait for a newer release.
type RoleStatus struct {
	Role        Role
	Held        bool
	Epoch       uint64
	HeldSince   time.Time
	Reason      Reason
	Since       time.Time
	LastCall    string
	LastAnswer  string
	LastAt      time.Time
	NextTry     time.Time
	WithHost    int
	Unconfirmed int
	NewerFormat int
}

type stillness struct {
	service  bool
	answered bool
	key      string
	at       time.Time
	host     bool
	next     time.Time
}

type silence struct {
	since, unheard time.Time
	isNamed        bool
	isIdle         bool
}

func (h *holder) noteTry(key string, now time.Time) {
	s := h.silences[key]
	if s.since.IsZero() {
		s.since = now
	}
	if s.unheard.IsZero() {
		s.unheard = now
	}
	h.silences[key] = s
}

func (h *holder) noteNone(verb, key string, now time.Time) {
	h.lastCall = lastCall{verb: verb, answer: "none", at: now}
	if s, is := h.silences[key]; is {
		s.isNamed = false
		h.silences[key] = s
	}
}

func (h *holder) noteAnswer(key, result string, now time.Time) {
	h.lastCall.answer = result
	if result == native.RoleEndResultUnavailable {
		since := h.silences[key].since
		if since.IsZero() {
			since = now
		}
		h.silences[key] = silence{since: since, isNamed: true}
		return
	}
	if key == native.RoleCallVerbCatchup && result != native.RoleCatchupResultPage {
		h.silences[key] = silence{since: h.silences[key].since}
		return
	}
	h.endSilence(key, now)
	h.movedAt = now
}

func (h *holder) endSilence(key string, now time.Time) {
	until := h.pauses[key]
	if slices.Contains(leaseVerbs, key) {
		until = h.lease.waitUntil(key)
	}
	if s := h.silences[key]; until.After(now) && !s.since.IsZero() {
		h.silences[key] = silence{since: s.since, isNamed: true}
		return
	}
	delete(h.silences, key)
}

func (h *holder) endStill(isLost bool, now time.Time) {
	isWanted := h.lease.isWanted() && !h.lease.isBarred()
	if !isLost && isWanted == h.isActive {
		return
	}
	h.isActive, h.anewAt = isWanted, now
	if isLost || !isWanted {
		if h.still.service && !isLost && h.movedAt.After(h.still.at) && !h.lacksRights() {
			h.movesAgain()
		}
		h.still.key, h.still.service = "", false
	}
}

func (h *holder) movesAgain() {
	h.log().Info("the role is answered again")
	h.row.say(Word{Kind: WordMoves, Role: h.role})
}

func (h *holder) endSilences(isLost bool, now time.Time) {
	l := &h.lease
	isNew, isWanted := l.known.order == l.orders, l.isWanted() && !l.isBarred()
	if l.heard.kind != heardHeld {
		h.endSilence(native.RoleCallVerbCatchup, now)
	}
	if !isWanted || isNew && (l.known.who == leaseOurs || l.known.who == leaseTwin) {
		h.endSilence(native.RoleCallVerbClaim, now)
	}
	if isNew && l.known.who == leaseOurs || isLost && !isWanted || l.rights.order == l.orders && !l.isForcing() && !l.isAsking() {
		h.endSilence(native.RoleCallVerbRead, now)
	}
	if !h.isBusy(now, native.RoleCallVerbRelease) {
		h.endSilence(native.RoleCallVerbRelease, now)
	}
	h.beginAnew(native.RoleCallVerbRead, now)
}

func (h *holder) beginAnew(key string, now time.Time) {
	s, is := h.silences[key]
	if !is {
		return
	}
	isIdle := s.isNamed && !h.isBusy(now, key)
	if s.isIdle && !isIdle {
		s.since = now
	}
	s.isIdle = isIdle
	h.silences[key] = s
}

type wait struct {
	silence
	verb, key string
	next      time.Time
	isUnheard bool
}

func (h *holder) longest(now, due time.Time) (oldest wait) {
	look := func(verb, key string, next time.Time) {
		if s := h.silences[key]; !s.since.IsZero() && (oldest.since.IsZero() || s.since.Before(oldest.since)) {
			oldest = wait{silence: s, verb: verb, key: key, next: next}
		}
	}
	for _, turn := range h.lease.turns(now, h.mail()) {
		if verb := turn.call.verb; turn.is {
			look(verb, verb, due)
		}
	}
	for _, c := range h.calls() {
		if c != h.oldRead {
			look(c.verb, c.key, h.due(c))
		}
	}
	return oldest
}

func (h *holder) isUnheld() bool {
	l := &h.lease
	return l.isWanted() && !l.isBarred() && l.epoch() == 0
}

func (h *holder) unheard(now time.Time) (w wait) {
	const claim, read = native.RoleCallVerbClaim, native.RoleCallVerbRead
	if h.link == nil || h.unheardAt.IsZero() {
		return w
	}
	w = wait{silence: silence{since: h.unheardAt, isNamed: h.lease.waitUntil(claim).After(now)}, verb: claim, key: claim, isUnheard: true}
	if h.lease.isForcing() && h.lease.waitUntil(read).After(now) {
		w.verb, w.key, w.isNamed = read, read, true
	}
	return w
}

func (h *holder) watch(now, due time.Time) {
	limit := h.s.times.Still
	h.still.next = time.Time{}
	over := func(since time.Time) bool {
		if since.IsZero() {
			return false
		}
		if at := since.Add(limit); now.Before(at) {
			if h.still.next.IsZero() || at.Before(h.still.next) {
				h.still.next = at
			}
			return false
		}
		return true
	}

	const catchup = native.RoleCallVerbCatchup
	var w, oldest wait
	noRights := h.lacksRights()
	if !noRights {
		w = h.longest(now, due)
		waits := []wait{w, h.unheard(now)}
		if h.lease.heard.kind == heardHeld {
			waits = append(waits, wait{silence: h.silences[catchup], verb: catchup, key: catchup})
		}
		for _, x := range waits {
			if !x.since.IsZero() && (oldest.since.IsZero() || x.since.Before(oldest.since)) {
				oldest = x
			}
		}
	}
	since, waitsFor := oldest.since, "an answer to "+oldest.verb
	unheard := h.silences[oldest.key].unheard
	isAnswered := unheard.IsZero() || now.Sub(unheard) < h.s.times.Repeat
	switch {
	case oldest.isNamed:
		waitsFor = "a pause that the service named for " + oldest.verb
	case oldest.key == catchup && isAnswered:
		waitsFor = "an answer with a page of its mail"
	case oldest.isUnheard:
		waitsFor = "a claim that the service grants"
	case since.IsZero():
		waitsFor = "a connection"
	}
	switch waits := h.waitsForAConnection(); {
	case noRights, waits.IsZero():
	case since.IsZero() && h.lacksAConnection(), waits.Before(since) && !h.movedAt.After(waits):
		since, isAnswered = waits, false
	}
	since = h.sinceAnew(since)
	_, isSilent := h.silences[h.still.key]
	isSilent = isSilent && (h.still.key == native.RoleCallVerbCatchup || slices.Contains(leaseVerbs, h.still.key))
	still := over(since) || h.still.service && (isSilent || !h.movedAt.After(h.still.at))
	if still != h.still.service && !noRights {
		h.still.service, h.still.answered, h.still.key, h.still.at = still, still && isAnswered, oldest.key, now
		switch {
		case !still:
			h.movesAgain()
		case h.still.answered:
			h.log().Warn("the role stands still", "waits_for", waitsFor, "since", since)
		default:
			h.log().Error("the role stands still", "waits_for", waitsFor, "since", since)
		}
		if still {
			h.row.say(Word{Kind: WordStill, Role: h.role, Since: since})
		}
	}
	if unheard := h.sinceAnew(h.silences[h.still.key].unheard); h.still.answered && over(unheard) {
		h.still.answered = false
		h.log().Error("the role stands still", "waits_for", waitsFor, "since", unheard)
	}
	asked := h.row.oldest()
	if still := over(asked); still != h.still.host {
		h.still.host = still
		if still {
			level := slog.LevelInfo
			if h.row.refusesAGap() {
				level = slog.LevelError
			}
			h.log().Log(h.s.ctx, level, "the role stands still", "waits_for", "the host", "since", asked)
		} else {
			h.log().Info("the role moves again")
		}
	}
	h.report(now, w, due, asked)
}

func (h *holder) lacksRights() bool { return h.link == nil && h.offline.IsZero() }

func (h *holder) lacksAConnection() bool {
	return h.link == nil && (h.lease.isWanted() && !h.lease.isBarred() || h.isBusy(h.now(), native.RoleCallVerbRelease))
}

func (h *holder) sinceAnew(at time.Time) time.Time {
	if at.IsZero() {
		return at
	}
	return later(at, h.anewAt)
}

func (h *holder) waitsForAConnection() time.Time {
	if h.wished.After(h.offline) && !h.offline.IsZero() {
		return h.wished
	}
	return h.offline
}

func (h *holder) report(now time.Time, w wait, due, asked time.Time) {
	s := RoleStatus{
		Role: h.role, Reason: ReasonNothing,
		LastCall: h.lastCall.verb, LastAnswer: h.lastCall.answer, LastAt: h.lastCall.at,
		WithHost: h.row.opened(), Unconfirmed: len(h.ends), NewerFormat: len(h.newer),
	}
	if s.Epoch = h.lease.epoch(); s.Epoch != 0 {
		s.Held, s.HeldSince = true, h.lease.known.at
	}
	waits := !w.since.IsZero() && (w.verb != native.RoleCallVerbRead || now.Sub(w.since) >= h.s.times.Repeat)
	switch {
	case h.offline.IsZero() && h.lacksAConnection():
		s.Reason = ReasonNoRights
	case h.lease.isBarred() && !s.Held:
		s.Reason = ReasonNotAllowed
	case h.lease.heard.kind == heardPending:
		s.Reason = ReasonPending
	case waits && w.isNamed:
		s.Reason, s.Since = ReasonPause, w.since
	case waits && (h.link == nil || now.Sub(w.since) >= h.s.times.Repeat):
		s.Reason, s.Since = ReasonNoAnswer, w.since
	case h.lacksAConnection():
		s.Reason, s.Since = ReasonNoAnswer, h.waitsForAConnection()
	case !s.Held && !waits:
		s.Reason = ReasonNotHeld
	case !asked.IsZero() || h.row.holds():
		s.Reason = ReasonHost
		if !asked.IsZero() {
			s.Since = asked
		}
	case waits:
		s.Reason, s.Since = ReasonNoAnswer, w.since
	case len(h.newer) > 0:
		s.Reason = ReasonNewerFormat
	}
	switch {
	case h.link == nil:
	case waits:
		s.NextTry = w.next
	default:
		s.NextTry = due
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.Since.IsZero() {
		s.Since = now
		if s.Reason == h.status.Reason {
			s.Since = h.status.Since
		}
	}
	h.status = s
}

func (h *holder) currentStatus() RoleStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status
}
