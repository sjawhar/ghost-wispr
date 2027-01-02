package oauthwire

const (
	SubjectTokenTypeRegisteredSession = "urn:envoy:params:oauth:token-type:registered-session"

	ProjectScopeDelegated = "delegated"

	DelegationActorNotADaemon        = "DELEGATION_ACTOR_NOT_A_DAEMON"
	DelegationSubjectNotRegistered   = "DELEGATION_SUBJECT_NOT_REGISTERED"
	DelegationSubjectEvidenceMissing = "DELEGATION_SUBJECT_EVIDENCE_MISSING"
	DelegationSubjectIssuerNotNamed  = "DELEGATION_SUBJECT_ISSUER_NOT_NAMED"
	DelegationSubjectAccountUnlisted = "DELEGATION_SUBJECT_ACCOUNT_UNLISTED"
	DelegationSubjectProjectMismatch = "DELEGATION_SUBJECT_PROJECT_MISMATCH"
	DelegationSubjectNameHeld        = "DELEGATION_SUBJECT_NAME_HELD"
	DelegationSubjectHeld            = "DELEGATION_SUBJECT_HELD"
	DelegationSubjectProjectUnseen   = "DELEGATION_SUBJECT_PROJECT_UNSEEN"
	DelegationSubjectSessionMismatch = "DELEGATION_SUBJECT_SESSION_MISMATCH"
	DelegationRequestInvalid         = "DELEGATION_REQUEST_INVALID"
)
