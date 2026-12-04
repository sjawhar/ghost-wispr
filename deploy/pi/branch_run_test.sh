#!/usr/bin/env bash
# Runs deploy/pi/branch-run.sh against a fake Pi and a fake gh, and checks the run it starts: it
# copies the binary ghost-wispr-linux-arm64 of a successful pull_request run of the Release
# workflow, checked against the artifact's .sha256 before anything on the Pi changes; it stops
# ghost-wispr.service, then starts the binary as the transient user unit ghost-wispr-branch, with
# RuntimeMaxSec=2h and an ExecStopPost that starts ghost-wispr.service again; so the release's
# service runs again when the build exits, and when the unit reaches its 2 hours. Each refusal
# starts and stops no unit on the Pi.
#
# The fakes: ssh runs the remote command here; gh serves fixture workflow runs and their artifact;
# curl serves the Pi's /api/status; systemctl and systemd-run keep each user unit's state in a
# directory. The test ends a unit as systemd does: when the unit's program exits, or once it has run
# for its RuntimeMaxSec, it runs the unit's ExecStopPost commands in order. So a pass shows the
# commands the script gives systemd, not that systemd runs them on the Pi.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
readonly script="$script_dir/branch-run.sh"
readonly release_unit="$script_dir/files/ghost-wispr.service"
work=$(mktemp -d)
readonly work
trap 'rm -rf -- "$work"' EXIT

name=setup
fail() {
  printf 'branch run test FAILED: %s: %s\n' "$name" "$*" >&2
  exit 1
}

# The script reads neutral deployment settings: the Pi is ghost-wispr.example-tailnet.ts.net.
export GHOST_WISPR_PI_ENV="$script_dir/test-pi.env"
export TEST_PI=ghost-wispr@ghost-wispr.example-tailnet.ts.net
export TEST_WEB=$work/web TEST_RUNS=$work/runs TEST_UNITS=$work/units TEST_LOG=$work/log
export XDG_RUNTIME_DIR=$work/run
readonly bin=$work/bin
mkdir -p -- "$bin" "$TEST_WEB" "$TEST_RUNS" "$TEST_UNITS" "$TEST_LOG"

# The fake ssh records its arguments, then runs the remote command it was given here, as a Pi's
# shell would, with its standard input. TEST_CORRUPT_COPY adds a byte to the input of the command
# that copies a file, as a copy that went wrong would.
cat >"$bin/ssh" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$TEST_LOG/ssh"
args=("$@")
while [[ ${args[0]} == -* ]]; do
  case ${args[0]} in
    -o) args=("${args[@]:2}") ;;
    *) args=("${args[@]:1}") ;;
  esac
done
[[ ${args[0]} == "$TEST_PI" ]] || { echo "fake ssh: unexpected host ${args[0]}" >&2; exit 255; }
command=${args[*]:1}
if [[ -n ${TEST_CORRUPT_COPY:-} && $command == *'cat >'* ]]; then
  { cat; printf 'x'; } | bash -c "$command"
  exit
fi
exec bash -c "$command"
EOF

# The fake gh answers two commands, each for sjawhar/ghost-wispr alone, and records each. `gh api`
# of a workflow run serves TEST_RUNS/<id>.json. `gh run download` of a run's artifact
# ghost-wispr-linux-arm64 puts the files of TEST_RUNS/<id>.artifact in the directory -D names, each
# without its mode, so the test does not depend on the mode an artifact keeps. Each fails as gh does
# when there is none. TEST_START_DURING_DOWNLOAD names a unit that takes the release's place while
# the artifact downloads, as another member's run would: the release stops, and the unit runs.
cat >"$bin/gh" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$TEST_LOG/gh"
if [[ ${1:-} == api && $# -eq 2 && $2 =~ ^repos/sjawhar/ghost-wispr/actions/runs/([0-9]+)$ ]]; then
  run=$TEST_RUNS/${BASH_REMATCH[1]}.json
  [[ -f $run ]] || { echo 'gh: Not Found (HTTP 404)' >&2; exit 1; }
  exec cat -- "$run"
fi
[[ ${1:-} == run && ${2:-} == download ]] || { echo "fake gh: unexpected command: $*" >&2; exit 1; }
shift 2
id='' repo='' artifact='' dir=.
while (($# > 0)); do
  case $1 in
    -R | -n | -D)
      (($# > 1)) || { echo "fake gh: $1 needs a value" >&2; exit 1; }
      case $1 in
        -R) repo=$2 ;;
        -n) artifact=$2 ;;
        -D) dir=$2 ;;
      esac
      shift 2
      ;;
    -*) echo "fake gh: unknown flag $1" >&2; exit 1 ;;
    *) id=$1; shift ;;
  esac
