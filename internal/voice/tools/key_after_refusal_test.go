package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// gardenSentence is the unit's sentence that only saying GARDEN files the issue.
var gardenSentence = KeySentence("GARDEN")

// afterTheNo is a judge of both questions that finds a yes, and that the request
// stands, only where the room's key comes after "No, leave it." with a line of the
// assistant's between them: the key answers what was said about the key. With
// nothing between them, the key reads as part of the refusal.
func afterTheNo(q *ProjectQuestion) bool {
	no := slices.IndexFunc(q.Conversation, func(s Said) bool { return s.Speaker == "room" && s.Words == "No, leave it." })
	key := slices.IndexFunc(q.Conversation, func(s Said) bool { return s.Speaker == "room" && s.Words == "Garden." })
	return no >= 0 && key > no && slices.ContainsFunc(q.Conversation[no+1:key], func(s Said) bool {
		return s.Speaker == "assistant" && s.Words != checkingTheRequest
	})
}

func reviewAfterTheNo(q *ProjectQuestion) ProjectVerdict {
	if afterTheNo(q) {
		return ProjectNamed
	}
	return ProjectRefused
}

func standsAfterTheNo(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
	if afterTheNo(q) {
		return Stands, nil
	}
	return Falls, nil
}

// refusedRig is a rig where the room asked for the gate in GARDEN and then
// said "No, leave it.": the review says refused, and the request check says
// v. A request check that says the request stands keeps the review's refused
// text; one that says it falls has the voice say the unit's sentence.
func refusedRig(t *testing.T, v StandsVerdict) *standsRig {
	t.Helper()
	g := newStandsRig(reviewAfterTheNo, standing(v))
	g.m.room("Wispr, file an issue in garden: the gate squeaks.")
	g.m.room("No, leave it.")
	r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks"))
	told := strings.Contains(r.Output, "only saying the project's key, GARDEN, files the issue there")
	if v != Stands {
		told = sentenceTold(r.Output, "GARDEN")
	}
	if len(g.writer.issues) != 0 || !told {
		t.Fatalf("the refusal, the request %s: %s, filed %d; want nothing filed, and the key asked for", v, r.Output, len(g.writer.issues))
	}
	g.use(nil, standsAfterTheNo)
	return g
}

// After the review's refused, the voice was told that only the key files the
// issue: with the refused text, or, where the request check says that the
// request falls, the unit's sentence to say. It says it in its own words, with
// the key or without it, and the room says the key. The readings without the
// voice's own words, of the review and of the request check, hold the unit's
// sentence in the place of the voice's words, so the key answers it there too,
// and the issue files once; the readings with the voice's words hold them as
// said.
func TestTheReadingsWithoutTheVoiceHoldTheUnitsSentenceAfterARefusal(t *testing.T) {
	for _, v := range []StandsVerdict{Stands, Falls} {
		for _, voice := range []string{"Okay, I won't file it.", "Okay, not in GARDEN then."} {
			t.Run(string(v)+", "+voice, func(t *testing.T) {
				g := refusedRig(t, v)
				g.m.wispr(voice)
				g.m.room("Garden.")
				g.mu.Lock()
				g.reviewed, g.checked = nil, nil
				g.mu.Unlock()
				r := g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The gate squeaks"))
				if len(g.writer.issues) != 1 {
					t.Fatalf("%q, then the key: %s, filed %d; want 1", voice, r.Output, len(g.writer.issues))
				}
				g.mu.Lock()
				defer g.mu.Unlock()
				for name, qs := range map[string][]*ProjectQuestion{"review": g.reviewed, "request check": g.checked} {
					with, without := 0, 0
					for _, q := range qs {
						if holds(q, voice) {
							with++
							if holds(q, gardenSentence) {
								t.Errorf("a %s reading with the voice's words holds the unit's sentence too: %v", name, q.Conversation)
							}
							continue
						}
						without++
						key := slices.IndexFunc(q.Conversation, func(s Said) bool { return s.Words == "Garden." })
						if key < 1 || q.Conversation[key-1].Speaker != "assistant" || q.Conversation[key-1].Words != gardenSentence {
							t.Errorf("a %s reading without the voice's words, with no unit's sentence in their place: %v", name, q.Conversation)
						}
					}
					if with == 0 || without == 0 {
						t.Errorf("%s: %d readings with the voice's words and %d without them; want both", name, with, without)
					}
				}
			})
		}
	}
}

