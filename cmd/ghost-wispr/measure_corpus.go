package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// corpusUsageLines are the corpus builder's command lines, which the measure command's usage
// lists too.
const corpusUsageLines = `ghost-wispr measure corpus -mode listener -out DIR [-min-hours 10] SPEECH_DIR...
       ghost-wispr measure corpus -mode transcript -background DIR -clips DIR -out DIR [-calls 200] [-min-hours 10]`

const corpusUsage = "usage: " + corpusUsageLines

// corpusCallSilence is the silence before and after each call of a transcript corpus, in samples:
// 1 s, a pause that sets the call apart from the background's speech around it.
const corpusCallSilence = local.SampleRate

// corpusFileSamples is the most audio one WAV of a transcript corpus holds: 10 minutes, so that
// the measurement, which reads each WAV whole, never holds more than that of it at once.
var corpusFileSamples = 10 * 60 * local.SampleRate

// runMeasureCorpus builds the corpus of one of the two wake measurements from speech that a
// person supplies. It never chooses or synthesizes speech, and reads nothing of the room or the
// recorder:
//
//	ghost-wispr measure corpus -mode listener -out DIR [-min-hours 10] SPEECH_DIR...
//	ghost-wispr measure corpus -mode transcript -background DIR -clips DIR -out DIR [-calls 200] [-min-hours 10]
//
// listener lays out speech with no start phrase for measure wake -mode listener -audio DIR: each
// directory of WAV files under the SPEECH_DIRs becomes one stream directory of DIR, its files in
// their sorted order, which the measurement streams as one continuous stream (streams). It
// refuses fewer than -min-hours of speech.
//
// transcript makes measure wake -mode transcript's -audio DIR and -calls DIR/calls.json. The WAVs
// under -background, at least -min-hours, are one timeline in sorted path order; -calls clips of
// -clips, each WAV one staged call (a wake phrase, a spoken key and a description), go into it
// between its sentences, each between corpusCallSilence of silence before and after it: the k'th
// of N calls where the k'th of N+1 even shares of the background ends, or, when a sentence holds
// that point, at that sentence's nearer end (corpusCallPoint). A call inside a sentence of
// another speaker is no call a person makes, and Deepgram joins the two into one result (the office
// Pi's run of 2026-12-08). The builder cannot hear words, so each background WAV NAME.wav needs
// NAME.sentences.json beside it, the spans of its sentences (readCorpusSentences), from the words
// a transcript of it holds. -calls is at least transcriptMinimumCalls, the fewest the measurement
// reads (readExpectedCalls). The result is DIR's WAVs, a timeline in their sorted path order
// (transcriptAudioFiles), and calls.json gives the span of each call's clip in seconds from that
// timeline's start. The measurement's position-off control needs sentences in the background that
// start with "Whisper"; whoever chooses the background must see to that too.
//
// Every input is a WAV of 16 kHz mono 16-bit PCM, as local.ReadWAV reads it; the builder refuses
// any other, naming it and the ffmpeg command that converts it. It checks every input before it
// writes anything, then writes the corpus with its manifest.json into a new directory beside DIR,
// which it renames to DIR once the corpus is whole, so a refusal or a failure leaves no DIR. DIR
// must not exist or lie in an input, and the builder only reads its inputs. It refuses an input
// whose bytes changed between its check and its write (rereadCorpusSource); a clip that no call
// holds which changed before the corpus is in place, since it chose the calls' clips from all of
// them; and a directory that appeared at DIR during the build, which it leaves as it was
// (writeCorpusDir).
func runMeasureCorpus(args []string, stdout, stderr io.Writer) int {
	var o corpusOptions
	flags := corpusFlags(&o, stderr)
	if err := flags.Parse(args); err != nil {
		return 2
	}
	o.speech = flags.Args()
	if err := o.check(flags); err != nil {
		_, _ = fmt.Fprintf(stderr, "measure corpus: %v\n%s\n", err, corpusUsage)
		return 2
	}
	build := buildListenerCorpus
	if o.mode == "transcript" {
		build = buildTranscriptCorpus
	}
	summary, err := build(&o)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure corpus: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, summary)
	return 0
}

// corpusOptions are the corpus builder's flags, and the listener corpus's SPEECH_DIRs.
type corpusOptions struct {
	mode, out, background, clips string
	minHours                     float64
	calls                        int
	speech                       []string
}

