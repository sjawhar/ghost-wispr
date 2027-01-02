package native

import "slices"

// ParseStoredCopy reads the headers of a stored entry. known is false for a kind of a later release: the entry can
// then be named and not read. Such an entry needs every number that a message has.
func ParseStoredCopy(lines map[string][]string) (header CopyHeader, known bool, err error) {
	header, err = ParseCopyHeader(lines)
	if err != nil {
		return CopyHeader{}, false, err
	}
	return header, slices.Contains(copyKindWords, header.Kind), nil
}
