package cipherclient

import (
	"encoding/json"
	"fmt"
	"time"
)

const GrantRequiresLifetimeCode = "GRANT_REQUIRES_LIFETIME"

type LifetimeBoundError struct {
	MaxLifetimeSeconds int
}

func (e *LifetimeBoundError) Error() string {
	return fmt.Sprintf("the broker grants this request at most %d seconds (%s)", e.MaxLifetimeSeconds, GrantRequiresLifetimeCode)
}

func LifetimeBound(body []byte) *LifetimeBoundError {
	var refusal struct {
		Code               string `json:"code"`
		MaxLifetimeSeconds *int   `json:"max_lifetime_seconds"`
	}
	if json.Unmarshal(body, &refusal) != nil || refusal.Code != GrantRequiresLifetimeCode ||
		refusal.MaxLifetimeSeconds == nil || *refusal.MaxLifetimeSeconds < 1 {
		return nil
	}
	return &LifetimeBoundError{MaxLifetimeSeconds: *refusal.MaxLifetimeSeconds}
}

const GrantNeverEndsCode = "GRANT_NEVER_ENDS"

type GrantNeverEndsError struct{}

func (*GrantNeverEndsError) Error() string {
	return "the replaced grant lasts until its session ends and needs no successor (" + GrantNeverEndsCode + ")"
}

func GrantNeverEnds(body []byte) *GrantNeverEndsError {
	var refusal struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(body, &refusal) != nil || refusal.Code != GrantNeverEndsCode {
		return nil
	}
	return &GrantNeverEndsError{}
}

const SuccessorNotLaterCode = "SUCCESSOR_NOT_LATER"

type SuccessorNotLaterError struct {
	ReplacedExpiresAt time.Time
}

func (e *SuccessorNotLaterError) Error() string {
	return fmt.Sprintf("a successor would not end later than the replaced grant, which ends at %s (%s)", e.ReplacedExpiresAt.Format(time.RFC3339Nano), SuccessorNotLaterCode)
}

func SuccessorNotLater(body []byte) *SuccessorNotLaterError {
	var refusal struct {
		Code              string     `json:"code"`
		ReplacedExpiresAt *time.Time `json:"replaced_expires_at"`
	}
	if json.Unmarshal(body, &refusal) != nil || refusal.Code != SuccessorNotLaterCode ||
		refusal.ReplacedExpiresAt == nil || refusal.ReplacedExpiresAt.IsZero() {
		return nil
	}
	return &SuccessorNotLaterError{ReplacedExpiresAt: *refusal.ReplacedExpiresAt}
}
