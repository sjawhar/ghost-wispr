package cipherclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/sjawhar/envoy/internal/cipher/proof"
	"github.com/sjawhar/envoy/internal/cipher/record"
)

func (t ProjectedToken) ReadPodIdentity(ctx context.Context) (token, uid string, err error) {
	token, _, err = t.Token(ctx)
	if err != nil {
		return "", "", err
	}
	uid, err = projectedPodUID(token)
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", t.Describe(), err)
	}
	return token, uid, nil
}

func (s *AccountSession) registerPod(ctx context.Context) (*accountSession, error) {
	token, uid, err := s.cfg.PodToken.ReadPodIdentity(ctx)
	if err != nil {
		return nil, err
	}
	launcher, err := proof.NewKey()
	if err != nil {
		return nil, err
	}
	request, err := record.Sign(launcher, s.cfg.Broker.Raw(), []record.AuthorizationDetail{{
		Type: record.KindLauncherCredential, Identifier: uid, Service: s.cfg.PodService,
	}}, "", "", nil, s.now())
	if err != nil {
		return nil, fmt.Errorf("sign the pod's launcher request: %w", err)
	}
	body, err := json.Marshal(map[string]string{"token": token, "request": request})
	if err != nil {
		return nil, err
	}
	raw, err := s.call(ctx, http.MethodPost, "/v1/launcher-credentials/token", body, nil)
	if err != nil {
		return nil, fmt.Errorf("log in the pod: %w", err)
	}
	var login struct {
		CredentialID string `json:"credential_id"`
	}
	if err := json.Unmarshal(raw, &login); err != nil || login.CredentialID == "" {
		return nil, errors.New("the broker took the projected token and named no launcher credential")
	}
	key, err := proof.NewKey()
	if err != nil {
		return nil, err
	}
	return s.enroll(ctx, key, launcher, login.CredentialID, map[string]string{
		"kind": "pod", "runtime_id": uid, "pod_token": token, "slot": "session-" + strings.ToLower(rand.Text()),
	})
}

func projectedPodUID(token string) (string, error) {
	header, payload, ok := strings.Cut(token, ".")
	payload, signature, signed := strings.Cut(payload, ".")
	if !ok || !signed || header == "" || signature == "" || strings.Contains(signature, ".") || strings.ContainsAny(token, "\r\n") {
		return "", errors.New("the projected token is not a signed JWT")
	}
	encoding := base64.RawURLEncoding.Strict()
	protected, err := encoding.DecodeString(header)
	if err != nil {
		return "", errors.New("the projected token's header is not base64url")
	}
	if !json.Valid(protected) || bytes.TrimSpace(protected)[0] != '{' {
		return "", errors.New("the projected token's header is not a JSON object")
	}
	if _, err := encoding.DecodeString(signature); err != nil {
		return "", errors.New("the projected token's signature is not base64url")
	}
	raw, err := encoding.DecodeString(payload)
	if err != nil {
		return "", errors.New("the projected token's claims are not base64url")
	}
	var claims struct {
		Subject    string `json:"sub"`
		Kubernetes struct {
			Pod struct {
				UID string `json:"uid"`
			} `json:"pod"`
		} `json:"kubernetes.io"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return "", errors.New("the projected token's claims are not JSON")
	}
	if claims.Subject == "" || claims.Kubernetes.Pod.UID == "" {
		return "", errors.New("the projected token must identify a ServiceAccount and its pod")
	}
	return claims.Kubernetes.Pod.UID, nil
}
