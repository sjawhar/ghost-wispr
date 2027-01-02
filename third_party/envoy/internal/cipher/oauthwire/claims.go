package oauthwire

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// The keys of a token session's claims in the OAuth library's Extra map (oauth2.DefaultSession),
// which the broker's rows store as the JSON object request #> '{session,extra}' and a minted
// grant's extra column hold. Only Claims.WriteExtra writes them and only ReadClaims reads them.
// The SQL that reads a stored claim by its path (oauthstore.KeyHoldsReadToken, the store's
// endSignInTokensSQL, the triggers of migration 0048 that keep a token's account and
// creation time unchanged, and keep_oauth_token_facts of migration 0075) spells the same keys, so
// none of them changes. keep_oauth_token_facts keeps what a deleted token was issued for, so a new
// claim that says who used a token, or for which person, service or projects, needs a new version of it.
const (
	// ClaimSession is the session the token's writes are recorded as.
	ClaimSession = "session"
	// ClaimPerson is the person the session acts for.
	ClaimPerson = "person"
	// ClaimPersonPod marks a token exchanged from a person's pod.
	ClaimPersonPod = "person_pod"
	// ClaimSandboxUID is the controller Sandbox the broker attested a person's pod token to.
	ClaimSandboxUID = "sandbox_uid"
	// ClaimInstance is the instance an OIDC issuer's token named, whose registration admitted the
	// trade (BROKER_OIDC_ISSUERS).
	ClaimInstance = "instance"
	// ClaimPriorRegistration is the stopped Envoy registration an attested pod token may replace.
	ClaimPriorRegistration = "prior_registration"
	// ClaimService is the service a token that names no person is.
	ClaimService = "service"
	// ClaimMachine is the machine account a person signed in on acted through.
	ClaimMachine = "machine"
	// ClaimProjectScope is what ClaimProjects means: one of the ProjectScope words.
	ClaimProjectScope = "project_scope"
	// ClaimProjects is the token's list of projects in its stored spelling (JoinProjects).
	ClaimProjects = "projects"
	// ClaimLegacyProject is the claim a broker before the list stored a named token's one project
	// under, and read to answer introspection's `project`.
	ClaimLegacyProject = "project"
	// ClaimAccountIssuer is the issuer of the Google account the credential behind a token naming
	// a person records.
	ClaimAccountIssuer = "account_issuer"
	// ClaimAccountSubject is that account's subject.
	ClaimAccountSubject = "account_subject"
	// ClaimCredentialCreatedAt is when the credential behind a token naming a person was made, in
	// Unix seconds.
	ClaimCredentialCreatedAt = "credential_created_at"
	// ClaimAsOf is a narrowed token's cut.
	ClaimAsOf = "as_of"
	// ClaimHeldFor is the person who held the session name, or whom the machine that held it acted
	// for, when a machine's trade under it was offered the enrolled-key rule.
	ClaimHeldFor = "held_for"
	// ClaimCI is the run a result entry's token, and the result grant its trade wrote, carry: the
	// JSON object CIRun declares.
	ClaimCI = "ci"
	// ClaimCredentialID is the launcher credential a login's session names: the key the token
	// answer's ExtraCredentialID names it under too.
	ClaimCredentialID = ExtraCredentialID
	// ClaimOperator is the person who approved a machine login: the login's subject.
	ClaimOperator = "operator"
	// ClaimRecordID is the credential-request record a machine login's approval decided.
	ClaimRecordID = "record_id"
	// ClaimHost is the host a machine login's record names.
	ClaimHost = "host"
	// ClaimDispatchScopes is a Dispatch sign-in's approved scopes: the key the token answer's
	// ExtraDispatchScopes names them under too.
	ClaimDispatchScopes = ExtraDispatchScopes
	// ClaimActor is RFC 8693 Section 4.1's act claim, which names the party acting for the
	// subject of a delegation.
	ClaimActor = "act"
	// ClaimIntrospectors is the readers a token's exchange entry is bound to
	// (BROKER_EXCHANGE_INTROSPECTORS): listed callers, and the NATS auth service's reader where the
	// entry names nats, each spelled kind:address and joined by one space.
	ClaimIntrospectors = "introspectors"
	// ClaimOwner and ClaimBindingGeneration are the owner and generation the token's authority
	// names (Authority).
	ClaimOwner             = "owner"
	ClaimBindingGeneration = "binding_generation"
	// ClaimPath is the session's mail path that the token's request was told: the key the token
	// answer's ExtraPath names it under too.
	ClaimPath = ExtraPath
	// ClaimPathProblem is the problem that the token's request was told beside ClaimPath.
	ClaimPathProblem = ExtraPathProblem
	// ClaimPrograms is what the session's program can run, as the token's request said it.
	ClaimPrograms = FormPaths
	// ClaimMember is the word member of the token's rights: the key a request asks for it under too.
	ClaimMember = FormMember
	// ClaimPersonSignInID is the row of the person's sign-in on a machine that minted the token.
	ClaimPersonSignInID = "person_signin_id"
	// ClaimRegistration is the registration of the pod's or the pane's session that admitted the
	// token's request.
	ClaimRegistration = "session_registration"
	// ClaimLegionOwner is the owner of a session whose name a project's Legion daemon holds. It is
	// a key of its own beside ClaimOwner, an actor's: a reader refuses ClaimOwner without a binding
	// generation as malformed, and a broker of an earlier release, which ignores a key that it does
	// not know, would answer 500 for every token that held this owner under that key.
	ClaimLegionOwner = "legion_owner"
)

