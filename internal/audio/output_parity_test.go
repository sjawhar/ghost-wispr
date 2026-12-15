package audio

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// mainSpeechMix is what main, at def1b3b2, makes of testdata/speech.pcm on
// the voice input, 24 kHz into a 48 kHz stream (mixSpeechOwned): the SHA-256
// of the PCM16 samples the stream takes, and of the input's output before
// the clip (contrib), as float32 bits, both little-endian. all is the whole
// recording, first2s its first 2 s. The resampler's sum rounds once per
// multiply and once per add, or once for both where the compiler fuses them
// (resamplerFuses), as on arm64, and the two give other bits. Sol's review
// of #285, round 7, captured main's output on x86-64, where it is the same
// at def1b3b2, and on a Raspberry Pi 5.
var mainSpeechMix = map[bool]struct{ all, first2s speechMixSums }{
	false: {
		all:     speechMixSums{pcm: "27283b6716af8237850514e9743f04a87f19bf69deb4589485edc904e0f91fed", contrib: "5c2279e5a235f4e18bd01ad4e6a62b6e162e0c569a677e5fbfbf69bde2aa3e2a"},
		first2s: speechMixSums{pcm: "575a5bf1bf421636ea93d9188b839df453d9bc087185ce0151940bc00bad1927", contrib: "c95dbed3bc68e4b9435a6156f8466a9625e9d939526f010da3e1c1b0a7314391"},
	},
	true: {
		all:     speechMixSums{pcm: "d5ffe9e940409ad49afbb316e25b50c3d56fe65ce29b0bb28491d8a3361957a2", contrib: "0575c0106f45e00f97f12a0a7f8257adba57eccc511fe2392b5feb64ac96dbdd"},
		first2s: speechMixSums{pcm: "3fed39426fd107881f58dcedffbbaa4f159f68fa48bd50e092cf7d8175c8caf4", contrib: "e689617faddd9f1ed33078bafb1f6e3d85c3ddabebffb76c9d73a3930340a70e"},
	},
}

type speechMixSums struct{ pcm, contrib string }

// resamplerFuses reports whether the resampler's sum (resampler.output)
// rounds a multiply and the add after it once, fused: with c the product of
// 1+2⁻¹² by itself, 1+2⁻¹¹+2⁻²⁴, which rounds to 1+2⁻¹¹ alone, the sum
// -(1+2⁻¹¹)+c is 0 in two roundings and 2⁻²⁴ in one.
func resamplerFuses() bool {
	r := resampler{to: 1, taps: 2, phases: 1, coefs: []float32{1, 1 + 0x1p-12}, window: []float32{-(1 + 0x1p-11), 1 + 0x1p-12}}
	return r.output() != 0
}

