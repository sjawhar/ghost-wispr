package main

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAJoinedSpeechKeepsTheSpeechItPlayedIn fails if the speech log, fed by
// the speaker's events, does not keep for a speech of the voice that played
// inside another one (audio.JoinEvent) when that one started and ended, the
// only times the speaker gives of where the joined audio played; or reports
// it as never played.
func TestAJoinedSpeechKeepsTheSpeechItPlayedIn(t *testing.T) {
	log := &replayLog{}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return pacedSilence{rate: replaySpeakerRate}, replaySpeakerRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	t.Cleanup(watchSpeech(out, log))
	format := audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}
	pcm := func(length time.Duration) []byte {
		b := make([]byte, 2*int(length.Seconds()*24000))
		for i := 0; i < len(b); i += 2 {
			binary.LittleEndian.PutUint16(b[i:], 3000)
		}
		return b
	}
	first := out.Begin(audio.InputVoice, uint64(301))
	go func() { _ = first.WriteAll(t.Context(), pcm(time.Second), format) }()
	for s := log.snapshot().spoken; len(s) == 0 || s[0].Played.IsZero(); s = log.snapshot().spoken {
		if t.Context().Err() != nil {
			t.Fatal("the first speech never started")
		}
		out.FlushSpeech()
		time.Sleep(10 * time.Millisecond)
	}
	second := out.Begin(audio.InputVoice, uint64(302))
	if err := second.WriteAll(t.Context(), pcm(100*time.Millisecond), format); err != nil {
		t.Fatal(err)
	}
	waitEnded(t, out, log, 0)
	out.FlushSpeech()
	spoken := log.snapshot().spoken
	if len(spoken) != 2 {
		t.Fatalf("the log kept %+v; want the two speeches", spoken)
	}
	host, joined := spoken[0], spoken[1]
	switch {
	case !joined.Joined || !joined.Played.IsZero():
		t.Errorf("the second speech is %+v; want it joined to the first, with no start of its own", joined)
	case !joined.JoinedFrom.Equal(host.Played) || !joined.JoinedTo.Equal(host.EndedAt) || joined.JoinedCut:
		t.Errorf("the second speech played inside %v to %v (cut %v); want the first speech's start %v and end %v", joined.JoinedFrom, joined.JoinedTo, joined.JoinedCut, host.Played, host.EndedAt)
	case joined.state() != "played inside another speech":
		t.Errorf("the second speech's state is %q", joined.state())
	}
}

