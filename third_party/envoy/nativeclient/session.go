package nativeclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/listenerwire/native"
)

// Config is what a Session is started with.
//
// Session is the session's id, and ClientInstanceID names this process of it: a new one for each start of the
// program. PreviousSession is the session that this one replaces in the same process, or empty. Roles are the
// roles that the host wants from the start. Presence is what the session's heartbeat says of it. The session
// sets the two ids. It is called for each heartbeat and returns at once: while it does not, no heartbeat goes
// out. Clock and Log are clock.Real and slog.Default where they are nil. Mail is what the host has stored of the
// session's own mail, and Host is a SessionMailHost then. Where it is nil, the session takes no mail of its own.
//
// NewerWanted is for a program of which one process at a time does the work under the session: each heartbeat
// then asks whether a newer process of the session runs, and NewerCopy says it. ClientInstanceID is a UUID of
// version 7 then (native.OrderedInstanceID).
type Config struct {
	Session          string
	ClientInstanceID string
	PreviousSession  string
	Roles            []Role
	Host             Host
	Rights           Rights
	Dial             Dial
	Presence         func() native.Presence
	Times            Times
	Clock            clock.Clock
	Log              *slog.Logger
	Mail             *SessionMail
	NewerWanted      bool
}

// ErrNoEnd says that End did not end the list of the session's topics, since a Stop or a Close came before it.
var ErrNoEnd = errors.New("nativeclient: the session was stopped before, so its topics stay")

// Session is a session of an agent on the native path: it stays present, holds the roles that its host
// wants, takes in its own mail where Config.Mail says so, and gives the host their mail and its own. It ends by
// Stop, End or Close alone.
type Session struct {
	cfg    Config
	clock  clock.Clock
	times  Times
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	work   sync.WaitGroup
	turn   chan struct{}
	beaten chan struct{}
	linked chan struct{}
	said   chan struct{}
	words  []Word
	mail   *ownMail

	sending sync.Mutex
	modes   atomic.Pointer[[]string]

	unpushed atomic.Bool

	mu          sync.Mutex
	roles       map[Role]*holder
	rights      Rights
	changes     int
	link        *link
	ending      bool
	rolesUntil  time.Time
	endsBy      time.Time
	shortened   chan struct{}
	back        chan struct{}
	finished    map[*holder]bool
	allDone     chan struct{}
	shown       bool
	leaving     bool
	saidEnd     bool
	lingering   bool
	forGood     bool
	openBeat    chan struct{}
	openAtEnd   chan struct{}
	beatRefused string
	silentSince time.Time
	mailUntil   time.Time
	repairs     map[string]bool
	lastShown   *native.Presence
	copies      copies
}

