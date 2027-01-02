package oauthwire

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sjawhar/envoy/commitid"
	"github.com/sjawhar/envoy/internal/contracts"
	"github.com/sjawhar/envoy/listenerwire"
)

const tokenTypeURN = "urn:ietf:params:oauth:token-type:"

// DispatchJudge names the read account's fixed service and session.
const DispatchJudge = "dispatch-judge"

const (
	ClientID                       = "agent-secrets-helper"
	Scope                          = "machine"
	ScopeDispatch                  = "dispatch"
	ScopeRead                      = "read"
	ScopeApprove                   = "approve"
	ScopePerson                    = "person"
	ScopeResults                   = "results"
	ScopeDeploys                   = "deploys"
	ScopeP0                        = "p0"
	ScopeSettings                  = "settings"
	ScopeIssueCreate               = "issue-create"
	ScopeLegionStatus              = "legion-status"
	LegionDaemonSessionPrefix      = "legion-daemon:"
	PersonPodSessionPrefix         = "pod/"
	ExtraCredentialID              = "credential_id"
	ExtraCredentialExpiresAt       = "credential_expires_at"
	ExtraApproveRequest            = "approve_request"
	ApproveRequestPending          = "pending"
	ApproveRequestApproved         = "approved"
	ApproveRequestRefused          = "refused"
	ApproveRequestExpired          = "expired"
	ExtraDispatchScopes            = "dispatch_scopes"
	ExtraAuthority                 = "authority"
	ExchangeClientID               = "dispatch-token-exchange"
	FormSession                    = "session"
	FormLauncherCredential         = "launcher_credential"
	FormLauncherCredentialDeclined = "false"
	FormProjects                   = "projects"
	FormAsOf                       = "as_of"
	FormApprove                    = "approve"
	HeaderDPoPHolder               = "DPoP-Holder"
	SubjectTokenTypeKubernetes     = "urn:envoy:params:oauth:token-type:kubernetes-service-account"
	SubjectTokenTypeGitHub         = "urn:envoy:params:oauth:token-type:github-workflow-run"
	SubjectTokenTypeGoogle         = "urn:envoy:params:oauth:token-type:google-identity"
	SubjectTokenTypePerson         = "urn:envoy:params:oauth:token-type:person-google-identity"
	// SubjectTokenTypePaneSession is the subject_token_type of a tmux pane's trade: its
	// subject_token is no token but the machine identity of the box's daemon, exactly as POST
	// /v1/oauth/exchange/pane-sessions answered it ("machine"), and the trade names the pane's
	// session and carries a DPoP proof of the pane's own key. A pane never holds the box's machine
	// token; the exchange admits its trade only under a live registration the daemon wrote, with
	// that machine token, for that machine, session and key. Broker-defined for the reason
	// SubjectTokenTypeKubernetes is.
	SubjectTokenTypePaneSession = "urn:envoy:params:oauth:token-type:pane-session"
	ActorTokenTypeMachine       = "urn:envoy:params:oauth:token-type:machine-google-identity"
	SubjectTokenTypeAccessToken = tokenTypeURN + "access_token" //nolint:gosec // a token type's name, not a token
	// SubjectTokenTypeJWT is RFC 8693's type for a JWT, the subject_token_type of a token that a
	// provider of kind oidc verifies against one of its configured issuers.
	SubjectTokenTypeJWT          = tokenTypeURN + "jwt" //nolint:gosec // a token type's name, not a token
	PodSessionNotRegistered      = "pod_session_not_registered"
	SessionNameNotThisRegistrars = "session_name_not_this_registrars"
	MembershipHeld               = "membership_held"
	// ExtraProjectsRequired is true in the one answer whose token has already ended: that of a limited
	// member who signs in themselves and names no project. No other answer has it.
	ExtraProjectsRequired = "projects_required"
)

// AccountLacksPower is the code of the broker's 403 to an account whose name does not let it do what
// it asks.
const AccountLacksPower = "ACCOUNT_LACKS_POWER"

