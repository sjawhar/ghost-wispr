package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Values from Linux's include/uapi/linux/input-event-codes.h, written here so
// that the tests do not read the code's own:
//
//	#define SYN_REPORT		0
//	#define KEY_POWER		116	/* SC System Power Down */
//	#define KEY_MICMUTE		248	/* Mute / unmute the microphone */
//	#define LED_MUTE		0x07
//	#define LED_MAX			0x0f
const (
	pressTestSynReport = 0
	pressTestKeyPower  = 116
	pressTestKeyMicMut = 248
	pressTestLEDMute   = 0x07
	pressTestLEDMax    = 0x0f
)

// pressTestDevices is /proc/bus/input/devices with the Pi's power button
// (event0) and a Jabra's telephony device (event1), which has KEY_MICMUTE and
// LED_MUTE, in the shape of internal/jabra's test of the Pi's listing.
const pressTestDevices = `I: Bus=0019 Vendor=0001 Product=0001 Version=0100
N: Name="pwr_button"
H: Handlers=kbd event0 
B: EV=3
B: KEY=10000000000000 0

I: Bus=0003 Vendor=0b0e Product=24ef Version=0111
N: Name="Jabra Speak2 75"
H: Handlers=kbd leds event1 
B: EV=20013
B: KEY=fff 0 0 0 40 100000000000000 0 0 0
B: MSC=10
B: LED=80
`

// pressTestInputEvent is one struct input_event of 64-bit Linux
// (include/uapi/linux/input.h): a struct timeval of two 8-byte fields, here
// zero, then __u16 type, __u16 code and __s32 value, little-endian.
func pressTestInputEvent(eventType, code uint16, value int32) []byte {
	record := make([]byte, 24)
	binary.LittleEndian.PutUint16(record[16:18], eventType)
	binary.LittleEndian.PutUint16(record[18:20], code)
	binary.LittleEndian.PutUint32(record[20:24], uint32(value))
	return record
}

// pressTestWant is a press of the key code as the kernel takes it from a
// write: the key down, SYN_REPORT, the key up, SYN_REPORT.
func pressTestWant(code uint16) []byte {
	return bytes.Join([][]byte{
		pressTestInputEvent(unix.EV_KEY, code, 1),
		pressTestInputEvent(unix.EV_SYN, pressTestSynReport, 0),
		pressTestInputEvent(unix.EV_KEY, code, 0),
		pressTestInputEvent(unix.EV_SYN, pressTestSynReport, 0),
	}, nil)
}

// pressTestPi is a fake Pi's input devices: the listing at devices, and the
// nodes event0 and event1 in root, regular files, empty.
type pressTestPi struct {
	devices, root string
}

