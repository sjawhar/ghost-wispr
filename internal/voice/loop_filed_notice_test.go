package voice

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// newFiledNoticeRig is a noticeRig whose writer gives each issue its
// project's next key, and whose room said yes to the question: the voice's
// next call for the gate files it as GARDEN-1.
func newFiledNoticeRig(t *testing.T, engine noticeEngine, change func(*noticeRig)) *noticeRig {
	t.Helper()
	s := newNoticeRig(t, engine, func(s *noticeRig) {
		s.writer.made = &atomic.Int32{}
		if change != nil {
			change(s)
		}
	})
	s.hear("Spot on.", true)
	return s
}

// fileAs is the voice's call for title in project, and what its voice was
// told.
func (s *noticeRig) fileAs(id, project, title string) tools.Result {
	s.t.Helper()
	n := len(s.c.answersNow())
	if !s.c.send(fileIssueIn(s.loopRig, id, project, title)) {
		s.t.Fatal("the loop did not take the call")
	}
	eventually(s.t, "the voice's answer", func() bool { return len(s.c.answersNow()) > n })
	return s.c.answersNow()[n].result
}

// heard is what the room heard the loop say or the model was told, once the
// loop's sounds have ended, and how many error sounds played.
func (s *noticeRig) heard() (said, told []string, sounds int) {
	s.t.Helper()
	waitSounds(s.t, s.l)
	return s.log.saidNow(), s.log.instructedNow(), s.count("error_sound")
}

// TestAFilingTheVoiceDidNotConfirmIsSaidByTheLoop fails if, after a filing
// whose result got no word of the voice's, the room does not hear exactly
// "Filed as GARDEN-1." once, also when the room speaks again after it:
// spoken as written on an engine that can, and on GPT-Live told to its model
// to read. No error sound plays, since nothing failed, and the log names the
// key.
func TestAFilingTheVoiceDidNotConfirmIsSaidByTheLoop(t *testing.T) {
	runParallel(t)
	for _, engine := range []noticeEngine{sayEngine, instructEngine} {
		t.Run([]string{"says words as written", "its model is told"}[engine], func(t *testing.T) {
			s := newFiledNoticeRig(t, engine, nil)
			if got := s.file(); got.Status != tools.StatusOK {
				t.Fatalf("the filing: %+v; want it filed", got)
			}
			s.quietNow()
			want, got := []string{"Filed as GARDEN-1."}, s.log.saidNow
			if engine == instructEngine {
				want, got = []string{noticeInstruction("Filed as GARDEN-1.")}, s.log.instructedNow
			}
			eventually(t, "the loop's words", func() bool { return len(got()) > 0 })
			eventually(t, "the set told that they were said", func() bool { return s.said.Load() == 1 })
			s.hear("Thanks.", true)
			s.quietNow()
			eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
			said, told, sounds := s.heard()
			if !slices.Equal(got(), want) || len(said)+len(told) != 1 || sounds != 0 {
				t.Fatalf("said %q, told %q, %d error sounds; want %q once and no sound", said, told, sounds, want)
			}
			if s.logsWith("GARDEN-1 is filed") != 1 || len(s.writer.filed) != 1 {
				t.Errorf("%d log lines that GARDEN-1 is filed, %d filed; want one and one: %q", s.logsWith("GARDEN-1 is filed"), len(s.writer.filed), s.logsNow())
			}
		})
	}
}

