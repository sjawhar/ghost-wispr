package contracts

import (
	"strings"
	"unicode/utf8"
)

type PlanRatingFault int

const (
	PlanRatingHolds PlanRatingFault = iota
	PlanRatingOffScale
	PlanReasonBlank
	PlanReasonLong
)

func CheckPlanRating(rating int, reason string) PlanRatingFault {
	switch {
	case rating < PlanRatingLeast || rating > PlanRatingMost:
		return PlanRatingOffScale
	case strings.TrimSpace(reason) == "":
		return PlanReasonBlank
	case utf8.RuneCountInString(reason) > PlanReasonMax:
		return PlanReasonLong
	}
	return PlanRatingHolds
}
