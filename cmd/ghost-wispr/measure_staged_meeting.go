package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const stagedMeetingUsageLine = `ghost-wispr measure staged-meeting -audio ID.Mix-Headset.wav -segments DIR -meeting ID -out DIR [-from DUR] [-to DUR] [-control-seconds 10s]`

// stagedMeetingChannel is the AMI recording the staged meeting plays: the mix of the
// participants' headset microphones, one file a meeting, <ID>.Mix-Headset.wav.
const stagedMeetingChannel = "Mix-Headset"

// The corpus the staged meeting comes from, named in its manifest: its participants consented to
// its public release, under CC BY 4.0 (https://groups.inf.ed.ac.uk/ami/corpus/license.shtml),
// which asks that each use name it.
const (
	stagedMeetingCorpus        = "AMI Meeting Corpus"
	stagedMeetingCorpusURL     = "https://groups.inf.ed.ac.uk/ami/corpus/"
	stagedMeetingCorpusLicence = "CC BY 4.0"
)

// amiMeetingID matches a meeting's id as the AMI corpus names it, such as ES2008a or IB4001.
var amiMeetingID = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// stagedMeetingOptions are the staged meeting builder's flags.
type stagedMeetingOptions struct {
	audio, segments, meeting, out string
	from, to, control             time.Duration
	toSet                         bool
}

// runMeasureStagedMeeting builds the staged meeting that the driver's staged-meeting step plays
// through the rig speaker for measure labels, from one meeting of the AMI Meeting Corpus:
//
//	ghost-wispr measure staged-meeting -audio ID.Mix-Headset.wav -segments DIR -meeting ID -out DIR [-from DUR] [-to DUR] [-control-seconds 10s]
//
// -audio is the meeting's Mix-Headset recording (16 kHz mono in the corpus) and DIR the corpus's
// manual annotations' segments directory, which holds DIR/<ID>.<X>.segments.xml for each
// participant X. -from and -to cut an excerpt of the meeting. It writes -out/meeting.wav (the
// excerpt), -out/meeting.wav.labels.json (the hand labels measure labels reads by default, in the
// excerpt's seconds) and -out/manifest.json (the meeting, the channel, the excerpt, the sources'
// SHA-256 and the corpus's name, URL and licence). It refuses, exits 1 and writes nothing unless
// the labels pass measure labels' own checks: 4 to 8 speakers; a control, the longest stretch of
// at least -control-seconds in which one speaker speaks and no other; and for each speaker, time
// alone in a turn on each side of the reconnect and in two turns on one side. It reads nothing of
// the room and no network.
func runMeasureStagedMeeting(args []string, stdout, stderr io.Writer) int {
	var o stagedMeetingOptions
	flags := flag.NewFlagSet("measure staged-meeting", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.audio, "audio", "", "the meeting's Mix-Headset WAV, <ID>.Mix-Headset.wav, 16 kHz mono 16-bit")
	flags.StringVar(&o.segments, "segments", "", "the AMI manual annotations' segments directory")
	flags.StringVar(&o.meeting, "meeting", "", "the meeting's id, such as ES2008a")
	flags.StringVar(&o.out, "out", "", "the directory to write: it must not exist")
	flags.DurationVar(&o.from, "from", 0, "the meeting's time the excerpt starts at")
	flags.Func("to", "the meeting's time the excerpt ends at (default: the audio's end)", func(s string) error {
		d, err := time.ParseDuration(s)
		o.to, o.toSet = d, true
		return err
	})
	flags.DurationVar(&o.control, "control-seconds", 10*time.Second, "the shortest control: one speaker alone")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	usage := func(format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "measure staged-meeting: "+format+"\nusage: %s\n", append(a, stagedMeetingUsageLine)...)
		return 2
	}
	switch {
	case o.audio == "" || o.segments == "" || o.meeting == "" || o.out == "" || flags.NArg() > 0:
		return usage("give -audio, -segments, -meeting and -out, and no other argument")
	case !amiMeetingID.MatchString(o.meeting):
		return usage("-meeting %q: an AMI meeting id, letters and digits, such as ES2008a", o.meeting)
	case o.from < 0:
		return usage("-from %s: at least 0", o.from)
	case o.toSet && o.to <= o.from:
		return usage("-to %s: after -from %s", o.to, o.from)
	case o.control <= 0:
		return usage("-control-seconds %s: more than 0", o.control)
	}
	built, err := buildStagedMeeting(&o)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure staged-meeting: REFUSED, nothing written: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "wrote %s: meeting %s, channel %s, %.3f-%.3f s of the meeting (%.3f s), %d speakers, reconnect at %.3f s, control %s %.3f-%.3f s\n",
		built.out, o.meeting, stagedMeetingChannel, built.manifest.Excerpt.From, built.manifest.Excerpt.To,
		built.manifest.Excerpt.To-built.manifest.Excerpt.From, len(built.manifest.Speakers), built.manifest.ReconnectAt,
		built.manifest.Control.Speaker, built.manifest.Control.From, built.manifest.Control.To)
	return 0
}

