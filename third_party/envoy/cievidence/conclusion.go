package cievidence

type Conclusion string

const (
	ConclusionSuccess        Conclusion = "success"
	ConclusionFailure        Conclusion = "failure"
	ConclusionTimedOut       Conclusion = "timed_out"
	ConclusionStartupFailure Conclusion = "startup_failure"
	ConclusionActionRequired Conclusion = "action_required"
	ConclusionStale          Conclusion = "stale"
	ConclusionNeutral        Conclusion = "neutral"
	ConclusionSkipped        Conclusion = "skipped"
	ConclusionCancelled      Conclusion = "cancelled"
	ConclusionPending        Conclusion = "pending"
	ConclusionWaiting        Conclusion = "waiting"
)

type ConclusionClass int

const (
	ClassNotCompleted ConclusionClass = iota
	ClassPass
	ClassFail
	ClassNoResult
	ClassCancelled
)

func (c ConclusionClass) String() string {
	switch c {
	case ClassPass:
		return "pass"
	case ClassFail:
		return "fail"
	case ClassNoResult:
		return "no result"
	case ClassCancelled:
		return "cancelled"
	default:
		return "not completed"
	}
}

var conclusionClasses = map[Conclusion]ConclusionClass{
	ConclusionSuccess:        ClassPass,
	ConclusionFailure:        ClassFail,
	ConclusionTimedOut:       ClassFail,
	ConclusionStartupFailure: ClassFail,
	ConclusionActionRequired: ClassFail,
	ConclusionStale:          ClassFail,
	ConclusionNeutral:        ClassNoResult,
	ConclusionSkipped:        ClassNoResult,
	ConclusionCancelled:      ClassCancelled,
	ConclusionPending:        ClassNotCompleted,
	ConclusionWaiting:        ClassNotCompleted,
	"":                       ClassNotCompleted,
}

func (c Conclusion) Class() ConclusionClass {
	if class, known := conclusionClasses[c]; known {
		return class
	}
	return ClassFail
}

func (c Conclusion) IsExactFailure() bool { return c == ConclusionFailure }

func (c Conclusion) IsExactTimeout() bool { return c == ConclusionTimedOut }

func (c Conclusion) Ended() bool {
	class, known := conclusionClasses[c]
	return known && class != ClassNotCompleted
}

func (c Conclusion) RanNothing() bool {
	return c == ConclusionSkipped
}
