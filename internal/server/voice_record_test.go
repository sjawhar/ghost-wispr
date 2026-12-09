package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// recordSession is the session voiceRecordStore's record belongs to.
const recordSession = "20261202090000"

var recordStart = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

// voiceRecordStore is a unit's SQLite store holding active session
// recordSession, whose record holds three exchanges: a question answered
// from Dispatch; a write (its link writeLink) and a message to an agent,
// with the agent's reply, which came during the third exchange; and that
// third exchange, in which an agent's message that answers nothing came.
func voiceRecordStore(t *testing.T, writeLink string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession(recordSession, recordStart); err != nil {
		t.Fatal(err)
	}
	second := func(s int) time.Time { return recordStart.Add(time.Duration(s) * time.Second) }
	add := func(item storage.VoiceItem) int64 {
		t.Helper()
		item.SessionID = recordSession
		id, inserted, err := store.AddVoiceItem(item)
		if err != nil || !inserted {
			t.Fatalf("add the %s row %q: %v, %v", item.Kind, item.Text, inserted, err)
		}
		return id
	}
	from, to := second(2), second(5)
	add(storage.VoiceItem{Exchange: 1, At: second(5), HeardFrom: &from, HeardTo: &to, Kind: "heard", Text: "Wispr, what is happening with INFRA-1027?"})
	add(storage.VoiceItem{Exchange: 1, At: second(6), HeardFrom: &from, HeardTo: &to, Kind: "call", Name: "dispatch_read", Status: "ok"})
	add(storage.VoiceItem{Exchange: 1, At: second(8), HeardFrom: &from, HeardTo: &to, Kind: "said", Text: "INFRA-1027 is in review."})
	from, to = second(60), second(64)
	add(storage.VoiceItem{Exchange: 2, At: second(64), HeardFrom: &from, HeardTo: &to, Kind: "heard", Text: "Wispr, file the notes and ask the release agent if it shipped."})
	add(storage.VoiceItem{Exchange: 2, At: second(65), HeardFrom: &from, HeardTo: &to, Kind: "call", Name: "file_issue", Status: "done"})
	add(storage.VoiceItem{Exchange: 2, At: second(66), Kind: "write", Act: "a1", Name: "file_issue", Status: "done", Target: "INFRA", Link: writeLink, Text: "Meeting notes, 2 December"})
	add(storage.VoiceItem{Exchange: 2, At: second(67), HeardFrom: &from, HeardTo: &to, Kind: "call", Name: "ask_agent", Status: "ok"})
	message := add(storage.VoiceItem{Exchange: 2, At: second(68), Kind: "message", Act: "a2", Name: "ask_agent", Status: "sent", Target: "session:release-agent", EventID: "evt-1", Text: "Ben asks: did the release ship?"})
	add(storage.VoiceItem{Exchange: 2, At: second(70), HeardFrom: &from, HeardTo: &to, Kind: "said", Text: "I filed INFRA-9 and asked the release agent."})
	add(storage.VoiceItem{Exchange: 3, At: second(120), Kind: "reply", EventID: "evt-2", ReplyTo: &message, Text: "<b>Shipped</b> at noon.", Held: true})
	add(storage.VoiceItem{Exchange: 3, At: second(125), Kind: "reply", EventID: "evt-3", Text: "Unrelated news.", Held: true})
	return store
}

