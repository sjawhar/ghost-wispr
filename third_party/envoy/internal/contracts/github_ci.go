package contracts

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sjawhar/envoy/cievidence"
)

const GitHubCIReceiptKind = "receipt"

const GitHubCIReceiptTTL = 72 * time.Hour

// GitHubCIReceiptFilter is the exact receipt subject filter for the Dispatch CI consumer.
const GitHubCIReceiptFilter = GithubTopicPrefix + "*.*." + GithubCIKind + "." + GitHubCIReceiptKind

func IsGitHubCIReceiptSubject(subject string) bool {
	if rest, ok := strings.CutPrefix(subject, cievidence.ReceiptsSubjectPrefix); ok {
		return strings.Count(rest, ".") == 3
	}
	rest, ok := strings.CutPrefix(subject, GithubTopicPrefix)
	if !ok {
		return false
	}
	owner, rest, _ := strings.Cut(rest, ".")
	repo, suffix, _ := strings.Cut(rest, ".")
	return owner != "" && repo != "" && suffix == GithubCIKind+"."+GitHubCIReceiptKind
}

type GitHubCIReceiptRepository struct {
	FullName string `json:"full_name"`
	ID       uint64 `json:"id,omitempty"`
}

// GitHubCIReceipt names a raw copy without retaining the signed body past that copy's expiry.
// The broker's receipt timestamp bounds the raw store time from above.
type GitHubCIReceipt struct {
	Repository   GitHubCIReceiptRepository `json:"repository"`
	HeadSHA      string                    `json:"head_sha"`
	Kind         string                    `json:"kind"`
	ObjectID     uint64                    `json:"object_id,omitempty"`
	Context      string                    `json:"context,omitempty"`
	Attempt      uint64                    `json:"attempt,omitempty"`
	DeliveryGUID string                    `json:"-"`
	RawStream    string                    `json:"raw_stream,omitempty"`
	RawSequence  uint64                    `json:"raw_sequence"`
	RawEpoch     int64                     `json:"raw_epoch,omitempty"` // Broker Created in Unix microseconds.
	// ReceiptSequence is set in a copy's reference alone. It is where the notification stream holds the copy's receipt.
	ReceiptSequence uint64 `json:"receipt_sequence,omitempty"`
}

func GitHubCIReceiptDedupeKey(delivery string) string { return "ci-receipt." + delivery }

// GitHubCIReceiptFor names the object of the signed delivery whose raw copy the stream acknowledged.
func GitHubCIReceiptFor(input GithubEnvelopeInput, rawSequence uint64) (Envelope, error) {
	return githubCIReceiptFor(input, "", rawSequence, 0)
}

func GitHubCIReceiptForCopy(input GithubEnvelopeInput, rawSequence uint64, rawEpoch int64) (Envelope, error) {
	if rawEpoch <= 0 {
		return Envelope{}, fmt.Errorf("GitHub CI copy receipt must name a positive stream epoch")
	}
	return githubCIReceiptFor(input, cievidence.CopiesStream, rawSequence, rawEpoch)
}

func GitHubCIReceiptForDispatch(copy, receipt Envelope) Envelope {
	receipt.Topic = cievidence.ReceiptsSubjectPrefix + strings.TrimPrefix(copy.Topic, cievidence.CopiesSubjectPrefix)
	return receipt
}

