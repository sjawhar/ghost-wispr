package session

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"
)

// TestAnEndsUnsealedWarningSaysWhatFollows fails if the warning an end logs,
// when the sealed hook reports the session's lines unsealed, says the
// refinement waits where no refinement does: with no batch transcription,
// with no recording, for a short session discarded, and for a test session,
// the end starts no refinement, and calls the hook once and not again. A
// reader of "its refinement waits" would wait for a call that never comes.
// The end that owes a refinement is the control: its warning says the
// refinement waits, and the wait calls the hook again.
func TestAnEndsUnsealedWarningSaysWhatFollows(t *testing.T) {
	runParallel(t)
	const (
		waits      = "the session's lines are not sealed for everything that counts them; its refinement waits until they are"
		notRefined = "the session's lines are not sealed for everything that counts them; the end starts no refinement (no batch transcription, or no recording) and does not call the hook again; a later refinement calls it first"
		discarded  = "the session's lines are not sealed for everything that counts them; the session is too short to keep, so the end starts no refinement and does not call the hook again"
		testOnly   = "the session's lines are not sealed for everything that counts them; a test session is not refined, and the end does not call the hook again"
	)
	warnings := []string{waits, notRefined, discarded, testOnly}
	for _, tc := range []struct {
		name        string
		transcriber bool // batch transcription is on
		recording   bool // the recorder saves the session's recording
		minSegments int  // a session with fewer lines is discarded
		test        bool // a test session (ArmTestSessions)
		want        string
	}{
		{name: "a refinement is owed", transcriber: true, recording: true, want: waits},
		{name: "no batch transcription", recording: true, want: notRefined},
		{name: "no recording", transcriber: true, want: notRefined},
		{name: "a short session discarded", transcriber: true, recording: true, minSegments: 2, want: discarded},
		{name: "a test session", transcriber: true, recording: true, test: true, want: testOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newStoreMock()
			logs := &recordedLog{}
			var recorder Recorder
			if tc.recording {
				recorder = &recorderMock{}
			}
			manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), tc.minSegments, slog.New(logs))
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			refining := make(chan string, 1)
			if tc.transcriber {
				manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", calledPath: refining})
			}
			hook, calls := failingSealedHook(t, 1, refining)
			manager.SetSessionSealedHook(hook)
			if tc.test {
				manager.PauseCapture()
				if err := manager.ArmTestSessions(); err != nil {
					t.Fatalf("arm test sessions: %v", err)
				}
				manager.ResumeCapture()
			}
			endedMeeting(t, manager)

			if tc.want == waits {
				select {
				case <-refining:
				case <-time.After(30 * time.Second):
					t.Fatal("control: the refinement never started once the sealed hook reported the lines sealed")
				}
				if got := calls(); got != 2 {
					t.Errorf("control: the sealed hook ran %d times; want 2, the end's own call and the wait's", got)
				}
			} else {
				// Longer than the wait's first retry (sealRetryFirst): a
				// refinement that waited would have called the hook again.
				time.Sleep(4 * sealRetryFirst)
				if got := calls(); got != 1 {
					t.Errorf("the sealed hook ran %d times; want once, by the end, with no refinement to wait for it", got)
				}
			}
			for _, warning := range warnings {
				var want []string
				if warning == tc.want {
					want = []string{"end_session"}
				}
				if got := logs.operations(warning); !slices.Equal(got, want) {
					t.Errorf("the end logged %q with the operations %q; want %q", warning, got, want)
				}
			}
		})
	}
}
