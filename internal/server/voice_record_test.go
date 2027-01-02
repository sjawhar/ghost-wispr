package server

import (
	"context"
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
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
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
   "said": [{"id": 3, "at": "2026-12-02T09:00:08Z", "text": "INFRA-1027 is in review.", "held": false}], "held": [],
   "calls": [{"id": 2, "at": "2026-12-02T09:00:06Z", "name": "dispatch_read", "status": "ok"}],
   "writes": [], "messages": [], "replies": []},
  {"session_id": "20261202090000", "exchange": 2, "at": "2026-12-02T09:01:04Z",
   "heard": [{"id": 4, "at": "2026-12-02T09:01:04Z", "text": "Wispr, file the notes and ask the release agent if it shipped.", "held": false}],
   "said": [{"id": 9, "at": "2026-12-02T09:01:10Z", "text": "I filed INFRA-9 and asked the release agent.", "held": false}], "held": [],
   "calls": [
     {"id": 5, "at": "2026-12-02T09:01:05Z", "name": "file_issue", "status": "done"},
     {"id": 7, "at": "2026-12-02T09:01:07Z", "name": "ask_agent", "status": "ok"}],
   "writes": [{"id": 6, "at": "2026-12-02T09:01:06Z", "act": "a1", "name": "file_issue", "status": "done", "target": "INFRA",
     "link": "dispatch://INFRA-9", "text": "Meeting notes, 2 December", "arguments": "",
     "left_the_unit": "This write left the unit: no delete on the Pi reaches it."}],
   "messages": [{"id": 8, "at": "2026-12-02T09:01:08Z", "act": "a2", "name": "ask_agent", "status": "sent", "target": "session:release-agent",
     "text": "Ben asks: did the release ship?", "arguments": "",
     "left_the_unit": "This message left the unit: no delete on the Pi reaches it.",
     "replies": [{"id": 10, "at": "2026-12-02T09:02:00Z", "text": "<b>Shipped</b> at noon.", "held": true}]}],
   "replies": []},
  {"session_id": "20261202090000", "exchange": 3, "at": "2026-12-02T09:02:05Z",
   "heard": [], "said": [], "held": [], "calls": [], "writes": [], "messages": [],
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

func TestVoiceRecordSeparatesUncertainSpeechAfterSessionEnd(t *testing.T) {
	store := voiceRecordStore(t, "dispatch://INFRA-9")
	from, to := recordStart.Add(2*time.Minute), recordStart.Add(2*time.Minute+time.Second)
	_, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: recordSession, Exchange: 4, At: to, HeardFrom: &from, HeardTo: &to,
		Kind: "said", Text: "unconfirmed words", Status: "delivery_unknown",
	})
	if err != nil || !inserted {
		t.Fatalf("add unconfirmed speech: inserted=%t err=%v", inserted, err)
	}
	if err := store.EndSession(recordSession, to.Add(time.Minute), "", "session_ended"); err != nil {
		t.Fatal(err)
	}
	rr := getVoiceRecord(t, store, recordSession)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var page []struct {
		Said []struct {
			Text string `json:"text"`
		} `json:"said"`
		Uncertain []struct {
			Text string `json:"text"`
		} `json:"uncertain"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	var found, heardControl bool
	for _, exchange := range page {
		for _, said := range exchange.Said {
			if said.Text == "unconfirmed words" {
				t.Error("unconfirmed speech was presented as heard")
			}
			heardControl = heardControl || said.Text == "INFRA-1027 is in review."
		}
		for _, unknown := range exchange.Uncertain {
			found = found || unknown.Text == "unconfirmed words"
		}
	}
	if !found || !heardControl {
		t.Fatalf("unconfirmed speech found=%t, normal said control found=%t", found, heardControl)
	}
}

// TestThePageShowsSaidWordsWithoutTheirEdgeSpaces fails if a said row the
// record keeps with the spaces GPT-Live sent around its words reaches the
// page with them, heard, held or not confirmed: the page keeps spaces as said.
// It fails too if a row of spaces alone shows, as a line with no words or an
// exchange of its own.
func TestThePageShowsSaidWordsWithoutTheirEdgeSpaces(t *testing.T) {
	store := voiceRecordStore(t, "dispatch://INFRA-9")
	from, to := recordStart.Add(2*time.Minute), recordStart.Add(2*time.Minute+time.Second)
	add := func(exchange int, text, status string) {
		t.Helper()
		if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{
			SessionID: recordSession, Exchange: exchange, At: to, HeardFrom: &from, HeardTo: &to,
			Kind: "said", Text: text, Status: status, Held: status == storage.VoiceDeliveryHeld,
		}); err != nil || !inserted {
			t.Fatalf("add said %q of status %q: inserted=%t err=%v", text, status, inserted, err)
		}
	}
	for _, status := range []string{"", storage.VoiceDeliveryHeld, storage.VoiceDeliveryUnknown} {
		add(4, "  It ships Friday. ", status)
		add(4, " ", status)
		add(5, " ", status)
	}
	rr := getVoiceRecord(t, store, recordSession)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	type words struct {
		Text string `json:"text"`
	}
	var page []struct {
		Exchange  int     `json:"exchange"`
		Said      []words `json:"said"`
		Held      []words `json:"held"`
		Uncertain []words `json:"uncertain"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, exchange := range page {
		if exchange.Exchange == 5 {
			t.Fatalf("an exchange of spaces alone shows: %+v", exchange)
		}
		if exchange.Exchange != 4 {
			continue
		}
		for _, list := range [][]words{exchange.Said, exchange.Held, exchange.Uncertain} {
			for _, w := range list {
				got = append(got, w.Text)
			}
		}
	}
	if want := []string{"It ships Friday.", "It ships Friday.", "It ships Friday."}; !slices.Equal(got, want) {
		t.Fatalf("the page shows the said words as %q, want %q", got, want)
	}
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
	for _, field := range []string{"session_id", "exchange", "at", "heard", "said", "held", "uncertain", "calls", "writes", "messages", "replies"} {
		if _, found := exchange[field]; !found {
			t.Errorf("an exchange's properties = %v, want %s", exchange, field)
		}
	}
	required, _ := dig(t, responses, "200", "content", "application/json", "schema", "items", "required").([]string)
	if len(required) == 0 || slices.Contains(required, "uncertain") {
		t.Errorf("exchange required = %v, want uncertain optional", required)
	}
	for list, fields := range map[string][]string{
		"held":      {"text", "held"},
		"uncertain": {"text", "held", "pending"},
		"writes":    {"act", "status", "reason", "target", "link", "arguments", "left_the_unit"},
		"messages":  {"act", "status", "reason", "target", "arguments", "left_the_unit", "replies"},
		"calls":     {"name", "status"},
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
	if err := store.SetVoiceItem(6, &storage.VoiceItemUpdate{Status: "error", Reason: "DENIED"}); err != nil {
		t.Fatal(err)
	}
	page := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
	exchange := page[1].(map[string]any)
	write := exchange["writes"].([]any)[0].(map[string]any)
	if write["reason"] != "DENIED" || write["text"] != "Meeting notes, 2 December" {
		t.Fatalf("write: %#v", write)
	}
}

type recordArgumentWriter struct{}

func (recordArgumentWriter) CreateIssue(context.Context, dispatch.NewIssue) (dispatch.Created, error) {
	return dispatch.Created{}, nil
}
func (recordArgumentWriter) Comment(context.Context, string, string) (dispatch.Created, error) {
	return dispatch.Created{}, nil
}
func (recordArgumentWriter) OpenAsk(context.Context, string, dispatch.NewAsk) (dispatch.Created, error) {
	return dispatch.Created{}, nil
}
func (recordArgumentWriter) DeleteComment(context.Context, string) error      { return nil }
func (recordArgumentWriter) RetractAsk(context.Context, string) error         { return nil }
func (recordArgumentWriter) CloseIssue(context.Context, string, string) error { return nil }

// A model's supplied arguments must survive admission, SQLite and the page,
// rather than being reconstructed from the normalized write or its sent text.
func TestWriteArgumentsReachTheRecordPage(t *testing.T) {
	store := voiceRecordStore(t, "dispatch://INFRA-9")
	people := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/people" {
			t.Errorf("unexpected people request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`[{"name":null,"email":"ben@example.com"}]`))
	}))
	defer people.Close()
	records, err := dispatch.NewClient(people.URL, "token", people.Client())
	if err != nil {
		t.Fatal(err)
	}
	set := tools.New(&tools.Config{
		Store: store, Writer: recordArgumentWriter{}, Records: records,
		Summarize: func(context.Context, string, string) (string, error) { return "notes", nil },
		NamesProject: func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			return tools.ProjectNamed, nil
		},
	})
	if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: recordSession, Exchange: 9, At: recordStart, Kind: "write",
		Act: "previous", Name: "comment", Status: "ok", Link: "dispatch://INFRA-9/comment/old",
	}); err != nil || !inserted {
		t.Fatalf("undo control: insert previous write: %v, %v", inserted, err)
	}
	cases := []struct{ name, args string }{
		{"file_issue", `{"project":" INFRA ","title":" Release ","body":" Body ","parent":" INFRA-8 ","requester":" Ben ","extra":{"items":[1,true]}}`},
		{"comment", ` { "issue":" INFRA-9 ", "body":" comment ", "requester":" Jo ", "duplicate":1, "duplicate":2 } `},
		{"ask_person", `{"issue":" INFRA-9 ","person":" ben@example.com ","question":" why? ","requester":" Jo "}`},
		{"put_notes", `{"issue":" INFRA-9 ","requester":" Jo "}`},
		{"undo", `{"act":" previous "}`},
	}
	for i, tc := range cases {
		result := set.Run(context.Background(), tools.Call{
			ID: fmt.Sprintf("args-%d", i), Name: tc.name, Args: json.RawMessage(tc.args),
			SessionID: recordSession, Exchange: 20 + i, At: recordStart.Add(time.Duration(i) * time.Second),
		})
		if result.Status != tools.StatusOK {
			t.Fatalf("%s was not made: %+v", tc.name, result)
		}
	}
	page := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
	found := map[string]string{}
	for _, entry := range page {
		for _, value := range entry.(map[string]any)["writes"].([]any) {
			row := value.(map[string]any)
			if row["arguments"] != "" {
				found[row["name"].(string)] = row["arguments"].(string)
			}
		}
	}
	for _, tc := range cases {
		if found[tc.name] != tc.args {
			t.Errorf("%s arguments = %q, want %q", tc.name, found[tc.name], tc.args)
		}
	}
}

