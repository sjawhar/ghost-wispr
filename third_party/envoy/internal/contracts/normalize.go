package contracts

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sjawhar/envoy/checknames"
	"github.com/sjawhar/envoy/internal/prtext"
	"github.com/sjawhar/envoy/listenerwire"
	"github.com/sjawhar/envoy/listenerwire/native"
)

// LegionDaemonSessionPrefix mirrors oauthwire for packages that cannot import Cipher.
// TestTheLegionDaemonSessionPrefixIsCiphers holds both values equal.
const LegionDaemonSessionPrefix = "legion-daemon:"

// IsLegionDaemonSession recognizes a Legion daemon's session for any Dispatch project.
func IsLegionDaemonSession(id string) bool {
	project, found := strings.CutPrefix(id, LegionDaemonSessionPrefix)
	return found && projectKey.MatchString(project)
}

// GithubEnvelopeInput is one GitHub delivery: its event (X-GitHub-Event), its delivery GUID, its
// body decoded, and the ids its envelopes take. BodyProjection is the JSON text of GitHub's body the
// listener keeps whole (githubbody.Project), which the body copy of a pull request, review or push
// carries; empty means that no envelope carries a github_body. SlimBody is the cut of it the
// delivery's own envelopes carry (githubbody.ProjectSlim); empty, they carry BodyProjection too.
// BodyOmitted, set where BodyProjection is empty, is why the listener keeps no body its readers
// could take for whole (a body that lacks a field they need, githubbody.ErrIncomplete): the
// delivery's own envelopes carry the github_body_omitted marker with that reason and BodyBytes, the
// size of GitHub's body.
type GithubEnvelopeInput struct {
	Event          string
	Delivery       string
	Body           map[string]any
	EventID        string
	TraceID        string
	BodyProjection string
	SlimBody       string
	BodyOmitted    string
	BodyBytes      int
}

func GithubEnvelope(input GithubEnvelopeInput) Envelope {
	owner, repo := githubRepo(input.Body)
	topic := githubTopic(owner, repo, input.Event, input.Body)
	return Envelope{
		EventID:        input.EventID,
		Source:         "github",
		SourceEventID:  input.Delivery,
		Topic:          topic,
		DedupeKey:      "github." + input.Delivery,
		IssuedAt:       NowMillis(),
		PayloadSummary: githubSummary(input.Event, input.Body),
		Payload:        githubPayload(input.Event, input.Body),
		TraceID:        input.TraceID,
	}
}

// GithubRepositoryCacheEnvelope carries the identity and exact branch a daemon must recheck.
func GithubRepositoryCacheEnvelope(input GithubEnvelopeInput) (Envelope, bool) {
	owner, repo := githubRepo(input.Body)
	if owner == "unknown" || repo == "unknown" {
		return Envelope{}, false
	}
	change := listenerwire.GitHubRepositoryCacheChange{Repository: owner + "/" + repo}
	switch input.Event {
	case "push":
		branch, ok := strings.CutPrefix(stringValue(input.Body["ref"]), "refs/heads/")
		if !ok || branch == "" {
			return Envelope{}, false
		}
		change.Branch = branch
	case GitHubAuthorityKindRepository:
		action := stringValue(input.Body["action"])
		if action != "renamed" && action != "transferred" && (action != "edited" || nested(input.Body, "changes", "default_branch") == nil) {
			return Envelope{}, false
		}
		change.RepositoryID = githubAuthorityID(nested(input.Body, "repository", "id"))
		if change.RepositoryID == "" {
			return Envelope{}, false
		}
	default:
		return Envelope{}, false
	}
	payload, _ := json.Marshal(change)
	return Envelope{
		EventID:        input.EventID,
		Source:         "github",
		SourceEventID:  input.Delivery,
		Topic:          listenerwire.GitHubRepositoryCacheSubject,
		DedupeKey:      "github." + input.Delivery,
		IssuedAt:       NowMillis(),
		PayloadSummary: "GitHub repository cache invalidation",
		Payload:        string(payload),
		TraceID:        input.TraceID,
	}, true
}

// GithubReadinessEnvelope normalizes an invalidation from the configured readiness App's
// webhook. The ordinary GitHub event normalizer never emits this readiness envelope. The listener
// publishes a ruleset's alone; the envelopes of a check run and a status are those that a listener
// of an older release sends, which Dispatch still has to read.
func GithubReadinessEnvelope(input GithubEnvelopeInput) (Envelope, bool) {
	if input.Event == "repository_ruleset" {
		return githubRulesetWake(input)
	}
	if input.Event != "status" && input.Event != "check_run" {
		return Envelope{}, false
	}
	owner, repo := githubRepo(input.Body)
	item := GithubEnvelope(input)
	if input.Event == "check_run" {
		run, _ := input.Body["check_run"].(map[string]any)
		o, ok := GithubCIObservation(input.Event, run, owner, repo, "")
		if !ok || o.AppID == "" || o.Status == "" {
			return Envelope{}, false
		}
		payload, _ := json.Marshal(map[string]string{
			"kind": "readiness_check_run", "repo": owner + "/" + repo, "sha": o.SHA,
			"context": o.CheckName, "state": o.Status, "conclusion": o.Conclusion,
			"created_at": o.ObservedAt, "run": strconv.FormatUint(o.CheckRunID, 10), "app": o.AppID,
			"action": stringValue(input.Body["action"]),
		})
		item.Payload = string(payload)
	}
	if item.Payload == "" || owner == "unknown" || repo == "unknown" {
		return Envelope{}, false
	}
	item.Topic = GithubSubject(owner, repo, GithubReadinessKind)
	return item, true
}

// GithubOrganizationSegment is the repository segment of the readiness subject of an
// organization's ruleset delivery, which names no repository: GitHub refuses "~" in a repository's
// name, so no repository's subject has it.
const GithubOrganizationSegment = "~organization"

func githubRulesetWake(input GithubEnvelopeInput) (Envelope, bool) {
	ruleset, ok := input.Body["repository_ruleset"].(map[string]any)
	if !ok {
		return Envelope{}, false
	}
	if target, named := ruleset["target"]; named && target != "branch" {
		return Envelope{}, false
	}
	data := map[string]string{"kind": "ruleset", "action": stringValue(input.Body["action"]),
		"ruleset_id": nestedNumberString(input.Body, "repository_ruleset", "id")}
	_, repository := input.Body["repository"].(map[string]any)
	var topic string
	switch org := nestedString(input.Body, "organization", "login"); {
	case repository:
		owner, repo := githubRepoNamed(input.Body)
		if owner == "" || repo == "" {
			return Envelope{}, false
		}
		data["repo"] = owner + "/" + repo
		topic = GithubSubject(owner, repo, GithubReadinessKind)
	case org != "":
		data["org"] = org
		topic = GithubSubject(org, GithubOrganizationSegment, GithubReadinessKind)
	default:
		return Envelope{}, false
	}
	payload, _ := json.Marshal(data)
	item := GithubEnvelope(input)
	item.Topic, item.Payload = topic, string(payload)
	item.PayloadSummary = "GitHub ruleset " + cmp.Or(data["action"], "changed") + " for " + cmp.Or(data["repo"], data["org"])
	return item, true
}

// GithubEnvelopes is the envelopes the listener publishes for one GitHub delivery, in the order it
// publishes them, and none for a delivery it publishes nowhere. A pull request, review or push
// whose envelopes carry GitHub's body ends with one more: the copy of its own envelope on its
// repository's body subject (GithubBodyKind), which carries the whole body (BodyProjection) where
// the others carry its cut (SlimBody). The other kinds that carry a body (an issue, an issue or
// review comment, a sub-issue change) carry the whole projection, or its marker (BodyOmitted), on
// each of their own envelopes, which ctx-memory reads: they have no copy, which would repeat them.
//
// Check settlements carry runs of pull requests. A workflow run that GitHub associates with pull
// requests goes on each one's pull request workflow subject (GithubPullRequestWorkflowKind) instead
// of its workflow envelope. A run on the repository's own default branch whose event is not
// pull_request or pull_request_target keeps its workflow envelope and its default-branch copy even
// when GitHub associates pull requests with it, and its pull request copies go between them.
func GithubEnvelopes(input GithubEnvelopeInput, trigger string) []Envelope {
	if _, _, ok := githubActionsJob(input.Event, input.Body); ok {
		return []Envelope{GithubEnvelope(input)}
	}
	if githubCIEvent(input.Event) {
		return nil
	}
	item := GithubEnvelope(input)
	if item.Topic == "" || item.Payload == "" {
		return nil
	}
	if input.BodyProjection != "" {
		item.GithubEvent, item.GithubBody = input.Event, cmp.Or(input.SlimBody, input.BodyProjection)
	} else if input.BodyOmitted != "" {
		item = GithubBodyMarker(item, input, input.BodyBytes, input.BodyOmitted)
	}
	if input.Event == "workflow_run" {
		return githubWorkflowRunEnvelopes(input, item)
	}
	if !githubCommentEvent(input.Event) {
		return withGithubBodyCopy([]Envelope{item}, item, input)
	}
	body := githubCommentBody(input.Event, input.Body)
	if !ContainsMention(body, trigger) {
		return withGithubBodyCopy([]Envelope{item}, item, input)
	}
	owner, repo := githubRepo(input.Body)
	num := githubNumber(input.Event, input.Body)
	base := githubParentKind(input.Event, input.Body)
	mentions := []Envelope{}
	if num != "" {
		mention := item
		mention.Topic = GithubSubject(owner, repo, base+"."+num+"."+githubMentionKind)
		mentions = append(mentions, mention)
	}
	mention := item
	mention.Topic = GithubSubject(owner, repo, githubMentionKind)
	mentions = append(mentions, mention)
	return withGithubBodyCopy(append(mentions, item), item, input)
}

