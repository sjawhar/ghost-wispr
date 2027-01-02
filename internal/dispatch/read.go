package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	projectKeyPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
	blockIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

var (
	// ErrNoDocument is a reference to a document whose issue or project has none
	// of that name.
	ErrNoDocument = errors.New("dispatch: no document there has that name")
	// ErrNoText is a read of a file or an image.
	ErrNoText = errors.New("dispatch: that is a file or an image, which has no text to read")
)

const acceptedReferenceForms = "accepted forms: dispatch://ISSUE-1, dispatch://ISSUE-1/spec[#b-block][@vN], dispatch://ISSUE-1/artifact/name[#b-block][@vN], dispatch://ISSUE-1/comment/id[#b-block], dispatch://ISSUE-1/ask/id[#b-block], dispatch://ISSUE-1/message/id[#b-block], dispatch://PROJECT/artifact/name[#b-block][@vN], dispatch://PROJECT/artifact/name/comment/id[#b-block], or dispatch://PROJECT/artifact/name/ask/id[#b-block]"

type referenceKind string

const (
	referenceIssue    referenceKind = "issue"
	referenceDocument referenceKind = "document"
	referenceComment  referenceKind = "comment"
	referenceAsk      referenceKind = "ask"
	referenceMessage  referenceKind = "message"
)

type reference struct {
	kind    referenceKind
	issue   string
	project string
	slug    string
	id      string
	block   string
	version int
	ref     string
}

type referenceRefusal struct{ message string }

func (r *referenceRefusal) Error() string {
	return "dispatch: refused BAD_REFERENCE: " + r.message
}

// IsRefused reports whether err is a locally refused Dispatch reference.
func IsRefused(err error) bool {
	var refusal *referenceRefusal
	return errors.As(err, &refusal)
}

// Read reads one item that a dispatch:// reference names. A read of an issue
// gives what a person needs to talk about it (readIssue). Pinned references
// read the declared document version; comments, asks, and messages are never
// silently substituted with their current text.
func (c *Client) Read(ctx context.Context, ref string) (Item, error) {
	parsed, err := parseReference(ref)
	if err != nil {
		return Item{}, err
	}
	switch parsed.kind {
	case referenceIssue:
		return c.readIssue(ctx, &parsed)
	case referenceDocument:
		return c.readDocument(ctx, &parsed)
	case referenceComment, referenceAsk, referenceMessage:
		return c.readItem(ctx, &parsed)
	default:
		return Item{}, refuseReference("that reference names no readable Dispatch item")
	}
}

func (c *Client) readDocument(ctx context.Context, ref *reference) (Item, error) {
	item := Item{Kind: string(referenceDocument), Ref: ref.ref}
	id := ""
	if ref.issue != "" {
		issue, err := c.Issue(ctx, ref.issue)
		if err != nil {
			return Item{}, err
		}
		if ref.slug == "" {
			ref.slug = issue.PrimaryDocument()
			if ref.slug == "" {
				return Item{}, refuseReference("issue %s has no primary document for spec", ref.issue)
			}
		}
		for _, artifact := range issue.Artifacts {
			if artifact.Slug == ref.slug {
				id = artifact.ID
			}
		}
		item.Title, item.Status = issue.Title, issue.Status
	}
	text, err := c.documentText(ctx, ref, id)
	if err != nil {
		return Item{}, err
	}
	item.Text = text
	return item, nil
}

// document is one document as Dispatch answers it. A file or an image has no
// Markdown, and neither has a document whose text the read did not include.
type document struct {
	ID       string          `json:"id"`
	Slug     string          `json:"slug"`
	Markdown *string         `json:"markdown"`
	Version  int             `json:"version"`
	Blocks   json.RawMessage `json:"blocks"`
}

func (d *document) text() (string, error) {
	if d.Markdown == nil {
		return "", ErrNoText
	}
	return *d.Markdown, nil
}

// document reads the document at path, an id or an id with a version.
func (c *Client) document(ctx context.Context, path, include string) (document, error) {
	path = apiRoot + "artifacts/" + path
	if include != "" {
		path += "?include=" + include
	}
	var found document
	err := c.get(ctx, "document", path, &found)
	return found, err
}

// findDocument reads the document of ref's issue or project at ref's slug, a
// retired one too, or the one whose file name that is. Where there is none,
// Dispatch answers a list with no rows.
func (c *Client) findDocument(ctx context.Context, ref *reference, include string) (document, error) {
	params := url.Values{"slug": {ref.slug}}
	if include != "" {
		params.Set("include", include)
	}
	if ref.issue != "" {
		params.Set("issue", ref.issue)
	} else {
		// The list of a project also holds the documents of its issues.
		params.Set("project", ref.project)
		params.Set("issue", "none")
	}
	rows, err := ReadList(ctx, apiRoot+"artifacts?"+params.Encode(), func(d *document) string { return d.ID }, c.reader("document"))
	if err != nil {
		return document{}, err
	}
	for i := range rows {
		if rows[i].Slug == ref.slug || len(rows) == 1 {
			return rows[i], nil
		}
	}
	return document{}, ErrNoDocument
}

