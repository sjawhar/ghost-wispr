package transcript

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWakePhrasePosition(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	cases := []struct {
		text   string
		wake   bool
		phrase string
		rest   string
	}{
		{"Wispr, what is happening with the realtime voice issue?", true, "Wispr", "what is happening with the realtime voice issue?"},
		{"Ghost Wispr, what is happening?", true, "Ghost Wispr", "what is happening?"},
		{"Hey Wispr, who holds it?", true, "Wispr", "who holds it?"},
		{"Okay. Wispr, go ahead.", true, "Wispr", "go ahead."},
		{"wispr what is happening", true, "Wispr", "what is happening"},
		// Deepgram may spell the name as the word; at the start of a
		// sentence and followed by a comma or a question word it is a call.
		{"Whisper, what is happening?", true, "Wispr", "what is happening?"},
		{"Whisper what is the status?", true, "Wispr", "what is the status?"},
		{"Wispr", true, "Wispr", ""},
		// The office run of 2026-11-21 heard the name as "Lispr".
		{"Lispr, what's the status of INFRA ten twenty seven?", true, "Wispr", "what's the status of INFRA ten twenty seven?"},
		{"Lispr, go ahead.", true, "Wispr", "go ahead."},
		// A name set off by a mark as a sentence's second or third word,
		// after words that are themselves set off by commas, before "go
		// ahead": "Yeah. LINUX, Whisper. Go ahead." in the office on
		// 2026-11-30 (dispatch://INFRA-6916).
		{"Yeah. LINUX, Whisper. Go ahead.", true, "Wispr", "Go ahead."},
		{"Right, LINUX, Whisper, go ahead.", true, "Wispr", "go ahead."},
		// Not calls.
		{"I will whisper it to you", false, "", ""},
		{"Whisper it to me later.", false, "", ""},
		{"We asked Wispr yesterday.", false, "", ""},
		{"The ghost whisper film was good.", false, "", ""},
		// "Lispr" counts only before a comma or at the end: before a call
		// word it is talk about the word (Sol's review of #135 at 21bbef7).
		{"Lispr is what the transcript printed.", false, "", ""},
		{"Lispr what is the status?", false, "", ""},
		// Not before a question, and not a name with no mark: the wake rule
		// for a question is as before.
		{"Yeah, LINUX, Whisper, what is happening?", false, "", ""},
		{"I think Whisper is great.", false, "", ""},
		{"Tell them Whisper go ahead.", false, "", ""},
		{"We said go ahead, Wispr. Go ahead.", false, "", ""},
		// Reported or quoted speech, and any command but "go ahead", after
		// such a name (Sol's second review of #216).
		{"We told Wispr, never mind.", false, "", ""},
		{"Say “Wispr, stop.”", false, "", ""},
		{"Tell Lispr, stop.", false, "", ""},
		{"Tell Whisper, stop.", false, "", ""},
		{"About Wispr, who has a hand up?", false, "", ""},
		{"Yeah, Wispr, who has a hand up?", false, "", ""},
		{"Okay so Wispr, stop.", false, "", ""},
		{"He said, “LINUX, Whisper. Go ahead.”", false, "", ""},
		{"“LINUX, Whisper. Go ahead.”", false, "", ""},
		// Inside a quotation that opened in an earlier sentence, with any
		// mark, or around a name of two words (Sol's third review of #216).
		{"He said “Okay. LINUX, Whisper, go ahead.”", false, "", ""},
		{"He said \"Okay. LINUX, Whisper, go ahead.\"", false, "", ""},
		{"Il a dit « Okay. LINUX, Whisper, go ahead. »", false, "", ""},
		{"Say, Ghost ‘Wispr, go ahead.’", false, "", ""},
		// A mark after punctuation, a right single mark, a full-width mark
		// (Sol's fourth review of #216).
		{"('LINUX, Whisper, go ahead.') is what she said.", false, "", ""},
		{"’LINUX, Whisper, go ahead.’ is what she said.", false, "", ""},
		{"＂LINUX, Whisper, go ahead.＂ is what she said.", false, "", ""},
		// An apostrophe inside a word quotes nothing.
		{"Yeah. LINUX's, Whisper. Go ahead.", true, "Wispr", "Go ahead."},
		{"Tell Whisper, go ahead.", false, "", ""},
		// "Mister" and the like are a person's address, not the name.
		{"Mister, what's the status of info 10/27?", false, "", ""},
		{"Miss Murray, what's the status?", false, "", ""},
		{"", false, "", ""},
	}
	for _, c := range cases {
		m, ok := d.Find(c.text)
		if ok != c.wake {
			t.Errorf("Find(%q) woke = %v, want %v", c.text, ok, c.wake)
			continue
		}
		if !ok {
			continue
		}
		if m.Phrase != c.phrase || m.Rest != c.rest {
			t.Errorf("Find(%q) = {%q, %q}, want {%q, %q}", c.text, m.Phrase, m.Rest, c.phrase, c.rest)
		}
	}
}

