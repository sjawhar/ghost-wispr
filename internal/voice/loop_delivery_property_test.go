package voice

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type deliveryPropertyRecorder struct {
	*fakeLoopRecorder
	mu2    sync.Mutex
	active bool
	erased bool
}

//nolint:gocritic // Recorder's AddVoiceItem method takes a value.
func (r *deliveryPropertyRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	r.mu2.Lock()
	defer r.mu2.Unlock()
	if r.erased && (item.Kind == "said" || item.Kind == "heard") {
		return 0, false, storage.ErrVoiceItemErased
	}
	item.Held = item.Held && r.active
	return r.fakeLoopRecorder.AddVoiceItem(item)
}

func (r *deliveryPropertyRecorder) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	r.mu2.Lock()
	defer r.mu2.Unlock()
	return r.fakeLoopRecorder.SetVoiceDelivery(id, text, status, held && r.active, exchange, speech, from, to)
}

func (r *deliveryPropertyRecorder) ClearHeld(session string) error {
	r.mu2.Lock()
	defer r.mu2.Unlock()
	r.active = false
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.items {
		if r.items[i].SessionID == session {
			r.items[i].Held = false
		}
	}
	return nil
}

func (r *deliveryPropertyRecorder) erase() {
	r.mu2.Lock()
	defer r.mu2.Unlock()
	r.erased = true
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = slices.DeleteFunc(r.items, func(item storage.VoiceItem) bool {
		return item.Kind == "said" || item.Kind == "heard"
	})
}

type modelFragment struct {
	key      string
	speech   uint64
	status   string
	exchange int
	from, to time.Time
}

func propertySaid(key string, speech uint64) TalkEvent {
	e := TalkEvent{Kind: Said, Speech: speech, Text: key + "|"}
	if field := reflect.ValueOf(&e).Elem().FieldByName("Fragment"); field.IsValid() {
		field.SetString(key)
	}
	return e
}

func propertyDelivered(key string, outcome int64) TalkEvent {
	e := TalkEvent{Kind: TalkEventKind(9)}
	v := reflect.ValueOf(&e).Elem()
	if field := v.FieldByName("Fragments"); field.IsValid() {
		field.Set(reflect.ValueOf([]string{key}))
		v.FieldByName("Outcome").SetInt(outcome)
	}
	return e
}

