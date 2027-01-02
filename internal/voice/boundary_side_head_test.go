//go:build !boundarymain

package voice

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing/synctest"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// The head's side of the meeting boundary's differential test
// (boundary_diff_test.go). The manager sends every result and every fact
// of a start, a settle, an end, a close, a discard, a loss and a barrier
// through one ordered stream. The sink only appends them; the driver hands
// them to the loop after a letter, never under the manager's lock, as the
// fact pump does: a letter delivers the stream from its first undelivered
// fact through the one the letter names.

type boundaryHeadSide struct {
	mu      sync.Mutex
	n       int
	facts   []boundaryItem // undelivered, in stream order
	results []boundaryItem // every result appended, kept or withdrawn, in stream order
	cnt     *bCounts
}

func newBoundarySide() boundarySide { return &boundaryHeadSide{cnt: newBCounts()} }

func (s *boundaryHeadSide) counts() *bCounts { return s.cnt }

// handed counts one fact or item handed to the loop, and notes the epochs
// it decides and the loss it reports.
func (s *boundaryHeadSide) handed(it boundaryItem) {
	c := s.cnt
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	c.of[it.n] = c.n
	decide := func(e uint64) {
		if _, ok := c.decides[e]; !ok {
			c.decides[e] = c.n
		}
	}
	fact := bFact{N: c.n, Appended: it.at}
	switch f := it.fact.(type) {
	case *session.ResultFact:
		return // its tokens' counts are in words and wakes
	case meeting.Started:
		for _, e := range f.Epochs {
			decide(e)
		}
		fact.Kind, fact.Session, fact.Seq, fact.Epochs = "Started", f.Session, f.Seq, slices.Clone(f.Epochs)
	case meeting.Settled:
		decide(f.Epoch)
		fact.Kind, fact.Session, fact.Why, fact.Epochs = "Settled", f.Session, boundaryHeadWhy(f.Why), []uint64{f.Epoch}
	case session.LostFact:
		c.lost[f.Session] = append(c.lost[f.Session], c.n)
		fact.Kind, fact.Session = "Lost", f.Session
	case meeting.Ended:
		fact.Kind, fact.Session = "Ended", f.Session
	case meeting.Closed:
		fact.Kind, fact.Session = "Closed", f.Session
	case meeting.Deleted:
		fact.Kind, fact.Session = "Deleted", f.Session
	default:
		fact.Kind = strings.TrimPrefix(fmt.Sprintf("%T", f), "*")
	}
	c.facts = append(c.facts, fact)
}

// boundaryHeadWhy names a Settled fact's reason.
func boundaryHeadWhy(w meeting.Why) string {
	switch w {
	case meeting.SettleFailed:
		return "failed"
	case meeting.SettlePaused:
		return "paused"
	case meeting.SettleDropped:
		return "dropped"
	}
	return fmt.Sprintf("why%d", int(w))
}

// markEnded notes the exchanges that have ended since the last look and
// each open talk's epoch, then has the run note its calls' counts.
func (s *boundaryHeadSide) markEnded(l *Loop) {
	l.mu.Lock()
	var exs []*loopExchange
	epochs := map[*fakeTalk]int64{}
	for _, tk := range slices.Concat(l.talks, l.unstarted) {
		exs = append(exs, tk.exchanges...)
		if c, ok := tk.conv.(*fakeTalk); ok {
			epochs[c] = s.talkEpoch(tk)
		}
	}
	s.cnt.markEnded(append(exs, l.ex))
	s.cnt.markTalks(epochs)
	l.mu.Unlock()
	if s.cnt.after != nil {
		s.cnt.after()
	}
}

// boundaryOpenVoice notes the delivery count at each Open of the voice: the
// count when the new conversation's seed was read.
type boundaryOpenVoice struct {
	Voice
	cnt *bCounts
}

