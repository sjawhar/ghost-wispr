//go:build testhooks

package prtext

// Reads counts what CitedIssues read of a Body: its passes over the text, the spans it was handed
// and their length in all, and the longest of them.
type Reads struct {
	Passes, Spans, Handed, Longest int
}

type bodyReads struct{ into *Reads }

func (r bodyReads) pass() {
	if r.into != nil {
		r.into.Passes++
	}
}

func (r bodyReads) span(length int) {
	if r.into != nil {
		r.into.Spans++
		r.into.Handed += length
		r.into.Longest = max(r.into.Longest, length)
	}
}

func countedBody(text string, reads *Reads) Body {
	return Body{text: text, reads: bodyReads{into: reads}}
}