func githubWorkflowRunEnvelopes(input GithubEnvelopeInput, item Envelope) []Envelope {
	pullRequests := sliceValue(nested(input.Body, "workflow_run", "pull_requests"))
	envelopes := githubPullRequestWorkflowCopies(input, item, pullRequests)
	event := githubDefaultBranchWorkflowEvent(input.Body)
	if len(pullRequests) > 0 && (event == "" || event == "pull_request" || event == "pull_request_target") {
		return envelopes
	}
	if copied, ok := githubDefaultBranchWorkflowCopy(input, item, event); ok {
		envelopes = slices.Concat([]Envelope{copied}, envelopes)
	}
	return append(envelopes, item)
}

func withGithubBodyCopy(items []Envelope, item Envelope, input GithubEnvelopeInput) []Envelope {
	if item.GithubBody == "" || !githubBodyCopied(input.Event) {
		return items
	}
	owner, repo := githubRepo(input.Body)
	item.Topic = GithubSubject(owner, repo, GithubBodyKind)
	item.GithubBody = input.BodyProjection
	return append(items, item)
}

func githubBodyCopied(event string) bool {
	switch event {
	case "pull_request", "pull_request_review", "push":
		return true
	}
	return false
}

func githubDefaultBranchWorkflowEvent(body map[string]any) string {
	headBranch := nestedString(body, "workflow_run", "head_branch")
	headRepository := nestedString(body, "workflow_run", "head_repository", "full_name")
	if headBranch == "" || headRepository == "" || headBranch != nestedString(body, "repository", "default_branch") ||
		!strings.EqualFold(headRepository, nestedString(body, "repository", "full_name")) {
		return ""
	}
	return nestedString(body, "workflow_run", "event")
}

func githubDefaultBranchWorkflowCopy(input GithubEnvelopeInput, item Envelope, event string) (Envelope, bool) {
	if event == "" {
		return Envelope{}, false
	}
	body := input.Body
	owner, repo := githubRepo(body)
	filename := githubWorkflowFilename(body)
	topic := GithubDefaultBranchWorkflowSubject(owner, repo, filename, stringValue(body["action"]), event)
	if len(topic) > SubjectMaxBytes {
		log.Printf("github default branch workflow copy dropped: its subject is past the subject limit repo=%s/%s run_id=%s workflow=%q event=%q subject_bytes=%d subject_max_bytes=%d",
			owner, repo, nestedNumberString(body, "workflow_run", "id"), first(filename, 100), first(event, 100), len(topic), SubjectMaxBytes)
		return Envelope{}, false
	}
	item.Topic = topic
	return item, true
}

// GithubPullRequestWorkflowSubject names a workflow run that GitHub associates with pull request
// number: notifications.github.<owner>.<repo>.pr_workflow.<number>.<file>.<action>, the workflow
// file and the action each one segment, sanitized. Its kind is named-only
// (GithubPullRequestWorkflowKind).
func GithubPullRequestWorkflowSubject(owner, repo, number, workflowFilename, action string) string {
	return GithubRepositoryPrefix(owner, repo) + "." + GithubPullRequestWorkflowKind + "." + number + "." +
		SanitizeSubjectSegment(workflowFilename) + "." + SanitizeSubjectSegment(action)
}

const maxWorkflowRunPullRequests = 2

func githubPullRequestWorkflowCopies(input GithubEnvelopeInput, item Envelope, pullRequests []any) []Envelope {
	if len(pullRequests) == 0 {
		return nil
	}
	body := input.Body
	owner, repo := githubRepo(body)
	filename, action := githubWorkflowFilename(body), stringValue(body["action"])
	var copies []Envelope
	var dropped []string
	for _, pullRequest := range pullRequests {
		number := GithubPRNumber(mapValue(pullRequest)["number"])
		if number == "" {
			continue
		}
		if len(copies) == maxWorkflowRunPullRequests {
			dropped = append(dropped, number)
			continue
		}
		copied := item
		copied.Topic = GithubPullRequestWorkflowSubject(owner, repo, number, filename, action)
		if len(copied.Topic) > SubjectMaxBytes {
			log.Printf("github pull request workflow copy dropped: its subject is past the subject limit repo=%s/%s run_id=%s workflow=%q pr=%s subject_bytes=%d subject_max_bytes=%d",
				owner, repo, nestedNumberString(body, "workflow_run", "id"), first(filename, 100), number, len(copied.Topic), SubjectMaxBytes)
			continue
		}
		copies = append(copies, copied)
	}
	if len(dropped) > 0 {
		log.Printf("github pull request workflow copies dropped: the run lists more than %d pull requests repo=%s/%s run_id=%s workflow=%q dropped_prs=%s",
			maxWorkflowRunPullRequests, owner, repo, nestedNumberString(body, "workflow_run", "id"), first(filename, 100), strings.Join(dropped, ","))
	}
	return copies
}

// CIHead names one pull request head of the CI state aggregator: the identity a record's key is
// built from (cistore.Key).
type CIHead struct {
	Owner  string `json:"owner"`
	Repo   string `json:"repo"`
	Number string `json:"number"`
	SHA    string `json:"sha"`
}

// CIVerifyRequest identifies the exact listener claim and bucket revision Dispatch must answer.
type CIVerifyRequest struct {
	Head     CIHead
	Revision uint64
	Episode  uint64
	Stream   int64
	ClaimID  string
}

// CIReadRequest names a quiet head the listener asks Dispatch to read again.
type CIReadRequest struct {
	Head     CIHead
	Revision uint64
	Created  time.Time
}

// RepositoryIDs is GitHub's ids of the repository a delivery names (githubRepositoryIDs): its
// numeric id in decimal and its GraphQL node id, each empty where the delivery gives none. A
// renamed repository keeps both under its new name, and a repository made later under an old name
// has ids of its own, so the ids tell apart two repositories that held one name.
type RepositoryIDs struct {
	ID     string
	NodeID string
}

func githubRepositoryIDsOf(body map[string]any) RepositoryIDs {
	id, nodeID := githubRepositoryIDs(body)
	return RepositoryIDs{ID: id, NodeID: nodeID}
}

// CIObservation is a per-PR check_run or check_suite fact for the CI state
// aggregator. Repository is the ids of the repository of the webhook delivery it came from, empty
// for one a read of GitHub's check runs or suites made, which names no repository's ids.
type CIObservation struct {
	Repository              RepositoryIDs
	Owner                   string
	Repo                    string
	Number                  string
	SHA                     string
	AppID                   string
	CheckName               string
	CheckRunID              uint64
	SuiteID                 string
	SuiteListsNoPullRequest bool
	URL                     string
	Status                  string
	Conclusion              string
	ObservedAt              string
	StartedAt               string
	CompletedAt             string
	SuiteLatestRuns         int
	SuiteNoRuns             bool
	RunAttempt              int
}

// GithubCIObservations extracts one CI observation per associated PR. Both check runs and suites
// are folded into durable per-head state; neither emits a raw webhook envelope. A delivery that
// names no pull request maps to none here, and GithubCIUnattributed maps it for the records the
// listener already holds of its commit.
//
// A delivery names a pull request through its pull_requests list, or, for a check suite GitHub
// runs on a pull request's head, through its head branch, which carries that head's ref even
// where the list is empty (githubCIHeadBranchPullRequest).
//
// The rules both mappings apply, in githubCIObservationOf:
//
// A check_suite delivery whose action is requested or rerequested maps to none. GitHub sends it
// to the App that owns the suite alone, to ask that App to run its checks: it is an instruction,
// never a CI result, and the suite it carries is queued with no run. An App that never adds a run
// leaves that suite queued for ever, and the CI store, which settles no head while a suite of its
// record holds it (cistore's SettlementReady), would hold the head for ever. These two mappings
// are the one place a webhook's CI observations are built (the webhook route's only source of
// them), so the CI store takes a check suite only once it completes.
//
// A check suite the verdict App created (VerdictAppsOwnSuite) maps to nothing, in every action,
// and the listener logs a line for each one left out, a requested suite's too.
//
// A check suite whose App cannot hold a head (GithubSuiteCanHold) maps to nothing too, whatever
// the verdict App setting, and the listener logs a line for each one it leaves out. The App
// is the body's check_suite.app.id, which the delivery's signature covers; the delivery's target
// headers, which it does not, choose nothing here. Each check run maps whatever its App, the merge
// window's `merge-window` run included.
func GithubCIObservations(event string, body map[string]any, verdictAppID string) []CIObservation {
	numbers := githubCIPullRequests(event, body)
	if len(numbers) == 0 {
		number := githubCIHeadBranchPullRequest(event, body)
		if number == "" {
			return nil
		}
		numbers = []string{number}
	}
	obs, ok := githubCIObservationOf(event, body, verdictAppID, numbers)
	if !ok {
		return nil
	}
	out := make([]CIObservation, 0, len(numbers))
	for _, number := range numbers {
		obs.Number = number
		out = append(out, obs)
	}
	return out
}

// GithubCIUnattributed maps a check_run or check_suite delivery that names no pull request
// (neither its pull_requests list nor a refs/pull/<n>/head head branch) to the observation
// GithubCIObservations would map it to for a pull request, under the same verdict and suite
// rules, with Number "": the listener records it onto the records it already holds of that commit
// (cistore.Store.RecordHeld). ok is false where the delivery names a pull request, which
// GithubCIObservations takes, and where it carries nothing recordable.
func GithubCIUnattributed(event string, body map[string]any, verdictAppID string) (CIObservation, bool) {
	if !githubCIEvent(event) {
		return CIObservation{}, false
	}
	if len(githubCIPullRequests(event, body)) > 0 || githubCIHeadBranchPullRequest(event, body) != "" {
		return CIObservation{}, false
	}
	return githubCIObservationOf(event, body, verdictAppID, nil)
}

