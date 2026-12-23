package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/llm"
)

// entry is one decision, action item or open question, of a list or of the
// notes: its words, and a decision's status or an owner as written. kind
// and num (from 1, within its kind) are set by score.
type entry struct {
	Text   string
	Status string
	Owner  string
	kind   kind
	num    int
}

// items are the decisions and action items of one meeting's list or notes,
// and the notes' open questions; a list has none.
type items struct {
	Decisions     []entry
	ActionItems   []entry
	OpenQuestions []entry
}

// origin is what a meeting's body says of the notes read from it: the
// meeting's id, the notes' version and their status. Bare notes have none.
type origin struct {
	meeting string
	version int
	status  string
}

// maxBody is the largest meeting or notes body read, far above any
// meeting's notes.
const maxBody = 16 << 20

// parseCase splits a --case value into its notes and its list at its first
// "=", and, when the notes are a URL, at the first "=" after its host,
// since a password may hold one. It refuses notes that are a URL it would
// not read (notesURL) before the list, whose path could then be a query's
// value or a password's end, is read.
func parseCase(arg string) (notes, list string, err error) {
	from := 0
	if isURL(arg) {
		host := strings.Index(arg, "://") + len("://")
		from = len(arg)
		if end := strings.IndexAny(arg[host:], "/?#"); end >= 0 {
			from = host + end
		}
	}
	if cut := strings.Index(arg[from:], "="); cut >= 0 {
		notes, list = arg[:from+cut], arg[from+cut+1:]
	}
	if notes == "" || list == "" {
		return "", "", fmt.Errorf("--case %s: want NOTES=LIST, the notes' file or URL and the list's file", printable(arg))
	}
	if isURL(notes) {
		if _, err := notesURL(notes); err != nil {
			return "", "", fmt.Errorf("--case: %w", err)
		}
	}
	return notes, list, nil
}

