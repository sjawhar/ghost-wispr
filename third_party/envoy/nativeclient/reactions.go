package nativeclient

import (
	"errors"
	"time"

	"github.com/sjawhar/envoy/listenerwire/native"
)

type verdict struct {
	result string
	wait   time.Duration
}

func waitOf(retryAfterMs uint64) verdict {
	return verdict{result: native.RoleEndResultUnavailable, wait: time.Duration(min(retryAfterMs, maxWaitMs)) * time.Millisecond}
}

const maxWaitMs = 24 * 60 * 60 * 1000

func namedWait(wait time.Duration, spread func(time.Duration) time.Duration) time.Duration {
	return min(maxWaitMs*time.Millisecond, max(time.Second, wait, spread(wait)))
}

var errPageStands = errors.New("nativeclient: a page says that more follows and goes no further")

func afterCatchup(raw []byte, after uint64) (verdict, native.RoleCatchupAnswer, error) {
	a, err := native.DecodeRoleCatchupAnswer(raw)
	switch {
	case err != nil:
		return verdict{}, a, err
	case a.More && a.Next <= after:
		return verdict{}, a, errPageStands
	case a.Result == native.RoleCatchupResultUnavailable:
		return waitOf(a.RetryAfterMs), a, nil
	}
	return verdict{result: a.Result}, a, nil
}

func afterEnd(raw []byte) (verdict, error) {
	a, err := native.DecodeRoleEndAnswer(raw)
	switch {
	case err != nil:
		return verdict{}, err
	case a.Result == native.RoleEndResultUnavailable:
		return waitOf(a.RetryAfterMs), nil
	}
	return verdict{result: a.Result}, nil
}
