package native

import (
	"regexp"
	"strconv"
)

// RolePassReadSubject is the subject on which the role service asks a listener who holds a role that
// the listener serves, in the listeners' queue RolePassQueue. The question is a RolePassRead, and the
// answer a RoleLeaseRead.
const RolePassReadSubject = "envoy.roles.v1.pass.read"

// RoleGroupNumberHeader names, on a call that the listener or the role service passes on, the number
// of the group's record by which it was passed on (RoleGroupState.Number). A receiver that knows a
// lower number reads the record again at once. It never takes the number for one that it has read,
// since a false one would stop the group. ParseRoleGroupNumber reads it.
const RoleGroupNumberHeader = "Envoy-Role-Group-Number"

// RolePassRead asks a listener who holds a role. Caller is the caller that the role service verified,
// as in a RolePassRequest: the listener's answer hides a holder that Caller may not see.
type RolePassRead struct {
	Role    string
	Project string
	Caller  VerifiedDelegatedCaller
}

// DecodeRolePassRead decodes a question who holds a role. It ignores a key that it does not know, so
// that a neighbouring release may add one, and refuses a missing or wrong value.
func DecodeRolePassRead(raw []byte) (RolePassRead, error) {
	r := readRolePass("role pass read", raw)
	r.keys([]string{"role", "project", "caller"})
	var question RolePassRead
	question.Role, question.Project = r.roleName()
	question.Caller = readPassedCaller(r)
	if err := r.failed(); err != nil {
		return RolePassRead{}, err
	}
	return question, nil
}

// EncodeRolePassRead encodes a question that DecodeRolePassRead takes back.
func EncodeRolePassRead(question RolePassRead) ([]byte, error) {
	if err := checkRoleCallerText(question.Caller); err != nil {
		return nil, err
	}
	return checkedRoleRecord(map[string]any{
		"protocol": rolePassProtocol,
		"role":     question.Role,
		"project":  question.Project,
		"caller":   question.Caller,
	}, DecodeRolePassRead, question.Role, question.Project)
}

var roleGroupNumber = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,15})$`)

// ParseRoleGroupNumber reads the value of RoleGroupNumberHeader, which is the number in plain decimal
// digits, and false for a value that names no number.
func ParseRoleGroupNumber(text string) (uint64, bool) {
	number, err := strconv.ParseUint(text, 10, 64)
	if err != nil || !roleGroupNumber.MatchString(text) || number > JSONSequenceMax {
		return 0, false
	}
	return number, true
}
