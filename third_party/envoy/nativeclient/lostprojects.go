package nativeclient

import (
	"maps"
	"slices"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

const removalKept = 72 * time.Hour

type removal struct {
	Project  string `json:"project,omitempty"`
	Since    int64  `json:"since,omitempty"`
	ClosedAt int64  `json:"closed_at,omitempty"`
	isSaved  bool
}

func (r removal) isOpen() bool { return r.ClosedAt == 0 }

type lostProjects struct {
	gone     map[string]bool
	last     []string
	removals map[string]removal
	early    map[string]removal
	asked    []string
	signed   []string
	signedBy uint64
	isFirst  bool
	freshAt  listNumber
	standing []string
	blocked  map[string]bool
	news     []string

	isUnsaved bool
	isBack    bool
}

func newLostProjects(saved coverageRecord) lostProjects {
	l := lostProjects{
		gone: map[string]bool{}, last: saved.Projects, removals: map[string]removal{}, early: map[string]removal{}, blocked: map[string]bool{},
	}
	for _, project := range saved.Gone {
		if _, isOpen := saved.Open[project]; isOpen {
			l.gone[project], l.blocked[project] = true, true
		}
	}
	for id, r := range saved.Removals {
		r.isSaved = true
		l.removals[id] = r
		if r.isOpen() {
			l.signed = append(l.signed, id)
		}
	}
	return l
}

type heldProjects struct {
	areNamed bool
	names    []string
}

func (h heldProjects) has(project string) bool {
	return !h.areNamed || slices.Contains(h.names, project)
}

func (c *coverage) isUnsettled(project string) bool { return c.hasNewer(project, nil) }

func (c *coverage) hasNewer(project string, than []string) bool {
	for id, r := range c.removals {
		if r.isOpen() && r.Project == project && !slices.Contains(than, id) {
			return true
		}
	}
	for _, r := range c.early {
		if r.Project == project {
			return true
		}
	}
	return false
}

func (c *coverage) stands(held heldProjects, areNew bool, now time.Time) {
	before := slices.Concat(c.last, c.standing)
	c.standing = held.names
	if areNew {
		clear(c.early)
	}
	for project := range c.blocked {
		if held.has(project) && !c.isUnsettled(project) {
			delete(c.blocked, project)
		}
	}
	for _, project := range before {
		if !held.has(project) {
			c.loses(project, c.openSince(project, now))
		}
	}
}

func (c *coverage) openSince(project string, now time.Time) time.Time {
	for _, r := range c.removals {
		if since := time.UnixMilli(r.Since).UTC(); r.isOpen() && r.Project == project && since.Before(now) {
			now = since
		}
	}
	return now
}

func (c *coverage) blocks(project string) {
	if !c.blocked[project] {
		c.blocked[project] = true
		c.news = append(c.news, project)
	}
}

func (c *coverage) loses(project string, since time.Time) {
	c.blocks(project)
	if last := len(c.answers) - 1; last >= 0 {
		c.answers[last].losses = append(c.answers[last].losses, coverageWord{project: project, since: since})
		return
	}
	c.isLost(project, since)
}

func (c *coverage) isLost(project string, since time.Time) {
	if was, isOpen := c.open[project]; !isOpen || since.Before(was) {
		c.open[project], c.isUnsaved = since, true
	}
	if !c.gone[project] {
		c.gone[project], c.isUnsaved = true, true
		c.tells(coverageWord{project: project, since: c.open[project]})
	}
}

func (c *coverage) comesBack(project string, since, now time.Time) {
	if was, isOpen := c.open[project]; isOpen && was.Before(since) {
		since = was
	}
	c.tells(coverageWord{project, since, now})
	delete(c.open, project)
	delete(c.gone, project)
	isLostAgain := slices.ContainsFunc(c.answers, func(a coverageAnswer) bool {
		return slices.ContainsFunc(a.losses, func(l coverageWord) bool { return l.project == project })
	})
	if c.blocked[project] && !isLostAgain {
		delete(c.blocked, project)
		c.isBack = true
	}
}

func (c *coverage) hearsRemoval(copy native.SessionMailCopy, isAbove, isInTurn bool) {
	id := copy.MessageID
	if _, isKnown := c.removals[id]; isKnown {
		return
	}
	r := removal{Project: copy.OriginProject, Since: int64(copy.FirstAt)}
	_, isEarly := c.early[id]
	switch {
	case isInTurn:
		c.takes(id, r, isAbove || isEarly)
	case isAbove && !isEarly:
		c.early[id] = r
		c.blocks(r.Project)
	}
}

func (c *coverage) takes(id string, r removal, isAbove bool) {
	delete(c.early, id)
	c.removals[id], c.isUnsaved = r, true
	if isAbove {
		c.loses(r.Project, time.UnixMilli(r.Since).UTC())
	}
}

func (c *coverage) takesEarly() {
	for _, id := range slices.Sorted(maps.Keys(c.early)) {
		c.takes(id, c.early[id], true)
	}
}

func (c *coverage) isRecorded(id string) bool { return c.removals[id].isSaved }

func (c *coverage) wantsRights() bool {
	return len(c.asked) == 0 && len(c.unsigned()) > 0
}

func (c *coverage) unsigned() (ids []string) {
	for id, r := range c.removals {
		if r.isOpen() && r.isSaved && !slices.Contains(c.signed, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (c *coverage) asksForRights() { c.asked = c.unsigned() }

func (c *coverage) hasRights(calls uint64) {
	if len(c.asked) > 0 {
		c.signed, c.asked, c.signedBy, c.isFirst = append(c.signed, c.asked...), nil, calls, true
	}
}

func (c *coverage) settles(ids []string, held heldProjects, at time.Time) {
	since := map[string]time.Time{}
	for _, id := range ids {
		r := c.removals[id]
		if !r.isOpen() || c.hasNewer(r.Project, ids) {
			continue
		}
		if was, has := since[r.Project]; !has || time.UnixMilli(r.Since).Before(was) {
			since[r.Project] = time.UnixMilli(r.Since).UTC()
		}
	}
	for _, id := range ids {
		if r := c.removals[id]; r.isOpen() && !since[r.Project].IsZero() {
			c.removals[id] = removal{ClosedAt: at.UnixMilli(), isSaved: r.isSaved}
			c.signed = slices.DeleteFunc(c.signed, func(s string) bool { return s == id })
		}
	}
	for _, project := range slices.Sorted(maps.Keys(since)) {
		if held.has(project) {
			c.comesBack(project, since[project], at)
		} else {
			c.blocks(project)
			c.isLost(project, since[project])
		}
	}
}

func (c *coverage) forgetsRemovals(now time.Time) {
	maps.DeleteFunc(c.removals, func(_ string, r removal) bool {
		return !r.isOpen() && !time.UnixMilli(r.ClosedAt).Add(removalKept).After(now)
	})
}

func (c *coverage) unrecorded() (ids []string) {
	for id, r := range c.removals {
		if !r.isSaved {
			ids = append(ids, id)
		}
	}
	return ids
}

func (c *coverage) recorded(ids []string) {
	for _, id := range ids {
		if r, has := c.removals[id]; has {
			r.isSaved = true
			c.removals[id] = r
		}
	}
}
