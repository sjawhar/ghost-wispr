package native

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
)

const notCanonical = "not the one text of what it holds"

// TokenAnswer is the authority of a session's token: the object that the broker writes into the
// token's answer and into its introspection. ContextID hashes all of it but ApproveOnly. Projects
// holds each project key once, in the order of their bytes. Owner is "" where the session has none,
// and its text then has no owner. BindingGeneration is 0 where the session has no binding.
//
// OnBehalfOf is who stands behind the token: person:<person>, service:<service>,
// consented:<person>:<sign-in>, or RoleServiceOnBehalfOf for a program that sends as itself. It is
// one opaque text, which a reader only compares, and personal data, which no log line, metric or
// error holds.
//
// Member says whether the person behind the token sees every public project (TokenMemberFull) or only
// the projects that name them (TokenMemberLimited). It is "" where the token's request did not ask for
// it or where nobody can tell, and a reader then takes the person for limited; the text then has no
// member. The word is what the auth service found about the person when it gave the token, and it stands
// until the token ends: when it expires, or as soon as Dispatch tells the auth service that the person
// became limited.
//
// Its text is one JSON object with no white space, with the members scope, read_only, approve_only,
// projects, owner, binding_generation, on_behalf_of and member in this order. One authority has one
// text.
type TokenAnswer struct {
	Scope             string
	ReadOnly          bool
	ApproveOnly       bool
	Projects          []string
	Owner             string
	BindingGeneration uint64
	OnBehalfOf        string
	Member            string
}

// Authority is the part of a that a context id binds.
func (a TokenAnswer) Authority() ContextAuthority {
	return NewContextAuthority(a.Scope, a.ReadOnly, a.Projects, a.Owner, a.BindingGeneration, a.OnBehalfOf, a.Member)
}

// ContextID is the id of the authorization context that a gives session sid. ApproveOnly is no
// input of it.
func (a TokenAnswer) ContextID(sid string) (string, error) {
	return ContextID(sid, a.Authority())
}

// MarshalJSON writes a as EncodeTokenAnswer does.
func (a TokenAnswer) MarshalJSON() ([]byte, error) {
	return EncodeTokenAnswer(a)
}

// UnmarshalJSON reads the members that DecodeTokenAnswer reads, by their values: it is for an
// authority inside another text, such as the answer to a sign-in, whose escapes, white space and
// order are the matter of the program that wrote it. It refuses a missing, unknown, doubled or
// malformed member.
func (a *TokenAnswer) UnmarshalJSON(data []byte) error {
	r := readRecord("token answer", data, 0)
	read := readTokenAnswer(r)
	if r.failed() == nil {
		if name, doubled := doubledMember(data); doubled {
			r.fail("field %s stands twice", name)
		}
	}
	if err := r.failed(); err != nil {
		return err
	}
	*a = read
	return nil
}

func doubledMember(object []byte) (string, bool) {
	decoder := json.NewDecoder(bytes.NewReader(object))
	_, _ = decoder.Token()
	seen := map[string]bool{}
	for decoder.More() {
		token, _ := decoder.Token()
		name, _ := token.(string)
		if seen[name] {
			return name, true
		}
		seen[name] = true
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			break
		}
	}
	return "", false
}

func appendTokenAnswer(dst []byte, a TokenAnswer) []byte {
	dst = append(dst, `{"scope":`...)
	dst = appendJSONString(dst, a.Scope)
	dst = append(dst, `,"read_only":`...)
	dst = strconv.AppendBool(dst, a.ReadOnly)
	dst = append(dst, `,"approve_only":`...)
	dst = strconv.AppendBool(dst, a.ApproveOnly)
	dst = append(dst, `,"projects":[`...)
	for i, project := range a.Projects {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, project)
	}
	dst = append(dst, ']')
	if a.Owner != "" {
		dst = append(dst, `,"owner":`...)
		dst = appendJSONString(dst, a.Owner)
	}
	dst = append(dst, `,"binding_generation":`...)
	dst = strconv.AppendUint(dst, a.BindingGeneration, 10)
	dst = append(dst, `,"on_behalf_of":`...)
	dst = appendJSONString(dst, a.OnBehalfOf)
	if a.Member != "" {
		dst = append(dst, `,"member":`...)
		dst = appendJSONString(dst, a.Member)
	}
	return append(dst, '}')
}

// EncodeTokenAnswer is the text of a, which DecodeTokenAnswer takes back. It refuses an answer that
// the decoder refuses, an unsorted project list among them.
func EncodeTokenAnswer(a TokenAnswer) ([]byte, error) {
	raw := appendTokenAnswer(nil, a)
	if _, err := DecodeTokenAnswer(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// DecodeTokenAnswer reads a token's authority. It refuses a missing, unknown or malformed member and
// any text but the one that EncodeTokenAnswer writes for what it holds.
func DecodeTokenAnswer(data []byte) (TokenAnswer, error) {
	r := readRecord("token answer", data, 0)
	a := readTokenAnswer(r)
	if r.failed() == nil && !bytes.Equal(appendTokenAnswer(make([]byte, 0, len(data)), a), data) {
		r.fail(notCanonical)
	}
	if err := r.failed(); err != nil {
		return TokenAnswer{}, err
	}
	return a, nil
}

func readTokenAnswer(r *recordReader) TokenAnswer {
	r.keys([]string{"scope", "read_only", "approve_only", "projects", "binding_generation", "on_behalf_of"}, "owner", "member")
	a := TokenAnswer{
		Scope:             r.visibleText("scope", TokenAnswerScopeMaxBytes, "a canonical scope"),
		ReadOnly:          r.boolean("read_only"),
		ApproveOnly:       r.boolean("approve_only"),
		Projects:          readProjects(r, "projects", math.MaxInt),
		BindingGeneration: r.integer("binding_generation", JSONSequenceMax),
		OnBehalfOf:        r.matching("on_behalf_of", ValidOnBehalfOf, onBehalfOfRule),
	}
	if r.has("owner") {
		a.Owner = r.matching("owner", ValidContextOwner, "a session's owner")
	}
	if r.has("member") {
		a.Member = readRoleWord(r, "member", tokenMembers)
	}
	return a
}

func readProjects(r *recordReader, key string, max int) []string {
	return readSorted(r, key, max, projectKeyPattern.MatchString)
}

func readSorted(r *recordReader, key string, max int, valid func(string) bool) []string {
	if r.failed() != nil {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(r.fields[key]))
	if open, _ := decoder.Token(); open != json.Delim('[') {
		r.fail("%s is not a list", key)
		return nil
	}
	items := []string{}
	for decoder.More() {
		var item string
		switch {
		case len(items) == max:
			r.fail("%s holds more than %d keys", key, max)
		case decoder.Decode(&item) != nil || !valid(item):
			r.fail("%s holds no project key", key)
		case len(items) > 0 && items[len(items)-1] >= item:
			r.fail("%s is not sorted and unique", key)
		}
		if r.failed() != nil {
			return nil
		}
		items = append(items, item)
	}
	return items
}
