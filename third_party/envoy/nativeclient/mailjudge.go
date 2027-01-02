package nativeclient

import (
	"errors"
	"math"
	"strings"

	"github.com/sjawhar/envoy/internal/contracts"
	"github.com/sjawhar/envoy/listenerwire"
	"github.com/sjawhar/envoy/listenerwire/native"
)

type mailFault struct {
	reason native.SessionRefuseReason
	format float64
	silent bool
	isMode bool
}

func wireFormat(format float64) uint64 {
	if format < 1 || format > native.JSONSequenceMax || format != math.Trunc(format) {
		return 0
	}
	return uint64(format)
}

func mailJudge(session string, capabilities []string) func(native.SessionMailCopy) *mailFault {
	return func(c native.SessionMailCopy) *mailFault {
		refuse := func(kind string, silent bool) *mailFault {
			return &mailFault{reason: native.SessionRefuseReason{DeadLetterReason: native.DeadLetterReason{Kind: kind}}, silent: silent}
		}
		if c.Fault != "" {
			return refuse(native.RefuseKindUnreadable, false)
		}
		if c.Kind != native.SessionMailCopyKindMessage && c.Kind != native.SessionMailCopyKindTooLarge {
			return refuse(native.RefuseKindNewerFormat, false)
		}
		var input *native.AgentInputRefusal
		if _, err := native.ReadOrigin("", c.OriginSubject, c.OriginProject, session); errors.As(err, &input) {
			fault := refuse(native.AgentInputRefused, true)
			fault.reason.Case = input.Case
			return fault
		}
		envelope, err := listenerwire.DecodeEnvelope([]byte(c.Body))
		var newer *listenerwire.UnsupportedEnvelopeFormatError
		if errors.As(err, &newer) {
			fault := refuse(native.RefuseKindNewerFormat, false)
			fault.format, fault.reason.Format = newer.Format, wireFormat(newer.Format)
			return fault
		}
		if err == nil {
			_, _, err = native.DecodeCIReference(c.OriginSubject, c.Body)
		}
		if err != nil {
			return refuse(native.RefuseKindUnreadable, false)
		}
		_, _, dispatch := native.ParseDispatchAgentSubject(c.OriginSubject)
		if (strings.HasPrefix(c.OriginSubject, contracts.AgentTopicPrefix) || dispatch) && !mailModeAllowed(envelope.Payload, capabilities) {
			fault := refuse(native.RefuseKindHostRefused, true)
			fault.isMode = true
			return fault
		}
		return nil
	}
}
