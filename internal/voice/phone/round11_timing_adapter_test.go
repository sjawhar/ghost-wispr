package phone

// The round 11 timing tests' adapter (round11_timing_test.go) for this
// round's call: the heard check of a prompt clip takes the capture
// allowance A and holes in the microphone frames (heardOver); the judge of
// an answer times it by the route's readings and takes speech in the
// allowance (judgeAnswer); a clip heard as its call ends marks nothing
// (Functions.clipHeard's check); the answers queued for a proposal are
// judged by one drain, in order (Functions.clipHeard, Call.drainAnswers);
// and the page's audio route, its generation and the drop of a proposal
// timed by another are one step (Call.Route, Call.RouteChanging).

// r11Over is why the microphone m shows that Sami may have spoken over a
// prompt clip audible from from to e, on route, in at-once mode (atOnce)
// or confirm mode, or "".
func r11Over(m *micSpeech, from pageTime, e pageEnd, route pageRoute, atOnce bool) string {
	return heardOver(m, from, e, thresholdOf(route, echoFound{}).a, atOnce)
}

// r11Verdict is the verdict on words as Sami's answer to timingPrompt,
// whose audible end is e, on route, with no echo, m the microphone.
func r11Verdict(m *micSpeech, e pageEnd, words []pageWord, route pageRoute) answerKind {
	p := &heldProposal{said: timingPrompt, heard: true, prompt: 1, end: e, route: route, routed: true}
	return judgeAnswer(m, p, utterance{words: words}, echoFound{}, true).kind
}

// r11ClipHeard takes the prompt clip of kind of proposal id of conversation
// conv as heard to its end, with audible end e, while live reports its call
// up, and returns the prompt's number (Functions.clipHeard).
func r11ClipHeard(f *Functions, conv, id, kind string, e pageEnd, live func() bool) int {
	prompt, _ := f.clipHeard(conv, id, kind, e, func() string {
		if live != nil && !live() {
			return "the call ended"
		}
		return ""
	})
	return prompt
}

// r11HeardFirst takes the first prompt clip of proposal id as heard to its
// end, with audible end e, and returns the two steps of the hand-over of
// what was held for it: it starts, then it goes on. Here the mark starts
// the one drain of the proposal's answers when answers wait, and that
// drain judges each of them once, in order (Call.drainAnswers).
func r11HeardFirst(c *Call, id string, e pageEnd) (start, resume func()) {
	_, mark := c.cfg.Functions.clipHeard(c.fc.key, id, clipProposal, e, r12Live(c))
	return func() {}, func() {
		if mark.drain {
			c.drainAnswers(id)
		}
	}
}

// r11AgainHeard takes the line that asks again about proposal id as heard
// to its end, with audible end e, and returns once its hand-over of what
// was held is done: here that is in the clip's own step, under the lock
// that marks it heard, which starts the drain of the answers queued for
// it (Call.clipHeard).
func r11AgainHeard(c *Call, id string, e pageEnd) {
	c.clipHeard(id, clipAgain, e)
}

// r11Changing has the page of call c say that its audio route is changing
// (Call.RouteChanging).
func r11Changing(c *Call) { c.RouteChanging() }

// r11RouteRace has the page of call c report the audio route r, and runs
// during while the call takes it: here the route, its generation and the
// drop of a proposal timed by another route are one step (Call.Route).
func r11RouteRace(c *Call, r *routeReport, during func()) {
	c.Route(r)
	during()
}
