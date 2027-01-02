package contracts

import (
	"strings"

	"github.com/sjawhar/envoy/listenerwire/native"
)

// The per-session forms are listenerwire/native's, named here as well.
type (
	// PerSessionFormKind is native.PerSessionFormKind.
	PerSessionFormKind = native.PerSessionFormKind
	// PerSessionForm is native.PerSessionForm.
	PerSessionForm = native.PerSessionForm
)

const (
	// PerSessionFormDispatch is native.PerSessionFormDispatch.
	PerSessionFormDispatch = native.PerSessionFormDispatch
	// PerSessionFormMergeState is native.PerSessionFormMergeState.
	PerSessionFormMergeState = native.PerSessionFormMergeState
	// PerSessionFormBrokerWake is native.PerSessionFormBrokerWake.
	PerSessionFormBrokerWake = native.PerSessionFormBrokerWake
	// PerSessionFormNotice is native.PerSessionFormNotice.
	PerSessionFormNotice = native.PerSessionFormNotice
)

// PerSessionFormOf is native.PerSessionFormOf.
func PerSessionFormOf(subject string) (PerSessionForm, bool) { return native.PerSessionFormOf(subject) }

// PerSessionFormPrefixes is native.PerSessionFormPrefixes.
func PerSessionFormPrefixes() []string { return native.PerSessionFormPrefixes() }

// UnderPerSessionFormPrefix is native.UnderPerSessionFormPrefix.
func UnderPerSessionFormPrefix(subject string) bool { return native.UnderPerSessionFormPrefix(subject) }

// DispatchFormFor reports whether subject is Dispatch's form for session, under any project.
func DispatchFormFor(subject, session string) bool {
	form, ok := PerSessionFormOf(subject)
	return ok && form.Kind == PerSessionFormDispatch && form.Session == session
}

// DispatchSessionCopyNames chooses the stored subject and envelope topic of a copy that Dispatch
// addresses to one session. With an empty project, both are the session's three-token agent
// subject. With a project (or NoProject for an event of none), subject is Dispatch's per-session
// form (native.DispatchAgentSubject) and topic is the project-keyed agent subject; a session or
// project that the form cannot name keeps the three-token agent subject for both and returns the
// error that says why.
func DispatchSessionCopyNames(project, session string) (subject, topic string, err error) {
	agent := LegacyAgentSubject(session)
	if project == "" {
		return agent, agent, nil
	}
	form, err := native.DispatchAgentSubject(project, session)
	if err != nil {
		return agent, agent, err
	}
	return form, AgentSubject(project, session), nil
}

// SubjectSession returns the session that an agent subject or a per-session form names, and "" for every
// other subject.
func SubjectSession(subject string) string {
	if form, ok := PerSessionFormOf(subject); ok {
		return form.Session
	}
	rest, agent := strings.CutPrefix(subject, AgentTopicPrefix)
	if !agent {
		return ""
	}
	if _, target, scoped := strings.Cut(rest, "."); scoped {
		return target
	}
	return rest
}
