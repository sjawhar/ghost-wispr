package cipherclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"cloud.google.com/go/auth/credentials"
	"github.com/googleapis/enterprise-certificate-proxy/client/util"

	"github.com/sjawhar/envoy/cipheraddr"
	"github.com/sjawhar/envoy/internal/cipher/oauthwire"
	"github.com/sjawhar/envoy/internal/googleidentity"
	"github.com/sjawhar/envoy/internal/oauthrefusal"
	"github.com/sjawhar/envoy/internal/redact"
)

const (
	credentialsFileVar   = "GOOGLE_APPLICATION_CREDENTIALS"
	certificateConfigVar = "GOOGLE_API_CERTIFICATE_CONFIG"
)

type Skipped struct {
	Source, Reason string
}

func DetectMachineIdentity(ctx context.Context, audience string) (Source, []Skipped, error) {
	var skipped []Skipped
	skip := func(source, reason string) { skipped = append(skipped, Skipped{Source: source, Reason: reason}) }

	if found, reason, err := externalAccountFor(audience); err != nil {
		return nil, skipped, err
	} else if found != nil {
		return found, skipped, nil
	} else {
		skip("credentials file", reason)
	}

	if _, err := googleidentity.Probe(ctx); errors.Is(err, googleidentity.ErrNoMetadataServer) {
		skip("metadata server", "no Google metadata server")
		return nil, skipped, nil
	} else if err != nil {
		return nil, skipped, err
	}
	return &MetadataIdentity{Audience: audience, FromBroker: true}, skipped, nil
}

func externalAccountFor(audience string) (Source, string, error) {
	file := os.Getenv(credentialsFileVar)
	if file == "" {
		return nil, credentialsFileVar + " is unset", nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, "", fmt.Errorf("read the credentials file %s names: %w", credentialsFileVar, redact.File(err))
	}
	var head struct {
		Type          string `json:"type"`
		Impersonation string `json:"service_account_impersonation_url"`
	}
	if json.Unmarshal(data, &head) != nil {
		return nil, "", fmt.Errorf("the credentials file %s names is not JSON", credentialsFileVar)
	}
	if head.Type != string(credentials.ExternalAccount) || head.Impersonation == "" {
		kind := "another kind of"
		if credentialKinds[head.Type] {
			kind = fmt.Sprintf("a %q", head.Type)
		}
		return nil, fmt.Sprintf("the credentials file %s names is %s credential, not an external_account with a service account to act as", credentialsFileVar, kind), nil
	}
	if repeated, err := repeatsKey(data, credentialFieldsType); err != nil {
		return nil, "", fmt.Errorf("the credentials file %s names is not JSON", credentialsFileVar)
	} else if repeated {
		return nil, "", errCredentialRepeatsKey
	}
	if err := proxiedLocalhostField(data); err != nil {
		return nil, "", fmt.Errorf("the credentials file %s names: %w", credentialsFileVar, err)
	}
	account := impersonatedAccount(head.Impersonation)
	if account == "" {
		return nil, "", fmt.Errorf("the credentials file %s names has a service_account_impersonation_url that names no service account", credentialsFileVar)
	}
	return &ExternalAccountIdentity{CredentialsJSON: data, ServiceAccount: account, Audience: audience, HTTP: HTTPClient()}, "", nil
}

var credentialKinds = map[string]bool{
	string(credentials.ServiceAccount): true, string(credentials.AuthorizedUser): true, string(credentials.ExternalAccount): true,
	string(credentials.ExternalAccountAuthorizedUser): true, string(credentials.ImpersonatedServiceAccount): true,
	string(credentials.GDCHServiceAccount): true,
}

func impersonatedAccount(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	account, _, _ := strings.Cut(path.Base(u.Path), ":")
	if account == "." || account == "/" {
		return ""
	}
	return account
}

type ExternalAccountIdentity struct {
	CredentialsJSON   []byte
	ServiceAccount    string
	Audience          string
	HTTP              *http.Client
	IAMCredentialsURL string
}

