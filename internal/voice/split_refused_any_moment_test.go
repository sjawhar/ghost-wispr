package voice

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlite "modernc.org/sqlite"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// This file is the red team's probe of a split with one refused write
// (TestZZ506TheSplitWithOneRefusedWrite), ported to SplitSaidRowResult. Only
// the names, the wrapper's signature and the parts the probe's other test
// used have changed.

// momentHooks maps a store's token to what runs inside its statements.
var momentHooks sync.Map

func init() {
	sqlite.MustRegisterScalarFunction("voice_split_moment", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		hook, ok := momentHooks.Load(args[0].(string))
		if !ok {
			return int64(0), nil
		}
		if hook.(func(string) bool)(args[1].(string)) {
			return int64(1), nil
		}
		return int64(0), nil
	})
}

var momentToken atomic.Int64

// momentStore numbers every moment of the loop's writes of said rows: before
// a write asks for the store, inside each of its statements, and after its
// answer. At moment endAt the meeting's end is written (outside a statement),
// or asks for the store's one connection and waits (inside one). At moment
// refuseAt the store refuses the write.
type momentStore struct {
	*storage.SQLiteStore
	path string

	mu       sync.Mutex
	armed    bool
	op       string
	moments  []string
	endAt    int // 0: none
	refuseAt int // 0: none
	image    bool
	images   []string // directories, one per moment
	base     string
	end      func()
}

func (s *momentStore) moment(label string, inside, refusable bool) (refuse bool) {
	s.mu.Lock()
	if !s.armed {
		s.mu.Unlock()
		return false
	}
	s.moments = append(s.moments, label)
	n := len(s.moments)
	end := s.endAt == n
	refuse = refusable && s.refuseAt == n
	image := s.image
	s.mu.Unlock()
	if image {
		dir := filepath.Join(s.base, fmt.Sprintf("m%02d", n))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			panic(err)
		}
		for _, suffix := range []string{"", "-wal", "-journal"} {
			data, err := os.ReadFile(s.path + suffix)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				panic(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "voice.db"+suffix), data, 0o600); err != nil {
				panic(err)
			}
		}
		s.mu.Lock()
		s.images = append(s.images, dir)
		s.mu.Unlock()
	}
	if end {
		if inside {
			go s.end()
			time.Sleep(40 * time.Millisecond) // the end now waits for the connection
		} else {
			s.end()
		}
	}
	return refuse
}

func (s *momentStore) inStatement(kind string) bool {
	s.mu.Lock()
	op := s.op
	s.mu.Unlock()
	if op == "" {
		return false
	}
	return s.moment(op+" "+kind, true, true)
}

var errMomentBusy = errors.New("database is locked (5) (SQLITE_BUSY)")

func (s *momentStore) run(op string, write func() error) error {
	s.mu.Lock()
	s.op = op
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.op = ""
		s.mu.Unlock()
	}()
	if s.moment(op+" asks", false, true) {
		return errMomentBusy
	}
	err := write()
	answer := "ok"
	if err != nil {
		answer = "refused"
	}
	s.moment(op+" answered "+answer, false, false)
	return err
}

func (s *momentStore) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (changed bool, err error) {
	err = s.run("DECIDE", func() error {
		changed, err = s.SQLiteStore.SetVoiceDelivery(id, text, status, held, exchange, speech, from, to)
		return err
	})
	return changed, err
}

func (s *momentStore) SetVoiceItemText(id int64, text string) error {
	return s.run("REWRITE", func() error { return s.SQLiteStore.SetVoiceItemText(id, text) })
}

//nolint:gocritic // hugeParam: voice.Recorder passes the item by value
func (s *momentStore) AddVoiceItem(item storage.VoiceItem) (id int64, inserted bool, err error) {
	if item.Kind != "said" {
		return s.SQLiteStore.AddVoiceItem(item)
	}
	err = s.run("ADD", func() error {
		id, inserted, err = s.SQLiteStore.AddVoiceItem(item)
		return err
	})
	return id, inserted, err
}

