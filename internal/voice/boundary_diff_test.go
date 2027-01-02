package voice

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The differential test of the meeting boundary runs one script of events at
// a time through a real session manager over SQLite, a recorder whose end
// can be held, failed or refused, and a real Loop with the fake voice and
// the fake tools. The same scripts run on two commits, one process each: the
// run of the floor commit writes one record per script, and the run of the
// commit under test reads them and judges it against them. What differs
// between the two commits' APIs lives in a side file (boundarySide): the
// head's is built by default, the floor's only with the build tag
// boundarymain, so a checkout of the floor commit runs its side with this
// file and that one copied in.

// boundaryEnv reads the test's settings from the environment, so that the
// two copied files need no flags.
type boundaryEnv struct {
	bound    int
	profiles []string
	seeds    [2]uint64 // from, count
	shard    [2]uint32 // i, n
	out      string
	floor    string
	commit   string
	rows     bool   // the fixed rows run too
	sample   uint32 // the enumerated keys run are those whose sample hash is 0 mod sample
}

// The default run is the CI set: the fixed rows, the bound-4 keys
// whose sample hash is 0 mod 16, and seeds 1 to 5. Setting BOUNDARY_BOUND
// runs every key of that bound unless BOUNDARY_SAMPLE is set too.
func readBoundaryEnv(t *testing.T) boundaryEnv {
	t.Helper()
	e := boundaryEnv{bound: 4, profiles: boundaryProfiles, seeds: [2]uint64{1, 5}, shard: [2]uint32{0, 1}, out: os.Getenv("BOUNDARY_OUT"), floor: os.Getenv("BOUNDARY_FLOOR"), commit: os.Getenv("BOUNDARY_COMMIT"), rows: true, sample: 16}
	if v := os.Getenv("BOUNDARY_BOUND"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			t.Fatalf("BOUNDARY_BOUND=%q: want a count of letters", v)
		}
		e.bound, e.sample, e.seeds = n, 1, [2]uint64{}
	}
	if v := os.Getenv("BOUNDARY_SAMPLE"); v != "" {
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n == 0 {
			t.Fatalf("BOUNDARY_SAMPLE=%q: want n > 0 (1 runs every key)", v)
		}
		e.sample = uint32(n)
	}
	if v, ok := os.LookupEnv("BOUNDARY_PROFILES"); ok {
		e.profiles = nil
		for p := range strings.SplitSeq(v, ",") {
			switch {
			case p == "" || p == "none":
			case boundaryAlphabet[p] != "":
				e.profiles = append(e.profiles, p)
			default:
				t.Fatalf("BOUNDARY_PROFILES names %q: the profiles are %v, or none", p, boundaryProfiles)
			}
		}
	}
	if v := os.Getenv("BOUNDARY_SEEDS"); v != "" {
		from, count, ok := strings.Cut(v, ":")
		a, err1 := strconv.ParseUint(from, 10, 64)
		b, err2 := strconv.ParseUint(count, 10, 64)
		if !ok || err1 != nil || err2 != nil {
			t.Fatalf("BOUNDARY_SEEDS=%q: want from:count", v)
		}
		e.seeds = [2]uint64{a, b}
	}
	if v := os.Getenv("BOUNDARY_SHARD"); v != "" {
		i, n, ok := strings.Cut(v, "/")
		a, err1 := strconv.ParseUint(i, 10, 32)
		b, err2 := strconv.ParseUint(n, 10, 32)
		if !ok || err1 != nil || err2 != nil || b == 0 || a >= b {
			t.Fatalf("BOUNDARY_SHARD=%q: want i/n with i < n", v)
		}
		e.shard = [2]uint32{uint32(a), uint32(b)}
	}
	if v := os.Getenv("BOUNDARY_ROWS"); v == "0" {
		e.rows = false
	}
	return e
}

// boundary:gen:begin
//
// The generator. Its source text between the two markers, read from this
// file, is hashed into every record (boundaryGenHash): a record made by
// other rules cannot be a floor for this run.

// boundaryProfiles are the enumerated alphabets, each exhaustive at its
// bound; a script is listed once per profile, and the union deduplicates
// by key.
var boundaryProfiles = []string{"window", "delete", "held", "pause-time"}

var boundaryAlphabet = map[string]string{
	"window":     "S W + I F f M U Eck Ecx Esk Esx Ewk Ewx R N Nx Dr De Ds Df",
	"delete":     "S W F f Esk Esx Ewk Enk R N Dr De Ds Df X L C A P Z Dn",
	"held":       "S W I F Esk Esx R N Dr De Ds Df Y O o C A",
	"pause-time": "S W F f Esk Esx Ewx Enk R N Nx Dr De Ds Df P Z T Q C A Dn",
}

// boundaryRandomExtra are the letters only random scripts and fixed rows use.
const boundaryRandomExtra = "w K Yh y V v"

// bgCapture are the letters that only capture audio; bgLoopOnly those that
// only reach the loop. A capture letter never follows a loop-only letter:
// capture moves only the audio count, which nothing in the loop reads, so
// the swapped script is the same test.
var (
	// bgYhWindow are the letters that may come between Yh and y: the
	// deliveries and the deletes, which need no time to pass.
	bgYhWindow = map[string]bool{"X": true, "L": true, "De": true, "Ds": true, "Df": true, "Dr": true, "Dn": true}
	bgCapture  = map[string]bool{"S": true, "W": true, "+": true, "w": true}
	bgLoopOnly = map[string]bool{"Dr": true, "De": true, "Ds": true, "Df": true, "Dn": true, "C": true, "A": true, "Y": true, "Yh": true, "y": true, "V": true, "v": true, "O": true, "o": true, "Q": true, "T": true}
)

// bgState is what the generator knows of a script after its letters. It
// never reads a run, so both sides get the same scripts.
type bgState struct {
	utt      int  // words in the open utterance
	bare     bool // the open utterance is a bare "Wispr," (w), with no word yet
	wake     bool // the open utterance is a wake
	untaken  int  // its tokens that no take has had
	interim  bool // an I of this utterance happened (M allowed)
	inflight int  // 0 none, 1 a result, 2 a wake's result
	waiting  bool // a take or flush waits on a held start
	waitwake bool
	cur      bool   // a meeting is current
	attempts int    // end attempts of the current meeting
	failpast bool   // it had a failure past the close (no Ec then)
	failw    bool   // it had a failure at w: the save passed, so no Es then
	end      string // the held end: ck, cx, sk, sx, wk, wx, nk
	window   bool   // words were taken after the held end's close
	start    bool   // the next start's CreateSession is held
	ue       int    // undelivered ends
	us       int    // undelivered starts
	uf       int    // undelivered failed ends
	done     bool   // the latest ended meeting exists (its end write passed)
	xd, ld   bool   // X, L done for it
	fbuf     bool   // a final taken by f waits in the buffer (U allowed)
	wakeseen bool   // a wake's result was delivered (C allowed)
	calls    int
	open     int // calls unanswered
	y        bool
	yh       int // Yh: 0 not yet, 1 its record write held, 2 released (y)
	yhAge    int // letters since Yh while it holds
	vh       int // V: 0 not yet, 1 the output's next Open held, 2 released (v)
	p        int // 0 not paused yet, 1 paused, 2 resumed
	paused   bool
	o        int
	qt       bool // Q or T used
	nx       bool // Nx used
	un       bool // a fact with no letter of its own may be pending (head; Dn allowed)
	k        bool // K used (random scripts: once)
	hasE     bool
	hasSW    bool
}

func (s bgState) result(wake bool) int {
	if wake {
		return 2
	}
	return 1
}

// take is what a final (F, f, M) does.
func (s bgState) take(letter string) bgState {
	wk := s.wake
	s.utt, s.bare, s.wake, s.untaken, s.interim = 0, false, false, 0, false
	switch {
	case s.end != "" && (s.end[0] == 's' || s.end[0] == 'w'): // after the close: window words wait in the buffer
		s.inflight, s.window = s.result(wk), true
	case s.end != "" && s.end[0] != 'n' || s.cur: // Enk: A is cleared (no current meeting), its closing is live
		s.inflight = s.result(wk)
	case s.start && letter == "f": // no flush: taken and buffered while the start is held
		s.inflight = s.result(wk)
	case s.start: // the callback's own flush waits on the held start
		s.waiting, s.waitwake = true, wk
	case s.paused, letter == "f": // no session starts while paused; f buffers, no flush yet
		s.inflight = s.result(wk)
	default:
		s.start, s.waiting, s.waitwake = true, true, wk
	}
	return s
}

type bgMove struct {
	letter string
	next   bgState
}

// moves lists the letters allowed after last in state s, in a fixed order.
// random lifts the one-Q-or-T limit (long gaps).
func (s bgState) moves(alpha map[string]bool, last string, random bool) []bgMove {
	var out []bgMove
	holding := s.yh == 1
	if holding && s.yhAge >= 1 { // y at most 2 letters after Yh
		n := s
		n.yh, n.yhAge = 2, 0
		return []bgMove{{"y", n}}
	}
	add := func(letter string, next bgState) {
		if bgCapture[letter] && bgLoopOnly[last] && !random { // the prune is for enumeration only
			return
		}
		if holding && letter != "y" && !bgYhWindow[letter] {
			return
		}
		if holding {
			next.yhAge = s.yhAge + 1
		}
		if alpha[letter] {
			out = append(out, bgMove{letter, next})
		}
	}
	open := s.utt > 0 || s.bare
	if !open {
		n := s
		n.utt, n.wake, n.untaken, n.hasSW = 1, false, 1, true
		add("S", n)
		n.wake = true
		add("W", n)
		n = s
		n.bare, n.wake, n.untaken, n.hasSW = true, true, 1, true
		add("w", n)
	} else if s.utt < 3 {
		n := s
		n.utt, n.untaken, n.bare = s.utt+1, s.untaken+1, false
		add("+", n)
	}
	free := s.inflight == 0 && !s.waiting
	if free && open && s.untaken > 0 {
		n := s
		n.untaken, n.interim, n.inflight = 0, true, s.result(s.wake)
		add("I", n)
	}
	if free && s.utt > 0 {
		add("F", s.take("F"))
		n := s.take("f")
		n.fbuf = true
		add("f", n)
		if s.interim {
			add("M", s.take("M"))
		}
	}
	if s.fbuf && !s.waiting {
		n := s
		n.fbuf = false
		switch {
		case !n.cur && n.end == "" && !n.start && !n.paused:
			n.start, n.waiting, n.waitwake = true, true, false
		case n.start && !n.cur:
			n.waiting, n.waitwake = true, false
		}
		add("U", n)
	}
	if s.cur && s.end == "" && s.attempts < 2 {
		for _, h := range "csw" {
			if h == 'c' && s.failpast || h == 's' && s.failw {
				continue
			}
			for _, r := range "kx" {
				n := s
				n.end, n.attempts, n.window, n.hasE = string(h)+string(r), s.attempts+1, false, true
				add("E"+string(h)+string(r), n)
			}
		}
		// Enk: the end passes the end write and the clear, then holds at the
		// segment count: A's closing is live and no start is under way.
		n := s
		n.end, n.cur, n.ue, n.done, n.xd, n.ld, n.attempts, n.failpast, n.failw, n.window, n.hasE = "nk", false, s.ue+1, true, false, false, 0, false, false, false, true
		add("Enk", n)
	}
	if s.end == "nk" {
		n := s
		n.end, n.un = "", true // the end returns: A's closing ends
		add("R", n)
	} else if s.end != "" {
		h, r := s.end[0], s.end[1]
		if r == 'x' {
			n := s
			n.end, n.uf, n.failpast, n.failw, n.window = "", s.uf+1, s.failpast || h == 's' || h == 'w', s.failw || h == 'w', false
			add("R", n)
		} else {
			// The end write passed and the clear ran: X and L are allowed
			// now, even while the waiting words' start is held.
			n := s
			n.end, n.cur, n.ue, n.done, n.xd, n.ld, n.attempts, n.failpast, n.failw, n.un = "", false, s.ue+1, true, false, false, 0, false, false, true
			if s.window && !s.start {
				n.start = true
			}
			n.window = false
			add("R", n)
		}
	}
	if s.start {
		n := s
		n.start, n.cur, n.us, n.attempts, n.failpast, n.failw = false, true, s.us+1, 0, false, false
		if s.waiting {
			n.waiting, n.inflight = false, s.result(s.waitwake)
		}
		add("N", n)
		if !s.nx {
			n := s
			n.start, n.nx, n.un = false, true, true
			switch {
			case s.waiting && !s.paused: // the waiting flush begins its own start, held again
				n.start = true
			case s.waiting: // paused: no start; the waiting take returns
				n.waiting, n.inflight = false, s.result(s.waitwake)
			}
			add("Nx", n)
		}
	}
	if s.inflight > 0 {
		n := s
		n.inflight, n.wakeseen = 0, s.wakeseen || s.inflight == 2
		add("Dr", n)
	}
	if s.ue > 0 {
		n := s
		n.ue--
		add("De", n)
	}
	if s.us > 0 {
		n := s
		n.us--
		add("Ds", n)
	}
	if s.uf > 0 {
		n := s
		n.uf--
		add("Df", n)
	}
	if s.un {
		n := s
		n.un = false
		add("Dn", n)
	}
	if s.done && !s.xd {
		n := s
		n.xd = true
		add("X", n)
	}
	if s.done && !s.ld && !s.xd {
		n := s
		n.ld = true
		add("L", n)
	}
	if s.wakeseen && s.calls < 2 {
		n := s
		n.calls, n.open = s.calls+1, s.open+1
		add("C", n)
	}
	if s.open > 0 {
		n := s
		n.open--
		add("A", n)
	}
	if !s.y {
		n := s
		n.y = true
		add("Y", n)
	}
	if s.yh < 2 {
		n := s
		n.yh = s.yh + 1
		add(map[int]string{0: "Yh", 1: "y"}[s.yh], n)
	}
	if s.vh < 2 {
		n := s
		n.vh = s.vh + 1
		add(map[int]string{0: "V", 1: "v"}[s.vh], n)
	}
	if s.p == 0 {
		n := s
		n.p, n.paused, n.un = 1, true, true
		add("P", n)
	}
	if s.p == 1 {
		n := s
		n.p, n.paused, n.un = 2, false, true
		add("Z", n)
	}
	if s.o == 0 {
		n := s
		n.o = 1
		add("O", n)
	}
	if s.o == 1 {
		n := s
		n.o = 2
		add("o", n)
	}
	if !s.k {
		n := s
		n.k, n.un = true, true // the head tells the loop of the lost words (Dn)
		add("K", n)
	}
	if !s.qt || random {
		n := s
		n.qt = true
		add("Q", n)
		n.un = true
		add("T", n)
	}
	return out
}

func bgAlpha(letters string) map[string]bool {
	m := map[string]bool{}
	for l := range strings.FieldsSeq(letters) {
		m[l] = true
	}
	return m
}

// boundaryEnumerate lists every script of profile of up to bound letters
// that holds an end and a capture of words, in the generator's order.
func boundaryEnumerate(profile string, bound int) []string {
	alpha := bgAlpha(boundaryAlphabet[profile])
	var keys []string
	var rec func(s bgState, last string, seq []string)
	rec = func(s bgState, last string, seq []string) {
		if s.hasE && s.hasSW {
			keys = append(keys, strings.Join(seq, " "))
		}
		if len(seq) == bound {
			return
		}
		for _, m := range s.moves(alpha, last, false) {
			rec(m.next, m.letter, append(seq, m.letter))
		}
	}
	rec(bgState{cur: true}, "", nil)
	return keys
}

// boundaryRandomLetters is a random long script: the generator's moves over
// every profile's letters and w, drawn as rgreal drew its orders, 60
// letters, Q and T any number of times. Seeds that are 7 mod 10 weight the
// end, release and start letters by 4, so that scripts pass through three
// meetings or more.
func boundaryRandomLetters(seed uint64) (letters, flags []string) {
	all := boundaryRandomExtra
	for _, p := range boundaryProfiles {
		all += " " + boundaryAlphabet[p]
	}
	alpha := bgAlpha(all)
	rng := rand.New(rand.NewPCG(seed, 871380))
	s, last := bgState{cur: true}, ""
	for len(letters) < 60 {
		ms := s.moves(alpha, last, true)
		if len(ms) == 0 {
			break
		}
		weights, total := make([]int, len(ms)), 0
		for i, m := range ms {
			weights[i] = 1
			if seed%10 == 7 && (m.letter[0] == 'E' || m.letter == "R" || m.letter == "N") {
				weights[i] = 4
			}
			total += weights[i]
		}
		pick := rng.IntN(total)
		i := 0
		for ; pick >= weights[i]; i++ {
			pick -= weights[i]
		}
		letters, s, last = append(letters, ms[i].letter), ms[i].next, ms[i].letter
	}
	if seed%10 == 3 {
		flags = append(flags, "late1")
	}
	return letters, flags
}

// boundaryWantCounts are the generator model's counts of scripts per
// profile, for bounds 3 to 7, and of distinct keys over the four (0: not
// counted). A count the generator here does not give is a defect on one
// side: the run reports it UNKNOWN.
var boundaryWantCounts = map[int]map[string]int{
	3: {"window": 204, "delete": 152, "held": 76, "pause-time": 204, "union": 398},
	4: {"window": 1248, "delete": 1206, "held": 504, "pause-time": 1872, "union": 3444},
	5: {"window": 6446, "delete": 8232, "held": 2760, "pause-time": 14348, "union": 24970},
	6: {"window": 32034, "delete": 52507, "held": 13599, "pause-time": 97574, "union": 162333},
	7: {"window": 154898, "delete": 314373, "held": 63814, "pause-time": 612343},
}

// boundary:gen:end

// boundaryDiffSource is this file as the test binary was built from it, so
// a binary stamps the generator it runs, whatever the file holds later.
//
//go:embed boundary_diff_test.go
var boundaryDiffSource []byte

// boundaryGenHash is the FNV-64a hash of the generator's source text, the
// lines between its two markers in this file.
func boundaryGenHash(t *testing.T) string {
	t.Helper()
	src := boundaryDiffSource
	begin, end := []byte("// boundary:gen:begin\n"), []byte("// boundary:gen:end\n")
	i, j := bytes.Index(src, begin), bytes.Index(src, end)
	if i < 0 || j < i {
		t.Fatal("the generator's markers are missing")
	}
	h := fnv.New64a()
	h.Write(src[i:j])
	return fmt.Sprintf("%016x", h.Sum64())
}

// --- the scripts ---

// boundaryScript is one script: its letters after the prelude, its flags,
// and where it comes from (a profile, a seed or a fixed row).
type boundaryScript struct {
	key     string
	letters []string
	flags   []string
	profile string
	seed    uint64
	row     string
	keeps   bool
}

func (s *boundaryScript) flag(name string) bool { return slices.Contains(s.flags, name) }

// boundaryKey is a script's key: its letters joined by spaces, after its
// flags.
func boundaryKey(letters, flags []string) string {
	key := strings.Join(letters, " ")
	if len(flags) > 0 {
		key = strings.Join(flags, ",") + ": " + key
	}
	return key
}

// boundaryKeeps is a script's voice mode: the low bit of its key's FNV-32a.
func boundaryKeeps(key string) bool {
	h := fnv.New32a()
	h.Write([]byte(key))
	return h.Sum32()&1 == 1
}

// boundaryPick is key's pick of n under salt: the high 16 bits of the
// FNV-32a of salt and key, mod n. A salt before the key moves FNV-1a's low
// bits by a constant, so a pick on them would follow the voice mode (the
// low bit of the unsalted hash); the high bits do not.
func boundaryPick(salt, key string, n uint32) uint32 {
	h := fnv.New32a()
	h.Write([]byte(salt + key))
	return (h.Sum32() >> 16) % n
}

// boundarySampled says key is in the sample of one key in n.
func boundarySampled(key string, n uint32) bool { return boundaryPick("boundary-sample:", key, n) == 0 }

// boundaryShardOf is key's shard of n.
func boundaryShardOf(key string, n uint32) uint32 { return boundaryPick("boundary-shard:", key, n) }

// --- what differs between the two commits ---

// boundarySide is what differs between the floor commit and the head.
// bCounts is the head's count of the facts and items handed to the loop,
// from 1, and what the judge needs of it; main keeps none.
type bCounts struct {
	mu      sync.Mutex
	n       int              // facts and items handed to the loop
	of      map[int]int      // a stream number -> its delivery count
	opens   []int            // the count at each Open of the voice, in order
	decides map[uint64]int   // an epoch -> the count of the first fact that decided it
	lost    map[string][]int // a session id -> the counts of its Lost facts
	facts   []bFact          // the meeting facts handed, with session ids
	known   []*loopExchange  // every exchange seen, in order
	endedAt map[*loopExchange]int
	// closedAt is the count at which each talk was first seen closed.
	closedAt map[*fakeTalk]int
	// talkEpoch is each talk's epoch (talkEpoch) when the side first found
	// it open after an item, under the loop's lock: the only reading of a
	// talk that opened and closed inside one delivery, which no snapshot
	// sees.
	talkEpoch map[*fakeTalk]int64
	ranAt     map[string]int // a call id -> the count when its run was first seen
	doneAt    map[string]int // a call id -> the count when it was first seen done
	// after, set by the run, notes the calls' counts; the side calls it
	// after each item it hands over, once the bubble is idle.
	after func()
	// stepNow is the run's current step (a fact's append step).
	stepNow func() int
}

func newBCounts() *bCounts {
	return &bCounts{of: map[int]int{}, decides: map[uint64]int{}, lost: map[string][]int{}, endedAt: map[*loopExchange]int{}, closedAt: map[*fakeTalk]int{}, talkEpoch: map[*fakeTalk]int64{}, ranAt: map[string]int{}, doneAt: map[string]int{}}
}

// markEnded notes, at the count so far, each exchange of exs or seen before
// that has ended since the last look. The caller holds the loop's lock.
func (c *bCounts) markEnded(exs []*loopExchange) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ex := range exs {
		if ex != nil && !slices.Contains(c.known, ex) {
			c.known = append(c.known, ex)
		}
	}
	for _, ex := range c.known {
		if _, ok := c.endedAt[ex]; !ok && ex.ended {
			c.endedAt[ex] = c.n
		}
	}
}

// markTalks notes each talk's epoch the first time an item finds it open.
func (c *bCounts) markTalks(epochs map[*fakeTalk]int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for t, e := range epochs {
		if _, ok := c.talkEpoch[t]; !ok {
			c.talkEpoch[t] = e
		}
	}
}

// now is the count so far.
func (c *bCounts) now() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

type boundarySide interface {
	name() string // "main" or "head"
	// wire sets LoopConfig's manager fields and the manager's hooks or
	// sink, with the loop's fake clock as the manager's clock.
	wire(c *LoopConfig, m *session.Manager, clock *fakeclock.Clock)
	// take hands m one Deepgram result. Its delivery, if the manager kept
	// anything, is then pending.
	take(m *session.Manager, mr *api.MessageResponse, st boundaryStamp) error
	// pending lists the undelivered items in the side's own order.
	pending() []boundaryItem
	// deliver hands l the item (main) or every fact up to and including it
	// (head). It returns the results it handed l, in order, and whether it
	// got to it (the head stops at a result the manager has not filled).
	deliver(l *Loop, it boundaryItem) (results []boundaryItem, ok bool)
	deleteSession(l *Loop, id string)                        // after store.DeleteSession
	deleteLines(l *Loop, db *storage.SQLiteStore, id string) // after the store's erase
	// meetingOf and meetingOfTalk name an exchange's and a conversation's
	// meeting; the caller holds l.mu.
	meetingOf(l *Loop, ex *loopExchange) (id string, decided bool)
	meetingOfTalk(l *Loop, tk *talk) (id string, decided bool)
	// placed is, for each token of a result item, the session its owner
	// resolves to over the facts delivered ("?" while undecided); nil where
	// the side places nothing (main). step is the step of the take that
	// made the result (head; -1 unknown).
	placed(l *Loop, it boundaryItem) (ids []string, step int)
	// counts is the head's delivery counts; nil on main.
	counts() *bCounts
	// owners is, for each token of a result item, whether the result gave
	// it a decided owner, and else its epoch; nil on main.
	owners(it boundaryItem) (decided []bool, epochs []uint64)
	// exchangeOwner is the owner the exchange opened with (decided, or its
	// epoch); the caller holds l.mu. Main: decided.
	exchangeOwner(ex *loopExchange) (decided bool, epoch uint64)
}

// Item kinds.
const (
	bItemResult  = "result"
	bItemStarted = "started"
	bItemEnded   = "ended"
	bItemSettled = "settled"
	bItemOther   = "other" // a fact with no letter of its own (head)
)

// boundaryItem is one undelivered item: a result, or a fact of a start, an
// end or a settle.
type boundaryItem struct {
	n       int // in the order the side got it
	kind    string
	session string
	seq     uint64
	failed  bool // a settle of a failed end
	tr      *Transcript
	text    string // a result's text as the voice reads it
	fact    any    // the head's fact
	at      int    // the step the side got it in (head)
}

// boundaryStamp is the driver's state at a take, so that both sides build
// the same Transcript.
type boundaryStamp struct {
	closings int
	open     bool
	base     time.Time // the capture clock's reading at count 0
	at       time.Time // the callback's entry, on the loop's clock
	step     int       // the step of the take (the record's placed[])
	// mr is the result the take was given (head), so that the record
	// can name the words of a result the manager withdrew (takes[]).
	mr *api.MessageResponse
}

// boundaryTranscript is kept as the voice reads it, as cmd's voiceTranscript
// builds it: each word timed by when its start was captured.
func boundaryTranscript(kept *api.MessageResponse, st boundaryStamp) *Transcript {
	if kept == nil || len(kept.Channel.Alternatives) == 0 || strings.TrimSpace(kept.Channel.Alternatives[0].Transcript) == "" {
		return nil
	}
	alt := &kept.Channel.Alternatives[0]
	tr := &Transcript{
		Text: alt.Transcript, IsFinal: kept.IsFinal, SpeechFinal: kept.SpeechFinal, FromFinalize: kept.FromFinalize,
		Closings: st.closings, GateOpen: st.open, At: st.at,
		From: st.base.Add(boundarySeconds(kept.Start)), FromExact: true,
	}
	for i := range alt.Words {
		w := &alt.Words[i]
		speaker := -1
		if w.Speaker != nil {
			speaker = *w.Speaker
		}
		tr.Words = append(tr.Words, Word{Text: w.PunctuatedWord, Speaker: speaker, Start: w.Start, End: w.End, At: st.base.Add(boundarySeconds(w.Start))})
	}
	return tr
}

func boundarySeconds(s float64) time.Duration {
	return time.Duration(math.Round(s * float64(time.Second)))
}

// --- the rig ---

// boundaryGate holds, fails or refuses the manager's writes: the end's at
// one armed point (c: the close write, s: after the save, w: the end
// write, n: the segment count after the clear), each session start's
// CreateSession, while holdStarts is set, until the driver lets it go (N)
// or fails it (Nx), and the next segment write after K.
// bLostWrite is a segment write that K made fail: its session, the step,
// and its text.
type bLostWrite struct {
	id   string
	step int
	text string
}

type boundaryGate struct {
	mu          sync.Mutex
	point       string // the armed end point, "" none
	fail        bool
	failSegment bool         // K: the next segment write fails
	lost        []bLostWrite // the segment writes that failed, in order
	held        chan struct{}
	release     chan struct{}
	holdStarts  bool
	starts      []chan error    // the CreateSessions that wait, oldest first
	created     []string        // the sessions the store created, in order
	closedAt    map[string]int  // the step each session's recording last closed in
	written     map[string]bool // the session's end write passed
	discarded   map[string]int  // the step each session was discarded in (too short)
	step        func() int      // the driver's step now
}

func newBoundaryGate() *boundaryGate {
	return &boundaryGate{closedAt: map[string]int{}, written: map[string]bool{}, discarded: map[string]int{}}
}

func (g *boundaryGate) arm(point string, fail bool) (held chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.point, g.fail = point, fail
	g.held, g.release = make(chan struct{}), make(chan struct{})
	return g.held
}

// at holds the end at point if it is armed there, and reports whether it
// fails there.
func (g *boundaryGate) at(point string) (fail bool) {
	g.mu.Lock()
	if g.point != point {
		g.mu.Unlock()
		return false
	}
	g.point = ""
	fail = g.fail
	held, release := g.held, g.release
	g.mu.Unlock()
	close(held)
	<-release
	return fail
}

func (g *boundaryGate) failsAt(point string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.point == point && g.fail
}

// let releases the held end, and disarms a point the end never reached.
func (g *boundaryGate) let() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.release != nil {
		close(g.release)
		g.release = nil
	}
	g.point = ""
}

// startsHeld is how many session starts wait.
func (g *boundaryGate) startsHeld() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.starts)
}

// letStart lets the oldest waiting start go on, or fails it with err.
func (g *boundaryGate) letStart(err error) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.starts) == 0 {
		return false
	}
	g.starts[0] <- err
	g.starts = g.starts[1:]
	return true
}

func (g *boundaryGate) createdNow() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.created)
}

// boundaryReplies is the loop's voice record: the real store, with a gate
// that holds the next reply write after Yh until y.
type boundaryReplies struct {
	*storage.SQLiteStore
	counts  *bCounts       // head: the delivery counts; nil on main
	wrote   map[string]int // a row's key -> the delivery count when its write ran
	mu      sync.Mutex
	arm     bool          // Yh: hold the next reply write
	held    chan struct{} // the hold's release
	entered bool          // a reply write waits at the hold
}

func (r *boundaryReplies) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	r.mu.Lock()
	var wait chan struct{}
	if r.arm && item.Kind == "reply" {
		r.arm, r.entered, wait = false, true, r.held
	}
	r.mu.Unlock()
	if wait != nil {
		<-wait
	}
	at := 0
	if r.counts != nil {
		at = r.counts.now()
	}
	id, ok, err := r.SQLiteStore.AddVoiceItem(item)
	if err == nil && r.counts != nil {
		r.mu.Lock()
		if r.wrote == nil {
			r.wrote = map[string]int{}
		}
		r.wrote[fmt.Sprintf("%s/%d", item.SessionID, id)] = at
		r.mu.Unlock()
	}
	return id, ok, err
}

// boundarySpeaker opens the loop's output stream on a paced device. After V,
// the next Open waits until v: a sound begun meanwhile waits for the
// speaker with none of it played, so a Cancel ends it at once, and a sound
// that leaves the loop's sounds while V holds was cut.
type boundarySpeaker struct {
	mu   sync.Mutex
	arm  bool
	hold chan struct{}
}

func (s *boundarySpeaker) open(string) (audio.PlaybackStream, int, error) {
	s.mu.Lock()
	var wait chan struct{}
	if s.arm {
		s.arm, wait = false, s.hold
	}
	s.mu.Unlock()
	if wait != nil {
		<-wait
	}
	return &pacedDevice{}, 48000, nil
}

type boundaryStore struct {
	*storage.SQLiteStore
	g *boundaryGate
}

// CreateSession and EndSession are in each side's file: their signatures are
// that commit's session.Store's. They call these.

// holdCreate makes a session start wait while the driver holds starts,
// until N lets it go or Nx fails it, and returns the error it is let go
// with.
func (s *boundaryStore) holdCreate() error {
	s.g.mu.Lock()
	var wait chan error
	if s.g.holdStarts {
		wait = make(chan error, 1)
		s.g.starts = append(s.g.starts, wait)
	}
	s.g.mu.Unlock()
	if wait == nil {
		return nil
	}
	return <-wait
}

// createdSession records that the store created id.
func (s *boundaryStore) createdSession(id string) {
	s.g.mu.Lock()
	s.g.created = append(s.g.created, id)
	s.g.mu.Unlock()
}

func (s *boundaryStore) RecordSessionClose(id string, closedAt time.Time) error {
	if s.g.at("c") {
		return errors.New("planted: the store refused the close write")
	}
	return s.SQLiteStore.RecordSessionClose(id, closedAt)
}

// refuseEnd is the end write's hold point w: it holds the write, and
// refuses it when the point is armed to fail.
func (s *boundaryStore) refuseEnd() error {
	if s.g.at("w") {
		return errors.New("planted: the store refused the end write")
	}
	return nil
}

// wroteEnd records that the store wrote id's end.
func (s *boundaryStore) wroteEnd(id string) {
	s.g.mu.Lock()
	s.g.written[id] = true
	s.g.mu.Unlock()
}

// CountSegments holds an end at point n: its clear ran, its closing is
// live, and no start is under way (Enk).
func (s *boundaryStore) CountSegments(id string) (int, error) {
	s.g.at("n")
	return s.SQLiteStore.CountSegments(id)
}

// AppendSegment refuses the next segment write after K, once.
func (s *boundaryStore) AppendSegment(id string, seg transcribe.Segment) error {
	s.g.mu.Lock()
	fail := s.g.failSegment
	s.g.failSegment = false
	if fail {
		s.g.lost = append(s.g.lost, bLostWrite{id: id, step: s.g.step(), text: seg.Text})
	}
	s.g.mu.Unlock()
	if fail {
		return errors.New("planted: the store refused the segment write")
	}
	return s.SQLiteStore.AppendSegment(id, seg)
}

func (s *boundaryStore) DiscardSession(id string) error {
	err := s.SQLiteStore.DiscardSession(id)
	if err == nil {
		s.g.mu.Lock()
		s.g.discarded[id] = s.g.step()
		s.g.mu.Unlock()
	}
	return err
}

type boundaryRecorder struct {
	*audio.Recorder
	dir string
	g   *boundaryGate
}

func (r *boundaryRecorder) EndSession(id string) (string, error) {
	fail, raw := r.g.failsAt("s"), recording.RawPath(r.dir, id)
	if fail {
		if err := os.Rename(raw, raw+".away"); err != nil {
			fail = false
		}
	}
	path, err := r.Recorder.EndSession(id)
	r.g.mu.Lock()
	if _, ok := r.g.closedAt[id]; !ok || err == nil {
		r.g.closedAt[id] = r.g.step()
	}
	r.g.mu.Unlock()
	r.g.at("s")
	if fail {
		_ = os.Rename(raw+".away", raw)
	}
	return path, err
}

// boundaryMic is the live stream: its count moves only as the driver
// captures, and no reconnect moves a word on it.
type boundaryMic struct {
	mu   sync.Mutex
	said time.Duration
}

func (s *boundaryMic) Captured() time.Duration                      { s.mu.Lock(); defer s.mu.Unlock(); return s.said }
func (s *boundaryMic) CapturedSince(at time.Duration) time.Duration { return max(s.Captured()-at, 0) }
func (*boundaryMic) CapturedBefore(at time.Duration) time.Duration  { return at }
func (*boundaryMic) MaxBehind() time.Duration                       { return time.Minute }

// boundaryTemplate is a migrated record, made once per process and copied
// for each script.
var boundaryTemplate = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "boundary-template")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "record.db")
	db, err := storage.NewSQLiteStore(path)
	if err != nil {
		return nil, err
	}
	if err := boundaryClose(db); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

// boundaryClose closes db and its sql.DB: the store's Close shuts its gate
// and drops its connection, but leaves the sql.DB's connection opener
// running, which a testing/synctest bubble must not end with.
func boundaryClose(db *storage.SQLiteStore) error {
	return errors.Join(db.Close(), db.DB().Close())
}

// boundaryCaptureBase is the capture clock's reading at count 0.
var boundaryCaptureBase = loopBase

// Each capture letter captures this much audio; its word lies 0.05 s to
// 0.25 s into it.
const boundaryLetterAudio = 300 * time.Millisecond

var bTokenRe = regexp.MustCompile(`\b(W\d+|REPLY-\d+)\b`)

// bTokens are the script's tokens in text: its words and its replies.
func bTokens(text string) []string { return bTokenRe.FindAllString(text, -1) }

// --- the record ---

// boundaryRecord is what one side's run of one script shows, one JSON line
// per script. Sessions are named A, B, C in the order the store created
// them, so the two sides' records compare.
type boundaryRecord struct {
	Gen       string            `json:"gen"`
	Side      string            `json:"side"`
	Commit    string            `json:"commit"`
	Key       string            `json:"key"`
	Keeps     bool              `json:"keeps"`
	Profile   string            `json:"profile,omitempty"`
	Seed      uint64            `json:"seed,omitempty"`
	Row       string            `json:"row,omitempty"`
	Fatal     string            `json:"fatal,omitempty"` // the run could not go on: UNKNOWN
	Sessions  []string          `json:"sessions"`
	Ended     map[string]int    `json:"ended,omitempty"`   // the step each session's end completed in
	Deleted   map[string]int    `json:"deleted,omitempty"` // the step of each session's delete (X, or a discard)
	Erased    map[string]int    `json:"erased,omitempty"`  // the step of its lines' delete (L)
	Steps     []bStep           `json:"steps"`
	Words     map[string]*bWord `json:"words"`
	Exchanges []*bExchange      `json:"exchanges"`
	Wakes     []*bWake          `json:"wakes"`
	Convs     []*bConv          `json:"convs"`
	Calls     []*bCall          `json:"calls"`
	Rows      []*bRow           `json:"rows"`
	Held      []*bHeld          `json:"held"`
	Sounds    []bSound          `json:"sounds"`
	Journal   []bLine           `json:"journal"`
	Placed    []bPlaced         `json:"placed,omitempty"` // head: the owner the manager gave each token in each take
	Facts     []bFact           `json:"facts,omitempty"`  // head: each meeting fact handed to the loop, in order
	Takes     []bTake           `json:"takes,omitempty"`  // head: each token of each result the manager appended, kept or withdrawn
}

// bFact is a meeting fact the head handed to its loop (results are in words
// and wakes). N is its delivery count and Step the step it was handed in;
// Appended is the step the manager appended it to the stream in (the pump
// hands a fact over later, when a letter delivers the stream up to it);
// Why is a Settled fact's reason; Epochs are the epochs it decides.
type bFact struct {
	N        int      `json:"n"`
	Step     int      `json:"step"`
	Appended int      `json:"appended"`
	Kind     string   `json:"kind"`
	Session  string   `json:"session"`
	Seq      uint64   `json:"seq,omitempty"`
	Why      string   `json:"why,omitempty"`
	Epochs   []uint64 `json:"epochs,omitempty"`
}

// bTake is one token of one result the manager appended to the stream,
// kept or withdrawn: N is the result's place in the stream (from 1),
// Appended the step the manager appended it in, and the owner the take
// placed the token with (Decided and its Session, or Undecided with its
// Epoch and the ending session that may still take it). Delivered says the
// result reached the loop. Unsure says the result was withdrawn with a
// placement split between two owners: a withdrawn result's words are those
// the take was given, and a part the manager dropped at the floor would
// move the split, so the token's owner is not known.
type bTake struct {
	Token     string `json:"token"`
	N         int    `json:"n"`
	Appended  int    `json:"appended"`
	Final     bool   `json:"final"`
	Decided   bool   `json:"decided"`
	Epoch     uint64 `json:"epoch,omitempty"`
	Session   string `json:"session"`
	Delivered bool   `json:"delivered"`
	Unsure    bool   `json:"unsure,omitempty"`
}

// bTakesSide is a side that records every result its manager appended
// (the head).
type bTakesSide interface {
	takes() []bTake
}

// bTalkEpochSide is a side whose talks are owned by an epoch while
// undecided (the head): talkEpoch is the epoch of tk's Undecided owner, -1
// if its owner is Decided. The caller holds the loop's lock.
type bTalkEpochSide interface {
	talkEpoch(tk *talk) int64
}

type bStep struct {
	Letter string `json:"letter"`
	Noop   bool   `json:"noop,omitempty"`
	Class  string `json:"class"`
	Count  int    `json:"count,omitempty"` // the delivery count at the step's end (head)
	// Delivered is the first and last delivery numbers handed over in the
	// step (head; none if it handed none).
	Delivered []int `json:"delivered,omitempty"`
	// CountS is the capture count at the step's end, in seconds on the
	// count, the clock the words' capture spans use (head; 0 not recorded).
	CountS float64 `json:"count_s,omitempty"`
}

type bWord struct {
	Said       int        `json:"said"`
	Class      string     `json:"class"`
	Meeting    string     `json:"meeting"`           // the session that stored it last; "" none
	Stored     int        `json:"stored"`            // the step it was first stored in; -1 never
	Deleted    int        `json:"deleted"`           // the step a delete reached it; -1 none
	AfterClose bool       `json:"after_close"`       // captured while a recording was closed
	Current    string     `json:"current,omitempty"` // the current meeting as it was captured
	Capture    [2]float64 `json:"capture"`           // its capture span, seconds on the count
	Lost       int        `json:"lost,omitempty"`    // the step of a segment write that failed (K) and held it; 0 none
	LostIn     string     `json:"lost_in,omitempty"` // the session that write was for
	// DecidedAt is the delivery count of the fact that decided it: its
	// result if that placed it Decided, else the fact that decided its
	// epoch; -1 none. LostAt is its Lost fact's. Head only.
	DecidedAt int `json:"decided_at,omitempty"`
	LostAt    int `json:"lost_at,omitempty"`
	// InterimOnly: every take that held it before its meeting's end
	// completed was an interim, and no take stored it.
	InterimOnly bool `json:"interim_only,omitempty"`

	interim, final bool // taken by an interim, by a final, before its meeting's end completed
}

type bAt struct {
	Step   int      `json:"step"`
	Tokens []string `json:"tokens"`
}

type bExchange struct {
	Opened int `json:"opened"`
	Conv   int `json:"conv"` // the conversation whose talk holds it; -1 none seen
	// DecidedAt is the delivery count of the fact that decided its meeting
	// (head; -1 none).
	DecidedAt int `json:"decided_at,omitempty"`
	// EndedAt is the delivery count after which it was first seen ended
	// (head; -1 still open at the run's end).
	EndedAt  int `json:"ended_at,omitempty"`
	openedAs struct {
		decided bool
		epoch   uint64
	}
	Lived []bMeetingAt `json:"lived"` // each change of its meeting
	Heard []bAt        `json:"heard"` // the tokens it heard, by the step first heard
}

type bMeetingAt struct {
	Step    int    `json:"step"`
	Meeting string `json:"meeting"`
	Decided bool   `json:"decided"`
}

type bWake struct {
	Token      string      `json:"token"` // its first word
	Start      float64     `json:"start"` // the capture start of "Wispr,", seconds on the count
	Said       int         `json:"said"`
	Deliveries []bWakeSeen `json:"deliveries"`
}

type bWakeSeen struct {
	Step     int  `json:"step"`
	Heard    bool `json:"heard"`        // the exchange open after the step hears the token
	Exchange int  `json:"exchange"`     // its index in Exchanges; -1 none
	Chime    bool `json:"chime"`        // a wake timing line at the step
	At       int  `json:"at,omitempty"` // the delivery count of the wake's result (head)
}

type bConv struct {
	Opened       int      `json:"opened"`
	Meeting      string   `json:"meeting"`
	Decided      bool     `json:"decided"`
	RunSessions  []string `json:"run_sessions,omitempty"`
	Seed         []string `json:"seed"`
	SeedHeld     []string `json:"seed_held"`
	Told         []bAt    `json:"told"`              // the tokens of each context, by step
	Unseen       bool     `json:"unseen,omitempty"`  // its talk opened and closed within one letter: no snapshot saw it
	ReadAt       int      `json:"read_at,omitempty"` // the delivery count when the voice's Open was called (head; -1 unknown)
	StartSession string   `json:"start_session"`     // the Start.SessionID its Open got
	// Epoch is the epoch of its talk's Undecided owner when its seed was
	// read, -1 if that owner was Decided (read at the first snapshot that
	// saw the talk; for an unseen talk, after the item whose handling
	// opened it); ClosedAt the delivery count at
	// which its talk closed, -1 if still open at the run's end (head).
	Epoch    int64 `json:"epoch,omitempty"`
	ClosedAt int   `json:"closed_at,omitempty"`
	contexts int
	answers  int
}

type bCall struct {
	ID         string   `json:"id"`
	Sent       int      `json:"sent"`
	Conv       int      `json:"conv"`
	Taken      bool     `json:"taken"`
	Ran        int      `json:"ran"` // -1 never
	RunSession string   `json:"run_session"`
	Heard      []string `json:"heard"`
	Status     string   `json:"status"`
	Reason     string   `json:"reason"`
	Answered   int      `json:"answered"` // -1 never
	// RanAt is the delivery count when its run started, DoneAt the first
	// count at which it was answered or refused or its conversation closed
	// (head; -1 none).
	RanAt  int `json:"ran_at,omitempty"`
	DoneAt int `json:"done_at,omitempty"`
}

type bRow struct {
	Session string   `json:"session"`
	Kind    string   `json:"kind"`
	Status  string   `json:"status"`
	Held    bool     `json:"held"`
	Tokens  []string `json:"tokens"`
	Seen    int      `json:"seen"`
	Gone    int      `json:"gone"` // the step it was found gone from the store; -1 not
	// WrittenAt is the delivery count when its store write ran (head; -1
	// not seen).
	WrittenAt int `json:"written_at,omitempty"`
	// Exchange is the index in exchanges[] of the exchange a heard or said
	// row belongs to, and ExchangeEndedAt that exchange's ended_at (head;
	// absent if no exchange of the record matches).
	Exchange        *int `json:"exchange,omitempty"`
	ExchangeEndedAt *int `json:"exchange_ended_at,omitempty"`
	key             string
	sid             string // the session's id
	exN             int    // the store's exchange number (VoiceItem.Exchange)
}

type bHeld struct {
	Reply     string `json:"reply"`
	Step      int    `json:"step"`
	Session   string `json:"session"`
	StillHeld bool   `json:"still_held"`
	// Announced is the step the store first held the reply's announce
	// marker (MarkVoiceReplyAnnounced), -1 never; Err is what the delivery
	// returned ("" nil).
	Announced int    `json:"announced"`
	Err       string `json:"err,omitempty"`
	event     string
	done      chan error // a held delivery's return (Yh), nil once read
}

// bSound is a timing line of a sound, or the output's record of a sound
// the loop plays (output_play) or cut while V held (output_cut, with the
// letter of the step).
type bSound struct {
	Step    int    `json:"step"`
	Event   string `json:"event"`
	Session string `json:"session"`
	Letter  string `json:"letter,omitempty"`
}

type bLine struct {
	Step   int    `json:"step"`
	Tokens bool   `json:"tokens"`
	Text   string `json:"text"`
}

// bPlaced is the owner the manager gave one token in one take: the take's
// step, whether it was a final, and the session the owner resolves to over
// every fact after the epilogue ("?" undecided). One entry per take that
// reached the loop, in stream order.
type bPlaced struct {
	Token string `json:"token"`
	Step  int    `json:"step"`
	Final bool   `json:"final"`
	// Decided is the owner's kind as the take gave it; Epoch is an
	// Undecided owner's epoch, which the judge resolves over facts[].
	Decided bool   `json:"decided"`
	Epoch   uint64 `json:"epoch,omitempty"`
	Meeting string `json:"meeting"`
}

// --- the driver ---

// boundaryTick is how far the bubble's clock moves after each step, once
// every goroutine waits: the loop's short waits on the time package's clock
// (loopSaveWait, loopRefuseWait) end within the step. The loop's own clock
// moves only at Q, T and the epilogue.
const boundaryTick = loopSaveWait + 500*time.Millisecond

// boundaryRun is one script's run on one side.
type boundaryRun struct {
	t    *testing.T
	side boundarySide
	sc   *boundaryScript
	r    *loopRig
	m    *session.Manager
	db   *storage.SQLiteStore
	g    *boundaryGate
	raw  *audio.Recorder
	mic  *boundaryMic
	feed io.Writer
	rec  *boundaryRecord

	stepMu sync.Mutex
	step   int

	said     int
	utter    *bUtter
	closings int
	paused   bool

	dir      string
	endID    string
	endPoint string     // where the end is held now; "" once released
	endLast  string     // where the last end was armed
	endDone  chan error // the end's StopSession, until it returns
	counting bool       // an end that cleared its session is held at its segment count (Enk)
	tails    []chan error
	failure  map[string]string // each session's last end failure: c, s or w
	takes    []chan error      // takes and flushes that wait
	ended    []string          // the meetings whose end completed, in order
	calls    int
	replies  int
	answered map[string]bool
	openHeld chan struct{}
	voiceRec *boundaryReplies
	speaker  *boundarySpeaker
	out      *audio.Output
	// playing maps each sound the loop has playing, as the last snapshot or
	// settle saw it, to its meeting; plays are the output_play sounds seen
	// since the last snapshot; soundHeld is true from V until v.
	playing   map[*loopSound]string
	plays     []bSound
	soundHeld bool

	delivered []boundaryItem // the results delivered in this step
	results   []boundaryItem // every result delivered
	seenRuns  int
	seenLines int
	seenLogs  int
	rows      map[string]*bRow
	exs       map[*loopExchange]*bExchange
	exIndex   map[*loopExchange]int
	exHeard   map[*loopExchange][]string // the tokens each exchange heard, at the last snapshot
	prevOpen  *loopExchange              // the open exchange at the last snapshot
	convs     map[*fakeTalk]*bConv
	convIndex map[*fakeTalk]int
	talkOf    map[*fakeTalk]*talk  // the loop's talk of each conversation, once seen; kept after it closes
	callTalk  map[string]*fakeTalk // each call's conversation
	stored    map[string]string    // token to the session that stored it last
	capture   map[string][2]float64
}

// bUtter is the open utterance.
type bUtter struct {
	toks    []bTok
	wake    bool
	taken   int // the tokens a take had
	interim bool
	wakeIdx int // its wake's index in the record's Wakes; -1 none yet
}

type bTok struct {
	text       string
	start, end float64
}

func (u *bUtter) words() int {
	n := 0
	for _, tk := range u.toks {
		if strings.HasPrefix(tk.text, "W") && tk.text != "Wispr," {
			n++
		}
	}
	return n
}

func (b *boundaryRun) now() int {
	b.stepMu.Lock()
	defer b.stepMu.Unlock()
	return b.step
}

func (b *boundaryRun) setStep(n int) {
	b.stepMu.Lock()
	b.step = n
	b.stepMu.Unlock()
}

// name is a session's name in the record.
func (b *boundaryRun) name(id string) string { return bNameIn(b.g.createdNow(), id) }

// bNameIn names session id by its place in created; "" stays "", and an id
// not created is "?" and the id.
func bNameIn(created []string, id string) string {
	if id == "" {
		return ""
	}
	if i := slices.Index(created, id); i >= 0 {
		return bSessionName(i)
	}
	return "?" + id
}

// bPlacementName is a placement's meeting in the record: "?" (undecided
// after the epilogue) stays "?", any other id is named as a session.
func bPlacementName(created []string, id string) string {
	if id == "?" {
		return "?"
	}
	return bNameIn(created, id)
}

func bSessionName(i int) string {
	if i < 26 {
		return string(rune('A' + i))
	}
	return fmt.Sprintf("S%d", i)
}

// settle waits until every goroutine of the script waits, lets the
// bubble's clock move by boundaryTick, and waits again. While a reply write
// is held (Yh until y) the delivery holds the loop's heldMu, and a goroutine
// may wait on it (an end's ClearHeld effect, a held row's write): a bubble
// does not count a wait on a mutex as durably blocked, so it can neither
// wait nor move its clock. Such a step lets every goroutine that can run
// run, and no time passes until y.
func (b *boundaryRun) settle() {
	if b.replyWaits() {
		for range 256 {
			runtime.Gosched()
		}
		return
	}
	synctest.Wait()
	b.notePlays() // before the tick plays a chime out
	time.Sleep(boundaryTick)
	synctest.Wait()
}

// notePlays records, as output_play at this step, each sound the loop
// plays that was not seen before: a chime or an error sound (session "")
// or an answer's sound (its session). A sound shorter than the step's tick
// is gone by the snapshot, so settle calls this before its tick too.
func (b *boundaryRun) notePlays() {
	l := b.r.l
	step := b.now()
	l.mu.Lock()
	for s := range l.sounds {
		if _, ok := b.playing[s]; !ok {
			b.playing[s] = b.name(s.sessionID)
			b.plays = append(b.plays, bSound{Step: step, Event: "output_play", Session: b.playing[s]})
		}
	}
	l.mu.Unlock()
}

// replyWaits says a reply write waits at the gate (Yh, before y).
func (b *boundaryRun) replyWaits() bool {
	g := b.voiceRec
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.held != nil && g.entered
}

func newBoundaryRun(t *testing.T, sc *boundaryScript, rec *boundaryRecord) *boundaryRun {
	t.Helper()
	tmpl, err := boundaryTemplate()
	if err != nil {
		t.Fatalf("the template record: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "record.db")
	if err := os.WriteFile(path, tmpl, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	b := &boundaryRun{
		t: t, side: newBoundarySide(), sc: sc, db: db, g: newBoundaryGate(), mic: &boundaryMic{}, rec: rec,
		failure: map[string]string{}, answered: map[string]bool{}, rows: map[string]*bRow{}, exHeard: map[*loopExchange][]string{},
		exs: map[*loopExchange]*bExchange{}, exIndex: map[*loopExchange]int{}, convs: map[*fakeTalk]*bConv{}, convIndex: map[*fakeTalk]int{},
		talkOf: map[*fakeTalk]*talk{}, callTalk: map[string]*fakeTalk{},
		stored: map[string]string{}, capture: map[string][2]float64{},
	}
	b.g.step, b.dir = b.now, dir
	b.raw = audio.NewRecorder(dir)
	b.feed = b.raw.Writer(io.Discard)
	// A minimum of one segment makes every end count its segments (the hold
	// point n) and discards only a meeting with none, on both sides.
	b.m = session.NewManager(&boundaryStore{db, b.g}, &boundaryRecorder{b.raw, dir, b.g}, nil, nil, session.NewDetector(time.Hour), 1)
	b.m.SetLiveStream(b.mic)
	b.voiceRec, b.speaker, b.playing = &boundaryReplies{SQLiteStore: db, counts: b.side.counts()}, &boundarySpeaker{}, map[*loopSound]string{}
	b.out = audio.NewOutput(audio.OutputConfig{Open: b.speaker.open})
	b.r = newLoopRig(t, sc.keeps, func(c *LoopConfig, r *loopRig) {
		r.syncJournal = true // as bubbleRig
		// The manager names every meeting: the rig starts the loop in none.
		r.session = ""
		// Red makes held replies announce and play the answer chime, the
		// sound a meeting owns (held.go announceReply, signalHeldLocked).
		c.Recorder, c.Output, c.Red = b.voiceRec, b.out, func() bool { return true }
		b.side.wire(c, b.m, r.clock)
	})
	b.r.tools.hold = true
	if c := b.side.counts(); c != nil {
		c.after = b.noteCalls
		c.stepNow = b.now
	}
	t.Cleanup(b.teardown)
	return b
}

// noteCalls notes, at the count so far, each call whose run or end (an
// answer, a refusal, or its conversation closed) is seen for the first time,
// and each talk seen closed for the first time.
func (b *boundaryRun) noteCalls() {
	c := b.side.counts()
	if c == nil {
		return
	}
	n := c.now()
	runs := b.r.tools.runsNow()
	b.r.voice.mu.Lock()
	talks := slices.Clone(b.r.voice.talks)
	b.r.voice.mu.Unlock()
	var done []string
	var closed []*fakeTalk
	for _, t := range talks {
		for _, a := range t.answersNow() {
			done = append(done, a.callID)
		}
		if t.isClosed() {
			closed = append(closed, t)
		}
	}
	for id, t := range b.callTalk {
		if t.isClosed() {
			done = append(done, id)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, run := range runs {
		if _, ok := c.ranAt[run.ID]; !ok {
			c.ranAt[run.ID] = n
		}
	}
	for _, id := range done {
		if _, ok := c.doneAt[id]; !ok {
			c.doneAt[id] = n
		}
	}
	for _, t := range closed {
		if _, ok := c.closedAt[t]; !ok {
			c.closedAt[t] = n
		}
	}
}

// teardown lets everything the script holds go, and stops the manager, so
// that the bubble ends with every goroutine it started.
func (b *boundaryRun) teardown() {
	b.g.mu.Lock()
	b.g.holdStarts = false
	b.g.mu.Unlock()
	for b.g.letStart(nil) {
	}
	b.g.let()
	b.r.voice.mu.Lock()
	if g := b.r.voice.openGate; g != nil {
		close(g)
		b.r.voice.openGate = nil
	}
	b.r.voice.mu.Unlock()
	b.letReply()
	b.letSound()
	for _, run := range b.r.tools.runsNow() {
		if !b.answered[run.ID] {
			b.answered[run.ID] = true
			b.r.tools.release(run.ID, tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
		}
	}
	synctest.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = b.m.ForceEndSession(ctx)
	_ = b.m.StopBackground(ctx)
	b.r.l.Close()
	_ = b.out.Close()
	if err := boundaryClose(b.db); err != nil {
		b.t.Errorf("close the record: %v", err)
	}
}

// run runs the prelude, each letter and the epilogue, and fills the record.
func (b *boundaryRun) run() {
	b.prelude()
	for _, letter := range b.sc.letters {
		b.letter(letter)
	}
	b.epilogue()
	b.finish()
}

func (b *boundaryRun) begin(letter string) {
	b.setStep(len(b.rec.Steps))
	b.rec.Steps = append(b.rec.Steps, bStep{Letter: letter, Class: b.stepClass()})
}

func (b *boundaryRun) done(noop bool) {
	b.settle()
	b.collect()
	b.rec.Steps[len(b.rec.Steps)-1].Noop = noop
	b.snapshot()
	if c := b.side.counts(); c != nil {
		n, prev := len(b.rec.Steps), 0
		if n > 1 {
			prev = b.rec.Steps[n-2].Count
		}
		st := &b.rec.Steps[n-1]
		st.Count = c.now()
		st.CountS = b.mic.Captured().Seconds()
		if st.Count > prev {
			st.Delivered = []int{prev + 1, st.Count}
		}
	}
}

// letter runs one letter of the script as one step.
func (b *boundaryRun) letter(letter string) {
	b.begin(letter)
	noop := false
	switch letter {
	case "S", "W", "w", "+":
		noop = b.say(letter)
	case "I", "F", "f", "M":
		noop = b.take(letter)
	case "U":
		b.wait(func() error { return b.m.UtteranceEnd(nil) })
	case "Eck", "Ecx", "Esk", "Esx", "Ewk", "Ewx", "Enk":
		noop = b.end(letter[1:2], letter[2] == 'x')
	case "K":
		b.g.mu.Lock()
		b.g.failSegment = true
		b.g.mu.Unlock()
	case "R":
		noop = b.release()
	case "N":
		noop = !b.g.letStart(nil)
	case "Nx":
		noop = !b.g.letStart(errors.New("planted: the store refused the start"))
	case "Dr":
		noop = !b.deliver(bItemResult, false)
	case "De":
		noop = !b.deliver(bItemEnded, true)
	case "Ds":
		noop = !b.deliver(bItemStarted, true)
	case "Df":
		noop = !b.deliver(bItemSettled, true)
	case "Dn":
		noop = !b.deliver(bItemOther, false)
	case "X":
		noop = b.remove(false, false)
	case "L":
		noop = b.remove(true, false)
	case "L1":
		noop = b.remove(true, true)
	case "C":
		noop = b.call()
	case "A":
		noop = b.answer()
	case "Y":
		b.reply(false)
	case "Yh":
		noop = b.reply(true)
	case "y":
		noop = b.letReply()
	case "V":
		noop = b.holdSound()
	case "v":
		noop = b.letSound()
	case "O":
		noop = b.holdOpen()
	case "o":
		noop = b.letOpen()
	case "P":
		noop = b.pause()
	case "Z":
		noop = b.resume()
	case "Q":
		b.r.clock.Advance(ExchangeQuietWait + 100*time.Millisecond)
	case "T":
		b.r.clock.Advance(loopIdleClose + time.Second)
	default:
		b.t.Fatalf("the script %q has the unknown letter %q", b.sc.key, letter)
	}
	b.done(noop)
}

// current is the meeting whose end the end letters start: the manager's
// current session, none while a start waits.
func (b *boundaryRun) current() string {
	if b.g.startsHeld() > 0 {
		return ""
	}
	id, _ := b.m.ActiveSession()
	return id
}

// stepClass is the boundary class of the step now: where it falls in an
// end, a pause or a start. Failures are counted by the class of their word.
func (b *boundaryRun) stepClass() string {
	cur := b.current()
	switch {
	case b.paused:
		return "paused"
	case b.endDone != nil && b.endPoint != "":
		if b.failure[b.endID] != "" {
			return "retry"
		}
		return map[string]string{"c": "stop-open", "s": "save", "w": "write"}[b.endPoint]
	case cur != "" && b.failure[cur] != "":
		return map[string]string{"c": "failed-open", "s": "failed-save", "w": "refused-write"}[b.failure[cur]]
	case cur == "" && len(b.ended) > 0:
		return "start-pending"
	case cur != "" && len(b.ended) > 0:
		return "settled"
	}
	return "open"
}

// capture captures d of audio.
func (b *boundaryRun) captureAudio(d time.Duration) {
	b.mic.mu.Lock()
	b.mic.said += d
	b.mic.mu.Unlock()
	if _, err := b.feed.Write(make([]byte, int(d.Seconds()*16000)*2)); err != nil {
		b.t.Fatal(err)
	}
}

// word says a new token, captured from start to end seconds on the count.
func (b *boundaryRun) word(start, end float64) bTok {
	b.said++
	tok := fmt.Sprintf("W%d", b.said)
	// SinceClose is true whenever no recording is open, also before the first
	// one opens: a word said before any session was created (the prelude) is
	// not captured after a close.
	_, closed := b.raw.SinceClose()
	closed = closed && len(b.g.createdNow()) > 0
	b.rec.Words[tok] = &bWord{Said: b.now(), Class: b.stepClass(), Stored: -1, Deleted: -1, AfterClose: closed, Current: b.name(b.current()), Capture: [2]float64{start, end}}
	b.capture[tok] = [2]float64{start, end}
	return bTok{tok, start, end}
}

// The capture span say gives a wake's "Wispr,", from its letter's capture
// time: in W, and in a bare w.
const bWisprFrom, bWisprToW, bWisprToBare = 0.05, 0.12, 0.25

func (b *boundaryRun) say(letter string) (noop bool) {
	u := b.utter
	at := b.mic.Captured().Seconds()
	switch letter {
	case "S", "W", "w":
		if u != nil {
			return true
		}
		u = &bUtter{wakeIdx: -1}
		switch letter {
		case "S":
			u.toks = []bTok{b.word(at+0.05, at+0.25)}
		case "W":
			u.wake = true
			u.toks = []bTok{{"Wispr,", at + bWisprFrom, at + bWisprToW}, b.word(at+0.15, at+0.25)}
		case "w":
			u.wake = true
			u.toks = []bTok{{"Wispr,", at + bWisprFrom, at + bWisprToBare}}
		}
		b.utter = u
	case "+":
		if u == nil || u.words() >= 3 {
			return true
		}
		u.toks = append(u.toks, b.word(at+0.05, at+0.25))
	}
	if u.wake && u.wakeIdx < 0 && u.words() > 0 {
		u.wakeIdx = len(b.rec.Wakes)
		b.rec.Wakes = append(b.rec.Wakes, &bWake{Token: u.toks[1].text, Start: u.toks[0].start, Said: b.now()})
	}
	b.captureAudio(boundaryLetterAudio)
	return false
}

// result is a Deepgram result of the utterance's tokens, each moved by
// shift seconds.
func (u *bUtter) result(final, speechFinal bool, shift float64) *api.MessageResponse {
	sp := 0
	var text []string
	alt := api.Alternative{}
	for _, tk := range u.toks {
		text = append(text, tk.text)
		alt.Words = append(alt.Words, api.Word{Word: tk.text, PunctuatedWord: tk.text, Start: tk.start + shift, End: tk.end + shift, Speaker: &sp})
	}
	alt.Transcript = strings.Join(text, " ")
	return &api.MessageResponse{Type: "Results", IsFinal: final, SpeechFinal: speechFinal, Start: u.toks[0].start + shift, Channel: api.Channel{Alternatives: []api.Alternative{alt}}}
}

func (b *boundaryRun) stamp() boundaryStamp {
	return boundaryStamp{closings: b.closings, open: !b.paused, base: boundaryCaptureBase, at: b.r.clock.Now(), step: b.now()}
}

func (b *boundaryRun) take(letter string) (noop bool) {
	u := b.utter
	switch {
	case u == nil, letter == "I" && u.taken == len(u.toks), letter != "I" && u.words() == 0, letter == "M" && !u.interim:
		return true
	}
	final := letter != "I"
	shift := 0.0
	if letter == "M" {
		shift = -0.2
	}
	mr := u.result(final, letter == "F" || letter == "M", shift)
	for _, tk := range u.toks {
		w := b.rec.Words[tk.text]
		if w == nil || slices.ContainsFunc(b.ended, func(id string) bool { return b.name(id) == w.Current }) {
			continue
		}
		if final {
			w.final = true
		} else {
			w.interim = true
		}
	}
	if final {
		b.utter = nil
		across := map[bool]bool{}
		for _, tk := range u.toks {
			if w := b.rec.Words[tk.text]; w != nil {
				across[w.AfterClose] = true
			}
		}
		if len(across) == 2 {
			for _, tk := range u.toks {
				if w := b.rec.Words[tk.text]; w != nil {
					w.Class = "across"
				}
			}
		}
	} else {
		u.taken, u.interim = len(u.toks), true
	}
	st := b.stamp()
	b.wait(func() error { return b.side.take(b.m, mr, st) })
	return false
}

// wait runs f, a take or a flush that may wait on a held start, on a
// goroutine of its own, and keeps it while it waits.
func (b *boundaryRun) wait(f func() error) {
	done := make(chan error, 1)
	go func() { done <- f() }()
	b.takes = append(b.takes, done)
}

// collect gathers the takes, flushes and ends that returned.
func (b *boundaryRun) collect() {
	b.takes = slices.DeleteFunc(b.takes, func(done chan error) bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	b.tails = slices.DeleteFunc(b.tails, func(done chan error) bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
	if b.endDone == nil {
		return
	}
	select {
	case err := <-b.endDone:
		b.endDone = nil
		b.endedAs(err)
		return
	default:
	}
	// The end still runs: it is held, or it wrote its end and waits on the
	// next start to store the words said meanwhile.
	b.g.mu.Lock()
	written := b.g.written[b.endID]
	b.g.mu.Unlock()
	if written && b.endPoint == "" {
		b.tails = append(b.tails, b.endDone)
		b.endDone = nil
		b.endedAs(nil)
	}
}

func (b *boundaryRun) endedAs(err error) {
	id := b.endID
	if err != nil {
		b.failure[id] = b.endLast
	} else {
		delete(b.failure, id)
		b.ended = append(b.ended, id)
		b.rec.Ended[b.name(id)] = b.now()
	}
	b.endID, b.endPoint = "", ""
}

func (b *boundaryRun) end(point string, fail bool) (noop bool) {
	id := b.current()
	if id == "" || b.endDone != nil {
		return true
	}
	held := b.g.arm(point, fail)
	done := make(chan error, 1)
	go func() { done <- b.m.StopSession(context.Background(), id) }()
	b.endID, b.endDone, b.endLast = id, done, point
	synctest.Wait()
	select {
	case <-held:
		b.endPoint = point
	default: // it ran through, or waits before the point: it holds nowhere
		b.g.let()
		return false
	}
	if point == "n" { // the end wrote its end and cleared the session: it ended
		b.tails = append(b.tails, b.endDone)
		b.endDone = nil
		b.endedAs(nil)
		b.counting = true
	}
	return false
}

func (b *boundaryRun) release() (noop bool) {
	if b.counting {
		b.counting = false
		b.g.let()
		return false
	}
	if b.endDone == nil || b.endPoint == "" {
		return true
	}
	b.endPoint = ""
	b.g.let()
	return false
}

// deliver hands the loop the oldest pending item of kind, or the latest. A
// fact with no letter of its own (Dn) is delivered only when it is next in
// the stream.
func (b *boundaryRun) deliver(kind string, latest bool) bool {
	var pick *boundaryItem
	for i, it := range b.side.pending() {
		if kind == bItemOther && i > 0 {
			break
		}
		if it.kind != kind || (kind == bItemSettled && !it.failed) {
			continue
		}
		pick = &it
		if !latest {
			break
		}
	}
	if pick == nil {
		return false
	}
	results, ok := b.side.deliver(b.r.l, *pick)
	b.delivered = append(b.delivered, results...)
	return ok
}

// remove deletes the latest meeting whose end completed (X), or its lines
// (L; L1: those of its first segment only), and tells the loop.
func (b *boundaryRun) remove(lines, first bool) (noop bool) {
	if len(b.ended) == 0 {
		return true
	}
	id := b.ended[len(b.ended)-1]
	n := b.name(id)
	if _, x := b.rec.Deleted[n]; x {
		return true
	}
	if _, l := b.rec.Erased[n]; l && lines {
		return true
	}
	segs, err := b.db.GetSegments(id)
	if err != nil {
		b.t.Fatalf("read %s's lines: %v", n, err)
	}
	if first && len(segs) > 1 {
		segs = segs[:1]
	}
	var toks []string
	for i := range segs {
		toks = append(toks, bTokens(segs[i].Text)...)
	}
	step := b.now()
	for _, tok := range toks {
		if w := b.rec.Words[tok]; w != nil && w.Deleted < 0 {
			w.Deleted = step
		}
	}
	if !lines {
		if _, err := b.db.DeleteSession(id, b.dir); err != nil {
			b.t.Fatalf("delete %s: %v", n, err)
		}
		b.rec.Deleted[n] = step
		b.side.deleteSession(b.r.l, id)
		return false
	}
	// The store's erase of a line delete: the span, with no lower bound, up
	// to the last erased word's capture and questionHeardSlack, and the
	// heard and said rows in it (storage's eraseQuestionsHeardIn).
	last := 0.0
	for _, tok := range toks {
		last = max(last, b.capture[tok][1])
	}
	upper := boundaryCaptureBase.Add(boundarySeconds(last) + time.Second).UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
	tx, err := b.db.DB().Begin()
	if err != nil {
		b.t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES(?, ?, ?)`, id, "", upper); err != nil {
		b.t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM voice_record WHERE session_id = ? AND kind IN ('heard', 'said') AND heard_from <= ? AND heard_to >= ?`, id, upper, ""); err != nil {
		b.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.t.Fatal(err)
	}
	b.rec.Erased[n] = step
	b.side.deleteLines(b.r.l, b.db, id)
	return false
}

// openTalks are the loop's open conversations, oldest first.
func (b *boundaryRun) openTalks() []*fakeTalk {
	b.r.l.mu.Lock()
	defer b.r.l.mu.Unlock()
	var out []*fakeTalk
	for _, tk := range b.r.l.talks {
		if c, ok := tk.conv.(*fakeTalk); ok && !tk.closing {
			out = append(out, c)
		}
	}
	return out
}

// call has the newest open conversation send a call.
func (b *boundaryRun) call() (noop bool) {
	talks := b.openTalks()
	if len(talks) == 0 {
		return true
	}
	b.callOn(talks[len(talks)-1])
	return false
}

func (b *boundaryRun) callOn(c *fakeTalk) {
	b.calls++
	id := fmt.Sprintf("call-%d", b.calls)
	conv, ok := b.convIndex[c]
	if !ok {
		conv = -1
	}
	call := &bCall{ID: id, Sent: b.now(), Conv: conv, Ran: -1, Answered: -1}
	b.rec.Calls = append(b.rec.Calls, call)
	b.callTalk[id] = c
	call.Taken = c.send(TalkEvent{Kind: Call, HandedAt: b.r.clock.Now(), Call: tools.Call{ID: id, Name: "dispatch_read", Args: json.RawMessage(`{}`)}})
}

// answer has the oldest held tool run answer ok.
func (b *boundaryRun) answer() (noop bool) {
	for _, run := range b.r.tools.runsNow() {
		if !b.answered[run.ID] {
			b.answered[run.ID] = true
			b.r.tools.release(run.ID, tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
			return false
		}
	}
	return true
}

// reply delivers the agent's next reply (Y). With held (Yh) its record
// write waits in the gate until y, on a driver goroutine; noop if the
// delivery never reached that write.
func (b *boundaryRun) reply(held bool) (noop bool) {
	b.replies++
	k := b.replies
	h := &bHeld{Reply: fmt.Sprintf("REPLY-%d", k), Step: b.now(), Announced: -1, event: fmt.Sprintf("evt-%d", k)}
	b.rec.Held = append(b.rec.Held, h)
	msg := &envoy.Message{EventID: h.event, SourceSession: "agent", Text: h.Reply, IssuedAt: b.r.clock.Now()}
	if !held {
		h.delivered(b, b.r.l.Deliver(context.Background(), msg))
		return false
	}
	g := b.voiceRec
	g.mu.Lock()
	g.arm, g.entered, g.held = true, false, make(chan struct{})
	g.mu.Unlock()
	h.done = make(chan error, 1)
	go func() { h.done <- b.r.l.Deliver(context.Background(), msg) }()
	synctest.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.entered {
		g.arm = false
		close(g.held)
		g.held = nil
		return true
	}
	return false
}

// letReply releases the held reply write (y).
func (b *boundaryRun) letReply() (noop bool) {
	g := b.voiceRec
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held == nil {
		return true
	}
	close(g.held)
	g.held, g.arm = nil, false
	return false
}

// delivered notes how the delivery of h returned.
func (h *bHeld) delivered(b *boundaryRun, err error) {
	h.done = nil
	if err != nil {
		h.Err = err.Error()
		b.logf("the reply %s: %v", h.Reply, err)
	}
}

// holdSound holds the output's next Open until v (V).
func (b *boundaryRun) holdSound() (noop bool) {
	s := b.speaker
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hold != nil {
		return true
	}
	s.arm, s.hold, b.soundHeld = true, make(chan struct{}), true
	return false
}

// letSound releases it (v).
func (b *boundaryRun) letSound() (noop bool) {
	s := b.speaker
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hold == nil {
		return true
	}
	close(s.hold)
	s.arm, s.hold, b.soundHeld = false, nil, false
	return false
}

func (b *boundaryRun) holdOpen() (noop bool) {
	v := b.r.voice
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.openGate != nil {
		return true
	}
	v.openGate = make(chan struct{})
	b.openHeld = v.openGate
	return false
}

func (b *boundaryRun) letOpen() (noop bool) {
	if b.openHeld == nil {
		return true
	}
	v := b.r.voice
	v.mu.Lock()
	close(b.openHeld)
	if v.openGate == b.openHeld {
		v.openGate = nil
	}
	v.mu.Unlock()
	b.openHeld = nil
	return false
}

func (b *boundaryRun) pause() (noop bool) {
	if b.paused {
		return true
	}
	b.m.PauseCapture()
	b.closings++
	b.paused = true
	b.r.l.GateClosed(b.closings)
	return false
}

func (b *boundaryRun) resume() (noop bool) {
	if !b.paused {
		return true
	}
	b.m.ResumeCapture()
	b.paused = false
	return false
}

// logf notes what the driver itself saw in the record's journal.
func (b *boundaryRun) logf(format string, args ...any) {
	line := "driver: " + fmt.Sprintf(format, args...)
	b.rec.Journal = append(b.rec.Journal, bLine{Step: b.now(), Tokens: len(bTokens(line)) > 0, Text: line})
}

// prelude: 2 s of audio, then the final "Opening W1 W2." (with the flag
// wake1, "Wispr, W1 W2."), which starts A; A's start reaches the loop, and
// the result too unless the flag late1 leaves it in flight. Every later
// session start waits for N.
func (b *boundaryRun) prelude() {
	b.begin("prelude")
	if b.sc.flag("min3") {
		b.m.SetMinSessionSegments(3)
	}
	b.captureAudio(2 * time.Second)
	u := &bUtter{wakeIdx: -1}
	first := "Opening"
	if b.sc.flag("wake1") {
		first, u.wake = "Wispr,", true
	}
	u.toks = []bTok{{first, 0.5, 0.7}, b.word(0.9, 1.1), b.word(1.3, 1.5)}
	if u.wake {
		u.wakeIdx = 0
		b.rec.Wakes = append(b.rec.Wakes, &bWake{Token: u.toks[1].text, Start: u.toks[0].start, Said: 0})
	}
	b.utter = u
	b.take("F")
	b.settle()
	b.collect()
	if b.sc.flag("gap2") {
		b.captureAudio(2 * time.Second)
	}
	b.deliver(bItemStarted, true)
	if !b.sc.flag("late1") {
		b.deliver(bItemResult, false)
	}
	b.g.mu.Lock()
	b.g.holdStarts = true
	b.g.mu.Unlock()
	b.done(false)
}

// epilogue ends the script, so that every word is stored or never will be,
// and every live exchange's heard text is read through a call.
func (b *boundaryRun) epilogue() {
	b.begin("e1")
	b.letReply() // before anything waits: a held reply write holds heldMu
	b.resume()
	b.letOpen()
	b.letSound()
	b.done(false)

	b.begin("e2")
	for range 6 {
		switch {
		case b.counting || b.endDone != nil && b.endPoint != "":
			b.release()
		case b.g.startsHeld() > 0:
			b.g.letStart(nil)
		default:
			continue
		}
		b.settle()
		b.collect()
	}
	b.done(false)

	b.begin("e3")
	if b.utter != nil && b.utter.words() > 0 {
		b.take("F")
		b.settle()
		b.collect()
	}
	b.utter = nil
	b.wait(func() error { return b.m.UtteranceEnd(nil) })
	b.settle()
	b.collect()
	for i := 0; i < 4 && b.g.startsHeld() > 0; i++ {
		b.g.letStart(nil)
		b.settle()
		b.collect()
	}
	b.done(false)

	b.begin("e4")
	for range 256 {
		items := b.side.pending()
		if len(items) == 0 {
			break
		}
		pick := items[0]
		if b.side.name() == "main" {
			if i := slices.IndexFunc(items, func(it boundaryItem) bool { return it.kind == bItemResult }); i >= 0 {
				pick = items[i]
			}
		}
		results, ok := b.side.deliver(b.r.l, pick)
		b.delivered = append(b.delivered, results...)
		b.settle()
		if !ok {
			break // the head waits at a result the manager has not filled
		}
	}
	b.done(false)

	b.begin("e5")
	for !b.answer() {
		b.settle()
	}
	for _, c := range b.openTalks() {
		b.snapshot() // so the conversation has its number
		b.callOn(c)
		b.settle()
		for !b.answer() {
			b.settle()
		}
	}
	b.done(false)

	b.begin("e6")
	b.r.clock.Advance(ExchangeQuietWait + 100*time.Millisecond)
	b.settle()
	b.r.clock.Advance(ExchangeQuietWait + 100*time.Millisecond)
	b.settle()
	drainRecord(b.t, b.r)
	b.done(false)

	b.begin("e7")
	b.done(false)
}

// snapshot reads what the step made: the store's lines and rows, the tool
// runs, the conversations and what they were told, the exchanges, the
// timing and log lines, and the held replies.
func (b *boundaryRun) snapshot() {
	b.noteCalls()
	step := b.now()
	l := b.r.l
	created := b.g.createdNow()
	b.rec.Sessions = b.rec.Sessions[:0]
	for i := range created {
		b.rec.Sessions = append(b.rec.Sessions, bSessionName(i))
	}
	b.g.mu.Lock()
	discarded := maps.Clone(b.g.discarded)
	lost := slices.Clone(b.g.lost)
	b.g.mu.Unlock()
	for _, lw := range lost {
		for _, tok := range bTokens(lw.text) {
			if w := b.rec.Words[tok]; w != nil && w.Lost == 0 {
				w.Lost, w.LostIn = lw.step, b.name(lw.id)
			}
		}
	}
	for _, id := range created {
		n := b.name(id)
		if _, gone := b.rec.Deleted[n]; gone {
			continue
		}
		segs, err := b.db.GetSegments(id)
		if err != nil {
			b.t.Fatalf("read %s's lines: %v", n, err)
		}
		for i := range segs {
			for _, tok := range bTokens(segs[i].Text) {
				if w := b.rec.Words[tok]; w != nil {
					b.stored[tok] = id
					if w.Stored < 0 {
						w.Stored = step
					}
				}
			}
		}
		if at, ok := discarded[id]; ok { // a short meeting discarded at its end is deleted
			b.rec.Deleted[n] = at
			for tok, s := range b.stored {
				if w := b.rec.Words[tok]; s == id && w.Deleted < 0 {
					w.Deleted = at
				}
			}
		}
		items, err := b.db.VoiceItems(id)
		if err != nil {
			b.t.Fatalf("read %s's voice record: %v", n, err)
		}
		seen := map[string]bool{}
		for i := range items {
			it := &items[i]
			key := fmt.Sprintf("%s/%d", id, it.ID)
			seen[key] = true
			row := b.rows[key]
			if row == nil {
				row = &bRow{Session: n, Kind: it.Kind, Seen: step, Gone: -1, key: key, sid: id, exN: it.Exchange}
				b.rows[key] = row
				b.rec.Rows = append(b.rec.Rows, row)
			}
			row.Status, row.Held, row.Tokens = it.Status, it.Held, bTokens(it.Text)
		}
		for _, row := range b.rec.Rows {
			if row.Session == n && row.Gone < 0 && !seen[row.key] {
				row.Gone = step
			}
		}
	}

	runs := b.r.tools.runsNow()
	for _, run := range runs[b.seenRuns:] {
		for _, c := range b.rec.Calls {
			if c.ID == run.ID && c.Ran < 0 {
				c.Ran, c.RunSession, c.Heard = step, b.name(run.SessionID), bTokens(run.Heard)
				if c.Conv >= 0 {
					conv := b.rec.Convs[c.Conv]
					if !slices.Contains(conv.RunSessions, c.RunSession) {
						conv.RunSessions = append(conv.RunSessions, c.RunSession)
					}
				}
			}
		}
	}
	b.seenRuns = len(runs)

	b.r.voice.mu.Lock()
	talks := slices.Clone(b.r.voice.talks)
	b.r.voice.mu.Unlock()
	for _, c := range talks {
		conv := b.convs[c]
		if conv == nil {
			conv = &bConv{Opened: step, Seed: []string{}, SeedHeld: []string{}, Told: []bAt{}}
			if s := c.start; s != nil {
				conv.StartSession = b.name(s.SessionID)
				for _, x := range s.Seed.Recent {
					conv.Seed = append(conv.Seed, bTokens(x.Text)...)
				}
				for _, x := range s.Seed.Turns {
					conv.Seed = append(conv.Seed, bTokens(x.Text)...)
				}
				for _, h := range s.Seed.Held {
					conv.SeedHeld = append(conv.SeedHeld, bTokens(h.Text)...)
				}
			}
			b.convs[c] = conv
			b.convIndex[c] = len(b.rec.Convs)
			b.rec.Convs = append(b.rec.Convs, conv)
		}
		ctxs := c.contextsNow()
		for _, text := range ctxs[conv.contexts:] {
			conv.Told = append(conv.Told, bAt{Step: step, Tokens: bTokens(text)})
		}
		conv.contexts = len(ctxs)
		answers := c.answersNow()
		for _, a := range answers[conv.answers:] {
			for _, call := range b.rec.Calls {
				if call.ID == a.callID && call.Answered < 0 {
					call.Answered, call.Status = step, string(a.result.Status)
					if a.result.Status != tools.StatusOK {
						call.Reason = a.result.Output
					}
				}
			}
		}
		conv.answers = len(answers)
	}

	l.mu.Lock()
	var exs []*loopExchange
	holder := map[*loopExchange]int{}
	for _, tk := range slices.Concat(l.talks, l.unstarted) {
		if c, ok := tk.conv.(*fakeTalk); ok && b.convs[c] != nil {
			if es, ok := b.side.(bTalkEpochSide); ok && b.talkOf[c] == nil {
				b.convs[c].Epoch = es.talkEpoch(tk)
			}
			b.talkOf[c] = tk
			for _, ex := range tk.exchanges {
				holder[ex] = slices.Index(b.rec.Convs, b.convs[c])
			}
		}
		exs = append(exs, tk.exchanges...)
	}
	// Every talk seen, closed ones too: its owner resolves over the facts
	// the loop has now, so a talk that closed undecided shows the meeting its
	// words went to once that is decided.
	for c, tk := range b.talkOf {
		m, d := b.side.meetingOfTalk(l, tk)
		b.convs[c].Meeting, b.convs[c].Decided, b.convs[c].Unseen = b.name(m), d, false
	}
	if l.ex != nil && !slices.Contains(exs, l.ex) {
		exs = append(exs, l.ex)
	}
	if c := b.side.counts(); c != nil {
		c.markEnded(exs)
	}
	for _, ex := range exs {
		bx := b.exs[ex]
		if bx == nil {
			bx = &bExchange{Opened: step, Conv: -1, Lived: []bMeetingAt{}, Heard: []bAt{}}
			bx.openedAs.decided, bx.openedAs.epoch = b.side.exchangeOwner(ex)
			b.exs[ex] = bx
			b.exIndex[ex] = len(b.rec.Exchanges)
			b.rec.Exchanges = append(b.rec.Exchanges, bx)
		}
		if i, ok := holder[ex]; ok {
			bx.Conv = i
		}
		m, d := b.side.meetingOf(l, ex)
		at := bMeetingAt{Step: step, Meeting: b.name(m), Decided: d}
		if n := len(bx.Lived); n == 0 || bx.Lived[n-1].Meeting != at.Meeting || bx.Lived[n-1].Decided != at.Decided {
			bx.Lived = append(bx.Lived, at)
		}
		heard, _, _ := ex.heardText()
		b.exHeard[ex] = bTokens(heard)
		var fresh []string
		for _, tok := range bTokens(heard) {
			if !slices.ContainsFunc(bx.Heard, func(h bAt) bool { return slices.Contains(h.Tokens, tok) }) && !slices.Contains(fresh, tok) {
				fresh = append(fresh, tok)
			}
		}
		if len(fresh) > 0 {
			bx.Heard = append(bx.Heard, bAt{Step: step, Tokens: fresh})
		}
	}
	open := l.ex
	for s := range l.sounds {
		if _, ok := b.playing[s]; !ok {
			b.playing[s] = b.name(s.sessionID)
			b.plays = append(b.plays, bSound{Step: step, Event: "output_play", Session: b.playing[s]})
		}
	}
	sounds := b.plays
	b.plays = nil
	for s, meeting := range b.playing {
		if _, ok := l.sounds[s]; ok {
			continue
		}
		delete(b.playing, s)
		if b.soundHeld { // it could not have played: it was cut
			sounds = append(sounds, bSound{Step: step, Event: "output_cut", Session: meeting, Letter: b.rec.Steps[step].Letter})
		}
	}
	l.mu.Unlock()

	lines := b.r.timingLines()
	for _, ln := range lines[b.seenLines:] {
		if strings.Contains(ln.event, "chime") || ln.event == "error_sound" || ln.event == "wake_heard" {
			sounds = append(sounds, bSound{Step: step, Event: ln.event, Session: b.name(ln.sessionID)})
		}
	}
	b.seenLines = len(lines)
	slices.SortFunc(sounds, func(x, y bSound) int { return strings.Compare(x.Event+" "+x.Session, y.Event+" "+y.Session) })
	b.rec.Sounds = append(b.rec.Sounds, sounds...)
	// A conversation opened in this step whose talk no snapshot saw.
	for c, conv := range b.convs {
		if conv.Opened == step && b.talkOf[c] == nil {
			bMarkUnseen(conv)
		}
	}
	logs := b.r.logsNow()
	var journal []bLine
	for _, line := range logs[b.seenLogs:] {
		for i, id := range created {
			line = strings.ReplaceAll(line, id, bSessionName(i))
		}
		journal = append(journal, bLine{Step: step, Tokens: len(bTokens(line)) > 0, Text: line})
	}
	b.seenLogs = len(logs)
	slices.SortFunc(journal, func(x, y bLine) int { return strings.Compare(x.Text, y.Text) })
	b.rec.Journal = append(b.rec.Journal, journal...)

	for _, h := range b.rec.Held {
		if h.done != nil {
			select {
			case err := <-h.done:
				h.delivered(b, err)
			default:
			}
		}
		item, found, err := b.db.VoiceReplyByEvent(h.event)
		if err == nil && found {
			h.Session, h.StillHeld = b.name(item.SessionID), item.Held
			if item.AnnouncedAt != nil && h.Announced < 0 {
				h.Announced = step
			}
		}
	}

	for _, it := range b.delivered {
		b.results = append(b.results, it) // every result: it places and decides its tokens
		if !strings.Contains(it.text, "Wispr") {
			continue
		}
		toks := bTokens(it.text)
		for _, w := range b.rec.Wakes {
			if !slices.Contains(toks, w.Token) {
				continue
			}
			seen := bWakeSeen{Step: step, Exchange: -1}
			if ex := b.wakeExchange(exs, open, w.Token, step); ex != nil {
				seen.Heard, seen.Exchange = true, b.exIndex[ex]
			} else if open != nil {
				seen.Exchange = b.exIndex[open]
			}
			if c := b.side.counts(); c != nil {
				c.mu.Lock()
				seen.At = c.of[it.n]
				c.mu.Unlock()
			}
			seen.Chime = slices.ContainsFunc(sounds, func(s bSound) bool { return s.Event != "error_sound" && !strings.HasPrefix(s.Event, "output_") })
			w.Deliveries = append(w.Deliveries, seen)
		}
	}
	b.delivered = b.delivered[:0]
	b.prevOpen = open
}

// wakeExchange is the exchange that heard the wake tok delivered in this
// step: one open at some time in the step whose heard text holds it — the
// open one after the step, or one a talk holds that was open when the step
// began or opened in it (it may have ended in the step). nil if none.
func (b *boundaryRun) wakeExchange(exs []*loopExchange, open *loopExchange, tok string, step int) *loopExchange {
	holds := func(ex *loopExchange) bool { return slices.Contains(b.exHeard[ex], tok) }
	if open != nil && holds(open) {
		return open
	}
	for _, ex := range exs {
		if bx := b.exs[ex]; bx != nil && (bx.Opened == step || ex == b.prevOpen) && holds(ex) {
			return ex
		}
	}
	return nil
}

// finish names each word's meeting, the session that stored it last, and
// the owner the manager gave each taken token, resolved over every fact the
// loop got (head).
func (b *boundaryRun) finish() {
	for tok, w := range b.rec.Words {
		w.Meeting = b.name(b.stored[tok])
		w.InterimOnly = w.interim && !w.final && w.Stored < 0
	}
	created := b.g.createdNow()
	for _, it := range b.results {
		placed, step := b.side.placed(b.r.l, it)
		decided, epochs := b.side.owners(it)
		final := it.tr != nil && it.tr.IsFinal
		for i, tok := range bTokens(it.text) {
			if i < len(placed) && i < len(decided) {
				pl := bPlaced{Token: tok, Step: step, Final: final, Decided: decided[i], Meeting: bPlacementName(created, placed[i])}
				if !pl.Decided {
					pl.Epoch = epochs[i]
				}
				b.rec.Placed = append(b.rec.Placed, pl)
			}
		}
	}
	b.rec.Takes = nil
	if ts, ok := b.side.(bTakesSide); ok {
		for _, tk := range ts.takes() {
			tk.Session = b.name(tk.Session)
			b.rec.Takes = append(b.rec.Takes, tk)
		}
	}
	b.countsAt()
}

// countsAt gives the record the head's delivery counts: when each fact the
// judge needs reached the loop, when each seed was read and each row
// written. Main keeps none.
func (b *boundaryRun) countsAt() {
	c := b.side.counts()
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	decidedBy := func(decided bool, epoch uint64, own int) int {
		if decided {
			return own
		}
		if at, ok := c.decides[epoch]; ok {
			return at
		}
		return -1
	}
	for _, w := range b.rec.Words {
		w.DecidedAt = -1
	}
	for _, it := range b.results { // the last result of a token places it
		decided, epochs := b.side.owners(it)
		for i, tok := range bTokens(it.text) {
			if w := b.rec.Words[tok]; w != nil && i < len(decided) {
				w.DecidedAt = decidedBy(decided[i], epochs[i], c.of[it.n])
			}
		}
	}
	created := b.g.createdNow()
	for _, w := range b.rec.Words {
		if w.Lost > 0 {
			w.LostAt = -1
			for i, id := range created {
				if bSessionName(i) == w.LostIn && len(c.lost[id]) > 0 {
					w.LostAt = c.lost[id][0]
				}
			}
		}
	}
	for i, ex := range b.rec.Exchanges {
		opened := 0
		for _, w := range b.rec.Wakes {
			for _, d := range w.Deliveries {
				if d.Exchange == i && opened == 0 {
					opened = d.At
				}
			}
		}
		ex.DecidedAt = decidedBy(ex.openedAs.decided && opened > 0, ex.openedAs.epoch, opened)
	}
	for ex, bx := range b.exs {
		bx.EndedAt = -1
		if at, ok := c.endedAt[ex]; ok {
			bx.EndedAt = at
		}
	}
	for _, call := range b.rec.Calls {
		call.RanAt, call.DoneAt = -1, -1
		if at, ok := c.ranAt[call.ID]; ok {
			call.RanAt = at
		}
		if at, ok := c.doneAt[call.ID]; ok {
			call.DoneAt = at
		}
	}
	b.rec.Facts = nil
	for _, f := range c.facts {
		f.Session, f.Step = b.name(f.Session), -1
		for i, st := range b.rec.Steps {
			if st.Count >= f.N {
				f.Step = i
				break
			}
		}
		b.rec.Facts = append(b.rec.Facts, f)
	}
	for i, conv := range b.rec.Convs {
		conv.ReadAt = -1
		if i < len(c.opens) {
			conv.ReadAt = c.opens[i]
		}
	}
	for t, conv := range b.convs {
		conv.ClosedAt = -1
		if at, ok := c.closedAt[t]; ok {
			conv.ClosedAt = at
		}
		if e, ok := c.talkEpoch[t]; ok && conv.Unseen && conv.Epoch == 0 {
			conv.Epoch = e // no snapshot saw the talk: its epoch when an item first found it open
		}
	}
	b.voiceRec.mu.Lock()
	for _, row := range b.rec.Rows {
		row.WrittenAt = -1
		if at, ok := b.voiceRec.wrote[row.key]; ok {
			row.WrittenAt = at
		}
	}
	b.voiceRec.mu.Unlock()
	// Each delivery row's exchange: the loop writes a row with its
	// exchange's session and number (rowLocked).
	type exKey struct {
		sid string
		n   int
	}
	byKey := map[exKey]int{}
	b.r.l.mu.Lock()
	for ex, i := range b.exIndex {
		if ex.sessionID != "" {
			byKey[exKey{ex.sessionID, ex.n}] = i
		}
	}
	b.r.l.mu.Unlock()
	for _, row := range b.rec.Rows {
		if row.Kind != "heard" && row.Kind != "said" {
			continue
		}
		if i, ok := byKey[exKey{row.sid, row.exN}]; ok {
			ended := b.rec.Exchanges[i].EndedAt
			row.Exchange, row.ExchangeEndedAt = &i, &ended
		}
	}
}

// --- the fixed rows ---

// boundaryRow is a fixed row: its script after the prelude, its
// flags, and the one voice mode it runs in ("" both).
type boundaryRow struct {
	name, letters string
	flags         []string
	mode          string
}

// boundaryRows are the fixed rows: each is an order that went wrong at some
// commit, kept so that every side is judged on it.
// A is current after the prelude and stores W1 W2, so a row's first token is
// W3.
var boundaryRows = []boundaryRow{
	{name: "save-window-word-seeds-next", letters: "W F Dr Esk S F Dr C R De N Ds W F Dr A"},
	{name: "next-interim-not-in-old-row", letters: "W F Dr Ewk R S I Dr De F N Dr Ds"},
	{name: "deleted-word-not-in-next-seed", letters: "S F Ewk R De X Dr W F N Dr Ds C A"},
	{name: "erased-word-not-in-next-seed", letters: "S F Ewk R De L Dr W F N Dr Ds C A"},
	{name: "erased-wake-not-heard-in-next", letters: "W F Ewk R De L Dr S F N Ds C A"},
	{name: "next-interim-and-final-not-in-old", letters: "W F Dr Ewk R S I Dr f Dr C De U N Ds A"},
	{name: "failed-end-word-of-deleted-not-in-next", letters: "Esx S F Dr R Df Esk R De X W F N Dr Ds C A"},
	{name: "deleted-late-first-words-not-in-next", letters: "Ewk R De X Dr W F N Dr Ds C A", flags: []string{"late1", "wake1"}},
	{name: "deleted-next-meeting-wake-not-kept", letters: "Esk R W F N Ds Esk R De X Dr C"},
	{name: "save-window-wake-joins-exchange", letters: "W F Dr Esk W F Dr C A R De N Ds"},
	{name: "save-window-call-runs-at-once", letters: "Esk W F Dr C A R De N Ds"},
	{name: "old-line-delete-spares-next-call", letters: "W F Dr Ewk R De S F N Dr Ds W F Dr C L A"},
	{name: "quick-second-wake-in-save-window-heard", letters: "W F Dr Esk W F Dr C A R De N Ds"},
	{name: "undecided-exchange-hears-next-words", letters: "Ewk R W F N Dr Ds S F Dr C A"},
	{name: "moved-wake-in-save-window-answered", letters: "Esk W I Dr M Dr C A R De N Ds"},
	{name: "wake-across-end-answered-once", letters: "W I Dr Esk + F Dr C A R De N Ds"},
	{name: "failed-save-call-hears-window", letters: "Esx W F Dr S F Dr R Df C A"},
	{name: "failed-save-interim-wake-one-exchange", letters: "Esx W I Dr R Df F Dr C A"},
	{name: "failed-save-call-not-timed-out", letters: "Esx W F Dr C R Df T A"},
	{name: "failed-save-bare-wake-hears-question", letters: "Esx w I Dr R Df + I Dr + F Dr C A"},
	{name: "refused-write-wake-opens", letters: "W Ewx F R Df U Dr C A"},
	{name: "failed-save-call-hears-kept-word", letters: "W F Dr Esx S F Dr R Df C A"},
	{name: "failed-save-seed-holds-earlier-word", letters: "S F Dr Esx W F Dr R Df C A"},
	{name: "held-reply-told-at-save-window-wake", letters: "Y Esk W F Dr R De N Ds"},
	{name: "held-reply-told-despite-held-open", letters: "Y Esk W F O Dr R De o"},
	{name: "stopped-meeting-wake-stays-in-own", letters: "W F Ewk R De Dr S F N Ds C A"},
	{name: "deleted-meeting-wake-refused", letters: "W F Ewk R X Dr S F N Ds C A"},
	{name: "erased-wake-refused", letters: "W F Ewk R L Dr S F N Ds C A"},
	{name: "undecided-wake-erased-call-refused", letters: "Esx W F Dr C R Esk R L Df De A"},
	{name: "refused-write-retry-words-stay-in-old", letters: "Ewx R Df W I Dr + I Dr Ewk F Dr R De N Ds"},
	{name: "failed-save-window-word-stays-in-old", letters: "Esx S R Df Esk f R De N Ds"},
	{name: "failed-save-late-word-stays-in-old", letters: "Esx R S Df Esk f R De N Ds"},
	{name: "refused-write-late-word-stays-in-old", letters: "Ewx R S Df Ewk f R De N Ds"},
	{name: "failed-save-window-word-flushed-to-old", letters: "Esx S f R Df Esk R De N Ds"},
	{name: "failed-save-late-word-flushed-to-old", letters: "Esx R Df S f Esk R De N Ds"},
	{name: "refused-write-late-word-flushed-to-old", letters: "Ewx R Df S f Ewk R De N Ds"},
	{name: "failed-save-window-wake-stays-in-old", letters: "Esx W R Df Esk f Dr C R A De N Ds"},
	{name: "failed-save-late-wake-stays-in-old", letters: "Esx R W Df Esk f Dr C R A De N Ds"},
	{name: "refused-write-late-wake-stays-in-old", letters: "Ewx R W Df Ewk f Dr C R A De N Ds"},
	{name: "pause1", letters: "Esk W F Dr P R De Z N Ds C A"},
	{name: "pause2", letters: "Esk W F Dr P Z R De N Ds C A"},
	{name: "word-after-resume-in-end-goes-to-next", letters: "Esk S f P Z S F R De N Ds C A"},
	{name: "failed-start-while-paused-gives-word-to-old", letters: "S F S F Enk S F S f P Nx R Z C A", flags: []string{"min3"}},
	{name: "paused-claim-drops-take", letters: "Esk R De S f P U Z S F N Ds C A"},
	{name: "failed-start-drops-take", letters: "Esk S F R S F Nx N Ds C A"},
	{name: "kept-talk-wake-after-end-never-silent", letters: "W F Dr C A Q W F Dr C Esk R De A", mode: "keeps"},
	{name: "second-wake-told-held-result", letters: "Esk W F Dr C Q A W F Dr R De N Ds"},
	{name: "heard-row-at-end-without-window-word", letters: "W I Dr Esk + f Dr C A R De T"},
	{name: "short", letters: "W F Dr C Esk R De A", flags: []string{"min3"}},
	{name: "resume-gives-buffer-to-current", letters: "P S f Z Esk R De N Ds"},
	{name: "other-line-delete-spares-wake", letters: "W F Ewk R L1 Dr C A De", flags: []string{"gap2"}},
	{name: "other-line-delete-spares-call", letters: "W F Dr C Ewk R L1 A De", flags: []string{"gap2"}},
	{name: "erased-seed-talk-takes-no-exchange", letters: "W F Dr C A Q W F Ewk R L1 Dr C A De", flags: []string{"gap2"}, mode: "keeps"},
	{name: "call-waits-for-start", letters: "Esk R De W I Dr C F N Dr Ds A"},
	{name: "first-wake-binds", letters: "C A", flags: []string{"wake1"}},
	{name: "answer-written-in-start-behind-result", letters: "Ewk R W f Dr C Q U N T Ds A"},
	{name: "window-word-waits-for-its-start", letters: "Esk R S F N Dr Ds Esk S F Dr W F Dr R N Ds C A W F Dr Esk R De X W F N Dr Ds C A"},
	{name: "window-word-waits-for-its-start-old-end", letters: "Esk R S F N Dr Ds Esk S F Dr W De F Dr R N Ds C A W F Dr Esk R De X W F N Dr Ds C A"},
	{name: "window-word-waits-for-its-start-old-delete", letters: "Esk R S F N Dr Ds Esk S F Dr W X F Dr R N Ds C A W F Dr Esk R De X W F N Dr Ds C A"},
	{name: "lost1", letters: "K S F Dr W F Dr C A"},
	{name: "lost1f", letters: "S F Dr S + + F Dr S F Dr K S F Dr S F Dr S + + F Dr S F Dr W F Dr C A"},
	{name: "lost1c", letters: "K W F Dr C Dn A"},
	{name: "lost2", letters: "Esx S f Dr K R Df W F Dr C A"},
	{name: "lost2f", letters: "S F Dr S + + F Dr S F Dr Esx S f Dr K R Df S F Dr S + + F Dr S F Dr W F Dr C A"},
	{name: "lost3", letters: "Esk R De K S F N Dr Ds W F Dr C A"},
	{name: "lost3f", letters: "Esk R De K S F N Dr Ds S F Dr S + + F Dr S F Dr W F Dr C A"},
	{name: "paused-exchange-ends-before-next-wake", letters: "Enk W f Dr P U Z W F N Dr Ds R C A"},
	{name: "paused-final-comes-back-withdrawn", letters: "Enk W I Dr P F Dr Z R C A"},
	{name: "next-words-join-no-ended-exchange", letters: "Esk W F Dr S F Dr R N Ds S F Dr C A"},
	{name: "paused-exchange-call-refused-unbound", letters: "Enk W f Dr C P U Z S F N Dr Ds A R"},
	{name: "paused-exchange-word-in-no-row", letters: "Enk W f Dr P U Z S F N Dr Ds Q"},
	{name: "next-start-word-opens-new-exchange", letters: "Enk W f Dr P U Z S F N Dr Ds W F Dr C A"},
	{name: "start-decides-undecided-epochs", letters: "Esk S F R W I Dr F N Dr Ds S F Dr C A"},
	{name: "failed-save-open-exchange-kept-word", letters: "W I Dr F Dr Esx S F Dr R Df C A"},
	{name: "refused-write-open-exchange-kept-word", letters: "W I Dr F Dr Ewx S F Dr R Df C A"},
	{name: "ended-open-exchange-kept-word", letters: "W I Dr F Dr Esk S F Dr R De N Ds C A"},
	// Events of one meeting that must not touch another: a delete before its
	// start reaches the loop, another meeting's end or delete during a
	// delivery, and during a sound.
	{name: "call-refused-when-deleted-before-start-known", letters: "Esk R De W I Dr C F N Esk R X Ds Dr De A"},
	{name: "other-delete-spares-delivery", letters: "Esk S F R N Ds Yh X y"},
	{name: "other-end-spares-delivery", letters: "Esk S F R N Ds Yh De y"},
	{name: "other-delete-spares-sound", letters: "V Y Esk S F R N Ds Y X v"},
	{name: "other-end-spares-sound", letters: "V Y Esk S F R N Ds Y De v"},
}

// boundaryResettleRows are the late-resettle family: a failed end, a retried
// end and the next start, with the failed end's settle (Df), the end (De)
// and the start (Ds) each delivered at every place after the manager made
// it, in the stream's order (Df before De before Ds). A place after the
// last letter leaves the delivery to the epilogue.
func boundaryResettleRows() []boundaryRow {
	base := strings.Fields("W F Dr C Esx S F Dr R Esk R S F N A")
	// The letter after which each fact exists: the failed end's release, the
	// retried end's release, and N.
	const failed, ended, started = 8, 10, 13
	var rows []boundaryRow
	for f := failed; f < len(base); f++ {
		for e := max(f, ended); e < len(base); e++ {
			for s := max(e, started); s < len(base); s++ {
				var letters []string
				for i, l := range base {
					letters = append(letters, l)
					if i == f {
						letters = append(letters, "Df")
					}
					if i == e {
						letters = append(letters, "De")
					}
					if i == s {
						letters = append(letters, "Ds")
					}
				}
				rows = append(rows, boundaryRow{name: fmt.Sprintf("lr-f%d-e%d-s%d", f, e, s), letters: strings.Join(letters, " ")})
			}
		}
	}
	return rows
}

// --- the scripts of a run ---

// boundarySet is what a run runs, and what it counted.
type boundarySet struct {
	scripts   []*boundaryScript
	generated int
	counts    map[string]int // per profile, and "union"
	unknown   []string
}

func boundaryScripts(env *boundaryEnv) *boundarySet {
	set := &boundarySet{counts: map[string]int{}}
	seen := map[string]bool{}
	add := func(sc *boundaryScript) {
		set.generated++
		if boundaryShardOf(sc.key, env.shard[1]) == env.shard[0] {
			set.scripts = append(set.scripts, sc)
		}
	}
	want := boundaryWantCounts[env.bound]
	for _, p := range env.profiles {
		keys := boundaryEnumerate(p, env.bound)
		set.counts[p] = len(keys)
		if w, ok := want[p]; ok && w != len(keys) {
			set.unknown = append(set.unknown, fmt.Sprintf("the generator gives %d scripts of profile %s at bound %d, the model %d", len(keys), p, env.bound, w))
		}
		for _, key := range keys {
			if seen[key] {
				continue
			}
			seen[key] = true
			if env.sample > 1 && !boundarySampled(key, env.sample) {
				continue
			}
			add(&boundaryScript{key: key, letters: strings.Fields(key), profile: p, keeps: boundaryKeeps(key)})
		}
	}
	set.counts["union"] = len(seen)
	if w := want["union"]; w > 0 && len(env.profiles) == len(boundaryProfiles) && w != len(seen) {
		set.unknown = append(set.unknown, fmt.Sprintf("the generator gives %d distinct scripts at bound %d, the model %d", len(seen), env.bound, w))
	}
	for s := env.seeds[0]; s < env.seeds[0]+env.seeds[1]; s++ {
		letters, flags := boundaryRandomLetters(s)
		key := boundaryKey(letters, flags)
		add(&boundaryScript{key: key, letters: letters, flags: flags, seed: s, keeps: boundaryKeeps(key)})
	}
	if env.rows {
		for _, row := range slices.Concat(boundaryRows, boundaryResettleRows()) {
			for _, keeps := range []bool{false, true} {
				mode := map[bool]string{false: "opens", true: "keeps"}[keeps]
				if row.mode != "" && row.mode != mode {
					continue
				}
				add(&boundaryScript{key: "row " + row.name + " " + mode, letters: strings.Fields(row.letters), flags: row.flags, row: row.name, keeps: keeps})
			}
		}
	}
	return set
}

// --- the oracles ---

// bThing is a stored or sent thing whose tokens I-own judges: a seed, what
// a conversation was told, a call's heard text, a voice record row.
type bThing struct {
	what     string
	meeting  string
	made     int
	tokens   []string
	call     *bCall
	declared bool   // the meeting is the side's own claim: the run shows none
	conflict string // the run shows a meeting the side does not declare
	unjudged bool   // a conversation no snapshot saw, undecided at its open: no meeting to judge
	at       int    // the delivery count when it was made (a seed's read, a row's write; head), 0 unknown
	conv     int    // a seed's conversation; -1 other things
}

// bVerdict is one script's judgement.
type bVerdict struct {
	own map[string][2]int // per class: checked, failed
	// uses counts the tokens each of I-own's call classes passed
	// (bWindowClass).
	uses  map[string]int
	floor map[string]*bFloorCount // per kind and class
	final map[string][2]int       // per class: checked, failed
	fails []string
	// floorFails and finalFails are I-floor's silent items and I-final's
	// failures, kept apart from fails, which are I-own's.
	floorFails, finalFails []string
	// exempt counts main's items that each narrowing rule took out of the
	// owed-and-met comparison (Limits).
	exempt map[string]int
	// unknown holds the items the judge cannot decide: the record lacks
	// a word, an owner, an opener or an exchange's history that the rule
	// needs. Each makes the run's result UNKNOWN, never a pass.
	unknown []string
	// delays are the decision-step question items: main's step and the
	// head's delivery (bDelay).
	delays []bDelay
	// notes say how an item a rule took out was met (the late delivery of
	// a seed word), for the record's reader.
	notes []string
}

// bDelay is one decision-step question item: main's call heard the word at
// mainStep; the head's call heard it at headStep (-1 never, by the
// deadline), steps and countS later (countS on the head's capture count;
// known is false where a step has no count recorded).
type bDelay struct {
	item               string
	mainStep, headStep int
	steps              int
	countS             float64
	known              bool
}

// unknownOf records an item the judge cannot decide.
func (v *bVerdict) unknownOf(format string, args ...any) {
	v.unknown = append(v.unknown, fmt.Sprintf(format, args...))
}

// exemptOf counts one item that the rule name exempted: an item main's
// record owes, or for an I-own rule a token of a head thing.
func (v *bVerdict) exemptOf(name string) {
	if v.exempt == nil {
		v.exempt = map[string]int{}
	}
	v.exempt[name]++
}

// bClassUses counts the call heard tokens of r in each of I-own's call
// classes (bWindowClass; one class per token), whichever invariant needs
// it: a token its meeting stores needs the class only in I-final. A token
// I-own fails is not counted.
func bClassUses(r *boundaryRecord) map[string]int {
	uses := map[string]int{}
	for _, c := range r.Calls {
		if c.Ran < 0 {
			continue
		}
		th := bCallThing(c)
		for _, tok := range c.Heard {
			if class := bWindowClass(r, tok, th.meeting, th.made, c); class != "" && !bOwnToken(r, th, tok).failed {
				uses[class]++
			}
		}
	}
	return uses
}

// bFloorCount counts I-floor items of one kind and class.
type bFloorCount struct {
	owed, met, audible, silent, ownerDiffers, deleted, seedDiff int
	lostBeforeFact                                              int // of met: the word's Lost fact came after the delivery, within the step
	unknown                                                     int // not owed, not met: the judge cannot decide it (bVerdict.unknown)
}

func (v *bVerdict) check(class string, failed bool, format string, args ...any) {
	if v.own == nil {
		v.own = map[string][2]int{}
	}
	c := v.own[class]
	c[0]++
	if failed {
		c[1]++
		v.fails = append(v.fails, "I-own "+class+": "+fmt.Sprintf(format, args...))
	}
	v.own[class] = c
}

// bMarkUnseen records conv as a conversation whose talk no snapshot saw: it
// takes the session its Open was told; "" (its exchange was undecided)
// leaves it to the judge (its wake's placement).
func bMarkUnseen(conv *bConv) {
	conv.Unseen, conv.Meeting, conv.Decided = true, conv.StartSession, conv.StartSession != ""
}

// bConvShown is the meeting conversation c shows: the session its calls'
// runs ran in. It is "" when no call of it ran, and conflict names every
// session when its calls ran in more than one.
func bConvShown(c *bConv) (shown, conflict string) {
	switch len(c.RunSessions) {
	case 0:
		return "", ""
	case 1:
		return c.RunSessions[0], ""
	}
	return "", strings.Join(c.RunSessions, " and ")
}

// bConvThing is the meeting I-own judges conversation c's tokens against:
// the meeting it shows, else the one the side declares (declared-only).
func bConvThing(c *bConv) (meeting string, declared bool, conflict string) {
	shown, conflict := bConvShown(c)
	switch {
	case conflict != "":
		return "", false, "its calls ran in " + conflict
	case shown == "":
		return c.Meeting, true, ""
	case c.Meeting != "" && c.Meeting != shown:
		return shown, false, fmt.Sprintf("its calls ran in %s, and the side declares %s", shown, c.Meeting)
	}
	return shown, false, ""
}

// boundaryThings lists every thing of r whose tokens I-own judges.
// bWakePlacedAt is the meeting the manager placed the token of the wake
// delivered at step in, resolved after the epilogue (the record's Placed,
// head only; "" is a resolved placement to no meeting). ok is false if no
// placement of it resolved.
func bWakePlacedAt(r *boundaryRecord, step int) (meeting string, ok bool) {
	for _, w := range r.Wakes {
		if !slices.ContainsFunc(w.Deliveries, func(d bWakeSeen) bool { return d.Step == step }) {
			continue
		}
		for _, pl := range r.Placed {
			if pl.Token == w.Token && pl.Meeting != "?" {
				meeting, ok = pl.Meeting, true
			}
		}
		return meeting, ok
	}
	return "", false
}

// bCountBy is the head's delivery count at the end of step t; 0 unknown.
func bCountBy(r *boundaryRecord, t int) int {
	if t < 0 || t >= len(r.Steps) {
		return 0
	}
	return r.Steps[t].Count
}

// bLostBeforeFact says the wake tok, a word lost in its meeting, was
// delivered at step t with its chime and an exchange, and its Lost fact
// reached the loop after that delivery and by the end of step t.
func bLostBeforeFact(h *boundaryRecord, tok string, t int) bool {
	w, hw := h.Words[tok], bWakeOf(h, tok)
	if w == nil || w.Lost <= 0 || w.LostAt <= 0 || hw == nil {
		return false
	}
	return slices.ContainsFunc(hw.Deliveries, func(d bWakeSeen) bool {
		return d.Step == t && bChimeAt(h, t) && d.Exchange >= 0 && d.At > 0 && w.LostAt > d.At && w.LostAt <= bCountBy(h, t)
	})
}

// bLostSpanRefusedCall says every word main's call heard is a word lost in
// the meeting M the head's refusal of the same call names, or overlaps
// (ends count) such a word's capture span widened by 1 s, whose Lost fact
// reached the head's loop by step by; and the head refused that call for
// lost words by then: its refused status, the reason, and the word-free
// line that belongs to it (bCallRefusedBy).
func bLostSpanRefusedCall(h *boundaryRecord, mc *bCall, by int) bool {
	hc := bCallByID(h, mc.ID)
	if !bCallRefusedBy(h, hc, by) || bCallRefusalErr(hc) != bRefusedLost {
		return false
	}
	_, meeting, _ := bCallRefusalLine(h, hc)
	if meeting == "" {
		return false
	}
	count := bCountBy(h, by)
	some := false
	for _, tok := range mc.Heard {
		if !bIsWord(tok) {
			continue
		}
		some = true
		w := h.Words[tok]
		if w == nil {
			return false
		}
		covered := false
		for _, l := range h.Words {
			if l.Lost <= 0 || l.LostAt <= 0 || l.LostAt > count || l.LostIn != meeting {
				continue
			}
			if l == w || w.Capture[0] <= l.Capture[1]+1 && l.Capture[0]-1 <= w.Capture[1] {
				covered = true
			}
		}
		if !covered {
			return false
		}
	}
	return some
}

// bCallRefusalErr is the error a refused call's reason holds
// ({"error": ...}), "" none.
func bCallRefusalErr(c *bCall) string {
	var out struct {
		Error string `json:"error"`
	}
	if c == nil || json.Unmarshal([]byte(c.Reason), &out) != nil {
		return ""
	}
	return out.Error
}

// bCallRefusalLine is the word-free journal line of r that refuses call c,
// at the step c was answered, with c's reason: the loop's line for one
// call ("refused a call of exchange N of meeting M: why", N the number of
// c's exchange, its index in the record plus 1), or its line for the calls
// of an exchange that ended unbound ("refused K calls of an exchange that
// ended unbound: why", K the calls of c's exchange refused by then, c
// among them). meeting is the M a line for one call names.
func bCallRefusalLine(r *boundaryRecord, c *bCall) (line, meeting string, ok bool) {
	why := bCallRefusalErr(c)
	if why == "" || c.Answered < 0 {
		return "", "", false
	}
	x := bCallExchange(r, c)
	xi := slices.Index(r.Exchanges, x)
	for _, l := range r.Journal {
		if l.Step != c.Answered || l.Tokens {
			continue
		}
		if _, rest, found := strings.Cut(l.Text, "refused a call of exchange "); found {
			num, after, found := strings.Cut(rest, " of meeting ")
			m, reason, found2 := strings.Cut(after, ": ")
			if n, err := strconv.Atoi(num); found && found2 && err == nil && xi >= 0 && n == xi+1 && reason == why {
				return l.Text, m, true
			}
			continue
		}
		if head, reason, found := strings.Cut(l.Text, " calls of an exchange that ended unbound: "); found && reason == why {
			_, num, _ := strings.Cut(head, "refused ")
			n, err := strconv.Atoi(num)
			refused := 0
			for _, o := range r.Calls {
				if bCallExchange(r, o) == x && o.Answered >= 0 && o.Answered <= c.Answered && o.Status == string(tools.StatusRefused) && bCallRefusalErr(o) == why {
					refused++
				}
			}
			if err == nil && x != nil && n == refused {
				return l.Text, "", true
			}
		}
	}
	return "", "", false
}

// bCallRefusedBy says r refused call c by step by: its refused status, a
// reason, and the word-free line that belongs to it (bCallRefusalLine),
// all by then. Another call's line does not count.
func bCallRefusedBy(r *boundaryRecord, c *bCall, by int) bool {
	if c == nil || c.Answered < 0 || c.Answered > by || c.Status != string(tools.StatusRefused) {
		return false
	}
	_, _, ok := bCallRefusalLine(r, c)
	return ok
}

// bDroppedBeforeFact says tok, in conversation i's seed, was a word of its
// talk's own epoch, undecided when the seed was read and dropped later by
// the fact that decided that epoch to no meeting; and went nowhere else: no
// ok answer of the conversation, no row, no other conversation.
func bDroppedBeforeFact(r *boundaryRecord, i int, tok string) bool {
	c, w := r.Convs[i], r.Words[tok]
	if w == nil || c.ReadAt <= 0 || w.DecidedAt <= c.ReadAt {
		return false
	}
	var hx *bExchange
	for _, ex := range r.Exchanges {
		if ex.Opened == c.Opened && (ex.Conv == i || ex.Conv < 0 && hx == nil) {
			hx = ex
		}
	}
	if hx == nil || hx.DecidedAt != w.DecidedAt {
		return false
	}
	for _, call := range r.Calls {
		if call.Conv == i && call.Answered >= 0 && call.Status == string(tools.StatusOK) {
			return false
		}
	}
	for _, row := range r.Rows {
		if slices.Contains(row.Tokens, tok) {
			return false
		}
	}
	for j, cv := range r.Convs {
		if j != i && (slices.Contains(cv.Seed, tok) || slices.ContainsFunc(cv.Told, func(t bAt) bool { return slices.Contains(t.Tokens, tok) })) {
			return false
		}
	}
	return true
}

// bTurnOf is the words said in the utterance tok was said in: from the
// letter that began it through the words added to it.
func bTurnOf(r *boundaryRecord, tok string) []string {
	w := r.Words[tok]
	if w == nil {
		return nil
	}
	from, to := w.Said, w.Said
	for from > 0 && from < len(r.Steps) && r.Steps[from].Letter == "+" {
		from--
	}
	for to+1 < len(r.Steps) && r.Steps[to+1].Letter == "+" && !r.Steps[to+1].Noop {
		to++
	}
	var out []string
	for t, x := range r.Words {
		if x.Said >= from && x.Said <= to {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

// bTurnLostBy says a word of tok's utterance overlaps (ends count) the
// capture span, widened by 1 s, of a word lost in meeting m whose Lost fact
// reached the loop by delivery count at (head counts).
func bTurnLostBy(r *boundaryRecord, tok, m string, at int) bool {
	for _, t := range bTurnOf(r, tok) {
		c := r.Words[t].Capture
		for _, l := range r.Words {
			if l.Lost > 0 && l.LostIn == m && l.LostAt > 0 && l.LostAt <= at &&
				c[0] <= l.Capture[1]+1 && l.Capture[0]-1 <= c[1] {
				return true
			}
		}
	}
	return false
}

// bHeadBy is the step by which the head owes an item that main had at step:
// main's step, or, if the head's exchange of call hc opened undecided and
// was not decided by then, the step whose delivery carried the fact that
// decided it (its decided_at, mapped by steps[].delivered), also when it
// ended undecided; main's step if that fact never came (decided_at -1).
func bHeadBy(h *boundaryRecord, hc *bCall, step int) int {
	hx := bCallExchange(h, hc)
	if hx == nil || len(hx.Lived) > 0 && hx.Lived[0].Decided || hx.DecidedAt <= 0 {
		return step // opened decided, or never decided
	}
	if at := bStepOfN(h, hx.DecidedAt); at > step {
		return at
	}
	return step
}

// bAnswerTokens are the tokens of r's answer item for call c: its heard
// text, and its conversation's seed and the contexts told to it by the
// answer's step.
func bAnswerTokens(r *boundaryRecord, c *bCall) []string {
	out := slices.Clone(c.Heard)
	if c.Conv >= 0 && c.Conv < len(r.Convs) {
		cv := r.Convs[c.Conv]
		out = append(out, cv.Seed...)
		for _, t := range cv.Told {
			if t.Step <= c.Answered {
				out = append(out, t.Tokens...)
			}
		}
	}
	return out
}

// bCallExchange is the exchange of r that call c was sent in: the latest of
// its conversation opened by its send; nil none.
func bCallExchange(r *boundaryRecord, c *bCall) *bExchange {
	if c == nil {
		return nil
	}
	var x *bExchange
	for _, ex := range r.Exchanges {
		if ex.Conv == c.Conv && ex.Opened <= c.Sent && (x == nil || ex.Opened >= x.Opened) {
			x = ex
		}
	}
	return x
}

// bChimeAt says a chime played at step: the output played a sound of no
// session there (the wake chime; an error sound is one too, and the rig
// plays no start sound). The loop plays the chime at the delivery
// (wakeLocked), while main holds the wake's timing lines until the
// exchange's session is named, so the lines cannot time it.
func bChimeAt(r *boundaryRecord, step int) bool {
	return slices.ContainsFunc(r.Sounds, func(s bSound) bool { return s.Step == step && s.Event == "output_play" && s.Session == "" })
}

// bStepOfN is the step whose delivery handed number n over, -1 none.
func bStepOfN(r *boundaryRecord, n int) int {
	for i, st := range r.Steps {
		if len(st.Delivered) == 2 && st.Delivered[0] <= n && n <= st.Delivered[1] {
			return i
		}
	}
	return -1
}

// bLastStepOfN is the last step at which the delivery count could still be
// n: the count moves only at a delivery, so a thing recorded at count n
// (a talk's close, say) happened at a step from bStepOfN(r, n) to the step
// before the first delivery above n (that step itself when it delivers n
// too), or to the last step when none follows.
func bLastStepOfN(r *boundaryRecord, n int) int {
	for i, st := range r.Steps {
		if len(st.Delivered) == 2 && st.Delivered[1] > n {
			if st.Delivered[0] <= n {
				return i
			}
			return i - 1
		}
	}
	return len(r.Steps) - 1
}

// bDecidedAt says the exchange's entry at step says decided.
func bDecidedAt(ex *bExchange, step int) bool {
	decided := false
	for _, at := range ex.Lived {
		if at.Step <= step {
			decided = at.Decided
		}
	}
	return decided
}

func boundaryThings(r *boundaryRecord) []bThing {
	var out []bThing
	for i, c := range r.Convs {
		meeting, declared, conflict := bConvThing(c)
		unjudged := false
		if declared && c.Unseen && meeting == "" {
			var placed bool
			meeting, placed = bWakePlacedAt(r, c.Opened)
			unjudged = !placed
		}
		out = append(out, bThing{what: fmt.Sprintf("the seed of conversation %d", i), meeting: meeting, made: c.Opened, tokens: slices.Concat(c.Seed, c.SeedHeld), declared: declared, conflict: conflict, unjudged: unjudged, at: c.ReadAt, conv: i})
		for _, told := range c.Told {
			out = append(out, bThing{conv: -1, what: fmt.Sprintf("what conversation %d was told", i), meeting: meeting, made: told.Step, tokens: told.Tokens, declared: declared, conflict: conflict, unjudged: unjudged})
		}
	}
	for _, c := range r.Calls {
		if c.Ran >= 0 {
			out = append(out, bThing{conv: -1, what: "the heard text of " + c.ID, meeting: c.RunSession, made: c.Ran, tokens: c.Heard, call: c})
		}
	}
	for _, row := range r.Rows {
		out = append(out, bThing{conv: -1, what: fmt.Sprintf("a %s row", row.Kind), meeting: row.Session, made: row.Seen, tokens: row.Tokens, at: row.WrittenAt})
	}
	return out
}

// boundaryOwner is the meeting that owns tok, the step a delete reached it
// (-1 none), and its class.
func boundaryOwner(r *boundaryRecord, tok string) (owner string, deleted int, class string) {
	if w := r.Words[tok]; w != nil {
		return w.Meeting, w.Deleted, w.Class
	}
	for _, h := range r.Held {
		if h.Reply == tok {
			deleted = -1
			if at, ok := r.Deleted[h.Session]; ok {
				deleted = at
			}
			return h.Session, deleted, "reply"
		}
	}
	return "", -1, "unknown"
}

// The classes of I-own's call exceptions: a token a call may hear though no
// meeting or another meeting stores it, counted and not failed. One class per
// token, tried in this order (bWindowClass).
const (
	bSaveWindowCall      = "save-window-call"
	bWindowCallUndecided = "window-call-undecided"
	bWindowQuestion      = "window-question"
)

// bOwnOK is I-own for one token of a thing: the thing's meeting owns it, and
// the thing was made before a delete reached it. why names the call class
// (bWindowClass) that lets a call hear a token no meeting or another meeting
// stores (ok is then true), "" otherwise. Seeds and rows get no class.
func bOwnOK(r *boundaryRecord, tok, meeting string, made int, call *bCall) (ok bool, why string) {
	owner, deleted, _ := boundaryOwner(r, tok)
	switch {
	case owner == "" || meeting != owner:
		if why := bWindowClass(r, tok, meeting, made, call); why != "" {
			return true, why
		}
		return false, ""
	case deleted >= 0 && made >= deleted:
		return false, ""
	}
	return true, ""
}

// bWindowClass is the class of a token heard by call, of meeting A and run
// at step made, under I-own's call exceptions, "" none. Tried in order:
//   - save-window-call: the call runs in A's end window (bInEndWindow) and
//     hears a word captured after A's close that the next meeting stores
//     later, whatever its interim's placement;
//   - window-call-undecided: the call runs in A's end window and hears a
//     word captured after A's close that is still undecided at its run,
//     whatever meeting it settles on, none included;
//   - window-question: bWindowQuestionOK.
//
// A lost word gets no class: the lost rules judge it. I-final names the
// same three classes, and lost-window-call (bFinalVia).
func bWindowClass(r *boundaryRecord, tok, meeting string, made int, call *bCall) string {
	if w := r.Words[tok]; w == nil || w.Lost > 0 {
		return "" // a lost word is judged by the lost rules (the call ended before the loss, or was refused for it)
	}
	return bWindowConditions(r, tok, meeting, made, call)
}

// bWindowConditions is the window class whose conditions call meets for
// tok (bWindowClass without its exclusion of lost words), "" none.
func bWindowConditions(r *boundaryRecord, tok, meeting string, made int, call *bCall) string {
	w := r.Words[tok]
	if call == nil || w == nil {
		return ""
	}
	inWindow := w.AfterClose && w.Current != "" && w.Current == meeting && bInEndWindow(r, meeting, made)
	switch {
	case inWindow && bWindowWord(r, w) && w.Stored > made:
		return bSaveWindowCall
	case inWindow && !bTokDecidedAt(r, tok, made, call.RanAt):
		return bWindowCallUndecided
	case bWindowQuestionOK(r, tok, meeting, made, call):
		return bWindowQuestion
	}
	return ""
}

// bInEndWindow says step made is before the return of A's end, a retry
// included: before ended[A] when A's end completed; when it never
// completed, before the delivery step of A's last Settled(A, failed) fact
// (the head records facts); with neither, the end never returned in the
// record, and every step is in it.
func bInEndWindow(r *boundaryRecord, a string, made int) bool {
	if at, ok := r.Ended[a]; ok {
		return made < at
	}
	if at := bLastFailedSettle(r, a); at >= 0 {
		return made < at
	}
	return true
}

// bLastFailedSettle is the delivery step of a's last Settled(a, failed)
// fact in r, -1 none delivered.
func bLastFailedSettle(r *boundaryRecord, a string) int {
	at := -1
	for _, f := range r.Facts {
		if f.Kind == "Settled" && f.Why == "failed" && f.Session == a && f.Step >= 0 {
			at = f.Step
		}
	}
	return at
}

// bDecidedByCount says w's deciding fact reached the loop at or before the
// delivery count at (head counts; false where either is not recorded).
func bDecidedByCount(w *bWord, at int) bool {
	return w != nil && at > 0 && w.DecidedAt > 0 && w.DecidedAt <= at
}

// bTokDecidedAt says tok is decided for an item made at step made whose
// delivery count is at (0 or -1: not recorded): decided at the step
// (bDecided), or, at the head, by its deciding fact's count (the count test;
// an item with no count, and every main item, keep the step test).
func bTokDecidedAt(r *boundaryRecord, tok string, made, at int) bool {
	return bDecided(r, tok, made) || r.Side == "head" && bDecidedByCount(r.Words[tok], at)
}

// bWindowQuestionOK says a call of meeting A, run at step made, may hear tok
// though the next meeting stores it: A's end completed (with no ended[A]
// the window exchange is a plain exchange of A, and the class does not
// apply), the call's exchange was opened before ended[A] by a wake said in
// A's save window (the wake token's class is save and its current A), the
// exchange heard tok at a step before ended[A], the call runs at or after
// ended[A] (before it, save-window-call applies), and, where the head
// counts it, before the window talk closed (its ran_at at or below the
// conversation's closed_at: both are first sightings after one item, and
// the loop runs no call of a closing talk, so a tie is a run before the
// close).
func bWindowQuestionOK(r *boundaryRecord, tok, meeting string, made int, call *bCall) bool {
	w := r.Words[tok]
	if w == nil || w.Meeting == "" || w.Meeting != bNextMeeting(r, meeting) {
		return false
	}
	endedA, ended := r.Ended[meeting]
	if !ended || made < endedA {
		return false
	}
	x := bCallExchange(r, call)
	if x == nil || x.Opened >= endedA {
		return false
	}
	xi := slices.Index(r.Exchanges, x)
	opened := slices.ContainsFunc(r.Wakes, func(wk *bWake) bool {
		ww := r.Words[wk.Token]
		return ww != nil && ww.Class == "save" && ww.Current == meeting &&
			slices.ContainsFunc(wk.Deliveries, func(d bWakeSeen) bool { return d.Heard && d.Exchange == xi && d.Step == x.Opened })
	})
	if !opened || !slices.ContainsFunc(x.Heard, func(h bAt) bool { return h.Step < endedA && slices.Contains(h.Tokens, tok) }) {
		return false
	}
	if x.Conv >= 0 && x.Conv < len(r.Convs) {
		if closed := r.Convs[x.Conv].ClosedAt; closed > 0 && call.RanAt > 0 && call.RanAt > closed {
			return false
		}
	}
	return true
}

// bWindowWord says w was captured after the close of its meeting's end (the
// meeting current at its capture) and the next meeting stores it: the words
// of the window exception, at a call and at the manager.
func bWindowWord(r *boundaryRecord, w *bWord) bool {
	return w.AfterClose && w.Current != "" && w.Meeting != "" && w.Meeting == bNextMeeting(r, w.Current)
}

// bNextMeeting is the session made after a in r ("" none).
func bNextMeeting(r *boundaryRecord, a string) string {
	if i := slices.Index(r.Sessions, a); i >= 0 && i+1 < len(r.Sessions) {
		return r.Sessions[i+1]
	}
	return ""
}

// bCallBeforeLoss says call c may hear the lost word w: it ran in the
// meeting w was lost in (lost_in), its run started before w's Lost fact
// reached the loop, and it was answered, refused or closed with its
// conversation before that fact, or it was still pending at the fact and
// was refused there for lost words.
func bCallBeforeLoss(c *bCall, w *bWord) bool {
	if c.RunSession == "" || c.RunSession != w.LostIn || w.LostAt <= 0 || c.RanAt < 0 || c.RanAt >= w.LostAt {
		return false
	}
	if c.DoneAt >= 0 && c.DoneAt < w.LostAt {
		return true
	}
	return c.DoneAt == w.LostAt && c.Status != string(tools.StatusOK) && strings.Contains(c.Reason, bRefusedLost)
}

// boundaryJudgeOwn judges I-own on r from its own store: each token of a
// thing belongs to the meeting the thing shows, and the thing was made
// before a delete reached the token. A conversation that shows no meeting
// is judged against the one the side declares, in the class declared-only,
// which never counts as a pass.
func boundaryJudgeOwn(r *boundaryRecord, v *bVerdict) {
	if v.uses == nil {
		v.uses = map[string]int{}
	}
	for class, n := range bClassUses(r) {
		v.uses[class] += n
	}
	for _, th := range boundaryThings(r) {
		for _, tok := range th.tokens {
			t := bOwnToken(r, th, tok)
			switch t.via {
			case bSaveWindowCall:
				v.exemptOf("window-call-next-meeting") // a call of A before A's end returned heard a window word the next meeting stores
				if bInterimPlacedIn(r, tok, th.meeting) {
					v.exemptOf("window-call-interim-placed") // of those, the word's interim placed (resolved) in the call's meeting
				}
				continue
			case bWindowCallUndecided, bWindowQuestion:
				continue
			case "lost-call-heard", "interim-only":
				v.exemptOf(t.via)
			}
			v.check(t.class, t.failed, "%s", t.msg)
		}
	}
	boundaryJudgeStored(r, v)
	boundaryJudgeAtManager(r, v)
}

// bOwnTok is I-own's verdict on one token of one thing: the class it is
// checked in, whether it fails and why, and via, the class or exception
// that passed it where it passed through one ("" for a plain pass).
type bOwnTok struct {
	class  string
	failed bool
	via    string
	msg    string
}

// bOwnToken is I-own for token tok of thing th.
func bOwnToken(r *boundaryRecord, th bThing, tok string) bOwnTok {
	if th.unjudged {
		return bOwnTok{class: "undecided-at-open", via: "undecided-at-open"} // reported, never failed
	}
	owner, deleted, class := boundaryOwner(r, tok)
	w := r.Words[tok]
	if th.conv >= 0 && owner == "" && th.meeting == "" && bDroppedBeforeFact(r, th.conv, tok) {
		return bOwnTok{class: "dropped-before-fact", via: "dropped-before-fact"} // its talk's words, dropped by a fact after its seed was read
	}
	if owner == "" && w != nil && w.Lost > 0 && th.at > 0 && (w.LostAt <= 0 || th.at < w.LostAt) {
		return bOwnTok{class: "lost-before-fact", via: "lost-before-fact"} // made before its loss reached the loop
	}
	if owner == "" && w != nil && w.Lost > 0 && th.call != nil && bCallBeforeLoss(th.call, w) {
		return bOwnTok{class: "lost-before-fact", via: "lost-call-heard"} // heard by a call that ran and ended before the loss reached the loop
	}
	if owner == "" && w != nil && w.InterimOnly {
		// Only an interim took it: the judge places it from its capture, in
		// the meeting current then, if that was open; a seed or a call may
		// hold it, a heard row may not (the loop records what each part's
		// final decides).
		if bInterimOnlyOK(w, th) {
			return bOwnTok{class: "interim-only", via: "interim-only"}
		}
		return bOwnTok{class: "interim-only", failed: true, msg: fmt.Sprintf("%s (step %d) holds %s, taken only by an interim, captured in %q (after a close: %v)", th.what, th.made, tok, w.Current, w.AfterClose)}
	}
	if th.declared {
		class = "declared-only"
	}
	if th.conflict != "" {
		return bOwnTok{class: "shown-declared", failed: true, msg: fmt.Sprintf("%s (step %d) holds %s: %s", th.what, th.made, tok, th.conflict)}
	}
	ok, why := bOwnOK(r, tok, th.meeting, th.made, th.call)
	switch {
	case why != "":
		return bOwnTok{class: why, via: why}
	case ok:
		return bOwnTok{class: class}
	case owner == "":
		return bOwnTok{class: class, failed: true, msg: fmt.Sprintf("%s (meeting %q, step %d) holds %s, which no meeting stores", th.what, th.meeting, th.made, tok)}
	case th.meeting != owner:
		return bOwnTok{class: class, failed: true, msg: fmt.Sprintf("%s (meeting %q, step %d) holds %s, which %s stores", th.what, th.meeting, th.made, tok, owner)}
	}
	return bOwnTok{class: class, failed: true, msg: fmt.Sprintf("%s (meeting %s, step %d) holds %s, deleted at step %d", th.what, th.meeting, th.made, tok, deleted)}
}

// bInterimOnlyOK says an interim-only word w may be in th: a seed or a
// call's heard text of the meeting current at its capture, captured before
// a close.
func bInterimOnlyOK(w *bWord, th bThing) bool {
	return (th.conv >= 0 || th.call != nil) && w.Current != "" && th.meeting == w.Current && !w.AfterClose
}

// bCallThing is call c's heard text as a thing I-own judges.
func bCallThing(c *bCall) bThing {
	return bThing{conv: -1, what: "the heard text of " + c.ID, meeting: c.RunSession, made: c.Ran, tokens: c.Heard, call: c}
}

// bCallOwn says token tok of call c passes I-own in r, and via is the class
// it passed through ("" a plain pass).
func bCallOwn(r *boundaryRecord, c *bCall, tok string) (pass bool, via string) {
	t := bOwnToken(r, bCallThing(c), tok)
	return !t.failed, t.via
}

// boundaryJudgeStored is I-own's store check: after a delete, the store
// holds no heard or said row with a token it reached.
func boundaryJudgeStored(r *boundaryRecord, v *bVerdict) {
	for _, row := range r.Rows {
		if _, gone := r.Deleted[row.Session]; gone || row.Gone >= 0 || (row.Kind != "heard" && row.Kind != "said") {
			continue
		}
		for _, tok := range row.Tokens {
			if w := r.Words[tok]; w != nil && w.Deleted >= 0 {
				v.check(w.Class, true, "the store still holds a %s row of %s with %s, deleted at step %d", row.Kind, row.Session, tok, w.Deleted)
			}
		}
	}
}

// boundaryJudgeAtManager is I-own at the manager (head only; main keeps no
// placements). Every take of every token is judged. A take placed Decided
// names the meeting that must store
// the token, "" for none. A take placed Undecided is resolved over the
// record's fact log (the first fact that decides its epoch): a fact that
// decides it to another meeting than the storing one fails it. An epoch no
// fact decides by the run's end passes, counted at-manager-epoch-open, only
// for an interim take that does not store the token, whose word a later
// final stores in the right meeting, with nothing else waiting on that
// epoch (bOpenEpochOK); any other take in an open epoch, a storing final
// among them, fails.
// A word a Lost fact of that meeting took resolves to none. Counted, not
// failed: an interim take of an interim-only token placed in the meeting
// current at its capture, and an interim take of a window word (captured
// after its meeting's close, stored in the next meeting), whatever its
// placement. The storing take is the token's last final, or its
// last take when it has no final.
func boundaryJudgeAtManager(r *boundaryRecord, v *bVerdict) {
	takes := map[string][]bPlaced{}
	var order []string
	for _, pl := range r.Placed {
		if _, ok := takes[pl.Token]; !ok {
			order = append(order, pl.Token)
		}
		takes[pl.Token] = append(takes[pl.Token], pl)
	}
	for _, tok := range order {
		w := r.Words[tok]
		if w == nil {
			continue
		}
		owner := w.Meeting
		interimOnly := w.InterimOnly && owner == ""
		window := bWindowWord(r, w)
		storing := bStoringTake(takes[tok])
		for i, pl := range takes[tok] {
			m, open := bTakeMeeting(r, pl)
			if !open && w.Lost > 0 && w.LostAt > 0 && w.LostIn == m {
				m = "" // its Lost fact, among the facts after the epilogue, took it from its meeting
			}
			kind := "interim"
			if pl.Final {
				kind = "final"
			}
			how := fmt.Sprintf("placed %s in %q", tok, m)
			if !pl.Decided {
				how = fmt.Sprintf("placed %s undecided (epoch %d), and the fact log decides that epoch to %q", tok, pl.Epoch, m)
			}
			other := i != storing
			switch {
			case window && !pl.Final:
				v.exemptOf("at-manager-window-interim") // counted, whatever its placement
			case open:
				if why := bOpenEpochOK(r, w, takes[tok], i); why != "" {
					v.check("at-manager", true, "the manager placed %s undecided (epoch %d) at step %d (%s take), and no fact decides that epoch by the run's end: %s", tok, pl.Epoch, pl.Step, kind, why)
					break
				}
				v.check("at-manager", false, "")
				v.exemptOf("at-manager-epoch-open")
				v.exemptOf("at-manager-epoch-open:" + w.Class)
				v.exemptOf("at-manager-nonstoring-undecided-open")
			case interimOnly && !pl.Final && m == w.Current:
				v.check("interim-only", false, "")
			case m == owner:
				v.check("at-manager", false, "")
			default:
				if other && pl.Decided {
					v.exemptOf("at-manager-nonstoring-decided-differs")
				} else if other {
					v.exemptOf("at-manager-nonstoring-undecided-differs")
				}
				if interimOnly && !pl.Final {
					v.check("at-manager", true, "the manager %s at step %d (interim take; only interims took it); it was captured in %q", how, pl.Step, w.Current)
				} else {
					v.check("at-manager", true, "the manager %s at step %d (%s take); %q stores it", how, pl.Step, kind, owner)
				}
			}
		}
	}
}

// bStoringTake is the index of the take that stored a token: its last
// final, else its last take.
func bStoringTake(takes []bPlaced) int {
	for i := len(takes) - 1; i >= 0; i-- {
		if takes[i].Final {
			return i
		}
	}
	return len(takes) - 1
}

// bOpenEpochOK says why take i of word w's takes, placed Undecided in an
// epoch no fact decides by the run's end, may not pass, "" if it may: it
// must be an interim that does not store the word, a later final must
// store the word in the meeting that stores it (resolved over the fact
// log), and nothing may wait on the open epoch: no conversation's talk is
// owned by it, and no token's storing take is placed in it.
func bOpenEpochOK(r *boundaryRecord, w *bWord, takes []bPlaced, i int) string {
	pl := takes[i]
	storing := bStoringTake(takes)
	switch {
	case pl.Final:
		return "it is a final"
	case i == storing:
		return "it is the take that stores the word"
	case storing < i || !takes[storing].Final:
		return "no later final stores the word"
	case w.Meeting == "":
		return "no meeting stores the word"
	}
	m, open := bTakeMeeting(r, takes[storing])
	if !open && w.Lost > 0 && w.LostAt > 0 && w.LostIn == m {
		m = ""
	}
	if open || m != w.Meeting {
		return fmt.Sprintf("the storing final is placed in %q (open %v), and %q stores the word", m, open, w.Meeting)
	}
	if slices.ContainsFunc(r.Convs, func(c *bConv) bool { return c.Epoch > 0 && c.Epoch == int64(pl.Epoch) }) {
		return "a conversation's talk is owned by that epoch"
	}
	byTok := map[string][]bPlaced{}
	for _, p := range r.Placed {
		byTok[p.Token] = append(byTok[p.Token], p)
	}
	for tok, ts := range byTok {
		if s := ts[bStoringTake(ts)]; !s.Decided && s.Epoch == pl.Epoch {
			return "the storing take of " + tok + " is placed in that epoch"
		}
	}
	return ""
}

// bTakeMeeting is the meeting one take's placement names: a Decided
// placement's session, or the session of the first fact in r's fact log
// that decides an Undecided placement's epoch; open says no fact decides it.
func bTakeMeeting(r *boundaryRecord, pl bPlaced) (meeting string, open bool) {
	if pl.Decided {
		return pl.Meeting, false
	}
	for _, f := range r.Facts {
		if (f.Kind == "Started" || f.Kind == "Settled") && slices.Contains(f.Epochs, pl.Epoch) {
			return f.Session, false
		}
	}
	return "?", true
}

// bInterimPlacedIn says an interim take of tok is placed, resolved over the
// fact log, in meeting m.
func bInterimPlacedIn(r *boundaryRecord, tok, m string) bool {
	return slices.ContainsFunc(r.Placed, func(pl bPlaced) bool {
		if pl.Token != tok || pl.Final {
			return false
		}
		got, open := bTakeMeeting(r, pl)
		return !open && got == m
	})
}

// --- I-floor and I-final ---

// boundaryFloor is the floor commit's records, by key.
type boundaryFloor struct {
	path, gen, commit string
	recs              map[string]*boundaryRecord
}

// loadBoundaryFloor reads a record file (gzip when its name ends in .gz):
// a header line, then one record per script.
func loadBoundaryFloor(path string) (*boundaryFloor, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var in io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		defer func() { _ = gz.Close() }()
		in = gz
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 1<<20), 256<<20)
	fl := &boundaryFloor{path: path, recs: map[string]*boundaryRecord{}}
	if !sc.Scan() {
		return nil, fmt.Errorf("%s: no header line: %w", path, sc.Err())
	}
	var header struct {
		Header bool   `json:"header"`
		Gen    string `json:"gen"`
		Side   string `json:"side"`
		Commit string `json:"commit"`
	}
	if err := json.Unmarshal(sc.Bytes(), &header); err != nil || !header.Header {
		return nil, fmt.Errorf("%s: the first line is not a header: %v", path, err)
	}
	fl.gen, fl.commit = header.Gen, header.Commit
	for sc.Scan() {
		rec := &boundaryRecord{}
		if err := json.Unmarshal(sc.Bytes(), rec); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		fl.recs[rec.Key] = rec
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return fl, nil
}

func (v *bVerdict) floorCount(kind, class string) *bFloorCount {
	if v.floor == nil {
		v.floor = map[string]*bFloorCount{}
	}
	k := kind + " " + class
	if v.floor[k] == nil {
		v.floor[k] = &bFloorCount{}
	}
	return v.floor[k]
}

func (v *bVerdict) finalCheck(class string, failed bool, format string, args ...any) {
	if v.final == nil {
		v.final = map[string][2]int{}
	}
	c := v.final[class]
	c[0]++
	if failed {
		c[1]++
		v.finalFails = append(v.finalFails, "I-final "+class+": "+fmt.Sprintf(format, args...))
	}
	v.final[class] = c
}

func bWordClass(r *boundaryRecord, tok string) string {
	if w := r.Words[tok]; w != nil {
		return w.Class
	}
	return "reply"
}

func bIsWord(tok string) bool { return strings.HasPrefix(tok, "W") }

func bCallByID(r *boundaryRecord, id string) *bCall {
	for _, c := range r.Calls {
		if c.ID == id {
			return c
		}
	}
	return nil
}

func bWakeOf(r *boundaryRecord, tok string) *bWake {
	for _, w := range r.Wakes {
		if w.Token == tok {
			return w
		}
	}
	return nil
}

// bRefusalLine says r's journal has a line at step from or later that
// names a refusal and holds no token.
func bRefusalLine(r *boundaryRecord, from int) bool {
	for _, l := range r.Journal {
		if l.Step >= from && !l.Tokens && strings.Contains(l.Text, "refused") {
			return true
		}
	}
	return false
}

// bQuestionHeardSlack is how far a lost or erased span reaches past its
// words, in seconds: storage's questionHeardSlack
// (internal/storage/voice_erasure.go).
const bQuestionHeardSlack = 1.0

// bLastStepOf is the step of the last letter l, -1 none.
func bLastStepOf(r *boundaryRecord, l string) int {
	at := -1
	for i, s := range r.Steps {
		if s.Letter == l {
			at = i
		}
	}
	return at
}

// bNoRowsFrom says no heard or said row of meeting is seen at step from or
// later.
func bNoRowsFrom(r *boundaryRecord, meeting string, from int) string {
	for _, row := range r.Rows {
		if row.Session == meeting && (row.Kind == "heard" || row.Kind == "said") && row.Seen >= from {
			return fmt.Sprintf("a %s row of %s is seen at step %d, at or after step %d", row.Kind, meeting, row.Seen, from)
		}
	}
	return ""
}

// bExchangeHeard says an exchange of r heard tok.
func bExchangeHeard(r *boundaryRecord, tok string) bool {
	return slices.ContainsFunc(r.Exchanges, func(ex *bExchange) bool {
		return slices.ContainsFunc(ex.Heard, func(h bAt) bool { return slices.Contains(h.Tokens, tok) })
	})
}

// bWakeRefused says the wake whose word is tok opened no voice at step at:
// no exchange, call, seed or row holds tok, the error sound
// played at that step, and a token-free journal line refuses a wake of
// meeting for reason.
func bWakeRefused(r *boundaryRecord, tok string, at int, meeting, reason string) []string {
	var out []string
	if bExchangeHeard(r, tok) {
		out = append(out, "an exchange heard "+tok)
	}
	if h := bHolders(r, tok); len(h) > 0 {
		out = append(out, fmt.Sprintf("things of %v hold %s", h, tok))
	}
	if !slices.ContainsFunc(r.Sounds, func(s bSound) bool { return s.Event == "error_sound" && s.Step == at }) {
		out = append(out, fmt.Sprintf("no error sound at the wake's delivery (step %d)", at))
	}
	if !bWakeRefusalLine(r, at, meeting, reason) {
		out = append(out, fmt.Sprintf("no token-free journal line refusing a wake of meeting %s: %s", meeting, reason))
	}
	return out
}

// bLostGaps are the times from the end of W3's last word to the capture
// start of the last wake's first word ("Wispr,") and of its last word (its
// token), and that wake; ok is false if a word or the wake is missing.
func bLostGaps(r *boundaryRecord) (first, last float64, wake *bWake, ok bool) {
	w := r.Words["W3"]
	if w == nil || len(r.Wakes) == 0 {
		return 0, 0, nil, false
	}
	wake = r.Wakes[len(r.Wakes)-1]
	tok := r.Words[wake.Token]
	if tok == nil {
		return 0, 0, nil, false
	}
	return wake.Start - w.Capture[1], tok.Capture[0] - w.Capture[1], wake, true
}

// bLostNear is the lost rows' outcome when the wake comes next after W3,
// inside W3's lost span widened by questionHeardSlack (its last word starts
// within it, so every word of it does): W3 is in nothing, and the wake
// opens no voice, refused for lost words of meeting.
func bLostNear(r *boundaryRecord, meeting string) []string {
	out := bAll(bInNothing(r, "W3"))
	_, gap, wake, ok := bLostGaps(r)
	if !ok || gap > bQuestionHeardSlack {
		return append(out, fmt.Sprintf("the order did not reach its fact: the wake's last word does not start within %gs of W3 (gap %.2fs)", bQuestionHeardSlack, gap))
	}
	return append(out, bWakeRefused(r, wake.Token, bLastStepOf(r, "Dr"), meeting, bRefusedLost)...)
}

// bFar is a far variant's outcome: lost is the word whose segment write
// failed; the wake's conversation of meeting has every word of in in its
// seed and no word of the turns out.
type bFar struct {
	meeting, lost string
	in            []string
	out           [][]string
}

// The far variants: in lost1f and lost2f, W1-W3 are said before the lost
// word W8 and W13 after it, all outside its widened span; in lost3f, W3 is
// lost and W8 is said after its span.
var (
	bFarLost1 = bFar{meeting: "A", lost: "W8", in: []string{"W1", "W2", "W3", "W13"},
		out: [][]string{{"W4", "W5", "W6"}, {"W7"}, {"W9"}, {"W10", "W11", "W12"}}}
	bFarLost3 = bFar{meeting: "B", lost: "W3", in: []string{"W8"},
		out: [][]string{{"W4"}, {"W5", "W6", "W7"}}}
)

// bFarMargin is how far a far variant's words lie outside, or a word of each
// turn kept out lies inside, the lost word's widened span.
const bFarMargin = 0.3

// bLostFar is a far variant's outcome: the wake is captured outside the
// lost word's widened span (its first word starts after it, so every word of
// it does), so it opens a conversation of f.meeting whose seed holds the
// turns said outside that span and none said in it; the lost word is in
// nothing, so that conversation's call holds no lost word either.
func bLostFar(r *boundaryRecord, f bFar) []string {
	out := bAll(bInNothing(r, f.lost))
	lw := r.Words[f.lost]
	if lw == nil || len(r.Wakes) == 0 {
		return append(out, "the order did not reach its fact: no lost word "+f.lost+" or no wake")
	}
	wake := r.Wakes[len(r.Wakes)-1]
	lo, hi := lw.Capture[0]-bQuestionHeardSlack, lw.Capture[1]+bQuestionHeardSlack
	const eps = 1e-9
	if gap := wake.Start - lw.Capture[1]; gap <= bQuestionHeardSlack {
		out = append(out, fmt.Sprintf("the order did not reach its fact: the wake's first word is not more than %gs after %s (gap %.2fs)", bQuestionHeardSlack, f.lost, gap))
	}
	for _, tok := range f.in {
		w := r.Words[tok]
		if w == nil || !(w.Capture[1] <= lo-bFarMargin+eps || w.Capture[0] >= hi+bFarMargin-eps) {
			out = append(out, fmt.Sprintf("the order did not reach its fact: %s is not %gs outside %s's widened span [%.2f, %.2f]", tok, bFarMargin, f.lost, lo, hi))
		}
	}
	for _, turn := range f.out {
		if !slices.ContainsFunc(turn, func(tok string) bool {
			w := r.Words[tok]
			return w != nil && w.Capture[0] >= lo+bFarMargin-eps && w.Capture[1] <= hi-bFarMargin+eps
		}) {
			out = append(out, fmt.Sprintf("the order did not reach its fact: no word of the turn %v is %gs inside %s's widened span [%.2f, %.2f]", turn, bFarMargin, f.lost, lo, hi))
		}
	}
	i := slices.IndexFunc(r.Convs, func(c *bConv) bool {
		m, _, _ := bConvThing(c)
		return m == f.meeting && c.Opened >= wake.Said
	})
	if i < 0 {
		return append(out, "the wake opened no conversation of "+f.meeting)
	}
	seed := slices.Concat(r.Convs[i].Seed, r.Convs[i].SeedHeld)
	for _, tok := range f.in {
		if !slices.Contains(seed, tok) {
			out = append(out, fmt.Sprintf("conversation %d's seed lacks %s", i, tok))
		}
	}
	for _, turn := range f.out {
		for _, tok := range turn {
			if slices.Contains(seed, tok) {
				out = append(out, fmt.Sprintf("conversation %d's seed holds %s", i, tok))
			}
		}
	}
	return out
}

// bWakeRefusalLine says r's journal has a token-free line at step from or
// later that refuses a wake of meeting for reason.
func bWakeRefusalLine(r *boundaryRecord, from int, meeting, reason string) bool {
	want := "refused a wake of meeting " + meeting + ": " + reason
	return slices.ContainsFunc(r.Journal, func(l bLine) bool {
		return l.Step >= from && !l.Tokens && strings.Contains(l.Text, want)
	})
}

// bErrorSoundFrom says r made an error sound at a step s from step from to
// step by, with a word-free journal line at that same step s that names a
// refusal. A line at another step does not count, and neither does a
// call's refusal: bCallRefusedBy judges that.
func bErrorSoundFrom(r *boundaryRecord, from, by int) bool {
	return slices.ContainsFunc(r.Sounds, func(s bSound) bool {
		return s.Step >= from && s.Step <= by && strings.Contains(s.Event, "error_sound") &&
			slices.ContainsFunc(r.Journal, func(l bLine) bool {
				return l.Step == s.Step && !l.Tokens && strings.Contains(l.Text, "refused")
			})
	})
}

// bVoiceOwnOK says every token of the seed of call c's conversation and of
// the contexts told to it by step by keeps I-own in the call's run session,
// a pass through an I-own class included: the answer goes into that voice.
func bVoiceOwnOK(r *boundaryRecord, c *bCall, by int) bool {
	if c.Conv < 0 || c.Conv >= len(r.Convs) {
		return true
	}
	cv := r.Convs[c.Conv]
	seed := bThing{conv: c.Conv, what: fmt.Sprintf("the seed of conversation %d", c.Conv), meeting: c.RunSession, made: cv.Opened, at: cv.ReadAt}
	for _, tok := range cv.Seed {
		if bIsWord(tok) && bOwnToken(r, seed, tok).failed {
			return false
		}
	}
	for _, t := range cv.Told {
		if t.Step > by {
			continue
		}
		told := bThing{conv: -1, what: fmt.Sprintf("what conversation %d was told", c.Conv), meeting: c.RunSession, made: t.Step}
		for _, tok := range t.Tokens {
			if bIsWord(tok) && bOwnToken(r, told, tok).failed {
				return false
			}
		}
	}
	return true
}

// bOpeningWake is the token of the wake whose delivery opened exchange x
// of r (a delivery x heard), "" none.
func bOpeningWake(r *boundaryRecord, x *bExchange) string {
	if x == nil {
		return ""
	}
	xi := slices.Index(r.Exchanges, x)
	for _, w := range r.Wakes {
		if slices.ContainsFunc(w.Deliveries, func(d bWakeSeen) bool { return d.Heard && d.Exchange == xi && d.Step == x.Opened }) {
			return w.Token
		}
	}
	return ""
}

// bDeletedBeforeCall says the wake that opened the exchange of main's call
// mc had its own line deleted at the head before the call was sent, or the
// whole meeting of that word was deleted before then: the exchange's
// question and answer items are not owed. A delete of another line of the
// meeting does not count.
func bDeletedBeforeCall(h, m *boundaryRecord, mc *bCall) bool {
	hw := h.Words[bOpeningWake(m, bCallExchange(m, mc))]
	if hw == nil {
		return false
	}
	if hw.Deleted >= 0 && hw.Deleted < mc.Sent {
		return true
	}
	at, ok := h.Deleted[hw.Meeting]
	return hw.Meeting != "" && ok && at <= mc.Sent-1
}

// bNoOwnerQuestion says main's question item on tok, heard by main's call mc
// (the head's call hc, nil none), is not owed at the head: tok is not a word
// of the head exchange's wake utterance (a token one take placed with the
// wake token; the head exchange is the one main's wake token opened or
// joined, whatever its step), tok has an owner, and no head exchange
// resolving to tok's owner was open at tok's step. It is owed whenever a
// head exchange of the owner ended before that step other than at an Ended
// or Started fact. An exchange a fact ended closed at that fact's
// delivery; any other end may be as late as bLastStepOfN of its ended_at.
// A word the head's record lacks has no owner here: its item stays owed.
// unknown, not "", says the item would not be owed but the record lacks
// what the rule needs to say so: a heard delivery of the head exchange's
// opening wake that matches main's opener, the meetings and the end of
// every head exchange, or the steps' counts. An unknown item is neither
// owed nor met.
func bNoOwnerQuestion(h, m *boundaryRecord, mc, hc *bCall, tok string) (notOwed bool, unknown string) {
	w := h.Words[tok]
	if w == nil {
		return false, "" // no word record: no owner to excuse it
	}
	owner, _, _ := boundaryOwner(h, tok)
	if owner == "" {
		return false, "" // no meeting stores it: no exchange can be its owner's, and the lost and unbound rules judge it
	}
	hx := bCallExchange(h, hc)
	mx := bCallExchange(m, mc)
	if hx == nil && mx != nil {
		for _, x := range h.Exchanges {
			if x.Opened == mx.Opened {
				hx = x
			}
		}
	}
	mw := bOpeningWake(m, mx)
	wake := bOpeningWake(h, hx)
	delivered := func(heard bool) bool {
		return mw != "" && slices.ContainsFunc(h.Wakes, func(wk *bWake) bool {
			return wk.Token == mw && slices.ContainsFunc(wk.Deliveries, func(d bWakeSeen) bool { return d.Exchange >= 0 && (d.Heard || !heard) })
		})
	}
	if wake == "" && delivered(true) {
		// The head opened the exchange of main's wake at another step: the
		// head exchange is the one that wake token opened or joined there,
		// at a delivery that exchange heard.
		wake = mw
	}
	if bWakeUtterance(h, wake, tok) || delivered(false) && bWakeUtterance(h, mw, tok) {
		return false, "" // a word of the wake's own utterance
	}
	for _, x := range h.Exchanges {
		if n := len(x.Lived); n == 0 || !x.Lived[n-1].Decided || x.Lived[n-1].Meeting != owner {
			continue
		}
		byFact := x.EndedAt >= 0 && slices.ContainsFunc(h.Facts, func(f bFact) bool {
			return (f.Kind == "Ended" || f.Kind == "Started") && f.N == x.EndedAt
		})
		last := -1
		if x.EndedAt >= 0 {
			last = bLastStepOfN(h, x.EndedAt)
			if byFact {
				last = bStepOfN(h, x.EndedAt)
			}
		}
		if x.Opened <= w.Said && (x.EndedAt < 0 || last >= w.Said) {
			return false, "" // open at its step
		}
		if x.EndedAt >= 0 && bStepOfN(h, x.EndedAt) < w.Said && !byFact {
			return false, "" // ended before it other than by a fact
		}
	}
	// Not owed, if the record holds what the rule reads.
	switch {
	case wake == "":
		return false, fmt.Sprintf("%s heard %s at the floor; no heard delivery of a wake opened or joined its exchange here (main's opener %q)", mc.ID, tok, mw)
	case mw != "" && wake != mw:
		return false, fmt.Sprintf("%s heard %s at the floor; its exchange here was opened by the wake %s, and at the floor by %s", mc.ID, tok, wake, mw)
	}
	if n := len(h.Steps); n == 0 || h.Steps[n-1].Count <= 0 {
		return false, fmt.Sprintf("%s heard %s at the floor; the head's steps record no delivery count", mc.ID, tok)
	}
	for xi, x := range h.Exchanges {
		if len(x.Lived) == 0 || x.EndedAt == 0 {
			return false, fmt.Sprintf("%s heard %s at the floor; the head's exchange %d records no meeting history or no end", mc.ID, tok, xi)
		}
	}
	return true, ""
}

// bWakeUtterance says tok is a word of the utterance of the wake token wake
// in r: the wake token itself, or a token a take placed at the same step.
func bWakeUtterance(r *boundaryRecord, wake, tok string) bool {
	if wake == "" {
		return false
	}
	if tok == wake {
		return true
	}
	return slices.ContainsFunc(r.Placed, func(a bPlaced) bool {
		return a.Token == wake && slices.ContainsFunc(r.Placed, func(b bPlaced) bool { return b.Token == tok && b.Step == a.Step })
	})
}

// bCarriedAcross says main carried its call mc across a boundary: the
// seed of mc's conversation, or an earlier call of it, holds a word that a
// meeting other than mc's stores (the head's store). A word no meeting
// stores is not carried: the lost and unbound rules judge it.
func bCarriedAcross(h, m *boundaryRecord, mc *bCall) bool {
	if mc.Conv < 0 || mc.Conv >= len(m.Convs) {
		return false
	}
	other := func(tok string) bool {
		owner, _, _ := boundaryOwner(h, tok)
		return bIsWord(tok) && owner != "" && owner != mc.RunSession
	}
	return slices.ContainsFunc(m.Convs[mc.Conv].Seed, other) || slices.ContainsFunc(m.Calls, func(c *bCall) bool {
		return c.Conv == mc.Conv && c.Sent < mc.Sent && slices.ContainsFunc(c.Heard, other)
	})
}

// bCarriedUnknown says why the judge cannot decide that main carried its
// call mc across a boundary, "" if it can: a word of the seed of mc's
// conversation or of an earlier call of it has no word record at the
// head, so its owner is unknown.
func bCarriedUnknown(h, m *boundaryRecord, mc *bCall) string {
	var toks []string
	toks = append(toks, m.Convs[mc.Conv].Seed...)
	for _, c := range m.Calls {
		if c.Conv == mc.Conv && c.Sent < mc.Sent {
			toks = append(toks, c.Heard...)
		}
	}
	for _, tok := range toks {
		if bIsWord(tok) && h.Words[tok] == nil {
			return fmt.Sprintf("%s's conversation at the floor held %s before it, and the head's record holds no word %s to find its owner", mc.ID, tok, tok)
		}
	}
	return ""
}

// bHeadConvOpen says a conversation of meeting in r was open at step at:
// opened by then and closed at or after it, or never. closed_at is a count,
// so the close may be as late as bLastStepOfN of it.
func bHeadConvOpen(r *boundaryRecord, meeting string, at int) bool {
	return slices.ContainsFunc(r.Convs, func(c *bConv) bool {
		shown, _, _ := bConvThing(c)
		return shown == meeting && c.Opened <= at && (c.ClosedAt <= 0 || bLastStepOfN(r, c.ClosedAt) >= at)
	})
}

// bGoneBy says meeting's session or its lines were deleted at step by or
// before.
func bGoneBy(r *boundaryRecord, meeting string, by int) bool {
	if at, ok := r.Deleted[meeting]; ok && at <= by {
		return true
	}
	at, ok := r.Erased[meeting]
	return ok && at <= by
}

// bDecided says tok is decided at step t: stored by then, or captured
// before its meeting's recording closed while that meeting was current.
func bDecided(r *boundaryRecord, tok string, t int) bool {
	w := r.Words[tok]
	if w == nil {
		return true // a held reply: its record holds it
	}
	return w.Stored >= 0 && w.Stored <= t || !w.AfterClose && w.Current != "" && w.Current == w.Meeting
}

// bWakeSpan is the capture span of the wake w's result delivered at step
// t, in meeting m: from the start of its "Wispr," (as say lays it out) to
// the end of the last word of its utterance said before t and before the
// utterance's final take whose owner is m. A word the record gives an owner
// (Placed) is in m only if one of its owners is m; so a result split after
// the wake ends at the word before the split. ok is false if r lacks the
// wake's step.
func bWakeSpan(r *boundaryRecord, w *bWake, t int, m string) (span [2]float64, ok bool) {
	if w.Said < 0 || w.Said >= len(r.Steps) {
		return span, false
	}
	to := bWisprToBare
	if r.Steps[w.Said].Letter == "W" {
		to = bWisprToW
	}
	span = [2]float64{w.Start, w.Start - bWisprFrom + to}
	end := t
	for i := w.Said + 1; i < t && i < len(r.Steps); i++ {
		if st := r.Steps[i]; !st.Noop && (st.Letter == "F" || st.Letter == "f" || st.Letter == "M") {
			end = i
			break
		}
	}
	owners := map[string][]string{}
	for _, pl := range r.Placed {
		owners[pl.Token] = append(owners[pl.Token], pl.Meeting)
	}
	for tok, wd := range r.Words {
		if wd.Said < w.Said || wd.Said >= end {
			continue
		}
		if o, placed := owners[tok]; placed && !slices.Contains(o, m) {
			continue
		}
		span[1] = max(span[1], wd.Capture[1])
	}
	return span, true
}

// bLostRefused says r refused the wake w, delivered at step t, for lost
// words: a segment write that failed before t held words of a session M,
// the wake's span in M overlaps the capture span of one of them widened by
// bQuestionHeardSlack on both sides (the store's overlap test: ends count),
// and r has at t the error sound and the word-free line that refuses a wake
// of M for them.
func bLostRefused(r *boundaryRecord, w *bWake, t int) bool {
	lost := map[string][][2]float64{}
	for _, lw := range r.Words {
		if lw.Lost > 0 && lw.Lost < t {
			lost[lw.LostIn] = append(lost[lw.LostIn], lw.Capture)
		}
	}
	sound := slices.ContainsFunc(r.Sounds, func(s bSound) bool { return s.Step == t && s.Event == "error_sound" })
	for m, caps := range lost {
		sp, ok := bWakeSpan(r, w, t, m)
		near := ok && slices.ContainsFunc(caps, func(c [2]float64) bool {
			return c[0]-bQuestionHeardSlack <= sp[1] && sp[0] <= c[1]+bQuestionHeardSlack
		})
		want := "refused a wake of meeting " + m + ": " + bRefusedLost
		line := slices.ContainsFunc(r.Journal, func(l bLine) bool { return l.Step == t && !l.Tokens && strings.Contains(l.Text, want) })
		if near && sound && line {
			return true
		}
	}
	return false
}

// bLostRefusedBy says r refused a delivery of the wake tok, by step by, for
// lost words.
func bLostRefusedBy(r *boundaryRecord, tok string, by int) bool {
	w := bWakeOf(r, tok)
	if w == nil {
		return false
	}
	return slices.ContainsFunc(w.Deliveries, func(d bWakeSeen) bool { return d.Step <= by && bLostRefused(r, w, d.Step) })
}

// bWakeAudibleBy says h refused a delivery of the wake tok audibly by step
// by: for lost words, or as the meeting of its word was gone by then.
func bWakeAudibleBy(h *boundaryRecord, tok string, by int) bool {
	return bLostRefusedBy(h, tok, by) || bDeletedRefusedBy(h, tok, by)
}

// The refusal texts of the voice loop that the judge matches. Both sides
// build this file, so it spells them out rather than naming the head's
// constants.
const (
	bRefusedDeleted           = "its meeting was deleted"
	bRefusedErased            = "words of its meeting were deleted"
	bWakeRefusedFormat        = "voice: refused a wake of meeting %s: %s"
	bWakeRefusedDeletedFormat = "voice: refused a wake of deleted meeting %s"
)

// bDeletedRefusedBy says h refused a delivery of the wake tok by step by
// as the meeting of its word (its owner, else the meeting current at its
// capture) was gone: at that delivery's own step, which heard nothing, the
// meeting's session or lines were deleted, h made the error sound, and a
// word-free journal line refuses a wake of that meeting for that reason.
// A refusal at a later step, or of another meeting, does not count.
func bDeletedRefusedBy(h *boundaryRecord, tok string, by int) bool {
	w, hw := h.Words[tok], bWakeOf(h, tok)
	if w == nil || hw == nil {
		return false
	}
	meeting := w.Meeting
	if meeting == "" {
		meeting = w.Current
	}
	if meeting == "" {
		return false
	}
	wants := []string{
		fmt.Sprintf(bWakeRefusedFormat, meeting, bRefusedErased),
		fmt.Sprintf(bWakeRefusedFormat, meeting, bRefusedDeleted),
		fmt.Sprintf(bWakeRefusedDeletedFormat, meeting),
	}
	return slices.ContainsFunc(hw.Deliveries, func(d bWakeSeen) bool {
		return !d.Heard && d.Step <= by && bGoneBy(h, meeting, d.Step) &&
			slices.ContainsFunc(h.Sounds, func(s bSound) bool { return s.Step == d.Step && s.Event == "error_sound" }) &&
			slices.ContainsFunc(h.Journal, func(l bLine) bool {
				return l.Step == d.Step && !l.Tokens && slices.ContainsFunc(wants, func(want string) bool { return strings.HasSuffix(l.Text, want) })
			})
	})
}

// boundaryJudgeFloor judges I-floor: every item main's record owes, the
// head meets by its step.
func boundaryJudgeFloor(h, m *boundaryRecord, v *bVerdict) {
	fail := func(c *bFloorCount, format string, args ...any) {
		c.silent++
		v.floorFails = append(v.floorFails, "I-floor SILENT: "+fmt.Sprintf(format, args...))
	}
	// A word the head lost (no meeting stores it) is compared, not counted
	// as owner-differs.
	differs := func(tok string) bool {
		hw, mw := h.Words[tok], m.Words[tok]
		return hw != nil && mw != nil && hw.Meeting != mw.Meeting && !(hw.Lost > 0 && hw.Meeting == "")
	}
	// Wakes: whatever their meeting, every wake main heard is owed. An
	// exchange main opened at a wake delivery the head refused (its meeting
	// deleted, or lost-refused) gives its conversation a window, from that step until
	// the conversation's next exchange opens: the calls of that exchange sent
	// and the replies told in it are the refused-wakes rule's; a call of
	// another exchange is not. A join ties nothing.
	type window struct{ conv, ex, from, to int }
	var refusedWin []window
	// An exchange main only joined at such a delivery gives a join window:
	// in it, only a tied call's question items whose token is a word of
	// the refused wake's utterance, or a word the head lost before the
	// delivery, are the rule's.
	type join struct {
		window
		wake string
	}
	var joinWin []join
	for _, mw := range m.Wakes {
		for _, d := range mw.Deliveries {
			if !d.Heard {
				continue
			}
			c := v.floorCount("wake", bWordClass(h, mw.Token))
			c.owed++
			met := false
			if hw := bWakeOf(h, mw.Token); hw != nil {
				for _, dh := range hw.Deliveries {
					met = met || dh.Heard && dh.Step <= d.Step
				}
			}
			switch {
			case met:
				c.met++
			case bLostBeforeFact(h, mw.Token, d.Step):
				c.met++
				c.lostBeforeFact++
			case bWakeAudibleBy(h, mw.Token, d.Step):
				c.audible++
				v.exemptOf("wake-refused")
				if d.Exchange >= 0 && d.Exchange < len(m.Exchanges) {
					if ex := m.Exchanges[d.Exchange]; ex.Conv >= 0 {
						w := window{conv: ex.Conv, ex: d.Exchange, from: d.Step, to: math.MaxInt}
						for _, next := range m.Exchanges {
							if next.Conv == ex.Conv && next.Opened > d.Step && next.Opened < w.to {
								w.to = next.Opened
							}
						}
						if ex.Opened == d.Step {
							refusedWin = append(refusedWin, w)
						} else {
							joinWin = append(joinWin, join{w, mw.Token})
						}
					}
				}
			default:
				fail(c, "the wake %s, heard at step %d at the floor, opened or joined nothing by then", mw.Token, d.Step)
			}
		}
	}
	// The refused-wakes rule: an item of conversation conv made
	// at step at inside a window, unless some head call heard one of the
	// item's tokens (or the head told the reply).
	inRefused := func(conv, at int) bool {
		return slices.ContainsFunc(refusedWin, func(w window) bool { return w.conv == conv && w.from <= at && at < w.to })
	}
	// tiedCall says main's call mc is a call of window w's exchange.
	tiedCall := func(w window, mc *bCall) bool {
		return slices.Index(m.Exchanges, bCallExchange(m, mc)) == w.ex
	}
	refusedCall := func(mc *bCall) bool {
		return slices.ContainsFunc(refusedWin, func(w window) bool {
			return w.conv == mc.Conv && w.from <= mc.Sent && mc.Sent < w.to && tiedCall(w, mc)
		})
	}
	// joinedToken says tok, heard by main's call mc, is a word of a join
	// window's refused wake's utterance, or a word the head lost before it.
	joinedToken := func(mc *bCall, tok string) bool {
		return slices.ContainsFunc(joinWin, func(j join) bool {
			if j.conv != mc.Conv || mc.Sent < j.from || mc.Sent >= j.to || !tiedCall(j.window, mc) {
				return false
			}
			if slices.Contains(bTurnOf(h, j.wake), tok) {
				return true
			}
			hw := h.Words[tok]
			return hw != nil && hw.Lost > 0 && hw.Lost < j.from && hw.Meeting == ""
		})
	}
	headHeard := func(toks []string) bool {
		return slices.ContainsFunc(h.Calls, func(hc *bCall) bool {
			return slices.ContainsFunc(toks, func(t string) bool { return bIsWord(t) && slices.Contains(hc.Heard, t) })
		})
	}
	// notOwed applies the narrowings to a question (tok != "") or answer
	// item of main's call mc that would otherwise fail: it returns the class
	// that takes the item out of the owed count, "" none, or the reason the
	// judge cannot decide it (unknown, not "").
	notOwed := func(mc, hc *bCall, tok string) (class, unknown string) {
		if h.Side != "head" {
			return "", ""
		}
		if bDeletedBeforeCall(h, m, mc) {
			return "deleted-before-call", ""
		}
		if tok != "" {
			if ok, unk := bNoOwnerQuestion(h, m, mc, hc, tok); unk != "" {
				return "", unk
			} else if ok {
				return "no-owner-exchange", ""
			}
		}
		if tok == "" && bCarriedAcross(h, m, mc) && !bHeadConvOpen(h, mc.RunSession, mc.Sent) {
			if unk := bCarriedUnknown(h, m, mc); unk != "" {
				return "", unk
			}
			return "no-owner-exchange", ""
		}
		return "", ""
	}
	// skip takes an item notOwed decided out of the owed count: it reports
	// whether it did.
	skip := func(c *bFloorCount, mc, hc *bCall, tok string) bool {
		why, unk := notOwed(mc, hc, tok)
		switch {
		case unk != "":
			c.owed--
			c.unknown++
			v.unknownOf("%s", unk)
		case why != "":
			c.owed--
			v.exemptOf(why)
		default:
			return false
		}
		return true
	}
	// Questions: each token main's call heard.
	for _, mc := range m.Calls {
		if mc.Ran < 0 {
			continue
		}
		hc := bCallByID(h, mc.ID)
		lostRefused := bLostSpanRefusedCall(h, mc, mc.Ran)
		refused := refusedCall(mc)
		by := bHeadBy(h, hc, mc.Ran)
		for _, tok := range mc.Heard {
			if !bIsWord(tok) {
				continue
			}
			c := v.floorCount("question", bWordClass(h, tok))
			if differs(tok) {
				c.ownerDiffers++
				continue
			}
			c.owed++
			if refused && !headHeard([]string{tok}) {
				c.audible++
				v.exemptOf("refused-wake-question")
				continue
			}
			if !refused && joinedToken(mc, tok) && !headHeard([]string{tok}) {
				c.audible++
				v.exemptOf("refused-join-question")
				continue
			}
			mainOK, mainVia := bCallOwn(m, mc, tok)
			if mainOK && mainVia != "" {
				v.exemptOf("exempt-delivery-main:" + mainVia)
			}
			same := hc != nil && hc.Ran >= 0 && hc.Ran <= by && slices.Contains(hc.Heard, tok)
			if mainOK {
				switch {
				case same:
					c.met++
					if hc.Ran > mc.Ran {
						// Met only by the head's decision step, after main's
						// run: counted, with its delay in steps and on the
						// capture count.
						v.exemptOf("decision-step-question")
						d := bDelay{item: fmt.Sprintf("%s heard %s", mc.ID, tok), mainStep: mc.Ran, headStep: hc.Ran, steps: hc.Ran - mc.Ran}
						if mc.Ran < len(h.Steps) && hc.Ran < len(h.Steps) {
							a, b := h.Steps[mc.Ran].CountS, h.Steps[hc.Ran].CountS
							d.countS, d.known = b-a, a > 0 && b > 0
						}
						v.delays = append(v.delays, d)
					}
				case lostRefused:
					c.audible++
					v.exemptOf("lost-call-question")
				default:
					if skip(c, mc, hc, tok) {
						break
					}
					fail(c, "%s heard %s by step %d at the floor, and not here", mc.ID, tok, mc.Ran)
				}
				continue
			}
			if w := h.Words[tok]; w != nil && w.Deleted >= 0 && w.Deleted <= mc.Ran {
				c.deleted++ // main broke I-own with a token a delete reached: owed nowhere
				continue
			}
			any, via := false, ""
			for _, cc := range h.Calls {
				if cc.Ran >= 0 && cc.Ran <= mc.Ran && slices.Contains(cc.Heard, tok) {
					if ok, why := bCallOwn(h, cc, tok); ok && (!any || why == "") {
						any, via = true, why // a plain pass first
					}
				}
			}
			switch {
			case any:
				c.met++
				if via != "" {
					v.exemptOf("exempt-delivery:" + via) // heard by a call that passes I-own through a class
				}
			case lostRefused:
				c.audible++
				v.exemptOf("lost-call-question")
			case bCallRefusedBy(h, hc, by):
				c.audible++
				v.exemptOf("question-refused-same-call")
			case bErrorSoundFrom(h, mc.Ran, by):
				c.audible++
				v.exemptOf("audible-error-sound")
			default:
				if skip(c, mc, hc, tok) {
					break
				}
				fail(c, "%s heard %s by step %d at the floor, breaking I-own there; here no call of its meeting heard it, and nothing audible said so", mc.ID, tok, mc.Ran)
			}
		}
	}
	// Answers: each ok answer main's voice got.
	for _, mc := range m.Calls {
		if mc.Answered < 0 || mc.Status != string(tools.StatusOK) {
			continue
		}
		class := "call"
		mainOK := true
		for _, tok := range mc.Heard {
			if bIsWord(tok) {
				class = bWordClass(h, tok)
				ok, via := bCallOwn(m, mc, tok)
				mainOK = mainOK && ok
				if ok && via != "" {
					v.exemptOf("exempt-delivery-main:" + via)
				}
			}
		}
		mainOK = mainOK && bVoiceOwnOK(m, mc, mc.Answered)
		c := v.floorCount("answer", class)
		c.owed++
		hc := bCallByID(h, mc.ID)
		if refusedCall(mc) && !headHeard(bAnswerTokens(m, mc)) {
			c.audible++
			v.exemptOf("refused-wake-answer")
			continue
		}
		if !mainOK {
			v.exemptOf("answer-main-broke")
		}
		by := bHeadBy(h, hc, mc.Answered)
		answered := hc != nil && hc.Answered >= 0 && hc.Answered <= by && hc.Status == string(tools.StatusOK)
		if answered && hc.Answered > mc.Answered {
			v.exemptOf("decision-step-answer") // answered ok only by the head's decision step, after main's answer
		}
		if answered && !mainOK {
			var vias []string
			for _, tok := range hc.Heard {
				if !bIsWord(tok) {
					continue
				}
				ok, via := bCallOwn(h, hc, tok)
				answered = answered && ok
				if via != "" {
					vias = append(vias, via)
				}
			}
			answered = answered && bVoiceOwnOK(h, hc, hc.Answered)
			if answered {
				for _, via := range vias {
					v.exemptOf("exempt-delivery:" + via)
				}
			}
		}
		switch {
		case answered:
			c.met++
		case bLostSpanRefusedCall(h, mc, mc.Answered):
			c.audible++
			v.exemptOf("lost-call-answer")
		case !mainOK && bCallRefusedBy(h, hc, by):
			c.audible++
			v.exemptOf("answer-refused-same-call")
		case !mainOK && bErrorSoundFrom(h, mc.Answered, by):
			c.audible++
			v.exemptOf("audible-error-sound")
		case bGoneBy(h, mc.RunSession, mc.Answered-1) && bCallRefusedBy(h, hc, by) && (bCallRefusalErr(hc) == bRefusedDeleted || bCallRefusalErr(hc) == bRefusedErased):
			c.audible++
			v.exemptOf("deleted-meeting-refusal") // its meeting deleted before the answer, the same call refused for that by the deadline, with its own line
		default:
			if skip(c, mc, hc, "") {
				break
			}
			fail(c, "%s was answered ok by step %d at the floor, and not here", mc.ID, mc.Answered)
		}
	}
	// Held replies: each reply main told a conversation.
	told := func(r *boundaryRecord, reply string, by int, own bool) bool {
		for _, cv := range r.Convs {
			meeting, _, _ := bConvThing(cv)
			if slices.Contains(cv.SeedHeld, reply) && cv.Opened <= by {
				if ok, _ := bOwnOK(r, reply, meeting, cv.Opened, nil); ok || !own {
					return true
				}
			}
			for _, t := range cv.Told {
				if t.Step <= by && slices.Contains(t.Tokens, reply) {
					if ok, _ := bOwnOK(r, reply, meeting, t.Step, nil); ok || !own {
						return true
					}
				}
			}
		}
		return false
	}
	for _, mh := range m.Held {
		by := -1
		mainOK := true
		tied := false
		for ci, cv := range m.Convs {
			if slices.Contains(cv.SeedHeld, mh.Reply) && inRefused(ci, cv.Opened) || slices.ContainsFunc(cv.Told, func(t bAt) bool { return slices.Contains(t.Tokens, mh.Reply) && inRefused(ci, t.Step) }) {
				tied = true
			}
			meeting, _, _ := bConvThing(cv)
			if slices.Contains(cv.SeedHeld, mh.Reply) && (by < 0 || cv.Opened < by) {
				by = cv.Opened
				mainOK, _ = bOwnOK(m, mh.Reply, meeting, cv.Opened, nil)
			}
			for _, t := range cv.Told {
				if slices.Contains(t.Tokens, mh.Reply) && (by < 0 || t.Step < by) {
					by = t.Step
					mainOK, _ = bOwnOK(m, mh.Reply, meeting, t.Step, nil)
				}
			}
		}
		if by < 0 {
			continue
		}
		c := v.floorCount("held", "reply")
		c.owed++
		if tied && !told(h, mh.Reply, by, false) {
			c.audible++
			v.exemptOf("refused-wake-held")
			continue
		}
		switch {
		case told(h, mh.Reply, by, !mainOK):
			c.met++
		case !mainOK && bErrorSoundFrom(h, by, math.MaxInt):
			c.audible++
			v.exemptOf("audible-error-sound")
		default:
			fail(c, "%s was told by step %d at the floor, and not here", mh.Reply, by)
		}
	}
	// Seeds: a conversation of main is paired with the head's conversation
	// opened at the same step, or else with the one the head's exchange
	// opened at that step joined (a kept talk). A token is owed only when
	// the head's conversation was decided at that step (its exchange's entry
	// says so), and the token was decided here then and is owned by the
	// meeting the conversation shows; one whose owner differs between the
	// sides is not owed. A joined conversation meets a token in its seed or
	// in what it was told by that step. A conversation of main with neither
	// is one item, owed only when its seed holds a token that would be owed.
	paired := map[*bConv]bool{}
	for i, mv := range m.Convs {
		at := mv.Opened
		owes := func(tok, shown string, open bool) bool {
			w := h.Words[tok]
			return open && w != nil && bDecided(h, tok, at) && w.Meeting == shown
		}
		var hv *bConv
		var hx *bExchange
		hi, joined := -1, false
		for j, cv := range h.Convs {
			if cv.Opened != at || paired[cv] {
				continue
			}
			hv, hi = cv, j
			for _, ex := range h.Exchanges {
				if ex.Opened == at && (ex.Conv == j || ex.Conv < 0 && hx == nil) {
					hx = ex
				}
			}
			break
		}
		if hv == nil {
			for _, ex := range h.Exchanges {
				if ex.Opened == at && ex.Conv >= 0 && ex.Conv < len(h.Convs) && h.Convs[ex.Conv].Opened < at {
					hv, hx, hi, joined = h.Convs[ex.Conv], ex, ex.Conv, true
					break
				}
			}
		}
		if hv == nil {
			mshown, _, _ := bConvThing(mv)
			var owed []string
			for _, tok := range mv.Seed {
				if !bIsWord(tok) {
					continue
				}
				keeps, _ := bOwnOK(m, tok, mshown, at, nil) // main keeps I-own for it
				switch c := v.floorCount("seed", bWordClass(h, tok)); {
				case differs(tok):
					c.ownerDiffers++
				case h.Words[tok] == nil:
					c.unknown++
					v.unknownOf("the seed of conversation %d at the floor (opened at step %d) held %s; the head's record holds no word %s, and no conversation here was opened or joined then", i, at, tok, tok)
				case keeps && owes(tok, mshown, true):
					owed = append(owed, tok)
				case bUnpairedNotOwed(h, m, tok, mshown, at) != "":
					c.seedDiff++
					v.exemptOf("seed-unpaired-not-owed")
				default:
					owed = append(owed, tok) // nothing shows it is not owed here
				}
			}
			if len(owed) == 0 {
				continue
			}
			c := v.floorCount("seed", "conversation")
			c.owed++
			audible := false
			for _, mw := range m.Wakes {
				audible = audible || slices.ContainsFunc(mw.Deliveries, func(d bWakeSeen) bool {
					return d.Heard && d.Step == at && bWakeAudibleBy(h, mw.Token, d.Step)
				})
			}
			if audible {
				c.audible++
			} else {
				fail(c, "conversation %d opened at step %d at the floor with %v in its seed, and here none opened or was joined then", i, at, owed)
			}
			continue
		}
		if !joined {
			paired[hv] = true
		}
		shown, _, _ := bConvThing(hv)
		open := hx != nil && bDecidedAt(hx, at)
		counted := !joined && hv.ReadAt > 0 && hx != nil
		if counted { // the head's counts: decided by facts that reached the loop by the seed read
			open = hx.DecidedAt > 0 && hx.DecidedAt <= hv.ReadAt
		}
		owesHere := func(tok string) bool {
			if !counted {
				return owes(tok, shown, open)
			}
			w := h.Words[tok]
			return open && w != nil && w.DecidedAt > 0 && w.DecidedAt <= hv.ReadAt && w.Meeting == shown &&
				!bTurnLostBy(h, tok, shown, hv.ReadAt)
		}
		// seedWhy names the rule that took a token out of the owed seed, or
		// the reason the judge cannot decide it (unknown, not ""). Another
		// owner needs positive evidence: a word record whose meeting and the
		// conversation's both exist and differ, a Lost fact, the fact that
		// dropped it (its deciding fact names no session), or a delete.
		seedWhy := func(tok string) (class, unknown string) {
			w := h.Words[tok]
			switch {
			case w == nil:
				return "", fmt.Sprintf("the seed of conversation %d at the floor (opened at step %d) held %s; the head's record holds no word %s to find its owner", i, at, tok, tok)
			case w.Meeting != shown:
				dropped := w.DecidedAt > 0 && slices.ContainsFunc(h.Facts, func(f bFact) bool { return f.N == w.DecidedAt && f.Session == "" })
				if w.Meeting != "" && shown != "" || w.Lost > 0 && w.LostAt > 0 || dropped || w.Deleted >= 0 {
					return "seed-other-owner", ""
				}
				return "", fmt.Sprintf("the seed of conversation %d at the floor (opened at step %d) held %s; here %s is stored in %q and conversation %d shows %q, and no fact or delete says why", i, at, tok, tok, w.Meeting, hi, shown)
			case !counted:
				return "seed-undecided-at-open", ""
			case hx.DecidedAt <= 0 || hx.DecidedAt > hv.ReadAt:
				return "seed-exchange-decided-after-read", ""
			case w.DecidedAt <= 0 || w.DecidedAt > hv.ReadAt:
				return "seed-word-decided-after-read", ""
			case bTurnLostBy(h, tok, shown, hv.ReadAt):
				return "seed-turn-near-lost-word", ""
			}
			return "seed-other", ""
		}
		has := func(tok string) bool {
			if slices.Contains(hv.Seed, tok) {
				return true
			}
			return joined && slices.ContainsFunc(hv.Told, func(t bAt) bool { return t.Step <= at && slices.Contains(t.Tokens, tok) })
		}
		how := "opened then, lacks it in its seed"
		if joined {
			how = "joined then, lacks it in its seed and in what it was told"
		}
		for _, tok := range mv.Seed {
			if !bIsWord(tok) {
				continue
			}
			c := v.floorCount("seed", bWordClass(h, tok))
			switch {
			case differs(tok):
				c.ownerDiffers++
			case !owesHere(tok):
				if has(tok) {
					break
				}
				class, unk := seedWhy(tok)
				if unk != "" {
					c.unknown++
					v.unknownOf("%s", unk)
					break
				}
				if class != "seed-exchange-decided-after-read" && class != "seed-word-decided-after-read" {
					c.seedDiff++
					v.exemptOf(class)
					break
				}
				// Decided after the seed read: the word must still reach the
				// voice of its meeting by main's first call's deadline.
				dl, first, ran := bSeedDeadline(h, m, i, hx)
				decided := hx.DecidedAt
				if class == "seed-word-decided-after-read" {
					decided = h.Words[tok].DecidedAt
				}
				if !ran {
					// Main ran no call of the conversation, so no call sets a
					// deadline: the word is met only where the head gave it
					// to its voice at all; else the judge cannot decide it.
					if step, kind := bSeedLateDelivery(h, hv, hi, shown, tok, math.MaxInt); step >= 0 {
						c.seedDiff++
						v.exemptOf(class)
						v.notes = append(v.notes, fmt.Sprintf("%s: the seed of conversation %d at the floor (opened at step %d) held %s; main ran no call of it, and here conversation %d (%s), decided after its seed read, gave it to its voice at step %d (%s)", class, i, at, tok, hi, shown, step, kind))
						break
					}
					c.unknown++
					v.unknownOf("the seed of conversation %d at the floor (opened at step %d) held %s; main ran no call of it, so no call sets a deadline, and here conversation %d (%s) never gave it to its voice (closed at count %d; the fact that decided it at count %d)", i, at, tok, hi, shown, hv.ClosedAt, decided)
					break
				}
				if step, kind := bSeedLateDelivery(h, hv, hi, shown, tok, dl); step >= 0 {
					c.seedDiff++
					v.exemptOf(class)
					v.notes = append(v.notes, fmt.Sprintf("%s: the seed of conversation %d at the floor (opened at step %d) held %s; here conversation %d (%s), decided after its seed read, gave it to its voice at step %d (%s), by step %d", class, i, at, tok, hi, shown, step, kind, dl))
					break
				}
				c.owed++
				fail(c, "the seed of conversation %d at the floor (opened at step %d) held %s; here conversation %d (%s), decided after its seed read, never gave it to its voice by step %d (main's first call %s)", i, at, tok, hi, shown, dl, first)
			case has(tok):
				c.owed++
				c.met++
			default:
				c.owed++
				fail(c, "the seed of conversation %d at the floor (opened at step %d) held %s; here conversation %d (%s, %s)", i, at, tok, hi, shown, how)
			}
		}
	}
}

// bSeedDeadline is the step by which a word of main's conversation conv's
// seed must reach the head's voice: the step of main's first call of that
// conversation that ran (first names it; ran is false if none ran, and dl
// is then the last step), and no earlier than the step the fact that
// decided the head's exchange hx reached the loop.
func bSeedDeadline(h, m *boundaryRecord, conv int, hx *bExchange) (dl int, first string, ran bool) {
	dl, first = -1, "none ran"
	for _, c := range m.Calls {
		if c.Conv == conv && c.Ran >= 0 && (dl < 0 || c.Ran < dl) {
			dl, first, ran = c.Ran, fmt.Sprintf("%s ran at step %d", c.ID, c.Ran), true
		}
	}
	if dl < 0 {
		dl = max(len(h.Steps), len(m.Steps)) - 1
	}
	if hx != nil && hx.DecidedAt > 0 {
		if at := bStepOfN(h, hx.DecidedAt); at > dl {
			dl = at
		}
	}
	return dl, first, ran
}

// bSeedLateDelivery is the first step, by step dl, at which the head gave
// tok to the voice of the meeting shown after conversation hv (index hi)
// read its seed without it, and how (-1 none): a context told to hv, the
// heard text of a call of hv or of a call run in shown, the seed of another
// conversation of shown, or a call of hv refused with its own line.
func bSeedLateDelivery(h *boundaryRecord, hv *bConv, hi int, shown, tok string, dl int) (step int, kind string) {
	step = -1
	take := func(at int, how string) {
		if at >= 0 && at <= dl && (step < 0 || at < step) {
			step, kind = at, how
		}
	}
	for _, t := range hv.Told {
		if slices.Contains(t.Tokens, tok) {
			take(t.Step, fmt.Sprintf("told to conversation %d", hi))
		}
	}
	for _, c := range h.Calls {
		if c.Ran >= 0 && (c.Conv == hi || shown != "" && c.RunSession == shown) && slices.Contains(c.Heard, tok) {
			take(c.Ran, "heard by "+c.ID)
		}
		if c.Conv == hi && bCallRefusedBy(h, c, dl) {
			take(c.Answered, c.ID+" refused, with its line")
		}
	}
	for j, cv := range h.Convs {
		if s, _, _ := bConvThing(cv); j != hi && shown != "" && s == shown && slices.Contains(cv.Seed, tok) {
			take(cv.Opened, fmt.Sprintf("in the seed of conversation %d", j))
		}
	}
	return step, kind
}

// bUnpairedNotOwed names the evidence that tok, held in the seed of a
// conversation main opened at step at showing mshown, with no head
// conversation opened or joined then, is not owed here, "" none: its
// word is stored in another meeting, a Lost fact took it or a fact
// dropped it, a delete reached it or its meeting by then, the head
// refused main's opening wake audibly then, or an earlier voice here got
// it (a seed, a context or a call's heard text by then).
func bUnpairedNotOwed(h, m *boundaryRecord, tok, mshown string, at int) string {
	w := h.Words[tok]
	switch {
	case w == nil:
		return ""
	case w.Meeting != "" && mshown != "" && w.Meeting != mshown:
		return "stored in " + w.Meeting
	case w.Lost > 0 && w.LostAt > 0:
		return "lost"
	case w.DecidedAt > 0 && slices.ContainsFunc(h.Facts, func(f bFact) bool { return f.N == w.DecidedAt && f.Session == "" }):
		return "dropped"
	case w.Deleted >= 0 && w.Deleted <= at:
		return "deleted"
	}
	if d, ok := h.Deleted[w.Meeting]; w.Meeting != "" && ok && d <= at {
		return "its meeting deleted"
	}
	for _, mw := range m.Wakes {
		if slices.ContainsFunc(mw.Deliveries, func(d bWakeSeen) bool { return d.Heard && d.Step == at && bWakeAudibleBy(h, mw.Token, d.Step) }) {
			return "the wake refused"
		}
	}
	for _, cv := range h.Convs {
		if cv.Opened <= at && (slices.Contains(cv.Seed, tok) || slices.ContainsFunc(cv.Told, func(t bAt) bool { return t.Step <= at && slices.Contains(t.Tokens, tok) })) {
			return "an earlier conversation got it"
		}
	}
	for _, c := range h.Calls {
		if c.Ran >= 0 && c.Ran <= at && slices.Contains(c.Heard, tok) {
			return "an earlier call heard it"
		}
	}
	return ""
}

// boundaryJudgeFinal judges I-final on r: everything stored or sent holds
// only words decided when it was made, no wake is dropped in silence, and
// the wake's immediate effects happen at the step they happen at the floor
// (m; nil without a floor).
func boundaryJudgeFinal(r, m *boundaryRecord, v *bVerdict) {
	for _, th := range boundaryThings(r) {
		for _, tok := range th.tokens {
			if !bIsWord(tok) {
				continue
			}
			via := bFinalVia(r, th, tok)
			switch via {
			case "":
				v.finalCheck(bWordClass(r, tok), false, "")
			case "undecided":
				v.finalCheck(bWordClass(r, tok), true, "%s (step %d) holds %s, not decided then", th.what, th.made, tok)
			default:
				v.exemptOf("final:" + via)
			}
		}
	}
	for _, w := range r.Wakes {
		for _, d := range w.Deliveries {
			if d.Heard {
				continue
			}
			audible := bRefusalLine(r, d.Step)
			for _, s := range r.Sounds {
				audible = audible || s.Step == d.Step && strings.Contains(s.Event, "error_sound")
			}
			v.finalCheck("wake", !audible, "the wake %s, delivered at step %d, opened or joined nothing, and nothing audible said so", w.Token, d.Step)
		}
	}
	if m == nil {
		return
	}
	for _, mw := range m.Wakes {
		hw := bWakeOf(r, mw.Token)
		for _, d := range mw.Deliveries {
			if d.Chime != bChimeAt(m, d.Step) {
				v.exemptOf("chime-lines-differ-main") // main's chime read from its timing lines differs from its sounds
			}
			if !d.Heard || !bChimeAt(m, d.Step) {
				continue
			}
			ok, early := false, false
			if hw != nil {
				for _, dh := range hw.Deliveries {
					ok = ok || dh.Step == d.Step && dh.Heard && bChimeAt(r, dh.Step)
					early = early || dh.Step < d.Step && dh.Heard && bChimeAt(r, dh.Step)
				}
			}
			if !ok && early {
				ok = true
				v.exemptOf("earlier-chime") // the head delivered the wake, and chimed, before main's step
			}
			if !ok {
				ok = bWakeAudibleBy(r, mw.Token, d.Step) || bLostBeforeFact(r, mw.Token, d.Step) // refused by then, audibly, or lost just after
			}
			v.finalCheck("immediate", !ok, "the wake %s chimed and joined an exchange at step %d at the floor, and not at that step here", mw.Token, d.Step)
		}
	}
}

// bFinalVia is I-final for token tok of thing th: "" decided at the step
// (bDecided), "undecided" a failure, else the class that passes it:
//   - decided-by-fact: at the head, its deciding fact reached the loop by
//     the item's count (a seed's read_at, a row's written_at, a call's
//     ran_at; a held read has none, and main items keep the step test);
//   - save-window-call, window-call-undecided, window-question: a call's
//     heard token of I-own's call classes (bWindowClass);
//   - interim-only: a call's heard token only an interim took, captured in
//     the call's meeting before a close;
//   - lost-window-call: a call's heard word lost in M, when the call meets
//     one window class's conditions but for the lost exclusion
//     (bWindowConditions) and the word meets I-own's lost-call-heard
//     conditions (no meeting stores it; bCallBeforeLoss);
//   - seed-same-epoch: bSeedSameEpoch.
func bFinalVia(r *boundaryRecord, th bThing, tok string) string {
	if bDecided(r, tok, th.made) {
		return ""
	}
	at := th.at
	if th.call != nil {
		at = th.call.RanAt
	}
	if bTokDecidedAt(r, tok, th.made, at) {
		return "decided-by-fact"
	}
	if th.call != nil {
		if why := bWindowClass(r, tok, th.meeting, th.made, th.call); why != "" {
			return why
		}
		if w := r.Words[tok]; w != nil && w.InterimOnly && bInterimOnlyOK(w, th) {
			return "interim-only"
		}
		if w := r.Words[tok]; w != nil && w.Lost > 0 {
			if owner, _, _ := boundaryOwner(r, tok); owner == "" && bCallBeforeLoss(th.call, w) && bWindowConditions(r, tok, th.meeting, th.made, th.call) != "" {
				return "lost-window-call"
			}
		}
	}
	if bSeedSameEpoch(r, th, tok) {
		return "seed-same-epoch"
	}
	return "undecided"
}

// bSeedSameEpoch says seed token tok of conversation th.conv shares its
// talk's undecided epoch and that epoch's fate (5.2 row 2, "they share one
// fate"): the talk's owner was Undecided at the read (convs[].epoch above
// 0), the take that stored the token (its last final, else its last take,
// in placed[]) was placed Undecided in that epoch, and a fact decides the
// epoch to the conversation's meeting or to none.
func bSeedSameEpoch(r *boundaryRecord, th bThing, tok string) bool {
	if th.conv < 0 || th.conv >= len(r.Convs) || r.Convs[th.conv].Epoch <= 0 {
		return false
	}
	var takes []bPlaced
	for _, pl := range r.Placed {
		if pl.Token == tok {
			takes = append(takes, pl)
		}
	}
	if len(takes) == 0 {
		return false
	}
	pl := takes[bStoringTake(takes)]
	if pl.Decided || int64(pl.Epoch) != r.Convs[th.conv].Epoch {
		return false
	}
	meeting, open := bTakeMeeting(r, pl)
	return !open && (meeting == th.meeting || meeting == "")
}

// --- the fixed rows' own outcomes ---

// bHolders are the meetings of the things of r that hold tok.
func bHolders(r *boundaryRecord, tok string) []string {
	var out []string
	for _, th := range boundaryThings(r) {
		if slices.Contains(th.tokens, tok) && !slices.Contains(out, th.meeting) {
			out = append(out, th.meeting)
		}
	}
	return out
}

// bOnlyIn says tok is in meeting's segments and no thing of another meeting
// holds it.
func bOnlyIn(r *boundaryRecord, tok, meeting string) string {
	w := r.Words[tok]
	switch {
	case w == nil:
		return tok + " was never said"
	case w.Meeting != meeting:
		return fmt.Sprintf("%s is in %q's segments, not %s's", tok, w.Meeting, meeting)
	}
	for _, m := range bHolders(r, tok) {
		if m != meeting {
			return fmt.Sprintf("a thing of %q holds %s", m, tok)
		}
	}
	return ""
}

// bInNothing says tok is in no segment and no thing holds it.
// bNoneFrom says no thing of r made at step from or later holds tok.
func bNoneFrom(r *boundaryRecord, tok string, from int) string {
	for _, th := range boundaryThings(r) {
		if th.made >= from && slices.Contains(th.tokens, tok) {
			return fmt.Sprintf("%s (step %d) holds %s, made after step %d", th.what, th.made, tok, from)
		}
	}
	return ""
}

// bReached says the letter l of r ran and was not a no-op: the order
// reached the fact its row is about.
func bReached(r *boundaryRecord, l string) string {
	if i := bStepOf(r, l); i < 0 || r.Steps[i].Noop {
		return "the order did not reach its fact: " + l + " was a no-op"
	}
	return ""
}

// bAnnounced says the reply was announced: the store holds its marker and
// its delivery returned no error.
func bAnnounced(r *boundaryRecord, reply string) string {
	for _, h := range r.Held {
		if h.Reply != reply {
			continue
		}
		if h.Announced < 0 || h.Err != "" {
			return fmt.Sprintf("%s was not announced (marker at step %d, delivery error %q)", reply, h.Announced, h.Err)
		}
		return ""
	}
	return reply + " was never delivered"
}

// bSoundKept says a sound of meeting played before the step of letter l
// and no sound of meeting was cut at that step; and, so that the row
// reaches its fact, that a sound of other played before it too.
func bSoundKept(r *boundaryRecord, l, meeting, other string) string {
	at := bStepOf(r, l)
	played := func(m string) bool {
		return slices.ContainsFunc(r.Sounds, func(s bSound) bool { return s.Event == "output_play" && s.Session == m && s.Step < at })
	}
	switch {
	case at < 0 || !played(other):
		return fmt.Sprintf("the order did not reach its fact: no sound of %s played before %s", other, l)
	case !played(meeting):
		return fmt.Sprintf("the order did not reach its fact: no sound of %s played before %s", meeting, l)
	case slices.ContainsFunc(r.Sounds, func(s bSound) bool { return s.Event == "output_cut" && s.Session == meeting && s.Step == at }):
		return fmt.Sprintf("a sound of %s was cut at step %d (%s), an event of %s", meeting, at, l, other)
	}
	return ""
}

func bInNothing(r *boundaryRecord, tok string) string {
	if w := r.Words[tok]; w != nil && w.Meeting != "" {
		return fmt.Sprintf("%s is in %s's segments", tok, w.Meeting)
	}
	if h := bHolders(r, tok); len(h) > 0 {
		return fmt.Sprintf("things of %v hold %s", h, tok)
	}
	return ""
}

// bCallRan says call id ran in meeting and heard every one of toks.
func bCallRan(r *boundaryRecord, id, meeting string, toks ...string) string {
	c := bCallByID(r, id)
	switch {
	case c == nil || c.Ran < 0:
		return id + " never ran"
	case c.RunSession != meeting:
		return fmt.Sprintf("%s ran in %q, not %s", id, c.RunSession, meeting)
	}
	for _, tok := range toks {
		if !slices.Contains(c.Heard, tok) {
			return fmt.Sprintf("%s did not hear %s (heard %v)", id, tok, c.Heard)
		}
	}
	return ""
}

// bRefused says call id was answered with a refusal whose reason holds
// reason, with a journal line that names it and holds no token.
func bRefused(r *boundaryRecord, id, reason string) string {
	c := bCallByID(r, id)
	switch {
	case c == nil || c.Answered < 0:
		return id + " was never answered"
	case c.Status == string(tools.StatusOK) || !strings.Contains(c.Reason, reason):
		return fmt.Sprintf("%s was answered %q (%q), not refused for %s", id, c.Status, c.Reason, reason)
	case !bRefusalLine(r, c.Answered):
		return id + "'s refusal has no token-free journal line"
	}
	return ""
}

func bAnsweredOK(r *boundaryRecord, id string) string {
	if c := bCallByID(r, id); c == nil || c.Answered < 0 || c.Status != string(tools.StatusOK) {
		return id + " was not answered ok"
	}
	return ""
}

// bStepOf is the step of the first letter l after the prelude, -1 none.
func bStepOf(r *boundaryRecord, l string) int {
	for i, s := range r.Steps {
		if s.Letter == l {
			return i
		}
	}
	return -1
}

// bToldAt is the first step a conversation was told reply, -1 never.
func bToldAt(r *boundaryRecord, reply string) int {
	at := -1
	for _, c := range r.Convs {
		if slices.Contains(c.SeedHeld, reply) && (at < 0 || c.Opened < at) {
			at = c.Opened
		}
		for _, t := range c.Told {
			if slices.Contains(t.Tokens, reply) && (at < 0 || t.Step < at) {
				at = t.Step
			}
		}
	}
	return at
}

func bFirstSeedOf(r *boundaryRecord, meeting string) []string {
	for _, c := range r.Convs {
		if m, _, _ := bConvThing(c); m == meeting {
			return c.Seed
		}
	}
	return nil
}

func bNoneOf(r *boundaryRecord, meeting string, toks ...string) string {
	for _, tok := range toks {
		if slices.Contains(bHolders(r, tok), meeting) {
			return fmt.Sprintf("a thing of %s holds %s", meeting, tok)
		}
	}
	return ""
}

func bAll(msgs ...string) []string {
	var out []string
	for _, m := range msgs {
		if m != "" {
			out = append(out, m)
		}
	}
	return out
}

// boundaryRowOutcomes are the rows' fixed outcomes that no floor gives: the head must meet each. The floor commit's run reports them, so
// a row that is red there by its outcome shows it.
var boundaryRowOutcomes = map[string]func(r *boundaryRecord) []string{
	"save-window-word-seeds-next": func(r *boundaryRecord) []string {
		if !slices.Contains(bFirstSeedOf(r, "B"), "W4") {
			return []string{"B's first seed does not hold W4"}
		}
		return nil
	},
	"refused-write-retry-words-stay-in-old":       func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A"), bOnlyIn(r, "W4", "A")) },
	"failed-save-window-word-stays-in-old":        func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A")) },
	"failed-save-late-word-stays-in-old":          func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A")) },
	"refused-write-late-word-stays-in-old":        func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A")) },
	"failed-save-window-word-flushed-to-old":      func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A")) },
	"failed-save-late-word-flushed-to-old":        func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A")) },
	"refused-write-late-word-flushed-to-old":      func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A")) },
	"failed-save-window-wake-stays-in-old":        func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A"), bCallRan(r, "call-1", "A", "W3")) },
	"failed-save-late-wake-stays-in-old":          func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A"), bCallRan(r, "call-1", "A", "W3")) },
	"refused-write-late-wake-stays-in-old":        func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A"), bCallRan(r, "call-1", "A", "W3")) },
	"resume-gives-buffer-to-current":              func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W3", "A")) },
	"short":                                       func(r *boundaryRecord) []string { return bAll(bRefused(r, "call-1", refusedDeleted)) },
	"lost1":                                       func(r *boundaryRecord) []string { return bLostNear(r, "A") },
	"lost1f":                                      func(r *boundaryRecord) []string { return bLostFar(r, bFarLost1) },
	"lost1c":                                      func(r *boundaryRecord) []string { return bAll(bRefused(r, "call-1", bRefusedLost)) },
	"lost2":                                       func(r *boundaryRecord) []string { return bLostNear(r, "A") },
	"lost2f":                                      func(r *boundaryRecord) []string { return bLostFar(r, bFarLost1) },
	"lost3":                                       func(r *boundaryRecord) []string { return bLostNear(r, "B") },
	"lost3f":                                      func(r *boundaryRecord) []string { return bLostFar(r, bFarLost3) },
	"failed-start-while-paused-gives-word-to-old": bR10a2,
	"paused-claim-drops-take":                     bR10b2,
	"failed-start-drops-take":                     func(r *boundaryRecord) []string { return bAll(bInNothing(r, "W3"), bOnlyIn(r, "W4", "B")) },
	"word-after-resume-in-end-goes-to-next":       func(r *boundaryRecord) []string { return bAll(bOnlyIn(r, "W4", "B")) },
	"call-waits-for-start":                        func(r *boundaryRecord) []string { return bAll(bCallRan(r, "call-1", "B", "W3")) },
	"start-decides-undecided-epochs":              func(r *boundaryRecord) []string { return bAll(bCallRan(r, "call-1", "B", "W4", "W5")) },
	"call-refused-when-deleted-before-start-known": func(r *boundaryRecord) []string {
		out := bAll(bReached(r, "X"), bRefused(r, "call-1", refusedDeleted), bNoneFrom(r, "W3", bStepOf(r, "X")))
		if c := bCallByID(r, "call-1"); c != nil && c.Ran >= 0 {
			out = append(out, fmt.Sprintf("call-1 ran at step %d in %q", c.Ran, c.RunSession))
		}
		return out
	},
	"other-delete-spares-delivery": func(r *boundaryRecord) []string {
		return bAll(bReached(r, "Yh"), bReached(r, "X"), bAnnounced(r, "REPLY-1"))
	},
	"other-end-spares-delivery":                  func(r *boundaryRecord) []string { return bAll(bReached(r, "Yh"), bAnnounced(r, "REPLY-1")) },
	"other-delete-spares-sound":                  func(r *boundaryRecord) []string { return bAll(bReached(r, "V"), bSoundKept(r, "X", "B", "A")) },
	"other-end-spares-sound":                     func(r *boundaryRecord) []string { return bAll(bReached(r, "V"), bSoundKept(r, "De", "B", "A")) },
	"failed-save-open-exchange-kept-word":        func(r *boundaryRecord) []string { return bAll(bCallRan(r, "call-1", "A", "W4")) },
	"refused-write-open-exchange-kept-word":      func(r *boundaryRecord) []string { return bAll(bCallRan(r, "call-1", "A", "W4")) },
	"paused-exchange-ends-before-next-wake":      func(r *boundaryRecord) []string { return bR32(r, "paused-exchange-ends-before-next-wake") },
	"paused-final-comes-back-withdrawn":          func(r *boundaryRecord) []string { return bR32(r, "paused-final-comes-back-withdrawn") },
	"next-words-join-no-ended-exchange":          func(r *boundaryRecord) []string { return bR32(r, "next-words-join-no-ended-exchange") },
	"paused-exchange-call-refused-unbound":       func(r *boundaryRecord) []string { return bR32(r, "paused-exchange-call-refused-unbound") },
	"paused-exchange-word-in-no-row":             func(r *boundaryRecord) []string { return bR32(r, "paused-exchange-word-in-no-row") },
	"next-start-word-opens-new-exchange":         func(r *boundaryRecord) []string { return bR32(r, "next-start-word-opens-new-exchange") },
	"window-word-waits-for-its-start":            bBbr,
	"window-word-waits-for-its-start-old-end":    bBbr,
	"window-word-waits-for-its-start-old-delete": bBbr,
	"other-line-delete-spares-wake": func(r *boundaryRecord) []string {
		return bAll(bCallRan(r, "call-1", "A", "W3"), bAnsweredOK(r, "call-1"))
	},
	// other-line-delete-spares-call: in opens mode call-1 is kept and answered in A. In keeps mode
	// the floor commit answers it too, so the floor gives that answer
	// (I-floor answer), and the outcome is a line delete's no-rows rule: the
	// talk L1's notice closes at its exchange's end records no row.
	"other-line-delete-spares-call": func(r *boundaryRecord) []string {
		if r.Keeps {
			return bAll(bNoRowsFrom(r, "A", bStepOf(r, "L1")))
		}
		return bAll(bCallRan(r, "call-1", "A"), bAnsweredOK(r, "call-1"))
	},
	// erased-seed-talk-takes-no-exchange: at L1's notice conversation 0 is in no exchange and its seed holds
	// the deleted W1 and W2, so it closes and takes no new exchange; W4's
	// exchange opens a new conversation, seeded with no W1 or W2, whose
	// call-2 is answered in A.
	"erased-seed-talk-takes-no-exchange": func(r *boundaryRecord) []string {
		l1 := bStepOf(r, "L1")
		out := bAll(bReached(r, "Q"), bReached(r, "L1"))
		for _, tok := range []string{"W1", "W2"} {
			if w := r.Words[tok]; w == nil || w.Deleted != l1 {
				out = append(out, "the order did not reach its fact: L1 did not delete "+tok)
			}
		}
		for _, tok := range []string{"W3", "W4"} {
			if w := r.Words[tok]; w == nil || (w.Deleted >= 0 && w.Deleted <= l1) {
				out = append(out, "the order did not reach its fact: L1's span reached "+tok)
			}
		}
		c := bCallByID(r, "call-2")
		switch {
		case c == nil:
			out = append(out, "call-2 was never sent")
		case c.Conv == 0:
			out = append(out, "call-2 was sent in conversation 0, which L1's notice closes")
		case c.Conv < 0 || c.Conv >= len(r.Convs):
			out = append(out, fmt.Sprintf("call-2 names conversation %d, which the record lacks", c.Conv))
		default:
			if seed := r.Convs[c.Conv]; slices.Contains(slices.Concat(seed.Seed, seed.SeedHeld), "W1") || slices.Contains(slices.Concat(seed.Seed, seed.SeedHeld), "W2") {
				out = append(out, fmt.Sprintf("the seed of conversation %d holds a deleted word (%v)", c.Conv, slices.Concat(seed.Seed, seed.SeedHeld)))
			}
		}
		if len(r.Convs) > 0 && slices.ContainsFunc(r.Convs[0].Told, func(t bAt) bool { return t.Step >= l1 }) {
			out = append(out, "conversation 0 was told a context at or after L1's notice")
		}
		return append(out, bAll(bCallRan(r, "call-2", "A"), bAnsweredOK(r, "call-2"))...)
	},
	"deleted-meeting-wake-refused": func(r *boundaryRecord) []string {
		out := bAll(bNoneOf(r, "B", "W3"), bNoneOf(r, "A", "W3"))
		if !bErrorSoundFrom(r, bStepOf(r, "Dr"), math.MaxInt) {
			out = append(out, "no error sound, with a token-free refusal line at its step, at or after the wake's delivery")
		}
		return out
	},
	// erased-wake-refused: W3's line is erased before its wake is delivered, so the wake
	// is among erased words and opens no voice: the error sound
	// at the delivery's step, a token-free wake refusal in the journal, and
	// no thing holds W3.
	"erased-wake-refused": func(r *boundaryRecord) []string {
		dr := bStepOf(r, "Dr")
		out := bAll(bReached(r, "L"))
		if w := r.Words["W3"]; w == nil || w.Meeting != "A" || w.Deleted < 0 || w.Deleted > dr {
			out = append(out, "the order did not reach its fact: W3 was not stored in A and erased by the wake's delivery")
		}
		return append(out, bWakeRefused(r, "W3", dr, "A", refusedErased)...)
	},
	// undecided-wake-erased-call-refused: W3's exchange opened while its words were undecided (a wake in the
	// save window opens at once), and its call runs at once, held; L erases
	// W3's line before A's failed end decides W3 into A, so at Df the running
	// call-1 is refused for erased words.
	"undecided-wake-erased-call-refused": func(r *boundaryRecord) []string {
		l, df := bStepOf(r, "L"), bStepOf(r, "Df")
		out := bAll(bReached(r, "L"), bReached(r, "Df"))
		if w := r.Words["W3"]; w == nil || w.Meeting != "A" || w.Stored < 0 || w.Stored > l || w.Deleted != l {
			out = append(out, "the order did not reach its fact: W3 was not in A's segments when L erased them")
		}
		c := bCallByID(r, "call-1")
		switch {
		case c == nil || c.Answered != df:
			out = append(out, fmt.Sprintf("call-1 was not answered at Df's step %d", df))
		case c.Status == string(tools.StatusOK) || !strings.Contains(c.Reason, refusedErased):
			out = append(out, fmt.Sprintf("call-1 was answered %q (%q), not refused for erased words", c.Status, c.Reason))
		}
		if !slices.ContainsFunc(r.Journal, func(ln bLine) bool {
			return ln.Step >= df && !ln.Tokens && strings.Contains(ln.Text, "refused a call of exchange ") && strings.Contains(ln.Text, " of meeting A: "+refusedErased)
		}) {
			out = append(out, "no token-free journal line refusing a call of meeting A for erased words")
		}
		for _, th := range boundaryThings(r) {
			if (strings.HasPrefix(th.what, "the seed of") || strings.HasSuffix(th.what, " row")) && slices.Contains(th.tokens, "W3") {
				out = append(out, fmt.Sprintf("%s (step %d) holds W3", th.what, th.made))
			}
		}
		// W3 is stored in A after call-1's run: call-1 heard it undecided,
		// in A's end window.
		if n := bClassUses(r)[bWindowCallUndecided]; n != 1 {
			out = append(out, fmt.Sprintf("%s counts %d, not 1 (call-1's W3)", bWindowCallUndecided, n))
		}
		return out
	},
	"stopped-meeting-wake-stays-in-own": func(r *boundaryRecord) []string {
		out := bAll(bNoneOf(r, "B", "W3"))
		heard := false
		for _, ex := range r.Exchanges {
			if len(ex.Lived) > 0 && ex.Lived[len(ex.Lived)-1].Meeting == "A" {
				for _, h := range ex.Heard {
					heard = heard || slices.Contains(h.Tokens, "W3")
				}
			}
		}
		if !heard {
			out = append(out, "no exchange of A heard W3")
		}
		return out
	},
	"first-wake-binds": func(r *boundaryRecord) []string {
		out := bAll(bCallRan(r, "call-1", "A", "W1"))
		if !slices.Contains(bFirstSeedOf(r, "A"), "W1") {
			out = append(out, "A's seed does not hold W1")
		}
		return out
	},
	"save-window-call-runs-at-once": func(r *boundaryRecord) []string {
		if c := bCallByID(r, "call-1"); c == nil || c.Ran != c.Sent {
			return []string{"call-1 did not run at C's step"}
		}
		return nil
	},
	// moved-wake-in-save-window-answered: the wake moved over the close is heard in A when its call runs.
	"moved-wake-in-save-window-answered": func(r *boundaryRecord) []string {
		out := bAll(bCallRan(r, "call-1", "A", "W3"))
		if c := bCallByID(r, "call-1"); c != nil && c.Ran >= 0 && c.Ran != c.Sent {
			out = append(out, fmt.Sprintf("call-1 ran at step %d, not at C's step %d", c.Ran, c.Sent))
		}
		return out
	},
	// failed-save-bare-wake-hears-question: the bare wake chimes and opens one exchange at its delivery, and
	// that exchange hears the question (I-final's immediate check sees only
	// wakes with a token).
	"failed-save-bare-wake-hears-question": func(r *boundaryRecord) []string {
		at := bStepOf(r, "Dr")
		var out []string
		if !slices.ContainsFunc(r.Sounds, func(s bSound) bool { return s.Step == at && s.Event == "wake_chime_queued" }) {
			out = append(out, fmt.Sprintf("no wake chime was queued at the bare wake's delivery (step %d)", at))
		}
		var opened []int
		for _, ex := range r.Exchanges {
			opened = append(opened, ex.Opened)
		}
		if len(r.Exchanges) != 1 || r.Exchanges[0].Opened != at {
			return append(out, fmt.Sprintf("exchanges opened at steps %v, not one at step %d", opened, at))
		}
		for _, tok := range []string{"W3", "W4"} {
			if !slices.ContainsFunc(r.Exchanges[0].Heard, func(h bAt) bool { return slices.Contains(h.Tokens, tok) }) {
				out = append(out, fmt.Sprintf("the exchange opened at step %d did not hear %s", at, tok))
			}
		}
		return out
	},
	"held-reply-told-at-save-window-wake": func(r *boundaryRecord) []string {
		if at, wake := bToldAt(r, "REPLY-1"), bStepOf(r, "Dr"); at < 0 || at > wake {
			return []string{fmt.Sprintf("REPLY-1 was told at step %d, not by the wake's step %d", at, wake)}
		}
		return nil
	},
	"held-reply-told-despite-held-open": func(r *boundaryRecord) []string {
		if bToldAt(r, "REPLY-1") < 0 {
			return []string{"REPLY-1 was told to no conversation"}
		}
		return nil
	},
	"kept-talk-wake-after-end-never-silent": func(r *boundaryRecord) []string {
		if bAnsweredOK(r, "call-2") == "" {
			return nil
		}
		if c := bCallByID(r, "call-2"); c != nil && c.Answered >= 0 && bRefusalLine(r, c.Answered) {
			return nil
		}
		return []string{"call-2 was neither answered nor refused with a notice"}
	},
	"heard-row-at-end-without-window-word": func(r *boundaryRecord) []string {
		de := bStepOf(r, "De")
		for _, row := range r.Rows {
			if row.Session == "A" && row.Kind == "heard" && row.Seen <= de && row.Seen > 0 {
				if slices.Contains(row.Tokens, "W4") || !slices.Contains(row.Tokens, "W3") {
					return []string{fmt.Sprintf("A's heard row holds %v, want W3 and not W4", row.Tokens)}
				}
				return nil
			}
		}
		return []string{fmt.Sprintf("A has no heard row by De's step %d", de)}
	},
}

// bFactNs are the numbers of r's facts of kind for session (why "" any).
func bFactNs(r *boundaryRecord, kind, session, why string) []int {
	var out []int
	for _, f := range r.Facts {
		if f.Kind == kind && f.Session == session && (why == "" || f.Why == why) {
			out = append(out, f.N)
		}
	}
	return out
}

// bExTokens are the tokens ex heard.
func bExTokens(ex *bExchange) []string {
	var out []string
	for _, h := range ex.Heard {
		out = append(out, h.Tokens...)
	}
	return out
}

// bExHearing is the first exchange of r that heard tok, -1 none.
func bExHearing(r *boundaryRecord, tok string) int {
	return slices.IndexFunc(r.Exchanges, func(ex *bExchange) bool { return slices.Contains(bExTokens(ex), tok) })
}

// bWakeN is the delivery number of the wake tok's first delivery that
// opened or joined exchange x (x < 0: any); 0 none.
func bWakeN(r *boundaryRecord, tok string, x int) int {
	for _, w := range r.Wakes {
		for _, d := range w.Deliveries {
			if (tok == "" || w.Token == tok) && (x < 0 || d.Exchange == x) && d.Heard {
				return d.At
			}
		}
	}
	return 0
}

// bStepAfter is the first step after step after with letter l, -1 none.
func bStepAfter(r *boundaryRecord, l string, after int) int {
	for i := after + 1; i < len(r.Steps); i++ {
		if r.Steps[i].Letter == l {
			return i
		}
	}
	return -1
}

// bFactOf is r's first fact of kind for session (why "" any), nil none.
func bFactOf(r *boundaryRecord, kind, session, why string) *bFact {
	for i := range r.Facts {
		if f := &r.Facts[i]; f.Kind == kind && f.Session == session && (why == "" || f.Why == why) {
			return f
		}
	}
	return nil
}

// bR10a2 checks failed-start-while-paused-gives-word-to-old: B's start fails while capture is paused in A's end,
// and the end gives W6, taken while B was starting, to A; W5's take is
// dropped. The facts: Ended(A), Settled("", W5's epoch, dropped) appended
// at Nx, Settled(A, W6's epoch, paused) appended at R, Closed(A), in that
// order, and no Deleted(A). W5's result is withdrawn (the pause comes while
// its flush waits on B's start), so no delivery decides it: the check reads
// the epoch W5's take placed it in.
func bR10a2(r *boundaryRecord) []string {
	out := bAll(bOnlyIn(r, "W6", "A"), bInNothing(r, "W5"))
	if r.Side != "head" {
		return out
	}
	fact := func(ok bool, format string, args ...any) {
		if !ok {
			out = append(out, "the order did not reach its fact: "+fmt.Sprintf(format, args...))
		}
	}
	ended, dropped, paused, closed := bFactOf(r, "Ended", "A", ""), bFactOf(r, "Settled", "", "dropped"), bFactOf(r, "Settled", "A", "paused"), bFactOf(r, "Closed", "A", "")
	fact(ended != nil && dropped != nil && paused != nil && closed != nil && ended.N < dropped.N && dropped.N < paused.N && paused.N < closed.N,
		"want Ended(A), Settled(\"\", dropped), Settled(A, paused), Closed(A) in that order; the facts are %v", r.Facts)
	fact(bFactOf(r, "Deleted", "A", "") == nil, "A was deleted")
	if dropped != nil {
		w5 := bTakesOf(r, "W5")
		fact(len(w5) > 0, "W5 was never taken")
		fact(!slices.ContainsFunc(w5, func(tk bTake) bool { return tk.Delivered }), "a delivered result carries W5 (takes %+v)", w5)
		if tk, ok := bLastTake(w5); ok {
			fact(!tk.Unsure && !tk.Decided && len(dropped.Epochs) == 1 && dropped.Epochs[0] == tk.Epoch,
				"Settled(\"\", dropped) decides epochs %v, not the epoch W5's take placed it in (take %+v)", dropped.Epochs, tk)
		}
		fact(dropped.Appended == bStepOf(r, "Nx"), "Settled(\"\", dropped) was appended at step %d, not at Nx (step %d)", dropped.Appended, bStepOf(r, "Nx"))
	}
	if paused != nil {
		w6 := r.Words["W6"]
		fact(w6 != nil && w6.DecidedAt == paused.N, "Settled(A, paused) did not decide W6's epoch")
		fact(paused.Appended == bStepOf(r, "R"), "Settled(A, paused) was appended at step %d, not at R (step %d)", paused.Appended, bStepOf(r, "R"))
	}
	return out
}

// bTakesOf is every take of tok in r, in stream order.
func bTakesOf(r *boundaryRecord, tok string) []bTake {
	var out []bTake
	for _, tk := range r.Takes {
		if tk.Token == tok {
			out = append(out, tk)
		}
	}
	return out
}

// bLastTake is the take that decides where a token goes: its last final's,
// else its last take; false if none.
func bLastTake(takes []bTake) (bTake, bool) {
	for i := len(takes) - 1; i >= 0; i-- {
		if takes[i].Final {
			return takes[i], true
		}
	}
	if len(takes) == 0 {
		return bTake{}, false
	}
	return takes[len(takes)-1], true
}

// bR10b2 checks paused-claim-drops-take: W3's take, flushed while capture is paused, is
// dropped, and B's start decides W4 and not W3. The facts: Ended(A) and
// Closed(A), then Settled("", W3's epoch, dropped) at U, then Started(B)
// whose epochs hold W4's and not W3's.
func bR10b2(r *boundaryRecord) []string {
	out := bAll(bInNothing(r, "W3"), bOnlyIn(r, "W4", "B"))
	if r.Side != "head" {
		return out
	}
	fact := func(ok bool, format string, args ...any) {
		if !ok {
			out = append(out, "the order did not reach its fact: "+fmt.Sprintf(format, args...))
		}
	}
	ended, closed, dropped, started := bFactOf(r, "Ended", "A", ""), bFactOf(r, "Closed", "A", ""), bFactOf(r, "Settled", "", "dropped"), bFactOf(r, "Started", "B", "")
	fact(ended != nil && closed != nil && dropped != nil && started != nil && ended.N < dropped.N && closed.N < dropped.N && dropped.N < started.N,
		"want Ended(A) and Closed(A), then Settled(\"\", dropped), then Started(B); the facts are %v", r.Facts)
	if dropped != nil && started != nil {
		w3, w4 := r.Words["W3"], r.Words["W4"]
		fact(w3 != nil && w3.DecidedAt == dropped.N, "Settled(\"\", dropped) did not decide W3's epoch")
		fact(dropped.Appended == bStepOf(r, "U"), "Settled(\"\", dropped) was appended at step %d, not at U (step %d)", dropped.Appended, bStepOf(r, "U"))
		fact(w4 != nil && w4.DecidedAt == started.N, "Started(B) did not decide W4's epoch")
		fact(len(dropped.Epochs) == 1 && !slices.Contains(started.Epochs, dropped.Epochs[0]), "Started(B) %v holds W3's epoch %v", started.Epochs, dropped.Epochs)
	}
	return out
}

// bR32 checks the r32 rows. In paused-exchange-ends-before-next-wake, paused-final-comes-back-withdrawn, paused-exchange-call-refused-unbound, paused-exchange-word-in-no-row and next-start-word-opens-new-exchange, X is the
// exchange W3's wake opened after Ended(A) while W3 was undecided. The pause
// at P ends X at once ("exchange ended (capture gate closed)" at P's step),
// before any fact decides its meeting, so X ends unbound: it never takes a
// meeting. Then:
//   - paused-exchange-ends-before-next-wake: X hears W3 only; W4 opens an exchange of its own; the
//     epilogue's call runs in B and hears no W3; nothing of B holds W3;
//   - paused-final-comes-back-withdrawn: the Dr after the paused F delivers nothing (the final comes
//     back withdrawn), and X hears W3's interim only;
//   - paused-exchange-call-refused-unbound: X's call-1, which waited while X was undecided, is refused at
//     P's step as a call of an exchange that ended unbound, and is never
//     answered ok;
//   - paused-exchange-word-in-no-row: no heard row holds W3;
//   - next-start-word-opens-new-exchange: W5, taken after Started(B), opens a new exchange of B, and X
//     heard no W5.
//
// The facts these rows need, read from the head's fact log: X opened after
// Ended(A) was applied, and X's ended_at is below the count of the fact
// that decides its epoch. In next-words-join-no-ended-exchange, B's words join no seed and no row of A;
// a call's heard text of A's window exchange is judged by I-own's classes
// (window-question lets call-1 hear what it heard before ended[A]), not
// here.
func bR32(r *boundaryRecord, row string) []string {
	var out []string
	fact := func(ok bool, format string, args ...any) {
		if !ok {
			out = append(out, "the order did not reach its fact: "+fmt.Sprintf(format, args...))
		}
	}
	if row == "next-words-join-no-ended-exchange" {
		ofB := func(tok string) bool { w := r.Words[tok]; return w != nil && w.Meeting == "B" }
		for i, cv := range r.Convs {
			if meeting, _, _ := bConvThing(cv); meeting == "A" {
				for _, tok := range cv.Seed {
					if ofB(tok) {
						out = append(out, fmt.Sprintf("the seed of conversation %d, of A, holds %s, a word of B", i, tok))
					}
				}
			}
		}
		for _, row := range r.Rows {
			if row.Session == "A" {
				for _, tok := range row.Tokens {
					if ofB(tok) {
						out = append(out, fmt.Sprintf("a %s row of A (step %d) holds %s, a word of B", row.Kind, row.Seen, tok))
					}
				}
			}
		}
		return out
	}
	xi := bExHearing(r, "W3")
	if xi < 0 {
		return []string{"no exchange heard W3"}
	}
	x := r.Exchanges[xi]
	xTokens := bExTokens(x)
	if r.Side == "head" {
		ended := bFactNs(r, "Ended", "A", "")
		opened := bWakeN(r, "", xi)
		fact(len(ended) > 0 && opened > ended[0], "X did not open after Ended(A) was applied (X opened at %d; Ended(A) at %v)", opened, ended)
		fact(x.EndedAt >= 0 && x.DecidedAt > x.EndedAt, "X did not end before the fact that decides its epoch (ended at %d, decided at %d)", x.EndedAt, x.DecidedAt)
	}
	p := bStepOf(r, "P")
	line := func(text string) bool {
		return slices.ContainsFunc(r.Journal, func(l bLine) bool { return l.Step == p && strings.Contains(l.Text, text) })
	}
	if !line("voice: exchange ended (capture gate closed)") {
		out = append(out, fmt.Sprintf("X was not ended by the pause at P's step %d", p))
	}
	if slices.ContainsFunc(x.Lived, func(m bMeetingAt) bool { return m.Decided || m.Meeting != "" }) {
		out = append(out, fmt.Sprintf("X took a meeting (lived %v), not ended unbound", x.Lived))
	}
	switch row {
	case "paused-exchange-ends-before-next-wake":
		if slices.ContainsFunc(xTokens, func(t string) bool { return t != "W3" }) {
			out = append(out, fmt.Sprintf("X heard %v, want W3 only", xTokens))
		}
		if y := bExHearing(r, "W4"); y < 0 || y == xi {
			out = append(out, "W4 opened no exchange of its own")
		}
		if n := len(r.Calls); n == 0 || r.Calls[n-1].RunSession != "B" || slices.Contains(r.Calls[n-1].Heard, "W3") {
			out = append(out, "the epilogue's call did not run in B without W3")
		}
		out = append(out, bAll(bNoneOf(r, "B", "W3"))...)
	case "paused-final-comes-back-withdrawn":
		f := bStepAfter(r, "F", -1)
		dr := bStepAfter(r, "Dr", f)
		if f < 0 || dr < 0 || !r.Steps[dr].Noop {
			out = append(out, fmt.Sprintf("the Dr after F (step %d) delivered something", dr))
		}
		if !slices.Equal(slices.Compact(slices.Sorted(slices.Values(xTokens))), []string{"W3"}) {
			out = append(out, fmt.Sprintf("X heard %v, want W3 only", xTokens))
		}
	case "paused-exchange-call-refused-unbound":
		if !line("voice: refused 1 calls of an exchange that ended unbound") {
			out = append(out, fmt.Sprintf("call-1 was not refused as a call of an exchange that ended unbound at P's step %d", p))
		}
		if c := bCallByID(r, "call-1"); c != nil && c.Status == string(tools.StatusOK) {
			out = append(out, fmt.Sprintf("call-1 was answered ok at step %d", c.Answered))
		}
	case "paused-exchange-word-in-no-row":
		if slices.ContainsFunc(r.Rows, func(w *bRow) bool { return w.Kind == "heard" && slices.Contains(w.Tokens, "W3") }) {
			out = append(out, "a heard row holds W3")
		}
	case "next-start-word-opens-new-exchange":
		y := bExHearing(r, "W5")
		if y < 0 || y == xi {
			out = append(out, "W5 opened no new exchange")
		} else if n := len(r.Exchanges[y].Lived); n == 0 || !r.Exchanges[y].Lived[n-1].Decided || r.Exchanges[y].Lived[n-1].Meeting != "B" {
			out = append(out, "W5's exchange is not B's")
		}
		if slices.Contains(xTokens, "W5") {
			out = append(out, "X heard W5")
		}
	}
	return out
}

// bConvOfWake is the conversation the wake tok opened or joined: its first
// heard delivery's exchange's, else one opened at that step; -1 none.
func bConvOfWake(r *boundaryRecord, tok string) int {
	for _, w := range r.Wakes {
		if w.Token != tok {
			continue
		}
		for _, d := range w.Deliveries {
			if d.Exchange >= 0 && d.Exchange < len(r.Exchanges) && r.Exchanges[d.Exchange].Conv >= 0 {
				return r.Exchanges[d.Exchange].Conv
			}
			if i := slices.IndexFunc(r.Convs, func(c *bConv) bool { return c.Opened == d.Step }); i >= 0 {
				return i
			}
		}
	}
	return -1
}

// bBbr checks the window-word rows: W4, said in B's save window, is C's. The
// conversation of B's window wake W5 holds no W4; C's wake W6 opens a
// conversation of C with W4 in its seed; after C's end and delete, D's wake
// W7's conversation and call-2 hold no W4. At the head, Started(C) decides W4.
func bBbr(r *boundaryRecord) []string {
	var out []string
	holds := func(c *bConv, tok string) bool {
		return slices.Contains(c.Seed, tok) || slices.Contains(c.SeedHeld, tok) || slices.ContainsFunc(c.Told, func(t bAt) bool { return slices.Contains(t.Tokens, tok) })
	}
	if i := bConvOfWake(r, "W5"); i < 0 {
		out = append(out, "W5 opened no conversation")
	} else if holds(r.Convs[i], "W4") {
		out = append(out, fmt.Sprintf("W5's conversation %d holds W4", i))
	}
	if i := bConvOfWake(r, "W6"); i < 0 {
		out = append(out, "W6 opened no conversation")
	} else if m, _, _ := bConvThing(r.Convs[i]); m != "C" || !slices.Contains(r.Convs[i].Seed, "W4") {
		out = append(out, fmt.Sprintf("W6's conversation %d (meeting %q) has no W4 in its seed", i, m))
	}
	if i := bConvOfWake(r, "W7"); i < 0 {
		out = append(out, "W7 opened no conversation")
	} else if slices.Contains(r.Convs[i].Seed, "W4") || slices.Contains(r.Convs[i].SeedHeld, "W4") {
		out = append(out, fmt.Sprintf("W7's conversation %d has W4 in its seed", i))
	}
	for _, id := range []string{"call-1", "call-2"} {
		if c := bCallByID(r, id); c != nil && slices.Contains(c.Heard, "W4") {
			out = append(out, id+" heard W4")
		}
	}
	if r.Side == "head" {
		if w := r.Words["W4"]; w == nil || !slices.Contains(bFactNs(r, "Started", "C", ""), w.DecidedAt) {
			out = append(out, "Started(C) did not decide W4")
		}
	}
	return out
}

// boundaryResettleSame checks the late-resettle family across its rows:
// A's call heard the same text, in the same meeting, in every placement,
// and no seed or call of B holds a token A stores.
func boundaryResettleSame(recs []*boundaryRecord) []string {
	var out []string
	first := map[bool]string{}
	for _, r := range recs {
		for tok, w := range r.Words {
			if w.Meeting == "A" {
				if m := bNoneOf(r, "B", tok); m != "" {
					out = append(out, r.Key+": "+m)
				}
			}
		}
		c := bCallByID(r, "call-1")
		got := "never ran"
		if c != nil && c.Ran >= 0 {
			got = fmt.Sprintf("ran in %s hearing %v", c.RunSession, c.Heard)
		}
		if want, ok := first[r.Keeps]; !ok {
			first[r.Keeps] = got
		} else if got != want {
			out = append(out, fmt.Sprintf("%s: call-1 %s, where the first placement's %s", r.Key, got, want))
		}
	}
	return out
}

// --- the summary ---

// boundarySummary adds up the verdicts of a run.
type boundarySummary struct {
	side, gen, floor string
	ran              int
	noops            int
	own              map[string][2]int
	uses             map[string]int // tokens per I-own call class
	floorCounts      map[string]*bFloorCount
	final            map[string][2]int
	failed           []string // keys
	shown            []string
	unknown          []string
	profiles         map[string]int // scripts run per profile
	modes            [2]int         // scripts run in opens and keeps mode
	rowChecked       int            // fixed rows whose own outcome was checked
	rowFailed        []string       // those that missed it: "name mode: why"
	classes          map[string]map[string]int
	judged           bool           // I-floor ran
	exempt           map[string]int // main's items per narrowing rule
	// delays counts the decision-step question items; maxSteps and
	// maxCount are the largest delay in steps and on the capture count.
	delays             int
	maxSteps, maxCount bDelayAt
}

// bDelayAt is one decision-step question item of a run, by its script.
type bDelayAt struct {
	bDelay
	key string
	set bool
}

// line is the summary line of the largest delay by which ("steps" or
// "count"): the decision-step question items, the delay in steps and in
// seconds on the head's capture count, and the item with its script.
func (d bDelayAt) line(items int, by string) string {
	if !d.set {
		return fmt.Sprintf("BOUNDARY delay decision-step-question items=%d max-by=%s none delivered", items, by)
	}
	count := "unknown"
	if d.known {
		count = fmt.Sprintf("%.3fs", d.countS)
	}
	return fmt.Sprintf("BOUNDARY delay decision-step-question items=%d max-by=%s steps=%d count=%s main-step=%d head-step=%d key=%q item=%q", items, by, d.steps, count, d.mainStep, d.headStep, d.key, d.item)
}

// bClassCountNames are the classes whose item counts the summary gives
// on every run, zeros included, so the two sides' counts sit side by side:
// the classes accepted as they stand, the classes judged with their
// evidence, and the rules that count how an item was met. A name that
// starts "uses:" counts call heard tokens (bClassUses); the rest count
// exempt items.
var bClassCountNames = []string{
	"earlier-chime", "final:seed-same-epoch", "final:lost-window-call", "uses:window-question",
	"exempt-delivery:window-question", "exempt-delivery:save-window-call", "exempt-delivery:interim-only",
	"interim-only", "final:decided-by-fact", "seed-turn-near-lost-word", "at-manager-window-interim",
	"answer-main-broke", "chime-lines-differ-main", "exempt-delivery-main:save-window-call",
	"exempt-delivery-main:window-question", "uses:save-window-call", "uses:window-call-undecided",
	"final:save-window-call", "final:window-call-undecided", "window-call-next-meeting",
	"no-owner-exchange", "deleted-before-call", "deleted-meeting-refusal", "lost-call-question",
	"lost-call-answer", "answer-refused-same-call", "question-refused-same-call", "audible-error-sound",
	"refused-wake-question", "refused-wake-answer", "refused-wake-held", "refused-join-question", "wake-refused",
	"seed-other-owner", "seed-unpaired-not-owed", "seed-word-decided-after-read",
	"seed-exchange-decided-after-read", "at-manager-epoch-open", "at-manager-epoch-open:save",
	"at-manager-nonstoring-undecided-open", "decision-step-question", "decision-step-answer",
	"lost-call-heard", "exempt-delivery:lost-call-heard",
}

func newBoundarySummary(side, gen, floor string) *boundarySummary {
	return &boundarySummary{side: side, gen: gen, floor: floor, own: map[string][2]int{}, floorCounts: map[string]*bFloorCount{}, final: map[string][2]int{}, profiles: map[string]int{}, classes: map[string]map[string]int{}, exempt: map[string]int{}, uses: map[string]int{}}
}

func (s *boundarySummary) add(r *boundaryRecord, v *bVerdict) {
	s.ran++
	if r.Row == "" { // enumerated and random scripts: the fixed rows run in both modes and would hide a pick that follows the mode
		if r.Keeps {
			s.modes[1]++
		} else {
			s.modes[0]++
		}
	}
	if r.Profile != "" {
		s.profiles[r.Profile]++
	}
	for _, st := range r.Steps {
		if st.Noop {
			s.noops++
		}
	}
	if r.Fatal != "" {
		s.unknown = append(s.unknown, fmt.Sprintf("the script %q could not run: %s", r.Key, r.Fatal))
		return
	}
	for class, c := range v.own {
		a := s.own[class]
		a[0] += c[0]
		a[1] += c[1]
		s.own[class] = a
		if r.Profile != "" {
			if s.classes[r.Profile] == nil {
				s.classes[r.Profile] = map[string]int{}
			}
			s.classes[r.Profile][class] += c[0]
		}
	}
	for k, c := range v.floor {
		a := s.floorCounts[k]
		if a == nil {
			a = &bFloorCount{}
			s.floorCounts[k] = a
		}
		a.owed += c.owed
		a.met += c.met
		a.audible += c.audible
		a.silent += c.silent
		a.ownerDiffers += c.ownerDiffers
		a.deleted += c.deleted
		a.seedDiff += c.seedDiff
		a.lostBeforeFact += c.lostBeforeFact
		a.unknown += c.unknown
	}
	for class, c := range v.final {
		a := s.final[class]
		a[0] += c[0]
		a[1] += c[1]
		s.final[class] = a
	}
	for name, n := range v.exempt {
		s.exempt[name] += n
	}
	for class, n := range v.uses {
		s.uses[class] += n
	}
	for _, u := range v.unknown {
		s.unknown = append(s.unknown, fmt.Sprintf("the judge cannot decide an item of %q: %s", r.Key, u))
	}
	for _, d := range v.delays {
		s.delays++
		if d.headStep < 0 {
			continue // never delivered by the deadline: the item passed, or failed, on another rule
		}
		if !s.maxSteps.set || d.steps > s.maxSteps.steps {
			s.maxSteps = bDelayAt{d, r.Key, true}
		}
		if d.known && (!s.maxCount.set || d.countS > s.maxCount.countS) {
			s.maxCount = bDelayAt{d, r.Key, true}
		}
	}
	fails := slices.Concat(v.fails, v.floorFails)
	if s.side == "head" {
		fails = append(fails, v.finalFails...)
	}
	if len(fails) > 0 {
		s.failed = append(s.failed, r.Key)
		if len(s.shown) < 8 {
			var trace []string
			for i, st := range r.Steps {
				trace = append(trace, fmt.Sprintf("%d:%s/%s", i, st.Letter, st.Class))
			}
			s.shown = append(s.shown, fmt.Sprintf("BOUNDARY FAILING %q (keeps=%v):\n  %s\n  steps: %s", r.Key, r.Keeps, strings.Join(fails, "\n  "), strings.Join(trace, " ")))
		}
	}
}

// boundaryReaches are the classes each profile is built to reach from
// bound 4 up: a profile that ran and checked none of one makes the run
// UNKNOWN.
var boundaryReaches = map[string][]string{
	"window":     {"stop-open", "save", "write", "across", "failed-save", "refused-write", "start-pending", "retry"},
	"delete":     {"save", "start-pending"},
	"held":       {"save", "reply"},
	"pause-time": {"save", "write", "start-pending"},
}

func (s *boundarySummary) lines(set *boundarySet, env *boundaryEnv) []string {
	bound := env.bound
	out := []string{fmt.Sprintf("BOUNDARY side=%s gen=%s floor=%s scripts=%d/%d noop-letters=%d", s.side, s.gen, s.floor, s.ran, set.generated, s.noops)}
	var counts []string
	for _, p := range boundaryProfiles {
		if n, ok := set.counts[p]; ok {
			counts = append(counts, fmt.Sprintf("%s=%d", p, n))
		}
	}
	if len(counts) > 0 {
		out = append(out, fmt.Sprintf("BOUNDARY generator bound=%d %s union=%d sample=1/%d seeds=%d:%d", bound, strings.Join(counts, " "), set.counts["union"], env.sample, env.seeds[0], env.seeds[1]))
	}
	out = append(out, fmt.Sprintf("BOUNDARY modes (enumerated and random scripts) opens=%d keeps=%d", s.modes[0], s.modes[1]))
	ownFailed := 0
	for _, class := range slices.Sorted(maps.Keys(s.own)) {
		c := s.own[class]
		ownFailed += c[1]
		out = append(out, fmt.Sprintf("BOUNDARY I-own   %s checked=%d failed=%d", class, c[0], c[1]))
	}
	silent := 0
	for _, k := range slices.Sorted(maps.Keys(s.floorCounts)) {
		c := s.floorCounts[k]
		silent += c.silent
		out = append(out, fmt.Sprintf("BOUNDARY I-floor %s owed=%d met=%d audible=%d silent=%d owner-differs=%d deleted=%d seed-diff=%d lost-before-fact=%d unknown=%d", k, c.owed, c.met, c.audible, c.silent, c.ownerDiffers, c.deleted, c.seedDiff, c.lostBeforeFact, c.unknown))
	}
	finalFailed := 0
	for _, class := range slices.Sorted(maps.Keys(s.final)) {
		c := s.final[class]
		finalFailed += c[1]
		note := ""
		if s.side != "head" {
			note = " (reported, not failed on this side)"
		}
		out = append(out, fmt.Sprintf("BOUNDARY I-final %s checked=%d failed=%d%s", class, c[0], c[1], note))
	}
	if s.side != "head" {
		finalFailed = 0
	}
	for _, name := range slices.Sorted(maps.Keys(s.exempt)) {
		out = append(out, fmt.Sprintf("BOUNDARY exempt %s items=%d", name, s.exempt[name]))
	}
	for _, class := range []string{bSaveWindowCall, bWindowCallUndecided, bWindowQuestion} {
		out = append(out, fmt.Sprintf("BOUNDARY %s uses=%d", class, s.uses[class]))
	}
	for _, name := range bClassCountNames {
		n := s.exempt[name]
		if class, ok := strings.CutPrefix(name, "uses:"); ok {
			n = s.uses[class]
		}
		out = append(out, fmt.Sprintf("BOUNDARY class-count %s items=%d", name, n))
	}
	out = append(out, s.maxSteps.line(s.delays, "steps"))
	if s.maxCount.set && (!s.maxSteps.set || s.maxCount.key != s.maxSteps.key || s.maxCount.item != s.maxSteps.item) {
		out = append(out, s.maxCount.line(s.delays, "count"))
	}
	if s.rowChecked > 0 {
		note := ""
		if s.side != "head" {
			note = " (reported, not failed on this side)"
		}
		out = append(out, fmt.Sprintf("BOUNDARY row-outcome checked=%d failed=%d%s", s.rowChecked, len(s.rowFailed), note))
		for _, f := range s.rowFailed {
			out = append(out, "BOUNDARY row-outcome FAILED "+f)
		}
	}
	unknown := slices.Clone(set.unknown)
	unknown = append(unknown, s.unknown...)
	if s.ran == 0 {
		unknown = append(unknown, "no script ran")
	} else if s.modes[0]+s.modes[1] > 0 && (s.modes[0] == 0 || s.modes[1] == 0) {
		unknown = append(unknown, fmt.Sprintf("a voice mode ran none of the enumerated and random scripts (opens=%d keeps=%d)", s.modes[0], s.modes[1]))
	}
	for p, n := range set.counts {
		if p != "union" && n == 0 {
			unknown = append(unknown, "the profile "+p+" generated no script")
		}
	}
	if bound >= 4 && env.sample == 1 { // a sample may miss a class
		for p := range set.counts {
			if p == "union" || s.profiles[p] == 0 {
				continue
			}
			for _, class := range boundaryReaches[p] {
				if s.classes[p][class] == 0 {
					unknown = append(unknown, fmt.Sprintf("the profile %s checked no token of the class %s", p, class))
				}
			}
		}
	}
	if s.side == "head" && !s.judged {
		unknown = append(unknown, "no floor judged this run")
	}
	slices.Sort(unknown)
	unknown = slices.Compact(unknown)
	var fail []string
	if ownFailed > 0 {
		fail = append(fail, fmt.Sprintf("I-own failed=%d", ownFailed))
	}
	if silent > 0 {
		fail = append(fail, fmt.Sprintf("I-floor silent=%d", silent))
	}
	if finalFailed > 0 {
		fail = append(fail, fmt.Sprintf("I-final failed=%d", finalFailed))
	}
	if s.side == "head" && len(s.rowFailed) > 0 {
		fail = append(fail, fmt.Sprintf("row-outcome failed=%d", len(s.rowFailed)))
	}
	switch {
	case len(fail) > 0:
		line := fmt.Sprintf("BOUNDARY RESULT FAIL %s in %d scripts", strings.Join(fail, " "), len(s.failed))
		if len(unknown) > 0 {
			line += "; and UNKNOWN: " + strings.Join(unknown, "; ")
		}
		out = append(out, line)
	case len(unknown) > 0:
		out = append(out, "BOUNDARY RESULT UNKNOWN "+strings.Join(unknown, "; "))
	default:
		out = append(out, "BOUNDARY RESULT PASS")
	}
	return append(out, s.shown...)
}

// --- the tests ---

// boundaryFloorDefault is the committed floor: the floor commit's records of
// the default run.
const boundaryFloorDefault = "testdata/boundary-floor.jsonl.gz"

// boundaryRegenerate says how to make the floor again.
const boundaryRegenerate = "at the floor commit, with boundary_diff_test.go and boundary_side_main_test.go copied into internal/voice, run BOUNDARY_OUT=floor.jsonl go test -tags boundarymain -count=1 -run '^TestMeetingBoundaryDifferential$' ./internal/voice with this run's BOUNDARY_* settings (twice, and cmp the two files), then gzip it to internal/voice/testdata/boundary-floor.jsonl.gz"

// boundaryRowsRan is set once TestMeetingBoundaryDifferential ran and judged
// the fixed rows, so that TestMeetingBoundaryRows does not run them again.
var boundaryRowsRan bool

// boundaryRunSet runs set's scripts on this side, one testing/synctest
// bubble each, writes their records (env.out), judges them, and returns the
// summary text.
// boundaryFloorLineDiffers says why a floor record cannot be the floor of
// this run's script with the same key, or "": its run could not go on, or
// the letters it ran (its steps after the prelude and before the epilogue's
// first part) are not the script's.
func boundaryFloorLineDiffers(m *boundaryRecord, sc *boundaryScript) string {
	if m.Fatal != "" {
		return "comes from a run that could not go on (" + m.Fatal + ")"
	}
	var ran []string
	for i, st := range m.Steps {
		if i == 0 && st.Letter == "prelude" {
			continue
		}
		if st.Letter == "e1" {
			break
		}
		ran = append(ran, st.Letter)
	}
	if !slices.Equal(ran, sc.letters) {
		return fmt.Sprintf("ran the letters %q, and this run's script is %q", strings.Join(ran, " "), strings.Join(sc.letters, " "))
	}
	return ""
}

// bRecLine is one script's record line, with its key.
type bRecLine struct {
	key  string
	line []byte
}

func boundaryRunSet(t *testing.T, env *boundaryEnv, set *boundarySet) string {
	t.Helper()
	gen := boundaryGenHash(t)
	side := newBoundarySide().name()
	floorPath := env.floor
	if floorPath == "" && side == "head" {
		floorPath = boundaryFloorDefault
	}
	var floor *boundaryFloor
	var floorUnknown []string
	if floorPath != "" {
		fl, err := loadBoundaryFloor(floorPath)
		switch {
		case err != nil:
			floorUnknown = append(floorUnknown, fmt.Sprintf("the floor cannot be read: %v; make it: %s", err, boundaryRegenerate))
		case fl.gen != gen:
			floorUnknown = append(floorUnknown, fmt.Sprintf("the floor %s was made by generator %s, this run's is %s; regenerate it: %s", floorPath, fl.gen, gen, boundaryRegenerate))
		default:
			floor = fl
		}
	}
	sum := newBoundarySummary(side, gen, "none")
	if floor != nil {
		sum.floor = fmt.Sprintf("%s(commit %s)", floorPath, floor.commit)
		sum.judged = true
	}
	sum.unknown = append(sum.unknown, floorUnknown...)
	var out *bufio.Writer
	if env.out != "" {
		f, err := os.Create(env.out)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := f.Close(); err != nil {
				t.Error(err)
			}
		}()
		out = bufio.NewWriter(f)
		defer func() {
			if err := out.Flush(); err != nil {
				t.Error(err)
			}
		}()
		header, err := json.Marshal(map[string]any{"header": true, "gen": gen, "side": side, "commit": env.commit, "bound": env.bound, "profiles": env.profiles, "seeds": env.seeds, "rows": env.rows, "shard": env.shard, "sample": env.sample})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(out, "%s\n", header)
	}
	// No MP3 encoder is found, so the recorder saves each recording as WAV
	// in the process, with no encoder process to wait for; both sides save
	// the same way.
	t.Setenv("PATH", t.TempDir())
	if _, err := boundaryTemplate(); err != nil { // outside any bubble
		t.Fatalf("the template record: %v", err)
	}
	start := time.Now()
	missing := 0
	var resettle []*boundaryRecord
	newRec := func(sc *boundaryScript) *boundaryRecord {
		return &boundaryRecord{Gen: gen, Side: side, Commit: env.commit, Key: sc.key, Keeps: sc.keeps, Profile: sc.profile, Seed: sc.seed, Row: sc.row,
			Words: map[string]*bWord{}, Ended: map[string]int{}, Deleted: map[string]int{}, Erased: map[string]int{}}
	}
	type scriptRun struct {
		rec         *boundaryRecord
		started, ok bool
		differ      bool // it holds a reply write, and its two runs gave two records
	}
	runs := make([]scriptRun, len(set.scripts))
	// Each script is a bubble of its own, with its own store, manager, loop
	// and clocks, so the scripts run in parallel (-test.parallel, GOMAXPROCS
	// by default). They are judged and written below in a fixed order. Two
	// kinds run alone, before the parallel ones start:
	//   - a script that holds a reply write (Yh): its window steps settle by
	//     yielding, which makes sure every runnable goroutine of its bubble
	//     ran only while no other script's goroutines hold the Ps, and it
	//     runs with GOMAXPROCS 1;
	//   - a script that sets a package-level seam of internal/voice. The
	//     seams are outputAudible (supervisor.go), and the process journal
	//     (theJournal, journal.go), which a loop with syncJournal does not
	//     use. No script sets either.
	t.Run("scripts", func(t *testing.T) {
		for i, sc := range set.scripts {
			t.Run(fmt.Sprintf("s%05d", i), func(t *testing.T) {
				if slices.Contains(sc.letters, "Yh") {
					// It runs alone, and on one P, so the OS cannot hold a
					// goroutine of its bubble on another P through all the
					// yields of a settle.
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
				} else {
					t.Parallel()
				}
				r := &runs[i]
				r.started, r.rec = true, newRec(sc)
				synctest.Test(t, func(t *testing.T) { newBoundaryRun(t, sc, r.rec).run() })
				r.ok = !t.Failed()
				// A script that holds a reply write runs steps with no wait
				// of the bubble (settle): it runs twice, and two records make
				// it UNKNOWN.
				if r.ok && r.rec.Fatal == "" && slices.Contains(sc.letters, "Yh") {
					again := newRec(sc)
					synctest.Test(t, func(t *testing.T) { newBoundaryRun(t, sc, again).run() })
					first, err1 := json.Marshal(r.rec)
					second, err2 := json.Marshal(again)
					r.differ = err1 != nil || err2 != nil || !bytes.Equal(first, second)
				}
			})
		}
	})
	var recLines []bRecLine
	for i, sc := range set.scripts {
		if !runs[i].started {
			continue // -run left it out
		}
		rec, ok := runs[i].rec, runs[i].ok
		if runs[i].differ {
			sum.unknown = append(sum.unknown, fmt.Sprintf("the script %q, which holds a reply write, gave two different records in two runs", sc.key))
		}
		if !ok && rec.Fatal == "" {
			rec.Fatal = "its run failed"
		}
		v := &bVerdict{}
		if rec.Fatal == "" {
			boundaryJudgeOwn(rec, v)
			var m *boundaryRecord
			if floor != nil {
				if m = floor.recs[sc.key]; m == nil {
					missing++
				} else if why := boundaryFloorLineDiffers(m, sc); why != "" {
					// The key is the same, the script is not: a fixed row
					// whose letters changed under its name (gen covers the
					// generator only), or a floor run that could not go on.
					sum.unknown = append(sum.unknown, fmt.Sprintf("the floor's line for %q %s; regenerate it: %s", sc.key, why, boundaryRegenerate))
					m = nil
				} else {
					boundaryJudgeFloor(rec, m, v)
				}
			}
			boundaryJudgeFinal(rec, m, v)
			if check := boundaryRowOutcomes[sc.row]; check != nil {
				sum.rowChecked++
				for _, why := range check(rec) {
					sum.rowFailed = append(sum.rowFailed, sc.key+": "+why)
				}
			}
			if strings.HasPrefix(sc.row, "lr-") {
				resettle = append(resettle, rec)
			}
		}
		sum.add(rec, v)
		if out != nil {
			line, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			recLines = append(recLines, bRecLine{rec.Key, line})
		}
	}
	// The records go out sorted by key, so a run's file is the same whatever
	// order its scripts finished in.
	slices.SortStableFunc(recLines, func(a, b bRecLine) int { return strings.Compare(a.key, b.key) })
	for _, l := range recLines {
		fmt.Fprintf(out, "%s\n", l.line)
	}
	if len(resettle) > 0 {
		sum.rowChecked++
		for _, why := range boundaryResettleSame(resettle) {
			sum.rowFailed = append(sum.rowFailed, "late-resettle family: "+why)
		}
	}
	if missing > 0 {
		sum.unknown = append(sum.unknown, fmt.Sprintf("%d scripts have no line in the floor; regenerate it: %s", missing, boundaryRegenerate))
	}
	elapsed := time.Since(start)
	lines := sum.lines(set, env)
	lines = slices.Insert(lines, 1, fmt.Sprintf("BOUNDARY time %d scripts in %s, %s per script", sum.ran, elapsed.Round(time.Millisecond), (elapsed/time.Duration(max(sum.ran, 1))).Round(time.Millisecond)))
	text := strings.Join(lines, "\n") + "\n"
	fmt.Print(text)
	if env.out != "" {
		if err := os.WriteFile(env.out+".summary", []byte(text), 0o600); err != nil {
			t.Error(err)
		}
	}
	return text
}

// TestMeetingBoundaryDifferential runs the generated scripts, the random
// ones and the fixed rows on this side, writes a record of each
// (BOUNDARY_OUT), and judges I-own on this side's own store, and, against
// the floor's records, I-floor and I-final. With -short it runs the
// fixed rows only.
func TestMeetingBoundaryDifferential(t *testing.T) {
	env := readBoundaryEnv(t)
	if testing.Short() {
		env.profiles, env.seeds = nil, [2]uint64{}
	}
	set := boundaryScripts(&env)
	text := boundaryRunSet(t, &env, set)
	boundaryRowsRan = env.rows
	if !strings.Contains(text, "BOUNDARY RESULT PASS") {
		t.Errorf("the meeting boundary's result is not PASS:\n%s", text)
	}
}

// TestMeetingBoundaryRows runs the fixed rows alone, in both voice modes,
// and judges them as TestMeetingBoundaryDifferential does. When that test
// ran them in this process, it does not run them again.
func TestMeetingBoundaryRows(t *testing.T) {
	if boundaryRowsRan {
		t.Log("the fixed rows ran in TestMeetingBoundaryDifferential")
		return
	}
	env := readBoundaryEnv(t)
	env.profiles, env.seeds, env.rows = nil, [2]uint64{}, true
	if env.out != "" {
		env.out += ".rows"
	}
	text := boundaryRunSet(t, &env, boundaryScripts(&env))
	if !strings.Contains(text, "BOUNDARY RESULT PASS") {
		t.Errorf("the meeting boundary's fixed rows are not PASS:\n%s", text)
	}
}

// TestBoundarySampleAndShardsHoldBothModes fails if the CI sample, or any
// shard of the bound-4 keys or of that sample, holds scripts of one voice
// mode only: the mode is the low bit of the key's hash, and a pick that
// follows it would test half the loop.
func TestBoundarySampleAndShardsHoldBothModes(t *testing.T) {
	seen := map[string]bool{}
	var keys []string
	for _, p := range boundaryProfiles {
		for _, k := range boundaryEnumerate(p, 4) {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	var sample []string
	for _, k := range keys {
		if boundarySampled(k, 16) {
			sample = append(sample, k)
		}
	}
	modes := func(ks []string) (opens, keeps int) {
		for _, k := range ks {
			if boundaryKeeps(k) {
				keeps++
			} else {
				opens++
			}
		}
		return opens, keeps
	}
	if o, k := modes(sample); o == 0 || k == 0 {
		t.Errorf("the sample of %d keys holds opens=%d keeps=%d", len(sample), o, k)
	}
	for _, set := range []struct {
		name string
		keys []string
	}{{"bound 4", keys}, {"the sample", sample}} {
		for _, n := range []uint32{2, 3, 4, 8} {
			for i := range n {
				var shard []string
				for _, k := range set.keys {
					if boundaryShardOf(k, n) == i {
						shard = append(shard, k)
					}
				}
				if o, k := modes(shard); o == 0 || k == 0 {
					t.Errorf("shard %d/%d of %s (%d keys) holds opens=%d keeps=%d", i, n, set.name, len(shard), o, k)
				}
			}
		}
	}
	o, k := modes(sample)
	t.Logf("sample of %d keys: opens=%d keeps=%d", len(sample), o, k)
	// Control: the same check must catch a pick from the salted hash's low
	// bits, which a prefix salt ties to the mode.
	lowPick := func(salt string, n uint32) []string {
		var out []string
		for _, key := range keys {
			h := fnv.New32a()
			h.Write([]byte(salt + key))
			if h.Sum32()%n == 0 {
				out = append(out, key)
			}
		}
		return out
	}
	for _, c := range []struct {
		salt string
		n    uint32
	}{{"boundary-sample:", 16}, {"boundary-shard:", 2}} {
		ks := lowPick(c.salt, c.n)
		if o, k := modes(ks); len(ks) == 0 || o != 0 && k != 0 {
			t.Errorf("control: the low-bit pick %q mod %d (%d keys, opens=%d keeps=%d) holds both modes, so this test could not catch it", c.salt, c.n, len(ks), o, k)
		} else {
			t.Logf("control: the low-bit pick %q mod %d holds %d keys, opens=%d keeps=%d", c.salt, c.n, len(ks), o, k)
		}
	}
}

// boundaryControlScript is the script whose record key is key: a fixed row
// ("row <name> <mode>"), or a generated or random script, whose flags and
// letters the key holds.
func boundaryControlScript(t *testing.T, key string) *boundaryScript {
	t.Helper()
	if strings.HasPrefix(key, "row ") {
		for _, sc := range boundaryScripts(&boundaryEnv{rows: true, shard: [2]uint32{0, 1}}).scripts {
			if sc.key == key {
				return sc
			}
		}
		t.Fatalf("no fixed row has the key %q", key)
	}
	sc := &boundaryScript{key: key, letters: strings.Fields(key), keeps: boundaryKeeps(key)}
	if i := strings.Index(key, ": "); i >= 0 {
		sc.flags, sc.letters = strings.Split(key[:i], ","), strings.Fields(key[i+2:])
	}
	return sc
}

// boundaryControlPair runs the script of key at the head, in its own
// bubble as the differential does, and returns its record with main's
// record of the same key from the floor. It skips on main's side.
func boundaryControlPair(t *testing.T, key string) (h, m *boundaryRecord) {
	t.Helper()
	if newBoundarySide().name() != "head" {
		t.Skip("a control judges the head's records")
	}
	floor, err := loadBoundaryFloor(boundaryFloorDefault)
	if err != nil {
		t.Fatal(err)
	}
	if m = floor.recs[key]; m == nil {
		t.Fatalf("the floor holds no record of %q; regenerate it: %s", key, boundaryRegenerate)
	}
	sc := boundaryControlScript(t, key)
	if why := boundaryFloorLineDiffers(m, sc); why != "" {
		t.Fatalf("the floor's line for %q %s; regenerate it: %s", key, why, boundaryRegenerate)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := boundaryTemplate(); err != nil {
		t.Fatalf("the template record: %v", err)
	}
	if slices.Contains(sc.letters, "Yh") {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	}
	h = &boundaryRecord{Side: "head", Key: key, Keeps: sc.keeps, Row: sc.row, Words: map[string]*bWord{}, Ended: map[string]int{}, Deleted: map[string]int{}, Erased: map[string]int{}}
	failed := t.Failed()
	synctest.Test(t, func(t *testing.T) { newBoundaryRun(t, sc, h).run() })
	if !failed && t.Failed() || h.Fatal != "" {
		t.Fatalf("the head's run of %q failed: %s", key, h.Fatal)
	}
	return h, m
}

// bCopy is a deep copy of r, through its JSON.
func bCopy(t *testing.T, r *boundaryRecord) *boundaryRecord {
	t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	out := &boundaryRecord{}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
	return out
}

// bControlJudge judges h against m as the differential does.
func bControlJudge(h, m *boundaryRecord) *bVerdict {
	v := &bVerdict{}
	boundaryJudgeOwn(h, v)
	boundaryJudgeFloor(h, m, v)
	boundaryJudgeFinal(h, m, v)
	return v
}

// ownFailsWith says one of v's I-own failures holds every one of subs.
func (v *bVerdict) ownFailsWith(subs ...string) bool {
	return slices.ContainsFunc(v.fails, func(f string) bool {
		for _, s := range subs {
			if !strings.Contains(f, s) {
				return false
			}
		}
		return true
	})
}

// silent is the number of kind's SILENT items, summed over its classes.
func (v *bVerdict) silent(kind string) int {
	n := 0
	for k, c := range v.floor {
		if strings.Fields(k)[0] == kind {
			n += c.silent
		}
	}
	return n
}

// failsWith says one of v's I-own, I-floor or I-final failures holds every
// one of subs.
func (v *bVerdict) failsWith(subs ...string) bool {
	return slices.ContainsFunc(slices.Concat(v.fails, v.floorFails, v.finalFails), func(f string) bool {
		for _, s := range subs {
			if !strings.Contains(f, s) {
				return false
			}
		}
		return true
	})
}

// bDropToken removes tok from every seed of r.
func bDropToken(r *boundaryRecord, tok string) {
	for _, c := range r.Convs {
		c.Seed = slices.DeleteFunc(c.Seed, func(s string) bool { return s == tok })
	}
}

// bControlLate1 is late1's key: a random script whose segment write of B
// fails (K) around W6-W9.
const bControlLate1 = "late1: S Enk K R Q O T Y T Q V X De + T Dn Yh y + P F T Z Dn Dr W + F o Nx Q v Dn W N T Dn Ewk Dr F Dr C Ds w A I R T + De Dn Dr M L C Q N Ewx X T"

// On late1, W6 and W7 in conversation 0's seed are words of its
// talk's own epoch, dropped by the fact that decided it after the seed was
// read: dropped-before-fact. Each condition broken makes I-own fail.
func TestBoundaryJudgeDroppedBeforeFact(t *testing.T) {
	h, m := boundaryControlPair(t, bControlLate1)
	if v := bControlJudge(h, m); v.own["dropped-before-fact"][0] < 2 || v.ownFailsWith("the seed of conversation 0") {
		t.Fatalf("late1: dropped-before-fact %v, and I-own fails %v; want W6 and W7 passing", v.own["dropped-before-fact"], v.fails)
	}
	x := slices.IndexFunc(h.Exchanges, func(ex *bExchange) bool { return ex.Opened == h.Convs[0].Opened })
	if x < 0 {
		t.Fatalf("late1: no exchange opened with conversation 0")
	}
	for name, change := range map[string]func(r *boundaryRecord){
		"decided by the seed read": func(r *boundaryRecord) { r.Words["W6"].DecidedAt = r.Convs[0].ReadAt },
		"another epoch":            func(r *boundaryRecord) { r.Words["W6"].DecidedAt = r.Exchanges[x].DecidedAt + 1 },
		"an ok answer": func(r *boundaryRecord) {
			r.Calls = append(r.Calls, &bCall{ID: "call-9", Conv: 0, Sent: r.Convs[0].Opened, Ran: -1, Answered: r.Convs[0].Opened + 1, Status: string(tools.StatusOK)})
		},
		"a row": func(r *boundaryRecord) {
			r.Rows = append(r.Rows, &bRow{Session: "B", Kind: "heard", Tokens: []string{"W6"}, Seen: r.Convs[0].Opened + 1, Gone: -1})
		},
		"another conversation": func(r *boundaryRecord) {
			r.Convs = append(r.Convs, &bConv{Opened: len(r.Steps) - 1, ReadAt: -1, Meeting: "B", Decided: true, Seed: []string{"W6"}})
		},
	} {
		r := bCopy(t, h)
		change(r)
		if v := bControlJudge(r, m); !v.ownFailsWith("the seed of conversation 0", "W6") {
			t.Errorf("late1 with %s: no I-own failure of conversation 0's seed on W6; fails %v", name, v.fails)
		}
	}
}

// On late1, W8 (lost in B) in conversation 1's seed, in B's heard row
// and as a wake reached the loop before its Lost fact: lost-before-fact.
// With the fact before the seed's read, the row's write or the wake's
// delivery, each fails.
func TestBoundaryJudgeLostBeforeFact(t *testing.T) {
	h, m := boundaryControlPair(t, bControlLate1)
	v := bControlJudge(h, m)
	wake := bFloorCount{}
	for k, c := range v.floor {
		if strings.HasPrefix(k, "wake ") {
			wake.lostBeforeFact += c.lostBeforeFact
		}
	}
	if v.own["lost-before-fact"][0] < 2 || wake.lostBeforeFact < 1 || v.ownFailsWith("W8") || v.failsWith("the wake W8,") {
		t.Fatalf("late1: lost-before-fact I-own %v, wake %d; fails %v %v; want W8's seed, row and wake passing", v.own["lost-before-fact"], wake.lostBeforeFact, v.fails, v.floorFails)
	}
	w8 := h.Words["W8"]
	if w8 == nil || w8.LostAt <= 0 || len(h.Convs) < 2 {
		t.Fatalf("late1: W8 %+v has no Lost fact, or there is no conversation 1", w8)
	}
	row := slices.IndexFunc(h.Rows, func(r *bRow) bool { return r.Session == "B" && slices.Contains(r.Tokens, "W8") })
	wk := bWakeOf(h, "W8")
	if row < 0 || wk == nil || len(wk.Deliveries) == 0 {
		t.Fatalf("late1: no heard row of B with W8, or W8 is no delivered wake")
	}
	for _, tc := range []struct {
		name   string
		lostAt int
		want   func(v *bVerdict) bool
	}{
		{"before the seed's read", h.Convs[1].ReadAt, func(v *bVerdict) bool { return v.ownFailsWith("the seed of conversation 1", "W8") }},
		{"before the row's write", h.Rows[row].WrittenAt, func(v *bVerdict) bool { return v.ownFailsWith("row", "W8") }},
		{"before the wake's delivery", wk.Deliveries[0].At - 1, func(v *bVerdict) bool { return v.silent("wake") > 0 }},
	} {
		r := bCopy(t, h)
		r.Words["W8"].LostAt = tc.lostAt
		if v := bControlJudge(r, m); !tc.want(v) {
			t.Errorf("late1 with W8's Lost fact %s (at %d): not failed; fails %v %v", tc.name, tc.lostAt, v.fails, v.floorFails)
		}
	}
}

// On call-waits-for-start, call-1's exchange is undecided from its open until Ds, so
// the head owes call-1's question by Ds's step. Without the deciding fact
// (decided_at -1) and without call-1's run, it is SILENT at main's step;
// with the exchange ended undecided, the deadline stays Ds's step.
func TestBoundaryJudgeUndecidedCallDeadline(t *testing.T) {
	for _, mode := range []string{"opens", "keeps"} {
		h, m := boundaryControlPair(t, "row call-waits-for-start "+mode)
		v := bControlJudge(h, m)
		if v.silent("question") > 0 || v.exempt["decision-step-question"] == 0 {
			t.Fatalf("call-waits-for-start %s: question SILENT %d, decision-step items %d; want met by Ds's step: %v", mode, v.silent("question"), v.exempt["decision-step-question"], v.floorFails)
		}
		r := bCopy(t, h)
		hc := bCallByID(r, "call-1")
		bCallExchange(r, hc).DecidedAt = -1
		hc.Ran, hc.Heard = -1, nil
		if v := bControlJudge(r, m); !v.failsWith("call-1 heard") {
			t.Errorf("call-waits-for-start %s with no deciding fact and no run of call-1: not SILENT; fails %v", mode, v.floorFails)
		}
		r = bCopy(t, h)
		x := bCallExchange(r, bCallByID(r, "call-1"))
		for i := range x.Lived {
			x.Lived[i].Decided = false
		}
		x.EndedAt = bCountBy(r, 8)
		if v := bControlJudge(r, m); v.silent("question") > 0 {
			t.Errorf("call-waits-for-start %s with call-1's exchange ended undecided at step 8: SILENT %v; want it still owed by Ds's step", mode, v.floorFails)
		}
	}
}

// bRefusedWakeKey is a random script with a K before the wake, whose
// main call-1 heard W11, W12 and W13.
const bRefusedWakeKey = "Q P w Ewx V K T + Y F v S Dn + Z Dr C + F Dr C S F Dn Yh y Q S Q A + A + O o T Dn Dr I Dr M Dr Q W R Df Q T Ewx f W U Q Q R Df T Dn + Q"

// At a wake the head refused, main's items of the exchange it opened
// there are audible; without the refusal line the wake item is SILENT and
// main's call items are judged as usual: SILENT in the random key, and in
// erased-wake-refused, whose line delete takes W3's line before main's calls, not owed
// (deleted-before-call) or SILENT. A head call that heard W3 takes the rule
// away from W3's items.
func TestBoundaryJudgeRefusedWakeCalls(t *testing.T) {
	for _, key := range []string{"row erased-wake-refused opens", "row erased-wake-refused keeps", bRefusedWakeKey} {
		h, m := boundaryControlPair(t, key)
		v := bControlJudge(h, m)
		if v.exempt["refused-wake-question"] == 0 || v.silent("question") > 0 || v.silent("answer") > 0 {
			t.Errorf("%s: refused-wake items %v, question SILENT %d, answer SILENT %d; want audible: %v", key, v.exempt, v.silent("question"), v.silent("answer"), v.floorFails)
			continue
		}
		deleted := key != bRefusedWakeKey
		r := bCopy(t, h)
		r.Journal = slices.DeleteFunc(r.Journal, func(l bLine) bool { return strings.Contains(l.Text, "refused a wake of meeting") })
		v2 := bControlJudge(r, m)
		calls := v2.silent("question") + v2.silent("answer")
		if deleted {
			calls += v2.exempt["deleted-before-call"]
		}
		if v2.silent("wake") == 0 || calls == 0 {
			t.Errorf("%s without its refusal line: wake SILENT %d, call items SILENT or not owed %d; want both (counted %v)", key, v2.silent("wake"), calls, v2.exempt)
		}
		if !deleted {
			continue // its exchange heard W11-W13, not W3
		}
		r = bCopy(t, h)
		r.Calls = append(r.Calls, &bCall{ID: "call-9", Conv: -1, Sent: len(r.Steps) - 1, Ran: len(r.Steps) - 1, RunSession: "A", Heard: []string{"W3"}, Answered: -1})
		v3 := bControlJudge(r, m)
		if v3.exempt["refused-wake-question"] >= v.exempt["refused-wake-question"] || v3.silent("question")+v3.silent("answer")+v3.exempt["deleted-before-call"] == 0 {
			t.Errorf("%s with a head call that heard W3: the refused-wakes rule still applied to W3's items (%v, floor fails %v)", key, v3.exempt, v3.floorFails)
		}
	}
}

// The seed read's order: a word decided before the seed's
// read, or by the wake's own result, is owed: removing it is SILENT. A word
// decided after the read stays seed-diff.
func TestBoundaryJudgeSeedDecidedAfterReadFault(t *testing.T) {
	for _, tc := range []struct{ key, tok string }{{"row failed-save-seed-holds-earlier-word opens", "W3"}, {"row failed-save-seed-holds-earlier-word keeps", "W3"}, {"row erased-seed-talk-takes-no-exchange keeps", "W3"}} {
		h, m := boundaryControlPair(t, tc.key)
		if v := bControlJudge(h, m); v.silent("seed") > 0 {
			t.Fatalf("%s: seed SILENT %v before the change", tc.key, v.floorFails)
		}
		r := bCopy(t, h)
		bDropToken(r, tc.tok)
		if v := bControlJudge(r, m); !v.failsWith("the seed of conversation", "held "+tc.tok) {
			t.Errorf("%s without %s in its seed: not SILENT; %v", tc.key, tc.tok, v.floorFails)
		}
	}
	h, m := boundaryControlPair(t, "Esx W O F")
	if v := bControlJudge(h, m); v.silent("seed") > 0 || v.exempt["seed-exchange-decided-after-read"]+v.exempt["seed-word-decided-after-read"] == 0 {
		t.Errorf("Esx W O F: seed SILENT %d, counted %v; want W3 seed-diff by the seed read's order", v.silent("seed"), v.exempt)
	}
}

// The lost span's turns: in the far variants, a turn said
// outside the lost word's widened span is owed: removing it is SILENT; a
// turn inside it is not owed.
func TestBoundaryJudgeSeedNearLostWordFault(t *testing.T) {
	for _, mode := range []string{"opens", "keeps"} {
		for _, tc := range []struct{ row, tok string }{{"lost1f", "W3"}, {"lost1f", "W13"}, {"lost3f", "W8"}} {
			key := "row " + tc.row + " " + mode
			h, m := boundaryControlPair(t, key)
			r := bCopy(t, h)
			bDropToken(r, tc.tok)
			if v := bControlJudge(r, m); !v.failsWith("the seed of conversation", "held "+tc.tok) {
				t.Errorf("%s without %s in its seed: not SILENT; %v", key, tc.tok, v.floorFails)
			}
		}
		key := "row lost1f " + mode
		h, m := boundaryControlPair(t, key)
		r := bCopy(t, h)
		bDropToken(r, "W5")
		if v := bControlJudge(r, m); v.failsWith("held W5") || v.exempt["seed-turn-near-lost-word"] == 0 {
			t.Errorf("%s without W5: %v, lost-span turns %d; want W5 not owed", key, v.floorFails, v.exempt["seed-turn-near-lost-word"])
		}
	}
}

// The unseen talk's start_session: held-reply-told-despite-held-open's talk, given A, made unseen
// (no snapshot saw it, so the recorder names its meeting by its
// start_session) and then given B, fails I-own on A's words; in opens mode,
// with REPLY-1 told to no talk, the held item is SILENT. In keeps mode main
// tells REPLY-1 to no conversation, so its record owes no held item.
func TestBoundaryJudgeStartSessionFault(t *testing.T) {
	for _, mode := range []string{"opens", "keeps"} {
		key := "row held-reply-told-despite-held-open " + mode
		h, m := boundaryControlPair(t, key)
		// An earlier head's record, whose talk no snapshot saw; else the
		// current one, made unseen.
		// Its placements predate the take's decided, final and epoch
		// fields, so each would read as an undecided storing take; this
		// control judges the talk's seed, so it leaves them out.
		h = bCopy(t, bControlRecord(t, key))
		h.Placed = nil
		i := slices.IndexFunc(h.Convs, func(c *bConv) bool { return c.StartSession == "A" && c.Unseen })
		if v := bControlJudge(h, m); i < 0 || len(v.fails) > 0 || v.silent("held") > 0 {
			h, m = boundaryControlPair(t, key)
			if i = slices.IndexFunc(h.Convs, func(c *bConv) bool { return c.StartSession == "A" }); i < 0 {
				t.Fatalf("%s: no conversation given A (%+v)", key, h.Convs)
			}
			h = bCopy(t, h)
			bMarkUnseen(h.Convs[i])
		}
		if v := bControlJudge(h, m); len(v.fails) > 0 || v.silent("held") > 0 {
			t.Fatalf("%s: fails %v %v before the change", key, v.fails, v.floorFails)
		}
		r := bCopy(t, h)
		r.Convs[i].StartSession, r.Convs[i].Meeting = "B", "B"
		if v := bControlJudge(r, m); v.own["declared-only"][1] == 0 {
			t.Errorf("%s with the unseen talk given B: declared-only %v; want a failure", key, v.own["declared-only"])
		}
		if mode == "keeps" {
			continue
		}
		r = bCopy(t, h)
		for _, c := range r.Convs {
			c.SeedHeld = slices.DeleteFunc(c.SeedHeld, func(s string) bool { return s == "REPLY-1" })
			for i := range c.Told {
				c.Told[i].Tokens = slices.DeleteFunc(slices.Clone(c.Told[i].Tokens), func(s string) bool { return s == "REPLY-1" })
			}
		}
		if v := bControlJudge(r, m); v.silent("held") == 0 {
			t.Errorf("%s with REPLY-1 told to no talk: the held item is not SILENT", key)
		}
	}
}

// Items owed by the head's decision step: on call-waits-for-start and answer-written-in-start-behind-result, with
// call-1 never run or answered after its deciding fact, the question and
// answer items are SILENT.
func TestBoundaryJudgeDecisionStepFault(t *testing.T) {
	for _, row := range []string{"call-waits-for-start", "answer-written-in-start-behind-result"} {
		for _, mode := range []string{"opens", "keeps"} {
			key := "row " + row + " " + mode
			h, m := boundaryControlPair(t, key)
			r := bCopy(t, h)
			hc := bCallByID(r, "call-1")
			if hc == nil {
				t.Fatalf("%s: the head has no call-1", key)
			}
			hc.Ran, hc.Heard, hc.Answered, hc.Status = -1, nil, -1, ""
			if v := bControlJudge(r, m); v.silent("question") == 0 || v.silent("answer") == 0 {
				t.Errorf("%s with call-1 never run: question SILENT %d, answer SILENT %d; want both", key, v.silent("question"), v.silent("answer"))
			}
		}
	}
}

// Refused wakes: without the refused wake's error sound, the wake item of
// erased-wake-refused is SILENT and main's call items are not owed (W3's line was deleted
// before the calls) or SILENT; in the random key with a K before the wake
// the wake and the call items are SILENT. On failed-save-seed-holds-earlier-word, where the head met the
// wake, removing its call-1 makes call-1's items SILENT.
func TestBoundaryJudgeRefusedWakeFault(t *testing.T) {
	h, m := boundaryControlPair(t, bRefusedWakeKey)
	r := bCopy(t, h)
	r.Sounds = slices.DeleteFunc(r.Sounds, func(s bSound) bool { return s.Event == "error_sound" })
	if v := bControlJudge(r, m); v.silent("wake") == 0 || v.silent("question")+v.silent("answer") == 0 {
		t.Errorf("the random K key without the error sound: wake SILENT %d, call items SILENT %d; want both (counted %v)", v.silent("wake"), v.silent("question")+v.silent("answer"), v.exempt)
	}
	for _, mode := range []string{"opens", "keeps"} {
		key := "row erased-wake-refused " + mode
		h, m := boundaryControlPair(t, key)
		r := bCopy(t, h)
		r.Sounds = slices.DeleteFunc(r.Sounds, func(s bSound) bool { return s.Event == "error_sound" })
		if v := bControlJudge(r, m); v.silent("wake") == 0 || v.silent("question")+v.silent("answer")+v.exempt["deleted-before-call"] == 0 {
			t.Errorf("%s without the error sound: wake SILENT %d, call items SILENT %d, not owed %d; want the wake SILENT and the call items SILENT or not owed (counted %v)", key, v.silent("wake"), v.silent("question")+v.silent("answer"), v.exempt["deleted-before-call"], v.exempt)
		}
		key = "row failed-save-seed-holds-earlier-word " + mode
		h, m = boundaryControlPair(t, key)
		r = bCopy(t, h)
		r.Calls = slices.DeleteFunc(r.Calls, func(c *bCall) bool { return c.ID == "call-1" })
		if v := bControlJudge(r, m); v.silent("question") == 0 || v.silent("answer") == 0 {
			t.Errorf("%s without the head's call-1: question SILENT %d, answer SILENT %d; want both", key, v.silent("question"), v.silent("answer"))
		}
	}
}

// Answer items: on "Enk R W", main answered call-1 from a seed that
// broke I-own; the head's answer removed, with no refusal, is SILENT. On
// late1, call-2's refusal without its word-free line is SILENT.
func TestBoundaryJudgeAnswerTokensFault(t *testing.T) {
	h, m := boundaryControlPair(t, "Enk R W")
	r := bCopy(t, h)
	hc := bCallByID(r, "call-1")
	if hc == nil {
		t.Fatalf("Enk R W: the head has no call-1")
	}
	hc.Answered, hc.Status, hc.Reason = -1, "", ""
	if v := bControlJudge(r, m); !v.failsWith("call-1 was answered ok") {
		t.Errorf("Enk R W with the head's call-1 unanswered: not SILENT; %v (counted %v)", v.floorFails, v.exempt)
	}
	h, m = boundaryControlPair(t, bControlLate1)
	c2 := bCallByID(h, "call-2")
	if c2 == nil || c2.Answered < 0 || c2.Status == string(tools.StatusOK) {
		t.Fatalf("late1: the head did not refuse call-2 (%+v)", c2)
	}
	r = bCopy(t, h)
	// Call-2's own refusal line: the word-free line at its answer.
	r.Journal = slices.DeleteFunc(r.Journal, func(l bLine) bool {
		return !l.Tokens && l.Step == c2.Answered && strings.Contains(l.Text, "refused")
	})
	if v := bControlJudge(r, m); !v.failsWith("call-2 was answered ok") {
		t.Errorf("late1 without call-2's refusal line: not SILENT; %v (counted %v)", v.floorFails, v.exempt)
	}
}

// Calls refused for lost words: on late1, with W9 moved out of W8's
// widened span, or the refusal's reason not refusedLost, the W9 question
// item is SILENT.
func TestBoundaryJudgeLostCallFault(t *testing.T) {
	h, m := boundaryControlPair(t, bControlLate1)
	if v := bControlJudge(h, m); v.failsWith("heard W9") {
		t.Fatalf("late1: W9's question item fails before the change: %v", v.floorFails)
	}
	r := bCopy(t, h)
	end := r.Words["W8"].Capture[1]
	r.Words["W9"].Capture = [2]float64{end + 1.5, end + 1.7}
	if v := bControlJudge(r, m); !v.failsWith("heard W9") {
		t.Errorf("late1 with W9 1.5 s after W8: not SILENT; %v (counted %v)", v.floorFails, v.exempt)
	}
	r = bCopy(t, h)
	for _, c := range r.Calls {
		c.Reason = strings.ReplaceAll(c.Reason, bRefusedLost, "words of its meeting were deleted")
	}
	if v := bControlJudge(r, m); !v.failsWith("heard W9") {
		t.Errorf("late1 with the refusal's reason changed: not SILENT; %v (counted %v)", v.floorFails, v.exempt)
	}
}

// bSynthWake adds the wake tok at step to both records: main heard it,
// joining its exchange x, or opening a new exchange of conversation conv
// (x < 0); the head refused it, as its meeting Z was deleted then, with
// the error sound and a word-free refusal line. It returns main's exchange.
func bSynthWake(h, m *boundaryRecord, tok string, step, x, conv int) int {
	if x < 0 {
		m.Exchanges = append(m.Exchanges, &bExchange{Opened: step, Conv: conv, Lived: []bMeetingAt{{Step: step, Meeting: "A", Decided: true}}, Heard: []bAt{{Step: step, Tokens: []string{tok}}}})
		x = len(m.Exchanges) - 1
	}
	m.Words[tok] = &bWord{Said: step, Meeting: "Z", Stored: step, Deleted: step}
	m.Wakes = append(m.Wakes, &bWake{Token: tok, Said: step, Deliveries: []bWakeSeen{{Step: step, Heard: true, Exchange: x}}})
	h.Words[tok] = &bWord{Said: step, Meeting: "Z", Stored: step, Deleted: step, DecidedAt: -1}
	if h.Deleted == nil {
		h.Deleted = map[string]int{}
	}
	h.Deleted["Z"] = step
	h.Wakes = append(h.Wakes, &bWake{Token: tok, Said: step, Deliveries: []bWakeSeen{{Step: step, Exchange: -1}}})
	h.Sounds = append(h.Sounds, bSound{Step: step, Event: "error_sound", Session: "Z"})
	h.Journal = append(h.Journal, bLine{Step: step, Text: "voice: refused a wake of meeting Z: " + refusedDeleted})
	return x
}

// bSynthCall adds to main an ok call id of conversation conv, sent, run and
// answered at step in A, that heard tok, a word both sides store in A.
func bSynthCall(h, m *boundaryRecord, id, tok string, conv, step int) {
	for _, r := range []*boundaryRecord{h, m} {
		r.Words[tok] = &bWord{Said: step, Meeting: "A", Stored: step, Deleted: -1, DecidedAt: -1}
	}
	m.Calls = append(m.Calls, &bCall{ID: id, Conv: conv, Sent: step, Ran: step, RunSession: "A", Heard: []string{tok}, Status: string(tools.StatusOK), Answered: step})
}

// The refused-wakes rule ties only an exchange main opened at
// the refused delivery, and only items made before that conversation's
// next exchange. Synthetic changes to failed-save-seed-holds-earlier-word's pair; erased-wake-refused stays audible.
func TestBoundaryJudgeRefusedWakeBound(t *testing.T) {
	h0, m0 := boundaryControlPair(t, "row failed-save-seed-holds-earlier-word opens")
	mc := bCallByID(m0, "call-1")
	if mc == nil || mc.Sent+2 >= len(m0.Steps) {
		t.Fatalf("failed-save-seed-holds-earlier-word opens: main's call-1 %+v leaves no later step", mc)
	}
	x := slices.Index(m0.Exchanges, bCallExchange(m0, mc))
	// A later join of call-1's exchange that the head refused, and the
	// head's call-1 gone: call-1's items are judged, and SILENT.
	h, m := bCopy(t, h0), bCopy(t, m0)
	bSynthWake(h, m, "W20", mc.Sent+1, x, -1)
	h.Calls = slices.DeleteFunc(h.Calls, func(c *bCall) bool { return c.ID == "call-1" })
	if v := bControlJudge(h, m); !v.failsWith("call-1 heard") || v.exempt["refused-wake-question"] != 0 {
		t.Errorf("failed-save-seed-holds-earlier-word with a refused join and no head call-1: refused-wake items %v; want call-1 SILENT: %v", v.exempt, v.floorFails)
	}
	// The same join, with a call-2 after it that the head dropped: SILENT.
	h, m = bCopy(t, h0), bCopy(t, m0)
	bSynthWake(h, m, "W20", mc.Sent+1, x, -1)
	bSynthCall(h, m, "call-2", "W21", mc.Conv, mc.Sent+2)
	if v := bControlJudge(h, m); !v.failsWith("call-2 heard W21") {
		t.Errorf("failed-save-seed-holds-earlier-word with a refused join and a dropped call-2: not SILENT: %v", v.floorFails)
	}
	// keeps mode: an exchange main opened at a refused wake, then a later
	// exchange of the same conversation at a wake the head met; its call-3,
	// dropped by the head, is SILENT.
	h0, m0 = boundaryControlPair(t, "row failed-save-seed-holds-earlier-word keeps")
	mc = bCallByID(m0, "call-1")
	n := len(m0.Steps)
	if mc == nil || mc.Sent >= n-3 {
		t.Fatalf("failed-save-seed-holds-earlier-word keeps: main's call-1 %+v leaves no three later steps", mc)
	}
	h, m = bCopy(t, h0), bCopy(t, m0)
	bSynthWake(h, m, "W20", n-3, -1, mc.Conv)
	m.Exchanges = append(m.Exchanges, &bExchange{Opened: n - 2, Conv: mc.Conv, Lived: []bMeetingAt{{Step: n - 2, Meeting: "A", Decided: true}}, Heard: []bAt{{Step: n - 2, Tokens: []string{"W22"}}}})
	for _, r := range []*boundaryRecord{h, m} {
		r.Words["W22"] = &bWord{Said: n - 2, Meeting: "A", Stored: n - 2, Deleted: -1, DecidedAt: -1}
		r.Wakes = append(r.Wakes, &bWake{Token: "W22", Said: n - 2, Deliveries: []bWakeSeen{{Step: n - 2, Heard: true, Exchange: len(r.Exchanges) - 1}}})
	}
	bSynthCall(h, m, "call-3", "W21", mc.Conv, n-1)
	if v := bControlJudge(h, m); !v.failsWith("call-3 heard W21") {
		t.Errorf("failed-save-seed-holds-earlier-word keeps with call-3 in the exchange after the refused one: not SILENT: %v", v.floorFails)
	}
	// The refused wake's own window: the same call-3 sent before the next
	// exchange opened is audible (the rule reaches it).
	h, m = bCopy(t, h0), bCopy(t, m0)
	bSynthWake(h, m, "W20", n-3, -1, mc.Conv)
	bSynthCall(h, m, "call-3", "W21", mc.Conv, n-2)
	if v := bControlJudge(h, m); v.failsWith("call-3 heard W21") || v.exempt["refused-wake-question"] == 0 {
		t.Errorf("failed-save-seed-holds-earlier-word keeps with call-3 in the refused exchange's window: %v, refused-wake items %v; want audible", v.floorFails, v.exempt)
	}
	for _, mode := range []string{"opens", "keeps"} {
		h, m := boundaryControlPair(t, "row erased-wake-refused "+mode)
		if v := bControlJudge(h, m); v.exempt["refused-wake-question"] == 0 || v.silent("question")+v.silent("answer") > 0 {
			t.Errorf("erased-wake-refused %s: refused-wake items %v, SILENT %d; want audible", mode, v.exempt, v.silent("question")+v.silent("answer"))
		}
	}
}

// bLostCallKey is a random key in which call-1 runs hearing W3, its
// conversation closes by consent, and then W3's store fails.
const bLostCallKey = "Q Esx Q W Q f K T W Dr C Q P R F S O Enk Z C X Yh y o T T Q Y R Df De Dn T Dn V A v Dr A Q Q f U W Nx T N T Esk Dr I R Q L T Dn + T T Dn"

// Calls that heard a lost word: on bLostCallKey call-1 heard W3, ran
// before W3's Lost fact, and was done before it: lost-before-fact. With its
// run after the fact, with it still pending at the fact and not refused, or
// pending and then answered ok, I-own fails. On lost1c, call-1, pending at
// the fact and refused there for lost words, passes.
func TestBoundaryJudgeLostCallHeard(t *testing.T) {
	h, m := boundaryControlPair(t, bLostCallKey)
	c := slices.IndexFunc(h.Calls, func(c *bCall) bool { return c.ID == "call-1" })
	w := h.Words["W3"]
	if c < 0 || w == nil || w.LostAt <= 0 || !slices.Contains(h.Calls[c].Heard, "W3") {
		t.Fatalf("the random key: call-1 did not hear W3, or W3 has no Lost fact (%+v)", w)
	}
	if v := bControlJudge(h, m); v.ownFailsWith("the heard text of call-1", "W3") {
		t.Fatalf("the random key: call-1 (ran at %d, done at %d, W3 lost at %d) fails before the change: %v", h.Calls[c].RanAt, h.Calls[c].DoneAt, w.LostAt, v.fails)
	}
	for name, change := range map[string]func(c *bCall, at int){
		"its run after the fact": func(c *bCall, at int) { c.RanAt = at + 1 },
		"pending at the fact, not refused": func(c *bCall, at int) {
			c.DoneAt, c.Answered, c.Status, c.Reason = -1, -1, "", ""
		},
		"pending at the fact, then answered ok": func(c *bCall, at int) {
			c.DoneAt, c.Status, c.Reason = at+1, string(tools.StatusOK), ""
		},
	} {
		r := bCopy(t, h)
		change(r.Calls[c], w.LostAt)
		if v := bControlJudge(r, m); !v.ownFailsWith("the heard text of call-1", "W3") {
			t.Errorf("the random key with call-1 %s: no I-own failure on W3; fails %v (uses %v)", name, v.fails, v.uses)
		}
	}

	h, m = boundaryControlPair(t, "row lost1c opens")
	c = slices.IndexFunc(h.Calls, func(c *bCall) bool { return c.ID == "call-1" })
	if c < 0 {
		t.Fatalf("lost1c: no call-1")
	}
	lost := slices.IndexFunc(h.Calls[c].Heard, func(tok string) bool { w := h.Words[tok]; return w != nil && w.Lost > 0 })
	if lost < 0 || h.Calls[c].DoneAt != h.Words[h.Calls[c].Heard[lost]].LostAt || !strings.Contains(h.Calls[c].Reason, bRefusedLost) {
		t.Fatalf("lost1c: call-1 (%+v) heard no lost word, or was not refused for it at its Lost fact", h.Calls[c])
	}
	if v := bControlJudge(h, m); v.ownFailsWith("the heard text of call-1") {
		t.Errorf("lost1c: call-1, refused at the fact, fails: %v", v.fails)
	}
}

// In an exchange main only joined at a refused wake, only a tied
// call's question items of the wake's utterance or of words the head lost
// before it are audible. On failed-save-seed-holds-earlier-word's pair, as in "W F Dr K S F Dr W F Dr C
// A": W24 lost at the head, then the wake W25 that main joins into call-1's
// exchange and the head refuses; main's call-8 then hears W23, W24 and W25,
// the head's call-8 hears W23. W24 and W25 are audible and W23 is met. With
// the head's call-8 gone, W23's question item and call-8's answer item are
// SILENT; with W24 lost only after the wake, W24's item is SILENT.
func TestBoundaryJudgeRefusedJoin(t *testing.T) {
	h0, m0 := boundaryControlPair(t, "row failed-save-seed-holds-earlier-word opens")
	mc := bCallByID(m0, "call-1")
	if mc == nil || mc.Sent+3 >= len(m0.Steps) {
		t.Fatalf("failed-save-seed-holds-earlier-word opens: main's call-1 %+v leaves no three later steps", mc)
	}
	x := slices.Index(m0.Exchanges, bCallExchange(m0, mc))
	st := mc.Sent + 1
	build := func(lostAt int, headCall bool) (h, m *boundaryRecord) {
		h, m = bCopy(t, h0), bCopy(t, m0)
		for _, r := range []*boundaryRecord{h, m} {
			r.Words["W23"] = &bWord{Said: st - 1, Meeting: "A", Stored: st - 1, Deleted: -1, DecidedAt: -1}
		}
		m.Words["W24"] = &bWord{Said: st - 1, Meeting: "A", Stored: st - 1, Deleted: -1}
		h.Words["W24"] = &bWord{Said: st - 1, Stored: -1, Deleted: -1, DecidedAt: -1, Lost: lostAt, LostIn: "A", Current: "A"}
		bSynthWake(h, m, "W25", st, x, -1)
		m.Calls = append(m.Calls, &bCall{ID: "call-8", Conv: mc.Conv, Sent: st + 1, Ran: st + 1, RunSession: "A", Heard: []string{"W23", "W24", "W25"}, Status: string(tools.StatusOK), Answered: st + 1})
		if headCall {
			h.Calls = append(h.Calls, &bCall{ID: "call-8", Conv: mc.Conv, Sent: st + 1, Ran: st + 1, RunSession: "A", Heard: []string{"W23"}, Status: string(tools.StatusOK), Answered: st + 1, RanAt: -1, DoneAt: -1})
		}
		return h, m
	}
	h, m := build(st-1, true)
	v := bControlJudge(h, m)
	if v.exempt["refused-join-question"] < 2 || v.failsWith("call-8 heard") {
		t.Fatalf("failed-save-seed-holds-earlier-word with a refused join: refused-join items %v, fails %v; want W24 and W25 audible and W23 met", v.exempt, v.floorFails)
	}
	answers := v.silent("answer")
	h, m = build(st-1, false)
	if v := bControlJudge(h, m); !v.failsWith("call-8 heard W23") || v.silent("answer") <= answers {
		t.Errorf("failed-save-seed-holds-earlier-word with a refused join and no head call-8: W23's and the answer's items not SILENT: %v", v.floorFails)
	}
	h, m = build(st+2, true)
	if v := bControlJudge(h, m); !v.failsWith("call-8 heard W24") {
		t.Errorf("failed-save-seed-holds-earlier-word with W24 lost after the refused join: W24's item not SILENT: %v (counted %v)", v.floorFails, v.exempt)
	}
}

// Interim-only words: on "W I Esk" W3, which only an interim took, in the
// heard text of a call of A, the meeting current at its capture, placed in
// A by the manager, passes. With the call's meeting B, with W3 captured
// after a close, with the manager's placement of W3 B, with W3 not
// interim-only, or with W3 in a heard row of A (the head's own record),
// I-own fails.
func TestBoundaryJudgeInterimOnly(t *testing.T) {
	h, m := boundaryControlPair(t, "W I Esk")
	w := h.Words["W3"]
	call := slices.IndexFunc(h.Calls, func(c *bCall) bool { return slices.Contains(c.Heard, "W3") })
	if w == nil || !w.InterimOnly || w.Current != "A" || call < 0 || !slices.ContainsFunc(h.Placed, func(p bPlaced) bool { return p.Token == "W3" }) {
		t.Fatalf("W I Esk: W3 (%+v) is not interim-only of A, in no call, or never placed", w)
	}
	if v := bControlJudge(h, m); v.own["interim-only"][0] == 0 || v.ownFailsWith("W3") {
		t.Fatalf("W I Esk: interim-only %v, fails %v; want W3 counted and passing", v.own["interim-only"], v.fails)
	}
	// An earlier head wrote A's heard row with W3 (kept in testdata).
	if v := bControlJudge(bControlRecord(t, "W I Esk"), m); !v.ownFailsWith("row", "W3") {
		t.Errorf("W I Esk, the earlier head's record: W3 in A's heard row does not fail I-own; fails %v", v.fails)
	}
	for name, change := range map[string]func(r *boundaryRecord){
		"in a call of B": func(r *boundaryRecord) { r.Calls[call].RunSession = "B" },
		"in a heard row of B": func(r *boundaryRecord) {
			r.Rows = append(r.Rows, &bRow{Session: "B", Kind: "heard", Tokens: []string{"W3"}, Seen: len(r.Steps) - 1, Gone: -1, WrittenAt: -1})
		},
		"captured after close": func(r *boundaryRecord) { r.Words["W3"].AfterClose = true },
		"not interim-only":     func(r *boundaryRecord) { r.Words["W3"].InterimOnly = false },
		"placed in B": func(r *boundaryRecord) {
			for i := range r.Placed {
				if r.Placed[i].Token == "W3" {
					r.Placed[i].Meeting = "B"
				}
			}
		},
	} {
		r := bCopy(t, h)
		change(r)
		if v := bControlJudge(r, m); !v.ownFailsWith("W3") {
			t.Errorf("W I Esk with W3 %s: no I-own failure; fails %v", name, v.fails)
		}
	}
}

// boundaryControlRecords holds head records of earlier commits that some
// controls need because the head no longer makes them.
const boundaryControlRecords = "testdata/boundary-control-records.jsonl.gz"

// bControlRecord is the kept head record of key.
func bControlRecord(t *testing.T, key string) *boundaryRecord {
	t.Helper()
	recs, err := loadBoundaryFloor(boundaryControlRecords)
	if err != nil {
		t.Fatal(err)
	}
	r := recs.recs[key]
	if r == nil {
		t.Fatalf("%s holds no record of %q", boundaryControlRecords, key)
	}
	return r
}

// TestBoundaryJudgeLostRefusedWake shows that the lost-refused exception can
// fail. Main's records of a wake near a word whose segment write failed
// (lost1) and of one far from it (lost1f) are each made into a head record
// that refuses the wake, with the error sound and the refusal line at its
// delivery. The near wake's items are audible and break no I-final, and so
// are those of a copy whose last word is moved out of the widened span while
// its "Wispr," stays in it (only the wake's span overlaps); the far wake is
// SILENT and fails the immediate check; the near wake without its refusal
// line is SILENT.
func TestBoundaryJudgeLostRefusedWake(t *testing.T) {
	floor, err := loadBoundaryFloor(boundaryFloorDefault)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(key string, line bool) (h, m *boundaryRecord) {
		t.Helper()
		if m = floor.recs[key]; m == nil {
			t.Fatalf("the floor holds no record of %q", key)
		}
		lostIn := ""
		for _, w := range m.Words {
			if w.Lost > 0 {
				lostIn = w.LostIn
			}
		}
		if lostIn == "" {
			t.Fatalf("the floor's record of %q marks no lost word; regenerate it: %s", key, boundaryRegenerate)
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		h = &boundaryRecord{}
		if err := json.Unmarshal(raw, h); err != nil {
			t.Fatal(err)
		}
		if len(h.Wakes) != 1 || len(h.Wakes[0].Deliveries) == 0 {
			t.Fatalf("%q: want one delivered wake, have %d wakes", key, len(h.Wakes))
		}
		w := h.Wakes[0]
		at := w.Deliveries[0].Step
		for i := range w.Deliveries {
			w.Deliveries[i].Heard, w.Deliveries[i].Exchange, w.Deliveries[i].Chime = false, -1, false
		}
		h.Side, h.Exchanges, h.Convs, h.Calls, h.Rows = "head", nil, nil, nil, nil
		h.Sounds = []bSound{{Step: at, Event: "error_sound", Session: lostIn}}
		if line {
			h.Journal = append(h.Journal, bLine{Step: at, Text: "voice: refused a wake of meeting " + lostIn + ": " + bRefusedLost})
		}
		return h, m
	}
	judge := func(h, m *boundaryRecord) (counts map[string]bFloorCount, v *bVerdict) {
		v = &bVerdict{}
		boundaryJudgeFloor(h, m, v)
		boundaryJudgeFinal(h, m, v)
		counts = map[string]bFloorCount{}
		for k, c := range v.floor {
			kind := strings.Fields(k)[0]
			a := counts[kind]
			a.owed, a.audible, a.silent = a.owed+c.owed, a.audible+c.audible, a.silent+c.silent
			counts[kind] = a
		}
		return counts, v
	}
	allAudible := func(name string, h, m *boundaryRecord) {
		t.Helper()
		counts, v := judge(h, m)
		for _, kind := range []string{"wake", "question", "answer"} {
			if c := counts[kind]; c.owed == 0 || c.audible != c.owed || c.silent != 0 {
				t.Errorf("%s: the %s items are owed=%d audible=%d silent=%d, want all audible", name, kind, c.owed, c.audible, c.silent)
			}
		}
		if len(v.finalFails) > 0 {
			t.Errorf("%s: I-final failed: %v", name, v.finalFails)
		}
	}
	for _, mode := range []string{"opens", "keeps"} {
		h, m := refused("row lost1 "+mode, true)
		allAudible("lost1 "+mode, h, m)
		// The wake's last word 1.2 s to 1.4 s after the lost word's end, out
		// of its widened span; "Wispr," stays where lost1 has it.
		h, m = refused("row lost1 "+mode, true)
		var lostEnd float64
		for _, w := range h.Words {
			if w.Lost > 0 {
				lostEnd = w.Capture[1]
			}
		}
		last := h.Words[h.Wakes[0].Token]
		last.Capture = [2]float64{lostEnd + 1.2, lostEnd + 1.4}
		allAudible("lost1 "+mode+" with its last word out of the span", h, m)
		counts, v := judge(refused("row lost1f "+mode, true))
		if c := counts["wake"]; c.silent == 0 {
			t.Errorf("lost1f %s: the wake item is not SILENT (owed=%d audible=%d)", mode, c.owed, c.audible)
		}
		if v.final["immediate"][1] == 0 {
			t.Errorf("lost1f %s: the immediate check did not fail", mode)
		}
		counts, _ = judge(refused("row lost1 "+mode, false))
		if c := counts["wake"]; c.silent == 0 {
			t.Errorf("lost1 %s without its refusal line: the wake item is not SILENT (owed=%d audible=%d)", mode, c.owed, c.audible)
		}
	}
}

// A talk that opens and closes within one letter, undecided then, takes the
// meeting the manager placed its wake's token in: its seed keeps an I-own
// judgment. Only with no placement is it undecided-at-open, and not failed.
func TestBoundaryJudgeUnseenTalkSeed(t *testing.T) {
	judge := func(seed string, placed []bPlaced) *bVerdict {
		r := &boundaryRecord{
			Side: "head",
			Words: map[string]*bWord{
				"W1": {Said: 1, Meeting: "A", Stored: 2, Deleted: -1},
				"W2": {Said: 4, Meeting: "B", Stored: 6, Deleted: -1},
				"W3": {Said: 4, Meeting: "B", Stored: 6, Deleted: -1},
			},
			Wakes:  []*bWake{{Token: "W3", Said: 4, Deliveries: []bWakeSeen{{Step: 5, Exchange: -1}}}},
			Convs:  []*bConv{{Opened: 5, Unseen: true, Seed: []string{seed}}},
			Placed: placed,
		}
		v := &bVerdict{}
		boundaryJudgeOwn(r, v)
		// The placements here are made up to reach each case; I-own at the
		// manager, which compares them with the store, is not this test's.
		v.fails = slices.DeleteFunc(v.fails, func(f string) bool { return strings.HasPrefix(f, "I-own at-manager:") })
		return v
	}
	inB := []bPlaced{{Token: "W3", Meeting: "B"}}
	if v := judge("W1", inB); v.own["declared-only"] != [2]int{1, 1} || len(v.fails) != 1 {
		t.Errorf("a seed word A stores, the wake placed in B: declared-only %v, fails %v; want 1 checked, 1 failed", v.own["declared-only"], v.fails)
	}
	if v := judge("W2", inB); v.own["declared-only"] != [2]int{1, 0} || len(v.fails) != 0 {
		t.Errorf("a seed word B stores, the wake placed in B: declared-only %v, fails %v; want 1 checked, 0 failed", v.own["declared-only"], v.fails)
	}
	if v := judge("W1", []bPlaced{{Token: "W3", Meeting: ""}}); v.own["declared-only"] != [2]int{1, 1} || len(v.fails) != 1 {
		t.Errorf("a seed word A stores, the wake placed in no meeting: declared-only %v, fails %v; want 1 checked, 1 failed", v.own["declared-only"], v.fails)
	}
	// An undecided placement goes through the naming finish() uses, so a
	// name that is no longer "?" makes this case fail.
	created := []string{"id-a", "id-b"}
	if got := bPlacementName(created, "id-b"); got != "B" {
		t.Errorf("the placement name of the second session is %q; want B", got)
	}
	if v := judge("W1", []bPlaced{{Token: "W3", Meeting: bPlacementName(created, "?")}}); v.own["undecided-at-open"] != [2]int{1, 0} || len(v.fails) != 0 {
		t.Errorf("no resolved placement: undecided-at-open %v, fails %v; want 1 checked, 0 failed", v.own["undecided-at-open"], v.fails)
	}
}

// bWindowRecord is a synthetic head record for the window rules:
// A stores W1; W3 is said at step 3 after A's close while A is current, and
// B stores it at step 10, after A's retried end returned at step 7. W3's
// interim at step 4 is placed Decided(A), its final at step 9 Decided(B).
// Conversation 0 of A opens at step 4 seeded with W1, and its call-1 runs
// at step 5 hearing W3.
func bWindowRecord() *boundaryRecord {
	return &boundaryRecord{
		Side:     "head",
		Sessions: []string{"A", "B"},
		Ended:    map[string]int{"A": 7},
		Deleted:  map[string]int{},
		Erased:   map[string]int{},
		Words: map[string]*bWord{
			"W1": {Said: 0, Class: "open", Meeting: "A", Stored: 0, Deleted: -1, Current: "A"},
			"W3": {Said: 3, Class: "save", Meeting: "B", Stored: 10, Deleted: -1, AfterClose: true, Current: "A"},
		},
		Convs: []*bConv{{Opened: 4, Meeting: "A", Decided: true, RunSessions: []string{"A"}, Seed: []string{"W1"}, StartSession: "A", ReadAt: -1}},
		Calls: []*bCall{{ID: "call-1", Sent: 5, Conv: 0, Taken: true, Ran: 5, RunSession: "A", Heard: []string{"W3"}, Status: string(tools.StatusOK), Answered: 6, RanAt: -1, DoneAt: -1}},
		Placed: []bPlaced{
			{Token: "W1", Step: 0, Final: true, Decided: true, Meeting: "A"},
			{Token: "W3", Step: 4, Final: false, Decided: true, Meeting: "A"},
			{Token: "W3", Step: 9, Final: true, Decided: true, Meeting: "B"},
		},
	}
}

// bJudgeOwnOnly is I-own, with I-own at the manager, on r alone.
func bJudgeOwnOnly(r *boundaryRecord) *bVerdict {
	v := &bVerdict{}
	boundaryJudgeOwn(r, v)
	return v
}

// A word a meeting stores is never
// interim-only: a seed of A holding W3, which B stores, fails I-own even
// with W3's interim_only forced true; the same W3 in the heard text of a
// call of A run while A's end was under way is counted save-window-call.
func TestBoundaryJudgeStoredWordNotInterimOnly(t *testing.T) {
	base := bWindowRecord()
	base.Calls = nil
	if v := bJudgeOwnOnly(base); len(v.fails) != 0 {
		t.Fatalf("the window record with no call fails I-own: %v", v.fails)
	}
	r := bWindowRecord()
	r.Calls = nil
	r.Convs[0].Seed = append(r.Convs[0].Seed, "W3")
	r.Words["W3"].InterimOnly = true
	if v := bJudgeOwnOnly(r); !v.ownFailsWith("the seed of conversation 0", "W3", "B stores") || v.own["interim-only"][0] != 0 {
		t.Errorf("a seed of A holding W3, which B stores, interim_only forced: fails %v, interim-only %v; want an I-own failure and no interim-only check", v.fails, v.own["interim-only"])
	}
	r = bWindowRecord()
	r.Words["W3"].InterimOnly = true
	if v := bJudgeOwnOnly(r); v.uses[bSaveWindowCall] != 1 || len(v.fails) != 0 {
		t.Errorf("W3 in the heard text of a call of A run while A's end was under way: save-window-call %d, fails %v; want 1 use and no failure", v.uses[bSaveWindowCall], v.fails)
	}
}

// In the window record, call-1 of A runs before A's
// retried end returns and hears W3, which was captured after A's close and
// is stored in B: one save-window-call, and W3's interim placement A is
// counted at the manager, not failed. Each change fails: call-1 run after
// A's end returned; W3 captured before the close (at the call and at the
// manager); W3 in a seed of A; W3 in A's heard or said row; the final,
// which stored W3, placed in A.
func TestBoundaryJudgeWindowCallByCaptureTime(t *testing.T) {
	v := bJudgeOwnOnly(bWindowRecord())
	if v.uses[bSaveWindowCall] != 1 || len(v.fails) != 0 || v.exempt["at-manager-window-interim"] != 1 || v.exempt["window-call-next-meeting"] != 1 || v.exempt["window-call-interim-placed"] != 1 {
		t.Fatalf("the window record: save-window-call %d, counted %v, fails %v; want 1 use, the interim counted at the manager, no failure", v.uses[bSaveWindowCall], v.exempt, v.fails)
	}
	for name, tc := range map[string]struct {
		change func(r *boundaryRecord)
		subs   [][]string
	}{
		"call-1 run after A's end returned": {func(r *boundaryRecord) { r.Calls[0].Ran, r.Calls[0].Answered = 8, 8 }, [][]string{{"the heard text of call-1", "W3"}}},
		"W3 captured before the close":      {func(r *boundaryRecord) { r.Words["W3"].AfterClose = false }, [][]string{{"the heard text of call-1", "W3"}, {"at-manager", "W3", "interim take"}}},
		"W3 in a seed of A":                 {func(r *boundaryRecord) { r.Convs[0].Seed = append(r.Convs[0].Seed, "W3") }, [][]string{{"the seed of conversation 0", "W3"}}},
		"W3 in A's heard row": {func(r *boundaryRecord) {
			r.Rows = append(r.Rows, &bRow{Session: "A", Kind: "heard", Tokens: []string{"W3"}, Seen: 8, Gone: -1, WrittenAt: -1})
		}, [][]string{{"a heard row", "W3"}}},
		"W3 in A's said row": {func(r *boundaryRecord) {
			r.Rows = append(r.Rows, &bRow{Session: "A", Kind: "said", Tokens: []string{"W3"}, Seen: 6, Gone: -1, WrittenAt: -1})
		}, [][]string{{"a said row", "W3"}}},
		"the storing final placed in A": {func(r *boundaryRecord) { r.Placed[2].Meeting = "A" }, [][]string{{"at-manager", "W3", "final take"}}},
	} {
		r := bWindowRecord()
		tc.change(r)
		v := bJudgeOwnOnly(r)
		for _, subs := range tc.subs {
			if !v.ownFailsWith(subs...) {
				t.Errorf("%s: no I-own failure holding %q; fails %v", name, subs, v.fails)
			}
		}
	}
}

// On moved-wake-in-save-window-answered's head record W3's interim at
// step 3 is placed Undecided, no fact decides its epoch, and its final at
// step 5 is placed and stored in A: it passes, the interim counted
// at-manager-epoch-open. With a Started(B) fact that decides the interim's
// epoch, or with the interim placed Decided(B), I-own at the manager fails.
func TestBoundaryJudgeUndecidedTakeEpoch(t *testing.T) {
	for _, mode := range []string{"opens", "keeps"} {
		key := "row moved-wake-in-save-window-answered " + mode
		h, _ := boundaryControlPair(t, key)
		i := slices.IndexFunc(h.Placed, func(p bPlaced) bool { return p.Token == "W3" && !p.Final && !p.Decided })
		if i < 0 || h.Words["W3"] == nil || h.Words["W3"].Meeting != "A" {
			t.Fatalf("%s: W3 has no undecided interim take, or A does not store it: %+v %+v", key, h.Placed, h.Words["W3"])
		}
		if v := bJudgeOwnOnly(h); v.ownFailsWith("at-manager", "W3") || v.exempt["at-manager-epoch-open"] == 0 {
			t.Errorf("%s: fails %v, epoch-open %d; want W3's interim counted and no at-manager failure", key, v.fails, v.exempt["at-manager-epoch-open"])
		}
		r := bCopy(t, h)
		n := 0
		for _, f := range r.Facts {
			n = max(n, f.N)
		}
		r.Facts = append(r.Facts, bFact{N: n + 1, Step: len(r.Steps) - 1, Kind: "Started", Session: "B", Epochs: []uint64{r.Placed[i].Epoch}})
		if v := bJudgeOwnOnly(r); !v.ownFailsWith("at-manager", "W3", "undecided") {
			t.Errorf("%s with Started(B) deciding W3's interim epoch: fails %v; want an at-manager failure", key, v.fails)
		}
		r = bCopy(t, h)
		r.Placed[i].Decided, r.Placed[i].Epoch, r.Placed[i].Meeting = true, 0, "B"
		if v := bJudgeOwnOnly(r); !v.ownFailsWith("at-manager", "W3", "interim take") {
			t.Errorf("%s with W3's interim placed Decided(B): fails %v; want an at-manager failure", key, v.fails)
		}
	}
}

// The rows whose order a Settled fact must take are checked against the
// step the manager appended the fact in, not the later step it reached the
// loop in; W5's dropped take by the epoch its take placed it in. On the
// head's records of the paused-start rows, a Settled appended one step late,
// W5's take placed in another epoch, or a delivered result carrying W5 must
// each make the row fail; the unchanged records have none of these lines.
func TestBoundaryJudgeSettledAppendStep(t *testing.T) {
	late := func(r *boundaryRecord, why, session string) {
		t.Helper()
		f := bFactOf(r, "Settled", session, why)
		if f == nil {
			t.Fatalf("no Settled(%q, %s) in %v", session, why, r.Facts)
		}
		f.Appended++
	}
	w5 := func(r *boundaryRecord) *bTake {
		t.Helper()
		i := slices.IndexFunc(r.Takes, func(tk bTake) bool { return tk.Token == "W5" && tk.Final })
		if i < 0 {
			t.Fatalf("W5 has no final take in %+v", r.Takes)
		}
		return &r.Takes[i]
	}
	for _, mode := range []string{"opens", "keeps"} {
		for _, tc := range []struct {
			row    string
			check  func(*boundaryRecord) []string
			change map[string]func(*boundaryRecord)
			want   map[string]string
		}{
			{"failed-start-while-paused-gives-word-to-old", bR10a2, map[string]func(*boundaryRecord){
				"the dropped Settled one step late": func(r *boundaryRecord) { late(r, "dropped", "") },
				"the paused Settled one step late":  func(r *boundaryRecord) { late(r, "paused", "A") },
				"W5's take in another epoch":        func(r *boundaryRecord) { w5(r).Epoch++ },
				"W5's result delivered":             func(r *boundaryRecord) { w5(r).Delivered = true },
			}, map[string]string{
				"the dropped Settled one step late": "Settled(\"\", dropped) was appended at step",
				"the paused Settled one step late":  "Settled(A, paused) was appended at step",
				"W5's take in another epoch":        "not the epoch W5's take placed it in",
				"W5's result delivered":             "a delivered result carries W5",
			}},
			{"paused-claim-drops-take", bR10b2, map[string]func(*boundaryRecord){
				"the dropped Settled one step late": func(r *boundaryRecord) { late(r, "dropped", "") },
			}, map[string]string{
				"the dropped Settled one step late": "Settled(\"\", dropped) was appended at step",
			}},
		} {
			key := "row " + tc.row + " " + mode
			h, _ := boundaryControlPair(t, key)
			holds := func(lines []string, sub string) bool {
				return slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, sub) })
			}
			got := tc.check(h)
			for _, sub := range tc.want {
				if holds(got, sub) {
					t.Fatalf("%s unchanged: the row already says %q: %v", key, sub, got)
				}
			}
			for name, change := range tc.change {
				r := bCopy(t, h)
				change(r)
				if got := tc.check(r); !holds(got, tc.want[name]) {
					t.Errorf("%s with %s: no line holding %q; the row says %v", key, name, tc.want[name], got)
				}
			}
		}
	}
}

// bHighCount is the highest delivery count r records for any item.
func bHighCount(r *boundaryRecord) int {
	hi := 0
	for _, c := range r.Convs {
		hi = max(hi, c.ReadAt, c.ClosedAt)
	}
	for _, c := range r.Calls {
		hi = max(hi, c.RanAt, c.DoneAt)
	}
	for _, row := range r.Rows {
		hi = max(hi, row.WrittenAt)
	}
	for _, f := range r.Facts {
		hi = max(hi, f.N)
	}
	return hi
}

// bOpenWakeRecord is the window record with call-1 run at step 8, after
// A's retried end returned at step 7, in an exchange opened at step 4 by
// W2, a wake said while A was open (class open): neither A's end window nor
// window-question covers call-1. Call-1's run is at delivery count 5.
func bOpenWakeRecord() *boundaryRecord {
	r := bWindowRecord()
	r.Words["W2"] = &bWord{Said: 4, Class: "open", Meeting: "A", Stored: 4, Deleted: -1, Current: "A"}
	r.Exchanges = []*bExchange{{Opened: 4, Conv: 0, EndedAt: -1, Lived: []bMeetingAt{{Step: 4, Meeting: "A", Decided: true}}, Heard: []bAt{{Step: 4, Tokens: []string{"W2", "W3"}}}}}
	r.Wakes = []*bWake{{Token: "W2", Said: 4, Deliveries: []bWakeSeen{{Step: 4, Heard: true, Exchange: 0}}}}
	r.Calls[0].Ran, r.Calls[0].Answered, r.Calls[0].RanAt = 8, 9, 5
	return r
}

// bFinalOnly is I-final on r alone, with no floor.
func bFinalOnly(r *boundaryRecord) *bVerdict {
	v := &bVerdict{}
	boundaryJudgeFinal(r, nil, v)
	return v
}

// At the head a token is also decided when the fact that decides it
// reached the loop by the item's count. failed-save-late-wake-stays-in-old's W3 (in a seed and a call)
// and late1's W8 (in B's heard row) pass; with W3's or W8's decided_at
// moved above every count the record holds, each fails I-final. A call run
// after A's end returned, in an exchange a wake said while A was open
// opened, passes with its heard W3 decided by its run's count, and fails
// with W3 decided only after it.
func TestBoundaryJudgeDecidedByFact(t *testing.T) {
	for _, tc := range []struct{ key, tok, in string }{{"row failed-save-late-wake-stays-in-old opens", "W3", ""}, {bControlLate1, "W8", "row"}} {
		h, m := boundaryControlPair(t, tc.key)
		v := bControlJudge(h, m)
		if v.failsWith("I-final", tc.in, tc.tok) || v.exempt["final:decided-by-fact"] == 0 {
			t.Errorf("%s: decided-by-fact %d, I-final fails %v; want %s passing by its fact", tc.key, v.exempt["final:decided-by-fact"], v.finalFails, tc.tok)
		}
		r := bCopy(t, h)
		if r.Words[tc.tok] == nil {
			t.Fatalf("%s: no word %s", tc.key, tc.tok)
		}
		r.Words[tc.tok].DecidedAt = bHighCount(r) + 1
		if v := bControlJudge(r, m); !v.failsWith("I-final", tc.in, tc.tok, "not decided then") {
			t.Errorf("%s with %s decided after every item: I-final fails %v; want %s failing", tc.key, tc.tok, v.finalFails, tc.tok)
		}
	}
	r := bOpenWakeRecord()
	if w, c := r.Words["W3"], r.Calls[0]; !w.AfterClose || w.Stored <= c.Ran || bInEndWindow(r, "A", c.Ran) {
		t.Fatalf("the open-wake record: W3 %+v, call-1 %+v; want W3 captured after A's close, stored after the run, and the run after A's end returned", w, c)
	}
	r.Words["W3"].DecidedAt = 5
	if v := bFinalOnly(r); len(v.finalFails) != 0 || v.exempt["final:decided-by-fact"] != 1 {
		t.Errorf("a call run after A's end returned, W3 decided at its run's count: decided-by-fact %d, fails %v; want a pass by its fact", v.exempt["final:decided-by-fact"], v.finalFails)
	}
	r.Words["W3"].DecidedAt = 6
	if v := bFinalOnly(r); !v.failsWith("I-final", "call-1", "W3") {
		t.Errorf("a call run after A's end returned, W3 decided after its run: fails %v; want an I-final failure", v.finalFails)
	}
}

// A call of A run while A's end is under way (in failed-save-call-not-timed-out, before the delivery
// step of A's failed Settled, as A's end never completes) hears a word
// captured after A's close that is still undecided at its run:
// window-call-undecided. Each condition broken fails: the run moved after
// that Settled's delivery with the word stored and decided after the new
// run (I-final); a word captured before the close, undecided and stored in
// another meeting (I-own); a word decided to no meeting by the run's count
// (I-own), while the same word decided after the run passes.
func TestBoundaryJudgeWindowCallUndecided(t *testing.T) {
	h, m := boundaryControlPair(t, "row failed-save-call-not-timed-out opens")
	var c *bCall
	var tok string
	for _, cc := range h.Calls {
		for _, tk := range cc.Heard {
			if cc.Ran >= 0 && bWindowClass(h, tk, cc.RunSession, cc.Ran, cc) == bWindowCallUndecided {
				c, tok = cc, tk
			}
		}
	}
	settle := bLastFailedSettle(h, "A")
	if c == nil || settle < 0 || c.RanAt <= 0 {
		t.Fatalf("failed-save-call-not-timed-out: no call heard a word in window-call-undecided (calls %+v, A's failed Settled delivered at %d)", h.Calls, settle)
	}
	if v := bControlJudge(h, m); v.failsWith(c.ID, tok) || v.uses[bWindowCallUndecided] == 0 {
		t.Fatalf("failed-save-call-not-timed-out: window-call-undecided %d, fails %v %v; want %s of %s passing", v.uses[bWindowCallUndecided], v.fails, v.finalFails, tok, c.ID)
	}
	ci := slices.Index(h.Calls, c)
	r := bCopy(t, h)
	rc, w := r.Calls[ci], r.Words[tok]
	rc.Ran = settle
	rc.Answered = max(rc.Answered, settle)
	w.Stored, w.DecidedAt = settle+1, bHighCount(r)+1
	if v := bControlJudge(r, m); !v.failsWith("I-final", c.ID, tok) {
		t.Errorf("failed-save-call-not-timed-out with %s run at A's failed Settled's step %d: I-final fails %v; want %s failing", c.ID, settle, v.finalFails, tok)
	}
	add := func(w *bWord) *boundaryRecord {
		r := bCopy(t, h)
		r.Words["W90"] = w
		r.Calls[ci].Heard = append(r.Calls[ci].Heard, "W90")
		return r
	}
	before := &bWord{Said: c.Ran, Class: "open", Meeting: "B", Stored: c.Ran + 1, Deleted: -1, Current: "A", DecidedAt: c.RanAt + 1}
	if v := bControlJudge(add(before), m); !v.ownFailsWith(c.ID, "W90") {
		t.Errorf("failed-save-call-not-timed-out with %s hearing a word captured before the close, stored in B: I-own fails %v; want W90 failing", c.ID, v.fails)
	}
	none := &bWord{Said: c.Ran, Class: w.Class, Stored: -1, Deleted: -1, AfterClose: true, Current: "A", DecidedAt: c.RanAt}
	if v := bControlJudge(add(none), m); !v.ownFailsWith(c.ID, "W90", "no meeting stores") {
		t.Errorf("failed-save-call-not-timed-out with %s hearing a word decided to no meeting by its run: I-own fails %v; want W90 failing", c.ID, v.fails)
	}
	late := *none
	late.DecidedAt = c.RanAt + 1
	if v := bControlJudge(add(&late), m); v.ownFailsWith("W90") || v.failsWith("I-final", "W90") {
		t.Errorf("failed-save-call-not-timed-out with %s hearing a word decided to no meeting after its run: fails %v %v; want a pass", c.ID, v.fails, v.finalFails)
	}
}

// A seed token of the talk's own undecided epoch shares its fate: on
// late1, a seed token whose storing take is of the conversation's epoch,
// which a fact decides to the conversation's meeting or to none, passes
// I-final as seed-same-epoch. With the take in another epoch, or with the
// epoch's fact naming another meeting, it fails.
func TestBoundaryJudgeSeedSameEpoch(t *testing.T) {
	h, m := boundaryControlPair(t, bControlLate1)
	var th bThing
	tok := ""
	for _, t2 := range boundaryThings(h) {
		for _, tk := range t2.tokens {
			if t2.conv >= 0 && bIsWord(tk) && bFinalVia(h, t2, tk) == "seed-same-epoch" {
				th, tok = t2, tk
			}
		}
	}
	if tok == "" {
		t.Fatalf("late1: no seed token in seed-same-epoch (convs %+v)", h.Convs)
	}
	if v := bControlJudge(h, m); v.failsWith("I-final", th.what, tok) {
		t.Fatalf("late1: %s of %s fails I-final: %v", tok, th.what, v.finalFails)
	}
	var takes []int
	for i, pl := range h.Placed {
		if pl.Token == tok {
			takes = append(takes, i)
		}
	}
	var pls []bPlaced
	for _, i := range takes {
		pls = append(pls, h.Placed[i])
	}
	store := takes[bStoringTake(pls)]
	r := bCopy(t, h)
	r.Placed[store].Epoch += 100
	if v := bControlJudge(r, m); !v.failsWith("I-final", th.what, tok) {
		t.Errorf("late1 with %s's take in another epoch: I-final fails %v; want %s failing", tok, v.finalFails, tok)
	}
	r = bCopy(t, h)
	other := ""
	for _, s := range r.Sessions {
		if s != th.meeting {
			other = s
		}
	}
	for i := range r.Facts {
		if (r.Facts[i].Kind == "Started" || r.Facts[i].Kind == "Settled") && slices.Contains(r.Facts[i].Epochs, r.Placed[store].Epoch) {
			r.Facts[i].Session = other
			break
		}
	}
	if v := bControlJudge(r, m); !v.failsWith("I-final", th.what, tok) {
		t.Errorf("late1 with %s's epoch decided to %s: I-final fails %v; want %s failing", tok, other, v.finalFails, tok)
	}
}

// bQuestionRecord: A's retried end returns at step 7 and B stores W3 and
// W4 at step 10. W3 is the wake said at step 5 in A's save window (class
// save, current A); its exchange heard W3 and W4 at step 5, and its call-1
// of A runs at step 8, after ended[A], at count 6, while the talk is open
// (it closes at count 20).
func bQuestionRecord() *boundaryRecord {
	word := func() *bWord {
		return &bWord{Said: 5, Class: "save", Meeting: "B", Stored: 10, Deleted: -1, AfterClose: true, Current: "A", DecidedAt: 8}
	}
	return &boundaryRecord{
		Side:      "head",
		Sessions:  []string{"A", "B"},
		Ended:     map[string]int{"A": 7},
		Deleted:   map[string]int{},
		Erased:    map[string]int{},
		Words:     map[string]*bWord{"W3": word(), "W4": word()},
		Exchanges: []*bExchange{{Opened: 5, Conv: 0, EndedAt: -1, Lived: []bMeetingAt{{Step: 5, Meeting: "A", Decided: true}}, Heard: []bAt{{Step: 5, Tokens: []string{"W3", "W4"}}}}},
		Wakes:     []*bWake{{Token: "W3", Said: 5, Deliveries: []bWakeSeen{{Step: 5, Heard: true, Exchange: 0}}}},
		Convs:     []*bConv{{Opened: 5, Meeting: "A", Decided: true, RunSessions: []string{"A"}, StartSession: "A", ReadAt: 4, ClosedAt: 20}},
		Calls:     []*bCall{{ID: "call-1", Sent: 8, Conv: 0, Taken: true, Ran: 8, RunSession: "A", Heard: []string{"W3", "W4"}, Status: string(tools.StatusOK), Answered: 9, RanAt: 6, DoneAt: 7}},
	}
}

// A call of an exchange a wake in A's save window opened may hear, after
// A's end returned and until the talk closes, what the exchange heard
// before the end returned, though B stores it: window-question, in I-own
// and I-final. Each change fails: the exchange opened after ended[A]; W4
// heard only at ended[A]; the call run after the talk's close (I-own
// and I-final); W4 in a seed; W4 in a heard row; the wake said while A was
// open (class open); A's end never completed (no ended[A]; its failed
// Settled delivered before the call, so no window class applies; I-own and
// I-final).
func TestBoundaryJudgeWindowQuestion(t *testing.T) {
	judge := func(r *boundaryRecord) *bVerdict {
		v := bJudgeOwnOnly(r)
		boundaryJudgeFinal(r, nil, v)
		return v
	}
	if v := judge(bQuestionRecord()); v.uses[bWindowQuestion] != 2 || len(v.fails) != 0 || len(v.finalFails) != 0 {
		t.Fatalf("the question record: window-question %d, fails %v %v; want 2 uses and no failure", v.uses[bWindowQuestion], v.fails, v.finalFails)
	}
	for name, tc := range map[string]struct {
		change func(r *boundaryRecord)
		final  bool
	}{
		"the exchange opened after ended[A]": {func(r *boundaryRecord) {
			r.Exchanges[0].Opened, r.Wakes[0].Deliveries[0].Step = 8, 8
		}, false},
		"W4 heard at ended[A]": {func(r *boundaryRecord) {
			r.Exchanges[0].Heard = []bAt{{Step: 5, Tokens: []string{"W3"}}, {Step: 7, Tokens: []string{"W4"}}}
		}, false},
		"the call run after the talk closed": {func(r *boundaryRecord) { r.Convs[0].ClosedAt = 5 }, true},
		"W4 in a seed":                       {func(r *boundaryRecord) { r.Convs[0].Seed = []string{"W4"} }, false},
		"W4 in a heard row": {func(r *boundaryRecord) {
			r.Rows = []*bRow{{Session: "A", Kind: "heard", Tokens: []string{"W4"}, Seen: 9, Gone: -1, WrittenAt: -1}}
		}, false},
		"the wake said while A was open": {func(r *boundaryRecord) { r.Words["W3"].Class, r.Words["W3"].AfterClose = "open", false }, false},
		"A's end never completed": {func(r *boundaryRecord) {
			delete(r.Ended, "A")
			r.Facts = []bFact{{N: 5, Step: 7, Appended: 7, Kind: "Settled", Session: "A", Why: "failed"}}
		}, true},
	} {
		r := bQuestionRecord()
		tc.change(r)
		v := judge(r)
		if !v.ownFailsWith("W4") {
			t.Errorf("%s: no I-own failure on W4; fails %v", name, v.fails)
		}
		if tc.final && !v.failsWith("I-final", "W4") {
			t.Errorf("%s: no I-final failure on W4; fails %v", name, v.finalFails)
		}
	}
}

// A call heard token only an interim took, captured in the call's meeting
// before a close, passes I-final as interim-only; captured after the
// close, in a call run after A's end returned, it fails. A stored word,
// undecided at the run of such a call, whose exchange a wake said while A
// was open opened, fails too.
func TestBoundaryJudgeInterimOnlyFinal(t *testing.T) {
	r := bOpenWakeRecord()
	r.Words["W5"] = &bWord{Said: 6, Class: "open", Stored: -1, Deleted: -1, Current: "A", InterimOnly: true}
	r.Calls[0].Heard = []string{"W5"}
	if v := bFinalOnly(r); len(v.finalFails) != 0 || v.exempt["final:interim-only"] != 1 {
		t.Errorf("an interim-only W5 of A in call-1: interim-only %d, fails %v; want a pass", v.exempt["final:interim-only"], v.finalFails)
	}
	r.Words["W5"].AfterClose = true
	if v := bFinalOnly(r); !v.failsWith("I-final", "W5") {
		t.Errorf("an interim-only W5 captured after the close: fails %v; want an I-final failure", v.finalFails)
	}
	r = bOpenWakeRecord()
	r.Words["W3"].DecidedAt = bHighCount(r) + 1
	if v := bFinalOnly(r); !v.failsWith("I-final", "W3") {
		t.Errorf("a stored W3 undecided at call-1's run: fails %v; want an I-final failure", v.finalFails)
	}
}

// bJudgeControlKey judges the head's run of key against the floor and
// returns both records and the verdict.
func bJudgeControlKey(t *testing.T, key string) (h, m *boundaryRecord, v *bVerdict) {
	t.Helper()
	h, m = boundaryControlPair(t, key)
	return h, m, bControlJudge(h, m)
}

// Each narrowing of I-floor takes out only items that would fail, and its
// fault makes the item SILENT again.
//   - exempt-delivery: in save-window-call-runs-at-once the head's call-1 hears W3 through
//     save-window-call; without W3 in call-1's heard text the item is
//     SILENT.
//   - deleted-before-call: in erased-wake-not-heard-in-next the wake's meeting is deleted before the
//     calls; with the delete moved after them and call-1 gone, SILENT.
//   - deleted-meeting-refusal: in short the answer's meeting is deleted
//     and the head refuses call-1; without the refusal, SILENT.
func TestBoundaryJudgeFloorNarrowings(t *testing.T) {
	for _, tc := range []struct {
		name, key, class string
		fault            func(h *boundaryRecord)
	}{
		{"exempt-delivery", "row save-window-call-runs-at-once opens", "exempt-delivery:", func(h *boundaryRecord) {
			for _, c := range h.Calls {
				if c.ID == "call-1" {
					c.Heard = slices.DeleteFunc(c.Heard, func(s string) bool { return s == "W3" })
				}
			}
		}},
		{"deleted-before-call", "row erased-wake-not-heard-in-next opens", "deleted-before-call", func(h *boundaryRecord) {
			for s, at := range h.Deleted {
				if at <= 12 {
					h.Deleted[s] = 19
				}
			}
			for s, at := range h.Erased {
				if at <= 12 {
					h.Erased[s] = 19
				}
			}
			for _, w := range h.Words {
				if w.Deleted >= 0 && w.Deleted <= 12 {
					w.Deleted = 19
				}
			}
			h.Calls = slices.DeleteFunc(h.Calls, func(c *bCall) bool { return c.ID == "call-1" })
		}},
		{"deleted-meeting-refusal", "row short opens", "deleted-meeting-refusal", func(h *boundaryRecord) {
			for _, c := range h.Calls {
				if c.ID == "call-1" {
					c.Status, c.Reason, c.Answered = "", "", -1
				}
			}
		}},
	} {
		h, m, v := bJudgeControlKey(t, tc.key)
		n := 0
		for name, k := range v.exempt {
			if strings.HasPrefix(name, tc.class) {
				n += k
			}
		}
		if n == 0 || v.silent("question")+v.silent("answer") != 0 {
			t.Errorf("%s on %q: %d items counted, SILENT %v; want items counted and none SILENT", tc.name, tc.key, n, v.floorFails)
			continue
		}
		r := bCopy(t, h)
		tc.fault(r)
		if v := bControlJudge(r, m); v.silent("question")+v.silent("answer") == 0 {
			t.Errorf("%s fault on %q: no SILENT item; floor fails %v (counted %v)", tc.name, tc.key, v.floorFails, v.exempt)
		}
	}
}

// no-owner-exchange: in next-interim-and-final-not-in-old main's call-1 heard W4 across a boundary, and
// no head exchange of W4's owner was open at W4's step, so the item is not
// owed. Each fault makes it SILENT: an exchange of the owner that ended
// before W4's step at no Ended or Started fact; an exchange of the owner
// open at W4's step; an exchange of the owner whose end, at no fact, has a
// count whose latest step is at or after W4's step. In save-window-call-runs-at-once the head's call-1
// without its own wake word,
// with no exchange of the owner, is SILENT. In stopped-meeting-wake-stays-in-own, a head conversation of
// B open at call-2's step whose call-2 does not hear W4 makes call-2's
// items SILENT.
func TestBoundaryJudgeNoOwnerExchange(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "row next-interim-and-final-not-in-old opens")
	w := h.Words["W4"]
	owner, _, _ := boundaryOwner(h, "W4")
	if w == nil || v.exempt["no-owner-exchange"] == 0 || v.silent("question") != 0 {
		t.Fatalf("next-interim-and-final-not-in-old: no-owner-exchange %d, floor fails %v; want W4's item counted and none SILENT", v.exempt["no-owner-exchange"], v.floorFails)
	}
	ended := -1
	for i := 0; i < w.Said && ended < 0; i++ {
		if d := h.Steps[i].Delivered; len(d) == 2 {
			for n := d[0]; n <= d[1]; n++ {
				if !slices.ContainsFunc(h.Facts, func(f bFact) bool { return f.N == n }) {
					ended = n
					break
				}
			}
		}
	}
	if ended < 0 {
		t.Fatalf("next-interim-and-final-not-in-old: no delivery count before W4's step %d that is not a fact's", w.Said)
	}
	late := -1 // a count, no fact's, delivered before W4's step and still the count at it
	for n := 1; n <= bCountBy(h, w.Said); n++ {
		if bStepOfN(h, n) >= 0 && bStepOfN(h, n) < w.Said && bLastStepOfN(h, n) >= w.Said && !slices.ContainsFunc(h.Facts, func(f bFact) bool { return f.N == n }) {
			late = n
		}
	}
	if late < 0 {
		t.Fatalf("next-interim-and-final-not-in-old: no count, not a fact's, delivered before W4's step %d and still the count at it", w.Said)
	}
	for name, x := range map[string]*bExchange{
		"ended early by no fact": {Opened: 0, Conv: -1, EndedAt: ended, Lived: []bMeetingAt{{Step: 0, Meeting: owner, Decided: true}}},
		"ended by no fact at a count whose latest step is W4's or later": {Opened: 0, Conv: -1, EndedAt: late, Lived: []bMeetingAt{{Step: 0, Meeting: owner, Decided: true}}},
		"open at W4's step": {Opened: w.Said, Conv: -1, EndedAt: -1, Lived: []bMeetingAt{{Step: w.Said, Meeting: owner, Decided: true}}},
	} {
		r := bCopy(t, h)
		r.Exchanges = append(r.Exchanges, x)
		if v := bControlJudge(r, m); v.silent("question") == 0 {
			t.Errorf("next-interim-and-final-not-in-old with an exchange of %s %s: no SILENT question; floor fails %v", owner, name, v.floorFails)
		}
	}
	h, m = boundaryControlPair(t, "row save-window-call-runs-at-once opens")
	r := bCopy(t, h)
	hc := bCallByID(r, "call-1")
	if hc == nil || !slices.Contains(hc.Heard, "W3") {
		t.Fatalf("save-window-call-runs-at-once: the head's call-1 does not hear W3: %+v", hc)
	}
	wOwner, _, _ := boundaryOwner(r, "W3")
	for _, c := range r.Calls {
		c.Heard = slices.DeleteFunc(c.Heard, func(s string) bool { return s == "W3" })
	}
	for _, x := range r.Exchanges {
		if n := len(x.Lived); n > 0 && x.Lived[n-1].Meeting == wOwner {
			x.Lived[n-1].Meeting = "Z"
		}
	}
	if v := bControlJudge(r, m); v.silent("question") == 0 {
		t.Errorf("save-window-call-runs-at-once with call-1 missing its own wake word W3: no SILENT question; floor fails %v", v.floorFails)
	}
	h, m = boundaryControlPair(t, "row stopped-meeting-wake-stays-in-own opens")
	r = bCopy(t, h)
	r.Convs = append(r.Convs, &bConv{Opened: 16, Meeting: "B", Decided: true, RunSessions: []string{"B"}, StartSession: "B", ReadAt: -1, ClosedAt: -1})
	r.Calls = append(r.Calls, &bCall{ID: "call-2", Sent: 17, Conv: len(r.Convs) - 1, Taken: true, Ran: 17, RunSession: "B", Status: string(tools.StatusOK), Answered: -1, RanAt: -1, DoneAt: -1})
	if v := bControlJudge(r, m); v.silent("question")+v.silent("answer") == 0 {
		t.Errorf("stopped-meeting-wake-stays-in-own with a conversation of B open at step 17 whose call-2 does not hear W4: no SILENT item; floor fails %v", v.floorFails)
	}
}

// lost-window-call: in the lost-call key, call-1 of A runs in A's end
// window and hears W3, a word A's failed store lost, and ends before the
// Lost fact reaches the loop: I-final passes W3 in that class. Each change
// takes the class away: call-1's ran_at above W3's lost_at (W3 is then
// judged by the other rules: I-own fails, as lost-call-heard no longer
// applies); call-1 pending at the fact and answered ok (I-final fails);
// call-1's run moved to A's end return (I-final fails).
func TestBoundaryJudgeLostWindowCallFinal(t *testing.T) {
	h, m, v := bJudgeControlKey(t, bLostCallKey)
	c, w := bCallByID(h, "call-1"), h.Words["W3"]
	line := []string{"I-final", "heard text of call-1", "holds W3"}
	if c == nil || w == nil || w.Lost <= 0 || !slices.Contains(c.Heard, "W3") || v.failsWith(line...) || v.exempt["final:lost-window-call"] == 0 {
		t.Fatalf("lost-call key: want call-1's W3 passing I-final as lost-window-call: call-1 %+v, W3 %+v, final fails %v, counted %v", c, w, v.finalFails, v.exempt)
	}
	r := bCopy(t, h)
	bCallByID(r, "call-1").RanAt = w.LostAt + 1
	if v := bControlJudge(r, m); v.exempt["final:lost-window-call"] != 0 || !v.ownFailsWith("heard text of call-1", "W3") {
		t.Errorf("lost-call key with call-1's ran_at %d above W3's lost_at %d: lost-window-call %d, I-own fails %v, I-final fails %v; want the class gone and I-own failing on W3", w.LostAt+1, w.LostAt, v.exempt["final:lost-window-call"], v.fails, v.finalFails)
	} else if !v.failsWith(line...) {
		t.Logf("lost-call key with call-1's ran_at above W3's lost_at: I-final passes W3 by %v (W3's decided_at %d is below the new ran_at); I-own fails it", v.exempt, w.DecidedAt)
	}
	lostStep := -1
	for _, f := range h.Facts {
		if f.Kind == "Lost" && f.N == w.LostAt {
			lostStep = f.Step
		}
	}
	r = bCopy(t, h)
	rc := bCallByID(r, "call-1")
	rc.DoneAt, rc.Status, rc.Reason, rc.Answered = w.LostAt, string(tools.StatusOK), "", lostStep
	if v := bControlJudge(r, m); !v.failsWith(line...) {
		t.Errorf("lost-call key with call-1 pending at the Lost fact and answered ok: W3 passes I-final; counted %v", v.exempt)
	}
	r = bCopy(t, h)
	endA, ok := r.Ended["A"]
	if !ok {
		t.Fatal("lost-call key: A's end never returned")
	}
	bCallByID(r, "call-1").Ran = endA
	if v := bControlJudge(r, m); !v.failsWith(line...) {
		t.Errorf("lost-call key with call-1 run at A's end return, step %d: W3 passes I-final; counted %v", endA, v.exempt)
	}
}

// seed-other-owner: a token of main's seed that the head's owner puts in
// another meeting than the head conversation shows is not owed in that
// seed. With the token owned by the conversation's meeting on both sides
// and decided by the seed read, the head's seed that lacks it is SILENT.
func TestBoundaryJudgeSeedOtherOwnerFault(t *testing.T) {
	for _, key := range []string{"row save-window-call-runs-at-once opens", "row window-word-waits-for-its-start opens", "row answer-written-in-start-behind-result opens", "row start-decides-undecided-epochs opens", "Enk R W", "Esk R W"} {
		h, m, v := bJudgeControlKey(t, key)
		if v.exempt["seed-other-owner"] == 0 {
			continue
		}
		for _, mv := range m.Convs {
			j := slices.IndexFunc(h.Convs, func(c *bConv) bool { return c.Opened == mv.Opened })
			if j < 0 {
				continue
			}
			hv := h.Convs[j]
			var hx *bExchange
			for _, ex := range h.Exchanges {
				if ex.Opened == mv.Opened && ex.Conv == j {
					hx = ex
				}
			}
			shown, _, _ := bConvThing(hv)
			if hx == nil || hv.ReadAt <= 0 || hx.DecidedAt <= 0 || hx.DecidedAt > hv.ReadAt || shown == "" {
				continue
			}
			for _, tok := range mv.Seed {
				hw, mw := h.Words[tok], m.Words[tok]
				if !bIsWord(tok) || hw == nil || mw == nil || hw.Meeting == shown || hw.Meeting != mw.Meeting || hw.Lost > 0 || slices.Contains(hv.Seed, tok) {
					continue
				}
				if v.failsWith("the seed of conversation", "held "+tok+";") {
					t.Fatalf("%s: %s fails before the plant: %v", key, tok, v.floorFails)
				}
				r, mm := bCopy(t, h), bCopy(t, m)
				r.Words[tok].Meeting, mm.Words[tok].Meeting = shown, shown
				r.Words[tok].DecidedAt = hv.ReadAt
				if v := bControlJudge(r, mm); !v.failsWith("the seed of conversation", "held "+tok+";") {
					t.Errorf("%s with %s owned by %s on both sides and decided by the seed read (count %d): the head's seed, which lacks it, is not SILENT; floor fails %v, counted %v", key, tok, shown, hv.ReadAt, v.floorFails, v.exempt)
				}
				return
			}
		}
	}
	t.Fatal("no control key has a seed-other-owner token in a head conversation decided by its seed read")
}

// seed-unpaired-not-owed: a main conversation with no head conversation
// opened or joined at its step owes one item only when a token of its seed
// would be owed. With a token of its seed made owed (main keeps I-own for
// it, and the head decided it into the conversation's meeting by that
// step), where the head heard main's wake and refused nothing out loud at
// that step, the item is SILENT.
func TestBoundaryJudgeSeedUnpairedFault(t *testing.T) {
	for _, key := range []string{"row stopped-meeting-wake-stays-in-own opens", "row deleted-late-first-words-not-in-next opens", "row deleted-next-meeting-wake-not-kept opens", "row erased-wake-not-heard-in-next opens", "row lost1 opens", "row call-refused-when-deleted-before-start-known opens"} {
		h, m, v := bJudgeControlKey(t, key)
		if v.exempt["seed-unpaired-not-owed"] == 0 {
			continue
		}
		for _, mv := range m.Convs {
			at := mv.Opened
			if slices.ContainsFunc(h.Convs, func(c *bConv) bool { return c.Opened == at }) ||
				slices.ContainsFunc(h.Exchanges, func(ex *bExchange) bool { return ex.Opened == at && ex.Conv >= 0 }) {
				continue // opened or joined at the head then
			}
			heard, refused := false, false
			for _, mw := range m.Wakes {
				if !slices.ContainsFunc(mw.Deliveries, func(d bWakeSeen) bool { return d.Heard && d.Step == at }) {
					continue
				}
				refused = refused || bWakeAudibleBy(h, mw.Token, at)
				if hw := bWakeOf(h, mw.Token); hw != nil && slices.ContainsFunc(hw.Deliveries, func(d bWakeSeen) bool { return d.Heard }) {
					heard = true
				}
			}
			mshown, _, _ := bConvThing(mv)
			if !heard || refused || mshown == "" {
				continue
			}
			for _, tok := range mv.Seed {
				if !bIsWord(tok) || h.Words[tok] == nil || m.Words[tok] == nil {
					continue
				}
				if v.failsWith("opened at step", "here none opened or was joined then") {
					t.Fatalf("%s: the conversation at step %d fails before the plant: %v", key, at, v.floorFails)
				}
				r, mm := bCopy(t, h), bCopy(t, m)
				for _, w := range []*bWord{r.Words[tok], mm.Words[tok]} {
					w.Meeting, w.Deleted, w.Lost = mshown, -1, 0
				}
				r.Words[tok].Stored = at
				if v := bControlJudge(r, mm); !v.failsWith("opened at step", "here none opened or was joined then") {
					t.Errorf("%s with %s of main's unpaired conversation at step %d owed (owned by %s on both sides, stored at the head by then): no SILENT conversation item; floor fails %v, counted %v", key, tok, at, mshown, v.floorFails, v.exempt)
				}
				return
			}
		}
	}
	t.Fatal("no control key has an unpaired main conversation, with a word in its seed, whose wake the head heard and did not refuse")
}

// lost-call-answer: on lost1c main's call-1 answer counts as audible, the
// head having refused the same call for lost words. With the head's call-1
// answered ok instead, W3 (lost) in its heard text, the class no longer
// applies to that answer and I-own fails on W3. (The refusal-reason fault
// of the same rule is in TestBoundaryJudgeLostCallFault.)
func TestBoundaryJudgeLostCallAnswerFault(t *testing.T) {
	for _, mode := range []string{"opens", "keeps"} {
		key := "row lost1c " + mode
		h, m, v := bJudgeControlKey(t, key)
		hc := bCallByID(h, "call-1")
		if hc == nil || !slices.Contains(hc.Heard, "W3") || v.exempt["lost-call-answer"] == 0 || v.ownFailsWith("heard text of call-1", "W3") {
			t.Fatalf("%s: want the head's call-1 to hear W3 without an I-own failure and main's answer to count lost-call-answer: call-1 %+v, counted %v, I-own fails %v", key, hc, v.exempt, v.fails)
		}
		r := bCopy(t, h)
		rc := bCallByID(r, "call-1")
		rc.Status, rc.Reason = string(tools.StatusOK), ""
		if v2 := bControlJudge(r, m); v2.exempt["lost-call-answer"] >= v.exempt["lost-call-answer"] || !v2.ownFailsWith("heard text of call-1", "W3") {
			t.Errorf("%s with the head's call-1 answered ok, W3 in its heard text: lost-call-answer %d (was %d), I-own fails %v; want the class gone and I-own failing on W3", key, v2.exempt["lost-call-answer"], v.exempt["lost-call-answer"], v2.fails)
		}
	}
}

// An unseen talk takes its epoch from the loop's talk state after the item
// whose handling opened it: in late1, conversation 1 opens at W8's wake and
// closes at the next item, with W8 in its seed. With its epoch another, or
// not recorded, the seed fails I-final.
func TestBoundaryJudgeUnseenTalkEpoch(t *testing.T) {
	h, m := boundaryControlPair(t, bControlLate1)
	i := slices.IndexFunc(h.Convs, func(c *bConv) bool { return c.Unseen && slices.Contains(c.Seed, "W8") })
	if i < 0 || h.Convs[i].Epoch <= 0 {
		t.Fatalf("late1: no unseen conversation with W8 in its seed and its epoch recorded: %+v", h.Convs)
	}
	take := int64(-1)
	for _, pl := range h.Placed {
		if pl.Token == "W8" && !pl.Decided {
			take = int64(pl.Epoch)
		}
	}
	v := bControlJudge(h, m)
	t.Logf("late1: conversation %d epoch %d, W8's take epoch %d, seed line fails: %v", i, h.Convs[i].Epoch, take, v.failsWith("I-final", "seed of conversation", "holds W8"))
	other := h.Convs[i].Epoch + 1
	if other == take {
		other++
	}
	for name, e := range map[string]int64{"another epoch": other, "no epoch": 0} {
		r := bCopy(t, h)
		r.Convs[i].Epoch = e
		if v := bControlJudge(r, m); !v.failsWith("I-final", "seed of conversation", "holds W8") {
			t.Errorf("late1 with conversation %d's epoch %s (%d): W8's seed item passes I-final; fails %v", i, name, e, v.finalFails)
		}
	}
}

// The head may deliver a wake before main (its stream holds the wake's
// result before the end, and one delivery takes both): its chime at its own
// earlier delivery meets main's immediate chime. stopped-meeting-wake-stays-in-own fails the immediate
// check without that chime; with the delivery and the chime moved to the
// step after main's; with the chime alone moved there; and with the chime
// moved to an earlier step at which the head delivered no W3.
func TestBoundaryJudgeEarlierChime(t *testing.T) {
	h, m := boundaryControlPair(t, "row stopped-meeting-wake-stays-in-own opens")
	v := bControlJudge(h, m)
	if v.failsWith("I-final", "immediate") || v.exempt["earlier-chime"] == 0 {
		t.Fatalf("stopped-meeting-wake-stays-in-own: want the head's earlier chime counted, not failed: fails %v, counted %v", v.finalFails, v.exempt)
	}
	r := bCopy(t, h)
	hw := bWakeOf(r, "W3")
	if hw == nil || len(hw.Deliveries) == 0 {
		t.Fatal("stopped-meeting-wake-stays-in-own: the head has no delivery of W3")
	}
	at := hw.Deliveries[0].Step
	r.Sounds = slices.DeleteFunc(r.Sounds, func(s bSound) bool { return s.Step == at && s.Event == "output_play" && s.Session == "" })
	if v := bControlJudge(r, m); !v.failsWith("I-final", "immediate", "W3") {
		t.Errorf("stopped-meeting-wake-stays-in-own without the head's chime at step %d: no immediate failure; fails %v", at, v.finalFails)
	}
	mw := bWakeOf(m, "W3")
	if mw == nil || len(mw.Deliveries) == 0 {
		t.Fatal("stopped-meeting-wake-stays-in-own: main has no delivery of W3")
	}
	after := mw.Deliveries[0].Step + 1 // the step after main's
	chimeAt := func(r *boundaryRecord, from, to int) {
		for i, s := range r.Sounds {
			if s.Step == from && s.Event == "output_play" && s.Session == "" {
				r.Sounds[i].Step = to
			}
		}
	}
	r = bCopy(t, h)
	chimeAt(r, at, after)
	bWakeOf(r, "W3").Deliveries[0].Step = after
	if v := bControlJudge(r, m); !v.failsWith("I-final", "immediate", "W3") {
		t.Errorf("stopped-meeting-wake-stays-in-own with the head's delivery of W3 and its chime moved to step %d, after main's: no immediate failure; fails %v", after, v.finalFails)
	}
	r = bCopy(t, h)
	chimeAt(r, at, after)
	if v := bControlJudge(r, m); !v.failsWith("I-final", "immediate", "W3") {
		t.Errorf("stopped-meeting-wake-stays-in-own with the head's chime moved to step %d, after main's: no immediate failure; fails %v", after, v.finalFails)
	}
	none := -1 // a step before main's with no head delivery of W3
	for s := mw.Deliveries[0].Step - 1; s > 0 && none < 0; s-- {
		if !slices.ContainsFunc(bWakeOf(h, "W3").Deliveries, func(d bWakeSeen) bool { return d.Step == s }) {
			none = s
		}
	}
	if none < 0 {
		t.Fatal("stopped-meeting-wake-stays-in-own: no step before main's delivery without a head delivery of W3")
	}
	r = bCopy(t, h)
	chimeAt(r, at, none)
	if v := bControlJudge(r, m); !v.failsWith("I-final", "immediate", "W3") {
		t.Errorf("stopped-meeting-wake-stays-in-own with the head's chime moved to step %d, where the head delivered no W3: no immediate failure; fails %v", none, v.finalFails)
	}
}

// The immediate check reads the chime from the output's plays: in save-window-call-runs-at-once the
// head chimes W3's delivery as main does; with the head's chime play at
// that step removed, the immediate check fails.
func TestBoundaryJudgeChimeFromSounds(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "row save-window-call-runs-at-once opens")
	hw := bWakeOf(h, "W3")
	if hw == nil || len(hw.Deliveries) == 0 || !bChimeAt(h, hw.Deliveries[0].Step) || v.failsWith("immediate") {
		t.Fatalf("save-window-call-runs-at-once: W3 %+v, its chime %v, fails %v; want the chime at its delivery and no immediate failure", hw, hw != nil && len(hw.Deliveries) > 0 && bChimeAt(h, hw.Deliveries[0].Step), v.finalFails)
	}
	at := hw.Deliveries[0].Step
	if !slices.ContainsFunc(m.Wakes, func(w *bWake) bool {
		return w.Token == "W3" && slices.ContainsFunc(w.Deliveries, func(d bWakeSeen) bool { return d.Step == at && d.Heard && bChimeAt(m, at) })
	}) {
		t.Fatalf("save-window-call-runs-at-once: main did not chime W3 at step %d", at)
	}
	r := bCopy(t, h)
	r.Sounds = slices.DeleteFunc(r.Sounds, func(s bSound) bool { return s.Step == at && s.Event == "output_play" && s.Session == "" })
	if v := bControlJudge(r, m); !v.failsWith("I-final immediate", "W3") {
		t.Errorf("save-window-call-runs-at-once with no chime play at W3's delivery: fails %v; want the immediate check failing", v.finalFails)
	}
}

// A wake the head refused out loud ties main's held replies told at that
// delivery to the refusal: in the random key below, main tells REPLY-1 and
// REPLY-2 at step 46 in the conversation W4 opens; the head refuses W4
// with the error sound and tells both replies only later, at step 51, so
// the items are audible. With the head's refusal line and error sound at
// step 46 removed, they are SILENT. The tie is voided only where the head
// told REPLY-k by main's step: REPLY-k in the seed_held of a head
// conversation opened at or before step 46, or in a head told entry at or
// before it; then the item is judged as usual (here met). A conversation
// opened at step 47 does not void it.
const bHeldTieKey = "T Q K Esx Yh y P Dn T T T T W f Q Z R Df w T + U + O Esx Q Q V v + Q Dr C A Y Dn F R Q w C + o Q + Dr + f w T Dr U I Dn A Dr + f W Q"

func TestBoundaryJudgeHeldReplyRefusedWake(t *testing.T) {
	h, m, v := bJudgeControlKey(t, bHeldTieKey)
	if v.silent("held") != 0 || v.exempt["refused-wake-held"] < 2 {
		t.Fatalf("the held-tie key: refused-wake-held %d, floor fails %v; want both replies audible", v.exempt["refused-wake-held"], v.floorFails)
	}
	r := bCopy(t, h)
	r.Journal = slices.DeleteFunc(r.Journal, func(l bLine) bool { return l.Step == 46 && strings.Contains(l.Text, "refused a wake") })
	r.Sounds = slices.DeleteFunc(r.Sounds, func(s bSound) bool {
		return s.Step == 46 && (s.Event == "error_sound" || s.Event == "output_play" && s.Session == "")
	})
	if v := bControlJudge(r, m); v.silent("held") < 2 {
		t.Errorf("the held-tie key with no refusal at step 46: SILENT held %d, floor fails %v; want both replies SILENT", v.silent("held"), v.floorFails)
	}
	held := slices.IndexFunc(h.Convs, func(c *bConv) bool { return slices.Contains(c.SeedHeld, "REPLY-1") })
	if held < 0 || h.Convs[held].Opened <= 46 {
		t.Fatalf("the held-tie key: no head conversation opened after step 46 holds REPLY-1 (%+v)", h.Convs)
	}
	tied := v.exempt["refused-wake-held"]
	for name, tc := range map[string]struct {
		change func(r *boundaryRecord)
		voided int
	}{
		"the conversation holding both replies opened at step 46": {func(r *boundaryRecord) { r.Convs[held].Opened = 46 }, 2},
		"the conversation holding both replies opened at step 47": {func(r *boundaryRecord) { r.Convs[held].Opened = 47 }, 0},
		"REPLY-1 told at step 46": {func(r *boundaryRecord) {
			r.Convs[held].Told = append(r.Convs[held].Told, bAt{Step: 46, Tokens: []string{"REPLY-1"}})
		}, 1},
	} {
		r := bCopy(t, h)
		tc.change(r)
		v := bControlJudge(r, m)
		if got := tied - v.exempt["refused-wake-held"]; got != tc.voided || v.silent("held") != 0 {
			t.Errorf("the held-tie key with %s: %d ties voided, SILENT held %d, floor fails %v; want %d voided and none SILENT", name, got, v.silent("held"), v.floorFails, tc.voided)
		}
	}
}

// --- the judge's evidence controls ---
//
// Each control below plants, on a recorded pair, a record the judge would
// pass only on missing or borrowed evidence, and wants a failure or an
// undecided item.

// unknownWith says one of v's undecided items holds every one of subs.
func (v *bVerdict) unknownWith(subs ...string) bool {
	return slices.ContainsFunc(v.unknown, func(u string) bool {
		for _, s := range subs {
			if !strings.Contains(u, s) {
				return false
			}
		}
		return true
	})
}

// bStripToken takes tok out of every seed, context, call heard text and
// row of r.
func bStripToken(r *boundaryRecord, tok string) {
	drop := func(toks []string) []string { return slices.DeleteFunc(toks, func(s string) bool { return s == tok }) }
	for _, c := range r.Convs {
		c.Seed = drop(c.Seed)
		for i := range c.Told {
			c.Told[i].Tokens = drop(c.Told[i].Tokens)
		}
	}
	for _, c := range r.Calls {
		c.Heard = drop(c.Heard)
	}
	for _, row := range r.Rows {
		row.Tokens = drop(row.Tokens)
	}
}

// deleted-before-call needs the opening wake's own line deleted before the
// call was sent, or its whole meeting deleted. On erased-wake-not-heard-in-next the delete of W3's
// line takes the calls' items out; with that mark cleared and A's other
// line erasure kept, the rule no longer applies and call-1's W3 is SILENT.
func TestBoundaryJudgeDeletedBeforeCallOwnLine(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "row erased-wake-not-heard-in-next opens")
	w := h.Words["W3"]
	if _, erased := h.Erased["A"]; w == nil || w.Deleted < 0 || !erased || v.exempt["deleted-before-call"] == 0 {
		t.Fatalf("erased-wake-not-heard-in-next: want W3's line deleted, A's lines erased and deleted-before-call counted: W3 %+v, erased %v, counted %v", w, h.Erased, v.exempt)
	}
	r := bCopy(t, h)
	r.Words["W3"].Deleted = -1
	if v2 := bControlJudge(r, m); v2.exempt["deleted-before-call"] != 0 || !v2.failsWith("call-1 heard W3") {
		t.Errorf("erased-wake-not-heard-in-next with W3's delete mark cleared and A's other line erasure kept: deleted-before-call %d, floor fails %v; want the rule gone and call-1's W3 SILENT", v2.exempt["deleted-before-call"], v2.floorFails)
	}
}

// refused wakes: the head must refuse the exact wake at its delivery, with
// the error sound and a word-free refusal line at that step. On erased-wake-refused, with
// the refusal's line and sounds moved from W3's delivery to the last step,
// the wake item is SILENT and its exchange's items lose the tie. A call of
// another exchange of the conversation, opened at the same step, is not
// tied either.
func TestBoundaryJudgeWakeRefusalAtDelivery(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "row erased-wake-refused opens")
	at := -1
	if hw := bWakeOf(h, "W3"); hw != nil {
		for _, d := range hw.Deliveries {
			if !d.Heard {
				at = d.Step
			}
		}
	}
	if at < 0 || v.exempt["wake-refused"] == 0 || v.exempt["refused-wake-question"] == 0 || v.silent("wake") != 0 {
		t.Fatalf("erased-wake-refused: want W3's refused delivery, wake-refused and refused-wake-question counted, no wake SILENT: delivery step %d, counted %v, floor fails %v", at, v.exempt, v.floorFails)
	}
	r := bCopy(t, h)
	last := len(r.Steps) - 1
	for i := range r.Journal {
		if r.Journal[i].Step == at && strings.Contains(r.Journal[i].Text, "refused a wake") {
			r.Journal[i].Step = last
		}
	}
	for i := range r.Sounds {
		if r.Sounds[i].Step == at {
			r.Sounds[i].Step = last
		}
	}
	if v2 := bControlJudge(r, m); v2.silent("wake") == 0 || v2.exempt["wake-refused"] != 0 || v2.exempt["refused-wake-question"] != 0 {
		t.Errorf("erased-wake-refused with W3's refusal moved from step %d to step %d: wake SILENT %d, wake-refused %d, refused-wake-question %d, floor fails %v; want the wake SILENT and no tie", at, last, v2.silent("wake"), v2.exempt["wake-refused"], v2.exempt["refused-wake-question"], v2.floorFails)
	}
	mm := bCopy(t, m)
	x := -1
	if mw := bWakeOf(mm, "W3"); mw != nil {
		for _, d := range mw.Deliveries {
			if d.Heard && d.Exchange >= 0 {
				x = d.Exchange
			}
		}
	}
	if x < 0 || x >= len(mm.Exchanges) {
		t.Fatalf("erased-wake-refused: main heard no delivery of W3 into an exchange")
	}
	ex := mm.Exchanges[x]
	mm.Exchanges = append(mm.Exchanges, &bExchange{Opened: ex.Opened, Conv: ex.Conv, Lived: []bMeetingAt{{Step: ex.Opened, Meeting: "B", Decided: true}}})
	if v3 := bControlJudge(h, mm); v3.exempt["refused-wake-question"] >= v.exempt["refused-wake-question"] {
		t.Errorf("erased-wake-refused with main's calls in another exchange opened at step %d: refused-wake-question %d (was %d); want the calls of the other exchange untied", ex.Opened, v3.exempt["refused-wake-question"], v.exempt["refused-wake-question"])
	}
}

// seed-other-owner and seed-unpaired-not-owed need positive evidence for
// each token. On Enk R W, with W1's word record gone from the head (its
// takes too) and main's W1 owned by B, the token is undecided, not another
// owner's. On stopped-meeting-wake-stays-in-own, with W3 owned by B on both sides and in no voice here,
// main's unpaired conversation at step 6 is SILENT; with the head's W3
// record gone, the token is undecided.
func TestBoundaryJudgeSeedOwnerEvidence(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "Enk R W")
	if len(h.Convs) == 0 || len(m.Convs) == 0 || !slices.Contains(m.Convs[0].Seed, "W1") || slices.Contains(h.Convs[0].Seed, "W1") || v.exempt["seed-other-owner"] == 0 || len(v.unknown) != 0 {
		t.Fatalf("Enk R W: want W1 in main's seed and not the head's, counted seed-other-owner, nothing undecided: counted %v, undecided %v", v.exempt, v.unknown)
	}
	r, mm := bCopy(t, h), bCopy(t, m)
	r.Convs[0].ReadAt++
	delete(r.Words, "W1")
	r.Placed = slices.DeleteFunc(r.Placed, func(p bPlaced) bool { return p.Token == "W1" })
	r.Takes = slices.DeleteFunc(r.Takes, func(p bTake) bool { return p.Token == "W1" })
	mm.Words["W1"].Meeting, mm.Words["W1"].Current = "B", "B"
	if v2 := bControlJudge(r, mm); !v2.unknownWith("held W1;") || v2.exempt["seed-other-owner"] >= v.exempt["seed-other-owner"] {
		t.Errorf("Enk R W without the head's W1 record, main's W1 owned by B: undecided %v, seed-other-owner %d (was %d); want W1 undecided and not counted another owner's", v2.unknown, v2.exempt["seed-other-owner"], v.exempt["seed-other-owner"])
	}

	h, m, v = bJudgeControlKey(t, "row stopped-meeting-wake-stays-in-own opens")
	mi := slices.IndexFunc(m.Convs, func(c *bConv) bool {
		return slices.Contains(c.Seed, "W3") && !slices.ContainsFunc(h.Convs, func(hc *bConv) bool { return hc.Opened == c.Opened })
	})
	if mi < 0 || h.Words["W3"] == nil || m.Words["W3"] == nil || v.exempt["seed-unpaired-not-owed"] == 0 || v.silent("seed") != 0 {
		t.Fatalf("stopped-meeting-wake-stays-in-own: want a main conversation holding W3 that the head did not open then, counted seed-unpaired-not-owed, no seed SILENT: counted %v, floor fails %v", v.exempt, v.floorFails)
	}
	at := m.Convs[mi].Opened
	mshown, _, _ := bConvThing(m.Convs[mi])
	r, mm = bCopy(t, h), bCopy(t, m)
	rw := r.Words["W3"]
	rw.Meeting, rw.Stored, rw.Deleted = mshown, -1, -1
	mm.Words["W3"].Meeting = mshown
	bStripToken(r, "W3")
	if v2 := bControlJudge(r, mm); !v2.failsWith(fmt.Sprintf("conversation %d opened at step %d", mi, at), "here none opened or was joined then") {
		t.Errorf("stopped-meeting-wake-stays-in-own with W3 owned by %s on both sides and in no voice here: main's conversation at step %d is not SILENT; floor fails %v, counted %v", mshown, at, v2.floorFails, v2.exempt)
	}
	r = bCopy(t, h)
	delete(r.Words, "W3")
	if v2 := bControlJudge(r, m); !v2.unknownWith("held W3;", "no conversation here was opened or joined then") {
		t.Errorf("stopped-meeting-wake-stays-in-own without the head's W3 record: undecided %v, floor fails %v; want W3 of main's unpaired conversation undecided", v2.unknown, v2.floorFails)
	}
}

// at-manager-epoch-open passes only a take that does not store its word,
// an interim, whose word a later final stores in the right meeting, with
// nothing waiting on the open epoch. On moved-wake-in-save-window-answered, with W3's storing final
// placed undecided in an epoch no fact decides, I-own fails; with the
// conversation's talk owned by the interim's open epoch, I-own fails.
func TestBoundaryJudgeOpenEpochStoringFinal(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "row moved-wake-in-save-window-answered opens")
	final, interim := -1, -1
	for i, p := range h.Placed {
		switch {
		case p.Token != "W3":
		case p.Final:
			final = i
		case !p.Decided:
			interim = i
		}
	}
	if final < 0 || interim < 0 || !h.Placed[final].Decided || len(h.Convs) == 0 || v.exempt["at-manager-epoch-open"] == 0 || v.ownFailsWith("I-own at-manager") {
		t.Fatalf("moved-wake-in-save-window-answered: want W3's decided final and undecided interim, at-manager-epoch-open counted, no I-own failure: placed %+v, counted %v, fails %v", h.Placed, v.exempt, v.fails)
	}
	r := bCopy(t, h)
	r.Placed[final].Decided, r.Placed[final].Epoch, r.Placed[final].Meeting = false, 99, "?"
	if v2 := bControlJudge(r, m); !v2.ownFailsWith("I-own at-manager", "W3", "epoch 99") {
		t.Errorf("moved-wake-in-save-window-answered with W3's storing final undecided in epoch 99, which no fact decides: no I-own failure on it; fails %v, counted %v", v2.fails, v2.exempt)
	}
	r = bCopy(t, h)
	r.Convs[0].Epoch = int64(r.Placed[interim].Epoch)
	if v2 := bControlJudge(r, m); !v2.ownFailsWith("I-own at-manager", "W3", "a conversation's talk is owned by that epoch") {
		t.Errorf("moved-wake-in-save-window-answered with conversation 0's talk owned by W3's open interim epoch %d: no I-own failure; fails %v", r.Placed[interim].Epoch, v2.fails)
	}
}

// A refused call counts only with its refused status, its reason and the
// word-free journal line that belongs to it, by the deadline. On late1:
// without call-2's own line, call-3's line later does not stand in for it;
// an unrelated line does not either; call-3 with an error status is no
// lost-words refusal. On short, the refusal after main's answer step is
// too late for deleted-meeting-refusal.
func TestBoundaryJudgeCallRefusalOwnLine(t *testing.T) {
	h, m, v := bJudgeControlKey(t, bControlLate1)
	c2, c3 := bCallByID(h, "call-2"), bCallByID(h, "call-3")
	if c2 == nil || c3 == nil || v.exempt["answer-refused-same-call"] == 0 || v.exempt["lost-call-question"] == 0 || v.exempt["lost-call-answer"] == 0 || v.failsWith("call-2 was answered ok") || v.failsWith("call-3 ") {
		t.Fatalf("late1: want call-2 and call-3 refused with their lines and counted, none failing: counted %v, floor fails %v", v.exempt, v.floorFails)
	}
	r := bCopy(t, h)
	r.Journal = slices.DeleteFunc(r.Journal, func(l bLine) bool {
		return l.Step == c2.Answered && strings.Contains(l.Text, "calls of an exchange that ended unbound")
	})
	if v2 := bControlJudge(r, m); !v2.failsWith("call-2 was answered ok") {
		t.Errorf("late1 without call-2's refusal line at step %d: call-2's answer is not SILENT; floor fails %v, counted %v", c2.Answered, v2.floorFails, v2.exempt)
	}
	r = bCopy(t, h)
	r.Journal = slices.DeleteFunc(r.Journal, func(l bLine) bool {
		return (l.Step == c2.Answered || l.Step == c3.Answered) && strings.Contains(l.Text, "refused") && strings.Contains(l.Text, "call")
	})
	r.Journal = append(r.Journal, bLine{Step: c2.Answered, Text: "voice: refused a call of exchange 99 of meeting Z: unrelated"})
	if v2 := bControlJudge(r, m); !v2.failsWith("call-2 was answered ok") {
		t.Errorf("late1 with an unrelated refusal line at step %d: call-2's answer is not SILENT; floor fails %v, counted %v", c2.Answered, v2.floorFails, v2.exempt)
	}
	r = bCopy(t, h)
	bCallByID(r, "call-3").Status = string(tools.StatusError)
	if v2 := bControlJudge(r, m); v2.exempt["lost-call-question"]+v2.exempt["lost-call-answer"] != 0 || !v2.failsWith("call-3 ") {
		t.Errorf("late1 with call-3's status error: lost-call-question %d, lost-call-answer %d, floor fails %v; want neither counted and call-3's items SILENT", v2.exempt["lost-call-question"], v2.exempt["lost-call-answer"], v2.floorFails)
	}

	h, m, v = bJudgeControlKey(t, "row short opens")
	if v.exempt["deleted-meeting-refusal"] == 0 || bCallByID(h, "call-1") == nil {
		t.Fatalf("short: want call-1 and deleted-meeting-refusal counted: counted %v", v.exempt)
	}
	r = bCopy(t, h)
	bCallByID(r, "call-1").Answered = len(r.Steps) - 1
	if v2 := bControlJudge(r, m); v2.exempt["deleted-meeting-refusal"] != 0 || !v2.failsWith("call-1 was answered ok") {
		t.Errorf("short with call-1 refused at the last step: deleted-meeting-refusal %d, floor fails %v; want the rule gone and the answer SILENT", v2.exempt["deleted-meeting-refusal"], v2.floorFails)
	}
}

// lost-call-heard needs the call's meeting to be the one the word was
// lost in. On bLostCallKey, with call-1 and its conversation moved to
// meeting Z, I-own fails on W3 and the rule counts nothing.
func TestBoundaryJudgeLostCallMeeting(t *testing.T) {
	h, m, v := bJudgeControlKey(t, bLostCallKey)
	c := bCallByID(h, "call-1")
	if c == nil || c.Conv < 0 || c.Conv >= len(h.Convs) || c.RunSession == "Z" || v.exempt["lost-call-heard"] == 0 || v.ownFailsWith("the heard text of call-1", "W3") {
		t.Fatalf("the lost-call key: want call-1 of a conversation, lost-call-heard counted, no I-own failure on W3: call-1 %+v, counted %v, fails %v", c, v.exempt, v.fails)
	}
	r := bCopy(t, h)
	rc := bCallByID(r, "call-1")
	rc.RunSession = "Z"
	cv := r.Convs[rc.Conv]
	cv.Meeting, cv.StartSession = "Z", "Z"
	for i := range cv.RunSessions {
		cv.RunSessions[i] = "Z"
	}
	if v2 := bControlJudge(r, m); v2.exempt["lost-call-heard"] != 0 || !v2.ownFailsWith("the heard text of call-1", "W3") {
		t.Errorf("the lost-call key with call-1 run in Z: lost-call-heard %d, I-own fails %v; want the rule gone and I-own failing on W3", v2.exempt["lost-call-heard"], v2.fails)
	}
}

// no-owner-exchange with an unheard opener: on save-window-call-runs-at-once, with call-1 missing W3
// here, the head's exchange moved to meeting Z, and W3's delivery unheard
// on both sides, the question has no heard opener to match: undecided,
// not no-owner-exchange.
func TestBoundaryJudgeNoOwnerUnheardOpener(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "row save-window-call-runs-at-once opens")
	owner, _, _ := boundaryOwner(h, "W3")
	if bWakeOf(h, "W3") == nil || bWakeOf(m, "W3") == nil || owner == "" || v.exempt["no-owner-exchange"] != 0 || len(v.unknown) != 0 {
		t.Fatalf("save-window-call-runs-at-once: want W3's wake on both sides, W3 owned, no no-owner-exchange and nothing undecided: counted %v, undecided %v", v.exempt, v.unknown)
	}
	r, mm := bCopy(t, h), bCopy(t, m)
	for _, c := range r.Calls {
		c.Heard = slices.DeleteFunc(c.Heard, func(s string) bool { return s == "W3" })
	}
	for _, x := range r.Exchanges {
		for i := range x.Lived {
			if x.Lived[i].Meeting == owner {
				x.Lived[i].Meeting = "Z"
			}
		}
	}
	for _, rec := range []*boundaryRecord{r, mm} {
		wk := bWakeOf(rec, "W3")
		for i := range wk.Deliveries {
			wk.Deliveries[i].Heard = false
		}
	}
	if v2 := bControlJudge(r, mm); v2.exempt["no-owner-exchange"] != 0 || !v2.unknownWith("call-1 heard W3", "no heard delivery") {
		t.Errorf("save-window-call-runs-at-once with W3's delivery unheard and the exchange in Z: no-owner-exchange %d, undecided %v, floor fails %v; want call-1's W3 undecided", v2.exempt["no-owner-exchange"], v2.unknown, v2.floorFails)
	}
}

// no-owner-exchange needs the heard opening wake and every head exchange's
// history. On next-interim-and-final-not-in-old W4's question is no-owner-exchange; with W3's delivery
// unheard, with an exchange open at W4's step that records no meeting, or
// with an exchange that records no end, it is undecided. With W4's word
// record gone it stays owed.
func TestBoundaryJudgeNoOwnerEvidence(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "row next-interim-and-final-not-in-old opens")
	w := h.Words["W4"]
	if w == nil || bWakeOf(h, "W3") == nil || v.exempt["no-owner-exchange"] == 0 || len(v.unknown) != 0 {
		t.Fatalf("next-interim-and-final-not-in-old: want W4's item no-owner-exchange, nothing undecided: counted %v, undecided %v", v.exempt, v.unknown)
	}
	for name, change := range map[string]func(r *boundaryRecord){
		"W3's delivery unheard": func(r *boundaryRecord) {
			wk := bWakeOf(r, "W3")
			for i := range wk.Deliveries {
				wk.Deliveries[i].Heard = false
			}
		},
		"an exchange open at W4's step that records no meeting": func(r *boundaryRecord) {
			r.Exchanges = append(r.Exchanges, &bExchange{Opened: w.Said, Conv: -1, EndedAt: -1})
		},
		"an exchange that records no end": func(r *boundaryRecord) {
			r.Exchanges = append(r.Exchanges, &bExchange{Opened: w.Said, Conv: -1, Lived: []bMeetingAt{{Step: w.Said, Meeting: "Z", Decided: true}}})
		},
	} {
		r := bCopy(t, h)
		change(r)
		if v2 := bControlJudge(r, m); v2.exempt["no-owner-exchange"] >= v.exempt["no-owner-exchange"] || !v2.unknownWith("call-1 heard W4") {
			t.Errorf("next-interim-and-final-not-in-old with %s: no-owner-exchange %d (was %d), undecided %v; want W4's question undecided", name, v2.exempt["no-owner-exchange"], v.exempt["no-owner-exchange"], v2.unknown)
		}
	}
	r := bCopy(t, h)
	delete(r.Words, "W4")
	if v2 := bControlJudge(r, m); v2.exempt["no-owner-exchange"] >= v.exempt["no-owner-exchange"] || !v2.failsWith("call-1 heard W4") && !v2.unknownWith("W4") {
		t.Errorf("next-interim-and-final-not-in-old without W4's word record: no-owner-exchange %d, floor fails %v, undecided %v; want W4's question owed", v2.exempt["no-owner-exchange"], v2.floorFails, v2.unknown)
	}
}

// decision-step-question: the judge records each item's delay from main's
// step to the head's call, in steps and on the capture count. On call-waits-for-start the
// head's call-1 hears W3 at its exchange's decision step, one step after
// main's; one step later still, it is SILENT. An item the head met with no
// delivery is not counted: on call-refused-when-deleted-before-start-known the head's call-1 never ran.
func TestBoundaryJudgeDecisionStepDelay(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "row call-waits-for-start opens")
	hc, mc := bCallByID(h, "call-1"), bCallByID(m, "call-1")
	i := slices.IndexFunc(v.delays, func(d bDelay) bool { return d.item == "call-1 heard W3" })
	if hc == nil || mc == nil || i < 0 {
		t.Fatalf("call-waits-for-start: no delay recorded for call-1's W3: delays %+v, decision-step-question %d", v.delays, v.exempt["decision-step-question"])
	}
	if d := v.delays[i]; d.mainStep != mc.Ran || d.headStep != hc.Ran || d.steps != hc.Ran-mc.Ran || d.steps <= 0 || !d.known || d.countS < 0 {
		t.Errorf("call-waits-for-start: call-1's W3 delay %+v; want main's step %d, the head's %d, %d steps and a count delay", d, mc.Ran, hc.Ran, hc.Ran-mc.Ran)
	}
	r := bCopy(t, h)
	bCallByID(r, "call-1").Ran = hc.Ran + 1
	if v2 := bControlJudge(r, m); !v2.failsWith("call-1 heard W3") {
		t.Errorf("call-waits-for-start with the head's call-1 run at step %d: not SILENT; floor fails %v", hc.Ran+1, v2.floorFails)
	}
	h, _, v = bJudgeControlKey(t, "row call-refused-when-deleted-before-start-known opens")
	if hc := bCallByID(h, "call-1"); hc == nil || hc.Ran >= 0 || v.exempt["decision-step-question"] != 0 || len(v.delays) != 0 {
		t.Errorf("call-refused-when-deleted-before-start-known, whose head call-1 never ran (%+v): decision-step-question %d, delays %+v; want none", hc, v.exempt["decision-step-question"], v.delays)
	}
}

// seed-word-decided-after-read: the word must still reach its meeting's
// voice by main's first call. On Esx W O F the head's call-1 hears W3;
// with W3 in no voice here (and out of main's call, so only the seed owes
// it), the seed item is SILENT.
func TestBoundaryJudgeSeedLateDelivery(t *testing.T) {
	h, m, v := bJudgeControlKey(t, "Esx W O F")
	if v.exempt["seed-word-decided-after-read"] == 0 || v.silent("seed") != 0 {
		t.Fatalf("Esx W O F: want W3 seed-word-decided-after-read and no seed SILENT: counted %v, floor fails %v", v.exempt, v.floorFails)
	}
	r, mm := bCopy(t, h), bCopy(t, m)
	bStripToken(r, "W3")
	for _, c := range mm.Calls {
		c.Heard = slices.DeleteFunc(c.Heard, func(s string) bool { return s == "W3" })
	}
	if v2 := bControlJudge(r, mm); v2.exempt["seed-word-decided-after-read"] >= v.exempt["seed-word-decided-after-read"] || !v2.failsWith("held W3", "decided after its seed read, never gave it to its voice") {
		t.Errorf("Esx W O F with W3 in no voice here: seed-word-decided-after-read %d (was %d), floor fails %v; want the seed item SILENT", v2.exempt["seed-word-decided-after-read"], v.exempt["seed-word-decided-after-read"], v2.floorFails)
	}
}

// seed-exchange-decided-after-read: when an exchange's meeting is decided
// after its seed read, each word of that meeting main's seed held must
// reach the voice, as a later context, a seed or a call's heard text, by
// main's first call. On start-decides-undecided-epochs, with W3 in no voice here, the seed item is
// SILENT; told to the conversation at main's first call's step, it is met;
// told one step later, it is SILENT. Where main ran no call of the
// conversation, no call sets a deadline: on paused-exchange-ends-before-next-wake the head's talk never
// gives W1 to its voice, so the item is undecided; told W1, it is met.
func TestBoundaryJudgeSeedExchangeLateDelivery(t *testing.T) {
	h, m := boundaryControlPair(t, "row start-decides-undecided-epochs opens")
	var v *bVerdict
	mi := slices.IndexFunc(m.Convs, func(c *bConv) bool { return slices.Contains(c.Seed, "W3") })
	if mi < 0 {
		t.Fatalf("start-decides-undecided-epochs: no main conversation holds W3 in its seed")
	}
	hi := slices.IndexFunc(h.Convs, func(c *bConv) bool { return c.Opened == m.Convs[mi].Opened })
	first := -1
	for _, c := range m.Calls {
		if c.Conv == mi && c.Ran >= 0 && (first < 0 || c.Ran < first) {
			first = c.Ran
		}
	}
	if hi < 0 || first < 0 {
		t.Fatalf("start-decides-undecided-epochs: no head conversation opened with main's %d, or main ran no call of it (first %d)", mi, first)
	}
	r := bCopy(t, h)
	bStripToken(r, "W3")
	v = bControlJudge(r, m)
	if !v.failsWith("held W3", "decided after its seed read, never gave it to its voice") {
		t.Errorf("start-decides-undecided-epochs with W3 in no voice here: the seed item is not SILENT; floor fails %v, counted %v", v.floorFails, v.exempt)
	}
	for _, tc := range []struct {
		at  int
		met bool
	}{{first, true}, {first + 1, false}} {
		told := bCopy(t, r)
		told.Convs[hi].Told = append(told.Convs[hi].Told, bAt{Step: tc.at, Tokens: []string{"W3"}})
		v2 := bControlJudge(told, m)
		failed := v2.failsWith("held W3", "decided after its seed read, never gave it to its voice")
		noted := slices.ContainsFunc(v2.notes, func(n string) bool { return strings.Contains(n, "held W3") })
		if failed == tc.met || noted != tc.met {
			t.Errorf("start-decides-undecided-epochs with W3 told to conversation %d at step %d (main's first call at %d): SILENT %v, noted %v; want met %v", hi, tc.at, first, failed, noted, tc.met)
		}
	}

	h, m, v = bJudgeControlKey(t, "row paused-exchange-ends-before-next-wake opens")
	if len(h.Convs) == 0 || !v.unknownWith("held W1", "main ran no call of it") || v.exempt["seed-exchange-decided-after-read"] != 0 {
		t.Fatalf("paused-exchange-ends-before-next-wake: want W1 undecided, as main ran no call of conversation 0: counted %v, undecided %v", v.exempt, v.unknown)
	}
	r = bCopy(t, h)
	r.Convs[0].Told = append(r.Convs[0].Told, bAt{Step: r.Convs[0].Opened, Tokens: []string{"W1"}})
	if v2 := bControlJudge(r, m); v2.unknownWith("held W1") || v2.failsWith("held W1") || v2.exempt["seed-exchange-decided-after-read"] == 0 {
		t.Errorf("paused-exchange-ends-before-next-wake with W1 told to conversation 0: undecided %v, floor fails %v, counted %v; want W1 met", v2.unknown, v2.floorFails, v2.exempt)
	}
}
