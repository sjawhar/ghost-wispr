package audio

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"
	"weak"

	"github.com/sjawhar/ghost-wispr/internal/monoclock"
)

// Inputs the Output mixes. Any other name makes an input of its own. While
// the chime input has a sound to play, the voice input is ducked (duckGain).
const (
	InputVoice = "voice"
	InputChime = "chime"
)

// duckGain is the voice input's gain while a sound plays on the chime input:
// 15 dB down. Wispr's speech reaches +0.9 dBTP and its loudest sound -3.9
// dBTP, so ducked, the speech and the sound together stay 1.5 dB under full
// scale; and each sound, 4.6 to 6.4 LU softer than the loudest of the speech,
// is 8.8 LU or more louder than the speech under it (TestSoundsOverSpeech).
// The sound itself keeps its level.
const duckGain float32 = 0.17782794 // 10^(-15/20)

// MaxWriteFrame is the longest frame Playback.Write takes.
const MaxWriteFrame = 20 * time.Millisecond

// InputQueue is the most audio one input holds: a Write that would queue more
// waits until the stream has taken some.
const InputQueue = 200 * time.Millisecond

// OutputIdleClose is how long the Output keeps its stream open with nothing
// queued on any input. The Jabra's light cannot change while a stream is open
// on it, so a resume waits for the close (captureDevice.prepareLightForOpen):
// this is how long a resume waits after the last sound.
const OutputIdleClose = 300 * time.Millisecond

// outputFrame is how much audio the Output mixes and writes to the stream at
// a time, one ALSA period. A Cancel takes effect before the next frame.
const outputFrame = 10 * time.Millisecond

// outputHistory is the minimum history of each input's part in the stream.
// A stream reporting a larger buffer expands it for cancellation and replay.
const outputHistory = 100 * time.Millisecond

// outputAhead is how far the Output may run ahead of real time on a stream
// that never makes a write wait, as ALSA's null PCM. A device's stream makes
// it wait once its buffer is full, well before that.
const outputAhead = 100 * time.Millisecond

// speechEndHold is how long an input has nothing to play before its speech
// ends, so that a writer a moment late with its next frame does not end it.
// It ends no sooner than the stream has moved past its last audio by the
// history a Drop can give back (mixFrame).
const speechEndHold = 100 * time.Millisecond

// outputCloseWait is how long Close waits for the mixer to close its stream
// (OutputConfig.CloseWait).
const outputCloseWait = 5 * time.Second

var (
	// ErrOutputClosed ends every playback once the Output is closed.
	ErrOutputClosed = errors.New("speaker output closed")
	// ErrCancelled ends a playback that Cancel, or a PortAudio teardown,
	// silenced.
	ErrCancelled = errors.New("speaker playback cancelled")
	// ErrDeviceLost ends a playback some of whose samples the device
	// discarded where no replay could give them back, or held unsettled
	// before such a loss (Output.lose): what it settled before stays, and
	// no more of it settles.
	ErrDeviceLost = errors.New("speaker device lost audio it was given")
	// ErrFrameTooLong is what Write returns for a frame longer than
	// MaxWriteFrame.
	ErrFrameTooLong = errors.New("frame longer than 20 ms")
	// ErrInvalidFormat is what Write returns for audio that is not whole
	// frames of PCM16 at a positive rate and channel count.
	ErrInvalidFormat = errors.New("invalid PCM16 format")
)

// PlaybackStream is a playback stream on the speaker device: ALSA's on Linux
// (alsaStream), PortAudio's elsewhere. Only the Output's mixer calls it.
type PlaybackStream interface {
	// Write plays frame, mono PCM16 at the stream's rate, and waits while the
	// device's buffer is full.
	Write(frame []int16) error
	// Drop takes back what the device holds and the room has not heard,
	// and reports how many of the last frames written that was, for the
	// Output to write again without a cancelled input. A stream that cannot
	// tell takes back nothing and reports 0.
	Drop() (frames int, err error)
	// Close stops the stream, dropping what the device holds, and releases
	// the device.
	Close() error
}

// BufferedPlaybackStream optionally reports the device's granted buffer in
// frames, so Output retains enough history until that audio has played.
type BufferedPlaybackStream interface {
	BufferFrames() int
}

// PlaybackDelayStream reports audio accepted by the stream but not yet played.
// Delay must fail when its playback position cannot be measured reliably.
// With playPosition, it is the device's account of what it played, which
// alone settles a playback's samples (Settled).
type PlaybackDelayStream interface {
	Delay() (time.Duration, error)
}

// InterruptiblePlaybackStream is a stream that hears when a Cancel or
// CancelPlaybacks asks the mixer to take back what the device holds
// (PlaybackStream.Drop). After Interrupt, a Write that waits on a full
// device returns nil at once without taking its frame, and so does each
// such Write until the Drop, which gives those frames back with the rest;
// meanwhile Delay counts them unplayed. A device that stops playing (a
// page paused for its listener) then holds the mixer from no take-back.
// Interrupt runs under the Output's lock: it must not call the Output, and
// must not wait.
type InterruptiblePlaybackStream interface {
	PlaybackStream
	Interrupt()
}

type playPositionStream interface {
	playPosition() (playPosition, bool)
}

// OutputConfig configures an Output.
type OutputConfig struct {
	// Device is the speaker_device setting: on Linux an ALSA PCM or a sound
	// card's id or name (playbackDevice); "" is the system default.
	Device string
	// Opening and Closing bracket each stream: Opening runs just before the
	// stream opens, and Closing once the Output is done with it, whether it
	// opened or not, and must call closeStream, which closes it and returns
	// the stream's close error (nil when none opened). The Jabra mute button
	// uses them to keep the Jabra's light from changing while a stream is open
	// on the Jabra. With no Closing, a close that fails is logged.
	Opening func()
	Closing func(closeStream func() error)
	// IdleClose is how long the stream stays open with nothing queued; 0 is
	// OutputIdleClose.
	IdleClose time.Duration
	// CloseWait is how long Close waits for the mixer to finish with its
	// stream; 0 is outputCloseWait. Tests set it.
	CloseWait time.Duration
	// Open opens a stream on the device and reports its rate; nil opens the
	// speaker device (OpenSpeakerStream). Tests set it.
	Open func(device string) (stream PlaybackStream, rate int, err error)
	// Underrun, when set, runs on the mixer's goroutine after each write in
	// which the stream found the device run dry, as the speaker trace saves
	// its capture then (SpeakerTrace.Underrun). It must not block.
	Underrun func()
	// Stamp reads the Output's stamps of the two clocks; nil is
	// monoclock.Now. Tests set it to hold a stamp's read up.
	Stamp func() monoclock.Stamp
}

// SpeechEvent reports that an input's audio started or ended on the stream,
// for barge-in. A speech ends once its input has had nothing to play for
// speechEndHold and the device can no longer give its audio back, or at once
// on Cancel.
type SpeechEvent struct {
	Input string
	// Speech numbers the speech among all the Output's speeches, on any
	// input, from 1: its start, its end and its audible event carry the same
	// number, so that a listener can tie them together.
	Speech  uint64
	Started bool // false: the speech ended
	// Cancelled is true when a Cancel cut the speech: it took back audio the
	// room had not heard, or dropped audio still queued.
	Cancelled bool
	// At is when the stream took the frame with the speech's first audio, on
	// a start, or, on an end, the frame with its last audio, replayed after
	// a Drop included: in each case once the stream's write returned, on the
	// system clock. A cancelled end's At is when the mixer took the Cancel
	// in. The room hears the audio later, by as much as the device holds.
	// A speech the stream took no audio of, as one cut before its first
	// frame was written, has no events.
	At time.Time
	// AudibleEnd is the measured time the last sample left the device buffer.
	// It is zero on starts, cancellations, and when no reliable account exists.
	AudibleEnd time.Time
	// AudibleEndMono is CLOCK_MONOTONIC at AudibleEnd, measured with the
	// device's position. It is zero when that clock could not be read.
	AudibleEndMono int64
	// AtMono is CLOCK_MONOTONIC in nanoseconds, read with At (monoclock), for
	// the voice's timing log; 0 when it could not be read.
	AtMono int64
	// Played, on an end, is how much of the input's audio the stream took in
	// the speech, less what a Cancel took back from the device.
	Played time.Duration
	// Owner is the owner of the playback whose audio started the speech
	// (Begin), on its start and on its end, whatever ended it: a cut, its
	// end, or the stream's close. A listener tells whose speech an event is
	// from it, not from when the event comes. Nil for a playback begun with
	// none. Each listener gets its own copy.
	Owner any
}

// JoinEvent reports that the audio of a playback of owner Owner played in a
// speech another playback started (SpeechEvent.Owner names that one's
// owner): audio queued while a speech is under way joins it, and has no
// start of its own. It comes once for each playback and speech it joined,
// after that speech's end, in the order the speech first took each, and only
// once the stream took a frame that holds the playback's audio, before any
// Cancel of its input came, as a speech's start does. A playback whose audio
// no frame the stream took holds, as one cut before its first frame or whose
// first frame the stream refused, has no JoinEvent, as it has no
// SpeechEvent.
type JoinEvent struct {
	Input  string
	Speech uint64 // the speech it joined (SpeechEvent.Speech)
	Owner  any
}

// AudibleEvent reports when a speech's first sample left the stream's buffer
// for the speaker device, by the stream's own account: its delay, read at a
// write while the stream ran, with the clock around the read. The device
// plays a sample a latency after that, the same for every input, so the
// acceptance driver can time one input's sound against another's in one
// recording of the room, and the latency cancels. The Output reports it only
// once that time has passed with nothing disrupting the stream since the
// write that carried the sample (settleAudibles): a suspend, a resume, a
// discard, a replay, an underrun or a failure can make the sample play at
// another time than the account said, and then no time is given.
type AudibleEvent struct {
	Input string
	// Speech is the number of the speech this event times, as its
	// SpeechEvents carry it.
	Speech uint64
	// At is when the speech's first queued sample left the buffer: Mono on
	// CLOCK_MONOTONIC, in nanoseconds, good to within Err, and Wall the wall
	// clock at that instant, read with the account and moved by as much. A
	// resampled input's output can be nonzero up to Lead before it: its
	// filter's span.
	At        monoclock.Stamp
	Lead, Err int64
	// Disruptions counts the replays, underruns, suspends and stream
	// failures the Output had had when it reported the event; none came
	// between the sample's write and At.
	Disruptions uint64
}

// Output plays audio on the speaker device through one playback stream that
// mixes named inputs, such as the voice and the chime. The stream opens when
// the first frame is queued on any input, and closes once IdleClose has
// passed with nothing queued on any; Opening and Closing bracket it. Each
// input takes PCM16 at the rate its writer declares and resamples it to the
// stream's, holds at most InputQueue, and reports its speech starting and
// ending. While the chime input has a sound to play, the voice input plays
// 15 dB down (duckGain), so that the two never clip together; its gain moves
// over one frame, and down before the sound starts. Cancel silences an input
// before the next frame: it takes back what the device holds
// (PlaybackStream.Drop) and plays the other inputs' part of it again. A call
// input (CallInput) is pulled instead: the mixer takes 10 ms of the call from
// it at each frame, and it keeps the stream open until its Close.
//
// On Linux the stream is the ALSA playback PCM the Device setting names, and
// nothing else: no capture device, and no PortAudio, whose initialization
// opens every capture PCM. So it needs no red recording light, and plays
// while capture is paused.
type Output struct {
	cfg OutputConfig

	mu     sync.Mutex
	inputs map[string]*outputInput
	order  []*outputInput // in the order they were made
	// calls are the call inputs (CallInput), in the order they were made:
	// each counts as queued until its Close.
	calls  []*CallInput
	closed bool
	// closeNow asks the mixer to close its stream before its next frame, for
	// a PortAudio teardown (stopForTeardown) or Close.
	closeNow bool
	// abandoned says Close gave the open stream up (abandonStream): the
	// mixer writes nothing more to it (gone).
	abandoned bool
	// dropNow asks the mixer to take back what the device holds and play it
	// again without the inputs Cancel silenced, or the playbacks
	// CancelPlaybacks ended.
	dropNow bool
	// interrupt tells the open stream that dropNow was set, when it is an
	// InterruptiblePlaybackStream (mix); nil otherwise.
	interrupt func()
	// waiting holds the wake channel of each Write and Drain that waits for
	// the stream to take audio or a playback to end. It keeps its room
	// (changed, waitRoom), so a Write that waits allocates nothing.
	waiting []chan struct{}
	// mixed counts the frames mixed, and written the last of them the
	// stream has taken: a Drain waits for its playback's last frame.
	mixed, written uint64
	// safeFrame is the last frame the device has played, by its own account
	// read after a write (deviceAccount), and that is beyond the history a
	// Drop can return; a stream that closed idle played every frame. A
	// playback's samples up to it have settled (Settled). historyFrames is
	// the stream's history in whole frames, rounded up, and frameSamples a
	// frame's samples.
	safeFrame, historyFrames uint64
	frameSamples             int
	// playbacks is each playback Begin made, held weakly, so that a device
	// loss can end those it reaches (lose) without keeping any alive.
	// lossSafe is safeFrame when the device last lost audio no replay could
	// give back, and lostThrough the last frame it lost: no playback's
	// settled prefix crosses a frame in (lossSafe, lostThrough], whatever a
	// later account says (settledLocked).
	playbacks             []weak.Pointer[Playback]
	lossSafe, lostThrough uint64
	// pos is how many samples the open stream has been given, the position
	// of the next frame.
	pos int64
	// ducked is how far the voice input was ducked at the end of the last
	// frame mixed: 0 at its full gain, 1 at duckGain; voicePlayed is whether
	// it had audio in that frame.
	ducked      float32
	voicePlayed bool
	// wake has a value once a Write queued audio, or on Close, for the mixer
	// waiting without a stream.
	wake chan struct{}
	done chan struct{} // closed once the mixer has returned

	listeners map[int]func(SpeechEvent)
	nextID    int
	events    []SpeechEvent
	eventWake chan struct{}
	// deliverMu lets one delivery of events run at a time (deliver), and
	// fns is its listeners' list, kept between deliveries.
	deliverMu sync.Mutex
	fns       []func(SpeechEvent)
	// eventsSpare, audiblesSpare and joinsSpare are the queues the last
	// delivery gave its listeners, emptied: the next delivery puts each in
	// its queue's place, so that the Output queues events in steady state
	// without allocating (queuedEvents). Only deliver uses them (deliverMu).
	eventsSpare   []SpeechEvent
	audiblesSpare []AudibleEvent
	joinsSpare    []JoinEvent
	// nowMono is CLOCK_MONOTONIC, read right after the time.Now of the step
	// under way (next, endAll, retake, closeIdle), for the SpeechEvents it
	// reports with that time.
	nowMono int64
	// speeches counts the speeches started so far, on any input
	// (SpeechEvent.Speech).
	speeches uint64

	// hear holds the listeners for audible events, and audibles the events
	// queued for them (OnAudible); timed holds the events timed that wait for
	// their time to pass (settleAudibles); disruptions counts the replays,
	// underruns, suspends and failures so far (AudibleEvent.Disruptions).
	hear        map[int]func(AudibleEvent)
	audibles    []AudibleEvent
	timed       []timedAudible
	disruptions uint64
	hearFns     []func(AudibleEvent)

	// stamps is a ring of the last frameStamps frames mixed, each at its
	// number modulo frameStamps, and streamFrom the first frame of the open
	// stream, whose positions count from 0 (SampleTaken).
	stamps     [frameStamps]frameStamp
	streamFrom uint64

	// joining holds the listeners for join events, joins the events
	// queued for them (OnJoin), and joinFns their list, kept between
	// deliveries.
	joining map[int]func(JoinEvent)
	joins   []JoinEvent
	joinFns []func(JoinEvent)
}

