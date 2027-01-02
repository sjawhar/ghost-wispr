package native

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// LoginEntry is the entry of a list of protecting projects that limits a message by the receiver's
// login: the login has to name at least one of the entry's projects, public or private. Its text is
// CopyLoginProjectsPrefix and the keys, sorted by their bytes, each once, with commas between them.
// No login fulfils the prefix alone. The empty text is no entry and limits nothing.
type LoginEntry string

// NewLoginEntry returns the entry that asks for one of keys, in a list that holds others projects
// beside it. Where there are no keys, or where the list would hold more than
// CopyProtectedProjectsMax, it is the entry that no login fulfils, so the message goes to nobody.
func NewLoginEntry(keys []string, others int) LoginEntry {
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))
	if len(keys)+others > CopyProtectedProjectsMax {
		keys = nil
	}
	return LoginEntry(CopyLoginProjectsPrefix + strings.Join(keys, ","))
}

func (e LoginEntry) keys() []string {
	list, held := strings.CutPrefix(string(e), CopyLoginProjectsPrefix)
	if !held || list == "" {
		return nil
	}
	return strings.Split(list, ",")
}

// Valid reports whether e is no entry or a well-formed one.
func (e LoginEntry) Valid() bool {
	keys := e.keys()
	if len(keys) == 0 {
		return e == "" || e == CopyLoginProjectsPrefix
	}
	for i, key := range keys {
		if !projectKeyPattern.MatchString(key) || i > 0 && keys[i-1] >= key {
			return false
		}
	}
	return len(keys) <= CopyProtectedProjectsMax
}

// FulfilledBy reports whether a login fulfils the entry, where names reports whether the login names a
// project. Every login fulfils no entry, and none fulfils a text that does not begin as an entry.
func (e LoginEntry) FulfilledBy(names func(project string) bool) bool {
	return e == "" || slices.ContainsFunc(e.keys(), names)
}

// Fulfillable reports whether any login fulfils the entry.
func (e LoginEntry) Fulfillable() bool {
	return e.FulfilledBy(func(string) bool { return true })
}

// ProtectedProjects is what the list of a message's protecting projects asks of its receiver. All of
// it has to hold.
type ProtectedProjects struct {
	// Projects are the projects that the receiver has to see, each of them.
	Projects []string
	// Login is what the list asks of the receiver's login.
	Login LoginEntry
}

// ParseProtectedProjects reads the entries of a list, in any order, and takes the slice over. It
// refuses an entry that is neither a project key nor a LoginEntry, a second LoginEntry, and, beside a
// LoginEntry, more than CopyProtectedProjectsMax keys over all entries.
func ParseProtectedProjects(entries []string) (ProtectedProjects, error) {
	var login LoginEntry
	for _, entry := range entries {
		switch {
		case projectKeyPattern.MatchString(entry):
		case entry == "" || !LoginEntry(entry).Valid():
			return ProtectedProjects{}, errors.New("an entry is neither a project key nor a login entry")
		case login != "":
			return ProtectedProjects{}, errors.New("the list has two login entries")
		default:
			login = LoginEntry(entry)
		}
	}
	if login == "" {
		return ProtectedProjects{Projects: entries}, nil
	}
	projects := slices.DeleteFunc(entries, func(entry string) bool { return entry == string(login) })
	if len(projects)+len(login.keys()) > CopyProtectedProjectsMax {
		return ProtectedProjects{}, fmt.Errorf("the list has more than %d keys", CopyProtectedProjectsMax)
	}
	return ProtectedProjects{Projects: projects, Login: login}, nil
}

func (p ProtectedProjects) entries() []string {
	if p.Login == "" {
		return p.Projects
	}
	return append(slices.Clone(p.Projects), string(p.Login))
}

func readProtectedProjects(r *recordReader, key string, max int) ProtectedProjects {
	entries := readSorted(r, key, max+1, func(entry string) bool {
		return projectKeyPattern.MatchString(entry) || strings.HasPrefix(entry, CopyLoginProjectsPrefix)
	})
	protected, err := ParseProtectedProjects(entries)
	switch {
	case err != nil:
		r.fail("%s: %v", key, err)
	case len(protected.Projects) > max:
		r.fail("%s holds more than %d keys", key, max)
	}
	return protected
}