func newPressTestPi(t *testing.T, listing string) pressTestPi {
	t.Helper()
	pi := pressTestPi{devices: filepath.Join(t.TempDir(), "devices"), root: t.TempDir()}
	if err := os.WriteFile(pi.devices, []byte(listing), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{"event0", "event1"} {
		if err := os.WriteFile(filepath.Join(pi.root, node), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return pi
}

func (pi pressTestPi) node(name string) string { return filepath.Join(pi.root, name) }

// written is what a node holds.
func (pi pressTestPi) written(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(pi.node(name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// press runs ghost-wispr press ARGS on the fake Pi. Its sleep records each
// wait and, at each, the bytes the nodes in root held then, each node's file
// name with its size.
func (pi pressTestPi) press(t *testing.T, args ...string) (code int, stdout, stderr string, waits []time.Duration, heldAtWait []string) {
	t.Helper()
	var out, errs bytes.Buffer
	sleep := func(d time.Duration) {
		waits = append(waits, d)
		entries, err := os.ReadDir(pi.root)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && info.Size() != 0 {
				heldAtWait = append(heldAtWait, fmt.Sprintf("%s %d", entry.Name(), info.Size()))
			}
		}
	}
	code = runPressCommand(append([]string{"press"}, args...), pi.devices, pi.root, sleep, &out, &errs)
	return code, out.String(), errs.String(), waits, heldAtWait
}

// TestPressWritesOnePressAndReleaseAfterTheWait fails if ghost-wispr press
// power or press jabra does not write, to the node the service reads the
// button from, exactly one key down, SYN_REPORT, key up and SYN_REPORT of
// that button's key (KEY_POWER, KEY_MICMUTE), or writes anything to the other
// button's node, or does not wait first, once, longer than both windows the
// service applies to a press (jabraOwnMuteWindow and powerTapLimit), with the
// node still empty, or does not print the button, its key and the node. With
// --node, the press goes to that path and nowhere else.
func TestPressWritesOnePressAndReleaseAfterTheWait(t *testing.T) {
	for _, tc := range []struct {
		button, key, node string
		code              uint16
		node2             bool
	}{
		{button: "power", key: "KEY_POWER", node: "event0", code: pressTestKeyPower},
		{button: "jabra", key: "KEY_MICMUTE", node: "event1", code: pressTestKeyMicMut},
		{button: "jabra", key: "KEY_MICMUTE", node: "elsewhere", code: pressTestKeyMicMut, node2: true},
	} {
		name := tc.button
		if tc.node2 {
			name += " --node"
		}
		t.Run(name, func(t *testing.T) {
			pi := newPressTestPi(t, pressTestDevices)
			args := []string{tc.button}
			if tc.node2 {
				if err := os.WriteFile(pi.node(tc.node), nil, 0o644); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--node", pi.node(tc.node))
			}
			code, stdout, stderr, waits, held := pi.press(t, args...)
			if code != 0 || stderr != "" {
				t.Fatalf("press %s: exit %d, stderr %q; want 0 and nothing", strings.Join(args, " "), code, stderr)
			}
			if got, want := pi.written(t, tc.node), pressTestWant(tc.code); !bytes.Equal(got, want) {
				t.Errorf("%s holds\n%x\nwant key %d down, SYN_REPORT, up, SYN_REPORT:\n%x", tc.node, got, tc.code, want)
			}
			for _, other := range []string{"event0", "event1"} {
				if other == tc.node {
					continue
				}
				if got := pi.written(t, other); len(got) != 0 {
					t.Errorf("press %s also wrote %d bytes to %s", strings.Join(args, " "), len(got), other)
				}
			}
			if len(waits) != 1 {
				t.Fatalf("press waited %d times, want once before it writes", len(waits))
			}
			if waits[0] <= jabraOwnMuteWindow || waits[0] <= powerTapLimit {
				t.Errorf("press waited %v, want longer than the Jabra's own-report window %v and the power button's tap limit %v", waits[0], jabraOwnMuteWindow, powerTapLimit)
			}
			if len(held) != 0 {
				t.Errorf("while press waited, nodes already held bytes (%v): it wrote before the wait", held)
			}
			prefix := fmt.Sprintf("pressed %s (%s) on %s after ", tc.button, tc.key, pi.node(tc.node))
			if !strings.HasPrefix(stdout, prefix) || strings.Count(stdout, "\n") != 1 {
				t.Errorf("press printed %q, want one line that begins %q", stdout, prefix)
			}
		})
	}
}

// TestPressWithNoDeviceWritesNothing fails if ghost-wispr press exits 0,
// prints on stdout, waits or writes to any node when the service's lookup
// finds no device of the button, or does not name that on stderr.
func TestPressWithNoDeviceWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name, button, listing, want string
		noListing                   bool
	}{
		{name: "no power button", button: "power", listing: "N: Name=\"Keyboard\"\nH: Handlers=sysrq kbd event0\n", want: "power button not found"},
		{name: "no Jabra mute button", button: "jabra", listing: "N: Name=\"pwr_button\"\nH: Handlers=kbd event0\nB: KEY=10000000000000 0\n", want: "mute button not found"},
		{name: "no device listing", button: "jabra", noListing: true, want: "read input devices"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pi := newPressTestPi(t, tc.listing)
			if tc.noListing {
				if err := os.Remove(pi.devices); err != nil {
					t.Fatal(err)
				}
			}
			code, stdout, stderr, waits, _ := pi.press(t, tc.button)
			if code == 0 || stdout != "" || !strings.Contains(stderr, tc.want) {
				t.Errorf("press %s: exit %d, stdout %q, stderr %q; want non-zero, nothing, and a line naming %q", tc.button, code, stdout, stderr, tc.want)
			}
			if len(waits) != 0 {
				t.Errorf("press waited %v with no device to press", waits)
			}
			for _, node := range []string{"event0", "event1"} {
				if got := pi.written(t, node); len(got) != 0 {
					t.Errorf("press wrote %d bytes to %s with no device found", len(got), node)
				}
			}
		})
	}
}

// TestPressOnANodeThatRefusesTheWrite fails if ghost-wispr press exits 0 or
// does not name the node and why, when the node cannot be opened to write (a
// directory; a file the user may not write, which names the udev rule) or
// refuses the write (/dev/full).
func TestPressOnANodeThatRefusesTheWrite(t *testing.T) {
	pi := newPressTestPi(t, pressTestDevices)
	readOnly := pi.node("read-only")
	if err := os.WriteFile(readOnly, nil, 0o444); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, node string
		want       []string
	}{
		{name: "a directory", node: pi.root, want: []string{pi.root, "is a directory"}},
		{name: "a node that refuses the write", node: "/dev/full", want: []string{"/dev/full", "no space left"}},
		{name: "a node the user may not write", node: readOnly, want: []string{readOnly, "permission denied", "99-ghost-wispr.rules"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			switch {
			case tc.node == "/dev/full":
				if _, err := os.Stat(tc.node); err != nil {
					t.Skipf("no /dev/full here: %v", err)
				}
			case tc.node == readOnly && os.Geteuid() == 0:
				t.Skip("root may write a file of mode 0444")
			}
			code, stdout, stderr, _, _ := pi.press(t, "jabra", "--node", tc.node)
			if code == 0 || stdout != "" {
				t.Errorf("press jabra --node %s: exit %d, stdout %q; want non-zero and nothing", tc.node, code, stdout)
			}
			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Errorf("press jabra --node %s: stderr %q does not name %q", tc.node, stderr, want)
				}
			}
		})
	}
}