// timedAudible is a speech's audible event, timed, the disruptions before the
// write that carried its first sample, the stream's trigger timestamp in the
// account that timed it, and the sample's stream position: it is reported
// once its time has passed with no disruption since, and the stream, read
// then, still runs from that trigger and has played up to the sample
// (settleAudibles).
type timedAudible struct {
	event    AudibleEvent
	since    uint64
	trigger  int64
	position int64
}

// outputInput is one input's queue and its part in the mix. The Output's mu
// guards it.
type outputInput struct {
	name string
	gen  *playGen // the end every playback begun since the last one shares

	// ring holds the queued audio, mono at rate, from head on; segments says
	// which playback each run of it belongs to, oldest first. segments has
	// room for queuedEvents (Begin) and keeps its room (pull, dropCut, end),
	// so playbacks whose audio takes turns in the queue allocate nothing.
	ring     []int16
	head, n  int
	rate     int
	segments []segment

	rs resampler
	// flush is how many samples of silence the resampler still needs to play
	// out the whole of its response to the last queued audio (reach).
	flush int
	// last is the playback whose audio the stream took last.
	last *Playback
	seq  uint64 // the frame being mixed
	// tails are the playbacks whose samples the resampler's filter still
	// holds, each with the count of pushes (pushes) at its last: a later
	// playback keeps the filter running, and a Drain of an earlier one waits
	// for every frame its filter response reaches (render).
	tails  []tail
	pushes uint64
	// window is whose samples the resampler's filter holds, oldest first, in
	// runs (pb nil for silence): rs.taps samples in all, the oldest at
	// window[rs.pos] (filled). A cut drops a playback's there (dropCut).
	window []windowRun

	speaking  bool
	owner     any       // the owner of the playback that started the speech under way (SpeechEvent.Owner)
	cancelled bool      // Cancel silenced its speech: the mixer takes it back and ends it
	unsettled *playGen  // the generation the first Cancel ended in that speech, settling until it ends (endSpeech)
	cancelAt  time.Time // when the first Cancel of the speech came
	cut       bool      // Cancel dropped audio of the speech still queued, or CancelPlaybacks did
	// cutSpeech says CancelPlaybacks ended playbacks the speech played and
	// had the mixer take back the device's audio: the take-back ends the
	// speech (retake).
	cutSpeech bool
	// startFrame is the frame that holds its speech's first audio, which the
	// speech starts with once the stream has taken it (wrote); startPending
	// says it has not yet, and startedAt is when it did.
	startFrame   uint64
	startPending bool
	startedAt    time.Time
	startedMono  int64 // CLOCK_MONOTONIC read with startedAt
	// audibleAt is the stream position of the speech's first queued sample
	// and audibleLead its filter's span, in positions, or -1 when that sample
	// did not land in reach of the frame the speech started in; audibleSince
	// is the disruptions before its first write. Once the speech starts,
	// audiblePending waits for a write at which the stream runs, to time it
	// (timeAudible), unless a disruption came since audibleSince.
	audibleAt, audibleLead int64
	audiblePending         bool
	audibleSince           uint64
	// speech is the number of the input's speech under way
	// (SpeechEvent.Speech).
	speech uint64
	// joins are the playbacks whose audio the speech under way took and that
	// did not start it, in the order it first took each (JoinEvent). The
	// playback that started it is marked as in it from its start (mixFrame),
	// and so joins nothing; no pointer to it is kept, so that the Output
	// holds no playback that played all its audio. joins and endJoins trade
	// arrays at each speech's end and are emptied, not dropped, so that a
	// join allocates nothing (Begin gives each room for queuedEvents).
	joins []pendingJoin

	// takenFrame is the newest frame with its speech's audio that the
	// stream has taken (wrote), and takenAt when. A speech ends once the
	// stream has taken its last audio (lastFrame): an end that comes before,
	// held in endEvent while endPending, waits for the write of endFrame.
	takenFrame uint64
	takenAt    time.Time
	takenMono  int64 // CLOCK_MONOTONIC read with takenAt
	endPending bool
	endFrame   uint64
	endEvent   SpeechEvent
	endJoins   []pendingJoin // the pending end's joins (JoinEvent)
	// audioTo is the stream position just past the speech's last audio: past
	// where its last queued sample lands, after the resampler's delay, or
	// past its last audible sample, the filter's response to that audio, if
	// later. A speech ends only once the stream has moved past it by the
	// history a Drop can give back, and a replay that brings it back stamps
	// the speech's end (replayed).
	audioTo   int64
	endClock  speechEndClock
	landedTo  int       // past the last position of the frame being mixed that holds queued audio (land)
	lastFrame uint64    // the frame that holds its speech's last audio
	quietAt   time.Time // when it ran out of audio; zero while it has some
	spoken    playedTime
	contrib   []float32 // its part in the frame being mixed
	history   []float32 // its part in the stream's last outputHistory: a ring that ends at histPos
	histPos   int
	// held counts, along history, the queued samples whose output each
	// stream position holds, with the rate they were queued at (heldCount),
	// and heldBy is the playbacks they came from (owners): a Cancel takes
	// off what each playback played only its audio it took back, as long as
	// it was queued, though the speech had gaps and the resampler delays it.
	// landed and landedBy are the same for the frame being mixed and, after
	// it, the positions the resampler's delay reaches: landed[j] is the
	// stream position pos+j. unlanded is what of the queued audio the
	// resampler held when Cancel dropped it: it never reaches the stream.
	held, landed     []uint32
	heldBy, landedBy []owners
	unlanded         playedTime
	// histOwn is, along history, each playback's part in the input's output
	// at the position, before the duck, in the order its samples entered the
	// resampler's filter, and histGain the duck. Where one playback's audio
	// is in the filter its part is the output; where several playbacks'
	// are, their parts' sum is the output to within a rounding (ownParts).
	// frameOwn and gain are the same for the frame being mixed.
	// CancelPlaybacks takes a playback's part off (cutHistory): what is left
	// is what the others played, to within that rounding.
	histOwn, frameOwn []posOwners
	histGain, gain    []float32
}

// posOwners is the playbacks whose audio an input's output at one stream
// position holds, each with its part (ownerShare), in the order their samples
// entered the filter: one for most positions, a few where a playback's audio
// meets another's in the resampler's filter, the first two in own and the
// rest in more.
type posOwners struct {
	n    int
	own  [2]ownerShare
	more []ownerShare
}

// ownerShare is a playback's part in an input's output at a position.
type ownerShare struct {
	pb *Playback
	c  float32
}

// reset forgets every owner, keeping more's room.
func (o *posOwners) reset() {
	o.n, o.own = 0, [2]ownerShare{}
	clear(o.more)
	o.more = o.more[:0]
}

// at is the kth owner's share, in order.
func (o *posOwners) at(k int) *ownerShare {
	if k < len(o.own) {
		return &o.own[k]
	}
	return &o.more[k-len(o.own)]
}

// share is pb's share, added last, at zero, if pb had none.
func (o *posOwners) share(pb *Playback) *ownerShare {
	for k := range o.n {
		if s := o.at(k); s.pb == pb {
			return s
		}
	}
	if o.n >= len(o.own) {
		o.more = append(o.more, ownerShare{})
	}
	o.n++
	s := o.at(o.n - 1)
	*s = ownerShare{pb: pb}
	return s
}

// has reports whether pb has a share.
func (o *posOwners) has(pb *Playback) bool {
	for k := range o.n {
		if o.at(k).pb == pb {
			return true
		}
	}
	return false
}

// remove takes pb's share off, keeping the others' order, and reports
// whether it had one.
func (o *posOwners) remove(pb *Playback) bool {
	for k := range o.n {
		if o.at(k).pb != pb {
			continue
		}
		for j := k; j+1 < o.n; j++ {
			*o.at(j) = *o.at(j + 1)
		}
		*o.at(o.n - 1) = ownerShare{}
		if o.n--; o.n >= len(o.own) {
			o.more = o.more[:o.n-len(o.own)]
		}
		return true
	}
	return false
}

// sum is the output the shares make, added in order.
func (o *posOwners) sum() float32 {
	var s float32
	for k := range o.n {
		s += o.at(k).c
	}
	return s
}

// copyFrom makes o hold src's shares, in o's own room. The shares o held
// past src's are cleared, so that its room keeps no playback reachable.
func (o *posOwners) copyFrom(src *posOwners) {
	o.n, o.own = src.n, src.own
	if len(o.more) == 0 && len(src.more) == 0 {
		return
	}
	if len(o.more) > len(src.more) {
		clear(o.more[len(src.more):])
	}
	o.more = append(o.more[:0], src.more...)
}

// owners is who the queued samples a stream position holds came from, as
// one position of a downsampled input can hold the end of one playback and
// the start of the next: first, the playback of its first samples, and
// firstN of them, once another's sample landed there; and last, the
// playback of its latest run of samples, and lastN of them. A take-back of
// the position takes off each of those two exactly its own samples. Samples
// of others between them, of a playback shorter than a resampling step or
// of an earlier run of last's, are taken off no one: those playbacks keep
// them as played, as main keeps every sample of a position but its last
// playback's, and none loses audio the room heard.
type owners struct {
	last, first   *Playback
	firstN, lastN int
}

// tail is a playback whose last sample the resampler took at push last.
type tail struct {
	pb   *Playback
	last uint64
}

// heldCount packs n queued samples at rate, the samples whose output one
// stream position holds (outputInput.held); addHeld unpacks them.
func heldCount(n, rate int) uint32 { return uint32(n)<<24 | uint32(rate) }

// addHeld adds the samples packed in v (heldCount).
func (p *playedTime) addHeld(v uint32) {
	if v != 0 {
		p.add(int(v&(1<<24-1)), int(v>>24))
	}
}

type segment struct {
	pb *Playback
	n  int
}

// pendingJoin is a playback that joined a speech (JoinEvent): its owner, the
// frame that holds its first sample in the speech, and whether the stream
// took that frame before a Cancel came, which reports it.
type pendingJoin struct {
	owner any
	frame uint64
	taken bool
}

// takeJoins marks taken each of joins whose frame the stream took with frame
// seq, at at, unless a Cancel came before (cancelled at cancelAt), as a
// speech's start is (wrote).
func takeJoins(joins []pendingJoin, seq uint64, cancelled bool, cancelAt, at time.Time) {
	for i := range joins {
		if j := &joins[i]; !j.taken && j.frame <= seq && (!cancelled || cancelAt.After(at)) {
			j.taken = true
		}
	}
}

// Playback is one writer's audio on an input, such as one spoken answer. Its
// writes play in order until Cancel or CancelPlaybacks ends it. An input
// plays the audio of its playbacks in the order it was queued, so give an
// input one writer at a time.
type Playback struct {
	out   *Output
	in    *outputInput
	owner any           // whose speech it is (Begin); its events carry it (SpeechEvent.Owner)
	wake  chan struct{} // signalled when its one writer's Write may go on; Drain and WaitSettled wait on their own
	// Guarded by out.mu:
	gen     *playGen
	pending int    // samples queued and not yet taken by the stream
	seq     uint64 // the frame that took its last sample
	speech  uint64 // latest Output speech that has taken samples from this playback, or that it started
	played  playedTime
	// taken counts its samples the mixer has pulled, in written order, each
	// counted at the stream position it lands at (land). marks is a ring of
	// the last frames that hold any of them, markN of them from markHead:
	// each frame's number and how many of its samples land in it or before
	// it. ringFloor is how many samples are older than the ring, which
	// SampleTaken no longer times; markFloor is how many of those had
	// settled when their mark left it, the settled prefix with no mark left
	// (settledAt), which a mark that leaves unsettled does not raise.
	// dropped is how many landed before the first one the resampler held
	// when a Cancel, a failure or Close dropped them, which no stream takes;
	// -1 when none were dropped (SampleTaken).
	taken           int64
	marks           []sampleMark
	markHead, markN int
	ringFloor       int64
	markFloor       int64
	dropped         int64
	unlanding       int64 // scratch of dropLanded
	// cut says CancelPlaybacks ended it. runs[:nruns] are the stream
	// positions its audio reached on the stream that began at frame
	// runStream (streamFrom), its filter's response included, oldest first,
	// those the history has let go of dropped (reach). They have a fixed
	// room, so that the mixer allocates none: past it, a new run joins the
	// last one, the gap between them included, which only has a reader look
	// at a few positions that do not name the playback.
	cut       bool
	runStream uint64
	runs      [playbackRuns]posRun
	nruns     int
}

// playbackRuns is the room for a playback's runs: a gap in its audio within
// the history starts a run, and its audio meets few in 100 ms.
const playbackRuns = 8

// posRun is the stream positions [from, to).
type posRun struct {
	from, to int64
}

// windowRun is n samples in a row in the resampler's filter from pb, nil for
// silence (outputInput.window).
type windowRun struct {
	pb *Playback
	n  int
}

// sampleMark is a frame that holds a playback's samples: its number, and
// how many of the playback's samples land in it or before it.
type sampleMark struct {
	frame uint64
	end   int64
}

// sampleMarks is how many frames a playback's ring of marks holds at least:
// 10 s of its audio, a frame of 10 ms (outputFrame) apiece.
const sampleMarks = 1024

// markHeadroom is how many frames past a stream's history a playback can
// hold unsettled marks for: the frame being mixed, the one before it that the
// stream has not yet taken, and the frames a resampler's lag reaches into.
const markHeadroom = 4