//nolint:gocritic // hugeParam: Recorder's contract passes the change by value.
func (s *momentStore) SplitSaidRow(change storage.SaidRowChange, rest []storage.VoiceItem) (result storage.SplitSaidRowResult, err error) {
	err = s.run("SPLIT", func() error {
		result, err = s.SQLiteStore.SplitSaidRow(change, rest)
		return err
	})
	if err != nil {
		return storage.SplitSaidRowResult{}, err
	}
	return result, nil
}

type splitMomentCase struct {
	said      bool
	fragments int
	refuseAt  int
	endAt     int // -1: after every write
	image     bool
}

type splitMomentResult struct {
	moments []string
	owed    int
	images  []int // notices each crash image owes once the next start recovered it
	record  string
}

// runSplitMoments is the round's B3 schedule: the message comes first, the
// voice says it in the last fragment of one speech, the gate closes, the end
// waited (BeforeSessionEnd), and the closing voice then decides each fragment
// alone.
func runSplitMoments(t *testing.T, c splitMomentCase) splitMomentResult {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "voice.db")
	store := noticeStore(t, path)
	recordMeeting(t, store, "sess-1")
	cut := &momentStore{SQLiteStore: store, path: path, base: dir, endAt: c.endAt, refuseAt: c.refuseAt, image: c.image}
	token := fmt.Sprintf("s%d", momentToken.Add(1))
	momentHooks.Store(token, cut.inStatement)
	defer momentHooks.Delete(token)
	for _, trigger := range []string{
		`CREATE TEMP TRIGGER split_moment_u AFTER UPDATE OF text, status ON main.voice_record WHEN NEW.kind = 'said'
			BEGIN SELECT CASE WHEN voice_split_moment('` + token + `', 'inside its update') = 1 THEN RAISE(ABORT, 'refused') END; END`,
		`CREATE TEMP TRIGGER split_moment_i AFTER INSERT ON main.voice_record WHEN NEW.kind = 'said'
			BEGIN SELECT CASE WHEN voice_split_moment('` + token + `', 'inside its insert') = 1 THEN RAISE(ABORT, 'refused') END; END`,
	} {
		if _, err := store.DB().Exec(trigger); err != nil {
			t.Fatal(err)
		}
	}
	r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
		cfg.Recorder = cut
		cfg.Red = func() bool { return true }
	})
	conn := r.wake("check the bridge")
	if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(time.Second)
	last := "The bridge is ready."
	if !c.said {
		last = "I am still looking."
	}
	texts := []string{"One moment. ", last}
	if c.fragments == 3 {
		texts = []string{"One moment. ", "Let me see. ", last}
	}
	const speech = 907
	conn.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
	var names []string
	for i, text := range texts {
		name := string(rune('a' + i))
		names = append(names, name)
		conn.send(TalkEvent{Kind: Said, Speech: speech, Fragment: name, Text: text})
	}
	conn.barrier(t)
	release := conn.gate(func(g chan struct{}) { conn.closeGate = g })
	defer release()
	r.closeGate()
	r.l.BeforeSessionEnd("sess-1")
	before, err := store.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	whole := false
	for i := range before {
		whole = whole || before[i].Kind == "said" && before[i].Text == strings.Join(texts, "")
	}
	if !whole {
		t.Fatalf("control: the record does not hold the whole answer after the end's wait: %+v", before)
	}
	ended := make(chan error, 1)
	cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
	cut.mu.Lock()
	cut.armed = true
	cut.mu.Unlock()
	for _, name := range names {
		conn.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: []string{name}, Outcome: OutcomeUnknown})
	}
	release()
	eventually(t, "the loop's own writes of the split", func() bool {
		cut.mu.Lock()
		defer cut.mu.Unlock()
		return len(cut.moments) > 0
	})
	// The split's group may still be building: the loop's close pushes its
	// effects before the conversation is over, so drain twice around it.
	drainRecord(t, r)
	eventually(t, "the talk to be over", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return len(r.l.talks) == 0
	})
	drainRecord(t, r)
	cut.mu.Lock()
	cut.armed = false
	cut.mu.Unlock()
	if c.endAt == -1 {
		cut.end()
	}
	if c.endAt != 0 {
		select {
		case err := <-ended:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("control: the end never ran at moment %d of %q", c.endAt, cut.moments)
		}
	}
	res := splitMomentResult{moments: cut.moments, owed: len(owedNotices(t, store))}
	items, err := store.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		if items[i].Kind == "said" {
			res.record += fmt.Sprintf("[%s %s]", items[i].Status, items[i].Text)
		}
	}
	for _, image := range cut.images {
		start, err := storage.NewSQLiteStore(filepath.Join(image, "voice.db"))
		if err != nil {
			t.Fatalf("open the image %s: %v", image, err)
		}
		ids, err := start.RecoverStaleSessions(image, "")
		if err != nil || len(ids) != 1 {
			t.Fatalf("control: the start on image %s recovered %v, %v; want the one open meeting", image, ids, err)
		}
		res.images = append(res.images, len(owedNotices(t, start)))
		if err := start.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return res
}

