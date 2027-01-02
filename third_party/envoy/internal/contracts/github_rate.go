package contracts

import (
	"strconv"
	"strings"

	"github.com/sjawhar/envoy/internal/id"
)

const GithubRateKind = "github_rate"

const GithubRateTopicPrefix = "notifications.envoy." + GithubRateKind + "."

const (
	GithubRateScopeInstallation = "installation"
	GithubRateScopeApp          = "app"
	GithubRateScopeNone         = "none"
)

func GithubRateSubject(scopeKind, scopeID, account string) string {
	switch scopeKind {
	case GithubRateScopeInstallation:
		return GithubRateTopicPrefix + SanitizeSubjectSegment(account) + "._"
	case GithubRateScopeApp:
		return GithubRateTopicPrefix + "_app." + SanitizeSubjectSegment(scopeID)
	}
	return GithubRateTopicPrefix + "_none." + SanitizeSubjectSegment(scopeID)
}

func FilterCovers(filter, subject string) bool {
	f, s := strings.Split(filter, "."), strings.Split(subject, ".")
	for i, token := range f {
		switch {
		case token == ">":
			return true
		case i >= len(s) || s[i] == ">":
			return false
		case token != "*" && token != s[i]:
			return false
		}
	}
	return len(f) == len(s)
}

func ReadsGithubRateLane(filter string, filters []string) bool {
	lane := GithubRateTopicPrefix + ">"
	if filter != "" && FilterCovers(filter, lane) {
		return true
	}
	for _, f := range filters {
		if FilterCovers(f, lane) {
			return true
		}
	}
	return false
}

func GithubRateEnvelope(program, messageID, subject, summary string, payload []byte) Envelope {
	return Envelope{
		EventID:        id.New(),
		Source:         program,
		SourceEventID:  messageID,
		Topic:          subject,
		DedupeKey:      messageID,
		IssuedAt:       NowMillis(),
		PayloadSummary: OneLineSummary(summary),
		Payload:        string(payload),
		TraceID:        id.New(),
	}
}

func GithubRateSummary(program, scopeKind, scopeID string, seq int64, calls, holds int) string {
	return "github rate " + program + " " + scopeKind + " " + scopeID + " seq " + strconv.FormatInt(seq, 10) + ": " +
		plural(calls, "call") + ", " + plural(holds, "hold")
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
