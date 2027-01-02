package contracts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const GithubCheckRun = "check_run"

const GithubCheckSuite = "check_suite"

// DispatchCIFilterSubjects are the filter subjects of Dispatch's durable dispatch-ci on the
// notification stream (bus.DispatchCIDurableConfig): its CI deliveries, receipts, and repair answers.
// Each call returns a fresh slice.
func DispatchCIFilterSubjects() []string {
	prefix := GithubTopicPrefix + "*.*." + GithubCIKind + "."
	filters := make([]string, 0, len(githubCICopyKinds)+2)
	for _, kind := range githubCICopyKinds {
		if kind.Recorded {
			filters = append(filters, prefix+kind.Event+".>")
		}
	}
	return append(filters, prefix+GithubCIRepair, GitHubCIReceiptFilter)
}

// CILaneKind reports whether an answer on the CI lane can be of this kind: a CI event that Dispatch
// reads, or the cover of a lane start.
func CILaneKind(kind string) bool {
	copied, _ := githubCICopyOf(kind)
	return kind == GithubLaneStartCoverKind || copied.Recorded
}

const CIRepairSource = "dispatch-repair"

const BuildTargetReportsKind = "build_target_reports"

const (
	BuildTargetReportChunkBytes = 32 << 10
	MaxBuildTargetReportChunks  = (1 << 30) / BuildTargetReportChunkBytes
)

// BuildTargetReportChunk is a byte range of the JSON batch from one accepted staging run.
type BuildTargetReportChunk struct {
	Run    string `json:"run"`
	Digest string `json:"digest"`
	Index  int    `json:"index"`
	Count  int    `json:"count"`
	Data   []byte `json:"data"`
}

// MessageID identifies a segment even when it is published again after a restart.
func (c BuildTargetReportChunk) MessageID(repo string) string {
	return fmt.Sprintf("build-target-reports:%s:%s:%s:%d", repo, c.Run, c.Digest, c.Index)
}

const (
	RepairOverdue     = "overdue"
	RepairBodyOmitted = "body_omitted"
	RepairUnresolved  = "unresolved"
	RepairSuiteShort  = "suite_short"
	RepairReadFailed  = "read_failed"
	RepairColdStart   = "cold_start"
	RepairReplay      = "replay"
)

const (
	RepairPhaseObject = "object"
	RepairPhaseToken  = "token"
)

const (
	ListingChanged    = "changed"
	ListingNothingNew = "nothing_new"
	ListingFailed     = "failed"
)

type Cut struct {
	Path  string `json:"path"`
	Bytes int    `json:"bytes"`
}

type ReplayOf struct {
	PublishedAt time.Time `json:"published_at"`
	StreamEpoch int64     `json:"stream_epoch"`
	StreamSeq   uint64    `json:"stream_seq"`
}

type RepairInput struct {
	Kind              string
	Repo              string
	ObjectID          int64
	ObjectName        string
	Attempt           int
	Need              string
	HeadSHA           string
	Reason            string
	Boundary          uint64
	BoundaryEpoch     int64
	ReadAt            time.Time
	Status            int
	Phase             string
	TooLarge          bool
	ListingLast       bool
	ListingResult     string
	Delivery          string
	Cut               []Cut
	BackfillStartedAt time.Time
	Body              json.RawMessage
	EventID           string
	TraceID           string
}

type CIRepair struct {
	Repair        bool            `json:"repair"`
	Kind          string          `json:"kind"`
	Repo          string          `json:"repo"`
	ObjectID      int64           `json:"object_id"`
	ObjectName    string          `json:"object_name"`
	Attempt       int             `json:"attempt"`
	Need          string          `json:"need"`
	HeadSHA       string          `json:"head_sha"`
	Reason        string          `json:"reason"`
	Boundary      uint64          `json:"boundary"`
	BoundaryEpoch int64           `json:"boundary_epoch"`
	ReadAt        time.Time       `json:"read_at"`
	Status        int             `json:"status"`
	Phase         string          `json:"phase"`
	TooLarge      bool            `json:"too_large"`
	ListingLast   bool            `json:"listing_last"`
	ListingResult string          `json:"listing_result"`
	Delivery      string          `json:"delivery"`
	Cut           []Cut           `json:"cut"`
	ReplayOf      *ReplayOf       `json:"replay_of"`
	Body          json.RawMessage `json:"body"`
}

func (r CIRepair) IsRead() bool { return r.Reason != RepairReplay }

type repairRead struct {
	Repair        bool            `json:"repair"`
	Kind          string          `json:"kind"`
	Repo          string          `json:"repo"`
	ObjectID      int64           `json:"object_id"`
	ObjectName    string          `json:"object_name"`
	Attempt       int             `json:"attempt"`
	Need          string          `json:"need"`
	HeadSHA       string          `json:"head_sha"`
	Reason        string          `json:"reason"`
	Boundary      uint64          `json:"boundary"`
	BoundaryEpoch int64           `json:"boundary_epoch"`
	ReadAt        time.Time       `json:"read_at"`
	Status        int             `json:"status"`
	Phase         string          `json:"phase"`
	TooLarge      bool            `json:"too_large"`
	ListingLast   bool            `json:"listing_last"`
	ListingResult string          `json:"listing_result,omitempty"`
	Delivery      string          `json:"delivery,omitempty"`
	Cut           []Cut           `json:"cut,omitempty"`
	Body          json.RawMessage `json:"body,omitempty"`
}

