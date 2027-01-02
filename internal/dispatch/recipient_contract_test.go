package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"
)

func TestPeopleFiltersNamesAndEmailsWithoutChangingTheRequest(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.routes["/api/v2/users"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RawQuery != "limit=200" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("unexpected people request: %s %s auth=%q", r.Method, r.URL.String(), r.Header.Get("Authorization"))
		}
		// Dispatch lists people sorted by email; name is null until a sign-in supplies one.
		_, _ = w.Write([]byte(`{"items":[{"login":"mira@example.test","name":null},{"login":"rao@example.test","name":"Aditya Rao"},{"login":"shah@example.test","name":"Aditya Shah"}],"total":3,"limit":200,"offset":0}`))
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

func TestPeopleWithoutNamesMatchOnlyEmailLocalParts(t *testing.T) {
	fake, client := newFakeDispatch(t)
	fake.routes["/api/v2/users"] = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"login":"river@domain.example","name":null}],"total":1,"limit":200,"offset":0}`))
	}
	for _, tc := range []struct {
		query string
		want  []Person
	}{
		{"domain", []Person{}},
		{"RIVER", []Person{{Name: "", Email: "river@domain.example"}}},
		{"river@domain.example", []Person{{Name: "", Email: "river@domain.example"}}},
	} {
		got, err := client.People(context.Background(), tc.query)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("People(%q) = %#v, %v; want %#v", tc.query, got, err, tc.want)
		}
	}
}

func TestCreateIssueRequiresExplicitNullAssigneeAndRoute(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		success        bool
	}{
		{"unassigned", `{"key":"ABC-2","assignee":null,"route":null}`, true},
		{"assigned", `{"key":"ABC-2","assignee":"owner@example.test","route":null}`, false},
		{"routed", `{"key":"ABC-2","assignee":null,"route":"session:worker"}`, false},
		{"missing assignee", `{"key":"ABC-2","route":null}`, false},
		{"missing route", `{"key":"ABC-2","assignee":null}`, false},
		{"missing both", `{"key":"ABC-2"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, client := newFakeDispatch(t)
			client.SetActorSource(func() string { return "pi" })
			fake.routes["/api/v2/issues"] = func(w http.ResponseWriter, r *http.Request) {
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["unassigned"] != true {
					t.Errorf("request = %#v, %v", request, err)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(tc.response))
			}
			created, err := client.CreateIssue(context.Background(), NewIssue{Project: "ABC", Title: "work"})
			if (err == nil) != tc.success || (!tc.success && !errors.Is(err, ErrAssigned)) || created.Key != "ABC-2" || created.Link != "dispatch://ABC-2" {
				t.Fatalf("created = %+v, error = %v", created, err)
			}
		})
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
			fake.routes["/api/v2/issues/ABC-1/asks"] = func(w http.ResponseWriter, r *http.Request) {
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["asked_of"] != "ada@example.test" {
					t.Errorf("request = %#v, %v", request, err)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(tc.response))
			}
			created, err := client.OpenAsk(context.Background(), "ABC-1", NewAsk{Text: "Question?", AskedOf: "ada@example.test"})
			if (err == nil) != tc.success || created.Link != "dispatch://ABC-1/ask/a1" {
				t.Fatalf("created = %+v, error = %v", created, err)
			}
		})
	}
}

func TestAskUnknownEmailIsRefusedByDispatch(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	fake.routes["/api/v2/issues/ABC-1/asks"] = func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			AskedOf string `json:"asked_of"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.AskedOf != "missing@example.test" {
			t.Errorf("request = %+v, %v", request, err)
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"ASSIGNEE_NOT_ALLOWED","error":"no person has signed in with that email"}`))
	}
	created, err := client.OpenAsk(context.Background(), "ABC-1", NewAsk{Text: "Question?", AskedOf: "missing@example.test"})
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Status != http.StatusBadRequest || refusal.Code != "ASSIGNEE_NOT_ALLOWED" || created != (Created{}) {
		t.Fatalf("unknown recipient: %+v, %v", created, err)
	}
}

func TestCreateIssueRefusedAsInvalidCreatesNothing(t *testing.T) {
	fake, client := newFakeDispatch(t)
	client.SetActorSource(func() string { return "pi" })
	fake.routes["/api/v2/issues"] = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"INVALID_ISSUE","error":"unassigned cannot be combined with an assignee"}`))
	}
	created, err := client.CreateIssue(context.Background(), NewIssue{Project: "ABC", Title: "work"})
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Status != http.StatusBadRequest || refusal.Code != "INVALID_ISSUE" || created != (Created{}) {
		t.Fatalf("invalid issue: %+v, %v", created, err)
	}
}
