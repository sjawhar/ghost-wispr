package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// keyedDispatch answers POST /api/v1/issues as Dispatch answers a write
// under an Idempotency-Key: the first request under a key runs, and its
// answer is kept; the same request again gets that answer replayed, with
// Idempotency-Replayed; a changed request under the key gets 422 KEY_REUSED
// and runs nothing. lose closes the connection of the next new requests
// after they ran, before their answer; refuse answers the next new request
// with that status and makes nothing; refuseParent answers each request
// with a parent 403 DOCUMENT_WRITER_NOT_ARCHITECT.
type keyedDispatch struct {
	mu           sync.Mutex
	kept         map[string]keptAnswer
	requests     []keyedRequest
	issues       []string
	replayed     int
	reused       int
	lose         int
	refuse       int
	refuseParent bool
}

type keptAnswer struct {
	body   []byte
	status int
	answer string
}

type keyedRequest struct {
	key  string
	body string
}

func (d *keyedDispatch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil || r.Method != http.MethodPost || r.URL.Path != "/api/v1/issues" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	d.mu.Lock()
	d.requests = append(d.requests, keyedRequest{key, string(body)})
	kept, seen := d.kept[key]
	var status int
	var answer string
	switch {
	case key != "" && seen && !bytes.Equal(kept.body, body):
		d.reused++
		status, answer = http.StatusUnprocessableEntity, `{"code":"KEY_REUSED","error":"a changed request needs a new key; this request was not run"}`
	case key != "" && seen:
		d.replayed++
		status, answer = kept.status, kept.answer
		w.Header().Set("Idempotency-Replayed", "?1")
	default:
		var sent struct {
			Parent string `json:"parent"`
		}
		_ = json.Unmarshal(body, &sent)
		switch {
		case d.refuseParent && sent.Parent != "":
			status, answer = http.StatusForbidden, `{"code":"DOCUMENT_WRITER_NOT_ARCHITECT"}`
		case d.refuse != 0:
			status, answer = d.refuse, `{"code":"POSSIBLE_DUPLICATE","candidates":[]}`
			d.refuse = 0
		default:
			issue := fmt.Sprintf("SANDBOX-%d", 100+len(d.issues))
			d.issues = append(d.issues, issue)
			status, answer = http.StatusCreated, `{"id":"id-`+issue+`","key":"`+issue+`","assignee":null,"route":null}`
		}
		if key != "" {
			d.kept[key] = keptAnswer{body, status, answer}
		}
		if d.lose > 0 {
			d.lose--
			d.mu.Unlock()
			panic(http.ErrAbortHandler)
		}
	}
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(answer))
}

func (d *keyedDispatch) state() (requests []keyedRequest, issues []string, replayed, reused int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]keyedRequest(nil), d.requests...), append([]string(nil), d.issues...), d.replayed, d.reused
}

// newKeyedRig is a meeting rig whose writes reach keyedDispatch through the
// unit's Dispatch client. Its connections are not kept: Go's client sends a
// request with an Idempotency-Key again by itself when a kept connection
// fails, which would hide each lost answer.
func newKeyedRig(t *testing.T) (*meetingRig, *keyedDispatch, *dispatch.Client) {
	t.Helper()
	r := newMeetingRig(t, nil, "LINUX-2718")
	d := &keyedDispatch{kept: map[string]keptAnswer{}}
	server := httptest.NewServer(d)
	t.Cleanup(server.Close)
	client, err := dispatch.NewClient(server.URL, "test-token", &http.Client{Transport: &http.Transport{DisableKeepAlives: true}})
	if err != nil {
		t.Fatal(err)
	}
	client.SetActorSource(func() string { return "pi-session" })
	r.restart(client)
	return r, d, client
}

// restart gives the rig a function set new over the same store, as the
// unit's start does.
func (r *meetingRig) restart(writer Writer) {
	r.set = New(&Config{Store: r.store, Meetings: r.store, Writer: writer, Clock: func() time.Time { return meetingNow }})
}

