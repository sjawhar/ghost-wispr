package main

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// The replay places each segment on the recording's clock (replayClockRule)
// by its base, the time its audio clock's zero stands for, and knows which
// recording session's recording holds its audio, its owner:
//   - a live segment's times are on its Deepgram stream's clock, which
//     clockBases places by the stored lags of the live segments; its owner is
//     the merged source that recorded it, or its session;
//   - a refined segment's times are offsets into its recording, whose owner
//     is the session its file name names (recording.Key) and whose first
//     sample is that session's start; after a segment deletion's splice they
//     are the spliced recording's, so they go back through each completed
//     cut, last first, as the audio reader puts each cut back as silence
//     (uncut).

// placed is a session's segments as the replay places them: in their stored
// order, the segments, their bases and their owners.
type placed struct {
	segments []transcribe.Segment
	bases    []time.Time
	owners   []string
}

// placeStored places stored, the segments of row, read from the unit's
// database through unit.
func placeStored(unit storage.ReadOnly, row *storage.Session, stored []storage.StoredSegment) (*placed, error) {
	segments := make([]transcribe.Segment, len(stored))
	sources := make([]string, len(stored))
	for i := range stored {
		segments[i], sources[i] = stored[i].Segment, stored[i].SourceSessionID
	}
	starts := map[string]time.Time{row.ID: row.StartedAt}
	cuts := map[string][]storage.RecordingCut{}
	return place(row.ID, segments, sources, func(path string) (time.Time, []storage.RecordingCut, error) {
		owner := recording.Key(path)
		start, known := starts[owner]
		if !known {
			session, err := unit.GetSession(owner)
			if errors.Is(err, sql.ErrNoRows) {
				return time.Time{}, nil, fmt.Errorf("a segment of session %s is in the recording %s, which names no session of the unit's database, whose start would place it", row.ID, filepath.Base(path))
			}
			if err != nil {
				return time.Time{}, nil, err
			}
			start, starts[owner] = session.StartedAt, session.StartedAt
		}
		name := filepath.Base(path)
		made, read := cuts[name]
		if !read {
			all, err := unit.RecordingCuts(path)
			if err != nil {
				return time.Time{}, nil, err
			}
			for _, c := range all {
				// Its words move only once its splice completes.
				if c.Complete {
					made = append(made, c)
				}
			}
			cuts[name] = made
		}
		return start, made, nil
	})
}

// placeExport places the segments of an export of session id, which
// started at startedAt. An export names no cut, and no start of a recording
// of another session: a refined segment of one, from a merge, goes on the
// session's own start.
func placeExport(id string, startedAt time.Time, segments []transcribe.Segment) *placed {
	p, _ := place(id, segments, make([]string, len(segments)), func(string) (time.Time, []storage.RecordingCut, error) {
		return startedAt, nil, nil
	})
	return p
}

// place places segments of session id, sources being each one's merged
// source ("" for none); recordingOf gives a refined segment's recording's
// start and its completed cuts, in the order they were made. A refined
// segment of an export with no start goes on the live clock.
func place(id string, segments []transcribe.Segment, sources []string, recordingOf func(path string) (time.Time, []storage.RecordingCut, error)) (*placed, error) {
	p := &placed{segments: segments, bases: make([]time.Time, len(segments)), owners: make([]string, len(segments))}
	var live []int
	for i := range segments {
		path := strings.TrimSpace(segments[i].RecordingPath)
		if path == "" {
			live = append(live, i)
			continue
		}
		start, cuts, err := recordingOf(path)
		if err != nil {
			return nil, err
		}
		if start.IsZero() {
			live = append(live, i)
			continue
		}
		seg := &p.segments[i]
		seg.StartTime, seg.EndTime = uncutTime(cuts, seg.StartTime, true), uncutTime(cuts, seg.EndTime, false)
		p.bases[i], p.owners[i] = start, recording.Key(path)
	}
	liveSegments := make([]transcribe.Segment, len(live))
	for k, i := range live {
		liveSegments[k] = segments[i]
	}
	for k, base := range clockBases(liveSegments) {
		i := live[k]
		p.bases[i], p.owners[i] = base, cmp.Or(sources[i], id)
	}
	return p, nil
}

// uncutTime is t, a time in a recording that cuts were spliced out of, in
// the recording as it was before them: each cut, from the last made to the
// first, puts back its span before every time after its start. A start at a
// cut's start is of audio the splice moved there, from the cut's end; an end
// there is of audio before it.
func uncutTime(cuts []storage.RecordingCut, t float64, start bool) float64 {
	for k := len(cuts) - 1; k >= 0; k-- {
		c := cuts[k]
		if length := c.End - c.Start; length > 0 && (t > c.Start || (start && t == c.Start)) {
			t += length
		}
	}
	return t
}

// followAudio gives s its room audio a, and moves each segment whose owner's
// recording a lays later than its session's start, past an overlap
// (roomRecording.shift), by as much, so its words play with their audio, and
// marks it clock uncertain (shifted): the starts disagree, and which is
// wrong is unknown.
func (s *replaySession) followAudio(a *roomAudio) {
	s.audio = a
	s.shifted = make([]bool, len(s.Segments))
	for _, f := range a.files {
		if f.shift <= 0 {
			continue
		}
		for i, owner := range s.owners {
			if owner == f.owner {
				s.bases[i] = s.bases[i].Add(f.shift)
				s.shifted[i] = true
			}
		}
	}
}
