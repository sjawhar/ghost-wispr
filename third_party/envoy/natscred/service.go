package natscred

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/internal/googleidentity"
	"github.com/sjawhar/envoy/internal/redact"
	"github.com/sjawhar/envoy/natsconn"
)

const ServiceUser = "service"

const StepDownUser = "stepdown"

// CatchupStoreUser and CatchupAnswerUser are the two CONNECT users of the read service, which signs in
// with one token as both: its storage login holds the natsgrant.CatchupStore grant and its answering
// login the natsgrant.CatchupAnswer grant.
const (
	CatchupStoreUser  = "catchup-store"
	CatchupAnswerUser = "catchup-answer"
)

// CaptureReadUser selects an account's capture-read entry and its natsgrant.CaptureRead grant,
// separately from the default entry.
const CaptureReadUser = "capture-read"

// RoleServiceUser is the CONNECT user of the role service, whose one connection holds the
// natsgrant.RoleService grant.
const RoleServiceUser = "role-service"

// RoleStorageUser is the CONNECT user of the role service's storage identity. It selects an
// account's role-storage entry, so that one account can also hold the entry of the role service's
// other sign-in.
const RoleStorageUser = "role-storage"

// AuditDrillUser and AuditDrillControlUser select an account's audit-drill and audit-drill-control
// entries, so one account can hold both beside its default entry.
const (
	AuditDrillUser        = "audit-drill"
	AuditDrillControlUser = "audit-drill-control"
)

const ClickHouseUser = "clickhouse"

// FanoutUser and FanoutAnswerUser are the two CONNECT users of fan-out, which signs in with one token
// as both: its storing login holds the natsgrant.Fanout grant and its answering login the
// natsgrant.FanoutAnswer grant.
const (
	FanoutUser       = "fanout"
	FanoutAnswerUser = "fanout-answer"
)

// ProgramUser is the CONNECT user of a program that follows topics with its own service account's token as the
// password (package program). A program is no service of a deployment, so no setting lists its account.
const ProgramUser = "program"

// HoldCensusUser is the CONNECT user of the writer hold's census reader, which the auth service
// admits only while the hold row reads held, in the system account.
const HoldCensusUser = "hold-census"

// ConnectionCutUser is the CONNECT user of the auth service's own login that lists and ends the hub's
// connections, in the system account. The auth service refuses it while the writer hold's row reads
// held.
const ConnectionCutUser = "connection-cut"

// OperatorUserPrefix begins the CONNECT user of the held operator's user in each store account
// of the account layout, operator-<account word>, which the auth service admits only while the
// hold row reads held, in that account. On a server with the tag envoy-layout-native, which has no hold, it
// admits that user at all times.
const OperatorUserPrefix = "operator-"

// ReaderUserPrefix begins the CONNECT user of the diagnostic reader of one store account on a server with the
// tag envoy-layout-native, jsread-<account word>. Elsewhere that reader signs in as ServiceUser.
const ReaderUserPrefix = "jsread-"

// BackupUserPrefix begins the CONNECT user that copies the stores of one store account on a server with the
// tag envoy-layout-native, backup-<account word>.
const BackupUserPrefix = "backup-"

// IsServiceUser reports whether user is a CONNECT user that a service presents beside its
// platform identity token: ServiceUser, StepDownUser, CaptureReadUser, RoleServiceUser,
// RoleStorageUser, AuditDrillUser, AuditDrillControlUser, CatchupStoreUser, CatchupAnswerUser,
// FanoutUser, FanoutAnswerUser, HoldCensusUser, ConnectionCutUser, or OperatorUserPrefix or
// ReaderUserPrefix and one account word of lower-case letters, digits and '_'. Every other user is no
// service's, so the auth service reads no platform token beside it. Which entry a user asks for, and
// whether a step declares the store account such a user names, is the auth service's to decide.
func IsServiceUser(user string) bool {
	switch user {
	case ServiceUser, StepDownUser, CaptureReadUser, RoleServiceUser, RoleStorageUser, AuditDrillUser,
		AuditDrillControlUser, CatchupStoreUser, CatchupAnswerUser, FanoutUser, FanoutAnswerUser, HoldCensusUser, ConnectionCutUser:
		return true
	}
	word, named := strings.CutPrefix(user, OperatorUserPrefix)
	if !named {
		word, named = strings.CutPrefix(user, ReaderUserPrefix)
	}
	return named && word != "" && !strings.ContainsFunc(word, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_'
	})
}

