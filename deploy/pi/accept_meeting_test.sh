#!/usr/bin/env bash
# Tests deploy/pi/accept-meeting.sh: its self-test; then whole runs of the driver against a fake Pi
# (testdata/accept-meeting/fakepi.py: Ghost Wispr's API with meetings, Drive, the Envoy hub's NATS
# subscription, ssh, systemctl, aplay, the journal, and branch-run.sh, which starts the pull
# request's citemscontrol build or its ordinary build), one run that passes and one for each planted
# fault, each of which must fail or be UNKNOWN on the line that names it; then copies of the driver
# with a checker or a control made blind, which the self-test must catch.
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly driver="$repo_root/deploy/pi/accept-meeting.sh"
readonly data="$repo_root/deploy/pi/testdata/accept-meeting"
# The driver, and each mutated copy of it, reads neutral deployment settings, not the office Pi's.
export GHOST_WISPR_PI_ENV="$repo_root/deploy/pi/test-pi.env"

fail() {
  printf 'meeting acceptance test: %s\n' "$*" >&2
  exit 1
}

# A self-test or a whole run takes well under a minute; one that hangs fails the test instead of
# passing it.
readonly run_seconds=300

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

if ! output=$(timeout "$run_seconds" bash "$driver" --self-test 2>&1); then
  printf '%s\n' "$output" >&2
  fail 'self-test did not complete successfully'
fi
for line in \
  'c-notes self-test RAN: the shape check passes the three planted versions and fails each planted break' \
  'c-notes self-test RAN: the planted-quote control fails a copy of the notes with a quoted sentence, marked and unmarked, and is UNKNOWN when the check is blind' \
  "c-notes self-test RAN: times, the meeting's end and the issue named each fail on a planted break" \
  'c-notes self-test RAN: the 15-minute bound passes, fails and is UNKNOWN across it, and names its limit when no journal line times the refinement' \
  "c-notes self-test RAN: Drive's notes file must be the one Markdown file and read word for word as the API's notes" \
  'c-notes self-test RAN: the version after the merge must replace the notes, after an emptied version, with the merged session alone' \
  'c-notes self-test RAN: a whole planted version passes, and fails with a quote, a stale Drive copy or a late sync' \
  'c-items self-test RAN: the deleted phrase must be in each read before the delete and in none after it' \
  "c-items self-test RAN: the count needs one notification for each version listed and fails without the deletion version's, and its control on the citemscontrol build passes only when the count falls short by the version the build's journal names as not sent" \
  'c-items self-test RAN: each notification needs its fields and no words of the meeting, and its route the meeting' \
  'c-notes self-test RAN: the Pi-side token, Drive, journal, loopback and recording reads, run against fakes, give the evidence the checks read, and no token reaches an argument or the evidence'; do
  grep -Fxq -- "$line" <<<"$output" || fail "self-test did not print: $line"
done

help_output=$(bash "$driver" --help) || fail '--help did not exit 0'
[[ "$help_output" == 'Usage: deploy/pi/accept-meeting.sh '* ]] || fail '--help did not print the usage'
if bash "$driver" >/dev/null 2>&1; then
  fail 'the driver ran with neither a recording nor --meeting'
fi

# ---- whole runs against the fake Pi ----

readonly fake_bin="$work/bin"
readonly fake_root="$work/pi"
mkdir -p "$fake_bin" "$fake_root/opt"
for command in curl ssh systemctl aplay sudo nats branch-run; do
  printf '#!/usr/bin/env bash\nexec python3 %q %s "$@"\n' "$data/fakepi.py" "$command" >"$fake_bin/$command"
