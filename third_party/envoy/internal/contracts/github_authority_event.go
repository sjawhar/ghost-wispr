package contracts

import (
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
)

const (
	GitHubAuthorityKindRepository               = "repository"
	GitHubAuthorityKindInstallation             = "installation"
	GitHubAuthorityKindInstallationRepositories = "installation_repositories"
	GitHubAuthorityKindAuthorization            = "github_app_authorization"
)

var githubAuthorityActions = map[string]map[string]bool{
	GitHubAuthorityKindRepository: {"created": false, "deleted": false, "renamed": false, "transferred": false,
		"publicized": false, "privatized": false, "archived": false, "unarchived": false},
	GitHubAuthorityKindInstallationRepositories: {"removed": false, "added": true},
	GitHubAuthorityKindInstallation:             {"deleted": false, "suspend": false, "created": true, "new_permissions_accepted": true, "unsuspend": true},
	GitHubAuthorityKindAuthorization:            {"revoked": false},
}

func IsGitHubAuthorityKind(kind string) bool {
	_, known := githubAuthorityActions[kind]
	return known
}

// GitHubAuthorityEvent is a decoded authority envelope. RepositoryIDs are the repositories that
// the delivery lists; an installation delivery that lists none (GitHub's suspend and unsuspend
// examples list none) names only its installation. EveryRepository is true where the list was
// past one envelope field, and then the event names every repository of the installation.
type GitHubAuthorityEvent struct {
	Kind              string
	Action            string
	Delivery          string
	RepositoryIDs     []int64
	AddedRepositories []string
	EveryRepository   bool
	InstallationID    int64
	Account           string
	GitHubUserID      int64
}

// Grants reports whether the event gives the App authority rather than ending or changing it: an
// installation created, its new permissions accepted or its suspension lifted, or repositories
// added to an installation (repositories_added). The listener publishes these actions as it
// publishes the others, and a reader that ends authority ends none on them.
func (e GitHubAuthorityEvent) Grants() bool {
	return githubAuthorityActions[e.Kind][e.Action]
}

func githubAuthorityPayload(event, repo string, body map[string]any) map[string]string {
	action := stringValue(body["action"])
	if _, published := githubAuthorityActions[event][action]; !published {
		return nil
	}
	data := map[string]string{"kind": event, "action": action, "installation_id": githubAuthorityID(nested(body, "installation", "id"))}
	switch event {
	case GitHubAuthorityKindRepository:
		id := githubAuthorityID(nested(body, "repository", "id"))
		if id == "" || repo == "" {
			return nil
		}
		data["repo"] = repo
		data["repository_id"] = id
	case GitHubAuthorityKindInstallation, GitHubAuthorityKindInstallationRepositories:
		if data["installation_id"] == "" {
			return nil
		}
		data["account"] = nestedString(body, "installation", "account", "login")
		listed := "repositories"
		if event == GitHubAuthorityKindInstallationRepositories {
			listed = "repositories_removed"
			if action == "added" {
				listed = "repositories_added"
			}
		}
		repositories := sliceValue(body[listed])
		var ids strings.Builder
		for _, repository := range repositories {
			id := githubAuthorityID(mapValue(repository)["id"])
			if id == "" {
				continue
			}
			size := ids.Len() + len(id)
			if ids.Len() > 0 {
				size++
			}
			if size > maxEnvelopeTextRunes {
				log.Printf("github %s %s lists %d repositories, more than one envelope field holds (%d characters): the payload names every repository installation_id=%s",
					event, action, len(repositories), maxEnvelopeTextRunes, data["installation_id"])
				data["repositories_truncated"] = "true"
				break
			}
			if ids.Len() > 0 {
				ids.WriteByte(',')
			}
			ids.WriteString(id)
		}
		if data["repositories_truncated"] == "" {
			data["repository_ids"] = ids.String()
		}
		if event == GitHubAuthorityKindInstallationRepositories && action == "added" {
			data["added_repositories"] = githubAddedRepositories(body, data["installation_id"])
		}
	case GitHubAuthorityKindAuthorization:
		id := githubAuthorityID(nested(body, "sender", "id"))
		if id == "" {
			return nil
		}
		data["github_user_id"] = id
		data["sender"] = nestedString(body, "sender", "login")
	}
	return data
}

