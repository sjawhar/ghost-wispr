#!/usr/bin/env bash
# Runs deploy/pi/callfault-run.sh against a fake Pi and a fake GitHub, and checks the fault run it
# starts: it copies the callfault binary of the release whose commit the Pi runs, checked against
# that release's published .sha256; it stops ghost-wispr.service, then starts the binary as the
# transient user unit ghost-wispr-callfault, with RuntimeMaxSec=2h and an ExecStopPost that starts
# ghost-wispr.service again; so the release's service runs again when the fault build exits, and
# when the unit reaches its 2 hours. Each refusal changes nothing on the Pi.
#
# The fakes: ssh runs the remote command here; curl serves fixture files for the Pi's /api/version,
# GitHub's release list and the release's assets; systemctl and systemd-run keep each user unit's
# state in a directory. The test ends a unit as systemd does: when the unit's program exits, or once
# it has run for its RuntimeMaxSec, it runs the unit's ExecStopPost commands in order. So a pass
# shows the commands the script gives systemd, not that systemd runs them on the Pi.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
readonly script="$script_dir/callfault-run.sh"
readonly release_unit="$script_dir/files/ghost-wispr.service"
work=$(mktemp -d)
readonly work
trap 'rm -rf -- "$work"' EXIT

name=setup
fail() {
  printf 'callfault run test FAILED: %s: %s\n' "$name" "$*" >&2
  exit 1
}

# The script reads neutral deployment settings: the Pi is ghost-wispr.example-tailnet.ts.net.
export GHOST_WISPR_PI_ENV="$script_dir/test-pi.env"
export GHOST_WISPR_RELEASES_API=https://api.example.com/repos/example/ghost-wispr/releases
export TEST_PI=ghost-wispr@ghost-wispr.example-tailnet.ts.net
export TEST_WEB=$work/web TEST_UNITS=$work/units TEST_LOG=$work/log
export XDG_RUNTIME_DIR=$work/run
readonly bin=$work/bin
mkdir -p -- "$bin" "$TEST_WEB" "$TEST_UNITS" "$TEST_LOG"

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

# The fake curl serves the file of TEST_WEB that its URL names (each character outside
# [A-Za-z0-9._-] made _), and fails as curl -f does on a 404 when there is none. A file with the
# suffix .<n> answers the n-th request of its URL in place of it, as a status that changes between
# two reads. TEST_START_DURING_DOWNLOAD names a unit that takes the release's place while a file
# downloads, as another member's run would: the release stops, and the unit runs.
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
if [[ -n $out && -n ${TEST_START_DURING_DOWNLOAD:-} ]]; then
  echo inactive >"$TEST_UNITS/ghost-wispr.state"
  echo active >"$TEST_UNITS/$TEST_START_DURING_DOWNLOAD.state"
fi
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

# --- GitHub's side: the release of the commit the Pi runs, on the second page of the list.

readonly commit=0123456789abcdef0123456789abcdef01234567 tag=v2026.11.28-0123456
readonly download=https://github.example.com/example/ghost-wispr/releases/download/$tag
serve() { cp -- "$2" "$TEST_WEB/${1//[^A-Za-z0-9._-]/_}"; }
serve_text() { printf '%s' "$2" >"$TEST_WEB/${1//[^A-Za-z0-9._-]/_}"; }
unserve() { rm -f -- "$TEST_WEB/${1//[^A-Za-z0-9._-]/_}"; }

# The callfault build: `help` after each --fault it knows exits 0, and an unknown fault exits 2, as
# ghost-wispr's callfault build does.
cat >"$work/ghost-wispr-callfault-linux-arm64" <<'EOF'
#!/usr/bin/env bash
printf 'callfault binary %s\n' "$*" >>"$TEST_LOG/binary"
while [[ ${1:-} == --fault ]]; do
  [[ ${2:-} == skew_no_drift ]] || { printf 'ghost-wispr: unknown fault "%s" (--fault); this build knows: skew_no_drift\n' "${2:-}" >&2; exit 2; }
  shift 2
