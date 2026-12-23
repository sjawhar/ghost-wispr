package session

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
)

// FollowUpEvery is how often the follow-up passes. A new notes version is
// owed its follow-up within 15 minutes; a pass takes at most a minute's
// wait, replyReadBudget and two follow-ups of the meetings owed.
const FollowUpEvery = time.Minute

// replyReadBudget bounds a pass's reading of answers, Dispatch's reads and
// the model's, which comes between its follow-ups of the meetings owed: a
// slow read delays a new notes version's follow-up by this at most.
const replyReadBudget = 2 * time.Minute

// dueAskLate is how many days after an item's date its due-date ask is
// still opened, for a unit that was down on the day.
const dueAskLate = 7

// The options of an ask that asks a person to take an item: the follow-up
// files an issue naming them only when they select optionYes.
const (
	optionYes     = "Yes, it's mine"
	optionNotMine = "Not mine"
)

var takeOptions = []dispatch.AskOption{
	{Label: optionYes, Description: "Ghost Wispr files an issue naming you, with the date you write as YYYY-MM-DD, and assigns it to nobody."},
	{Label: optionNotMine, Description: "Ghost Wispr files nothing for you."},
}

var (
	issueKeyInText = regexp.MustCompile(`\b[A-Z][A-Z0-9]*-[0-9]+\b`)
	dateInText     = regexp.MustCompile(`\b[0-9]{4}-[0-9]{2}-[0-9]{2}\b`)
)

// FollowUpStore is what the follow-up reads and writes in the store
// (storage.SQLiteStore).
type FollowUpStore interface {
	MeetingsOwingFollowUp(ctx context.Context) ([]storage.Meeting, error)
	Meeting(ctx context.Context, id string) (storage.Meeting, error)
	MarkFollowedUp(ctx context.Context, meetingID string, version int, note string, at time.Time) error
	MarkFollowUpPending(ctx context.Context, meetingID string, at time.Time) error
	FollowUpItems(ctx context.Context, meetingID string) ([]storage.FollowUpItem, error)
	FollowUpWrites(ctx context.Context, meetingID string) ([]storage.FollowUpWrite, error)
	FollowUpAsksToRead(ctx context.Context) ([]storage.FollowUpWrite, error)
	BeginFollowUpWrite(ctx context.Context, w storage.FollowUpWrite, at time.Time) (storage.FollowUpWrite, error)
	BeginOrganizerAsk(ctx context.Context, rows []storage.FollowUpWrite, at time.Time) ([]storage.FollowUpWrite, error)
	AbandonFollowUpWrite(ctx context.Context, id int64) error
	FinishFollowUpWrite(ctx context.Context, id int64, dispatchID string, version int, sha256, due string, at time.Time) error
	SetFollowUpAnswer(ctx context.Context, id int64, answer string, answeredAt, at time.Time) error
	SetItemAsk(ctx context.Context, itemID int64, askID string) error
	SettleItemByAnswer(ctx context.Context, itemID int64, a *storage.ItemAcceptance) error
	AssignItem(ctx context.Context, itemID int64, generation int, owner, contact string, promise bool) error
	ClaimFollowUpFiling(ctx context.Context, itemID int64, generation int, token string, at time.Time) (bool, error)
	ReleaseFiling(ctx context.Context, itemID int64, token string) error
	MarkFiled(ctx context.Context, itemID int64, key string) error
	MarkDueAsked(ctx context.Context, itemID int64, at time.Time) error
	FiledItemsDue(ctx context.Context, from, to string) ([]storage.FollowUpItem, error)
	MeetingOpener(ctx context.Context, meetingID string) (name string, proposed bool, err error)
}

// FollowUpDispatch is what the follow-up reads and writes in Dispatch, with
// the unit's own token (dispatch.Client).
type FollowUpDispatch interface {
	People(ctx context.Context, query string) ([]dispatch.Person, error)
	Issue(ctx context.Context, key string) (*dispatch.Issue, error)
	CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error)
	UpdateIssue(ctx context.Context, key string, u dispatch.IssueUpdate) error
	Comment(ctx context.Context, key, body string) (dispatch.Created, error)
	EditComment(ctx context.Context, id, body string) error
	OpenAsk(ctx context.Context, key string, ask dispatch.NewAsk) (dispatch.Created, error)
	Ask(ctx context.Context, id string) (dispatch.AskReply, error)
}

// OrganizerReplyReader reads an organizer's free-text reply into who takes
// each listed item, and by when (summary.Summarizer).
type OrganizerReplyReader interface {
	ReadOrganizerReply(ctx context.Context, r *summary.OrganizerReply) ([]summary.Assignment, error)
}

// FollowUp follows up the action items of each meeting's notes that nobody
// filed in the meeting, one Pass at a time: it files each item whose Theorem
// taker said yes, asks each named taker (the owner, or the Theorem contact
// of an owner outside Theorem) whether the item is theirs and by when, asks
// the meeting's organizer about the items nobody at Theorem took, comments
// on each issue the meeting decided something about, and on an item's due
// date asks whether it is done. A filed issue records a commitment: it is
// assigned to nobody and routed to no agent. Each write is stored with its
// request before it is sent and sent again only as that request, under its
// idempotency key, so neither a lost answer nor a new notes version makes a
// write twice.
type FollowUp struct {
	Store FollowUpStore
	// Dispatch writes with the unit's token; nil while the unit cannot
	// write to Dispatch, when the follow-up waits.
	Dispatch func() FollowUpDispatch
	// Replies reads an organizer's reply; nil while no model can, when the
	// reply waits for one.
	Replies func() OrganizerReplyReader
	// HomeIssue is the issue a meeting that names none has its items filed
	// under and its asks opened on (meetings.follow_up_issue); "" for none.
	HomeIssue func() string
	// Zone is the office's time zone (meetings.time_zone), which dates the
	// meeting in each text and tells which day an item is due; nil is UTC.
	Zone      func() *time.Location
	PublicURL string
	Logger    *slog.Logger
	Now       func() time.Time
	// answersFrom is the ask the next pass reads first: the first one the
	// last pass did not reach (readAnswers).
	answersFrom string
}

func (f *FollowUp) zone() *time.Location {
	if f.Zone == nil {
		return nil
	}
	return f.Zone()
}

func (f *FollowUp) inZone(t time.Time) time.Time {
	if zone := f.zone(); zone != nil {
		return t.In(zone)
	}
	return t.UTC()
}

func (f *FollowUp) logger() *slog.Logger {
	if f.Logger == nil {
		return slog.Default()
	}
	return f.Logger
}

// Pass follows up each meeting with a new notes version, or that an answer
// changed, before it reads the answers to the follow-up's asks, so a slow
// model reading a reply never holds back a new version; then it follows up
// the meetings the answers changed, and opens the asks of the items due. A
// write that fails for want of Dispatch is tried again at the next pass;
// nothing it logs holds the meeting's words.
func (f *FollowUp) Pass(ctx context.Context) {
	d := f.Dispatch()
	if d == nil {
		return
	}
	run := &followUpRun{f: f, d: d, ctx: ctx, people: map[string][]dispatch.Person{}}
	run.followOwing()
	run.readAnswers()
	run.followOwing()
	run.askDone()
}

// followUpRun is one pass: its Dispatch client, and the people its lookups
// found, by the name looked up.
type followUpRun struct {
	f      *FollowUp
	d      FollowUpDispatch
	ctx    context.Context
	people map[string][]dispatch.Person
}

