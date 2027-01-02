package native

import (
	"cmp"
	"strconv"
	"strings"
)

// RoleClaimRequest asks for a role. An empty PreviousSessionID is an absent field. IfEpoch, the epoch that
// the caller saw, is a hard claim's alone: nil is a claim with no condition, and 0 is refused.
type RoleClaimRequest struct {
	Role              string
	Project           string
	ClientInstanceID  string
	Mode              string
	PreviousSessionID string
	IfEpoch           *uint64
}

// RoleClaimAnswer answers a claim: RoleClaimResultHeld with HolderEpoch, RoleClaimResultRefused with
// Reason, and with Holder where another session holds the role and the caller may see it, or
// RoleClaimResultUnavailable with RetryAfterMs. The encoder of this and of every other answer writes
// the fields of its result alone.
type RoleClaimAnswer struct {
	Result       string
	HolderEpoch  uint64
	Reason       string
	Holder       *RoleLeaseHolder
	RetryAfterMs uint64
}

// HeldRole names a role and the epoch under which the caller holds it.
type HeldRole struct {
	Role        string
	Project     string
	HolderEpoch uint64
}

// RoleCatchupRequest reads the mailbox of a held role. After is 0 for a read from the start, else the
// Next of the page before.
type RoleCatchupRequest struct {
	HeldRole
	After uint64
}

// RoleMailCopy is one copy of a role's mailbox. FirstAt is in milliseconds, and Body is the stored text.
type RoleMailCopy struct {
	Copy              string
	Seq               uint64
	FirstAt           uint64
	Repeat            bool
	PublicationDigest string
	OriginSubject     string
	OriginProject     string
	Body              string
}

// RoleCatchupAnswer answers a read: RoleCatchupResultPage with Next, More, GapAt (0 where the role has
// no gap) and Copies, RoleCatchupResultUnavailable with RetryAfterMs, or another result alone. Next is
// the After of the next request, and lies above this request's while More is true. It can lie above
// the last copy, and a page can be empty: the service passes over a copy that the caller may not see,
// and over one that it cannot write in this form.
type RoleCatchupAnswer struct {
	Result       string
	Next         uint64
	More         bool
	GapAt        uint64
	Copies       []RoleMailCopy
	RetryAfterMs uint64
}

// RoleReceiptRequest says that the holder has handled one copy.
type RoleReceiptRequest struct {
	HeldRole
	Copy string
	Seq  uint64
}

// RoleRefuseRequest says that the holder can never take one copy.
type RoleRefuseRequest struct {
	RoleReceiptRequest
	Reason DeadLetterReason
}

// RoleReleaseRequest gives a role up at once, or hands it back.
type RoleReleaseRequest struct {
	HeldRole
	Mode string
}

// RoleEndAnswer answers a receipt, a refusal or a release. RetryAfterMs is
// RoleEndResultUnavailable's alone.
type RoleEndAnswer struct {
	Result       string
	RetryAfterMs uint64
}

// RoleHoldersRequest reads the held roles of the groups that the service serves and of a group that moves
// away from it: the listener lists the roles of its own groups. A listener of some projects gets the
// roles of those projects alone. After is empty for the first page, else the Next of the page before.
type RoleHoldersRequest struct {
	After string
}

// RoleHeldBy is one held role with its holder.
type RoleHeldBy struct {
	HeldRole
	Session          string
	ClientInstanceID string
}

// RoleGroupState is who serves a group of roles, a RoleGroupSide, and the number of the record that
// says so, 0 for a record with none.
type RoleGroupState struct {
	Side   string
	Number uint64
}

// RoleHoldersAnswer answers a read of the holders: RoleHoldersResultPage with Holders, in the order of
// their projects and then of their roles, by their bytes, and with Next, empty on the last page, or
// RoleHoldersResultUnavailable with RetryAfterMs. Small and Rest are the states of the two groups, by
// which a reader tells two pages of different states apart. ListenerServesAll is true while the
// listener serves both, and false from the first moment of a move of either.
type RoleHoldersAnswer struct {
	Result            string
	Next              string
	ListenerServesAll bool
	Small             RoleGroupState
	Rest              RoleGroupState
	Holders           []RoleHeldBy
	RetryAfterMs      uint64
}

func roleCall() *markObject {
	return newMarkObject().number("protocol", RoleCallProtocol)
}

func roleCallAnswer(result string, retryAfterMs uint64) *markObject {
	o := roleCall().text("result", result)
	if result == RoleEndResultUnavailable {
		o.number("retry_after_ms", retryAfterMs)
	}
	return o
}

