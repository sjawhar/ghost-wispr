package contracts

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// GithubStatusMarker names the repository, status context and commit of a delivery whose body the
// lane left out.
type GithubStatusMarker struct {
	Repository string
	ObjectName string
	HeadSHA    string
}

// GithubStatusEvent is what the JSON of a `status` message says: the marker of a body the lane left
// out, or the delivery's observation and the number its repository's id member holds, cut to a whole
// one and 0 where that member holds no number.
type GithubStatusEvent struct {
	Marker       *GithubStatusMarker
	Observation  StatusObservation
	RepositoryID int64
}

// DecodeGithubStatusEvent reads the JSON of a `status` message. A body_omitted member of any value
// makes it a marker. A delivery maps as GithubStatusEventObservation maps its decoded body: a
// member's name matches in its own case alone, a number is read as a float64, a text member that
// holds no string reads as absent, and an id that holds no whole number is written as Go prints
// its value. Malformed JSON, a number past float64 anywhere, a marker that names no object, and a
// delivery with no context or no commit are errors.
func DecodeGithubStatusEvent(payload []byte) (GithubStatusEvent, error) {
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil {
		return GithubStatusEvent{}, fmt.Errorf("decode the payload: %w", err)
	}
	if _, omitted := body["body_omitted"]; omitted {
		var marker struct {
			Repository string `json:"repository"`
			ObjectName string `json:"object_name"`
			HeadSHA    string `json:"head_sha"`
		}
		if err := json.Unmarshal(payload, &marker); err != nil {
			return GithubStatusEvent{}, fmt.Errorf("decode the marker: %w", err)
		}
		if marker.ObjectName == "" || marker.HeadSHA == "" || !strings.Contains(marker.Repository, "/") {
			return GithubStatusEvent{}, fmt.Errorf("the marker names context %q at %q of %q", marker.ObjectName, marker.HeadSHA, marker.Repository)
		}
		return GithubStatusEvent{Marker: new(GithubStatusMarker(marker))}, nil
	}
	observation, ok := GithubStatusEventObservation(body)
	if !ok {
		return GithubStatusEvent{}, errors.New("the delivery names no context or no commit")
	}
	repositoryID, _ := nested(body, "repository", "id").(float64)
	return GithubStatusEvent{Observation: observation, RepositoryID: int64(repositoryID)}, nil
}
