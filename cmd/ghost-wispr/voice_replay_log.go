package main

import (
	"slices"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// replayLog is everything a replay saw happen, each with its time on the
// wall clock and the recorder session that played then (Recording).
type replayLog struct {
	// recording is the recorder session that plays, or that played last
	// (replaySessions.playing); the rig sets it before anything is kept.
	recording func() string

	mu            sync.Mutex
	dispatch      []dispatchCall
	lookups       []envoyLookup
	sends         []envoySend
	writes        []dispatchWrite
	notices       []envoyNotice
	spoken        []spokenText
	segments      []heardSegment
	replies       []replyEntry
	calls         []functionCall
	conversations []conversationEntry
	exchanges     []exchangeEntry
}

// exchangeEntry is one exchange the loop opened in a recorder session: its
// number there, from 1, as the loop numbers them (each wake of a session
// that plays opens the next), and when its wake was heard (the loop's
// wake_heard timing line). An exchange ends before the next one opens, and
// the voice's audio is held between exchanges, so a speech that starts
// after an exchange opened and before the next starts in it.
type exchangeEntry struct {
	Recording string
	N         int
	At        time.Time
}

// functionCall is one function call the loop ran on the function set: its
// recorder session and exchange (as the loop gave them, tools.Call), when it
// began, its arguments, and its result.
type functionCall struct {
	At        time.Time
	Recording string
	Exchange  int
	Name      string
	Args      string
	Status    string
	Output    string
	Took      time.Duration
}

// conversationEntry is one conversation the voice opened (loggedVoice): its
// number in the run, from 1, its recorder session, when the loop opened it,
// and whether it is one session for the meeting (GPT-Live) or one for an
// exchange (Deepgram; voice.Voice.KeepsSession).
type conversationEntry struct {
	N       int
	Session string
	Opened  time.Time
	Keeps   bool
}

// dispatchCall is one Dispatch read the voice's functions made.
type dispatchCall struct {
	At        time.Time
	Recording string
	Took      time.Duration
	Method    string
	Argument  string
	Err       string
}

// envoyLookup is one read of Envoy's registry: a session's state and title
// (Call lookup), a title's sessions (sessions), or a role's holder (role,
// Session "role:<name>", Holder its holder, State and Title the holder's).
type envoyLookup struct {
	At        time.Time
	Recording string
	Call      string
	Session   string
	State     envoy.SessionState
	Title     string
	Holder    string
	Err       string
}

// envoySend is one dry send, or one dry publish to a role (Role set, Target
// "role:<name>", Holder its holder as the newest role read gave it).
// Required replies are questions, optional replies are tells, and a message
// that asks no reply withdraws an earlier one (the undo function).
type envoySend struct {
	At        time.Time
	Recording string
	Target    string
	Role      string
	Holder    string
	// Title is the recipient's registry title as the newest lookup that
	// answered read it when the send began, in any meeting, or as the send's
	// own lookup read it; TitleRead says a lookup answered at all. A
	// successful lookup with no title clears an older title; a failed one is
	// no evidence. A title target is judged on these alone, so a lookup after
	// the send never changes its score (Sol's fourth and fifth reviews of
	// #224).
	Title     string
	TitleRead bool
	Text      string
	Reply     envoy.Reply
	InReplyTo string
	EventID   string
	State     envoy.SessionState
}

// act is the function that made the send: ask_agent, tell_agent, or undo.
func (s *envoySend) act() string {
	switch s.Reply {
	case envoy.ReplyNone:
		return "undo"
	case envoy.ReplyOptional:
		return "tell_agent"
	default:
		return "ask_agent"
	}
}

// kind is the send's kind in the report: a send to a session, or a publish
// to a role.
func (s *envoySend) kind() string {
	if s.Role != "" {
		return "publish"
	}
	return "send"
}

// dispatchWrite is one dry Dispatch write: its Writer method, the function
// that makes it (Name; a comment's is resolved from the voice record, as
// comment and put_notes both comment), whom it writes to (an issue, a
// project, a comment or an ask), what it would have written, and the link
// the dry write answered with.
type dispatchWrite struct {
	At        time.Time
	Recording string
	Method    string
	Name      string
	Target    string
	Title     string
	For       string
	Text      string
	Link      string
}

// envoyNotice is one notice the loop sent (LoopConfig.Notice), dry: a
// message that asks no reply, to the sender of a message nobody heard.
type envoyNotice struct {
	At        time.Time
	Recording string
	Target    string
	InReplyTo string
	Text      string
}

// spokenText is one speech of the voice, by its per-speech id (K1's Speech):
// the conversation that spoke it (conversationEntry.N, 0 when the log never
// saw its words), when the voice said its first words (or, before any, when
// the speaker started it), its words, when the speaker took its first audio
// (zero: never), and how and when it ended: played to its end, or cut.
// Joined says the speaker played its audio in a speech another owner
// started (audio.JoinEvent): it has no start of its own, and it played
// somewhere from JoinedFrom to JoinedTo, that speech's start and end (zero
// when the log never saw them), which JoinedCut says was cut.
type spokenText struct {
	At           time.Time
	Recording    string
	Conversation int
	Speech       uint64
	Text         string
	Played       time.Time
	Ended        bool
	EndedAt      time.Time
	Cut          bool
	Joined       bool
	JoinedFrom   time.Time
	JoinedTo     time.Time
	JoinedCut    bool
}

// state is what became of the speech: played whole, cut, played inside
// another speech (cut, when that one was), or never played. A speech the
// speaker never ended was cut by the replay's end.
func (s *spokenText) state() string {
	switch {
	case s.Played.IsZero() && s.Joined && s.JoinedCut:
		return "played inside another speech, cut"
	case s.Played.IsZero() && s.Joined:
		return "played inside another speech"
	case s.Played.IsZero():
		return "never played"
	case s.Ended && !s.Cut:
		return "played"
	}
	return "cut"
}

// heardSegment is one final the live transcription gave while a session
// played, as the replay kept it for the session's transcript.
type heardSegment struct {
	At      time.Time
	Session string
	Speaker int
	Text    string
}

// replyEntry is a recorded reply and what became of it: when the replay
// delivered it to the loop (At), the Envoy event it came as, whether the
// loop held it, as its voice record read just after the delivery (a
// session's end clears every hold), and why it was not delivered.
type replyEntry struct {
	Reply     corpusReply
	At        time.Time
	Delivered bool
	Held      bool
	EventID   string
	Why       string
}

// recordingNow is the recorder session that plays, or that played last; ""
// before any played, or with no hook set. An operation takes it when it
// begins and keeps it to its entry: one that finishes after the next
// meeting began is still its own meeting's.
func (l *replayLog) recordingNow() string {
	if l.recording == nil {
		return ""
	}
	return l.recording()
}

// operation is when an operation began, and the recorder session it began in
// (recordingNow then), for its entry.
type operation struct {
	at        time.Time
	recording string
}

// begin is an operation beginning now.
func (l *replayLog) begin() operation { return operation{at: time.Now(), recording: l.recordingNow()} }

// called, lookedUp, sent, wrote and noticed keep an operation's entry, with
// the Recording it took when it began.
func (l *replayLog) called(c *dispatchCall) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dispatch = append(l.dispatch, *c)
}