// ServiceRenewBefore is what a service's token must have left, and more, for its keeper to use it for
// another login. With less left each login would end sooner than the one before, so the keeper waits
// for a later token. What writes the token replaces it at least this long before it expires.
const ServiceRenewBefore = 10 * time.Minute

// LoginLife is the longest the hub's auth callout keeps a user it admits, whatever its credential
// allows; natsgrant.CalloutUserLife is this. nats-server closes a connection when its user ends.
const LoginLife = 900 * time.Second

// ShortestDrawnToken is the least that a service's token must have left for the hub's auth callout to
// draw the length of its login.
const ShortestDrawnToken = 2 * time.Minute

// ShortestCalloutLife is the shortest login the hub's auth callout gives a service whose token has
// left to live, left being at most LoginLife: seven tenths of left, or all of left when less than two
// minutes are left. A hub that draws the length of each login draws evenly from here up to left, so
// that logins that began together need not end together, and it draws nothing in a token's last two
// minutes, where a client that renews early would sign in again and again. A service's keeper counts
// each login's end from here, so it logs in again before the shortest login ends whether or not the
// hub draws. A callout that draws must take its shortest draw from this function, so the two agree.
func ShortestCalloutLife(left time.Duration) time.Duration {
	if left < ShortestDrawnToken {
		return left
	}
	return left * 7 / 10
}

// ServiceLoginRenewBefore is how long before the shortest login the hub can give ends
// (ShortestCalloutLife) a service's keeper starts to log in again at the latest, on a token that
// expires no sooner than its own: the hub ends each login at most LoginLife after it began however
// long the token lives, and NATS renews no login on a live connection. The keeper draws the moment
// anew for each login, from the last two fifths of the wait until then, so that two copies of a
// service whose tokens end together do not stay in step and lose their connections together. From
// the drawn moment the keeper probes once a second until the hub admits a token or the connection
// logs in again.
const ServiceLoginRenewBefore = 2 * time.Minute

const servicePoll = time.Second

type TokenReader interface {
	Read() (string, error)
}

func Service(reader TokenReader) (nats.Option, Keeper) {
	return serviceCredentialOf(reader, ServiceUser)
}

// CatchupStore is the connection credential of the read service's storage login.
func CatchupStore(reader TokenReader) (nats.Option, Keeper) {
	return serviceCredentialOf(reader, CatchupStoreUser)
}

// CatchupAnswer is the connection credential of the read service's answering login.
func CatchupAnswer(reader TokenReader) (nats.Option, Keeper) {
	return serviceCredentialOf(reader, CatchupAnswerUser)
}

func StepDown(reader TokenReader) (nats.Option, Keeper) {
	return serviceCredentialOf(reader, StepDownUser)
}

func ConnectionCut(reader TokenReader) (nats.Option, Keeper) {
	return serviceCredentialOf(reader, ConnectionCutUser)
}

// RoleService is the connection credential of the role service.
func RoleService(reader TokenReader) (nats.Option, Keeper) {
	return serviceCredentialOf(reader, RoleServiceUser)
}

func RoleStorage(reader TokenReader) (nats.Option, Keeper) {
	return serviceCredentialOf(reader, RoleStorageUser)
}

func serviceCredentialOf(reader TokenReader, user string) (nats.Option, Keeper) {
	credential := &serviceCredential{user: user, reader: reader, draw: rand.Int64N}
	return allOf(nats.UserInfoHandler(credential.userInfo), nats.IgnoreAuthErrorAbort()), credential
}

type serviceCredential struct {
	user              string
	reader            TokenReader
	clock             clock.Clock
	life, renewBefore time.Duration
	draw              func(n int64) int64

	mu        sync.Mutex
	presented map[string]presentation
	last      string
}

type presentation struct {
	first, last, expiry time.Time
}