// wantRecordPage is GET /api/sessions/{recordSession}/voice-record for
// voiceRecordStore(t, "dispatch://INFRA-9"), written by hand.
const wantRecordPage = `[
  {"session_id": "20261202090000", "exchange": 1, "at": "2026-12-02T09:00:05Z",
   "heard": [{"id": 1, "at": "2026-12-02T09:00:05Z", "text": "Wispr, what is happening with INFRA-1027?", "held": false}],
   "said": [{"id": 3, "at": "2026-12-02T09:00:08Z", "text": "INFRA-1027 is in review.", "held": false}],
   "calls": [{"id": 2, "at": "2026-12-02T09:00:06Z", "name": "dispatch_read", "status": "ok"}],
   "writes": [], "messages": [], "replies": []},
  {"session_id": "20261202090000", "exchange": 2, "at": "2026-12-02T09:01:04Z",
   "heard": [{"id": 4, "at": "2026-12-02T09:01:04Z", "text": "Wispr, file the notes and ask the release agent if it shipped.", "held": false}],
   "said": [{"id": 9, "at": "2026-12-02T09:01:10Z", "text": "I filed INFRA-9 and asked the release agent.", "held": false}],
   "calls": [
     {"id": 5, "at": "2026-12-02T09:01:05Z", "name": "file_issue", "status": "done"},
     {"id": 7, "at": "2026-12-02T09:01:07Z", "name": "ask_agent", "status": "ok"}],
   "writes": [{"id": 6, "at": "2026-12-02T09:01:06Z", "act": "a1", "name": "file_issue", "status": "done", "target": "INFRA",
     "link": "dispatch://INFRA-9", "text": "Meeting notes, 2 December",
     "left_the_unit": "This write left the unit: no delete on the Pi reaches it."}],
   "messages": [{"id": 8, "at": "2026-12-02T09:01:08Z", "act": "a2", "name": "ask_agent", "status": "sent", "target": "session:release-agent",
     "text": "Ben asks: did the release ship?",
     "left_the_unit": "This message left the unit: no delete on the Pi reaches it.",
     "replies": [{"id": 10, "at": "2026-12-02T09:02:00Z", "text": "<b>Shipped</b> at noon.", "held": true}]}],
   "replies": []},
  {"session_id": "20261202090000", "exchange": 3, "at": "2026-12-02T09:02:05Z",
   "heard": [], "said": [], "calls": [], "writes": [], "messages": [],
   "replies": [{"id": 11, "at": "2026-12-02T09:02:05Z", "text": "Unrelated news.", "held": true}]}
]`

// getVoiceRecord serves GET /api/sessions/{sessionID}/voice-record with the
// handler the unit runs.
func getVoiceRecord(t *testing.T, store SessionStore, sessionID string) *httptest.ResponseRecorder {
	t.Helper()
	h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil)
	if err != nil {
		t.Fatalf("Handler failed: %v", err)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/sessions/"+sessionID+"/voice-record", nil))
	return rr
}

// voiceRecordPage decodes a 200 answer as JSON values, so a field that is
// missing or misnamed shows.
func voiceRecordPage(t *testing.T, rr *httptest.ResponseRecorder) []any {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Type"); !strings.Contains(got, "application/json") {
		t.Fatalf("content type = %q, want application/json", got)
	}
	var page []any
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode %s: %v", rr.Body.String(), err)
	}
	return page
}

// recordDiff lists each way got, a decoded page or part of one, differs from
// want, each at its path; an entry of a list is named by its exchange, its
// act or its id, so a failure names the write or message it is about.
func recordDiff(path string, got, want any) []string {
	switch want := want.(type) {
	case map[string]any:
		got, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: got %#v, want an object", path, got)}
		}
		keys := map[string]bool{}
		for key := range want {
			keys[key] = true
		}
		for key := range got {
			keys[key] = true
		}
		names := make([]string, 0, len(keys))
		for key := range keys {
			names = append(names, key)
		}
		sort.Strings(names)
		var problems []string
		for _, key := range names {
			problems = append(problems, recordDiff(path+"."+key, got[key], want[key])...)
		}
		return problems
	case []any:
		got, ok := got.([]any)
		if !ok || len(got) != len(want) {
			return []string{fmt.Sprintf("%s: got %#v, want %d entries", path, got, len(want))}
		}
		var problems []string
		for i := range want {
			problems = append(problems, recordDiff(fmt.Sprintf("%s[%s]", path, entryName(want[i], i)), got[i], want[i])...)
		}
		return problems
	default:
		if !reflect.DeepEqual(got, want) {
			return []string{fmt.Sprintf("%s: got %#v, want %#v", path, got, want)}
		}
		return nil
	}
}

// entryName names an entry of the page: an exchange by its number and
// session, a write or message by its act, any other row by its id.
func entryName(entry any, i int) string {
	fields, _ := entry.(map[string]any)
	if exchange, ok := fields["exchange"]; ok {
		return fmt.Sprintf("exchange %v of %v", exchange, fields["session_id"])
	}
	if act, _ := fields["act"].(string); act != "" {
		return "act " + act
	}
	if id, ok := fields["id"]; ok {
		return fmt.Sprintf("row %v", id)
	}
	return fmt.Sprint(i)
}