// stagedMeetingManifest is -out/manifest.json. The driver's staged-meeting step reads channel.
type stagedMeetingManifest struct {
	Meeting string `json:"meeting"`
	Channel string `json:"channel"`
	// Excerpt is the meeting's seconds that meeting.wav holds.
	Excerpt struct {
		From float64 `json:"from"`
		To   float64 `json:"to"`
	} `json:"excerpt"`
	ReconnectAt float64                `json:"reconnect_at"`
	Control     handLabel              `json:"control"`
	Speakers    []string               `json:"speakers"`
	Sources     []stagedMeetingSource  `json:"sources"`
	Corpus      stagedMeetingCorpusRef `json:"corpus"`
}

// stagedMeetingSource is an input file, by its name alone, and the SHA-256 of its bytes.
type stagedMeetingSource struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
}

type stagedMeetingCorpusRef struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Licence string `json:"licence"`
}

// stagedMeeting is what buildStagedMeeting wrote.
type stagedMeeting struct {
	out      string
	manifest stagedMeetingManifest
}

// stagedSpan is a stretch of time in seconds.
type stagedSpan struct{ from, to float64 }

// buildStagedMeeting builds and writes the staged meeting o asks for.
func buildStagedMeeting(o *stagedMeetingOptions) (stagedMeeting, error) {
	var built stagedMeeting
	if name, want := filepath.Base(o.audio), o.meeting+"."+stagedMeetingChannel+".wav"; name != want {
		return built, fmt.Errorf("-audio %s: the staged meeting plays the %s channel, the mix of the headsets: give %s", o.audio, stagedMeetingChannel, want)
	}
	out, dirs, err := corpusPaths(o.out, []string{o.segments})
	if err != nil {
		return built, err
	}
	built.out = out
	pcm, audio, err := readCorpusSource(o.audio)
	if err != nil {
		return built, err
	}
	speakers, sources, err := readAMISegments(dirs[0], o.meeting)
	if err != nil {
		return built, err
	}

	first := cutSamples(o.from)
	last := len(pcm)
	if o.toSet {
		last = cutSamples(o.to)
	}
	switch {
	case first >= len(pcm):
		return built, fmt.Errorf("-from %s is at or past the end of the %.3f s audio", o.from, corpusSeconds(len(pcm)))
	case last > len(pcm):
		return built, fmt.Errorf("-to %s is past the end of the %.3f s audio", o.to, corpusSeconds(len(pcm)))
	}
	labels, control, err := stagedMeetingLabels(speakers, corpusSeconds(first), corpusSeconds(last), o.control.Seconds())
	if err != nil {
		return built, err
	}
	if err := validateHandLabels(labels); err != nil {
		return built, fmt.Errorf("the labels of %s: %w", o.meeting, err)
	}
	reconnect := corpusSeconds(labelsReconnectCut(last - first))
	if err := stagedMeetingTurns(labels, reconnect); err != nil {
		return built, err
	}

	m := &built.manifest
	m.Meeting, m.Channel = o.meeting, stagedMeetingChannel
	m.Excerpt.From, m.Excerpt.To = corpusSeconds(first), corpusSeconds(last)
	m.ReconnectAt, m.Control = reconnect, control
	m.Speakers, _ = handTurns(labels)
	m.Sources = append([]stagedMeetingSource{{filepath.Base(audio.path), hex.EncodeToString(audio.sum[:])}}, sources...)
	m.Corpus = stagedMeetingCorpusRef{stagedMeetingCorpus, stagedMeetingCorpusURL, stagedMeetingCorpusLicence}
	err = writeCorpusDir(out, func(dir string) error {
		excerpt, err := rereadCorpusSource(audio)
		if err != nil {
			return err
		}
		if err := writeCorpusWAV(filepath.Join(dir, "meeting.wav"), excerpt[first:last]); err != nil {
			return err
		}
		if err := writeCorpusJSON(filepath.Join(dir, "meeting.wav.labels.json"), labels); err != nil {
			return err
		}
		return writeCorpusJSON(filepath.Join(dir, "manifest.json"), m)
	})
	return built, err
}

