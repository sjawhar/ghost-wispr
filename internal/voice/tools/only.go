package tools

import "slices"

// Only leaves the voice the functions named, and returns the names the set
// has no function for. It comes before the voice is given the set.
func (s *Set) Only(names []string) (missing []string) {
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
