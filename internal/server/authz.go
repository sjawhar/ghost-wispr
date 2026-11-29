package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/idtoken"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/logging"
)

// Principal is who a request comes from, as the authorizer resolved it
// before any route ran. Kind is config.PrincipalPi, config.PrincipalMember
// or config.PrincipalAccount, or principalNobody, or principalInvalid for a
// request whose bearer token failed a test. Name is "pi" for the Pi, the
// login for a member, the token's email for an account, and "-" for nobody
// and invalid.
type Principal struct{ Kind, Name string }

const (
	principalNobody  = "nobody"
	principalInvalid = "invalid"
)

var (
	piPrincipal      = Principal{Kind: config.PrincipalPi, Name: "pi"}
	nobodyPrincipal  = Principal{Kind: principalNobody, Name: "-"}
	invalidPrincipal = Principal{Kind: principalInvalid, Name: "-"}
)

// principalKinds are the kinds, in the order AUTH-COUNT writes them.
var principalKinds = [...]string{config.PrincipalPi, config.PrincipalMember, config.PrincipalAccount, principalNobody, principalInvalid}

type principalKey struct{}

// PrincipalFrom is the principal the authorizer resolved for the request
// whose context ctx is, and false outside the authorizer.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// TokenValidator checks a Google ID token's signature, audience and expiry,
// as idtoken.Validator does, and returns its payload.
type TokenValidator interface {
	Validate(ctx context.Context, token, audience string) (*idtoken.Payload, error)
}

// GoogleTokenValidator checks tokens with Google's published keys: one
// idtoken.Validator, which fetches them when a token first needs them and
// keeps them for the max-age of their answer. It makes the validator at the
// first token, with opts (the release passes none), so a handler that never
// sees a token makes no HTTP client. While the validator cannot be made, it
// refuses the token with a validatorStartError, and tries again at the next
// token: making it reads the process's settings and the client certificate
// files they name, and fetches no key, so a try costs little, and a failure
// that passes, such as a file not yet readable, then needs no restart.
func GoogleTokenValidator(opts ...idtoken.ClientOption) TokenValidator {
	return &googleKeys{opts: opts, start: idtoken.NewValidator}
}

type googleKeys struct {
	opts  []idtoken.ClientOption
	start func(context.Context, ...idtoken.ClientOption) (*idtoken.Validator, error) // idtoken.NewValidator

	mu        sync.Mutex
	validator *idtoken.Validator // nil until one is made
}

func (g *googleKeys) Validate(ctx context.Context, token, audience string) (*idtoken.Payload, error) {
	g.mu.Lock()
	if g.validator == nil {
		v, err := g.start(context.Background(), g.opts...)
		if err != nil {
			g.mu.Unlock()
			return nil, &validatorStartError{err: err}
		}
		g.validator = v
	}
	v := g.validator
	g.mu.Unlock()
	return v.Validate(ctx, token, audience)
}

// validatorStartError is a token's refusal because the token validator
// could not be made: err says why, and names no token.
type validatorStartError struct{ err error }

func (e *validatorStartError) Error() string { return "make the token validator: " + e.err.Error() }

func (e *validatorStartError) Unwrap() error { return e.err }

// Google's two spellings of its ID tokens' issuer. idtoken checks no issuer.
const (
	googleIssuer     = "https://accounts.google.com"
	googleIssuerBare = "accounts.google.com"
)

// keyFetchTimeout bounds a token's check, which may fetch Google's keys, so
// a key list that does not answer refuses the token instead of holding its
// request.
const keyFetchTimeout = 10 * time.Second

// The address ranges a request's source is counted in, in the order
// AUTH-COUNT writes them.
const (
	rangeTailnet = iota
	rangeLoopback
	rangeCall
	rangePods
	rangeOther
	rangeCount
)

var rangeNames = [rangeCount]string{"tailnet", "loopback", "10.126.0.64/26", "pods", "other"}

var (
	// tailnetPrefixes are the tailnet's addresses, which Serve names in
	// X-Forwarded-For for a tailnet device.
	tailnetPrefixes = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}
	// callSubnet is the call pools' subnet. Its one caller, the call
	// bridge, presents its token from the start, so the table always holds
	// for it.
	callSubnet = netip.MustParsePrefix("10.126.0.64/26")
	// podPrefixes are the Pod ranges the subnet routers route to the
	// tailnet.
	podPrefixes = []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("10.116.0.0/14")}
)

