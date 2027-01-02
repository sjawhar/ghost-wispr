// Package envoynative runs the unit's Envoy session on the mail path the
// secrets broker names for it. Envoy moves each session from the listener's
// path ("legacy": the unit registers at the listener and takes relay frames,
// internal/envoy) to its native path ("native": the session takes its own
// mail from Envoy's read service through Envoy's Go library nativeclient),
// and can move it back. Each broker token names the session's path, so the
// unit follows the tokens: a Follower trades them, runs one of the two
// transports at a time, and changes over when a token names the other path,
// without a restart.
//
// On the native path the unit is a nativeclient host that takes no role:
// each message goes to the same Deliver a relay frame goes to, and the host
// records what it handled before it says so, in the unit's SQLite store
// (Store). Sending, lookups and publishing stay on the listener's HTTP API on
// both paths (envoy.Caller).
package envoynative

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/sjawhar/envoy/cipheraddr"
	"github.com/sjawhar/envoy/cipherclient"
	"github.com/sjawhar/envoy/listenerwire/native"
	"github.com/sjawhar/envoy/nativeclient"
	"github.com/sjawhar/envoy/natscred"
	"github.com/sjawhar/envoy/natsurl"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// The mail paths, as the broker's token answer words them.
const (
	PathLegacy = "legacy"
	PathNative = "native"
)

// Paths are the mail paths the unit's program can run, as each of its
// trades names them: the follower's own (NewClient) and those of the token
// its calls to the listener present (brokertoken.Config.Paths). A session
// whose last sign-in named no native path cannot be moved to it.
var Paths = []string{PathLegacy, PathNative}

// Transport is the transport that runs: none, PathLegacy or PathNative.
type Transport string

// The transports.
const (
	NoTransport     Transport = ""
	LegacyTransport Transport = PathLegacy
	NativeTransport Transport = PathNative
)

// pathAnotherList is the token's path problem for a list of projects that
// differs from the one the session's connections hold; the hub admits the
// token once that list is free. cipherclient.PathAnotherList in the library,
// whose public package does not name it.
const pathAnotherList = "another_list"

// askEvery is how long the follower waits before it asks for a token again
// after a trade or a sign-in failed: cipherclient.PathAskEvery in the
// library, whose public package does not name it.
const askEvery = 30 * time.Second

// tradeTimeout bounds the first trade of each sign-in.
const tradeTimeout = 30 * time.Second

// switchTimeout bounds the stop of one transport when the follower changes
// over to the other.
const switchTimeout = 10 * time.Second

// nativeName is the name of the unit's connections on the native path, as
// the NATS servers list them.
const nativeName = "ghost-wispr-native"

// errRightsChanged is a dial's error where the last token gave the session
// other rights than those the dial was for: the session dials again under
// the new ones.
var errRightsChanged = errors.New("envoynative: the sign-in gave the session other rights than those of this dial")

// Store is the unit's durable record of its session mail on the native path:
// the store's methods of the same names (internal/storage). Each write is
// durable when it returns nil.
type Store interface {
	EnvoyNativeAnswer(kind, item string, givenAt uint64) (answer string, ok bool, err error)
	RecordEnvoyNativeAnswer(session, kind, item string, givenAt uint64, answer string, at, listConfirmedAt time.Time) error
	PruneEnvoyNativeAnswers(before time.Time) (int64, error)
	EnvoyNativeMail(session string) (state string, listConfirmedAt time.Time, ok bool, err error)
	SaveEnvoyNativeMail(session, state string, listConfirmedAt time.Time) error
}

// Config is what a Follower runs with.
type Config struct {
	// Session is the unit's Envoy session id (envoy.LoadSessionID).
	Session string
	// Client trades the unit's tokens for Session with Paths (NewClient).
	Client *cipherclient.Client
	// Server is the URL of the native path's NATS servers
	// (voice.envoy_native_url): wss, or nats or tls.
	Server string
	// Store keeps the host's record (Store).
	Store Store
	// Deliver takes one message, as envoy.SessionConfig.Deliver does.
	Deliver func(ctx context.Context, message *envoy.Message) error
	// Legacy starts the legacy session, today's, and returns what stops it
	// and waits for its stop. The session calls lost each time its connection
	// to the hub ends, so the follower asks which path the session is on.
	Legacy func(ctx context.Context, lost func()) (stop func(context.Context))
	// Running, when set, is told each time the transport that runs changes,
	// from one goroutine at a time.
	Running func(Transport)
	// Presence is what the session's heartbeat says of it on the native path.
	Presence native.Presence
	// Log is slog.Default when nil.
	Log *slog.Logger

	// Dial, Times, Now and AskEvery are for tests: Dial nil dials Server
	// over NATS (nativeclient.NATS), the zero Times are the library's, Now
	// nil is time.Now and AskEvery zero is askEvery.
	Dial     nativeclient.Dial
	Times    nativeclient.Times
	Now      func() time.Time
	AskEvery time.Duration
}