// TestTheLoopSaysAFilingOnlyWhereTheVoiceDidNotNameIt fails if the loop says
// that an issue is filed when the voice's words after the result held the
// issue's key, or stays silent when they did not: "Done." does not hold it,
// nor does the project's key alone, which the loop then says once more.
func TestTheLoopSaysAFilingOnlyWhereTheVoiceDidNotNameIt(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		words string // the voice's, after the result
		loop  bool   // the loop says it
	}{
		{"", true},
		{"Done.", true},
		{"Filed as GARDEN-1.", false},
		{"That's garden 1.", false},
		{"It's in the garden project.", true},
	} {
		name := tc.words
		if name == "" {
			name = "the voice said nothing"
		}
		t.Run(name, func(t *testing.T) {
			s := newFiledNoticeRig(t, sayEngine, nil)
			if got := s.file(); got.Status != tools.StatusOK {
				t.Fatalf("the filing: %+v; want it filed", got)
			}
			if tc.words != "" {
				s.c.say(t, tc.words)
			}
			s.quietNow()
			if tc.loop {
				eventually(t, "the loop's words", func() bool { return len(s.log.saidNow()) > 0 })
			}
			s.quietNow()
			eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
			said, told, sounds := s.heard()
			var want []string
			if tc.loop {
				want = []string{"Filed as GARDEN-1."}
			}
			if !slices.Equal(said, want) || len(told) != 0 || sounds != 0 {
				t.Fatalf("said %q, told %q, %d error sounds; want %q and no sound", said, told, sounds, want)
			}
		})
	}
}

// TestTwoFilingsTheVoiceDidNotConfirmAreSaidInOne fails if two issues filed
// in one exchange with no word of the voice's are not said in one sentence,
// in order, or if one whose key the voice said is said again.
func TestTwoFilingsTheVoiceDidNotConfirmAreSaidInOne(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name, words, want string
	}{
		{"the voice said nothing", "", "Filed as GARDEN-1 and KITCHEN-2."},
		{"the voice said the first", "Filed as GARDEN-1.", "Filed as KITCHEN-2."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFiledNoticeRig(t, sayEngine, nil)
			if got := s.file(); got.Status != tools.StatusOK {
				t.Fatalf("the first filing: %+v; want it filed", got)
			}
			if tc.words != "" {
				s.c.say(t, tc.words)
			}
			if got := s.fileAs("k1", "KITCHEN", "The lamp flickers"); got.Status != tools.StatusOK {
				t.Fatalf("the second filing: %+v; want it filed", got)
			}
			s.quietNow()
			eventually(t, "the loop's words", func() bool { return len(s.log.saidNow()) > 0 })
			if said, _, sounds := s.heard(); !slices.Equal(said, []string{tc.want}) || sounds != 0 {
				t.Fatalf("said %q, %d error sounds; want %q and no sound", said, sounds, tc.want)
			}
		})
	}
}

// TestAFilingAndAnUnansweredQuestionAreSaidInOrder fails if, where one issue
// was filed and the voice let the question about another pass in one
// exchange, the room does not hear the filing first and then that only the
// other's key files it, without "Nothing was filed." about the meeting.
func TestAFilingAndAnUnansweredQuestionAreSaidInOrder(t *testing.T) {
	runParallel(t)
	s := newFiledNoticeRig(t, sayEngine, func(s *noticeRig) {
		s.review = func(ctx context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			if q.Chosen == "KITCHEN" {
				return tools.ProjectUnsure, nil
			}
			return yesAfterTheQuestion(ctx, q)
		}
	})
	if got := s.file(); got.Status != tools.StatusOK {
		t.Fatalf("the filing: %+v; want it filed", got)
	}
	if got := s.fileAs("k1", "KITCHEN", "The lamp flickers"); !strings.Contains(got.Output, "Do you mean the KITCHEN project?") {
		t.Fatalf("the lamp: %+v; want its question", got)
	}
	s.quietNow()
	eventually(t, "the loop's words", func() bool { return len(s.log.saidNow()) > 0 })
	want := "Filed as GARDEN-1. The other issue was not filed. If you still want it, say the project's key: KITCHEN."
	if said, _, sounds := s.heard(); !slices.Equal(said, []string{want}) || sounds != 0 {
		t.Fatalf("said %q, %d error sounds; want %q and no sound", said, sounds, want)
	}
}

