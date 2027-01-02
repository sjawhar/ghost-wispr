//go:build callfault

package main

// resummarizeStartHook, when set, runs in a Regenerate's start, just before
// it starts the summary (beforeResummarizeStart): a test sets it to change
// the session's text there, between where a Regenerate that read its text
// before its start would read it and the start. Nothing in the app sets it.
var resummarizeStartHook func(sessionID string)

// beforeResummarizeStart runs resummarizeStartHook, if a test set it.
func beforeResummarizeStart(sessionID string) {
	if hook := resummarizeStartHook; hook != nil {
		hook(sessionID)
	}
}
