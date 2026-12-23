package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// followUpDay is the day the follow-up's tests run on: the meeting's day.
var followUpDay = time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)

type fakeIssue struct {
	key, project, parent, title, body, due, status string
}

type fakeComment struct {
	issue, body string
	edits       int
}

type fakeAsk struct {
	issue, text, askedOf string
	options              []string
	reply                dispatch.AskReply
}

// fakeFollowUpDispatch is Dispatch as the follow-up meets it: its people,
// and the issues, comments and asks the follow-up writes. As Dispatch does,
// it keeps each idempotency key's request and answer: the same request sent
// again under the key gets the first answer, a refusal included, and a
// changed one gets 422 KEY_REUSED and makes nothing.
type fakeFollowUpDispatch struct {
	mu       sync.Mutex
	people   []dispatch.Person
	issues   map[string]*fakeIssue
	comments map[string]*fakeComment
	asks     map[string]*fakeAsk
	keyed    map[string]keyedAnswer
	next     int
	answers  int
	// reused counts the changed requests sent under a key already used.
	reused int
	// refuseCreate is the error the next CreateIssue answers, before the
	// request reaches the keyed writes; refusedKey is the key it came under.
	refuseCreate error
	refusedKey   string
	// refuse is the refusal the next keyed write whose request holds
	// refuseOn ("" for any) answers, kept as its key's answer.
	refuse   error
	refuseOn string
	// down makes every call fail as when Dispatch does not answer;
	// editsDown does so for that many comment edits.
	down      bool
	editsDown int
	// loseNext makes the next write, then loses its answer; loseOn does so
	// for the next write whose request holds its text, or, with unmade, has
	// that write never reach Dispatch. lost then runs, with d.mu held.
	loseNext bool
	loseOn   string
	unmade   bool
	lost     func()
}

type keyedAnswer struct {
	request string
	created dispatch.Created
	err     error
}

func newFakeFollowUpDispatch(people ...dispatch.Person) *fakeFollowUpDispatch {
	return &fakeFollowUpDispatch{people: people, issues: map[string]*fakeIssue{}, comments: map[string]*fakeComment{}, asks: map[string]*fakeAsk{}, keyed: map[string]keyedAnswer{}}
}

func (d *fakeFollowUpDispatch) unreachable() error {
	if d.down {
		return fmt.Errorf("%w: write: connection refused", dispatch.ErrUnreachable)
	}
	return nil
}

// write answers the write whose request is parts, made by create, under
// ctx's idempotency key. d.mu is held.
func (d *fakeFollowUpDispatch) write(ctx context.Context, create func() dispatch.Created, parts ...any) (dispatch.Created, error) {
	if err := d.unreachable(); err != nil {
		return dispatch.Created{}, err
	}
	encoded, err := json.Marshal(parts)
	if err != nil {
		return dispatch.Created{}, err
	}
	request := string(encoded)
	if d.unmade && d.loseOn != "" && strings.Contains(request, d.loseOn) {
		d.loseOn, d.unmade = "", false
		d.afterLoss()
		return dispatch.Created{}, fmt.Errorf("%w: write: no answer", dispatch.ErrUnreachable)
	}
	key := dispatch.IdempotencyKey(ctx)
	answer, seen := d.keyed[key]
	switch {
	case key != "" && seen && answer.request != request:
		d.reused++
		return dispatch.Created{}, &dispatch.Refusal{Status: http.StatusUnprocessableEntity, Code: "KEY_REUSED"}
	case key == "" || !seen:
		answer = keyedAnswer{request: request}
		if d.refuse != nil && strings.Contains(request, d.refuseOn) {
			answer.err, d.refuse, d.refuseOn = d.refuse, nil, ""
		} else {
			answer.created = create()
		}
		if key != "" {
			d.keyed[key] = answer
		}
	}
	if d.loseNext || (d.loseOn != "" && strings.Contains(request, d.loseOn)) {
		d.loseNext, d.loseOn = false, ""
		d.afterLoss()
		return dispatch.Created{}, fmt.Errorf("%w: write: the answer was lost", dispatch.ErrUnreachable)
	}
	return answer.created, answer.err
}

func (d *fakeFollowUpDispatch) afterLoss() {
	if f := d.lost; f != nil {
		d.lost = nil
		f()
	}
}

func (d *fakeFollowUpDispatch) keyReused() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reused
}

func (d *fakeFollowUpDispatch) People(_ context.Context, query string) ([]dispatch.Person, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.unreachable(); err != nil {
		return nil, err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	var found []dispatch.Person
	for _, p := range d.people {
		if strings.Contains(strings.ToLower(p.Name), query) || strings.Contains(strings.ToLower(p.Email), query) {
			found = append(found, p)
		}
	}
	return found, nil
}

func (d *fakeFollowUpDispatch) Issue(_ context.Context, key string) (*dispatch.Issue, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.unreachable(); err != nil {
		return nil, err
	}
	issue, ok := d.issues[key]
	if !ok {
		return nil, &dispatch.APIError{Status: 404, Code: "NOT_FOUND", Route: "issue"}
	}
	return &dispatch.Issue{Key: key, Status: issue.status, Title: issue.title}, nil
}

//nolint:gocritic // FollowUpDispatch takes NewIssue by value.
func (d *fakeFollowUpDispatch) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.unreachable(); err != nil {
		return dispatch.Created{}, err
	}
	if err := d.refuseCreate; err != nil {
		d.refuseCreate, d.refusedKey = nil, dispatch.IdempotencyKey(ctx)
		return dispatch.Created{}, err
	}
	return d.write(ctx, func() dispatch.Created {
		d.next++
		key := fmt.Sprintf("%s-%d", n.Project, 100+d.next)
		d.issues[key] = &fakeIssue{key: key, project: n.Project, parent: n.Parent, title: n.Title, body: n.Body, due: n.DueDate, status: "todo"}
		return dispatch.Created{ID: "issue-" + key, Key: key, Link: "dispatch://" + key}
	}, "issue", n)
}

func (d *fakeFollowUpDispatch) UpdateIssue(_ context.Context, key string, u dispatch.IssueUpdate) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.unreachable(); err != nil {
		return err
	}
	issue, ok := d.issues[key]
	if !ok {
		return &dispatch.Refusal{Status: 404, Code: "NOT_FOUND"}
	}
	if u.Title != "" {
		issue.title = u.Title
	}
	if u.DueDate != "" {
		issue.due = u.DueDate
	}
	return nil
}

func (d *fakeFollowUpDispatch) Comment(ctx context.Context, key, body string) (dispatch.Created, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.write(ctx, func() dispatch.Created {
		d.next++
		id := fmt.Sprintf("comment-%d", d.next)
		d.comments[id] = &fakeComment{issue: key, body: body}
		return dispatch.Created{ID: id, Key: key, Link: "dispatch://" + key + "/comment/" + id}
	}, "comment", key, body)
}

func (d *fakeFollowUpDispatch) EditComment(_ context.Context, id, body string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.unreachable(); err != nil {
		return err
	}
	if d.editsDown > 0 {
		d.editsDown--
		return fmt.Errorf("%w: edit: connection refused", dispatch.ErrUnreachable)
	}
	c, ok := d.comments[id]
	if !ok {
		return &dispatch.Refusal{Status: 404, Code: "NOT_FOUND"}
	}
	c.body, c.edits = body, c.edits+1
	return nil
}

func (d *fakeFollowUpDispatch) OpenAsk(ctx context.Context, key string, ask dispatch.NewAsk) (dispatch.Created, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.write(ctx, func() dispatch.Created {
		d.next++
		id := fmt.Sprintf("ask-%d", d.next)
		var options []string
		for _, o := range ask.Options {
			options = append(options, o.Label)
		}
		d.asks[id] = &fakeAsk{issue: key, text: ask.Text, askedOf: ask.AskedOf, options: options, reply: dispatch.AskReply{State: "open", WaitingOn: ask.AskedOf}}
		return dispatch.Created{ID: id, Key: key, Link: "dispatch://" + key + "/ask/" + id}
	}, "ask", key, ask)
}

func (d *fakeFollowUpDispatch) Ask(_ context.Context, id string) (dispatch.AskReply, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.unreachable(); err != nil {
		return dispatch.AskReply{}, err
	}
	ask, ok := d.asks[id]
	if !ok {
		return dispatch.AskReply{}, &dispatch.APIError{Status: 404, Code: "NOT_FOUND", Route: "ask"}
	}
	return ask.reply, nil
}

// answer records person's answer to the ask asked of them whose text holds
// about, selecting selected, with text: their first, or one replacing the
// one they gave. Each answer is given a minute after the one before.
func (d *fakeFollowUpDispatch) answer(t *testing.T, email, about, text string, selected ...string) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, ask := range d.asks {
		if ask.askedOf == email && strings.Contains(ask.text, about) && ask.reply.State != "resolved" {
			d.answers++
			ask.reply.State = "answered"
			ask.reply.Answer = &dispatch.AskAnswer{User: email, Selected: selected, Text: text, At: followUpDay.Add(time.Duration(d.answers) * time.Minute)}
			return
		}
	}
	t.Fatalf("no ask of %s about %q", email, about)
}

func (d *fakeFollowUpDispatch) asksOf(email string) []*fakeAsk {
	d.mu.Lock()
	defer d.mu.Unlock()
	var asks []*fakeAsk
	for _, ask := range d.asks {
		if ask.askedOf == email {
			asks = append(asks, ask)
		}
	}
	return asks
}

func (d *fakeFollowUpDispatch) issuesTitled(title string) []*fakeIssue {
	d.mu.Lock()
	defer d.mu.Unlock()
	var found []*fakeIssue
	for _, issue := range d.issues {
		if issue.title == title {
			found = append(found, issue)
		}
	}
	return found
}

func (d *fakeFollowUpDispatch) commentsOn(key string) []*fakeComment {
	d.mu.Lock()
	defer d.mu.Unlock()
	var found []*fakeComment
	for _, c := range d.comments {
		if c.issue == key {
			found = append(found, c)
		}
	}
	return found
}

func (d *fakeFollowUpDispatch) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.issues) + len(d.comments) + len(d.asks)
}

// fakeReplies reads an organizer's reply as its assignments say; onRead,
// when set, runs at each read, as a slow model's time would pass.
type fakeReplies struct {
	assignments []summary.Assignment
	read        []*summary.OrganizerReply
	onRead      func()
}