// TestThePageShowsEachExchangesCallsWritesAndReplies fails if GET
// /api/sessions/{id}/voice-record leaves out, misnames or misplaces anything
// the session's page shows of an exchange: what the room said and what the
// voice said, each call with its status, each write with its link and each
// message with its reply (a reply that answers no message of the page
// stands in its own exchange). Its control: the same record with the write's
// link left off fails the check, which names that write.
func TestThePageShowsEachExchangesCallsWritesAndReplies(t *testing.T) {
	var want []any
	if err := json.Unmarshal([]byte(wantRecordPage), &want); err != nil {
		t.Fatal(err)
	}

	got := voiceRecordPage(t, getVoiceRecord(t, voiceRecordStore(t, "dispatch://INFRA-9"), recordSession))
	if problems := recordDiff("page", got, want); len(problems) != 0 {
		t.Errorf("the voice record page differs from the record:\n%s", strings.Join(problems, "\n"))
	}

	unlinked := voiceRecordPage(t, getVoiceRecord(t, voiceRecordStore(t, ""), recordSession))
	problems := recordDiff("page", unlinked, want)
	if !slices.ContainsFunc(problems, func(problem string) bool {
		return strings.Contains(problem, "writes[act a1].link")
	}) {
		t.Errorf("control: a page whose write a1 has no link passed, or failed without naming it: %q", problems)
	}
}

// TestThePageClearsHeldRepliesWhenSessionEnds checks both a reply attached to
// a message and an unrelated reply on the page before and after the session
// ends. Its control compares the ended page to the live page's held values.
func TestThePageClearsHeldRepliesWhenSessionEnds(t *testing.T) {
	if n := strings.Count(wantRecordPage, `"held": true`); n != 2 {
		t.Fatalf("control: live page fixture has %d held replies, want 2", n)
	}
	var live, ended []any
	if err := json.Unmarshal([]byte(wantRecordPage), &live); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(wantRecordPage, `"held": true`, `"held": false`)), &ended); err != nil {
		t.Fatal(err)
	}

	store := voiceRecordStore(t, "dispatch://INFRA-9")
	before := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
	if problems := recordDiff("page", before, live); len(problems) != 0 {
		t.Fatalf("live voice record page differs from the record:\n%s", strings.Join(problems, "\n"))
	}
	if err := store.EndSession(recordSession, recordStart.Add(600*time.Second), "", ""); err != nil {
		t.Fatal(err)
	}
	after := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
	if problems := recordDiff("page", after, ended); len(problems) != 0 {
		t.Errorf("ended voice record page differs from the record:\n%s", strings.Join(problems, "\n"))
	}
	problems := recordDiff("page", after, live)
	for _, path := range []string{"messages[act a2].replies[row 10].held", "replies[row 11].held"} {
		if !slices.ContainsFunc(problems, func(problem string) bool { return strings.Contains(problem, path) }) {
			t.Errorf("control: comparing the ended page to the live page did not detect %s: %q", path, problems)
		}
	}
}

// TestThePageSaysAWriteOrMessageLeftTheUnit fails if a write or a message on
// the session's page does not say that no delete on the Pi reaches it, or if
// a row that stays on the unit (heard, said, a call, a reply) says it left.
// The check fails as well when it found no write and no message to read.
func TestThePageSaysAWriteOrMessageLeftTheUnit(t *testing.T) {
	page := voiceRecordPage(t, getVoiceRecord(t, voiceRecordStore(t, "dispatch://INFRA-9"), recordSession))

	left := map[string]int{}
	var check func(where, kind string, rows any)
	check = func(where, kind string, rows any) {
		list, _ := rows.([]any)
		for i, row := range list {
			fields, _ := row.(map[string]any)
			at := fmt.Sprintf("%s %s[%s]", where, kind, entryName(row, i))
			note, says := fields["left_the_unit"].(string)
			switch kind {
			case "writes", "messages":
				if !strings.Contains(note, "no delete on the Pi reaches it") {
					t.Errorf("%s: left_the_unit = %q, want it to say that no delete on the Pi reaches it", at, note)
				}
				left[kind]++
			default:
				if says {
					t.Errorf("%s stays on the unit, but says %q", at, note)
				}
			}
			if kind == "messages" {
				check(at, "replies", fields["replies"])
			}
		}
	}
	for i, exchange := range page {
		fields, _ := exchange.(map[string]any)
		for _, kind := range []string{"heard", "said", "calls", "writes", "messages", "replies"} {
			check(entryName(exchange, i), kind, fields[kind])
		}
	}
	if left["writes"] != 1 || left["messages"] != 1 {
		t.Fatalf("control: the check read %d writes and %d messages, want 1 of each: it saw nothing to judge", left["writes"], left["messages"])
	}
}