// NewClient is the follower's client at the broker at brokerURL for
// session: it trades subject, the unit's Google identity
// (brokertoken.GoogleSubject), with a fresh P-256 key, names Paths, and
// declines a launcher credential. httpClient nil has tradeTimeout.
func NewClient(brokerURL, session string, subject cipherclient.Source, httpClient *http.Client, log *slog.Logger) (*cipherclient.Client, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("envoynative: make the client's key: %w", err)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: tradeTimeout}
	}
	client, err := cipherclient.New(cipherclient.Config{
		BrokerURL: cipheraddr.New(brokerURL), Key: key, Subject: subject, Session: session,
		Paths: slices.Clone(Paths), NoLauncherCredential: true, HTTP: httpClient, UserAgent: "ghost-wispr", Log: log,
	})
	if err != nil {
		return nil, fmt.Errorf("envoynative: %w", err)
	}
	return client, nil
}

// Follower runs the unit's session on the path its tokens name.
type Follower struct {
	cfg    Config
	log    *slog.Logger
	option nats.Option
	keeper natscred.Keeper
	dial   nativeclient.Dial
	turn   chan struct{}

	mu       sync.Mutex
	want     Transport
	problem  string
	rights   nativeclient.Rights
	open     *connection
	native   *nativeRun
	stopCtx  context.Context
	lostAt   time.Time
	finished bool

	// current and legacyStop belong to the switcher's goroutine.
	current    Transport
	legacyStop func(context.Context)
}

// nativeRun is the native session that runs and its host. over says the
// session heard WordOldPath: its connection was the last one.
type nativeRun struct {
	session *nativeclient.Session
	host    *host
	over    bool
}

