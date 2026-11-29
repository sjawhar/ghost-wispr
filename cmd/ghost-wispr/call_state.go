package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

// callLinkVersionsFile, in the data directory (the database's), keeps the
// link versions the call pool's bridge named at its last link, so the Pi
// still gives them in /api/status after a restart, before the bridge links
// again (D20): the nightly update holds a release that shares none of them.
const callLinkVersionsFile = "call-link-versions.json"

// callStateFile, beside callLinkVersionsFile, keeps the call the Pi is in,
// its state, its event, its bridge's account and the build that kept it,
// while it is in one: a Pi that restarts in the middle of a call has no link
// from its start, and a chat pause cannot reach it until the bridge links
// again (spec "Keepalive and a lost link"), so it holds the gate from its
// start as for a lost link. The file is written whole by a rename, and
// removed when the call ends.
const callStateFile = "call-state.json"

// savedCall is what callStateFile holds: the call's state, checking or live,
// its event id, the account of the bridge whose call it is, and the build
// that kept it (call.BuildRelease or BuildCallfault).
type savedCall struct {
	State  string `json:"state"`
	Event  string `json:"event"`
	Bridge string `json:"bridge,omitempty"`
	Build  string `json:"build,omitempty"`
}

// callLostAfter is how long a call's link may stay down before the Pi takes
// the call as over. The bridge counts its link down after 750 ms of silence,
// and 2 minutes later posts the lost notice and leaves (spec, "Keepalive and
// a lost link", step 4); 15 s more is room for that leave. An instance that
// stopped mid-call never comes back to say its bot left, and a call left
// live would hold the nightly update and the office's gate for good. A
// bridge that comes back later says in its hello whether a bot is in a call.
const callLostAfter = 2*time.Minute + 15*time.Second

// linkClock is the time the link and the call state read: the wall clock in
// the release, a fake one a test moves. At takes a time, not a wait, so a
// deadline holds however late it is armed: one already passed fires at once.
// AfterFunc runs f once t has come, as time.AfterFunc does, and holds no
// goroutine while it waits; a test's clock runs f when it moves past t.
type linkClock interface {
	Now() time.Time
	At(t time.Time) <-chan time.Time
	AfterFunc(t time.Time, f func())
}

type realClock struct{}

func (realClock) Now() time.Time                  { return time.Now() }
func (realClock) At(t time.Time) <-chan time.Time { return time.After(time.Until(t)) }
func (realClock) AfterFunc(t time.Time, f func()) { time.AfterFunc(time.Until(t), f) }

// linkHold is the capture gate's hold for a lost link (captureGate).
type linkHold interface {
	HoldForLink()
	ReleaseLinkHold()
}

// callInputSink is the call's input of the speaker (audio.CallInput): the
// call mix's frames go into it, it counts what its jitter buffer did with
// them, and it closes at the call's end or the link's loss.
type callInputSink interface {
	Push(seq uint32, pcm []int16)
	Stats() call.JitterStats
	Close()
}

// callSpeaker makes the call's input of the speaker (audio.Output.CallInput);
// nil on a unit with no speaker, where the call mix goes nowhere.
type callSpeaker func(cfg audio.CallInputConfig) callInputSink