func corpusFlags(o *corpusOptions, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet("measure corpus", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.mode, "mode", "", "the corpus to build: listener or transcript")
	flags.StringVar(&o.out, "out", "", "the directory to create for the corpus; it must not exist")
	flags.Float64Var(&o.minHours, "min-hours", 10, "the least speech to build from: the SPEECH_DIRs' (listener) or -background's (transcript)")
	flags.StringVar(&o.background, "background", "", `transcript: directory of background speech WAVs, one timeline in sorted path order, with sentences that start with "Whisper"; each NAME.wav with NAME.sentences.json, a JSON array of its sentences' spans [from, to] in seconds from that WAV's start ([] for none); a call goes at its even point, or at the nearer end of the sentence holding it: its start when both are as near, or when the sentence ends the background`)
	flags.StringVar(&o.clips, "clips", "", "transcript: directory of call clips, each WAV one staged call: a wake phrase, a spoken key and a description")
	flags.IntVar(&o.calls, "calls", transcriptMinimumCalls, fmt.Sprintf("transcript: the calls to insert, each a clip of -clips of its own; at least %d, the fewest measure wake -mode transcript reads", transcriptMinimumCalls))
	return flags
}

// check refuses a command line the builder cannot build from, before anything is read.
func (o *corpusOptions) check(flags *flag.FlagSet) error {
	switch {
	case o.mode != "listener" && o.mode != "transcript":
		return fmt.Errorf("-mode %q: give listener or transcript", o.mode)
	case o.out == "":
		return errors.New("give -out DIR, the directory to create for the corpus")
	case o.minHours < 0 || math.IsNaN(o.minHours):
		return fmt.Errorf("-min-hours %g: give 0 or more", o.minHours)
	}
	if o.mode == "listener" {
		set := map[string]bool{}
		flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
		for _, name := range []string{"background", "clips", "calls"} {
			if set[name] {
				return fmt.Errorf("-mode listener takes no -%s", name)
			}
		}
		if len(o.speech) == 0 {
			return errors.New("-mode listener: give at least one SPEECH_DIR")
		}
		return nil
	}
	switch {
	case len(o.speech) > 0:
		return fmt.Errorf("-mode transcript takes no SPEECH_DIR (%s): give -background and -clips", o.speech[0])
	case o.background == "" || o.clips == "":
		return errors.New("-mode transcript: give -background DIR and -clips DIR")
	case o.calls < transcriptMinimumCalls:
		return fmt.Errorf("-calls %d: give %d or more, the fewest staged calls measure wake -mode transcript reads", o.calls, transcriptMinimumCalls)
	}
	return nil
}

// corpusSource is one input WAV as the build checked it: its samples and the SHA-256 of its bytes.
type corpusSource struct {
	path    string
	samples int
	sum     [sha256.Size]byte
}

// corpusStream is one stream of a listener corpus: a directory of the inputs, and its WAVs in
// sorted order.
type corpusStream struct {
	source string
	files  []corpusSource
}

// listenerManifest is a listener corpus's manifest.json.
type listenerManifest struct {
	Mode    string                   `json:"mode"`
	Hours   float64                  `json:"hours"`
	Streams []listenerManifestStream `json:"streams"`
}

// listenerManifestStream is one stream directory of a listener corpus: Dir, under the corpus,
// holds the WAVs of Source, a directory of the inputs, in their sorted order.
type listenerManifestStream struct {
	Dir    string                 `json:"dir"`
	Source string                 `json:"source"`
	Hours  float64                `json:"hours"`
	Files  []listenerManifestFile `json:"files"`
}

// listenerManifestFile is one WAV of a listener corpus, File under the corpus, which holds the
// samples of the input Source.
type listenerManifestFile struct {
	File    string `json:"file"`
	Source  string `json:"source"`
	Samples int    `json:"samples"`
}

// buildListenerCorpus builds the listener corpus o asks for and returns what it built.
func buildListenerCorpus(o *corpusOptions) (string, error) {
	out, inputs, err := corpusPaths(o.out, o.speech)
	if err != nil {
		return "", err
	}
	var all []corpusStream
	total, files := 0, 0
	for i, input := range inputs {
		groups, err := streams(input)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", o.speech[i], err)
		}
		if len(groups) == 0 {
			return "", fmt.Errorf("%s holds no WAV file", o.speech[i])
		}
		for _, group := range groups {
			stream := corpusStream{source: filepath.Dir(group[0])}
			for _, file := range group {
				pcm, source, err := readCorpusSource(file)
				if err != nil {
					return "", err
				}
				stream.files = append(stream.files, source)
				total += len(pcm)
			}
			files += len(group)
			all = append(all, stream)
		}
	}
	hours := float64(total) / local.SampleRate / 3600
	if hours < o.minHours {
		return "", fmt.Errorf("the SPEECH_DIRs hold %.3f h of speech, fewer than -min-hours %g", hours, o.minHours)
	}

	err = writeCorpusDir(out, func(dir string) error {
		manifest := listenerManifest{Mode: "listener", Hours: hours}
		for i, stream := range all {
			name := numbered(i, len(all))
			if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
				return err
			}
			entry := listenerManifestStream{Dir: name, Source: stream.source}
			samples := 0
			for j, source := range stream.files {
				pcm, err := rereadCorpusSource(source)
				if err != nil {
					return err
				}
				file := filepath.Join(name, numbered(j, len(stream.files))+".wav")
				if err := writeCorpusWAV(filepath.Join(dir, file), pcm); err != nil {
					return err
				}
				entry.Files = append(entry.Files, listenerManifestFile{File: file, Source: source.path, Samples: source.samples})
				samples += source.samples
			}
			entry.Hours = float64(samples) / local.SampleRate / 3600
			manifest.Streams = append(manifest.Streams, entry)
		}
		return writeCorpusJSON(filepath.Join(dir, "manifest.json"), manifest)
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("listener corpus %s: %d streams, %d files, %.3f h of speech; manifest %s",
		o.out, len(all), files, hours, filepath.Join(o.out, "manifest.json")), nil
}

