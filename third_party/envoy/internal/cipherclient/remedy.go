package cipherclient

import "fmt"

type Failure int

const (
	FailureUnclassified Failure = iota
	FailureSignInRefused
	FailureNoSignIn
	FailureIdentityLapsed
	FailureIdentityStopped
	FailureNoMachineLogin
)

const MachineLoginCommand = "agent-secrets machine login"

func Hint(f Failure) string {
	switch f {
	case FailureSignInRefused, FailureNoSignIn:
		return "run: " + SignInCommand
	case FailureNoMachineLogin:
		return "run: " + MachineLoginCommand + ", and have a human approve it"
	case FailureIdentityLapsed:
		return "the helper's trade loop is trading this machine's identity for a new credential"
	case FailureIdentityStopped:
		return "the helper stopped trading this machine's identity, and its log gives the reason; restart agent-secrets-helper once that is fixed"
	default:
		return ""
	}
}

func WithHint(err error, f Failure) error {
	hint := Hint(f)
	if err == nil || hint == "" {
		return err
	}
	return fmt.Errorf("%w; %s", err, hint)
}

func Lapse(f Failure, at, left string) string {
	switch f {
	case FailureIdentityLapsed:
		return fmt.Sprintf("the helper's trade loop renews the launcher credential; without a trade it lapses at %s (in %s)", at, left)
	case FailureIdentityStopped:
		return fmt.Sprintf("nothing renews the launcher credential, which lapses at %s (in %s), and no session enrols under this machine's credential after that; %s", at, left, Hint(f))
	default:
		return fmt.Sprintf("the machine login renews itself; without a refresh it lapses at %s (in %s)", at, left)
	}
}