func githubCIObservationOf(event string, body map[string]any, verdictAppID string, numbers []string) (CIObservation, bool) {
	owner, repo := githubRepo(body)
	object := mapValue(body[event])
	obs, ok := GithubCIObservation(event, object, owner, repo, "")
	if !ok {
		return CIObservation{}, false
	}
	obs.Repository = githubRepositoryIDsOf(body)
	if VerdictAppsOwnSuite(obs, verdictAppID) {
		log.Printf("ci: left out the verdict App's own check suite suite=%s app_id=%s action=%s repo=%s/%s sha=%s pr=%s",
			obs.SuiteID, obs.AppID, stringValue(body["action"]), owner, repo, obs.SHA, strings.Join(numbers, ","))
		return CIObservation{}, false
	}
	if event == "check_suite" {
		switch stringValue(body["action"]) {
		case "requested", "rerequested":
			return CIObservation{}, false
		}
		if !GithubSuiteCanHold(obs.AppID) {
			log.Printf("ci: left out a check suite whose App cannot hold a head suite=%s app_id=%s action=%s repo=%s/%s sha=%s pr=%s",
				obs.SuiteID, obs.AppID, stringValue(body["action"]), owner, repo, obs.SHA, strings.Join(numbers, ","))
			return CIObservation{}, false
		}
	}
	return obs, true
}

// VerdictAppsOwnSuite reports whether an observation is a check suite the verdict App created,
// in any state, which is no CI result: GitHub makes the App a check suite on every push, queued
// until the App writes a run in it, and a head's record that kept it would never settle. With no
// verdict App id nothing is the App's own.
func VerdictAppsOwnSuite(observation CIObservation, verdictAppID string) bool {
	return verdictAppID != "" && observation.CheckName == "" && observation.AppID == verdictAppID
}

// GithubActionsAppID is the id of the GitHub App GitHub Actions runs as (15368), the same on every
// repository. An Actions suite that is not completed holds its head, run or none (cistore's
// suiteHolds).
const GithubActionsAppID = "15368"

// GithubSuiteCanHold reports whether a check suite of the App appID can hold a head: GitHub
// Actions' (GithubActionsAppID), or a suite that names no App, which may be Actions'. Both writers
// of the CI record, the listener's webhook route (GithubCIObservations) and Dispatch's CI
// reconcile, record only such suites, and cistore's suiteHolds holds a head only on one of them
// that is not completed. Another App's suite is no CI result of the head: GitHub creates one for
// each App that may write checks, on every push, and the merge window's App completes its own
// when it posts its run. Recorded, that suite would change a settled record, re-arm it, and
// publish the head a second time. Every check run is recorded whatever its App.
func GithubSuiteCanHold(appID string) bool {
	return appID == "" || appID == GithubActionsAppID
}

