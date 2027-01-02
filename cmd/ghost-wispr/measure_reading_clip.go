package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// readingClipUsageLine is the reading clip builder's command line, which the measure command's
// usage lists too.
const readingClipUsageLine = `ghost-wispr measure reading-clip -out DIR [-paragraphs 8] [-paragraph-seconds 20] [-gap 800ms] SPEAKER_DIR_A SPEAKER_DIR_B`

const readingClipUsage = "usage: " + readingClipUsageLine

// The corpus the reading clip comes from, named in its manifest: its readers consented to its
// public release, under CC BY 4.0, which asks that each use name it.
const (
	readingClipCorpus        = "LibriSpeech ASR corpus"
	readingClipCorpusURL     = "https://www.openslr.org/12"
	readingClipCorpusLicence = "CC BY 4.0"
)

// runMeasureReadingClip builds the reading clip of accept-voice.sh's measure-echo: two consenting
// LibriSpeech readers who read in turns, a paragraph each, which the rig speaker plays in the
// room in place of two people reading at their seats.
//
//	ghost-wispr measure reading-clip -out DIR [-paragraphs 8] [-paragraph-seconds 20] [-gap 800ms] SPEAKER_DIR_A SPEAKER_DIR_B
//
// Each SPEAKER_DIR is one LibriSpeech speaker's directory, LibriSpeech/<subset>/<speaker>/, whose
// chapter directories hold the chapter's transcript, <speaker>-<chapter>.trans.txt, a line
// "<utterance id> WORDS..." for each utterance, and each utterance's audio as
// <utterance id>.wav: the corpus ships FLAC, which the builder does not decode, so the FLAC files
// are converted first (the refusal names the ffmpeg loop). A paragraph is the shortest run of
// consecutive utterances of one chapter, in utterance order, whose audio reaches
// -paragraph-seconds; a run that the chapter's end cuts short is skipped. The clip holds
// -paragraphs paragraphs, speaker A's first, then B's, A's, ..., with -gap of silence between two,
// each speaker's in the corpus's order.
//
// It writes DIR/reading.wav (16 kHz mono 16-bit PCM), DIR/reading.txt (one paragraph a line, the
// words in order in lower case, as --read-text takes them), and DIR/manifest.json (each
// paragraph's speaker, chapter and utterances, with each one's SHA-256 and its span in
// reading.wav, and the corpus's name, URL and licence). It checks every input it uses before it
// writes anything, and writes DIR beside itself and renames it into place (writeCorpusDir): a
// refusal or a failure leaves no DIR. It refuses an existing DIR, two directories of one speaker,
// and a speaker whose chapters give too few paragraphs.
func runMeasureReadingClip(args []string, stdout, stderr io.Writer) int {
	var o readingClipOptions
	flags := flag.NewFlagSet("measure reading-clip", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.out, "out", "", "the directory to create for the clip; it must not exist")
	flags.IntVar(&o.paragraphs, "paragraphs", 8, "the paragraphs in the clip, the two speakers' in turn, speaker A's first; at least 2")
	flags.Float64Var(&o.paragraphSeconds, "paragraph-seconds", 20, "the least speech of a paragraph, in seconds: each is the shortest run of consecutive utterances of one chapter that reaches it")
	flags.DurationVar(&o.gap, "gap", 800*time.Millisecond, "the silence between two paragraphs")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	o.speakers = flags.Args()
	if err := o.check(); err != nil {
		_, _ = fmt.Fprintf(stderr, "measure reading-clip: %v\n%s\n", err, readingClipUsage)
		return 2
	}
	summary, err := buildReadingClip(&o)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure reading-clip: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, summary)
	return 0
}

// readingClipOptions are the reading clip builder's flags and its two speaker directories.
type readingClipOptions struct {
	out              string
	paragraphs       int
	paragraphSeconds float64
	gap              time.Duration
	speakers         []string
}

