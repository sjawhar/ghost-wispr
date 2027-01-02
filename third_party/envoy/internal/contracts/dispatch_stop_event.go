package contracts

import "slices"

// The cross-project stop notification. Dispatch writes it on the **recipient's own issue**, never
// on the stopped ancestor's, so the subject names a key of the receiving daemon's project and the
// event carries the recipient's own sequence as every issue event does. `By` and `BySeq` in the
// payload name the stopped issue and the sequence of the stopping event in **its** project, which
// is what makes a per-pair sequence fence possible at the receiver.
const (
	DispatchIssueStopped = "issue.stopped"

	DispatchStopByField    = "by"
	DispatchStopBySeqField = "by_seq"
	DispatchStopCauseField = "cause"
)

// The cause is the **originating** cause, never "ancestor": the receiving daemon chooses the
// status it records from it, so a reached descendant of an unlabelled root must not read as a
// backlog move.
const (
	DispatchStopCauseBacklog      = "backlog"
	DispatchStopCauseLabelRemoved = "label_removed"
	DispatchStopCauseCancelled    = "cancelled"
)

// DispatchStopCauses names every cause a stop notification may carry. A receiver refuses a payload
// whose cause is not one of them rather than guessing a status from it.
func DispatchStopCauses() []string {
	return []string{DispatchStopCauseBacklog, DispatchStopCauseLabelRemoved, DispatchStopCauseCancelled}
}

func IsDispatchStopCause(cause string) bool {
	return slices.Contains(DispatchStopCauses(), cause)
}
