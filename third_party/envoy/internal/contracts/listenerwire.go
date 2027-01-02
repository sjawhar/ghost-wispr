package contracts

import "github.com/sjawhar/envoy/listenerwire"

type ExpectsReply = listenerwire.ExpectsReply

const (
	ExpectsReplyUnset    = listenerwire.ExpectsReplyUnset
	ExpectsReplyNone     = listenerwire.ExpectsReplyNone
	ExpectsReplyOptional = listenerwire.ExpectsReplyOptional
	ExpectsReplyRequired = listenerwire.ExpectsReplyRequired
)