func (c *serviceCredential) userInfo() (string, string) {
	token, err := c.reader.Read()
	if err != nil {
		token = ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clk().Now()
	c.last = token
	for each, held := range c.presented {
		if !held.expiry.After(now) {
			delete(c.presented, each)
		}
	}
	if expiry, err := ExpiryOf(token); err == nil && expiry.After(now) {
		held, seen := c.presented[token]
		if !seen {
			held = presentation{first: now, expiry: expiry}
		}
		held.last = now
		if c.presented == nil {
			c.presented = map[string]presentation{}
		}
		c.presented[token] = held
	}
	return c.user, token
}

func (c *serviceCredential) presentedFor(since, loggedIn time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	chosen, earliest := "", time.Time{}
	for token, held := range c.presented {
		if held.first.After(loggedIn) || !held.last.After(since) || !held.expiry.After(loggedIn) {
			continue
		}
		if chosen == "" || held.expiry.Before(earliest) {
			chosen, earliest = token, held.expiry
		}
	}
	if chosen == "" {
		return c.last
	}
	return chosen
}

func (c *serviceCredential) clk() clock.Clock {
	return cmp.Or[clock.Clock](c.clock, clock.Real())
}

func (c *serviceCredential) loginEnd(loggedIn, expiry time.Time) time.Time {
	return loggedIn.Add(ShortestCalloutLife(min(cmp.Or(c.life, LoginLife), expiry.Sub(loggedIn))))
}

func (c *serviceCredential) renewal(loggedIn, expiry time.Time) time.Time {
	longest := c.loginEnd(loggedIn, expiry).Sub(loggedIn) - cmp.Or(c.renewBefore, ServiceLoginRenewBefore)
	if longest <= 0 {
		return loggedIn
	}
	shortest := longest * 3 / 5
	return loggedIn.Add(shortest + time.Duration(c.draw(int64(longest-shortest)+1)))
}

// Failed does nothing: each login reads the token again.
func (c *serviceCredential) Failed(error) {}

// Keep tries to log nc in again before the hub ends its login. It counts from one token: of the
// tokens the credential presented, on any connection, since nc's login before and still alive at
// nc's last login, refused ones included, the one that expires first, or else the last token the
// credential read. At the moment it drew from that login and that token, it probes the token the
// reader holds, and it reconnects nc once the hub admits the probe, a reconnect that Renewals counts
// as a planned renewal; the reconnect reads the token again. It counts each login from the moment nc
// reads itself connected, so a reconnect nats.go makes by itself starts the count again. From the
// drawn moment it reads the token again a second after each attempt that finds no token it may take:
// a read that begins more than ServiceRenewBefore before the token it counts from expires takes a
// token that expires no sooner than it, and a later read takes only a later token, such as one the
// kubelet has written. Once the reader holds a token it may take and the hub would admit it, Keep
// reconnects.
func (c *serviceCredential) Keep(ctx context.Context, nc *nats.Conn) {
	ctx, stop := untilClosed(ctx, nc)
	defer stop()
	connected := nc.StatusChanged(nats.CONNECTED)
	defer nc.RemoveStatusListener(connected)
	loggedIn, since := c.clk().Now(), time.Time{}
	mine := c.presentedFor(since, loggedIn)
	login := func() {
		since, loggedIn = loggedIn, c.clk().Now()
		mine = c.presentedFor(since, loggedIn)
	}
	for {
		expiry, err := ExpiryOf(mine)
		wait := servicePoll
		if err == nil {
			wait = c.renewal(loggedIn, expiry).Sub(c.clk().Now())
		}
		relogged, live := c.await(ctx, connected, wait)
		switch {
		case !live || nc.IsClosed():
			return
		case relogged:
			login()
			continue
		case err != nil:
			mine = c.presentedFor(since, c.clk().Now())
			continue
		}
		relogged, live = c.admitLater(ctx, nc, connected, expiry)
		if !live {
			return
		}
		if !relogged && !renewOn(ctx, nc, connected) {
			return
		}
		login()
	}
}

func (c *serviceCredential) admitLater(ctx context.Context, nc *nats.Conn, connected <-chan nats.Status, expiry time.Time) (relogged, live bool) {
	usable := func() bool { return nc.Status() == nats.CONNECTED }
	for {
		if !usable() {
			live := awaitLogin(ctx, connected)
			return live, live
		}
		again := c.clk().Now().Before(expiry.Add(-ServiceRenewBefore))
		if token, err := c.reader.Read(); err == nil {
			if offered, err := ExpiryOf(token); err == nil && (offered.After(expiry) || again && offered.Equal(expiry)) &&
				usable() && probe(nc, c.user, token) == nil {
				select {
				case <-connected:
					return true, ctx.Err() == nil
				default:
				}
				if !usable() {
					live := awaitLogin(ctx, connected)
					return live, live
				}
				return false, ctx.Err() == nil
			}
		}
		relogged, live := c.await(ctx, connected, servicePoll)
		if !live || nc.IsClosed() {
			return false, false
		}
		if relogged {
			return true, true
		}
	}
}

func probe(nc *nats.Conn, user, token string) error {
	from := &nc.Opts
	opts := nats.GetDefaultOptions()
	opts.Url, opts.Servers, opts.NoRandomize, opts.IgnoreDiscoveredServers = from.Url, from.Servers, from.NoRandomize, from.IgnoreDiscoveredServers
	opts.InProcessServer = from.InProcessServer
	opts.Name = strings.TrimSpace(from.Name + " probe")
	opts.Secure, opts.TLSConfig, opts.TLSHandshakeFirst = from.Secure, from.TLSConfig, from.TLSHandshakeFirst
	opts.TLSCertCB, opts.RootCAsCB = from.TLSCertCB, from.RootCAsCB
	opts.Timeout, opts.Dialer, opts.CustomDialer, opts.SkipHostLookup = from.Timeout, from.Dialer, from.CustomDialer, from.SkipHostLookup
	opts.ProxyPath, opts.Compression = from.ProxyPath, from.Compression
	opts.WebSocketConnectionHeaders, opts.WebSocketConnectionHeadersHandler = from.WebSocketConnectionHeaders, from.WebSocketConnectionHeadersHandler
	opts.User, opts.Password = user, token
	opts.AllowReconnect = false
	conn, err := natsconn.Connect("", func(o *nats.Options) error {
		*o = opts
		return nil
	})
	if err != nil {
		return err
	}
	conn.Close()
	return nil
}

func (c *serviceCredential) await(ctx context.Context, connected <-chan nats.Status, d time.Duration) (relogged, live bool) {
	select {
	case <-connected:
		return true, true
	default:
	}
	if d <= 0 {
		return false, ctx.Err() == nil
	}
	timer := c.clk().NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, false
	case <-connected:
		return true, true
	case <-timer.C():
		return false, true
	}
}