// frameStamp is a frame the mixer mixed: its number, the stream position of
// its first sample, its length, and, once the stream took it, when, on both
// clocks (SampleTaken). A replay that writes its positions again stamps it
// again.
type frameStamp struct {
	frame uint64
	pos   int64
	n     int
	taken bool
	at    time.Time
	mono  int64
}

// frameStamps is how many of the last frames the Output keeps the stamps of:
// 20 s, more than the 10 s of positions each playback keeps.
const frameStamps = 2048

// playGen is how the playbacks begun on an input since its last end ended:
// err is nil until Cancel (ErrCancelled), a stream failure or Close
// (ErrOutputClosed) ends them all. An input that ends starts a new one, so it
// keeps no list of its playbacks. settling is set while a Cancel that ended
// it during a speech waits for the mixer to take it in, which takes off what
// the device gives back unheard (endSpeech): their Drain waits until then.
type playGen struct {
	err       error
	settling  bool
	safeFrame uint64
}

// playedTime adds up audio from its sample count at each rate, exactly.
type playedTime struct {
	done    time.Duration
	rate    int
	samples int64
}

func (p *playedTime) add(rate, samples int) {
	if rate != p.rate {
		p.done, p.rate, p.samples = p.total(), rate, 0
	}
	p.samples += int64(samples)
}

// sub takes d off, as for audio a drop kept from the room.
func (p *playedTime) sub(d time.Duration) {
	p.done, p.samples = max(0, p.total()-d), 0
}

func (p *playedTime) total() time.Duration {
	if p.rate == 0 {
		return p.done
	}
	return p.done + time.Duration(p.samples)*time.Second/time.Duration(p.rate)
}

// NewOutput makes an Output. It opens no stream until audio is queued.
func NewOutput(cfg OutputConfig) *Output {
	if cfg.Opening == nil {
		cfg.Opening = func() {}
	}
	if cfg.Closing == nil {
		cfg.Closing = func(closeStream func() error) {
			if err := closeStream(); err != nil {
				slog.Warn("speaker stream close failed", "error", err)
			}
		}
	}
	if cfg.IdleClose <= 0 {
		cfg.IdleClose = OutputIdleClose
	}
	if cfg.CloseWait <= 0 {
		cfg.CloseWait = outputCloseWait
	}
	if cfg.Open == nil {
		cfg.Open = OpenSpeakerStream
	}
	o := &Output{
		cfg:       cfg,
		inputs:    map[string]*outputInput{},
		wake:      make(chan struct{}, 1),
		done:      make(chan struct{}),
		listeners: map[int]func(SpeechEvent){},
		hear:      map[int]func(AudibleEvent){},
		joining:   map[int]func(JoinEvent){},
		eventWake: make(chan struct{}, 1),
		// the event queues, their spares (deliver), the audible events that
		// wait for their time (timed) and the Writes that wait for room
		// (waiting)
		events:        make([]SpeechEvent, 0, queuedEvents),
		eventsSpare:   make([]SpeechEvent, 0, queuedEvents),
		audibles:      make([]AudibleEvent, 0, queuedEvents),
		audiblesSpare: make([]AudibleEvent, 0, queuedEvents),
		joins:         make([]JoinEvent, 0, queuedEvents),
		joinsSpare:    make([]JoinEvent, 0, queuedEvents),
		timed:         make([]timedAudible, 0, queuedEvents),
		waiting:       make([]chan struct{}, 0, queuedEvents),
	}
	go o.run()
	go o.dispatch()
	return o
}

// stamp reads the Output's stamp of the two clocks: cfg.Stamp, or
// monoclock.Now when it is nil.
func (o *Output) stamp() monoclock.Stamp {
	if o.cfg.Stamp != nil {
		return o.cfg.Stamp()
	}
	return monoclock.Now()
}

// Begin starts a playback on input, such as InputVoice. owner, which may be
// nil, says whose speech it is: a speech its audio starts carries owner on
// its start and on its end (SpeechEvent.Owner), however late they are
// delivered.
func (o *Output) Begin(input string, owner any) *Playback {
	o.mu.Lock()
	defer o.mu.Unlock()
	in := o.inputs[input]
	if in == nil {
		in = &outputInput{name: input, gen: &playGen{}, tails: make([]tail, 0, 4),
			segments: make([]segment, 0, queuedEvents),
			joins:    make([]pendingJoin, 0, queuedEvents), endJoins: make([]pendingJoin, 0, queuedEvents)}
		o.inputs[input] = in
		o.order = append(o.order, in)
	}
	p := &Playback{out: o, in: in, owner: owner, wake: make(chan struct{}, 1), gen: in.gen, dropped: -1,
		marks: make([]sampleMark, marksFor(o.historyFrames))}
	if o.closed {
		p.gen = &playGen{err: ErrOutputClosed}
		return p
	}
	// A device loss can reach only a playback whose generation runs.
	o.playbacks = slices.DeleteFunc(o.playbacks, func(w weak.Pointer[Playback]) bool {
		q := w.Value()
		return q == nil || q.gen.err != nil
	})
	o.playbacks = append(o.playbacks, weak.Make(p))
	return p
}

// Write queues frame, at most MaxWriteFrame of whole PCM16 frames in format,
// whose channels it mixes down to one. It waits while the input holds
// InputQueue, or holds audio at another rate. Once the playback has ended it
// returns why: ErrCancelled, the stream's failure, or ErrOutputClosed; once
// ctx is done, ctx's error, having queued nothing.
func (p *Playback) Write(ctx context.Context, frame []byte, format AudioFormat) error {
	frames, err := wholeFrames(frame, format)
	if err != nil {
		return err
	}
	if int64(frames)*int64(time.Second) > int64(format.SampleRate)*int64(MaxWriteFrame) {
		return fmt.Errorf("%w: %d frames at %d Hz", ErrFrameTooLong, frames, format.SampleRate)
	}
	o, in := p.out, p.in
	o.mu.Lock()
	defer o.mu.Unlock()
	for {
		if p.gen.err != nil {
			return p.gen.err
		}
		// A writer whose context is done queues nothing: its exchange may
		// have been stopped just before this playback began, after the
		// Cancel that ended the ones before it.
		if err := ctx.Err(); err != nil {
			return err
		}
		if frames == 0 {
			return nil
		}
		if in.rate != format.SampleRate && in.idle() {
			in.setRate(format.SampleRate)
		}
		if in.rate == format.SampleRate && in.n+frames <= len(in.ring) {
			in.push(p, frame, format.Channels, frames)
			select {
			case o.wake <- struct{}{}:
			default:
			}
			return nil
		}
		if err := o.waitRoom(ctx, p.wake); err != nil {
			return err
		}
	}
}

// WriteAll queues pcm, whole PCM16 frames in format, in frames of
// MaxWriteFrame, waiting for room as Write does.
func (p *Playback) WriteAll(ctx context.Context, pcm []byte, format AudioFormat) error {
	if _, err := wholeFrames(pcm, format); err != nil {
		return err
	}
	step := max(1, format.SampleRate*int(MaxWriteFrame/time.Millisecond)/1000) * format.Channels * 2
	for off := 0; off < len(pcm); off += step {
		if err := p.Write(ctx, pcm[off:min(off+step, len(pcm))], format); err != nil {
			return err
		}
	}
	return nil
}

// maxRate and maxChannels bound the PCM16 a Write takes: past them the
// resampler's filter grows long enough to keep the mixer from real time.
const (
	maxRate     = 384000
	maxChannels = 8
)

// wholeFrames reports how many whole frames pcm holds in format.
func wholeFrames(pcm []byte, format AudioFormat) (int, error) {
	if format.Encoding != EncodingPCM16 || format.SampleRate <= 0 || format.SampleRate > maxRate ||
		format.Channels <= 0 || format.Channels > maxChannels {
		return 0, fmt.Errorf("%w: %s at %d Hz with %d channels", ErrInvalidFormat, format.Encoding, format.SampleRate, format.Channels)
	}
	size := 2 * format.Channels
	if len(pcm)%size != 0 {
		return 0, fmt.Errorf("%w: %d bytes is no whole number of %d-byte frames", ErrInvalidFormat, len(pcm), size)
	}
	return len(pcm) / size, nil
}

// Drain waits until the stream has taken all the playback queued, or the
// playback ends, and then returns why it ended. A playback a Cancel ended,
// whose audio the mixer took in the speech the Cancel cut, returns once the
// mixer has taken the Cancel in, which takes off what the device gives back
// of it unheard: its Played is final then, as the text-to-speech voice reads
// it. A playback the mixer took none of in that speech has nothing to take
// back, and returns at once.
func (p *Playback) Drain(ctx context.Context) error {
	o, in := p.out, p.in
	o.mu.Lock()
	defer o.mu.Unlock()
	var wake chan struct{}
	for {
		if err := p.gen.err; err != nil {
			if !p.gen.settling || p.seq == 0 || p.seq < in.startFrame {
				return err
			}
		} else if p.pending == 0 && (in.last != p || in.idle()) && o.written >= p.seq {
			return nil
		}
		if wake == nil {
			wake = make(chan struct{}, 1)
		}
		if err := o.waitRoom(ctx, wake); err != nil {
			return err
		}
	}
}

// Played reports how much of the playback's audio the stream has taken, less
// what a Cancel took back from the device before the room heard it.
func (p *Playback) Played() time.Duration {
	p.out.mu.Lock()
	defer p.out.mu.Unlock()
	return p.played.total()
}

// SpeechProgress snapshots the latest Output speech that has taken this
// playback's audio, its total played duration, and whether Cancel, a stream
// failure or Close ended the playback, under the same lock. Unlike callback
// delivery, this follows the mixer immediately, including reuse after a
// natural speech end, which leaves the playback valid. A playback with no
// mixed audio reports zero generation and duration.
func (p *Playback) SpeechProgress() (generation uint64, played time.Duration, ended bool) {
	p.out.mu.Lock()
	defer p.out.mu.Unlock()
	return p.speech, p.played.total(), p.gen.err != nil
}