// TestGoAheadAsks fails if words after "go ahead" that ask for something
// ("and summarize ABC-12?") are not told apart from the bare command, the
// keys of Dispatch's projects an invitation names ("go ahead, ABC-12", "in for
// forty five hundred and two"), and politeness or a joining word between them
// ("please", "ABC-12 and XYZ-34"): with nothing waiting, only the first is a
// request (dispatch://INFRA-6916). A word before a number is a key only when
// it names a project: "summarize 217" is a request (Sol's review of #217).
// With no projects known, any key form counts as a key.
func TestGoAheadAsks(t *testing.T) {
	projects := []string{"ABC", "XYZ", "INFRA"}
	for rest, want := range map[string]bool{
		"go ahead":             false,
		"Go ahead.":            false,
		"go on":                false,
		"go ahead, ABC-12.":    false,
		"go ahead, INFRA 1027": false,
		"go ahead, in for forty five hundred and two.": false,
		"go ahead, please.":                            false,
		"go ahead, ABC-12, please.":                    false,
		"go ahead, ABC-12 and XYZ-34.":                 false,
		"go ahead and":                                 false,
		"go ahead and summarize ABC-12?":               true,
		"Go ahead, tell me about the budget.":          true,
		"go on and ask the agent on ABC-12":            true,
		"go ahead, summarize 217?":                     true,
		"go on, explain 42?":                           true,
	} {
		if got := GoAheadAsks(rest, projects); got != want {
			t.Errorf("GoAheadAsks(%q) = %v, want %v", rest, got, want)
		}
	}
	if GoAheadAsks("go ahead, ABC-12.", nil) {
		t.Error(`GoAheadAsks("go ahead, ABC-12.") with no projects known took the key for a request`)
	}
}

func TestCommands(t *testing.T) {
	cases := map[string]Command{
		"stop":                         Stop,
		"stop.":                        Stop,
		"Stop talking, please.":        Stop,
		"be quiet":                     Stop,
		"that's enough":                Stop,
		"go ahead":                     GoAhead,
		"Go ahead.":                    GoAhead,
		"go on":                        GoAhead,
		"go ahead, INFRA 1027":         GoAhead,
		"never mind":                   NeverMind,
		"Never mind.":                  NeverMind,
		"nevermind":                    NeverMind,
		"forget it":                    NeverMind,
		"who has a hand up?":           HandsUp,
		"Who has their hand up?":       HandsUp,
		"who's got a hand up":          HandsUp,
		"any hands up?":                HandsUp,
		"who handles the budget?":      Ask,
		"who is on INFRA 1027?":        Ask,
		"what is happening with this?": Ask,
		"":                             Ask,
	}
	for rest, want := range cases {
		if got := CommandOf(rest); got != want {
			t.Errorf("CommandOf(%q) = %v, want %v", rest, got, want)
		}
	}
}

// TestKeyterms fails if the keyterms do not start with the wake phrases, once
// each, with "Whisper" right after "Wispr", or pass Deepgram's limits. Nova-3
// knows how "Whisper" sounds, not "Wispr", which it heard as "Mister", "Miss
// Burr" and "Lispr" on 2026-11-21.
func TestKeyterms(t *testing.T) {
	keys := make([]string, 0, 400)
	for i := range 400 {
		keys = append(keys, "KEY-"+strings.Repeat("1", 1+i%3)+string(rune('A'+i%26)))
	}
	got := Keyterms([]string{"Wispr", "Ghost Wispr", "Wispr"}, keys)
	if len(got) > MaxKeyterms {
		t.Fatalf("%d keyterms, want at most %d", len(got), MaxKeyterms)
	}
	if !slices.Equal(got[:3], []string{"Wispr", "Whisper", "Ghost Wispr"}) {
		t.Fatalf("keyterms start %q, want the wake phrases first, once each, with Whisper after Wispr", got[:3])
	}
	tokens := 0
	for _, k := range got {
		tokens += len(strings.Fields(k))
	}
	if tokens > MaxKeytermTokens {
		t.Fatalf("%d keyterm words, want at most %d", tokens, MaxKeytermTokens)
	}
	seen := map[string]bool{}
	for _, k := range got {
		if seen[k] {
			t.Fatalf("keyterm %q twice", k)
		}
		seen[k] = true
	}
}

