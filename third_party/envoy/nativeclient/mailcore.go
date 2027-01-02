package nativeclient

import (
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type mailCore struct {
	list    *follows
	box     *inbox
	lost    *coverage
	context string
	held    heldProjects
	saving  *mailSave

	awaitsRoles bool
	hadPage     bool
	readSince   uint64
	lastHandled *native.SessionHandled
}

type mailDue struct {
	list        followDue
	box         boxDue
	save        *mailSave
	gone        []string
	lastHandled *native.SessionHandled
}

type mailSave struct {
	*followNews
	projectRecord string
	missing       []coverageWord
	removals      []string
}

func newMailCore(list *follows, box *inbox, lost *coverage) *mailCore {
	c := &mailCore{list: list, box: box, lost: lost}
	box.isReplaced = list.names.has
	box.isGone = func(project string) bool { return lost.blocked[project] }
	c.settles()
	return c
}

func (c *mailCore) connect(context string, held heldProjects, isRenewed bool, now time.Time) {
	changed, isAsked := context != c.context, isRenewed && c.list.tokenAsked
	c.context, c.held = context, held
	c.lost.stands(held, changed, now)
	if changed || isAsked {
		c.list.renewed(context, now)
	}
	if isAsked {
		c.lost.hasRights(c.list.calls)
	}
	c.list.connect(changed, now)
	c.box.connect(now)
	c.settles()
}

func (c *mailCore) renewed(context string, now time.Time) {
	c.list.renewed(context, now)
	c.lost.hasRights(c.list.calls)
	c.settles()
}

func (c *mailCore) disconnect() {
	c.list.disconnect()
	c.box.disconnect()
	c.settles()
}

func (c *mailCore) settled() uint64 { return c.list.settled + c.box.settled }

func (c *mailCore) stops() { c.box.ending = true }

func (c *mailCore) ends(until time.Time, pause time.Duration) {
	c.stops()
	c.list.end(until, pause)
	c.settles()
}

func (c *mailCore) takesOver(ids []string) {
	c.box.takesOver(slices.DeleteFunc(slices.Clone(ids), isGivenKey))
	c.box.regiven.knows(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !isGivenKey(id) }))
	c.list.awaitsIDs = false
}

func (c *mailCore) onlySignsIn() bool {
	return c.list.handsOver && !c.awaitsRoles && c.list.mail().awaitsList && !c.owes()
}

func (c *mailCore) isBusy() bool { return c.list.mail().awaitsList || c.owes() }

func (c *mailCore) owes() bool {
	m := c.list.mail()
	switch {
	case c.box.count(open) > 0 && !c.list.handsOver:
		return true
	case m.hasEnded, m.cannotRead && !c.box.isAnyRead():
		return false
	}
	return c.box.owes() || !m.cannotRead && c.box.awaitsPage()
}

func (c *mailCore) beatGoes(now time.Time) {
	c.list.freed(now)
	c.box.freed(now)
}

func (c *mailCore) settles() {
	m := c.list.mail()
	c.box.slept, c.box.answerGaps, c.box.listDue, c.box.waitsUntil = m.slept, m.answerGaps, m.listDue, m.ownWaitsUntil
	c.box.ending, c.box.isSignedIn = c.box.ending || m.isEnding, m.isSigned
	if m.signedIn {
		c.box.opens(m.sign, m.first)
	} else {
		c.box.shuts()
	}
	c.list.recordIsRead(c.box.isReadToTheEnd())
	c.list.unsettled = len(c.lost.signed) > 0
	c.hearsRemovals()
}

func (c *mailCore) hearsRemovals() {
	first := c.list.first
	if at := c.lost.freshAt; at.logID == first.logID && at.seq > first.seq {
		first = at
	}
	for _, r := range c.box.removals {
		isAbove := first.logID != "" && r.copy.LogID == first.logID && r.copy.LogSeq > first.seq
		if c.lost.hearsRemoval(r.copy, isAbove, r.isInTurn); c.lost.isRecorded(r.copy.MessageID) {
			c.box.removalIsSaved(r.copy.MessageID)
		}
	}
	c.box.removals = nil
	if c.box.reads && c.box.reading == readingStands && !c.box.rests() {
		c.lost.takesEarly()
	}
}

