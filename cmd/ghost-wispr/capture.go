package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// captureFinalizeWait is how long a capture pause gives Deepgram's Finalize,
// the call and its reply together, before it ends the session without it.
const captureFinalizeWait = 2 * time.Second

// captureStallAfter is how long the switch may be on with the gate still closed
// (the paused session is not ended yet) before the capture is reported as
// stalled, a fault, rather than resuming. A stall does not always clear by
// itself; see newSessionCaptureGate. It also bounds how long after a resume
// the capture reports resuming once the gate is open (see MicHold).
const captureStallAfter = 30 * time.Second

// captureWriteWait is how long a pause waits for an audio write that passed
// the gate just before it closed (one mic buffer, normally milliseconds).
const captureWriteWait = 2 * time.Second

// captureEndRetry is how long a pause waits before it retries a session end
// that failed; each further retry waits twice as long, up to
// captureEndRetryMax.
const (
	captureEndRetry    = time.Second
	captureEndRetryMax = 10 * time.Second
)

// Capture states, as GET /api/status reports them.
const (
	capturePaused           = storage.ComponentStatusPaused   // the switch is off, and the microphone closed (micClosed)
	captureListening        = "listening"                     // the switch is off, and only the paused listener holds the microphone (micListening)
	captureResuming         = storage.ComponentStatusResuming // switch on, gate still closed
	captureStalled          = storage.ComponentStatusStalled  // as resuming, past captureStallAfter
	captureLightUnavailable = "light_unavailable"             // switch on, gate held closed until the light is confirmed red
	captureMicUnavailable   = "mic_unavailable"               // gate open, microphone not capturing
	captureNoAudio          = "no_audio"                      // gate open, microphone open, no audio reaches the recording
	captureCapturing        = "capturing"                     // gate open, microphone capturing
	captureLinkLost         = "link_lost"                     // switch on, gate held closed until the call's bridge links again
)

// micState is the microphone's state, one of three (INFRA-4592 R1):
// recording, with the light red and audio through the gate; listening, a
// pause of the first level, where the light is off and only the paused
// listener holds the microphone, for its spotter; and closed, a pause of the
// second level, where the microphone is closed and the Jabra's ring shows
// Muted. The gate's switch is off in both pauses; its level says which.
type micState int

const (
	micRecording micState = iota
	micListening
	micClosed
)

func (s micState) String() string {
	switch s {
	case micRecording:
		return "recording"
	case micListening:
		return "listening"
	default:
		return "closed"
	}
}

// errGateClosed is what a captureGate writer returns while capture is paused.
// It ends Mic.Stream, so streamMicWithRetry can close the device.
var errGateClosed = errors.New("microphone capture gate closed")

// errLightWentOff is what a captureGate writer returns for audio the recording
// light may not have been red for: since the microphone opened under a red
// confirmation (confirmMicOpen), the light was written, or read back, as
// anything but red. The audio is dropped, and streamMicWithRetry closes the
// microphone, which drops what its stream still holds, and opens it again
// under a fresh confirmation.
var errLightWentOff = errors.New("the recording light was not red while the microphone was open")

// errClosedSinceMicOpen is what a captureGate writer returns for audio from a
// microphone that opened before a closing of the gate: since the microphone's
// last red confirmation began (confirmMicOpen), a pause or a hold for the
// light closed the gate, also if it has opened again since. Some of the audio,
// and whatever the microphone still holds, may have been captured during the
// pause. The audio is dropped, and streamMicWithRetry closes the microphone,
// which drops the rest, and opens it again under a fresh confirmation.
var errClosedSinceMicOpen = errors.New("the capture gate closed while the microphone was open")

