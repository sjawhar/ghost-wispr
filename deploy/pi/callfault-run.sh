#!/usr/bin/env bash
# Run the Pi's callfault build in place of its release, for one live check that links the test pool
# to the office Pi (docs/pi-setup.md, "Run the callfault build"). A member runs it from a tailnet
# device, in a checkout; no agent runs it against the office Pi.
#
#   deploy/pi/callfault-run.sh [--fault NAME]...
#
# Over SSH as ghost-wispr it reads the commit the Pi runs (GET /api/version on the Pi itself); from
# GitHub it downloads that commit's release's ghost-wispr-callfault-linux-arm64 and checks it against
# the release's ghost-wispr-callfault-linux-arm64.sha256. It copies the binary to the Pi, into a
# file of its own in $XDG_RUNTIME_DIR/ghost-wispr-callfault/ (memory, gone at a reboot). On the Pi
# it takes the lock of the temporary units (pi-lib.sh), checks the copy, moves it into place, and
# checks that the binary takes each fault the run names. Only then does it stop ghost-wispr.service
# and start the binary, with the faults, as the transient user unit ghost-wispr-callfault: the one
# Ghost Wispr process, with the release's config, data directory, environment and listener. The
# unit stops after 2 hours (RuntimeMaxSec), and at its stop, whatever ended it, it turns the light
# off and starts ghost-wispr.service again (ExecStopPost). It conflicts with ghost-wispr.service, so
# a start of the release, as by the nightly update, ends it. It refuses while a pull request's build
# runs (branch-run.sh), which takes the release's place too, or while another run, of either
# script, holds the lock. It touches nothing else on the Pi.
#
# Exit status: 0 when the fault build started, 1 when the run was refused or failed (the line says
# what, if anything, changed), 2 for a usage error.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir

usage_error() {
  printf 'callfault-run: %s\nusage: deploy/pi/callfault-run.sh [--fault NAME]...\n' "$1" >&2
  exit 2
}

# fault_name NAME: NAME is a fault's name, which reaches the Pi's shell as a word: ASCII lowercase
# letters, digits and _ alone, compared in the C locale, as another locale's [a-z] can take in a
# letter outside ASCII.
fault_name() {
  local LC_ALL=C
  [[ $1 =~ ^[a-z0-9_]+$ ]]
}