// TestAnIssueTheVoicePassedOverIsSaidByTheLoop fails if the room does not
// hear once that the lamp's issue was not filed, and that its project's key
// files it, when the voice said only "Filed as GARDEN-1." after both results:
// those words answer nothing about the lamp. The control is the same order
// with the voice's own question about the lamp.
func TestAnIssueTheVoicePassedOverIsSaidByTheLoop(t *testing.T) {
	runParallel(t)
	const notice = "The other issue was not filed. If you still want it, say the project's key: KITCHEN."
	for _, tc := range []struct {
		name, words string
		engine      noticeEngine
		want        []string
		sounds      int
	}{
		{"says words as written", "Filed as GARDEN-1.", sayEngine, []string{notice}, 0},
		{"its model is told", "Filed as GARDEN-1.", instructEngine, []string{noticeInstruction(notice)}, 1},
		{"control: the voice asked about the lamp", "Filed as GARDEN-1. Do you mean the KITCHEN project?", sayEngine, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFiledNoticeRig(t, tc.engine, func(s *noticeRig) {
				s.review = func(ctx context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
					if q.Chosen == "KITCHEN" {
						return tools.ProjectUnsure, nil
					}
					return yesAfterTheQuestion(ctx, q)
				}
			})
			if got := s.file(); got.Status != tools.StatusOK {
				t.Fatalf("the filing: %+v; want it filed", got)
			}
			if got := s.fileAs("k1", "KITCHEN", "The lamp flickers"); !strings.Contains(got.Output, "Do you mean the KITCHEN project?") {
				t.Fatalf("the lamp: %+v; want its question", got)
			}
			s.c.say(t, tc.words)
			s.quietNow()
			if tc.want != nil {
				eventually(t, "the loop's words", func() bool { return len(s.log.saidNow())+len(s.log.instructedNow()) > 0 })
			}
			s.quietNow()
			eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
			said, told, sounds := s.heard()
			if !slices.Equal(append(said, told...), tc.want) || sounds != tc.sounds {
				t.Fatalf("said %q, told %q, %d error sounds; want %q and %d", said, told, sounds, tc.want, tc.sounds)
			}
		})
	}
}

// TestTheVoicesOwnLateWordsOfAFilingAreHeardOnce fails if the loop still says
// that the issue is filed when the voice said "Filed as GARDEN-1." itself
// before the loop's words went out: while the function set was asked, or
// after the engine refused the loop's first try, which it does while its
// agent speaks.
func TestTheVoicesOwnLateWordsOfAFilingAreHeardOnce(t *testing.T) {
	runParallel(t)
	t.Run("while the set was asked", func(t *testing.T) {
		hold := make(chan struct{})
		s := newFiledNoticeRig(t, sayEngine, func(s *noticeRig) { s.askHold = hold })
		if got := s.file(); got.Status != tools.StatusOK {
			t.Fatalf("the filing: %+v; want it filed", got)
		}
		waitSounds(t, s.l)
		moved := make(chan struct{})
		go func() {
			defer close(moved)
			s.quiet()
		}()
		eventually(t, "the question to the function set", func() bool { return s.asked.Load() == 1 })
		s.c.say(t, "Filed as GARDEN-1.")
		s.c.barrier(t)
		close(hold)
		<-moved
		eventually(t, "the log line", func() bool { return s.logsWith("the voice said the keys") == 1 })
		s.noNotice("the voice's own words")
	})
	t.Run("after a refused try", func(t *testing.T) {
		s := newFiledNoticeRig(t, sayEngine, func(s *noticeRig) { s.log.sayErrs = []error{ErrSayRefused} })
		if got := s.file(); got.Status != tools.StatusOK {
			t.Fatalf("the filing: %+v; want it filed", got)
		}
		s.quietNow()
		eventually(t, "the refused try", func() bool { return s.logsWith("tried again at the next quiet") == 1 })
		s.c.say(t, "Filed as GARDEN-1.")
		s.quietNow()
		eventually(t, "the log line", func() bool { return s.logsWith("the voice said the keys") == 1 })
		s.quietNow()
		eventually(t, "the exchange's end", func() bool { return !s.exchangeOpen() })
		if said, _, sounds := s.heard(); len(said) != 1 || sounds != 0 {
			t.Fatalf("said %q, %d error sounds; want only the refused try and no sound", said, sounds)
		}
	})
}

