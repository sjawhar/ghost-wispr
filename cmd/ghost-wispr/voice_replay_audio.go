package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// The room audio a replay plays into the voice's tap.
const (
	// roomBuffer is the audio of one write to the tap: the microphone's
	// buffer (main.go opens the microphone at a quarter of its rate).
	roomBuffer = 250 * time.Millisecond
	// roomLead is how much of the recording before the first result goes
	// to the tap at once: as much as its ring keeps for a wake (voice.Tap).
	roomLead = 2 * time.Second
	// roomOverlapMax is how far a recording may begin before the one before
	// it ends, by their sessions' starts, and still be laid after it: the
	// starts are wall times, a few milliseconds off.
	roomOverlapMax = time.Second
)

// replayAudioRule is the rule the report's header states for the room audio.
const replayAudioRule = "each session's recordings play into the voice's room-audio tap in real time, as the microphone writes it: in 250 ms buffers, each once its last sample's time has come. A recording's first sample is its own session's start on the recording's clock (a merged session plays each source's recording from that source's start); a span a segment deletion cut out of it is silence where it was; an MP3's encoder delay and padding are trimmed; between and past recordings, silence. The 2 s before the first result go at once, into the tap's ring. What reaches the voice is the unit's own gating"

// roomVoice names the voice that voice.engine names when that voice decides
// from the room's audio, "" for voice A, which hears only the transcript.
func roomVoice(engine string) string {
	switch engine {
	case config.VoiceEngineGPTLive:
		return "voice B"
	case config.VoiceEngineDGAgent:
		return "voice C"
	}
	return ""
}

// roomEnv is where a replay finds a session's recordings: the unit's
// database and audio folder, which it reads only; the replay's scratch
// folder, which holds a recording read from Drive until the replay ends; and
// Drive, which it lists and downloads from only.
type roomEnv struct {
	dbPath, audioDir, scratch string
	openDrive                 func(context.Context) (deletionRecordingSource, error)
}

// loadRoomAudios gives each session its room audio when voice.engine names a
// voice that decides from it (roomVoice), or says why the replay cannot play
// it (problem, a refusal), or fails: a session whose recording is not to be
// had, or --max-gap, which would cut the audio the voice hears in real time.
// Another voice hears no room audio, and is refused --audio.
func loadRoomAudios(ctx context.Context, cfg *config.Config, opts *replayOptions, sessions []*replaySession, env *roomEnv) (problem string, err error) {
	voice := roomVoice(cfg.Voice.Engine)
	if voice == "" {
		if opts.audio != "" {
			name := fmt.Sprintf("voice.engine %q", cfg.Voice.Engine)
			if cfg.Voice.Engine == config.VoiceEngineTTS {
				name = "voice A"
			}
			return "--audio: " + name + " hears no room audio: the recording plays only to voice B (gptlive) or voice C (dgagent)", nil
		}
		return "", nil
	}
	if opts.maxGap > 0 {
		return "--max-gap: " + voice + " hears the room's audio in real time, and a shortened gap would cut it", nil
	}
	for _, s := range sessions {
		a, why, err := sessionRoomAudio(ctx, s, opts.audio, env)
		if err != nil {
			return "", fmt.Errorf("session %s's recording: %w", s.ID, err)
		}
		if why != "" {
			return voice + " decides from the room's audio, and " + why, nil
		}
		s.followAudio(a)
	}
	return "", nil
}

