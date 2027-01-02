package checknames

const (
	DispatchVerificationCheck = "Dispatch verification"
	LegionVerificationCheck   = "Legion verification"
	LegionVerdictCheck        = "legion-verdict"
	MergeOrderCheck           = "Legion merge order"
	MergeWindowCheck          = "merge-window"
	MergeBotCheck             = "merge-bot"
)

func DispatchWritten(name string) bool {
	switch name {
	case DispatchVerificationCheck, LegionVerificationCheck, LegionVerdictCheck, MergeOrderCheck, MergeWindowCheck, MergeBotCheck:
		return true
	default:
		return false
	}
}
