package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// meetingLabels are the hand labels of a 40 s meeting of four people that
// reconnects at 20 s. Each speaks twice before the reconnect and twice after
// it, and A's first turn is the control.
var meetingLabels = []handLabel{
	{Speaker: "A", From: 0, To: 3, Control: true},
	{Speaker: "B", From: 3, To: 6},
	{Speaker: "C", From: 6, To: 9},
	{Speaker: "D", From: 9, To: 12},
	{Speaker: "A", From: 12, To: 14},
	{Speaker: "B", From: 14, To: 16},
	{Speaker: "C", From: 16, To: 18},
	{Speaker: "D", From: 18, To: 20},
	{Speaker: "A", From: 20, To: 25},
	{Speaker: "B", From: 25, To: 30},
	{Speaker: "C", From: 30, To: 35},
	{Speaker: "D", From: 35, To: 36},
	{Speaker: "A", From: 36, To: 37},
	{Speaker: "B", From: 37, To: 38},
	{Speaker: "C", From: 38, To: 39},
	{Speaker: "D", From: 39, To: 40},
}

// stableMeetingWords label meetingLabels' meeting A 0, B 1, C 2 and D 3 on
// every turn, and give the last second of four of B's and C's turns to A's
// label: 4 s of the 40 s of speech, 10 % confusion.
var stableMeetingWords = []labelWord{
	{0, 3, 0}, {3, 5, 1}, {5, 6, 0}, {6, 8, 2}, {8, 9, 0}, {9, 12, 3},
	{12, 14, 0}, {14, 16, 1}, {16, 18, 2}, {18, 20, 3},
	{20, 25, 0}, {25, 29, 1}, {29, 30, 0}, {30, 34, 2}, {34, 35, 0}, {35, 36, 3},
	{36, 37, 0}, {37, 38, 1}, {38, 39, 2}, {39, 40, 3},
}

// meetingRun is a complete run of meetingLabels' meeting through Deepgram,
// which returned words.
func meetingRun(words []labelWord) labelsRun {
	return labelsRun{samples: 40 * local.SampleRate, cut: 20 * local.SampleRate, words: words, final: true}
}

