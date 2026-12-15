package gptlive

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

type propertyStream struct{ writes int }

func (s *propertyStream) Write([]int16) error {
	s.writes++
	time.Sleep(time.Duration([]int{0, 2, 7}[s.writes%3]) * time.Millisecond)
	return nil
}
func (*propertyStream) Drop() (int, error) { return 0, nil }
func (*propertyStream) Close() error       { return nil }

type propertySpan struct {
	from, to int64
	mode     int // 0 submitted, 1 plain-held, 2 act-held
	owner    int
	playback *audio.Playback
	first    int64
}

type propertyFragment struct {
	key        string
	start, end int64
}

// The model is built from the frames and holds the test sends, not from the
// adapter's disposition ledger. Playback.Settled is the independent Output
// receipt that the adapter consumes.
func TestFragmentOutcomesFollowTheirWindows(t *testing.T) {
	rng := rand.New(rand.NewPCG(4592, 2026))
	type scenario struct {
		name  string
		modes []int
		close bool
	}
	makeModes := func(mode int) []int {
		out := make([]int, 28)
		for i := range out {
			out[i] = mode
		}
		return out
	}
	cases := []scenario{
		{name: "fully_played", modes: makeModes(0)},
		{name: "plain_held", modes: makeModes(1)},
		{name: "act_held", modes: makeModes(2)},
	}
	mixed := makeModes(0)
	for i := 10; i < 20; i++ {
		mixed[i] = 1
	}
	cases = append(cases, scenario{name: "mixed_plain_hold", modes: mixed})
	partial := makeModes(0)
	for i := 10; i < len(partial); i++ {
		partial[i] = 1
	}
	cases = append(cases, scenario{name: "partial_plain_hold", modes: partial})
	for i := range 6 {
		modes := makeModes(0)
		mode := 0
		for j := range modes {
			if j%4 == 0 {
				mode = rng.IntN(3)
			}
			modes[j] = mode
		}
		closeEarly := i%3 == 0
		if closeEarly {
			modes = modes[:8+rng.IntN(21)]
		}
		cases = append(cases, scenario{name: fmt.Sprintf("generated_%d", i), modes: modes, close: closeEarly})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := &propertyStream{}
			output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return stream, SampleRate, nil }})
			t.Cleanup(func() { _ = output.Close() })
			s, conn := openLifecycleSession(t, output, nil)
			log := logEvents(s)
			fragments := []propertyFragment{}
			for i, text := range []string{"alpha ", "beta ", "gamma"} {
				start, end := int64(i*100), int64((i+1)*100)
				key := fmt.Sprintf("f%d", i)
				fragments = append(fragments, propertyFragment{key: key, start: (start + deliveryWindowStartMS) * 24, end: (end + deliveryWindowEndMS) * 24})
				conn.OutputTranscriptAt(text, start, end, key)
			}
			log.barrier(t, conn, "fragments ready")
			var spans []propertySpan
			seen, cursor := map[string]int64{}, 0
			closed := false
			check := func() {
				t.Helper()
				events := log.all()
				for _, event := range events[cursor:] {
					if event.Kind != voice.TalkEventKind(9) {
						continue
					}
					value := reflect.ValueOf(event.TalkEvent)
					keys, outcome := value.FieldByName("Fragments"), value.FieldByName("Outcome")
					if !keys.IsValid() || !outcome.IsValid() {
						continue
					}
					for i := 0; i < keys.Len(); i++ {
						key, got := keys.Index(i).String(), outcome.Int()
						if _, exists := seen[key]; exists {
							t.Fatalf("fragment %s was decided twice", key)
						}
						var f *propertyFragment
						for i := range fragments {
							if fragments[i].key == key {
								f = &fragments[i]
							}
						}
						if f == nil {
							t.Fatalf("unexpected fragment %s", key)
						}
						if !closed && int64(len(spans))*2400 < f.end {
							t.Fatalf("fragment %s decided before its window ended", key)
						}
						plain, act, unsettled, ambiguous, owner := false, false, false, false, 0
						for _, span := range spans {
							if span.to <= f.start || span.from >= f.end {
								continue
							}
							if owner == 0 {
								owner = span.owner
							} else if owner != span.owner {
								ambiguous = true
							}
							switch span.mode {
							case 1:
								plain = true
							case 2:
								act = true
							default:
								count := span.first + min(span.to, f.end) - span.from
								settled, _ := span.playback.Settled()
								unsettled = unsettled || settled < count
							}
						}
						if !closed && unsettled {
							t.Fatalf("fragment %s was decided while submitted audio could be taken back", key)
						}
						want := int64(1)
						if act || ambiguous {
							want = 3
						} else if plain {
							want = 2
						}
						if got != want && (!closed || got != 3) {
							t.Fatalf("fragment %s outcome %d, independent hold model wants %d", key, got, want)
						}
						seen[key] = got
					}
				}
				cursor = len(events)
			}
			loud := toneDelta(2400, 3000)
			mode, owner := 0, 0
			for i, next := range tc.modes {
				if i == 0 || mode != 0 && next == 0 {
					owner++
				}
				if next != mode {
					if mode == 0 && next != 0 {
						s.mu.Lock()
						sp := s.current
						var count int64
						if sp != nil {
							sp.mu.Lock()
							count = sp.samples
							sp.mu.Unlock()
						}
						s.mu.Unlock()
						if sp != nil {
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							err := sp.playback.WaitSettled(ctx, count)
							cancel()
							if err != nil {
								t.Fatalf("settling before hold: %v", err)
							}
						}
					}
					s.HoldAudioMode(next != 0, next == 2)
					mode = next
				}
				conn.OutputAudio(loud)
				log.barrier(t, conn, fmt.Sprintf("delta-%d", i))
				span := propertySpan{from: int64(i * 2400), to: int64((i + 1) * 2400), mode: mode, owner: owner}
				if mode == 0 {
					s.mu.Lock()
					sp := s.current
					if sp == nil {
						s.mu.Unlock()
						t.Fatal("loud unheld delta opened no playback")
					}
					sp.mu.Lock()
					span.playback, span.first = sp.playback, sp.samples-2400
					sp.mu.Unlock()
					s.mu.Unlock()
				}
				spans = append(spans, span)
				check()
			}
			if tc.close {
				closed = true
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			log.wait(t, "each fragment decision", 6*time.Second, func(events []timedEvent) bool {
				return len(recordedOutcomes(events)) >= len(fragments)
			})
			check()
			if len(seen) != len(fragments) {
				t.Fatalf("decided %d of %d fragments", len(seen), len(fragments))
			}
			if tc.name == "fully_played" {
				var answer strings.Builder
				for _, turn := range s.Saved() {
					if turn.Role == "assistant" {
						answer.WriteString(turn.Text)
					}
				}
				if answer.String() != "alpha beta gamma" {
					t.Fatalf("fully played control Saved = %q", answer.String())
				}
			}
		})
	}
	t.Run("speech_end_without_window_end", func(t *testing.T) {
		output, _ := newWireOutput(t)
		s, conn := openLifecycleSession(t, output, nil)
		log := logEvents(s)
		conn.OutputTranscriptAt("A longer window.", 0, 2000, "long")
		loud := toneDelta(2400, 3000)
		for range 10 {
			conn.OutputAudio(loud)
		}
		sendQuiet(conn, 2100*time.Millisecond)
		log.wait(t, "speech ended", 5*time.Second, func(events []timedEvent) bool {
			for _, event := range events {
				if event.Kind == voice.SpeechEnded {
					return true
				}
			}
			return false
		})
		s.mu.Lock()
		n := s.seg.n
		s.mu.Unlock()
		if n < 3100*24 {
			t.Fatalf("control: primary stream stopped at %d samples, want 3100 ms", n)
		}
		log.barrier(t, conn, "speech end observed")
		if got := recordedOutcomes(log.all()); len(got) != 0 {
			t.Fatalf("speech end decided an incomplete window: %v", got)
		}
		sendQuiet(conn, 1200*time.Millisecond)
		log.barrier(t, conn, "window ended")
		events := log.wait(t, "complete window", 5*time.Second, func(events []timedEvent) bool {
			return recordedOutcomes(events)["long"] != 0
		})
		if got := recordedOutcomes(events)["long"]; got != 1 {
			t.Fatalf("played control outcome = %d, want confirmed", got)
		}
	})
}