// The names of a session's mail path (internal/cipher/sessionpath) in a token request, its answer and
// an introspection.
const (
	// FormPaths is what the session's program can run, its paths joined by one space. A token request
	// without it is one of a program that can run legacy alone.
	FormPaths = "envoy_paths"
	// FormReplaces is the sessions that the request's session replaces, the newest first, joined by
	// one space.
	FormReplaces = "envoy_replaces"
	// FormMember is "true" in the request of a program that knows the word member of its rights
	// (native.TokenAnswer.Member). Without it the answer's rights have no such word.
	FormMember = "envoy_member"
	// ExtraPath is the path that the session's program is told. Only an actor's request and one with
	// FormPaths are answered it and ExtraPathProblem.
	ExtraPath = "envoy_path"
	// ExtraPathPlace is how many times the session's path was changed until the path was read, 0 for a
	// session that never moved. It is absent where that is not known: without a path, and beside
	// not_moved, whose path is not the stored one. It is no claim of the token.
	ExtraPathPlace = "envoy_path_place"
	// ExtraPathProblem is why the session's program takes no mail with the token.
	ExtraPathProblem = "envoy_path_problem"
	// ExtraListDiffers is, beside the problem another_list alone, the parts in which the token's list
	// of projects differs from the one that the session's connections hold: one or more of projects,
	// access and identity, joined by one space. It names no project.
	ExtraListDiffers = "envoy_list_differs"
	// FormPath is the introspection's question for the stored path of the token's session, asked with
	// the value FormPathStored.
	FormPath       = "envoy_path"
	FormPathStored = "stored"
	// FormServes is, beside FormPath with FormPathStored, a listener's word that it is about to serve
	// the token's session on the path that it names. FormServesLegacy is the one value: a session
	// without a path then gets legacy where the hub would store that for the token, and a stored legacy
	// does not lapse.
	FormServes       = "envoy_serves"
	FormServesLegacy = "legacy"

	// FormMailProjects opts a listener into current project access instead of the issued list.
	FormMailProjects = "envoy_projects"
	// FormMailProjectsCurrent is the current-project answer form.
	FormMailProjectsCurrent = "current"
)

const (
	TokenTypeProxyPlaceholder = "urn:envoy:params:oauth:token-type:proxy-placeholder"
	AirlockResultsName        = "DISPATCH_RESULTS_TOKEN"
	AirlockResultsWord        = "result"
	ExtraGrantID              = "grant_id"
	ExtraProxy                = "proxy"
)

// AirlockRelease is how a command reaches the values the airlock holds back: the proxy it sends
// their requests through, the roots that proxy's certificates chain to, the password every
// connection to it opens with, and one entry per name held back. A release of secrets answers it
// under "airlock" (POST /v1/grants/{id}/values), and the token exchange's placeholder answer under
// ExtraProxy.
type AirlockRelease struct {
	// The URL the command points HTTPS_PROXY at (BROKER_AIRLOCK_PROXY_URL).
	ProxyURL string `json:"proxy_url"`
	// The PEM root certificates the command must trust to reach the proxy, one or more blocks
	// one after another, all of which the trust bundle takes: the root the proxy's chain ends at,
	// and each of BROKER_PROXY_RELEASE_ROOTS_FILE. The proxy signs a certificate for each host it
	// carries a request to.
	CACertificate string `json:"ca_certificate"`
	// Use this password to authenticate to the proxy, independently of the
	// placeholders the command presents to the service.
	ProxyPassword string `json:"proxy_password"`
	// Each name the airlock holds back, by the name the command knows it as.
	Names map[string]AirlockName `json:"names"`
}

// AirlockName is one name the airlock holds back.
type AirlockName struct {
	// What the command's environment variable of that name holds: the released shape of the
	// secret with a placeholder wherever its value would be.
	Value string `json:"value"`
	// Each slot of the secret and the placeholder standing for it, so a command that takes one
	// value of the secret apart knows which placeholder is which.
	Slots map[string]string `json:"slots"`
	// The hosts the secret's airlock entry allows, which the command keeps off its NO_PROXY so
	// their requests reach the proxy.
	Hosts []string `json:"hosts"`
	// The variables the name's kind declares, in the kind's order, which the client puts the
	// name's placeholder in: [] for a kind that declares none. It is absent from a capability's
	// name, which keeps its own variable alone, and from a broker from before the field.
	Variables []string `json:"variables,omitzero"`
}

const (
	ProjectScopeNamed      = "named"
	ProjectScopePerson     = "person"
	ProjectScopeNone       = "none"
	ProjectScopeResults    = "results"
	ProjectScopePublic     = "public"
	ProjectScopeDeploys    = "deploys"
	ProjectScopeReadNamed  = "read-named"
	ProjectScopeReadPerson = "read-person"
	ProjectScopeReadNone   = "read-none"
	ProjectScopeConsented  = "consented"
)

var ConsentableScopes = contracts.DispatchSignInScopes

func Consentable(word string) bool {
	return slices.Contains(ConsentableScopes, word)
}

func DeviceScope(raw string) (string, bool) {
	words := strings.Fields(raw)
	if len(words) != 1 || (words[0] != Scope && words[0] != ScopeDispatch) {
		return "", false
	}
	return words[0], true
}

