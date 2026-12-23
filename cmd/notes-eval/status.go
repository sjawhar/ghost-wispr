package main

import (
	"slices"
	"strings"
	"unicode"
)

// status is a decision's status, one of R8's six, or statusNone for words
// that name none of them.
type status int

const (
	statusNone status = iota
	statusDecided
	statusAgreedDirection
	statusProposed
	statusDisputed
	statusSetAside
	statusOpen
)

// statusNames are the statuses' words, as the notes write them, by status.
var statusNames = []string{"", "decided", "agreed direction", "proposed", "disputed", "set aside", "open"}

func (s status) String() string { return statusNames[s] }

// parseStatus reads written as a status, whatever its letter case, and with
// an underscore or a hyphen read as a space.
func parseStatus(written string) (status, bool) {
	words := strings.Fields(strings.Map(func(r rune) rune {
		if r == '_' || r == '-' {
			return ' '
		}
		return unicode.ToLower(r)
	}, written))
	name := strings.Join(words, " ")
	for s := statusDecided; s <= statusOpen; s++ {
		if statusNames[s] == name {
			return s, true
		}
	}
	return statusNone, false
}

// allowed reports whether a decision the notes give the status notes may
// stand for one the list gives listed: R12's rule that a status in the
// notes may not be stronger than the list's. For decided any status is
// allowed; for agreed direction any but decided; for proposed neither
// decided nor agreed direction; disputed, open and set aside must be kept.
// A status that is none of the six is never allowed.
func allowed(listed, notes status) bool {
	if notes == statusNone {
		return false
	}
	switch listed {
	case statusDecided:
		return true
	case statusAgreedDirection:
		return notes != statusDecided
	case statusProposed:
		return notes != statusDecided && notes != statusAgreedDirection
	}
	return notes == listed
}

// sameName reports whether a notes owner is the listed owner by name:
// the same words but for letter case, spacing and punctuation; or one the
// leading words of the other, as a first name ("Jason", "Jean-Luc") begins
// a full name, unless those leading words also begin another full name
// among owners, the meeting's listed owners, so that "Jason" stands for
// neither of two Jasons, on either side. No owner is the same name only as
// no owner.
func sameName(listed, notes string, owners []string) bool {
	a, b := nameWords(listed), nameWords(notes)
	switch {
	case len(a) == 0 || len(b) == 0:
		return len(a) == len(b)
	case slices.Equal(a, b):
		return true
	case begins(a, b):
		return !beginsAnother(a, b, owners)
	case begins(b, a):
		return !beginsAnother(b, a, owners)
	}
	return false
}

func begins(short, long []string) bool {
	return len(short) < len(long) && slices.Equal(short, long[:len(short)])
}

// beginsAnother reports whether short begins the name of an owner other
// than full: then short could be either person.
func beginsAnother(short, full []string, owners []string) bool {
	for _, o := range owners {
		if w := nameWords(o); begins(short, w) && !slices.Equal(w, full) {
			return true
		}
	}
	return false
}

// nameWords are name's words in lower case: runs of letters and digits,
// split at anything else but an apostrophe or a period, which are dropped,
// so that "O'Connor" is "OConnor" and "J.R." is "JR".
func nameWords(name string) []string {
	name = strings.Map(func(r rune) rune {
		if r == '\'' || r == '’' || r == '.' {
			return -1
		}
		return unicode.ToLower(r)
	}, name)
	return strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
