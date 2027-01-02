package tools

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// toldRoom is what a file_issue call's result last had the voice tell the
// room in a recorder session: that it is not clear the room means project,
// or that only its key files the issue. id and title are the issue as
// issueKey has it. seq is the meeting's last line, open the length of its
// words, and erased the meeting's count of deletes, when the result came. heard
// is how much the room had said when the call's review first read the meeting.
// beside is set where another call filed another issue and the room said
// nothing between the two calls: that filing is no answer to this question.
type toldRoom struct {
	project, id, title string
	exchange, seq      int
	open, erased       int
	heard              int
	beside             bool
}

// heardSoFar is the length of the words in t that are not the voice's: how
// much the room had said, with the words that can be Wispr's own heard back.
func heardSoFar(t Talk) int {
	n := 0
	for _, l := range t.Lines {
		if l.Speaker != SpeakerWispr {
			n += len(l.Words)
		}
	}
	return n
}

// filedRoom is an issue that a file_issue call of a recorder session filed,
// and whose key the voice has not been heard to say: key is the issue's key,
// act the write's. seq is the meeting's last line when the result came, open
// the length of that line's words then, and erased the meeting's count of
// deletes.
type filedRoom struct {
	key, act      string
	exchange, seq int
	open, erased  int
}

// telling counts c, a file_issue call of a recorder session, as running until
// the function it returns gets c's result, which then notes what the result
// has the voice tell the room. For other calls it is nil.
func (s *Set) telling(c *Call) func(Result) {
	if c.Name != "file_issue" || c.SessionID == "" {
		return nil
	}
	s.mu.Lock()
	s.stateLocked(c.SessionID).calls++
	s.mu.Unlock()
	return func(result Result) { s.noteTold(c, result) }
}

