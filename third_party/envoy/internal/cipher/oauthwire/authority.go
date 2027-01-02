package oauthwire

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/sjawhar/envoy/listenerwire/native"
)

const personPodOwner = "theorem-session"

// Authority is the authority of an exchanged token that holds claims and was granted scopes, in the
// one text of native.EncodeTokenAnswer. The answer of the token's trade and its introspection both
// carry it, so that the session and the NATS auth service compute one context id from it for as long
// as the token lives, whatever the broker's settings and rows say later. It fails for a login's own
// token, which no exchange decided, and for an owner, an OnBehalfOf or a Member outside the form, whose
// text the error does not hold.
//
// The scope is the token's project_scope without a narrowing: named for read-named and for a
// delegated token, person for read-person and for consented, none for read-none. It is not the
// scope at the top of the answer, which is OAuth's. read_only is whether the token holds the OAuth
// scope read, and approve_only whether it holds approve without person.
//
// The owner is LegionOwner for a session whose name a Legion daemon holds, theorem-session for a
// person's pod, the binding's for an actor, and absent for every other token.
//
// binding_generation is 0 for every token this broker mints. The member stays in the object
// because Envoy's native contract (native.TokenAnswer) names it, and a reader refuses an object
// without it.
func Authority(claims Claims, scopes []string) (json.RawMessage, error) {
	if claims.BindingGeneration < 0 {
		return nil, fmt.Errorf("oauthwire: binding generation %d is negative", claims.BindingGeneration)
	}
	owner := cmp.Or(claims.LegionOwner, claims.Owner)
	if owner == "" && claims.PersonPod {
		owner = personPodOwner
	}
	return native.EncodeTokenAnswer(native.TokenAnswer{
		Scope:             BaseProjectScope(claims.ProjectScope),
		ReadOnly:          slices.Contains(scopes, ScopeRead),
		ApproveOnly:       slices.Contains(scopes, ScopeApprove) && !slices.Contains(scopes, ScopePerson),
		Projects:          claims.Projects,
		Owner:             owner,
		BindingGeneration: uint64(claims.BindingGeneration),
		OnBehalfOf:        OnBehalfOf(claims.Person, claims.Service, claims.ProjectScope == ProjectScopeConsented, claims.CredentialID),
		Member:            claims.Member,
	})
}
