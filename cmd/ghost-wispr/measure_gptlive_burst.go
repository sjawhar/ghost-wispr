package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// The ways -burst sends an exchange's question to GPT-Live (openExchange).
const (
	// wayBurst is the unit's: the session opens at the question's wake word, and gets the tap's
	// replay and what queued while it connected at once, then the room live.
	wayBurst = "burst"
	// wayRealTime is -product's without -burst: the session opens first, and the question plays
	// into it in real time.
	wayRealTime = "real time"
)

// timelineWays is the ways -burst takes in turn, exchange by exchange, from the run's first.
var timelineWays = [...]string{wayBurst, wayRealTime}

// timelineBurstEnd is why each session of a -burst run but its last ended: its one exchange was
// done, and the next exchange opens a session of its own.
const timelineBurstEnd = "-burst opens a session for each exchange"

// timelineTapBuffer is how much room audio -burst writes to the tap at once: a microphone's
// buffer, 250 ms, which the tap's queue and replay count in (voice.Tap: tapQueue, Open).
const timelineTapBuffer = voice.TapRate / 4

// timelineWakeHeard is how long after its wake word starts the unit hears the wake, when its loop
// opens the tap with the replay from that word (supervisor.go wakeLocked, hearsFrom): on the Pi, with
// the acceptance runs' question.wav, whose first word starts 0.24 s in, voice_wake came 523,
// 1,490, 1,571 and 1,638 ms after the question began (run.tb849I9e's 3a-exchange-5d21380b,
// 1-control-exchange-c164baf0 and 1b-control-exchange-c164baf0, and s2-0a/after-273.log): 0.28
// to 1.40 s after the word's start, 1.29 s the median.
const timelineWakeHeard = 1290 * time.Millisecond

// timelineAsked is a question asked before its session opened: its index on the recorder and the
// stream's count when it began.
type timelineAsked struct {
	i     int
	start int64
}

// openExchange begins a -burst exchange on question q in a session of its own, in the next of the
// ways (timelineWays), and gives start the tap's stream as the session's room audio, as the unit's
// loop gives a new session at a wake (supervisor.go wakeLocked, Tap.OpenFrom). The burst way plays q into the
// tap before the session opens: timelineWakeHeard after q's first word, the wake word, began on
// the feeder's clock, the tap opens with the replay from that word's start, or up to a buffer before
// it (Tap.Open counts back from the newest buffer, the unit's OpenFrom from the word's own time, and
// both stop at 2 s), and the session opens with its stream, which queues what is said while the session
// connects, as the loop's does; GPT-Live gets the replay and the queue at once when the session
// starts (gptlive's pumpAudio), then the room live. The real-time way opens the tap with no
// replay, and the session, open first, gets q in real time (ask). It returns false at a stop.
func (p *timelinePlay) openExchange(run *timelineRun, q *timelineQuestionClip, start *voice.Start, wg *sync.WaitGroup) bool {
	p.way = timelineWays[run.exchanges%len(timelineWays)]
	run.exchanges++
	p.tap = voice.NewTap()
	p.tap.SetRate(timelineQuestionRate)
	p.tapSamples = timelineTapBuffer
	p.tapped.Store(true)
	if p.way == wayRealTime {
		start.Audio = p.tap.Open(0)
		return true
	}
	i, qstart := p.rec.questionStarted(q.name, q.kind)
	p.rec.recordWay(i, p.way, -1)
	p.asked = &timelineAsked{i: i, start: qstart}
	// The feeder plays q from its first step, counted from now, and the wake counts from now too:
	// a feeder handed q as startClip hands a clip could begin it a step late, and the wake with it
	// (Sol's review of PR #302, round 2).
	wg.Go(p.feeder(q.pcm))
	rate := time.Duration(cmp.Or(p.o.playRate, timelineQuestionRate))
	heard := time.Second*time.Duration(q.wakeStart)/rate + timelineWakeHeard*timelineQuestionRate/rate
	select {
	case <-time.After(heard):
	case <-p.stop:
		return false
	}
	start.Audio = p.tap.Open(timelineWakeHeard)
	return true
}

// startClip gives the feeder pcm to play, and returns once it has begun, or false at a stop.
func (p *timelinePlay) startClip(pcm []int16) bool {
	select {
	case p.clips <- pcm:
		return true
	case <-p.stop:
		return false
	}
}

