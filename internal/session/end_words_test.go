package session

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// TestAWordFinalizedWhileAnEndWaitsForAStartIsStored fails if a word that
// Deepgram finalizes, with no utterance end, while a session end waits for
// the session's start under way is dropped: the end closes the recording,
// which holds the word's audio, and raises the floor past it, which drops
// the word from the buffer unless the end stores it first. The control
// speaks the word before the end, whose own flush stores it.
func TestAWordFinalizedWhileAnEndWaitsForAStartIsStored(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := "control: the word comes before the end"
		if during {
			name = "the word comes while the end waits for the start"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := &heldCreateStore{storeMock: newStoreMock(), entered: make(chan struct{}), release: make(chan struct{})}
					recorder := &closingRecorder{recorderMock: &recorderMock{}}
					manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					started := make(chan string, 1)
					go func() {
						id, err := manager.ManualStartSession(context.Background(), "")
						if err != nil {
							t.Error(err)
						}
						started <- id
					}()
					<-store.entered
					say := func() {
						if _, err := manager.MessageKept(timedResult(t, true, false, time.Second, "Mid")); err != nil {
							t.Fatal(err)
						}
					}
					if !during {
						say()
					}
					ended := make(chan error, 1)
					go func() { ended <- manager.ForceEndSession(context.Background()) }()
					synctest.Wait() // the end waits for the start
					if during {
						say()
					}
					close(store.release)
					id := <-started
					if err := <-ended; err != nil {
						t.Fatalf("the end = %v", err)
					}
					if text := segmentText(t, store.storeMock, id); text != "Mid" {
						t.Errorf("the ended session %s holds %q, want %q: the word was captured before its recording closed, and the end dropped it", id, text, "Mid")
					}
					store.mu.Lock()
					status, audio := store.status[id], store.audio[id]
					store.mu.Unlock()
					if status != "ended" || audio == "" {
						t.Errorf("control: the session is %q with recording %q, want ended with its recording", status, audio)
					}
					if err := manager.StopBackground(context.Background()); err != nil {
						t.Error(err)
					}
				})
			})
		})
	}
}

// TestWordsSaidWhileAStopSavesTheRecordingAreStoredThoughAPauseComes fails
// if the words said while a stop saves the session's recording, after it
// closed, are dropped when capture pauses before the save ends: their
// utterance ends leave them for the next session, which no session may be
// while paused, so the stop's end must store them in the session it ends, as
// an end stores a pause's words. The control has no pause: the words open
// the next session.
func TestWordsSaidWhileAStopSavesTheRecordingAreStoredThoughAPauseComes(t *testing.T) {
	for _, pause := range []bool{false, true} {
		name := "control: no pause; the words open the next session"
		if pause {
			name = "a pause comes before the save ends"
		}
		t.Run(name, func(t *testing.T) {
			within(t, time.Minute, func() {
				synctest.Test(t, func(t *testing.T) {
					store := newStoreMock()
					saving, saved := make(chan struct{}), make(chan struct{})
					recorder := &closingRecorder{recorderMock: &recorderMock{}}
					recorder.endHook = func() {
						close(saving)
						<-saved
					}
					manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
					defer manager.detector.OnSpeech()
					manager.SetLiveStream(tenSecondStream{})
					id, err := manager.ManualStartSession(context.Background(), "")
					if err != nil {
						t.Fatal(err)
					}
					stopped := make(chan error, 1)
					go func() { stopped <- manager.StopSession(context.Background(), id) }()
					<-saving
					// Captured after the recording closed: past the stream's 10 s.
					for i, word := range []string{"After0", "After1", "After2"} {
						if _, err := manager.MessageKept(timedResult(t, true, true, time.Duration(11+i)*time.Second, word)); err != nil {
							t.Fatal(err)
						}
						if err := manager.UtteranceEnd(nil); err != nil {
							t.Fatal(err)
						}
					}
					if pause {
						manager.PauseCapture()
					}
					close(saved)
					if err := <-stopped; err != nil {
						t.Fatalf("the stop = %v", err)
					}
					next, _ := manager.ActiveSession()
					want, where := id, "the stopped session"
					if !pause {
						want, where = next, "the next session"
					}
					if text := segmentText(t, store, want); want == "" || text != "After0 After1 After2" {
						t.Errorf("%s %q holds %q, want %q; the stopped session %s holds %q, and the open session is %q", where, want, text, "After0 After1 After2", id, segmentText(t, store, id), next)
					}
					manager.detector.OnSpeech()
					if err := manager.StopBackground(context.Background()); err != nil {
						t.Error(err)
					}
				})
			})
		})
	}
}
