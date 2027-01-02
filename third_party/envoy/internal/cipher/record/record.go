package record

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sjawhar/envoy/internal/cipher/githubname"
	"github.com/sjawhar/envoy/internal/cipher/jws"
	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/cipher/proof"
	"github.com/sjawhar/envoy/internal/contracts"
	"github.com/sjawhar/envoy/internal/fold"
)

const RequestTyp = "agent-secrets-request+jwt"

const canonicalHeader = "agent-secrets-record/v1"

const maxRequestLifetime = 600 * time.Second

var ErrRequestInvalid = errors.New("request object invalid")

var ErrAudienceMismatch = errors.New("aud does not match")

var (
	hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?)*$`)
	servicePattern  = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	slotPattern     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	idPattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func ValidSlot(slot string) bool {
	return slotPattern.MatchString(slot)
}

func ValidService(service string) bool {
	return servicePattern.MatchString(service)
}

func ValidID(id string) bool {
	return idPattern.MatchString(id)
}

func CanonicalLogin(login string) string {
	return fold.Login(login)
}

func HumanActor(login string) string {
	return "human:" + CanonicalLogin(login)
}

func OperatorActor(account string) string {
	return "operator:" + account
}

func LauncherActor(credentialID string) string {
	return "launcher:" + credentialID
}

const judgePrefix = "judge:"

func JudgeActor(modelID string) string {
	return judgePrefix + modelID
}

func JudgeLogin(actor string) (modelID string, ok bool) {
	modelID, ok = strings.CutPrefix(actor, judgePrefix)
	return modelID, ok && modelID != ""
}

const AnyoneApprover = "anyone"

const (
	KindAgentSecret        = "agent_secret"
	KindLauncherCredential = "launcher_credential"
)

// AuthorizationDetail is one entry of a request object's RFC 9396 authorization_details.
// Locations is RFC 9396's field of the resources the request is for: on an agent_secret detail
// naming a GitHub profile, the target that narrows it (validateLocations, Target), and nil for
// every other request.
type AuthorizationDetail struct {
	Type       string   `json:"type"` // "agent_secret" | "launcher_credential"
	Identifier string   `json:"identifier"`
	Actions    []string `json:"actions,omitempty"` // ["inject"] for agent_secret
	Service    string   `json:"service,omitempty"`
	Locations  []string `json:"locations,omitempty"`
}

type Target struct {
	Account      string
	Repositories []string
}

func (d AuthorizationDetail) Target() Target {
	var target Target
	for _, location := range d.Locations {
		owner, repository, _ := parseLocation(location)
		target.Account = owner
		if repository != "" {
			target.Repositories = append(target.Repositories, repository)
		}
	}
	slices.Sort(target.Repositories)
	target.Repositories = slices.Compact(target.Repositories)
	return target
}

func (t Target) Locations() []string {
	if t.Account == "" {
		return nil
	}
	if len(t.Repositories) == 0 {
		return []string{gitHubLocationPrefix + t.Account}
	}
	sorted := slices.Sorted(slices.Values(t.Repositories))
	locations := make([]string, 0, len(sorted))
	for _, repository := range slices.Compact(sorted) {
		locations = append(locations, gitHubLocationPrefix+githubname.Entry(t.Account, repository))
	}
	return locations
}

func (t Target) Entries() []string {
	if len(t.Repositories) == 0 {
		return nil
	}
	entries := make([]string, len(t.Repositories))
	for i, repository := range t.Repositories {
		entries[i] = githubname.Entry(t.Account, repository)
	}
	return entries
}

func (t Target) String() string {
	if len(t.Repositories) == 0 {
		return t.Account
	}
	return strings.Join(t.Entries(), ", ")
}

func (t Target) Equal(other Target) bool {
	return t.Account == other.Account && slices.Equal(t.Repositories, other.Repositories)
}

const MaxTargetLocations = githubname.MaxNarrowedRepositories

const gitHubLocationPrefix = "https://github.com/"

func parseLocation(location string) (account, repository string, ok bool) {
	rest, found := strings.CutPrefix(location, gitHubLocationPrefix)
	if !found {
		return "", "", false
	}
	account, repository, named := githubname.SplitEntry(rest)
	switch {
	case !githubname.ValidLogin(account) || strings.ToLower(account) != account:
		return "", "", false
	case !named:
		return account, "", true
	case !githubname.ValidRepositoryName(repository):
		return "", "", false
	}
	return account, repository, true
}

func validateLocations(locations []string) error {
	if len(locations) > MaxTargetLocations {
		return fmt.Errorf("locations hold %d entries, more than %d", len(locations), MaxTargetLocations)
	}
	var account string
	accountForm := false
	for i, location := range locations {
		owner, repository, ok := parseLocation(location)
		if !ok {
			return fmt.Errorf("location %q is no GitHub target: a target is %s<account> or %s<account>/<repository>, the account in lowercase", location, gitHubLocationPrefix, gitHubLocationPrefix)
		}
		if i > 0 && owner != account {
			return fmt.Errorf("locations name two accounts, %s and %s; a target is one account's", account, owner)
		}
		account = owner
		accountForm = accountForm || repository == ""
	}
	if accountForm && len(locations) > 1 {
		return fmt.Errorf("locations mix the account form %s<account> with other entries", gitHubLocationPrefix)
	}
	return nil
}

func TargetLocations(names, targets []string) ([]string, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	if len(names) != 1 {
		return nil, fmt.Errorf("--target narrows a run of one secret name, and this run names %d: %s", len(names), strings.Join(names, ", "))
	}
	var account string
	accountForm := false
	locations := make([]string, 0, len(targets))
	for i, target := range targets {
		owner, repository, named := githubname.SplitEntry(target)
		owner = fold.ASCII(owner)
		location := gitHubLocationPrefix + owner
		if named {
			location = gitHubLocationPrefix + githubname.Entry(owner, repository)
		}
		_, _, ok := parseLocation(location)
		switch {
		case !ok && !githubname.ValidLogin(owner):
			return nil, errors.New("--target names no GitHub login as its account: 1 to 39 letters, digits, '-' and '_', the first a letter or a digit (the value is not printed)")
		case !ok:
			return nil, errors.New("--target names no repository name GitHub can hold: 1 to 100 letters, digits, '.', '-' and '_', neither . nor .. (the value is not printed)")
		case i > 0 && owner != account:
			return nil, fmt.Errorf("--target names two accounts, %s and %s: all targets of one run name one account", account, owner)
		}
		account = owner
		accountForm = accountForm || !named
		locations = append(locations, location)
	}
	slices.Sort(locations)
	locations = slices.Compact(locations)
	if accountForm && len(locations) > 1 {
		return nil, fmt.Errorf("--target mixes the account form %s with repository forms of it: give ACCOUNT alone, or ACCOUNT/REPOSITORY for each repository", account)
	}
	if len(locations) > MaxTargetLocations {
		return nil, fmt.Errorf("--target names %d targets, more than %d", len(locations), MaxTargetLocations)
	}
	return locations, nil
}

func SecretDetails(names, locations []string) []AuthorizationDetail {
	details := make([]AuthorizationDetail, len(names))
	for i, name := range names {
		details[i] = AuthorizationDetail{Type: KindAgentSecret, Identifier: name, Actions: []string{"inject"}}
	}
	if len(details) > 0 {
		details[0].Locations = locations
	}
	return details
}

func SignedLocations(compact string) ([]string, error) {
	c, _, err := verifiedRequest(compact)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrRequestInvalid, err)
	}
	if len(c.AuthorizationDetails) != 1 {
		return nil, nil
	}
	return c.AuthorizationDetails[0].Locations, nil
}

type RequestObject struct {
	Compact         string
	Thumbprint      string
	Audience        string
	JTI             string
	IssuedAt        time.Time
	Expires         time.Time
	Details         []AuthorizationDetail
	Reason          string
	LoginHint       string
	LifetimeSeconds *int
	SessionLabel    *SessionLabel
}

// SessionLabel is a title the requester reported, not a registry lookup or proof it owns the ID.
type SessionLabel struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

const MaxSessionTitleBytes = 200

// TitleFor returns a printable title only for the session the broker actually matched.
func (label *SessionLabel) TitleFor(sessionID string) string {
	if label == nil || sessionID == "" || label.ID != sessionID {
		return ""
	}
	title := strings.TrimSpace(label.Title)
	if len(title) > MaxSessionTitleBytes || strings.IndexFunc(title, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return ""
	}
	return title
}

func (o RequestObject) Service() string {
	if len(o.Details) == 1 && o.Details[0].Type == KindLauncherCredential {
		return o.Details[0].Service
	}
	return ""
}

// verifiedRequest is a request object's claims and the public key that signed it, once its
// compact JWS, every unicode space stripped (jws.StripSpaces), verifies in full (jws.Verify): one
// ES256 signature, which verifies under the embedded key, the protected typ RequestTyp, an
// embedded public P-256 key and a string jti. SignedLocations and verifyRequestObject read the
// object here. ClaimedLoginHint reads it with the same grammar and the same requestClaims
// decoder through the compact parse alone (jws.Parse), so the three decode its claims alike.
func verifiedRequest(compact string) (requestClaims, *ecdsa.PublicKey, error) {
	var c requestClaims
	key, err := jws.Verify(jws.StripSpaces(compact), RequestTyp, &c, &c.JTI)
	if err != nil {
		return requestClaims{}, nil, err
	}
	return c, key.Key.(*ecdsa.PublicKey), nil
}

// requestClaims is the JSON payload of a credential-request object (RFC 9101 §4 shape, RAR
// authorization_details per RFC 9396 §2). lifetime_seconds is this broker's own claim: absent, the
// broker gives the grant 15 minutes when any name is human tier, else 12 hours, or until its
// session ends under default-grant=session. A broker from before it decodes the payload without
// refusing unknown claims, so it ignores the claim and grants for its own fixed lifetime; a client
// that asked for one reads the lifetime the answer echoes to tell.
type requestClaims struct {
	Issuer               string                `json:"iss"`
	Audience             string                `json:"aud"`
	JTI                  string                `json:"jti"`
	IssuedAt             int64                 `json:"iat"`
	Expires              int64                 `json:"exp"`
	AuthorizationDetails []AuthorizationDetail `json:"authorization_details"`
	Reason               string                `json:"reason,omitempty"`
	LoginHint            string                `json:"login_hint,omitempty"`
	LifetimeSeconds      *int                  `json:"lifetime_seconds,omitempty"`
	SessionLabel         *SessionLabel         `json:"session_label,omitempty"`
}

func ValidLifetime(seconds int) bool {
	return seconds >= 1 && seconds <= math.MaxInt32
}

func VerifyRequestObject(compact, audience string, skew time.Duration, now time.Time) (RequestObject, error) {
	obj, err := verifyRequestObject(compact, func(aud string, _ []AuthorizationDetail) bool { return aud == audience }, skew, now)
	if err != nil {
		return RequestObject{}, err
	}
	if err := validateStoredText(obj.LoginHint, obj.JTI, obj.Details); err != nil {
		return RequestObject{}, fmt.Errorf("%w: %s", ErrRequestInvalid, err)
	}
	return obj, nil
}

func ClaimedLoginHint(compact string) string {
	var c requestClaims
	if err := jws.Parse(jws.StripSpaces(compact), RequestTyp, &c, &c.JTI); err != nil {
		return ""
	}
	return c.LoginHint
}

func verifyRequestObject(compact string, ours func(aud string, details []AuthorizationDetail) bool, skew time.Duration, now time.Time) (RequestObject, error) {
	c, key, err := verifiedRequest(compact)
	if err != nil {
		return RequestObject{}, fmt.Errorf("%w: %s", ErrRequestInvalid, err)
	}
	thumbprint, err := proof.Thumbprint(key)
	if err != nil || c.Issuer == "" || c.Issuer != thumbprint {
		return RequestObject{}, fmt.Errorf("%w: iss is not the embedded key's thumbprint", ErrRequestInvalid)
	}
	if c.Audience == "" || !ours(c.Audience, c.AuthorizationDetails) {
		return RequestObject{}, fmt.Errorf("%w: %w", ErrRequestInvalid, ErrAudienceMismatch)
	}
	issued := time.Unix(c.IssuedAt, 0)
	if issued.After(now.Add(skew)) || issued.Before(now.Add(-skew)) {
		return RequestObject{}, fmt.Errorf("%w: iat outside %s", ErrRequestInvalid, skew)
	}
	expires := time.Unix(c.Expires, 0)
	if !expires.After(now) || expires.After(issued.Add(maxRequestLifetime)) {
		return RequestObject{}, fmt.Errorf("%w: exp outside (now, iat+%s]", ErrRequestInvalid, maxRequestLifetime)
	}
	if err := validateDetails(c.AuthorizationDetails); err != nil {
		return RequestObject{}, fmt.Errorf("%w: %s", ErrRequestInvalid, err)
	}
	if err := validateReason(c.Reason); err != nil {
		return RequestObject{}, fmt.Errorf("%w: %s", ErrRequestInvalid, err)
	}
	if c.LifetimeSeconds != nil {
		switch {
		case c.AuthorizationDetails[0].Type != KindAgentSecret:
			return RequestObject{}, fmt.Errorf("%w: lifetime_seconds is only for a request for agent secrets", ErrRequestInvalid)
		case !ValidLifetime(*c.LifetimeSeconds):
			return RequestObject{}, fmt.Errorf("%w: lifetime_seconds is not between 1 and %d", ErrRequestInvalid, math.MaxInt32)
		}
	}
	return RequestObject{
		Compact:         compact,
		Thumbprint:      c.Issuer,
		Audience:        c.Audience,
		JTI:             c.JTI,
		IssuedAt:        issued,
		Expires:         expires,
		Details:         c.AuthorizationDetails,
		Reason:          c.Reason,
		LoginHint:       c.LoginHint,
		LifetimeSeconds: c.LifetimeSeconds,
		SessionLabel:    c.SessionLabel,
	}, nil
}

func validateDetails(details []AuthorizationDetail) error {
	if len(details) == 0 {
		return errors.New("authorization_details is empty")
	}
	allSecret := true
	for _, d := range details {
		if d.Type != KindAgentSecret {
			allSecret = false
			break
		}
	}
	if allSecret {
		for _, d := range details {
			if d.Identifier == "" {
				return errors.New("agent_secret detail has no identifier")
			}
			if len(d.Locations) == 0 {
				continue
			}
			if len(details) > 1 {
				return errors.New("locations narrow a request for one agent secret, and this one names more than one")
			}
			if err := validateLocations(d.Locations); err != nil {
				return err
			}
		}
		return nil
	}
	if len(details) != 1 || details[0].Type != KindLauncherCredential {
		return errors.New("authorization_details mixes types")
	}
	d := details[0]
	if len(d.Identifier) > 253 || !hostnamePattern.MatchString(d.Identifier) {
		return errors.New("launcher_credential identifier is not a valid hostname")
	}
	if d.Service != "" && !ValidService(d.Service) {
		return errors.New("launcher_credential service does not match [a-z0-9-]{1,64}")
	}
	if len(d.Locations) > 0 {
		return errors.New("a launcher_credential detail carries no locations")
	}
	for i, action := range d.Actions {
		if action == "" || i > 0 && action <= d.Actions[i-1] {
			return errors.New("launcher_credential actions are sorted, unique, non-empty words")
		}
	}
	return nil
}

const MaxReasonRunes = contracts.BrokerRequestReasonMax

func ReasonRefuses(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Co, unicode.Zl, unicode.Zp)
}

func Sanitize(s string, limit int) string {
	return ClampRunes(strings.Map(func(r rune) rune {
		if ReasonRefuses(r) {
			return -1
		}
		return r
	}, s), limit)
}

func ClampRunes(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

const (
	MaxCommandArguments     = 32
	MaxCommandArgumentBytes = 256
)

const MaxRequestWaitSeconds = 20

func ClipArgument(arg string) string {
	if len(arg) <= MaxCommandArgumentBytes {
		return arg
	}
	cut := MaxCommandArgumentBytes
	for back := 0; back < utf8.UTFMax-1 && !utf8.RuneStart(arg[cut]); back++ {
		cut--
	}
	return arg[:cut]
}

func ReachesTheCut(arg string) bool {
	return len(arg) > MaxCommandArgumentBytes-utf8.UTFMax
}

func ClipCommand(command []string) []string {
	if len(command) == 0 {
		return nil
	}
	clipped := make([]string, min(len(command), MaxCommandArguments))
	for i := range clipped {
		clipped[i] = ClipArgument(command[i])
	}
	return clipped
}

func validateReason(reason string) error {
	if utf8.RuneCountInString(reason) > MaxReasonRunes {
		return fmt.Errorf("reason is over %d runes", MaxReasonRunes)
	}
	for _, r := range reason {
		if ReasonRefuses(r) {
			return errors.New("reason contains a refused rune category")
		}
	}
	return nil
}

func validateStoredText(loginHint, jti string, details []AuthorizationDetail) error {
	type field struct{ name, value string }
	fields := []field{{"login_hint", loginHint}, {"jti", jti}}
	for _, d := range details {
		fields = append(fields, field{"an authorization detail's type", d.Type}, field{"an authorization detail's identifier", d.Identifier},
			field{"an authorization detail's service", d.Service})
		for _, action := range d.Actions {
			fields = append(fields, field{"an authorization detail's action", action})
		}
	}
	for _, f := range fields {
		if strings.IndexFunc(f.value, ReasonRefuses) >= 0 {
			return fmt.Errorf("%s contains a refused rune category", f.name)
		}
	}
	return nil
}

type Enrollment struct{ Kind, RuntimeID, Operator, Slot string }

type Body struct {
	Request         string
	Approver        string
	Enrollment      Enrollment
	LifetimeSeconds *int
	RulesVersion    string
	ExpiresAt       time.Time
	Code            string
}

func (b Body) Canonical() string {
	operator := b.Enrollment.Operator
	if operator == "" {
		operator = "-"
	}
	code := b.Code
	if code == "" {
		code = "-"
	}
	var sb strings.Builder
	sb.WriteString(canonicalHeader)
	sb.WriteByte('\n')
	sb.WriteString("request: ")
	sb.WriteString(b.Request)
	sb.WriteByte('\n')
	sb.WriteString("approver: ")
	sb.WriteString(b.Approver)
	sb.WriteByte('\n')
	sb.WriteString("enrollment: ")
	sb.WriteString(b.Enrollment.Kind)
	sb.WriteByte('\t')
	sb.WriteString(b.Enrollment.RuntimeID)
	sb.WriteByte('\t')
	sb.WriteString(operator)
	if b.Enrollment.Slot != "" {
		sb.WriteByte('\t')
		sb.WriteString(b.Enrollment.Slot)
	}
	sb.WriteByte('\n')
	sb.WriteString("lifetime_seconds: ")
	if b.LifetimeSeconds == nil {
		sb.WriteByte('-')
	} else {
		sb.WriteString(strconv.Itoa(*b.LifetimeSeconds))
	}
	sb.WriteByte('\n')
	sb.WriteString("rules_version: ")
	sb.WriteString(b.RulesVersion)
	sb.WriteByte('\n')
	sb.WriteString("expires_at: ")
	sb.WriteString(b.ExpiresAt.UTC().Format(time.RFC3339))
	sb.WriteByte('\n')
	sb.WriteString("code: ")
	sb.WriteString(code)
	sb.WriteByte('\n')
	return sb.String()
}

func (b Body) ID() string {
	sum := sha256.Sum256([]byte(b.Canonical()))
	return hex.EncodeToString(sum[:])
}

const canonicalLines = 9

func ParseBody(canonical string) (Body, error) {
	lines := strings.Split(canonical, "\n")
	if len(lines) != canonicalLines || lines[canonicalLines-1] != "" {
		return Body{}, fmt.Errorf("canonical body: wrong line count")
	}
	if lines[0] != canonicalHeader {
		return Body{}, fmt.Errorf("canonical body: bad header line")
	}
	request, ok := strings.CutPrefix(lines[1], "request: ")
	if !ok {
		return Body{}, fmt.Errorf("canonical body: bad request line")
	}
	approver, ok := strings.CutPrefix(lines[2], "approver: ")
	if !ok {
		return Body{}, fmt.Errorf("canonical body: bad approver line")
	}
	enrollmentLine, ok := strings.CutPrefix(lines[3], "enrollment: ")
	if !ok {
		return Body{}, fmt.Errorf("canonical body: bad enrollment line")
	}
	fields := strings.Split(enrollmentLine, "\t")
	if len(fields) != 3 && len(fields) != 4 {
		return Body{}, fmt.Errorf("canonical body: enrollment is not three or four tab-separated fields")
	}
	slot := ""
	if len(fields) == 4 {
		slot = fields[3]
		if fields[0] != "pod" || !ValidSlot(slot) {
			return Body{}, fmt.Errorf("canonical body: an enrollment's fourth field must be a pod's slot")
		}
	}
	operator := fields[2]
	if operator == "-" {
		operator = ""
	}
	lifetimeStr, ok := strings.CutPrefix(lines[4], "lifetime_seconds: ")
	if !ok {
		return Body{}, fmt.Errorf("canonical body: bad lifetime_seconds line")
	}
	var lifetime *int
	if lifetimeStr != "-" {
		n, err := strconv.Atoi(lifetimeStr)
		if err != nil || !ValidLifetime(n) {
			return Body{}, fmt.Errorf("canonical body: lifetime_seconds is neither - nor a positive integer")
		}
		lifetime = &n
	}
	rulesVersion, ok := strings.CutPrefix(lines[5], "rules_version: ")
	if !ok {
		return Body{}, fmt.Errorf("canonical body: bad rules_version line")
	}
	expiresStr, ok := strings.CutPrefix(lines[6], "expires_at: ")
	if !ok {
		return Body{}, fmt.Errorf("canonical body: bad expires_at line")
	}
	expiresAt, err := time.Parse(time.RFC3339, expiresStr)
	if err != nil {
		return Body{}, fmt.Errorf("canonical body: expires_at is not RFC3339")
	}
	codeStr, ok := strings.CutPrefix(lines[7], "code: ")
	if !ok {
		return Body{}, fmt.Errorf("canonical body: bad code line")
	}
	code := codeStr
	if code == "-" {
		code = ""
	}
	b := Body{
		Request:         request,
		Approver:        approver,
		Enrollment:      Enrollment{Kind: fields[0], RuntimeID: fields[1], Operator: operator, Slot: slot},
		LifetimeSeconds: lifetime,
		RulesVersion:    rulesVersion,
		ExpiresAt:       expiresAt.UTC(),
		Code:            code,
	}
	if b.Canonical() != canonical {
		return Body{}, fmt.Errorf("canonical body: does not round-trip")
	}
	return b, nil
}

func (b Body) ApproverLogin(kind, service, login string, groups Groups) (string, error) {
	login = CanonicalLogin(login)
	if !MayDecide(kind, b.Approver, service, login, groups) {
		return "", ErrNotApprover
	}
	return login, nil
}

func MayDecide(kind, approver, service, login string, groups Groups) bool {
	return CheckDecider(kind, approver, service, login, groups) == nil
}

var ErrNotJudgeable = errors.New("not a request the model judge may decide")

type JudgeTagRefusal struct {
	Name     string
	Tagged   bool
	Bound    uint32
	Lifetime int
}

func (e JudgeTagRefusal) Error() string {
	if !e.Tagged {
		return fmt.Sprintf("%s: %q carries no judge tag, so the judge decides nothing of it", ErrNotJudgeable, e.Name)
	}
	return fmt.Sprintf("%s: the record asks for %d seconds of %q, past the %d its judge tag lets the judge decide", ErrNotJudgeable, e.Lifetime, e.Name, e.Bound)
}

func (e JudgeTagRefusal) Unwrap() error { return ErrNotJudgeable }

func JudgeAllowsLifetime(bound uint32, lifetimeSeconds int) bool {
	return int64(lifetimeSeconds) <= int64(bound)
}

func MayJudge(body Body, obj RequestObject, judgeSeconds func(secret string) (uint32, bool), decided func(secret string) bool) error {
	if len(obj.Details) == 0 {
		return fmt.Errorf("%w: the request names no authorization detail", ErrNotJudgeable)
	}
	for _, d := range obj.Details {
		if d.Type != KindAgentSecret {
			return fmt.Errorf("%w: the request is for a %s, not an agent secret", ErrNotJudgeable, d.Type)
		}
	}
	if judgeSeconds == nil {
		return fmt.Errorf("%w: no judge bound is available for %q", ErrNotJudgeable, obj.Details[0].Identifier)
	}
	if body.LifetimeSeconds == nil {
		return fmt.Errorf("%w: the record names no lifetime, so no judge bound holds it", ErrNotJudgeable)
	}
	judged := 0
	for _, d := range obj.Details {
		if decided != nil && !decided(d.Identifier) {
			continue
		}
		judged++
		bound, ok := judgeSeconds(d.Identifier)
		if !ok {
			return JudgeTagRefusal{Name: d.Identifier}
		}
		if !JudgeAllowsLifetime(bound, *body.LifetimeSeconds) {
			return JudgeTagRefusal{Name: d.Identifier, Tagged: true, Bound: bound, Lifetime: *body.LifetimeSeconds}
		}
	}
	if judged == 0 {
		return fmt.Errorf("%w: the request names no key that needed a decision", ErrNotJudgeable)
	}
	return nil
}

var issueKeyPattern = regexp.MustCompile(`\b[A-Z][A-Z0-9]+-[0-9]+\b`)

func IssueKeyInReason(reason string) string {
	return issueKeyPattern.FindString(reason)
}

func IssueKeysInReason(reason string) []string {
	return issueKeyPattern.FindAllString(reason, -1)
}

const MaxReasonProjects = oauthwire.MaxProjects

func ReasonProjects(reason string) []string {
	var projects []string
	for _, key := range IssueKeysInReason(reason) {
		project, _, _ := strings.Cut(key, "-")
		if !slices.Contains(projects, project) {
			projects = append(projects, project)
		}
	}
	return projects
}

func CheckReasonProjects(reason string) error {
	if n := len(ReasonProjects(reason)); n > MaxReasonProjects {
		return fmt.Errorf("%w: the reason names issue keys of %d projects; a request may name at most %d", ErrRequestInvalid, n, MaxReasonProjects)
	}
	return nil
}

var askRefPattern = regexp.MustCompile(`dispatch://([A-Z][A-Z0-9]+-[0-9]+)/ask/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)

func AskRefInReason(reason string) (issueKey, askID string) {
	match := askRefPattern.FindStringSubmatch(reason)
	if match == nil {
		return "", ""
	}
	return match[1], match[2]
}
