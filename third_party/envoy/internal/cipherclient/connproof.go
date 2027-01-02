package cipherclient

import (
	"crypto/ecdsa"
	"errors"
	"time"

	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/dpopproof"
)

var ErrNoNonce = errors.New("brokerclient: the NATS server sent no nonce to sign, so it runs no auth service and takes no session's broker token")

func ConnectionProof(key *ecdsa.PrivateKey, accessToken, nonce string) (string, error) {
	return ConnectionProofAt(key, accessToken, nonce, time.Now())
}

func ConnectionProofAt(key *ecdsa.PrivateKey, accessToken, nonce string, at time.Time) (string, error) {
	switch {
	case key == nil:
		return "", errors.New("brokerclient: no key to prove for a NATS connection")
	case accessToken == "":
		return "", errors.New("brokerclient: no access token to prove a NATS connection for")
	case nonce == "":
		return "", ErrNoNonce
	}
	return dpopproof.SignAt(key, oauthwire.ConnectionProofMethod, oauthwire.ConnectionProofTarget, nonce, dpopproof.TokenHash(accessToken), at)
}