func inPrefixes(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// requestSource is where a request came from. Serve passes each request on
// the loopback, with the client's one address in X-Forwarded-For, which its
// proxy sets in place of any the client sent; a process on the Pi connects
// on the loopback with no such header. A connection from any other address
// came through no proxy the unit knows, so its own address is its source,
// and the headers Serve would set are the client's own.
type requestSource struct {
	addr     netip.Addr // invalid when X-Forwarded-For is a list or not an address
	viaServe bool       // on the loopback, with X-Forwarded-For
	pi       bool       // on the loopback, with no X-Forwarded-For
}

func sourceOf(r *http.Request) requestSource {
	var conn netip.Addr
	if addrPort, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		conn = addrPort.Addr().Unmap()
	}
	if !conn.IsLoopback() {
		return requestSource{addr: conn}
	}
	forwarded, ok := r.Header["X-Forwarded-For"]
	if !ok {
		return requestSource{addr: conn, pi: true}
	}
	source := requestSource{viaServe: true}
	if len(forwarded) == 1 {
		if addr, err := netip.ParseAddr(strings.TrimSpace(forwarded[0])); err == nil {
			source.addr = addr.Unmap()
		}
	}
	return source
}

func (s requestSource) inTailnet() bool { return inPrefixes(tailnetPrefixes, s.addr) }

func (s requestSource) rangeOf() int {
	switch {
	case !s.addr.IsValid():
		return rangeOther
	case s.addr.IsLoopback():
		return rangeLoopback
	case s.inTailnet():
		return rangeTailnet
	case callSubnet.Contains(s.addr):
		return rangeCall
	case inPrefixes(podPrefixes, s.addr):
		return rangePods
	default:
		return rangeOther
	}
}

// String is the source as the auth log writes it: the address, or "invalid"
// for an X-Forwarded-For that is a list or not an address.
func (s requestSource) String() string {
	if !s.addr.IsValid() {
		return "invalid"
	}
	return s.addr.String()
}

// routeSet is the routes a row admits its principal to.
type routeSet uint8

const (
	routesAPI routeSet = 1 << iota
	routesCall
)

func routeSetOf(routes string) routeSet {
	switch routes {
	case config.RoutesAPI:
		return routesAPI
	case config.RoutesCall:
		return routesCall
	default:
		return 0
	}
}

// Authorizer is the API's one authorization (README "API"). For each
// request it resolves the principal, the first of: the Pi itself, the
// Google account of a bearer token, a member by Serve's login, nobody; and
// checks it against the table before any route runs. While the table is
// only observed (auth.enforce false), a request it would refuse is served
// and logged as AUTH-WOULD-REFUSE, except on /call, from the call pools'
// subnet, and for an account whose rows open /call alone (a call pool's),
// where it always holds. With no table, or no public_url, it refuses /call
// and every caller outside the tailnet but the Pi itself, and serves the
// rest as before the table.
type Authorizer struct {
	enforce   bool
	table     bool
	audience  string
	pi        routeSet
	member    routeSet
	accounts  map[string]routeSet
	barred    map[string]bool // refused on every route from the start (config.Auth.Barred)
	preferred map[string]bool // the accounts with the call preference (config.Auth.CallPreferred)
	domains   map[string]bool
	validator TokenValidator
	log       *slog.Logger
	// audit writes the AUTH- lines whatever log_level says (unleveled): the
	// observe report (deploy/pi/auth-report.sh) counts a day whose
	// AUTH-COUNT lines cover it, so a level that dropped the would-refuse
	// lines between two counts, or the counts, would read as a caller the
	// table admits, or a day unobserved.
	audit *slog.Logger
	now   func() time.Time
	// startFailed logs, once for the unit's run, that the validator could
	// not be made: it is tried again at each token, which a line each time
	// would flood the journal with, as the bridge dials every second.
	startFailed sync.Once

	mu    sync.Mutex
	count authCount
}

// authCount is what AUTH-COUNT counts: requests served and refused by
// principal kind (principalKinds), and requests by source range.
type authCount struct {
	served, refused [len(principalKinds)]int
	sources         [rangeCount]int
}

// NewAuthorizer is the authorization of cfg's table, for tokens whose
// audience is audience (public_url), checked by v. It logs to log, its
// AUTH- lines whatever log's level, and takes the time from now.
func NewAuthorizer(cfg config.Auth, audience string, v TokenValidator, log *slog.Logger, now func() time.Time) *Authorizer {
	log = logging.WithModule(log, "server")
	a := &Authorizer{
		enforce:   cfg.Enforce,
		table:     len(cfg.Rows) > 0,
		audience:  audience,
		accounts:  map[string]routeSet{},
		barred:    map[string]bool{},
		preferred: cfg.CallPreferred(),
		domains:   map[string]bool{},
		validator: v,
		log:       log,
		audit:     slog.New(unleveled{log.Handler()}),
		now:       now,
	}
	for _, row := range cfg.Rows {
		routes := routeSetOf(row.Routes)
		switch row.Kind {
		case config.PrincipalPi:
			a.pi |= routes
		case config.PrincipalMember:
			a.member |= routes
		case config.PrincipalAccount:
			if row.Email != "" {
				a.accounts[row.Email] |= routes
			}
		}
	}
	for _, account := range cfg.Barred {
		a.barred[account] = true
	}
	for _, domain := range cfg.MemberDomains {
		a.domains[domain] = true
	}
	return a
}

