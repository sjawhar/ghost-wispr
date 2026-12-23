package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// replaySpeakerRate is the rate of the replay's speaker device.
const replaySpeakerRate = 48000

// samplesDuration is how long n samples at rate play.
func samplesDuration(n, rate int) time.Duration {
	return time.Duration(n) * time.Second / time.Duration(rate)
}

// replaySpeakerHeld is how late a write to the replay's speaker device may
// come and still find the device playing: the unit's speaker holds this much
// audio (audio.OpenSpeakerStream's ALSA buffer, eight periods of 10 ms).
const replaySpeakerHeld = 80 * time.Millisecond

// pacedSilence is the replay's speaker device: it plays nothing, and takes
// each frame in the time a device takes to play it, so the speaker output
// reports real speech starts and ends. A frame has played once its write
// returns: the device holds nothing (Delay), so the output times each
// speech's audible end as on the unit's device. Its clock runs at its rate
// from its first frame, whatever the writer's pace: a write that comes late,
// by no more than replaySpeakerHeld, finds its frame due and returns at once,
// and a later one finds the device run dry, and the device plays on from it.
// A sleep of a frame's time after each write instead lost each write's
// lateness, so on a loaded machine the replay's speech played slower than
// real time and its starts and ends were reported late.
type pacedSilence struct {
	rate int
	next time.Time // when the device plays the next frame written
}

func (p *pacedSilence) Write(frame []int16) error {
	if now := time.Now(); now.Sub(p.next) > replaySpeakerHeld {
		p.next = now
	}
	p.next = p.next.Add(time.Duration(len(frame)) * time.Second / time.Duration(p.rate))
	time.Sleep(time.Until(p.next))
	return nil
}

func (*pacedSilence) Drop() (int, error)            { return 0, nil }
func (*pacedSilence) Close() error                  { return nil }
func (*pacedSilence) Delay() (time.Duration, error) { return 0, nil }

// dryAgents is the function set's Envoy in a replay (tools.Agents): Envoy's
// real registry, for whether a session is live, a title's sessions and a
// role's holder, and sends and publishes that never leave the replay. Every
// call is kept for the report. A dry send answers with an event id of its
// own and the recipient's state as the registry gave it. When tools.Agents
// grows, each new method goes here: a read to the real Envoy, kept; an act,
// kept and never sent.
//
// It reads the registry with no credential, as the hub's credential-free
// user, where the unit reads with its broker token (newEnvoyCredential): a
// replay is a process of its own and does not act as the unit's Envoy
// session. A read the hub refuses for that (hubRefused) makes the run
// UNKNOWN (hubRefusal), so the difference cannot pass unseen.
type dryAgents struct {
	id       string
	registry *envoy.Listener
	log      *replayLog
}

func newDryAgents(envoyURL string, log *replayLog) (*dryAgents, error) {
	registry, err := envoy.NewListener(envoyURL, nil)
	if err != nil {
		return nil, err
	}
	return &dryAgents{id: "ghost-wispr-replay-" + uuid.NewString()[:8], registry: registry, log: log}, nil
}

// hubRefused reports whether err is the hub refusing a read for its
// credential: 401 or 403.
func hubRefused(err error) bool {
	var refused *envoy.ListenerError
	return errors.As(err, &refused) && (refused.Status == http.StatusUnauthorized || refused.Status == http.StatusForbidden)
}

// hubRefusal is why a run is UNKNOWN when the hub refused one of its
// credential-free registry reads (envoyLookup.Refused): its agent functions
// then read nothing the unit's would. "" when the hub refused none.
func hubRefusal(lookups []envoyLookup) string {
	for i := range lookups {
		if l := &lookups[i]; l.Refused {
			return fmt.Sprintf("Envoy's hub refused the replay's registry read (%s %s: %s): the replay reads Envoy's registry without a credential, as the hub's credential-free user, and the unit reads it with its broker token, so this run's agent functions could not read what the unit's read", l.Call, l.Session, l.Err)
		}
	}
	return ""
}

// ID is a session id of the replay's own, so no session's event is taken for
// the unit's.
func (a *dryAgents) ID() string { return a.id }

func (a *dryAgents) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	return a.lookup(ctx, id, a.log.recordingNow())
}

// lookup reads id from the registry, and keeps the read under recording, the
// recorder session of the operation that asked for it.
func (a *dryAgents) lookup(ctx context.Context, id, recording string) (envoy.SessionInfo, error) {
	at := time.Now()
	info, err := a.registry.Lookup(ctx, id)
	a.log.lookedUp(&envoyLookup{At: at, Recording: recording, Call: "lookup", Session: id, State: info.State, Title: info.Title, Err: errText(err), Refused: hubRefused(err)})
	return info, err
}

