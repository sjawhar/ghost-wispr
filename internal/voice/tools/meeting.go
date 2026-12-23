package tools

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type Meetings interface {
	MeetingForSession(ctx context.Context, sessionID string) (storage.Meeting, error)
	Meeting(ctx context.Context, id string) (storage.Meeting, error)
	MeetingTranscript(ctx context.Context, id string) (storage.MeetingText, error)
	MeetingOrigin(ctx context.Context, id string) (time.Time, error)
	MeetingsNamingIssues(ctx context.Context, keys []string, before time.Time) ([]storage.Meeting, error)
	MeetingItems(ctx context.Context, meetingID string) ([]storage.Item, error)
	RecordItem(ctx context.Context, meetingID string, it storage.Item) (int64, error)
	RecordItemAtItsTime(ctx context.Context, meetingID string, it *storage.Item) (int64, error)
	SettleItem(ctx context.Context, itemID int64, owner, due string, at time.Time) error
	MarkFiled(ctx context.Context, itemID int64, key string) error
	UnmarkFiled(ctx context.Context, itemID int64, key string) error
	CloseMeeting(ctx context.Context, meetingID string, at time.Time, reason string) error
	AddNoteTarget(ctx context.Context, meetingID, key, requester string, at time.Time, zone *time.Location) error
	NoteTargets(ctx context.Context, meetingID string) ([]storage.NoteTarget, error)
	RemoveNoteTarget(ctx context.Context, meetingID, key, requester string, at time.Time) error
	SourceSessionIDs(mergedID string) ([]string, error)
}

const (
	// openItemsShown is how many earlier items the opening reads at most:
	// a minute of speech (R7).
	openItemsShown = 20
	// openItemsReadWait bounds the reads of the filed items' issues, so the
	// opening keeps to its minute (R7) when Dispatch is slow.
	openItemsReadWait = 20 * time.Second
	openItemsReads    = 4
	// maxMeetingTranscript is the most of a meeting's transcript one
	// meeting_transcript page gives, about an hour of speech; a longer
	// meeting is read a page at a time.
	maxMeetingTranscript = 60000
)

// dueLayout is how an item's date is written: a day, so the opening can
// tell an item past its date.
const dueLayout = "2006-01-02"

func registerMeetingHandlers(set *Set, cfg *Config) {
	if cfg.Meetings == nil {
		return
	}
	definitions := []struct {
		name, description, parameters string
		run                           func(context.Context, *Call, *storage.Meeting) Result
	}{
		{"open_items", "Read the items still open from earlier meetings on this meeting's issues: action items and open questions not done, and decisions still open, those past their date first. Give issue only when the room names an issue this meeting does not.",
			`{"type":"object","properties":{"issue":{"type":"string"}},"additionalProperties":false}`, set.openItems},
		{"meeting_transcript", "Read this meeting's transcript so far, every recording of it, each line at its time into the meeting (H:MM:SS), and the items recorded so far with their item ids. A long meeting comes a page at a time from its start: while the result gives next, call again with from set to it.",
			`{"type":"object","properties":{"from":{"type":"integer","minimum":0}},"additionalProperties":false}`, set.meetingTranscript},
		{"record_items", "Record one decision, action item or open question of this meeting: call it once for each item. kind is decision, action or question. A decision has one status: " + strings.Join(storage.DecisionStatuses, ", ") + ". An action item may have an owner and a date (YYYY-MM-DD); an open question may have who finds out as its owner. time is when it was said, H:MM:SS into the meeting as the transcript gives it; a new decision needs it. Give item to change a recorded one.",
			`{"type":"object","properties":{"item":{"type":"integer"},"kind":{"type":"string"},"text":{"type":"string"},"status":{"type":"string"},"owner":{"type":"string"},"due":{"type":"string"},"time":{"type":"string"}},"required":["kind","text"],"additionalProperties":false}`, set.recordItem},
		{"settle_item", "Record that an action item's owner said yes, with its date (YYYY-MM-DD), or who finds out an open question, with its date when one was said.",
			`{"type":"object","properties":{"item":{"type":"integer"},"owner":{"type":"string"},"due":{"type":"string"}},"required":["item","owner"],"additionalProperties":false}`, set.settleItem},
		{"end_meeting", "End this meeting, at the end of a wrap-up the room asked for.",
			`{"type":"object","additionalProperties":false}`, set.endMeeting},
	}
	for _, d := range definitions {
		run := d.run
		set.handlers[d.name] = handler{
			function: Function{Name: d.name, Description: d.description, Parameters: json.RawMessage(d.parameters)},
			run: func(ctx context.Context, c *Call) Result {
				m, refusal, ok := set.callMeeting(ctx, c)
				if !ok {
					return refusal
				}
				return run(ctx, c, &m)
			},
		}
	}
}

