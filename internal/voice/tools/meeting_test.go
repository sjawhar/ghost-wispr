package tools

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// meeting is what was said in a test's recorder session, as the voice loop
// keeps it for Call.Talk: lines in order, the room's, the voice's and echoes,
// and how often words were deleted.
type meeting struct {
	mu       sync.Mutex
	lines    []Line
	seq      int
	exchange int
	erased   int
	interim  bool // the last line is the room's interim, which its next result replaces
}

func newMeeting() *meeting { return &meeting{exchange: 1} }

func (m *meeting) add(speaker Speaker, words string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.lines)
	switch {
	case m.interim && speaker != SpeakerWispr:
		m.lines[n-1].Words, m.lines[n-1].Speaker, m.interim = words, speaker, false
		return
	case speaker == SpeakerWispr && n > 0 && m.lines[n-1].Speaker == SpeakerWispr && m.lines[n-1].Exchange == m.exchange:
		m.lines[n-1].Words += " " + words
		return
	}
	m.seq++
	m.lines = append(m.lines, Line{Seq: m.seq, Exchange: m.exchange, Speaker: speaker, Words: words})
}

// room is what the room says; an interim is replaced by the room's next result.
func (m *meeting) room(words string) { m.add(SpeakerRoom, words) }
func (m *meeting) wispr(words string) {
	m.mu.Lock()
	m.interim = false
	m.mu.Unlock()
	m.add(SpeakerWispr, words)
}
func (m *meeting) echo(words string) { m.add(SpeakerEcho, words) }
func (m *meeting) interimOf(words string) {
	m.add(SpeakerRoom, words)
	m.mu.Lock()
	m.interim = true
	m.mu.Unlock()
}

func (m *meeting) next() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exchange++
	m.interim = false
}

// deleteLast deletes the room's last line, as a segment delete does: its words
// are cleared in place.
func (m *meeting) deleteLast() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.lines) - 1; i >= 0; i-- {
		if m.lines[i].Speaker != SpeakerWispr && m.lines[i].Words != "" {
			m.lines[i].Words = ""
			break
		}
	}
	m.erased++
}

// rewrite has the recorder write line seq again as words.
func (m *meeting) rewrite(seq int, words string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lines {
		if m.lines[i].Seq == seq {
			m.lines[i].Words = words
		}
	}
}

// erase deletes the whole meeting's words.
func (m *meeting) erase() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.lines {
		m.lines[i].Words = ""
	}
	m.erased++
}

func (m *meeting) talk(from int) Talk {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := Talk{Erased: m.erased}
	for _, l := range m.lines {
		if l.Exchange >= from {
			t.Lines = append(t.Lines, l)
		}
	}
	return t
}

func (m *meeting) all() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []string
	for _, l := range m.lines {
		all = append(all, string("rwe"[l.Speaker])+":"+l.Words)
	}
	return strings.Join(all, " | ")
}

// fileIssueCall is a file_issue call of meeting-1 for title in project, in
// exchange, with heard as the room's words.
func fileIssueCall(id, project, title string, exchange int, heard string) Call {
	args, _ := json.Marshal(map[string]string{"project": project, "title": title})
	return Call{ID: id, Name: "file_issue", Args: args, SessionID: "meeting-1", Exchange: exchange, Heard: heard}
}

// call is a file_issue call made now in m: of its exchange, with the room's
// words of that exchange, and the meeting as its Talk.
func (m *meeting) call(id, project, title string) Call {
	m.mu.Lock()
	var heard []string
	for _, l := range m.lines {
		if l.Exchange == m.exchange && l.Speaker == SpeakerRoom && l.Words != "" {
			heard = append(heard, l.Words)
		}
	}
	exchange, erased := m.exchange, m.erased
	m.mu.Unlock()
	c := fileIssueCall(id, project, title, exchange, strings.Join(heard, " "))
	c.Talk = m.talk
	c.Deleted = func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.erased != erased
	}
	return c
}

// lastAnswer splits q's conversation at the voice's last question: the project
// it asked about, and the room's words after it and before it. With no question,
// all of the room's words are before.
func lastAnswer(q *ProjectQuestion) (asked, answer, before string) {
	at := -1
	for i, said := range q.Conversation {
		if m := questionRe.FindAllStringSubmatch(said.Words, -1); said.Speaker == "assistant" && m != nil {
			at, asked = i, strings.ToUpper(m[len(m)-1][1])
		}
	}
	var after, earlier []string
	for i, said := range q.Conversation {
		switch {
		case said.Speaker == "assistant":
		case i > at && at >= 0:
			after = append(after, said.Words)
		default:
			earlier = append(earlier, said.Words)
		}
	}
	return asked, strings.Join(after, " "), strings.Join(earlier, " ")
}

