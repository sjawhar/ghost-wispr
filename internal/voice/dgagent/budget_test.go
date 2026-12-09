package dgagent

// The context Deepgram holds over a session's life: the Settings' prompt and
// History, and the prompt of every UpdatePrompt after them, within
// maxContext (R16). UpdatePrompt adds to the prompt, and does not replace it
// (/docs/voice-agent-update-prompt).

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// teller gives an open session text for its prompt.
type teller func(t *testing.T, o *opened, text string) error

// bounded is the session's Context.
func bounded(t *testing.T, o *opened, text string) error { return o.conv.Context(t.Context(), text) }

// unbounded is Context as it was at 4b07a138, before the budget: each update
// goes to Deepgram, whatever the context already holds. It is the control
// each check here must catch.
func unbounded(_ *testing.T, o *opened, text string) error {
	return o.conv.(*session).writeJSON(updatePrompt{Type: "UpdatePrompt", Prompt: "\n\n" + text})
}

// tellers are the session's Context, which must keep the bound, and the
// control, which must not.
var tellers = []struct {
	name    string
	tell    teller
	control bool
}{
	{"bounded", bounded, false},
	{"control: the unbounded Context", unbounded, true},
}

// heldContext is what of the context Deepgram holds the test server was
// sent, as the frames came: the Settings' prompt and History, and the prompt
// of each UpdatePrompt.
type heldContext struct {
	settings dgagenttest.SettingsMessage
	updates  []string
}

func (h *heldContext) total() int {
	n := contextSize(&h.settings)
	for _, u := range h.updates {
		n += utf8.RuneCountInString(u)
	}
	return n
}

// overBudget is an error once the frames took the context past maxContext.
func (h *heldContext) overBudget() error {
	if n := h.total(); n > maxContext {
		return fmt.Errorf("the Settings (%d characters) and %d UpdatePrompts hold %d characters, want at most %d",
			contextSize(&h.settings), len(h.updates), n, maxContext)
	}
	return nil
}

// sent is the text of each update the server got, as Context was given it.
func (h *heldContext) sent() []string {
	var out []string
	for _, u := range h.updates {
		out = append(out, strings.TrimPrefix(u, "\n\n"))
	}
	return out
}

// tellAll opens a session on seed, gives it each update updates returns for
// the Settings it sent, with tell, and returns what the server holds once a
// function answer sent after them came: a session's frames come in the
// order it sent them. With concurrently, the updates are told from a
// goroutine each.
//
//nolint:gocritic // Each test passes its own Config literal.
func tellAll(t *testing.T, cfg Config, seed voice.Seed, tell teller, concurrently bool, updates func(settings int) []string) *heldContext {
	t.Helper()
	o := openWith(t, cfg, voice.Start{SessionID: "sess-1", Seed: seed, Functions: s1Set})
	h := &heldContext{settings: o.settings}
	var wg sync.WaitGroup
	errs := make(chan error, 1)
	for _, u := range updates(contextSize(&o.settings)) {
		if !concurrently {
			if err := tell(t, o, u); err != nil {
				t.Fatalf("Context: %v", err)
			}
			continue
		}
		wg.Go(func() {
			if err := tell(t, o, u); err != nil {
				select {
				case errs <- err:
				default:
				}
			}
		})
	}
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatalf("Context: %v", err)
	default:
	}
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_barrier", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
	waitEvent(t, o.conv, voice.Call)
	if err := o.conv.Answer(t.Context(), "fc_barrier", tools.Result{Output: `{}`}); err != nil {
		t.Fatal(err)
	}
	for {
		f, ok := o.conn.Next(testWait)
		if !ok {
			t.Fatal("the barrier's FunctionCallResponse did not come")
		}
		switch f.Type {
		case dgagenttest.UpdatePrompt:
			var m struct{ Prompt string }
			if err := json.Unmarshal(f.Raw, &m); err != nil {
				t.Fatalf("UpdatePrompt %s: %v", f.Raw, err)
			}
			h.updates = append(h.updates, m.Prompt)
		case dgagenttest.FunctionCallResponse:
			return h
		default:
			t.Fatalf("the session sent %s among its updates", f.Type)
		}
	}
}

// standingIntact fails unless the Settings' prompt carries the standing
// instructions whole.
func standingIntact(t *testing.T, h *heldContext) {
	t.Helper()
	for _, want := range standing {
		if !strings.Contains(h.settings.Agent.Think[0].Prompt, want) {
			t.Errorf("the prompt lost the standing %q", want)
		}
	}
}