// IsGithubAppID reports whether id is a GitHub App's id as GitHub's JSON gives it and an
// observation's AppID writes it (nestedNumberString): a whole number above 0, in decimal digits
// with no leading zero. Any other id would match no App's suite, so a verdict App setting of one
// is refused rather than read as a filter that leaves nothing out.
func IsGithubAppID(id string) bool {
	if id == "" || id[0] == '0' {
		return false
	}
	for _, digit := range []byte(id) {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

// GithubCIObservation maps one GitHub check-run or check-suite object (event is "check_run" or
// "check_suite") to the observation the CI store records under owner/repo and pull request
// number. ok is false when the object carries nothing recordable.
//
// The object is the check itself, not the webhook body that carries it, and the caller supplies
// the pull request number: GithubCIObservations takes it from the object's pull_requests, else
// from the suite's head branch.
func GithubCIObservation(event string, object map[string]any, owner, repo, number string) (CIObservation, bool) {
	obs := CIObservation{
		Owner:      owner,
		Repo:       repo,
		Number:     number,
		SHA:        stringValue(object["head_sha"]),
		AppID:      nestedNumberString(object, "app", "id"),
		Status:     stringValue(object["status"]),
		Conclusion: stringValue(object["conclusion"]),
	}
	if obs.SHA == "" {
		return CIObservation{}, false
	}
	run := event == "check_run"
	if run {
		obs.CheckRunID = githubPositiveUint64(object["id"])
		if obs.CheckRunID == 0 {
			log.Printf("github ci check run skipped: its id is no positive integer repo=%s/%s", owner, repo)
			return CIObservation{}, false
		}
		obs.CheckName = stringValue(object["name"])
		obs.SuiteID = nestedNumberString(object, "check_suite", "id")
		obs.URL = stringValue(object["html_url"])
		obs.StartedAt = stringValue(object["started_at"])
		obs.CompletedAt = stringValue(object["completed_at"])
		obs.ObservedAt = cmp.Or(obs.CompletedAt, obs.StartedAt)
	} else {
		obs.SuiteID = nestedNumberString(object, "id")
		obs.SuiteLatestRuns, obs.SuiteNoRuns = GithubSuiteRunCount(object["latest_check_runs_count"])
		if listed, ok := object["pull_requests"].([]any); ok {
			obs.SuiteListsNoPullRequest = len(listed) == 0
		}
		obs.ObservedAt = stringValue(object["updated_at"])
	}
	return NormalizeCIObservation(obs, run)
}

// GithubSuiteRunCount reads the run count GitHub gives a check suite. none tells a count of zero from
// one that is absent or cannot be read, which says nothing of the suite's runs.
func GithubSuiteRunCount(value any) (runs int, none bool) {
	count, err := strconv.ParseUint(GithubPRNumber(value), 10, 64)
	if err != nil {
		return 0, false
	}
	return int(min(count, math.MaxInt32)), count == 0
}

// NormalizeCIObservation checks required fields and caps text from a webhook or REST read.
// A check run needs an ID and name; a check suite needs a suite ID.
func NormalizeCIObservation(obs CIObservation, run bool) (CIObservation, bool) {
	if obs.SHA == "" || (run && (obs.CheckRunID == 0 || obs.CheckName == "")) || (!run && obs.SuiteID == "") {
		return CIObservation{}, false
	}
	obs.CheckName = checkName(obs.CheckName)
	obs.Status = truncateWithEllipsis(obs.Status, maxEnvelopeTextRunes)
	obs.Conclusion = truncateWithEllipsis(obs.Conclusion, maxEnvelopeTextRunes)
	obs.URL = truncateWithEllipsis(obs.URL, maxEnvelopeTextRunes)
	obs.ObservedAt = truncateWithEllipsis(obs.ObservedAt, maxEnvelopeTextRunes)
	obs.StartedAt = truncateWithEllipsis(obs.StartedAt, maxEnvelopeTextRunes)
	obs.CompletedAt = truncateWithEllipsis(obs.CompletedAt, maxEnvelopeTextRunes)
	return obs, true
}

func checkName(name string) string {
	if utf8.RuneCountInString(name) <= maxEnvelopeTextRunes {
		return name
	}
	digest := sha256.Sum256([]byte(name))
	return truncateWithEllipsis(name, maxEnvelopeTextRunes) + " " + hex.EncodeToString(digest[:8])
}

// CheckNameKey is name as the CI store keys a check run of that name (checkName): the key a
// reader of the store's record looks the run up by, so a name past maxEnvelopeTextRunes is found
// under the cut text and digest the listener wrote it under, never under the whole name.
func CheckNameKey(name string) string {
	return checkName(name)
}

// StatusObservation is one commit status of a head for the CI state aggregator, in any state: the
// CI store keeps one in a terminal state alone (TerminalStatusState). A status is an entry of its
// own kind in the record, apart from any check run of the same name. Repository is the ids of the
// repository of the `status` delivery, empty for a status a read of GitHub made.
type StatusObservation struct {
	Repository   RepositoryIDs
	Owner        string
	Repo         string
	Number       string
	SHA          string
	ID           string
	Context      string
	State        string
	CreatedAt    string
	URL          string
	Description  string
	CreatorLogin string
	CreatorID    string
	Webhook      bool
	NoBranchHead bool
}

// TerminalStatusState reports whether state is a commit status state the CI record keeps:
// success, failure or error. GitHub's other states, pending and GraphQL's EXPECTED, say the
// context has not finished, and the record keeps no such status, so a context that stays pending
// holds no head back.
func TerminalStatusState(state string) bool {
	switch state {
	case "success", "failure", "error":
		return true
	}
	return false
}

// NormalizeStatusObservation lowercases the state and caps each text as a check run's is; a
// context past the cap keeps a digest of the whole context (checkName), because the record is
// keyed by context. ok is false for a status with no context or no head, and for one in a state
// the record does not keep (TerminalStatusState): a pending status is never recorded, so a newer
// pending status leaves the recorded one in place.
//
// A `status` webhook delivery maps through GithubStatusEventObservation, in every state; the
// listener records it on its held records only from its own App's webhook and publishes its copy
// (GithubCICopy).
func NormalizeStatusObservation(obs StatusObservation) (StatusObservation, bool) {
	obs, ok := normalizeStatus(obs)
	if !ok || !TerminalStatusState(obs.State) {
		return StatusObservation{}, false
	}
	return obs, true
}

func normalizeStatus(obs StatusObservation) (StatusObservation, bool) {
	obs.Context = checkName(obs.Context)
	obs.State = strings.ToLower(obs.State)
	if obs.SHA == "" || obs.Context == "" {
		return StatusObservation{}, false
	}
	obs.CreatedAt = truncateWithEllipsis(obs.CreatedAt, maxEnvelopeTextRunes)
	obs.URL = truncateWithEllipsis(obs.URL, maxEnvelopeTextRunes)
	obs.Description = truncateWithEllipsis(obs.Description, maxEnvelopeTextRunes)
	return obs, true
}

// SuiteEventObservation is what one workflow_run delivery says of its GitHub Actions check suite
// at one pull request's head: the event that started the suite's workflow run, which decides
// whether GitHub counts the suite's check runs for the pull request (CountedWorkflowEvent), the
// workflow file, the run's id, the attempt with its start, and the ids of the delivery's
// repository.
type SuiteEventObservation struct {
	Repository               RepositoryIDs
	Owner, Repo, Number, SHA string
	SuiteID                  string
	Event                    string
	Name                     string
	Path                     string
	RunID                    string
	Attempt                  int
	RunStartedAt             string
	RunEndedAt               string
}

// GithubSuiteEventObservations maps a workflow_run webhook body to one observation for each pull
// request it lists (workflow_run.pull_requests[].number). When it lists none, the observation has
// no number and applies only to existing records of its commit. Other events and bodies missing
// the suite id, event or head SHA yield no observation.
func GithubSuiteEventObservations(event string, body map[string]any) []SuiteEventObservation {
	if event != "workflow_run" {
		return nil
	}
	run := mapValue(body["workflow_run"])
	observation := SuiteEventObservation{
		SHA:          stringValue(run["head_sha"]),
		SuiteID:      nestedNumberString(run, "check_suite_id"),
		Event:        truncateWithEllipsis(stringValue(run["event"]), maxEnvelopeTextRunes),
		Path:         stringValue(run["path"]),
		Name:         truncateWithEllipsis(cmp.Or(stringValue(mapValue(body["workflow"])["name"]), stringValue(run["name"])), maxEnvelopeTextRunes),
		RunID:        nestedNumberString(run, "id"),
		RunStartedAt: truncateWithEllipsis(stringValue(run["run_started_at"]), maxEnvelopeTextRunes),
		RunEndedAt:   GithubWorkflowRunEnd(stringValue(run["status"]), stringValue(run["updated_at"])),
	}
	if observation.SHA == "" || observation.SuiteID == "" || observation.Event == "" {
		return nil
	}
	if attempt, err := strconv.Atoi(nestedNumberString(run, "run_attempt")); err == nil && attempt > 0 {
		observation.Attempt = attempt
	}
	observation.Owner, observation.Repo = githubRepo(body)
	observation.Repository = githubRepositoryIDsOf(body)
	var out []SuiteEventObservation
	pullRequests := sliceValue(run["pull_requests"])
	if len(pullRequests) == 0 {
		return []SuiteEventObservation{observation}
	}
	for _, pullRequest := range pullRequests {
		if number := nestedNumberString(mapValue(pullRequest), "number"); number != "" {
			observation.Number = number
			out = append(out, observation)
		}
	}
	return out
}

// CountedWorkflowEvent reports whether event is one of push, pull_request, pull_request_review,
// pull_request_target, deployment and deployment_status: the events whose GitHub Actions runs GitHub
// evaluates for a pull request's required checks ("Troubleshooting required status checks",
// https://docs.github.com/en/pull-requests/how-tos/merge-and-close-pull-requests/troubleshooting-required-status-checks,
// "Checks from some workflow jobs are not evaluated"). A workflow_dispatch run of the branch is not
// evaluated, though its check runs share the head.
func CountedWorkflowEvent(event string) bool {
	switch event {
	case "push", "pull_request", "pull_request_review", "pull_request_target", "deployment", "deployment_status":
		return true
	}
	return false
}

const githubGhostLogin = "ghost"

// GithubStatusEventObservation maps the commit status a `status` webhook delivery carries, which
// holds the status's own fields at the top of its body and its head's sha in sha, in every state,
// marked Webhook, with each text capped as NormalizeStatusObservation caps it. The delivery names
// no pull request, so Number is empty; it lists the branches that contain the commit with their
// heads, which can say that no branch is at the commit (NoBranchHead). It names no creator either,
// so CreatorLogin and CreatorID are its sender's: the user GitHub says triggered the event, which
// GitHub documents as no promise of who caused it. A sender that is GitHub's ghost placeholder, or
// none, leaves them empty, as a statuses listing leaves a null creator: an unknown creator, never
// the placeholder. ok is false for a delivery with no context or no sha.
func GithubStatusEventObservation(body map[string]any) (StatusObservation, bool) {
	owner, repo := githubRepo(body)
	observation, ok := normalizeStatus(StatusObservation{
		Owner:       owner,
		Repo:        repo,
		SHA:         stringValue(body["sha"]),
		ID:          nestedNumberString(body, "id"),
		Context:     stringValue(body["context"]),
		State:       stringValue(body["state"]),
		CreatedAt:   stringValue(body["created_at"]),
		URL:         stringValue(body["target_url"]),
		Description: stringValue(body["description"]),
		Webhook:     true,
		Repository:  githubRepositoryIDsOf(body),
	})
	if !ok {
		return StatusObservation{}, false
	}
	observation.NoBranchHead = atNoBranchHead(body, observation.SHA)
	if login := nestedString(body, "sender", "login"); !strings.EqualFold(login, githubGhostLogin) {
		observation.CreatorLogin = truncateWithEllipsis(login, maxEnvelopeTextRunes)
		observation.CreatorID = nestedNumberString(body, "sender", "id")
	}
	return observation, true
}

const githubStatusBranchesMax = 10

func atNoBranchHead(body map[string]any, sha string) bool {
	branches, _ := body["branches"].([]any)
	if len(branches) == 0 || len(branches) >= githubStatusBranchesMax {
		return false
	}
	for _, branch := range branches {
		if strings.EqualFold(nestedString(mapValue(branch), "commit", "sha"), sha) {
			return false
		}
	}
	return true
}

// SelfDependentCheck reports whether name is `merge-bot` or `merge-window`. Dispatch posts these
// runs about a head's CI, never as a part of it.
// A Verification check cannot take either as its CI proof (docs.CICheckRule): the bot's run passes
// only after the head's group passed, and a group takes only approved heads, so a reviewer who
// waited for it would never approve. Names compare exactly, as GitHub's check runs are named.
func SelfDependentCheck(name string) bool {
	return name == checknames.MergeBotCheck || name == checknames.MergeWindowCheck
}

// ReviewerVerdict is what the shared rule says about one check run's name and the App that
// created it, against the verdict App's id.
type ReviewerVerdict int

const (
	// VerdictNotAVerdict: the check is not a verdict check (`legion-verdict`, `tester`,
	// `architect`); record it.
	VerdictNotAVerdict ReviewerVerdict = iota
	// VerdictNoVerdictApp: a verdict check while the verdict App's id is unset; drop it.
	VerdictNoVerdictApp
	// VerdictUntrusted: a verdict check another App created; drop it.
	VerdictUntrusted
	// VerdictTrusted: a `tester` or `architect` run the verdict App created; record it.
	VerdictTrusted
	// VerdictAppsOwnRun: the verdict App's own `legion-verdict` run, the Legion daemon's output
	// rather than a CI result; drop it.
	VerdictAppsOwnRun
)

// ReviewerVerdictDecision decides one check run. A `tester` or `architect` run says a review
// passed or failed, so it is recorded only when the verdict App created it. A `legion-verdict` run
// is recorded from no App: the verdict App's is the Legion daemon's own output, which a record
// that kept it would settle a head on and wake a role on a second time, and any other App's is
// untrusted. The caller logs what it drops; the rule itself logs nothing, so every caller of it
// decides alike.
//
// The rule is about check runs only. A check suite has no name, and its recorder runs before the
// gate, so a suite never goes through it. A commit status carries no App, so a status named for a
// verdict check never stands in for one: it is an entry of its own kind, and never goes through
// the rule.
func ReviewerVerdictDecision(checkName, appID, verdictAppID string) ReviewerVerdict {
	switch checkName {
	case checknames.LegionVerdictCheck, "tester", "architect":
	default:
		return VerdictNotAVerdict
	}
	if verdictAppID == "" {
		return VerdictNoVerdictApp
	}
	if appID != verdictAppID {
		return VerdictUntrusted
	}
	if checkName == checknames.LegionVerdictCheck {
		return VerdictAppsOwnRun
	}
	return VerdictTrusted
}

func GithubIsBotSender(body map[string]any) bool {
	return strings.EqualFold(nestedString(body, "sender", "type"), "Bot")
}

func githubRepo(body map[string]any) (string, string) {
	owner, repo := githubRepoNamed(body)
	if owner == "" {
		owner = "unknown"
	}
	if repo == "" {
		repo = "unknown"
	}
	return owner, repo
}

func githubRepoNamed(body map[string]any) (string, string) {
	owner, repo, _ := strings.Cut(nestedString(body, "repository", "full_name"), "/")
	if owner == "" || repo == "" {
		owner = nestedString(body, "repository", "owner", "login")
		repo = nestedString(body, "repository", "name")
	}
	return owner, repo
}

func ContainsMention(body string, trigger string) bool {
	body = strings.ToLower(body)
	trigger = strings.ToLower(strings.TrimSpace(trigger))
	if body == "" || trigger == "" {
		return false
	}
	idx := strings.Index(body, trigger)
	for idx >= 0 {
		if mentionEdge(body, idx, idx+len(trigger)) {
			return true
		}
		next := idx + len(trigger)
		if next >= len(body) {
			return false
		}
		more := strings.Index(body[next:], trigger)
		if more < 0 {
			return false
		}
		idx = next + more
	}
	return false
}

type SlackEnvelopeInput struct {
	Body    map[string]any
	EventID string
	TraceID string
}

func SlackEnvelope(input SlackEnvelopeInput) Envelope {
	team := stringValue(input.Body["team_id"])
	if team == "" {
		team = "unknown"
	}
	event := mapValue(input.Body["event"])
	channel := stringValue(event["channel"])
	if channel == "" {
		channel = "unknown"
	}
	text := slackDeliveredText(input.Body)
	return Envelope{
		EventID:        input.EventID,
		Source:         "slack",
		SourceEventID:  stringValue(input.Body["event_id"]),
		Topic:          SlackSubject(team, channel, slackKind(input.Body)),
		DedupeKey:      "slack." + stringValue(input.Body["event_id"]),
		IssuedAt:       NowMillis(),
		PayloadSummary: slackSummary(input.Body, text),
		Payload:        slackPayload(input.Body, text),
		TraceID:        input.TraceID,
	}
}

func SlackEnvelopes(input SlackEnvelopeInput) []Envelope {
	item := SlackEnvelope(input)
	out := []Envelope{item}
	event := mapValue(input.Body["event"])
	thread := stringValue(event["thread_ts"])
	if thread != "" {
		team := stringValue(input.Body["team_id"])
		channel := stringValue(event["channel"])
		if team != "" && channel != "" {
			threaded := item
			threaded.Topic = SlackThreadSubject(team, channel, thread, slackKind(input.Body))
			out = []Envelope{threaded, item}
		}
	}
	return out
}

func githubTopic(owner string, repo string, event string, body map[string]any) string {
	if runID, _, ok := githubActionsJob(event, body); ok {
		return GithubJobSubject(owner, repo, runID, "completed")
	}
	if event == "push" {
		refType, refName, ok := githubPushRefSegments(body)
		if !ok {
			return ""
		}
		return GithubPushSubject(owner, repo, refType, refName)
	}
	if event == "workflow_run" {
		filename := githubWorkflowFilename(body)
		action := stringValue(body["action"])
		if filename == "" || action == "" {
			return ""
		}
		return GithubWorkflowSubject(owner, repo, filename, action)
	}
	kind := githubEventKinds[event]
	if kind == "" {
		return ""
	}
	num := githubNumber(event, body)
	parent := githubParentKind(event, body)
	if num != "" && kind != parent {
		return GithubSubject(owner, repo, parent+"."+num+"."+kind)
	}
	if num != "" {
		return GithubSubject(owner, repo, kind+"."+num)
	}
	return GithubSubject(owner, repo, kind)
}

func githubPushRefSegments(body map[string]any) (refType, refName string, ok bool) {
	ref := stringValue(body["ref"])
	switch {
	case strings.HasPrefix(ref, "refs/heads/"):
		return "branch", strings.TrimPrefix(ref, "refs/heads/"), true
	case strings.HasPrefix(ref, "refs/tags/"):
		return "tag", strings.TrimPrefix(ref, "refs/tags/"), true
	}
	return "", "", false
}

func githubWorkflowFilename(body map[string]any) string {
	path := nestedString(body, "workflow_run", "path")
	if path == "" {
		return ""
	}
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		return path[idx+1:]
	}
	return path
}

const notANumber = "not-a-number"

func nestedNumberString(body map[string]any, keys ...string) string {
	v := nested(body, keys...)
	if v == nil {
		return ""
	}
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	text := fmt.Sprintf("%v", v)
	if digits := strings.TrimPrefix(text, "-"); digits == "" || strings.Trim(digits, "0123456789") != "" {
		return notANumber
	}
	return text
}

func githubParentKind(event string, body map[string]any) string {
	if event == "issue_comment" && nested(body, "issue", "pull_request") != nil {
		return "pr"
	}
	return githubEventParents[event]
}

var githubEventParents = map[string]string{
	"pull_request":                "pr",
	"pull_request_review":         "pr",
	"pull_request_review_comment": "pr",
	"issues":                      "issue",
	"sub_issues":                  "issue",
	"issue_comment":               "issue",
}

var githubEventKinds = map[string]string{
	"pull_request":                  "pr",
	"issues":                        "issue",
	"sub_issues":                    "sub_issue",
	"push":                          "push",
	"check_run":                     GithubCIKind,
	"check_suite":                   GithubCIKind,
	"workflow_run":                  "workflow",
	"issue_comment":                 "comment",
	"pull_request_review":           "review",
	"pull_request_review_comment":   "comment",
	"merge_group":                   "merge_group",
	GitHubAuthorityKindRepository:   GitHubAuthorityKindRepository,
	GitHubAuthorityKindInstallation: GitHubAuthorityKindInstallation,
	GitHubAuthorityKindInstallationRepositories: GitHubAuthorityKindInstallationRepositories,
	GitHubAuthorityKindAuthorization:            GitHubAuthorityKindAuthorization,
}

const githubJobKind = "job"

const githubMentionKind = "mention"

// IsGithubMentionSubject reports whether subject is a repository's mention subject,
// notifications.github.<owner>.<repo>.mention, to which GithubEnvelopes routes a copy of each
// comment or review that mentions the trigger.
func IsGithubMentionSubject(subject string) bool {
	kind, more, ok := githubKindToken(subject)
	return ok && !more && kind == githubMentionKind
}

const githubDefaultBranchKind = "default_branch"

// GithubEventStreamsKind separates cipher's Event Streams from webhook deliveries.
const GithubEventStreamsKind = "stream"

// GithubTopicKinds lists the kinds after a GitHub topic's owner and repository, in sorted order.
var GithubTopicKinds = githubTopicKinds()

func githubTopicKinds() []string {
	kinds := []string{githubMentionKind, githubJobKind, githubDefaultBranchKind, GithubEventStreamsKind, GithubReadinessKind, GithubBodyKind, GithubPullRequestWorkflowKind}
	for _, kind := range githubEventKinds {
		kinds = append(kinds, kind)
	}
	for _, parent := range githubEventParents {
		kinds = append(kinds, parent)
	}
	slices.Sort(kinds)
	return slices.Compact(kinds)
}

// GithubFiltersWithoutCI keeps normal GitHub events, including Event Streams, without the raw CI
// copies. prefix ends at the repository token, without a trailing dot.
func GithubFiltersWithoutCI(prefix string) []string {
	return githubFiltersWithout(prefix, []string{GithubCIKind})
}

// GithubFiltersWithoutNamedOnly keeps webhook and settlement topics without raw CI copies, Event
// Streams events, merge window readiness deliveries, the copies of GitHub's bodies or the runs of
// pull requests' workflows.
func GithubFiltersWithoutNamedOnly(prefix string) []string {
	return githubFiltersWithout(prefix, githubKindsNamedOnly)
}

func githubFiltersWithout(prefix string, excluded []string) []string {
	filters := make([]string, 0, 2*(len(GithubTopicKinds)-len(excluded)))
	for _, kind := range GithubTopicKinds {
		if !slices.Contains(excluded, kind) {
			filter := prefix + "." + kind
			filters = append(filters, filter, filter+".>")
		}
	}
	return filters
}

// GithubPRNumber returns a non-negative integer encoded as a JSON number or decimal-digit string.
func GithubPRNumber(value any) string {
	switch number := value.(type) {
	case float64:
		if math.IsNaN(number) || math.IsInf(number, 0) || number < 0 || number != math.Trunc(number) {
			return ""
		}
		return strconv.FormatFloat(number, 'f', -1, 64)
	case int:
		if number < 0 {
			return ""
		}
		return strconv.Itoa(number)
	case int64:
		if number < 0 {
			return ""
		}
		return strconv.FormatInt(number, 10)
	case uint64:
		return strconv.FormatUint(number, 10)
	case json.Number:
		return GithubPRNumber(number.String())
	case string:
		if number == "" {
			return ""
		}
		for _, character := range number {
			if character < '0' || character > '9' {
				return ""
			}
		}
		return number
	default:
		return ""
	}
}

func githubPositiveUint64(value any) uint64 {
	number := GithubPRNumber(value)
	if number == "" {
		return 0
	}
	id, err := strconv.ParseUint(number, 10, 64)
	if err != nil || id == 0 {
		return 0
	}
	return id
}

func githubNumber(event string, body map[string]any) string {
	switch event {
	case "pull_request", "pull_request_review", "pull_request_review_comment":
		return GithubPRNumber(nested(body, "pull_request", "number"))
	case "issues":
		return GithubPRNumber(nested(body, "issue", "number"))
	case "sub_issues":
		return GithubPRNumber(nested(body, GithubSubIssueSide(body), "number"))
	case "issue_comment":
		return GithubPRNumber(nested(body, "issue", "number"))
	case "check_run", "check_suite":
		if nums := githubCIPullRequests(event, body); len(nums) > 0 {
			return nums[0]
		}
	}
	return ""
}

func githubCommentEvent(event string) bool {
	switch event {
	case "issue_comment", "pull_request_review_comment", "pull_request_review":
		return true
	}
	return false
}

func githubCIEvent(event string) bool {
	switch event {
	case "check_run", "check_suite":
		return true
	}
	return false
}

var githubActionsJobURL = regexp.MustCompile(`^https://github\.com/[^/]+/[^/]+/actions/runs/(\d+)/job/(\d+)$`)

var githubPullHeadRef = regexp.MustCompile(`^refs/pull/([1-9][0-9]*)/head$`)

func githubActionsJob(event string, body map[string]any) (runID, jobID string, ok bool) {
	if event != "check_run" || stringValue(body["action"]) != "completed" {
		return "", "", false
	}
	if len(sliceValue(nested(body, "check_run", "pull_requests"))) > 0 || nestedString(body, "check_run", "app", "slug") != "github-actions" {
		return "", "", false
	}
	defaultBranch := nestedString(body, "repository", "default_branch")
	if defaultBranch == "" || nestedString(body, "check_run", "check_suite", "head_branch") != defaultBranch {
		return "", "", false
	}
	match := githubActionsJobURL.FindStringSubmatch(nestedString(body, "check_run", "details_url"))
	if match == nil {
		return "", "", false
	}
	return match[1], match[2], true
}

func githubCIPullRequests(event string, body map[string]any) []string {
	if !githubCIEvent(event) {
		return nil
	}
	obj := mapValue(body[event])
	if obj == nil {
		return nil
	}
	prs := sliceValue(obj["pull_requests"])
	var nums []string
	for _, pr := range prs {
		prMap := mapValue(pr)
		if prMap == nil {
			continue
		}
		if number := GithubPRNumber(prMap["number"]); number != "" {
			nums = append(nums, number)
		}
	}
	return nums
}

func githubCIHeadBranchPullRequest(event string, body map[string]any) string {
	var branch string
	switch event {
	case "check_run":
		branch = nestedString(body, "check_run", "check_suite", "head_branch")
	case "check_suite":
		branch = nestedString(body, "check_suite", "head_branch")
	default:
		return ""
	}
	match := githubPullHeadRef.FindStringSubmatch(branch)
	if match == nil {
		return ""
	}
	return match[1]
}

func githubCommentBody(event string, body map[string]any) string {
	action := stringValue(body["action"])
	if event == "pull_request_review" {
		if action != "submitted" {
			return ""
		}
		return nestedString(body, "review", "body")
	}
	if action != "created" {
		return ""
	}
	return nestedString(body, "comment", "body")
}

func githubSummary(event string, body map[string]any) string {
	owner, repo := githubRepo(body)
	repository := owner + "/" + repo
	action := stringValue(body["action"])
	number := githubNumber(event, body)

	var summary string
	switch event {
	case "issue_comment":
		author := nestedString(body, "comment", "user", "login")
		if action == "created" {
			summary = fmt.Sprintf(
				"comment on %s#%s by %s: %s",
				repository,
				number,
				author,
				first(nestedString(body, "comment", "body"), 100),
			)
		} else {
			summary = fmt.Sprintf("comment %s on %s#%s by %s", action, repository, number, author)
		}
	case "pull_request_review_comment":
		line := nestedNumberString(body, "comment", "line")
		if line == "" {
			line = nestedNumberString(body, "comment", "original_line")
		}
		author := nestedString(body, "comment", "user", "login")
		path := nestedString(body, "comment", "path")
		if action == "created" {
			summary = fmt.Sprintf(
				"review comment on %s#%s by %s (%s:%s): %s",
				repository,
				number,
				author,
				path,
				line,
				first(nestedString(body, "comment", "body"), 80),
			)
		} else {
			summary = fmt.Sprintf(
				"review comment %s on %s#%s by %s (%s:%s)",
				action,
				repository,
				number,
				author,
				path,
				line,
			)
		}
	case "pull_request_review":
		summary = fmt.Sprintf(
			"review %s on %s#%s by %s",
			nestedString(body, "review", "state"),
			repository,
			number,
			nestedString(body, "review", "user", "login"),
		)
		if reviewBody := nestedString(body, "review", "body"); reviewBody != "" {
			summary += ": " + first(reviewBody, 80)
		}
	case "pull_request":
		if action == "closed" && boolValue(nested(body, "pull_request", "merged")) {
			summary = fmt.Sprintf(
				"pr merged: %s#%s by %s → %s",
				repository,
				number,
				nestedString(body, "pull_request", "merged_by", "login"),
				shortSHA(nestedString(body, "pull_request", "merge_commit_sha")),
			)
		} else {
			summary = fmt.Sprintf(
				"pr %s: %s#%s %s",
				action,
				repository,
				number,
				first(nestedString(body, "pull_request", "title"), 90),
			)
		}
	case "sub_issues":
		summary = fmt.Sprintf("sub issue %s: %s#%s", action, repository, number)
	case "issues":
		summary = fmt.Sprintf(
			"issue %s: %s#%s %s",
			action,
			repository,
			number,
			first(nestedString(body, "issue", "title"), 90),
		)
	case "push":
		_, refName, _ := githubPushRefSegments(body)
		summary = fmt.Sprintf(
			"push to %s: %s (%s) by %s",
			refName,
			first(nestedString(body, "head_commit", "message"), 70),
			shortSHA(stringValue(body["after"])),
			nestedString(body, "pusher", "name"),
		)
	case "workflow_run":
		summary = fmt.Sprintf(
			"workflow %s %s run %s %s",
			nestedString(body, "workflow_run", "name"),
			nestedString(body, "workflow_run", "head_branch"),
			nestedNumberString(body, "workflow_run", "id"),
			githubCIStatus(body, "workflow_run"),
		)
	case "check_run":
		runID, _, ok := githubActionsJob(event, body)
		if !ok {
			summary = fmt.Sprintf("%s %s", event, action)
			break
		}
		summary = fmt.Sprintf("job %s run %s %s", first(nestedString(body, "check_run", "name"), 90), runID, githubCIStatus(body, "check_run"))
	case GitHubAuthorityKindRepository, GitHubAuthorityKindInstallation, GitHubAuthorityKindInstallationRepositories, GitHubAuthorityKindAuthorization:
		summary = githubAuthoritySummary(event, repository, action, body)
	default:
		summary = fmt.Sprintf("%s %s", event, action)
	}
	return OneLineSummary(summary)
}

func githubPayload(event string, body map[string]any) string {
	repo := nestedString(body, "repository", "full_name")
	if repo == "" {
		owner, name := githubRepo(body)
		if owner != "unknown" && name != "unknown" {
			repo = owner + "/" + name
		}
	}
	action := stringValue(body["action"])
	number := githubNumber(event, body)

	var data map[string]string
	switch event {
	case "issue_comment":
		commentBody := nestedString(body, "comment", "body")
		data = map[string]string{
			"kind":        "comment",
			"action":      action,
			"repo":        repo,
			"number":      number,
			"title":       nestedString(body, "issue", "title"),
			"parent_kind": githubParentKind(event, body),
			"author":      nestedString(body, "comment", "user", "login"),
			"url":         nestedString(body, "comment", "html_url"),
		}
		markLegionFooter(data, commentBody)
		if action == "edited" {
			data["body_changed"] = "true"
		} else {
			addCappedCommentBody(data, commentBody)
		}
	case "pull_request_review_comment":
		commentBody := nestedString(body, "comment", "body")
		data = map[string]string{
			"kind":        "comment",
			"action":      action,
			"repo":        repo,
			"number":      number,
			"title":       nestedString(body, "pull_request", "title"),
			"parent_kind": githubParentKind(event, body),
			"author":      nestedString(body, "comment", "user", "login"),
			"url":         nestedString(body, "comment", "html_url"),
			"path":        nestedString(body, "comment", "path"),
			"head_sha":    nestedString(body, "pull_request", "head", "sha"),
		}
		line := nestedNumberString(body, "comment", "line")
		if line == "" {
			line = nestedNumberString(body, "comment", "original_line")
		}
		data["line"] = line
		markLegionFooter(data, commentBody)
		if action == "edited" {
			data["body_changed"] = "true"
		} else {
			addCappedCommentBody(data, commentBody)
		}
	case "pull_request_review":
		reviewBody := nestedString(body, "review", "body")
		data = map[string]string{
			"kind":         "review",
			"action":       action,
			"repo":         repo,
			"number":       number,
			"title":        nestedString(body, "pull_request", "title"),
			"parent_kind":  "pr",
			"author":       nestedString(body, "review", "user", "login"),
			"url":          nestedString(body, "review", "html_url"),
			"state":        nestedString(body, "review", "state"),
			"review_id":    GithubPRNumber(nested(body, "review", "id")),
			"submitted_at": nestedString(body, "review", "submitted_at"),
			"commit_id":    nestedString(body, "review", "commit_id"),
			"head_sha":     nestedString(body, "pull_request", "head", "sha"),
		}
		if node := nestedString(body, "review", "node_id"); node != "" {
			data["review_node_id"] = node
		}
		if node := nestedString(body, "review", "user", "node_id"); node != "" {
			data["review_author_node_id"] = node
		}
		markLegionFooter(data, reviewBody)
		addCappedBody(data, reviewBody, maxEnvelopeBodyRunes)
	case "status":
		sha, name, state := stringValue(body["sha"]), stringValue(body["context"]), stringValue(body["state"])
		if sha == "" || name == "" || state == "" {
			return ""
		}
		data = map[string]string{"kind": "readiness_status", "repo": repo, "sha": sha,
			"context": name, "state": state, "created_at": stringValue(body["created_at"])}
	case "pull_request":
		data = map[string]string{
			"kind":             "pr",
			"action":           action,
			"repo":             repo,
			"number":           number,
			"title":            nestedString(body, "pull_request", "title"),
			"author":           nestedString(body, "pull_request", "user", "login"),
			"url":              nestedString(body, "pull_request", "html_url"),
			"head_sha":         nestedString(body, "pull_request", "head", "sha"),
			"before":           stringValue(body["before"]),
			"sender":           nestedString(body, "sender", "login"),
			"head_ref":         nestedString(body, "pull_request", "head", "ref"),
			"head_repo":        nestedString(body, "pull_request", "head", "repo", "full_name"),
			"base_ref":         nestedString(body, "pull_request", "base", "ref"),
			"base_sha":         nestedString(body, "pull_request", "base", "sha"),
			"state":            nestedString(body, "pull_request", "state"),
			"draft":            strconv.FormatBool(boolValue(nested(body, "pull_request", "draft"))),
			"stack_read":       "true",
			"merged":           strconv.FormatBool(boolValue(nested(body, "pull_request", "merged"))),
			"merge_commit_sha": nestedString(body, "pull_request", "merge_commit_sha"),
			"merged_at":        nestedString(body, "pull_request", "merged_at"),
			"merged_by":        nestedString(body, "pull_request", "merged_by", "login"),
			"updated_at":       nestedString(body, "pull_request", "updated_at"),
			"reason":           stringValue(body["reason"]),
		}
		if repositoryID := githubAuthorityID(nested(body, "pull_request", "base", "repo", "id")); repositoryID != "" {
			data["pull_repository_id"] = repositoryID
		}
		if pullID := githubAuthorityID(nested(body, "pull_request", "id")); pullID != "" {
			data["pull_request_id"] = pullID
		}
		addPullRequestBody(data, repo, nestedString(body, "pull_request", "body"))
		if head := mapValue(nested(body, "pull_request", "head")); head != nil {
			if repository, present := head["repo"]; present && repository == nil {
				data["head_repo_deleted"] = "true"
			}
		}
		if _, ok := nested(body, "pull_request", "stack").(map[string]any); ok {
			data["stack_number"] = nestedNumberString(body, "pull_request", "stack", "number")
			data["stack_base_ref"] = nestedString(body, "pull_request", "stack", "base", "ref")
			data["stack_position"] = nestedNumberString(body, "pull_request", "stack", "position")
			data["stack_size"] = nestedNumberString(body, "pull_request", "stack", "size")
		}
	case "merge_group":
		if action != "checks_requested" && action != "destroyed" {
			return ""
		}
		data = map[string]string{
			"kind":     "merge_group",
			"action":   action,
			"repo":     repo,
			"head_sha": nestedString(body, "merge_group", "head_sha"),
			"head_ref": nestedString(body, "merge_group", "head_ref"),
			"base_sha": nestedString(body, "merge_group", "base_sha"),
			"base_ref": nestedString(body, "merge_group", "base_ref"),
			"reason":   nestedString(body, "reason"),
		}
	case "issues":
		issueBody := nestedString(body, "issue", "body")
		data = map[string]string{
			"kind":   "issue",
			"action": action,
			"repo":   repo,
			"number": number,
			"title":  nestedString(body, "issue", "title"),
			"author": nestedString(body, "issue", "user", "login"),
			"url":    nestedString(body, "issue", "html_url"),
		}
		addCappedBody(data, issueBody, maxEnvelopeTextRunes)
	case "sub_issues":
		data = map[string]string{
			"kind":             "sub_issue",
			"action":           action,
			"repo":             repo,
			"number":           number,
			"parent_number":    GithubPRNumber(nested(body, "parent_issue", "number")),
			"parent_title":     nestedString(body, "parent_issue", "title"),
			"parent_url":       nestedString(body, "parent_issue", "html_url"),
			"parent_repo":      cmp.Or(nestedString(body, "parent_issue_repo", "full_name"), repo),
			"sub_issue_number": GithubPRNumber(nested(body, "sub_issue", "number")),
			"sub_issue_title":  nestedString(body, "sub_issue", "title"),
			"sub_issue_url":    nestedString(body, "sub_issue", "html_url"),
			"sub_issue_repo":   cmp.Or(nestedString(body, "sub_issue_repo", "full_name"), repo),
			"sender":           nestedString(body, "sender", "login"),
		}
	case "push":
		data = map[string]string{
			"kind":         "push",
			"repo":         repo,
			"ref":          stringValue(body["ref"]),
			"after":        stringValue(body["after"]),
			"before":       stringValue(body["before"]),
			"pusher":       nestedString(body, "pusher", "name"),
			"sender":       nestedString(body, "sender", "login"),
			"head_subject": FirstNonEmptyLine(nestedString(body, "head_commit", "message")),
			"commit_count": strconv.Itoa(len(sliceValue(body["commits"]))),
			"compare_url":  stringValue(body["compare"]),
			"pushed_at":    githubTime(nested(body, "repository", "pushed_at")),
		}
		if forced, ok := body[GithubPushForcedField].(bool); ok {
			data[GithubPushForcedField] = strconv.FormatBool(forced)
		}
	case "workflow_run":
		headBranch := nestedString(body, "workflow_run", "head_branch")
		data = map[string]string{
			"kind":           "workflow",
			"action":         action,
			"repo":           repo,
			"workflow":       nestedString(body, "workflow_run", "name"),
			"path":           nestedString(body, "workflow_run", "path"),
			"branch":         headBranch,
			"head_branch":    headBranch,
			"status":         nestedString(body, "workflow_run", "status"),
			"conclusion":     nestedString(body, "workflow_run", "conclusion"),
			"event":          nestedString(body, "workflow_run", "event"),
			"run_id":         nestedNumberString(body, "workflow_run", "id"),
			"run_attempt":    nestedNumberString(body, "workflow_run", "run_attempt"),
			"head_sha":       nestedString(body, "workflow_run", "head_sha"),
			"pr_numbers":     githubWorkflowPullRequestNumbers(body),
			"run_started_at": nestedString(body, "workflow_run", "run_started_at"),
			"updated_at":     nestedString(body, "workflow_run", "updated_at"),
			"url":            nestedString(body, "workflow_run", "html_url"),
			"display_title":  nestedString(body, "workflow_run", "display_title"),
		}
	case "check_run":
		runID, jobID, ok := githubActionsJob(event, body)
		if !ok {
			return ""
		}
		data = map[string]string{
			"kind":         githubJobKind,
			"repo":         repo,
			"run_id":       runID,
			"job_id":       jobID,
			"name":         nestedString(body, "check_run", "name"),
			"status":       nestedString(body, "check_run", "status"),
			"conclusion":   nestedString(body, "check_run", "conclusion"),
			"started_at":   nestedString(body, "check_run", "started_at"),
			"completed_at": nestedString(body, "check_run", "completed_at"),
			"head_sha":     nestedString(body, "check_run", "head_sha"),
			"url":          nestedString(body, "check_run", "html_url"),
		}
	case GitHubAuthorityKindRepository, GitHubAuthorityKindInstallation, GitHubAuthorityKindInstallationRepositories, GitHubAuthorityKindAuthorization:
		if data = githubAuthorityPayload(event, repo, body); data == nil {
			return ""
		}
	default:
		return ""
	}
	data["repository_id"], data["repository_node_id"] = githubRepositoryIDs(body)
	return payloadJSON(data)
}

func githubRepositoryIDs(body map[string]any) (id, nodeID string) {
	return githubAuthorityID(nested(body, "repository", "id")), nestedString(body, "repository", "node_id")
}

func githubWorkflowPullRequestNumbers(body map[string]any) string {
	var numbers []string
	for _, pullRequest := range sliceValue(nested(body, "workflow_run", "pull_requests")) {
		number := nestedNumberString(mapValue(pullRequest), "number")
		if number != "" {
			numbers = append(numbers, number)
		}
	}
	return strings.Join(numbers, ",")
}

func addCappedBody(data map[string]string, body string, maxRunes int) {
	capped, truncated := capBody(body, maxRunes)
	data["body"] = capped
	if truncated {
		data["body_truncated"] = "true"
	}
}

var commentRelayKeyMarker = regexp.MustCompile(`\n\n<!-- legion-key: [0-9A-Za-z_-]{1,64} -->\z`)

func addCappedCommentBody(data map[string]string, body string) {
	addCappedBody(data, body, maxEnvelopeBodyRunes)
	if data["body_truncated"] != "true" {
		return
	}
	if marker := commentRelayKeyMarker.FindString(body); marker != "" {
		data["body"] = string([]rune(body)[:maxEnvelopeBodyRunes-utf8.RuneCountInString(marker)]) + marker
	}
}

func addPullRequestBody(data map[string]string, repo, body string) {
	addCappedBody(data, body, maxEnvelopeTextRunes)
	if data["body_truncated"] != "true" {
		return
	}
	if inputs := prtext.ReadBody(repo, body).Encode(); utf8.RuneCountInString(inputs) <= maxEnvelopeInputsRunes {
		data["body_inputs"] = inputs
	}
}

func markLegionFooter(data map[string]string, body string) {
	if strings.Contains(body, "<!-- legion:") {
		data["legion_footer"] = "true"
	}
}

func mentionEdge(body string, start int, end int) bool {
	if !mentionLeft(body, start) {
		return false
	}
	return mentionRight(body, end)
}

func mentionLeft(body string, idx int) bool {
	if idx == 0 {
		return true
	}
	return !mentionWord(rune(body[idx-1]))
}

func mentionRight(body string, idx int) bool {
	if idx >= len(body) {
		return true
	}
	return !mentionWord(rune(body[idx]))
}

func mentionWord(ch rune) bool {
	if ch >= 'a' && ch <= 'z' {
		return true
	}
	if ch >= '0' && ch <= '9' {
		return true
	}
	if ch == '_' {
		return true
	}
	if ch == '@' {
		return true
	}
	if ch == '.' {
		return true
	}
	return false
}

func slackKind(body map[string]any) string {
	event := mapValue(body["event"])
	if stringValue(event["type"]) == "app_mention" {
		return "mention"
	}
	return "message"
}

func slackSummary(body map[string]any, text string) string {
	event := mapValue(body["event"])
	message := slackMessage(event)
	subtype := stringValue(event["subtype"])
	channel := slackEventString(event, message, "channel")
	if channel == "" {
		channel = "unknown"
	}

	var summary string
	switch {
	case stringValue(event["type"]) == "app_mention":
		summary = fmt.Sprintf(
			"slack mention in %s from %s: %s",
			channel,
			slackEventString(event, message, "user"),
			first(text, 100),
		)
	case subtype == "":
		if thread := slackEventString(event, message, "thread_ts"); thread != "" {
			summary = fmt.Sprintf(
				"slack thread reply in %s from %s (thread %s): %s",
				channel,
				slackEventString(event, message, "user"),
				thread,
				first(text, 100),
			)
		} else {
			summary = fmt.Sprintf(
				"slack message in %s from %s: %s",
				channel,
				slackEventString(event, message, "user"),
				first(text, 100),
			)
		}
	case subtype == "bot_message":
		summary = fmt.Sprintf("slack bot message in %s from %s: %s", channel, slackBotName(event), first(text, 100))
	case subtype == "message_changed":
		summary = fmt.Sprintf(
			"slack message edited in %s by %s at %s: %s",
			channel,
			slackEventString(event, message, "user"),
			slackEventString(event, message, "ts"),
			first(text, 100),
		)
	case subtype == "message_deleted":
		summary = fmt.Sprintf("slack message deleted in %s: %s", channel, stringValue(event["deleted_ts"]))
	default:
		summary = fmt.Sprintf("slack %s message in %s: %s", subtype, channel, first(text, 100))
	}
	if suffix := slackFilesSuffix(slackEventSlice(event, message, "files")); suffix != "" {
		summary += suffix
	}
	return OneLineSummary(summary)
}

func slackPayload(body map[string]any, text string) string {
	event := mapValue(body["event"])
	message := slackMessage(event)
	subtype := stringValue(event["subtype"])
	data := map[string]string{"kind": slackKind(body)}
	data["event_type"] = stringValue(event["type"])
	data["subtype"] = subtype
	data["team_id"] = stringValue(body["team_id"])
	data["channel_id"] = slackEventString(event, message, "channel")
	data["channel_type"] = slackEventString(event, message, "channel_type")
	data["user_id"] = slackEventString(event, message, "user")
	data["bot_id"] = slackEventString(event, message, "bot_id")
	data["bot_name"] = slackBotName(event)
	data["ts"] = slackEventString(event, message, "ts")
	data["event_ts"] = stringValue(event["event_ts"])
	data["thread_ts"] = slackEventString(event, message, "thread_ts")
	if subtype == "thread_broadcast" {
		data["root_ts"] = nestedString(event, "root", "ts")
	}
	if text != "" {
		capped, truncated := capBody(text, maxEnvelopeTextRunes)
		data["text"] = capped
		if truncated {
			data["body_truncated"] = "true"
		}
	}
	if subtype == "message_changed" {
		data["edited_by"] = nestedString(message, "edited", "user")
	}
	if subtype == "message_deleted" {
		data["deleted_ts"] = stringValue(event["deleted_ts"])
	}
	files := slackEventSlice(event, message, "files")
	if len(files) > 0 {
		data["file_count"] = strconv.Itoa(len(files))
	}
	if attachments := slackEventSlice(event, message, "attachments"); len(attachments) > 0 {
		data["attachment_count"] = strconv.Itoa(len(attachments))
	}
	payload := make(map[string]any, len(data)+1)
	for key, value := range payloadStrings(data) {
		payload[key] = value
	}
	if listed := slackFiles(files); len(listed) > 0 {
		payload["files"] = listed
	}
	out, _ := json.Marshal(payload)
	return string(out)
}

func slackFiles(files []any) []map[string]string {
	var listed []map[string]string
	for _, file := range files {
		if len(listed) == 10 {
			break
		}
		fileData := mapValue(file)
		if fileData == nil {
			continue
		}
		entry := payloadStrings(map[string]string{
			"id":          stringValue(fileData["id"]),
			"name":        stringValue(fileData["name"]),
			"mimetype":    stringValue(fileData["mimetype"]),
			"url_private": stringValue(fileData["url_private"]),
		})
		if len(entry) > 0 {
			listed = append(listed, entry)
		}
	}
	return listed
}

func slackMessage(event map[string]any) map[string]any {
	if stringValue(event["subtype"]) == "message_changed" {
		if message := mapValue(event["message"]); message != nil {
			return message
		}
	}
	return event
}

func slackEventString(event, message map[string]any, key string) string {
	if value := stringValue(message[key]); value != "" {
		return value
	}
	return stringValue(event[key])
}

func slackBotName(event map[string]any) string {
	if username := stringValue(event["username"]); username != "" {
		return username
	}
	if name := nestedString(event, "bot_profile", "name"); name != "" {
		return name
	}
	return stringValue(event["bot_id"])
}

func slackEventSlice(event, message map[string]any, key string) []any {
	if items := sliceValue(message[key]); len(items) > 0 {
		return items
	}
	if stringValue(event["subtype"]) == "message_changed" {
		return sliceValue(event[key])
	}
	return nil
}

var slackDisplayFields = []string{
	"pretext", "author_name", "author_subname", "title", "text", "alt_text", "value", "footer",
}

const slackFallbackField = "fallback"

var slackOwnTextEntities = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">")

