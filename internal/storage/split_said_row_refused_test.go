package storage

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// splitRig is a store with one session and one said row that a split
// shortens: "One moment. The bridge is ready. Anything else?", spoken from
// base for three seconds, pending if pending.
type splitRig struct {
	store   *SQLiteStore
	session string
	base    time.Time
	id      int64
}

const splitWhole = "One moment. The bridge is ready. Anything else?"

func newSplitRig(t *testing.T, session string, pending bool) *splitRig {
	t.Helper()
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	base := time.Now().UTC()
	if err := store.CreateSession(session, base); err != nil {
		t.Fatal(err)
	}
	to := base.Add(3 * time.Second)
	status := ""
	if pending {
		status = VoiceDeliveryPending
	}
	id, inserted, err := store.AddVoiceItem(VoiceItem{SessionID: session, Exchange: 1, At: base,
		HeardFrom: &base, HeardTo: &to, Kind: "said", Text: splitWhole, Status: status, Speech: 907})
	if err != nil || !inserted {
		t.Fatalf("control: the row the split shortens is not in the record: inserted %v, %v", inserted, err)
	}
	return &splitRig{store: store, session: session, base: base, id: id}
}

// at is the point seconds after base.
func (r *splitRig) at(seconds float64) time.Time {
	return r.base.Add(time.Duration(seconds * float64(time.Second)))
}

// rest is a rest row of the split, in exchange, heard from from to to
// seconds after base.
func (r *splitRig) rest(exchange int, text string, from, to float64) VoiceItem {
	heardFrom, heardTo := r.at(from), r.at(to)
	return VoiceItem{SessionID: r.session, Exchange: exchange, At: heardFrom, HeardFrom: &heardFrom, HeardTo: &heardTo,
		Kind: "said", Text: text, Speech: 907}
}