func (v boundaryOpenVoice) Open(ctx context.Context, st *Start) (Conversation, error) {
	v.cnt.mu.Lock()
	v.cnt.opens = append(v.cnt.opens, v.cnt.n)
	v.cnt.mu.Unlock()
	return v.Voice.Open(ctx, st)
}

func (*boundaryHeadSide) name() string { return "head" }

// wire gives the manager a sink that only appends (it runs under the
// manager's lock), the loop's clock, and the loop the manager's barrier.
func (s *boundaryHeadSide) wire(c *LoopConfig, m *session.Manager, clock *fakeclock.Clock) {
	m.SetMeetingSink(func(f session.Fact) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.n++
		it := boundaryItem{n: s.n, kind: bItemOther, fact: f, at: -1}
		if s.cnt.stepNow != nil {
			it.at = s.cnt.stepNow()
		}
		switch f := f.(type) {
		case *session.ResultFact:
			it.kind = bItemResult
			s.results = append(s.results, it)
		case meeting.Started:
			it.kind, it.session, it.seq = bItemStarted, f.Session, f.Seq
		case meeting.Ended:
			it.kind, it.session = bItemEnded, f.Session
		case meeting.Settled:
			it.session = f.Session
			if f.Why == meeting.SettleFailed {
				it.kind, it.failed = bItemSettled, true
			}
		case meeting.Closed:
			it.session = f.Session
		case meeting.Deleted:
			it.session = f.Session
		case session.LostFact:
			it.session = f.Session
		}
		s.facts = append(s.facts, it)
	})
	m.SetClock(clock.Now)
	c.Barrier = m.Barrier
	if open := c.Voice; open != nil {
		c.Voice = func() (Voice, error) {
			v, err := open()
			if err != nil || v == nil {
				return v, err
			}
			return boundaryOpenVoice{Voice: v, cnt: s.cnt}, nil
		}
	}
}

// bRefusedLost is the reason a wake or call among words that were never
// stored is refused.
const bRefusedLost = refusedLost

// CreateSession and EndSession have the head's session.Store signatures,
// and pass the options on; the gate's work is in boundary_diff_test.go.
func (s *boundaryStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	if err := s.holdCreate(); err != nil {
		return err
	}
	if err := s.SQLiteStore.CreateSession(id, startedAt, opts...); err != nil {
		return err
	}
	s.createdSession(id)
	return nil
}

func (s *boundaryStore) EndSession(id string, endedAt time.Time, audioPath, queueEvent string, opts ...storage.EndOption) error {
	if err := s.refuseEnd(); err != nil {
		return err
	}
	if err := s.SQLiteStore.EndSession(id, endedAt, audioPath, queueEvent, opts...); err != nil {
		return err
	}
	s.wroteEnd(id)
	return nil
}

// take hands the manager the result with the driver's stamp as its carry.
// The result's fact, if the take kept anything, is already in the stream.
func (s *boundaryHeadSide) take(m *session.Manager, mr *api.MessageResponse, st boundaryStamp) error {
	st.mr = mr
	_, err := m.MessageKeptOn(nil, mr, st)
	return err
}

// takes is, for each token of every result the manager appended, kept or
// withdrawn, the owner its take placed it with, and whether the result
// reached the loop. A kept result's words are what the manager kept; a
// withdrawn one's are what the take was given (its stamp's mr).
func (s *boundaryHeadSide) takes() []bTake {
	s.mu.Lock()
	all := slices.Clone(s.results)
	s.mu.Unlock()
	s.cnt.mu.Lock()
	defer s.cnt.mu.Unlock()
	var out []bTake
	for _, it := range all {
		kept, p, carry, _ := it.fact.(*session.ResultFact).Result()
		words, unsure := kept, false
		if words == nil {
			st, _ := carry.(boundaryStamp)
			words, unsure = st.mr, p.Before != p.After && p.Split > 0
		}
		if words == nil || len(words.Channel.Alternatives) == 0 {
			continue
		}
		_, delivered := s.cnt.of[it.n]
		for i, w := range words.Channel.Alternatives[0].Words {
			tok := bTokenRe.FindString(w.PunctuatedWord)
			if tok == "" {
				continue
			}
			o := p.After
			if i < p.Split {
				o = p.Before
			}
			tk := bTake{Token: tok, N: it.n, Appended: it.at, Final: words.IsFinal, Decided: o.Kind == meeting.Decided, Session: o.Session, Delivered: delivered, Unsure: unsure}
			if !tk.Decided {
				tk.Epoch = o.Epoch
			}
			out = append(out, tk)
		}
	}
	return out
}