// Claims are a token session's claims: every claim the broker writes into the OAuth library's
// Extra map, typed. Each field's tag is the key it is stored under. The stored form is the form
// each claim has always had, so a broker already deployed reads every session a new one stores,
// and a new one reads every session an earlier one stored:
//
//   - Projects is a []string here and the keys joined by one space when stored (JoinProjects). A
//     nil Projects is a session that holds no projects claim; a non-nil empty one holds "".
//   - CredentialCreatedAt is int64 Unix seconds, a JSON number when stored; zero is none.
//   - Session, Person and Service are stored, empty or not, whenever ProjectScope is set, since
//     the exchange's decision writes all four. A session with no project scope, a machine login's,
//     stores each of them only when it is set.
//   - Operator and Host are stored, empty or not, whenever RecordID is set, since a machine
//     login's approval writes all three. A session with no record stores each of them only when
//     it is set.
//   - DispatchScopes is nil for a session that holds none, a machine login's, and for a Dispatch
//     sign-in the scopes its person approved, non-nil and empty for one approved with none.
//   - Introspectors is a []string here and its names joined by one space when stored, in the order
//     the setting names them. A nil Introspectors is a token bound to no account, which holds no
//     claim.
//   - Programs is a []string here and its paths joined by one space when stored. A nil Programs is a
//     token whose request did not say, which holds no claim.
//   - PersonPod is stored only when true; every other string only when set, CI, Act and
//     PriorRegistration only when non-nil.
//
// WriteExtra is the one writer and ReadClaims the one reader. No code reads a claim by its key or
// by a type assertion past them. MarshalJSON and UnmarshalJSON write and read the same stored form,
// so a minted grant's extra column holds it too. The token answer's extras (ExtraCredentialID,
// ExtraCredentialExpiresAt, ExtraDispatchScopes, ExtraApproveRequest) are another contract: the
// fields of an OAuth token response, which the helper reads (helper.machineFileFrom).
type Claims struct {
	// Session is the session name the token's writes are recorded as.
	Session string `json:"session"`
	// Person is the person the token acts for, "" for one that names none.
	Person string `json:"person"`
	// PersonPod marks a token exchanged from a person's pod, not the person's own decision.
	PersonPod bool `json:"person_pod,omitempty"`
	// SandboxUID is the controller Sandbox the broker attested a person's pod token to, "" for every
	// other token.
	SandboxUID string `json:"sandbox_uid,omitempty"`
	// Instance is the instance a token of an issuer of BROKER_OIDC_ISSUERS named, for the session
	// registered for that instance: the workload Dispatch holds the session's current assignment to.
	// "" for every other token, a Kubernetes pod's among them, whose pod is SandboxUID's.
	Instance string `json:"instance,omitempty"`
	// PriorRegistration is the legacy Envoy registration the attested Sandbox may replace, set only
	// on a write token for the session that Sandbox records; nil for every other token.
	PriorRegistration *PriorRegistration `json:"prior_registration,omitempty"`
	// Service is the service a token naming no person is, "" for one that names a person.
	Service string `json:"service"`
	// Machine is the machine account a person's sign-in acted through, "" for every other token.
	Machine string `json:"machine,omitempty"`
	// ProjectScope is one of the ProjectScope words, "" for a session no exchange decided.
	ProjectScope string `json:"project_scope,omitempty"`
	// Projects are the token's projects, sorted, each once (ParseProjects): nil for a session
	// that holds no projects claim.
	Projects []string `json:"projects"`
	// LegacyProject is a named token's one project, stored where a broker before the list read
	// it, "" for every other token.
	LegacyProject string `json:"project,omitempty"`
	// AccountIssuer and AccountSubject are the Google account the credential behind a token
	// naming a person records, "" for none.
	AccountIssuer string `json:"account_issuer,omitempty"`
	// AccountSubject is that account's subject.
	AccountSubject string `json:"account_subject,omitempty"`
	// CredentialCreatedAt is when that credential was made, in Unix seconds: 0 for none.
	CredentialCreatedAt int64 `json:"credential_created_at,omitempty"`
	// AsOf is a narrowed token's cut, "" for a token that names none.
	AsOf string `json:"as_of,omitempty"`
	// HeldFor is the person who held the session name when a machine's trade under it was offered
	// the enrolled-key rule (oauth's enrolledKeyHolder, oauthstore.ExchangeClaim.Key), or, where a
	// machine held it, the person that machine acted for: the one its exchange entry named, or the
	// one of the pane registration under which it took the name. The token names no person, and
	// introspection holds every use of it to this person's Dispatch hold, as it holds that person's
	// own tokens, so a token minted before a hold is refused from the hold on. A loss that limits the
	// person ends the token, and the word with it (oauthstore.Store.EndLost). The word Member of a
	// token that has it is this person's. Nothing else reads it: it gives the token none of the
	// person's authority.
	// "" for every other token, one under the name of a machine that acts for nobody among them.
	HeldFor string `json:"held_for,omitempty"`
	// CI is a result entry's run, nil for every other token.
	CI *CIRun `json:"ci,omitempty"`
	// CredentialID is the launcher credential the token's login holds, "" for none.
	CredentialID string `json:"credential_id,omitempty"`
	// Operator is the person who approved a machine login.
	Operator string `json:"operator"`
	// RecordID is the credential-request record that login's approval decided, "" for none.
	RecordID string `json:"record_id,omitempty"`
	// Host is the host that record names.
	Host string `json:"host"`
	// DispatchScopes are a Dispatch sign-in's approved scopes: nil for a session that names none.
	DispatchScopes *[]string `json:"dispatch_scopes,omitempty"`
	// Act is the RFC 8693 act claim of a delegation, nil for a token no actor acted for.
	Act *Actor `json:"act,omitempty"`
	// Introspectors are the readers the token's exchange entry is bound to: listed callers
	// (BROKER_API_ACCOUNTS), and the NATS auth service's reader where the entry names nats, each
	// spelled kind:address. The introspection route and the NATS auth service answer the token live
	// to them alone (oauth.Provider.IntrospectAs), and answer this claim to nobody. Nil for a token
	// whose entry no account is bound to.
	Introspectors []string `json:"introspectors,omitempty"`
	// Owner and BindingGeneration are the owner and generation the token's authority names
	// (Authority), "" and 0 for a token that names none.
	Owner             string `json:"owner,omitempty"`
	BindingGeneration int64  `json:"binding_generation,omitempty"`
	// Path and PathProblem are what the token's request was told of its session's mail path
	// (sessionpath.Told), both "" where it was told nothing. A word of a later broker is kept as it
	// is, so whoever judges the token refuses it.
	Path string `json:"envoy_path,omitempty"`
	// PathProblem is the problem told beside Path.
	PathProblem string `json:"envoy_path_problem,omitempty"`
	// Programs are the paths that the session's program can run, nil where the request did not say.
	Programs []string `json:"envoy_paths,omitempty"`
	// Member is the word member of the token's rights (native.TokenAnswer), "" where the token's
	// request did not ask for it or nobody can tell.
	//
	// The word stands until the token ends, and a loss that limits the person ends it
	// (oauthstore.Store.EndLost). A machine that writes with the key that a person, or a person's machine,
	// enrolled for the session has the word of that person (HeldFor), though its token names no person.
	// Such a machine has no word where the name of its session belongs to a machine that no entry lists,
	// and no pane registration names the person, since nobody can tell then whom that one acts for. An
	// actor has none either, because its renewal has no form to ask in, and its context id would change
	// there.
	//
	// A person about whom Dispatch gives no answer gets a refusal in place of a token without the word:
	// such a token counts as a limited person's, so each outage of Dispatch would take the public
	// projects from colleagues.
	Member string `json:"envoy_member,omitempty"`
	// PersonSignInID is the id of the person's sign-in on a machine that minted the token, ""
	// for every other token.
	PersonSignInID string `json:"person_signin_id,omitempty"`
	// Registration is the registration that admitted the token's request, as the JSON list of its
	// kind, what holds it and the session, or "" for a token that rests on none.
	Registration string `json:"session_registration,omitempty"`
	// LegionOwner is legion-<project token> for a session whose name a project's Legion daemon
	// holds, as the token's trade read it from that daemon's exchange entry, and "" for every other
	// (Authority). The broker writes it when it mints the token, from the exchange entry of whoever
	// holds the name, which must fix the session legion-daemon:<its own project>: the account that
	// registered the pod's session, the machine that registered the pane's, or the daemon that asks
	// for a registered session's token. The project comes from that entry and never from the
	// request, so a session that any other account or machine registered carries none.
	// Introspection answers it inside authority alone.
	LegionOwner string `json:"legion_owner,omitempty"`
}

