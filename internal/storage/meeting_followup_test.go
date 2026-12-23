package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// storeTestNotes stores notes holding one action item as meeting m's next
// version, and returns the version.
func storeTestNotes(t *testing.T, store *SQLiteStore, m *Meeting) int {
	t.Helper()
	generation, err := store.StartMeetingNotes(t.Context(), m.ID)
	if err != nil {
		t.Fatal(err)
	}
	version, err := store.StoreMeetingNotes(t.Context(), m.ID, generation, "", &Notes{
		BottomLine:  []string{"a", "b", "c"},
		ActionItems: []NotesActionItem{{Text: "Draft the rollout checklist", Owner: "Mara", Time: "0:01:00"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return version
}

// TestMeetingsOwingFollowUpListsEachNewNotesVersionOnce fails if an ended
// meeting with a notes version the follow-up has not handled is missed, if
// an open meeting or one with no notes is listed, or if a version once
// handled is listed again before the next.
func TestMeetingsOwingFollowUpListsEachNewNotesVersionOnce(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	if got, err := store.MeetingsOwingFollowUp(ctx); err != nil || len(got) != 0 {
		t.Fatalf("meetings owing a follow-up before notes = %v, %v; want none", idsOf(got), err)
	}
	open := openTestMeeting(t, store, meetingClock.Add(2*time.Hour))
	version := storeTestNotes(t, store, &m)
	got, err := store.MeetingsOwingFollowUp(ctx)
	if err != nil || !slices.Equal(idsOf(got), []string{m.ID}) {
		t.Fatalf("meetings owing a follow-up = %v, %v; want %s and not the open %s", idsOf(got), err, m.ID, open.ID)
	}
	at := meetingClock.Add(2 * time.Hour)
	if err := store.MarkFollowedUp(ctx, m.ID, version, "no organizer", at); err != nil {
		t.Fatal(err)
	}
	if got, err := store.MeetingsOwingFollowUp(ctx); err != nil || len(got) != 0 {
		t.Fatalf("meetings owing a follow-up after it = %v, %v; want none", idsOf(got), err)
	}
	if err := store.MarkFollowedUp(ctx, m.ID, version-1, "", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	followed, when, note, err := store.FollowedUp(ctx, m.ID)
	if err != nil || followed != version || when == nil || note != "" {
		t.Fatalf("FollowedUp = %d, %v, %q, %v; want version %d kept against a lower one", followed, when, note, err, version)
	}
	storeTestNotes(t, store, &m)
	if got, err := store.MeetingsOwingFollowUp(ctx); err != nil || !slices.Equal(idsOf(got), []string{m.ID}) {
		t.Fatalf("meetings owing a follow-up after a new version = %v, %v; want %s", idsOf(got), err, m.ID)
	}
}

// TestFollowUpSkipsNotesMadeBeforeIt fails if a database that gains the
// follow-up lists a meeting whose notes were made before, so the unit would
// ask about the items of every earlier meeting at once.
func TestFollowUpSkipsNotesMadeBeforeIt(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	if _, err := store.DB().Exec(`DELETE FROM migrations WHERE name = 'follow-up-skips-earlier-notes'; DELETE FROM meeting_follow_up_runs`); err != nil {
		t.Fatal(err)
	}
	if got, err := store.MeetingsOwingFollowUp(t.Context()); err != nil || len(got) != 1 {
		t.Fatalf("control: meetings owing a follow-up with no run recorded = %v, %v; want the meeting", idsOf(got), err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if got, err := store.MeetingsOwingFollowUp(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("meetings owing a follow-up after the migration = %v, %v; want none", idsOf(got), err)
	}
}

// TestBeginFollowUpWriteRecordsAWriteOnceBeforeItIsSent fails if a write
// begun again for the same item, kind, issue, person and role makes a second
// row or a second idempotency key, or takes the request it is begun with in
// place of the one stored first, so a write sent again after a lost answer
// would be made twice or refused as a changed request; if a write for another
// person or role is folded into it; if its request stays once Dispatch's
// answer is recorded; or if an ask is listed to read before Dispatch made
// it, or no longer listed once answered while its item stays open to a
// replaced answer.
func TestBeginFollowUpWriteRecordsAWriteOnceBeforeItIsSent(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	items, err := store.FollowUpItems(ctx, m.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %+v, %v", items, err)
	}
	item := items[0].ID
	ask := FollowUpWrite{MeetingID: m.ID, ItemID: item, Kind: FollowUpOwnerAsk, Target: "SANDBOX-1", AskedOf: "Mara@Example.test", Role: RoleOwner, NotesVersion: 1, Request: `{"first":1}`}
	first, err := store.BeginFollowUpWrite(ctx, ask, meetingClock)
	if err != nil || first.DispatchID != "" || first.IdempotencyKey == "" || first.AskedOf != "mara@example.test" || first.Request != ask.Request {
		t.Fatalf("the begun write = %+v, %v; want no Dispatch id yet, a key, the recipient in lower case, its request", first, err)
	}
	if asks, err := store.FollowUpAsksToRead(ctx); err != nil || len(asks) != 0 {
		t.Fatalf("asks to read before Dispatch made one = %+v, %v; want none", asks, err)
	}
	changed := ask
	changed.Request = `{"second":2}`
	again, err := store.BeginFollowUpWrite(ctx, changed, meetingClock.Add(time.Minute))
	if err != nil || again.ID != first.ID || again.IdempotencyKey != first.IdempotencyKey || again.Request != ask.Request {
		t.Fatalf("the same write begun again with another request = %+v, %v; want row %d with key %s and its first request", again, err, first.ID, first.IdempotencyKey)
	}
	other := ask
	other.AskedOf = "lee@example.test"
	if second, err := store.BeginFollowUpWrite(ctx, other, meetingClock); err != nil || second.ID == first.ID || second.IdempotencyKey == first.IdempotencyKey {
		t.Fatalf("an ask of another person = %+v, %v; want a row and a key of its own", second, err)
	}
	asContact := ask
	asContact.Role = RoleContact
	if second, err := store.BeginFollowUpWrite(ctx, asContact, meetingClock); err != nil || second.ID == first.ID || second.IdempotencyKey == first.IdempotencyKey {
		t.Fatalf("an ask of the same person in another role = %+v, %v; want a row and a key of its own", second, err)
	}
	if err := store.FinishFollowUpWrite(ctx, first.ID, "ask-1", 2, "abc", "", meetingClock); err != nil {
		t.Fatal(err)
	}
	if made, err := store.BeginFollowUpWrite(ctx, ask, meetingClock); err != nil || made.DispatchID != "ask-1" || made.NotesVersion != 2 || made.ContentSHA256 != "abc" || made.Request != "" {
		t.Fatalf("the write Dispatch made, begun again = %+v, %v; want ask-1 at version 2, its request gone", made, err)
	}
	asks, err := store.FollowUpAsksToRead(ctx)
	if err != nil || len(asks) != 1 || asks[0].ID != first.ID {
		t.Fatalf("asks to read = %+v, %v; want the one Dispatch made", asks, err)
	}
	answered := meetingClock.Add(time.Hour)
	if err := store.SetFollowUpAnswer(ctx, first.ID, AnswerNotMine, answered, meetingClock); err != nil {
		t.Fatal(err)
	}
	asks, err = store.FollowUpAsksToRead(ctx)
	if err != nil || len(asks) != 1 || asks[0].Answer != AnswerNotMine || asks[0].AnsweredAt == nil || !asks[0].AnsweredAt.Equal(answered) {
		t.Fatalf("asks to read after \"Not mine\" = %+v, %v; want it still read, for a replaced answer, with its answer's time", asks, err)
	}
	if err := store.SettleItem(ctx, item, "Mara", "2026-12-01", meetingClock); err != nil {
		t.Fatal(err)
	}
	if asks, err := store.FollowUpAsksToRead(ctx); err != nil || len(asks) != 0 {
		t.Fatalf("asks to read once their item is settled = %+v, %v; want none", asks, err)
	}
	if _, err := store.BeginFollowUpWrite(ctx, FollowUpWrite{MeetingID: m.ID, Kind: "copy", Target: "SANDBOX-1"}, meetingClock); err == nil {
		t.Fatal("a write of no follow-up kind was begun")
	}
	if err := store.FinishFollowUpWrite(ctx, first.ID, "", 2, "", "", meetingClock); err == nil {
		t.Fatal("a write was finished with no Dispatch id")
	}
}

// TestAFollowUpWritesRequestGoesWithTheMeetingsWords fails if a write's
// stored request, which holds the meeting's words, outlives its row when the
// write is abandoned, or survives a deletion that moves the meeting to a new
// generation; or if that deletion takes the row, whose key is what tells a
// later answer from Dispatch where it belongs.
func TestAFollowUpWritesRequestGoesWithTheMeetingsWords(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	comment := func(target string) FollowUpWrite {
		t.Helper()
		w, err := store.BeginFollowUpWrite(ctx, FollowUpWrite{MeetingID: m.ID, Kind: FollowUpDecisions, Target: target, NotesVersion: 1, Request: `{"body":"We try the canary rollout"}`}, meetingClock)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	refused := comment("SANDBOX-1")
	if err := store.AbandonFollowUpWrite(ctx, refused.ID); err != nil {
		t.Fatal(err)
	}
	if writes, err := store.FollowUpWrites(ctx, m.ID); err != nil || len(writes) != 0 {
		t.Fatalf("writes after the refused one was abandoned = %+v, %v; want none", writes, err)
	}
	pending := comment("SANDBOX-2")
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	writes, err := store.FollowUpWrites(ctx, m.ID)
	if err != nil || len(writes) != 1 || writes[0].Request != "" || writes[0].IdempotencyKey != pending.IdempotencyKey {
		t.Fatalf("writes after a deletion = %+v, %v; want the pending one with its key and no request", writes, err)
	}
}

// TestBeginOrganizerAskRecordsEveryRowOrNone fails if an organizer's ask
// whose second row cannot be recorded keeps its first: the ask would be sent
// for part of its items, under a key a later begin of the rest cannot share.
func TestBeginOrganizerAskRecordsEveryRowOrNone(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	items, err := store.FollowUpItems(ctx, m.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %+v, %v", items, err)
	}
	row := func(item int64, target string, ordinal int) FollowUpWrite {
		return FollowUpWrite{MeetingID: m.ID, ItemID: item, Target: target, AskedOf: "omar@example.test", Ordinal: ordinal, IdempotencyKey: "organizer-key", NotesVersion: 1}
	}
	if _, err := store.BeginOrganizerAsk(ctx, []FollowUpWrite{row(items[0].ID, "SANDBOX-1", 1), row(items[0].ID+1, "", 2)}, meetingClock); err == nil {
		t.Fatal("an organizer's ask with a row of no issue was begun")
	}
	if writes, err := store.FollowUpWrites(ctx, m.ID); err != nil || len(writes) != 0 {
		t.Fatalf("writes after the failed begin = %+v, %v; want none", writes, err)
	}
	begun, err := store.BeginOrganizerAsk(ctx, []FollowUpWrite{row(items[0].ID, "SANDBOX-1", 1), row(items[0].ID+1, "SANDBOX-1", 2)}, meetingClock)
	if err != nil || len(begun) != 2 || begun[0].IdempotencyKey != "organizer-key" || begun[1].IdempotencyKey != "organizer-key" || begun[1].Kind != FollowUpOrganizerAsk || begun[1].Role != RoleOrganizer {
		t.Fatalf("the organizer's ask begun = %+v, %v; want both rows, one key, the organizer's", begun, err)
	}
}

// TestMeetingsOwingFollowUpListsAMeetingAnAnswerChanged fails if a meeting
// an answer changed is not listed until a follow-up of it completes.
func TestMeetingsOwingFollowUpListsAMeetingAnAnswerChanged(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	version := storeTestNotes(t, store, &m)
	if err := store.MarkFollowedUp(ctx, m.ID, version, "", meetingClock); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkFollowUpPending(ctx, m.ID, meetingClock); err != nil {
		t.Fatal(err)
	}
	if got, err := store.MeetingsOwingFollowUp(ctx); err != nil || !slices.Equal(idsOf(got), []string{m.ID}) {
		t.Fatalf("meetings owing a follow-up after an answer = %v, %v; want %s", idsOf(got), err, m.ID)
	}
	if err := store.MarkFollowedUp(ctx, m.ID, version, "", meetingClock); err != nil {
		t.Fatal(err)
	}
	if got, err := store.MeetingsOwingFollowUp(ctx); err != nil || len(got) != 0 {
		t.Fatalf("meetings owing a follow-up once it completed = %v, %v; want none", idsOf(got), err)
	}
}

// TestSettleItemByAnswerSettlesOnlyAnItemOfTheCurrentNotes fails if an
// answer's yes changes the item's owner, settles without a date, settles an
// item of notes a deletion replaced or a filed one, leaves its date open to a
// later notes version, or stores an owner or a date holding a quotation mark,
// which the notes would then quote.
func TestSettleItemByAnswerSettlesOnlyAnItemOfTheCurrentNotes(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	record := func(text, owner, contact string) int64 {
		t.Helper()
		id, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: text, Owner: owner})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().Exec(`UPDATE meeting_items SET contact = ? WHERE id = ?`, contact, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	owned, filed := record("Draft the rollout checklist", "Mara", ""), record("Book the review room", "Lee", "")
	declined, gone := record("Order the badges", "Lee", "Priya"), record("Print the agenda", "Mara", "")
	if err := store.MarkFiled(ctx, filed, "SANDBOX-3"); err != nil {
		t.Fatal(err)
	}
	yes := func(owner, contact, newOwner, due string, generation int) *ItemAcceptance {
		return &ItemAcceptance{Generation: generation, Owner: owner, Contact: contact, NewOwner: newOwner, Due: due, At: meetingClock}
	}
	if err := store.SettleItemByAnswer(ctx, owned, yes("Mara", "", "", "", m.Generation)); err == nil {
		t.Fatal("an item was settled with no date")
	}
	if err := store.SettleItemByAnswer(ctx, owned, yes("Mara", "", "", `by "Friday"`, m.Generation)); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settling with a date holding a quotation mark = %v, want it refused", err)
	}
	if err := store.SettleItemByAnswer(ctx, declined, yes("Lee", "Priya", "Priya “P” Shah", "2026-12-02", m.Generation)); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settling with an owner holding quotation marks = %v, want it refused", err)
	}
	if err := store.SettleItemByAnswer(ctx, owned, yes("Mara", "", "", "2026-12-01", m.Generation+1)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settling an item of another generation = %v, want sql.ErrNoRows", err)
	}
	if err := store.SettleItemByAnswer(ctx, filed, yes("Lee", "", "", "2026-12-01", m.Generation)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settling a filed item = %v, want sql.ErrNoRows", err)
	}
	if err := store.SettleItemByAnswer(ctx, owned, yes("Lee", "", "", "2026-12-01", m.Generation)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settling an item whose owner changed since its taker was chosen = %v, want sql.ErrNoRows", err)
	}
	if err := store.SettleItemByAnswer(ctx, owned, yes("Mara", "", "", "2026-12-01", m.Generation)); err != nil {
		t.Fatal(err)
	}
	if err := store.SettleItemByAnswer(ctx, declined, yes("Lee", "Priya", "Priya Shah", "2026-12-02", m.Generation)); err != nil {
		t.Fatal(err)
	}
	byID := func() map[int64]FollowUpItem {
		t.Helper()
		items, err := store.FollowUpItems(ctx, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		got := map[int64]FollowUpItem{}
		for i := range items {
			got[items[i].ID] = items[i]
		}
		return got
	}
	items := byID()
	if it := items[owned]; it.Owner != "Mara" || it.Due != "2026-12-01" || it.SettledAt == nil || !it.DueFromAnswer {
		t.Fatalf("the owned item = %+v, want Mara's, settled, due 2026-12-01 from the answer", it)
	}
	if it := items[declined]; it.Owner != "Priya Shah" || it.Contact != "" || it.SettledAt == nil {
		t.Fatalf("the item its contact took = owner %q contact %q settled %v, want Priya Shah's with no contact", it.Owner, it.Contact, it.SettledAt != nil)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if err := store.SettleItemByAnswer(ctx, gone, yes("Mara", "", "", "2026-12-01", m.Generation)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settling an item a deletion took out of the notes = %v, want sql.ErrNoRows", err)
	}
	if it := byID()[gone]; it.SettledAt != nil {
		t.Fatalf("the item a deletion took out = %+v, want it unsettled", it)
	}
}

// TestAssignItemGivesTheOrganizersNameOnlyBeforeTheItemIsSettled fails if
// an organizer's naming does not replace an owner who did not take the item,
// give an outside owner's item its contact, or give an outside promise its
// promiser said yes to a Theorem taker; if it changes another settled item or
// one of notes a deletion replaced; or if it stores an owner or a contact
// holding a quotation mark, which the notes would then quote.
func TestAssignItemGivesTheOrganizersNameOnlyBeforeTheItemIsSettled(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	record := func(text, owner string) int64 {
		t.Helper()
		id, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: text, Owner: owner})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	outside, declined, settled := record("Send the signed order form", "Dana"), record("Book the review room", "Lee"), record("Write the plan", "Mara")
	promised := record("Ship the sample kit", "Ravi")
	if err := store.SettleItem(ctx, settled, "Mara", "2026-12-01", meetingClock); err != nil {
		t.Fatal(err)
	}
	if err := store.SettleItem(ctx, promised, "Ravi", "2026-12-03", meetingClock); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignItem(ctx, outside, m.Generation, "", "«Priya»", false); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("assigning a contact holding quotation marks = %v, want it refused", err)
	}
	if err := store.AssignItem(ctx, declined, m.Generation, `"Omar"`, "", false); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("assigning an owner holding quotation marks = %v, want it refused", err)
	}
	if err := store.AssignItem(ctx, outside, m.Generation, "", "Priya", false); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignItem(ctx, declined, m.Generation, "Omar", "", false); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignItem(ctx, settled, m.Generation, "Lee", "Priya", false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("assigning a settled item = %v, want sql.ErrNoRows", err)
	}
	if err := store.AssignItem(ctx, promised, m.Generation, "", "Omar", true); err != nil {
		t.Fatalf("assigning an outside promise its promiser settled = %v", err)
	}
	if err := store.AssignItem(ctx, declined, m.Generation+1, "Rosa", "", false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("assigning an item of another generation = %v, want sql.ErrNoRows", err)
	}
	items, err := store.FollowUpItems(ctx, m.ID)
	if err != nil || len(items) != 5 {
		t.Fatalf("FollowUpItems = %+v, %v", items, err)
	}
	if it := items[1]; it.Owner != "Dana" || it.Contact != "Priya" || !it.AssignedFromAnswer {
		t.Fatalf("the outside promise = owner %q contact %q, want Dana with contact Priya", it.Owner, it.Contact)
	}
	if it := items[2]; it.Owner != "Omar" || it.Contact != "" {
		t.Fatalf("the item Lee did not take = owner %q contact %q, want Omar in Lee's place", it.Owner, it.Contact)
	}
	if it := items[3]; it.Owner != "Mara" || it.Contact != "" || it.AssignedFromAnswer {
		t.Fatalf("the settled item = %+v, want it unchanged", it)
	}
	if it := items[4]; it.Owner != "Ravi" || it.Contact != "Omar" {
		t.Fatalf("the settled outside promise = owner %q contact %q, want Ravi with contact Omar", it.Owner, it.Contact)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignItem(ctx, outside, m.Generation, "", "Rosa", false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("assigning an item a deletion took out of the notes = %v, want sql.ErrNoRows", err)
	}
}

// TestClaimFilingLetsOneFilerFileAnItem fails if two filers can both claim
// an item, if a filed item can be claimed, if a released or stale claim
// keeps an item from being filed, if filing does not end the claim, if a
// follow-up filing Dispatch has not answered lets another filer claim the
// item however old its claim, or if the follow-up claims an item a deletion
// took out of the notes.
func TestClaimFilingLetsOneFilerFileAnItem(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	item, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Draft the rollout checklist", Owner: "Mara"})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: "Order the badges", Owner: "Mara"})
	if err != nil {
		t.Fatal(err)
	}
	claimOf := func(id int64, token string, at time.Time) bool {
		t.Helper()
		ok, err := store.ClaimFiling(ctx, id, token, at)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	claim := func(token string, at time.Time) bool {
		t.Helper()
		return claimOf(item, token, at)
	}
	if !claim("voice:act-1", meetingClock) {
		t.Fatal("the first claim was refused")
	}
	if claim("follow-up:m", meetingClock.Add(time.Minute)) {
		t.Fatal("a second filer claimed an item another holds")
	}
	if !claim("voice:act-1", meetingClock.Add(time.Minute)) {
		t.Fatal("the holder's own claim again was refused")
	}
	if err := store.ReleaseFiling(ctx, item, "voice:act-1"); err != nil {
		t.Fatal(err)
	}
	if !claim("follow-up:m", meetingClock.Add(2*time.Minute)) {
		t.Fatal("a claim after a release was refused")
	}
	if !claim("voice:act-2", meetingClock.Add(2*time.Minute+filingClaimHold+time.Second)) {
		t.Fatal("a claim stale past its hold kept the item")
	}
	if err := store.MarkFiled(ctx, item, "SANDBOX-2"); err != nil {
		t.Fatal(err)
	}
	if claim("follow-up:m", meetingClock.Add(time.Hour)) {
		t.Fatal("a filed item was claimed")
	}
	var holder string
	if err := store.DB().QueryRow(`SELECT filing_claim FROM meeting_items WHERE id = ?`, item).Scan(&holder); err != nil || holder != "" {
		t.Fatalf("the claim after filing = %q, %v; want it ended", holder, err)
	}

	followUp := "follow-up:" + m.ID
	if ok, err := store.ClaimFollowUpFiling(ctx, pending, m.Generation, followUp, meetingClock); err != nil || !ok {
		t.Fatalf("the follow-up's claim = %v, %v; want it", ok, err)
	}
	w, err := store.BeginFollowUpWrite(ctx, FollowUpWrite{MeetingID: m.ID, ItemID: pending, Kind: FollowUpIssue, Target: "SANDBOX-1", NotesVersion: 1}, meetingClock)
	if err != nil {
		t.Fatal(err)
	}
	late := meetingClock.Add(filingClaimHold + time.Hour)
	if claimOf(pending, "voice:act-3", late) {
		t.Fatal("the voice claimed an item whose follow-up filing Dispatch has not answered")
	}
	if ok, err := store.ClaimFollowUpFiling(ctx, pending, m.Generation, followUp, late); err != nil || !ok {
		t.Fatalf("the follow-up's claim again, to send its filing again = %v, %v; want it", ok, err)
	}
	if err := store.AbandonFollowUpWrite(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseFiling(ctx, pending, followUp); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET deletion_generation = deletion_generation + 1 WHERE id = 's1'`); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.ClaimFollowUpFiling(ctx, pending, m.Generation, followUp, late); err != nil || ok {
		t.Fatalf("the follow-up's claim of an item a deletion took out = %v, %v; want none", ok, err)
	}
	if !claimOf(pending, "voice:act-3", late) {
		t.Fatal("the voice's claim once the refused follow-up filing was forgotten was refused")
	}
}

// TestClaimFilingWaitsForTheVoicesUnansweredFiling fails if the follow-up, or
// another act of the voice, can claim an item whose issue the voice sent and
// Dispatch has not answered, once the voice's claim is past its hold: the
// item would be filed twice. The voice's own claim, to send its filing
// again, and every claim once the answer is recorded, must go through.
func TestClaimFilingWaitsForTheVoicesUnansweredFiling(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	items, err := store.FollowUpItems(ctx, m.ID)
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %+v, %v", items, err)
	}
	item := items[0].ID
	act, _, err := store.AddVoiceItem(VoiceItem{SessionID: "s1", Exchange: 1, At: meetingClock, Kind: "write", Name: "file_item", Act: "a1"})
	if err != nil {
		t.Fatal(err)
	}
	voice := fmt.Sprintf("voice:%d", act)
	if ok, err := store.ClaimFiling(ctx, item, voice, meetingClock); err != nil || !ok {
		t.Fatalf("the voice's claim = %v, %v; want it", ok, err)
	}
	if err := store.BeginVoiceFiling(ctx, &VoiceFiling{VoiceItem: act, ItemID: item, IdempotencyKey: "voice-key", Project: "SANDBOX", Title: "Draft the rollout checklist", Body: "body"}); err != nil {
		t.Fatal(err)
	}
	late := meetingClock.Add(filingClaimHold + time.Hour)
	if ok, err := store.ClaimFollowUpFiling(ctx, item, m.Generation, "follow-up:"+m.ID, late); err != nil || ok {
		t.Fatalf("the follow-up's claim of an item whose voice filing Dispatch has not answered = %v, %v; want none", ok, err)
	}
	if ok, err := store.ClaimFiling(ctx, item, "voice:999", late); err != nil || ok {
		t.Fatalf("another voice act's claim of it = %v, %v; want none", ok, err)
	}
	if ok, err := store.ClaimFiling(ctx, item, voice, late); err != nil || !ok {
		t.Fatalf("the voice's own claim, to send its filing again = %v, %v; want it", ok, err)
	}
	if err := store.EndVoiceFiling(ctx, act); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.ClaimFollowUpFiling(ctx, item, m.Generation, "follow-up:"+m.ID, late.Add(filingClaimHold+time.Second)); err != nil || !ok {
		t.Fatalf("the follow-up's claim once the voice's answer was recorded and its claim went stale = %v, %v; want it", ok, err)
	}
}

// TestAnAssignmentFromAnAnswerHoldsAgainstLaterNotes fails if a later notes
// version replaces an owner or a contact the organizer gave in an answer,
// or if an item nobody assigned stops taking the notes' owner and contact.
func TestAnAssignmentFromAnAnswerHoldsAgainstLaterNotes(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	storeTestNotes(t, store, &m)
	record := func(text, owner string) int64 {
		t.Helper()
		id, err := store.RecordItem(ctx, m.ID, Item{Kind: ItemAction, Text: text, Owner: owner})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	ownerless, outside := record("Book the review room", ""), record("Send the signed order form", "Dana")
	untouched, untouchedOutside := record("Print the badges", ""), record("Ship the sample kit", "Ravi")
	if err := store.AssignItem(ctx, ownerless, m.Generation, "Lee", "", false); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignItem(ctx, outside, m.Generation, "", "Priya", false); err != nil {
		t.Fatal(err)
	}
	generation, err := store.StartMeetingNotes(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreMeetingNotes(ctx, m.ID, generation, "", &Notes{
		BottomLine: []string{"a", "b", "c"},
		ActionItems: []NotesActionItem{
			{ItemID: ownerless, Text: "Book the review room", Owner: "Mara", Time: "0:01:00"},
			{ItemID: outside, Text: "Send the signed order form", Owner: "Dana", Contact: "Omar", Time: "0:02:00"},
			{ItemID: untouched, Text: "Print the badges", Owner: "Mara", Time: "0:03:00"},
			{ItemID: untouchedOutside, Text: "Ship the sample kit", Owner: "Ravi", Contact: "Omar", Time: "0:04:00"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	items, err := store.FollowUpItems(ctx, m.ID)
	if err != nil || len(items) != 4 {
		t.Fatalf("FollowUpItems = %+v, %v", items, err)
	}
	if it := items[0]; it.Owner != "Lee" || !it.AssignedFromAnswer {
		t.Errorf("the item the organizer gave Lee = owner %q, assigned %v; want Lee kept", it.Owner, it.AssignedFromAnswer)
	}
	if it := items[1]; it.Contact != "Priya" {
		t.Errorf("the outside promise the organizer gave Priya = contact %q, want Priya kept", it.Contact)
	}
	if it := items[2]; it.Owner != "Mara" || it.AssignedFromAnswer {
		t.Errorf("an item nobody assigned = owner %q, want the notes' Mara", it.Owner)
	}
	if it := items[3]; it.Contact != "Omar" {
		t.Errorf("an outside promise nobody assigned = contact %q, want the notes' Omar", it.Contact)
	}
	notes := notesOf(t, store, m.ID)
	if a := notes.ActionItems[0]; a.Owner != "Lee" {
		t.Errorf("the notes name %q as the owner the organizer gave Lee, want Lee", a.Owner)
	}
	if a := notes.ActionItems[1]; a.Contact != "Priya" {
		t.Errorf("the notes name %q as the contact the organizer gave Priya, want Priya", a.Contact)
	}
}

// TestFiledItemsDueListsFiledActionItemsInTheirDateWindowOnce fails if an
// item outside the window, not filed, of another kind or with a date that is
// no day is listed, or if an item whose check ran is listed again.
func TestFiledItemsDueListsFiledActionItemsInTheirDateWindowOnce(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	m := endedMeetingWith(t, store, "s1", "We plan the rollout.")
	record := func(it Item, filed string) int64 {
		t.Helper()
		id, err := store.RecordItem(ctx, m.ID, it)
		if err != nil {
			t.Fatal(err)
		}
		if filed != "" {
			if err := store.MarkFiled(ctx, id, filed); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	today := record(Item{Kind: ItemAction, Text: "Due today", Owner: "Mara", Due: "2026-12-10"}, "SANDBOX-2")
	late := record(Item{Kind: ItemAction, Text: "Due three days ago", Owner: "Mara", Due: "2026-12-07"}, "SANDBOX-3")
	record(Item{Kind: ItemAction, Text: "Due tomorrow", Owner: "Mara", Due: "2026-12-11"}, "SANDBOX-4")
	record(Item{Kind: ItemAction, Text: "Due long ago", Owner: "Mara", Due: "2026-11-01"}, "SANDBOX-5")
	record(Item{Kind: ItemAction, Text: "Not filed", Owner: "Mara", Due: "2026-12-10"}, "")
	record(Item{Kind: ItemQuestion, Text: "A question", Owner: "Mara", Due: "2026-12-10"}, "SANDBOX-6")
	record(Item{Kind: ItemAction, Text: "Due Friday", Owner: "Mara", Due: "Friday"}, "SANDBOX-7")
	got, err := store.FiledItemsDue(ctx, "2026-12-03", "2026-12-10")
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, len(got))
	for i := range got {
		ids[i] = got[i].ID
	}
	if !slices.Equal(ids, []int64{today, late}) {
		t.Fatalf("filed items due = %v, want %v", ids, []int64{today, late})
	}
	if err := store.MarkDueAsked(ctx, today, meetingClock); err != nil {
		t.Fatal(err)
	}
	got, err = store.FiledItemsDue(ctx, "2026-12-03", "2026-12-10")
	if err != nil || len(got) != 1 || got[0].ID != late {
		t.Fatalf("filed items due after one check = %+v, %v; want only %d", got, err, late)
	}
	if err := store.SetItemAsk(ctx, late, "ask-9"); err != nil {
		t.Fatal(err)
	}
	if items, err := store.FollowUpItems(ctx, m.ID); err != nil || items[1].AskedAskID != "ask-9" || items[0].DueAskedAt == nil {
		t.Fatalf("items = %+v, %v; want the ask and the check recorded", items, err)
	}
}

// TestMeetingOpenerIsTheVoiceSpeakingWhenTheMeetingOpened fails if the
// opener is not the speaker of the segment said at the meeting's start, by
// the segment's own name or else its session's speaker map, if a segment
// that ended before the start or began after it is taken, or if a confirmed
// name reads as proposed.
func TestMeetingOpenerIsTheVoiceSpeakingWhenTheMeetingOpened(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ctx := t.Context()
	start := meetingClock
	if err := store.CreateSession("rec", start.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, seg := range []transcribe.Segment{
		{Speaker: 0, Text: "Morning.", StartTime: 0, EndTime: 2, Timestamp: start.Add(-time.Minute)},
		{Speaker: 1, Text: "Wispr, what is on today?", StartTime: 57, EndTime: 61, Timestamp: start.Add(-3 * time.Second)},
		{Speaker: 0, Text: "Let us begin.", StartTime: 63, EndTime: 65, Timestamp: start.Add(3 * time.Second)},
	} {
		if err := store.AppendSegment("rec", seg); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET speaker_names = '{"0":{"name":"Mara","confidence":"mentioned"},"1":{"name":"Lee","confidence":"inferred"}}' WHERE id = 'rec'`); err != nil {
		t.Fatal(err)
	}
	m := openTestMeeting(t, store, start)
	name, proposed, err := store.MeetingOpener(ctx, m.ID)
	if err != nil || name != "Lee" || !proposed {
		t.Fatalf("MeetingOpener = %q, %v, %v; want Lee, proposed by the speaker map", name, proposed, err)
	}
	if _, err := store.DB().Exec(`UPDATE segments SET speaker_name = 'Lee Park', speaker_name_proposed = 0 WHERE text LIKE 'Wispr%'`); err != nil {
		t.Fatal(err)
	}
	if name, proposed, err = store.MeetingOpener(ctx, m.ID); err != nil || name != "Lee Park" || proposed {
		t.Fatalf("MeetingOpener with the segment's confirmed name = %q, %v, %v; want Lee Park, confirmed", name, proposed, err)
	}
	if _, err := store.DB().Exec(`DELETE FROM segments WHERE text LIKE 'Wispr%'`); err != nil {
		t.Fatal(err)
	}
	if name, _, err = store.MeetingOpener(ctx, m.ID); err != nil || name != "" {
		t.Fatalf("MeetingOpener with no segment at the start = %q, %v; want none", name, err)
	}
	if _, _, err := store.MeetingOpener(ctx, "meeting-none"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("MeetingOpener of an unknown meeting = %v, want sql.ErrNoRows", err)
	}
}
