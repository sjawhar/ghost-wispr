package transcript

import "testing"

// TestNameAloneOpensACall fails if the name, said as a sentence of its own after at most one
// opener ("Hey, Whisper."), does not open a call when the next sentence asks for something that is
// not a question: R4 of dispatch://INFRA-4592 opens an exchange when the name opens a sentence,
// after at most one opener such as "hey". Each text is the first result Deepgram wrote for one of
// the 19 calls "Hey Whisper, summarize infra sixty-four twenty for me." that the office Pi's run of
// 2026-12-06 missed, in a replay of that run's calls (dispatch://INFRA-4623).
func TestNameAloneOpensACall(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, c := range []struct{ text, rest string }{
		{"Hey, Whisper. Summarizing for six to four twenty for me.", "Summarizing for six to four twenty for me."},
		{"Hey, Whisper. Summarizing for 60, four twenty for me.", "Summarizing for 60, four twenty for me."},
		{"Hey, Whisper. Summarize in for 60.", "Summarize in for 60."},
		{"Hey, Whisper. Summarize in for 60, $4.20 for me.", "Summarize in for 60, $4.20 for me."},
		{"Hey, Whisper. Summarize in for 60. $4.20 for me.", "Summarize in for 60. $4.20 for me."},
		{"Hey, Whisper. Some Ryzen for six to four twenty for me.", "Some Ryzen for six to four twenty for me."},
		{"Hey, Whisper. Summarizing for $64.20", "Summarizing for $64.20"},
		{"Hey, Whisper. Summarize in for 60, four twenty for me.", "Summarize in for 60, four twenty for me."},
		{"Hey, Whisper. Summarize in for 60. $4.20 for me.", "Summarize in for 60. $4.20 for me."},
		{"Hey, Whisper. Summarizing for $64.20", "Summarizing for $64.20"},
		{"Hey, Whisper. Summarizing for $64.20", "Summarizing for $64.20"},
		{"Hey, Whisper. Summarize in for $64.20", "Summarize in for $64.20"},
		{"Hey, Whisper. Summarizing for 60. Four twenty for me.", "Summarizing for 60. Four twenty for me."},
		{"Hey, Whisper. Summarizing for 60. Four twenty for me.", "Summarizing for 60. Four twenty for me."},
		{"Hey, Whisper. Summarizing for 60. $4.20 for me.", "Summarizing for 60. $4.20 for me."},
		{"Hey, Whisper. Some rising for $64.20", "Some rising for $64.20"},
		{"Hey, Whisper. Summarize in for $64.20", "Summarize in for $64.20"},
		{"Hey, Whisper. Summarize in for sixty, 04:20 for me.", "Summarize in for sixty, 04:20 for me."},
		{"Hey, Whisper. Summarize in for $64.20", "Summarize in for $64.20"},
		// With no opener, the name that closes its sentence counts before a request or a question:
		// the phrasings of the transcript corpus's calls.
		{"Whisper. Summarize infra 64 20 for me.", "Summarize infra 64 20 for me."},
		{"Whisper! Tell the team the build is green.", "Tell the team the build is green."},
		{"Whisper. Has anyone reviewed infra twelve oh nine yet?", "Has anyone reviewed infra twelve oh nine yet?"},
		{"Whisper. Which agent holds infra 77?", "Which agent holds infra 77?"},
		{"Whisper. Remind me what infra 12 is about.", "Remind me what infra 12 is about."},
		{"Whisper. List the blockers on infra 8.", "List the blockers on infra 8."},
		{"Whisper. Check whether infra 40 has a pull request.", "Check whether infra 40 has a pull request."},
		{"Whisper. Post a comment on infra 9 that we tested it.", "Post a comment on infra 9 that we tested it."},
		{"Whisper. Note that infra 31 needs a review.", "Note that infra 31 needs a review."},
		{"Okay, Whisper. Give me the open questions on infra 5.", "Give me the open questions on infra 5."},
		{"Hi, Whisper.", ""},
	} {
		m, ok := d.Find(c.text)
		if !ok || m.Phrase != "Wispr" || m.Rest != c.rest {
			t.Errorf("Find(%q) = {%q, %q}, %v; want {\"Wispr\", %q}, true", c.text, m.Phrase, m.Rest, ok, c.rest)
		}
	}
}

// TestOrdinaryUsesOfTheWordStayQuiet fails if the word "whisper", or a mention of the product, opens
// a call where it does not open a sentence as the name: the sentences of the transcript corpus's
// position-off control, and what Deepgram wrote for the office's ordinary uses in its recordings of
// 2026-11-16 to 2026-12-05 (the sessions' transcripts, and a replay of the corpus's background).
func TestOrdinaryUsesOfTheWordStayQuiet(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, text := range []string{
		"Whisper it quietly.",
		"She said it in a whisper.",
		"Whisper the answer to me before the bell.",
		"He could only answer in a whisper.",
		"I'm currently not able to pull up Ghost Whisper on the Telenet, though, in my browser.",
		"I'm currently not able to pull up Ghost Wispr on the tail end, though, in my browser.",
		"I think this this Whisper.",
		"From Ghost Wispr.",
		"They actually get compiled I'm pretty sure, and Whisper will double check me on all this.",
		"Tell the PI agent working on Ghost Whisper that the green flashing light doesn't ever seem to go off and that there's a bug.",
		"Just ask your agents to grab it from Ghost Wispr.",
		"The... Those whisper? Yeah.",
		"I don't know what we call it. It's going to Wispr. Oh, Ghost Wispr. Okay.",
		// With no opener, the name that closes its sentence before words that neither ask nor
		// request is the office's misheard final of 2026-11-27: the Supervisor holds the exchange
		// for a request (internal/voice, misheardHold), so it is no call.
		"Whisper. No. Oh, yeah,",
		"Whisper. They really are.",
		// After a filler that addresses nobody, the same.
		"So, whisper. It was nothing.",
		"Um, whisper. No.",
	} {
		if m, ok := d.Find(text); ok {
			t.Errorf("Find(%q) woke with {%q, %q}, want no call", text, m.Phrase, m.Rest)
		}
	}
}
