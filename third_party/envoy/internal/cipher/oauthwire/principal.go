package oauthwire

import "strings"

const (
	behindPerson      = "person:"
	behindService     = "service:"
	behindConsented   = "consented:"
	principalNamed    = "named:"
	principalReadOnly = "read:"
)

// OnBehalfOf says who stands behind a token and nothing about its rights: its person, the approved
// sign-in that it was consented from, or its service where it names no person. It is the one source
// of an authority's member on_behalf_of (Authority). It is personal data, so no log line, metric,
// error or message to another session holds it.
func OnBehalfOf(person, service string, consented bool, signIn string) string {
	switch {
	case person == "":
		return behindService + service
	case consented:
		return ConsentedPrincipal(person, signIn)
	}
	return behindPerson + person
}

// ConsentedPrincipal is who stands behind a token that person approved for the sign-in signIn, which
// keeps two sign-ins of one person two.
func ConsentedPrincipal(person, signIn string) string {
	return behindConsented + person + ":" + signIn
}

// Principal is the one text that a listener records and compares for a session: who stands behind it
// and, for a person's token that is held to projects, those projects, marked where it only reads. Its
// inputs are the members on_behalf_of, scope, projects and read_only of the token's authority.
func Principal(onBehalfOf, scope string, projects []string, readOnly bool) string {
	principal := onBehalfOf
	if person, ok := strings.CutPrefix(onBehalfOf, behindPerson); ok && scope != ProjectScopePerson {
		principal = principalNamed + strings.Join(projects, ",") + ":" + person
	}
	if readOnly {
		return principalReadOnly + principal
	}
	return principal
}
