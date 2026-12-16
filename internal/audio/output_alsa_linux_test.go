//go:build linux

package audio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// pcmRun is one stretch a fakePCM played without a stop: from start, the
// device takes a frame every 1/rate seconds from samples, and the room hears
// each inflight frames after the device took it.
type pcmRun struct {
	start      time.Time
	started    bool
	samples    []int16
	heard      int // frames the room heard: set when the run stops
	stopped    bool
	taken      int // frames a lockstep device took
	startClock int // the lockstep clock when the run started
}

// fakePCM is a mono ALSA playback PCM that plays in real time, as the
// Jabra's does: it holds up to buffer frames, starts once it holds that many
// (ALSA's start threshold), then takes rate frames a second, and a write waits
// while it is full. What it took is heard inflight frames later, as a USB
// device hears what the driver handed to USB: avail counts those frames free,
// delay counts them queued, and only what the device has not taken can be
// rewound. drop discards what it holds and what is in flight. A write after it
// ran dry reports an underrun, -EPIPE, until prepare. With noRewind it rewinds
// nothing, as a PCM that cannot.
type fakePCM struct {
	rate, buffer int
	inflight     int
	noRewind     bool
	// lockstep makes the device take frames only as writes need room, so its
	// time is the stream's, not the clock's (writei).
	lockstep bool

	mu    sync.Mutex
	runs  []*pcmRun
	clock int // frames a lockstep device has taken in all runs
	// fire, on a lockstep device, runs once from inside the write that takes
	// its clock to fireAt; firedAt is the clock then.
	fire    func()
	fireAt  int
	fired   bool
	firedAt int
	xrun    bool
	closed  bool
	xruns   int
	minHeld int // the fewest frames it held at a write once running: the headroom left
	// suspended makes a write report -ESTRPIPE, as after a system suspend,
	// until a resume or a prepare; resumes says a resume succeeds and loses
	// nothing, else the suspend stopped the device, cancelling what was in
	// flight as a USB speaker's driver does, and only a prepare, which
	// discards what it held, brings it back. suspendHeld is what it held
	// then, which its status reports: not what was in flight.
	suspended, resumes bool
	suspendHeld        int
	// delayFails and statusFails make those queries report -EIO;
	// dropProgress is how many frames a lockstep device plays between the
	// status a counted drop reads and the drop.
	delayFails, statusFails bool
	dropProgress            int
	// attributing makes a device that plays in real time weigh each underrun
	// against the host's delays: each look at the device first reads how
	// long each of the process's threads has waited on a run queue for a
	// processor (readWaits, readThreadWaits when nil). lastFull is the read
	// before the device was last left full, within a period, and causes holds
	// what each underrun found (attribute).
	attributing bool
	readWaits   func() (map[string]time.Duration, error)
	lastFull    threadWaits
	causes      []underrunCause
}

func newFakePCM(rate, buffer int) *fakePCM {
	return &fakePCM{rate: rate, buffer: buffer, runs: []*pcmRun{{}}, minHeld: buffer}
}

// consumed is how many frames of run the device has taken by now. The caller
// holds mu.
func (p *fakePCM) consumed(run *pcmRun, now time.Time) int {
	if run.stopped {
		return run.heard
	}
	if !run.started {
		return 0
	}
	if p.lockstep {
		return run.taken
	}
	return min(len(run.samples), int(int64(now.Sub(run.start))*int64(p.rate)/int64(time.Second)))
}

// heardBy is how many frames of run the room has heard by now. The caller
// holds mu.
func (p *fakePCM) heardBy(run *pcmRun, now time.Time) int {
	if run.stopped {
		return run.heard
	}
	return max(0, p.consumed(run, now)-p.inflight)
}

// stop ends run, killing what is in flight. The caller holds mu.
func (p *fakePCM) stop(run *pcmRun, now time.Time) {
	if !run.stopped {
		run.heard, run.stopped = p.heardBy(run, now), true
	}
}

// writei writes frames as ALSA's blocking writei does: as much as fits, then
// the rest as the device frees room, starting the device once it is full. In
// lockstep the device takes, at once, as many frames as the write needs room
// for: its time moves only with the writes, so a write that comes late,
// however late, finds the device where the last one left it.
func (p *fakePCM) writei(interleaved []int16, frames int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	written := 0
	for {
		if p.suspended {
			if written > 0 {
				return written
			}
			return -int(syscall.ESTRPIPE)
		}
		if p.xrun {
			if written > 0 {
				return written
			}
			return -int(syscall.EPIPE)
		}
		run := p.runs[len(p.runs)-1]
		var waits threadWaits
		if p.attributing {
			// The window's start: read before the clock that finds the
			// device full, so that a wait between the two lies in the window
			// an underrun weighs, not before it.
			waits = p.sampleWaits()
		}
		now := time.Now()
		held := len(run.samples) - p.consumed(run, now)
		if run.started && held == 0 && !p.lockstep {
			if p.attributing {
				// The window's end: read after the clock that times how long
				// the device ran dry, so that every wait before it counts.
				p.attribute(now.Sub(run.start.Add(time.Duration(len(run.samples))*time.Second/time.Duration(p.rate))), p.sampleWaits())
			}
			run.heard, run.stopped = len(run.samples), true // what was in flight plays out
			p.xrun = true
			p.xruns++
			continue
		}
		if run.started {
			p.minHeld = min(p.minHeld, held)
		}
		if fit := min(p.buffer-held, frames-written); fit > 0 {
			run.samples = append(run.samples, interleaved[written:written+fit]...)
			written += fit
			if !run.started && len(run.samples) >= p.buffer {
				run.start, run.started, run.startClock = now, true, p.clock
			}
			if p.attributing && held+fit >= p.buffer-p.rate*int(alsaPeriod/time.Millisecond)/1000 {
				// From here the mixer has the whole buffer's slack: an
				// underrun later is late by all of it.
				p.lastFull = waits
			}
		}
		if written == frames {
			return written
		}
		if p.lockstep {
			take := min(held, frames-written)
			run.taken += take
			p.clock += take
			if p.fire != nil && !p.fired && p.clock >= p.fireAt {
				p.fired, p.firedAt = true, p.clock
				p.mu.Unlock()
				p.fire()
				p.mu.Lock()
			}
			continue
		}
		wait := time.Duration(frames-written) * time.Second / time.Duration(p.rate)
		p.mu.Unlock()
		time.Sleep(wait)
		p.mu.Lock()
	}
}

// threadWaits is how long each of the process's threads, by thread id, had
// waited on a run queue for a processor when read (readThreadWaits); err
// says why they could not be read.
type threadWaits struct {
	byThread map[string]time.Duration
	err      error
}

// sampleWaits reads threadWaits with readWaits, or readThreadWaits when it
// is nil.
func (p *fakePCM) sampleWaits() threadWaits {
	read := p.readWaits
	if read == nil {
		read = readThreadWaits
	}
	byThread, err := read()
	return threadWaits{byThread: byThread, err: err}
}

// underrunCause is what an underrun found: how long the device had run dry
// when a write found it so, and how long the process's threads had waited in
// all on a run queue for a processor since the read before the device was
// last left full; err says that wait is not known.
type underrunCause struct {
	dry, waited time.Duration
	err         error
}

// mixers says the waits leave the underrun unexplained: they are known, and
// the threads waited less, in all, than the device ran dry. It is evidence,
// not proof (attribute): TestALSAOutputKeepsUpUnderLoad blames the mixer only
// for an unexplained underrun that repeats.
func (c underrunCause) mixers() bool {
	return c.err == nil && c.waited < c.dry
}

// attribute records an underrun, the device dry for dry, with the waits for
// a processor from the read before the device was last left full to end, a
// read taken after the clock that found the device dry. Every thread in end
// was read after that clock, and a thread's wait counts once it runs again,
// so the waits of every thread in end count, one begun since in full: the
// mixer runs, and so did each thread it waited on. A thread begun after the
// first read and gone before the end read is in neither, and its waits are
// lost (Sol's review of #282, round 3), as is a delay that is no wait for a
// processor, such as a hypervisor's steal. The caller holds mu.
func (p *fakePCM) attribute(dry time.Duration, end threadWaits) {
	cause := underrunCause{dry: dry, err: errors.Join(p.lastFull.err, end.err)}
	if p.lastFull.byThread == nil && cause.err == nil {
		cause.err = errors.New("no read of the waits before the device was last full")
	}
	for tid, w := range end.byThread {
		cause.waited += w - p.lastFull.byThread[tid] // a thread begun since counts from zero
	}
	for tid := range p.lastFull.byThread {
		if _, ok := end.byThread[tid]; !ok && cause.err == nil {
			cause.err = fmt.Errorf("thread %s exited before the underrun, so what it waited is not known", tid)
		}
	}
	p.causes = append(p.causes, cause)
}

