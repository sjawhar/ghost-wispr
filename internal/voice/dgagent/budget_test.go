package dgagent

// The context Deepgram holds over a session's life: the Settings' prompt and
// History, and the prompt of every UpdatePrompt after them, within
// maxContext (R16). UpdatePrompt adds to the prompt, and does not replace it
// (/docs/voice-agent-update-prompt). An update that would take the context
// past maxContext is not sent: Context says so, and the session keeps it for
// the next session's seed (Saved).

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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
// each bound here must catch.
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
// of each UpdatePrompt; and what the session said of the updates it did not
// send.
type heldContext struct {
	settings dgagenttest.SettingsMessage
	updates  []string
	// refused is each update Context answered ErrContextFull, in the order
	// the answers came.
	refused []string
	// saved is the session's Saved once the barrier came.
	saved []voice.SeedTurn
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

// kept fails unless every update Context refused is a note of the session's
// Saved, once, for the next session's seed, and nothing else is.
func (h *heldContext) kept(t *testing.T) {
	t.Helper()
	var notes []string
	for _, turn := range h.saved {
		if turn.Role == noteRole {
			notes = append(notes, turn.Text)
		}
	}
	want := slices.Clone(h.refused)
	slices.Sort(want)
	slices.Sort(notes)
	if !slices.Equal(notes, want) {
		t.Errorf("Saved holds %d notes, want the %d refused updates", len(notes), len(want))
		for i := range max(len(notes), len(want)) {
			t.Logf("note %q, refused %q", head(notes, i), head(want, i))
		}
	}
}

// tellAll opens a session on seed, gives it each update updates returns for
// the Settings it sent, with tell, and returns what the server holds once a
// function answer sent after them came: a session's frames come in the
// order it sent them. An update Context answers ErrContextFull is refused;
// any other error fails the test. With concurrently, the updates are told
// from a goroutine each.
//
//nolint:gocritic // Each test passes its own Config literal.
func tellAll(t *testing.T, cfg Config, seed voice.Seed, tell teller, concurrently bool, updates func(settings int) []string) *heldContext {
	t.Helper()
	o := openWith(t, cfg, voice.Start{SessionID: "sess-1", Seed: seed, Functions: s1Set})
	h := &heldContext{settings: o.settings}
	var mu sync.Mutex
	var other []error
	one := func(u string) {
		err := tell(t, o, u)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
		case errors.Is(err, ErrContextFull):
			h.refused = append(h.refused, u)
		default:
			other = append(other, err)
		}
	}
	var wg sync.WaitGroup
	for _, u := range updates(contextSize(&o.settings)) {
		if concurrently {
			wg.Go(func() { one(u) })
		} else {
			one(u)
		}
	}
	wg.Wait()
	if len(other) > 0 {
		t.Fatalf("Context: %v", other)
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
			h.saved = o.conv.Saved()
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
func sameUpdates(t *testing.T, what string, got, want []string) {
	t.Helper()
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) || got[i] != want[i] {
			t.Fatalf("%s %d differs: %d got, %d wanted; got %q, wanted %q", what, i, len(got), len(want), head(got, i), head(want, i))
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
// seeded as full as a long meeting makes it, then told a held reply, a long
// held reply that fits, one that does not, and the act runner's sentences,
// has Deepgram hold more than 25,000 characters of prompt and History over
// its life, takes more than the seed's share in its Settings, loses its
// standing instructions, sends the update that does not fit or keeps back
// one that does, answers the one it keeps back with anything but
// ErrContextFull, does not keep it for the next session's seed, logs an
// update's words, or logs nothing of the one it kept back. Its control, the
// unbounded Context of 4b07a138, must take the context past the bound: Sol's
// wire probe found 25,060 characters with the seed at 25,000 and one held
// reply.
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
			t.Logf("Settings %d characters, %d updates, %d in all, %d refused", contextSize(&h.settings), len(h.updates), h.total(), len(h.refused))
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
			sameUpdates(t, "sent update", h.sent(), slices.Concat([]string{note, fits}, updates[3:]))
			sameUpdates(t, "refused update", h.refused, []string{tooLong})
			h.kept(t)
			got := logs.String()
			if strings.Contains(got, "HELD-REPLY") || strings.Contains(got, "SENTENCE") {
				t.Errorf("the log holds an update's words: %s", got)
			}
			if !strings.Contains(got, `"msg":"`+fullMessage+`"`) {
				t.Errorf("the log says nothing of the update kept back: %s", got)
			}
		})
	}
}