func (f *fakeReplies) ReadOrganizerReply(_ context.Context, r *summary.OrganizerReply) ([]summary.Assignment, error) {
	f.read = append(f.read, r)
	if f.onRead != nil {
		f.onRead()
	}
	return f.assignments, nil
}

var (
	mara  = dispatch.Person{Name: "Mara Quill", Email: "mara@example.test"}
	lee   = dispatch.Person{Name: "Lee Park", Email: "lee@example.test"}
	priya = dispatch.Person{Name: "Priya Nand", Email: "priya@example.test"}
	omar  = dispatch.Person{Name: "Omar Vale", Email: "omar@example.test"}
	rosa  = dispatch.Person{Name: "Rosa Lind", Email: "rosa@example.test"}
)

// followUpFixture is a meeting about SANDBOX-1 that Omar's "Wispr" opened,
// with one action item of each kind the follow-up treats differently, and a
// decision about SANDBOX-1.
type followUpFixture struct {
	store    *storage.SQLiteStore
	meeting  storage.Meeting
	dispatch *fakeFollowUpDispatch
	replies  *fakeReplies
	follow   *FollowUp
	now      time.Time
	logs     *bytes.Buffer
	items    map[string]int64
	// omit and owners shape the next notes version storeNotes stores: the
	// items it leaves out, and the owner it gives an item by its text.
	omit   map[string]bool
	owners map[string]string
}

const (
	textFiledOnRequest = "Write the rollout checklist"
	textAccepted       = "Draft the load-test report"
	textAbsent         = "Review the alerting runbook"
	textTracked        = "Finish the SANDBOX-7 migration notes"
	textOutside        = "Send the signed order form"
	textNobody         = "Book the review room"
	textDueToday       = "Post the release note"
	textDecision       = "Adopt the canary plan for SANDBOX-1"
)

func newFollowUpFixture(t *testing.T) *followUpFixture {
	t.Helper()
	return newFollowUpFixtureAt(t, followUpDay.Add(-2*time.Hour))
}

