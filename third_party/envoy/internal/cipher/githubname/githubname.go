package githubname

import (
	"regexp"
	"slices"
	"strings"
)

const (
	ValueInstallations = "installations"
	ValueToken         = "token"
	ValueApp           = "app"
)

const APIHost = "api.github.com"

const MaxNarrowedRepositories = 100

func Entry(account, name string) string {
	return account + "/" + name
}

func SplitEntry(entry string) (account, name string, ok bool) {
	return strings.Cut(entry, "/")
}

const MetadataPermission = "metadata"

func LevelRank(level string) int {
	switch level {
	case "read":
		return 1
	case "write":
		return 2
	case "admin":
		return 3
	default:
		return 0
	}
}

var permissionName = regexp.MustCompile(`^[a-z_]+$`)

func ValidPermissionName(name string) bool {
	return permissionName.MatchString(name)
}

var writeOnlyPermissions = []string{"profile", "workflows"}

func WriteOnlyPermission(permission string) bool {
	return slices.Contains(writeOnlyPermissions, permission)
}

var gitHubLogin = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

const maxGitHubLogin = 39

func ValidLogin(login string) bool {
	return len(login) <= maxGitHubLogin && gitHubLogin.MatchString(login)
}

var gitHubRepositoryName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

func ValidRepositoryName(name string) bool {
	return gitHubRepositoryName.MatchString(name) && name != "." && name != ".."
}