// voiceRecordStubStore holds ended sessions s1 and quiet, and merged session
// m with sources a and b; items are each session's record.
func voiceRecordStubStore(items map[string][]storage.VoiceItem) *apiStoreStub {
	sessions := map[string]storage.Session{}
	for _, id := range []string{"s1", "quiet", "m"} {
		sessions[id] = storage.Session{ID: id, Status: storage.SessionEnded}
	}
	for _, id := range []string{"a", "b"} {
		sessions[id] = storage.Session{ID: id, Status: storage.SessionMerged, MergedInto: "m"}
	}
	return &apiStoreStub{
		sessions:         sessions,
		sourceSessionIDs: map[string][]string{"m": {"a", "b"}},
		voiceItems:       items,
	}
}

// TestOnlyAWriteOrMessageThatLeftTheUnitSaysSo fails if the page says that
// no delete on the Pi reaches a write or a message that never left the unit
// (held in its window, cancelled, refused, unreachable, or an error, or one
// with no link or Envoy event id to show it reached Dispatch or Envoy), or
// does not say it of one that left. Each row is named by its act.
func TestOnlyAWriteOrMessageThatLeftTheUnitSaysSo(t *testing.T) {
	var rowID int64
	act := func(kind, id, status, link, eventID string) storage.VoiceItem {
		rowID++
		return storage.VoiceItem{ID: rowID, SessionID: "s1", Exchange: 1, At: recordStart.Add(time.Duration(rowID) * time.Second), Kind: kind, Act: id, Name: "file_issue", Status: status, Link: link, EventID: eventID, Text: "words of " + id}
	}
	left := map[string]bool{
		"a1": true, "a2": false, "a3": false, "a4": false, "a5": false, "a6": false,
		"a7": true, "a8": false, "a9": false, "b1": false, "b2": false,
	}
	store := voiceRecordStubStore(map[string][]storage.VoiceItem{"s1": {
		act("write", "a1", "ok", "dispatch://INFRA-9", ""),
		act("write", "a2", "held", "", ""),
		act("write", "a3", "cancelled", "", ""),
		act("write", "a4", "error", "", ""),
		act("write", "a5", "refused", "", ""),
		act("write", "a6", "ok", "", ""),
		act("message", "a7", "ok", "", "evt-7"),
		act("message", "a8", "refused", "", ""),
		act("message", "a9", "unreachable", "", ""),
		act("message", "b1", "error", "", ""),
		act("message", "b2", "cancelled", "", "evt-b2"),
	}})

	page := voiceRecordPage(t, getVoiceRecord(t, store, "s1"))
	if len(page) != 1 {
		t.Fatalf("page = %v, want one exchange", page)
	}
	exchange, _ := page[0].(map[string]any)
	seen := map[string]bool{}
	for _, kind := range []string{"writes", "messages"} {
		rows, _ := exchange[kind].([]any)
		for _, row := range rows {
			fields, _ := row.(map[string]any)
			id, _ := fields["act"].(string)
			seen[id] = true
			note, says := fields["left_the_unit"].(string)
			switch {
			case left[id] && !strings.Contains(note, "no delete on the Pi reaches it"):
				t.Errorf("%s act %s (status %v) left the unit, but left_the_unit = %q", kind, id, fields["status"], note)
			case !left[id] && says:
				t.Errorf("%s act %s (status %v) never left the unit, but says %q", kind, id, fields["status"], note)
			}
		}
	}
	if len(seen) != len(left) {
		t.Fatalf("control: the check read acts %v, want all %d of the record", seen, len(left))
	}
}

// TestTheVoiceRecordOfAMergedSessionIncludesItsSources fails if a merged
// session's page leaves out the exchanges of the sessions merged into it,
// whose page it now is, or lists them out of the order they happened.
func TestTheVoiceRecordOfAMergedSessionIncludesItsSources(t *testing.T) {
	heard := func(sessionID string, exchange, minute int) storage.VoiceItem {
		at := recordStart.Add(time.Duration(minute) * time.Minute)
		return storage.VoiceItem{ID: int64(100*exchange + minute), SessionID: sessionID, Exchange: exchange, At: at, HeardFrom: &at, HeardTo: &at, Kind: "heard", Text: sessionID + " words"}
	}
	store := voiceRecordStubStore(map[string][]storage.VoiceItem{
		"m": {heard("m", 1, 3)},
		"a": {heard("a", 1, 0), heard("a", 2, 4)},
		"b": {heard("b", 1, 1)},
	})

	var order []string
	for _, exchange := range voiceRecordPage(t, getVoiceRecord(t, store, "m")) {
		fields, _ := exchange.(map[string]any)
		order = append(order, fmt.Sprintf("%v/%v", fields["session_id"], fields["exchange"]))
	}
	if want := []string{"a/1", "b/1", "m/1", "a/2"}; !slices.Equal(order, want) {
		t.Fatalf("exchanges = %v, want %v, as they happened", order, want)
	}
}

