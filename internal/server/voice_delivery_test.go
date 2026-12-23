package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func TestVoiceRecordSeparatesDeliveryStates(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	items := []storage.VoiceItem{
		{ID: 1, SessionID: "s", Exchange: 1, At: at, Kind: "said", Text: "heard"},
		{ID: 2, SessionID: "s", Exchange: 1, At: at, Kind: "said", Text: "pending", Status: "delivery_pending"},
		{ID: 3, SessionID: "s", Exchange: 1, At: at, Kind: "said", Text: "unknown", Status: "delivery_unknown"},
		{ID: 4, SessionID: "s", Exchange: 1, At: at, Kind: "said", Text: "held", Status: "delivery_held", Held: true},
		{ID: 5, SessionID: "s", Exchange: 1, At: at, Kind: "said", Text: "held after end", Status: "delivery_held"},
	}
	encoded, err := json.Marshal(voiceExchanges(items))
	if err != nil {
		t.Fatal(err)
	}
	var page []struct {
		Said []struct {
			Text string `json:"text"`
		} `json:"said"`
		Held []struct {
			Text string `json:"text"`
			Held bool   `json:"held"`
		} `json:"held"`
		Uncertain []struct {
			Text    string `json:"text"`
			Pending bool   `json:"pending"`
		} `json:"uncertain"`
	}
	if err := json.Unmarshal(encoded, &page); err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || len(page[0].Said) != 1 || page[0].Said[0].Text != "heard" || len(page[0].Held) != 2 || page[0].Held[0].Text != "held" || !page[0].Held[0].Held || page[0].Held[1].Text != "held after end" || page[0].Held[1].Held || len(page[0].Uncertain) != 2 || page[0].Uncertain[0].Text != "pending" || !page[0].Uncertain[0].Pending || page[0].Uncertain[1].Text != "unknown" || page[0].Uncertain[1].Pending {
		t.Fatalf("incorrect delivery classification: %s", encoded)
	}
}

func TestAHeldAnswerReadsHeldNotPlayedAfterTheSessionEnds(t *testing.T) {
	store := voiceRecordStore(t, "dispatch://INFRA-9")
	from, to := recordStart.Add(3*time.Minute), recordStart.Add(3*time.Minute+time.Second)
	for _, item := range []storage.VoiceItem{
		{SessionID: recordSession, Exchange: 4, At: to, HeardFrom: &from, HeardTo: &to, Kind: "said", Text: "held answer", Status: "delivery_held", Held: true},
		{SessionID: recordSession, Exchange: 5, At: to, HeardFrom: &from, HeardTo: &to, Kind: "said", Text: "legacy control", Held: true},
	} {
		if _, inserted, err := store.AddVoiceItem(item); err != nil || !inserted {
			t.Fatalf("add answer: inserted=%t err=%v", inserted, err)
		}
	}
	read := func() []struct {
		Said []struct {
			Text string `json:"text"`
		} `json:"said"`
		Held []struct {
			Text string `json:"text"`
			Held bool   `json:"held"`
		} `json:"held"`
	} {
		t.Helper()
		rr := getVoiceRecord(t, store, recordSession)
		if rr.Code != http.StatusOK {
			t.Fatalf("voice record status=%d body=%s", rr.Code, rr.Body.String())
		}
		var page []struct {
			Said []struct {
				Text string `json:"text"`
			} `json:"said"`
			Held []struct {
				Text string `json:"text"`
				Held bool   `json:"held"`
			} `json:"held"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	if page := read(); len(page) < 4 || len(page[3].Held) != 1 || !page[3].Held[0].Held {
		t.Fatalf("active held answer = %+v", page)
	}
	if err := store.EndSession(recordSession, to.Add(time.Minute), "", "session_ended"); err != nil {
		t.Fatal(err)
	}
	page := read()
	if len(page) != 5 || len(page[3].Said) != 0 || len(page[3].Held) != 1 ||
		page[3].Held[0].Text != "held answer" || page[3].Held[0].Held {
		t.Fatalf("ended held answer = %+v", page)
	}
	if len(page[4].Said) != 1 || page[4].Said[0].Text != "legacy control" {
		t.Fatalf("control: old held encoding did not become said after end: %+v", page[4])
	}
}

func TestVoiceRecordShowsAReassignedFragmentInItsFinalExchange(t *testing.T) {
	store := voiceRecordStore(t, "dispatch://INFRA-9")
	from, to := recordStart.Add(3*time.Minute), recordStart.Add(3*time.Minute+time.Second)
	id, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: recordSession, Exchange: 4, At: to, HeardFrom: &from, HeardTo: &to,
		Kind: "said", Text: "moved answer", Status: "delivery_pending",
	})
	if err != nil || !inserted {
		t.Fatalf("add pending answer: inserted=%t err=%v", inserted, err)
	}
	setter, ok := any(store).(interface {
		SetVoiceDelivery(int64, string, string, bool, int, uint64, time.Time, time.Time) (bool, error)
	})
	if !ok {
		t.Fatal("store cannot move a delivery decision to its final exchange")
	}
	newFrom, newTo := recordStart.Add(4*time.Minute), recordStart.Add(4*time.Minute+time.Second)
	if changed, err := setter.SetVoiceDelivery(id, "moved answer", "", false, 5, 0, newFrom, newTo); err != nil || !changed {
		t.Fatalf("move answer: changed=%t err=%v", changed, err)
	}
	rr := getVoiceRecord(t, store, recordSession)
	if rr.Code != http.StatusOK {
		t.Fatalf("voice record status=%d body=%s", rr.Code, rr.Body.String())
	}
	var page []struct {
		Exchange int `json:"exchange"`
		Said     []struct {
			ID   int64  `json:"id"`
			Text string `json:"text"`
		} `json:"said"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, exchange := range page {
		for _, row := range exchange.Said {
			if row.ID == id {
				found = true
				if exchange.Exchange != 5 || row.Text != "moved answer" {
					t.Fatalf("moved row in exchange %d: %+v", exchange.Exchange, row)
				}
			}
		}
	}
	if !found {
		t.Fatal("the moved confirmed row is absent")
	}
}