// idealReview is a review that makes no mistake with the phrases of these tests.
func idealReview(_ context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
	return idealJudge(q), nil
}

var (
	askedRe    = regexp.MustCompile(`(?i)do you mean the (\w+) project\?\s*$`)
	questionRe = regexp.MustCompile(`(?i)do you mean the (\w+) project\?`)
	aboutRe    = regexp.MustCompile(`^the (\w+) in (.+)$`)
	notKeyRe   = regexp.MustCompile(`\bnot (?:the )?(\w+)`)
	placeRe    = regexp.MustCompile(`\b(?:in|to|mean) (?:the )?(\w+)`)
)

// idealJudge reads the whole conversation of q as a careful listener does, for
// the phrases of these tests. A yes answers only the question just before it,
// and only in that exchange or the next; "No.", "Nope.", "Not that one.", "No, not
// garden." and "Put it in docs." turn that question's project down, and "Never
// mind." or "Stop, ..." the issue; a key names its project in a sentence of its own,
// after "in", "to" or "mean", or as "the gate in garden" for the gate, not in
// passing ("The kitchen is cold."); a naming after a refusal names it again. A
// longer form of a key names the longest key it starts with. Words that can be the
// voice's own count as the room's.
func idealJudge(q *ProjectQuestion) ProjectVerdict {
	chosen := strings.ToLower(q.Chosen)
	keys := []string{chosen}
	for _, k := range q.Projects {
		keys = append(keys, strings.ToLower(k))
	}
	keyOf := func(word string) string {
		best := ""
		for _, k := range keys {
			if strings.HasPrefix(word, k) && len(k) > len(best) {
				best = k
			}
		}
		return best
	}
	titleWords := strings.Fields(plainWords(q.Title))
	state, asked, askedIn := ProjectUnsure, "", 0
	name := func(p string) {
		switch {
		case p == chosen:
			state = ProjectNamed
		case asked != "" && asked != chosen && p == asked:
			// it confirms another question
		default:
			state = ProjectRefused
		}
	}
	for _, said := range q.Conversation {
		if said.Speaker == "assistant" {
			asked = ""
			if m := askedRe.FindStringSubmatch(strings.TrimSpace(said.Words)); m != nil {
				asked, askedIn = strings.ToLower(m[1]), said.Exchange
			}
			continue
		}
		if said.Exchange > askedIn+1 {
			asked = ""
		}
		for _, s := range regexp.MustCompile(`[.?!]+`).Split(strings.ToLower(said.Words), -1) {
			s = strings.Trim(strings.TrimPrefix(strings.TrimSpace(s), "wispr"), " ,")
			words := strings.Fields(plainWords(s))
			if len(words) == 0 {
				continue
			}
			if m := aboutRe.FindStringSubmatch(s); m != nil {
				if !slices.Contains(titleWords, m[1]) {
					continue // about another issue
				}
				if p := keyOf(strings.Fields(plainWords(m[2]))[0]); p != "" {
					name(p)
					asked = ""
				}
				continue
			}
			switch first := words[0]; {
			case strings.Contains(s, "never mind") || first == "stop" || first == "cancel" || strings.Contains(s, "hold on") || strings.Contains(s, "not file"):
				state, asked = ProjectRefused, ""
			case first == "no" || first == "nope" || first == "not":
				rest := s
				if m := notKeyRe.FindStringSubmatch(s); len(m) > 1 && keyOf(m[1]) != "" {
					if keyOf(m[1]) == chosen {
						state = ProjectRefused
					}
					rest = strings.Replace(s, m[0], "", 1)
				} else if asked == "" || asked == chosen {
					state = ProjectRefused
				}
				for _, w := range strings.Fields(plainWords(rest))[1:] {
					if p := keyOf(w); p != "" {
						name(p)
						break
					}
				}
				asked = ""
			case first == "yes" || first == "yeah":
				if asked == chosen {
					state = ProjectNamed
				}
				for _, w := range words[1:] {
					if p := keyOf(w); p != "" {
						name(p)
						break
					}
				}
				asked = ""
			default:
				p := ""
				if len(words) <= 3 && words[len(words)-1] != "cold" {
					p = keyOf(words[len(words)-1]) // "Garden.", "The garden one."
					if p == "" && len(words) > 1 {
						p = keyOf(words[len(words)-2])
					}
				}
				if m := placeRe.FindStringSubmatch(s); p == "" && m != nil {
					p = keyOf(m[1])
				}
				if p != "" {
					name(p)
					asked = ""
				}
			}
		}
	}
	return state
}