// Actor is RFC 8693 Section 4.1's act claim: the party acting for the subject of a delegation, as
// the actor token's own sub and client_id name it, and the actor before it, nested, when the
// subject token already carried one. The OAuth library writes it (rfc8693's buildActClaim). The
// introspection answer of a registered-session delegation carries it too, and keeps the nested
// actor so a verifier refuses a chain rather than reading it as a single actor.
type Actor struct {
	// Subject is the actor token's sub, "" for none.
	Subject string `json:"sub,omitempty"`
	// ClientID is the actor token's client_id, "" for none.
	ClientID string `json:"client_id,omitempty"`
	// Act is the actor before this one, nil for none.
	Act *Actor `json:"act,omitempty"`
}

// ActorFrom reads the act claim the OAuth library builds as a map (rfc8693.Session's
// SetClaimActor) into an Actor, nil for none.
func ActorFrom(act map[string]any) (*Actor, error) {
	if act == nil {
		return nil, nil
	}
	return readActor(act)
}

// claim is a written as the claim map the library writes and reads: sub, client_id and the nested
// act, each only when set.
func (a *Actor) claim() map[string]any {
	out := map[string]any{}
	if a.Subject != "" {
		out["sub"] = a.Subject
	}
	if a.ClientID != "" {
		out["client_id"] = a.ClientID
	}
	if a.Act != nil {
		out[ClaimActor] = a.Act.claim()
	}
	return out
}