func BaseProjectScope(word string) string {
	switch word {
	case ProjectScopeReadNamed, ProjectScopeDelegated:
		return ProjectScopeNamed
	case ProjectScopeReadPerson, ProjectScopeConsented:
		return ProjectScopePerson
	case ProjectScopeReadNone:
		return ProjectScopeNone
	}
	return word
}

const AccountSubjectPrefix = "system:serviceaccount:"

var AccountSubject = regexp.MustCompile(`^` + AccountSubjectPrefix + `[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?:[a-z0-9]([-.a-z0-9]{0,251}[a-z0-9])?$`)

// CIRun is the GitHub Actions run a result entry's token was minted for, as the run's own GitHub
// token named it: the claims of that token copied onto the token the exchange mints and answered
// back by introspection (Introspection.CI), each a string as the claim spells it, WorkflowRef
// being the token's job_workflow_ref. Every reader holds it to one rule, ParseCIRun: the exchange
// mints a token only for a run that reads (the github identity provider's Decide), a resource server admits one
// only so (ciphertoken), and Dispatch stores a result from the Run it reads to. The check run is
// the job's identity: GitHub names the check run of each job, and a resource server reads its name
// and its commit from GitHub by this id.
type CIRun struct {
	// Repository is <owner>/<name>, the repository the run belongs to.
	Repository string `json:"repository"`
	// WorkflowRef is the token's job_workflow_ref, <owner>/<name>/<workflow path>@refs/heads/<branch>,
	// which JobWorkflowPath reads the path out of: the workflow file the job is written in, at the
	// branch the result entry takes it at, the repository's default branch
	// (the github provider's ResultEntry.WorkflowRef). It is not the token's workflow_ref claim, the
	// workflow the run entered through, which for a run on any other branch is a workflow of that
	// branch that calls this one. Its path is the one the run's session and principal name.
	WorkflowRef string `json:"workflow_ref"`
	// JobWorkflowSHA is the token's job_workflow_sha: the commit of WorkflowRef's file that the job
	// ran, the copy a reader reads to know the file's jobs. For a run on any other branch than
	// WorkflowRef's it is not SHA, the commit the run tested, whose copy of the file is the
	// branch's own: a push to the branch may change it, and none of its jobs ran.
	JobWorkflowSHA string `json:"job_workflow_sha"`
	// Ref is the git ref the run is on, such as refs/heads/main.
	Ref string `json:"ref"`
	// SHA is the commit the run was started for.
	SHA string `json:"sha"`
	// EventName is the event that started the run, such as push.
	EventName string `json:"event_name"`
	// RunID is the workflow run.
	RunID string `json:"run_id"`
	// RunAttempt is which attempt of that run the token was minted in, from 1.
	RunAttempt string `json:"run_attempt"`
	// RunnerEnvironment is github-hosted or self-hosted, as GitHub names the runner.
	RunnerEnvironment string `json:"runner_environment"`
	// CheckRunID is the check run of the job the token was minted in.
	CheckRunID string `json:"check_run_id"`
}

type Run struct {
	Repository, WorkflowRef, JobWorkflowSHA, Ref, SHA, EventName, RunnerEnvironment string
	Workflow                                                                        string
	ID, Attempt, CheckRun                                                           int64
}

func ParseCIRun(run CIRun) (Run, error) {
	for _, field := range []struct{ claim, value string }{
		{"repository", run.Repository}, {"ref", run.Ref}, {"event_name", run.EventName},
		{"runner_environment", run.RunnerEnvironment},
	} {
		if field.value == "" {
			return Run{}, fmt.Errorf("%s claim is not a non-empty string", field.claim)
		}
	}
	workflow, ok := JobWorkflowPath(run.WorkflowRef, run.Repository)
	if !ok {
		return Run{}, fmt.Errorf("job_workflow_ref claim %s is not %s/<path>@refs/heads/<branch>: its repository, the path of the workflow file the job is written in and the branch it is taken at", run.WorkflowRef, run.Repository)
	}
	for _, field := range []struct{ claim, value string }{{"sha", run.SHA}, {"job_workflow_sha", run.JobWorkflowSHA}} {
		if !commitid.Valid(field.value) {
			return Run{}, fmt.Errorf("%s claim is not %s", field.claim, commitid.Words)
		}
	}
	read := Run{
		Repository: run.Repository, WorkflowRef: run.WorkflowRef, JobWorkflowSHA: run.JobWorkflowSHA, Ref: run.Ref,
		SHA: run.SHA, EventName: run.EventName, RunnerEnvironment: run.RunnerEnvironment, Workflow: workflow,
	}
	for _, field := range []struct {
		claim, value string
		into         *int64
	}{
		{"run_id", run.RunID, &read.ID}, {"run_attempt", run.RunAttempt, &read.Attempt},
		{"check_run_id", run.CheckRunID, &read.CheckRun},
	} {
		number, ok := positiveDecimal(field.value)
		if !ok {
			return Run{}, fmt.Errorf("%s claim is not a positive decimal number a signed 64-bit integer holds", field.claim)
		}
		*field.into = number
	}
	return read, nil
}

