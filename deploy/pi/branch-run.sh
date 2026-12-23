#!/usr/bin/env bash
# Run a pull request's build on the Pi in place of its release, outside meetings, so a change's
# acceptance steps run against it before it merges (docs/pi-setup.md, "Run a pull request's
# build"). A member runs it from a tailnet device, in a checkout, with gh signed in to GitHub; no
# agent runs it against the office Pi.
#
#   deploy/pi/branch-run.sh RUN_ID [--build citemscontrol|cfollowcontrol] [--env KEY=VALUE]...
#
# RUN_ID is a run of the Release workflow (.github/workflows/release.yml) for a pull request: the
# number after /actions/runs/ in the run's URL. With gh it reads the run, and refuses one that is
# not a successful pull_request run of that workflow; it downloads the run's artifact
# ghost-wispr-linux-arm64 and checks the binary ghost-wispr-linux-arm64 in it against the
# artifact's ghost-wispr-linux-arm64.sha256. Over SSH as ghost-wispr it copies the binary to the Pi,
# into a file of its own in $XDG_RUNTIME_DIR/ghost-wispr-branch/ (memory, gone at a reboot). On the
# Pi it takes the lock of the temporary units (pi-lib.sh), checks the copy, moves it into place and
# checks that the binary runs (help). Only then does it stop ghost-wispr.service and start the
# binary as the transient user unit ghost-wispr-branch: the one Ghost Wispr process, with the
# release's config, data directory, environment and listener. The unit stops after 2 hours
# (RuntimeMaxSec), and at its stop, whatever ended it, it turns the light off and starts
# ghost-wispr.service again (ExecStopPost). It conflicts with ghost-wispr.service, so a start of the
# release, as by the nightly update, ends it. It refuses while the callfault build runs
# (callfault-run.sh), which takes the release's place too, or while another run, of either script,
# holds the lock. It touches nothing else on the Pi but the file of the run's own settings (below).
#
# With --build NAME it takes the artifact's control build ghost-wispr-NAME-linux-arm64 in place of
# ghost-wispr-linux-arm64, checked against its own .sha256, and runs it in the same way: a test build
# of the same commit. citemscontrol (-tags kws,citemscontrol) sends no announcement of a meeting notes
# version whose notes are empty, which the control of deploy/pi/accept-meeting.sh's c-items needs;
# cfollowcontrol (-tags kws,cfollowcontrol) copies each meeting's notes, unasked, to the meeting's
# issue, which the control of deploy/pi/accept-practices.sh's c-follow needs.
#
# Each --env KEY=VALUE is a setting of the build alone, such as one an acceptance step needs
# (docs/pi-setup.md, "Accept the meeting voice"). The Pi's side writes them, under the lock, to a
# file of their own beside the binary, $XDG_RUNTIME_DIR/ghost-wispr-branch/env, which each run
# writes again, empty without --env, so no earlier run's setting reaches the build. The unit reads
# that file after /opt/ghost-wispr/.env (EnvironmentFile=, in order), so each of its settings wins
# over the .env's; ghost-wispr.service and the .env never get them. Before GitHub and the Pi, the
# script refuses a KEY that is not a plain name, a VALUE with a line break, and a VALUE that is not
# UTF-8 text systemd's environment file holds, and it prints the keys, never a value.
#
# Exit status: 0 when the build started, 1 when the run was refused or failed (the line says what,
# if anything, changed), 2 for a usage error.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir

usage_error() {
  printf 'branch-run: %s\nusage: deploy/pi/branch-run.sh RUN_ID [--build citemscontrol|cfollowcontrol] [--env KEY=VALUE]...\n' "$1" >&2
  exit 2
}

# utf8_pattern: a string of UTF-8 characters, as RFC 3629 gives them: no overlong form, no UTF-16
# surrogate (U+D800 to U+DFFF), nothing above U+10FFFF and no five- or six-byte form, which glibc's
# iconv passes. Matched byte by byte, in the C locale.
readonly utf8_pattern=$'^([\x01-\x7f]|[\xc2-\xdf][\x80-\xbf]|\xe0[\xa0-\xbf][\x80-\xbf]|[\xe1-\xec\xee\xef][\x80-\xbf][\x80-\xbf]|\xed[\x80-\x9f][\x80-\xbf]|\xf0[\x90-\xbf][\x80-\xbf][\x80-\xbf]|[\xf1-\xf3][\x80-\xbf][\x80-\xbf][\x80-\xbf]|\xf4[\x80-\x8f][\x80-\xbf][\x80-\xbf])*$'

