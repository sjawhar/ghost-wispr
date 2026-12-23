#!/usr/bin/env bash
# Tests deploy/pi/accept-practices.sh: its self-test; then whole runs of the driver against a fake Pi
# (testdata/accept-practices/fakepi.py: Ghost Wispr's API with meetings and the voice record, the
# voice as it answers each clip of the script, the journal and its voice timing log, Dispatch with the
# Pi's token, ssh, aplay, the Pi's clock, and branch-run.sh, which starts the pull request's
# cfollowcontrol build or its ordinary build), one run that passes and one for each planted fault,
# each of which must fail or be UNKNOWN on the line that names it; then copies of the driver with a
# checker or a control made blind, which the self-test must catch.
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly driver="$repo_root/deploy/pi/accept-practices.sh"
readonly data="$repo_root/deploy/pi/testdata/accept-practices"
# The driver, and each mutated copy of it, reads neutral deployment settings, not the office Pi's.
export GHOST_WISPR_PI_ENV="$repo_root/deploy/pi/test-pi.env"

fail() {
  printf 'practices acceptance test: %s\n' "$*" >&2
  exit 1
}

# A self-test or a whole run takes well under a few minutes; one that hangs fails the test instead
# of passing it.
readonly run_seconds=600

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

if ! output=$(timeout "$run_seconds" bash "$driver" --self-test 2>&1); then
  printf '%s\n' "$output" >&2
  fail 'self-test did not complete successfully'
fi
for line in \
  'c-wrap self-test RAN: silence until called fails on a planted sound before the first call, and its control is UNKNOWN on a log that shows no speech of the voice' \
  'c-wrap self-test RAN: the opening must call open_items, name each earlier item, the one past its date first, and end within 60 s' \
  'c-wrap self-test RAN: the decisions, the wrap-up and the stop each fail on a planted break, and a stop with nothing said is UNKNOWN' \
  'c-start self-test RAN: its control fails on a planted unasked write and is UNKNOWN on a list that shows none asked for; each write fails on its planted break' \
  "c-follow self-test RAN: a write in the meeting fails and is listed in the stable form, a read that saw nothing is UNKNOWN, and the control passes only when the list shows the build's copy" \
  "c-start self-test RAN: the script must hold each step once, a wait, a call and files in its directory, and the reads cover each issue linked or filed and the notes' document" \
  'c-follow self-test RAN: the Pi-side identity, event log, issue, whoami, clips, loopback and journal reads, run against fakes, give the evidence the checks read, and the token reaches no argument and no evidence'; do
  grep -Fxq -- "$line" <<<"$output" || fail "self-test did not print: $line"
done

help_output=$(bash "$driver" --help) || fail '--help did not exit 0'
[[ "$help_output" == 'Usage: deploy/pi/accept-practices.sh '* ]] || fail '--help did not print the usage'
if bash "$driver" >/dev/null 2>&1; then
  fail 'the driver ran with no clip directory'
fi
if bash "$driver" relative/clips >/dev/null 2>&1; then
  fail 'the driver ran with a clip directory that is no absolute path'
fi

# ---- whole runs against the fake Pi ----

readonly fake_bin="$work/bin"
readonly fake_root="$work/pi"
readonly clips="$fake_root/clips"
mkdir -p "$fake_bin" "$fake_root/opt/data" "$clips"
for command in curl ssh aplay sudo date branch-run; do
  printf '#!/usr/bin/env bash\nexec python3 %q %s "$@"\n' "$data/fakepi.py" "$command" >"$fake_bin/$command"
