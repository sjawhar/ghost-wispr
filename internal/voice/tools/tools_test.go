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

// TestRunSaysFirstThatTheFunctionHasBegun fails if Run does not call Begun, or calls it
// only after the function did something: a delete of the call's recorder session waits
// for that word (voice.Loop.HoldCalls).
func TestRunSaysFirstThatTheFunctionHasBegun(t *testing.T) {
	begun := 0
	set := &Set{handlers: map[string]handler{"probe": {function: Function{Name: "probe"}, run: func(context.Context, *Call) Result {
		if begun != 1 {
			t.Errorf("the function runs, and Run said %d times that it has begun, want once", begun)
		}
		return Result{Status: StatusOK}
	}}}, calls: map[string]*runningCall{}}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		call string
		want Status
	}{
		{"a function", context.Background(), "probe", StatusOK},
		{"a function that there is not", context.Background(), "none", StatusError},
		{"a call that is cancelled", cancelled, "probe", StatusCancelled},
	} {
		begun = 0
		got := set.Run(tc.ctx, Call{ID: "c1", Name: tc.call, Begun: func() { begun++ }})
		if got.Status != tc.want || begun != 1 {
			t.Errorf("%s: Run gave status %q and said %d times that it has begun, want %q and once", tc.name, got.Status, begun, tc.want)
		}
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
		{"meeting store", &Config{Store: store}, []string{"past_meetings", "transcript"}},
		{"meeting store and state", &Config{Store: store, State: state}, []string{"past_meetings", "transcript", "wispr_state"}},
		{"all read dependencies", &Config{Records: records, Store: store, State: state}, []string{"dispatch_read", "dispatch_search", "past_meetings", "people", "transcript", "wispr_state"}},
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
