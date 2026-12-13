package voice

import "testing"

// TestAFinalWithPostWisprNotesKeepsTheCall fails if the request verb "Post" before the name in a
// noun-containing object is taken as a retained Ghost sound-alike. The interim opens the exchange at
// 0 s. In the final, Post begins at 0.2 s, Wispr at 0.7 s and notes at 0.9 s: Post and Wispr remain
// near their old positions, but "Post Wispr notes" is the request, not the name. It must reach the
// Concierge.
func TestAFinalWithPostWisprNotesKeepsTheCall(t *testing.T) {
	c := newFakeConcierge("fact")
	r := newRig(t, c)
	r.heard("Wispr, post Wispr notes to the channel.", false, false)
	r.waitSession()
	tr := transcriptOf("Post Wispr notes to the channel.", .2, true, true, 0)
	tr.Words[0].Start, tr.Words[0].End = .2, .35
	tr.Words[1].Start, tr.Words[1].End = .7, .85
	tr.Words[2].Start, tr.Words[2].End = .9, 1.05
	r.s.OnTranscript(&tr)
	if got := r.waitTurn(); got != "Post Wispr notes to the channel." {
		t.Fatalf("turn %q, want the final's request", got)
	}
}