// writeMeetingLabels writes meetingLabels to path, as a JSON array.
func writeMeetingLabels(t *testing.T, path string) {
	t.Helper()
	data, err := json.Marshal(meetingLabels)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// labelsMeasurementAudio names a meeting's audio with meetingLabels beside it
// as its default hand labels. The fake streamers never read the audio.
func labelsMeasurementAudio(t *testing.T) string {
	t.Helper()
	audio := filepath.Join(t.TempDir(), "meeting.wav")
	writeMeetingLabels(t, audio+".labels.json")
	return audio
}

func TestMeasureLabelsScoresAgainstHandLabels(t *testing.T) {
	for _, tc := range []struct {
		name    string
		words   []labelWord
		code    int
		want    []string
		verdict string
	}{
		{
			name: "confusion 20% fails",
			words: []labelWord{
				{0, 3, 0}, {3, 5, 1}, {5, 6, 0}, {6, 8, 2}, {8, 9, 0}, {9, 12, 3},
				{12, 14, 0}, {14, 16, 1}, {16, 18, 2}, {18, 20, 3},
				{20, 23, 0}, {23, 25, 3}, {25, 28, 1}, {28, 30, 0}, {30, 33, 2}, {33, 35, 0}, {35, 36, 3},
				{36, 37, 0}, {37, 38, 1}, {38, 39, 2}, {39, 40, 3},
			},
			code: 1,
			want: []string{
				"der=0.200 missed_speech=0.000 false_alarm=0.000 speaker_confusion=0.200 control=trusted",
				"speaker=A before=0,0 after=0,0 pause=kept reconnect=kept",
			},
			verdict: "FAIL",
		},
		{
			name: "confusion 10% with one speaker's label changed across the reconnect fails",
			words: []labelWord{
				{0, 3, 0}, {3, 5, 1}, {5, 6, 0}, {6, 8, 2}, {8, 9, 0}, {9, 12, 3},
				{12, 14, 0}, {14, 16, 1}, {16, 18, 2}, {18, 20, 3},
				{20, 25, 0}, {25, 30, 1}, {30, 35, 2}, {35, 36, 4},
				{36, 37, 0}, {37, 38, 1}, {38, 39, 2}, {39, 40, 4},
			},
			code: 1,
			want: []string{
				"speaker_confusion=0.100 control=trusted",
				"speaker=D before=3,3 after=4,4 pause=kept reconnect=changed",
			},
			verdict: "FAIL",
		},
		{
			name:  "confusion 10% with stable labels passes",
			words: stableMeetingWords,
			code:  0,
			want: []string{
				"vendor=deepgram audio_seconds=40.000 reconnect_at=20.000 final_words=20 speech_seconds=40.000 der=0.100 missed_speech=0.000 false_alarm=0.000 speaker_confusion=0.100 control=trusted",
				"speaker=A before=0,0 after=0,0 pause=kept reconnect=kept",
				"speaker=B before=1,1 after=1,1 pause=kept reconnect=kept",
				"speaker=C before=2,2 after=2,2 pause=kept reconnect=kept",
				"speaker=D before=3,3 after=3,3 pause=kept reconnect=kept",
			},
			verdict: "PASS",
		},
		{
			name: "a control stretch with two labels is not trusted",
			words: []labelWord{
				{0, 2.5, 0}, {2.5, 3, 1}, {3, 5, 1}, {5, 6, 0}, {6, 8, 2}, {8, 9, 0}, {9, 12, 3},
				{12, 14, 0}, {14, 16, 1}, {16, 18, 2}, {18, 20, 3},
				{20, 25, 0}, {25, 29, 1}, {29, 30, 0}, {30, 34, 2}, {34, 35, 0}, {35, 36, 3},
				{36, 37, 0}, {37, 38, 1}, {38, 39, 2}, {39, 40, 3},
			},
			code:    1,
			want:    []string{"control=untrusted"},
			verdict: "UNKNOWN: the control stretch of A at 0.000-3.000 s got labels 0,1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audio := labelsMeasurementAudio(t)

			var out bytes.Buffer
			code := runMeasureLabelsFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-vendors", "deepgram"}, &out, &out,
				labelsStreamFunc(func(_ context.Context, streamed string, _ *measurementStatus) (labelsRun, error) {
					if streamed != audio {
						t.Errorf("streamed %q, want -audio %q", streamed, audio)
					}
					return meetingRun(tc.words), nil
				}))

			if code != tc.code {
				t.Fatalf("exit = %d, want %d:\n%s", code, tc.code, out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("output lacks %q:\n%s", want, out.String())
				}
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if last := lines[len(lines)-1]; !strings.HasPrefix(last, tc.verdict) {
				t.Fatalf("verdict = %q, want %q:\n%s", last, tc.verdict, out.String())
			}
		})
	}
}

