package googleidentity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/internal/redact"
)

const (
	MetadataHostVar     = "GCE_METADATA_HOST"
	defaultMetadataHost = "metadata.google.internal"
	identityPath        = "/computeMetadata/v1/instance/service-accounts/default/identity"
	TokenTimeout        = 10 * time.Second
)

var client = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return dial(ctx, network, address)
}}}

var probeTimeout, tokenTimeout = ProbeTimeout, TokenTimeout

var dial = (&net.Dialer{}).DialContext

var expiryClock clock.Clock = clock.Real()

func tokenURL(audience string) string {
	return metadataURL(identityPath) + "?audience=" + url.QueryEscape(audience) + "&format=full"
}

func Token(ctx context.Context, audience string) (string, error) {
	callURL, at := tokenURL(audience), server()
	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, callURL, nil)
	if err != nil {
		return "", fmt.Errorf("ask %s: %w", at, redact.Class(err))
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s could not be reached: %w", at, redact.Class(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read the answer of %s: %w", at, redact.Class(err))
	}
	if resp.StatusCode/100 != 2 {
		return "", &StatusError{Status: resp.StatusCode, Text: fmt.Sprintf("%s answered HTTP %d", at, resp.StatusCode)}
	}
	token := strings.TrimSpace(string(body))
	if token == "" {
		return "", fmt.Errorf("%s answered an empty identity token", at)
	}
	return token, nil
}

var ErrNoMetadataServer = errors.New("no metadata server")

// StatusError is an answer of the metadata server or of one of Google's identity services whose
// status is no success.
type StatusError struct {
	Status int
	Text   string
}

func (e *StatusError) Error() string { return e.Text }

const ProbeTimeout = 1500 * time.Millisecond

const (
	emailPath = "/computeMetadata/v1/instance/service-accounts/default/email"
	tokenPath = "/computeMetadata/v1/instance/service-accounts/default/token"
)

func metadataURL(path string) string { return "http://" + metadataHost() + path }

func metadataHost() string {
	if host := os.Getenv(MetadataHostVar); host != "" {
		return host
	}
	return defaultMetadataHost
}

func server() string {
	host := metadataHost()
	printed := redact.NotPrinted
	if !strings.Contains(host, "/") {
		printed = redact.URL("http://" + host)
	}
	return "the metadata server at " + printed + " (" + MetadataHostVar + " names its host)"
}

func Probe(ctx context.Context) (string, error) { return ProbeOn(ctx, clock.Real()) }

func ProbeOn(ctx context.Context, clk clock.Clock) (string, error) {
	callURL, at := metadataURL(emailPath), server()
	probeCtx, cancel := clk.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, callURL, nil)
	if err != nil {
		return "", fmt.Errorf("ask %s: %w", at, redact.Class(err))
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("ask %s: %w", at, ctx.Err())
		}
		return "", fmt.Errorf("%w: nothing answered as %s within %s: %w", ErrNoMetadataServer, at, probeTimeout, redact.Class(err))
	}
	defer resp.Body.Close()
	if resp.Header.Get("Metadata-Flavor") != "Google" {
		return "", fmt.Errorf("%w: what answered as %s is not a Google metadata server (its answer carries no Metadata-Flavor: Google)", ErrNoMetadataServer, at)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return "", fmt.Errorf("read the answer of %s: %w", at, redact.Class(err))
	}
	if resp.StatusCode/100 != 2 {
		return "", &StatusError{Status: resp.StatusCode, Text: fmt.Sprintf("%s answered HTTP %d", at, resp.StatusCode)}
	}
	email := strings.TrimSpace(string(body))
	if email == "" {
		return "", fmt.Errorf("%s names no service account", at)
	}
	return email, nil
}

func AccessTokenSource() oauth2.TokenSource { return AccessTokenSourceOn(clock.Real()) }

func AccessTokenSourceOn(clk clock.Clock) oauth2.TokenSource { return metadataTokenSource{clk: clk} }

type metadataTokenSource struct{ clk clock.Clock }

func (s metadataTokenSource) Token() (*oauth2.Token, error) {
	callURL, at := metadataURL(tokenPath), server()
	ctx, cancel := s.clk.WithTimeout(context.Background(), tokenTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, callURL, nil)
	if err != nil {
		return nil, fmt.Errorf("ask %s: %w", at, redact.Class(err))
	}
	req.Header.Set("Metadata-Flavor", "Google")
	asked := expiryClock.Now()
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %s could not be reached: %w", ErrNoMetadataServer, at, redact.Class(err))
	}
	defer resp.Body.Close()
	if resp.Header.Get("Metadata-Flavor") != "Google" {
		return nil, fmt.Errorf("%w: what answered as %s is not a Google metadata server (its answer carries no Metadata-Flavor: Google)", ErrNoMetadataServer, at)
	}
	if resp.StatusCode/100 != 2 {
		return nil, &StatusError{Status: resp.StatusCode, Text: fmt.Sprintf("%s answered HTTP %d", at, resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read the answer of %s: %w", at, redact.Class(err))
	}
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		TokenType   string `json:"token_type"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return nil, fmt.Errorf("%s answered something other than an access token", at)
	}
	if answer.AccessToken == "" || answer.ExpiresIn <= 0 {
		return nil, fmt.Errorf("%s answered no access token or no expiry", at)
	}
	return &oauth2.Token{AccessToken: answer.AccessToken, TokenType: answer.TokenType, Expiry: asked.Add(time.Duration(answer.ExpiresIn) * time.Second)}, nil
}
