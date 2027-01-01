package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func TestWisprStateTracksOnlyUnansweredAsks(t *testing.T) {
	store, err := storage.NewSQLiteStore(t.TempDir() + "/record.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	if err := store.CreateSession("meeting-1", now); err != nil {
		t.Fatal(err)
	}
	set := New(&Config{Agents: &agentFixture{}, Store: store, State: fakeState{}})
	readState := func() ([]replyPending, []string) {
		t.Helper()
		result := runReadTool(t, set, "wispr_state", "meeting-1", map[string]string{})
		if result.Status != StatusOK {
			t.Fatalf("wispr_state: %+v", result)
		}
		output := decodeToolOutput[struct {
			Pending []replyPending `json:"reply_pending"`
			Held    []string       `json:"held_results"`
		}](t, result)
		return output.Pending, output.Held
	}

	// The two calls have the same target, text, timestamps and room quote;
	// only their function name says whether a reply was requested.
	for i, name := range []string{"tell_agent", "ask_agent"} {
		call := agentCall(name, "worker", "Check the report", i+1)
		if result := set.Run(context.Background(), call); result.Status != StatusOK {
			t.Fatalf("%s: %+v", name, result)
		}
		pending, _ := readState()
		if name == "tell_agent" && len(pending) != 0 {
			t.Fatalf("tell without a reply appeared pending: %+v", pending)
		}
		if name == "ask_agent" && (len(pending) != 1 || pending[0].Target != "worker" || pending[0].EventID != "event-2") {
			t.Fatalf("unanswered ask pending = %+v, want event-2", pending)
		}
	}

	items, err := store.VoiceItems("meeting-1")
	if err != nil || len(items) != 2 {
		t.Fatalf("message rows = %+v, error = %v", items, err)
	}
	if items[0].Text != items[1].Text || items[0].Target != items[1].Target {
		t.Fatalf("control messages differ: %+v", items)
	}
	if _, inserted, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: "meeting-1", Exchange: 2, At: now, Kind: "reply",
		ReplyTo: &items[1].ID, EventID: "reply-1", Text: "Report checked.", Held: true,
	}); err != nil || !inserted {
		t.Fatalf("store reply: inserted=%t, error=%v", inserted, err)
	}
	pending, held := readState()
	if len(pending) != 0 {
		t.Errorf("answered ask or tell still pending: %+v", pending)
	}
	if !slices.Equal(held, []string{"Report checked."}) {
		t.Errorf("held results = %q, want the reply", held)
	}
}

// TestWisprStateListsUncertainSpeechOnlyWhileHeld fails if held_results lists
// words of unknown or pending delivery that no hold keeps, or lacks those that
// one does.
func TestWisprStateListsUncertainSpeechOnlyWhileHeld(t *testing.T) {
	items := []storage.VoiceItem{
		{Kind: "said", Speech: 1, Text: "unconfirmed", Status: "delivery_unknown"},
		{Kind: "said", Speech: 2, Text: "pending", Status: "delivery_pending"},
		{Kind: "said", Speech: 3, Text: "genuine late answer", Held: true, Status: "delivery_held"},
		{Kind: "said", Speech: 4, Text: "late answer a wake cut", Held: true, Status: "delivery_unknown"},
		{Kind: "said", Speech: 5, Text: "late answer still being said", Held: true, Status: "delivery_pending"},
		{Kind: "reply", Text: "agent reply", Held: true},
	}
	held, _ := voiceRecordState(items)
	if !slices.Equal(held, []string{"genuine late answer", "late answer a wake cut", "late answer still being said", "agent reply"}) {
		t.Fatalf("held results = %q", held)
	}
}

// TestWisprStateListsEachHeldAnswerOnce fails if held_results lists a late
// answer that the record keeps in pieces as an entry for each piece, joins
// its pieces otherwise than the voice sent them (a space inside "ships", or
// none before "on"), joins two answers of one exchange, the answers of two
// exchanges or an agent's reply into one entry, or lists a piece of unknown
// delivery that is not held.
func TestWisprStateListsEachHeldAnswerOnce(t *testing.T) {
	piece := func(exchange int, speech uint64, text string) storage.VoiceItem {
		return storage.VoiceItem{Kind: "said", Exchange: exchange, Speech: speech, Text: text, Held: true, Status: storage.VoiceDeliveryHeld}
	}
	items := []storage.VoiceItem{
		piece(1, 1, "Posted:"), piece(1, 1, " XYZ"),
		{Kind: "said", Exchange: 1, Speech: 1, Text: " unsure", Status: storage.VoiceDeliveryUnknown},
		piece(1, 1, "-"), piece(1, 2, "Zed"), piece(1, 1, "three seven."), piece(1, 2, " closed."),
		{Kind: "reply", Exchange: 1, Text: "The build is green.", Held: true},
		piece(2, 1, "It sh"), piece(2, 1, "ips"), piece(2, 1, " on Friday. "),
	}
	held, _ := voiceRecordState(items)
	if want := []string{"Posted: XYZ-three seven.", "Zed closed.", "The build is green.", "It ships on Friday."}; !slices.Equal(held, want) {
		t.Fatalf("held results = %q, want %q", held, want)
	}
}

// TestWisprStateReadsTheRecordItsCallGives fails if wispr_state reads its own
// store when its call gives a read of the record (Call.Record), which the voice
// loop gives so that the read comes in the order of its writes, or if it says
// that nothing is held when that read fails: it says that it could not read.
// Its control is a call with no such read, which reads the store.
func TestWisprStateReadsTheRecordItsCallGives(t *testing.T) {
	const held = "The bridge is ready."
	for _, tc := range []struct {
		name   string
		record func(context.Context) ([]storage.VoiceItem, error)
		status Status
		want   []string
	}{
		{"the call gives a read", func(context.Context) ([]storage.VoiceItem, error) {
			return []storage.VoiceItem{{Kind: "reply", Text: held, Held: true}}, nil
		}, StatusOK, []string{held}},
		{"the call's read fails", func(context.Context) ([]storage.VoiceItem, error) {
			return nil, errors.New("store unavailable")
		}, StatusError, nil},
		{"control: the call gives none", nil, StatusOK, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{}
			set := New(&Config{Store: store, State: fakeState{}})
			result := set.Run(context.Background(), Call{ID: "state", Name: "wispr_state", Args: json.RawMessage(`{}`), SessionID: "meeting", Record: tc.record})
			if result.Status != tc.status {
				t.Fatalf("wispr_state = %q, %s; want %q", result.Status, result.Output, tc.status)
			}
			if read := store.voiceItemsSessionID != ""; read != (tc.record == nil) {
				t.Errorf("wispr_state read its store: %v, want %v", read, tc.record == nil)
			}
			if tc.status != StatusOK {
				return
			}
			output := decodeToolOutput[struct {
				Held []string `json:"held_results"`
			}](t, result)
			if !slices.Equal(output.Held, tc.want) {
				t.Fatalf("held results = %q, want %q", output.Held, tc.want)
			}
		})
	}
}