// callState is the Pi's state of the call (C5): the call's state and event
// as the bridge reports them, kept across a restart (callStateFile), the
// link, the call pool's last link versions, the gate's hold while a call's
// link is down, the call input while the call is live with its link up, and
// the call's readings for the live checks: the bridge's last rate fault and
// the stats, each kept from the call's start until the next call's. Its
// changes run one at a time (change), in memory; the gate's hold follows
// them on a goroutine of its own, and the kept files on another (follow),
// so no change, and no link's loop that makes one, waits on the gate or the
// disk, and no hold of the gate waits on the disk. Reads (mu) never wait on
// either.
type callState struct {
	ctx      context.Context // the app's: the lost call's timer and the followers end with it
	clock    linkClock
	gate     linkHold
	target   time.Duration // the call input's jitter target
	build    string
	path     string               // of callLinkVersionsFile
	callPath string               // of callStateFile
	syncFile func(*os.File) error // syncs a kept file, or its directory, to the disk
	log      *slog.Logger

	change  sync.Mutex  // serializes the changes below, and guards speaker
	speaker callSpeaker // nil until the unit's speaker is known (playOn), and on a unit with none

	mu       sync.Mutex // guards the fields below; held only briefly
	state    string     // call.CallNone, CallChecking or CallLive
	event    string     // the call's event id, "" with no call
	bridge   string     // the account of the last bridge whose hello the Pi took, whose call the call is
	link     string     // call.LinkUp, LinkDown or LinkVersionMismatch
	versions []int      // the call pool's bridge's list at its last link; nil before
	input    callInputSink
	back     chan struct{} // a token of the link's last loss, nil once it is up again: the loss's end rule acts only while it is the last
	// The call's readings: the bridge's last rate fault; the delay change of
	// the call mix's frames while the call is live; the round trips of the
	// pings in the call; the late frames of the call's closed call inputs;
	// and the link's downs in the call, the lengths of those that ended, and
	// when the open one started (zero with none).
	rateFault  *call.RateFaultReport
	delays     call.DelayChange
	pings      call.RoundTrips
	lateClosed uint64
	downs      int
	gaps       []int64
	downAt     time.Time
	// What settle last asked for (want), and how many asks there were; the
	// gate's follower and the files' each count the asks they carried out.
	// kept signals each ask, each one carried out, and a follower's end.
	want       callEffects
	asked      uint64
	gateFollow follower
	fileFollow follower
	kept       *sync.Cond
}

// follower is one of the call state's two followers (follow): done counts
// the asks it carried out, and ended says it stopped with the app.
type follower struct {
	done  uint64
	ended bool
}

// callEffects are what the call state keeps outside itself: the gate's hold
// for a call's lost link, the call in callStateFile, and the call pool's
// link versions in callLinkVersionsFile (nil: none to write).
type callEffects struct {
	hold     bool
	call     savedCall
	versions []int
}

// newCallState is the call state of cfg, with the call pool's last link
// versions, and the call the Pi was in when it stopped, if any, taken up as
// a call whose link is down (restoreCall): the gate is held before
// newCallState returns. A versions file that cannot be read, such as an
// empty one a power cut left, gives no list, with a warning, and is
// replaced at the call pool's next link.
func newCallState(ctx context.Context, cfg *callLinkConfig) *callState {
	s := &callState{
		ctx: ctx, clock: cfg.Clock, gate: cfg.Gate, speaker: cfg.Speaker,
		target: cfg.Call.JitterTarget(),
		build:  cfg.Build, path: filepath.Join(cfg.DataDir, callLinkVersionsFile),
		callPath: filepath.Join(cfg.DataDir, callStateFile), syncFile: cfg.Sync, log: cfg.Log,
		state: call.CallNone, link: call.LinkDown,
	}
	if s.syncFile == nil {
		s.syncFile = (*os.File).Sync
	}
	s.kept = sync.NewCond(&s.mu)
	versions, err := readLinkVersions(s.path)
	switch {
	case err == nil:
		s.versions = versions
		// The call pool's bridge named no version this Pi accepts at its
		// last link: the link stays version_mismatch, as before the
		// restart, until a link that shares one, so the page keeps its line.
		if _, common := call.Choose(call.Accepted, versions); !common {
			s.link = call.LinkVersionMismatch
		}
	case !errors.Is(err, os.ErrNotExist):
		s.log.Warn("the call pool's last link versions are unreadable; /api/status gives none until its bridge links again", "path", s.path, "error", err)
	}
	saved := s.restoreCall()
	context.AfterFunc(ctx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.kept.Broadcast()
	})
	go s.follow(&s.gateFollow, s.holdGate())
	go s.follow(&s.fileFollow, s.keepFiles(&callEffects{call: saved, versions: s.versions}))
	s.waitKept()
	return s
}