# systemd_text VALUE: VALUE is text systemd's environment file holds: UTF-8 (utf8_pattern), with no
# Unicode noncharacter, which systemd's UTF-8 check refuses too (src/basic/utf8.c,
# unichar_is_valid): U+FDD0 to U+FDEF, and U+FFFE and U+FFFF in every plane, as their UTF-8 bytes.
systemd_text() {
  local LC_ALL=C
  [[ $1 =~ $utf8_pattern ]] || return 1
  [[ $1 != *$'\xef\xb7'[$'\x90'-$'\xaf']* && $1 != *$'\xef\xbf'[$'\xbe\xbf']* \
    && $1 != *[$'\xf0'-$'\xf4'][$'\x8f\x9f\xaf\xbf']$'\xbf'[$'\xbe\xbf']* ]]
}

# key_is_name KEY: KEY is a name systemd's environment file takes (env_name_is_valid): ASCII letters,
# digits and _, not first a digit, compared in the C locale.
key_is_name() {
  local LC_ALL=C
  [[ $1 =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]]
}

# The arguments: RUN_ID once, --build once at most, and each --env KEY=VALUE, in any order. The run's
# own settings go to the Pi as the lines of a systemd environment file (systemd.exec(5),
# EnvironmentFile=): each value in double quotes, where a backslash before \ " ` or $ stands for that
# character, so that systemd reads the value back byte for byte. A key is a plain name, and a line
# holds one value.
run_id='' binary='' settings='' keys=()
while (($# > 0)); do
  case $1 in
    --build)
      (($# >= 2)) || usage_error '--build takes the name of a build: citemscontrol or cfollowcontrol'
      [[ -z $binary ]] || usage_error 'takes one --build'
      [[ $2 == citemscontrol || $2 == cfollowcontrol ]] \
        || usage_error "--build $(printf '%q' "$2"): no such build of the artifact; the builds --build takes are citemscontrol and cfollowcontrol"
      binary=ghost-wispr-$2-linux-arm64
      shift 2
      ;;
    --build=*) usage_error 'give --build and its name as two arguments' ;;
    --env)
      (($# >= 2)) || usage_error '--env takes KEY=VALUE'
      [[ $2 == *=* ]] || usage_error 'an --env setting is not KEY=VALUE'
      key=${2%%=*} value=${2#*=}
      # In the C locale, as systemd checks a name (env_name_is_valid: ASCII letters, digits and _):
      # another locale's [A-Za-z] can take in a letter outside ASCII, which systemd drops.
      key_is_name "$key" \
        || usage_error "--env $(printf '%q' "$key"): not a plain name (ASCII letters, digits and _, not first a digit)"
      [[ $value != *$'\n'* && $value != *$'\r'* ]] \
        || usage_error "--env $key: its value holds a line break (a line feed or a carriage return), which a line of an environment file cannot hold"
      systemd_text "$value" \
        || usage_error "--env $key: its value is not UTF-8 text systemd's environment file holds: an invalid byte sequence, or a Unicode noncharacter such as U+FDD0 or U+FFFF"
      # shellcheck disable=SC2016 # sed's expression, not the shell's.
      escaped=$(printf '%s' "$value" | LC_ALL=C sed 's/[\\"`$]/\\&/g')
      settings+="$key=\"$escaped\""$'\n'
      keys+=("$key")
      shift 2
      ;;
    --env=*) usage_error 'give --env and its KEY=VALUE as two arguments' ;;
    -*) usage_error "unknown option $1" ;;
    *=*) usage_error "${1%%=*}=...: a setting goes after --env, as --env KEY=VALUE; its value is not printed" ;;
    *)
      [[ -z $run_id ]] || usage_error "takes one RUN_ID, the ID of a Release workflow run of a pull request; it got $run_id and $1"
      # The ID reaches gh's API path as a word: digits alone.
      [[ $1 =~ ^[0-9]+$ ]] || usage_error "$1 is not the ID of a workflow run (the number after /actions/runs/ in its URL)"
      run_id=$1
      shift
      ;;
  esac
done
[[ -n $run_id ]] || usage_error 'takes the ID of a Release workflow run of a pull request'
unset key value escaped
# The binary of the artifact that the run starts: the pull request's build, unless --build names
# another.
binary=${binary:-ghost-wispr-linux-arm64}
readonly run_id binary settings keys

for command in gh jq sha256sum ssh; do
  command -v "$command" >/dev/null || usage_error "missing required command: $command"
done