func TestMeasureLabelsChecksStatusBeforeLabelAndAudioIO(t *testing.T) {
	requests := 0
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"paused":false,"capturing":true,"active_session_id":"meeting-1"}`))
	}))
	t.Cleanup(status.Close)
	streamed := false

	var out bytes.Buffer
	code := runMeasureLabelsFor([]string{"-status-url", status.URL, "-audio", filepath.Join(t.TempDir(), "absent.wav"), "-vendors", "deepgram"}, &out, &out,
		labelsStreamFunc(func(context.Context, string, *measurementStatus) (labelsRun, error) {
			streamed = true
			return labelsRun{}, nil
		}))

	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out.String())
	}
	if requests != 1 {
		t.Fatalf("status requests = %d, want 1 before label or audio I/O", requests)
	}
	if !strings.Contains(out.String(), "UNKNOWN: refusing to run while recording") {
		t.Fatalf("output = %q, want unsafe status", out.String())
	}
	if strings.Contains(out.String(), "absent") || streamed {
		t.Fatalf("output = %q, streamed = %t; want no label read and no stream", out.String(), streamed)
	}
}

func TestMeasureLabelsReportsCollectedCountsWhenStatusFailsDuringStream(t *testing.T) {
	labels := filepath.Join(t.TempDir(), "hand.json")
	writeMeetingLabels(t, labels)
	audio := filepath.Join(t.TempDir(), "meeting.wav")

	var out bytes.Buffer
	code := runMeasureLabelsFor([]string{"-status-url", safeStatusThen(t, 1, http.StatusServiceUnavailable), "-audio", audio, "-vendors", "deepgram", "-labels", labels}, &out, &out,
		labelsStreamFunc(func(_ context.Context, _ string, status *measurementStatus) (labelsRun, error) {
			run := labelsRun{samples: 3 * local.SampleRate, cut: 20 * local.SampleRate, words: []labelWord{{0, 1, 0}, {1, 2, 0}}}
			return run, status.Check(true)
		}))

	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out.String())
	}
	for _, want := range []string{
		"vendor=deepgram audio_samples=48000 audio_seconds=3.000 reconnect_at=20.000 final_words=2 completed=false interrupted=true",
		"UNKNOWN: status: HTTP 503",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestMeasureLabelsReportsCountsWhenStatusPollFailsWhileStreamBlocks(t *testing.T) {
	shortMeasurementStatusBackgroundPoll(t)
	audio := labelsMeasurementAudio(t)

	var out bytes.Buffer
	code := runMeasureLabelsFor([]string{"-status-url", safeStatusThen(t, 1, http.StatusServiceUnavailable), "-audio", audio, "-vendors", "deepgram"}, &out, &out,
		labelsStreamFunc(func(_ context.Context, _ string, status *measurementStatus) (labelsRun, error) {
			// Blocked, as in a graceful close, the stream reads no status
			// itself: only the command's own poll can see recording start.
			for deadline := time.Now().Add(5 * time.Second); status.Err() == nil && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			return meetingRun(stableMeetingWords), nil
		}))

	if code != 1 {
		t.Fatalf("exit = %d, want 1:\n%s", code, out.String())
	}
	for _, want := range []string{
		"final_words=20 completed=true interrupted=true",
		"UNKNOWN: status: HTTP 503",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestLabelsResultsScoreOnlyFinalSpeakers(t *testing.T) {
	interim, final := 9, 0
	results := &labelsResults{}
	for _, message := range []*api.MessageResponse{
		{Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "hello", Words: []api.Word{{Word: "hello", Start: 0, End: 1, Speaker: &interim}}}}}},
		{IsFinal: true, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "hello", Words: []api.Word{{Word: "hello", Start: 0, End: 1, Speaker: &final}}}}}},
	} {
		if err := results.Message(message); err != nil {
			t.Fatal(err)
		}
	}

	words := results.appendWords(nil)
	if want := []labelWord{{0, 1, 0}}; !slices.Equal(words, want) {
		t.Fatalf("words = %v, want only the final speaker 0: %v", words, want)
	}
	score := scoreLabels([]handLabel{{Speaker: "A", From: 0, To: 1, Control: true}}, words, 0)
	if score.missed != 0 || score.falseAlarm != 0 || score.confusion != 0 {
		t.Fatalf("missed %.3f, false alarm %.3f, confusion %.3f; want 0 each, with the interim speaker 9 left out", score.missed, score.falseAlarm, score.confusion)
	}
}

func TestScoreLabelsMissingSpeakerIDsFailControlAndStability(t *testing.T) {
	var words []api.Word
	for _, span := range [][2]float64{{0, 2}, {2, 4}, {4, 6}, {6, 8}, {12, 14}, {14, 16}} {
		words = append(words, api.Word{Word: "word", Start: span[0], End: span[1]})
	}
	results := &labelsResults{}
	if err := results.Message(&api.MessageResponse{IsFinal: true, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "words", Words: words}}}}); err != nil {
		t.Fatal(err)
	}
	reference := []handLabel{
		{Speaker: "A", From: 0, To: 2, Control: true},
		{Speaker: "B", From: 2, To: 4},
		{Speaker: "A", From: 4, To: 6},
		{Speaker: "B", From: 6, To: 8},
		{Speaker: "A", From: 12, To: 14},
		{Speaker: "B", From: 14, To: 16},
	}

	score := scoreLabels(reference, results.appendWords(nil), 10)

	if score.trusted() {
		t.Fatal("the control passed on final words with no speaker")
	}
	if len(score.speakers) != 2 {
		t.Fatalf("scored %d speakers, want A and B", len(score.speakers))
	}
	for _, speaker := range score.speakers {
		if pause, reconnect := speaker.pause(), speaker.reconnect(); pause != labelsUnlabelled || reconnect != labelsUnlabelled {
			t.Fatalf("%s: pause %s, reconnect %s; want both unlabelled, a failure", speaker.speaker, pause, reconnect)
		}
	}
	if verdict := labelsVerdict(&score); !strings.HasPrefix(verdict, "UNKNOWN: the control stretch of A") {
		t.Fatalf("verdict = %q, want an untrusted control", verdict)
	}
}

// TestMeasureLabelsAMissingSpeakerInsideAKnownTurnFailsStability fails if a
// turn's label is only its majority label: here a quarter second with no
// speaker opens A's first turn after the reconnect, under A's label for the
// rest of the turn, with the control trusted and confusion at 10.6 %. A turn
// side that holds a word with no speaker has no label, so A's labels cannot
// be shown kept across the reconnect, and the run does not pass.
func TestMeasureLabelsAMissingSpeakerInsideAKnownTurnFailsStability(t *testing.T) {
	var words []api.Word
	for _, word := range stableMeetingWords {
		speaker := word.Speaker
		if word.From == 20 && word.To == 25 {
			words = append(words,
				api.Word{Word: "word", Start: 20, End: 20.25},
				api.Word{Word: "word", Start: 20.25, End: 25, Speaker: &speaker})
			continue
		}
		words = append(words, api.Word{Word: "word", Start: word.From, End: word.To, Speaker: &speaker})
	}
	results := &labelsResults{}
	if err := results.Message(&api.MessageResponse{IsFinal: true, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "words", Words: words}}}}); err != nil {
		t.Fatal(err)
	}
	audio := labelsMeasurementAudio(t)

	var out bytes.Buffer
	code := runMeasureLabelsFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-vendors", "deepgram"}, &out, &out,
		labelsStreamFunc(func(context.Context, string, *measurementStatus) (labelsRun, error) {
			return meetingRun(results.appendWords(nil)), nil
		}))

	if code == 0 || strings.Contains(out.String(), "\nPASS\n") {
		t.Fatalf("a missing speaker inside A's turn after the reconnect passed:\n%s", out.String())
	}
	for _, want := range []string{"speaker_confusion=0.106 control=trusted", "reconnect=unlabelled"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// TestMeasureLabelsAMissingSpeakerInOverlappingSpeechFailsStability fails if
// a word with no speaker counts only where one person speaks alone: here B
// speaks over the first quarter second of A's first turn after the
// reconnect, and the word Deepgram gave that quarter second has no speaker.
// A's turn and B's turn after the reconnect then have no label, and the run
// does not pass. Its control is the same overlap with Deepgram's speaker 0
// on that word, which passes: overlapping speech alone breaks nothing.
func TestMeasureLabelsAMissingSpeakerInOverlappingSpeechFailsStability(t *testing.T) {
	known := 0
	for _, tc := range []struct {
		name    string
		speaker *int
		pass    bool
	}{
		{name: "no speaker on the overlap", speaker: nil, pass: false},
		{name: "speaker 0 on the overlap", speaker: &known, pass: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var words []api.Word
			for _, word := range stableMeetingWords {
				speaker := word.Speaker
				if word.From == 20 && word.To == 25 {
					words = append(words,
						api.Word{Word: "word", Start: 20, End: 20.25, Speaker: tc.speaker},
						api.Word{Word: "word", Start: 20.25, End: 25, Speaker: &speaker})
					continue
				}
				words = append(words, api.Word{Word: "word", Start: word.From, End: word.To, Speaker: &speaker})
			}
			results := &labelsResults{}
			if err := results.Message(&api.MessageResponse{IsFinal: true, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "words", Words: words}}}}); err != nil {
				t.Fatal(err)
			}
			labels := append(slices.Clone(meetingLabels), handLabel{Speaker: "B", From: 20, To: 20.25})
			data, err := json.Marshal(labels)
			if err != nil {
				t.Fatal(err)
			}
			audio := filepath.Join(t.TempDir(), "meeting.wav")
			if err := os.WriteFile(audio+".labels.json", data, 0o600); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			code := runMeasureLabelsFor([]string{"-status-url", safeMeasureStatus(t), "-audio", audio, "-vendors", "deepgram"}, &out, &out,
				labelsStreamFunc(func(context.Context, string, *measurementStatus) (labelsRun, error) {
					return meetingRun(results.appendWords(nil)), nil
				}))

			passed := code == 0 && strings.Contains(out.String(), "\nPASS\n")
			if passed != tc.pass {
				t.Fatalf("passed = %t, want %t (exit %d):\n%s", passed, tc.pass, code, out.String())
			}
			if !tc.pass && !strings.Contains(out.String(), "speaker=A before=0,0 after=none,0 pause=unlabelled reconnect=unlabelled") {
				t.Fatalf("A's turn under the overlap is not unlabelled:\n%s", out.String())
			}
		})
	}
}

// fakeLabelsSocket is a Deepgram socket that counts the samples it takes. On
// Finalize it returns its words as Deepgram's final reply to it; a graceful
// close then closes the stream, or returns closeErr.
type fakeLabelsSocket struct {
	callback api.LiveMessageCallback
	words    []api.Word
	closeErr error
	samples  int
}

func (s *fakeLabelsSocket) Write(p []byte) (int, error) {
	s.samples += len(p) / 2
	return len(p), nil
}

func (s *fakeLabelsSocket) Finalize() error {
	return s.callback.Message(&api.MessageResponse{
		IsFinal:      true,
		FromFinalize: true,
		Channel:      api.Channel{Alternatives: []api.Alternative{{Transcript: "words", Words: s.words}}},
	})
}

func (s *fakeLabelsSocket) CloseGracefully(time.Duration) error {
	if s.closeErr != nil {
		return s.closeErr
	}
	return s.callback.Close(&api.CloseResponse{})
}

func (*fakeLabelsSocket) Close() error { return nil }

// ClosedNormally is false: the labels measurement does not ask.
func (*fakeLabelsSocket) ClosedNormally() bool { return false }

// openFakeSockets opens sockets in turn, each with the callback the stream
// gives it.
func openFakeSockets(sockets ...*fakeLabelsSocket) measurementSocketOpener {
	opened := 0
	return func(_ context.Context, callback api.LiveMessageCallback) (measurementSocket, error) {
		if opened == len(sockets) {
			return nil, errors.New("no socket left to open")
		}
		socket := sockets[opened]
		opened++
		socket.callback = callback
		return socket, nil
	}
}

func TestStreamLabelsReconnectsAtTheFrameRoundedCut(t *testing.T) {
	speaker0, speaker1 := 0, 1
	first := &fakeLabelsSocket{words: []api.Word{{Word: "before", Start: 4, End: 5, Speaker: &speaker0}}}
	second := &fakeLabelsSocket{words: []api.Word{{Word: "after", Start: 0, End: 1, Speaker: &speaker1}}}
	// 10.1 s: its middle, 5.05 s, lies inside the 100 ms frame that starts at
	// 5.0 s, so the second socket takes the audio from 5.0 s.
	pcm := make([]int16, 161600)

	// A pace that started long ago sends every frame at once.
	run, err := streamLabels(context.Background(), pcm, openFakeSockets(first, second), newMeasurementSender(time.Time{}), nil)

	if err != nil {
		t.Fatal(err)
	}
	if first.samples != 80000 || second.samples != 81600 {
		t.Fatalf("the sockets took %d and %d samples, want 80000 (5.0 s) and 81600", first.samples, second.samples)
	}
	if run.cut != 80000 || run.samples != 161600 || !run.final {
		t.Fatalf("run = cut %d, samples %d, final %t; want cut 80000 of 161600 samples, final", run.cut, run.samples, run.final)
	}
	if want := []labelWord{{4, 5, 0}, {5, 6, 1}}; !slices.Equal(run.words, want) {
		t.Fatalf("words = %v, want %v: the second socket's words timed from the 5.0 s cut", run.words, want)
	}
	score := scoreLabels([]handLabel{{Speaker: "A", From: 4, To: 6}}, run.words, float64(run.cut)/local.SampleRate)
	if got := score.speakers[0].reconnect(); got != labelsChanged {
		t.Fatalf("A's reconnect = %s, want changed: its label changes at the 5.0 s cut", got)
	}
}

func TestStreamLabelsCountsAForcedCloseAsIncomplete(t *testing.T) {
	speaker0 := 0
	first := &fakeLabelsSocket{words: []api.Word{{Word: "before", Start: 0, End: .5, Speaker: &speaker0}}}
	second := &fakeLabelsSocket{closeErr: errDeepgramCloseDeadline}

	run, err := streamLabels(context.Background(), make([]int16, 2*local.SampleRate), openFakeSockets(first, second), newMeasurementSender(time.Time{}), nil)

	if !errors.Is(err, errDeepgramCloseDeadline) {
		t.Fatalf("err = %v, want the forced close", err)
	}
	if run.final || run.samples != 2*local.SampleRate || len(run.words) != 1 {
		t.Fatalf("run = final %t, samples %d, %d words; want incomplete, with all 32000 samples and the first socket's word", run.final, run.samples, len(run.words))
	}
}

// TestStreamLabelsCountsAnIncompleteStreamOnEitherSocket fails if a socket
// whose graceful close reports that Deepgram did not complete the stream (a
// local write failure aborted it first) is taken as complete, on the first
// socket or the second. Its control is the same run with both sockets
// completed, which is final.
func TestStreamLabelsCountsAnIncompleteStreamOnEitherSocket(t *testing.T) {
	speaker0 := 0
	for _, tc := range []struct {
		name                string
		firstErr, secondErr error
		wantFinal           bool
		wantSamples         int
	}{
		{name: "first socket incomplete", firstErr: errDeepgramStreamIncomplete, wantSamples: local.SampleRate},
		{name: "second socket incomplete", secondErr: errDeepgramStreamIncomplete, wantSamples: 2 * local.SampleRate},
		{name: "both complete", wantFinal: true, wantSamples: 2 * local.SampleRate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := &fakeLabelsSocket{words: []api.Word{{Word: "before", Start: 0, End: .5, Speaker: &speaker0}}, closeErr: tc.firstErr}
			second := &fakeLabelsSocket{words: []api.Word{{Word: "after", Start: 0, End: .5, Speaker: &speaker0}}, closeErr: tc.secondErr}

			run, err := streamLabels(context.Background(), make([]int16, 2*local.SampleRate), openFakeSockets(first, second), newMeasurementSender(time.Time{}), nil)

			if tc.wantFinal {
				if err != nil || !run.final {
					t.Fatalf("a run both sockets completed: err %v, final %t; want nil and final", err, run.final)
				}
			} else if !errors.Is(err, errDeepgramStreamIncomplete) || run.final {
				t.Fatalf("err = %v, final %t; want errDeepgramStreamIncomplete and not final", err, run.final)
			}
			if run.samples != tc.wantSamples {
				t.Fatalf("samples = %d, want %d", run.samples, tc.wantSamples)
			}
		})
	}
}

func TestScoreLabelsComparesEverySpeakerAcrossReconnectAndPauses(t *testing.T) {
	// A meeting that reconnects at 10 s. D's second turn, 8 to 12 s, crosses
	// the reconnect.
	reference := []handLabel{
		{Speaker: "A", From: 0, To: 1, Control: true},
		{Speaker: "B", From: 1, To: 2},
		{Speaker: "C", From: 2, To: 3},
		{Speaker: "D", From: 3, To: 4},
		{Speaker: "A", From: 4, To: 5},
		{Speaker: "B", From: 5, To: 6},
		{Speaker: "C", From: 6, To: 7},
		{Speaker: "D", From: 8, To: 12},
		{Speaker: "A", From: 12, To: 13},
		{Speaker: "B", From: 13, To: 14},
		{Speaker: "C", From: 14, To: 15},
	}
	for _, tc := range []struct {
		name             string
		words            []labelWord
		changed          string
		pause, reconnect labelComparison
	}{
		{
			name: "a label change inside a span crossing the reconnect",
			words: []labelWord{
				{0, 1, 0}, {1, 2, 1}, {2, 3, 2}, {3, 4, 3}, {4, 5, 0}, {5, 6, 1}, {6, 7, 2},
				{8, 10, 3}, {10, 12, 5}, {12, 13, 0}, {13, 14, 1}, {14, 15, 2},
			},
			changed:   "D",
			pause:     labelsKept,
			reconnect: labelsChanged,
		},
		{
			name: "a label change between two separated turns",
			words: []labelWord{
				{0, 1, 0}, {1, 2, 1}, {2, 3, 2}, {3, 4, 3}, {4, 5, 0}, {5, 6, 4}, {6, 7, 2},
				{8, 12, 3}, {12, 13, 0}, {13, 14, 4}, {14, 15, 2},
			},
			changed:   "B",
			pause:     labelsChanged,
			reconnect: labelsKept,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			score := scoreLabels(reference, tc.words, 10)

			if len(score.speakers) != 4 {
				t.Fatalf("scored %d speakers, want 4", len(score.speakers))
			}
			for _, speaker := range score.speakers {
				pause, reconnect := labelsKept, labelsKept
				if speaker.speaker == tc.changed {
					pause, reconnect = tc.pause, tc.reconnect
				}
				if got := speaker.pause(); got != pause {
					t.Errorf("%s: pause = %s, want %s (before %v, after %v)", speaker.speaker, got, pause, speaker.before, speaker.after)
				}
				if got := speaker.reconnect(); got != reconnect {
					t.Errorf("%s: reconnect = %s, want %s (before %v, after %v)", speaker.speaker, got, reconnect, speaker.before, speaker.after)
				}
			}
			if verdict := labelsVerdict(&score); verdict != "FAIL" {
				t.Fatalf("verdict = %q, want FAIL", verdict)
			}
		})
	}
}

func TestScoreLabelsDERUsesSpeakerTimeAndSimultaneousSpeakers(t *testing.T) {
	both := []handLabel{{Speaker: "A", From: 0, To: 1}, {Speaker: "B", From: 0, To: 1}}
	for _, tc := range []struct {
		name                          string
		reference                     []handLabel
		words                         []labelWord
		missed, falseAlarm, confusion float64
	}{
		{
			name:      "two reference speakers and one correct prediction",
			reference: both,
			words:     []labelWord{{0, 1, 0}},
			missed:    .5,
		},
		{
			name:       "and one extra prediction in silence",
			reference:  both,
			words:      []labelWord{{0, 1, 0}, {1, 1.5, 1}},
			missed:     .5,
			falseAlarm: .25,
		},
		{
			name:       "one extra prediction while one speaker talks",
			reference:  []handLabel{{Speaker: "A", From: 0, To: 1}, {Speaker: "B", From: 1, To: 2}},
			words:      []labelWord{{0, 1, 0}, {0, 1, 1}, {1, 2, 1}},
			falseAlarm: .5,
		},
		{
			name:      "a simultaneous wrong speaker",
			reference: []handLabel{{Speaker: "A", From: 0, To: 2}, {Speaker: "B", From: 0, To: 1}, {Speaker: "C", From: 2, To: 4}},
			words:     []labelWord{{0, 2, 0}, {0, 1, 1}, {2, 4, 1}},
			confusion: .2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			score := scoreLabels(tc.reference, tc.words, 0)

			if score.missed != tc.missed || score.falseAlarm != tc.falseAlarm || score.confusion != tc.confusion {
				t.Fatalf("missed %v, false alarm %v, confusion %v; want %v, %v, %v",
					score.missed, score.falseAlarm, score.confusion, tc.missed, tc.falseAlarm, tc.confusion)
			}
		})
	}
}

func TestReadHandLabelsValidatesTheFormat(t *testing.T) {
	const four = `{"speaker":"A","from":0,"to":3,"control":true},{"speaker":"B","from":3,"to":6},{"speaker":"C","from":6,"to":9},{"speaker":"D","from":9,"to":12}`
	nine := make([]string, 9)
	for i := range nine {
		nine[i] = fmt.Sprintf(`{"speaker":"S%d","from":%d,"to":%d,"control":%t}`, i, i, i+1, i == 0)
	}
	for _, tc := range []struct {
		name, data, err string
	}{
		{name: "array", data: "[" + four + "]"},
		{name: "segments object", data: `{"segments":[` + four + `]}`},
		{
			name: "three speakers",
			data: `[{"speaker":"A","from":0,"to":3,"control":true},{"speaker":"B","from":3,"to":6},{"speaker":"C","from":6,"to":9}]`,
			err:  "3 speakers, not 4 to 8",
		},
		{name: "nine speakers", data: "[" + strings.Join(nine, ",") + "]", err: "9 speakers, not 4 to 8"},
		{
			name: "no control",
			data: `[{"speaker":"A","from":0,"to":3},{"speaker":"B","from":3,"to":6},{"speaker":"C","from":6,"to":9},{"speaker":"D","from":9,"to":12}]`,
			err:  "no control stretch",
		},
		{
			name: "control overlaps another speaker",
			data: "[" + four + `,{"speaker":"B","from":2.5,"to":3.5}]`,
			err:  "control stretch of A at 0.000-3.000 s overlaps B",
		},
		{name: "empty stretch", data: "[" + four + `,{"speaker":"A","from":5,"to":5}]`, err: `invalid stretch "A" 5.000-5.000 s`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "labels.json")
			if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}

			labels, err := readHandLabels(path)

			if tc.err == "" {
				if err != nil || len(labels) != 4 {
					t.Fatalf("labels = %v, err = %v; want four stretches", labels, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err = %v, want %q", err, tc.err)
			}
		})
	}
}

func TestMeasureLabelsRefusesUsageErrorsBeforeStatus(t *testing.T) {
	requests := 0
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"paused":true,"capturing":false,"active_session_id":""}`))
	}))
	t.Cleanup(status.Close)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "no audio", args: []string{"-vendors", "deepgram"}, want: "measure labels: give -audio FILE -vendors deepgram"},
		{name: "no vendors", args: []string{"-audio", "meeting.wav"}, want: "measure labels: give -audio FILE -vendors deepgram"},
		{name: "another vendor", args: []string{"-audio", "meeting.wav", "-vendors", "deepgram,openai"}, want: `measure labels: -vendors "deepgram,openai": only deepgram is measured`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := runMeasureLabelsFor(append(tc.args, "-status-url", status.URL), io.Discard, &stderr,
				labelsStreamFunc(func(context.Context, string, *measurementStatus) (labelsRun, error) {
					t.Fatal("a usage error streamed the meeting")
					return labelsRun{}, nil
				}))

			if code != 2 || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("exit = %d, stderr = %q; want 2 and %q", code, stderr.String(), tc.want)
			}
		})
	}
	if requests != 0 {
		t.Fatalf("status requests = %d, want none for a usage error", requests)
	}
}

func TestMeasureCommandRoutesLabels(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runMeasureCommand([]string{"measure", "labels", "-vendors", "deepgram"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "measure labels: give -audio FILE -vendors deepgram") {
		t.Fatalf("stderr = %q, want the labels measurement's own usage error", stderr.String())
	}

	stderr.Reset()
	if code := runMeasureCommand([]string{"measure", "unknown"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "ghost-wispr measure labels") {
		t.Fatalf("usage = %q, want it to name measure labels", stderr.String())
	}
}
