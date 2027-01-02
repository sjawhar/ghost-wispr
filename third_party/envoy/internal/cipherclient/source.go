package cipherclient

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/googleidentity"
	"github.com/sjawhar/envoy/internal/redact"
)

type Source interface {
	Token(ctx context.Context) (token string, tokenType string, err error)
	Describe() string
}

// ProjectedToken reads a token from the file Path names, again at every trade, since whatever
// writes the file (the kubelet, or a refresher) replaces the token in place before it lapses.
type ProjectedToken struct {
	Path    string
	Setting string
	// TokenType is the subject_token_type the token is sent with. Empty is the Kubernetes type, a
	// pod's projected service-account token; oauthwire.SubjectTokenTypeJWT is a JWT that a broker
	// provider of kind oidc verifies against its configured issuers.
	TokenType string
}

func NewProjectedToken(path string) *ProjectedToken { return &ProjectedToken{Path: path} }

// NewOIDCToken reads a JWT from the file path names and sends it as oauthwire.SubjectTokenTypeJWT.
func NewOIDCToken(path string) *ProjectedToken {
	return &ProjectedToken{Path: path, TokenType: oauthwire.SubjectTokenTypeJWT}
}

func (p *ProjectedToken) Token(context.Context) (string, string, error) {
	data, err := os.ReadFile(p.Path)
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", p.Describe(), redact.File(err))
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", "", fmt.Errorf("%s is empty", p.Describe())
	}
	return token, p.tokenType(), nil
}

func (p *ProjectedToken) Describe() string {
	setting := p.Setting
	if setting == "" {
		setting = MachineTokenFileVar
	}
	if p.tokenType() == oauthwire.SubjectTokenTypeKubernetes {
		return "the projected service-account token " + setting + " names"
	}
	return "the OIDC token " + setting + " names"
}

func (p *ProjectedToken) tokenType() string {
	if p.TokenType == "" {
		return oauthwire.SubjectTokenTypeKubernetes
	}
	return p.TokenType
}

type MetadataIdentity struct {
	Audience   string
	FromBroker bool
}

func NewMetadataIdentity(audience string) *MetadataIdentity {
	return &MetadataIdentity{Audience: audience}
}

func (m *MetadataIdentity) Token(ctx context.Context) (string, string, error) {
	token, err := googleidentity.Token(ctx, m.Audience)
	if err != nil {
		return "", "", err
	}
	return token, oauthwire.SubjectTokenTypeGoogle, nil
}

func (m *MetadataIdentity) Describe() string {
	audience := audienceText(m.Audience)
	if m.FromBroker {
		audience = "the Google exchange audience the broker names"
		if redact.Clean(m.Audience) {
			audience = m.Audience
		}
	}
	described := "this machine's Google identity token for " + audience
	if os.Getenv(googleidentity.MetadataHostVar) != "" {
		described += " (" + googleidentity.MetadataHostVar + " names the metadata server)"
	}
	return described
}

func audienceText(audience string) string {
	if redact.Clean(audience) {
		return audience + " (" + MachineAudienceVar + ")"
	}
	return "the audience " + MachineAudienceVar + " names"
}
