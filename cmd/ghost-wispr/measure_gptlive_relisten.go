package main

import (
	"strconv"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// timelineRelisten is one re-listen (relistenOutside): the audio the instrument took for a word
// outside its window, [Clip[0], Clip[1]) in samples, with SHA256, the hex SHA-256 of its PCM
// bytes, given to Deepgram alone, and the words it heard there as it wrote them, or Error, why it
// gave none. deepgram-relisten.json keeps each re-listen Deepgram answered, as
// deepgram-regions.json keeps the regions.
type timelineRelisten struct {
	Clip   [2]int64 `json:"clip"`
	SHA256 string   `json:"sha256"`
	Heard  []string `json:"heard"`
	Error  string   `json:"error,omitempty"`
}

// otherWord says whether the re-listen heard words in its clip none of which could be target, a
// normalised transcript word. It is one of the two things that make a word outside its window
// unknown (relistenOutside); alone it never does. Only Deepgram's words that normalise to
// something count: with none, or with no answer, it is false. It is false too when any run of
// the heard words, alone or joined with no space, could be the target (relistenCouldBe): the
// comparison is broad on purpose, as a false match only keeps the word outside.
func (rl *timelineRelisten) otherWord(target string) bool {
	if rl.Error != "" {
		return false
	}
	var heard []string
	for _, h := range rl.Heard {
		if w := gptlive.NormWord(h); strings.ReplaceAll(w, "'", "") != "" {
			heard = append(heard, w)
		}
	}
	if len(heard) == 0 {
		return false
	}
	for i := range heard {
		for j := i + 1; j <= len(heard); j++ {
			if relistenCouldBe(target, heard[i:j]) {
				return false
			}
		}
	}
	return true
}

// relistenCouldBe says whether the heard words run, joined with no space, could be target, both
// normalised: apostrophes aside, the same, any part of it at its start or end (a clip cut short at
// either edge: "to" for "together", "x" for "x-ray"), the same sound key ("too" for "two", "write"
// for "right"), the same number ("21" for "twenty-one"), or an expanded contraction ("will not" for
// "won't", "i am" for "i'm").
func relistenCouldBe(target string, run []string) bool {
	joined := strings.Join(run, "")
	t, j := strings.ReplaceAll(target, "'", ""), strings.ReplaceAll(joined, "'", "")
	if t == "" || j == "" {
		return false
	}
	if t == j || strings.HasPrefix(t, j) || strings.HasSuffix(t, j) || strings.Contains(j, t) {
		return true
	}
	if k := relistenSoundKey(t); k != "" && k == relistenSoundKey(j) {
		return true
	}
	if a, ok := relistenNumber(t); ok {
		if b, ok := relistenNumber(j); ok && a == b {
			return true
		}
	}
	for _, expanded := range relistenExpansions(target) {
		if expanded == j {
			return true
		}
	}
	return false
}

// relistenSoundKey is a broad key of how w sounds, broader than Metaphone on purpose: a few
// spellings of one sound made one ("wr" and "r", "ph" and "f", "gh" and nothing, "th"), voiced and
// voiceless pairs made one (b p, d t, g k, v f, z s), and vowels, "w", "h" and "y" left out, then
// repeats made one. So "two" and "too" are "t", "four" and "for" "fr", "right" and "write" "rt",
// "one" and "won" "n", while "cum" is "km" and "together" "tk0r".
func relistenSoundKey(w string) string {
	w = strings.NewReplacer("tch", "x", "wr", "r", "kn", "n", "gn", "n", "ph", "f", "gh", "", "ck", "k", "ch", "x", "sh", "x", "th", "0", "dg", "j", "qu", "k", "x", "ks").Replace(w)
	var key []byte
	for i := range len(w) {
		c := w[i]
		switch c {
		case 'a', 'e', 'i', 'o', 'u', 'y', 'w', 'h':
			continue
		case 'c':
			c = 'k'
			if i+1 < len(w) && strings.IndexByte("eiy", w[i+1]) >= 0 {
				c = 's'
			}
		case 'b':
			c = 'p'
		case 'd':
			c = 't'
		case 'g', 'q':
			c = 'k'
		case 'v':
			c = 'f'
		case 'z':
			c = 's'
		}
		if c < 'a' && c != '0' || c > 'z' {
			continue
		}
		if len(key) == 0 || key[len(key)-1] != c {
			key = append(key, c)
		}
	}
	return string(key)
}

// relistenNumberWords are the words of a number, as NormWord leaves them (no space or hyphen).
var relistenNumberWords = map[string]int{
	"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9,
	"ten": 10, "eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15, "sixteen": 16,
	"seventeen": 17, "eighteen": 18, "nineteen": 19, "twenty": 20, "thirty": 30, "forty": 40, "fifty": 50,
	"sixty": 60, "seventy": 70, "eighty": 80, "ninety": 90, "hundred": 100, "thousand": 1000, "and": -1,
}

// relistenNumber is the number w says: digits ("21"), or number words run together as NormWord
// leaves "twenty-one" or "two hundred and five" joined ("twentyone", "twohundredandfive"); ok
// false when w is neither.
func relistenNumber(w string) (n int, ok bool) {
	if v, err := strconv.Atoi(w); err == nil {
		return v, true
	}
	total, current, words := 0, 0, 0
	for len(w) > 0 {
		longest, value := "", 0
		for word, v := range relistenNumberWords {
			if len(word) > len(longest) && strings.HasPrefix(w, word) {
				longest, value = word, v
			}
		}
		if longest == "" {
			return 0, false
		}
		w = w[len(longest):]
		switch value {
		case -1:
			continue
		case 100:
			current = max(current, 1) * 100
		case 1000:
			total, current = total+max(current, 1)*1000, 0
		default:
			current += value
		}
		words++
	}
	return total + current, words > 0
}

// relistenExpansions is what contraction w says in full, each joined with no space ("won't" is
// "willnot", "i'm" "iam", "we've" "wehave"); none when w is no contraction.
func relistenExpansions(w string) []string {
	head, tail, ok := strings.Cut(w, "'")
	if !ok {
		return nil
	}
	switch w {
	case "won't":
		return []string{"willnot"}
	case "can't":
		return []string{"cannot", "cantnot"}
	case "shan't":
		return []string{"shallnot"}
	case "ain't":
		return []string{"amnot", "isnot", "arenot", "hasnot", "havenot"}
	}
	switch tail {
	case "t":
		if base, ok := strings.CutSuffix(head, "n"); ok {
			return []string{base + "not"}
		}
	case "re":
		return []string{head + "are"}
	case "ve":
		return []string{head + "have"}
	case "ll":
		return []string{head + "will", head + "shall"}
	case "d":
		return []string{head + "would", head + "had", head + "did"}
	case "m":
		return []string{head + "am"}
	case "s":
		return []string{head + "is", head + "has", head + "us", head + "does"}
	}
	return nil
}
