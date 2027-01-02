package nativeclient

import (
	"maps"
	"slices"
	"time"

	"github.com/sjawhar/envoy/internal/contracts"
	"github.com/sjawhar/envoy/listenerwire/native"
)

const (
	changedElsewhere = "changed_elsewhere"
	takenOnByMove    = "move"
)

type followWord int

const (
	toldOn followWord = iota + 1
	toldOff
)

type followChange struct {
	topic  string
	ends   bool
	number uint64
	since  time.Time
	at     time.Time
	told   bool
	tries  int
	id     string
	before []followChange

	wasFollowed bool
	wasPutOff   bool
	word        followWord
}

func (c *followChange) setTries(tries int) {
	c.tries = tries
	for i := range c.before {
		c.before[i].tries = tries
	}
}

func (c *followChange) follows() (numbers []uint64) {
	for _, wish := range append(slices.Clone(c.before), *c) {
		if !wish.ends {
			numbers = append(numbers, wish.number)
		}
	}
	return numbers
}

func (c *followChange) countsTry(carried []uint64, by int) (counted []uint64) {
	for i := range c.before {
		counted = append(counted, c.before[i].countsTry(carried, by)...)
	}
	if slices.Contains(carried, c.number) {
		c.tries, counted = max(0, c.tries+by), append(counted, c.number)
	}
	return counted
}

func (c *followChange) provesFollow() bool {
	isUnmarked := false
	for _, wish := range slices.Backward(append(slices.Clone(c.before), *c)) {
		if wish.isMarked() {
			return !isUnmarked
		}
		isUnmarked = !wish.ends
	}
	return false
}

type followed struct {
	topics       []string
	leaves       map[string][]string
	takenOff     map[string]string
	leftOut      uint64
	leftOutSince uint64
	path         string
	at           *native.SessionListBase
	cameBy       uint64
	untold       []string
}

type followRecord struct {
	followed
	wasAsked    bool
	replaced    []ReplacedSession
	toldLeftOut LeftOutSessions
}

type followAnswer struct {
	topic     string
	ends      bool
	number    uint64
	refused   *native.SessionTopicRefusal
	isRemoved bool
}

type followNews struct {
	number        uint64
	answer        uint64
	removals      []*followRemoval
	gone          bool
	stay          uint64
	list          *followed
	isAdopted     bool
	takenOff      map[string]string
	takenOn       map[string]string
	answered      []followAnswer
	changes       []followChange
	gap           *native.SessionMailPageGap
	followsSlept  bool
	listWasAsked  bool
	listAskIsOver bool
	hasLosses     bool
	replaced      []ReplacedSession
	leavesOut     *LeftOutSessions

	lost     []string
	brought  map[string]string
	ours     []string
	restored []string
	recovery uint64
	prepared bool
}

const endPauseMost = time.Second

type followLimits struct {
	putOff, repeat, repeatList, repeatMost, stalled time.Duration
	spread                                          func(time.Duration) time.Duration
}

type followWait struct {
	topic string
	since time.Time
}

type followDue struct {
	list     *native.SessionListRequest
	news     *followNews
	asksHost bool
	waits    []followWait
	refused  string
	token    bool
}

type followNeed struct {
	is    bool
	since uint64
}

func (n *followNeed) paidBy(call uint64) {
	if call > n.since {
		n.is = false
	}
}

type followSent struct {
	number  uint64
	saves   uint64
	stale   bool
	topics  []string
	isWhole bool
	base    *native.SessionListBase
	changes []uint64
	start   bool
	request native.SessionListRequest
	context string
	at      time.Time
	other   string
	passive bool
	isOwed  bool

	onceAnswered time.Time
}

type follows struct {
	session string
	limits  followLimits
	online  bool

	fresh     bool
	first     listNumber
	listID    string
	log       string
	left      map[string]bool
	late      bool
	signs     followNeed
	owes      followNeed
	isForLog  bool
	reconcile followNeed
	differs   native.SessionListBase
	restate   followNeed
	unsettled bool

	asksHost     bool
	asked        bool
	adoption     *followAdoption
	recovery     followRecovery
	listWasAsked bool
	hasTaken     bool
	adding       []string

	changes  []*followChange
	numbers  uint64
	oneByOne bool
	most     int
	added    []string
	removals map[string]*followRemoval
	refused  map[string]*followRefusal
	saves    uint64

	call       boxCall
	calls      uint64
	tries      []followSent
	sent       followSent
	answers    uint64
	started    uint64
	noMail     followPause
	unlisted   followPause
	savedPause followPause
	refusal    string
	refusedNow bool

	names  replacedNames
	known  followBaseline
	news   []*followNews
	given  bool
	newsAt time.Time

	context      string
	pathChange   *uint64
	tokenAsked   bool
	wantsToken   bool
	rights       followRights
	restated     map[followContexts]time.Time
	restateAt    time.Time
	restateTries int
	pauses       followPauses
	sign         uint64
	isSigned     bool
	recoveries   uint64
	recovering   uint64
	confirmed    time.Time
	gapped       map[native.SessionListBase]bool
	endsBy       time.Time
	endPause     time.Duration

	settled uint64

	ending, closing, ended bool
	awaitsIDs, handsOver   bool
	outAtEnd               []followSent
	lateMade               int
	lingers                bool
}

