package phone

import "slices"

// The round 11 timing tests' adapter (round11_timing_test.go) for the code
// before round 11: its heard check looks for speech and pauses up to E.hi
// alone; its judge of an answer is judgeYes, with the threshold of the
// route; its clip marks its proposal heard whether its call is up or not;
// its first prompt's hand-over of what was held takes the list out, and
// puts it back when the program is asking again (Call.judgeHeld); it has
// no word of the page's that the route is changing; and it takes a route in
// two steps, the route and then its generation (Call.setRoute, then
// Functions.routeMoved).

// r11Over is why the microphone m shows that Sami may have spoken over a
// prompt clip audible from from to e, or "": a pause over micGap before
// E.hi, or speech before it, in either mode.
func r11Over(m *micSpeech, from pageTime, e pageEnd, _ pageRoute, _ bool) string {
	if gap := m.gapIn(from, e.hi); gap != "" {
		return "the program cannot tell that Sami did not speak over it: " + gap
	}
	if m.speechIn(from, e.hi) > 0 {
		return "Sami spoke over it"
	}
	return ""
}

// r11Verdict is the verdict on words as Sami's answer to timingPrompt,
// whose audible end is e, on route, with no echo, m the microphone
// (judgeYes).
func r11Verdict(m *micSpeech, e pageEnd, words []pageWord, route pageRoute) answerKind {
	return judgeYes(m, e, utterance{words: words}, thresholdOf(route, echoFound{}), nil, timingPrompt).kind
}

// r11ClipHeard takes the prompt clip of kind of proposal id of conversation
// conv as heard to its end, with audible end e, and returns the prompt's
// number: this code does not look at the call.
func r11ClipHeard(f *Functions, conv, id, kind string, e pageEnd, _ func() bool) int {
	return f.clipHeard(conv, id, kind, e)
}

// r11HeardFirst takes the first prompt clip of proposal id as heard to its
// end, with audible end e, and returns the two steps of Call.judgeHeld's
// hand-over of what was held: start takes the held utterances out and
// reads whether the program asks again, and judges them when it does not;
// resume puts them back when it did.
func r11HeardFirst(c *Call, id string, e pageEnd) (start, resume func()) {
	c.cfg.Functions.clipHeard(c.fc.key, id, clipProposal, e)
	var held []heldUtterance
	asking := false
	start = func() {
		c.mu.Lock()
		held = c.utters
		c.utters = nil
		c.mu.Unlock()
		p, ok := c.cfg.Functions.proposalOf(c.fc.key)
		asking = ok && p.id == id && p.asking
		if asking {
			return
		}
		for _, h := range held {
			if h.act != id {
				continue
			}
			p, ok := c.cfg.Functions.proposalOf(c.fc.key)
			if !ok || p.id != id {
				return
			}
			c.judge(&p, h.u)
		}
	}
	resume = func() {
		if !asking {
			return
		}
		c.mu.Lock()
		c.utters = slices.Concat(held, c.utters)
		c.mu.Unlock()
	}
	return start, resume
}

// r11AgainHeard takes the line that asks again about proposal id as heard
// to its end, with audible end e, and returns once its hand-over of what
// was held is done: Call.clipHeard, with the judgeHeld it starts in a
// goroutine run to its end before it returns.
func r11AgainHeard(c *Call, id string, e pageEnd) {
	prompt := c.cfg.Functions.clipHeard(c.fc.key, id, clipAgain, e)
	c.sendQueue()
	if prompt == 0 {
		return
	}
	c.armAnswer(id, prompt)
	c.judgeHeld(id)
}

// r11Changing has the page of call c say that its audio route is changing:
// this code has no such word, and takes none.
func r11Changing(*Call) {}

// r11RouteRace has the page of call c report the audio route r, and runs
// during between the two steps this code takes it in: the route published
// under the call's lock (Call.setRoute), then its generation under the
// functions' lock (Functions.routeMoved).
func r11RouteRace(c *Call, r *routeReport, during func()) {
	next := routeOf(r)
	c.mu.Lock()
	changed := !c.routed || !c.route.same(&next)
	if changed {
		c.routeGen++
	}
	c.route, c.routed = next, true
	gen := c.routeGen
	c.mu.Unlock()
	during()
	if changed {
		if line := c.cfg.Functions.routeMoved(c.fc.key, gen, next.live); line != "" {
			c.sendQueue()
			go c.tell(line)
		}
	}
}