func heldRoleCall(h HeldRole) *markObject {
	return roleCall().text("role", h.Role).text("project", h.Project).number("holder_epoch", h.HolderEpoch)
}

func roleReceiptCall(r RoleReceiptRequest) *markObject {
	return heldRoleCall(r.HeldRole).text("copy", r.Copy).number("seq", r.Seq)
}

func readRoleCall(what string, raw []byte, required []string, optional ...string) *recordReader {
	r := readRecord(what, raw, 0)
	r.keys(append([]string{"protocol"}, required...), optional...)
	r.protocol(RoleCallProtocol)
	return r
}

func readRoleCallAnswer(what string, raw []byte, results []string) (r *recordReader, result string, retryAfterMs uint64) {
	r = readRecord(what, raw, 0)
	r.protocol(RoleCallProtocol)
	result = r.word("result", results)
	if result == RoleEndResultUnavailable {
		r.answerKeys("retry_after_ms")
		retryAfterMs = r.integerWithin("retry_after_ms", 1, JSONSequenceMax)
	}
	return r, result, retryAfterMs
}

func roleCallResult[T any](r *recordReader, value T) (T, error) {
	if err := r.failed(); err != nil {
		var none T
		return none, err
	}
	return value, nil
}

func (r *recordReader) answerKeys(fields ...string) {
	r.keys(append([]string{"protocol", "result"}, fields...))
}

func (r *recordReader) roleName() (role, project string) {
	if r.decode("role", &role, "a string") && r.decode("project", &project, "a string") {
		if _, err := RoleMailboxSubject(project, role); err != nil {
			r.fail("names no role mailbox: %v", err)
		}
	}
	return role, project
}

func (r *recordReader) heldRole() HeldRole {
	role, project := r.roleName()
	return HeldRole{Role: role, Project: project, HolderEpoch: r.integerWithin("holder_epoch", 1, JSONSequenceMax)}
}

func (r *recordReader) digest(key string) string {
	return r.matching(key, isDigestHex, "64 lowercase hexadecimal characters")
}

func (r *recordReader) roleReceipt() RoleReceiptRequest {
	return RoleReceiptRequest{HeldRole: r.heldRole(), Copy: r.digest("copy"), Seq: r.integerWithin("seq", 1, JSONSequenceMax)}
}

// DecodeRoleClaimRequest reads a claim.
func DecodeRoleClaimRequest(raw []byte) (RoleClaimRequest, error) {
	r := readRoleCall("role claim", raw, []string{"role", "project", "client_instance_id", "mode"}, "previous_session_id", "if_epoch")
	c := RoleClaimRequest{Mode: r.word("mode", roleClaimModes)}
	if c.Mode == RoleClaimModeSoft && r.has("if_epoch") {
		r.fail("a soft claim carries if_epoch")
	}
	c.Role, c.Project = r.roleName()
	c.ClientInstanceID = r.text("client_instance_id", PresenceClientInstanceIDMaxBytes, false)
	if r.has("previous_session_id") {
		c.PreviousSessionID = r.session("previous_session_id")
	}
	if r.has("if_epoch") {
		c.IfEpoch = new(r.integerWithin("if_epoch", 1, JSONSequenceMax))
	}
	return roleCallResult(r, c)
}

// EncodeRoleClaimRequest is the text of c, which DecodeRoleClaimRequest reads. This and every other
// encoder here refuses a value that its decoder refuses.
func EncodeRoleClaimRequest(c RoleClaimRequest) ([]byte, error) {
	o := roleCall().text("role", c.Role).text("project", c.Project).
		text("client_instance_id", c.ClientInstanceID).text("mode", c.Mode)
	if c.PreviousSessionID != "" {
		o.text("previous_session_id", c.PreviousSessionID)
	}
	if c.IfEpoch != nil {
		o.number("if_epoch", *c.IfEpoch)
	}
	return checked(o.bytes(), DecodeRoleClaimRequest)
}

// DecodeRoleClaimAnswer reads the answer of a claim.
func DecodeRoleClaimAnswer(raw []byte) (RoleClaimAnswer, error) {
	r, result, retry := readRoleCallAnswer("role claim answer", raw, roleClaimResults)
	a := RoleClaimAnswer{Result: result, RetryAfterMs: retry}
	switch result {
	case RoleClaimResultHeld:
		r.answerKeys("holder_epoch")
		a.HolderEpoch = r.integerWithin("holder_epoch", 1, JSONSequenceMax)
	case RoleClaimResultRefused:
		r.keys([]string{"protocol", "result", "reason"}, "holder")
		a.Reason = r.word("reason", roleClaimRefusals)
		if a.Reason == RoleClaimRefusalNotAllowed {
			r.answerKeys("reason")
		} else if r.has("holder") {
			a.Holder = readHolder(r)
		}
	}
	return roleCallResult(r, a)
}

