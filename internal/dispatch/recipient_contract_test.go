package dispatch

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
)

func TestPeopleFiltersNamesAndEmailsWithoutChangingTheRequest(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.routes["/api/v1/people"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("unexpected people request: %s %s auth=%q", r.Method, r.URL.String(), r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`[{"name":"Aditya Rao","email":"rao@example.test"},{"name":"Aditya Shah","email":"shah@example.test"},{"name":null,"email":"mira@example.test"}]`))
	}
	for _, tc := range []struct {
		query string
		want  []Person
	}{
		{"ADITYA", []Person{{Name: "Aditya Rao", Email: "rao@example.test"}, {Name: "Aditya Shah", Email: "shah@example.test"}}},
		{"SHAH@", []Person{{Name: "Aditya Shah", Email: "shah@example.test"}}},
		{"mira", []Person{{Name: "", Email: "mira@example.test"}}},
		{"nobody", []Person{}},
	} {
		got, err := client.People(context.Background(), tc.query)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("People(%q) = %#v, %v; want %#v", tc.query, got, err, tc.want)
		}
	}
}

func TestAskRequiresTheServerToConfirmTheRequestedRecipient(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		success        bool
	}{
		{"matching", `{"id":"a1","waiting_on_person":"ADA@example.test"}`, true},
		{"wrong", `{"id":"a1","waiting_on_person":"other@example.test"}`, false},
		{"missing", `{"id":"a1"}`, false},
		{"null", `{"id":"a1","waiting_on_person":null}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, client := newFakeDispatch(t)
			client.SetActorSource(func() string { return "pi" })
			fake.routes["/api/v1/issues/ABC-1/asks"] = func(w http.ResponseWriter, r *http.Request) {
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["asked_of"] != "ada@example.test" {
					t.Errorf("request = %#v, %v", request, err)
				}
				_, _ = w.Write([]byte(tc.response))
			}
			created, err := client.OpenAsk(context.Background(), "ABC-1", NewAsk{Text: "Question?", AskedOf: "ada@example.test"})
			if (err == nil) != tc.success || (!tc.success && created.Link != "") {
				t.Fatalf("created = %+v, error = %v", created, err)
			}
		})
	}
}

func TestAskUnknownEmailIsRefusedByDispatch(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	fake.routes["/api/v1/issues/ABC-1/asks"] = func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			AskedOf string `json:"asked_of"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.AskedOf != "missing@example.test" {
			t.Errorf("request = %+v, %v", request, err)
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"UNKNOWN_PERSON"}`))
	}
	created, err := client.OpenAsk(context.Background(), "ABC-1", NewAsk{Text: "Question?", AskedOf: "missing@example.test"})
	if err == nil || created.Link != "" {
		t.Fatalf("unknown recipient: %+v, %v", created, err)
	}
}