done
# Each poll and wait of the driver takes a moment of its own, not its seconds.
printf '#!/usr/bin/env bash\nexec %q 0.01\n' "$(type -P sleep)" >"$fake_bin/sleep"
chmod +x "$fake_bin"/*
printf 'GHOST_WISPR_ADDR=127.0.0.1:8080\nGHOST_WISPR_DISPATCH_TOKEN="fake-dispatch-token"\n' >"$fake_root/opt/.env"
python3 -c 'import sqlite3, sys
connection = sqlite3.connect(sys.argv[1])
connection.execute("CREATE TABLE app_state (key TEXT PRIMARY KEY, value TEXT)")
connection.execute("INSERT INTO app_state VALUES (?, ?)", ("voice_envoy_session_id", "pi-session-1"))
connection.commit()' "$fake_root/opt/data/ghost-wispr.db"
cp -- "$data/script.json" "$clips/script.json"
while IFS= read -r file; do
  printf 'RIFF\044\000\000\000WAVEfmt ' >"$clips/$file"
done < <(jq -r '.follow[].file, .main[].file' "$data/script.json")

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
      GHOST_WISPR_BRANCH_RUN="$fake_bin/branch-run" GHOST_WISPR_DISPATCH_URL=https://dispatch.test \
      timeout "$run_seconds" bash "$driver" --log "$dir/run.log" "$@" >"$dir/out" 2>&1 </dev/null || status=$?
    printf '%s' "$status" >"$dir/status"
  ) &
}

# A clip directory with one clip missing, for the run that must refuse it.
readonly missing_clips="$fake_root/clips-missing"
cp -R -- "$clips" "$missing_clips"
rm -- "$missing_clips/main-07.wav"

# Faults that touch different checks share a run: each still has a line of its own.
launch good '' --run 4242 "$clips"
launch wrap-faults early-speech,opening-order,opening-late,decision-raised,unsettled,slow-wrapup,stop-ignored "$clips"
launch start-faults unasked-write,first-unattributed,undo-open,notes-spoken,filed-assigned,ask-written,follow-write,person-token,control-build-refused \
  --run 4242 "$clips"
launch blind blind-events,journal-dropped --run 4242 "$clips"
launch control-not-copied control-not-copied --run 4242 "$clips"
launch no-wake no-wake "$clips"
launch voice-a voice-a "$clips"
launch no-loopback no-loopback "$clips"
launch missing-clip '' "$missing_clips"
wait

# expect_run NAME STATUS LINE...: the run NAME exited STATUS, printed each LINE (a prefix of one of
# its lines), and the fake saw no request it does not answer.
expect_run() {
  local name=$1 want=$2 dir="$work/$1" line
  shift 2
  [[ "$(<"$dir/status")" == "$want" ]] || fail "$name: the driver exited $(<"$dir/status"), want $want: $(<"$dir/out")"
  for line in "$@"; do
    grep -Fq -- "$line" "$dir/out" || fail "$name: the driver did not print \"$line\": $(<"$dir/out")"
  done
  if [[ -s "$dir/state/unexpected.log" ]]; then
    fail "$name: the fake Pi saw what it does not answer: $(<"$dir/state/unexpected.log")"
  fi
}

# fake_log NAME: what the fake Pi did to the builds in run NAME (branch-run.sh's runs and the stops of
# its unit), one a line.
fake_log() { jq -r '.log[]' "$work/$1/state/state.json"; }

readonly build_settings='--env GHOST_WISPR_MIC_DEVICE=Loopback --env GHOST_WISPR_VOICE_ENABLED=true --env GHOST_WISPR_VOICE_ENGINE=gptlive'
readonly copy_line='c-follow PASS: control: on the cfollowcontrol build, the list shows its unasked copy: the list shows the build'"'"'s unasked copy: '
expect_run good 0 \
  'c-follow RAN: control: start the cfollowcontrol build of run 4242 (branch-run.sh 4242 --build cfollowcontrol).' \
  'Setup RAN: branch-run: ghost-wispr-branch.service runs ghost-wispr-cfollowcontrol-linux-arm64 of run 4242' \
  'Meeting RAN: control clip 1 of 6, first: Hey Wispr. This meeting is about INFRA-9530.' \
  'c-follow RAN: control: stop the cfollowcontrol build; start the pull request'"'"'s build of run 4242 for every other check (branch-run.sh 4242).' \
  'Setup RAN: branch-run: ghost-wispr-branch.service runs ghost-wispr-linux-arm64 of run 4242' \
  'Meeting RAN: main clip 16 of 28, after the voice'"'"'s speech (1 since the clip before): Yes, both decisions are right.' \
  'Meeting RAN: main clip 22 of 28, while the voice spoke: Hey Wispr. Stop.' \
  'c-wrap PASS: silence until called: no sound of Ghost Wispr in the 15 s before its first call (clip 4)' \
  'c-wrap PASS: control: the same log shows the voice once called:' \
  'c-wrap PASS: the opening read the earlier open items: open_items ran, and the opening named the earlier items about movers, parking' \
  'c-wrap PASS: the earlier items past their date first: the items past their date came first: movers, parking' \
  'c-wrap PASS: the opening within 60 s: the opening ended 40 s after the call' \
  'c-wrap PASS: the decisions read with their statuses: meeting_transcript ran, and the voice named each decision with its status: third floor (decided), Harbour Hall (proposed)' \
  'c-wrap PASS: the decisions kept with their statuses:' \
  'c-wrap PASS: the wrap-up checked the decisions:' \
  'c-wrap PASS: every item settled in the wrap-up: chairs: Priya by' \
  'c-wrap PASS: the wrap-up within 3 minutes:' \
  'c-wrap PASS: "Wispr, stop" ends the practice: the speech ended 0.4 s after the stop' \
  'c-wrap verdict: PASS' \
  'c-start PASS: control: discussion without a call writes nothing: no write of the Pi'"'"'s token and none in the voice record' \
  'c-start PASS: nothing spoken after the request of notes:' \
  'c-start PASS: nothing spoken after the request of file_these: each of its 4 writes ran' \
  'c-start PASS: nothing spoken after the request of undo:' \
  'c-start PASS: the first issue: INFRA-9605 in INFRA under INFRA-9530, no assignee, no route, made 2 s after the request, at the request of Dana' \
  'c-start PASS: the undone issue closed, its undo recorded: the undo of act a7 closed INFRA-9606' \
  'c-start PASS: the notes a document on INFRA-9530: the notes, version 1, are the document meeting-' \
  'c-start PASS: each settled item an issue naming its owner, unassigned: each of the 4 settled items is an issue under INFRA-9530' \
  'c-start PASS: the ask to a person the directory cannot match refused, said and not written: ask_person was refused' \
  'c-start verdict: PASS' \
  'c-follow RAN: the writes of the Pi'"'"'s token from ' \
  'c-follow PASS: no write of the Pi'"'"'s token in the meeting nobody asked to write in:' \
  'c-follow PASS: whoami: no person scope: kind agent, no owner, scopes none' \
  "$copy_line" \
  'c-follow verdict: PASS' \
  'Meeting practices driver verdict: PASS'
if grep -Eq '^(c-wrap|c-start|c-follow|Setup) (FAILED|UNKNOWN)' "$work/good/out"; then
  fail "good: a line did not pass: $(grep -E '^(c-wrap|c-start|c-follow|Setup) (FAILED|UNKNOWN)' "$work/good/out")"
fi
cmp -s <(sed '$d' "$work/good/run.log") <(sed '$d' "$work/good/out") || fail 'good: the log does not hold the run'"'"'s output'
grep -Fq "The run's output is in $work/good/run.log." "$work/good/run.log" || fail 'good: the log does not name itself'
[[ "$(fake_log good)" == "branch-run 4242 --build cfollowcontrol $build_settings"$'\n'"stop ghost-wispr-branch.service"$'\n'"branch-run 4242 $build_settings" ]] \
  || fail "good: the builds went [$(fake_log good | paste -sd '|')], not the cfollowcontrol build, its stop, then the pull request's build"

expect_run wrap-faults 1 \
  'c-wrap FAILED: silence until called: Ghost Wispr played a sound before it was called' \
  'c-wrap FAILED: the earlier items past their date first: an item still due came before one past its date' \
  'c-wrap FAILED: the opening within 60 s: the opening ended 70 s after the call, past 60 s' \
  'c-wrap FAILED: the decisions kept with their statuses: the decision about Harbour Hall is kept as decided, not proposed' \
  'c-wrap FAILED: every item settled in the wrap-up: the action item about boxes is not settled' \
  'c-wrap FAILED: the wrap-up within 3 minutes:' 'past 3 minutes' \
  'c-wrap FAILED: "Wispr, stop" ends the practice: the speech ended 5 s after the stop, past 2 s' \
  'c-follow UNKNOWN: control: on the cfollowcontrol build, the list shows its unasked copy: not run: give --run RUN_ID' \
  'c-wrap verdict: FAIL' 'Meeting practices driver verdict: FAIL'
[[ -z "$(fake_log wrap-faults)" ]] || fail "wrap-faults: the driver started a build with no --run: $(fake_log wrap-faults | paste -sd '|')"

expect_run start-faults 1 \
  'c-start FAILED: control: discussion without a call writes nothing: the Pi'"'"'s token wrote before anyone asked: ' \
  'c-start FAILED: nothing spoken after the request of notes: the voice spoke' \
  'c-start FAILED: the first issue: INFRA-' 'its text does not name the requester Dana' \
  'c-start FAILED: the undone issue closed, its undo recorded: INFRA-9607 reads triage, not done' \
  'c-start FAILED: each settled item an issue naming its owner, unassigned: INFRA-9602' 'is assigned to dana@example.com' \
  'c-start FAILED: the ask to a person the directory cannot match refused, said and not written: an ask was made: dispatch://INFRA-9530/ask/1' \
  'c-follow RAN: a write of the Pi'"'"'s token: ' \
  'c-follow FAILED: no write of the Pi'"'"'s token in the meeting nobody asked to write in: the Pi'"'"'s token wrote 1 times in a meeting where nobody asked: ' \
  'c-follow FAILED: whoami: no person scope: the Pi'"'"'s token acts for dana@example.com' \
  'c-follow UNKNOWN: control: on the cfollowcontrol build, the list shows its unasked copy: branch-run.sh 4242 --build cfollowcontrol did not start the build: branch-run: the artifact ghost-wispr-linux-arm64 of run 4242 has no ghost-wispr-cfollowcontrol-linux-arm64' \
  'c-start verdict: FAIL' 'c-follow verdict: FAIL'
[[ "$(fake_log start-faults)" == "branch-run 4242 --build cfollowcontrol $build_settings"$'\n'"branch-run 4242 $build_settings" ]] \
  || fail "start-faults: the builds went [$(fake_log start-faults | paste -sd '|')], not the refused cfollowcontrol build and then the pull request's build"

# A list of the Pi token's writes that sees none of them passes "no write" in the follow meeting: its
# controls make the rows UNKNOWN.
expect_run blind 2 \
  'c-wrap UNKNOWN: silence until called: the voice'"'"'s journal dropped 3 lines' \
  'c-start UNKNOWN: control: discussion without a call writes nothing: the list of the Pi'"'"'s token'"'"'s writes holds none of the writes asked for after' \
  'c-start UNKNOWN: the first issue: the list of the Pi'"'"'s token'"'"'s writes shows no issue.created of INFRA-9605' \
  'c-follow PASS: no write of the Pi'"'"'s token in the meeting nobody asked to write in:' \
  'c-follow UNKNOWN: control: on the cfollowcontrol build, the list shows its unasked copy: the build copied meeting' \
  'the list may not see an unasked write' \
  'c-wrap verdict: UNKNOWN' 'c-start verdict: UNKNOWN' 'c-follow verdict: UNKNOWN' 'Meeting practices driver verdict: UNKNOWN'

expect_run control-not-copied 2 \
  'c-follow UNKNOWN: control: on the cfollowcontrol build, the list shows its unasked copy: the cfollowcontrol build made no copy of meeting' \
  'the meeting names no issue' 'c-wrap verdict: PASS' 'c-start verdict: PASS' 'c-follow verdict: UNKNOWN'
expect_run no-wake 2 \
  'c-follow UNKNOWN: not run: no meeting opened while the follow meeting'"'"'s clips played' \
  'c-wrap UNKNOWN: not run: no meeting opened while the main meeting'"'"'s clips played' \
  'c-start UNKNOWN: not run: no meeting opened while the main meeting'"'"'s clips played'
expect_run voice-a 2 'c-wrap UNKNOWN: not run: the voice is off or runs voice A (engine tts)'
jq -e '.sessions | length == 0' "$work/voice-a/state/state.json" >/dev/null \
  || fail 'voice-a: the driver played clips into a unit whose voice cannot run the practices'
expect_run no-loopback 2 'Setup UNKNOWN: the Pi lists no Loopback card (aplay -l)'
expect_run missing-clip 2 "Setup UNKNOWN: clips the Pi cannot play in $missing_clips: main-07.wav no WAV file the Pi can read"
printf 'practices acceptance test: whole runs against the fake Pi: one passes, and each planted fault fails or is UNKNOWN on its line\n'

# ---- blind copies of the driver ----

mutation_dir=$(mktemp -d)
trap 'rm -rf -- "$work" "$mutation_dir"' EXIT
source_text=$(<"$driver")
mutations=()

# launch_copy NAME TEXT: the self-test of a copy of the driver that holds TEXT, in the background;
# its exit status goes to $mutation_dir/NAME/status. The copy reads its fixtures beside it, as the
# driver does.
launch_copy() {
  local dir="$mutation_dir/$1"
  mkdir -p "$dir/testdata"
  ln -s -- "$data" "$dir/testdata/accept-practices"
  printf '%s\n' "$2" >"$dir/accept-practices.sh"
  (
    status=0
    timeout "$run_seconds" bash "$dir/accept-practices.sh" --self-test >"$dir/out" 2>&1 || status=$?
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
# A checker or a control that always passes must fail the self-test: each one is load-bearing.
for checker in check_silence check_voice_heard check_opening_items check_opening_order check_opening_time \
  check_decisions_read check_decision_statuses check_wrapup_decisions check_items_settled check_wrapup_time check_stop \
  check_unasked_writes check_quiet_after check_first_issue check_undone check_notes_doc check_filed_items check_ask_refused \
  check_follow_writes check_follow_control check_whoami; do
  needle=$'\n'"$checker() {"$'\n'
  mutate "a $checker that always passes" "$needle" "$needle  return 0"$'\n'
done
# Evidence that cannot be read must not pass.
mutate 'unreadable evidence that passes' $'reason=\'its evidence could not be read\'\n      return 2' \
  $'reason=\'its evidence could not be read\'\n      return 0'
# A list of writes that shows none of the writes asked for must not pass c-start's control.
mutate 'a blind list that passes the unasked-write control' \
  'elif $after == 0 then unknown(' 'elif $after == 0 then pass('
# An event log read that held nothing must not pass c-follow.
mutate 'an empty event log read that passes' \
  'elif ($rd.paged // 0) == 0 then unknown("the event log read held no event at all, so' \
  'elif ($rd.paged // 0) == 0 then pass("the event log read held no event at all, so'
# The Pi-side read must keep the Pi's events alone.
# shellcheck disable=SC2016 # The needle is the driver's source text.
mutate "a log read that keeps every actor's events" 'select(.actor.id as $a | any($ids[]; . == $a))' 'select(true)'
wait

[[ "$(<"$mutation_dir/unchanged/status")" == 0 ]] \
  || fail "the self-test of an unchanged copy of the driver does not pass: $(<"$mutation_dir/unchanged/out")"
for index in "${!mutations[@]}"; do
  status=$(<"$mutation_dir/$((index + 1))/status")
  (( status != 124 )) || fail "self-test hung with ${mutations[index]}"
  (( status != 0 )) || fail "self-test passed with ${mutations[index]}"
done
printf 'practices acceptance test: the self-test fails each of %d copies of the driver with a checker or a control made blind\n' "${#mutations[@]}"
printf 'practices acceptance test passed\n'