// TestWhisperNeverDisplacesAKeyterm fails if "Whisper" takes the place of a
// wake phrase or an issue key main sends when the list is full: with 98 keys
// after the two wake phrases, main sends all 98 and no room is left (Sol's
// review of #135 at 21bbef7: ABC-98 was dropped). With 97 keys there is
// room, and "Whisper" goes right after "Wispr".
func TestWhisperNeverDisplacesAKeyterm(t *testing.T) {
	for _, n := range []int{97, 98} {
		keys := make([]string, n)
		for i := range keys {
			keys[i] = fmt.Sprintf("ABC-%d", i+1)
		}
		got := Keyterms([]string{"Wispr", "Ghost Wispr"}, keys)
		if len(got) > MaxKeyterms {
			t.Fatalf("%d keys: %d keyterms, want at most %d", n, len(got), MaxKeyterms)
		}
		for _, k := range append([]string{"Wispr", "Ghost Wispr"}, keys...) {
			if !slices.Contains(got, k) {
				t.Fatalf("%d keys: keyterm %q dropped from %q", n, k, got)
			}
		}
		whisper := slices.Contains(got, "Whisper")
		if n == 97 && (!whisper || got[1] != "Whisper") {
			t.Fatalf("97 keys: keyterms start %q, want Whisper right after Wispr in the room left", got[:3])
		}
		if n == 98 && whisper {
			t.Fatalf("98 keys: Whisper sent in a full list %q", got)
		}
	}
}

// TestKeytermsKeepToDeepgramsLimits fails if the keyterms pass Deepgram's
// limits of 100 terms or 500 words, or stop short of either while terms are
// left: TestKeyterms's keys repeat, so neither limit was reached and both
// checks could be removed with it passing (Sol's review of #135 at 21bbef7).
// 150 distinct keys fill the 100 terms; 90 terms of seven words fill the 500
// words.
func TestKeytermsKeepToDeepgramsLimits(t *testing.T) {
	keys := make([]string, 150)
	for i := range keys {
		keys[i] = fmt.Sprintf("ABC-%d", i+1)
	}
	if got := Keyterms([]string{"Wispr", "Ghost Wispr"}, keys); len(got) != MaxKeyterms {
		t.Fatalf("150 distinct keys gave %d keyterms, want the limit %d", len(got), MaxKeyterms)
	}
	long := make([]string, 90)
	for i := range long {
		long[i] = fmt.Sprintf("project term one two three four number%d", i)
	}
	words := 0
	for _, k := range Keyterms(nil, long) {
		words += len(strings.Fields(k))
	}
	if words > MaxKeytermTokens || words+7 <= MaxKeytermTokens {
		t.Fatalf("90 seven-word terms gave %d words, want as many whole terms as fit in %d", words, MaxKeytermTokens)
	}
}

// TestAKeyRightAfterTheNameReadsAsTheKey fails if a key of the project
// Deepgram writes as "in for", said right after the wake phrase as a date or
// with a thousand, does not read as that project's key when the turn is read
// as words after the name: "Whisper, in for 10/27?" read as FOR-1027 (Sol's
// review of #135 at 21bbef7; main does the same). Not after the name, those
// forms still read as a date or an amount, as on main.
func TestAKeyRightAfterTheNameReadsAsTheKey(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, text := range []string{"Whisper, in for 10/27?", "Whisper, in for one thousand and twenty seven?", "Wispr, in for 10/27."} {
		m, ok := d.Find(text)
		if !ok {
			t.Fatalf("fixture: %q does not wake", text)
		}
		if got := IssueKeysAfterName(m.Rest); !slices.Equal(got, []string{"INFRA-1027"}) {
			t.Errorf("%q: keys %q after the name, want INFRA-1027", text, got)
		}
		if got := WriteKeysAfterName(m.Rest, []string{"INFRA"}); !strings.HasPrefix(got, "INFRA-1027") {
			t.Errorf("%q: the turn written %q, want INFRA-1027", text, got)
		}
	}
	for _, text := range []string{"In for five thousand dollars?", "In for 10/27, yes."} {
		if got := WriteKeys(text, []string{"INFRA"}); got != text {
			t.Errorf("%q, not after the name, written %q, want it as it was", text, got)
		}
	}
}

// fakeStream is a live Deepgram socket as LiveKeyterms reaches it: it records
// each Configure message's keyterms, and gives the hook OnConfigured set
// Deepgram's answer when the test says (answer).
type fakeStream struct {
	mu         sync.Mutex
	configured [][]string
	answered   func(keyterms []string, taken bool)
}

