package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/erase"
	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

const (
	// cutFrame is the stretch of audio whose energy the cutter reads at once.
	cutFrame = 20 * time.Millisecond
	// cutQuietShare and cutLoudShare pick the recording's own quiet and loud
	// levels: the levels of the frames at those shares of its frames, from
	// the quietest. A click is too short to be the loud level, and the
	// pauses between phrases set the quiet one.
	cutQuietShare = 0.10
	cutLoudShare  = 0.99
	// cutMinContrastDB is how far the loud level must stand above the quiet
	// one for the recording to hold speech at all.
	cutMinContrastDB = 10.0
	// cutSilenceDB is the level given to a frame of digital silence, whose
	// energy has no logarithm.
	cutSilenceDB = -100.0
)

// phraseRegion is a phrase the cutter found, as samples [start, end).
type phraseRegion struct{ start, end int }

// runMeasureCutPhrases cuts a recording of one person saying the start
// phrase again and again, with a pause between, into one clip a phrase, the
// cells measure wake -phrases reads:
//
//	ghost-wispr measure cut-phrases -audio FILE -out DIR -expect N [-min-gap 1s] [-margin 250ms]
//
// FILE is a 16 kHz mono 16-bit WAV, such as a test session's recording
// (GET /api/sessions/{id}/audio). A 20 ms frame is loud when its level is at
// least a third of the way, in dB, from the recording's quiet level to its
// loud level, both read from its own frames (cutQuietShare, cutLoudShare),
// so the rule follows the room and the distance. Loud frames with less than
// -min-gap of quiet between them are one phrase. It prints each phrase's
// start, end and length in seconds, then writes each, with -margin of the
// recording before and after it, as DIR/01.wav, DIR/02.wav, ... in FILE's
// format. It refuses, exits non-zero and writes nothing unless it finds
// exactly -expect phrases, and it refuses a FILE in another format, a FILE
// in which no speech stands out, and a DIR that holds anything. It reads
// FILE alone: no network, no transcript.
func runMeasureCutPhrases(args []string, stdout, stderr io.Writer) int {
	var (
		in, out        string
		expect         int
		minGap, margin time.Duration
	)
	flags := flag.NewFlagSet("measure cut-phrases", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&in, "audio", "", "16 kHz mono 16-bit WAV of one person saying the phrase again and again")
	flags.StringVar(&out, "out", "", "directory for the clips: new, or empty")
	flags.IntVar(&expect, "expect", 0, "how many phrases the recording holds")
	flags.DurationVar(&minGap, "min-gap", time.Second, "the shortest quiet that separates two phrases")
	flags.DurationVar(&margin, "margin", 250*time.Millisecond, "the recording kept before and after each phrase: less than half of -min-gap")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	switch {
	case in == "" || out == "" || expect < 1 || flags.NArg() > 0:
		_, _ = fmt.Fprintln(stderr, "measure cut-phrases: give -audio FILE -out DIR -expect N, with N at least 1")
		return 2
	case minGap < cutFrame:
		_, _ = fmt.Fprintf(stderr, "measure cut-phrases: -min-gap %s: at least %s\n", minGap, cutFrame)
		return 2
	case margin < 0 || margin >= minGap-margin: // 2*margin >= minGap, without overflowing
		_, _ = fmt.Fprintf(stderr, "measure cut-phrases: -margin %s: at least 0 and less than half of -min-gap %s, so that no clip holds its neighbour's audio\n", margin, minGap)
		return 2
	}

	refuse := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "measure cut-phrases: REFUSED, nothing written: "+format+"\n", a...)
		return 1
	}
	pcm, err := local.ReadWAV(in)
	if err != nil {
		return refuse("%v", err)
	}
	if err := emptyOrAbsent(out); err != nil {
		return refuse("-out %v", err)
	}
	regions, err := phraseRegions(pcm, minGap)
	if err != nil {
		return refuse("%s: %v", in, err)
	}
	width := max(2, len(strconv.Itoa(len(regions))))
	for i, r := range regions {
		_, _ = fmt.Fprintf(stdout, "%0*d start=%.3f end=%.3f length=%.3f\n", width, i+1,
			cutSeconds(r.start), cutSeconds(r.end), cutSeconds(r.end-r.start))
	}
	if len(regions) != expect {
		return refuse("found %d phrases in %s, want -expect %d", len(regions), in, expect)
	}
	if err := writeClips(out, pcm, regions, cutSamples(margin), width); err != nil {
		_, _ = fmt.Fprintf(stderr, "measure cut-phrases: %v; nothing is left in %s\n", err, out)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "wrote %d clips to %s\n", len(regions), out)
	return 0
}

