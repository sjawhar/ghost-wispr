package oidc

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

var domainShape = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

const maxDomainLength = 253

func IsDomainName(name string) bool {
	return len(name) <= maxDomainLength && domainShape.MatchString(name)
}

func WorkspaceDomainALabel(entry string) (string, bool) {
	ascii, err := idna.Lookup.ToASCII(entry)
	return ascii, err == nil && entry == strings.ToLower(entry) && IsDomainName(ascii)
}

func DomainNameRefusal(setting, value string) error {
	return fmt.Errorf("%s must be a lowercase domain name such as example.com; got a value of %d characters", setting, utf8.RuneCountInString(value))
}

func OnWorkspaceDomain(at string, workspace []string) bool {
	at = strings.TrimSuffix(at, ".")
	if onAnyDomain(at, workspace) || hasEmptyLabel(at) {
		return true
	}
	if isASCII(at) {
		return false
	}
	ascii, _ := idna.Lookup.ToASCII(at)
	ascii = strings.TrimSuffix(ascii, ".")
	return onAnyDomain(ascii, workspace) || hasEmptyLabel(ascii)
}

func onAnyDomain(at string, domains []string) bool {
	for _, domain := range domains {
		tail := len(at) - len(domain)
		switch {
		case domain == "" || tail < 0:
		case tail == 0 && strings.EqualFold(at, domain):
			return true
		case tail > 0 && at[tail-1] == '.' && strings.EqualFold(at[tail:], domain):
			return true
		}
	}
	return false
}

func hasEmptyLabel(at string) bool {
	return at == "" || strings.HasPrefix(at, ".") || strings.HasSuffix(at, ".") || strings.Contains(at, "..")
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