// TestAQuestionAboutAnotherIssueInTheProjectSaysNoFiling fails if the voice's
// question about a second issue in the project of one just filed counts as
// the first one's confirmation, since it names the project: the room then
// never hears that the first was filed.
func TestAQuestionAboutAnotherIssueInTheProjectSaysNoFiling(t *testing.T) {
	runParallel(t)
	s := newFiledNoticeRig(t, sayEngine, func(s *noticeRig) {
		s.review = func(ctx context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			if q.Title == "The lamp flickers" {
				return tools.ProjectUnsure, nil
			}
			return yesAfterTheQuestion(ctx, q)
		}
	})
	if got := s.file(); got.Status != tools.StatusOK {
		t.Fatalf("the filing: %+v; want it filed", got)
	}
	if got := s.fileAs("g2", "GARDEN", "The lamp flickers"); !strings.Contains(got.Output, gardenQuestion) {
		t.Fatalf("the lamp: %+v; want its question", got)
	}
	s.c.say(t, gardenQuestion)
	s.quietNow()
	eventually(t, "the loop's words", func() bool { return len(s.log.saidNow()) > 0 })
	if said, _, sounds := s.heard(); !slices.Equal(said, []string{"Filed as GARDEN-1."}) || sounds != 0 {
		t.Fatalf("said %q, %d error sounds; want %q and no sound", said, sounds, "Filed as GARDEN-1.")
	}
}

// TestAFilingIsSaidAfterASpeechThatBeganAtTheQuietEnd fails if a speech of
// the voice that begins while the function set is asked at the quiet end,
// and then says "Done.", loses the filing for good: the loop says it at the
// next quiet end. So it does after a speech with no words, which leaves the
// room's line the meeting's last one, as it was at the ask.
func TestAFilingIsSaidAfterASpeechThatBeganAtTheQuietEnd(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name, room, said string
	}{
		{"the voice says Done.", "", "Done."},
		{"a speech with no words after the room's", "Thanks.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			hold := make(chan struct{})
			s := newFiledNoticeRig(t, sayEngine, func(s *noticeRig) { s.askHold = hold })
			if got := s.file(); got.Status != tools.StatusOK {
				t.Fatalf("the filing: %+v; want it filed", got)
			}
			if tc.room != "" {
				s.hear(tc.room, true)
			}
			waitSounds(t, s.l)
			moved := make(chan struct{})
			go func() {
				defer close(moved)
				s.quiet()
			}()
			eventually(t, "the question to the function set", func() bool { return s.asked.Load() == 1 })
			id := s.c.startSpeaking(t)
			s.c.barrier(t)
			close(hold)
			<-moved
			eventually(t, "the log line", func() bool { return s.logsWith("waits for the next quiet") == 1 })
			if said := s.log.saidNow(); len(said) != 0 {
				t.Fatalf("said %q while the voice spoke; want nothing yet", said)
			}
			if tc.said != "" && !s.c.send(TalkEvent{Kind: Said, Text: tc.said, Speech: id}) {
				t.Fatal("the loop did not take the speech's words")
			}
			s.c.endSpeaking(t, id)
			s.quietNow()
			eventually(t, "the loop's words", func() bool { return len(s.log.saidNow()) > 0 })
			if said, _, sounds := s.heard(); !slices.Equal(said, []string{"Filed as GARDEN-1."}) || sounds != 0 {
				t.Fatalf("said %q, %d error sounds; want %q and no sound", said, sounds, "Filed as GARDEN-1.")
			}
		})
	}
}

