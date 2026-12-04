package tools

import (
	"strings"

	ghostwispr "github.com/sjawhar/ghost-wispr"
)

var wisprHelp = readmeSection(ghostwispr.README, "Meeting voice")

// readmeSection returns the level-two README section title names, including
// any deeper headings, through the next level-two heading.
func readmeSection(readme, title string) string {
	heading := "## " + title + "\n"
	start := strings.Index(readme, heading)
	if start < 0 {
		return ""
	}
	rest := readme[start:]
	if end := strings.Index(rest[len(heading):], "\n## "); end >= 0 {
		rest = rest[:len(heading)+end+1]
	}
	return strings.TrimSpace(rest)
}
