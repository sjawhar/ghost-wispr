#!/usr/bin/env bash
# Runs deploy/pi/provision.sh from a release's deploy set, the directory that
# deploy/pi/build-deploy-tarball.sh --stage writes as release.yml builds it, on a fake Pi: its deploy
# directory, its user unit directory and its key, under one temporary directory
# (dispatch://INFRA-5935/spec R14 and R16, check c-provision). Fakes stand in for sudo, systemd's
# system manager with the transient units that a run and its join are, systemctl --user, id, ip,
# curl, jq, install, openssl, journalctl (through sudo) and tailscale with its Serve setting, and for
# the release binary that the nightly update installs. The release's pi.env is deploy/pi/test-pi.env,
# with the SHA-256 the manifest gives it, so no case reads the office Pi's settings.
#
# It checks that provision.sh reads no bundle; refuses a directory that is not a release's; writes
# the Google credential files from pi.env where they are missing and only compares them where they
# exist; installs the bootstrap files and the release's update.sh, pi-lib.sh and pi.env before it
# starts the nightly update, once and through systemd; writes no .env and installs no system file
# itself; makes Serve serve.conf's for the device's name, with tailscale serve reset when it is not;
# and joins the tailnet with the client id and the subject of pi.env, in a join command that resets
# Serve, holds each Serve call as text and reads no file of the release's directory. The detached
# join accepts the tailnet's subnet routes
# only when the route check that provision.sh installs beside the token finds that no peer's route
# overlaps a network of the Pi; the check runs alone on the Pi's networks and on tailnet statuses of
# each kind. It runs each run as one transient system unit, which a second run is refused while it
# or its join is active and whose stop ends every command of it. It also runs provision.sh --key,
# --certificate and --models. The fakes are no Pi, so a pass does not show one; the unit's real
# systemd behavior is deploy/pi/provision_unit_test.sh's.
# shellcheck disable=SC2015,SC2016 # Assertions use A && B || fail; quoted remote-shell programs expand on the fake Pi.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
repo_root="$(cd -- "$script_dir/../.." && pwd)"
readonly repo_root
work_dir=$(mktemp -d)
readonly work_dir
trap 'rm -rf -- "$work_dir"' EXIT

# The cases of this test, each of which begin names.
readonly case_names=(cleanup bundle-refused not-a-release first-run one-update-start
  release-files-first credentials-written bootstrap-files no-env-no-system-files groups-and-linger
  join-command idempotent credentials-same credentials-differ client-id newer-release
  newer-release-certificate bootstrap-repair provisioning-window serve provision-unit update-fails recorder-unit join
  route-check manager-env key certificate models)
current_case=setup
ran_cases=' '

fail() {
  printf 'provision run test FAILED (%s): %s\n' "$current_case" "$*" >&2
  exit 1
}

# begin NAME starts the case NAME, which each failure then names.
begin() {
  [[ " ${case_names[*]} " == *" $1 "* ]] || fail "begin: $1 is not a case of this test"
  current_case=$1
  if [[ $ran_cases != *" $1 "* ]]; then
    ran_cases+="$1 "
    printf 'provision run test: %s\n' "$1"
  fi
}

uid=$(id -u)
readonly uid runtime_dir="/run/user/$uid"
[[ -d $runtime_dir ]] || fail "this test needs $runtime_dir, where provision.sh renders the credential files"

readonly bin=$work_dir/bin join=$work_dir/join pi=$work_dir/pi stage=$work_dir/stage first_join=$work_dir/first-join
readonly deploy=$pi/opt units=$pi/units key_dir=$pi/identity sysroot=$pi/root state=$pi/state
readonly key=$key_dir/key.pem
readonly release_commit=0123456789abcdef0123456789abcdef01234567
# The commits of the releases that the real nightly update installs here, the commit a binary
# answers when it never reports its own, and a commit that no release here has.
readonly commit_a=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa commit_b=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb \
  commit_c=cccccccccccccccccccccccccccccccccccccccc wrong_commit=0000000000000000000000000000000000000000 \
  other_commit=89abcdef0123456789abcdef0123456789abcdef
# What test-pi.env sets as PI_TAILNET_CLIENT_ID and PI_SERVICE_ACCOUNT_UNIQUE_ID, written out here.
readonly client_id=k-test-client-id subject=123456789012345678901
real_date=$(command -v date)
real_sleep=$(command -v sleep)
real_jq=$(command -v jq)
real_install=$(command -v install)
real_openssl=$(command -v openssl)
readonly real_date real_sleep real_jq real_install real_openssl
# The release API and the recorder's two answers, as the real nightly update reads them here.
readonly release_api=https://api.test.invalid/releases/latest status_url=http://recorder.test.invalid/api/status \
  version_url=http://recorder.test.invalid/api/version
# The bound of each tailscale call of the Serve apply: 5 s here, where a call that hangs must end
# soon, and a fake call on a loaded dev box still ends in time. A run's id, which names its Serve
# unit and its directory under the join directory, is a UUID.
readonly tailscale_call_timeout=5 \
  uuid_re='[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}'
# The fake system manager's transient units: a file NAME.service for each active one
# (start_system_unit), which the fake systemctl reads and stops. Each fake unit, the run's, its
# Serve apply's, notes its session, the control group a unit's stop ends, in TEST_UNIT_SESSIONS, and
# the test's exit stops each one (stop_fake_units). Once TEST_STOPPING exists, no fake unit starts.
readonly system_units=$work_dir/system-units
export TEST_LOG="$work_dir/log" TEST_UID="$uid" TEST_RUNTIME_DIR="$runtime_dir" TEST_DEPLOY="$deploy" \
  TEST_UNIT_DIR="$units" TEST_BINARY="$work_dir/recorder-binary" \
  TEST_RECORDER_UNIT="$repo_root/deploy/pi/files/ghost-wispr.service" TEST_SERVE_STATE="$work_dir/serve.json" \
  TEST_SERVE_HOST=ghost-wispr.example-tailnet.ts.net TEST_ROUTE_ALL="$work_dir/route-all" TEST_SUBJECT="$subject" \
  TEST_REAL_DATE="$real_date" TEST_REAL_SLEEP="$real_sleep" TEST_STATE="$state" TEST_RELEASES="$work_dir/releases" \
  TEST_CLOCK="$work_dir/clock" TEST_SYSTEM_UNITS="$system_units" TEST_REAL_JQ="$real_jq" \
  TEST_REAL_INSTALL="$real_install" TEST_REAL_OPENSSL="$real_openssl" \
  TEST_UNIT_SESSIONS="$work_dir/unit-sessions" TEST_STOPPING="$work_dir/stopping" \
  TEST_FAKE_JOURNALD="$script_dir/testdata/fake-journald"
mkdir -p -- "$bin" "$join" "$first_join" "$TEST_RELEASES" "$system_units"

# unit_pids SID... prints the PID of each process of the sessions SID... that is this test's, whose
# environment holds this test's TEST_LOG, compared as text: a session ID that the system has since
# given to another session is not this test's, and none of its processes is printed. As a pattern,
# the "." of a temporary path would match any character (GPT-6.1 Sol's review of #208, round 3).
unit_pids() {
  local pid sid
  while read -r pid sid; do
    [[ " $* " == *" $sid "* ]] || continue
    if grep -qzxF -- "TEST_LOG=$TEST_LOG" "/proc/$pid/environ" 2>/dev/null; then
      printf '%s\n' "$pid"
    fi
  done < <(ps -eo pid=,sid=)
}
# stop_fake_units stops each fake unit that the test started and TEST_UNIT_SESSIONS notes, by its
# session: SIGTERM to each of its processes that unit_pids names, then SIGKILL to any left 5 s
# later, as a unit's stop does. Then it forgets them.
stop_fake_units() {
  local name sid pids sids=()
  [[ -s $TEST_UNIT_SESSIONS ]] || return 0
  while read -r name sid; do
    [[ ! $sid =~ ^[0-9]+$ ]] || sids+=("$sid")
  done <"$TEST_UNIT_SESSIONS"
  : >"$TEST_UNIT_SESSIONS"
  ((${#sids[@]})) || return 0
  pids=$(unit_pids "${sids[@]}")
  # shellcheck disable=SC2086 # One PID a word.
  [[ -z $pids ]] || kill -TERM $pids 2>/dev/null || true
  for _ in {1..50}; do
    pids=$(unit_pids "${sids[@]}")
    [[ -n $pids ]] || return 0
    "$real_sleep" 0.1
  done
  # shellcheck disable=SC2086 # One PID a word.
  kill -KILL $pids 2>/dev/null || true
}
# stop_test runs on each exit of the test, a failed case's among them: no fake unit starts from
# then on, each fake unit and each background job of the test stops, by its session or its exact
# PID, and the test's directory goes. A case that fails midway left its units running before.
# PROVISION_RUN_TEST_KEEP_UNITS, which only the cleanup case sets, plants the old exit: the stops
# are skipped, so that case can show its check finds what they leave.
stop_test() {
  local job
  : >"$TEST_STOPPING" 2>/dev/null || true
  if [[ -z ${PROVISION_RUN_TEST_KEEP_UNITS:-} ]]; then
    stop_fake_units || true
    for job in $(jobs -p); do
      kill "$job" 2>/dev/null || true
    done
  fi
  rm -rf -- "$work_dir"
}
trap stop_test EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

# hang WHAT: what each fake does in place of a command that never ends. It writes its PID to
# $TEST_LOG.hung-WHAT, and then waits 600 s.
cat >"$bin/hang" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$$" >"$TEST_LOG.hung-$1"
exec "$TEST_REAL_SLEEP" 600
EOF

# id answers as for ghost-wispr; with TEST_ID_HANG, id -nG ghost-wispr, the groups pipeline's first
# command, never ends.
cat >"$bin/id" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  -un) printf 'ghost-wispr\n' ;;
  '-u ghost-wispr') printf '%s\n' "$TEST_UID" ;;
  '-nG ghost-wispr')
    [[ -z ${TEST_ID_HANG:-} ]] || exec hang id
    printf 'ghost-wispr sudo plugdev input\n'
    ;;
  *) printf 'fake id: %s\n' "$*" >&2; exit 1 ;;
esac
EOF

# jq, install and openssl are the real ones, but for one call each that never ends: with
# TEST_JQ_HANG, jq's read of the names that the release's manifest lists; with TEST_INSTALL_HANG, the
# install of the user unit directory; with TEST_OPENSSL_HANG, provision.sh --key's openssl req.
cat >"$bin/jq" <<'EOF'
#!/usr/bin/env bash
if [[ -n ${TEST_JQ_HANG:-} && " $* " == *' .files | objects | keys[] '* ]]; then
  exec hang jq
fi
exec "$TEST_REAL_JQ" "$@"
EOF
cat >"$bin/install" <<'EOF'
#!/usr/bin/env bash
if [[ -n ${TEST_INSTALL_HANG:-} && $* == "-d -m 0755 -- $TEST_UNIT_DIR" ]]; then
  exec hang install
fi
exec "$TEST_REAL_INSTALL" "$@"
EOF
# With TEST_OPENSSL_VERIFY_FAILURE, a request's signature check fails as OpenSSL 3.0's does: it
# prints the failure and exits 0.
cat >"$bin/openssl" <<'EOF'
#!/usr/bin/env bash
if [[ -n ${TEST_OPENSSL_HANG:-} && ${1:-} == req ]]; then
  exec hang openssl
fi
if [[ -n ${TEST_OPENSSL_VERIFY_FAILURE:-} && ${1:-} == req && " $* " == *' -verify '* ]]; then
  cat >/dev/null
  printf 'Certificate request self-signature verify failure\n' >&2
  exit 0