done
EOF
chmod 0755 "$work/ghost-wispr-callfault-linux-arm64"
(cd -- "$work" && sha256sum ghost-wispr-callfault-linux-arm64 >ghost-wispr-callfault-linux-arm64.sha256)
binary_sum=$(cut -d' ' -f1 <"$work/ghost-wispr-callfault-linux-arm64.sha256")
readonly binary_sum

assets_json() {
  jq -n --arg d "$download" '[$ARGS.positional[] | {name: ., browser_download_url: "\($d)/\(.)"}]' --args "$@"
}
release_json() { jq -n --arg t "$tag" --arg c "$commit" --argjson a "$(assets_json "$@")" '{tag_name: $t, target_commitish: $c, assets: $a}'; }
jq -n '[range(100) | {tag_name: "v2026.11.28-filler\(.)", target_commitish: ("f" * 39 + (. % 10 | tostring)), assets: []}]' \
  >"$work/page-1.json"
serve "$GHOST_WISPR_RELEASES_API?per_page=100&page=1" "$work/page-1.json"
serve_release() { serve_text "$GHOST_WISPR_RELEASES_API?per_page=100&page=2" "[$(release_json "$@")]"; }
serve_release ghost-wispr-linux-arm64 ghost-wispr-linux-arm64.sha256 \
  ghost-wispr-callfault-linux-arm64 ghost-wispr-callfault-linux-arm64.sha256
serve "$download/ghost-wispr-callfault-linux-arm64" "$work/ghost-wispr-callfault-linux-arm64"
serve "$download/ghost-wispr-callfault-linux-arm64.sha256" "$work/ghost-wispr-callfault-linux-arm64.sha256"
serve_text http://127.0.0.1:8080/api/version "{\"commit\":\"$commit\",\"version\":\"dev\"}"
readonly idle_status='{"active_session_id":"","call":{"state":"none","link":"down","build":"release"}}'
serve_text http://127.0.0.1:8080/api/status "$idle_status"

# --- The cases.

readonly runtime_bin=$XDG_RUNTIME_DIR/ghost-wispr-callfault/ghost-wispr
readonly stop_post='--property=ExecStopPost=/usr/bin/systemctl --user start --no-block ghost-wispr.service'