// erase records a segment deletion of the span from from to to seconds
// after base, as a deletion does (voice_question_erasures).
func (r *splitRig) erase(t *testing.T, from, to float64) {
	t.Helper()
	if _, err := r.store.DB().Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES(?, ?, ?)`,
		r.session, recordTime(r.at(from)), recordTime(r.at(to))); err != nil {
		t.Fatal(err)
	}
}

// said is the text, status and exchange of each said row, as it came.
func (r *splitRig) said(t *testing.T) []string {
	t.Helper()
	items, err := r.store.VoiceItems(r.session)
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for i := range items {
		if items[i].Kind == "said" {
			said = append(said, items[i].Text+"/"+items[i].Status+"@"+string(rune('0'+items[i].Exchange)))
		}
	}
	slices.Sort(said)
	return said
}

// TestASplitWhoseInsertIsRefusedLeavesTheRowWhole: a split whose shortening
// goes through and whose insert of the rest SQLite refuses must leave the
// record exactly as it was. The whole point of the one transaction is that
// the record never holds the shortened row without the rest: a meeting's
// end that read the record then would count no row for the words the voice
// said and tell their agent nobody heard them. The refusal is a real
// SQLite trigger, as a full disk or a busy database refuses a write. The
// control is the same split with no trigger, which shortens the row and
// stores the rest.
func TestASplitWhoseInsertIsRefusedLeavesTheRowWhole(t *testing.T) {
	const first, second = "One moment. ", "The bridge is ready. Anything else?"
	for _, refused := range []bool{true, false} {
		name := "SQLite refuses the insert of the rest"
		if !refused {
			name = "control: nothing refuses the insert"
		}
		t.Run(name, func(t *testing.T) {
			r := newSplitRig(t, "20261229140000", false)
			if refused {
				if _, err := r.store.DB().Exec(`CREATE TEMP TRIGGER refuse_rest BEFORE INSERT ON voice_record WHEN NEW.kind = 'said'
					BEGIN SELECT RAISE(ABORT, 'refused insert of the rest'); END`); err != nil {
					t.Fatal(err)
				}
			}
			result, err := r.store.SplitSaidRow(SaidRowChange{ID: r.id, Text: first}, []VoiceItem{r.rest(1, second, 1, 3)})
			said := r.said(t)
			t.Logf("refused %v: the split reports %+v, err %v; the record holds %q", refused, result, err, said)
			if refused {
				if err == nil || !strings.Contains(err.Error(), "refused insert of the rest") {
					t.Fatalf("control: SQLite did not refuse the insert: %v", err)
				}
				if result.Changed || len(result.Rest) != 0 {
					t.Errorf("a refused split reports %+v, want no change and no row", result)
				}
				if want := []string{splitWhole + "/@1"}; !slices.Equal(said, want) {
					t.Errorf("a refused split left the record %q, want the one row it had, %q: the words the voice said are in no row", said, want)
				}
				return
			}
			if err != nil || !result.Changed || len(result.Rest) != 1 || !result.Rest[0].Inserted {
				t.Fatalf("control: the split reports %+v, %v", result, err)
			}
			if want := []string{first + "/@1", second + "/@1"}; !slices.Equal(said, want) {
				t.Errorf("control: the split left the record %q, want %q", said, want)
			}
		})
	}
}

// TestASplitMeetsAnErasureOfOneRestRowInTheSameWrite: a split with two rest
// rows, one of whose spans a segment deletion erased. The one write stores
// the shortening and the rest row that is not erased, and not the erased
// one; it fails none of them, as a refused write would leave the loop no
// atomic way to store the others. The control is the same split with no
// erasure.
func TestASplitMeetsAnErasureOfOneRestRowInTheSameWrite(t *testing.T) {
	const first, second, third = "One moment. ", "The bridge is ready.", " Anything else?"
	for _, erased := range []bool{true, false} {
		name := "a deletion erased the third row's span"
		if !erased {
			name = "control: nothing is erased"
		}
		t.Run(name, func(t *testing.T) {
			r := newSplitRig(t, "20261229143000", false)
			if erased {
				r.erase(t, 5, 6)
			}
			result, err := r.store.SplitSaidRow(SaidRowChange{ID: r.id, Text: first},
				[]VoiceItem{r.rest(2, second, 3, 4), r.rest(3, third, 5, 6)})
			said := r.said(t)
			t.Logf("erased %v: the split reports %+v, err %v; the record holds %q", erased, result, err, said)
			if err != nil {
				t.Fatalf("a split that meets an erasure failed: %v", err)
			}
			if !result.Changed || result.Undecided || len(result.Rest) != 2 || !result.Rest[0].Inserted || result.Rest[0].ID == 0 {
				t.Fatalf("the split reports %+v, want the change made and the second row stored", result)
			}
			want := []string{first + "/@1", second + "/@2", third + "/@3"}
			if erased {
				want = []string{first + "/@1", second + "/@2"}
				if result.Rest[1].Inserted || result.Rest[1].ID != 0 {
					t.Errorf("the split reports the erased row stored: %+v", result.Rest[1])
				}
			} else if !result.Rest[1].Inserted {
				t.Errorf("control: the split reports the third row not stored: %+v", result.Rest[1])
			}
			slices.Sort(want)
			if !slices.Equal(said, want) {
				t.Errorf("the split left the record %q, want %q", said, want)
			}
		})
	}
}

// TestASplitWhoseDecisionSpanIsErasedDecidesTheRowUnknownWhereItIs: a split
// that decides a pending row and moves it to an exchange whose span a
// deletion erased. In the same write the row is decided unknown at its own
// exchange and span, as the loop does after a refused decision, and the rest
// is stored. The control moves it to a span that is not erased.
func TestASplitWhoseDecisionSpanIsErasedDecidesTheRowUnknownWhereItIs(t *testing.T) {
	const first, second = "One moment. ", "The bridge is ready. Anything else?"
	for _, erased := range []bool{true, false} {
		name := "a deletion erased the span the decision moves the row to"
		if !erased {
			name = "control: nothing is erased"
		}
		t.Run(name, func(t *testing.T) {
			r := newSplitRig(t, "20261229144000", true)
			if erased {
				r.erase(t, 7, 8)
			}
			change := SaidRowChange{ID: r.id, Text: first, Decide: true, Status: VoiceDeliveryUnknown, Exchange: 4, Speech: 911,
				From: r.at(7), To: r.at(8), Origin: SaidRowOrigin{Exchange: 1, Speech: 907, From: r.base, To: r.at(3)}}
			result, err := r.store.SplitSaidRow(change, []VoiceItem{r.rest(2, second, 3, 4)})
			said := r.said(t)
			t.Logf("erased %v: the split reports %+v, err %v; the record holds %q", erased, result, err, said)
			if err != nil {
				t.Fatalf("a split that meets an erasure failed: %v", err)
			}
			if len(result.Rest) != 1 || !result.Rest[0].Inserted {
				t.Fatalf("the split reports %+v, want the rest stored", result)
			}
			want := []string{first + "/" + VoiceDeliveryUnknown + "@4", second + "/@2"}
			if erased {
				want = []string{first + "/" + VoiceDeliveryUnknown + "@1", second + "/@2"}
				if result.Changed || !result.Undecided {
					t.Errorf("the split reports %+v, want the decision undecided at the row's origin", result)
				}
			} else if !result.Changed || result.Undecided {
				t.Errorf("control: the split reports %+v, want the decision made", result)
			}
			slices.Sort(want)
			if !slices.Equal(said, want) {
				t.Errorf("the split left the record %q, want %q", said, want)
			}
		})
	}
}

// TestASplitOfTheSameRowTwiceReportsTheChangeItMade: the same split run
// twice over one row. The second run finds the row with the text the first
// left, so it takes the change again and reports it; what it must not do is
// report a change for a row that is gone. This pins what Changed means for
// the loop's announcement (splitRowsOnce): the row took the change.
func TestASplitOfTheSameRowTwiceReportsTheChangeItMade(t *testing.T) {
	r := newSplitRig(t, "20261229150000", false)
	for run := 1; run <= 2; run++ {
		result, err := r.store.SplitSaidRow(SaidRowChange{ID: r.id, Text: "One moment. "},
			[]VoiceItem{r.rest(1, "The bridge is ready. Anything else?", 1, 3)})
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if !result.Changed || len(result.Rest) != 1 || !result.Rest[0].Inserted {
			t.Errorf("run %d of the same split reports %+v, want the change it made and one row", run, result)
		}
	}
	said := r.said(t)
	t.Logf("after two runs of the same split the record holds %q", said)
	if len(said) != 3 {
		t.Errorf("two runs of the same split left %d said rows, %q: the second run's insert is not the first's", len(said), said)
	}
}
