#!/usr/bin/env bash
# Runs deploy/pi/auth-report.sh against a fake Pi (a fake ssh that runs the script's remote part
# here, with a fake sudo and a fake journalctl over a fixture journal) and checks the report: per
# UTC day, the summed AUTH-COUNT lines, each caller the table would refuse with its count, each
# refusal, a day with no AUTH-COUNT line as UNKNOWN, and a journal it cannot read as UNKNOWN for
# every day, never as a clean report.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script="$script_dir/auth-report.sh"
work_dir=$(mktemp -d)
trap 'rm -rf -- "$work_dir"' EXIT

fail() {
  printf 'auth report test FAILED: %s\n' "$*" >&2
  exit 1
}

# The script reads neutral deployment settings: the Pi is ghost-wispr.example-tailnet.ts.net.
export GHOST_WISPR_PI_ENV="$script_dir/test-pi.env"
mkdir -p "$work_dir/bin"

# The fake ssh records its arguments, then runs the remote command it was given (the script sends
# its remote part on stdin to `bash -s`) here, with the fake sudo and journalctl first on PATH.
cat >"$work_dir/bin/ssh" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$TEST_SSH_ARGV"
args=("$@")
while [[ ${args[0]} == -* ]]; do
  case ${args[0]} in
    -o) args=("${args[@]:2}") ;;
    *) args=("${args[@]:1}") ;;
  esac
done
[[ ${args[0]} == "$TEST_PI" ]] || { echo "fake ssh: unexpected host ${args[0]}" >&2; exit 255; }
exec bash -c "${args[*]:1}"
EOF
cat >"$work_dir/bin/sudo" <<'EOF'
#!/usr/bin/env bash
[[ $1 == -n ]] || { echo "fake sudo: called without -n" >&2; exit 1; }
shift
exec "$@"
EOF
# The fake journalctl records its arguments and prints TEST_JOURNAL as journalctl --output=json
# would; TEST_JOURNAL_FAIL makes it fail as a journal it cannot read does.
cat >"$work_dir/bin/journalctl" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$TEST_JOURNAL_ARGV"
if [[ -n ${TEST_JOURNAL_FAIL:-} ]]; then
  echo "Failed to open journal: Permission denied" >&2
  exit 1
fi
cat "$TEST_JOURNAL"
EOF
chmod +x "$work_dir/bin/ssh" "$work_dir/bin/sudo" "$work_dir/bin/journalctl"

# Each app line of the fixture goes through logging.New, the logger ghost-wispr.service writes its
# journal with (deploy/pi/journalrecords), so a report that reads a key the service does not write
# reads nothing, and fails here.
repo_root=$(cd -- "$script_dir/../.." && pwd)
(cd -- "$repo_root" && go build -race=false -o "$work_dir/journal-records" ./deploy/pi/journalrecords) \
  || fail "cannot build deploy/pi/journalrecords, which needs Go"

# entry TIME MSG prints one journal entry of the app: the line the service's logger writes for a
# record of MSG, as its MESSAGE.
entry() {
  local seconds line
  seconds=$(date -u -d "$1" +%s)
  line=$(jq -cn --argjson ns "$((seconds * 1000000000))" --arg msg "$2" \
    '{time_ns: $ns, level: "WARN", msg: $msg, attrs: [["module", "server"]]}' | "$work_dir/journal-records") \
    || fail "journal-records refused the record of $1"
  jq -cn --arg us "$((seconds * 1000000 + 123456))" --arg line "$line" '{__REALTIME_TIMESTAMP: $us, MESSAGE: $line}'
}

