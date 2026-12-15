package gptlive

import (
	"os"
	"slices"
	"sync"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

var arrivalHolds sync.Map

// The checked-in overlay selects one faulty decision rule per test run.
func (s *session) decideDeliveryLocked() {
	fault := os.Getenv("GPTLIVE_DELIVERY_FAULT")
	cutoff := max(int64(0), s.seg.n-deliveryHistory)
	for f := range s.pendingDelivery {
		arrivedHeld := false
		if fault == "arrival_hold" {
			value, _ := arrivalHolds.LoadOrStore(f, s.holdAudio)
			arrivedHeld = value.(bool)
		}
		if f.start < cutoff {
			s.decideFragmentLocked(f, voice.OutcomeUnknown)
			continue
		}
		if s.seg.n < f.end {
			if fault == "speech_end" && s.lastSpeech != nil && s.lastSpeech.ended {
				s.decideFragmentLocked(f, voice.OutcomeConfirmed)
			}
			continue
		}
		if slices.ContainsFunc(s.recent, func(d recentDelta) bool {
			return d.start < f.end && d.start+int64(len(d.pcm)/2) > f.start
		}) {
			continue
		}
		var loud, held, unknown, ambiguous bool
		var owner uint64
		type need struct {
			pb    *audio.Playback
			count int64
		}
		var local [4]need
		needs := local[:0]
		for i := range s.dispositions {
			span := &s.dispositions[i]
			if span.end <= f.start || span.start >= f.end {
				continue
			}
			loud = loud || span.loud
			if span.loud && span.speech != 0 {
				if owner == 0 {
					owner = span.speech
				} else if owner != span.speech {
					ambiguous = true
				}
			}
			switch span.kind {
			case deliverySkipped:
				if fault == "skipped_dropped" {
					unknown = true
				}
			case deliveryPlainHeld:
				held = true
			case deliveryActHeld, deliveryDropped:
				unknown = true
			case deliverySubmitted:
				count := span.first + min(span.end, f.end) - span.start
				j := slices.IndexFunc(needs, func(n need) bool { return n.pb == span.playback })
				if j < 0 {
					needs = append(needs, need{pb: span.playback, count: count})
				} else {
					needs[j].count = max(needs[j].count, count)
				}
			}
		}
		waiting := false
		for _, n := range needs {
			settled, gone := n.pb.Settled()
			if settled >= n.count {
				continue
			}
			if !gone {
				waiting = true
				s.watchSettlementLocked(n.pb, n.count)
			} else if s.cutCause[n.pb] == deliveryPlainHeld {
				held = true
			} else {
				unknown = true
			}
		}
		if waiting {
			continue
		}
		if owner != 0 && !ambiguous {
			if speech := s.speeches[owner]; speech != nil {
				s.startIfTakenLocked(speech)
			}
		}
		f.ambiguous = ambiguous
		if !ambiguous {
			f.finalSpeech = owner
		}
		switch {
		case unknown || !loud || ambiguous:
			s.decideFragmentLocked(f, voice.OutcomeUnknown)
		case fault == "all_unknown":
			s.decideFragmentLocked(f, voice.OutcomeUnknown)
		case fault == "arrival_hold":
			if arrivedHeld {
				s.decideFragmentLocked(f, voice.OutcomeHeld)
			} else {
				s.decideFragmentLocked(f, voice.OutcomeConfirmed)
			}
		case held && fault == "partial_confirm" && len(needs) != 0:
			s.decideFragmentLocked(f, voice.OutcomeConfirmed)
		case held:
			s.decideFragmentLocked(f, voice.OutcomeHeld)
		default:
			s.decideFragmentLocked(f, voice.OutcomeConfirmed)
		}
	}
	old := 0
	for old < len(s.dispositions) && s.dispositions[old].end <= cutoff {
		old++
	}
	if old > 0 {
		n := copy(s.dispositions, s.dispositions[old:])
		clear(s.dispositions[n:])
		s.dispositions = s.dispositions[:n]
	}
}
