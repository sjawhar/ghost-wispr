//go:build linux

package audio

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// rigPCMEnv names, in the test binary run again as a child of
// TestMicStreamCountsWholePeriodsThroughTheRateConverter, the rig's PCM whose
// counts the child reads and prints.
const rigPCMEnv = "GHOST_WISPR_TEST_RIG_PCM"

// TestMicStreamCountsWholePeriodsThroughTheRateConverter fails if a reader of
// the unit's microphone path sees the count rise by anything but whole
// periods: ALSA's plug layer converting a card's 32000 Hz to the 16000 Hz the
// Mic reads (the Jabra Speak2 75 captures only at 32000 Hz, docs/pi-setup.md),
// over a card whose count moves with every frame whenever ALSA asks for it,
// as a real card's moves once when a program reads the stream's status. A
// count between two periods' ends would make the Mic's least rise a part of a
// period, and its lower bounds false until the next Open (finding C of the
// wake replay's review). Both readers run: Mic.Stream through PortAudio,
// which looks with snd_pcm_avail_update, and the voice replay's ALSACapture,
// which looks with snd_pcm_avail and so asks the card at each look. The card
// is an ALSA plugin the test builds (testdata/rig_card.c). The control: the
// same card at 16000 Hz, which the plug layer passes on unconverted, must
// show each reader a rise that is not a whole period, else the check could
// not see such a count. It fails if a reader saw fewer than 8 rises. The two
// cards run at once, each in a child process of its own. On a machine with a
// sound card it skips: PortAudio's device scan opens every card's devices. A
// machine with no /proc/asound/cards (no sound driver loaded, as on a CI
// runner) has no sound card, and the test runs; CI runs it alone, verbose, so
// its log shows it passed. A reader that stalls longer than the card's
// buffer, as on a busy machine, makes the card overrun and start its count
// again, and a rise across that restart is not the converter's: a child
// whose card overran runs again, up to rigRuns times (readRig).
func TestMicStreamCountsWholePeriodsThroughTheRateConverter(t *testing.T) {
	if pcm := os.Getenv(rigPCMEnv); pcm != "" {
		readRigCounts(t, pcm)
		return
	}
	if cards, err := os.ReadFile("/proc/asound/cards"); err == nil && !strings.Contains(string(cards), "no soundcards") {
		t.Skip("this machine has a sound card, which PortAudio's device scan would open")
	}
	dir := t.TempDir()
	lib := filepath.Join(dir, "librigcard.so")
	cc := os.Getenv("CC")
	if cc == "" {
		cc = "cc"
	}
	// The flags cgo builds this package with find ALSA's headers and library;
	// PIC makes ALSA's plugin macro define the version symbol its loader
	// looks for, not a static build's constructor.
	args := append(strings.Fields(os.Getenv("CGO_CFLAGS")), "-DPIC", "-shared", "-fPIC", "-O2", "-o", lib, filepath.Join("testdata", "rig_card.c"))
	args = append(append(args, strings.Fields(os.Getenv("CGO_LDFLAGS"))...), "-lasound")
	if out, err := exec.Command(cc, args...).CombinedOutput(); err != nil {
		t.Fatalf("UNKNOWN: the rig's card did not build: %v\n%s", err, out)
	}
	conf := filepath.Join(dir, "asound.conf")
	rig := fmt.Sprintf("pcm_type.rigcard { lib %q }\n"+
		"pcm.rigcard32 { type rigcard rate 32000 }\n"+
		"pcm.rigcard16 { type rigcard rate 16000 }\n"+
		"pcm.rig32 { type plug slave.pcm \"rigcard32\" }\n"+
		"pcm.rig16 { type plug slave.pcm \"rigcard16\" }\n", lib)
	if _, err := os.Stat("/usr/share/alsa/alsa.conf"); err == nil {
		rig = "</usr/share/alsa/alsa.conf>\n" + rig
	}
	if err := os.WriteFile(conf, []byte(rig), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		pcm   string
		whole bool
	}{{"rig32", true}, {"rig16", false}} {
		t.Run(c.pcm, func(t *testing.T) {
			t.Parallel()
			out := readRig(t, conf, c.pcm)
			rises := map[string][]int{}
			periods := map[string]int{}
			scanner := bufio.NewScanner(strings.NewReader(out))
			for scanner.Scan() {
				f := strings.Fields(scanner.Text())
				if len(f) == 4 && f[0] == "RIG" && f[2] == "rise" {
					n, _ := strconv.Atoi(f[3])
					rises[f[1]] = append(rises[f[1]], n)
				}
				if len(f) == 4 && f[0] == "RIG" && f[2] == "period" {
					periods[f[1]], _ = strconv.Atoi(f[3])
				}
			}
			for _, reader := range []string{"mic", "alsa"} {
				period, got := periods[reader], rises[reader]
				if period <= 0 || len(got) < 8 {
					t.Errorf("UNKNOWN: the %s reader on %s saw %d rises of a %d-frame period, want at least 8 rises\n%s", reader, c.pcm, len(got), period, out)
					continue
				}
				partial := 0
				for _, r := range got {
					if r%period != 0 {
						partial++
					}
				}
				switch {
				case c.whole && partial > 0:
					t.Errorf("the %s reader on %s saw %d of %d rises that are not whole %d-frame periods: %v", reader, c.pcm, partial, len(got), period, got)
				case !c.whole && partial == 0:
					t.Errorf("control: the %s reader on %s, unconverted, saw only whole %d-frame periods in %d rises, so the check cannot see a count between two periods' ends", reader, c.pcm, period, len(got))
				}
				t.Logf("the %s reader on %s: %d rises, %d not whole %d-frame periods", reader, c.pcm, len(got), partial, period)
			}
		})
	}
}