const noMeeting = "This recording is in no meeting, so Wispr has no meeting to read or record."

func (s *Set) callMeeting(ctx context.Context, c *Call) (storage.Meeting, Result, bool) {
	if c.SessionID == "" {
		return storage.Meeting{}, refusedResult(noMeeting), false
	}
	m, err := s.actConfig.Meetings.MeetingForSession(ctx, c.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.Meeting{}, refusedResult(noMeeting), false
	}
	if err != nil {
		return storage.Meeting{}, resultFromError("the meeting read", err), false
	}
	return m, Result{}, true
}

// today is the day as the room says dates, for the voice to turn "Friday"
// into a date.
func (s *Set) today() (string, time.Time) {
	now := s.clock()
	return now.Format(dueLayout) + " (" + now.Weekday().String() + ")", now
}

type openItem struct {
	Kind        string `json:"kind"`
	Text        string `json:"text"`
	Status      string `json:"status,omitempty"`
	Owner       string `json:"owner,omitempty"`
	Due         string `json:"due,omitempty"`
	PastDue     bool   `json:"past_due"`
	MeetingDate string `json:"meeting_date"`
	FiledKey    string `json:"filed_key,omitempty"`
	FiledStatus string `json:"filed_status,omitempty"`
	started     time.Time
}

// openItems is the opening's read (R7, "Wispr, start the meeting"): the
// items of earlier meetings on this meeting's issues that are still open.
// An item said again in a later meeting is read once, from the latest, which
// says whether it is open: an action item or open question is open unless
// the issue filed for it is done; a decision is open while its status is
// open.
func (s *Set) openItems(ctx context.Context, c *Call, m *storage.Meeting) Result {
	var args struct {
		Issue string `json:"issue"`
	}
	if err := decodeArgs(c, &args); err != nil {
		return refusedResult("open_items arguments must be an object")
	}
	keys := make([]string, 0, len(m.Issues)+1)
	for _, issue := range m.Issues {
		keys = append(keys, issue.Key)
	}
	if issue := strings.TrimSpace(args.Issue); issue != "" {
		key, err := dispatch.NormalizeIssueKey(issue)
		if err != nil {
			return refusedResult(issue + " is no issue key.")
		}
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return refusedResult("This meeting names no issue, so Wispr cannot find its earlier meetings. Ask the room which issue the meeting is about.")
	}
	earlier, err := s.actConfig.Meetings.MeetingsNamingIssues(ctx, keys, m.StartAt)
	if err != nil {
		return resultFromError("the meetings read", err)
	}
	day, now := s.today()
	todayDate := now.Format(dueLayout)
	seen := map[string]bool{}
	var items []openItem
	for i := len(earlier) - 1; i >= 0; i-- {
		rows, err := s.actConfig.Meetings.MeetingItems(ctx, earlier[i].ID)
		if err != nil {
			return resultFromError("the meeting items read", err)
		}
		// The voice record holds each filing of the meeting's items, which
		// the meeting record may not have kept (markFiled, unfile).
		var filings map[int64]string
		for j := range rows {
			if rows[j].Kind != storage.ItemDecision {
				if filings, err = s.recordedFilings(earlier[i].SessionIDs); err != nil {
					return resultFromError("the voice record read", err)
				}
				break
			}
		}
		for j := range rows {
			row := &rows[j]
			key := row.Kind + "\x00" + storage.ItemTextKey(row.Text)
			if seen[key] {
				continue
			}
			seen[key] = true
			if row.Kind == storage.ItemDecision && row.Status != storage.DecisionOpen {
				continue
			}
			filedKey := row.FiledKey
			if key, found := filings[row.ID]; found {
				filedKey = key
			}
			items = append(items, openItem{
				Kind: row.Kind, Text: row.Text, Status: row.Status, Owner: row.Owner, Due: row.Due,
				PastDue:     row.Due != "" && validDue(row.Due) && row.Due < todayDate,
				MeetingDate: earlier[i].StartAt.UTC().Format(dueLayout), FiledKey: filedKey, started: earlier[i].StartAt,
			})
		}
	}
	items = s.withoutDone(ctx, items)
	slices.SortStableFunc(items, func(a, b openItem) int {
		if a.PastDue != b.PastDue {
			if a.PastDue {
				return -1
			}
			return 1
		}
		aDated, bDated := validDue(a.Due), validDue(b.Due)
		if aDated != bDated {
			if aDated {
				return -1
			}
			return 1
		}
		return cmp.Or(strings.Compare(a.Due, b.Due), a.started.Compare(b.started))
	})
	more := max(len(items)-openItemsShown, 0)
	items = items[:min(len(items), openItemsShown)]
	return jsonResult(struct {
		Meeting string     `json:"meeting"`
		Today   string     `json:"today"`
		Issues  []string   `json:"issues"`
		Items   []openItem `json:"items"`
		More    int        `json:"more"`
	}{m.ID, day, keys, items, more})
}