// Start starts a session. It refuses an id that the contracts do not allow before it sends anything.
func Start(cfg Config) (*Session, error) {
	switch {
	case cfg.PreviousSession != "" && !native.ValidNativeSessionID(cfg.PreviousSession):
		return nil, fmt.Errorf("nativeclient: %q is not a session id of the native path", cfg.PreviousSession)
	case cfg.ClientInstanceID == "":
		return nil, errors.New("nativeclient: a session needs an id of its process")
	case cfg.NewerWanted && !native.OrderedInstanceID(cfg.ClientInstanceID):
		return nil, fmt.Errorf("nativeclient: %q is no UUID of version 7, so nobody can say which process of the session is newer", cfg.ClientInstanceID)
	case cfg.Host == nil || cfg.Dial == nil || cfg.Presence == nil:
		return nil, errors.New("nativeclient: a session needs a host, a dial and a presence")
	}
	mailHost, takesMail := cfg.Host.(SessionMailHost)
	switch {
	case cfg.Mail != nil && !takesMail:
		return nil, errors.New("nativeclient: a session with mail of its own needs a SessionMailHost")
	case cfg.Mail != nil && cfg.Mail.ListConfirmedAt.IsZero():
		return nil, errors.New("nativeclient: a session with mail of its own needs the time since when mail can be missing")
	}
	if _, err := native.PresenceKey(cfg.Session, cfg.ClientInstanceID); err != nil {
		return nil, err
	}
	for _, role := range cfg.Roles {
		if err := checkRole(role); err != nil {
			return nil, err
		}
	}
	s := &Session{
		cfg: cfg, clock: cfg.Clock, times: cfg.Times.withDefaults(), log: cfg.Log, turn: make(chan struct{}, 1), beaten: make(chan struct{}, 1), linked: make(chan struct{}, 1), said: make(chan struct{}, 1),
		roles: map[Role]*holder{}, rights: cfg.Rights, finished: map[*holder]bool{}, allDone: make(chan struct{}), shortened: make(chan struct{}, 1), back: make(chan struct{}, 1),
		repairs: map[string]bool{}, copies: newCopies(),
	}
	if s.clock == nil {
		s.clock = clock.Real()
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.log = s.log.With("session", cfg.Session)
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if cfg.Mail != nil {
		s.mail = newOwnMail(s, *cfg.Mail, mailHost)
		s.work.Go(s.mail.run)
		s.work.Go(s.mail.serve)
		if before := cfg.Mail.HandledBefore; before != nil {
			s.work.Go(func() { s.mail.takesOver(before) })
		}
	}
	for _, role := range cfg.Roles {
		_ = s.Claim(role, false)
	}
	s.work.Go(s.stayConnected)
	s.work.Go(s.watchHeartbeat)
	s.work.Go(s.tellWords)
	return s, nil
}

func checkRole(r Role) error {
	if _, err := native.RoleMailboxSubject(r.Project, r.Name); err != nil {
		return fmt.Errorf("nativeclient: %w", err)
	}
	return nil
}

func (s *Session) spread(d time.Duration) time.Duration {
	return d + time.Duration(rand.Int64N(int64(d)/4+1))
}

func (s *Session) holder(role Role) *holder {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ending || s.ctx.Err() != nil {
		return nil
	}
	if h := s.roles[role]; h != nil {
		return h
	}
	h := newHolder(s, role)
	s.roles[role] = h
	if l := s.link; l != nil {
		h.post(func() { h.connected(l, time.Time{}) })
	} else if s.rights.Context == "" {
		h.post(func() { h.given(false) })
	}
	s.work.Go(h.run)
	s.work.Go(func() { h.row.serve(s.ctx) })
	return h
}

func (s *Session) holders() []*holder {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]*holder, 0, len(s.roles))
	for _, h := range s.roles {
		all = append(all, h)
	}
	slices.SortFunc(all, func(a, b *holder) int {
		return cmp.Or(cmp.Compare(a.role.Project, b.role.Project), cmp.Compare(a.role.Name, b.role.Name))
	})
	return all
}

// Claim asks for a role, which the host then holds until it releases it or hears WordLost. After that
// word only another Claim brings it back, or one that had no answer yet: WordHeld can follow WordLost.
// After a Release or HandBack that has gone out and has no answer yet, the claim waits for that answer.
// A held answer still counts by its epoch after a repeat has gone out. It does not end a later Claim.
// byForce takes the role from the holder that the service names once it is asked. Where it names none, the
// claim goes softly first: a session that has got the role by then keeps it, and the host hears WordLost with
// it. One that this session may not see is the exception, and loses the role. Claim fails once End or Close
// was called.
func (s *Session) Claim(role Role, byForce bool) error {
	if err := checkRole(role); err != nil {
		return err
	}
	h := s.holder(role)
	if h == nil {
		return errEnded
	}
	h.post(func() { h.claimed(byForce) })
	return nil
}

var (
	errEnded = errors.New("nativeclient: the session is ending or has ended")
	errOver  = errors.New("nativeclient: no more requests go out over this connection")
)

// Release gives a role up, so that another session can take it. It returns at once. The role goes once the
// host has answered the items of it that it has and the service has taken the receipts, and after Times.End
// at the latest. The receipts that go out at once over a new connection have Times.Repeat there, also beyond that
// end. Where the lease was gone and a claim of the session can have won a new one, the release waits until a read
// names it.
//
// The host gets no further item and hears nothing more of the hold that it gives up, except what is on its way to
// Give or Tell at that moment: it answers such an item, and ignores a WordHeld, WordPending or WordLost of a role
// that it has given up.
func (s *Session) Release(role Role) { s.giveUp(role, false) }

// HandBack gives a role back in the same way: it becomes free after a while, in which this session can
// claim it again.
func (s *Session) HandBack(role Role) { s.giveUp(role, true) }