// Each generated history is modeled from the events sent to the loop. The
// oracle never asks the loop which fragments a row or a seed should contain.
func TestDeliveryContractProperty(t *testing.T) {
	rng := rand.New(rand.NewPCG(4592, 7))
	for trial := range 12 {
		t.Run(fmt.Sprintf("order_%02d", trial), func(t *testing.T) {
			var rec *deliveryPropertyRecorder
			r := newLoopRig(t, true, func(cfg *LoopConfig, rig *loopRig) {
				rec = &deliveryPropertyRecorder{fakeLoopRecorder: rig.rec, active: true}
				cfg.Recorder = rec
			})
			wake := r.result("Wispr, what happened?", true)
			firstFrom := wake.Words[0].At
			firstTo := wake.Words[len(wake.Words)-1].At.Add(150 * time.Millisecond)
			r.l.Heard(r.place(wake))
			c := r.waitOpen()
			c.setPending(1)
			var model []modelFragment
			speeches := 1 + rng.IntN(3)
			for speech := range speeches {
				id := uint64(100 + speech)
				count := 1 + rng.IntN(4)
				for i := range count {
					// Letters alone: each key is one word of its own, which no
					// other fragment's words hold, so the room hearing one
					// fragment ends no held row of another (heardHeldLocked).
					key := fmt.Sprintf("s%cf%c", 'a'+speech, 'a'+i)
					if i == 1 {
						c.send(TalkEvent{Kind: SpeechStarted, Speech: id})
					}
					c.send(propertySaid(key, id))
					model = append(model, modelFragment{key: key, speech: id, status: "delivery_pending", exchange: 1, from: firstFrom, to: firstTo})
					r.clock.Advance(time.Millisecond)
				}
				if count == 1 {
					c.send(TalkEvent{Kind: SpeechStarted, Speech: id})
				}
				c.send(TalkEvent{Kind: SpeechEnded, Speech: id})
			}
			order := rng.Perm(len(model))
			decideAs := func(index int, owner uint64, exchange int, from, to time.Time) {
				outcome := int64(1 + index%3)
				event := propertyDelivered(model[index].key, outcome)
				event.Speech = owner
				c.send(event)
				if owner != 0 {
					model[index].speech, model[index].exchange = owner, exchange
					model[index].from, model[index].to = from, to
				}
				switch outcome {
				case 1:
					model[index].status = ""
				case 2:
					model[index].status = "delivery_held"
				case 3:
					model[index].status = "delivery_unknown"
				}
			}
			decide := func(index int) { decideAs(index, 0, 0, time.Time{}, time.Time{}) }
			for _, index := range order[:len(order)/2] {
				decide(index)
			}
			r.quietPastWork()
			drainRecord(t, r)
			check := func(active, erased bool) {
				t.Helper()
				expected := make(map[string]modelFragment, len(model))
				for _, f := range model {
					expected[f.key] = f
				}
				observed := map[string]bool{}
				for _, row := range rec.all() {
					if row.Kind != "said" {
						continue
					}
					if erased {
						t.Fatalf("erased span gained a row: %+v", row)
					}
					for _, key := range strings.Split(strings.TrimSuffix(row.Text, "|"), "|") {
						f, ok := expected[key]
						if !ok || observed[key] || row.Status != f.status || row.Held != (active && f.status == "delivery_held") ||
							row.Exchange != f.exchange || row.Speech != f.speech || row.HeardFrom == nil || row.HeardTo == nil ||
							!row.HeardFrom.Equal(f.from) || !row.HeardTo.Equal(f.to) {
							t.Fatalf("row %+v contains fragment %q with model %+v, seen=%t", row, key, f, observed[key])
						}
						observed[key] = true
					}
				}
				if !erased && len(observed) != len(model) {
					t.Fatalf("record has %d fragments, model has %d: %+v", len(observed), len(model), rec.all())
				}
				if active && !erased {
					heldSpeeches := map[uint64]bool{}
					for _, f := range model {
						if f.status == "delivery_held" {
							heldSpeeches[f.speech] = true
						}
					}
					if got := r.count("answer_ready"); got != len(heldSpeeches) {
						t.Fatalf("held announcements = %d, want one for each of %d speeches", got, len(heldSpeeches))
					}
				}
			}
			check(true, false)
			remaining := order[len(order)/2:]
			if trial%3 == 0 && trial%4 != 0 && len(remaining) != 0 {
				nextWake := r.result("Wispr, another question", true)
				nextFrom := nextWake.Words[0].At
				nextTo := nextWake.Words[len(nextWake.Words)-1].At.Add(150 * time.Millisecond)
				r.l.Heard(r.place(nextWake))
				eventually(t, "second exchange", r.exchangeOpen)
				owner := uint64(900 + trial)
				c.send(TalkEvent{Kind: SpeechStarted, Speech: owner})
				key := fmt.Sprintf("new%c", 'a'+trial)
				c.send(propertySaid(key, owner))
				model = append(model, modelFragment{key: key, speech: owner, status: "delivery_pending", exchange: 2, from: nextFrom, to: nextTo})
				c.send(TalkEvent{Kind: SpeechEnded, Speech: owner})
				r.quietPastWork()
				drainRecord(t, r)
				check(true, false)
				decideAs(remaining[0], owner, 2, nextFrom, nextTo)
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
				check(true, false)
				remaining = append(remaining[1:], len(model)-1)
			}
			closeAfter := len(remaining)
			if trial%4 == 0 {
				closeAfter = rng.IntN(len(remaining) + 1)
			}
			for _, index := range remaining[:closeAfter] {
				decide(index)
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
				check(true, false)
			}
			if closeAfter < len(remaining) {
				c.endEvents()
				for i := range model {
					if model[i].status == "delivery_pending" {
						model[i].status = "delivery_unknown"
					}
				}
				eventually(t, "unknown outcomes after close", func() bool {
					for _, row := range rec.all() {
						if row.Kind == "said" && row.Status == "delivery_pending" {
							return false
						}
					}
					return true
				})
				drainRecord(t, r)
				check(true, false)
			} else {
				index := order[0]
				c.send(propertyDelivered(model[index].key, 3)) // a second decision cannot change it
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
				check(true, false)
			}
			if trial%3 == 1 {
				rec.erase()
				r.l.SegmentsDeleted("sess-1", allSpans)
				drainRecord(t, r)
				check(true, true)
				return
			}
			if trial%3 == 2 {
				if err := rec.ClearHeld("sess-1"); err != nil {
					t.Fatal(err)
				}
				r.ended("sess-1")
				drainRecord(t, r)
				check(false, false)
				return
			}
			r.l.Stop("open a fresh conversation")
			next := r.wake("another question")
			var heldKeys []string
			for _, f := range model {
				if f.status == "delivery_held" {
					heldKeys = append(heldKeys, f.key)
				}
			}
			var seeded []string
			for _, row := range next.start.Seed.Held {
				seeded = append(seeded, strings.Split(strings.TrimSuffix(row.Text, "|"), "|")...)
			}
			slices.Sort(heldKeys)
			slices.Sort(seeded)
			if !slices.Equal(heldKeys, seeded) {
				t.Fatalf("held seed %v, model %v", seeded, heldKeys)
			}
		})
	}
}