// waitClip returns once the clip playing has played, or false at a stop.
func (p *timelinePlay) waitClip() bool {
	select {
	case <-p.clipDone:
		return true
	case <-p.stop:
		return false
	}
}

// recordWay records the way question i reached GPT-Live (-burst, -input-buffer), and with
// -input-buffer its exchange's number in the run (-1 for none).
func (r *timelineRecorder) recordWay(i int, way string, exchange int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.questions[i].way, r.questions[i].exchange = way, exchange
}

// timelineGuardFile is where a session keeps its own G-b's firings (gptlive.TraceGuard): the
// words each made unknown as the unit's session decides them, which the analysis's count of
// measured words only bounds from below.
const timelineGuardFile = "guard.jsonl"

// timelineGuardLine is one line of guard.jsonl: a firing's loud frame's end on the primary
// stream, the gap from the latest text to it, and how many words it made unknown.
type timelineGuardLine struct {
	FrameEnd int64 `json:"frame_end"`
	GapMS    int64 `json:"gap_ms"`
	Words    int   `json:"words"`
}

// writeTimelineGuards writes guard.jsonl in dir: one line per firing, in order.
func writeTimelineGuards(dir string, guards []gptlive.GuardFiring) error {
	var buf bytes.Buffer
	for _, g := range guards {
		data, err := json.Marshal(timelineGuardLine{FrameEnd: g.FrameEnd, GapMS: g.GapMS, Words: g.Words})
		if err != nil {
			return err
		}
		buf.Write(append(data, '\n'))
	}
	return os.WriteFile(filepath.Join(dir, timelineGuardFile), buf.Bytes(), 0o600)
}

// loadTimelineGuards reads guard.jsonl in dir, for a stream of n samples: the session's own
// firings, and whether the run kept them (a run kept before guard.jsonl did not). Each firing's
// frame must end on the stream and after the one above it: G-b looks for its next firing past its
// last (gptlive's decideDeliveryLocked, WindowRule.Guard), so a repeated line is no firing of a
// session, and counting it would add its words to the report's (Sol's review of PR #299, round 1).
func loadTimelineGuards(dir string, n int64) (guards []gptlive.GuardFiring, kept bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, timelineGuardFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	for k, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if len(line) == 0 { // G-b never fired
			continue
		}
		var g timelineGuardLine
		if err := json.Unmarshal(line, &g); err != nil {
			return nil, true, keptErrorf("%s line %d: %v", timelineGuardFile, k+1, err)
		}
		if g.FrameEnd <= 0 || g.FrameEnd > n || g.Words < 0 || len(guards) > 0 && g.FrameEnd <= guards[len(guards)-1].FrameEnd {
			return nil, true, keptErrorf("%s line %d: a firing at sample %d, %d words, is no firing on primary.pcm's %d samples after the line above it", timelineGuardFile, k+1, g.FrameEnd, g.Words, n)
		}
		guards = append(guards, gptlive.GuardFiring{FrameEnd: g.FrameEnd, GapMS: g.GapMS, Words: g.Words})
	}
	return guards, true, nil
}

// checkTimelineWays checks the ways a kept run's questions.jsonl files give, as the live run
// writes them: in a -burst run, each session's questions all take the way of its exchange, the
// ways in turn from the first session (timelineWays); in an -input-buffer run, each question its
// exchange's (checkBufferWays); in any other run, none, and no exchange number. A question whose
// way is lost or changed would leave the per-way pacing, or move to the other way's, with nothing
// else to show it (Sol's review of PR #299, round 1).
func checkTimelineWays(trs []*timelineTrace) error {
	if trs[0].inputBufferMS > 0 {
		return checkBufferWays(trs)
	}
	for k, tr := range trs {
		want, why := "", "a run kept without -burst or -input-buffer gives no way"
		if trs[0].burst {
			want = timelineWays[k%len(timelineWays)]
			why = fmt.Sprintf("a -burst run sends session %d's questions the %s way", k+1, want)
		}
		for j, q := range tr.questions {
			if q.way != want {
				return keptErrorf("%s line %d of session %d: way %q; %s", timelineQuestionsFile, j+1, k+1, q.way, why)
			}
			if q.exchange >= 0 {
				return keptErrorf("%s line %d of session %d: exchange %d; only an -input-buffer run numbers its exchanges", timelineQuestionsFile, j+1, k+1, q.exchange)
			}
		}
	}
	return nil
}
