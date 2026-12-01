package main

import (
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// replayLog is everything a replay saw happen, each with its time on the
// wall clock and the recorder session that played then (Recording).
type replayLog struct {
	// recording is the recorder session that plays, or that played last
	// (replaySessions.playing); the rig sets it before anything is kept.
	recording func() string

	mu       sync.Mutex
	dispatch []dispatchCall
	lookups  []envoyLookup
	sends    []envoySend
	pending  []givenText // texts the voice was given that the engine has not taken
	spoken   []spokenText
	timings  []timingEvent
	segments []playedSegment
	replies  []replyEntry
	// held is each held answer the Concierge's model spoke, from its log,
	// and heardAnswers each the Supervisor reported heard (Concierge.Spoken).
	held         []heldSpeak
	heardAnswers []heardHeld
}

// heldSpeak is a held answer the Concierge's model spoke (speak_held): when
// its text was queued, its task, and the text. Queued is not heard: it
// counts once the Supervisor reports it heard (heardHeld).
type heldSpeak struct {
	At   time.Time
	Task string
	Text string
}

func (l *replayLog) spokeHeld(s *heldSpeak) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held = append(l.held, *s)
}

// heardHeld is the Supervisor's report that a held answer it took played to
// its end (voice.Concierge.Spoken): when, and its task. It makes it of the
// speech that played the answer, the one it gave the answer to, whatever
// words the voice said it in; a speech cut short, or never played, makes
// none.
type heardHeld struct {
	At   time.Time
	Task string
}

func (l *replayLog) heardHeldAnswer(h heardHeld) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.heardAnswers = append(l.heardAnswers, h)
}

type dispatchCall struct {
	At        time.Time
	Recording string
	Took      time.Duration
	Method    string
	Argument  string
	Err       string
}

// envoyLookup is one registry lookup of an Envoy session (Session).
type envoyLookup struct {
	At        time.Time
	Recording string
	Session   string
	State     envoy.SessionState
	Title     string
	Err       string
}

// envoySend is one dry send or role publish. By what it asks of its
// recipient (Reply), a question that requires a reply is the act ask_agent; a
// notice that takes a reply when one comes is tell_agent; and one that asks
// none is a notice that ends, replaces or cancels a question
// (internal/concierge/nevermind.go), never an act. Role is the role a
// publish went to, whose live holder is Target.
type envoySend struct {
	At        time.Time
	Recording string
	Target    string
	// Title is the recipient's registry title as the newest lookup that
	// answered read it when the send began, in any meeting, or as the send's
	// own lookup read it; TitleRead says a lookup answered at all. A
	// successful lookup with no title clears an older title; a failed one is
	// no evidence. A title target is judged on these alone, so a lookup after
	// the send never changes its score (Sol's fourth and fifth reviews of
	// #224).
	Title     string
	TitleRead bool
	Role      string
	Text      string
	Reply     envoy.Reply
	InReplyTo string
	EventID   string
	State     envoy.SessionState
}

// act is the send's kind: ask_agent, tell_agent, or notice.
func (s *envoySend) act() string {
	switch s.Reply {
	case envoy.ReplyNone:
		return "notice"
	case envoy.ReplyOptional:
		return "tell_agent"
	}
	return "ask_agent"
}

type givenText struct {
	text string
	mode voice.SayMode
}

// spokenText is one text voice A synthesised, or one speech of voice B or C
// (Own), with the words the voice said in it: when it began, in which mode
// voice A was given it, how long its audio is, when the speaker played its
// first frame (zero: never), and whether it played its last. A speech of
// voice B or C grows as it is written: it played whole when the voice ended
// it (Ended) and the speaker had played all of it (Through).
type spokenText struct {
	At        time.Time
	Recording string
	Text      string
	Mode      voice.SayMode
	Length    time.Duration
	Played    time.Time
	Whole     bool
	Own       bool
	Ended     bool
	Through   time.Duration
}

// whole reports whether the speaker played the text to its end.
func (s *spokenText) whole() bool {
	if s.Own {
		return s.Ended && s.Through+time.Millisecond >= s.Length
	}
	return s.Whole
}

// state is what became of the text: played whole, cut, or never played.
func (s *spokenText) state() string {
	switch {
	case s.Played.IsZero():
		return "never played"
	case s.whole():
		return "played"
	}
	return "cut"
}

// mode is how the report names the text: voice A's mode, or a driving
// voice's own words.
func (s *spokenText) mode() string {
	if s.Own {
		return "own words"
	}
	return s.Mode.String()
}

type timingEvent struct {
	At      time.Time
	Event   string
	Session string
}

type playedSegment struct {
	At      time.Time
	Session string
	Speaker int
	Text    string
}

// replyEntry is a recorded reply and what became of it: when the replay
// delivered it (At), the replayed question it answered (Task, the dry send's
// event), the session it came as from, how its question was found, and why
// it was not delivered.
type replyEntry struct {
	Reply     corpusReply
	At        time.Time
	Delivered bool
	Task      string
	AsFrom    string
	How       string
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

// called, lookedUp and sent keep an operation's entry, with the Recording it
// took when it began.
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

// readOf is session's state and title as the newest lookup that answered
// read them; ok is false when none answered.
func (l *replayLog) readOf(session string) (state envoy.SessionState, title string, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.lookups) - 1; i >= 0; i-- {
		if l.lookups[i].Session == session && l.lookups[i].Err == "" {
			return l.lookups[i].State, l.lookups[i].Title, true
		}
	}
	return "", "", false
}