// captureGate is the pause switch for microphone capture. Pause closes the gate
// before it returns, so no audio the microphone captures after that passes the
// gate's writer to the recorder or Deepgram, and streamMicWithRetry closes the
// capture device until the gate opens again.
//
// A transition runs up to three steps. onPause runs inside Pause, just before
// the gate closes, and must not wait on anything: audio passes until it
// returns. settle runs in the background once no write that passed the gate
// before the pause is still running. beforeResume runs after the pause has
// settled, or once its capture is done (captured), and before the gate
// opens.
//
// Pause and Resume never wait for settle (it ends the session, which can take
// as long as encoding its recording). Resume moves the switch at once; the gate
// opens once the pause has settled, or once its capture is done, unless a Pause
// comes first. The capture is done once settle has done capture's own steps
// (captureStepsDone) and the paused session's end waits before its clearing
// write (endWaiting): that session is sealed, so the words spoken from then on
// wait for the next session, which its end opens (session.Manager's
// openWaitingSession), as when the gate is open during a session's end.
//
// HoldForLight closes the gate as Pause does, without moving the switch, when
// the recording light cannot be confirmed red. The gate then opens only after
// ReleaseLightHold, through the same settle and checks as a Resume.
type captureGate struct {
	onPause             func()
	settle              func()
	beforeResume        func()
	beforeResumeRequest func() error
	beforeGateOpen      func() error
	onResumeRefused     func(error)
	beforeMicStart      func() error
	// background runs the gate's opening after a resume or a light hold
	// (openAfter) as work the stop waits for, since a refused resume saves
	// the pause state (onResumeRefused); main sets it to the session manager.
	// Nil runs it on a goroutine of its own.
	background backgroundWork
	// checkLightPattern readies the light for a red confirmation: it checks
	// the stored pattern of a unit not yet checked (hardwareControl.CheckLight).
	// It can take seconds, so RequestResume and openAfter run it before they
	// take control, and a pause meanwhile takes control at once (review
	// 5958478401 of #79); confirmMicOpen runs it before its confirmation.
	checkLightPattern  func() error
	beforeMicOpen      func(ctx context.Context, closing <-chan struct{}) bool // readies the hardware before a resume's red confirmation; false once closing closes or ctx ends (prepareMicOpen)
	afterMicStart      func()
	afterGateOpen      func()        // ends the red hold an opening's red check took (hardwareControl.ReleaseRedHold), once it opened the gate or opened nothing (openAfter)
	onLightUnconfirmed func(error)   // a red confirmation for a microphone open failed; must not block
	lightOffs          func() uint64 // counts the times the recording light was written, or read back, as anything but red; nil without a light
	lightRedMark       func() uint64 // lightOffs as the light's last red confirmation left it, read under the light's lock
	checkLight         func()        // reads the light back, which counts it in lightOffs unless it is red; nil without a light
	afterMicClose      func()        // runs after the mic loop closed the microphone, so the light, which follows it, can go off; must not block
	dropHeldAudio      func()        // drops the audio the recorder keeps for the next session's start; runs at every microphone close, before afterMicClose
	onMicHeld          func(bool)    // true when a pause could not release the microphone, false once it is released; must not block
	capturePresent     func() bool   // reports whether a capture device exists, without opening one; nil when it cannot tell
	onClosed           func(int)     // runs once the gate has closed, with its closings count; must not block
	onRecording        func()        // runs at the first audio that reaches the recording after each opening into recording; must not block
	onRedCheckFailed   func()        // runs when an opening finds the light not red; must not block
	audioStall         time.Duration // see audioStallAfter
	stallAfter         time.Duration // see captureStallAfter
	writeWait          time.Duration // see captureWriteWait
	control            sync.Mutex    // serializes closing and opening the gate, with their steps
	mu                 sync.Mutex    // guards the fields below
	switchOff          bool          // Pause was called and Resume has not been since
	// listening is the pause's level while the switch is off: the first level
	// (micListening) when set, else the second (micClosed). A refused resume
	// leaves it, so the unit returns to the state it came from.
	listening bool
	// stretch numbers the stretches of listening: each entry into listening
	// starts a new one. The paused listener's audio belongs to the stretch it
	// was captured in, and a phrase or a failure from an ended stretch moves
	// nothing (listeningStretch, prepareResumeIn, leaveListeningIn).
	stretch         uint64
	pauses          int           // counts pauses asked for, so a resume whose light check a pause came during does nothing
	pendingPauses   int           // Pause calls that wait for control: a resume then counts the unit as paused
	requestedPauses int           // pauses asked for (pauseRequested) that Pause has not taken yet
	lightHeld       bool          // HoldForLight was called and ReleaseLightHold, or a resume that confirmed red, has not been since
	linkHeld        bool          // HoldForLink was called and ReleaseLinkHold has not been since
	resumedAt       time.Time     // when Resume last moved the switch on
	starting        bool          // that Resume's start of the microphone has not finished (finishResume)
	preparing       bool          // a start waits in beforeMicOpen (prepareMicOpen)
	closed          bool          // no audio passes the gate
	stopped         bool          // Stop was called: no opening opens the gate again (openAfter)
	recordingDue    bool          // the gate opened into recording, and no audio has reached the recording since (onRecording)
	closings        int           // counts closings, so a Resume left from an earlier one does nothing
	resumed         chan struct{} // closed while the gate is open
	closing         chan struct{} // closed while the gate is closed
	settled         chan struct{} // closed once the latest closing has settled
	writing         int           // writes that passed the gate and are still running
	writesDone      *sync.Cond    // signalled (with mu) when a write finishes
	// captured closes once the latest closing's capture is done: its settle
	// has done capture's own steps (stepsDone) and the paused session's end
	// waits before its clearing write (endsWaiting). An opening then need not
	// wait for settled (openAfter).
	captured       chan struct{}
	capturedClosed bool // captured is closed
	stepsDone      bool // the latest closing's settle has done capture's own steps (captureStepsDone)
	endsWaiting    int  // session ends waiting before their clearing write (endWaiting)
	// stopCtx is the app's context, which ends as the shutdown begins: no
	// opening opens the gate after that either (stopBegun). Nil for a gate
	// with none (newCaptureGate); set before the gate is shared.
	stopCtx context.Context
	// audioAt is when audio last reached the recording through the gate, or
	// when a start or gate opening gave it audioStall to begin (armAudio), in
	// Unix nanoseconds; 0 before the first. While it is older than audioStall,
	// the unit is not recording: the mic loop closes the microphone, and the
	// light, which follows it, goes off.
	audioAt atomic.Int64
	// stalled is set while the mic loop holds the microphone closed because no
	// audio reached the recording: the status says no_audio.
	stalled atomic.Bool
	// redMark is lightOffs as the last red confirmation for a microphone open
	// or start left it (confirmMicOpen). While lightOffs still reads it, the
	// light has been red since that microphone opened.
	redMark atomic.Uint64
	// beforeMicOpenRed confirms the light red for a microphone open, as
	// beforeMicStart does, but calls allowed under the light's lock just
	// before it writes the light, and writes nothing, returning allowed's
	// error, unless allowed returns nil (confirmMicOpenRed). Nil uses
	// beforeMicStart.
	beforeMicOpenRed func(allowed func() error) error
	// openMark is the gate's closing count as the microphone's last red
	// confirmation began (markMicOpen), or -1 if the gate was closed then;
	// openMarked says one has begun. Audio passes the gate only while no
	// closing has come since. Guarded by mu.
	openMark   int
	openMarked bool
}

// audioStallAfter is how long the microphone may deliver nothing to the
// recording, with the gate and the device open, before the unit counts as not
// recording, and the mic loop closes it. The device delivers a buffer every
// 250 ms.
const audioStallAfter = 2 * time.Second

// armAudio gives a capture that is starting audioStall to deliver.
func (g *captureGate) armAudio() { g.audioAt.Store(time.Now().UnixNano()) }

// audioFlowing reports whether audio reached the recording within
// audioStall. Before any start it has nothing to judge, and says yes.
func (g *captureGate) audioFlowing() bool {
	at := g.audioAt.Load()
	return at == 0 || time.Since(time.Unix(0, at)) <= g.audioStall
}

func newCaptureGate(onPause, settle, beforeResume func()) *captureGate {
	resumed := make(chan struct{})
	close(resumed)
	g := &captureGate{
		onPause:      onPause,
		settle:       settle,
		beforeResume: beforeResume,
		stallAfter:   captureStallAfter,
		audioStall:   audioStallAfter,
		writeWait:    captureWriteWait,
		resumed:      resumed,
		closing:      make(chan struct{}),
	}
	g.writesDone = sync.NewCond(&g.mu)
	return g
}

// Pause runs onPause, closes the gate, then settles the pause in the
// background. onPause runs first so nothing it blocks (new sessions) can start
// behind a closed gate; it waits for nothing (the app's only sets a flag), so
// the gate closes at once. Pausing while the gate is closed only cancels a
// pending Resume. It counts itself (pauses) when called, before it waits for
// control, so a resume called after it is the later call; a pause already
// counted when it was asked for (pauseRequested) is not counted again.
//
// A Pause of a unit that records closes the microphone (micClosed); a paused
// unit keeps its state, listening or closed: a pause control does nothing in
// either (INFRA-4592, the control table).
func (g *captureGate) Pause() { g.pauseTo(pauseKeepOrClose) }

// PauseListening is Pause, except that a unit that records goes to the first
// level, listening (micListening), where the paused listener may hold the
// microphone. The persistent controls call it only while the listener can run.
func (g *captureGate) PauseListening() { g.pauseTo(pauseKeepOrListen) }

// CloseMicrophone is Pause to the second level, closed (micClosed), from
// every state: POST /api/close, the Jabra button, and a listener that can no
// longer run.
func (g *captureGate) CloseMicrophone() { g.pauseTo(pauseClose) }

// pauseKind is what a pause does to the state.
type pauseKind int

const (
	pauseKeepOrClose  pauseKind = iota // recording to closed; a paused unit keeps its state
	pauseKeepOrListen                  // recording to listening; a paused unit keeps its state
	pauseClose                         // every state to closed
)

