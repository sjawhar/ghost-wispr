package native

import "slices"

// SessionCallRefusals is every code with which this release answers a session's call.
func SessionCallRefusals() []string { return slices.Clone(sessionCallRefusals) }

// SessionRefuseStatuses is every status of a refusal's answer.
func SessionRefuseStatuses() []string { return slices.Clone(sessionRefuseStatuses) }

// SessionListStatuses is every status of a list's answer.
func SessionListStatuses() []string { return slices.Clone(sessionListStatuses) }
