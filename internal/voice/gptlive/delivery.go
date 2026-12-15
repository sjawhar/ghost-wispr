package gptlive

import (
	"slices"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

func (s *session) decideDeliveryLocked() {
	cutoff := max(int64(0), s.seg.n-deliveryHistory)
	for f := range s.pendingDelivery {
		if f.start < cutoff {
			s.decideFragmentLocked(f, voice.OutcomeUnknown)
			continue
		}
		if s.seg.n < f.end {
			continue
		}
		// A skipped delta may still become a later speech's pre-roll.
		// Do not decide until it is submitted or falls out of that buffer.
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
			switch {
			case !gone:
				waiting = true
				s.watchSettlementLocked(n.pb, n.count)
			case s.cutCause[n.pb] == deliveryPlainHeld:
				held = true
			default:
				unknown = true
			}
		}
		if waiting {
			continue
		}
		// A settlement waiter can wake before Output dispatches its start
		// callback. Publish the actual owner before its delivery decision.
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
