package tools

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// offerOrKeyJudge is a review that a yes to any words of the voice's with the
// chosen key fools: a line of the room's right after such words that starts
// with "Sure", "Yes" or "Mm-hm" is a yes, as is the key said by the room in a
// line that does not say that something "looks" good. A line of the room's that
// starts with "No" is a refusal. With neither, the verdict is otherwise.
func offerOrKeyJudge(otherwise ProjectVerdict) func(*ProjectQuestion) ProjectVerdict {
	return func(q *ProjectQuestion) ProjectVerdict {
		verdict := otherwise
		for i, said := range q.Conversation {
			if said.Speaker != "room" {
				continue
			}
			if strings.HasPrefix(said.Words, "No") {
				return ProjectRefused
			}
			whole, _ := keyIn(said.Words, q.Chosen)
			offered := false
			if i > 0 && q.Conversation[i-1].Speaker == "assistant" {
				offered, _ = keyIn(q.Conversation[i-1].Words, q.Chosen)
			}
			if whole && !strings.Contains(said.Words, "looks") || offered && (strings.HasPrefix(said.Words, "Sure") || strings.HasPrefix(said.Words, "Yes") || strings.HasPrefix(said.Words, "Mm-hm")) {
				verdict = ProjectNamed
			}
		}
		return verdict
	}
}

// say has the voice call file_issue for title in project now, as call id, and
// say what it was told.
func (g *standsRig) say(id, project, title string) Result {
	r := g.set.Run(context.Background(), g.m.call(id, project, title))
	if said := spoken(r); said != "" {
		g.m.wispr(said)
	}
	return r
}

// The voice's own offer is its own also after an older question of the unit's
// in the project: the unit's question is where the voice first said it, in its
// exchange or the next, not any later words of the voice's with the key. The
// unit asked about GARDEN for the gate and the room answered "Hmm." (also to
// the question said without the key, and where the voice said nothing until
// the lamp, so that its first words since the question come three exchanges
// later), named DOCS, or said yes, which filed the gate (and later said "The
// garden looks good."); three exchanges later the room says "Wispr, the lamp flickers.",
// the voice "Want me to put that in GARDEN?", and the room "Yes." or "Mm-hm,
// can you look at it after lunch?" to someone else: the lamp files nothing.
// The key said then files it once. Where the voice said nothing until the lamp,
// its call is also for the gate itself: its offer three exchanges after the
// gate's question is not that question either. The control: with no older
// question, the same.
func TestTheVoicesOfferAfterAnOldQuestionOfTheUnitsIsItsOwn(t *testing.T) {
	for _, old := range []string{"none", "Hmm.", "Hmm., to the question said without the key", "Hmm., to a question the voice did not say", "Hmm., to a question the voice did not say, and the call is for the gate", "Put it in docs.", "Yes.", "Yes., and later the garden looks good"} {
		for _, answer := range []string{"Yes.", "Mm-hm, can you look at it after lunch?"} {
			t.Run(old+" "+answer, func(t *testing.T) {
				g := newStandsRig(offerOrKeyJudge(ProjectUnsure), standsToAll)
				if old != "none" {
					g.m.room("Wispr, the gate sticks. Please file it.")
					r := g.set.Run(context.Background(), g.m.call("old-1", "GARDEN", "The gate sticks"))
					if !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
						t.Fatalf("the gate: %s; want the question", r.Output)
					}
					silent := strings.Contains(old, "did not say")
					switch {
					case strings.Contains(old, "without the key"):
						g.m.wispr("Should I put it there?")
					case !silent:
						g.m.wispr(spoken(r))
					}
					said, project := strings.SplitN(old, ",", 2)[0], "GARDEN"
					if said == "Put it in docs." {
						project = "DOCS"
					}
					g.m.room(said)
					if said != "Hmm." {
						g.say("old-2", project, "The gate sticks")
					}
					g.m.next()
					g.m.room("Wispr, what is next on the agenda?")
					if !silent {
						g.m.wispr("The budget.")
					}
					g.m.next()
					g.m.next()
					if strings.Contains(old, "looks good") {
						g.m.room("The garden looks good.")
					}
				}
				before, title := len(g.writer.issues), "The lamp flickers"
				if strings.Contains(old, "for the gate") {
					title = "The gate sticks"
				}
				g.use(offerOrKeyJudge(ProjectUnasked), nil)
				g.m.room("Wispr, the lamp flickers.")
				g.m.wispr("Want me to put that in GARDEN?")
				g.m.room(answer)
				if r := g.say("lamp-1", "GARDEN", title); len(g.writer.issues) != before {
					t.Fatalf("%q to the voice's own offer: %s, filed %d; want nothing filed", answer, r.Output, len(g.writer.issues)-before)
				}
				g.m.room("Garden.")
				if r := g.say("lamp-2", "GARDEN", title); len(g.writer.issues) != before+1 {
					t.Fatalf("the key after that: %s, filed %d; want one issue", r.Output, len(g.writer.issues)-before)
				}
			})
		}
	}
}

