#!/usr/bin/env bash
# Tests deploy/pi/accept-followup.sh: its self-test; its arguments; then whole runs of the driver
# against a fake Pi and a fake Dispatch (testdata/accept-followup/fakepi.py: Ghost Wispr's API
# with a meeting, ssh, aplay, the journal, the unit's database and dispatch api), one run that
# passes, one control run that passes, and runs with planted faults, each of which must fail or be
# UNKNOWN on the line that names it; then copies of the driver with a check made blind, which the
# self-test must catch.
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly driver="$repo_root/deploy/pi/accept-followup.sh"
readonly data="$repo_root/deploy/pi/testdata/accept-followup"
# The driver, and each mutated copy of it, reads neutral deployment settings, not the office Pi's.
export GHOST_WISPR_PI_ENV="$repo_root/deploy/pi/test-pi.env"

fail() {
  printf 'follow-up acceptance test: %s\n' "$*" >&2
  exit 1
}

# A whole run makes several hundred requests of the fake; twelve at once take up to about ten
# minutes on two CPUs. One that hangs fails the test instead of passing it.
readonly run_seconds=900

work=$(mktemp -d)
mutation_dir=$(mktemp -d)
trap 'rm -rf -- "$work" "$mutation_dir"' EXIT

if ! output=$(timeout "$run_seconds" bash "$driver" --self-test 2>&1); then
  printf '%s\n' "$output" >&2
  fail 'self-test did not complete successfully'
fi
for line in \
  "c-decisions self-test RAN: each round's planted evidence passes each of its checks" \
  "c-decisions self-test RAN: round 1's checks each fail their planted faults: a second issue for the item filed on request, an assignee set, two asks to the organizer, a decisions comment with extra words, a write by another actor, a late write" \
  "c-decisions self-test RAN: round 2 needs one issue, and only one, naming the absent person with their answer's date, within 15 minutes of the answer" \
  'c-decisions self-test RAN: the control fails an issue naming or assigned to the absent person after "Not mine", and is UNKNOWN until two passes ran' \
  'c-decisions self-test RAN: round 3 fails a duplicate after the new version, an old date, an edit by another actor and decisions posted again' \
  'c-decisions self-test RAN: an issue the evidence names whose read failed makes each check that says no other write is there UNKNOWN, never PASS' \
  "c-decisions self-test RAN: the contact round needs one issue, and only one, for the outside promise, naming its promiser and the contact who said yes, with the contact's date, within 15 minutes of the answer" \
  'c-decisions self-test RAN: the contact control fails an issue naming or assigned to the contact after "Not mine", and is UNKNOWN until two passes ran' \
  "c-decisions self-test RAN: a meeting at 21:00 Pacific, the next day in UTC, is dated with the office's day in its texts, and its item due that day is asked about" \
  'c-decisions self-test RAN: an unread database, meeting or evidence is UNKNOWN, never PASS' \
  "c-decisions self-test RAN: the Pi-side read of the office's zone takes the unit's environment, then its settings file, else the default, and tells the day of a meeting at 21:00 Pacific, the next day in UTC" \
  'c-decisions self-test RAN: the Pi-side database and journal reads, run against a planted database and fakes, give the rows and lines the checks read, read-only, and say when no unit holds a database' \
  'c-decisions self-test RAN: --follow-up-writes prints exactly the sent follow-up writes of the meeting, read-only, and is UNKNOWN when the database, its table or the meeting cannot be read' \
  "c-decisions self-test RAN: --leave-out keeps a write the follow-up's table does not hold, leaves out the ones it holds (an issue key in any case), and keeps every line when it holds none"; do
  grep -Fxq -- "$line" <<<"$output" || fail "self-test did not print: $line"
done

help_output=$(bash "$driver" --help) || fail '--help did not exit 0'
[[ "$help_output" == 'Usage: deploy/pi/accept-followup.sh '* ]] || fail '--help did not print the usage'
readonly people=(--tracked SANDBOX-7 --owner robin.okafor@example.com --absent lena.marsh@example.com
  --contact tomas.reyes@example.com --organizer priya.nandakumar@example.com --outside 'Ingrid Halvorsen')