// restoreCall takes up the call callStateFile keeps, if any, and gives what
// the file holds, or no call: the Pi stopped in it, so its link is down from
// the start. As for a link lost in a call, the gate is held until the
// bridge's hello gives its pause state, and the call ends once its link has
// stayed down for callLostAfter, counted from this start. The down counts in
// the call's readings, which start again empty. A file that cannot be read
// holds nothing, with a warning: it is written whole by a rename, so only a
// damaged disk leaves one. A call the other build kept is not taken up, and
// its file is removed: the callfault build shares the release's data
// directory, and a fault run that ends in a test call would otherwise have
// the release hold the gate, and show a call that holds the nightly update,
// for a call no release bridge is in.
func (s *callState) restoreCall() savedCall {
	saved, err := readSavedCall(s.callPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return savedCall{State: call.CallNone}
	case err != nil:
		s.log.Warn("the call this Pi was in when it stopped is unreadable; the gate is not held for it", "path", s.callPath, "error", err)
		return savedCall{State: call.CallNone}
	}
	s.change.Lock()
	defer s.change.Unlock()
	if saved.Build != s.build {
		s.log.Warn(fmt.Sprintf("CALL-LINK restart_ignored state=%s event=%s kept_by=%s build=%s", saved.State, saved.Event, saved.Build, s.build))
		s.settle() // no call: the file is removed
		return saved
	}
	now := s.clock.Now()
	back := make(chan struct{})
	s.mu.Lock()
	s.state, s.event, s.bridge, s.back = saved.State, saved.Event, saved.Bridge, back
	s.downs, s.downAt = 1, now
	s.mu.Unlock()
	s.clock.AfterFunc(now.Add(callLostAfter), func() { s.endIfLost(back) })
	s.log.Warn(fmt.Sprintf("CALL-LINK down reason=restart state=%s event=%s", saved.State, saved.Event))
	s.settle()
	return saved
}

// readSavedCall reads the call callStateFile keeps: checking or live, with
// its event.
func readSavedCall(path string) (savedCall, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return savedCall{}, err
	}
	var c savedCall
	if err := json.Unmarshal(data, &c); err != nil {
		return savedCall{}, err
	}
	if c.State != call.CallChecking && c.State != call.CallLive {
		return savedCall{}, fmt.Errorf("%s holds %s, not a call", path, data)
	}
	return c, nil
}

// playOn plays the call mix on the speaker's call input: speaker makes it,
// from the next one the call opens. main gives it once the speaker's output
// exists, after the call state has held the gate for a restart in a call.
func (s *callState) playOn(speaker callSpeaker) {
	s.change.Lock()
	defer s.change.Unlock()
	s.speaker = speaker
	s.settle()
}

// readLinkVersions reads the list callLinkVersionsFile keeps: a JSON array
// of link versions, each from 1.
func readLinkVersions(path string) ([]int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var versions []int
	if err := json.Unmarshal(data, &versions); err != nil {
		return nil, err
	}
	if len(versions) == 0 || slices.ContainsFunc(versions, func(v int) bool { return v < 1 }) {
		return nil, fmt.Errorf("%s holds %s, not a list of link versions", path, data)
	}
	return versions, nil
}

// status is GET /api/status's call object. The call never hears the room
// before the call capture (slice 5) carries the office to the bridge.
func (s *callState) status() call.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := call.Status{
		State: s.state, Event: s.event, Link: s.link, Build: s.build,
		LinkVersions: slices.Clone(s.versions), PiLinkVersions: slices.Clone(call.Accepted),
		Stats: call.Stats{
			DelayOutOfRange: s.delays.OutOfRange(),
			LateFrames:      call.LateFrames{CallInput: s.lateClosed},
			LinkDownCount:   s.downs,
			LinkDownGapsMS:  append([]int64{}, s.gaps...),
		},
	}
	if s.rateFault != nil {
		fault := *s.rateFault
		st.RateFault = &fault
	}
	if s.delays.Count() > 0 {
		st.Stats.DelayMS.CallToOffice = &call.DelayQuantiles{
			P50: s.delays.QuantileMS(500), P99: s.delays.QuantileMS(990), P999: s.delays.QuantileMS(999),
		}
	}
	if s.pings.Count() > 0 {
		st.Stats.PingRTTMS = &call.PingRTT{P50: s.pings.QuantileMS(500), P999: s.pings.QuantileMS(999), Max: s.pings.MaxMS()}
	}
	if s.input != nil {
		st.Stats.LateFrames.CallInput += s.input.Stats().Late
	}
	return st
}