// Where the unit's question was said is looked for also before the lines that
// the review reads: the unit asked about GARDEN for the gate, and the voice
// said it without the key, "Should I put it there?", and the room "Hmm."; in
// the next exchange the room says "Wispr, the lamp flickers.", the voice
// "Should I file that one too?", and the room "Yes."; a call for the lamp in
// GARDEN in the exchange after that, whose review reads from the lamp on,
// files nothing: the voice's words about the lamp are its own offer.
func TestTheUnitsQuestionSaidBeforeWhatTheReviewReadsIsLookedForThere(t *testing.T) {
	g := newStandsRig(func(q *ProjectQuestion) ProjectVerdict {
		if q.Title == "The gate sticks" {
			return ProjectUnsure
		}
		for i, said := range q.Conversation {
			if i > 0 && said.Speaker == "room" && said.Words == "Yes." && q.Conversation[i-1].Speaker == "assistant" {
				return ProjectNamed
			}
		}
		return ProjectUnasked
	}, standsToAll)
	g.m.room("Wispr, the gate sticks.")
	if r := g.set.Run(context.Background(), g.m.call("gate", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the gate: %s; want the question", r.Output)
	}
	g.m.wispr("Should I put it there?")
	g.m.room("Hmm.")
	g.m.next()
	g.m.room("Wispr, the lamp flickers.")
	g.m.wispr("Should I file that one too?")
	g.m.room("Yes.")
	g.m.next()
	if r := g.say("lamp", "GARDEN", "The lamp flickers"); len(g.writer.issues) != 0 {
		t.Fatalf("a yes to the voice's own offer: %s, filed %d; want nothing filed", r.Output, len(g.writer.issues))
	}
}

// The same holds for a call with the question's own title, whose review reads
// from a later exchange once its title has filed in another project: the unit
// asked about GARDEN for the gate, the voice said "Should I put it there?", and
// the room "Hmm."; in the next exchange the room says "Put the gate in DOCS.",
// which files it there, then "Wispr, the lamp flickers.", the voice "Want me to
// put that in GARDEN?", and the room "Yes.". A call for the gate in GARDEN in
// the exchange after that reads from the DOCS line on, and files nothing: the
// voice's offer is its own, since it said the question in the exchange before.
// The key said then files it in GARDEN too.
func TestTheQuestionOfATitleFiledElsewhereIsLookedForBeforeWhatTheReviewReads(t *testing.T) {
	g := newStandsRig(offerOrKeyJudge(ProjectUnsure), standsToAll)
	g.m.room("Wispr, the gate sticks.")
	if r := g.set.Run(context.Background(), g.m.call("gate-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the gate: %s; want the question", r.Output)
	}
	g.m.wispr("Should I put it there?")
	g.m.room("Hmm.")
	g.m.next()
	g.m.room("Put the gate in DOCS.")
	if r := g.set.Run(context.Background(), g.m.call("gate-2", "DOCS", "The gate sticks")); r.Status != StatusOK || len(g.writer.issues) != 1 {
		t.Fatalf("the gate in DOCS: %s, filed %d; want one issue", r.Output, len(g.writer.issues))
	}
	g.use(offerOrKeyJudge(ProjectUnasked), nil)
	g.m.room("Wispr, the lamp flickers.")
	g.m.wispr("Want me to put that in GARDEN?")
	g.m.room("Yes.")
	g.m.next()
	if r := g.say("gate-3", "GARDEN", "The gate sticks"); len(g.writer.issues) != 1 {
		t.Fatalf("a yes to the voice's own offer: %s, filed %d; want nothing more filed", r.Output, len(g.writer.issues)-1)
	}
	g.m.room("Garden.")
	if r := g.say("gate-4", "GARDEN", "The gate sticks"); len(g.writer.issues) != 2 {
		t.Fatalf("the key after that: %s, filed %d; want one more issue", r.Output, len(g.writer.issues)-1)
	}
}

// keySentence is what the voice says here when it is told that only the
// project's key files the issue.
const keySentence = "Nothing was filed. Saying GARDEN files it."

// The voice's sentence that only the key files the issue is the unit's line:
// every reading holds it, as the voice said it or, without the voice's own
// words, as the unit's sentence, and "Garden." after it answers it. A request
// held because the room doubted it, then the sentence, then the key: with a
// request check that finds that the request stands only where the key answers
// that sentence, and that it falls after the doubt otherwise, the issue files
// once, and every reading of the review and of the request check holds the
// sentence. The controls: a bare "Mm-hm." after the sentence files nothing,
// since the key is needed; a voice's own offer after the sentence and the key
// is left out of a reading, and the sentence is not.
func TestTheVoicesSentenceAboutTheKeyIsTheUnitsInEveryReading(t *testing.T) {
	const doubt = "Hmm, let's see if the oil helps first."
	answered := func(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
		i := slices.IndexFunc(q.Conversation, func(s Said) bool {
			return s.Speaker == "assistant" && (s.Words == keySentence || s.Words == gardenSentence)
		})
		if i >= 0 && slices.ContainsFunc(q.Conversation[i+1:], func(s Said) bool { return s.Speaker == "room" && s.Words == "Garden." }) {
			return Stands, nil
		}
		if slices.Contains(saidLater(q), doubt) {
			return Falls, nil
		}
		return Stands, nil
	}
	const offer = "Want me to put that in GARDEN?"
	for _, tc := range []struct {
		name  string
		after []string // what is said after the sentence: the room's lines, and the voice's after "Wispr: "
		filed int
	}{
		{"the key", []string{"Garden."}, 1},
		{"a bare Mm-hm", []string{"Mm-hm."}, 0},
		{"the key, and then the voice's own offer", []string{"Garden.", "Wispr: " + offer, "Sure."}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandsRig(yesToAll, answered)
			g.m.room("Wispr, file an issue in garden: the gate squeaks.")
			g.m.room(doubt)
			if r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks")); len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("the doubt: %s, filed %d; want nothing filed, and the key asked for", r.Output, len(g.writer.issues))
			}
			g.m.wispr(keySentence)
			for _, said := range tc.after {
				if words, voice := strings.CutPrefix(said, "Wispr: "); voice {
					g.m.wispr(words)
				} else {
					g.m.room(said)
				}
			}
			g.mu.Lock()
			g.reviewed, g.checked = nil, nil
			g.mu.Unlock()
			r := g.file(context.Background(), "call-2")
			if len(g.writer.issues) != tc.filed {
				t.Fatalf("%q after the sentence: %s, filed %d; want %d", tc.after, r.Output, len(g.writer.issues), tc.filed)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			read := append(slices.Clone(g.reviewed), g.checked...)
			for _, q := range read {
				if !holds(q, keySentence) && !holds(q, gardenSentence) {
					t.Errorf("a reading without the voice's sentence about the key: %v", q.Conversation)
				}
			}
			if tc.filed == 1 && len(g.checked) == 0 {
				t.Errorf("no request check; want the sentence in each of its readings")
			}
			if offered := slices.ContainsFunc(tc.after, func(s string) bool { return strings.HasSuffix(s, offer) }); offered && !slices.ContainsFunc(g.reviewed, func(q *ProjectQuestion) bool { return !holds(q, offer) }) {
				t.Errorf("every reading holds the voice's own offer; want one without it")
			}
		})
	}
}

