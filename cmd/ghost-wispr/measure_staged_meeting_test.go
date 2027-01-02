package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// stagedTestSegments is a generated meeting of 120 s: each speaker's segments, in seconds. A
// speaks alone from 1 s until B starts at 12 s, 11 s, the longest stretch of one speaker alone;
// D's second turn crosses the middle, 60 s, where the meeting reconnects. Every speaker has two
// turns on each side.
func stagedTestSegments() map[string][]stagedSpan {
	return map[string][]stagedSpan{
		"A": {{1, 14}, {20, 24}, {62, 66}, {90, 95}},
		"B": {{12, 18}, {30, 34}, {70, 75}, {100, 104}},
		"C": {{40, 44}, {46, 50}, {80, 84}, {85, 88}},
		"D": {{52, 57}, {58, 61}, {106, 110}, {112, 118}},
	}
}

// writeStagedSegments writes each speaker's segments as the AMI annotations do, in ISO-8859-1
// (a comment holds the byte 0xE9, é), under dir/segments, and returns that directory.
func writeStagedSegments(t *testing.T, dir, meeting string, segments map[string][]stagedSpan) string {
	t.Helper()
	out := filepath.Join(dir, "segments")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	for speaker, spans := range segments {
		var b bytes.Buffer
		b.WriteString(`<?xml version="1.0" encoding="ISO-8859-1" standalone="yes"?>` + "\n")
		fmt.Fprintf(&b, `<nite:root nite:id="%s.%s.segs" xmlns:nite="http://nite.sourceforge.net/">`+"\n", meeting, speaker)
		b.WriteString("   <!-- caf\xe9 -->\n")
		for i, s := range spans {
			fmt.Fprintf(&b, `   <segment nite:id="%s.sync.%d" channel="0" transcriber_start="%g" transcriber_end="%g">`+"\n", meeting, i, s.from, s.to)
			fmt.Fprintf(&b, `      <nite:child href="%s.%s.words.xml#id(%s.%s.words%d)"/>`+"\n", meeting, speaker, meeting, speaker, i)
			b.WriteString("   </segment>\n")
		}
		b.WriteString("</nite:root>\n")
		if err := os.WriteFile(filepath.Join(out, meeting+"."+speaker+".segments.xml"), b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// stagedTestAudio writes seconds of seeded noise as dir/<meeting>.Mix-Headset.wav.
func stagedTestAudio(t *testing.T, dir, meeting string, seconds int) (string, []int16) {
	t.Helper()
	pcm := alignPCM(alignNoise(21, seconds*local.SampleRate, 1000))
	path := filepath.Join(dir, meeting+".Mix-Headset.wav")
	if err := writeCorpusWAV(path, pcm); err != nil {
		t.Fatal(err)
	}
	return path, pcm
}

// stagedExpected is, from the segments alone on a 1 ms grid, the excerpt from..to's speech time
// (each speaker's milliseconds, a millisecond two speak counted twice) and the longest run of
// milliseconds in which one speaker, the same, speaks and no other.
func stagedExpected(segments map[string][]stagedSpan, from, to float64) (float64, handLabel) {
	ms := int(math.Round((to - from) * 1000))
	active := make([][]string, ms)
	speech := 0
	for speaker, spans := range segments {
		for i := range active {
			at := from + (float64(i)+0.5)/1000
			if slices.ContainsFunc(spans, func(s stagedSpan) bool { return s.from <= at && at < s.to }) {
				active[i] = append(active[i], speaker)
				speech++
			}
		}
	}
	var best handLabel
	for i := 0; i < ms; {
		if len(active[i]) != 1 {
			i++
			continue
		}
		j := i
		for j < ms && len(active[j]) == 1 && active[j][0] == active[i][0] {
			j++
		}
		if float64(j-i)/1000 > best.To-best.From {
			best = handLabel{Speaker: active[i][0], From: float64(i) / 1000, To: float64(j) / 1000, Control: true}
		}
		i = j
	}
	return float64(speech) / 1000, best
}

func runStagedMeeting(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := runMeasureCommand(append([]string{"measure", "staged-meeting"}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestStagedMeetingWritesTheMeetingItsLabelsAndManifest fails unless the builder writes the
// excerpt's audio, labels that measure labels reads whose control is the longest stretch of one
// speaker alone that the test finds in the segments itself, whose speech time, as measure labels
// counts it, is the segments' own, and a manifest that names the meeting, the Mix-Headset channel,
// the excerpt, each source's SHA-256 and the corpus's licence. The excerpt -from 0.5s -to 116s
// shifts every label by 0.5 s and clips D's last turn at 116 s.
func TestStagedMeetingWritesTheMeetingItsLabelsAndManifest(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name     string
		args     []string
		from, to float64
	}{
		{"the whole meeting", nil, 0, 120},
		{"an excerpt", []string{"-from", "500ms", "-to", "116s"}, 0.5, 116},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			segments := stagedTestSegments()
			segDir := writeStagedSegments(t, dir, "ES2099a", segments)
			audio, pcm := stagedTestAudio(t, dir, "ES2099a", 120)
			out := filepath.Join(dir, "staged")
			code, stdout, stderr := runStagedMeeting(append([]string{"-audio", audio, "-segments", segDir, "-meeting", "ES2099a", "-out", out}, tc.args...)...)
			if code != 0 {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}
			if !strings.Contains(stdout, "channel Mix-Headset") {
				t.Errorf("stdout %q does not name the channel", stdout)
			}
			got, err := local.ReadWAV(filepath.Join(out, "meeting.wav"))
			if err != nil {
				t.Fatal(err)
			}
			first, last := int(tc.from*local.SampleRate), int(tc.to*local.SampleRate)
			if !slices.Equal(got, pcm[first:last]) {
				t.Errorf("meeting.wav is not the audio's %.1f-%.1f s", tc.from, tc.to)
			}
			labels, err := readHandLabels(filepath.Join(out, "meeting.wav.labels.json"))
			if err != nil {
				t.Fatal(err)
			}
			speech, control := stagedExpected(segments, tc.from, tc.to)
			var controls []handLabel
			for _, l := range labels {
				if l.Control {
					controls = append(controls, l)
				}
			}
			if len(controls) != 1 || controls[0].Speaker != control.Speaker ||
				math.Abs(controls[0].From-control.From) > 0.001 || math.Abs(controls[0].To-control.To) > 0.001 {
				t.Errorf("controls %+v, want the one stretch %+v", controls, control)
			}
			score := scoreLabels(labels, nil, corpusSeconds(labelsReconnectCut(last-first)))
			if math.Abs(score.speech-speech) > 0.01 {
				t.Errorf("speech time %.3f s, want the segments' %.3f s", score.speech, speech)
			}
			// Each speaker's labels, joined where they touch, are the segments clipped to the
			// excerpt and shifted to it.
			speakers, turns := handTurns(labels)
			if !slices.Equal(speakers, []string{"A", "B", "C", "D"}) {
				t.Fatalf("speakers %v", speakers)
			}
			for s, speaker := range speakers {
				var want []labelsSpan
				for _, seg := range segments[speaker] {
					if a, b := max(seg.from, tc.from)-tc.from, min(seg.to, tc.to)-tc.from; b > a {
						want = append(want, labelsSpan{a, b})
					}
				}
				if !slices.EqualFunc(turns[s], want, func(a, b labelsSpan) bool {
					return math.Abs(a.from-b.from) < 1e-6 && math.Abs(a.to-b.to) < 1e-6
				}) {
					t.Errorf("%s's turns %v, want %v", speaker, turns[s], want)
				}
			}

			data, err := os.ReadFile(filepath.Join(out, "manifest.json"))
			if err != nil {
				t.Fatal(err)
			}
			var manifest stagedMeetingManifest
			if err := json.Unmarshal(data, &manifest); err != nil {
				t.Fatal(err)
			}
			audioBytes, _ := os.ReadFile(audio)
			audioSum := sha256.Sum256(audioBytes)
			switch {
			case manifest.Meeting != "ES2099a" || manifest.Channel != "Mix-Headset":
				t.Errorf("manifest meeting %q channel %q", manifest.Meeting, manifest.Channel)
			case manifest.Excerpt.From != tc.from || manifest.Excerpt.To != tc.to:
				t.Errorf("manifest excerpt %+v, want %v-%v", manifest.Excerpt, tc.from, tc.to)
			case manifest.Corpus.Licence != "CC BY 4.0" || !strings.Contains(manifest.Corpus.URL, "groups.inf.ed.ac.uk/ami"):
				t.Errorf("manifest corpus %+v", manifest.Corpus)
			case len(manifest.Sources) != 5 || manifest.Sources[0].File != "ES2099a.Mix-Headset.wav" || manifest.Sources[0].SHA256 != hex.EncodeToString(audioSum[:]):
				t.Errorf("manifest sources %+v, want the audio first with its SHA-256, then four segments files", manifest.Sources)
			}
			if strings.Contains(string(data), dir) {
				t.Errorf("the manifest names a path of the machine that built it: %s", data)
			}
		})
	}
}

// TestStagedMeetingRefuses fails unless each meeting the builder cannot stage exits 1, names the
// trouble, and leaves no -out and no partial directory.
func TestStagedMeetingRefuses(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dir string, segments map[string][]stagedSpan) (audio string, args []string)
		want  string
	}{
		{"no stretch of one speaker alone for 10 s", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			segments["A"][0] = stagedSpan{5, 14} // A alone 5-12 s: 7 s; D's 112-118 s is 6 s
			return "", nil
		}, "no stretch of at least 10 s"},
		{"three speakers", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			delete(segments, "D")
			return "", nil
		}, "3 speakers"},
		{"a speaker with no turn after the reconnect", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			segments["C"] = segments["C"][:2]
			return "", nil
		}, "C has no turn alone after the reconnect at 60.000 s"},
		{"a speaker whose only turn after the reconnect is never alone", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			segments["B"] = []stagedSpan{{12, 18}, {30, 34}, {63, 65}} // inside A's 62-66 s
			return "", nil
		}, "B has no turn alone after the reconnect"},
		{"a segment that ends before it starts", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			segments["B"][1] = stagedSpan{34, 30}
			return "", nil
		}, "ends at 30.000 s, before it starts"},
		{"another channel's file", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			path := filepath.Join(dir, "ES2099a.Headset-0.wav")
			if err := writeCorpusWAV(path, make([]int16, 120*local.SampleRate)); err != nil {
				t.Fatal(err)
			}
			return path, nil
		}, "plays the Mix-Headset channel"},
		{"audio at 44.1 kHz", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			path := filepath.Join(dir, "ES2099a.Mix-Headset.wav")
			if err := os.WriteFile(path, append(pcmWAVHeader(4, 44100), make([]byte, 8)...), 0o644); err != nil {
				t.Fatal(err)
			}
			return path, nil
		}, "ffmpeg -i"},
		{"an existing -out", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			if err := os.Mkdir(filepath.Join(dir, "staged"), 0o755); err != nil {
				t.Fatal(err)
			}
			return "", nil
		}, "exists"},
		{"-to past the audio", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			return "", []string{"-to", "121s"}
		}, "past the end"},
		{"no segments of the meeting", func(t *testing.T, dir string, segments map[string][]stagedSpan) (string, []string) {
			return "", []string{"-meeting", "ES2099b"}
		}, "holds no ES2099b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			segments := stagedTestSegments()
			audio, extra := tc.setup(t, dir, segments)
			segDir := writeStagedSegments(t, dir, "ES2099a", segments)
			if audio == "" {
				if _, err := os.Stat(filepath.Join(dir, "ES2099a.Mix-Headset.wav")); err != nil {
					audio, _ = stagedTestAudio(t, dir, "ES2099a", 120)
				} else {
					audio = filepath.Join(dir, "ES2099a.Mix-Headset.wav")
				}
			}
			out := filepath.Join(dir, "staged")
			_, existed := os.Stat(out)
			args := append([]string{"-audio", audio, "-segments", segDir, "-meeting", "ES2099a", "-out", out}, extra...)
			if slices.Contains(extra, "ES2099b") {
				renamed := filepath.Join(dir, "ES2099b.Mix-Headset.wav")
				if err := os.Rename(audio, renamed); err != nil {
					t.Fatal(err)
				}
				args = append([]string{"-audio", renamed, "-segments", segDir, "-out", out}, extra...)
			}
			code, stdout, stderr := runStagedMeeting(args...)
			if code != 1 || stdout != "" || !strings.Contains(stderr, tc.want) {
				t.Fatalf("exit %d, stdout %q, stderr %q; want 1, nothing, and %q", code, stdout, stderr, tc.want)
			}
			for _, name := range readDirNames(t, dir) {
				if strings.Contains(name, ".partial-") {
					t.Errorf("%s is left", name)
				}
			}
			if existed != nil {
				if _, err := os.Stat(out); err == nil {
					t.Errorf("-out was written")
				}
			} else if names := readDirNames(t, out); len(names) != 0 {
				t.Errorf("the existing -out was changed: %v", names)
			}
		})
	}
}

// TestStagedMeetingRefusesAWrongCommandLine fails unless a command line the builder cannot use
// exits 2 with its usage.
func TestStagedMeetingRefusesAWrongCommandLine(t *testing.T) {
	runParallel(t)
	for name, args := range map[string][]string{
		"no -out":               {"-audio", "a.wav", "-segments", "s", "-meeting", "ES2099a"},
		"a meeting with a path": {"-audio", "a.wav", "-segments", "s", "-meeting", "../x", "-out", "o"},
		"-to before -from":      {"-audio", "a.wav", "-segments", "s", "-meeting", "ES2099a", "-out", "o", "-from", "10s", "-to", "5s"},
		"no control length":     {"-audio", "a.wav", "-segments", "s", "-meeting", "ES2099a", "-out", "o", "-control-seconds", "0s"},
	} {
		code, stdout, stderr := runStagedMeeting(args...)
		if code != 2 || stdout != "" || !strings.Contains(stderr, "staged-meeting") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want 2 and the usage", name, code, stdout, stderr)
		}
	}
}
