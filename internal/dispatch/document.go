package dispatch

import (
	"context"
	"errors"
	"net/http"
)

// PutDocument writes body as document slug on issue key: Dispatch makes
// the document when the issue has none of that name, and its next version
// when it has (POST /api/v1/issues/{key}/artifacts takes both). The
// document's name is its slug, so its slug is the one asked for.
func (c *Client) PutDocument(ctx context.Context, key, slug, body string) (Created, error) {
	actor, err := c.writeActor()
	if err != nil {
		return Created{}, err
	}
	key, err = NormalizeIssueKey(key)
	if err != nil {
		return Created{}, err
	}
	if !validSlug(slug) {
		return Created{}, errors.New("dispatch: invalid document slug")
	}
	var answer struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	err = c.write(ctx, http.MethodPost, "/api/v1/issues/"+key+"/artifacts", struct {
		Name    string     `json:"name"`
		Content string     `json:"content"`
		Actor   writeActor `json:"actor"`
	}{slug, quotePartyAddresses(body), actor}, &answer, false)
	if err != nil {
		return Created{}, err
	}
	if answer.ID == "" {
		return Created{}, errors.New("dispatch: document answer has no id")
	}
	if answer.Slug != "" {
		slug = answer.Slug
	}
	return Created{ID: answer.ID, Key: key, Link: "dispatch://" + key + "/artifact/" + slug}, nil
}

// Attribution is the line each text Ghost Wispr writes to Dispatch at a
// person's request ends with: who asked for it ("a person in the meeting"
// when no name was heard), and the day, YYYY-MM-DD, of the meeting it was
// asked in (storage.MeetingDay).
func Attribution(requester, meetingDay string) string {
	if requester == "" {
		requester = "a person in the meeting"
	}
	return "written by Ghost Wispr at the request of " + requester + ", in the meeting of " + meetingDay
}