func githubCIReceiptFor(input GithubEnvelopeInput, rawStream string, rawSequence uint64, rawEpoch int64) (Envelope, error) {
	id, context, attempt, head := githubCIObject(input.Event, input.Body)
	switch input.Event {
	case "status":
		id = ""
	case "pull_request":
		id = nestedNumberString(input.Body, "pull_request", "number")
		if id == "" {
			id = nestedNumberString(input.Body, "number")
		}
	}
	owner, repo := githubRepo(input.Body)
	fullName := nestedString(input.Body, "repository", "full_name")
	if fullName == "" {
		login := nestedString(input.Body, "repository", "owner", "login")
		name := nestedString(input.Body, "repository", "name")
		if login != "" && name != "" {
			fullName = login + "/" + name
		}
	}
	objectID, _ := strconv.ParseUint(id, 10, 64)
	runAttempt, _ := strconv.ParseUint(attempt, 10, 64)
	repoID, _ := strconv.ParseUint(nestedNumberString(input.Body, "repository", "id"), 10, 64)
	receipt := GitHubCIReceipt{
		Repository: GitHubCIReceiptRepository{FullName: fullName, ID: repoID},
		HeadSHA:    head, Kind: input.Event, ObjectID: objectID, Context: context, Attempt: runAttempt,
		DeliveryGUID: input.Delivery, RawStream: rawStream, RawSequence: rawSequence, RawEpoch: rawEpoch,
	}
	topic := githubCIReceiptSubject(owner, repo)
	if err := receipt.validate(topic); err != nil {
		return Envelope{}, err
	}
	payload, err := json.Marshal(receipt)
	if err != nil {
		return Envelope{}, err
	}
	item := githubCIEnvelope(input, topic, "CI receipt")
	item.DedupeKey = GitHubCIReceiptDedupeKey(input.Delivery)
	item.Source = "envoy"
	item.Payload = string(payload)
	return item, nil
}

// DecodeGitHubCIReceipt takes the delivery GUID from the envelope instead of repeating it in the
// payload. A consumer must still check its repository grant.
func DecodeGitHubCIReceipt(subject string, envelope Envelope) (GitHubCIReceipt, error) {
	var receipt GitHubCIReceipt
	if !IsGitHubCIReceiptSubject(subject) || envelope.Topic != subject || envelope.Source != "envoy" ||
		envelope.DedupeKey != GitHubCIReceiptDedupeKey(envelope.SourceEventID) {
		return receipt, fmt.Errorf("invalid GitHub CI receipt envelope on %q", subject)
	}
	if err := json.Unmarshal([]byte(envelope.Payload), &receipt); err != nil {
		return GitHubCIReceipt{}, err
	}
	receipt.DeliveryGUID = envelope.SourceEventID
	if err := receipt.validate(subject); err != nil {
		return GitHubCIReceipt{}, err
	}
	return receipt, nil
}

func githubCIReceiptSubject(owner, repo string) string {
	return GithubSubject(owner, repo, GithubCIKind+"."+GitHubCIReceiptKind)
}

func (r GitHubCIReceipt) validate(subject string) error {
	owner, repo, split := strings.Cut(r.Repository.FullName, "/")
	_, kind := githubCICopyOf(r.Kind)
	matchesTopic := strings.EqualFold(subject, githubCIReceiptSubject(owner, repo))
	if r.RawStream == cievidence.CopiesStream {
		matchesTopic = matchesTopic || IsGitHubCIReceiptSubject(subject) &&
			strings.HasPrefix(subject, cievidence.ReceiptsSubjectPrefix+SanitizeSubjectSegment(owner)+"."+SanitizeSubjectSegment(repo)+"."+r.Kind+".")
	}
	if !split || owner == "" || repo == "" || strings.Contains(repo, "/") || !matchesTopic {
		return fmt.Errorf("GitHub CI receipt does not name the subject's repository")
	}
	if !kind || !ValidCommitID(r.HeadSHA) || r.DeliveryGUID == "" || r.RawSequence == 0 {
		return fmt.Errorf("GitHub CI receipt lacks kind, head, delivery or raw sequence")
	}
	if r.RawStream != "" && r.RawStream != cievidence.CopiesStream {
		return fmt.Errorf("GitHub CI receipt names an unexpected copy stream %q", r.RawStream)
	}
	if r.RawEpoch < 0 || (r.RawEpoch != 0 && r.RawStream != cievidence.CopiesStream) ||
		(strings.HasPrefix(subject, cievidence.ReceiptsSubjectPrefix) && r.RawEpoch == 0) {
		return fmt.Errorf("invalid GitHub CI receipt copy stream epoch")
	}
	if r.Kind == GithubWorkflowRun && r.Attempt == 0 {
		return fmt.Errorf("GitHub CI workflow run receipt must name the exact attempt")
	}
	switch r.Kind {
	case "status":
		if r.Context == "" || r.ObjectID != 0 {
			return fmt.Errorf("GitHub CI status receipt must name a context")
		}
	case "merge_group":
	default:
		if r.ObjectID == 0 || r.Context != "" {
			return fmt.Errorf("GitHub CI receipt must name an object ID")
		}
	}
	return nil
}