// live reports whether the call is live: its chat check passed.
func (s *callState) live() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == call.CallLive
}

// callMix takes a frame of the call mix and the frame's raw difference, its
// receive time less its header's sender clock: the difference counts in the
// call's delay change while the call is live, and the frame plays while a
// call input is open, with the call live and its link up.
func (s *callState) callMix(seq uint32, pcm []int16, diff time.Duration) {
	s.mu.Lock()
	if s.state == call.CallLive {
		s.delays.Add(diff)
	}
	in := s.input
	s.mu.Unlock()
	if in != nil {
		in.Push(seq, pcm)
	}
}

// pinged counts the round trip of a ping the bridge answered, in a call.
func (s *callState) pinged(rtt time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != call.CallNone {
		s.pings.Add(rtt)
	}
}

// heldOut reports whether bridge's link is kept out of the call that goes
// on: a call of another bridge, and bridge without the call preference, as
// the test pool's while the call pool's link is lost. Only the call's own
// bridge, or the call pool's, changes the call, so the link closes such a
// bridge's connection before its hello: the bridge counts no link up and
// runs no join pass, and it dials again each second until the call is over.
// The call cannot become another bridge's meanwhile: /call serves one
// connection at a time, and only that connection's messages start a call.
func (s *callState) heldOut(bridge server.CallBridge) bool {
	s.mu.Lock()
	held := s.state != call.CallNone && bridge.Account != s.bridge && !bridge.Preferred
	holder, state := s.bridge, s.state
	s.mu.Unlock()
	if held {
		s.log.Warn(fmt.Sprintf("CALL-LINK call_held bridge=%s holder=%s state=%s", server.LogName(bridge.Account), server.LogName(holder), state))
	}
	return held
}

// helloFrom takes the bridge's hello, and reports whether it names a link
// version the Pi accepts. The call pool's bridge's list is kept (D20), also
// when it shares none, which the nightly update reads. With a common
// version the link is up, the call is what the hello says and whose bridge
// it is, and the gate's hold ends: the hello gives the bridge's pause state.
// With none, the link is version_mismatch when the call pool's bridge named
// the list: the page's line then names the list /api/status gives; the test
// pool's leaves it.
func (s *callState) helloFrom(bridge server.CallBridge, h *call.Hello) bool {
	s.change.Lock()
	defer s.change.Unlock()
	_, common := call.Choose(call.Accepted, h.LinkVersions)
	now := s.clock.Now()
	s.mu.Lock()
	if bridge.Preferred && !slices.Equal(s.versions, h.LinkVersions) {
		s.versions = slices.Clone(h.LinkVersions)
	}
	switch {
	case common:
		s.bridge, s.link = bridge.Account, call.LinkUp
		s.endDownLocked(now)
		state, event := helloCall(h)
		s.setCallLocked(state, event, now)
		s.back = nil
	case bridge.Preferred:
		s.link = call.LinkVersionMismatch
	}
	s.mu.Unlock()
	if common {
		s.log.Info(fmt.Sprintf("CALL-LINK up bridge=%s versions=%s", server.LogName(bridge.Account), joinVersions(h.LinkVersions)))
	} else {
		s.log.Warn(fmt.Sprintf("CALL-LINK version_mismatch bridge=%s bridge_versions=%s pi_versions=%s", server.LogName(bridge.Account), joinVersions(h.LinkVersions), joinVersions(call.Accepted)))
	}
	s.settle()
	return common
}

// helloCall is the call the bridge's hello reports: a bot that waits or is
// admitted is checking, one in the call has passed its chat check, and no
// bot is no call.
func helloCall(h *call.Hello) (state, event string) {
	if h.Event != nil {
		event = h.Event.ID
	}
	switch h.BotState {
	case "joining", "admitted":
		return call.CallChecking, event
	case "in_call":
		return call.CallLive, event
	default:
		return call.CallNone, ""
	}
}

