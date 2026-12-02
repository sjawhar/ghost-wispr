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
)

var (
	projectKeyPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
	blockIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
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

// Read reads one item that a dispatch:// reference names. Pinned references
// read the declared document version; comments, asks, and messages are never
// silently substituted with their current text.
func (c *Client) Read(ctx context.Context, ref string) (Item, error) {
	parsed, err := parseReference(ref)
	if err != nil {
		return Item{}, err
	}
	switch parsed.kind {
	case referenceIssue:
		issue, err := c.Issue(ctx, parsed.issue)
		if err != nil {
			return Item{}, err
		}
		return Item{Kind: string(referenceIssue), Ref: parsed.ref, Title: issue.Title, Status: issue.Status}, nil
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
		item.Title, item.Status = issue.Title, issue.Status
	}
	text, err := c.documentText(ctx, ref)
	if err != nil {
		return Item{}, err
	}
	item.Text = text
	return item, nil
}

func (c *Client) documentText(ctx context.Context, ref *reference) (string, error) {
	var answer struct {
		Markdown string          `json:"markdown"`
		Blocks   json.RawMessage `json:"blocks"`
	}
	path := ""
	if ref.issue != "" {
		path = "/api/v1/issues/" + ref.issue + "/artifacts/" + ref.slug
	} else {
		path = "/api/v1/projects/" + ref.project + "/artifacts/" + ref.slug
	}
	if ref.version > 0 {
		path += "/versions/" + strconv.Itoa(ref.version)
	} else {
		path += "/text"
	}
	params := url.Values(nil)
	if ref.block != "" {
		params = url.Values{"blocks": {"true"}}
	}
	if err := c.get(ctx, "document", path, params, &answer); err != nil {
		return "", err
	}
	if ref.block != "" {
		return documentBlock(answer.Markdown, answer.Blocks, ref.block)
	}
	return answer.Markdown, nil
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
		Comment struct {
			Body string `json:"body"`
		} `json:"comment"`
		Ask struct {
			Question string          `json:"question"`
			State    string          `json:"state"`
			Options  json.RawMessage `json:"options"`
			Answer   json.RawMessage `json:"answer"`
		} `json:"ask"`
		Message struct {
			ID   string `json:"id"`
			Body string `json:"body"`
		} `json:"message"`
		Replies []struct {
			ID   string `json:"id"`
			Body string `json:"body"`
		} `json:"replies"`
	}
	var path, text, status string
	switch ref.kind {
	case referenceComment:
		path = "/api/v1/comments/" + ref.id
	case referenceAsk:
		path = "/api/v1/asks/" + ref.id
	case referenceMessage:
		path = "/api/v1/messages/" + ref.id
	default:
		return Item{}, refuseReference("that reference kind is not readable")
	}
	if err := c.get(ctx, string(ref.kind), path, nil, &answer); err != nil {
		return Item{}, err
	}
	switch ref.kind {
	case referenceComment:
		text = answer.Comment.Body
	case referenceAsk:
		text = answer.Ask.Question
		status = answer.Ask.State
		if len(answer.Ask.Options) != 0 {
			text += "\nOptions: " + string(answer.Ask.Options)
		}
		if len(answer.Ask.Answer) != 0 && string(answer.Ask.Answer) != "null" {
			text += "\nAnswer: " + string(answer.Ask.Answer)
		}
	case referenceMessage:
		if answer.Message.ID == ref.id {
			text = answer.Message.Body
			break
		}
		for _, reply := range answer.Replies {
			if reply.ID == ref.id {
				text = reply.Body
				break
			}
		}
		if text == "" {
			return Item{}, refuseReference("message %q was not returned in its thread", ref.id)
		}
	}
	return Item{Kind: string(ref.kind), Ref: ref.ref, Status: status, Text: text}, nil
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
		if err != nil || id == "" || version != 0 || fragmentVersion != 0 {
			return reference{}, refuseReference("a pin applies only to a document")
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
		if err != nil || id == "" || version != 0 || pin != 0 || fragmentVersion != 0 {
			return reference{}, refuseReference("a pin applies only to a document")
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