func (e *ExternalAccountIdentity) Describe() string {
	audience := "the Google exchange audience the broker names"
	if redact.Clean(e.Audience) {
		audience = e.Audience
	}
	return "a Google identity token for " + audience + " minted as " + e.account() + " through the external_account credential " + credentialsFileVar + " names"
}

func (e *ExternalAccountIdentity) account() string {
	return ServiceAccountWords(e.ServiceAccount, credentialsFileVar)
}

var errCredentialUnread = errors.New("the external_account credential " + credentialsFileVar + " names is not one this client reads")

var errCredentialRepeatsKey = errors.New("the credentials file " + credentialsFileVar + " names repeats a key, which Google's library could read as another credential than this client does")

func (e *ExternalAccountIdentity) Token(ctx context.Context) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*poolTimeout)
	defer cancel()
	if repeated, err := repeatsKey(e.CredentialsJSON, credentialFieldsType); err != nil {
		return "", "", errCredentialUnread
	} else if repeated {
		return "", "", errCredentialRepeatsKey
	}
	credential := e.CredentialsJSON
	fields, err := readCredentialFields(credential)
	if err != nil {
		return "", "", errCredentialUnread
	}
	certified := fields.certificate() != nil
	answered := &oauthrefusal.Recorder{}
	options := &credentials.DetectOptions{Scopes: []string{poolScope}, Logger: slog.New(slog.DiscardHandler)}
	if !certified {
		options.Client = oauthrefusal.Client(e.HTTP, answered)
	} else {
		if credential, err = withoutImpersonation(credential); err != nil {
			return "", "", errCredentialUnread
		}
		if fields, err = readCredentialFields(credential); err != nil || fields.certificate() == nil {
			return "", "", errCredentialUnread
		}
		if reason := certificateFailure(*fields.certificate()); reason != "" {
			return "", "", e.mintFailure(certified, reason)
		}
	}
	creds, err := credentials.NewCredentialsFromJSON(credentials.ExternalAccount, credential, options)
	if err != nil {
		if reason := credentialFileFailure(fields); reason != "" {
			return "", "", e.mintFailure(certified, reason)
		}
		return "", "", errCredentialUnread
	}
	access, err := creds.Token(ctx)
	if err != nil {
		return "", "", e.mintFailure(certified, externalAccountFailure(fields, answered, err))
	}
	if access.Value == "" {
		return "", "", e.mintFailure(certified, "the exchange answered no access token")
	}
	token, err := generateIDToken(ctx, e.HTTP, e.IAMCredentialsURL, e.ServiceAccount, e.account(), e.Audience, access.Value)
	if err != nil {
		return "", "", err
	}
	return token, oauthwire.SubjectTokenTypeGoogle, nil
}

func (e *ExternalAccountIdentity) mintFailure(certified bool, reason string) error {
	if certified {
		return fmt.Errorf("mint a federated access token with the external_account credential %s names, to act as %s: %s", credentialsFileVar, e.account(), reason)
	}
	return fmt.Errorf("mint an access token as %s with the external_account credential %s names: %s", e.account(), credentialsFileVar, reason)
}

func withoutImpersonation(credential []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(credential, &fields); err != nil {
		return nil, err
	}
	for key := range fields {
		if strings.EqualFold(key, "service_account_impersonation_url") {
			delete(fields, key)
		}
	}
	return json.Marshal(fields)
}

type credentialFields struct {
	Type                     string                 `json:"type"`
	ClientID                 string                 `json:"client_id"`
	ClientSecret             string                 `json:"client_secret"`
	Audience                 string                 `json:"audience"`
	SubjectTokenType         string                 `json:"subject_token_type"`
	Impersonation            string                 `json:"service_account_impersonation_url"`
	TokenURL                 string                 `json:"token_url"`
	Source                   *credentialSource      `json:"credential_source,omitempty"`
	TokenInfoURL             string                 `json:"token_info_url"`
	ImpersonationLifetime    *impersonationLifetime `json:"service_account_impersonation,omitempty"`
	QuotaProjectID           string                 `json:"quota_project_id"`
	WorkforcePoolUserProject string                 `json:"workforce_pool_user_project"`
	UniverseDomain           string                 `json:"universe_domain"`
}

