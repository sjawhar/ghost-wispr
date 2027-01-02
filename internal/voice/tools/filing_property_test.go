package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// propWriter files in a test meeting. Before each write it checks the write
// (check). The next write fails with fault, or is made with no answer when
// lost; a write with a parent waits for refuse, and Dispatch refuses the parent.
type propWriter struct {
	actWriter
	mu     sync.Mutex
	check  func(context.Context, dispatch.NewIssue)
	twice  func(issueKey, int)
	fault  error
	lost   bool
	refuse chan struct{}
	made   map[issueKey]int // how often each issue can be in Dispatch
	keys   map[string]issueKey
	n      int
}

//nolint:gocritic // Writer takes NewIssue by value.
func (w *propWriter) CreateIssue(ctx context.Context, n dispatch.NewIssue) (dispatch.Created, error) {
	w.check(ctx, n)
	w.mu.Lock()
	if n.Parent != "" {
		refuse := w.refuse
		w.mu.Unlock()
		<-refuse
		return dispatch.Created{}, dispatch.ErrParentRefused
	}
	defer w.mu.Unlock()
	fault, lost := w.fault, w.lost
	w.fault, w.lost = nil, false
	if fault != nil {
		return dispatch.Created{}, fault
	}
	w.n++
	key := n.Project + "-" + strconv.Itoa(w.n)
	issue := issueOf("meeting-1", n.Project, n.Title)
	if w.made[issue]++; w.made[issue] > 1 {
		w.twice(issue, w.made[issue])
	}
	w.keys[key] = issue
	if lost {
		return dispatch.Created{}, &dispatch.Refusal{Status: http.StatusGatewayTimeout}
	}
	return dispatch.Created{ID: key, Key: key, Link: "dispatch://" + key}, nil
}

func (w *propWriter) CloseIssue(_ context.Context, key, _ string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.made[w.keys[key]]--
	return nil
}

// propCall is one call of a random order: how it is held, and what came of it.
type propCall struct {
	id, project, title, how string
	exchange, seq           int  // of the call, and the meeting's last line when it came
	judged                  bool // its first review has begun
	talk                    Talk // the meeting that its first review read
	from                    int  // the first exchange of the lines that its first review read
	last, prior             Talk // the meeting that its latest review read, and the one before that
	room                    int  // the room's last line in talk
	release, done           chan struct{}
	blockAt                 int // the review that waits for release: 1 the first, 2 the one before the write
	released, finished      bool
	result                  Result
	ask                     *toldAsk // the question it was told
}

// toldAsk is a question the voice was told to ask about a project, at line seq,
// and saidAt the meeting's last line once Wispr first said it, with the key or
// in other words. keyAt is the line of Wispr's first words since seq that hold
// the key, keyLines every line where Wispr's words since seq held it, and
// firstAt the line of its first words. takers are the titles of calls
// that the review said yes to once the room had spoken since the question, each
// of which can have taken the room's answer to it. It is gone when the unit
// ended it for sure, and maybe gone when the unit can have ended it.
type toldAsk struct {
	title                                 string
	takers                                []string
	keyLines                              []int
	exchange, seq, saidAt, keyAt, firstAt int
	said, gone, maybe                     bool
}

var actRe = regexp.MustCompile(`"act":"(a\d+)"`)

// propOrders is how many random orders TestRandomCallOrdersKeepTheFilingRules
// plays: FILEISSUE_ORDERS when it is set.
func propOrders(t *testing.T) int {
	if v := os.Getenv("FILEISSUE_ORDERS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("FILEISSUE_ORDERS=%q: %v", v, err)
		}
		return n
	}
	return 300
}