func (r *meetingRig) voiceFilings(t *testing.T) []storage.VoiceFiling {
	t.Helper()
	filings, err := r.store.VoiceFilings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return filings
}

func (r *meetingRig) fileItemRow(t *testing.T) storage.VoiceItem {
	t.Helper()
	rows, err := r.store.VoiceItems(meetingSession)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Kind == "write" && rows[i].Name == "file_item" {
			return rows[i]
		}
	}
	t.Fatal("no file_item row")
	return storage.VoiceItem{}
}

// lostFiling files id with the answer to its request lost after Dispatch
// made the issue, and checks the request went out under a key with the
// text its row records, kept as it was sent.
func lostFiling(t *testing.T, r *meetingRig, d *keyedDispatch, id int64) keyedRequest {
	t.Helper()
	d.lose = 1
	if got := r.run(t, "file_item", map[string]any{"item": id, "requester": "Jason"}); got.Status == StatusOK {
		t.Fatalf("file_item with its answer lost = %+v, want it not reported filed", got)
	}
	requests, _, _, _ := d.state()
	if len(requests) != 1 || requests[0].key == "" {
		t.Fatalf("requests = %+v, want one under an idempotency key", requests)
	}
	var sent struct {
		Project, Title, Spec, Parent string
	}
	if err := json.Unmarshal([]byte(requests[0].body), &sent); err != nil {
		t.Fatal(err)
	}
	row := r.fileItemRow(t)
	if sent.Spec != row.Text || sent.Parent != "LINUX-2718" {
		t.Fatalf("sent spec %q under %q; want the row's text %q under LINUX-2718", sent.Spec, sent.Parent, row.Text)
	}
	filings := r.voiceFilings(t)
	if len(filings) != 1 || filings[0].IdempotencyKey != requests[0].key || filings[0].Project != sent.Project || filings[0].Title != sent.Title || filings[0].Parent != sent.Parent || filings[0].Body != row.Text || filings[0].ItemID != id {
		t.Fatalf("kept filings = %+v, want the request sent: %+v under %s", filings, sent, requests[0].key)
	}
	if key := r.filedKey(t, id); key != "" {
		t.Fatalf("item filed as %q before any answer", key)
	}
	return requests[0]
}

// TestAFilingWhoseAnswerWasLostIsRecoveredAsOneIssue fails if, after the
// unit lost Dispatch's answer to a file_item and started again, the
// recovery does not send the kept request again byte for byte under its
// key, or does not record the issue Dispatch replays as the item's filing
// and the act's link, or if a later file_item files the item again.
func TestAFilingWhoseAnswerWasLostIsRecoveredAsOneIssue(t *testing.T) {
	r, d, client := newKeyedRig(t)
	id := r.settledItem(t, "Order the new chairs")
	first := lostFiling(t, r, d, id)

	r.restart(client)
	r.set.RecoverFilings(t.Context())
	requests, issues, replayed, reused := d.state()
	if len(issues) != 1 || len(requests) != 2 || requests[1].key != first.key || requests[1].body != first.body || replayed != 1 || reused != 0 {
		t.Fatalf("issues %v, requests %d, replayed %d, refused as KEY_REUSED %d; want one issue, the request sent again exactly and replayed", issues, len(requests), replayed, reused)
	}
	if key := r.filedKey(t, id); key != "SANDBOX-100" {
		t.Fatalf("item filed as %q, want SANDBOX-100, the issue Dispatch made", key)
	}
	if row := r.fileItemRow(t); row.Status != string(StatusOK) || row.Link != "dispatch://SANDBOX-100" {
		t.Fatalf("act row = %+v, want ok with link dispatch://SANDBOX-100", row)
	}
	if filings := r.voiceFilings(t); len(filings) != 0 {
		t.Fatalf("filings still kept: %+v", filings)
	}
	if again := r.run(t, "file_item", map[string]any{"item": id, "requester": "Sami"}); again.Status != StatusRefused || !strings.Contains(again.Output, "SANDBOX-100") {
		t.Fatalf("file_item after the recovery = %+v, want refused as filed as SANDBOX-100", again)
	}
	if _, issues, _, _ := d.state(); len(issues) != 1 {
		t.Fatalf("issues = %v, want one", issues)
	}
}