// TestPressRefusesWrongArguments fails if a wrong argument to ghost-wispr
// press does not exit 2 with its usage, having written nothing.
func TestPressRefusesWrongArguments(t *testing.T) {
	pi := newPressTestPi(t, pressTestDevices)
	for _, args := range [][]string{{}, {"lights"}, {"power", "--node"}, {"power", "--node", ""}, {"jabra", "extra"}, {"power", "--node", "a", "b"}} {
		code, stdout, stderr, waits, _ := pi.press(t, args...)
		if code != 2 || stdout != "" || !strings.Contains(stderr, "usage: ghost-wispr press power|jabra") || len(waits) != 0 {
			t.Errorf("press %q: exit %d, stdout %q, stderr %q, waits %v; want 2, nothing, the usage, no wait", args, code, stdout, stderr, waits)
		}
	}
	for _, node := range []string{"event0", "event1"} {
		if got := pi.written(t, node); len(got) != 0 {
			t.Errorf("a wrong argument wrote %d bytes to %s", len(got), node)
		}
	}
}

// pressTestIoc is _IOC(dir, type, nr, size) of Linux's
// include/uapi/asm-generic/ioctl.h: nr at bit 0 (_IOC_NRSHIFT), type at 8
// (_IOC_TYPESHIFT), size at 16 (_IOC_SIZESHIFT), dir at 30 (_IOC_DIRSHIFT).
// include/uapi/linux/input.h defines EVIOCGLED(len) as _IOC(_IOC_READ, 'E',
// 0x19, len), with _IOC_READ 2.
func pressTestIoc(dir, typ, nr, size uint) uint {
	return dir<<30 | size<<16 | typ<<8 | nr
}