// A late write's call row exposes even empty or malformed arguments, while
// an older call with no arguments keeps the field absent.
func TestLateWriteCallArgumentsAppearOnlyWhenPresent(t *testing.T) {
	store := voiceRecordStore(t, "")
	for _, tc := range []struct {
		exchange int
		value    *string
	}{{60, nil}, {61, new(string)}, {62, pointerTo(` {"project":"Smoke","body":"unfinished"`)}} {
		id, inserted, err := store.AddVoiceItem(storage.VoiceItem{
			SessionID: recordSession, Exchange: tc.exchange, At: recordStart,
			Kind: "call", Name: "file_issue", Status: "refused",
		})
		if err != nil || !inserted {
			t.Fatalf("insert call %d: %d %v %v", tc.exchange, id, inserted, err)
		}
		if tc.value != nil {
			if _, err := store.DB().Exec(`UPDATE voice_record SET arguments = ? WHERE id = ?`, *tc.value, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	page := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
	seen := map[int]bool{}
	for _, entry := range page {
		exchange := entry.(map[string]any)
		n := int(exchange["exchange"].(float64))
		if n < 60 || n > 62 {
			continue
		}
		calls := exchange["calls"].([]any)
		if len(calls) != 1 {
			t.Fatalf("exchange %d calls: %#v", n, calls)
		}
		args, present := calls[0].(map[string]any)["arguments"]
		switch n {
		case 60:
			if present {
				t.Errorf("old call has invented arguments: %#v", args)
			}
		case 61:
			if !present || args != "" {
				t.Errorf("empty argument = %#v present=%t", args, present)
			}
		case 62:
			if !present || args != ` {"project":"Smoke","body":"unfinished"` {
				t.Errorf("malformed argument = %#v present=%t", args, present)
			}
		}
		seen[n] = true
	}
	if len(seen) != 3 {
		t.Fatalf("call rows missing from API: %+v", seen)
	}
}

func pointerTo(value string) *string { return &value }

// An empty model call is still a recorded argument string, not a missing value.
// Rows from before the argument column stay NULL.
func TestEmptyWriteArgumentsAreStoredAsText(t *testing.T) {
	store := voiceRecordStore(t, "")
	legacyID, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: recordSession, Exchange: 49, At: recordStart, Kind: "write",
		Act: "legacy-empty", Name: "comment", Status: "ok",
	})
	if err != nil || !inserted {
		t.Fatalf("insert old row: %d %v %v", legacyID, inserted, err)
	}
	if _, err := store.DB().Exec(`UPDATE voice_record SET arguments = NULL WHERE id = ?`, legacyID); err != nil {
		t.Fatal(err)
	}
	set := tools.New(&tools.Config{Store: store, Writer: recordArgumentWriter{}, Agents: recordArgumentAgents{}})
	for _, tc := range []struct {
		name     string
		exchange int
	}{{"file_issue", 50}, {"ask_agent", 51}} {
		result := set.Run(context.Background(), tools.Call{ID: tc.name, Name: tc.name,
			Args: json.RawMessage(""), SessionID: recordSession, Exchange: tc.exchange, At: recordStart})
		if result.Status != tools.StatusRefused {
			t.Fatalf("empty %s: %+v", tc.name, result)
		}
	}
	for _, tc := range []struct {
		exchange int
		kind     string
		wantType string
	}{{49, "write", "null"}, {50, "write", "text"}, {51, "message", "text"}} {
		var typ, value string
		err := store.DB().QueryRow(`SELECT typeof(arguments), COALESCE(arguments, '') FROM voice_record WHERE session_id = ? AND exchange = ? AND kind = ?`, recordSession, tc.exchange, tc.kind).Scan(&typ, &value)
		if err != nil || typ != tc.wantType || value != "" {
			t.Errorf("exchange %d: SQLite arguments type=%q value=%q error=%v; want %s and empty", tc.exchange, typ, value, err, tc.wantType)
		}
	}
	page := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
	found := map[int]bool{}
	for _, entry := range page {
		exchange := entry.(map[string]any)
		n := int(exchange["exchange"].(float64))
		field := map[int]string{50: "writes", 51: "messages"}[n]
		if field == "" {
			continue
		}
		rows := exchange[field].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["arguments"] != "" {
			t.Fatalf("empty call API record: %#v", rows)
		}
		found[n] = true
	}
	if !found[50] || !found[51] {
		t.Fatalf("empty calls missing from the voice-record API: %+v", found)
	}
}

func TestRefusedWritesKeepSuppliedArguments(t *testing.T) {
	store := voiceRecordStore(t, "")
	const secret = "supplied-value-9c3e"
	set := tools.New(&tools.Config{Store: store, Writer: recordArgumentWriter{}})
	// file_issue is refused for its missing project: a title alone, with no
	// description, files the issue.
	bad := set.Run(context.Background(), tools.Call{ID: "bad", Name: "file_issue",
		Args:      json.RawMessage(`{"project":"","title":"` + secret + `","body":"a description"}`),
		SessionID: recordSession, Exchange: 50, At: recordStart})
	if bad.Status != tools.StatusRefused {
		t.Fatalf("validation control: %+v", bad)
	}
	missing := set.Run(context.Background(), tools.Call{ID: "missing-issue", Name: "comment",
		Args:      json.RawMessage(`{"issue":"","body":"` + secret + `"}`),
		SessionID: recordSession, Exchange: 51, At: recordStart})
	if missing.Status != tools.StatusRefused {
		t.Fatalf("missing-issue control: %+v", missing)
	}
	page := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
	encoded, err := json.Marshal(page)
	if err != nil || !strings.Contains(string(encoded), secret) {
		t.Fatalf("supplied value missing from API: %s (%v)", encoded, err)
	}
	var refused int
	for _, entry := range page {
		for _, value := range entry.(map[string]any)["writes"].([]any) {
			row := value.(map[string]any)
			if row["status"] == "refused" {
				refused++
				args, ok := row["arguments"].(string)
				if !ok || !strings.Contains(args, secret) {
					t.Errorf("refused write arguments: %#v", row)
				}
			}
		}
	}
	if refused != 2 {
		t.Fatalf("got %d refused writes, want the file_issue and comment validation refusals", refused)
	}
}

type recordArgumentAgents struct{}

func (recordArgumentAgents) ID() string { return "unit" }
func (recordArgumentAgents) Lookup(context.Context, string) (envoy.SessionInfo, error) {
	return envoy.SessionInfo{}, nil
}
func (recordArgumentAgents) Sessions(context.Context, string, string) ([]envoy.ListedSession, error) {
	return nil, nil
}
func (recordArgumentAgents) Role(context.Context, string) (envoy.RoleHolder, error) {
	return envoy.RoleHolder{}, nil
}
func (recordArgumentAgents) Send(context.Context, *envoy.SendRequest) (envoy.SendResult, error) {
	return envoy.SendResult{EventID: "event-message", RecipientState: envoy.StateLive}, nil
}
func (recordArgumentAgents) Publish(context.Context, *envoy.PublishRequest) (envoy.PublishResult, error) {
	return envoy.PublishResult{}, nil
}

func TestAgentMessageArgumentsReachTheRecordPageEvenWhenRefused(t *testing.T) {
	store := voiceRecordStore(t, "")
	set := tools.New(&tools.Config{Store: store, Agents: recordArgumentAgents{}})
	for i, tc := range []struct {
		name, args string
		status     tools.Status
	}{
		{"ask_agent", `{"target":" worker ","text":" check agent-secret-498 ","extra":3}`, tools.StatusOK},
		{"tell_agent", `{"target":" worker ","text":" update "}`, tools.StatusOK},
		{"ask_agent", `{"target":"","text":"not sent"}`, tools.StatusRefused},
	} {
		result := set.Run(context.Background(), tools.Call{ID: fmt.Sprint(i), Name: tc.name,
			Args: json.RawMessage(tc.args), SessionID: recordSession, Exchange: 60 + i, At: recordStart})
		if result.Status != tc.status {
			t.Fatalf("%s = %+v, want %s", tc.name, result, tc.status)
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if result := set.Run(cancelled, tools.Call{ID: "cancelled", Name: "tell_agent",
		Args:      json.RawMessage(`{"target":"worker","text":"cancelled before sending"}`),
		SessionID: recordSession, Exchange: 70, At: recordStart}); result.Status != tools.StatusCancelled {
		t.Fatalf("cancelled control: %+v", result)
	}
	page := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
	encoded, err := json.Marshal(page)
	if err != nil || !strings.Contains(string(encoded), "agent-secret-498") {
		t.Fatalf("agent argument missing from API: %s (%v)", encoded, err)
	}
	var got []map[string]any
	for _, entry := range page {
		for _, value := range entry.(map[string]any)["messages"].([]any) {
			row := value.(map[string]any)
			if row["arguments"] != "" {
				got = append(got, row)
			}
		}
	}
	if len(got) != 4 {
		t.Fatalf("got %d message argument records, want 4: %#v", len(got), got)
	}
	var cancelledRows int
	for _, row := range got {
		var args map[string]any
		if err := json.Unmarshal([]byte(row["arguments"].(string)), &args); err != nil {
			t.Fatalf("decode arguments: %v", err)
		}
		if row["name"] == "ask_agent" && row["status"] == "ok" && args["text"] != " check agent-secret-498 " {
			t.Errorf("agent arguments changed: %#v", args)
		}
		if args["text"] == "cancelled before sending" {
			if row["status"] == "cancelled" && args["target"] == "worker" {
				cancelledRows++
			}
			continue
		}
		if args["text"] == nil || (row["status"] == "refused" && args["target"] != "") ||
			(row["status"] == "ok" && args["target"] != " worker ") {
			t.Errorf("message arguments or status lost: %#v", row)
		}
	}
	if cancelledRows != 1 {
		t.Fatalf("arguments of an agent message cancelled before sending not recorded: %#v", got)
	}
}

// blockingAgents holds each send until release is closed, and says on
// entered when one arrived.
type blockingAgents struct {
	recordArgumentAgents
	entered chan struct{}
	release chan struct{}
}

func (a blockingAgents) Send(ctx context.Context, r *envoy.SendRequest) (envoy.SendResult, error) {
	a.entered <- struct{}{}
	<-a.release
	return a.recordArgumentAgents.Send(ctx, r)
}

// TestARejectedMessageShowsItsReasonInTheRecordPage is Sol's probe of PR
// #269: a tell_agent whose call ID is still sending is refused, and the page
// shows that row's reason; so does a message refused for its missing text.
// The message that was sent shows none.
func TestARejectedMessageShowsItsReasonInTheRecordPage(t *testing.T) {
	store := voiceRecordStore(t, "")
	agents := blockingAgents{entered: make(chan struct{}, 1), release: make(chan struct{})}
	set := tools.New(&tools.Config{Store: store, Agents: agents})
	first := tools.Call{ID: "same", Name: "tell_agent", Args: json.RawMessage(`{"target":"worker","text":"first"}`), SessionID: recordSession, Exchange: 80, At: recordStart}
	done := make(chan tools.Result, 1)
	go func() { done <- set.Run(context.Background(), first) }()
	select {
	case <-agents.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the first message never reached Envoy")
	}
	duplicate := first
	duplicate.Args = json.RawMessage(`{"target":"worker","text":"second"}`)
	if got := set.Run(context.Background(), duplicate); got.Status != tools.StatusRefused {
		t.Fatalf("duplicate call ID: %+v", got)
	}
	close(agents.release)
	if got := <-done; got.Status != tools.StatusOK {
		t.Fatalf("first message: %+v", got)
	}
	if got := set.Run(context.Background(), tools.Call{ID: "empty", Name: "tell_agent", Args: json.RawMessage(`{"target":"worker","text":""}`), SessionID: recordSession, Exchange: 81, At: recordStart}); got.Status != tools.StatusRefused {
		t.Fatalf("message without text: %+v", got)
	}
	reasons := map[string]any{}
	for _, entry := range voiceRecordPage(t, getVoiceRecord(t, store, recordSession)) {
		exchange := entry.(map[string]any)
		for _, value := range exchange["messages"].([]any) {
			row := value.(map[string]any)
			reasons[fmt.Sprintf("%v %v", exchange["exchange"], row["status"])] = row["reason"]
		}
	}
	want := map[string]any{
		"80 ok":      nil,
		"80 refused": "A function call with this ID is already running.",
		"81 refused": "A target and request text are required.",
	}
	for key, reason := range want {
		if got, found := reasons[key]; !found || got != reason {
			t.Errorf("message row %s: reason %#v, want %#v (rows: %#v)", key, got, reason, reasons)
		}
	}
}

// TestABackendCodeThatEchoesTheCredentialNeverReachesTheRecordPage is Sol's
// probe of PR #269: Dispatch's people lookup answers 400 with a code that
// echoes the request's Authorization header, so the ask is rejected. The page
// shows its reason as a fixed description and the HTTP status, without the
// code, and with the code when it is a machine code.
func TestABackendCodeThatEchoesTheCredentialNeverReachesTheRecordPage(t *testing.T) {
	const credential = "synthetic-review269-credential-never-in-arguments"
	for _, tc := range []struct{ name, code, want string }{
		{"code echoes the credential", "", "the Dispatch people request failed (HTTP 400)"},
		{"machine code", "BAD_QUERY", "the Dispatch people request failed (HTTP 400, BAD_QUERY)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				code := tc.code
				if code == "" {
					code = "backend detail: " + r.Header.Get("Authorization")
				}
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "error": "private marker " + r.Header.Get("Authorization")})
			}))
			defer server.Close()
			client, err := dispatch.NewClient(server.URL, credential, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			store := voiceRecordStore(t, "")
			set := tools.New(&tools.Config{Records: client, Writer: client, Store: store})
			if got := set.Run(context.Background(), tools.Call{ID: "ask", Name: "ask_person", Args: json.RawMessage(`{"issue":"SMOKE-1","person":"Sami","question":"Is it ready?"}`), SessionID: recordSession, Exchange: 90, At: recordStart}); got.Status != tools.StatusError {
				t.Fatalf("ask_person: %+v", got)
			}
			page := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
			encoded, err := json.Marshal(page)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), credential) || strings.Contains(string(encoded), "private marker") {
				t.Fatalf("the page holds the backend's text: %s", encoded)
			}
			var reason any
			for _, entry := range page {
				exchange := entry.(map[string]any)
				if exchange["exchange"] == float64(90) {
					reason = exchange["writes"].([]any)[0].(map[string]any)["reason"]
				}
			}
			if reason != tc.want {
				t.Fatalf("the rejected ask's reason %#v, want %q", reason, tc.want)
			}
		})
	}
}

