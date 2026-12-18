package main

import (
	"fmt"
	"time"
)

// wayFrames is how -product sends the room's audio, and -input-buffer its other exchanges: 20 ms
// at a time (feed).
const wayFrames = "20 ms"

// timelineFeedDuration is how long each frame feed sends without the tap is: 20 ms.
const timelineFeedDuration = time.Second * timelineFeedFrame / timelineQuestionRate

// timelineBufferWay is the way -input-buffer sends exchange's room audio, in buffers of bufferMS
// ms through the tap or in 20 ms frames, by exchange in pairs from the run's first: buffers,
// buffers, frames, frames, and on. Pairs, not turns, so that each way has exchanges after one of
// its own way and after one of the other: the report's pacing after each way shows whether one
// exchange's way changes the next one's pacing (reportTimelineWays).
func timelineBufferWay(bufferMS, exchange int) string {
	if exchange/2%2 == 0 {
		return fmt.Sprintf("%d ms", bufferMS)
	}
	return wayFrames
}

// beginExchange gives -input-buffer's next exchange, at its wake or at the session's open, its
// number in the run and its way (timelineBufferWay). A buffered exchange's room audio goes through
// the session's tap: the tap opens with no replay, as no wake word is replayed here, and a
// forwarder gives its frames to the session's input, as the loop's gives the tap's stream to its
// talk, until the exchange ends (endExchange closes the stream). Without -input-buffer it does
// nothing.
func (p *timelinePlay) beginExchange() {
	if p.o.inputBuffer == 0 {
		return
	}
	p.exchangeNo = p.run.exchanges
	p.run.exchanges++
	p.way = timelineBufferWay(int(p.o.inputBuffer/time.Millisecond), p.exchangeNo)
	buffered := p.way != wayFrames
	p.tapped.Store(buffered)
	if !buffered {
		return
	}
	stream := p.tap.Open(0)
	p.forward.Go(func() {
		for f := range stream {
			select {
			case p.in <- f:
			case <-p.stop:
				return
			}
		}
	})
}

// ways is the ways a run's questions reached GPT-Live, in the report's order: -burst's
// (timelineWays), -input-buffer's (timelineBufferWay), or none. tr is the run's first session's,
// which holds product.json.
func (tr *timelineTrace) ways() []string {
	switch {
	case tr.burst:
		return timelineWays[:]
	case tr.inputBufferMS > 0:
		return []string{timelineBufferWay(tr.inputBufferMS, 0), wayFrames}
	}
	return nil
}

// timelineExchange is an -input-buffer exchange: its way, and the session it was in, by its index
// in the run's sessions.
type timelineExchange struct {
	way     string
	session int
}

// timelineExchanges is each -input-buffer exchange, by its number in the run, over every question
// the sessions asked, answered or not.
func timelineExchanges(sessions []*timelineSessionResult) map[int]timelineExchange {
	exchanges := map[int]timelineExchange{}
	for k, s := range sessions {
		for _, q := range s.tr.questions {
			if q.exchange >= 0 {
				exchanges[q.exchange] = timelineExchange{way: q.way, session: k}
			}
		}
	}
	return exchanges
}

// checkBufferWays checks an -input-buffer run's questions.jsonl files (checkTimelineWays) against
// the exchanges the live run makes: the questions, in order over the sessions, are in exchanges
// numbered from 0, one after another; a question opens the next exchange, but a back question
// (by its clip's name, as the live run reads it: a back question recorded as barge stays one)
// stays in the exchange of the question before it, unless it is its session's first, as each
// session's open begins an exchange; and each question's way is its exchange's
// (timelineBufferWay). A back question moved to another exchange would count its answer after a
// way it did not follow (Sol's review of PR #301, round 1).
func checkBufferWays(trs []*timelineTrace) error {
	last := -1
	for k, tr := range trs {
		for j, q := range tr.questions {
			kind, err := timelineKindOf(q.name)
			if err != nil {
				return keptErrorf("%s line %d of session %d: %v", timelineQuestionsFile, j+1, k+1, err)
			}
			if q.exchange < 0 {
				return keptErrorf("%s line %d of session %d: %s has no exchange; an -input-buffer run numbers each question's", timelineQuestionsFile, j+1, k+1, q.name)
			}
			want, why := last+1, "opens the next exchange"
			if kind == kindBack && j > 0 {
				want, why = last, "stays in the exchange of the question before it"
			}
			if q.exchange != want {
				return keptErrorf("%s line %d of session %d: %s in exchange %d after exchange %d; in an -input-buffer run it %s (%d)", timelineQuestionsFile, j+1, k+1, q.name, q.exchange, last, why, want)
			}
			if way := timelineBufferWay(trs[0].inputBufferMS, q.exchange); q.way != way {
				return keptErrorf("%s line %d of session %d: way %q; an -input-buffer run sends exchange %d's room audio in %s", timelineQuestionsFile, j+1, k+1, q.way, q.exchange, way)
			}
			last = q.exchange
		}
	}
	return nil
}