// apply takes the bridge's call, chat_check and rate_fault messages, which
// came at at. A bot that asks to join or is admitted makes its call
// checking; one in the call after its chat check, or that chat check, makes
// it live; the bot's leave ends it. A message that changes the call's state
// or event is logged, once: a bot that asks to join and is then admitted,
// or a chat check followed by the bot in the call, is one change each. A
// rate_fault is kept as the call's last (C5's rate_fault). The other
// messages are later slices' work.
func (s *callState) apply(c *call.Control, at time.Time) {
	s.change.Lock()
	defer s.change.Unlock()
	if c.RateFault != nil {
		s.mu.Lock()
		s.rateFault = &call.RateFaultReport{SamplesPerSecond: c.RateFault.SamplesPerSecond, At: at}
		s.mu.Unlock()
		s.log.Warn(fmt.Sprintf("CALL-RATE-FAULT samples_per_second=%d", c.RateFault.SamplesPerSecond))
		return
	}
	s.mu.Lock()
	was, wasEvent := s.state, s.event
	switch {
	case c.Call != nil && (c.Call.BotState == "joining" || c.Call.BotState == "admitted"):
		s.setCallLocked(call.CallChecking, c.Call.Event.ID, at)
	case c.Call != nil && c.Call.BotState == "in_call":
		s.setCallLocked(call.CallLive, c.Call.Event.ID, at)
	case c.Call != nil && c.Call.BotState == "left" && c.Call.Event.ID == s.event:
		s.setCallLocked(call.CallNone, "", at)
	case c.ChatCheck != nil && c.ChatCheck.Result == "passed" && c.ChatCheck.Event == s.event && s.state == call.CallChecking:
		s.setCallLocked(call.CallLive, s.event, at)
	default:
		s.mu.Unlock()
		return
	}
	state, event := s.state, s.event
	s.mu.Unlock()
	if state != was || event != wasEvent {
		s.log.Info(fmt.Sprintf("CALL state=%s event=%s", state, event))
	}
	s.settle()
}

// setCallLocked sets the call's state and event at now. A call that starts,
// from none, starts its readings again: no rate fault and empty stats. A
// call that ends ends its open link-down, if any. The caller holds mu.
func (s *callState) setCallLocked(state, event string, now time.Time) {
	switch {
	case s.state == call.CallNone && state != call.CallNone:
		s.rateFault = nil
		s.delays.Reset()
		s.pings.Reset()
		s.lateClosed, s.downs, s.gaps, s.downAt = 0, 0, s.gaps[:0], time.Time{}
	case s.state != call.CallNone && state == call.CallNone:
		s.endDownLocked(now)
	}
	s.state, s.event = state, event
}

// endDownLocked ends the call's open link-down at now, and keeps its length.
// The caller holds mu.
func (s *callState) endDownLocked(now time.Time) {
	if !s.downAt.IsZero() {
		s.gaps = append(s.gaps, now.Sub(s.downAt).Milliseconds())
		s.downAt = time.Time{}
	}
}

// linkBack takes the bridge's pong while the Pi counts the link down: it
// gives the bridge's pause state, so the link is up again and the hold ends.
func (s *callState) linkBack(bridge server.CallBridge) {
	s.change.Lock()
	defer s.change.Unlock()
	s.mu.Lock()
	s.link = call.LinkUp
	s.endDownLocked(s.clock.Now())
	s.back = nil
	s.mu.Unlock()
	s.log.Info("CALL-LINK up bridge=" + server.LogName(bridge.Account))
	s.settle()
}

// lost counts an up link down: silent for too long in a call, or ended. In a
// call the gate is held until the bridge's next hello or pong; once the
// link has stayed down for callLostAfter, the call is over. A link that is
// not up is left as it is.
func (s *callState) lost(why string) {
	s.change.Lock()
	defer s.change.Unlock()
	s.mu.Lock()
	if s.link != call.LinkUp {
		s.mu.Unlock()
		return
	}
	s.link = call.LinkDown
	back := make(chan struct{})
	s.back = back
	state := s.state
	if state != call.CallNone {
		s.downs++
		s.downAt = s.clock.Now()
	}
	s.mu.Unlock()
	if state != call.CallNone {
		s.clock.AfterFunc(s.clock.Now().Add(callLostAfter), func() { s.endIfLost(back) })
	}
	s.log.Warn(fmt.Sprintf("CALL-LINK down reason=%s state=%s", why, state))
	s.settle()
}