// sameUpdates fails unless got is want, naming the first that differs.
func sameUpdates(t *testing.T, got, want []string) {
	t.Helper()
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) || got[i] != want[i] {
			t.Fatalf("update %d differs: %d sent, %d wanted; sent %q, wanted %q", i, len(got), len(want), head(got, i), head(want, i))
		}
	}
}

// head is the first 30 characters of texts[i], or "(none)".
func head(texts []string, i int) string {
	if i >= len(texts) {
		return "(none)"
	}
	if r := []rune(texts[i]); len(r) > 30 {
		return string(r[:30])
	}
	return texts[i]
}

// TestTheContextStaysWithin25000CharactersAfterAFullSeed fails if a session
// seeded as full as a long meeting makes it, then told a held reply, two
// long held replies of which one fits, and the act runner's sentences, has
// Deepgram hold more than 25,000 characters of prompt and History over its
// life, takes more than the seed's share in its Settings, loses its standing
// instructions, sends a held reply that does not fit, or keeps back one that
// does, logs an update's words, or logs nothing of the one it kept back. Its
// control, the unbounded Context of 4b07a138, must take the context past the
// bound: Sol's wire probe found 25,060 characters with the seed at 25,000
// and one held reply.
func TestTheContextStaysWithin25000CharactersAfterAFullSeed(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	seed := voice.Seed{
		Turns:  []voice.SeedTurn{{Role: "user", Text: "SAVED-TURN " + strings.Repeat("s", 10000), At: at}},
		Held:   []storage.VoiceItem{{Held: true, Text: "HELD-RESULT It ships on Friday.", At: at.Add(time.Second)}},
		Recent: []voice.TurnText{{Speaker: 0, Text: strings.Repeat("r", 30000), At: at.Add(2 * time.Second)}},
	}
	note := "A held reply: the bridge is ready; say it only when asked."
	fits := "HELD-REPLY-FITS " + strings.Repeat("a", 2000)
	tooLong := "HELD-REPLY-TOO-LONG " + strings.Repeat("b", 6000)
	updates := []string{note, fits, tooLong}
	for i := range 10 {
		updates = append(updates, fmt.Sprintf("SENTENCE-%02d Wispr said to the room: I will comment on LINUX-1622. Say cancel to stop.", i))
	}
	for _, tc := range tellers {
		t.Run(tc.name, func(t *testing.T) {
			var logs lockedBuf
			cfg := Config{Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
			h := tellAll(t, cfg, seed, tc.tell, false, func(int) []string { return updates })
			t.Logf("Settings %d characters, %d updates, %d in all", contextSize(&h.settings), len(h.updates), h.total())
			if tc.control {
				if h.overBudget() == nil {
					t.Fatal("control: the unbounded Context kept the bound, so the check could not see it break")
				}
				return
			}
			if s := contextSize(&h.settings); s > maxContext-updateRoom {
				t.Errorf("the Settings hold %d characters, want at most the seed's share of %d", s, maxContext-updateRoom)
			}
			if err := h.overBudget(); err != nil {
				t.Fatal(err)
			}
			standingIntact(t, h)
			want := []string{note, fits}
			want = append(want, updates[3:]...)
			sameUpdates(t, h.sent(), want)
			got := logs.String()
			if strings.Contains(got, "HELD-REPLY") || strings.Contains(got, "SENTENCE") {
				t.Errorf("the log holds an update's words: %s", got)
			}
			if !strings.Contains(got, `"msg":"an update does not fit the context Deepgram holds; it is not sent"`) {
				t.Errorf("the log says nothing of the update kept back: %s", got)
			}
		})
	}
}

// TestTheContextStaysWithin25000CharactersWhenNearlyFull fails if a session
// whose seed nearly fills the seed's share, told a held reply that takes the
// context exactly to the most a long update may, then another long one, the
// act runner's sentences exactly to 25,000 characters, and one character
// more, sends what takes the context past either mark or keeps back what
// reaches one exactly. Its control is the unbounded Context.
func TestTheContextStaysWithin25000CharactersWhenNearlyFull(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	// The Settings' instructions and the line's labels take the rest of the
	// seed's share, but for a few hundred characters.
	seed := voice.Seed{Recent: []voice.TurnText{{Speaker: 1, Text: strings.Repeat("n", maxContext-updateRoom-1500), At: at}}}
	var want []string
	updates := func(settings int) []string {
		// The held reply takes the context to the last instructionRoom, with
		// its "\n\n".
		reply := "HELD-REPLY " + strings.Repeat("c", maxContext-instructionRoom-settings-2-len("HELD-REPLY "))
		sentence := "SENTENCE " + strings.Repeat("d", 248-len("SENTENCE "))
		want = []string{reply}
		out := []string{reply, "HELD-REPLY-PAST-THE-MARK " + strings.Repeat("e", shortUpdate)}
		for range instructionRoom / (len(sentence) + 2) {
			out = append(out, sentence)
			want = append(want, sentence)
		}
		return append(out, "x")
	}
	for _, tc := range tellers {
		t.Run(tc.name, func(t *testing.T) {
			h := tellAll(t, Config{}, seed, tc.tell, false, updates)
			t.Logf("Settings %d characters, %d updates, %d in all", contextSize(&h.settings), len(h.updates), h.total())
			if tc.control {
				if h.overBudget() == nil {
					t.Fatal("control: the unbounded Context kept the bound, so the check could not see it break")
				}
				return
			}
			if s := contextSize(&h.settings); s > maxContext-updateRoom || !strings.Contains(h.settings.Agent.Think[0].Prompt, seed.Recent[0].Text) {
				t.Fatalf("the Settings hold %d characters, want the seed whole within its share of %d", s, maxContext-updateRoom)
			}
			if err := h.overBudget(); err != nil {
				t.Fatal(err)
			}
			if n := h.total(); n != maxContext {
				t.Errorf("the context holds %d characters, want the updates that fit to take it to %d exactly", n, maxContext)
			}
			standingIntact(t, h)
			sameUpdates(t, h.sent(), want)
		})
	}
}

// TestTheContextStaysWithin25000CharactersOverRepeatedUpdates fails if held
// replies and the act runner's sentences, told one after another or all at
// once and far more than the context can hold, take it past 25,000
// characters, or if one was kept back while it still fit: a held reply up to
// the last instructionRoom, a sentence up to the bound. Its control is the
// unbounded Context.
func TestTheContextStaysWithin25000CharactersOverRepeatedUpdates(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	seed := voice.Seed{Turns: []voice.SeedTurn{{Role: "user", Text: "What is happening with INFRA-1027?", At: at}}}
	var updates []string
	for i := range 40 {
		updates = append(updates,
			fmt.Sprintf("REPLY-%02d %s", i, strings.Repeat("f", 1000)),
			fmt.Sprintf("SENTENCE-%02d Wispr said to the room: %s", i, strings.Repeat("g", 200)))
	}
	for _, concurrently := range []bool{false, true} {
		for _, tc := range tellers {
			t.Run(fmt.Sprintf("%s, concurrently %v", tc.name, concurrently), func(t *testing.T) {
				h := tellAll(t, Config{}, seed, tc.tell, concurrently, func(int) []string { return updates })
				t.Logf("Settings %d characters, %d updates, %d in all", contextSize(&h.settings), len(h.updates), h.total())
				if tc.control {
					if h.overBudget() == nil {
						t.Fatal("control: the unbounded Context kept the bound, so the check could not see it break")
					}
					return
				}
				if err := h.overBudget(); err != nil {
					t.Fatal(err)
				}
				standingIntact(t, h)
				sent := map[string]bool{}
				for _, u := range h.sent() {
					sent[u] = true
				}
				if concurrently {
					// The order the goroutines took is not known. The room
					// only shrinks: an update kept back while what is left
					// at the end would still take it was kept back wrongly.
					room := maxContext - h.total()
					for i, u := range updates {
						size, left := utf8.RuneCountInString(u)+2, room
						if i%2 == 0 {
							left -= instructionRoom
						}
						if !sent[u] && left >= size {
							t.Fatalf("%.12s kept back with %d characters left for it", u, left)
						}
					}
					return
				}
				used := contextSize(&h.settings)
				keptLong, keptShort := 0, 0
				for _, u := range updates {
					size := utf8.RuneCountInString(u) + 2
					limit := maxContext
					if size > shortUpdate {
						limit -= instructionRoom
					}
					switch {
					case sent[u]:
						used += size
					case used+size <= limit:
						t.Fatalf("%.12s was kept back with %d of %d characters used", u, used, limit)
					case size > shortUpdate:
						keptLong++
					default:
						keptShort++
					}
				}
				if keptLong == 0 || keptShort == 0 {
					t.Fatalf("kept back %d held replies and %d sentences, want both bounds reached", keptLong, keptShort)
				}
			})
		}
	}
}