func (g *captureGate) pauseTo(kind pauseKind) {
	g.mu.Lock()
	if g.requestedPauses > 0 {
		g.requestedPauses--
	} else {
		g.pauses++
	}
	g.pendingPauses++
	g.mu.Unlock()
	g.control.Lock()
	defer g.control.Unlock()

	g.mu.Lock()
	switch {
	case kind == pauseClose:
		g.listening = false
	case !g.switchOff:
		g.listening = kind == pauseKeepOrListen
		if g.listening {
			g.stretch++
		}
	}
	g.switchOff = true
	g.pendingPauses--
	g.mu.Unlock()
	g.closeGate()
}

// micState reports the microphone's state: recording while the switch is on,
// whatever the gate is doing, else the pause's level.
func (g *captureGate) micState() micState {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.micStateLocked()
}

// micStateLocked is micState; the caller holds mu.
func (g *captureGate) micStateLocked() micState {
	switch {
	case !g.switchOff:
		return micRecording
	case g.listening:
		return micListening
	default:
		return micClosed
	}
}

// helloState is the microphone's state and the gate's count of closings,
// read under one lock, so a closing between two reads cannot give the call
// link's hello a state and a count that disagree (gateCallState).
func (g *captureGate) helloState() (micState, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.micStateLocked(), g.closings
}

// inClosedState reports whether the microphone is in the closed state: the
// Jabra's ring shows Muted then, and only then (ringMuted).
func (g *captureGate) inClosedState() bool { return g.micState() == micClosed }

// leaveListening moves a listening unit to closed, as a close does, or as
// when the listener can no longer run; it reports whether it did.
func (g *captureGate) leaveListening() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	moved := g.switchOff && g.listening
	g.listening = false
	return moved
}

// leaveListeningIn is leaveListening for the listener's failure in stretch: it
// moves the unit only if it still listens in that stretch.
func (g *captureGate) leaveListeningIn(stretch uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	moved := g.switchOff && g.listening && g.stretch == stretch
	if moved {
		g.listening = false
	}
	return moved
}

// enterListening moves a closed unit to listening, as when a saved listening
// state restores once its listener can run; it reports whether it did. Each
// entry starts a new stretch of listening.
func (g *captureGate) enterListening() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	moved := g.switchOff && !g.listening
	if moved {
		g.listening = true
		g.stretch++
	}
	return moved
}

// listeningStretch reports the current stretch of listening, and whether the
// unit listens: the switch is off at the first level.
func (g *captureGate) listeningStretch() (uint64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stretch, g.switchOff && g.listening
}

// pauseRequested counts a pause a person asked for, before the persistent
// controls' lock, which may be held by another resume's save: a resume called
// after it then carries it in its ticket and is not overtaken by it, and a
// resume whose check it came during is overtaken (review 5963682292 of #79).
// The Pause that the request leads to takes this count instead of counting
// again, so each pauseRequested must lead to one Pause.
func (g *captureGate) pauseRequested() {
	g.mu.Lock()
	g.pauses++
	g.requestedPauses++
	g.mu.Unlock()
}

// pauseCount is the number of pauses asked for so far.
func (g *captureGate) pauseCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pauses
}

// HoldForLight closes the gate because the recording light cannot be
// confirmed red, leaving the switch as it is: the gate stays closed until
// ReleaseLightHold, and no pause is saved.
func (g *captureGate) HoldForLight() {
	g.control.Lock()
	defer g.control.Unlock()

	g.mu.Lock()
	g.lightHeld = true
	g.mu.Unlock()
	g.closeGate()
}

// ReleaseLightHold lets a gate HoldForLight closed open again, once its
// closing has settled, if the switch is on and the call's link does not
// hold it too. The gate opens only after beforeGateOpen confirms the light
// red; if it cannot, the hold comes back.
func (g *captureGate) ReleaseLightHold() {
	g.control.Lock()
	defer g.control.Unlock()

	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.lightHeld {
		return
	}
	g.lightHeld = false
	g.openAfterHoldLocked()
}

// isLightHeld reports whether HoldForLight holds the gate.
func (g *captureGate) isLightHeld() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lightHeld
}

// HoldForLink closes the gate, as HoldForLight does, because the call's link
// to its bridge is lost in a call: until the bridge gives its pause state
// again, a pause from the call's chat cannot reach the gate (spec,
// "Keepalive and a lost link"). The switch stays as it is, and no pause is
// saved; the closing counts as one for every writer of the gate.
func (g *captureGate) HoldForLink() {
	g.control.Lock()
	defer g.control.Unlock()

	g.mu.Lock()
	g.linkHeld = true
	g.mu.Unlock()
	g.closeGate()
}

// ReleaseLinkHold lets a gate HoldForLink closed open again, as
// ReleaseLightHold does: once its closing has settled, if the switch is on
// and the light does not hold it, after beforeGateOpen confirms the light
// red. A red check that fails then holds the gate for the light.
func (g *captureGate) ReleaseLinkHold() {
	g.control.Lock()
	defer g.control.Unlock()

	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.linkHeld {
		return
	}
	g.linkHeld = false
	g.openAfterHoldLocked()
}

// isLinkHeld reports whether HoldForLink holds the gate.
func (g *captureGate) isLinkHeld() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.linkHeld
}

// openAfterHoldLocked opens a gate whose hold just ended, once its closing
// has settled, if the switch is on and no other hold holds it. The caller
// holds control and mu.
func (g *captureGate) openAfterHoldLocked() {
	if g.closed && !g.switchOff && !g.lightHeld && !g.linkHeld {
		g.resumedAt = time.Now()
		g.starting = true
		g.startOpening(g.closings, g.settled, true)
	}
}

// voiceStamp reports the gate's closings count and whether it is open, for a
// transcript as it arrives: the voice acts on no wake from before a closing.
func (g *captureGate) voiceStamp() (closings int, open bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closings, !g.closed
}

// closeGate runs onPause, closes the gate, then settles the closing in the
// background. The caller holds control. Closing a closed gate does nothing.
func (g *captureGate) closeGate() {
	g.mu.Lock()
	alreadyClosed := g.closed
	g.mu.Unlock()
	if alreadyClosed {
		return
	}

	if g.onPause != nil {
		g.onPause()
	}

	g.mu.Lock()
	g.closed = true
	g.closings++
	closings := g.closings
	g.resumed = make(chan struct{})
	close(g.closing)
	settled := make(chan struct{})
	g.settled = settled
	g.captured, g.capturedClosed, g.stepsDone = make(chan struct{}), false, false
	g.mu.Unlock()
	if g.onClosed != nil {
		g.onClosed(closings)
	}

	g.startSettling(settled)
}

// startSettling settles closing's pause in the background, then closes
// settled: the audio write still running ends, and settle ends the paused
// session, which flushes its buffered words to the store. It runs as work the
// stop waits for (background), so the store closes under none of it; once the
// stop has run it does not run, and settled still closes. With no background
// it runs on a goroutine of its own.
func (g *captureGate) startSettling(settled chan struct{}) {
	settle := func() {
		if !g.waitForInflightWrites() {
			// Its chunk is from before the pause. Nothing orders it before
			// the resume: it can reach Deepgram late, and if it reaches the
			// recorder after the resume dropped the preroll, it opens the
			// next session's recording.
			slog.Warn("capture pause: an audio write was still running; settling without it", "waited", g.writeWait)
		}
		if g.settle != nil {
			g.settle()
		}
	}
	go func() {
		defer close(settled)
		if g.background == nil {
			settle()
			return
		}
		_ = g.background.Run(context.Background(), func(context.Context) error {
			settle()
			return nil
		})
	}()
}