// SampleTaken reports when the stream took the frame that holds the stream
// position sample k of the playback reaches, counted from its first written
// sample, at its input's rate: the position after the resampler's delay
// (land). The time is on the clock of SpeechEvent.At, read once the stream's
// write of that frame returned (wrote), or the last write of it again after a
// Drop (replayed), at and mono on the wall clock and CLOCK_MONOTONIC (0 when
// it could not be read). ok is false until that write returned, for a sample
// the stream will never take (a Cancel, a failure or Close dropped it while
// queued or while the resampler held it), for k past what the playback was
// given, and for a sample older than the playback's last 10 s of positions
// (sampleMarks) or the Output's last frames (frameStamps).
func (p *Playback) SampleTaken(k int64) (at time.Time, mono int64, ok bool) {
	o := p.out
	o.mu.Lock()
	defer o.mu.Unlock()
	if k < p.ringFloor || k >= p.taken || p.dropped >= 0 && k >= p.dropped || p.markN == 0 {
		return time.Time{}, 0, false
	}
	// The first frame whose count of samples landed passes k holds it.
	lo, hi := 0, p.markN
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if p.marks[(p.markHead+mid)%len(p.marks)].end > k {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	frame := p.marks[(p.markHead+lo)%len(p.marks)].frame
	s := &o.stamps[frame%uint64(len(o.stamps))]
	if s.frame != frame || !s.taken {
		return time.Time{}, 0, false
	}
	return s.at, s.mono, true
}

// Settled reports the prefix of input samples that the device has played, by
// its own account read after each write (settlePlayed), and that has passed
// beyond the history a Drop can return; a stream with no account settles
// nothing until it closes idle. Once gone is true, the playback's generation
// ended and its prefix will not grow.
func (p *Playback) Settled() (k int64, gone bool) {
	p.out.mu.Lock()
	defer p.out.mu.Unlock()
	return p.settledLocked(), p.gen.err != nil
}

// WaitSettled waits for the requested prefix, the end of the generation, or
// the context. A cut or a device loss ends the wait with ErrCancelled or
// ErrDeviceLost; a stream failure closes the receipt as ErrOutputClosed.
func (p *Playback) WaitSettled(ctx context.Context, k int64) error {
	o := p.out
	o.mu.Lock()
	defer o.mu.Unlock()
	var wake chan struct{}
	for {
		if p.settledLocked() >= k {
			return nil
		}
		if err := p.gen.err; err != nil {
			if errors.Is(err, ErrCancelled) || errors.Is(err, ErrDeviceLost) {
				return err
			}
			return ErrOutputClosed
		}
		if wake == nil {
			wake = make(chan struct{}, 1)
		}
		if err := o.waitRoom(ctx, wake); err != nil {
			return err
		}
	}
}

// mark counts the playback's next sample as landing in frame. The caller
// holds the Output's mu; it runs in the mixer, so it never allocates: Begin
// and the stream's start reserve the ring (reserveMarks).
func (p *Playback) mark(frame uint64) {
	p.taken++
	if p.markN > 0 {
		if last := &p.marks[(p.markHead+p.markN-1)%len(p.marks)]; last.frame == frame {
			last.end = p.taken
			return
		}
	}
	if p.markN == len(p.marks) {
		oldest := p.marks[p.markHead]
		safe := p.out.safeFrame
		if p.gen.err != nil {
			safe = p.gen.safeFrame
		}
		if oldest.frame <= safe {
			p.markFloor = oldest.end
		}
		// An unsettled oldest mark is dropped without raising markFloor:
		// its samples then settle with the next mark's frame, later and never
		// sooner. Only a playback whose ring was reserved for a shorter
		// history than the stream's, or whose stream gives no account, comes
		// here. SampleTaken times none of its samples either way (ringFloor).
		p.ringFloor = oldest.end
		p.markHead = (p.markHead + 1) % len(p.marks)
		p.markN--
	}
	p.marks[(p.markHead+p.markN)%len(p.marks)] = sampleMark{frame: frame, end: p.taken}
	p.markN++
}

// settledAt is how many of the playback's samples landed in frame safe or
// before, by its marks: the settled prefix with safe the last frame played
// (settledLocked). With no mark that old left, it is markFloor. The caller
// holds the Output's mu.
func (p *Playback) settledAt(safe uint64) int64 {
	lo, hi := 0, p.markN
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if p.marks[(p.markHead+mid)%len(p.marks)].frame <= safe {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return p.markFloor
	}
	return p.marks[(p.markHead+lo-1)%len(p.marks)].end
}

// landedLocked is how many of the playback's samples landed in frame or
// before, at most: with no mark that old left, every sample older than the
// ring (ringFloor). The caller holds the Output's mu.
func (p *Playback) landedLocked(frame uint64) int64 {
	if p.markN > 0 && p.marks[p.markHead].frame <= frame {
		return p.settledAt(frame)
	}
	return p.ringFloor
}

// lose records that the device lost the stream's audio before position
// kept back from the last written, which no replay gives back: a suspend
// it could not resume from discarded more than the history holds (replay).
// Every playback whose generation runs and that has samples in the frames
// through the last one lost that have not settled ends with ErrDeviceLost,
// its settled prefix kept as it is: some of them never played, and those
// played before the loss no account proves, as the account after it counts
// only what the device holds since. The frames from safeFrame through that
// last frame are a barrier no settled prefix crosses (settledLocked).
// Playbacks with nothing there play and settle on.
func (o *Output) lose(kept int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	lostTo := o.pos - int64(kept)
	if lostTo <= 0 || o.frameSamples <= 0 {
		return
	}
	last := o.streamFrom + uint64((lostTo-1)/int64(o.frameSamples))
	if last <= o.safeFrame {
		return
	}
	o.lossSafe, o.lostThrough = o.safeFrame, last
	for _, w := range o.playbacks {
		p := w.Value()
		if p == nil || p.gen.err != nil || p.landedLocked(last) <= p.settledAt(o.safeFrame) {
			continue
		}
		p.gen = &playGen{err: ErrDeviceLost, safeFrame: o.safeFrame}
	}
	o.changed()
}

// marksFor is how many marks a playback needs for a stream history of
// history frames.
func marksFor(history uint64) int {
	return max(sampleMarks, int(history)+markHeadroom)
}

// reserveMarks grows the playback's ring to n marks, keeping its marks in
// order. The caller holds the Output's mu, outside the mixer.
func (p *Playback) reserveMarks(n int) {
	if len(p.marks) >= n {
		return
	}
	marks := make([]sampleMark, n)
	for i := range p.markN {
		marks[i] = p.marks[(p.markHead+i)%len(p.marks)]
	}
	p.marks, p.markHead = marks, 0
}

// changed wakes every Write and Drain that waits. The caller holds mu.
func (o *Output) changed() {
	for _, wake := range o.waiting {
		signal(wake)
	}
	clear(o.waiting)
	o.waiting = o.waiting[:0]
}

// Cancel silences input: it drops what the input holds, ends each of its
// playbacks with ErrCancelled, and has the mixer take back what the device
// holds and play the other inputs' part of it again, before its next frame
// (PlaybackStream.Drop). A playback begun after Cancel plays.
func (o *Output) Cancel(input string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	in := o.inputs[input]
	if in == nil {
		return
	}
	cut := !in.idle()
	gen := in.gen
	gen.safeFrame = o.safeFrame
	in.end(ErrCancelled)
	if in.speaking {
		// A second Cancel before the mixer takes the first in finds nothing
		// queued: it keeps the first one's cut and time. Its generation was
		// begun after the first Cancel, so it played none of the speech,
		// and its Drain does not wait for the take-back.
		if !in.cancelled {
			in.cancelAt = time.Now()
			gen.settling, in.unsettled = true, gen
		}
		in.cancelled, in.cut = true, in.cut || cut
		o.dropNow = true
		o.interruptStream()
	}
	o.changed()
}

// CancelPlaybacks ends each of ps with ErrCancelled and drops every sample of
// theirs the Output holds, wherever it is: queued on their input, in its
// resampler's filter, and on the device, which the mixer takes back before
// its next frame (PlaybackStream.Drop) and plays again without them, as it
// plays again what a replay under way, or a take-back, has yet to write.
// Where their audio meets another playback's, at a resampled position, only
// their part comes off: the others play on as if the cut playbacks' samples
// had been silence, to within a rounding of the filter's sum, which moves a
// PCM16 sample by 1 at most. Only the frame the stream is writing
// when it comes can still hold their audio. Other playbacks, on the same
// input or not, play on. A speech whose audio it took any of ends, cancelled
// if the room will not hear all of it; a later playback's audio on the input
// starts a speech of its own. A Write, Drain or WaitSettled of a playback it
// ended returns ErrCancelled, and its Settled prefix stays what had settled
// when the cut came: what the cut drops never settles. It takes only the
// Output's mu.
//
// It reports which of ps this call ended, read under the Output's mu as it
// ends them: those still running. One an earlier cut, a Cancel of its input,
// a stream failure or Close had ended is not among them, so a caller can
// tell its own cut from another's.
func (o *Output) CancelPlaybacks(ps ...*Playback) (ended []*Playback) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, p := range ps {
		p.cut = true
		if p.gen.err == nil {
			p.gen = &playGen{err: ErrCancelled, safeFrame: o.safeFrame}
			ended = append(ended, p)
		}
	}
	var now time.Time
	for _, in := range o.order {
		if !slices.ContainsFunc(ps, func(p *Playback) bool { return p.in == in }) {
			continue
		}
		dropped := in.dropCut()
		takeBack := o.cutHistory(in, ps)
		o.dropNow = o.dropNow || takeBack
		// A speech under way ends only if the cut took audio of it: one of
		// theirs whose audio has all played, past what a take-back gives
		// back, leaves it to the others.
		if (!dropped && !takeBack) || !in.speaking || !slices.ContainsFunc(ps, func(p *Playback) bool { return p.in == in && p.speech == in.speech }) {
			continue
		}
		// It ends, cancelled if queued audio of theirs was dropped, or once
		// the take-back says what of it the room will not hear.
		in.cut = in.cut || dropped
		if takeBack {
			in.cutSpeech = true
			continue
		}
		if now.IsZero() {
			stamp := o.stamp()
			now, o.nowMono = stamp.Wall, stamp.Mono
		}
		o.endSpeech(in, now, in.cut)
	}
	if o.dropNow {
		o.interruptStream()
	}
	o.changed()
	return ended
}

// Holds reports whether the Output may still play some of the playback's
// audio: queued, in its input's resampler's filter, or at a stream position
// that the device may hold or a take-back play again (the input's history).
// It goes false once the stream has moved past all of it by the history a
// take-back can give back, a cut took it off, or the stream has ended: its
// Close returned, or the Output's Close gave it up (endStream). It takes only
// the Output's mu.
func (p *Playback) Holds() bool {
	o, in := p.out, p.in
	o.mu.Lock()
	defer o.mu.Unlock()
	if p.pending > 0 || slices.ContainsFunc(in.window, func(r windowRun) bool { return r.pb == p }) {
		return true
	}
	found := false
	o.eachHistoryPosition(in, p, func(i int) bool {
		found = in.histOwn[i].has(p)
		return !found
	})
	return found
}

// eachHistoryPosition calls fn with the index in the input's history of each
// stream position p's audio reached that the history still holds, until fn
// returns false. The caller holds mu.
func (o *Output) eachHistoryPosition(in *outputInput, p *Playback, fn func(i int) bool) {
	h := int64(len(in.histOwn))
	if h == 0 || p.in != in || p.runStream != o.streamFrom {
		return
	}
	for _, r := range p.runs[:p.nruns] {
		for x := max(r.from, o.pos-h); x < min(r.to, o.pos); x++ {
			i := (int64(in.histPos) - (o.pos - x)) % h
			if i < 0 {
				i += h
			}
			if !fn(int(i)) {
				return
			}
		}
	}
}

// dropCut drops what the input holds of the playbacks CancelPlaybacks cut:
// their queued samples, the others kept in order, and their samples in the
// resampler's filter, whose output then holds the others' alone. The
// samples the filter held, which no stream will take now, come off what
// their playbacks and the speech played (stripCut). It reports whether it
// dropped any. The caller holds the Output's mu.
func (in *outputInput) dropCut() (dropped bool) {
	l, r, w := len(in.ring), in.head, in.head
	kept := in.segments[:0]
	for _, sg := range in.segments {
		if sg.pb.cut {
			r = (r + sg.n) % l
			in.n -= sg.n
			sg.pb.pending -= sg.n
			dropped = true
			continue
		}
		if r != w {
			for j := range sg.n {
				in.ring[(w+j)%l] = in.ring[(r+j)%l]
			}
		}
		r, w = (r+sg.n)%l, (w+sg.n)%l
		kept = append(kept, sg)
	}
	clear(in.segments[len(kept):])
	in.segments = kept
	k := 0
	for i := range in.window {
		run := &in.window[i]
		if run.pb != nil && run.pb.cut {
			for j := range run.n {
				x := (in.rs.pos + k + j) % in.rs.taps
				in.rs.window[x], in.rs.window[x+in.rs.taps] = 0, 0
			}
			run.pb, dropped = nil, true
		}
		k += run.n
	}
	in.tails = slices.DeleteFunc(in.tails, func(t tail) bool { return t.pb.cut })
	var lost playedTime
	stripCut(in.landed, in.landedBy, &lost)
	in.spoken.sub(lost.total())
	return dropped
}

// cutHistory takes the cut playbacks' parts off the input's history at each
// stream position their audio reached that the device may still hold, and so
// a take-back would play again: what is left at a position is the sum of the
// others' parts, the duck applied as before, what the others played to
// within a rounding (ownParts). It reports whether it took any off. The
// caller holds mu.
func (o *Output) cutHistory(in *outputInput, ps []*Playback) bool {
	cut := false
	for _, p := range ps {
		o.eachHistoryPosition(in, p, func(i int) bool {
			if own := &in.histOwn[i]; own.remove(p) {
				in.history[i], cut = own.sum()*in.histGain[i], true
			}
			return true
		})
	}
	return cut
}

// stripCut takes off held, the queued samples whose output each position
// holds (heldCount), and off heldBy, whose they are (owners), the samples of
// playbacks CancelPlaybacks cut, adding them to lost and taking them off
// what those playbacks played. The caller holds the Output's mu.
func stripCut(held []uint32, heldBy []owners, lost *playedTime) {
	for i, v := range held {
		if v == 0 {
			continue
		}
		rate, n, o := int(v&(1<<24-1)), int(v>>24), heldBy[i]
		first := 0
		if o.first != nil {
			first = min(o.firstN, n)
		}
		last := min(o.lastN, n-first)
		strip := func(pb *Playback, k int) int {
			if pb == nil || !pb.cut || k <= 0 {
				return 0
			}
			var t playedTime
			t.add(rate, k)
			pb.played.sub(t.total())
			lost.add(rate, k)
			return k
		}
		if k := strip(o.first, first); k > 0 {
			n, o.first, o.firstN = n-k, nil, 0
		}
		if k := strip(o.last, last); k > 0 {
			n, o.last, o.lastN = n-k, nil, 0
		}
		heldBy[i] = o
		held[i] = 0
		if n > 0 {
			held[i] = heldCount(n, rate)
		}
	}
}

// OnAudible calls fn with each audible event, in order, on a goroutine of the
// Output's; remove stops it. fn must not wait on the Output.
func (o *Output) OnAudible(fn func(AudibleEvent)) (remove func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	id := o.nextID
	o.nextID++
	o.hear[id] = fn
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		delete(o.hear, id)
	}
}

// OnSpeech calls fn with each speech event, in order, on a goroutine of the
// Output's; remove stops it. fn must not wait on the Output.
func (o *Output) OnSpeech(fn func(SpeechEvent)) (remove func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	id := o.nextID
	o.nextID++
	o.listeners[id] = fn
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		delete(o.listeners, id)
	}
}

// OnJoin calls fn with each join event, in order, after the speech events
// queued with it, on a goroutine of the Output's; remove stops it. fn must
// not wait on the Output.
func (o *Output) OnJoin(fn func(JoinEvent)) (remove func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	id := o.nextID
	o.nextID++
	o.joining[id] = fn
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		delete(o.joining, id)
	}
}

// Close ends every playback with ErrOutputClosed and closes the stream. It
// waits up to CloseWait for the mixer to finish with the stream: for a write
// under way, and the stream's own Close, to return. Past that it gives the
// stream up for good (abandonStream).
func (o *Output) Close() error {
	o.mu.Lock()
	if !o.closed {
		o.closed, o.closeNow = true, true
		o.endAll(ErrOutputClosed)
		signal(o.wake)
		signal(o.eventWake)
	}
	o.mu.Unlock()
	select {
	case <-o.done:
		return nil
	case <-time.After(o.cfg.CloseWait):
		o.abandonStream()
		return fmt.Errorf("speaker output: the stream did not finish within %v", o.cfg.CloseWait)
	}
}

// errStreamAbandoned ends a replay once Close has given its stream up.
var errStreamAbandoned = errors.New("speaker stream abandoned")

// abandonStream gives the open stream up, as Close does once its wait ends
// with the mixer still in the stream's write or Close: when that call
// returns, the mixer writes nothing more to the stream, no frame and no
// replay (gone), and closes it. What the Output kept to play the stream's
// audio again goes now, each input's history and the call inputs'; and with
// it whose audio the stream's positions held (endStream): nothing can cut
// what the device still has once the Output no longer waits for it, so no
// playback is held by it, and those owners go now rather than when, if
// ever, the stalled call returns.
func (o *Output) abandonStream() {
	o.mu.Lock()
	o.abandoned = true
	for _, in := range o.order {
		clear(in.history)
	}
	for _, c := range o.calls {
		clear(c.history)
	}
	o.mu.Unlock()
	o.endStream()
}

// gone reports whether Close has given the stream up (abandonStream): the
// mixer checks it before each write to the stream, taking the lock as it
// takes it for a frame (lockForMix), so a trace shows a wait for it as one.
func (o *Output) gone() bool {
	o.lockForMix()
	defer o.mu.Unlock()
	return o.abandoned
}

// stopForTeardown ends every playback with ErrCancelled and has the mixer
// close its stream, for a PortAudio teardown (outputGuard.stopAll).
func (o *Output) stopForTeardown() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closeNow = true
	o.endAll(ErrCancelled)
}