// Random orders of what a meeting holds: the room's words, Wispr's own, words
// the recorder took for Wispr's, interims, calls for two issues in two projects
// that are held in a review, said late or written under a parent that Dispatch
// refuses, writes that fail or get no answer, undos, deletes and new exchanges.
// The review makes no mistake (idealJudge); in some orders it says a plain no
// where it would say that the room refused. In every order:
//   - an issue is in Dispatch once at most;
//   - each write is one that the ideal review of the whole meeting, without the
//     words that can be Wispr's own, says yes to, so none follows a refusal
//     that no naming came after;
//   - the calls of one exchange get two new questions about a project at most,
//     a question sent again while it waits apart;
//   - Wispr is told no question about a project while the one about another
//     project waits for the room, in its exchange or the next;
//   - Wispr is told no question about a project that the room has to name by
//     its key;
//   - where the room said more than one line since it answered the last
//     question about a project that Wispr said, a write there follows the key
//     said after the end of each reading that is no yes: up to the room's first
//     line after the question, and up to the line before its last line. Wispr
//     says a quarter of its questions as "Should I put it there?";
//   - where the room has more than one line that a call's review did not read,
//     or read with other words (an interim that its result replaced), and the
//     check right before the write read them, a write follows the key said
//     after the end of each reading that is no yes: up to each of those lines
//     but the last;
//   - after the review said unsure at the check right before a write, once the
//     room spoke while the call waited, a write in that project follows the key
//     said after it. In half of the orders the room says "Hmm, are we sure?" at
//     times, which the ideal review reads as nothing, and the review is unsure
//     when they are the room's last words;
//   - where the lines that a write's latest review read hold more than one line
//     of the room's, the request check finds that the request stands, on those
//     lines without the words that can be Wispr's own. The request check here
//     finds that a request falls in a third of the orders, and is unsure of it
//     in another third, when the room's last words after the request are "Hmm."
//     (decided apart, so that the orders stay the same);
//   - a call logs one held write at most, and a call that files logs none;
//   - where an issue of another title is in Dispatch, or can be there since
//     Dispatch gave its write no answer, in the project of a write, from an
//     exchange that the write's review read, the write follows a request
//     check that was told its title and says stands. In a third of the orders
//     the request check finds the issue filed already whenever it is told of
//     one (decided apart);
//   - no call is stuck.
//
// FILEISSUE_ORDERS sets how many orders are played.
func TestRandomCallOrdersKeepTheFilingRules(t *testing.T) {
	orders := propOrders(t)
	stats := map[string]int{}
	for seed := range orders {
		var failure string
		synctest.Test(t, func(*testing.T) {
			failure = playRandomOrder(uint64(seed), stats)
		})
		if failure != "" {
			t.Fatalf("seed %d: %s", seed, failure)
		}
	}
	t.Logf("%d orders: %v", orders, stats)
}

// propDoubt is the room's doubt that the review in some orders is unsure after.
const propDoubt = "Hmm, are we sure?"

var propRoom = []string{"Yes.", "No.", "Nope.", "Not that one.", "No, not garden.", "Put it in kitchen.", "Never mind.", "Hmm.", "Thanks.", "Garden.", "Kitchen.", "The tap in garden.", "The lamp in kitchen.", "The kitchen is cold.", "Gardens."}

// laterWords is where the readings before the room's later words end for c's
// first review: when the room said more than one line in c.talk since it
// answered the last of asks that Wispr said, the room's first line after it,
// and the line before the room's last line. Wispr said a question where its
// words first held the key in the lines that the review read, or else where it
// first spoke since the question; a question that it said so only before those
// lines adds nothing. A question whose answer a call of another title can have
// taken is done.
func laterWords(c *propCall, asks []*toldAsk) []int {
	read := func(seq int) bool {
		i := slices.IndexFunc(c.talk.Lines, func(l Line) bool { return l.Seq == seq })
		return i >= 0 && c.talk.Lines[i].Exchange >= c.from
	}
	var room []int // places in c.talk
	for _, a := range asks {
		if slices.ContainsFunc(a.takers, func(title string) bool { return title != c.title }) {
			continue
		}
		at := 0
		if i := slices.IndexFunc(a.keyLines, read); i >= 0 {
			at = a.keyLines[i]
		} else if a.firstAt != 0 && read(a.firstAt) {
			at = a.firstAt
		}
		if at == 0 {
			continue
		}
		var after []int
		for i, l := range c.talk.Lines {
			if l.Seq > at && l.Speaker == SpeakerRoom && strings.TrimSpace(l.Words) != "" {
				after = append(after, i)
			}
		}
		if len(after) > 0 {
			room = after
		}
	}
	if len(room) < 2 {
		return nil
	}
	first, before := c.talk.Lines[room[0]].Seq, c.talk.Lines[room[len(room)-1]-1].Seq
	if first == before {
		return []int{first}
	}
	return []int{first, before}
}