# The office Pi's deployment settings (PI_HOST); GHOST_WISPR_PI_ENV names another file, as the tests
# do.
pi_env=${GHOST_WISPR_PI_ENV:-$script_dir/files/pi.env}
# shellcheck source=files/pi.env
source "$pi_env" || usage_error "cannot read the Pi deployment settings in $pi_env"
# The rule of a busy recorder, update.sh's: PI_LIB_BUSY_REASON_FILTER.
[[ -r $script_dir/pi-lib.sh ]] || usage_error "cannot read $script_dir/pi-lib.sh, the rules this script shares with update.sh"
# shellcheck source=pi-lib.sh
source "$script_dir/pi-lib.sh"
readonly PI="ghost-wispr@$PI_HOST"
readonly REPO=sjawhar/ghost-wispr
readonly WORKFLOW=.github/workflows/release.yml
# The artifact release.yml uploads, which holds the pull request's build under the same name.
readonly ARTIFACT=ghost-wispr-linux-arm64
# Each SSH call gives up on a Pi it cannot reach in 10 s, or that stops answering for a minute, and
# never waits on a password prompt.
readonly SSH_OPTIONS=(-o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4)

fail() {
  printf 'branch-run: %s\n' "$1" >&2
  exit 1
}

tmp=$(mktemp -d)
readonly tmp
trap 'rm -rf -- "$tmp"' EXIT

# The run, read before the Pi: a successful run of the Release workflow for a pull request. Its
# name is the pull request's title (release.yml's run-name), so the workflow is the run's path.
run=$(gh api "repos/$REPO/actions/runs/$run_id" 2>"$tmp/err") \
  || fail "cannot read run $run_id of $REPO with gh: $(tail -n 1 "$tmp/err"); nothing was changed"
jq -e 'type == "object"' <<<"$run" >/dev/null 2>&1 || fail "gh answered no workflow run for run $run_id of $REPO; nothing was changed"
run_field() { jq -r "$1 // \"\" | tostring" <<<"$run"; }
workflow=$(run_field .path)
[[ $workflow == "$WORKFLOW" ]] \
  || fail "run $run_id is a run of ${workflow:-no workflow}, not of the Release workflow ($WORKFLOW); nothing was changed"
event=$(run_field .event)
[[ $event == pull_request ]] || fail "run $run_id is a run for a ${event:-unknown} event, not for a pull request; nothing was changed"
run_status=$(run_field .status) conclusion=$(run_field .conclusion)
[[ $run_status == completed && $conclusion == success ]] \
  || fail "run $run_id has not succeeded (status ${run_status:-unknown}, conclusion ${conclusion:-none}); nothing was changed"
pr=$(run_field 'first(.pull_requests[]?.number)') branch=$(run_field .head_branch) head_sha=$(run_field .head_sha)
built="${pr:+pull request #$pr, }branch $branch, head commit $head_sha"

# A run that already takes the release's place, this script's or callfault-run.sh's, and a recorder
# that records a session or holds a call, are refused before anything is downloaded: the stop would
# end the session's recording, or drop the call's link, and the bot would leave the meeting. A
# temporary unit in any state but inactive or failed takes the release's place, or is starting or
# stopping. The busy rule is update.sh's; the Pi's side reads both again just before the stop, as
# the download takes a while.
# shellcheck disable=SC2016 # The Pi's shell expands it.
units=$(ssh -n "${SSH_OPTIONS[@]}" "$PI" \
  'XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)} systemctl --user is-active ghost-wispr-branch.service ghost-wispr-callfault.service' 2>"$tmp/err") || true
mapfile -t unit_states <<<"$units"
branch_state=${unit_states[0]:-} fault_state=${unit_states[1]:-}
[[ -n $branch_state && -n $fault_state ]] \
  || fail "cannot read whether a run takes the release's place on $PI_HOST: $(tail -n 1 "$tmp/err"); nothing was changed"
[[ $branch_state == inactive || $branch_state == failed ]] \
  || fail "ghost-wispr-branch.service already runs on $PI_HOST (it is $branch_state); nothing was changed. Stop it first (docs/pi-setup.md, \"Run a pull request's build\")"
[[ $fault_state == inactive || $fault_state == failed ]] \
  || fail "ghost-wispr-callfault.service already runs on $PI_HOST (it is $fault_state); nothing was changed. Wait for its end, or stop it (docs/pi-setup.md, \"Run the callfault build\")"