func slackDeliveredText(body map[string]any) string {
	event := mapValue(body["event"])
	if stringValue(event["subtype"]) == "message_deleted" {
		return ""
	}
	message := slackMessage(event)
	own := slackEventString(event, message, "text")
	var walk slackTextWalk
	if strings.TrimSpace(own) != "" {
		walk.own = slackOwnTextEntities.Replace(own)
	}
	walk.takeOwn(own)
	walk.walk(slackEventSlice(event, message, "blocks"))
	walk.walk(slackEventSlice(event, message, "attachments"))
	return walk.text
}

type slackTextWalk struct {
	text     string
	runes    int
	ownWords map[string]struct{}
	own      string
}

func (w *slackTextWalk) full() bool {
	return w.runes > maxEnvelopeTextRunes
}

func (w *slackTextWalk) take(piece string) {
	if w.full() || strings.TrimSpace(piece) == "" {
		return
	}
	if _, own := w.ownWords[piece]; own {
		return
	}
	if w.text == "" {
		w.text = piece
		w.runes = utf8.RuneCountInString(piece)
	} else {
		w.text += "\n" + piece
		w.runes += 1 + utf8.RuneCountInString(piece)
	}
}

func (w *slackTextWalk) takeOwn(own string) {
	w.take(own)
	if strings.TrimSpace(own) == "" {
		return
	}
	w.ownWords = map[string]struct{}{own: {}}
	for _, line := range strings.Split(own, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		w.ownWords[line] = struct{}{}
	}
}