// New checks cfg and makes a Follower.
func New(cfg Config) (*Follower, error) {
	switch {
	case cfg.Client == nil:
		return nil, errors.New("envoynative: no broker client")
	case cfg.Store == nil || cfg.Deliver == nil || cfg.Legacy == nil:
		return nil, errors.New("envoynative: a follower needs a store, a deliver and a legacy session")
	case !native.ValidNativeSessionID(cfg.Session):
		return nil, errors.New("envoynative: the unit's session id is not one of the native path")
	case cfg.Dial == nil && natsurl.Refusal(cfg.Server) != "":
		return nil, fmt.Errorf("envoynative: the native servers' URL is refused: %s", natsurl.Refusal(cfg.Server))
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.AskEvery <= 0 {
		cfg.AskEvery = askEvery
	}
	f := &Follower{cfg: cfg, log: cfg.Log.With("envoy_session", cfg.Session), turn: make(chan struct{}, 1)}
	f.option, f.keeper = natscred.Session(cfg.Client)
	f.dial = cfg.Dial
	if f.dial == nil {
		f.dial = natsDial(cfg.Server, cfg.Session)
	}
	return f, nil
}

// natsDial dials server over NATS for session, as the library's delivery
// probe does: no server that one announces, and TLS for each where server
// asks for it.
func natsDial(server, session string) nativeclient.Dial {
	named := natsurl.Named([]string{server})
	asListed := []nats.Option{nats.IgnoreDiscoveredServers()}
	if natsurl.AsksForTLS(named[0]) {
		asListed = append(asListed, nats.Secure())
	}
	dial := nativeclient.NATS(nativeclient.NATSConfig{Servers: named, Session: session, Name: nativeName, NoRoles: true})
	return func(ctx context.Context, rights nativeclient.Rights, events nativeclient.Events) (nativeclient.Connection, error) {
		rights.NATS = slices.Concat(rights.NATS, asListed)
		return dial(ctx, rights, events)
	}
}

// Start runs the follower until ctx ends or the returned stop is called.
// Nothing runs before the broker's first answer; a first trade that fails
// starts the legacy session, so the unit is never deaf because the broker
// cannot be read. stop stops the transport that runs, by the deadline of its
// ctx: the native session with Stop, never End, since the session goes on at
// the unit's next start.
func (f *Follower) Start(ctx context.Context) (stop func(context.Context)) {
	ctx, cancel := context.WithCancel(ctx)
	var loops sync.WaitGroup
	loops.Add(2)
	go func() {
		defer loops.Done()
		f.signIns(ctx)
	}()
	go func() {
		defer loops.Done()
		f.switches(ctx)
	}()
	var once sync.Once
	return func(stopCtx context.Context) {
		once.Do(func() {
			f.mu.Lock()
			f.stopCtx = stopCtx
			f.mu.Unlock()
			cancel()
		})
		done := make(chan struct{})
		go func() {
			loops.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-stopCtx.Done():
			f.log.Warn("envoy: the unit's session did not stop before the shutdown deadline", "error", context.Cause(stopCtx))
		}
	}
}

// signIns trades a token, follows it, and then each renewal (Client.Run),
// again after askEvery where a sign-in ends with an error.
func (f *Follower) signIns(ctx context.Context) {
	for ctx.Err() == nil {
		err := f.signIn(ctx)
		if ctx.Err() != nil {
			return
		}
		f.signInFailed(err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(f.cfg.AskEvery):
		}
	}
}

func (f *Follower) signIn(ctx context.Context) error {
	first, cancel := context.WithTimeout(ctx, tradeTimeout)
	token, err := f.cfg.Client.Token(first)
	cancel()
	if err != nil {
		return err
	}
	if err := f.signedIn(ctx, token); err != nil {
		return err
	}
	return f.cfg.Client.Run(ctx, f.signedIn)
}

func (f *Follower) signInFailed(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.problem = ""
	if f.want != NoTransport {
		f.log.Warn("envoy: the unit's session cannot sign in now; what runs keeps running", "transport", string(f.want), "error", err)
		return
	}
	f.log.Warn("envoy: the broker cannot tell the unit's session its path now; the session runs on the legacy path", "error", err)
	f.want = LegacyTransport
	f.nudge()
}

// signedIn follows one token, as the library's delivery probe does: native
// runs the native session, legacy or an answer with neither a path nor a
// problem (an older broker) the legacy session, and a problem with no path
// keeps what runs. With nothing running yet it starts the legacy session,
// so the unit hears its mail while the broker cannot tell the path.
func (f *Follower) signedIn(_ context.Context, token *cipherclient.Token) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finished {
		return nil
	}
	defer f.nudge()
	problem := token.PathProblem
	news := problem != f.problem
	f.problem = problem
	switch {
	case token.Path == PathNative:
		if f.want != NativeTransport {
			f.log.Info("envoy: the broker names the native path for the unit's session", "path_change", pathPlace(token))
		}
		f.want = NativeTransport
	case token.Path != "" || problem == "":
		if f.want != LegacyTransport {
			f.log.Info("envoy: the broker names the legacy path for the unit's session", "path", token.Path)
		}
		f.want = LegacyTransport
		f.rights, f.open = nativeclient.Rights{}, nil
		return nil
	default:
		if news {
			f.log.Warn("envoy: the broker cannot tell the unit's session its path now; what runs keeps running", "problem", problem, "transport", string(f.want))
		}
		if f.want == NoTransport {
			f.want = LegacyTransport
		}
		return nil
	}
	if problem != "" && news {
		f.log.Warn("envoy: the broker names the native path, and a problem that keeps the hub from admitting the session now", "problem", problem)
	}
	if problem != "" && f.open != nil {
		return nil
	}
	authority, err := token.Authority()
	var rights nativeclient.Rights
	if err == nil {
		rights, err = nativeclient.NewRights(f.cfg.Session, authority, f.option)
	}
	if err != nil {
		return fmt.Errorf("envoynative: the rights of the token: %w", err)
	}
	if place := token.PathPlace; place != nil {
		change := uint64(*place)
		rights.PathChange = &change
	}
	if !sameRights(rights, f.rights) {
		f.open = nil
	}
	f.rights = rights
	if f.native != nil && !f.native.over {
		f.native.session.SetRights(rights)
		f.native.host.rights(rights.Projects)
	}
	return nil
}

