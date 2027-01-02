package cipherclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/envoy/internal/cipher/githubname"
	"github.com/sjawhar/envoy/internal/cipher/record"
	"github.com/sjawhar/envoy/internal/fold"
)

type GitHubRepositoryTarget struct {
	owner, name string
	locations   []string
}

func NewGitHubRepositoryTarget(repository string) (GitHubRepositoryTarget, error) {
	repository = fold.ASCII(repository)
	owner, name, ok := githubname.SplitEntry(repository)
	if !ok {
		return GitHubRepositoryTarget{}, errors.New("the GitHub target must name one repository as owner/name")
	}
	locations, err := record.TargetLocations([]string{"github"}, []string{repository})
	if err != nil {
		return GitHubRepositoryTarget{}, err
	}
	return GitHubRepositoryTarget{owner: owner, name: name, locations: locations}, nil
}

func (t GitHubRepositoryTarget) Matches(owner, name string) bool {
	return len(t.locations) == 1 && fold.EqualASCII(t.owner, owner) && fold.EqualASCII(t.name, name)
}

type GitHubInstallation struct {
	ID        int64     `json:"installation_id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	GrantID   uuid.UUID `json:"-"`
}

func (s *AccountSession) GitHubRepositoryGrant(ctx context.Context, profile string, target GitHubRepositoryTarget) (GitHubInstallation, error) {
	if profile == "" || len(target.locations) != 1 {
		return GitHubInstallation{}, errors.New("a GitHub repository grant needs a profile and repository target")
	}
	if err := s.mu.LockContext(ctx); err != nil {
		return GitHubInstallation{}, fmt.Errorf("wait for the session, which another call holds: %w", err)
	}
	defer s.mu.Unlock()
	answer, err := s.requestAndRelease(ctx, profile, target.locations)
	if err != nil {
		return GitHubInstallation{}, err
	}
	if !slices.Equal(answer.Locations, target.locations) {
		return GitHubInstallation{}, errors.New("the broker's release did not match the repository target")
	}
	if len(answer.GitHubLeftOut) != 0 {
		return GitHubInstallation{}, errors.New("the broker's release left out GitHub permissions")
	}
	if answer.Airlock != nil || len(answer.Values) != 1 {
		return GitHubInstallation{}, errors.New("the broker returned no direct release of the requested profile")
	}
	var value struct {
		Installations map[string]GitHubInstallation `json:"installations"`
	}
	if err := json.Unmarshal([]byte(answer.Values[profile]), &value); err != nil || len(value.Installations) != 1 {
		return GitHubInstallation{}, errors.New("the broker did not release a single GitHub installation")
	}
	var installation GitHubInstallation
	for account, got := range value.Installations {
		if !fold.EqualASCII(account, target.owner) || got.ID <= 0 || strings.TrimSpace(got.Token) == "" {
			return GitHubInstallation{}, errors.New("the broker did not release a token for the target account's installation")
		}
		installation = got
	}
	grantID, err := uuid.Parse(answer.grantID)
	if err != nil || grantID == uuid.Nil {
		return GitHubInstallation{}, errors.New("the broker's release did not name a valid grant ID")
	}
	installation.GrantID = grantID
	if answer.ExpiresAt != nil && answer.ExpiresAt.Before(installation.ExpiresAt) {
		installation.ExpiresAt = *answer.ExpiresAt
	}
	if !installation.ExpiresAt.After(s.now()) {
		return GitHubInstallation{}, errors.New("the broker returned an installation token without a future expiry")
	}
	return installation, nil
}
