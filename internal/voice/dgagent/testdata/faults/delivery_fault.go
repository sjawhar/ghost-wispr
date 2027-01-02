package dgagent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Fault controls of the delivery rule (D16): delivery.go with one fault in
// place, chosen by DGAGENT_DELIVERY_FAULT. Run from the repository's root:
//
//	DGAGENT_DELIVERY_FAULT=confirm_unsealed go test -overlay internal/voice/dgagent/testdata/faults/delivery_fault.json ./internal/voice/dgagent
//
// Faults:
//
//	confirm_unsealed       a reply all of whose audio so far settled confirms before its AgentAudioDone
//	cut_not_unknown        the room's cut makes no reply unknown: a cut reply is decided by what played, restored once its AgentAudioDone comes
//	no_reconcile           the room's cut or Close marks replies unknown before reading the Output's account of what settled
//	settle_at_write        a sample counts as settled once its write returned, within the device's history
//	provisional_owner      words take the outcome of the reply they were reported under alone
//	saved_undecided        Saved gives every word not decided unknown, held and undecided included
//	close_keeps_undecided  Close decides nothing: words undecided at Close stay undecided past Closed
//	held_any_loss          a reply a plain hold dropped is held whatever lost its audio, a failure or another Cancel first (review round 4 at 68d4705d)
//	saved_unknown          Saved gives unknown words once every possible owner's last sample reached a returned device write (review round 4)
//	any_cancel_held        a plain hold holds written samples whatever Cancel ended their Playback, an outside one too (review round 5 at 62633786)
//	defer_delivered        each Delivered is sent at the next decision, one step late
//	stale_write_count      a decision reads the written count while a write is under way (the review at 814f939c)
//	no_continuation        words take their owners' outcomes alone, not those of the replies that continued them after a call's answer (INFRA-10431)
var deliveryFault = os.Getenv("DGAGENT_DELIVERY_FAULT")

// Delivery (K1): what the room heard of the agent's words. Every word of a
// reply is provisional; one rule decides a reply (outcomeLocked), and each
// fragment takes the worst outcome of the replies it may belong to
// (deliverLocked). Saved gives the confirmed words alone.

// fragment is one ConversationText of the agent's, as Said reported it. Its
// owner is the reply the session named it under; owners is every reply its
// words may belong to, owner last, since Deepgram's messages name no reply
// (possibleOwnersLocked). It takes the worst outcome of its owners and of
// the replies that continued them after a call's answer (chainOutcome).
type fragment struct {
	key     string
	words   string
	at      time.Time
	owner   *speech
	owners  []*speech
	outcome voice.Outcome
}

// roomCutLocked is the room speaking over the agent: each reply not yet
// decided that its AgentAudioDone has not sealed is unknown, since Deepgram
// stops it; a sealed one is decided by its samples. s.mu is held.
func (s *session) roomCutLocked() {
	if deliveryFault == "cut_not_unknown" {
		s.decideAllLocked()
		return
	}
	s.unknownLocked(func(sp *speech) bool { return !sp.sealed })
}

// closeLocked is the session's end: each reply not decided yet is unknown.
// s.mu is held.
func (s *session) closeLocked() {
	if deliveryFault == "close_keeps_undecided" {
		return
	}
	s.unknownLocked(func(*speech) bool { return true })
}

// unknownLocked makes each reply not decided yet for which cut says so
// unknown, after deciding each that can be, so a reply whose audio has all
// settled is confirmed from the Output's own account rather than from a
// watch still to wake. s.mu is held.
func (s *session) unknownLocked(cut func(*speech) bool) {
	if deliveryFault != "no_reconcile" {
		s.decideAllLocked()
	}
	for _, sp := range s.speeches {
		if sp.outcome == 0 && cut(sp) {
			sp.unknown = true
		}
	}
	s.decideAllLocked()
}

// decideAllLocked decides each reply that can be decided now, then each
// fragment whose owners are all decided (deliverLocked). s.mu is held.
func (s *session) decideAllLocked() {
	for _, sp := range s.speeches {
		if sp.outcome == 0 {
			sp.outcome = s.outcomeLocked(sp)
		}
	}
	s.deliverLocked()
}