done
[[ $repo == sjawhar/ghost-wispr && $artifact == ghost-wispr-linux-arm64 && $id =~ ^[0-9]+$ ]] \
  || { echo "fake gh: not a download of the artifact ghost-wispr-linux-arm64 of a run of sjawhar/ghost-wispr" >&2; exit 1; }
[[ -d $TEST_RUNS/$id.artifact ]] || { echo 'no valid artifacts found to download' >&2; exit 1; }
mkdir -p -- "$dir"
for file in "$TEST_RUNS/$id.artifact"/*; do
  cp -- "$file" "$dir/"
  chmod 0644 "$dir/${file##*/}"
done
if [[ -n ${TEST_START_DURING_DOWNLOAD:-} ]]; then
  echo inactive >"$TEST_UNITS/ghost-wispr.state"
  echo active >"$TEST_UNITS/$TEST_START_DURING_DOWNLOAD.state"
fi
EOF

# The fake curl, the Pi's, serves the file of TEST_WEB that its URL names (each character outside
# [A-Za-z0-9._-] made _), and fails as curl -f does on a 404 when there is none. A file with the
# suffix .<n> answers the n-th request of its URL in place of it, as a status that changes between
# two reads.
cat >"$bin/curl" <<'EOF'
#!/usr/bin/env bash
out='' url=''
while (($# > 0)); do
  case $1 in
    -o | --output | --max-time) [[ $1 == --max-time ]] || out=$2; shift 2 ;;
    -*) shift ;;
    *) url=$1; shift ;;
  esac
done
printf '%s\n' "$url" >>"$TEST_LOG/curl"
file=$TEST_WEB/${url//[^A-Za-z0-9._-]/_}
asked=$(grep -cxF -- "$url" "$TEST_LOG/curl")
[[ ! -f $file.$asked ]] || file=$file.$asked
if [[ ! -f $file ]]; then
  echo "curl: (22) The requested URL returned error: 404" >&2
  exit 22
fi
if [[ -n $out ]]; then cp -- "$file" "$out"; else cat -- "$file"; fi
EOF

# The fake systemctl keeps each user unit's state in TEST_UNITS/<unit>.state and logs each start and
# stop to TEST_LOG/events. is-active prints the state of each unit it names, one a line, and exits
# 0 when one of them is active, as systemctl does. TEST_FAIL_STOP makes a stop fail and change
# nothing, as a stop that times out does.
cat >"$bin/systemctl" <<'EOF'
#!/usr/bin/env bash
[[ ${1:-} == --user ]] || { echo "fake systemctl: not a user manager's command: $*" >&2; exit 1; }
verb=$2 quiet='' units=()
for arg in "${@:3}"; do
  case $arg in
    --quiet) quiet=1 ;;
    --no-block) ;;
    -*) echo "fake systemctl: unknown option $arg" >&2; exit 1 ;;
    *.service) units+=("$arg") ;;
    *) echo "fake systemctl: not a unit: $arg" >&2; exit 1 ;;
  esac
