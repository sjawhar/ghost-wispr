package commitid

import (
	"strconv"
	"strings"

	"github.com/sjawhar/envoy/internal/contracts"
)

// EitherCasePattern returns an embeddable regexp expression for a whole hexadecimal object ID in
// either letter case. It adds no capture groups. The caller supplies anchors.
func EitherCasePattern() string {
	var pattern strings.Builder
	pattern.WriteString("(?:")
	for i, format := range contracts.CommitIDFormats {
		if i != 0 {
			pattern.WriteByte('|')
		}
		pattern.WriteString("[0-9a-fA-F]{")
		pattern.WriteString(strconv.Itoa(format.HexLength))
		pattern.WriteByte('}')
	}
	pattern.WriteByte(')')
	return pattern.String()
}

// AbbreviatedPattern returns an embeddable regexp expression for hexadecimal object IDs in either
// letter case, from minLength digits through the longest canonical format's whole length. It adds no
// capture groups. The caller supplies anchors. minLength must be positive and no greater than that
// whole length.
func AbbreviatedPattern(minLength int) string {
	maxLength := 0
	for _, format := range contracts.CommitIDFormats {
		maxLength = max(maxLength, format.HexLength)
	}
	return "[0-9a-fA-F]{" + strconv.Itoa(minLength) + "," + strconv.Itoa(maxLength) + "}"
}
