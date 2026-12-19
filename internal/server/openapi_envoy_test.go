package server

import (
	"encoding/json"
	"testing"
)

// TestOpenAPIEnvoyEventNamesTheBrokerToken fails if the documented publish to
// the Envoy hub inherits the API's own authentication, or names any credential
// but the unit's broker token and none: the unit presents the token when it
// names a broker (GHOST_WISPR_ENVOY_BROKER_URL), and no credential otherwise.
// The control is the document-wide requirement, which the unit's own routes
// keep.
func TestOpenAPIEnvoyEventNamesTheBrokerToken(t *testing.T) {
	data, err := OpenAPISpecJSON()
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Security []map[string][]string `json:"security"`
		Webhooks map[string]struct {
			Post map[string]json.RawMessage `json:"post"`
		} `json:"webhooks"`
		Components struct {
			SecuritySchemes map[string]map[string]string `json:"securitySchemes"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.Security) == 0 {
		t.Fatal("control: the spec requires no credential for the unit's own routes")
	}
	security, ok := spec.Webhooks["envoyEvent"].Post["security"]
	if !ok {
		t.Fatal("the envoyEvent publish inherits the document-wide security requirement")
	}
	if string(security) != `[{"brokerToken":[]},{}]` {
		t.Fatalf("envoyEvent security = %s, want the broker token or none", security)
	}
	if scheme := spec.Components.SecuritySchemes["brokerToken"]; scheme["type"] != "http" || scheme["scheme"] != "DPoP" {
		t.Fatalf("components.securitySchemes.brokerToken = %v, want an http DPoP scheme", scheme)
	}
}