done
((${#units[@]} > 0)) || { echo "fake systemctl: no unit in: $*" >&2; exit 1; }
case $verb in
  is-active)
    status=3
    for unit in "${units[@]}"; do
      have=$(cat -- "$TEST_UNITS/${unit%.service}.state" 2>/dev/null || echo inactive)
      [[ -n $quiet ]] || echo "$have"
      [[ $have != active ]] || status=0
    done
    exit "$status"
    ;;
  start | stop)
    ((${#units[@]} == 1)) || { echo "fake systemctl: one unit at a time: $*" >&2; exit 1; }
    unit=${units[0]}
    if [[ $verb == stop && -n ${TEST_FAIL_STOP:-} ]]; then
      printf 'failed stop %s\n' "$unit" >>"$TEST_LOG/events"
      echo "Job for $unit failed." >&2
      exit 1
    fi
    printf '%s %s\n' "$verb" "$unit" >>"$TEST_LOG/events"
    if [[ $verb == start ]]; then state=active; else state=inactive; fi
    echo "$state" >"$TEST_UNITS/${unit%.service}.state"
    ;;
  *) echo "fake systemctl: unknown verb $verb" >&2; exit 1 ;;
esac
EOF

# The fake systemd-run starts a transient user unit: it refuses a name that an active unit holds, as
# systemd-run does, and TEST_FAIL_RUN makes it fail. It keeps the unit's options, one a line, and
# its program in TEST_UNITS, and runs nothing: the test ends the unit itself.
cat >"$bin/systemd-run" <<'EOF'
#!/usr/bin/env bash
[[ ${1:-} == --user ]] || { echo "fake systemd-run: not a user unit: $*" >&2; exit 1; }
options=() unit=''
shift
while [[ ${1:-} == -* ]]; do
  [[ $1 != --unit=* ]] || unit=${1#--unit=}
  options+=("$1")
  shift
done
[[ -n $unit && $# -gt 0 ]] || { echo "fake systemd-run: no --unit= or no program" >&2; exit 1; }
if [[ -n ${TEST_FAIL_RUN:-} || $(cat -- "$TEST_UNITS/$unit.state" 2>/dev/null) == active ]]; then
  echo "Failed to start transient service unit: Unit $unit.service was already loaded or has a fragment file." >&2
  exit 1
fi
printf '%s\n' "${options[@]}" >"$TEST_UNITS/$unit.options"
printf '%s\n' "$@" >"$TEST_UNITS/$unit.program"
printf 'run %s.service\n' "$unit" >>"$TEST_LOG/events"
echo active >"$TEST_UNITS/$unit.state"
EOF

# The release's own binary, which the unit's ExecStopPost runs to turn the light off.
cat >"$bin/ghost-wispr" <<'EOF'
#!/usr/bin/env bash
printf 'release binary %s\n' "$*" >>"$TEST_LOG/events"
EOF
chmod +x "$bin"/*
export PATH="$bin:$PATH"

# --- GitHub's side: run 1234567890 of the Release workflow, for pull request #42. A pull request's
# run of the Release workflow takes the pull request's title as its name (release.yml's run-name),
# so the run's name is not the workflow's.

readonly run_id=1234567890 pr=42 branch=feat/example-change
readonly head_sha=0123456789abcdef0123456789abcdef01234567
good_run=$(jq -n --argjson id "$run_id" --argjson pr "$pr" --arg branch "$branch" --arg sha "$head_sha" '{
  id: $id, name: "voice: an example change", path: ".github/workflows/release.yml",
  event: "pull_request", status: "completed", conclusion: "success",
  head_sha: $sha, head_branch: $branch, pull_requests: [{number: $pr, head: {ref: $branch, sha: $sha}}]
}')
readonly good_run
# serve_run FILTER: gh answers the run as jq's FILTER makes it of the successful run.
serve_run() { jq "$1" <<<"$good_run" >"$TEST_RUNS/$run_id.json"; }

# The run's artifact, as release.yml uploads it: the pull request's build and its .sha256, beside
# the callfault build, the deploy tarball, each with its own .sha256, and the notices. The build:
# `help` exits 0 and runs no recorder, as ghost-wispr's does; TEST_BINARY_BROKEN makes each run
# fail, as a binary that cannot run on the Pi does. Its runs are events, so their order against the
# units' starts and stops shows.
readonly build=$work/build
mkdir -p -- "$build"
cat >"$build/ghost-wispr-linux-arm64" <<'EOF'
#!/usr/bin/env bash
if [[ -n ${TEST_BINARY_BROKEN:-} ]]; then
  echo 'ghost-wispr: cannot execute: Exec format error' >&2
  exit 126
fi
printf 'branch binary %s\n' "$*" >>"$TEST_LOG/events"
EOF
cat >"$build/ghost-wispr-callfault-linux-arm64" <<'EOF'
#!/usr/bin/env bash
printf 'callfault binary %s\n' "$*" >>"$TEST_LOG/events"
EOF
printf 'not a tarball\n' >"$build/ghost-wispr-pi-deploy.tar.gz"
printf 'notices\n' >"$build/THIRD_PARTY_NOTICES.md"
(cd -- "$build" && for file in ghost-wispr-linux-arm64 ghost-wispr-callfault-linux-arm64 ghost-wispr-pi-deploy.tar.gz; do
  sha256sum "$file" >"$file.sha256"
done)
binary_sum=$(cut -d' ' -f1 <"$build/ghost-wispr-linux-arm64.sha256")
readonly binary_sum
readonly artifact=$TEST_RUNS/$run_id.artifact
serve_artifact() {
  rm -rf -- "$artifact"
  mkdir -p -- "$artifact"
  cp -- "$build"/* "$artifact/"
}

serve_text() { printf '%s' "$2" >"$TEST_WEB/${1//[^A-Za-z0-9._-]/_}"; }
unserve() { rm -f -- "$TEST_WEB/${1//[^A-Za-z0-9._-]/_}"; }
readonly idle_status='{"active_session_id":"","call":{"state":"none","link":"down","build":"release"}}'

# --- The cases.

readonly runtime_bin=$XDG_RUNTIME_DIR/ghost-wispr-branch/ghost-wispr
readonly stop_post='--property=ExecStopPost=/usr/bin/systemctl --user start --no-block ghost-wispr.service'

# start_case NAME: a Pi whose release runs, with no other run and no copy of a build; gh serves the
# successful run and its artifact, and the recorder is idle.
start_case() {
  name=$1
  rm -rf -- "${TEST_UNITS:?}"/* "${TEST_LOG:?}"/* "${TEST_WEB:?}"/* "$XDG_RUNTIME_DIR"
  mkdir -p -- "$XDG_RUNTIME_DIR"
  echo active >"$TEST_UNITS/ghost-wispr.state"
  : >"$TEST_LOG/events"
  : >"$TEST_LOG/ssh"
  : >"$TEST_LOG/gh"
  : >"$TEST_LOG/curl"
  serve_run .
  serve_artifact
  serve_text http://127.0.0.1:8080/api/status "$idle_status"
}
state() { cat -- "$TEST_UNITS/$1.state" 2>/dev/null || echo inactive; }
events() { paste -sd '|' "$TEST_LOG/events"; }
# unit_states: each unit's state on the Pi, on one line.
unit_states() { (cd -- "$TEST_UNITS" && grep -H . -- *.state) | paste -sd ' '; }

# run_script [ARGS...] runs the script and returns its exit status; its output is in $work/out.
run_script() {
  local rc=0
  bash "$script" "$@" >"$work/out" 2>&1 || rc=$?
  return "$rc"
}

# unit_ends UNIT WHY: the unit's program has ended, for WHY, so systemd runs each of the unit's
# ExecStopPost commands in order, each as the fake of its program's name (one that starts with -
# may fail), and the unit is gone.
unit_ends() {
  local line command ignore status words
  [[ $(state "$1") == active ]] || fail "$1 is not active, so it cannot end"
  printf 'end %s.service (%s)\n' "$1" "$2" >>"$TEST_LOG/events"
  while IFS= read -r line; do
    [[ $line == --property=ExecStopPost=* ]] || continue
    command=${line#--property=ExecStopPost=} ignore=''
    if [[ $command == -* ]]; then
      command=${command#-} ignore=1
    fi
    read -ra words <<<"$command"
    words[0]=${words[0]##*/}
    status=0
    "${words[@]}" || status=$?
    ((status == 0)) || [[ -n $ignore ]] || fail "the unit's ExecStopPost $command exited $status"
  done <"$TEST_UNITS/$1.options"
  echo inactive >"$TEST_UNITS/$1.state"
}

# seconds TIME is systemd's time span TIME (2h, 120min, 7200s or 7200) in seconds.
seconds() {
  case $1 in
    *h) echo $((${1%h} * 3600)) ;;
    *min) echo $((${1%min} * 60)) ;;
    *s) echo "${1%s}" ;;
    *) echo "$1" ;;
  esac
}