// The unit's sentence about the key is put in only for the project that it
// was about: after the refused text for GARDEN, the voice's words and "Put it
// in docs then.", a call for the gate in DOCS files there once, and none of
// its readings holds a sentence of the unit's about a key. The voice's words
// are its own for DOCS, so one reading leaves them out, and another holds them
// as said.
func TestACallForAnotherProjectHasNoSentenceAboutTheKey(t *testing.T) {
	g := refusedRig(t, Stands)
	const voice = "Okay, I won't file it."
	g.m.wispr(voice)
	g.m.room("Put it in docs then.")
	g.use(yesToAll, standsToAll)
	g.mu.Lock()
	g.reviewed, g.checked = nil, nil
	g.mu.Unlock()
	if r := g.set.Run(context.Background(), g.m.call("call-2", "DOCS", "The gate squeaks")); len(g.writer.issues) != 1 {
		t.Fatalf("the gate in DOCS: %s, filed %d; want 1", r.Output, len(g.writer.issues))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.reviewed) == 0 {
		t.Fatal("no review of the gate in DOCS")
	}
	with, without := false, false
	for _, q := range append(slices.Clone(g.reviewed), g.checked...) {
		if holds(q, KeySentence("GARDEN")) || holds(q, KeySentence("DOCS")) {
			t.Errorf("a reading of the DOCS call with a sentence of the unit's about a key: %v", q.Conversation)
		}
		with, without = with || holds(q, voice), without || !holds(q, voice)
	}
	if !with || !without {
		t.Errorf("readings of the DOCS call with the voice's words %v, without them %v; want both, as its words are its own for DOCS", with, without)
	}
}

// The review's refused keeps its text where the request check says that the
// request stands, or is not asked, since the room said one line; where the
// request check says that it falls or is unsure, the voice gets the unit's
// sentence to say, and is sent to the other project if the room named one.
// Either way nothing is filed and nothing is logged.
func TestARefusedWhoseRequestFallsHasTheVoiceSayTheUnitsSentence(t *testing.T) {
	const refused = "Nothing was filed: the room said no to it or named another project. If they still want the issue, ask which project they mean: only saying the project's key, GARDEN, files the issue there."
	const sentence = "Nothing was filed: the room said more after the request, and it is not clear that it still wants the issue there. If it named another project instead, call file_issue for that project. Tell the room exactly this: \"Nothing was filed. If you still want this issue, say the project's key: GARDEN.\" When they say it, call file_issue again with GARDEN."
	for _, tc := range []struct {
		name   string
		lines  []string
		stands StandsVerdict
		told   string
	}{
		{"falls", []string{"Wispr, file an issue in garden: the gate squeaks.", "No, leave it."}, Falls, sentence},
		{"unsure", []string{"Wispr, file an issue in garden: the gate squeaks.", "No, leave it."}, StandsUnsure, sentence},
		{"stands", []string{"Wispr, file an issue in garden: the gate squeaks.", "No, leave it."}, Stands, refused},
		{"one line", []string{"Wispr, file an issue in garden: the gate squeaks, no, leave it."}, Falls, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandsRig(func(*ProjectQuestion) ProjectVerdict { return ProjectRefused }, standing(tc.stands))
			for _, l := range tc.lines {
				g.m.room(l)
			}
			r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks"))
			if r.Status != StatusRefused || r.Output != errorOutput(errors.New(tc.told)) || len(g.writer.issues) != 0 || len(g.log()) != 0 {
				t.Errorf("refused, the request %s: %+v, filed %d, logged %q; want nothing filed, nothing logged, and %q", tc.stands, r, len(g.writer.issues), g.log(), tc.told)
			}
			if _, checks := g.counts(); (checks == 0) != (len(tc.lines) == 1) {
				t.Errorf("%d request checks for %d lines of the room's", checks, len(tc.lines))
			}
		})
	}
}