// captureStepsDone tells the gate that the latest closing's settle has done
// capture's own steps (the audio write in flight, Deepgram's finalize) and
// now ends the paused session (settleCapturePause). Only the latest
// closing's settle can call it while the gate is closed: the gate opens
// again only once that settle has called it, or has ended.
func (g *captureGate) captureStepsDone() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		g.stepsDone = true
		g.markCapturedLocked()
	}
}

// endWaiting tells the gate that a session's end waits before its clearing
// write, for the voice's queued record writes (voiceLink.BeforeSessionEnd):
// that session is sealed, and its recording closed (session.Manager's
// endSession). done ends the wait. While the gate is closed, the session can
// only be the one current at the closing, as no session starts while
// capture is paused.
func (g *captureGate) endWaiting() (done func()) {
	g.mu.Lock()
	g.endsWaiting++
	g.markCapturedLocked()
	g.mu.Unlock()
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.endsWaiting--
	})
}

// markCapturedLocked closes captured once the closed gate's capture is done:
// its settle has done capture's own steps and the paused session's end waits
// before its clearing write. The caller holds mu.
func (g *captureGate) markCapturedLocked() {
	if g.closed && g.stepsDone && g.endsWaiting > 0 && !g.capturedClosed {
		close(g.captured)
		g.capturedClosed = true
	}
}

// Resume requests an asynchronous gate opening. Call RequestResume when the
// caller must learn why the request was refused.
func (g *captureGate) Resume() {
	_ = g.RequestResume()
}

// RequestResume checks a requested resume before changing the switch, then
// returns without waiting for the paused session to settle. The gate opens
// after beforeResume once settling finishes, unless a Pause comes first.
// While no capture device is present (captureMissing), it takes no light
// check, so the light stays off: nothing can open, and every microphone open
// confirms red for itself once a device is there. It checks the light's
// stored pattern before it takes control (prepareResume); a Pause called
// during that check is the later call and wins: the resume then does nothing
// and returns nil (resumeWith).
func (g *captureGate) RequestResume() error {
	t, err := g.prepareResume()
	if err != nil {
		return err
	}
	if err := g.resumeWith(t, nil); !errors.Is(err, errResumeOvertaken) {
		return err
	}
	return nil
}

// resumeTicket is what a resume's light check (prepareResume) leaves for the
// resume itself (resumeWith): the pause count before the check, and, for the
// paused listener's resume (prepareResumeIn), the stretch of listening it
// came from.
type resumeTicket struct {
	pauses       int
	stretch      uint64
	fromListener bool
}

// errResumeOvertaken reports a resume that a Pause called during its light
// check overtook: the later call, the pause, wins, and the resume did nothing.
var errResumeOvertaken = errors.New("resume overtaken by a later pause")

// errStaleListening refuses the paused listener's resume for a phrase from a
// stretch of listening that had ended when the resume asked: the change of
// state since, a close, a detach, a setting turned off or a new stretch, is
// the later act and wins (review 5998292452 of #123).
var errStaleListening = errors.New("the phrase came from a stretch of listening that has ended")

// prepareResume is the part of a resume that can take seconds, so it runs
// before control, and before the persistent controls' lock: it reads the
// pause count and, if the switch is off or a pause is asked for and has not
// taken control yet, checks the light's stored pattern (checkLightPattern). A
// resume of a unit whose switch is on checks nothing: a failed check must not
// be taken for a refused resume of a unit that records (review 5961636823 of
// #79).
func (g *captureGate) prepareResume() (resumeTicket, error) {
	g.mu.Lock()
	t := resumeTicket{pauses: g.pauses}
	paused := g.switchOff || g.pendingPauses > 0 || g.requestedPauses > 0
	g.mu.Unlock()
	return t, g.checkBeforeResume(paused)
}

// prepareResumeIn is prepareResume for the paused listener's phrase, heard in
// stretch. It takes the ticket only if the unit still listens in that
// stretch, with no pause asked for, in the same critical section as the
// check, and returns errStaleListening otherwise. resumeWith then refuses the
// ticket unless the unit still listens in that stretch, so any change of
// state between the check and the resume also wins.
func (g *captureGate) prepareResumeIn(stretch uint64) (resumeTicket, error) {
	g.mu.Lock()
	current := g.switchOff && g.listening && g.stretch == stretch && g.pendingPauses == 0 && g.requestedPauses == 0
	t := resumeTicket{pauses: g.pauses, stretch: stretch, fromListener: true}
	g.mu.Unlock()
	if !current {
		return t, errStaleListening
	}
	return t, g.checkBeforeResume(true)
}

// checkBeforeResume checks the light's stored pattern for a paused unit.
func (g *captureGate) checkBeforeResume(paused bool) error {
	if paused && g.beforeResumeRequest != nil && g.checkLightPattern != nil && !g.captureMissing() {
		return g.checkLightPattern()
	}
	return nil
}

// resumeWith resumes once prepareResume has checked the light. Under control,
// it returns errResumeOvertaken, having done nothing, if a Pause was called
// since t; otherwise it runs persist, if set, and, if the switch is off,
// confirms the light red (beforeResumeRequest) and moves the switch on. The
// gate opens once the pause has settled.
func (g *captureGate) resumeWith(t resumeTicket, persist func() error) error {
	g.control.Lock()
	defer g.control.Unlock()

	g.mu.Lock()
	overtaken := g.pauses != t.pauses ||
		(t.fromListener && (!g.switchOff || !g.listening || g.stretch != t.stretch))
	g.mu.Unlock()
	if overtaken {
		return errResumeOvertaken
	}
	if persist != nil {
		if err := persist(); err != nil {
			return err
		}
	}
	g.mu.Lock()
	if !g.switchOff {
		g.mu.Unlock()
		return nil
	}
	g.mu.Unlock()
	checked := g.beforeResumeRequest != nil && !g.captureMissing()
	if checked {
		if err := g.beforeResumeRequest(); err != nil {
			return err
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.switchOff {
		return nil
	}
	g.switchOff = false
	if checked {
		// It has just confirmed the light red.
		g.lightHeld = false
	}
	g.resumedAt = time.Now()
	g.starting = true
	g.startOpening(g.closings, g.settled, false)
	return nil
}

// captureState reports what capture is doing: paused (closed) or listening,
// light_unavailable, link_lost, resuming or stalled while the gate is
// closed, resuming until the resume's start has finished (MicHold), then
// capturing, no_audio while no audio reaches the recording (the mic loop
// then holds the microphone closed for a while), or mic_unavailable.
func (g *captureGate) captureState(mic interface{ IsOpen() bool }) string {
	hold := g.MicHold()
	if hold == "" && g.IsPaused() {
		hold = capturePaused // the moment between Pause starting and the gate closing
	}
	if hold == capturePaused && g.micState() == micListening {
		return captureListening
	}
	if hold != "" {
		return hold
	}
	if !mic.IsOpen() {
		if g.stalled.Load() {
			return captureNoAudio
		}
		return captureMicUnavailable
	}
	if !g.audioFlowing() {
		return captureNoAudio
	}
	return captureCapturing
}

// MicHold reports why capture is not up on purpose: paused, held for the
// light or for the call's lost link, or stalled or resuming while the gate
// is closed; and resuming after the gate opens, until the start that brings
// the microphone and Deepgram back has finished (finishResume) or the stall
// limit has passed, and for as long as any start of the microphone waits for
// the hardware (prepareMicOpen), as when the Jabra's ring must be darkened
// after speech. It is "" otherwise. Readiness checks read it.
func (g *captureGate) MicHold() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case !g.closed:
		if !g.switchOff && (g.preparing || (g.starting && time.Since(g.resumedAt) <= g.stallAfter)) {
			return captureResuming
		}
		return ""
	case g.switchOff:
		return capturePaused
	case g.lightHeld:
		return captureLightUnavailable
	case g.linkHeld:
		return captureLinkLost
	case time.Since(g.resumedAt) > g.stallAfter:
		return captureStalled
	default:
		return captureResuming
	}
}

