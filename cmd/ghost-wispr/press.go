package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/jabra"
	"github.com/sjawhar/ghost-wispr/internal/powerbutton"
)

const (
	pressUsage     = "usage: ghost-wispr press power|jabra [--node PATH]"
	jabraRingUsage = "usage: ghost-wispr jabra-ring [--node PATH]"
)

// pressMargin is how much longer than the longer of the service's two windows
// press waits before it writes.
const pressMargin = 250 * time.Millisecond

// pressWait is how long press waits before it writes its press. It starts once
// the caller has seen the state it wants, as accept-voice.sh's states step has
// before each press. The wait passes jabraOwnMuteWindow: the service drops a
// Jabra press that would resume recording when the kernel stamped it within
// that window after an operation on the capture device
// (captureDevice.ownOperationAt), so a resume press must come after it. It also
// passes powerTapLimit. The injected press is a press and a release in one
// write, far under that limit, which powerbutton.Taps applies to how long a
// press is held; waiting past it too means that no press follows the one
// before it within the limit.
const pressWait = max(jabraOwnMuteWindow, powerTapLimit) + pressMargin

// pressButton is a button ghost-wispr press presses: the key it sends, how the
// service finds its evdev node, and the press it writes there.
type pressButton struct {
	key   string
	find  func(procDevices, devRoot string) (string, error)
	press func() []byte
}

var pressButtons = map[string]pressButton{
	"power": {key: "KEY_POWER", find: powerbutton.FindDevice, press: powerbutton.Press},
	"jabra": {key: "KEY_MICMUTE", find: jabra.FindDevice, press: jabra.Press},
}

// nodeFlag reads args, what follows a subcommand's fixed arguments, as
// [--node PATH]: the path, or "" when --node is absent. It fails on anything
// else.
func nodeFlag(args []string) (string, bool) {
	switch {
	case len(args) == 0:
		return "", true
	case len(args) == 2 && args[0] == "--node" && args[1] != "":
		return args[1], true
	}
	return "", false
}

// runPressCommand is ghost-wispr press power|jabra [--node PATH]: one press of
// the power button or of the Jabra's mute button, written as input events to
// the evdev node the service reads it from, found as the service finds it
// (powerbutton.FindDevice and jabra.FindDevice, in procDevices and devRoot), or
// at PATH with --node. The kernel hands the press to every reader of that
// device, the service included; it never reaches the device itself. It opens
// the node to write, waits pressWait through sleep, writes the press in one
// write, and prints the button, its key and the node. A node not found, not
// opened or not written exits 1 with why on stderr; a wrong argument exits 2.
func runPressCommand(args []string, procDevices, devRoot string, sleep func(time.Duration), stdout, stderr io.Writer) int {
	var button pressButton
	var name, node string
	ok := len(args) >= 2
	if ok {
		name = args[1]
		button, ok = pressButtons[name]
	}
	if ok {
		node, ok = nodeFlag(args[2:])
	}
	if !ok {
		_, _ = fmt.Fprintln(stderr, pressUsage)
		return 2
	}
	fail := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "press %s: %s\n", name, fmt.Sprintf(format, a...))
		return 1
	}
	if node == "" {
		found, err := button.find(procDevices, devRoot)
		if err != nil {
			return fail("cannot find the node the service reads: %v", err)
		}
		node = found
	}
	f, err := os.OpenFile(node, os.O_WRONLY, 0)
	if errors.Is(err, os.ErrPermission) {
		return fail("cannot open %s to write: permission denied: the user needs write access to it, which deploy/pi/files/99-ghost-wispr.rules gives the input group", node)
	}
	if err != nil {
		return fail("cannot open %s to write: %v", node, err)
	}
	defer func() { _ = f.Close() }()
	sleep(pressWait)
	events := button.press()
	if n, err := f.Write(events); err != nil {
		return fail("cannot write the press to %s: %v", node, err)
	} else if n != len(events) {
		return fail("wrote %d of the press's %d bytes to %s", n, len(events), node)
	}
	if err := f.Close(); err != nil {
		return fail("cannot close %s: %v", node, err)
	}
	_, _ = fmt.Fprintf(stdout, "pressed %s (%s) on %s after %v\n", name, button.key, node, pressWait)
	return 0
}

// runJabraRingCommand is ghost-wispr jabra-ring [--node PATH]: whether the
// kernel's copy of the Jabra's mute light, LED_MUTE, is on (muted) or off
// (unmuted), read with EVIOCGLED through ioctl from the evdev node the service
// writes the light on, found as the service finds it (jabra.FindDevice, in
// procDevices and devRoot), or at PATH with --node. That is the state the
// kernel last sent to the Jabra, not what a person sees on its ring: the Jabra
// can change its own light. Any failure prints nothing on stdout and why on
// stderr, and exits 1; a wrong argument exits 2.
func runJabraRingCommand(args []string, procDevices, devRoot string, ioctl func(fd uintptr, req uint, arg []byte) error, stdout, stderr io.Writer) int {
	node, ok := nodeFlag(args[1:])
	if !ok {
		_, _ = fmt.Fprintln(stderr, jabraRingUsage)
		return 2
	}
	fail := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "jabra-ring: %s\n", fmt.Sprintf(format, a...))
		return 1
	}
	if node == "" {
		found, err := jabra.FindDevice(procDevices, devRoot)
		if err != nil {
			return fail("cannot find the node the service writes the light on: %v", err)
		}
		node = found
	}
	f, err := os.Open(node)
	if err != nil {
		return fail("cannot open %s: %v", node, err)
	}
	defer func() { _ = f.Close() }()
	muted, err := jabra.ReadMuteLight(f.Fd(), ioctl)
	if err != nil {
		return fail("%s: %v", node, err)
	}
	ring := "unmuted"
	if muted {
		ring = "muted"
	}
	_, _ = fmt.Fprintln(stdout, ring)
	return 0
}
