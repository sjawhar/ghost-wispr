package server

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// What the session's page says beside a write or a message that left the
// unit (leftTheUnit). Deleting the whole session removes a write's or a
// message's text from the unit's record (not from Dispatch or the agent it
// reached); a segment delete leaves those rows in the record.
const (
	writeLeftTheUnit   = "This write left the unit: no delete on the Pi reaches it."
	messageLeftTheUnit = "This message left the unit: no delete on the Pi reaches it."
)

// notLeftStatuses are the statuses of a write or a message that never
// reached Dispatch or Envoy: held in its window, cancelled, refused,
// unreachable, or failed.
var notLeftStatuses = []string{"held", "cancelled", "refused", "unreachable", "error"}

// leftTheUnit is sentence when a write or a message of status left the unit,
// and "" when it did not. It left only when the record holds what shows it
// was made outside the unit (made: a write's link, a message's Envoy event id,
// or the proof of the send that moved a question from the Concierge's ledger,
// storage.VoiceItem.MovedQuestionSent) and its status is none of
// notLeftStatuses.
func leftTheUnit(status string, made bool, sentence string) string {
	if !made || slices.Contains(notLeftStatuses, status) {
		return ""
	}
	return sentence
}

// voiceExchangeView is one exchange of the meeting voice as the session's
// page shows it: what the room said and what the voice said, each call with
// its status, each write with its link, each message with the replies to it,
// and the replies that answer no message of the page.
type voiceExchangeView struct {
	SessionID string             `json:"session_id"`
	Exchange  int                `json:"exchange"`
	At        time.Time          `json:"at"`
	Heard     []voiceWordsView   `json:"heard"`
	Said      []voiceWordsView   `json:"said"`
	Uncertain []voiceWordsView   `json:"uncertain,omitempty"`
	Held      []voiceWordsView   `json:"held"`
	Calls     []voiceCallView    `json:"calls"`
	Writes    []voiceWriteView   `json:"writes"`
	Messages  []voiceMessageView `json:"messages"`
	Replies   []voiceReplyView   `json:"replies"`
}

type voiceWordsView struct {
	ID      int64     `json:"id"`
	At      time.Time `json:"at"`
	Text    string    `json:"text"`
	Held    bool      `json:"held"`
	Pending bool      `json:"pending,omitempty"`
}

type voiceCallView struct {
	ID        int64     `json:"id"`
	At        time.Time `json:"at"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	Arguments *string   `json:"arguments,omitempty"`
}

func argumentText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

type voiceWriteView struct {
	ID          int64     `json:"id"`
	At          time.Time `json:"at"`
	Act         string    `json:"act"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason,omitempty"`
	Target      string    `json:"target"`
	Link        string    `json:"link"`
	Text        string    `json:"text"`
	Arguments   string    `json:"arguments"`
	LeftTheUnit string    `json:"left_the_unit,omitempty"`
}

type voiceMessageView struct {
	ID          int64            `json:"id"`
	At          time.Time        `json:"at"`
	Act         string           `json:"act"`
	Name        string           `json:"name"`
	Status      string           `json:"status"`
	Reason      string           `json:"reason,omitempty"`
	Target      string           `json:"target"`
	Text        string           `json:"text"`
	Arguments   string           `json:"arguments"`
	LeftTheUnit string           `json:"left_the_unit,omitempty"`
	Replies     []voiceReplyView `json:"replies"`
}

type voiceReplyView struct {
	ID   int64     `json:"id"`
	At   time.Time `json:"at"`
	Text string    `json:"text"`
	Held bool      `json:"held"`
}

// registerVoiceRecordRoute serves GET /api/sessions/{id}/voice-record: the
// meeting voice's record of the session and of the sessions merged into it,
// whose page it now is, one entry for each exchange, as they happened.
func registerVoiceRecordRoute(mux routeMux, store SessionStore) {
	mux.HandleFunc("GET /api/sessions/{id}/voice-record", func(w http.ResponseWriter, r *http.Request) {
		_, sessions, ok := pageSessionIDs(w, r, store)
		if !ok {
			return
		}
		var items []storage.VoiceItem
		for _, id := range sessions {
			of, err := store.VoiceItems(id)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("list the voice record: %v", err))
				return
			}
			items = append(items, of...)
		}
		writeJSON(w, http.StatusOK, voiceExchanges(items))
	})
}

// pageSessionIDs reads the session the request's path names and returns it,
// with its id and the ids of the sessions merged into it, whose page it now
// is. It answers the request itself, and returns false, when the id is not of
// a session's form (403), names no session (404), or cannot be read (500).
func pageSessionIDs(w http.ResponseWriter, r *http.Request, store SessionStore) (storage.Session, []string, bool) {
	sessionID := r.PathValue("id")
	if !storage.ValidSessionID(sessionID) {
		writeJSONError(w, http.StatusForbidden, "invalid session id")
		return storage.Session{}, nil, false
	}
	session, err := store.GetSession(sessionID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, sql.ErrNoRows) {
			status = http.StatusNotFound
		}
		writeJSONError(w, status, fmt.Sprintf("get session: %v", err))
		return storage.Session{}, nil, false
	}
	sources, err := store.SourceSessionIDs(sessionID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("list merged sessions: %v", err))
		return storage.Session{}, nil, false
	}
	return session, append([]string{sessionID}, sources...), true
}