// sendsBefore are the dry sends made before at, oldest first by their send
// times: two sends running together can be kept in the other order. Two
// sent at one instant keep the order they were kept in.
func (l *replayLog) sendsBefore(at time.Time) []envoySend {
	l.mu.Lock()
	defer l.mu.Unlock()
	var sends []envoySend
	for i := range l.sends {
		if l.sends[i].At.Before(at) {
			sends = append(sends, l.sends[i])
		}
	}
	sort.SliceStable(sends, func(i, j int) bool { return sends[i].At.Before(sends[j].At) })
	return sends
}

// given notes the mode of a text voice A was given, for the engine.
func (l *replayLog) given(text string, mode voice.SayMode) {
	if strings.TrimSpace(text) == "" {
		return // voice A says nothing for it
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending = append(l.pending, givenText{text: text, mode: mode})
}

// spokenBegin keeps a text the engine was given at at, length long, in the
// mode voice A was given it: the oldest such text not taken yet. Older texts
// not taken were interrupted before voice A synthesised them. It returns the
// text's index, which tags its audio (textTag).
func (l *replayLog) spokenBegin(text string, at time.Time, length time.Duration) int {
	recording := l.recordingNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := spokenText{At: at, Recording: recording, Text: text, Length: length}
	if i := slices.IndexFunc(l.pending, func(g givenText) bool { return g.text == text }); i >= 0 {
		entry.Mode = l.pending[i].mode
		l.pending = l.pending[i+1:]
	}
	l.spoken = append(l.spoken, entry)
	return len(l.spoken) - 1
}

// maxTextTags is how many texts one audio tag tells apart: a tag is a sample
// value, and the newest text of a tag is meant.
const maxTextTags = 32000

// textTag is the sample value that tags text i's audio; never 0, so silence
// carries no tag.
func textTag(i int) int16 { return int16(i%maxTextTags + 1) }

// textOfTag is the newest text whose audio tag is tag, or -1.
func (l *replayLog) textOfTag(tag int16) int {
	if tag <= 0 || int(tag) > maxTextTags {
		return -1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	last := len(l.spoken) - 1
	if last < 0 {
		return -1
	}
	i := last - (last-(int(tag)-1))%maxTextTags
	if i < 0 || i > last {
		return -1
	}
	return i
}

// playedFrom notes that the speaker played text i's first frame at at.
func (l *replayLog) playedFrom(i int, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i < len(l.spoken) && l.spoken[i].Played.IsZero() {
		l.spoken[i].Played = at
	}
}

// playedWhole notes that the speaker played text i through: written of its
// audio, all of it, played. A driving voice's speech may grow after it.
func (l *replayLog) playedWhole(i int, written time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case i >= len(l.spoken):
	case l.spoken[i].Own:
		l.spoken[i].Through = max(l.spoken[i].Through, written)
	case written+time.Millisecond >= l.spoken[i].Length:
		l.spoken[i].Whole = true
	}
}

// speechBegin keeps a speech a driving voice began at at, and returns its
// index, which tags its audio (textTag).
func (l *replayLog) speechBegin(at time.Time) int {
	recording := l.recordingNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.spoken = append(l.spoken, spokenText{At: at, Recording: recording, Own: true})
	return len(l.spoken) - 1
}

// speechWords adds words the voice said in speech i.
func (l *replayLog) speechWords(i int, words string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.spoken[i].Text += words
}

// speechWritten adds d to the audio of speech i.
func (l *replayLog) speechWritten(i int, d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.spoken[i].Length += d
}

// speechEnded notes that the voice ended speech i: no more of it comes.
func (l *replayLog) speechEnded(i int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.spoken[i].Ended = true
}

func (l *replayLog) timed(e *timingEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.timings = append(l.timings, *e)
}

func (l *replayLog) heard(s *playedSegment) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.segments = append(l.segments, *s)
}

func (l *replayLog) replied(r *replyEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.replies = append(l.replies, *r)
}

// snapshot is a copy of what the log holds, for the report; a driving
// voice's words, sent in pieces, without the space around them.
func (l *replayLog) snapshot() *replayLog {
	l.mu.Lock()
	defer l.mu.Unlock()
	spoken := slices.Clone(l.spoken)
	for i := range spoken {
		if spoken[i].Own {
			spoken[i].Text = strings.TrimSpace(spoken[i].Text)
		}
	}
	return &replayLog{
		dispatch: slices.Clone(l.dispatch), lookups: slices.Clone(l.lookups), sends: slices.Clone(l.sends),
		spoken: spoken, timings: slices.Clone(l.timings), segments: slices.Clone(l.segments), replies: slices.Clone(l.replies),
		held: slices.Clone(l.held), heardAnswers: slices.Clone(l.heardAnswers),
	}
}
