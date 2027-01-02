package envoynative

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/sjawhar/envoy/cipherclient"
	"github.com/sjawhar/envoy/listenerwire/native"
	"github.com/sjawhar/envoy/nativeclient"

	"github.com/sjawhar/ghost-wispr/internal/brokertoken"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

const (
	testSession  = "01a2a80a-e8ad-7241-9081-1218b905fe01"
	otherSession = "01a2a80a-e8ad-7241-9081-1218b905fdad"
)

// fakeBroker answers the follower's trades as the secrets broker does, with
// the path, the problem and the authority the test sets, and records the form
// of each trade.
type fakeBroker struct {
	t   testing.TB
	srv *httptest.Server

	mu      sync.Mutex
	path    string
	problem string
	forms   []url.Values
}

func newFakeBroker(t testing.TB) *fakeBroker {
	b := &fakeBroker{t: t}
	authority, err := native.EncodeTokenAnswer(native.TokenAnswer{Scope: native.RoleScopeNamed, Projects: []string{"ACME"}, OnBehalfOf: "person:ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"google_exchange_audience":"https://broker.example.test"}`))
			return
		}
		if r.URL.Path != cipherclient.TokenPath {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		b.forms = append(b.forms, r.PostForm)
		n, path, problem := len(b.forms), b.path, b.problem
		b.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": fmt.Sprint("token-", n), "token_type": "DPoP", "expires_in": 3600,
			"envoy_path": path, "envoy_path_problem": problem, "authority": json.RawMessage(authority),
		})
	}))
	t.Cleanup(b.srv.Close)
	return b
}

// names sets the path and the problem of each later answer.
func (b *fakeBroker) names(path, problem string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.path, b.problem = path, problem
}

func (b *fakeBroker) trades() []url.Values {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.forms)
}

