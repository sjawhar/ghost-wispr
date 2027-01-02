package nativeclient

import (
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

// ReplacedAnswer is what became of the mail of a replaced session.
type ReplacedAnswer string

// The answers. With ReplacedTaken the mail comes here, and with ReplacedLater it comes once that session is gone.
// With ReplacedHeld it went to the session that By names. With ReplacedUnknown the service cannot say where it goes,
// so some of it can be missing. ReplacedWentBack is what the host stores once it has stored a gap of that kind
// that names the session: its mail goes to itself again, on the path before.
const (
	ReplacedTaken    ReplacedAnswer = native.SessionReplacedStatusTaken
	ReplacedLater    ReplacedAnswer = native.SessionReplacedStatusLater
	ReplacedHeld     ReplacedAnswer = native.SessionReplacedStatusHeld
	ReplacedUnknown  ReplacedAnswer = native.SessionReplacedStatusUnknown
	ReplacedWentBack ReplacedAnswer = native.SessionMailGapKindWentBack
)

// ReplacedSession is a session that this one replaced, with what the host has stored of its mail. Answer is empty
// until the service has said it.
type ReplacedSession struct {
	Session string
	Answer  ReplacedAnswer
	By      string
}

// LeftOutSessions says that the service follows Count replaced sessions no longer, and when the newest of them was
// replaced, in milliseconds. Their mail does not come here.
type LeftOutSessions struct {
	Count uint64
	Since uint64
}

const ownMailWaitsMost = time.Minute

type replacedNames struct {
	all       []ReplacedSession
	again     map[string]bool
	until     time.Time
	tries     int
	isWanted  bool
	isDue     bool
	holdsTill time.Time
	leftOut   LeftOutSessions
}

func newReplacedNames(session string, given []ReplacedSession, leftOut LeftOutSessions) (n replacedNames, unfit []ReplacedSession) {
	n = replacedNames{again: map[string]bool{}, leftOut: leftOut}
	for _, r := range given {
		isKnown := slices.ContainsFunc(n.all, func(before ReplacedSession) bool { return before.Session == r.Session })
		switch {
		case r.Session == session || isKnown:
		case native.ValidNativeSessionID(r.Session):
			n.all = append(n.all, r)
		case r.Answer == "":
			unfit = append(unfit, ReplacedSession{Session: r.Session, Answer: ReplacedUnknown})
		}
	}
	n.all = n.all[:min(len(n.all), native.SessionListMaxReplaces)]
	return n, unfit
}

func withPrevious(replaced []ReplacedSession, previous string) []ReplacedSession {
	if previous == "" || slices.ContainsFunc(replaced, func(r ReplacedSession) bool { return r.Session == previous }) {
		return replaced
	}
	return slices.Concat([]ReplacedSession{{Session: previous}}, replaced)
}

func (n *replacedNames) lacks(r ReplacedSession) bool {
	return n.again[r.Session] || r.Answer == ""
}

func (n *replacedNames) has(session string) bool {
	return slices.ContainsFunc(n.all, func(r ReplacedSession) bool { return r.Session == session })
}

func (n *replacedNames) lacksOne() bool { return slices.ContainsFunc(n.all, n.lacks) }

func namesOf(all []ReplacedSession, isMeant func(ReplacedSession) bool) []string {
	names := []string{}
	for _, r := range all {
		if isMeant(r) {
			names = append(names, r.Session)
		}
	}
	return names
}

func (n *replacedNames) forStart(namesAll bool) []string {
	hasAnswer := func(r ReplacedSession) bool { return !n.lacks(r) }
	if !namesAll && !n.isWanted && slices.ContainsFunc(n.all, hasAnswer) {
		return nil
	}
	return namesOf(n.all, func(ReplacedSession) bool { return true })
}

func (n *replacedNames) due(now time.Time) []string {
	if now.Before(n.until) {
		return []string{}
	}
	return namesOf(n.all, n.lacks)
}

func (n *replacedNames) answered(r native.SessionListRequest, words map[string]native.SessionReplaced, now time.Time, limits followLimits) (news []ReplacedSession) {
	if r.Start && n.holdsTill.IsZero() {
		n.holdsTill = now.Add(ownMailWaitsMost)
	}
	n.isWanted = n.isWanted && !(r.Start && r.Replaces != nil && len(r.Replaces) == len(n.all))
	isSilent := false
	for i, have := range n.all {
		if !slices.Contains(r.Replaces, have.Session) {
			continue
		}
		word, isSaid := words[have.Session]
		switch {
		case !isSaid:
			isSilent = true
			n.again[have.Session] = true
			n.until = later(n.until, now.Add(limits.spread(doubled(limits.repeat, n.tries, limits.repeatMost))))
			continue
		case word.Status == native.SessionReplacedStatusTryAgain:
			n.again[have.Session] = true
			n.until = later(n.until, now.Add(namedWait(waitOf(word.RetryAfterMs).wait, limits.spread)))
			continue
		}
		delete(n.again, have.Session)
		is := ReplacedSession{Session: have.Session, Answer: ReplacedAnswer(word.Status), By: word.By}
		switch is.Answer {
		case ReplacedTaken, ReplacedLater, ReplacedHeld:
		default:
			is.Answer, is.By = ReplacedUnknown, ""
		}
		if is != have {
			n.all[i], news = is, append(news, is)
		}
	}
	if n.tries++; !isSilent {
		n.tries = 0
	}
	return news
}

func (n *replacedNames) ownWaitsUntil() time.Time {
	if !n.lacksOne() {
		return time.Time{}
	}
	return n.holdsTill
}

func (n *replacedNames) leavesOut(l *native.SessionList) *LeftOutSessions {
	is := LeftOutSessions{Count: l.LeftOut, Since: l.LeftOutSince}
	if is.Count == 0 || is == n.leftOut {
		return nil
	}
	n.leftOut = is
	return &is
}

func anyIsTaken(words map[string]native.SessionReplaced) bool {
	for _, word := range words {
		if word.Status == native.SessionReplacedStatusTaken {
			return true
		}
	}
	return false
}
