package storage

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestASplitWhoseInsertIsRefusedLeavesTheRowWhole: a split whose shortening
// goes through and whose insert of the rest is refused, because a segment
// deletion erased that span, must leave the record exactly as it was. The
// whole point of the one transaction is that the record never holds the
// shortened row without the rest: a meeting's end that read the record then
// would count no row for the words the voice said and tell their agent
// nobody heard them, and no later write would put them back. The control is
// the same split with no erasure, which shortens the row and stores the
// rest.
func TestASplitWhoseInsertIsRefusedLeavesTheRowWhole(t *testing.T) {
	const whole = "One moment. The bridge is ready."
	const first, second = "One moment. ", "The bridge is ready."
	for _, erased := range []bool{true, false} {
		name := "the insert of the rest is refused"
		if !erased {
			name = "control: nothing refuses the insert"
		}
		t.Run(name, func(t *testing.T) {
			store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			const session = "20261229140000"
			base := time.Now().UTC()
			if err := store.CreateSession(session, base); err != nil {
				t.Fatal(err)
			}
			to := base.Add(time.Second)
			id, inserted, err := store.AddVoiceItem(VoiceItem{SessionID: session, Exchange: 1, At: base,
				HeardFrom: &base, HeardTo: &to, Kind: "said", Text: whole, Speech: 907})
			if err != nil || !inserted {
				t.Fatalf("control: the row the split shortens is not in the record: inserted %v, %v", inserted, err)
			}
			mid := base.Add(500 * time.Millisecond)
			if erased {
				if _, err := store.DB().Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES(?, ?, ?)`,
					session, recordTime(mid), recordTime(to)); err != nil {
					t.Fatal(err)
				}
			}
			rest := []VoiceItem{{SessionID: session, Exchange: 1, At: mid, HeardFrom: &mid, HeardTo: &to,
				Kind: "said", Text: second, Speech: 907}}
			changed, added, err := store.SplitSaidRow(SaidRowChange{ID: id, Text: first}, rest)
			items, readErr := store.VoiceItems(session)
			if readErr != nil {
				t.Fatal(readErr)
			}
			var said []string
			for i := range items {
				if items[i].Kind == "said" {
					said = append(said, items[i].Text)
				}
			}
			t.Logf("erased %v: the split reports changed %v, added %d, err %v; the record holds %q",
				erased, changed, len(added), err, said)
			if erased {
				if !errors.Is(err, ErrVoiceItemErased) {
					t.Fatalf("control: the insert of a span a deletion erased was not refused: %v", err)
				}
				if changed || len(added) != 0 {
					t.Errorf("a refused split reports changed %v and %d rows added, want no change and none", changed, len(added))
				}
				if len(said) != 1 || said[0] != whole {
					t.Errorf("a refused split left the record %q, want the one row it had, %q: the words the voice said are in no row", said, whole)
				}
				return
			}
			if err != nil || !changed || len(added) != 1 {
				t.Fatalf("control: the split reports changed %v, added %d, %v", changed, len(added), err)
			}
			if len(said) != 2 || said[0] != first || said[1] != second {
				t.Errorf("control: the split left the record %q, want %q and %q", said, first, second)
			}
		})
	}
}

// TestASplitOfTheSameRowTwiceReportsTheChangeItMade: the same split run
// twice over one row. The second run finds the row with the text the first
// left, so it takes the change again and reports it; what it must not do is
// report a change for a row that is gone. This pins what "changed" means
// for the loop's announcement (writeSplitRows): the row took the change.
func TestASplitOfTheSameRowTwiceReportsTheChangeItMade(t *testing.T) {
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const session = "20261229150000"
	base := time.Now().UTC()
	if err := store.CreateSession(session, base); err != nil {
		t.Fatal(err)
	}
	to := base.Add(time.Second)
	id, inserted, err := store.AddVoiceItem(VoiceItem{SessionID: session, Exchange: 1, At: base,
		HeardFrom: &base, HeardTo: &to, Kind: "said", Text: "One moment. The bridge is ready.", Speech: 907})
	if err != nil || !inserted {
		t.Fatalf("control: the row is not in the record: inserted %v, %v", inserted, err)
	}
	mid := base.Add(500 * time.Millisecond)
	rest := func() []VoiceItem {
		return []VoiceItem{{SessionID: session, Exchange: 1, At: mid, HeardFrom: &mid, HeardTo: &to,
			Kind: "said", Text: "The bridge is ready.", Speech: 907}}
	}
	for run := 1; run <= 2; run++ {
		changed, added, err := store.SplitSaidRow(SaidRowChange{ID: id, Text: "One moment. "}, rest())
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if !changed || len(added) != 1 {
			t.Errorf("run %d of the same split reports changed %v and %d rows added, want the change it made and one row", run, changed, len(added))
		}
	}
	items, err := store.VoiceItems(session)
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for i := range items {
		if items[i].Kind == "said" {
			said = append(said, items[i].Text)
		}
	}
	t.Logf("after two runs of the same split the record holds %q", said)
	if len(said) != 3 {
		t.Errorf("two runs of the same split left %d said rows, %q: the second run's insert is not the first's", len(said), said)
	}
}