// callPreferred reports whether the table gives account the call
// preference: its bridge takes /call from a holder without it.
func (a *Authorizer) callPreferred(account string) bool { return a.preferred[account] }

// Wrap serves each request next serves once the table admits it, with its
// principal on its context (PrincipalFrom), and answers 401 or 403 to one it
// refuses. mux names each request's route pattern for the log.
func (a *Authorizer) Wrap(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		source := sourceOf(r)
		p := a.principal(r, source)
		status, holds := a.judge(p, source, r.URL.Path == callRoute)
		a.tally(p, source, status != 0 && holds)
		if status != 0 {
			_, pattern := mux.Handler(r)
			fields := fmt.Sprintf("kind=%s principal=%s route=%s source=%s", p.Kind, LogName(p.Name), strconv.Quote(pattern), source)
			if holds {
				a.audit.Warn(fmt.Sprintf("AUTH-REFUSED %s status=%d", fields, status))
				refuse(w, status)
				return
			}
			a.audit.Info("AUTH-WOULD-REFUSE " + fields)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	})
}

// principal resolves who r comes from. A request whose X-Forwarded-For is
// not one address is nobody, and so is one whose bearer token fails a test:
// it never falls back to another identity. A login counts only from a
// tailnet address through Serve, which sets it only for a member's own
// device and removes any a client sends.
func (a *Authorizer) principal(r *http.Request, source requestSource) Principal {
	if source.pi {
		return piPrincipal
	}
	if source.viaServe && !source.addr.IsValid() {
		return nobodyPrincipal
	}
	if token, named := bearerToken(r); named {
		return a.account(r.Context(), token)
	}
	if source.viaServe && source.inTailnet() {
		login := r.Header.Get("Tailscale-User-Login")
		if at := strings.LastIndexByte(login, '@'); at >= 0 && a.domains[login[at+1:]] {
			return Principal{Kind: config.PrincipalMember, Name: login}
		}
	}
	return nobodyPrincipal
}

// bearerToken is the token of r's Authorization: Bearer header, and whether
// r names one. A request with a second Authorization header beside a bearer
// one names a token it cannot read.
func bearerToken(r *http.Request) (token string, named bool) {
	values := r.Header.Values("Authorization")
	for _, value := range values {
		scheme, rest, _ := strings.Cut(value, " ")
		if strings.EqualFold(scheme, "Bearer") {
			if len(values) != 1 {
				return "", true
			}
			return strings.TrimSpace(rest), true
		}
	}
	return "", false
}

// account is the principal of a bearer token: the Google account it names,
// or invalid. The token must be RS256: idtoken also takes ES256 tokens
// signed with Identity-Aware Proxy's keys, and its ES256 path slices the
// signature with no length test. The validator checks Google's signature,
// the audience and the expiry, and skips the audience test for an empty
// audience, so with no public_url every token is refused. idtoken checks no
// issuer and no email, so the token must name Google's issuer and a verified
// email. The expiry is checked again against the authorizer's own clock, so
// it holds whichever validator checks the token. A validator that cannot be
// made refuses every token; the first such refusal is logged, with why and
// no token.
func (a *Authorizer) account(ctx context.Context, token string) Principal {
	if a.audience == "" || tokenAlgorithm(token) != "RS256" {
		return invalidPrincipal
	}
	ctx, cancel := context.WithTimeout(ctx, keyFetchTimeout)
	defer cancel()
	payload, err := a.validator.Validate(ctx, token, a.audience)
	var start *validatorStartError
	if errors.As(err, &start) {
		a.startFailed.Do(func() {
			a.log.Warn("the token validator could not be made: every bearer token is refused until it is, and it is tried again at each token", "error", start.err)
		})
	}
	if err != nil || !a.now().Before(time.Unix(payload.Expires, 0)) ||
		(payload.Issuer != googleIssuer && payload.Issuer != googleIssuerBare) {
		return invalidPrincipal
	}
	email, _ := payload.Claims["email"].(string)
	verified, _ := payload.Claims["email_verified"].(bool)
	if email == "" || !verified {
		return invalidPrincipal
	}
	return Principal{Kind: config.PrincipalAccount, Name: email}
}

// tokenAlgorithm is the alg of a JWT's header, or "" when it has none.
func tokenAlgorithm(token string) string {
	header, _, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		return ""
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(raw, &h) != nil {
		return ""
	}
	return h.Alg
}

