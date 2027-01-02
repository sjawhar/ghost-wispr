package record

import (
	"errors"
	"net/url"
	"strings"
	"time"
)

var ErrBodyIDMismatch = errors.New("stored body does not reproduce its own id")

func VerifyBodyReproducesID(canonical, recordID string) (Body, error) {
	body, err := ParseBody(canonical)
	if err != nil {
		return Body{}, err
	}
	if body.ID() != recordID {
		return Body{}, ErrBodyIDMismatch
	}
	return body, nil
}

func VerifyStoredRequestObject(compact, audience, edgeAudience string, skew time.Duration, createdAt time.Time) (RequestObject, error) {
	names := func(aud, address string) bool { return aud == address || SameOrigin(aud, address) }
	return verifyRequestObject(compact, func(aud string, details []AuthorizationDetail) bool {
		if names(aud, audience) {
			return true
		}
		return edgeAudience != "" && len(details) > 0 && details[0].Type == KindLauncherCredential && names(aud, edgeAudience)
	}, skew, createdAt)
}

func SameOrigin(a, b string) bool {
	x, ok := origin(a)
	if !ok {
		return false
	}
	y, ok := origin(b)
	return ok && x == y
}

var defaultPorts = map[string]string{"http": ":80", "https": ":443"}

func origin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || defaultPorts[u.Scheme] == "" || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	return u.Scheme + "://" + strings.TrimSuffix(strings.ToLower(u.Host), defaultPorts[u.Scheme]), true
}