func pathPlace(token *cipherclient.Token) any {
	if token.PathPlace == nil {
		return nil
	}
	return *token.PathPlace
}

func sameRights(a, b nativeclient.Rights) bool {
	return a.Context == b.Context && a.Authority == b.Authority
}

// nudge has the switcher look at what should run. f.mu may be held.
func (f *Follower) nudge() {
	select {
	case f.turn <- struct{}{}:
	default:
	}
}

// dialNative is the native session's Dial: it takes the current token, and
// dials only where that names the native path and the session's rights.
func (f *Follower) dialNative(ctx context.Context, rights nativeclient.Rights, events nativeclient.Events) (nativeclient.Connection, error) {
	f.disconnected(nil)
	token, err := f.cfg.Client.Token(ctx)
	if err == nil {
		err = f.signedIn(ctx, token)
	}
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	want, same := f.want, sameRights(rights, f.rights)
	f.mu.Unlock()
	switch {
	case want != NativeTransport:
		return nil, nativeclient.ErrOldPath
	case !same:
		return nil, errRightsChanged
	case token.Path == "":
		return nil, &nativeclient.PathUnknownError{Reason: token.PathProblem}
	}
	c := &connection{}
	lost := events.Lost
	events.Lost = func(err error) {
		f.disconnected(c)
		lost(err)
	}
	c.Connection, err = f.dial(ctx, rights, events)
	if err != nil {
		f.keeper.Failed(err)
		if token.PathProblem == pathAnotherList && errors.Is(err, nats.ErrAuthorization) {
			return nil, &nativeclient.ListHeldError{Differs: token.ListDiffers}
		}
		return nil, err
	}
	f.mu.Lock()
	if !c.broken && sameRights(rights, f.rights) {
		f.open = c
	}
	f.mu.Unlock()
	return c, nil
}

// connection is a native connection, which the follower knows as the one
// that stands until it breaks.
type connection struct {
	nativeclient.Connection
	broken bool
}

// disconnected forgets c, or any connection where c is nil, as the one that
// stands.
func (f *Follower) disconnected(c *connection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c != nil {
		c.broken = true
	}
	if c == nil || f.open == c {
		f.open = nil
	}
}

// legacyLost is the legacy session's word that its connection ended: the
// follower asks for a token at once, at most once per askEvery, so a move
// to the native path shows without waiting for the token's renewal.
func (f *Follower) legacyLost() {
	f.mu.Lock()
	now := f.cfg.Now()
	due := f.lostAt.IsZero() || now.Sub(f.lostAt) >= f.cfg.AskEvery
	if due {
		f.lostAt = now
	}
	f.mu.Unlock()
	if due {
		f.cfg.Client.Wake()
	}
}

// told is what the follower does with the host's words: new rights where
// the session wants them, and the legacy path once the native one is over.
func (f *Follower) told(w nativeclient.Word) {
	switch w.Kind {
	case nativeclient.WordRightsWanted:
		f.cfg.Client.Wake()
	case nativeclient.WordOldPath:
		f.mu.Lock()
		if f.native != nil {
			f.native.over = true
		}
		f.want = LegacyTransport
		f.nudge()
		f.mu.Unlock()
		f.cfg.Client.Wake()
	}
}

// switches runs the transport that the last token named, one at a time,
// until ctx ends, and then stops it.
func (f *Follower) switches(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			f.mu.Lock()
			f.finished = true
			stopCtx := f.stopCtx
			f.mu.Unlock()
			if stopCtx == nil {
				var cancel context.CancelFunc
				stopCtx, cancel = context.WithTimeout(context.Background(), switchTimeout)
				defer cancel()
			}
			f.stopCurrent(stopCtx)
			return
		case <-f.turn:
			f.switchOnce(ctx)
		}
	}
}

