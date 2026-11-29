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
// its state and event, while it is in one: a Pi that restarts in the middle
// of a call has no link from its start, and a chat pause cannot reach it
// until the bridge links again (spec "Keepalive and a lost link"), so it
// holds the gate from its start as for a lost link. The file is written
// whole by a rename, and removed when the call ends.
const callStateFile = "call-state.json"

// savedCall is what callStateFile holds: the call's state, checking or live,
// and its event id.
type savedCall struct {
	State string `json:"state"`
	Event string `json:"event"`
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
type linkClock interface {
	Now() time.Time
	At(t time.Time) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                  { return time.Now() }
func (realClock) At(t time.Time) <-chan time.Time { return time.After(time.Until(t)) }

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
// changes run one at a time (change), and each one that holds or releases
// the gate does so before the next starts; reads (mu) never wait on the
// gate.
type callState struct {
	ctx      context.Context // the app's: the lost call's timer ends with it
	clock    linkClock
	gate     linkHold
	target   time.Duration // the call input's jitter target
	build    string
	path     string // of callLinkVersionsFile
	callPath string // of callStateFile
	log      *slog.Logger

	change  sync.Mutex  // serializes the changes below, and guards speaker and saved
	speaker callSpeaker // nil until the unit's speaker is known (playOn), and on a unit with none
	saved   savedCall   // the call callStateFile holds; none when it holds none

	mu       sync.Mutex // guards the fields below; held only briefly
	state    string     // call.CallNone, CallChecking or CallLive
	event    string     // the call's event id, "" with no call
	link     string     // call.LinkUp, LinkDown or LinkVersionMismatch
	versions []int      // the call pool's bridge's list at its last link; nil before
	held     bool       // the gate is held for the lost link
	input    callInputSink
	back     chan struct{} // closed when the link is up again after a loss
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
}

// newCallState is the call state of cfg, with the call pool's last link
// versions, and the call the Pi was in when it stopped, if any, taken up as
// a call whose link is down (restoreCall): the gate is held before
// newCallState returns.
func newCallState(ctx context.Context, cfg *callLinkConfig) *callState {
	s := &callState{
		ctx: ctx, clock: cfg.Clock, gate: cfg.Gate, speaker: cfg.Speaker,
		target: cfg.Call.JitterTarget(),
		build:  cfg.Build, path: filepath.Join(cfg.DataDir, callLinkVersionsFile),
		callPath: filepath.Join(cfg.DataDir, callStateFile), log: cfg.Log,
		saved: savedCall{State: call.CallNone}, state: call.CallNone, link: call.LinkDown,
	}
	versions, err := readLinkVersions(s.path)
	switch {
	case err == nil:
		s.versions = versions
	case !errors.Is(err, os.ErrNotExist):
		s.log.Warn("the call pool's last link versions are unreadable; /api/status gives none until its bridge links again", "path", s.path, "error", err)
	}
	s.restoreCall()
	return s
}

// restoreCall takes up the call callStateFile keeps, if any: the Pi stopped
// in it, so its link is down from the start. As for a link lost in a call,
// the gate is held until the bridge's hello gives its pause state, and the
// call ends once its link has stayed down for callLostAfter, counted from
// this start. The down counts in the call's readings, which start again
// empty. A file that cannot be read holds nothing, with a warning: it is
// written whole by a rename, so only a damaged disk leaves one.
func (s *callState) restoreCall() {
	saved, err := readSavedCall(s.callPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return
	case err != nil:
		s.log.Warn("the call this Pi was in when it stopped is unreadable; the gate is not held for it", "path", s.callPath, "error", err)
		return
	}
	s.change.Lock()
	defer s.change.Unlock()
	now := s.clock.Now()
	back := make(chan struct{})
	s.mu.Lock()
	s.state, s.event, s.back = saved.State, saved.Event, back
	s.downs, s.downAt = 1, now
	s.mu.Unlock()
	s.saved = saved
	go s.endIfLost(s.clock.At(now.Add(callLostAfter)), back)
	s.log.Warn(fmt.Sprintf("CALL-LINK down reason=restart state=%s event=%s", saved.State, saved.Event))
	s.settle()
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

// helloFrom takes the bridge's hello, and reports whether it names a link
// version the Pi accepts. The call pool's bridge's list is kept (D20), also
// when it shares none, which the nightly update reads. With a common
// version the link is up, the call is what the hello says, and the gate's
// hold ends: the hello gives the bridge's pause state. With none, the link
// is version_mismatch when the call pool's bridge named the list: the page's
// line then names the list /api/status gives; the test pool's leaves it.
func (s *callState) helloFrom(bridge server.CallBridge, h *call.Hello) bool {
	s.change.Lock()
	defer s.change.Unlock()
	_, common := call.Choose(call.Accepted, h.LinkVersions)
	now := s.clock.Now()
	s.mu.Lock()
	keep := bridge.Preferred && !slices.Equal(s.versions, h.LinkVersions)
	if keep {
		s.versions = slices.Clone(h.LinkVersions)
	}
	switch {
	case common:
		s.link = call.LinkUp
		s.endDownLocked(now)
		state, event := helloCall(h)
		s.setCallLocked(state, event, now)
		if s.back != nil {
			close(s.back)
			s.back = nil
		}
	case bridge.Preferred:
		s.link = call.LinkVersionMismatch
	}
	s.mu.Unlock()
	if keep {
		if err := writeJSONFile(s.path, h.LinkVersions); err != nil {
			s.log.Warn("the call pool's link versions were not kept; a restart forgets them until its bridge links again", "path", s.path, "error", err)
		}
	}
	if common {
		s.log.Info(fmt.Sprintf("CALL-LINK up bridge=%s versions=%s", bridge.Account, joinVersions(h.LinkVersions)))
	} else {
		s.log.Warn(fmt.Sprintf("CALL-LINK version_mismatch bridge=%s bridge_versions=%s pi_versions=%s", bridge.Account, joinVersions(h.LinkVersions), joinVersions(call.Accepted)))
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
// it live; the bot's leave ends it. A rate_fault is kept as the call's last
// (C5's rate_fault). The other messages are later slices' work.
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
	s.log.Info(fmt.Sprintf("CALL state=%s event=%s", state, event))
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
	if s.back != nil {
		close(s.back)
		s.back = nil
	}
	s.mu.Unlock()
	s.log.Info("CALL-LINK up bridge=" + bridge.Account)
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
		after := s.clock.At(s.clock.Now().Add(callLostAfter))
		go s.endIfLost(after, back)
	}
	s.log.Warn(fmt.Sprintf("CALL-LINK down reason=%s state=%s", why, state))
	s.settle()
}

// endIfLost ends the call once after fires, unless the link was back first.
func (s *callState) endIfLost(after <-chan time.Time, back <-chan struct{}) {
	select {
	case <-after:
	case <-back:
		return
	case <-s.ctx.Done():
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

// settle brings the gate's hold, the call input and the saved call in line
// with the state: the gate is held while a call's link is not up, the call
// input is open while the call is live with its link up, and callStateFile
// holds the call while there is one. The caller holds change.
func (s *callState) settle() {
	s.mu.Lock()
	inCall := s.state != call.CallNone
	up := s.link == call.LinkUp
	hold := inCall && !up
	wasHeld := s.held
	s.held = hold
	wantInput := s.state == call.CallLive && up
	var closing callInputSink
	if !wantInput && s.input != nil {
		closing, s.input = s.input, nil
		s.lateClosed += closing.Stats().Late
	}
	open := wantInput && s.input == nil && s.speaker != nil
	current := savedCall{State: s.state, Event: s.event}
	s.mu.Unlock()
	if closing != nil {
		closing.Close()
	}
	switch {
	case hold && !wasHeld:
		s.gate.HoldForLink()
	case !hold && wasHeld:
		s.gate.ReleaseLinkHold()
	}
	if open {
		in := s.speaker(faultCallInput(audio.CallInputConfig{TargetDepth: s.target}))
		s.mu.Lock()
		s.input = in
		s.mu.Unlock()
	}
	if current != s.saved {
		s.save(current)
	}
}

// save keeps c in callStateFile, written whole by a rename, or removes the
// file when c is no call. A failure is logged, and the next change tries
// again.
func (s *callState) save(c savedCall) {
	var err error
	if c.State == call.CallNone {
		if err = os.Remove(s.callPath); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	} else {
		err = writeJSONFile(s.callPath, c)
	}
	if err != nil {
		s.log.Warn("the call this Pi is in was not kept; a restart in it would not hold the gate", "path", s.callPath, "error", err)
		return
	}
	s.saved = c
}

// writeJSONFile writes v as JSON to path, whole by a rename, so a restart
// reads the old value or the new one.
func writeJSONFile(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writePrivateFile(filepath.Dir(path), filepath.Base(path), append(data, '\n'))
}

// joinVersions writes a list of link versions for a log line: 1,2.
func joinVersions(vs []int) string {
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ",")
}

// gateCallState is the state the Pi's hello gives: the gate's state and its
// count of closings. Before the states and controls of a call (slice 5) the
// gate keeps no source of a pause, so listening reads as the office's
// control and closed as the office's close; and the call never hears the
// room before the call capture carries the office to the bridge.
func gateCallState(g *captureGate) call.State {
	closings, _ := g.voiceStamp()
	st := call.State{State: g.micState().String(), Closings: closings, PauseSource: "none"}
	switch g.micState() {
	case micListening:
		st.PauseSource = "office_control"
	case micClosed:
		st.PauseSource = "office_close"
	}
	return st
}