func (w *slackTextWalk) walk(value any) {
	if w.full() {
		return
	}
	slackWalkPieces(value, w.own, func(piece string) bool {
		w.take(piece)
		return !w.full()
	})
}

func slackWalkPieces(value any, measure string, visit func(string) bool) bool {
	switch node := value.(type) {
	case map[string]any:
		if measure != "" && stringValue(node["type"]) == "rich_text" {
			if slackOwnWordsOnly(node, measure) {
				return true
			}
			measure = ""
		}
		if fallback, isString := node[slackFallbackField].(string); isString && strings.TrimSpace(fallback) != "" {
			return slackWalkFallback(node, fallback, measure, visit)
		}
		return slackWalkObject(node, measure, visit)
	case []any:
		for _, item := range node {
			if !slackWalkPieces(item, measure, visit) {
				return false
			}
		}
	}
	return true
}

func slackWalkFallback(node map[string]any, fallback, measure string, visit func(string) bool) bool {
	said := false
	if !slackWalkObject(node, measure, func(piece string) bool {
		said = said || piece == fallback
		return visit(piece)
	}) {
		return false
	}
	return said || visit(fallback)
}

func slackWalkObject(node map[string]any, measure string, visit func(string) bool) bool {
	var yielded []string
	for _, key := range slackWalkKeys(node) {
		text, isString := node[key].(string)
		switch {
		case !isString:
			if !slackWalkPieces(node[key], measure, visit) {
				return false
			}
		case strings.TrimSpace(text) == "" || slices.Contains(yielded, text):
		default:
			yielded = append(yielded, text)
			if !visit(text) {
				return false
			}
		}
	}
	return true
}