// recover recovers as snd_pcm_recover does: an underrun by a prepare; a
// suspend by a resume, else by a prepare, which discards what the PCM held
// and still reports success.
func (p *fakePCM) recover(rc int) int {
	switch rc {
	case -int(syscall.EPIPE):
		return p.prepare()
	case -int(syscall.ESTRPIPE):
		if p.resume() >= 0 {
			return 0
		}
		return p.prepare()
	}
	return rc
}

// suspend suspends the PCM, as the system does: what it holds stays until a
// resume, or is lost to a prepare. A PCM that resumes plays on; one that
// cannot stopped, and what was in flight is lost with it.
func (p *fakePCM) suspend() {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.runs[len(p.runs)-1]
	now := time.Now()
	p.suspended, p.suspendHeld = true, len(run.samples)-p.consumed(run, now)
	if !p.resumes {
		run.heard, run.stopped = p.heardBy(run, now), true
	}
}

func (p *fakePCM) resume() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.suspended {
		return 0
	}
	if !p.resumes {
		return -int(syscall.ENOSYS)
	}
	p.suspended = false
	return 0
}

// status is one snapshot as the kernel's status gives it: a delay only while
// the PCM runs (zero before it starts, and when suspended or stopped), and
// what its buffer has free in every state. statusFails makes it fail.
func (p *fakePCM) status() pcmStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.statusLocked(time.Now())
}

func (p *fakePCM) statusLocked(now time.Time) pcmStatus {
	if p.statusFails {
		return pcmStatus{rc: -int(syscall.EIO)}
	}
	run := p.runs[len(p.runs)-1]
	if p.suspended {
		return pcmStatus{suspended: true, avail: p.buffer - p.suspendHeld}
	}
	st := pcmStatus{avail: p.buffer - (len(run.samples) - p.consumed(run, now))}
	if run.started && !run.stopped {
		st.running, st.delay = true, len(run.samples)-p.heardBy(run, now)
	}
	return st
}

func (p *fakePCM) avail() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.runs[len(p.runs)-1]
	return p.buffer - (len(run.samples) - p.consumed(run, time.Now()))
}

func (p *fakePCM) delay() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.delayFails {
		return 0, -int(syscall.EIO)
	}
	run := p.runs[len(p.runs)-1]
	now := time.Now()
	return len(run.samples) - p.heardBy(run, now), 0
}

func (p *fakePCM) rewindable() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.noRewind {
		return 0
	}
	run := p.runs[len(p.runs)-1]
	return len(run.samples) - p.consumed(run, time.Now())
}

// rewind takes back up to frames that the device has not taken, and reports
// how many it took back.
func (p *fakePCM) rewind(frames int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.noRewind {
		return 0
	}
	run := p.runs[len(p.runs)-1]
	n := min(frames, len(run.samples)-p.consumed(run, time.Now()))
	run.samples = run.samples[:len(run.samples)-n]
	return n
}

// dropAfterStatus reads one status snapshot, lets a lockstep device play
// dropProgress frames, and drops: it discards what it holds and what is in
// flight, and reports the time those frames took as the time between the two
// calls. In that time the room hears dropProgress more frames, of what was in
// flight, while the device takes as many from what it holds, if it holds any:
// a rewind may have taken all of that back.
func (p *fakePCM) dropAfterStatus() (pcmStatus, time.Duration, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	st := p.statusLocked(now)
	if st.rc < 0 {
		return st, 0, 0
	}
	run := p.runs[len(p.runs)-1]
	heard := p.heardBy(run, now)
	var between time.Duration
	if n := p.dropProgress; n > 0 && p.lockstep && run.started && !run.stopped {
		take := min(n, len(run.samples)-run.taken)
		run.taken += take
		p.clock += take
		run.heard, run.stopped = min(run.taken, heard+n), true
		between = time.Duration(n) * time.Second / time.Duration(p.rate)
	}
	p.stop(run, now)
	return st, between, 0
}

// prepare refuses a running PCM with -EBUSY, as the kernel does
// (snd_pcm_pre_prepare): a drop must stop it first.
func (p *fakePCM) prepare() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.runs[len(p.runs)-1]
	if run.started && !run.stopped {
		return -int(syscall.EBUSY)
	}
	if !run.stopped {
		run.heard, run.stopped = 0, true // a prepared PCM that never started played nothing
	}
	p.runs = append(p.runs, &pcmRun{})
	p.xrun, p.suspended = false, false
	return 0
}

func (p *fakePCM) close() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stop(p.runs[len(p.runs)-1], time.Now())
	p.closed = true
	return 0
}

func (p *fakePCM) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// heard calls fn with each frame the room has heard and the time it ended.
func (p *fakePCM) heard(fn func(sample int16, end time.Time)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, run := range p.runs {
		for i := range p.heardBy(run, now) {
			fn(run.samples[i], run.start.Add(time.Duration(i+1+p.inflight)*time.Second/time.Duration(p.rate)))
		}
	}
}

// heardInStreamTime calls fn, on a lockstep PCM, with each frame the room
// has heard and the device clock, in frames taken, when it was heard.
func (p *fakePCM) heardInStreamTime(fn func(sample int16, clock int)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, run := range p.runs {
		for i := range p.heardBy(run, time.Time{}) {
			fn(run.samples[i], run.startClock+i+p.inflight)
		}
	}
}

// cancelClock is the clock of a lockstep PCM when fire ran, and whether it
// ran.
func (p *fakePCM) cancelClock() (clock int, fired bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.firedAt, p.fired
}

