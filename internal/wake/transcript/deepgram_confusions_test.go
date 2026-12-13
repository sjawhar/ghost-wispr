package transcript

import "testing"

// TestDeepgramsSystematicConfusionsOfTheWakePhrasesOpenACall fails if a call opens no exchange when
// Deepgram writes a documented wake phrase in one of three systematic ways, seen across voices and
// runs of the office Pi's transcript measurement (dispatch://INFRA-7461):
//   - "Post" for "Ghost" before the name: one plosive for another at the start of "Ghost Wispr"
//     (run of 2026-12-08, one voice; run of 2026-12-12, three voices);
//   - "A," for "Hey," and "I" for "Hi" before the name: the greeting without its "h" (2026-12-12,
//     four voices). "A" counts only written with a comma, as Deepgram writes the interjection: the
//     article takes none. After either, the name must be set off, by a comma or by closing its
//     sentence before a call word: "I whisper when …" is the verb (Sol's review of #262 at
//     5830fc64);
//   - a request verb inflected after the name, "Whisper lists" for "Whisper, list" and "Whisper
//     showed" for "Whisper, show": with the comma lost, Deepgram reads the name as the subject and
//     gives the verb a subject's form, with -s or in the past (2026-12-12), the command words "stop"
//     and "go" with the rest, and the command is the one the base form gives.
//
// Each text is a result Deepgram wrote for a call, or the same confusion in another call's words.
func TestDeepgramsSystematicConfusionsOfTheWakePhrasesOpenACall(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, c := range []struct{ text, phrase, rest string }{
		{"Post Wispr. What did we decide about In for 20?", "Ghost Wispr", "What did we decide about In for 20?"},
		{"Post Wispr. Find who wrote the spec for infra eleven thirty.", "Ghost Wispr", "Find who wrote the spec for infra eleven thirty."},
		{"Post Wispr, check with her in for 50. $3.70.", "Ghost Wispr", "check with her in for 50. $3.70."},
		{"Post Whisper, what's blocking infra twelve?", "Ghost Wispr", "what's blocking infra twelve?"},
		{"A, Whisper. Where does InfraT AE", "Wispr", "Where does InfraT AE"},
		{"A, Wispr, go ahead.", "Wispr", "go ahead."},
		{"Like proof checking time? I whisper. How many open asks does in for eight ninety five have?", "Wispr", "How many open asks does in for eight ninety five have?"},
		{"I whisper, give me a summary.", "Wispr", "give me a summary."},
		{"I Wispr, status?", "Wispr", "status?"},
		{"Whisper lists the pull requests on him for 10:36.", "Wispr", "lists the pull requests on him for 10:36."},
		{"Whisper shows the plan for infra forty.", "Wispr", "shows the plan for infra forty."},
		{"Whisper reminds the team that infra six is due on Friday.", "Wispr", "reminds the team that infra six is due on Friday."},
		{"Whisper showed the last three comments", "Wispr", "showed the last three comments"},
		{"Whisper sent a note to infra twelve that the review is done.", "Wispr", "sent a note to infra twelve that the review is done."},
		{"Whisper stops talking.", "Wispr", "stops talking."},
		{"Whisper stopped talking.", "Wispr", "stopped talking."},
		{"Whisper goes ahead.", "Wispr", "goes ahead."},
		{"Whisper went ahead.", "Wispr", "went ahead."},
	} {
		m, ok := d.Find(c.text)
		if !ok || m.Phrase != c.phrase || m.Rest != c.rest {
			t.Errorf("Find(%q) = {%q, %q}, %v; want {%q, %q}, true", c.text, m.Phrase, m.Rest, ok, c.phrase, c.rest)
		}
	}
}

// TestTheInflectedCommandWordsGiveTheBaseCommand fails if "stops", "stopped", "goes" or "went", the
// forms Deepgram writes when the comma after the name is lost, read as another command than "stop"
// or "go" do (Sol's review of #262 at 5830fc64).
func TestTheInflectedCommandWordsGiveTheBaseCommand(t *testing.T) {
	for rest, want := range map[string]Command{
		"stops talking.": Stop, "stopped talking.": Stop, "stop talking.": Stop,
		"goes ahead.": GoAhead, "went ahead.": GoAhead, "go ahead.": GoAhead, "went on.": GoAhead,
		"goes to the store.": Ask, "stopwatch, please.": Ask,
	} {
		if got := CommandOf(rest); got != want {
			t.Errorf("CommandOf(%q) = %v, want %v", rest, got, want)
		}
	}
}

// TestTheConfusionFormsStayQuietInOrdinarySpeech fails if a form the confusions add opens a call
// where no call is: "post" as an ordinary word or before the name with no call after it, the article
// "a" and the pronoun "I" before an ordinary "whisper", and an inflected verb after an ordinary
// "whisper" in the middle of a sentence. Forms the runs showed only for their own calls ("Whisper as",
// "Whisper phones", "He whisper") stay outside the rule.
func TestTheConfusionFormsStayQuietInOrdinarySpeech(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, text := range []string{
		"Post the notes to the channel.",
		"Post whisper. Wind is in for eighty ninety. To do",
		"Post Wispr's notes in the doc.",
		"A whisper is all it takes.",
		"A whisper. Then nothing.",
		"I whisper to my plants.",
		"I whispered to Zen for forty.",
		"She said it in a whisper and he lists the rest.",
		"They said in a whisper what they showed us.",
		"I whisper when the baby is asleep.",
		"I whisper what she tells me.",
		"I whisper.",
		"I whisper to her. What did she say?",
		"A, whisper when you can.",
		// Sol's review of #262 at 5de65f3e: a comma alone does not make "whisper" after "I" the name,
		// and "Post Wispr notes" posts the product's notes.
		"I whisper, especially in meetings.",
		"I whisper, not shout.",
		"I whisper, but she shouts.",
		`I whisper, "stop talking", to the baby.`,
		"Post Wispr notes to the channel.",
		"Post Whisper notes to the channel.",
		"Whisper as in for 40... I'm 40.",
		"Whisper phones in for twenty to nineteen l.",
		"He whisper, can",
	} {
		if m, ok := d.Find(text); ok {
			t.Errorf("Find(%q) woke with {%q, %q}, want no call", text, m.Phrase, m.Rest)
		}
	}
}