// noteTold ends the count of c, and keeps what its result has the voice tell
// the room: a question or the key replaces what was kept. Any other answer
// about the same issue ends it, and so does an issue made, or an answer for
// another title in the same project: that can be the same issue with another
// title, in another project too, and then a sentence that the issue was not
// filed would be false. It is another issue where the room said nothing between
// the two calls: its filing is then one beside the kept question (toldRoom),
// and the room can hear of that filing alone, so neither it nor any other
// answer about that issue ends the question. A call that was cancelled before
// it made an issue told the room nothing. Every other result is noted among the
// results that reached the voice, with its title and the meeting's last line,
// for ownWords. A filing is kept too, until the voice says its key (Notice).
func (s *Set) noteTold(c *Call, result Result) {
	var args actArgs
	known := c.Talk != nil && decodeArgs(c, &args) == nil
	var issue issueKey
	var project string
	var t Talk
	if known {
		// Talk takes the loop's lock, so it is read before s.mu.
		project, _ = s.projectOf(c, args.Project)
		issue, t = issueOf(c.SessionID, project, strings.TrimSpace(args.Title)), c.Talk(c.Exchange)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stateLocked(c.SessionID)
	st.calls--
	if !known {
		return
	}
	// made: the issue is in Dispatch or can be there, as after a write with no
	// clear answer.
	heard, made := 0, c.created.Key != "" || c.unanswered
	if c.reviewed != nil {
		heard = c.reviewed.heardAtFirst
	}
	seq, open := lastSeq(t), 0
	for _, l := range t.Lines {
		if l.Seq == seq {
			open = len(l.Words)
		}
	}
	beside := slices.ContainsFunc(st.results, func(r toldResult) bool {
		return r.made && r.title != issue.title && r.heard == heard
	})
	if result.Status != StatusCancelled {
		st.results = append(st.results, toldResult{title: issue.title, seq: seq, heard: heard, made: made})
	}
	if made && result.Status == StatusOK {
		st.filed = append(st.filed, filedRoom{key: c.created.Key, act: c.act, exchange: c.Exchange, seq: seq, open: open, erased: t.Erased})
	}
	switch told := st.told; {
	case result.toldKey != "":
		st.told = &toldRoom{project: result.toldKey, id: sameAs(result.toldKey), title: issue.title, exchange: c.Exchange,
			seq: seq, open: open, erased: t.Erased, heard: heard, beside: beside}
	case told == nil || result.Status == StatusCancelled && !made:
	case made && told.title != issue.title && told.heard == heard:
		told.beside = true
	case made, told.title == issue.title && (told.id == issue.project || result.Status == StatusOK),
		told.id == issue.project && !told.beside && told.heard != heard:
		st.told = nil
	}
}

// Unanswered reports whether, in t, a call's result that had the voice ask the
// room about a project, or tell it that only the key files an issue, got no
// reply of the voice's, while no file_issue call of the session runs: the
// voice said nothing after the result, or the room has spoken after what it
// said. Either way the request ends with nothing filed and nothing said. It
// gives the project's key once, and from then on only the key said after t
// files there, as the room is then told. Like the question, it holds in the
// result's exchange and the next, and not after a delete. Words that can be
// Wispr's own heard back count here as the room's words: people answer that
// quickly. They never count as the room's key.
func (s *Set) Unanswered(session string, exchange int, t Talk) (key string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.reviews[session]
	if st == nil || st.calls > 0 {
		return "", false
	}
	return st.unansweredLocked(exchange, t)
}

// unansweredLocked is Unanswered for st, whose session runs no file_issue
// call. s.mu is held.
func (st *projectState) unansweredLocked(exchange int, t Talk) (key string, ok bool) {
	told := st.told
	switch {
	case told == nil:
		return "", false
	case t.Erased != told.erased || exchange > told.exchange+1:
		st.told = nil
		return "", false
	case exchange < told.exchange || voiceSpokeLast(t, told.seq) && !st.passedOverLocked(t):
		return "", false
	}
	st.told = nil
	st.needKey[told.id] = max(st.needKey[told.id], lastSeq(t))
	// The voice's notice that only the key files the issue is the unit's
	// line, as a key result is: the key said after it answers it.
	st.toldKeyLocked(told.project, t, true)
	if q := st.question; q != nil && q.id == told.id {
		st.question = nil
	}
	return told.project, true
}

// passedOverLocked reports whether the voice, since the result that told is
// about, spoke only of an issue filed beside it, in words such as "Filed as
// GARDEN-1." or "Done.": none of its words name told's project outside an
// issue's key. They told the room nothing of told's issue, so they are no reply
// about it. s.mu is held.
func (st *projectState) passedOverLocked(t Talk) bool {
	told := st.told
	if told == nil || !told.beside {
		return false
	}
	said := voiceSince(t, told.seq, told.open)
	return len(said) > 0 && !slices.ContainsFunc(said, func(words string) bool { return saysNumber(words, told.project, "") })
}

// Notice is what the room is owed where the voice let a file_issue result
// pass: the keys of the issues filed whose key the voice has not said (Filed,
// in the order filed), and the project whose key alone files an issue after
// a question, or the key's sentence, got no reply (Key, or none). With Other,
// the voice replied, but only about another issue, filed beside it.
// acts are Filed's writes.
type Notice struct {
	Filed []string
	Key   string
	Other bool
	acts  []string
}

// Words is what the room hears for n: that its issues were filed, and then
// that another was not, and that only its project's key files it.
func (n Notice) Words() string {
	filed := ""
	if len(n.Filed) > 0 {
		filed = FiledSentence(n.Filed)
	}
	switch {
	case n.Key == "":
		return filed
	case filed == "" && !n.Other:
		return KeySentence(n.Key)
	}
	return strings.TrimSpace(filed + " The other issue was not filed. If you still want it, say the project's key: " + n.Key + ".")
}

// FiledSentence is the unit's sentence that the issues with keys were filed,
// which the loop says where the voice did not say their keys.
func FiledSentence(keys []string) string {
	if len(keys) < 2 {
		return "Filed as " + strings.Join(keys, "") + "."
	}
	return "Filed as " + strings.Join(keys[:len(keys)-1], ", ") + " and " + keys[len(keys)-1] + "."
}

// Notice reports what the room is owed in t, at the end of an exchange,
// while no file_issue call of the session runs: each issue filed whose key
// the voice has not said since its result (voiceSaidKey: "Done." does not
// say it), and, unless the voice replied after the room's words, in words or
// in a speech that the meeting does not yet hold, the key that Unanswered
// gives. A reply only about another issue is none (passedOverLocked).
// A filing holds, as a question does, in its result's exchange and the
// next, and not after a delete, nor once the room had it undone; while an
// undo of it runs, it waits for the next Notice. It stays owed until the loop
// says it (Said).
func (s *Set) Notice(session string, exchange int, t Talk, replied bool) (n Notice, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.reviews[session]
	if st == nil || st.calls > 0 {
		return Notice{}, false
	}
	for _, f := range s.unsaidLocked(session, st, exchange, t) {
		n.Filed, n.acts = append(n.Filed, f.key), append(n.acts, f.act)
	}
	if other := st.passedOverLocked(t); other || !replied {
		n.Key, n.Other = st.unansweredLocked(exchange, t)
		n.Other = n.Other && other
	}
	return n, len(n.Filed) > 0 || n.Key != ""
}

// Saying is what of n the loop says now, with the meeting as t: n's key, and
// each of its filings that Notice would still give, in its exchange or not.
// Just before the loop speaks, this keeps the room from hearing that an
// issue is filed that was undone meanwhile, or whose key the voice said.
func (s *Set) Saying(session string, t Talk, n Notice) Notice {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := Notice{Key: n.Key, Other: n.Other}
	st := s.reviews[session]
	if st == nil {
		return now
	}
	for _, f := range s.unsaidLocked(session, st, -1, t) {
		if slices.Contains(n.acts, f.act) {
			now.Filed, now.acts = append(now.Filed, f.key), append(now.acts, f.act)
		}
	}
	return now
}

// Said notes that the loop said n, or told the voice's model to: its filings
// are owed no more.
func (s *Set) Said(session string, n Notice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.reviews[session]; st != nil {
		st.filed = slices.DeleteFunc(st.filed, func(f filedRoom) bool { return slices.Contains(n.acts, f.act) })
	}
}

// unsaidLocked is the session's filings that are owed in t, in exchange
// (any, when it is negative), and drops those that end: a delete, a later
// exchange, an undo, or the voice's words with the key. A filing whose undo
// runs is kept and not given. s.mu is held.
func (s *Set) unsaidLocked(session string, st *projectState, exchange int, t Talk) []filedRoom {
	var owed []filedRoom
	st.filed = slices.DeleteFunc(st.filed, func(f filedRoom) bool {
		_, undone := s.undone[session][f.act]
		switch {
		case undone || t.Erased != f.erased || exchange > f.exchange+1 || voiceSaidKey(t, &f):
			return true
		case exchange >= 0 && exchange < f.exchange, s.undoingActLocked(session, f.act):
			return false
		}
		owed = append(owed, f)
		return false
	})
	return owed
}

// voiceSaidKey reports whether the voice said f's issue key in t after f's
// result: the project's word and then the number, in digits or spelled out,
// as GPT-Live's transcript has it ("GARDEN-1", "garden one"), both in one
// clause, in later lines, or in words that its line at the result grew by.
// The project's key alone does not say it, since the voice names the project
// in a question, or in the key's sentence, about another issue there too.
func voiceSaidKey(t Talk, f *filedRoom) bool {
	return slices.ContainsFunc(voiceSince(t, f.seq, f.open), func(words string) bool { return saysKey(words, f.key) })
}

// voiceSince is the voice's words in t after line seq, by line, and those that
// line seq itself grew by since it was open long.
func voiceSince(t Talk, seq, open int) []string {
	var said []string
	for _, l := range t.Lines {
		if l.Speaker != SpeakerWispr || l.Seq < seq {
			continue
		}
		words := l.Words
		if l.Seq == seq {
			words = words[min(open, len(words)):]
		}
		if strings.TrimSpace(words) != "" {
			said = append(said, words)
		}
	}
	return said
}

// saysKey reports whether words say the issue's key (voiceSaidKey).
func saysKey(words, key string) bool {
	project, number, _ := strings.Cut(key, "-")
	return saysNumber(words, project, number)
}

// saysNumber reports whether words name project with that number after it in
// one clause, or, for no number, with none.
func saysNumber(words, project, number string) bool {
	project = strings.ToLower(project)
	words = commaInNumber.ReplaceAllString(strings.ToLower(words), "$1$2")
	for _, clause := range strings.FieldsFunc(words, func(r rune) bool { return strings.ContainsRune(".,;:!?\u2014\n", r) }) {
		said := strings.FieldsFunc(clause, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
		for i, w := range said {
			rest := said[i+1:]
			if len(rest) > 0 && rest[0] == "dash" {
				rest = rest[1:]
			}
			if w == project && spokenNumber(rest) == number {
				return true
			}
		}
	}
	return false
}

// commaInNumber is a comma between the thousands of a number ("10,431").
var commaInNumber = regexp.MustCompile(`(\d),(\d{3})\b`)

// numberWords are the words that spell a number, by what each adds.
var numberWords = map[string]int{
	"zero": 0, "oh": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8,
	"nine": 9, "ten": 10, "eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15, "sixteen": 16,
	"seventeen": 17, "eighteen": 18, "nineteen": 19, "twenty": 20, "thirty": 30, "forty": 40, "fifty": 50,
	"sixty": 60, "seventy": 70, "eighty": 80, "ninety": 90, "hundred": 100, "thousand": 1000,
}

// spokenNumber is the number that words, in lower case, begin with, in
// digits, or "" for none: written so, or spelled out as a count ("one
// thousand and twenty seven") or in groups ("ten twenty seven", "one oh two
// seven").
func spokenNumber(words []string) string {
	if len(words) > 0 && words[0][0] >= '0' && words[0][0] <= '9' {
		return words[0]
	}
	var run []int
	for i, w := range words {
		n, ok := numberWords[w]
		if w == "and" && i > 0 && numberWords[words[i-1]] >= 100 {
			continue
		}
		if !ok {
			break
		}
		run = append(run, n)
	}
	digits, thousands, count, counted := "", 0, 0, false
	for i, n := range run {
		switch n {
		case 1000:
			thousands, count, counted = count*1000, 0, true
		case 100:
			count, counted = count*100, true
		default:
			count += n
			if i > 0 && run[i-1] >= 20 && run[i-1] < 100 && n > 0 && n < 10 {
				digits = digits[:len(digits)-1] // the unit of the tens before it
			}
			digits += strconv.Itoa(n)
		}
	}
	if counted {
		return strconv.Itoa(thousands + count)
	}
	return digits
}

// undoingActLocked reports whether a running call of session undoes act.
// s.mu is held.
func (s *Set) undoingActLocked(session, act string) bool {
	for _, call := range s.calls {
		if call.undoes != "" && call.undoes == act && call.session == session {
			return true
		}
	}
	return false
}

// voiceSpokeLast reports whether the voice said words in t after line seq
// and nothing came from the room after them, words that can be Wispr's own
// heard back included.
func voiceSpokeLast(t Talk, seq int) bool {
	last := -1
	for i, l := range t.Lines {
		if l.Speaker == SpeakerWispr && l.Seq > seq && strings.TrimSpace(l.Words) != "" {
			last = i
		}
	}
	return last >= 0 && !slices.ContainsFunc(t.Lines[last+1:], func(l Line) bool {
		return l.Speaker != SpeakerWispr && strings.TrimSpace(l.Words) != ""
	})
}
