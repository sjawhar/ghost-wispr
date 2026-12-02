package concierge

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// keyReads is how many times r read issue key.
func keyReads(r *rig, key string) int {
	return len(slices.DeleteFunc(r.records.calls(), func(k string) bool { return k != key }))
}

// TestAKeyReadThatNamedTheIssueIsReused: once the read ahead of a key named
// its issue, a turn that says more words reads the key not again, ahead or
// in the answer, and searches nothing.
func TestAKeyReadThatNamedTheIssueIsReused(t *testing.T) {
	r := newRig(t)
	voiceIssue(r)
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12 on the realtime voice")
	eventually(t, "the read of ABC-12", func() bool { return keyReads(r, "ABC-12") >= 1 })
	time.Sleep(100 * time.Millisecond)
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12 on the realtime voice rollout")
	time.Sleep(100 * time.Millisecond)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress."))}}
	answerTurn(t, r, "what about ABC-12 on the realtime voice rollout today")
	if reads, searched := keyReads(r, "ABC-12"), len(r.records.searches()); reads != 1 || searched != 0 {
		t.Errorf("ABC-12 read %d times, %d searches; want the first read alone", reads, searched)
	}
}

// TestAKeyReadIsNotStartedAgainWhileItRuns (found in review on 2026-11-24):
// each word changed the read-ahead's target, which then cancelled the key's
// read under way and read the key again. It fails if words said while a key
// is read read it again, or the answer does once that read named the issue.
func TestAKeyReadIsNotStartedAgainWhileItRuns(t *testing.T) {
	r := newRig(t)
	voiceIssue(r)
	release := make(chan struct{})
	r.records.mu.Lock()
	r.records.block, r.records.blockKey = release, "ABC-12"
	r.records.mu.Unlock()
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12 on the realtime voice")
	eventually(t, "the read of ABC-12", func() bool { return keyReads(r, "ABC-12") == 1 })
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12 on the realtime voice rollout")
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12 on the realtime voice rollout today")
	time.Sleep(100 * time.Millisecond)
	got := keyReads(r, "ABC-12")
	close(release)
	if got != 1 {
		t.Fatalf("ABC-12 read %d times while the words came, want the first read alone", got)
	}
	time.Sleep(100 * time.Millisecond)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress."))}}
	answerTurn(t, r, "what about ABC-12 on the realtime voice rollout today")
	if got, searched := keyReads(r, "ABC-12"), len(r.records.searches()); got != 1 || searched != 0 {
		t.Errorf("ABC-12 read %d times, %d searches; want the read-ahead's read alone", got, searched)
	}
}

// TestAKeyThatNamesNoIssueIsReadOnce (found in review on 2026-11-24): the
// read ahead of a key reads the key once; once it named no issue, the turn's
// later words and its answer read it not again.
func TestAKeyThatNamesNoIssueIsReadOnce(t *testing.T) {
	r := newRig(t)
	voiceIssue(r)
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-99 on the realtime voice")
	eventually(t, "the key's read", func() bool { return keyReads(r, "ABC-99") >= 1 })
	time.Sleep(100 * time.Millisecond)
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-99 on the realtime voice rollout")
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-99 on the realtime voice rollout today")
	time.Sleep(150 * time.Millisecond)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("Nothing is known."))}}
	answerTurn(t, r, "what about ABC-99 on the realtime voice rollout today")
	if got := keyReads(r, "ABC-99"); got != 1 {
		t.Errorf("ABC-99 read %d times; want the read-ahead's one", got)
	}
}

// TestAFailedKeyReadIsReadAgain (found in review on 2026-11-24): a key's read
// that Dispatch did not answer found no issue only because it failed. The
// answer reads the key again; the read-ahead does not, for each word, while
// Dispatch fails. It fails if the answer gives the model the failed read in
// place of reading the key again, or later words read it ahead again.
func TestAFailedKeyReadIsReadAgain(t *testing.T) {
	r := newRig(t)
	voiceIssue(r)
	r.records.mu.Lock()
	r.records.err = fmt.Errorf("%w: dial tcp: connection refused", dispatch.ErrUnreachable)
	r.records.mu.Unlock()
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12 on the realtime voice")
	eventually(t, "the failed read of ABC-12", func() bool { return keyReads(r, "ABC-12") >= 1 })
	time.Sleep(100 * time.Millisecond)
	failed := keyReads(r, "ABC-12")
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12 on the realtime voice")
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12 on the realtime voice today")
	time.Sleep(100 * time.Millisecond)
	if got := keyReads(r, "ABC-12"); got != failed {
		t.Fatalf("ABC-12 read %d times ahead after its read failed (%d before); want no more", got, failed)
	}
	r.records.mu.Lock()
	r.records.err = nil
	r.records.mu.Unlock()
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress."))}}
	spoken := answerTurn(t, r, "what about ABC-12 on the realtime voice today")
	if got := keyReads(r, "ABC-12"); got <= failed || !strings.Contains(promptOf(t, r.model), "Realtime voice") || len(spoken) == 0 || spoken[0].text != "ABC-12 is in progress." {
		t.Errorf("ABC-12 read %d times (%d before), spoken %+v; want the key read again, its record given to the model and answered", got, failed, spoken)
	}
}