// Extra is c written into a new map, as the library's Extra map holds it.
func (c Claims) Extra() map[string]any {
	extra := make(map[string]any)
	c.WriteExtra(extra)
	return extra
}

// WriteExtra writes c into extra in each claim's stored form: every claim c holds is set, and
// every claim it does not hold is deleted. A key that is none of Claims' is left as it is.
func (c Claims) WriteExtra(extra map[string]any) {
	decided := c.ProjectScope != ""
	putString(extra, ClaimSession, c.Session, decided)
	putString(extra, ClaimPerson, c.Person, decided)
	if c.PersonPod {
		extra[ClaimPersonPod] = true
	} else {
		delete(extra, ClaimPersonPod)
	}
	putString(extra, ClaimSandboxUID, c.SandboxUID, false)
	putString(extra, ClaimInstance, c.Instance, false)
	if c.PriorRegistration == nil {
		delete(extra, ClaimPriorRegistration)
	} else {
		extra[ClaimPriorRegistration] = map[string]any{
			"principal": c.PriorRegistration.Principal, "key_thumbprint": c.PriorRegistration.KeyThumbprint,
		}
	}
	putString(extra, ClaimService, c.Service, decided)
	putString(extra, ClaimMachine, c.Machine, false)
	putString(extra, ClaimProjectScope, c.ProjectScope, false)
	if c.Projects == nil {
		delete(extra, ClaimProjects)
	} else {
		extra[ClaimProjects] = JoinProjects(c.Projects)
	}
	putString(extra, ClaimLegacyProject, c.LegacyProject, false)
	putString(extra, ClaimAccountIssuer, c.AccountIssuer, false)
	putString(extra, ClaimAccountSubject, c.AccountSubject, false)
	if c.CredentialCreatedAt == 0 {
		delete(extra, ClaimCredentialCreatedAt)
	} else {
		extra[ClaimCredentialCreatedAt] = c.CredentialCreatedAt
	}
	putString(extra, ClaimAsOf, c.AsOf, false)
	putString(extra, ClaimHeldFor, c.HeldFor, false)
	if c.CI == nil {
		delete(extra, ClaimCI)
	} else {
		extra[ClaimCI] = *c.CI
	}
	putString(extra, ClaimCredentialID, c.CredentialID, false)
	approved := c.RecordID != ""
	putString(extra, ClaimOperator, c.Operator, approved)
	putString(extra, ClaimRecordID, c.RecordID, false)
	putString(extra, ClaimHost, c.Host, approved)
	if c.DispatchScopes == nil {
		delete(extra, ClaimDispatchScopes)
	} else {
		extra[ClaimDispatchScopes] = slices.Clone(*c.DispatchScopes)
	}
	if c.Act == nil {
		delete(extra, ClaimActor)
	} else {
		extra[ClaimActor] = c.Act.claim()
	}
	if c.Introspectors == nil {
		delete(extra, ClaimIntrospectors)
	} else {
		extra[ClaimIntrospectors] = strings.Join(c.Introspectors, " ")
	}
	putString(extra, ClaimOwner, c.Owner, false)
	if c.BindingGeneration != 0 {
		extra[ClaimBindingGeneration] = c.BindingGeneration
	} else {
		delete(extra, ClaimBindingGeneration)
	}
	putString(extra, ClaimPath, c.Path, false)
	putString(extra, ClaimPathProblem, c.PathProblem, false)
	if c.Programs == nil {
		delete(extra, ClaimPrograms)
	} else {
		extra[ClaimPrograms] = strings.Join(c.Programs, " ")
	}
	putString(extra, ClaimMember, c.Member, false)
	putString(extra, ClaimPersonSignInID, c.PersonSignInID, false)
	putString(extra, ClaimRegistration, c.Registration, false)
	putString(extra, ClaimLegionOwner, c.LegionOwner, false)
}