func awaitLogin(ctx context.Context, connected <-chan nats.Status) bool {
	select {
	case <-ctx.Done():
		return false
	case <-connected:
		return true
	}
}

func ServiceFile(path, setting string) TokenReader {
	return serviceFile{path: path, setting: setting}
}

type serviceFile struct {
	path, setting string
}

func (f serviceFile) Read() (string, error) {
	contents, err := os.ReadFile(f.path)
	if err != nil {
		return "", fmt.Errorf("natscred: %s names a service token file that could not be read: %w", f.setting, redact.File(err))
	}
	token := strings.TrimSpace(string(contents))
	if token == "" {
		return "", fmt.Errorf("natscred: the service token file %s, which %s names, is empty", f.path, f.setting)
	}
	return token, nil
}

const googleReadTimeout = 10 * time.Second

func ServiceGoogle(audience, setting string) TokenReader {
	return serviceGoogle{audience: audience, setting: setting}
}

type serviceGoogle struct {
	audience, setting string
}

func (g serviceGoogle) Read() (string, error) {
	return ReadServiceGoogle(context.Background(), g.audience, g.setting)
}

// ReadServiceGoogle reads this machine's Google service identity token within ctx.
func ReadServiceGoogle(ctx context.Context, audience, setting string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, googleReadTimeout)
	defer cancel()
	token, err := googleidentity.Token(ctx, audience)
	if err != nil {
		g := serviceGoogle{audience: audience, setting: setting}
		return "", fmt.Errorf("natscred: read %s: %w", g.describe(), err)
	}
	return token, nil
}

func (g serviceGoogle) describe() string {
	audience := "the audience " + g.setting + " names"
	if redact.Clean(g.audience) {
		audience = g.audience + " (" + g.setting + ")"
	}
	return "this machine's Google identity token for " + audience + " (" + googleidentity.MetadataHostVar + " names the metadata server)"
}