func (r *followUpRun) followOwing() {
	owing, err := r.f.Store.MeetingsOwingFollowUp(r.ctx)
	if err != nil {
		r.f.logger().Warn("listing the meetings owing a follow-up failed", "operation", "meeting_follow_up", "error", err)
		return
	}
	for i := range owing {
		if r.ctx.Err() != nil {
			return
		}
		r.followMeeting(&owing[i])
	}
}

// person is the one Dispatch person name names, matched as the voice's
// ask_person matches (dispatch.Client.People), and how many matched. A
// lookup that fails is an error, so the caller tries again.
func (r *followUpRun) person(name string) (p dispatch.Person, matches int, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return dispatch.Person{}, 0, nil
	}
	key := strings.ToLower(name)
	found, ok := r.people[key]
	if !ok {
		if found, err = r.d.People(r.ctx, name); err != nil {
			return dispatch.Person{}, 0, err
		}
		if strings.Contains(name, "@") {
			found = slices.DeleteFunc(found, func(p dispatch.Person) bool { return !strings.EqualFold(p.Email, name) })
		}
		r.people[key] = found
	}
	if len(found) != 1 || !strings.Contains(found[0].Email, "@") {
		return dispatch.Person{}, len(found), nil
	}
	return found[0], 1, nil
}

// transient reports whether err is one a later pass can get past: no answer
// from Dispatch, no Envoy session to write as, a stop, or Dispatch failing
// rather than refusing.
func transient(err error) bool {
	var refusal *dispatch.Refusal
	var apiErr *dispatch.APIError
	switch {
	case errors.Is(err, dispatch.ErrUnreachable), errors.Is(err, dispatch.ErrNoActor), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return true
	case errors.As(err, &refusal):
		return refusal.Status >= http.StatusInternalServerError || refusal.Status == http.StatusTooManyRequests
	case errors.As(err, &apiErr):
		return apiErr.Status >= http.StatusInternalServerError || apiErr.Status == http.StatusTooManyRequests
	}
	return false
}

