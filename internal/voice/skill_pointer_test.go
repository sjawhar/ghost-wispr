package voice

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// skillDir is the agents' skill for this unit, from this package's directory.
const skillDir = "../../.opencode/skills/ghost-wispr/"

// TestTheSkillShowsTheUnitsPointer wants every pointer that the agents' skill
// shows, in its markdown and in its evals' messages, to be the text that
// pointerText sends for the same fields: an agent acts on that text, and the
// evals measure nothing if they deliver another.
//
// A pointer is found by its fields, not by the unit's first line, so a shown
// pointer whose first line drifted is compared, not skipped. The test fails
// as UNKNOWN when it finds no live pointer or no last pointer.
func TestTheSkillShowsTheUnitsPointer(t *testing.T) {
	shown := skillPointers(t)
	live, last := 0, 0
	for _, s := range shown {
		want, err := unitPointer(s.text)
		if err != nil {
			t.Errorf("%s: %v in\n%s", s.where, err, s.text)
			continue
		}
		if s.text != want {
			t.Errorf("%s shows\n%s\nthe unit sends\n%s", s.where, s.text, want)
		}
		if pointerField(s.text, "ended") == "true" {
			last++
		} else {
			live++
		}
	}
	if live == 0 || last == 0 {
		t.Fatalf("UNKNOWN: the skill shows %d live and %d last pointers; want both kinds", live, last)
	}
	t.Logf("%d pointers compared: %d live and %d last", len(shown), live, last)
}

// shownPointer is one pointer the skill shows, and where.
type shownPointer struct{ where, text string }

// skillPointers returns every pointer in the skill's markdown files and in
// its evals' messages. A text is a pointer when it has a "to_ms: " line.
func skillPointers(t *testing.T) []shownPointer {
	t.Helper()
	var shown []shownPointer
	docs, err := filepath.Glob(skillDir + "*.md")
	if err != nil {
		t.Fatal(err)
	}
	refs, err := filepath.Glob(skillDir + "references/*.md")
	if err != nil {
		t.Fatal(err)
	}
	fence := regexp.MustCompile("(?m)^( *)```text\n((?s:.*?))^ *```")
	for _, doc := range append(docs, refs...) {
		raw, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range fence.FindAllStringSubmatch(string(raw), -1) {
			indent, body := m[1], m[2]
			text := strings.ReplaceAll("\n"+body, "\n"+indent, "\n")[1:]
			if hasPointerFields(text) {
				shown = append(shown, shownPointer{filepath.Base(doc), text})
			}
		}
	}
	evals, err := filepath.Glob(skillDir + "evals/files/*.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range evals {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var scenario struct {
			Steps []struct{ Text string }
		}
		if err := json.Unmarshal(raw, &scenario); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for i, step := range scenario.Steps {
			if hasPointerFields(step.Text) {
				shown = append(shown, shownPointer{filepath.Base(file) + " step " + strconv.Itoa(i+1), step.Text})
			}
		}
	}
	return shown
}

func hasPointerFields(text string) bool {
	return strings.Contains(text, "\nto_ms: ")
}

// pointerField is the value of a pointer's line "name: value", or "".
func pointerField(text, name string) string {
	_, value, found := strings.Cut(text, "\n"+name+": ")
	if !found {
		return ""
	}
	value, _, _ = strings.Cut(value, "\n")
	return value
}

// unitPointer is the text pointerText gives for the fields that text names.
// A last pointer is one of a deleted meeting when its first line does not say
// how many lines the meeting stored.
func unitPointer(text string) (string, error) {
	number := func(name string) (int64, error) {
		return strconv.ParseInt(pointerField(text, name), 10, 64)
	}
	since, err := number("since")
	if err != nil {
		return "", err
	}
	to, err := number("to_ms")
	if err != nil {
		return "", err
	}
	lines, err := number("lines")
	if err != nil {
		return "", err
	}
	address, err := url.Parse(pointerField(text, "read"))
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(text, "\n")
	ended := pointerField(text, "ended") == "true"
	unit := &JoinedAgents{} // no public_url: its pointers hold a bare path
	if address.Host != "" {
		unit.cfg.PublicURL = address.Scheme + "://" + address.Host
	}
	return unit.pointerText(pointer{
		agent:     address.Query().Get("reader"),
		sessionID: pointerField(text, "session"),
		since:     since,
		to:        to,
		lines:     int(lines),
		ended:     ended,
		deleted:   ended && !strings.Contains(first, " stored "),
	}), nil
}