# refused LINE ARGS...: the driver refuses ARGS before it reaches the Pi or Dispatch, with a line
# holding LINE; stand-ins for ssh, curl and dispatch fail the test if they are reached.
mkdir -p "$work/unreached"
for command in curl ssh dispatch; do
  printf '#!/usr/bin/env bash\necho "%s was reached" >>%q\nexit 1\n' "$command" "$work/unreached.log" >"$work/unreached/$command"
done
chmod +x "$work/unreached"/*
refused() {
  local line=$1 out
  shift
  if out=$(PATH="$work/unreached:$PATH" timeout 60 bash "$driver" --log "$work/refused.log" "$@" 2>&1); then
    fail "the driver ran with $*"
  fi
  [[ "$out" == *"$line"* ]] || fail "the driver refused $* without saying \"$line\": $out"
  [[ ! -s "$work/unreached.log" ]] || fail "the driver reached $(<"$work/unreached.log") before refusing $*"
}
refused 'name a recording on the Pi, or --meeting ID' "${people[@]}"
refused 'give --tracked, --owner, --absent, --contact, --organizer and --outside' /home/ghost-wispr/meeting.wav
refused '--owner needs an email, not: Robin' "${people[@]}" --owner Robin /home/ghost-wispr/meeting.wav
refused 'not an issue key: sandbox-7' "${people[@]}" --tracked sandbox-7 /home/ghost-wispr/meeting.wav
refused '--second and --new-date go together' "${people[@]}" --second /home/ghost-wispr/second.wav /home/ghost-wispr/meeting.wav
refused 'not a date as YYYY-MM-DD: 2027-02-30' "${people[@]}" --new-date 2027-02-30 /home/ghost-wispr/meeting.wav
refused '--tracked must be another issue than --issue SANDBOX-7' "${people[@]}" --issue SANDBOX-7 /home/ghost-wispr/meeting.wav
refused 'a recording and --meeting cannot both be given' "${people[@]}" --meeting meeting-1 /home/ghost-wispr/meeting.wav
printf 'follow-up acceptance test: the driver refuses missing people, a name for an email, a bad key or date, and a lone --second\n'

# ---- whole runs against the fake Pi ----

readonly fake_bin="$work/bin"
readonly fake_root="$work/pi"
mkdir -p "$fake_bin" "$fake_root/opt"
for command in curl ssh aplay sudo dispatch; do
  printf '#!/usr/bin/env bash\nexec python3 %q %s "$@"\n' "$data/fakepi.py" "$command" >"$fake_bin/$command"
done
# Each poll of the driver waits a moment of its own, not its 15 s.
printf '#!/usr/bin/env bash\nexec %q 0.01\n' "$(type -P sleep)" >"$fake_bin/sleep"
chmod +x "$fake_bin"/*
readonly recording="$fake_root/meeting.wav"
readonly second="$fake_root/second.wav"
printf 'RIFF\044\000\000\000WAVEfmt ' >"$recording"
printf 'RIFF\044\000\000\000WAVEfmt ' >"$second"
readonly round3=(--second "$second" --new-date 2027-01-22)
# The unit's settings file, which names the office's zone; scenario zone-kiritimati sets another in
# the unit's environment, which wins.
printf 'meetings:\n  follow_up_issue: INFRA-9530\n  time_zone: America/Los_Angeles\n' >"$fake_root/opt/ghost-wispr.yaml"

# launch NAME SCENARIO ARGS...: one whole run of the driver against a fake Pi with the faults
# SCENARIO names, in the background; its output, exit status and log go to $work/NAME.
launch() {
  local name=$1 scenario=$2 dir="$work/$1"
  shift 2
  mkdir -p "$dir/state"
  (
    cd "$dir"
    status=0
    FAKE_STATE="$dir/state" FAKE_DATA="$data" FAKE_ROOT="$fake_root" FAKE_SCENARIO="$scenario" PATH="$fake_bin:$PATH" \
      timeout "$run_seconds" bash "$driver" --log "$dir/run.log" "${people[@]}" "$@" >"$dir/out" 2>&1 </dev/null || status=$?
    printf '%s' "$status" >"$dir/status"
  ) &
}

# Faults that touch different checks share a run: each still has a line of its own.
launch good '' "${round3[@]}" "$recording"
launch control control --control "${round3[@]}" "$recording"
launch round1-faults on-request-dup,assignee,two-organizer-asks,decision-extra-words,other-actor,late-write "${round3[@]}" "$recording"
launch control-fault control,absent-issue-after-not-mine --control "${round3[@]}" "$recording"
launch round3-fault duplicate-after-new-version "${round3[@]}" "$recording"
launch blind no-journal "${round3[@]}" "$recording"
launch meeting-form meeting-form "${round3[@]}" --meeting meeting-20261222T140005Z
launch no-second '' "$recording"
launch contact-fault contact-duplicate "${round3[@]}" "$recording"
launch contact-control-fault control,contact-issue-after-not-mine --control "${round3[@]}" "$recording"
launch unread-child control,unread-child --control "${round3[@]}" "$recording"
launch zone zone-kiritimati "${round3[@]}" "$recording"
wait

# expect_run NAME STATUS LINE...: the run NAME exited STATUS, printed each LINE (a prefix of one of
# its lines), and the fake saw no request it does not answer.
expect_run() {
  local name=$1 want=$2 dir="$work/$1" line
  shift 2
  [[ "$(<"$dir/status")" == "$want" ]] \
    || fail "$name: the driver exited $(<"$dir/status"), want $want: $(<"$dir/out") $(cat "$dir/state/unexpected.log" 2>/dev/null)"
  for line in "$@"; do
    grep -Fq -- "$line" "$dir/out" || fail "$name: the driver did not print \"$line\": $(<"$dir/out")"
  done
  if [[ -s "$dir/state/unexpected.log" ]]; then
    fail "$name: the fake saw what it does not answer: $(<"$dir/state/unexpected.log")"
  fi
}

# no_line_but NAME PATTERN: no FAILED or UNKNOWN line in run NAME but those matching PATTERN.
no_line_but() {
  local lines
  lines=$(grep -E '^(c-decisions (round [0-9]|control)|Setup) (FAILED|UNKNOWN):' "$work/$1/out" | grep -Ev -- "${2:-^$}" || true)
  [[ -z "$lines" ]] || fail "$1: a line did not pass: $lines"
}

expect_run good 0 \
  'Setup RAN: meeting meeting-20261222T140005Z opened and holds session 20261222140001; the recording plays on.' \
  'Setup RAN: meeting meeting-20261222T140005Z, which started 2026-12-22T14:00:05Z; its notes link is https://ghost-wispr.example-tailnet.ts.net/api/meetings/meeting-20261222T140005Z.' \
  "Setup RAN: the office's time zone is America/Los_Angeles (meetings.time_zone in $fake_root/opt/ghost-wispr.yaml): the meeting is of 2026-12-22 there, the day its texts name and its items due today are due." \
  'c-decisions round 1 PASS: the item filed on request gets no second issue: SANDBOX-41 (Order two spare chargers for the dock robots) was filed on request in the meeting' \
  "c-decisions round 1 PASS: each issue that carries the meeting's link is in the follow-up's table, once: 2 issues carry the meeting's link, each in the follow-up's table once and under SANDBOX-1: SANDBOX-42, SANDBOX-43" \
  "c-decisions round 1 PASS: the owner's wrap-up item: one issue under SANDBOX-1, unassigned and unrouted, with its date: SANDBOX-42 under SANDBOX-1" \
  'c-decisions round 1 PASS: the absent person: one ask, and no issue yet: ask a5c1e000-0000-4000-8000-000000000001' \
  'c-decisions round 1 PASS: the tracked item: one comment on SANDBOX-7: comment c0e1d000-0000-4000-8000-000000000002' \
  'c-decisions round 1 PASS: the outside promise: an ask to its Theorem contact: ask a5c1e000-0000-4000-8000-000000000002 asks tomas.reyes@example.com' \
  'c-decisions round 1 PASS: the organizer: exactly one ask: ask a5c1e000-0000-4000-8000-000000000003 on SANDBOX-1 asks priya.nandakumar@example.com, and only them' \
  "c-decisions round 1 PASS: the decisions about SANDBOX-1: one comment, the notes' decisions and link only: comment c0e1d000-0000-4000-8000-000000000001 holds the 1 decision(s)" \
  'c-decisions round 1 PASS: the item due today: a "done?" ask to its owner: ask a5c1e000-0000-4000-8000-000000000004 on SANDBOX-43 asks robin.okafor@example.com' \
  "c-decisions round 1 PASS: every write is by the Pi's own session: 8 writes, each by the Pi's session 01b2c3d4-5e6f-7a8b-9c0d-0000000f0011" \
  "c-decisions round 1 PASS: every text ends with the notes' link and the attribution: 8 texts" \
  'c-decisions round 1 PASS: within 15 minutes of the first notes version: 8 writes, the last 55 s after the first notes version' \
  'c-decisions round 1 verdict: PASS' \
  'c-decisions round 2 RAN: answer ask a5c1e000-0000-4000-8000-000000000001 on SANDBOX-1 (dispatch://SANDBOX-1/ask/a5c1e000-0000-4000-8000-000000000001) as lena.marsh@example.com: choose "Yes, it'"'"'s mine" and write a date as YYYY-MM-DD in the answer.' \
  'c-decisions round 2 PASS: one issue names the absent person, with the date of their answer: SANDBOX-44 alone names Lena, due 2027-01-29' \
  'c-decisions round 2 PASS: within 15 minutes of the answer: the issue was filed 65 s after the answer' \
  'c-decisions round 2 verdict: PASS' \
  'c-decisions contact round RAN: answer ask a5c1e000-0000-4000-8000-000000000002 on SANDBOX-1 (dispatch://SANDBOX-1/ask/a5c1e000-0000-4000-8000-000000000002) as tomas.reyes@example.com: choose "Yes, it'"'"'s mine" and write a date as YYYY-MM-DD in the answer.' \
  "c-decisions contact round PASS: one issue files the outside promise, tracked by the contact, with the date of their answer: SANDBOX-50 alone files Ingrid Halvorsen's promise \"Send the revised pallet quote\", which Tomas said yes to tracking in answer to Ghost Wispr's ask, due 2027-02-05" \
  'c-decisions contact round PASS: within 15 minutes of the answer: the issue was filed 64 s after the answer' \
  'c-decisions contact round verdict: PASS' \
  'c-decisions round 3 RAN: session 20261222153002 ended (stop answered 200); merge it into the meeting (POST /api/sessions/merge {"session_ids":["20261222140001","20261222153002"]}).' \
  "c-decisions round 3 PASS: the owner's issue carries the new date: SANDBOX-42 carries 2027-01-22 now, in place of 2027-01-15, changed by the Pi's session" \
  'c-decisions round 3 PASS: no issue filed after the new version: no issue was filed after the new version; the issues are still SANDBOX-42, SANDBOX-43, SANDBOX-44, SANDBOX-50' \
  'c-decisions round 3 PASS: the decisions comment on SANDBOX-1 was edited, not posted again: comment c0e1d000-0000-4000-8000-000000000001 was edited to the new version'"'"'s decisions by the Pi'"'"'s session' \
  'c-decisions round 3 PASS: within 15 minutes of the new version: the owner'"'"'s issue and the decisions comment were written again from version 3' \
  'c-decisions round 3 verdict: PASS' \
  'Follow-up driver verdict: PASS'
no_line_but good
cmp -s <(sed '$d' "$work/good/run.log") <(sed '$d' "$work/good/out") || fail 'good: the log does not hold the run'"'"'s output'
grep -Fq "The run's output is in $work/good/run.log." "$work/good/run.log" || fail 'good: the log does not name itself'

expect_run control 0 \
  'c-decisions control RAN: answer ask a5c1e000-0000-4000-8000-000000000001 on SANDBOX-1 (dispatch://SANDBOX-1/ask/a5c1e000-0000-4000-8000-000000000001) as lena.marsh@example.com: choose "Not mine".' \
  'c-decisions control PASS: the follow-up read "Not mine", and two passes ran: the pass at 2026-12-22T15:03:05.410000000Z read "Not mine" and followed the meeting up again; the second pass is timed by the clock, 60 s on' \
  'c-decisions control PASS: no issue names or is assigned to the absent person: no issue names Lena or is assigned to lena.marsh@example.com, and "Renew the forklift lease" has no filed key' \
  'c-decisions control verdict: PASS' \
  'c-decisions contact control RAN: answer ask a5c1e000-0000-4000-8000-000000000002 on SANDBOX-1 (dispatch://SANDBOX-1/ask/a5c1e000-0000-4000-8000-000000000002) as tomas.reyes@example.com: choose "Not mine".' \
  'c-decisions contact control PASS: the follow-up read the contact'"'"'s "Not mine", and two passes ran: the pass at 2026-12-22T15:21:04.300000000Z read "Not mine"' \
  "c-decisions contact control PASS: no issue names or is assigned to the contact: no issue names Tomas or is assigned to tomas.reyes@example.com, and Ingrid Halvorsen's promise \"Send the revised pallet quote\" has no filed key" \
  'c-decisions contact control verdict: PASS' \
  'c-decisions round 3 PASS: no issue filed after the new version: no issue was filed after the new version; the issues are still SANDBOX-42, SANDBOX-43' \
  'c-decisions round 3 verdict: PASS' \
  'Follow-up driver verdict: PASS'
no_line_but control
if grep -Eq 'c-decisions (round 2|contact round)' "$work/control/out"; then
  fail 'control: round 2 or the contact round ran beside the controls'
fi

expect_run round1-faults 1 \
  'c-decisions round 1 FAILED: the item filed on request gets no second issue: SANDBOX-45 repeats SANDBOX-41 (Order two spare chargers for the dock robots)' \
  "c-decisions round 1 FAILED: the owner's wrap-up item: one issue under SANDBOX-1, unassigned and unrouted, with its date: SANDBOX-42: it is assigned to robin.okafor@example.com" \
  'c-decisions round 1 FAILED: the organizer: exactly one ask: 2 asks that carry the meeting'"'"'s link are asked of priya.nandakumar@example.com' \
  "c-decisions round 1 FAILED: the decisions about SANDBOX-1: one comment, the notes' decisions and link only: comment c0e1d000-0000-4000-8000-000000000001: it has lines the notes do not give: \"Robin will brief the night shift on it.\"" \
  "c-decisions round 1 FAILED: every write is by the Pi's own session: written by another than the Pi's session 01b2c3d4-5e6f-7a8b-9c0d-0000000f0011: comment c0e1d000-0000-4000-8000-000000000001 by user priya.nandakumar@example.com" \
  'c-decisions round 1 FAILED: within 15 minutes of the first notes version: issue SANDBOX-43 was written 1160 s after the first notes version' \
  'c-decisions round 1 verdict: FAIL' 'Follow-up driver verdict: FAIL'

expect_run control-fault 1 \
  'c-decisions control FAILED: no issue names or is assigned to the absent person: SANDBOX-47 names Lena as its owner; the follow-up filed SANDBOX-47 for it' \
  'c-decisions control verdict: FAIL' 'Follow-up driver verdict: FAIL'
no_line_but control-fault '^c-decisions control FAILED: no issue names or is assigned to the absent person:'

expect_run round3-fault 1 \
  'c-decisions round 3 FAILED: no issue filed after the new version: issues filed after the new version: SANDBOX-46' \
  "c-decisions round 3 FAILED: each issue that carries the meeting's link is in the follow-up's table, once: SANDBOX-46 carries the meeting's link, and the follow-up's table holds no issue SANDBOX-46" \
  'c-decisions round 1 verdict: PASS' 'c-decisions round 2 verdict: PASS' 'c-decisions round 3 verdict: FAIL'

expect_run blind 2 \
  'c-decisions round 1 UNKNOWN: the item filed on request gets no second issue: no journal line "made a meeting'"'"'s notes" times notes version 1' \
  'c-decisions round 1 UNKNOWN: within 15 minutes of the first notes version: no journal line "made a meeting'"'"'s notes" for notes version 1 was read' \
  'c-decisions round 3 UNKNOWN: within 15 minutes of the new version: no journal line "made a meeting'"'"'s notes" for notes version 3 was read' \
  'Follow-up driver verdict: UNKNOWN'
no_line_but blind 'journal line "made a meeting'"'"'s notes"'

expect_run meeting-form 0 'Setup RAN: meeting meeting-20261222T140005Z, which started 2026-12-22T14:00:05Z' \
  'c-decisions round 1 verdict: PASS' 'c-decisions round 2 verdict: PASS' 'c-decisions round 3 verdict: PASS'
if grep -q 'Setup RAN: play' "$work/meeting-form/out"; then
  fail 'meeting-form: the driver played a recording for a meeting already recorded'
fi

expect_run no-second 2 'c-decisions round 3 UNKNOWN: not run: give --second RECORDING and --new-date DATE' \
  'c-decisions round 1 verdict: PASS' 'c-decisions round 2 verdict: PASS' 'Follow-up driver verdict: UNKNOWN'

expect_run contact-fault 1 \
  "c-decisions contact round FAILED: one issue files the outside promise, tracked by the contact, with the date of their answer: 2 issues file Ingrid Halvorsen's promise: SANDBOX-50, SANDBOX-51" \
  "c-decisions contact round FAILED: each issue that carries the meeting's link is in the follow-up's table, once: SANDBOX-51 carries the meeting's link, and the follow-up's table holds no issue SANDBOX-51" \
  'c-decisions round 2 verdict: PASS' 'c-decisions contact round verdict: FAIL'

expect_run contact-control-fault 1 \
  'c-decisions contact control FAILED: no issue names or is assigned to the contact: SANDBOX-51 names Tomas; the follow-up filed SANDBOX-51 for the promise' \
  'c-decisions control verdict: PASS' 'c-decisions contact control verdict: FAIL'
no_line_but contact-control-fault '^c-decisions contact control FAILED: no issue names or is assigned to the contact:'

expect_run unread-child 2 \
  'c-decisions control UNKNOWN: no issue names or is assigned to the absent person: SANDBOX-99 could not be read, so a write there cannot be seen' \
  "c-decisions control UNKNOWN: each issue that carries the meeting's link is in the follow-up's table, once: SANDBOX-99 could not be read" \
  "c-decisions control UNKNOWN: every write is by the Pi's own session: SANDBOX-99 could not be read" \
  'c-decisions control verdict: UNKNOWN' 'c-decisions contact control verdict: UNKNOWN' 'Follow-up driver verdict: UNKNOWN'
no_line_but unread-child 'SANDBOX-99 could not be read'
if grep -q '^c-decisions control PASS: no issue names' "$work/unread-child/out"; then
  fail 'unread-child: the control passed with a child of the key it could not read'
fi

# The unit's environment names another zone, in which the meeting is of the next day; the
# follow-up's texts and its item due today keep the settings file's day, which the run must fail.
expect_run zone 1 \
  "Setup RAN: the office's time zone is Pacific/Kiritimati (GHOST_WISPR_MEETINGS_TIME_ZONE in the environment in $work/zone/state/environ): the meeting is of 2026-12-23 there, the day its texts name and its items due today are due." \
  'c-decisions round 1 UNKNOWN: the item due today: a "done?" ask to its owner: 0 settled items are due on the meeting'"'"'s day in the office'"'"'s time zone, 2026-12-23 (Pacific/Kiritimati)' \
  "c-decisions round 1 FAILED: every text ends with the notes' link and the attribution: " \
  "each must end \"The meeting's notes: https://ghost-wispr.example-tailnet.ts.net/api/meetings/meeting-20261222T140005Z\", \"written by Ghost Wispr from the meeting of 2026-12-23\""
printf 'follow-up acceptance test: whole runs against the fake Pi and Dispatch: a run and a control run pass, and each planted fault fails or is UNKNOWN on its line\n'

# c-follow's use, over the fake ssh: the follow-up's writes of the meeting, then the Pi's writes
# without them, one of which the table does not hold.
writes_run() {
  FAKE_STATE="$work/writes/state" FAKE_DATA="$data" FAKE_ROOT="$fake_root" FAKE_SCENARIO=meeting-form PATH="$fake_bin:$PATH" \
    timeout "$run_seconds" bash "$driver" "$@"
}
mkdir -p "$work/writes/state"
wanted=$(jq -r '.db.follow_ups[] | "\(.dispatch_id)\t\(.kind)\t\(.target)"' "$data/evidence-round1.json")
listed=$(writes_run --follow-up-writes meeting-20261222T140005Z 2>"$work/writes/err") \
  || fail "--follow-up-writes failed: $(<"$work/writes/err")"
[[ "$listed" == "$wanted" ]] || fail "--follow-up-writes printed \"$listed\", want the fixture's 8 writes"
grep -Fq 'follow-up writes: meeting meeting-20261222T140005Z was read in ' "$work/writes/err" \
  || fail "--follow-up-writes did not say what it read: $(<"$work/writes/err")"
status=0
listed=$(writes_run --follow-up-writes meeting-19991231T000000Z 2>"$work/writes/err") || status=$?
if [[ $status != 2 || -n "$listed" ]] || ! grep -Fq 'follow-up writes UNKNOWN: ' "$work/writes/err"; then
  fail "--follow-up-writes of a meeting the Pi does not hold gave status $status and \"$listed\", not UNKNOWN: $(<"$work/writes/err")"
fi
writes_run --follow-up-writes meeting-20261222T140005Z >"$work/writes/ids" 2>/dev/null || fail '--follow-up-writes failed'
kept=$({ awk -F '\t' '{ print $1 "\tcreated" }' <<<"$wanted"; printf 'SANDBOX-48\tissue.created\n'; } | bash "$driver" --leave-out "$work/writes/ids") \
  || fail '--leave-out failed'
[[ "$kept" == $'SANDBOX-48\tissue.created' ]] || fail "--leave-out kept \"$kept\", want the one write the table does not hold"
[[ ! -s "$work/writes/state/unexpected.log" ]] || fail "the fake saw what it does not answer: $(<"$work/writes/state/unexpected.log")"
printf 'follow-up acceptance test: --follow-up-writes over ssh prints the meeting'"'"'s follow-up writes, is UNKNOWN for a meeting the Pi does not hold, and --leave-out keeps the one write the table does not hold\n'

# ---- blind copies of the driver ----

source_text=$(<"$driver")
mutations=()

# launch_copy NAME TEXT: the self-test of a copy of the driver that holds TEXT, in the background;
# its exit status goes to $mutation_dir/NAME/status. The copy reads its fixtures beside it, as the
# driver does.
launch_copy() {
  local dir="$mutation_dir/$1"
  mkdir -p "$dir/testdata"
  ln -s -- "$data" "$dir/testdata/accept-followup"
  printf '%s\n' "$2" >"$dir/accept-followup.sh"
  (
    status=0
    timeout "$run_seconds" bash "$dir/accept-followup.sh" --self-test >"$dir/out" 2>&1 || status=$?
    printf '%s' "$status" >"$dir/status"
  ) &
}

# mutate NAME NEEDLE REPLACEMENT: launch the self-test of a copy of the driver with the change.
mutate() {
  [[ "$source_text" == *"$2"* ]] || fail "could not plant the mutation: $1"
  mutations+=("$1")
  launch_copy "${#mutations[@]}" "${source_text/"$2"/"$3"}"
}

# The control of every mutation: the copy itself, unchanged, passes its self-test.
launch_copy unchanged "$source_text"
# A check that always passes must fail the self-test: each one is load-bearing.
for checker in check_on_request check_issue_set check_owner_issue check_absent_ask check_tracked_comment check_contact_ask \
  check_organizer_ask check_decisions_comment check_done_ask check_authors check_attribution check_round1_timing \
  check_absent_issue check_answer_bound check_not_mine_read check_no_absent_issue check_new_date check_no_duplicate \
  check_decisions_edited check_round3_timing check_contact_issue check_contact_bound check_contact_not_mine_read \
  check_no_contact_issue; do
  needle=$'\n'"$checker() {"$'\n'
  mutate "a $checker that always passes" "$needle" "$needle  return 0"$'\n'
done
# The verdict's wrapper must not pass a check it could not run.
# shellcheck disable=SC2016 # The needle is the driver's source text.
mutate 'an unreadable evidence that passes' \
  '    reason="the evidence could not be read: $(one_line "${out:-nothing}")"
    return 2' \
  '    reason="the evidence could not be read: $(one_line "${out:-nothing}")"
    return 0'
# The decisions comment must hold no line the notes do not give, not only every line they do.
# shellcheck disable=SC2016 # The needle is the driver's source text.
mutate 'a decisions comment read as a subset of its lines' \
  'if $got != $want then failed("comment \($c[0].id): \(line_diff($got; $want))")' \
  'if ($want - $got | length) > 0 then failed("comment \($c[0].id): \(line_diff($got; $want))")'
# A write read twice, in its issue's list and on its own, must be checked in both reads.
# shellcheck disable=SC2016 # The needle is the driver's source text.
mutate 'a write checked in one of its reads only' \
  'else {what: "ask \($r.dispatch_id)", unread: true} end) end];' \
  'else {what: "ask \($r.dispatch_id)", unread: true} end) end] | unique_by(.what);'
# An issue whose read failed must keep a check that says no other write is there from passing.
# shellcheck disable=SC2016 # The needle is the driver's source text.
mutate 'a check that passes beside an issue it could not read' \
  '| if $enumerating and .status == 0 then' '| if false and .status == 0 then'
# The meeting's day is its start's in the office's time zone, not its UTC date.
# shellcheck disable=SC2016 # The needle is the driver's source text.
mutate 'the office'"'"'s day told in UTC' \
  'moment.astimezone(place).date().isoformat()' 'moment.date().isoformat()'
# c-follow must leave out exactly the follow-up's writes of the meeting, never more, never less.
# shellcheck disable=SC2016 # The needles are the driver's source text.
mutate 'a lookup of every meeting'"'"'s writes' \
  'FROM meeting_follow_ups WHERE meeting_id = ? ORDER BY id", (meeting,)' 'FROM meeting_follow_ups ORDER BY id", ()'
mutate 'a lookup that lists writes not sent' 'sent = [row for row in rows if row[0] != ""]' 'sent = rows'
mutate 'a lookup that passes an unread table' \
  $'printf \'follow-up writes UNKNOWN: %s\\n\' "$(one_line "$(result "$dir" writes.error)")" >&2\n    return 2' \
  $'printf \'follow-up writes UNKNOWN: %s\\n\' "$(one_line "$(result "$dir" writes.error)")" >&2\n    return 0'
mutate 'a filter that leaves out everything' $'!(id($1) in recorded)\' "$1" -' $'0\' "$1" -'
mutate 'a filter that compares issue keys as written' 'toupper(field) : field' 'field : field'
mutate 'a filter that reads the writes as ids when the ids file is empty' 'FILENAME == ARGV[1] {' 'FNR == NR {'
wait

[[ "$(<"$mutation_dir/unchanged/status")" == 0 ]] \
  || fail "the self-test of an unchanged copy of the driver does not pass: $(<"$mutation_dir/unchanged/out")"
for index in "${!mutations[@]}"; do
  status=$(<"$mutation_dir/$((index + 1))/status")
  (( status != 124 )) || fail "self-test hung with ${mutations[index]}"
  (( status != 0 )) || fail "self-test passed with ${mutations[index]}"
done
printf 'follow-up acceptance test: the self-test fails each of %d copies of the driver with a check made blind\n' "${#mutations[@]}"
printf 'follow-up acceptance test passed\n'
