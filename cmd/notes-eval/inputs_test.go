package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeFile writes text to name in a new directory and returns its path.
func writeFile(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestTheListIsReadStrictly fails if a list that a person wrote with a
// field the scorer does not read (a misspelled one would be dropped
// silently), without its decisions or its action items (null, a missing
// field, or no list at all, which would score a meeting as empty), with no
// entry at all (an unfilled template, whose meeting the other meetings'
// counts would hide), a status that is none of R8's six, an entry with no
// words, or an action item with no owner field is taken; or if the fixture
// list, its control, is not read whole with each status and owner.
func TestTheListIsReadStrictly(t *testing.T) {
	for _, c := range []struct {
		name, text, says string
	}{
		{"a misspelled field", `{"decisions": [], "action_items": [{"text": "Map the beds", "owners": "Ines"}]}`, "owners"},
		{"an unknown status", `{"decisions": [{"text": "Plant the tomatoes", "status": "settled"}], "action_items": []}`, "settled"},
		{"a decision with no status", `{"decisions": [{"text": "Plant the tomatoes"}], "action_items": []}`, "status"},
		{"an entry with no words", `{"decisions": [], "action_items": [{"text": " ", "owner": "Ines"}]}`, "no words"},
		{"an action item with no owner field", `{"decisions": [], "action_items": [{"text": "Map the beds"}]}`, "owner"},
		{"no list", `[]`, "list"},
		{"null", `null`, "list"},
		{"no action items field", `{"decisions": []}`, "action_items"},
		{"null decisions", `{"decisions": null, "action_items": []}`, "decisions"},
		{"no entry at all", `{"decisions": [], "action_items": []}`, "no entry"},
		{"two values", `{"decisions": [], "action_items": []} {}`, "more than one"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := readList(writeFile(t, "list.json", c.text))
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("the list was read with error %v; want a refusal that names %q", err, c.says)
			}
		})
	}
	t.Run("control: the fixture list", func(t *testing.T) {
		list := fixtureList(t)
		if len(list.Decisions) != 6 || len(list.ActionItems) != 10 || list.Decisions[0].Status != "agreed direction" || list.ActionItems[1].Owner != "Tobin" {
			t.Errorf("the fixture list read as %+v", list)
		}
	})
	t.Run("an action item that nobody took", func(t *testing.T) {
		list, err := readList(writeFile(t, "list.json", `{"decisions": [], "action_items": [{"text": "Compare the seed catalogues", "owner": ""}]}`))
		if err != nil || len(list.ActionItems) != 1 || list.ActionItems[0].Owner != "" {
			t.Errorf("the list read as %+v (%v); want its one item with no owner", list, err)
		}
	})
}