func newFollows(session string, limits followLimits, fresh bool, saved followRecord, changes []followChange) *follows {
	f := &follows{
		session: session, limits: limits, fresh: fresh, left: map[string]bool{}, known: followBaseline{followed: saved.followed},
		signs: followNeed{is: true}, owes: followNeed{is: true},
		listWasAsked: saved.wasAsked,
		restated:     map[followContexts]time.Time{}, gapped: map[native.SessionListBase]bool{},
		removals: map[string]*followRemoval{}, refused: map[string]*followRefusal{},
	}
	if saved.at != nil {
		f.log = saved.at.LogID
		for t, reason := range saved.takenOff {
			f.removals[t] = &followRemoval{topic: t, reason: reason, list: listNumber{saved.at.LogID, saved.at.ListSeq}, isTold: true}
		}
	}
	if saved.wasAsked {
		f.recoveries, f.recovering = 1, 1
	}
	for _, c := range changes {
		c.setTries(1)
		c.wasPutOff = true
		f.addChange(c)
	}
	var unfit []ReplacedSession
	f.names, unfit = newReplacedNames(session, saved.replaced, saved.toldLeftOut)
	f.tell(followNews{replaced: unfit})
	return f
}

func (f *follows) connect(changed bool, now time.Time) {
	f.online, f.isSigned, f.tries, f.adding, f.noMail = true, false, nil, nil, followPause{}
	f.recovery.noLists = followPause{times: min(f.recovery.noLists.times, 1)}
	again := f.call.at
	f.call.connected(now)
	if f.state() == listEnds {
		f.call.at = again
	}
	if changed {
		if f.restateTries > 0 {
			f.pauses.times = max(f.pauses.times, f.restateTries+1)
			f.pauses.until = slices.MaxFunc([]time.Time{f.pauses.until, f.restateAt}, time.Time.Compare)
		}
		f.first = listNumber{}
		f.owesSignIn(false)
	}
}

func (f *follows) disconnect() {
	f.online, f.tries, f.adding = false, nil, nil
	f.call.number = 0
}

func (f *follows) pending(topic string) *followChange {
	at := slices.IndexFunc(f.changes, func(c *followChange) bool { return c.topic == topic })
	if at < 0 {
		return nil
	}
	return f.changes[at]
}

func (f *follows) addChange(c followChange) {
	if c.number < madeHere {
		f.numbers = max(f.numbers, c.number)
	}
	if old := f.pending(c.topic); old != nil {
		if c.number == old.number && c.id == old.id {
			return
		}
		c.since, c.told, c.word = old.since, old.told, old.word
		prior := *old
		prior.before = nil
		c.before = append(append(slices.Clone(old.before), prior), c.before...)
		for _, b := range c.before {
			if !c.ends && b.at.After(c.at) {
				c.at = b.at
			}
		}
	}
	f.changes = slices.DeleteFunc(f.changes, func(old *followChange) bool { return old.topic == c.topic })
	f.changes = append(f.changes, &c)
}

func (f *follows) wishes(topic string, ends, wasFollowed bool, now time.Time) uint64 {
	if f.state().isTheEnd() {
		return 0
	}
	f.numbers++
	f.addChange(followChange{topic: topic, ends: ends, number: f.numbers, since: now, wasFollowed: wasFollowed})
	return f.numbers
}

func (f *follows) hostList(changes []followChange, known bool, now time.Time) {
	if !f.asksHost {
		return
	}
	defer f.endsWhatIsThrough(now)
	f.asksHost = false
	var topics []string
	if known {
		for _, c := range changes {
			if f.pending(c.topic) == nil {
				if f.oneByOne {
					f.pauses.parts = append(f.pauses.parts, c.number)
				}
				if slices.Contains(f.pauses.saved, c.topic) {
					f.pauses.changes = append(f.pauses.changes, c.number)
				}
			}
			f.addChange(c)
			if !c.ends && !f.pending(c.topic).at.After(now) {
				topics = append(topics, c.topic)
			}
		}
	}
	if a := f.adoption; a != nil {
		f.adoption = nil
		if known {
			a.news.restored = f.restored(a.result.List)
		}
		f.takesIn(a)
		if a.isLeft {
			f.signInAgain()
		}
		return
	}
	if !known {
		f.tell(followNews{gone: true, stay: f.recovery.stay})
		return
	}
	f.sendsWhole(topics, now)
}

func (f *follows) changesWhatTheHostGives() bool {
	return slices.ContainsFunc(f.news, func(n *followNews) bool {
		return slices.ContainsFunc(n.removals, func(r *followRemoval) bool {
			return slices.Contains(f.known.topics, r.topic) || f.pending(r.topic) != nil
		}) ||
			slices.ContainsFunc(n.answered, func(a followAnswer) bool { return a.number != 0 }) ||
			n.list != nil && slices.ContainsFunc(n.list.topics, func(t string) bool { return !slices.Contains(f.known.topics, t) })
	})
}

func (f *follows) givesUp() {
	for i := range f.tries {
		f.tries[i].stale = true
	}
}

func (f *follows) signInAgain() {
	f.leaves()
	f.log = ""
	f.signs = followNeed{true, f.calls}
	f.owesSignIn(true)
	f.givesUp()
}

func (f *follows) leaves() {
	if f.log != "" {
		f.left[f.log], f.late = true, false
	}
}

func (f *follows) otherLog(id string) {
	if f.left[id] && id != f.log {
		f.late = true
		return
	}
	f.namesLog(id)
}