// endIfLost ends the call whose link went down at the loss back names, once
// callLostAfter has passed: unless the link was back first (back is no
// longer the last loss's), the call has ended, or the app has stopped.
func (s *callState) endIfLost(back chan struct{}) {
	if s.ctx.Err() != nil {
		return
	}
	s.change.Lock()
	defer s.change.Unlock()
	s.mu.Lock()
	if s.back != back || s.state == call.CallNone {
		s.mu.Unlock()
		return
	}
	s.setCallLocked(call.CallNone, "", s.clock.Now())
	s.mu.Unlock()
	s.log.Warn(fmt.Sprintf("CALL state=none reason=link_down_%ds", int(callLostAfter/time.Second)))
	s.settle()
}

// settle brings the call input in line with the state, and asks the
// followers to bring the gate's hold and the kept files in line too: the
// gate is held while a call's link is not up, the call input is open while
// the call is live with its link up, and callStateFile holds the call while
// there is one, with this build's name. The call input opens and closes
// here, at once, so no frame of the call mix plays outside a live call with
// its link up. The caller holds change.
func (s *callState) settle() {
	s.mu.Lock()
	up := s.link == call.LinkUp
	wantInput := s.state == call.CallLive && up
	var closing callInputSink
	if !wantInput && s.input != nil {
		closing, s.input = s.input, nil
		s.lateClosed += closing.Stats().Late
	}
	open := wantInput && s.input == nil && s.speaker != nil
	inCall := s.state != call.CallNone
	saved := savedCall{State: s.state, Event: s.event}
	if inCall {
		saved.Bridge, saved.Build = s.bridge, s.build
	}
	s.want = callEffects{hold: inCall && !up, call: saved, versions: s.versions}
	s.asked++
	s.kept.Broadcast()
	s.mu.Unlock()
	if closing != nil {
		closing.Close()
	}
	if open {
		in := s.speaker(faultCallInput(audio.CallInputConfig{TargetDepth: s.target}))
		s.mu.Lock()
		s.input = in
		s.mu.Unlock()
	}
}

// follow carries out settle's asks with apply, until the app stops and then
// the last one left, and counts them in f. There are two followers: the
// gate's hold (holdGate) and the kept files (keepFiles), so a hold never
// waits for a write to the disk, which an SD card under the recorder's own
// writes can take hundreds of milliseconds to sync. Each ask gives the whole
// state, so the asks that come while a follower waits are carried out as
// one, the latest, never out of their order: a link lost and back meanwhile
// releases the gate as soon as the follower holds it, or never holds it.
func (s *callState) follow(f *follower, apply func(want *callEffects)) {
	defer func() {
		s.mu.Lock()
		f.ended = true
		s.kept.Broadcast()
		s.mu.Unlock()
	}()
	for {
		s.mu.Lock()
		for f.done == s.asked && s.ctx.Err() == nil {
			s.kept.Wait()
		}
		if f.done == s.asked {
			s.mu.Unlock()
			return
		}
		want, asked := s.want, s.asked
		s.mu.Unlock()
		apply(&want)
		s.mu.Lock()
		f.done = asked
		s.kept.Broadcast()
		s.mu.Unlock()
	}
}

// holdGate is the gate's follower's work: it holds or releases the gate as
// an ask wants. The gate is not held when the follower starts.
func (s *callState) holdGate() func(want *callEffects) {
	held := false
	return func(want *callEffects) {
		switch {
		case want.hold && !held:
			s.gate.HoldForLink()
		case !want.hold && held:
			s.gate.ReleaseLinkHold()
		}
		held = want.hold
	}
}

