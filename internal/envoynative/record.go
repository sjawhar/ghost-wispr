package envoynative

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/sjawhar/envoy/nativeclient"
)

// mailRecord is what the host stores of the session's own mail between
// starts, but the time its list was last confirmed, which the store keeps
// beside it (Store.SaveEnvoyNativeMail). follows are the topics the
// session follows, as the Saves have told them: the unit's agent follows
// none itself, and WholeList names these. lost says the stored record could
// not be read, so the host knows nothing of its topics.
type mailRecord struct {
	mail    nativeclient.SessionMail
	follows []string
	lost    bool
}

// replacedKept is how many replaced sessions a record keeps, the newest
// (nativeclient.SessionMail.Replaced). A session not yet in the record is
// added at its end, as the library's own test host adds it, so the oldest
// go first. The unit names no previous session, so the list stays empty
// unless the service names one.
const replacedKept = 1000

// reasonChangedElsewhere is the TopicNotice.Reason of a topic that changed
// only in a list that this session did not make: such a TakenOff strikes no
// waiting follow (nativeclient's "What a host stores").
const reasonChangedElsewhere = "changed_elsewhere"

// with is r with news applied, as the library's documentation has a host
// store a SessionNews in one write; r itself does not change, so a write
// that fails leaves the record as it was.
func (r mailRecord) with(news nativeclient.SessionNews) mailRecord {
	next := r.clone()
	ended := func(c nativeclient.TopicChange) bool {
		return slices.Contains(news.Answered, c.ID) || !c.Ends && c.WasFollowed && slices.ContainsFunc(news.TakenOff, func(n nativeclient.TopicNotice) bool {
			return n.Topic == c.Topic && n.Reason != reasonChangedElsewhere
		})
	}
	next.mail.Changes = slices.DeleteFunc(slices.Concat(news.Changes, next.mail.Changes), ended)
	if news.List != nil {
		next.mail.List = cloneList(news.List)
	}
	if news.ListWasAsked {
		next.mail.ListWasAsked = true
	}
	if news.ListAskIsOver {
		next.mail.ListWasAsked = false
	}
	if news.PathChangeSaved != "" {
		next.mail.PathChangeSaved = news.PathChangeSaved
	}
	if news.ProjectRecord != "" {
		next.mail.ProjectRecord, next.mail.ProjectRecordLost = news.ProjectRecord, false
	}
	for _, said := range news.Replaced {
		at := slices.IndexFunc(next.mail.Replaced, func(s nativeclient.ReplacedSession) bool { return s.Session == said.Session })
		if at < 0 {
			next.mail.Replaced = append(next.mail.Replaced, said)
			continue
		}
		next.mail.Replaced[at] = said
	}
	next.mail.Replaced = next.mail.Replaced[max(0, len(next.mail.Replaced)-replacedKept):]
	if news.LeftOut != nil {
		next.mail.LeftOut = *news.LeftOut
	}
	for _, n := range news.TakenOff {
		next.follows = slices.DeleteFunc(next.follows, func(t string) bool { return t == n.Topic })
	}
	for _, n := range news.TakenOn {
		if !slices.Contains(next.follows, n.Topic) {
			next.follows = append(next.follows, n.Topic)
		}
		for i := range next.mail.Changes {
			c := &next.mail.Changes[i]
			c.WasFollowed = c.WasFollowed && (c.Topic != n.Topic || c.Ends)
		}
	}
	if news.FollowsGone {
		next.follows = nil
		if next.mail.List != nil {
			next.mail.List = &nativeclient.SavedList{At: next.mail.List.At}
		}
	}
	next.mail.IsNew = false
	return next
}

// wholeList is r with a change for each topic it follows that has no follow
// waiting, made as WholeList has a host make them, and the changes WholeList
// answers: one for each topic followed, in the order of follows.
func (r mailRecord) wholeList() (mailRecord, []nativeclient.TopicChange) {
	next := r.clone()
	var all []nativeclient.TopicChange
	for _, topic := range next.follows {
		at := slices.IndexFunc(next.mail.Changes, func(c nativeclient.TopicChange) bool { return c.Topic == topic && !c.Ends })
		if at < 0 {
			next.mail.Changes = append(next.mail.Changes, nativeclient.TopicChange{ID: uuid.NewString(), Topic: topic, WasFollowed: true})
			at = len(next.mail.Changes) - 1
		}
		all = append(all, next.mail.Changes[at])
	}
	return next, all
}

func (r mailRecord) clone() mailRecord {
	next := r
	next.mail.Changes = slices.Clone(r.mail.Changes)
	next.mail.List = cloneList(r.mail.List)
	next.mail.Replaced = slices.Clone(r.mail.Replaced)
	next.follows = slices.Clone(r.follows)
	return next
}

func cloneList(l *nativeclient.SavedList) *nativeclient.SavedList {
	if l == nil {
		return nil
	}
	next := *l
	next.Topics = slices.Clone(l.Topics)
	next.Untold = slices.Clone(l.Untold)
	next.TakenOff = maps.Clone(l.TakenOff)
	if l.LeavesOut != nil {
		next.LeavesOut = make(map[string][]string, len(l.LeavesOut))
		for topic, kinds := range l.LeavesOut {
			next.LeavesOut[topic] = slices.Clone(kinds)
		}
	}
	return &next
}