// TestTheVoiceRecordRouteAnswersAsTheOtherSessionRoutesDo fails if a session
// with no record answers anything but an empty JSON list, an unknown session
// anything but the JSON 404, an id not of a session's form anything but 403,
// or a record the store cannot read anything but a 500 that says so.
func TestTheVoiceRecordRouteAnswersAsTheOtherSessionRoutesDo(t *testing.T) {
	if rr := getVoiceRecord(t, voiceRecordStubStore(nil), "quiet"); rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Errorf("a session with no record: %d %s, want 200 []", rr.Code, rr.Body.String())
	}
	if rr := getVoiceRecord(t, voiceRecordStubStore(nil), "gone"); rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "get session: ") {
		t.Errorf("an unknown session: %d %s, want the JSON 404 of a missing session", rr.Code, rr.Body.String())
	}
	if rr := getVoiceRecord(t, voiceRecordStubStore(nil), "bad.id"); rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "invalid session id") {
		t.Errorf("an invalid session id: %d %s, want 403 invalid session id", rr.Code, rr.Body.String())
	}
	failing := voiceRecordStubStore(nil)
	failing.voiceItemsErr = errors.New("database is locked")
	if rr := getVoiceRecord(t, failing, "s1"); rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "database is locked") {
		t.Errorf("a record the store cannot read: %d %s, want 500 saying why", rr.Code, rr.Body.String())
	}
}

// TestTheVoiceRecordNeedsTheAuthToken fails if a session's record, the
// agents' replies as they wrote them included, is served without the unit's
// auth token, or is not served with it.
func TestTheVoiceRecordNeedsTheAuthToken(t *testing.T) {
	h, err := piHandler(testStaticFS(t), NewHub(), voiceRecordStore(t, "dispatch://INFRA-9"), &ControlHooks{}, "secret123", nil)
	if err != nil {
		t.Fatal(err)
	}
	get := func(password string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+recordSession+"/voice-record", nil)
		if password != "" {
			req.SetBasicAuth("ghost-wispr", password)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	for _, password := range []string{"", "wrong"} {
		if rr := get(password); rr.Code != http.StatusUnauthorized || strings.Contains(rr.Body.String(), "Shipped") {
			t.Fatalf("password %q: status = %d body %s, want 401 and no reply", password, rr.Code, rr.Body.String())
		}
	}
	if rr := get("secret123"); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Shipped") {
		t.Fatalf("with the token: status = %d body %s, want 200 and the agent's reply", rr.Code, rr.Body.String())
	}
}