// keepFiles is the files' follower's work: it writes the saved call and the
// call pool's link versions as an ask wants. Applied is what the files held
// when the follower started; a write that fails is logged, and the next ask
// tries it again.
func (s *callState) keepFiles(applied *callEffects) func(want *callEffects) {
	return func(want *callEffects) {
		if want.call != applied.call && s.save(want.call) {
			applied.call = want.call
		}
		if want.versions != nil && !slices.Equal(want.versions, applied.versions) && s.saveVersions(want.versions) {
			applied.versions = want.versions
		}
	}
}

// waitKept waits until a change under way has asked the followers, and each
// has carried out that ask and every one before it, or has ended with the
// app. A change shows in status before its ask, so a reader that saw it
// waits here for its gate hold and its files. The caller holds no change.
func (s *callState) waitKept() {
	s.change.Lock()
	s.mu.Lock()
	asked := s.asked
	s.change.Unlock()
	defer s.mu.Unlock()
	caughtUp := func(f *follower) bool { return f.done >= asked || f.ended }
	for !caughtUp(&s.gateFollow) || !caughtUp(&s.fileFollow) {
		s.kept.Wait()
	}
}

// save keeps c in callStateFile, or removes the file when c is no call, and
// reports whether it did. A failure is logged.
func (s *callState) save(c savedCall) bool {
	var err error
	if c.State == call.CallNone {
		err = removeFile(s.callPath, s.syncFile)
	} else {
		err = writeJSONFile(s.callPath, c, s.syncFile)
	}
	if err != nil {
		s.log.Warn("the call this Pi is in was not kept; the next change tries again, and a restart before it would not hold the gate", "path", s.callPath, "error", err)
		return false
	}
	return true
}

// saveVersions keeps the call pool's link versions in callLinkVersionsFile,
// and reports whether it did. A failure is logged.
func (s *callState) saveVersions(versions []int) bool {
	if err := writeJSONFile(s.path, versions, s.syncFile); err != nil {
		s.log.Warn("the call pool's link versions were not kept; the next change tries again, and a restart before it gives the list kept before, or none, until its bridge links again", "path", s.path, "error", err)
		return false
	}
	return true
}

// writeJSONFile writes v as JSON to path, readable by its owner alone,
// whole and durably: a temporary file beside it (os.CreateTemp's mode is
// 0600), synced to the disk before the rename that puts it in place, and
// the directory synced after it. So a crash or a power cut leaves the old
// value or the new one: without the first sync, ext4 can commit the rename
// before the data of a file that replaced none, and a power cut then leaves
// an empty file. syncFile syncs a file or a directory.
func writeJSONFile(path string, v any, syncFile func(*os.File) error) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = syncFile(f)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return syncDir(filepath.Dir(path), syncFile)
}

// removeFile removes path, if it is there, and syncs its directory, so a
// power cut cannot bring it back.
func removeFile(path string, syncFile func(*os.File) error) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncDir(filepath.Dir(path), syncFile)
}

// syncDir syncs dir to the disk, which makes a rename or a removal in it
// durable.
func syncDir(dir string, syncFile func(*os.File) error) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = syncFile(d)
	if closeErr := d.Close(); err == nil {
		err = closeErr
	}
	return err
}

// joinVersions writes a list of link versions for a log line: 1,2.
func joinVersions(vs []int) string {
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ",")
}

// gateStates is what gateCallState reads of the capture gate (captureGate):
// the microphone's state and the gate's count of closings, read together.
type gateStates interface {
	helloState() (micState, int)
}

// gateCallState is the state the Pi's hello gives: the gate's state and its
// count of closings. Before the states and controls of a call (slice 5) the
// gate keeps no source of a pause, so listening reads as the office's
// control and closed as the office's close; and the call never hears the
// room before the call capture carries the office to the bridge. The state
// and the closings are read once, together, so a pause meanwhile cannot give
// a state, a source and a count that disagree.
func gateCallState(g gateStates) call.State {
	state, closings := g.helloState()
	st := call.State{State: state.String(), Closings: closings, PauseSource: "none"}
	switch state {
	case micListening:
		st.PauseSource = "office_control"
	case micClosed:
		st.PauseSource = "office_close"
	}
	return st
}
