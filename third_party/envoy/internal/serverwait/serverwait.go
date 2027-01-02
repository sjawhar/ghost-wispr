package serverwait

import (
	"errors"
	"net/http"
	"strconv"
	"time"
)

const MaxWait = time.Hour

const maxWaitSeconds = int64(MaxWait / time.Second)

func Read(header http.Header, now time.Time) (wait time.Duration, named bool) {
	retryAfter := header.Get("Retry-After")
	if seconds, err := strconv.ParseInt(retryAfter, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(min(max(seconds, 0), maxWaitSeconds)) * time.Second, true
	}
	if at, err := http.ParseTime(retryAfter); err == nil {
		return bounded(at.Sub(now)), true
	}
	if header.Get("X-RateLimit-Remaining") != "0" {
		return 0, false
	}
	reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	return bounded(time.Unix(min(reset, now.Unix()+maxWaitSeconds+1), 0).Sub(now)), true
}

func bounded(wait time.Duration) time.Duration {
	return min(max(wait, 0), MaxWait)
}

type Waited struct {
	Err  error
	Wait time.Duration
}

func (w *Waited) Error() string { return w.Err.Error() }

func (w *Waited) Unwrap() error { return w.Err }

func WaitIn(err error) (time.Duration, bool) {
	var waited *Waited
	if !errors.As(err, &waited) {
		return 0, false
	}
	return waited.Wait, true
}