done
# Each poll of the driver waits a moment of its own, not its 15 s.
printf '#!/usr/bin/env bash\nexec %q 0.01\n' "$(type -P sleep)" >"$fake_bin/sleep"
cat >"$fake_bin/openssl" <<'EOF'
#!/usr/bin/env bash
while (( $# > 0 )); do
  if [[ "$1" == -in ]]; then
    exec cat -- "$2"
  fi
  shift
done
exit 1
EOF
chmod +x "$fake_bin"/*
printf 'device certificate' >"$fake_root/opt/device.crt"
printf 'device key' >"$fake_root/opt/key.pem"
jq -n --arg opt "$fake_root/opt" '{cert_configs: {workload: {cert_path: "\($opt)/device.crt", key_path: "\($opt)/key.pem"}}}' \
  >"$fake_root/opt/certificate_config.json"
jq -n --arg config "$fake_root/opt/certificate_config.json" '{type: "external_account",
  audience: "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/ghost-wispr/providers/ghost-wispr",
  subject_token_type: "urn:ietf:params:oauth:token-type:mtls", token_url: "https://sts.test/v1/token",
  service_account_impersonation_url: "https://iam.test/v1/projects/-/serviceAccounts/ghost-wispr@test.iam.gserviceaccount.com:generateAccessToken",
  credential_source: {certificate: {certificate_config_location: $config}}}' >"$fake_root/opt/google-credentials.json"
readonly recording="$fake_root/meeting.wav"
printf 'RIFF\044\000\000\000WAVEfmt ' >"$recording"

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
      GHOST_WISPR_BRANCH_RUN="$fake_bin/branch-run" \
      timeout "$run_seconds" bash "$driver" --log "$dir/run.log" "$@" >"$dir/out" 2>&1 </dev/null || status=$?
    printf '%s' "$status" >"$dir/status"
  ) &
}

# Faults that touch different checks share a run: each still has a line of its own.
launch good '' --run 4242 "$recording"
launch notes-faults quote-in-notes,no-issue,late-notes,stale-drive,appended "$recording"
launch items-faults phrase-kept,drop-deletion-publish,duplicate-publish,title-in-payload,two-files,control-build-refused \
  --run 4242 "$recording"
launch control-stop control-file-other,call-at-stop --run 4242 "$recording"
launch missed-notes no-notes,late-notes "$recording"
launch unreadable meeting-unreadable "$recording"
launch blind blind-nats,no-journal "$recording"
launch meeting-form meeting-form --meeting meeting-20261222T150010Z
launch open-meeting open-meeting "$recording"
launch no-wake no-wake "$recording"
launch no-loopback no-loopback "$recording"
launch voice-a voice-a "$recording"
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

# check_control_file NAME: sets control_file to the file that run NAME named to the citemscontrol
# build, which the driver must have made in the Pi's runtime directory and removed by the run's end.
check_control_file() {
  control_file=$(jq -r '.control_files[0] // ""' "$work/$1/state/state.json")
  [[ "$control_file" == "$work/$1/state/runtime/ghost-wispr-citems-control."?????????? ]] \
    || fail "$1: the citemscontrol build's control file is ${control_file:-none}, not one the driver made in the Pi's runtime directory"
  [[ ! -e "$control_file" ]] || fail "$1: the driver left the control file $control_file on the Pi"
  [[ "$(jq -r '.control_files | length' "$work/$1/state/state.json")" == 1 ]] \
    || fail "$1: the driver named a control file to more than one build: $(jq -c '.control_files' "$work/$1/state/state.json")"
}

readonly build_settings='--env GHOST_WISPR_MIC_DEVICE=Loopback --env GHOST_WISPR_VOICE_ENABLED=true --env GHOST_WISPR_VOICE_ENGINE=gptlive'
expect_run good 0 \
  'c-items RAN: control: start the citemscontrol build of run 4242 (branch-run.sh 4242 --build citemscontrol).' \
  'c-items RAN: control: made the control file ' \
  'Setup RAN: branch-run: ghost-wispr-branch.service runs ghost-wispr-citemscontrol-linux-arm64 of run 4242' \
  'Setup RAN: meeting meeting-20261222T140010Z opened and holds session 20261222140005' \
  'c-items RAN: control: name meeting meeting-20261222T140010Z in the control file ' \
  'c-items RAN: control: choose "Delete text" on segment 211 revision 1 of session 20261222140240: DELETE /api/sessions/20261222140240/segments/211?mode=text&revision=1' \
  'c-items RAN: control: removed the control file ' \
  'c-items RAN: control: stop the citemscontrol build; start the pull request'"'"'s build of run 4242 for every other check (branch-run.sh 4242).' \
  'Setup RAN: branch-run: ghost-wispr-branch.service runs ghost-wispr-linux-arm64 of run 4242' \
  'Setup RAN: meeting meeting-20261222T150010Z opened and holds session 20261222150005' \
  'Setup RAN: meeting meeting-20261222T150010Z holds sessions 20261222150005 20261222150240.' \
  "c-notes PASS: notes in the notes' shape, quoting nobody:" \
  'c-notes PASS: control: a planted quote fails the shape check: a copy with' \
  'c-notes PASS: times: 4 decisions, action items and open questions, each at a time within the meeting' \
  'c-notes PASS: issue SANDBOX-1:' \
  "c-notes PASS: Drive's notes file: notes.md (N1) reads word for word as the API's notes_markdown" \
  'c-notes PASS: on the API within 15 minutes: there at most' \
  'c-notes PASS: in Drive within 15 minutes:' \
  'c-notes RAN: merge the meeting'"'"'s sessions 20261222150005 20261222150240 (POST /api/sessions/merge).' \
  'c-notes PASS: the merge made a new version: the merge took the notes from version 1 to 3' \
  'c-notes PASS: the meeting holds the merged session: the meeting holds the merged session 20261222150005-merged' \
  "c-notes PASS: the new version replaces the notes: the old version's notes are gone from the new version" \
  'c-notes verdict: PASS' \
  'c-items PASS: notes hold the phrase (control): the phrase is there' \
  'c-items RAN: choose "Delete text" on segment 105 revision 1: DELETE /api/sessions/20261222150005-merged/segments/105?mode=text&revision=1' \
  'c-items PASS: the deletion made a new version: the deletion took the notes from version 3 to 5' \
  'c-items PASS: notes: no word of the phrase' \
  'c-items PASS: items: no word of the phrase' \
  "c-items PASS: Drive's notes file: no word of the phrase" \
  'c-items PASS: one notification for each version: one notification for each of versions 1 to 5' \
  "c-items PASS: control: on the citemscontrol build, the count falls short by one: on the citemscontrol build the count falls short by one, as it must: no notification for version 2; (versions 1 to 3 listed, 2 notifications delivered); the build's journal names version 2 of meeting meeting-20261222T140010Z as not sent" \
  'c-items PASS: notification evt-3 (version 1): fields: session 20261222150005 at https://ghost-wispr.example-tailnet.ts.net/api/sessions/20261222150005, meeting meeting-20261222T150010Z' \
  'c-items PASS: notification evt-7: no words of the meeting' \
  'c-items PASS: route https://ghost-wispr.example-tailnet.ts.net/api/meetings/meeting-20261222T150010Z: the route answers with meeting meeting-20261222T150010Z' \
  "c-items PASS: the newest notification's route holds no word of the phrase: no word of the phrase" \
  'c-items verdict: PASS' \
  'Meeting notes driver verdict: PASS'
if grep -Eq '^(c-notes|c-items|Setup) (FAILED|UNKNOWN)' "$work/good/out"; then
  fail "good: a line did not pass: $(grep -E '^(c-notes|c-items|Setup) (FAILED|UNKNOWN)' "$work/good/out")"
fi
cmp -s <(sed '$d' "$work/good/run.log") <(sed '$d' "$work/good/out") || fail 'good: the log does not hold the run'"'"'s output'
grep -Fq "The run's output is in $work/good/run.log." "$work/good/run.log" || fail 'good: the log does not name itself'
check_control_file good
[[ "$(fake_log good)" == "branch-run 4242 --build citemscontrol $build_settings --env GHOST_WISPR_CITEMS_CONTROL_MEETING_FILE=$control_file"$'\n'"stop ghost-wispr-branch.service"$'\n'"branch-run 4242 $build_settings" ]] \
  || fail "good: the builds went [$(fake_log good | paste -sd '|')], not the citemscontrol build with its control file, its stop, then the pull request's build"
[[ -e "$work/good/state/runtime/ghost-wispr-temporary-unit.lock" ]] \
  || fail 'good: the stop of the citemscontrol build took no lock of the temporary units on the Pi'

expect_run notes-faults 1 \
  "c-notes FAILED: notes in the notes' shape, quoting nobody: the notes quote: a quotation mark in bottom line statement 2" \
  "c-notes FAILED: issue SANDBOX-1: the notes' issues do not name SANDBOX-1" \
  'c-notes FAILED: on the API within 15 minutes: not there' \
  'c-notes FAILED: in Drive within 15 minutes: not there' \
  "c-notes FAILED: Drive's notes file: notes.md (N1) differs from the API's notes_markdown" \
  "c-notes FAILED: the new version replaces the notes: the new version's notes hold the old version's whole" \
  'its issues (none) do not name SANDBOX-1' \
  "c-items UNKNOWN: control: on the citemscontrol build, the count falls short by one: not run: give --run RUN_ID" \
  'c-notes verdict: FAIL' 'Meeting notes driver verdict: FAIL'
[[ -z "$(fake_log notes-faults)" ]] || fail "notes-faults: the driver started a build with no --run: $(fake_log notes-faults | paste -sd '|')"
expect_run items-faults 1 \
  "c-notes FAILED: Drive's notes file: the folder holds 2 Markdown files: notes.md, notes (1).md" \
  'c-items FAILED: notes: a word of the phrase is still there' \
  "c-items FAILED: the newest notification's route holds no word of the phrase: a word of the phrase is still there" \
  'c-items FAILED: one notification for each version: version 1 arrived 2 times; no notification for version 4;' \
  'c-items FAILED: notification evt-1: no words of the meeting: the payload carries title' \
  'c-items UNKNOWN: control: on the citemscontrol build, the count falls short by one: branch-run.sh 4242 --build citemscontrol did not start the build: branch-run: the artifact ghost-wispr-linux-arm64 of run 4242 has no ghost-wispr-citemscontrol-linux-arm64' \
  'c-items verdict: FAIL'
check_control_file items-faults
[[ "$(fake_log items-faults)" == "branch-run 4242 --build citemscontrol $build_settings --env GHOST_WISPR_CITEMS_CONTROL_MEETING_FILE=$control_file"$'\n'"branch-run 4242 $build_settings" ]] \
  || fail "items-faults: the builds went [$(fake_log items-faults | paste -sd '|')], not the refused citemscontrol build and then the pull request's build"
expect_run control-stop 2 \
  'c-items RAN: control: name meeting meeting-20261222T140010Z in the control file ' \
  'c-items UNKNOWN: control: on the citemscontrol build, the count falls short by one: the count did not fall short on the citemscontrol build (one notification for each of versions 1 to 3)' \
  "c-items RAN: control: stop the citemscontrol build; start the pull request's build of run 4242 for every other check (branch-run.sh 4242)." \
  'Setup UNKNOWN: the driver did not stop the citemscontrol build: the recorder is busy (call live); ghost-wispr-branch.service was not stopped' \
  'c-notes UNKNOWN: not run:' 'c-items UNKNOWN: not run:' 'Meeting notes driver verdict: UNKNOWN'
check_control_file control-stop
[[ "$(fake_log control-stop)" == "branch-run 4242 --build citemscontrol $build_settings --env GHOST_WISPR_CITEMS_CONTROL_MEETING_FILE=$control_file" ]] \
  || fail "control-stop: the builds went [$(fake_log control-stop | paste -sd '|')], not the citemscontrol build alone, left running while a call is live"
expect_run missed-notes 1 \
  'c-notes RAN: the first notes: no notes at a generation past -1 in 45 minutes' \
  'c-notes PASS: meeting ended:' \
  'c-notes FAILED: on the API within 15 minutes: not there' \
  'c-notes verdict: FAIL' 'Meeting notes driver verdict: FAIL'
expect_run unreadable 2 \
  'c-notes UNKNOWN: reads of the meeting: no read of meeting meeting-20261222T150010Z answered' \
  'c-notes verdict: UNKNOWN' 'Meeting notes driver verdict: UNKNOWN'
expect_run blind 2 \
  'c-items UNKNOWN: one notification for each version: no notification of the meeting arrived' \
  'c-items UNKNOWN: control: on the citemscontrol build, the count falls short by one: not run' \
  'c-notes PASS: on the API within 15 minutes: there at most' \
  'timed from the first read that showed the refinement completed, as the Pi'"'"'s journal holds no line of its completion' \
  'c-notes verdict: PASS' 'Meeting notes driver verdict: UNKNOWN'
expect_run meeting-form 2 'c-notes verdict: PASS' \
  'c-items UNKNOWN: one notification for each version: version 1 was made before the subscriber started and was not seen'
expect_run open-meeting 2 'Setup UNKNOWN: meeting meeting-20261222T150010Z is open: run outside meetings' \
  'c-notes UNKNOWN: not run:' 'c-items UNKNOWN: not run:'
jq -e '.sessions | length == 0' "$work/open-meeting/state/state.json" >/dev/null \
  || fail 'open-meeting: the driver played the recording into an open meeting'
expect_run no-wake 2 'Setup UNKNOWN: no meeting opened while' 'c-notes UNKNOWN: not run:'
expect_run no-loopback 2 'Setup UNKNOWN: the Pi lists no Loopback card (aplay -l)'
expect_run voice-a 2 'Setup UNKNOWN: the voice is off or runs voice A (engine tts)'
printf 'meeting acceptance test: whole runs against the fake Pi: one passes, and each planted fault fails or is UNKNOWN on its line\n'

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
  ln -s -- "$data" "$dir/testdata/accept-meeting"
  printf '%s\n' "$2" >"$dir/accept-meeting.sh"
  (
    status=0
    timeout "$run_seconds" bash "$dir/accept-meeting.sh" --self-test >"$dir/out" 2>&1 || status=$?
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
for checker in check_notes_shape check_quote_control check_within_bound check_drive_notes check_replaces \
  check_absent check_notification_count check_control_shortfall check_notification_fields check_no_words; do
  needle=$'\n'"$checker() {"$'\n'
  mutate "a $checker that always passes" "$needle" "$needle  return 0"$'\n'
done
# The shape check must count a run of ten words of the transcript as a quote, not only a mark.
# shellcheck disable=SC2016 # The needle is the driver's source text.
mutate 'a shape check that sees only quotation marks' \
  'quoted=$(shared_runs "$quote_run" "$transcript" "$(notes_field_lines "$notes")")' 'quoted='
# An empty delivered list must not pass as one notification for each version.
mutate 'an empty delivered list that passes' \
  $'cannot be told from a publisher that sent nothing\'\n    return 2' \
  $'cannot be told from a publisher that sent nothing\'\n    return 0'
wait

[[ "$(<"$mutation_dir/unchanged/status")" == 0 ]] \
  || fail "the self-test of an unchanged copy of the driver does not pass: $(<"$mutation_dir/unchanged/out")"
for index in "${!mutations[@]}"; do
  status=$(<"$mutation_dir/$((index + 1))/status")
  (( status != 124 )) || fail "self-test hung with ${mutations[index]}"
  (( status != 0 )) || fail "self-test passed with ${mutations[index]}"
done
printf 'meeting acceptance test: the self-test fails each of %d copies of the driver with a checker or a control made blind\n' "${#mutations[@]}"
printf 'meeting acceptance test passed\n'