func (s *Session) giveUp(role Role, handsBack bool) {
	s.mu.Lock()
	h := s.roles[role]
	s.mu.Unlock()
	if h != nil {
		h.row.hush()
		h.post(func() {
			h.released(handsBack)
			h.row.listen()
		})
	}
}

// Status is what the session knows of each role that its host has named, in the order of their names.
func (s *Session) Status() []RoleStatus {
	holders := s.holders()
	all := make([]RoleStatus, 0, len(holders))
	for _, h := range holders {
		all = append(all, h.currentStatus())
	}
	return all
}

// SetRights gives the session what a new sign-in gave it. Where the rights are other ones, the session
// goes on over a new connection, and nothing of the old one goes over to it. Where they are the same, the
// connection stays, and the next one signs in with the new options. It answers a WordRightsWanted in both cases.
func (s *Session) SetRights(rights Rights) {
	s.mu.Lock()
	same := rights.Context == s.rights.Context && rights.Authority == s.rights.Authority
	s.rights = rights
	if !same {
		s.changes++
		for _, h := range s.roles {
			h.row.stop()
			h.post(h.changesRights)
		}
		if s.mail != nil {
			s.mail.cut(s.changes)
		}
	}
	s.mu.Unlock()
	switch {
	case !same:
		s.nudge()
	case s.mail != nil:
		s.mail.renewed(rights)
	}
}

// Change hands on changes of topics that the host has stored, in the order in which it has stored them. A change
// whose id the session has already is passed over, and a session without Config.Mail takes none.
func (s *Session) Change(changes ...TopicChange) {
	if s.mail != nil {
		changes = slices.Clone(changes)
		s.mail.post(func() { s.mail.changes(changes) })
	}
}

// MailStatus is how the session's own mail stands, the zero value for a session without Config.Mail.
func (s *Session) MailStatus() SessionMailStatus {
	if s.mail == nil {
		return SessionMailStatus{}
	}
	return s.mail.status()
}

func (s *Session) tell(w Word) {
	s.mu.Lock()
	s.words = append(s.words, w)
	s.mu.Unlock()
	select {
	case s.said <- struct{}{}:
	default:
	}
}

func (s *Session) tellWords() {
	for s.ctx.Err() == nil {
		s.mu.Lock()
		words := s.words
		s.words = nil
		s.mu.Unlock()
		for _, w := range words {
			s.callsHost("Tell "+string(w.Kind), func() { s.cfg.Host.Tell(w) })
		}
		select {
		case <-s.said:
		case <-s.ctx.Done():
		}
	}
}

func (s *Session) callsHost(method string, call func()) {
	since, returned := s.clock.Now(), make(chan struct{})
	s.work.Go(func() {
		timer := s.clock.NewTimer(s.times.Still)
		defer timer.Stop()
		select {
		case <-returned:
		case <-timer.C():
			s.log.Error("the host does not return", "method", method, "since", since)
		}
	})
	call()
	close(returned)
}

func (s *Session) nudge() {
	select {
	case s.turn <- struct{}{}:
	default:
	}
}

func (s *Session) present() (Rights, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rights, s.changes
}

