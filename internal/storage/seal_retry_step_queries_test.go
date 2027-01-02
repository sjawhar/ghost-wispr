package storage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sealStepDB runs the seal-retry step's database helper (seal_db in
// deploy/pi/accept-voice.sh), taken from the driver as it is, the way the step
// runs it: python3 reads the script on its standard input, with the database,
// the action and the agent as its arguments. It returns what the helper
// printed, and fails the test if it failed.
func sealStepDB(t *testing.T, db, action, agent string) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("the seal-retry step runs its database helper with python3, and this machine has none: %v", err)
	}
	driver, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pi", "accept-voice.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(driver)
	start := strings.Index(text, "\nseal_db() {\n")
	if start < 0 {
		t.Fatal("deploy/pi/accept-voice.sh has no seal_db function")
	}
	body := text[start:]
	open := strings.Index(body, "<<'EOF'\n")
	if open < 0 {
		t.Fatal("seal_db in deploy/pi/accept-voice.sh has no <<'EOF' script")
	}
	body = body[open+len("<<'EOF'\n"):]
	end := strings.Index(body, "\nEOF\n")
	if end < 0 {
		t.Fatal("the seal_db script in deploy/pi/accept-voice.sh has no EOF line")
	}
	hold := filepath.Join("..", "..", "deploy", "pi", "seal-hold.sql")
	cmd := exec.Command(python, "-", db, action, agent, hold, "accept_voice_seal_retry_hold")
	cmd.Stdin = strings.NewReader(body[:end+1])
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("seal_db %s %s: %v: %s", action, agent, err, out)
	}
	return string(out)
}

// TestTheSealRetryStepsDatabaseQueriesReadThisStore fails if the seal-retry
// step's database helper (seal_db in deploy/pi/accept-voice.sh) stops
// reading this store as the store writes it.
//
// retries must name a session whose automatic refinement retry the start owes
// ("owed"), then has claimed and not ended ("under way"), and no longer once
// the retry ended. The API reads such a refinement as failed, and a stop
// exhausts a retry under way, so the step waits for these before its first
// restart. A test session and a mark on a refinement that completed are not
// retries the start takes (ClaimRefinementResume), and the step must not wait
// for them until it times out.
//
// leave must end each open join of the agent it names, as the agent's LEAVE
// does, so that the join binds to no later meeting (BindJoinedAgent), and
// leave every other agent's join open.
func TestTheSealRetryStepsDatabaseQueriesReadThisStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ghost-wispr.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	for _, id := range []string{"owed", "test", "stale"} {
		seamEndedSession(t, store, id)
	}
	seamStartRefinement(t, store, "owed")
	seamStartRefinement(t, store, "test")
	recoverRefinements(t, store)
	setRowForTest(t, store, "test", "test_session = 1")
	setRowForTest(t, store, "stale", "refinement_status = 'completed', refinement_resume = 'pending', refinement_resume_generation = deletion_generation")
	if got := rowForTest(t, store, "owed", "refinement_status"); got != RefinementFailed {
		t.Fatalf("control: the owed retry's refinement reads %q, want %q, as the API shows it", got, RefinementFailed)
	}
	if got, want := sealStepDB(t, path, "retries", ""), "owed owed\n"; got != want {
		t.Fatalf("retries with the retry owed printed %q, want %q", got, want)
	}
	claim, claimed := resumeClaim(t, store, "owed")
	if !claimed {
		t.Fatal("control: the start did not claim the retry it owed")
	}
	if got, want := sealStepDB(t, path, "retries", ""), "owed under way\n"; got != want {
		t.Fatalf("retries with the retry claimed printed %q, want %q", got, want)
	}
	if err := store.FinishRefinementResume(claim); err != nil {
		t.Fatal(err)
	}
	if got := sealStepDB(t, path, "retries", ""); got != "" {
		t.Fatalf("retries once the retry ended printed %q, want nothing", got)
	}

	at := time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	for _, agent := range []string{"step-agent", "someone-else"} {
		if added, err := store.AddJoinedAgent(agent, "", "", at, MessageOrder{}); err != nil || !added {
			t.Fatalf("add the waiting join of %s: %t, %v", agent, added, err)
		}
	}
	if got, want := sealStepDB(t, path, "leave", "step-agent"), "1\n"; got != want {
		t.Fatalf("leave step-agent printed %q, want %q", got, want)
	}
	for agent, wantBound := range map[string]bool{"step-agent": false, "someone-else": true} {
		joins, err := store.joinedAgents(`agent = ?`, agent)
		if err != nil || len(joins) != 1 {
			t.Fatalf("read the joins of %s: %v, %v", agent, joins, err)
		}
		if left := !joins[0].LeftAt.IsZero(); left == wantBound {
			t.Fatalf("after leave step-agent, the join of %s is ended %t (left at %v, reason %q), want %t", agent, left, joins[0].LeftAt, joins[0].LeaveReason, !wantBound)
		}
		if !wantBound && joins[0].LeaveReason != LeaveMessage {
			t.Fatalf("leave ended the join of %s with reason %q, want %q, as the agent's LEAVE writes", agent, joins[0].LeaveReason, LeaveMessage)
		}
		bound, err := store.BindJoinedAgent(joins[0].ID, "stale")
		if err != nil {
			t.Fatal(err)
		}
		if bound != wantBound {
			t.Fatalf("after leave step-agent, the join of %s bound to the next meeting %t, want %t", agent, bound, wantBound)
		}
	}
	if got, want := sealStepDB(t, path, "leave", "step-agent"), "0\n"; got != want {
		t.Fatalf("a second leave step-agent printed %q, want %q", got, want)
	}
}