// TestAnAnswerWaitsForTheKeyReadUnderWay (found in review on 2026-11-24): a
// final turn that comes while the read ahead of its key still runs waits for
// that read, within namedWait. It fails if the answer reads the key again,
// or searches.
func TestAnAnswerWaitsForTheKeyReadUnderWay(t *testing.T) {
	r := newRig(t)
	voiceIssue(r)
	release := make(chan struct{})
	r.records.mu.Lock()
	r.records.block, r.records.blockKey = release, "ABC-12"
	r.records.mu.Unlock()
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12 on the realtime voice")
	eventually(t, "the read of ABC-12", func() bool { return keyReads(r, "ABC-12") == 1 })
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(release)
	}()
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress."))}}
	answerTurn(t, r, "what about ABC-12 on the realtime voice rollout today")
	if got, searched := keyReads(r, "ABC-12"), len(r.records.searches()); got != 1 || searched != 0 || !strings.Contains(promptOf(t, r.model), "Realtime voice") {
		t.Errorf("ABC-12 read %d times, %d searches; want the read-ahead's read alone, given to the model", got, searched)
	}
}

// TestAVendorsWordingTakesTheUnitsKeyRead (found in review on 2026-11-24):
// the unit's own transcript of the turn named a key whose read named its
// issue; a vendor's wording that leaves the key out takes that read, since
// the model reads the room's finals (Exchange.Finals, as the Supervisor
// sets them). It fails if the answer searches, reads the key again, or gives
// the model no record of it.
func TestAVendorsWordingTakesTheUnitsKeyRead(t *testing.T) {
	const unit = "what about ABC-12 on the realtime voice"
	r := newRig(t)
	voiceIssue(r)
	r.exchange.AskerTurn, r.exchange.Finals = unit, unit
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12")
	eventually(t, "the read of ABC-12", func() bool { return keyReads(r, "ABC-12") >= 1 })
	time.Sleep(100 * time.Millisecond)
	r.concierge.Heard(context.Background(), &r.exchange, unit)
	time.Sleep(50 * time.Millisecond)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress."))}}
	answerTurn(t, r, "What's happening with the real-time voice?")
	if got, searched := keyReads(r, "ABC-12"), len(r.records.searches()); got != 1 || searched != 0 || !strings.Contains(promptOf(t, r.model), "Realtime voice") {
		t.Errorf("ABC-12 read %d times, %d searches; want the read-ahead's read alone, given to the model", got, searched)
	}
}

// TestAVendorsKeysAreReadOverTheUnits (found in review on 2026-11-24): the
// unit heard one key, whose read named its issue, and the vendor's wording
// names another. It fails if the answer does not read the vendor's key.
func TestAVendorsKeysAreReadOverTheUnits(t *testing.T) {
	const unit = "what about ABC-12 on the realtime voice"
	r := newRig(t)
	voiceIssue(r)
	r.exchange.AskerTurn = unit
	r.concierge.Heard(context.Background(), &r.exchange, unit)
	eventually(t, "the read of ABC-12", func() bool { return slices.Contains(r.records.calls(), "ABC-12") })
	time.Sleep(100 * time.Millisecond)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-13 is done."))}}
	answerTurn(t, r, "What about ABC-13 on the real-time voice?")
	if !slices.Contains(r.records.calls(), "ABC-13") {
		t.Errorf("issue reads %q, want the vendor's ABC-13 read", r.records.calls())
	}
}

// TestTheWordsAnAnswerTookAreNotReadAhead (found in review on 2026-11-24):
// voices B and C tell the Concierge the unit's final words while it answers.
// It fails if words an answer already took start a read once that answer
// began: no one uses it, and a key read again could answer the next turn
// about the issue before.
func TestTheWordsAnAnswerTookAreNotReadAhead(t *testing.T) {
	const turn = "what about ABC-12 on the realtime voice"
	r := newRig(t)
	voiceIssue(r)
	r.concierge.Heard(context.Background(), &r.exchange, turn)
	eventually(t, "the read of ABC-12", func() bool { return keyReads(r, "ABC-12") >= 1 })
	time.Sleep(100 * time.Millisecond)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress."))}}
	answerTurn(t, r, turn)
	r.concierge.Heard(context.Background(), &r.exchange, turn)
	time.Sleep(200 * time.Millisecond)
	if got := keyReads(r, "ABC-12"); got != 1 {
		t.Errorf("ABC-12 read %d times, want the read-ahead's read alone", got)
	}
}

