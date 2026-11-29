#!/usr/bin/env bash
# Runs deploy/pi/auth-report.sh against a fake Pi (a fake ssh that runs the script's remote part
# here, with a fake sudo and a fake journalctl over a fixture journal) and checks the report: per
# UTC day, the summed AUTH-COUNT lines, each caller the table would refuse with its count and, for
# a caller with no identity, its addresses, each refusal; a day the AUTH-COUNT lines do not cover
# whole as PARTIAL, a day with none as UNKNOWN, an AUTH- line of no form the report reads as
# UNKNOWN, and a journal it cannot read as UNKNOWN for every day, never as a clean report.
#
# Every AUTH- message of the fixture is a line of internal/server/testdata/auth-log-lines.txt, which
# TestTheAuthLogLinesAreTheReportsFixture holds to be what the authorizer writes, so a change of the
# lines' form fails one of the two tests.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script="$script_dir/auth-report.sh"
repo_root=$(cd -- "$script_dir/../.." && pwd)
readonly repo_root
readonly auth_lines="$repo_root/internal/server/testdata/auth-log-lines.txt"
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
(cd -- "$repo_root" && go build -race=false -o "$work_dir/journal-records" ./deploy/pi/journalrecords) \
  || fail "cannot build deploy/pi/journalrecords, which needs Go"

# auth NAME prints the message of the line NAME of the authorizer's lines.
auth() {
  awk -F '\t' -v name="$1" '$1 == name { print $2; found = 1 } END { exit !found }' "$auth_lines" \
    || fail "$auth_lines has no line $1"
}

# entry TIME MSG [LEVEL] prints one journal entry of the app: the line the service's logger writes
# for a record of MSG at LEVEL (INFO), as its MESSAGE.
entry() {
  local seconds line
  seconds=$(date -u -d "$1" +%s)
  line=$(jq -cn --argjson ns "$((seconds * 1000000000))" --arg msg "$2" --arg level "${3:-INFO}" \
    '{time_ns: $ns, level: $level, msg: $msg, attrs: [["module", "server"]]}' | "$work_dir/journal-records") \
    || fail "journal-records refused the record of $1"
  jq -cn --arg us "$((seconds * 1000000 + 123456))" --arg line "$line" '{__REALTIME_TIMESTAMP: $us, MESSAGE: $line}'
}

# hourly DAY FROM TO prints the quiet hour's AUTH-COUNT at each whole hour FROM to TO of DAY.
hourly() {
  local hour
  for ((hour = $2; hour <= $3; hour++)); do
    entry "$(printf '%sT%02d:00:00Z' "$1" "$hour")" "$(auth count-quiet)"
  done
}

busy=$(auth count-busy)
quiet=$(auth count-quiet)
readonly busy quiet
[[ $busy != "$quiet" ]] || fail "the busy and the quiet hour's AUTH-COUNT are the same line"

