package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// entriesOf reads the listed entry's and the notes entry's words from the
// judge's user message, as the judge writes them.
func entriesOf(t *testing.T, user string) (listed, notes string) {
	t.Helper()
	for line := range strings.Lines(user) {
		line = strings.TrimSpace(line)
		var into *string
		var rest string
		switch {
		case strings.HasPrefix(line, listedPrefix):
			into, rest = &listed, strings.TrimPrefix(line, listedPrefix)
		case strings.HasPrefix(line, notesPrefix):
			into, rest = &notes, strings.TrimPrefix(line, notesPrefix)
		default:
			continue
		}
		if err := json.Unmarshal([]byte(rest), into); err != nil {
			t.Errorf("the judge's entry %q is no JSON string: %v", rest, err)
		}
	}
	return listed, notes
}

// sameWords is a model judge that calls two entries the same when their
// words are equal, unless refuse is set, when it fails every call.
type sameWords struct {
	t      *testing.T
	refuse bool
}

func (m *sameWords) Complete(context.Context, []llm.Message) (string, error) {
	return "", errors.New("the judge asks for JSON")
}

func (m *sameWords) CompleteJSON(_ context.Context, messages []llm.Message, _ map[string]any) (json.RawMessage, error) {
	if m.refuse {
		return nil, errors.New("the model answered 429 Too Many Requests")
	}
	listed, notes := entriesOf(m.t, messages[len(messages)-1].Content)
	return json.RawMessage(fmt.Sprintf(`{"same": %v, "why": "Compared the words."}`, listed == notes)), nil
}

// connectTo is a connect that gives model as the judge.
func connectTo(model llm.Client) connectFunc {
	return func(*config.Config, string) (llm.Client, string, error) { return model, "at temperature 0", nil }
}

// writeItems writes in as a list file, and returns its path.
func writeItems(t *testing.T, in items) string {
	t.Helper()
	type decisionJSON struct {
		Text   string `json:"text"`
		Status string `json:"status"`
	}
	type actionJSON struct {
		Text  string `json:"text"`
		Owner string `json:"owner"`
	}
	out := struct {
		Decisions   []decisionJSON `json:"decisions"`
		ActionItems []actionJSON   `json:"action_items"`
	}{Decisions: []decisionJSON{}, ActionItems: []actionJSON{}}
	for _, d := range in.Decisions {
		out.Decisions = append(out.Decisions, decisionJSON{d.Text, d.Status})
	}
	for _, a := range in.ActionItems {
		out.ActionItems = append(out.ActionItems, actionJSON{a.Text, a.Owner})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return writeFile(t, "items.json", string(raw))
}

// negativeControl is the list with three items removed (the third and
// fourth action items and the last decision) and the second decision's
// status raised from proposed to decided.
func negativeControl(list items) items {
	out := items{ActionItems: slices.Delete(slices.Clone(list.ActionItems), 2, 4), Decisions: slices.Delete(slices.Clone(list.Decisions), 5, 6)}
	out.Decisions[1].Status = "decided"
	return out
}

// emptyConfig writes a unit config with no providers.
func emptyConfig(t *testing.T) string {
	t.Helper()
	return writeFile(t, "ghost-wispr.yaml", "")
}

func lineWith(report string, parts ...string) bool {
	for line := range strings.Lines(report) {
		held := true
		for _, p := range parts {
			held = held && strings.Contains(line, p)
		}
		if held {
			return true
		}
	}
	return false
}

// TestTheCommandExitsByTheBars fails if notes-eval, on the real command
// line, does not exit 0 for the list scored against an exact copy of
// itself, whose report marks nothing NOT FOUND and no status too strong; 1
// for the negative control (three items removed, one status raised), whose
// report marks each removed item NOT FOUND and the raised decision too
// strong; and 1, UNKNOWN, naming the judge's error, when the judge gives no
// verdict.
func TestTheCommandExitsByTheBars(t *testing.T) {
	list := fixtureList(t)
	control := writeItems(t, negativeControl(list))
	const notFound, tooStrong = "NOT FOUND", "stronger than the list allows for listed decision"
	for _, c := range []struct {
		name   string
		notes  string
		model  llm.Client
		code   int
		lines  [][]string // each a line's parts the report must hold
		absent []string   // what no line may hold
	}{
		{"control: an exact copy", "testdata/list.json", &sameWords{t: t}, exitPass, [][]string{{"result: PASS"}}, []string{notFound, tooStrong}},
		{"the negative control", control, &sameWords{t: t}, exitFail, [][]string{
			{"listed decision 2", list.Decisions[1].Text, tooStrong},
			{list.ActionItems[2].Text, notFound},
			{list.ActionItems[3].Text, notFound},
			{list.Decisions[5].Text, notFound},
			{"result: FAIL"},
		}, nil},
		{"a judge that gives no verdict", "testdata/list.json", &sameWords{t: t, refuse: true}, exitFail, [][]string{{"no verdict", "429"}, {"result: UNKNOWN"}}, nil},
		{"a saved meeting", "testdata/meeting.json", &sameWords{t: t}, exitFail, [][]string{{"meeting m-1", "notes version 3", `notes_status "completed"`}}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(t.Context(), []string{"--config", emptyConfig(t), "--judge", "judge/claude-test", "--case", c.notes + "=testdata/list.json"}, &stdout, &stderr, connectTo(c.model))
			if code != c.code {
				t.Fatalf("exit %d; want %d\nstdout:\n%s\nstderr:\n%s", code, c.code, stdout.String(), stderr.String())
			}
			for _, parts := range c.lines {
				if !lineWith(stdout.String(), parts...) {
					t.Errorf("no line of the report holds %q:\n%s", parts, stdout.String())
				}
			}
			for _, part := range c.absent {
				if lineWith(stdout.String(), part) {
					t.Errorf("the report holds %q:\n%s", part, stdout.String())
				}
			}
		})
	}
}