// endAll ends every playback with err and every speech, cancelled. The caller
// holds mu.
func (o *Output) endAll(err error) {
	stamp := o.stamp()
	now := stamp.Wall
	o.nowMono = stamp.Mono
	for _, in := range o.order {
		in.gen.safeFrame = o.safeFrame
		in.end(err)
		o.endSpeech(in, now, true)
	}
	o.changed()
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// end drops what the input holds and ends each of its playbacks with err: the
// generation they share ends, and a new one begins. Each playback's queued
// samples come off its pending count, which Holds reads. The audio the
// resampler held, which will not reach the stream, comes off what its
// playbacks played, and is kept in unlanded for a Cancel's take-back of the
// speech; no stream takes it (dropLanded). The caller holds the Output's mu.
func (in *outputInput) end(err error) {
	in.gen.err = err
	in.gen = &playGen{}
	in.head, in.n, in.flush = 0, 0, 0
	for _, sg := range in.segments {
		sg.pb.pending -= sg.n
	}
	clear(in.segments)
	in.segments = in.segments[:0]
	in.last = nil
	in.resetFilter()
	clear(in.tails)
	in.tails = in.tails[:0]
	in.dropLanded()
	takeBack(in.landed, in.landedBy, &in.unlanded)
	clear(in.landed)
	clear(in.landedBy)
}

// dropLanded marks, for each playback, the samples the resampler held as
// never taken by the stream (Playback.dropped): those landed past the frames
// mixed, its latest, counted as takeBack charges them. The caller holds the
// Output's mu.
func (in *outputInput) dropLanded() {
	each := func(fn func(pb *Playback, n int64)) {
		for i, v := range in.landed {
			if v == 0 {
				continue
			}
			n, o := int(v>>24), in.landedBy[i]
			first := 0
			if o.first != nil {
				first = min(o.firstN, n)
				fn(o.first, int64(first))
			}
			if o.last != nil {
				fn(o.last, int64(min(o.lastN, n-first)))
			}
		}
	}
	each(func(pb *Playback, n int64) { pb.unlanding += n })
	each(func(pb *Playback, _ int64) {
		if pb.unlanding > 0 {
			pb.dropped, pb.unlanding = pb.taken-pb.unlanding, 0
		}
	})
}

// takeBack adds the queued samples counted in held to lost, and takes each
// playback's share of them off what it played (heldBy). The caller holds the
// Output's mu.
func takeBack(held []uint32, heldBy []owners, lost *playedTime) {
	type share struct {
		pb *Playback
		t  playedTime
	}
	var shares []share
	charge := func(pb *Playback, rate, n int) {
		if pb == nil || n <= 0 {
			return
		}
		k := slices.IndexFunc(shares, func(s share) bool { return s.pb == pb })
		if k < 0 {
			shares, k = append(shares, share{pb: pb}), len(shares)
		}
		shares[k].t.add(rate, n)
	}
	for i, v := range held {
		if v == 0 {
			continue
		}
		lost.addHeld(v)
		rate, n, o := int(v&(1<<24-1)), int(v>>24), heldBy[i]
		first := 0
		if o.first != nil {
			first = min(o.firstN, n)
			charge(o.first, rate, first)
		}
		charge(o.last, rate, min(o.lastN, n-first))
	}
	for _, s := range shares {
		s.pb.played.sub(s.t.total())
	}
}

// idle reports whether the input has nothing left to play.
func (in *outputInput) idle() bool {
	return in.n == 0 && in.flush == 0
}

// setRate makes the input hold audio at rate. The caller has checked that
// it is idle.
func (in *outputInput) setRate(rate int) {
	in.rate = rate
	in.ring = make([]int16, max(1, int(int64(rate)*int64(InputQueue)/int64(time.Second))))
	in.head = 0
}

// push queues frames of pcm, interleaved with channels, for p.
func (in *outputInput) push(p *Playback, pcm []byte, channels, frames int) {
	for f := range frames {
		var sum int32
		for c := range channels {
			i := 2 * (f*channels + c)
			sum += int32(int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8))
		}
		in.ring[(in.head+in.n)%len(in.ring)] = int16(sum / int32(channels))
		in.n++
	}
	if k := len(in.segments); k > 0 && in.segments[k-1].pb == p {
		in.segments[k-1].n += frames
	} else {
		in.segments = append(in.segments, segment{pb: p, n: frames})
	}
	p.pending += frames
}

// pull takes the next queued sample for the stream, counted as played for
// its playback, which it returns; or silence, and nil, to flush the
// resampler once none is queued.
func (in *outputInput) pull() (float32, *Playback) {
	if in.n == 0 {
		in.flush = max(0, in.flush-1)
		return 0, nil
	}
	s := in.ring[in.head]
	in.head = (in.head + 1) % len(in.ring)
	in.n--
	in.flush = in.rs.reach()
	pb := in.segments[0].pb
	pb.pending--
	pb.played.add(in.rate, 1)
	in.spoken.add(in.rate, 1)
	in.last = pb
	if in.segments[0].n--; in.segments[0].n == 0 {
		// Shift the rest down, so that the array keeps no finished playback
		// and appends reuse it.
		k := copy(in.segments, in.segments[1:])
		in.segments[k] = segment{}
		in.segments = in.segments[:k]
	}
	return float32(s), pb
}

// render fills the input's part of the next frame at the stream's rate. It
// counts each sample it takes at the stream position its output reaches,
// after the resampler's delay (landed), and marks the frame for the
// sample's playback, whose Drain waits for it. A playback whose samples the
// resampler's filter still holds when the frame is done, as when a later
// playback keeps it running, has audio in the next frame too, which this
// input renders, as it flushes the filter until they leave (reach): it is
// marked for that frame now, before the stream takes this one and Drain can
// wake (tails). The frame starts at position pos of the stream that began
// at frame stream: each playback whose audio reaches a position of it is
// recorded there (frameOwn), with its part in the output, and the position
// in its runs (reach); for a resampled position that is every playback with
// a sample in the filter. The output is one sum over the filter
// (resampler.output), whoever's the samples are, so who owns them changes
// none of it; only a cut reads the parts (ownParts). keep is the first
// position the history holds.
func (in *outputInput) render(rate int, pos int64, stream uint64, keep int64) {
	if in.rs.from != in.rate || in.rs.to != rate {
		in.rs.configure(in.rate, rate)
		in.resetFilter()
	}
	in.landedTo = 0
	if in.rs.bypass() {
		for i := range in.contrib {
			s, pb := in.pull()
			own := &in.frameOwn[i]
			own.reset()
			if pb != nil {
				in.land(i, pb)
				pb.seq = max(pb.seq, in.seq)
				pb.reach(stream, pos+int64(i), keep)
				own.share(pb).c = s
			}
			in.contrib[i] = s
		}
		return
	}
	lag := in.rs.lag() * rate / in.rate // output samples a pushed sample takes to reach the output
	if need := len(in.contrib) + lag + 1; len(in.landed) < need {
		grown, grownBy := make([]uint32, need), make([]owners, need)
		copy(grown, in.landed)
		copy(grownBy, in.landedBy)
		in.landed, in.landedBy = grown, grownBy
	}
	for i := range in.contrib {
		y := in.rs.output()
		in.contrib[i] = y
		in.ownParts(&in.frameOwn[i], y, stream, pos+int64(i), keep)
		for range in.rs.step() {
			s, pb := in.pull()
			in.rs.push(s)
			in.pushes++
			in.filled(pb)
			if pb == nil {
				continue
			}
			in.land(i+lag, pb)
			pb.seq = max(pb.seq, in.seq)
			if k := len(in.tails); k > 0 && in.tails[k-1].pb == pb {
				in.tails[k-1].last = in.pushes
			} else {
				in.tails = append(in.tails, tail{pb: pb, last: in.pushes})
			}
		}
	}
	// The next frame's first output reads the last taps samples pushed: a
	// playback with one of them has audio there. One whose last sample has
	// left the filter has none.
	taps, kept := uint64(in.rs.taps), in.tails[:0]
	for _, t := range in.tails {
		if in.pushes-t.last < taps {
			t.pb.seq = max(t.pb.seq, in.seq+1)
			kept = append(kept, t)
		}
	}
	clear(in.tails[len(kept):])
	in.tails = kept
	if in.idle() {
		in.resetFilter()
		clear(in.tails)
		in.tails = in.tails[:0]
	}
}

// resetFilter returns the resampler to silence, with its record of whose
// samples it holds (window). That record has room for every run the filter
// can hold, one a sample, and the one filled adds before the oldest leaves,
// so that the mixer allocates none for it once the rate is set. The caller
// holds the Output's mu.
func (in *outputInput) resetFilter() {
	in.rs.reset()
	clear(in.window)
	in.window = in.window[:0]
	if !in.rs.bypass() {
		if cap(in.window) < in.rs.taps+1 {
			in.window = make([]windowRun, 0, in.rs.taps+1)
		}
		in.window = append(in.window, windowRun{n: in.rs.taps})
	}
}

// filled records that the sample just pushed into the resampler's filter
// came from pb, nil for silence, and that the oldest one left it (window).
// The caller holds the Output's mu.
func (in *outputInput) filled(pb *Playback) {
	if k := len(in.window); k > 0 && in.window[k-1].pb == pb {
		in.window[k-1].n++
	} else {
		in.window = append(in.window, windowRun{pb: pb, n: 1})
	}
	if in.window[0].n--; in.window[0].n == 0 {
		k := copy(in.window, in.window[1:])
		in.window[k] = windowRun{}
		in.window = in.window[:k]
	}
}

// ownParts records whose samples the resampler's next output y, at position
// x of the stream that began at frame stream, holds (own), and the position
// in each one's runs (reach). Where the filter holds one playback's samples,
// beside silence, its part is y. Where it holds more than one's, each part
// adds the sums of its playback's runs of taps, in the filter's order, and
// the parts' sum can differ from y in its last bits: a cut, which leaves the
// others' parts (cutHistory), then matches the output with the cut
// playback's samples silent to within a rounding, which moves a PCM16 sample
// by 1 at most. The caller holds the Output's mu.
func (in *outputInput) ownParts(own *posOwners, y float32, stream uint64, x, keep int64) {
	own.reset()
	var first *Playback
	mixed := false
	for _, run := range in.window {
		if run.pb == nil {
			continue
		}
		if first == nil {
			first = run.pb
		} else if run.pb != first {
			mixed = true
		}
		run.pb.reach(stream, x, keep)
	}
	switch {
	case first == nil:
	case !mixed:
		own.share(first).c = y
	default:
		row, win := in.rs.filterInputs()
		k := 0
		for _, run := range in.window {
			if run.pb != nil {
				var c float32
				w := win[k : k+run.n]
				for j, coef := range row[k : k+run.n] {
					c += coef * w[j]
				}
				own.share(run.pb).c += c
			}
			k += run.n
		}
	}
}

// reach records that the playback's audio reaches position x of the stream
// that began at frame stream (runs), dropping the runs that end before keep,
// the first position the history holds. The caller holds the Output's mu.
func (p *Playback) reach(stream uint64, x, keep int64) {
	if p.runStream != stream {
		p.runStream, p.nruns = stream, 0
	}
	runs := p.runs[:p.nruns]
	if k := len(runs); k > 0 && x <= runs[k-1].to {
		runs[k-1].to = max(runs[k-1].to, x+1)
		return
	}
	gone := 0
	for gone < len(runs) && runs[gone].to <= keep {
		gone++
	}
	k := copy(p.runs[:], runs[gone:])
	if k == len(p.runs) {
		p.runs[k-1].to, p.nruns = x+1, k
		return
	}
	p.runs[k], p.nruns = posRun{from: x, to: x + 1}, k+1
}

// land counts one queued sample of pb, at the input's rate, at landed[j],
// who it came from (owners), and how far into the stream the frame's queued
// audio reaches (landedTo). A playback's first sample in the speech under
// way, when it did not start it, joins the speech (JoinEvent) at the frame
// it lands in: the stream's taking that frame, before any Cancel, reports
// the join. Through the resampler, a sample taken while one frame is mixed
// may land, by the filter's delay, in a later one.
func (in *outputInput) land(j int, pb *Playback) {
	if pb.speech != in.speech {
		pb.speech = in.speech
		in.joins = append(in.joins, pendingJoin{owner: pb.owner, frame: in.seq + uint64(j/len(in.contrib))})
	}
	n := int(in.landed[j] >> 24)
	if o := &in.landedBy[j]; o.last != pb {
		if o.last != nil && o.first == nil {
			o.first, o.firstN = o.last, n
		}
		o.last, o.lastN = pb, 0
	}
	in.landedBy[j].lastN++
	in.landed[j] = heldCount(n+1, in.rate)
	in.landedTo = max(in.landedTo, j+1)
	pb.mark(in.seq + uint64(j/len(in.contrib)))
}

// run is the Output's mixer: it waits for audio, then plays a stream until
// the stream has been idle for IdleClose, and again. While a call input is
// open, a stream that fails or does not open is tried again only after
// callRetry: the call input stays queued for the whole call, so the mixer
// would otherwise open the device again at once, again and again.
func (o *Output) run() {
	defer close(o.done)
	// The runtime gives a goroutine a timer at its first sleep and keeps it
	// until the goroutine exits (runtime.timeSleep). The mixer sleeps in its
	// pacer only once it is ahead of the stream, which a busy host can put
	// off until after the first speeches: it takes its timer now, so that no
	// speech's pacing allocates it.
	time.Sleep(time.Nanosecond)
	failing := false
	for {
		o.mu.Lock()
		for !o.closed && !o.queued() {
			o.mu.Unlock()
			<-o.wake
			o.mu.Lock()
		}
		closed := o.closed
		o.closeNow, o.dropNow = closed, false
		o.mu.Unlock()
		if closed {
			return
		}
		if err := o.play(); err != nil && o.callOpen() {
			if !failing {
				slog.Warn("speaker stream failed with the call's input open; trying again each second", "error", err)
			}
			failing = true
			o.waitToRetry()
		} else {
			failing = false
		}
	}
}

// callRetry is how long the mixer waits, with a call input open, before it
// opens a stream again after one failed or did not open.
const callRetry = time.Second

// callOpen reports whether a call input is open.
func (o *Output) callOpen() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.calls) > 0
}

// waitToRetry waits callRetry, or less if a Write or Close wakes the mixer.
func (o *Output) waitToRetry() {
	timer := time.NewTimer(callRetry)
	defer timer.Stop()
	select {
	case <-o.wake:
	case <-timer.C:
	}
}

// queued reports whether any input holds audio, or a call input is open.
// The caller holds mu.
func (o *Output) queued() bool {
	if len(o.calls) > 0 {
		return true
	}
	for _, in := range o.order {
		if in.n > 0 {
			return true
		}
	}
	return false
}