// EncodeRoleClaimAnswer is the text of a.
func EncodeRoleClaimAnswer(a RoleClaimAnswer) ([]byte, error) {
	o := roleCallAnswer(a.Result, a.RetryAfterMs)
	switch a.Result {
	case RoleClaimResultHeld:
		o.number("holder_epoch", a.HolderEpoch)
	case RoleClaimResultRefused:
		o.text("reason", a.Reason)
		if a.Holder != nil {
			o.raw("holder", appendRoleLeaseHolder(nil, a.Holder))
		}
	}
	return checked(o.bytes(), DecodeRoleClaimAnswer)
}

// DecodeRoleCatchupRequest reads a read of a role's mailbox.
func DecodeRoleCatchupRequest(raw []byte) (RoleCatchupRequest, error) {
	r := readRoleCall("role catch-up", raw, []string{"role", "project", "holder_epoch", "after"})
	return roleCallResult(r, RoleCatchupRequest{HeldRole: r.heldRole(), After: r.integer("after", JSONSequenceMax)})
}

// EncodeRoleCatchupRequest is the text of c.
func EncodeRoleCatchupRequest(c RoleCatchupRequest) ([]byte, error) {
	return checked(heldRoleCall(c.HeldRole).number("after", c.After).bytes(), DecodeRoleCatchupRequest)
}

func (r *recordReader) roleCopy() RoleMailCopy {
	r.keys([]string{"copy", "seq", "first_at", "repeat", "publication_digest", "origin_subject", "origin_project", "body"})
	c := RoleMailCopy{
		Copy: r.digest("copy"), Seq: r.integerWithin("seq", 1, JSONSequenceMax),
		FirstAt: r.integerWithin("first_at", 1, JSONSequenceMax), Repeat: r.boolean("repeat"),
		PublicationDigest: r.digest("publication_digest"),
		OriginSubject:     r.matching("origin_subject", validOriginSubject, "a subject"),
		OriginProject:     r.matching("origin_project", validOriginProject, "a project key or empty"),
	}
	r.decode("body", &c.Body, "a string")
	return c
}

func (c RoleMailCopy) json() []byte {
	return newMarkObject().text("copy", c.Copy).number("seq", c.Seq).number("first_at", c.FirstAt).
		boolean("repeat", c.Repeat).text("publication_digest", c.PublicationDigest).
		text("origin_subject", c.OriginSubject).text("origin_project", c.OriginProject).text("body", c.Body).bytes()
}

// DecodeRoleCatchupAnswer reads the answer of a read.
func DecodeRoleCatchupAnswer(raw []byte) (RoleCatchupAnswer, error) {
	r, result, retry := readRoleCallAnswer("role catch-up answer", raw, roleCatchupResults)
	a := RoleCatchupAnswer{Result: result, RetryAfterMs: retry}
	if result != RoleCatchupResultPage {
		if result != RoleCatchupResultUnavailable {
			r.answerKeys()
		}
		return roleCallResult(r, a)
	}
	r.answerKeys("next", "more", "gap_at", "copies")
	a.Next = r.integer("next", JSONSequenceMax)
	a.More = r.boolean("more")
	if r.failed() == nil && !isJSONNull(r.fields["gap_at"]) {
		a.GapAt = r.integerWithin("gap_at", 1, JSONSequenceMax)
	}
	values := r.array("copies")
	if len(values) > RolePageMaxCopies {
		r.fail("%d copies, more than %d", len(values), RolePageMaxCopies)
	}
	a.Copies = make([]RoleMailCopy, 0, len(values))
	last := uint64(0)
	for i, value := range values {
		c := r.object("copy "+strconv.Itoa(i), value).roleCopy()
		if c.Seq <= last {
			r.fail("copy %d is not above the copy before it", i)
		}
		if r.failed() != nil {
			break
		}
		last = c.Seq
		a.Copies = append(a.Copies, c)
	}
	if a.Next < last {
		r.fail("next %d is below the last copy %d", a.Next, last)
	}
	if a.More && a.Next == 0 {
		r.fail("more beside a next of 0")
	}
	return roleCallResult(r, a)
}

