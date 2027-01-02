//go:build !callfault

package main

// beforeResummarizeStart runs in a Regenerate's start, just before it starts
// the summary (resummarizeUntilStop): in the release build, nothing. The
// callfault build's (summary_start_hook_callfault.go) runs the hook a test
// sets there.
func beforeResummarizeStart(string) {}