// transcriptCall is one call of a transcript corpus: its clip, the background sample before which
// it goes (at) and the corpus sample where its clip starts (from).
type transcriptCall struct {
	clip     corpusSource
	at, from int
}

// transcriptManifest is a transcript corpus's manifest.json.
type transcriptManifest struct {
	Mode            string                   `json:"mode"`
	Hours           float64                  `json:"hours"`
	BackgroundHours float64                  `json:"background_hours"`
	SilenceSeconds  float64                  `json:"silence_seconds"`
	Background      []transcriptManifestFile `json:"background"`
	Files           []transcriptManifestFile `json:"files"`
	Calls           []transcriptManifestCall `json:"calls"`
}

// transcriptManifestFile is one WAV of a transcript corpus (File, under the corpus) or of its
// background (Source), the second of the timeline at which it starts and its samples.
type transcriptManifestFile struct {
	File    string  `json:"file,omitempty"`
	Source  string  `json:"source,omitempty"`
	From    float64 `json:"from"`
	Samples int     `json:"samples"`
}

// transcriptManifestCall is one call of a transcript corpus: the clip it holds, its span in the
// corpus's timeline as calls.json gives it, and the background file and second of that file before
// which it went.
type transcriptManifestCall struct {
	Clip       string  `json:"clip"`
	From       float64 `json:"from"`
	To         float64 `json:"to"`
	InsertedIn string  `json:"inserted_in"`
	InsertedAt float64 `json:"inserted_at"`
}