// sessionRoomAudio is session s's room audio, or why it cannot play: file,
// the --audio given for an export, from the export's start; else, read from
// the unit's database, the session's recordings (sessionRecordingPaths),
// each from its own session's start, with the cuts made in it.
func sessionRoomAudio(ctx context.Context, s *replaySession, file string, env *roomEnv) (*roomAudio, string, error) {
	if file != "" {
		if s.startedAt.IsZero() {
			return nil, fmt.Sprintf("the session export %s names no started_at, the time of its recording's first sample", s.Source), nil
		}
		f, err := readRecordingFile(file, 0)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", file, err)
		}
		f.startedAt, f.owner = s.startedAt, s.ID
		a, why := layRoomAudio([]*roomRecording{f})
		return a, why, nil
	}
	if !s.fromDatabase {
		return nil, fmt.Sprintf("the session export %s carries no recording: give it with --audio FILE", s.Source), nil
	}
	db, err := openUnitDatabase(env.dbPath)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = db.Close() }()
	unit := storage.NewReadOnly(db)
	paths, note, why, err := sessionRecordingPaths(ctx, s, unit, env)
	if err != nil || why != "" {
		return nil, why, err
	}
	var files []*roomRecording
	for _, path := range paths {
		// A recording is named by the session that recorded it: a merged
		// session's are its sources'; a raw one is <id>.pcm.
		owner := recording.Key(strings.TrimSuffix(path, ".pcm"))
		startedAt := s.row.StartedAt
		if owner != s.ID {
			source, err := unit.GetSession(owner)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Sprintf("its recording %s names no session of the unit's database, whose start would place it", filepath.Base(path)), nil
			}
			if err != nil {
				return nil, "", err
			}
			startedAt = source.StartedAt
		}
		cuts, err := unit.RecordingCuts(path)
		if err != nil {
			return nil, "", err
		}
		for _, c := range cuts {
			if !c.Complete {
				return nil, fmt.Sprintf("a segment deletion's cut of its recording %s waits for its splice, so the recording may or may not hold it", filepath.Base(path)), nil
			}
		}
		rawRate := 0
		if filepath.Ext(path) == ".pcm" {
			if rawRate, err = unit.SessionSampleRate(owner); err != nil {
				return nil, "", err
			}
			if rawRate <= 0 {
				return nil, fmt.Sprintf("its raw recording %s, never saved, has no sample rate kept for it", filepath.Base(path)), nil
			}
		}
		f, err := readRecordingFile(path, rawRate)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", path, err)
		}
		f.startedAt, f.cuts, f.owner = startedAt, cuts, owner
		files = append(files, f)
	}
	a, why := layRoomAudio(files)
	if a != nil {
		a.note = note
	}
	return a, why, nil
}

// sessionRecordingPaths are session s's recordings: each its audio_path
// names, where every reader of a recording finds it (recording.Resolve);
// with none named and none removed, its raw recording, never saved; and what
// is not on the unit, the unit's GC removed it, read from the session's
// Drive folder, or its sources', into the replay's scratch folder, as a
// Retry refinement restores it (restoreDeletionRecordings), which lists and
// downloads only. note says what came from Drive; why, what keeps it from
// playing.
func sessionRecordingPaths(ctx context.Context, s *replaySession, unit storage.ReadOnly, env *roomEnv) (paths []string, note, why string, err error) {
	row := &s.row
	var present, missing []string
	for _, entry := range recording.Entries(row.AudioPath) {
		path := recording.Resolve(entry, env.audioDir)
		switch _, err := os.Stat(path); {
		case err == nil:
			present = append(present, path)
		case errors.Is(err, os.ErrNotExist):
			missing = append(missing, filepath.Base(entry))
		default:
			return nil, "", "", err
		}
	}
	if len(missing) == 0 && row.AudioRemovedAt == "" {
		if len(present) > 0 {
			return present, "", "", nil
		}
		raw := recording.RawPath(env.audioDir, s.ID)
		if _, err := os.Stat(raw); err == nil {
			return []string{raw}, "its raw recording, never saved", "", nil
		}
		return nil, "", fmt.Sprintf("session %s names no recording, and keeps no raw one", s.ID), nil
	}
	if row.GDriveFolderID == "" && row.AudioRemovedAt == "" {
		return nil, "", fmt.Sprintf("session %s's recording %s is kept neither on the unit nor in a Drive folder", s.ID, strings.Join(missing, ", ")), nil
	}
	drive, err := env.openDrive(ctx)
	if err != nil {
		return nil, "", "", fmt.Errorf("open Drive for what the unit no longer keeps: %w", err)
	}
	// The recordings on the unit go by their own paths, so the restore keeps
	// them; the others go by name, so what it reads lands in the scratch.
	restore := *row
	restore.AudioPath = strings.Join(append(present, missing...), ",")
	set, err := restoreDeletionRecordings(ctx, unit, &restore, env.scratch, drive, "")
	if err != nil {
		return nil, "", fmt.Sprintf("session %s's recording is not on the unit, and Drive gave none: %v", s.ID, err), nil
	}
	if len(set.Paths) == 0 {
		return nil, "", fmt.Sprintf("session %s's recording was removed from the unit, and its Drive folder holds none", s.ID), nil
	}
	return set.Paths, fmt.Sprintf("%d of its recordings read from Drive into the replay's scratch folder", len(set.Downloaded)), "", nil
}

// roomAudio is a session's room audio as a replay plays it into the voice's
// tap: its recordings laid on one timeline of mono PCM16 at rate, read as
// they play, whose first sample is startedAt on the recording's clock. Each
// recording lies from its own session's start (a session starts when its
// recording does), the spans cut out of it back in place as silence, with
// silence between recordings. note says where its recordings came from.
type roomAudio struct {
	rate      int
	startedAt time.Time
	files     []*roomRecording
	pieces    []piece
	length    int // samples
	note      string
}

