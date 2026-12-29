package storage

import (
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestASplitKeepsAnAnswerInSomeRowForEveryReader: a reader of the record
// while a said row is split finds the whole answer every time, in one row or
// in two. Between a shortening and an insert of two writes the words are in
// no row at all, and a meeting's end that reads the record then counts none
// for a message the voice said, so it tells that message's agent nobody
// heard it. The test splits one row a round while a reader reads, and names
// the first reads whose rows of the round's speech do not hold the whole
// answer. The control is its own count: a round whose rows no read saw
// proves nothing, so too few such reads fail the test.
func TestASplitKeepsAnAnswerInSomeRowForEveryReader(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const session = "20261229120000"
	base := time.Now().UTC()
	if err := store.CreateSession(session, base); err != nil {
		t.Fatal(err)
	}
	const first, second = "One moment. ", "The bridge is ready."
	const rounds = 150
	whole := strings.TrimSpace(first + second)

	// round is the speech whose row is stored and may be splitting now; 0
	// before the first row of the test is stored.
	var round atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var reads, seen int
	var lost []string
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			r := round.Load()
			items, err := store.VoiceItems(session)
			if err != nil || r == 0 {
				continue
			}
			var joined strings.Builder
			rows := 0
			for i := range items {
				if items[i].Speech == r && items[i].Kind == "said" {
					joined.WriteString(items[i].Text)
					rows++
				}
			}
			mu.Lock()
			reads++
			if rows > 0 {
				seen++
				if got := strings.TrimSpace(joined.String()); got != whole && len(lost) < 3 {
					lost = append(lost, got)
				}
			}
			mu.Unlock()
		}
	}()

	for i := range rounds {
		speech := uint64(i + 1)
		from := base.Add(time.Duration(i) * time.Second)
		to := from.Add(time.Second)
		id, inserted, err := store.AddVoiceItem(VoiceItem{SessionID: session, Exchange: i + 1, At: from,
			HeardFrom: &from, HeardTo: &to, Kind: "said", Text: first + second, Speech: speech})
		if err != nil || !inserted {
			t.Fatalf("store the row of round %d: inserted %v, %v", i, inserted, err)
		}
		round.Store(speech)
		mid := from.Add(500 * time.Millisecond)
		changed, added, err := store.SplitSaidRow(SaidRowChange{ID: id, Text: first},
			[]VoiceItem{{SessionID: session, Exchange: i + 1, At: mid, HeardFrom: &mid, HeardTo: &to,
				Kind: "said", Text: second, Speech: speech}})
		if err != nil || !changed || len(added) != 1 {
			t.Fatalf("split round %d: changed %v, added %d, %v", i, changed, len(added), err)
		}
	}
	close(stop)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("the reader read the record %d times during %d splits, %d of those reads with the round's rows stored", reads, rounds, seen)
	if seen < rounds {
		t.Fatalf("control: only %d reads saw a round's rows during %d splits, too few to catch a split under way", seen, rounds)
	}
	if len(lost) > 0 {
		t.Errorf("%d reads found the round's words in no whole answer, the first %q, want %q in one row or in two", len(lost), lost[0], whole)
	}
}

// TestASplitOfARowThatIsGoneReportsNoChange: a split that only rewrites a
// row's text, with no decision to make, must report changed false when the
// row is not there to take it. The loop announces an answer on a change it
// made (writeSplitRows), and a row a deletion erased holds no answer to
// announce. The control is the same split of a row that is there, which
// reports changed true.
func TestASplitOfARowThatIsGoneReportsNoChange(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const session = "20261229130000"
	base := time.Now().UTC()
	if err := store.CreateSession(session, base); err != nil {
		t.Fatal(err)
	}
	to := base.Add(time.Second)
	id, inserted, err := store.AddVoiceItem(VoiceItem{SessionID: session, Exchange: 1, At: base,
		HeardFrom: &base, HeardTo: &to, Kind: "said", Text: "One moment. The bridge is ready.", Speech: 907})
	if err != nil || !inserted {
		t.Fatalf("store the row: inserted %v, %v", inserted, err)
	}
	mid := base.Add(500 * time.Millisecond)
	rest := []VoiceItem{{SessionID: session, Exchange: 1, At: mid, HeardFrom: &mid, HeardTo: &to,
		Kind: "said", Text: "The bridge is ready.", Speech: 907}}
	changed, _, err := store.SplitSaidRow(SaidRowChange{ID: id, Text: "One moment. "}, rest)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Errorf("control: the split of a row that is there reports no change")
	}
	gone := []VoiceItem{{SessionID: session, Exchange: 2, At: mid, HeardFrom: &mid, HeardTo: &to,
		Kind: "said", Text: "The bridge is ready.", Speech: 908}}
	changed, _, err = store.SplitSaidRow(SaidRowChange{ID: id + 10_000, Text: "One moment. "}, gone)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Errorf("the split of a row that is not in the record reports a change, so the loop would announce an answer whose row is gone")
	}
}
