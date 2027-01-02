package tools

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// fileIssue runs one file_issue call with the arguments given, and returns the
// result with the writer and the record it ran against.
func fileIssue(t *testing.T, args string) (Result, *actWriter, *actStore) {
	t.Helper()
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: writer, Store: store})
	result := set.Run(context.Background(), Call{ID: "call-1", Name: "file_issue", Args: json.RawMessage(args),
		SessionID: "meeting-1", Exchange: 1, At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
	return result, writer, store
}

// requestLine asks the unit for the line it writes under every act of this
// session, rather than holding a copy of it: it files one issue with words no
// line of the product holds, and takes what the unit wrote below them. A copy
// here would make these tests agree with the product's own prose instead of
// checking it, and would pass on a unit that wrote that line and nothing else.
func requestLine(t *testing.T) string {
	t.Helper()
	const said = "A sentence from the room that no prompt and no act line holds."
	_, writer, _ := fileIssue(t, `{"project":"TEST","title":"A title","body":"`+said+`"}`)
	if len(writer.issues) != 1 {
		t.Fatalf("control write %+v; want one issue", writer.issues)
	}
	line, cut := strings.CutPrefix(writer.issues[0].Body, said+"\n\n")
	if !cut || line == "" {
		t.Fatalf("description %q; want the room's words, a blank line, then the unit's own line", writer.issues[0].Body)
	}
	return line
}

// titleOnlyDescription is what the unit writes when the room said nothing
// beyond a project and a title. The test of a description the room did give
// anchors on this call, and this one on that, so neither holds a copy of the
// unit's own words.
func titleOnlyDescription(t *testing.T) string {
	t.Helper()
	_, writer, _ := fileIssue(t, `{"project":"TEST","title":"A title"}`)
	if len(writer.issues) != 1 {
		t.Fatalf("control write %+v; want one issue", writer.issues)
	}
	return writer.issues[0].Body
}

// A project key and a title file the issue, with nothing else said about it.
// Dispatch takes an issue whose description is empty, measured on the route
// the unit writes through, so the description is the request line alone.
func TestFileIssueFilesOnAProjectAndATitleAlone(t *testing.T) {
	titleOnlyRequestLine := requestLine(t)
	result, writer, store := fileIssue(t, `{"project":"TEST","title":"The kettle leaks"}`)
	if result.Status != StatusOK {
		t.Fatalf("result %+v; want a filed issue", result)
	}
	if len(writer.issues) != 1 || writer.issues[0].Project != "TEST" || writer.issues[0].Title != "The kettle leaks" {
		t.Fatalf("Dispatch writes %+v; want one issue in TEST titled %q", writer.issues, "The kettle leaks")
	}
	if writer.issues[0].Body != titleOnlyRequestLine {
		t.Fatalf("description %q; want the request line alone", writer.issues[0].Body)
	}
	if len(store.rows) != 1 || store.rows[0].Status != string(StatusOK) || store.rows[0].Text != titleOnlyRequestLine {
		t.Fatalf("record %+v; want one ok write row holding the request line", store.rows)
	}
	// Control: the same call without a title is refused and writes nothing, so
	// the pass above is not a unit that admits every call.
	t.Run("control: no title", func(t *testing.T) {
		result, writer, _ := fileIssue(t, `{"project":"TEST","title":""}`)
		if result.Status != StatusRefused || len(writer.issues) != 0 {
			t.Fatalf("result %+v, writes %+v; want a refusal and no write", result, writer.issues)
		}
	})
}

// The project stays required: a request that names none still gets the question.
func TestFileIssueWithoutAProjectIsRefused(t *testing.T) {
	result, writer, store := fileIssue(t, `{"title":"The kettle leaks","body":"It drips in the kitchen."}`)
	if result.Status != StatusRefused || len(writer.issues) != 0 {
		t.Fatalf("result %+v, writes %+v; want a refusal and no write", result, writer.issues)
	}
	for i := range store.rows {
		if store.rows[i].Kind == "write" && store.rows[i].Status != string(StatusRefused) {
			t.Fatalf("record %+v; a refused call left a write row that is not refused", store.rows)
		}
	}
	if !strings.Contains(strings.ToLower(result.reason), "project") {
		t.Fatalf("refusal %q does not say a project is needed", result.reason)
	}
	// Control: the same call with a project files, so the refusal above is the
	// missing project and not a unit that refuses every call.
	t.Run("control: with a project", func(t *testing.T) {
		result, writer, _ := fileIssue(t, `{"project":"TEST","title":"The kettle leaks","body":"It drips in the kitchen."}`)
		if result.Status != StatusOK || len(writer.issues) != 1 {
			t.Fatalf("result %+v, writes %+v; want one filed issue", result, writer.issues)
		}
	})
}

// What the room said about the issue reaches Dispatch unchanged, above the
// request line.
func TestFileIssueSendsAGivenDescriptionUnchanged(t *testing.T) {
	const said = "It drips in the kitchen, and the floor is wet by noon."
	_, writer, store := fileIssue(t, `{"project":"TEST","title":"The kettle leaks","body":"`+said+`"}`)
	want := said + "\n\n" + titleOnlyDescription(t)
	if len(writer.issues) != 1 || writer.issues[0].Body != want {
		t.Fatalf("description %+v; want %q", writer.issues, want)
	}
	if len(store.rows) != 1 || store.rows[0].Text != want {
		t.Fatalf("record %+v; want the same text as Dispatch got", store.rows)
	}
}

// The arguments file_issue declares as required are the ones the unit refuses
// without: a field the schema calls required and the unit admits without tells
// the voice to ask for what it does not need, which is the question this
// change removes.
func TestFileIssueRequiresInItsSchemaWhatTheUnitRefusesWithout(t *testing.T) {
	set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: &actWriter{}, Store: &actStore{}})
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	for _, fn := range set.Functions() {
		if fn.Name == "file_issue" {
			if err := json.Unmarshal(fn.Parameters, &schema); err != nil {
				t.Fatalf("file_issue parameters: %v", err)
			}
		}
	}
	if len(schema.Properties) == 0 {
		t.Fatal("file_issue declares no arguments; the set did not build its schema")
	}
	full := map[string]string{"project": "TEST", "title": "The kettle leaks", "body": "It drips.", "parent": "", "requester": "Ben"}
	for name := range schema.Properties {
		if _, ok := full[name]; !ok {
			t.Fatalf("the test has no value for the declared argument %q", name)
		}
		without := maps.Clone(full)
		delete(without, name)
		args, err := json.Marshal(without)
		if err != nil {
			t.Fatal(err)
		}
		result, writer, _ := fileIssue(t, string(args))
		required := slices.Contains(schema.Required, name)
		switch {
		case required && (result.Status != StatusRefused || len(writer.issues) != 0):
			t.Errorf("%q is declared required, and the call without it was %s with writes %+v", name, result.Status, writer.issues)
		case !required && result.Status != StatusOK:
			t.Errorf("%q is not declared required, and the call without it was %s: %s", name, result.Status, result.Output)
		}
	}
}