# The fixture: 2026-11-25 has two AUTH-COUNT lines, two would-refuse lines of one caller, one of
# another, and one refusal; 2026-11-26 has no AUTH-COUNT line and one would-refuse line. Around
# them: a line of the day before the report, other messages, a line that holds AUTH-COUNT inside
# its text, a MESSAGE that is not the app's JSON, and one that is not a string.
journal="$work_dir/journal.json"
{
  entry '2026-11-24T23:59:59Z' 'AUTH-COUNT served=pi:900,member:0,account:0,nobody:0,invalid:0 refused=pi:0,member:0,account:0,nobody:0,invalid:0 sources=tailnet:0,loopback:900,10.126.0.64/26:0,pods:0,other:0'
  entry '2026-11-25T00:00:00Z' 'web UI available'
  entry '2026-11-25T10:00:00Z' 'AUTH-COUNT served=pi:10,member:5,account:0,nobody:2,invalid:0 refused=pi:0,member:0,account:0,nobody:1,invalid:1 sources=tailnet:7,loopback:10,10.126.0.64/26:1,pods:0,other:1'
  entry '2026-11-25T10:30:00Z' 'AUTH-WOULD-REFUSE kind=nobody principal=- route="GET /api/status" source=100.64.1.2'
  entry '2026-11-25T10:31:00Z' 'AUTH-WOULD-REFUSE kind=nobody principal=- route="GET /api/status" source=100.64.1.3'
  entry '2026-11-25T10:32:00Z' 'AUTH-WOULD-REFUSE kind=nobody principal=- route="GET /api/sessions/{id}" source=10.1.2.3'
  entry '2026-11-25T10:40:00Z' 'AUTH-REFUSED kind=nobody principal=- route="GET /call" source=10.126.0.70 status=401'
  entry '2026-11-25T10:41:00Z' 'a line that quotes AUTH-COUNT served=pi:1000 refused= sources='
  entry '2026-11-25T11:00:00Z' 'AUTH-COUNT served=pi:1,member:1,account:1,nobody:0,invalid:0 refused=pi:0,member:0,account:0,nobody:0,invalid:0 sources=tailnet:2,loopback:1,10.126.0.64/26:0,pods:0,other:0'
  jq -cn --arg us "$(($(date -u -d 2026-11-25T12:00:00Z +%s) * 1000000))" \
    '{__REALTIME_TIMESTAMP: $us, MESSAGE: "AUTH-COUNT served=pi:5000 refused= sources= (not the app JSON)"}'
  jq -cn --arg us "$(($(date -u -d 2026-11-25T12:01:00Z +%s) * 1000000))" '{__REALTIME_TIMESTAMP: $us, MESSAGE: [65, 85]}'
  entry '2026-11-26T09:00:00Z' 'AUTH-WOULD-REFUSE kind=account principal=dev-x@example-project.iam.gserviceaccount.com route="GET /api/sessions" source=100.64.2.2'
} >"$journal"

# run_case NAME [ARGS...] runs the report over the fixture and returns its exit status; its output
# is in $case_dir/out, its error output in $case_dir/err.
run_case() {
  local name=$1 rc=0
  shift
  case_dir="$work_dir/$name"
  mkdir -p "$case_dir"
  : >"$case_dir/ssh-argv"
  : >"$case_dir/journal-argv"
  TEST_SSH_ARGV="$case_dir/ssh-argv" TEST_JOURNAL_ARGV="$case_dir/journal-argv" TEST_JOURNAL="${TEST_JOURNAL:-$journal}" \
    TEST_PI=ghost-wispr@ghost-wispr.example-tailnet.ts.net PATH="$work_dir/bin:$PATH" \
    bash "$script" "$@" >"$case_dir/out" 2>"$case_dir/err" || rc=$?
  return "$rc"
}
has_line() { grep -Fxq -- "$1" "$case_dir/out" || fail "$2: no line '$1' in: $(<"$case_dir/out") $(<"$case_dir/err")"; }
no_line() { ! grep -Fq -- "$1" "$case_dir/out" || fail "$2: a line holds '$1': $(<"$case_dir/out")"; }

