package voice

import "github.com/sjawhar/ghost-wispr/internal/storage"

func deliveryStatus(outcome Outcome) string {
	switch outcome {
	case OutcomeConfirmed:
		return ""
	case OutcomeHeld:
		return storage.VoiceDeliveryHeld
	case OutcomeUnknown:
		return storage.VoiceDeliveryUnknown
	default:
		return storage.VoiceDeliveryPending
	}
}
