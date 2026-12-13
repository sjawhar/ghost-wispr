package transcript

import "testing"

// TestDeepgramsSpellingsOfAGreetingAndARequestOpenACall fails if a call opens no exchange when
// Deepgram writes "Hi" as "High", or "summarize" as "summarizing": each text is a result Deepgram
// wrote for a call of the office Pi's transcript run of 2026-12-08 (dispatch://INFRA-7461), in
// which "High Whisper" lost two calls and "Whisper summarizing" one. "High" is how Deepgram spells
// the greeting "Hi", so it is an opener that addresses someone, as "hi" is; "summarizing" and
// "summarising" ask for a summary as "summarize" does.
func TestDeepgramsSpellingsOfAGreetingAndARequestOpenACall(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, c := range []struct{ text, rest string }{
		{"High Whisper, it held the", "it held the"},
		{"High Whisper tell the team that infra eighteen six two is done.", "tell the team that infra eighteen six two is done."},
		{"High Whisper.", ""},
		{"High Whisper. When was in for 2440 last updated?", "When was in for 2440 last updated?"},
		{"High, Whisper. Remind me what Infra eighty two fifty two is about.", "Remind me what Infra eighty two fifty two is about."},
		// "High" addresses someone: after it, the name that closes its sentence is a call whatever
		// follows, as after "Hi" (addressOpeners).
		{"High Whisper. It held the", "It held the"},
		{"Whisper summarizing for $97.70. Six for me.", "summarizing for $97.70. Six for me."},
		{"Whisper summarizing for $53.94 for me.", "summarizing for $53.94 for me."},
		{"Whisper summarising infra twelve for me.", "summarising infra twelve for me."},
	} {
		m, ok := d.Find(c.text)
		if !ok || m.Phrase != "Wispr" || m.Rest != c.rest {
			t.Errorf("Find(%q) = {%q, %q}, %v; want {\"Wispr\", %q}, true", c.text, m.Phrase, m.Rest, ok, c.rest)
		}
	}
}

// TestHighAndSummarizingStayQuietWithoutTheName fails if "high" or "summarizing" opens a call
// where no name follows as a call's: the office's own uses of "high" that Deepgram wrote in the
// background of the run of 2026-12-08 (the Pi's recordings of 2026-11-16 to 2026-11-24), its one
// use of "summarized" in the Pi's transcripts to 2026-12-08, uses of "summarizing" in ordinary
// speech (the office's transcripts hold none), and "high" before an ordinary "whisper" that opens
// no sentence. "He" for "Hey", which Deepgram also wrote for a greeting in that run, stays outside
// the rule: "he" opens ordinary sentences. ("Post" for "Ghost" opens a call since the run of
// 2026-12-12: TestDeepgramsSystematicConfusionsOfTheWakePhrasesOpenACall.)
func TestHighAndSummarizingStayQuietWithoutTheName(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, text := range []string{
		"Great. That's a high level question then. Do we believe that we",
		"I think it's very high.",
		"high infra or low infra or something. And so this... Yeah.",
		"high level priority break into that. Why is this important?",
		"Like, high... Able to reason about more connected graphs.",
		"Okay. So let's talk about the high level",
		"I'm... I don't have high confidence in it yet, but I",
		"To be fair, I've summarized it as model gateway.",
		"I was summarizing it for her.",
		"Summarizing the meeting takes a minute.",
		"She said it in a high whisper.",
		"He whispered, can you give me the latest warning for seven forty four?",
		"He whisper, can",
	} {
		if m, ok := d.Find(text); ok {
			t.Errorf("Find(%q) woke with {%q, %q}, want no call", text, m.Phrase, m.Rest)
		}
	}
}
