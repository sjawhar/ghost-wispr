package voice

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The room's notice when the voice let a filing's question pass: after a
// result that sent it to ask the room about a project, or to have the room
// say the key, it made no call for the issue and said nothing, or said it and
// let the room's answer pass. The voice's model decides what it says, and it
// can say nothing; a request must never end with nothing filed and nothing
// said. So where the loop would end the exchange for quiet, and the voice has
// not spoken since the room's last line or since it got its last file_issue
// answer, it asks the function set whether such a result got no reply
// (Unanswered). The room then hears that nothing was filed and that the key
// files the issue, and from then on only the key does. Nothing here reads
// the room's words: the function set keeps where the result came, and the
// loop only which line is the last. A line that can be Wispr's own words
// heard back counts as the room's line here: people answer within the echo
// window, and the key alone right after Wispr's words that hold it is such
// a line. In a silent room that gives at most one notice for each question,
// which is true. Such a line still files nothing and is never the room's key.
//
// The same notice tells the room of an issue filed whose key the voice did
// not say: "Filed as GARDEN-1.". The room must hear which project has the
// issue, and "Done." does not say it. So the loop asks the function set at
// every quiet end, also after the voice replied, and the set gives the
// filings whose key no words of the voice hold since their result. That part
// plays no error sound, since nothing failed; it comes first, before any
// sentence that only the key files another issue.

// unanswered is a function set that says what the room is owed at the end of
// an exchange (tools.Set.Notice), checks it again just before the loop says
// it (Saying), and is told once it was said (Said).
type unanswered interface {
	Notice(session string, exchange int, t tools.Talk, replied bool) (tools.Notice, bool)
	Saying(session string, t tools.Talk, n tools.Notice) tools.Notice
	Said(session string, n tools.Notice)
}

// errNothingOwed is a try of a notice that found nothing left to say: the
// voice said the keys, or the issues were undone, before it.
var errNothingOwed = errors.New("nothing was owed any more")

// maxNoticeTries is how often the loop tries the notice on an engine that
// refused it: while the room or the voice is mid-turn it refuses.
const maxNoticeTries = 2

// silentNotice is the notice an exchange owes the room: what the function
// set gave (owed), and the line it answers, the last when the set was asked.
// tries counts the engine's tries; at is the meeting's last line when it was
// last said or given to the model, and triedAt the time; said is what the
// last try said, once the set checked it again.
type silentNotice struct {
	owed    tools.Notice
	said    tools.Notice
	seq     int
	tries   int
	at      int
	triedAt time.Time
	// saying is when the last try went to an engine that has not yet said
	// or refused it (Say); zero while no try waits.
	saying time.Time
	// instructed says the model was told to say it (Instructs, or Context),
	// with the error sound first when it says that nothing was filed; failed
	// is why that instruction was not sent.
	instructed bool
	failed     error
	done       bool // said, dropped or given up: nothing more is owed
}

// noticeInstruction has a model that cannot be given words to speak read
// them as they are (GPT-Live's prompting guide's form for verbatim words).
func noticeInstruction(words string) string {
	return "Read the following exactly, without an introduction or explanation: <say>" + words + "</say>"
}

// noticeWhat names o in the log: the keys it says are filed, and whether it
// says that only the key files an issue. It holds no words of the room.
func noticeWhat(o tools.Notice) string {
	filed := ""
	switch len(o.Filed) {
	case 0:
	case 1:
		filed = "that " + o.Filed[0] + " is filed"
	default:
		filed = "that " + strings.Join(o.Filed, " and ") + " are filed"
	}
	switch {
	case filed == "":
		return "the notice that only the key files the issue"
	case o.Key == "":
		return "the notice " + filed
	}
	return "the notice " + filed + " and that only the key files the other issue"
}