// EncodeRoleCatchupAnswer is the text of a.
func EncodeRoleCatchupAnswer(a RoleCatchupAnswer) ([]byte, error) {
	o := roleCallAnswer(a.Result, a.RetryAfterMs)
	if a.Result == RoleCatchupResultPage {
		o.number("next", a.Next).boolean("more", a.More)
		if a.GapAt == 0 {
			o.raw("gap_at", []byte("null"))
		} else {
			o.number("gap_at", a.GapAt)
		}
		o.raw("copies", markList(a.Copies, RoleMailCopy.json))
	}
	return checked(o.bytes(), DecodeRoleCatchupAnswer)
}

// RolePageTake is how many of copies, from the first, one page of at most maxPayload bytes holds. Each
// copy counts at the longest text of its Seq, FirstAt and Repeat, so a copy that fits alone before it
// is stored fits alone in every later page.
func RolePageTake(copies []RoleMailCopy, maxPayload int) int {
	copies = copies[:min(len(copies), RolePageMaxCopies)]
	sizes := make([]int, len(copies))
	for i, c := range copies {
		sizes[i] = RolePageCopyBytes(c)
	}
	return pageTake(sizes, RolePageMetadataMaxBytes, maxPayload, len(sizes))
}

// RolePageCopyBytes is what c takes in a page, at the longest text of its Seq, FirstAt and Repeat. A
// page has a comma between two copies, and RolePageMetadataMaxBytes beside them at most.
func RolePageCopyBytes(c RoleMailCopy) int {
	c.Seq, c.FirstAt, c.Repeat = JSONSequenceMax, JSONSequenceMax, false
	return len(c.json())
}

// RoleCopyFitsPage reports whether c fits alone into a page of at most maxPayload bytes.
func RoleCopyFitsPage(c RoleMailCopy, maxPayload int) bool {
	return RolePageTake([]RoleMailCopy{c}, maxPayload) == 1
}

// DecodeRoleReceiptRequest reads a receipt.
func DecodeRoleReceiptRequest(raw []byte) (RoleReceiptRequest, error) {
	r := readRoleCall("role receipt", raw, []string{"role", "project", "holder_epoch", "copy", "seq"})
	return roleCallResult(r, r.roleReceipt())
}

// EncodeRoleReceiptRequest is the text of c.
func EncodeRoleReceiptRequest(c RoleReceiptRequest) ([]byte, error) {
	return checked(roleReceiptCall(c).bytes(), DecodeRoleReceiptRequest)
}

// DecodeRoleRefuseRequest reads a refusal.
func DecodeRoleRefuseRequest(raw []byte) (RoleRefuseRequest, error) {
	r := readRoleCall("role refusal", raw, []string{"role", "project", "holder_epoch", "copy", "seq", "reason"})
	return roleCallResult(r, RoleRefuseRequest{
		RoleReceiptRequest: r.roleReceipt(), Reason: r.object("reason", r.fields["reason"]).deadLetterReason(),
	})
}

// EncodeRoleRefuseRequest is the text of c.
func EncodeRoleRefuseRequest(c RoleRefuseRequest) ([]byte, error) {
	reason := newMarkObject().text("kind", c.Reason.Kind)
	if c.Reason.Case != "" {
		reason.text("case", c.Reason.Case)
	}
	return checked(roleReceiptCall(c.RoleReceiptRequest).raw("reason", reason.bytes()).bytes(), DecodeRoleRefuseRequest)
}

// DecodeRoleReleaseRequest reads a release.
func DecodeRoleReleaseRequest(raw []byte) (RoleReleaseRequest, error) {
	r := readRoleCall("role release", raw, []string{"role", "project", "holder_epoch", "mode"})
	return roleCallResult(r, RoleReleaseRequest{HeldRole: r.heldRole(), Mode: r.word("mode", roleReleaseModes)})
}

// EncodeRoleReleaseRequest is the text of c.
func EncodeRoleReleaseRequest(c RoleReleaseRequest) ([]byte, error) {
	return checked(heldRoleCall(c.HeldRole).text("mode", c.Mode).bytes(), DecodeRoleReleaseRequest)
}

// DecodeRoleEndAnswer reads the answer of a receipt, a refusal or a release.
func DecodeRoleEndAnswer(raw []byte) (RoleEndAnswer, error) {
	r, result, retry := readRoleCallAnswer("role end answer", raw, roleEndResults)
	if result != RoleEndResultUnavailable {
		r.answerKeys()
	}
	return roleCallResult(r, RoleEndAnswer{Result: result, RetryAfterMs: retry})
}

