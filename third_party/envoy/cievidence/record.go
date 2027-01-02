package cievidence

import (
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"
)

type Head struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	SHA   string `json:"sha"`
}

func (h Head) String() string { return h.Owner + "/" + h.Repo + "@" + h.SHA }

func (h Head) problem() string {
	for _, part := range []struct{ name, value string }{{"owner", h.Owner}, {"repository", h.Repo}, {"head SHA", h.SHA}} {
		if part.value == "" {
			return "its head names no " + part.name
		}
		for _, r := range part.value {
			if (r < 'a' || 'z' < r) && (r < 'A' || 'Z' < r) && (r < '0' || '9' < r) && r != '-' && r != '_' && r != '.' {
				return fmt.Sprintf("its head's %s %q holds %q, which no GitHub name holds", part.name, part.value, r)
			}
		}
	}
	return ""
}

type Record struct {
	Head      Head       `json:"head"`
	CheckRuns []CheckRun `json:"check_runs"`
	Statuses  []Status   `json:"statuses"`
}

type RunStatus string

const (
	RunQueued     RunStatus = "queued"
	RunInProgress RunStatus = "in_progress"
	RunCompleted  RunStatus = "completed"
	RunWaiting    RunStatus = "waiting"
	RunRequested  RunStatus = "requested"
	RunPending    RunStatus = "pending"
)

func (s RunStatus) rank() int {
	switch s {
	case RunInProgress:
		return 1
	case RunCompleted:
		return 2
	default:
		return 0
	}
}

func (s RunStatus) known() bool {
	switch s {
	case RunQueued, RunInProgress, RunCompleted, RunWaiting, RunRequested, RunPending:
		return true
	}
	return false
}

type CheckRun struct {
	ID            int64      `json:"id"`
	AppID         int64      `json:"app_id"`
	AppSlug       string     `json:"app_slug"`
	Name          string     `json:"name"`
	Status        RunStatus  `json:"status"`
	Conclusion    Conclusion `json:"conclusion,omitempty"`
	StartedAt     time.Time  `json:"started_at,omitzero"`
	CompletedAt   time.Time  `json:"completed_at,omitzero"`
	URL           string     `json:"url"`
	CheckSuiteID  int64      `json:"check_suite_id"`
	WorkflowEvent string     `json:"workflow_event,omitempty"`
	Output        Output     `json:"output"`
	Unresolved    bool       `json:"unresolved,omitempty"`
	Held          bool       `json:"held,omitempty"`
	Read          *ReadPoint `json:"read,omitempty"`
	Seq           uint64     `json:"seq,omitempty"`
	Epoch         int64      `json:"epoch,omitempty"`
}

func (run CheckRun) problem() string {
	switch {
	case run.ID <= 0:
		return fmt.Sprintf("a check run has the id %d", run.ID)
	case run.Held:
		return fmt.Sprintf("check run %d is held: the record lacks its fields", run.ID)
	case run.AppID <= 0:
		return fmt.Sprintf("check run %d has the App id %d", run.ID, run.AppID)
	case run.AppSlug == "":
		return fmt.Sprintf("check run %d names no App slug", run.ID)
	case run.Name == "":
		return fmt.Sprintf("check run %d has no name", run.ID)
	case !run.Status.known():
		return fmt.Sprintf("check run %d has the status %q, which GitHub does not give", run.ID, run.Status)
	case run.URL == "":
		return fmt.Sprintf("check run %d has no URL", run.ID)
	case run.CheckSuiteID <= 0:
		return fmt.Sprintf("check run %d has the check-suite id %d", run.ID, run.CheckSuiteID)
	case run.Output.runes() > OutputRunes:
		return fmt.Sprintf("check run %d's output title and summary hold %d characters, above %d", run.ID, run.Output.runes(), OutputRunes)
	case run.Read != nil && run.Read.ReadAt.IsZero():
		return fmt.Sprintf("check run %d is a read answer's with no read time", run.ID)
	}
	return ""
}

const OutputRunes = 2000

type Output struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

func (o Output) runes() int {
	return utf8.RuneCountInString(o.Title) + utf8.RuneCountInString(o.Summary)
}