// client is a follower's broker client at b, trading the unit's identity as
// the unit does (brokertoken.GoogleSubject).
func (b *fakeBroker) client(t testing.TB) *cipherclient.Client {
	subject, err := brokertoken.NewGoogleSubject(b.srv.URL, func(context.Context, string) (string, error) { return "id-token", nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewClient(b.srv.URL, testSession, subject, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// readService is the native path's read service for the unit's session, as
// the library's own test rig answers it (nativeclient's
// session_mail_rig_test.go), over a fake Connection: the session's heartbeat,
// list, mail, receipt, refuse and read calls.
type readService struct {
	t testing.TB

	mu        sync.Mutex
	logID     string
	mailbox   string
	list      *native.SessionList
	lastWrite string
	lists     uint64
	parcels   []native.SessionMailCopy
	refused   map[uint64]bool
	seq       uint64
	place     native.SessionPlace
	handled   *native.SessionHandled
	conns     []*fakeConn
	lists0    []native.SessionListRequest
	receipts  []native.SessionReceiptRequest
	forgets   bool
	onReceipt func(native.SessionReceiptRequest)
	events    []string
}

func newReadService(t testing.TB) *readService {
	return &readService{t: t, logID: "l1", mailbox: "m1", lists: 100, refused: map[uint64]bool{}}
}

func (s *readService) dial(_ context.Context, rights nativeclient.Rights, events nativeclient.Events) (nativeclient.Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &fakeConn{s: s, rights: rights, events: events, over: make(chan struct{})}
	s.conns = append(s.conns, c)
	s.events = append(s.events, "native dial")
	return c, nil
}

func (s *readService) dials() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

type fakeConn struct {
	s      *readService
	rights nativeclient.Rights
	events nativeclient.Events
	over   chan struct{}
	once   sync.Once
}

var errConnClosed = errors.New("fake native connection: closed")

func (c *fakeConn) Close() { c.once.Do(func() { close(c.over) }) }

func (c *fakeConn) Send(subject string, _ nats.Header, body []byte, _ string) (nativeclient.Pending, error) {
	select {
	case <-c.over:
		return nil, errConnClosed
	default:
	}
	if !strings.HasPrefix(subject, native.CatchupPrefix) {
		c.s.t.Errorf("a call goes out on %s, outside the read service: the unit takes no role", subject)
		return nil, errors.New("fake native connection: no role service")
	}
	verb := strings.Split(subject, ".")[3]
	if want, err := native.SessionServiceSubject(verb, testSession, c.rights.Context); err != nil || subject != want {
		c.s.t.Errorf("a %s goes out on %s, want %s (%v)", verb, subject, want, err)
	}
	p := &pending{answer: make(chan []byte, 1), over: c.over}
	go func() { p.answer <- c.s.answer(verb, body, c.rights) }()
	return p, nil
}

type pending struct {
	answer chan []byte
	over   chan struct{}
}

func (p *pending) Answer(ctx context.Context) ([]byte, error) {
	select {
	case raw := <-p.answer:
		return raw, nil
	case <-ctx.Done():
		return nil, nativeclient.ErrNoAnswer
	case <-p.over:
		return nil, nativeclient.ErrNoAnswer
	}
}

func must(raw []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return raw
}

func (s *readService) answer(verb string, body []byte, rights nativeclient.Rights) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch verb {
	case native.HeartbeatVerb:
		q, err := native.DecodeHeartbeatRequest(body, testSession)
		if err != nil {
			s.t.Errorf("a heartbeat cannot be read: %v", err)
		}
		if q.Presence == nil {
			return must(native.EncodeHeartbeatAnswer(native.HeartbeatAnswer{RequestID: q.RequestID, Presence: native.HeartbeatPresenceEnded}))
		}
		mail := native.HeartbeatMail{
			State: native.HeartbeatMailStateKnown, MailboxID: s.mailbox, LogID: s.logID, ListRead: s.list != nil,
			Newest: map[string]uint64{testSession: s.seq}, TakenOff: map[string][]string{},
		}
		if s.list != nil {
			mail.ListSeq, mail.ListWrite, mail.TakenOff = &s.list.ListSeq, s.list.Write, s.list.TakenOff
		}
		return must(native.EncodeHeartbeatAnswer(native.HeartbeatAnswer{RequestID: q.RequestID, Presence: native.HeartbeatPresenceStands, Mail: &mail}))
	case native.SessionCallVerbList:
		q, err := native.DecodeSessionListRequest(body)
		if err != nil {
			s.t.Errorf("a list cannot be read: %v", err)
		}
		s.lists0 = append(s.lists0, q)
		return must(native.EncodeSessionListAnswer(native.SessionCallAnswer[native.SessionListResult]{RequestID: q.RequestID, Result: s.states(q, rights)}))
	case native.SessionCallVerbMail:
		q, err := native.DecodeSessionMailRequest(body)
		if err != nil {
			s.t.Errorf("a mail call cannot be read: %v", err)
		}
		return must(native.EncodeSessionMailAnswer(native.SessionCallAnswer[native.SessionMailPage]{RequestID: q.RequestID, Result: s.page(q)}))
	case native.SessionCallVerbReceipt:
		q, err := native.DecodeSessionReceiptRequest(body)
		if err != nil {
			s.t.Errorf("a receipt cannot be read: %v", err)
		}
		s.receipts = append(s.receipts, q)
		if s.onReceipt != nil {
			s.onReceipt(q)
		}
		if at, named := q.Places[testSession]; named && at.Seq > s.place.Seq && !s.forgets {
			s.place = at
		}
		if q.Handled != nil && !s.forgets {
			s.handled = q.Handled
		}
		return must(native.EncodeSessionReceiptAnswer(native.SessionCallAnswer[native.SessionPlaces]{RequestID: q.RequestID, Result: &native.SessionPlaces{
			MailboxID: s.mailbox, LogID: s.logID, Places: map[string]native.SessionPlace{testSession: s.at(s.place)},
		}}))
	case native.SessionCallVerbRefuse:
		q, err := native.DecodeSessionRefuseRequest(body)
		if err != nil {
			s.t.Errorf("a refusal cannot be read: %v", err)
		}
		s.refused[q.Seq] = true
		return must(native.EncodeSessionRefuseAnswer(native.SessionCallAnswer[native.SessionRefuseResult]{RequestID: q.RequestID, Result: &native.SessionRefuseResult{Status: native.SessionRefuseStatusRefused}}))
	case native.SessionCallVerbRead:
		q, err := native.DecodeSessionReadOneRequest(body)
		if err != nil {
			s.t.Errorf("a read cannot be read: %v", err)
		}
		return must(native.EncodeSessionReadOneAnswer(native.SessionCallAnswer[native.SessionReadOneResult]{RequestID: q.RequestID, Result: &native.SessionReadOneResult{Status: native.SessionReadOneStatusNotForYou}}))
	}
	s.t.Errorf("the session calls %s, which the read service does not have", verb)
	return nil
}

func (s *readService) at(p native.SessionPlace) native.SessionPlace {
	p.LogID = cmp.Or(p.LogID, s.logID)
	return p
}

// states answers a list call as the rig's read service does.
func (s *readService) states(r native.SessionListRequest, rights nativeclient.Rights) *native.SessionListResult {
	if r.End != "" {
		if s.list != nil && s.list.ListID == r.End {
			s.list = nil
		}
		return &native.SessionListResult{Status: native.SessionListStatusEnded}
	}
	isOwn := s.list != nil && r.Base != nil && *r.Base == s.list.SessionListBase
	switch {
	case s.list == nil && !(r.Whole && r.LastWrite == s.lastWrite):
		return &native.SessionListResult{Status: native.SessionListStatusNoList, LastWrite: s.lastWrite}
	case s.list != nil && !isOwn:
		l := *s.list
		return &native.SessionListResult{Status: native.SessionListStatusChanged, List: &l, ContextID: rights.Context}
	}
	next := native.SessionList{TakenOff: map[string][]string{}}
	if s.list != nil {
		next = *s.list
		next.TakenOff = maps.Clone(next.TakenOff)
	}
	next.Topics = slices.DeleteFunc(slices.Clone(next.Topics), func(t string) bool { return slices.Contains(r.Remove, t) })
	result := &native.SessionListResult{Status: native.SessionListStatusStored}
	for _, t := range r.Add {
		if !slices.Contains(next.Topics, t) {
			next.Topics = append(next.Topics, t)
		}
	}
	s.lists++
	next.SessionListBase = native.SessionListBase{LogID: s.logID, ListSeq: s.lists, Write: fmt.Sprintf("%032x", s.lists)}
	if r.Start {
		next.ListID = fmt.Sprint("sign-in-", s.lists)
	}
	if r.Replaces != nil {
		result.Replaced = map[string]native.SessionReplaced{}
		for _, session := range r.Replaces {
			result.Replaced[session] = native.SessionReplaced{Status: native.SessionReplacedStatusUnknown}
		}
	}
	s.list, s.lastWrite = &next, next.Write
	l := next
	result.List = &l
	return result
}

// page answers a mail call as the rig's read service does.
func (s *readService) page(r native.SessionMailRequest) *native.SessionMailPage {
	p := &native.SessionMailPage{MailboxID: s.mailbox, LogID: s.logID, Through: map[string]native.SessionPlace{}}
	after, named := r.After[testSession]
	through := native.SessionPlace{Seq: after, LogID: s.logID, LogSeq: 10 * after}
	if !named {
		through, p.HostHandled = s.at(s.place), s.handled
	}
	for _, c := range s.parcels {
		if c.Seq <= through.Seq {
			continue
		}
		through = native.SessionPlace{Seq: c.Seq, LogID: c.LogID, LogSeq: c.LogSeq}
		if !s.refused[c.Seq] {
			c.HandledElsewhere = "no"
			p.Copies = append(p.Copies, c)
		}
	}
	if r.Reach > s.seq {
		p.RetryAfterMs = 1000
	}
	p.Through[testSession] = through
	return p
}

// envelope is the text of an Envoy envelope whose payload is text.
func envelope(text string) string {
	return string(must(json.Marshal(map[string]any{
		"event_id": "e-" + text, "source": "agent", "source_event_id": "s-" + text, "topic": "notifications.session." + testSession,
		"dedupe_key": "d-" + text, "trace_id": "t-" + text, "issued_at": 1798387190000, "payload_summary": text,
		"sender": map[string]string{"session_id": otherSession},
	})))
}

func messageID(seq uint64) string { return fmt.Sprintf("%064x", 0xabc000+seq) }

// stores puts a message with text in the session's mailbox, and brings it
// live over the newest connection that stands.
func (s *readService) stores(text string) native.SessionMailCopy {
	s.mu.Lock()
	seq := s.seq + 1
	c := native.SessionMailCopy{
		Session: testSession, Seq: seq, Before: s.seq, LogID: s.logID, LogSeq: 10 * seq, ListSeq: s.lists, MessageID: messageID(seq),
		Kind: native.SessionMailCopyKindMessage, FirstAt: uint64(time.Now().UnixMilli()), PublicationDigest: fmt.Sprintf("%064x", seq), Publisher: "agent",
		MentionDedupeKeys: map[string]string{}, OriginSubject: "notifications.acme.one", OriginProject: "ACME", Body: envelope(text),
	}
	s.seq = seq
	s.parcels = append(s.parcels, c)
	var conn *fakeConn
	if len(s.conns) > 0 {
		conn = s.conns[len(s.conns)-1]
	}
	s.mu.Unlock()
	if conn != nil && conn.events.Live != nil {
		headers, raw, err := native.EncodeSessionLiveCopy(native.SessionLiveCopy{MailboxID: s.mailbox, SessionMailCopy: c})
		if err != nil {
			s.t.Fatal(err)
		}
		header := nats.Header(headers.Map())
		header.Set(native.HeaderNatsStream, native.MailboxStream)
		header.Set(native.HeaderNatsSubject, native.SessionMailboxPrefix+testSession+"."+conn.rights.Context)
		header.Set(native.HeaderNatsSequence, native.FormatSequence(c.Seq))
		header.Set(native.HeaderNatsLastSequence, "0")
		time.AfterFunc(20*time.Millisecond, func() {
			select {
			case <-conn.over:
			default:
				conn.events.Live(header, raw)
			}
		})
	}
	return c
}

func (s *readService) placeSeq() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.place.Seq
}

func (s *readService) receiptsFor(seq uint64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, q := range s.receipts {
		if at, named := q.Places[testSession]; named && at.Seq >= seq {
			n++
		}
	}
	return n
}

func (s *readService) listCalls() []native.SessionListRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lists0)
}