// play opens a stream and mixes into it until it has been idle for
// IdleClose, or fails, or a teardown or Close asks it to close. It returns
// why the stream failed or did not open, or nil.
func (o *Output) play() (failed error) {
	// Where playback goes through PortAudio (not Linux), PortAudio must not be
	// torn down while the stream is open: hold the output guard from before it
	// opens until after it closes (deferred first, so it is released last). A
	// teardown closes the stream and waits for it. An ALSA stream does not
	// depend on PortAudio, so a re-initialization leaves it playing.
	if playbackUsesPortAudio {
		outputs.begin(o)
		defer outputs.end(o)
	}
	// A panic in a hook or in the stream's close touches no playback: one
	// begun once the stream closed may be playing on the next.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("speaker output panic recovered", "panic", r)
			failed = fmt.Errorf("speaker output: %v", r)
		}
	}()
	var stream PlaybackStream
	// The output hooks bracket the stream, from before it opens until after
	// it closes, on every path out of play. Once the stream has closed, which
	// drops what the device held, or did not open, nothing it was given can
	// play again: the mixer lets go of whose audio it held (endStream) before
	// the hook goes on, on every path out (a failure, a stream that did not
	// open, a teardown, Close, idle).
	o.cfg.Opening()
	defer o.cfg.Closing(func() error {
		defer o.endStream()
		if stream == nil {
			return nil
		}
		return stream.Close()
	})
	// A panic while the stream is in use ends every playback before the
	// stream closes (deferred last but one, so it runs after dropTimed).
	defer func() {
		if r := recover(); r != nil {
			slog.Error("speaker output panic recovered", "panic", r)
			failed = fmt.Errorf("speaker output: %v", r)
			o.fail(failed)
		}
	}()
	// The audible events still held belong to this stream: they go before it
	// closes, on every path out (a failure, a teardown, Close, idle).
	defer o.dropTimed()
	if o.closing() {
		return nil
	}
	var rate int
	var err error
	stream, rate, err = o.cfg.Open(o.cfg.Device)
	if err == nil && rate <= 0 {
		err = fmt.Errorf("the stream reports %d Hz", rate)
	}
	if err != nil {
		failed = fmt.Errorf("open speaker stream: %w", err)
		o.fail(failed)
		return failed
	}
	if err := o.mix(stream, rate); err != nil {
		o.fail(err)
		return err
	}
	return nil
}

// closing reports whether a teardown or Close asks the mixer to close.
func (o *Output) closing() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.closeNow
}

// fail ends every playback with err, as when the stream fails.
func (o *Output) fail(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.endAll(err)
	o.disruptions++
}

// mixStep is what the mixer does next.
type mixStep int

const (
	stepWrite mixStep = iota // write the frame just mixed
	stepIdle                 // the inputs have been idle for IdleClose: close once the device holds only silence
	stepDrop                 // take back what the device holds, for a Cancel
	stepClose                // close the stream
)

// mix writes frames of the mix to stream, at rate, until the inputs have been
// idle for IdleClose, it is asked to close, or Close has given the stream up
// (abandonStream), after which it writes nothing more to it. Each step that
// touches the inputs runs under mu in a method of its own that unlocks on
// every path, a panic's included.
func (o *Output) mix(stream PlaybackStream, rate int) error {
	n := rate * int(outputFrame/time.Millisecond) / 1000
	frame := make([]int16, n)
	sum := make([]float32, n)
	hist := rate * int(outputHistory/time.Millisecond) / 1000
	if b, ok := stream.(BufferedPlaybackStream); ok {
		// What a granted buffer holds, what may be in flight to a USB
		// speaker past it, which a drop also cuts (bounded here by the
		// buffer again), and a frame.
		hist = max(hist, 2*b.BufferFrames()+n)
	}
	// again, when the stream has it, reports how many of the last frames it
	// was given it discarded by itself, as in a suspend it could not resume
	// from: they play again, as what a Drop takes back does.
	again := func() int { return 0 }
	if a, ok := stream.(interface{ takeAgain() int }); ok {
		again = a.takeAgain
	}
	redo := make([]int16, hist)
	// Resolve the optional accounts once per stream. Repeated interface
	// assertions can allocate when Go builds its type-assertion cache.
	position, _ := stream.(playPositionStream)
	var delay PlaybackDelayStream
	if position == nil {
		delay, _ = stream.(PlaybackDelayStream)
	}
	o.startStream(hist, n)
	// A stream that waits on its device in Write hears of each take-back
	// as it is asked for, so that wait holds the mixer from none.
	if s, ok := stream.(InterruptiblePlaybackStream); ok {
		o.setInterrupt(s.Interrupt)
		defer o.setInterrupt(nil)
	}
	var idleSince time.Time
	var p pacer
	// quiet is how many frames of silence the stream has been given since
	// the last audio: once it holds no more than that, it plays only silence.
	quiet := 0
	// counter is the stream's count of underruns, when it keeps one, and
	// underruns the count at the last write: a write that raises it ran the
	// device dry (OutputConfig.Underrun).
	counter, _ := stream.(interface{ underruns() int })
	underruns := 0
	// breaker is the stream's count of the times its playback broke, when it
	// keeps one: a suspend (resumed or not), a recovery or a drop. A write
	// that raises it disrupted the stream (AudibleEvent).
	breaker, _ := stream.(interface{ breaks() int })
	breaks := 0
	for {
		step, seq, active := o.next(frame, sum, rate, hist, &idleSince)
		switch step {
		case stepClose:
			return nil
		case stepIdle:
			// The stream closes once its quiet has passed the history a Drop
			// could take back, and then what the device still holds: a close
			// settles every sample (closeIdle). The device is asked only once
			// the history has passed.
			if quiet < hist {
				break
			}
			if q, ok := stream.(interface{ queuedFrames() int }); !ok || quiet >= q.queuedFrames() {
				o.settleAudibles(position, true)
				o.closeIdle()
				return nil
			}
		case stepDrop:
			got, err := stream.Drop()
			if err != nil {
				return fmt.Errorf("take back speaker stream: %w", err)
			}
			_, err = o.replay(stream, redo, sum, n, max(got, 0), again)
			if errors.Is(err, errStreamAbandoned) {
				return nil
			}
			if err != nil {
				return err
			}
			continue
		}
		// Once Close has given the stream up, the mixer writes nothing more
		// to it (abandonStream).
		if o.gone() {
			return nil
		}
		began := time.Now()
		p.begin(began)
		err := writeFrame(stream, frame)
		if err != nil {
			return fmt.Errorf("write speaker stream: %w", err)
		}
		// When the stream took the frame, before anything that can wait: the
		// underrun callback, or the Output's lock.
		stamp := o.stamp()
		took, tookMono := stamp.Wall, stamp.Mono
		if lost := again(); lost > 0 {
			// The frame and some before it the device discarded: they play
			// again before the frame counts as taken, and the stream took
			// it when the replay's last write returned.
			at, err := o.replay(stream, redo, sum, n, lost, again)
			if errors.Is(err, errStreamAbandoned) {
				return nil
			}
			if err != nil {
				return err
			}
			took, tookMono = at.Wall, at.Mono
		}
		if counter != nil {
			if n := counter.underruns(); n > underruns {
				// The device ran dry: what it held plays later than the
				// stream's account said (AudibleEvent.Disruptions).
				underruns = n
				o.disrupted()
				if o.cfg.Underrun != nil {
					o.cfg.Underrun()
				}
			}
		}
		if breaker != nil {
			if b := breaker.breaks(); b > breaks {
				// The stream suspended, resumed, recovered or dropped: what
				// it holds may play at another time than its account says.
				breaks = b
				o.disrupted()
			}
		}
		if o.wrote(seq, took, tookMono) {
			o.timeAudible(position, rate)
		}
		// One account of what the device has yet to play, read once the
		// write returned: what it says played settles, and it times the
		// speeches' ends.
		account := readAccount(position, delay, rate)
		o.settlePlayed(seq, account)
		o.timeSpeechEnds(account, rate)
		o.settleAudibles(position, false)
		p.wrote(took.Sub(began), took)
		if active {
			quiet = 0
		} else {
			quiet += n
		}
	}
}

// replay writes the stream again the last back frames it was given, which a
// Drop took back or the stream discarded by itself (again), mixed again
// without the inputs a Cancel silenced: the stream time written is as
// before, so the pacer is not touched. A Cancel during it takes back the
// device's audio again, and a discard during it is written again too, with
// what of the replay was left unwritten. A speech whose last audio is
// replayed was taken, last, at that write (replayed). It returns when its
// last write returned, on both clocks, read before anything that can wait;
// or, before any write or take-back, errStreamAbandoned once Close has given
// the stream up (abandonStream).
func (o *Output) replay(stream PlaybackStream, redo []int16, sum []float32, n, back int, again func() int) (monoclock.Stamp, error) {
	var last monoclock.Stamp
	for {
		if back > len(redo) {
			slog.Warn("speaker stream took back more than the Output keeps; the rest of the other inputs is lost", "frames", back, "kept", len(redo))
			// What is not replayed never plays: its playbacks end, and no
			// account settles across it (lose).
			o.lose(len(redo))
			back = len(redo)
		}
		if back > 0 {
			// What the stream gives back plays later than its account said, and
			// a discard or Cancel during the replay gives back again.
			o.disrupted()
		}
		o.retake(redo[:back], sum)
		off, drop, lost := 0, false, 0
		for off < back && !drop && lost == 0 {
			end := min(off+n, back)
			if o.gone() {
				return last, errStreamAbandoned
			}
			if err := stream.Write(redo[off:end]); err != nil {
				return last, fmt.Errorf("write speaker stream: %w", err)
			}
			last = o.stamp()
			o.replayed(back, off, end, last.Wall, last.Mono)
			off, lost = end, again()
			drop = lost == 0 && end < back && o.takeDrop()
		}
		unwritten := back - off
		switch {
		case lost > 0:
			back = lost + unwritten
		case drop:
			if o.gone() {
				return last, errStreamAbandoned
			}
			got, err := stream.Drop()
			if err != nil {
				return last, fmt.Errorf("take back speaker stream: %w", err)
			}
			back = max(got, 0) + unwritten
		default:
			return last, nil
		}
	}
}

// replayed records that the stream has taken again, at now (nowMono on
// CLOCK_MONOTONIC), the samples off to end of the last back samples it took
// back (Drop) or that it discarded by itself: a speech whose last audio was
// among them was taken, last, only then (endSpeech). A speech whose last
// audio came earlier in the replay keeps that write's time: the replay's
// silence after it is not its speech.
func (o *Output) replayed(back, off, end int, now time.Time, nowMono int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	from := o.pos - int64(back)
	for _, in := range o.order {
		if in.speaking && in.takenFrame >= in.lastFrame && in.audioTo > from+int64(off) && in.audioTo <= from+int64(end) {
			in.takenAt, in.takenMono = now, nowMono
		}
	}
	// The frames of this stream whose positions the write held were taken
	// again (SampleTaken).
	for frame := o.mixed; frame >= o.streamFrom && frame > 0 && o.mixed-frame < uint64(len(o.stamps)); frame-- {
		s := &o.stamps[frame%uint64(len(o.stamps))]
		if s.frame != frame || s.pos+int64(s.n) <= from+int64(off) {
			break
		}
		if s.taken && s.pos < from+int64(end) {
			s.at, s.mono = now, nowMono
		}
	}
}

// pacer keeps the mixer to real time on a stream that never makes a write
// wait, as ALSA's null PCM: it holds a write back once the stream time
// written since anchor, the start of the stream's first write (begin), runs
// more than outputAhead ahead of the time passed: the stream's time starts
// with its first write, not with its open and the first frame's mixing.
// A stream that makes writes wait keeps time itself: after a run of such
// writes the pacer takes its clock as the anchor, so that a device whose
// clock runs a little fast is never held back. One slow write, as when the
// process waited for a processor, does not count as the stream waiting.
type pacer struct {
	anchor  time.Time
	written time.Duration
	waited  int // writes in a row the stream made wait
}

// begin anchors the pacer at the start of the stream's first write, at.
func (p *pacer) begin(at time.Time) {
	if p.anchor.IsZero() {
		p.anchor = at
	}
}

// pacerWaits is how many writes in a row a stream must make wait, by half a
// frame or more, before the pacer takes it to keep time.
const pacerWaits = 4

func (p *pacer) wrote(took time.Duration, now time.Time) {
	p.written += outputFrame
	if took >= outputFrame/2 {
		p.waited++
	} else {
		p.waited = 0
	}
	if p.waited >= pacerWaits {
		p.anchor, p.written = now, 0
		return
	}
	if ahead := p.written - now.Sub(p.anchor); ahead > outputAhead {
		pacerSleep(ahead - outputAhead)
	}
}

// startStream starts the stream positions of a new stream.
func (o *Output) startStream(hist, frame int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.pos, o.streamFrom = 0, o.mixed+1
	o.historyFrames, o.frameSamples = uint64((hist+frame-1)/frame), frame
	// The mixer must not allocate: the playbacks this stream can mix now hold
	// the marks its history needs. One begun before it opened that writes
	// only later has its oldest marks coalesced if they overflow (mark).
	need := marksFor(o.historyFrames)
	for _, in := range o.order {
		for _, s := range in.segments {
			s.pb.reserveMarks(need)
		}
		for _, t := range in.tails {
			t.pb.reserveMarks(need)
		}
		if in.last != nil {
			in.last.reserveMarks(need)
		}
	}
	// A speech waiting to be timed counts positions on the stream that closed.
	for _, in := range o.order {
		in.audiblePending = false
	}
	o.timed = o.timed[:0]
}

// next decides the mixer's next step: close, take back for a Cancel, or
// write the frame it mixes into frame, whose number it returns, with whether
// any input had audio in it. It returns stepIdle, with a frame of silence to
// write, once the inputs have been idle for IdleClose.
func (o *Output) next(frame []int16, sum []float32, rate, hist int, idleSince *time.Time) (step mixStep, seq uint64, active bool) {
	o.lockForMix()
	defer o.mu.Unlock()
	stamp := o.stamp()
	now := stamp.Wall
	o.nowMono = stamp.Mono
	if o.closeNow {
		o.endSpeeches(now, false)
		return stepClose, 0, false
	}
	if o.dropNow {
		o.dropNow = false
		return stepDrop, 0, false
	}
	active = o.mixFrame(frame, sum, rate, hist, now)
	switch {
	case active:
		*idleSince = time.Time{}
	case idleSince.IsZero():
		*idleSince = now
	case now.Sub(*idleSince) >= o.cfg.IdleClose:
		return stepIdle, o.mixed, false
	}
	return stepWrite, o.mixed, active
}

// closeIdle ends every speech as the stream closes for being idle. Once the
// stream has closed, endStream lets go of the inputs' playbacks.
func (o *Output) closeIdle() {
	o.mu.Lock()
	defer o.mu.Unlock()
	stamp := o.stamp()
	now := stamp.Wall
	o.nowMono = stamp.Mono
	o.endSpeeches(now, false)
	o.safeFrame = o.written
	o.changed()
}

// endStream lets go, once a stream has closed or did not open, or Close has
// given up waiting for it, of whose audio its positions held: each input's
// history owners (histOwn) and the last frame's (frameOwn); and, of an input
// with nothing left to play, its last playback, the ones the resampler held,
// and the record of whose queued samples each recent position held (held,
// heldBy, landed, landedBy). No take-back reads them then, so Holds says
// nothing of it can play again; and a playback's owner (Begin), such as a
// voice's exchange, would otherwise stay reachable through them for as long
// as the Output lives. The next stream counts its positions afresh
// (startStream).
func (o *Output) endStream() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, in := range o.order {
		resetOwners(in.histOwn)
		resetOwners(in.frameOwn)
		if in.idle() {
			in.last = nil
			clear(in.tails)
			in.tails = in.tails[:0]
			clear(in.held)
			clear(in.heldBy)
			clear(in.landed)
			clear(in.landedBy)
		}
	}
}