// withoutDone drops each item whose filed issue Dispatch reads as done. An
// issue Dispatch does not read in openItemsReadWait keeps its item, marked
// unread, since the room can tell whether it is done.
func (s *Set) withoutDone(ctx context.Context, items []openItem) []openItem {
	ctx, cancel := context.WithTimeout(ctx, openItemsReadWait)
	defer cancel()
	slots := make(chan struct{}, openItemsReads)
	var wg sync.WaitGroup
	for i := range items {
		if items[i].FiledKey == "" {
			continue
		}
		if s.actConfig.Records == nil {
			items[i].FiledStatus = "unread"
			continue
		}
		wg.Go(func() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				items[i].FiledStatus = "unread"
				return
			}
			issue, err := s.actConfig.Records.Issue(ctx, items[i].FiledKey)
			if err != nil || issue == nil {
				items[i].FiledStatus = "unread"
				return
			}
			items[i].FiledStatus = issue.Status
		})
	}
	wg.Wait()
	return slices.DeleteFunc(items, func(it openItem) bool { return it.FiledStatus == "done" })
}

func validDue(due string) bool {
	_, err := time.Parse(dueLayout, due)
	return err == nil
}

type meetingItem struct {
	Item     int64  `json:"item"`
	Kind     string `json:"kind"`
	Text     string `json:"text"`
	Status   string `json:"status,omitempty"`
	Owner    string `json:"owner,omitempty"`
	Due      string `json:"due,omitempty"`
	Time     string `json:"time,omitempty"`
	Settled  bool   `json:"settled"`
	FiledKey string `json:"filed_key,omitempty"`
}