// TestAMalformedEnvoyRedirectNeverReachesTheRecordPage is Sol's second-round
// probe of PR #269: Envoy answers a tell_agent with a 307 whose Location
// header does not parse, so the HTTP client's error quotes that header. The
// stored and exported reason says only that the Envoy send failed. The
// control, a 403 with code NOT_ALLOWED, keeps its status and code. The voice
// is still told the error as it came.
func TestAMalformedEnvoyRedirectNeverReachesTheRecordPage(t *testing.T) {
	const marker = "private-backend-detail"
	for _, tc := range []struct{ name, location, want string }{
		{"refusal", "", "the Envoy request failed (HTTP 403, NOT_ALLOWED)"},
		{"malformed redirect", "http://[" + marker, "the Envoy send failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.location != "" {
					w.Header().Set("Location", tc.location)
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": marker, "reason": "NOT_ALLOWED"})
			}))
			defer backend.Close()
			listener, err := envoy.NewListener(backend.URL, backend.Client())
			if err != nil {
				t.Fatal(err)
			}
			store := voiceRecordStore(t, "")
			set := tools.New(&tools.Config{Agents: &envoy.Session{Listener: listener}, Store: store})
			got := set.Run(context.Background(), tools.Call{ID: "send", Name: "tell_agent", Args: json.RawMessage(`{"target":"worker","text":"check the build"}`), SessionID: recordSession, Exchange: 93, At: recordStart})
			if (got.Status != tools.StatusUnreachable && got.Status != tools.StatusRefused) || !strings.Contains(got.Output, marker) {
				t.Fatalf("control: the voice was not told the error as it came: %+v", got)
			}
			rows, err := store.VoiceItems(recordSession)
			if err != nil {
				t.Fatal(err)
			}
			var stored *storage.VoiceItem
			for i := range rows {
				if rows[i].Exchange == 93 {
					stored = &rows[i]
				}
			}
			if stored == nil || stored.Reason != tc.want {
				t.Fatalf("the stored message row %+v, want reason %q", stored, tc.want)
			}
			page := voiceRecordPage(t, getVoiceRecord(t, store, recordSession))
			encoded, err := json.Marshal(page)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), marker) {
				t.Fatalf("the page holds the backend's text: %s", encoded)
			}
		})
	}
}
