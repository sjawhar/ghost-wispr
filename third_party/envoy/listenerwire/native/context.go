package native

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The zero value names no owner and no generation on purpose, so Check refuses it: only
// NewContextAuthority makes an authority.
type ContextAuthority struct {
	scope             string
	readOnly          bool
	projects          []string
	owner             string
	bindingGeneration uint64
	onBehalfOf        string
	member            string
	made              bool
}

// NewContextAuthority makes an authority. An empty owner or member is none.
func NewContextAuthority(scope string, readOnly bool, projects []string, owner string, bindingGeneration uint64, onBehalfOf, member string) ContextAuthority {
	return ContextAuthority{scope: scope, readOnly: readOnly, projects: slices.Clone(projects), owner: owner, bindingGeneration: bindingGeneration, onBehalfOf: onBehalfOf, member: member, made: true}
}

func (a ContextAuthority) Scope() string { return a.scope }

func (a ContextAuthority) ReadOnly() bool { return a.readOnly }

func (a ContextAuthority) Projects() []string { return slices.Clone(a.projects) }

func (a ContextAuthority) Owner() string { return a.owner }

func (a ContextAuthority) BindingGeneration() uint64 { return a.bindingGeneration }

func (a ContextAuthority) OnBehalfOf() string { return a.onBehalfOf }

func ValidContextOwner(owner string) bool {
	return contextOwnerPattern.MatchString(owner)
}

var onBehalfOfRule = "1 to " + strconv.Itoa(TokenAnswerOnBehalfOfMaxBytes) + " bytes of visible ASCII"

// ValidOnBehalfOf reports whether text has the form of who stands behind a session or a service.
func ValidOnBehalfOf(text string) bool {
	return len(text) <= TokenAnswerOnBehalfOfMaxBytes && visibleASCII.MatchString(text)
}

func ContextID(sid string, a ContextAuthority) (string, error) {
	a.projects = slices.Compact(slices.Sorted(slices.Values(a.projects)))
	text, err := ContextText(sid, a)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(text)
	return hex.EncodeToString(sum[:]), nil
}

// Check refuses an unconstructed authority, invalid UTF-8, an invalid owner, on_behalf_of or member,
// or a binding generation that TypeScript cannot hold exactly. Its error names the rule and never the
// text that it refuses, since on_behalf_of is personal data and errors are logged.
func (a ContextAuthority) Check() error {
	switch {
	case !a.made:
		return errors.New("native: a context authority that NewContextAuthority did not make names no owner and binding generation")
	case a.owner != "" && !ValidContextOwner(a.owner):
		return fmt.Errorf("native: a context names an owner that is not 1 to %d bytes of [a-z0-9-]", ContextOwnerMaxBytes)
	case a.bindingGeneration > JSONSequenceMax:
		return fmt.Errorf("native: a context names binding generation %d, past %d", a.bindingGeneration, uint64(JSONSequenceMax))
	case !ValidOnBehalfOf(a.onBehalfOf):
		return fmt.Errorf("native: a context names an on_behalf_of that is not %s", onBehalfOfRule)
	case a.member != "" && !slices.Contains(tokenMembers, a.member):
		return fmt.Errorf("native: a context names a member that is neither %s", strings.Join(tokenMembers, " nor "))
	case !utf8.ValidString(a.scope):
		return errors.New("native: a context names a scope that is not UTF-8")
	}
	for _, project := range a.projects {
		if !utf8.ValidString(project) {
			return errors.New("native: a context names a project that is not UTF-8")
		}
	}
	return nil
}

// ContextText is the JSON array of a with its projects as they stand; ContextID sorts them and names
// each once before it hashes that array. The member is the last element, and only an authority that has
// one gets it.
func ContextText(sid string, a ContextAuthority) ([]byte, error) {
	if err := a.Check(); err != nil {
		return nil, err
	}
	if !utf8.ValidString(sid) {
		return nil, fmt.Errorf("native: a context names text that is not UTF-8: %q", sid)
	}
	text := []byte{'['}
	text = appendJSONString(text, ContextDomain)
	text = append(text, ',')
	text = appendJSONString(text, sid)
	text = append(text, ',')
	text = appendJSONString(text, a.scope)
	text = append(text, ',')
	text = strconv.AppendBool(text, a.readOnly)
	text = append(text, ',', '[')
	for i, project := range a.projects {
		if i > 0 {
			text = append(text, ',')
		}
		text = appendJSONString(text, project)
	}
	text = append(text, ']', ',')
	text = appendJSONString(text, a.owner)
	text = append(text, ',')
	text = strconv.AppendUint(text, a.bindingGeneration, 10)
	text = append(text, ',')
	text = appendJSONString(text, a.onBehalfOf)
	if a.member != "" {
		text = append(text, ',')
		text = appendJSONString(text, a.member)
	}
	return append(text, ']'), nil
}
