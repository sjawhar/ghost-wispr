package contracts

import (
	"regexp"
	"strings"
)

var commitIDForm = regexp.MustCompile(CommitIDPattern)

func ValidCommitID(id string) bool {
	return commitIDForm.MatchString(id)
}

// ZeroCommitID reports the all-zero id of a supported object format.
// GitHub sends it where a branch has no commit: before the push that makes it and after the one
// that deletes it. ValidCommitID takes that id too.
func ZeroCommitID(id string) bool {
	return strings.Trim(id, "0") == "" && ValidCommitID(id)
}
