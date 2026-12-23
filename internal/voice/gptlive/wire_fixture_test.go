package gptlive

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// updateWire rewrites the recorded-wire fixtures from the probe's evidence.
var updateWire = flag.Bool("update", false, "rewrite testdata/wire-run1.jsonl and wire-run2.jsonl from the GPT-Live wire probe's evidence in GPTLIVE_WIRE_EVIDENCE")

// wireRuns are the two sessions of the GPT-Live wire probe (agent://GptLiveTimeline)
// the fixtures hold.
var wireRuns = []string{"run1", "run2"}

// wireEvent is one event of GPT-Live's primary connection, as it came, in a
// recorded-wire fixture (testdata/wire-run*.jsonl): an output audio delta,
// with the primary index of its first sample, its length and the peak of
// each of its 20 ms frames from its start, or an output transcript delta,
// with its text, its place on the session's timeline and its event_id. AtUS
// is when it arrived, in µs after the session's first output event. The
// fixtures keep no input transcript, input audio or audio samples: replay
// rebuilds each frame as a 440 Hz tone at its peak (replayDelta).
type wireEvent struct {
	Kind    string `json:"kind"`
	AtUS    int64  `json:"at_us"`
	Offset  *int64 `json:"offset,omitempty"`
	Samples int    `json:"samples,omitempty"`
	Peaks   []int  `json:"peaks,omitempty"`
	Text    string `json:"text,omitempty"`
	StartMS *int64 `json:"start_ms,omitempty"`
	EndMS   *int64 `json:"end_ms,omitempty"`
	EventID string `json:"event_id,omitempty"`
}

// probeEvent is the part of a line of the probe's events.jsonl the fixtures
// take.
type probeEvent struct {
	Conn   string  `json:"conn"`
	Dir    string  `json:"dir"`
	Type   string  `json:"type"`
	TMS    float64 `json:"t_ms"`
	Offset *int64  `json:"pcm_offset_samples"`
	Event  struct {
		Delta   json.RawMessage `json:"delta"`
		StartMS *int64          `json:"start_ms"`
		EndMS   *int64          `json:"end_ms"`
		EventID string          `json:"event_id"`
	} `json:"event"`
}

// TestWireFixture checks the recorded-wire fixtures: each audio delta follows
// the one before it on the primary stream, has a peak for each 20 ms frame,
// and replays to exactly those peaks; each transcript delta has its times and
// event_id; arrivals keep their order. With GPTLIVE_WIRE_EVIDENCE naming the
// probe's evidence directory (run1/ and run2/, each with events.jsonl and
// primary_out.pcm), it builds the fixtures from it, and with -update writes
// them; without -update it fails unless they match.
func TestWireFixture(t *testing.T) {
	evidence := os.Getenv("GPTLIVE_WIRE_EVIDENCE")
	if *updateWire && evidence == "" {
		t.Fatal("-update needs GPTLIVE_WIRE_EVIDENCE: the directory of the GPT-Live wire probe's run1/ and run2/")
	}
	for _, run := range wireRuns {
		path := filepath.Join("testdata", "wire-"+run+".jsonl")
		if evidence != "" {
			built := buildWireFixture(t, filepath.Join(evidence, run))
			if *updateWire {
				if err := os.WriteFile(path, built, 0o644); err != nil {
					t.Fatal(err)
				}
			} else if committed, err := os.ReadFile(path); err != nil || !bytes.Equal(committed, built) {
				t.Errorf("%s does not match the evidence in %s (%v): run with -update", path, evidence, err)
			}
		}
		events := loadWire(t, run)
		var next, at int64
		texts := 0
		for i, e := range events {
			if e.AtUS < at {
				t.Errorf("%s event %d arrived at %d µs, before the one before it (%d µs)", run, i, e.AtUS, at)
			}
			at = e.AtUS
			switch e.Kind {
			case "audio":
				if e.Offset == nil || *e.Offset != next || e.Samples <= 0 || len(e.Peaks) != (e.Samples+loudFrame-1)/loudFrame {
					t.Fatalf("%s event %d: audio %+v, want offset %d and a peak for each 20 ms frame", run, i, e, next)
				}
				pcm := replayDelta(&e)
				for f, want := range e.Peaks {
					peak := 0
					for _, v := range pcm[f*loudFrame : min((f+1)*loudFrame, len(pcm))] {
						peak = max(peak, abs(int(v)))
					}
					if peak != min(want, math.MaxInt16) {
						t.Fatalf("%s event %d frame %d replays to peak %d, want %d", run, i, f, peak, want)
					}
				}
				next += int64(e.Samples)
			case "text":
				texts++
				if e.Text == "" || e.StartMS == nil || e.EndMS == nil || e.EventID == "" {
					t.Fatalf("%s event %d: transcript %+v, want text, start_ms, end_ms and event_id", run, i, e)
				}
			default:
				t.Fatalf("%s event %d has kind %q", run, i, e.Kind)
			}
		}
		if next == 0 || texts == 0 {
			t.Fatalf("control: %s holds %d samples and %d transcript deltas", run, next, texts)
		}
	}
}

