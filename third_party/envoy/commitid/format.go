package commitid

import "github.com/sjawhar/envoy/internal/contracts"

// SHA1 and SHA256 are git's names of its object formats, as git's --object-format takes them.
const (
	SHA1   = contracts.CommitIDSHA1
	SHA256 = contracts.CommitIDSHA256
)

// FormatName returns the name of the object format of the whole object id, or "" for any text that
// Valid refuses.
func FormatName(id string) string {
	if !Valid(id) {
		return ""
	}
	for _, format := range contracts.CommitIDFormats {
		if len(id) == format.HexLength {
			return format.Name
		}
	}
	return ""
}

// HexLength returns the hexadecimal width of a supported Git object format.
func HexLength(name string) (int, bool) {
	for _, format := range contracts.CommitIDFormats {
		if format.Name == name {
			return format.HexLength, true
		}
	}
	return 0, false
}