func (l *replayLog) lookedUp(c *envoyLookup) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lookups = append(l.lookups, *c)
}

func (l *replayLog) sent(s *envoySend) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sends = append(l.sends, *s)
}

func (l *replayLog) wrote(w *dispatchWrite) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.writes = append(l.writes, *w)
}

func (l *replayLog) noticed(n *envoyNotice) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.notices = append(l.notices, *n)
}

// readOf is session's state and title as the newest lookup that answered
// read them; ok is false when none answered.
func (l *replayLog) readOf(session string) (state envoy.SessionState, title string, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.lookups) - 1; i >= 0; i-- {
		if c := &l.lookups[i]; c.Call == "lookup" && c.Session == session && c.Err == "" {
			return c.State, c.Title, true
		}
	}
	return "", "", false
}

// holderOf is role's holder and its state as the newest role read that
// answered read them.
func (l *replayLog) holderOf(role string) (holder string, state envoy.SessionState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.lookups) - 1; i >= 0; i-- {
		if c := &l.lookups[i]; c.Call == "role" && c.Session == "role:"+role && c.Err == "" {
			return c.Holder, c.State
		}
	}
	return "", ""
}

// said keeps the words the voice said in speech, at at, in conversation
// (conversationEntry.N): a speech's words can come in parts, which the loop
// joins as they come (loopSaid).
func (l *replayLog) said(speech uint64, text string, at time.Time, conversation int) {
	recording := l.recordingNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := l.speechLocked(speech); s != nil {
		if s.Text == "" {
			s.At = at
		}
		s.Text += text
		if s.Conversation == 0 {
			s.Conversation = conversation
		}
		return
	}
	l.spoken = append(l.spoken, spokenText{At: at, Recording: recording, Conversation: conversation, Speech: speech, Text: text})
}