// startOpening runs openAfter in the background: as work the stop cuts off
// and waits for (background), or on a goroutine of its own with none. Once
// the stop has run it does not run, and the gate stays closed. g.mu may be
// held.
func (g *captureGate) startOpening(closing int, settled <-chan struct{}, forLight bool) {
	if g.background == nil {
		go g.openAfter(context.Background(), closing, settled, forLight)
		return
	}
	g.background.Go(func(ctx context.Context) { g.openAfter(ctx, closing, settled, forLight) })
}

// latestCaptured is the latest closing's captured. An opening for an earlier
// closing that wakes on it opens nothing (canOpen).
func (g *captureGate) latestCaptured() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.captured
}

// openAfter opens the gate once closing number closing has settled, or once
// its capture is done (captured), if the switch is still on, neither the
// light nor the call's link holds it, and no later closing has happened.
// forLight says a hold's release asked
// (ReleaseLightHold, ReleaseLinkHold): a refusal from
// beforeGateOpen then holds the gate for the light again, where a person's
// resume is refused and the switch goes off. While no capture device is
// present, it takes no light check, and so releases no hold (afterGateOpen).
// It checks the light's stored pattern (checkLightPattern) before it takes
// control, so a pause meanwhile takes control at once; the switch it then
// finds off stops the opening. Once the stop has begun (Stop, or ctx's end)
// it stops where it is, whatever its light check found: it opens nothing,
// runs no beforeResume, and refuses nothing, which would save the pause
// state. It checks for the stop and opens the gate in one step under mu,
// which Stop takes. An opening that opens nothing after its red check
// succeeded ends the hold that check took (afterGateOpen).
func (g *captureGate) openAfter(ctx context.Context, closing int, settled <-chan struct{}, forLight bool) {
	select {
	case <-settled:
	case <-g.latestCaptured():
	case <-ctx.Done():
		return
	}
	var lightErr error
	if g.beforeGateOpen != nil && g.checkLightPattern != nil && g.canOpen(closing) && !g.captureMissing() {
		lightErr = g.checkLightPattern()
	}
	g.control.Lock()

	if !g.canOpen(closing) || ctx.Err() != nil {
		g.control.Unlock()
		return
	}
	checked := g.beforeGateOpen != nil && !g.captureMissing()
	// abandon ends an opening that opens nothing; held says its red check
	// succeeded, and so holds the light red.
	abandon := func(held bool) {
		g.control.Unlock()
		if held && g.afterGateOpen != nil {
			g.afterGateOpen()
		}
	}
	if checked {
		err := lightErr
		if err == nil {
			err = g.beforeGateOpen()
		}
		if g.stopBegun(ctx) {
			// The stop began during the light check: a refusal is the
			// stop's, not the light's, and saves nothing; a confirmation
			// opens nothing.
			abandon(err == nil)
			return
		}
		if err != nil {
			g.mu.Lock()
			if g.closed && g.closings == closing {
				if forLight {
					g.lightHeld = true
				} else {
					g.switchOff = true
				}
			}
			g.mu.Unlock()
			onResumeRefused := g.onResumeRefused
			g.control.Unlock()
			if !forLight {
				// A person's resume found the light not red. A light hold's
				// retries do not sound again: its fault did once.
				g.redCheckFailed()
				if onResumeRefused != nil {
					onResumeRefused(err)
				}
			}
			return
		}
	}
	if g.beforeResume != nil {
		g.beforeResume()
	}

	g.mu.Lock()
	if g.stopBegunLocked(ctx) || !g.closed || g.switchOff || g.lightHeld || g.linkHeld || g.closings != closing {
		g.mu.Unlock()
		abandon(checked)
		return
	}
	g.closed = false
	g.recordingDue = true
	close(g.resumed)
	g.closing = make(chan struct{})
	g.mu.Unlock()
	g.armAudio()
	g.control.Unlock()
	if checked && g.afterGateOpen != nil {
		g.afterGateOpen()
	}
}

// Stop ends the gate's openings for good, as the shutdown begins: an opening
// under way, whatever its light check finds, opens nothing (openAfter), and
// no later one starts. It takes mu, under which an opening checks for it and
// opens the gate in one step. It does not close an open gate: the shutdown's
// mic loops close the microphone.
func (g *captureGate) Stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopped = true
}

// stopBegun reports whether the stop has begun for the opening whose context
// is ctx: Stop has run, the app's context has ended (stopCtx), or ctx has
// ended (the session manager's stop).
func (g *captureGate) stopBegun(ctx context.Context) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stopBegunLocked(ctx)
}

// stopBegunLocked is stopBegun for a caller that holds mu.
func (g *captureGate) stopBegunLocked(ctx context.Context) bool {
	return g.stopped || ctx.Err() != nil || (g.stopCtx != nil && g.stopCtx.Err() != nil)
}

// redCheckFailed reports a failed red check: the error sound (R10).
func (g *captureGate) redCheckFailed() {
	if g.onRedCheckFailed != nil {
		g.onRedCheckFailed()
	}
}

// canOpen reports whether openAfter for closing number closing may still open
// the gate: the stop has not begun (Stop), it is closed, the switch is on,
// neither the light nor the call's link holds it, and no later closing has
// happened.
func (g *captureGate) canOpen(closing int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.stopped && (g.stopCtx == nil || g.stopCtx.Err() == nil) && g.closed && !g.switchOff && !g.lightHeld && !g.linkHeld && g.closings == closing
}

func (g *captureGate) confirmMicStart() error {
	if g.beforeMicStart == nil {
		return nil
	}
	return g.beforeMicStart()
}

func (g *captureGate) finishMicStart() {
	g.armAudio()
	if g.afterMicStart != nil {
		g.afterMicStart()
	}
}

