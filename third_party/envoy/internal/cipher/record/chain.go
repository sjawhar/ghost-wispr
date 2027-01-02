package record

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

var ErrChainBroken = errors.New("credential request chain does not verify")

var ErrNotApprover = errors.New("only the record's approver may decide it")

type TerminalEvent struct {
	Event string
	Login string
	Actor string
}

var terminalEventNames = []string{"approved", "denied", "expired", "cancelled"}

func TerminalEventNames() []string {
	return slices.Clone(terminalEventNames)
}

type ChainVerifier struct {
	Kind string

	Audience     string
	EdgeAudience string
	Skew         time.Duration

	FetchRecord func(ctx context.Context, recordID string) (body string, createdAt time.Time, found bool, err error)

	FetchDecisions func(ctx context.Context, recordID string) ([]TerminalEvent, error)

	JudgeSeconds func(secret string) (uint32, bool)

	Decided func(ctx context.Context, recordID string) (func(secret string) bool, error)

	Groups Groups
}

func (c *ChainVerifier) Verify(ctx context.Context, recordID string) (Body, error) {
	canonical, createdAt, found, err := c.FetchRecord(ctx, recordID)
	if err != nil {
		return Body{}, err
	}
	if !found {
		return Body{}, fmt.Errorf("%w: no such record", ErrChainBroken)
	}
	body, err := VerifyBodyReproducesID(canonical, recordID)
	if err != nil {
		if errors.Is(err, ErrBodyIDMismatch) {
			return Body{}, fmt.Errorf("%w: stored body does not reproduce its own id", ErrChainBroken)
		}
		return Body{}, fmt.Errorf("%w: stored body does not parse: %s", ErrChainBroken, err)
	}
	obj, err := VerifyStoredRequestObject(body.Request, c.Audience, c.EdgeAudience, c.Skew, createdAt)
	if err != nil {
		return Body{}, fmt.Errorf("%w: request object: %s", ErrChainBroken, err)
	}
	decisions, err := c.FetchDecisions(ctx, recordID)
	if err != nil {
		return Body{}, err
	}
	switch {
	case len(decisions) == 0:
		return Body{}, fmt.Errorf("%w: no approved event", ErrChainBroken)
	case len(decisions) > 1:
		return Body{}, fmt.Errorf("%w: %d terminal decision events, want exactly one", ErrChainBroken, len(decisions))
	case decisions[0].Event != "approved":
		return Body{}, fmt.Errorf("%w: no approved event (decided %s)", ErrChainBroken, decisions[0].Event)
	}
	if modelID, judged := JudgeLogin(decisions[0].Actor); judged {
		var decided func(string) bool
		if c.Decided != nil {
			if decided, err = c.Decided(ctx, recordID); err != nil {
				return Body{}, err
			}
		}
		if err := MayJudge(body, obj, c.JudgeSeconds, decided); err != nil {
			return Body{}, fmt.Errorf("%w: approved by the model judge %q, which its keys' judge tags do not admit: %w", ErrChainBroken, modelID, err)
		}
	} else if err := CheckDecider(c.Kind, body.Approver, obj.Service(), decisions[0].Login, c.Groups); err != nil {
		var lapsed ApproverNotAdmittedError
		if errors.As(err, &lapsed) {
			if !lapsed.Fresh {
				return Body{}, lapsed
			}
			return Body{}, fmt.Errorf("%w: %w", ErrChainBroken, lapsed)
		}
		return Body{}, fmt.Errorf("%w: approved by %q, whom the record's rule does not admit (approver %q)", ErrChainBroken, decisions[0].Login, body.Approver)
	}
	return body, nil
}