// TestTheContextStaysWithin25000CharactersWhenNearlyFull fails if a session
// whose seed nearly fills the seed's share, told a long update that fits,
// short ones that take the context to exactly 25,000 characters, and one
// character more, sends what takes the context past 25,000, keeps back what
// reaches it exactly, or treats an update by its length: a long update that
// fits is sent like a short one. Its control is the unbounded Context.
func TestTheContextStaysWithin25000CharactersWhenNearlyFull(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	// The Settings' instructions and the line's labels take the rest of the
	// seed's share, but for a few hundred characters.
	seed := voice.Seed{Recent: []voice.TurnText{{Speaker: 1, Text: strings.Repeat("n", maxContext-updateRoom-1500), At: at}}}
	var want []string
	updates := func(settings int) []string {
		// The long update takes the context to 23,000 with its "\n\n";
		// eight short ones of 250 take it to 25,000.
		long := "SENTENCE-LONG " + strings.Repeat("c", 23000-settings-2-len("SENTENCE-LONG "))
		short := "SENTENCE " + strings.Repeat("d", 248-len("SENTENCE "))
		want = []string{long}
		for range 8 {
			want = append(want, short)
		}
		return append(slices.Clone(want), "x")
	}
	for _, tc := range tellers {
		t.Run(tc.name, func(t *testing.T) {
			h := tellAll(t, Config{}, seed, tc.tell, false, updates)
			t.Logf("Settings %d characters, %d updates, %d in all, %d refused", contextSize(&h.settings), len(h.updates), h.total(), len(h.refused))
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
			sameUpdates(t, "sent update", h.sent(), want)
			sameUpdates(t, "refused update", h.refused, []string{"x"})
			h.kept(t)
		})
	}
}

// TestTheContextStaysWithin25000CharactersOverRepeatedUpdates fails if held
// replies and the act runner's sentences, told one after another or all at
// once and far more than the context can hold, take it past 25,000
// characters, if one was kept back while it still fit, or if one kept back
// was not answered ErrContextFull and kept for the next session's seed. Its
// control is the unbounded Context.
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
				t.Logf("Settings %d characters, %d updates, %d in all, %d refused", contextSize(&h.settings), len(h.updates), h.total(), len(h.refused))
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
				h.kept(t)
				sent := map[string]bool{}
				for _, u := range h.sent() {
					sent[u] = true
				}
				refused := map[string]bool{}
				for _, u := range h.refused {
					refused[u] = true
				}
				for _, u := range updates {
					if sent[u] == refused[u] {
						t.Fatalf("%.12s sent %v and refused %v, want one of them", u, sent[u], refused[u])
					}
				}
				if concurrently {
					// The order the goroutines took is not known. The room
					// only shrinks: an update kept back while what is left
					// at the end would still take it was kept back wrongly.
					room := maxContext - h.total()
					for _, u := range h.refused {
						if size := utf8.RuneCountInString(u) + 2; size <= room {
							t.Fatalf("%.12s kept back with %d characters left for its %d", u, room, size)
						}
					}
					return
				}
				used := contextSize(&h.settings)
				for _, u := range updates {
					size := utf8.RuneCountInString(u) + 2
					switch {
					case sent[u]:
						used += size
					case used+size <= maxContext:
						t.Fatalf("%.12s was kept back with %d of %d characters used", u, used, maxContext)
					}
				}
				if len(h.refused) == 0 {
					t.Fatal("no update was kept back, want the bound reached")
				}
			})
		}
	}
}

// TestEveryUpdateIsSentOrReported fails if an update the act runner tells
// the voice is not sent while it fits, whatever its length, or, once it
// does not fit, is answered with nil, or anything but ErrContextFull, or is
// not kept for the next session's seed: Context must not acknowledge an
// update it did not deliver. These are Sol's re-review cases at 48bd222a:
// eleven held replies of 500 characters then a sentence (it fits), twelve
// then the same sentence (it does not), and a long sentence tools.ReadBack
// makes, which fits below 25,000.
func TestEveryUpdateIsSentOrReported(t *testing.T) {
	sentence := "Wispr said to the room: " + tools.ReadBack(&tools.Act{Kind: "comment", Target: "LINUX-1622"})
	long := "Wispr said to the room: " + tools.ReadBack(&tools.Act{Kind: "ask_person", For: strings.Repeat("p", 3400), Target: "LINUX-1622"})
	full := voice.Seed{Recent: []voice.TurnText{{Text: strings.Repeat("r", 30000)}}}
	for _, c := range []struct {
		name    string
		replies int
		last    string
		fits    bool
	}{
		{"eleven held replies then a sentence", 11, sentence, true},
		{"twelve held replies then a sentence", 12, sentence, false},
		{"a long sentence that fits", 0, long, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := tellAll(t, Config{}, full, bounded, false, func(int) []string {
				var updates []string
				for i := range c.replies {
					updates = append(updates, fmt.Sprintf("%02d %s", i, strings.Repeat("h", 495))) // with "\n\n", 500
				}
				return append(updates, c.last)
			})
			t.Logf("Settings %d characters, %d updates, %d in all, %d refused", contextSize(&h.settings), len(h.updates), h.total(), len(h.refused))
			if err := h.overBudget(); err != nil {
				t.Fatal(err)
			}
			h.kept(t)
			if sent := slices.Contains(h.sent(), c.last); sent != c.fits {
				t.Fatalf("the sentence sent %v, want %v", sent, c.fits)
			}
			if refused := slices.Contains(h.refused, c.last); refused == c.fits {
				t.Fatalf("the sentence refused %v, want %v", refused, !c.fits)
			}
		})
	}
}