// GithubWorkflowJob and GithubWorkflowRun are the GitHub events of an Actions job and of a run.
const (
	GithubWorkflowJob = "workflow_job"
	GithubWorkflowRun = "workflow_run"
)

// GitHubCICopyKind is a GitHub event the listener copies, and who reads its copies.
type GitHubCICopyKind struct {
	Event string
	// Actions are the actions copied, nil where every one is.
	Actions []string
	// Recorded is set where Dispatch's CI record applies the copy. Only the sessions that follow the copy's subject
	// read the others: Dispatch takes those events from their envelopes outside the CI kind.
	Recorded bool
}

// The recorded events come in the order of DispatchCIFilterSubjects.
var githubCICopyKinds = []GitHubCICopyKind{
	{Event: GithubWorkflowJob, Recorded: true},
	{Event: GithubWorkflowRun, Recorded: true},
	{Event: GithubCheckRun, Recorded: true},
	{Event: GithubCheckSuite, Recorded: true},
	{Event: GithubStatusKind, Recorded: true},
	{Event: "merge_group"},
	{Event: "pull_request", Actions: []string{"enqueued", "dequeued"}},
}

// GitHubCICopyKinds are the events the listener copies. Each call returns a fresh slice.
func GitHubCICopyKinds() []GitHubCICopyKind { return slices.Clone(githubCICopyKinds) }

func githubCICopyOf(event string) (GitHubCICopyKind, bool) {
	i := slices.IndexFunc(githubCICopyKinds, func(kind GitHubCICopyKind) bool { return kind.Event == event })
	if i < 0 {
		return GitHubCICopyKind{}, false
	}
	return githubCICopyKinds[i], true
}

// GitHubCICopyRecorded reports whether the listener copies event with token, its action or a status's state, and
// whether Dispatch's CI record applies that copy.
func GitHubCICopyRecorded(event, token string) (recorded, copied bool) {
	kind, ok := githubCICopyOf(event)
	if !ok || token == "" || kind.Actions != nil && !slices.Contains(kind.Actions, token) {
		return false, false
	}
	return kind.Recorded, true
}

// GithubCICopySubject is the subject of the copy of a delivery of event from owner/repo:
// GithubCIKind after the repository, then the event and token, each one subject token
// (SanitizeSubjectSegment). token is the delivery's action, or a status's state, since GitHub sends
// a status with no action.
func GithubCICopySubject(owner, repo, event, token string) string {
	return GithubSubject(owner, repo, GithubCIKind+"."+SanitizeSubjectSegment(event)+"."+SanitizeSubjectSegment(token))
}

// GitHubCICopyReference is what the notification stream holds for copy: the content of receipt, which the stream holds
// at receiptSequence, and that place. A reference with a receiptSequence of 0 names no place.
func GitHubCICopyReference(copy, receipt Envelope, receiptSequence uint64) (Envelope, error) {
	var named GitHubCIReceipt
	if err := json.Unmarshal([]byte(receipt.Payload), &named); err != nil {
		return Envelope{}, fmt.Errorf("read the receipt of a GitHub CI copy: %w", err)
	}
	named.ReceiptSequence = receiptSequence
	payload, err := json.Marshal(named)
	if err != nil {
		return Envelope{}, err
	}
	receipt.Topic = copy.Topic
	receipt.EventID = copy.EventID
	receipt.DedupeKey = copy.DedupeKey
	receipt.PayloadSummary = "CI copy reference"
	receipt.Payload = string(payload)
	return receipt, nil
}