// piece is a stretch of the timeline: n samples of file's, from its sample
// from, or n of silence (file -1).
type piece struct{ file, from, n int }

// layRoomAudio lays files on one timeline, or says why it cannot: files at
// two rates, or two that overlap by more than roomOverlapMax. A recording
// that begins, by its session's start, before the one before it ends, by up
// to roomOverlapMax, is laid after that one: its shift is how much later
// than its session's start it then lies.
func layRoomAudio(files []*roomRecording) (*roomAudio, string) {
	if len(files) == 0 {
		return nil, "it has no recording"
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].startedAt.Before(files[j].startedAt) })
	a := &roomAudio{rate: files[0].rate, startedAt: files[0].startedAt, files: files}
	for i, f := range files {
		if f.rate != a.rate {
			return nil, fmt.Sprintf("its recordings are at %d Hz and %d Hz, and its tap takes one rate", a.rate, f.rate)
		}
		start := int(math.Round(f.startedAt.Sub(a.startedAt).Seconds() * float64(a.rate)))
		switch over := a.length - start; {
		case over > int(roomOverlapMax.Seconds()*float64(a.rate)):
			return nil, fmt.Sprintf("its recording %s begins %.1f s before the one before it ends", filepath.Base(f.path), samplesDuration(over, a.rate).Seconds())
		case over > 0:
			f.shift = samplesDuration(over, a.rate)
		case over < 0:
			a.pieces = append(a.pieces, piece{file: -1, n: -over})
			a.length = start
		}
		for _, p := range uncut(i, f) {
			a.pieces = append(a.pieces, p)
			a.length += p.n
		}
	}
	return a, ""
}

// uncut is recording f, file i of a timeline, with the spans its cuts took
// back in place as silence. Each cut's times are the recording's as it was
// just before that cut, so they are put back from the last to the first.
func uncut(i int, f *roomRecording) []piece {
	pieces := []piece{{file: i, n: f.samples}}
	for k := len(f.cuts) - 1; k >= 0; k-- {
		c := f.cuts[k]
		at := int(math.Round(c.Start * float64(f.rate)))
		n := int(math.Round(c.End*float64(f.rate))) - at
		if n > 0 {
			pieces = insertSilence(pieces, max(at, 0), n)
		}
	}
	return pieces
}

// insertSilence is pieces with n samples of silence put in at sample at, or
// at their end when they end sooner.
func insertSilence(pieces []piece, at, n int) []piece {
	out := make([]piece, 0, len(pieces)+2)
	pos, done := 0, false
	for _, p := range pieces {
		next := pos + p.n
		if !done && at < next {
			if head := at - pos; head > 0 {
				out = append(out, piece{file: p.file, from: p.from, n: head})
				p.n -= head
				if p.file >= 0 {
					p.from += head
				}
			}
			out = append(out, piece{file: -1, n: n})
			done = true
		}
		out = append(out, p)
		pos = next
	}
	if !done {
		out = append(out, piece{file: -1, n: n})
	}
	return out
}

// reader reads the timeline as it plays, forward only.
func (a *roomAudio) reader() *roomReader {
	return &roomReader{a: a, streams: make([]sampleStream, len(a.files)), at: make([]int, len(a.files))}
}

// roomReader reads a timeline forward: each recording's stream is opened at
// its first sample read, and skipped forward to where the timeline wants it.
type roomReader struct {
	a       *roomAudio
	streams []sampleStream
	at      []int // the samples each stream has given
	skip    []int16
}

// samples fills dst with the timeline's samples from at on: past its end,
// and in silence, zeros.
func (r *roomReader) samples(at int, dst []int16) error {
	clear(dst)
	pos := 0
	for _, p := range r.a.pieces {
		lo, hi := max(at, pos), min(at+len(dst), pos+p.n)
		if lo < hi && p.file >= 0 {
			if err := r.fill(p.file, p.from+lo-pos, dst[lo-at:hi-at]); err != nil {
				return err
			}
		}
		if pos += p.n; pos >= at+len(dst) {
			break
		}
	}
	return nil
}

