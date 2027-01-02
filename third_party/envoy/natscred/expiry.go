package natscred

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type claims struct {
	Issuer  string `json:"iss"`
	Subject string `json:"sub"`
	Email   string `json:"email"`
	Expiry  int64  `json:"exp"`
}

var errNotAJWT = errors.New("natscred: the token is not a JWT whose claims can be read")

func claimsOf(raw string) (claims, error) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 3 {
		return claims{}, errNotAJWT
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return claims{}, errNotAJWT
	}
	var read claims
	if err := json.Unmarshal(payload, &read); err != nil {
		return claims{}, errNotAJWT
	}
	return read, nil
}

// ExpiryOf is when raw, a service token, ends, by its own claim. It verifies nothing.
func ExpiryOf(raw string) (time.Time, error) {
	read, err := claimsOf(raw)
	if err != nil {
		return time.Time{}, err
	}
	if read.Expiry <= 0 {
		return time.Time{}, errors.New("natscred: the token names no expiry")
	}
	return time.Unix(read.Expiry, 0), nil
}

// Identity is the account of raw, a service token: its email where it names one, as Google's does, and else its
// subject. It verifies nothing.
func Identity(raw string) (string, error) {
	_, account, err := IssuerAndAccount(raw)
	return account, err
}

// IssuerAndAccount are who signed raw, a service token, by its own claim, and its Identity. It verifies nothing.
func IssuerAndAccount(raw string) (issuer, account string, err error) {
	read, err := claimsOf(raw)
	if err != nil {
		return "", "", err
	}
	if account = cmp.Or(read.Email, read.Subject); account == "" {
		return "", "", errors.New("natscred: the token names no account")
	}
	return read.Issuer, account, nil
}