func (s *readService) note(event string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
}

func (s *readService) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

// fakeLegacy is the legacy transport: it counts its starts and stops, and
// notes each in the service's order of events, so a test reads which ran
// first.
type fakeLegacy struct {
	svc *readService

	mu      sync.Mutex
	starts  int
	stops   int
	running bool
	lost    func()
}

func (l *fakeLegacy) start(_ context.Context, lost func()) func(context.Context) {
	l.mu.Lock()
	l.starts++
	l.running = true
	l.lost = lost
	l.mu.Unlock()
	l.svc.note("legacy start")
	return func(context.Context) {
		l.mu.Lock()
		l.stops++
		l.running = false
		l.mu.Unlock()
		l.svc.note("legacy stop")
	}
}

func (l *fakeLegacy) state() (starts, stops int, running bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.starts, l.stops, l.running
}

// disconnects is the legacy session's word that the hub ended its
// connection (envoy.SessionConfig.Disconnected).
func (l *fakeLegacy) disconnects() {
	l.mu.Lock()
	lost := l.lost
	l.mu.Unlock()
	if lost != nil {
		lost()
	}
}

// failingStore is the unit's store, with a record of an answer that fails as
// often as fails says.
type failingStore struct {
	*storage.SQLiteStore
	mu    sync.Mutex
	fails int
}

var errRecordFails = errors.New("the record does not write")

func (s *failingStore) RecordEnvoyNativeAnswer(session, kind, item string, givenAt uint64, answer string, at, listConfirmedAt time.Time) error {
	s.mu.Lock()
	failing := s.fails > 0
	if failing {
		s.fails--
	}
	s.mu.Unlock()
	if failing {
		return errRecordFails
	}
	return s.SQLiteStore.RecordEnvoyNativeAnswer(session, kind, item, givenAt, answer, at, listConfirmedAt)
}

// waitFor fails t unless ok holds within d.
func waitFor(t testing.TB, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %s", what, d)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