// newFollowUpFixtureAt is newFollowUpFixture's meeting started at start,
// with the clock two hours later.
func newFollowUpFixtureAt(t *testing.T, start time.Time) *followUpFixture {
	t.Helper()
	ctx := t.Context()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "follow-up.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("rec", start.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("rec", transcribe.Segment{Speaker: 0, Text: "Wispr, let us start.", StartTime: 57, EndTime: 61, Timestamp: start.Add(-2 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment("rec", transcribe.Segment{Speaker: 1, Text: "We plan the release.", StartTime: 70, EndTime: 75, Timestamp: start.Add(10 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET speaker_names = '{"0":{"name":"Omar","confidence":"mentioned"}}' WHERE id = 'rec'`); err != nil {
		t.Fatal(err)
	}
	m, err := store.OpenMeeting(ctx, start, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddMeetingIssue(ctx, m.ID, "SANDBOX-1", storage.MeetingIssueSpoken); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("rec", start.Add(30*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CloseMeeting(ctx, m.ID, start.Add(31*time.Minute), storage.MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	fx := &followUpFixture{store: store, items: map[string]int64{}, logs: &bytes.Buffer{}, now: start.Add(2 * time.Hour)}
	for _, it := range []*storage.Item{
		{Kind: storage.ItemAction, Text: textFiledOnRequest, Owner: "Rosa"},
		{Kind: storage.ItemAction, Text: textAccepted, Owner: "Mara"},
		{Kind: storage.ItemAction, Text: textAbsent, Owner: "Lee"},
		{Kind: storage.ItemAction, Text: textTracked, Owner: "Mara"},
		{Kind: storage.ItemAction, Text: textOutside, Owner: "Dana"},
		{Kind: storage.ItemAction, Text: textNobody},
		{Kind: storage.ItemAction, Text: textDueToday, Owner: "Mara"},
	} {
		id, err := store.RecordItem(ctx, m.ID, *it)
		if err != nil {
			t.Fatal(err)
		}
		fx.items[it.Text] = id
	}
	for _, s := range []struct{ text, owner, due string }{
		{textFiledOnRequest, "Rosa", "2026-12-28"},
		{textAccepted, "Mara", "2026-12-30"},
		{textTracked, "Mara", "2026-12-31"},
		{textDueToday, "Mara", "2026-12-21"},
	} {
		if err := store.SettleItem(ctx, fx.items[s.text], s.owner, s.due, start.Add(25*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MarkFiled(ctx, fx.items[textFiledOnRequest], "SANDBOX-10"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE meeting_items SET contact = 'Priya' WHERE id = ?`, fx.items[textOutside]); err != nil {
		t.Fatal(err)
	}
	fx.meeting = m
	fx.storeNotes(t, map[string]string{})
	fx.dispatch = newFakeFollowUpDispatch(mara, lee, priya, omar, rosa)
	t.Cleanup(func() {
		if n := fx.dispatch.keyReused(); n != 0 {
			t.Errorf("the follow-up sent %d changed requests under an idempotency key already used: Dispatch answers each with 422 KEY_REUSED and makes nothing", n)
		}
	})
	fx.dispatch.issues["SANDBOX-1"] = &fakeIssue{key: "SANDBOX-1", status: "in_progress"}
	fx.dispatch.issues["SANDBOX-7"] = &fakeIssue{key: "SANDBOX-7", status: "in_progress"}
	fx.dispatch.issues["SANDBOX-10"] = &fakeIssue{key: "SANDBOX-10", title: textFiledOnRequest, status: "todo"}
	fx.replies = &fakeReplies{}
	fx.follow = &FollowUp{
		Store:     store,
		Dispatch:  func() FollowUpDispatch { return fx.dispatch },
		Replies:   func() OrganizerReplyReader { return fx.replies },
		HomeIssue: func() string { return "" },
		Zone:      func() *time.Location { return time.UTC },
		PublicURL: "https://recorder.example.test",
		Logger:    slog.New(slog.NewTextHandler(fx.logs, nil)),
		Now:       func() time.Time { return fx.now },
	}
	return fx
}

// storeNotes stores the meeting's next notes version: its action items as
// the rows hold them, with the dates due gives by text, and decisions.
func (fx *followUpFixture) storeNotes(t *testing.T, due map[string]string, decisions ...storage.NotesDecision) int {
	t.Helper()
	ctx := t.Context()
	generation, err := fx.store.StartMeetingNotes(ctx, fx.meeting.ID)
	if err != nil {
		t.Fatal(err)
	}
	items, err := fx.store.MeetingItems(ctx, fx.meeting.ID)
	if err != nil {
		t.Fatal(err)
	}
	notes := &storage.Notes{BottomLine: []string{"a", "b", "c"}}
	if len(decisions) == 0 {
		decisions = []storage.NotesDecision{{Text: textDecision, Status: storage.DecisionAgreedDirection, Time: "0:05:00"}}
	}
	notes.Decisions = decisions
	for i := range items {
		it := &items[i]
		if it.Kind != storage.ItemAction || fx.omit[it.Text] {
			continue
		}
		owner := it.Owner
		if o, ok := fx.owners[it.Text]; ok {
			owner = o
		}
		notes.ActionItems = append(notes.ActionItems, storage.NotesActionItem{ItemID: it.ID, Text: it.Text, Owner: owner, Due: due[it.Text], Time: "0:10:00"})
	}
	version, err := fx.store.StoreMeetingNotes(ctx, fx.meeting.ID, generation, "", notes)
	if err != nil {
		t.Fatal(err)
	}
	if fx.meeting, err = fx.store.Meeting(ctx, fx.meeting.ID); err != nil {
		t.Fatal(err)
	}
	return version
}

func (fx *followUpFixture) pass(t *testing.T) {
	t.Helper()
	fx.follow.Pass(t.Context())
}

func (fx *followUpFixture) item(t *testing.T, text string) storage.FollowUpItem {
	t.Helper()
	items, err := fx.store.FollowUpItems(t.Context(), fx.meeting.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		if items[i].ID == fx.items[text] {
			return items[i]
		}
	}
	t.Fatalf("no item %q", text)
	return storage.FollowUpItem{}
}

func assertEndsWithAttribution(t *testing.T, what, text, meetingID string) {
	t.Helper()
	want := "The meeting's notes: https://recorder.example.test/api/meetings/" + meetingID + "\n\nwritten by Ghost Wispr from the meeting of 2026-12-21"
	if !strings.HasSuffix(text, want) {
		t.Errorf("%s ends %q, want the notes' link and the attribution", what, text[max(0, len(text)-160):])
	}
}

// TestFollowUpOfANewNotesVersion fails if one item kind of the fixture is
// handled as another (filed again, filed before a yes, filed rather than
// commented on the issue that tracks it, asked of the wrong person), if a
// text lacks the notes' link and the attribution, or if a second pass with
// no new version writes anything.
func TestFollowUpOfANewNotesVersion(t *testing.T) {
	fx := newFollowUpFixture(t)
	d := fx.dispatch
	fx.pass(t)

	if got := d.issuesTitled(textFiledOnRequest); len(got) != 1 || got[0].key != "SANDBOX-10" {
		t.Errorf("issues of the item filed on request = %+v, want SANDBOX-10 alone", got)
	}
	accepted := d.issuesTitled(textAccepted)
	if len(accepted) != 1 {
		t.Fatalf("issues of the accepted item = %+v, want one", accepted)
	}
	if a := accepted[0]; a.parent != "SANDBOX-1" || a.project != "SANDBOX" || a.due != "2026-12-30" || !strings.Contains(a.body, "Owner: Mara, who said yes to it in the meeting.") {
		t.Errorf("the accepted item's issue = %+v, want under SANDBOX-1, due 2026-12-30, naming Mara", a)
	}
	assertEndsWithAttribution(t, "the accepted item's issue", accepted[0].body, fx.meeting.ID)
	if it := fx.item(t, textAccepted); it.FiledKey != accepted[0].key {
		t.Errorf("the accepted item is filed as %q, want %s", it.FiledKey, accepted[0].key)
	}

	leeAsks := d.asksOf(lee.Email)
	if len(leeAsks) != 1 || leeAsks[0].issue != "SANDBOX-1" || !strings.Contains(leeAsks[0].text, textAbsent) || !slices.Equal(leeAsks[0].options, []string{optionYes, optionNotMine}) {
		t.Errorf("asks of the absent owner = %+v, want one on SANDBOX-1 about the item, with yes and not mine", leeAsks)
	}
	if got := d.issuesTitled(textAbsent); len(got) != 0 {
		t.Errorf("the absent owner's item was filed before any yes: %+v", got)
	}

	if got := d.issuesTitled(textTracked); len(got) != 0 {
		t.Errorf("the tracked item was filed as a new issue: %+v", got)
	}
	if comments := d.commentsOn("SANDBOX-7"); len(comments) != 1 || !strings.Contains(comments[0].body, textTracked) || !strings.Contains(comments[0].body, "Due: 2026-12-31.") {
		t.Errorf("comments on SANDBOX-7 = %+v, want one about the tracked item", comments)
	}
	if it := fx.item(t, textTracked); it.FiledKey != "SANDBOX-7" {
		t.Errorf("the tracked item is filed as %q, want SANDBOX-7", it.FiledKey)
	}

	priyaAsks := d.asksOf(priya.Email)
	if len(priyaAsks) != 1 || !strings.Contains(priyaAsks[0].text, "a promise from Dana, outside Theorem") || !strings.Contains(priyaAsks[0].text, textOutside) {
		t.Errorf("asks of the outside promise's contact = %+v, want one naming Dana's promise", priyaAsks)
	}

	omarAsks := d.asksOf(omar.Email)
	if len(omarAsks) != 1 || !strings.Contains(omarAsks[0].text, "1. "+textNobody) || len(omarAsks[0].options) != 0 {
		t.Fatalf("asks of the organizer = %+v, want one listing the item nobody took", omarAsks)
	}
	for _, other := range []string{textAccepted, textAbsent, textOutside} {
		if strings.Contains(omarAsks[0].text, other) {
			t.Errorf("the organizer's ask lists %q, which someone at Theorem was asked about", other)
		}
	}

	decisions := d.commentsOn("SANDBOX-1")
	if len(decisions) != 1 {
		t.Fatalf("comments on SANDBOX-1 = %+v, want the decisions comment alone", decisions)
	}
	wantDecisions := "Decisions about SANDBOX-1 in the meeting of 2026-12-21, as Ghost Wispr's notes write them:\n\n- Agreed direction: " + textDecision + "\n\n"
	if !strings.HasPrefix(decisions[0].body, wantDecisions) {
		t.Errorf("the decisions comment = %q, want the decision alone, as the notes write it", decisions[0].body)
	}
	assertEndsWithAttribution(t, "the decisions comment", decisions[0].body, fx.meeting.ID)

	dueToday := d.issuesTitled(textDueToday)
	if len(dueToday) != 1 {
		t.Fatalf("issues of the item due today = %+v, want one", dueToday)
	}
	var doneAsks []*fakeAsk
	for _, ask := range d.asksOf(mara.Email) {
		if ask.issue == dueToday[0].key && strings.Contains(ask.text, "Is it done?") {
			doneAsks = append(doneAsks, ask)
		}
	}
	if len(doneAsks) != 1 {
		t.Errorf("done asks of the item due today = %+v, want one, on its issue, asked of Mara", doneAsks)
	}
	for _, ask := range append(append(leeAsks, priyaAsks...), omarAsks...) {
		assertEndsWithAttribution(t, "an ask", ask.text, fx.meeting.ID)
	}

	writes := d.count()
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	if again := d.count(); again != writes {
		t.Errorf("a second pass with no new version wrote %d more", again-writes)
	}
	version, at, note, err := fx.store.FollowedUp(t.Context(), fx.meeting.ID)
	if err != nil || version != fx.meeting.NotesVersion || at == nil {
		t.Fatalf("FollowedUp = %d, %v, %q, %v; want version %d", version, at, note, err, fx.meeting.NotesVersion)
	}
}

// TestFollowUpFilesOnlyOnTheAskedPersonsYes fails if a yes with a date does
// not file one issue naming the absent owner, with that date; if "Not mine"
// leaves an issue naming that person; or if a yes with no date files
// anything instead of asking once more for the date.
func TestFollowUpFilesOnlyOnTheAskedPersonsYes(t *testing.T) {
	t.Run("yes with a date", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "By 2027-01-08.", optionYes)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		issues := fx.dispatch.issuesTitled(textAbsent)
		if len(issues) != 1 || issues[0].due != "2027-01-08" || !strings.Contains(issues[0].body, "Owner: Lee, who said yes to it in answer to Ghost Wispr's ask.") {
			t.Fatalf("issues of the absent owner's item after the yes = %+v, want one naming Lee, due 2027-01-08", issues)
		}
		if it := fx.item(t, textAbsent); !it.DueFromAnswer || it.FiledKey != issues[0].key {
			t.Fatalf("the item = %+v, want settled by the answer and filed as %s", it, issues[0].key)
		}
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if again := fx.dispatch.issuesTitled(textAbsent); len(again) != 1 {
			t.Fatalf("issues after a later pass = %+v, want still one", again)
		}
	})
	t.Run("not mine", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "Rosa may take it by 2027-01-08.", optionNotMine)
		for range 2 {
			fx.now = fx.now.Add(FollowUpEvery)
			fx.pass(t)
		}
		for key, issue := range fx.dispatch.issues {
			if strings.Contains(issue.body, "Lee") || issue.title == textAbsent {
				t.Errorf("issue %s names Lee or files the item after Lee's \"Not mine\": %+v", key, issue)
			}
		}
		if it := fx.item(t, textAbsent); it.FiledKey != "" || it.SettledAt != nil {
			t.Errorf("the item after \"Not mine\" = %+v, want neither settled nor filed", it)
		}
		if asks := fx.dispatch.asksOf(lee.Email); len(asks) != 1 {
			t.Errorf("asks of Lee after \"Not mine\" = %d, want the one", len(asks))
		}
	})
	t.Run("yes with no date", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "Sure, soon.", optionYes)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textAbsent); len(issues) != 0 {
			t.Fatalf("a yes with no date filed %+v", issues)
		}
		asks := fx.dispatch.asksOf(lee.Email)
		if len(asks) != 2 {
			t.Fatalf("asks of Lee after a yes with no date = %d, want the first and one more for the date", len(asks))
		}
		fx.dispatch.answer(t, lee.Email, "could not read a date", "No idea.")
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if asks := fx.dispatch.asksOf(lee.Email); len(asks) != 2 {
			t.Fatalf("asks of Lee after an unclear second answer = %d, want no third", len(asks))
		}
	})
}

// TestFollowUpOfTheOrganizersReply fails if the organizer naming a person
// for an item nobody took does not make that person its owner, who is then
// asked; or if the organizer taking one with a date does not file it.
func TestFollowUpOfTheOrganizersReply(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.pass(t)
	fx.replies.assignments = []summary.Assignment{{Number: 1, Person: "Rosa"}}
	fx.dispatch.answer(t, omar.Email, textNobody, "1: Rosa takes it.")
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	if len(fx.replies.read) != 1 || fx.replies.read[0].Organizer != omar.Name || len(fx.replies.read[0].Items) != 1 || fx.replies.read[0].Items[0].Text != textNobody {
		t.Fatalf("replies read = %+v, want the organizer's, listing the item", fx.replies.read)
	}
	if it := fx.item(t, textNobody); it.Owner != "Rosa Lind" || it.SettledAt != nil {
		t.Fatalf("the item after the organizer named Rosa = %+v, want Rosa's, not settled", it)
	}
	var rosaAsks []*fakeAsk
	for _, ask := range fx.dispatch.asksOf(rosa.Email) {
		if strings.Contains(ask.text, textNobody) {
			rosaAsks = append(rosaAsks, ask)
		}
	}
	if len(rosaAsks) != 1 {
		t.Fatalf("asks of Rosa about the item = %d, want one", len(rosaAsks))
	}

	fx2 := newFollowUpFixture(t)
	fx2.pass(t)
	fx2.replies.assignments = []summary.Assignment{{Number: 1, Person: "Omar", Due: "2027-01-05"}}
	fx2.dispatch.answer(t, omar.Email, textNobody, "I take it, by 2027-01-05.")
	fx2.now = fx2.now.Add(FollowUpEvery)
	fx2.pass(t)
	issues := fx2.dispatch.issuesTitled(textNobody)
	if len(issues) != 1 || issues[0].due != "2027-01-05" || !strings.Contains(issues[0].body, "Owner: Omar Vale") {
		t.Fatalf("issues of the item the organizer took = %+v, want one naming Omar, due 2027-01-05", issues)
	}
}

// TestFollowUpOfALaterVersion fails if a later notes version that corrects
// an accepted item's date does not move the date of the issue filed for it,
// or files it again; if a changed decision posts a second comment rather
// than editing the first; or if a date the owner gave in answer to an ask
// moves with a later version.
func TestFollowUpOfALaterVersion(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.pass(t)
	fx.dispatch.answer(t, lee.Email, textAbsent, "2027-01-08", optionYes)
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	writes := fx.dispatch.count()

	fx.storeNotes(t, map[string]string{textAccepted: "2027-01-02", textAbsent: "2027-02-01"},
		storage.NotesDecision{Text: textDecision, Status: storage.DecisionDecided, Time: "0:05:00"})
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)

	accepted := fx.dispatch.issuesTitled(textAccepted)
	if len(accepted) != 1 || accepted[0].due != "2027-01-02" {
		t.Fatalf("issues of the accepted item after the corrected date = %+v, want one, due 2027-01-02", accepted)
	}
	if absent := fx.dispatch.issuesTitled(textAbsent); len(absent) != 1 || absent[0].due != "2027-01-08" {
		t.Fatalf("issues of the item whose owner gave its date = %+v, want one, still due 2027-01-08", absent)
	}
	decisions := fx.dispatch.commentsOn("SANDBOX-1")
	if len(decisions) != 1 || decisions[0].edits != 1 || !strings.Contains(decisions[0].body, "- Decided: "+textDecision) {
		t.Fatalf("comments on SANDBOX-1 = %+v, want the one comment, edited to the new status", decisions)
	}
	if again := fx.dispatch.count(); again != writes {
		t.Fatalf("the later version wrote %d new items in Dispatch, want none", again-writes)
	}
}

// TestFollowUpWithoutAnIssueOrAnOrganizer fails if a meeting that names no
// issue, with no follow-up issue set, has an issue filed or an ask opened,
// or if the run does not record why; or if a meeting whose opener has no
// Dispatch match opens an organizer's ask. The comment on the issue that
// already tracks an item needs no meeting issue, and is still written.
func TestFollowUpWithoutAnIssueOrAnOrganizer(t *testing.T) {
	fx := newFollowUpFixture(t)
	if _, err := fx.store.DB().Exec(`DELETE FROM meeting_issues`); err != nil {
		t.Fatal(err)
	}
	fx.storeNotes(t, map[string]string{}, storage.NotesDecision{Text: "Keep the plan", Status: storage.DecisionDecided, Time: "0:05:00"})
	issues := len(fx.dispatch.issues)
	fx.pass(t)
	if len(fx.dispatch.issues) != issues || len(fx.dispatch.asks) != 0 {
		t.Fatalf("a meeting with no issue and no follow-up issue filed %d issues and opened %d asks", len(fx.dispatch.issues)-issues, len(fx.dispatch.asks))
	}
	if comments := fx.dispatch.commentsOn("SANDBOX-7"); len(comments) != 1 {
		t.Fatalf("comments on the issue that tracks an item = %d, want one", len(comments))
	}
	_, _, note, err := fx.store.FollowedUp(t.Context(), fx.meeting.ID)
	if err != nil || !strings.Contains(note, "names no issue") {
		t.Fatalf("the run's note = %q, %v; want why nothing was filed or asked", note, err)
	}

	fx2 := newFollowUpFixture(t)
	fx2.dispatch.people = []dispatch.Person{mara, lee, priya, rosa}
	fx2.pass(t)
	for _, ask := range fx2.dispatch.asks {
		if strings.Contains(ask.text, textNobody) {
			t.Fatalf("an ask about the item nobody took with no organizer known: %+v", ask)
		}
	}
	_, _, note, err = fx2.store.FollowedUp(t.Context(), fx2.meeting.ID)
	if err != nil || !strings.Contains(note, "have no ask") {
		t.Fatalf("the run's note = %q, %v; want why the organizer was not asked", note, err)
	}
}

// TestFollowUpUsesTheFollowUpIssueForAMeetingWithNone fails if a meeting that
// names no issue does not have its items filed and asked about on
// meetings.follow_up_issue when it is set.
func TestFollowUpUsesTheFollowUpIssueForAMeetingWithNone(t *testing.T) {
	fx := newFollowUpFixture(t)
	if _, err := fx.store.DB().Exec(`DELETE FROM meeting_issues`); err != nil {
		t.Fatal(err)
	}
	fx.storeNotes(t, map[string]string{})
	fx.follow.HomeIssue = func() string { return "INFRA-9530" }
	fx.pass(t)
	if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 1 || issues[0].parent != "INFRA-9530" || issues[0].project != "INFRA" {
		t.Fatalf("the accepted item's issues = %+v, want one under INFRA-9530", issues)
	}
	if asks := fx.dispatch.asksOf(lee.Email); len(asks) != 1 || asks[0].issue != "INFRA-9530" {
		t.Fatalf("the absent owner's asks = %+v, want one on INFRA-9530", asks)
	}
}

// TestFollowUpRetriesWhatDispatchDidNotAnswer fails if a pass with Dispatch
// down records the version followed, so its writes are never made.
func TestFollowUpRetriesWhatDispatchDidNotAnswer(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.dispatch.down = true
	fx.pass(t)
	if version, _, _, err := fx.store.FollowedUp(t.Context(), fx.meeting.ID); err != nil || version != 0 {
		t.Fatalf("followed version with Dispatch down = %d, %v; want none", version, err)
	}
	fx.dispatch.down = false
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 1 {
		t.Fatalf("issues of the accepted item once Dispatch answers = %+v, want one", issues)
	}
}

// TestFollowUpTakesADuplicateAsTheIssueThatTracksIt fails if Dispatch's
// POSSIBLE_DUPLICATE leaves the item unfiled, or files it again, rather than
// commenting on the issue Dispatch names.
func TestFollowUpTakesADuplicateAsTheIssueThatTracksIt(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.dispatch.issues["SANDBOX-40"] = &fakeIssue{key: "SANDBOX-40", status: "todo"}
	fx.dispatch.refuseCreate = &dispatch.Refusal{Status: 409, Code: "POSSIBLE_DUPLICATE", Candidates: []string{"SANDBOX-40"}}
	fx.pass(t)
	filed := map[string]string{}
	for _, text := range []string{textAccepted, textDueToday} {
		filed[text] = fx.item(t, text).FiledKey
	}
	var onDuplicate []string
	for text, key := range filed {
		if key == "SANDBOX-40" {
			onDuplicate = append(onDuplicate, text)
		}
	}
	if len(onDuplicate) != 1 || len(fx.dispatch.commentsOn("SANDBOX-40")) != 1 {
		t.Fatalf("items filed as the duplicate = %v, comments on it %d; want one item, one comment", onDuplicate, len(fx.dispatch.commentsOn("SANDBOX-40")))
	}
}

// TestFollowUpWritesWithinFifteenMinutesOfANewVersion fails if a version
// stored between two passes, run every FollowUpEvery on a fake clock, is
// followed up more than 15 minutes after it was stored.
func TestFollowUpWritesWithinFifteenMinutesOfANewVersion(t *testing.T) {
	fx := newFollowUpFixture(t)
	if err := fx.store.MarkFollowedUp(t.Context(), fx.meeting.ID, fx.meeting.NotesVersion, "", followUpDay); err != nil {
		t.Fatal(err)
	}
	stored := followUpDay.Add(90 * time.Second)
	version := 0
	var followedAt time.Time
	for tick := followUpDay; tick.Before(followUpDay.Add(time.Hour)) && followedAt.IsZero(); tick = tick.Add(FollowUpEvery) {
		if version == 0 && !tick.Before(stored) {
			version = fx.storeNotes(t, map[string]string{})
		}
		fx.now = tick
		fx.pass(t)
		followed, at, _, err := fx.store.FollowedUp(t.Context(), fx.meeting.ID)
		if err != nil {
			t.Fatal(err)
		}
		if version != 0 && followed == version {
			followedAt = *at
		}
	}
	if followedAt.IsZero() || followedAt.Sub(stored) > 15*time.Minute {
		t.Fatalf("a version stored at %v was followed up at %v, want within 15 minutes", stored, followedAt)
	}
}

// TestFollowUpReadsDaysInTheOfficesZone is a meeting that starts at 21:00 on
// a Pacific evening, the next day in UTC. It fails if its texts date the
// meeting by its UTC day; if the organizer's reply, written that evening, is
// read as of the UTC day rather than the office's; if the model is told an
// owner is outside Theorem when a Dispatch person has that name, or not told
// when none has; or if an item due on the office's next day is asked about
// before that day has come in the office.
func TestFollowUpReadsDaysInTheOfficesZone(t *testing.T) {
	pacific, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	evening := time.Date(2026, 12, 21, 21, 0, 0, 0, pacific)
	fx := newFollowUpFixtureAt(t, evening.UTC())
	fx.follow.Zone = func() *time.Location { return pacific }
	fx.dispatch.people = []dispatch.Person{mara, lee, omar, rosa}
	if err := fx.store.SettleItem(t.Context(), fx.items[textDueToday], "Mara", "2026-12-22", evening); err != nil {
		t.Fatal(err)
	}
	fx.now = evening.Add(time.Hour).UTC()
	fx.pass(t)
	accepted := fx.dispatch.issuesTitled(textAccepted)
	if len(accepted) != 1 {
		t.Fatalf("issues of the accepted item = %+v, want one", accepted)
	}
	assertEndsWithAttribution(t, "the accepted item's issue of a meeting at 21:00 in the office", accepted[0].body, fx.meeting.ID)
	dueTomorrow := fx.dispatch.issuesTitled(textDueToday)
	if len(dueTomorrow) != 1 {
		t.Fatalf("issues of the item due on the office's next day = %+v, want one", dueTomorrow)
	}
	for _, ask := range fx.dispatch.asksOf(mara.Email) {
		if ask.issue == dueTomorrow[0].key {
			t.Fatalf("an item due 2026-12-22 was asked about at %v, still 2026-12-21 in the office", fx.now)
		}
	}

	fx.dispatch.answer(t, omar.Email, textNobody, "1: Mara by Friday.")
	fx.dispatch.mu.Lock()
	for _, ask := range fx.dispatch.asks {
		if ask.askedOf == omar.Email && ask.reply.Answer != nil {
			ask.reply.Answer.At = evening.Add(90 * time.Minute).UTC()
		}
	}
	fx.dispatch.mu.Unlock()
	fx.dispatch.answer(t, lee.Email, textAbsent, "", optionNotMine)
	fx.now = evening.Add(2 * time.Hour).UTC()
	fx.pass(t)
	if len(fx.replies.read) != 1 {
		t.Fatalf("replies read = %d, want the organizer's", len(fx.replies.read))
	}
	read := fx.replies.read[0]
	if got := read.Today.Format(time.DateOnly); got != "2026-12-21" || read.Today.Location() != pacific {
		t.Errorf("the reply was read as of %s in %s, want 2026-12-21 in the office's zone", got, read.Today.Location())
	}
	owners := map[string]string{}
	for _, it := range read.Items {
		owners[it.Text] = it.Owner
	}
	if owners[textOutside] != "Dana" || owners[textNobody] != "" {
		t.Errorf("owners told to the model = %v, want Dana's outside promise and none for the item nobody took", owners)
	}

	fx.dispatch.answer(t, omar.Email, textAbsent, "Nobody yet.")
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	if len(fx.replies.read) != 2 {
		t.Fatalf("replies read = %d, want the second organizer's ask's too", len(fx.replies.read))
	}
	for _, it := range fx.replies.read[1].Items {
		if it.Text == textAbsent && it.Owner != "" {
			t.Errorf("the model was told Lee, a Dispatch person who did not take the item, is outside Theorem: %+v", it)
		}
	}

	fx.now = time.Date(2026, 12, 22, 0, 30, 0, 0, pacific).UTC()
	fx.pass(t)
	var doneAsks int
	for _, ask := range fx.dispatch.asksOf(mara.Email) {
		if ask.issue == dueTomorrow[0].key && strings.Contains(ask.text, "Is it done?") {
			doneAsks++
		}
	}
	if doneAsks != 1 {
		t.Fatalf("done asks once 2026-12-22 came in the office = %d, want one", doneAsks)
	}
}

// failingFinish is the store with its next fail records of a write Dispatch
// made failing, as a full disk would.
type failingFinish struct {
	*storage.SQLiteStore
	fail int
}

func (s *failingFinish) FinishFollowUpWrite(ctx context.Context, id int64, dispatchID string, version int, sum, due string, at time.Time) error {
	if s.fail > 0 {
		s.fail--
		return errors.New("disk full")
	}
	return s.SQLiteStore.FinishFollowUpWrite(ctx, id, dispatchID, version, sum, due, at)
}

// TestFollowUpMakesAWriteOnceWhenItsAnswerOrItsRecordIsLost fails if a write
// whose answer Dispatch lost, or whose record the store failed to keep, is
// made a second time at a later pass or a later notes version.
func TestFollowUpMakesAWriteOnceWhenItsAnswerOrItsRecordIsLost(t *testing.T) {
	t.Run("lost answer", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.dispatch.loseNext = true
		fx.pass(t)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 1 {
			t.Fatalf("issues of the accepted item after a lost answer = %d, want one", len(issues))
		}
		if comments := fx.dispatch.commentsOn("SANDBOX-1"); len(comments) != 1 {
			t.Fatalf("decisions comments after a lost answer = %d, want one", len(comments))
		}
	})
	t.Run("lost record", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.follow.Store = &failingFinish{SQLiteStore: fx.store, fail: 100}
		fx.pass(t)
		fx.follow.Store = fx.store
		fx.storeNotes(t, map[string]string{})
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if comments := fx.dispatch.commentsOn("SANDBOX-1"); len(comments) != 1 {
			t.Fatalf("decisions comments after a lost record and a new version = %d, want one", len(comments))
		}
		if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 1 {
			t.Fatalf("issues of the accepted item after a lost record = %d, want one", len(issues))
		}
		if asks := fx.dispatch.asksOf(lee.Email); len(asks) != 1 {
			t.Fatalf("asks of the absent owner after a lost record = %d, want one", len(asks))
		}
	})
}

// TestFollowUpLeavesAnItemTheVoiceIsFiling fails if the follow-up files an
// item the voice's filing on request holds, which would file it twice.
func TestFollowUpLeavesAnItemTheVoiceIsFiling(t *testing.T) {
	fx := newFollowUpFixture(t)
	if ok, err := fx.store.ClaimFiling(t.Context(), fx.items[textAccepted], "voice:act-1", fx.now); err != nil || !ok {
		t.Fatalf("the voice's claim = %v, %v", ok, err)
	}
	fx.pass(t)
	if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 0 {
		t.Fatalf("the follow-up filed an item the voice holds: %+v", issues)
	}
	if err := fx.store.MarkFiled(t.Context(), fx.items[textAccepted], "SANDBOX-77"); err != nil {
		t.Fatal(err)
	}
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 0 {
		t.Fatalf("the follow-up filed an item the voice filed: %+v", issues)
	}
}

// TestFollowUpSettlesOnlyForTheItemsTakerNow fails if a yes from a person
// who is no longer the item's taker files it, the owner changing before the
// answer is read or between its check and its settling; if an owner who
// answered "Not mine" is kept beside the person the organizer named in their
// place; or if the Theorem contact who takes an item its owner refused is
// filed as the refusing owner's yes.
func TestFollowUpSettlesOnlyForTheItemsTakerNow(t *testing.T) {
	t.Run("owner changed", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.owners = map[string]string{textAbsent: "Mara"}
		fx.storeNotes(t, map[string]string{})
		fx.dispatch.answer(t, lee.Email, textAbsent, "2027-01-08", optionYes)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textAbsent); len(issues) != 0 {
			t.Fatalf("Lee's yes filed an item Mara now owns: %+v", issues[0])
		}
		var maraAsks int
		for _, ask := range fx.dispatch.asksOf(mara.Email) {
			if strings.Contains(ask.text, textAbsent) {
				maraAsks++
			}
		}
		if maraAsks != 1 {
			t.Fatalf("asks of Mara, the item's owner now = %d, want one", maraAsks)
		}
	})
	t.Run("owner replaced", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "", optionNotMine)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		fx.replies.assignments = []summary.Assignment{{Number: 1, Person: "Rosa"}}
		fx.dispatch.answer(t, omar.Email, textAbsent, "1: Rosa.")
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if it := fx.item(t, textAbsent); it.Owner != "Rosa Lind" || it.Contact != "" {
			t.Fatalf("the item after Lee's \"Not mine\" and the organizer naming Rosa = owner %q contact %q, want Rosa as its owner", it.Owner, it.Contact)
		}
	})
	t.Run("owner changes between the check and the settling", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "2027-01-08", optionYes)
		fx.follow.Store = &hookedStore{SQLiteStore: fx.store, beforeSettle: func() {
			if _, err := fx.store.RecordItem(t.Context(), fx.meeting.ID, storage.Item{ID: fx.items[textAbsent], Kind: storage.ItemAction, Text: textAbsent, Owner: "Mara"}); err != nil {
				t.Fatal(err)
			}
		}}
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textAbsent); len(issues) != 0 {
			t.Fatalf("Lee's yes, read while Lee owned the item, filed it once Mara owned it: %s", issues[0].body)
		}
	})
	t.Run("contact takes what the owner refused", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.owners = map[string]string{textOutside: "Lee"}
		fx.storeNotes(t, map[string]string{})
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textOutside, "", optionNotMine)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		fx.dispatch.answer(t, priya.Email, textOutside, "2027-01-08", optionYes)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		issues := fx.dispatch.issuesTitled(textOutside)
		if len(issues) != 1 || !strings.Contains(issues[0].body, "Owner: Priya Nand, who said yes to it in answer to Ghost Wispr's ask.") {
			t.Fatalf("issues after Lee refused and Priya, the contact, said yes = %+v, want one naming Priya as its owner", issues)
		}
	})
}

// TestFollowUpReadsOnlyTheOrganizersOwnReply fails if an answer to the
// organizer's ask that someone else gave assigns or files anything.
func TestFollowUpReadsOnlyTheOrganizersOwnReply(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.pass(t)
	fx.replies.assignments = []summary.Assignment{{Number: 1, Person: "Omar", Due: "2027-01-05"}}
	fx.dispatch.answer(t, omar.Email, textNobody, "I take it, by 2027-01-05.")
	fx.dispatch.mu.Lock()
	for _, ask := range fx.dispatch.asks {
		if ask.askedOf == omar.Email && ask.reply.Answer != nil {
			ask.reply.Answer.User = lee.Email
		}
	}
	fx.dispatch.mu.Unlock()
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	if issues := fx.dispatch.issuesTitled(textNobody); len(issues) != 0 {
		t.Fatalf("Lee's answer on Omar's ask filed %+v", issues[0])
	}
	if it := fx.item(t, textNobody); it.Owner != "" || it.SettledAt != nil {
		t.Fatalf("the item after an answer by someone else = %+v, want it untouched", it)
	}
}

// TestFollowUpFilesAnOutsidePromiseOnlyOnTheTheoremPersonsYes fails if a
// promise an outside person settled in the wrap-up is filed before the
// Theorem contact said yes, or not filed, naming both, after it.
func TestFollowUpFilesAnOutsidePromiseOnlyOnTheTheoremPersonsYes(t *testing.T) {
	fx := newFollowUpFixture(t)
	if err := fx.store.SettleItem(t.Context(), fx.items[textOutside], "Dana", "2027-01-04", fx.now); err != nil {
		t.Fatal(err)
	}
	fx.pass(t)
	if issues := fx.dispatch.issuesTitled(textOutside); len(issues) != 0 {
		t.Fatalf("an outside promise was filed before a Theorem person took it: %+v", issues[0])
	}
	fx.dispatch.answer(t, priya.Email, textOutside, "Yes, by 2027-01-06.", optionYes)
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	issues := fx.dispatch.issuesTitled(textOutside)
	if len(issues) != 1 || issues[0].due != "2027-01-06" ||
		!strings.Contains(issues[0].body, "Promised by Dana, outside Theorem; Priya, who deals with them, said yes to tracking it in answer to Ghost Wispr's ask.") {
		t.Fatalf("issues of the outside promise after Priya's yes = %+v, want one naming Dana's promise and Priya, due 2027-01-06", issues)
	}
}

// deleteFromTheRecording is a deletion in the meeting's recording: it moves
// the meeting to a new generation and empties its notes.
func (fx *followUpFixture) deleteFromTheRecording(t *testing.T) {
	t.Helper()
	if _, err := fx.store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 'rec'`); err != nil {
		t.Fatal(err)
	}
}

// TestFollowUpChangesNothingOfNotesADeletionReplaced fails if a deletion
// that empties the notes, before the follow-up reads them or between its read
// and its write, still lets an answer settle a deleted item or the
// follow-up file one: the item would be filed from words the deletion took.
func TestFollowUpChangesNothingOfNotesADeletionReplaced(t *testing.T) {
	t.Run("answer read while new notes are made", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.deleteFromTheRecording(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "2027-01-08", optionYes)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		fx.omit = map[string]bool{textAbsent: true}
		fx.storeNotes(t, map[string]string{})
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textAbsent); len(issues) != 0 {
			t.Fatalf("an item a deletion left out of the notes was filed: %+v", issues[0])
		}
	})
	t.Run("deletion just before the claim to file", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.follow.Store = &hookedStore{SQLiteStore: fx.store, beforeClaim: func() { fx.deleteFromTheRecording(t) }}
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 0 {
			t.Fatalf("an item of notes a deletion emptied after the follow-up read them was filed as %s", issues[0].key)
		}
	})
	t.Run("deletion just before the settling", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "2027-01-08", optionYes)
		fx.follow.Store = &hookedStore{SQLiteStore: fx.store, beforeSettle: func() { fx.deleteFromTheRecording(t) }}
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if it := fx.item(t, textAbsent); it.SettledAt != nil {
			t.Fatalf("an answer settled item %d of generation %d after a deletion emptied its notes", it.ID, it.Generation)
		}
	})
}

// TestFollowUpFilesAfterAFailureFollowingAnAnswer fails if a write that
// fails after an answer settled its item is never tried again.
func TestFollowUpFilesAfterAFailureFollowingAnAnswer(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.pass(t)
	fx.dispatch.answer(t, lee.Email, textAbsent, "2027-01-08", optionYes)
	fx.dispatch.refuseCreate = fmt.Errorf("%w: write: timeout", dispatch.ErrUnreachable)
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	if issues := fx.dispatch.issuesTitled(textAbsent); len(issues) != 1 {
		t.Fatalf("issues of the item after a failed write = %d, want one at the next pass", len(issues))
	}
}

// TestFollowUpReadsAReplacedAnswer fails if a person who answered "Not mine"
// and then replaced it with a yes and a date has nothing filed, or if an
// organizer's replaced reply reaches the model with its items numbered other
// than the ask numbered them.
func TestFollowUpReadsAReplacedAnswer(t *testing.T) {
	t.Run("owner", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "", optionNotMine)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "Mine after all, by 2027-01-09.", optionYes)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textAbsent); len(issues) != 1 || issues[0].due != "2027-01-09" {
			t.Fatalf("issues after Lee replaced \"Not mine\" with a yes = %+v, want one due 2027-01-09", issues)
		}
	})
	t.Run("organizer", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.dispatch.people = []dispatch.Person{mara, lee, omar, rosa}
		fx.pass(t)
		fx.replies.assignments = []summary.Assignment{{Number: 2, Person: "Rosa"}}
		fx.dispatch.answer(t, omar.Email, textNobody, "2: Rosa.")
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		fx.replies.assignments = []summary.Assignment{{Number: 1, Person: "Mara"}}
		fx.dispatch.answer(t, omar.Email, textNobody, "1: Mara. 2: Rosa.")
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if len(fx.replies.read) != 2 {
			t.Fatalf("replies read = %d, want the first and the replaced one", len(fx.replies.read))
		}
		first, second := fx.replies.read[0].Items, fx.replies.read[1].Items
		if !slices.Equal(first, second) || len(first) != 2 || first[0].Text != textOutside || first[1].Text != textNobody {
			t.Fatalf("items given the model = %+v, then %+v; want the ask's two items, numbered as it numbered them, both times", first, second)
		}
		if it := fx.item(t, textOutside); it.Contact != "Mara Quill" {
			t.Fatalf("the outside promise after the replaced reply = contact %q, want Mara", it.Contact)
		}
	})
}