func githubAddedRepositories(body map[string]any, installationID string) string {
	var names strings.Builder
	for _, repository := range sliceValue(body["repositories_added"]) {
		name := nestedString(mapValue(repository), "full_name")
		owner, repo, found := strings.Cut(name, "/")
		if !found || owner == "" || repo == "" || strings.ContainsAny(repo, "/") || strings.ContainsAny(name, ", \t\r\n") {
			continue
		}
		size := names.Len() + len(name)
		if names.Len() > 0 {
			size++
		}
		if size > maxEnvelopeBodyRunes {
			log.Printf("github installation_repositories added exceeded the named repository field bound installation_id=%s", installationID)
			break
		}
		if names.Len() > 0 {
			names.WriteByte(',')
		}
		names.WriteString(name)
	}
	return names.String()
}

func githubAuthorityID(value any) string {
	id := githubPositiveUint64(value)
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}

func githubAuthoritySummary(event, repository, action string, body map[string]any) string {
	switch event {
	case GitHubAuthorityKindRepository:
		return fmt.Sprintf("repository %s: %s", action, repository)
	case GitHubAuthorityKindAuthorization:
		return fmt.Sprintf("github_app_authorization %s by %s", action, nestedString(body, "sender", "login"))
	}
	return fmt.Sprintf("%s %s: installation %s of %s", event, action,
		githubAuthorityID(nested(body, "installation", "id")), nestedString(body, "installation", "account", "login"))
}

func DecodeGitHubAuthorityEvent(item Envelope) (GitHubAuthorityEvent, bool, error) {
	if item.Source != "github" {
		return GitHubAuthorityEvent{}, false, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(item.Payload), &fields); err != nil {
		return GitHubAuthorityEvent{}, false, nil
	}
	var kind string
	if raw, ok := fields["kind"]; !ok || json.Unmarshal(raw, &kind) != nil || !IsGitHubAuthorityKind(kind) {
		return GitHubAuthorityEvent{}, false, nil
	}
	read := func(key string) (string, error) {
		raw, ok := fields[key]
		if !ok {
			return "", nil
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", fmt.Errorf("a %s payload's %s is not a string: %s", kind, key, raw)
		}
		return value, nil
	}
	id := func(key string, required bool) (int64, error) {
		value, err := read(key)
		if err != nil || (value == "" && !required) {
			return 0, err
		}
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed <= 0 {
			return 0, fmt.Errorf("a %s payload's %s %q is not a positive id", kind, key, value)
		}
		return parsed, nil
	}
	event := GitHubAuthorityEvent{Kind: kind, Delivery: item.SourceEventID}
	var err error
	if event.Action, err = read("action"); err != nil {
		return GitHubAuthorityEvent{}, false, err
	}
	if event.Action == "" {
		return GitHubAuthorityEvent{}, false, fmt.Errorf("a %s payload names no action", kind)
	}
	installationRequired := kind == GitHubAuthorityKindInstallation || kind == GitHubAuthorityKindInstallationRepositories
	if event.InstallationID, err = id("installation_id", installationRequired); err != nil {
		return GitHubAuthorityEvent{}, false, err
	}
	switch kind {
	case GitHubAuthorityKindRepository:
		repository, err := id("repository_id", true)
		if err != nil {
			return GitHubAuthorityEvent{}, false, err
		}
		event.RepositoryIDs = []int64{repository}
	case GitHubAuthorityKindInstallation, GitHubAuthorityKindInstallationRepositories:
		if event.Account, err = read("account"); err != nil {
			return GitHubAuthorityEvent{}, false, err
		}
		if kind == GitHubAuthorityKindInstallationRepositories && event.Action == "added" {
			listed, err := read("added_repositories")
			if err != nil {
				return GitHubAuthorityEvent{}, false, err
			}
			if listed != "" {
				event.AddedRepositories = strings.Split(listed, ",")
			}
		}
		truncated, err := read("repositories_truncated")
		if err != nil {
			return GitHubAuthorityEvent{}, false, err
		}
		switch truncated {
		case "":
		case "true":
			event.EveryRepository = true
		default:
			return GitHubAuthorityEvent{}, false, fmt.Errorf("a %s payload's repositories_truncated %q is not \"true\"", kind, truncated)
		}
		listed, err := read("repository_ids")
		if err != nil {
			return GitHubAuthorityEvent{}, false, err
		}
		if listed != "" {
			for _, text := range strings.Split(listed, ",") {
				repository, err := strconv.ParseInt(text, 10, 64)
				if err != nil || repository <= 0 {
					return GitHubAuthorityEvent{}, false, fmt.Errorf("a %s payload's repository_ids %q holds %q, which is not a positive id", kind, listed, text)
				}
				event.RepositoryIDs = append(event.RepositoryIDs, repository)
			}
		}
	case GitHubAuthorityKindAuthorization:
		if event.GitHubUserID, err = id("github_user_id", true); err != nil {
			return GitHubAuthorityEvent{}, false, err
		}
	}
	return event, true, nil
}
