//go:build linux && (amd64 || arm64)

package indicator

import (
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Both firmware models must read LED 2, not the previously selected LED 1.
func TestReadLED2ReadsPhysicalLEDOnBothFirmwares(t *testing.T) {
	for _, fw := range firmwares {
		t.Run(fw.name, func(t *testing.T) {
			device := &sharedBlink1{mk2: fw.mk2}
			reader, _ := installSharedBlink1(t, device)
			device.mu.Lock()
			device.leds[0], device.leds[1], device.ledn = ledRed, ledGreen, 0
			device.mu.Unlock()
			r, g, b, err := reader.ReadLED2()
			if err != nil || [3]byte{r, g, b} != ledGreen {
				t.Fatalf("ReadLED2 = %d,%d,%d, %v; want physical green", r, g, b, err)
			}
			if r, g, b, err = reader.ReadRGB(); err != nil || [3]byte{r, g, b} != ledRed {
				t.Fatalf("consent read after LED 2 = %d,%d,%d, %v; want red", r, g, b, err)
			}
		})
	}
}

func TestReadLED2FailsWhenSelectionOrQueryFails(t *testing.T) {
	for _, command := range []byte{'l', 'r'} {
		t.Run(string(command), func(t *testing.T) {
			device := &sharedBlink1{}
			reader, _ := installSharedBlink1(t, device)
			featureIOCTL = func(fd uintptr, request uintptr, report *[8]byte) error {
				if request == hidIOCSetFeature && report[1] == command {
					return unix.EIO
				}
				return device.ioctl(fd, request, report)
			}
			r, g, b, err := reader.ReadLED2()
			if !errors.Is(err, unix.EIO) || [3]byte{r, g, b} != ledOff {
				t.Fatalf("ReadLED2 after %q failed = %d,%d,%d, %v", command, r, g, b, err)
			}
		})
	}
}

func TestReadLED2RejectsAnotherCommandsReply(t *testing.T) {
	device := &sharedBlink1{}
	reader, _ := installSharedBlink1(t, device)
	featureIOCTL = func(fd uintptr, request uintptr, report *[8]byte) error {
		if request == hidIOCGetFeature {
			*report = [8]byte{1, 'D', 0, 255, 0}
			return nil
		}
		return device.ioctl(fd, request, report)
	}
	r, g, b, err := reader.ReadLED2()
	if !errors.Is(err, ErrOtherReply) || [3]byte{r, g, b} != ledOff {
		t.Fatalf("ReadLED2 with another command's reply = %d,%d,%d, %v", r, g, b, err)
	}
}

// The recorder's LED-1 query cannot interleave the LED-2 select and query.
func TestLED2ReadDoesNotInterleaveConsentRead(t *testing.T) {
	for _, fw := range firmwares {
		t.Run(fw.name, func(t *testing.T) {
			device := &sharedBlink1{mk2: fw.mk2, setFrom: map[string]chan struct{}{"second": make(chan struct{}, 1)}}
			reader, recorder := installSharedBlink1(t, device)
			originalWait := exchangeWait
			exchangeWait = time.Second
			t.Cleanup(func() { exchangeWait = originalWait })
			device.mu.Lock()
			device.leds[0], device.leds[1] = ledRed, ledGreen
			done := make(chan [4]int, 1)
			device.betweenWho, device.betweenCmd = "first", 'l'
			device.between = func() {
				go func() {
					r, g, b, err := recorder.ReadRGB()
					failed := 0
					if err != nil {
						failed = 1
					}
					done <- [4]int{int(r), int(g), int(b), failed}
				}()
				select {
				case <-device.setFrom["second"]:
				case <-time.After(100 * time.Millisecond):
				}
			}
			device.mu.Unlock()
			r, g, b, err := reader.ReadLED2()
			got := <-done
			if err != nil || [3]byte{r, g, b} != ledGreen {
				t.Fatalf("concurrent LED 2 read = %d,%d,%d, %v; want green", r, g, b, err)
			}
			if got != [4]int{255, 0, 0, 0} {
				t.Fatalf("concurrent consent read = %v; want red", got)
			}
		})
	}
}
