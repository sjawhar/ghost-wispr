package main

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// The test recording: every markerBlock of it holds one constant sample
// value, markerValue of its index, so whoever receives a stretch of it can
// tell which stretch it was. A constant survives every linear resampler on
// the way, but at a block's two edges.
const markerBlock = 100 * time.Millisecond

func markerValue(block int) int16 { return int16(1000 + 16*block) }

// markerOf is the block a sample value marks, or -1.
func markerOf(v int16) int {
	if v < 1000 || (int(v)-1000)%16 != 0 {
		return -1
	}
	return (int(v) - 1000) / 16
}

// recordSession saves pcm, captured at rate, as the unit's recorder saves
// session id's recording in audioDir, and returns the saved file: as MP3,
// when mp3 asks it and ffmpeg is installed; else as WAV, with no encoder on
// the PATH, as the recorder keeps it on the unit when encoding fails.
func recordSession(t *testing.T, audioDir, id string, pcm []byte, rate int, mp3 bool) string {
	t.Helper()
	if mp3 {
		requireMP3Encoder(t)
	} else {
		t.Setenv("PATH", t.TempDir())
	}
	rec := audio.NewRecorder(audioDir)
	if err := rec.SetSampleRate(rate); err != nil {
		t.Fatal(err)
	}
	if err := rec.StartSession(id); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Writer(io.Discard).Write(pcm); err != nil {
		t.Fatal(err)
	}
	saved, err := rec.EndSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[bool]string{true: ".mp3", false: ".wav"}[mp3]; filepath.Ext(saved) != want {
		t.Fatalf("the recorder saved %s, want a %s recording", saved, want)
	}
	return saved
}

// TestTheRecordingReadsAsTheRecorderSavedIt fails if a recording the unit's
// recorder saved, as WAV or as MP3, does not read back as mono PCM16 at its
// rate, of its length, with its audio where the recorder wrote it: a tone
// 2 s into 4 s, to the millisecond, the MP3 at 16 kHz (MPEG-2) and 48 kHz
// (MPEG-1), once the encoder's delay and padding, which its LAME tag names,
// are trimmed: trimmed, an MP3 reads as the WAV does.
func TestTheRecordingReadsAsTheRecorderSavedIt(t *testing.T) {
	for _, c := range []struct {
		name  string
		rate  int
		mp3   bool
		slack time.Duration // how far the tone and the end may move
	}{{"WAV", 16000, false, time.Millisecond}, {"MP3 at 16 kHz", 16000, true, time.Millisecond}, {"MP3 at 48 kHz", 48000, true, time.Millisecond}} {
		t.Run(c.name, func(t *testing.T) {
			pcm := make([]byte, 2*4*c.rate) // 4 s, silent but for a 1 kHz tone from 2 s to 2.5 s
			for i := 2 * c.rate; i < 2*c.rate+c.rate/2; i++ {
				binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(8000*math.Sin(2*math.Pi*1000*float64(i)/float64(c.rate)))))
			}
			saved := recordSession(t, t.TempDir(), "20261130100000", pcm, c.rate, c.mp3)
			f, err := readRecordingFile(saved, 0)
			if err != nil {
				t.Fatal(err)
			}
			got := readAllSamples(t, f)
			if f.rate != c.rate {
				t.Fatalf("read %d samples at %d Hz, want %d Hz", len(got), f.rate, c.rate)
			}
			length := samplesDuration(len(got), f.rate)
			if len(got) != f.samples || (length-4*time.Second).Abs() > c.slack {
				t.Errorf("read %v (%d samples; the file says %d), want 4 s within %v", length, len(got), f.samples, c.slack)
			}
			onset := slices.IndexFunc(got, func(v int16) bool { return v > 4000 || v < -4000 })
			at := samplesDuration(onset, f.rate)
			if onset < 0 || (at-2*time.Second).Abs() > c.slack {
				t.Errorf("the tone reads at %v, want 2 s within %v", at, c.slack)
			}
			t.Logf("%s: %v long, the tone at %v", c.name, length, at)
		})
	}
}

// readAllSamples reads every sample of f, in order.
func readAllSamples(t *testing.T, f *roomRecording) []int16 {
	t.Helper()
	s, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.close() }()
	var all []int16
	buf := make([]int16, 4096)
	for {
		n, err := s.read(buf)
		all = append(all, buf[:n]...)
		if errors.Is(err, io.EOF) {
			return all
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}
