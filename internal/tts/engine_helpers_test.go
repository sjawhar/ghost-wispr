package tts

import (
	"context"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

var mono24k = audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}

// ramp is n bytes counting up from start, so the order of audio shows.
func ramp(start, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(start + i)
	}
	return b
}

// streamed is every byte e's Stream of text emitted, and how it ended.
func streamed(ctx context.Context, e Engine, text string) ([]byte, error) {
	var got []byte
	err := e.Stream(ctx, text, func(pcm []byte) error {
		got = append(got, pcm...)
		return nil
	})
	return got, err
}
