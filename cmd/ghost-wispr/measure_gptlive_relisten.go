package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// timelineRelistenWiden is how far, in samples, the re-listen's clip reaches past Deepgram's span
// for a word on each side (1.5 s), short of the retained matches beside it.
const timelineRelistenWiden = timelineRate * 3 / 2

// timelineRelisten is one re-listen (relistenOutside): a wide clip around a word outside its
// window, [Clip[0], Clip[1]) in samples, with SHA256, the hex SHA-256 of its PCM bytes, given to
// Deepgram alone, and the words Deepgram heard there, timed from the clip's start, or Error, why it
// gave none. deepgram-relisten.json keeps each re-listen Deepgram answered, as
// deepgram-regions.json keeps the regions.
type timelineRelisten struct {
	Clip   [2]int64       `json:"clip"`
	SHA256 string         `json:"sha256"`
	Words  []deepgramWord `json:"words"`
	Error  string         `json:"error,omitempty"`
}

// timelineAlignment is what the matching kept (timelineUniquePairs) that a re-listen reads: the
// transcript's words, which of them a retained pair holds, every word Deepgram heard in the
// session (normalised), the retained pairs in order, and each of Deepgram's words' spans on the
// primary stream, in samples, by its index among all of Deepgram's words.
type timelineAlignment struct {
	said      []gptlive.Word
	retained  []timelinePair
	kept      map[int]bool
	heard     map[string]bool
	heardSpan []timelineSpan
}

func newTimelineAlignment(said []gptlive.Word, pairs []timelinePair, regions []timelineRegion) *timelineAlignment {
	a := &timelineAlignment{said: said, retained: pairs, kept: make(map[int]bool, len(pairs)), heard: map[string]bool{}}
	for _, p := range pairs {
		a.kept[p.said] = true
	}
	for _, rg := range regions {
		for _, hw := range rg.Words {
			a.heard[gptlive.NormWord(hw.Word)] = true
			a.heardSpan = append(a.heardSpan, timelineSpan{
				start: rg.Region[0] + int64(math.Round(hw.Start*timelineRate)),
				end:   rg.Region[0] + int64(math.Round(hw.End*timelineRate)),
			})
		}
	}
	return a
}

// omittedBeside is the transcript words right before and right after said word m that Deepgram
// left out: no retained pair holds the word, and Deepgram heard its text nowhere in the session.
// A word the matching dropped as crossing another, or as occurring more than once, was heard, so
// it is not left out. In the D23d run of 2026-12-16 the transcript said "engine hum. Together"
// and Deepgram heard "engine together", and no "hum" anywhere: "hum" was left out before
// "together".
func (a *timelineAlignment) omittedBeside(m int) []string {
	var omitted []string
	for _, n := range []int{m - 1, m + 1} {
		if n >= 0 && n < len(a.said) && a.said[n].Norm != "" && !a.kept[n] && !a.heard[a.said[n].Norm] {
			omitted = append(omitted, a.said[n].Norm)
		}
	}
	return omitted
}

// wideClip is the re-listen's clip for Deepgram's word h, in a stream of n samples: its span
// widened by timelineRelistenWiden on each side, but not past the end of the retained match before
// it or the start of the one after it (never into the word's own span).
func (a *timelineAlignment) wideClip(h int, n int64) [2]int64 {
	span := a.heardSpan[h]
	start, end := span.start-timelineRelistenWiden, span.end+timelineRelistenWiden
	k := sort.Search(len(a.retained), func(k int) bool { return a.retained[k].heard >= h })
	if k > 0 {
		start = max(start, min(a.heardSpan[a.retained[k-1].heard].end, span.start))
	}
	after := k
	if after < len(a.retained) && a.retained[after].heard == h {
		after++
	}
	if after < len(a.retained) {
		end = min(end, max(a.heardSpan[a.retained[after].heard].start, span.end))
	}
	return [2]int64{max(0, start), min(n, end)}
}