func (s *Session) stayConnected() {
	tries, slow, given := 0, 0, true
	told := map[string]bool{}
	for s.ctx.Err() == nil {
		select {
		case <-s.turn:
		default:
		}
		rights, change := s.present()
		if has := rights.Context != ""; has != given {
			given = has
			for _, h := range s.holders() {
				h.post(func() { h.given(has) })
			}
			if s.mail != nil {
				s.mail.post(func() { s.mail.given(has) })
			}
			if !has {
				s.log.Error("the session has no rights, so none of its roles gets mail")
				s.tell(Word{Kind: WordNoRights})
			}
		}
		if !given {
			s.await(nil, 0)
			continue
		}
		lost := make(chan error, 1)
		l := &link{s: s, rights: rights, change: change, failures: map[string]bool{}}
		events := Events{
			Push: s.pushed,
			Lost: func(err error) {
				select {
				case lost <- err:
				default:
				}
			},
			Failed: func(err error) { l.warnOnce("NATS reports an error", err) },
		}
		if s.mail != nil {
			events.Live = func(header nats.Header, body []byte) {
				s.mail.post(func() { s.mail.arrives(liveText{l, header, body}) })
			}
		}
		ctx, cancel := s.clock.WithTimeout(s.ctx, s.times.Dial)
		conn, err := s.cfg.Dial(ctx, rights, events)
		cancel()
		if errors.Is(err, ErrOldPath) {
			s.leavesThePath()
			return
		}
		if err != nil {
			if s.ctx.Err() == nil {
				s.log.Warn("the session cannot connect", "error", err)
			}
			if word, once := refusedBy(err); once != "" {
				if !told[once] {
					told[once] = true
					s.tell(word)
				}
				s.await(nil, s.spread(doubled(s.times.Repeat, slow, s.times.RepeatMost)))
				slow++
				continue
			}
			s.await(nil, s.quickWait(tries))
			tries++
			continue
		}
		slow = 0
		clear(told)
		l.conn = conn
		began, broken := s.clock.Now(), false
		s.up(l)
		for s.ctx.Err() == nil {
			if err, broken = s.await(lost, 0); broken {
				s.log.Info("the session's connection is lost", "error", err)
				break
			}
			if _, now := s.present(); now != change {
				break
			}
		}
		lasted := s.clock.Now().Sub(began) >= s.times.Lasting
		s.down(l, lasted)
		switch {
		case lasted:
			tries = 0
		case broken:
			s.await(nil, s.quickWait(tries))
			tries++
		}
	}
}

func refusedBy(err error) (word Word, once string) {
	if held, is := errors.AsType[*ListHeldError](err); is {
		return Word{Kind: WordSignInRefused, Reason: held.reason()}, string(WordSignInRefused)
	}
	if !errors.Is(err, ErrPathUnknown) {
		return Word{}, ""
	}
	word.Kind = WordPathUnknown
	if unknown, is := errors.AsType[*PathUnknownError](err); is {
		word.Reason = unknown.Reason
	}
	return word, string(word.Kind) + " " + word.Reason
}

func (s *Session) leavesThePath() {
	s.log.Info("the session is on the old path, so it opens no connection any more")
	for _, h := range s.holders() {
		h.post(func() { h.given(false) })
	}
	if s.mail != nil {
		s.mail.post(func() {
			s.mail.given(false)
			s.mail.isOnOldPath = true
		})
	}
	s.tell(Word{Kind: WordOldPath})
}

func (s *Session) await(lost <-chan error, d time.Duration) (err error, broken bool) {
	var over <-chan time.Time
	if d > 0 {
		timer := s.clock.NewTimer(d)
		defer timer.Stop()
		over = timer.C()
	}
	select {
	case err = <-lost:
		return err, true
	case <-s.turn:
	case <-over:
	case <-s.ctx.Done():
	}
	return nil, false
}

func (s *Session) quickWait(tries int) time.Duration {
	most := doubled(s.times.Redial, tries, s.times.HeartbeatMost)
	return min(most, time.Second+time.Duration(rand.Int64N(int64(most))))
}

func (s *Session) up(l *link) {
	ctx, cancel := context.WithCancel(s.ctx)
	l.stop = cancel
	isUp := make(chan struct{})
	l.work.Go(func() {
		s.beat(ctx, l, sync.OnceFunc(func() {
			s.connects(l)
			close(isUp)
		}))
	})
	<-isUp
	l.work.Go(func() { s.tick(ctx) })
}

func (s *Session) connects(l *link) {
	s.mu.Lock()
	s.link = l
	holders := make([]*holder, 0, len(s.roles))
	for _, h := range s.roles {
		holders = append(holders, h)
	}
	now := s.clock.Now()
	late := s.ending && !now.Before(s.rolesUntil)
	var until time.Time
	if late {
		until = now.Add(s.endsBy.Sub(now) / 2)
		s.rolesUntil = until
	}
	s.mu.Unlock()
	select {
	case s.linked <- struct{}{}:
	default:
	}
	for _, h := range holders {
		h.post(func() { h.connected(l, until) })
	}
	if late {
		select {
		case s.back <- struct{}{}:
		default:
		}
	}
	if s.mail != nil {
		s.mail.post(func() { s.mail.connected(l) })
	}
}