// outputOnPCM is an Output on a fakePCM through the ALSA path, with the
// period and buffer the speaker opens on the device.
func outputOnPCM(t *testing.T, pcm *fakePCM, idle time.Duration) *Output {
	t.Helper()
	out := NewOutput(OutputConfig{IdleClose: idle, Open: func(string) (PlaybackStream, int, error) {
		return streamOn(pcm), pcm.rate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	return out
}

// streamOn is the speaker's stream on pcm, mono, with 10 ms periods.
func streamOn(pcm *fakePCM) *alsaStream {
	return newALSAStream(pcm, "fake", alsaParams{rate: pcm.rate, channels: 1, period: pcm.rate / 100, buffer: pcm.buffer})
}

// TestALSAOutputCancelSilencesTheVoiceWithin20ms fails if the room still
// hears the voice more than 20 ms after Cancel on the ALSA path, where the
// device holds alsaBuffer that it has not played, and a few milliseconds more
// are in flight to the speaker, as on USB, or if the chime, which plays on,
// is heard for more or fewer frames than it has:
//   - a PCM that rewinds takes back what the device holds: exactly the frames
//     ALSA took back play again without the voice;
//   - a PCM that cannot rewind drops what it holds instead;
//   - a PCM whose audio in flight would play on for more than the bound
//     after a rewind is dropped too, which cuts what is in flight: that plays
//     again too, without the voice, as the room would not hear it otherwise.
//
// The voice is positive and the chime negative, so that each sample tells
// which plays in it, the voice ducked under the chime included. The chime is
// a constant, so this counts its frames, under the voice's duck: it cannot
// tell a frame played twice from another lost, nor their order (Sol's review
// of #148 at fd1d2b6). TestACancelLosesNoneOfAnotherInputsAudio plays a ramp,
// and checks each frame once, in order, in the same cases.
//
// The device runs in lockstep and the Cancel comes from inside its write at
// 200 ms of its clock, so the time is the stream's, counted in frames from
// the Cancel to the last frame of the voice the room hears: a loaded machine
// slows the run but cannot stretch it.
func TestALSAOutputCancelSilencesTheVoiceWithin20ms(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inflight time.Duration
		noRewind bool
	}{
		{name: "rewind", inflight: 3 * time.Millisecond},
		{name: "no rewind, so drop", inflight: 3 * time.Millisecond, noRewind: true},
		{name: "rewind leaves too long a tail, so drop", inflight: 30 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcm := newFakePCM(48000, 48000*int(alsaBuffer/time.Millisecond)/1000)
			pcm.inflight, pcm.noRewind, pcm.lockstep = int(48*tc.inflight/time.Millisecond), tc.noRewind, true
			out := outputOnPCM(t, pcm, 100*time.Millisecond)
			pcm.fireAt, pcm.fire = 48000/5, func() { out.Cancel(InputVoice) }
			ctx := testContext(t)
			voice, chime := out.Begin(InputVoice, nil), out.Begin(InputChime, nil)
			// The voice's first audio is queued before anything else, so a
			// goroutine a loaded machine runs late cannot leave the voice
			// silent until the Cancel.
			if err := voice.Write(ctx, constant(48000, 20*time.Millisecond, 1000), mono48k); err != nil {
				t.Fatal(err)
			}
			go func() { _ = voice.WriteAll(ctx, constant(48000, 2*time.Second, 1000), mono48k) }()
			chimed := make(chan error, 1)
			go func() {
				err := chime.WriteAll(ctx, constant(48000, 500*time.Millisecond, -500), mono48k)
				if err == nil {
					err = chime.Drain(ctx)
				}
				chimed <- err
			}()
			if err := <-chimed; err != nil {
				t.Fatalf("the chime: %v", err)
			}
			waitFor(t, "the idle stream to close", pcm.isClosed)

			cancelled, fired := pcm.cancelClock()
			if !fired {
				t.Fatal("control: the device never reached the Cancel")
			}
			lastVoice, chimeFrames := -1, 0
			pcm.heardInStreamTime(func(sample int16, clock int) {
				switch {
				case sample == duckedUnderChime: // voice and chime
					lastVoice = clock
					chimeFrames++
				case sample == -500:
					chimeFrames++
				case sample > 0: // the voice, alone or going down
					lastVoice = clock
				}
			})
			if lastVoice < 0 {
				t.Fatal("control: the room never heard the voice")
			}
			heard := time.Duration(lastVoice+1-cancelled) * time.Second / 48000
			t.Logf("the voice was last heard %v of stream time after Cancel; the room heard %d frames of the chime", heard, chimeFrames)
			if heard > 20*time.Millisecond {
				t.Fatalf("the room heard the voice for %v of stream time after Cancel, want silence within 20 ms", heard)
			}
			if chimeFrames != 24000 {
				t.Fatalf("the room heard %d frames of the chime, want its 24000 (500 ms)", chimeFrames)
			}
		})
	}
}

// TestALSAOutputReportsWhatTheRoomHeardOfACancelledSpeech fails if, after a
// Cancel, a playback's Played and its speech's end event do not report what
// the device played of it: the drop keeps from the room only the audio the
// device still held. A Cancel just after the speech's last audio played, as a
// barge-in often lands, takes nothing off and does not mark the speech
// cancelled; a Cancel while the device holds the speech's end takes off what
// it held.
//
// The device runs in lockstep, the speech is queued before the stream opens,
// and the Cancel comes from inside the device's write at a point of its
// clock, so where the Cancel lands in the speech is the stream's, not the
// machine's. The idle close counts wall time, but it cannot come before the
// Cancel either: the stream closes only once the device holds nothing of the
// speech (Output.mix, quiet against queuedFrames), and that is first true in
// the write that takes the clock to the speech's end, inside which the first
// case's Cancel comes. A Cancel at a later clock would race the idle close,
// and a mixer a few milliseconds late would close the stream first.
func TestALSAOutputReportsWhatTheRoomHeardOfACancelledSpeech(t *testing.T) {
	for _, tc := range []struct {
		name      string
		at        int // the device clock, in frames, at the Cancel
		heard     time.Duration
		cancelled bool
	}{
		// The 100 ms speech is frames 0-4799; the device holds 3840, so it
		// has taken 960 when the speech's last frame is written, and 4800
		// once it has taken the speech's last frame.
		{name: "cancel after the speech played out", at: 4800, heard: 100 * time.Millisecond},
		{name: "cancel while the device holds its end", at: 1440, heard: 30 * time.Millisecond, cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcm := newFakePCM(48000, 48000*int(alsaBuffer/time.Millisecond)/1000)
			pcm.lockstep = true
			gate := make(chan struct{})
			out := NewOutput(OutputConfig{IdleClose: 100 * time.Millisecond, Open: func(string) (PlaybackStream, int, error) {
				<-gate
				return streamOn(pcm), pcm.rate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			pcm.fireAt, pcm.fire = tc.at, func() { out.Cancel(InputVoice) }
			ends := make(chan SpeechEvent, 4)
			defer out.OnSpeech(func(e SpeechEvent) {
				if !e.Started {
					ends <- e
				}
			})()
			ctx := testContext(t)
			pb := out.Begin(InputVoice, nil)
			if err := pb.WriteAll(ctx, constant(48000, 100*time.Millisecond, 1000), mono48k); err != nil {
				t.Fatal(err)
			}
			close(gate)
			var end SpeechEvent
			select {
			case end = <-ends:
			case <-time.After(5 * time.Second):
				t.Fatal("no end event")
			}
			waitFor(t, "the idle stream to close", pcm.isClosed)
			if _, fired := pcm.cancelClock(); !fired {
				t.Fatal("control: the device never reached the Cancel")
			}
			heardFrames := 0
			pcm.heardInStreamTime(func(s int16, _ int) {
				if s == 1000 {
					heardFrames++
				}
			})
			heard := time.Duration(heardFrames) * time.Second / 48000
			if heard != tc.heard {
				t.Fatalf("control: the room heard %v of the voice, want %v", heard, tc.heard)
			}
			if played := pb.Played(); played != heard {
				t.Fatalf("the playback reports %v played, the device played %v of it", played, heard)
			}
			if end.Played != heard || end.Cancelled != tc.cancelled {
				t.Fatalf("end event = %+v, want %v played (what the device played), cancelled %t", end, heard, tc.cancelled)
			}
		})
	}
}

// TestALSAOutputCancelKeepsAChimeLongerThanTheHistory fails if a Cancel on a
// device that granted a buffer longer than outputHistory loses the part of the
// chime beyond it: ALSA may grant more than the speaker asks for.
func TestALSAOutputCancelKeepsAChimeLongerThanTheHistory(t *testing.T) {
	pcm := newFakePCM(48000, 48000*150/1000) // 150 ms
	out := outputOnPCM(t, pcm, 100*time.Millisecond)
	ctx := testContext(t)
	voice, chime := out.Begin(InputVoice, nil), out.Begin(InputChime, nil)
	go func() { _ = voice.WriteAll(ctx, constant(48000, 2*time.Second, 1000), mono48k) }()
	chimed := make(chan error, 1)
	go func() {
		err := chime.WriteAll(ctx, constant(48000, 500*time.Millisecond, -500), mono48k)
		if err == nil {
			err = chime.Drain(ctx)
		}
		chimed <- err
	}()
	time.Sleep(250 * time.Millisecond)
	out.Cancel(InputVoice)
	if err := <-chimed; err != nil {
		t.Fatalf("the chime: %v", err)
	}
	waitFor(t, "the idle stream to close", pcm.isClosed)
	chimeFrames := 0
	pcm.heard(func(sample int16, _ time.Time) {
		if sample == duckedUnderChime || sample == -500 {
			chimeFrames++
		}
	})
	if chimeFrames != 24000 {
		t.Fatalf("the room heard %d frames of the chime, want each of its 24000 (500 ms) once", chimeFrames)
	}
}

// duckedUnderChime is a sample of the voice at 1000 ducked under the chime at
// -500.
var duckedUnderChime = int16(math.Round(1000*float64(duckGain))) - 500

// TestALSAStreamLogsWhetherItRewinds fails unless a stream says once, when
// its device first holds audio, whether a Cancel there rewinds or drops, so a
// run on the Jabra shows which it does.
func TestALSAStreamLogsWhetherItRewinds(t *testing.T) {
	for _, tc := range []struct {
		noRewind bool
		want     string
	}{
		{want: "rewind=true"},
		{noRewind: true, want: "rewind=false"},
	} {
		var logs strings.Builder
		var mu sync.Mutex
		original := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil)))
		pcm := newFakePCM(48000, 960)
		pcm.noRewind = tc.noRewind
		stream := streamOn(pcm)
		frame := make([]int16, 480)
		for range 4 {
			if err := stream.Write(frame); err != nil {
				t.Fatal(err)
			}
		}
		slog.SetDefault(original)
		mu.Lock()
		got := logs.String()
		mu.Unlock()
		if n := strings.Count(got, "speaker stream"); n != 1 || !strings.Contains(got, tc.want) {
			t.Errorf("a stream that rewinds: %t logged %q, want one speaker stream line with %s", !tc.noRewind, got, tc.want)
		}
	}
}

