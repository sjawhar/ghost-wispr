package contracts

// GithubCIRepairFilter is the filter subject of every repository's repair subject
// (GithubCIRepairSubject), notifications.github.*.*.ci.repair: the filter of the webhook listener's
// durable listener-ci-repairs (bus.ListenerCIRepairsDurableConfig), which folds Dispatch's repair
// and backfill answers onto the CI records the listener holds.
func GithubCIRepairFilter() string {
	return GithubTopicPrefix + "*.*." + GithubCIKind + "." + GithubCIRepair
}