func (s *Session) down(l *link, lasted bool) {
	s.mu.Lock()
	s.link = nil
	s.mu.Unlock()
	l.stop()
	for _, h := range s.holders() {
		h.row.stop()
		h.post(func() { h.disconnected(lasted) })
	}
	if s.mail != nil {
		s.mail.post(s.mail.disconnected)
	}
	l.conn.Close()
	l.work.Wait()
}

func (s *Session) pushed(body []byte) {
	push, err := native.DecodeRolePush(body)
	if err != nil {
		s.log.Warn("a push cannot be read", "error", err)
		return
	}
	for _, h := range s.holders() {
		if h.role.Name == push.Role {
			h.post(func() { h.pushed(push.HolderEpoch) })
		}
	}
}

func (s *Session) roleEnded(h *holder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished[h] = true
	if len(s.finished) == len(s.roles) {
		select {
		case <-s.allDone:
		default:
			close(s.allDone)
		}
	}
}

// Stop stops the program in order. It starts no item any more, waits for the host's answers to those that
// it has and for their receipts, and says goodbye. It releases a role that the host has given up or that the
// rights refuse, and an epoch that has come back with a restore. A later session of the agent takes the others over
// at once. The topics of the session's own mail stay, so that mail waits for its next program.
//
// A claim that went out and has no answer can still win. So where something is owed, or the host has given the
// role up, it asks the service who has the role until such a claim is settled, and gives up what one wins.
// Each answer counts while the roles' bound allows it, even after a later look has gone out. A newly found
// epoch gets its own receipt wait, shortened to fit the ending. An end can take its whole bound for that.
//
// It ends by the deadline of ctx, or within Times.End and Times.Farewell together where ctx has none. The goodbye
// keeps a share of that time, since without it the agent's next session waits until this one no longer counts as
// live. Each time the connection comes back only in that share, the receipts and the releases get half of what is
// left of it.
// It ends in Close, so no method of the host may call it, and one that does not return holds it up beyond every
// bound.
//
// A second Stop or End waits for the first one, or cuts it off when its own ctx is cancelled. A sooner deadline of its
// ctx shortens the first one, and the goodbye keeps its share of what is left. A later one changes nothing.
func (s *Session) Stop(ctx context.Context) { s.ends(ctx, false, false) }

// End ends the session for good: it does what Stop does, and ends the list of the session's topics too, so the
// service keeps no mail for it any more. For a session without Config.Mail the two are the same. During and
// after a Stop, and after a Close, it ends no list and says ErrNoEnd: the host then starts the session again and
// calls End.
//
// A nil does not say that the list has ended. It still stands where no try of its end was answered in time, for
// example if no connection came, and the service then goes on keeping mail for it.
func (s *Session) End(ctx context.Context) error {
	s.ends(ctx, true, false)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mail != nil && !s.forGood {
		return ErrNoEnd
	}
	return nil
}