// recordFormat is the version of storedMail that encode writes. decode reads
// no other: a record of another version counts as lost.
const recordFormat = 1

// storedMail is a mailRecord as the store keeps it, in JSON. Its own names,
// and not the library's field names, are the stored form, so a rename in a
// later copy of the library does not lose a field of a record on disk.
type storedMail struct {
	Format            int              `json:"format"`
	Changes           []storedChange   `json:"changes,omitempty"`
	List              *storedList      `json:"list,omitempty"`
	PathChangeSaved   string           `json:"path_change_saved,omitempty"`
	ListWasAsked      bool             `json:"list_was_asked,omitempty"`
	ProjectRecord     string           `json:"project_record,omitempty"`
	ProjectRecordLost bool             `json:"project_record_lost,omitempty"`
	Replaced          []storedReplaced `json:"replaced,omitempty"`
	LeftOutCount      uint64           `json:"left_out_count,omitempty"`
	LeftOutSince      uint64           `json:"left_out_since,omitempty"`
	Follows           []string         `json:"follows,omitempty"`
}

type storedChange struct {
	ID          string `json:"id"`
	Topic       string `json:"topic"`
	Ends        bool   `json:"ends,omitempty"`
	WasFollowed bool   `json:"was_followed,omitempty"`
}

type storedList struct {
	LogID     string              `json:"log_id"`
	ListSeq   uint64              `json:"list_seq"`
	Write     string              `json:"write,omitempty"`
	CameBy    uint64              `json:"came_by,omitempty"`
	Topics    []string            `json:"topics,omitempty"`
	LeavesOut map[string][]string `json:"leaves_out,omitempty"`
	TakenOff  map[string]string   `json:"taken_off,omitempty"`
	Untold    []string            `json:"untold,omitempty"`
}

type storedReplaced struct {
	Session string `json:"session"`
	Answer  string `json:"answer,omitempty"`
	By      string `json:"by,omitempty"`
}

// encode is r's stored text.
func (r mailRecord) encode() (string, error) {
	s := storedMail{
		Format: recordFormat, PathChangeSaved: r.mail.PathChangeSaved, ListWasAsked: r.mail.ListWasAsked,
		ProjectRecord: r.mail.ProjectRecord, ProjectRecordLost: r.mail.ProjectRecordLost,
		LeftOutCount: r.mail.LeftOut.Count, LeftOutSince: r.mail.LeftOut.Since, Follows: r.follows,
	}
	for _, c := range r.mail.Changes {
		s.Changes = append(s.Changes, storedChange{ID: c.ID, Topic: c.Topic, Ends: c.Ends, WasFollowed: c.WasFollowed})
	}
	if l := r.mail.List; l != nil {
		s.List = &storedList{
			LogID: l.At.LogID, ListSeq: l.At.ListSeq, Write: l.At.Write, CameBy: l.At.CameBy,
			Topics: l.Topics, LeavesOut: l.LeavesOut, TakenOff: l.TakenOff, Untold: l.Untold,
		}
	}
	for _, said := range r.mail.Replaced {
		s.Replaced = append(s.Replaced, storedReplaced{Session: said.Session, Answer: string(said.Answer), By: said.By})
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return "", fmt.Errorf("encode the session mail record: %w", err)
	}
	return string(raw), nil
}

// decode reads a record that encode wrote.
func decode(text string) (mailRecord, error) {
	var s storedMail
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		return mailRecord{}, fmt.Errorf("the session mail record is not JSON: %w", err)
	}
	if s.Format != recordFormat {
		return mailRecord{}, fmt.Errorf("the session mail record has the format %d, and this program reads %d", s.Format, recordFormat)
	}
	r := mailRecord{follows: s.Follows}
	r.mail.PathChangeSaved, r.mail.ListWasAsked = s.PathChangeSaved, s.ListWasAsked
	r.mail.ProjectRecord, r.mail.ProjectRecordLost = s.ProjectRecord, s.ProjectRecordLost
	r.mail.LeftOut = nativeclient.LeftOutSessions{Count: s.LeftOutCount, Since: s.LeftOutSince}
	for _, c := range s.Changes {
		r.mail.Changes = append(r.mail.Changes, nativeclient.TopicChange{ID: c.ID, Topic: c.Topic, Ends: c.Ends, WasFollowed: c.WasFollowed})
	}
	if l := s.List; l != nil {
		r.mail.List = &nativeclient.SavedList{
			At:     nativeclient.ListAt{LogID: l.LogID, ListSeq: l.ListSeq, Write: l.Write, CameBy: l.CameBy},
			Topics: l.Topics, LeavesOut: l.LeavesOut, TakenOff: l.TakenOff, Untold: l.Untold,
		}
	}
	for _, said := range s.Replaced {
		r.mail.Replaced = append(r.mail.Replaced, nativeclient.ReplacedSession{Session: said.Session, Answer: nativeclient.ReplacedAnswer(said.Answer), By: said.By})
	}
	return r, nil
}