// captureMissing reports that capturePresent finds no capture device: the
// light then stays off, since nothing can open.
func (g *captureGate) captureMissing() bool {
	return g.capturePresent != nil && !g.capturePresent()
}

// confirmMicOpen confirms the light red for a microphone open or start, as
// confirmMicStart does, holding it red until finishMicStart, and marks the
// light as red from then on: audio passes the gate only while the light has
// stayed red since (lightWentOff). Before anything else it marks the gate
// (markMicOpen): audio passes only while the gate has not closed since, and
// the light is written red only while it has not (confirmMicOpenRed): a
// closing before the write returns errMicStartPaused, with the light left as
// it was. It first looks for a capture device, without opening one
// (capturePresent): with none it lights nothing and returns
// errNoCaptureDevice, so the light stays off while the microphone is missing.
// It checks the light's stored pattern next (checkLightPattern), which can
// take seconds and holds no lock of the gate; a Pause, or a closing for the
// light, during that check cancels the open: it lights nothing and returns
// errMicStartPaused (review 5961636823 of #79). A light that cannot be
// confirmed red returns an error that wraps errLightNotConfirmed.
func (g *captureGate) confirmMicOpen() error {
	g.markMicOpen()
	return g.confirmMarkedMicOpen()
}

// confirmMicReopen is confirmMicOpen for a reconnect of the microphone the
// mic loop opened last: it returns errMicStartPaused, lighting and opening
// nothing, when the gate is closed or has closed since that open's mark. The
// check and the new mark are one step under the gate's lock, so a pause and a
// resume that both come before it, as while the reconnect stores its status,
// leave the open to the loop top, under that resume's own red confirmation,
// which ends its resuming state (Sol's review of #136 at 56e1543).
func (g *captureGate) confirmMicReopen() error {
	g.mu.Lock()
	if g.closed || (g.openMarked && g.closings != g.openMark) {
		g.mu.Unlock()
		return errMicStartPaused
	}
	g.openMarked, g.openMark = true, g.closings
	g.mu.Unlock()
	return g.confirmMarkedMicOpen()
}

// confirmMarkedMicOpen is confirmMicOpen after its mark.
func (g *captureGate) confirmMarkedMicOpen() error {
	if g.captureMissing() {
		return errNoCaptureDevice
	}
	if g.checkLightPattern != nil {
		g.mu.Lock()
		closings, pauses := g.closings, g.pauses
		g.mu.Unlock()
		if err := g.checkLightPattern(); err != nil {
			return fmt.Errorf("%w: %w", errLightNotConfirmed, err)
		}
		g.mu.Lock()
		cancelled := g.closings != closings || g.pauses != pauses
		g.mu.Unlock()
		if cancelled {
			return errMicStartPaused
		}
	}
	if err := g.confirmMicOpenRed(); errors.Is(err, errMicStartPaused) {
		return err
	} else if err != nil {
		return fmt.Errorf("%w: %w", errLightNotConfirmed, err)
	}
	if g.lightRedMark != nil {
		// Read under the light's lock by the confirmation itself, so no
		// failure counted after it is taken into the mark.
		g.redMark.Store(g.lightRedMark())
	}
	return nil
}

// confirmMicOpenRed confirms the light red for a microphone open. Through
// beforeMicOpenRed it writes the light only while the gate has not closed
// since the open's mark (openAllowed), checked under the light's lock just
// before the write: red says the unit records, so a pause before that check
// leaves the light as it was for an open that then opens nothing. A pause
// after the check, while the confirmation takes its red hold and writes red,
// does not stop that write: Pause takes no light lock, so that it never waits
// on a light command in progress. A start is then refused under its red hold
// (startUnderRed), opens nothing, releases the hold, and the light goes off
// with the pause, within the half second a pause allows
// (TestAPauseDuringAStartsRedWriteLetsTheLightGoOff, on the three start
// paths). The mic loop instead opens the device under that red, then finds
// the gate closed since its mark and closes the device before it streams it
// (TestNoAudioCapturedDuringAPauseReachesTheRecording, a pause during the red
// confirmation): no audio passes, and the light goes off once that open has
// returned, with no bound tested. Without beforeMicOpenRed it is
// confirmMicStart.
func (g *captureGate) confirmMicOpenRed() error {
	if g.beforeMicOpenRed == nil {
		return g.confirmMicStart()
	}
	return g.beforeMicOpenRed(g.openAllowed)
}

// openAllowed returns errMicStartPaused once the gate has closed since the
// microphone open's mark, or was closed then (closedSinceMicOpen), and nil
// otherwise.
func (g *captureGate) openAllowed() error {
	if g.closedSinceMicOpen() {
		return errMicStartPaused
	}
	return nil
}

// markMicOpen records, as a microphone open's red confirmation begins, the
// gate's closing count, or none if the gate is closed: from then on audio
// passes the gate only while no closing has come since, so audio a microphone
// captured during a pause never reaches the recording, however briefly the
// pause lasted and wherever in the open it came.
func (g *captureGate) markMicOpen() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.openMarked = true
	g.openMark = g.closings
	if g.closed {
		g.openMark = -1
	}
}

// openUnderRed runs open, which opens or starts a capture device, only once a
// capture device is present and the light is confirmed red (confirmMicOpen),
// and holds the light red until open returns: the light controller cannot
// turn it off meanwhile, so no device opens, and no PortAudio scan runs, while
// the light last showed anything but red. Otherwise it runs nothing and
// returns confirmMicOpen's error.
func (g *captureGate) openUnderRed(open func() error) error {
	if err := g.confirmMicOpen(); err != nil {
		return err
	}
	defer g.finishMicStart()
	return open()
}

// startUnderRed runs a microphone start under a red hold (openUnderRed), then
// ends the latest Resume's "resuming" state (finishResume), whether the start
// worked or failed: readiness then reports what came back. A start finds the
// gate open when its loop looks; a pause, or a hold for the light, that closed
// it since then cancels the start before the light is confirmed red, or under
// the red hold before the start runs: it opens nothing, not even a PortAudio
// scan, and returns errMicStartPaused. A start a pause cancelled ends no
// resume's state: the gate can be open again for a later Resume by then, and
// that Resume's own start ends it.
func (g *captureGate) startUnderRed(start func() error) error {
	err := errMicStartPaused
	if !g.isClosed() {
		err = g.openUnderRed(func() error {
			if g.isClosed() {
				return errMicStartPaused
			}
			return start()
		})
	}
	if !errors.Is(err, errMicStartPaused) {
		g.finishResume()
	}
	return err
}

// lightWentOff reports whether the light was written, or read back, as
// anything but red since the microphone last opened under confirmMicOpen.
func (g *captureGate) lightWentOff() bool {
	return g.lightOffs != nil && g.lightOffs() != g.redMark.Load()
}

// closedSinceMicOpen reports whether the gate has closed since the
// microphone's last red confirmation began (markMicOpen), or was closed then:
// also when a resume has opened it again since, and isClosed reads open.
func (g *captureGate) closedSinceMicOpen() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.openMarked && g.closings != g.openMark
}

