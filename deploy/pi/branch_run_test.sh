#!/usr/bin/env bash
# Runs deploy/pi/branch-run.sh against a fake Pi and a fake gh, and checks the run it starts: it
# copies the binary ghost-wispr-linux-arm64 of a successful pull_request run of the Release
# workflow, checked against the artifact's .sha256 before anything on the Pi changes; it stops
# ghost-wispr.service, then starts the binary as the transient user unit ghost-wispr-branch, with
# RuntimeMaxSec=2h and an ExecStopPost that starts ghost-wispr.service again; so the release's
# service runs again when the build exits, and when the unit reaches its 2 hours. Each refusal
# starts and stops no unit on the Pi. Each copy to the Pi is a file of its own, and on the Pi the
# run holds the lock of the temporary units (pi-lib.sh) from its last check of ghost-wispr-branch
# and ghost-wispr-callfault through its unit's start: another run, of either script, can neither
# replace the binary this run checked nor start its own unit beside this one. With --build
# citemscontrol or --build cfollowcontrol it starts the artifact's control build of that name in the
# same way, checked against its own .sha256. Each --env setting reaches the build's unit alone, in a
# file of its own that the unit reads after the release's .env, written as systemd reads it back byte
# for byte; an --env whose key is no plain name, or whose value holds a line break, is refused before
# GitHub and the Pi.
#
# The fakes: ssh runs the remote command here; gh serves fixture workflow runs and their artifact;
# curl serves the Pi's /api/status; systemctl and systemd-run keep each user unit's state in a
# directory; rival is another run at the moment it would start its own unit. The test ends a unit as
# systemd does: when the unit's program exits, or once it has run for its RuntimeMaxSec, it runs the
# unit's ExecStopPost commands in order. So a pass shows the commands the script gives systemd, not
# that systemd runs them on the Pi.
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

# The lock of the temporary units, a file of the name pi-lib.sh gives it in the Pi's runtime
# directory: the rival takes it, and one case holds it.
lock_name=$(bash -c 'source "$1" && printf %s "${PI_LIB_TEMPORARY_UNIT_LOCK:-}"' _ "$script_dir/pi-lib.sh")
[[ $lock_name =~ ^[A-Za-z0-9._-]+$ ]] || fail "pi-lib.sh names no lock of the temporary units: [$lock_name]"
export TEST_LOCK=$XDG_RUNTIME_DIR/$lock_name

# The fake ssh records its arguments, then runs the remote command it was given here, as a Pi's
# shell would, with its standard input. TEST_CORRUPT_COPY adds a byte to the input of the command
# that copies a file, as a copy that went wrong would. TEST_SECOND_UPLOAD names a file that a second
# run copies, with the same command, as soon as this copy ends; this copy's answer comes back first.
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
if [[ $command == *'cat >'* ]]; then
  if [[ -n ${TEST_CORRUPT_COPY:-} ]]; then
    { cat; printf 'x'; } | bash -c "$command"
    exit
  fi
  if [[ -n ${TEST_SECOND_UPLOAD:-} ]]; then
    first=$(bash -c "$command") || exit
    bash -c "$command" <"$TEST_SECOND_UPLOAD" >/dev/null || exit
    printf '%s\n' "$first"
    exit
  fi
fi
exec bash -c "$command"
EOF

# The fake gh answers two commands, each for sjawhar/ghost-wispr alone, and records each. `gh api`
# of a workflow run serves TEST_RUNS/<id>.json. `gh run download` of a run's artifact
# ghost-wispr-linux-arm64 puts the files of TEST_RUNS/<id>.artifact in the directory -D names, each
# without its mode, so the test does not depend on the mode an artifact keeps. Each fails as gh does
# when there is none. TEST_DURING_DOWNLOAD, "UNIT STATE", puts the unit UNIT in STATE in the
# release's place while the artifact downloads, as another member's run would: the release stops.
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
if [[ -n ${TEST_DURING_DOWNLOAD:-} ]]; then
  read -r unit unit_state <<<"$TEST_DURING_DOWNLOAD"
  echo inactive >"$TEST_UNITS/ghost-wispr.state"
  echo "$unit_state" >"$TEST_UNITS/$unit.state"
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
# nothing, as a stop that times out does. With TEST_RIVAL, the rival tries its start while
# ghost-wispr.service stops.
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
    if [[ $verb == stop && $unit == ghost-wispr.service && -n ${TEST_RIVAL:-} ]]; then
      rival stop
    fi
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

# The fake rival is another run, of either script, at the moment it would start its own unit,
# TEST_RIVAL, in the release's place: it gets the lock of the temporary units at once, or refuses.
# With the lock it stops the release and starts its unit. It logs what it did, and the moment it
# tried (its argument), to TEST_LOG/rival.
cat >"$bin/rival" <<'EOF'
#!/usr/bin/env bash
if flock -n "$TEST_LOCK" bash -c 'echo inactive >"$TEST_UNITS/ghost-wispr.state" &&
  echo active >"$TEST_UNITS/$TEST_RIVAL.state" && printf "run %s.service\n" "$TEST_RIVAL" >>"$TEST_LOG/events"'; then
  printf 'rival started %s at %s\n' "$TEST_RIVAL" "$1" >>"$TEST_LOG/rival"
