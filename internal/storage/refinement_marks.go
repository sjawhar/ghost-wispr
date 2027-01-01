package storage

import "fmt"

// refinementMarksChunk bounds the ids one RefinementMarks query names, well
// under SQLite's limit on a statement's parameters.
const refinementMarksChunk = 500

// RefinementMarks returns the refinement mark (refinement_resume) of each of
// ids that carries one; an id with no mark, or no row, is absent. It only
// reads.
func (s *SQLiteStore) RefinementMarks(ids []string) (map[string]string, error) {
	marks := map[string]string{}
	for start := 0; start < len(ids); start += refinementMarksChunk {
		chunk := ids[start:min(start+refinementMarksChunk, len(ids))]
		placeholders, args := placeholderList(chunk)
		rows, err := s.db.Query(`SELECT id, refinement_resume FROM sessions WHERE refinement_resume != '' AND id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("read refinement marks: %w", err)
		}
		for rows.Next() {
			var id, mark string
			if err := rows.Scan(&id, &mark); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("read refinement marks: %w", err)
			}
			marks[id] = mark
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("read refinement marks: %w", err)
		}
	}
	return marks, nil
}

// RefinementMarkHolds reports whether a refinement mark says an attempt holds
// the session's refinement, and so can still refine it: the write that made
// it pending owes it, or RefineSession is about to run it (seal_wait); an
// attempt is restoring its recording first (restoring); an automatic retry
// is claimed (attempted). No mark, an owed retry (pending) and a cut-off
// retry (exhausted) hold nothing: a start or a person's Retry would run a new
// attempt.
func RefinementMarkHolds(mark string) bool {
	switch mark {
	case refinementResumeSealWait, refinementResumeRestoring, refinementResumeAttempted:
		return true
	}
	return false
}