// amiSegments is the part of a segments file of the AMI manual annotations that the builder
// reads. The annotations (https://groups.inf.ed.ac.uk/ami/download/, "AMI manual annotations",
// in NITE XML Toolkit format; the segmentation is described at
// https://groups.inf.ed.ac.uk/ami/corpus/transcription.shtml) hold, for each meeting and
// participant, segments/<ID>.<X>.segments.xml: a nite:root element holding one segment element a
// stretch of that participant's speech, whose transcriber_start and transcriber_end attributes are
// its start and end in seconds from the meeting's start, such as
//
//	<segment nite:id="ES2008a.sync.5" channel="0" transcriber_start="32.265" transcriber_end="44.976">
//
// The files are ISO-8859-1.
type amiSegments struct {
	Segments []struct {
		Start string `xml:"transcriber_start,attr"`
		End   string `xml:"transcriber_end,attr"`
	} `xml:"segment"`
}

// readAMISegments reads each participant's segments of the meeting from dir, by participant, and
// each file as a source of the manifest. It refuses a directory with no segments file of the
// meeting, a file with no segment, a segment whose times are missing or not numbers, and one that
// ends before it starts.
func readAMISegments(dir, meeting string) (map[string][]stagedSpan, []stagedMeetingSource, error) {
	paths, err := filepath.Glob(filepath.Join(dir, meeting+".*.segments.xml"))
	if err != nil {
		return nil, nil, err
	}
	if len(paths) == 0 {
		return nil, nil, fmt.Errorf("%s holds no %s.<X>.segments.xml: give the AMI manual annotations' segments directory", dir, meeting)
	}
	slices.Sort(paths)
	speakers := make(map[string][]stagedSpan)
	var sources []stagedMeetingSource
	for _, path := range paths {
		name := filepath.Base(path)
		speaker := strings.TrimSuffix(strings.TrimPrefix(name, meeting+"."), ".segments.xml")
		if speaker == "" || strings.Contains(speaker, ".") {
			return nil, nil, fmt.Errorf("%s: no participant in its name, %s.<X>.segments.xml", path, meeting)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, err
		}
		var doc amiSegments
		decoder := xml.NewDecoder(strings.NewReader(string(data)))
		decoder.CharsetReader = amiCharsetReader
		if err := decoder.Decode(&doc); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", path, err)
		}
		if len(doc.Segments) == 0 {
			return nil, nil, fmt.Errorf("%s holds no segment element", path)
		}
		for i, segment := range doc.Segments {
			start, errStart := strconv.ParseFloat(segment.Start, 64)
			end, errEnd := strconv.ParseFloat(segment.End, 64)
			switch {
			case errStart != nil || errEnd != nil || math.IsNaN(start) || math.IsNaN(end) || math.IsInf(start, 0) || math.IsInf(end, 0):
				return nil, nil, fmt.Errorf("%s: segment %d has transcriber_start %q and transcriber_end %q: not both times in seconds", path, i+1, segment.Start, segment.End)
			case end < start:
				return nil, nil, fmt.Errorf("%s: segment %d ends at %.3f s, before it starts at %.3f s: choose another meeting", path, i+1, end, start)
			case end > start:
				speakers[speaker] = append(speakers[speaker], stagedSpan{start, end})
			}
		}
		sources = append(sources, stagedMeetingSource{name, sha256Hex(data)})
	}
	return speakers, sources, nil
}