// meetingTranscript reads a page of the meeting's transcript so far, from
// its line args.from, and its items, for "what have we decided?" and the
// wrap-up (R7). A page holds at most maxMeetingTranscript bytes, and at
// least one line; next is the first line of the page after it.
func (s *Set) meetingTranscript(ctx context.Context, c *Call, m *storage.Meeting) Result {
	var args struct {
		From int `json:"from"`
	}
	if err := decodeArgs(c, &args); err != nil {
		return refusedResult("meeting_transcript arguments must be an object")
	}
	text, err := s.actConfig.Meetings.MeetingTranscript(ctx, m.ID)
	if err != nil {
		return resultFromError("the meeting transcript read", err)
	}
	lines := text.Lines
	if args.From < 0 || args.From > len(lines) {
		return refusedResult(fmt.Sprintf("from must be a line of the transcript, 0 to %d.", len(lines)))
	}
	end, size := args.From, -1
	for end < len(lines) && (end == args.From || size+1+len(lines[end]) <= maxMeetingTranscript) {
		size += 1 + len(lines[end])
		end++
	}
	next := 0
	if end < len(lines) {
		next = end
	}
	items := make([]meetingItem, len(text.Items))
	for i := range text.Items {
		items[i] = itemView(&text.Items[i], text.Origin)
	}
	day, _ := s.today()
	return jsonResult(struct {
		Meeting  string        `json:"meeting"`
		Today    string        `json:"today"`
		From     int           `json:"from"`
		Text     string        `json:"text"`
		Next     int           `json:"next,omitempty"`
		Speakers []string      `json:"speakers,omitempty"`
		Items    []meetingItem `json:"items"`
	}{m.ID, day, args.From, strings.Join(lines[args.From:end], "\n"), next, text.Speakers, items})
}

func itemView(it *storage.Item, origin time.Time) meetingItem {
	view := meetingItem{Item: it.ID, Kind: it.Kind, Text: it.Text, Status: it.Status, Owner: it.Owner, Due: it.Due, Settled: it.SettledAt != nil, FiledKey: it.FiledKey}
	if it.SaidAt != nil {
		view.Time = storage.FormatNotesTime(it.SaidAt.Sub(origin))
	}
	return view
}

// recordItem keeps a decision, action item or open question the voice gives
// (R7), at its time in the meeting. A new decision needs its time; a
// recorded one, named by its item or its text, keeps the time it has
// (storage.RecordItemAtItsTime).
func (s *Set) recordItem(ctx context.Context, c *Call, m *storage.Meeting) Result {
	var a struct {
		Item   int64  `json:"item"`
		Kind   string `json:"kind"`
		Text   string `json:"text"`
		Status string `json:"status"`
		Owner  string `json:"owner"`
		Due    string `json:"due"`
		Time   string `json:"time"`
	}
	if err := decodeArgs(c, &a); err != nil {
		return refusedResult("record_items records one item: give its kind and text.")
	}
	it := storage.Item{ID: a.Item, Kind: a.Kind, Text: strings.TrimSpace(a.Text), Status: a.Status, Owner: strings.TrimSpace(a.Owner), Due: strings.TrimSpace(a.Due)}
	var problem string
	switch {
	case it.Text == "":
		problem = "the item has no text"
	case it.Kind != storage.ItemDecision && it.Kind != storage.ItemAction && it.Kind != storage.ItemQuestion:
		problem = fmt.Sprintf("%q is a %q, not a decision, action or question", it.Text, it.Kind)
	case it.Kind == storage.ItemDecision && !slices.Contains(storage.DecisionStatuses, it.Status):
		problem = fmt.Sprintf("the decision %q needs one of the statuses %s", it.Text, strings.Join(storage.DecisionStatuses, ", "))
	case it.Kind != storage.ItemDecision && it.Status != "":
		problem = fmt.Sprintf("only a decision has a status, not %q", it.Text)
	case it.Due != "" && !validDue(it.Due):
		problem = fmt.Sprintf("the date of %q must be a day, YYYY-MM-DD", it.Text)
	}
	if problem == "" && it.ID != 0 {
		recorded, refusal, ok := s.meetingItemOf(ctx, m, it.ID)
		if !ok {
			return refusal
		}
		if recorded.Kind != it.Kind {
			problem = fmt.Sprintf("item %d is a %s, not a %s", it.ID, recorded.Kind, it.Kind)
		}
	}
	if at := strings.TrimSpace(a.Time); problem == "" && at != "" {
		offset, ok := storage.ParseNotesTime(at)
		if !ok {
			return refusedResult(fmt.Sprintf("Nothing was recorded: the time of %q must be H:MM:SS into the meeting.", it.Text))
		}
		origin, err := s.actConfig.Meetings.MeetingOrigin(ctx, m.ID)
		if err != nil {
			return resultFromError("the meeting read", err)
		}
		said := origin.Add(offset)
		it.SaidAt = &said
	}
	if problem != "" {
		return refusedResult("Nothing was recorded: " + problem + ".")
	}
	id, err := s.actConfig.Meetings.RecordItemAtItsTime(ctx, m.ID, &it)
	var untimed *storage.UntimedDecisionError
	if errors.As(err, &untimed) {
		return refusedResult(fmt.Sprintf("Nothing was recorded: the new decision %q needs its time into the meeting, H:MM:SS.", untimed.Text))
	}
	if err != nil {
		return errorResult(err)
	}
	return jsonResult(meetingItem{Item: id, Kind: it.Kind, Text: it.Text})
}