func (f *follows) pageNames(id string) {
	if f.late {
		f.namesLog(id)
	}
}

func (f *follows) namesLog(id string) {
	if !f.hasTaken || f.log == "" || id == f.log {
		return
	}
	switch f.state() {
	case listRests, listOwesSignIn, listWaitsForNotice:
	case listWaitsForHost:
		if f.adoption == nil || id == f.adoption.result.List.LogID {
			return
		}
		f.adoption.isLeft = true
	default:
		return
	}
	f.signInAgain()
}

func (f *follows) owesSignIn(isForLog bool) {
	f.isForLog = isForLog && (!f.owes.is || f.isForLog)
	f.owes = followNeed{true, f.calls}
}

func (f *follows) mailHasNoList(now time.Time) {
	f.owesSignIn(false)
	if f.state().isTheEnd() {
		return
	}
	f.noMail.times++
	f.noMail.until = now.Add(f.pause(f.noMail.times))
}

func (f *follows) mailCame() { f.noMail.times = 0 }

func (f *follows) end(until time.Time, pause time.Duration) {
	f.ending, f.endsBy, f.endPause, f.tokenAsked = true, until, pause, false
	f.changes, f.news, f.given = nil, nil, false
	f.asksHost, f.adoption, f.recovery, f.pauses, f.noMail, f.unlisted = false, nil, followRecovery{}, followPauses{}, followPause{}, followPause{}
	f.restateAt, f.restateTries = time.Time{}, 0
}

func (f *follows) maySignIn(s followSent) bool {
	return !s.stale && f.owes.is && s.number > f.owes.since
}

func (f *follows) isASignInOut() bool {
	return slices.ContainsFunc(f.tries, func(s followSent) bool { return s.start })
}

func (f *follows) closes(now time.Time, isHeld bool) {
	if f.state() != listWaitsToEnd || now.Before(f.endsBy) && (isHeld || f.isASignInOut()) {
		return
	}
	if f.handsOver {
		f.outAtEnd = slices.DeleteFunc(f.tries, func(s followSent) bool { return !s.start })
	}
	f.callEnds(now)
	f.call = boxCall{at: now}
	f.closing, f.ended = true, f.listID == ""
}

func (f *follows) comesLate(number uint64, a *native.SessionCallAnswer[native.SessionListResult], now time.Time) {
	at := slices.IndexFunc(f.outAtEnd, func(s followSent) bool { return s.number == number })
	if at < 0 {
		return
	}
	f.outAtEnd = slices.Delete(f.outAtEnd, at, at+1)
	if a == nil || a.Result == nil || a.Result.Status != native.SessionListStatusStored || a.Result.List == nil || a.Result.List.ListID == f.listID {
		return
	}
	f.listID, f.ended, f.lateMade = a.Result.List.ListID, false, f.lateMade+1
	f.tries, f.call = nil, boxCall{at: now}
}

func (f *follows) next(now time.Time, isHeld bool) (due followDue) {
	f.closes(now, isHeld)
	f.names.isDue = len(f.names.due(now)) > 0
	at := slices.IndexFunc(f.news, func(n *followNews) bool { return n.listWasAsked || n.listAskIsOver })
	if at >= 0 && f.news[at].listWasAsked && f.listWasAsked {
		f.news = slices.Delete(f.news, at, at+1)
		f.recovers(now)
	}
	if f.asksHost && !f.asked && !f.changesWhatTheHostGives() {
		due.asksHost, f.asked = true, true
	}
	for _, c := range f.changes {
		if !c.told && !now.Before(c.since.Add(f.limits.stalled)) {
			c.told = true
			due.waits = append(due.waits, followWait{c.topic, c.since})
		}
	}
	if f.refusedNow {
		due.refused, f.refusedNow = f.refusal, false
	}
	if len(f.news) > 0 && !f.given && !now.Before(f.newsAt) {
		if !f.news[0].prepared {
			f.news[0] = f.says(*f.news[0])
			f.news[0].prepared = true
		}
		f.given, due.news = true, f.news[0]
	}
	if f.online && f.wantsToken && !f.tokenAsked && !f.state().isTheEnd() {
		f.tokenAsked, due.token = true, true
	}
	if !f.online || !f.call.isDue(now) || !f.goes(now) || f.tokenAsked || f.pausedUntil().After(now) {
		return due
	}
	if f.foreignRights() && !f.rights.isFresh {
		f.tokenAsked, due.token = true, true
		return due
	}
	due.list = f.request(now)
	f.sent.number, f.sent.request = f.calls, *due.list
	f.tries = append(f.tries, f.sent)
	if due.list.Start {
		f.adding = nil
		for i := range f.tries {
			f.tries[i].stale = f.tries[i].stale || !f.tries[i].start
		}
	}
	f.adding = joined(f.adding, due.list.Add)
	return due
}

