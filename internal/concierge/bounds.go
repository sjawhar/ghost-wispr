package concierge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// boundedRecords bounds each Dispatch read by bound, each keyword search by
// keywordBound and each full search by searchBound: a Dispatch that takes
// the connection and never answers must not spend the turn. A read past its
// bound is Dispatch out of reach (dispatch.ErrUnreachable); a search past
// its own is slow, not out of reach (errSearchSlow). An answer Dispatch
// refused is its refusal, bound or no.
type boundedRecords struct {
	inner        Records
	bound        time.Duration
	keywordBound time.Duration
	searchBound  time.Duration
}

// errSearchSlow is a search that found nothing within its bound.
var errSearchSlow = errors.New("concierge: the search found nothing in its time")

func (b boundedRecords) within(ctx context.Context, read func(context.Context) error) error {
	return boundCall(ctx, b.bound, dispatch.ErrUnreachable, read)
}

// boundCall runs call within bound; a call the bound ended, and not its
// caller, returns past. A refusal Dispatch sent (dispatch.APIError, its
// status seen before the bound, its body maybe not) stays as it is: an
// explicit no is never a slow search (Sol's review of #194, R1).
func boundCall(ctx context.Context, bound time.Duration, past error, call func(context.Context) error) error {
	callCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	err := call(callCtx)
	var refused *dispatch.APIError
	if err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) && !errors.As(err, &refused) {
		return fmt.Errorf("%w: no answer in %v", past, bound)
	}
	return err
}

func (b boundedRecords) Search(ctx context.Context, query string, limit int) (hits []dispatch.SearchHit, err error) {
	err = boundCall(ctx, b.searchBound, errSearchSlow, func(ctx context.Context) error {
		hits, err = b.inner.Search(ctx, query, limit)
		return err
	})
	return hits, err
}

func (b boundedRecords) SearchKeywords(ctx context.Context, query string, limit int) (hits []dispatch.SearchHit, err error) {
	err = boundCall(ctx, b.keywordBound, errSearchSlow, func(ctx context.Context) error {
		hits, err = b.inner.SearchKeywords(ctx, query, limit)
		return err
	})
	return hits, err
}

func (b boundedRecords) Issue(ctx context.Context, key string) (issue *dispatch.Issue, err error) {
	err = b.within(ctx, func(ctx context.Context) error {
		issue, err = b.inner.Issue(ctx, key)
		return err
	})
	return issue, err
}

func (b boundedRecords) Events(ctx context.Context, key string, before int64, limit int) (events []dispatch.Event, err error) {
	err = b.within(ctx, func(ctx context.Context) error {
		events, err = b.inner.Events(ctx, key, before, limit)
		return err
	})
	return events, err
}

func (b boundedRecords) RoleHolders(ctx context.Context, key string) (holders []dispatch.RoleHolder, err error) {
	err = b.within(ctx, func(ctx context.Context) error {
		holders, err = b.inner.RoleHolders(ctx, key)
		return err
	})
	return holders, err
}

func (b boundedRecords) DocumentText(ctx context.Context, key, slug string) (text string, err error) {
	err = b.within(ctx, func(ctx context.Context) error {
		text, err = b.inner.DocumentText(ctx, key, slug)
		return err
	})
	return text, err
}

func (b boundedRecords) Projects(ctx context.Context) (keys []string, err error) {
	err = b.within(ctx, func(ctx context.Context) error {
		keys, err = b.inner.Projects(ctx)
		return err
	})
	return keys, err
}

// lookup reads session id's liveness from Envoy, bounded by c.lookupBound.
func (c *Concierge) lookup(ctx context.Context, agents Agents, id string) (envoy.SessionInfo, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, c.lookupBound)
	defer cancel()
	return agents.Lookup(lookupCtx, id)
}