else
  printf 'rival refused at %s\n' "$1" >>"$TEST_LOG/rival"
fi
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
# the callfault build, the two control builds, the deploy tarball, each with its own .sha256, and
# the notices. The build: `help` exits 0 and runs no recorder, as ghost-wispr's does;
# TEST_BINARY_BROKEN makes each run fail, as a binary that cannot run on the Pi does, and with
# TEST_RIVAL the rival tries its start while `help` runs. Its runs are events, so their order against
# the units' starts and stops shows.
readonly build=$work/build
mkdir -p -- "$build"
cat >"$build/ghost-wispr-linux-arm64" <<'EOF'
#!/usr/bin/env bash
if [[ -n ${TEST_BINARY_BROKEN:-} ]]; then
  echo 'ghost-wispr: cannot execute: Exec format error' >&2
  exit 126
fi
printf 'branch binary %s\n' "$*" >>"$TEST_LOG/events"
if [[ ${1:-} == help && -n ${TEST_RIVAL:-} ]]; then
  rival help
fi
EOF
cat >"$build/ghost-wispr-callfault-linux-arm64" <<'EOF'
#!/usr/bin/env bash
printf 'callfault binary %s\n' "$*" >>"$TEST_LOG/events"
EOF
cat >"$build/ghost-wispr-citemscontrol-linux-arm64" <<'EOF'
#!/usr/bin/env bash
printf 'citemscontrol binary %s\n' "$*" >>"$TEST_LOG/events"
EOF
cat >"$build/ghost-wispr-cfollowcontrol-linux-arm64" <<'EOF'
#!/usr/bin/env bash
printf 'cfollowcontrol binary %s\n' "$*" >>"$TEST_LOG/events"
EOF
printf 'not a tarball\n' >"$build/ghost-wispr-pi-deploy.tar.gz"
printf 'notices\n' >"$build/THIRD_PARTY_NOTICES.md"
(cd -- "$build" && for file in ghost-wispr-linux-arm64 ghost-wispr-callfault-linux-arm64 ghost-wispr-citemscontrol-linux-arm64 \
  ghost-wispr-cfollowcontrol-linux-arm64 ghost-wispr-pi-deploy.tar.gz; do
  sha256sum "$file" >"$file.sha256"
done)
binary_sum=$(cut -d' ' -f1 <"$build/ghost-wispr-linux-arm64.sha256")
readonly binary_sum
citemscontrol_sum=$(cut -d' ' -f1 <"$build/ghost-wispr-citemscontrol-linux-arm64.sha256")
readonly citemscontrol_sum
cfollowcontrol_sum=$(cut -d' ' -f1 <"$build/ghost-wispr-cfollowcontrol-linux-arm64.sha256")
readonly cfollowcontrol_sum
readonly artifact=$TEST_RUNS/$run_id.artifact
serve_artifact() {
  rm -rf -- "$artifact"
  mkdir -p -- "$artifact"
  cp -- "$build"/* "$artifact/"
}

# Another run's build, of other bytes: the one a second copy brings, or one another run moved into
# place.
cat >"$work/other-build" <<'EOF'
#!/usr/bin/env bash
printf 'other binary %s\n' "$*" >>"$TEST_LOG/events"
EOF
other_sum=$(sha256sum <"$work/other-build" | cut -d' ' -f1)
readonly other_sum

serve_text() { printf '%s' "$2" >"$TEST_WEB/${1//[^A-Za-z0-9._-]/_}"; }
unserve() { rm -f -- "$TEST_WEB/${1//[^A-Za-z0-9._-]/_}"; }
readonly idle_status='{"active_session_id":"","call":{"state":"none","link":"down","build":"release"}}'

# --- The cases.

readonly runtime_bin=$XDG_RUNTIME_DIR/ghost-wispr-branch/ghost-wispr
readonly stop_post='--property=ExecStopPost=/usr/bin/systemctl --user start --no-block ghost-wispr.service'
# The file of the run's own settings (--env), beside the binary.
readonly settings_file=$XDG_RUNTIME_DIR/ghost-wispr-branch/env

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

# systemd_reads FILE: each line of FILE as systemd reads a line KEY="VALUE" of an EnvironmentFile=
# (systemd.exec(5); systemd's env-file.c): inside the double quotes a backslash before \ " ` or $
# stands for that character, and before any other character stays. It prints KEY=VALUE a line, and
# fails on a line of another form, or with a quote that ends its value early. It reads as systemd's
# env-file parser does (src/basic/env-file.c, DOUBLE_QUOTE_VALUE_ESCAPE): an escaped quote does not
# end the value, and an unclosed value reads on into the next line, so a missing escape shows.
systemd_reads() {
  local LC_ALL=C text i=0 n c key value
  text=$(
    cat -- "$1"
    printf x
  )
  text=${text%x}
  n=${#text}
  while ((i < n)); do
    key=''
    while ((i < n)) && [[ ${text:i:1} != '=' && ${text:i:1} != $'\n' ]]; do
      key+=${text:i:1}
      i=$((i + 1))
    done
    [[ $key =~ ^[A-Za-z_][A-Za-z0-9_]*$ && ${text:i:2} == '="' ]] \
      || { echo "not KEY=\"VALUE\" at byte $i: ${text:i:40}" >&2; return 1; }
    i=$((i + 2)) value=''
    while :; do
      ((i < n)) || { echo "$key: its value has no closing quote" >&2; return 1; }
      c=${text:i:1}
      i=$((i + 1))
      # shellcheck disable=SC1003 # '\' is a lone backslash, compared as it is.
      if [[ $c == '"' ]]; then
        break
      elif [[ $c == '\' ]]; then
        ((i < n)) || { echo "$key: a backslash ends the file" >&2; return 1; }
        c=${text:i:1}
        i=$((i + 1))
        # shellcheck disable=SC1003 # '\' is a lone backslash, one of the escaped characters.
        case $c in
          '\' | '"' | '`' | '$') value+=$c ;;
          $'\n') ;;
          *) value+="\\$c" ;;
        esac
      else
        value+=$c
      fi
    done
    [[ ${text:i:1} == $'\n' ]] || { echo "$key: text after its closing quote: ${text:i:40}" >&2; return 1; }
    i=$((i + 1))
    printf '%s=%s\n' "$key" "$value"
  done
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

# refused WORDS [ARG...]: the run of run 1234567890, with the ARGs after it, exits 1, its output
# holds WORDS, no unit on the Pi started or stopped, and each unit's state is as it was.
refused() {
  local rc=0 before
  before=$(unit_states)
  run_script "$run_id" "${@:2}" || rc=$?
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

# uploads: the names of the copies on the Pi that no run has moved into place, on one line.
uploads() {
  local dir=$XDG_RUNTIME_DIR/ghost-wispr-branch
  [[ -d $dir ]] || return 0
  find "$dir" -maxdepth 1 -name 'upload.*' -printf '%f\n' | sort | paste -sd ' '
}

# held_off_during_download UNIT STATE: UNIT goes to STATE in the release's place while the artifact
# downloads, and the run refuses on the Pi before anything there changes: it runs no build, stops
# and starts no unit, and keeps no copy.
held_off_during_download() {
  local rc=0
  export TEST_DURING_DOWNLOAD="$1 $2"
  run_script "$run_id" || rc=$?
  unset TEST_DURING_DOWNLOAD
  ((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
  grep -Fq "$1.service already runs (it is $2); ghost-wispr.service was not touched" "$work/out" \
    || fail "the output does not say $1 holds the release's place: $(<"$work/out")"
  [[ -z $(events) ]] || fail "the Pi saw [$(events)], not nothing"
  [[ $(state "$1") == "$2" && $(state ghost-wispr) == inactive ]] \
    || fail "$1 is $(state "$1") and ghost-wispr.service $(state ghost-wispr)"
  [[ ! -e $runtime_bin && -z $(uploads) ]] || fail "the Pi holds $runtime_bin or the copies [$(uploads)]"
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
for said in "runs ghost-wispr-linux-arm64 of run $run_id" "pull request #$pr" "branch $branch" "head commit $head_sha" \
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

start_case 'a session that starts during the download, with an idle call, is refused just before the stop'
serve_text http://127.0.0.1:8080/api/status.2 '{"active_session_id":"20261204100000","call":{"state":"none","link":"down","build":"release"}}'
refused 'the recorder is busy (active session); ghost-wispr.service was not stopped'
grep -q "^run download $run_id " "$TEST_LOG/gh" || fail 'the run did not download the artifact before its second read'
(($(grep -cxF http://127.0.0.1:8080/api/status "$TEST_LOG/curl") == 2)) \
  || fail "the run read /api/status $(grep -cxF http://127.0.0.1:8080/api/status "$TEST_LOG/curl") times, not twice"
[[ $(state ghost-wispr) == active && $(state ghost-wispr-branch) == inactive ]] \
  || fail "ghost-wispr.service is $(state ghost-wispr) and ghost-wispr-branch $(state ghost-wispr-branch)"

# The temporary units: a unit of either script in any state but inactive or failed holds the
# release's place, or is starting or stopping, and the run refuses before it downloads anything.
for unit in ghost-wispr-branch ghost-wispr-callfault; do
  for unit_state in active activating deactivating reloading; do
    start_case "a run is refused before any download while $unit is $unit_state"
    echo inactive >"$TEST_UNITS/ghost-wispr.state"
    echo "$unit_state" >"$TEST_UNITS/$unit.state"
    refused "$unit.service already runs on ghost-wispr.example-tailnet.ts.net (it is $unit_state); nothing was changed"
    no_download
  done
done

start_case 'a temporary unit that failed holds no place'
echo failed >"$TEST_UNITS/ghost-wispr-branch.state"
echo failed >"$TEST_UNITS/ghost-wispr-callfault.state"
run_script "$run_id" || fail "exit $?: $(<"$work/out")"
[[ $(events) == 'branch binary help|stop ghost-wispr.service|run ghost-wispr-branch.service' && $(state ghost-wispr-branch) == active ]] \
  || fail "the Pi saw [$(events)]; ghost-wispr-branch is $(state ghost-wispr-branch)"

# On the Pi, under the lock, the same rule: a unit of either script that took the release's place
# during the download, or is stopping, holds off the run.
start_case 'a second run that starts during the download is refused on the Pi'
held_off_during_download ghost-wispr-branch active

start_case 'a callfault run that starts during the download is refused on the Pi'
held_off_during_download ghost-wispr-callfault active

start_case 'a callfault run that is stopping when the download ends is refused on the Pi'
held_off_during_download ghost-wispr-callfault deactivating

# The lock: while another run holds it, this run changes nothing on the Pi but its own copy, which
# it removes; it neither checks nor moves its copy into the other run's place.
start_case 'a run is refused on the Pi while another run holds the lock, and leaves that run as it was'
mkdir -p -- "$XDG_RUNTIME_DIR/ghost-wispr-branch"
cp -- "$work/other-build" "$runtime_bin"
cp -- "$work/other-build" "$XDG_RUNTIME_DIR/ghost-wispr-branch/upload.anotherrun"
exec 8>"$TEST_LOCK"
flock -n 8 || fail "the test cannot take $TEST_LOCK"
refused "another run holds the lock $TEST_LOCK" 8>&-
exec 8>&-
grep -q "^run download $run_id " "$TEST_LOG/gh" || fail "the run was refused before it reached the Pi's lock"
[[ $(sha256sum <"$runtime_bin" | cut -d' ' -f1) == "$other_sum" ]] \
  || fail "the run replaced the binary that the run holding the lock had moved into place"
[[ $(uploads) == upload.anotherrun ]] || fail "the Pi holds the copies [$(uploads)], not the other run's alone"

start_case 'a callfault run cannot start while the run checks its build and stops the release'
export TEST_RIVAL=ghost-wispr-callfault
rc=0
run_script "$run_id" || rc=$?
unset TEST_RIVAL
((rc == 0)) || fail "exit $rc: $(<"$work/out")"
[[ $(paste -sd '|' "$TEST_LOG/rival") == 'rival refused at help|rival refused at stop' ]] \
  || fail "the callfault run, at the build's help and at the release's stop, did [$(paste -sd '|' "$TEST_LOG/rival")], not refuse"
[[ $(events) == 'branch binary help|stop ghost-wispr.service|run ghost-wispr-branch.service' ]] \
  || fail "the Pi saw [$(events)], not this run's help, stop and start alone"
[[ $(state ghost-wispr-branch) == active && $(state ghost-wispr-callfault) == inactive ]] \
  || fail "ghost-wispr-branch is $(state ghost-wispr-branch) and ghost-wispr-callfault $(state ghost-wispr-callfault)"

# The copies: each run's is a file of its own, so a second copy changes neither the binary the first
# run checked and starts nor the second run's copy.
start_case "a second copy that lands after the run's own leaves the run its checked binary"
export TEST_SECOND_UPLOAD=$work/other-build
rc=0
run_script "$run_id" || rc=$?
unset TEST_SECOND_UPLOAD
((rc == 0)) || fail "exit $rc: $(<"$work/out")"
(($(grep -cF 'cat >' "$TEST_LOG/ssh") == 1)) || fail "the run copied to the Pi $(grep -cF 'cat >' "$TEST_LOG/ssh") times, not once"
[[ $(paste -sd ' ' "$TEST_UNITS/ghost-wispr-branch.program") == "$runtime_bin" \
  && $(sha256sum <"$runtime_bin" | cut -d' ' -f1) == "$binary_sum" ]] \
  || fail "the unit runs [$(paste -sd ' ' "$TEST_UNITS/ghost-wispr-branch.program")], not the run's ghost-wispr-linux-arm64"
second=$(uploads)
[[ $second == upload.* && $second != *' '* \
  && $(sha256sum <"$XDG_RUNTIME_DIR/ghost-wispr-branch/$second" | cut -d' ' -f1) == "$other_sum" ]] \
  || fail "the Pi holds the copies [$second], not the second run's alone"

start_case 'a copy left on the Pi over an hour ago is removed, and a newer one kept'
mkdir -p -- "$XDG_RUNTIME_DIR/ghost-wispr-branch"
cp -- "$work/other-build" "$XDG_RUNTIME_DIR/ghost-wispr-branch/upload.leftbehind"
touch -d '2 hours ago' -- "$XDG_RUNTIME_DIR/ghost-wispr-branch/upload.leftbehind"
cp -- "$work/other-build" "$XDG_RUNTIME_DIR/ghost-wispr-branch/upload.inprogress"
touch -d '30 minutes ago' -- "$XDG_RUNTIME_DIR/ghost-wispr-branch/upload.inprogress"
run_script "$run_id" || fail "exit $?: $(<"$work/out")"
[[ $(uploads) == upload.inprogress ]] || fail "the Pi holds the copies [$(uploads)], not the newer one alone"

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
[[ ! -e $runtime_bin && -z $(uploads) ]] || fail "the Pi holds $runtime_bin or the copies [$(uploads)]"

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

# --env: each setting reaches the pull request's build alone, in a file of its own beside the
# binary, which its unit reads after the release's .env, so that the setting wins over the .env's.
# The values never reach the release's unit, its .env, a command line, the unit's options or the
# script's output; the script names the keys.
start_case "each --env setting reaches the pull request's build alone, in a file its unit reads after the .env"
# shellcheck disable=SC2016,SC1003 # $HOME and `id` must stay unexpanded, and the value ends in a
# backslash: the escaping is what is tested.
readonly odd_value='a "quoted" $HOME `id` \n back\slash, a \"q\", two \\ in a row, and  two spaces  \'
run_script "$run_id" --env GHOST_WISPR_MIC_DEVICE=Loopback --env "GHOST_WISPR_NOTE=$odd_value" --env GHOST_WISPR_EMPTY= \
  || fail "exit $?: $(<"$work/out")"
[[ $(events) == 'branch binary help|stop ghost-wispr.service|run ghost-wispr-branch.service' ]] \
  || fail "the Pi saw [$(events)], not the build's help, the release's stop, and then the branch unit's start"
options=$TEST_UNITS/ghost-wispr-branch.options
[[ $(sed -n 's/^--property=EnvironmentFile=//p' "$options" | paste -sd ' ') == "/opt/ghost-wispr/.env $settings_file" ]] \
  || fail "the unit reads the environment files [$(sed -n 's/^--property=EnvironmentFile=//p' "$options" | paste -sd ' ')], not the .env and then $settings_file"
! grep -Eq -- '^(--setenv|-E|--property=Environment=)' "$options" \
  || fail "the unit gets a setting outside its file, where the .env's same setting wins: $(paste -sd ' ' "$options")"
read_back=$(systemd_reads "$settings_file") || fail "systemd cannot read $settings_file: $(cat -- "$settings_file")"
[[ $read_back == "GHOST_WISPR_MIC_DEVICE=Loopback"$'\n'"GHOST_WISPR_NOTE=$odd_value"$'\n'"GHOST_WISPR_EMPTY=" ]] \
  || fail "systemd reads [$read_back] from $settings_file, not the --env settings byte for byte"
[[ $(stat -c %a -- "$settings_file") == 600 ]] || fail "$settings_file has mode $(stat -c %a -- "$settings_file"), not 600"
[[ $(grep -rlF -- 'two spaces' "$XDG_RUNTIME_DIR" "$TEST_UNITS" "$TEST_LOG") == "$settings_file" ]] \
  || fail "a value is in [$(grep -rlF -- 'two spaces' "$XDG_RUNTIME_DIR" "$TEST_UNITS" "$TEST_LOG" | paste -sd ' ')] on the Pi, not in $settings_file alone"
! grep -Fq 'two spaces' "$work/out" || fail "the script printed a value: $(<"$work/out")"
grep -Fq "branch-run: the build's own settings (--env), over the release's .env: GHOST_WISPR_MIC_DEVICE GHOST_WISPR_NOTE GHOST_WISPR_EMPTY" "$work/out" \
  || fail "the output does not name the build's own settings: $(<"$work/out")"

start_case 'a key with a letter outside ASCII is refused in any locale'
# A key with a letter outside ASCII, under a locale whose [A-Za-z] takes it in (Sol's review of #245 at
# 5acc6625): systemd drops such an assignment, logging it whole. The locale's control: under it, the
# pattern the key is checked with takes the letter in, so the case can fail.
key_locale=''
for candidate in en_US.UTF-8 en_US.utf8; do
  # shellcheck disable=SC2034 # LC_ALL is read by the [[ =~ ]] below.
  if (LC_ALL=$candidate && [[ $'CAF\xc3\x89' =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]]) 2>/dev/null; then
    key_locale=$candidate
    break
  fi
done
[[ -n $key_locale ]] || fail "no locale here takes a non-ASCII letter into [A-Za-z], so the key check's locale cannot be tested: install en_US.UTF-8"
for key in $'CAF\xc3\x89' $'GHOST_WISPR_MIC_DEV\xc4\xb0CE'; do
  rc=0
  LC_ALL=$key_locale run_script "$run_id" --env "$key=fixture" || rc=$?
  ((rc == 2)) || fail "[a key with a letter outside ASCII, under $key_locale]: exit $rc, want 2: $(<"$work/out")"
  [[ ! -s $TEST_LOG/ssh && ! -s $TEST_LOG/gh && -z $(events) ]] || fail "a key with a letter outside ASCII reached the Pi or GitHub"
done
# Its controls under the same locale: an ASCII key goes on, punctuation is refused.
rc=0
LC_ALL=$key_locale run_script "$run_id" --env 'BAD-KEY=fixture' || rc=$?
((rc == 2)) || fail "[BAD-KEY under $key_locale]: exit $rc, want 2: $(<"$work/out")"
LC_ALL=$key_locale run_script "$run_id" --env GHOST_WISPR_NOTE=fixture || fail "[an ASCII key under $key_locale]: exit $?: $(<"$work/out")"

# A run with no --env writes the file too, empty, so an earlier run's settings never reach its build.
start_case "a run with no --env gives its build none of an earlier run's settings"
mkdir -p -- "$XDG_RUNTIME_DIR/ghost-wispr-branch"
printf 'GHOST_WISPR_MIC_DEVICE="Loopback"\n' >"$settings_file"
run_script "$run_id" || fail "exit $?: $(<"$work/out")"
[[ -f $settings_file && ! -s $settings_file ]] || fail "$settings_file holds [$(cat -- "$settings_file" 2>/dev/null)], not nothing"
grep -Fqx -- "--property=EnvironmentFile=$settings_file" "$TEST_UNITS/ghost-wispr-branch.options" \
  || fail "the unit does not read $settings_file: $(paste -sd ' ' "$TEST_UNITS/ghost-wispr-branch.options")"
! grep -Fq 'own settings' "$work/out" || fail "the output names settings the run was not given: $(<"$work/out")"

# --build citemscontrol: the artifact's citemscontrol build, checked against its own .sha256, takes
# the release's place as the pull request's build does, with the run's own settings. The first case
# is its control: without --build the unit runs ghost-wispr-linux-arm64.
start_case "--build citemscontrol starts the run's citemscontrol build in the release's place"
run_script "$run_id" --build citemscontrol --env GHOST_WISPR_MIC_DEVICE=Loopback || fail "exit $?: $(<"$work/out")"
[[ $(events) == 'citemscontrol binary help|stop ghost-wispr.service|run ghost-wispr-branch.service' ]] \
  || fail "the Pi saw [$(events)], not the citemscontrol build's help, the release's stop, and then the branch unit's start"
[[ -x $runtime_bin && $(sha256sum <"$runtime_bin" | cut -d' ' -f1) == "$citemscontrol_sum" ]] \
  || fail "the Pi's $runtime_bin is not the run's ghost-wispr-citemscontrol-linux-arm64, executable"
[[ $(paste -sd ' ' "$TEST_UNITS/ghost-wispr-branch.program") == "$runtime_bin" ]] \
  || fail "the unit runs [$(paste -sd ' ' "$TEST_UNITS/ghost-wispr-branch.program")], not $runtime_bin"
[[ $(systemd_reads "$settings_file") == GHOST_WISPR_MIC_DEVICE=Loopback ]] \
  || fail "the citemscontrol build's settings are [$(cat -- "$settings_file")], not the run's --env"
grep -Fq "runs ghost-wispr-citemscontrol-linux-arm64 of run $run_id" "$work/out" \
  || fail "the output does not name the citemscontrol build: $(<"$work/out")"

start_case 'an artifact with no citemscontrol build is refused for --build citemscontrol'
rm -f -- "$artifact/ghost-wispr-citemscontrol-linux-arm64" "$artifact/ghost-wispr-citemscontrol-linux-arm64.sha256"
refused 'the artifact ghost-wispr-linux-arm64 of run 1234567890 has no ghost-wispr-citemscontrol-linux-arm64 and ghost-wispr-citemscontrol-linux-arm64.sha256' \
  --build citemscontrol
! grep -Fq 'cat >' "$TEST_LOG/ssh" || fail 'the run copied a file to the Pi'

start_case "a citemscontrol .sha256 that names the pull request's build is refused"
printf '%s  ghost-wispr-linux-arm64\n' "$citemscontrol_sum" >"$artifact/ghost-wispr-citemscontrol-linux-arm64.sha256"
refused 'ghost-wispr-citemscontrol-linux-arm64 of run 1234567890 has sha256' --build citemscontrol
grep -Fq 'does not match its .sha256' "$work/out" || fail "the output does not say the binary does not match: $(<"$work/out")"
! grep -Fq 'cat >' "$TEST_LOG/ssh" || fail 'the run copied a file to the Pi'

# --build cfollowcontrol: the artifact's cfollowcontrol build, checked against its own .sha256, takes
# the release's place in the same way.
start_case "--build cfollowcontrol starts the run's cfollowcontrol build in the release's place"
run_script "$run_id" --build cfollowcontrol --env GHOST_WISPR_MIC_DEVICE=Loopback || fail "exit $?: $(<"$work/out")"
[[ $(events) == 'cfollowcontrol binary help|stop ghost-wispr.service|run ghost-wispr-branch.service' ]] \
  || fail "the Pi saw [$(events)], not the cfollowcontrol build's help, the release's stop, and then the branch unit's start"
[[ -x $runtime_bin && $(sha256sum <"$runtime_bin" | cut -d' ' -f1) == "$cfollowcontrol_sum" ]] \
  || fail "the Pi's $runtime_bin is not the run's ghost-wispr-cfollowcontrol-linux-arm64, executable"
[[ $(systemd_reads "$settings_file") == GHOST_WISPR_MIC_DEVICE=Loopback ]] \
  || fail "the cfollowcontrol build's settings are [$(cat -- "$settings_file")], not the run's --env"
grep -Fq "runs ghost-wispr-cfollowcontrol-linux-arm64 of run $run_id" "$work/out" \
  || fail "the output does not name the cfollowcontrol build: $(<"$work/out")"

start_case 'an artifact with no cfollowcontrol build is refused for --build cfollowcontrol'
rm -f -- "$artifact/ghost-wispr-cfollowcontrol-linux-arm64" "$artifact/ghost-wispr-cfollowcontrol-linux-arm64.sha256"
refused 'the artifact ghost-wispr-linux-arm64 of run 1234567890 has no ghost-wispr-cfollowcontrol-linux-arm64 and ghost-wispr-cfollowcontrol-linux-arm64.sha256' \
  --build cfollowcontrol
! grep -Fq 'cat >' "$TEST_LOG/ssh" || fail 'the run copied a file to the Pi'

# A setting given without --env, as a second argument (Sol's review of #245 at 05ea9cb3): refused, and
# its value, which may be a secret, never printed.
start_case 'a setting given without --env is refused, and its value not printed'
rc=0
run_script "$run_id" 'GHOST_WISPR_NOTE=review-sentinel' || rc=$?
((rc == 2)) || fail "[a setting without --env]: exit $rc, want 2: $(<"$work/out")"
[[ ! -s $TEST_LOG/ssh && ! -s $TEST_LOG/gh && -z $(events) ]] || fail "a setting without --env reached the Pi or GitHub"
! grep -Fq 'review-sentinel' "$work/out" || fail "the refusal printed the value: $(<"$work/out")"
grep -Fq 'GHOST_WISPR_NOTE' "$work/out" || fail "the refusal does not name the key: $(<"$work/out")"
rc=0
run_script 'GHOST_WISPR_NOTE=review-sentinel' "$run_id" || rc=$?
((rc == 2)) || fail "[a setting without --env, first]: exit $rc, want 2: $(<"$work/out")"
! grep -Fq 'review-sentinel' "$work/out" || fail "the refusal printed the value: $(<"$work/out")"

# An --env whose key is no plain name, or whose value holds a line break, is a usage error before
# GitHub and the Pi, and the refusal prints no value.
start_case 'an --env that is not a plain name and a one-line value is refused before GitHub and the Pi'
for setting in NOEQUALS '=value' '1KEY=value' 'BAD-KEY=value' 'A B=value' 'KEY.X=value' $'KEY\nX=value' \
  $'GHOST_WISPR_NOTE=first line sentinel-7q\nsecond line'; do
  rc=0
  run_script "$run_id" --env "$setting" || rc=$?
  ((rc == 2)) || fail "[$setting]: exit $rc, want 2: $(<"$work/out")"
  [[ ! -s $TEST_LOG/ssh && ! -s $TEST_LOG/gh && -z $(events) ]] || fail "[$setting] reached the Pi or GitHub"
done
! grep -Fq 'sentinel-7q' "$work/out" || fail "the refusal of a value with a line break printed the value: $(<"$work/out")"
grep -Fq 'its value holds a line break' "$work/out" || fail "the refusal does not say the value holds a line break: $(<"$work/out")"
# A carriage return is a line break too (Sol's review of #245 at cc5b4777: it reached gh).
rc=0
run_script "$run_id" --env $'GHOST_WISPR_NOTE=first part sentinel-8r\rsecond part' || rc=$?
((rc == 2)) || fail "[a value with a carriage return]: exit $rc, want 2: $(<"$work/out")"
[[ ! -s $TEST_LOG/ssh && ! -s $TEST_LOG/gh && -z $(events) ]] || fail "a value with a carriage return reached the Pi or GitHub"
! grep -Fq 'sentinel-8r' "$work/out" || fail "the refusal of a value with a carriage return printed the value: $(<"$work/out")"
grep -Fq 'its value holds a line break' "$work/out" || fail "the refusal of a carriage return does not say the value holds a line break: $(<"$work/out")"
# A value that is not UTF-8 text, which systemd's environment file refuses after the release stopped
# (Sol's review of #245 at 071a736e).
rc=0
run_script "$run_id" --env $'GHOST_WISPR_NOTE=caf\xe9 sentinel-u8' || rc=$?
((rc == 2)) || fail "[a value that is not UTF-8]: exit $rc, want 2: $(<"$work/out")"
[[ ! -s $TEST_LOG/ssh && ! -s $TEST_LOG/gh && -z $(events) ]] || fail "a value that is not UTF-8 reached the Pi or GitHub"
! grep -Fq 'sentinel-u8' "$work/out" || fail "the refusal of a value that is not UTF-8 printed the value: $(<"$work/out")"
grep -Fq 'its value is not UTF-8 text' "$work/out" || fail "the refusal does not say the value is not UTF-8 text: $(<"$work/out")"
# Unicode noncharacters, which systemd's UTF-8 check refuses too (Sol's review of #245 at a24165a3):
# U+FDD0, U+FFFF and U+10FFFF, as UTF-8.
for noncharacter in $'\xef\xb7\x90' $'\xef\xbf\xbf' $'\xf4\x8f\xbf\xbf'; do
  rc=0
  run_script "$run_id" --env "GHOST_WISPR_NOTE=a${noncharacter}z sentinel-nc" || rc=$?
  ((rc == 2)) || fail "[a value with a noncharacter]: exit $rc, want 2: $(<"$work/out")"
  [[ ! -s $TEST_LOG/ssh && ! -s $TEST_LOG/gh && -z $(events) ]] || fail "a value with a noncharacter reached the Pi or GitHub"
  ! grep -Fq 'sentinel-nc' "$work/out" || fail "the refusal of a value with a noncharacter printed the value: $(<"$work/out")"
  grep -Fq 'its value is not UTF-8 text' "$work/out" || fail "the refusal of a noncharacter does not say why: $(<"$work/out")"
done

# Byte sequences that are not UTF-8 though glibc's iconv passes some of them (Sol's review of #245 at
# f1d11177): U+110000 (F4 90 80 80), five- and six-byte forms, a UTF-16 surrogate (U+D800, ED A0 80),
# and an overlong form of / (C0 AF).
for invalid in $'\xf4\x90\x80\x80' $'\xf8\x88\x80\x80\x80' $'\xfc\x84\x80\x80\x80\x80' $'\xed\xa0\x80' $'\xc0\xaf'; do
  rc=0
  run_script "$run_id" --env "GHOST_WISPR_NOTE=a${invalid}z sentinel-iv" || rc=$?
  ((rc == 2)) || fail "[a value with the bytes $(printf '%s' "$invalid" | od -An -tx1)]: exit $rc, want 2: $(<"$work/out")"
  [[ ! -s $TEST_LOG/ssh && ! -s $TEST_LOG/gh && -z $(events) ]] || fail "a value that is not UTF-8 reached the Pi or GitHub"
  ! grep -Fq 'sentinel-iv' "$work/out" || fail "the refusal of a value that is not UTF-8 printed the value: $(<"$work/out")"
  grep -Fq 'its value is not UTF-8 text' "$work/out" || fail "the refusal of a value that is not UTF-8 does not say why: $(<"$work/out")"
done

start_case 'UTF-8 text that is not ASCII reaches the build byte for byte'
# The control of the refusals above: accented letters, a symbol, U+FEFF, an emoji and U+10FFFD, the
# highest code point that is no noncharacter, are text systemd's environment file holds.
readonly unicode_value=$'café ✓ \xef\xbb\xbf \xf0\x9f\x98\x80 \xf4\x8f\xbf\xbd'
run_script "$run_id" --env "GHOST_WISPR_NOTE=$unicode_value" || fail "exit $?: $(<"$work/out")"
read_back=$(systemd_reads "$settings_file") || fail "systemd cannot read $settings_file: $(cat -- "$settings_file")"
[[ $read_back == "GHOST_WISPR_NOTE=$unicode_value" ]] || fail "systemd reads [$read_back] from $settings_file, not the value byte for byte"

start_case 'a usage error changes nothing'
for args in '' '--run' '--bogus' 'abc' '12 34' '12;id' '-1' '1234567890 --env' '--env=GHOST_WISPR_X=1 1234567890' \
  '1234567890 --build' '1234567890 --build callfault' '1234567890 --build=citemscontrol' \
  '1234567890 --build citemscontrol --build citemscontrol' '1234567890 --build citemscontrol --build cfollowcontrol' \
  '1234567890 --build=cfollowcontrol' '1234567890 --build CFOLLOWCONTROL'; do
  rc=0
  # shellcheck disable=SC2086 # each case is its words
  run_script $args || rc=$?
  ((rc == 2)) || fail "[$args]: exit $rc, want 2: $(<"$work/out")"
  [[ ! -s $TEST_LOG/ssh && ! -s $TEST_LOG/gh && -z $(events) ]] || fail "[$args] reached the Pi or GitHub"
done

printf 'branch run test passed\n'