// documentText reads the text that ref names. id is the document's id where
// the caller has it.
func (c *Client) documentText(ctx context.Context, ref *reference, id string) (string, error) {
	var found document
	var err error
	// A version always holds its text.
	current, pinned := "text", ""
	if ref.block != "" {
		current, pinned = "text,blocks", "blocks"
	}
	switch {
	case ref.version > 0:
		if id == "" {
			if found, err = c.findDocument(ctx, ref, ""); err != nil {
				return "", err
			}
			id = found.ID
		}
		found, err = c.document(ctx, id+"/versions/"+strconv.Itoa(ref.version), pinned)
	case id != "":
		found, err = c.document(ctx, id, current)
	default:
		found, err = c.findDocument(ctx, ref, current)
	}
	if err != nil {
		return "", err
	}
	text, err := found.text()
	if err != nil || ref.block == "" {
		return text, err
	}
	return documentBlock(text, found.Blocks, ref.block)
}

func documentBlock(markdown string, encoded json.RawMessage, id string) (string, error) {
	if len(encoded) == 0 {
		return "", refuseReference("document block %q was not returned", id)
	}
	var blocks []struct {
		ID   string `json:"id"`
		From int    `json:"from"`
		To   int    `json:"to"`
	}
	if err := json.Unmarshal(encoded, &blocks); err != nil {
		return "", fmt.Errorf("decode document blocks: %w", err)
	}
	for _, block := range blocks {
		if block.ID != id {
			continue
		}
		if block.From < 0 || block.To < block.From || block.To > len(markdown) {
			return "", refuseReference("document block %q has invalid byte offsets", id)
		}
		return markdown[block.From:block.To], nil
	}
	return "", refuseReference("document block %q was not returned", id)
}

func (c *Client) readItem(ctx context.Context, ref *reference) (Item, error) {
	var answer struct {
		ID        string          `json:"id"`
		Body      string          `json:"body"`
		DeletedAt *time.Time      `json:"deleted_at"`
		Question  string          `json:"question"`
		State     string          `json:"state"`
		Options   json.RawMessage `json:"options"`
		Answer    json.RawMessage `json:"answer"`
	}
	path := ""
	switch ref.kind {
	case referenceComment, referenceMessage:
		path = apiRoot + "comments/" + ref.id
	case referenceAsk:
		path = apiRoot + "asks/" + ref.id
	default:
		return Item{}, refuseReference("that reference kind is not readable")
	}
	if err := c.get(ctx, string(ref.kind), path, &answer); err != nil {
		return Item{}, err
	}
	if answer.ID == "" {
		return Item{}, fmt.Errorf("dispatch: the %s answer holds no %s", ref.kind, ref.kind)
	}
	item := Item{Kind: string(ref.kind), Ref: ref.ref, Text: answer.Body}
	if answer.DeletedAt != nil {
		item.Status = "deleted"
	}
	if ref.kind == referenceAsk {
		item.Text, item.Status = answer.Question, answer.State
		if len(answer.Options) != 0 {
			item.Text += "\nOptions: " + string(answer.Options)
		}
		if len(answer.Answer) != 0 && string(answer.Answer) != "null" {
			item.Text += "\nAnswer: " + string(answer.Answer)
		}
	}
	return item, nil
}

func parseReference(raw string) (reference, error) {
	ref := strings.TrimSpace(raw)
	parsed, err := url.Parse(ref)
	if err != nil || parsed.Scheme != "dispatch" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Opaque != "" {
		return reference{}, refuseReference(acceptedReferenceForms)
	}
	parts, err := referenceParts(parsed.EscapedPath())
	if err != nil {
		return reference{}, err
	}
	block, fragmentVersion, err := parseBlock(parsed.Fragment)
	if err != nil {
		return reference{}, err
	}
	if issue, err := NormalizeIssueKey(parsed.Host); err == nil {
		return parseIssueReference(ref, issue, parts, block, fragmentVersion)
	}
	project := strings.ToUpper(parsed.Host)
	if !projectKeyPattern.MatchString(project) {
		return reference{}, refuseReference("project %q is not a Dispatch project key", parsed.Host)
	}
	return parseProjectReference(ref, project, parts, block, fragmentVersion)
}

func referenceParts(escapedPath string) ([]string, error) {
	path := strings.Trim(escapedPath, "/")
	if path == "" {
		return nil, nil
	}
	rawParts := strings.Split(path, "/")
	parts := make([]string, 0, len(rawParts))
	for _, raw := range rawParts {
		part, err := url.PathUnescape(raw)
		if err != nil || part == "" || strings.Contains(part, "/") {
			return nil, refuseReference("a reference path has an invalid part")
		}
		parts = append(parts, part)
	}
	return parts, nil
}