// takeDrop reports whether a Cancel asked, since the mixer last looked, to
// take back the device's audio, and takes the request.
func (o *Output) takeDrop() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	drop := o.dropNow
	o.dropNow = false
	return drop
}

// setInterrupt sets what tells the open stream of a take-back, or clears
// it (nil).
func (o *Output) setInterrupt(fn func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.interrupt = fn
}

// interruptStream tells the open stream, when it listens, that the mixer is
// asked to take back what the device holds (InterruptiblePlaybackStream).
// The caller holds mu.
func (o *Output) interruptStream() {
	if o.interrupt != nil {
		o.interrupt()
	}
}

// wrote records that the stream has taken frame seq, at at (atMono on
// CLOCK_MONOTONIC), and wakes every Write and Drain that waits. It reports
// whether a speech that has started waits to be timed (timeAudible). What of
// it the device has played settles only by the device's account, read after
// (settlePlayed).
func (o *Output) wrote(seq uint64, at time.Time, atMono int64) (timing bool) {
	o.lockForMix()
	defer o.mu.Unlock()
	o.written = seq
	if s := &o.stamps[seq%uint64(len(o.stamps))]; s.frame == seq {
		s.taken, s.at, s.mono = true, at, atMono
	}
	// A speech starts when the stream has taken its first audio: a write the
	// device holds back holds back its start. A speech Cancel cut while its
	// first write was held never starts: its start would come after whatever
	// took the speaker over, and be taken for that. A speech ends when the
	// stream has taken its last audio, so an end comes before the next start.
	// The times are when the stream took the frame, not when the lock came.
	now := at
	for _, in := range o.order {
		if in.takenFrame < in.lastFrame && in.lastFrame <= seq {
			in.takenFrame, in.takenAt, in.takenMono = in.lastFrame, now, atMono
		}
		// A join is the speech's once the stream took its frame, as a start
		// is: the pending end's first, then the speech under way's.
		if in.endPending && in.endFrame <= seq {
			takeJoins(in.endJoins, seq, false, time.Time{}, at)
			o.emitEndLocked(in, now, atMono)
		}
		takeJoins(in.joins, seq, in.cancelled, in.cancelAt, at)
		// A speech whose first audio the stream took before a Cancel came
		// started, however late the mixer records it; one Cancel cut while
		// the stream held that audio never started.
		if in.startPending && in.startFrame <= seq && (!in.cancelled || in.cancelAt.After(at)) {
			in.startPending, in.startedAt, in.startedMono = false, now, atMono
			o.emit(&SpeechEvent{Input: in.name, Speech: in.speech, Started: true, At: now, AtMono: atMono, Owner: in.owner})
			// Timed against the disruptions before its first write (mixFrame).
			in.audiblePending = in.audibleAt >= 0
		}
		timing = timing || in.audiblePending
	}
	o.changed()
	return timing
}

// settlePlayed settles the frames through seq, the frame the stream took
// last, that a, the device's account read after that write, says it has
// played, and that lie beyond the history a Drop can return: a frame settles
// once its last sample is past the device's delay, rounded to whole frames
// toward fewer, and the stream has moved past it by the history. A frame
// within the delay may still be on the device, where a Drop takes it back
// unheard; the history alone proves nothing, since what is in flight past
// the device's buffer has no bound (Sol's review of #274 at ab91167f: with
// 100 ms in flight past an 80 ms buffer, 480 samples settled while the device
// had played none, and a Drop gave back all 8,640). An account the stream
// does not give, or one that does not hold, settles nothing: unknown never
// counts as played. A stream that closes idle has played all it was given
// (closeIdle).
func (o *Output) settlePlayed(seq uint64, a deviceAccount) {
	if !a.ok {
		return
	}
	o.lockForMix()
	defer o.mu.Unlock()
	frame := int64(max(o.frameSamples, 1))
	back := max(o.historyFrames, uint64((a.delay+frame-1)/frame))
	if seq < back || seq-back <= o.safeFrame {
		return
	}
	o.safeFrame = seq - back
	o.changed()
}

// deviceAccount is a stream's account of its playback, read once after a
// write (readAccount). read says the stream gives one; ok says the one read
// holds: the stream runs, and its delay was measured. delay is how many of
// the positions written the device has yet to play, rounded up; at and
// atMono are the upper end of the read on the wall clock and on
// CLOCK_MONOTONIC (0 when that could not be read); trigger is the stream's
// trigger timestamp (playPosition), 0 from Delay.
type deviceAccount struct {
	read, ok bool
	delay    int64
	at       time.Time
	atMono   int64
	trigger  int64
}

// readAccount reads the stream's account of its playback on the mixer
// goroutine, where Delay is safe to call: its playPosition, else its Delay at
// rate, else none. A stream that does not run, as before its start
// threshold, gives none that holds: its delay says nothing of what played.
func readAccount(position playPositionStream, delayStream PlaybackDelayStream, rate int) deviceAccount {
	switch {
	case position != nil:
		pos, valid := position.playPosition()
		if !valid || !pos.running {
			return deviceAccount{read: true}
		}
		return deviceAccount{read: true, ok: true, delay: int64(pos.delay),
			at: pos.wall.Add(time.Duration(pos.after - pos.before)), atMono: pos.after, trigger: pos.trigger}
	case delayStream != nil:
		before := monoclock.Read()
		d, err := delayStream.Delay()
		stamp := monoclock.Now()
		if err != nil || d < 0 {
			return deviceAccount{read: true}
		}
		a := deviceAccount{read: true, ok: true, at: stamp.Wall,
			delay: (int64(d)*int64(rate) + int64(time.Second) - 1) / int64(time.Second)}
		if before != 0 {
			a.atMono = stamp.Mono
		}
		return a
	}
	return deviceAccount{}
}

// emitEndLocked reports in's pending speech end as at (atMono on
// CLOCK_MONOTONIC), never before its start. The caller holds mu.
func (o *Output) emitEndLocked(in *outputInput, at time.Time, atMono int64) {
	e := in.endEvent
	in.endPending, in.endEvent = false, SpeechEvent{}
	e.At, e.AtMono = at, atMono
	if e.At.Before(in.startedAt) {
		e.At, e.AtMono = in.startedAt, in.startedMono
	}
	o.emit(&e)
	for _, j := range in.endJoins {
		if j.taken {
			o.joins = append(o.joins, JoinEvent{Input: e.Input, Speech: e.Speech, Owner: j.owner})
		}
	}
	clear(in.endJoins)
	in.endJoins = in.endJoins[:0]
}

// mixFrame mixes the inputs' next frame into frame, the call inputs' with
// them, keeps each one's part in its history, and reports whether any input
// had audio or a call input is open. The caller holds mu.
func (o *Output) mixFrame(frame []int16, sum []float32, rate, hist int, now time.Time) (active bool) {
	clear(sum)
	o.mixed++
	voice, chime := o.inputs[InputVoice], o.inputs[InputChime]
	from, to, hold := o.duck(voice, chime)
	// The call plays 10 dB down while the voice or the chime has audio to
	// play at the frame's start, the frame that holds back the chime for the
	// voice to go down included.
	callDown := (voice != nil && !voice.idle()) || (chime != nil && !chime.idle())
	for _, in := range o.order {
		if len(in.contrib) != len(frame) || len(in.history) != hist {
			in.contrib, in.history, in.held, in.histPos = make([]float32, len(frame)), make([]float32, hist), make([]uint32, hist), 0
			in.heldBy = make([]owners, hist)
			in.landed, in.landedBy = make([]uint32, 2*len(frame)), make([]owners, 2*len(frame))
			in.histOwn, in.histGain = make([]posOwners, hist), make([]float32, hist)
			in.frameOwn, in.gain = make([]posOwners, len(frame)), make([]float32, len(frame))
		}
		for i := range in.gain {
			in.gain[i] = 1
		}
		switch {
		case in == chime && hold:
			// The voice goes down over this frame; the sound starts on the next.
			clear(in.contrib)
			resetOwners(in.frameOwn)
		case in.idle():
			clear(in.contrib)
			resetOwners(in.frameOwn)
			// A speech ends once its input has had nothing to play for
			// speechEndHold, and the stream has moved past its last audio by
			// the history a Drop can give back (hist): until then a Cancel of
			// another input can replay its tail, and a Cancel of it must take
			// that tail back.
			if in.speaking {
				if in.quietAt.IsZero() {
					in.quietAt = now
				} else if now.Sub(in.quietAt) >= speechEndHold && o.pos-in.audioTo >= int64(hist) {
					o.endSpeech(in, now, false)
				}
			}
		default:
			queued := in.n > 0
			// The playback whose sample is mixed first: a speech its sample
			// starts is its owner's.
			var started any
			if queued && !in.speaking {
				pb := in.segments[0].pb
				started = pb.owner
				o.speeches++
				clear(in.joins)
				in.speech, in.joins = o.speeches, in.joins[:0]
				pb.speech = in.speech
			}
			in.seq = o.mixed
			in.render(rate, o.pos, o.streamFrom, o.pos-int64(hist))
			if in == voice {
				duckVoice(in.contrib, in.gain, from, to)
			}
			for i, c := range in.contrib {
				sum[i] += c
			}
			if queued && !in.speaking {
				in.speaking, in.unlanded, in.owner = true, playedTime{}, started
				in.startFrame, in.startPending = o.mixed, true
				// The disruptions before the speech's first write: one that comes to
				// that write, or after it before its first sample has played, leaves
				// the speech untimed (settleAudibles).
				in.audibleAt, in.audibleLead, in.audibleSince = firstLanded(in.landed), 0, o.disruptions
				if in.audibleAt >= 0 {
					in.audibleAt += o.pos
					if !in.rs.bypass() {
						in.audibleLead = int64(in.rs.taps*rate/in.rate + 1)
					}
				}
			}
			if in.landedTo > 0 {
				in.audioTo = o.pos + int64(in.landedTo)
			}
			// The filter's response to the last queued audio runs on past
			// where that audio lands: the speech's audio ends with its last
			// audible sample, which a replay may bring back alone.
			for j := len(in.contrib) - 1; j >= 0; j-- {
				if clip(in.contrib[j]) != 0 {
					in.audioTo = max(in.audioTo, o.pos+int64(j+1))
					break
				}
			}
			// A frame holds the speech's audio if that audio reaches into it:
			// a filter flush that rounds to silence does not move its end.
			if in.audioTo > o.pos {
				in.lastFrame = o.mixed
			}
			in.quietAt = time.Time{}
			active = true
		}
		for i, c := range in.contrib {
			in.history[in.histPos], in.held[in.histPos], in.heldBy[in.histPos] = c, in.landed[i], in.landedBy[i]
			in.histOwn[in.histPos].copyFrom(&in.frameOwn[i])
			in.histGain[in.histPos] = in.gain[i]
			if in.histPos++; in.histPos == hist {
				in.histPos = 0
			}
		}
		// The counts past the frame, the resampler's delay, move to its start.
		k := copy(in.landed, in.landed[len(frame):])
		clear(in.landed[k:])
		copy(in.landedBy, in.landedBy[len(frame):])
		clear(in.landedBy[k:])
	}
	// Each call input gives the frame 10 ms of the call, silence when its
	// buffer is empty, and keeps the stream open until its Close.
	for _, c := range o.calls {
		c.mix(sum, rate, hist, callDown, now)
		active = true
	}
	for i, s := range sum {
		frame[i] = clip(s)
	}
	o.stamps[o.mixed%uint64(len(o.stamps))] = frameStamp{frame: o.mixed, pos: o.pos, n: len(frame)}
	o.pos += int64(len(frame))
	return active
}

// duck decides how the voice input is ducked over the next frame: from and
// to are how far down it is at the frame's start and end (0 at its full gain,
// 1 at duckGain), and hold keeps the chime input's sound back for the frame,
// so that the voice is down before the sound starts. A voice that played
// nothing in the last frame takes its gain at once: no one heard it change.
// The caller holds mu.
func (o *Output) duck(voice, chime *outputInput) (from, to float32, hold bool) {
	if chime != nil && !chime.idle() {
		to = 1
	}
	from = o.ducked
	playing := voice != nil && !voice.idle()
	if !playing || !o.voicePlayed {
		from = to
	}
	o.ducked, o.voicePlayed = to, playing
	return from, to, from < to
}

// duckVoice scales the voice's part of a frame from how far down it is at
// the frame's start to how far at its end, linearly over the frame, so that
// a change of gain does not click. gain gets each position's factor, which a
// cut applies again to what is left there (cutHistory).
func duckVoice(contrib, gain []float32, from, to float32) {
	if from == 0 && to == 0 {
		return
	}
	n := float32(len(contrib))
	for i := range contrib {
		down := from + (to-from)*float32(i+1)/n
		gain[i] = 1 - down*(1-duckGain)
		contrib[i] *= gain[i]
	}
}

// resetOwners forgets every owner of each position.
func resetOwners(owners []posOwners) {
	for i := range owners {
		owners[i].reset()
	}
}

// retake mixes again, into redo, the last len(redo) samples the stream took
// back, without the inputs Cancel silenced: it forgets their part, takes the
// part of their audio the room will not hear off what they played, and ends
// their speeches. sum is scratch of at least a frame.
func (o *Output) retake(redo []int16, sum []float32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	back := len(redo)
	stamp := o.stamp()
	now := stamp.Wall
	o.nowMono = stamp.Mono
	for _, in := range o.order {
		if !in.cancelled {
			if in.cutSpeech {
				o.endCutSpeech(in, back, now)
			}
			continue
		}
		// The stream took back [pos-back, pos); of the speech's audio, the
		// room will not hear the queued samples whose output lies there, nor
		// those the resampler held when Cancel dropped them (unlanded): as
		// long as they were queued, at their rate, and only them, since a
		// gap in the speech was silence.
		lost, h := in.unlanded, len(in.held)
		if n := min(back, h); n > 0 {
			from := (in.histPos - n + h) % h
			if from+n <= h {
				takeBack(in.held[from:from+n], in.heldBy[from:from+n], &lost)
			} else {
				takeBack(in.held[from:], in.heldBy[from:], &lost)
				takeBack(in.held[:from+n-h], in.heldBy[:from+n-h], &lost)
			}
		}
		in.unlanded = playedTime{}
		clear(in.history)
		clear(in.held)
		clear(in.heldBy)
		resetOwners(in.histOwn)
		unheard := lost.total()
		in.spoken.sub(unheard)
		o.endSpeech(in, now, in.cut || unheard > 0)
	}
	for start := 0; start < len(redo); start += len(sum) {
		part := redo[start:min(start+len(sum), len(redo))]
		clear(sum)
		for _, in := range o.order {
			addHistory(sum[:len(part)], in.history, in.histPos, len(redo)-start)
		}
		for _, c := range o.calls {
			addHistory(sum[:len(part)], c.history, c.histPos, len(redo)-start)
		}
		for i := range part {
			part[i] = clip(sum[i])
		}
	}
	o.changed()
}

