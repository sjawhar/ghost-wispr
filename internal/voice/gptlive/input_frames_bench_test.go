package gptlive

import (
	"encoding/json"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// BenchmarkInputAudioPerSecond is the work a session does on each second of
// room audio before the socket's write (pumpAudio): resampling the tap's 16
// kHz frames to 24 kHz, base64, and the append's JSON. One op is a second of
// audio, as 50 frames of 20 ms (the tap's frames since INFRA-4592's input
// fix) or as 4 of 250 ms (before it).
func BenchmarkInputAudioPerSecond(b *testing.B) {
	for _, bc := range []struct {
		name  string
		frame int
	}{{"20ms", 320}, {"250ms", 4000}} {
		b.Run(bc.name, func(b *testing.B) {
			pcm := make([]int16, bc.frame)
			for i := range pcm {
				pcm[i] = int16(i * 37)
			}
			r := resampler{to: SampleRate}
			b.ReportAllocs()
			for b.Loop() {
				for range 16000 / bc.frame {
					out := r.convert(audio.Frame{PCM: pcm, Rate: 16000, Channels: 1})
					if _, err := json.Marshal(inputAudioAppend{Type: evInputAudioAppend, Audio: encodePCM(out)}); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