// TestALSAStreamLogsTheWayEachCancelTookBack fails unless each Cancel's take-
// back says whether it rewound or dropped: a device that rewinds, as the
// stream logs at open, can still leave more in flight than a period, and then
// the cancel drops, so only this line shows what the Jabra does.
//
// The device runs in lockstep: it takes frames only as the writes need room,
// so at the Cancel it has taken 960 frames and holds 960 however late the
// test's writes come. A device that plays in real time runs dry when a loaded
// machine wakes the test late, and a device restarted after the underrun holds
// only frames it has not played, which a Cancel rewinds.
func TestALSAStreamLogsTheWayEachCancelTookBack(t *testing.T) {
	for _, tc := range []struct {
		inflight int
		want     string
	}{
		{inflight: 144, want: "way=rewind"},
		{inflight: 1440, want: "way=drop"},
	} {
		var logs strings.Builder
		var mu sync.Mutex
		original := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil)))
		pcm := newFakePCM(48000, 960)
		pcm.inflight, pcm.lockstep = tc.inflight, true
		stream := streamOn(pcm)
		frame := make([]int16, 480)
		for range 4 {
			if err := stream.Write(frame); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := stream.Drop(); err != nil {
			t.Fatal(err)
		}
		slog.SetDefault(original)
		mu.Lock()
		got := logs.String()
		mu.Unlock()
		if n := strings.Count(got, "speaker cancel"); n != 1 || !strings.Contains(got, tc.want) {
			t.Errorf("a cancel with %d frames in flight logged %q, want one speaker cancel line with %s", tc.inflight, got, tc.want)
		}
	}
}

// TestALSAOutputKeepsUpUnderLoad measures underruns on the ALSA path with
// the period and buffer the speaker uses, under load like the Pi's: four
// processors, two of them kept busy making garbage for the collector, while
// a 24 kHz voice is resampled and mixed with a chime for three seconds. It
// counts each underrun until the Output closes the stream, as the Pi's
// playback check counts the speaker's underrun lines: each is a click in the
// room.
//
// The model holds only on a host that runs the process's threads when they
// are ready, as the Pi's four processors do. A host that keeps them waiting
// for a processor (two processors shared with busy loops, or with other
// packages' tests) can make the mixer late by itself. So the device weighs
// each underrun (fakePCM.attribute) against how long all the process's
// threads waited on a run queue, in all, since the device was last full
// (/proc/self/task/*/schedstat). Since then the mixer has been late by the
// buffer's slack and by the time the device ran dry; when the threads waited
// at least that long, the host can have made the underrun, which is UNKNOWN.
// The mixer thread's own waits are not enough: on two processors shared with
// ten busy loops, 11 of 104 underruns came with it waiting less than a period
// and the other threads far longer than the device ran dry (INFRA-1027).
//
// The waits are evidence, not proof: they miss a thread begun and gone
// between the two reads, and any delay that is no wait for a processor. So
// an underrun they leave unexplained fails the test only if it repeats: the
// same audio plays again under the same load, and the test fails only when
// that run too has an underrun the waits leave unexplained. One run's alone
// skips as UNKNOWN, with its numbers, as does any underrun the waits explain
// or whose waits could not be read. A mixer that cannot keep up fails both
// runs; a host transient that the waits miss fails the test only if it comes
// again in the second run. A run with no underrun passes however loaded the
// host was. The authority for "no clicks" is the Pi's own playback check
// (deploy/pi/accept-voice.sh playback-cancel), which fails on any underrun
// the speaker logs.
func TestALSAOutputKeepsUpUnderLoad(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	var stop atomic.Bool
	var busy sync.WaitGroup
	for range 2 {
		busy.Add(1)
		go func() {
			defer busy.Done()
			var keep [][]byte
			for !stop.Load() {
				keep = append(keep, make([]byte, 64<<10))
				if len(keep) > 64 {
					keep = keep[:0]
				}
			}
		}()
	}
	defer func() { stop.Store(true); busy.Wait() }()

	first := playKeepingUp(t, 1)
	if first.xruns == 0 {
		return
	}
	if first.unexplained() == 0 {
		t.Skipf("UNKNOWN: %d underruns, each while the host kept this process's threads waiting for a processor, in all, at least as long as the device ran dry, or with its waits unread: the host can have made them", first.xruns)
	}
	second := playKeepingUp(t, 2)
	if second.unexplained() == 0 {
		t.Skipf("UNKNOWN: run 1 had %d underruns the waits leave unexplained; the same audio played again under the same load had %d underruns, none of them unexplained: a host delay the waits miss can have made run 1's", first.unexplained(), second.xruns)
	}
	t.Errorf("the mixer did not keep up: run 1 had %d underruns and run 2 %d that the threads' waits for a processor leave unexplained (above)", first.unexplained(), second.unexplained())
}

// keepUpRun is one play of TestALSAOutputKeepsUpUnderLoad's audio: the
// underruns the device counted and what each found (fakePCM.attribute).
type keepUpRun struct {
	xruns  int
	causes []underrunCause
}

// unexplained counts the run's underruns whose waits are known and shorter,
// in all, than the device ran dry (underrunCause.mixers).
func (r keepUpRun) unexplained() int {
	n := 0
	for _, c := range r.causes {
		if c.mixers() {
			n++
		}
	}
	return n
}