// slowAskReads is Dispatch whose every read of an ask's answer takes each on
// the follow-up's clock; first, when set, runs at the first read.
type slowAskReads struct {
	*fakeFollowUpDispatch
	fx    *followUpFixture
	each  time.Duration
	first func()
}

func (d *slowAskReads) Ask(ctx context.Context, id string) (dispatch.AskReply, error) {
	if f := d.first; f != nil {
		d.first = nil
		f()
	}
	d.fx.now = d.fx.now.Add(d.each)
	return d.fakeFollowUpDispatch.Ask(ctx, id)
}

// TestFollowUpFollowsANewVersionWithinFifteenMinutesOfSlowReads fails if a
// slow reading of the answers, the model's or Dispatch's reads of the asks
// themselves, holds back a new notes version's follow-up past 15 minutes:
// the version changes the decision, and the edit of its comment is timed.
func TestFollowUpFollowsANewVersionWithinFifteenMinutesOfSlowReads(t *testing.T) {
	decisionWrittenWithin := func(t *testing.T, fx *followUpFixture, stored time.Time) {
		t.Helper()
		writes, err := fx.store.FollowUpWrites(t.Context(), fx.meeting.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range writes {
			if w.Kind == storage.FollowUpDecisions && w.UpdatedAt.Sub(stored) > 15*time.Minute {
				t.Fatalf("the decision a version stored at %v changed was written at %v, want within 15 minutes", stored, w.UpdatedAt)
			}
		}
		if comments := fx.dispatch.commentsOn("SANDBOX-1"); len(comments) != 1 || comments[0].edits != 1 || !strings.Contains(comments[0].body, "- Decided: "+textDecision) {
			t.Fatalf("decisions comments = %+v, want the one comment edited to the new decision", comments)
		}
	}
	t.Run("slow model", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, omar.Email, textNobody, "No idea yet.")
		fx.replies.onRead = func() { fx.now = fx.now.Add(16 * time.Minute) }
		stored := fx.now.Add(FollowUpEvery)
		fx.storeNotes(t, map[string]string{}, storage.NotesDecision{Text: textDecision, Status: storage.DecisionDecided, Time: "0:05:00"})
		fx.now = stored
		fx.pass(t)
		decisionWrittenWithin(t, fx, stored)
		if len(fx.replies.read) != 1 {
			t.Fatalf("replies read = %d, want the organizer's", len(fx.replies.read))
		}
	})
	t.Run("slow reads of the asks", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		for i := range 64 {
			text := fmt.Sprintf("Check invented room %d", i)
			id, err := fx.store.RecordItem(t.Context(), fx.meeting.ID, storage.Item{Kind: storage.ItemAction, Text: text, Owner: "Lee"})
			if err != nil {
				t.Fatal(err)
			}
			fx.items[text] = id
		}
		fx.storeNotes(t, map[string]string{})
		fx.pass(t)
		var stored time.Time
		slow := &slowAskReads{fakeFollowUpDispatch: fx.dispatch, fx: fx, each: 15 * time.Second, first: func() {
			stored = fx.now
			fx.storeNotes(t, map[string]string{}, storage.NotesDecision{Text: textDecision, Status: storage.DecisionDecided, Time: "0:05:00"})
		}}
		fx.follow.Dispatch = func() FollowUpDispatch { return slow }
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		decisionWrittenWithin(t, fx, stored)
	})
}

