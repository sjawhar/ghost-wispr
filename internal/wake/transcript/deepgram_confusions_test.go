package transcript

import "testing"

// TestDeepgramsSystematicConfusionsOfTheWakePhrasesOpenACall fails if a call opens no exchange when
// Deepgram writes a documented wake phrase as "Post Wispr" for "Ghost Wispr", set off by a comma or
// sentence end, as it did across four voices and two office Pi transcript runs. It also covers the
// command forms after the name: "stops", "stopped", "goes" and "went". The h-dropped openers and
// request-verb inflections were removed after three reviews found ordinary speech they woke.
func TestDeepgramsSystematicConfusionsOfTheWakePhrasesOpenACall(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, c := range []struct{ text, phrase, rest string }{
		{"Post Wispr. What did we decide about In for 20?", "Ghost Wispr", "What did we decide about In for 20?"},
		{"Post Wispr. Find who wrote the spec for infra eleven thirty.", "Ghost Wispr", "Find who wrote the spec for infra eleven thirty."},
		{"Post Wispr, check with her in for 50. $3.70.", "Ghost Wispr", "check with her in for 50. $3.70."},
		{"Post Whisper, what's blocking infra twelve?", "Ghost Wispr", "what's blocking infra twelve?"},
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

// TestTheInflectedCommandWordsGiveTheBaseCommand fails if "stops", "stopped", "goes" or "went",
// the command forms Deepgram writes when it loses the comma after the name, read as another command.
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

// TestTheConfusionFormsStayQuietInOrdinarySpeech fails if a form the rule adds opens a call where no
// call is: "post" as an ordinary verb, an h-dropped greeting before an ordinary "whisper", request
// verbs and their inflections after an ordinary "whisper", or a product-name noun phrase. The forms
// dropped after reviews stay quiet too.
func TestTheConfusionFormsStayQuietInOrdinarySpeech(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, text := range []string{
		"Post the notes to the channel.",
		"Post whisper. Wind is in for eighty ninety. To do",
		"Post Wispr's notes in the doc.",
		"Post Wispr notes to the channel.",
		"Post Whisper notes to the channel.",
		"Post Wispr, Otter, and Teams in the comparison table.",
		"Post Whisper, not Otter, in the comparison doc.",
		"Post Wispr, please, to the channel.",
		"Post Wispr, which is our dictation app, in the comparison doc.",
		"Post Wispr, Read AI, and Otter in the comparison table.",
		"A whisper is all it takes.", "A whisper. Then nothing.", "A, whisper when you can.",
		"I whisper to my plants.", "I whispered to Zen for forty.", "I whisper when the baby is asleep.",
		"I whisper what she tells me.", "I whisper.", "I whisper to her. What did she say?",
		"I whisper, especially in meetings.", "I whisper, not shout.", "I whisper, but she shouts.",
		`I whisper, "stop talking", to the baby.`,
		"She said it in a whisper and he lists the rest.", "They said in a whisper what they showed us.",
		"Whisper notes are stored in the shared folder.",
		"Whisper goes offline when the network drops.",
		"Whisper went public last year.",
		"Whisper as in for 40... I'm 40.", "Whisper phones in for twenty to nineteen l.", "He whisper, can",
	} {
		if m, ok := d.Find(text); ok {
			t.Errorf("Find(%q) woke with {%q, %q}, want no call", text, m.Phrase, m.Rest)
		}
	}
}
