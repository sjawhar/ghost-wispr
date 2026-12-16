package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// oddDeltaAnswers is synthAnswers with three deltas that are not 100 ms, as GPT-Live's primary
// connection sent three in session 3 of the D23c run of 2026-12-16 (of 80, 20 and 20 ms, or each
// 100 ms more): here an 80 ms one in the quiet after the second answer, a 120 ms one inside the
// fourth (between its words), and a 120 ms one in the quiet after the sixth. Every fragment after
// the first lies off the 100 ms grid.
func oddDeltaAnswers() *synthRun {
	b := newSynthRun()
	b.quiet(1000)
	for a := range 8 {
		b.question(fmt.Sprintf("q%d.wav", a+1))
		b.offset = int64(700 + 100*a)
		b.quiet(500)
		for w := range 30 {
			pause := 100
			if w == 29 {
				pause = 0
			}
			b.word(0, pause)
			if a == 3 && w == 14 {
				b.delta(2880)
			}
		}
		b.quiet(5000)
		switch a {
		case 1:
			b.delta(1920)
		case 5:
			b.delta(2880)
		}
	}
	return b
}

// TestAKeptStreamOfOddDeltasScoresAsItRan fails if -score of a kept session whose primary
// connection sent deltas that were not 100 ms gives another verdict or other windows than the
// live analysis gave on the deltas as they came, or if the report does not name those deltas. The
// D23c run of 2026-12-16 read UNKNOWN live with 0 words outside their windows, and its -score read
// "UNKNOWN: session 3: transcript.jsonl line 48 arrived at sample 1012320, inside a 100 ms delta":
// primary.pcm kept the samples but not where each delta began, and D1 closes a speech at the end
// of a delta.
func TestAKeptStreamOfOddDeltasScoresAsItRan(t *testing.T) {
	b := oddDeltaAnswers()
	var n int64
	var deltas int
	var odd []string
	for _, s := range b.steps {
		if s.trace == nil || s.trace.Audio == nil {
			continue
		}
		if samples := len(s.trace.Audio) / 2; samples != synthDelta {
			odd = append(odd, fmt.Sprintf("%d samples at %.1f s", samples, float64(s.trace.N)/timelineRate))
		}
		n, deltas = n+int64(len(s.trace.Audio)/2), deltas+1
	}
	if len(odd) != 3 {
		t.Fatalf("control: the synthetic stream holds %d deltas that are not 100 ms, want 3", len(odd))
	}
	r := recordSynth(t, b)
	deepgram := newFakeListen(t)
	live := analyseRun(t.Context(), []*timelineTrace{&r.timelineTrace}, deepgram.client(), &timelineOptions{})
	liveWindows, err := os.ReadFile(filepath.Join(r.dir, timelineWindowsFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(live.verdict, "PASS") {
		t.Fatalf("control: the live analysis of the odd deltas reads %q, want PASS\n%s", live.verdict, strings.Join(live.lines, "\n"))
	}
	var stdout, stderr strings.Builder
	scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, deepgram.client(), &stdout, &stderr)
	if last := lastLine(stdout.String()); last != live.verdict {
		t.Fatalf("-score of the kept session: %q; the live analysis: %q", last, live.verdict)
	}
	scored, err := os.ReadFile(filepath.Join(r.dir, timelineWindowsFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(scored, liveWindows) {
		t.Errorf("-score wrote other windows than the live analysis")
	}
	want := fmt.Sprintf("primary stream: %.1f s in %d deltas, 3 of them not 100 ms: %s", float64(n)/timelineRate, deltas, strings.Join(odd, ", "))
	for _, report := range []string{strings.Join(live.lines, "\n"), stdout.String()} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
}

// TestKeptDeltasMustHoldThePrimaryStream fails if -score of a kept session whose deltas.json does
// not add up to primary.pcm, or does not place a fragment's arrival on a delta's start, reads
// anything but UNKNOWN naming deltas.json; and if a kept session with no deltas.json, as every
// run kept before it, is not cut into 100 ms deltas (the control: it reads as before).
func TestKeptDeltasMustHoldThePrimaryStream(t *testing.T) {
	for _, tc := range []struct {
		name, deltas, want string
	}{
		{"short of primary.pcm", `{"runs":[[2400,10]]}`, "UNKNOWN: " + timelineDeltasFile + " holds 24000 samples, and primary.pcm "},
		{"a fragment inside a delta", "", "UNKNOWN: transcript.jsonl line 2 arrived at sample 43200, inside a delta " + timelineDeltasFile + " gives"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := recordSynth(t, synthAnswers())
			path := filepath.Join(r.dir, timelineDeltasFile)
			deltas := tc.deltas
			if deltas == "" { // one 4800-sample delta around the second fragment's arrival
				if at := r.fragments[1].N; at != 43200 {
					t.Fatalf("control: the second fragment arrived at %d, want 43200", at)
				}
				m := 43200 / 2400
				deltas = fmt.Sprintf(`{"runs":[[2400,%d],[4800,1],[2400,%d]]}`, m-1, int(r.n)/2400-m-1)
			}
			if err := os.WriteFile(path, []byte(deltas), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr strings.Builder
			if scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, newFakeListen(t).client(), &stdout, &stderr); !strings.HasPrefix(lastLine(stdout.String()), tc.want) {
				t.Fatalf("%q, want %q", lastLine(stdout.String()), tc.want)
			}
		})
	}
	r := recordSynth(t, synthAnswers())
	if err := os.Remove(filepath.Join(r.dir, timelineDeltasFile)); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	if scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, newFakeListen(t).client(), &stdout, &stderr); !strings.HasPrefix(lastLine(stdout.String()), "PASS") {
		t.Fatalf("control, no deltas.json: %q, want PASS on 100 ms deltas", lastLine(stdout.String()))
	}
}
