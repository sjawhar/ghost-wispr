package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// The project in the spoken read-back must be the same canonical key that
// reaches Dispatch, not the mixed-case spelling a speech model may supply.
func TestFileIssueResolvesProjectBeforeReadBack(t *testing.T) {
	for _, tc := range []struct {
		name, project, want string
		keys                []string
	}{
		{"mixed case key", "Smoke", "SMOKE", []string{"SMOKE", "INFRA"}},
		{"exact key control", "INFRA", "INFRA", []string{"SMOKE", "INFRA"}},
		{"empty snapshot preserves argument", "Smoke", "Smoke", nil},
		{"empty snapshot preserves surrounding whitespace", " Smoke ", " Smoke ", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, store := &actWriter{}, &actStore{}
			set := New(&Config{Writer: writer, Store: store, ProjectKeys: func() []string { return tc.keys }})
			args, err := json.Marshal(map[string]string{"project": tc.project, "title": "paper bridge", "body": "check it"})
			if err != nil {
				t.Fatal(err)
			}
			act := heldAct(t, set, "file_issue", string(args), 1)
			if act.Target != tc.want || act.Project != tc.want || store.rows[0].Target != tc.want {
				t.Fatalf("act project %q target %q record target %q, want %q", act.Project, act.Target, store.rows[0].Target, tc.want)
			}
			if got := ReadBack(&act); got != "I will file an issue in "+tc.want+". Say cancel to stop." {
				t.Fatalf("read-back %q", got)
			}
			performAct(t, set, store, act)
			if len(writer.issues) != 1 || writer.issues[0].Project != tc.want {
				t.Fatalf("Dispatch writes %+v, want project %q", writer.issues, tc.want)
			}
		})
	}
}

func TestFileIssueDoesNotGuessUnknownOrAmbiguousProject(t *testing.T) {
	for _, tc := range []struct {
		name, project string
		keys          []string
	}{
		{"unknown", "some other project", []string{"SMOKE", "INFRA"}},
		{"ambiguous", "smoke", []string{"SMOKE", "Smoke"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, store := &actWriter{}, &actStore{}
			set := New(&Config{Writer: writer, Store: store, ProjectKeys: func() []string { return tc.keys }})
			args, err := json.Marshal(map[string]string{"project": tc.project, "title": "title", "body": "body"})
			if err != nil {
				t.Fatal(err)
			}
			result := set.Run(context.Background(), Call{ID: "one", Name: "file_issue", Args: args, SessionID: "meeting", Exchange: 1})
			if result.Status != StatusRefused || len(writer.issues) != 0 {
				t.Fatalf("result %+v, record %+v, writes %+v; want refusal and no write", result, store.rows, writer.issues)
			}
			if !strings.Contains(strings.ToLower(string(result.Output)), "ask") {
				t.Fatalf("refusal %s does not tell the voice to ask the room", result.Output)
			}
		})
	}
}

func TestFileIssueDescriptionUsesCurrentProjectKeys(t *testing.T) {
	keys := []string{"SMOKE", "INFRA"}
	set := New(&Config{Writer: &actWriter{}, ProjectKeys: func() []string { return keys }})
	find := func() string {
		for _, fn := range set.Functions() {
			if fn.Name == "file_issue" {
				return fn.Description
			}
		}
		return ""
	}
	if desc := find(); !strings.Contains(desc, "SMOKE") || !strings.Contains(desc, "INFRA") {
		t.Fatalf("description %q does not list current keys", desc)
	}
	keys = []string{"NEXT"}
	if desc := find(); !strings.Contains(desc, "NEXT") || strings.Contains(desc, "SMOKE") {
		t.Fatalf("description %q does not reflect the new snapshot", desc)
	}
}

func TestWriteDescriptionsExplainTheReadBackAndCancellation(t *testing.T) {
	set := New(&Config{Writer: &actWriter{}, ProjectKeys: func() []string { return []string{"ABC"} }})
	remaining := map[string]bool{"file_issue": true, "comment": true, "ask_person": true, "put_notes": true, "undo": true}
	for _, fn := range set.Functions() {
		if !remaining[fn.Name] {
			continue
		}
		delete(remaining, fn.Name)
		for _, want := range []string{
			"call the write function without asking for confirmation",
			"do not repeat the content",
			"one-sentence read-back",
			"10 seconds to cancel",
			"missing or ambiguous required information",
			"Do not say that a write or undo is under way: the read-back says so.",
			"If a write or undo is refused or fails, tell the room in one sentence that it was not done, and why.",
		} {
			if !strings.Contains(fn.Description, want) {
				t.Errorf("%s description lacks %q: %s", fn.Name, want, fn.Description)
			}
		}
	}
	if len(remaining) != 0 {
		t.Fatalf("missing write functions: %v", remaining)
	}
}
