package audio

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestCloseSessionClosesTheRecordingAndEndSessionSavesIt: CloseSession
// closes the recording at once, saving nothing, so the audio taken after it
// counts as taken since the close and is not in the recording; the closed
// raw recording is in use until EndSession saves it, which saves exactly the
// audio from before the close. A second CloseSession, and one for another
// session, close nothing, and EndSession for another session saves nothing.
// The control is the same audio with EndSession alone, which closes and
// saves in one call.
func TestCloseSessionClosesTheRecordingAndEndSessionSavesIt(t *testing.T) {
	for _, closeFirst := range []bool{true, false} {
		name := "CloseSession, then EndSession"
		if !closeFirst {
			name = "control: EndSession alone"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			recorder := NewRecorder(dir)
			encodes := 0
			recorder.encode = func(_ context.Context, rawPath, sessionID string, _ int) (string, error) {
				encodes++
				data, err := os.ReadFile(rawPath)
				if err != nil {
					return "", err
				}
				out := filepath.Join(dir, sessionID+".mp3")
				return out, os.WriteFile(out, data, 0o644)
			}
			if err := recorder.StartSession("meeting"); err != nil {
				t.Fatal(err)
			}
			writer := recorder.Writer(bytes.NewBuffer(nil))
			before := []byte{1, 2, 3, 4}
			if _, err := writer.Write(before); err != nil {
				t.Fatal(err)
			}
			if closeFirst {
				if err := recorder.CloseSession("other"); err != nil {
					t.Fatal(err)
				}
				if _, closed := recorder.SinceClose(); closed {
					t.Fatal("CloseSession of another session closed the recording")
				}
				if err := recorder.CloseSession("meeting"); err != nil {
					t.Fatal(err)
				}
				if since, closed := recorder.SinceClose(); !closed || since != 0 {
					t.Fatalf("after CloseSession SinceClose = %v, %v; want 0, true", since, closed)
				}
				if encodes != 0 {
					t.Fatalf("CloseSession encoded %d times, want none", encodes)
				}
				if kept := recorder.KeptRawSessions(); slices.Contains(kept, "meeting") {
					t.Fatalf("the closed recording is kept for a later save while EndSession owes its save: %q", kept)
				}
				if err := recorder.CloseSession("meeting"); err != nil {
					t.Fatalf("a second CloseSession: %v", err)
				}
				if _, err := writer.Write([]byte{9, 9}); err != nil {
					t.Fatal(err)
				}
				if path, err := recorder.EndSession("other"); path != "" || err != nil {
					t.Fatalf("EndSession of another session = (%q, %v), want nothing", path, err)
				}
			}
			path, err := recorder.EndSession("meeting")
			if err != nil {
				t.Fatal(err)
			}
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(saved, before) || encodes != 1 {
				t.Fatalf("EndSession saved %v in %d encodes, want %v in one: only the audio from before the close", saved, encodes, before)
			}
			if path, err := recorder.EndSession("meeting"); path != "" || err != nil || encodes != 1 {
				t.Fatalf("a second EndSession = (%q, %v) after %d encodes, want nothing saved again", path, err, encodes)
			}
		})
	}
}