func (f *Follower) switchOnce(ctx context.Context) {
	f.mu.Lock()
	want := f.want
	over := f.native != nil && f.native.over
	f.mu.Unlock()
	switchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), switchTimeout)
	defer cancel()
	if f.current == NativeTransport && over {
		f.stopNative(switchCtx)
	}
	if want == NoTransport || want == f.current {
		return
	}
	f.stopCurrent(switchCtx)
	switch want {
	case LegacyTransport:
		f.legacyStop = f.cfg.Legacy(ctx, f.legacyLost)
		f.running(LegacyTransport)
		f.log.Info("envoy: the unit's session runs on the legacy path")
	case NativeTransport:
		if err := f.startNative(); err != nil {
			f.log.Warn("envoy: the unit's session cannot start on the native path; trying again", "error", err, "retry_in", f.cfg.AskEvery)
			time.AfterFunc(f.cfg.AskEvery, f.nudge)
			return
		}
		f.running(NativeTransport)
		f.log.Info("envoy: the unit's session runs on the native path")
	}
}

func (f *Follower) running(t Transport) {
	f.current = t
	if f.cfg.Running != nil {
		f.cfg.Running(t)
	}
}

func (f *Follower) stopCurrent(ctx context.Context) {
	switch f.current {
	case LegacyTransport:
		if f.legacyStop != nil {
			f.legacyStop(ctx)
		}
		f.legacyStop = nil
		f.running(NoTransport)
	case NativeTransport:
		f.stopNative(ctx)
	}
}

// stopNative stops the native session by ctx's deadline, and then its host.
func (f *Follower) stopNative(ctx context.Context) {
	f.mu.Lock()
	run := f.native
	f.native, f.open = nil, nil
	f.mu.Unlock()
	if run != nil {
		run.session.Stop(ctx)
		run.host.close()
	}
	f.running(NoTransport)
}

// startNative starts the native session with what the store holds of its
// mail, after it has stored the time of the first connection where it holds
// nothing, so the session's ListConfirmedAt is durable and never zero.
func (f *Follower) startNative() error {
	record, confirmed, err := f.loadMail()
	if err != nil {
		return err
	}
	mail := record.mail
	mail.ListConfirmedAt = confirmed
	mail.Changes = slices.Clone(mail.Changes)
	h := newHost(f.cfg.Session, f.cfg.Store, record, f.cfg.Deliver, f.log, f.cfg.Now, f.told)
	f.mu.Lock()
	rights := f.rights
	f.mu.Unlock()
	presence := f.cfg.Presence
	session, err := nativeclient.Start(nativeclient.Config{
		Session: f.cfg.Session, ClientInstanceID: uuid.NewString(), Host: h, Rights: rights, Dial: f.dialNative,
		Presence: func() native.Presence { return presence }, Times: f.cfg.Times, Log: f.log, Mail: &mail,
	})
	if err != nil {
		h.close()
		return fmt.Errorf("envoynative: %w", err)
	}
	h.started(session)
	f.mu.Lock()
	f.native = &nativeRun{session: session, host: h}
	f.mu.Unlock()
	return nil
}

// loadMail reads the record of the session's mail. With none it stores an
// empty one with now as the time since when mail can be missing; with one it
// cannot read, it keeps that text and stores now as that time, and the
// record counts as lost.
func (f *Follower) loadMail() (mailRecord, time.Time, error) {
	text, confirmed, ok, err := f.cfg.Store.EnvoyNativeMail(f.cfg.Session)
	if err != nil {
		return mailRecord{}, time.Time{}, err
	}
	now := f.cfg.Now()
	if !ok {
		text, err = mailRecord{}.encode()
		if err != nil {
			return mailRecord{}, time.Time{}, err
		}
		if err := f.cfg.Store.SaveEnvoyNativeMail(f.cfg.Session, text, now); err != nil {
			return mailRecord{}, time.Time{}, err
		}
		return mailRecord{}, now, nil
	}
	record, err := decode(text)
	if err != nil {
		f.log.Warn("envoy native: the record of the session's mail cannot be read; mail since now can be missing", "error", err)
		if err := f.cfg.Store.SaveEnvoyNativeMail(f.cfg.Session, text, now); err != nil {
			return mailRecord{}, time.Time{}, err
		}
		return mailRecord{lost: true, mail: nativeclient.SessionMail{ProjectRecordLost: true}}, now, nil
	}
	if confirmed.IsZero() {
		confirmed = now
		if err := f.cfg.Store.SaveEnvoyNativeMail(f.cfg.Session, text, now); err != nil {
			return mailRecord{}, time.Time{}, err
		}
	}
	return record, confirmed, nil
}