func (s *Session) ends(ctx context.Context, forGood, handsOver bool) {
	now, wait, farewell := s.clock.Now(), s.times.End, s.times.Farewell
	if handsOver {
		wait, farewell = min(wait, handOverWait), min(farewell, handOverEnds)
	}
	by, named := ctx.Deadline()
	if named {
		left := by.Sub(now)
		farewell = min(farewell, left/2)
		if wait = left - farewell; handsOver {
			wait = min(wait, handOverWait)
		}
	}
	until := now.Add(wait)
	by = until.Add(farewell)
	s.mu.Lock()
	first := !s.ending
	shorter := !first && named && by.Before(s.endsBy)
	if first {
		s.forGood = forGood && s.ctx.Err() == nil
	}
	if first || shorter {
		if first || until.Before(s.rolesUntil) {
			s.rolesUntil = until
		}
		s.ending, s.endsBy, until = true, by, s.rolesUntil
	}
	none := len(s.roles) == 0
	s.mu.Unlock()
	isLate := false
	defer func() {
		if !isLate {
			s.Close()
		}
	}()
	if first || shorter {
		bound := wait + farewell
		for _, h := range s.holders() {
			h.post(func() { h.finish(until, bound) })
		}
	}
	if s.mail != nil {
		switch {
		case first:
			s.mail.finish(forGood, !none, handsOver)
		case shorter:
			s.mail.endsSooner()
		}
	}
	if !first {
		if shorter {
			select {
			case s.shortened <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
		case <-s.ctx.Done():
		}
		return
	}
	if !none {
		s.waitForTheRoles(ctx)
	}
	if s.mail != nil {
		farewell = s.endsTheMail(ctx, farewell, named && !handsOver)
	}
	isGone := s.farewell(ctx, farewell)
	if s.mail == nil || !forGood {
		return
	}
	s.within(ctx, &s.endsBy, s.mail.over)
	if !handsOver {
		return
	}
	s.awaitsIDs(ctx, now)
	if _, isOver := s.mail.lateLists(); s.ctx.Err() == nil && (!isGone || !isOver) {
		isLate = true
		go s.lingers(isGone)
	}
}

func (s *Session) endsTheMail(ctx context.Context, farewell time.Duration, isNamed bool) (share time.Duration) {
	s.mail.rolesAreThrough()
	s.within(ctx, &s.rolesUntil, s.mail.ready)
	s.leaves()
	if isNamed {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.endsBy.Sub(s.clock.Now())
	}
	return farewell
}

func (s *Session) leaves() {
	s.sending.Lock()
	defer s.sending.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaving, s.saidEnd = true, s.saidEnd || !s.shown || len(s.finished) == len(s.roles)
}

func (s *Session) endBounds() (until time.Time, share time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rolesUntil, s.endsBy.Sub(s.rolesUntil)
}

func (s *Session) waitForTheRoles(ctx context.Context) {
	for s.within(ctx, &s.rolesUntil, s.allDone) {
		s.mu.Lock()
		isRenewed, isUp := s.clock.Now().Before(s.rolesUntil), s.link != nil
		s.mu.Unlock()
		if !isRenewed && (isUp || s.within(ctx, &s.endsBy, s.back)) {
			return
		}
	}
}

func (s *Session) within(ctx context.Context, bound *time.Time, done <-chan struct{}) (isOver bool) {
	for {
		s.mu.Lock()
		timer := s.clock.NewTimerAt(*bound)
		s.mu.Unlock()
		select {
		case <-s.shortened:
			timer.Stop()
			continue
		case <-done:
		case <-timer.C():
			select {
			case <-done:
			case <-ctx.Done():
			case <-s.ctx.Done():
			default:
				isOver = true
			}
		case <-ctx.Done():
		case <-s.ctx.Done():
		}
		timer.Stop()
		return isOver
	}
}

// Close ends the session at once, as a crash would. Whatever the host still has comes again to the next
// holder of its role. It waits for the calls of the host that run, however long they take, so no method of the
// host may call it.
func (s *Session) Close() {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.work.Wait()
}

type link struct {
	s      *Session
	conn   Connection
	rights Rights
	change int
	stop   context.CancelFunc
	work   sync.WaitGroup

	mu       sync.Mutex
	failures map[string]bool
}

func (l *link) warnOnce(what string, err error) {
	why := err.Error()
	l.mu.Lock()
	known := l.failures[why]
	l.failures[why] = true
	l.mu.Unlock()
	if !known {
		l.s.log.Warn(what, "error", why)
	}
}

func (l *link) replaced() bool {
	l.s.mu.Lock()
	defer l.s.mu.Unlock()
	return l.change != l.s.changes
}

func (l *link) call(verb string, body []byte) (Pending, error) {
	subject, err := native.RoleCallSubject(verb, l.s.cfg.Session, l.rights.Context)
	if err != nil {
		return nil, err
	}
	return l.send(subject, newRequestID(), body, func() bool {
		return l.s.saidEnd || l.s.ending && verb == native.RoleCallVerbClaim
	})
}

func (l *link) sessionCall(verb, id string, body []byte, isEnd bool) (Pending, error) {
	subject, err := native.SessionServiceSubject(verb, l.s.cfg.Session, l.rights.Context)
	if err != nil {
		return nil, err
	}
	return l.send(subject, id, body, func() bool { return l.s.saidEnd && !isEnd })
}

func (l *link) send(subject, id string, body []byte, isLate func() bool) (Pending, error) {
	l.s.sending.Lock()
	defer l.s.sending.Unlock()
	l.s.mu.Lock()
	over := isLate() || l.change != l.s.changes
	l.s.mu.Unlock()
	if over {
		return nil, errOver
	}
	return l.conn.Send(subject, nats.Header{native.RoleAuthorityHeader: {l.rights.Authority}}, body, id)
}