// Sessions reads the sessions of a title (and a directory) from the
// registry, and keeps the read.
func (a *dryAgents) Sessions(ctx context.Context, title, dir string) ([]envoy.ListedSession, error) {
	op := a.log.begin()
	sessions, err := a.registry.Sessions(ctx, title, dir)
	a.log.lookedUp(&envoyLookup{At: op.at, Recording: op.recording, Call: "sessions", Session: fmt.Sprintf("title %q, directory %q: %d sessions", title, dir, len(sessions)), Err: errText(err), Refused: hubRefused(err)})
	return sessions, err
}

// Role reads role's holder from the registry, and keeps the read.
func (a *dryAgents) Role(ctx context.Context, role string) (envoy.RoleHolder, error) {
	op := a.log.begin()
	holder, err := a.registry.Role(ctx, role)
	a.log.lookedUp(&envoyLookup{At: op.at, Recording: op.recording, Call: "role", Session: "role:" + role, Holder: holder.Holder, State: holder.HolderState, Title: holder.Title, Err: errText(err), Refused: hubRefused(err)})
	return holder, err
}

// Send keeps the message and sends nothing. The recipient's state and title
// are the registry's, as the newest lookup that answered read them, in any
// meeting, else as a lookup reads them now; the send keeps that title as its
// evidence for a title target. The send, and its lookup, are kept at the time
// and under the recorder session of the send's beginning, however long the
// lookup takes.
func (a *dryAgents) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	op := a.log.begin()
	if err := envoy.ValidSessionID(request.Target); err != nil {
		return envoy.SendResult{}, err
	}
	state, title, read := a.log.readOf(request.Target)
	if !read {
		if info, err := a.lookup(ctx, request.Target, op.recording); err == nil {
			state, title, read = info.State, info.Title, true
		}
	}
	event := "dry-" + uuid.NewString()
	a.log.sent(&envoySend{At: op.at, Recording: op.recording, Target: request.Target, Title: title, TitleRead: read, Text: request.Message, Reply: request.Reply, InReplyTo: request.InReplyTo, EventID: event, State: state})
	return envoy.SendResult{EventID: event, RecipientState: state}, nil
}

// Publish keeps the message to role's holder and publishes nothing. The
// holder is the registry's, as the newest role read that answered gave it
// (the function set reads the role before it publishes), else as a read
// gives it now.
func (a *dryAgents) Publish(ctx context.Context, request *envoy.PublishRequest) (envoy.PublishResult, error) {
	op := a.log.begin()
	if err := envoy.ValidRole(request.Role); err != nil {
		return envoy.PublishResult{}, err
	}
	holder, state := a.log.holderOf(request.Role)
	if holder == "" {
		if read, err := a.Role(ctx, request.Role); err == nil {
			holder, state = read.Holder, read.HolderState
		}
	}
	event := "dry-" + uuid.NewString()
	a.log.sent(&envoySend{At: op.at, Recording: op.recording, Target: "role:" + request.Role, Role: request.Role, Holder: holder, Text: request.Message, Reply: request.Reply, EventID: event, State: state})
	return envoy.PublishResult{EventID: event, Holder: holder, HolderState: state}, nil
}

// notice is LoopConfig.Notice in a replay: the notice is kept and sent to
// nobody.
func (a *dryAgents) notice(ctx context.Context, to, inReplyTo, text string) error {
	return dryNotice(a.log)(ctx, to, inReplyTo, text)
}

// dryNotice is a notice recorder on log, for a replay with Envoy or without.
func dryNotice(log *replayLog) func(context.Context, string, string, string) error {
	return func(_ context.Context, to, inReplyTo, text string) error {
		op := log.begin()
		log.noticed(&envoyNotice{At: op.at, Recording: op.recording, Target: to, InReplyTo: inReplyTo, Text: text})
		return nil
	}
}

// dryWriter is the function set's Dispatch writer in a replay
// (tools.Writer): every write is kept for the report and none reaches
// Dispatch. A write answers with a link of its own, its key a dry one, so
// that an undo of it finds what to take back.
type dryWriter struct{ log *replayLog }

func (w dryWriter) keep(write *dispatchWrite) {
	op := w.log.begin()
	write.At, write.Recording = op.at, op.recording
	w.log.wrote(write)
}

//nolint:gocritic // Writer takes NewIssue by value.
func (w dryWriter) CreateIssue(_ context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	key := strings.ToUpper(strings.TrimSpace(n.Project)) + "-DRY"
	created := dispatch.Created{ID: "dry-" + uuid.NewString(), Key: key, Link: "dispatch://" + key}
	w.keep(&dispatchWrite{Method: "create_issue", Name: "file_issue", Target: n.Project, Title: n.Title, For: n.Parent, Text: n.Body, Link: created.Link})
	return created, nil
}