// closingSignal returns a channel that is closed once the gate is closed: at
// once if it is closed now, else at its next closing.
func (g *captureGate) closingSignal() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closing
}

// micHeld reports to onMicHeld that a pause could not release the microphone
// (true), or that it is released after all (false).
func (g *captureGate) micHeld(held bool) {
	if g.onMicHeld != nil {
		g.onMicHeld(held)
	}
}

// micClosed drops the audio the recorder keeps for the next session's start,
// then tells the light that the mic loop closed the microphone: the light
// follows the open microphone, so it may now go off. Audio from before the
// light went off, for a pause, a hold for the light, a stall or a light that
// read back off, never leads a recording that starts after it reads red
// again.
func (g *captureGate) micClosed() {
	if g.dropHeldAudio != nil {
		g.dropHeldAudio()
	}
	if g.afterMicClose != nil {
		g.afterMicClose()
	}
}

// lightUnconfirmed hands a red confirmation that failed for a microphone open
// to the light guard, which holds the gate for the light: a light that reads
// back off while the controller wants it off passes the controller's own
// check, so only a confirmation finds it broken.
func (g *captureGate) lightUnconfirmed(err error) {
	if g.onLightUnconfirmed != nil && errors.Is(err, errLightNotConfirmed) {
		g.onLightUnconfirmed(err)
	}
}

// waitForInflightWrites waits, up to writeWait, until no write that passed the
// gate before it closed is still running. It reports false if one still is.
func (g *captureGate) waitForInflightWrites() bool {
	expired := false
	timer := time.AfterFunc(g.writeWait, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		expired = true
		g.writesDone.Broadcast()
	})
	defer timer.Stop()

	g.mu.Lock()
	defer g.mu.Unlock()
	for g.writing > 0 {
		if expired {
			return false
		}
		g.writesDone.Wait()
	}
	return true
}

func (g *captureGate) finishWrite() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.writing--
	g.writesDone.Broadcast()
}

// IsPaused reports the switch: true from Pause until Resume.
func (g *captureGate) IsPaused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.switchOff
}

// finishResume ends the resuming state of the latest Resume once its start of
// the microphone has finished, whether it worked or failed (Deepgram then
// connects in the background):
// readiness then reports what is up and what is not. A start that finishes
// while the gate is closed again does not end the next Resume's state; that
// Resume's own start does. A start a pause cancelled (errMicStartPaused) must
// not call it, as the gate can be open again for a later Resume by then;
// startUnderRed keeps that rule for the microphone start-up.
func (g *captureGate) finishResume() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed {
		g.starting = false
	}
}

// isClosed reports the gate: true while no audio passes. It stays true after
// Resume until the pause has settled and the gate opens.
func (g *captureGate) isClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

// capturing reports whether the unit records: the gate is open, the
// microphone device is capturing, and its audio reaches the recording.
func (g *captureGate) capturing(mic interface{ IsOpen() bool }) bool {
	return !g.isClosed() && mic.IsOpen() && g.audioFlowing()
}

// sleepUnlessPaused sleeps for d, or until the gate closes or ctx ends. The mic
// loop backs off with it, so a pause closes the device at once, and shutdown
// ends the loop at once, not after the backoff.
func (g *captureGate) sleepUnlessPaused(ctx context.Context, d time.Duration) {
	g.mu.Lock()
	closing := g.closing
	g.mu.Unlock()

	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-closing:
	case <-ctx.Done():
	}
}

// waitResumed blocks until the gate is open. It reports false if ctx ends
// first.
func (g *captureGate) waitResumed(ctx context.Context) bool {
	g.mu.Lock()
	resumed := g.resumed
	g.mu.Unlock()

	select {
	case <-resumed:
		return true
	case <-ctx.Done():
		return false
	}
}

// prepareMicOpen runs beforeMicOpen before a resume opens the microphone, and
// before its red confirmation, so the recording light does not turn red while
// it waits. Capture reports resuming meanwhile. It reports false if the gate
// closes (a pause, or a hold for the light) or ctx ends first; the start then
// opens nothing.
func (g *captureGate) prepareMicOpen(ctx context.Context) bool {
	if g.beforeMicOpen == nil {
		return true
	}
	g.mu.Lock()
	closing := g.closing
	g.preparing = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.preparing = false
		g.mu.Unlock()
	}()
	return g.beforeMicOpen(ctx, closing)
}

// Writer returns a writer that forwards audio to dst only while the gate is
// open, and otherwise drops it and returns errGateClosed.
func (g *captureGate) Writer(dst io.Writer) io.Writer {
	return &gatedWriter{gate: g, dst: dst}
}

type gatedWriter struct {
	gate *captureGate
	dst  io.Writer
}

// gateStampedWriter receives the gate closing count captured when its Write
// passed the capture gate. It uses the same count to refuse side effects once
// a later gate closing invalidates an in-flight write.
type gateStampedWriter interface {
	WriteWithGateStamp(p []byte, gate *captureGate, closings int) (int, error)
}

// Write records p, only while the light has stayed red, and the gate open,
// since the microphone opened under a red confirmation. It reads the light
// back first (checkLight), so a light that went off, also from outside Ghost
// Wispr (an unplug, the blink(1)'s watchdog, another `ghost-wispr light-off`),
// stops the audio at once, not at the light controller's next look. Once the
// light was not red at some point since the microphone opened (lightWentOff),
// the audio is dropped with errLightWentOff; once the gate closed since then
// (a pause, or a hold for the light, also one a resume has ended), with
// errClosedSinceMicOpen. Some of that audio, and whatever the microphone still
// holds, may have been captured with the light off or during the pause, so
// the mic loop closes the microphone and opens it again under a new red
// confirmation.
func (w *gatedWriter) Write(p []byte) (int, error) {
	// The microphone read p just now: its time, before the light's read can
	// hold p back, times p's words for the voice.
	if m, ok := w.dst.(readMarker); ok {
		m.markRead(time.Now())
	}
	g := w.gate
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return 0, errGateClosed
	}
	if g.openMarked && g.closings != g.openMark {
		g.mu.Unlock()
		return 0, errClosedSinceMicOpen
	}
	closings := g.closings
	g.writing++
	g.mu.Unlock()
	defer g.finishWrite()
	if g.checkLight != nil {
		g.checkLight()
	}
	if g.lightWentOff() {
		return 0, errLightWentOff
	}
	if writer, ok := w.dst.(gateStampedWriter); ok {
		n, err := writer.WriteWithGateStamp(p, g, closings)
		if err == nil {
			g.audioAt.Store(time.Now().UnixNano())
			g.noteRecording(closings)
		}
		return n, err
	}
	n, err := w.dst.Write(p)
	if err == nil {
		g.audioAt.Store(time.Now().UnixNano())
		g.noteRecording(closings)
	}
	return n, err
}

// noteRecording runs onRecording at the first audio that reached the
// recording since the gate opened into recording, unless the gate has closed
// since that audio passed it.
func (g *captureGate) noteRecording(closings int) {
	g.mu.Lock()
	due := g.recordingDue && !g.closed && g.closings == closings
	if due {
		g.recordingDue = false
	}
	g.mu.Unlock()
	if due && g.onRecording != nil {
		g.onRecording()
	}
}