# start_case NAME: a Pi whose release runs, with no fault run and no copy of the fault build.
start_case() {
  name=$1
  rm -rf -- "${TEST_UNITS:?}"/* "${TEST_LOG:?}"/* "$XDG_RUNTIME_DIR"
  mkdir -p -- "$XDG_RUNTIME_DIR"
  echo active >"$TEST_UNITS/ghost-wispr.state"
  : >"$TEST_LOG/events"
}
state() { cat -- "$TEST_UNITS/$1.state" 2>/dev/null || echo inactive; }
events() { paste -sd '|' "$TEST_LOG/events"; }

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

# A run with a fault: the release stops, then the fault build runs as ghost-wispr-callfault.
start_case 'a run stops the release and starts the fault build'
run_script --fault skew_no_drift || fail "exit $?: $(<"$work/out")"
[[ $(events) == 'stop ghost-wispr.service|run ghost-wispr-callfault.service' ]] \
  || fail "the Pi saw [$(events)], not the release's stop and then the fault unit's start"
[[ $(state ghost-wispr) == inactive && $(state ghost-wispr-callfault) == active ]] \
  || fail "ghost-wispr.service is $(state ghost-wispr) and ghost-wispr-callfault $(state ghost-wispr-callfault)"
[[ $(paste -sd ' ' "$TEST_UNITS/ghost-wispr-callfault.program") == "$runtime_bin --fault skew_no_drift" ]] \
  || fail "the unit runs [$(paste -sd ' ' "$TEST_UNITS/ghost-wispr-callfault.program")], not $runtime_bin --fault skew_no_drift"
[[ -x $runtime_bin && $(sha256sum <"$runtime_bin" | cut -d' ' -f1) == "$binary_sum" ]] \
  || fail "the Pi's $runtime_bin is not the release's callfault binary, executable"
[[ $(cat -- "$TEST_LOG/binary") == 'callfault binary --fault skew_no_drift help' ]] \
  || fail "the script checked the fault build as [$(paste -sd '|' "$TEST_LOG/binary")], not once with its faults and help before the stop"
grep -Fqx "$GHOST_WISPR_RELEASES_API?per_page=100&page=2" "$TEST_LOG/curl" \
  || fail "the script did not read the second page of the releases: $(paste -sd ' ' "$TEST_LOG/curl")"
grep -Fqx http://127.0.0.1:8080/api/version "$TEST_LOG/curl" || fail "the script did not read the Pi's /api/version on the Pi"
while IFS= read -r line; do
  [[ $line == *"-o BatchMode=yes"* && $line == *"-o ConnectTimeout=10"* && $line == *" $TEST_PI "* ]] \
    || fail "an SSH call is not BatchMode to $TEST_PI with a 10 s connect timeout: $line"
done <"$TEST_LOG/ssh"
options=$TEST_UNITS/ghost-wispr-callfault.options
for option in --unit=ghost-wispr-callfault --property=RuntimeMaxSec=2h "$stop_post" \
  --property=Conflicts=ghost-wispr.service --property=After=ghost-wispr.service; do
  grep -Fqx -- "$option" "$options" || fail "the unit has no $option: $(paste -sd ' ' "$options")"
done
# The release's own process settings, read from its unit: the fault build is the one Ghost Wispr
# process, with the release's config, data directory and environment.
settings=$(grep -E '^(WorkingDirectory|EnvironmentFile|LimitCORE|MemorySwapMax)=' "$release_unit") \
  || fail "deploy/pi/files/ghost-wispr.service names none of the settings the fault unit copies"
(($(grep -c . <<<"$settings") == 4)) || fail "deploy/pi/files/ghost-wispr.service names [$settings], not the four settings"
while IFS= read -r setting; do
  grep -Fqx -- "--property=$setting" "$options" || fail "the unit lacks the release's $setting: $(paste -sd ' ' "$options")"
done <<<"$settings"
# The light goes off before the release starts, as the release's own unit turns it off at its stop.
grep -Fqx -- '--property=ExecStopPost=-/opt/ghost-wispr/ghost-wispr light-off' "$options" \
  || fail "the unit does not turn the light off at its stop: $(paste -sd ' ' "$options")"

name='the stop starts the release again when the fault build exits'
unit_ends ghost-wispr-callfault exit
[[ $(state ghost-wispr) == active && $(state ghost-wispr-callfault) == inactive ]] \
  || fail "after the fault build exited, ghost-wispr.service is $(state ghost-wispr)"
[[ $(events) == *'|end ghost-wispr-callfault.service (exit)|release binary light-off|start ghost-wispr.service' ]] \
  || fail "the unit's stop gave [$(events)], not the light's off and then the release's start"

start_case 'the stop starts the release again at 2 hours'
run_script || fail "exit $?: $(<"$work/out")"
[[ $(paste -sd ' ' "$TEST_UNITS/ghost-wispr-callfault.program") == "$runtime_bin" ]] \
  || fail "with no fault, the unit runs [$(paste -sd ' ' "$TEST_UNITS/ghost-wispr-callfault.program")]"
unit_has_run ghost-wispr-callfault 7199
[[ $(state ghost-wispr-callfault) == active && $(state ghost-wispr) == inactive ]] \
  || fail "before 2 hours, ghost-wispr-callfault is $(state ghost-wispr-callfault) and ghost-wispr.service $(state ghost-wispr)"
unit_has_run ghost-wispr-callfault 7200
[[ $(state ghost-wispr-callfault) == inactive && $(state ghost-wispr) == active ]] \
  || fail "at 2 hours, ghost-wispr-callfault is $(state ghost-wispr-callfault) and ghost-wispr.service $(state ghost-wispr)"
[[ $(events) == *'|end ghost-wispr-callfault.service (RuntimeMaxSec)|release binary light-off|start ghost-wispr.service' ]] \
  || fail "at 2 hours the Pi saw [$(events)]"

# refused WORDS [ARGS...]: the run with ARGS exits 1, its output holds WORDS, and nothing on the Pi
# changed: the release runs, and no unit started or stopped.
refused() {
  local rc=0 said=$1
  shift
  run_script "$@" || rc=$?
  ((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
  grep -Fq -- "$said" "$work/out" || fail "the output does not say '$said': $(<"$work/out")"
  [[ -z $(events) && $(state ghost-wispr) == active ]] || fail "the Pi saw [$(events)]; ghost-wispr.service is $(state ghost-wispr)"
}

# no_download: the run fetched nothing from the release and copied nothing to the Pi.
no_download() {
  ! grep -Fq "$download/" "$TEST_LOG/curl" || fail "the run downloaded from the release: $(paste -sd ' ' "$TEST_LOG/curl")"
  ! grep -Fq 'cat >' "$TEST_LOG/ssh" || fail 'the run copied a file to the Pi'
}

start_case 'an unknown fault is refused before the release stops'
refused 'unknown fault "no_such_fault"' --fault no_such_fault

start_case 'a second run is refused while one runs'
echo active >"$TEST_UNITS/ghost-wispr-callfault.state"
refused 'ghost-wispr-callfault.service already runs'
[[ $(state ghost-wispr-callfault) == active ]] || fail 'the first run was stopped'
no_download

start_case "a run is refused while a pull request's build runs"
echo inactive >"$TEST_UNITS/ghost-wispr.state"
echo active >"$TEST_UNITS/ghost-wispr-branch.state"
rc=0
run_script --fault skew_no_drift || rc=$?
((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
grep -Fq "ghost-wispr-branch.service runs a pull request's build" "$work/out" \
  || fail "the output does not say a pull request's build holds the Pi: $(<"$work/out")"
[[ -z $(events) ]] || fail "the Pi saw [$(events)]"
[[ $(state ghost-wispr-branch) == active && $(state ghost-wispr) == inactive && $(state ghost-wispr-callfault) == inactive ]] \
  || fail "ghost-wispr-branch is $(state ghost-wispr-branch), ghost-wispr.service $(state ghost-wispr), ghost-wispr-callfault $(state ghost-wispr-callfault)"
no_download

start_case "a pull request's build that starts during the download is refused just before the stop"
rc=0
export TEST_START_DURING_DOWNLOAD=ghost-wispr-branch
run_script --fault skew_no_drift || rc=$?
unset TEST_START_DURING_DOWNLOAD
((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
grep -Fq 'ghost-wispr-branch.service runs; ghost-wispr.service was not touched' "$work/out" \
  || fail "the output does not say the pull request's build holds the Pi: $(<"$work/out")"
[[ -z $(events) ]] || fail "the Pi saw [$(events)]"
[[ $(state ghost-wispr-branch) == active && $(state ghost-wispr) == inactive && $(state ghost-wispr-callfault) == inactive ]] \
  || fail "ghost-wispr-branch is $(state ghost-wispr-branch), ghost-wispr.service $(state ghost-wispr), ghost-wispr-callfault $(state ghost-wispr-callfault)"
[[ ! -e $runtime_bin ]] || fail "the Pi holds $runtime_bin"

start_case 'a recorder that records a session is refused before any download'
serve_text http://127.0.0.1:8080/api/status '{"active_session_id":"20261128150000","call":null}'
refused 'the recorder is busy (active session)'
no_download
serve_text http://127.0.0.1:8080/api/status "$idle_status"

start_case 'a call that starts during the download is refused just before the stop'
serve_text http://127.0.0.1:8080/api/status.2 '{"active_session_id":"","call":{"state":"checking"}}'
refused 'the recorder is busy (call checking); ghost-wispr.service was not stopped'
grep -Fqx "$download/ghost-wispr-callfault-linux-arm64" "$TEST_LOG/curl" || fail 'the run did not download the binary before its second read'
(($(grep -cxF http://127.0.0.1:8080/api/status "$TEST_LOG/curl") == 2)) \
  || fail "the run read /api/status $(grep -cxF http://127.0.0.1:8080/api/status "$TEST_LOG/curl") times, not twice"
unserve http://127.0.0.1:8080/api/status.2

start_case 'a stop that fails starts the release again and starts no fault build'
rc=0
export TEST_FAIL_STOP=1
run_script --fault skew_no_drift || rc=$?
unset TEST_FAIL_STOP
((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
grep -Fq 'ghost-wispr.service did not stop; it was started again, and is active; the fault build was not started' "$work/out" \
  || fail "the output does not say what the failed stop left: $(<"$work/out")"
[[ $(events) == 'failed stop ghost-wispr.service|start ghost-wispr.service' && $(state ghost-wispr) == active ]] \
  || fail "the Pi saw [$(events)]; ghost-wispr.service is $(state ghost-wispr)"
[[ $(state ghost-wispr-callfault) == inactive ]] || fail 'a fault unit runs after the failed stop'

start_case 'a binary that does not match its .sha256 is refused'
printf 'x' >>"$TEST_WEB/${download//[^A-Za-z0-9._-]/_}_ghost-wispr-callfault-linux-arm64"
refused 'does not match its .sha256'
[[ ! -e $runtime_bin ]] || fail "the Pi holds $runtime_bin"
serve "$download/ghost-wispr-callfault-linux-arm64" "$work/ghost-wispr-callfault-linux-arm64"

start_case 'a copy that differs on the Pi is refused'
export TEST_CORRUPT_COPY=1
refused 'the copy on the Pi'
unset TEST_CORRUPT_COPY
[[ ! -e $runtime_bin ]] || fail "the Pi holds $runtime_bin"

start_case "a release with no callfault binary is refused"
serve_release ghost-wispr-linux-arm64 ghost-wispr-linux-arm64.sha256
refused "has no ghost-wispr-callfault-linux-arm64"
serve_release ghost-wispr-linux-arm64 ghost-wispr-linux-arm64.sha256 \
  ghost-wispr-callfault-linux-arm64 ghost-wispr-callfault-linux-arm64.sha256

start_case 'a commit no release names is refused'
serve_text http://127.0.0.1:8080/api/version '{"commit":"cccccccccccccccccccccccccccccccccccccccc"}'
refused 'no release names commit cccccccccccccccccccccccccccccccccccccccc'
serve_text http://127.0.0.1:8080/api/version "{\"commit\":\"$commit\",\"version\":\"dev\"}"

start_case "a Pi whose /api/version cannot be read is refused"
unserve http://127.0.0.1:8080/api/version
refused 'cannot read the commit the Pi runs'
serve_text http://127.0.0.1:8080/api/version "{\"commit\":\"$commit\",\"version\":\"dev\"}"

start_case 'a fault unit that does not start leaves the release running'
rc=0
export TEST_FAIL_RUN=1
run_script --fault skew_no_drift || rc=$?
unset TEST_FAIL_RUN
((rc == 1)) || fail "exit $rc, want 1: $(<"$work/out")"
[[ $(events) == 'stop ghost-wispr.service|start ghost-wispr.service' && $(state ghost-wispr) == active ]] \
  || fail "the Pi saw [$(events)]; ghost-wispr.service is $(state ghost-wispr)"

start_case 'a usage error changes nothing'
for args in '--fault' '--bogus' 'skew_no_drift' '--fault skew_no_drift;id' '--fault Skew'; do
  rc=0
  # shellcheck disable=SC2086 # each case is its words
  run_script $args || rc=$?
  ((rc == 2)) || fail "[$args]: exit $rc, want 2: $(<"$work/out")"
  [[ ! -s $TEST_LOG/ssh && -z $(events) ]] || fail "[$args] reached the Pi"
done

printf 'callfault run test passed\n'