// putString sets key to value when value is set or always holds, and deletes it otherwise.
func putString(extra map[string]any, key, value string, always bool) {
	if value == "" && !always {
		delete(extra, key)
		return
	}
	extra[key] = value
}

// ReadClaims reads the claims extra holds: the library's Extra map as the exchange wrote it, as
// it reads back out of a stored row's JSON, or a subject token's claims, whose sub, username,
// client_id, scope, aud and every other key that is none of Claims' it leaves alone. A JSON null
// is a claim not held, except introspectors: no writer stores it null (WriteExtra deletes it), and
// a null read as not held would make a bound row live to every listed caller, so it is malformed.
// Each claim that is not in the form the broker writes it in is named in a *ClaimsError, and the
// Claims answered beside it hold every claim that is.
func ReadClaims(extra map[string]any) (Claims, error) {
	var c Claims
	var bad ClaimsError
	readString(extra, ClaimSession, &c.Session, &bad)
	readString(extra, ClaimPerson, &c.Person, &bad)
	if value, held := extra[ClaimPersonPod]; held && value != nil {
		marked, ok := value.(bool)
		if !ok {
			bad.add(ClaimPersonPod, fmt.Errorf("is a %T, not a bool", value))
		} else {
			c.PersonPod = marked
		}
	}
	readString(extra, ClaimSandboxUID, &c.SandboxUID, &bad)
	readString(extra, ClaimInstance, &c.Instance, &bad)
	if value, held := extra[ClaimPriorRegistration]; held && value != nil {
		prior, err := readPriorRegistration(value)
		if err != nil {
			bad.add(ClaimPriorRegistration, err)
		}
		c.PriorRegistration = prior
	}
	readString(extra, ClaimService, &c.Service, &bad)
	readString(extra, ClaimMachine, &c.Machine, &bad)
	readString(extra, ClaimProjectScope, &c.ProjectScope, &bad)
	if value, held := extra[ClaimProjects]; held && value != nil {
		c.Projects = readProjects(value, &bad)
	}
	readString(extra, ClaimLegacyProject, &c.LegacyProject, &bad)
	readString(extra, ClaimAccountIssuer, &c.AccountIssuer, &bad)
	readString(extra, ClaimAccountSubject, &c.AccountSubject, &bad)
	if value, held := extra[ClaimCredentialCreatedAt]; held && value != nil {
		seconds, err := unixSeconds(value)
		if err != nil {
			bad.add(ClaimCredentialCreatedAt, err)
		}
		c.CredentialCreatedAt = seconds
	}
	readString(extra, ClaimAsOf, &c.AsOf, &bad)
	readString(extra, ClaimHeldFor, &c.HeldFor, &bad)
	if value, held := extra[ClaimCI]; held && value != nil {
		run, err := readRun(value)
		if err != nil {
			bad.add(ClaimCI, err)
		}
		c.CI = run
	}
	readString(extra, ClaimCredentialID, &c.CredentialID, &bad)
	readString(extra, ClaimOperator, &c.Operator, &bad)
	readString(extra, ClaimRecordID, &c.RecordID, &bad)
	readString(extra, ClaimHost, &c.Host, &bad)
	if value, held := extra[ClaimDispatchScopes]; held && value != nil {
		scopes, err := readScopes(value)
		if err != nil {
			bad.add(ClaimDispatchScopes, err)
		} else {
			c.DispatchScopes = &scopes
		}
	}
	if value, held := extra[ClaimActor]; held && value != nil {
		act, ok := value.(map[string]any)
		if !ok {
			bad.add(ClaimActor, fmt.Errorf("is a %T, not an object", value))
		} else if actor, err := readActor(act); err != nil {
			bad.add(ClaimActor, err)
		} else {
			c.Act = actor
		}
	}
	if value, held := extra[ClaimIntrospectors]; held {
		names, ok := value.(string)
		if !ok {
			bad.add(ClaimIntrospectors, fmt.Errorf("is a %T, not a string", value))
		} else {
			c.Introspectors = append([]string{}, strings.Fields(names)...)
		}
	}
	readString(extra, ClaimOwner, &c.Owner, &bad)
	if v, ok := extra[ClaimBindingGeneration]; ok {
		generation, err := unixSeconds(v)
		if err != nil || generation <= 0 || generation > 1<<53-1 || c.Owner == "" {
			bad.add(ClaimBindingGeneration, fmt.Errorf("requires a positive generation and owner"))
		}
		c.BindingGeneration = generation
	} else if c.Owner != "" {
		bad.add(ClaimBindingGeneration, fmt.Errorf("is missing beside an owner"))
	}
	readString(extra, ClaimPath, &c.Path, &bad)
	readString(extra, ClaimPathProblem, &c.PathProblem, &bad)
	if value, held := extra[ClaimPrograms]; held && value != nil {
		words, ok := value.(string)
		if !ok {
			bad.add(ClaimPrograms, fmt.Errorf("is a %T, not a string", value))
		} else {
			c.Programs = append([]string{}, strings.Fields(words)...)
		}
	}
	readString(extra, ClaimMember, &c.Member, &bad)
	readString(extra, ClaimPersonSignInID, &c.PersonSignInID, &bad)
	readString(extra, ClaimRegistration, &c.Registration, &bad)
	readString(extra, ClaimLegionOwner, &c.LegionOwner, &bad)
	if len(bad.Claims) > 0 {
		return c, &bad
	}
	return c, nil
}