// TestTheVoiceRecordOnTheUnitsStoreGoesWithTheSessionDelete fails if, on the
// unit's SQLite store, a merged session's page does not list the messages
// its sources sent agents with the replies as written, or if any of them is
// still served or kept once the session is deleted.
func TestTheVoiceRecordOnTheUnitsStoreGoesWithTheSessionDelete(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	sources := []string{"20261119090000", "20261119093000"}
	for i, id := range sources {
		at := recordStart.Add(time.Duration(i) * 30 * time.Minute)
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		message, _, err := store.AddVoiceItem(storage.VoiceItem{SessionID: id, Exchange: 1, At: at.Add(time.Minute), Kind: "message", Name: "ask_agent", Status: "ok", Target: "session:agent-7", EventID: "evt-" + id})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.AddVoiceItem(storage.VoiceItem{SessionID: id, Exchange: 1, At: at.Add(2 * time.Minute), Kind: "reply", ReplyTo: &message, Text: "Answer in " + id + ": <b>x</b>"}); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(20*time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	const merged = "20261119090000-merged"
	if err := store.MergeSessions(merged, sources, recordStart, recordStart.Add(50*time.Minute)); err != nil {
		t.Fatal(err)
	}
	cfgStore := newTestConfigStore(t)
	if err := cfgStore.Update(func(cfg *config.Config) { cfg.AudioDir = t.TempDir() }); err != nil {
		t.Fatal(err)
	}
	h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil, cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	serve := func(method string) *httptest.ResponseRecorder {
		path := "/api/sessions/" + merged
		if method == http.MethodGet {
			path += "/voice-record"
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(method, path, nil))
		return rr
	}

	var replies []any
	for _, exchange := range voiceRecordPage(t, serve(http.MethodGet)) {
		messages, _ := exchange.(map[string]any)["messages"].([]any)
		for _, message := range messages {
			for _, reply := range message.(map[string]any)["replies"].([]any) {
				replies = append(replies, reply.(map[string]any)["text"])
			}
		}
	}
	if want := []any{"Answer in " + sources[0] + ": <b>x</b>", "Answer in " + sources[1] + ": <b>x</b>"}; !reflect.DeepEqual(replies, want) {
		t.Fatalf("the merged session's replies = %v, want %v, its two sources' answers as written, oldest first", replies, want)
	}

	if rr := serve(http.MethodDelete); rr.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rr.Code, rr.Body.String())
	}
	if rr := serve(http.MethodGet); rr.Code != http.StatusNotFound {
		t.Fatalf("the record of the deleted session: status = %d, want 404; body %s", rr.Code, rr.Body.String())
	}
	for _, id := range append([]string{merged}, sources...) {
		if left, err := store.VoiceItems(id); err != nil || len(left) != 0 {
			t.Errorf("the record of %s after the delete = %v (%v), want none", id, left, err)
		}
	}
}

// TestOpenAPISpecDocumentsTheVoiceRecord fails if the route is not in the
// API's description, its answers or an exchange's lists are not documented,
// the description does not say that no delete on the Pi reaches a write or a
// message that left the unit, or left_the_unit is documented as always there.
func TestOpenAPISpecDocumentsTheVoiceRecord(t *testing.T) {
	get, _ := dig(t, OpenAPISpec(), "paths", "/api/sessions/{id}/voice-record", "get").(map[string]any)
	if get == nil {
		t.Fatal("GET /api/sessions/{id}/voice-record is not in the OpenAPI spec")
	}
	if description, _ := get["description"].(string); !strings.Contains(description, "no delete on the Pi reaches") {
		t.Errorf("description %q does not say that no delete on the Pi reaches a write or a message", description)
	}
	responses, _ := get["responses"].(map[string]any)
	for _, code := range []string{"200", "403", "404"} {
		if _, found := responses[code]; !found {
			t.Errorf("responses = %v, want %s documented", responses, code)
		}
	}
	exchange, _ := dig(t, responses, "200", "content", "application/json", "schema", "items", "properties").(map[string]any)
	for _, field := range []string{"session_id", "exchange", "at", "heard", "said", "calls", "writes", "messages", "replies"} {
		if _, found := exchange[field]; !found {
			t.Errorf("an exchange's properties = %v, want %s", exchange, field)
		}
	}
	for list, fields := range map[string][]string{
		"writes":   {"act", "status", "reason", "target", "link", "left_the_unit"},
		"messages": {"act", "status", "target", "left_the_unit", "replies"},
		"calls":    {"name", "status"},
	} {
		properties, _ := dig(t, exchange, list, "items", "properties").(map[string]any)
		for _, field := range fields {
			if _, found := properties[field]; !found {
				t.Errorf("%s properties = %v, want %s", list, properties, field)
			}
		}
	}
	// left_the_unit is there only for a write or a message that left.
	for _, list := range []string{"writes", "messages"} {
		required, _ := dig(t, exchange, list, "items", "required").([]string)
		if len(required) == 0 || slices.Contains(required, "left_the_unit") {
			t.Errorf("%s required = %v, want the fields every row has, without left_the_unit", list, required)
		}
	}
}

func TestWriteReasonAppearsInTheRecordPage(t *testing.T) {
	store := voiceRecordStore(t, "dispatch://INFRA-9")
	if err := store.SetVoiceItem(6, storage.VoiceItemUpdate{Status: "error", Reason: "DENIED"}); err != nil {
		t.Fatal(err)
	}
	page := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
	exchange := page[1].(map[string]any)
	write := exchange["writes"].([]any)[0].(map[string]any)
	if write["reason"] != "DENIED" || write["text"] != "Meeting notes, 2 December" {
		t.Fatalf("write: %#v", write)
	}
}
