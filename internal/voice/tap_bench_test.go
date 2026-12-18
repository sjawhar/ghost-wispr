package voice

import (
	"syscall"
	"testing"
	"time"
)

// BenchmarkTapRoomAudioCPU is the process's CPU, user and system, for each
// second of room audio through an open tap on the wall clock: four 250 ms
// writes a second, as the microphone writes them, and a reader that takes
// every frame, as the exchange loop does. One op is a second of audio, in real
// time; run it with -benchtime=Nx. It builds on the tap before INFRA-4592's
// input fix too, which sends each write as one frame, to compare.
func BenchmarkTapRoomAudioCPU(b *testing.B) {
	tap := NewTap()
	frames := tap.Open(0)
	taken := make(chan int)
	go func() {
		n := 0
		for range frames {
			n++
		}
		taken <- n
	}()
	buf := pcmBytes(TapRate/4, 0)
	before := cpu(b)
	start := time.Now()
	for i := range b.N * 4 {
		time.Sleep(time.Until(start.Add(time.Duration(i) * 250 * time.Millisecond)))
		if _, err := tap.Write(buf); err != nil {
			b.Fatal(err)
		}
	}
	time.Sleep(time.Until(start.Add(time.Duration(b.N) * time.Second)))
	used := cpu(b) - before
	tap.CloseOut()
	b.ReportMetric(float64(used.Microseconds())/float64(b.N), "cpu-µs/audio-s")
	b.ReportMetric(float64(<-taken)/float64(b.N), "frames/audio-s")
}

// cpu is the process's user and system CPU so far.
func cpu(b *testing.B) time.Duration {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		b.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}