// MarshalJSON writes c as its stored JSON object (WriteExtra).
func (c Claims) MarshalJSON() ([]byte, error) {
	return json.Marshal(c.Extra())
}

// UnmarshalJSON reads a stored JSON object of claims (ReadClaims), its numbers decoded as JSON
// numbers are by default.
func (c *Claims) UnmarshalJSON(raw []byte) error {
	var extra map[string]any
	if err := json.Unmarshal(raw, &extra); err != nil {
		return err
	}
	read, err := ReadClaims(extra)
	*c = read
	return err
}

// ClaimsError names each stored claim that is not in the form the broker writes it in, in the
// order Claims declares them.
type ClaimsError struct {
	Claims []ClaimError
}

// ClaimError is one claim that did not read: its key and why.
type ClaimError struct {
	Claim string
	Err   error
}

func (e *ClaimsError) add(claim string, err error) {
	e.Claims = append(e.Claims, ClaimError{Claim: claim, Err: err})
}

func (e *ClaimsError) Error() string {
	parts := make([]string, len(e.Claims))
	for i, bad := range e.Claims {
		parts[i] = fmt.Sprintf("the %s claim %v", bad.Claim, bad.Err)
	}
	return strings.Join(parts, "; ")
}

// Names reports whether claim is one of the claims e names.
func (e *ClaimsError) Names(claim string) bool {
	return slices.ContainsFunc(e.Claims, func(bad ClaimError) bool { return bad.Claim == claim })
}