// amiCharsetReader reads the ISO-8859-1 of the AMI annotations, whose bytes are their own code
// points, for encoding/xml, which reads UTF-8 alone.
func amiCharsetReader(charset string, input io.Reader) (io.Reader, error) {
	if !strings.EqualFold(charset, "ISO-8859-1") && !strings.EqualFold(charset, "latin1") {
		return nil, fmt.Errorf("the encoding %q: the AMI annotations are ISO-8859-1", charset)
	}
	data, err := io.ReadAll(input)
	if err != nil {
		return nil, err
	}
	var text strings.Builder
	for _, b := range data {
		text.WriteRune(rune(b))
	}
	return strings.NewReader(text.String()), nil
}

// stagedMeetingLabels is the hand labels of the excerpt from..to of the meeting, in the excerpt's
// seconds to the millisecond, from each speaker's stretches in the meeting's seconds, and the
// control among them. Each speaker's stretches are clipped to the excerpt and joined where they
// overlap, so no second of a speaker counts twice. The control is the longest stretch of at least
// minControl seconds of one speaker's stretch that no other speaker's overlaps; that stretch is
// split so that the control is a label of its own and its other parts stay labels, touching it,
// so measure labels reads the same turns and the same speech time.
func stagedMeetingLabels(speakers map[string][]stagedSpan, from, to, minControl float64) ([]handLabel, handLabel, error) {
	milli := func(s float64) float64 { return math.Round(s*1000) / 1000 }
	joined := make(map[string][]stagedSpan)
	for speaker, spans := range speakers {
		var clipped []stagedSpan
		for _, span := range spans {
			a, b := milli(max(span.from, from)-from), milli(min(span.to, to)-from)
			if b > a {
				clipped = append(clipped, stagedSpan{a, b})
			}
		}
		if len(clipped) > 0 {
			joined[speaker] = joinStagedSpans(clipped)
		}
	}
	names := slices.Sorted(func(yield func(string) bool) {
		for name := range joined {
			if !yield(name) {
				return
			}
		}
	})

	var control handLabel
	for _, speaker := range names {
		var others []stagedSpan
		for _, other := range names {
			if other != speaker {
				others = append(others, joined[other]...)
			}
		}
		others = joinStagedSpans(others)
		for _, span := range joined[speaker] {
			for _, alone := range subtractStagedSpans(span, others) {
				if alone.to-alone.from > control.To-control.From {
					control = handLabel{Speaker: speaker, From: alone.from, To: alone.to, Control: true}
				}
			}
		}
	}
	if control.To-control.From < minControl {
		longest := "no speaker speaks alone in it"
		if control.Speaker != "" {
			longest = fmt.Sprintf("the longest is %.3f s of %s at %.3f s", control.To-control.From, control.Speaker, control.From)
		}
		return nil, handLabel{}, fmt.Errorf("no stretch of at least %g s in the excerpt in which one speaker speaks and no other, for the control: %s; choose another excerpt or meeting", minControl, longest)
	}

	var labels []handLabel
	for _, speaker := range names {
		for _, span := range joined[speaker] {
			if speaker != control.Speaker || control.From < span.from || control.To > span.to {
				labels = append(labels, handLabel{Speaker: speaker, From: span.from, To: span.to})
				continue
			}
			if control.From > span.from {
				labels = append(labels, handLabel{Speaker: speaker, From: span.from, To: control.From})
			}
			labels = append(labels, control)
			if control.To < span.to {
				labels = append(labels, handLabel{Speaker: speaker, From: control.To, To: span.to})
			}
		}
	}
	slices.SortFunc(labels, func(a, b handLabel) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.Speaker, b.Speaker))
	})
	return labels, control, nil
}