// pending lists the undelivered facts in stream order. A result's text is
// known once its fact is filled; a result the manager withdrew, or kept
// with no words, never reaches the voice, so it is not listed (deliver
// passes over it).
func (s *boundaryHeadSide) pending() []boundaryItem {
	s.mu.Lock()
	facts := slices.Clone(s.facts)
	s.mu.Unlock()
	items := facts[:0]
	for _, it := range facts {
		if it.kind == bItemResult && it.tr == nil {
			tr, ready := boundaryHeadTranscript(it.fact.(*session.ResultFact))
			if ready && tr == nil {
				continue
			}
			if tr != nil {
				it.tr, it.text = tr, tr.Text
			}
		}
		items = append(items, it)
	}
	return items
}

// deliver hands l every fact from the first undelivered one through it, in
// stream order, and, after an end, the Closed and Deleted of that meeting
// that directly follow it. A result whose fact is not filled yet stops the
// delivery, as the pump waits at it; a withdrawn result is skipped. It
// returns the results it handed the loop, and whether it got to it.
func (s *boundaryHeadSide) deliver(l *Loop, it boundaryItem) (results []boundaryItem, ok bool) {
	for {
		s.mu.Lock()
		if len(s.facts) == 0 {
			s.mu.Unlock()
			return results, ok
		}
		next := s.facts[0]
		if ok && !(it.kind == bItemEnded && boundaryHeadFollowsEnd(next, it.session)) {
			s.mu.Unlock()
			return results, ok
		}
		s.mu.Unlock()
		if rf, isResult := next.fact.(*session.ResultFact); isResult {
			tr, ready := boundaryHeadTranscript(rf)
			if !ready {
				return results, ok
			}
			if tr != nil {
				s.handed(next)
				next.tr, next.text = tr, tr.Text
				l.Heard(tr)
				synctest.Wait() // the loop is idle before the next item: a seed read sees exactly the items before it
				s.markEnded(l)
				results = append(results, next)
			}
		} else {
			s.handed(next)
			l.Apply(boundaryHeadFact(next.fact))
			synctest.Wait()
			s.markEnded(l)
		}
		s.mu.Lock()
		s.facts = s.facts[1:]
		s.mu.Unlock()
		if next.n == it.n {
			ok = true
		}
	}
}

// boundaryHeadFollowsEnd says next is the Closed or Deleted of session,
// which an end's delivery takes with it.
func boundaryHeadFollowsEnd(next boundaryItem, session string) bool {
	switch f := next.fact.(type) {
	case meeting.Closed:
		return f.Session == session
	case meeting.Deleted:
		return f.Session == session
	}
	return false
}

// boundaryHeadTranscript is the filled result as the voice hears it, built
// as cmd's deliver builds it: the kept result timed through the carry, with
// the placement. ready is false while the fact is unfilled; a withdrawn or
// empty result gives nil.
func boundaryHeadTranscript(rf *session.ResultFact) (tr *Transcript, ready bool) {
	kept, p, carry, ready := rf.Result()
	if !ready || kept == nil {
		return nil, ready
	}
	st, _ := carry.(boundaryStamp)
	tr = boundaryTranscript(kept, st)
	if tr != nil {
		tr.Placement = p
	}
	return tr, true
}