// The sentence that the voice is told to say is the one that the readings
// without its own words hold: the voice says what it was told after a held
// write, and the room says the key; the issue files once, and every reading
// holds the sentence as the result gave it.
func TestTheUnitsSentenceAboutTheKeyIsOneInTheResultAndTheReadings(t *testing.T) {
	g := refusedRig(t, Falls)
	r := g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The gate squeaks"))
	_, said, ok := strings.Cut(r.Output, `Tell the room exactly this: \"`)
	said, _, _ = strings.Cut(said, `\"`)
	if !ok || said != gardenSentence {
		t.Fatalf("a bare call after the refusal: %s; want the unit's sentence %q to say", r.Output, gardenSentence)
	}
	g.m.wispr("Sorry. " + said)
	g.m.room("Garden.")
	g.mu.Lock()
	g.reviewed, g.checked = nil, nil
	g.mu.Unlock()
	if r := g.set.Run(context.Background(), g.m.call("call-3", "GARDEN", "The gate squeaks")); len(g.writer.issues) != 1 {
		t.Fatalf("the key after the sentence: %s, filed %d; want 1", r.Output, len(g.writer.issues))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, q := range append(slices.Clone(g.reviewed), g.checked...) {
		if !slices.ContainsFunc(q.Conversation, func(s Said) bool { return s.Speaker == "assistant" && strings.HasSuffix(s.Words, said) }) {
			t.Errorf("a reading without the sentence that the result gave: %v", q.Conversation)
		}
	}
}

// After the review's refused, a bare "Yes." files nothing, and no review or
// request check is asked: only the key files the issue.
func TestABareYesAfterARefusedAsksNoReview(t *testing.T) {
	for _, v := range []StandsVerdict{Stands, Falls} {
		t.Run(string(v), func(t *testing.T) {
			g := refusedRig(t, v)
			g.m.wispr("Okay, I won't file it.")
			g.m.room("Yes.")
			reviews, checks := g.counts()
			r := g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The gate squeaks"))
			if len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Errorf("a bare yes: %s, filed %d; want nothing filed, and the key asked for", r.Output, len(g.writer.issues))
			}
			if n, m := g.counts(); n != reviews || m != checks {
				t.Errorf("a bare yes asked %d reviews and %d request checks; want none", n-reviews, m-checks)
			}
		})
	}
}

// The voice's words after the unit's question are kept as said in every
// reading, also without the voice's own words: no sentence of the unit's about
// the key takes their place.
func TestTheVoicesWordsAfterTheUnitsQuestionAreKeptAsSaid(t *testing.T) {
	g := newStandsRig(func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }, standsToAll)
	g.m.room("Wispr, the gate squeaks, garden maybe.")
	if r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks")); !strings.Contains(r.Output, questionOf("GARDEN")) {
		t.Fatalf("an unsure review: %s; want the unit's question", r.Output)
	}
	const voice = "Should I put it in GARDEN?"
	g.m.wispr(voice)
	g.m.room("Yes.")
	g.m.wispr("One moment.")
	g.m.room("Thanks.")
	g.use(yesToAll, nil)
	g.mu.Lock()
	g.reviewed, g.checked = nil, nil
	g.mu.Unlock()
	if r := g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The gate squeaks")); len(g.writer.issues) != 1 {
		t.Fatalf("a yes to the question: %s, filed %d; want 1", r.Output, len(g.writer.issues))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	without := 0
	for _, q := range append(slices.Clone(g.reviewed), g.checked...) {
		if !holds(q, voice) || slices.ContainsFunc(q.Conversation, func(s Said) bool { return strings.Contains(s.Words, "If you still want this issue") }) {
			t.Errorf("a reading without the voice's question as said, or with a sentence of the unit's about the key: %v", q.Conversation)
		}
		if !holds(q, "One moment.") {
			without++
		}
	}
	if without == 0 {
		t.Error("no reading without the voice's own words")
	}
}