// playKeepingUp plays three seconds of a 24 kHz voice and a 48 kHz chime
// through an Output on a fake ALSA device with the speaker's period and
// buffer, until the Output closes the idle stream, and logs each underrun as
// run n's.
func playKeepingUp(t *testing.T, n int) keepUpRun {
	t.Helper()
	pcm := newFakePCM(48000, 48000*int(alsaBuffer/time.Millisecond)/1000)
	pcm.attributing = true
	out := outputOnPCM(t, pcm, 100*time.Millisecond)
	ctx := testContext(t)
	voice, chime := out.Begin(InputVoice, nil), out.Begin(InputChime, nil)
	done := make(chan error, 2)
	go func() {
		done <- voice.WriteAll(ctx, sine(24000, 3*time.Second, 440, 8000), AudioFormat{SampleRate: 24000, Channels: 1})
	}()
	go func() { done <- chime.WriteAll(ctx, sine(48000, 3*time.Second, 880, 4000), mono48k) }()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for _, pb := range []*Playback{voice, chime} {
		if err := pb.Drain(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// The stream closes once it has played only silence for the idle time:
	// every write the mixer made to it is in.
	waitFor(t, "the speaker's stream to close", pcm.isClosed)
	frames := 0
	pcm.heard(func(int16, time.Time) { frames++ })
	if frames < 3*48000-pcm.buffer {
		t.Fatalf("control: run %d: the device played %d frames, want the three seconds of audio", n, frames)
	}
	pcm.mu.Lock()
	run := keepUpRun{xruns: pcm.xruns, causes: slices.Clone(pcm.causes)}
	headroom := time.Duration(pcm.minHeld) * time.Second / time.Duration(pcm.rate)
	pcm.mu.Unlock()
	t.Logf("run %d: underruns: %d; least audio the device held at a write: %v of %v", n, run.xruns, headroom, alsaBuffer)
	if len(run.causes) != run.xruns {
		t.Fatalf("control: run %d: %d underruns, %d of them weighed", n, run.xruns, len(run.causes))
	}
	for i, c := range run.causes {
		switch {
		case c.err != nil:
			t.Logf("run %d, underrun %d: the device ran dry for %v; the waits are not known: %v", n, i+1, c.dry, c.err)
		case c.mixers():
			t.Logf("run %d, underrun %d: the device ran dry for %v, longer than the %v this process's threads waited in all for a processor since it was last full: unexplained", n, i+1, c.dry, c.waited)
		default:
			t.Logf("run %d, underrun %d: the device ran dry for %v; since it was last full this process's threads waited %v in all for a processor", n, i+1, c.dry, c.waited)
		}
	}
	return run
}

// TestAnUnderrunCountsEveryWaitBeforeItsClock fails if the waits an underrun
// is weighed against stop at a read taken before the clock that times how
// long the device ran dry. A mixer thread preempted between that read and the
// clock waits for a processor all the while the device runs dry: the host
// made the underrun, which must not read as the mixer's (Sol's review of
// #282, round 2, measured 1.19 s of such a wait left out of a 1.14 s dry
// spell). The thread's waits come from scriptedWaits, as a schedstat that
// counts the wait once the thread runs again. The control puts the same delay
// in the same place with no wait counted, as a mixer slow on its own
// processor: that underrun is the mixer's. The device's 200 ms buffer leaves
// the test's own scheduling that much room before the dry spell's start.
func TestAnUnderrunCountsEveryWaitBeforeItsClock(t *testing.T) {
	const buffer, stall = 200 * time.Millisecond, 500 * time.Millisecond
	for _, tc := range []struct {
		name      string
		preempted bool
	}{
		{name: "a wait between the read and the clock", preempted: true},
		{name: "control: the same delay on the mixer's own processor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits := &scriptedWaits{}
			pcm := newFakePCM(48000, 48000*int(buffer/time.Millisecond)/1000)
			pcm.attributing, pcm.readWaits = true, waits.read
			fill := make([]int16, pcm.buffer)
			if n := pcm.writei(fill, len(fill)); n != len(fill) {
				t.Fatalf("control: the fill wrote %d of %d frames", n, len(fill))
			}
			waits.after(stall, tc.preempted)
			frame := make([]int16, 480)
			if n := pcm.writei(frame, len(frame)); n != -int(syscall.EPIPE) {
				t.Fatalf("the write after the %v delay = %d, want an underrun (-EPIPE)", stall, n)
			}
			pcm.mu.Lock()
			causes := slices.Clone(pcm.causes)
			pcm.mu.Unlock()
			if len(causes) != 1 || causes[0].err != nil {
				t.Fatalf("causes %+v, want one underrun whose waits were read", causes)
			}
			c := causes[0]
			if c.dry < stall-buffer {
				t.Fatalf("control: the device ran dry for %v, want at least the %v the delay outlasted its buffer", c.dry, stall-buffer)
			}
			switch {
			case tc.preempted && (c.waited < stall || c.mixers()):
				t.Errorf("an underrun the host made: the device ran dry for %v, the threads waited %v (mixer's: %t); want the %v wait counted, and not the mixer's", c.dry, c.waited, c.mixers(), stall)
			case !tc.preempted && !c.mixers():
				t.Errorf("control: the mixer's own delay ran the device dry for %v with %v of waits, and did not read as the mixer's", c.dry, c.waited)
			}
		})
	}
}

// scriptedWaits reads one thread's wait for a processor as the test sets it
// (fakePCM.readWaits). after(d, preempted) makes the next read return the
// count it has, and then take d before it returns, as a thread does that
// loses its processor just after the read: preempted counts d into the wait
// that later reads return, as schedstat does once the thread runs again; else
// the thread spent d on its own processor, and no wait counts.
type scriptedWaits struct {
	mu        sync.Mutex
	waited    time.Duration
	delay     time.Duration
	preempted bool
}

func (s *scriptedWaits) after(d time.Duration, preempted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delay, s.preempted = d, preempted
}

func (s *scriptedWaits) read() (map[string]time.Duration, error) {
	s.mu.Lock()
	got, delay := s.waited, s.delay
	if s.preempted {
		s.waited += delay
	}
	s.delay, s.preempted = 0, false
	s.mu.Unlock()
	time.Sleep(delay)
	return map[string]time.Duration{"1": got}, nil
}

// readThreadWait reads how long the thread whose schedstat is at path has
// waited on a run queue for a processor: the file's second field, in
// nanoseconds.
func readThreadWait(path string) (time.Duration, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) != 3 {
		return 0, fmt.Errorf("%s holds %q, not a run time, a run delay and a count", path, data)
	}
	ns, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return time.Duration(ns), nil
}

// readThreadWaits reads readThreadWait for each thread of this process.
func readThreadWaits() (map[string]time.Duration, error) {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return nil, err
	}
	waits := make(map[string]time.Duration, len(tasks))
	for _, task := range tasks {
		w, err := readThreadWait("/proc/self/task/" + task.Name() + "/schedstat")
		if errors.Is(err, fs.ErrNotExist) {
			continue // the thread has exited
		}
		if err != nil {
			return nil, err
		}
		waits[task.Name()] = w
	}
	if len(waits) == 0 {
		return nil, errors.New("/proc/self/task lists no thread with a schedstat")
	}
	return waits, nil
}

// TestALSAStreamLogsEveryUnderrunItRecoversFrom fails if a write after an
// underrun gives up instead of preparing the PCM and playing on, or if the
// underrun is not counted, or if any underrun goes unlogged. The Pi's
// playback check reads these lines: a reader of /proc/asound can miss a short
// underrun between its polls, so the count it trusts is the one each line
// carries.
func TestALSAStreamLogsEveryUnderrunItRecoversFrom(t *testing.T) {
	var logs strings.Builder
	var mu sync.Mutex
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil)))
	defer slog.SetDefault(original)

	pcm := newFakePCM(48000, 960) // two writes fill it and start it
	stream := streamOn(pcm)
	frame := make([]int16, 480)
	for i := range frame {
		frame[i] = 7
	}
	for run := range 3 {
		for range 2 {
			if err := stream.Write(frame); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(50 * time.Millisecond) // the device runs dry
		if err := stream.Write(frame); err != nil {
			t.Fatalf("a write after underrun %d = %v, want it to recover and play", run+1, err)
		}
		if got := stream.underruns(); got != run+1 {
			t.Fatalf("underruns counted = %d, want %d", got, run+1)
		}
	}
	mu.Lock()
	got := logs.String()
	mu.Unlock()
	if n := strings.Count(got, `msg="speaker underrun"`); n != 3 {
		t.Errorf("3 underruns logged %d lines, want one each: %q", n, got)
	}
	for _, want := range []string{"underruns=1", "underruns=2", "underruns=3", "device=fake"} {
		if !strings.Contains(got, want) {
			t.Errorf("the underrun lines lack %s: %q", want, got)
		}
	}
}