// hookedStore is the store with a change or a fault at one of its writes, as
// another part of the unit or a full disk would make it there: beforeSettle
// and beforeClaim run once, just before the next settling or claim to file;
// failOrganizerBegin fails the next begin of an organizer's ask; failFinish
// fails each record of a write Dispatch made that it is true of.
type hookedStore struct {
	*storage.SQLiteStore
	beforeSettle, beforeClaim func()
	failOrganizerBegin        bool
	failFinish                func(kind string, ordinal int) bool
}

func (s *hookedStore) SettleItemByAnswer(ctx context.Context, itemID int64, a *storage.ItemAcceptance) error {
	if f := s.beforeSettle; f != nil {
		s.beforeSettle = nil
		f()
	}
	return s.SQLiteStore.SettleItemByAnswer(ctx, itemID, a)
}

func (s *hookedStore) ClaimFollowUpFiling(ctx context.Context, itemID int64, generation int, token string, at time.Time) (bool, error) {
	if f := s.beforeClaim; f != nil {
		s.beforeClaim = nil
		f()
	}
	return s.SQLiteStore.ClaimFollowUpFiling(ctx, itemID, generation, token, at)
}

func (s *hookedStore) BeginOrganizerAsk(ctx context.Context, rows []storage.FollowUpWrite, at time.Time) ([]storage.FollowUpWrite, error) {
	if s.failOrganizerBegin {
		s.failOrganizerBegin = false
		return nil, errors.New("disk full")
	}
	return s.SQLiteStore.BeginOrganizerAsk(ctx, rows, at)
}