faults=()
while (($# > 0)); do
  case $1 in
    --fault)
      (($# > 1)) || usage_error '--fault needs a fault name'
      fault_name "$2" || usage_error "--fault $2 is not a fault's name"
      faults+=("$2")
      shift 2
      ;;
    *) usage_error "unknown argument: $1" ;;
  esac
done

for command in curl jq sha256sum ssh; do
  command -v "$command" >/dev/null || usage_error "missing required command: $command"
done

# The office Pi's deployment settings (PI_HOST); GHOST_WISPR_PI_ENV names another file, as the tests
# do. GHOST_WISPR_RELEASES_API names another release list, as the tests do.
pi_env=${GHOST_WISPR_PI_ENV:-$script_dir/files/pi.env}
# shellcheck source=files/pi.env
source "$pi_env" || usage_error "cannot read the Pi deployment settings in $pi_env"
# The rule of a busy recorder, update.sh's: PI_LIB_BUSY_REASON_FILTER.
[[ -r $script_dir/pi-lib.sh ]] || usage_error "cannot read $script_dir/pi-lib.sh, the rules this script shares with update.sh"
# shellcheck source=pi-lib.sh
source "$script_dir/pi-lib.sh"
readonly PI="ghost-wispr@$PI_HOST"
readonly RELEASES_API="${GHOST_WISPR_RELEASES_API:-https://api.github.com/repos/sjawhar/ghost-wispr/releases}"
readonly ASSET=ghost-wispr-callfault-linux-arm64
# Each SSH call gives up on a Pi it cannot reach in 10 s, or that stops answering for a minute, and
# never waits on a password prompt.
readonly SSH_OPTIONS=(-o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4)

fail() {
  printf 'callfault-run: %s\n' "$1" >&2
  exit 1
}

tmp=$(mktemp -d)
readonly tmp
trap 'rm -rf -- "$tmp"' EXIT

# The commit the Pi runs, as its recorder answers on the Pi's own loopback.
version=$(ssh -n "${SSH_OPTIONS[@]}" "$PI" curl -fsS --max-time 10 http://127.0.0.1:8080/api/version 2>"$tmp/err") \
  || fail "cannot read the commit the Pi runs from GET /api/version on $PI_HOST: $(tail -n 1 "$tmp/err"); nothing was changed"
commit=$(jq -r 'if type == "object" then (.commit // "") else "" end' <<<"$version" 2>/dev/null) || commit=
[[ $commit =~ ^[0-9a-f]{40}$ ]] \
  || fail "GET /api/version on $PI_HOST answered no commit (${commit:-none}); nothing was changed"

# A fault run that already runs, a pull request's build that runs (branch-run.sh), and a recorder
# that records a session or holds a call, are refused before anything is downloaded: the stop would
# end the session's recording, or drop the call's link, and the bot would leave the meeting. A
# temporary unit in any state but inactive or failed takes the release's place, or is starting or
# stopping. The busy rule is update.sh's; the Pi's side reads both again just before the stop, as
# the download takes a while.
# shellcheck disable=SC2016 # The Pi's shell expands it.
units=$(ssh -n "${SSH_OPTIONS[@]}" "$PI" \
  'XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)} systemctl --user is-active ghost-wispr-callfault.service ghost-wispr-branch.service' 2>"$tmp/err") || true
mapfile -t unit_states <<<"$units"
fault_state=${unit_states[0]:-} branch_state=${unit_states[1]:-}
[[ -n $fault_state && -n $branch_state ]] \
  || fail "cannot read whether a fault run or a pull request's build runs on $PI_HOST: $(tail -n 1 "$tmp/err"); nothing was changed"
[[ $fault_state == inactive || $fault_state == failed ]] \
  || fail "ghost-wispr-callfault.service already runs on $PI_HOST (it is $fault_state); nothing was changed. Stop it first (docs/pi-setup.md, \"Run the callfault build\")"
[[ $branch_state == inactive || $branch_state == failed ]] \
  || fail "ghost-wispr-branch.service already runs on $PI_HOST (it is $branch_state); nothing was changed. Wait for its end, or stop it (docs/pi-setup.md, \"Run a pull request's build\")"
recorder=$(ssh -n "${SSH_OPTIONS[@]}" "$PI" curl -fsS --max-time 10 http://127.0.0.1:8080/api/status 2>"$tmp/err") \
  || fail "cannot read the recorder's status from GET /api/status on $PI_HOST: $(tail -n 1 "$tmp/err"); nothing was changed"
busy=$(jq -r "$PI_LIB_BUSY_REASON_FILTER" <<<"$recorder" 2>/dev/null) || busy='status unreadable'
[[ -z $busy ]] || fail "the recorder is busy ($busy); nothing was changed. Run it when no session records and no call holds the Pi"

# The release of that commit, from GitHub's release list: newest first, 100 releases a page, until a
# page holds it, holds fewer than 100 releases (the last page), or repeats the page before it.
release='' page=1 previous=''
while [[ -z $release ]]; do
  body=$(curl -fsS --max-time 30 "$RELEASES_API?per_page=100&page=$page" 2>"$tmp/err") \
    || fail "cannot read page $page of the releases at $RELEASES_API: $(tail -n 1 "$tmp/err"); nothing was changed"
  release=$(jq -c --arg commit "$commit" 'first(.[] | select(.target_commitish == $commit)) // empty' <<<"$body" 2>/dev/null) \
    || fail "page $page of the releases at $RELEASES_API is not a list of releases; nothing was changed"
  [[ -z $release ]] || break
  count=$(jq length <<<"$body") first=$(jq -c '.[0]' <<<"$body")
  if ((count < 100)) || [[ $first == "$previous" ]]; then
    fail "no release names commit $commit, which the Pi runs; nothing was changed"
  fi
  previous=$first page=$((page + 1))
done
tag=$(jq -r '.tag_name // ""' <<<"$release")
asset_url() { jq -r --arg name "$1" 'first(.assets[]? | select(.name == $name) | .browser_download_url) // ""' <<<"$release"; }
binary_url=$(asset_url "$ASSET") sum_url=$(asset_url "$ASSET.sha256")
[[ -n $binary_url && -n $sum_url ]] \
  || fail "the release $tag of commit $commit has no $ASSET and $ASSET.sha256; nothing was changed"

# The binary, checked against its published .sha256: the line sha256sum prints for it.
curl -fsSL --max-time 300 -o "$tmp/$ASSET" "$binary_url" 2>"$tmp/err" \
  || fail "cannot download $ASSET of $tag from $binary_url: $(tail -n 1 "$tmp/err"); nothing was changed"
curl -fsSL --max-time 30 -o "$tmp/$ASSET.sha256" "$sum_url" 2>"$tmp/err" \
  || fail "cannot download $ASSET.sha256 of $tag from $sum_url: $(tail -n 1 "$tmp/err"); nothing was changed"
read -r want name <"$tmp/$ASSET.sha256" || want='' name=''
sum=$(sha256sum <"$tmp/$ASSET" | cut -d' ' -f1)
[[ $name == "$ASSET" && $want =~ ^[0-9a-f]{64}$ && $sum == "$want" ]] \
  || fail "$ASSET of $tag has sha256 $sum, and does not match its .sha256 (${want:-none} ${name:-}); nothing was changed"

# The copy, into the Pi's runtime directory for the user, beside nothing of the release: a file of
# its own, which the Pi's mktemp names and the copy prints, so no other run's copy lands in it and
# the Pi's side checks and starts these bytes alone. A copy that a run left there over an hour ago,
# as when its link to the Pi broke, goes first.
# shellcheck disable=SC2016 # The Pi's shell expands these.
copy='umask 077 && d=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/ghost-wispr-callfault && mkdir -p "$d"'\
' && { find "$d" -maxdepth 1 -name "upload.*" -mmin +60 -delete || true; }'\
' && f=$(mktemp "$d/upload.XXXXXXXXXX") && { cat >"$f" || { rm -f -- "$f"; false; }; } && echo "${f##*/}"'
# shellcheck disable=SC2029 # $copy is the Pi's command, built above on purpose.
upload=$(ssh "${SSH_OPTIONS[@]}" "$PI" "$copy" <"$tmp/$ASSET" 2>"$tmp/err") \
  || fail "cannot copy $ASSET to $PI_HOST: $(tail -n 1 "$tmp/err"); ghost-wispr.service was not stopped"
[[ $upload =~ ^upload\.[A-Za-z0-9]{10}$ ]] \
  || fail "the copy to $PI_HOST answered no name of its file (${upload:-none}); ghost-wispr.service was not stopped"

# The Pi's side. It takes the lock of the temporary units, and holds it to its end, or refuses while
# another run holds it. It refuses while a fault run or a pull request's build is active, when the
# copy differs from the release's binary or the binary refuses a fault, and when the recorder became
# busy during the download, read just before the stop with the same rule (its text sent as the
# script's first line); only then does it stop the release and start the unit. A stop that fails, or
# a unit that does not start, leaves the release started again, and says so.
status=0
{
  printf 'busy_filter=%q\nlock=%q\n' "$PI_LIB_BUSY_REASON_FILTER" "$PI_LIB_TEMPORARY_UNIT_LOCK"
  cat <<'REMOTE'
set -euo pipefail
# The rest of this script is this shell's input: each command below that could read its input reads
# /dev/null instead.
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
dir=$XDG_RUNTIME_DIR/ghost-wispr-callfault
binary=$dir/ghost-wispr
sum=$1
upload=$dir/$2
shift 2
args=()
for fault in "$@"; do
  args+=(--fault "$fault")
done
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
for unit in ghost-wispr-callfault ghost-wispr-branch; do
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
  echo "the copy on the Pi is not the release's binary (sha256 $sum); ghost-wispr.service was not stopped" >&2
  exit 1
fi
chmod 0700 "$upload"
mv -f -- "$upload" "$binary"
# The binary itself takes the run's faults before anything stops: `help` runs no recorder. It does
# not get the lock's descriptor, so nothing it leaves running holds the lock.
if ! "$binary" ${args[@]+"${args[@]}"} help </dev/null >/dev/null 2>"$dir/check.err" 9>&-; then
  echo "the callfault build refuses the run: $(tail -n 1 "$dir/check.err"); ghost-wispr.service was not stopped" >&2
  exit 1
fi
recorder=$(curl -fsS --max-time 10 http://127.0.0.1:8080/api/status </dev/null 2>/dev/null) || recorder=
busy=$(jq -r "$busy_filter" <<<"$recorder" 2>/dev/null) || busy='status unreadable'
[[ -n $recorder ]] || busy='status unreadable'
if [[ -n $busy ]]; then
  echo "the recorder is busy ($busy); ghost-wispr.service was not stopped" >&2
  exit 1
fi
if ! systemctl --user stop ghost-wispr.service </dev/null; then
  systemctl --user start ghost-wispr.service </dev/null || true
  echo "ghost-wispr.service did not stop; it was started again, and is $(systemctl --user is-active ghost-wispr.service </dev/null); the fault build was not started" >&2
  exit 1
fi
# The release's own process settings (deploy/pi/files/ghost-wispr.service): the fault build is the
# one Ghost Wispr process, with its config, data directory and environment.
if ! systemd-run --user --unit=ghost-wispr-callfault --collect --quiet \
  --property=RuntimeMaxSec=2h \
  --property=Conflicts=ghost-wispr.service --property=After=ghost-wispr.service \
  --property=WorkingDirectory=/opt/ghost-wispr --property=EnvironmentFile=/opt/ghost-wispr/.env \
  --property=LimitCORE=0 --property=MemorySwapMax=0 \
  '--property=ExecStopPost=-/opt/ghost-wispr/ghost-wispr light-off' \
  '--property=ExecStopPost=/usr/bin/systemctl --user start --no-block ghost-wispr.service' \
  "$binary" ${args[@]+"${args[@]}"} </dev/null; then
  systemctl --user start ghost-wispr.service </dev/null
  echo "the unit ghost-wispr-callfault did not start; ghost-wispr.service was started again" >&2
  exit 1
fi
REMOTE
} | ssh "${SSH_OPTIONS[@]}" "$PI" bash -s -- "$want" "$upload" ${faults[@]+"${faults[@]}"} || status=$?
((status == 0)) || fail "the fault run did not start on $PI_HOST (exit $status); the line above says what changed"

printf 'callfault-run: ghost-wispr-callfault.service runs the callfault build of %s (commit %s), faults: %s\n' \
  "$tag" "$commit" "${faults[*]:-none}"
printf 'callfault-run: ghost-wispr.service starts again when it ends, at the latest at %s. End it sooner with:\n' \
  "$(date -u -d '+2 hours' '+%Y-%m-%dT%H:%MZ')"
# shellcheck disable=SC2016 # The command is printed for a person to run.
printf '  ssh %s '\''XDG_RUNTIME_DIR=/run/user/$(id -u) systemctl --user stop ghost-wispr-callfault.service'\''\n' "$PI"