func (f *fakeStream) Configure(keyterms []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.configured = append(f.configured, slices.Clone(keyterms))
	return nil
}

func (f *fakeStream) OnConfigured(answer func(keyterms []string, taken bool)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answered = answer
}

// sent returns the keyterms of each Configure so far.
func (f *fakeStream) sent() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.configured)
}

// answer gives Deepgram's answer to the newest Configure: taken, or refused.
func (f *fakeStream) answer(taken bool) {
	f.mu.Lock()
	answered, keyterms := f.answered, f.configured[len(f.configured)-1]
	f.mu.Unlock()
	answered(keyterms, taken)
}

// waitSent waits for the stream's nth Configure and returns them all.
func waitSent(t *testing.T, f *fakeStream, n int) [][]string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(f.sent()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("the stream got %q, want %d Configure messages", f.sent(), n)
		}
		time.Sleep(time.Millisecond)
	}
	return f.sent()
}

// quickKeyterms are live keyterms whose resend of a refused list waits only
// 20 ms, attached to a stream dialled with them.
func quickKeyterms() (*LiveKeyterms, *fakeStream) {
	k := NewLiveKeyterms([]string{"Wispr"}, func() []string { return []string{"INFRA"} })
	k.retryAfter = 20 * time.Millisecond
	stream := &fakeStream{}
	k.Attach(stream, k.List())
	return k, stream
}

// TestKeytermsChangeOnJoin fails if a join or a leave does not change the
// live stream's keyterms with one Configure message, if the joined agents'
// keys do not come right after the wake phrases, if an unchanged list is sent
// again, if a socket dialled before a join misses it, or if the answer of the
// socket a new one replaced lets a second Configure go to the new one before
// it answered.
func TestKeytermsChangeOnJoin(t *testing.T) {
	k := NewLiveKeyterms([]string{"Wispr", "Ghost Wispr"}, func() []string { return []string{"INFRA", "OPS"} })
	base := []string{"Wispr", "Whisper", "Ghost Wispr", "INFRA", "OPS"}
	stream := &fakeStream{}
	k.Attach(stream, k.List())
	if !slices.Equal(k.List(), base) || len(stream.configured) != 0 {
		t.Fatalf("before a join: list %q, %d Configure messages; want %q and none", k.List(), len(stream.configured), base)
	}

	k.SetJoined([]string{"ABC-12"})
	joined := []string{"Wispr", "Whisper", "Ghost Wispr", "ABC-12", "INFRA", "OPS"}
	if len(stream.configured) != 1 || !slices.Equal(stream.configured[0], joined) {
		t.Fatalf("a join sent %q, want one Configure with %q", stream.configured, joined)
	}
	stream.answer(true)
	if !slices.Equal(k.List(), joined) {
		t.Fatalf("after a join a dial reads %q, want %q", k.List(), joined)
	}
	k.SetJoined([]string{"ABC-12"})
	if len(stream.configured) != 1 {
		t.Fatalf("an unchanged list was sent again: %q", stream.configured)
	}

	k.SetJoined(nil)
	if len(stream.configured) != 2 || !slices.Equal(stream.configured[1], base) {
		t.Fatalf("a leave sent %q, want a second Configure with %q", stream.configured, base)
	}
	stream.answer(true)

	// A socket dialled with the list from before a join, and attached after
	// it, is sent the list at once; the join itself went to the socket that
	// still carried the meeting.
	dialed := k.List()
	k.SetJoined([]string{"XYZ-9"})
	late := &fakeStream{}
	k.Attach(late, dialed)
	want := []string{"Wispr", "Whisper", "Ghost Wispr", "XYZ-9", "INFRA", "OPS"}
	if len(late.configured) != 1 || !slices.Equal(late.configured[0], want) {
		t.Fatalf("a socket dialled before the join got %q, want one Configure with %q", late.configured, want)
	}
	// From the attach on, a leave reaches the new socket only. The replaced
	// socket's answer comes late: the new one still waits for its own before
	// it is sent the leave.
	stream.answer(true)
	before := len(stream.configured)
	k.SetJoined(nil)
	if len(late.configured) != 1 {
		t.Fatalf("a leave went before the new socket answered its first Configure: %q", late.configured)
	}
	late.answer(true)
	if len(late.configured) != 2 || !slices.Equal(late.configured[1], base) {
		t.Fatalf("a leave after the attach sent the new socket %q, want a second Configure with %q", late.configured, base)
	}
	if len(stream.configured) != before {
		t.Fatalf("the socket the new one replaced was sent %q", stream.configured[before:])
	}
}