recorder=$(ssh -n "${SSH_OPTIONS[@]}" "$PI" curl -fsS --max-time 10 http://127.0.0.1:8080/api/status 2>"$tmp/err") \
  || fail "cannot read the recorder's status from GET /api/status on $PI_HOST: $(tail -n 1 "$tmp/err"); nothing was changed"
busy=$(jq -r "$PI_LIB_BUSY_REASON_FILTER" <<<"$recorder" 2>/dev/null) || busy='status unreadable'
[[ -z $busy ]] || fail "the recorder is busy ($busy); nothing was changed. Run it when no session records and no call holds the Pi"

# The binary, from the run's artifact, checked against the artifact's .sha256 of it: the line
# sha256sum printed for it.
gh run download "$run_id" -R "$REPO" -n "$ARTIFACT" -D "$tmp/artifact" >/dev/null 2>"$tmp/err" \
  || fail "cannot download the artifact $ARTIFACT of run $run_id: $(tail -n 1 "$tmp/err"); nothing was changed"
[[ -f $tmp/artifact/$binary && -f $tmp/artifact/$binary.sha256 ]] \
  || fail "the artifact $ARTIFACT of run $run_id has no $binary and $binary.sha256; nothing was changed"
read -r want name <"$tmp/artifact/$binary.sha256" || want='' name=''
sum=$(sha256sum <"$tmp/artifact/$binary" | cut -d' ' -f1)
[[ $name == "$binary" && $want =~ ^[0-9a-f]{64}$ && $sum == "$want" ]] \
  || fail "$binary of run $run_id has sha256 $sum, and does not match its .sha256 (${want:-none} ${name:-}); nothing was changed"

# The copy, into the Pi's runtime directory for the user, beside nothing of the release: a file of
# its own, which the Pi's mktemp names and the copy prints, so no other run's copy lands in it and
# the Pi's side checks and starts these bytes alone. A copy that a run left there over an hour ago,
# as when its link to the Pi broke, goes first.
# shellcheck disable=SC2016 # The Pi's shell expands these.
copy='umask 077 && d=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/ghost-wispr-branch && mkdir -p "$d"'\
' && { find "$d" -maxdepth 1 -name "upload.*" -mmin +60 -delete || true; }'\
' && f=$(mktemp "$d/upload.XXXXXXXXXX") && { cat >"$f" || { rm -f -- "$f"; false; }; } && echo "${f##*/}"'
# shellcheck disable=SC2029 # $copy is the Pi's command, built above on purpose.
upload=$(ssh "${SSH_OPTIONS[@]}" "$PI" "$copy" <"$tmp/artifact/$binary" 2>"$tmp/err") \
  || fail "cannot copy $binary to $PI_HOST: $(tail -n 1 "$tmp/err"); ghost-wispr.service was not stopped"
[[ $upload =~ ^upload\.[A-Za-z0-9]{10}$ ]] \
  || fail "the copy to $PI_HOST answered no name of its file (${upload:-none}); ghost-wispr.service was not stopped"

# The Pi's side. It takes the lock of the temporary units, and holds it to its end, or refuses while
# another run holds it. It refuses while a run takes the release's place, when the copy differs from
# the run's binary or the binary does not run, and when the recorder became busy during the
# download, read just before the stop with the same rule (its text sent as the script's first line);
# only then does it stop the release and start the unit. A stop that fails, or a unit that does not
# start, leaves the release started again, and says so.
status=0
{
  printf 'busy_filter=%q\nlock=%q\nsettings=%q\n' "$PI_LIB_BUSY_REASON_FILTER" "$PI_LIB_TEMPORARY_UNIT_LOCK" "$settings"
  cat <<'REMOTE'
set -euo pipefail
# The rest of this script is this shell's input: each command below that could read its input reads
# /dev/null instead.
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
dir=$XDG_RUNTIME_DIR/ghost-wispr-branch
binary=$dir/ghost-wispr
sum=$1
# The run's own settings (--env), beside the binary.
settings_file=$dir/env
upload=$dir/$2
# The lock, on descriptor 9 until this script ends: from the check of both temporary units, through
# the copy's check and its move into place, to the unit's start. Another run, of either script, that
# holds it is starting its own unit.
exec 9>"$XDG_RUNTIME_DIR/$lock"
if ! flock -n 9; then
  rm -f -- "$upload"
  echo "another run holds the lock $XDG_RUNTIME_DIR/$lock while it starts its build in the release's place; ghost-wispr.service was not touched" >&2
  exit 1
fi
# A temporary unit in any state but inactive or failed takes the release's place, or is starting
# or stopping.
for unit in ghost-wispr-branch ghost-wispr-callfault; do
  state=$(systemctl --user is-active "$unit.service" </dev/null) || true
  if [[ -z $state ]]; then
    rm -f -- "$upload"
    echo "cannot read the state of $unit.service; ghost-wispr.service was not touched" >&2
    exit 1
  fi
  if [[ $state != inactive && $state != failed ]]; then
    rm -f -- "$upload"
    echo "$unit.service already runs (it is $state); ghost-wispr.service was not touched" >&2
    exit 1
  fi
done
# The copy, checked and moved into place under the lock: the unit runs these bytes.
if [[ $(sha256sum <"$upload" | cut -d' ' -f1) != "$sum" ]]; then
  rm -f -- "$upload"
  echo "the copy on the Pi is not the run's binary (sha256 $sum); ghost-wispr.service was not stopped" >&2
  exit 1
fi
chmod 0700 "$upload"
mv -f -- "$upload" "$binary"
# The binary runs on the Pi before anything stops: `help` runs no recorder. It does not get the
# lock's descriptor, so nothing it leaves running holds the lock.
if ! "$binary" help </dev/null >/dev/null 2>"$dir/check.err" 9>&-; then
  echo "the pull request's build does not run on the Pi: $(tail -n 1 "$dir/check.err"); ghost-wispr.service was not stopped" >&2
  exit 1
fi
recorder=$(curl -fsS --max-time 10 http://127.0.0.1:8080/api/status </dev/null 2>/dev/null) || recorder=
busy=$(jq -r "$busy_filter" <<<"$recorder" 2>/dev/null) || busy='status unreadable'
[[ -n $recorder ]] || busy='status unreadable'
if [[ -n $busy ]]; then
  echo "the recorder is busy ($busy); ghost-wispr.service was not stopped" >&2
  exit 1
fi
# The run's own settings, written again by each run, under the lock, empty without --env: so no
# earlier run's setting reaches this build. The unit reads the file after the release's .env, so
# each of its settings wins over the .env's; neither the .env nor ghost-wispr.service gets them.
if ! (umask 077 && rm -f -- "$settings_file" && printf '%s' "$settings" >"$settings_file"); then
  echo "cannot write the run's settings to $settings_file; ghost-wispr.service was not stopped" >&2
  exit 1
fi
if ! systemctl --user stop ghost-wispr.service </dev/null; then
  systemctl --user start ghost-wispr.service </dev/null || true
  echo "ghost-wispr.service did not stop; it was started again, and is $(systemctl --user is-active ghost-wispr.service </dev/null); the pull request's build was not started" >&2
  exit 1
fi
# The release's own process settings (deploy/pi/files/ghost-wispr.service): the build is the one
# Ghost Wispr process, with its config, data directory and environment, and then its own settings.
if ! systemd-run --user --unit=ghost-wispr-branch --collect --quiet \
  --property=RuntimeMaxSec=2h \
  --property=Conflicts=ghost-wispr.service --property=After=ghost-wispr.service \
  --property=WorkingDirectory=/opt/ghost-wispr --property=EnvironmentFile=/opt/ghost-wispr/.env \
  "--property=EnvironmentFile=$settings_file" \
  --property=LimitCORE=0 --property=MemorySwapMax=0 \
  '--property=ExecStopPost=-/opt/ghost-wispr/ghost-wispr light-off' \
  '--property=ExecStopPost=/usr/bin/systemctl --user start --no-block ghost-wispr.service' \
  "$binary" </dev/null; then
  systemctl --user start ghost-wispr.service </dev/null
  echo "the unit ghost-wispr-branch did not start; ghost-wispr.service was started again" >&2
  exit 1
fi
REMOTE
} | ssh "${SSH_OPTIONS[@]}" "$PI" bash -s -- "$want" "$upload" || status=$?
((status == 0)) || fail "the pull request's build did not start on $PI_HOST (exit $status); the line above says what changed"

printf 'branch-run: ghost-wispr-branch.service runs %s of run %s: %s\n' "$binary" "$run_id" "$built"
if ((${#keys[@]} > 0)); then
  printf "branch-run: the build's own settings (--env), over the release's .env: %s\n" "${keys[*]}"
fi
printf 'branch-run: ghost-wispr.service starts again when it ends, at the latest at %s. End it sooner with:\n' \
  "$(date -u -d '+2 hours' '+%Y-%m-%dT%H:%MZ')"
# shellcheck disable=SC2016 # The command is printed for a person to run.
printf '  ssh %s '\''XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user stop ghost-wispr-branch.service'\''\n' "$PI"