// TestTheNotesAreReadFromAFileOrTheMeetingAPI fails if the notes are not
// read in C2's shape from each place they come from: a meeting as GET
// /api/meetings/{id} returns it, from the API or saved to a file, and bare
// C2 notes in a file (such as a list's copy, the negative control); notes
// whose decisions and action items are null, as Go writes an empty list,
// hold none. A meeting with no notes yet, an answer that is not 200, or a
// file whose notes lack C2's decisions or action items must be refused,
// not scored as empty notes.
func TestTheNotesAreReadFromAFileOrTheMeetingAPI(t *testing.T) {
	meetingBody, err := os.ReadFile("testdata/meeting.json")
	if err != nil {
		t.Fatal(err)
	}
	var served string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served = r.Method + " " + r.URL.Path
		switch r.URL.Path {
		case "/api/meetings/m-1":
			_, _ = w.Write(meetingBody)
		case "/api/meetings/pending":
			_, _ = w.Write([]byte(`{"id": "pending", "notes_version": 0, "notes_status": "pending", "notes": null}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	for _, c := range []struct {
		name, source string
		decisions    int
		actions      int
		meeting      string
	}{
		{"the meeting API", srv.URL + "/api/meetings/m-1", 2, 2, "m-1"},
		{"a saved meeting", "testdata/meeting.json", 2, 2, "m-1"},
		{"bare notes", "testdata/list.json", 6, 10, ""},
		{"a meeting whose notes hold no items", writeFile(t, "empty.json", `{"id": "m2", "notes_version": 1, "notes": {"decisions": null, "action_items": null}}`), 0, 0, "m2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, from, err := readNotes(t.Context(), http.DefaultClient, c.source)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Decisions) != c.decisions || len(got.ActionItems) != c.actions || from.meeting != c.meeting {
				t.Errorf("read %d decisions, %d action items of meeting %q; want %d, %d of %q", len(got.Decisions), len(got.ActionItems), from.meeting, c.decisions, c.actions, c.meeting)
			}
		})
	}
	if served != "GET /api/meetings/m-1" {
		t.Errorf("the API was asked %q; want GET of the meeting", served)
	}
	got, from, _ := readNotes(t.Context(), http.DefaultClient, "testdata/meeting.json")
	if a := got.ActionItems[1]; a.Text != "Request another water tap from the city" || a.Owner != "Tobin R." || got.Decisions[0].Status != "agreed direction" || from.version != 3 || from.status != "completed" {
		t.Errorf("the saved meeting's notes read as %+v, version %d, status %q", got, from.version, from.status)
	}
	if len(got.OpenQuestions) != 1 || got.OpenQuestions[0].Owner != "Ines" {
		t.Errorf("the saved meeting's open questions read as %+v; want its one, Ines's", got.OpenQuestions)
	}
	for _, c := range []struct {
		name, source, says string
	}{
		{"a meeting with no notes yet", srv.URL + "/api/meetings/pending", "no notes"},
		{"a meeting the API does not have", srv.URL + "/api/meetings/gone", "404"},
		{"a file with no notes", writeFile(t, "other.json", `{"id": "x"}`), "no notes"},
		{"a meeting whose notes are not C2's", writeFile(t, "other.json", `{"id": "shape", "notes": {"unrelated": "text"}}`), "decisions"},
		{"bare notes without action items", writeFile(t, "other.json", `{"decisions": []}`), "action_items"},
		{"a file that is no JSON object", writeFile(t, "other.json", `"notes"`), "JSON object"},
		{"a missing file", filepath.Join(t.TempDir(), "absent.json"), "absent.json"},
		{"a URL with a query", srv.URL + "/api/meetings/m-1?x=1", "query"},
	} {
		t.Run("refused: "+c.name, func(t *testing.T) {
			if _, _, err := readNotes(t.Context(), http.DefaultClient, c.source); err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("read with error %v; want a refusal that says %q", err, c.says)
			}
		})
	}
}

// TestACaseIsNotesThenList fails if --case is not split into its notes
// and its list at its first "=", after a URL's host when the notes are a
// URL (a password may hold "="), or if a case without both is taken.
func TestACaseIsNotesThenList(t *testing.T) {
	withPassword := "https://" + "u" + ":" + "p=q" + "@" + "pi.example"
	for _, c := range []struct{ arg, notes, list string }{
		{"https://pi.example/api/meetings/m1=lists/m1=v2.json", "https://pi.example/api/meetings/m1", "lists/m1=v2.json"},
		{withPassword + "/api/meetings/m1=lists/m1.json", withPassword + "/api/meetings/m1", "lists/m1.json"},
		{"notes/m=1.json=lists/m1.json", "notes/m", "1.json=lists/m1.json"},
	} {
		notes, list, err := parseCase(c.arg)
		if err != nil || notes != c.notes || list != c.list {
			t.Errorf("%q parsed as notes %q, list %q (%v); want %q, %q", c.arg, notes, list, err, c.notes, c.list)
		}
	}
	for _, arg := range []string{"notes.json", "=list.json", "notes.json=", withPassword} {
		if _, _, err := parseCase(arg); err == nil {
			t.Errorf("--case %q was taken; want NOTES=LIST refused without both", arg)
		}
	}
}

// TestACredentialInANotesURLIsPrintedNowhere fails if a password in a notes
// URL, or anything of a URL that does not parse, reaches the command's
// output, or if a URL with a query (whose values can be keys, and which
// GET /api/meetings/{id} does not take) is read; Ghost Wispr's API takes
// its token as a URL's password. Each such command exits 2. Its control, a
// URL without a password that no server answers, names the URL.
func TestACredentialInANotesURLIsPrintedNowhere(t *testing.T) {
	const secret = "tok3n-s3cret"
	for _, c := range []struct {
		name, arg string
	}{
		{"a password", "http://ghost-wispr:" + secret + "@127.0.0.1:1/api/meetings/m1=testdata/list.json"},
		{"a password that does not parse", "http://ghost-wispr:ab/" + secret + "%zz@127.0.0.1:1/api/meetings/m1=testdata/list.json"},
		{"a key in a query", "http://127.0.0.1:1/api/meetings/m1?key=" + secret + "=testdata/list.json"},
		{"a token in a query and no list", "http://127.0.0.1:1/api/meetings/m1?access_token=" + secret},
		{"a password and no list", "http://ghost-wispr:" + secret + "@127.0.0.1:1/api/meetings/m1"},
		{"a password that holds =", "http://ghost-wispr:123=" + secret + "@127.0.0.1:1/api/meetings/m1=testdata/list.json"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(t.Context(), []string{"--config", emptyConfig(t), "--judge", "judge/claude-test", "--case", c.arg}, &stdout, &stderr, connectTo(&sameWords{t: t}))
			if code != exitUsage || strings.Contains(stdout.String()+stderr.String(), secret) {
				t.Errorf("exit %d (want %d), and the output holds the secret %v:\nstdout:\n%s\nstderr:\n%s", code, exitUsage, strings.Contains(stdout.String()+stderr.String(), secret), stdout.String(), stderr.String())
			}
		})
	}
	t.Run("control: a URL with no password", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"--config", emptyConfig(t), "--judge", "judge/claude-test", "--case", "http://127.0.0.1:1/api/meetings/m1=testdata/list.json"}, &stdout, &stderr, connectTo(&sameWords{t: t}))
		if code != exitUsage || !strings.Contains(stderr.String(), "http://127.0.0.1:1/api/meetings/m1") {
			t.Errorf("exit %d, stderr %q; want 2, naming the URL", code, stderr.String())
		}
	})
}

// TestANotesURLThatRedirectsIsRefused fails if a notes URL that answers
// with a redirect is followed, which would read a URL notesURL never
// checked, such as one with a key in its query, or if the error of a
// redirect whose Location does not parse, which quotes that Location,
// reaches the output with its password or query.
func TestANotesURLThatRedirectsIsRefused(t *testing.T) {
	const secret = "r3direct-s3cret"
	body, err := os.ReadFile("testdata/meeting.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/meetings/moved":
			http.Redirect(w, r, "/api/meetings/m-1?key="+secret, http.StatusFound)
		case "/api/meetings/broken":
			userinfo := "user:" + secret + "%zz"
			location := "http://" + userinfo
			location += "@127.0.0.1/x?key=" + secret
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
		default:
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(srv.Close)
	for _, path := range []string{"/api/meetings/moved", "/api/meetings/broken"} {
		_, _, err := readNotes(t.Context(), http.DefaultClient, srv.URL+path)
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: read with error %v; want a refusal that holds no part of the Location", path, err)
		}
	}
	if _, _, err := readNotes(t.Context(), http.DefaultClient, srv.URL+"/api/meetings/m-1"); err != nil {
		t.Errorf("control: the meeting itself read with error %v", err)
	}
}