func (f *follows) request(now time.Time) *native.SessionListRequest {
	f.calls++
	if f.isPassive() {
		f.call.tries = f.restateTries
		f.restateTries++
	}
	tries := f.call.tries
	f.call.goes(f.calls, now, f.limits.repeat, f.limits.repeatMost, f.limits.spread)
	onceAnswered, state := f.call.at, f.state()
	if state != listEnds {
		f.call.at = now.Add(f.limits.spread(doubled(f.limits.repeatList, tries, f.limits.repeatMost)))
	}
	r := &native.SessionListRequest{RequestID: callID(f.calls)}
	hadNames := f.sent.request.Replaces != nil && !f.sent.start
	f.sent = followSent{saves: f.saves, base: f.base(), context: f.context, at: now, onceAnswered: onceAnswered, passive: f.isPassive()}
	if f.foreignRights() {
		f.sent.other = f.rights.context
	}
	if state == listEnds {
		if !f.lingers {
			f.call.at = now.Add(f.endPause)
		}
		r.End = f.listID
		return r
	}
	r.Start, r.Base, r.NewSession = f.signs.is, f.sent.base, f.fresh
	f.sent.start = r.Start
	if r.Start {
		r.PathChange, r.PathChangeSaved = f.pathChange, f.known.path
		r.Replaces = f.names.forStart(f.fresh || state == listGoesWhole)
	}
	switch {
	case state == listGoesWhole:
		r.Whole, r.LastWrite, r.CameBy, r.Add = true, f.recovery.lastWrite, f.recovery.stay, slices.Clone(f.recovery.topics)
		f.sent.isWhole = true
		for _, c := range f.changes {
			if slices.Contains(r.Add, c.topic) {
				f.sent.changes = append(f.sent.changes, c.countsTry(c.follows(), 1)...)
			}
		}
	case state == listRests && !f.restate.is && f.names.isDue && !(hadNames && f.hasDueChange(now)):
		r.Replaces = f.names.due(now)
	case state == listRests && !f.restate.is:
		f.carries(r, now)
	}
	f.sent.topics = r.Add
	f.sent.isOwed = !f.sent.passive && (state != listRests || f.restate.is || len(r.Add)+len(r.Remove)+len(r.Saved)+len(r.Replaces) > 0)
	return r
}

func (f *follows) carries(r *native.SessionListRequest, now time.Time) {
	isFull := func() bool { return f.most > 0 && len(r.Remove)+len(r.Saved) == f.most }
	saved := f.savedTopics()
	if f.oneByOne && now.Before(f.savedPause.until) {
		saved = nil
	}
	apart := f.oneByOne && (len(saved) > 0 || slices.ContainsFunc(f.changes, func(c *followChange) bool { return c.ends }))
	for _, c := range f.changes {
		switch {
		case now.Before(c.at) || f.isHeld(c) || c.ends && isFull():
			continue
		case c.ends:
			r.Remove = append(r.Remove, c.topic)
		case f.oneByOne && (apart || len(r.Add) > 0):
			continue
		default:
			r.Add = append(r.Add, c.topic)
		}
		c.tries++
		f.sent.changes = append(f.sent.changes, c.number)
	}
	for _, t := range saved {
		if !isFull() {
			r.Saved = append(r.Saved, t)
		}
	}
}

func (f *follows) answered(number uint64, a *native.SessionCallAnswer[native.SessionListResult], now time.Time) {
	f.comesLate(number, a, now)
	at := slices.IndexFunc(f.tries, func(s followSent) bool { return s.number == number })
	if at < 0 || a != nil && a.RequestID != "" && a.RequestID != callID(number) {
		return
	}
	f.sent = f.tries[at]
	f.tries = slices.Delete(f.tries, at, at+1)
	isNewest := f.call.ends(number)
	if isNewest && f.sent.onceAnswered.Before(f.call.at) {
		f.call.at = f.call.earliest(f.sent.onceAnswered)
	}
	defer f.endsWhatIsThrough(now)
	if a != nil && a.Result != nil && a.Result.Status == native.SessionListStatusEnded && f.sent.request.End == "" {
		a = nil
	}
	if a != nil && (a.Result != nil && a.Result.Status != native.SessionListStatusStored || a.Refusal != nil && a.Refusal.Code != native.SessionCallRefusalUnavailable) {
		for _, c := range f.changes {
			c.countsTry(f.sent.changes, -1)
		}
	}
	if a != nil && a.Result != nil && a.Result.List != nil && !(f.ending && f.handsOver && a.Result.Status == native.SessionListStatusChanged) {
		f.listID = a.Result.List.ListID
	}
	state := f.state()
	switch {
	case a == nil || a.Result == nil && a.Refusal == nil, state == listEnds && a.Refusal != nil && a.Refusal.Code == native.SessionCallRefusalUnavailable:
		if f.lingers && a != nil && a.Refusal != nil {
			f.call.refused(*a.Refusal, now, f.limits.spread)
		}
		return
	case state == listWaitsToEnd && (a.Refusal == nil || a.Refusal.Code == native.SessionCallRefusalListTooLarge):
		if r := a.Result; r != nil && !f.sent.stale {
			switch {
			case r.Status == native.SessionListStatusStored && r.List != nil:
				f.isSignedIn(number, r.List)
			case r.Status == native.SessionListStatusNoList:
				f.owes, f.isForLog = followNeed{true, number}, false
			}
		}
		f.tries = slices.DeleteFunc(f.tries, func(s followSent) bool {
			if !f.sent.start {
				return !s.start
			}
			return s.stale || !f.sent.stale
		})
		return
	case state == listWaitsToEnd:
		f.isRefused(*a.Refusal, isNewest, now)
		return
	case f.sent.stale && (a.Refusal == nil || a.Refusal.Code == native.SessionCallRefusalListTooLarge):
		f.tries = slices.DeleteFunc(f.tries, func(s followSent) bool { return s.stale && s.start == f.sent.start })
		isOut := slices.ContainsFunc(f.tries, func(s followSent) bool { return s.number == f.call.number })
		if !isOut && (f.call.number != 0 || f.calls == f.owes.since) {
			others := f.tries
			f.callEnds(now)
			f.tries = others
		}
		return
	case f.sent.stale && !(isNewest && a.Refusal.Code == native.SessionCallRefusalUnavailable):
		return
	case a.Refusal == nil:
		f.answers++
		if f.sent.start {
			f.started = f.answers
		}
	}
	if a.Refusal != nil {
		f.isRefused(*a.Refusal, isNewest, now)
		return
	}
	f.refusal = ""
	paused := f.callEnds(now)
	if state == listEnds {
		f.ended = true
		return
	}
	r := a.Result
	switch r.Status {
	case native.SessionListStatusStored:
		if r.List != nil {
			f.pausesSaved(r, now)
			f.isStored(number, r, now)
		}
	case native.SessionListStatusChanged:
		if r.List == nil {
			f.call = paused
			return
		}
		if b := f.sent.base; b != nil && *b == r.List.SessionListBase && !f.sent.isWhole {
			f.call = paused
		}
		f.pausesSaved(r, now)
		f.isChanged(number, r, now)
	case native.SessionListStatusNoList:
		f.pausesSaved(r, now)
		f.noList(r, now)
	}
}