func (c *mailCore) listed(number uint64, a *native.SessionCallAnswer[native.SessionListResult], now time.Time) {
	before := c.list.answers
	isOurs := slices.ContainsFunc(c.list.tries, func(s followSent) bool { return s.number == number })
	c.list.answered(number, a, now)
	if isOurs && a != nil && a.Refusal != nil && a.Refusal.GapsFull {
		c.box.needsRoom()
	}
	if c.list.answers != before && a.Result != nil {
		switch r := a.Result; r.Status {
		case native.SessionListStatusStored:
			c.lost.isStored(c.list.answers, number, r.List.SessionListBase, c.held, now)
			if anyIsTaken(r.Replaced) {
				c.box.awaitsOthers()
			}
		case native.SessionListStatusChanged:
			c.lost.isChanged(c.list.answers, r.List.SessionListBase, r.Lacks, c.held, r.ContextID == c.context, now)
		case native.SessionListStatusNoList:
			c.lost.hasNoList(c.list.answers, r.Lacks)
		}
	}
	c.settles()
}

func (c *mailCore) live(l liveCopy, whole native.SessionMailCopy, now time.Time) {
	switch {
	case l.isGap:
	case l.list.seq == 0 || whole.Kind == "":
		l.list = listNumber{}
	case c.box.reads && l.store == c.box.store && l.Seq > c.box.number.Seq:
		c.list.otherLog(l.list.logID)
		c.settles()
	}
	c.box.live(l, whole, now)
	c.hearsRemovals()
}

func (c *mailCore) paged(number uint64, a *native.SessionCallAnswer[native.SessionMailPage], now time.Time) error {
	if c.list.mail().hasEnded {
		return nil
	}
	counts, err := c.box.paged(number, a, now)
	switch {
	case !counts:
	case a.Refusal != nil && a.Refusal.Code == native.SessionCallRefusalNoList:
		c.list.mailHasNoList(now)
	case a.Refusal == nil:
		c.list.mailCame()
		if c.readSince == c.list.answers {
			c.list.pageNames(a.Result.LogID)
		}
		if !c.hadPage {
			c.hadPage, c.lastHandled = true, a.Result.HostHandled
		}
	}
	c.settles()
	return err
}

func (c *mailCore) said(key string, given uint64, word boxWord, reason native.SessionRefuseReason, now time.Time) {
	c.box.said(key, given, word, reason, now)
	c.settles()
}

func (c *mailCore) beats(list followBeat, box boxBeat, now time.Time) {
	if box.at.After(c.box.beatAt) && !box.unknown {
		list.listRead = list.listRead && !c.lost.waits()
		box.confirms = c.list.beats(list, now)
		if box.confirms {
			c.lost.isConfirmed(box.at)
		}
	}
	c.box.beats(box, now)
	c.settles()
}

func (c *mailCore) isSaved(save uint64, now time.Time) {
	if c.saving == nil || c.saving.number != save || !c.list.given {
		return
	}
	gap := c.saving.gap
	c.lost.recorded(c.saving.removals)
	for _, id := range c.saving.removals {
		c.box.removalIsSaved(id)
	}
	c.saving = nil
	c.list.isSaved(save, now)
	if gap != nil {
		c.box.answerGapIsSaved(native.SessionGapID{Session: gap.Session, GapID: gap.GapID})
	}
	c.settles()
}

func (c *mailCore) isPutOff(save uint64, now time.Time) { c.list.isPutOff(save, now) }

func (c *mailCore) next(now time.Time) mailDue {
	if c.lost.isUnsaved && !c.list.hasNewsToCome() {
		c.list.tell(followNews{hasLosses: true})
	}
	c.list.wantsToken = c.lost.wantsRights()
	due := mailDue{list: c.list.next(now, c.list.state() == listWaitsToEnd && (c.awaitsRoles || c.isBusy()))}
	if n := due.list.news; n != nil {
		due.list.news = nil
		if c.saving == nil || c.saving.number != n.number {
			if c.saving != nil {
				c.lost.words = slices.Concat(c.saving.missing, c.lost.words)
			}
			record, missing := c.lost.gives(n.answer, now)
			c.saving = &mailSave{followNews: n, projectRecord: record, missing: missing, removals: c.lost.unrecorded()}
		}
		due.save = c.saving
	}
	if due.list.token {
		c.lost.asksForRights()
	}
	c.settles()
	if c.lost.isBack {
		c.lost.isBack = false
		c.box.projectIsBack(now)
	}
	due.gone, c.lost.news = c.lost.news, nil
	if !c.list.mail().hasEnded {
		due.box = c.box.next(now)
	}
	if due.box.mail != nil {
		c.readSince = c.list.answers
	}
	due.lastHandled, c.lastHandled = c.lastHandled, nil
	return due
}

func (c *mailCore) wake(now time.Time) (at time.Time) {
	wakes := []time.Time{c.list.wake(now)}
	if !c.list.mail().hasEnded {
		wakes = append(wakes, c.box.wake(now))
	}
	for _, t := range wakes {
		if t.After(now) && (at.IsZero() || t.Before(at)) {
			at = t
		}
	}
	return at
}