var credentialFieldsType = reflect.TypeFor[credentialFields]()

type credentialSource struct {
	File                        string             `json:"file"`
	URL                         string             `json:"url"`
	Headers                     map[string]string  `json:"headers"`
	Executable                  *executableSource  `json:"executable,omitempty"`
	Certificate                 *certificateSource `json:"certificate"`
	EnvironmentID               string             `json:"environment_id"`
	RegionURL                   string             `json:"region_url"`
	RegionalCredVerificationURL string             `json:"regional_cred_verification_url"`
	CredVerificationURL         string             `json:"cred_verification_url"`
	IMDSv2SessionTokenURL       string             `json:"imdsv2_session_token_url"`
	Format                      *subjectFormat     `json:"format,omitempty"`
}

type executableSource struct {
	Command       string `json:"command"`
	TimeoutMillis int    `json:"timeout_millis"`
	OutputFile    string `json:"output_file"`
}

type subjectFormat struct {
	Type                  string `json:"type"`
	SubjectTokenFieldName string `json:"subject_token_field_name"`
}

type impersonationLifetime struct {
	TokenLifetimeSeconds int `json:"token_lifetime_seconds"`
}

func readCredentialFields(credential []byte) (credentialFields, error) {
	var fields credentialFields
	err := json.Unmarshal(credential, &fields)
	return fields, err
}

func (f credentialFields) certificate() *certificateSource {
	if f.Source == nil {
		return nil
	}
	return f.Source.Certificate
}

func (f credentialFields) file() string {
	if f.Source == nil {
		return ""
	}
	return f.Source.File
}

type certificateSource struct {
	Config     string `json:"certificate_config_location"`
	UseDefault bool   `json:"use_default_certificate_config"`
	TrustChain string `json:"trust_chain_path"`
}

func externalAccountFailure(fields credentialFields, answered *oauthrefusal.Recorder, err error) string {
	if reason := credentialFileFailure(fields); reason != "" {
		return reason
	}
	token := fields.TokenURL
	if token == "" {
		token = defaultTokenURL
	}
	tokenURL, _ := url.Parse(token)
	status, body, host := answered.Status, answered.Answer(), answered.Host
	if status == 0 && fields.certificate() != nil && tokenURL != nil {
		if quoted := libraryAnswer.FindStringSubmatch(err.Error()); quoted != nil {
			status, _ = strconv.Atoi(quoted[1])
			body, host = []byte(quoted[2]), tokenURL.Host
		}
	}
	if status/100 <= 2 {
		return redact.Class(err).Error()
	}
	service := "the subject token source its credential_source names"
	switch {
	case host == "sts.googleapis.com" || host == "sts.mtls.googleapis.com":
		service = "Google's security token service"
	case host == "iamcredentials.googleapis.com":
		service = "IAM Credentials"
	case tokenURL != nil && host == tokenURL.Host:
		service = "the token service the credential names"
	}
	return service + ": " + redact.Answered(status, body)
}

var libraryAnswer = regexp.MustCompile(`(?s)\Acredentials: status code ([0-9]{3}): (.*)\z`)

const defaultTokenURL = "https://sts.googleapis.com/v1/token"

func credentialFileFailure(fields credentialFields) string {
	if file := fields.file(); file != "" {
		if err := opens(file); err != nil {
			return "read the subject token file its credential_source names: " + redact.File(err).Error()
		}
	}
	if certificate := fields.certificate(); certificate != nil {
		return certificateFailure(*certificate)
	}
	return ""
}

