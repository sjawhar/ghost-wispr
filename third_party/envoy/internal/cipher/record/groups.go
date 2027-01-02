package record

import (
	"errors"
	"fmt"
	"strings"
)

const GroupPrefix = "group:"

func GroupOf(approver string) (address string, ok bool) {
	address, ok = strings.CutPrefix(approver, GroupPrefix)
	if !ok || address == "" {
		return "", false
	}
	return address, true
}

type Groups interface {
	Membership(group, login string) (listed, fresh bool)
}

type Directory interface {
	Groups
	GroupsOf(login string) []string
	GroupsListing(login string) []string
	Want(groups []string)
}

func GroupStanding(groups Groups, approver, login string) (group string, listed, fresh, ok bool) {
	group, ok = GroupOf(CanonicalLogin(approver))
	if !ok || groups == nil {
		return group, false, false, ok
	}
	login = CanonicalLogin(login)
	listed, fresh = groups.Membership(group, login)
	return group, listed && login != "", fresh, true
}

func GroupAdmits(groups Groups, approver, login string) bool {
	_, listed, fresh, ok := GroupStanding(groups, approver, login)
	return ok && listed && fresh
}

func CheckDecider(kind, approver, service, login string, groups Groups) error {
	login, approver = CanonicalLogin(login), CanonicalLogin(approver)
	_, judge := JudgeLogin(login)
	switch {
	case login == "" || login == AnyoneApprover || judge:
		return ErrNotApprover
	case kind == KindLauncherCredential && service != "":
		return nil
	case kind == KindAgentSecret && approver == AnyoneApprover:
		return nil
	}
	if group, listed, fresh, ok := GroupStanding(groups, approver, login); ok {
		if kind != KindAgentSecret {
			return ErrNotApprover
		}
		if listed && fresh {
			return nil
		}
		return ApproverNotAdmittedError{Group: group, Login: login, Fresh: fresh}
	}
	if login == approver {
		return nil
	}
	return ErrNotApprover
}

var ErrApproverNotAdmittedNow = errors.New("the group that approved this grant cannot say its decider is a member now")

type ApproverNotAdmittedError struct {
	Group, Login string
	Fresh        bool
}

func (e ApproverNotAdmittedError) Error() string {
	if e.Fresh {
		return fmt.Sprintf("decided by %q, who is not a member of %s now", e.Login, e.Group)
	}
	return fmt.Sprintf("decided by %q as a member of %s, whose members were not read in the last two hours", e.Login, e.Group)
}

func (e ApproverNotAdmittedError) Is(target error) bool {
	return target == ErrApproverNotAdmittedNow && !e.Fresh
}