fi
exec "$TEST_REAL_OPENSSL" "$@"
EOF
# sync, mv and rm log each call in $TEST_LOG.fs, in the order they ran, which testdata/durable-writes
# reads for the order of pi-lib.sh's durable_rename and durable_remove (expect_durable). sync syncs
# nothing: the test's files need not reach a disk; a sync of the path TEST_SYNC_FAIL names fails. mv
# and rm are the real ones, but a rename onto the path TEST_MV_FAIL names fails, and renames nothing.
# The log is for the calls of provision.sh and the update it starts: each fake below renames and
# removes its own files with /bin/mv and /bin/rm, never through these. A fake's line could otherwise
# fall between a rename and its directory's sync, as system-unit's removal of its main-PID file, made
# while the unit's run goes on, did (GPT-6.1 Sol's review of #212, round 4; the key case checks it).
cat >"$bin/sync" <<'EOF'
#!/usr/bin/env bash
[[ -z ${TEST_LOG:-} ]] || printf 'sync %s\n' "$*" >>"$TEST_LOG.fs"
if [[ -n ${TEST_SYNC_FAIL:-} && ${!#} == "$TEST_SYNC_FAIL" ]]; then
  printf 'sync: error syncing %s: Input/output error (made to fail)\n' "$TEST_SYNC_FAIL" >&2
  exit 1
fi
EOF
cat >"$bin/mv" <<'EOF'
#!/usr/bin/env bash
[[ -z ${TEST_LOG:-} ]] || printf 'mv %s\n' "$*" >>"$TEST_LOG.fs"
if [[ -n ${TEST_MV_FAIL:-} && ${!#} == "$TEST_MV_FAIL" ]]; then
  printf 'mv: cannot move to %s: made to fail\n' "$TEST_MV_FAIL" >&2
  exit 1
fi
exec /bin/mv "$@"
EOF
cat >"$bin/rm" <<'EOF'
#!/usr/bin/env bash
[[ -z ${TEST_LOG:-} ]] || printf 'rm %s\n' "$*" >>"$TEST_LOG.fs"
exec /bin/rm "$@"
EOF

# The fake sudo logs each command. It runs install -d, less -o and -g, which need root; keeps what is
# installed from standard input as $TEST_LOG.installed-NAME; runs tailscale through the fake below;
# prints $TEST_JOURNAL for journalctl, or for journalctl -u of a Serve unit that unit's lines. Of
# systemd-run it starts the run's unit, ghost-wispr-provision, with system-unit below; keeps the
# join's command, and its whole line, to run the join below; and runs a systemd-run --wait unit,
# provision.sh's Serve apply, on the serve-apply that provision.sh installed, with its lines in
# $TEST_LOG.serve-journal, and marks its end with $TEST_LOG.serve-unit-done; and runs nothing else.
# provision.sh installs its own files as ghost-wispr, and the nightly update the system files: any
# other install with sudo, any udevadm call and a logind restart are errors that the test reports.
# The nightly update's own calls each have -n: it installs the system files under
# GHOST_WISPR_SYSTEM_ROOT, reloads udev and restarts logind, which the log records, restarts journald,
# flushes the journal and reads journald's usage line, each of which the fake journald
# (testdata/fake-journald, state in $TEST_STATE/journald) does, and reads Serve's setting.
cat >"$bin/sudo" <<'EOF'
#!/usr/bin/env bash
# The start of the run's own unit is logged apart, in $TEST_LOG.provision-units: $TEST_LOG holds what
# the run does on the Pi.
[[ $* == 'systemd-run --unit=ghost-wispr-provision '* ]] || printf 'sudo %s\n' "$*" >>"$TEST_LOG"
# Real sudo closes each descriptor above 2 (sudoers' closefrom, 3 by default).
for fd in 3 4 5 6 7 8 9; do
  eval "exec $fd>&-"
done 2>/dev/null
# unit_is_active NAME: the fake system manager has NAME.service active, with a main process alive.
unit_is_active() {
  local main
  main=$(sed -n 's/^MainPID=//p' "$TEST_SYSTEM_UNITS/$1.service" 2>/dev/null) && [[ -n $main ]] && kill -0 "$main" 2>/dev/null
}
error() { printf 'fake sudo: %s: sudo %s\n' "$1" "${*:2}" >>"$TEST_LOG.errors"; }
if [[ ${1:-} == -n ]]; then
  shift
  case $1 in
    install)
      if [[ ${!#} != "$GHOST_WISPR_SYSTEM_ROOT"/* ]]; then
        error 'a system file installed outside the system root' -n "$@"
        exit 1
      fi
      shift
      exec install "$@"
      ;;
    # The nightly update puts each system file in place durably: mkdir, sync, mv and rm, each on a
    # path in the system root.
    mkdir | sync | mv | rm)
      for argument in "${@:2}"; do
        if [[ $argument != -* && $argument != "$GHOST_WISPR_SYSTEM_ROOT"/* ]]; then
          error "a $1 outside the system root" -n "$@"
          exit 1
        fi
      done
      exec "$@"
      ;;
    udevadm) ;;
    systemctl)
      if [[ ${*:2} == 'restart systemd-journald' ]]; then
        exec "$TEST_FAKE_JOURNALD" "$TEST_STATE/journald" restart
      fi
      ;;
    journalctl)
      if [[ ${*:2} == --flush || ${*:2} == --rotate ]]; then
        exec "$TEST_FAKE_JOURNALD" "$TEST_STATE/journald" "${2#--}"
      fi
      exec "$TEST_FAKE_JOURNALD" "$TEST_STATE/journald" usage "${@:2}"
      ;;
    tailscale)
      shift
      exec tailscale "$@"
      ;;
    *)
      error 'an unexpected call' -n "$@"
      exit 1
      ;;
  esac
  exit 0
fi
case $1 in
  install)
    if [[ " $* " == *' /dev/stdin '* ]]; then
      cat >"$TEST_LOG.installed-$(basename -- "${!#}")"
      # A file of a run's directory under the join directory lands there too, as root's files do.
      if [[ ${!#} == "$GHOST_WISPR_JOIN_DIR"/*/* && -d ${!#%/*} ]]; then
        cp -- "$TEST_LOG.installed-$(basename -- "${!#}")" "${!#}"
      fi
    elif [[ ${2:-} == -d ]]; then
      arguments=()
      while (($# > 1)); do
        shift
        case $1 in
          -o | -g) shift ;;
          *) arguments+=("$1") ;;
        esac
      done
      install "${arguments[@]}"
    else
      error 'a file installed as root' "$@"
    fi
    ;;
  tailscale)
    shift
    exec tailscale "$@"
    ;;
  journalctl)
    if [[ " $* " == *' -u ghost-wispr-serve-'* ]]; then
      cat -- "$TEST_LOG.serve-journal" 2>/dev/null
    elif [[ " $* " =~ \ -u\ (ghost-wispr-provision(-join)?)(\.service)?\  ]]; then
      # A run's unit: the lines in $TEST_LOG.unit-journal-UNIT, the last N of them with -n N.
      journal=$TEST_LOG.unit-journal-${BASH_REMATCH[1]}
      if [[ " $* " =~ \ -n\ ([0-9]+)\  ]]; then
        tail -n "${BASH_REMATCH[1]}" -- "$journal" 2>/dev/null
      else
        cat -- "$journal" 2>/dev/null
      fi
    elif [[ -f ${TEST_JOURNAL:-} ]]; then
      cat -- "$TEST_JOURNAL"
    fi
    ;;
  systemd-run)
    # The options before the program, as systemd-run reads them.
    unit='' limit=infinity directory=/ setenv=()
    arguments=("${@:2}")
    first=0
    while [[ ${arguments[first]:-} == --* ]]; do
      case ${arguments[first]} in
        --unit=*) unit=${arguments[first]#--unit=} ;;
        --property=RuntimeMaxSec=*) limit=${arguments[first]#--property=RuntimeMaxSec=} ;;
        --setenv=*) setenv+=("${arguments[first]#--setenv=}") ;;
        --working-directory=*) directory=${arguments[first]#--working-directory=} ;;
      esac
      first=$((first + 1))
    done
    program=("${arguments[@]:first}")
    if [[ $unit == ghost-wispr-provision ]]; then
      printf '%s\n' "$*" >>"$TEST_LOG.provision-units"
      # With TEST_PROVISION_START_HOLD, the start waits while that file exists, after the run's
      # checks and before systemd takes the unit's name: another run can start and end there.
      if [[ -n ${TEST_PROVISION_START_HOLD:-} ]]; then
        : >"$TEST_LOG.start-held"
        while [[ -f $TEST_PROVISION_START_HOLD ]]; do
          "$TEST_REAL_SLEEP" 0.1
        done
      fi
      # A start held past the test's exit starts nothing.
      [[ ! -e $TEST_STOPPING && -d $TEST_SYSTEM_UNITS ]] || exit 1
      exec system-unit "$unit" "$directory" "${setenv[@]}" -- "${program[@]}"
    fi
    if [[ " $* " == *' --wait '* ]]; then
      # The unit runs apart from provision.sh, in its own session as in its own control group: the
      # end of provision.sh's unit does not stop it. It runs the serve-apply that provision.sh
      # installed, at the path that the unit names, and ends after its RuntimeMaxSec, as systemd
      # stops a unit that runs longer.
      printf '%s\n' "$*" >>"$TEST_LOG.serve-units"
      if [[ ${program[1]:-} == "$GHOST_WISPR_JOIN_DIR"/* && ${program[1]} == */serve-apply ]]; then
        mkdir -p -- "${program[1]%/*}"
        cp -- "$TEST_LOG.installed-serve-apply" "${program[1]}"
      fi
      # shellcheck disable=SC2016 # The unit's shell expands its own arguments.
      exec setsid -w bash -c '
        # The unit notes its session, its PID under setsid, for the test'"'"'s exit to stop; it does
        # not start once the test stops.
        if ! printf "serve %s\n" "$$" >>"$TEST_UNIT_SESSIONS" 2>/dev/null || [[ -e $TEST_STOPPING ]]; then
          exit 1
        fi
        limit=$1
        shift
        status=0
        if [[ $limit == infinity ]]; then
          "$@" >>"$TEST_LOG.serve-journal" 2>&1 || status=$?
        else
          timeout --kill-after=1s "${limit}s" "$@" >>"$TEST_LOG.serve-journal" 2>&1 || status=$?
        fi
        # What the unit left when it ended, before a join'"'"'s files go into the same run'"'"'s directory.
        if [[ -e ${2:-} || -d ${2%/*} ]]; then
          printf "%s\n" "$2" >>"$TEST_LOG.serve-apply-left"
        fi
        : >"$TEST_LOG.serve-unit-done"
        exit "$status"' sh "$limit" "${program[@]}"
    fi
    # The join: its command and its whole line, and each argument on a line of its own, from which
    # run_join reads the unit's RuntimeMaxSec and ExecStopPost. It does not start while a join
    # registered as active runs, nor with TEST_JOIN_START_EXIT, as systemd-run fails when it cannot.
    if [[ $unit == ghost-wispr-provision-join ]] && unit_is_active "$unit"; then
      printf 'Failed to start transient service unit: Unit %s.service was already loaded or has a fragment file.\n' "$unit" >&2
      exit 1
    fi
    if [[ ${TEST_JOIN_START_EXIT:-0} != 0 ]]; then
      printf 'Failed to start transient service unit: Unit %s.service was already loaded or has a fragment file.\n' "$unit" >&2
      exit "$TEST_JOIN_START_EXIT"
    fi
    printf '%s' "${!#}" >"$TEST_LOG.join"
    printf '%s\n' "$*" >"$TEST_LOG.systemd-run"
    printf '%s\n' "${@:2}" >"$TEST_LOG.systemd-run-args"
    ;;
  rm)
    # The run's own files under the join directory, which provision.sh removes as root.
    [[ ${!#} == "$GHOST_WISPR_JOIN_DIR"/* ]] || { error 'a removal outside the join directory' "$@"; exit 1; }
    exec rm "${@:2}"
    ;;
  udevadm) error 'a udev call' "$@" ;;
  systemctl)
    if [[ $* == *systemd-logind* || $* == *' --user '* ]]; then
      error 'a system file reload or a user call through sudo' "$@"
    fi
    # reset-failed is the system manager's: the fake systemctl holds the run's units.
    if [[ ${2:-} == reset-failed ]]; then
      exec systemctl "${@:2}"
    fi
    ;;
esac
EOF

# session-signal SIGNAL SID sends SIGNAL to every process of the session SID, the fake unit's
# control group, and fails when the session has none. A process group would not do: timeout, which
# runs each tailscale call, moves itself and its command to a group of their own, which only a
# control group or a session still holds.
cat >"$bin/session-signal" <<'EOF'
#!/usr/bin/env bash
found=1
while read -r pid sid; do
  if [[ $sid == "$2" ]]; then
    found=0
    kill -s "$1" "$pid" 2>/dev/null
  fi
done < <(ps -eo pid=,sid=)
exit "$found"
EOF

# system-unit NAME DIRECTORY [NAME=VALUE...] -- PROGRAM... is the transient system unit NAME as
# systemd-run --pipe --wait starts it, its control group a session of its own: while a unit of that
# name is active it refuses, with systemd-run's line; otherwise it runs PROGRAM in DIRECTORY, with
# standard input and output passed through, in systemd's clean environment of HOME, USER, LOGNAME,
# an INVOCATION_ID, the NAME=VALUE settings and the test's own TEST_ variables, which the fakes it
# runs read. It notes the unit as active with its start time and main PID in
# $TEST_SYSTEM_UNITS/NAME.service. Once the main process ends, by any cause, it ends each process
# left in the session, as KillMode=control-group does (SIGTERM, then SIGKILL 10 s later), and exits
# as systemd-run --wait does: with the main process's exit status, 0 when a signal that systemd
# counts as a clean end (SIGHUP, SIGINT, SIGTERM, SIGPIPE) ended it, and 255 when another signal did,
# as systemd 255 on a dev box answered. perl waits for the main process, as bash's wait could not
# tell an exit 143 from an end by SIGTERM.
cat >"$bin/system-unit" <<'EOF'
#!/usr/bin/env bash
set -u
name=$1 directory=$2
shift 2
settings=()
while [[ $1 != -- ]]; do
  settings+=("$1")
  shift
done
shift
[[ ! -e $TEST_STOPPING && -d $TEST_SYSTEM_UNITS ]] || exit 1
unit_file=$TEST_SYSTEM_UNITS/$name.service
main=$(sed -n 's/^MainPID=//p' "$unit_file" 2>/dev/null) || main=
# A unit of the name that is active, or failed and kept, as systemd keeps a failed unit that has no
# --collect, takes the name: the start fails, as systemd's does.
if { [[ -n $main ]] && kill -0 "$main" 2>/dev/null; } || grep -qx 'ActiveState=failed' "$unit_file" 2>/dev/null; then
  printf 'Failed to start transient service unit: Unit %s.service was already loaded or has a fragment file.\n' "$name" >&2
  exit 1
fi
kept=()
while IFS= read -r variable; do
  kept+=("$variable=${!variable}")
done < <(compgen -e TEST_)
exec 3<&0
main_file=$(mktemp)
UNIT_MAIN_FILE=$main_file UNIT_DIRECTORY=$directory perl -e '
  use POSIX ();
  my $pid = fork() // die "system-unit: fork: $!\n";
  if ($pid == 0) {
    POSIX::setsid();
    chdir $ENV{UNIT_DIRECTORY} or exit 200;
    exec { $ARGV[0] } @ARGV;
    exit 127;
  }
  open(my $file, ">", $ENV{UNIT_MAIN_FILE}) or die "system-unit: $!\n";
  print $file "$pid\n";
  close $file;
  waitpid($pid, 0);
  my $status = $?;
  if ($status & 127) {
    my $signal = $status & 127;
    exit(($signal == 1 || $signal == 2 || $signal == 13 || $signal == 15) ? 0 : 255);
  }
  exit($status >> 8);' env -i HOME="$HOME" USER=ghost-wispr LOGNAME=ghost-wispr \
  INVOCATION_ID=test-provision-invocation "${kept[@]}" "${settings[@]}" "$@" <&3 3<&- &
waiter=$!
exec 3<&-
main=
# perl writes the main PID once it has forked; on a loaded dev box a fork can take seconds, so this
# waits up to 30 s for it.
for _ in {1..600}; do
  main=$(cat -- "$main_file" 2>/dev/null) && [[ -n $main ]] && break
  "$TEST_REAL_SLEEP" 0.05
done
/bin/rm -f -- "$main_file"
printf 'ActiveState=active\nActiveEnterTimestamp=%s\nMainPID=%s\n' \
  "$("$TEST_REAL_DATE" -u '+%a %Y-%m-%d %H:%M:%S UTC')" "$main" >"$unit_file"
# The unit's session, for the test's exit to stop. A unit that starts while the test stops, whose
# session that stop may not have read, ends at once.
if ! printf '%s %s\n' "$name" "$main" >>"$TEST_UNIT_SESSIONS" 2>/dev/null || [[ -e $TEST_STOPPING ]]; then
  "${0%/*}/session-signal" KILL "$main" || true
fi
status=0
wait "$waiter" || status=$?
"${0%/*}/session-signal" TERM "$main"
for _ in {1..100}; do
  "${0%/*}/session-signal" 0 "$main" || break
  "$TEST_REAL_SLEEP" 0.1
done
"${0%/*}/session-signal" KILL "$main"
/bin/rm -f -- "$unit_file"
exit "$status"
EOF

# The fake systemctl is ghost-wispr's user manager, and the system manager's view of the transient
# units in $TEST_SYSTEM_UNITS. It logs each call. A user call whose XDG_RUNTIME_DIR is not the
# user's runtime directory, and any other system call, is an error the test reports.
# - show UNIT, without --user, prints UNIT's ActiveState, ActiveEnterTimestamp and MainPID: those
#   that system-unit noted while its main process lives, else inactive, no time and 0.
# - stop UNIT..., without --user, sends SIGTERM to each active UNIT's session, as
#   KillMode=control-group does, and SIGKILL 10 s later, and returns once each has ended; kill
#   --signal=SIGNAL UNIT sends SIGNAL to the session.
# - daemon-reload moves the file TEST_MANAGER_ENV_PENDING names, when it exists, over
#   TEST_MANAGER_ENV: an environment.d line written since the last reload counts from the next. It
#   loads ghost-wispr-update.service as its file is then, $TEST_LOG.loaded-update-unit. With
#   TEST_TIMER_AT_RELOAD=1 and TEST_REAL_UPDATE=1, the first reload that loads that unit also starts
#   its ExecStart in the background, as the timer's run that the reload of a changed timer starts at
#   once (systemd#16732): it returns once that run's first curl call holds it (curl's
#   $TEST_LOG.reload-timer-hold), so the run began before the reload returned.
# - show-environment prints the manager's environment: the file TEST_MANAGER_ENV names when it
#   exists, else the few variables a manager has; it exits TEST_MANAGER_ENV_EXIT (0 by default).
#   With TEST_MANAGER_ENV_HANG, it never ends.
# - show -p LoadState -p DropInPaths UNIT prints the unit's load state from $TEST_UNITS/load-UNIT
#   (loaded when absent) and its drop-ins from $TEST_UNITS/dropins-UNIT; show -p DropInPaths
#   --value prints none, and show -p MainPID --value prints 0, a recorder with no image to read.
# - enable fails, as systemctl does, for a unit with no file in TEST_UNIT_DIR.
# - start ghost-wispr-update.service is the nightly update. It writes to $TEST_LOG.start the
#   SHA-256 of each file the update runs on, or "missing". With TEST_UPDATE_EXIT it fails as a
#   failed oneshot unit does; otherwise it installs what the update installs and provision.sh then
#   uses: the binary and ghost-wispr.service. With TEST_REAL_UPDATE=1 it runs the ExecStart of the
#   update unit it loaded instead, the real launcher and update.sh in the deploy directory, into
#   the journal $TEST_JOURNAL, and fails as systemd does when that program fails or is no program.
#   With TEST_BUSY_AFTER_UPDATE, the recorder's status becomes that text once the update ended. While
#   the run that a reload started (TEST_TIMER_AT_RELOAD) still goes on, the start starts nothing: as
#   systemd joins a start job to the one under way, it lets that run go on, and exits as that run
#   ended ($TEST_LOG.reload-timer-joined records the join).
# - restart ghost-wispr.service starts the recorder, with TEST_REAL_UPDATE=1: it answers the commit
#   that the installed binary's "# answers commit" line names, and is-active says it runs. show -p
#   ExecMainStartTimestamp --timestamp=us+utc --value prints the real time of that start, as systemd
#   prints it, or nothing while no recorder runs.
# - --machine=ghost-wispr@ is-active ghost-wispr.service is how root, in the unit of provision.sh's
#   Serve apply, asks ghost-wispr's manager whether the recorder runs: it prints active (exit 0)
#   while the recorder runs, else inactive (exit 3). TEST_SERVICE_STATE is the line it prints
#   instead (exit 3); then, with TEST_SERVICE_STATE_HANG, it never ends, as a manager that does not
#   answer; and with TEST_SERVICE_STATE_EXIT it exits that code, with no line of its own.
cat >"$bin/systemctl" <<'EOF'
#!/usr/bin/env bash
# The system manager's calls, which read and stop the run's own units, go to $TEST_LOG.system-calls:
# $TEST_LOG holds what the run does on the Pi.
if [[ ${1:-} == --user ]]; then
  printf 'systemctl %s\n' "$*" >>"$TEST_LOG"
else
  printf 'systemctl %s\n' "$*" >>"$TEST_LOG.system-calls"
fi
error() { printf 'fake systemctl: %s: systemctl %s\n' "$1" "${*:2}" >>"$TEST_LOG.errors"; }
# journald's MainPID, which any user may read, is the fake journald's.
if [[ $* == 'show systemd-journald -p MainPID --value' ]]; then
  exec "$TEST_FAKE_JOURNALD" "$TEST_STATE/journald" pid
fi
if [[ ${1:-} != --user ]]; then
  # The fakes' own directory, which the test's own calls do not have on their PATH.
  session_signal=${0%/*}/session-signal
  main_of() { sed -n 's/^MainPID=//p' "$TEST_SYSTEM_UNITS/${1%.service}.service" 2>/dev/null; }
  alive() { [[ -n $1 ]] && kill -0 "$1" 2>/dev/null; }
  case ${1:-} in
    show)
      unit=${!#}
      main=$(main_of "$unit")
      if alive "$main" || grep -qx 'ActiveState=failed' "$TEST_SYSTEM_UNITS/${unit%.service}.service" 2>/dev/null; then
        shown=$(cat -- "$TEST_SYSTEM_UNITS/${unit%.service}.service")
      else
        shown=$(printf 'ActiveState=inactive\nActiveEnterTimestamp=\nMainPID=0\n')
      fi
      # show -p PROPERTY --value prints that property's value alone, as systemctl does.
      if [[ " $* " == *' --value '* && ${2:-} == -p ]]; then
        sed -n "s/^$3=//p" <<<"$shown"
      else
        printf '%s\n' "$shown"
      fi
      ;;
    reset-failed)
      for unit in "${@:2}"; do
        if grep -qx 'ActiveState=failed' "$TEST_SYSTEM_UNITS/${unit%.service}.service" 2>/dev/null; then
          /bin/rm -f -- "$TEST_SYSTEM_UNITS/${unit%.service}.service"
        fi
      done
      ;;
    stop)
      for unit in "${@:2}"; do
        main=$(main_of "$unit")
        alive "$main" || continue
        "$session_signal" TERM "$main"
        for _ in {1..100}; do
          "$session_signal" 0 "$main" || break
          "$TEST_REAL_SLEEP" 0.1
        done
        "$session_signal" KILL "$main"
        for _ in {1..300}; do
          alive "$main" || continue 2
          "$TEST_REAL_SLEEP" 0.1
        done
        error "the main process $main of $unit outlived its SIGKILL by 30 s" "$@"
        exit 1
      done
      ;;
    kill)
      [[ ${2:-} == --signal=* ]] || { error 'an unexpected call' "$@"; exit 1; }
      main=$(main_of "${!#}")
      alive "$main" && "$session_signal" "${2#--signal=}" "$main"
      ;;
    *)
      error 'an unexpected system call' "$@"
      exit 1
      ;;
  esac
  exit 0
fi
if [[ ${2:-} == --machine=ghost-wispr@ ]]; then
  [[ ${*:3} == 'is-active ghost-wispr.service' ]] || { error 'an unexpected call' "$@"; exit 1; }
  [[ -z ${TEST_SERVICE_STATE:-} ]] || printf '%s\n' "$TEST_SERVICE_STATE"
  [[ -z ${TEST_SERVICE_STATE_HANG:-} ]] || exec "$TEST_REAL_SLEEP" 600
  if [[ ${TEST_SERVICE_STATE_EXIT:-0} != 0 ]]; then
    [[ -n ${TEST_SERVICE_STATE:-} ]] || printf 'Failed to connect to bus: Connection refused\n' >&2
    exit "$TEST_SERVICE_STATE_EXIT"
  fi
  [[ -z ${TEST_SERVICE_STATE:-} ]] || exit 3
  if [[ -f $TEST_STATE/active ]]; then
    printf 'active\n'
    exit 0
  fi
  printf 'inactive\n'
  exit 3
fi
[[ ${XDG_RUNTIME_DIR:-} == "$TEST_RUNTIME_DIR" ]] || error "XDG_RUNTIME_DIR is ${XDG_RUNTIME_DIR:-unset}" "$@"
shift
sum_or_missing() {
  if [[ -f $1 ]]; then
    sha256sum <"$1" | cut -d' ' -f1
  else
    printf 'missing\n'
  fi
}
case "$*" in
  daemon-reload)
    # What the manager loads at this reload: the timer's SHA-256, in the order of the run's events.
    printf 'reload timer=%s\n' "$(sum_or_missing "$TEST_UNIT_DIR/ghost-wispr-update.timer")" >>"$TEST_LOG.events"
    if [[ -f $TEST_UNIT_DIR/ghost-wispr-update.service ]]; then
      cp -- "$TEST_UNIT_DIR/ghost-wispr-update.service" "$TEST_LOG.loaded-update-unit"
    else
      /bin/rm -f -- "$TEST_LOG.loaded-update-unit"
    fi
    if [[ -f ${TEST_MANAGER_ENV_PENDING:-} ]]; then
      /bin/mv -f -- "$TEST_MANAGER_ENV_PENDING" "$TEST_MANAGER_ENV"
    fi
    if [[ ${TEST_TIMER_AT_RELOAD:-} == 1 && ${TEST_REAL_UPDATE:-} == 1 && -f $TEST_LOG.loaded-update-unit \
      && ! -e $TEST_LOG.reload-timer-started ]]; then
      program=$(sed -n 's/^ExecStart=//p' "$TEST_LOG.loaded-update-unit")
      program=${program/#\/opt\/ghost-wispr\//$TEST_DEPLOY/}
      : >"$TEST_LOG.reload-timer-started"
      : >"$TEST_LOG.reload-timer-hold"
      (
        timer_status=0
        INVOCATION_ID=test-timer-at-reload "$program" >>"$TEST_JOURNAL" 2>&1 || timer_status=$?
        printf '%s\n' "$timer_status" >"$TEST_LOG.reload-timer-status"
      ) </dev/null >/dev/null 2>&1 &
      for _ in {1..600}; do
        [[ ! -e $TEST_LOG.reload-timer-held && ! -e $TEST_LOG.reload-timer-status ]] || break
        "$TEST_REAL_SLEEP" 0.05
      done
    fi
    ;;
  'is-active --quiet ghost-wispr.service') [[ -f $TEST_STATE/active ]] ;;
  'show -p MainPID --value ghost-wispr.service') printf '0\n' ;;
  'show -p ExecMainStartTimestamp --timestamp=us+utc --value ghost-wispr.service')
    if [[ -f $TEST_STATE/active ]]; then
      cat -- "$TEST_STATE/main-start"
    else
      printf '\n'
    fi
    ;;
  'show -p DropInPaths --value '*) printf '\n' ;;
  show-environment)
    [[ -z ${TEST_MANAGER_ENV_HANG:-} ]] || exec hang show-environment
    if [[ -f ${TEST_MANAGER_ENV:-} ]]; then
      cat -- "$TEST_MANAGER_ENV"
    else
      printf '%s\n' HOME=/home/ghost-wispr LANG=C.UTF-8 PATH=/usr/local/bin:/usr/bin:/bin
    fi
    exit "${TEST_MANAGER_ENV_EXIT:-0}"
    ;;
  'show -p LoadState -p DropInPaths '*)
    unit=${!#} units=${TEST_UNITS:-/nonexistent}
    printf 'LoadState=%s\nDropInPaths=%s\n' "$(cat -- "$units/load-$unit" 2>/dev/null || echo loaded)" \
      "$(cat -- "$units/dropins-$unit" 2>/dev/null || true)"
    ;;
  'enable --now ghost-wispr-update.timer' | 'enable ghost-wispr.service')
    if [[ ! -f $TEST_UNIT_DIR/${!#} ]]; then
      printf 'Failed to enable unit: Unit file %s does not exist.\n' "${!#}" >&2
      exit 1
    fi
    ;;
  'start ghost-wispr-update.service')
    if [[ ${TEST_REAL_UPDATE:-} == 1 ]]; then
      [[ -f $TEST_LOG.loaded-update-unit ]] || { printf 'Unit ghost-wispr-update.service not found.\n' >&2; exit 5; }
      program=$(sed -n 's/^ExecStart=//p' "$TEST_LOG.loaded-update-unit")
      program=${program/#\/opt\/ghost-wispr\//$TEST_DEPLOY/}
      if [[ -z $program || ! -x $program ]]; then
        printf 'ghost-wispr-update.service: Failed at step EXEC spawning %s: No such file or directory (status=203/EXEC)\n' "$program" >>"$TEST_JOURNAL"
        printf 'Job for ghost-wispr-update.service failed because the control process exited with error code.\n' >&2
        exit 1
      fi
      if [[ -e $TEST_LOG.reload-timer-started && ! -e $TEST_LOG.reload-timer-joined ]]; then
        : >"$TEST_LOG.reload-timer-joined"
        /bin/rm -f -- "$TEST_LOG.reload-timer-hold"
        for _ in {1..1200}; do
          [[ ! -e $TEST_LOG.reload-timer-status ]] || break
          "$TEST_REAL_SLEEP" 0.05
        done
        if [[ $(cat -- "$TEST_LOG.reload-timer-status" 2>/dev/null) != 0 ]]; then
          printf 'Job for ghost-wispr-update.service failed because the control process exited with error code.\n' >&2
          exit 1
        fi
        cp -- "$TEST_SERVE_STATE" "$TEST_LOG.explicit-serve"
        exit 0
      fi
      # These deterministic races happen after provision.sh opened its private start window.
      if [[ ${TEST_KILL_PROVISION_DURING_UPDATE:-} == 1 ]]; then
        read -r caller _ <"$XDG_RUNTIME_DIR/ghost-wispr-provision-update"
        kill -KILL "$caller"
        exit 1
      fi
      if [[ ${TEST_TIMER_BEFORE_UPDATE:-} == 1 && ! -e $TEST_LOG.timer-completed ]]; then
        timer_status=0
        INVOCATION_ID=test-timer-before-explicit "$program" >>"$TEST_JOURNAL" 2>&1 || timer_status=$?
        ((timer_status == 0)) || exit 1
        cp -- "$TEST_SERVE_STATE" "$TEST_LOG.timer-serve"
        cp -- "$TEST_DEPLOY/read-only-endpoint.json" "$TEST_LOG.timer-record"
        : >"$TEST_LOG.timer-completed"
      fi
      status=0
      INVOCATION_ID=test-invocation-real "$program" >>"$TEST_JOURNAL" 2>&1 || status=$?
      if ((status != 0)); then
        printf 'Job for ghost-wispr-update.service failed because the control process exited with error code.\n' >&2
        exit 1
      fi
      cp -- "$TEST_SERVE_STATE" "$TEST_LOG.explicit-serve"
      if [[ -n ${TEST_BUSY_AFTER_UPDATE:-} ]]; then
        printf '%s\n' "$TEST_BUSY_AFTER_UPDATE" >"$TEST_STATE/status.json"
      fi
      exit 0
    fi
    {
      for name in update.sh pi-lib.sh pi.env ghost-wispr-update-launcher.sh google-credentials.json certificate_config.json; do
        printf '%s %s\n' "$(sum_or_missing "$TEST_DEPLOY/$name")" "$name"
      done
      for name in ghost-wispr-update.service ghost-wispr-update.timer; do
        printf '%s %s\n' "$(sum_or_missing "$TEST_UNIT_DIR/$name")" "$name"
      done
    } >"$TEST_LOG.start"
    if [[ ${TEST_UPDATE_EXIT:-0} != 0 ]]; then
      printf 'Job for ghost-wispr-update.service failed because the control process exited with error code.\n' >&2
      exit 1
    fi
    install -m 0755 -- "$TEST_BINARY" "$TEST_DEPLOY/ghost-wispr"
    install -m 0644 -- "$TEST_RECORDER_UNIT" "$TEST_UNIT_DIR/ghost-wispr.service"
    ;;
  'restart ghost-wispr.service')
    if [[ ${TEST_REAL_UPDATE:-} == 1 ]]; then
      /bin/rm -f -- "$TEST_STATE/active"
      commit=$(sed -n 's/^# answers commit //p' "$TEST_DEPLOY/ghost-wispr" 2>/dev/null) || commit=''
      [[ -n $commit ]] || { printf 'ghost-wispr.service: status=203/EXEC\n' >&2; exit 1; }
      printf '%s\n' "$commit" >"$TEST_STATE/running-commit"
      "$TEST_REAL_DATE" -u '+%a %Y-%m-%d %H:%M:%S.%6N UTC' >"$TEST_STATE/main-start"
      : >"$TEST_STATE/active"
    fi
    ;;
  *)
    error 'an unexpected call' --user "$@"
    exit 1
    ;;
esac
EOF

# tailscale logs each call and keeps the accept-routes setting, RouteAll, in $TEST_ROUTE_ALL (false
# when that file is absent), and the Serve setting, tailscale's ipn.ServeConfig, in
# $TEST_SERVE_STATE:
# - `up` exits TEST_UP_EXIT (0 by default), and on 0 sets RouteAll as its --accept-routes flag says.
#   Without the flag, while RouteAll is true, it refuses as up.go's check of settings left out does
#   (Tailscale v1.104.1, cmd/tailscale/cli/up.go:1013-1105) and exits 1. It keeps its exit code in
#   $TEST_LOG.up-exit. While the file TEST_UP_HOLD names exists, it waits first, as a
#   re-authentication that takes its time;
# - `set --accept-routes` exits TEST_SET_EXIT (0 by default), and on 0 sets RouteAll true;
#   `set --accept-routes=false` sets it false;
# - `status --self --json` prints the node's own reading, TEST_SELF_STATUS when it is set, or fails
#   with TEST_SELF_STATUS_EXIT; from its TEST_SELF_STATUS_HANG_FROM-th call on, it hangs (hang self);
# - `status --json` prints the status fixture $TEST_STATUS, or fails with TEST_STATUS_EXIT;
# - `serve --bg --https PORT TARGET` exits TEST_SERVE_EXIT (0 by default), or 1 for each of its
#   first TEST_SERVE_FAIL_TIMES calls, or never ends in each of its first TEST_SERVE_HANG_TIMES
#   calls, and on 0 serves TARGET at the mount / of the HTTPS port PORT
#   of the name TEST_SERVE_HOST, and keeps each other mount of that port, as tailscale's
#   SetWebHandler does (ipn/serve.go, v1.104); `serve --https=PORT off` serves nothing there;
#   `serve --https=PORT --set-path=MOUNT off` removes that mount, and the port with its last one;
#   `serve reset` clears the whole setting, every name's entries, a TCP forward and Funnel too
#   (tailscale's `serve reset`, an empty ipn.ServeConfig), and with TEST_KILL_AFTER_RESET it then
#   kills the run, the main process of its unit ghost-wispr-provision, by its exact PID, as GPT-6.1
#   Sol's review of #203 did; `serve status --json` prints the setting, or fails with
#   TEST_SERVE_STATUS_EXIT;
# - `debug prefs` prints RouteAll.
# With TEST_TAILSCALE_STDERR set, each call first prints that text on stderr. With
# TEST_SERVE_NEEDS_LOGIN=1, `serve --bg` finds the node logged out: it prints the login URL
# TEST_SERVE_LOGIN_URL as Tailscale v1.104.1 does (cmd/tailscale/cli/serve_legacy.go:206-216, with
# isRunningOrStarting of status.go:262-285: "Logged out." and "Log in at: URL", on stderr) and exits 1.
cat >"$bin/tailscale" <<'EOF'
#!/usr/bin/env bash
printf 'tailscale %s\n' "$*" >>"$TEST_LOG"
[[ -z ${TEST_TAILSCALE_STDERR:-} ]] || printf '%s\n' "$TEST_TAILSCALE_STDERR" >&2
unexpected() {
  printf 'fake tailscale: unexpected call: tailscale %s\n' "$*" >&2
  exit 2
}
# update.sh uses the equals form. provision.sh's Serve apply uses the separate argument form.
if [[ ${2:-} == --bg && ${3:-} == --https=* ]]; then
  set -- serve --bg --https "${3#--https=}" "$4"
fi
route_all=$(cat -- "$TEST_ROUTE_ALL" 2>/dev/null) || route_all=false
case $1 in
  up)
    while [[ -n ${TEST_UP_HOLD:-} && -f $TEST_UP_HOLD ]]; do
      "$TEST_REAL_SLEEP" 0.1
    done
    code=${TEST_UP_EXIT:-0} flag=
    for argument in "${@:2}"; do
      case $argument in
        --accept-routes | --accept-routes=true) flag=true ;;
        --accept-routes=false) flag=false ;;
      esac
    done
    if [[ $code == 0 && -z $flag && $route_all == true ]]; then
      printf "Error: changing settings via 'tailscale up' requires mentioning all\n" >&2
      code=1
    elif [[ $code == 0 && -n $flag ]]; then
      printf '%s\n' "$flag" >"$TEST_ROUTE_ALL"
    fi
    printf '%s\n' "$code" >"$TEST_LOG.up-exit"
    exit "$code"
    ;;
  set)
    case ${*:2} in
      --accept-routes | --accept-routes=true)
        [[ ${TEST_SET_EXIT:-0} != 0 ]] || printf 'true\n' >"$TEST_ROUTE_ALL"
        exit "${TEST_SET_EXIT:-0}"
        ;;
      --accept-routes=false) printf 'false\n' >"$TEST_ROUTE_ALL" ;;
      *) unexpected "$@" ;;
    esac
    ;;
  status)
    case ${*:2} in
      '--self --json')
        if [[ -n ${TEST_SELF_STATUS_HANG_FROM:-} ]]; then
          calls=$(($(cat -- "$TEST_LOG.self-calls" 2>/dev/null || echo 0) + 1))
          printf '%s\n' "$calls" >"$TEST_LOG.self-calls"
          if ((calls >= TEST_SELF_STATUS_HANG_FROM)); then
            exec hang self
          fi
        fi
        if [[ ${TEST_SELF_STATUS_EXIT:-0} != 0 ]]; then
          printf 'failed to connect to the local Tailscale daemon\n' >&2
          exit "$TEST_SELF_STATUS_EXIT"
        fi
        if [[ -n ${TEST_SELF_STATUS:-} ]]; then
          printf '%s\n' "$TEST_SELF_STATUS"
        else
          printf '{"Self":{"Tags":null,"DNSName":"ghost-wispr.example-tailnet.ts.net.","TailscaleIPs":["100.64.0.2","fd7a:115c:a1e0::2"]}}\n'
        fi
        ;;
      --json)
        if [[ ${TEST_STATUS_EXIT:-0} != 0 ]]; then
          printf 'failed to connect to the local Tailscale daemon\n' >&2
          exit "$TEST_STATUS_EXIT"
        fi
        cat -- "$TEST_STATUS"
        ;;
      *) unexpected "$@" ;;
    esac
    ;;
  serve)
    state=$TEST_SERVE_STATE
    [[ -f $state ]] || printf '{}\n' >"$state"
    case ${*:2} in
      'status --json')
        if [[ ${TEST_SERVE_STATUS_EXIT:-0} != 0 ]]; then
          printf 'failed to connect to the local Tailscale daemon\n' >&2
          exit "$TEST_SERVE_STATUS_EXIT"
        fi
        cat -- "$state"
        ;;
      reset)
        # Whether provisioning's update start window was still open when its Serve apply began.
        if [[ -e $TEST_RUNTIME_DIR/ghost-wispr-provision-update ]]; then echo open; else echo closed; fi \
          >>"$TEST_LOG.window-at-apply"
        printf '{}\n' >"$state"
        if [[ -n ${TEST_KILL_AFTER_RESET:-} ]]; then
          kill -KILL "$(sed -n 's/^MainPID=//p' "$TEST_SYSTEM_UNITS/ghost-wispr-provision.service")"
        fi
        ;;
      '--bg --https '*)
        (($# == 5)) || unexpected "$@"
        if [[ ${TEST_SERVE_NEEDS_LOGIN:-} == 1 ]]; then
          printf 'Logged out.\nLog in at: %s\n' "$TEST_SERVE_LOGIN_URL" >&2
          exit 1
        fi
        code=${TEST_SERVE_EXIT:-0}
        if ((${TEST_SERVE_HANG_TIMES:-0} > 0)); then
          hung=$(cat -- "$TEST_LOG.serve-hung" 2>/dev/null) || hung=0
          if ((hung < TEST_SERVE_HANG_TIMES)); then
            printf '%s\n' "$((hung + 1))" >"$TEST_LOG.serve-hung"
            exec "$TEST_REAL_SLEEP" 600
          fi
        fi
        if ((${TEST_SERVE_FAIL_TIMES:-0} > 0)); then
          failed=$(cat -- "$TEST_LOG.serve-failed" 2>/dev/null) || failed=0
          if ((failed < TEST_SERVE_FAIL_TIMES)); then
            printf '%s\n' "$((failed + 1))" >"$TEST_LOG.serve-failed"
            code=1
          fi
        fi
        if [[ $code == 0 ]]; then
          jq --arg port "$4" --arg target "$5" --arg host "$TEST_SERVE_HOST" \
            '.TCP[$port] = {HTTPS: true} | .Web["\($host):\($port)"].Handlers["/"] = {Proxy: $target}' \
            "$state" >"$state.new" && /bin/mv -f -- "$state.new" "$state"
        fi
        exit "$code"
        ;;
      --https=[0-9]*' --set-path='*' off')
        (($# == 4)) || unexpected "$@"
        port=${2#--https=} mount=${3#--set-path=}
        jq --arg port "$port" --arg mount "$mount" '
          reduce ((.Web // {}) | keys[] | select(endswith(":" + $port))) as $key (.;
            del(.Web[$key].Handlers[$mount])
            | if (.Web[$key].Handlers | length) == 0 then del(.Web[$key]) | del(.TCP[$port]) else . end)' \
          "$state" >"$state.new" && /bin/mv -f -- "$state.new" "$state"
        ;;
      --https=[0-9]*' off')
        (($# == 3)) || unexpected "$@"
        port=${2#--https=}
        jq --arg port "$port" \
          'del(.TCP[$port]) | .Web = ((.Web // {}) | with_entries(select(.key | endswith(":" + $port) | not)))' \
          "$state" >"$state.new" && /bin/mv -f -- "$state.new" "$state"
        ;;
      *) unexpected "$@" ;;
    esac
    ;;
  debug)
    [[ $* == 'debug prefs' ]] || unexpected "$@"
    printf '{"RouteAll":%s}\n' "$route_all"
    ;;
  *) unexpected "$@" ;;
esac
EOF

# ip prints the case's networks, the fixture $TEST_NETWORKS, as `ip -4 -o addr` does, or fails with
# TEST_IP_EXIT.
cat >"$bin/ip" <<'EOF'
#!/usr/bin/env bash
[[ $* == '-4 -o addr' ]] || { printf 'fake ip: unexpected call: ip %s\n' "$*" >&2; exit 2; }
if [[ ${TEST_IP_EXIT:-0} != 0 ]]; then
  printf 'Cannot open netlink socket: Permission denied\n' >&2
  exit "$TEST_IP_EXIT"
fi
cat -- "$TEST_NETWORKS"
EOF

# The recorder's /api/status: provision.sh's Serve apply reads it, as the nightly update does. While
# the recorder runs ($TEST_STATE/active), it answers $TEST_STATE/status.json when that file exists,
# else a free recorder's status, or curl fails with TEST_STATUS_CURL_EXIT, as for a recorder that
# does not answer in time (28); while none runs, curl cannot connect (7). provision.sh reads nothing
# else over HTTP. update.sh and the launcher do, so another call means provision.sh ran one of them
# itself, not through systemd: an error the test reports. With TEST_REAL_UPDATE=1, the nightly
# update runs through the fake systemctl, and curl answers it: the release API with
# $TEST_RELEASES/latest.json, each asset URL with its file under $TEST_RELEASES, and the recorder's
# /api/version (the commit it runs) while it runs. The read-only listener on 8090 answers the same
# commit with its marker and refuses the update's no-op PATCH probe. Through Serve, the fake also
# checks the 8443 proxy and --resolve. These are supplemental integration answers; update_test.sh
# checks the boundary failures, certificate arguments and every publish state. The first call of
# the timer's run that a reload started (TEST_TIMER_AT_RELOAD) waits while $TEST_LOG.reload-timer-hold
# exists, 30 s at most, so that run is still under way when provision.sh starts the update unit.
cat >"$bin/curl" <<'EOF'
#!/usr/bin/env bash
printf 'curl %s\n' "$*" >>"$TEST_LOG"
if [[ ${INVOCATION_ID:-} == test-timer-at-reload && -e $TEST_LOG.reload-timer-hold ]]; then
  : >"$TEST_LOG.reload-timer-held"
  for _ in {1..600}; do
    [[ -e $TEST_LOG.reload-timer-hold ]] || break
    "$TEST_REAL_SLEEP" 0.05
  done
fi
arguments="$*"
output='' url='' headers_file='' write_out='' method=GET data='' content_type='' resolve=''
while (($#)); do
  case $1 in
    --output) output=$2; shift ;;
    --dump-header) headers_file=$2; shift ;;
    --write-out) write_out=$2; shift ;;
    --request) method=$2; shift ;;
    --data) data=$2; shift ;;
    --header) content_type=$2; shift ;;
    --resolve) resolve=$2; shift ;;
    --connect-timeout | --max-time) shift ;;
    -*) ;;
    *) url=$1 ;;
  esac
  shift
done
if [[ $url == "${GHOST_WISPR_STATUS_URL:-}" ]]; then
  [[ -f $TEST_STATE/active ]] || exit 7
  [[ ${TEST_STATUS_CURL_EXIT:-0} == 0 ]] || exit "$TEST_STATUS_CURL_EXIT"
  if [[ -f $TEST_STATE/status.json ]]; then
    cat -- "$TEST_STATE/status.json"
  else
    printf '{"active_session_id":"","paused":false,"capture_state":"idle"}\n'
  fi
  exit 0
fi
if [[ ${TEST_REAL_UPDATE:-} != 1 ]]; then
  printf 'fake curl: a call, so provision.sh ran update.sh or the launcher itself: curl %s\n' "$arguments" >>"$TEST_LOG.errors"
  exit 7
fi
if [[ $url == http://127.0.0.1:8090/* || $url == "https://$TEST_SERVE_HOST:8443/"* ]]; then
  [[ -f $TEST_STATE/active ]] || exit 7
  if [[ $url == https://* ]]; then
    [[ $resolve == "$TEST_SERVE_HOST:8443:100.64.0.2" ]] || exit 6
    jq -e --arg hp "$TEST_SERVE_HOST:8443" \
      '.TCP["8443"] == {HTTPS: true} and .Web[$hp] == {Handlers: {"/": {Proxy: "http://127.0.0.1:8090"}}}' \
      "$TEST_SERVE_STATE" >/dev/null || exit 7
  fi
  path=/${url#*://*/}
  code=200
  case "$method $path" in
    'GET /api/version') body=$(printf '{"commit":"%s"}' "$(<"$TEST_STATE/running-commit")") ;;
    'GET /api/sessions') body='[]' ;;
    'PATCH /api/sessions/ghost-wispr-update-write-probe')
      [[ $data == '{}' && $content_type == 'Content-Type: application/json' ]] || exit 2
      code=405 body='{"error":"the read-only endpoint serves recording reads only"}'
      ;;
    *) exit 2 ;;
  esac
  [[ -n $output && -n $headers_file && $write_out == '%{http_code}' ]] || exit 2
  printf 'HTTP/1.1 %s\r\nX-Ghost-Wispr-Listener: read-only\r\n\r\n' "$code" >"$headers_file"
  printf '%s\n' "$body" >"$output"
  printf '%s' "$code"
  exit 0
fi
case $url in
  "$GHOST_WISPR_VERSION_URL")
    [[ -f $TEST_STATE/active ]] || exit 7
    printf '{"commit":"%s"}\n' "$(<"$TEST_STATE/running-commit")"
    ;;
  "$GHOST_WISPR_RELEASE_API") cat -- "$TEST_RELEASES/latest.json" ;;
  https://assets.test.invalid/*)
    file=$TEST_RELEASES/${url#https://assets.test.invalid/}
    [[ -f $file && -n $output ]] || exit 22
    cp -- "$file" "$output"
    ;;
  *) exit 6 ;;
esac
EOF

# The release binary that the nightly update installs. Its google-id-token logs how it was run and
# prints a JWT for the subject TEST_SUBJECT and the audience it is asked for.
cat >"$TEST_BINARY" <<'EOF'
#!/usr/bin/env bash
printf 'ghost-wispr %s\n' "$*" >>"$TEST_LOG"
[[ ${1:-} == google-id-token ]] || exit 3
audience=
while (($#)); do
  [[ $1 != --audience ]] || audience=$2
  shift
done
payload=$(printf '{"sub":"%s","aud":"%s"}' "$TEST_SUBJECT" "$audience" | base64 -w0 | tr '+/' '-_' | tr -d '=')
printf 'eyJhbGciOiJSUzI1NiJ9.%s.c2lnbmF0dXJl\n' "$payload"
EOF

# The release's check of the Pi's key, ghost-wispr pi-secrets check-key: internal/pikey's RunCheckKey,
# built from deploy/pi/testdata/check-key, as the release binary cannot be built here without the
# recorder's C libraries. The fake release binary below runs it.
(cd -- "$repo_root" && go build -o "$work_dir/check-key" ./deploy/pi/testdata/check-key) >"$work_dir/go-build.out" 2>&1 \
  || fail "could not build deploy/pi/testdata/check-key, the release binary's check of the key: $(<"$work_dir/go-build.out")"
export TEST_CHECK_KEY=$work_dir/check-key

# The binary that build-deploy-tarball.sh builds the stage for: it answers link-versions as a
# binary with no such subcommand does, so the manifest has no link_versions, and runs pi-secrets
# check-key with the release's own check, noting each run in $TEST_LOG.binary.
cat >"$work_dir/release-binary" <<'EOF'
#!/usr/bin/env bash
if [[ ${1:-} == pi-secrets && ${2:-} == check-key ]]; then
  printf 'pi-secrets check-key %s\n' "${*:3}" >>"$TEST_LOG.binary"
  exec "$TEST_CHECK_KEY" "${@:3}"
fi
[[ $* == link-versions ]] || exit 3
printf 'unknown subcommand "link-versions"\n' >&2
exit 2
EOF

# date logs each call for the time now in seconds to $TEST_LOG.events, in order with the user
# manager's reloads, and answers as the real date; while $TEST_CLOCK exists, from that clock. sleep
# moves that clock instead of waiting, so the update's 120 s version wait takes no time.
cat >"$bin/date" <<'EOF'
#!/usr/bin/env bash
if [[ $* == +%s ]]; then
  printf 'date +%%s\n' >>"$TEST_LOG.events"
  if [[ -f ${TEST_CLOCK:-} ]]; then
    cat -- "$TEST_CLOCK"
    exit 0
  fi
fi
exec "$TEST_REAL_DATE" "$@"
EOF
cat >"$bin/sleep" <<'EOF'
#!/usr/bin/env bash
if [[ -f ${TEST_CLOCK:-} && $# == 1 && $1 =~ ^[0-9]+$ ]]; then
  printf '%s\n' "$(($(<"$TEST_CLOCK") + $1))" >"$TEST_CLOCK"
  exit 0
fi
exec "$TEST_REAL_SLEEP" "$@"
EOF
chmod +x "$bin/"* "$TEST_BINARY" "$work_dir/release-binary"

sha() {
  local sum
  sum=$(sha256sum -- "$1") || return 1
  printf '%s\n' "${sum%% *}"
}

# restage DIR NAME SOURCE puts SOURCE in the release directory DIR as NAME, and gives manifest.json
# its SHA-256, as a release built with that file would hold it.
restage() {
  local dir=$1 name=$2 sum
  cp -- "$3" "$dir/$name"
  sum=$(sha "$dir/$name")
  jq --arg name "$name" --arg sum "$sum" '.files[$name] = $sum' "$dir/manifest.json" >"$dir/manifest.json.new"
  mv -f -- "$dir/manifest.json.new" "$dir/manifest.json"
}

# make_stage DIR writes a release's deploy set into DIR with build-deploy-tarball.sh --stage, the
# directory the release's tarball holds, with test-pi.env as its pi.env, and the release's binary
# beside DIR, where "Provision", step 1, downloads it.
make_stage() {
  rm -rf -- "$1"
  bash "$repo_root/deploy/pi/build-deploy-tarball.sh" --stage "$release_commit" "$work_dir/release-binary" "$1" \
    >"$work_dir/build.out" 2>&1 || fail "build-deploy-tarball.sh --stage failed: $(<"$work_dir/build.out")"
  [[ -f $1/manifest.json && -f $1/provision.sh ]] || fail "build-deploy-tarball.sh --stage wrote no release directory in $1"
  restage "$1" pi.env "$script_dir/test-pi.env"
  cp -- "$work_dir/release-binary" "$(dirname -- "$1")/ghost-wispr-linux-arm64"
}

# new_pi makes the fake Pi as provision.sh --key and --certificate leave it: the key and the first
# certificate, and no other file of Ghost Wispr. Serve serves nothing, the node has not joined yet,
# no recorder runs, no fake unit of a case before runs, and each log starts empty.
new_pi() {
  stop_fake_units
  rm -rf -- "$pi"
  mkdir -p -- "$deploy" "$units" "$key_dir" "$sysroot/etc" "$state"
  printf '31e1ef849026403294ddccad747a7e62\n' >"$sysroot/etc/machine-id"
  printf 'the key\n' >"$key"
  printf 'the certificate\n' >"$deploy/device.crt"
  rm -f -- "$TEST_LOG" "$TEST_LOG".*
  : >"$TEST_LOG"
  printf '{}\n' >"$TEST_SERVE_STATE"
  printf 'false\n' >"$TEST_ROUTE_ALL"
  rm -f -- "$system_units"/*.service
}

# run_provision DIR [ARGUMENT...] runs DIR/provision.sh as ghost-wispr on the fake Pi, with no input
# and no XDG_RUNTIME_DIR of its own; RUN_INPUT names a file to give it as input instead. Its output
# goes to $work_dir/out, or the file RUN_OUT names, and its exit code to rc.
run_provision() {
  local dir=$1
  shift
  rc=0
  env -u XDG_RUNTIME_DIR PATH="$bin:$PATH" GHOST_WISPR_DEPLOY_DIR="$deploy" GHOST_WISPR_UNIT_DIR="$units" \
    GHOST_WISPR_IDENTITY_KEY="$key" GHOST_WISPR_JOIN_DIR="$join" GHOST_WISPR_SYSTEM_ROOT="$sysroot" \
    GHOST_WISPR_RELEASE_API="$release_api" GHOST_WISPR_STATUS_URL="$status_url" GHOST_WISPR_VERSION_URL="$version_url" \
    GHOST_WISPR_TAILSCALE_CALL_TIMEOUT="${CALL_TIMEOUT:-$tailscale_call_timeout}" \
    bash "$dir/provision.sh" "$@" <"${RUN_INPUT:-/dev/null}" >"${RUN_OUT:-$work_dir/out}" 2>&1 || rc=$?
}

# make_release NAME COMMIT ANSWER [CERTIFICATE] publishes the fake release NAME of COMMIT, whose
# binary answers /api/version with ANSWER once it runs, and answers pi-secrets with two secret lines
# and, given CERTIFICATE, a version number, a newer certificate of that version, staged as the real
# pi-secrets stages one ("certificate version N" in device.crt). Each file of its deploy set but
# provision.sh and serve.conf ends with the line "# release NAME", so the files of two releases
# differ. provision.sh runs from $TEST_RELEASES/NAME/ghost-wispr-pi-deploy, which
# build-deploy-tarball.sh --stage writes; the tarball of that directory, the binary and their
# .sha256 files are the assets of $TEST_RELEASES/NAME/release.json.
make_release() {
  local name=$1 commit=$2 answer=$3 certificate=${4:-} dir=$TEST_RELEASES/$1 file
  rm -rf -- "$dir"
  mkdir -p -- "$dir"
  {
    printf '#!/usr/bin/env bash\n# answers commit %s\ncertificate=%s\n' "$answer" "$certificate"
    cat <<'EOF'
case ${1:-} in
  link-versions)
    printf 'unknown subcommand "link-versions"\n' >&2
    exit 2
    ;;
  pi-secrets)
    out=''
    while (($#)); do
      [[ $1 != --out ]] || out=$2
      shift
    done
    [[ -d $out ]] || exit 1
    printf '%s\n' GHOST_WISPR_DEEPGRAM_API_KEY=test-key GHOST_WISPR_DISPATCH_TOKEN=test-token >"$out/secrets.env"
    chmod 0600 "$out/secrets.env"
    printf 'pi-secrets: read the two secrets\n'
    if [[ -n $certificate ]]; then
      printf 'certificate version %s\n' "$certificate" >"$out/device.crt"
      printf 'pi-secrets: certificate version %s, not after 2027-12-01T00:00:00Z: newer and signs in\n' "$certificate"
    fi
    ;;
  google-id-token) exec "$TEST_BINARY" "$@" ;;
  *) exit 3 ;;
esac
EOF
  } >"$dir/ghost-wispr-linux-arm64"
  chmod 0755 "$dir/ghost-wispr-linux-arm64"
  bash "$repo_root/deploy/pi/build-deploy-tarball.sh" --stage "$commit" "$dir/ghost-wispr-linux-arm64" "$dir/ghost-wispr-pi-deploy" \
    >"$work_dir/build.out" 2>&1 || fail "build-deploy-tarball.sh --stage failed for release $name: $(<"$work_dir/build.out")"
  restage "$dir/ghost-wispr-pi-deploy" pi.env "$script_dir/test-pi.env"
  for file in ghost-wispr.yaml pi.env update.sh pi-lib.sh wait-for-network.sh wait-for-time-sync.sh ghost-wispr.service \
    99-ghost-wispr.rules logind-power-key.conf journald-ghost-wispr.conf ghost-wispr-update-launcher.sh ghost-wispr-update.service \
    ghost-wispr-update.timer; do
    { cat -- "$dir/ghost-wispr-pi-deploy/$file" && printf '# release %s\n' "$name"; } >"$work_dir/marked"
    restage "$dir/ghost-wispr-pi-deploy" "$file" "$work_dir/marked"
  done
  tar -C "$dir" -czf "$dir/ghost-wispr-pi-deploy.tar.gz" ghost-wispr-pi-deploy
  (cd -- "$dir" && sha256sum ghost-wispr-pi-deploy.tar.gz >ghost-wispr-pi-deploy.tar.gz.sha256 \
    && sha256sum ghost-wispr-linux-arm64 >ghost-wispr-linux-arm64.sha256) || fail "could not sum release $name's assets"
  jq -n --arg commit "$commit" --arg base "https://assets.test.invalid/$name" '{target_commitish: $commit,
    assets: [("ghost-wispr-linux-arm64", "ghost-wispr-linux-arm64.sha256", "ghost-wispr-pi-deploy.tar.gz",
      "ghost-wispr-pi-deploy.tar.gz.sha256") | {name: ., browser_download_url: "\($base)/\(.)"}]}' >"$dir/release.json"
}

# real_provision NAME runs the provision.sh of release NAME, now the latest release, on the fake Pi,
# joined to the tailnet, with the real nightly update behind the update unit's start: the real
# launcher and update.sh run against the fake release API, recorder, systemd, sudo and Tailscale,
# on a clock that sleep moves. The update's lines go to the journal $work_dir/journal, and the Serve
# unit's to $TEST_LOG.serve-journal, which provision.sh names but never prints.
real_provision() {
  cp -- "$TEST_RELEASES/$1/release.json" "$TEST_RELEASES/latest.json"
  : >"$TEST_LOG"
  rm -f -- "$TEST_LOG.errors" "$TEST_LOG.serve-journal"
  : >"$work_dir/journal"
  printf '1000\n' >"$TEST_CLOCK"
  TEST_REAL_UPDATE=1 TEST_JOURNAL=$work_dir/journal TEST_SELF_STATUS="${real_self_status:-$joined_status}" \
    run_provision "$TEST_RELEASES/$1/ghost-wispr-pi-deploy"
  rm -f -- "$TEST_CLOCK"
}

# installed_set prints the SHA-256 of each installed file of the deploy set, the binary, .env and
# deploy.verified, or "missing", and the commit the recorder answers.
installed_set() {
  local path
  for path in "$deploy"/{ghost-wispr.yaml,pi.env,update.sh,pi-lib.sh,wait-for-network.sh,wait-for-time-sync.sh} \
    "$units/ghost-wispr.service" "$sysroot/etc/udev/rules.d/99-ghost-wispr.rules" \
    "$sysroot/etc/systemd/logind.conf.d/50-ghost-wispr-power-key.conf" "$sysroot/etc/systemd/journald.conf.d/90-ghost-wispr.conf" \
    "$deploy"/{ghost-wispr,.env,deploy.verified}; do
    if [[ -f $path ]]; then
      printf '%s %s\n' "$(sha "$path")" "${path#"$pi"/}"
    else
      printf 'missing %s\n' "${path#"$pi"/}"
    fi
  done
  printf 'the recorder answers %s\n' "$(cat -- "$state/running-commit" 2>/dev/null || echo nothing)"
}

# expect_ran WHAT fails unless the run exited 0, printed no bash error, and broke no rule of a fake.
expect_ran() {
  ((rc == 0)) || fail "$1: provision.sh exited $rc: $(<"$work_dir/out")"
  read_no_journal "$1"
  if grep -E 'provision\.sh: line [0-9]+: ' "$work_dir/out" >&2; then
    fail "$1: provision.sh printed a bash error (above)"
  fi
  [[ ! -s $TEST_LOG.errors ]] || fail "$1: $(<"$TEST_LOG.errors")"
}

# expect_refused WHAT TEXT fails unless the run exited non-zero and said TEXT.
expect_refused() {
  ((rc != 0)) || fail "$1: provision.sh exited 0: $(<"$work_dir/out")"
  grep -Fq -- "$2" "$work_dir/out" || fail "$1: provision.sh did not say '$2': $(<"$work_dir/out")"
  read_no_journal "$1"
}

# read_no_journal WHAT fails when the run read the journal of a unit, the Serve apply's, the nightly
# update's or a run's, or printed a line of the Serve unit: a unit's lines can hold a login URL of
# tailscale (GPT-6.1 Sol's review of #208, rounds 1 and 2), so a run names the command that reads
# them and never copies them into its own output.
read_no_journal() {
  ! grep -Eq '^sudo journalctl .*(-u ghost-wispr-|_SYSTEMD_USER_UNIT=)' "$TEST_LOG" \
    || fail "$1: provision.sh read a unit's journal: $(grep -E '^sudo journalctl ' "$TEST_LOG")"
  ! grep -Fq 'ghost-wispr serve: ' "$work_dir/out" || fail "$1: provision.sh printed its Serve unit's lines: $(<"$work_dir/out")"
}

said() { grep -Fq -- "$1" "$work_dir/out"; }
# serve_journaled TEXT: the Serve unit's journal holds TEXT. update_journaled TEXT: the nightly
# update's journal does.
serve_journaled() { grep -Fq -- "$1" "$TEST_LOG.serve-journal" 2>/dev/null; }
update_journaled() { grep -Fq -- "$1" "$work_dir/journal" 2>/dev/null; }
# expect_durable WHAT LOG DIRS [rename PATH | remove PATH]...: LOG, a run's $TEST_LOG.fs, holds its
# renames into and removals from the directories DIRS (one word each) in the order of pi-lib.sh's
# durable_rename and durable_remove (testdata/durable-writes), a rename onto each PATH after rename,
# and a removal of each PATH after remove. The launcher's count of failed runs is left out: only
# provision.sh installs the launcher, which reads a count that a power cut empties as 0.
expect_durable() {
  local what=$1 log=$2 result
  local -a dirs
  read -ra dirs <<<"$3"
  shift 3
  grep -v ' [^ ]*/update\.failed-runs$' "$log" >"$log.checked" || true
  result=$("$script_dir/testdata/durable-writes" "$log.checked" "${dirs[@]}" 2>&1) || fail "$what: $result"
  while (($#)); do
    awk -v kind="$1" -v target="$2" '$1 == (kind == "rename" ? "mv" : "rm") && $NF == target { found = 1 } END { exit !found }' "$log" \
      || fail "$what: no $1 of $2: $(<"$log")"
    shift 2
  done
}
# expect_busy WHAT WHY: the run refused a busy recorder in its own words and named the Serve unit's
# journal, whose line, not the run's output, says WHY.
expect_busy() {
  expect_refused "$1" 'so Serve was not reset and nothing in Serve was changed'
  said 'its journal says why: sudo journalctl -u ghost-wispr-serve-' || fail "$1: provision.sh did not name the Serve unit's journal: $(<"$work_dir/out")"
  serve_journaled "ghost-wispr serve: $2; Serve was not reset" || fail "$1: the Serve unit did not say '$2': $(cat -- "$TEST_LOG.serve-journal" 2>/dev/null)"
}
logged() { grep -Fxq -- "$1" "${2:-$TEST_LOG}"; }

# line_of LINE [LOG] prints the number of the first line of LOG that is LINE, or nothing.
line_of() {
  grep -n -F -x -- "$1" "${2:-$TEST_LOG}" | head -n 1 | cut -d: -f1 || true
}

# pi_files prints the mode, the SHA-256 and the path of each file on the fake Pi.
pi_files() {
  local file
  while IFS= read -r file; do
    printf '%s %s %s\n' "$(stat -c %a -- "$pi/$file")" "$(sha "$pi/$file")" "$file"
  done < <(cd -- "$pi" && find . -type f | LC_ALL=C sort)
}

# serve_now prints the fake Pi's Serve setting as serve.conf lines, "<port> <proxy target>", sorted:
# each HTTPS port, with the proxy target of its handler / or "none".
serve_now() {
  jq -r '(.TCP // {} | to_entries[] | select(.value.HTTPS == true) | .key) as $port
    | ([.Web // {} | to_entries[] | select(.key | endswith(":" + $port)) | .value.Handlers["/"].Proxy] | first // "none") as $target
    | "\($port) \($target)"' "$TEST_SERVE_STATE" | LC_ALL=C sort
}

make_stage "$stage"
readonly joined_status='{"Self":{"Tags":["tag:ghost-wispr"],"DNSName":"ghost-wispr.example-tailnet.ts.net.","TailscaleIPs":["100.64.0.2","fd7a:115c:a1e0::2"]}}'

# ---------------------------------------------------------------------------------------------------
# cleanup: a case that fails midway leaves no fake unit of the test running, nor any other process
# the test started. A planted fault of #208 once failed provision-unit and left its hung run's unit,
# a provision.sh waiting in sleep 600, running. Run again with PROVISION_RUN_TEST_PLANTED_FAILURE=1
# and a TMPDIR of its own, this test fails here while three things run that outlive the removal of
# its directory: a run's unit that hangs in its manager read, as that unit did; a Serve unit whose
# program sleeps 600 s; and a fake join's main process, a job of the test. Every process the test
# starts has that TMPDIR in its environment, so the check reads each process's environment, not a
# name the process may lack. The control: with PROVISION_RUN_TEST_KEEP_UNITS=1 the exit skips its
# stops, as the test's exit did before, and 3 s after it the check must find the run unit's
# provision.sh, the Serve unit's program and the job; it then ends what it found by exact PID.
# Break it catches: an exit that stops no unit or job, the control's.
begin cleanup
if [[ -n ${PROVISION_RUN_TEST_PLANTED_FAILURE:-} ]]; then
  new_pi
  (TEST_MANAGER_ENV_HANG=1 RUN_OUT=$work_dir/planted-out run_provision "$stage") &
  (PATH="$bin:$PATH" sudo systemd-run --wait --quiet --collect --unit=ghost-wispr-serve-planted \
    --property=RuntimeMaxSec=600 "$real_sleep" 600) &
  "$real_sleep" 600 &
  for _ in {1..300}; do
    [[ ! -s $TEST_LOG.hung-show-environment || $(grep -c . "$TEST_UNIT_SESSIONS" 2>/dev/null) != 2 ]] || break
    sleep 0.1
  done
  [[ -s $TEST_LOG.hung-show-environment ]] || fail "control: the planted run never hung: $(cat -- "$work_dir/planted-out" 2>/dev/null)"
  [[ $(grep -c . "$TEST_UNIT_SESSIONS") == 2 ]] \
    || fail "control: the planted run's unit and the Serve unit are not both noted: $(cat -- "$TEST_UNIT_SESSIONS")"
  fail 'the planted failure'
fi
# left_by DIR prints the PID of each process whose environment names DIR as its TMPDIR or a path
# under it.
left_by() {
  grep -lzF -e "$1/" -e "TMPDIR=$1" /proc/[0-9]*/environ 2>/dev/null | sed -n 's|^/proc/\([0-9]*\)/environ$|\1|p' || true
}
# planted_run DIR [NAME=VALUE...] runs this test with the planted failure, TMPDIR DIR and the
# settings NAME=VALUE, in an environment of its own, fails unless it failed with the planted
# failure, and 3 s after its exit sets left to what left_by DIR prints.
planted_run() {
  local dir=$1 status=0
  shift
  mkdir -p -- "$dir"
  env -i HOME="$HOME" PATH="$PATH" "$@" PROVISION_RUN_TEST_PLANTED_FAILURE=1 TMPDIR="$dir" \
    bash "$script_dir/provision_run_test.sh" >"$dir.out" 2>&1 || status=$?
  if ((status != 1)) || ! grep -Fqx 'provision run test FAILED (cleanup): the planted failure' "$dir.out"; then
    fail "control: the planted run did not fail with the planted failure (exit $status): $(<"$dir.out")"
  fi
  sleep 3
  left=$(left_by "$dir")
}
planted_run "$work_dir/kept" PROVISION_RUN_TEST_KEEP_UNITS=1
kept_args=$(ps -o args= -p "$(paste -sd, <<<"${left:-0}")" 2>/dev/null || true)
grep -Eq '^/bin/bash .*/stage/provision\.sh$' <<<"$kept_args" \
  || fail "control: the check did not find the provision.sh of the planted run's unit: $kept_args"
grep -Fqx "timeout --kill-after=1s 600s $real_sleep 600" <<<"$kept_args" \
  || fail "control: the check did not find the planted Serve unit's program: $kept_args"
(($(grep -Fcx "$real_sleep 600" <<<"$kept_args") >= 3)) \
  || fail "control: the check did not find the sleeps of the run's hang, the Serve unit and the job: $kept_args"
# shellcheck disable=SC2086 # One PID a word.
kill -TERM $left 2>/dev/null || true
for _ in {1..50}; do
  left=$(left_by "$work_dir/kept")
  [[ -n $left ]] || break
  sleep 0.1
done
# shellcheck disable=SC2086 # One PID a word.
[[ -z $left ]] || kill -KILL $left 2>/dev/null || true
sleep 0.5
[[ -z $(left_by "$work_dir/kept") ]] || fail "control: processes of the planted run are left after their stop: $(left_by "$work_dir/kept")"
planted_run "$work_dir/stopped"
[[ -z $left ]] || fail "a case that failed midway left processes of the test 3 s after its exit: $(ps -o pid=,args= -p "$(paste -sd, <<<"$left")")"
# A session ID that the system gave to another session (GPT-6.1 Sol's review of #208, round 3): a
# process in a noted session whose TEST_LOG differs from this test's only where a "." is, as a
# pattern would match it, is not this test's, and stop_fake_units leaves it. The control: a process
# of this test in a noted session stops. Break it catches: a TEST_LOG compared as a pattern.
near_log=${TEST_LOG//./X}
[[ $near_log != "$TEST_LOG" ]] || fail "control: this test's TEST_LOG has no . to change: $TEST_LOG"
setsid env TEST_LOG="$near_log" "$real_sleep" 600 &
foreign=$!
setsid "$real_sleep" 600 &
owned=$!
for _ in {1..50}; do
  [[ $(ps -o sid= -p "$foreign" | tr -d ' ') != "$foreign" || $(ps -o sid= -p "$owned" | tr -d ' ') != "$owned" ]] || break
  sleep 0.1
done
[[ $(ps -o sid= -p "$foreign" | tr -d ' ') == "$foreign" && $(ps -o sid= -p "$owned" | tr -d ' ') == "$owned" ]] \
  || fail "control: the foreign and the owned sleep do not each lead a session"
grep -qzxF -- "TEST_LOG=$near_log" "/proc/$foreign/environ" || fail "control: the foreign sleep does not hold the near TEST_LOG"
printf 'foreign %s\nowned %s\n' "$foreign" "$owned" >>"$TEST_UNIT_SESSIONS"
stop_fake_units
foreign_state=$(ps -o stat= -p "$foreign" 2>/dev/null || true) owned_state=$(ps -o stat= -p "$owned" 2>/dev/null || true)
kill "$foreign" "$owned" 2>/dev/null || true
wait "$foreign" "$owned" 2>/dev/null || true
[[ -z $owned_state || $owned_state == Z* ]] || fail "control: stop_fake_units left this test's process in a noted session (state $owned_state)"
[[ -n $foreign_state && $foreign_state != Z* ]] \
  || fail "stop_fake_units stopped a process whose TEST_LOG, $near_log, is not this test's, $TEST_LOG"

# ---------------------------------------------------------------------------------------------------
# bundle-refused: provision.sh reads no bundle. Input on standard input, such as the credential
# bundle an older provisioner read there, is refused with a usage line before any command runs; so
# is an argument it does not know.
begin bundle-refused
new_pi
before=$(pi_files)
tar -C "$script_dir" -cf "$work_dir/bundle.tar" test-pi.env
RUN_INPUT=$work_dir/bundle.tar run_provision "$stage"
expect_refused 'a bundle on standard input' 'usage: provision.sh'
said 'standard input' || fail "provision.sh did not say why it refused its input: $(<"$work_dir/out")"
[[ ! -s $TEST_LOG ]] || fail "provision.sh ran commands with a bundle on its input: $(<"$TEST_LOG")"
[[ $(pi_files) == "$before" ]] || fail 'provision.sh changed a file with a bundle on its input'
run_provision "$stage" --bundle
expect_refused 'an argument it does not know' 'usage: provision.sh'
[[ ! -s $TEST_LOG ]] || fail "provision.sh ran commands for an argument it does not know: $(<"$TEST_LOG")"

# ---------------------------------------------------------------------------------------------------
# not-a-release: provision.sh installs only a release's files. A checkout's deploy/pi/, which has
# no manifest.json, a file changed after the release was built, and a file the manifest names that
# is missing are each refused before any file is installed: the only commands run are the reads of
# the user manager and the packages.
begin not-a-release
# expect_nothing_installed WHAT
expect_nothing_installed() {
  [[ $(pi_files) == "$before" ]] || fail "$1: provision.sh changed a file on the Pi"
  if grep -vE '^(systemctl --user (daemon-reload|show-environment)|sudo apt-get .*)$' "$TEST_LOG" >&2; then
    fail "$1: provision.sh ran more than the reads of the user manager and the packages (above)"
  fi
}
new_pi
before=$(pi_files)
run_provision "$repo_root/deploy/pi"
expect_refused "a checkout's deploy/pi/" 'manifest.json'
expect_nothing_installed "a checkout's deploy/pi/"
rm -rf -- "$work_dir/changed-stage"
cp -a -- "$stage" "$work_dir/changed-stage"
printf '# changed after the release was built\n' >>"$work_dir/changed-stage/update.sh"
: >"$TEST_LOG"
run_provision "$work_dir/changed-stage"
expect_refused 'update.sh changed after the build' 'update.sh'
expect_nothing_installed 'update.sh changed after the build'
rm -rf -- "$work_dir/short-stage"
cp -a -- "$stage" "$work_dir/short-stage"
rm -- "$work_dir/short-stage/pi-lib.sh"
: >"$TEST_LOG"
run_provision "$work_dir/short-stage"
expect_refused 'pi-lib.sh missing' 'pi-lib.sh'
expect_nothing_installed 'pi-lib.sh missing'

# ---------------------------------------------------------------------------------------------------
# first-run: provision.sh on the office Pi before its first run of this provisioner, from P2's
# temporary copy of the release's directory. An older provisioner left an older update.sh, which
# installed the binary alone, and a timer that starts it at 03:30 alone.
begin first-run
new_pi
rm -rf -- "$work_dir/p2-stage"
cp -a -- "$stage" "$work_dir/p2-stage"
printf '#!/bin/sh\n# an older update.sh, which installed the binary alone\n' >"$deploy/update.sh"
printf '%s\n' '[Timer]' 'OnCalendar=*-*-* 03:30:00' 'Persistent=true' '[Install]' 'WantedBy=timers.target' \
  >"$units/ghost-wispr-update.timer"
printf '%s\n' 'ghost-wispr launcher: invocation test-invocation trigger none at none' \
  "ghost-wispr update: installed commit $release_commit (invocation test-invocation)" >"$work_dir/journal"
TEST_JOURNAL=$work_dir/journal run_provision "$work_dir/p2-stage"
cp -- "$TEST_LOG" "$work_dir/first.log"
cp -- "$work_dir/out" "$work_dir/first.out"
cp -- "$TEST_LOG.events" "$work_dir/first.events"
cp -- "$TEST_LOG.fs" "$work_dir/first.fs"
for file in join systemd-run systemd-run-args installed-route-overlap-check installed-serve-apply provision-units; do
  if [[ -f $TEST_LOG.$file ]]; then
    cp -- "$TEST_LOG.$file" "$first_join/${file#installed-}"
  fi
done

# one-update-start: the update runs as one systemctl --user start of ghost-wispr-update.service, so
# systemd joins it with a start of the timer at the same moment, and never as a run of the launcher
# or update.sh by provision.sh itself: no curl call but the Serve apply's read of the recorder's
# status. The timer is on before the start, and the recorder's unit, which the update installs, is
# enabled after it.
begin one-update-start
starts=$(grep -c '^systemctl --user start ' "$work_dir/first.log" || true)
if [[ $starts != 1 ]] || ! logged 'systemctl --user start ghost-wispr-update.service' "$work_dir/first.log"; then
  fail "provision.sh started the update $starts times, not once with systemctl --user start ghost-wispr-update.service: $(<"$work_dir/first.log")"
fi
if grep '^curl ' "$work_dir/first.log" | grep -qv -F " $status_url" \
  || grep -q 'ghost-wispr launcher:' <(grep -v 'invocation test-invocation' "$work_dir/first.out"); then
  fail "provision.sh ran the launcher or update.sh itself: $(<"$work_dir/first.log")"
fi
timer_at=$(line_of 'systemctl --user enable --now ghost-wispr-update.timer' "$work_dir/first.log")
start_at=$(line_of 'systemctl --user start ghost-wispr-update.service' "$work_dir/first.log")
enable_at=$(line_of 'systemctl --user enable ghost-wispr.service' "$work_dir/first.log")
[[ -n $timer_at && -n $enable_at && $timer_at -lt $start_at && $start_at -lt $enable_at ]] \
  || fail "provision.sh did not turn the timer on before the start and enable ghost-wispr.service after it: $(<"$work_dir/first.log")"
# The journal it prints starts before the user manager loads the release's timer: its schedule has
# times the old one lacks, such as 03:45, and a reload can start the update at once
# (systemd#16732), before a time read after it. The first time read comes before that reload.
release_timer=$(sha "$work_dir/stage/ghost-wispr-update.timer")
mapfile -t events <"$work_dir/first.events"
since_at='' loaded_at=''
for i in "${!events[@]}"; do
  if [[ -z $since_at && ${events[i]} == 'date +%s' ]]; then
    since_at=$i
  fi
  if [[ -z $loaded_at && ${events[i]} == "reload timer=$release_timer" ]]; then
    loaded_at=$i
  fi
done
[[ -n $since_at && -n $loaded_at && $since_at -lt $loaded_at ]] \
  || fail "provision.sh read the time for the update's journal after the user manager loaded the release's timer: $(paste -sd ';' "$work_dir/first.events")"

# release-files-first: when the update starts, the release's update.sh, pi-lib.sh and pi.env, the
# bootstrap files and the credential files are in place, so the update that runs is the release's,
# on its own library and settings.
begin release-files-first
[[ -f $TEST_LOG.start ]] || fail 'the update never started'
want_start=$(
  for name in update.sh pi-lib.sh pi.env ghost-wispr-update-launcher.sh; do
    printf '%s %s\n' "$(sha "$stage/$name")" "$name"
  done
  for name in google-credentials.json certificate_config.json; do
    printf '%s %s\n' "$(sha "$deploy/$name")" "$name"
  done
  for name in ghost-wispr-update.service ghost-wispr-update.timer; do
    printf '%s %s\n' "$(sha "$stage/$name")" "$name"
  done
)
[[ $(<"$TEST_LOG.start") == "$want_start" ]] \
  || fail "the update started on other files than the release's: got $(<"$TEST_LOG.start"), want $want_start"

begin first-run
expect_ran 'the first run'
# The update's lines stay in its journal (GPT-6.1 Sol's review of #208, round 2): the run says how
# the update ended and names the command that reads this run's lines, and prints none of them.
! said "ghost-wispr update: installed commit" || fail "provision.sh printed the update's lines from its journal: $(<"$work_dir/out")"
grep -Eq "^ghost-wispr provision: ghost-wispr-update\.service, the nightly update, succeeded \(exit 0\); read this run's lines with: sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr-update\.service --since=@[0-9]+$" \
  "$work_dir/out" || fail "provision.sh did not name the command that reads this run's lines of the update: $(<"$work_dir/out")"

# credentials-written: where the Pi has no credential files, provision.sh writes them from pi.env
# with each field that gcloud's create-cred-config writes for an X.509 credential, naming the Pi's
# own paths, mode 0644. gcloud (as the office Pi's files hold it) impersonates through the mTLS
# endpoint, iamcredentials.mtls.googleapis.com.
begin credentials-written
readonly want_google_credentials='{"audience":"//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/ghost-wispr/providers/ghost-wispr","credential_source":{"certificate":{"certificate_config_location":"/opt/ghost-wispr/certificate_config.json"}},"service_account_impersonation_url":"https://iamcredentials.mtls.googleapis.com/v1/projects/-/serviceAccounts/ghost-wispr@example-project.iam.gserviceaccount.com:generateAccessToken","subject_token_type":"urn:ietf:params:oauth:token-type:mtls","token_url":"https://sts.mtls.googleapis.com/v1/token","type":"external_account","universe_domain":"googleapis.com"}'
readonly want_certificate_config='{"cert_configs":{"workload":{"cert_path":"/opt/ghost-wispr/device.crt","key_path":"/home/ghost-wispr/.config/ghost-wispr-identity/key.pem"}}}'
for entry in "google-credentials.json $want_google_credentials" "certificate_config.json $want_certificate_config"; do
  name=${entry%% *} want=${entry#* }
  [[ -f $deploy/$name ]] || fail "provision.sh wrote no $name"
  [[ $(jq -cS . "$deploy/$name") == "$want" ]] || fail "$name holds $(jq -cS . "$deploy/$name"), want $want"
  [[ $(stat -c %a -- "$deploy/$name") == 644 ]] || fail "$name has mode $(stat -c %a -- "$deploy/$name"), not 644"
  said "credentials: wrote $name from pi.env" || fail "provision.sh did not say it wrote $name: $(<"$work_dir/out")"
done
if said 'credentials: same' || said 'credentials: differ'; then
  fail "provision.sh compared credential files that it wrote: $(<"$work_dir/out")"
fi
cp -- "$deploy/google-credentials.json" "$work_dir/google-credentials.json"
cp -- "$deploy/certificate_config.json" "$work_dir/certificate_config.json"

# bootstrap-files: the launcher, the update unit and the timer come from the release's directory,
# with update.sh, pi-lib.sh and pi.env, each byte for byte, with its mode. Each goes in place, as the
# credential files do, by pi-lib.sh's durable_rename (put_file): a power cut leaves the old file or
# the whole new one.
begin bootstrap-files
names=()
for entry in "ghost-wispr-update-launcher.sh $deploy 755" "ghost-wispr-update.service $units 644" \
  "ghost-wispr-update.timer $units 644" "update.sh $deploy 755" "pi-lib.sh $deploy 755" "pi.env $deploy 644"; do
  read -r name dir mode <<<"$entry"
  cmp -s -- "$stage/$name" "$dir/$name" || fail "$dir/$name is not the release's $name"
  [[ $(stat -c %a -- "$dir/$name") == "$mode" ]] || fail "$dir/$name has mode $(stat -c %a -- "$dir/$name"), not $mode"
  names+=(rename "$dir/$name")
done
expect_durable 'the first run' "$work_dir/first.fs" "$deploy $units" "${names[@]}" \
  rename "$deploy/google-credentials.json" rename "$deploy/certificate_config.json"

# no-env-no-system-files: the nightly update owns .env, the config, the udev rule, the logind
# setting and the journald setting. provision.sh writes none of them, and reloads none of udev,
# logind and journald.
begin no-env-no-system-files
for name in .env ghost-wispr.yaml; do
  [[ ! -e $deploy/$name ]] || fail "provision.sh wrote $deploy/$name"
done
if grep -E 'udev|logind|journald|99-ghost-wispr\.rules|logind-power-key|journald-ghost-wispr' "$work_dir/first.log" >&2; then
  fail 'provision.sh installed or reloaded a system file itself (above)'
fi

# groups-and-linger: a lingering user service has no seat, so only the audio group opens the ALSA
# devices; the packages install, and the user manager lingers.
begin groups-and-linger
for line in 'sudo apt-get install -y --no-install-recommends libportaudio2 ffmpeg lame jq curl' \
  'sudo usermod -aG audio ghost-wispr' 'sudo loginctl enable-linger ghost-wispr'; do
  logged "$line" "$work_dir/first.log" || fail "provision.sh did not run $line: $(<"$work_dir/first.log")"
done
if grep -Eq '^sudo usermod -aG (plugdev|input) ' "$work_dir/first.log"; then
  fail 'provision.sh re-added a group ghost-wispr already has'
fi

# join-command: the node had not joined, so provision.sh starts the detached join. It joins with
# pi.env's client id and a token for pi.env's subject, from the binary the update installed, and the
# join's command holds Serve's call as text: the join runs after P2's command removed the release's
# directory, so it reads no file of it. The join is the transient unit ghost-wispr-provision-join,
# and the run itself, which started it, the unit ghost-wispr-provision: one systemd-run line,
# whose output reaches the person (--pipe), whose end the person's command waits for and gets
# (--wait), which leaves no failed unit behind (--collect), and whose end ends every command of it
# (KillMode=control-group, and SIGKILL 10 s after SIGTERM). It runs as ghost-wispr, in the directory
# the person ran provision.sh in, with this test's GHOST_WISPR_ settings and PATH.
begin join-command
[[ $(grep -c . "$first_join/provision-units") == 1 ]] || fail "the first run is not one start of its unit: $(cat -- "$first_join/provision-units" 2>/dev/null)"
run_unit=$(<"$first_join/provision-units")
[[ $run_unit == "systemd-run --unit=ghost-wispr-provision --pipe --wait --collect --quiet --property=KillMode=control-group --property=TimeoutStopSec=10s --uid=ghost-wispr "* ]] \
  || fail "the run is not the unit ghost-wispr-provision as ghost-wispr, with its output passed through, waited for, collected and ended whole: $run_unit"
for setting in --setenv=GHOST_WISPR_PROVISION_IN_UNIT=1 "--setenv=PATH=$bin:" "--setenv=GHOST_WISPR_DEPLOY_DIR=$deploy" \
  "--setenv=GHOST_WISPR_PROVISION_STARTED=" "--working-directory=$PWD /bin/bash $work_dir/p2-stage/provision.sh"; do
  [[ $run_unit == *" $setting"* ]] || fail "the run's unit has no $setting: $run_unit"
done
[[ -s $first_join/join ]] || fail 'provision.sh started no detached join'
join_command=$(<"$first_join/join")
[[ $join_command == *"--client-id='$client_id?ephemeral=false&preauthorized=true'"* ]] \
  || fail "the join does not use pi.env's client id: $join_command"
[[ $join_command =~ /bin/sh\ $join/($uuid_re)/serve-apply\ $status_url\ 443\ http://127\.0\.0\.1:8080\ 8443\ http://127\.0\.0\.1:8090\ \|\|\ rc=\$\?\; ]] \
  || fail "the join does not run the Serve apply of its own run's directory on serve.conf's lines: $join_command"
join_run_id=${BASH_REMATCH[1]}
stop_post=$(sed -n 's/^--property=ExecStopPost=//p' "$first_join/systemd-run-args")
[[ $stop_post == "/bin/rm -rf -- $join/$join_run_id" ]] \
  || fail "the join's unit does not remove its run's directory, the token's, when it stops for any reason (ExecStopPost): ${stop_post:-none}"
[[ $join_command == *"rm -f $join/$join_run_id/token;"* ]] || fail "the join does not remove its token as soon as tailscale up ends: $join_command"
[[ $join_command == 'tailscale up '* ]] || fail "the join does not start with tailscale up: $join_command"
[[ $join_command != *flock* && $join_command != *'9>'* ]] || fail "the join takes a lock of its own: $join_command"
[[ $(<"$first_join/systemd-run") == *"--unit=ghost-wispr-provision-join --collect --property=RuntimeMaxSec=900 "* ]] \
  || fail "the join's unit is not ghost-wispr-provision-join, collected, with a RuntimeMaxSec of 900 s: $(<"$first_join/systemd-run")"
# The join's token is on a tmpfs, so a reboot clears a token whose unit could not (Sol's review of
# #203, round 3): the join directory, unless a test names another, is under /run.
default_join_dir=$(env -u GHOST_WISPR_JOIN_DIR bash -c 'source "$1" && printf "%s" "$JOIN_DIR"' sh "$stage/provision.sh")
[[ $default_join_dir == /run/* ]] || fail "the join directory is not on /run, a tmpfs: $default_join_dir"
[[ $join_command == *"--id-token=file:$join/$join_run_id/token "* ]] || fail "the join does not read its run's own token: $join_command"
[[ -s $first_join/serve-apply ]] || fail 'provision.sh installed no Serve apply for the join'
[[ $join_command != *"$work_dir/p2-stage"* && $join_command != *serve.conf* ]] \
  || fail "the join reads the release's directory: $join_command"
logged "ghost-wispr google-id-token --credentials $deploy/google-credentials.json --audience api.tailscale.com/$client_id" \
  "$work_dir/first.log" || fail "provision.sh did not ask the installed binary for a token for pi.env's client id: $(<"$work_dir/first.log")"
# The join's lines, a login URL of tailscale up among them, go to its unit's journal, and the SSH
# session can end in its re-authentication: the run names the journal to read.
for line in 'ghost-wispr provision: starting the tagged tailnet join as ghost-wispr-provision-join' \
  'ghost-wispr provision: reconnect with Tailscale SSH, then check tailscale status and the join'"'"'s lines, a login URL of tailscale up among them, with: sudo journalctl -u ghost-wispr-provision-join'; do
  grep -Fqx -- "$line" "$work_dir/first.out" || fail "provision.sh did not print '$line': $(<"$work_dir/first.out")"
done

# ---------------------------------------------------------------------------------------------------
# idempotent: a second run of the same release, on the Pi the first run left, now joined, changes
# no file, starts the update once more, and stops after "already joined", with no join and no
# route check.
begin idempotent
before=$(pi_files)
: >"$TEST_LOG"
TEST_SELF_STATUS=$joined_status run_provision "$stage"
expect_ran 'a second run'
[[ $(pi_files) == "$before" ]] || fail "a second run changed a file: $(diff <(printf '%s\n' "$before") <(pi_files) || true)"
[[ $(grep -c '^systemctl --user start ' "$TEST_LOG" || true) == 1 ]] || fail "a second run did not start the update once: $(<"$TEST_LOG")"
said 'already joined' || fail "a second run did not say the Pi had joined: $(<"$work_dir/out")"
if grep -Eq 'systemd-run|route-overlap-check|tailscale set' "$TEST_LOG"; then
  fail "a second run on a Pi already joined started a join or a route check: $(<"$TEST_LOG")"
fi

# credentials-same: where the credential files exist, provision.sh compares them with what pi.env
# renders, field by field, and changes nothing. gcloud wrote the office Pi's files in its own layout:
# its key order, and certificate_config.json with no final line feed, as below with test-pi.env's
# values. Those, and the same fields in another order and indentation, are the same.
begin credentials-same
said 'credentials: same as pi.env renders' || fail "a second run did not say the credentials are the same: $(<"$work_dir/out")"
if said 'credentials: wrote' || said 'credentials: differ'; then
  fail "a second run wrote or found different credential files: $(<"$work_dir/out")"
fi
cat >"$work_dir/gcloud-google-credentials.json" <<'EOF'
{
  "universe_domain": "googleapis.com",
  "type": "external_account",
  "audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/ghost-wispr/providers/ghost-wispr",
  "subject_token_type": "urn:ietf:params:oauth:token-type:mtls",
  "token_url": "https://sts.mtls.googleapis.com/v1/token",
  "credential_source": {
    "certificate": {
      "certificate_config_location": "/opt/ghost-wispr/certificate_config.json"
    }
  },
  "service_account_impersonation_url": "https://iamcredentials.mtls.googleapis.com/v1/projects/-/serviceAccounts/ghost-wispr@example-project.iam.gserviceaccount.com:generateAccessToken"
}
EOF
printf '%s' '{
  "cert_configs": {
    "workload": {
      "cert_path": "/opt/ghost-wispr/device.crt",
      "key_path": "/home/ghost-wispr/.config/ghost-wispr-identity/key.pem"
    }
  }
}' >"$work_dir/gcloud-certificate_config.json"
for layout in gcloud reordered; do
  for name in google-credentials.json certificate_config.json; do
    if [[ $layout == gcloud ]]; then
      cp -- "$work_dir/gcloud-$name" "$deploy/$name"
    else
      jq -S --indent 4 . "$work_dir/$name" >"$deploy/$name"
    fi
  done
  before=$(pi_files)
  : >"$TEST_LOG"
  TEST_SELF_STATUS=$joined_status run_provision "$stage"
  expect_ran "credential files in the $layout layout"
  said 'credentials: same as pi.env renders' || fail "the same fields in the $layout layout were not the same: $(<"$work_dir/out")"
  [[ $(pi_files) == "$before" ]] || fail "provision.sh rewrote credential files in the $layout layout that it found the same"
done

# credentials-differ: a field that differs, one that the render does not write, and one that it
# writes but the file lacks, are each named, by file and field, and the files are kept byte for
# byte. P2's run reads this line.
begin credentials-differ
# expect_differ WANT: the run named the fields WANT ("FILE:FIELD ...") and kept every file.
expect_differ() {
  local line
  : >"$TEST_LOG"
  before=$(pi_files)
  TEST_SELF_STATUS=$joined_status run_provision "$stage"
  expect_ran "credentials that differ ($1)"
  line=$(sed -n 's/^ghost-wispr provision: credentials: differ: \(.*\); the installed files were kept$/\1/p' "$work_dir/out")
  [[ $line == "$1" ]] || fail "provision.sh named the fields [$line], want [$1]: $(<"$work_dir/out")"
  ! said 'credentials: same' || fail "provision.sh also said the credentials are the same: $(<"$work_dir/out")"
  [[ $(pi_files) == "$before" ]] || fail "provision.sh changed a credential file that differs ($1)"
}
jq '.audience = "//iam.googleapis.com/projects/999/locations/global/workloadIdentityPools/other/providers/other"' \
  "$work_dir/google-credentials.json" >"$deploy/google-credentials.json"
expect_differ 'google-credentials.json:audience'
cp -- "$work_dir/google-credentials.json" "$deploy/google-credentials.json"
jq 'del(.cert_configs.workload.key_path) | .extra = "a field gcloud does not write"' \
  "$work_dir/certificate_config.json" >"$deploy/certificate_config.json"
expect_differ 'certificate_config.json:cert_configs.workload.key_path certificate_config.json:extra'
printf 'not JSON\n' >"$deploy/google-credentials.json"
expect_differ 'google-credentials.json:(not JSON) certificate_config.json:cert_configs.workload.key_path certificate_config.json:extra'
cp -- "$work_dir/google-credentials.json" "$work_dir/certificate_config.json" "$deploy/"

# client-id: where the Pi keeps the client id of an earlier join, provision.sh says whether it is
# pi.env's PI_TAILNET_CLIENT_ID, and keeps the file. Where it keeps none, it says nothing of it.
begin client-id
for entry in "$client_id matches" "another-client-id differs from"; do
  printf '%s\n' "${entry%% *}" >"$deploy/tailscale-client-id"
  : >"$TEST_LOG"
  TEST_SELF_STATUS=$joined_status run_provision "$stage"
  expect_ran "the client id ${entry%% *}"
  said "tailnet client id: $deploy/tailscale-client-id ${entry#* } PI_TAILNET_CLIENT_ID" \
    || fail "provision.sh did not say that $deploy/tailscale-client-id ${entry#* } PI_TAILNET_CLIENT_ID: $(<"$work_dir/out")"
  [[ $(<"$deploy/tailscale-client-id") == "${entry%% *}" ]] || fail 'provision.sh changed tailscale-client-id'
done
rm -- "$deploy/tailscale-client-id"
: >"$TEST_LOG"
TEST_SELF_STATUS=$joined_status run_provision "$stage"
expect_ran 'no client id kept'
! said 'tailnet client id' || fail "provision.sh compared a client id the Pi does not keep: $(<"$work_dir/out")"

# ---------------------------------------------------------------------------------------------------
# newer-release: provision.sh from a newer release than the one the Pi runs, as a person runs it to
# apply a changed bootstrap file. It installs its update.sh, pi-lib.sh and pi.env before the update
# starts, so the update finds the installed set not the one deploy.verified lists, and keeps no
# .prev copy of it. So, where the installed set is the one deploy.verified lists and provision.sh
# would replace one of those three files, it first copies that set to its .prev copies, as
# update.sh does, and a failed install of the newer release rolls the Pi back to the release it
# runs. The update here is the real launcher and update.sh, against a fake release API, recorder,
# systemd and Tailscale. The Pi gets release a on a new Pi, release a again, which keeps the .prev
# copies as they are, then release b, whose binary never answers its commit.
begin newer-release
make_release a "$commit_a" "$commit_a"
make_release b "$commit_b" "$wrong_commit"
make_release c "$commit_c" "$commit_c"
new_pi
real_provision a
expect_ran 'release a on a new Pi'
update_journaled "ghost-wispr update: installed commit $commit_a" || fail "the update did not install release a: $(<"$work_dir/journal")"
[[ $(head -n 1 "$deploy/deploy.verified") == "commit $commit_a" ]] || fail "deploy.verified does not name release a: $(<"$deploy/deploy.verified")"
release_a=$(installed_set)
[[ $release_a != *missing* && $release_a == *"answers $commit_a" ]] || fail "release a is not installed whole: $release_a"
real_provision a
expect_ran 'release a again'
update_journaled "ghost-wispr update: already current at commit $commit_a" || fail "the update did not find release a current: $(<"$work_dir/journal")"
[[ -z $(find "$deploy" -maxdepth 1 -name '*.prev') ]] \
  || fail "a run of the release the Pi runs made .prev copies: $(find "$deploy" -maxdepth 1 -name '*.prev')"
[[ $(installed_set) == "$release_a" ]] || fail 'a run of the release the Pi runs changed its set'
real_provision b
expect_refused 'release b, whose binary never answers its commit' 'the nightly update failed'
[[ ! -s $TEST_LOG.errors ]] || fail "release b: $(<"$TEST_LOG.errors")"
said "kept the set of commit $commit_a, which the Pi runs, as its .prev copies" \
  || fail "provision.sh did not keep release a's set before it replaced update.sh: $(<"$work_dir/out")"
# The update finds the installed set not the verified one, since provision.sh installed release b's
# update.sh, pi-lib.sh and pi.env, so it rolls back every file that has a .prev copy.
if ! update_journaled "did not answer /api/version with commit $commit_b" || ! update_journaled 'restored the last verified set, the one deploy.verified lists'; then
  fail "the update did not install release b and roll it back: $(<"$work_dir/journal")"
fi
[[ $(installed_set) == "$release_a" ]] \
  || fail "after the failed install of release b, the Pi is not on release a's set: $(diff <(printf '%s\n' "$release_a") <(installed_set) || true)"
for file in ghost-wispr-update.service ghost-wispr-update.timer; do
  cmp -s -- "$TEST_RELEASES/b/ghost-wispr-pi-deploy/$file" "$units/$file" || fail "$file is not release b's, which provision.sh installed"
done
# Where the installed set is not the one deploy.verified lists, as after a swap that a kill cut
# short, the .prev copies hold the set verified last, and provision.sh leaves them as they are.
printf '# changed after the install\n' >>"$deploy/wait-for-network.sh"
prev_copies=$(cd -- "$deploy" && sha256sum -- *.prev)
: >"$TEST_LOG"
TEST_SELF_STATUS=$joined_status run_provision "$TEST_RELEASES/c/ghost-wispr-pi-deploy"
expect_ran 'release c on a set that deploy.verified does not list'
said 'so its .prev copies stay as they are' || fail "provision.sh did not say it kept the .prev copies as they are: $(<"$work_dir/out")"
[[ $(cd -- "$deploy" && sha256sum -- *.prev) == "$prev_copies" ]] || fail 'provision.sh changed the .prev copies of the set verified last'

begin provisioning-window
# Provisioning owns the full Serve application and join, so a failing nightly Serve step must not
# prevent those repairs. Run the real updater in the live start window, with no writable fallback.
# The third row deterministically finishes a timer before the explicit start, while the marker is
# open. Both must leave Serve unchanged, and the next timer after its removal must read normally.
make_release provisioning "$commit_c" "$commit_c"
readonly unjoined_status='{"Self":{"Tags":null,"DNSName":"ghost-wispr.example-tailnet.ts.net.","TailscaleIPs":["100.64.0.2"]}}'
# timer_start WHAT starts the update unit as its timer does once provisioning has ended: with the
# settings, PATH and clock that a run's unit gives the update (run_provision, real_provision), on
# the joined node, with no provisioning window open. On a failed start it fails with the start's
# exit status, what systemctl printed, and the update's journal lines.
timer_start() {
  local status=0
  : >"$work_dir/journal"
  printf '1000\n' >"$TEST_CLOCK"
  env PATH="$bin:$PATH" XDG_RUNTIME_DIR="$runtime_dir" GHOST_WISPR_DEPLOY_DIR="$deploy" GHOST_WISPR_UNIT_DIR="$units" \
    GHOST_WISPR_IDENTITY_KEY="$key" GHOST_WISPR_SYSTEM_ROOT="$sysroot" GHOST_WISPR_RELEASE_API="$release_api" \
    GHOST_WISPR_STATUS_URL="$status_url" GHOST_WISPR_VERSION_URL="$version_url" \
    TEST_REAL_UPDATE=1 TEST_JOURNAL="$work_dir/journal" TEST_SELF_STATUS="$joined_status" \
    systemctl --user start ghost-wispr-update.service >"$work_dir/timer.out" 2>&1 || status=$?
  rm -f -- "$TEST_CLOCK"
  ((status == 0)) \
    || fail "$1: the timer's start of ghost-wispr-update.service exited $status: $(<"$work_dir/timer.out"); the update's lines: $(<"$work_dir/journal")"
}
# expect_live WHAT: the timer's run published 8443, read it through Serve and recorded it live.
expect_live() {
  jq -e --arg commit "$commit_c" '.state == "live" and .release == $commit and .commit == $commit
    and (.sessions_counted | type) == "number" and .write_refused == true' "$deploy/read-only-endpoint.json" >/dev/null \
    || fail "$1: the record is $(cat -- "$deploy/read-only-endpoint.json" 2>/dev/null || echo missing), want live; the update's lines: $(<"$work_dir/journal")"
  jq -e --arg hp "$TEST_SERVE_HOST:8443" '.TCP["8443"] == {HTTPS: true} and .Web[$hp] == {Handlers: {"/": {Proxy: "http://127.0.0.1:8090"}}}' \
    "$TEST_SERVE_STATE" >/dev/null || fail "$1: Serve's 8443 is not the release's line: $(<"$TEST_SERVE_STATE")"
  grep -Eq "^curl .*--resolve $TEST_SERVE_HOST:8443:100\\.64\\.0\\.2 .*https://$TEST_SERVE_HOST:8443/api/version" "$TEST_LOG" \
    || fail "$1: the timer did not read the endpoint through Serve: $(<"$TEST_LOG")"
}
for condition in unjoined occupied timer-before-explicit; do
  new_pi
  if [[ $condition != unjoined ]]; then
    jq -n --arg hp "$TEST_SERVE_HOST:8443" \
      '{TCP: {"8443": {HTTPS: true}}, Web: {($hp): {Handlers: {"/": {Text: "synthetic occupied handler"}}}}}' >"$TEST_SERVE_STATE"
  fi
  cp -- "$TEST_SERVE_STATE" "$work_dir/before-provision-serve"
  timer_race=0
  [[ $condition != timer-before-explicit ]] || timer_race=1
  real_self_status=$unjoined_status TEST_TIMER_BEFORE_UPDATE=$timer_race real_provision provisioning
  expect_ran "provisioning-window, $condition"
  cmp -s -- "$work_dir/before-provision-serve" "$TEST_LOG.explicit-serve" \
    || fail "provisioning-window, $condition: the updater changed Serve"
  jq -e --arg commit "$commit_c" '.state == "provisioning" and .release == $commit
    and .commit == null and .sessions_counted == null and .write_refused == null' \
    "$deploy/read-only-endpoint.json" >/dev/null || fail "provisioning-window, $condition: the skipped step claimed a read"
  grep -qx closed "$TEST_LOG.window-at-apply" 2>/dev/null && ! grep -qx open "$TEST_LOG.window-at-apply" \
    || fail "provisioning-window, $condition: the start window was not closed when apply_serve reset Serve: $(cat -- "$TEST_LOG.window-at-apply" 2>/dev/null || echo 'no reset')"
  logged 'tailscale serve --bg --https 8443 http://127.0.0.1:8090' || fail "provisioning-window, $condition: apply_serve was not reached"
  [[ -s $TEST_LOG.join ]] || fail "provisioning-window, $condition: the join was not reached"
  if grep -Eq 'curl .*https://[^ /]+:8443/|tailscale serve --bg --https=8443' "$TEST_LOG"; then
    fail "provisioning-window, $condition: the mode wrote Serve or read through it"
  fi
  if [[ $condition == timer-before-explicit ]]; then
    cmp -s -- "$work_dir/before-provision-serve" "$TEST_LOG.timer-serve" \
      || fail 'the timer before the explicit start changed Serve'
    jq -e '.state == "provisioning" and .commit == null and .sessions_counted == null and .write_refused == null' \
      "$TEST_LOG.timer-record" >/dev/null || fail 'the early timer claimed a read'
    [[ $(grep -c 'left the read-only endpoint Serve step to the live provisioning run' "$work_dir/journal") == 2 ]] \
      || fail 'the early timer consumed the explicit start window'
  fi
  : >"$TEST_LOG"
  timer_start "provisioning-window, $condition, the next timer"
  expect_live "provisioning-window, $condition, the next timer"
done
# A timer's run that began before the start window opened, and that provision.sh's start of the
# update unit joins: the reload that loads a timer whose schedule changed starts the update at once
# (systemd#16732, as provision.sh says above that start), and systemd joins the start to that run,
# so the start's result is that run's. The start must still use the mode
# (dispatch://INFRA-8157/comment/fc148507-54af-445f-b942-bc58a7f9444b, rule 3): on an occupied port
# 8443, provisioning still reaches apply_serve and the join, and the run leaves Serve to it. Break it
# catches: a start window that opens after the reload, so the start that systemd joins takes the
# Serve step, fails on the occupied port and stops provisioning before the Serve apply that repairs
# it.
new_pi
jq -n --arg hp "$TEST_SERVE_HOST:8443" \
  '{TCP: {"8443": {HTTPS: true}}, Web: {($hp): {Handlers: {"/": {Text: "synthetic occupied handler"}}}}}' >"$TEST_SERVE_STATE"
cp -- "$TEST_SERVE_STATE" "$work_dir/before-provision-serve"
real_self_status=$unjoined_status TEST_TIMER_AT_RELOAD=1 real_provision provisioning
[[ -e $TEST_LOG.reload-timer-joined ]] \
  || fail "provisioning-window, a timer's run from the reload: the start of the update unit joined no run under way: $(<"$work_dir/out")"
grep -q 'left the read-only endpoint Serve step to the live provisioning run' "$work_dir/journal" \
  || fail "provisioning-window, a timer's run from the reload: the joined run took the Serve step: $(<"$work_dir/journal")"
cmp -s -- "$work_dir/before-provision-serve" "$TEST_LOG.explicit-serve" \
  || fail "provisioning-window, a timer's run from the reload: the joined run changed Serve"
expect_ran "provisioning-window, a timer's run from the reload, joined by the start of the update unit"
logged 'tailscale serve --bg --https 8443 http://127.0.0.1:8090' \
  || fail "provisioning-window, a timer's run from the reload: apply_serve was not reached"
[[ -s $TEST_LOG.join ]] || fail "provisioning-window, a timer's run from the reload: the join was not reached"
# SIGKILL bypasses the provisioning EXIT trap, leaving the marker. The PID/start-time guard must
# reject that actual leftover on the next timer. A still-live PID with another start time is the
# PID-reuse control, not permission for the mode.
new_pi
TEST_KILL_PROVISION_DURING_UPDATE=1 real_provision provisioning
[[ $rc != 0 && -f $runtime_dir/ghost-wispr-provision-update ]] || fail 'the killed provisioning run left no marker to test'
for stale in killed reused-pid; do
  if [[ $stale == reused-pid ]]; then
    ticks=$(bash -c 'source "$1"; process_start_ticks "$2"' bash "$script_dir/pi-lib.sh" "$$")
    printf '%s %s test-window\n' "$$" "$((ticks + 1))" >"$runtime_dir/ghost-wispr-provision-update"
    chmod 0600 "$runtime_dir/ghost-wispr-provision-update"
  fi
  : >"$TEST_LOG"
  timer_start "provisioning-window, a $stale marker, the next timer"
  expect_live "provisioning-window, a $stale marker, the next timer"
done
rm -f -- "$runtime_dir/ghost-wispr-provision-update"

# newer-release-certificate: the certificate the Pi runs goes back with its set. The nightly update
# installs each newer certificate with device.crt.version, its version, and a failed install puts
# both back from device.crt.prev and device.crt.version.prev. So provision.sh from a newer release
# keeps the Pi's certificate and its version file with the set: otherwise those copies still hold
# the certificate before it, and a failed install would put that one back. Where the Pi has no
# device.crt.version, as before its first nightly certificate, a stale device.crt.version.prev goes,
# as update.sh's keep_previous removes the .prev copy of a file the Pi does not have, and the
# rollback removes the device.crt.version that the failed install put in, so the Pi has no version
# file again. Release d's binary stages certificate version 8 and never answers its commit.
begin newer-release-certificate
readonly commit_d=dddddddddddddddddddddddddddddddddddddddd
make_release d "$commit_d" "$wrong_commit" 8
# certificate_file NAME prints the content of DEPLOY_DIR/NAME, or "missing".
certificate_file() {
  if [[ -f $deploy/$1 ]]; then
    printf '%s\n' "$(<"$deploy/$1")"
  else
    printf 'missing\n'
  fi
}
for history in 'with a version file' 'with no version file'; do
  new_pi
  real_provision a
  expect_ran "release a on a new Pi, $history"
  # Certificate version 7 runs; an earlier nightly install kept version 6 as the .prev copies.
  printf 'certificate version 7\n' >"$deploy/device.crt"
  printf 'certificate version 6\n' >"$deploy/device.crt.prev"
  printf '6\n' >"$deploy/device.crt.version.prev"
  # The Pi's version file before release d: what it and its .prev copy must hold after the rollback.
  pi_version=missing
  if [[ $history == 'with a version file' ]]; then
    printf '7\n' >"$deploy/device.crt.version"
    pi_version=7
  fi
  release_a=$(installed_set)
  rm -f -- "$TEST_LOG.fs"
  real_provision d
  expect_refused "release d with certificate version 8, $history" 'the nightly update failed'
  [[ ! -s $TEST_LOG.errors ]] || fail "release d, $history: $(<"$TEST_LOG.errors")"
  update_journaled 'pi-secrets: certificate version 8, not after 2027-12-01T00:00:00Z: newer and signs in' \
    || fail "control, $history: pi-secrets staged no certificate: $(<"$work_dir/journal")"
  if ! update_journaled "did not answer /api/version with commit $commit_d" || ! update_journaled 'restored the last verified set, the one deploy.verified lists'; then
    fail "the update did not install release d and roll it back, $history: $(<"$work_dir/journal")"
  fi
  [[ $(installed_set) == "$release_a" ]] || fail "after the failed install of release d, $history, the Pi is not on release a's set"
  [[ $(certificate_file device.crt) == 'certificate version 7' ]] \
    || fail "after the failed install of release d, $history, device.crt is [$(certificate_file device.crt)], not certificate version 7, which the Pi ran"
  [[ $(certificate_file device.crt.prev) == 'certificate version 7' ]] \
    || fail "provision.sh did not keep the Pi's certificate as device.crt.prev, $history: [$(certificate_file device.crt.prev)]"
  [[ $(certificate_file device.crt.version.prev) == "$pi_version" ]] \
    || fail "device.crt.version.prev is [$(certificate_file device.crt.version.prev)], want [$pi_version], $history"
  [[ $(certificate_file device.crt.version) == "$pi_version" ]] \
    || fail "after the failed install of release d, $history, device.crt.version is [$(certificate_file device.crt.version)], want [$pi_version]"
  # provision.sh's .prev copies and its update.sh, and the update's swap and rollback, each go in
  # place by pi-lib.sh's durable_rename, and the .prev copy of a version file the Pi does not have
  # goes by durable_remove: a power cut leaves no .prev copy empty, and no stale one back.
  if [[ $pi_version == missing ]]; then
    version_prev=(remove "$deploy/device.crt.version.prev")
  else
    version_prev=(rename "$deploy/device.crt.version.prev")
  fi
  expect_durable "release d, $history" "$TEST_LOG.fs" "$deploy $units" rename "$deploy/update.sh" \
    rename "$deploy/update.sh.prev" rename "$deploy/device.crt.prev" rename "$deploy/device.crt" "${version_prev[@]}"
done

# bootstrap-repair: a bootstrap file that is broken on a Pi that runs release a, here an update unit
# whose ExecStart names no program, so no nightly run starts and no release can install a fix. The
# release that fixes it is a later one, c: provision.sh from c installs c's update unit, and its
# start runs c's launcher, whose update installs c.
begin bootstrap-repair
new_pi
real_provision a
expect_ran 'release a on a new Pi'
printf '%s\n' '[Service]' 'Type=oneshot' 'TimeoutStartSec=infinity' 'ExecStart=/opt/ghost-wispr/no-such-launcher.sh' \
  >"$units/ghost-wispr-update.service"
# The control: with that unit loaded, the update does not start.
status=0
XDG_RUNTIME_DIR=$runtime_dir TEST_REAL_UPDATE=1 TEST_JOURNAL=$work_dir/journal PATH="$bin:$PATH" \
  systemctl --user daemon-reload || status=$?
XDG_RUNTIME_DIR=$runtime_dir TEST_REAL_UPDATE=1 TEST_JOURNAL=$work_dir/journal PATH="$bin:$PATH" \
  systemctl --user start ghost-wispr-update.service 2>/dev/null || status=$?
if ((status == 0)) || ! grep -q 'status=203/EXEC' "$work_dir/journal"; then
  fail "control: the broken update unit started the update: $(<"$work_dir/journal")"
fi
real_provision c
expect_ran 'release c on a Pi whose update unit is broken'
cmp -s -- "$TEST_RELEASES/c/ghost-wispr-pi-deploy/ghost-wispr-update.service" "$units/ghost-wispr-update.service" \
  || fail "provision.sh did not install release c's update unit: $(<"$units/ghost-wispr-update.service")"
update_journaled "ghost-wispr update: installed commit $commit_c" || fail "the update did not install release c: $(<"$work_dir/journal")"
[[ $(head -n 1 "$deploy/deploy.verified") == "commit $commit_c" ]] || fail "deploy.verified does not name release c: $(<"$deploy/deploy.verified")"
said 'already joined' || fail "provision.sh stopped before the join: $(<"$work_dir/out")"

# ---------------------------------------------------------------------------------------------------
# serve: the release owns Serve whole, and serve.conf is its one source. provision.sh reads the
# device's tailnet name (tailscale status --self --json) and Serve. When Serve is serve.conf's for
# that name already, it changes nothing. Otherwise it starts its Serve apply, serve-apply, in a
# systemd unit of its own and waits for it: the apply reads the recorder's status immediately before
# it clears Serve with tailscale serve reset, and refuses while the recorder is busy; then it applies
# each line, again when a call failed. A Web entry of another name, as a rename leaves, a port or a
# mount serve.conf does not list, a TCP forward, all go. The join runs the same apply after its
# re-authentication. When provision.sh cannot read Serve or the name, or Serve is not serve.conf's
# after the apply, it stops before the join.
begin serve
readonly want_serve='{"TCP":{"443":{"HTTPS":true},"8443":{"HTTPS":true}},"Web":{"ghost-wispr.example-tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8080"}}},"ghost-wispr.example-tailnet.ts.net:8443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8090"}}}}}'
readonly renamed=$script_dir/testdata/serve-status-after-rename.json
# serve_is WHAT WANT fails unless Serve is WANT, the JSON of tailscale serve status --json.
serve_is() {
  [[ $(jq -cS . "$TEST_SERVE_STATE") == "$(jq -cS . <<<"$2")" ]] || fail "$1: Serve is $(jq -cS . "$TEST_SERVE_STATE"), want $(jq -cS . <<<"$2")"
}
# no_serve_change WHAT fails unless the run reset and set nothing in Serve.
no_serve_change() {
  ! grep -Eq '^(sudo )?tailscale serve (reset|--bg)' "$TEST_LOG" || fail "$1: provision.sh reset or set Serve: $(<"$TEST_LOG")"
}
# The office Pi's Serve of 2026-11-27, after its device was renamed from ghost-wispr-1 (the neutral
# tailnet's names): the entry of the old name stayed beside that of the new one. The run before this
# fix turned off ports alone, kept the old name's entry, and stopped at its own check. Break it
# catches: a provision.sh that turns off what serve.conf does not list by port, which no name but
# the device's own reaches. No recorder runs, so the status read cannot connect, and the apply
# goes on: the control of the busy cases below.
new_pi
cp -- "$renamed" "$TEST_SERVE_STATE"
run_provision "$stage"
expect_ran 'a Serve entry of the name the device had before a rename'
serve_is 'a Serve entry of the name the device had before a rename' "$want_serve"
said 'on ghost-wispr-1.example-tailnet.ts.net' || fail "provision.sh did not name the old name's entry it reset: $(<"$work_dir/out")"
grep -q '^sudo systemd-run --wait .*--unit=ghost-wispr-serve-' "$TEST_LOG" \
  || fail "provision.sh did not run its Serve apply in a unit of its own (systemd-run --wait): $(<"$TEST_LOG")"
status_read=$(grep -n -F "curl --connect-timeout 5 --max-time 10 --fail --silent $status_url" "$TEST_LOG" | tail -n1 | cut -d: -f1)
reset_line=$(grep -n '^tailscale serve reset$' "$TEST_LOG" | head -n1 | cut -d: -f1)
apply_line=$(grep -n '^tailscale serve --bg --https 443 ' "$TEST_LOG" | head -n1 | cut -d: -f1)
[[ -n $status_read && -n $reset_line && -n $apply_line ]] && ((status_read < reset_line && reset_line < apply_line)) \
  || fail "the Serve apply did not read the recorder's status, then reset Serve, then apply serve.conf: $(<"$TEST_LOG")"
serve_journaled 'ghost-wispr serve: resetting Serve (tailscale serve reset) and applying serve.conf' \
  || fail "the Serve unit did not say that it resets Serve and applies serve.conf: $(cat -- "$TEST_LOG.serve-journal" 2>/dev/null)"
grep -Eq "^ghost-wispr provision: ghost-wispr-serve-$uuid_re\.service, the Serve apply, succeeded \(exit 0\); read its lines, which can hold a tailscale login URL, with: sudo journalctl -u ghost-wispr-serve-$uuid_re\.service$" \
  "$work_dir/out" || fail "provision.sh did not say how its Serve unit ended and name its journal: $(<"$work_dir/out")"
# The run's apply has a unit and a serve-apply of its own, both named by the run's id, never by the
# time (GPT-6.1 Sol's review of #203, round 2: two runs in one second shared a unit name), and a
# RuntimeMaxSec: the status read (10 s), the service-state read, the reset and 4 tries of each of
# serve.conf's two lines, each bounded to 5 s and 5 s more to kill it, 3 pauses of 2 s and 30 s to
# spare, 146 s. serve-apply removes itself and its run's directory when it ends.
serve_unit=$(grep -m1 '^sudo systemd-run --wait ' "$TEST_LOG")
[[ $serve_unit =~ --unit=ghost-wispr-serve-($uuid_re)\ --property=RuntimeMaxSec=146\ /bin/sh\ $join/($uuid_re)/serve-apply\  ]] \
  && [[ ${BASH_REMATCH[1]} == "${BASH_REMATCH[2]}" ]] \
  || fail "the Serve apply's unit and serve-apply are not named by one run id, or its RuntimeMaxSec is not 146 s: $serve_unit"
first_run_id=${BASH_REMATCH[1]}
[[ ! -e $TEST_LOG.serve-apply-left ]] || fail "serve-apply left itself or its run's directory when its unit ended: $(<"$TEST_LOG.serve-apply-left")"
# Another run's serve-apply, which a join still to come needs, stays: a run removes only its own
# (Sol's reproduction: a second run removed the shared serve-apply, and the first run's join, once
# its re-authentication ended, exited 2 with Serve {}). Break it catches: one serve-apply for every
# run, at one path.
readonly other_run=$join/00000000-0000-4000-8000-000000000000
mkdir -p -- "$other_run"
printf '# the serve-apply of another run\n' >"$other_run/serve-apply"
# A port and a mount that serve.conf does not list, and a TCP forward: the reset clears them all.
new_pi
jq -n --arg host "$TEST_SERVE_HOST" '{TCP: {"443": {HTTPS: true}, "9443": {HTTPS: true}, "2222": {TCPForward: "127.0.0.1:22"}},
  Web: {"\($host):443": {Handlers: {"/": {Proxy: "http://127.0.0.1:9999"}, "/debug": {Proxy: "http://127.0.0.1:8082"}}},
    "\($host):9443": {Handlers: {"/": {Proxy: "http://127.0.0.1:8081"}}}}}' >"$TEST_SERVE_STATE"
run_provision "$stage"
expect_ran 'a live port, a mount and a TCP forward that serve.conf does not list'
serve_is 'a live port, a mount and a TCP forward' "$want_serve"
logged 'tailscale serve reset' || fail "provision.sh did not reset Serve: $(<"$TEST_LOG")"
logged 'tailscale serve --bg --https 443 http://127.0.0.1:8080' \
  && logged 'tailscale serve --bg --https 8443 http://127.0.0.1:8090' \
  || fail "provision.sh did not apply both serve.conf lines: $(<"$TEST_LOG")"
[[ $(<"$other_run/serve-apply") == '# the serve-apply of another run' ]] || fail "a run removed or replaced another run's serve-apply"
serve_unit=$(grep -m1 '^sudo systemd-run --wait ' "$TEST_LOG")
[[ $serve_unit =~ --unit=ghost-wispr-serve-($uuid_re) && ${BASH_REMATCH[1]} != "$first_run_id" ]] \
  || fail "two runs share the run id $first_run_id: $serve_unit"
rm -rf -- "$other_run"
# The second read of the device's tailnet status, just before the join, never ends (Sol's review of
# #203, round 3): it ends after its bound, the run fails and names the read, and starts no join.
# Break it catches: a read with no bound, where the run waits for good.
new_pi
TEST_SELF_STATUS_HANG_FROM=2 run_provision "$stage"
expect_refused 'a second read of the tailnet status that never ends' \
  "could not read this device's tailnet status (tailscale status --self --json) before the join"
[[ ! -e $TEST_LOG.join ]] || fail 'provision.sh started the join although it could not read the tailnet status'

# ---------------------------------------------------------------------------------------------------
# provision-unit: a run is the transient system unit ghost-wispr-provision, which systemd starts
# once at a time, and its join the unit ghost-wispr-provision-join. While either is active, a second
# run fails at once, names the unit, when it became active and its main PID, and the command that
# ends a run, says that an SSH session that ends does not, and changes nothing. A stopped run ends
# every command of it, whichever it waits in, and never as a success: GPT-6.1 Sol's review of #203,
# round 5, found each command of this table keeping the run's lock, a descriptor it inherited, after
# the run died. The fake units here end their sessions as KillMode=control-group ends a control
# group; deploy/pi/provision_unit_test.sh checks that systemd does.
begin provision-unit
# start_hung_run WHAT [ARGUMENT...] starts provision.sh [ARGUMENT...] in the background, with the
# caller's TEST_ setting under which WHAT hangs (hang), and waits until WHAT hangs. It sets hung_run,
# the background job; main_pid, the main PID of the run's unit; and hung_pid, WHAT's PID. The run's
# output goes to $work_dir/hung-out, and its exit code to $work_dir/hung-rc.
start_hung_run() {
  local what=$1
  shift
  rm -f -- "$TEST_LOG.hung-$what" "$work_dir/hung-rc"
  (
    RUN_OUT=$work_dir/hung-out run_provision "$stage" "$@"
    printf '%s\n' "$rc" >"$work_dir/hung-rc"
  ) &
  hung_run=$!
  # The run reaches its hang, and system-unit notes its main PID, in either order.
  main_pid=''
  for _ in {1..300}; do
    main_pid=$(sed -n 's/^MainPID=//p' "$system_units/ghost-wispr-provision.service" 2>/dev/null) || main_pid=
    [[ ! -s $TEST_LOG.hung-$what || -z $main_pid ]] || break
    sleep 0.1
  done
  [[ -s $TEST_LOG.hung-$what ]] || fail "control: the run never reached its $what: $(cat -- "$work_dir/hung-out" 2>/dev/null)"
  hung_pid=$(<"$TEST_LOG.hung-$what")
  if [[ -z $main_pid ]] || ! kill -0 "$main_pid" 2>/dev/null; then
    fail "control: the run's unit has no main process while its $what hangs"
  fi
}
# expect_contender_refused WHAT UNIT MAIN: a run while UNIT is active with the main PID MAIN fails,
# names UNIT, the time it became active and MAIN, the command that ends a run, says that an SSH
# session that ends does not end it, and starts no unit.
expect_contender_refused() {
  local since units_before
  since=$(sed -n 's/^ActiveEnterTimestamp=//p' "$system_units/$2.service")
  units_before=$(grep -c . "$TEST_LOG.provision-units" 2>/dev/null || true)
  run_provision "$stage" --key
  expect_refused "$1: a second run" "another provisioning run is going on: $2.service is active since $since, main PID $3"
  said 'sudo systemctl stop ghost-wispr-provision ghost-wispr-provision-join' \
    || fail "$1: the second run did not name the command that ends a run: $(<"$work_dir/out")"
  said 'An SSH session that ends does not end a run' || fail "$1: the second run did not say that an SSH drop does not end a run: $(<"$work_dir/out")"
  said 'nothing was changed' || fail "$1: the second run did not say it changed nothing: $(<"$work_dir/out")"
  [[ $(grep -c . "$TEST_LOG.provision-units" 2>/dev/null || true) == "$units_before" ]] \
    || fail "$1: the second run started a unit: $(<"$TEST_LOG.provision-units")"
}
# expect_run_ended WHAT RC: the hung run ended with the exit code RC, and 0.5 s later its unit is
# not active, no process of it is left, WHAT's among them, and a new run is not refused.
expect_run_ended() {
  wait "$hung_run" || true
  [[ $(cat -- "$work_dir/hung-rc" 2>/dev/null) == "$2" ]] \
    || fail "$1: the run ended $(cat -- "$work_dir/hung-rc" 2>/dev/null), want $2: $(cat -- "$work_dir/hung-out")"
  sleep 0.5
  [[ $("$bin/systemctl" show ghost-wispr-provision.service | sed -n 's/^ActiveState=//p') == inactive ]] \
    || fail "$1: the run's unit is active 0.5 s after the run ended"
  ! "$bin/session-signal" 0 "$main_pid" \
    || fail "$1: processes of the run are left 0.5 s after it ended: $(ps -eo pid=,sid=,args= | awk -v s="$main_pid" '$2 == s')"
  ! kill -0 "$hung_pid" 2>/dev/null || fail "$1: its hung $1, PID $hung_pid, is left 0.5 s after the run ended"
  run_provision "$stage" --key
  ! said 'another provisioning run is going on' || fail "$1: the run after it was refused: $(<"$work_dir/out")"
  said 'nothing was changed. A new key needs a new certificate request' \
    || fail "control: $1: the run after it did not reach provision.sh --key's own check: $(<"$work_dir/out")"
}
# Sol's table, row by row: a run that hangs in each command, stopped by the command the runbook
# gives. Each run ends 143, which no clean SIGTERM end gives. Breaks they catch: a run outside a
# unit, which no second run sees and whose children outlive its stop; and one with no SIGTERM trap,
# whose stop reads as a success.
for row in 'manager read|TEST_MANAGER_ENV_HANG|show-environment|' 'groups pipeline|TEST_ID_HANG|id|' \
  'manifest read|TEST_JQ_HANG|jq|' 'local install|TEST_INSTALL_HANG|install|' "key's openssl|TEST_OPENSSL_HANG|openssl|--key"; do
  IFS='|' read -r what setting command argument <<<"$row"
  new_pi
  if [[ $argument == --key ]]; then
    rm -f -- "$key"
  fi
  export "$setting=1"
  start_hung_run "$command" ${argument:+"$argument"}
  unset "$setting"
  expect_contender_refused "a hung $what" ghost-wispr-provision "$main_pid"
  "$bin/systemctl" stop ghost-wispr-provision ghost-wispr-provision-join
  printf 'the key\n' >"$key"
  expect_run_ended "$command" 143
done
# SIGHUP, which systemctl kill --signal=HUP sends to every process of the unit, ends a run 129.
new_pi
export TEST_MANAGER_ENV_HANG=1
start_hung_run show-environment
unset TEST_MANAGER_ENV_HANG
"$bin/systemctl" kill --signal=HUP ghost-wispr-provision
expect_run_ended show-environment 129
# The run's main process killed by its exact PID while the second tailscale read hangs, in a bound
# of 30 s: the read and the rest of the run end with it, 0.5 s later.
new_pi
export TEST_SELF_STATUS_HANG_FROM=2
CALL_TIMEOUT=30 start_hung_run self
unset TEST_SELF_STATUS_HANG_FROM
expect_contender_refused 'a hung second tailscale read' ghost-wispr-provision "$main_pid"
kill -KILL "$main_pid"
expect_run_ended self 255
# The join of an earlier run still active: a run fails, names the join, and changes nothing. The
# join here is a sleep, noted as the unit's main process.
new_pi
"$real_sleep" 600 &
join_main=$!
printf 'ActiveState=active\nActiveEnterTimestamp=Thu 2026-11-27 13:00:00 UTC\nMainPID=%s\n' "$join_main" \
  >"$system_units/ghost-wispr-provision-join.service"
cp -- "$renamed" "$TEST_SERVE_STATE"
expect_contender_refused 'an active join' ghost-wispr-provision-join "$join_main"
cmp -s -- "$renamed" "$TEST_SERVE_STATE" || fail "a run while a join is active changed Serve"
kill "$join_main"
wait "$join_main" 2>/dev/null || true
rm -f -- "$system_units/ghost-wispr-provision-join.service"

# The handoff (GPT-6.1 Sol's review of #203, round 6): a run reads both units as inactive, then
# another run takes the run's name, starts its join and ends, and the first run's unit starts while
# that join is active. The run checks the join again in its own unit, before any mode changes a
# file, and refuses with the whole message; here its --key would create a key. Break it catches: a
# run that checks the join only before its unit starts.
# hold_start: provision.sh --key runs in the background, held after its checks, before its unit
# starts; held_run is the job.
hold_start() {
  rm -f -- "$TEST_LOG.start-held"
  : >"$work_dir/start-hold"
  (
    TEST_PROVISION_START_HOLD=$work_dir/start-hold RUN_OUT=$work_dir/held-out run_provision "$stage" --key
    printf '%s\n' "$rc" >"$work_dir/held-rc"
  ) &
  held_run=$!
  for _ in {1..300}; do
    [[ ! -f $TEST_LOG.start-held ]] || break
    sleep 0.1
  done
  [[ -f $TEST_LOG.start-held ]] || fail "control: the run never reached the start of its unit: $(cat -- "$work_dir/held-out" 2>/dev/null)"
}
new_pi
rm -f -- "$key"
hold_start
"$real_sleep" 600 &
join_main=$!
printf 'ActiveState=active\nActiveEnterTimestamp=Thu 2026-11-27 14:00:00 UTC\nMainPID=%s\n' "$join_main" \
  >"$system_units/ghost-wispr-provision-join.service"
rm -f -- "$work_dir/start-hold"
wait "$held_run" || true
[[ $(cat -- "$work_dir/held-rc") == 1 ]] || fail "a run whose unit started while a join is active ended $(cat -- "$work_dir/held-rc"): $(<"$work_dir/held-out")"
grep -Fq "another provisioning run is going on: ghost-wispr-provision-join.service is active since Thu 2026-11-27 14:00:00 UTC, main PID $join_main; nothing was changed." "$work_dir/held-out" \
  || fail "a run whose unit started while a join is active did not refuse with the whole message: $(<"$work_dir/held-out")"
grep -Fq 'sudo systemctl stop ghost-wispr-provision ghost-wispr-provision-join' "$work_dir/held-out" \
  || fail "the in-unit refusal did not name the stop command: $(<"$work_dir/held-out")"
[[ ! -e $key ]] || fail "a run whose unit started while a join is active created a key"
kill "$join_main"
wait "$join_main" 2>/dev/null || true
rm -f -- "$system_units/ghost-wispr-provision-join.service"
# The loser of two starts at once (Sol's round 6): a run that passed its checks finds the run's name
# taken when its unit starts. It refuses with the whole message, not systemd's bare line. Break it
# catches: a run that gives the person systemd-run's own error.
new_pi
hold_start
"$real_sleep" 600 &
other_main=$!
printf 'ActiveState=active\nActiveEnterTimestamp=Thu 2026-11-27 14:01:00 UTC\nMainPID=%s\n' "$other_main" \
  >"$system_units/ghost-wispr-provision.service"
rm -f -- "$work_dir/start-hold"
wait "$held_run" || true
[[ $(cat -- "$work_dir/held-rc") == 1 ]] || fail "the loser of two starts ended $(cat -- "$work_dir/held-rc"): $(<"$work_dir/held-out")"
grep -Fq "another provisioning run is going on: ghost-wispr-provision.service is active since Thu 2026-11-27 14:01:00 UTC, main PID $other_main; nothing was changed." "$work_dir/held-out" \
  || fail "the loser of two starts did not refuse with the whole message: $(<"$work_dir/held-out")"
kill "$other_main"
wait "$other_main" 2>/dev/null || true
rm -f -- "$system_units/ghost-wispr-provision.service"
# A failed unit that systemd keeps takes its name (Sol's round 6): the run prints why it failed,
# its ActiveState, Result and ExecMainStatus, and the command that shows its journal, but never the
# journal's lines (Sol's review of #208): a join's journal holds tailscale up's lines, its login URL
# among them, and a run's output can be captured or shared. Then it resets the unit, says so, and
# goes on. Breaks they catch: a run that leaves a kept failed unit, whose start then fails; one that
# resets it with no word of why it failed; and one that prints the journal's lines.
new_pi
printf 'ActiveState=failed\nActiveEnterTimestamp=Thu 2026-11-27 14:02:00 UTC\nMainPID=0\nResult=exit-code\nExecMainStatus=42\n' \
  >"$system_units/ghost-wispr-provision.service"
printf 'ActiveState=failed\nActiveEnterTimestamp=Thu 2026-11-27 14:03:00 UTC\nMainPID=0\nResult=timeout\nExecMainStatus=0\n' \
  >"$system_units/ghost-wispr-provision-join.service"
for kept in ghost-wispr-provision ghost-wispr-provision-join; do
  {
    printf 'To authenticate, visit:\n'
    printf '\thttps://login.tailscale.com/a/dummy-login-canary-%s\n' "$kept"
    printf 'auth key: dummy-auth-canary-%s\n' "$kept"
  } >"$TEST_LOG.unit-journal-$kept"
  # The control: the command that the run names shows the planted lines.
  planted=$(PATH="$bin:$PATH" sudo journalctl -u "$kept.service" -n 20 2>/dev/null)
  [[ $planted == *"dummy-login-canary-$kept"* && $planted == *"dummy-auth-canary-$kept"* ]] \
    || fail "control: sudo journalctl -u $kept.service -n 20 does not show the planted journal: $planted"
done
grep -Eq '^sudo journalctl -u ghost-wispr-provision-join' "$TEST_LOG" || fail "control: a journal read is not logged: $(<"$TEST_LOG")"
# The log starts empty again, so a journal read in it is the run's.
: >"$TEST_LOG"
run_provision "$stage" --key
for entry in 'ghost-wispr-provision exit-code 42' 'ghost-wispr-provision-join timeout 0'; do
  read -r kept kept_result kept_status <<<"$entry"
  said "ghost-wispr provision: reset the failed unit $kept.service, which a run that failed left" \
    || fail "a run did not reset and name the kept failed unit $kept: $(<"$work_dir/out")"
  status_line="ghost-wispr provision: $kept.service failed: ActiveState=failed, Result=$kept_result, ExecMainStatus=$kept_status; its journal, which a reset leaves, shows why: sudo journalctl -u $kept.service -n 20"
  said "$status_line" || fail "a run did not print the state and journal command of the kept failed unit $kept: $(<"$work_dir/out")"
  status_at=$(grep -n -F -x -- "$status_line" "$work_dir/out" | head -n1 | cut -d: -f1)
  reset_at=$(grep -n -F "reset the failed unit $kept.service" "$work_dir/out" | head -n1 | cut -d: -f1)
  ((status_at < reset_at)) || fail "a run printed the state of the failed unit $kept after its reset: $(<"$work_dir/out")"
done
! grep -q canary "$work_dir/out" || fail "a run printed a failed unit's journal, a login URL among it: $(<"$work_dir/out")"
! grep -q 'journalctl -u ghost-wispr-provision' "$TEST_LOG" || fail "a run read a failed unit's journal: $(<"$TEST_LOG")"
said 'nothing was changed. A new key needs a new certificate request' \
  || fail "a run after a kept failed unit did not reach provision.sh --key's own check: $(<"$work_dir/out")"
rm -f -- "$TEST_LOG".unit-journal-*
# The caller killed by its exact PID while its run's unit runs (Sol's review of #203, round 7): it
# removes its start marker, and ends 143. The run's unit runs on, as a lost SSH session leaves it.
# Break it catches: a caller with no trap, whose marker stays in its TMPDIR.
new_pi
caller_tmp=$work_dir/caller-tmp
rm -rf -- "$caller_tmp"
mkdir -p -- "$caller_tmp"
rm -f -- "$TEST_LOG.hung-show-environment" "$work_dir/caller-rc"
export TEST_MANAGER_ENV_HANG=1
(
  TMPDIR=$caller_tmp RUN_OUT=$work_dir/caller-out run_provision "$stage"
  printf '%s\n' "$rc" >"$work_dir/caller-rc"
) &
caller_job=$!
unset TEST_MANAGER_ENV_HANG
for _ in {1..300}; do
  [[ ! -s $TEST_LOG.hung-show-environment ]] || break
  sleep 0.1
done
[[ -s $TEST_LOG.hung-show-environment ]] || fail "control: the caller's run never reached its manager read: $(cat -- "$work_dir/caller-out" 2>/dev/null)"
# The marker is the file the unit names: the fakes' own temporary files share the caller's TMPDIR.
marker=$(tail -n 1 "$TEST_LOG.provision-units" | sed -n 's/.* --setenv=GHOST_WISPR_PROVISION_STARTED=\([^ ]*\) .*/\1/p')
[[ $marker == "$caller_tmp"/* && -s $marker ]] || fail "control: the caller has no start marker its run marked in $caller_tmp: ${marker:-none}"
caller_pid=$(ps -eo pid=,ppid=,args= | awk -v p="$caller_job" '$2 == p && /provision\.sh/ { print $1 }')
[[ $caller_pid =~ ^[0-9]+$ ]] || fail "control: no caller process of the run: ${caller_pid:-none}"
kill -TERM "$caller_pid"
wait "$caller_job" || true
[[ $(cat -- "$work_dir/caller-rc" 2>/dev/null) == 143 ]] || fail "the killed caller ended $(cat -- "$work_dir/caller-rc" 2>/dev/null), want 143"
# The unit is stopped first, so a case that fails leaves no run behind; the stopped run makes no
# marker in place of the one the caller removed.
"$bin/systemctl" stop ghost-wispr-provision ghost-wispr-provision-join
[[ ! -e $marker ]] || fail "the killed caller left its start marker, or its stopped run made it again: $marker"
# The caller killed before its unit enters provision.sh (GPT-6.1 Sol's review of #208): the unit
# reaches its own work and makes no file in place of the empty marker the caller removed. Break it
# catches: a marker write that creates the file, which the killed-after-start case above cannot see.
new_pi
mkdir -p -- "$caller_tmp"
: >"$work_dir/start-hold"
rm -f -- "$work_dir/early-caller-rc" "$TEST_LOG.hung-show-environment" "$TEST_LOG.start-held"
(
  TEST_PROVISION_START_HOLD=$work_dir/start-hold TEST_MANAGER_ENV_HANG=1 \
    TMPDIR=$caller_tmp RUN_OUT=$work_dir/early-caller-out run_provision "$stage"
  printf '%s\n' "$rc" >"$work_dir/early-caller-rc"
) &
caller_job=$!
for _ in {1..300}; do
  [[ ! -f $TEST_LOG.start-held ]] || break
  sleep 0.1
done
[[ -f $TEST_LOG.start-held ]] || fail "control: the early caller never reached the held unit start"
marker=$(tail -n 1 "$TEST_LOG.provision-units" | sed -n 's/.* --setenv=GHOST_WISPR_PROVISION_STARTED=\([^ ]*\) .*/\1/p')
[[ $marker == "$caller_tmp"/* && -f $marker && ! -s $marker ]] \
  || fail "control: the early caller has no empty start marker: ${marker:-none}"
caller_pid=$(ps -eo pid=,ppid=,args= | awk -v p="$caller_job" '$2 == p && /provision\.sh/ { print $1 }')
[[ $caller_pid =~ ^[0-9]+$ ]] || fail "control: no early caller process: ${caller_pid:-none}"
kill -TERM "$caller_pid"
wait "$caller_job" || true
[[ $(cat -- "$work_dir/early-caller-rc" 2>/dev/null) == 143 ]] || fail "the early killed caller did not exit 143"
[[ ! -e $marker ]] || fail "the early killed caller left its empty marker: $marker"
rm -f -- "$work_dir/start-hold"
for _ in {1..300}; do
  [[ ! -s $TEST_LOG.hung-show-environment ]] || break
  sleep 0.1
done
reached_work=false
[[ ! -s $TEST_LOG.hung-show-environment ]] || reached_work=true
recreated=false
[[ ! -e $marker ]] || recreated=true
"$bin/systemctl" stop ghost-wispr-provision ghost-wispr-provision-join
[[ $reached_work == true ]] || fail "control: the orphaned unit never reached its manager read"
[[ $recreated == false && ! -e $marker ]] || fail "the unit recreated the marker removed before its start: $marker"
# Credentials in the caller's environment stay out of the unit's settings, which any local user can
# read (systemctl show -p Environment; Sol's round 6): only PATH and the provisioning settings go.
# Break it catches: a run that forwards every GHOST_WISPR_ variable.
new_pi
# The two credential names the recorder's deployment exports, each given a dummy value.
credential_names=(GHOST_WISPR_DISPATCH_TOKEN GHOST_WISPR_DEEPGRAM_API_KEY)
(
  export "${credential_names[0]}=dummy-dispatch-canary" "${credential_names[1]}=dummy-deepgram-canary"
  run_provision "$stage" --key
)
unit_line=$(tail -n 1 "$TEST_LOG.provision-units")
[[ $unit_line != *canary* ]] || fail "the run's unit carries a credential of the caller's environment: $unit_line"
[[ $unit_line == *"--setenv=GHOST_WISPR_DEPLOY_DIR=$deploy "* ]] || fail "control: the run's unit lost a provisioning setting: $unit_line"

begin serve
# Serve that is serve.conf's already for the device's name is left as it is: a reset would stop the
# page for a moment for nothing. The control of the cases above.
new_pi
printf '%s\n' "$want_serve" >"$TEST_SERVE_STATE"
run_provision "$stage"
expect_ran "Serve that is serve.conf's already"
# The join's command, which the fake sudo logs whole with systemd-run, holds the calls as text: the
# check reads the calls that ran.
no_serve_change "Serve that was serve.conf's already"
said "Tailscale Serve is serve.conf's already for ghost-wispr.example-tailnet.ts.net" \
  || fail "provision.sh did not say Serve was serve.conf's already: $(<"$work_dir/out")"
rm -rf -- "$work_dir/two-ports-stage"
cp -a -- "$stage" "$work_dir/two-ports-stage"
printf '%s\n' '# The page, and a second port.' '443 http://127.0.0.1:8080' '8443 http://127.0.0.1:8081' >"$work_dir/serve.conf"
restage "$work_dir/two-ports-stage" serve.conf "$work_dir/serve.conf"
new_pi
run_provision "$work_dir/two-ports-stage"
expect_ran 'serve.conf with two lines'
[[ $(serve_now) == $'443 http://127.0.0.1:8080\n8443 http://127.0.0.1:8081' ]] \
  || fail "Serve is [$(serve_now | paste -sd ';' -)], want both lines of serve.conf"
join_command=$(<"$TEST_LOG.join")
[[ $join_command =~ /bin/sh\ $join/$uuid_re/serve-apply\ $status_url\ 443\ http://127\.0\.0\.1:8080\ 8443\ http://127\.0\.0\.1:8081\ \|\|\ rc=\$\?\; ]] \
  || fail "the join does not run the Serve apply on each line: $join_command"
new_pi
TEST_SERVE_STATUS_EXIT=1 run_provision "$stage"
expect_refused 'an unreadable Serve setting' 'tailscale serve status'
[[ ! -e $TEST_LOG.join ]] || fail 'provision.sh started the join although it could not read Serve'
no_serve_change 'an unreadable Serve setting'
new_pi
TEST_SELF_STATUS_EXIT=1 run_provision "$stage"
expect_refused "an unreadable tailnet name" 'tailscale status --self --json'
[[ ! -e $TEST_LOG.join ]] || fail "provision.sh started the join although it could not read the device's name"
no_serve_change 'an unreadable tailnet name'

# A busy recorder (GPT-6.1 Sol's review of #203 at 79181fbd, P1): a reset of Serve during a meeting
# cuts the page and /call, and an update that finds the recorder busy exits 0. So the Serve apply
# reads the recorder's status immediately before its reset, and refuses with exit 75, changing
# nothing in Serve, while the recorder records a session or holds a call whose state is not none.
# Sol's two cases, with the real launcher and update.sh: the update leaves the release in place and
# exits 0. Break it catches: a provision.sh that resets Serve on the update's exit 0.
for busy in 'active session|{"active_session_id":"meeting-123","paused":false,"capture_state":"recording"}' \
  'call live|{"active_session_id":"","paused":false,"capture_state":"idle","call":{"state":"live"}}'; do
  reason=${busy%%|*}
  new_pi
  real_provision a
  expect_ran "release a on a new Pi, before the recorder holds $reason"
  cp -- "$renamed" "$TEST_SERVE_STATE"
  printf '%s\n' "${busy#*|}" >"$state/status.json"
  real_provision a
  expect_busy "a recorder that holds $reason" "$reason"
  update_journaled "ghost-wispr update: $reason; leaving the current release in place" \
    || fail "control: the update did not find the recorder holding $reason: $(<"$work_dir/journal")"
  said 'nothing in Serve was changed' || fail "a recorder that holds $reason: provision.sh did not say Serve is unchanged: $(<"$work_dir/out")"
  cmp -s -- "$renamed" "$TEST_SERVE_STATE" || fail "provision.sh changed Serve while the recorder held $reason: $(<"$TEST_SERVE_STATE")"
  no_serve_change "a recorder that holds $reason"
done
# The recorder becomes busy after the update ended, which found it free: the read immediately before
# the reset finds the session. Break it catches: a provision.sh that reads the status before the
# update, or takes the update's reading.
new_pi
real_provision a
expect_ran 'release a on a new Pi, before the recorder becomes busy after the update'
cp -- "$renamed" "$TEST_SERVE_STATE"
TEST_BUSY_AFTER_UPDATE='{"active_session_id":"meeting-456","paused":false,"capture_state":"recording"}' real_provision a
expect_busy 'a recorder that became busy after the update' 'active session'
update_journaled "ghost-wispr update: already current at commit $commit_a" \
  || fail "control: the update did not find the recorder free: $(<"$work_dir/journal")"
cmp -s -- "$renamed" "$TEST_SERVE_STATE" || fail "provision.sh changed Serve while the recorder became busy: $(<"$TEST_SERVE_STATE")"
no_serve_change 'a recorder that became busy after the update'
# A Serve whose handlers hold text someone set (GPT-6.1 Sol's review of #208, round 3): a Text
# body, a redirect and a proxy target, each with a canary. The run names each port, path and kind
# of handler and the command that shows the whole setting, and prints none of the three, on the
# busy recorder's refusal (exit 75, Sol's reproduction) as on the reset and apply. The control:
# Tailscale's answer, which the run reads, holds them. Break it catches: a run that prints Serve's
# lines as serve_lines_from_status reads them, values and all.
text_serve='{"TCP":{"443":{"HTTPS":true},"8443":{"HTTPS":true}},"Web":{"ghost-wispr.example-tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:9/dummy-serve-proxy-canary"},"/note":{"Text":"dummy-serve-text-canary"}}},"ghost-wispr.example-tailnet.ts.net:8443":{"Handlers":{"/":{"Redirect":"https://example.test/dummy-serve-redirect-canary"}}}}}'
for recorder in busy free; do
  new_pi
  printf '%s\n' "$text_serve" >"$TEST_SERVE_STATE"
  answer=$(PATH="$bin:$PATH" tailscale serve status --json)
  [[ $(grep -o 'dummy-serve-[a-z]*-canary' <<<"$answer" | LC_ALL=C sort | paste -sd ' ') == 'dummy-serve-proxy-canary dummy-serve-redirect-canary dummy-serve-text-canary' ]] \
    || fail "control: Tailscale's answer does not hold the three canaries: $answer"
  : >"$TEST_LOG"
  if [[ $recorder == busy ]]; then
    : >"$state/active"
    printf '%s\n' '{"active_session_id":"meeting-789","paused":false,"capture_state":"recording"}' >"$state/status.json"
    run_provision "$stage"
    expect_busy 'a busy recorder and Serve handlers that hold text' 'active session'
  else
    TEST_SELF_STATUS=$joined_status run_provision "$stage"
    expect_ran 'Serve handlers that hold text'
    serve_is 'Serve handlers that hold text' "$want_serve"
  fi
  ! grep -q 'dummy-serve-[a-z]*-canary' "$work_dir/out" \
    || fail "a run printed what a Serve handler holds ($recorder recorder): $(<"$work_dir/out")"
  for words in '443 "/" proxy;443 "/note" text;8443 "/" redirect' 'read the whole setting with: sudo tailscale serve status'; do
    said "$words" || fail "the run ($recorder recorder) did not say '$words': $(<"$work_dir/out")"
  done
done
# A running recorder whose status cannot be read: an answer that is not its status, and a read that
# does not end in time. Its state is unknown, so the apply refuses. Break it catches: an apply that
# takes no status for a free recorder.
for unreadable in 'an answer that is not a status' 'a read that does not end in time'; do
  new_pi
  cp -- "$renamed" "$TEST_SERVE_STATE"
  : >"$state/active"
  if [[ $unreadable == 'an answer that is not a status' ]]; then
    printf 'not a status\n' >"$state/status.json"
    run_provision "$stage"
  else
    TEST_STATUS_CURL_EXIT=28 run_provision "$stage"
  fi
  expect_busy "a running recorder with $unreadable" 'ghost-wispr.service is active, and /api/status gave no status'
  cmp -s -- "$renamed" "$TEST_SERVE_STATE" || fail "provision.sh changed Serve with $unreadable: $(<"$TEST_SERVE_STATE")"
  no_serve_change "a running recorder with $unreadable"
  [[ ! -e $TEST_LOG.join ]] || fail "provision.sh started the join with $unreadable"
done
# No status, and no confirmed stopped recorder (Sol's review of #203, round 3): the recorder gives
# no status, and its manager does not answer within the call bound, answers nothing, or answers a
# state other than inactive. Only "inactive" lets the reset go on, as in the rename case above; any
# other answer refuses with exit 75, names the reason, and changes nothing. Sol's reproduction is
# the manager that hangs: the reset went on after 10 s, like the inactive control. Breaks they catch:
# an apply that takes a timed-out, failed or other answer for a stopped recorder.
for manager in 'a manager that does not answer|TEST_SERVICE_STATE_HANG=1|the state of ghost-wispr.service did not come within 5 s' \
  'a manager that prints inactive and then does not end|TEST_SERVICE_STATE=inactive TEST_SERVICE_STATE_HANG=1|the state of ghost-wispr.service did not come within 5 s' \
  'a manager read that fails|TEST_SERVICE_STATE_EXIT=1|the state of ghost-wispr.service could not be read (systemctl exit 1)' \
  'a manager read that prints inactive and fails|TEST_SERVICE_STATE=inactive TEST_SERVICE_STATE_EXIT=1|the state of ghost-wispr.service could not be read (systemctl exit 1)' \
  'a recorder that is starting|TEST_SERVICE_STATE=activating|ghost-wispr.service is activating'; do
  IFS='|' read -r what settings reason <<<"$manager"
  new_pi
  cp -- "$renamed" "$TEST_SERVE_STATE"
  for setting in $settings; do
    export "${setting?}"
  done
  run_provision "$stage"
  for setting in $settings; do
    unset "${setting%%=*}"
  done
  expect_busy "$what" "$reason, and /api/status gave no status"
  cmp -s -- "$renamed" "$TEST_SERVE_STATE" || fail "$what: provision.sh changed Serve: $(<"$TEST_SERVE_STATE")"
  no_serve_change "$what"
done

# An apply cut short (Sol's review of #203, "Reset scope and interrupted-run recovery"). Sol's case:
# provision.sh is killed, by its exact PID, right after the reset. The reset and the apply run in a
# unit of their own, which the kill does not stop, so Serve is serve.conf's again with no person.
# Break it catches: a provision.sh that resets and applies Serve itself, where the kill leaves {}.
new_pi
cp -- "$renamed" "$TEST_SERVE_STATE"
TEST_KILL_AFTER_RESET=1 run_provision "$stage"
((rc == 255)) || fail "control: provision.sh was not killed after the reset (exit $rc): $(<"$work_dir/out")"
for _ in {1..100}; do
  [[ ! -f $TEST_LOG.serve-unit-done ]] || break
  sleep 0.1
done
serve_is 'provision.sh killed right after the reset' "$want_serve"
# A tailscale serve call that fails once after the reset: the apply applies serve.conf again, and
# Serve is serve.conf's, with no person. Break it catches: an apply that stops at the first failure.
new_pi
cp -- "$renamed" "$TEST_SERVE_STATE"
TEST_SERVE_FAIL_TIMES=1 run_provision "$stage"
expect_ran 'a Serve call that fails once after the reset'
serve_is 'a Serve call that fails once after the reset' "$want_serve"
serve_journaled 'ghost-wispr serve: a tailscale serve call failed or did not end within 5 s after the reset; applying serve.conf again (try 2 of 4)' \
  || fail "the apply did not say it applied serve.conf again: $(cat -- "$TEST_LOG.serve-journal" 2>/dev/null)"
# A tailscale serve call that never ends after a reset that did (Sol's review of #203, round 2: the
# first apply hung, the try did not end, and provision.sh waited for good): each call ends after
# 5 s, here, and its failure takes a try. Break it catches: a call with no bound, which the unit's
# RuntimeMaxSec then ends after 106 s, with Serve {}.
new_pi
cp -- "$renamed" "$TEST_SERVE_STATE"
TEST_SERVE_HANG_TIMES=1 run_provision "$stage"
expect_ran 'a Serve call that never ends after the reset'
serve_is 'a Serve call that never ends after the reset' "$want_serve"
serve_journaled 'did not end within 5 s after the reset; applying serve.conf again (try 2 of 4)' \
  || fail "the apply did not say a call did not end and that it applied serve.conf again: $(cat -- "$TEST_LOG.serve-journal" 2>/dev/null)"
# A node that Tailscale logs out during the apply (GPT-6.1 Sol's review of #208, round 2, with
# Tailscale 1.104.4): each tailscale serve --bg after the reset prints "Logged out." and the login
# URL, and fails. The run says that the apply failed, its exit and the command that reads its
# journal, and prints no line of that journal. Break it catches: a run that copies its Serve unit's
# lines into its own output, as the run did four times with the URL in Sol's reproduction.
new_pi
login_url=https://login.tailscale.com/a/dummy-serve-login-canary
TEST_SERVE_NEEDS_LOGIN=1 TEST_SERVE_LOGIN_URL=$login_url run_provision "$stage"
[[ $(grep -c -F "Log in at: $login_url" "$TEST_LOG.serve-journal" 2>/dev/null) == 4 ]] \
  || fail "control: the Serve unit's journal does not hold the login URL of 4 tries: $(cat -- "$TEST_LOG.serve-journal" 2>/dev/null)"
! grep -Eq 'dummy-serve-login-canary|Log in at|Logged out' "$work_dir/out" \
  || fail "a run printed the login URL of a node logged out during the Serve apply: $(<"$work_dir/out")"
expect_refused 'a node logged out during the Serve apply' "Serve is now [none], so the page is not served: run the release's ./provision.sh again"
grep -Eq "^ghost-wispr provision: ghost-wispr-serve-$uuid_re\.service, the Serve apply, failed \(exit 1\); read its lines, which can hold a tailscale login URL, with: sudo journalctl -u ghost-wispr-serve-$uuid_re\.service$" \
  "$work_dir/out" || fail "provision.sh did not say that its Serve unit failed and name its journal: $(<"$work_dir/out")"
[[ ! -e $TEST_LOG.join ]] || fail "provision.sh started the join although the node is logged out"
# A call that fails on every try: the apply ends failed after 4 tries, and provision.sh says that the
# page is not served and what to run, and stops before the join.
new_pi
TEST_SERVE_EXIT=1 run_provision "$stage"
expect_refused 'a Serve line that tailscale refuses on every try' "Serve is now [none], so the page is not served: run the release's ./provision.sh again"
[[ $(grep -c '^tailscale serve --bg --https 443 ' "$TEST_LOG") == 4 ]] \
  || fail "the apply tried serve.conf's line $(grep -c '^tailscale serve --bg --https 443 ' "$TEST_LOG") times, want 4"
[[ ! -e $TEST_LOG.join ]] || fail "provision.sh started the join although Serve is not serve.conf's"
# No tailscale call's output reaches a run's output (Sol's review of #208, round 2): each call prints
# a canary on stderr, the run's own reads of the node's status and of Serve, and its Serve unit's
# reset and apply. Break it catches: a run that passes a tailscale call's stderr through.
new_pi
cp -- "$renamed" "$TEST_SERVE_STATE"
TEST_SELF_STATUS=$joined_status TEST_TAILSCALE_STDERR=tailscale-stderr-canary run_provision "$stage"
expect_ran 'tailscale calls that print on stderr'
for call in 'tailscale status --self --json' 'tailscale serve status --json' 'tailscale serve reset'; do
  logged "$call" || fail "control: the run made no call '$call': $(<"$TEST_LOG")"
done
serve_journaled tailscale-stderr-canary || fail "control: the Serve unit's journal does not hold the canary: $(cat -- "$TEST_LOG.serve-journal" 2>/dev/null)"
! said tailscale-stderr-canary || fail "a run printed a tailscale call's stderr: $(<"$work_dir/out")"

# ---------------------------------------------------------------------------------------------------
# update-fails: when the update fails, provision.sh says so and names the command that reads that
# run's lines from the journal, prints none of them, and fails, before it enables the recorder,
# touches Serve or joins.
begin update-fails
new_pi
printf '%s\n' 'ghost-wispr launcher: invocation test-invocation trigger none at none' \
  'ghost-wispr update: could not read the latest release from https://api.github.com/repos/sjawhar/ghost-wispr/releases/latest' \
  >"$work_dir/journal"
TEST_UPDATE_EXIT=1 TEST_JOURNAL=$work_dir/journal run_provision "$stage"
expect_refused 'a failed update' "the nightly update failed (systemctl --user start ghost-wispr-update.service exited 1); read this run's lines with: sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr-update.service --since=@"
! said 'could not read the latest release' || fail "provision.sh printed the failed update's lines from its journal: $(<"$work_dir/out")"
if grep -Eq 'enable ghost-wispr\.service|tailscale serve|systemd-run' "$TEST_LOG"; then
  fail "provision.sh went on after the update failed: $(<"$TEST_LOG")"
fi

# ---------------------------------------------------------------------------------------------------
# recorder-unit: the recorder's unit, which the nightly update installs. The service starts only
# once the Pi's clock is synchronized, so no session is named or stamped with the time a Pi with no
# battery-backed clock restores at boot: a user unit cannot be ordered after the system's
# time-sync.target, so the unit waits in a start step, after the network wait. Then it reads the
# secret lines of .env from Secret Manager, and goes on when that read fails (the -). Its start
# limit is longer than both waits, so a Pi whose clock never synchronizes still starts once the wait
# gives up instead of being killed and restarted for good. The paused listener's ring of room audio
# must not reach disk through a core dump or swap.
begin recorder-unit
unit="$repo_root/deploy/pi/files/ghost-wispr.service"
mapfile -t start_steps < <(grep -E '^Exec(StartPre|Start)=' "$unit")
want_steps=(ExecStartPre=/opt/ghost-wispr/wait-for-network.sh ExecStartPre=/opt/ghost-wispr/wait-for-time-sync.sh
  'ExecStartPre=-/opt/ghost-wispr/update.sh secrets' ExecStart=/opt/ghost-wispr/ghost-wispr)
[[ "${start_steps[*]}" == "${want_steps[*]}" ]] \
  || fail "ghost-wispr.service starts with [${start_steps[*]}], want [${want_steps[*]}]"
for limit in LimitCORE=0 MemorySwapMax=0; do
  grep -qx -- "$limit" "$unit" || fail "ghost-wispr.service does not set $limit"
done
network_wait=$(sed -n 's/.*GHOST_WISPR_NETWAIT_TIMEOUT:-\([0-9][0-9]*\).*/\1/p' "$repo_root/wait-for-network.sh")
sync_wait=$(sed -n 's/.*GHOST_WISPR_TIMESYNC_TIMEOUT:-\([0-9][0-9]*\).*/\1/p' "$repo_root/deploy/pi/files/wait-for-time-sync.sh")
[[ -n $network_wait && -n $sync_wait ]] || fail "cannot read the network wait ($network_wait) or the clock wait ($sync_wait)"
start_limit=$(sed -n 's/^TimeoutStartSec=//p' "$unit")
case $start_limit in
  *min) start_limit=$((${start_limit%min} * 60)) ;;
  *s) start_limit=${start_limit%s} ;;
  '') fail "ghost-wispr.service sets no TimeoutStartSec: the user manager's 90 s default is shorter than its waits" ;;
esac
# The network wait's last try can run 5 s past its limit (a 3 s connect, then a 2 s sleep).
((start_limit >= network_wait + 5 + sync_wait + 30)) \
  || fail "ghost-wispr.service's TimeoutStartSec (${start_limit}s) does not cover the network wait (${network_wait}s) and the clock wait (${sync_wait}s)"

# ---------------------------------------------------------------------------------------------------
# join: the detached join that the first run started re-authenticates the node with `tailscale up`
# and the tailnet's subnet routes off, sets Serve again, and runs the route check that provision.sh
# installed beside the token. It accepts the routes (`tailscale set --accept-routes`) only when the
# check passed. The check compares each IPv4 network of the Pi, tailscale0's excepted, with each
# peer's PrimaryRoutes: an accepted route that overlaps a network of the Pi would take the Pi's own
# traffic for that network. P2's command removes the release's directory before the join runs, and
# so does this case.
begin join
rm -rf -- "$work_dir/p2-stage"
readonly fixtures="$work_dir/fixtures"
mkdir -p "$fixtures"

# The Pi's networks, as `ip -4 -o addr` prints them: field 2 is the interface, field 4 the address
# and its prefix.
# F-ip-pi-posted: the office Pi's `ip -4 -o addr`, captured on the Pi on 2026-11-20 at 06:2xZ and
# posted on dispatch://INFRA-4587/comment/214b89f6-725d-4230-9e03-f94c8eae1187, with a neutral
# tailscale0 address.
cat >"$fixtures/F-ip-pi-posted" <<'EOF'
1: lo    inet 127.0.0.1/8 scope host lo
3: wlan0    inet 192.168.1.136/24 brd 192.168.1.255 scope global dynamic noprefixroute wlan0
4: tailscale0    inet 100.64.0.2/32 scope global tailscale0
EOF
# F-ip-pi: the same lines in the form iproute2 prints with -o for a real kernel, which always sends
# the address's lifetimes: the posted reading was cut at the `\` that comes before them (iproute2
# 6.15.0, ip/ipaddress.c:1674-1684 and ip/ip.c:302).
cat >"$fixtures/F-ip-pi" <<'EOF'
1: lo    inet 127.0.0.1/8 scope host lo\       valid_lft forever preferred_lft forever
3: wlan0    inet 192.168.1.136/24 brd 192.168.1.255 scope global dynamic noprefixroute wlan0\       valid_lft 85520sec preferred_lft 85520sec
4: tailscale0    inet 100.64.0.2/32 scope global tailscale0\       valid_lft forever preferred_lft forever
EOF
# F-ip-pod: iproute2 6.15.0's `ip -4 -o addr` under gVisor, captured verbatim in INFRA-4599's pod on
# 2026-11-20: no label and no lifetimes, and each line ends in one space.
printf '%s \n' '1: lo    inet 127.0.0.1/8 scope global dynamic' '2: eth0    inet 10.1.50.246/32 scope global dynamic' \
  >"$fixtures/F-ip-pod"
# F-ip-secondary: F-ip-pi with a secondary address on wlan0, in the shape ip/ipaddress.c prints it:
# the secondary flag, then the address's label.
{
  sed -n '1,2p' "$fixtures/F-ip-pi"
  printf '%s\n' '3: wlan0    inet 10.20.0.5/24 brd 10.20.0.255 scope global secondary wlan0:1\       valid_lft forever preferred_lft forever'
  sed -n '3p' "$fixtures/F-ip-pi"
} >"$fixtures/F-ip-secondary"
# F-ip-ptp: F-ip-pi with a point-to-point address, in the form ip/ipaddress.c prints when the local
# address and the peer address differ: field 4 is the local address, with no prefix.
{
  cat -- "$fixtures/F-ip-pi"
  printf '%s\n' '5: wg0    inet 10.0.0.1 peer 10.0.0.2/32 scope global wg0\       valid_lft forever preferred_lft forever'
} >"$fixtures/F-ip-ptp"
# F-ip-lo-only: only the lo and tailscale0 lines of F-ip-pi. F-ip-empty: no line.
sed -n '1p;3p' "$fixtures/F-ip-pi" >"$fixtures/F-ip-lo-only"
: >"$fixtures/F-ip-empty"
# F-ip-ptp-control: F-ip-ptp with an ESC in the interface name of its wg0 line.
{
  cat -- "$fixtures/F-ip-pi"
  printf '%s\033%s\n' '5: wg' '0    inet 10.0.0.1 peer 10.0.0.2/32 scope global wg0\       valid_lft forever preferred_lft forever'
} >"$fixtures/F-ip-ptp-control"
# F-ip-control-name: F-ip-pi with an ESC in the interface name of its wlan0 line.
{
  sed -n '1p' "$fixtures/F-ip-pi"
  printf '%s\033%s\n' '3: wl' 'an0    inet 192.168.1.136/24 brd 192.168.1.255 scope global dynamic noprefixroute wlan0\       valid_lft 85520sec preferred_lft 85520sec'
  sed -n '3p' "$fixtures/F-ip-pi"
} >"$fixtures/F-ip-control-name"

# The tailnet's statuses, as `tailscale status --json` prints them.
# F-status-router: a status in the shape of Tailscale v1.104.1's ipn/ipnstate/ipnstate.go, with
# neutral names and addresses: BackendState and Self, then Peer keyed by node key (line 81), each
# peer with its HostName and DNSName (lines 242 and 246), and PrimaryRoutes only when it routes
# (line 266, omitempty). router-a routes 10.1.0.0/16, INFRA-3709's Pod range, the route that
# INFRA-4587 adds. svc-frontdoor routes a service /32 and an IPv6 /128, the shape of the
# office Pi's reading on dispatch://INFRA-4587/comment/214b89f6-725d-4230-9e03-f94c8eae1187. devbox
# routes nothing.
cat >"$fixtures/F-status-router" <<'EOF'
{
  "Version": "1.104.1",
  "BackendState": "Running",
  "TailscaleIPs": ["100.64.0.2", "fd7a:115c:a1e0::2"],
  "Self": {
    "ID": "n100",
    "PublicKey": "nodekey:0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f",
    "HostName": "ghost-wispr",
    "DNSName": "ghost-wispr.example-tailnet.ts.net.",
    "OS": "linux",
    "TailscaleIPs": ["100.64.0.2", "fd7a:115c:a1e0::2"],
    "Tags": ["tag:ghost-wispr"],
    "Online": true
  },
  "MagicDNSSuffix": "example-tailnet.ts.net",
  "Peer": {
    "nodekey:1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a": {
      "ID": "n101",
      "PublicKey": "nodekey:1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a",
      "HostName": "router-a",
      "DNSName": "router-a.example-tailnet.ts.net.",
      "OS": "linux",
      "TailscaleIPs": ["100.64.0.3", "fd7a:115c:a1e0::3"],
      "PrimaryRoutes": ["10.1.0.0/16"],
      "Online": true
    },
    "nodekey:2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b": {
      "ID": "n102",
      "PublicKey": "nodekey:2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b",
      "HostName": "svc-frontdoor",
      "DNSName": "svc-frontdoor.example-tailnet.ts.net.",
      "OS": "linux",
      "TailscaleIPs": ["100.64.0.4", "fd7a:115c:a1e0::4"],
      "PrimaryRoutes": ["100.64.10.1/32", "fd7a:115c:a1e0::a/128"],
      "Online": true
    },
    "nodekey:3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c": {
      "ID": "n103",
      "PublicKey": "nodekey:3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c",
      "HostName": "devbox",
      "DNSName": "devbox.example-tailnet.ts.net.",
      "OS": "linux",
      "TailscaleIPs": ["100.64.0.5", "fd7a:115c:a1e0::5"],
      "Online": true
    }
  }
}
EOF
# F-status-overlap: F-status-router with one more peer, office-router, which routes 192.168.0.0/16.
jq '("nodekey:" + "4d" * 32) as $key | .Peer[$key] = {ID: "n104", PublicKey: $key, HostName: "office-router",
    DNSName: "office-router.example-tailnet.ts.net.", OS: "linux", TailscaleIPs: ["100.64.0.6", "fd7a:115c:a1e0::6"],
    PrimaryRoutes: ["192.168.0.0/16"], Online: true}' "$fixtures/F-status-router" >"$fixtures/F-status-overlap"
# with_routes writes, into the fixture named first, the status fixture named third (F-status-router
# by default) with router-a's PrimaryRoutes replaced by the JSON list given second.
with_routes() {
  jq --argjson routes "$2" '(.Peer[] | select(.HostName == "router-a") | .PrimaryRoutes) = $routes' \
    "$fixtures/${3:-F-status-router}" >"$fixtures/$1"
}
# The other statuses change only the routes of F-status-router, but the last five:
# F-status-two-overlaps gives router-a of F-status-overlap a route that overlaps lo;
# F-status-peer-null has no peer yet (ipnstate.go:467-469 adds the map with the first peer);
# F-status-needs-login is a node logged out; F-status-empty and F-status-not-json are no status.
with_routes F-status-host-route '["192.168.1.10/32"]'
with_routes F-status-adjacent '["192.168.2.0/24"]'
with_routes F-status-tailscale-range '["100.64.0.0/10"]'
with_routes F-status-loopback '["127.0.0.0/8"]'
with_routes F-status-default-route '["0.0.0.0/0"]'
with_routes F-status-secondary '["10.20.0.0/16"]'
jq 'del(.Peer[].PrimaryRoutes)' "$fixtures/F-status-router" >"$fixtures/F-status-no-routes"
with_routes F-status-two-overlaps '["127.0.0.0/8"]' F-status-overlap
jq '.Peer = null' "$fixtures/F-status-router" >"$fixtures/F-status-peer-null"
jq '.BackendState = "NeedsLogin"' "$fixtures/F-status-router" >"$fixtures/F-status-needs-login"
: >"$fixtures/F-status-empty"
printf 'not json\n' >"$fixtures/F-status-not-json"
# F-status-large: F-status-router with its peers replaced by 1,000 peers, each with a long HostName
# and one /32 route in Tailscale's 100.64.0.0/10. It is more than Linux's 128 KiB limit for one
# argument, so the check reads it whole only when it does not pass the status as an argument.
# F-status-large-overlap adds a peer, office-router, which routes 192.168.0.0/16.
jq '.Peer = ([range(1000) | (10000 + . | tostring | .[1:]) as $n | {
    key: ("nodekey:" + "e" * 60 + $n),
    value: {ID: ("n2" + $n), PublicKey: ("nodekey:" + "e" * 60 + $n),
      HostName: ("peer-with-a-long-host-name-in-a-large-tailnet-" + $n),
      DNSName: ("peer-with-a-long-host-name-in-a-large-tailnet-" + $n + ".example-tailnet.ts.net."),
      OS: "linux", PrimaryRoutes: ["100.\(64 + (. / 256 | floor)).\(. % 256).1/32"], Online: true}
  }] | from_entries)' "$fixtures/F-status-router" >"$fixtures/F-status-large"
jq '("nodekey:" + "f" * 64) as $key | .Peer[$key] = {ID: "n3000", PublicKey: $key, HostName: "office-router",
    PrimaryRoutes: ["192.168.0.0/16"]}' "$fixtures/F-status-large" >"$fixtures/F-status-large-overlap"
# F-status-control-host: F-status-router with router-a's HostName holding control characters, the
# terminal escape sequence ESC ]0; that sets a window's title, ended by a BEL.
jq '(.Peer[] | select(.HostName == "router-a") | .HostName) = "router-a\u001b]0;pwned\u0007"' \
  "$fixtures/F-status-router" >"$fixtures/F-status-control-host"
# F-status-control-overlap: F-status-overlap with ESC, BEL and U+202E in office-router's HostName.
jq '(.Peer[] | select(.HostName == "office-router") | .HostName) = "office-router\u001b]0;pwned\u0007\u202e"' \
  "$fixtures/F-status-overlap" >"$fixtures/F-status-control-overlap"
# F-status-control-state: F-status-router with an ESC in its BackendState.
jq '.BackendState = "Needs\u001bLogin"' "$fixtures/F-status-router" >"$fixtures/F-status-control-state"
# F-status-control-route: F-status-router with an ESC at the end of router-a's route.
with_routes F-status-control-route '["10.1.0.0/16\u001b"]'

readonly accepted_prefix='ghost-wispr routes: no route of a peer overlaps a network of the Pi: '
readonly not_accepting="ghost-wispr routes: not accepting the tailnet's subnet routes: an accepted route would take the Pi's own traffic for that network"
readonly wlan0_overlap='wlan0 192.168.1.136/24 overlaps 192.168.0.0/16 of office-router'

# manager_expansion prints the command given as the service manager runs a systemd-run command when
# --expand-environment=no did not turn its expansion off (systemd v257, replace_env_full with no
# flags): each ${NAME} becomes the value of NAME in the environment, empty when NAME is unset, and
# each $$ becomes $. A ${ with a : before its }, and a ${ with no }, stay as written.
manager_expansion() {
  local text=$1 out='' word='' state=word char i
  for ((i = 0; i < ${#text}; i++)); do
    char=${text:i:1}
    case $state in
      word)
        word+=$char
        [[ $char != '$' ]] || state=dollar
        ;;
      dollar)
        # shellcheck disable=SC2016 # '${' is the two characters, as the manager reads them
        case $char in
          '{') out+=${word%?} word='${' state=variable ;;
          '$') out+=$word word='' state=word ;;
          *) word+=$char state=word ;;
        esac
        ;;
      variable)
        case $char in
          '}') out+=$(printenv -- "${word:2}" || true) word='' state=word ;;
          :) word+=$char state=word ;;
          *) word+=$char ;;
        esac
        ;;
    esac
  done
  printf '%s' "$out$word"
}

# prepare_join ROUTE_ALL [STATUS] readies the first run's join command to run as its unit does:
# RouteAll set to ROUTE_ALL; with STATUS, a recorder runs and answers it as its /api/status, and
# without, none runs. It starts a fresh log, and puts a token, the route check and the Serve apply
# that provision.sh installed in the run's directory that the command names, join_run_dir, because
# the command removes them. When the systemd-run line lacks --expand-environment=no, the command,
# kept in command, first gets the service manager's expansion.
prepare_join() {
  local options
  printf '%s\n' "$1" >"$TEST_ROUTE_ALL"
  [[ -f $first_join/route-overlap-check ]] \
    || fail "provision.sh installed no route check: $first_join/route-overlap-check is missing"
  [[ -f $first_join/serve-apply ]] || fail "provision.sh installed no Serve apply: $first_join/serve-apply is missing"
  command=$(<"$first_join/join")
  [[ $command =~ $join/($uuid_re)/token ]] || fail "the join's command names no run directory under $join: $command"
  join_run_dir=$join/${BASH_REMATCH[1]}
  mkdir -p -- "$join_run_dir"
  cp -- "$first_join/route-overlap-check" "$join_run_dir/route-overlap-check"
  cp -- "$first_join/serve-apply" "$join_run_dir/serve-apply"
  printf 'id-token' >"$join_run_dir/token"
  mkdir -p -- "$state"
  rm -f -- "$TEST_LOG.up-exit" "$state/active" "$state/status.json"
  if (($# > 1)); then
    : >"$state/active"
    printf '%s\n' "$2" >"$state/status.json"
  fi
  : >"$TEST_LOG"
  options=$(<"$first_join/systemd-run")
  options=${options%"$command"}
  [[ " $options " == *' --expand-environment=no '* ]] || command=$(manager_expansion "$command")
}

# join_stop_post runs the first run's join unit's ExecStopPost, as systemd runs it once the unit's
# main process has ended, whatever ended it: a normal end, a failure, a kill or RuntimeMaxSec. With
# no ExecStopPost, it runs nothing.
join_stop_post() {
  local stop_post words
  stop_post=$(sed -n 's/^--property=ExecStopPost=//p' "$first_join/systemd-run-args")
  [[ -n $stop_post ]] || return 0
  read -ra words <<<"$stop_post"
  "${words[@]}"
}

# run_join ROUTE_ALL STATUS_FIXTURE [STATUS] runs the first run's join command as its unit does, on
# F-ip-pi and the status fixture STATUS_FIXTURE, as prepare_join readies it: ended after the unit's
# RuntimeMaxSec, or after RUN_JOIN_LIMIT seconds when that is set, then its ExecStopPost. The exit
# status is kept in join_exit (124 when the limit ended it), stdout and stderr in $work_dir/join.out.
run_join() {
  local limit
  prepare_join "$1" "${@:3}"
  limit=${RUN_JOIN_LIMIT:-$(sed -n 's/^--property=RuntimeMaxSec=//p' "$first_join/systemd-run-args")}
  join_exit=0
  TEST_NETWORKS="$fixtures/F-ip-pi" TEST_STATUS=$2 PATH="$bin:$PATH" GHOST_WISPR_STATUS_URL="$status_url" \
    timeout --kill-after=1s "${limit:-infinity}" /bin/sh -c "$command" >"$work_dir/join.out" 2>&1 || join_exit=$?
  join_stop_post
  rm -f -- "$state/active" "$state/status.json"
}

# J1: no route overlaps a network of the Pi, so the join accepts the routes once the check passed.
# Its Serve apply reads the recorder's status, finds none running, resets Serve and applies
# both serve.conf lines. The join removes its run's route check, Serve apply, token and directory.
run_join false "$fixtures/F-status-router"
j1="the join did not accept the tailnet's subnet routes although no route overlaps the Pi's networks: $(<"$work_dir/join.out")"
mapfile -t calls < <(grep '^tailscale ' "$TEST_LOG")
[[ $join_exit == 0 && ${#calls[@]} == 6 && ${calls[0]} == 'tailscale up '* \
  && ${calls[1]} == 'tailscale serve reset' && ${calls[2]} == 'tailscale serve --bg --https 443 http://127.0.0.1:8080' \
  && ${calls[3]} == 'tailscale serve --bg --https 8443 http://127.0.0.1:8090' \
  && ${calls[4]} == 'tailscale status --json' && ${calls[5]} == 'tailscale set --accept-routes' ]] || fail "$j1 (calls: ${calls[*]})"
status_read=$(grep -n -F "$status_url" "$TEST_LOG" | head -n1 | cut -d: -f1)
reset_line=$(grep -n '^tailscale serve reset$' "$TEST_LOG" | head -n1 | cut -d: -f1)
[[ -n $status_read ]] && ((status_read < reset_line)) || fail "the join's Serve apply did not read the recorder's status before its reset: $(<"$TEST_LOG")"
[[ ! -e $join_run_dir ]] || fail "the join left its run's directory: $(ls -la "$join_run_dir")"
[[ $(<"$TEST_ROUTE_ALL") == true ]] || fail "$j1"
accepted=$(grep -e "^$accepted_prefix" "$work_dir/join.out") || fail "$j1"
[[ $accepted == *'wlan0 192.168.1.136/24'* && $accepted == *'10.1.0.0/16'* ]] || fail "$j1"
[[ ! -e $join_run_dir/route-overlap-check && ! -e $join_run_dir/token ]] || fail "the join left the route check or the token (J1)"

# J2: office-router's route holds wlan0's network, so the join refuses: it runs no `tailscale set`,
# leaves RouteAll false, ends failed, and names the overlap.
run_join false "$fixtures/F-status-overlap"
j2="the join accepted the tailnet's subnet routes although 192.168.0.0/16 of office-router overlaps wlan0 192.168.1.136/24"
if grep -q '^tailscale set' "$TEST_LOG" || [[ $(<"$TEST_ROUTE_ALL") != false ]]; then
  fail "$j2"
fi
[[ $join_exit != 0 ]] || fail "$j2"
grep -Fq "$wlan0_overlap" "$work_dir/join.out" || fail "the join's refusal does not name the overlap: $(<"$work_dir/join.out")"
grep -Fq "$not_accepting" "$work_dir/join.out" || fail "the join's refusal does not name the overlap: $(<"$work_dir/join.out")"

# J3: a re-join of a Pi that accepts the routes, while a route now overlaps wlan0. `tailscale up`
# turns the routes off and so passes up.go's check of settings left out, and the check keeps them
# off.
run_join true "$fixtures/F-status-overlap"
up_exit='not run'
[[ ! -f $TEST_LOG.up-exit ]] || up_exit=$(<"$TEST_LOG.up-exit")
j3="a re-join with an overlapping route left RouteAll $(<"$TEST_ROUTE_ALL") (tailscale up: $up_exit)"
[[ $(<"$TEST_ROUTE_ALL") == false ]] || fail "$j3"
[[ $up_exit == 0 ]] || fail "$j3"
if grep -q '^tailscale set' "$TEST_LOG"; then
  fail "$j3"
fi
grep -Fq "$wlan0_overlap" "$work_dir/join.out" || fail "$j3"

# J4: a re-join of a Pi that accepts the routes, while no route overlaps: the check turns them on
# again.
run_join true "$fixtures/F-status-router"
[[ $(<"$TEST_ROUTE_ALL") == true ]] || fail "a re-join with no overlapping route left RouteAll false"
grep -Fxq 'tailscale set --accept-routes' "$TEST_LOG" || fail "a re-join with no overlapping route left RouteAll false"
[[ $join_exit == 0 ]] || fail "a re-join with no overlapping route left RouteAll false"

# J5: when `tailscale up` fails, the join stops there and ends failed. It still removes the token.
TEST_UP_EXIT=1 run_join false "$fixtures/F-status-router"
if [[ $join_exit == 0 ]] || grep -q -e '^tailscale serve' -e '^tailscale status --json$' -e '^tailscale set' "$TEST_LOG"; then
  fail "the join went on after tailscale up failed: $(<"$TEST_LOG")"
fi
[[ ! -e $join_run_dir ]] || fail "the join left its run's directory after tailscale up failed (J5): $(ls -la "$join_run_dir")"

# J6: accepting the routes does not depend on Serve, so a failed `tailscale serve` still runs the
# check and accepts the routes, and the join ends failed.
TEST_SERVE_EXIT=1 run_join false "$fixtures/F-status-router"
if ! grep -Fxq 'tailscale set --accept-routes' "$TEST_LOG" || [[ $(<"$TEST_ROUTE_ALL") != true || $join_exit == 0 ]]; then
  fail "a failed tailscale serve stopped the route check, or the join reported success: $(<"$TEST_LOG")"
fi

# J7: when the check cannot read the tailnet's status, it refuses, and the join says which read failed.
TEST_STATUS_EXIT=1 run_join false "$fixtures/F-status-router"
if [[ $join_exit == 0 ]] || grep -q '^tailscale set' "$TEST_LOG" || [[ $(<"$TEST_ROUTE_ALL") != false ]] \
  || ! grep -Fq 'cannot compare' "$work_dir/join.out" || ! grep -Fq 'tailscale status' "$work_dir/join.out"; then
  fail "the join accepted routes it could not compare: $(<"$work_dir/join.out")"
fi

# J8: a failed `tailscale set` ends the join failed.
TEST_SET_EXIT=1 run_join false "$fixtures/F-status-router"
[[ $join_exit != 0 ]] || fail "the join reported success although tailscale set failed"

# J9: the join's Serve apply reads the recorder's status immediately before its reset, as
# provision.sh's does (Sol's review of #203, P1): while the recorder records a session, it resets
# and sets nothing in Serve. The route check still runs, as it does not depend on Serve, and the
# join ends failed with the apply's exit 75. Break it catches: a join that resets Serve after its
# re-authentication with no status read.
run_join false "$fixtures/F-status-router" '{"active_session_id":"meeting-789","paused":false,"capture_state":"recording"}'
j9="the join's Serve apply did not refuse a recorder that records a session: exit $join_exit: $(<"$work_dir/join.out")"
[[ $join_exit == 75 ]] || fail "$j9"
! grep -Eq '^tailscale serve (reset|--bg)' "$TEST_LOG" || fail "$j9 (calls: $(<"$TEST_LOG"))"
grep -Fxq 'tailscale set --accept-routes' "$TEST_LOG" || fail "the join's busy Serve apply stopped the route check: $(<"$TEST_LOG")"
grep -Fq 'ghost-wispr serve: active session; Serve was not reset' "$work_dir/join.out" || fail "$j9"

# J10: GPT-6.1 Sol's reproduction (review of #203, round 2, P2): a join waits in its
# re-authentication while another provisioning run starts. The join's unit is active, so the second
# run fails, names the join's unit, and changes nothing. The join then runs its own run's
# serve-apply: it ends 0, and Serve, which the re-authentication left empty, is serve.conf's. Break
# it catches: a run that removes the serve-apply of another run's join, or one that does not look
# for an active join.
printf '{}\n' >"$TEST_SERVE_STATE"
: >"$work_dir/up-hold"
prepare_join false
TEST_UP_HOLD=$work_dir/up-hold TEST_NETWORKS="$fixtures/F-ip-pi" TEST_STATUS="$fixtures/F-status-router" PATH="$bin:$PATH" \
  GHOST_WISPR_STATUS_URL="$status_url" /bin/sh -c "$command" >"$work_dir/join.out" 2>&1 &
join_pid=$!
printf 'ActiveState=active\nActiveEnterTimestamp=Thu 2026-11-27 13:01:00 UTC\nMainPID=%s\n' "$join_pid" \
  >"$system_units/ghost-wispr-provision-join.service"
for _ in {1..100}; do
  ! grep -q '^tailscale up ' "$TEST_LOG" || break
  sleep 0.1
done
run_provision "$stage"
rm -f -- "$work_dir/up-hold"
join_exit=0
wait "$join_pid" || join_exit=$?
join_stop_post
rm -f -- "$system_units/ghost-wispr-provision-join.service"
expect_refused 'a run while a join waits in its re-authentication' \
  "another provisioning run is going on: ghost-wispr-provision-join.service is active since Thu 2026-11-27 13:01:00 UTC, main PID $join_pid"
! grep -q '^sudo ' "$TEST_LOG" || fail "a run while a join is active ran sudo: $(<"$TEST_LOG")"
[[ $join_exit == 0 ]] || fail "the join that waited in its re-authentication ended $join_exit: $(<"$work_dir/join.out")"
serve_is 'the join that waited in its re-authentication' "$want_serve"
[[ ! -e $join_run_dir ]] || fail "the join that waited left its run's directory: $(ls -la "$join_run_dir")"

# J11 and J12, Sol's cases (review of #203, round 3): a join that stops before its own cleanup
# leaves no token. The unit's ExecStopPost removes the run's directory, the token's, whatever stopped
# it; J1 and J5 are the normal end and a returned failure. Breaks they catch: a join unit with no
# ExecStopPost, whose token stays on disk.
# J11: the join's main process is killed, by its exact PID, inside tailscale up.
: >"$work_dir/up-hold"
prepare_join false
TEST_UP_HOLD=$work_dir/up-hold TEST_NETWORKS="$fixtures/F-ip-pi" TEST_STATUS="$fixtures/F-status-router" PATH="$bin:$PATH" \
  GHOST_WISPR_STATUS_URL="$status_url" /bin/sh -c "$command" >"$work_dir/join.out" 2>&1 &
join_pid=$!
for _ in {1..100}; do
  ! grep -q '^tailscale up ' "$TEST_LOG" || break
  sleep 0.1
done
grep -q '^tailscale up ' "$TEST_LOG" || fail 'control: J11: the join never reached tailscale up'
kill -KILL "$join_pid"
wait "$join_pid" || true
rm -f -- "$work_dir/up-hold"
join_stop_post
[[ ! -e $join_run_dir ]] || fail "J11: a join killed inside tailscale up left its token: $(ls -la "$join_run_dir")"
sleep 0.5
# J12: RuntimeMaxSec ends the join inside tailscale up.
: >"$work_dir/up-hold"
TEST_UP_HOLD=$work_dir/up-hold RUN_JOIN_LIMIT=2 run_join false "$fixtures/F-status-router"
rm -f -- "$work_dir/up-hold"
[[ $join_exit == 124 ]] && grep -q '^tailscale up ' "$TEST_LOG" || fail "control: J12: the limit did not end the join inside tailscale up: exit $join_exit"
[[ ! -e $join_run_dir ]] || fail "J12: a join that its limit ended inside tailscale up left its token"
sleep 0.5
# A join unit that does not start (systemd-run fails): provision.sh removes the run's directory, the
# token's, itself, and fails. Break it catches: a run that leaves the token when its join never ran.
new_pi
TEST_JOIN_START_EXIT=1 run_provision "$stage"
expect_refused 'a join unit that does not start' 'could not start the join unit ghost-wispr-provision-join'
failed_token=$(grep -o -E -m1 "id-token=file:$join/$uuid_re/token" "$TEST_LOG" | head -n1)
[[ -n $failed_token ]] || fail "control: the run whose join unit did not start named no token of a run directory: $(<"$TEST_LOG")"
failed_run_dir=${failed_token#id-token=file:}
failed_run_dir=${failed_run_dir%/token}
[[ -d $join && $failed_run_dir =~ ^$join/$uuid_re$ ]] || fail "control: the failed run's directory is not one run directory: $failed_run_dir"
[[ ! -e $failed_run_dir ]] || fail "a run whose join unit did not start left its token: $(ls -la "$failed_run_dir")"

# route-check: route_row runs the route check provision.sh installed as the join unit runs it,
# /bin/sh on the file, on the network fixture and the status fixture given third and fourth. It
# fails unless the check exits with the code given second and its output names each text given
# after the fixtures. The first argument names the row.
begin route-check
route_row() {
  local row=$1 want=$2 got=0 text
  TEST_NETWORKS="$fixtures/$3" TEST_STATUS="$fixtures/$4" PATH="$bin:$PATH" \
    /bin/sh "$first_join/route-overlap-check" >"$work_dir/check.out" 2>&1 || got=$?
  [[ $got == "$want" ]] || fail "route check $row: exit $got, want $want: $(<"$work_dir/check.out")"
  shift 4
  for text in "$@"; do
    grep -Fq -- "$text" "$work_dir/check.out" || fail "route check $row does not name $text: $(<"$work_dir/check.out")"
  done
}

# clean_route_row runs route_row on its arguments, then fails when the check's output holds an ESC,
# a BEL or a U+202E: a terminal runs an escape sequence, and shows the text after a U+202E in
# another order.
clean_route_row() {
  route_row "$@"
  if grep -q -e $'\033' -e $'\007' -e $'\xe2\x80\xae' "$work_dir/check.out"; then
    fail "route check $1 prints a control or format character: $(cat -v -- "$work_dir/check.out")"
  fi
}

route_row 'G1 route holds the network' 1 F-ip-pi F-status-overlap 'wlan0 192.168.1.136/24 overlaps 192.168.0.0/16'
route_row 'G2 network holds the route' 1 F-ip-pi F-status-host-route 'overlaps 192.168.1.10/32'
route_row 'G3 adjacent' 0 F-ip-pi F-status-adjacent "$accepted_prefix"
route_row "G4 the tree's route, a service /32, an IPv6 /128" 0 F-ip-pi F-status-router 'routes compared:' \
  '10.1.0.0/16' '100.64.10.1/32'
route_row "G5 Tailscale's range" 0 F-ip-pi F-status-tailscale-range "$accepted_prefix"
accepted=$(grep -F -- "$accepted_prefix" "$work_dir/check.out")
networks=${accepted#*"$accepted_prefix"}
networks=${networks%%'; routes compared:'*}
[[ $networks != *tailscale0* ]] \
  || fail "route check G5 Tailscale's range names tailscale0 among the Pi's networks: $(<"$work_dir/check.out")"
route_row 'G6 loopback' 1 F-ip-pi F-status-loopback 'lo 127.0.0.1/8 overlaps 127.0.0.0/8'
route_row 'G7 no peers' 0 F-ip-pi F-status-peer-null 'routes compared: none'
route_row 'G8 no route key' 0 F-ip-pi F-status-no-routes 'routes compared: none'
route_row 'G9 the posted form' 1 F-ip-pi-posted F-status-overlap 'wlan0 192.168.1.136/24 overlaps 192.168.0.0/16'
route_row 'G10 another interface, gVisor form' 1 F-ip-pod F-status-router 'eth0 10.1.50.246/32 overlaps 10.1.0.0/16'
route_row 'G11 a secondary address' 1 F-ip-secondary F-status-secondary 'wlan0 10.20.0.5/24 overlaps 10.20.0.0/16'
route_row 'G12 two overlaps' 1 F-ip-pi F-status-two-overlaps "$wlan0_overlap" 'lo 127.0.0.1/8 overlaps 127.0.0.0/8 of router-a'
route_row 'G13 a default route' 1 F-ip-pi F-status-default-route 'overlaps 0.0.0.0/0'
large_size=$(wc -c <"$fixtures/F-status-large")
((large_size > 131072)) || fail "F-status-large is $large_size bytes, not more than 128 KiB"
route_row 'G14 a large status' 0 F-ip-pi F-status-large "$accepted_prefix"
route_row 'G14 a large status, with an overlap' 1 F-ip-pi F-status-large-overlap 'wlan0 192.168.1.136/24 overlaps 192.168.0.0/16'
TEST_IP_EXIT=1 route_row 'G15 ip fails' 2 F-ip-pi F-status-router 'cannot compare'
route_row 'G16 ip prints nothing' 2 F-ip-empty F-status-router 'cannot compare'
route_row 'G17 only lo and tailscale0' 2 F-ip-lo-only F-status-router 'cannot compare'
route_row 'G18 point-to-point line' 2 F-ip-ptp F-status-router 'cannot compare' 'wg0' '10.0.0.1 peer 10.0.0.2/32'
TEST_STATUS_EXIT=1 route_row 'G19 status fails' 2 F-ip-pi F-status-router 'cannot compare'
route_row 'G20 status prints nothing' 2 F-ip-pi F-status-empty 'cannot compare'
route_row 'G21 status is not JSON' 2 F-ip-pi F-status-not-json 'cannot compare'
route_row 'G22 Tailscale not running' 2 F-ip-pi F-status-needs-login 'cannot compare' 'NeedsLogin'
clean_route_row 'G23 control characters in a host name' 0 F-ip-pi F-status-control-host 'router-a?]0;pwned?'
clean_route_row 'G24 control and format characters in a refusal' 1 F-ip-pi F-status-control-overlap \
  'wlan0 192.168.1.136/24 overlaps 192.168.0.0/16 of office-router?]0;pwned??'
clean_route_row 'G25 control characters in an ip line with no prefix' 2 F-ip-ptp-control F-status-router 'cannot compare' 'wg?0'
clean_route_row 'G26 control characters in BackendState' 2 F-ip-pi F-status-control-state 'Needs?Login'
clean_route_row 'G27 control characters in a route that is no prefix' 2 F-ip-pi F-status-control-route 'cannot compare' \
  '10.1.0.0/16?'
clean_route_row 'G28 control characters in an interface name' 1 F-ip-control-name F-status-overlap \
  'wl?an0 192.168.1.136/24 overlaps'

# ---------------------------------------------------------------------------------------------------
# manager-env: ghost-wispr's user manager, as the fake systemctl stands for it. Each of its units
# inherits its environment (systemctl --user set-environment or import-environment, an environment.d
# file, DefaultEnvironment=, the manager's own start-up environment), ghost-wispr.service with it.
# provision.sh reloads the manager and reads its environment before it changes anything, and
# refuses while the manager sets one of the variables that --models refuses in .env (below): the
# recorder would inherit it. The reload comes first, so an environment.d line written since the
# last reload counts, as it will at the recorder's next start. It names the variable and why, prints
# no value, and refuses as well when it cannot read the environment or reads an empty one.
begin manager-env
export TEST_MANAGER_ENV="$work_dir/manager-env" TEST_MANAGER_ENV_PENDING="$work_dir/manager-env-pending"
export TEST_UNITS="$work_dir/units"
mkdir -p -- "$TEST_UNITS"
readonly reload='systemctl --user daemon-reload' show_environment='systemctl --user show-environment'
# env_lines VARIABLE...: an environment as systemctl --user show-environment prints one, with these
# VARIABLEs among the few a manager has.
env_lines() { printf '%s\n' HOME=/home/ghost-wispr LANG=C.UTF-8 "$@" PATH=/usr/local/bin:/usr/bin:/bin; }
manager_env() { env_lines "$@" >"$TEST_MANAGER_ENV"; }
# The first run reloaded the manager and read its environment before its first change.
reload_at=$(line_of "$reload" "$work_dir/first.log")
read_at=$(line_of "$show_environment" "$work_dir/first.log")
change_at=$(line_of 'sudo apt-get update' "$work_dir/first.log")
[[ -n $reload_at && -n $read_at && -n $change_at && $reload_at -lt $read_at && $read_at -lt $change_at ]] \
  || fail "the first run did not reload the user manager and read its environment before it changed anything: $(<"$work_dir/first.log")"
# Each case is NAME|REASON|NOW|PENDING: the manager sets NOW now, and PENDING from its next reload.
# With no NAME the manager's environment reads empty.
for case in \
  'GHOST_WISPR_CONFIG|replace the installed config|GHOST_WISPR_CONFIG=/srv/elsewhere/ghost-wispr.yaml|' \
  "GHOST_WISPR_ENVOY_HUB_URL|override the template's|GHOST_WISPR_ENVOY_HUB_URL=http://hub.example.test:9020|" \
  'GHOST_WISPR_CONFIG|replace the installed config||GHOST_WISPR_CONFIG=/srv/elsewhere/ghost-wispr.yaml' \
  '|||'; do
  IFS='|' read -r name reason now pending <<<"$case"
  new_pi
  before=$(pi_files)
  manager_env ${now:+"$now"}
  [[ -n $name ]] || : >"$TEST_MANAGER_ENV"
  rm -f -- "$TEST_MANAGER_ENV_PENDING"
  [[ -z $pending ]] || env_lines "$pending" >"$TEST_MANAGER_ENV_PENDING"
  what=${name:-an empty environment}${pending:+ from an environment.d line since the last reload}
  run_provision "$stage"
  ((rc != 0)) || fail "provision.sh ran with $what in the user manager: $(<"$work_dir/out")"
  if [[ -n $name ]]; then
    said "ghost-wispr's user manager sets $name, which would $reason" \
      || fail "provision.sh did not name $name in the user manager's environment, and that it would $reason: $(<"$work_dir/out")"
  else
    said "could not read the environment of ghost-wispr's user manager" \
      || fail "provision.sh did not say it could not read an empty user manager environment: $(<"$work_dir/out")"
  fi
  ! grep -qE 'hub\.example\.test|elsewhere' "$work_dir/out" \
    || fail "provision.sh printed a value from the user manager's environment: $(<"$work_dir/out")"
  [[ $(<"$TEST_LOG") == "$reload"$'\n'"$show_environment" ]] \
    || fail "provision.sh did more than reload the user manager and read its environment before it refused $what: $(<"$TEST_LOG")"
  [[ $(pi_files) == "$before" ]] || fail "provision.sh changed a file before it refused $what"
done
rm -f -- "$TEST_MANAGER_ENV" "$TEST_MANAGER_ENV_PENDING"

# ---------------------------------------------------------------------------------------------------
# key: provision.sh --key makes the Pi's P-256 key, mode 0600 in a directory of mode 0700, and
# prints its certificate request for CN=ghost-wispr, for the infrastructure's bootstrap. The key
# never leaves the Pi. The key goes in place durably: openssl writes it under a temporary name
# beside it, which pi-lib.sh's durable_rename syncs, renames over key.pem and then syncs the
# directory, after the directory it made is synced into its parent; so a power cut leaves no key.pem
# or the whole key, never an empty key.pem (GPT-6.1 Sol's review of #212, round 2). A rename that
# fails leaves no key and prints no request. A temporary an earlier run cut short left, empty or part
# written, never stops the next --key, and goes: it may hold a key that no certificate was asked for.
# A directory sync that fails after the rename leaves the whole key in place; the run fails and says
# to run --key again, and that run, while no certificate is installed, syncs the key and its
# directory and prints the request for that same key, never a new one (round 3). Once device.crt is
# installed, --key refuses and keeps the key. The key it keeps must be one the Pi can use, in private
# modes (round 4): key.pem mode 0600 in a directory of mode 0700; a key the release binary's
# pi-secrets check-key keeps, the reader pi-secrets uses, which takes any layout Go's PEM reader
# takes and a key of a kind Go signs with, RSA of 2048 bits or more (internal/pikey's TestCheckKey
# holds it over every common key type and layout); and a key whose openssl request verifies, by the
# text openssl prints (OpenSSL 3.0's req -verify exits 0 on a failure). Any other key.pem is refused,
# and nothing changes. The release binary here is the fake release binary, which runs check-key built
# from internal/pikey. request_verifies FILE: the certificate request in FILE verifies, by that text.
request_verifies() {
  local said
  said=$(openssl req -in "$1" -noout -verify 2>&1) || return 1
  [[ $said == *'verify OK'* && $said != *'verify failure'* ]]
}
begin key
new_pi
rm -rf -- "$key_dir"
rm -f -- "$TEST_LOG.fs"
run_provision "$stage" --key
expect_ran 'provision.sh --key'
# The log holds the run's own calls, and no call a fake makes for itself. system-unit removed the
# file that holds the unit's main PID through the logging rm while the run went on: in 22 of 36 runs
# of this case on a loaded dev box the line fell among the run's own, and in 2, between the temporary
# key's sync and its rename, failing the order check below with no fault in provision.sh; one run
# before had it between the rename and the directory's sync (GPT-6.1 Sol's review of #212, round 4).
# Each line names a path in the Pi's tree, but one: the caller's removal of its unit's start marker.
outside=$(awk -v pi="$pi" '$NF != pi && index($NF, pi "/") != 1' "$TEST_LOG.fs")
[[ $(grep -c . <<<"$outside") == 1 && $outside =~ ^rm\ -f\ --\ /.*/tmp\.[A-Za-z0-9]+$ ]] \
  || fail "provision.sh --key: the log holds calls outside the Pi other than the caller's removal of its start marker: $outside"
expect_durable 'provision.sh --key' "$TEST_LOG.fs" "$key_dir" rename "$key"
awk -v made="sync -- ${key_dir%/*}" -v key="$key" '$0 == made { synced = NR } $1 == "mv" && $NF == key { renamed = NR }
  END { exit !(synced && renamed && synced < renamed) }' "$TEST_LOG.fs" \
  || fail "provision.sh --key did not sync ${key_dir%/*}, the parent of the directory it made, before the key went in: $(<"$TEST_LOG.fs")"
[[ -f $key ]] || fail "provision.sh --key made no key at $key"
[[ $(stat -c %a -- "$key") == 600 && $(stat -c %a -- "$key_dir") == 700 ]] \
  || fail "the key has mode $(stat -c %a -- "$key") in a directory of mode $(stat -c %a -- "$key_dir"), not 600 in 700"
sed -n '/^-----BEGIN CERTIFICATE REQUEST-----$/,/^-----END CERTIFICATE REQUEST-----$/p' "$work_dir/out" >"$work_dir/request.pem"
[[ -s $work_dir/request.pem ]] || fail "provision.sh --key printed no certificate request: $(<"$work_dir/out")"
request_verifies "$work_dir/request.pem" || fail 'the certificate request does not verify'
[[ $(openssl req -in "$work_dir/request.pem" -noout -subject -nameopt RFC2253) == 'subject=CN=ghost-wispr' ]] \
  || fail "the certificate request is for $(openssl req -in "$work_dir/request.pem" -noout -subject -nameopt RFC2253), not CN=ghost-wispr"
[[ $(openssl req -in "$work_dir/request.pem" -noout -pubkey) == "$(openssl pkey -in "$key" -pubout)" ]] \
  || fail 'the certificate request is not for the key provision.sh --key made'
key_text=$(openssl pkey -in "$key" -noout -text)
[[ $key_text == *'ASN1 OID: prime256v1'* ]] || fail "the key is no P-256 key: $key_text"
before=$(sha "$key")
# (b) An existing key with a certificate installed: refused, and the key is kept.
[[ -f $deploy/device.crt ]] || fail 'control: the Pi has no device.crt for the refusal of a second --key'
run_provision "$stage" --key
expect_refused 'a second --key, with a certificate installed' "$key exists: the Pi has its key"
[[ $(sha "$key") == "$before" ]] || fail 'a second --key changed the key'
! grep -q 'CERTIFICATE REQUEST' "$work_dir/out" || fail "a second --key, with a certificate installed, printed a request: $(<"$work_dir/out")"
# (a) The directory sync after the rename made to fail: the run fails with the key in place and says
# to run --key again. The retry, with no certificate installed and the fault gone, prints the request
# for that key, (c) leaves key.pem byte for byte as it was, and syncs the key and its directory.
new_pi
rm -f -- "$key" "$deploy/device.crt"
TEST_SYNC_FAIL=$key_dir run_provision "$stage" --key
cp -- "$work_dir/out" "$work_dir/sync-failed.out"
what='--key whose directory sync fails after the rename'
((rc != 0)) || fail "$what: exited 0: $(<"$work_dir/out")"
if [[ ! -f $key ]] || ! openssl pkey -in "$key" -noout >/dev/null 2>&1; then
  fail "$what: left no key that reads at $key"
fi
! grep -q 'CERTIFICATE REQUEST' "$work_dir/out" || fail "$what: printed a request: $(<"$work_dir/out")"
before=$(sha "$key")
rm -f -- "$TEST_LOG.fs"
run_provision "$stage" --key
what='--key again, after the directory sync failed'
expect_ran "$what"
sed -n '/^-----BEGIN CERTIFICATE REQUEST-----$/,/^-----END CERTIFICATE REQUEST-----$/p' "$work_dir/out" >"$work_dir/request.pem"
request_verifies "$work_dir/request.pem" || fail "$what: printed no request that verifies: $(<"$work_dir/out")"
[[ $(openssl req -in "$work_dir/request.pem" -noout -subject -nameopt RFC2253) == 'subject=CN=ghost-wispr' ]] \
  || fail "$what: the request is for $(openssl req -in "$work_dir/request.pem" -noout -subject -nameopt RFC2253), not CN=ghost-wispr"
[[ $(openssl req -in "$work_dir/request.pem" -noout -pubkey) == "$(openssl pkey -in "$key" -pubout)" ]] \
  || fail "$what: the request is not for the key in place"
[[ $(sha "$key") == "$before" && $(stat -c %a -- "$key") == 600 ]] || fail "$what: changed key.pem, or its mode 600"
if ! grep -Fqx "sync -- $key" "$TEST_LOG.fs" || ! grep -Fqx "sync -- $key_dir" "$TEST_LOG.fs"; then
  fail "$what: did not sync the key and its directory: $(cat -- "$TEST_LOG.fs" 2>/dev/null)"
fi
grep -Fq 'run provision.sh --key again' "$work_dir/sync-failed.out" \
  || fail "--key whose directory sync fails after the rename did not say to run --key again: $(<"$work_dir/sync-failed.out")"
# A key.pem that does not read, with no certificate installed and private modes: refused, and nothing
# changes.
new_pi
rm -f -- "$deploy/device.crt"
: >"$key"
chmod 600 "$key"
chmod 700 "$key_dir"
run_provision "$stage" --key
expect_refused '--key with an empty key.pem' 'does not read as a private key'
[[ ! -s $key && $(ls -A -- "$key_dir") == key.pem ]] || fail "--key with an empty key.pem changed $key_dir: $(ls -A -- "$key_dir")"
# Round 4: keys that openssl makes a request for but that ghost-wispr cannot use, a request whose
# signature check prints a failure but exits 0, and keys in modes that are not private, each with no
# certificate installed. Each is refused, with no request, key.pem byte for byte and the two modes
# as they were. The breaks are collected, so one run names each case a change lets through.
keys=$work_dir/keys
mkdir -p -- "$keys"
if ! openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$keys/valid.pem" 2>/dev/null \
  || ! openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$keys/other.pem" 2>/dev/null; then
  fail 'openssl could not make the test keys'
fi
# A P-256 key whose stored public point is another key's: its SEC 1 DER ends with the 65-byte point.
if ! openssl ec -in "$keys/valid.pem" -outform DER -out "$keys/valid.der" 2>/dev/null \
  || ! openssl pkey -in "$keys/other.pem" -pubout -outform DER -out "$keys/other.pub.der"; then
  fail 'openssl could not write the test keys as DER'
fi
printf '\004' >"$keys/04"
if ! tail -c 65 "$keys/valid.der" | head -c 1 | cmp -s - "$keys/04" \
  || ! tail -c 65 "$keys/other.pub.der" | head -c 1 | cmp -s - "$keys/04"; then
  fail 'control: the DER of a test key does not end with an uncompressed public point'
fi
{ head -c "$(($(stat -c %s -- "$keys/valid.der") - 65))" "$keys/valid.der" && tail -c 65 "$keys/other.pub.der"; } \
  >"$keys/mismatched.der"
# pem_line BEGIN|END LABEL prints a PEM boundary line. It is built from its parts, so this file holds no
# literal private-key boundary for the public leak check to stop on.
pem_line() { printf -- '-----%s %s-----\n' "$1" "$2"; }
{ pem_line BEGIN 'EC PRIVATE KEY' && base64 -w 64 "$keys/mismatched.der" && pem_line END 'EC PRIVATE KEY'; } \
  >"$keys/mismatched.pem"
if openssl pkey -in "$keys/mismatched.pem" -check -noout >/dev/null 2>&1 \
  || ! openssl req -new -key "$keys/mismatched.pem" -subj /CN=ghost-wispr -out "$keys/mismatched.csr" 2>/dev/null; then
  fail 'control: the key with another public point passes openssl pkey -check, or openssl makes it no request'
fi
! request_verifies "$keys/mismatched.csr" || fail 'control: the request of the key with another public point verifies'
# The same valid key, encrypted with an empty password; and followed by part of a second key block.
openssl pkcs8 -topk8 -in "$keys/valid.pem" -passout pass: -out "$keys/encrypted.pem" || fail 'openssl could not encrypt the test key'
[[ $(head -n 1 "$keys/encrypted.pem") == "$(pem_line BEGIN 'ENCRYPTED PRIVATE KEY')" ]] || fail 'control: the encrypted test key is not ENCRYPTED PRIVATE KEY'
{ cat -- "$keys/valid.pem" && pem_line BEGIN 'PRIVATE KEY' && printf '%s\n' 'partial second key'; } >"$keys/trailing.pem"
reuse_broken=''
# reuse_refused WHAT FILE KEY_MODE DIR_MODE TEXT: on a Pi with no certificate whose key.pem is FILE,
# in mode KEY_MODE in a directory of mode DIR_MODE, --key is refused and says TEXT, prints no
# request, and leaves key.pem and both modes as they were. With $verify_failure set, openssl's
# request check fails as OpenSSL 3.0's does.
reuse_refused() {
  local what=$1 file=$2 key_mode=$3 dir_mode=$4 text=$5 want
  new_pi
  rm -f -- "$deploy/device.crt"
  cp -- "$file" "$key"
  chmod "$key_mode" "$key"
  chmod "$dir_mode" "$key_dir"
  want=$(sha "$key")
  TEST_OPENSSL_VERIFY_FAILURE=${verify_failure:-} run_provision "$stage" --key
  ((rc != 0)) || reuse_broken+="$what: exited 0, want a refusal"$'\n'
  grep -Fq -- "$text" "$work_dir/out" || reuse_broken+="$what: did not say \"$text\": $(tr '\n' '|' <"$work_dir/out")"$'\n'
  ! grep -q 'CERTIFICATE REQUEST' "$work_dir/out" || reuse_broken+="$what: printed a certificate request"$'\n'
  [[ $(sha "$key") == "$want" && $(stat -c %a -- "$key") == "$key_mode" && $(stat -c %a -- "$key_dir") == "$dir_mode" ]] \
    || reuse_broken+="$what: changed key.pem or a mode: $(stat -c '%a %n' -- "$key" "$key_dir" | tr '\n' ' ')"$'\n'
}
reuse_refused 'a key whose stored public point is another key'"'"'s' "$keys/mismatched.pem" 600 700 'does not read as a private key'
reuse_refused 'a key encrypted with an empty password' "$keys/encrypted.pem" 600 700 'does not read as a private key'
reuse_refused 'a key followed by part of a second key block' "$keys/trailing.pem" 600 700 'does not read as a private key'
verify_failure=1 reuse_refused 'a key whose request check prints a failure and exits 0' "$keys/valid.pem" 600 700 \
  'does not read as a private key'
reuse_refused 'a key of mode 644' "$keys/valid.pem" 644 700 'mode 644'
reuse_refused 'a key in a directory of mode 755' "$keys/valid.pem" 600 755 'mode 755'
# Round 5: keys that openssl reads and signs with but that the Pi cannot use, as its reader does not
# read them (GPT-6.1 Sol's review of #212: secp256k1, brainpoolP256r1, Ed448), and an RSA key under
# 2048 bits, which Go signs with from 1024 but check-key refuses on purpose. Round 6: keys the Pi
# reads but cannot sign in with at Google's token service under TLS 1.3, each refused with its
# reason: P-224, for which TLS 1.3 has no signature scheme, and P-521 and Ed25519, whose schemes the
# service does not offer. internal/pikey's TestCheckKey holds check-key over every common type and
# layout.
for entry in 'secp256k1 EC ec_paramgen_curve:secp256k1 does_not_read' \
  'brainpoolP256r1 EC ec_paramgen_curve:brainpoolP256r1 does_not_read' 'Ed448 ED448 - does_not_read' \
  'RSA-1024 RSA rsa_keygen_bits:1024 does_not_read' 'P-224 EC ec_paramgen_curve:P-224 no_tls13_scheme' \
  'P-521 EC ec_paramgen_curve:P-521 not_offered' 'Ed25519 ED25519 - not_offered'; do
  read -r name algorithm option said <<<"$entry"
  options=()
  [[ $option == - ]] || options=(-pkeyopt "$option")
  openssl genpkey -algorithm "$algorithm" "${options[@]}" -out "$keys/$name.pem" 2>/dev/null || fail "openssl could not make a $name key"
  case $said in
    does_not_read) said='does not read as a private key' ;;
    no_tls13_scheme) said="$name has no TLS 1.3 signature scheme, so the Pi cannot sign in with this key" ;;
    not_offered) said="offers no TLS 1.3 signature scheme for $name, so the Pi cannot sign in with this key" ;;
  esac
  reuse_refused "a $name key" "$keys/$name.pem" 600 700 "$said"
done
[[ -z $reuse_broken ]] || fail "--key kept a key.pem that ghost-wispr cannot use, or that is not private:
$reuse_broken"
# The control, and round 5's layouts: the same valid key, as openssl writes it and in each layout
# that Go's PEM reader, and so the Pi, reads (GPT-6.1 Sol's review of #212, round 5), mode 600 in
# 700, is kept byte for byte, and the request printed verifies and is for that key.
kept_broken=''
# reuse_kept WHAT FILE: on a Pi with no certificate whose key.pem is FILE, mode 600 in 700, --key
# keeps it and prints a request that verifies, for the valid key's public key.
reuse_kept() {
  local what=$1 file=$2
  new_pi
  rm -f -- "$deploy/device.crt"
  cp -- "$file" "$key"
  chmod 600 "$key"
  chmod 700 "$key_dir"
  run_provision "$stage" --key
  if ((rc != 0)); then
    kept_broken+="$what: exited $rc: $(tr '\n' '|' <"$work_dir/out")"$'\n'
    return
  fi
  sed -n '/^-----BEGIN CERTIFICATE REQUEST-----$/,/^-----END CERTIFICATE REQUEST-----$/p' "$work_dir/out" >"$work_dir/request.pem"
  request_verifies "$work_dir/request.pem" || kept_broken+="$what: printed no request that verifies"$'\n'
  [[ $(openssl req -in "$work_dir/request.pem" -noout -pubkey) == "$(openssl pkey -in "$keys/valid.pem" -pubout)" ]] \
    || kept_broken+="$what: the request is not for the key"$'\n'
  cmp -s -- "$file" "$key" || kept_broken+="$what: changed key.pem"$'\n'
}
reuse_kept 'a valid key, as openssl writes it' "$keys/valid.pem"
sed -E '/^-----/! s/(.{16})/\1 /g' "$keys/valid.pem" >"$keys/spaced.pem"
reuse_kept 'a valid key with spaces inside its base64' "$keys/spaced.pem"
sed '/^-----/! s/$/  /' "$keys/valid.pem" >"$keys/trailing-spaces.pem"
reuse_kept 'a valid key with trailing spaces on its base64 lines' "$keys/trailing-spaces.pem"
sed '/^-----/ s/$/ \t/' "$keys/valid.pem" >"$keys/boundary-spaces.pem"
reuse_kept 'a valid key with trailing spaces and a tab on its boundary lines' "$keys/boundary-spaces.pem"
{ cat -- "$keys/valid.pem" && printf '\n'; } >"$keys/blank-line.pem"
reuse_kept 'a valid key with a trailing blank line' "$keys/blank-line.pem"
sed 's/$/\r/' "$keys/valid.pem" >"$keys/crlf.pem"
reuse_kept 'a valid key with CRLF line ends' "$keys/crlf.pem"
for layout in spaced trailing-spaces boundary-spaces blank-line crlf; do
  ! cmp -s -- "$keys/valid.pem" "$keys/$layout.pem" || fail "control: the $layout layout is the valid key's own bytes"
done
[[ -z $kept_broken ]] || fail "--key refused a key.pem that the Pi can use, or kept it wrongly:
$kept_broken"
# The release's binary, which --key runs to check a key it would keep (ghost-wispr pi-secrets
# check-key, the reader pi-secrets uses): a binary whose SHA-256 is not the binary_sha256 of the
# release's manifest.json, and a missing binary, are each refused before anything runs, with the
# download step named, the key and its modes unchanged, and no request printed.
binary=$work_dir/ghost-wispr-linux-arm64
[[ -x $binary ]] || fail "control: make_stage put no release binary at $binary"
binary_refused() {
  local what=$1 text=$2 want
  new_pi
  rm -f -- "$deploy/device.crt" "$TEST_LOG.binary"
  cp -- "$keys/valid.pem" "$key"
  chmod 600 "$key"
  chmod 700 "$key_dir"
  want=$(sha "$key")
  run_provision "$stage" --key
  expect_refused "$what" "$text"
  said '"Provision", step 1' || fail "$what: did not name the download step: $(<"$work_dir/out")"
  [[ ! -s $TEST_LOG.binary ]] || fail "$what: ran the binary: $(<"$TEST_LOG.binary")"
  ! grep -q 'CERTIFICATE REQUEST' "$work_dir/out" || fail "$what: printed a certificate request"
  [[ $(sha "$key") == "$want" && $(stat -c %a -- "$key") == 600 ]] || fail "$what: changed key.pem"
}
printf 'x' >>"$binary"
binary_refused '--key beside a binary that is not the one the manifest names' "is not the binary the release's manifest.json names"
rm -f -- "$binary"
binary_refused '--key with no binary beside the release directory' 'there is no release binary'
cp -- "$work_dir/release-binary" "$binary"
# The control: the binary in place, the same key is kept, through one run of the binary's check.
new_pi
rm -f -- "$deploy/device.crt" "$TEST_LOG.binary"
cp -- "$keys/valid.pem" "$key"
chmod 600 "$key"
chmod 700 "$key_dir"
run_provision "$stage" --key
expect_ran '--key with the release binary in place'
[[ $(grep -c '^pi-secrets check-key ' "$TEST_LOG.binary" 2>/dev/null) == 1 ]] \
  || fail "--key with the release binary in place did not run its check-key once: $(cat -- "$TEST_LOG.binary" 2>/dev/null)"
# A rename of the key that fails: no key, no temporary, no request, and a failed run.
new_pi
rm -f -- "$key"
TEST_MV_FAIL=$key run_provision "$stage" --key
expect_refused '--key whose rename fails' 'could not put the key in place'
[[ ! -e $key && -z $(find "$key_dir" -mindepth 1 -maxdepth 1 -name '.*') ]] \
  || fail "--key whose rename fails left: $(ls -A -- "$key_dir")"
! grep -q 'CERTIFICATE REQUEST' "$work_dir/out" || fail "--key whose rename fails printed a certificate request: $(<"$work_dir/out")"
# Two temporaries of earlier runs cut short, one empty and one part written: --key makes the key, and
# removes them.
new_pi
rm -f -- "$key"
: >"$key_dir/.key.pem.provision.Empty1"
printf '%s\n' 'the first bytes of a key that a cut stopped' >"$key_dir/.key.pem.provision.Part22"
run_provision "$stage" --key
expect_ran 'provision.sh --key after two temporaries of runs cut short'
openssl pkey -in "$key" -noout >/dev/null 2>&1 || fail '--key after two temporaries of runs cut short made no key that reads'
[[ $(ls -A -- "$key_dir") == key.pem ]] || fail "--key after two temporaries of runs cut short left: $(ls -A -- "$key_dir")"

# ---------------------------------------------------------------------------------------------------
# certificate: provision.sh --certificate FILE installs the Pi's first certificate, byte for byte
# and mode 0644, once FILE is one PEM certificate whose public key is the key's; the deploy
# directory need not exist yet. A certificate for another key, one that does not parse, two in one
# file, and a second certificate are each refused, and install nothing. The nightly update installs
# each renewed certificate.
begin certificate
rm -rf -- "$deploy"
openssl req -x509 -new -key "$key" -subj /CN=ghost-wispr -days 2 -out "$work_dir/good.pem" >/dev/null 2>&1 \
  || fail 'openssl could not make a certificate for the key'
openssl req -x509 -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$work_dir/other.key" \
  -subj /CN=ghost-wispr -days 2 -out "$work_dir/other.pem" >/dev/null 2>&1 || fail 'openssl could not make another certificate'
printf '%s\n' '-----BEGIN CERTIFICATE-----' 'bm90IGEgY2VydGlmaWNhdGU=' '-----END CERTIFICATE-----' >"$work_dir/bad.pem"
cat -- "$work_dir/good.pem" "$work_dir/other.pem" >"$work_dir/two.pem"
for entry in 'other.pem another key' 'bad.pem no PEM certificate' 'two.pem not one'; do
  run_provision "$stage" --certificate "$work_dir/${entry%% *}"
  expect_refused "the certificate ${entry%% *}" "${entry#* }"
  [[ ! -e $deploy/device.crt ]] || fail "provision.sh --certificate installed ${entry%% *}"
done
rm -f -- "$TEST_LOG.fs"
run_provision "$stage" --certificate "$work_dir/good.pem"
expect_ran 'provision.sh --certificate with the certificate for the key'
cmp -s -- "$work_dir/good.pem" "$deploy/device.crt" || fail "$deploy/device.crt is not the certificate given"
[[ $(stat -c %a -- "$deploy/device.crt") == 644 ]] || fail "device.crt has mode $(stat -c %a -- "$deploy/device.crt"), not 644"
said 'not after' || fail "provision.sh --certificate did not say when the certificate ends: $(<"$work_dir/out")"
# It goes in place by pi-lib.sh's durable_rename: a power cut leaves no device.crt or the whole one.
expect_durable 'provision.sh --certificate' "$TEST_LOG.fs" "$deploy" rename "$deploy/device.crt"
run_provision "$stage" --certificate "$work_dir/good.pem"
expect_refused 'a second certificate' 'exists'
cmp -s -- "$work_dir/good.pem" "$deploy/device.crt" || fail 'a second --certificate changed device.crt'
# A key.pem that --key keeps, as the Pi reads it, but that openssl's PEM reader does not: a blank line
# inside its base64, after a header line. --certificate reads the key's public key with the release
# binary's pi-secrets check-key --public-key, as the Pi does, so it installs the certificate for it.
new_pi
rm -rf -- "$deploy"
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$work_dir/layout.key" 2>/dev/null \
  || fail 'openssl could not make the key for the layout'
awk 'NR == 2 { print "Comment: kept by hand" } { print } NR == 2 { print "" }' "$work_dir/layout.key" >"$key"
! openssl pkey -in "$key" -pubout >/dev/null 2>&1 || fail "control: openssl's PEM reader reads the key's layout"
openssl req -x509 -new -key "$work_dir/layout.key" -subj /CN=ghost-wispr -days 2 -out "$work_dir/layout.pem" >/dev/null 2>&1 \
  || fail 'openssl could not make a certificate for the layout key'
run_provision "$stage" --certificate "$work_dir/layout.pem"
expect_ran 'provision.sh --certificate for a key in a layout the Pi reads and openssl does not'
cmp -s -- "$work_dir/layout.pem" "$deploy/device.crt" || fail "$deploy/device.crt is not the certificate for the layout key"
# The release binary not the one the manifest names: --certificate refuses before it runs it, with
# the download step named, and installs nothing.
new_pi
rm -rf -- "$deploy"
rm -f -- "$TEST_LOG.binary"
cp -- "$work_dir/layout.key" "$key"
printf 'x' >>"$binary"
run_provision "$stage" --certificate "$work_dir/layout.pem"
expect_refused '--certificate beside a binary that is not the one the manifest names' "is not the binary the release's manifest.json names"
said '"Provision", step 1' || fail "--certificate beside another binary did not name the download step: $(<"$work_dir/out")"
[[ ! -s $TEST_LOG.binary && ! -e $deploy/device.crt ]] || fail '--certificate beside another binary ran it, or installed the certificate'
cp -- "$work_dir/release-binary" "$binary"

# ---------------------------------------------------------------------------------------------------
# models: provision.sh --models DRIVE_ID, run by hand from the release's directory, installs the
# release's config with the shared drive and restarts the recorder. It writes no .env, which the
# nightly update owns. It refuses before it writes anything while a line of the deployed .env could
# set GHOST_WISPR_CONFIG, which would replace the installed config with another file, or a variable
# that would override the template's envoy_enabled, envoy_hub_url or concierge.envoy_url: a line
# that, past leading space and an export, starts with the name and =. It names the variable and
# why, prints no value, and leaves every file byte for byte as it was. GHOST_WISPR_CONFIG's reason
# comes first when .env sets both kinds. A match inside a multi-line quoted value refuses too: a
# false refusal only stops the step. systemd's EnvironmentFile= parser ends a line at a carriage
# return as at a line feed (NEWLINE "\n\r", src/basic/env-file.c), so a bare CR starts a line too; a
# case whose text holds CR LF is a CRLF file.
begin models
models_dir=$work_dir/models-deploy
mkdir -p -- "$models_dir"
# run_models [DIR] runs DIR/provision.sh --models, the release's directory by default, on the deploy
# directory models_dir.
run_models() {
  : >"$TEST_LOG"
  env -u XDG_RUNTIME_DIR PATH="$bin:$PATH" GHOST_WISPR_DEPLOY_DIR="$models_dir" \
    bash "${1:-$stage}/provision.sh" --models 0AAbCdEf_Gh-Ij >"$work_dir/out" 2>&1
}
models_files() { sha256sum "$models_dir/ghost-wispr.yaml" "$models_dir/.env"; }
for case in \
  'GHOST_WISPR_CONFIG|export GHOST_WISPR_CONFIG=/srv/elsewhere/ghost-wispr.yaml' \
  $'GHOST_WISPR_CONFIG|GHOST_WISPR_ENVOY_ENABLED=false\nGHOST_WISPR_CONFIG=/srv/elsewhere/ghost-wispr.yaml' \
  'GHOST_WISPR_ENVOY_ENABLED|GHOST_WISPR_ENVOY_ENABLED=false' \
  'GHOST_WISPR_ENVOY_HUB_URL|GHOST_WISPR_ENVOY_HUB_URL=http://hub.example.test:9020' \
  'GHOST_WISPR_CONCIERGE_ENVOY_URL|  export GHOST_WISPR_CONCIERGE_ENVOY_URL = http://hub.example.test:9020' \
  $'GHOST_WISPR_ENVOY_ENABLED|GHOST_WISPR_DISPATCH_TOKEN="first line\nGHOST_WISPR_ENVOY_ENABLED=true\nlast line"' \
  $'GHOST_WISPR_ENVOY_ENABLED|GHOST_WISPR_ADDR=127.0.0.1:8080\rGHOST_WISPR_ENVOY_ENABLED=true' \
  $'GHOST_WISPR_CONCIERGE_ENVOY_URL|GHOST_WISPR_ADDR=127.0.0.1:8080\r\nGHOST_WISPR_CONCIERGE_ENVOY_URL=http://hub.example.test:9020\r'; do
  name=${case%%|*} content=${case#*|} eol='' reason="override the template's"
  [[ $content != *$'\r\n'* ]] || eol=$'\r'
  [[ $name != GHOST_WISPR_CONFIG ]] || reason='replace the installed config'
  printf 'old: config\n' >"$models_dir/ghost-wispr.yaml"
  printf "%s$eol\n%s\n" GHOST_WISPR_DEEPGRAM_API_KEY=dg-1 "$content" >"$models_dir/.env"
  before=$(models_files)
  if run_models; then
    fail "--models installed with $name in .env: $(<"$work_dir/out")"
  fi
  grep -qF "can set $name, which would $reason" "$work_dir/out" \
    || fail "--models did not name $name, and that it would $reason: $(<"$work_dir/out")"
  ! grep -qE 'hub\.example\.test|elsewhere|first line|dg-1' "$work_dir/out" || fail "--models printed a value from .env: $(<"$work_dir/out")"
  [[ ! -s $TEST_LOG ]] || fail "--models changed the Pi before it refused $name: $(<"$TEST_LOG")"
  [[ $(models_files) == "$before" ]] || fail "--models changed a file when it refused $name"
done
# A checkout's deploy/pi/ is no release: --models refuses it before it writes anything, so the
# config it installs is always a release's, which the nightly update then keeps as current.
printf 'old: config\n' >"$models_dir/ghost-wispr.yaml"
printf '%s\n' GHOST_WISPR_DEEPGRAM_API_KEY=dg-1 >"$models_dir/.env"
before=$(models_files)
if run_models "$repo_root/deploy/pi"; then
  fail "--models installed a checkout's config: $(<"$work_dir/out")"
fi
grep -qF 'manifest.json' "$work_dir/out" || fail "--models did not say a checkout has no manifest.json: $(<"$work_dir/out")"
[[ ! -s $TEST_LOG ]] || fail "--models changed the Pi before it refused a checkout: $(<"$TEST_LOG")"
[[ $(models_files) == "$before" ]] || fail '--models changed a file when it refused a checkout'
# --models runs only from the release the Pi runs, as provision.sh does: another release's config
# on this release's binary is a set that no release holds. Where deploy.verified names another
# commit, it refuses before it runs any command. The control below runs it with deploy.verified
# naming the release's commit.
printf '%s\n' "commit $other_commit" >"$models_dir/deploy.verified"
before=$(models_files)
if run_models; then
  fail "--models installed the config of another release than the one the Pi runs: $(<"$work_dir/out")"
fi
if ! grep -qF "$other_commit" "$work_dir/out" || ! grep -qF 'The release the Pi runs' "$work_dir/out"; then
  fail "--models did not name the commit the Pi runs and where to get its release: $(<"$work_dir/out")"
fi
[[ ! -s $TEST_LOG ]] || fail "--models changed the Pi before it refused another release: $(<"$TEST_LOG")"
[[ $(models_files) == "$before" ]] || fail '--models changed a file when it refused another release'
printf '%s\n' "commit $release_commit" >"$models_dir/deploy.verified"
# An unreadable .env stops --models too, before it writes anything: the check cannot say it sets no
# override, and a read through a pipe must not pass for a clean one.
chmod 000 "$models_dir/.env"
status=0
run_models || status=$?
# The check itself fails, not only a later step, which would also stop the step.
! bash -c 'source "$1" && config_override_names "$2"' _ "$repo_root/deploy/pi/provision.sh" "$models_dir/.env" >/dev/null 2>&1 \
  || fail 'config_override_names read an unreadable .env as one that sets no override'
chmod 600 "$models_dir/.env"
((status != 0)) || fail "--models installed with an unreadable .env: $(<"$work_dir/out")"
grep -qF "could not read $models_dir/.env" "$work_dir/out" || fail "--models did not say it could not read .env: $(<"$work_dir/out")"
[[ ! -s $TEST_LOG ]] || fail "--models changed the Pi before it refused an unreadable .env: $(<"$TEST_LOG")"
[[ $(models_files) == "$before" ]] || fail "--models changed a file when it refused an unreadable .env"
# --models refuses too, before it changes anything, while ghost-wispr's user manager sets one of
# those variables in its own environment. Before it reads the environment it reloads the manager, so
# an environment.d line written since the last reload counts, as it will at the recorder's next
# start, and it refuses while either unit is not loaded or has a drop-in, which can set the
# recorder's environment (Environment=, EnvironmentFile=) past every file it checks. It reads the
# names from systemctl --user show-environment, names the variable and why, and prints no value. It
# refuses as well when it cannot read that environment, or reads an empty one: a user manager
# always holds some variables, so an empty reading is a blind one.
show_unit() { printf 'systemctl --user show -p LoadState -p DropInPaths %s' "$1"; }
models_reads="$reload
$(show_unit ghost-wispr.service)
$(show_unit ghost-wispr-update.service)
$show_environment"
readonly models_reads
printf '%s\n' GHOST_WISPR_DEEPGRAM_API_KEY=dg-1 >"$models_dir/.env"
# A line the manager reads only from its next reload: --models reloads it before it reads.
manager_env
env_lines GHOST_WISPR_CONFIG=/srv/elsewhere/ghost-wispr.yaml >"$TEST_MANAGER_ENV_PENDING"
printf 'old: config\n' >"$models_dir/ghost-wispr.yaml"
before=$(models_files)
if run_models; then
  fail "--models installed with GHOST_WISPR_CONFIG from an environment.d line written since the user manager's last reload: $(<"$work_dir/out")"
fi
grep -qF "ghost-wispr's user manager sets GHOST_WISPR_CONFIG, which would replace the installed config" "$work_dir/out" \
  || fail "--models did not name GHOST_WISPR_CONFIG from an environment.d line written since the last reload: $(<"$work_dir/out")"
[[ $(<"$TEST_LOG") == "$models_reads" ]] \
  || fail "--models did more than reload the user manager and read it before it refused: $(<"$TEST_LOG")"
[[ $(models_files) == "$before" ]] || fail "--models changed a file when it refused a pending environment.d line"
rm -f -- "$TEST_MANAGER_ENV" "$TEST_MANAGER_ENV_PENDING"
# A unit not loaded, or with a drop-in: each case is UNIT|FILE|CONTENT|SAYS, FILE in $TEST_UNITS.
readonly dropin=/home/ghost-wispr/.config/systemd/user/ghost-wispr.service.d/trace.conf
for case in \
  "ghost-wispr.service|dropins|$dropin|ghost-wispr.service has a drop-in ($dropin), which can change how it runs" \
  'ghost-wispr-update.service|dropins|/etc/systemd/user/ghost-wispr-update.service.d/limit.conf|ghost-wispr-update.service has a drop-in (/etc/systemd/user/ghost-wispr-update.service.d/limit.conf)' \
  'ghost-wispr-update.service|load|not-found|ghost-wispr-update.service is not-found, not loaded'; do
  IFS='|' read -r unit file content says <<<"$case"
  printf '%s\n' "$content" >"$TEST_UNITS/$file-$unit"
  printf 'old: config\n' >"$models_dir/ghost-wispr.yaml"
  before=$(models_files)
  if run_models; then
    fail "--models installed with $unit's $file $content: $(<"$work_dir/out")"
  fi
  rm -f -- "$TEST_UNITS/$file-$unit"
  grep -qF "$says" "$work_dir/out" || fail "--models did not say: $says: $(<"$work_dir/out")"
  expected="$reload"$'\n'"$(show_unit ghost-wispr.service)"
  [[ $unit == ghost-wispr.service ]] || expected+=$'\n'"$(show_unit "$unit")"
  [[ $(<"$TEST_LOG") == "$expected" ]] \
    || fail "--models did more than reload the user manager and read the units before it refused $unit's $file: $(<"$TEST_LOG")"
  [[ $(models_files) == "$before" ]] || fail "--models changed a file when it refused $unit's $file"
done
for case in \
  'GHOST_WISPR_CONFIG|GHOST_WISPR_CONFIG=/srv/elsewhere/ghost-wispr.yaml' \
  $'GHOST_WISPR_CONFIG|GHOST_WISPR_ENVOY_ENABLED=false\nGHOST_WISPR_CONFIG=/srv/elsewhere/ghost-wispr.yaml' \
  'GHOST_WISPR_ENVOY_ENABLED|GHOST_WISPR_ENVOY_ENABLED=false' \
  'GHOST_WISPR_ENVOY_HUB_URL|GHOST_WISPR_ENVOY_HUB_URL=http://hub.example.test:9020' \
  'GHOST_WISPR_CONCIERGE_ENVOY_URL|GHOST_WISPR_CONCIERGE_ENVOY_URL=http://hub.example.test:9020'; do
  name=${case%%|*} reason="override the template's"
  [[ $name != GHOST_WISPR_CONFIG ]] || reason='replace the installed config'
  manager_env "${case#*|}"
  printf 'old: config\n' >"$models_dir/ghost-wispr.yaml"
  before=$(models_files)
  if run_models; then
    fail "--models installed with $name in the user manager's environment: $(<"$work_dir/out")"
  fi
  grep -qF "ghost-wispr's user manager sets $name, which would $reason" "$work_dir/out" \
    || fail "--models did not name $name in the user manager's environment, and that it would $reason: $(<"$work_dir/out")"
  ! grep -qE 'hub\.example\.test|elsewhere' "$work_dir/out" \
    || fail "--models printed a value from the user manager's environment: $(<"$work_dir/out")"
  [[ $(<"$TEST_LOG") == "$models_reads" ]] \
    || fail "--models did more than reload the user manager and read it before it refused $name: $(<"$TEST_LOG")"
  [[ $(models_files) == "$before" ]] || fail "--models changed a file when it refused $name in the user manager's environment"
done
for broken in 'systemctl fails' 'an empty environment'; do
  if [[ $broken == 'systemctl fails' ]]; then
    manager_env
    export TEST_MANAGER_ENV_EXIT=1
  else
    : >"$TEST_MANAGER_ENV"
  fi
  printf 'old: config\n' >"$models_dir/ghost-wispr.yaml"
  before=$(models_files)
  status=0
  run_models || status=$?
  unset TEST_MANAGER_ENV_EXIT
  ((status != 0)) || fail "--models installed when $broken: $(<"$work_dir/out")"
  grep -qF "could not read the environment of ghost-wispr's user manager" "$work_dir/out" \
    || fail "--models did not say it could not read the user manager's environment when $broken: $(<"$work_dir/out")"
  [[ $(<"$TEST_LOG") == "$models_reads" ]] \
    || fail "--models did more than reload the user manager and read it when $broken: $(<"$TEST_LOG")"
  [[ $(models_files) == "$before" ]] || fail "--models changed a file when $broken"
done
# The control: a .env and a user manager's environment that set none install. The .env has each
# override commented out and longer names that start with one; the environment has those longer
# names, a name inside another variable's value, and a value with a line break, quoted onto one line
# as systemctl prints it. --models still reloaded the manager and read the units and the environment,
# first. The installed config is the release's template with the shared drive, mode 0640, and .env
# is as it was.
printf '%s\n' GHOST_WISPR_DEEPGRAM_API_KEY=dg-1 '# GHOST_WISPR_CONFIG=/srv/elsewhere/ghost-wispr.yaml' \
  '# GHOST_WISPR_ENVOY_HUB_URL=http://hub.example.test:9020' '# GHOST_WISPR_ENVOY_ENABLED=true' \
  '# GHOST_WISPR_CONCIERGE_ENVOY_URL=http://hub.example.test:9020' 'GHOST_WISPR_ENVOY_ENABLED_BEFORE=true' \
  'GHOST_WISPR_CONFIG_DIR=/srv/elsewhere' >"$models_dir/.env"
cp -- "$models_dir/.env" "$work_dir/models.env"
manager_env 'GHOST_WISPR_CONFIG_DIR=/srv/elsewhere' 'GHOST_WISPR_ENVOY_ENABLED_BEFORE=true' \
  'LESSOPEN=GHOST_WISPR_CONFIG=/srv/elsewhere' "GHOST_WISPR_DISPATCH_TOKEN=\$'first\\nGHOST_WISPR_CONFIG=x'"
rm -f -- "$TEST_LOG.errors" "$TEST_LOG.fs"
run_models || fail "--models refused a .env and a user manager's environment that set no override: $(<"$work_dir/out")"
[[ ! -s $TEST_LOG.errors ]] || fail "--models: $(<"$TEST_LOG.errors")"
[[ $(head -n 4 "$TEST_LOG") == "$models_reads" ]] \
  || fail "--models installed without first reloading the user manager and reading it: $(<"$TEST_LOG")"
for line in 'gdrive_folder_id: "0AAbCdEf_Gh-Ij"' 'gdrive_sync_enabled: true' 'gc_enabled: true'; do
  [[ $(grep -cFx -- "$line" "$models_dir/ghost-wispr.yaml" || true) == 1 ]] || fail "--models did not install the config with '$line' once"
done
diff <(awk '!/^(gdrive_folder_id|gdrive_sync_enabled|gc_enabled):/' "$stage/ghost-wispr.yaml") \
  <(awk '!/^(gdrive_folder_id|gdrive_sync_enabled|gc_enabled):/' "$models_dir/ghost-wispr.yaml") >&2 \
  || fail "--models did not install the release's template with the shared drive (diff above)"
[[ $(stat -c %a -- "$models_dir/ghost-wispr.yaml") == 640 ]] || fail "the config has mode $(stat -c %a -- "$models_dir/ghost-wispr.yaml"), not 640"
expect_durable '--models' "$TEST_LOG.fs" "$models_dir" rename "$models_dir/ghost-wispr.yaml"
cmp -s -- "$work_dir/models.env" "$models_dir/.env" || fail '--models changed .env, which the nightly update owns'
grep -Fxq 'systemctl --user restart ghost-wispr.service' "$TEST_LOG" || fail "--models did not restart the recorder: $(<"$TEST_LOG")"
grep -qF 'Settings saved on the page stay in the local settings file' "$work_dir/out" \
  || fail "--models did not say that settings saved on the page stay: $(<"$work_dir/out")"

for name in "${case_names[@]}"; do
  [[ $ran_cases == *" $name "* ]] || fail "the case $name never ran"
done
printf 'provision run tests passed: %d cases\n' "${#case_names[@]}"
