package transcript

import (
	"fmt"
	"slices"
	"strings"
	"testing"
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
		// The opener rule alone (dispatch://INFRA-4592 R11): at most one
		// opener comes before the name, so a name set off as a sentence's
		// second or third word is no call, even before "go ahead" ("Yeah.
		// LINUX, Whisper. Go ahead." in the office on 2026-11-30).
		{"Hey, Wispr, go ahead", true, "Wispr", "go ahead"},
		{"Yes, so, Wispr, go ahead", false, "", ""},
		{"Yeah. LINUX, Whisper. Go ahead.", false, "", ""},
		{"Right, LINUX, Whisper, go ahead.", false, "", ""},
		{"Yeah. LINUX's, Whisper. Go ahead.", false, "", ""},
		// Not calls.
		{"I will whisper it to you", false, "", ""},
		{"Whisper it to me later.", false, "", ""},
		{"We asked Wispr yesterday.", false, "", ""},
		{"The ghost whisper film was good.", false, "", ""},
		// "Lispr" counts only before a comma or at the end: before a call
		// word it is talk about the word (Sol's review of #135 at 21bbef7).
		{"Lispr is what the transcript printed.", false, "", ""},
		{"Lispr what is the status?", false, "", ""},
		// Not a name after other words, or with no mark.
		{"Yeah, LINUX, Whisper, what is happening?", false, "", ""},
		{"I think Whisper is great.", false, "", ""},
		{"Tell them Whisper go ahead.", false, "", ""},
		{"We said go ahead, Wispr. Go ahead.", false, "", ""},
		// Reported or quoted speech, with any mark, across sentences or
		// around a name of two words (Sol's reviews of #216).
		{"We told Wispr, never mind.", false, "", ""},
		{"Say “Wispr, stop.”", false, "", ""},
		{"Tell Lispr, stop.", false, "", ""},
		{"Tell Whisper, stop.", false, "", ""},
		{"About Wispr, who has a hand up?", false, "", ""},
		{"Yeah, Wispr, who has a hand up?", false, "", ""},
		{"Okay so Wispr, stop.", false, "", ""},
		{"He said, “LINUX, Whisper. Go ahead.”", false, "", ""},
		{"“LINUX, Whisper. Go ahead.”", false, "", ""},
		{"He said “Okay. LINUX, Whisper, go ahead.”", false, "", ""},
		{"He said \"Okay. LINUX, Whisper, go ahead.\"", false, "", ""},
		{"Il a dit « Okay. LINUX, Whisper, go ahead. »", false, "", ""},
		{"Say, Ghost ‘Wispr, go ahead.’", false, "", ""},
		{"('LINUX, Whisper, go ahead.') is what she said.", false, "", ""},
		{"’LINUX, Whisper, go ahead.’ is what she said.", false, "", ""},
		{"＂LINUX, Whisper, go ahead.＂ is what she said.", false, "", ""},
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

// TestLiveKeytermsReadTheProjectKeysAtEachDial fails if List, the list a dial
// sends, does not give the wake phrases and then Dispatch's project keys as
// the projects function gives them at that read: a key that arrived after the
// last dial must be in the next one. With no projects function the list is
// the wake phrases alone.
func TestLiveKeytermsReadTheProjectKeysAtEachDial(t *testing.T) {
	projects := []string{"INFRA", "OPS"}
	k := NewLiveKeyterms([]string{"Wispr", "Ghost Wispr"}, func() []string { return projects })
	if got, want := k.List(), []string{"Wispr", "Whisper", "Ghost Wispr", "INFRA", "OPS"}; !slices.Equal(got, want) {
		t.Fatalf("the first dial reads %q, want %q", got, want)
	}
	projects = []string{"INFRA", "OPS", "LINUX"}
	if got, want := k.List(), []string{"Wispr", "Whisper", "Ghost Wispr", "INFRA", "OPS", "LINUX"}; !slices.Equal(got, want) {
		t.Fatalf("a dial after a project key arrived reads %q, want %q", got, want)
	}
	if got, want := NewLiveKeyterms([]string{"Wispr"}, nil).List(), []string{"Wispr", "Whisper"}; !slices.Equal(got, want) {
		t.Fatalf("with no projects function a dial reads %q, want %q", got, want)
	}
}

// TestIsName fails if a word Deepgram writes for the name, as configured or as
// a sound-alike, is not recognised as the name, or another word is.
func TestIsName(t *testing.T) {
	d := New([]string{"Wispr", "Ghost Wispr"})
	for word, want := range map[string]bool{
		"Wispr,": true, "wispr": true, "Whisper.": true, "Ghost": true, "Lispr,": true,
		"Tell": false, "whiskey": false, "Mister,": false, "": false,
	} {
		if got := d.IsName(word); got != want {
			t.Errorf("IsName(%q) = %v, want %v", word, got, want)
		}
	}
}