// writeTapIfCurrent gives p to tap only while the gate is still in the
// closing generation in which the write began. Holding mu across the tap
// write orders it before a closing's Tap.Reset, or drops it after one.
func (g *captureGate) writeTapIfCurrent(tap io.Writer, p []byte, closings int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.closings != closings {
		return
	}
	_, _ = tap.Write(p)
}

// captureReadiness is what /healthz/ready reads of capture: the gate's
// MicHold, and no_audio while the gate and the microphone are open but no
// audio reaches the recording. The unit records nothing then, so readiness
// fails, and reports no_audio for the microphone.
type captureReadiness struct {
	capture *captureGate
	mic     interface{ IsOpen() bool }
}

func (r captureReadiness) MicHold() string {
	if hold := r.capture.MicHold(); hold != "" {
		return hold
	}
	if r.capture.captureState(r.mic) == captureNoAudio {
		return captureNoAudio
	}
	return ""
}

// captureSessions is the part of *session.Manager a capture pause uses.
type captureSessions interface {
	PauseCapture()
	WaitForSessionStarts()
	ResumeCapture()
	ActiveSession() (string, time.Time)
	AwaitFinalize() <-chan struct{}
	ForceEndSessionOf(ctx context.Context, id string) error
}

// deepgramFinalizer asks Deepgram for final results on the audio it already has.
type deepgramFinalizer interface{ Finalize() error }

// newSessionCaptureGate returns the capture gate the app uses. deepgram returns
// the live Deepgram client, or nil when there is none.
//   - Every gate closing, a pause or a light hold, blocks new sessions and
//     closes the gate.
//   - The closing then settles: it waits out a session start already under
//     way, Deepgram is asked to finalize, the call and its reply get up to
//     finalizeWait to reach the session that was recording, and that session
//     ends (after any other end of it already under way), so its last words
//     are kept and its recording is closed. The settle ends only that
//     session: a session the words after a resume opened is not its to end.
//   - After the next opening drops preroll audio from before the closing,
//     sessions start again, all before audio flows.
//   - Every close of the microphone, which turns the light off, drops the
//     audio the recorder keeps for the next session's start too.
//
// Every wait before the gate opens is bounded except on the database and on
// the recording file: captureWriteWait for a write in flight at the pause,
// finalizeWait for Deepgram, and the recorder's encode time limit for a session
// end (audio.encodeTimeout). The session start the settle waits out and the
// session end write to the database, which has one connection; the session end
// and the preroll drop take the recorder's lock, which a write to the
// recording file holds. Those waits last as long as the database or the file
// write does. A session end that fails is retried, first after endRetry, until
// it succeeds. The gate stays closed until the paused session is sealed and
// its recording closed: opening it while that session can still take words
// would file speech after the resume into it. The session is sealed once its
// end waits before its clearing write (session.Manager's endSession); the gate
// can open then, without waiting for that end's wait for the voice's queued
// record writes (voiceLink.BeforeSessionEnd, up to 5 s), and the words spoken
// meanwhile wait for the next session, which the end opens. An end that then
// fails keeps the session sealed until a retry ends it (ResumeCapture). A
// recording that cannot be saved is given up after five
// attempts, and the session ends without it (its raw audio stays on disk), but
// a database that stays stuck or keeps failing, or a write to the recording
// file that never returns, keeps the microphone off until it recovers or the
// process restarts; the capture reports resuming, then stalled, meanwhile.
//
// At shutdown (ctx ends) the pause stops retrying the session end, and the
// gate's opening opens nothing (stopCtx): the mic loops drop every buffer
// written after shutdown began anyway, and end.
func newSessionCaptureGate(ctx context.Context, sessions captureSessions, preroll interface{ DiscardPreroll() }, deepgram func() deepgramFinalizer, finalizeWait, endRetry time.Duration, logf func(string, ...any)) *captureGate {
	var g *captureGate
	g = newCaptureGate(
		sessions.PauseCapture,
		func() {
			settleCapturePause(ctx, sessions, deepgram(), finalizeWait, endRetry, logf, g.captureStepsDone)
		},
		func() {
			preroll.DiscardPreroll()
			sessions.ResumeCapture()
		},
	)
	g.dropHeldAudio = preroll.DiscardPreroll
	g.stopCtx = ctx
	return g
}

// settleCapturePause settles a capture pause: it waits out a session start
// under way, asks Deepgram to finalize, then ends the session current then,
// and only that one, retrying a failed end. stepsDone, when not nil, runs
// once capture's own steps are done, just before the end: the gate can open
// once that end waits before its clearing write (captureGate.endWaiting).
func settleCapturePause(ctx context.Context, sessions captureSessions, dg deepgramFinalizer, finalizeWait, endRetry time.Duration, logf func(string, ...any), stepsDone func()) {
	// A session start under way finishes before anything else, so its session
	// is the one this pause ends. Its database writes are not bounded. No
	// session starts after it while capture is paused.
	sessions.WaitForSessionStarts()
	paused, _ := sessions.ActiveSession()

	if dg != nil {
		// With no session recording, Deepgram's reply is dropped, but Finalize
		// still clears the audio it holds so none of it reaches a later session.
		var finalized <-chan struct{}
		if paused != "" {
			finalized = sessions.AwaitFinalize()
		}
		// The call can block on a half-open socket. Past finalizeWait the pause
		// goes on without it; a late call only finalizes early whatever Deepgram
		// then holds, since it dropped the buffered audio before it blocked.
		called := make(chan error, 1)
		go func() { called <- dg.Finalize() }()
		deadline := time.NewTimer(finalizeWait)
		select {
		case err := <-called:
			if err != nil {
				slog.Warn("finalize deepgram on capture pause", "error", err)
			}
			if finalized != nil {
				select {
				case <-finalized:
				case <-deadline.C:
					logf("capture pause: no final transcript from deepgram within %v", finalizeWait)
				}
			}
		case <-deadline.C:
			slog.Warn("capture pause: deepgram finalize did not return in time", "waited", finalizeWait)
		}
		deadline.Stop()
	}

	if stepsDone != nil {
		stepsDone()
	}

	// Not bounded by a deadline: the end waits for any other end of the session
	// already under way, then for the recorder's lock, then encodes (bounded by
	// the recorder's encode time limit) and writes the database, which is not.
	// An end that fails leaves the session current, so it is retried until it
	// succeeds, or until shutdown; giving up would open the gate onto that
	// session.
	wait := endRetry
	for {
		err := sessions.ForceEndSessionOf(ctx, paused)
		if err == nil || errors.Is(err, session.ErrNoActiveSession) || ctx.Err() != nil {
			return
		}
		slog.Warn("end session on capture pause failed; retrying", "retry_in", wait, "error", err)
		retry := time.NewTimer(wait)
		select {
		case <-retry.C:
		case <-ctx.Done():
			retry.Stop()
			return
		}
		wait = min(2*wait, captureEndRetryMax)
	}
}