// TestOneConfigureWaitsForItsAnswer fails if a list goes while the last
// waits for Deepgram's answer (Deepgram refuses it, CONFIGURE_ALREADY_PENDING),
// if the answer does not send the newest list, or if a refusal sends the
// refused list again although a newer one is wanted, which goes at once.
func TestOneConfigureWaitsForItsAnswer(t *testing.T) {
	k, stream := quickKeyterms()
	k.SetJoined([]string{"ABC-12"})
	k.SetJoined([]string{"ABC-12", "XYZ-9"})
	k.SetJoined([]string{"XYZ-9"})
	if got := stream.sent(); len(got) != 1 {
		t.Fatalf("the stream got %q before it answered the first Configure, want one", got)
	}
	stream.answer(true)
	if got, want := stream.sent(), []string{"Wispr", "Whisper", "XYZ-9", "INFRA"}; len(got) != 2 || !slices.Equal(got[1], want) {
		t.Fatalf("after the answer the stream got %q, want the newest list %q second", got, want)
	}
	k.SetJoined([]string{"XYZ-9", "DEF-3"})
	stream.answer(false)
	want := []string{"Wispr", "Whisper", "XYZ-9", "DEF-3", "INFRA"}
	if got := stream.sent(); len(got) != 3 || !slices.Equal(got[2], want) {
		t.Fatalf("after a refusal with a newer list wanted the stream got %q, want %q third, at once", got, want)
	}
	time.Sleep(5 * k.retryAfter)
	if got := stream.sent(); len(got) != 3 {
		t.Fatalf("the stream got %q, want the refused list not sent again once a newer one went", got)
	}
}

// TestARefusedListIsNotTheStreams fails if a list Deepgram refused, with no
// join or leave since, counts as the stream's list: it must go once more
// after retryAfter, and only Deepgram taking it makes it the stream's, after
// which the same join sends nothing. The refusal hook must say the refusal,
// and that Deepgram took the list.
func TestARefusedListIsNotTheStreams(t *testing.T) {
	k, stream := quickKeyterms()
	refused := false
	k.SetRefusalHook(func(r bool) { refused = r })
	joined := []string{"Wispr", "Whisper", "ABC-12", "INFRA"}
	k.SetJoined([]string{"ABC-12"})
	stream.answer(false)
	if !refused {
		t.Fatal("the refusal hook did not say Deepgram refused the list")
	}
	if got := waitSent(t, stream, 2); !slices.Equal(got[1], joined) {
		t.Fatalf("after a refusal the stream got %q, want %q again", got, joined)
	}
	stream.answer(true)
	if refused {
		t.Fatal("the refusal hook still says a refusal after Deepgram took the list")
	}
	k.SetJoined([]string{"ABC-12"})
	time.Sleep(5 * k.retryAfter)
	if got := stream.sent(); len(got) != 2 {
		t.Fatalf("the stream got %q after Deepgram took the list, want no third Configure", got)
	}
}

// TestASecondRefusalWaitsForTheNextChange fails if a list Deepgram refused
// twice goes again before a join or a leave, or if the next one does not send
// it again, with a resend of its own.
func TestASecondRefusalWaitsForTheNextChange(t *testing.T) {
	k, stream := quickKeyterms()
	joined := []string{"Wispr", "Whisper", "ABC-12", "INFRA"}
	k.SetJoined([]string{"ABC-12"})
	stream.answer(false)
	waitSent(t, stream, 2)
	stream.answer(false)
	time.Sleep(5 * k.retryAfter)
	if got := stream.sent(); len(got) != 2 {
		t.Fatalf("after a second refusal the stream got %q, want no third Configure before the list changes", got)
	}
	k.SetJoined([]string{"ABC-12"})
	if got := stream.sent(); len(got) != 3 || !slices.Equal(got[2], joined) {
		t.Fatalf("the next join sent %q, want %q third, at once", got, joined)
	}
	stream.answer(false)
	if got := waitSent(t, stream, 4); !slices.Equal(got[3], joined) {
		t.Fatalf("after the next join's refusal the stream got %q, want %q again", got, joined)
	}
}

// refusalCalls records what each call of the refusal hook says.
type refusalCalls struct {
	mu    sync.Mutex
	calls []bool
}

func (r *refusalCalls) hook(refused bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, refused)
}

// heard returns what the hook heard so far, in order.
func (r *refusalCalls) heard() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// warns is whether the last call said a refusal.
func (r *refusalCalls) warns() bool {
	heard := r.heard()
	return len(heard) > 0 && heard[len(heard)-1]
}