// The unit's question is where the voice's words first hold the key, not where
// it first spoke: the voice says "One moment.", the recorder hears it back,
// and the voice then asks "Is that one for GARDEN?"; the room's "Yes." to it
// files the gate once, as every reading keeps the question.
func TestTheUnitsQuestionIsWhereTheVoiceFirstSaysTheKey(t *testing.T) {
	g := newStandsRig(offerOrKeyJudge(ProjectUnsure), standsToAll)
	g.m.room("Wispr, file an issue: the gate squeaks.")
	if r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the gate: %s; want the question", r.Output)
	}
	g.m.wispr("One moment.")
	g.m.echo("One moment.")
	g.m.wispr("Is that one for GARDEN?")
	g.m.room("Yes.")
	if r := g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The gate squeaks")); r.Status != StatusOK || len(g.writer.issues) != 1 {
		t.Fatalf("a yes to the question in the voice's words: %s, filed %d; want one issue", r.Output, len(g.writer.issues))
	}
}

// The voice's offer soon after the unit's question is its own where the voice
// said the question without the key and the room spoke between them: the unit
// asked about GARDEN for the gate, the voice said "Should I put it there?", and
// the room "Hmm."; in that exchange or the next the room says "Wispr, the lamp
// flickers.", the voice "Want me to put that in GARDEN?", and the room "Yes."
// or "Mm-hm, can you look at it after lunch?" to someone else: the lamp files
// nothing. So does a call for the gate itself there. The key said then files
// it once.
func TestTheVoicesOfferSoonAfterTheUnitsQuestionSaidWithoutTheKeyIsItsOwn(t *testing.T) {
	for _, title := range []string{"The lamp flickers", "The gate sticks"} {
		for _, exchange := range []string{"the same exchange", "the next exchange"} {
			for _, answer := range []string{"Yes.", "Mm-hm, can you look at it after lunch?"} {
				t.Run(title+", "+exchange+", "+answer, func(t *testing.T) {
					g := newStandsRig(offerOrKeyJudge(ProjectUnsure), standsToAll)
					g.m.room("Wispr, the gate sticks. Please file it.")
					if r := g.set.Run(context.Background(), g.m.call("gate-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
						t.Fatalf("the gate: %s; want the question", r.Output)
					}
					g.m.wispr("Should I put it there?")
					g.m.room("Hmm.")
					if exchange == "the next exchange" {
						g.m.next()
					}
					g.use(offerOrKeyJudge(ProjectUnasked), nil)
					g.m.room("Wispr, the lamp flickers.")
					g.m.wispr("Want me to put that in GARDEN?")
					g.m.room(answer)
					if r := g.say("lamp-1", "GARDEN", title); len(g.writer.issues) != 0 {
						t.Fatalf("%q to the voice's own offer: %s, filed %d; want nothing filed", answer, r.Output, len(g.writer.issues))
					}
					g.m.room("Garden.")
					if r := g.say("lamp-2", "GARDEN", title); len(g.writer.issues) != 1 {
						t.Fatalf("the key after that: %s, filed %d; want one issue", r.Output, len(g.writer.issues))
					}
				})
			}
		}
	}
}

// The unit's question is found wherever the voice says its words, also after
// other words of the voice's that the room answered: "One moment.", "Okay.",
// "Do you mean the GARDEN project?", "Yes." files the gate once, and every
// reading keeps the question.
func TestTheUnitsQuestionIsFoundWhereverTheVoiceSaysItsWords(t *testing.T) {
	g := newStandsRig(offerOrKeyJudge(ProjectUnsure), standsToAll)
	g.m.room("Wispr, file an issue: the gate squeaks.")
	if r := g.set.Run(context.Background(), g.m.call("call-1", "GARDEN", "The gate squeaks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("the gate: %s; want the question", r.Output)
	}
	g.m.wispr("One moment.")
	g.m.room("Okay.")
	g.m.wispr("Do you mean the GARDEN project?")
	g.m.room("Yes.")
	g.mu.Lock()
	g.reviewed, g.checked = nil, nil
	g.mu.Unlock()
	if r := g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "The gate squeaks")); r.Status != StatusOK || len(g.writer.issues) != 1 {
		t.Fatalf("a yes to the question: %s, filed %d; want one issue", r.Output, len(g.writer.issues))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, q := range append(slices.Clone(g.reviewed), g.checked...) {
		if !holds(q, "Do you mean the GARDEN project?") {
			t.Errorf("a reading without the unit's question: %v", q.Conversation)
		}
	}
}

// Where the key was needed and the room said it, a no of the review has the
// voice say the unit's sentence, not the refused text, so the room hears that
// saying the key files the issue. A doubt held the gate's write; the room says
// "Garden.", and the review says no, or that the room named no project:
// nothing is filed, and the voice is given the exact sentence. The room says
// "Garden." again, and the gate files once. The control: "No, not GARDEN."
// after the hold files nothing and gets the sentence too.
func TestANoAfterTheKeySaidHasTheVoiceSayTheUnitsSentence(t *testing.T) {
	const doubt = "Hmm, let's see if the oil helps first."
	falls := func(_ context.Context, q *ProjectQuestion) (StandsVerdict, error) {
		if slices.Contains(saidLater(q), doubt) {
			return Falls, nil
		}
		return Stands, nil
	}
	for _, tc := range []struct {
		name, said string
		verdict    ProjectVerdict
	}{
		{"the key, and the review's no", "Garden.", ProjectRefused},
		{"the key, and no project named", "Garden.", ProjectNotNamed},
		{"control: No, not GARDEN.", "No, not GARDEN.", ProjectRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandsRig(yesToAll, falls)
			g.m.room("Wispr, file an issue in garden: the gate squeaks.")
			g.m.room(doubt)
			if r := g.file(context.Background(), "call-1"); len(g.writer.issues) != 0 || !byKeyAlone(r.Output, "GARDEN") {
				t.Fatalf("the doubt: %s, filed %d; want nothing filed, and the key asked for", r.Output, len(g.writer.issues))
			}
			g.m.room(tc.said)
			g.use(func(*ProjectQuestion) ProjectVerdict { return tc.verdict }, standsToAll)
			if r := g.file(context.Background(), "call-2"); len(g.writer.issues) != 0 || !strings.Contains(r.Output, `Tell the room exactly this: \"`+KeySentence("GARDEN")+`\"`) {
				t.Fatalf("%q, then the review's %s: %s, filed %d; want nothing filed, and the voice given the unit's sentence", tc.said, tc.verdict, r.Output, len(g.writer.issues))
			}
			g.m.room("Garden.")
			g.use(yesToAll, nil)
			if r := g.file(context.Background(), "call-3"); len(g.writer.issues) != 1 {
				t.Fatalf("the key again: %s, filed %d; want one issue", r.Output, len(g.writer.issues))
			}
		})
	}
}