func (s *hookedStore) FinishFollowUpWrite(ctx context.Context, id int64, dispatchID string, version int, sum, due string, at time.Time) error {
	if s.failFinish != nil {
		var kind string
		var ordinal int
		if err := s.DB().QueryRowContext(ctx, `SELECT kind, ordinal FROM meeting_follow_ups WHERE id = ?`, id).Scan(&kind, &ordinal); err != nil {
			return err
		}
		if s.failFinish(kind, ordinal) {
			return errors.New("disk full")
		}
	}
	return s.SQLiteStore.FinishFollowUpWrite(ctx, id, dispatchID, version, sum, due, at)
}

// write is the follow-up's row of kind for item, failing the test when there
// is none.
func (fx *followUpFixture) write(t *testing.T, kind string, item int64) storage.FollowUpWrite {
	t.Helper()
	writes, err := fx.store.FollowUpWrites(t.Context(), fx.meeting.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range writes {
		if w.Kind == kind && w.ItemID == item {
			return w
		}
	}
	t.Fatalf("no follow-up %s of item %d in %+v", kind, item, writes)
	return storage.FollowUpWrite{}
}

// TestFollowUpKeepsAnItemWhoseFilingDispatchHasNotAnswered fails if the
// voice can claim an item whose issue the follow-up sent, and Dispatch made
// without its answer reaching the unit, once the claim's ten minutes are
// up: the voice would file the item a second time.
func TestFollowUpKeepsAnItemWhoseFilingDispatchHasNotAnswered(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.dispatch.loseOn = textAccepted
	fx.dispatch.lost = func() { fx.dispatch.down = true }
	fx.pass(t)
	if w := fx.write(t, storage.FollowUpIssue, fx.items[textAccepted]); w.DispatchID != "" {
		t.Fatalf("the filing's row after its answer was lost = %+v, want it not answered", w)
	}
	fx.now = fx.now.Add(11 * time.Minute)
	if ok, err := fx.store.ClaimFiling(t.Context(), fx.items[textAccepted], "voice:act-1", fx.now); err != nil || ok {
		t.Fatalf("the voice's claim, 11 minutes after the follow-up's filing whose answer was lost = %v, %v; want it refused", ok, err)
	}
	fx.dispatch.down = false
	fx.pass(t)
	issues := fx.dispatch.issuesTitled(textAccepted)
	if len(issues) != 1 || fx.item(t, textAccepted).FiledKey != issues[0].key {
		t.Fatalf("issues of the item once the follow-up sent its filing again = %+v, want the one Dispatch made, recorded", issues)
	}
}

// TestFollowUpRecoversAWriteWhoseRecordFailed fails if a write Dispatch made
// whose record the store failed to keep is taken as recorded: its row never
// gets its Dispatch id, so a later version's new date never reaches the
// issue, or the comment on the issue that tracks an item.
func TestFollowUpRecoversAWriteWhoseRecordFailed(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.follow.Store = &failingFinish{SQLiteStore: fx.store, fail: 100}
	fx.pass(t)
	fx.follow.Store = fx.store
	fx.storeNotes(t, map[string]string{textAccepted: "2027-02-01", textTracked: "2027-02-01"})
	for range 2 {
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
	}
	writes, err := fx.store.FollowUpWrites(t.Context(), fx.meeting.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range writes {
		if w.DispatchID == "" {
			t.Errorf("the follow-up's %s of item %d still lacks its Dispatch id", w.Kind, w.ItemID)
		}
	}
	if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 1 || issues[0].due != "2027-02-01" {
		t.Fatalf("issues of the accepted item after a lost record and a new date = %+v, want one, due 2027-02-01", issues)
	}
	if comments := fx.dispatch.commentsOn("SANDBOX-7"); len(comments) != 1 || !strings.Contains(comments[0].body, "Due: 2027-02-01.") {
		t.Fatalf("comments on SANDBOX-7 after a lost record and a new date = %+v, want the one, due 2027-02-01", comments)
	}
}

// TestFollowUpWritesTheNewestTextOverAReplayedWrite fails if a write sent
// again after its record was lost, which Dispatch answers with the write it
// made first, is recorded as holding the newest notes' text: the newest
// decision is then never written over the first, at once or, after that edit
// failed, at a later pass.
func TestFollowUpWritesTheNewestTextOverAReplayedWrite(t *testing.T) {
	for _, editsDown := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d edits fail", editsDown), func(t *testing.T) {
			fx := newFollowUpFixture(t)
			fx.follow.Store = &failingFinish{SQLiteStore: fx.store, fail: 100}
			fx.pass(t)
			fx.follow.Store = fx.store
			fx.storeNotes(t, map[string]string{}, storage.NotesDecision{Text: textDecision, Status: storage.DecisionDecided, Time: "0:05:00"})
			fx.dispatch.editsDown = editsDown
			for range 2 {
				fx.now = fx.now.Add(FollowUpEvery)
				fx.pass(t)
			}
			if comments := fx.dispatch.commentsOn("SANDBOX-1"); len(comments) != 1 || !strings.Contains(comments[0].body, "- Decided: "+textDecision) {
				t.Fatalf("decisions comments after a replay and a changed decision = %+v, want the one comment, edited to the decision", comments)
			}
		})
	}
}