// TestTheCommandRefusesWhatItCannotScore fails if notes-eval scores, or
// exits other than 2, when it has no judge, no case, a case without both
// halves, a list it cannot read, notes it cannot read, a judge the config
// cannot build, or cases that count a meeting twice: the same notes, the
// same meeting, or the same list; and it must ask the judge nothing then.
func TestTheCommandRefusesWhatItCannotScore(t *testing.T) {
	cfg := emptyConfig(t)
	listData, err := os.ReadFile("testdata/list.json")
	if err != nil {
		t.Fatal(err)
	}
	otherList := writeFile(t, "other-list.json", string(listData))
	meetingData, err := os.ReadFile("testdata/meeting.json")
	if err != nil {
		t.Fatal(err)
	}
	sameMeeting := writeFile(t, "same-meeting.json", string(meetingData))
	links := t.TempDir()
	for name, target := range map[string]string{"list-link.json": "testdata/list.json", "notes-link.json": "testdata/list.json"} {
		abs, err := filepath.Abs(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(abs, filepath.Join(links, name)); err != nil {
			t.Fatal(err)
		}
	}
	judgeArgs := []string{"--config", cfg, "--judge", "judge/claude-test"}
	for _, c := range []struct {
		name    string
		args    []string
		connect connectFunc
	}{
		{"no judge", []string{"--config", cfg, "--case", "testdata/list.json=testdata/list.json"}, nil},
		{"no case", judgeArgs, nil},
		{"a case with no list", append(slices.Clone(judgeArgs), "--case", "testdata/list.json"), nil},
		{"a list it cannot read", append(slices.Clone(judgeArgs), "--case", "testdata/list.json=testdata/absent.json"), nil},
		{"notes it cannot read", append(slices.Clone(judgeArgs), "--case", writeFile(t, "n.json", `{"id": "m"}`)+"=testdata/list.json"), nil},
		{"a judge the config cannot build", []string{"--config", cfg, "--judge", "nowhere/claude-test", "--case", "testdata/list.json=testdata/list.json"}, connectJudge},
		{"the same notes twice", append(slices.Clone(judgeArgs), "--case", "testdata/list.json=testdata/list.json", "--case", "testdata/list.json="+otherList), nil},
		{"the same meeting twice", append(slices.Clone(judgeArgs), "--case", "testdata/meeting.json=testdata/list.json", "--case", sameMeeting+"="+otherList), nil},
		{"the same list twice", append(slices.Clone(judgeArgs), "--case", "testdata/meeting.json=testdata/list.json", "--case", otherList+"=testdata/list.json"), nil},
		{"a link to a list given before", append(slices.Clone(judgeArgs), "--case", "testdata/meeting.json=testdata/list.json", "--case", otherList+"="+filepath.Join(links, "list-link.json")), nil},
		{"a link to notes given before", append(slices.Clone(judgeArgs), "--case", "testdata/list.json="+otherList, "--case", filepath.Join(links, "notes-link.json")+"=testdata/list.json"), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			model := &modelClient{answer: `{"same": true, "why": "Same."}`}
			connect := c.connect
			if connect == nil {
				connect = connectTo(model)
			}
			var stdout, stderr bytes.Buffer
			if code := run(t.Context(), c.args, &stdout, &stderr, connect); code != exitUsage {
				t.Errorf("exit %d; want %d\nstdout:\n%s\nstderr:\n%s", code, exitUsage, stdout.String(), stderr.String())
			}
			if len(model.sent) != 0 {
				t.Errorf("the judge was asked %d messages; want none", len(model.sent))
			}
		})
	}
}