// played notes that the speaker took speech's first audio at at.
func (l *replayLog) played(speech uint64, at time.Time) {
	recording := l.recordingNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.speechLocked(speech)
	if s == nil {
		l.spoken = append(l.spoken, spokenText{At: at, Recording: recording, Speech: speech})
		s = &l.spoken[len(l.spoken)-1]
	}
	if s.Played.IsZero() {
		s.Played = at
	}
}

// ended notes that speech ended at at: played to its end, or cut.
func (l *replayLog) ended(speech uint64, cut bool, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := l.speechLocked(speech); s != nil {
		s.Ended, s.EndedAt, s.Cut = true, at, cut
	}
}

// joinedIn notes that the speaker played speech's audio in a speech another
// owner started, which the speaker started at from and ended at to, cut or
// not.
func (l *replayLog) joinedIn(speech uint64, from, to time.Time, cut bool) {
	recording := l.recordingNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.speechLocked(speech)
	if s == nil {
		l.spoken = append(l.spoken, spokenText{At: time.Now(), Recording: recording, Speech: speech})
		s = &l.spoken[len(l.spoken)-1]
	}
	s.Joined, s.JoinedFrom, s.JoinedTo, s.JoinedCut = true, from, to, cut
}

// opened keeps a conversation the voice opened now in session, and returns
// its number in the run.
func (l *replayLog) opened(session string, keeps bool) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.conversations) + 1
	l.conversations = append(l.conversations, conversationEntry{N: n, Session: session, Opened: time.Now(), Keeps: keeps})
	return n
}

// ran keeps a function call the loop ran.
func (l *replayLog) ran(c *functionCall) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, *c)
}

// woke keeps the exchange a wake heard at at opened in session; a wake with
// no recorder session opens no numbered exchange.
func (l *replayLog) woke(session string, at time.Time) {
	if session == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 1
	for i := range l.exchanges {
		if l.exchanges[i].Recording == session {
			n++
		}
	}
	l.exchanges = append(l.exchanges, exchangeEntry{Recording: session, N: n, At: at})
}

// speechLocked is the entry of speech, or nil. The caller holds mu.
func (l *replayLog) speechLocked(speech uint64) *spokenText {
	for i := len(l.spoken) - 1; i >= 0; i-- {
		if l.spoken[i].Speech == speech {
			return &l.spoken[i]
		}
	}
	return nil
}

func (l *replayLog) heard(s *heardSegment) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.segments = append(l.segments, *s)
}

func (l *replayLog) replied(r *replyEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.replies = append(l.replies, *r)
}

// snapshot is a copy of what the log holds, for the report.
func (l *replayLog) snapshot() *replayLog {
	l.mu.Lock()
	defer l.mu.Unlock()
	return &replayLog{
		dispatch: slices.Clone(l.dispatch), lookups: slices.Clone(l.lookups), sends: slices.Clone(l.sends),
		writes: slices.Clone(l.writes), notices: slices.Clone(l.notices), spoken: slices.Clone(l.spoken),
		segments: slices.Clone(l.segments), replies: slices.Clone(l.replies), calls: slices.Clone(l.calls),
		conversations: slices.Clone(l.conversations), exchanges: slices.Clone(l.exchanges),
	}
}
