package contracts

func StepPlaceHolds(kind string, place int) bool {
	switch kind {
	case StepKindStep:
		return place >= 1
	case StepKindRetro, StepKindMerge:
		return place == 0
	}
	return false
}