// isURL reports whether source is a URL to read with GET rather than a
// file, by its scheme alone, so that a URL that does not parse is never
// read, nor printed, as a file's path.
func isURL(source string) bool {
	lower := strings.ToLower(source)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// notesURL parses source, a URL, as one notes-eval reads. One with a query
// or a fragment is refused: GET /api/meetings/{id} takes neither, and a
// query's values can be keys. No error quotes the URL's password, nor any
// part of a URL that does not parse, which can hold one.
func notesURL(source string) (*url.URL, error) {
	u, err := url.Parse(source)
	if err != nil {
		return nil, errors.New("a notes URL that does not parse (it is not printed: it can hold a password)")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return nil, fmt.Errorf("the notes URL %s has a query or a fragment, which GET /api/meetings/{id} does not take (it is not printed: its values can be keys)", bare(u))
	}
	return u, nil
}

// bare is u as a message may print it: without its password, query or
// fragment.
func bare(u *url.URL) string {
	c := *u
	c.RawQuery, c.ForceQuery, c.Fragment, c.RawFragment = "", false, "", ""
	return c.Redacted()
}

// printable is source as the command may print it: a file's path as it is,
// a URL without its password, query or fragment, and no part of a URL
// that does not parse.
func printable(source string) string {
	if !isURL(source) {
		return source
	}
	u, err := url.Parse(source)
	if err != nil {
		return "(a URL that does not parse, not printed)"
	}
	return bare(u)
}

// readList reads the list an attendee wrote: a JSON object of decisions,
// each with its words and one of R8's six statuses, and action items, each
// with its words and its owner ("" when nobody took it). It refuses any
// field it does not read, so a misspelled one is not dropped, and a list
// without its decisions or its action items, which would score the meeting
// as one with none: a list of none says so with [].
func readList(path string) (items, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return items{}, err
	}
	var file struct {
		Decisions []struct {
			Text   string  `json:"text"`
			Status *string `json:"status"`
		} `json:"decisions"`
		ActionItems []struct {
			Text  string  `json:"text"`
			Owner *string `json:"owner"`
		} `json:"action_items"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return items{}, fmt.Errorf("%s: not a list of decisions and action items: %w", path, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return items{}, fmt.Errorf("%s: more than one JSON value", path)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return items{}, fmt.Errorf("%s: not a list of decisions and action items", path)
	}
	for _, name := range []string{"decisions", "action_items"} {
		if raw, ok := fields[name]; !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return items{}, fmt.Errorf("%s has no %q; write [] for none", path, name)
		}
	}
	var list items
	for i, d := range file.Decisions {
		where := fmt.Sprintf("%s: decision %d", path, i+1)
		switch {
		case strings.TrimSpace(d.Text) == "":
			return items{}, fmt.Errorf("%s has no words", where)
		case d.Status == nil:
			return items{}, fmt.Errorf("%s has no status", where)
		}
		if _, ok := parseStatus(*d.Status); !ok {
			return items{}, fmt.Errorf("%s has the status %q; want one of %s", where, *d.Status, strings.Join(statusNames[1:], ", "))
		}
		list.Decisions = append(list.Decisions, entry{Text: d.Text, Status: *d.Status})
	}
	for i, a := range file.ActionItems {
		where := fmt.Sprintf("%s: action item %d", path, i+1)
		switch {
		case strings.TrimSpace(a.Text) == "":
			return items{}, fmt.Errorf("%s has no words", where)
		case a.Owner == nil:
			return items{}, fmt.Errorf(`%s has no owner field; write "owner": "" for an item nobody took`, where)
		}
		list.ActionItems = append(list.ActionItems, entry{Text: a.Text, Owner: *a.Owner})
	}
	if len(list.Decisions) == 0 && len(list.ActionItems) == 0 {
		return items{}, fmt.Errorf("%s has no entry: an attendee's list holds the meeting's decisions or action items, so an empty one is a list nobody wrote", path)
	}
	return list, nil
}

// readNotes reads a meeting's notes from source: a URL, read with GET as
// Ghost Wispr's GET /api/meetings/{id} answers, or a file holding such a
// body or bare notes in C2's shape. Of the notes it reads each decision's
// words and status and each action item's words and owner. A meeting whose
// notes are null has none yet, and notes without C2's decisions or action
// items are no notes of C2's: both are refused rather than scored as
// empty. A null list is none, as Go writes an empty one.
func readNotes(ctx context.Context, client *http.Client, source string) (items, origin, error) {
	data, err := readSource(ctx, client, source)
	if err != nil {
		return items{}, origin{}, err
	}
	where := printable(source)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || top == nil {
		return items{}, origin{}, fmt.Errorf("%s: not a JSON object of a meeting or its notes", where)
	}
	notes, from := data, origin{}
	if raw, isMeeting := top["notes"]; isMeeting {
		var meeting struct {
			ID           string `json:"id"`
			NotesVersion int    `json:"notes_version"`
			NotesStatus  string `json:"notes_status"`
		}
		if err := json.Unmarshal(data, &meeting); err != nil {
			return items{}, origin{}, fmt.Errorf("%s: not a meeting: %w", where, err)
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return items{}, origin{}, fmt.Errorf("%s: meeting %q has no notes yet (notes_status %q)", where, meeting.ID, meeting.NotesStatus)
		}
		notes, from = raw, origin{meeting: meeting.ID, version: meeting.NotesVersion, status: meeting.NotesStatus}
	} else if top["decisions"] == nil && top["action_items"] == nil {
		return items{}, origin{}, fmt.Errorf("%s: holds no notes: neither a meeting's notes nor decisions or action items", where)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(notes, &fields); err != nil || fields == nil {
		return items{}, origin{}, fmt.Errorf("%s: the notes are not a JSON object", where)
	}
	for _, name := range []string{"decisions", "action_items"} {
		if _, ok := fields[name]; !ok {
			return items{}, origin{}, fmt.Errorf("%s: the notes have no %q, which C2's notes hold", where, name)
		}
	}
	var c2 struct {
		Decisions []struct {
			Text   string `json:"text"`
			Status string `json:"status"`
		} `json:"decisions"`
		ActionItems []struct {
			Text  string `json:"text"`
			Owner string `json:"owner"`
		} `json:"action_items"`
		OpenQuestions []struct {
			Text  string `json:"text"`
			Owner string `json:"owner"`
		} `json:"open_questions"`
	}
	if err := json.Unmarshal(notes, &c2); err != nil {
		return items{}, origin{}, fmt.Errorf("%s: notes not in C2's shape: %w", where, err)
	}
	var got items
	for _, d := range c2.Decisions {
		got.Decisions = append(got.Decisions, entry{Text: d.Text, Status: d.Status})
	}
	for _, a := range c2.ActionItems {
		got.ActionItems = append(got.ActionItems, entry{Text: a.Text, Owner: a.Owner})
	}
	for _, q := range c2.OpenQuestions {
		got.OpenQuestions = append(got.OpenQuestions, entry{Text: q.Text, Owner: q.Owner})
	}
	return got, from, nil
}

// readSource reads the body at source: a URL with GET (notesURL), else a
// file. A redirect is not followed: GET /api/meetings/{id} answers none,
// and its Location is a URL notesURL never checked.
func readSource(ctx context.Context, client *http.Client, source string) ([]byte, error) {
	if !isURL(source) {
		return os.ReadFile(source)
	}
	u, err := notesURL(source)
	if err != nil {
		return nil, err
	}
	where := bare(u)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", where, quietGet(err))
	}
	req.Header.Set("Accept", "application/json")
	once := *client
	once.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := once.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", where, quietGet(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", where, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", where, err)
	}
	if len(data) > maxBody {
		return nil, fmt.Errorf("GET %s: the body is longer than %d bytes", where, maxBody)
	}
	return data, nil
}

// quietGet is a GET's error with no URL in it: the transport error's own
// URL dropped (llm.QuietError), and an error whose words still quote one,
// as a redirect's unparsable Location does, replaced, since that URL can
// hold a password or a key.
func quietGet(err error) error {
	err = llm.QuietError(err)
	if strings.Contains(err.Error(), "://") {
		return errors.New("the request failed, with an error that quotes a URL, so it is not printed")
	}
	return err
}