func CredentialsFileFailure(credential []byte) string {
	const unread = "it is not an external_account credential that Google's library reads"
	if !json.Valid(credential) {
		return ""
	}
	if err := proxiedLocalhostField(credential); err != nil {
		return err.Error()
	}
	var kind struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(credential, &kind) != nil || kind.Type != string(credentials.ExternalAccount) {
		return ""
	}
	if repeated, err := repeatsKey(credential, credentialFieldsType); err != nil {
		return unread
	} else if repeated {
		return "it repeats a key, which Google's library could read as another credential than this client does"
	}
	fields, err := readCredentialFields(credential)
	if err != nil {
		return unread
	}
	if fields.certificate() == nil {
		return ""
	}
	return certificateFailure(*fields.certificate())
}

const otherCredentialField = "one of its other fields"

var credentialAddressFields = map[string]bool{
	"auth_uri": true, "token_uri": true, "auth_provider_x509_cert_url": true, "client_x509_cert_url": true,
	"token_url": true, "token_info_url": true, "revoke_url": true, "service_account_impersonation_url": true,
	"credential_source": true, "credential_source.url": true, "credential_source.region_url": true,
	"credential_source.regional_cred_verification_url": true, "credential_source.imdsv2_session_token_url": true,
	"source_credentials": true,
}

func credentialField(parent, key string) string {
	field := key
	if within, found := strings.CutPrefix(parent, "its "); found {
		field = within + "." + key
	}
	if parent != otherCredentialField && credentialAddressFields[strings.TrimPrefix(field, "source_credentials.")] {
		return "its " + field
	}
	return otherCredentialField
}

func proxiedLocalhostField(credential []byte) error {
	dec := json.NewDecoder(bytes.NewReader(credential))
	dec.UseNumber()
	refusal, _ := proxiedLocalhostIn(dec, "")
	return refusal
}

func proxiedLocalhostIn(dec *json.Decoder, field string) (refusal, unread error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if text, ok := token.(string); ok {
		return cipheraddr.New(text).RefuseProxiedLocalhost(field), nil
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil, nil
	}
	for dec.More() {
		in := field
		if delim == '{' {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			in = credentialField(field, key.(string))
		}
		if refusal, err := proxiedLocalhostIn(dec, in); refusal != nil || err != nil {
			return refusal, err
		}
	}
	_, err = dec.Token()
	return nil, err
}

func certificateFailure(source certificateSource) string {
	var chain []byte
	if source.TrustChain != "" {
		var err error
		if chain, err = os.ReadFile(source.TrustChain); err != nil {
			return "read the trust chain its credential_source names: " + redact.File(err).Error()
		}
	}
	if source.Config != "" && source.UseDefault {
		return "its credential_source names a certificate configuration and asks for the default one too, which Google's library refuses"
	}
	config, what := source.Config, "the certificate configuration its credential_source names"
	if config == "" && source.UseDefault {
		config, what = util.GetConfigFilePathFromEnv(), "the default certificate configuration "+certificateConfigVar+" names"
		if config == "" {
			config, what = util.GetDefaultConfigFilePath(), "gcloud's default certificate configuration"
		}
	}
	if config == "" {
		return ""
	}
	data, err := os.ReadFile(config)
	if err != nil {
		return "read " + what + ": " + redact.File(err).Error()
	}
	if repeated, err := repeatsKey(data, certificateConfigType); err != nil {
		return what + " is not JSON"
	} else if repeated {
		return what + " repeats a key"
	}
	var parsed certificateConfig
	if json.Unmarshal(data, &parsed) != nil {
		return what + " is not JSON"
	}
	workload := parsed.CertConfigs.Workload
	if workload == nil || workload.CertPath == "" || workload.KeyPath == "" {
		return what + " holds no workload certificate and private key"
	}
	cert, err := os.ReadFile(workload.CertPath)
	if err != nil {
		return "read the certificate its certificate configuration names: " + redact.File(err).Error()
	}
	key, err := os.ReadFile(workload.KeyPath)
	if err != nil {
		return "read the private key its certificate configuration names: " + redact.File(err).Error()
	}
	leaf := pemCertificate(cert)
	if leaf == nil {
		return "the certificate its certificate configuration names is not a PEM certificate"
	}
	if _, err := tls.X509KeyPair(cert, key); err != nil {
		return "the private key its certificate configuration names is not the certificate's PEM private key"
	}
	return trustChainFailure(chain, leaf)
}