# Two days: the first is summed and listed, the second is UNKNOWN; exit 3.
rc=0
run_case two-days --since 2026-11-25 --until 2026-11-26 || rc=$?
((rc == 3)) || fail "two-days: exit $rc, want 3 (a day is UNKNOWN): $(<"$case_dir/out") $(<"$case_dir/err")"
has_line '2026-11-25 AUTH-COUNT lines=2 served=pi:11,member:6,account:1,nobody:2,invalid:0 refused=pi:0,member:0,account:0,nobody:1,invalid:1 sources=tailnet:9,loopback:11,10.126.0.64/26:1,pods:0,other:1' two-days
has_line '2026-11-25 AUTH-WOULD-REFUSE count=2 kind=nobody principal=- route="GET /api/status" sources=2' two-days
has_line '2026-11-25 AUTH-WOULD-REFUSE count=1 kind=nobody principal=- route="GET /api/sessions/{id}" sources=1' two-days
has_line '2026-11-25 AUTH-REFUSED count=1 kind=nobody principal=- route="GET /call" status=401' two-days
has_line '2026-11-26 UNKNOWN: no AUTH-COUNT line, so the unit did not run or did not log its counts that day' two-days
has_line '2026-11-26 AUTH-WOULD-REFUSE count=1 kind=account principal=dev-x@example-project.iam.gserviceaccount.com route="GET /api/sessions" sources=1' two-days
has_line 'auth-report: 2 days, 1 UNKNOWN; 3 callers the table would refuse' two-days
# Control: the day before the report, the quoted line, the MESSAGE that is not the app's JSON and
# the non-string MESSAGE add nothing; a report that took them would show pi:900, pi:1000 or pi:5000.
no_line 'pi:9' two-days
no_line 'pi:10' two-days
no_line 'pi:50' two-days
no_line '2026-11-24' two-days
no_line '2026-11-25 UNKNOWN' two-days
# The Pi's journal is read as the plan says, with no write: sudo -n journalctl of the unit, as JSON,
# from the report's first UTC day.
grep -Eq '^_SYSTEMD_USER_UNIT=ghost-wispr.service .*--since=2026-11-25 00:00:00 UTC.* --output=json' "$case_dir/journal-argv" \
  || fail "two-days: journalctl ran as: $(<"$case_dir/journal-argv")"
grep -Fq 'ghost-wispr@ghost-wispr.example-tailnet.ts.net' "$case_dir/ssh-argv" || fail "two-days: ssh ran as: $(<"$case_dir/ssh-argv")"

# One day with its counts and callers the table would refuse: exit 1. The same day with no such
# caller: exit 0.
rc=0
run_case one-day --since 2026-11-25 --until 2026-11-25 || rc=$?
((rc == 1)) || fail "one-day: exit $rc, want 1 (callers the table would refuse remain): $(<"$case_dir/out") $(<"$case_dir/err")"
has_line 'auth-report: 1 day, 0 UNKNOWN; 2 callers the table would refuse' one-day
quiet="$work_dir/quiet.json"
grep -v 'WOULD-REFUSE' "$journal" >"$quiet"
rc=0
TEST_JOURNAL=$quiet run_case quiet-day --since 2026-11-25 --until 2026-11-25 || rc=$?
((rc == 0)) || fail "quiet-day: exit $rc, want 0: $(<"$case_dir/out") $(<"$case_dir/err")"
has_line 'auth-report: 1 day, 0 UNKNOWN; 0 callers the table would refuse' quiet-day

# A journal with no AUTH line at all enumerates nothing: every day is UNKNOWN, never clean.
empty="$work_dir/empty.json"
entry '2026-11-25T08:00:00Z' 'web UI available' >"$empty"
rc=0
TEST_JOURNAL=$empty run_case no-auth-lines --since 2026-11-25 --until 2026-11-26 || rc=$?
((rc == 3)) || fail "no-auth-lines: exit $rc, want 3: $(<"$case_dir/out")"
has_line '2026-11-25 UNKNOWN: no AUTH-COUNT line, so the unit did not run or did not log its counts that day' no-auth-lines
has_line 'auth-report: 2 days, 2 UNKNOWN; 0 callers the table would refuse' no-auth-lines

# A journal it cannot read: UNKNOWN for the whole range, exit 3, and the reason named.
rc=0
TEST_JOURNAL_FAIL=1 run_case unreadable --since 2026-11-25 --until 2026-11-26 || rc=$?
((rc == 3)) || fail "unreadable: exit $rc, want 3: $(<"$case_dir/out") $(<"$case_dir/err")"
has_line 'auth-report: UNKNOWN: cannot read the journal of ghost-wispr.service on ghost-wispr.example-tailnet.ts.net (exit 1): Failed to open journal: Permission denied' unreadable
no_line 'AUTH-COUNT lines=' unreadable

# Bad arguments: a usage error, exit 2, and no SSH.
for args in '--since 2026-11-27 --until 2026-11-25' '--since yesterday-ish' '--until' '--bogus'; do
  rc=0
  # shellcheck disable=SC2086 # each case is a list of arguments
  run_case "usage-${args//[^a-z0-9]/_}" $args || rc=$?
  ((rc == 2)) || fail "usage ($args): exit $rc, want 2: $(<"$case_dir/out") $(<"$case_dir/err")"
  [[ ! -s $case_dir/ssh-argv ]] || fail "usage ($args): the script reached the Pi"
done

printf 'auth report test passed\n'
