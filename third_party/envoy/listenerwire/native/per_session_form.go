package native

import (
	"slices"
	"strings"
)

// PerSessionFormKind names one of the four per-session forms.
type PerSessionFormKind string

const (
	// PerSessionFormDispatch is Dispatch's form, DispatchAgentSubject.
	PerSessionFormDispatch PerSessionFormKind = "dispatch"
	// PerSessionFormMergeState is the merge-state copy, MergeStateSubject.
	PerSessionFormMergeState PerSessionFormKind = "merge_state"
	// PerSessionFormBrokerWake is the secrets broker's wake, BrokerWakeSubject.
	PerSessionFormBrokerWake PerSessionFormKind = "broker_wake"
	// PerSessionFormNotice is Envoy's notice to a session, NoticeSubject.
	PerSessionFormNotice PerSessionFormKind = "notice"
)

// PerSessionForm is the form a subject is and the session it names.
type PerSessionForm struct {
	Kind    PerSessionFormKind
	Session string
}

type perSessionFormRule struct {
	kind          PerSessionFormKind
	prefix        string
	before, after string
	session       func(subject string) (string, bool)
}

var perSessionForms = []perSessionFormRule{
	{PerSessionFormDispatch, DispatchAgentPrefix, "*.", "", func(subject string) (string, bool) {
		_, sid, ok := ParseDispatchAgentSubject(subject)
		return sid, ok
	}},
	{PerSessionFormMergeState, GithubMergeStatePrefix, "", ".>", func(subject string) (string, bool) {
		_, _, _, sid, ok := ParseMergeStateSubject(subject)
		return sid, ok
	}},
	{PerSessionFormBrokerWake, BrokerWakePrefix, "", "", ParseBrokerWakeSubject},
	{PerSessionFormNotice, NoticePrefix, "*.", "", func(subject string) (string, bool) {
		_, sid, ok := ParseNoticeSubject(subject)
		return sid, ok
	}},
}

// PerSessionFormOf reports which of the four per-session forms subject is and the session it
// names. It reports false for every other subject, including one under a form's prefix that is
// not well formed.
func PerSessionFormOf(subject string) (PerSessionForm, bool) {
	for _, form := range perSessionForms {
		if sid, ok := form.session(subject); ok {
			return PerSessionForm{Kind: form.kind, Session: sid}, true
		}
	}
	return PerSessionForm{}, false
}

// PerSessionFormFilters is the filter subject of each per-session form that carries the copies of
// session sid, under any project or repository.
func PerSessionFormFilters(sid string) []string {
	filters := make([]string, 0, len(perSessionForms))
	for _, form := range perSessionForms {
		filters = append(filters, form.prefix+form.before+sid+form.after)
	}
	return filters
}

// PerSessionFormPrefixes is the prefix of each per-session form. A subject under one can still be
// malformed: PerSessionFormOf decides.
func PerSessionFormPrefixes() []string {
	prefixes := make([]string, 0, len(perSessionForms))
	for _, form := range perSessionForms {
		prefixes = append(prefixes, form.prefix)
	}
	return prefixes
}

// UnderPerSessionFormPrefix reports whether subject is under a form's prefix, well formed or not;
// one that PerSessionFormOf refuses names no session, so no session owns it.
func UnderPerSessionFormPrefix(subject string) bool {
	return slices.ContainsFunc(perSessionForms, func(form perSessionFormRule) bool { return strings.HasPrefix(subject, form.prefix) })
}