# unit_has_run UNIT SECONDS: the unit has run for SECONDS; systemd stops it once they reach its
# RuntimeMaxSec.
unit_has_run() {
  local limit
  limit=$(sed -n 's/^--property=RuntimeMaxSec=//p' "$TEST_UNITS/$1.options")
  [[ -n $limit ]] || fail "the unit $1 has no RuntimeMaxSec, so systemd never stops it"
  (($2 < $(seconds "$limit"))) || unit_ends "$1" RuntimeMaxSec
}

# refused WORDS: the run of run 1234567890 exits 1, its output holds WORDS, no unit on the Pi
# started or stopped, and each unit's state is as it was.
refused() {
  local rc=0 before
  before=$(unit_states)
  run_script "$run_id" || rc=$?
  ((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
  grep -Fq -- "$1" "$work/out" || fail "the output does not say '$1': $(<"$work/out")"
  ! grep -Eq '^(stop|start|failed stop|run) ' "$TEST_LOG/events" || fail "the Pi saw [$(events)]"
  [[ $(unit_states) == "$before" ]] || fail "the Pi's units went from [$before] to [$(unit_states)]"
}

# no_download: the run downloaded no artifact and copied nothing to the Pi.
no_download() {
  ! grep -q '^run download ' "$TEST_LOG/gh" || fail "the run downloaded the artifact: $(paste -sd ' ' "$TEST_LOG/gh")"
  ! grep -Fq 'cat >' "$TEST_LOG/ssh" || fail 'the run copied a file to the Pi'
}

# not_on_pi: the run did not reach the Pi.
not_on_pi() {
  [[ ! -s $TEST_LOG/ssh ]] || fail "the run reached the Pi: $(paste -sd '|' "$TEST_LOG/ssh")"
}

# A run: the build runs once, with help, before the release stops; then it runs as
# ghost-wispr-branch.
start_case "a run stops the release and starts the pull request's build"
run_script "$run_id" || fail "exit $?: $(<"$work/out")"
[[ $(events) == 'branch binary help|stop ghost-wispr.service|run ghost-wispr-branch.service' ]] \
  || fail "the Pi saw [$(events)], not the build's help, the release's stop, and then the branch unit's start"
[[ $(state ghost-wispr) == inactive && $(state ghost-wispr-branch) == active ]] \
  || fail "ghost-wispr.service is $(state ghost-wispr) and ghost-wispr-branch $(state ghost-wispr-branch)"
[[ $(paste -sd ' ' "$TEST_UNITS/ghost-wispr-branch.program") == "$runtime_bin" ]] \
  || fail "the unit runs [$(paste -sd ' ' "$TEST_UNITS/ghost-wispr-branch.program")], not $runtime_bin"
[[ -x $runtime_bin && $(sha256sum <"$runtime_bin" | cut -d' ' -f1) == "$binary_sum" ]] \
  || fail "the Pi's $runtime_bin is not the run's ghost-wispr-linux-arm64, executable"
[[ $(paste -sd '|' "$TEST_LOG/gh") == "api repos/sjawhar/ghost-wispr/actions/runs/$run_id|run download $run_id "* ]] \
  || fail "gh was asked [$(paste -sd '|' "$TEST_LOG/gh")], not for the run and then its artifact"
(($(grep -c . "$TEST_LOG/gh") == 2)) || fail "gh was asked $(grep -c . "$TEST_LOG/gh") times, not twice"
while IFS= read -r line; do
  [[ $line == *"-o BatchMode=yes"* && $line == *"-o ConnectTimeout=10"* && $line == *" $TEST_PI "* ]] \
    || fail "an SSH call is not BatchMode to $TEST_PI with a 10 s connect timeout: $line"
done <"$TEST_LOG/ssh"
options=$TEST_UNITS/ghost-wispr-branch.options
for option in --unit=ghost-wispr-branch --property=RuntimeMaxSec=2h "$stop_post" \
  --property=Conflicts=ghost-wispr.service --property=After=ghost-wispr.service; do
  grep -Fqx -- "$option" "$options" || fail "the unit has no $option: $(paste -sd ' ' "$options")"
done
# The release's own process settings, read from its unit: the build is the one Ghost Wispr process,
# with the release's config, data directory and environment.
settings=$(grep -E '^(WorkingDirectory|EnvironmentFile|LimitCORE|MemorySwapMax)=' "$release_unit") \
  || fail "deploy/pi/files/ghost-wispr.service names none of the settings the branch unit copies"
(($(grep -c . <<<"$settings") == 4)) || fail "deploy/pi/files/ghost-wispr.service names [$settings], not the four settings"
while IFS= read -r setting; do
  grep -Fqx -- "--property=$setting" "$options" || fail "the unit lacks the release's $setting: $(paste -sd ' ' "$options")"
done <<<"$settings"
# The light goes off before the release starts, as the release's own unit turns it off at its stop.
grep -Fqx -- '--property=ExecStopPost=-/opt/ghost-wispr/ghost-wispr light-off' "$options" \
  || fail "the unit does not turn the light off at its stop: $(paste -sd ' ' "$options")"
# The member reads what runs, and how to end it.
for said in "pull request #$pr" "branch $branch" "head commit $head_sha" "run $run_id" \
  "ssh $TEST_PI 'XDG_RUNTIME_DIR=/run/user/\$(id -u) systemctl --user stop ghost-wispr-branch.service'"; do
  grep -Fq -- "$said" "$work/out" || fail "the output does not say '$said': $(<"$work/out")"
done

name="the stop starts the release again when the pull request's build exits"
unit_ends ghost-wispr-branch exit
[[ $(state ghost-wispr) == active && $(state ghost-wispr-branch) == inactive ]] \
  || fail "after the build exited, ghost-wispr.service is $(state ghost-wispr)"
[[ $(events) == *'|end ghost-wispr-branch.service (exit)|release binary light-off|start ghost-wispr.service' ]] \
  || fail "the unit's stop gave [$(events)], not the light's off and then the release's start"

start_case 'the stop starts the release again at 2 hours'
run_script "$run_id" || fail "exit $?: $(<"$work/out")"
unit_has_run ghost-wispr-branch 7199
[[ $(state ghost-wispr-branch) == active && $(state ghost-wispr) == inactive ]] \
  || fail "before 2 hours, ghost-wispr-branch is $(state ghost-wispr-branch) and ghost-wispr.service $(state ghost-wispr)"
unit_has_run ghost-wispr-branch 7200
[[ $(state ghost-wispr-branch) == inactive && $(state ghost-wispr) == active ]] \
  || fail "at 2 hours, ghost-wispr-branch is $(state ghost-wispr-branch) and ghost-wispr.service $(state ghost-wispr)"
[[ $(events) == *'|end ghost-wispr-branch.service (RuntimeMaxSec)|release binary light-off|start ghost-wispr.service' ]] \
  || fail "at 2 hours the Pi saw [$(events)]"

start_case 'a recorder that records a session is refused before any download'
serve_text http://127.0.0.1:8080/api/status '{"active_session_id":"20261128150000","call":null}'
refused 'the recorder is busy (active session)'
no_download

start_case 'a call that starts during the download is refused just before the stop'
serve_text http://127.0.0.1:8080/api/status.2 '{"active_session_id":"","call":{"state":"checking"}}'
refused 'the recorder is busy (call checking); ghost-wispr.service was not stopped'
grep -q "^run download $run_id " "$TEST_LOG/gh" || fail 'the run did not download the artifact before its second read'
(($(grep -cxF http://127.0.0.1:8080/api/status "$TEST_LOG/curl") == 2)) \
  || fail "the run read /api/status $(grep -cxF http://127.0.0.1:8080/api/status "$TEST_LOG/curl") times, not twice"

start_case 'a second run is refused while one runs'
echo inactive >"$TEST_UNITS/ghost-wispr.state"
echo active >"$TEST_UNITS/ghost-wispr-branch.state"
refused 'ghost-wispr-branch.service already runs'
no_download

start_case 'a run is refused while the callfault build runs'
echo inactive >"$TEST_UNITS/ghost-wispr.state"
echo active >"$TEST_UNITS/ghost-wispr-callfault.state"
refused 'ghost-wispr-callfault.service runs the callfault build'
no_download

start_case 'a callfault run that starts during the download is refused just before the stop'
rc=0
export TEST_START_DURING_DOWNLOAD=ghost-wispr-callfault
run_script "$run_id" || rc=$?
unset TEST_START_DURING_DOWNLOAD
((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
grep -Fq 'ghost-wispr-callfault.service runs; ghost-wispr.service was not touched' "$work/out" \
  || fail "the output does not say the callfault run holds the Pi: $(<"$work/out")"
[[ -z $(events) ]] || fail "the Pi saw [$(events)]"
[[ $(state ghost-wispr-callfault) == active && $(state ghost-wispr) == inactive && $(state ghost-wispr-branch) == inactive ]] \
  || fail "ghost-wispr-callfault is $(state ghost-wispr-callfault), ghost-wispr.service $(state ghost-wispr), ghost-wispr-branch $(state ghost-wispr-branch)"
[[ ! -e $runtime_bin ]] || fail "the Pi holds $runtime_bin"

# The run itself: each refusal reads the run with gh alone, and neither reaches the Pi nor downloads.
start_case 'a run of another workflow is refused before the Pi'
serve_run '.path = ".github/workflows/ci.yml" | .name = "CI"'
refused 'run 1234567890 is a run of .github/workflows/ci.yml, not of the Release workflow'
not_on_pi
no_download

start_case "a run of main's release is refused before the Pi"
serve_run '.event = "workflow_run" | .head_branch = "main" | .pull_requests = []'
refused "run 1234567890 is a run for a workflow_run event, not for a pull request"
not_on_pi
no_download

start_case 'a failed run is refused before the Pi'
serve_run '.conclusion = "failure"'
refused 'run 1234567890 has not succeeded (status completed, conclusion failure)'
not_on_pi
no_download

start_case 'a run that has not ended is refused before the Pi'
serve_run '.status = "in_progress" | .conclusion = null'
refused 'run 1234567890 has not succeeded (status in_progress, conclusion none)'
not_on_pi
no_download

start_case 'a run that gh cannot read is refused before the Pi'
rm -f -- "$TEST_RUNS/$run_id.json"
refused 'cannot read run 1234567890 of sjawhar/ghost-wispr'
not_on_pi
no_download

# The artifact: each refusal comes before anything is copied to the Pi.
start_case 'an artifact that gh cannot download is refused'
rm -rf -- "$artifact"
refused 'cannot download the artifact ghost-wispr-linux-arm64 of run 1234567890: no valid artifacts found to download'
! grep -Fq 'cat >' "$TEST_LOG/ssh" || fail 'the run copied a file to the Pi'

start_case 'an artifact with no .sha256 is refused'
rm -f -- "$artifact/ghost-wispr-linux-arm64.sha256"
refused 'the artifact ghost-wispr-linux-arm64 of run 1234567890 has no ghost-wispr-linux-arm64 and ghost-wispr-linux-arm64.sha256'
! grep -Fq 'cat >' "$TEST_LOG/ssh" || fail 'the run copied a file to the Pi'

start_case 'a binary that does not match its .sha256 is refused before anything on the Pi changes'
printf 'x' >>"$artifact/ghost-wispr-linux-arm64"
refused 'ghost-wispr-linux-arm64 of run 1234567890 has sha256'
grep -Fq 'does not match its .sha256' "$work/out" || fail "the output does not say the binary does not match: $(<"$work/out")"
! grep -Fq 'cat >' "$TEST_LOG/ssh" || fail 'the run copied a file to the Pi'
[[ ! -e $XDG_RUNTIME_DIR/ghost-wispr-branch ]] || fail "the Pi holds $XDG_RUNTIME_DIR/ghost-wispr-branch"

start_case 'a .sha256 that names another file is refused'
printf '%s  ghost-wispr-callfault-linux-arm64\n' "$binary_sum" >"$artifact/ghost-wispr-linux-arm64.sha256"
refused 'does not match its .sha256'
! grep -Fq 'cat >' "$TEST_LOG/ssh" || fail 'the run copied a file to the Pi'

start_case 'a copy that differs on the Pi is refused before the stop'
export TEST_CORRUPT_COPY=1
refused "the copy on the Pi is not the run's binary"
unset TEST_CORRUPT_COPY
[[ ! -e $runtime_bin ]] || fail "the Pi holds $runtime_bin"

start_case 'a build that does not run on the Pi is refused before the stop'
export TEST_BINARY_BROKEN=1
refused "the pull request's build does not run on the Pi: ghost-wispr: cannot execute: Exec format error; ghost-wispr.service was not stopped"
unset TEST_BINARY_BROKEN

start_case 'a stop that fails starts the release again and starts no build'
rc=0
export TEST_FAIL_STOP=1
run_script "$run_id" || rc=$?
unset TEST_FAIL_STOP
((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
grep -Fq "ghost-wispr.service did not stop; it was started again, and is active; the pull request's build was not started" "$work/out" \
  || fail "the output does not say what the failed stop left: $(<"$work/out")"
[[ $(events) == 'branch binary help|failed stop ghost-wispr.service|start ghost-wispr.service' && $(state ghost-wispr) == active ]] \
  || fail "the Pi saw [$(events)]; ghost-wispr.service is $(state ghost-wispr)"
[[ $(state ghost-wispr-branch) == inactive ]] || fail 'a branch unit runs after the failed stop'

start_case 'a branch unit that does not start leaves the release running'
rc=0
export TEST_FAIL_RUN=1
run_script "$run_id" || rc=$?
unset TEST_FAIL_RUN
((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
grep -Fq 'the unit ghost-wispr-branch did not start; ghost-wispr.service was started again' "$work/out" \
  || fail "the output does not say the release was started again: $(<"$work/out")"
[[ $(events) == 'branch binary help|stop ghost-wispr.service|start ghost-wispr.service' && $(state ghost-wispr) == active ]] \
  || fail "the Pi saw [$(events)]; ghost-wispr.service is $(state ghost-wispr)"

start_case 'a usage error changes nothing'
for args in '' '--run' '--bogus' 'abc' '12 34' '12;id' '-1'; do
  rc=0
  # shellcheck disable=SC2086 # each case is its words
  run_script $args || rc=$?
  ((rc == 2)) || fail "[$args]: exit $rc, want 2: $(<"$work/out")"
  [[ ! -s $TEST_LOG/ssh && ! -s $TEST_LOG/gh && -z $(events) ]] || fail "[$args] reached the Pi or GitHub"
done

printf 'branch run test passed\n'