// TestFollowUpBeginsAndFinishesAnOrganizersAskWhole fails if a failed record
// of the organizer's ask before it is sent counts as Dispatch refusing it, so
// the ask is never sent; or if a row of the ask whose record failed is never
// finished once a sibling's is, so the organizer's later answer about its item
// is never read.
func TestFollowUpBeginsAndFinishesAnOrganizersAskWhole(t *testing.T) {
	t.Run("a failed begin is tried again", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.dispatch.people = []dispatch.Person{mara, lee, omar, rosa}
		fx.follow.Store = &hookedStore{SQLiteStore: fx.store, failOrganizerBegin: true}
		fx.pass(t)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		asks := fx.dispatch.asksOf(omar.Email)
		if len(asks) != 1 || !strings.Contains(asks[0].text, "1. "+textOutside) || !strings.Contains(asks[0].text, "2. "+textNobody) {
			t.Fatalf("asks of the organizer after its ask's record failed once = %+v, want one listing both items nobody at Theorem took", asks)
		}
	})
	t.Run("a sibling whose record failed", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.dispatch.people = []dispatch.Person{mara, lee, omar, rosa}
		store := &hookedStore{SQLiteStore: fx.store, failFinish: func(kind string, ordinal int) bool { return kind == storage.FollowUpOrganizerAsk && ordinal == 2 }}
		fx.follow.Store = store
		fx.pass(t)
		store.failFinish = nil
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if w := fx.write(t, storage.FollowUpOrganizerAsk, fx.items[textNobody]); w.DispatchID == "" {
			t.Fatalf("the organizer's ask's row for item 2 = %+v, want the ask's Dispatch id, as its sibling's", w)
		}
		fx.replies.assignments = []summary.Assignment{{Number: 1, Person: "Omar", Due: "2027-01-08"}}
		fx.dispatch.answer(t, omar.Email, textNobody, "1: I track it, by 2027-01-08. 2: not sure.")
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		fx.replies.assignments = []summary.Assignment{{Number: 2, Person: "Rosa"}}
		fx.dispatch.answer(t, omar.Email, textNobody, "2: Rosa takes it.")
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if it := fx.item(t, textNobody); len(fx.replies.read) != 2 || it.Owner != "Rosa Lind" {
			t.Fatalf("after the organizer's replaced answer about item 2: replies read %d, item 2's owner %q; want both answers read and Rosa its owner", len(fx.replies.read), it.Owner)
		}
	})
}

// TestFollowUpLetsTheOrganizerGiveAnOutsidePromiseItsTheoremTaker fails if a
// promise its outside promiser settled in the wrap-up, which no Theorem
// person has taken, cannot be taken through the organizer, with no contact
// named or after the contact refused it.
func TestFollowUpLetsTheOrganizerGiveAnOutsidePromiseItsTheoremTaker(t *testing.T) {
	const want = "Promised by Dana, outside Theorem; Omar Vale, who deals with them, said yes to tracking it in answer to Ghost Wispr's ask."
	t.Run("no contact", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		if _, err := fx.store.DB().Exec(`UPDATE meeting_items SET contact = '' WHERE id = ?`, fx.items[textOutside]); err != nil {
			t.Fatal(err)
		}
		if err := fx.store.SettleItem(t.Context(), fx.items[textOutside], "Dana", "2027-01-04", fx.now); err != nil {
			t.Fatal(err)
		}
		fx.pass(t)
		fx.replies.assignments = []summary.Assignment{{Number: 1, Person: "Omar", Due: "2027-01-06"}}
		fx.dispatch.answer(t, omar.Email, textOutside, "1: I track it, by 2027-01-06.")
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textOutside); len(issues) != 1 || !strings.Contains(issues[0].body, want) {
			it := fx.item(t, textOutside)
			t.Fatalf("issues of Dana's promise once the organizer took it = %+v (contact %q, settled %v), want one naming Omar", issues, it.Contact, it.SettledAt != nil)
		}
	})
	t.Run("contact refused", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		if err := fx.store.SettleItem(t.Context(), fx.items[textOutside], "Dana", "2027-01-04", fx.now); err != nil {
			t.Fatal(err)
		}
		fx.pass(t)
		fx.dispatch.answer(t, priya.Email, textOutside, "", optionNotMine)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		fx.replies.assignments = []summary.Assignment{{Number: 1, Person: "Omar", Due: "2027-01-06"}}
		fx.dispatch.answer(t, omar.Email, textOutside, "1: I track it, by 2027-01-06.")
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textOutside); len(issues) != 1 || !strings.Contains(issues[0].body, want) {
			t.Fatalf("issues of Dana's promise once Priya refused and the organizer took it = %+v, want one naming Omar", issues)
		}
	})
}

// TestFollowUpAsksAgainWhenAPersonsRoleChanges fails if a person asked as an
// item's contact who becomes its owner, or the reverse, gets no new ask in
// the new role: their answer to the old ask no longer settles the item, and
// it would never be filed.
func TestFollowUpAsksAgainWhenAPersonsRoleChanges(t *testing.T) {
	t.Run("contact becomes owner", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, priya.Email, textOutside, "2027-01-08", optionYes)
		fx.owners = map[string]string{textOutside: "Priya"}
		fx.storeNotes(t, map[string]string{})
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textOutside); len(issues) != 0 {
			t.Fatalf("Priya's yes as Dana's contact filed the item she now owns: %s", issues[0].body)
		}
		if asks := fx.dispatch.asksOf(priya.Email); len(asks) != 2 {
			t.Fatalf("asks of Priya once she owns the item = %d, want her ask as Dana's contact and one as its owner", len(asks))
		}
		fx.dispatch.answer(t, priya.Email, "an action item for you: "+textOutside, "2027-01-09", optionYes)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textOutside); len(issues) != 1 || issues[0].due != "2027-01-09" || !strings.Contains(issues[0].body, "Owner: Priya, who said yes to it in answer to Ghost Wispr's ask.") {
			t.Fatalf("issues after Priya's yes as the owner = %+v, want one naming her, due 2027-01-09", issues)
		}
	})
	t.Run("owner becomes contact", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.pass(t)
		fx.dispatch.answer(t, lee.Email, textAbsent, "2027-01-08", optionYes)
		if _, err := fx.store.DB().Exec(`UPDATE meeting_items SET contact = 'Lee' WHERE id = ?`, fx.items[textAbsent]); err != nil {
			t.Fatal(err)
		}
		fx.owners = map[string]string{textAbsent: "Dana"}
		fx.storeNotes(t, map[string]string{})
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textAbsent); len(issues) != 0 {
			t.Fatalf("Lee's yes as the owner filed the item Lee now tracks as Dana's contact: %s", issues[0].body)
		}
		if asks := fx.dispatch.asksOf(lee.Email); len(asks) != 2 {
			t.Fatalf("asks of Lee once Lee is Dana's contact = %d, want the ask as owner and one as contact", len(asks))
		}
		fx.dispatch.answer(t, lee.Email, "deals with them: "+textAbsent, "2027-01-09", optionYes)
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		if issues := fx.dispatch.issuesTitled(textAbsent); len(issues) != 1 || issues[0].due != "2027-01-09" ||
			!strings.Contains(issues[0].body, "Promised by Dana, outside Theorem; Lee, who deals with them, said yes to tracking it in answer to Ghost Wispr's ask.") {
			t.Fatalf("issues after Lee's yes as the contact = %+v, want one naming Dana's promise and Lee, due 2027-01-09", issues)
		}
	})
}

// budgetEatingReader reads the organizer's reply "slow first" as a model
// that takes longer than replyReadBudget, on the follow-up's clock, and
// fails; any other it reads as Omar taking item 1.
type budgetEatingReader struct {
	fx          *followUpFixture
	slow, ready int
}

func (r *budgetEatingReader) ReadOrganizerReply(_ context.Context, a *summary.OrganizerReply) ([]summary.Assignment, error) {
	if a.Text == "slow first" {
		r.slow++
		r.fx.now = r.fx.now.Add(replyReadBudget + time.Second)
		return nil, context.DeadlineExceeded
	}
	r.ready++
	return []summary.Assignment{{Number: 1, Person: "Omar", Due: "2027-01-08"}}, nil
}