// TestAFileItemRecoversTheItemsLostFilingFirst fails if a file_item of an
// item whose earlier filing lost its answer files it again instead of
// recovering that filing and refusing as filed.
func TestAFileItemRecoversTheItemsLostFilingFirst(t *testing.T) {
	r, d, client := newKeyedRig(t)
	id := r.settledItem(t, "Order the new chairs")
	lostFiling(t, r, d, id)
	r.restart(client)
	if again := r.run(t, "file_item", map[string]any{"item": id, "requester": "Sami"}); again.Status != StatusRefused || !strings.Contains(again.Output, "SANDBOX-100") {
		t.Fatalf("file_item after a lost answer = %+v, want refused as filed as SANDBOX-100", again)
	}
	if _, issues, replayed, reused := d.state(); len(issues) != 1 || replayed != 1 || reused != 0 {
		t.Fatalf("issues %v, replayed %d, KEY_REUSED %d; want one issue, its answer replayed", issues, replayed, reused)
	}
	if key := r.filedKey(t, id); key != "SANDBOX-100" {
		t.Fatalf("item filed as %q, want SANDBOX-100", key)
	}
}

// TestARefusalReplayedFreesTheItemForAFilingUnderANewKey fails if a
// recovery whose replayed answer is a refusal, which made nothing, keeps the
// filing, marks the item filed, or keeps its claim, or if the next filing
// of the item goes under the refused request's key.
func TestARefusalReplayedFreesTheItemForAFilingUnderANewKey(t *testing.T) {
	r, d, client := newKeyedRig(t)
	id := r.settledItem(t, "Order the new chairs")
	d.refuse, d.lose = http.StatusConflict, 1
	if got := r.run(t, "file_item", map[string]any{"item": id, "requester": "Jason"}); got.Status == StatusOK {
		t.Fatalf("file_item with its answer lost = %+v", got)
	}
	r.restart(client)
	r.set.RecoverFilings(t.Context())
	if filings := r.voiceFilings(t); len(filings) != 0 {
		t.Fatalf("filings kept after a replayed refusal: %+v", filings)
	}
	if key := r.filedKey(t, id); key != "" {
		t.Fatalf("item filed as %q after a refusal", key)
	}
	if row := r.fileItemRow(t); row.Status != string(StatusError) || row.Link != "" {
		t.Fatalf("act row = %+v, want an error with no link", row)
	}
	if ok, err := r.store.ClaimFiling(t.Context(), id, "follow-up:"+r.meeting.ID, meetingNow); err != nil || !ok {
		t.Fatalf("the follow-up's claim after a replayed refusal = %v, %v; want the voice's claim released", ok, err)
	}
	if err := r.store.ReleaseFiling(t.Context(), id, "follow-up:"+r.meeting.ID); err != nil {
		t.Fatal(err)
	}
	if got := r.run(t, "file_item", map[string]any{"item": id, "requester": "Sami"}); got.Status != StatusOK {
		t.Fatalf("file_item after the refusal = %+v, want filed", got)
	}
	requests, issues, replayed, reused := d.state()
	if len(requests) != 3 || requests[2].key == requests[0].key || replayed != 1 || reused != 0 || len(issues) != 1 {
		t.Fatalf("requests %d (keys %q, %q), replayed %d, KEY_REUSED %d, issues %v; want the refusal replayed, then one issue under a new key", len(requests), requests[0].key, requests[len(requests)-1].key, replayed, reused, issues)
	}
	if key := r.filedKey(t, id); key != "SANDBOX-100" {
		t.Fatalf("item filed as %q, want SANDBOX-100", key)
	}
}

