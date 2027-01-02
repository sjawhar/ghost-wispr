package cipherclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sjawhar/envoy/internal/redact"
)

var tokenFileCut = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,6})?(Z|[+-]\d{2}:\d{2})$`)

var errTokenFileTrade = errors.New("token-file credentials are issued and renewed by the session runtime")

type tokenFile struct {
	path string
	name string
}

func NewTokenFileClient(getenv func(string) string, read bool, asOf string) (*Client, error) {
	if strings.TrimSpace(getenv(IdentityVar)) != IdentityTokenFile {
		return nil, fmt.Errorf("%s must select %s", IdentityVar, IdentityTokenFile)
	}
	path, err := required(getenv, TokenFileVar, IdentityTokenFile)
	if err != nil {
		return nil, err
	}
	defaultName := filepath.Base(path)
	if defaultName == "read.json" || strings.HasPrefix(defaultName, "read-as-of-") && strings.HasSuffix(defaultName, ".json") {
		return nil, fmt.Errorf("%s uses a basename reserved for restricted credentials", TokenFileVar)
	}
	session, err := required(getenv, SessionVar, IdentityTokenFile)
	if err != nil {
		return nil, err
	}
	name := TokenFileVar
	if asOf != "" {
		_, err := time.Parse(time.RFC3339Nano, asOf)
		if !read || err != nil || !tokenFileCut.MatchString(asOf) {
			return nil, errors.New("token-file as-of cut must be an RFC 3339 read cut with at most six fractional digits")
		}
		name = "read-as-of-" + asOf + ".json"
	} else if read {
		name = "read.json"
	}
	if read {
		path = filepath.Join(filepath.Dir(path), name)
	}
	key, err := MachineKey(getenv)
	if err != nil {
		return nil, err
	}
	return &Client{key: key, session: session, now: time.Now, file: &tokenFile{path: path, name: name}}, nil
}

func (f *tokenFile) token(session string, now func() time.Time) (*Token, error) {
	data, err := os.ReadFile(f.path)
	if err != nil {
		return nil, fmt.Errorf("read token file %s: %w", f.name, redact.File(err))
	}
	var file struct {
		AccessToken string    `json:"access_token"`
		TokenType   string    `json:"token_type"`
		Expiry      time.Time `json:"expires_at"`
		Session     string    `json:"session"`
		Path        string    `json:"envoy_path"`
		PathPlace   *int64    `json:"envoy_path_place"`
		PathProblem string    `json:"envoy_path_problem"`
		ListDiffers string    `json:"envoy_list_differs"`
	}
	if err := json.Unmarshal(data, &file); err != nil || !validFileAccessToken(file.AccessToken) || file.TokenType != "DPoP" || file.Expiry.IsZero() || !isPathPlace(file.PathPlace) {
		return nil, fmt.Errorf("token file %s does not hold a DPoP access token with an RFC 3339 expiry", f.name)
	}
	if file.Session != session {
		return nil, fmt.Errorf("token file %s belongs to a different or missing session", f.name)
	}
	if !now().Before(file.Expiry) {
		return nil, fmt.Errorf("token file %s holds an expired token", f.name)
	}
	return &Token{
		AccessToken: file.AccessToken, TokenType: file.TokenType, Expiry: file.Expiry,
		Path: file.Path, PathPlace: file.PathPlace, PathProblem: file.PathProblem, ListDiffers: file.ListDiffers,
	}, nil
}

func validFileAccessToken(token string) bool {
	for i := range len(token) {
		if token[i] <= ' ' || token[i] >= 127 {
			return false
		}
	}
	return token != ""
}