// noticeLocked is what the loop does where ex would end for quiet, or, with
// silent, where its voice has said nothing for silentAnswerWait while its
// conversation's work stays pending (silentAskLocked). An owed notice is
// said, or dropped once the voice has spoken since the room's words; while
// the engine has not answered its last try, the loop looks again every
// loopCheckEvery, up to the try's wait. Else, when the voice has no call
// under way, the function set is asked, off the lock, what the room is owed:
// an issue filed whose key the voice did not say, and, when the voice has not
// replied (voiceReplied), whether the room's words, or the silence after a
// result, got no reply about a filing. If nothing is owed, ex ends as it
// would, or waits on for its voice's work. A silent ask leaves askedSeq as it
// was, so the quiet end still asks about the same line: what is owed can
// change meanwhile. It reports whether ex goes on. l.mu is held.
func (l *Loop) noticeLocked(ex *loopExchange, silent bool) bool {
	if n := ex.notice; n != nil && !n.done {
		if n.saying.IsZero() {
			return l.owedNoticeLocked(ex, n)
		}
		// Another try now would be a second notice, or take one refusal
		// for two.
		if !l.now().Before(n.saying.Add(loopVoiceWait + loopCheckEvery)) {
			return false
		}
		ex.timer = l.after(loopCheckEvery, weakly(ex, l.quietWaited))
		return true
	}
	u, ok := l.cfg.Tools.(unanswered)
	tk := ex.talk
	// A paused talk is closing, and a deleted session's meeting keeps no line.
	if !ok || tk == nil || tk.conv == nil || tk.closing || len(tk.calls) > 0 ||
		!ex.bound || ex.sessionID == "" || l.offLocked() {
		return false
	}
	seq := roomSpokeLast(ex.meeting)
	if seq == 0 {
		seq = lastLine(ex.meeting)
	}
	if !silent {
		if seq <= ex.askedSeq {
			return false
		}
		ex.askedSeq = seq
	}
	t, session, n, replied := ex.meeting.talk(0), ex.sessionID, ex.n, ex.voiceReplied()
	l.later = append(l.later, func() {
		owed, ok := u.Notice(session, n, t, replied)
		if ok && l.oweNotice(ex, owed, seq) {
			return
		}
		// It ends now, as it would have: on a timer, a wake could still come
		// into it first. After a silent ask it waits on for its voice.
		l.quietWaited(ex)
	})
	return true
}

// oweNotice has ex owe the notice owed, for line seq, and says it. It
// reports whether ex goes on: no once the notice was dropped; yes, with
// nothing to do, once ex has ended.
func (l *Loop) oweNotice(ex *loopExchange, owed tools.Notice, seq int) bool {
	l.mu.Lock()
	defer l.unlock()
	if l.closed {
		return true
	}
	if ex.ended {
		l.logf("voice: the exchange ended before the loop could say %s", noticeWhat(owed))
		return true
	}
	l.reportNoticeLocked(ex)
	ex.notice = &silentNotice{owed: owed, seq: seq}
	return l.owedNoticeLocked(ex, ex.notice)
}

// owedNoticeLocked says n, which ex owes, unless the voice speaks or has
// called since the room's words, or its conversation can say nothing now: n
// is then dropped. Words of the voice since the room's drop only the part
// that only the key files the issue; where the set gave that part though the
// voice had replied (Notice.Other), only its words since line n.seq do. The
// filings' part asks whether the
// voice said their keys, and the function set checks that again just before
// the loop speaks. Filings that a speech or a call drops are not lost: the
// voice can be saying their keys, so the set is asked again at the next quiet
// end, and gives those it did not say. While a sound plays it looks again
// every loopCheckEvery, as for work not done, up to loopWorkWait after the
// last speech, and then says n all the same: the function set has taken the
// question, and only the key files the issue now. It reports whether ex goes
// on. l.mu is held.
//
// ex's talk and its conversation were set when the set was asked, and stay
// set. A talk that closes ends ex first, and a deleted session's meeting
// keeps no line, which voiceReplied counts as a reply. Of a conversation
// that can say nothing, a voice turned off that the loop has not yet seen is
// what is left.
func (l *Loop) owedNoticeLocked(ex *loopExchange, n *silentNotice) bool {
	tk := ex.talk
	if n.owed.Key != "" && (!n.owed.Other && ex.voiceReplied() || wisprSpokeSince(ex.meeting, n.seq)) {
		l.logf("voice: the notice that only the key files the issue was not said: the voice spoke after the room's words")
		n.owed.Key = ""
		if len(n.owed.Filed) == 0 {
			n.done = true
			return false
		}
	}
	why := ""
	switch {
	case tk.speaking:
		why = "the voice spoke after the room's words"
	case len(tk.calls) > 0:
		why = "the voice called after the room's words"
	case l.offLocked():
		why = "its conversation ended"
	case len(l.sounds) > 0 && l.now().Before(ex.lastSpeech().Add(loopWorkWait)):
		ex.timer = l.after(loopCheckEvery, weakly(ex, l.quietWaited))
		return true
	}
	if why != "" {
		n.done = true
		if len(n.owed.Filed) == 0 {
			l.logf("voice: %s was not said: %s", noticeWhat(n.owed), why)
			return false
		}
		if n.owed.Key != "" {
			l.logf("voice: %s was not said: %s", noticeWhat(tools.Notice{Key: n.owed.Key}), why)
		}
		ex.askedSeq = min(ex.askedSeq, n.seq-1)
		l.logf("voice: %s waits for the next quiet: %s", noticeWhat(tools.Notice{Filed: n.owed.Filed}), why)
		return false
	}
	l.sayNoticeLocked(ex, n)
	return true
}