// outcomeLocked is the one rule that decides a reply, or 0 while it cannot
// yet be: unknown at once when something unknown touched it (unknown); else
// it waits until it is sealed and each received sample is taken by its
// Playback and settled, or has a disposition: unknown with no sample, but
// for a reply a call's answer continued (cont), whose words' audio is all
// in the replies after it, and which lost none of its own; held when
// samples the room did not hear were lost to a plain hold alone (the
// written ones to its own Cancel, heldCut; the unwritten ones to its drop,
// heldOnly); unknown when any was lost otherwise (a failure, another
// Cancel, the backlog, Close); else confirmed. A written sample neither
// settled nor cut is watched (watchLocked). Nothing decides from a count a
// write under way may leave behind (writing): the write's own end decides
// again. Its words take the worst of this and its continuations'
// (chainOutcome). s.mu is held.
func (s *session) outcomeLocked(sp *speech) voice.Outcome {
	if sp.unknown {
		return voice.OutcomeUnknown
	}
	if !sp.sealed && deliveryFault != "confirm_unsealed" || sp.writing && deliveryFault != "stale_write_count" {
		return 0
	}
	total := int64(sp.received / 2)
	if total == 0 {
		if sp.cont != nil {
			return voice.OutcomeConfirmed
		}
		return voice.OutcomeUnknown
	}
	k := sp.written.Load()
	if k < total && !sp.dropped {
		return 0 // queued, or in the player's hands
	}
	var settled int64
	gone := false
	if sp.pb != nil {
		settled, gone = sp.pb.Settled()
		if deliveryFault == "settle_at_write" {
			settled = k
		}
	}
	if settled < k && !gone {
		s.watchLocked(sp, k)
		return 0
	}
	switch {
	case settled >= k && k >= total:
		return voice.OutcomeConfirmed
	case deliveryFault == "held_any_loss" && sp.dropped && s.hold:
		return voice.OutcomeHeld
	case deliveryFault == "any_cancel_held" && settled < k && sp.heldOnly && cancelledEnd(sp.pb):
		return voice.OutcomeHeld
	case settled < k && !sp.heldCut, k < total && !sp.heldOnly:
		return voice.OutcomeUnknown
	default:
		return voice.OutcomeHeld
	}
}

// watchLocked decides again once sp's Playback has settled k samples, or its
// generation ended first. s.mu is held.
func (s *session) watchLocked(sp *speech, k int64) {
	if k <= sp.watching {
		return
	}
	sp.watching = k
	pb := sp.pb
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		_ = pb.WaitSettled(s.ctx, k)
		s.pauseAt(pauseSettled, sp)
		s.mu.Lock()
		if !s.ended {
			s.decideAllLocked()
		}
		s.mu.Unlock()
	}()
}

// chainOutcome is the outcome of the words of sp: the worst of sp's and of
// each reply that continued it after a call's answer (speech.cont), whose
// samples may carry its words' audio; unknown as soon as any is, else 0
// while any is undecided. s.mu is held.
func chainOutcome(sp *speech) voice.Outcome {
	if deliveryFault == "no_continuation" {
		return sp.outcome
	}
	outcome, waiting := voice.Outcome(0), false
	for ; sp != nil; sp = sp.cont {
		if sp.outcome == voice.OutcomeUnknown {
			return voice.OutcomeUnknown
		}
		waiting = waiting || sp.outcome == 0
		outcome = max(outcome, sp.outcome)
	}
	if waiting {
		return 0
	}
	return outcome
}

// deliverLocked gives each fragment the worst outcome of its possible
// owners, each with the replies that continued it (chainOutcome): unknown
// as soon as any is unknown, whatever the others will be; else, once all
// are decided, held if any is held, else confirmed. One Delivered decides
// the fragments that come out the same and share one owner; a fragment of
// several possible owners is decided under none (Speech 0). s.mu is held.
func (s *session) deliverLocked() {
	type decision struct {
		speech  uint64
		outcome voice.Outcome
		keys    []string
	}
	var decided []decision
	kept := s.undecided[:0]
	for _, f := range s.undecided {
		outcome, waiting := voice.Outcome(0), false
		for _, sp := range f.owners {
			o := chainOutcome(sp)
			waiting = waiting || o == 0
			outcome = max(outcome, o)
		}
		if outcome != voice.OutcomeUnknown && waiting {
			kept = append(kept, f)
			continue
		}
		f.outcome = outcome
		speech := f.owner.id
		if len(f.owners) > 1 {
			speech = 0
		}
		if n := len(decided); n > 0 && decided[n-1].speech == speech && decided[n-1].outcome == outcome {
			decided[n-1].keys = append(decided[n-1].keys, f.key)
			continue
		}
		decided = append(decided, decision{speech: speech, outcome: outcome, keys: []string{f.key}})
	}
	clear(s.undecided[len(kept):])
	s.undecided = kept
	now := time.Now()
	var events []voice.TalkEvent
	for _, d := range decided {
		events = append(events, voice.TalkEvent{Kind: voice.Delivered, Speech: d.speech, Fragments: d.keys, Outcome: d.outcome,
			AtClose: s.ended && d.outcome == voice.OutcomeUnknown, At: now})
	}
	if deliveryFault == "defer_delivered" {
		late, _ := deferredDelivered.Swap(s, events)
		events, _ = late.([]voice.TalkEvent)
	}
	for i := range events {
		s.emit(&events[i])
	}
}