func contentSHA256(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

func validDue(due string) string {
	due = strings.TrimSpace(due)
	if _, err := time.Parse(time.DateOnly, due); err != nil {
		return ""
	}
	return due
}

func firstDate(text string) string {
	for _, match := range dateInText.FindAllString(text, -1) {
		if due := validDue(match); due != "" {
			return due
		}
	}
	return ""
}

func issueKeysIn(text string) []string {
	var keys []string
	for _, key := range issueKeyInText.FindAllString(text, -1) {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

type writeKey struct {
	item                        int64
	kind, target, askedOf, role string
}

func keyOf(w *storage.FollowUpWrite) writeKey {
	return writeKey{w.ItemID, w.Kind, w.Target, strings.ToLower(w.AskedOf), w.Role}
}

// taker is the Theorem person who would take an item: its owner, or the
// Theorem contact of an owner outside Theorem.
type taker struct {
	person dispatch.Person
	role   string
}

type meetingFollowUp struct {
	r      *followUpRun
	m      *storage.Meeting
	items  []storage.FollowUpItem
	writes map[writeKey]*storage.FollowUpWrite
	// home is the issue the meeting's items are filed under and its asks
	// opened on: its first issue, else HomeIssue; "" for none.
	home string
	// notes says why the follow-up wrote nothing it would otherwise have
	// written; retry that a write failed for want of Dispatch.
	notes []string
	retry bool
}

func (mf *meetingFollowUp) date() string { return storage.MeetingDay(mf.m.StartAt, mf.r.f.zone()) }

func (mf *meetingFollowUp) link() string {
	return strings.TrimRight(mf.r.f.PublicURL, "/") + "/api/meetings/" + url.PathEscape(mf.m.ID)
}

func (mf *meetingFollowUp) finish(body string) string {
	return body + "\n\nThe meeting's notes: " + mf.link() + "\n\nwritten by Ghost Wispr from the meeting of " + mf.date()
}

func (mf *meetingFollowUp) note(format string, args ...any) {
	mf.notes = append(mf.notes, fmt.Sprintf(format, args...))
}

// failed has the meeting followed up again for a failure a later pass can
// get past, and notes a refusal.
func (mf *meetingFollowUp) failed(what string, item int64, err error) {
	mf.r.f.logger().Warn("a follow-up write failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", item, "write", what, "error", err)
	if err == nil || transient(err) {
		mf.retry = true
		return
	}
	mf.note("item %d: Dispatch refused the %s (%v)", item, what, err)
}

func (mf *meetingFollowUp) logWrite(kind string, item int64, link string) {
	mf.r.f.logger().Info("wrote a follow-up", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", item, "kind", kind, "link", link)
}

// followUpRequest is a follow-up write as it is sent to Dispatch: an issue
// to create (Create), or a comment (Body) or an ask (Ask) on issue Issue.
type followUpRequest struct {
	Create *dispatch.NewIssue `json:"create,omitempty"`
	Issue  string             `json:"issue,omitempty"`
	Body   string             `json:"body,omitempty"`
	Ask    *dispatch.NewAsk   `json:"ask,omitempty"`
}

// storedRequest is the request write w stored; ok is false when it holds
// none, as when a new generation of the meeting erased it.
func storedRequest(w *storage.FollowUpWrite) (req followUpRequest, ok bool) {
	if w.Request == "" || json.Unmarshal([]byte(w.Request), &req) != nil {
		return followUpRequest{}, false
	}
	return req, true
}

// sendRequest sends req under idempotency key key, for the write kind of
// item, and returns the id of what Dispatch made, an issue's key or a
// comment's or an ask's id, and its link; err says why no id came.
func (mf *meetingFollowUp) sendRequest(key string, req *followUpRequest, kind string, item int64) (id, link string, err error) {
	ctx := dispatch.WithIdempotencyKey(mf.r.ctx, key)
	var created dispatch.Created
	switch {
	case req.Create != nil:
		created, err = mf.r.d.CreateIssue(ctx, *req.Create)
		id = created.Key
	case req.Ask != nil:
		created, err = mf.r.d.OpenAsk(ctx, req.Issue, *req.Ask)
		id = created.ID
	default:
		created, err = mf.r.d.Comment(ctx, req.Issue, req.Body)
		id = created.ID
	}
	switch {
	case id == "" && err == nil:
		return "", "", errors.New("dispatch: the write's answer names nothing it made")
	case id == "":
		return "", "", err
	case err != nil:
		mf.r.f.logger().Warn("Dispatch made the write but did not confirm all of it", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", item, "kind", kind, "link", created.Link, "error", err)
	}
	return id, created.Link, nil
}

// send makes write w, sent as req, in Dispatch once. It stores w with req
// before sending, or takes the row begun already, and sends the request that
// row stored under the row's idempotency key, unless Dispatch made it
// already. It returns the row, and nil once Dispatch holds the write and the
// row records it; else why not, Dispatch's error included. A row recorded
// from a resend keeps the text and date its stored request held, for the
// caller to write the newest over.
func (mf *meetingFollowUp) send(w *storage.FollowUpWrite, req *followUpRequest) (*storage.FollowUpWrite, error) {
	f := mf.r.f
	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	w.MeetingID, w.NotesVersion, w.Request = mf.m.ID, mf.m.NotesVersion, string(encoded)
	begun, err := mf.begin(w)
	if err != nil || begun.DispatchID != "" {
		return begun, err
	}
	stored, _ := storedRequest(begun)
	id, link, err := mf.sendRequest(begun.IdempotencyKey, &stored, w.Kind, w.ItemID)
	if err != nil {
		mf.notMade(w.Kind, w.ItemID, err, begun)
		return begun, err
	}
	if err := f.Store.FinishFollowUpWrite(mf.r.ctx, begun.ID, id, begun.NotesVersion, begun.ContentSHA256, begun.Due, f.Now()); err != nil {
		f.logger().Error("recording a follow-up write Dispatch made failed; the next pass sends it again under its key", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", w.ItemID, "kind", w.Kind, "link", link, "error", err)
		mf.retry = true
		return begun, err
	}
	begun.DispatchID, begun.Request = id, ""
	mf.logWrite(w.Kind, w.ItemID, link)
	return begun, nil
}

// begin records w before it is sent (BeginFollowUpWrite), or takes the row
// begun already. A row begun before whose request a new generation erased
// cannot be sent again as it was: it is forgotten, and w begun in its place
// under a new key.
func (mf *meetingFollowUp) begin(w *storage.FollowUpWrite) (*storage.FollowUpWrite, error) {
	f := mf.r.f
	begun, err := f.Store.BeginFollowUpWrite(mf.r.ctx, *w, f.Now())
	if _, stored := storedRequest(&begun); err == nil && begun.DispatchID == "" && !stored {
		if err = f.Store.AbandonFollowUpWrite(mf.r.ctx, begun.ID); err == nil {
			begun, err = f.Store.BeginFollowUpWrite(mf.r.ctx, *w, f.Now())
		}
	}
	if err != nil {
		f.logger().Warn("recording a follow-up write before it is sent failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", w.ItemID, "kind", w.Kind, "error", err)
		mf.retry = true
		return nil, err
	}
	mf.writes[keyOf(&begun)] = &begun
	return &begun, nil
}

// notMade handles rows, the rows of one write Dispatch did not make, for
// err. A refusal, whether Dispatch answered the first send with it or
// replayed it to a resend, means nothing was written: the rows are
// forgotten, so the write is begun again under a new key when it is owed
// again. The follow-up resends only the request it stored, which KEY_REUSED
// never answers, so KEY_REUSED is the follow-up's own defect: the rows are
// kept, and sent again at the next pass.
func (mf *meetingFollowUp) notMade(kind string, item int64, err error, rows ...*storage.FollowUpWrite) {
	var refusal *dispatch.Refusal
	switch {
	case errors.As(err, &refusal) && refusal.Code == "KEY_REUSED":
		mf.r.f.logger().Error("Dispatch refused a follow-up write sent again under its key as a changed request", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", item, "write", kind, "error", err)
		mf.retry = true
		return
	case errors.Is(err, dispatch.ErrParentRefused) || (errors.As(err, &refusal) && !transient(err)):
		for _, w := range rows {
			mf.abandon(w)
		}
	}
	mf.failed(kind, item, err)
}

func (mf *meetingFollowUp) abandon(w *storage.FollowUpWrite) {
	if err := mf.r.f.Store.AbandonFollowUpWrite(mf.r.ctx, w.ID); err != nil {
		mf.r.f.logger().Warn("forgetting a follow-up write Dispatch did not make failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", w.ItemID, "kind", w.Kind, "error", err)
		return
	}
	delete(mf.writes, keyOf(w))
}

func (mf *meetingFollowUp) rewrite(w *storage.FollowUpWrite, sha256, due, link string) {
	f := mf.r.f
	if err := f.Store.FinishFollowUpWrite(mf.r.ctx, w.ID, w.DispatchID, mf.m.NotesVersion, sha256, due, f.Now()); err != nil {
		f.logger().Warn("recording a follow-up write's update failed; the next pass writes it again", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", w.ItemID, "kind", w.Kind, "error", err)
		mf.retry = true
		return
	}
	w.ContentSHA256, w.Due = sha256, due
	mf.logWrite(w.Kind, w.ItemID, link)
}

func (r *followUpRun) load(m *storage.Meeting) (*meetingFollowUp, error) {
	mf := &meetingFollowUp{r: r, m: m, writes: map[writeKey]*storage.FollowUpWrite{}}
	if len(m.Issues) > 0 {
		mf.home = m.Issues[0].Key
	} else if r.f.HomeIssue != nil {
		mf.home = strings.TrimSpace(r.f.HomeIssue())
	}
	var err error
	if mf.items, err = r.f.Store.FollowUpItems(r.ctx, m.ID); err != nil {
		return nil, err
	}
	writes, err := r.f.Store.FollowUpWrites(r.ctx, m.ID)
	if err != nil {
		return nil, err
	}
	for i := range writes {
		mf.writes[keyOf(&writes[i])] = &writes[i]
	}
	return mf, nil
}

// loadMeeting reads meeting id and loads its follow-up; sql.ErrNoRows when
// the meeting is gone.
func (r *followUpRun) loadMeeting(id string) (*meetingFollowUp, error) {
	m, err := r.f.Store.Meeting(r.ctx, id)
	if err != nil {
		return nil, err
	}
	return r.load(&m)
}

// item is item id of the meeting's current notes, nil when the current notes
// do not hold it: gone, or kept from an older version only because it was
// settled or filed then.
func (mf *meetingFollowUp) item(id int64) *storage.FollowUpItem {
	for i := range mf.items {
		if mf.items[i].ID == id && mf.items[i].Generation == mf.m.Generation {
			return &mf.items[i]
		}
	}
	return nil
}

func (r *followUpRun) followMeeting(m *storage.Meeting) {
	f := r.f
	notes, err := storage.ParseNotes(m.NotesJSON)
	if err != nil {
		f.logger().Warn("reading a meeting's notes failed", "operation", "meeting_follow_up", "meeting_id", m.ID, "error", err)
		return
	}
	mf, err := r.load(m)
	if err != nil {
		f.logger().Warn("reading a meeting's items and follow-up writes failed", "operation", "meeting_follow_up", "meeting_id", m.ID, "error", err)
		return
	}
	if notes == nil {
		mf.note("the notes are empty")
		mf.done()
		return
	}
	if mf.home == "" {
		mf.note("the meeting names no issue and meetings.follow_up_issue is not set: no item is filed or asked about")
	}
	var unowned []*storage.FollowUpItem
	for i := range mf.items {
		it := &mf.items[i]
		if it.Kind != storage.ItemAction || it.Generation != m.Generation || r.ctx.Err() != nil {
			continue
		}
		if it.FiledKey != "" {
			mf.updateFiled(it)
			continue
		}
		ready, err := mf.readyToFile(it)
		if err != nil {
			mf.failed("people lookup", it.ID, err)
			continue
		}
		if ready {
			mf.file(it)
			continue
		}
		if mf.home != "" && !mf.askTaker(it) && !mf.onOrganizerAsk(it.ID) {
			unowned = append(unowned, it)
		}
	}
	if mf.home != "" {
		mf.askOrganizer(unowned)
	}
	mf.commentDecisions(notes)
	mf.done()
}

func (mf *meetingFollowUp) done() {
	f := mf.r.f
	if mf.retry || mf.r.ctx.Err() != nil {
		return
	}
	note := strings.Join(mf.notes, "; ")
	if err := f.Store.MarkFollowedUp(mf.r.ctx, mf.m.ID, mf.m.NotesVersion, note, f.Now()); err != nil {
		f.logger().Warn("recording a meeting's follow-up failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "error", err)
		return
	}
	f.logger().Info("followed up a meeting's notes", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "notes_version", mf.m.NotesVersion, "note", note)
}

func isTakeAsk(kind string) bool {
	return kind == storage.FollowUpOwnerAsk || kind == storage.FollowUpDateAsk
}

// yesFrom is the person who said yes to item id in answer to one of the
// follow-up's asks, "" when none did.
func (mf *meetingFollowUp) yesFrom(id int64) string {
	for key, w := range mf.writes {
		if key.item == id && w.Answer == storage.AnswerYes && (isTakeAsk(w.Kind) || w.Kind == storage.FollowUpOrganizerAsk) {
			return w.AskedOf
		}
	}
	return ""
}

// declined reports whether person email answered "Not mine" about item id,
// in an answer other than the one of write skip's (a replaced answer).
func (mf *meetingFollowUp) declined(id int64, email string, skip int64) bool {
	for key, w := range mf.writes {
		if key.item == id && strings.EqualFold(key.askedOf, email) && isTakeAsk(key.kind) && w.ID != skip && w.Answer == storage.AnswerNotMine {
			return true
		}
	}
	return false
}

// takerOf is the Theorem person who would take item it: its owner, when one
// Dispatch person has that name and has not answered "Not mine", else its
// Theorem contact likewise; ok is false for none. An answer of write skip
// is left out, as its replacement is being read.
func (mf *meetingFollowUp) takerOf(it *storage.FollowUpItem, skip int64) (t taker, ok bool, err error) {
	owner, matches, err := mf.r.person(it.Owner)
	if err != nil {
		return taker{}, false, err
	}
	if matches == 1 && !mf.declined(it.ID, owner.Email, skip) {
		return taker{owner, storage.RoleOwner}, true, nil
	}
	contact, matches, err := mf.r.person(it.Contact)
	if err != nil {
		return taker{}, false, err
	}
	if matches == 1 && !mf.declined(it.ID, contact.Email, skip) {
		return taker{contact, storage.RoleContact}, true, nil
	}
	return taker{}, false, nil
}

// outside reports whether item it's owner is outside Theorem: named, with no
// Dispatch person of that name.
func (mf *meetingFollowUp) outside(it *storage.FollowUpItem) (bool, error) {
	if it.Owner == "" {
		return false, nil
	}
	_, matches, err := mf.r.person(it.Owner)
	return matches == 0, err
}

// readyToFile reports whether item it is to be filed: settled, and, for an
// owner outside Theorem, taken by a Theorem person in answer to an ask,
// since an outside person's yes commits nobody at Theorem.
func (mf *meetingFollowUp) readyToFile(it *storage.FollowUpItem) (bool, error) {
	if it.SettledAt == nil {
		return false, nil
	}
	outside, err := mf.outside(it)
	if err != nil || !outside {
		return !outside, err
	}
	return mf.yesFrom(it.ID) != "", nil
}

// ownerLines name a settled item's owner, or for an owner outside Theorem,
// the Theorem person who took it.
func (mf *meetingFollowUp) ownerLines(it *storage.FollowUpItem) (string, error) {
	outside, err := mf.outside(it)
	if err != nil {
		return "", err
	}
	if outside {
		return fmt.Sprintf("Promised by %s, outside Theorem; %s, who deals with them, said yes to tracking it in answer to Ghost Wispr's ask.", it.Owner, it.Contact), nil
	}
	how := "in the meeting"
	if mf.yesFrom(it.ID) != "" {
		how = "in answer to Ghost Wispr's ask"
	}
	return fmt.Sprintf("Owner: %s, who said yes to it %s.", it.Owner, how), nil
}

func (mf *meetingFollowUp) claimToken() string { return "follow-up:" + mf.m.ID }

// file files item it: a comment on the issue its text names, which already
// tracks it, else an issue under the meeting's home issue. It claims the item
// first, so the voice's filing on request and the follow-up never both file
// it.
func (mf *meetingFollowUp) file(it *storage.FollowUpItem) {
	f := mf.r.f
	tracked := issueKeysIn(it.Text)
	if len(tracked) == 0 && mf.home == "" {
		return
	}
	claimed, err := f.Store.ClaimFollowUpFiling(mf.r.ctx, it.ID, mf.m.Generation, mf.claimToken(), f.Now())
	if err != nil {
		f.logger().Warn("claiming an item for filing failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", it.ID, "error", err)
		mf.retry = true
		return
	}
	if !claimed {
		mf.retry = true
		return
	}
	if len(tracked) > 0 {
		mf.commentTracked(it, tracked[0])
		return
	}
	owner, err := mf.ownerLines(it)
	if err != nil {
		mf.failed("people lookup", it.ID, err)
		return
	}
	project, _, _ := strings.Cut(mf.home, "-")
	body := mf.finish(fmt.Sprintf("Action item from the meeting of %s: %s\n\n%s\nIts date is this issue's due date.\n\nThis issue records a commitment its owner made. It is assigned to nobody and asks no agent to start the work.", mf.date(), it.Text, owner))
	due := validDue(it.Due)
	w, err := mf.send(&storage.FollowUpWrite{ItemID: it.ID, Kind: storage.FollowUpIssue, Target: mf.home, ContentSHA256: contentSHA256(it.Text), Due: due},
		&followUpRequest{Create: &dispatch.NewIssue{Project: project, Parent: mf.home, Title: it.Text, Body: body, DueDate: due}})
	var refusal *dispatch.Refusal
	switch {
	case err == nil:
		mf.markFiled(it, w.DispatchID)
	case errors.As(err, &refusal) && refusal.Code == "POSSIBLE_DUPLICATE" && len(refusal.Candidates) > 0:
		mf.commentTracked(it, refusal.Candidates[0])
	case !mf.retry:
		if err := f.Store.ReleaseFiling(mf.r.ctx, it.ID, mf.claimToken()); err != nil {
			f.logger().Warn("releasing an item's filing claim failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", it.ID, "error", err)
		}
	}
}

// markFiled records item it filed as key, then writes the item's newest text
// and date over a write recorded from a resend, which holds the first.
func (mf *meetingFollowUp) markFiled(it *storage.FollowUpItem, key string) {
	if err := mf.r.f.Store.MarkFiled(mf.r.ctx, it.ID, key); err != nil {
		mf.r.f.logger().Error("recording a filed item failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", it.ID, "key", key, "error", err)
		mf.retry = true
		return
	}
	it.FiledKey = key
	mf.updateFiled(it)
}

func (mf *meetingFollowUp) trackedBody(it *storage.FollowUpItem) (string, error) {
	owner, err := mf.ownerLines(it)
	if err != nil {
		return "", err
	}
	return mf.finish(fmt.Sprintf("From the meeting of %s, an action item this issue tracks: %s\n\n%s\nDue: %s.", mf.date(), it.Text, owner, it.Due)), nil
}

func (mf *meetingFollowUp) commentTracked(it *storage.FollowUpItem, key string) {
	body, err := mf.trackedBody(it)
	if err != nil {
		mf.failed("people lookup", it.ID, err)
		return
	}
	if _, err := mf.send(&storage.FollowUpWrite{ItemID: it.ID, Kind: storage.FollowUpItemComment, Target: key, ContentSHA256: contentSHA256(body), Due: validDue(it.Due)},
		&followUpRequest{Issue: key, Body: body}); err == nil {
		mf.markFiled(it, key)
	}
}

func (mf *meetingFollowUp) writeFor(id int64, kind string) (*storage.FollowUpWrite, bool) {
	for key, w := range mf.writes {
		if key.item == id && key.kind == kind {
			return w, true
		}
	}
	return nil, false
}

// updateFiled writes a filed item's new text or date over what the
// follow-up wrote for it: the issue's title and due date, or its comment on
// the issue that tracks it. An item filed by request in the meeting is the
// voice's write, not the follow-up's.
func (mf *meetingFollowUp) updateFiled(it *storage.FollowUpItem) {
	if w, ok := mf.writeFor(it.ID, storage.FollowUpIssue); ok && w.DispatchID == it.FiledKey {
		var u dispatch.IssueUpdate
		if contentSHA256(it.Text) != w.ContentSHA256 {
			u.Title = it.Text
		}
		due := w.Due
		if d := validDue(it.Due); d != "" && d != w.Due {
			u.DueDate, due = d, d
		}
		if u == (dispatch.IssueUpdate{}) {
			return
		}
		if err := mf.r.d.UpdateIssue(mf.r.ctx, w.DispatchID, u); err != nil {
			mf.failed("update of its issue", it.ID, err)
			return
		}
		mf.rewrite(w, contentSHA256(it.Text), due, "dispatch://"+w.DispatchID)
		return
	}
	if w, ok := mf.writes[writeKey{it.ID, storage.FollowUpItemComment, it.FiledKey, "", ""}]; ok && w.DispatchID != "" {
		body, err := mf.trackedBody(it)
		if err != nil {
			mf.failed("people lookup", it.ID, err)
			return
		}
		if contentSHA256(body) == w.ContentSHA256 {
			return
		}
		if err := mf.r.d.EditComment(mf.r.ctx, w.DispatchID, body); err != nil {
			mf.failed("edit of its comment", it.ID, err)
			return
		}
		mf.rewrite(w, contentSHA256(body), validDue(it.Due), "dispatch://"+w.Target+"/comment/"+w.DispatchID)
	}
}

// takeAsks are the follow-up's asks of person email, as role, about item id:
// the first ask and the one more for the date.
func (mf *meetingFollowUp) takeAsks(id int64, email, role string) (first, again storage.FollowUpWrite, asked, askedAgain bool) {
	for key, w := range mf.writes {
		if key.item != id || key.role != role || !strings.EqualFold(key.askedOf, email) {
			continue
		}
		switch key.kind {
		case storage.FollowUpOwnerAsk:
			first, asked = *w, true
		case storage.FollowUpDateAsk:
			again, askedAgain = *w, true
		}
	}
	return first, again, asked, askedAgain
}

// askTaker asks item it's taker (takerOf) whether it is theirs, and by when,
// and asks once more for the date after an unclear first answer. It reports
// false when the item has no taker, for the organizer's ask.
func (mf *meetingFollowUp) askTaker(it *storage.FollowUpItem) bool {
	t, ok, err := mf.takerOf(it, 0)
	if err != nil {
		mf.failed("people lookup", it.ID, err)
		return true
	}
	if !ok {
		return false
	}
	first, again, asked, askedAgain := mf.takeAsks(it.ID, t.person.Email, t.role)
	switch {
	case !asked || first.DispatchID == "":
		question := fmt.Sprintf("Ghost Wispr's notes of the meeting of %s list an action item for you: %s\n\nIs it yours, and by when?", mf.date(), it.Text)
		if t.role == storage.RoleContact {
			question = fmt.Sprintf("Ghost Wispr's notes of the meeting of %s name you to take an action item %s did not take: %s\n\nWill you track it, and by when?", mf.date(), it.Owner, it.Text)
			if outside, err := mf.outside(it); err != nil {
				mf.failed("people lookup", it.ID, err)
				return true
			} else if outside {
				question = fmt.Sprintf("Ghost Wispr's notes of the meeting of %s list a promise from %s, outside Theorem, and name you as the Theorem person who deals with them: %s\n\nWill you track it, and by when?", mf.date(), it.Owner, it.Text)
			}
		}
		mf.openTakeAsk(it, t, storage.FollowUpOwnerAsk, question)
	case first.Answer == storage.AnswerUnclear && (!askedAgain || again.DispatchID == ""):
		mf.openTakeAsk(it, t, storage.FollowUpDateAsk,
			fmt.Sprintf("Ghost Wispr could not read a date in your answer about an action item from the meeting of %s: %s\n\nBy when?", mf.date(), it.Text))
	}
	return true
}

func (mf *meetingFollowUp) openTakeAsk(it *storage.FollowUpItem, t taker, kind, question string) {
	text := mf.finish(question + " Choose \"" + optionYes + "\" and write the date in your answer as YYYY-MM-DD, or choose \"" + optionNotMine + "\". Ghost Wispr files an issue naming you only on your yes, and assigns it to nobody.")
	w, err := mf.send(&storage.FollowUpWrite{ItemID: it.ID, Kind: kind, Target: mf.home, AskedOf: t.person.Email, Role: t.role, ContentSHA256: contentSHA256(text)},
		&followUpRequest{Issue: mf.home, Ask: &dispatch.NewAsk{Text: text, AskedOf: t.person.Email, Options: takeOptions}})
	if err == nil {
		mf.setItemAsk(it.ID, w.DispatchID)
	}
}

func (mf *meetingFollowUp) setItemAsk(item int64, askID string) {
	if err := mf.r.f.Store.SetItemAsk(mf.r.ctx, item, askID); err != nil {
		mf.r.f.logger().Warn("recording an item's ask failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", item, "error", err)
	}
}

// onOrganizerAsk reports whether item id is on an ask to the organizer
// already: the organizer is asked about an item once.
func (mf *meetingFollowUp) onOrganizerAsk(id int64) bool {
	_, ok := mf.writeFor(id, storage.FollowUpOrganizerAsk)
	return ok
}

// organizer is the meeting's organizer as one Dispatch person, or why
// there is none: for an office meeting, the voice whose "Wispr" opened it,
// by its confirmed or proposed name; a calendar event's organizer is not
// stored on the unit.
func (mf *meetingFollowUp) organizer() (dispatch.Person, string, error) {
	if mf.m.EventID != "" {
		return dispatch.Person{}, "the unit does not keep a calendar event's organizer", nil
	}
	name, _, err := mf.r.f.Store.MeetingOpener(mf.r.ctx, mf.m.ID)
	if err != nil {
		return dispatch.Person{}, "", err
	}
	if name == "" {
		return dispatch.Person{}, "the voice that opened the meeting has no name", nil
	}
	p, matches, err := mf.r.person(name)
	if err != nil {
		return dispatch.Person{}, "", err
	}
	if matches != 1 {
		return dispatch.Person{}, fmt.Sprintf("the name of the voice that opened the meeting matches %d Dispatch people", matches), nil
	}
	return p, "", nil
}

// organizerAsks groups the meeting's organizer asks by idempotency key, each
// listing its rows in their order in the ask.
func (mf *meetingFollowUp) organizerAsks() map[string][]storage.FollowUpWrite {
	asks := map[string][]storage.FollowUpWrite{}
	for _, w := range mf.writes {
		if w.Kind == storage.FollowUpOrganizerAsk {
			asks[w.IdempotencyKey] = append(asks[w.IdempotencyKey], *w)
		}
	}
	for key := range asks {
		sort.Slice(asks[key], func(i, j int) bool { return asks[key][i].Ordinal < asks[key][j].Ordinal })
	}
	return asks
}

// askOrganizer finishes each organizer ask Dispatch made whose rows are not
// all recorded, sends again each whose answer Dispatch lost, and opens one
// ask to the organizer listing unowned, the items nobody at Theorem took
// that no ask has listed yet.
func (mf *meetingFollowUp) askOrganizer(unowned []*storage.FollowUpItem) {
	for _, rows := range mf.organizerAsks() {
		made, unfinished := "", false
		for i := range rows {
			if rows[i].DispatchID != "" {
				made = rows[i].DispatchID
			} else {
				unfinished = true
			}
		}
		switch {
		case !unfinished:
		case made != "":
			mf.finishOrganizerAsk(rows, made, "dispatch://"+mf.home)
		default:
			mf.sendOrganizerAsk(rows)
		}
	}
	if len(unowned) == 0 {
		return
	}
	ids := make([]string, len(unowned))
	for i, it := range unowned {
		ids[i] = fmt.Sprint(it.ID)
	}
	org, why, err := mf.organizer()
	if err != nil {
		mf.failed("organizer lookup", 0, err)
		return
	}
	if why != "" {
		mf.note("items %s, which nobody at Theorem took, have no ask: %s", strings.Join(ids, ", "), why)
		return
	}
	mf.openOrganizerAsk(unowned, org)
}

// openOrganizerAsk asks the organizer org about items, numbered in their
// order: its rows, one per item, are recorded with its request before it is
// sent.
func (mf *meetingFollowUp) openOrganizerAsk(items []*storage.FollowUpItem, org dispatch.Person) {
	f := mf.r.f
	var list strings.Builder
	for i, it := range items {
		fmt.Fprintf(&list, "\n%d. %s", i+1, it.Text)
		if it.Owner == "" {
			continue
		}
		outside, err := mf.outside(it)
		if err != nil {
			mf.failed("people lookup", it.ID, err)
			return
		}
		if outside {
			fmt.Fprintf(&list, " (promised by %s, outside Theorem)", it.Owner)
		} else {
			fmt.Fprintf(&list, " (named owner: %s, who did not take it)", it.Owner)
		}
	}
	text := mf.finish(fmt.Sprintf("Ghost Wispr's notes of the meeting of %s list action items nobody at Theorem has taken:\n%s\n\nWho at Theorem takes each, and by when? Answer with each item's number, the person, and the date as YYYY-MM-DD. Ghost Wispr then asks that person, and files an issue only on their yes; an item you take yourself, with a date, is filed for you.", mf.date(), list.String()))
	request, err := json.Marshal(&followUpRequest{Issue: mf.home, Ask: &dispatch.NewAsk{Text: text, AskedOf: org.Email}})
	if err != nil {
		f.logger().Warn("encoding the organizer's ask failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "error", err)
		mf.retry = true
		return
	}
	key, sum := uuid.NewString(), contentSHA256(text)
	rows := make([]storage.FollowUpWrite, len(items))
	for i, it := range items {
		rows[i] = storage.FollowUpWrite{MeetingID: mf.m.ID, ItemID: it.ID, Target: mf.home, AskedOf: org.Email, Ordinal: i + 1,
			IdempotencyKey: key, Request: string(request), NotesVersion: mf.m.NotesVersion, ContentSHA256: sum}
	}
	begun, err := f.Store.BeginOrganizerAsk(mf.r.ctx, rows, f.Now())
	if err != nil {
		f.logger().Warn("recording the organizer's ask before it is sent failed", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "error", err)
		mf.retry = true
		return
	}
	for i := range begun {
		mf.writes[keyOf(&begun[i])] = &begun[i]
	}
	mf.sendOrganizerAsk(begun)
}

// sendOrganizerAsk sends the organizer's ask whose rows, none recorded as
// made, are rows: the request they stored, under their key. Rows whose
// request a new generation erased are forgotten, and their items listed on a
// new ask at the next pass.
func (mf *meetingFollowUp) sendOrganizerAsk(rows []storage.FollowUpWrite) {
	each := make([]*storage.FollowUpWrite, len(rows))
	for i := range rows {
		each[i] = &rows[i]
	}
	req, ok := storedRequest(&rows[0])
	if !ok {
		for _, w := range each {
			mf.abandon(w)
		}
		mf.retry = true
		return
	}
	id, link, err := mf.sendRequest(rows[0].IdempotencyKey, &req, storage.FollowUpOrganizerAsk, 0)
	if err != nil {
		mf.notMade(storage.FollowUpOrganizerAsk, 0, err, each...)
		return
	}
	mf.finishOrganizerAsk(rows, id, link)
}

// finishOrganizerAsk records ask id, which Dispatch made, as the ask of each
// row of rows not recorded yet.
func (mf *meetingFollowUp) finishOrganizerAsk(rows []storage.FollowUpWrite, id, link string) {
	f := mf.r.f
	for i := range rows {
		w := mf.writes[keyOf(&rows[i])]
		if w == nil || w.DispatchID != "" {
			continue
		}
		if err := f.Store.FinishFollowUpWrite(mf.r.ctx, w.ID, id, w.NotesVersion, w.ContentSHA256, "", f.Now()); err != nil {
			f.logger().Error("recording the organizer's ask failed; the next pass records it again", "operation", "meeting_follow_up", "meeting_id", mf.m.ID, "item", w.ItemID, "error", err)
			mf.retry = true
			continue
		}
		w.DispatchID = id
		mf.setItemAsk(w.ItemID, id)
	}
	mf.logWrite(storage.FollowUpOrganizerAsk, 0, link)
}

// commentDecisions comments on each issue a decision of notes names, with
// the decisions about it as the notes write them: one comment per issue,
// edited when a new version changes them, or when the comment Dispatch made
// is the first text, recorded from a resend.
func (mf *meetingFollowUp) commentDecisions(notes *storage.Notes) {
	var keys []string
	byKey := map[string][]string{}
	for _, d := range notes.Decisions {
		for _, key := range issueKeysIn(d.Text) {
			if _, ok := byKey[key]; !ok {
				keys = append(keys, key)
			}
			byKey[key] = append(byKey[key], "- "+capitalized(d.Status)+": "+strings.TrimSpace(d.Text))
		}
	}
	for _, key := range keys {
		if mf.r.ctx.Err() != nil {
			return
		}
		body := mf.finish(fmt.Sprintf("Decisions about %s in the meeting of %s, as Ghost Wispr's notes write them:\n\n%s", key, mf.date(), strings.Join(byKey[key], "\n")))
		sum := contentSHA256(body)
		w, ok := mf.writes[writeKey{0, storage.FollowUpDecisions, key, "", ""}]
		if !ok || w.DispatchID == "" {
			made, err := mf.send(&storage.FollowUpWrite{Kind: storage.FollowUpDecisions, Target: key, ContentSHA256: sum}, &followUpRequest{Issue: key, Body: body})
			if err != nil {
				continue
			}
			w = made
		}
		if w.ContentSHA256 == sum {
			continue
		}
		if err := mf.r.d.EditComment(mf.r.ctx, w.DispatchID, body); err != nil {
			mf.failed("edit of the decisions comment on "+key, 0, err)
			continue
		}
		mf.rewrite(w, sum, "", "dispatch://"+key+"/comment/"+w.DispatchID)
	}
}

func capitalized(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

// readAnswers reads the answer of each ask whose answer can still change
// what the follow-up does, and acts on each new one, within replyReadBudget
// by the follow-up's clock: the asks it did not reach are read first at the
// next pass, so a slow answer never holds back the ones after it. Each
// answer that changes an item has its meeting followed up again, until a
// follow-up of it completes.
func (r *followUpRun) readAnswers() {
	f := r.f
	asks, err := f.Store.FollowUpAsksToRead(r.ctx)
	if err != nil {
		f.logger().Warn("listing the follow-up's asks failed", "operation", "meeting_follow_up", "error", err)
		return
	}
	var order []string
	byAsk := map[string][]storage.FollowUpWrite{}
	for i := range asks {
		w := &asks[i]
		if _, ok := byAsk[w.DispatchID]; !ok {
			order = append(order, w.DispatchID)
		}
		byAsk[w.DispatchID] = append(byAsk[w.DispatchID], *w)
	}
	if i := slices.Index(order, f.answersFrom); i > 0 {
		order = append(order[i:], order[:i]...)
	}
	f.answersFrom = ""
	start := f.Now()
	reads, cancel := context.WithTimeout(r.ctx, replyReadBudget)
	defer cancel()
	for _, id := range order {
		if r.ctx.Err() != nil {
			return
		}
		if reads.Err() != nil || f.Now().Sub(start) >= replyReadBudget {
			f.answersFrom = id
			return
		}
		rows := byAsk[id]
		reply, err := r.d.Ask(reads, id)
		if err != nil {
			f.logger().Warn("reading an ask's answer failed", "operation", "meeting_follow_up", "meeting_id", rows[0].MeetingID, "ask", id, "error", err)
			continue
		}
		if reply.Answer == nil {
			if reply.State == "resolved" {
				for i := range rows {
					if rows[i].Answer == storage.AnswerPending {
						r.setAnswer(&rows[i], storage.AnswerClosed, time.Time{})
					}
				}
			}
			continue
		}
		if read(rows, reply.Answer.At) {
			continue
		}
		if rows[0].Kind == storage.FollowUpOrganizerAsk {
			r.readOrganizerReply(reads, rows[0], reply.Answer)
		} else {
			r.readTakeReply(&rows[0], reply.Answer)
		}
	}
}

// read reports whether the answer given at at was read already for each of
// rows: an answer replaced since is read again.
func read(rows []storage.FollowUpWrite, at time.Time) bool {
	for i := range rows {
		if w := &rows[i]; w.Answer == storage.AnswerPending || w.AnsweredAt == nil || at.After(*w.AnsweredAt) {
			return false
		}
	}
	return true
}

func (r *followUpRun) setAnswer(w *storage.FollowUpWrite, answer string, answeredAt time.Time) {
	if err := r.f.Store.SetFollowUpAnswer(r.ctx, w.ID, answer, answeredAt, r.f.Now()); err != nil {
		r.f.logger().Warn("recording an ask's answer failed", "operation", "meeting_follow_up", "meeting_id", w.MeetingID, "item", w.ItemID, "error", err)
		return
	}
	w.Answer = answer
	r.f.logger().Info("read an answer to a follow-up ask", "operation", "meeting_follow_up", "meeting_id", w.MeetingID, "item", w.ItemID, "kind", w.Kind, "answer", answer)
}

// answerMeeting loads the follow-up of meeting meetingID for one of its
// answers; gone when the meeting is, nil and not gone when the read failed
// or the meeting's notes are being made again, when the answer is read again
// at a later pass.
func (r *followUpRun) answerMeeting(meetingID string) (mf *meetingFollowUp, gone bool) {
	mf, err := r.loadMeeting(meetingID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, true
	case err != nil:
		r.f.logger().Warn("reading the meeting of an answer failed", "operation", "meeting_follow_up", "meeting_id", meetingID, "error", err)
		return nil, false
	case mf.m.NotesJSON == "":
		return nil, false
	}
	return mf, false
}

// pending has meeting meetingID followed up again, since an answer changes
// what it owes; false when that cannot be recorded, so the answer is read
// again.
func (r *followUpRun) pending(meetingID string) bool {
	if err := r.f.Store.MarkFollowUpPending(r.ctx, meetingID, r.f.Now()); err != nil {
		r.f.logger().Warn("recording that a meeting owes a follow-up failed", "operation", "meeting_follow_up", "meeting_id", meetingID, "error", err)
		return false
	}
	return true
}

// readTakeReply acts on an answer to an ask whether an item is the asked
// person's: a selected "Yes, it's mine" with a date in the answer settles
// it, when the person is still its taker; "Not mine" files nothing for them;
// anything else is unclear, which has them asked once more for the date.
func (r *followUpRun) readTakeReply(w *storage.FollowUpWrite, a *dispatch.AskAnswer) {
	mf, gone := r.answerMeeting(w.MeetingID)
	if mf == nil && !gone {
		return
	}
	var it *storage.FollowUpItem
	if mf != nil {
		it = mf.item(w.ItemID)
	}
	if it == nil || !strings.EqualFold(a.User, w.AskedOf) {
		r.setAnswer(w, storage.AnswerClosed, a.At)
		return
	}
	yes, notMine := slices.Contains(a.Selected, optionYes), slices.Contains(a.Selected, optionNotMine)
	answer := storage.AnswerUnclear
	switch {
	case notMine && !yes:
		answer = storage.AnswerNotMine
	case yes && firstDate(a.Text) != "":
		t, ok, err := mf.takerOf(it, w.ID)
		if err != nil {
			return
		}
		if !ok || !strings.EqualFold(t.person.Email, w.AskedOf) || t.role != w.Role {
			answer = storage.AnswerClosed
			break
		}
		acceptance, err := mf.acceptance(it, t, firstDate(a.Text))
		if err != nil || !r.pending(w.MeetingID) {
			return
		}
		if it.FiledKey == "" {
			switch err := r.f.Store.SettleItemByAnswer(r.ctx, it.ID, &acceptance); {
			case errors.Is(err, sql.ErrNoRows):
				answer = storage.AnswerClosed
			case err != nil:
				r.f.logger().Warn("settling an item by its answer failed", "operation", "meeting_follow_up", "meeting_id", w.MeetingID, "item", it.ID, "error", err)
				return
			default:
				answer = storage.AnswerYes
			}
		}
	}
	if answer != storage.AnswerClosed && !r.pending(w.MeetingID) {
		return
	}
	r.setAnswer(w, answer, a.At)
}

// acceptance is taker t's yes to item it, with date due, as the store settles
// it: bound to the owner and contact the follow-up read, so a change since
// settles nothing. A Theorem contact who takes an item no outside person
// promised becomes its owner, as the person who said yes to it.
func (mf *meetingFollowUp) acceptance(it *storage.FollowUpItem, t taker, due string) (storage.ItemAcceptance, error) {
	a := storage.ItemAcceptance{Generation: mf.m.Generation, Owner: it.Owner, Contact: it.Contact, Due: due, At: mf.r.f.Now()}
	if t.role != storage.RoleContact {
		return a, nil
	}
	outside, err := mf.outside(it)
	if err != nil || outside {
		return a, err
	}
	if a.NewOwner = t.person.Name; a.NewOwner == "" {
		a.NewOwner = it.Contact
	}
	return a, nil
}

// readOrganizerReply has the model read the organizer's reply to the ask of
// row into who takes each item it listed: the organizer taking one with a
// date settles it; any other person, or the organizer with no date, becomes
// its owner, or the Theorem contact of an owner outside Theorem, and is
// asked next. A reply nobody can read yet waits for a later pass.
//
//nolint:gocritic // the row is read by value; its siblings are read again.
func (r *followUpRun) readOrganizerReply(models context.Context, row storage.FollowUpWrite, a *dispatch.AskAnswer) {
	f := r.f
	var reader OrganizerReplyReader
	if f.Replies != nil {
		reader = f.Replies()
	}
	if reader == nil {
		f.logger().Info("no model reads the organizer's reply yet; it is read at a later pass", "operation", "meeting_follow_up", "meeting_id", row.MeetingID)
		return
	}
	mf, gone := r.answerMeeting(row.MeetingID)
	if mf == nil && !gone {
		return
	}
	var rows []storage.FollowUpWrite
	if mf != nil {
		rows = mf.organizerAsks()[row.IdempotencyKey]
	}
	if gone || len(rows) == 0 || !strings.EqualFold(a.User, row.AskedOf) {
		r.setAnswer(&row, storage.AnswerClosed, a.At)
		return
	}
	organizer, _, err := r.person(row.AskedOf)
	if err != nil {
		return
	}
	reply := &summary.OrganizerReply{Organizer: organizer.Name, Today: f.inZone(a.At), Selected: a.Selected, Text: a.Text}
	if a.At.IsZero() {
		reply.Today = f.inZone(f.Now())
	}
	for _, w := range rows {
		item := summary.OrganizerItem{Number: w.Ordinal}
		if it := mf.item(w.ItemID); it != nil {
			item.Text = it.Text
			outside, err := mf.outside(it)
			if err != nil {
				return
			}
			if outside {
				item.Owner = it.Owner
			}
		}
		reply.Items = append(reply.Items, item)
	}
	assignments, err := reader.ReadOrganizerReply(models, reply)
	if err != nil {
		f.logger().Warn("reading the organizer's reply failed; it is read again at a later pass", "operation", "meeting_follow_up", "meeting_id", row.MeetingID, "error", err)
		return
	}
	if !r.pending(row.MeetingID) {
		return
	}
	byNumber := map[int]summary.Assignment{}
	for _, asg := range assignments {
		byNumber[asg.Number] = asg
	}
	for i := range rows {
		r.assignFromReply(mf, &rows[i], byNumber, a)
	}
}

func (r *followUpRun) assignFromReply(mf *meetingFollowUp, w *storage.FollowUpWrite, byNumber map[int]summary.Assignment, a *dispatch.AskAnswer) {
	f := r.f
	it := mf.item(w.ItemID)
	var outside bool
	if it != nil {
		var err error
		if outside, err = mf.outside(it); err != nil {
			return
		}
	}
	// An outside person's yes settles their promise but commits nobody at
	// Theorem, so the organizer can still name its Theorem taker.
	promise := it != nil && it.SettledAt != nil && outside && mf.yesFrom(it.ID) == ""
	if it == nil || it.FiledKey != "" || (it.SettledAt != nil && !promise) {
		if w.Answer == storage.AnswerPending {
			r.setAnswer(w, storage.AnswerClosed, a.At)
		}
		return
	}
	asg, ok := byNumber[w.Ordinal]
	if !ok {
		r.setAnswer(w, storage.AnswerUnclear, a.At)
		return
	}
	p, matches, err := r.person(asg.Person)
	if err != nil {
		return
	}
	if matches != 1 {
		r.setAnswer(w, storage.AnswerUnclear, a.At)
		return
	}
	owner, contact := p.Name, ""
	if outside {
		owner, contact = "", p.Name
	}
	if err := f.Store.AssignItem(r.ctx, it.ID, mf.m.Generation, owner, contact, promise); err != nil {
		f.logger().Warn("assigning an item the organizer named failed", "operation", "meeting_follow_up", "meeting_id", w.MeetingID, "item", it.ID, "error", err)
		if errors.Is(err, sql.ErrNoRows) {
			r.setAnswer(w, storage.AnswerClosed, a.At)
		}
		return
	}
	if owner == "" {
		owner = it.Owner
	}
	if contact == "" {
		contact = it.Contact
	}
	if due := validDue(asg.Due); due != "" && strings.EqualFold(p.Email, w.AskedOf) {
		acceptance := storage.ItemAcceptance{Generation: mf.m.Generation, Owner: owner, Contact: contact, Due: due, At: f.Now()}
		if err := f.Store.SettleItemByAnswer(r.ctx, it.ID, &acceptance); err != nil {
			f.logger().Warn("settling an item the organizer took failed", "operation", "meeting_follow_up", "meeting_id", w.MeetingID, "item", it.ID, "error", err)
			return
		}
		r.setAnswer(w, storage.AnswerYes, a.At)
		return
	}
	r.setAnswer(w, storage.AnswerAssigned, a.At)
}

// askDone asks the taker of each filed item due today in the office, or up
// to dueAskLate days ago, whether it is done, when its issue is not: once
// per item.
func (r *followUpRun) askDone() {
	f := r.f
	now := f.inZone(f.Now())
	items, err := f.Store.FiledItemsDue(r.ctx, now.AddDate(0, 0, -dueAskLate).Format(time.DateOnly), now.Format(time.DateOnly))
	if err != nil {
		f.logger().Warn("listing the items due failed", "operation", "meeting_follow_up", "error", err)
		return
	}
	for i := range items {
		if r.ctx.Err() != nil {
			return
		}
		r.askDoneOf(&items[i])
	}
}

func (r *followUpRun) askDoneOf(item *storage.FollowUpItem) {
	f := r.f
	checked := func(why string) {
		if err := f.Store.MarkDueAsked(r.ctx, item.ID, f.Now()); err != nil {
			f.logger().Warn("recording an item's due-date check failed", "operation", "meeting_follow_up", "meeting_id", item.MeetingID, "item", item.ID, "error", err)
			return
		}
		if why != "" {
			f.logger().Info("an item due has no ask", "operation", "meeting_follow_up", "meeting_id", item.MeetingID, "item", item.ID, "reason", why)
		}
	}
	issue, err := r.d.Issue(r.ctx, item.FiledKey)
	switch {
	case dispatch.IsNotFound(err):
		checked("its issue is gone")
		return
	case err != nil:
		f.logger().Warn("reading an item's issue failed", "operation", "meeting_follow_up", "meeting_id", item.MeetingID, "item", item.ID, "error", err)
		return
	case issue.Status == "done":
		checked("")
		return
	}
	mf, err := r.loadMeeting(item.MeetingID)
	if err != nil {
		f.logger().Warn("reading the meeting of an item due failed", "operation", "meeting_follow_up", "meeting_id", item.MeetingID, "error", err)
		return
	}
	email := mf.yesFrom(item.ID)
	if email == "" {
		t, ok, err := mf.takerOf(item, 0)
		if err != nil {
			return
		}
		if !ok {
			checked("no Dispatch person takes it")
			return
		}
		email = t.person.Email
	}
	text := mf.finish(fmt.Sprintf("This action item from the meeting of %s was due %s, and this issue is not done: %s\n\nIs it done?", mf.date(), item.Due, item.Text))
	if _, err := mf.send(&storage.FollowUpWrite{ItemID: item.ID, Kind: storage.FollowUpDoneAsk, Target: item.FiledKey, AskedOf: email, ContentSHA256: contentSHA256(text), Due: item.Due},
		&followUpRequest{Issue: item.FiledKey, Ask: &dispatch.NewAsk{Text: text, AskedOf: email}}); err == nil {
		checked("")
		return
	}
	if !mf.retry {
		checked("Dispatch refused its ask")
	}
}