func positiveDecimal(text string) (int64, bool) {
	if text == "" || text[0] < '1' || text[0] > '9' {
		return 0, false
	}
	for i := range len(text) {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
	}
	number, err := strconv.ParseInt(text, 10, 64)
	return number, err == nil
}

func WorkflowPath(workflowRef, repository, ref string) (string, bool) {
	prefix, suffix := repository+"/", "@"+ref
	if len(workflowRef) <= len(prefix)+len(suffix) ||
		workflowRef[:len(prefix)] != prefix || workflowRef[len(workflowRef)-len(suffix):] != suffix {
		return "", false
	}
	return workflowRef[len(prefix) : len(workflowRef)-len(suffix)], true
}

const JobBranchMark = "@refs/heads/"

func JobWorkflowPath(jobWorkflowRef, repository string) (string, bool) {
	rest, ok := strings.CutPrefix(jobWorkflowRef, repository+"/")
	if !ok {
		return "", false
	}
	at := strings.LastIndex(rest, JobBranchMark)
	if at <= 0 || at+len(JobBranchMark) == len(rest) {
		return "", false
	}
	return rest[:at], true
}

func ResultPrincipal(repository, workflow string) string {
	return "workflow-results:" + repository + "/" + workflow
}

const TokenNotActiveCode = listenerwire.CodeBrokerTokenNotActive

const MaxProjects = 16

var projectKey = regexp.MustCompile(contracts.ProjectKeyPattern)

func ParseProjects(raw string) ([]string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return nil, nil
	}
	if len(fields) > MaxProjects {
		return nil, fmt.Errorf("%d projects are named, and a token names at most %d", len(fields), MaxProjects)
	}
	for _, key := range fields {
		if !projectKey.MatchString(key) {
			return nil, fmt.Errorf("%q is not a project key: %s", key, contracts.ProjectKeyRule)
		}
	}
	slices.Sort(fields)
	for i := 1; i < len(fields); i++ {
		if fields[i] == fields[i-1] {
			return nil, fmt.Errorf("%s is named twice, and a list names each project once", fields[i])
		}
	}
	return fields, nil
}

func ValidProjects(projects []string) error {
	if len(projects) > MaxProjects {
		return fmt.Errorf("%d projects are named, and a token names at most %d", len(projects), MaxProjects)
	}
	for i, key := range projects {
		if !projectKey.MatchString(key) {
			return fmt.Errorf("%q is not a project key: %s", key, contracts.ProjectKeyRule)
		}
		if i > 0 && key <= projects[i-1] {
			return fmt.Errorf("the projects %q and %q are not sorted and named once each", projects[i-1], key)
		}
	}
	return nil
}

func JoinProjects(projects []string) string { return strings.Join(projects, " ") }

const NotHeldUntilPassed int64 = 1

// MaxValidFor bounds producer emission and reader reuse from the request's send.
const MaxValidFor = 6 * time.Second

// MaxAcceptedValidFor preserves the historical wire range across rollout and rollback.
const MaxAcceptedValidFor = 8 * time.Second

// ValidForSkew is how long before a token's expiry the broker stops counting an introspection
// answer's validity (Introspection.ValidFor): an answer holds no later than exp less ValidForSkew.
const ValidForSkew = time.Second

// PriorRegistration identifies the stopped Envoy registration that a reviewed Sandbox may replace.
type PriorRegistration struct {
	// Principal is the stopped registration's Envoy principal, service:<subject> of the legacy
	// account BROKER_LEGACY_SESSION_MOVE_ACCOUNT names.
	Principal string `json:"principal"`
	// KeyThumbprint is the thumbprint of the key the stopped registration holds.
	KeyThumbprint string `json:"key_thumbprint"`
}