func (w dryWriter) Comment(_ context.Context, key, body string) (dispatch.Created, error) {
	id := "dry-" + uuid.NewString()
	created := dispatch.Created{ID: id, Key: key, Link: "dispatch://" + key + "/comment/" + id}
	w.keep(&dispatchWrite{Method: "comment", Name: "comment", Target: key, Text: body, Link: created.Link})
	return created, nil
}

func (w dryWriter) OpenAsk(_ context.Context, key string, a dispatch.NewAsk) (dispatch.Created, error) {
	id := "dry-" + uuid.NewString()
	created := dispatch.Created{ID: id, Key: key, Link: "dispatch://" + key + "/ask/" + id}
	w.keep(&dispatchWrite{Method: "open_ask", Name: "ask_person", Target: key, For: a.AskedOf, Text: a.Text, Link: created.Link})
	return created, nil
}

func (w dryWriter) DeleteComment(_ context.Context, id string) error {
	w.keep(&dispatchWrite{Method: "delete_comment", Name: "undo", Target: id})
	return nil
}

func (w dryWriter) RetractAsk(_ context.Context, id string) error {
	w.keep(&dispatchWrite{Method: "retract_ask", Name: "undo", Target: id})
	return nil
}

func (w dryWriter) CloseIssue(_ context.Context, key, reason string) error {
	w.keep(&dispatchWrite{Method: "close_issue", Name: "undo", Target: key, Text: reason})
	return nil
}

// dispatchReads are the Dispatch reads a replay makes: the function set's
// (tools.Records), and the project keys the loop reads. *dispatch.Client
// makes them.
type dispatchReads interface {
	Search(ctx context.Context, query string, limit int) ([]dispatch.SearchHit, error)
	Read(ctx context.Context, ref string) (dispatch.Item, error)
	Issue(ctx context.Context, key string) (*dispatch.Issue, error)
	RoleHolders(ctx context.Context, key string) ([]dispatch.RoleHolder, error)
	People(ctx context.Context, query string) ([]dispatch.Person, error)
	Projects(ctx context.Context) ([]string, error)
}

// recordedRecords is the replay's Dispatch reads: the real client, with
// every call kept for the report: its method, argument, time and error.
type recordedRecords struct {
	next dispatchReads
	log  *replayLog
}

func (r recordedRecords) keep(method, argument string, op operation, err error) {
	r.log.called(&dispatchCall{At: op.at, Recording: op.recording, Took: time.Since(op.at), Method: method, Argument: argument, Err: errText(err)})
}

func (r recordedRecords) Search(ctx context.Context, query string, limit int) ([]dispatch.SearchHit, error) {
	op := r.log.begin()
	hits, err := r.next.Search(ctx, query, limit)
	r.keep("search", fmt.Sprintf("%q (limit %d)", query, limit), op, err)
	return hits, err
}

func (r recordedRecords) Read(ctx context.Context, ref string) (dispatch.Item, error) {
	op := r.log.begin()
	item, err := r.next.Read(ctx, ref)
	r.keep("read", ref, op, err)
	return item, err
}

func (r recordedRecords) Issue(ctx context.Context, key string) (*dispatch.Issue, error) {
	op := r.log.begin()
	issue, err := r.next.Issue(ctx, key)
	r.keep("issue", key, op, err)
	return issue, err
}

func (r recordedRecords) RoleHolders(ctx context.Context, key string) ([]dispatch.RoleHolder, error) {
	op := r.log.begin()
	holders, err := r.next.RoleHolders(ctx, key)
	r.keep("role_holders", key, op, err)
	return holders, err
}

func (r recordedRecords) People(ctx context.Context, query string) ([]dispatch.Person, error) {
	op := r.log.begin()
	people, err := r.next.People(ctx, query)
	r.keep("people", fmt.Sprintf("%q", query), op, err)
	return people, err
}

func (r recordedRecords) Projects(ctx context.Context) ([]string, error) {
	op := r.log.begin()
	keys, err := r.next.Projects(ctx)
	r.keep("projects", "", op, err)
	return keys, err
}

// replayStore is the function set's store in a replay (tools.Store): the
// scratch ledger, which holds the replayed sessions, what the live
// transcription gave of them and their voice record, and the unit's
// database, read only, for its past meetings, as the function reads them on
// the unit. unitErr is why the unit's database cannot be read, when it
// cannot.
type replayStore struct {
	*storage.SQLiteStore
	unit    *storage.ReadOnly
	unitErr error
}

func (s *replayStore) PastMeetings(query string, limit int) ([]storage.PastMeeting, error) {
	if s.unit == nil {
		return nil, fmt.Errorf("the past meetings: %w", s.unitErr)
	}
	return s.unit.PastMeetings(query, limit)
}

// The build fails if the replay's store stops being the function set's.
var _ tools.Store = (*replayStore)(nil)

// errText is err's text, "" for none.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