// TestASearchKeepsWithinDispatchsLimits: Dispatch refuses a search of fewer
// than 2 or more than 1000 characters with a 400, which the room would hear
// as Dispatch out of reach. It fails if a query of one character is
// searched, or a search is sent more than 1000 characters or cut inside a
// word.
func TestASearchKeepsWithinDispatchsLimits(t *testing.T) {
	for _, query := range []string{"x", " a ", ""} {
		r := newRig(t)
		result := r.run(t, "search_issues", map[string]string{"query": query})
		r.records.mu.Lock()
		searched := len(r.records.queries) + len(r.records.kwQueries)
		r.records.mu.Unlock()
		if result["error"] == nil || searched != 0 {
			t.Errorf("%q: %v, %d searches; want none, and the model told to say what to search", query, result, searched)
		}
	}
	words := make([]string, 120)
	for i := range words {
		words[i] = fmt.Sprintf("workword%03d", i)
	}
	long := strings.Join(words, " ")
	r := newRig(t)
	r.run(t, "search_issues", map[string]string{"query": long})
	full, kw := sentQueries(r)
	for _, sent := range append(full, kw...) {
		if len(sent) > 1000 || !strings.HasPrefix(long, sent+" ") {
			t.Errorf("sent %d characters, %q…; want at most 1000, cut between words", len(sent), sent[:min(len(sent), 40)])
		}
	}
	if len(full) != 1 || len(kw) != 1 {
		t.Errorf("full %d, keyword %d searches; want one of each", len(full), len(kw))
	}
}

// TestAnAnswerTakesNoReadOfTheAnswerBefore: an answer takes its read-ahead's
// reading; a later answer in the exchange reuses only a read made since. It
// fails if the same question asked again is answered from the read the
// answer before took.
func TestAnAnswerTakesNoReadOfTheAnswerBefore(t *testing.T) {
	r := newRig(t)
	voiceIssue(r)
	r.concierge.Heard(context.Background(), &r.exchange, "what about ABC-12")
	eventually(t, "the read of ABC-12", func() bool { return keyReads(r, "ABC-12") == 1 })
	time.Sleep(100 * time.Millisecond)
	r.model.turns = [][]*genai.GenerateContentResponse{{chunk(text("ABC-12 is in progress."))}, {chunk(text("ABC-12 is in progress."))}}
	answerTurn(t, r, "what about ABC-12")
	r.exchange.Turn++ // the next turn, as the Supervisor numbers it
	answerTurn(t, r, "what about ABC-12")
	if got := keyReads(r, "ABC-12"); got != 2 {
		t.Errorf("ABC-12 read %d times, want the read-ahead's and the second answer's", got)
	}
}

// TestAPersonNamedFirstStaysInTheQuestion (Sol's review of #192 at
// 4e52421): a query may open with a person's name ("Miss Burr fixed the
// realtime voice"). It fails if a search loses the name: search_issues sends
// both of Dispatch's searches the model's words as it gave them, its spaces
// joined.
func TestAPersonNamedFirstStaysInTheQuestion(t *testing.T) {
	for _, tc := range []struct{ query, sent string }{
		{"Miss Burr fixed the realtime voice. What changed?", "Miss Burr fixed the realtime voice. What changed?"},
		{"Mister  Lopez fixed the realtime voice.", "Mister Lopez fixed the realtime voice."},
		{" What did Miss Murray say about the realtime voice? ", "What did Miss Murray say about the realtime voice?"},
	} {
		r := newRig(t)
		r.run(t, "search_issues", map[string]string{"query": tc.query})
		if full, kw := sentQueries(r); !slices.Equal(full, []string{tc.sent}) || !slices.Equal(kw, []string{tc.sent}) {
			t.Errorf("search_issues(%q): full %q, keyword %q; want %q for both", tc.query, full, kw, tc.sent)
		}
	}
}

// sentQueries is a copy of the queries of the full and the keyword searches
// made, once each was made or 2 s passed: search_issues answers with a full
// search that came first and leaves the keyword search to finish by itself.
func sentQueries(r *rig) (full, kw []string) {
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		r.records.mu.Lock()
		full, kw = slices.Clone(r.records.queries), slices.Clone(r.records.kwQueries)
		r.records.mu.Unlock()
		if len(full) > 0 && len(kw) > 0 || time.Now().After(deadline) {
			return full, kw
		}
	}
}
