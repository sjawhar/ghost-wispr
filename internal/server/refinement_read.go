package server

import (
	"fmt"
	"slices"

	gwstatus "github.com/sjawhar/ghost-wispr/internal/status"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// readRefinements returns sessions with each refinement as a response reads
// it. On a unit that refines recordings (ControlHooks.RefinesRecordings) each
// reads as its row holds it. On one that does not (the hook false or unset,
// or no control hooks at all), a pending refinement that no attempt holds
// (storage.RefinementMarkHolds) reads off (gwstatus.RefinementOff): nothing
// on the unit will refine it, since a new attempt refuses there
// (session.Manager.RefineSession). One an attempt holds stays pending: that
// attempt began before a reload turned refinement off, and can still refine
// it. The reading is computed on each response and never written: the row
// still holds pending. sessions is not changed; a changed reading comes back
// in a copy.
func readRefinements(store SessionStore, controls *ControlHooks, sessions []storage.Session) ([]storage.Session, error) {
	if controls != nil && controls.RefinesRecordings != nil && controls.RefinesRecordings() {
		return sessions, nil
	}
	var pending []string
	for i := range sessions {
		if sessions[i].RefinementStatus == storage.RefinementPending {
			pending = append(pending, sessions[i].ID)
		}
	}
	if len(pending) == 0 {
		return sessions, nil
	}
	marks, err := store.RefinementMarks(pending)
	if err != nil {
		return nil, fmt.Errorf("read refinements: %w", err)
	}
	read := slices.Clone(sessions)
	for i := range read {
		if read[i].RefinementStatus == storage.RefinementPending && !storage.RefinementMarkHolds(marks[read[i].ID]) {
			read[i].RefinementStatus = gwstatus.RefinementOff
		}
	}
	return read, nil
}

// readRefinement sets session's refinement as a response reads it
// (readRefinements).
func readRefinement(store SessionStore, controls *ControlHooks, session *storage.Session) error {
	read, err := readRefinements(store, controls, []storage.Session{*session})
	if err != nil {
		return err
	}
	session.RefinementStatus = read[0].RefinementStatus
	return nil
}