func githubCICopySubjectParts(subject string) (owner, repo, delivery string, ok bool) {
	rest, ok := strings.CutPrefix(subject, GithubTopicPrefix)
	parts := strings.SplitN(rest, ".", 4)
	if !ok || len(parts) != 4 || parts[2] != GithubCIKind || !strings.Contains(parts[3], ".") {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[3], true
}

func GitHubCICopyReferenceStreamSubject(subject string) string {
	owner, repo, delivery, ok := githubCICopySubjectParts(subject)
	if !ok {
		return ""
	}
	return cievidence.CopiesSubjectPrefix + owner + "." + repo + "." + delivery
}

// GitHubCICopyReceiptSubject is where the notification stream holds the receipt of the copy whose
// reference is on subject. subject has the name that the reference gives its repository, since no
// receipt is stored under another one. A subject that is no copy's has none.
func GitHubCICopyReceiptSubject(subject string) string {
	owner, repo, _, ok := githubCICopySubjectParts(subject)
	if !ok {
		return ""
	}
	return githubCIReceiptSubject(owner, repo)
}

func DecodeGitHubCICopyReference(subject string, envelope Envelope) (GitHubCIReceipt, bool) {
	var reference GitHubCIReceipt
	if envelope.Source != "envoy" || envelope.Topic != subject || envelope.DedupeKey != GithubCICopyDedupeKey(envelope.SourceEventID) ||
		GitHubCICopyReferenceStreamSubject(subject) == "" || json.Unmarshal([]byte(envelope.Payload), &reference) != nil ||
		reference.RawStream != cievidence.CopiesStream {
		return GitHubCIReceipt{}, false
	}
	reference.DeliveryGUID = envelope.SourceEventID
	owner, repo, ok := strings.Cut(reference.Repository.FullName, "/")
	return reference, ok && strings.HasPrefix(subject, GithubRepositoryPrefix(owner, repo)+".") &&
		reference.validate(githubCIReceiptSubject(owner, repo)) == nil
}

const githubCIBodyNotStored = "no longer stored"

// GitHubCICopyWithoutBody is the copy that reference stands for, once its body is no longer stored.
// It has the copy's own source, event id, delivery and dedupe key, so a reader that has handled the
// copy whole knows it as the same message. Its payload is a GithubCIMarker of what named holds,
// with no BodyBytes. named gives a pull request by its number and a status by its context, so the
// ObjectID of both is left empty, and the summary has the number.
func GitHubCICopyWithoutBody(reference Envelope, named GitHubCIReceipt) Envelope {
	token := reference.Topic[strings.LastIndexByte(reference.Topic, '.')+1:]
	marker := GithubCIMarker{
		BodyOmitted:  githubCIBodyNotStored,
		Event:        named.Kind,
		Action:       token,
		Delivery:     named.DeliveryGUID,
		Repository:   named.Repository.FullName,
		RepositoryID: githubIDText(named.Repository.ID),
		ObjectID:     githubIDText(named.ObjectID),
		ObjectName:   named.Context,
		RunAttempt:   githubIDText(named.Attempt),
		HeadSHA:      named.HeadSHA,
	}
	object := marker.ObjectID
	switch named.Kind {
	case "status":
		object, marker.Action = first(named.Context, 90), ""
	case "pull_request":
		object, marker.ObjectID = "#"+marker.ObjectID, ""
	}
	payload, _ := json.Marshal(marker)
	reference.Source, reference.Payload = "github", string(payload)
	reference.PayloadSummary = OneLineSummary(fmt.Sprintf("%s %s %s: %s; body left out, %s", named.Kind, token, marker.Repository,
		strings.TrimSpace(object+" at "+named.HeadSHA), githubCIBodyNotStored))
	return reference
}

func githubIDText(id uint64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}

const GithubReadinessKind = "readiness"

// GithubBodyKind is the kind of the subject notifications.github.<owner>.<repo>.body, on which the
// listener publishes one copy of each pull request's, review's and push's envelope that carries
// GitHub's body (GithubEnvelopes), for the readers of the whole body. An issue, a comment and a
// sub-issue change carry their whole body on their own envelopes and have no copy. Like every
// named-only kind, no wildcard topic takes it.
const GithubBodyKind = "body"

// GithubPullRequestWorkflowKind is the kind of the subjects
// notifications.github.<owner>.<repo>.pr_workflow.<n>.<file>.<action>
// (GithubPullRequestWorkflowSubject), on which the listener publishes each workflow run that
// GitHub associates with pull request <n>, for at most the first two pull requests the run lists
// (GithubEnvelopes). Like every named-only kind, no wildcard topic takes it, so a topic on a pull
// request or on a whole repository does not receive these runs.
const GithubPullRequestWorkflowKind = "pr_workflow"

var githubKindsNamedOnly = []string{GithubCIKind, GithubEventStreamsKind, GithubReadinessKind, GithubBodyKind, GithubPullRequestWorkflowKind}

// GithubKindNamedOnly reports whether kind, a kind token of GitHub's lane, is one a subscriber gets
// only by naming it (githubKindsNamedOnly).
func GithubKindNamedOnly(kind string) bool {
	return slices.Contains(githubKindsNamedOnly, kind)
}

// IsGithubCIKindSubject identifies bodies that use the raw CI representation at the edge.
func IsGithubCIKindSubject(subject string) bool {
	kind, more, ok := githubKindToken(subject)
	return ok && more && kind == GithubCIKind
}

// IsGithubNamedOnlySubject reports whether subject belongs to a kind a subscriber
// receives only by naming it. The subject index uses this without allocating.
func IsGithubNamedOnlySubject(subject string) bool {
	kind, more, ok := githubKindToken(subject)
	return ok && (more || kind == GithubReadinessKind || kind == GithubBodyKind) && GithubKindNamedOnly(kind)
}

// IsGithubBodySubject reports whether subject is a repository's body subject,
// notifications.github.<owner>.<repo>.body.
func IsGithubBodySubject(subject string) bool {
	kind, more, ok := githubKindToken(subject)
	return ok && !more && kind == GithubBodyKind
}

// NamesGithubNamedOnlyKind reports whether a topic names a named-only kind (the CI, Event Streams,
// readiness, body or pull request workflow kind) literally instead of matching it through a
// wildcard.
func NamesGithubNamedOnlyKind(topic string) bool {
	kind, _, ok := githubKindToken(topic)
	return ok && GithubKindNamedOnly(kind)
}

func githubKindToken(subject string) (kind string, more, ok bool) {
	rest, ok := strings.CutPrefix(subject, GithubTopicPrefix)
	if !ok {
		return "", false, false
	}
	for range 2 {
		if _, rest, ok = strings.Cut(rest, "."); !ok {
			return "", false, false
		}
	}
	kind, _, more = strings.Cut(rest, ".")
	return kind, more, true
}

// GithubSessionTopics expands repository and kind wildcards without including kinds that
// sessions must name explicitly. A topic that names a kind keeps its spelling.
func GithubSessionTopics(topic string) []string {
	filters := githubWildcardFilters(topic, false)
	if len(filters) == 0 {
		return []string{topic}
	}
	return filters
}

// GithubNamedOnlyFromWildcard returns the named-only parts removed from a wildcard.
// The session consumer uses them to count messages it passes over when narrowing.
func GithubNamedOnlyFromWildcard(topic string) []string {
	return githubWildcardFilters(topic, true)
}

func githubWildcardFilters(topic string, namedOnly bool) []string {
	if !strings.HasPrefix(topic, GithubTopicPrefix) {
		return nil
	}
	tokens := strings.Split(topic, ".")
	full := slices.Index(tokens, ">")
	if full >= 2 && full <= 4 {
		prefix := tokens[:full]
		for len(prefix) < 4 {
			prefix = append(prefix, "*")
		}
		base := strings.Join(prefix, ".")
		if namedOnly {
			filters := make([]string, 0, 2*len(githubKindsNamedOnly))
			for _, kind := range githubKindsNamedOnly {
				filter := base + "." + kind
				filters = append(filters, filter, filter+".>")
			}
			return filters
		}
		return GithubFiltersWithoutNamedOnly(base)
	}
	if len(tokens) < 5 || tokens[4] != "*" {
		return nil
	}
	if namedOnly {
		filters := make([]string, 0, len(githubKindsNamedOnly))
		for _, kind := range githubKindsNamedOnly {
			tokens[4] = kind
			filters = append(filters, strings.Join(tokens, "."))
		}
		return filters
	}
	expanded := make([]string, 0, len(GithubTopicKinds))
	for _, kind := range GithubTopicKinds {
		if !GithubKindNamedOnly(kind) {
			tokens[4] = kind
			expanded = append(expanded, strings.Join(tokens, "."))
		}
	}
	return expanded
}

func githubCICopyToken(event string, body map[string]any) string {
	token := stringValue(body["action"])
	if event == GithubStatusKind {
		token = stringValue(body["state"])
	} else if _, ok := body[event].(map[string]any); !ok {
		return ""
	}
	if _, copied := GitHubCICopyRecorded(event, token); !copied {
		return ""
	}
	return token
}

// GithubCICopyDedupeKey distinguishes a raw CI copy from the normalized envelope of the same
// delivery, while redeliveries of the copy keep one key.
func GithubCICopyDedupeKey(delivery string) string {
	return "github-ci." + delivery
}

// GithubCICopy is the copy GitHub's lane carries of one delivery of a CI event, and whether the
// delivery has one (githubCICopyToken). Its payload is body: the listener stores the fields of the
// signed body that Dispatch reads (githubbody.ProjectCICopy), and Dispatch reads a whole body the
// same way. Its dedupe key distinguishes it from the normalized envelope of the same delivery.
func GithubCICopy(input GithubEnvelopeInput, body []byte) (Envelope, bool) {
	token := githubCICopyToken(input.Event, input.Body)
	if token == "" {
		return Envelope{}, false
	}
	owner, repo := githubRepo(input.Body)
	item := githubCIEnvelope(input, GithubCICopySubject(owner, repo, input.Event, token), githubCISummary(input.Event, token, input.Body))
	item.DedupeKey = GithubCICopyDedupeKey(input.Delivery)
	item.Payload = string(body)
	return item, true
}

// GithubCICopyMarker is the copy that stands for copied, a delivery's copy (GithubCICopy) the hub
// cannot take whole: on copied's subject and key, its payload a GithubCIMarker naming the delivery
// without its body.
func GithubCICopyMarker(copied Envelope, input GithubEnvelopeInput, bodyBytes int, reason string) Envelope {
	item := githubCIMarkerEnvelope(input, copied.Topic, githubCICopyToken(input.Event, input.Body), bodyBytes, reason)
	item.DedupeKey = copied.DedupeKey
	return item
}

// GithubCIMarker is the payload of a marker envelope (GithubCICopyMarker, GithubCIMarkerEnvelope,
// GitHubCICopyWithoutBody): the delivery it stands for, named without its body. BodyOmitted says why
// the body is left out; a reader that needs a fact of the body reads the named object from GitHub
// once. BodyBytes is left out where the body's size is not known. Action is GitHub's,
// which a status has none of. ObjectID, ObjectName and HeadSHA are the delivery's object's id, name
// and head commit (githubCIObject): a status's object is its context at its commit, which GitHub
// reads by that name, so ObjectName is the context; every other object is read by its id, and
// ObjectName is left out. RunAttempt is the attempt of the run, or of the job's run, that a
// workflow delivery belongs to: GitHub's read of a run answers its latest attempt, so a reader that
// keys a run by its repository, id and attempt reads the attempt here. CheckRun keeps the fields
// needed to place a check run whose body was omitted. RepositoryID and RepositoryNodeID are
// GitHub's ids of the repository, as every payload of a delivery carries them beside its
// owner/name (githubRepositoryIDs), each left out where GitHub sent none. GitHubCICopyWithoutBody
// knows only what the copy's reference names, so its marker never has a RepositoryNodeID or a
// CheckRun, and a pull request's has an empty ObjectID.
type GithubCIMarker struct {
	BodyOmitted      string         `json:"body_omitted"`
	BodyBytes        int            `json:"body_bytes,omitempty"`
	Event            string         `json:"event"`
	Action           string         `json:"action"`
	Delivery         string         `json:"delivery"`
	Repository       string         `json:"repository"`
	RepositoryID     string         `json:"repository_id,omitempty"`
	RepositoryNodeID string         `json:"repository_node_id,omitempty"`
	ObjectID         string         `json:"object_id"`
	ObjectName       string         `json:"object_name,omitempty"`
	RunAttempt       string         `json:"run_attempt"`
	HeadSHA          string         `json:"head_sha"`
	CheckRun         map[string]any `json:"check_run,omitempty"`
}

func githubCIMarkerEnvelope(input GithubEnvelopeInput, topic, token string, bodyBytes int, reason string) Envelope {
	owner, repo := githubRepo(input.Body)
	repositoryID, repositoryNodeID := githubRepositoryIDs(input.Body)
	objectID, objectName, runAttempt, headSHA := githubCIObject(input.Event, input.Body)
	marker := GithubCIMarker{
		BodyOmitted:      reason,
		BodyBytes:        bodyBytes,
		Event:            input.Event,
		Action:           stringValue(input.Body["action"]),
		Delivery:         input.Delivery,
		Repository:       owner + "/" + repo,
		RepositoryID:     repositoryID,
		RepositoryNodeID: repositoryNodeID,
		ObjectID:         objectID,
		ObjectName:       objectName,
		RunAttempt:       runAttempt,
		HeadSHA:          headSHA,
	}
	if input.Event == "check_run" {
		if run, ok := input.Body["check_run"].(map[string]any); ok {
			marker.CheckRun = map[string]any{
				"name": run["name"], "status": run["status"], "conclusion": run["conclusion"],
			}
			for _, field := range []string{"app", "check_suite"} {
				if object, ok := run[field].(map[string]any); ok {
					marker.CheckRun[field] = map[string]any{"id": object["id"]}
				}
			}
		}
	}
	payload, _ := json.Marshal(marker)
	item := githubCIEnvelope(input, topic, fmt.Sprintf("%s; body left out, %d bytes, %s", githubCISummary(input.Event, token, input.Body), bodyBytes, reason))
	item.Payload = string(payload)
	return item
}

func githubCIObject(event string, body map[string]any) (id, name, runAttempt, headSHA string) {
	switch event {
	case "status":
		return nestedNumberString(body, "id"), stringValue(body["context"]), "", stringValue(body["sha"])
	case "pull_request":
		return nestedNumberString(body, event, "id"), "", "", nestedString(body, event, "head", "sha")
	}
	return nestedNumberString(body, event, "id"), "", nestedNumberString(body, event, "run_attempt"), nestedString(body, event, "head_sha")
}

func githubCIEnvelope(input GithubEnvelopeInput, topic, summary string) Envelope {
	return Envelope{
		EventID:        input.EventID,
		Source:         "github",
		SourceEventID:  input.Delivery,
		Topic:          topic,
		DedupeKey:      "github." + input.Delivery,
		IssuedAt:       NowMillis(),
		PayloadSummary: OneLineSummary(summary),
		TraceID:        input.TraceID,
	}
}

func githubCISummary(event, token string, body map[string]any) string {
	owner, repo := githubRepo(body)
	switch event {
	case GithubWorkflowJob:
		return fmt.Sprintf("workflow_job %s %s/%s: %s run %s %s", token, owner, repo,
			first(nestedString(body, event, "name"), 90), nestedNumberString(body, event, "run_id"), githubCIStatus(body, event))
	case GithubWorkflowRun:
		return fmt.Sprintf("workflow_run %s %s/%s: %s run %s attempt %s %s %s", token, owner, repo,
			first(nestedString(body, event, "name"), 90), nestedNumberString(body, event, "id"),
			nestedNumberString(body, event, "run_attempt"), nestedString(body, event, "event"), githubCIStatus(body, event))
	case "check_run":
		return fmt.Sprintf("check_run %s %s/%s: %s check run %s %s", token, owner, repo,
			first(nestedString(body, event, "name"), 90), nestedNumberString(body, event, "id"), githubCIStatus(body, event))
	case "check_suite":
		return fmt.Sprintf("check_suite %s %s/%s: %s check suite %s %s app %s", token, owner, repo,
			first(nestedString(body, event, "head_branch"), 90), nestedNumberString(body, event, "id"),
			githubCIStatus(body, event), nestedString(body, event, "app", "slug"))
	case "status":
		return fmt.Sprintf("status %s %s/%s: %s at %s", token, owner, repo, first(stringValue(body["context"]), 90), stringValue(body["sha"]))
	case "merge_group":
		return fmt.Sprintf("merge_group %s %s/%s: %s", token, owner, repo, nestedString(body, event, "head_ref"))
	}
	return fmt.Sprintf("%s %s %s/%s: #%s", event, token, owner, repo, GithubPRNumber(body["number"]))
}

func githubCIStatus(body map[string]any, event string) string {
	status := nestedString(body, event, "status")
	if conclusion := nestedString(body, event, "conclusion"); conclusion != "" {
		status += "/" + conclusion
	}
	return status
}
