//go:build !cfollowcontrol

package main

import (
	"context"
	"log/slog"

	"github.com/sjawhar/ghost-wispr/internal/session"
)

// announceMeetingNotes is the meeting runner's announcement outside the
// cfollowcontrol build (cfollow_control.go): the announcement alone, and no
// copy of the notes anywhere.
func announceMeetingNotes(announce func(context.Context, string) error, _ session.MeetingStore, _ session.DocumentWriter, _ *slog.Logger) func(context.Context, string) error {
	return announce
}
