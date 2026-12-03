package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"
	calendarapi "google.golang.org/api/calendar/v3"
	"google.golang.org/api/impersonate"
	"google.golang.org/api/option"
)

// delegatedCalendar gives a Calendar API client that signs in as botUser by
// domain-wide delegation, for scope (plan D18), through delegatedTokenSource.
func delegatedCalendar(ctx context.Context, scope, botUser string) (*calendarapi.Service, error) {
	return delegatedCalendarVia(ctx, metadata.NewClient(nil), scope, botUser, nil, nil)
}

// delegatedCalendarVia is delegatedCalendar with the metadata server's
// client, the sign-in's client options (the base credentials that call
// signJwt; Application Default Credentials when none) and the Calendar
// client's options given.
func delegatedCalendarVia(ctx context.Context, md *metadata.Client, scope, botUser string, signIn, cal []option.ClientOption) (*calendarapi.Service, error) {
	ts, err := delegatedTokenSource(ctx, md, scope, botUser, signIn)
	if err != nil {
		return nil, err
	}
	svc, err := calendarapi.NewService(ctx, append([]option.ClientOption{option.WithTokenSource(ts)}, cal...)...)
	if err != nil {
		return nil, fmt.Errorf("calendar client: %w", err)
	}
	return svc, nil
}

// delegatedTokenSource gives botUser's tokens for scope by domain-wide
// delegation. The instance's own service account, which the metadata server
// md names, signs the token request's JWT with the IAM Credentials API's
// signJwt on itself, and Google's token endpoint exchanges it for botUser's
// token: no key is stored anywhere. The account needs signJwt on itself and,
// in the bot organization's admin console, domain-wide delegation for scope.
// signIn are the client options of the sign-in (the base credentials that
// call signJwt; Application Default Credentials when none). The first token
// is asked for at its first use.
func delegatedTokenSource(ctx context.Context, md *metadata.Client, scope, botUser string, signIn []option.ClientOption) (oauth2.TokenSource, error) {
	account, err := md.EmailWithContext(ctx, "default")
	if err != nil {
		return nil, fmt.Errorf("read the instance's service account from the metadata server: %w", err)
	}
	ts, err := impersonate.CredentialsTokenSource(ctx, impersonate.CredentialsConfig{
		TargetPrincipal: account,
		Scopes:          []string{scope},
		Subject:         botUser,
	}, signIn...)
	if err != nil {
		return nil, fmt.Errorf("delegated sign-in as the bot user through %s: %w", account, err)
	}
	return signInSource{ts}, nil
}

// signInError is a delegated sign-in that Google refused with an HTTP
// status, at signJwt or at the token exchange: a missing permission or a
// missing domain-wide delegation, which errorClass logs as reason=auth.
type signInError struct {
	status int
	// code is the token endpoint's OAuth error code, such as
	// unauthorized_client for a scope the delegation does not hold; "" when
	// the answer names none (signJwt's answers, a 503 page).
	code string
	err  error
}

func (e *signInError) Error() string { return e.err.Error() }
func (e *signInError) Unwrap() error { return e.err }

// signInSource is the impersonated token source with its refusals typed.
// The impersonate package reports a refused signJwt or token exchange only
// as text, "impersonate: status code <n>: <body>" (google.golang.org/api
// v0.287.1, impersonate/user.go:131-132,156-157 and impersonate.go:193-194);
// TestARefusedDelegatedSignInIsLoggedAsAuth and
// TestTheTestBridgeMakesKeepsAndEndsItsOwnSpace fail if that text changes.
type signInSource struct{ ts oauth2.TokenSource }

func (s signInSource) Token() (*oauth2.Token, error) {
	tok, err := s.ts.Token()
	if err == nil {
		return tok, nil
	}
	rest, ok := strings.CutPrefix(err.Error(), "impersonate: status code ")
	if !ok {
		return nil, err
	}
	code, body, _ := strings.Cut(rest, ":")
	status, perr := strconv.Atoi(code)
	if perr != nil {
		return nil, err
	}
	return nil, &signInError{status: status, code: oauthErrorCode(strings.TrimSpace(body)), err: err}
}

// oauthErrorCode gives the error code of a token endpoint's answer, the
// string of its "error" (RFC 6749, section 5.2), when it is a code: lower
// case letters and underscores, at most 64. Any other answer gives "", so a
// log line never holds what an answer supplied.
func oauthErrorCode(body string) string {
	var answer struct {
		Error json.RawMessage `json:"error"`
	}
	var code string
	if json.Unmarshal([]byte(body), &answer) != nil || json.Unmarshal(answer.Error, &code) != nil {
		return ""
	}
	if code == "" || len(code) > 64 || strings.IndexFunc(code, func(r rune) bool { return (r < 'a' || r > 'z') && r != '_' }) >= 0 {
		return ""
	}
	return code
}