// joinStagedSpans is spans in time order, joined where they overlap.
func joinStagedSpans(spans []stagedSpan) []stagedSpan {
	sorted := slices.Clone(spans)
	slices.SortFunc(sorted, func(a, b stagedSpan) int { return cmp.Compare(a.from, b.from) })
	var joined []stagedSpan
	for _, span := range sorted {
		if n := len(joined); n > 0 && span.from < joined[n-1].to {
			joined[n-1].to = max(joined[n-1].to, span.to)
			continue
		}
		joined = append(joined, span)
	}
	return joined
}

// subtractStagedSpans is the parts of span that none of others, joined and in time order,
// overlaps.
func subtractStagedSpans(span stagedSpan, others []stagedSpan) []stagedSpan {
	var parts []stagedSpan
	at := span.from
	for _, other := range others {
		if other.to <= at || other.from >= span.to {
			continue
		}
		if other.from > at {
			parts = append(parts, stagedSpan{at, other.from})
		}
		at = max(at, other.to)
	}
	if at < span.to {
		parts = append(parts, stagedSpan{at, span.to})
	}
	return parts
}

// stagedMeetingTurns refuses labels unless each speaker speaks alone in a turn on each side of the
// reconnect at reconnect seconds, and in two turns on one side of it: measure labels compares a
// speaker's labels across a pause within a side and across the reconnect, and gives a turn's side
// a label only from the time the speaker spoke alone in it. A turn is as measure labels reads it
// (handTurns): a speaker's labels joined where they touch.
func stagedMeetingTurns(labels []handLabel, reconnect float64) error {
	speakers, turns := handTurns(labels)
	var lacking []string
	for s, speaker := range speakers {
		var others []stagedSpan
		for o, spans := range turns {
			if o == s {
				continue
			}
			for _, span := range spans {
				others = append(others, stagedSpan{span.from, span.to})
			}
		}
		others = joinStagedSpans(others)
		var before, after int
		for _, turn := range turns[s] {
			alone := subtractStagedSpans(stagedSpan{turn.from, turn.to}, others)
			if slices.ContainsFunc(alone, func(a stagedSpan) bool { return a.from < reconnect }) {
				before++
			}
			if slices.ContainsFunc(alone, func(a stagedSpan) bool { return a.to > reconnect }) {
				after++
			}
		}
		switch {
		case before == 0:
			lacking = append(lacking, fmt.Sprintf("%s has no turn alone before the reconnect at %.3f s", speaker, reconnect))
		case after == 0:
			lacking = append(lacking, fmt.Sprintf("%s has no turn alone after the reconnect at %.3f s", speaker, reconnect))
		case before < 2 && after < 2:
			lacking = append(lacking, fmt.Sprintf("%s has no two turns alone on one side of the reconnect at %.3f s (%d before, %d after)", speaker, reconnect, before, after))
		}
	}
	if len(lacking) > 0 {
		return errors.New(strings.Join(lacking, "; ") + ": measure labels could not compare their labels; choose another excerpt or meeting")
	}
	return nil
}

// sha256Hex is the SHA-256 of data in hexadecimal.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