// relistenOutside gives Deepgram again, for each measured word outside its window beside a word
// Deepgram left out (timelineWord.omitted), a wide clip around it (timelineWord.wide), alone.
// Deepgram can leave a word out of a region and stretch the next one's span over it: in the D23d
// run of 2026-12-16 it heard "engine together" for "engine hum. Together", and gave "together"
// the audio of "hum" and the pause after it, 105 ms before its window. The word is unknown
// (unknownReheard) and unattributed only when the wide clip holds the word itself, by normalised
// text alone, exactly once, and its audio there, re-timed to the stream and less the silent frames
// at its ends (sound, cut to the clip: clipSound), lies inside its window and more than one frame
// from the clip's start and end (nearEdge): positive evidence that its own audio is there, and
// that Deepgram's span for it was not its own. Heard otherwise (not at all, twice, or in any other
// spelling: a homophone, a clipped or numeral form), heard re-timed outside its window or near the
// clip's edge, or not answered, the word stays outside. A re-listen deepgram-relisten.json holds
// for the same clip, its bounds and the SHA-256 of its PCM, is read from there, not asked again;
// one for other audio at the same bounds is not used.
func relistenOutside(ctx context.Context, tr *timelineTrace, dg *timelineDeepgram, scored []timelineScored, pcm io.ReaderAt, sound []timelineSpan) error {
	path := filepath.Join(tr.dir, timelineRelistenFile)
	var kept []timelineRelisten
	switch data, err := os.ReadFile(path); {
	case err == nil:
		if err := json.Unmarshal(data, &kept); err != nil {
			return fmt.Errorf("%s: %w", timelineRelistenFile, err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	type clipKey struct {
		clip [2]int64
		sum  string
	}
	byClip := make(map[clipKey]timelineRelisten, len(kept))
	for _, rl := range kept {
		byClip[clipKey{rl.Clip, rl.SHA256}] = rl
	}
	asked := false
	for i := range scored {
		s := &scored[i]
		if !s.outside() || len(s.word.omitted) == 0 {
			continue
		}
		clip := s.word.wide
		audio := make([]byte, 2*(clip[1]-clip[0]))
		if _, err := pcm.ReadAt(audio, 2*clip[0]); err != nil {
			return fmt.Errorf("the primary stream: %w", err)
		}
		sum := sha256.Sum256(audio)
		key := clipKey{clip, hex.EncodeToString(sum[:])}
		rl, ok := byClip[key]
		if !ok {
			rl = timelineRelisten{Clip: clip, SHA256: key.sum, Words: []deepgramWord{}}
			words, err := dg.words(ctx, audio)
			if err != nil {
				rl.Error = err.Error()
			} else {
				rl.Words = words
				byClip[key], kept, asked = rl, append(kept, rl), true
			}
		}
		s.relisten = &rl
		if span, ok := rl.retimed(s.word.text, sound, audio); ok {
			s.retimed = &span
			if !rl.nearEdge(span) && s.window.Start <= span[0] && span[1] <= s.window.End {
				s.unknown, s.unattributed = unknownReheard, true
			}
		}
	}
	if !asked {
		return nil
	}
	data, err := json.Marshal(kept)
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", timelineRelistenFile, err)
	}
	return nil
}

// heard is how many of the re-listen's words are target, a normalised transcript word, by their
// normalised text alone.
func (rl *timelineRelisten) heard(target string) int {
	n := 0
	for _, w := range rl.Words {
		if gptlive.NormWord(w.Word) == target {
			n++
		}
	}
	return n
}

// relistenEdge is how near, in samples, a re-timed word may come to its clip's start or end (one
// 20 ms frame) and still be judged: nearer, the clip cannot show whether the word's audio goes on
// past its edge, as a word cut by the clip's start reads as starting there (a reviewer's probe on PR
// #294, round 4: a clip that started 5 ms into a frame), so the word stays outside.
const relistenEdge = timelineFrame

// nearEdge says whether span, a re-timed word in samples, lies within relistenEdge of the clip's
// start or end, the edge included.
func (rl *timelineRelisten) nearEdge(span [2]int64) bool {
	return span[0]-rl.Clip[0] <= relistenEdge || rl.Clip[1]-span[1] <= relistenEdge
}

// relistenSample is Deepgram's time t, in s from the clip's start, as a whole sample from it,
// rounded toward the clip's edge: down for a word's start, up for its end, so a word lands no
// farther from the edge than Deepgram put it, on the FAIL side. A reviewer's probe on PR #294, round 5:
// re-timed through ms, 0.02 s from a clip's start came to 480.00000000000011 samples, past the
// inclusive one-frame guard, and the word read as re-heard inside its window.
func relistenSample(t float64, up bool) int64 {
	if up {
		return int64(math.Ceil(t * timelineRate))
	}
	return int64(math.Floor(t * timelineRate))
}

// retimed is target's audio in the re-listen, on the primary stream, in whole samples: its one
// word in the clip, offset by the clip's start (relistenSample), less the silent frames at its
// ends within the clip (clipSound, audio being the clip's PCM16 LE): from the first frame that
// holds sound and ends after the word's start to the last one that begins before its end, never
// past the word. ok is false when the re-listen gave no answer, holds target other than exactly
// once, or holds only silence there.
func (rl *timelineRelisten) retimed(target string, sound []timelineSpan, audio []byte) (span [2]int64, ok bool) {
	if rl.Error != "" || rl.heard(target) != 1 {
		return span, false
	}
	for _, w := range rl.Words {
		if gptlive.NormWord(w.Word) != target {
			continue
		}
		start, end := rl.Clip[0]+relistenSample(w.Start, false), rl.Clip[0]+relistenSample(w.End, true)
		frames := clipSound(sound, rl.Clip, audio)
		first := sort.Search(len(frames), func(i int) bool { return frames[i].end > start })
		last := first - 1
		for i := first; i < len(frames) && frames[i].start < end; i++ {
			last = i
		}
		if last < first {
			return span, false
		}
		return [2]int64{max(start, frames[first].start), min(end, frames[last].end)}, true
	}
	return span, false
}

// clipSound is the frames of sound (in samples, in order) that overlap clip, each cut to the
// clip at sample precision: a frame that crosses the clip's start or end keeps its part inside the
// clip when that part holds a sample that is not zero (audio, the clip's PCM16 LE), and is left
// out when it holds none. A clip can start or end partway into a frame, as a retained match's edge
// need not fall on one; dropping such a frame whole would move the word's edge into the clip
// (a reviewer's probe on PR #294, round 4).
func clipSound(sound []timelineSpan, clip [2]int64, audio []byte) []timelineSpan {
	var out []timelineSpan
	for i := sort.Search(len(sound), func(i int) bool { return sound[i].end > clip[0] }); i < len(sound) && sound[i].start < clip[1]; i++ {
		f := timelineSpan{max(sound[i].start, clip[0]), min(sound[i].end, clip[1])}
		if f != sound[i] && !slices.ContainsFunc(audio[2*(f.start-clip[0]):2*(f.end-clip[0])], func(b byte) bool { return b != 0 }) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// reportTimelineRelistens reports each re-listen: the word, its audio and window, the words
// beside it Deepgram left out, the wide clip and what Deepgram heard there with its times, the
// word re-timed when heard once, and what that decided.
func reportTimelineRelistens(rep *timelineReport, scored []timelineScored) {
	for i := range scored {
		s := &scored[i]
		rl := s.relisten
		if rl == nil {
			continue
		}
		var heard []string
		for _, w := range rl.Words {
			heard = append(heard, fmt.Sprintf("%s %.2f-%.2f", w.Word, w.Start, w.End))
		}
		got := fmt.Sprintf("heard %q", strings.Join(heard, ", "))
		var outcome string
		switch n := rl.heard(s.word.text); {
		case rl.Error != "":
			got, outcome = "gave no answer ("+rl.Error+")", "it stays outside"
		case n == 0:
			outcome = "the word is not there: it stays outside"
		case n > 1:
			outcome = fmt.Sprintf("the word is there %d times: it stays outside", n)
		case s.retimed == nil:
			outcome = "the word is there only over silence: it stays outside"
		case s.unknown == unknownReheard:
			outcome = fmt.Sprintf("the word is there once, at %.3f to %.3f s, inside its window: unknown (%s)", samplesMS(s.retimed[0])/1000, samplesMS(s.retimed[1])/1000, unknownReheard)
		case s.window.Start <= s.retimed[0] && s.retimed[1] <= s.window.End:
			outcome = fmt.Sprintf("the word is there once, at %.3f to %.3f s, inside its window but within %d ms of the clip's edge, which cannot show its audio past it: it stays outside", samplesMS(s.retimed[0])/1000, samplesMS(s.retimed[1])/1000, relistenEdge/timelinePerMS)
		default:
			outcome = fmt.Sprintf("the word is there once, at %.3f to %.3f s, outside its window: it stays outside", samplesMS(s.retimed[0])/1000, samplesMS(s.retimed[1])/1000)
		}
		rep.printf("re-listen: %q (word %d) at %.3f to %.3f s, its window %.3f to %.3f s; Deepgram left out %q beside it; in %.3f to %.3f s alone Deepgram %s; %s",
			s.word.text, s.word.said, s.audioStart/timelineRate, s.audioEnd/timelineRate, samplesMS(s.window.Start)/1000, samplesMS(s.window.End)/1000,
			strings.Join(s.word.omitted, " "), samplesMS(rl.Clip[0])/1000, samplesMS(rl.Clip[1])/1000, got, outcome)
	}
}