// TestASplitWithOneRefusedWriteAtAnyMomentOwesNoFalseNotice: the store
// refuses one write of the loop once, at every moment it can, and the end or
// a kill -9 (a copy of the store's files taken at that moment, then a start's
// recovery of it) comes at every moment of what follows. A message the voice
// said owes no notice and one it never said owes one. It fails if it
// enumerated no refusal, no end or no crash image.
func TestASplitWithOneRefusedWriteAtAnyMomentOwesNoFalseNotice(t *testing.T) {
	refusals, ends, crashes := new(atomic.Int64), new(atomic.Int64), new(atomic.Int64)
	t.Run("cases", func(t *testing.T) {
		for _, said := range []bool{true, false} {
			for _, fragments := range []int{2, 3} {
				t.Run(fmt.Sprintf("said=%v/fragments=%d", said, fragments), func(t *testing.T) {
					t.Parallel()
					want := 1
					if said {
						want = 0
					}
					dry := runSplitMoments(t, splitMomentCase{said: said, fragments: fragments})
					for refuseAt := 1; refuseAt <= len(dry.moments); refuseAt++ {
						if strings.Contains(dry.moments[refuseAt-1], "answered") {
							continue
						}
						crash := runSplitMoments(t, splitMomentCase{said: said, fragments: fragments, refuseAt: refuseAt, image: true})
						refusals.Add(1)
						var bad []string
						for i, owed := range crash.images {
							crashes.Add(1)
							if owed != want {
								bad = append(bad, fmt.Sprintf("crash@%d(%s)=%d", i+1, crash.moments[i], owed))
							}
						}
						for at := 1; at <= len(crash.moments)+1; at++ {
							label, endAt := "after every write", -1
							if at <= len(crash.moments) {
								label, endAt = crash.moments[at-1], at
							}
							got := runSplitMoments(t, splitMomentCase{said: said, fragments: fragments, refuseAt: refuseAt, endAt: endAt})
							ends.Add(1)
							if got.owed != want {
								bad = append(bad, fmt.Sprintf("end@%d(%s)=%d", at, label, got.owed))
							}
						}
						t.Logf("refused at %q: moments %q; record after %s; wrong notices (want %d): %q", dry.moments[refuseAt-1], crash.moments, crash.record, want, bad)
						if len(bad) > 0 {
							t.Errorf("after one refused write at %q: %d wrong notices", dry.moments[refuseAt-1], len(bad))
						}
					}
				})
			}
		}
	})
	t.Logf("enumerated refusals %d, ends %d, crash images %d", refusals.Load(), ends.Load(), crashes.Load())
	if refusals.Load() == 0 || ends.Load() == 0 || crashes.Load() == 0 {
		t.Fatal("UNKNOWN: nothing enumerated")
	}
}