func parseIssueReference(raw, issue string, parts []string, block string, fragmentVersion int) (reference, error) {
	ref := reference{issue: issue, ref: raw, block: block}
	switch {
	case len(parts) == 0:
		if block != "" || fragmentVersion != 0 {
			return reference{}, refuseReference("only a document can name a block or pin")
		}
		ref.kind = referenceIssue
	case len(parts) == 1 && strings.HasPrefix(parts[0], "spec"):
		slug, version, err := splitPin(parts[0], "spec")
		if err != nil || slug != "spec" {
			return reference{}, refuseReference("an issue document is spec or artifact/name")
		}
		ref.kind, ref.version = referenceDocument, version
	case len(parts) == 2 && parts[0] == "artifact":
		slug, version, err := splitPin(parts[1], "")
		if err != nil || !validSlug(slug) {
			return reference{}, refuseReference("an artifact needs a document slug")
		}
		ref.kind, ref.slug, ref.version = referenceDocument, slug, version
	case len(parts) == 2 && oneOf(parts[0], "comment", "ask", "message"):
		id, version, err := splitPin(parts[1], "")
		if err != nil || version != 0 || fragmentVersion != 0 {
			return reference{}, refuseReference("a pin applies only to a document")
		}
		if !validSlug(id) {
			return reference{}, refuseReference("that is no id of a comment, an ask or a message")
		}
		ref.kind, ref.id = referenceKind(parts[0]), id
	default:
		return reference{}, refuseReference("accepted issue forms are issue, spec, artifact, comment, ask, and message")
	}
	if ref.kind == referenceDocument {
		if ref.version != 0 && fragmentVersion != 0 {
			return reference{}, refuseReference("a document has more than one pin")
		}
		if ref.version == 0 {
			ref.version = fragmentVersion
		}
	}
	return ref, nil
}

func parseProjectReference(raw, project string, parts []string, block string, fragmentVersion int) (reference, error) {
	if len(parts) < 2 || parts[0] != "artifact" {
		return reference{}, refuseReference("a project reference is project/artifact/name")
	}
	slug, version, err := splitPin(parts[1], "")
	if err != nil || !validSlug(slug) {
		return reference{}, refuseReference("a project artifact needs a document slug")
	}
	ref := reference{project: project, slug: slug, version: version, ref: raw, block: block}
	switch {
	case len(parts) == 2:
		ref.kind = referenceDocument
		if version != 0 && fragmentVersion != 0 {
			return reference{}, refuseReference("a document has more than one pin")
		}
		if version == 0 {
			ref.version = fragmentVersion
		}
	case len(parts) == 4 && oneOf(parts[2], "comment", "ask"):
		id, pin, err := splitPin(parts[3], "")
		if err != nil || version != 0 || pin != 0 || fragmentVersion != 0 {
			return reference{}, refuseReference("a pin applies only to a document")
		}
		if !validSlug(id) {
			return reference{}, refuseReference("that is no id of a comment or an ask")
		}
		ref.kind, ref.id = referenceKind(parts[2]), id
	default:
		return reference{}, refuseReference("accepted project forms are artifact, artifact/comment, and artifact/ask")
	}
	return ref, nil
}

func parseBlock(fragment string) (string, int, error) {
	if fragment == "" {
		return "", 0, nil
	}
	if !strings.HasPrefix(fragment, "b-") {
		return "", 0, refuseReference("a document block starts #b-")
	}
	block, version, err := splitPin(strings.TrimPrefix(fragment, "b-"), "")
	if err != nil || !blockIDPattern.MatchString(block) {
		return "", 0, refuseReference("a document block id is invalid")
	}
	return block, version, nil
}

func splitPin(value, required string) (string, int, error) {
	if required != "" && !strings.HasPrefix(value, required) {
		return "", 0, fmt.Errorf("required prefix missing")
	}
	pin := strings.LastIndex(value, "@v")
	if pin < 0 {
		return value, 0, nil
	}
	base, versionText := value[:pin], value[pin+2:]
	if base == "" || versionText == "" || strings.Contains(versionText, "@") {
		return "", 0, fmt.Errorf("invalid pin")
	}
	version, err := strconv.Atoi(versionText)
	if err != nil || version <= 0 {
		return "", 0, fmt.Errorf("invalid pin")
	}
	return base, version, nil
}

func validSlug(slug string) bool {
	return slugPattern.MatchString(slug) && !strings.Contains(slug, "..")
}

func oneOf(value string, choices ...string) bool {
	for _, choice := range choices {
		if value == choice {
			return true
		}
	}
	return false
}

func refuseReference(format string, args ...any) error {
	return &referenceRefusal{message: fmt.Sprintf(format, args...)}
}