// deferredDelivered is defer_delivered's Delivered events held back, by
// session, until its next decision.
var deferredDelivered sync.Map

// cancelledEnd is any_cancel_held's test (round 5's cancelledEnd): pb's
// generation ended with a Cancel, whoever's.
func cancelledEnd(pb *audio.Playback) bool {
	done, stop := context.WithCancel(context.Background())
	stop()
	return errors.Is(pb.WaitSettled(done, math.MaxInt64), audio.ErrCancelled)
}

// addFragmentLocked records words of the agent's under owner, the reply
// that takes words now, and reports them (Said) with their key: owner's id
// and the fragment's place in it. The Said names the reply owner continues
// (speech.prev), if any. s.mu is held.
func (s *session) addFragmentLocked(owner *speech, words string, at time.Time) {
	f := &fragment{
		key: fmt.Sprintf("%d.%d", owner.id, owner.frags), words: words, at: at,
		owner: owner, owners: s.possibleOwnersLocked(),
	}
	// Deepgram reports a reply a sentence at a time, with no space between
	// them, and the loop joins a speech's Said events as they come.
	said := words
	if owner.frags > 0 {
		said = " " + words
	}
	owner.frags++
	s.undecided = append(s.undecided, f)
	s.saved = append(s.saved, savedTurn{frag: f})
	var continues uint64
	if owner.prev != nil {
		continues = owner.prev.id
	}
	s.emit(&voice.TalkEvent{Kind: voice.Said, Text: said, Speech: owner.id, Fragment: f.key, At: at, Continues: continues})
	s.decideAllLocked()
}

// possibleOwnersLocked is every reply the words that come now may belong
// to: the reply that takes words now (the session's last), and each reply
// before it back to textFloor. ConversationText names no reply, and an
// earlier reply's words can trail into a later reply's audio, or follow a
// call's answer while that reply is under way. Words keep the replies'
// order, and none is due of a reply before the room's last turn, or of one
// sealed before a call's answer, whose words come with its audio (Deepgram
// sends a sentence's words within 24 ms of its first audio, agent.go's
// textSettle). s.mu is held.
func (s *session) possibleOwnersLocked() []*speech {
	last := len(s.speeches) - 1
	if deliveryFault == "provisional_owner" {
		return slices.Clone(s.speeches[last:])
	}
	return slices.Clone(s.speeches[min(s.textFloor, last):])
}

// Saved is the conversation so far: the seed's turns, then what Deepgram
// heard the room say, a turn for each run of the room's words, the agent's
// confirmed words, a turn for each run of one reply's consecutive confirmed
// fragments, and a note (noteRole) of each update the session could not send
// (Context). Words not confirmed heard, held or unknown or still to be
// decided, are never in it (K1, D10): a held reply reaches the next session
// through the meeting's record (voice.Seed.Held).
func (s *session) Saved() []voice.SeedTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]voice.SeedTurn, 0, len(s.saved))
	for i := range s.saved[:s.seedTurns] {
		out = append(out, s.saved[i].SeedTurn)
	}
	var run *speech // the reply whose confirmed words the last turn holds
	room := false   // the last turn holds the room's words
	for _, t := range s.saved[s.seedTurns:] {
		if f := t.frag; f != nil {
			if f.outcome != voice.OutcomeConfirmed && (deliveryFault != "saved_undecided" || f.outcome == voice.OutcomeUnknown) && !(deliveryFault == "saved_unknown" && unknownAtDevice(f)) {
				run = nil
				continue
			}
			if run == f.owner {
				out[len(out)-1].Text += " " + f.words
				continue
			}
			out = append(out, voice.SeedTurn{Role: "assistant", Text: f.words, At: f.at})
			run, room = f.owner, false
			continue
		}
		run = nil
		if t.Role == "user" && room {
			out[len(out)-1].Text += " " + t.Text
			continue
		}
		out = append(out, t.SeedTurn)
		room = t.Role == "user"
	}
	return out
}

// savedTurn is an entry of the saved conversation: a seed's turn, the room's
// words or a note, or a fragment of the agent's words, which Saved gives
// once it is confirmed.
type savedTurn struct {
	voice.SeedTurn
	frag *fragment
}

// unknownAtDevice is a reviewer's saved_unknown fault (round 4, saved_unknown_fault.go):
// unknown words whose every possible owner's last received sample reached a
// returned device write.
func unknownAtDevice(f *fragment) bool {
	if f.outcome != voice.OutcomeUnknown || len(f.owners) == 0 {
		return false
	}
	for _, sp := range f.owners {
		total := int64(sp.received / 2)
		if !sp.sealed || total == 0 || sp.pb == nil {
			return false
		}
		if _, _, ok := sp.pb.SampleTaken(total - 1); !ok {
			return false
		}
	}
	return true
}