// TestOutputPlaysThroughALSAWithoutPortAudio fails if the speaker needs
// PortAudio to play. PortAudio's initialization opens every capture PCM, the
// Jabra's microphone included, so it runs only inside a microphone start,
// under a red light: a unit restarted paused has none, and the speaker must
// still speak (A8). It plays through ALSA's null PCM here, as it plays through
// the Jabra's playback PCM on the unit, and counts PortAudio's
// initializations, which must be none. The null PCM never makes a write wait,
// so the Output must keep itself to real time: it runs at most outputAhead
// ahead.
func TestOutputPlaysThroughALSAWithoutPortAudio(t *testing.T) {
	originalInitialize := paInitialize
	t.Cleanup(func() { paInitialize = originalInitialize })
	var initialized atomic.Int32
	paInitialize = func() error { initialized.Add(1); return nil }
	out := NewOutput(OutputConfig{Device: "null"})
	t.Cleanup(func() { _ = out.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	began := time.Now()
	pb := out.Begin(InputVoice, nil)
	if err := pb.WriteAll(ctx, constant(16000, 300*time.Millisecond, 1000), AudioFormat{SampleRate: 16000, Channels: 1}); err != nil {
		t.Fatalf("WriteAll through ALSA = %v, want it played", err)
	}
	if err := pb.Drain(ctx); err != nil {
		t.Fatalf("Drain through ALSA = %v, want it played", err)
	}
	if played := pb.Played(); played != 300*time.Millisecond {
		t.Fatalf("played %v, want 300 ms", played)
	}
	if took := time.Since(began); took < 300*time.Millisecond-outputAhead-outputFrame {
		t.Fatalf("300 ms of audio played in %v: the Output ran ahead of real time", took)
	}
	if n := initialized.Load(); n != 0 {
		t.Fatalf("the speaker initialized PortAudio %d times to play, want none", n)
	}
	// Control: the count sees an initialization.
	if err := InitializePortAudio(); err != nil || initialized.Load() != 1 {
		t.Fatalf("control: InitializePortAudio = %v, counted %d initializations, want 1", err, initialized.Load())
	}
}

// stoppedLevel is the level of the input a Cancel stops in the tests that
// read which frames of another input the room heard: that input is a ramp,
// 1, 2, 3 ..., below it, so each heard sample is the ramp's value, plus
// stoppedLevel while the stopped input played with it.
const stoppedLevel = 16384

// rampPCM is n frames of the ramp 1, 2, ... n, 48 kHz mono PCM16.
func rampPCM(n int) []byte {
	s := make([]int16, n)
	for i := range s {
		s[i] = int16(i + 1)
	}
	return pcm16Bytes(s)
}

// rampHeard is the ramp's values the room heard, in order.
func rampHeard(pcm *fakePCM) []int {
	var got []int
	pcm.heardInStreamTime(func(sample int16, _ int) {
		v := int(sample)
		if v >= stoppedLevel {
			v -= stoppedLevel
		}
		if v > 0 {
			got = append(got, v)
		}
	})
	return got
}

// wantRamp fails t unless got is the ramp 1, 2, ... n: each frame once, in
// order.
func wantRamp(t *testing.T, got []int, n int) {
	t.Helper()
	for i, v := range got {
		if v != i+1 {
			t.Fatalf("the room's frame %d of the ramp is its %d, want %d: %d frames heard, want each of %d once, in order", i, v, i+1, len(got), n)
		}
	}
	if len(got) != n {
		t.Fatalf("the room heard %d frames of the ramp, want each of its %d once, in order", len(got), n)
	}
}

// twistPCM is a fakePCM with what the plain one lacks: writes of at most
// partial frames; a hook after its first write that takes audio; with
// resuspend, a second suspend right after the first recovery's prepare, while
// the Output replays; with split, a device that plays split frames between
// a delay query and the next avail query, then suspends, as a pause of the
// process between two queries would let it; with statusAt, a suspend just
// before the first status read once the device's clock reaches statusAt,
// after a write the PCM took whole; and with dropSuspend, a suspend just
// before a drop's status read, after the delay a Cancel reads, which also
// ends a status failure.
type twistPCM struct {
	*fakePCM
	partial     int
	afterFirst  func()
	wrote       bool
	resuspend   bool
	replayed    int // writes since the first recovery's prepare, with resuspend
	rearmed     bool
	split       int
	splitArmed  bool
	splitDone   bool
	statusAt    int
	dropSuspend bool
}

func (p *twistPCM) status() pcmStatus {
	p.mu.Lock()
	armed := p.statusAt > 0 && !p.fired && p.clock >= p.statusAt
	if armed {
		p.fired, p.firedAt = true, p.clock
	}
	p.mu.Unlock()
	if armed {
		p.suspend()
	}
	return p.fakePCM.status()
}

func (p *twistPCM) dropAfterStatus() (pcmStatus, time.Duration, int) {
	if p.dropSuspend {
		p.dropSuspend = false
		p.mu.Lock()
		p.statusFails = false
		p.mu.Unlock()
		p.suspend()
	}
	return p.fakePCM.dropAfterStatus()
}

func (p *twistPCM) writei(s []int16, n int) int {
	if p.partial > 0 {
		n = min(n, p.partial)
	}
	rc := p.fakePCM.writei(s, n)
	if rc > 0 && !p.wrote {
		p.wrote = true
		if p.afterFirst != nil {
			p.afterFirst()
		}
	}
	if rc > 0 && p.rearmed && p.replayed >= 0 {
		// The second write of the replay: the PCM's buffer, just prepared,
		// takes all the replay without the device playing any, so a suspend
		// on the device's clock would come only after the replay returned.
		if p.replayed++; p.replayed == 2 {
			p.replayed = -1
			p.suspend()
		}
	}
	return rc
}

func (p *twistPCM) prepare() int {
	rc := p.fakePCM.prepare()
	if rc >= 0 && p.resuspend && !p.rearmed {
		p.rearmed = true
	}
	return rc
}

func (p *twistPCM) delay() (int, int) {
	d, rc := p.fakePCM.delay()
	p.mu.Lock()
	p.splitArmed = p.split > 0 && !p.splitDone && p.clock >= 960 && !p.suspended
	p.mu.Unlock()
	return d, rc
}

func (p *twistPCM) avail() int {
	p.mu.Lock()
	armed := p.splitArmed
	p.splitArmed = false
	if armed {
		run := p.runs[len(p.runs)-1]
		n := min(p.split, len(run.samples)-run.taken)
		run.taken += n
		p.clock += n
		p.splitDone = true
	}
	p.mu.Unlock()
	avail := p.fakePCM.avail()
	if armed {
		p.suspend()
		p.mu.Lock()
		p.fired = true
		p.mu.Unlock()
	}
	return avail
}

// TestACancelLosesNoneOfAnotherInputsAudio fails if a Cancel of one input
// loses, repeats or reorders a frame of another input, which plays on, as a
// Cancel of the chime alone must not touch the voice. With 30 ms in flight to
// the speaker, or a PCM that cannot rewind, the stream drops the PCM, which
// also cuts what is in flight: that plays again, from the drop's own count of
// what it cut, less what the device played before the drop (Sol's reviews of
// #133 at 4b7f919, all 960 frames of the voice lost, and of #148 at c96723a:
// a delay read before the device played 96 more frames repeated them). Before
// the PCM starts its status reports no delay, so the drop counts what its
// buffer holds (Sol's review of #148 at fd1d2b6: 480 frames lost). When the
// stream cannot read the delay or the status to count a drop by, it drops
// nothing, and what it could not take back plays out, also when the stream
// would close the moment it is quiet (Sol's review of #148 at fd1d2b6: the
// idle close cut 960 frames). A system suspend after the delay was read and
// before the drop's status cancelled what was in flight, which the drop and
// its prepare hide from the next write's recovery, so the drop counts it too
// (Sol's review of #148 at 9b80022: 1,440 frames lost); when that count is
// unknown the stream fails, so the Drain reports an error, rather than play
// on with audio gone. The 3 ms case rewinds.
func TestACancelLosesNoneOfAnotherInputsAudio(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		inflight                time.Duration
		noRewind                bool
		progress                int
		delayFails, statusFails bool
		idle                    time.Duration // IdleClose: 100 ms if 0
		prepared                bool          // the Cancel comes after the first write, before the PCM starts
		dropSuspend             bool          // suspended before the drop's status, which a status failure ends
		frames                  int           // the kept input's frames: 4800 if 0
	}{
		{name: "rewind, 3 ms in flight", inflight: 3 * time.Millisecond},
		{name: "no rewind, so drop", inflight: 3 * time.Millisecond, noRewind: true},
		{name: "30 ms in flight, so drop", inflight: 30 * time.Millisecond},
		{name: "30 ms in flight, the device plays 96 frames before the drop", inflight: 30 * time.Millisecond, progress: 96},
		{name: "30 ms in flight, the delay query fails", inflight: 30 * time.Millisecond, delayFails: true},
		{name: "30 ms in flight, the delay query fails, and the stream closes once quiet", inflight: 30 * time.Millisecond, delayFails: true, idle: time.Nanosecond},
		{name: "30 ms in flight, the status query fails", inflight: 30 * time.Millisecond, statusFails: true},
		{name: "no rewind, cancelled before the PCM starts", noRewind: true, prepared: true},
		{name: "30 ms in flight, suspended before the drop's status", inflight: 30 * time.Millisecond, dropSuspend: true},
		// A 200 ms speech, the most the input queues: the mixer has taken
		// 5280 of its frames at the Cancel, so it still plays when the drop
		// fails the stream.
		{name: "30 ms in flight, suspended before the drop's status, in flight not counted", inflight: 30 * time.Millisecond, statusFails: true, dropSuspend: true, frames: 9600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcm := newFakePCM(48000, 48000*int(alsaBuffer/time.Millisecond)/1000)
			pcm.inflight, pcm.lockstep, pcm.noRewind, pcm.dropProgress = int(48*tc.inflight/time.Millisecond), true, tc.noRewind, tc.progress
			p := &twistPCM{fakePCM: pcm, dropSuspend: tc.dropSuspend}
			gate := make(chan struct{})
			out := NewOutput(OutputConfig{IdleClose: cmp.Or(tc.idle, 100*time.Millisecond), Open: func(string) (PlaybackStream, int, error) {
				<-gate
				return newALSAStream(p, "fake", alsaParams{rate: pcm.rate, channels: 1, period: pcm.rate / 100, buffer: pcm.buffer}), pcm.rate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			cancelled := make(chan struct{})
			cancel := func() {
				pcm.mu.Lock()
				pcm.delayFails, pcm.statusFails = tc.delayFails, tc.statusFails
				pcm.mu.Unlock()
				out.Cancel("stopped")
				close(cancelled)
			}
			if tc.prepared {
				p.afterFirst = cancel
			} else {
				pcm.fireAt, pcm.fire = 1000, cancel
			}
			ctx := testContext(t)
			kept := out.Begin("kept", nil)
			if err := kept.WriteAll(ctx, rampPCM(max(tc.frames, 4800)), mono48k); err != nil {
				t.Fatal(err)
			}
			if err := out.Begin("stopped", nil).WriteAll(ctx, constant(48000, 200*time.Millisecond, stoppedLevel), mono48k); err != nil {
				t.Fatal(err)
			}
			close(gate)
			probeWait(t, cancelled, "the Cancel")
			err := kept.Drain(ctx)
			if tc.dropSuspend && tc.statusFails {
				if err == nil {
					t.Fatal("the kept input drained with no error, though the loss of its audio could not be counted")
				}
				return
			}
			if err != nil {
				t.Fatalf("the kept input's Drain: %v", err)
			}
			waitFor(t, "the idle stream to close", pcm.isClosed)
			wantRamp(t, rampHeard(pcm), 4800)
		})
	}
}

// TestASuspendTheSpeakerCannotResumeFromLosesNoAudio fails if a suspend of
// the PCM, as of the system, loses, repeats or reorders audio: a PCM that
// cannot resume is prepared, which discards what it holds, and the stream
// went on as after a lossless recovery (Sol's review of #133 at 4b7f919: the
// room heard 1,440 of a speech's 4,800 frames). What it held, and what was
// in flight to a USB speaker, which the suspend cancels and the status no
// longer counts (Sol's review of #148 at c96723a: 144 frames lost), plays
// again from the Output's history, also through writes the PCM takes in part
// and a second suspend while it replays. What is in flight comes from one
// status snapshot: a pause between a delay query and an avail query must not
// count heard audio as in flight (Sol's review of #148 at fd1d2b6: 960 frames
// repeated). An input begun during the suspend, which played nothing yet,
// must not stop it (Sol's review of #148 at c96723a: a division by zero).
// When the status, or the last in-flight count, could not be read, the loss
// is unknown, and the stream fails, so the speech's Drain reports an error,
// rather than play on with audio gone (Sol's review of #148 at fd1d2b6: 144
// frames lost). A suspend after a write the PCM took whole, before the
// stream reads what is in flight, leaves the last count, which the suspended
// status no longer gives (Sol's review of #148 at 9b80022: 1,440 frames
// lost). The controls resume, and lose nothing.
func TestASuspendTheSpeakerCannotResumeFromLosesNoAudio(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		resumes, statusFails bool
		inflightFails        bool // the status fails until the suspend
		inflight             int
		begin                bool
		partial              int
		resuspend            bool
		split                int
		frames               int  // the speech's frames: 4800 if 0
		afterWrite           bool // suspended after a whole write, before its status
	}{
		{name: "it resumes", resumes: true},
		{name: "it resumes, suspended after a whole write", resumes: true, inflight: 1440, afterWrite: true},
		{name: "it cannot resume"},
		{name: "it cannot resume, 144 frames in flight", inflight: 144},
		{name: "it cannot resume, 144 frames in flight, 960 played between two queries", inflight: 144, split: 960},
		{name: "it cannot resume, 1440 frames in flight, suspended after a whole write", inflight: 1440, afterWrite: true},
		{name: "it cannot resume, an input begun during the suspend", begin: true},
		{name: "it cannot resume, writes of 137 frames", partial: 137},
		// Suspended at the replay's second write, so part of the replay is
		// left to write again: suspended on the device's clock, it came only
		// once the replay had returned (Sol's review of #148 at 9b80022).
		{name: "it cannot resume, and is suspended again while the Output replays", resuspend: true},
		// A 200 ms speech, the most the input queues: the mixer has taken
		// 5280 of its frames at the suspend, so the speech still plays.
		{name: "it cannot resume, its status fails", statusFails: true, frames: 9600},
		{name: "it cannot resume, 144 frames in flight, not counted", inflight: 144, inflightFails: true, frames: 9600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcm := newFakePCM(48000, 48000*int(alsaBuffer/time.Millisecond)/1000)
			pcm.lockstep, pcm.resumes, pcm.inflight, pcm.statusFails = true, tc.resumes, tc.inflight, tc.inflightFails
			p := &twistPCM{fakePCM: pcm, partial: tc.partial, resuspend: tc.resuspend, split: tc.split}
			gate := make(chan struct{})
			out := NewOutput(OutputConfig{IdleClose: 100 * time.Millisecond, Open: func(string) (PlaybackStream, int, error) {
				<-gate
				return newALSAStream(p, "fake", alsaParams{rate: pcm.rate, channels: 1, period: pcm.rate / 100, buffer: pcm.buffer}), pcm.rate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			// The speech is frames 0, 1, ...; at the device's frame 1440 it
			// holds the next 3840.
			if tc.afterWrite {
				p.statusAt = 1440
			} else {
				pcm.fireAt, pcm.fire = 1440, func() {
					pcm.mu.Lock()
					pcm.statusFails = tc.statusFails
					pcm.mu.Unlock()
					pcm.suspend()
					if tc.begin {
						out.Begin("late", nil)
					}
				}
			}
			ctx := testContext(t)
			pb := out.Begin(InputVoice, nil)
			frames := max(tc.frames, 4800)
			if err := pb.WriteAll(ctx, rampPCM(frames), mono48k); err != nil {
				t.Fatal(err)
			}
			close(gate)
			err := pb.Drain(ctx)
			if tc.statusFails || tc.inflightFails {
				if err == nil {
					t.Fatal("the speech drained with no error, though the loss of its audio could not be counted")
				}
				return
			}
			if err != nil {
				t.Fatalf("the speech's Drain: %v", err)
			}
			waitFor(t, "the idle stream to close", pcm.isClosed)
			if _, fired := pcm.cancelClock(); !fired {
				t.Fatal("control: the device never reached the suspend")
			}
			wantRamp(t, rampHeard(pcm), frames)
		})
	}
}

// secondCancelPCM is a fakePCM on which, once the first drop's prepare has
// run, the device's next 960 frames end in a Cancel of the input second,
// and the second drop finds the PCM suspended.
type secondCancelPCM struct {
	*fakePCM
	out             *Output
	second          string
	prepares, drops int
	cancelled       bool
}

func (p *secondCancelPCM) prepare() int {
	rc := p.fakePCM.prepare()
	if rc >= 0 {
		if p.prepares++; p.prepares == 1 {
			p.mu.Lock()
			p.fired, p.fireAt = false, p.clock+960
			p.fire = func() {
				p.cancelled = true
				p.out.Cancel(p.second)
			}
			p.mu.Unlock()
		}
	}
	return rc
}

func (p *secondCancelPCM) dropAfterStatus() (pcmStatus, time.Duration, int) {
	if p.drops++; p.drops == 2 {
		p.suspend()
	}
	return p.fakePCM.dropAfterStatus()
}

// TestARewindAfterAnEarlierPrepareIsTakenOffWhatTheDeviceTook fails if the
// frames the stream counts as taken by the device since its last prepare
// keep a rewind's frames: a Cancel's drop that finds the PCM suspended while
// its queue still fills counts all of them as lost, and the replay then
// repeats speech the room heard before the earlier prepare (Sol's review of
// #148 at 2e03d9d: 60 ms of the ramp heard twice). Two silent inputs are
// cancelled in turn; the first Cancel's drop prepares the PCM, and the
// second's, during that replay and after its rewind, finds the PCM
// suspended. Each frame of the kept ramp must be heard once, in order.
func TestARewindAfterAnEarlierPrepareIsTakenOffWhatTheDeviceTook(t *testing.T) {
	pcm := newFakePCM(48000, 3840)
	pcm.lockstep, pcm.inflight = true, 1440
	p := &secondCancelPCM{fakePCM: pcm, second: "stopped2"}
	gate := make(chan struct{})
	out := NewOutput(OutputConfig{IdleClose: 100 * time.Millisecond, Open: func(string) (PlaybackStream, int, error) {
		<-gate
		return newALSAStream(p, "fake", alsaParams{rate: 48000, channels: 1, period: 480, buffer: 3840}), 48000, nil
	}})
	p.out = out
	t.Cleanup(func() { _ = out.Close() })
	pcm.fireAt, pcm.fire = 4320, func() { out.Cancel("stopped1") }
	ctx := testContext(t)
	kept := out.Begin("kept", nil)
	if err := kept.WriteAll(ctx, rampPCM(9600), mono48k); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"stopped1", "stopped2"} {
		if err := out.Begin(name, nil).WriteAll(ctx, constant(48000, 200*time.Millisecond, 0), mono48k); err != nil {
			t.Fatal(err)
		}
	}
	close(gate)
	if err := kept.Drain(ctx); err != nil {
		t.Fatalf("the kept input's Drain: %v", err)
	}
	waitFor(t, "the idle stream to close", pcm.isClosed)
	if !p.cancelled || p.drops != 2 {
		t.Fatalf("control: the second Cancel came %v, drops %d, want a Cancel and 2 drops", p.cancelled, p.drops)
	}
	wantRamp(t, rampHeard(pcm), 9600)
}

// replaySpy is a speaker stream on the ALSA stream code that counts, after a
// Drop, the voiced samples of the voice (above the chime's level) in the
// writes that mix again what the Drop took back, and when the last came.
type replaySpy struct {
	base         *alsaStream
	mu           sync.Mutex
	left, voiced int
	last         time.Time
	done         chan struct{}
}

func (s *replaySpy) BufferFrames() int { return s.base.BufferFrames() }
func (s *replaySpy) queuedFrames() int { return s.base.queuedFrames() }
func (s *replaySpy) Close() error      { return s.base.Close() }

func (s *replaySpy) Write(frame []int16) error {
	err := s.base.Write(frame)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.left > 0 {
		for _, v := range frame {
			if v > 100 {
				s.voiced++
				s.last = time.Now()
			}
		}
		if s.left -= len(frame); s.left <= 0 {
			close(s.done)
		}
	}
	return err
}

func (s *replaySpy) Drop() (int, error) {
	n, err := s.base.Drop()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.left = n; n == 0 {
		close(s.done)
	}
	return n, err
}

// TestASpeechEndsOnlyOnceTheDeviceCannotGiveItBack fails if the voice's
// speech is reported ended while the device still holds some of its audio,
// as an ALSA buffer granted longer than speechEndHold does: a Cancel of the
// chime then gave that audio back and the mixer played it again after the
// speech's end, and a Cancel of the voice, no longer speaking, left it in
// (Sol's review of #133 at f398ca8 found 960 samples of a cancelled voice
// replayed with a 150 ms buffer). The 80 ms buffer is the control: it holds
// no voice when its speech ends, before or after this fix.
func TestASpeechEndsOnlyOnceTheDeviceCannotGiveItBack(t *testing.T) {
	for _, buffer := range []int{80, 150} {
		for _, cancelVoice := range []bool{false, true} {
			t.Run(fmt.Sprintf("a %d ms buffer, the voice cancelled %v", buffer, cancelVoice), func(t *testing.T) {
				pcm := newFakePCM(48000, 48*buffer)
				spy := &replaySpy{base: streamOn(pcm), done: make(chan struct{})}
				out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { return spy, 48000, nil }})
				t.Cleanup(func() { _ = out.Close() })
				ends := make(chan SpeechEvent, 4)
				defer out.OnSpeech(func(e SpeechEvent) {
					if e.Input == InputVoice && !e.Started {
						ends <- e
					}
				})()
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				chime := out.Begin(InputChime, nil)
				go func() { _ = chime.WriteAll(ctx, constant(48000, 2*time.Second, 7), mono48k) }()
				waitFor(t, "the device to play the chime", func() bool {
					pcm.mu.Lock()
					defer pcm.mu.Unlock()
					return pcm.runs[len(pcm.runs)-1].started
				})
				if err := out.Begin(InputVoice, nil).WriteAll(ctx, constant(48000, 20*time.Millisecond, 1000), mono48k); err != nil {
					t.Fatal(err)
				}
				var end SpeechEvent
				select {
				case end = <-ends:
				case <-ctx.Done():
					t.Fatal("the voice's speech never ended")
				}
				pcm.mu.Lock()
				run, held := pcm.runs[len(pcm.runs)-1], 0
				for _, v := range run.samples[pcm.consumed(run, time.Now()):] {
					if v > 100 {
						held++
					}
				}
				pcm.mu.Unlock()
				if held > 0 {
					t.Fatalf("the speech ended while the device still held %d samples of it", held)
				}
				if cancelVoice {
					out.Cancel(InputVoice)
				}
				out.Cancel(InputChime)
				select {
				case <-spy.done:
				case <-ctx.Done():
					t.Fatal("the replay never ended")
				}
				spy.mu.Lock()
				last, replayed := spy.last, spy.voiced
				spy.mu.Unlock()
				if replayed > 0 {
					t.Fatalf("the mixer played %d samples of the ended voice again, the last %v after its end", replayed, last.Sub(end.At))
				}
			})
		}
	}
}

// snapshotPCM is a fakePCM whose status snapshots are the ones a test gives,
// in order.
type snapshotPCM struct {
	*fakePCM
	snapshots []pcmStatus
}

func (p *snapshotPCM) status() pcmStatus {
	st := p.snapshots[0]
	p.snapshots = p.snapshots[1:]
	return st
}

// TestTheSpeakerStreamsDelayIsWhatItHoldsAndHasInFlightWhileItRuns fails if
// alsaStream.Delay, which ghost-wispr call-click adds to a write's time, is
// not the PCM's status delay at its rate (what the PCM holds and what is in
// flight to the speaker: 1,776 frames at 48 kHz is 37 ms) while both of its
// status snapshots show the PCM running from one trigger, or if it gives a
// delay when it does not run, when its second snapshot shows the stop a
// first snapshot's XRUN made (playPosition), or when a status fails.
func TestTheSpeakerStreamsDelayIsWhatItHoldsAndHasInFlightWhileItRuns(t *testing.T) {
	running := pcmStatus{running: true, delay: 1776, trigger: 7}
	for _, tc := range []struct {
		name      string
		snapshots []pcmStatus
		want      time.Duration
		wantErr   bool
	}{
		{name: "running", snapshots: []pcmStatus{running, running}, want: 37 * time.Millisecond},
		{name: "not yet started", snapshots: []pcmStatus{{avail: 100}, {avail: 100}}, wantErr: true},
		{name: "stopped by an XRUN the first snapshot found", snapshots: []pcmStatus{{running: true, trigger: 7}, {trigger: 8}}, wantErr: true},
		{name: "a failed status", snapshots: []pcmStatus{running, {rc: -int(syscall.EIO)}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcm := &snapshotPCM{fakePCM: newFakePCM(48000, 3840), snapshots: tc.snapshots}
			s := newALSAStream(pcm, "test", alsaParams{rate: 48000, channels: 2, period: 480, buffer: 3840})
			got, err := s.Delay()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Delay = %v, want an error", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("Delay = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// The ALSA stream's real Delay method times the final audible frame, rather
// than the earlier write or the later speech-end event delivery.
func TestALSAReportsTheAudibleEndOfSpeech(t *testing.T) {
	pcm := newFakePCM(48000, 48*150)
	out := outputOnPCM(t, pcm, 100*time.Millisecond)
	ends := make(chan SpeechEvent, 4)
	defer out.OnSpeech(func(e SpeechEvent) {
		if e.Input == InputVoice && !e.Started {
			ends <- e
		}
	})()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	chime := out.Begin(InputChime, nil)
	go func() { _ = chime.WriteAll(ctx, constant(48000, 2*time.Second, 7), mono48k) }()
	if err := out.Begin(InputVoice, nil).WriteAll(ctx, constant(48000, 200*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	var end SpeechEvent
	select {
	case end = <-ends:
	case <-ctx.Done():
		t.Fatal("speech end missing")
	}
	if end.AudibleEnd.IsZero() {
		t.Fatal("ALSA speech has no audible end")
	}
	var last time.Time
	pcm.heard(func(sample int16, at time.Time) {
		if sample > 100 {
			last = at
		}
	})
	if last.IsZero() {
		t.Fatal("control: the device never played the voice")
	}
	if delta := end.AudibleEnd.Sub(last); delta < -10*time.Millisecond || delta > 20*time.Millisecond {
		t.Fatalf("audible end %v, device last frame %v (difference %v)", end.AudibleEnd, last, delta)
	}
}

func TestALSAReportsNoAudibleEndWhenStatusCannotBeRead(t *testing.T) {
	pcm := newFakePCM(48000, 48*150)
	pcm.statusFails = true
	out := outputOnPCM(t, pcm, 100*time.Millisecond)
	ends := make(chan SpeechEvent, 1)
	defer out.OnSpeech(func(e SpeechEvent) {
		if e.Input == InputVoice && !e.Started {
			ends <- e
		}
	})()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := out.Begin(InputVoice, nil).WriteAll(ctx, constant(48000, 200*time.Millisecond, 1000), mono48k); err != nil {
		t.Fatal(err)
	}
	select {
	case end := <-ends:
		if !end.AudibleEnd.IsZero() {
			t.Fatalf("an unreadable ALSA status gave %v", end.AudibleEnd)
		}
	case <-ctx.Done():
		t.Fatal("speech end missing")
	}
}