// TestAFilingIsSaidWhenTheVoiceSpokeWhileTheSetWasAsked fails if, where the
// voice says words while the function set is asked at the quiet end, and the
// set gives a filing with the key's sentence, the loop drops the filing with
// the key's sentence: those words answer the question, and say nothing of the
// filing, so the loop says "Filed as GARDEN-1." alone.
func TestAFilingIsSaidWhenTheVoiceSpokeWhileTheSetWasAsked(t *testing.T) {
	runParallel(t)
	hold := make(chan struct{})
	s := newFiledNoticeRig(t, sayEngine, func(s *noticeRig) {
		s.askHold = hold
		s.review = func(ctx context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
			if q.Chosen == "KITCHEN" {
				return tools.ProjectUnsure, nil
			}
			return yesAfterTheQuestion(ctx, q)
		}
	})
	if got := s.file(); got.Status != tools.StatusOK {
		t.Fatalf("the filing: %+v; want it filed", got)
	}
	if got := s.fileAs("k1", "KITCHEN", "The lamp flickers"); !strings.Contains(got.Output, "Do you mean the KITCHEN project?") {
		t.Fatalf("the lamp: %+v; want its question", got)
	}
	waitSounds(t, s.l)
	moved := make(chan struct{})
	go func() {
		defer close(moved)
		s.quiet()
	}()
	eventually(t, "the question to the function set", func() bool { return s.asked.Load() == 1 })
	id := s.c.startSpeaking(t)
	if !s.c.send(TalkEvent{Kind: Said, Text: "Let me look at the lamp.", Speech: id}) {
		t.Fatal("the loop did not take the speech's words")
	}
	s.c.endSpeaking(t, id)
	s.c.barrier(t)
	close(hold)
	<-moved
	eventually(t, "the loop's words", func() bool { return len(s.log.saidNow()) > 0 })
	if said, _, sounds := s.heard(); !slices.Equal(said, []string{"Filed as GARDEN-1."}) || sounds != 0 {
		t.Fatalf("said %q, %d error sounds; want %q and no sound", said, sounds, "Filed as GARDEN-1.")
	}
	if n := s.logsWith("the notice that only the key files the issue was not said"); n != 1 {
		t.Fatalf("%d log lines that the key's sentence was not said; want 1", n)
	}
}

// TestTheLoopSaysNothingTheSetNoLongerOwes fails if the loop speaks, or has
// the model speak, when the function set's check just before it finds the
// filing no longer owed, as when the room had it undone meanwhile.
func TestTheLoopSaysNothingTheSetNoLongerOwes(t *testing.T) {
	runParallel(t)
	for _, engine := range []noticeEngine{sayEngine, instructEngine} {
		t.Run([]string{"says words as written", "its model is told"}[engine], func(t *testing.T) {
			var checked atomic.Int32
			s := newFiledNoticeRig(t, engine, func(s *noticeRig) {
				s.saying = func(n tools.Notice) tools.Notice {
					if len(n.Filed) > 0 {
						checked.Add(1)
					}
					return tools.Notice{}
				}
			})
			if got := s.file(); got.Status != tools.StatusOK {
				t.Fatalf("the filing: %+v; want it filed", got)
			}
			s.quietNow()
			eventually(t, "the check before the loop speaks", func() bool { return checked.Load() == 1 })
			s.c.barrier(t)
			s.noNotice("a filing no longer owed")
		})
	}
}

// TestAFilingTheEngineRefusesPlaysNoSound fails if the error sound plays
// when the engine refused the loop's words that an issue is filed twice:
// nothing failed, so the room hears no sound.
func TestAFilingTheEngineRefusesPlaysNoSound(t *testing.T) {
	runParallel(t)
	s := newFiledNoticeRig(t, sayEngine, func(s *noticeRig) { s.log.sayErrs = []error{ErrSayRefused, ErrSayRefused} })
	if got := s.file(); got.Status != tools.StatusOK {
		t.Fatalf("the filing: %+v; want it filed", got)
	}
	s.quietNow()
	eventually(t, "the first refusal", func() bool { return s.logsWith("tried again at the next quiet") == 1 })
	s.quietNow()
	eventually(t, "the second refusal", func() bool { return s.logsWith("no sound, since the issues are filed") == 1 })
	if said, _, sounds := s.heard(); len(said) != 2 || sounds != 0 {
		t.Fatalf("said %q, %d error sounds; want two tries and no sound", said, sounds)
	}
}
