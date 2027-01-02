package cipheraddr

import (
	"net/url"
	"regexp"
	"strings"
)

const AirlockProxyUser = "agent-secrets"

func NamesAirlockProxy(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed.User == nil {
		return false
	}
	user := parsed.User.Username()
	return user == AirlockProxyUser || strings.HasPrefix(user, AirlockProxyUser+"+")
}

var callerPart = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func AirlockProxyUserFor(session, machine, invocation string) string {
	parts := []string{session, machine, invocation}
	if session == "" && machine == "" && invocation == "" {
		return AirlockProxyUser
	}
	for i, part := range parts {
		if !callerPart.MatchString(part) {
			parts[i] = ""
		}
	}
	return AirlockProxyUser + "+" + strings.Join(parts, "+")
}

func AirlockProxyCaller(user string) (session, machine, invocation string, ok bool) {
	if user == AirlockProxyUser {
		return "", "", "", true
	}
	rest, found := strings.CutPrefix(user, AirlockProxyUser+"+")
	if !found {
		return "", "", "", false
	}
	parts := strings.SplitN(rest, "+", 4)
	if len(parts) != 3 {
		return "", "", "", false
	}
	for _, part := range parts {
		if part != "" && !callerPart.MatchString(part) {
			return "", "", "", false
		}
	}
	return parts[0], parts[1], parts[2], true
}
