package proof

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
)

const typeHeader = "agent-secrets-proof+jwt"

// claims is a session proof's payload: exactly one of EnrollmentID or LauncherID identifies who
// is proving they hold the signing key — an enrolled session (eid) or a key-bound launcher
// credential authenticating itself directly (lid, machine logins).
type claims struct {
	JTI          string `json:"jti"`
	IssuedAt     int64  `json:"iat"`
	Method       string `json:"htm"`
	URL          string `json:"htu"`
	EnrollmentID string `json:"eid,omitempty"`
	LauncherID   string `json:"lid,omitempty"`
}

func NewKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

func Thumbprint(pub *ecdsa.PublicKey) (string, error) {
	return thumbprintOf(jose.JSONWebKey{Key: pub})
}

func thumbprintOf(jwk jose.JSONWebKey) (string, error) {
	sum, err := jwk.Thumbprint(crypto.SHA256)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sum), nil
}

func sign(key *ecdsa.PrivateKey, method, url string, now time.Time, c claims) (string, error) {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, &jose.SignerOptions{
		EmbedJWK:     true,
		ExtraHeaders: map[jose.HeaderKey]any{jose.HeaderType: typeHeader},
	})
	if err != nil {
		return "", err
	}
	c.JTI = uuid.NewString()
	c.IssuedAt = now.Unix()
	c.Method = method
	c.URL = url
	payload, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sig, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return sig.CompactSerialize()
}

func Sign(key *ecdsa.PrivateKey, enrollmentID, method, url string, now time.Time) (string, error) {
	return sign(key, method, url, now, claims{EnrollmentID: enrollmentID})
}

func SignLauncher(key *ecdsa.PrivateKey, launcherID, method, url string, now time.Time) (string, error) {
	return sign(key, method, url, now, claims{LauncherID: launcherID})
}