func (f *follows) callEnds(now time.Time) (paused boxCall) {
	paused = f.call
	paused.number = 0
	f.tries, f.adding, f.call = nil, nil, boxCall{at: paused.earliest(now), until: paused.until}
	return paused
}

func (f *follows) splits(sent followSent) bool {
	r := sent.request
	ends := len(r.Remove) + len(r.Saved)
	switch {
	case r.Whole || len(r.Add) == 0 && ends < 2:
		return false
	case len(r.Add) == 0:
		f.most = ends / 2
	case len(r.Add)+ends == 1:
		f.oneByOne = true
		at := slices.IndexFunc(f.changes, func(c *followChange) bool { return !c.ends && slices.Contains(sent.changes, c.number) })
		if at < 0 {
			return true
		}
		c := f.changes[at]
		if len(f.savedTopics()) > 0 {
			c.at = f.savedPause.until
			return true
		}
		f.changes = slices.Delete(f.changes, at, at+1)
		if slices.Contains(f.pauses.changes, c.number) && slices.Contains(f.savedTopics(), c.topic) {
			f.pauses.saved = append(f.pauses.saved, c.topic)
		}
		n := followNews{}
		f.answersChange(&n, c, &native.SessionTopicRefusal{Topic: c.topic, Reason: native.SessionCallRefusalListTooLarge})
		f.tell(n)
	default:
		f.oneByOne = true
	}
	return true
}

func (f *follows) isRefused(r native.SessionCallRefusal, isNewest bool, now time.Time) {
	if r.Code == native.SessionCallRefusalListTooLarge && f.splits(f.sent) {
		f.pauses.parts = joined(f.pauses.parts, f.sent.changes)
		f.pauses.savedParts = joined(f.pauses.savedParts, f.sent.request.Saved)
		f.pausesEndWith(followSent{})
		f.callEnds(now)
		return
	}
	isWait := r.Code == native.SessionCallRefusalUnavailable
	if !isWait && f.refusal != r.Code {
		f.refusal, f.refusedNow = r.Code, true
	}
	if !isNewest && !isWait && !f.state().isTheEnd() {
		return
	}
	before := f.call.at
	f.call.refused(r, now, f.limits.spread)
	f.call.beat = f.call.beat || r.Code == native.SessionCallRefusalNoList
	if !isNewest && f.call.at.Before(before) {
		f.call.at = before
	}
}

func (f *follows) answersChange(n *followNews, c *followChange, no *native.SessionTopicRefusal) {
	isHosts := false
	for _, old := range append(slices.Clone(c.before), *c) {
		n.answered = append(n.answered, followAnswer{topic: old.topic, ends: old.ends, number: old.number, refused: no})
		isHosts = isHosts || old.number < madeHere
	}
	if isHosts {
		f.settled++
	}
}