// Undo names each act it can take back by an excerpt, for the voice to choose
// one by. Issues filed on a title alone all hold the same request line, so
// the title is what tells them apart.
func TestUndoNamesAnIssueFiledOnATitleAloneByItsTitle(t *testing.T) {
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: writer, Store: store})
	runAct(t, set, "file_issue", `{"project":"TEST","title":"The kettle leaks"}`, 1)
	runAct(t, set, "file_issue", `{"project":"TEST","title":"The door sticks"}`, 2)
	runAct(t, set, "file_issue", `{"project":"TEST","title":"The lamp hums","body":"It hums at night."}`, 3)
	got, _ := refuseUndo(t, set, store, writer, "a9")
	want := []undoChoice{
		{"a3", "file_issue", "TEST", "It hums at night."},
		{"a2", "file_issue", "TEST", "The door sticks"},
		{"a1", "file_issue", "TEST", "The kettle leaks"},
	}
	if !slices.Equal(got.Undoable, want) {
		t.Fatalf("undoable %+v; want %+v", got.Undoable, want)
	}
}

// Notes put on an issue reach undo's list the same way, and a meeting whose summary comes back
// empty writes the unit's own line for each of them, as a title-only issue does. What tells two
// such acts apart is the issue each went on.
func TestUndoNamesNotesWithAnEmptySummaryByTheirIssue(t *testing.T) {
	writer, store := &actWriter{}, &actStore{}
	set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: writer, Store: store,
		Summarize: func(context.Context, string, string) (string, error) { return "", nil }})
	runAct(t, set, "put_notes", `{"issue":"TEST-7"}`, 1)
	runAct(t, set, "put_notes", `{"issue":"TEST-9"}`, 2)
	// Control: a meeting the summarizer did describe is named by its summary, not by its issue, so
	// this test cannot pass on a unit that always reads the issue.
	summarized, summarizedStore := &actWriter{}, &actStore{}
	withSummary := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: summarized, Store: summarizedStore,
		Summarize: func(context.Context, string, string) (string, error) {
			return "The room agreed to ship on Friday.", nil
		}})
	runAct(t, withSummary, "put_notes", `{"issue":"TEST-7"}`, 1)

	got, _ := refuseUndo(t, set, store, writer, "a9")
	want := []undoChoice{
		{"a2", "put_notes", "TEST-9", "TEST-9"},
		{"a1", "put_notes", "TEST-7", "TEST-7"},
	}
	if !slices.Equal(got.Undoable, want) {
		t.Fatalf("undoable %+v; want %+v", got.Undoable, want)
	}
	gotSummary, _ := refuseUndo(t, withSummary, summarizedStore, summarized, "a9")
	if len(gotSummary.Undoable) != 1 || gotSummary.Undoable[0].Excerpt != "The room agreed to ship on Friday." {
		t.Fatalf("control: undoable %+v; want the summary as the excerpt", gotSummary.Undoable)
	}
}

