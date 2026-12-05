package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/recording"
)

// fakeMP3Encoders puts an ffmpeg and a lame on PATH, alone, that each log
// their name to the file it returns, write "fake mp3" to their output (their
// last argument) and succeed. A recording saved through them is an MP3 by
// its name, and the log says whether an MP3 encode ran at all.
func fakeMP3Encoders(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "encoders.log")
	for _, name := range []string{"ffmpeg", "lame"} {
		script := "#!/bin/sh\nprintf '%s\\n' " + name + " >> '" + log + "'\nfor out; do :; done\nprintf 'fake mp3' > \"$out\"\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("PATH", bin)
	return log
}

// encoderRuns returns the encoders fakeMP3Encoders ran, in order.
func encoderRuns(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read the encoders' log: %v", err)
	}
	return strings.Fields(string(data))
}

// pcmRamp returns n bytes of PCM no two neighbouring samples of which are
// alike, so a WAV that drops, moves or changes a sample does not hold it.
func pcmRamp(n int) []byte {
	pcm := make([]byte, n)
	for i := range pcm {
		pcm[i] = byte(i*7 + 3)
	}
	return pcm
}

// wavFile is what a WAV file says: its format chunk and its samples.
type wavFile struct {
	format, channels, blockAlign, bits uint16
	rate, byteRate                     uint32
	data                               []byte
}

// readWAVFile reads the WAV at path, a RIFF WAVE file of a 16-byte format
// chunk then the data chunk, and fails the test on anything else.
func readWAVFile(t *testing.T, path string) wavFile {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	le := binary.LittleEndian
	if len(raw) < 44 || string(raw[:4]) != "RIFF" || string(raw[8:16]) != "WAVEfmt " || le.Uint32(raw[16:]) != 16 || string(raw[36:40]) != "data" {
		t.Fatalf("%s is not a RIFF WAVE file of a 16-byte format chunk and a data chunk: % x", path, raw[:min(len(raw), 44)])
	}
	if got, want := le.Uint32(raw[4:]), uint32(len(raw)-8); got != want {
		t.Errorf("%s: RIFF size %d, want %d", path, got, want)
	}
	if size := le.Uint32(raw[40:]); int(size) != len(raw)-44 {
		t.Fatalf("%s: a data chunk of %d bytes, and %d bytes after the header", path, size, len(raw)-44)
	}
	return wavFile{
		format: le.Uint16(raw[20:]), channels: le.Uint16(raw[22:]), rate: le.Uint32(raw[24:]),
		byteRate: le.Uint32(raw[28:]), blockAlign: le.Uint16(raw[32:]), bits: le.Uint16(raw[34:]),
		data: raw[44:],
	}
}

// expectCapturedWAV fails the test unless the file at path is a WAV of
// 16-bit mono PCM at rate whose samples are captured, byte for byte.
func expectCapturedWAV(t *testing.T, path string, rate int, captured []byte) {
	t.Helper()
	w := readWAVFile(t, path)
	if w.format != 1 || w.channels != 1 || w.bits != 16 || w.rate != uint32(rate) || w.byteRate != uint32(2*rate) || w.blockAlign != 2 {
		t.Errorf("%s holds format %d, %d channels, %d bits at %d Hz (%d bytes/s, %d-byte blocks); want PCM (1), 1 channel, 16 bits at %d Hz",
			path, w.format, w.channels, w.bits, w.rate, w.byteRate, w.blockAlign, rate)
	}
	if !bytes.Equal(w.data, captured) {
		t.Errorf("%s holds %d bytes of samples that are not the %d bytes the recorder captured", path, len(w.data), len(captured))
	}
}

// expectGone fails the test unless dir holds none of names.
func expectGone(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is in the audio directory (%v)", name, err)
		}
	}
}

// TestATestSessionIsSavedAsTheWAVItCaptured fails if a test session's
// recording (StartTestSession) is encoded to MP3, if ffmpeg or lame runs for
// it, or if the WAV it is saved as is not 16-bit mono PCM at the rate the
// microphone captured it at, holding exactly the bytes the recorder took:
// the preroll that leads it and the audio taken while it was open. It
// breaks if StartTestSession starts an ordinary recording, if EndSession or
// save drop the session's test flag, or if the WAV writer (WriteWAV) changes
// a sample or writes another rate.
func TestATestSessionIsSavedAsTheWAVItCaptured(t *testing.T) {
	for _, rate := range []int{16000, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			log := fakeMP3Encoders(t)
			dir := t.TempDir()
			recorder := NewRecorder(dir)
			if err := recorder.SetSampleRate(rate); err != nil {
				t.Fatal(err)
			}
			// A second of audio at rate: its first half before the session,
			// the preroll that leads the recording, and its second half in it.
			captured := pcmRamp(2 * rate)
			mic := recorder.Writer(io.Discard)
			if _, err := mic.Write(captured[:rate]); err != nil {
				t.Fatal(err)
			}
			const id = "20261204100000"
			if err := recorder.StartTestSession(id); err != nil {
				t.Fatalf("StartTestSession: %v", err)
			}
			if _, err := mic.Write(captured[rate:]); err != nil {
				t.Fatal(err)
			}

			path, err := recorder.EndSession(id)
			if err != nil {
				t.Fatalf("EndSession: %v", err)
			}
			if want := filepath.Join(dir, id+".wav"); path != want {
				t.Fatalf("the test session's recording was saved as %s, want %s", path, want)
			}
			expectCapturedWAV(t, path, rate, captured)
			if runs := encoderRuns(t, log); len(runs) > 0 {
				t.Errorf("an MP3 encoder ran for the test session: %v", runs)
			}
			expectGone(t, dir, id+".mp3", id+".pcm")
		})
	}
}