// check refuses a command line the builder cannot build from, before anything is read.
func (o *readingClipOptions) check() error {
	switch {
	case o.out == "":
		return errors.New("give -out DIR")
	case len(o.speakers) != 2:
		return fmt.Errorf("give two speaker directories, not %d", len(o.speakers))
	case o.paragraphs < 2:
		return fmt.Errorf("-paragraphs %d: give at least 2, one for each speaker", o.paragraphs)
	case !(o.paragraphSeconds > 0):
		return fmt.Errorf("-paragraph-seconds %g: give more than 0", o.paragraphSeconds)
	case o.gap < 0:
		return fmt.Errorf("-gap %s: give 0 or more", o.gap)
	}
	return nil
}

// readingUtterance is one utterance of a paragraph: its id, its audio file, the words of its
// transcript in lower case, its samples, and the SHA-256 of its file's bytes.
type readingUtterance struct {
	id, file string
	words    []string
	pcm      []int16
	sum      [sha256.Size]byte
}

// readingParagraph is one speaker's paragraph: consecutive utterances of one chapter.
type readingParagraph struct {
	speaker, chapter string
	utterances       []readingUtterance
}

// samples is how many samples the paragraph's utterances hold together.
func (p readingParagraph) samples() int {
	n := 0
	for _, u := range p.utterances {
		n += len(u.pcm)
	}
	return n
}

// readingClipManifest is DIR/manifest.json.
type readingClipManifest struct {
	Corpus struct {
		Name    string `json:"name"`
		URL     string `json:"url"`
		Licence string `json:"licence"`
	} `json:"corpus"`
	Rate             int                        `json:"rate"`
	ParagraphSeconds float64                    `json:"paragraph_seconds"`
	GapSeconds       float64                    `json:"gap_seconds"`
	Seconds          float64                    `json:"seconds"`
	Words            int                        `json:"words"`
	Paragraphs       []readingManifestParagraph `json:"paragraphs"`
}

type readingManifestParagraph struct {
	Speaker    string                     `json:"speaker"`
	Chapter    string                     `json:"chapter"`
	From       float64                    `json:"from"`
	To         float64                    `json:"to"`
	Words      int                        `json:"words"`
	Utterances []readingManifestUtterance `json:"utterances"`
}

type readingManifestUtterance struct {
	ID     string  `json:"id"`
	File   string  `json:"file"`
	SHA256 string  `json:"sha256"`
	From   float64 `json:"from"`
	To     float64 `json:"to"`
}

