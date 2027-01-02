package nativeclient

import (
	"cmp"
	"time"
)

// Times are the periods and limits of a session. A zero field has its value of DefaultTimes.
//
// Repeat is the wait before a call without an answer goes again. It doubles, and RepeatMost is the longest one, the
// random part of up to a quarter included; for a call about the session's own mail that part comes on top.
// RepeatList stands in its place for a list that no answer has come to, but not for the one that ends the session. It
// is longer than the 9 seconds for which the read service works on a call, so that the service does no list twice.
// PauseLeast is the shortest wait after an answer that names one.
//
// ClaimMost is the longest wait between two claims of the session's own accord, before a random part of up to a
// quarter, and ClaimQuiet how long after the last one the next goes at once. ClaimLate is how long a claim can still
// be on its way, and a heartbeat's time. LookAgain is how old the last answered look at a role that the host no
// longer has may be before a heartbeat brings the next one: the role's lease can name the session again at any time.
// ReadAnew is how old the last read from the first message is when a push brings the next one. LossWithin is when
// the host hears at the latest that a role is lost. Still is after how long a role that does not move is told and
// logged.
//
// Heartbeat is the period of the session's heartbeat, HeartbeatAnswer how long one waits for its answer, and
// HeartbeatMost the longest pause before one that was not taken goes again. The last two together part two
// heartbeats at most while none is taken, and the read service counts on 40 seconds.
//
// Dial bounds one whole dial. A connection that stood for less than Lasting counts as a dial that failed.
// Redial is the longest pause before the first new dial, and before a heartbeat that was not taken goes again
// for the first time. It doubles up to HeartbeatMost. PutOff is the pause after the host's last
// answer for a role, before the first item that it has put off comes again.
//
// End is how long a release, or an end whose ctx has no deadline, waits for the host's answers and their receipts.
// Farewell is the longest wait of an end for the answer to the session's last heartbeat. Where ctx has a deadline, a
// session with mail of its own waits for that answer, and for the one to the end of its list, as long as time is left.
type Times struct {
	Repeat, RepeatList, RepeatMost            time.Duration
	PauseLeast                                time.Duration
	ClaimMost, ClaimQuiet                     time.Duration
	ClaimLate, LookAgain                      time.Duration
	ReadAnew                                  time.Duration
	LossWithin                                time.Duration
	Still                                     time.Duration
	Heartbeat, HeartbeatAnswer, HeartbeatMost time.Duration
	Dial, Redial, Lasting                     time.Duration
	PutOff                                    time.Duration
	End, Farewell                             time.Duration
}

// DefaultTimes are the times that the shared rules of role mail name.
func DefaultTimes() Times {
	return Times{
		Repeat: 5 * time.Second, RepeatList: 10 * time.Second, RepeatMost: 30 * time.Second, PauseLeast: time.Second,
		ClaimMost: time.Minute, ClaimQuiet: time.Minute, ClaimLate: 12 * time.Minute, LookAgain: 5 * time.Minute, ReadAnew: time.Minute,
		LossWithin: 5 * time.Second, Still: 2 * time.Minute,
		Heartbeat: 90 * time.Second, HeartbeatAnswer: 10 * time.Second, HeartbeatMost: 30 * time.Second,
		Dial: 20 * time.Second, Redial: 4 * time.Second, Lasting: 10 * time.Second, PutOff: 5 * time.Second,
		End: 10 * time.Second, Farewell: 5 * time.Second,
	}
}

func (t Times) withDefaults() Times {
	d := DefaultTimes()
	for _, f := range []struct{ own, standard *time.Duration }{
		{&t.Repeat, &d.Repeat}, {&t.RepeatList, &d.RepeatList}, {&t.RepeatMost, &d.RepeatMost}, {&t.PauseLeast, &d.PauseLeast}, {&t.ClaimMost, &d.ClaimMost},
		{&t.ClaimQuiet, &d.ClaimQuiet}, {&t.ClaimLate, &d.ClaimLate}, {&t.LookAgain, &d.LookAgain}, {&t.ReadAnew, &d.ReadAnew}, {&t.LossWithin, &d.LossWithin},
		{&t.Still, &d.Still}, {&t.Heartbeat, &d.Heartbeat}, {&t.HeartbeatAnswer, &d.HeartbeatAnswer},
		{&t.HeartbeatMost, &d.HeartbeatMost}, {&t.Dial, &d.Dial}, {&t.Redial, &d.Redial}, {&t.Lasting, &d.Lasting},
		{&t.PutOff, &d.PutOff}, {&t.End, &d.End}, {&t.Farewell, &d.Farewell},
	} {
		*f.own = cmp.Or(*f.own, *f.standard)
	}
	return t
}
