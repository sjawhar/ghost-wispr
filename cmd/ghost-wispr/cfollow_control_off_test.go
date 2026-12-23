//go:build !cfollowcontrol

package main

import (
	"context"
	"log/slog"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

type uncopiedDocuments struct{ writes int }

func (d *uncopiedDocuments) PutDocument(context.Context, string, string, string) (dispatch.Created, error) {
	d.writes++
	return dispatch.Created{}, nil
}

// TestTheOrdinaryBuildCopiesNoSummary fails if a build without the
// cfollowcontrol tag writes a meeting's notes to Dispatch when it announces
// them: outside that control, notes go only to an issue someone asked for.
func TestTheOrdinaryBuildCopiesNoSummary(t *testing.T) {
	documents := &uncopiedDocuments{}
	announced := 0
	announce := announceMeetingNotes(func(context.Context, string) error {
		announced++
		return nil
	}, nil, documents, slog.Default())

	if err := announce(t.Context(), "meeting-20261223T150010Z"); err != nil {
		t.Fatalf("announce: %v", err)
	}
	if announced != 1 || documents.writes != 0 {
		t.Errorf("announced %d times and wrote %d documents, want one announcement and no document", announced, documents.writes)
	}
}