// TestKeytermsRefusalEndsWhenTheStreamHasTheWantedList fails if the refusal
// hook still says a refusal once a leave makes the wanted list the one the
// stream has, with no Configure to answer: a leave after the refusal, a leave
// while the refused list's resend waits for its answer, and a leave while the
// first Configure waits for an answer that then refuses it, which must not
// warn at all. It also fails if such a leave sends a Configure.
func TestKeytermsRefusalEndsWhenTheStreamHasTheWantedList(t *testing.T) {
	t.Run("leave after the refusal", func(t *testing.T) {
		k, stream := quickKeyterms()
		k.retryAfter = time.Hour
		t.Cleanup(func() { k.Attach(nil, nil) })
		var hook refusalCalls
		k.SetRefusalHook(hook.hook)
		k.SetJoined([]string{"ABC-12"})
		stream.answer(false)
		if got := hook.heard(); !slices.Equal(got, []bool{true}) {
			t.Fatalf("control: after a refusal the hook heard %v, want [true]", got)
		}
		k.SetJoined(nil)
		if got := hook.heard(); !slices.Equal(got, []bool{true, false}) {
			t.Fatalf("the leave made the wanted list the stream's, but the hook heard %v, want [true false]", got)
		}
		if got := stream.sent(); len(got) != 1 {
			t.Fatalf("a leave to the list the stream has sent %q, want no second Configure", got)
		}
	})
	t.Run("leave while the resend waits", func(t *testing.T) {
		k, stream := quickKeyterms()
		var hook refusalCalls
		k.SetRefusalHook(hook.hook)
		k.SetJoined([]string{"ABC-12"})
		stream.answer(false)
		waitSent(t, stream, 2)
		k.SetJoined(nil)
		if got := hook.heard(); !slices.Equal(got, []bool{true, false}) {
			t.Fatalf("the leave made the wanted list the stream's while the resend waits, but the hook heard %v, want [true false]", got)
		}
		stream.answer(false)
		time.Sleep(5 * k.retryAfter)
		if got := hook.heard(); !slices.Equal(got, []bool{true, false}) {
			t.Fatalf("the resend's refusal came after the leave, but the hook heard %v, want [true false]", got)
		}
		if got := stream.sent(); len(got) != 2 {
			t.Fatalf("the stream got %q, want no third Configure for the list it has", got)
		}
	})
	t.Run("leave while the first Configure waits", func(t *testing.T) {
		k, stream := quickKeyterms()
		var hook refusalCalls
		k.SetRefusalHook(hook.hook)
		k.SetJoined([]string{"ABC-12"})
		k.SetJoined(nil)
		stream.answer(false)
		time.Sleep(5 * k.retryAfter)
		if got := hook.heard(); len(got) != 0 {
			t.Fatalf("Deepgram refused a list nobody wants any more and the stream has the wanted one, but the hook heard %v, want nothing", got)
		}
		if got := stream.sent(); len(got) != 1 {
			t.Fatalf("the stream got %q, want no second Configure for the list it has", got)
		}
	})
}

// TestKeytermsRefusalLastsWhileTheWantedListIsMissing fails if the refusal
// hook stops saying a refusal while the stream still lacks the wanted list: a
// newer join's Configure waits, Deepgram refuses it too, or a leave leaves a
// list the stream does not have. Only Deepgram taking the wanted list ends it.
func TestKeytermsRefusalLastsWhileTheWantedListIsMissing(t *testing.T) {
	k, stream := quickKeyterms()
	k.retryAfter = time.Hour
	t.Cleanup(func() { k.Attach(nil, nil) })
	var hook refusalCalls
	k.SetRefusalHook(hook.hook)
	k.SetJoined([]string{"ABC-12"})
	stream.answer(false)
	if !hook.warns() {
		t.Fatalf("control: after a refusal the hook heard %v, want a refusal last", hook.heard())
	}
	k.SetJoined([]string{"ABC-12", "XYZ-9"})
	if got := stream.sent(); len(got) != 2 {
		t.Fatalf("control: a newer join after a refusal sent %q, want a second Configure at once", got)
	}
	if !hook.warns() {
		t.Fatalf("a newer join's Configure waits and the stream still lacks the wanted list, but the hook heard %v", hook.heard())
	}
	stream.answer(false)
	if !hook.warns() {
		t.Fatalf("Deepgram refused the newer list too, but the hook heard %v", hook.heard())
	}
	k.SetJoined([]string{"ABC-12"})
	if got := stream.sent(); len(got) != 3 {
		t.Fatalf("control: a leave to a list the stream lacks sent %q, want a third Configure at once", got)
	}
	if !hook.warns() {
		t.Fatalf("a leave left a list the stream lacks, but the hook heard %v", hook.heard())
	}
	stream.answer(true)
	if hook.warns() {
		t.Fatalf("Deepgram took the wanted list, but the hook heard %v", hook.heard())
	}
}