// readString reads key as a string into into, naming it in bad when it is held as anything else.
func readString(extra map[string]any, key string, into *string, bad *ClaimsError) {
	value, held := extra[key]
	if !held || value == nil {
		return
	}
	text, ok := value.(string)
	if !ok {
		bad.add(key, fmt.Errorf("is a %T, not a string", value))
		return
	}
	*into = text
}

// readProjects reads the stored projects claim: its joined string, parsed (ParseProjects), and an
// empty list, never nil, for "".
func readProjects(value any, bad *ClaimsError) []string {
	text, ok := value.(string)
	if !ok {
		bad.add(ClaimProjects, fmt.Errorf("is a %T, not its string", value))
		return nil
	}
	projects, err := ParseProjects(text)
	if err != nil {
		bad.add(ClaimProjects, fmt.Errorf("does not parse: %w", err))
		return nil
	}
	if projects == nil {
		projects = []string{}
	}
	return projects
}

// unixSeconds reads a Unix time as the exchange writes it (an int64), as it reads back out of a
// stored row's JSON (a float64 holding a whole number) or as a decoder that keeps numbers reads
// it (json.Number).
func unixSeconds(value any) (int64, error) {
	switch v := value.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case float64:
		if v != math.Trunc(v) || v < math.MinInt64 || v >= math.MaxInt64 {
			return 0, fmt.Errorf("is %v, not a whole number of seconds", v)
		}
		return int64(v), nil
	case json.Number:
		seconds, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("is %s, not a whole number of seconds", v)
		}
		return seconds, nil
	}
	return 0, fmt.Errorf("is a %T, not a number", value)
}

// readRun reads the run a row carries through the one declaration it was written with (CIRun):
// as the exchange wrote it, or as the store hands it back, the JSON object it wrote.
func readRun(value any) (*CIRun, error) {
	switch run := value.(type) {
	case CIRun:
		return &run, nil
	case *CIRun:
		copied := *run
		return &copied, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("does not encode: %w", err)
	}
	var run CIRun
	if err := json.Unmarshal(raw, &run); err != nil {
		return nil, fmt.Errorf("is not a run: %w", err)
	}
	return &run, nil
}

func readPriorRegistration(value any) (*PriorRegistration, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("is a %T, not an object", value)
	}
	principal, principalOK := object["principal"].(string)
	key, keyOK := object["key_thumbprint"].(string)
	if len(object) != 2 || !principalOK || !keyOK || principal == "" || key == "" {
		return nil, errors.New("is not exactly a principal and a key thumbprint")
	}
	return &PriorRegistration{Principal: principal, KeyThumbprint: key}, nil
}

// readScopes reads a Dispatch sign-in's scopes: a list of strings, as the approval wrote it or as
// it reads back out of a stored row's JSON. An empty list is a sign-in approved with none.
func readScopes(value any) ([]string, error) {
	switch words := value.(type) {
	case []string:
		return slices.Clone(words), nil
	case []any:
		scopes := make([]string, 0, len(words))
		for _, word := range words {
			text, ok := word.(string)
			if !ok {
				return nil, fmt.Errorf("holds a %T, not a scope", word)
			}
			scopes = append(scopes, text)
		}
		return scopes, nil
	}
	return nil, fmt.Errorf("is a %T, not a list of scopes", value)
}

// readActor reads an act claim's object: sub and client_id strings, and a nested act object.
func readActor(act map[string]any) (*Actor, error) {
	var actor Actor
	for key, value := range act {
		switch key {
		case "sub", "client_id":
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("names its %s as a %T, not a string", key, value)
			}
			if key == "sub" {
				actor.Subject = text
			} else {
				actor.ClientID = text
			}
		case ClaimActor:
			nested, ok := value.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("nests a %T, not an object", value)
			}
			prior, err := readActor(nested)
			if err != nil {
				return nil, err
			}
			actor.Act = prior
		default:
			return nil, fmt.Errorf("names %q, which no act claim the broker stores holds", key)
		}
	}
	return &actor, nil
}
