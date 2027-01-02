package redact

import (
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
)

const (
	projectKey    = `[A-Z][A-Z0-9]{1,15}`
	sessionName   = `[a-z0-9][a-z0-9/_=,-]{0,63}`
	brokerSession = `legion-daemon:(?:` + projectKey + `|[a-z0-9_-]{1,39}/[a-z0-9_-]{1,40})|ci-results:` + repository + `/` + workflow
	fixedSession  = `(?:` + sessionName + `|` + brokerSession + `)`
	orSession     = " or "
	repository    = `[A-Za-z0-9._-]{1,39}/[A-Za-z0-9._-]{1,40}`
	workflow      = `\.github/workflows/[A-Za-z0-9._-]{1,40}`
	webAddress    = `https?://[A-Za-z0-9.-]{1,100}(?::[0-9]{1,5})?(?:/[A-Za-z0-9._~/-]{0,100})?`
)

var refusalSlots = map[string]string{
	"account":    `system:serviceaccount:[a-z0-9.-]{1,63}:[a-z0-9.-]{1,63}`,
	"audience":   webAddress + `|[a-z0-9][a-z0-9-]{0,62}`,
	"bytes":      `[0-9]{1,6}`,
	"days":       `[0-9]{1,4}`,
	"key":        projectKey,
	"keys":       projectKey + `(?: ` + projectKey + `){0,16}`,
	"list":       projectKey + `|public(?:,` + projectKey + `){0,16}`,
	"machine":    `[a-z0-9][a-z0-9-]{0,62}`,
	"machines":   `[a-z0-9*\[\]-]{1,63}`,
	"mailbox":    `[A-Za-z0-9._+-]{1,32}@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+`,
	"project":    `[a-z][a-z0-9-]{4,29}`,
	"ref":        `refs/[A-Za-z0-9._/-]{1,60}`,
	"refs":       `refs/[A-Za-z0-9._/*-]{1,60}(?:, refs/[A-Za-z0-9._/*-]{1,60}){0,9}`,
	"repository": repository,
	"session":    fixedSession,
	"sessions":   fixedSession + `(?:` + orSession + fixedSession + `){0,14}`,
	"url":        webAddress,
	"workflow":   workflow,
}

const (
	sessionHeld   = "The session name '{session}' belongs to another identity"
	untilExpiry   = " it until {days} days after the last token minted under it expires"
	ownName       = ". Ask under a name of your own."
	orOwnName     = ", or ask under a name of your own."
	noEntry       = "The subject token was refused: exchange: no entry lists this identity: "
	claimAbsent   = "The subject token was refused: exchange: the subject token carries no such claim: "
	badSession    = "The subject token was refused: exchange: the request names an unusable session: "
	otherProjects = "The subject token was refused: exchange: the request names projects other than the one its entry gives: "
	daemonOnly    = " a session that opens legion-daemon:, which only a Legion daemon's own entry fixes, so no request names one for itself."
	machineBad    = "The subject token was refused: exchange: the machine is not one the entry allows: {mailbox} presented a token minted "
	jobRun        = "a run of {repository} on {ref} ran a job written in {repository}/{workflow}@{ref}, "
)