// TestIsName fails if a word Deepgram writes for the name, as configured or as a sound-alike, is
// not recognised as the name, or another word is. "Post Wispr," or "Post Wispr." is the name
// "Ghost Wispr"; "Post Wispr notes" has a request verb followed by a name-containing object, and
// is not the name (Sol's review of #262 at b8b1904c).
func TestIsName(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for _, c := range []struct {
		word, next, after string
		want              bool
	}{
		{"Wispr,", "", "", true}, {"wispr", "status", "", true}, {"Whisper.", "", "", true}, {"Ghost", "", "", true},
		{"Lispr,", "", "", true}, {"Post", "Wispr,", "check", true}, {"Post", "whisper.", "What", true},
		{"Post", "Wispr", "notes", false}, {"Post", "Wispr,", "Otter", false}, {"Post", "a", "comment", false}, {"Post", "", "", false},
		{"Tell", "", "", false}, {"whiskey", "", "", false}, {"Mister,", "", "", false}, {"", "", "", false},
	} {
		if got := d.IsName(c.word, c.next, c.after); got != c.want {
			t.Errorf("IsName(%q, %q, %q) = %v, want %v", c.word, c.next, c.after, got, c.want)
		}
	}
}

// TestIssueKeyForms fails if a key spoken in a common form does not read as
// its written key, or a phrase with no key reads as one.
func TestIssueKeyForms(t *testing.T) {
	cases := map[string][]string{
		"what is happening with INFRA-1027?":     {"INFRA-1027"},
		"go ahead, infra 1027":                   {"INFRA-1027"},
		"INFRA 1027 and ABC-12":                  {"INFRA-1027", "ABC-12"},
		"infra ten twenty-seven":                 {"INFRA-1027"},
		"infra ten twenty seven please":          {"INFRA-1027"},
		"infra one zero two seven":               {"INFRA-1027"},
		"infra one oh two seven":                 {"INFRA-1027"},
		"Infra-1027.":                            {"INFRA-1027"},
		"infra 1027's spec":                      {"INFRA-1027"},
		"infra fifteen":                          {"INFRA-15"},
		"infra forty":                            {"INFRA-40"},
		"infra eleven hundred":                   {"INFRA-1100"},
		"infra eleven hundred five":              {"INFRA-1105"},
		"what is happening with the voice work?": nil,
		"go ahead":                               nil,
		"I will be there in a minute":            nil,
		// As Deepgram wrote Aura's "infra 4592" in end-to-end run 8c, and as
		// people say it.
		"ask the agent on in for forty five hundred and two": {"INFRA-4502"},
		// A hundred after "in for" reads as main read it, after any word
		// (Sol's review of #133 at 2949b83).
		"go ahead, in for forty five hundred and two": {"INFRA-4502"},
		"infra forty-five ninety-two":                 {"INFRA-4592"},
		"infra four five nine two":                    {"INFRA-4592"},
		"in for forty five ninety two please":         {"INFRA-4592"},
		"I am in for a minute":                        nil,
		// End-to-end run 8e: smart formatting writes "4,592".
		"ask the agent on in For 4,592 when": {"INFRA-4592"},
		// The office run of 2026-11-21: smart formatting wrote "ten
		// twenty seven" as a date.
		"what's the status of infra 10/27?": {"INFRA-1027"},
		"What's the status of INFRA 10/27?": {"INFRA-1027"},
	}
	for text, want := range cases {
		if got := IssueKeys(text); !slices.Equal(got, want) {
			t.Errorf("IssueKeys(%q) = %q, want %q", text, got, want)
		}
	}
}