// buildWireFixture is the fixture of one run of the probe's evidence: its
// primary connection's output events in arrival order.
func buildWireFixture(t *testing.T, dir string) []byte {
	t.Helper()
	pcm, err := os.ReadFile(filepath.Join(dir, "primary_out.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	first := math.NaN()
	lines := bufio.NewScanner(f)
	lines.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for lines.Scan() {
		var p probeEvent
		if err := json.Unmarshal(lines.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		if p.Conn != "primary" || p.Dir != "recv" || p.Type != evOutputAudioDelta && p.Type != evOutputTranscriptDelta {
			continue
		}
		if math.IsNaN(first) {
			first = p.TMS
		}
		e := wireEvent{AtUS: int64(math.Round((p.TMS - first) * 1000))}
		if p.Type == evOutputAudioDelta {
			var delta struct {
				Samples int `json:"samples"`
			}
			if err := json.Unmarshal(p.Event.Delta, &delta); err != nil || p.Offset == nil {
				t.Fatalf("audio delta %s (%v)", lines.Bytes(), err)
			}
			from, to := 2*int(*p.Offset), 2*(int(*p.Offset)+delta.Samples)
			if to > len(pcm) {
				t.Fatalf("audio delta at %d past primary_out.pcm's %d samples", *p.Offset, len(pcm)/2)
			}
			e.Kind, e.Offset, e.Samples = "audio", p.Offset, delta.Samples
			for off := from; off < to; off += 2 * loudFrame {
				peak := 0
				for i := off; i < min(off+2*loudFrame, to); i += 2 {
					peak = max(peak, abs(int(int16(binary.LittleEndian.Uint16(pcm[i:])))))
				}
				e.Peaks = append(e.Peaks, peak)
			}
		} else {
			e.Kind, e.StartMS, e.EndMS, e.EventID = "text", p.Event.StartMS, p.Event.EndMS, p.Event.EventID
			if err := json.Unmarshal(p.Event.Delta, &e.Text); err != nil {
				t.Fatalf("transcript delta %s (%v)", lines.Bytes(), err)
			}
		}
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// loadWire is a run's recorded-wire fixture.
func loadWire(t *testing.T, run string) []wireEvent {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "wire-"+run+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var events []wireEvent
	dec := json.NewDecoder(bytes.NewReader(raw))
	for dec.More() {
		var e wireEvent
		if err := dec.Decode(&e); err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	return events
}

// replayDelta rebuilds an audio delta of a fixture: each 20 ms frame a 440 Hz
// tone whose first sample is its peak, so that the frame peaks exactly there,
// and a frame of peak 0 exact zeros.
func replayDelta(e *wireEvent) []int16 {
	pcm := make([]int16, e.Samples)
	for f, peak := range e.Peaks {
		peak = min(peak, math.MaxInt16)
		for j := 0; j < loudFrame && f*loudFrame+j < len(pcm); j++ {
			pcm[f*loudFrame+j] = int16(math.Round(float64(peak) * math.Cos(2*math.Pi*440*float64(j)/SampleRate)))
		}
	}
	return pcm
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func pcmBytes(samples []int16) []byte {
	out := make([]byte, 2*len(samples))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
	}
	return out
}

// TestSpeechSpansOfTheRecordedWire fails unless D1's rule, the segmenter the
// session reads the primary stream with, finds the speeches of both recorded
// sessions where they are, in primary ms at delta resolution: from the first
// sample of the delta that opens a speech to the end of the delta in which its
// 2 s with no loud frame complete. The spans were computed with D1's rule
// from the probe's events.jsonl and are pinned here, never recomputed.
func TestSpeechSpansOfTheRecordedWire(t *testing.T) {
	runParallel(t)
	want := map[string]string{
		"run1": "[[1000 3700] [5600 9700] [11800 41300] [47600 59000]]",
		"run2": "[[1100 7500] [7800 37900] [41900 47400]]",
	}
	for _, run := range wireRuns {
		var g segmenter
		var spans [][2]int64
		var from int64
		for _, e := range loadWire(t, run) {
			if e.Kind != "audio" {
				continue
			}
			_, opened, closed := g.add(pcmBytes(replayDelta(&e)))
			if opened {
				from = *e.Offset
			}
			if closed {
				spans = append(spans, [2]int64{from / 24, (*e.Offset + int64(e.Samples)) / 24})
			}
		}
		if got := fmt.Sprint(spans); got != want[run] {
			t.Errorf("%s speeches %s, want %s", run, got, want[run])
		}
	}
}