// TestAJoinedSpeechIsPlacedByTheSpeechItJoined fails if the code check
// scores a speech that played inside another one, from that one's start to
// its end, anywhere but where those times lie: in a request's span when the
// speech it joined lay wholly in it (an answer, no silence), outside it
// when wholly outside (silence, no answer), and UNKNOWN when it lay across
// the span's edge, or its times were never seen; such a request is UNKNOWN,
// misses the bars and fails the run. A held answer is placed the same way
// against its reply's arrival.
func TestAJoinedSpeechIsPlacedByTheSpeechItJoined(t *testing.T) {
	from, to := lateBase.Add(10*time.Second), lateBase.Add(70*time.Second)
	joinedAt := func(start, end time.Duration) spokenText {
		s := spokenText{At: lateBase, Recording: "S1", Speech: 99, Text: "The tap merged.", Joined: true}
		if start >= 0 {
			s.JoinedFrom, s.JoinedTo = lateBase.Add(start), lateBase.Add(end)
		}
		return s
	}
	for _, c := range []struct {
		name            string
		speech          spokenText
		silence, answer string
	}{
		{"inside the span", joinedAt(20*time.Second, 25*time.Second), resultNotUseful, resultUseful},
		{"before the span", joinedAt(time.Second, 5*time.Second), resultUseful, resultNotUseful},
		{"after the span", joinedAt(80*time.Second, 85*time.Second), resultUseful, resultNotUseful},
		{"across the span's start", joinedAt(5*time.Second, 15*time.Second), resultUnknown, resultUnknown},
		{"across the span's end", joinedAt(65*time.Second, 75*time.Second), resultUnknown, resultUnknown},
		{"its speech's times never seen", joinedAt(-1, -1), resultUnknown, resultUnknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := &requestRun{from: from, to: to, spoken: []spokenText{c.speech}}
			silence := requestResult(codeCheck(&corpusRequest{Outcomes: []corpusOutcome{{SayNothing: true}}}, run), nil)
			answer := requestResult(codeCheck(&corpusRequest{Outcomes: []corpusOutcome{{Answer: true}}}, run), nil)
			if silence != c.silence || answer != c.answer {
				t.Errorf("silence is %s and an answer %s; want %s and %s", silence, answer, c.silence, c.answer)
			}
		})
	}
	t.Run("a held answer joined across its reply's arrival", func(t *testing.T) {
		reply := replyEntry{Reply: corpusReply{Session: "S1", From: "agent-7", Text: "PR 80 merged the tap."}, At: lateBase.Add(30 * time.Second), Delivered: true, Held: true}
		held := &corpusRequest{Outcomes: []corpusOutcome{{SpeakHeld: &corpusTarget{Session: "agent-7"}}}}
		for _, c := range []struct {
			speech spokenText
			want   string
		}{
			{joinedAt(40*time.Second, 45*time.Second), resultUseful},
			{joinedAt(20*time.Second, 25*time.Second), resultNotUseful},
			{joinedAt(25*time.Second, 35*time.Second), resultUnknown},
		} {
			run := &requestRun{from: from, to: to, spoken: []spokenText{c.speech}, replies: []replyEntry{reply}}
			if got := requestResult(codeCheck(held, run), nil); got != c.want {
				t.Errorf("a held answer joined from %v to %v, its reply held from %v, is %s; want %s", c.speech.JoinedFrom.Sub(lateBase), c.speech.JoinedTo.Sub(lateBase), reply.At.Sub(lateBase), got, c.want)
			}
		}
	})
	t.Run("an UNKNOWN request fails the run", func(t *testing.T) {
		base := lateBase
		segments := []transcribe.Segment{{Text: "Wispr, say nothing.", StartTime: 1, EndTime: 2, Timestamp: base.Add(2 * time.Second)}}
		sessions := []*replaySession{{ID: "S1", Segments: segments}}
		plan := newReplayPlan(segments, clockBases(segments), clockBases(segments)[0], replayTail)
		plan.start, plan.played = base.Add(time.Hour), 1
		spanFrom := plan.saidAt(0)
		req := askOf("1", segments[0].Timestamp, segments[0].Timestamp)
		req.Outcomes = []corpusOutcome{{SayNothing: true}}
		owned, unknown, err := ownSegments([]*corpusRequest{req}, sessions)
		if err != nil || unknown != "" {
			t.Fatalf("ownership: %v, %q", err, unknown)
		}
		across := spokenText{At: spanFrom, Recording: "S1", Speech: 99, Text: "The tap merged.", Joined: true, JoinedFrom: spanFrom.Add(-time.Second), JoinedTo: spanFrom.Add(time.Second)}
		run := &replayRun{}
		run.fill(t.Context(), []*corpusRequest{req}, owned, map[string]*replayPlan{"S1": plan}, &replayLog{spoken: []spokenText{across}}, &replayRecord{}, nil)
		var text strings.Builder
		run.print(&text)
		switch got := &run.Requests[0]; {
		case got.Result != resultUnknown || run.Summary.Unknown != 1:
			t.Errorf("the request is %s (%s), the run's unknown count %d; want UNKNOWN, 1", got.Result, got.CodeCheck.Why, run.Summary.Unknown)
		case run.Bars == nil || run.Bars.Met || (&replayDocument{Runs: []*replayRun{run}}).exitCode(-1) != 1:
			t.Errorf("the bars are %+v; want them missed and the replay to exit 1", run.Bars)
		case !strings.Contains(text.String(), "code check: UNKNOWN"):
			t.Errorf("the text report does not say the code check is UNKNOWN:\n%s", text.String())
		}
	})
}
