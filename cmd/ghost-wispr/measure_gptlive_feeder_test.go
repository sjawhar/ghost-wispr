package main

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// TestAClipBeginsWithTheFeedersNextStep fails if a clip given as the feed starts plays from the
// feed's first step in one order of the asker and the feeder and from its second in the other: a
// clip begins with the step after the one under way when it is given (feeder), and the first step
// is under way from the instant the feed starts. Each order is forced in a testing/synctest bubble,
// where both come at one instant: the asker's clip waiting before the feed takes its first step,
// and the feed's first step taken before the asker gives the clip. A run whose first question
// began in either step, at random, kept a stream that differed from run to run.
func TestAClipBeginsWithTheFeedersNextStep(t *testing.T) {
	runParallel(t)
	for _, askerFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "the clip given before the feed's first step", false: "the clip given after it"}[askerFirst], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				in := make(chan audio.Frame, 8)
				p := &timelinePlay{o: &timelineOptions{}, in: in, clips: make(chan []int16), clipDone: make(chan struct{}, 1), stop: make(chan struct{})}
				p.feeding.Store(true)
				began := time.Now()
				given := make(chan bool, 1)
				give := func() { given <- p.startClip(slices.Repeat([]int16{1000}, timelineFeedFrame)) }
				if askerFirst {
					go give()
					synctest.Wait()
				}
				feed := p.feeder(nil)
				fed := make(chan struct{})
				go func() {
					defer close(fed)
					feed()
				}()
				if !askerFirst {
					synctest.Wait()
					go give()
				}
				var sound time.Duration = -1
				for step := 0; sound < 0 && step < 4; step++ {
					f := <-in
					if slices.Contains(f.PCM, 1000) {
						sound = time.Since(began)
					}
				}
				p.end("")
				<-fed
				if !<-given {
					t.Fatal("the feed did not take the clip")
				}
				if step := time.Second * timelineFeedFrame / timelineQuestionRate; sound != step {
					t.Fatalf("the clip began %v into the feed, want %v: the step after the first", sound, step)
				}
			})
		})
	}
}