func (f *follows) isStored(number uint64, r *native.SessionListResult, now time.Time) {
	n := followNews{answer: f.answers, replaced: f.names.answered(f.sent.request, r.Replaced, now, f.limits)}
	var named []string
	refusals := map[string]*native.SessionTopicRefusal{}
	for _, no := range r.Refused {
		named, refusals[no.Topic] = append(named, no.Topic), &no
	}
	var later []string
	var again time.Time
	if r.Later != nil {
		later, again = r.Later.Topics, now.Add(namedWait(waitOf(r.Later.RetryAfterMs).wait, f.limits.spread))
	}
	f.changes = slices.DeleteFunc(f.changes, func(c *followChange) bool {
		if !c.ends && slices.Contains(later, c.topic) {
			c.at, c.wasPutOff = again, true
			return false
		}
		if !slices.Contains(f.sent.changes, c.number) {
			return false
		}
		f.answersChange(&n, c, refusals[c.topic])
		return true
	})
	saved := f.willHave()
	for _, topic := range append(named, later...) {
		wishes, isCarried := f.standing(topic), slices.Contains(f.sent.topics, topic)
		switch {
		case isCarried && !f.sent.isWhole:
		case len(wishes) != 0 && wishes[len(wishes)-1].ends:
		case refusals[topic] != nil:
			if !slices.ContainsFunc(n.answered, func(a followAnswer) bool { return a.topic == topic }) && !f.wasRefused(topic, refusals[topic].Reason) {
				n.answered = append(n.answered, followAnswer{topic: topic, refused: refusals[topic]})
				f.refused[topic] = &followRefusal{no: refusals[topic]}
			}
		case len(wishes) == 0 && (!isCarried || saved.had(topic, r.List.CameBy)):
			f.deferred(&n, r.List.ListID, topic, again, now)
		}
	}
	switch {
	case f.sent.isWhole:
		f.recovery = followRecovery{}
	case len(f.sent.changes)+len(f.sent.request.Saved) > 0:
		f.unlisted = followPause{}
	}
	if f.sent.start && f.unlisted.times > 1 && f.unlisted.until.IsZero() {
		f.unlisted.until = now.Add(f.pause(f.unlisted.times - 1))
	}
	f.isSignedIn(number, r.List)
	if f.names.isWanted && !f.signs.is {
		f.signs = followNeed{true, f.calls}
	}
	f.restate.paidBy(number)
	f.reconciled(number, r.List.SessionListBase)
	f.fresh = false
	if f.sent.other != "" && !f.sent.isWhole {
		f.restated[followContexts{f.sent.context, f.sent.other}] = f.sent.at
	}
	f.restateAt, f.restateTries = time.Time{}, 0
	f.added = slices.Clone(r.Added)
	f.pausesEndWith(f.sent)
	f.adopt(r, n, f.sent, nil)
}

func (f *follows) endsWhatIsThrough(now time.Time) {
	isThrough := f.isThrough(now)
	if isThrough || f.isPassive() {
		f.pauses = followPauses{}
	}
	if isThrough {
		f.unlisted = followPause{}
	}
	if isThrough && f.call.number == 0 && f.call.at.After(now) {
		f.call.at = f.call.earliest(now)
	}
	if !slices.ContainsFunc(f.changes, func(c *followChange) bool { return !c.ends }) {
		f.oneByOne = false
	}
	if len(f.savedTopics()) == 0 && !slices.ContainsFunc(f.changes, func(c *followChange) bool { return c.ends }) {
		f.most = 0
	}
}

func (f *follows) isSignedIn(number uint64, l *native.SessionList) {
	was := f.mail().signedIn
	f.signs.paidBy(number)
	f.owes.paidBy(number)
	if f.first.logID != l.LogID {
		f.first = listNumber{l.LogID, l.ListSeq}
	}
	isNew := !was && f.mail().signedIn
	if isNew {
		f.sign++
	}
	f.isSigned = f.isSigned || isNew || f.sent.start
}

type followRefusal struct {
	no    *native.SessionTopicRefusal
	saves uint64
}

func (f *follows) wasRefused(topic, reason string) bool {
	r := f.refused[topic]
	return r != nil && r.no.Reason == reason && (r.saves == 0 || f.sent.saves < r.saves)
}

func (f *follows) savedTopics() (topics []string) {
	for _, t := range f.added {
		if slices.Contains(f.known.topics, t) && f.pending(t) == nil && f.removals[t] == nil {
			topics = append(topics, t)
		}
	}
	for _, t := range slices.Sorted(maps.Keys(f.removals)) {
		if f.isRemoved(t) && f.pending(t) == nil && !slices.Contains(topics, t) {
			topics = append(topics, t)
		}
	}
	return topics
}

func (f *follows) believes(topic string) bool {
	c := f.pending(topic)
	return c != nil && (c.word == toldOn || c.word != toldOff && c.provesFollow())
}

func (f *follows) takes(l *native.SessionList) {
	if f.log != "" && f.log != l.LogID {
		f.leaves()
		f.reconcile.is = false
	}
	f.log, f.hasTaken = l.LogID, true
}

func reasons(takenOff map[string][]string) map[string]string {
	by := map[string]string{}
	for reason, topics := range takenOff {
		for _, t := range topics {
			by[t] = reason
		}
	}
	return by
}

func (f *follows) listOf(l *native.SessionList) followed {
	has := followed{topics: slices.Clone(l.Topics), leaves: map[string][]string{}, takenOff: reasons(l.TakenOff), leftOut: l.LeftOut, leftOutSince: l.LeftOutSince, path: f.willHave().path, at: &l.SessionListBase, cameBy: l.CameBy}
	for _, gap := range l.LeavesOut {
		has.leaves[gap.Topic] = slices.Clone(gap.What)
	}
	return has
}

func (f *follows) tell(n followNews) {
	if n.list == nil && len(n.answered)+len(n.changes)+len(n.replaced) == 0 && !n.gone && !n.listWasAsked && !n.listAskIsOver && !n.hasLosses {
		return
	}
	last := len(f.news) - 1
	if last >= 0 && !f.news[last].prepared && !n.standsAlone() && !f.news[last].standsAlone() && !f.isBack(f.news[last]) {
		old := f.news[last]
		old.settles(&n)
		if n.list != nil {
			old.list, old.isAdopted = n.list, old.isAdopted || n.isAdopted
			old.removals = append(old.removals, n.removals...)
			old.answer = max(old.answer, n.answer)
		}
		old.answered = append(old.answered, n.answered...)
		old.changes = append(old.changes, n.changes...)
		old.replaced = append(old.replaced, n.replaced...)
		if n.leavesOut != nil {
			old.leavesOut = n.leavesOut
		}
		return
	}
	f.numbers++
	n.number = f.numbers
	f.news = append(f.news, &n)
}