func CutOutput(title, summary string) Output {
	title, left := headRunes(title, OutputRunes)
	summary, _ = headRunes(summary, left)
	return Output{Title: title, Summary: summary}
}

func headRunes(value string, limit int) (string, int) {
	count := 0
	for i := range value {
		if count == limit {
			value = value[:i]
			break
		}
		count++
	}
	if !utf8.ValidString(value) {
		value = string([]rune(value))
	}
	return value, limit - count
}

type StatusState string

const (
	StateError   StatusState = "error"
	StateFailure StatusState = "failure"
	StatePending StatusState = "pending"
	StateSuccess StatusState = "success"
)

func (s StatusState) known() bool {
	switch s {
	case StateError, StateFailure, StatePending, StateSuccess:
		return true
	}
	return false
}

type Status struct {
	ID           int64       `json:"id"`
	Context      string      `json:"context"`
	State        StatusState `json:"state"`
	CreatedAt    time.Time   `json:"created_at"`
	TargetURL    string      `json:"target_url"`
	Description  string      `json:"description"`
	CreatorLogin string      `json:"creator_login,omitempty"`
	CreatorID    int64       `json:"creator_id,omitempty"`
}

func (status Status) problem() string {
	switch {
	case status.Context == "":
		return "a commit status has no context"
	case status.ID <= 0:
		return fmt.Sprintf("the status of context %q has the id %d", status.Context, status.ID)
	case !status.State.known():
		return fmt.Sprintf("the status of context %q has the state %q, which GitHub does not give", status.Context, status.State)
	case status.CreatedAt.IsZero():
		return fmt.Sprintf("the status of context %q has no created_at", status.Context)
	case status.CreatorLogin == "" || status.CreatorID <= 0:
		return fmt.Sprintf("the status of context %q names no creator", status.Context)
	}
	return ""
}

func (r Record) problem() string {
	if reason := r.Head.problem(); reason != "" {
		return reason
	}
	ids := make(map[int64]bool, len(r.CheckRuns))
	for _, run := range r.CheckRuns {
		if reason := run.problem(); reason != "" {
			return reason
		}
		if ids[run.ID] {
			return fmt.Sprintf("check run %d is in the record twice", run.ID)
		}
		ids[run.ID] = true
	}
	contexts := make(map[string]bool, len(r.Statuses))
	for _, status := range r.Statuses {
		if reason := status.problem(); reason != "" {
			return reason
		}
		if contexts[status.Context] {
			return fmt.Sprintf("the context %q is in the record twice", status.Context)
		}
		contexts[status.Context] = true
	}
	return ""
}

type ReadPoint struct {
	Boundary      uint64    `json:"boundary"`
	BoundaryEpoch int64     `json:"boundary_epoch,omitempty"`
	ReadAt        time.Time `json:"read_at"`
}

type ReadAnswer struct {
	Head      Head       `json:"head"`
	Read      ReadPoint  `json:"read"`
	CheckRuns []CheckRun `json:"check_runs"`
	Statuses  []Status   `json:"statuses"`
}

func (a ReadAnswer) Runs() []CheckRun {
	runs := make([]CheckRun, len(a.CheckRuns))
	points := make([]ReadPoint, len(a.CheckRuns))
	for i, run := range a.CheckRuns {
		points[i] = a.Read
		run.Read = &points[i]
		runs[i] = run
	}
	return runs
}

type ReadRequest struct {
	Head    Head      `json:"head"`
	Reason  string    `json:"reason"`
	AskedAt time.Time `json:"asked_at"`
}

func EncodeReadRequest(request ReadRequest) ([]byte, error) {
	switch reason := request.Head.problem(); {
	case reason != "":
		return nil, fmt.Errorf("cievidence: a read request: %s", reason)
	case request.Reason == "":
		return nil, fmt.Errorf("cievidence: the read request of %s names no reason", request.Head)
	case request.AskedAt.IsZero():
		return nil, fmt.Errorf("cievidence: the read request of %s has no time", request.Head)
	}
	return json.Marshal(request)
}