// sayNoticeLocked has ex's conversation say n, and ex goes on as after an
// answer: its quiet counts from now. Just before it speaks, the function set
// checks again what is owed (noticeNow). An engine that speaks words as
// written says them (Sayer); another's model is told to say them, which it
// may not do, after the error sound when they say that nothing was filed.
// l.mu is held.
func (l *Loop) sayNoticeLocked(ex *loopExchange, n *silentNotice) {
	tk := ex.talk
	n.tries++
	n.at, n.triedAt = lastLine(ex.meeting), l.now()
	ex.workedAt = l.now()
	l.armQuietLocked(ex)
	if s, ok := tk.conv.(Sayer); ok {
		n.saying = l.now()
		tk.ops.push(func() {
			now, err := l.noticeNow(ex, n), errNothingOwed
			if words := now.Words(); words != "" {
				ctx, cancel := context.WithTimeout(l.ctx, loopVoiceWait)
				err = s.Say(ctx, words)
				cancel()
			}
			l.mu.Lock()
			defer l.unlock()
			l.noticeSaidLocked(ex, n, now, err)
		})
		return
	}
	n.instructed, n.done = true, true
	if n.owed.Key != "" {
		l.noticeSoundLocked(ex)
	}
	conv := tk.conv
	tk.ops.push(func() {
		now, err := l.noticeNow(ex, n), errNothingOwed
		if words := now.Words(); words != "" {
			ctx, cancel := context.WithTimeout(l.ctx, loopVoiceWait)
			if in, ok := conv.(Instructs); ok {
				err = in.Instruct(ctx, noticeInstruction(words))
			} else {
				err = conv.Context(ctx, noticeInstruction(words))
			}
			cancel()
		}
		l.mu.Lock()
		defer l.unlock()
		n.said = now
		if err != nil {
			n.failed = err
			return
		}
		l.noticeToldLocked(ex, now)
	})
}

// noticeNow is what of n the loop says now: the function set checks again,
// with the meeting as it is, which of its filings are still owed. l.mu is
// not held.
func (l *Loop) noticeNow(ex *loopExchange, n *silentNotice) tools.Notice {
	u, ok := l.cfg.Tools.(unanswered)
	l.mu.Lock()
	t, session := ex.meeting.talk(0), ex.sessionID
	l.unlock()
	if !ok {
		return n.owed
	}
	return u.Saying(session, t, n.owed)
}

// noticeToldLocked tells the function set that now was said, so its
// filings are owed no more. It runs off the lock. l.mu is held.
func (l *Loop) noticeToldLocked(ex *loopExchange, now tools.Notice) {
	if u, ok := l.cfg.Tools.(unanswered); ok && len(now.Filed) > 0 {
		session := ex.sessionID
		l.later = append(l.later, func() { u.Said(session, now) })
	}
}

// noticeSaidLocked takes what Say returned for n, which said now: a refusal
// is tried again at ex's next quiet, once; a second refusal, or a failure,
// plays the error sound where the notice says that nothing was filed, so the
// room is never left with nothing. A notice that the function set found
// nothing left of, when it was to be said, ends. l.mu is held.
func (l *Loop) noticeSaidLocked(ex *loopExchange, n *silentNotice, now tools.Notice, err error) {
	n.saying = time.Time{}
	n.said = now
	gone := ex.ended || l.offLocked()
	switch {
	case errors.Is(err, errNothingOwed):
		n.done = true
		l.logf("voice: %s was not said: the voice said the keys, or the issues were undone, before it", noticeWhat(n.owed))
	case err == nil && len(now.Filed) == 0:
		n.done = true
		l.logf("voice: the room's answer about a filing had no call and no words of the voice; the loop said that nothing was filed and that the key files it")
	case err == nil:
		n.done = true
		l.noticeToldLocked(ex, now)
		l.logf("voice: the voice did not say the key of an issue it filed; the loop said %s", strings.TrimPrefix(noticeWhat(now), "the notice "))
	case errors.Is(err, ErrSayRefused) && n.tries < maxNoticeTries && !gone:
		l.logf("voice: the voice's engine refused %s; it is tried again at the next quiet", noticeWhat(now))
	default:
		n.done = true
		why := "the engine refused it twice"
		switch {
		case !errors.Is(err, ErrSayRefused):
			why = "the engine failed: " + err.Error()
		case n.tries < maxNoticeTries:
			why = "the engine refused it"
		}
		switch {
		case gone:
			l.logf("voice: %s was not said (%s), and its exchange has ended: no sound", noticeWhat(now), why)
		case now.Key == "":
			l.logf("voice: %s was not said (%s); no sound, since the issues are filed", noticeWhat(now), why)
		default:
			l.noticeSoundLocked(ex)
			l.logf("voice: %s was not said (%s); the room heard the error sound", noticeWhat(now), why)
		}
	}
}