// voiceExchanges groups items, the rows of a page's sessions, by exchange,
// ordered by when each exchange began. A reply goes under the message it
// answers when that message is on the page, else in its own exchange; an
// exchange none of whose rows stays in it is not listed.
func voiceExchanges(items []storage.VoiceItem) []*voiceExchangeView {
	type key struct {
		session  string
		exchange int
	}
	exchanges := map[key]*voiceExchangeView{}
	of := func(item *storage.VoiceItem) *voiceExchangeView {
		k := key{item.SessionID, item.Exchange}
		if exchange, ok := exchanges[k]; ok {
			exchange.At = minTime(exchange.At, item.At)
			return exchange
		}
		exchange := &voiceExchangeView{
			SessionID: item.SessionID, Exchange: item.Exchange, At: item.At,
			Heard: []voiceWordsView{}, Said: []voiceWordsView{}, Held: []voiceWordsView{}, Calls: []voiceCallView{},
			Writes: []voiceWriteView{}, Messages: []voiceMessageView{}, Replies: []voiceReplyView{},
		}
		exchanges[k] = exchange
		return exchange
	}
	type place struct {
		exchange *voiceExchangeView
		index    int
	}
	messages := map[int64]place{}
	for i := range items {
		item := &items[i]
		switch item.Kind {
		case "heard":
			exchange := of(item)
			exchange.Heard = append(exchange.Heard, voiceWordsView{ID: item.ID, At: item.At, Text: item.Text, Held: item.Held})
		case "said":
			// A said row keeps the spaces GPT-Live sent around its words, for
			// storage.HeldResults to join rows, and a row can hold a space
			// alone; the page, which shows text as said (white-space:
			// pre-wrap), shows the words, and no line for a row with none.
			text := strings.TrimSpace(item.Text)
			if text == "" {
				continue
			}
			exchange := of(item)
			words := voiceWordsView{ID: item.ID, At: item.At, Text: text, Held: item.Held}
			switch item.Status {
			case "":
				exchange.Said = append(exchange.Said, words)
			case storage.VoiceDeliveryHeld:
				exchange.Held = append(exchange.Held, words)
			default:
				words.Held = false
				words.Pending = item.Status == storage.VoiceDeliveryPending
				exchange.Uncertain = append(exchange.Uncertain, words)
			}
		case "call":
			exchange := of(item)
			exchange.Calls = append(exchange.Calls, voiceCallView{ID: item.ID, At: item.At, Name: item.Name, Status: item.Status, Arguments: item.Arguments})
		case "write":
			exchange := of(item)
			exchange.Writes = append(exchange.Writes, voiceWriteView{
				ID: item.ID, At: item.At, Act: item.Act, Name: item.Name, Status: item.Status,
				Target: item.Target, Link: item.Link, Text: item.Text, Reason: item.Reason, Arguments: argumentText(item.Arguments), LeftTheUnit: leftTheUnit(item.Status, item.Link != "", writeLeftTheUnit),
			})
		case "message":
			exchange := of(item)
			messages[item.ID] = place{exchange, len(exchange.Messages)}
			exchange.Messages = append(exchange.Messages, voiceMessageView{
				ID: item.ID, At: item.At, Act: item.Act, Name: item.Name, Status: item.Status, Reason: item.Reason,
				Target: item.Target, Text: item.Text, Arguments: argumentText(item.Arguments), LeftTheUnit: leftTheUnit(item.Status, item.EventID != "" || item.MovedQuestionSent(), messageLeftTheUnit), Replies: []voiceReplyView{},
			})
		}
	}
	for i := range items {
		item := &items[i]
		if item.Kind != "reply" {
			continue
		}
		reply := voiceReplyView{ID: item.ID, At: item.At, Text: item.Text, Held: item.Held}
		if item.ReplyTo != nil {
			if answered, ok := messages[*item.ReplyTo]; ok {
				message := &answered.exchange.Messages[answered.index]
				message.Replies = append(message.Replies, reply)
				continue
			}
		}
		exchange := of(item)
		exchange.Replies = append(exchange.Replies, reply)
	}

	page := make([]*voiceExchangeView, 0, len(exchanges))
	for _, exchange := range exchanges {
		for i := range exchange.Messages {
			slices.SortFunc(exchange.Messages[i].Replies, func(a, b voiceReplyView) int {
				return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.ID, b.ID))
			})
		}
		page = append(page, exchange)
	}
	slices.SortFunc(page, func(a, b *voiceExchangeView) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.SessionID, b.SessionID), cmp.Compare(a.Exchange, b.Exchange))
	})
	return page
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