// cutSeconds is n samples of the listener's audio in seconds.
func cutSeconds(n int) float64 {
	return float64(n) / local.SampleRate
}

// cutSamples is d in samples of the listener's audio, rounded down. It divides
// by one sample's length (62.5 µs) rather than multiplying d by the rate first,
// which overflows for a long d.
func cutSamples(d time.Duration) int {
	return int(d / (time.Second / local.SampleRate))
}

// emptyOrAbsent refuses dir unless it is not there yet or is an empty
// directory: a clip of an earlier cut left there would be measured with
// this cut's.
func emptyOrAbsent(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("%s holds %d entries; give a new or empty directory", dir, len(entries))
	}
	return nil
}

// phraseRegions finds the phrases in pcm, the listener's 16 kHz audio: runs
// of loud frames, joined across quiet shorter than minGap. A frame is loud
// at a third of the way, in dB, from the recording's quiet level to its loud
// level. It refuses a recording whose loud level stands less than
// cutMinContrastDB above its quiet one: no speech stands out of it.
func phraseRegions(pcm []int16, minGap time.Duration) ([]phraseRegion, error) {
	if len(pcm) == 0 {
		return nil, errors.New("it holds no audio")
	}
	frame := cutSamples(cutFrame)
	levels := make([]float64, 0, (len(pcm)+frame-1)/frame)
	for start := 0; start < len(pcm); start += frame {
		levels = append(levels, frameLevel(pcm[start:min(start+frame, len(pcm))]))
	}
	sorted := slices.Sorted(slices.Values(levels))
	quiet := sorted[int(cutQuietShare*float64(len(sorted)-1))]
	loud := sorted[int(cutLoudShare*float64(len(sorted)-1))]
	if loud-quiet < cutMinContrastDB {
		return nil, fmt.Errorf("no speech stands out: its loud level is %.1f dB above its quiet level, less than %.0f dB", loud-quiet, cutMinContrastDB)
	}
	threshold := quiet + (loud-quiet)/3
	gapFrames := int(minGap / cutFrame) // rounded up below; minGap+cutFrame-1 would overflow
	if minGap%cutFrame != 0 {
		gapFrames++
	}

	var regions []phraseRegion
	first, last := -1, -1 // the open phrase's first loud frame, and the frame after its last
	for i, level := range levels {
		if level < threshold {
			continue
		}
		if first >= 0 && i-last < gapFrames {
			last = i + 1
			continue
		}
		if first >= 0 {
			regions = append(regions, phraseRegion{first * frame, min(last*frame, len(pcm))})
		}
		first, last = i, i+1
	}
	if first >= 0 {
		regions = append(regions, phraseRegion{first * frame, min(last*frame, len(pcm))})
	}
	return regions, nil
}

// frameLevel is the level of samples, their mean energy in dB of full
// scale; cutSilenceDB at the least.
func frameLevel(samples []int16) float64 {
	var sum float64
	for _, s := range samples {
		v := float64(s)
		sum += v * v
	}
	meanSquare := sum / float64(len(samples)) / (32768 * 32768)
	if meanSquare == 0 {
		return cutSilenceDB
	}
	return max(10*math.Log10(meanSquare), cutSilenceDB)
}

// writeClips writes each region of pcm, with margin samples before and after
// it, as dir/NN.wav (NN the region's number, width digits) in the listener's
// format. If one cannot be written it erases the clips it wrote, and dir if
// it made it, so a failed cut leaves nothing.
func writeClips(dir string, pcm []int16, regions []phraseRegion, margin, width int) error {
	_, statErr := os.Stat(dir)
	made := errors.Is(statErr, os.ErrNotExist)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("make %s: %w", dir, err)
	}
	var written []string
	var clip []byte
	for i, r := range regions {
		start, end := max(r.start-margin, 0), min(r.end+margin, len(pcm))
		clip = slices.Grow(clip[:0], 2*(end-start))
		for _, s := range pcm[start:end] {
			clip = binary.LittleEndian.AppendUint16(clip, uint16(s))
		}
		path := filepath.Join(dir, fmt.Sprintf("%0*d.wav", width, i+1))
		written = append(written, path)
		if err := audio.WriteWAV(path, clip, local.SampleRate); err != nil {
			// A clip is a recording of a person: it is erased, not unlinked.
			for _, p := range written {
				_ = erase.Remove(p)
			}
			if made {
				_ = os.Remove(dir)
			}
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	return nil
}