var refusalTemplates = []string{
	"The Google account this token was minted for no longer holds {mailbox}: another account holds that address now, and the broker takes no sign-in of the account it replaced.",
	sessionHeld + ": the one the broker's configuration fixes it for" + ownName,
	sessionHeld + ": one the broker's configuration fixes it for, or one that has written under it within the last {days} days" + ownName,
	sessionHeld + " of {mailbox}: one of their Dispatch sign-ins, which holds" + untilExpiry + ". Trade under it with that sign-in" + orOwnName,
	sessionHeld + " of {mailbox}: their sign-in on a machine or their machine login, which holds" + untilExpiry + ". Trade under it as that identity" + orOwnName,
	sessionHeld + ": another person, who holds" + untilExpiry + ownName,
	sessionHeld + ": a machine's own Google identity, which holds" + untilExpiry + ". Trade under it as that machine, or as a person signed in on that machine with `agent-secrets login`" + orOwnName,
	sessionHeld + ": a machine's own Google identity, which holds" + untilExpiry + " and may not trade under it now" + ownName,
	sessionHeld + ": a Kubernetes service account's pods, which hold" + untilExpiry + ownName,
	sessionHeld + ": the instances of an OIDC issuer's workload account, which hold" + untilExpiry + ownName,
	sessionHeld + ": a GitHub Actions workflow, which holds" + untilExpiry + ownName,
	sessionHeld + ", which holds" + untilExpiry + ownName,
	"The session name '{session}' belongs to another daemon: a pod trades only under a session name the daemon that registered it holds.",
	"The session name '{session}' is bound to no daemon: a pod trades only under a session name the daemon that registered it holds.",
	"No registration says this pod may write under the session name '{session}'. A pod writes under a session name its deployment registered for it.",
	"Refused: this pod's registration for session '{session}' is bound to another key; a role trades only for its own session.",
	"Refused: this pod's registration for session '{session}' was released; a pod trades only under a registration its registrar has not released.",
	"A read trade makes or moves no launcher credential, so it cannot send launcher_credential=true. Trade for read without the parameter.",
	"Send envoy_member=true exactly once to ask for the word member of the token's rights.",
	"The subject token was refused: exchange: the entry fixes the session name its tokens carry: {account}'s tokens all name the session {sessions}, which every pod of it may use, so its pods are registered for no name.",
	"The subject token was refused: exchange: the request names a session the entry does not fix: {account}'s tokens name the session {sessions}.",
	"The subject token was refused: exchange: the request names no session and the entry fixes several: {account}'s tokens name the session {sessions}.",
	"The subject token was refused: exchange: the request names a session the entry does not fix: {mailbox}'s tokens name the session {session}.",
	"The subject token was refused: exchange: the request names a session the entry does not fix: {repository}/{workflow}'s tokens name the session {session}.",
	"The subject token was refused: exchange: the request names no session and the entry fixes none: {repository}/{workflow} is listed with no session of its own, so the request names one.",
	otherProjects + "{repository}/{workflow} writes the project {key} that its entry names, and the request named {keys}.",
	otherProjects + "{repository}/{workflow}'s entry gives its token the projects {list}, and the request named {key}, which that list does not name.",
	badSession + "the registration of {account} names" + daemonOnly,
	badSession + "{account} named" + daemonOnly,
	badSession + "{mailbox} named" + daemonOnly,
	badSession + "{repository}/{workflow} named" + daemonOnly,
	badSession + "{repository}/{workflow} named a session of {bytes} bytes; a session name is printable, carries no whitespace, '*' or '>', and is at most {bytes} bytes.",
	noEntry + "{repository} ran {repository}/{workflow}@{ref}, whose job is written in {repository}/{workflow}@{ref}; an entry lists the workflow a job runs in.",
	noEntry + "no entry lists the workflow {workflow} of {repository} on {ref}.",
	noEntry + jobRun + "and the result entry of that workflow takes it at {ref}: a copy at any other ref, the branch's own among them, is not the entry's workflow, since a push to that ref can change it.",
	noEntry + jobRun + "the workflow of a result entry of {repository}, and a result entry takes the runs of its own repository alone.",
	noEntry + "the deploy entry of {repository}/{workflow}@{ref} requires job_workflow_ref {repository}/{workflow}@{ref}.",
	"The subject token was refused: exchange: two entries list this identity: the result entries of the workflow {workflow} of {repository} under the ref patterns {refs} all match {ref}; list the workflow under patterns no ref matches two of.",
	claimAbsent + "the subject token's workflow_ref {repository}/{workflow}@{ref} is not {repository}/<path>@{ref}: its repository, the path of its workflow file and its ref.",
	claimAbsent + "the subject token carries no email claim, so it names no account (ask for it with format=full).",
	claimAbsent + "the actor token carries no email claim, so it names no machine (ask for it with format=full).",
	"The subject token was refused: exchange: the subject token carries no Compute Engine claims: {mailbox} presented a token carrying no Compute Engine identity, and its entry takes machines of the project {project} named {machines}.",
	machineBad + "in the project {project}, and its entry takes machines of {project}.",
	machineBad + "on the instance {machine}, and its entry takes the names {machines}.",
	"The subject token was refused: exchange: the person's token came with no machine acting for them: a person signs in on a machine, so the machine's own Google identity token is presented as the actor token (urn:envoy:params:oauth:token-type:machine-google-identity).",
	"The subject token was refused: the subject token was not minted for {audience}, which is the audience this broker accepts from {url}.",
}

var refusalForms = sync.OnceValue(func() []*regexp.Regexp {
	const before = `[A-Za-z_]{1,32}: ` +
		`|The request is missing a required parameter, includes an invalid parameter value, includes a parameter more than once, or is otherwise malformed\. ` +
		`|The provided authorization grant \(e\.g\., authorization code, resource owner credentials\) or refresh token is invalid, expired, revoked, does not match the redirection URI used in the authorization request, or was issued to another client\. `
	forms := make([]*regexp.Regexp, len(refusalTemplates))
	for i, template := range refusalTemplates {
		form := regexp.QuoteMeta(template)
		for name, slot := range refusalSlots {
			form = strings.ReplaceAll(form, `\{`+name+`\}`, "("+slot+")")
		}
		forms[i] = regexp.MustCompile("^(?:" + before + ")?" + form + "$")
	}
	return forms
})

func refusalPrints(text string) bool {
	for _, form := range refusalForms() {
		slots := form.FindStringSubmatch(text)
		if slots == nil {
			continue
		}
		for _, value := range slots[1:] {
			names := strings.Split(value, orSession)
			if slices.ContainsFunc(names, valueHoldsToken) {
				return (len(names) > 1 || plainNames.MatchString(value)) && plainWords(text)
			}
		}
		return true
	}
	return plainWords(text)
}

var plainNames = regexp.MustCompile(`^[a-z0-9/_-]+(?:,[a-z0-9/_-]+)+$`)

var uuidOrIPv4Host = regexp.MustCompile(`[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|^https?://[0-9]{1,3}(?:\.[0-9]{1,3}){3}(?::[0-9]{1,5})?`)

var clusterIssuer = regexp.MustCompile(`^https://container\.googleapis\.com/v1/projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/locations/[a-z][a-z0-9-]{0,28}[a-z0-9]/clusters/[a-z](?:[a-z0-9-]{0,38}[a-z0-9])?[.,;)]*$`)

func valueHoldsToken(value string) bool {
	rest, digits := uuidOrIPv4Host.ReplaceAllString(value, ""), 0
	for _, r := range rest {
		if unicode.IsNumber(r) {
			digits++
		}
	}
	return digits > 8 || (len(rest) > 100 && !clusterIssuer.MatchString(value)) || holdsToken(value)
}

func holdsToken(text string) bool {
	for run := range strings.FieldsFuncSeq(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
		if tokenSized(run) {
			return true
		}
	}
	return false
}

func tokenSized(word string) bool {
	return len(word) > 32 || len(word) > 12 && strings.ContainsFunc(word, unicode.IsLetter) && strings.ContainsFunc(word, unicode.IsNumber)
}