func slackOwnWordsOnly(value any, own string) bool {
	ownWords := true
	slackWalkPieces(value, "", func(piece string) bool {
		ownWords = strings.Contains(own, piece)
		return ownWords
	})
	return ownWords
}

func slackWalkKeys(node map[string]any) []string {
	var keys []string
	for _, field := range slackDisplayFields {
		if _, has := node[field]; has {
			keys = append(keys, field)
		}
	}
	display := len(keys)
	for key, item := range node {
		if _, isString := item.(string); isString {
			continue
		}
		if slices.Contains(slackDisplayFields, key) {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys[display:])
	return keys
}

func slackFilesSuffix(files []any) string {
	if len(files) == 0 {
		return ""
	}
	file := mapValue(files[0])
	label := nestedString(file, "title")
	if label == "" {
		label = stringValue(file["filetype"])
	}
	return fmt.Sprintf(" (%d file(s): %s)", len(files), first(label, 80))
}

func payloadJSON(data map[string]string) string {
	out, _ := json.Marshal(payloadStrings(data))
	return string(out)
}

func payloadStrings(data map[string]string) map[string]string {
	for key, value := range data {
		if value == "" {
			delete(data, key)
			continue
		}
		limit := maxEnvelopeTextRunes
		switch key {
		case "body", "added_repositories":
			limit = maxEnvelopeBodyRunes
		case "body_inputs":
			limit = maxEnvelopeInputsRunes
		case "display_title":
			limit = maxEnvelopeDisplayTitleRunes
		}
		data[key] = truncateWithEllipsis(value, limit)
	}
	return data
}

func nested(body map[string]any, keys ...string) any {
	var cur any = body
	for _, key := range keys {
		item := mapValue(cur)
		if item == nil {
			return nil
		}
		cur = item[key]
	}
	return cur
}

func nestedString(body map[string]any, keys ...string) string {
	return stringValue(nested(body, keys...))
}

func mapValue(value any) map[string]any {
	item, _ := value.(map[string]any)
	return item
}

func sliceValue(value any) []any {
	items, _ := value.([]any)
	return items
}

func stringValue(value any) string {
	switch text := value.(type) {
	case string:
		return text
	default:
		return ""
	}
}

func githubTime(value any) string {
	switch t := value.(type) {
	case string:
		return t
	case float64:
		return time.Unix(int64(t), 0).UTC().Format(time.RFC3339)
	}
	return ""
}

func first(s string, maxRunes int) string {
	return truncateWithEllipsis(FirstNonEmptyLine(s), maxRunes)
}

// FirstNonEmptyLine is the first line of s that holds more than whitespace, without its leading
// spaces, tabs and carriage returns: the line OneLineSummary cuts, and the line Dispatch cuts
// where no reference crosses the cut (refs.FirstLine).
func FirstNonEmptyLine(s string) string { return native.FirstNonEmptyLine(s) }

// OneLineSummary returns the first non-empty message line, capped at 160 runes
// including its ellipsis. It is the common human-facing summary contract for
// normalized webhooks, listener API messages, and settled CI notifications.
func OneLineSummary(s string) string { return native.OneLineSummary(s) }

func truncateWithEllipsis(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes <= 0 {
		return "…"
	}
	return string([]rune(s)[:maxRunes]) + "…"
}

const maxEnvelopeTextRunes = 2048

const maxEnvelopeBodyRunes = 48 << 10

const maxEnvelopeInputsRunes = maxEnvelopeBodyRunes

const maxEnvelopeDisplayTitleRunes = 256

func capBody(s string, maxRunes int) (string, bool) {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s, false
	}
	return string(runes[:maxRunes]), true
}

func shortSHA(sha string) string {
	runes := []rune(sha)
	if len(runes) <= 7 {
		return sha
	}
	return string(runes[:7])
}

func boolValue(value any) bool {
	flag, _ := value.(bool)
	return flag
}