// TestSpeechMixesAsMainWhoeverOwnsIt fails if the output of Wispr's speech,
// with no cut, differs by a bit from main's, whichever playbacks its samples
// are queued for: one, a new one every 100 ms or 10 ms, a new one every 8
// samples, or two that take turns every 8 samples (Sol's review of #285,
// round 7: 4, 33 and 18 samples moved by 1 where playbacks met in the
// filter).
func TestSpeechMixesAsMainWhoeverOwnsIt(t *testing.T) {
	speech, err := os.ReadFile(filepath.Join("testdata", "speech.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	first2s := speech[:2*24000*2]
	fused := resamplerFuses()
	sums := mainSpeechMix[fused]
	t.Logf("the resampler's multiply and add fused: %v", fused)
	for _, tc := range []struct {
		name  string
		pcm   []byte
		want  speechMixSums
		owner func(sample int) int
	}{
		{"one playback", speech, sums.all, func(int) int { return 0 }},
		{"a new playback every 100 ms", speech, sums.all, func(i int) int { return i / 2400 }},
		{"a new playback every 10 ms", speech, sums.all, func(i int) int { return i / 240 }},
		{"a new playback every 8 samples, 2 s", first2s, sums.first2s, func(i int) int { return i / 8 }},
		{"two playbacks taking turns every 8 samples, 2 s", first2s, sums.first2s, func(i int) int { return i / 8 % 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, contrib := mixSpeechOwned(tc.pcm, tc.owner)
			if got := mixSums(out, contrib); got != tc.want {
				one, oneContrib := mixSpeechOwned(tc.pcm, func(int) int { return 0 })
				t.Errorf("the output differs from main's: PCM16 %s, contrib %s; want %s, %s. Against one playback here: %d of %d samples changed, %d of the output before the clip",
					got.pcm, got.contrib, tc.want.pcm, tc.want.contrib, changedSamples(out, one), len(one), changedFloats(contrib, oneContrib))
			}
		})
	}
}

// mixSpeechOwned mixes pcm, 24 kHz PCM16 LE mono, on the voice input of a
// 48 kHz stream, 10 ms at a time, as a stream that never waits would take
// it, each sample i queued for the playback owner(i). It returns what the
// stream takes and the input's output before the clip.
func mixSpeechOwned(pcm []byte, owner func(sample int) int) (out []int16, contrib []float32) {
	o := &Output{inputs: map[string]*outputInput{}, wake: make(chan struct{}, 1), eventWake: make(chan struct{}, 1)}
	o.startStream(4800, 480)
	pbs := map[int]*Playback{}
	playback := func(k int) *Playback {
		if pbs[k] == nil {
			pbs[k] = o.Begin(InputVoice, k)
		}
		return pbs[k]
	}
	in := playback(owner(0)).in
	in.setRate(24000)
	frame, sum := make([]int16, 480), make([]float32, 480)
	for off := 0; off < len(pcm) || !in.idle(); {
		end := min(off+240*2, len(pcm))
		for off < end {
			k, n := owner(off/2), 1
			for off+2*n < end && owner(off/2+n) == k {
				n++
			}
			in.push(playback(k), pcm[off:off+2*n], 1, n)
			off += 2 * n
		}
		o.mixFrame(frame, sum, 48000, 4800, time.Time{})
		out = append(out, frame...)
		contrib = append(contrib, in.contrib...)
	}
	return out, contrib
}

// TestTheMixerAllocatesNothingAsOwnersComeAndGo fails if mixing a frame
// allocates once a playback's audio has gaps, or two playbacks' samples take
// turns faster in the resampler's filter than before: the room #285 added
// for whose audio is where (a playback's runs, the filter's record) must not
// grow on the mixer's goroutine. TestCallInputMixesWithoutAllocating found
// a playback's runs growing when, on a loaded host, a gap opened in the
// voice's audio. Until the mixer is warm, p and q take turns every 2
// samples, with no gap, which sizes the queue's and the filter tail's room
// (segments, tails); then each frame starts with 64 samples that take turns
// every sample, as many as the filter holds, and every other frame is
// silent.
func TestTheMixerAllocatesNothingAsOwnersComeAndGo(t *testing.T) {
	defer func(rate int) { runtime.MemProfileRate = rate }(runtime.MemProfileRate)
	runtime.MemProfileRate = 1
	o := &Output{inputs: map[string]*outputInput{}, wake: make(chan struct{}, 1), eventWake: make(chan struct{}, 1)}
	o.startStream(4800, 480)
	ps := []*Playback{o.Begin(InputVoice, "p"), o.Begin(InputVoice, "q")}
	in := ps[0].in
	in.setRate(24000)
	tone := pcm16Bytes(ovfSpeech(240, 1, 6000, 24000))
	frame, sum := make([]int16, 480), make([]float32, 480)
	// mix pushes 10 ms of the tone, the first turns samples taking turns
	// every turn samples between p and q, the rest p's, unless gap, and
	// mixes one frame.
	mix := func(turns, turn int, gap bool) {
		for k := 0; !gap && k < 240; k += turn {
			if k >= turns {
				in.push(ps[0], tone[2*k:], 1, 240-k)
				break
			}
			in.push(ps[k/turn%2], tone[2*k:2*(k+turn)], 1, turn)
		}
		o.mixFrame(frame, sum, 48000, 4800, time.Time{})
	}
	for range 50 {
		mix(240, 2, false)
	}
	before := mixerAllocations()
	for i := range 100 {
		mix(in.rs.taps, 1, i%2 == 1)
	}
	var sites []string
	for site, n := range mixerAllocations() {
		if d := n - before[site]; d > 0 {
			sites = append(sites, fmt.Sprintf("%d at %s", d, site))
		}
	}
	if len(sites) > 0 {
		t.Errorf("mixing 100 frames allocated: %q", sites)
	}
	if ps[0].nruns < 2 {
		t.Errorf("control: p has %d runs in the history, want the gaps to have split it", ps[0].nruns)
	}
}

// mixerAllocations counts, by the memory profile, the objects allocated so
// far in a call of Output.mixFrame, by the line that allocated them and the
// lines that called it, up to mixFrame.
func mixerAllocations() map[string]int64 {
	runtime.GC()
	runtime.GC() // the profile can be two collections old
	n, _ := runtime.MemProfile(nil, true)
	recs := make([]runtime.MemProfileRecord, n+64)
	n, _ = runtime.MemProfile(recs, true)
	counts := map[string]int64{}
	for i := range recs[:n] {
		var site []string
		frames := runtime.CallersFrames(recs[i].Stack())
		for more := true; more; {
			var f runtime.Frame
			f, more = frames.Next()
			site = append(site, fmt.Sprintf("%s:%d", filepath.Base(f.File), f.Line))
			if strings.HasSuffix(f.Function, ".(*Output).mixFrame") {
				counts[strings.Join(site, " < ")] += recs[i].AllocObjects
				break
			}
		}
	}
	return counts
}

// BenchmarkMixSpeech is the mixer's cost for one 10 ms frame of Wispr's
// speech on the voice input of a 48 kHz stream, queued at 24 kHz, which the
// resampler converts, or as 48 kHz, which it passes through: for one
// playback, or three taking turns every 2400 samples or every 8. Sol's
// review of #285, round 7, measured the same cases on a Raspberry Pi 5.
func BenchmarkMixSpeech(b *testing.B) {
	speech, err := os.ReadFile(filepath.Join("testdata", "speech.pcm"))
	if err != nil {
		b.Fatal(err)
	}
	for _, rate := range []int{24000, 48000} {
		for _, turn := range []int{0, 2400, 8} {
			b.Run(fmt.Sprintf("%dkHz/turns%d", rate/1000, turn), func(b *testing.B) {
				o := &Output{inputs: map[string]*outputInput{}, wake: make(chan struct{}, 1), eventWake: make(chan struct{}, 1)}
				o.startStream(4800, 480)
				ps := []*Playback{o.Begin(InputVoice, 0), o.Begin(InputVoice, 1), o.Begin(InputVoice, 2)}
				in := ps[0].in
				in.setRate(rate)
				frame, sum := make([]int16, 480), make([]float32, 480)
				n := rate / 100
				// The first frame makes the filter's and the history's room.
				in.push(ps[0], speech[:2*n], 1, n)
				o.mixFrame(frame, sum, 48000, 4800, time.Time{})
				off, sample := 0, 0
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if off+2*n > len(speech) {
						off = 0
					}
					for k := 0; k < n; {
						take, p := n-k, ps[0]
						if turn > 0 {
							take, p = min(take, turn-sample%turn), ps[sample/turn%len(ps)]
						}
						in.push(p, speech[off+2*k:off+2*(k+take)], 1, take)
						k, sample = k+take, sample+take
					}
					off += 2 * n
					o.mixFrame(frame, sum, 48000, 4800, time.Time{})
				}
			})
		}
	}
}

// mixSums is mainSpeechMix's digests of out and contrib.
func mixSums(out []int16, contrib []float32) speechMixSums {
	pcm, floats := sha256.New(), sha256.New()
	var b [4]byte
	for _, v := range out {
		binary.LittleEndian.PutUint16(b[:2], uint16(v))
		pcm.Write(b[:2])
	}
	for _, v := range contrib {
		binary.LittleEndian.PutUint32(b[:], math.Float32bits(v))
		floats.Write(b[:])
	}
	return speechMixSums{pcm: hex.EncodeToString(pcm.Sum(nil)), contrib: hex.EncodeToString(floats.Sum(nil))}
}

// changedFloats counts the values where got and want differ in a bit, a
// longer slice's extra values included.
func changedFloats(got, want []float32) int {
	changed := max(len(got), len(want)) - min(len(got), len(want))
	for i := range min(len(got), len(want)) {
		if math.Float32bits(got[i]) != math.Float32bits(want[i]) {
			changed++
		}
	}
	return changed
}
