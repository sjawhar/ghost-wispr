package contracts

import "regexp"

type StepAnswersFault int

const (
	StepAnswersHold StepAnswersFault = iota
	StepAnswersTooMany
	StepAnswerModelForm
	StepAnswerNoCall
	StepAnswerModelTwice
)

var stepAgentText = regexp.MustCompile(StepAgentTextPattern)

func StepAgentTextHolds(text string) bool {
	return stepAgentText.MatchString(text)
}

func CheckStepAnswers[E any](answers []E, pair func(E) (model string, calls int64)) (StepAnswersFault, int) {
	if len(answers) > StepAnswersMax {
		return StepAnswersTooMany, -1
	}
	for i, answer := range answers {
		model, calls := pair(answer)
		switch {
		case !StepAgentTextHolds(model):
			return StepAnswerModelForm, i
		case calls < 1:
			return StepAnswerNoCall, i
		}
		for _, earlier := range answers[:i] {
			if named, _ := pair(earlier); named == model {
				return StepAnswerModelTwice, i
			}
		}
	}
	return StepAnswersHold, -1
}
