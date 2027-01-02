package cipherclient

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/sjawhar/envoy/internal/dpopproof"
)

type dpopTransport struct {
	key  *ecdsa.PrivateKey
	base http.RoundTripper

	mu    sync.Mutex
	nonce string
}

func NewDPoPTransport(key *ecdsa.PrivateKey, base http.RoundTripper) http.RoundTripper {
	return &dpopTransport{key: key, base: base}
}

func (d *dpopTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := d.send(r)
	if err != nil || resp.StatusCode != http.StatusBadRequest || resp.Header.Get("DPoP-Nonce") == "" {
		return resp, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	var answer struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &answer) != nil || answer.Error != "use_dpop_nonce" || (r.Body != nil && r.GetBody == nil) {
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, nil
	}
	retry := r.Clone(r.Context())
	if r.Body != nil {
		if retry.Body, err = r.GetBody(); err != nil {
			return nil, err
		}
	}
	return d.send(retry)
}

func (d *dpopTransport) send(r *http.Request) (*http.Response, error) {
	d.mu.Lock()
	nonce := d.nonce
	d.mu.Unlock()
	htu := *r.URL
	htu.User, htu.RawQuery, htu.Fragment = nil, "", ""
	compact, err := d.proof(r.Method, htu.String(), nonce, accessTokenHash(r.Header))
	if err != nil {
		return nil, err
	}
	signed := r.Clone(r.Context())
	signed.Header.Set("DPoP", compact)
	_, keyed := signed.Header["Idempotency-Key"]
	_, xKeyed := signed.Header["X-Idempotency-Key"]
	if keyed || xKeyed {
		signed.GetBody = nil
	}
	resp, err := d.base.RoundTrip(signed)
	if err != nil {
		return nil, err
	}
	if next := resp.Header.Get("DPoP-Nonce"); next != "" {
		d.mu.Lock()
		d.nonce = next
		d.mu.Unlock()
	}
	return resp, nil
}

func (d *dpopTransport) proof(method, htu, nonce, ath string) (string, error) {
	return dpopproof.Sign(d.key, strings.ToUpper(method), htu, nonce, ath)
}

func accessTokenHash(h http.Header) string {
	scheme, token, found := strings.Cut(h.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "DPoP") || token == "" {
		return ""
	}
	return dpopproof.TokenHash(token)
}