// Dispatch can refuse the parent the room named. The issue is then filed
// without it, and with nothing said its description starts with the parent
// that was asked for, not with an empty paragraph.
func TestATitleOnlyIssueUnderARefusingParentStartsWithTheRequestedParent(t *testing.T) {
	line := requestLine(t)
	writer, store := &actWriter{refuseParent: true}, &actStore{}
	set := New(&Config{RequestStands: standsToAll, NamesProject: roomNamedIt, Writer: writer, Store: store})
	runAct(t, set, "file_issue", `{"project":"TEST","title":"The kettle leaks","parent":"TEST-2"}`, 1)
	if len(writer.issues) != 2 || writer.issues[1].Parent != "" {
		t.Fatalf("Dispatch writes %+v; want a second write with no parent", writer.issues)
	}
	// The shape, not the wording: a first paragraph that names the parent the
	// room asked for, then the line the unit writes under every act. The fault
	// this guards left that first paragraph empty, which undo reads as the
	// excerpt of the act.
	body := writer.issues[1].Body
	first, rest, cut := strings.Cut(body, "\n\n")
	if !cut || first == "" || !strings.Contains(first, "TEST-2") || rest != line {
		t.Fatalf("description %q; want a first paragraph naming TEST-2, then %q", body, line)
	}
	if store.rows[0].Text != body {
		t.Fatalf("record %q; want the text Dispatch got, %q", store.rows[0].Text, body)
	}
	// Undo still names this act by the title the room spoke, not by the paragraph the unit added
	// for the refused parent: the room knows the issue it asked for, and two filings refused under
	// one parent would read alike again. Pinned here so a later rule has to change it on purpose.
	refusal, _ := refuseUndo(t, set, store, writer, "a9")
	if len(refusal.Undoable) != 1 || refusal.Undoable[0].Excerpt != "The kettle leaks" {
		t.Fatalf("undoable %+v; want the spoken title as the excerpt", refusal.Undoable)
	}
}

// The model that calls file_issue is told what filing an issue needs in its
// prompt's routes and in the function's description. A voice without file_issue
// is not told it.
func TestFilingAnIssueIsExplainedInTheRoutesAndTheDescription(t *testing.T) {
	functions := New(&Config{Writer: &actWriter{}}).Functions()
	i := slices.IndexFunc(functions, func(f Function) bool { return f.Name == "file_issue" })
	if i < 0 || strings.TrimSpace(IssueGuidance) == "" || !strings.Contains(functions[i].Description, IssueGuidance) || !slices.Contains(Routing(functions), IssueGuidance) {
		t.Fatalf("the routes %q and file_issue's description lack %q", Routing(functions), IssueGuidance)
	}
	if routes := Routing([]Function{{Name: "comment"}}); slices.Contains(routes, IssueGuidance) {
		t.Fatalf("with no file_issue, the routes are %q; want none about filing an issue", routes)
	}
}