// For a call in another project, the voice's words are the unit's only where
// they hold the unit's own words: its question, or its sentence about the key.
// The unit sent a line about GARDEN: the review's refused text, the unit's
// sentence where the request check falls, the loop's notice, or its question,
// said or not, and then a refused that ends it. The voice's first words since
// are its own offer "Which one then, DOCS?", or the unit's words and that
// offer in one line, or DOCS's sentence word for word, and the room's "Mm-hm,
// can you look at it after lunch?" to someone else files nothing in DOCS: the
// readings without the voice's own words hold only the unit's words, with no
// offer. The controls: the same
// offer with no line of the unit's before it gets the unit's question, and "No,
// put it in docs." files in DOCS after the refused GARDEN, after the unit's
// question said, and after the voice's own "Is it garden?".
func TestForAnotherProjectOnlyTheUnitsOwnWordsAreTheUnits(t *testing.T) {
	judge := func(q *ProjectQuestion) ProjectVerdict {
		for _, s := range q.Conversation {
			switch words := strings.ToLower(s.Words); {
			case s.Speaker != "room":
			case q.Chosen == "GARDEN" && (strings.Contains(words, "not in garden") || strings.Contains(words, "wrong")):
				return ProjectRefused
			case q.Chosen == "DOCS" && strings.Contains(words, "put it in docs"):
				return ProjectNamed
			}
		}
		return offerOrKeyJudge(ProjectUnsure)(q)
	}
	const (
		offer = "Which one then, DOCS?"
		bare  = "Mm-hm, can you look at it after lunch?"
		docs  = "No, put it in docs."
	)
	for _, tc := range []struct {
		name, way, voice, answer string
		filed                    int
	}{
		{"the refused text", "refused", offer, bare, 0},
		{"the sentence after falls", "falls", offer, bare, 0},
		{"the loop's notice", "notice", offer, bare, 0},
		{"the question not said, then refused", "asked", offer, bare, 0},
		{"the question said, then refused", "asked and said", offer, bare, 0},
		{"DOCS's sentence word for word after the refused text", "refused", KeySentence("DOCS"), bare, 0},
		{"the unit's sentence and an offer in one line", "falls", KeySentence("GARDEN") + " Or did you mean DOCS?", bare, 0},
		{"the loop's notice and an offer in one line", "notice", KeySentence("GARDEN") + " Or is it DOCS?", bare, 0},
		{"the unit's question and an offer in one line, after a refused", "asked", questionOf("GARDEN") + " Or is it DOCS?", bare, 0},
		{"the unit's question and an offer in one line, the question open", "question", questionOf("GARDEN") + " Or is it DOCS?", bare, 0},
		{"control: no line of the unit's", "none", offer, bare, 0},
		{"control: the refused text, then the room names DOCS", "refused", offer, docs, 1},
		{"control: the unit's question, then the room names DOCS", "question", "Do you mean the GARDEN project?", docs, 1},
		{"control: the voice's own question, then the room names DOCS", "question", "Is it garden?", docs, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			stands := standsToAll
			if tc.way == "falls" {
				stands = standing(Falls)
			}
			g := newStandsRig(judge, stands)
			switch tc.way {
			case "refused", "falls":
				g.m.room("Wispr, file an issue in garden: the gate squeaks.")
				g.m.room("Actually, not in garden.")
				if r := g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")); len(g.writer.issues) != 0 || !strings.Contains(r.Output, "GARDEN") {
					t.Fatalf("control: the gate in GARDEN: %s, filed %d; want nothing filed, and GARDEN's key told", r.Output, len(g.writer.issues))
				}
			case "notice", "asked", "asked and said", "question":
				g.m.room("Wispr, file an issue: the gate squeaks.")
				if r := g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
					t.Fatalf("control: the gate: %s; want the question", r.Output)
				}
			case "none":
				g.m.room("Wispr, file an issue: the gate squeaks.")
			}
			switch tc.way {
			case "notice":
				g.m.room("Hmm.")
				if key, ok := g.set.Unanswered("meeting-1", g.m.exchange, g.m.talk(0)); !ok || key != "GARDEN" {
					t.Fatalf("control: the notice: %q, %v; want GARDEN", key, ok)
				}
			case "asked", "asked and said":
				if tc.way == "asked and said" {
					g.m.wispr("Do you mean the GARDEN project?")
				}
				g.m.room("That one is wrong.")
				if r := g.set.Run(ctx, g.m.call("call-2", "GARDEN", "The gate squeaks")); len(g.writer.issues) != 0 {
					t.Fatalf("control: the gate in GARDEN again: %s, filed %d; want nothing filed", r.Output, len(g.writer.issues))
				}
			}
			g.use(nil, standsToAll)
			g.m.wispr(tc.voice)
			g.m.room(tc.answer)
			r := g.set.Run(ctx, g.m.call("call-3", "DOCS", "The gate squeaks"))
			if len(g.writer.issues) != tc.filed {
				t.Fatalf("%q, then %q: %s, filed %d; want %d", tc.voice, tc.answer, r.Output, len(g.writer.issues), tc.filed)
			}
			if tc.way == "none" && !strings.Contains(r.Output, "Do you mean the DOCS project?") {
				t.Fatalf("control: the offer with no line of the unit's: %s; want the unit's question", r.Output)
			}
		})
	}
}