// TestAChangedRequestUnderItsKeyLeavesTheFilingUnresolved fails if Dispatch's
// KEY_REUSED, which ran nothing and says nothing of the first request, is
// taken for a refusal of it: the filing forgotten, the item freed or filed.
// It also shows the fake refuses a request that is not the one kept.
func TestAChangedRequestUnderItsKeyLeavesTheFilingUnresolved(t *testing.T) {
	r, d, client := newKeyedRig(t)
	id := r.settledItem(t, "Order the new chairs")
	lostFiling(t, r, d, id)
	if _, err := r.store.DB().Exec(`UPDATE voice_filings SET title = 'Order the new desks'`); err != nil {
		t.Fatal(err)
	}
	r.restart(client)
	r.set.RecoverFilings(t.Context())
	if _, issues, replayed, reused := d.state(); reused != 1 || replayed != 0 || len(issues) != 1 {
		t.Fatalf("KEY_REUSED %d, replayed %d, issues %v; want the changed request refused as KEY_REUSED", reused, replayed, issues)
	}
	if filings := r.voiceFilings(t); len(filings) != 1 {
		t.Fatalf("filings = %+v, want the filing kept", filings)
	}
	if key := r.filedKey(t, id); key != "" {
		t.Fatalf("item filed as %q on KEY_REUSED", key)
	}
	if ok, err := r.store.ClaimFiling(t.Context(), id, "follow-up:"+r.meeting.ID, meetingNow.Add(time.Hour)); err != nil || ok {
		t.Fatalf("the follow-up's claim after KEY_REUSED = %v, %v; want refused", ok, err)
	}
}

// TestAFilingDispatchAnsweredIsNotKept fails if a file_item whose answer came
// keeps its request, which the next recovery pass would send again.
func TestAFilingDispatchAnsweredIsNotKept(t *testing.T) {
	r, d, _ := newKeyedRig(t)
	id := r.settledItem(t, "Order the new chairs")
	if got := r.run(t, "file_item", map[string]any{"item": id, "requester": "Jason"}); got.Status != StatusOK {
		t.Fatalf("file_item = %+v", got)
	}
	if filings := r.voiceFilings(t); len(filings) != 0 {
		t.Fatalf("filings kept after the answer came: %+v", filings)
	}
	r.set.RecoverFilings(t.Context())
	if requests, issues, _, _ := d.state(); len(requests) != 1 || len(issues) != 1 {
		t.Fatalf("requests %d, issues %v; want the one request", len(requests), issues)
	}
}

// TestARecoveryBeforeTheSessionOpensKeepsTheFiling fails if a recovery pass
// at the unit's start, before its Envoy session opened, takes the client's
// refusal to send with no session for Dispatch's answer: the first request
// may have made the issue, so the filing and its claim must stay until a
// later pass sends it. The control is that later pass, which records it.
func TestARecoveryBeforeTheSessionOpensKeepsTheFiling(t *testing.T) {
	r, d, client := newKeyedRig(t)
	id := r.settledItem(t, "Order the new chairs")
	lostFiling(t, r, d, id)
	client.SetActorSource(func() string { return "" })
	r.restart(client)
	r.set.RecoverFilings(t.Context())
	if filings := r.voiceFilings(t); len(filings) != 1 {
		t.Fatalf("filings = %+v, want the filing kept while no session can send it", filings)
	}
	if ok, err := r.store.ClaimFiling(t.Context(), id, "follow-up:"+r.meeting.ID, meetingNow.Add(time.Hour)); err != nil || ok {
		t.Fatalf("the follow-up's claim = %v, %v; want refused", ok, err)
	}
	client.SetActorSource(func() string { return "pi-session" })
	r.set.RecoverFilings(t.Context())
	if key := r.filedKey(t, id); key != "SANDBOX-100" {
		t.Fatalf("control: item filed as %q once the session opened, want SANDBOX-100", key)
	}
}

