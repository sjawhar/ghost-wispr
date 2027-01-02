package oidc

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

type NamedIssuer struct {
	Name, URL string
}

var issuerNamePattern = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

func ParseNamedIssuers(setting, value string) ([]NamedIssuer, error) {
	if value == "" {
		return nil, nil
	}
	texts := strings.Split(value, ",")
	var issuers []NamedIssuer
	for i, text := range texts {
		text = strings.TrimSpace(text)
		entry := fmt.Sprintf("%s entry %d", setting, i+1)
		name, issuer, named := strings.Cut(text, "=")
		switch {
		case text == "":
			return nil, issuerForm(entry)
		case !named || strings.Contains(name, ":"):
			if len(texts) > 1 {
				return nil, fmt.Errorf("%s gives its issuer no name beside other entries: with more than one issuer, each entry is <name>=<issuer URL>, so an entry of another setting can name it", entry)
			}
			if err := IssuerRefusal(setting, text); err != nil {
				return nil, err
			}
			return []NamedIssuer{{URL: text}}, nil
		}
		if err := IssuerRefusal(entry, issuer); err != nil {
			return nil, err
		}
		if !issuerNamePattern.MatchString(name) || !httpURL(issuer) {
			return nil, issuerForm(entry)
		}
		for j, other := range issuers {
			if other.Name == name {
				return nil, fmt.Errorf("%s entries %d and %d give the name %s to two issuers; a name is one issuer, so give each issuer its own", setting, j+1, i+1, name)
			}
			if other.URL == issuer {
				return nil, fmt.Errorf("%s entries %d and %d name one issuer URL, as %s and as %s; each issuer is one entry, so name it once", setting, j+1, i+1, other.Name, name)
			}
		}
		issuers = append(issuers, NamedIssuer{Name: name, URL: issuer})
	}
	return issuers, nil
}

func issuerForm(entry string) error {
	return fmt.Errorf("%s must be <name>=<issuer URL>, the name lowercase letters, digits and hyphens, at most 64, and the URL absolute http(s): the setting is one issuer URL or comma-separated such entries", entry)
}

func httpURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

func IssuerNames(issuers []NamedIssuer) string {
	names := make([]string, 0, len(issuers))
	for _, issuer := range issuers {
		names = append(names, issuer.Name)
	}
	return strings.Join(names, ", ")
}

func IssuerName(issuers []NamedIssuer, url *string) (name string, ok bool) {
	switch {
	case url == nil && len(issuers) == 0:
		return "", true
	case url == nil:
		return issuers[0].Name, true
	}
	for _, issuer := range issuers {
		if issuer.URL == *url {
			return issuer.Name, true
		}
	}
	return "", false
}

func NamesIssuer(names []string, issuer string) bool {
	if len(names) == 0 {
		return issuer == ""
	}
	return slices.Contains(names, issuer)
}

type IssuerSet struct {
	entries []issuerEntry
}

type issuerEntry struct {
	issuer NamedIssuer
	keys   *discovery[*Keys]
}

func NewIssuerSet(issuers []NamedIssuer, failureSpacing time.Duration, options ...LazyOption) *IssuerSet {
	settings := lazyOptionsOf(options)
	set := &IssuerSet{entries: make([]issuerEntry, 0, len(issuers))}
	for _, issuer := range issuers {
		set.entries = append(set.entries, issuerEntry{
			issuer: issuer,
			keys: newDiscovery(issuer.URL, func(ctx context.Context) (*Keys, error) {
				keys, err := newKeys(ctx, issuer.URL, settings.arm)
				if err != nil {
					return nil, err
				}
				keys.FailureSpacing = failureSpacing
				return keys, nil
			}, settings),
		})
	}
	return set
}

func (s *IssuerSet) Key(ctx context.Context, issuer, kid, alg string) (crypto.PublicKey, error) {
	entry, err := s.entry(issuer)
	if err != nil {
		return nil, err
	}
	keys, err := entry.keys.discover(ctx)
	if err != nil {
		return nil, err
	}
	key, err := keys.Key(ctx, kid, alg)
	if errors.Is(err, ErrKeySet) {
		return nil, fmt.Errorf("%w: %w", ErrIssuerUnavailable, err)
	}
	return key, err
}

func (s *IssuerSet) entry(url string) (issuerEntry, error) {
	for _, entry := range s.entries {
		if entry.issuer.URL == url {
			return entry, nil
		}
	}
	return issuerEntry{}, fmt.Errorf("%w: %q, which no issuer of the set names", ErrIssuer, url)
}

type IssuerRead struct {
	Issuer NamedIssuer
	Read   bool
}

func (s *IssuerSet) Boot(ctx context.Context) []IssuerRead {
	reads := make([]IssuerRead, len(s.entries))
	var wg sync.WaitGroup
	for i, entry := range s.entries {
		reads[i].Issuer = entry.issuer
		wg.Go(func() {
			attempt, cancel := entry.keys.attemptContext(ctx)
			defer cancel()
			_, err := entry.keys.discover(attempt)
			reads[i].Read = err == nil
		})
	}
	wg.Wait()
	return reads
}

func (s *IssuerSet) Run(ctx context.Context, read func(NamedIssuer)) {
	var wg sync.WaitGroup
	for _, entry := range s.entries {
		if entry.keys.done() {
			continue
		}
		wg.Go(func() {
			entry.keys.run(ctx)
			if entry.keys.done() {
				read(entry.issuer)
			}
		})
	}
	wg.Wait()
}

type VerifierSet struct {
	entries []verifierEntry
}

type verifierEntry struct {
	name     string
	verifier *LazyVerifier
}

func NewVerifierSet(issuers []NamedIssuer, audience string, options ...LazyOption) *VerifierSet {
	set := &VerifierSet{entries: make([]verifierEntry, len(issuers))}
	for i, issuer := range issuers {
		set.entries[i] = verifierEntry{name: issuer.Name, verifier: NewLazyVerifier(issuer.URL, audience, options...)}
	}
	return set
}

func (s *VerifierSet) Verify(ctx context.Context, raw string) (string, Claims, error) {
	return s.VerifyClaims(ctx, raw)
}

// VerifyClaims is Verify that also decodes the verified payload into each of into, as
// LazyVerifier.VerifyClaims does, such as a projected token's jti and its pod's uid.
func (s *VerifierSet) VerifyClaims(ctx context.Context, raw string, into ...any) (string, Claims, error) {
	iss, err := UnverifiedIssuer(raw)
	if err != nil {
		return "", Claims{}, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	for _, entry := range s.entries {
		if issuerNamed(entry.verifier.discovery.issuer, iss) {
			claims, err := entry.verifier.VerifyClaims(ctx, raw, into...)
			return entry.name, claims, err
		}
	}
	return "", Claims{}, fmt.Errorf("%w: its iss names no issuer of the set", ErrIssuer)
}

func (s *VerifierSet) Discover(ctx context.Context) error {
	errs := make([]error, len(s.entries))
	var wg sync.WaitGroup
	for i, entry := range s.entries {
		wg.Go(func() { errs[i] = entry.verifier.Discover(ctx) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (s *VerifierSet) Discovered() bool {
	return !slices.ContainsFunc(s.entries, func(entry verifierEntry) bool { return !entry.verifier.Discovered() })
}

func (s *VerifierSet) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, entry := range s.entries {
		wg.Go(func() { entry.verifier.Run(ctx) })
	}
	wg.Wait()
}