// TestSpokenKeysAreWritten fails if a key of a known project, said in a
// common form, is not written as the key in the turn the Concierge gets, or
// if words that name no known project's issue change.
func TestSpokenKeysAreWritten(t *testing.T) {
	projects := []string{"INFRA", "ABC", "BET", "OPS"}
	for text, want := range map[string]string{
		"please ask the agent on in for forty five ninety two when it ships?": "please ask the agent on INFRA-4592 when it ships?",
		"what about infra ten twenty-seven today":                             "what about INFRA-1027 today",
		"is abc 12 done":                     "is ABC-12 done",
		"what changed in the last 30 days":   "what changed in the last 30 days",
		"I am in for a minute":               "I am in for a minute",
		"what is happening with INFRA-1027?": "what is happening with INFRA-1027?",
		// "in for" reads as INFRA only before a number of three or more
		// digits, as issue numbers are; a duration is not one (ReviewPR89).
		"we're in for thirty minutes?":  "we're in for thirty minutes?",
		"we are in for 45 more minutes": "we are in for 45 more minutes",
		// Nor is a year (ReviewPR89's round 3); the project said as a word
		// still reads.
		"we're in for 2027":                "we're in for 2027",
		"we're in for twenty twenty seven": "we're in for twenty twenty seven",
		"what about infra 2027":            "what about INFRA-2027",
		// The office run of 2026-11-21: smart formatting wrote "ten
		// twenty seven" as a date.
		"what's the status of infra 10/27?": "what's the status of INFRA-1027?",
		"What's the status of INFRA 10/27?": "What's the status of INFRA-1027?",
		// A key of one digit (live on 2026-11-25): as the voice says
		// INFRA-7. "One" after a project is a pronoun as often as a
		// number, so it is no key of one digit; a longer number that
		// starts with it still is.
		"who is working on infra seven": "who is working on INFRA-7",
		"the infra one":                 "the infra one",
		"is INFRA one of them":          "is INFRA one of them",
		"what about infra one oh five":  "what about INFRA-105",
		// A key of one digit is written only as a bare issue reference
		// (BareIssueReference, Sol's review of #194): the turn's whole
		// object, or the whole turn. Inside other speech it is speech,
		// though BET and OPS are projects.
		"what about infra 7": "what about INFRA-7",
		"infra seven?":       "INFRA-7?",
		"ask the agent on infra seven is it merged": "ask the agent on INFRA-7 is it merged",
		"I bet five dollars":                        "I bet five dollars",
		"I bet 5":                                   "I bet 5",
		"the infra 3 times":                         "the infra 3 times",
		"ops 1 and 2":                               "ops 1 and 2",
		"is abc 12 done, or bet 5":                  "is ABC-12 done, or bet 5",
	} {
		if got := WriteKeys(text, projects); got != want {
			t.Errorf("WriteKeys(%q) = %q, want %q", text, got, want)
		}
	}
}

// TestABareIssueReferenceIsAKey (Sol's review of #194, O1): a key of one
// digit said as a project word and a number is a key only as a bare issue
// reference: the turn alone, the question's whole object, or the key an ask
// names. Inside other speech it is speech, though the word is a project's:
// Sol's "I bet 5", "I'd bet 2 of them", "the infra 3 times" and "ops 1"
// before more words. Each turn marks the key in brackets. It fails if a
// project word and one digit inside other speech read as a key, or if a
// bare reference does not.
func TestABareIssueReferenceIsAKey(t *testing.T) {
	for turn, want := range map[string]bool{
		"[infra 7]":                               true,
		"[INFRA seven]?":                          true,
		"what about [infra 7]":                    true,
		"status of [infra 7]":                     true,
		"what's the status of [infra 7]?":         true,
		"who's on [infra 7]":                      true,
		"What is happening with [INFRA 7]":        true,
		"Who is working on [INFRA? 7].":           true,
		"what is [infra 7]":                       true,
		"how's [infra 7]":                         true,
		"yes, [infra 7]":                          true,
		"no, not [infra 7]":                       true,
		"[infra 7], please":                       true,
		"ask the agent on [infra 7] is it merged": true,
		"[ops 1]":                                 true,
		"I [bet 5]":                               false,
		"I'd [bet 2] of them":                     false,
		"the [infra 3] times":                     false,
		"[ops 1] and 2":                           false,
		"I [bet five] dollars":                    false,
		"is abc 12 done, or [bet 5]":              false,
		"what about [infra 7] and infra 8":        false,
		"what changed in the [last 7] days":       false,
	} {
		before, rest, _ := strings.Cut(turn, "[")
		_, after, _ := strings.Cut(rest, "]")
		if got := BareIssueReference(before, after); got != want {
			t.Errorf("BareIssueReference in %q = %v, want %v", turn, got, want)
		}
	}
}

// TestThanksEndsAnExchange fails if a thank-you to Wispr is not read as one,
// or other words are.
func TestThanksEndsAnExchange(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for text, want := range map[string]bool{
		"Thanks, Wispr.":         true,
		"thank you Wispr":        true,
		"Thanks Ghost Wispr!":    true,
		"thanks, whisper":        true,
		"thanks":                 false,
		"Wispr, thanks for that": false,
		"thanks, now the budget": false,
	} {
		if got := d.Thanks(text); got != want {
			t.Errorf("Thanks(%q) = %v, want %v", text, got, want)
		}
	}
}
