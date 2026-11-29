package main

import (
	"bytes"
	"testing"
)

// TestLinkVersionsPrintsTheList fails if ghost-wispr link-versions does not
// print the link versions this build accepts as one JSON array, [1], and
// exit 0, as the release step (deploy/pi/build-deploy-tarball.sh) needs; or
// if it takes an argument it does not use.
func TestLinkVersionsPrintsTheList(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runLinkVersionsCommand([]string{"link-versions"}, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("ghost-wispr link-versions: exit %d, stderr %q; want 0 and nothing", code, stderr.String())
	}
	if got := stdout.String(); got != "[1]\n" {
		t.Errorf("ghost-wispr link-versions printed %q, want %q", got, "[1]\n")
	}
	stdout.Reset()
	if code := runLinkVersionsCommand([]string{"link-versions", "extra"}, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
		t.Errorf("ghost-wispr link-versions extra: exit %d, stdout %q; want 2 and nothing", code, stdout.String())
	}
}
