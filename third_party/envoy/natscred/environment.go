package natscred

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/sjawhar/envoy/internal/redact"
)

const (
	NkeySeedFileEnvVar          = "NATS_NKEY_SEED_FILE"
	NkeySeedEnvVar              = "NATS_NKEY_SEED"
	ServiceTokenFileEnvVar      = "NATS_SERVICE_TOKEN_FILE"
	ServiceGoogleAudienceEnvVar = "NATS_SERVICE_GOOGLE_AUDIENCE"
)

// Credential is a process's NATS credential as its settings give it. It holds a seed only where
// SeedVariable names the variable the seed came from: Seed alone is no credential.
type Credential struct {
	Seed         string
	SeedVariable string

	ServiceTokenFile    string
	ServiceTokenFileSet bool

	ServiceGoogleAudience    string
	ServiceGoogleAudienceSet bool

	seedFile string
}

// EnvironmentCredential is the Credential that lookup's four credential variables name: the seed's
// variable is NATS_NKEY_SEED_FILE when it is set, the file winning over NATS_NKEY_SEED as it
// always has. It opens no file.
func EnvironmentCredential(lookup func(string) (string, bool)) Credential {
	var c Credential
	c.ServiceTokenFile, c.ServiceTokenFileSet = lookup(ServiceTokenFileEnvVar)
	c.ServiceGoogleAudience, c.ServiceGoogleAudienceSet = lookup(ServiceGoogleAudienceEnvVar)
	if file, set := lookup(NkeySeedFileEnvVar); set {
		c.SeedVariable, c.seedFile = NkeySeedFileEnvVar, file
	} else if seed, set := lookup(NkeySeedEnvVar); set {
		c.Seed, c.SeedVariable = seed, NkeySeedEnvVar
	}
	return c
}

// Option is the nats.Option a connection presents c with, nil for no credential, and the Keeper a
// service credential runs beside each connection, which its caller starts. A service token
// (ServiceTokenFileEnvVar, ServiceGoogleAudienceEnvVar) is presented through Service; a seed as an
// nkey user (nkey). A process connects as one identity, so a service variable set beside any other
// credential variable is an error naming both, never a choice between them. The service token's
// path is read as it is set, as the environment has always given it, so only an empty one is
// refused as set but empty; the audience and the seed are trimmed, and white space alone is
// refused as set but empty. Neither set is no credential, as every connection was before servers
// required one. It reads credential files but never connects, starts a keeper or asks an issuer
// for a token. No error carries a seed or a token.
func (c Credential) Option() (nats.Option, Keeper, error) {
	if named := c.variables(); len(named) > 1 {
		return nil, nil, fmt.Errorf("%s and %s are both set; a process connects to NATS as one identity, so set one", named[0], named[1])
	}
	switch {
	case c.ServiceTokenFileSet:
		if c.ServiceTokenFile == "" {
			return nil, nil, fmt.Errorf("%s is set but empty", ServiceTokenFileEnvVar)
		}
		reader := ServiceFile(c.ServiceTokenFile, ServiceTokenFileEnvVar)
		if _, err := reader.Read(); err != nil {
			return nil, nil, err
		}
		option, keeper := Service(reader)
		return option, keeper, nil
	case c.ServiceGoogleAudienceSet:
		audience := strings.TrimSpace(c.ServiceGoogleAudience)
		if audience == "" {
			return nil, nil, fmt.Errorf("%s is set but empty", ServiceGoogleAudienceEnvVar)
		}
		option, keeper := Service(ServiceGoogle(audience, ServiceGoogleAudienceEnvVar))
		return option, keeper, nil
	case c.SeedVariable != "":
		option, err := c.nkey()
		return option, nil, err
	}
	return nil, nil, nil
}

func (c Credential) StaticUser() bool {
	return c.SeedVariable != "" && !c.ServiceTokenFileSet && !c.ServiceGoogleAudienceSet
}

func (c Credential) variables() []string {
	var named []string
	if c.ServiceTokenFileSet {
		named = append(named, ServiceTokenFileEnvVar)
	}
	if c.ServiceGoogleAudienceSet {
		named = append(named, ServiceGoogleAudienceEnvVar)
	}
	if c.SeedVariable != "" {
		named = append(named, c.SeedVariable)
	}
	return named
}

// String names the variables c was read from, as "NATS credential from NATS_NKEY_SEED_FILE", or
// "no NATS credential", and never a value: a %v or %+v of c, or of a value that holds it, prints
// neither the seed nor a file's path.
func (c Credential) String() string {
	named := c.variables()
	if len(named) == 0 {
		return "no NATS credential"
	}
	return "NATS credential from " + strings.Join(named, " and ")
}

// GoString is String, so a %#v of c, or of a value that holds it, prints neither the seed nor a
// file's path either.
func (c Credential) GoString() string {
	return c.String()
}

// LogValue is String, so slog.Any of c writes neither the seed nor a file's path.
func (c Credential) LogValue() slog.Value {
	return slog.StringValue(c.String())
}

// MarshalJSON is String as a JSON string: slog's JSON handler, the one logging.NewCloudHandler
// makes, writes a value that holds c, as envoy-dispatch's boot settings hold theirs, through
// encoding/json, which reads no LogValue inside it.
func (c Credential) MarshalJSON() ([]byte, error) {
	return json.Marshal(c.String())
}

func (c Credential) nkey() (nats.Option, error) {
	if c.seedFile == "" {
		seed := strings.TrimSpace(c.Seed)
		if seed == "" {
			return nil, fmt.Errorf("%s is set but empty", c.SeedVariable)
		}
		return nkeyOption(seed, c.SeedVariable)
	}
	contents, err := os.ReadFile(c.seedFile)
	if err != nil {
		return nil, fmt.Errorf("%s names a file that could not be read: %w", c.SeedVariable, redact.File(err))
	}
	seed := strings.TrimSpace(string(contents))
	if seed == "" {
		return nil, fmt.Errorf("%s names %s, which is empty", c.SeedVariable, c.seedFile)
	}
	return nkeyOption(seed, fmt.Sprintf("%s (%s)", c.SeedVariable, c.seedFile))
}

func nkeyOption(seed, source string) (nats.Option, error) {
	user, err := nkeys.FromSeed([]byte(seed))
	if err != nil {
		return nil, fmt.Errorf("%s does not hold a valid nkey seed: %w", source, err)
	}
	public, err := user.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("%s does not hold a valid nkey seed: %w", source, err)
	}
	if !nkeys.IsValidPublicUserKey(public) {
		return nil, fmt.Errorf("%s holds an nkey seed that is not a user's (public key %s)", source, public)
	}
	return nats.Nkey(public, user.Sign), nil
}

func CredentialName(environment func(string) (string, bool)) string {
	c := EnvironmentCredential(environment)
	option, _, err := c.Option()
	switch {
	case err != nil:
		return "an unusable credential (" + err.Error() + ")"
	case option == nil:
		return "no credential"
	case c.ServiceTokenFileSet:
		return "the service token " + ServiceTokenFileEnvVar + " names (" + c.ServiceTokenFile + ")"
	case c.ServiceGoogleAudienceSet:
		return "the Google identity token for the audience " + strings.TrimSpace(c.ServiceGoogleAudience)
	}
	var options nats.Options
	if err := option(&options); err != nil || options.Nkey == "" {
		return "an nkey user whose public key could not be read"
	}
	return "nkey user " + options.Nkey
}
