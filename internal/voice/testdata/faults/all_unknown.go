package voice

import "github.com/sjawhar/ghost-wispr/internal/storage"

func deliveryStatus(outcome Outcome) string {
	if outcome == 0 {
		return storage.VoiceDeliveryPending
	}
	return storage.VoiceDeliveryUnknown
}
