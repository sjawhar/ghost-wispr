package tools

import (
	"context"
	"reflect"
	"testing"
)

func TestSetAnswersAnUnknownFunctionWithAnError(t *testing.T) {
	result := New(&Config{}).Run(context.Background(), Call{Name: "does_not_exist"})
	if result.Status != Status("error") {
		t.Fatalf("Run unknown function status = %q, want %q", result.Status, Status("error"))
	}
}

func TestFunctionsAreSortedByNameAndUnique(t *testing.T) {
	set := &Set{handlers: map[string]handler{
		"later":     {function: Function{Name: "zebra"}},
		"first":     {function: Function{Name: "alpha"}},
		"same-name": {function: Function{Name: "zebra"}},
	}}

	got := set.Functions()
	want := []Function{{Name: "alpha"}, {Name: "zebra"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Functions() = %#v, want %#v", got, want)
	}
}

func TestReadFunctionsNeedTheirDependencies(t *testing.T) {
	store := &fakeStore{}
	records := fakeRecords{}
	state := fakeState{}
	for _, tc := range []struct {
		name string
		cfg  *Config
		want []string
	}{
		{"no dependencies", &Config{}, []string{}},
		{"Dispatch records", &Config{Records: records}, []string{"dispatch_read", "dispatch_search", "people"}},
		{"meeting store", &Config{Store: store}, []string{"meeting_issue", "past_meetings", "transcript"}},
		{"meeting store and state", &Config{Store: store, State: state}, []string{"meeting_issue", "past_meetings", "transcript", "wispr_state"}},
		{"all read dependencies", &Config{Records: records, Store: store, State: state}, []string{"dispatch_read", "dispatch_search", "meeting_issue", "past_meetings", "people", "transcript", "wispr_state"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			functions := New(tc.cfg).Functions()
			got := make([]string, 0, len(functions))
			for _, function := range functions {
				got = append(got, function.Name)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("New(%s).Functions() = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}