// buildReadingClip builds the clip o asks for and returns what it built.
func buildReadingClip(o *readingClipOptions) (string, error) {
	out, dirs, err := corpusPaths(o.out, o.speakers)
	if err != nil {
		return "", err
	}
	ids := [2]string{filepath.Base(dirs[0]), filepath.Base(dirs[1])}
	if ids[0] == ids[1] {
		return "", fmt.Errorf("%s and %s are both speaker %s: give two speakers", o.speakers[0], o.speakers[1], ids[0])
	}
	need := [2]int{(o.paragraphs + 1) / 2, o.paragraphs / 2}
	minSamples := int(o.paragraphSeconds*local.SampleRate + 0.5)
	var each [2][]readingParagraph
	for s := range 2 {
		each[s], err = readingParagraphs(dirs[s], ids[s], need[s], minSamples)
		if err != nil {
			return "", err
		}
		if len(each[s]) < need[s] {
			return "", fmt.Errorf("speaker %s (%s) gives %d paragraphs of at least %g s of speech, one chapter each, and the clip needs %d: give another speaker, fewer -paragraphs or a shorter -paragraph-seconds",
				ids[s], o.speakers[s], len(each[s]), o.paragraphSeconds, need[s])
		}
	}
	paragraphs := make([]readingParagraph, 0, o.paragraphs)
	for i := range o.paragraphs {
		paragraphs = append(paragraphs, each[i%2][i/2])
	}

	gap := make([]int16, int(int64(o.gap)*local.SampleRate/int64(time.Second)))
	var manifest readingClipManifest
	manifest.Corpus.Name, manifest.Corpus.URL, manifest.Corpus.Licence = readingClipCorpus, readingClipCorpusURL, readingClipCorpusLicence
	manifest.Rate, manifest.ParagraphSeconds, manifest.GapSeconds = local.SampleRate, o.paragraphSeconds, float64(len(gap))/local.SampleRate
	var pcm []int16
	var text strings.Builder
	for i, p := range paragraphs {
		if i > 0 {
			pcm = append(pcm, gap...)
		}
		mp := readingManifestParagraph{Speaker: p.speaker, Chapter: p.chapter, From: corpusSeconds(len(pcm))}
		var words []string
		for _, u := range p.utterances {
			from := len(pcm)
			pcm = append(pcm, u.pcm...)
			words = append(words, u.words...)
			mp.Utterances = append(mp.Utterances, readingManifestUtterance{
				ID: u.id, File: u.file, SHA256: hex.EncodeToString(u.sum[:]), From: corpusSeconds(from), To: corpusSeconds(len(pcm)),
			})
		}
		mp.To, mp.Words = corpusSeconds(len(pcm)), len(words)
		manifest.Paragraphs = append(manifest.Paragraphs, mp)
		manifest.Words += len(words)
		text.WriteString(strings.Join(words, " "))
		text.WriteByte('\n')
	}
	manifest.Seconds = corpusSeconds(len(pcm))
	err = writeCorpusDir(out, func(dir string) error {
		if err := writeCorpusWAV(filepath.Join(dir, "reading.wav"), pcm); err != nil {
			return err
		}
		if err := writeCorpusFile(filepath.Join(dir, "reading.txt"), func(w *bufio.Writer) error {
			_, err := w.WriteString(text.String())
			return err
		}); err != nil {
			return err
		}
		return writeCorpusJSON(filepath.Join(dir, "manifest.json"), manifest)
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("measure reading-clip: wrote %s: %d paragraphs, speakers %s and %s in turn, %.1f s, %d words (reading.wav, reading.txt, manifest.json)",
		out, len(paragraphs), ids[0], ids[1], manifest.Seconds, manifest.Words), nil
}

// readingChapterName matches a LibriSpeech chapter's transcript, <speaker>-<chapter>.trans.txt.
var readingChapterName = regexp.MustCompile(`^([^-]+)-([^-]+)\.trans\.txt$`)

// readingParagraphs reads up to need paragraphs of speaker id from dir, each the shortest run of
// consecutive utterances of one chapter that holds at least minSamples, in the corpus's order:
// the chapters in order (numerically where their ids are numbers) and each chapter's utterances
// in its transcript's order, which is their ids' order. It reads an utterance's audio only when
// the paragraph under way needs it.
func readingParagraphs(dir, id string, need, minSamples int) ([]readingParagraph, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var chapters []string
	for _, e := range entries {
		if e.IsDir() {
			chapters = append(chapters, e.Name())
		}
	}
	sort.Slice(chapters, func(i, j int) bool { return readingIDLess(chapters[i], chapters[j]) })
	var paragraphs []readingParagraph
	transcripts := 0
	for _, chapter := range chapters {
		if len(paragraphs) == need {
			break
		}
		transcript := filepath.Join(dir, chapter, id+"-"+chapter+".trans.txt")
		lines, err := readReadingTranscript(transcript, id, chapter)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		transcripts++
		current := readingParagraph{speaker: id, chapter: chapter}
		for _, line := range lines {
			if len(paragraphs) == need {
				break
			}
			u, err := readReadingUtterance(filepath.Join(dir, chapter), line)
			if err != nil {
				return nil, err
			}
			current.utterances = append(current.utterances, u)
			if current.samples() >= minSamples {
				paragraphs = append(paragraphs, current)
				current = readingParagraph{speaker: id, chapter: chapter}
			}
		}
	}
	if transcripts == 0 {
		return nil, fmt.Errorf("%s holds no chapter with a transcript %s-<chapter>.trans.txt: give a LibriSpeech speaker's directory, LibriSpeech/<subset>/<speaker>", dir, id)
	}
	return paragraphs, nil
}

// readingLine is one line of a chapter's transcript: the utterance's id and its words.
type readingLine struct {
	id    string
	words []string
}

// readReadingTranscript reads a chapter's transcript: a line "<speaker>-<chapter>-<n> WORDS..."
// for each utterance, in the utterances' order. It refuses a line of another speaker or chapter,
// a line with no words, and an utterance id given twice.
func readReadingTranscript(path, speaker, chapter string) ([]readingLine, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	prefix := speaker + "-" + chapter + "-"
	seen := make(map[string]bool)
	var lines []readingLine
	for n, raw := range strings.Split(string(data), "\n") {
		fields := strings.Fields(raw)
		if len(fields) == 0 {
			continue
		}
		id := fields[0]
		if !strings.HasPrefix(id, prefix) || len(id) == len(prefix) {
			return nil, fmt.Errorf("%s:%d: utterance %q is not of speaker %s, chapter %s", path, n+1, id, speaker, chapter)
		}
		if seen[id] {
			return nil, fmt.Errorf("%s:%d: utterance %s is given twice", path, n+1, id)
		}
		seen[id] = true
		words := readingWords(strings.Join(fields[1:], " "))
		if len(words) == 0 {
			return nil, fmt.Errorf("%s:%d: utterance %s has no words", path, n+1, id)
		}
		lines = append(lines, readingLine{id: id, words: words})
	}
	sort.SliceStable(lines, func(i, j int) bool {
		return readingIDLess(strings.TrimPrefix(lines[i].id, prefix), strings.TrimPrefix(lines[j].id, prefix))
	})
	return lines, nil
}

// readingWord matches a word as measure-echo counts words (accept-voice.sh, mono_py words): a run
// of letters and digits, held together across an apostrophe inside it.
var readingWord = regexp.MustCompile(`[\p{L}\p{N}]+(?:'[\p{L}\p{N}]+)*`)

// readingWords is text's words in lower case, in order.
func readingWords(text string) []string {
	return readingWord.FindAllString(strings.ToLower(strings.ReplaceAll(text, "\u2019", "'")), -1)
}

// readReadingUtterance reads the audio of line's utterance, <id>.wav in dir. An utterance whose
// audio is still the corpus's FLAC is refused with the ffmpeg loop that converts a speaker's
// FLAC files.
func readReadingUtterance(dir string, line readingLine) (readingUtterance, error) {
	path := filepath.Join(dir, line.id+".wav")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		flac := filepath.Join(dir, line.id+".flac")
		if _, ferr := os.Stat(flac); ferr == nil {
			speaker := filepath.Dir(dir)
			return readingUtterance{}, fmt.Errorf("%s has no WAV beside it: the builder reads 16 kHz mono 16-bit WAV, so convert the speaker's FLAC files first: for f in %s/*/*.flac; do ffmpeg -nostdin -loglevel error -i \"$f\" -ar 16000 -ac 1 -sample_fmt s16 \"${f%%.flac}.wav\"; done",
				flac, shellWord(speaker))
		}
		return readingUtterance{}, fmt.Errorf("utterance %s of %s has no audio %s", line.id, dir, path)
	}
	pcm, source, err := readCorpusSource(path)
	if err != nil {
		return readingUtterance{}, err
	}
	if len(pcm) == 0 {
		return readingUtterance{}, fmt.Errorf("%s holds no audio", path)
	}
	return readingUtterance{id: line.id, file: path, words: line.words, pcm: pcm, sum: source.sum}, nil
}

// readingIDLess orders two ids numerically when both are whole numbers (LibriSpeech's chapter and
// utterance numbers), else as text.
func readingIDLess(a, b string) bool {
	na, errA := strconv.ParseUint(a, 10, 64)
	nb, errB := strconv.ParseUint(b, 10, 64)
	if errA == nil && errB == nil && na != nb {
		return na < nb
	}
	return a < b
}