// Introspection is what the broker knows about one of its access tokens: the RFC 7662 answer the
// broker's introspection route serialises and a resource server reads a presented token back
// through (internal/ciphertoken). The broker's tokens are opaque, so everything here comes from
// the rows the broker stores rather than from the token's own bytes — the token's, and for its
// account the row of the credential behind it — and a token the broker has revoked or let expire
// is simply not live.
//
// The JSON names are RFC 7662's where it has one and the broker's own where it does not; the
// route serialises this struct and adds no field of its own. Both ends read this one declaration,
// so a field added here reaches each of them and the compiler holds them together.
type Introspection struct {
	// Active is whether the token is live: one of the broker's access tokens, not revoked, not
	// expired. Everything else is set only when it is.
	Active bool `json:"active"`
	// Subject is RFC 7662's sub, set only for a delegated token: the registered session the token
	// writes as. An older broker's answer omits it, and a verifier then refuses the delegation.
	Subject string `json:"sub,omitempty"`
	// Act is RFC 8693's actor of a delegated token: the Legion daemon session acting for Subject.
	// It is absent from every other answer, an older broker's included.
	Act *Actor `json:"act,omitempty"`
	// Session is the session the token's writes are recorded as.
	Session string `json:"session,omitempty"`
	// Owner is the owner the token's claims name (Claims.Owner), absent for other credentials.
	Owner string `json:"owner,omitempty"`
	// BindingGeneration is the generation the token's claims name beside Owner
	// (Claims.BindingGeneration).
	BindingGeneration int64 `json:"binding_generation,omitempty"`
	// Person is the person the session acts for.
	Person string `json:"person,omitempty"`
	// PersonPod marks a token exchanged from a person's pod.
	PersonPod bool `json:"person_pod,omitempty"`
	// SessionHeldByAnother is whether the session name is held now by an identity that acts for
	// another person than Person. It is absent where the token names no person or no session, where
	// the name's holder acts for no person the broker knows, and where the holder is the token's own
	// principal or the machine its person signed in on. An older broker's answer omits it.
	SessionHeldByAnother bool `json:"session_held_by_another,omitempty"`
	// SandboxUID is the attested controller Sandbox of the reviewed pod, set only on a pod token
	// under the session the session watch recorded on that Sandbox.
	SandboxUID string `json:"sandbox_uid,omitempty"`
	// Instance is the instance a token of an issuer of BROKER_OIDC_ISSUERS named, set only on such
	// a token: the session was registered for that instance, and a reader holds the session's
	// current workload to it as it holds a person's pod to SandboxUID.
	Instance string `json:"instance,omitempty"`
	// PriorRegistration is scoped to Session and SandboxUID, not to the person or pod account.
	PriorRegistration *PriorRegistration `json:"prior_registration,omitempty"`
	// Service is the service a token that names no person was minted for: the fleet its machine
	// belongs to, as BROKER_VM_SERVICES names it, the service a read entry names
	// (BROKER_EXCHANGE_READ_ACCOUNTS), the account of a BROKER_EXCHANGE_ACCOUNTS entry naming no
	// person (system:serviceaccount:<namespace>:<name>), which that token acts as, or, for a job's
	// token, the identity its job entry lists: a pod's Kubernetes service account
	// (system:serviceaccount:<namespace>:<name>), a workflow (<repository>/<workflow path>@<ref>)
	// or a Google account's address. A token names a person or a service and never both, so a
	// reader that records who is answerable for a write reads Person, or this where Person is
	// empty, and one that decides what a machine or a job may reach reads this.
	Service string `json:"service,omitempty"`
	// Machine is the machine a person signed in on acted through: the Google account of the
	// actor token the exchange was made with, as BROKER_VM_SERVICES lists it. It is set only
	// beside Person, and only for a token a person's sign-in on a machine minted; every other
	// token names no machine. The token's own RFC 8693 'act' claim records the same delegation
	// as the actor token's issuer spells it, which is a Google subject rather than an account,
	// so this is the name a reader can act on.
	Machine string `json:"machine,omitempty"`
	// AccountIssuer is the issuer of the Google account the credential behind a token naming a
	// person records, as oidc.CanonicalIssuer spells it, which the token's trade wrote onto the
	// token when it minted it: for a token a person's sign-in on a machine minted, the issuer of
	// the person's own identity token that made the trade; for a token a machine login's own token
	// was exchanged for, the issuer of the account that approved that login. It is set with
	// AccountSubject or not at all, and is empty for a token naming no person, for one of a login
	// no person's account approved (or an older Dispatch approved), and for one minted before the
	// broker recorded the account on its token. RFC 7662's own `iss` is the token's issuer, which
	// is the broker, so this is named apart from it.
	AccountIssuer string `json:"account_issuer,omitempty"`
	// AccountSubject is that account's `sub`, beside AccountIssuer. RFC 7662's own `sub` is the
	// token's subject, the principal the exchange decided, so this is named apart from it. It is
	// what will let a resource server tell which account a token is, once one reads it: a token
	// whose account no longer holds the person's address is the replaced account's, however its
	// person reads. No reader in this tree reads it yet.
	AccountSubject string `json:"account_subject,omitempty"`
	// Held is whether Dispatch holds the person this token names until they sign in to Dispatch
	// again, or until a refresh confirms them with Google: Google refused their Dispatch sign-in,
	// or no refresh has confirmed them for 24 hours. The broker's introspection writes it, from
	// its hold gate (internal/cipher/hold), for an active token naming a person, as `person` or,
	// for a machine login's own token, as its operator, and for a machine's token traded under a
	// person's session name with the key of that person's enrollment, which names no person, for
	// that person. The Envoy listener reads it
	// (ciphertoken.Caller.Held) after its own checks and refuses the token 401 MEMBERSHIP_HELD;
	// Dispatch does not read it yet. A held answer still says how long it holds (ValidFor), and
	// every reader keeps it no longer than that, as it keeps every live answer.
	// A held token is still active: a hold revokes nothing, and the token works again once the
	// hold ends. It is false for every other token naming no person.
	Held bool `json:"held,omitempty"`
	// NotHeldUntil is when the broker's answer that the person this token names is not held stops
	// being good, in seconds since the epoch, rounded down: the deadline an IAP deployment's
	// Dispatch put on that answer (its not_held_until), which the broker's hold gate serves until
	// and not at (hold.Gate.Decide). The broker's introspection writes it beside a not-held
	// answer that has one, and counts the answer's validity (ValidFor) no later than it. A reader
	// in this tree times nothing by it: the verifier (internal/ciphertoken) and the NATS auth
	// service keep the answer for its validity from their own send of the introspection, and the
	// NATS auth service expires a session's user at it where it comes before the token's expiry. A
	// not-held answer the gate judged past its deadline is written NotHeldUntilPassed, 1, a moment
	// every reader's clock is past, with a validity of 0, which every reader refuses as
	// unavailable (ciphertoken.ErrStandingLapsed). It is 0, and absent, for a held answer, a token
	// naming no person, and every answer outside IAP.
	NotHeldUntil int64 `json:"not_held_until,omitempty"`
	// CredentialCreatedAt is when the credential behind a token naming a person was made, as Unix
	// seconds from the broker database's own clock: the person's sign-in on a machine, or the
	// machine login the token was exchanged from, not the token's own iat, which a refresh renews.
	// The token's trade wrote it onto the token when it minted it. It is for a resource server
	// that holds a token recording no account to its creation, since one made before the person's
	// account was recorded may be an earlier holder's; no reader in this tree reads it yet. It is
	// 0, and absent, for a token naming no person and for one minted before the broker recorded
	// it.
	CredentialCreatedAt int64 `json:"credential_created_at,omitempty"`
	// ProjectScope is what Projects means: a ProjectScope word, read under BaseProjectScope for
	// visibility while its original word retains the token's operation limits. A machine login's
	// own token, which no exchange decided for, carries neither this nor Projects.
	ProjectScope string `json:"project_scope,omitempty"`
	// Projects is the token's list of projects: for a ProjectScopeNamed token, the entry's one
	// project, or none for an account entry that names a person and no project or for one that
	// names neither a person nor a project (<account>== of BROKER_EXCHANGE_ACCOUNTS), whose token
	// acts as the account, always one for a job's token, and the one project a restricted
	// member's machine login asked for; for a ProjectScopePerson token, the 0 to MaxProjects
	// projects its trade asked for, each one its person could see then, and none for a token that
	// names a service; for a ProjectScopePublic token, the 0 to MaxProjects private projects its
	// job entry lists, the whole list whatever the trade named; for a ProjectScopeResults token,
	// the one project whose results it may write; for a ProjectScopeDelegated token, the acting
	// daemon's one project; for a ProjectScopeNone token, none. Sorted, each once; absent for none
	// unless the listener requested the effective-project answer, which keeps an explicit empty list.
	Projects []string `json:"projects,omitzero"`
	// IssuedProjects is every project that the token's trade named, also one that the broker left
	// out of Projects at the trade already, since the token's person or service may not reach it. It
	// says who the token is and grants nothing: Projects alone does that, and stands beside it as an
	// explicit empty list where no project is left. A project here that Projects leaves out is one
	// that the token lost. The listener gets the member by asking for the effective projects. No
	// answer to another reader has it yet: it is for one whose token's trade left a project out.
	IssuedProjects []string `json:"issued_projects,omitzero"`
	// ProjectsCheckedAt is the oldest original Dispatch check among all issued projects,
	// including refused ones, in Unix milliseconds. Tokens without a person or issued project
	// use this introspection's check time. Zero means no usable check time.
	ProjectsCheckedAt int64 `json:"projects_checked_at,omitempty"`
	// Scope is the OAuth scope the token was granted, space-separated as RFC 7662 spells it. An
	// exchanged token holds ScopeRead when a read entry minted it or its trade asked for it, and
	// then ScopePerson beside it ("read person") for a ProjectScopeReadPerson token that names
	// its person; ScopeResults when a result entry minted it; ScopeLegionStatus when a Legion
	// daemon's own entry minted it and its trade did not ask for ScopeRead; ScopeIssueCreate when
	// the configured pod proved the key on its live registration and did not ask for ScopeRead.
	// A ProjectScopeConsented token holds the ConsentableScopes its person approved, sorted, none or
	// more. The token the broker mints for a person's approve grant holds ScopeApprove alone.
	// A confirmed box sign-in's ordinary exchange holds "person approve".
	// Every other exchanged token holds no scope, and a machine login's own token holds Scope.
	Scope string `json:"scope,omitempty"`
	// CI is the run a result entry's token was minted for. It is set exactly beside
	// ProjectScopeResults, and absent from every other token.
	CI *CIRun `json:"ci,omitempty"`
	// SignIn is the Dispatch sign-in a ProjectScopeConsented token was traded from: the id of the
	// launcher credential its person's approval minted, which the token's own row records
	// (ExtraCredentialID) and every refresh of the sign-in keeps. It is set beside that project
	// scope alone and absent from every other token. A verifier builds the token's principal from
	// it and Person (ConsentedPrincipal), which is what keeps two sign-ins of one person two
	// principals, and refuses a consented answer that names none. A verifier of a build before
	// this member refuses every consented token as an unknown project scope, so no earlier reader
	// meets it.
	SignIn string `json:"sign_in,omitempty"`
	// AsOf is the token's cut: the past time a narrowed token reads at, which its trade asked for
	// (FormAsOf), in UTC to the microsecond (2006-01-02T15:04:05.000000Z). Only a token of one of
	// the three narrowed project scopes carries one, and it is absent with no cut.
	AsOf string `json:"as_of,omitempty"`
	// ExpiresAt is when the token expires, in seconds since the epoch (RFC 7662's 'exp'), so a
	// caller that remembers an affirmative answer can keep it no longer than the token lives.
	ExpiresAt int64 `json:"exp,omitempty"`
	// ValidFor is how long a reader may act on this answer, in whole seconds from the moment the
	// broker wrote it: at most MaxValidFor, no later than one second before ExpiresAt, and no later
	// than NotHeldUntil where that is set, rounded down. It is counted from those two members as
	// this answer writes them, so it never runs past either, and a reader that counts it from the
	// moment it sent its request drops the answer no later than the broker allows. The broker
	// writes it on every active answer, a held one included, once the token's checks and the
	// hold's are done. 0 is an answer good for no time at all: a token within a second of its
	// expiry, a not-held answer whose deadline has passed (NotHeldUntilPassed), less than a second
	// left, or an answer that names no expiry. It is absent, and nil, on an answer that is not
	// active and on every answer of a broker built before it. The pointer distinguishes an omitted
	// member from an explicit 0. The readers in this tree, the verifier Dispatch and the Envoy
	// listener mount (internal/ciphertoken) and the NATS auth service (internal/cipher/natscallout),
	// count it from their own send of the introspection on their monotonic clocks, admit nobody
	// once it has passed, and admit nobody on an active answer that names none or names a count
	// outside 0 to MaxAcceptedValidFor, which each answers as a broker that could not be reached.
	// Readers clamp historical answers to MaxValidFor. A reader built before this member reads exp
	// and not_held_until as it always has.
	ValidFor *int64 `json:"valid_for,omitempty"`
	// ClientID is the OAuth client the token was issued to.
	ClientID string `json:"client_id,omitempty"`
	// Thumbprint is the JWK thumbprint of the key the token is DPoP-bound to (RFC 9449's 'jkt').
	// It is what makes a stolen token useless: whoever reads this answer checks the caller's
	// proof against it.
	Thumbprint string `json:"jkt,omitempty"`
	// Path is what the token names of its session's mail path, which the NATS auth service reads in
	// the broker's own process. It is in no answer over HTTP.
	Path SessionPath `json:"-"`
	// Records are the records whose end ends the token's right, which the NATS auth service labels
	// the session's connection with. They are in no answer over HTTP.
	Records TokenRecords `json:"-"`
	// StoredPath is the mail path of the token's session as it is stored now, not as the token was
	// told: legacy, native, none for a session without one, or unknown where it cannot be read and
	// while a restore of the sessions' paths is not finished. Only an introspection that asks for
	// it (FormPath) is answered it, and StoredPathPlace, PathProblem, PathInstall and ListDiffers
	// beside it.
	StoredPath string `json:"envoy_stored_path,omitempty"`
	// StoredPathPlace is how many times the session's path was changed until StoredPath was read, 0 for
	// a session that never moved. Nil says that it is not known: with unknown, and from a broker built
	// before the member.
	StoredPathPlace *int64 `json:"envoy_stored_path_place,omitempty"`
	// OnlyPath is legacy where no session of the stack can be on native, also while StoredPath is
	// unknown. It is absent where one can be, and from a broker that does not say.
	OnlyPath string `json:"envoy_only_path,omitempty"`
	// PathProblem is why the hub gives the session's program no mail with this token now:
	// program_too_old, not_moved, try_again or another_list, and absent where it names no reason.
	PathProblem string `json:"envoy_path_problem,omitempty"`
	// PathInstall is one line with the versions of the programs that can run native, as the stack's
	// operator wrote it, beside the problem program_too_old alone.
	PathInstall string `json:"envoy_path_install,omitempty"`
	// ListDiffers is the parts in which the token's list of projects differs from the one that the
	// session's connections hold now, beside the problem another_list alone: one or more of projects,
	// access and identity, joined by one space.
	ListDiffers string `json:"envoy_list_differs,omitempty"`
	// Authority is the token's authority, with the values that the answer of the token's trade
	// carried. The writer of the answer may escape a character of it, so a reader takes its values
	// and not the one text of native.EncodeTokenAnswer. It is absent for a machine login's own token,
	// which no exchange decided, and in every answer of a broker built before the member.
	Authority json.RawMessage `json:"authority,omitempty"`
}