func (s *Set) meetingItemOf(ctx context.Context, m *storage.Meeting, id int64) (storage.Item, Result, bool) {
	rows, err := s.actConfig.Meetings.MeetingItems(ctx, m.ID)
	if err != nil {
		return storage.Item{}, resultFromError("the meeting items read", err), false
	}
	for i := range rows {
		if rows[i].ID == id {
			return rows[i], Result{}, true
		}
	}
	return storage.Item{}, refusedResult(fmt.Sprintf("This meeting has no item %d. Read the items with meeting_transcript.", id)), false
}

// settleItem records an owner's yes (R7): an action item is settled once its
// owner said yes and it has a date; an open question takes who finds out,
// and is settled when a date was said too.
func (s *Set) settleItem(ctx context.Context, c *Call, m *storage.Meeting) Result {
	var args struct {
		Item  int64  `json:"item"`
		Owner string `json:"owner"`
		Due   string `json:"due"`
	}
	if err := decodeArgs(c, &args); err != nil || args.Item == 0 {
		return refusedResult("settle_item needs an item id and its owner.")
	}
	owner, due := strings.TrimSpace(args.Owner), strings.TrimSpace(args.Due)
	if owner == "" {
		return refusedResult("An item is settled only with its owner. Ask the room who takes it.")
	}
	if due != "" && !validDue(due) {
		day, _ := s.today()
		return refusedResult("Give the date as a day, YYYY-MM-DD; today is " + day + ".")
	}
	it, refusal, ok := s.meetingItemOf(ctx, m, args.Item)
	if !ok {
		return refusal
	}
	switch {
	case it.Kind == storage.ItemDecision:
		return refusedResult("A decision is not settled; record a corrected status with record_items.")
	case it.Kind == storage.ItemAction && due == "":
		return refusedResult("An action item is settled only with a date. Ask its owner \"By when?\".")
	case due == "":
		if _, err := s.actConfig.Meetings.RecordItem(ctx, m.ID, storage.Item{ID: it.ID, Kind: it.Kind, Text: it.Text, Owner: owner}); err != nil {
			return errorResult(err)
		}
	default:
		if err := s.actConfig.Meetings.SettleItem(ctx, it.ID, owner, due, s.clock()); err != nil {
			return errorResult(err)
		}
	}
	return jsonResult(struct {
		Item    int64  `json:"item"`
		Owner   string `json:"owner"`
		Due     string `json:"due,omitempty"`
		Settled bool   `json:"settled"`
	}{it.ID, owner, due, due != ""})
}

// endMeeting ends the meeting at the wrap-up's end (R8). A meeting that has
// ended already stays as it ended.
func (s *Set) endMeeting(ctx context.Context, c *Call, m *storage.Meeting) Result {
	if err := decodeArgs(c, &struct{}{}); err != nil {
		return refusedResult("end_meeting arguments must be an object")
	}
	err := s.actConfig.Meetings.CloseMeeting(ctx, m.ID, s.clock(), storage.MeetingEndWrapup)
	if err != nil && !errors.Is(err, storage.ErrMeetingClosed) {
		return errorResult(err)
	}
	return jsonResult(struct {
		Meeting string `json:"meeting"`
		Ended   bool   `json:"ended"`
	}{m.ID, true})
}