// noticeSoundLocked plays the error sound for ex's notice. l.mu is held.
func (l *Loop) noticeSoundLocked(ex *loopExchange) {
	l.playLocked(ErrorChime(), func(at monoclock.Stamp) {
		l.mu.Lock()
		defer l.unlock()
		l.exTimingLocked(ex, "error_sound", at, "reason", "notice")
	})
}

// reportNoticeLocked logs what came of the notice ex's model was told to
// say: words of the voice after it, or none. After the error sound, where it
// said that nothing was filed, the room heard only the sound then. It runs
// where ex's notice is replaced and where ex ends, so once for each notice.
// l.mu is held.
func (l *Loop) reportNoticeLocked(ex *loopExchange) {
	n := ex.notice
	if n == nil || !n.instructed {
		return
	}
	told := n.said
	if len(told.Filed) == 0 && told.Key == "" {
		told = n.owed
	}
	what, sound, only := noticeWhat(told), "", ""
	if n.owed.Key != "" {
		sound, only = "after the error sound, ", "; the room heard only the sound"
	}
	switch {
	case errors.Is(n.failed, errNothingOwed):
		l.logf("voice: %s was not given to the model: the voice said the keys, or the issues were undone, before it", what)
	case n.failed != nil && n.owed.Key != "":
		l.logf("voice: %s did not reach the model (%v); the room heard only the error sound", what, n.failed)
	case n.failed != nil:
		l.logf("voice: %s did not reach the model (%v)", what, n.failed)
	case wisprSpokeSince(ex.meeting, n.at):
		l.logf("voice: %sthe model said words on %s", sound, what)
	default:
		l.logf("voice: %sthe model said nothing on %s%s", sound, what, only)
	}
}

// roomSpokeLast is the last line with words in m when it is the room's, or
// words that can be Wispr's own heard back, which can be the room's quick
// answer; it is 0 when Wispr's line is the last.
func roomSpokeLast(m *loopMeeting) int {
	for i := len(m.lines) - 1; i >= 0; i-- {
		switch line := m.lines[i]; {
		case line.Words == "":
		case line.Speaker == tools.SpeakerRoom || line.Speaker == tools.SpeakerEcho:
			return line.Seq
		default:
			return 0
		}
	}
	return 0
}

// answeredAt is when the last line of the room's came, or the last that can
// be Wispr's own words heard back.
func (ex *loopExchange) answeredAt() time.Time {
	if ex.lastEcho.After(ex.lastRoom) {
		return ex.lastEcho
	}
	return ex.lastRoom
}

// voiceReplied reports whether the voice spoke after the room's last line,
// also in a speech whose words have not come as a line; or, when Wispr's
// line is the last, after the voice got its last file_issue answer: words
// said before it, such as "Let me check.", are no reply to it. ex has a talk.
func (ex *loopExchange) voiceReplied() bool {
	if roomSpokeLast(ex.meeting) != 0 {
		return ex.voiceLast.After(ex.answeredAt())
	}
	return ex.talk.filingReplied(ex.meeting)
}

// filingMark is when a conversation was last handed a file_issue answer,
// and the words of its meeting's last line then.
type filingMark struct {
	at    time.Time
	words string
}

func markFiling(m *loopMeeting, at time.Time) filingMark {
	mark := filingMark{at: at}
	if n := len(m.lines); n > 0 {
		mark.words = m.lines[n-1].Words
	}
	return mark
}

// filingReplied reports whether tk's voice spoke in m after it was last
// handed a file_issue answer: a speech of it began then or later, or the
// last line's words are not those of the last line then. Wispr's words join
// one line, so words of a speech that began before the answer and went on
// after it only grow that line, which the function set cannot see; a new
// line it sees by its Seq. Where it cannot tell, as for a line whose words
// changed in another way, it reports yes. With no answer, any speech of the
// voice's, or any line with words, is a reply.
func (tk *talk) filingReplied(m *loopMeeting) bool {
	if !tk.spokeAt.IsZero() && !tk.spokeAt.Before(tk.filing.at) {
		return true
	}
	n := len(m.lines)
	return n == 0 || m.lines[n-1].Words != tk.filing.words
}

// wisprSpokeSince reports whether m has a line of Wispr's with words after
// line seq.
func wisprSpokeSince(m *loopMeeting, seq int) bool {
	for _, line := range m.lines {
		if line.Speaker == tools.SpeakerWispr && line.Words != "" && line.Seq > seq {
			return true
		}
	}
	return false
}

// lastLine is the last line's number in m.
func lastLine(m *loopMeeting) int {
	last := 0
	for _, line := range m.lines {
		last = max(last, line.Seq)
	}
	return last
}
