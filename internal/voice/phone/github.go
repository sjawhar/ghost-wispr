package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GitHub reads pull requests, files and CI logs with a read token. Its
// owners, when set, are the only accounts it reads (the owner's rule for the
// voice's GitHub: read only, for the accounts he named, with nothing
// hard-coded: INFRA-4592's record of the owner's decisions).
type GitHub struct {
	base   string
	token  func(owner string) (string, error)
	owners []string
	client *http.Client
}

// NewGitHub returns a reader of the API at base ("" is api.github.com) with
// what token gives for a repository's owner at each request, for owners
// (none: any).
func NewGitHub(base string, token func(owner string) (string, error), owners []string, client *http.Client) *GitHub {
	if base == "" {
		base = "https://api.github.com"
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
	}
	return &GitHub{base: strings.TrimRight(base, "/"), token: token, owners: owners, client: client}
}

// TokenFile gives each account's token from the JSON object of account to
// token that the file at path holds, read anew each time: an app's token
// reaches one account and ends after an hour, and who starts the program
// keeps the file fresh.
func TokenFile(path string) func(owner string) (string, error) {
	return func(owner string) (string, error) {
		data, err := os.ReadFile(path) //nolint:gosec // who starts the program names the file.
		if err != nil {
			return "", err
		}
		var tokens map[string]string
		if json.Unmarshal(data, &tokens) != nil {
			return "", errors.New("the token file is not a JSON object of account to token")
		}
		for account, token := range tokens {
			if strings.EqualFold(account, owner) {
				return token, nil
			}
		}
		return "", errors.New("the token file has none for it")
	}
}

func (g *GitHub) checkRepo(repo string) error {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || !safeName(owner) || !safeName(name) {
		return errors.New("a repository is owner/name")
	}
	if len(g.owners) > 0 && !slices.ContainsFunc(g.owners, func(o string) bool { return strings.EqualFold(o, owner) }) {
		return fmt.Errorf("the voice reads only the repositories of %s", strings.Join(g.owners, ", "))
	}
	return nil
}

func safeName(s string) bool {
	if s == "" || len(s) > 100 {
		return false
	}
	for _, r := range s {
		allowed := r == '-' || r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		if !allowed {
			return false
		}
	}
	return s != "." && s != ".."
}