type certificateConfig struct {
	CertConfigs struct {
		Workload *struct {
			CertPath string `json:"cert_path"`
			KeyPath  string `json:"key_path"`
		} `json:"workload"`
	} `json:"cert_configs"`
}

var certificateConfigType = reflect.TypeFor[certificateConfig]()

func pemCertificate(data []byte) *x509.Certificate {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return certificate
}

const pemCertificateHeader = "-----BEGIN CERTIFICATE-----"

func trustChainFailure(chain []byte, leaf *x509.Certificate) string {
	read := 0
	for _, block := range strings.Split(string(chain), pemCertificateHeader) {
		if block = strings.TrimSpace(block); block == "" {
			continue
		}
		certificate := pemCertificate([]byte(pemCertificateHeader + "\n" + block))
		if certificate == nil {
			return "the trust chain its credential_source names is not PEM certificates"
		}
		if read > 0 && bytes.Equal(certificate.Raw, leaf.Raw) {
			return "the trust chain its credential_source names holds the certificate below its top"
		}
		read++
	}
	return ""
}

func opens(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		return &fs.PathError{Op: "read", Path: path, Err: syscall.EISDIR}
	}
	return nil
}

func repeatsKey(data []byte, schema reflect.Type) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if repeated, err := repeatsIn(dec, schema); err != nil || repeated {
		return repeated, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return false, errors.New("more than one JSON value")
	}
	return false, nil
}

func repeatsIn(dec *json.Decoder, schema reflect.Type) (bool, error) {
	token, err := dec.Token()
	if err == io.EOF {
		return false, io.ErrUnexpectedEOF
	}
	if err != nil {
		return false, err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return false, nil
	}
	for schema != nil && schema.Kind() == reflect.Pointer {
		schema = schema.Elem()
	}
	seen := map[string]bool{}
	for dec.More() {
		value := schema
		if delim == '{' {
			token, err := dec.Token()
			if err != nil {
				return false, err
			}
			key, _ := token.(string)
			place, in, decoded := placeOf(schema, key)
			if decoded {
				if seen[place] {
					return true, nil
				}
				seen[place] = true
			}
			value = in
		} else if schema != nil && (schema.Kind() == reflect.Slice || schema.Kind() == reflect.Array) {
			value = schema.Elem()
		} else if schema == nil || schema.Kind() != reflect.Interface {
			value = nil
		}
		if repeated, err := repeatsIn(dec, value); err != nil || repeated {
			return repeated, err
		}
	}
	_, err = dec.Token()
	return false, err
}

func placeOf(schema reflect.Type, key string) (place string, value reflect.Type, decoded bool) {
	if schema == nil {
		return "", nil, false
	}
	switch schema.Kind() {
	case reflect.Struct:
		folded := foldKey(key)
		for i := range schema.NumField() {
			field := schema.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "" {
				name = field.Name
			}
			if foldKey(name) == folded {
				return name, field.Type, true
			}
		}
		return "", nil, false
	case reflect.Map:
		return key, schema.Elem(), true
	case reflect.Interface:
		return key, schema, true
	}
	return "", nil, false
}

func foldKey(key string) string {
	var folded strings.Builder
	for _, r := range key {
		if r < utf8.RuneSelf {
			if 'a' <= r && r <= 'z' {
				r -= 'a' - 'A'
			}
			folded.WriteRune(r)
			continue
		}
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				r = next
				break
			}
			r = next
		}
		folded.WriteRune(r)
	}
	return folded.String()
}