func (f *follows) hasNewsToCome() bool {
	return len(f.news) > 1 || len(f.news) == 1 && !f.given
}

func (n *followNews) tellsAsOn() []string {
	if n.prepared {
		return slices.Sorted(maps.Keys(n.takenOn))
	}
	return append(slices.Sorted(maps.Keys(n.brought)), slices.DeleteFunc(slices.Clone(n.lost), func(t string) bool { return !slices.Contains(n.list.topics, t) })...)
}

func (n *followNews) standsAlone() bool {
	return n.gap != nil || n.listWasAsked || n.listAskIsOver || n.gone || len(n.restored) > 0
}

func (n *followNews) settles(next *followNews) {
	for _, a := range next.answered {
		n.changes = slices.DeleteFunc(n.changes, func(c followChange) bool { return c.number == a.number })
		delete(n.brought, a.topic)
	}
	for t, a := range newestAnswers(next.answered) {
		if !a.ends && n.list != nil && !slices.Contains(n.list.topics, t) {
			n.lost = without(n.lost, t)
		}
	}
	for _, t := range next.ours {
		n.lost = without(n.lost, t)
	}
	if next.list == nil {
		return
	}
	maps.DeleteFunc(n.brought, func(t, _ string) bool { return !slices.Contains(next.list.topics, t) })
	if n.brought == nil {
		n.brought = map[string]string{}
	}
	maps.Copy(n.brought, next.brought)
	n.lost = joined(n.lost, next.lost)
}

func newestAnswers(answered []followAnswer) map[string]followAnswer {
	by := map[string]followAnswer{}
	for _, a := range answered {
		by[a.topic] = a
	}
	return by
}

func (f *follows) isFollowedAgain(end followAnswer) (isAgain bool) {
	if wishes := f.standing(end.topic); len(wishes) > 0 {
		return !wishes[len(wishes)-1].ends
	}
	for _, n := range f.news {
		if a, isAnswered := newestAnswers(n.answered)[end.topic]; isAnswered && a.number > end.number {
			isAgain = !a.ends
		}
	}
	return isAgain
}

func without(topics []string, topic string) []string {
	return slices.DeleteFunc(slices.Clone(topics), func(t string) bool { return t == topic })
}

func (f *follows) judges(n *followNews, r *native.SessionListResult) {
	was, has := f.willHave(), n.list
	isComparable := was.compares(has.cameBy)
	answered := map[string]bool{}
	for _, a := range n.answered {
		answered[a.topic] = !a.ends && a.refused == nil
	}
	n.brought = map[string]string{}
	for _, t := range has.topics {
		delete(f.refused, t)
		follows, isAnswered := answered[t]
		isUntold := slices.Contains(was.untold, t) && !isAnswered
		had := slices.Contains(was.topics, t) && !isUntold
		if isAnswered {
			had = follows
		}
		switch {
		case had, f.isOwnName(t):
		case slices.Contains(r.Added, t):
			n.brought[t] = takenOnByMove
		case isUntold:
			if len(r.Added) == 0 {
				has.untold = append(has.untold, t)
			}
		case f.hasTried(t):
			n.ours = append(n.ours, t)
		case f.wished(t).follows:
		case isComparable:
			n.brought[t] = changedElsewhere
		default:
			has.untold = append(has.untold, t)
		}
	}
	before := was.topics
	if !isComparable {
		before = nil
		for _, waiting := range f.news {
			before = joined(before, waiting.tellsAsOn())
		}
	}
	for _, t := range before {
		follows, isAnswered := answered[t]
		switch {
		case slices.Contains(has.topics, t), has.takenOff[t] != "", slices.Contains(n.restored, t), f.isOwnName(t):
		case isAnswered && !follows, f.wished(t).ends:
		case r.Later != nil && slices.Contains(r.Later.Topics, t):
		default:
			n.lost = append(n.lost, t)
		}
	}
}

func (f *follows) says(n followNews) *followNews {
	if n.list == nil {
		return &n
	}
	n.takenOff, n.takenOn = map[string]string{}, map[string]string{}
	for _, r := range n.removals {
		n.takenOff[r.topic] = r.reason
	}
	for _, t := range n.restored {
		n.takenOn[t] = changedElsewhere
	}
	newest := func(t string) (c followChange) {
		if wishes := f.standing(t); len(wishes) > 0 {
			c = wishes[len(wishes)-1]
		}
		return c
	}
	told := slices.Clone(f.known.topics)
	for t, a := range newestAnswers(n.answered) {
		if a.ends && f.isFollowedAgain(a) {
			continue
		}
		told = without(told, t)
		if !a.ends && a.refused == nil {
			told = append(told, t)
		}
	}
	for _, t := range n.lost {
		switch {
		case !slices.Contains(told, t) && !f.believes(t), n.takenOff[t] != "", n.takenOn[t] != "":
		case slices.Contains(n.list.topics, t):
			n.takenOn[t] = changedElsewhere
		case newest(t).ends:
		default:
			n.takenOff[t] = changedElsewhere
		}
	}
	for t, reason := range n.brought {
		c := newest(t)
		if n.takenOn[t] == "" && (reason != changedElsewhere || c.topic == "" || c.ends) {
			n.takenOn[t] = reason
		}
	}
	list := *n.list
	list.untold = slices.DeleteFunc(slices.Clone(list.untold), func(t string) bool { return n.takenOn[t] != "" })
	n.list = &list
	n.answered = append(slices.Clone(n.answered), f.endedBy(n.removals)...)
	return &n
}