// boundaryHeadFact is the fact as the loop takes it: a loss becomes the
// spans of the words not stored, each timed through its result's carry on
// the capture clock, as cmd times a word.
func boundaryHeadFact(f any) any {
	lost, ok := f.(session.LostFact)
	if !ok {
		return f
	}
	out := meeting.Lost{Session: lost.Session}
	for _, w := range lost.Words {
		st, ok := w.Carry.(boundaryStamp)
		if !ok {
			continue // a word that never reached the voice
		}
		out.Spans = append(out.Spans, meeting.Span{From: st.base.Add(boundarySeconds(w.Start)), To: st.base.Add(boundarySeconds(w.End))})
	}
	return out
}

func (*boundaryHeadSide) deleteSession(l *Loop, id string) { l.SessionsDeleted([]string{id}) }

// deleteLines tells the loop the spans the store erased, as cmd does after
// a line delete.
func (*boundaryHeadSide) deleteLines(l *Loop, db *storage.SQLiteStore, id string) {
	spans, _ := db.VoiceErasures(id)
	l.SegmentsDeleted(id, spans)
}

// meetingOf and meetingOfTalk resolve the owner over the facts the loop
// got. Decided with Session "" is no meeting.
func (*boundaryHeadSide) meetingOf(l *Loop, ex *loopExchange) (string, bool) {
	return boundaryHeadMeeting(l.resolveLocked(ex.meeting))
}

func (*boundaryHeadSide) meetingOfTalk(l *Loop, tk *talk) (string, bool) {
	return boundaryHeadMeeting(l.resolveLocked(tk.meeting))
}

func boundaryHeadMeeting(o meeting.Owner) (string, bool) {
	switch o.Kind {
	case meeting.Decided:
		return o.Session, true
	case meeting.Undecided:
		return "", false
	}
	panic("boundary: an owner with no kind")
}

// placed is, for each token of the result, the session its owner resolves
// to over every fact the loop got, "?" while undecided, and the step of the
// take that made the result (from the driver's stamp, its carry).
func (*boundaryHeadSide) placed(l *Loop, it boundaryItem) (ids []string, step int) {
	rf, ok := it.fact.(*session.ResultFact)
	if !ok {
		return nil, -1
	}
	kept, p, carry, ready := rf.Result()
	if !ready || kept == nil || len(kept.Channel.Alternatives) == 0 {
		return nil, -1
	}
	step = -1
	if st, ok := carry.(boundaryStamp); ok {
		step = st.step
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, w := range kept.Channel.Alternatives[0].Words {
		if !bTokenRe.MatchString(w.PunctuatedWord) {
			continue
		}
		o := p.After
		if i < p.Split {
			o = p.Before
		}
		id, decided := boundaryHeadMeeting(l.resolveLocked(o))
		if !decided {
			id = "?"
		}
		ids = append(ids, id)
	}
	return ids, step
}

// owners is, for each token of a result item, whether its result placed it
// Decided, and else its epoch.
func (*boundaryHeadSide) owners(it boundaryItem) (decided []bool, epochs []uint64) {
	rf, ok := it.fact.(*session.ResultFact)
	if !ok {
		return nil, nil
	}
	kept, p, _, ready := rf.Result()
	if !ready || kept == nil || len(kept.Channel.Alternatives) == 0 {
		return nil, nil
	}
	for i, w := range kept.Channel.Alternatives[0].Words {
		if !bTokenRe.MatchString(w.PunctuatedWord) {
			continue
		}
		o := p.After
		if i < p.Split {
			o = p.Before
		}
		decided, epochs = append(decided, o.Kind == meeting.Decided), append(epochs, o.Epoch)
	}
	return decided, epochs
}

func (*boundaryHeadSide) exchangeOwner(ex *loopExchange) (bool, uint64) {
	return ex.meeting.Kind == meeting.Decided, ex.meeting.Epoch
}

func (*boundaryHeadSide) talkEpoch(tk *talk) int64 {
	if tk.meeting.Kind == meeting.Decided {
		return -1
	}
	return int64(tk.meeting.Epoch)
}