// rigOverrun is what the rig's card prints when it overruns (rig_card.c).
const rigOverrun = "rig card: overrun"

// rigRuns is how many times readRig runs a child whose card overran.
const rigRuns = 3

// readRig runs a child that reads pcm, the rig's PCM, with both readers, and
// gives its output. If the card overran, it runs the child again, up to
// rigRuns times in all.
func readRig(t *testing.T, conf, pcm string) string {
	t.Helper()
	for run := 1; ; run++ {
		child := exec.Command(os.Args[0], "-test.run=^TestMicStreamCountsWholePeriodsThroughTheRateConverter$", "-test.count=1", "-test.v")
		child.Env = append(os.Environ(), "ALSA_CONFIG_PATH="+conf, rigPCMEnv+"="+pcm)
		out, err := child.CombinedOutput()
		if !strings.Contains(string(out), rigOverrun) {
			if err != nil {
				t.Fatalf("UNKNOWN: the child reading %s failed: %v\n%s", pcm, err, out)
			}
			return string(out)
		}
		if run == rigRuns {
			t.Fatalf("UNKNOWN: the rig's card %s overran in each of %d runs, so no count ran whole\n%s", pcm, run, out)
		}
		t.Logf("the rig's card %s overran in run %d (a reader stalled longer than its buffer); running it again", pcm, run)
	}
}

// errRigEnough ends the rig's Mic.Stream.
var errRigEnough = errors.New("enough buffers")

// readRigCounts reads pcm, the rig's PCM, with each reader for 3 s, and
// prints each reader's period and every rise of the count it saw.
func readRigCounts(t *testing.T, pcm string) {
	defer AllowRealDevices()()
	const rate, frames = 16000, 4000 // as the unit's microphone reads
	if err := InitializePortAudio(); err != nil {
		t.Fatalf("PortAudio: %v", err)
	}
	devices, err := paInputDevices()
	if err != nil {
		t.Fatalf("PortAudio devices: %v", err)
	}
	var stream *risingStream
	original := openInputStreamFn
	defer func() { openInputStreamFn = original }()
	openInputStreamFn = func(_ string, sampleRate, framesPerBuffer int, window *[]int16) (InputStream, error) {
		for _, d := range devices {
			if d != nil && d.Name == pcm && d.MaxInputChannels > 0 {
				s, err := openPlugInput(d, sampleRate, framesPerBuffer, window)
				if err != nil {
					return nil, err
				}
				stream = &risingStream{InputStream: s, frames: framesPerBuffer}
				return stream, nil
			}
		}
		var names []string
		for _, d := range devices {
			if d != nil {
				names = append(names, fmt.Sprintf("%q (%d inputs)", d.Name, d.MaxInputChannels))
			}
		}
		return nil, fmt.Errorf("PortAudio lists no input %s: it lists %s", pcm, strings.Join(names, ", "))
	}
	mic, err := NewMic("", rate, frames)
	if err != nil {
		t.Fatal(err)
	}
	if err := mic.Start(); err != nil {
		t.Fatal(err)
	}
	written := 0
	err = mic.Stream(writerFunc(func(p []byte) (int, error) {
		if written++; written >= 12 {
			return 0, errRigEnough
		}
		return len(p), nil
	}))
	_ = mic.Close()
	if !errors.Is(err, errRigEnough) {
		t.Fatalf("Stream: %v", err)
	}
	fmt.Printf("RIG mic period %d\n", frames)
	for _, r := range stream.rises {
		fmt.Printf("RIG mic rise %d\n", r)
	}

	capture, err := OpenALSACapture(pcm, rate)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = capture.Close() }()
	buf := make([]int16, frames)
	read, last := 0, 0
	var rises []int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if read == 0 || last-read >= frames {
			n, err := capture.Read(buf) // the first starts the capture
			if err != nil {
				t.Fatal(err)
			}
			read += n
		}
		avail, err := capture.Available()
		if err != nil {
			t.Fatal(err)
		}
		if counted := read + avail; counted > last {
			rises = append(rises, counted-last)
			last = counted
		}
		time.Sleep(5 * time.Millisecond)
	}
	fmt.Printf("RIG alsa period %d\n", int(rate*ALSACapturePeriod/time.Second))
	for k, r := range rises {
		if k > 0 { // the first is what the first read left
			fmt.Printf("RIG alsa rise %d\n", r)
		}
	}
}

// risingStream records every rise of the count its looks see.
type risingStream struct {
	InputStream
	frames      int
	taken, last int
	rises       []int
}

func (s *risingStream) AvailableToRead() (int, error) {
	n, err := s.InputStream.AvailableToRead()
	if err == nil && s.taken+n > s.last {
		s.rises = append(s.rises, s.taken+n-s.last)
		s.last = s.taken + n
	}
	return n, err
}

func (s *risingStream) Read() error {
	s.taken += s.frames
	return s.InputStream.Read()
}

// writerFunc is a function as an io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