// SessionPath is what a token names of its session's mail path (internal/cipher/sessionpath): the
// path and the problem that its request was told, both "" where it was told neither, and what the
// session's program can run, nil where the token request did not say.
type SessionPath struct {
	Path, Problem string
	Programs      []string
}

// TokenRecords are the ids of the records whose end ends a token's right, each "" where the token
// rests on none. Request is the token's own. Credential is the machine login's, the Dispatch
// sign-in's or the Google machine's. SignIn is a person's sign-in on a machine. Registration is a
// session's registration for its pod, by the pod's uid and the session, or for its pane, by the
// machine and the session. Pod or Account is whose platform token was traded for the token, where an
// end of the operator can name it, and Issued is the second in which Google made the account's.
type TokenRecords struct {
	Request, Credential, SignIn, Registration string
	Pod, Account                              string
	Issued                                    int64
}

// MaxIntrospectionBatchTokens is the most tokens one batch introspection (POST
// /v1/oauth/introspect/batch) names: 50,000, so one edge replica can renew every connection it
// holds at ten times today's load while another replica stops. A body that names one more is
// refused whole, at that token, before the rest of it is read.
const MaxIntrospectionBatchTokens = 50_000

// MaxIntrospectionBatchBytes is the most bytes the body of one batch introspection may hold: 32
// MiB. MaxIntrospectionBatchTokens of the broker's 87-character tokens, each character written
// as JSON's longest escape (\u00XX), take 26,250,012 bytes with their quotes, commas and the
// object around them, so the longest list the count admits fits however a client escapes it.
const MaxIntrospectionBatchBytes = 32 << 20