func GithubCIRepairEnvelope(in RepairInput) Envelope {
	owner, repo, _ := strings.Cut(in.Repo, "/")
	id := RepairMessageID(in)
	read := repairRead{
		Repair: true, Kind: in.Kind, Repo: in.Repo, ObjectID: in.ObjectID, ObjectName: in.ObjectName,
		Attempt: in.Attempt, Need: in.Need, HeadSHA: in.HeadSHA, Reason: in.Reason, Boundary: in.Boundary,
		BoundaryEpoch: in.BoundaryEpoch, ReadAt: in.ReadAt.UTC(), Status: in.Status, Phase: in.Phase,
		TooLarge: in.TooLarge, ListingLast: in.ListingLast,
	}
	if in.ListingLast {
		read.ListingResult = in.ListingResult
	}
	if in.Reason == RepairBodyOmitted {
		read.Delivery, read.Cut = in.Delivery, in.Cut
	}
	if in.Reason != RepairReadFailed && !in.TooLarge && in.Phase != RepairPhaseToken {
		read.Body = rawObject(in.Body)
	}
	payload, _ := json.Marshal(read)
	object := in.ObjectName
	if object == "" {
		object = fmt.Sprint(in.ObjectID)
	}
	summary := fmt.Sprintf("repair %s %s %s %s status %d", in.Kind, in.Repo, object, in.Reason, in.Status)
	if in.Attempt > 0 {
		summary += fmt.Sprintf(" attempt %d", in.Attempt)
	}
	return Envelope{
		EventID:        in.EventID,
		Source:         CIRepairSource,
		SourceEventID:  id,
		Topic:          GithubCIRepairSubject(owner, repo),
		DedupeKey:      id,
		IssuedAt:       NowMillis(),
		PayloadSummary: OneLineSummary(summary),
		Payload:        string(payload),
		TraceID:        in.TraceID,
	}
}

func rawObject(body json.RawMessage) json.RawMessage {
	if len(body) == 0 {
		return nil
	}
	return body
}

// RepairMessageID is the message id of a repair message (D19). A read's is
// repair:<kind>:<owner/repo>:<object>:<read_at in nanoseconds>. The object is the ID,
// <id>/<attempt> for a named workflow attempt, or <sha>:<context digest> for a status.
// Republishing an answer keeps its ID; distinct objects in the same pass have distinct IDs.
// The backfill's ID is
// backfill:<kind>:<owner/repo>:<object>:<first 16 hex digits of the SHA-256 of the answer>:<the run's
// start in nanoseconds>, its object the id, <id>/<attempt> where the answer was read at one, since a
// suite's newest runs come again under it with the same body, for a status <sha>:<context digest>,
// and for a lane_start_cover the head's sha.
func RepairMessageID(in RepairInput) string {
	object := fmt.Sprint(in.ObjectID)
	switch in.Kind {
	case GithubStatusKind:
		object = in.HeadSHA + ":" + digest16([]byte(in.ObjectName))
	case GithubLaneStartCoverKind:
		object = in.HeadSHA
	}
	switch in.Reason {
	case RepairColdStart:
		if in.Attempt > 0 {
			object = fmt.Sprintf("%d/%d", in.ObjectID, in.Attempt)
		}
		return fmt.Sprintf("backfill:%s:%s:%s:%s:%d", in.Kind, in.Repo, object, digest16(in.Body), in.BackfillStartedAt.UnixNano())
	default:
		if in.Kind == GithubWorkflowRun && in.Attempt > 0 {
			object = fmt.Sprintf("%d/%d", in.ObjectID, in.Attempt)
		}
		return fmt.Sprintf("repair:%s:%s:%s:%d", in.Kind, in.Repo, object, in.ReadAt.UnixNano())
	}
}

const GithubStatusKind = "status"

func digest16(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16]
}

var errNotRepair = errors.New("contracts: the payload is no CI-lane repair message")

func DecodeCIRepair(payload []byte) (CIRepair, error) {
	var r CIRepair
	if err := json.Unmarshal(payload, &r); err != nil {
		return CIRepair{}, fmt.Errorf("%w: %w", errNotRepair, DecodeFault(err))
	}
	switch {
	case !r.Repair:
		return CIRepair{}, fmt.Errorf("%w: it is not marked as one", errNotRepair)
	case r.Kind == "":
		return CIRepair{}, fmt.Errorf("%w: it names no kind", errNotRepair)
	case !strings.Contains(r.Repo, "/"):
		return CIRepair{}, fmt.Errorf("%w: its repo names no owner", errNotRepair)
	}
	switch r.Reason {
	case RepairOverdue, RepairBodyOmitted, RepairUnresolved, RepairSuiteShort, RepairReadFailed, RepairColdStart:
	case RepairReplay:
		if r.Delivery == "" || r.ReplayOf == nil {
			return CIRepair{}, fmt.Errorf("%w: a replay names no delivery or parked message", errNotRepair)
		}
	default:
		return CIRepair{}, fmt.Errorf("%w: it was read for no reason a repair has", errNotRepair)
	}
	if len(r.Body) > 0 && string(r.Body) == "null" {
		r.Body = nil
	}
	return r, nil
}
