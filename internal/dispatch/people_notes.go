package dispatch

import (
	"context"
	"slices"
	"strings"
	"time"
)

// ghostWisprMark begins the line that ends each text Ghost Wispr writes to
// Dispatch (Attribution, and the voice's own in internal/voice/tools). Its
// writes carry no other sign: the Pi's session names an owner, as a
// person's agent does.
const ghostWisprMark = "written by Ghost Wispr"

// PersonNote is a comment or a document on an issue that a person wrote, or
// that an agent wrote for its owner: Ref is its dispatch:// reference,
// Author the person's email, At when it was written (a document's newest
// version by such an author in the time read), Text its words (a document's
// current text).
type PersonNote struct {
	Ref    string
	Author string
	At     time.Time
	Text   string
}

type noteComment struct {
	ID        string     `json:"id"`
	Author    Actor      `json:"author"`
	CreatedAt time.Time  `json:"created_at"`
	DeletedAt *time.Time `json:"deleted_at"`
	Body      string     `json:"body"`
}

type noteDocument struct {
	Slug     string `json:"slug"`
	Kind     string `json:"kind"`
	Versions []struct {
		Authors   []Actor   `json:"authors"`
		CreatedAt time.Time `json:"created_at"`
	} `json:"versions"`
}

// PeopleNotes reads what people wrote on issue key from from to to, oldest
// first: each comment not deleted, and each document with a version written
// then, at its current text. A user writes as themself; a session writes for
// its owner, and one with no owner, like the system, writes for nobody. Ghost
// Wispr's own writing is left out: a text that carries its attribution
// (ghostWisprMark), what the unit's own session wrote, and the documents
// skip names by slug. Files and images are no notes.
func (c *Client) PeopleNotes(ctx context.Context, key string, from, to time.Time, skip []string) ([]PersonNote, error) {
	key, err := NormalizeIssueKey(key)
	if err != nil {
		return nil, err
	}
	own := ""
	if c.actorSource != nil {
		own = strings.TrimSpace(c.actorSource())
	}
	person := func(a *Actor) string {
		switch {
		case a.Kind == "user":
			return a.ID
		case a.Kind == "session" && a.ID != own:
			return a.Owner
		}
		return ""
	}
	within := func(at time.Time) bool { return !at.Before(from) && !at.After(to) }
	written := func(text string) bool {
		return strings.TrimSpace(text) != "" && !strings.Contains(text, ghostWisprMark)
	}

	var comments []noteComment
	if err := c.get(ctx, "comments", "/api/v1/issues/"+key+"/comments", nil, &comments); err != nil {
		return nil, err
	}
	var notes []PersonNote
	for i := range comments {
		comment := &comments[i]
		author := person(&comment.Author)
		if comment.DeletedAt != nil || author == "" || !within(comment.CreatedAt) || !written(comment.Body) {
			continue
		}
		notes = append(notes, PersonNote{Ref: "dispatch://" + key + "/comment/" + comment.ID, Author: author, At: comment.CreatedAt, Text: comment.Body})
	}

	var documents []noteDocument
	if err := c.get(ctx, "documents", "/api/v1/issues/"+key+"/artifacts", nil, &documents); err != nil {
		return nil, err
	}
	for i := range documents {
		document := &documents[i]
		if document.Kind != "doc" || slices.Contains(skip, document.Slug) {
			continue
		}
		var note PersonNote
		for _, version := range document.Versions {
			if !within(version.CreatedAt) || version.CreatedAt.Before(note.At) {
				continue
			}
			for j := range version.Authors {
				if author := person(&version.Authors[j]); author != "" {
					note.Author, note.At = author, version.CreatedAt
					break
				}
			}
		}
		if note.Author == "" {
			continue
		}
		text, err := c.DocumentText(ctx, key, document.Slug)
		if err != nil {
			return nil, err
		}
		if !written(text) {
			continue
		}
		note.Ref, note.Text = "dispatch://"+key+"/artifact/"+document.Slug, text
		notes = append(notes, note)
	}
	slices.SortStableFunc(notes, func(a, b PersonNote) int { return a.At.Compare(b.At) })
	return notes, nil
}