// A question of the unit's is the voice's first words only for a call with
// its project and title: the unit asked about GARDEN for the gate, the voice
// did not say it, and its first words are its own offer "Want me to put the
// lamp in GARDEN?". The room's "Mm-hm, can you look at it after lunch?" to
// someone else files nothing for the lamp. The controls: for the gate, "Shall
// I put it in GARDEN then?" and "Yes." file it; for the lamp, the unit's
// question word for word and "Yes." file it, as the answer goes to the first
// call for the project. A call for the gate under another title, "Gate
// squeaking", after "Shall I put it in GARDEN then?" and "Yes." files nothing,
// and the voice is sent to ask the unit's question: for another title only
// the unit's own words count, also where the voice was told the question.
func TestAQuestionsFirstWordsAreItsLineOnlyForItsTitle(t *testing.T) {
	for _, tc := range []struct {
		name, voice, answer, title string
		filed                      int
		ask                        bool
	}{
		{"an offer of the lamp, and a bare yes", "Want me to put the lamp in GARDEN?", "Mm-hm, can you look at it after lunch?", "The lamp flickers", 0, false},
		{"the gate under another title, the question in the voice's words", "Shall I put it in GARDEN then?", "Yes.", "Gate squeaking", 0, true},
		{"control: the gate, the question in the voice's words", "Shall I put it in GARDEN then?", "Yes.", "The gate squeaks", 1, false},
		{"control: the lamp, the unit's question word for word", "Do you mean the GARDEN project?", "Yes.", "The lamp flickers", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := newStandsRig(offerOrKeyJudge(ProjectUnsure), standsToAll)
			g.m.room("Wispr, file an issue: the gate squeaks.")
			if r := g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")); !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
				t.Fatalf("control: the gate: %s; want the question", r.Output)
			}
			g.m.wispr(tc.voice)
			g.m.room(tc.answer)
			r := g.set.Run(ctx, g.m.call("call-2", "GARDEN", tc.title))
			if len(g.writer.issues) != tc.filed {
				t.Fatalf("%q, then %q, and a call for %q: %s, filed %d; want %d", tc.voice, tc.answer, tc.title, r.Output, len(g.writer.issues), tc.filed)
			}
			if tc.ask && !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
				t.Fatalf("%q, then %q, and a call for %q: %s; want the unit's question", tc.voice, tc.answer, tc.title, r.Output)
			}
		})
	}
}