func (f *follows) isOwnName(topic string) bool {
	if owner, isSubagent := contracts.TaskSubagentTopicOwner(topic); isSubagent {
		return owner == f.session
	}
	twin, _ := contracts.LegacyTwin(topic)
	return slices.Contains([]string{topic, twin}, contracts.LegacyAgentSubject(f.session))
}

func (f *follows) isSaved(number uint64, now time.Time) {
	if !f.given || f.news[0].number != number {
		return
	}
	n := f.news[0]
	f.news, f.given = f.news[1:], false
	f.newsAt = now
	f.saves++
	for _, r := range n.removals {
		r.isTold, r.saves = true, f.saves
		f.dropsMarked(r.topic)
		f.recovery.topics = slices.DeleteFunc(f.recovery.topics, func(t string) bool {
			return t == r.topic && f.removals[t] == r && (f.recovery.isRemembered || f.pending(t) == nil)
		})
	}
	for _, a := range n.answered {
		if r := f.refused[a.topic]; r != nil && r.no == a.refused {
			r.saves = f.saves
		}
	}
	f.known.saves(n)
	if n.listAskIsOver {
		f.listWasAsked = false
		if n.recovery == f.recovering {
			f.recovering = 0
		}
	}
	if n.listWasAsked {
		f.listWasAsked = true
		f.recovers(now)
	}
	if n.gone {
		f.sendsWhole(nil, now)
		f.recovery.topics = nil
	}
	if n.list != nil {
		for _, c := range f.changes {
			switch {
			case n.takenOn[c.topic] != "":
				c.word, c.wasFollowed = toldOn, false
				for i := range c.before {
					c.before[i].wasFollowed = false
				}
			case n.takenOff[c.topic] != "":
				c.word = toldOff
			}
		}
	}
	f.endsWhatIsThrough(now)
}

func (f *follows) isPutOff(number uint64, now time.Time) {
	if f.given && f.news[0].number == number {
		f.given, f.newsAt = false, now.Add(f.limits.putOff)
		f.dropsOldEnds(now)
	}
}

type followBeat struct {
	list     listNumber
	takenOff map[string][]string
	names    bool
	answers  uint64
	write    string
	listRead bool
	gaps     bool
	saves    uint64
	sent     time.Time
}

func (f *follows) freed(now time.Time) {
	if !f.call.beat {
		return
	}
	f.call.beat = false
	f.call.at = f.call.earliest(now)
}

func (f *follows) beats(h followBeat, now time.Time) bool {
	confirmed := f.confirms(h)
	if confirmed && h.sent.After(f.confirmed) {
		f.confirmed = h.sent
	}
	if !f.online {
		return false
	}
	if f.state().isTheEnd() {
		return confirmed
	}
	if h.names && h.answers >= f.started {
		f.names.isWanted = true
		if !f.signs.is {
			f.signs = followNeed{true, f.calls}
		}
	}
	if f.log == "" && !f.hasTaken || h.answers != f.answers {
		return confirmed
	}
	switch f.state() {
	case listRests, listOwesSignIn, listWaitsForNotice:
		if f.log == "" || h.list.logID != f.log {
			f.namesLog(h.list.logID)
		} else if names := (native.SessionListBase{LogID: h.list.logID, ListSeq: h.list.seq, Write: h.write}); names != *f.base() {
			f.differs = names
			if !f.reconcile.is {
				f.reconcile = followNeed{true, f.calls}
			}
		}
	}
	if h.list.seq == 0 {
		return confirmed
	}
	has := f.willHave().followed
	has.takenOff = f.undecided(reasons(h.takenOff))
	n := followNews{list: &has}
	if a := f.adoption; a != nil && a.result.List.LogID == h.list.logID {
		a.off = joined(a.off, slices.Collect(maps.Keys(has.takenOff)))
	}
	f.hearsRemovals(&n, h.list, followSent{saves: h.saves}, nil)
	if len(n.removals) > 0 {
		f.tell(n)
	}
	return confirmed
}

func (f *follows) wake(now time.Time) (at time.Time) {
	soon := func(t time.Time) {
		if t.After(now) && (at.IsZero() || t.Before(at)) {
			at = t
		}
	}
	if f.state() == listWaitsToEnd {
		soon(f.endsBy)
		return at
	}
	if len(f.news) > 0 && !f.given {
		soon(f.newsAt)
	}
	for _, c := range f.changes {
		if !c.told {
			soon(c.since.Add(f.limits.stalled))
		}
		if f.online {
			soon(c.at)
		}
	}
	if f.online && len(f.savedTopics()) > 0 {
		soon(f.savedPause.until)
	}
	if f.online && f.names.lacksOne() {
		soon(f.names.until)
	}
	if f.online && !f.call.beat && f.goes(now) {
		if at := f.pausedUntil(); at.After(f.call.at) {
			soon(at)
		} else {
			soon(f.call.at)
		}
	}
	return at
}
