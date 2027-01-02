package record

import (
	"crypto/ecdsa"
	"encoding/json"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/sjawhar/envoy/internal/cipher/proof"
)

func Sign(key *ecdsa.PrivateKey, audience string, details []AuthorizationDetail, reason, loginHint string, lifetimeSeconds *int, now time.Time) (string, error) {
	return sign(key, audience, details, reason, loginHint, lifetimeSeconds, now, nil)
}

// SignAgentRequest builds a secret request with an optional requester-reported display title.
func SignAgentRequest(key *ecdsa.PrivateKey, audience string, names []string, reason string, lifetimeSeconds *int, locations []string, now time.Time, label *SessionLabel) (string, error) {
	return sign(key, audience, SecretDetails(names, locations), reason, "", lifetimeSeconds, now, label)
}

func sign(key *ecdsa.PrivateKey, audience string, details []AuthorizationDetail, reason, loginHint string, lifetimeSeconds *int, now time.Time, label *SessionLabel) (string, error) {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, &jose.SignerOptions{
		EmbedJWK:     true,
		ExtraHeaders: map[jose.HeaderKey]any{jose.HeaderType: RequestTyp},
	})
	if err != nil {
		return "", err
	}
	thumbprint, err := proof.Thumbprint(&key.PublicKey)
	if err != nil {
		return "", err
	}
	iat := now.Unix()
	payload, err := json.Marshal(requestClaims{
		Issuer:               thumbprint,
		Audience:             audience,
		JTI:                  uuid.NewString(),
		IssuedAt:             iat,
		Expires:              iat + int64(maxRequestLifetime.Seconds()),
		AuthorizationDetails: details,
		Reason:               reason,
		LoginHint:            loginHint,
		LifetimeSeconds:      lifetimeSeconds,
		SessionLabel:         label,
	})
	if err != nil {
		return "", err
	}
	sig, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return sig.CompactSerialize()
}
