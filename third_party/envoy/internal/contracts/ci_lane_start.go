package contracts

// GithubLaneStartCoverKind is the CI-lane kind of the backfill's answer that one of its reads, made
// after an activation of the lane (CILaneControl), covered a head that activation marked
// (INFRA-7179 spec v25): the head's check runs, suites and workflow runs, and its status list to the
// list's end within 10 pages. The backfill publishes it on the head's repair subject, reason
// RepairColdStart, after every other answer of that read is stored; its body is a LaneStartCover,
// and ObjectName and HeadSHA name the head's commit.
const GithubLaneStartCoverKind = "lane_start_cover"

// LaneStartCover is a lane_start_cover answer's body. Activation is the generation of the latest
// activation when the read began: the intake clears the marks of that activation and the earlier
// ones only, and only where the read's boundary is at or after that activation's position. Complete
// says the read covered the head whole: every list read to its end (the status list within 10
// pages), no page refused or failed. Components are the message ids (RepairMessageID) of every
// answer that read published for the head, in publish order: the intake clears the marks only once
// each is applied.
type LaneStartCover struct {
	Activation int64    `json:"activation"`
	Complete   bool     `json:"complete"`
	Components []string `json:"components"`
}