# The fixture, in UTC:
#   2026-11-24: the quiet hour at 23:00, the busy hour at 23:30; the day before the report.
#   2026-11-25: an AUTH-COUNT at each whole hour, the busy one at 10:00, the rest quiet, and the
#     next day's 00:00 line: a whole day. Between 10:00 and 11:00, each would-refuse and refused
#     line of the authorizer. Around them: other messages, a message that holds AUTH-COUNT inside
#     its text, a MESSAGE that is not the app's JSON, and one that is not a string.
#   2026-11-26: AUTH-COUNT lines at 00:00 to 05:00 and 09:00 to 23:00, as a unit that stopped
#     without its last count and came back four hours later; and the unlisted account's line.
#   2026-11-27: three AUTH-COUNT lines, at 08:00, 09:00 and 10:00.
#   2026-11-28: none.
journal="$work_dir/journal.json"
{
  entry '2026-11-24T23:00:00Z' "$quiet"
  entry '2026-11-24T23:30:00Z' "$busy"
  entry '2026-11-25T00:00:01Z' 'web UI available'
  hourly 2026-11-25 0 9
  entry '2026-11-25T10:00:00Z' "$busy"
  entry '2026-11-25T10:30:00Z' "$(auth would-nobody-1)"
  entry '2026-11-25T10:31:00Z' "$(auth would-nobody-2)"
  entry '2026-11-25T10:32:00Z' "$(auth would-nobody-pod)"
  entry '2026-11-25T10:33:00Z' "$(auth would-member-quoted)"
  entry '2026-11-25T10:34:00Z' "$(auth would-invalid)"
  entry '2026-11-25T10:40:00Z' "$(auth refused-call)" WARN
  for i in 01 02 03 04 05 06 07 08 09 10 11; do
    entry "2026-11-25T10:50:${i}Z" "$(auth "would-nobody-many-$i")"
  done
  entry '2026-11-25T10:59:00Z' "a line that quotes $busy"
  jq -cn --arg us "$(($(date -u -d 2026-11-25T12:00:30Z +%s) * 1000000))" \
    '{__REALTIME_TIMESTAMP: $us, MESSAGE: "AUTH-COUNT served=pi:5000 refused= sources= (not the app JSON)"}'
  jq -cn --arg us "$(($(date -u -d 2026-11-25T12:01:00Z +%s) * 1000000))" '{__REALTIME_TIMESTAMP: $us, MESSAGE: [65, 85]}'
  hourly 2026-11-25 11 23
  hourly 2026-11-26 0 5
  hourly 2026-11-26 9 23
  entry '2026-11-26T09:30:00Z' "$(auth would-account)"
  hourly 2026-11-27 8 10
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

# One whole day with callers the table would refuse: exit 1. Its counts are the busy hour's alone,
# as the 23 quiet hours count nothing; the day before, which holds a busy hour too, adds nothing.
rc=0
run_case whole-day --since 2026-11-25 --until 2026-11-25 || rc=$?
((rc == 1)) || fail "whole-day: exit $rc, want 1 (callers the table would refuse remain): $(<"$case_dir/out") $(<"$case_dir/err")"
has_line "2026-11-25 AUTH-COUNT lines=24 ${busy#AUTH-COUNT }" whole-day
has_line '2026-11-25 AUTH-WOULD-REFUSE count=2 kind=nobody principal=- route="GET /api/status" sources=2 addresses=100.64.1.2,100.64.1.3' whole-day
has_line '2026-11-25 AUTH-WOULD-REFUSE count=1 kind=nobody principal=- route="GET /api/sessions/{id}" sources=1 addresses=10.1.2.3' whole-day
has_line '2026-11-25 AUTH-WOULD-REFUSE count=11 kind=nobody principal=- route="GET /api/sessions" sources=11 addresses=100.64.3.1,100.64.3.2,100.64.3.3,100.64.3.4,100.64.3.5,100.64.3.6,100.64.3.7,100.64.3.8,100.64.3.9,100.64.3.10 (+1 more)' whole-day
has_line '2026-11-25 AUTH-WOULD-REFUSE count=1 kind=member principal="o'\''neil smith@example.com" route="GET /api/status" sources=1' whole-day
has_line '2026-11-25 AUTH-WOULD-REFUSE count=1 kind=invalid principal=- route="GET /api/status" sources=1 addresses=100.64.4.4' whole-day
has_line '2026-11-25 AUTH-REFUSED count=1 kind=nobody principal=- route="GET /call" status=401' whole-day
has_line 'auth-report: 1 day, 0 UNKNOWN, 0 PARTIAL; 5 callers the table would refuse' whole-day
no_line 'pi:5000' whole-day
no_line '2026-11-24' whole-day
# The Pi's journal is read as the plan says, with no write: sudo -n journalctl of the unit, as JSON,
# from 2 hours before the report's first UTC day to 2 hours after its last, so the lines that cover
# each end of a day are read too.
grep -Eq '^_SYSTEMD_USER_UNIT=ghost-wispr.service --since=2026-11-24 22:00:00 UTC --until=2026-11-26 02:00:00 UTC .*--output=json' "$case_dir/journal-argv" \
  || fail "whole-day: journalctl ran as: $(<"$case_dir/journal-argv")"
grep -Fq 'ghost-wispr@ghost-wispr.example-tailnet.ts.net' "$case_dir/ssh-argv" || fail "whole-day: ssh ran as: $(<"$case_dir/ssh-argv")"

# The same day with no would-refuse line: exit 0. A refusal does not hold the report back.
quiet_journal="$work_dir/quiet.json"
grep -v 'WOULD-REFUSE' "$journal" >"$quiet_journal"
rc=0
TEST_JOURNAL=$quiet_journal run_case quiet-day --since 2026-11-25 --until 2026-11-25 || rc=$?
((rc == 0)) || fail "quiet-day: exit $rc, want 0: $(<"$case_dir/out") $(<"$case_dir/err")"
has_line 'auth-report: 1 day, 0 UNKNOWN, 0 PARTIAL; 0 callers the table would refuse' quiet-day

# Four days: a day with a gap of four hours and a day of three lines are PARTIAL, a day with no line
# is UNKNOWN; exit 3.
rc=0
run_case four-days --since 2026-11-25 --until 2026-11-28 || rc=$?
((rc == 3)) || fail "four-days: exit $rc, want 3: $(<"$case_dir/out") $(<"$case_dir/err")"
has_line "2026-11-25 AUTH-COUNT lines=24 ${busy#AUTH-COUNT }" four-days
has_line "2026-11-26 AUTH-COUNT lines=21 ${quiet#AUTH-COUNT }" four-days
has_line '2026-11-26 PARTIAL: no AUTH-COUNT line covers 05:00Z to 09:00Z, so the unit did not run or did not log its counts then' four-days
has_line '2026-11-26 AUTH-WOULD-REFUSE count=1 kind=account principal=dev-x@example-project.iam.gserviceaccount.com route="GET /api/sessions" sources=1' four-days
has_line "2026-11-27 AUTH-COUNT lines=3 ${quiet#AUTH-COUNT }" four-days
has_line '2026-11-27 PARTIAL: no AUTH-COUNT line covers 00:00Z to 08:00Z, so the unit did not run or did not log its counts then' four-days
has_line '2026-11-28 UNKNOWN: no AUTH-COUNT line, so the unit did not run or did not log its counts that day' four-days
has_line 'auth-report: 4 days, 1 UNKNOWN, 2 PARTIAL; 6 callers the table would refuse' four-days
no_line '2026-11-25 PARTIAL' four-days

# A day whose last hour no line of the next day covers yet is PARTIAL: its last hour's requests are
# counted by a line not yet written, or never written.
open_journal="$work_dir/open.json"
{
  entry '2026-11-24T23:00:00Z' "$quiet"
  hourly 2026-11-25 0 23
} >"$open_journal"
rc=0
TEST_JOURNAL=$open_journal run_case open-end --since 2026-11-25 --until 2026-11-25 || rc=$?
((rc == 3)) || fail "open-end: exit $rc, want 3: $(<"$case_dir/out")"
has_line '2026-11-25 PARTIAL: no AUTH-COUNT line covers 23:00Z to 24:00Z, so the unit did not run or did not log its counts then' open-end

# An AUTH- line of no form the report reads, as a change of the authorizer's lines would give, is
# UNKNOWN: the report names it and exits 3, never a clean report.
changed="$work_dir/changed.json"
{
  grep -v 'WOULD-REFUSE' "$journal"
  entry '2026-11-25T10:35:00Z' "$(auth would-nobody-1 | sed 's/ principal=/ who=/')"
} >"$changed"
rc=0
TEST_JOURNAL=$changed run_case changed-form --since 2026-11-25 --until 2026-11-25 || rc=$?
((rc == 3)) || fail "changed-form: exit $rc, want 3: $(<"$case_dir/out") $(<"$case_dir/err")"
has_line 'auth-report: UNKNOWN: an AUTH- line of a form this report does not read: AUTH-WOULD-REFUSE kind=nobody who=- route="GET /api/status" source=100.64.1.2' changed-form

# A journal with no AUTH line at all enumerates nothing: every day is UNKNOWN, never clean.
empty="$work_dir/empty.json"
entry '2026-11-25T08:00:00Z' 'web UI available' >"$empty"
rc=0
TEST_JOURNAL=$empty run_case no-auth-lines --since 2026-11-25 --until 2026-11-26 || rc=$?
((rc == 3)) || fail "no-auth-lines: exit $rc, want 3: $(<"$case_dir/out")"
has_line '2026-11-25 UNKNOWN: no AUTH-COUNT line, so the unit did not run or did not log its counts that day' no-auth-lines
has_line 'auth-report: 2 days, 2 UNKNOWN, 0 PARTIAL; 0 callers the table would refuse' no-auth-lines

# With no dates, the report covers the 7 whole days before today: from 7 days ago to yesterday,
# never today, which is not over.
today=$(date -u +%F)
first=$(date -u -d '7 days ago' +%F)
yesterday=$(date -u -d 'yesterday' +%F)
rc=0
TEST_JOURNAL=$empty run_case default-days || rc=$?
((rc == 3)) || fail "default-days: exit $rc, want 3: $(<"$case_dir/out")"
has_line 'auth-report: 7 days, 7 UNKNOWN, 0 PARTIAL; 0 callers the table would refuse' default-days
has_line "$first UNKNOWN: no AUTH-COUNT line, so the unit did not run or did not log its counts that day" default-days
has_line "$yesterday UNKNOWN: no AUTH-COUNT line, so the unit did not run or did not log its counts that day" default-days
no_line "$today" default-days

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