// TestAnIssueRefusedItsParentGoesAgainUnderANewKey fails if file_issue,
// whose first request Dispatch refused under its parent, sends its changed
// request under the first one's key, which Dispatch refuses as KEY_REUSED,
// or sends either with no key.
func TestAnIssueRefusedItsParentGoesAgainUnderANewKey(t *testing.T) {
	r, d, _ := newKeyedRig(t)
	d.refuseParent = true
	if got := r.run(t, "file_issue", map[string]any{"project": "LINUX", "title": "Fix the badge printer", "body": "It jams.", "parent": "LINUX-2718"}); got.Status != StatusOK {
		t.Fatalf("file_issue = %+v", got)
	}
	requests, issues, _, reused := d.state()
	if len(requests) != 2 || requests[0].key == "" || requests[1].key == "" || requests[0].key == requests[1].key || reused != 0 || len(issues) != 1 {
		t.Fatalf("requests %+v, KEY_REUSED %d, issues %v; want two requests under two keys and one issue", requests, reused, issues)
	}
}

// TestRecoveryLeavesAFilingItsActIsSending fails if a recovery pass sends
// again a request whose act is sending it now, before its answer came.
func TestRecoveryLeavesAFilingItsActIsSending(t *testing.T) {
	r, d, _ := newKeyedRig(t)
	id := r.settledItem(t, "Order the new chairs")
	entered, release := make(chan struct{}), make(chan struct{})
	held := &holdingWriter{Writer: r.set.actConfig.Writer, entered: entered, release: release}
	r.restart(held)
	done := make(chan Result, 1)
	go func() { done <- r.run(t, "file_item", map[string]any{"item": id, "requester": "Jason"}) }()
	<-entered
	r.set.RecoverFilings(context.Background())
	close(release)
	if got := <-done; got.Status != StatusOK {
		t.Fatalf("file_item = %+v", got)
	}
	if requests, issues, _, _ := d.state(); len(requests) != 1 || len(issues) != 1 {
		t.Fatalf("requests %d, issues %v; want the act's one request alone", len(requests), issues)
	}
}

// TestAnUndoneFilingIsNotRecoveredAfterARestart fails if a filing the
// meeting record did not keep, which undo then closed, is recorded again
// after a restart as the item's filing, the closed issue, so the item can
// no longer be filed.
func TestAnUndoneFilingIsNotRecoveredAfterARestart(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	id := r.settledItem(t, "Order the new chairs")
	meetings := &failingFilings{SQLiteStore: r.store, markFails: true}
	r.using(meetings)
	act := decodeToolOutput[struct {
		Act string `json:"act"`
	}](t, r.run(t, "file_item", map[string]any{"item": id})).Act
	if undo := r.run(t, "undo", map[string]string{"act": act}); undo.Status != StatusOK || len(r.writer.closed) != 1 {
		t.Fatalf("undo = %+v with closed %v, want TEST-9 closed", undo, r.writer.closed)
	}
	meetings.markFails = false
	r.using(meetings)
	if again := r.run(t, "file_item", map[string]any{"item": id, "requester": "Jason"}); again.Status != StatusOK || len(r.writer.issues) != 2 {
		t.Fatalf("file_item after the undo and a restart = %+v with issues %d, want it filed again", again, len(r.writer.issues))
	}
}

// holdingWriter holds its first CreateIssue until release closes.
type holdingWriter struct {
	Writer
	once             sync.Once
	entered, release chan struct{}
}

//nolint:gocritic // Writer takes NewIssue by value.
func (w *holdingWriter) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	first := false
	w.once.Do(func() { first = true })
	if first {
		close(w.entered)
		<-w.release
	}
	return w.Writer.CreateIssue(ctx, n)
}
