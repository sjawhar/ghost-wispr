package tools

import "slices"

// Only leaves the voice the functions named, and returns the names the set
// has no function for. With no name, it has them all. It comes before the
// voice is given the set.
func (s *Set) Only(names []string) (missing []string) {
	if len(names) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.handlers {
		if !slices.Contains(names, name) {
			delete(s.handlers, name)
		}
	}
	for _, name := range names {
		if _, ok := s.handlers[name]; !ok {
			missing = append(missing, name)
		}
	}
	return missing
}