// IntrospectionBatchRequest is the body of a batch introspection: the tokens to read back, each
// answered as POST /v1/oauth/introspect answers it.
type IntrospectionBatchRequest struct {
	// Tokens are the access tokens to read back: 0 to MaxIntrospectionBatchTokens strings, in the
	// order the answer keeps. A token named twice is answered at each of its positions.
	Tokens []string `json:"tokens"`
}

// IntrospectionBatch is the answer of a batch introspection: one item for each token the request
// named, at that token's position. The items name no token.
type IntrospectionBatch struct {
	// Results holds one item for each token of the request, in the request's order, a token named
	// twice included; empty, never null, for a request that named none.
	Results []IntrospectionBatchItem `json:"results"`
}

// IntrospectionBatchItem is one position of a batch introspection's answer: exactly one of Answer
// and Error.
type IntrospectionBatchItem struct {
	// Answer is the token's introspection answer, the body POST /v1/oauth/introspect answers the
	// same token with, its valid_for counted the same way; absent when Error is set.
	Answer *Introspection `json:"answer,omitempty"`
	// Error is the refusal POST /v1/oauth/introspect answers the same token with, in place of an
	// answer: 503 HOLD_UNCHECKABLE, 500 STORED_CLAIM_MALFORMED or 503 DATABASE_UNAVAILABLE for a
	// row the broker could not read back; absent when Answer is set.
	Error *IntrospectionBatchError `json:"error,omitempty"`
}

// IntrospectionBatchError is the refusal one position of a batch introspection carries: the
// status, code and message POST /v1/oauth/introspect refuses the same token with.
type IntrospectionBatchError struct {
	// Status is the HTTP status POST /v1/oauth/introspect refuses the token with.
	Status int `json:"status"`
	// Code is that refusal's code.
	Code string `json:"code"`
	// Message is that refusal's message, which names no token.
	Message string `json:"message"`
}