// fill reads file's samples from sample from into dst; a stream that ends
// sooner leaves the rest silent.
func (r *roomReader) fill(file, from int, dst []int16) error {
	s := r.streams[file]
	if s == nil {
		opened, err := r.a.files[file].open()
		if err != nil {
			return err
		}
		s, r.streams[file] = opened, opened
	}
	if from < r.at[file] {
		return fmt.Errorf("the replay read back in the recording %s", r.a.files[file].path)
	}
	for r.at[file] < from {
		if len(r.skip) == 0 {
			r.skip = make([]int16, 4096)
		}
		n, err := s.read(r.skip[:min(len(r.skip), from-r.at[file])])
		r.at[file] += n
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	for len(dst) > 0 {
		n, err := s.read(dst)
		r.at[file] += n
		dst = dst[n:]
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *roomReader) close() {
	for _, s := range r.streams {
		if s != nil {
			_ = s.close()
		}
	}
}

// length is how long the timeline plays.
func (a *roomAudio) duration() time.Duration { return samplesDuration(a.length, a.rate) }

// describe is the room audio as the report names it, each merge overlap
// with it, and the stretch of it that played (from and to; to == 0 is
// none), with the silence fed past its end.
func (a *roomAudio) describe(from, to time.Duration) string {
	var names []string
	cuts := 0
	for _, f := range a.files {
		names = append(names, f.path)
		cuts += len(f.cuts)
	}
	text := fmt.Sprintf("%s: %d Hz, %.1f s from %s", strings.Join(names, ", "), a.rate, a.duration().Seconds(), utcText(a.startedAt))
	if cuts > 0 {
		text += fmt.Sprintf(", %d cuts back in place as silence", cuts)
	}
	for _, f := range a.files {
		if f.shift > 0 {
			text += fmt.Sprintf("; an overlap: %s begins %.2f s before the recording before it ends, by its session's start, so it and session %s's segments play %.2f s late, clock uncertain", filepath.Base(f.path), f.shift.Seconds(), f.owner, f.shift.Seconds())
		}
	}
	if a.note != "" {
		text += "; " + a.note
	}
	if to <= 0 {
		return text
	}
	if from < a.duration() {
		text += fmt.Sprintf("; played from %.2f s to %.2f s of it", from.Seconds(), min(to, a.duration()).Seconds())
	}
	if silence := to - max(from, a.duration()); silence > 0 {
		text += fmt.Sprintf("; %.2f s of silence past its end", silence.Seconds())
	}
	return text
}

// feed plays the timeline into tap on clock as the microphone writes it: one
// roomBuffer at a time, each once its last sample's time has come. A time c
// of the recording's clock comes at start + (c - first), first being the
// recording-clock time of the playback's first result, which plays at
// start: the recording plays in step with the segments. The buffers of the
// roomLead before first, which a running unit's microphone wrote before it,
// go at once, into the tap's ring; filled, when set, is called once they are
// in it, before any later buffer, or as feed returns sooner. The playback
// gives its first result only then: a wake that opened the tap before would
// take them as live audio. Past the timeline's end it writes silence, a
// quiet room. It writes no buffer that ends more than until after start, and
// stops when ctx ends, or when a recording cannot be read. It returns the
// stretch of the timeline it played.
func (a *roomAudio) feed(ctx context.Context, clock replayClock, tap io.Writer, first, start time.Time, until time.Duration, filled func()) (from, to time.Duration, err error) {
	fill := func() {
		if filled != nil {
			filled()
			filled = nil
		}
	}
	defer fill()
	n := int(roomBuffer.Seconds() * float64(a.rate))
	if n <= 0 {
		return 0, 0, nil
	}
	r := a.reader()
	defer r.close()
	lead := int(math.Round(first.Sub(a.startedAt).Seconds() * float64(a.rate))) // first, in samples of the timeline
	k := max(0, floorDiv(lead-int(roomLead.Seconds()*float64(a.rate)), n))
	from = samplesDuration(k*n, a.rate)
	to = from
	pcm, buf := make([]int16, n), make([]byte, 2*n)
	for ; ; k++ {
		due := samplesDuration((k+1)*n-lead, a.rate)
		if due > until {
			return from, to, nil
		}
		if due > 0 {
			fill() // the ring holds every buffer that ended by the first result
		}
		if err := clock.Sleep(ctx, start.Add(due).Sub(clock.Now())); err != nil {
			return from, to, nil
		}
		if err := r.samples(k*n, pcm); err != nil {
			return from, to, err
		}
		for i, v := range pcm {
			buf[2*i], buf[2*i+1] = byte(v), byte(uint16(v)>>8)
		}
		_, _ = tap.Write(buf)
		to = samplesDuration((k+1)*n, a.rate)
	}
}

// floorDiv is a/b rounded down, for b > 0.
func floorDiv(a, b int) int {
	q := a / b
	if a%b != 0 && a < 0 {
		q--
	}
	return q
}