// newWords is where the readings end that c's check right before the write
// adds, when its latest review was that check: each of the room's lines in
// c.last that the review before it did not read with the same words, whatever
// their capitals and points, but the last.
func newWords(c *propCall) []int {
	if len(c.prior.Lines) == 0 {
		return nil
	}
	var room []int
	for _, l := range c.last.Lines {
		read := slices.ContainsFunc(c.prior.Lines, func(p Line) bool {
			return p.Seq == l.Seq && p.Speaker == l.Speaker && plainWords(p.Words) == plainWords(l.Words)
		})
		if l.Speaker == SpeakerRoom && !read && strings.TrimSpace(l.Words) != "" {
			room = append(room, l.Seq)
		}
	}
	return room[:max(len(room)-1, 0)]
}

// readsNow reports whether conversation is what a review reads of now from the
// exchange of its first line on, or the start of it, with the words that can be
// Wispr's own or without them. A reading without the voice's own words is not,
// unless the meeting has none there.
func readsNow(conversation []Said, now Talk) bool {
	if len(conversation) == 0 {
		return true
	}
	for _, echoes := range []bool{true, false} {
		var said []Said
		for _, l := range now.Lines {
			if l.Exchange < conversation[0].Exchange || strings.TrimSpace(l.Words) == "" || l.Speaker == SpeakerEcho && !echoes {
				continue
			}
			said = append(said, Said{l.Exchange, []string{"room", "assistant", "room or assistant"}[l.Speaker], l.Words})
		}
		if len(said) >= len(conversation) && slices.Equal(said[:len(conversation)], conversation) {
			return true
		}
	}
	return false
}