// TestTheJudgeIsBuiltAsTheReplaysJudgeIs fails if notes-eval's judge is not
// the client `ghost-wispr voice replay --judge` builds: the provider/model
// --judge names, resolved from the unit's config as summarization.model
// is, called at temperature 0 on a provider that takes one, with the
// judge's JSON schema; or if the verdicts the provider answers do not
// decide the exit: 0 for an exact copy, 1 for the negative control.
func TestTheJudgeIsBuiltAsTheReplaysJudgeIs(t *testing.T) {
	const keyEnv = "NOTES_EVAL_TEST_JUDGE_KEY"
	t.Setenv(keyEnv, "sk-ant-test")
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("the judge's request is no JSON object: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		var request struct {
			Messages []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &request)
		var user string
		if n := len(request.Messages); n > 0 && len(request.Messages[n-1].Content) > 0 {
			user = request.Messages[n-1].Content[0].Text
		}
		listed, notes := entriesOf(t, user)
		verdict := fmt.Sprintf(`{"same": %v, "why": "Compared the words."}`, listed != "" && listed == notes)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "m-1", "type": "message", "role": "assistant", "model": "claude-judge", "content": []any{map[string]any{"type": "text", "text": verdict}}, "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
	}))
	t.Cleanup(srv.Close)
	cfg := writeFile(t, "ghost-wispr.yaml", fmt.Sprintf("providers:\n  judge-anthropic: {api: anthropic, url: %q, auth: {kind: api_key, env: %s}}\n", srv.URL, keyEnv))
	list := fixtureList(t)
	for _, c := range []struct {
		name, notes string
		code        int
	}{
		{"an exact copy", "testdata/list.json", exitPass},
		{"the negative control", writeItems(t, negativeControl(list)), exitFail},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(t.Context(), []string{"--config", cfg, "--judge", "judge-anthropic/claude-judge", "--case", c.notes + "=testdata/list.json"}, &stdout, &stderr, connectJudge); code != c.code {
				t.Fatalf("exit %d; want %d\nstdout:\n%s\nstderr:\n%s", code, c.code, stdout.String(), stderr.String())
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("the judge sent nothing to the provider")
	}
	for _, body := range bodies {
		temperature, sent := body["temperature"].(float64)
		output, _ := body["output_config"].(map[string]any)
		format, _ := output["format"].(map[string]any)
		schema, _ := format["schema"].(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		switch {
		case body["model"] != "claude-judge":
			t.Fatalf("the judge asked model %v; want claude-judge, the model --judge names", body["model"])
		case !sent || math.Abs(temperature) > 1e-9:
			t.Fatalf("the judge asked at temperature %v (sent %v); want 0", body["temperature"], sent)
		case len(props) != 2 || props["same"] == nil || props["why"] == nil:
			t.Fatalf("the judge sent the output config %v; want the judge's {same, why} schema", body["output_config"])
		}
	}
}
