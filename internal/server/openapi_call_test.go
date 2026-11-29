package server

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
)

// decodedSpec is OpenAPISpec as a client reads it: encoded and decoded as
// JSON, so every value has a JSON type.
func decodedSpec(t *testing.T) map[string]any {
	t.Helper()
	data, err := OpenAPISpecJSON()
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

// hasScheme reports whether security, a decoded list of security
// requirements, holds one that names scheme.
func hasScheme(security any, scheme string) bool {
	list, _ := security.([]any)
	for _, requirement := range list {
		if r, ok := requirement.(map[string]any); ok {
			if _, named := r[scheme]; named {
				return true
			}
		}
	}
	return false
}

// TestTheOpenAPISpecDocumentsTheAuthorization fails if the OpenAPI spec does
// not say how a caller other than the unit itself or a member's device is
// admitted: a Google ID token for public_url (bearerAuth), which every route
// accepts; or if it lacks /call, the call bridge's link, which admits that
// token alone.
func TestTheOpenAPISpecDocumentsTheAuthorization(t *testing.T) {
	spec := decodedSpec(t)
	if scheme, _ := dig(t, spec, "components", "securitySchemes", "bearerAuth").(map[string]any); scheme["type"] != "http" || scheme["scheme"] != "bearer" {
		t.Errorf("components.securitySchemes.bearerAuth = %v, want an http bearer scheme", scheme)
	}
	paths, _ := spec["paths"].(map[string]any)
	operations := 0
	for path, item := range paths {
		methods, _ := item.(map[string]any)
		for method, op := range methods {
			operations++
			security, set := op.(map[string]any)["security"]
			if !set {
				security = spec["security"]
			}
			if !hasScheme(security, "bearerAuth") {
				t.Errorf("%s %s does not accept a bearer token: its security is %v", method, path, security)
			}
		}
	}
	if operations < 40 {
		t.Fatalf("UNKNOWN: the spec has %d operations, too few to be the API's", operations)
	}
	get, _ := dig(t, spec, "paths", "/call", "get").(map[string]any)
	if get == nil {
		t.Fatal("GET /call is not in the OpenAPI spec")
	}
	if security, _ := json.Marshal(get["security"]); string(security) != `[{"bearerAuth":[]}]` {
		t.Errorf("GET /call's security = %s, want the bearer token alone", security)
	}
	responses, _ := get["responses"].(map[string]any)
	for _, status := range []string{"101", "401", "403", "409", "503"} {
		if _, ok := responses[status]; !ok {
			t.Errorf("GET /call's responses lack %s: %v", status, responses)
		}
	}
}

// TestTheOpenAPISpecDocumentsTheStatusCallAsBuilt fails if the schema of
// GET /api/status's call object does not name exactly the fields call.Status
// gives, at each level, rate_fault and stats included: a field added to the
// status, or a schema field it no longer has, fails it.
func TestTheOpenAPISpecDocumentsTheStatusCallAsBuilt(t *testing.T) {
	built, err := json.Marshal(call.Status{
		State: call.CallLive, Event: "event-1", Link: call.LinkUp, Build: call.BuildRelease,
		LinkVersions: []int{1}, PiLinkVersions: []int{1},
		RateFault: &call.RateFaultReport{SamplesPerSecond: 22050, At: time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)},
		Stats: call.Stats{
			DelayMS:        call.DelayStats{CallToOffice: &call.DelayQuantiles{P50: 1, P99: 2, P999: 3}},
			PingRTTMS:      &call.PingRTT{P50: 1, P999: 2, Max: 3},
			LinkDownGapsMS: []int64{100},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]any
	if err := json.Unmarshal(built, &status); err != nil {
		t.Fatal(err)
	}
	schema, _ := dig(t, decodedSpec(t), "paths", "/api/status", "get", "responses", "200", "content", "application/json", "schema", "properties", "call").(map[string]any)
	if schema == nil {
		t.Fatal("GET /api/status's 200 answer has no schema for call")
	}
	compareFields(t, "call", status, schema)
}

// compareFields fails the test unless schema's properties are exactly the
// keys of value, a decoded JSON object, and so on for each object inside it.
func compareFields(t *testing.T, where string, value map[string]any, schema map[string]any) {
	t.Helper()
	properties, _ := schema["properties"].(map[string]any)
	if got, want := slices.Sorted(maps.Keys(properties)), slices.Sorted(maps.Keys(value)); !slices.Equal(got, want) {
		t.Errorf("%s: the schema names %q, the status gives %q", where, got, want)
		return
	}
	for key, v := range value {
		if inner, ok := v.(map[string]any); ok {
			sub, _ := properties[key].(map[string]any)
			compareFields(t, where+"."+key, inner, sub)
		}
	}
}
