package server

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/option"
)

// The two key lists idtoken reads (google.golang.org/api/idtoken,
// validate.go): Google's service-account keys for RS256 tokens, and
// Identity-Aware Proxy's keys for ES256 tokens.
const (
	googleRSAKeysURL = "https://www.googleapis.com/oauth2/v3/certs"
	googleIAPKeysURL = "https://www.gstatic.com/iap/verify/public_key-jwk"
)

// The test keys, made once for the package: an RSA key is slow to make.
var (
	testKeysOnce sync.Once
	testRSAKey   *rsa.PrivateKey
	testECKey    *ecdsa.PrivateKey
)

func testKeys(t *testing.T) (*rsa.PrivateKey, *ecdsa.PrivateKey) {
	t.Helper()
	testKeysOnce.Do(func() {
		var err error
		if testRSAKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
		if testECKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			panic(err)
		}
	})
	return testRSAKey, testECKey
}

const (
	testRSAKid = "test-rsa-key"
	testECKid  = "test-ec-key"
)

// keyServer is a fake of Google's two key lists: an HTTP server that
// publishes the test RSA key in the form of
// https://www.googleapis.com/oauth2/v3/certs and the test EC key in the form
// of https://www.gstatic.com/iap/verify/public_key-jwk, each with the
// Cache-Control max-age the test sets. Its validator is a real
// idtoken.Validator whose HTTP client sends those two URLs to it, and refuses
// every other URL, so no test reaches Google.
type keyServer struct {
	rsaKey *rsa.PrivateKey
	ecKey  *ecdsa.PrivateKey
	server *httptest.Server
	// maxAge is the max-age, in seconds, each answer gives.
	maxAge atomic.Int64
	// failing answers 503 to each fetch while set.
	failing atomic.Bool
	mu      sync.Mutex
	fetches map[string]int // by key list URL
}

func newKeyServer(t *testing.T) *keyServer {
	t.Helper()
	k := &keyServer{fetches: map[string]int{}}
	k.rsaKey, k.ecKey = testKeys(t)
	k.maxAge.Store(3600)
	k.server = httptest.NewServer(http.HandlerFunc(k.serve))
	t.Cleanup(k.server.Close)
	return k
}

func (k *keyServer) serve(w http.ResponseWriter, r *http.Request) {
	var list string
	var keys []map[string]string
	switch r.URL.Path {
	case "/oauth2/v3/certs":
		list = googleRSAKeysURL
		keys = []map[string]string{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": testRSAKid,
			"n": b64(k.rsaKey.N.Bytes()), "e": b64(big.NewInt(int64(k.rsaKey.E)).Bytes()),
		}}
	case "/iap/verify/public_key-jwk":
		list = googleIAPKeysURL
		keys = []map[string]string{{
			"kty": "EC", "alg": "ES256", "use": "sig", "crv": "P-256", "kid": testECKid,
			"x": b64(k.ecKey.X.FillBytes(make([]byte, 32))), "y": b64(k.ecKey.Y.FillBytes(make([]byte, 32))),
		}}
	default:
		http.NotFound(w, r)
		return
	}
	k.mu.Lock()
	k.fetches[list]++
	k.mu.Unlock()
	if k.failing.Load() {
		http.Error(w, "the key list is down", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d, must-revalidate, no-transform", k.maxAge.Load()))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
}

func (k *keyServer) fetchCount(list string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.fetches[list]
}

// RoundTrip sends Google's two key list URLs to the fake, and refuses any
// other request.
func (k *keyServer) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.String() {
	case googleRSAKeysURL, googleIAPKeysURL:
	default:
		return nil, fmt.Errorf("the fake key server's client refuses %s", r.URL)
	}
	target, err := url.Parse(k.server.URL)
	if err != nil {
		return nil, err
	}
	out := r.Clone(r.Context())
	out.URL.Scheme, out.URL.Host = target.Scheme, target.Host
	out.Host = target.Host
	return http.DefaultTransport.RoundTrip(out)
}

// validator is the release's validator (GoogleTokenValidator), a real
// idtoken.Validator whose HTTP client reaches this fake for both key lists.
func (k *keyServer) validator(t *testing.T) TokenValidator {
	t.Helper()
	return GoogleTokenValidator(option.WithHTTPClient(&http.Client{Transport: k}))
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// claims is an ID token's payload.
type claims map[string]any

// testAudience is the public_url the tests' authorizers take.
const testAudience = "https://ghost-wispr.example.ts.net"

// idClaims is the payload of a Google ID token for email, as Google issues
// it for a service account with format=full (or includeEmail): Google's
// issuer, the audience public_url, an hour's life, and a verified email.
// Each test changes the one claim its fault is in.
func idClaims(email string) claims {
	now := time.Now()
	return claims{
		"iss":            "https://accounts.google.com",
		"aud":            testAudience,
		"azp":            "123456789012345678901",
		"sub":            "123456789012345678901",
		"email":          email,
		"email_verified": true,
		"iat":            now.Add(-time.Minute).Unix(),
		"exp":            now.Add(time.Hour).Unix(),
	}
}

// with is c with key set to value, or removed when value is nil.
func (c claims) with(key string, value any) claims {
	out := make(claims, len(c))
	for k, v := range c {
		out[k] = v
	}
	if value == nil {
		delete(out, key)
	} else {
		out[key] = value
	}
	return out
}

// rs256 is a token of c signed with the RSA key the fake publishes.
func (k *keyServer) rs256(t *testing.T, c claims) string {
	t.Helper()
	signing := jwtSigningInput(t, map[string]string{"alg": "RS256", "kid": testRSAKid, "typ": "JWT"}, c)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k.rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + b64(sig)
}

// es256 is a token of c signed with the EC key the fake publishes in
// Identity-Aware Proxy's list: idtoken itself admits it.
func (k *keyServer) es256(t *testing.T, c claims) string {
	t.Helper()
	signing := jwtSigningInput(t, map[string]string{"alg": "ES256", "kid": testECKid, "typ": "JWT"}, c)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, k.ecKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + b64(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
}

// es256ShortSignature is an ES256 token of c whose signature is 8 bytes:
// idtoken's ES256 path slices it at 32 bytes with no length test.
func (k *keyServer) es256ShortSignature(t *testing.T, c claims) string {
	t.Helper()
	signing := jwtSigningInput(t, map[string]string{"alg": "ES256", "kid": testECKid, "typ": "JWT"}, c)
	return signing + "." + b64([]byte("12345678"))
}

func jwtSigningInput(t *testing.T, header map[string]string, c claims) string {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	p, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return b64(h) + "." + b64(p)
}
