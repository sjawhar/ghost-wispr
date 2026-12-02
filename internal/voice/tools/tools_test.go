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