// buildTranscriptCorpus builds the transcript corpus o asks for and returns what it built.
func buildTranscriptCorpus(o *corpusOptions) (string, error) {
	out, inputs, err := corpusPaths(o.out, []string{o.background, o.clips})
	if err != nil {
		return "", err
	}
	backgroundFiles, err := transcriptAudioFiles(inputs[0])
	if err != nil {
		return "", fmt.Errorf("-background: %w", err)
	}
	clipFiles, err := transcriptAudioFiles(inputs[1])
	if err != nil {
		return "", fmt.Errorf("-clips: %w", err)
	}
	if len(clipFiles) < o.calls {
		return "", fmt.Errorf("-clips %s holds %d clips, fewer than -calls %d: each call is a clip of its own", o.clips, len(clipFiles), o.calls)
	}

	// The k'th call holds the clip k*C/N of the C clips, so N calls draw on the whole directory.
	// The build reads each call's clip again to insert it, and checks the others again before the
	// corpus is in place (unused): it chose the calls' clips from all of them.
	calls := make([]transcriptCall, o.calls)
	var unused []corpusSource
	next := 0
	for i, file := range clipFiles {
		_, source, err := readCorpusSource(file)
		if err != nil {
			return "", err
		}
		if source.samples == 0 {
			return "", fmt.Errorf("the clip %s holds no audio", file)
		}
		if next < len(calls) && i == next*len(clipFiles)/len(calls) {
			calls[next].clip = source
			next++
		} else {
			unused = append(unused, source)
		}
	}
	background := make([]corpusSource, len(backgroundFiles))
	total := 0
	for i, file := range backgroundFiles {
		pcm, source, err := readCorpusSource(file)
		if err != nil {
			return "", err
		}
		background[i] = source
		total += len(pcm)
	}
	backgroundHours := float64(total) / local.SampleRate / 3600
	switch {
	case total == 0:
		return "", fmt.Errorf("-background %s holds no speech", o.background)
	case backgroundHours < o.minHours:
		return "", fmt.Errorf("-background %s holds %.3f h of speech, fewer than -min-hours %g", o.background, backgroundHours, o.minHours)
	}
	sentences, sentenceFiles, err := readCorpusSentences(backgroundFiles, background)
	if err != nil {
		return "", err
	}

	// The k'th of N calls goes where the k'th of N+1 even shares of the background ends, B the
	// background's samples, out of any sentence there (corpusCallPoint): each is before the end.
	// Calls whose even points coincide, in a background shorter than the calls, go there together,
	// as before sentences; a sentence that brings two calls together is refused.
	expected := make([]expectedCall, len(calls))
	inserted, previous := 0, -1 // previous: the last call's even point
	for k := range calls {
		call := &calls[k]
		point := (k + 1) * total / (len(calls) + 1)
		call.at = corpusCallPoint(sentences, point, total)
		switch {
		case k > 0 && call.at == calls[k-1].at && point != previous:
			return "", fmt.Errorf("calls %d and %d both go before background sample %d, the end of one sentence that holds both their points: give more background, or fewer calls", k-1, k, call.at)
		case k > 0 && call.at < calls[k-1].at:
			return "", fmt.Errorf("call %d goes before background sample %d, before call %d at %d: one sentence holds both their points; give more background, or fewer calls", k, call.at, k-1, calls[k-1].at)
		}
		previous = point
		call.from = call.at + inserted + corpusCallSilence
		inserted += 2*corpusCallSilence + call.clip.samples
		expected[k] = expectedCall{From: corpusSeconds(call.from), To: corpusSeconds(call.from + call.clip.samples)}
	}
	length := total + inserted

	var files int
	err = writeCorpusDir(out, func(dir string) error {
		manifest := transcriptManifest{
			Mode:            "transcript",
			Hours:           float64(length) / local.SampleRate / 3600,
			BackgroundHours: backgroundHours,
			SilenceSeconds:  corpusSeconds(corpusCallSilence),
		}
		w := &timelineWriter{dir: dir, length: length, per: corpusFileSamples}
		err := writeTranscriptTimeline(w, background, calls, &manifest)
		if closeErr := w.close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		manifest.Files, files = w.files, len(w.files)
		if err := writeCorpusJSON(filepath.Join(dir, "calls.json"), expected); err != nil {
			return err
		}
		if err := writeCorpusJSON(filepath.Join(dir, "manifest.json"), manifest); err != nil {
			return err
		}
		for _, clip := range unused {
			if _, err := rereadCorpusSource(clip); err != nil {
				return err
			}
		}
		for _, file := range sentenceFiles {
			if err := rereadCorpusBytes(file); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("transcript corpus %s: %d calls in %.3f h of background, %.3f h in %d WAV files; calls %s, manifest %s",
		o.out, len(calls), backgroundHours, float64(length)/local.SampleRate/3600, files,
		filepath.Join(o.out, "calls.json"), filepath.Join(o.out, "manifest.json")), nil
}

// writeTranscriptTimeline writes the background to w with each call's clip, read again
// (rereadCorpusSource), inserted before its background sample, between silences, and records the
// background and the calls in manifest. A background file starts in the timeline where its first
// sample is, after any call that goes before it.
func writeTranscriptTimeline(w *timelineWriter, background []corpusSource, calls []transcriptCall, manifest *transcriptManifest) error {
	silence := make([]int16, corpusCallSilence)
	k, start := 0, 0 // the next call to insert, and the background sample that starts the file
	for _, source := range background {
		pcm, err := rereadCorpusSource(source)
		if err != nil {
			return err
		}
		entry := len(manifest.Background)
		manifest.Background = append(manifest.Background, transcriptManifestFile{Source: source.path, Samples: source.samples})
		done := 0
		for ; k < len(calls) && calls[k].at < start+len(pcm); k++ {
			call := &calls[k]
			clip, err := rereadCorpusSource(call.clip)
			if err != nil {
				return err
			}
			cut := call.at - start
			if done == 0 && cut > 0 { // the file's first sample goes out now, before this call
				manifest.Background[entry].From = corpusSeconds(w.written)
			}
			if err := w.write(pcm[done:cut], silence, clip, silence); err != nil {
				return err
			}
			done = cut
			manifest.Calls = append(manifest.Calls, transcriptManifestCall{
				Clip:       call.clip.path,
				From:       corpusSeconds(call.from),
				To:         corpusSeconds(call.from + call.clip.samples),
				InsertedIn: source.path,
				InsertedAt: corpusSeconds(cut),
			})
		}
		if done == 0 { // the file's first sample has not gone out: no call went after it
			manifest.Background[entry].From = corpusSeconds(w.written)
		}
		if err := w.write(pcm[done:]); err != nil {
			return err
		}
		start += len(pcm)
	}
	if k != len(calls) {
		return fmt.Errorf("inserted %d of %d calls", k, len(calls))
	}
	return nil
}

// corpusSentencesPath is the sentences file of the background WAV wav: NAME.sentences.json beside
// NAME.wav.
func corpusSentencesPath(wav string) string {
	return strings.TrimSuffix(wav, filepath.Ext(wav)) + ".sentences.json"
}

// readCorpusSentences reads the sentences file of each of files, the background WAVs as background
// holds them (corpusSentencesPath): a JSON array of the spans [from, to] of the WAV's sentences,
// each two numbers, in seconds from its start, from the first word's start to the last word's end,
// "[]" for a WAV with none. It refuses a WAV without one, a file of anything else, and a sentence
// that ends before it starts, starts before its WAV or ends past it, by its times exactly as
// written (decodeCorpusSentences). It returns the sentences in samples of the background as one
// timeline, each from the last sample at or before its start to the first at or after its end
// (corpusDecimal.samples), sorted, those that overlap joined into one; and the files as it read
// them, which the build reads again before it puts the corpus in place (rereadCorpusBytes).
func readCorpusSentences(files []string, background []corpusSource) ([][2]int, []corpusSource, error) {
	var spans [][2]int
	var read []corpusSource
	start := 0
	for i, file := range files {
		path := corpusSentencesPath(file)
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, fmt.Errorf("the background %s has no sentences file %s: calls go only between the background's sentences, and the builder cannot hear words; give the spans of the WAV's sentences there, as [[from, to], ...] in seconds", file, path)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read sentences: %w", err)
		}
		read = append(read, corpusSource{path: path, sum: sha256.Sum256(data)})
		raw, err := decodeCorpusSentences(data)
		if err != nil {
			return nil, nil, fmt.Errorf("read sentences %s: give a JSON array of spans [from, to], two numbers each, in seconds: %w", path, err)
		}
		samples := background[i].samples
		duration := corpusDecimal{coef: big.NewInt(int64(samples) * 625), exp: big.NewInt(-7)} // samples/16000 s
		for _, s := range raw {
			switch {
			case s.to.cmp(s.from) < 0:
				return nil, nil, fmt.Errorf("sentences %s: the sentence from %s s to %s s ends before it starts", path, s.fromText, s.toText)
			case s.from.sign() < 0:
				return nil, nil, fmt.Errorf("sentences %s: the sentence from %s s to %s s starts before its file", path, s.fromText, s.toText)
			case s.to.cmp(duration) > 0:
				return nil, nil, fmt.Errorf("sentences %s: the sentence from %s s to %s s reaches past its end at %g s", path, s.fromText, s.toText, corpusSeconds(samples))
			}
			from, _ := s.from.samples()
			to, rest := s.to.samples()
			if rest {
				to++
			}
			spans = append(spans, [2]int{start + from, start + to})
		}
		start += samples
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
	joined := spans[:0]
	for _, s := range spans {
		if n := len(joined); n > 0 && s[0] < joined[n-1][1] {
			joined[n-1][1] = max(joined[n-1][1], s[1])
			continue
		}
		joined = append(joined, s)
	}
	return joined, read, nil
}

// corpusSentence is one span of a sentences file: its times exactly as written, and as text.
type corpusSentence struct {
	from, to         corpusDecimal
	fromText, toText string
}

// decodeCorpusSentences decodes a sentences file: a JSON array of spans, each an array of two
// numbers, kept exactly as written (corpusDecimal): a float64 would round 0.0062500000000000001 s
// to 0.00625 s, a sample's own time, and the sentence would no longer hold that sample. It refuses
// anything else, null included, which Go would decode as no sentences or as 0.
func decodeCorpusSentences(data []byte) ([]corpusSentence, error) {
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	var raw any
	if err := decoder.Decode(&raw); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("more follows the array")
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s is no array", strings.TrimSpace(string(data)))
	}
	spans := make([]corpusSentence, 0, len(list))
	for _, item := range list {
		span, ok := item.([]any)
		if !ok || len(span) != 2 {
			return nil, fmt.Errorf("%v is no span [from, to]", item)
		}
		fromText, okFrom := span[0].(json.Number)
		toText, okTo := span[1].(json.Number)
		if !okFrom || !okTo {
			return nil, fmt.Errorf("%v is no span [from, to] of two numbers", item)
		}
		from, errFrom := parseCorpusDecimal(fromText.String())
		to, errTo := parseCorpusDecimal(toText.String())
		if err := errors.Join(errFrom, errTo); err != nil {
			return nil, fmt.Errorf("%v is no span [from, to] of two numbers: %w", item, err)
		}
		spans = append(spans, corpusSentence{from: from, to: to, fromText: fromText.String(), toText: toText.String()})
	}
	return spans, nil
}

// corpusDecimal is a JSON number exactly: (-1 if neg) × coef × 10^exp, coef at or above 0. Its
// exponent can be any integer, as JSON allows, where big.Rat refuses one past about a million.
type corpusDecimal struct {
	neg       bool
	coef, exp *big.Int
}

// parseCorpusDecimal parses a number as JSON writes it: an optional minus, digits with an optional
// fraction, and an optional exponent.
func parseCorpusDecimal(text string) (corpusDecimal, error) {
	d := corpusDecimal{coef: new(big.Int), exp: new(big.Int)}
	s := text
	if strings.HasPrefix(s, "-") {
		d.neg, s = true, s[1:]
	}
	mantissa, exponent, hasExponent := strings.Cut(strings.ToLower(s), "e")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	if _, ok := d.coef.SetString(whole+fraction, 10); !ok || whole == "" || strings.ContainsAny(whole+fraction, "+-") {
		return corpusDecimal{}, fmt.Errorf("%s is no number", text)
	}
	if hasExponent {
		if _, ok := d.exp.SetString(exponent, 10); !ok {
			return corpusDecimal{}, fmt.Errorf("%s is no number", text)
		}
	}
	d.exp.Sub(d.exp, big.NewInt(int64(len(fraction))))
	return d, nil
}

// sign is -1, 0 or 1 as d is below, at or above 0.
func (d corpusDecimal) sign() int {
	switch {
	case d.coef.Sign() == 0:
		return 0
	case d.neg:
		return -1
	}
	return 1
}

// magnitude is the number of digits of coef plus exp: a nonzero d's size lies at or above
// 10^(magnitude-1) and below 10^magnitude.
func (d corpusDecimal) magnitude() *big.Int {
	return new(big.Int).Add(d.exp, big.NewInt(int64(len(d.coef.String()))))
}

// cmp is -1, 0 or 1 as d is below, at or above e, exactly.
func (d corpusDecimal) cmp(e corpusDecimal) int {
	if sd, se := d.sign(), e.sign(); sd != se || sd == 0 {
		return cmpInts(sd, se)
	}
	sign := d.sign()
	if c := d.magnitude().Cmp(e.magnitude()); c != 0 {
		return c * sign
	}
	// The same magnitude: the exponents differ by no more than the digits do, a few at most.
	a, b := new(big.Int).Set(d.coef), new(big.Int).Set(e.coef)
	shift := new(big.Int).Sub(d.exp, e.exp)
	ten := big.NewInt(10)
	if shift.Sign() >= 0 {
		a.Mul(a, new(big.Int).Exp(ten, shift, nil))
	} else {
		b.Mul(b, new(big.Int).Exp(ten, new(big.Int).Neg(shift), nil))
	}
	return a.Cmp(b) * sign
}

// samples is the last sample at or before d seconds, d at or above 0 and no later than a WAV's
// end, and whether d lies past it, so that the first sample at or after d is one more.
func (d corpusDecimal) samples() (int, bool) {
	y := new(big.Int).Mul(d.coef, big.NewInt(local.SampleRate)) // d × 16000 is y × 10^exp
	if y.Sign() == 0 {
		return 0, false
	}
	if d.exp.Sign() >= 0 { // d is within a WAV's length, so exp is small
		return int(new(big.Int).Mul(y, new(big.Int).Exp(big.NewInt(10), d.exp, nil)).Int64()), false
	}
	shift := new(big.Int).Neg(d.exp)
	if shift.Cmp(big.NewInt(int64(len(y.String())))) > 0 { // y × 10^exp is below 1
		return 0, true
	}
	q, r := new(big.Int).DivMod(y, new(big.Int).Exp(big.NewInt(10), shift, nil), new(big.Int))
	return int(q.Int64()), r.Sign() != 0
}

// cmpInts is -1, 0 or 1 as a is below, at or above b.
func cmpInts(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// corpusCallPoint is the background sample before which a call whose even share of the
// background ends at point goes: point itself, unless a sentence of sentences (sorted, none
// overlapping) holds it, from its first sample to its last; then that sentence's nearer end, its
// start on a tie and when its end is the background's (total), which no call goes before.
func corpusCallPoint(sentences [][2]int, point, total int) int {
	i := sort.Search(len(sentences), func(i int) bool { return sentences[i][1] > point })
	if i == len(sentences) || sentences[i][0] >= point {
		return point
	}
	from, to := sentences[i][0], sentences[i][1]
	if to >= total || point-from <= to-point {
		return from
	}
	return to
}

// timelineWriter writes one timeline of length samples as WAVs in dir, named so that their sorted
// path order is the timeline's: each holds per samples, and the last what is left.
type timelineWriter struct {
	dir                  string
	length, per, written int
	end                  int // the timeline's sample at which the open file ends
	file                 *os.File
	buf                  *bufio.Writer
	files                []transcriptManifestFile
}

// write adds each of parts, in turn, to the timeline.
func (w *timelineWriter) write(parts ...[]int16) error {
	for _, pcm := range parts {
		for len(pcm) > 0 {
			if w.file == nil {
				if err := w.open(); err != nil {
					return err
				}
			}
			n := min(len(pcm), w.end-w.written)
			if err := writeSamples(w.buf, pcm[:n]); err != nil {
				return err
			}
			w.written += n
			pcm = pcm[n:]
			if w.written == w.end {
				err := finishCorpusFile(w.file, w.buf)
				w.file, w.buf = nil, nil
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// open starts the timeline's next file.
func (w *timelineWriter) open() error {
	if w.written >= w.length {
		return fmt.Errorf("the timeline is longer than its %d samples", w.length)
	}
	samples := min(w.per, w.length-w.written)
	name := numbered(len(w.files), (w.length+w.per-1)/w.per) + ".wav"
	f, buf, err := createCorpusFile(filepath.Join(w.dir, name))
	if err != nil {
		return err
	}
	w.file, w.buf, w.end = f, buf, w.written+samples
	w.files = append(w.files, transcriptManifestFile{File: name, From: corpusSeconds(w.written), Samples: samples})
	_, err = buf.Write(pcmWAVHeader(samples, local.SampleRate))
	return err
}

// close ends the timeline: it closes a file left open, and fails unless the timeline holds the
// samples it was made for.
func (w *timelineWriter) close() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file, w.buf = nil, nil
	}
	if w.written != w.length {
		return fmt.Errorf("wrote %d samples of a timeline of %d", w.written, w.length)
	}
	return nil
}

// corpusPaths resolves out and the inputs before anything is read. It refuses an out that exists
// or whose directory does not, an out that lies in an input, an input that is not a directory, and
// two inputs of which one lies in the other, after symbolic links. It returns out absolute, and
// each input with its symbolic links followed, as the build reads it and the manifest names it: a
// directory walk does not follow a symbolic link given as its root.
func corpusPaths(out string, inputs []string) (string, []string, error) {
	absOut, err := filepath.Abs(out)
	if err != nil {
		return "", nil, err
	}
	if _, err := os.Lstat(absOut); err == nil {
		return "", nil, fmt.Errorf("-out %s exists: give a directory that does not", out)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absOut))
	if err != nil {
		return "", nil, fmt.Errorf("-out %s: %w", out, err)
	}
	realOut := filepath.Join(parent, filepath.Base(absOut))
	absInputs, realInputs := make([]string, len(inputs)), make([]string, len(inputs))
	for i, input := range inputs {
		if absInputs[i], err = filepath.Abs(input); err != nil {
			return "", nil, err
		}
		info, err := os.Stat(absInputs[i])
		if err != nil {
			return "", nil, err
		}
		if !info.IsDir() {
			return "", nil, fmt.Errorf("%s is not a directory", input)
		}
		if realInputs[i], err = filepath.EvalSymlinks(absInputs[i]); err != nil {
			return "", nil, err
		}
		if pathWithin(realInputs[i], realOut) {
			return "", nil, fmt.Errorf("-out %s lies in the input %s: put the corpus outside its inputs", out, input)
		}
		for j := range i {
			if pathWithin(realInputs[j], realInputs[i]) || pathWithin(realInputs[i], realInputs[j]) {
				return "", nil, fmt.Errorf("the inputs %s and %s overlap: neither may lie in the other", inputs[j], input)
			}
		}
	}
	return absOut, realInputs, nil
}

// pathWithin says whether path is dir or lies under it; both are clean and absolute.
func pathWithin(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// readCorpusSource reads the input path whole and decodes it as the measurements decode audio
// (local.DecodeWAV, which local.ReadWAV runs): it returns its samples, and the input with their
// count and the SHA-256 of its bytes. It refuses a file that is not 16 kHz mono 16-bit PCM WAV
// with the ffmpeg command that converts it; a file it cannot read keeps the read's own error.
func readCorpusSource(path string) ([]int16, corpusSource, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, corpusSource{}, err
	}
	pcm, err := local.DecodeWAV(data)
	if err != nil {
		return nil, corpusSource{}, fmt.Errorf("%s: %w; the measurements read 16 kHz mono 16-bit PCM WAV, so convert it: ffmpeg -i %s -ar 16000 -ac 1 -sample_fmt s16 OUT.wav",
			path, err, shellWord(path))
	}
	return pcm, corpusSource{path: path, samples: len(pcm), sum: sha256.Sum256(data)}, nil
}

// rereadCorpusSource reads source again to write it, and refuses it unless its bytes are still
// the ones the build checked, by their SHA-256: another process may change an input between the
// build's check and its write.
func rereadCorpusSource(source corpusSource) ([]int16, error) {
	pcm, now, err := readCorpusSource(source.path)
	if err == nil && now.sum != source.sum {
		err = fmt.Errorf("%s changed while the corpus was built, after its check: build the corpus again", source.path)
	}
	return pcm, err
}

// rereadCorpusBytes reads a file the build checked, such as a sentences file, again, and refuses
// it unless its bytes are still the ones the build checked, by their SHA-256.
func rereadCorpusBytes(source corpusSource) error {
	data, err := os.ReadFile(source.path)
	if err != nil {
		return fmt.Errorf("read %s again: %w", source.path, err)
	}
	if sha256.Sum256(data) != source.sum {
		return fmt.Errorf("%s changed while the corpus was built, after its check: build the corpus again", source.path)
	}
	return nil
}

// shellUnsafe matches a character that a POSIX shell reads as more than itself.
var shellUnsafe = regexp.MustCompile(`[^\w@%+=:,./-]`)

// shellWord is s as one shell word: s itself when a shell reads it as it is, else s single-quoted.
func shellWord(s string) string {
	if s != "" && !shellUnsafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// corpusChecked, when set, runs once a build has checked every input and before it writes
// anything. No command sets it; a test sets it to change an input or -out there, as another
// process could between the build's check and its write.
var corpusChecked func()

// corpusSync syncs a file or directory of a corpus to the disk; a test replaces it to fail.
var corpusSync = (*os.File).Sync

// writeCorpusDir makes out with what write puts in the directory it is given. write fills a new
// directory beside out, out.partial-*, which is renamed to out once write succeeds, so a run that
// fails leaves no out; a run that is killed can leave the partial directory. The rename never
// replaces anything (renameNoReplace): a directory that appeared at out after the build found out
// absent stays as it is, and the build fails. out's directory is opened before anything is
// written, to sync the rename to the disk at the end: a directory the build cannot open fails it
// before the corpus is in place, and a sync that fails removes the corpus it put there.
func writeCorpusDir(out string, write func(dir string) error) error {
	parent, err := os.Open(filepath.Dir(out))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if corpusChecked != nil {
		corpusChecked()
	}
	dir, err := os.MkdirTemp(filepath.Dir(out), filepath.Base(out)+".partial-")
	if err != nil {
		return err
	}
	err = write(dir)
	if err == nil {
		err = os.Chmod(dir, 0o755)
	}
	if err == nil {
		err = syncDir(dir, corpusSync)
	}
	if err == nil {
		err = renameNoReplace(dir, out)
		if errors.Is(err, fs.ErrExist) {
			err = fmt.Errorf("-out %s appeared while the corpus was built, and was left as it was: build the corpus again into a directory that does not exist", out)
		} else if err != nil {
			err = &os.LinkError{Op: "rename", Old: dir, New: out, Err: err}
		}
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	if err := corpusSync(parent); err != nil {
		_ = os.RemoveAll(out)
		return fmt.Errorf("sync %s: %w; the corpus is removed: build it again", filepath.Dir(out), err)
	}
	return nil
}

// createCorpusFile creates path, which must not exist, for a buffered write.
func createCorpusFile(path string) (*os.File, *bufio.Writer, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, nil, err
	}
	return f, bufio.NewWriterSize(f, 1<<16), nil
}

// finishCorpusFile flushes buf to f, syncs f to the disk and closes it, so the rename that puts
// the corpus in place never reaches the disk before the corpus's data.
func finishCorpusFile(f *os.File, buf *bufio.Writer) error {
	err := buf.Flush()
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// writeCorpusFile writes path, which must not exist, whole with write.
func writeCorpusFile(path string, write func(*bufio.Writer) error) error {
	f, buf, err := createCorpusFile(path)
	if err != nil {
		return err
	}
	err = write(buf)
	if finishErr := finishCorpusFile(f, buf); err == nil {
		err = finishErr
	}
	return err
}

// writeCorpusJSON writes v to path as indented JSON.
func writeCorpusJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeCorpusFile(path, func(buf *bufio.Writer) error {
		_, err := buf.Write(append(data, '\n'))
		return err
	})
}

// writeCorpusWAV writes pcm to path as a WAV of the measurements' format.
func writeCorpusWAV(path string, pcm []int16) error {
	return writeCorpusFile(path, func(buf *bufio.Writer) error {
		if _, err := buf.Write(pcmWAVHeader(len(pcm), local.SampleRate)); err != nil {
			return err
		}
		return writeSamples(buf, pcm)
	})
}

// pcmWAVHeader is the header of a WAV of samples samples of mono 16-bit PCM at rate, the format
// local.ReadWAV reads at 16 kHz: the RIFF chunk, then the fmt chunk (16 bytes: PCM, one channel,
// the sample rate, the bytes a second, 2 bytes a sample, 16 bits a sample), then the data chunk's
// header.
func pcmWAVHeader(samples, rate int) []byte {
	le := binary.LittleEndian
	header := make([]byte, 0, 44)
	header = append(header, "RIFF"...)
	header = le.AppendUint32(header, uint32(36+2*samples))
	header = append(header, "WAVEfmt "...)
	header = le.AppendUint32(header, 16)
	header = le.AppendUint16(header, 1)
	header = le.AppendUint16(header, 1)
	header = le.AppendUint32(header, uint32(rate))
	header = le.AppendUint32(header, uint32(2*rate))
	header = le.AppendUint16(header, 2)
	header = le.AppendUint16(header, 16)
	header = append(header, "data"...)
	return le.AppendUint32(header, uint32(2*samples))
}

// writeSamples writes pcm to w as little-endian 16-bit samples.
func writeSamples(w io.Writer, pcm []int16) error {
	var chunk [4096]byte
	for len(pcm) > 0 {
		n := min(len(pcm), len(chunk)/2)
		for i, v := range pcm[:n] {
			binary.LittleEndian.PutUint16(chunk[2*i:], uint16(v))
		}
		if _, err := w.Write(chunk[:2*n]); err != nil {
			return err
		}
		pcm = pcm[n:]
	}
	return nil
}

// numbered names the i'th of n in a width that all n share, so that the names sort in the order of
// their numbers.
func numbered(i, n int) string {
	return fmt.Sprintf("%0*d", len(strconv.Itoa(max(n-1, 0))), i)
}

// corpusSeconds is the second of a timeline at which its sample starts.
func corpusSeconds(sample int) float64 {
	return float64(sample) / local.SampleRate
}
