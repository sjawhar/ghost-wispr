package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// The project recorded and sent to Dispatch must be the canonical key, not
// the mixed-case spelling a speech model may supply.
func TestFileIssueResolvesTheProjectKey(t *testing.T) {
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
			set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: writer, Store: store, ProjectKeys: func() []string { return tc.keys }})
			args, err := json.Marshal(map[string]string{"project": tc.project, "title": "paper bridge", "body": "check it"})
			if err != nil {
				t.Fatal(err)
			}
			runAct(t, set, "file_issue", string(args), 1)
			if store.rows[0].Target != tc.want {
				t.Fatalf("record target %q, want %q", store.rows[0].Target, tc.want)
			}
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
			set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: writer, Store: store, ProjectKeys: func() []string { return tc.keys }})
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
	set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: &actWriter{}, ProjectKeys: func() []string { return keys }})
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

func TestWriteDescriptionsExplainHowAWriteIsAskedFor(t *testing.T) {
	set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: &actWriter{}, ProjectKeys: func() []string { return []string{"ABC"} }})
	remaining := map[string]bool{"file_issue": true, "comment": true, "ask_person": true, "put_notes": true, "undo": true}
	for _, fn := range set.Functions() {
		if !remaining[fn.Name] {
			continue
		}
		delete(remaining, fn.Name)
		for _, want := range []string{
			"call the write function without asking for confirmation",
			"do not repeat the content",
			"missing or ambiguous required information",
			"If a write or undo is refused or fails, tell the room in one sentence that it was not done, and why.",
		} {
			if !strings.Contains(fn.Description, want) {
				t.Errorf("%s description lacks %q: %s", fn.Name, want, fn.Description)
			}
		}
		if strings.Contains(fn.Description, "read-back") || strings.Contains(fn.Description, "cancel") {
			t.Errorf("%s description still names a read-back or a cancel window: %s", fn.Name, fn.Description)
		}
	}
	if len(remaining) != 0 {
		t.Fatalf("missing write functions: %v", remaining)
	}
}

// The review and the write of one call read one snapshot of the project keys:
// a key added after the review looked files nothing that was not reviewed.
func TestOneCallReadsTheProjectKeysOnce(t *testing.T) {
	writer, looks, reviews := &actWriter{}, 0, 0
	var mu sync.Mutex
	set := New(&Config{Writer: writer, Store: &actStore{}, ProjectKeys: func() []string {
		if looks++; looks == 1 {
			return []string{"KITCHEN"}
		}
		return []string{"KITCHEN", "GARDEN"}
	}, RequestStands: standsToAll, NamesProject: func(context.Context, *ProjectQuestion) (ProjectVerdict, error) {
		mu.Lock() // a call's readings are reviewed side by side
		defer mu.Unlock()
		reviews++
		return ProjectNotNamed, nil
	}})
	r := set.Run(context.Background(), fileIssueCall("call-1", "GARDEN", "The gate sticks", 1, "Wispr, file an issue."))
	if len(writer.issues) != 0 || looks != 1 || !strings.Contains(r.Output, "does not match exactly one current project key") {
		t.Errorf("%+v, %d writes, %d looks, %d reviews; want no write, one look and the unknown project", r, len(writer.issues), looks, reviews)
	}
	// The next call reads the keys again, and its review judges it.
	set.Run(context.Background(), fileIssueCall("call-2", "GARDEN", "The gate sticks", 1, "Wispr, file an issue."))
	if looks != 2 || reviews != 1 || len(writer.issues) != 0 {
		t.Errorf("the next call: %d looks, %d reviews, %d writes; want two looks, one review, no write", looks, reviews, len(writer.issues))
	}
}