// playRandomOrder plays the order of seed in a synctest bubble and returns the
// first rule it broke, with the order, or "".
func playRandomOrder(seed uint64, stats map[string]int) string {
	r := rand.New(rand.NewPCG(seed, 356))
	keys := []string{"GARDEN", "KITCHEN"}
	// In some orders the review never says why it says no, and in some it is
	// unsure after a doubt (decided apart, so that the orders stay the same).
	plainNo := r.IntN(4) == 0
	doubts := rand.New(rand.NewPCG(seed, 357))
	doubter := doubts.IntN(2) == 0
	// Wispr says some questions in other words, without the key.
	paraphrases := rand.New(rand.NewPCG(seed, 358))
	// The request check: after "Hmm." as the room's last words after the
	// request, it finds in some orders that the request falls, in some that it
	// is unsure of it, and in the others that it stands.
	hmm := []StandsVerdict{Stands, Falls, StandsUnsure}[rand.New(rand.NewPCG(seed, 359)).IntN(3)]
	standsJudge := func(q *ProjectQuestion) StandsVerdict {
		later := false
		verdict := Stands
		for _, said := range q.Conversation {
			switch {
			case said.Speaker == "assistant" && said.Words == checkingTheRequest:
				later = true
			case later && said.Speaker == "room":
				verdict = Stands
				if said.Words == "Hmm." {
					verdict = hmm
				}
			}
		}
		return verdict
	}
	m := newMeeting()
	writer := &propWriter{refuse: make(chan struct{}), made: map[issueKey]int{}, keys: map[string]issueKey{}}
	var (
		mu       sync.Mutex
		broken   []string
		calls    []*propCall
		ends     []int // the calls in the order they ended
		steps    []string
		filed    = map[string]bool{} // by project/title
		acts     []string
		told     = map[string]*toldAsk{}   // the last question about each project
		toldAll  = map[string][]*toldAsk{} // every new question about each project, in order
		doubted  = map[string]int{}        // by project: the meeting's last line when the review was unsure right before a write
		asks     = map[string]int{}        // by exchange and project: new questions told to the calls of that exchange
		keyAfter = map[string]int{}        // by project, after a refusal or a delete: the line after which the room must say the key
		parent   bool
		held     = map[string]int{} // by call: the held writes it logged
	)
	fail := func(format string, args ...any) {
		mu.Lock()
		broken = append(broken, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	lastRoom := func() int {
		last := 0
		for _, l := range m.talk(0).Lines {
			if l.Speaker == SpeakerRoom && strings.TrimSpace(l.Words) != "" {
				last = l.Seq
			}
		}
		return last
	}
	// keySaid reports whether the room said project's key as a word after line seq.
	keySaid := func(project string, seq int) bool {
		for _, l := range m.talk(0).Lines {
			if whole, _ := keyIn(l.Words, project); whole && l.Speaker == SpeakerRoom && l.Seq > seq {
				return true
			}
		}
		return false
	}
	// question is what the review reads of lines, the words that can be
	// Wispr's own left out.
	question := func(project, title string, lines []Line) *ProjectQuestion {
		q := &ProjectQuestion{Conversation: []Said{}, Projects: keys, Chosen: project, Title: title}
		for _, l := range lines {
			if l.Speaker != SpeakerEcho && strings.TrimSpace(l.Words) != "" {
				q.Conversation = append(q.Conversation, Said{l.Exchange, []string{"room", "assistant"}[l.Speaker], l.Words})
			}
		}
		return q
	}
	judge := func(q *ProjectQuestion) ProjectVerdict {
		if doubter {
			for i := len(q.Conversation) - 1; i >= 0; i-- {
				if said := q.Conversation[i]; said.Speaker == "room" {
					if said.Words == propDoubt {
						return ProjectUnsure
					}
					break
				}
			}
		}
		if v := idealJudge(q); v != ProjectRefused || !plainNo {
			return v
		}
		return ProjectNotNamed
	}
	writer.check = func(ctx context.Context, n dispatch.NewIssue) {
		if v := idealJudge(question(n.Project, n.Title, m.talk(0).Lines)); v != ProjectNamed {
			fail("a write of %s/%s that the meeting does not ask for (%s)", n.Project, n.Title, v)
		}
		number, ok := ctx.Value(callNumber{}).(int)
		if !ok {
			fail("a write of %s/%s with no call", n.Project, n.Title)
			return
		}
		mu.Lock()
		seq, unsure := doubted[n.Project]
		c := calls[number]
		// The readings of the first review, and those that the check right
		// before the write adds.
		type reading struct {
			talk Talk
			end  int
			late bool
		}
		var ends []reading
		for _, end := range laterWords(c, toldAll[n.Project]) {
			ends = append(ends, reading{c.talk, end, false})
		}
		for _, end := range newWords(c) {
			ends = append(ends, reading{c.last, end, true})
		}
		// What the latest review read, for the request check.
		var read []Line
		for _, l := range c.last.Lines {
			if l.Exchange >= c.from {
				read = append(read, l)
			}
		}
		mu.Unlock()
		if unsure && !keySaid(n.Project, seq) {
			fail("a write of %s/%s after the review was unsure right before a write at line %d, and no key since", n.Project, n.Title, seq)
		}
		if roomLines(Talk{Lines: read}) > 1 {
			if v := standsJudge(standsQuestion(question(n.Project, n.Title, read))); v != Stands {
				fail("a write of %s/%s after more than one line of the room's, whose request check says %s", n.Project, n.Title, v)
			}
			stats["request checked before a write"]++
		}
		for _, e := range ends {
			// The review's reading starts at the call's exchange or before.
			yes := false
			for from := range c.exchange {
				var lines []Line
				for _, l := range e.talk.Lines {
					if l.Exchange >= from && l.Seq <= e.end {
						lines = append(lines, l)
					}
				}
				yes = yes || judge(question(n.Project, n.Title, lines)) == ProjectNamed
			}
			if !yes && !keySaid(n.Project, e.end) {
				fail("a write of %s/%s with no key after line %d: the room said more after its answer, and its words up to there are no yes", n.Project, n.Title, e.end)
			}
			if e.late {
				stats["new words right before a write"]++
			} else {
				stats["later words"]++
			}
		}
	}
	writer.twice = func(issue issueKey, n int) {
		fail("%s/%s is in Dispatch %d times", issue.project, issue.title, n)
	}
	// No second write of the same request: a write follows a request check
	// that was told of the issues of other titles filed in its project from
	// what its review read, and says stands.
	filedJudge := rand.New(rand.NewPCG(seed, 360)).IntN(3) == 0
	plainStands := standsJudge
	standsJudge = func(q *ProjectQuestion) StandsVerdict {
		if v := plainStands(q); v != Stands || !filedJudge || len(filedIn(q)) == 0 {
			return v
		}
		return saysFiled
	}
	type propWrite struct {
		issue    issueKey
		title    string
		exchange int
	}
	var written []propWrite
	lastCheck := map[int]*ProjectQuestion{} // by call: the last request check it was asked, and its answer
	lastStands := map[int]StandsVerdict{}
	noteCheck := func(ctx context.Context, q *ProjectQuestion, v StandsVerdict) {
		if number, ok := ctx.Value(callNumber{}).(int); ok {
			mu.Lock()
			lastCheck[number], lastStands[number] = q, v
			mu.Unlock()
		}
	}
	checkWrite := writer.check
	writer.check = func(ctx context.Context, n dispatch.NewIssue) {
		checkWrite(ctx, n)
		number, ok := ctx.Value(callNumber{}).(int)
		if !ok {
			return
		}
		issue := issueOf("meeting-1", n.Project, n.Title)
		there := map[issueKey]bool{}
		writer.mu.Lock()
		for i, k := range writer.made {
			there[i] = k > 0
		}
		writer.mu.Unlock()
		var second []string
		mu.Lock()
		c := calls[number]
		for _, w := range written {
			if w.issue.project != issue.project || w.issue == issue || !there[w.issue] || w.exchange < c.from {
				continue
			}
			stats["writes after another issue filed"]++
			if q := lastCheck[number]; q == nil || !slices.Contains(filedIn(q), w.title) || lastStands[number] != Stands {
				second = append(second, w.title)
			}
		}
		written = append(written, propWrite{issue, n.Title, c.exchange})
		mu.Unlock()
		for _, title := range second {
			fail("a write of %s/%s after %s was filed there, with no request check told of it that stands", n.Project, n.Title, title)
		}
	}
	set := New(&Config{Writer: writer, Store: &runnerStore{}, ProjectKeys: func() []string { return keys }, Logf: func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		if !strings.HasPrefix(line, "voice: held a write: ") {
			return
		}
		id := line[strings.LastIndex(line, " ")+1:]
		mu.Lock()
		held[id]++
		n := held[id]
		stats["held writes logged"]++
		mu.Unlock()
		if n > 1 {
			fail("%s logs %d held writes", id, n)
		}
	}, RequestStands: func(ctx context.Context, q *ProjectQuestion) (StandsVerdict, error) {
		v := standsJudge(q)
		noteCheck(ctx, q, v)
		if v != Stands {
			mu.Lock()
			stats["request checks that do not stand"]++
			mu.Unlock()
		}
		return v, nil
	}, NamesProject: func(ctx context.Context, q *ProjectQuestion) (ProjectVerdict, error) {
		// The readings of a review start at once, right after it read the
		// meeting, so the meeting now is the one they read. The room spoke
		// since the first review: this is the check right before the write.
		// With words that can be Wispr's own it reads twice, and the other
		// reading can decide. A reading with another project chosen judges
		// nothing of c's: it tells whether c's no is that project's too.
		now, room := m.talk(0), lastRoom()
		mu.Lock()
		c := calls[ctx.Value(callNumber{}).(int)]
		at := c.blockAt
		c.blockAt--
		own := q.Chosen == c.project
		if !c.judged {
			c.judged, c.talk, c.room = true, now, room
		}
		// The first exchange that the readings read: a reading without the
		// voice's own words can start later.
		if own && len(q.Conversation) > 0 && (c.from == 0 || q.Conversation[0].Exchange < c.from) {
			c.from = q.Conversation[0].Exchange
		}
		// A review whose words are not those of the one before is the check
		// right before the write: it judges the words since those.
		if own && len(c.last.Lines) > 0 && !sameWords(now, c.last) {
			c.prior = c.last
		}
		if own {
			c.last = now
		}
		// The unsure right before the write is that of the reading of the
		// whole meeting, not that of a reading that ends before the room's
		// later lines, nor that of one without the voice's own words.
		whole := false
		if own && len(q.Conversation) > 0 {
			var lines []Line
			for _, l := range now.Lines {
				if l.Exchange >= q.Conversation[0].Exchange {
					lines = append(lines, l)
				}
			}
			whole = len(question(c.project, c.title, lines).Conversation) == len(q.Conversation) && readsNow(q.Conversation, now)
		}
		before := whole && room > c.room && !slices.ContainsFunc(now.Lines, func(l Line) bool { return l.Speaker == SpeakerEcho })
		mu.Unlock()
		if at == 1 {
			<-c.release
		}
		v := judge(q)
		mu.Lock()
		defer mu.Unlock()
		if before && v == ProjectUnsure {
			doubted[c.project] = max(doubted[c.project], lastSeq(now))
			stats["unsure before a write"]++
		}
		// A yes can take the room's answers to the project's questions.
		for _, a := range toldAll[c.project] {
			if own && v == ProjectNamed && !slices.Contains(a.takers, c.title) && slices.ContainsFunc(now.Lines, func(l Line) bool {
				return l.Speaker == SpeakerRoom && l.Seq > a.seq && strings.TrimSpace(l.Words) != ""
			}) {
				a.takers = append(a.takers, c.title)
			}
		}
		return v, nil
	}})
	// waits is from what Wispr said, as this test had it say it: the question
	// waits until Wispr said it and the room spoke after that.
	waits := func(a *toldAsk) bool {
		if !a.said {
			return true
		}
		for _, l := range m.talk(0).Lines {
			if l.Speaker == SpeakerRoom && l.Seq > a.saidAt && strings.TrimSpace(l.Words) != "" {
				return false
			}
		}
		return true
	}
	// say has Wispr say words, and notes where it first spoke and first said
	// each key since each question.
	say := func(words string) {
		m.wispr(words)
		at := lastSeq(m.talk(0))
		mu.Lock()
		defer mu.Unlock()
		for p, asks := range toldAll {
			whole, _ := keyIn(words, p)
			for _, a := range asks {
				if a.firstAt == 0 {
					a.firstAt = at
				}
				if whole && a.keyAt == 0 {
					a.keyAt = at
				}
				if whole && !slices.Contains(a.keyLines, at) {
					a.keyLines = append(a.keyLines, at)
				}
			}
		}
	}
	speak := func(c *propCall) {
		words := spoken(c.result)
		if words == "" {
			return
		}
		var a *toldAsk
		if q := questionRe.FindStringSubmatch(words); q != nil {
			a = told[strings.ToUpper(q[1])]
			if paraphrases.IntN(4) == 0 {
				words = paraphrase
			}
		}
		say(words)
		if a != nil && !a.said {
			a.said, a.saidAt = true, lastSeq(m.talk(0))
		}
	}
	// finish takes what the calls that ended were told, in the order they ended,
	// and then has Wispr say it.
	finish := func() {
		synctest.Wait()
		mu.Lock()
		var ended []*propCall
		for _, n := range ends {
			if c := calls[n]; !c.finished {
				c.finished = true
				ended = append(ended, c)
			}
		}
		mu.Unlock()
		for _, c := range ended {
			out := c.result.Output
			steps = append(steps, fmt.Sprintf("  %s/%s: %s", c.project, c.title, out))
			switch q := questionRe.FindStringSubmatch(out); {
			case c.result.Status == StatusOK:
				filed[c.project+"/"+c.title] = true
				mu.Lock()
				logged := held[c.id]
				mu.Unlock()
				if logged > 0 {
					fail("%s/%s was filed, and logged a held write", c.project, c.title)
				}
				// A filing answers the question about its issue sent before
				// the words it judged, and can answer one about its project
				// that the room spoke after.
				if a := told[c.project]; a != nil {
					a.gone = a.gone || a.title == c.title && a.seq < c.seq
					a.maybe = a.maybe || a.title == c.title || lastRoom() > a.seq
				}
				if act := actRe.FindStringSubmatch(out); act != nil {
					acts = append(acts, act[1])
				}
				stats["filed"]++
			case q != nil:
				p := strings.ToUpper(q[1])
				if seq, refused := keyAfter[p]; refused && !keySaid(p, seq) {
					fail("the voice is told the question about %s, which the room has to name by its key", p)
				}
				// The question sent again while it waits is the same one, and
				// no new question.
				again := told[p] != nil && !told[p].gone && c.exchange <= told[p].exchange+1 && waits(told[p])
				for other, a := range told {
					// A question holds in its exchange and the next.
					if !again && other != p && !a.gone && !a.maybe && m.exchange <= a.exchange+1 && waits(a) {
						fail("the voice is told the question about %s while the one about %s waits", p, other)
					}
				}
				if !again {
					told[p] = &toldAsk{title: c.title, exchange: c.exchange, seq: lastSeq(m.talk(0))}
					toldAll[p] = append(toldAll[p], told[p])
					// The unit counts a held call's question from an earlier
					// exchange too, where the count may have started again.
					if c.exchange == m.exchange {
						at := fmt.Sprint(m.exchange, p)
						if asks[at]++; asks[at] > maxProjectAsks {
							fail("the voice is told question %d about %s in exchange %d", asks[at], p, m.exchange)
						}
					}
				}
				c.ask = told[p]
				stats["asked"]++
			case strings.Contains(out, "is in Dispatch already"):
				// The issue is one filed already under another title: as a
				// filing does, this answers the question about its issue sent
				// before the words it judged, and can answer one about its
				// project that the room spoke after.
				if a := told[c.project]; a != nil {
					a.gone = a.gone || a.title == c.title && a.seq < c.seq
					a.maybe = a.maybe || a.title == c.title || lastRoom() > a.seq
				}
				stats["in Dispatch already"]++
			case strings.Contains(out, "the project's key"):
				// Which lines the unit read is its own business: a key said
				// anywhere in the meeting lets a question come.
				keyAfter[c.project] = 0
				// A judged refusal ends the question about its project, as do
				// the question's limit, a doubt right before a write, and a
				// request that does not stand. The question about another
				// project, for the same issue, stays: once the room answered
				// it, it waits no more anyway.
				refused := strings.Contains(out, "said no to it or named another project")
				limit := strings.Contains(out, "still not clear") || strings.Contains(out, "said after its yes") || strings.Contains(out, "said more after the request")
				if a := told[c.project]; a != nil && (refused || limit) {
					a.gone = true
				}
				stats["key"]++
			}
		}
		for _, c := range ended {
			if c.how != "quiet" {
				speak(c)
			}
		}
	}
	m.room("Wispr, please file them.")
	wake := false
	for range 8 + r.IntN(16) {
		var step string
		switch k := r.IntN(100); {
		case k < 30:
			step = propRoom[r.IntN(len(propRoom))]
			if r.IntN(4) == 0 {
				step = "Yes." // so that more orders file
			}
			if doubter && (step == "Hmm." || doubts.IntN(5) == 0) {
				step = propDoubt
			}
			m.room(step)
		case k < 55:
			if wake {
				m.room("Wispr,")
				wake = false
			}
			c := &propCall{project: keys[r.IntN(2)], title: []string{"tap", "lamp"}[r.IntN(2)], exchange: m.exchange, seq: lastSeq(m.talk(0)), release: make(chan struct{}), done: make(chan struct{})}
			switch h := r.IntN(20); {
			case h < 4:
				c.how, c.blockAt = "hold", 1
			case h < 6:
				c.how, c.blockAt = "gate", 2
			case h < 8:
				c.how = "quiet"
			case h < 9 && !parent:
				c.how, parent = "parent", true
			}
			call := m.call("call-"+strconv.Itoa(len(calls)), c.project, c.title)
			c.id = call.ID
			if c.how == "parent" {
				call.Args = json.RawMessage(`{"project":"` + c.project + `","title":"` + c.title + `","parent":"` + c.project + `-100"}`)
			}
			mu.Lock()
			n := len(calls)
			calls = append(calls, c)
			mu.Unlock()
			go func() {
				defer close(c.done)
				c.result = set.Run(context.WithValue(context.Background(), callNumber{}, n), call)
				mu.Lock()
				ends = append(ends, n)
				mu.Unlock()
			}()
			step = strings.TrimSpace(c.how+" "+c.project+"/"+c.title) + " #" + strconv.Itoa(n)
		case k < 60:
			m.next()
			wake, step = true, "next"
		case k < 63:
			step = "Wispr: One moment."
			say("One moment.")
		case k < 68:
			words := []string{"Yes.", "No.", "Do you mean the garden project?"}[r.IntN(3)]
			step = "echo: " + words
			m.echo(words)
		case k < 72:
			words := []string{"Yes.", "No."}[r.IntN(2)]
			step = "~" + words
			m.interimOf(words)
		case k < 75:
			m.deleteLast()
			step = "delete"
			// After a delete the unit forgets its question: only keys file.
			for _, a := range told {
				a.gone = true
			}
			// A delete before any call leaves the unit nothing to forget.
			for _, p := range keys {
				if len(calls) > 0 {
					keyAfter[p] = 0
				}
			}
		case k < 83:
			for i, c := range calls {
				if (c.how == "hold" || c.how == "gate") && !c.released {
					c.released = true
					close(c.release)
					step = "end #" + strconv.Itoa(i)
					break
				}
			}
		case k < 88:
			// Wispr says a question late only while it is the last one about
			// its project and has not been said.
			for i, c := range calls {
				if c.how != "quiet" || !c.finished {
					continue
				}
				c.how, step = "said", "say #"+strconv.Itoa(i)
				if a := c.ask; a == nil || told[strings.ToUpper(c.project)] == a && !a.said && m.exchange <= a.exchange+1 {
					speak(c)
				}
				break
			}
		case k < 91:
			if parent {
				writer.mu.Lock()
				close(writer.refuse)
				writer.refuse = make(chan struct{})
				writer.mu.Unlock()
				parent, step = false, "refuse"
			}
		case k < 96:
			writer.mu.Lock()
			switch r.IntN(3) {
			case 0:
				writer.fault, step = &dispatch.Refusal{Status: http.StatusForbidden}, "a 403 next"
			case 1:
				writer.fault, step = &dispatch.Refusal{Status: http.StatusServiceUnavailable}, "a 503 next"
			default:
				writer.lost, step = true, "no answer next"
			}
			writer.mu.Unlock()
		default:
			if len(acts) > 0 {
				act := acts[len(acts)-1]
				acts = acts[:len(acts)-1]
				set.Run(context.Background(), Call{ID: "undo-" + act, Name: "undo", Args: json.RawMessage(`{"act":"` + act + `"}`), SessionID: "meeting-1", Exchange: m.exchange})
				step = "undo " + act
				stats["undone"]++
			}
		}
		if step != "" {
			steps = append(steps, step)
		}
		finish()
	}
	// The held calls end one at a time, so what they are told comes in the order
	// in which the unit decided it.
	for _, c := range calls {
		if !c.released {
			c.released = true
			close(c.release)
			finish()
		}
	}
	writer.mu.Lock()
	close(writer.refuse)
	writer.mu.Unlock()
	finish()
	for i, c := range calls {
		if !c.finished {
			fail("call #%d is stuck", i)
		}
	}
	stats["orders"]++
	if plainNo {
		stats["plain no"]++
	}
	stats["calls"] += len(calls)
	if len(broken) == 0 {
		return ""
	}
	return broken[0] + "\n" + strings.Join(steps, "\n") + "\n" + m.all()
}