// judge is the table's answer for principal p from source on a route: 0 to
// serve it, or the status of the refusal, 401 when p is no principal the
// table names and 403 when its row does not hold the route; and whether the
// refusal holds or is only logged. A refusal holds whatever auth.enforce
// says on /call and from the call pools' subnet, which no caller of the API
// used before the table, and for an account whose rows open /call alone: a
// call pool's account reaches no other route (R17), and no caller of the
// API before the table presents one. A barred account is one the table
// names nowhere (401), whatever its rows, and its refusal holds too: the
// callfault build bars the call pool's account, whose call rows it drops.
func (a *Authorizer) judge(p Principal, source requestSource, call bool) (status int, holds bool) {
	if !a.table || a.audience == "" {
		if call || (!source.pi && !source.inTailnet()) {
			return http.StatusUnauthorized, true
		}
		if !a.table {
			return 0, false
		}
	}
	var routes routeSet
	barred := false
	switch p.Kind {
	case config.PrincipalPi:
		routes = a.pi
	case config.PrincipalMember:
		routes = a.member
	case config.PrincipalAccount:
		var listed bool
		routes, listed = a.accounts[p.Name]
		if barred = a.barred[p.Name]; barred || !listed {
			status = http.StatusUnauthorized
		}
	default:
		status = http.StatusUnauthorized
	}
	want := routesAPI
	if call {
		want = routesCall
	}
	if status == 0 && routes&want == 0 {
		status = http.StatusForbidden
	}
	if status == 0 {
		return 0, false
	}
	pool := p.Kind == config.PrincipalAccount && routes == routesCall
	return status, call || a.enforce || pool || barred || callSubnet.Contains(source.addr)
}

func refuse(w http.ResponseWriter, status int) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="ghost-wispr"`)
		writeJSONError(w, status, "no identity this unit admits")
		return
	}
	writeJSONError(w, status, "this caller may not use this route")
}

// LogName is a principal's name, an account's email, as the log writes it:
// quoted when it holds anything but letters, digits and @._+-, so a name
// cannot pass for another field. The call link's lines write a bridge's
// account with it too.
func LogName(name string) string {
	if name != "" && !strings.ContainsFunc(name, quotedInLog) {
		return name
	}
	return strconv.Quote(name)
}

// quotedInLog reports whether a name holding r is quoted in the auth log.
func quotedInLog(r rune) bool {
	return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("@._+-", r)
}

func (a *Authorizer) tally(p Principal, source requestSource, refused bool) {
	kind := slices.Index(principalKinds[:], p.Kind)
	a.mu.Lock()
	defer a.mu.Unlock()
	if refused {
		a.count.refused[kind]++
	} else {
		a.count.served[kind]++
	}
	a.count.sources[source.rangeOf()]++
}

// LogCount writes one AUTH-COUNT line, of the requests since the last one,
// served and refused by principal kind and by source range, every key
// always present; and starts the next count.
func (a *Authorizer) LogCount() {
	a.mu.Lock()
	count := a.count
	a.count = authCount{}
	a.mu.Unlock()
	a.audit.Info("AUTH-COUNT served=" + countList(principalKinds[:], count.served[:]) +
		" refused=" + countList(principalKinds[:], count.refused[:]) +
		" sources=" + countList(rangeNames[:], count.sources[:]))
}

// unleveled is a handler that writes each record whatever its level: the
// level of the handler it wraps, which the settings' log_level sets, decides
// nothing. Its records still reach that handler's writer, so GET /api/logs
// and the journal see them as any other line.
type unleveled struct{ slog.Handler }

func (unleveled) Enabled(context.Context, slog.Level) bool { return true }

func (h unleveled) WithAttrs(attrs []slog.Attr) slog.Handler {
	return unleveled{h.Handler.WithAttrs(attrs)}
}

func (h unleveled) WithGroup(name string) slog.Handler { return unleveled{h.Handler.WithGroup(name)} }

// countList is "name:count" for each name, joined by commas.
func countList(names []string, counts []int) string {
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = name + ":" + strconv.Itoa(counts[i])
	}
	return strings.Join(parts, ",")
}

// RunCounts writes an AUTH-COUNT line each period until ctx ends, also for a
// period with no request, so a day with no line is a day the unit did not
// run or did not log; and one last line when ctx ends, of the requests since
// the period's line, so a stop, as the nightly update's restart, loses no
// count. The observe report (deploy/pi/auth-report.sh) reads a gap between
// two lines longer than a period and its slack as time unobserved.
func (a *Authorizer) RunCounts(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			a.LogCount()
			return
		case <-ticker.C:
			a.LogCount()
		}
	}
}