func (g *GitHub) get(ctx context.Context, route, path, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+path, nil)
	if err != nil {
		return nil, err
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	owner, _, _ := strings.Cut(strings.TrimPrefix(path, "/repos/"), "/")
	token, err := g.token(owner)
	if token = strings.TrimSpace(token); err == nil && token == "" {
		err = errors.New("it is empty")
	}
	if err != nil {
		return nil, fmt.Errorf("no GitHub token for the account %s: %w", owner, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, redactErr(fmt.Errorf("GitHub %s: %w", route, err), token)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return nil, redactErr(fmt.Errorf("GitHub %s: read: %w", route, err), token)
	}
	data = redact(data, token)
	if resp.StatusCode >= 300 {
		return nil, answerError(http.MethodGet, "GitHub "+route, resp.StatusCode, data)
	}
	return data, nil
}

// PullReview is one reviewer's latest verdict on a pull request.
type PullReview struct {
	Reviewer string `json:"reviewer"`
	Verdict  string `json:"verdict"`
	Said     string `json:"said,omitempty"`
	At       string `json:"at,omitempty"`
}

// PullSummary is what the voice reads of a pull request.
type PullSummary struct {
	Repo    string       `json:"repo"`
	Number  int          `json:"number"`
	Title   string       `json:"title"`
	State   string       `json:"state"`
	Author  string       `json:"author"`
	Body    string       `json:"body,omitempty"`
	Reviews []PullReview `json:"reviews"`
	// ReviewsUnavailable says why the reviews could not be read: then
	// Reviews says nothing of them. ReviewsPartial is a list cut at its
	// first page.
	ReviewsUnavailable string       `json:"reviews_unavailable,omitempty"`
	ReviewsPartial     bool         `json:"reviews_partial,omitempty"`
	Checks             CheckSummary `json:"checks"`
	Changed            int          `json:"changed_files"`
	Added              int          `json:"lines_added"`
	Removed            int          `json:"lines_removed"`
	Mergeable          string       `json:"mergeable_state,omitempty"`
}

// CheckSummary counts a commit's check runs by outcome and names the ones
// that failed.
type CheckSummary struct {
	Passed  int           `json:"passed"`
	Failed  int           `json:"failed"`
	Running int           `json:"running"`
	Other   int           `json:"other"`
	Failing []FailedCheck `json:"failing,omitempty"`
	// Unavailable says why the checks could not be read: then the counts
	// say nothing of them. Partial is a count of the first page of Total.
	Unavailable string `json:"unavailable,omitempty"`
	Partial     bool   `json:"partial,omitempty"`
	Total       int    `json:"total,omitempty"`
}

// FailedCheck is a failed check run; Job is its id for github_job_log.
type FailedCheck struct {
	Name string `json:"name"`
	Job  int64  `json:"job"`
}

// Pull reads a pull request with its reviews and its head commit's checks.
func (g *GitHub) Pull(ctx context.Context, repo string, number int) (PullSummary, error) {
	if err := g.checkRepo(repo); err != nil {
		return PullSummary{}, err
	}
	if number <= 0 {
		return PullSummary{}, errors.New("a pull request number is required")
	}
	n := strconv.Itoa(number)
	data, err := g.get(ctx, "pull", "/repos/"+repo+"/pulls/"+n, "")
	if err != nil {
		return PullSummary{}, err
	}
	var pr struct {
		Title     string                 `json:"title"`
		State     string                 `json:"state"`
		Merged    bool                   `json:"merged"`
		Draft     bool                   `json:"draft"`
		Body      string                 `json:"body"`
		User      struct{ Login string } `json:"user"`
		Head      struct{ SHA string }   `json:"head"`
		Changed   int                    `json:"changed_files"`
		Add       int                    `json:"additions"`
		Del       int                    `json:"deletions"`
		Mergeable string                 `json:"mergeable_state"`
	}
	if err := json.Unmarshal(data, &pr); err != nil {
		return PullSummary{}, fmt.Errorf("GitHub pull: decode: %w", err)
	}
	s := PullSummary{Repo: repo, Number: number, Title: pr.Title, State: pr.State, Author: pr.User.Login, Body: cut(Plain(pr.Body), 1500), Changed: pr.Changed, Added: pr.Add, Removed: pr.Del, Mergeable: pr.Mergeable}
	if pr.Merged {
		s.State = "merged"
	} else if pr.Draft && pr.State == "open" {
		s.State = "draft"
	}
	data, err = g.get(ctx, "reviews", "/repos/"+repo+"/pulls/"+n+"/reviews?per_page=100", "")
	if err != nil {
		s.ReviewsUnavailable = unavailable(err)
	} else {
		var reviews []struct {
			User        struct{ Login string } `json:"user"`
			State       string                 `json:"state"`
			Body        string                 `json:"body"`
			SubmittedAt string                 `json:"submitted_at"`
		}
		if err := json.Unmarshal(data, &reviews); err != nil {
			s.ReviewsUnavailable = "the answer could not be read"
		} else {
			s.ReviewsPartial = len(reviews) >= 100
			latest := map[string]int{}
			for _, r := range reviews {
				if r.State == "PENDING" {
					continue
				}
				review := PullReview{Reviewer: r.User.Login, Verdict: strings.ToLower(strings.ReplaceAll(r.State, "_", " ")), Said: cut(Plain(r.Body), 600), At: r.SubmittedAt}
				if i, ok := latest[r.User.Login]; ok && r.State == "COMMENTED" && s.Reviews[i].Verdict != "commented" {
					// A later comment does not replace a reviewer's verdict.
					if review.Said != "" {
						s.Reviews[i].Said = review.Said
					}
					continue
				}
				if i, ok := latest[r.User.Login]; ok {
					s.Reviews[i] = review
					continue
				}
				latest[r.User.Login] = len(s.Reviews)
				s.Reviews = append(s.Reviews, review)
			}
		}
	}
	if s.Reviews == nil {
		s.Reviews = []PullReview{}
	}
	if pr.Head.SHA == "" || !safeName(pr.Head.SHA) {
		s.Checks.Unavailable = "the pull request names no head commit"
		return s, nil
	}
	data, err = g.get(ctx, "checks", "/repos/"+repo+"/commits/"+pr.Head.SHA+"/check-runs?per_page=100", "")
	if err != nil {
		s.Checks.Unavailable = unavailable(err)
		return s, nil
	}
	var runs struct {
		Total     int `json:"total_count"`
		CheckRuns []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	if err := json.Unmarshal(data, &runs); err != nil {
		s.Checks.Unavailable = "the answer could not be read"
		return s, nil
	}
	s.Checks.Total = runs.Total
	s.Checks.Partial = runs.Total > len(runs.CheckRuns)
	for _, r := range runs.CheckRuns {
		switch {
		case r.Status != "completed":
			s.Checks.Running++
		case r.Conclusion == "success" || r.Conclusion == "neutral" || r.Conclusion == "skipped":
			s.Checks.Passed++
		case r.Conclusion == "failure" || r.Conclusion == "timed_out" || r.Conclusion == "cancelled" || r.Conclusion == "action_required":
			s.Checks.Failed++
			s.Checks.Failing = append(s.Checks.Failing, FailedCheck{Name: r.Name, Job: r.ID})
		default:
			s.Checks.Other++
		}
	}
	return s, nil
}

// unavailable is what the voice can say of a read GitHub refused.
func unavailable(err error) string {
	var h *HTTPError
	if errors.As(err, &h) {
		return fmt.Sprintf("GitHub refused the read (%d)", h.Status)
	}
	return "GitHub did not answer"
}

// File reads a file at ref ("" is the default branch), cut to max runes.
func (g *GitHub) File(ctx context.Context, repo, path, ref string, max int) (string, error) {
	if err := g.checkRepo(repo); err != nil {
		return "", err
	}
	path = strings.TrimPrefix(path, "/")
	if path == "" || strings.Contains(path, "..") {
		return "", errors.New("a file path in the repository is required")
	}
	p := "/repos/" + repo + "/contents/" + (&url.URL{Path: path}).EscapedPath()
	if ref != "" {
		p += "?ref=" + url.QueryEscape(ref)
	}
	data, err := g.get(ctx, "file", p, "application/vnd.github.raw+json")
	if err != nil {
		return "", err
	}
	return cut(string(data), max), nil
}

// JobLog reads the last lines of a CI job's log, at most max runes.
func (g *GitHub) JobLog(ctx context.Context, repo string, job int64, max int) (string, error) {
	if err := g.checkRepo(repo); err != nil {
		return "", err
	}
	if job <= 0 {
		return "", errors.New("a job id is required (failing[].job of github_pull)")
	}
	data, err := g.get(ctx, "job_log", "/repos/"+repo+"/actions/jobs/"+strconv.FormatInt(job, 10)+"/logs", "")
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	var out []string
	n := 0
	for i := len(lines) - 1; i >= 0 && n < max; i-- {
		line := lines[i]
		// The runner stamps each line with its time; the voice needs none.
		if len(line) > 29 && line[4] == '-' && line[10] == 'T' {
			line = line[29:]
		}
		n += len(line) + 1
		out = append(out, line)
	}
	slices.Reverse(out)
	return strings.Join(out, "\n"), nil
}