// TestAnOrdinarySessionIsStillSavedAsMP3 is the control of
// TestATestSessionIsSavedAsTheWAVItCaptured, with the same encoders: a
// session StartSession started is encoded to MP3 by ffmpeg, as before. It
// fails if every session is saved as WAV, or if StartSession starts a test
// recording.
func TestAnOrdinarySessionIsStillSavedAsMP3(t *testing.T) {
	log := fakeMP3Encoders(t)
	dir := t.TempDir()
	recorder := NewRecorder(dir)
	const id = "20261204100000"
	if err := recorder.StartSession(id); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if _, err := recorder.Writer(io.Discard).Write(pcmRamp(3200)); err != nil {
		t.Fatal(err)
	}
	path, err := recorder.EndSession(id)
	if err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	if want := filepath.Join(dir, id+".mp3"); path != want {
		t.Fatalf("the ordinary session's recording was saved as %s, want %s", path, want)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "fake mp3" {
		t.Errorf("%s holds %q (%v), want what the MP3 encoder wrote", path, got, err)
	}
	if runs := encoderRuns(t, log); !slices.Equal(runs, []string{"ffmpeg"}) {
		t.Errorf("the encoders that ran = %v, want ffmpeg alone", runs)
	}
	expectGone(t, dir, id+".wav", id+".pcm")
}

// TestATestSessionsRetriedSaveIsStillWAV fails if a test session whose save
// failed (a full card) is saved as MP3 when its end is retried: EndSession
// must keep the session's test flag with the recording it could not save,
// as it keeps its rate.
func TestATestSessionsRetriedSaveIsStillWAV(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("needs /dev/full to make the WAV write fail")
	}
	log := fakeMP3Encoders(t)
	dir := t.TempDir()
	recorder := NewRecorder(dir)
	const id = "20261204100000"
	if err := recorder.StartTestSession(id); err != nil {
		t.Fatalf("StartTestSession: %v", err)
	}
	captured := pcmRamp(3200)
	if _, err := recorder.Writer(io.Discard).Write(captured); err != nil {
		t.Fatal(err)
	}
	wav := filepath.Join(dir, id+".wav")
	if err := os.Symlink("/dev/full", wav); err != nil {
		t.Fatal(err)
	}
	if _, err := recorder.EndSession(id); err == nil {
		t.Fatal("EndSession saved a WAV it could not write")
	}
	expectGone(t, dir, id+".wav")

	path, err := recorder.EndSession(id)
	if err != nil {
		t.Fatalf("the retried EndSession: %v", err)
	}
	if path != wav {
		t.Fatalf("the retried save of the test session wrote %s, want %s", path, wav)
	}
	expectCapturedWAV(t, path, defaultSampleRate, captured)
	if runs := encoderRuns(t, log); len(runs) > 0 {
		t.Errorf("an MP3 encoder ran for the test session's retried save: %v", runs)
	}
}

// TestSaveKeptSavesATestSessionsRawAsWAV fails if SaveKept saves the raw
// recording kept for a test session (the app stopped inside it) as MP3,
// runs an MP3 encoder for it, or writes it at another rate than the one its
// session recorded (UseSessionRates); if it saves after its context is
// cancelled; or, its control, if it saves an ordinary session's kept raw
// recording as anything but MP3. It breaks if SaveKept drops its test
// argument, or if a test session's save skips the context check.
func TestSaveKeptSavesATestSessionsRawAsWAV(t *testing.T) {
	log := fakeMP3Encoders(t)
	dir := t.TempDir()
	recorder := NewRecorder(dir)
	const test, ordinary, cut = "20261204100000", "20261204110000", "20261204120000"
	recorder.UseSessionRates(&fakeRates{rates: map[string]int{test: 48000, ordinary: 48000, cut: 48000}})
	captured := pcmRamp(9600)
	for _, id := range []string{test, ordinary, cut} {
		if err := os.WriteFile(recording.RawPath(dir, id), captured, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	path, err := recorder.SaveKept(context.Background(), test, true)
	if err != nil {
		t.Fatalf("SaveKept of the test session: %v", err)
	}
	if want := filepath.Join(dir, recording.KeptTempName(test)+".wav"); path != want {
		t.Fatalf("the test session's kept raw recording was saved as %s, want %s", path, want)
	}
	expectCapturedWAV(t, path, 48000, captured)
	if runs := encoderRuns(t, log); len(runs) > 0 {
		t.Errorf("an MP3 encoder ran for the test session's kept raw recording: %v", runs)
	}
	if got, err := os.ReadFile(recording.RawPath(dir, test)); err != nil || !bytes.Equal(got, captured) {
		t.Errorf("SaveKept did not keep the test session's raw recording as it was (%v)", err)
	}

	path, err = recorder.SaveKept(context.Background(), ordinary, false)
	if err != nil {
		t.Fatalf("SaveKept of the ordinary session: %v", err)
	}
	if want := filepath.Join(dir, recording.KeptTempName(ordinary)+".mp3"); path != want {
		t.Errorf("the ordinary session's kept raw recording was saved as %s, want %s", path, want)
	}
	if runs := encoderRuns(t, log); !slices.Equal(runs, []string{"ffmpeg"}) {
		t.Errorf("the encoders that ran = %v, want ffmpeg alone, for the ordinary session", runs)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if path, err := recorder.SaveKept(cancelled, cut, true); err == nil {
		t.Errorf("SaveKept of a test session after its context was cancelled saved %s", path)
	}
	expectGone(t, dir, recording.KeptTempName(cut)+".wav", recording.KeptTempName(cut)+".mp3")
}
