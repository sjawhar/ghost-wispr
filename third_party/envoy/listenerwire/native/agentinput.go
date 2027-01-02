package native

import (
	"fmt"
	"slices"
	"strings"
)

type AgentInput struct {
	Token   string
	Project string
	Session string
	Kind    string
	Version string
}

type AgentInputParse struct {
	Class  string
	Input  AgentInput
	Reason string
}

func AgentInputSubject(token, sid, kind string) (string, error) {
	if _, ok := legionTokenProject(token); !ok {
		return "", fmt.Errorf("native: %q is not a token that names a project", token)
	}
	if err := checkNativeSessionID(sid); err != nil {
		return "", err
	}
	if !slices.Contains(agentInputKinds, kind) {
		return "", fmt.Errorf("native: %q is not an agent-input kind", kind)
	}
	return legionTopicPrefix + token + "." + AgentInputSegment + "." + AgentInputVersion + "." + sid + "." + kind, nil
}

func ParseAgentInputSubject(subject string) AgentInputParse {
	if !strings.HasPrefix(subject, legionTopicPrefix) {
		return AgentInputParse{Class: AgentInputOutside}
	}
	tokens := strings.Split(subject, ".")
	if len(tokens) < 5 || tokens[3] != AgentInputSegment {
		return AgentInputParse{Class: AgentInputOutside}
	}
	malformed := func(reason string) AgentInputParse {
		return AgentInputParse{Class: AgentInputMalformed, Reason: reason}
	}
	token := tokens[2]
	switch token {
	case "":
		return malformed(AgentInputMalformedEmptyToken)
	case "*", ">":
		return malformed(AgentInputMalformedWildcardToken)
	case noProject:
		return malformed(AgentInputMalformedProjectLessToken)
	}
	project, ok := legionTokenProject(token)
	if !ok {
		return malformed(AgentInputMalformedTokenNamesNoProject)
	}
	rest := tokens[4:]
	if len(rest) != 3 {
		return malformed(AgentInputMalformedTokenCount)
	}
	version, session, kind := rest[0], rest[1], rest[2]
	switch {
	case version != AgentInputVersion:
		return malformed(AgentInputMalformedUnsupportedVersion)
	case !ValidNativeSessionID(session):
		return malformed(AgentInputMalformedInvalidSession)
	case !slices.Contains(agentInputKinds, kind):
		return malformed(AgentInputMalformedUnknownKind)
	}
	return AgentInputParse{Class: AgentInputInFamily, Input: AgentInput{
		Token: token, Project: project, Session: session, Kind: kind, Version: version,
	}}
}

type Origin struct {
	Subject    string
	Project    string
	AgentInput *AgentInput
}

type AgentInputRefusal struct {
	Case string
}

func (r *AgentInputRefusal) Error() string {
	return AgentInputRefused + ": " + r.Case
}

func ReadOrigin(mailboxSubject, originSubject, originProject, session string) (Origin, error) {
	parsed := ParseAgentInputSubject(originSubject)
	refused := func(refusal string) (Origin, error) {
		return Origin{}, &AgentInputRefusal{Case: refusal}
	}
	switch {
	case parsed.Class == AgentInputOutside:
		return Origin{Subject: originSubject, Project: originProject}, nil
	case strings.HasPrefix(mailboxSubject, RoleMailboxPrefix):
		return refused(AgentInputRefusalRoleMailbox)
	case parsed.Class == AgentInputMalformed:
		if parsed.Reason == AgentInputMalformedUnsupportedVersion || parsed.Reason == AgentInputMalformedUnknownKind {
			return refused(AgentInputRefusalUnsupportedVersionOrKind)
		}
		return refused(AgentInputRefusalMalformed)
	case parsed.Input.Session != session:
		return refused(AgentInputRefusalOtherSession)
	case parsed.Input.Project != originProject:
		return refused(AgentInputRefusalProjectMismatch)
	}
	input := parsed.Input
	return Origin{Subject: originSubject, Project: originProject, AgentInput: &input}, nil
}