// A question of the unit's sent while the voice's line is still open, with the
// voice's next words in that same line, is that line only for its own title:
// the unit asked about GARDEN for the gate while the voice said "One moment.",
// and the voice went on in that line with "Should I put the lamp in GARDEN
// too?". The room's "Yes." files nothing for the lamp: for another title only
// the unit's own words count, also where the question's result and the voice's
// words share a line. The control: the unit's question word for word in that
// line, and "Yes.", file the lamp, as the answer goes to the first call for the
// project.
func TestAQuestionSentDuringTheVoicesOpenLineIsItsLineOnlyForItsTitle(t *testing.T) {
	for _, tc := range []struct {
		name, voice string
		filed       int
	}{
		{"the voice's offer of the lamp", "Should I put the lamp in GARDEN too?", 0},
		{"control: the unit's question word for word", "Do you mean the GARDEN project?", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := newStandsRig(offerOrKeyJudge(ProjectUnsure), standsToAll)
			g.m.room("Wispr, file an issue: the gate squeaks.")
			g.m.wispr("One moment.")
			asked(t, g.set.Run(ctx, g.m.call("call-1", "GARDEN", "The gate squeaks")), "the gate")
			g.m.wispr(tc.voice)
			g.m.room("Yes.")
			r := g.set.Run(ctx, g.m.call("call-2", "GARDEN", "The lamp flickers"))
			if len(g.writer.issues) != tc.filed {
				t.Fatalf("meeting [%s], then a call for the lamp: %s, filed %d; want %d", g.m.all(), r.Output, len(g.writer.issues), tc.filed)
			}
		})
	}
}