// TestJabraRingReadsTheKernelsMuteLight fails if ghost-wispr jabra-ring does
// not read the lights of the node the service writes the Jabra's light on
// with EVIOCGLED, into a buffer that holds every light up to LED_MAX, or does
// not print muted when LED_MUTE is set and unmuted when it is clear whatever
// the other lights, or prints anything on stdout or exits 0 when the ioctl
// fails or no Jabra is found. With --node, it reads that path.
func TestJabraRingReadsTheKernelsMuteLight(t *testing.T) {
	ioctlErr := errors.New("inappropriate ioctl for device")
	for _, tc := range []struct {
		name, listing, node, stdout, stderr string
		lights                              func(buf []byte)
		err                                 error
		code                                int
		noRead                              bool
	}{
		{name: "LED_MUTE set", listing: pressTestDevices, node: "event1", stdout: "muted\n",
			lights: func(buf []byte) { buf[pressTestLEDMute/8] |= 1 << (pressTestLEDMute % 8) }},
		{name: "LED_MUTE clear, every other light set", listing: pressTestDevices, node: "event1", stdout: "unmuted\n",
			lights: func(buf []byte) {
				for i := range buf {
					buf[i] = 0xff
				}
				buf[pressTestLEDMute/8] &^= 1 << (pressTestLEDMute % 8)
			}},
		{name: "--node", listing: pressTestDevices, node: "elsewhere", stdout: "muted\n",
			lights: func(buf []byte) { buf[pressTestLEDMute/8] |= 1 << (pressTestLEDMute % 8) }},
		{name: "the ioctl fails", listing: pressTestDevices, node: "event1", err: ioctlErr, code: 1, stderr: ioctlErr.Error()},
		{name: "no Jabra", listing: "N: Name=\"pwr_button\"\nH: Handlers=kbd event0\n", code: 1, stderr: "mute button not found", noRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pi := newPressTestPi(t, tc.listing)
			args := []string{"jabra-ring"}
			if tc.node == "elsewhere" {
				if err := os.WriteFile(pi.node(tc.node), nil, 0o644); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--node", pi.node(tc.node))
			}
			reads := 0
			ioctl := func(fd uintptr, req uint, arg []byte) error {
				reads++
				if want := pressTestIoc(2, 'E', 0x19, uint(len(arg))); req != want {
					t.Errorf("ioctl request %#x with a %d-byte buffer, want EVIOCGLED(%d) %#x", req, len(arg), len(arg), want)
				}
				if len(arg)*8 <= pressTestLEDMax {
					t.Errorf("the ioctl's buffer holds %d bytes, too few for the lights up to LED_MAX", len(arg))
				}
				if path, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(int(fd))); err != nil || path != pi.node(tc.node) {
					t.Errorf("the ioctl read fd %d, which is %q (%v), want %s", fd, path, err, pi.node(tc.node))
				}
				if tc.err != nil {
					return tc.err
				}
				tc.lights(arg)
				return nil
			}
			var out, errs bytes.Buffer
			code := runJabraRingCommand(args, pi.devices, pi.root, ioctl, &out, &errs)
			if code != tc.code || out.String() != tc.stdout {
				t.Errorf("jabra-ring: exit %d, stdout %q; want %d and %q", code, out.String(), tc.code, tc.stdout)
			}
			if !strings.Contains(errs.String(), tc.stderr) || (tc.stderr == "") != (errs.Len() == 0) {
				t.Errorf("jabra-ring: stderr %q, want one naming %q", errs.String(), tc.stderr)
			}
			if want := 1; tc.noRead {
				if reads != 0 {
					t.Errorf("jabra-ring read the lights %d times with no Jabra found", reads)
				}
			} else if reads != want {
				t.Errorf("jabra-ring read the lights %d times, want %d", reads, want)
			}
		})
	}
	var out, errs bytes.Buffer
	if code := runJabraRingCommand([]string{"jabra-ring", "--node"}, "", "", nil, &out, &errs); code != 2 || out.Len() != 0 || !strings.Contains(errs.String(), "usage: ghost-wispr jabra-ring") {
		t.Errorf("jabra-ring --node with no path: exit %d, stdout %q, stderr %q; want 2, nothing, the usage", code, out.String(), errs.String())
	}
}