// EncodeRoleEndAnswer is the text of a.
func EncodeRoleEndAnswer(a RoleEndAnswer) ([]byte, error) {
	return checked(roleCallAnswer(a.Result, a.RetryAfterMs).bytes(), DecodeRoleEndAnswer)
}

func (r *recordReader) roleCursor(key string) string {
	if r.failed() != nil || isJSONNull(r.fields[key]) {
		return ""
	}
	return r.text(key, SubjectMaxBytes, true)
}

func (o *markObject) cursor(name, value string) *markObject {
	if value == "" {
		return o.raw(name, []byte("null"))
	}
	return o.text(name, value)
}

// DecodeRoleHoldersRequest reads a read of the holders.
func DecodeRoleHoldersRequest(raw []byte) (RoleHoldersRequest, error) {
	r := readRoleCall("role holders", raw, []string{"after"})
	return roleCallResult(r, RoleHoldersRequest{After: r.roleCursor("after")})
}

// EncodeRoleHoldersRequest is the text of c.
func EncodeRoleHoldersRequest(c RoleHoldersRequest) ([]byte, error) {
	return checked(roleCall().cursor("after", c.After).bytes(), DecodeRoleHoldersRequest)
}

func (r *recordReader) roleHeldBy() RoleHeldBy {
	r.keys([]string{"project", "role", "session", "client_instance_id", "holder_epoch"})
	return RoleHeldBy{
		HeldRole: r.heldRole(), Session: r.session("session"),
		ClientInstanceID: r.text("client_instance_id", PresenceClientInstanceIDMaxBytes, false),
	}
}

func (h RoleHeldBy) json() []byte {
	return newMarkObject().text("project", h.Project).text("role", h.Role).text("session", h.Session).
		text("client_instance_id", h.ClientInstanceID).number("holder_epoch", h.HolderEpoch).bytes()
}

func (r *recordReader) roleGroup(name string) RoleGroupState {
	g := r.object(name, r.fields[name])
	g.keys([]string{"side", "number"})
	return RoleGroupState{Side: g.word("side", roleGroupSides), Number: g.integer("number", JSONSequenceMax)}
}

func (g RoleGroupState) json() []byte {
	return newMarkObject().text("side", g.Side).number("number", g.Number).bytes()
}

// DecodeRoleHoldersAnswer reads the answer of a read of the holders.
func DecodeRoleHoldersAnswer(raw []byte) (RoleHoldersAnswer, error) {
	r, result, retry := readRoleCallAnswer("role holders answer", raw, roleHoldersResults)
	a := RoleHoldersAnswer{Result: result, RetryAfterMs: retry}
	if result == RoleHoldersResultPage {
		r.answerKeys("next", "listener_serves_all", "groups", "holders")
		a.Next = r.roleCursor("next")
		a.ListenerServesAll = r.boolean("listener_serves_all")
		groups := r.object("groups", r.fields["groups"])
		groups.keys([]string{"small", "rest"})
		a.Small, a.Rest = groups.roleGroup("small"), groups.roleGroup("rest")
		if a.ListenerServesAll != (a.Small.Side == RoleGroupSideListener && a.Rest.Side == RoleGroupSideListener) {
			r.fail("listener_serves_all is not what the groups say")
		}
		values := r.array("holders")
		a.Holders = make([]RoleHeldBy, 0, len(values))
		for i, value := range values {
			h := r.object("holder "+strconv.Itoa(i), value).roleHeldBy()
			if i > 0 && cmp.Or(strings.Compare(a.Holders[i-1].Project, h.Project), strings.Compare(a.Holders[i-1].Role, h.Role)) >= 0 {
				r.fail("holder %d is not after the holder before it", i)
			}
			a.Holders = append(a.Holders, h)
		}
		if a.Next != "" && len(values) == 0 {
			r.fail("a next beside no holder")
		}
	}
	return roleCallResult(r, a)
}

// EncodeRoleHoldersAnswer is the text of a.
func EncodeRoleHoldersAnswer(a RoleHoldersAnswer) ([]byte, error) {
	o := roleCallAnswer(a.Result, a.RetryAfterMs)
	if a.Result == RoleHoldersResultPage {
		o.cursor("next", a.Next).boolean("listener_serves_all", a.ListenerServesAll).
			raw("groups", newMarkObject().raw("small", a.Small.json()).raw("rest", a.Rest.json()).bytes()).
			raw("holders", markList(a.Holders, RoleHeldBy.json))
	}
	return checked(o.bytes(), DecodeRoleHoldersAnswer)
}
