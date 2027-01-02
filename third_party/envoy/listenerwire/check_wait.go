package listenerwire

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// CheckWaitPath is the listener’s read of one pull request check settlement.
const CheckWaitPath = "/v1/github/checks/wait"

// CheckWaitCredentialExpired is the error code returned when the wait's Envoy credential expires.
const CheckWaitCredentialExpired = "credential_expired"

// CheckWaitMaxPayload bounds the JSON read by a waiting client.
const CheckWaitMaxPayload = 8 << 20

// CheckWait identifies the pull request head and bounds the wait.
type CheckWait struct {
	Repo     string
	PR       string
	SHA      string
	Timeout  time.Duration
	Deadline time.Time
}

var checkWaitRepo = regexp.MustCompile(`^[A-Za-z0-9-]{1,100}/[A-Za-z0-9_.-]{1,100}$`)
var checkWaitSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// Valid accepts an explicit repository, number, full object ID, and deadline.
func (w CheckWait) Valid() bool {
	number, err := strconv.ParseUint(w.PR, 10, 64)
	return checkWaitRepo.MatchString(w.Repo) && err == nil && number != 0 && strconv.FormatUint(number, 10) == w.PR &&
		checkWaitSHA.MatchString(w.SHA) && strings.Trim(w.SHA, "0") != "" && w.Timeout > 0 && w.Timeout <= 24*time.Hour
}

// Query renders the request parameters.
func (w CheckWait) Query() url.Values {
	query := url.Values{"repo": {w.Repo}, "pr": {w.PR}, "sha": {w.SHA}, "timeout": {w.Timeout.String()}}
	if !w.Deadline.IsZero() {
		query.Set("deadline", w.Deadline.Format(time.RFC3339Nano))
	}
	return query
}

// CheckWaitQuery reads the query parameters of a wait request.
func CheckWaitQuery(values url.Values) CheckWait {
	timeout, _ := time.ParseDuration(values.Get("timeout"))
	w := CheckWait{Repo: values.Get("repo"), PR: values.Get("pr"), SHA: strings.ToLower(values.Get("sha")), Timeout: timeout}
	if values.Has("deadline") {
		deadline, err := time.Parse(time.RFC3339Nano, values.Get("deadline"))
		if err != nil || deadline.IsZero() {
			w.Timeout = 0
		}
		w.Deadline = deadline
	}
	return w
}

// CheckWaitSettlement holds the fields needed to identify and order settlements.
type CheckWaitSettlement struct {
	Kind       string         `json:"kind"`
	Repo       string         `json:"repo"`
	Number     string         `json:"number"`
	SHA        string         `json:"sha"`
	Generation uint64         `json:"generation"`
	CheckRuns  []CheckWaitRun `json:"check_runs"`
	Running    checkWaitGroup `json:"running"`
	Queued     checkWaitGroup `json:"queued"`
	Cancelled  checkWaitGroup `json:"cancelled"`
}

// CheckWaitRun identifies a check run in a settlement.
type CheckWaitRun struct {
	Name string `json:"name"`
	ID   int64  `json:"id"`
}

type checkWaitGroup struct {
	Count int `json:"count"`
}

// Match checks the settlement’s identity and completion before it can end the wait.
func (w CheckWait) Match(payload []byte) (CheckWaitSettlement, bool) {
	var result CheckWaitSettlement
	ok := len(payload) <= CheckWaitMaxPayload && json.Unmarshal(payload, &result) == nil &&
		result.Kind == "checks" && strings.EqualFold(result.Repo, w.Repo) && result.Number == w.PR && strings.EqualFold(result.SHA, w.SHA) &&
		len(result.CheckRuns) > 0 && result.Running.Count == 0 && result.Queued.Count == 0 && result.Cancelled.Count >= 0
	return result, ok
}