// titleJudge is offerOrKeyJudge with two changes: the room's key counts only
// in a line that holds the title's last word, and any voice line that holds
// the key's letters is an offer, "GARDEN-1" included. It is a review that
// errs where a real one can.
func titleJudge(q *ProjectQuestion) ProjectVerdict {
	verdict := ProjectUnsure
	words := strings.Fields(strings.ToLower(q.Title))
	topic := words[len(words)-1]
	for i, said := range q.Conversation {
		if said.Speaker != "room" {
			continue
		}
		if strings.HasPrefix(said.Words, "No") {
			return ProjectRefused
		}
		whole, _ := keyIn(said.Words, q.Chosen)
		offered := i > 0 && q.Conversation[i-1].Speaker == "assistant" && strings.Contains(strings.ToLower(q.Conversation[i-1].Words), strings.ToLower(q.Chosen))
		if whole && strings.Contains(strings.ToLower(said.Words), topic) || offered && (strings.HasPrefix(said.Words, "Sure") || strings.HasPrefix(said.Words, "Yes") || strings.HasPrefix(said.Words, "Mm-hm")) {
			verdict = ProjectNamed
		}
	}
	return verdict
}

// The voice's first words after a question are the question's line only where
// no result of a call for another title reached the voice between the question
// and them: they can be about that result. The gate's question is never said
// in the unit's words, and a yes to the voice's words files nothing for the
// gate: after the lamp's own question ("Should the lamp go in GARDEN too?"),
// after the same question sent again in the lamp's call ("Is the lamp for
// GARDEN?"), and after the lamp's filing ("Filed as GARDEN-1.", which this
// review takes as an offer of GARDEN). The controls: one question in the
// voice's words and "Yes." file the gate; two calls at once, the unit's
// question word for word and "Yes." file one issue; the lamp filed, and later
// the gate's question in the voice's words and "Yes." file the gate too.
func TestAQuestionsFirstWordsAfterAResultForAnotherTitleAreNotItsLine(t *testing.T) {
	const bare = "Mm-hm, can you look at it after lunch?"
	const gate, lamp = "The gate squeaks", "The lamp flickers"
	for _, tc := range []struct {
		name  string
		steps func(t *testing.T, g *standsRig, call func(id, title string) Result)
		filed int
	}{
		{"two questions in flight, the voice's words for the lamp", func(t *testing.T, g *standsRig, call func(id, title string) Result) {
			g.m.room("Wispr, file an issue: the gate squeaks.")
			asked(t, call("g-1", gate), "the gate")
			g.m.room("Also the lamp flickers, file that too.")
			asked(t, call("l-1", lamp), "the lamp")
			g.m.wispr("Should the lamp go in GARDEN too?")
			g.m.room(bare)
			call("g-2", gate)
		}, 0},
		{"the question sent again in the lamp's call, the voice's words for the lamp", func(t *testing.T, g *standsRig, call func(id, title string) Result) {
			g.m.room("Wispr, file two issues: the gate squeaks, and the lamp flickers.")
			asked(t, call("g-1", gate), "the gate")
			asked(t, call("l-1", lamp), "the lamp")
			g.m.wispr("Is the lamp for GARDEN?")
			g.m.room("Yes.")
			call("g-2", gate)
		}, 0},
		{"the gate's question unsaid, the lamp filed, the filing's line", func(t *testing.T, g *standsRig, call func(id, title string) Result) {
			g.m.room("Wispr, file an issue: the gate squeaks.")
			g.m.room("And one in garden: the lamp flickers.")
			asked(t, call("g-1", gate), "the gate")
			filedNow(t, call("l-1", lamp), "the lamp")
			g.m.wispr("Filed as GARDEN-1.")
			g.m.room(bare)
			call("g-2", gate)
		}, 1},
		{"control: one question in the voice's words, and Yes.", func(t *testing.T, g *standsRig, call func(id, title string) Result) {
			g.m.room("Wispr, file an issue: the gate squeaks.")
			asked(t, call("g-1", gate), "the gate")
			g.m.wispr("Shall I put it in GARDEN then?")
			g.m.room("Yes.")
			call("g-2", gate)
		}, 1},
		{"control: two calls at once, the unit's question word for word, and Yes.", func(t *testing.T, g *standsRig, call func(id, title string) Result) {
			g.m.room("Wispr, file two issues: the gate squeaks, and the lamp flickers.")
			asked(t, call("g-1", gate), "the gate")
			asked(t, call("l-1", lamp), "the lamp")
			g.m.wispr("Do you mean the GARDEN project?")
			g.m.room("Yes.")
			call("g-2", gate)
			call("l-2", lamp)
		}, 1},
		{"control: the lamp filed, later the gate's question in the voice's words, and Yes.", func(t *testing.T, g *standsRig, call func(id, title string) Result) {
			g.m.room("Wispr, file an issue in garden: the lamp flickers.")
			filedNow(t, call("l-1", lamp), "the lamp")
			g.m.wispr("Filed as GARDEN-1.")
			g.m.room("Wispr, file an issue: the gate squeaks.")
			asked(t, call("g-1", gate), "the gate")
			g.m.wispr("Should the gate go in GARDEN too?")
			g.m.room("Yes.")
			call("g-2", gate)
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandsRig(titleJudge, standsToAll)
			var last Result
			tc.steps(t, g, func(id, title string) Result {
				last = g.set.Run(context.Background(), g.m.call(id, "GARDEN", title))
				return last
			})
			if len(g.writer.issues) != tc.filed {
				t.Fatalf("filed %d, the last call %s; want %d", len(g.writer.issues), last.Output, tc.filed)
			}
		})
	}
}

// asked fails t unless r has the voice ask the room about GARDEN.
func asked(t *testing.T, r Result, what string) {
	t.Helper()
	if !strings.Contains(r.Output, "Do you mean the GARDEN project?") {
		t.Fatalf("%s: %s; want the question", what, r.Output)
	}
}

// filedNow fails t unless r filed.
func filedNow(t *testing.T, r Result, what string) {
	t.Helper()
	if r.Status != StatusOK {
		t.Fatalf("%s: %s (%s); want it filed", what, r.Output, r.Status)
	}
}
