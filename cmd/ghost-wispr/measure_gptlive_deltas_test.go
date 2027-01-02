package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	runParallel(t)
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
	runParallel(t)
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

// scoreKeptDir is -score's verdict on a kept session, and what it panicked with, if it did.
func scoreKeptDir(t *testing.T, dir string) (report string, panicked any) {
	t.Helper()
	var stdout, stderr strings.Builder
	func() {
		defer func() { panicked = recover() }()
		scoreTimeline(t.Context(), &timelineOptions{score: dir}, newFakeListen(t).client(), &stdout, &stderr)
	}()
	return stdout.String(), panicked
}

// keptSynth is synthAnswers recorded and kept: 2,877,600 samples in 1,199 deltas of 100 ms, and
// 240 transcript lines. Each call gets its own copy of one recording (keptSynthRecording): the
// files in a directory of its own, and the trace.
func keptSynth(t *testing.T) *timelineRecorder {
	t.Helper()
	kept, err := keptSynthRecording()
	if err != nil {
		t.Fatal(err)
	}
	if kept.trace.n != 2877600 || len(kept.trace.fragments) != 240 {
		t.Fatalf("control: the kept synthetic run holds %d samples and %d fragments, want 2877600 and 240", kept.trace.n, len(kept.trace.fragments))
	}
	r := &timelineRecorder{timelineTrace: kept.trace}
	r.dir, r.fragments = t.TempDir(), slices.Clone(kept.trace.fragments)
	for name, data := range kept.files {
		if err := os.WriteFile(filepath.Join(r.dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// keptRecording is a closed recording's trace and the files of its directory, by name.
type keptRecording struct {
	trace timelineTrace
	files map[string][]byte
}

// keptSynthRecording records synthAnswers once for every keptSynth: TestAMalformedDeltasJSONIsUnknown
// alone recorded it 25 times, one by one, in its 5.2 s under -race at main 413b78ae.
var keptSynthRecording = sync.OnceValues(func() (*keptRecording, error) {
	dir, err := os.MkdirTemp("", "kept-synth-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	r, err := newTimelineRecorder(dir)
	if err != nil {
		return nil, err
	}
	synthAnswers().feed(r)
	if err := r.close(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	kept := &keptRecording{trace: r.timelineTrace, files: map[string][]byte{}}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("the kept synthetic run holds %s, which is not a file", entry.Name())
		}
		if kept.files[entry.Name()], err = os.ReadFile(filepath.Join(dir, entry.Name())); err != nil {
			return nil, err
		}
	}
	return kept, nil
})

// TestAMalformedDeltasJSONIsUnknown fails if -score of a kept session whose deltas.json is not
// one object of runs of two whole numbers above 0 reads anything but UNKNOWN naming deltas.json
// and what is wrong in it. A reviewer's probe on PR #291, round 1: json.Unmarshal into [2]int64 drops a
// third element, so {"runs":[[2400,1199,"corrupt"]]} read PASS; an unknown field was dropped too.
// The control: the same session with its own deltas.json reads PASS.
func TestAMalformedDeltasJSONIsUnknown(t *testing.T) {
	runParallel(t)
	const bad = "UNKNOWN: " + timelineDeltasFile
	for _, tc := range []struct{ name, deltas, want string }{
		{"control: the run's own", `{"runs":[[2400,1199]]}`, "PASS"},
		{"a third element", `{"runs":[[2400,1199,"corrupt"]]}`, bad + ` run 1 is [2400,1199,"corrupt"], not [samples, count]`},
		{"one element", `{"runs":[[2400]]}`, bad + " run 1 is [2400], not [samples, count]"},
		{"an object", `{"runs":[{"samples":2400,"count":1199}]}`, bad + " run 1 is "},
		{"a fraction", `{"runs":[[2400,1199.0]]}`, bad + " run 1 is [2400,1199.0], not two whole numbers above 0"},
		{"a string", `{"runs":[["2400",1199]]}`, bad + ` run 1 is ["2400",1199], not two whole numbers above 0`},
		{"a zero count", `{"runs":[[2400,0],[2400,1199]]}`, bad + " run 1 is [2400,0], not two whole numbers above 0"},
		{"a negative length", `{"runs":[[-2400,1199]]}`, bad + " run 1 is [-2400,1199], not two whole numbers above 0"},
		{"beyond int64", `{"runs":[[2400,92233720368547758070]]}`, bad + " run 1 is [2400,92233720368547758070], not two whole numbers above 0"},
		{"no runs", `{}`, bad + " holds no runs"},
		{"null runs", `{"runs":null}`, bad + " holds no runs"},
		{"another field", `{"runs":[[2400,1199]],"extra":1}`, bad + ` holds the key "extra"; its one key is "runs"`},
		{"a second value", `{"runs":[[2400,1199]]} {}`, bad + " holds more than one JSON value"},
		// Go's versions word a decoder's errors differently (1.25.0 "unexpected EOF" where 1.27.0
		// says "unexpected end of JSON input"), so these assert the instrument's own words.
		{"empty", ``, bad + " is cut short or not valid JSON"},
		{"cut short", `{"runs":[[2400,1199]`, bad + " is cut short or not valid JSON"},
		{"the object cut short", `{"runs":[[2400,1199]]`, bad + " is cut short or not valid JSON"},
		{"a syntax error", `{"runs":[[2400,,1199]]}`, bad + " is cut short or not valid JSON"},
		{"a syntax error at the end", `{"runs":[[2400,1199]]x`, bad + " is cut short or not valid JSON"},
		{"runs not a list", `{"runs":5}`, bad + `: its "runs" is not a list`},
		{"not an object", `[[2400,1199]]`, bad + " is not a JSON object"},
		// A reviewer's probes on PR #291, round 2: encoding/json keeps the last of two keys and takes
		// any case, so each of these read PASS on 330cce2a.
		{"a malformed list then runs again", `{"runs":[[2400,1199,"corrupt"]],"runs":[[2400,1199]]}`, bad + ` holds "runs" twice`},
		{"a conflicting list then runs again", `{"runs":[[2400,17],[4800,1],[2400,1180]],"runs":[[2400,1199]]}`, bad + ` holds "runs" twice`},
		{"RUNS", `{"RUNS":[[2400,1199]]}`, bad + ` holds the key "RUNS"; its one key is "runs"`},
		{"Runs", `{"Runs":[[2400,1199]]}`, bad + ` holds the key "Runs"; its one key is "runs"`},
		{"runs then RUNS", `{"runs":[[2400,17],[4800,1],[2400,1180]],"RUNS":[[2400,1199]]}`, bad + ` holds the key "RUNS"; its one key is "runs"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := keptSynth(t)
			if err := os.WriteFile(filepath.Join(r.dir, timelineDeltasFile), []byte(tc.deltas), 0o600); err != nil {
				t.Fatal(err)
			}
			report, panicked := scoreKeptDir(t, r.dir)
			if got := lastLine(report); panicked != nil || !strings.HasPrefix(got, tc.want) {
				t.Fatalf("%s: %q (panic %v), want %q", tc.deltas, got, panicked, tc.want)
			}
		})
	}
}

// TestDeltasJSONRunsPastThePrimaryStreamAreUnknown fails if -score of a kept session whose
// deltas.json runs past primary.pcm, in a product that overflows int64 or a count no stream
// holds, panics, expands the runs first, or reads anything but UNKNOWN naming the run. A reviewer's
// probe on PR #291, round 1: [[9223372036854775807,2],[2877602,1]] summed, wrapped, to
// primary.pcm's 2,877,600 samples and then panicked growing a delta's buffer.
func TestDeltasJSONRunsPastThePrimaryStreamAreUnknown(t *testing.T) {
	runParallel(t)
	const bad = "UNKNOWN: " + timelineDeltasFile
	for _, tc := range []struct{ name, deltas, want string }{
		{"a sum that wraps to the stream", `{"runs":[[9223372036854775807,2],[2877602,1]]}`, bad + " run 1, 2 deltas of 9223372036854775807 samples, runs past primary.pcm's 2877600 samples"},
		{"a count no stream holds", `{"runs":[[2400,9223372036854775807]]}`, bad + " run 1, 9223372036854775807 deltas of 2400 samples, runs past primary.pcm's 2877600 samples"},
		{"one sample past the stream", `{"runs":[[2400,1199],[1,1]]}`, bad + " run 2, 1 deltas of 1 samples, runs past primary.pcm's 2877600 samples"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := keptSynth(t)
			if err := os.WriteFile(filepath.Join(r.dir, timelineDeltasFile), []byte(tc.deltas), 0o600); err != nil {
				t.Fatal(err)
			}
			report, panicked := scoreKeptDir(t, r.dir)
			if got := lastLine(report); panicked != nil || got != tc.want {
				t.Fatalf("%s: %q (panic %v), want %q", tc.deltas, got, panicked, tc.want)
			}
		})
	}
	r := keptSynth(t)
	pcm, err := os.OpenFile(filepath.Join(r.dir, "primary.pcm"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pcm.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := pcm.Close(); err != nil {
		t.Fatal(err)
	}
	report, panicked := scoreKeptDir(t, r.dir)
	if want := "UNKNOWN: primary.pcm holds 5755201 bytes, not whole 16-bit samples, beside " + timelineDeltasFile; panicked != nil || lastLine(report) != want {
		t.Fatalf("an odd byte beside deltas.json: %q (panic %v), want %q", lastLine(report), panicked, want)
	}
}

// TestAKeptRunWithNoDeltasJSONReadsAsOnMain fails if -score of a kept session with no deltas.json,
// as every run kept before it, does not read as main d0598b21 read it: its stream cut into 100 ms
// deltas, a fragment off that grid UNKNOWN even at the stream's end, and no delta named as not
// 100 ms. A reviewer's probe on PR #291, round 1: an 80 ms last delta and a fragment at its end read
// PASS, where main read UNKNOWN. The control: with a deltas.json naming the 80 ms delta, the
// fragment after it is where a fragment can arrive, and the session reads PASS.
func TestAKeptRunWithNoDeltasJSONReadsAsOnMain(t *testing.T) {
	runParallel(t)
	// shortEnd keeps r with 80 ms more of quiet at the stream's end, and a fragment holding no
	// word that arrived after it, line 241, when eofFragment.
	shortEnd := func(t *testing.T, eofFragment bool) *timelineRecorder {
		r := keptSynth(t)
		pcm, err := os.OpenFile(filepath.Join(r.dir, "primary.pcm"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pcm.Write(make([]byte, 2*1920)); err != nil {
			t.Fatal(err)
		}
		if err := pcm.Close(); err != nil {
			t.Fatal(err)
		}
		if eofFragment {
			f := r.fragments[len(r.fragments)-1]
			f.Text, f.EventID, f.N = ".", f.EventID+"-end", 2877600+1920
			line, err := json.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(r.dir, "transcript.jsonl")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(append(data, line...), '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return r
	}
	t.Run("a fragment at the end of a short last delta", func(t *testing.T) {
		r := shortEnd(t, true)
		if err := os.Remove(filepath.Join(r.dir, timelineDeltasFile)); err != nil {
			t.Fatal(err)
		}
		report, panicked := scoreKeptDir(t, r.dir)
		want := "UNKNOWN: transcript.jsonl line 241 arrived at sample 2879520, inside a 100 ms delta: the kept stream's deltas were not all 100 ms"
		if got := lastLine(report); panicked != nil || got != want {
			t.Fatalf("%q (panic %v), want main's %q", got, panicked, want)
		}
	})
	t.Run("a short last delta", func(t *testing.T) {
		r := shortEnd(t, false)
		if err := os.Remove(filepath.Join(r.dir, timelineDeltasFile)); err != nil {
			t.Fatal(err)
		}
		report, panicked := scoreKeptDir(t, r.dir)
		if panicked != nil || !strings.HasPrefix(lastLine(report), "PASS") || !strings.Contains(report, "\nprimary stream: 120.0 s\n") {
			t.Fatalf("panic %v, report:\n%s\nwant PASS and main's line \"primary stream: 120.0 s\", naming no delta", panicked, report)
		}
	})
	t.Run("control: deltas.json names the short delta", func(t *testing.T) {
		r := shortEnd(t, true)
		if err := os.WriteFile(filepath.Join(r.dir, timelineDeltasFile), []byte(`{"runs":[[2400,1199],[1920,1]]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		report, panicked := scoreKeptDir(t, r.dir)
		if panicked != nil || !strings.HasPrefix(lastLine(report), "PASS") || !strings.Contains(report, "1 of them not 100 ms: 1920 samples at 119.9 s") {
			t.Fatalf("panic %v, report:\n%s\nwant PASS, naming the 1920-sample delta", panicked, report)
		}
	})
}
