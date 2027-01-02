package storage

// Review mutants, round 10 (scratch tree only; not for commit).

import "os"

func r10On(name string) bool { return os.Getenv(name) == "1" }

// r10Guard is the splice guard of StartRefinement, ClaimRefinement and
// ClaimRefinementResume; REVIEW10_NOGUARD=1 removes it.
func r10Guard() string {
	if r10On("REVIEW10_NOGUARD") {
		return "0"
	}
	return splicePending
}

// r10KeepPending is RecoverStaleRefinements' splice check;
// REVIEW10_KEEPPENDING=1 owes the retry as before.
func r10KeepPending() string {
	if r10On("REVIEW10_KEEPPENDING") {
		return "0"
	}
	return splicePending
}

// r10UnownedSplice is StartUnownedSummary's splice check;
// REVIEW10_UNOWNEDNOSPLICE=1 drops it.
func r10UnownedSplice() string {
	if r10On("REVIEW10_UNOWNEDNOSPLICE") {
		return "0"
	}
	return splicePending
}

// r11ClearMark gates ClaimRefinement's write that clears a refused
// attempt's own mark; REVIEW11_KEEPMARK=1 skips that write (the fix undone).
func r11ClearMark() string {
	if r10On("REVIEW11_KEEPMARK") {
		return "0"
	}
	return "1"
}

// r11StartMark is StartRefinement's new mark; REVIEW11_R7A=1 keeps the
// automatic retry's own mark (attempted) in place of the press's.
func r11StartMark() string {
	base := `CASE WHEN refinement_status = 'no_audio' OR audio_path = '' OR audio_removed_at != '' THEN 'restoring' ELSE 'seal_wait' END`
	if r10On("REVIEW11_R7A") {
		return `CASE WHEN refinement_resume = 'attempted' THEN 'attempted' ELSE ` + base + ` END`
	}
	return base
}

// r11WarnStatuses is the statuses RefinementWarnings leaves out;
// REVIEW11_R10A=1 leaves out discarded sessions only, not merged ones.
func r11WarnStatuses() string {
	if r10On("REVIEW11_R10A") {
		return `'discarded'`
	}
	return `'merged', 'discarded'`
}