// TestFollowUpReadsEveryAnswerWhenOneIsSlow fails if an answer whose reading
// takes a pass's whole budget is read first at every pass, so the answers
// after it are never read.
func TestFollowUpReadsEveryAnswerWhenOneIsSlow(t *testing.T) {
	fx := newFollowUpFixture(t)
	ctx := t.Context()
	fx.pass(t)
	fx.dispatch.answer(t, omar.Email, textNobody, "slow first")
	m, err := fx.store.OpenMeeting(ctx, fx.now.Add(time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.store.CloseMeeting(ctx, m.ID, fx.now.Add(2*time.Hour), storage.MeetingEndWrapup); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.AddMeetingIssue(ctx, m.ID, "SANDBOX-1", storage.MeetingIssueSpoken); err != nil {
		t.Fatal(err)
	}
	generation, err := fx.store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	n := &storage.Notes{BottomLine: []string{"a", "b", "c"}, ActionItems: []storage.NotesActionItem{{Text: "Reserve the garden table", Time: "0:01:00"}}}
	if _, err := fx.store.StoreMeetingNotes(ctx, m.ID, generation, "", n); err != nil {
		t.Fatal(err)
	}
	ask, err := fx.dispatch.OpenAsk(ctx, "SANDBOX-1", dispatch.NewAsk{Text: "second organizer", AskedOf: omar.Email})
	if err != nil {
		t.Fatal(err)
	}
	w, err := fx.store.BeginFollowUpWrite(ctx, storage.FollowUpWrite{MeetingID: m.ID, ItemID: n.ActionItems[0].ItemID, Kind: storage.FollowUpOrganizerAsk, Target: "SANDBOX-1", AskedOf: omar.Email, Role: storage.RoleOrganizer, Ordinal: 1}, fx.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.store.FinishFollowUpWrite(ctx, w.ID, ask.ID, 1, "", "", fx.now); err != nil {
		t.Fatal(err)
	}
	fx.dispatch.answer(t, omar.Email, "second organizer", "second ready")
	reader := &budgetEatingReader{fx: fx}
	fx.follow.Replies = func() OrganizerReplyReader { return reader }
	for range 3 {
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
	}
	rows, err := fx.store.FollowUpWrites(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].Answer != storage.AnswerYes {
		t.Fatalf("the organizer's answer behind one whose reading takes the whole budget = %q after 3 passes, want it read and taken; slow reads %d, reads of it %d", rows[0].Answer, reader.slow, reader.ready)
	}
}

// TestFollowUpKeepsNoMeetingWordsInItsRecordsDue fails if the follow-up's
// record of a comment on the issue that tracks an item keeps a date that is
// not a day, as the meeting said it ("after the garden room opens"), when
// first written or when written over.
func TestFollowUpKeepsNoMeetingWordsInItsRecordsDue(t *testing.T) {
	noPhrase := func(t *testing.T, fx *followUpFixture, phrase string) {
		t.Helper()
		writes, err := fx.store.FollowUpWrites(t.Context(), fx.meeting.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range writes {
			if strings.Contains(w.Due, phrase) {
				t.Fatalf("the follow-up's record of its %s keeps the meeting's words as its date: %q", w.Kind, w.Due)
			}
		}
	}
	fx := newFollowUpFixture(t)
	first := "after the garden room opens"
	if err := fx.store.SettleItem(t.Context(), fx.items[textTracked], "Mara", first, fx.now); err != nil {
		t.Fatal(err)
	}
	fx.storeNotes(t, map[string]string{})
	fx.pass(t)
	noPhrase(t, fx, first)
	later := "once the garden room is booked"
	fx.storeNotes(t, map[string]string{textTracked: later})
	if it := fx.item(t, textTracked); it.Due != later || it.FiledKey == "" {
		t.Fatalf("the tracked item after a version with a new date = %+v, want it filed and due %q", it, later)
	}
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	if comments := fx.dispatch.commentsOn("SANDBOX-7"); len(comments) != 1 || comments[0].edits != 1 {
		t.Fatalf("comments on SANDBOX-7 = %+v, want the one, written over with the new date", comments)
	}
	noPhrase(t, fx, later)
}

// TestFollowUpResendsTheRequestItStored fails if a write sent again after
// Dispatch's answer was lost is not the request stored before its first
// send: a version that changed the write's text in between would have it
// rebuilt, and Dispatch refuses a changed request under a key it has seen
// (KEY_REUSED, which the fixture fails any test on); or if the stored
// request, which holds the meeting's words, stays once the answer is
// recorded. The newest text is then written over the write Dispatch made.
func TestFollowUpResendsTheRequestItStored(t *testing.T) {
	lostThenChanged := func(t *testing.T, fx *followUpFixture, kind string, item int64, text, sent string, change func()) {
		t.Helper()
		fx.dispatch.loseOn = text
		fx.dispatch.lost = func() { fx.dispatch.down = true }
		fx.pass(t)
		if w := fx.write(t, kind, item); w.DispatchID != "" || !strings.Contains(w.Request, sent) {
			t.Fatalf("the %s's row after its answer was lost = %+v, want no Dispatch id and the request it was sent as", kind, w)
		}
		change()
		fx.dispatch.down = false
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		writes, err := fx.store.FollowUpWrites(t.Context(), fx.meeting.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range writes {
			if w.DispatchID != "" && w.Request != "" {
				t.Errorf("the follow-up's %s of item %d, recorded as %s, still holds its request", w.Kind, w.ItemID, w.DispatchID)
			}
		}
	}
	t.Run("decisions comment", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		lostThenChanged(t, fx, storage.FollowUpDecisions, 0, "Decisions about SANDBOX-1", "Agreed direction", func() {
			fx.storeNotes(t, map[string]string{}, storage.NotesDecision{Text: textDecision, Status: storage.DecisionDecided, Time: "0:05:00"})
		})
		if comments := fx.dispatch.commentsOn("SANDBOX-1"); len(comments) != 1 || !strings.Contains(comments[0].body, "- Decided: "+textDecision) {
			t.Fatalf("decisions comments = %+v, want the one Dispatch made, written over with the new decision", comments)
		}
	})
	t.Run("issue", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		lostThenChanged(t, fx, storage.FollowUpIssue, fx.items[textAccepted], textAccepted, "2026-12-30", func() {
			fx.storeNotes(t, map[string]string{textAccepted: "2027-01-15"})
		})
		if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 1 || issues[0].due != "2027-01-15" {
			t.Fatalf("issues of the accepted item = %+v, want the one Dispatch made, moved to 2027-01-15", issues)
		}
	})
	t.Run("organizer's ask", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		fx.dispatch.people = []dispatch.Person{mara, lee, omar, rosa}
		lostThenChanged(t, fx, storage.FollowUpOrganizerAsk, fx.items[textNobody], "list action items nobody", textNobody, func() {
			if _, err := fx.store.RecordItem(t.Context(), fx.meeting.ID, storage.Item{ID: fx.items[textNobody], Kind: storage.ItemAction, Text: "Book the larger review room"}); err != nil {
				t.Fatal(err)
			}
			fx.storeNotes(t, map[string]string{})
		})
		if asks := fx.dispatch.asksOf(omar.Email); len(asks) != 1 {
			t.Fatalf("asks of the organizer = %d, want the one Dispatch made", len(asks))
		}
		if w := fx.write(t, storage.FollowUpOrganizerAsk, fx.items[textNobody]); w.DispatchID == "" {
			t.Fatalf("the organizer's ask's row = %+v, want the ask's Dispatch id", w)
		}
	})
}

// TestFollowUpBeginsAgainAWriteADeletionErased fails if a deletion leaves a
// write's stored request, which holds the meeting's words, or if the write
// whose request it erased is then never made, or made under its old key with
// another request.
func TestFollowUpBeginsAgainAWriteADeletionErased(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.dispatch.loseOn, fx.dispatch.unmade = textAccepted, true
	fx.dispatch.lost = func() { fx.dispatch.down = true }
	fx.pass(t)
	first := fx.write(t, storage.FollowUpIssue, fx.items[textAccepted])
	if first.Request == "" {
		t.Fatalf("the accepted item's row before Dispatch answered = %+v, want the request it is sent as", first)
	}
	fx.deleteFromTheRecording(t)
	writes, err := fx.store.FollowUpWrites(t.Context(), fx.meeting.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range writes {
		if w.Request != "" {
			t.Fatalf("the follow-up's %s of item %d still holds its request after a deletion", w.Kind, w.ItemID)
		}
	}
	fx.storeNotes(t, map[string]string{})
	fx.dispatch.down = false
	fx.now = fx.now.Add(FollowUpEvery)
	fx.pass(t)
	if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 1 {
		t.Fatalf("issues of the accepted item after the deletion = %+v, want one", issues)
	}
	if again := fx.write(t, storage.FollowUpIssue, fx.items[textAccepted]); again.DispatchID == "" || again.IdempotencyKey == first.IdempotencyKey {
		t.Fatalf("the accepted item's row = %+v, want it made under a new key, not %s", again, first.IdempotencyKey)
	}
}

// TestFollowUpKeepsAWriteRefusedAsKeyReused fails if KEY_REUSED, which an
// exact resend never gets, is taken as Dispatch refusing the write: the row
// would be forgotten and begun again under a new key, a second write if the
// first was made. It is the follow-up's defect: logged as an error, the row
// kept and sent again.
func TestFollowUpKeepsAWriteRefusedAsKeyReused(t *testing.T) {
	fx := newFollowUpFixture(t)
	fx.dispatch.refuseCreate = &dispatch.Refusal{Status: http.StatusUnprocessableEntity, Code: "KEY_REUSED"}
	fx.pass(t)
	if !strings.Contains(fx.logs.String(), "level=ERROR") {
		t.Fatalf("logs after KEY_REUSED = %q, want an error", fx.logs.String())
	}
	if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 1 {
		t.Fatalf("issues of the accepted item once its request was sent again = %+v, want one", issues)
	}
	if w := fx.write(t, storage.FollowUpIssue, fx.items[textAccepted]); w.IdempotencyKey != fx.dispatch.refusedKey {
		t.Fatalf("the accepted item's row = %+v, want it made under the key KEY_REUSED came under, %q", w, fx.dispatch.refusedKey)
	}
}

// TestFollowUpBeginsARefusedWriteAgainUnderANewKey fails if a write Dispatch
// refused is kept because the refusal reached the unit only on a resend:
// Dispatch replays the refusal to every resend under that key, so once the
// refusal's cause is fixed the write would still never be made.
func TestFollowUpBeginsARefusedWriteAgainUnderANewKey(t *testing.T) {
	refusedThenFixed := func(t *testing.T, fx *followUpFixture, request string) {
		t.Helper()
		fx.dispatch.refuse, fx.dispatch.refuseOn = &dispatch.Refusal{Status: http.StatusBadRequest, Code: "ACTOR_KIND"}, request
		fx.dispatch.loseOn = request
		fx.dispatch.lost = func() { fx.dispatch.down = true }
		fx.pass(t)
		fx.dispatch.down = false
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
		fx.storeNotes(t, map[string]string{})
		fx.now = fx.now.Add(FollowUpEvery)
		fx.pass(t)
	}
	t.Run("issue", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		refusedThenFixed(t, fx, textAccepted)
		if issues := fx.dispatch.issuesTitled(textAccepted); len(issues) != 1 {
			t.Fatalf("issues of the accepted item once the refusal's cause was fixed = %+v, want one", issues)
		}
	})
	t.Run("organizer's ask", func(t *testing.T) {
		fx := newFollowUpFixture(t)
		refusedThenFixed(t, fx, "list action items nobody")
		if asks := fx.dispatch.asksOf(omar.Email); len(asks) != 1 || !strings.Contains(asks[0].text, textNobody) {
			t.Fatalf("asks of the organizer once the refusal's cause was fixed = %+v, want one listing the item nobody took", asks)
		}
	})
}