// endCutSpeech ends the input's speech, whose cut playbacks' audio the
// stream took back [pos-back, pos) of: of their samples whose output lies
// there, the room hears none, and they come off what the speech and they
// played (stripCut). The other playbacks' audio there plays again. The
// caller holds mu.
func (o *Output) endCutSpeech(in *outputInput, back int, now time.Time) {
	var lost playedTime
	if h := len(in.held); h > 0 {
		if n := min(back, h); n > 0 {
			from := (in.histPos - n + h) % h
			if from+n <= h {
				stripCut(in.held[from:from+n], in.heldBy[from:from+n], &lost)
			} else {
				stripCut(in.held[from:], in.heldBy[from:], &lost)
				stripCut(in.held[:from+n-h], in.heldBy[:from+n-h], &lost)
			}
		}
	}
	unheard := lost.total()
	in.spoken.sub(unheard)
	o.endSpeech(in, now, in.cut || unheard > 0)
}

// addHistory adds to sum an input's part in the stream from back positions
// before the end of its history, a ring that ends at end.
func addHistory(sum, history []float32, end, back int) {
	h := len(history)
	if h == 0 {
		return // begun since the mixer last ran: it played nothing here
	}
	for i := range sum {
		sum[i] += history[(end-back+i+2*h)%h]
	}
}

// endSpeeches ends every speech under way, as the stream closes. The caller
// holds mu.
func (o *Output) endSpeeches(now time.Time, cancelled bool) {
	for _, in := range o.order {
		o.endSpeech(in, now, cancelled)
		if in.endPending { // the stream closes: its last audio is not taken
			o.emitEndLocked(in, now, o.nowMono)
		}
	}
}

// endSpeech reports the input's speech ended, if one was under way: at once
// when Cancel cut it, else once the stream has taken its last audio, as when
// that write returned. The caller holds mu.
func (o *Output) endSpeech(in *outputInput, now time.Time, cancelled bool) {
	if !in.speaking {
		return
	}
	// A speech the stream never took audio of never started, and does not
	// end either.
	if !in.startPending {
		in.endEvent = SpeechEvent{Input: in.name, Speech: in.speech, Played: in.spoken.total(), Cancelled: cancelled, Owner: in.owner}
		// The joins become the end's, and the end's emptied array, which
		// emitEndLocked has reported or a newer end drops, the next speech's.
		clear(in.endJoins)
		in.endJoins, in.joins = in.joins, in.endJoins[:0]
		if !cancelled && in.endClock.position == in.audioTo && in.endClock.confirmed {
			in.endEvent.AudibleEnd = in.endClock.at
			in.endEvent.AudibleEndMono = in.endClock.mono
		}
		in.endPending = true
		switch {
		case cancelled:
			o.emitEndLocked(in, now, o.nowMono)
		case in.takenFrame >= in.lastFrame:
			o.emitEndLocked(in, in.takenAt, in.takenMono)
		default:
			in.endFrame = in.lastFrame
		}
	}
	in.speaking, in.startPending, in.cancelled, in.cancelAt, in.cut, in.spoken, in.quietAt, in.owner = false, false, false, time.Time{}, false, playedTime{}, time.Time{}, nil
	in.cutSpeech = false
	clear(in.joins)
	in.joins = in.joins[:0]
	in.endClock = speechEndClock{}
	in.audiblePending = false
	if in.unsettled != nil {
		// The Cancel is taken in, or the stream is gone: its Drains return,
		// whatever ended the speech (retake, an idle close, a failure,
		// Close).
		in.unsettled.settling, in.unsettled = false, nil
		o.changed()
	}
}

func clip(s float32) int16 {
	switch {
	case s >= math.MaxInt16:
		return math.MaxInt16
	case s <= math.MinInt16:
		return math.MinInt16
	default:
		return int16(math.Round(float64(s)))
	}
}

// queuedEvents is the room that each of the Output's event lists starts
// with: its event queues, each one's spare and its timed audible events
// (NewOutput), and each input's joins (Begin). Its list of Writes and Drains
// that wait for room (waiting), and each input's runs of queued audio
// (segments), start with the same room. A speech's start, end and audible
// event come once a speech, a join once for each playback that joins it, and
// a delivery or a settle soon follows each, so a list seldom holds more than
// a few. A list grows only when it must hold more than its array ever has,
// and it keeps the room it grows to (deliver, settleAudibles, endSpeech,
// changed, pull). A queue and its spare, and joins and endJoins, trade
// arrays, so each array of a pair grows once for the same size. timed, for
// one, holds an event for each input whose speech waits to be timed: it
// grows only when more than 16 inputs wait together, and not again when as
// many wait later.
const queuedEvents = 16

// emit queues a copy of e for the listeners. The caller holds mu.
func (o *Output) emit(e *SpeechEvent) {
	o.events = append(o.events, *e)
	signal(o.eventWake)
}

// dispatch calls the listeners with each event, in order, until Close.
func (o *Output) dispatch() {
	for {
		<-o.eventWake
		if o.deliver() {
			return
		}
	}
}

// FlushSpeech calls the listeners with every speech event queued so far, in
// order, on the caller's goroutine, and returns once they have had them: a
// decision that reads the speech can take in what the speaker has had,
// though the Output's own delivery waits. The caller must not hold a lock a
// listener takes.
func (o *Output) FlushSpeech() { o.deliver() }

// deliver calls the listeners with the events queued so far, in order, and
// reports whether the Output is closed. Deliveries take turns (deliverMu),
// so the events keep their order whoever delivers them.
func (o *Output) deliver() (closed bool) {
	o.deliverMu.Lock()
	defer o.deliverMu.Unlock()
	o.mu.Lock()
	events := o.events
	o.events, o.eventsSpare = o.eventsSpare, nil
	o.fns = o.fns[:0]
	for _, fn := range o.listeners {
		o.fns = append(o.fns, fn)
	}
	fns := o.fns
	audibles := o.audibles
	o.audibles, o.audiblesSpare = o.audiblesSpare, nil
	o.hearFns = o.hearFns[:0]
	for _, fn := range o.hear {
		o.hearFns = append(o.hearFns, fn)
	}
	hearFns := o.hearFns
	joins := o.joins
	o.joins, o.joinsSpare = o.joinsSpare, nil
	o.joinFns = o.joinFns[:0]
	for _, fn := range o.joining {
		o.joinFns = append(o.joinFns, fn)
	}
	joinFns := o.joinFns
	closed = o.closed
	o.mu.Unlock()
	for _, e := range events {
		for _, fn := range fns {
			fn(e)
		}
	}
	for _, e := range joins {
		for _, fn := range joinFns {
			fn(e)
		}
	}
	for _, e := range audibles {
		for _, fn := range hearFns {
			fn(e)
		}
	}
	// The queues delivered are the next delivery's spares, emptied, with the
	// room they grew to; they hold no listener's event once cleared.
	clear(events)
	clear(joins)
	clear(audibles)
	o.eventsSpare, o.joinsSpare, o.audiblesSpare = events[:0], joins[:0], audibles[:0]
	return closed
}

// firstLanded is the first position in landed, from the frame's start, where
// a queued sample lands, or -1 if none does.
func firstLanded(landed []uint32) int64 {
	for j, c := range landed {
		if c != 0 {
			return int64(j)
		}
	}
	return -1
}

// disrupted counts a replay, an underrun, a suspend or a stream failure: each
// can move what the device holds to another time than the stream's account
// said, so no speech whose first sample it may have come to is timed.
func (o *Output) disrupted() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.disruptions++
}

// settleAudibles reports each timed audible event whose time, with its error,
// has passed by CLOCK_MONOTONIC with no disruption since the write that
// carried its sample, and drops each a disruption came to. Before it reports
// one, the stream itself confirms that it played on: its account read after
// the time (two status snapshots, playPosition) must find it running, from
// the trigger of the account that timed the event, and its pointer past the
// event's sample: more frames played than the sample's zero-based position,
// since at equality that sample is the next to play, not one played (Sol's
// reviews of #154 at ce454880, where a suspend between two writes was seen by
// no write, at 7444ec94, where an old kernel's status showed RUNNING for a PCM
// it had just stopped, and at 1f0c891a). An account that shows
// a stop, a suspend or another trigger is a disruption. One that shows the
// stream running from that trigger with its pointer not yet past the sample,
// as a pointer that moves a period at a time can, keeps the event waiting for
// a later account. One that cannot be read reports nothing. closing, as the
// stream closes, drops what is still held: no account of a closed stream says
// when it plays.
func (o *Output) settleAudibles(position playPositionStream, closing bool) {
	nowMono := monoclock.Read()
	o.mu.Lock()
	due := false
	for _, t := range o.timed {
		due = due || (t.since == o.disruptions && nowMono != 0 && nowMono >= t.event.At.Mono+t.event.Err)
	}
	o.mu.Unlock()
	var pos playPosition
	read := false
	if due && position != nil {
		pos, read = position.playPosition()
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	kept := o.timed[:0]
	for _, t := range o.timed {
		due := nowMono != 0 && nowMono >= t.event.At.Mono+t.event.Err
		switch {
		case t.since != o.disruptions:
		case due && read && pos.running && pos.trigger == t.trigger && o.pos-int64(pos.delay) > t.position:
			t.event.Disruptions = o.disruptions
			o.audibles = append(o.audibles, t.event)
			signal(o.eventWake)
		case due && read && pos.running && pos.trigger == t.trigger:
			// Running on from the same trigger, its pointer not yet past
			// the sample: a later account decides.
			if !closing {
				kept = append(kept, t)
			}
		case due && read:
			// The stream stopped, or started again, since the account that
			// timed the event: nothing held across that is timed.
			o.disruptions++
		case due:
		case !closing:
			kept = append(kept, t)
		}
	}
	clear(o.timed[len(kept):])
	o.timed = kept
}

// dropTimed forgets the timed audible events still held, as the stream ends
// by any path: failure, teardown, Close or idle.
func (o *Output) dropTimed() {
	o.mu.Lock()
	defer o.mu.Unlock()
	clear(o.timed)
	o.timed = o.timed[:0]
}

// speechEndClock holds an estimated last-frame time until a later account
// confirms that position played without an intervening disruption.
type speechEndClock struct {
	position  int64
	at        time.Time
	mono      int64
	trigger   int64
	since     uint64
	confirmed bool
	invalid   bool
}

// A lost account cannot validate a previously estimated end.
func (o *Output) loseSpeechEndAccounts() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, in := range o.order {
		c := &in.endClock
		if in.speaking && c.position == in.audioTo && !c.at.IsZero() && !c.confirmed {
			c.invalid = true
		}
	}
}

// timeSpeechEnds times the end of each speech under way from a, the
// stream's account read on its mixer goroutine after a write (readAccount).
// The stored time is the upper end of the account's read interval. An
// account that does not hold loses the ends it would have confirmed.
func (o *Output) timeSpeechEnds(a deviceAccount, rate int) {
	o.mu.Lock()
	needed := false
	for _, in := range o.order {
		c := &in.endClock
		if in.speaking && !in.startPending && !in.cancelled &&
			(c.position != in.audioTo || (!c.confirmed && !c.invalid)) {
			needed = true
			break
		}
	}
	o.mu.Unlock()
	if !needed || !a.read {
		return
	}
	if !a.ok {
		o.loseSpeechEndAccounts()
		return
	}
	at, atMono, trigger := a.at, a.atMono, a.trigger

	o.mu.Lock()
	defer o.mu.Unlock()
	played := o.pos - a.delay
	for _, in := range o.order {
		if !in.speaking || in.startPending || in.cancelled || in.audioTo <= 0 {
			continue
		}
		c := &in.endClock
		if c.position != in.audioTo {
			*c = speechEndClock{position: in.audioTo}
		}
		if c.confirmed || c.invalid {
			continue
		}
		if !c.at.IsZero() && (c.since != o.disruptions || c.trigger != trigger) {
			c.invalid = true
			continue
		}
		if c.at.IsZero() {
			offset := time.Duration(in.audioTo-played) * time.Second / time.Duration(rate)
			c.at = at.Add(offset)
			if atMono != 0 {
				c.mono = atMono + int64(offset)
			}
			c.trigger, c.since = trigger, o.disruptions
		}
		if played >= in.audioTo && !at.Before(c.at) {
			c.confirmed = true
		}
	}
}

// playPosition is a stream's account of its playback, read at one moment:
// whether it runs, how many frames it was given that it has not yet played
// (its delay), and the trigger timestamp of its last start, stop, suspend or
// resume, read between before and after, on CLOCK_MONOTONIC in nanoseconds;
// wall is the wall clock at before: the two are one stamp (monoclock.Now).
type playPosition struct {
	running       bool
	delay         int
	trigger       int64
	before, after int64
	wall          time.Time
}

// timeAudible reads the stream's account of its playback right after a write,
// and times each speech that waits for it (AudibleEvent): its first queued
// sample, at stream position p, leaves the buffer (o.pos - delay) positions
// into the stream's playing, at the read's time plus (p - (o.pos - delay))
// positions at rate, in the past if the stream has played it. A stream that
// does not run yet (still filling, before its start threshold) gives no time:
// it will start later than its delay says. A timed speech is reported only
// once its time has passed with no disruption since its first write
// (settleAudibles).
func (o *Output) timeAudible(position playPositionStream, rate int) {
	if position == nil {
		return
	}
	pos, ok := position.playPosition()
	if !ok || !pos.running {
		return
	}
	mid := pos.before + (pos.after-pos.before)/2
	err := pos.after - mid + 1
	o.mu.Lock()
	defer o.mu.Unlock()
	played := o.pos - int64(pos.delay)
	second := int64(time.Second)
	for _, in := range o.order {
		if !in.audiblePending {
			continue
		}
		in.audiblePending = false
		at := mid + (in.audibleAt-played)*second/int64(rate)
		o.timed = append(o.timed, timedAudible{since: in.audibleSince, trigger: pos.trigger, position: in.audibleAt, event: AudibleEvent{
			Input:  in.name,
			Speech: in.speech,
			At:     monoclock.Stamp{Wall: pos.wall.Add(time.Duration(at - pos.before)), Mono: at},
			Lead:   (in.audibleLead*second + int64(rate) - 1) / int64(rate),
			Err:    err,
		}})
	}
}
