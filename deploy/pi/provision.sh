#!/usr/bin/env bash
# Provision the office Pi from a Ghost Wispr release. Run it as ghost-wispr on the Pi, from the
# extracted ghost-wispr-pi-deploy/ directory of the release's ghost-wispr-pi-deploy.tar.gz, which
# holds this script, the release's deploy set and its manifest.json (docs/pi-setup.md).
#
#   provision.sh --key                 make the Pi's key, which never leaves it, and print its
#                                      certificate request for the bootstrap of the infrastructure
#   provision.sh --certificate FILE    install the Pi's first certificate, once its public key is
#                                      the key's
#   provision.sh                       write the Google credential files from pi.env where they are
#                                      missing, install the bootstrap files, start the nightly
#                                      update, apply serve.conf, and join the tailnet
#   provision.sh --models DRIVE_ID     install the release's config with the shared drive DRIVE_ID
#
# It reads no credential bundle: the nightly update reads the Pi's Deepgram key and Dispatch token
# from Secret Manager, and each other setting is public, in the release's pi.env. A run changes
# nothing that already is the release's, so one run of a later release's provision.sh applies a
# changed bootstrap file or Serve line, which the nightly update names in its drift lines. Sourced,
# it defines its functions and runs nothing: the runbook's step that accepts the tailnet's subnet
# routes prints route_overlap_check_script from it.
set -euo pipefail

# GHOST_WISPR_DEPLOY_DIR, GHOST_WISPR_UNIT_DIR, GHOST_WISPR_SYSTEM_ROOT, GHOST_WISPR_IDENTITY_KEY,
# GHOST_WISPR_JOIN_DIR, GHOST_WISPR_STATUS_URL and GHOST_WISPR_TAILSCALE_CALL_TIMEOUT exist for
# provision_run_test.sh, as update.sh's do for update_test.sh; the run's unit gets each GHOST_WISPR_
# setting of its caller (start_provision_unit).
readonly DEPLOY_DIR="${GHOST_WISPR_DEPLOY_DIR:-/opt/ghost-wispr}"
readonly UNIT_DIR="${GHOST_WISPR_UNIT_DIR:-/home/ghost-wispr/.config/systemd/user}"
# The root under which the nightly update installs the udev rule and the logind setting.
readonly SYSTEM_ROOT="${GHOST_WISPR_SYSTEM_ROOT:-/}"
readonly IDENTITY_KEY="${GHOST_WISPR_IDENTITY_KEY:-/home/ghost-wispr/.config/ghost-wispr-identity/key.pem}"
# The recorder's status, which the Serve apply reads immediately before its reset.
readonly STATUS_URL="${GHOST_WISPR_STATUS_URL:-http://127.0.0.1:8080/api/status}"
# Root's directory for what the join and the Serve apply run. Each run has a directory of its own in
# it, RUN_DIR, named by its run id, for the join's token and route check and the run's serve-apply
# (serve_apply_script), so no run replaces or removes a file of another run's join. It is on /run, a
# tmpfs, so a boot clears a token that a stopped join could not remove (Sol's review of #203, round
# 3); the join unit's ExecStopPost removes it in every other case.
readonly JOIN_DIR="${GHOST_WISPR_JOIN_DIR:-/run/ghost-wispr-join}"
readonly SERVICE_USER=ghost-wispr
# What serve-apply's refusal of a busy recorder exits with.
readonly SERVE_APPLY_BUSY=75
# How long each tailscale call of provision.sh and of serve-apply may take, and serve-apply's read
# of ghost-wispr.service's state: TAILSCALE_CALL_TIMEOUT s, then 5 s more before a kill. Each is a
# local request to tailscaled or to the user manager over its socket, which answers in well under a
# second (GPT-6.1 Sol's runs of the reset on a loaded dev box took 138 to 375 ms from the status
# read). 30 s leaves room for a loaded Pi or a tailscaled that restarts, and keeps 4 tries of one
# line within about 2.5 minutes.
readonly TAILSCALE_CALL_TIMEOUT="${GHOST_WISPR_TAILSCALE_CALL_TIMEOUT:-30}"
# The join unit's RuntimeMaxSec, 15 minutes: tailscale up's re-authentication with an ID token takes
# seconds, and the limit keeps a join that hangs from refusing every later run for good.
readonly JOIN_RUNTIME_MAX=900
# The paths that the credential files name: where the recorder and pi-secrets find the certificate,
# its config and the key on the Pi, as gcloud's create-cred-config wrote them for the office Pi.
readonly CREDENTIAL_CERTIFICATE=/opt/ghost-wispr/device.crt
readonly CREDENTIAL_CONFIG=/opt/ghost-wispr/certificate_config.json
readonly CREDENTIAL_KEY=/home/ghost-wispr/.config/ghost-wispr-identity/key.pem
readonly CREDENTIAL_FILES=(google-credentials.json certificate_config.json)
# The bootstrap files (dispatch://INFRA-5935/spec R8): the launcher, the update unit and its timer
# install every later release, so only this script installs them, and the nightly update compares
# them with each release.
readonly BOOTSTRAP_FILES=(ghost-wispr-update-launcher.sh ghost-wispr-update.service ghost-wispr-update.timer)
readonly USAGE='usage: provision.sh [--key | --certificate FILE | --models <shared-drive-id>], as ghost-wispr, from the extracted ghost-wispr-pi-deploy/ directory of a release'
script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir

fail() {
  printf 'ghost-wispr provision: %s\n' "$*" >&2
  exit 1
}

# pi-lib.sh, beside this script in the release and in a checkout's deploy/pi/, holds the durable
# write, the override checks, the config renderer and the Serve parser that update.sh uses too.
[[ -r $script_dir/pi-lib.sh ]] || fail "cannot read $script_dir/pi-lib.sh"
# shellcheck source=/dev/null
source "$script_dir/pi-lib.sh"

require_service_user() {
  [[ $(id -un) == "$SERVICE_USER" ]] || fail "run as $SERVICE_USER"
}

# busy_runs_message [UNIT...] prints why a run may not go on, or nothing: a line for each UNIT, by
# default PI_LIB_PROVISION_UNIT and then PI_LIB_PROVISION_JOIN_UNIT, that systemd has active. It reads
# the run's unit first, so a join that a run starts between the two reads is seen: the run is then
# still active, or it has started the join. It fails when it cannot read a unit.
busy_runs_message() {
  local busy
  (($#)) || set -- "$PI_LIB_PROVISION_UNIT" "$PI_LIB_PROVISION_JOIN_UNIT"
  busy=$(provision_units_busy "$@") || return 1
  [[ -n $busy ]] || return 0
  printf 'another provisioning run is going on: %s; nothing was changed. Run provision.sh again once it has ended, or end it with: sudo systemctl stop %s %s. An SSH session that ends does not end a run.\n' \
    "$(paste -sd ';' <<<"$busy" | sed 's/;/; /g')" "$PI_LIB_PROVISION_UNIT" "$PI_LIB_PROVISION_JOIN_UNIT"
}

# refuse_busy [UNIT...] fails, with busy_runs_message's whole line, while a UNIT is active.
refuse_busy() {
  local busy
  busy=$(busy_runs_message "$@") \
    || fail "could not read whether another provisioning run is going on (systemctl show $PI_LIB_PROVISION_UNIT.service $PI_LIB_PROVISION_JOIN_UNIT.service): nothing was changed"
  [[ -z $busy ]] || fail "$busy"
}

# reset_failed_units resets each unit of a run that systemd keeps failed, which would take the
# unit's name from the next start (Sol's review of #203, round 6), and says so. A run with --collect
# leaves none; a unit kept by hand, or by an older provision.sh, can. Before the reset, which leaves
# the unit's state to no one, it prints why the unit failed: its ActiveState, Result and
# ExecMainStatus (Sol's review of #203, round 7), and the command that shows its journal, which the
# reset leaves. Never the journal's lines: a join's hold tailscale up's, its login URL among them,
# and a run's output can be captured or shared (GPT-6.1 Sol's review of #208).
reset_failed_units() {
  local unit show
  for unit in "$PI_LIB_PROVISION_UNIT" "$PI_LIB_PROVISION_JOIN_UNIT"; do
    if [[ $(systemctl show -p ActiveState --value "$unit.service" 2>/dev/null) == failed ]]; then
      show=$(systemctl show -p ActiveState -p Result -p ExecMainStatus "$unit.service" 2>/dev/null) || show=
      printf 'ghost-wispr provision: %s.service failed: ActiveState=%s, Result=%s, ExecMainStatus=%s; its journal, which a reset leaves, shows why: sudo journalctl -u %s.service -n 20\n' \
        "$unit" "$(sed -n 's/^ActiveState=//p' <<<"$show")" "$(sed -n 's/^Result=//p' <<<"$show")" \
        "$(sed -n 's/^ExecMainStatus=//p' <<<"$show")" "$unit"
      sudo systemctl reset-failed "$unit.service" || fail "could not reset the failed unit $unit.service: nothing was changed"
      printf 'ghost-wispr provision: reset the failed unit %s.service, which a run that failed left\n' "$unit"
    fi
  done
}

# start_provision_unit ARGUMENT... runs this script again with ARGUMENT..., as the transient system
# unit PI_LIB_PROVISION_UNIT (pi-lib.sh's provision_unit_command), as SERVICE_USER, in the caller's
# directory, with the caller's PATH and provisioning settings (pi-lib.sh's provision_unit_settings,
# never a credential), and exits with the run's exit status. systemd starts one unit of that name at
# a time, and while the run or the join it started, PI_LIB_PROVISION_JOIN_UNIT, is active, this
# fails first, names it, and changes nothing. The run checks the join again in its unit (the main
# path below), as a join can become active between this check and the start. When the start itself
# loses to another run's, it gives the same refusal, not systemd-run's line: the run marks its start
# in the file GHOST_WISPR_PROVISION_STARTED names, so a run that never started is told from one that
# failed. The marker goes when this caller ends, also by a signal, which ends it 130, 143 or 129
# (Sol's review of #203, round 7): the run's unit, which does not depend on this caller, goes on. The
# run's end, by systemctl stop, a kill of its main process or its own end, ends every
# process in its unit's control group: each command of the run that stays in it (GPT-6.1 Sol's
# review of #203, round 5, where a lock descriptor stayed with each command that inherited it). A
# root process that moves itself to another unit leaves that boundary. An SSH session that ends
# does not end the run: over Tailscale SSH, the session's processes and the unit stay. Before it
# starts the unit, a run with no argument refuses data on its standard input.
start_provision_unit() {
  local status=0 unit_pid
  check_usage "$@"
  if (($# == 0)); then
    refuse_input
  fi
  require_service_user
  reset_failed_units
  refuse_busy
  provision_unit_settings
  provision_unit_command "$PI_LIB_PROVISION_UNIT" "$SERVICE_USER"
  provision_started=$(mktemp) || fail 'could not make the file that marks the run'"'"'s start: nothing was changed'
  trap 'rm -f -- "$provision_started"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  # The start runs in the background, its input passed through, and the caller waits for it: a wait
  # ends at a signal, where a command in the foreground would hold the trap until it ends.
  # shellcheck disable=SC2154 # pi-lib.sh's provision_unit_command and provision_unit_settings set them.
  sudo "${pl_unit_command[@]}" "${pl_unit_settings[@]}" --setenv=GHOST_WISPR_PROVISION_IN_UNIT=1 \
    "--setenv=GHOST_WISPR_PROVISION_STARTED=$provision_started" "--working-directory=$PWD" \
    /bin/bash "$script_dir/provision.sh" "$@" 0<&0 &
  unit_pid=$!
  wait "$unit_pid" || status=$?
  if ((status != 0)) && [[ ! -s $provision_started ]]; then
    refuse_busy
    fail "the run's unit $PI_LIB_PROVISION_UNIT did not start (systemd-run exit $status): nothing was changed. Run provision.sh again, or end a run that holds the name with: sudo systemctl stop $PI_LIB_PROVISION_UNIT $PI_LIB_PROVISION_JOIN_UNIT. An SSH session that ends does not end a run."
  fi
  exit "$status"
}

# check_usage ARGUMENT... fails, with the usage of the mode, on arguments that no mode takes, before
# a run checks its user or starts its unit, so a wrong command says first what it lacks. Each mode
# checks its arguments again in the unit.
check_usage() {
  case ${1:-} in
    --models)
      (($# == 2)) || fail "usage: provision.sh --models <shared-drive-id>"
      valid_drive_id "$2" \
        || fail "shared-drive ID must be non-empty and contain only letters, numbers, hyphens, and underscores"
      ;;
    --key) (($# == 1)) || fail 'usage: provision.sh --key' ;;
    --certificate) (($# == 2)) || fail 'usage: provision.sh --certificate FILE' ;;
    *) (($# == 0)) || fail "$USAGE" ;;
  esac
}

# refuse_input fails while standard input holds data, such as the credential bundle that an older
# provisioner read there: this one reads none. It waits at most 1 s for a first byte, so a run whose
# input is an ssh session's terminal, or /dev/null, goes on.
refuse_input() {
  if IFS= read -r -t 1 -N 1 _; then
    fail "standard input holds data, such as a credential bundle, and provision.sh reads none: the nightly update reads the Pi's secrets from Secret Manager. $USAGE"
  fi
}

# put_file SOURCE TARGET MODE installs SOURCE as TARGET with MODE, by a copy to a temporary name
# beside TARGET and pi-lib.sh's durable_rename, so a reader of the old file, such as a running
# update.sh, reads it to its end, no reader sees half a file, and after a power cut TARGET is the old
# file or the whole new one.
put_file() {
  local tmp
  tmp=$(mktemp -p "$(dirname -- "$2")" ".${2##*/}.provision.XXXXXX") || return 1
  if ! install -m "$3" -- "$1" "$tmp" || ! durable_rename "$tmp" "$2"; then
    rm -f -- "$tmp"
    return 1
  fi
}

# check_release_directory fails, before it installs anything, unless this script's directory is a
# release's deploy set: a manifest.json that names each file of the set with its SHA-256 (the
# plan's C2), the files this script installs among them, and each file as the manifest names it.
# So a checkout's deploy/pi/, a directory cut short and a file changed after the build are refused.
check_release_directory() {
  local manifest=$script_dir/manifest.json names name want have
  [[ -f $manifest && ! -L $manifest ]] \
    || fail "$script_dir has no manifest.json, so it is no release's directory: run provision.sh from the extracted ghost-wispr-pi-deploy/ directory of a release's ghost-wispr-pi-deploy.tar.gz; nothing was installed"
  names=$(jq -er '.files | objects | keys[]' "$manifest" 2>/dev/null) \
    || fail "$manifest names no files; nothing was installed"
  for name in provision.sh pi-lib.sh update.sh pi.env ghost-wispr.yaml serve.conf "${BOOTSTRAP_FILES[@]}"; do
    grep -Fqx -- "$name" <<<"$names" || fail "$manifest does not name $name; nothing was installed"
  done
  while IFS= read -r name; do
    [[ $name =~ ^[A-Za-z0-9_][A-Za-z0-9._-]*$ ]] || fail "$manifest names a file that is no plain name: $name; nothing was installed"
    want=$(jq -r --arg name "$name" '.files[$name] | strings' "$manifest") || fail "cannot read $manifest"
    [[ -f $script_dir/$name && ! -L $script_dir/$name ]] \
      || fail "$name, which the release's manifest.json names, is not in $script_dir; nothing was installed: extract the release's tarball again"
    have=$(sha256sum -- "$script_dir/$name") || fail "cannot read $script_dir/$name"
    [[ ${have%% *} == "$want" ]] \
      || fail "$script_dir/$name is not the file the release's manifest.json names; nothing was installed: extract the release's tarball again"
  done <<<"$names"
}

# require_release_the_pi_runs fails, before anything changes, while DEPLOY_DIR/deploy.verified, the
# set the nightly update installed and verified last, names another commit than this release's
# manifest.json. --models calls it: it installs this release's config for the binary the Pi runs,
# and another release's config on that binary is a set that no release holds. A Pi with no
# deploy.verified passes. A Pi that has deploy.verified ran the update, which needs jq, so jq is
# there to read the manifest.
require_release_the_pi_runs() {
  local verified=$DEPLOY_DIR/deploy.verified line installed release
  [[ -e $verified ]] || return 0
  line=$(head -n 1 -- "$verified") || fail "cannot read $verified: nothing was changed"
  [[ $line =~ ^commit\ ([0-9a-f]{40})$ ]] || fail "$verified names no commit on its first line: nothing was changed"
  installed=${BASH_REMATCH[1]}
  release=$(jq -er '.commit | strings' "$script_dir/manifest.json" 2>/dev/null) \
    || fail "$script_dir/manifest.json names no commit, so it is no release's directory: nothing was changed"
  [[ $release == "$installed" ]] \
    || fail "the Pi runs commit $installed ($verified), and this is the release of commit $release: nothing was changed. --models installs a release's config for the binary the Pi runs, so it runs from that binary's release. Download the release of commit $installed (docs/pi-setup.md, \"The release the Pi runs\") and run its provision.sh --models"
}

# set_file_path NAME prints where the Pi keeps the file NAME of the deploy set, the binary
# (ghost-wispr) or .env, as update.sh's installed_path does (the plan's contract C2): the recorder's
# unit in UNIT_DIR, the udev rule, the logind setting and the journald setting under SYSTEM_ROOT,
# each other in DEPLOY_DIR.
set_file_path() {
  case $1 in
    ghost-wispr.service) printf '%s\n' "$UNIT_DIR/$1" ;;
    99-ghost-wispr.rules) printf '%s\n' "${SYSTEM_ROOT%/}/etc/udev/rules.d/99-ghost-wispr.rules" ;;
    logind-power-key.conf) printf '%s\n' "${SYSTEM_ROOT%/}/etc/systemd/logind.conf.d/50-ghost-wispr-power-key.conf" ;;
    journald-ghost-wispr.conf) printf '%s\n' "${SYSTEM_ROOT%/}/etc/systemd/journald.conf.d/90-ghost-wispr.conf" ;;
    *) printf '%s\n' "$DEPLOY_DIR/$1" ;;
  esac
}

# keep_verified_set keeps the set the Pi runs as its .prev copies, as update.sh's keep_previous does
# before a swap, when this run replaces the installed update.sh, pi-lib.sh or pi.env and the
# installed set is the one DEPLOY_DIR/deploy.verified lists. The nightly update keeps .prev copies
# only of a set that deploy.verified lists, and a newer release's update.sh, pi-lib.sh or pi.env
# makes the installed set another, so without these copies a failed install of this release would
# have nothing to roll back to. The copies are of each file deploy.verified names, .env, and the
# certificate with its version file: a failed install that staged a newer certificate puts back
# device.crt.prev, which must be the certificate the Pi runs, not the one before it. A file the Pi
# does not have, such as device.crt.version before its first nightly certificate, loses its old
# copy, so the .prev copies are one set. Each copy goes to a temporary name and then pi-lib.sh's
# durable_rename, so a running update.sh.prev reads its own file to its end, and a power cut leaves
# the old copy or the whole new one; the copy of a file the Pi does not have goes by durable_remove.
# Where the installed set is not the one deploy.verified lists, its .prev copies already hold the
# set verified last, and stay. A Pi with no deploy.verified has no verified set to keep.
keep_verified_set() {
  local verified=$DEPLOY_DIR/deploy.verified name line want path have commit replaces=false
  local -a lines verified_names=()
  [[ -e $verified ]] || return 0
  for name in update.sh pi-lib.sh pi.env; do
    cmp -s -- "$script_dir/$name" "$DEPLOY_DIR/$name" || replaces=true
  done
  $replaces || return 0
  mapfile -t lines <"$verified" || fail "cannot read $verified: nothing was changed"
  [[ ${lines[0]:-} =~ ^commit\ ([0-9a-f]{40})$ ]] || fail "$verified names no commit on its first line: nothing was changed"
  commit=${BASH_REMATCH[1]}
  for line in "${lines[@]:1}"; do
    want=${line%%  *} name=${line#*  }
    [[ $want =~ ^[0-9a-f]{64}$ && $line == "$want  $name" && $name =~ ^[A-Za-z0-9_][A-Za-z0-9._-]*$ ]] \
      || fail "$verified has a line that is not '<sha256>  <name>': $line; nothing was changed"
    verified_names+=("$name")
    # The installed config is rendered from the release's, whose SHA-256 deploy.verified lists.
    [[ $name != ghost-wispr.yaml ]] || continue
    path=$(set_file_path "$name")
    have=''
    if [[ -f $path ]]; then
      have=$(sha256sum -- "$path") || fail "cannot read $path: nothing was changed"
      have=${have%% *}
    fi
    if [[ $have != "$want" ]]; then
      printf 'ghost-wispr provision: the installed files are not the set %s lists (%s differs), so its .prev copies stay as they are\n' \
        "$verified" "$name"
      return 0
    fi
  done
  for name in ghost-wispr update.sh pi-lib.sh pi.env; do
    [[ " ${verified_names[*]} " == *" $name "* ]] || fail "$verified does not list $name: nothing was changed"
  done
  for name in "${verified_names[@]}" .env device.crt device.crt.version; do
    path=$(set_file_path "$name")
    if [[ -f $path ]]; then
      { cp --preserve=mode -- "$path" "$DEPLOY_DIR/.$name.prev.tmp" && durable_rename "$DEPLOY_DIR/.$name.prev.tmp" "$DEPLOY_DIR/$name.prev"; } \
        || fail "could not keep $path as $DEPLOY_DIR/$name.prev"
    else
      durable_remove "$DEPLOY_DIR/$name.prev" || fail "could not remove $DEPLOY_DIR/$name.prev"
    fi
  done
  printf 'ghost-wispr provision: kept the set of commit %s, which the Pi runs, as its .prev copies, so a failed install of this release rolls back to it\n' "$commit"
}

# read_pi_env reads the release's pi.env, the Pi's public settings, and fails unless it sets the
# values that the credential files and the tailnet join need, each in the form they take.
read_pi_env() {
  # shellcheck source=/dev/null
  source "$script_dir/pi.env" || fail "cannot read the Pi's settings in $script_dir/pi.env"
  [[ ${PI_HOST:-} =~ ^[A-Za-z0-9.-]+$ ]] || fail "pi.env sets no tailnet name in PI_HOST"
  [[ ${PI_SERVICE_ACCOUNT:-} =~ ^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+$ ]] || fail "pi.env sets no service account in PI_SERVICE_ACCOUNT"
  [[ ${PI_SERVICE_ACCOUNT_UNIQUE_ID:-} =~ ^[0-9]+$ ]] \
    || fail "pi.env sets no unique ID of the service account in PI_SERVICE_ACCOUNT_UNIQUE_ID"
  [[ ${PI_WORKLOAD_PROVIDER:-} =~ ^projects/[0-9]+/locations/global/workloadIdentityPools/[A-Za-z0-9-]+/providers/[A-Za-z0-9-]+$ ]] \
    || fail "pi.env sets no workload identity provider in PI_WORKLOAD_PROVIDER"
  [[ ${PI_TAILNET_CLIENT_ID:-} =~ ^[A-Za-z0-9._:-]+$ ]] || fail "pi.env sets no tailnet client id in PI_TAILNET_CLIENT_ID"
}

# read_serve_conf reads the release's serve.conf into serve_lines, "<port> <proxy target>" sorted
# (pi-lib.sh's serve_conf_lines), and into serve_words, each port and target one word, the arguments
# of serve-apply. It fails on a line of another form, on a port twice, and on a port or a target
# that it would not write into the join's command as it is.
read_serve_conf() {
  local conf=$script_dir/serve.conf bad port target
  bad=$(awk 'NF && $1 !~ /^#/ && NF != 2' "$conf") || fail "cannot read $conf"
  [[ -z $bad ]] || fail "serve.conf has a line that is not '<port> <proxy target>': $bad; nothing was installed"
  serve_lines=$(serve_conf_lines "$conf") || fail "cannot read $conf"
  serve_words=()
  while read -r port target; do
    if [[ -n $port ]] && ! [[ $port =~ ^[1-9][0-9]{0,4}$ && $target =~ ^https?://[A-Za-z0-9.:/_-]+$ ]]; then
      fail "serve.conf has the line '$port $target', not an HTTPS port and a proxy target; nothing was installed"
    fi
    if [[ -n $port ]]; then
      serve_words+=("$port" "$target")
    fi
  done <<<"$serve_lines"
  bad=$(cut -d' ' -f1 <<<"$serve_lines" | uniq -d)
  [[ -z $bad ]] || fail "serve.conf names the port $bad more than once; nothing was installed"
}

# render_credentials DIR writes into DIR the two credential files that pi.env renders: the fields
# that gcloud's create-cred-config writes for an X.509 credential, with the paths of the Pi. With an
# X.509 credential, gcloud impersonates through the mTLS endpoint, iamcredentials.mtls.googleapis.com
# (the office Pi's google-credentials.json holds it so).
render_credentials() {
  jq -n --arg audience "//iam.googleapis.com/$PI_WORKLOAD_PROVIDER" \
    --arg impersonation "https://iamcredentials.mtls.googleapis.com/v1/projects/-/serviceAccounts/$PI_SERVICE_ACCOUNT:generateAccessToken" \
    --arg config "$CREDENTIAL_CONFIG" '{
      universe_domain: "googleapis.com",
      type: "external_account",
      audience: $audience,
      subject_token_type: "urn:ietf:params:oauth:token-type:mtls",
      token_url: "https://sts.mtls.googleapis.com/v1/token",
      credential_source: {certificate: {certificate_config_location: $config}},
      service_account_impersonation_url: $impersonation}' >"$1/google-credentials.json" || return 1
  jq -n --arg certificate "$CREDENTIAL_CERTIFICATE" --arg key "$CREDENTIAL_KEY" \
    '{cert_configs: {workload: {cert_path: $certificate, key_path: $key}}}' >"$1/certificate_config.json"
}

# credential_differences RENDERED INSTALLED prints, one a line, each field (its dotted path) whose
# value differs between the two files, or that one of them lacks. It fails when INSTALLED is not
# one JSON object.
credential_differences() {
  jq -nr --slurpfile want "$1" --slurpfile have "$2" '
    def leaves: [paths(scalars) as $path | {key: ($path | map(tostring) | join(".")), value: getpath($path)}] | from_entries;
    if ($have | length) != 1 or ($have[0] | type) != "object" then error("not one JSON object") else
      ($want[0] | leaves) as $w | ($have[0] | leaves) as $h
      | ($w + $h | keys[]) as $key | select($w[$key] != $h[$key]) | $key
    end' 2>/dev/null
}

# install_credentials writes each credential file that the Pi lacks from pi.env, and compares each
# that it has with what pi.env renders, field by field, and keeps it: gcloud wrote the office Pi's,
# in its own layout. It prints what it wrote, and whether the files it kept are the same or which
# fields differ. A field's value is public, but it prints only the names.
install_credentials() {
  local name fields field compared=false differences=()
  render_credentials "$staging_dir" || fail "could not render the credential files from pi.env"
  for name in "${CREDENTIAL_FILES[@]}"; do
    if [[ ! -e $DEPLOY_DIR/$name && ! -L $DEPLOY_DIR/$name ]]; then
      put_file "$staging_dir/$name" "$DEPLOY_DIR/$name" 0644 || fail "could not install $DEPLOY_DIR/$name"
      printf 'ghost-wispr provision: credentials: wrote %s from pi.env\n' "$name"
      continue
    fi
    compared=true
    fields=$(credential_differences "$staging_dir/$name" "$DEPLOY_DIR/$name") || fields='(not JSON)'
    while IFS= read -r field; do
      if [[ -n $field ]]; then
        differences+=("$name:$field")
      fi
    done <<<"$fields"
  done
  if ! $compared; then
    return 0
  fi
  if ((${#differences[@]} > 0)); then
    printf 'ghost-wispr provision: credentials: differ: %s; the installed files were kept\n' "${differences[*]}"
  else
    printf 'ghost-wispr provision: credentials: same as pi.env renders\n'
  fi
}

# compare_client_id says, where the Pi keeps the tailnet client id of an earlier join, whether it is
# pi.env's PI_TAILNET_CLIENT_ID. It keeps the file.
compare_client_id() {
  local file=$DEPLOY_DIR/tailscale-client-id installed
  [[ -e $file ]] || return 0
  installed=$(<"$file") || fail "cannot read $file"
  if [[ $installed == "$PI_TAILNET_CLIENT_ID" ]]; then
    printf 'ghost-wispr provision: tailnet client id: %s matches PI_TAILNET_CLIENT_ID\n' "$file"
  else
    printf 'ghost-wispr provision: tailnet client id: %s differs from PI_TAILNET_CLIENT_ID\n' "$file"
  fi
}

# serve_apply_script prints serve-apply, the program that makes Tailscale Serve serve.conf's setting.
# Root runs it in a systemd unit of its own: apply_serve starts it with systemd-run --wait, and the
# join's unit runs it after the re-authentication. `sh serve-apply STATUS_URL PORT TARGET...`, with
# one PORT TARGET pair a line of serve.conf:
# - reads the recorder's status at STATUS_URL immediately before the reset, with update.sh's rules
#   (pi-lib.sh's PI_LIB_RECORDER_STATUS_FILTER and PI_LIB_BUSY_REASON_FILTER), and exits
#   SERVE_APPLY_BUSY, changing nothing, while the recorder records a session or holds a call whose
#   state is not none: a reset would cut the page and /call under a meeting (GPT-6.1 Sol's review of
#   PR #203). With no status it can read, it asks ghost-wispr's manager for ghost-wispr.service's
#   state, and goes on only when the manager answers "inactive" in time; a manager that does not
#   answer, a read that fails, or any other state refuses too (round 3: a manager that hung let the
#   reset go on). The read is a snapshot: a session that starts after it, in the fraction of a
#   second before the reset, is not seen;
# - then clears Serve with `tailscale serve reset`, Tailscale's documented way to clear the Serve
#   setting (https://tailscale.com/kb/1242/tailscale-serve, "Reset Tailscale Serve"), and applies
#   each pair with `tailscale serve --bg --https`. Each tailscale call ends after
#   TAILSCALE_CALL_TIMEOUT s, and is killed 5 s later, so a call that hangs fails. When a call fails,
#   it applies every pair again, up to 4 tries 2 s apart, and exits 1 when a call still fails. It
#   exits 1 when the reset failed too;
# - removes itself and its run's directory, once that is empty, when it ends: no other run removes
#   it.
# As a unit of its own, it goes on when provision.sh is killed or its SSH session ends between the
# reset and the last pair, so neither leaves Serve empty.
serve_apply_script() {
  cat <<'APPLY'
# Ghost Wispr's Serve apply, printed by serve_apply_script in deploy/pi/provision.sh.
trap 'rm -f -- "$0"; rmdir -- "${0%/*}" 2>/dev/null' EXIT
trap 'exit 143' TERM
status_url=$1
shift
APPLY
  printf "status_filter='%s'\nbusy_filter='%s'\nbusy_exit=%s\ncall_timeout=%s\n" \
    "$PI_LIB_RECORDER_STATUS_FILTER" "$PI_LIB_BUSY_REASON_FILTER" "$SERVE_APPLY_BUSY" "$TAILSCALE_CALL_TIMEOUT"
  cat <<'APPLY'
why=
status=$(curl --connect-timeout 5 --max-time 10 --fail --silent "$status_url" 2>/dev/null) || status=
if [ -n "$status" ] && printf '%s' "$status" | jq -e "$status_filter" >/dev/null 2>&1; then
  why=$(printf '%s' "$status" | jq -r "$busy_filter" 2>/dev/null) || why='status unreadable'
else
  read_rc=0
  state=$(timeout --kill-after=5s "${call_timeout}s" systemctl --user --machine=ghost-wispr@ is-active ghost-wispr.service 2>/dev/null) || read_rc=$?
  # The exit status first: only exit 3, which is-active gives for a unit that is not active, with
  # exactly "inactive" lets the reset go on. A line from a read that timed out (124, 137) or failed
  # is no answer (Sol's review of #203, round 4: "inactive" then a stall reset Serve).
  case $read_rc:$state in
    3:inactive) ;;
    124:* | 137:*) why="the state of ghost-wispr.service did not come within $call_timeout s, and /api/status gave no status" ;;
    0:?* | 3:?*) why="ghost-wispr.service is $state, and /api/status gave no status" ;;
    *) why="the state of ghost-wispr.service could not be read (systemctl exit $read_rc), and /api/status gave no status" ;;
  esac
fi
if [ -n "$why" ]; then
  printf 'ghost-wispr serve: %s; Serve was not reset\n' "$why"
  exit "$busy_exit"
fi
call() {
  timeout --kill-after=5s "${call_timeout}s" tailscale "$@"
}
apply() {
  port=
  for word do
    if [ -z "$port" ]; then
      port=$word
    else
      call serve --bg --https "$port" "$word" || return 1
      port=
    fi
  done
}
rc=0
printf 'ghost-wispr serve: resetting Serve (tailscale serve reset) and applying serve.conf\n'
call serve reset || rc=1
tries=1
until apply "$@"; do
  if [ "$tries" -ge 4 ]; then
    printf 'ghost-wispr serve: serve.conf could not be applied after the reset in %s tries: the page is not served\n' "$tries"
    exit 1
  fi
  tries=$((tries + 1))
  printf 'ghost-wispr serve: a tailscale serve call failed or did not end within %s s after the reset; applying serve.conf again (try %s of 4)\n' "$call_timeout" "$tries"
  sleep 2
done
exit "$rc"
APPLY
}

# install_serve_apply installs serve-apply in this run's directory, root's alone, for apply_serve
# and the join.
install_serve_apply() {
  sudo install -d -o root -g root -m 0700 "$JOIN_DIR" "$RUN_DIR"
  serve_apply_script | sudo install -o root -g root -m 0700 /dev/stdin "$SERVE_APPLY"
}

# serve_status_json prints Tailscale Serve's setting, `tailscale serve status --json`, in at most
# TAILSCALE_CALL_TIMEOUT s. Like each tailscale call of a run, its stderr goes nowhere: a run copies
# no tailscale output into its own, which a person can capture or share (GPT-6.1 Sol's review of
# #208, round 2: a logged-out node's tailscale prints its login URL).
serve_status_json() {
  timeout --kill-after=5s "${TAILSCALE_CALL_TIMEOUT}s" sudo tailscale serve status --json 2>/dev/null
}

# apply_serve makes Tailscale Serve exactly serve.conf's setting for this device's tailnet name, as
# `tailscale status --self --json` gives it: the release owns Serve whole. A Serve that is that
# already stays as it is. Any other it gives to serve-apply (serve_apply_script), in a unit of its
# own, named by the run's id, and waits for it: the reset also clears the Web entry of a name the
# device had before a rename, which tailscaled keeps beside the entry of its name now and which no
# `tailscale serve --https=PORT off` reaches, as those act on the device's name now; and a port, a
# mount, a TCP forward or Funnel that serve.conf does not hold. It fails, and nothing in Serve was
# changed, when the recorder is busy. From the reset until the last line is applied, the page is not
# served. The unit's RuntimeMaxSec is the longest that serve-apply's bounded steps take, and 30 s to
# spare: the status read (10 s), the service-state read, the reset and 4 tries of each line
# (TAILSCALE_CALL_TIMEOUT s and 5 s each) and 3 pauses of 2 s. The unit's serve-apply removes
# itself, and this run removes it too once the unit has ended, as a unit that did not start leaves
# it. When the unit fails or does not end in time, it says what Serve is now
# and the command to run. Of the unit it prints only how it ended, its exit, and the command that
# reads its lines, never the lines: tailscale serve prints a login URL when the node is logged out
# (GPT-6.1 Sol's review of #208, round 2). Of Serve's setting it prints only each port, path and
# kind of handler (serve_lines_from_status's shape), never a handler's text, redirect, proxy target
# or file path, which are what someone set in Serve (round 3), and names the command that shows the
# whole setting. Then it reads Serve again, as the nightly drift check reads it, and fails unless it
# is serve.conf's. It changes nothing in Serve when it cannot read the device's name or Serve.
apply_serve() {
  local self name live have shape state unit limit now result status=0
  local whole='read the whole setting with: sudo tailscale serve status'
  if ! self=$(timeout --kill-after=5s "${TAILSCALE_CALL_TIMEOUT}s" tailscale status --self --json 2>/dev/null) \
    || ! name=$(device_tailnet_name "$self"); then
    fail "could not read this device's tailnet name (tailscale status --self --json), for which Serve must be serve.conf's: nothing in Serve was changed"
  fi
  live=$(serve_status_json) \
    || fail "could not read Tailscale Serve's setting (tailscale serve status --json): nothing in Serve was changed"
  if have=$(serve_lines_from_status "$live" "$name"); then
    if [[ $have == "$serve_lines" ]]; then
      printf "ghost-wispr provision: Tailscale Serve is serve.conf's already for %s\n" "$name"
      return 0
    fi
    shape=$(serve_lines_from_status "$live" "$name" shape) || shape=''
    state="[${shape:-none}]"
  else
    state="a setting it cannot read, such as a TCP forward or Funnel"
  fi
  unit="ghost-wispr-serve-$RUN_ID"
  limit=$((10 + (TAILSCALE_CALL_TIMEOUT + 5) * (2 + 4 * ${#serve_words[@]} / 2) + 3 * 2 + 30))
  printf "ghost-wispr provision: Tailscale Serve for %s is %s, not serve.conf's (%s): resetting it and applying serve.conf in %s, a unit of its own, which finishes the apply even if this run or its SSH session ends\n" \
    "$name" "$(paste -sd ';' <<<"$state")" "$whole" "$unit"
  install_serve_apply
  sudo systemd-run --wait --quiet --collect --expand-environment=no --unit="$unit" --property=RuntimeMaxSec="$limit" \
    /bin/sh "$SERVE_APPLY" "$STATUS_URL" "${serve_words[@]}" </dev/null || status=$?
  result=succeeded
  ((status == 0)) || result=failed
  printf 'ghost-wispr provision: %s.service, the Serve apply, %s (exit %s); read its lines, which can hold a tailscale login URL, with: sudo journalctl -u %s.service\n' \
    "$unit" "$result" "$status" "$unit"
  sudo rm -f -- "$SERVE_APPLY"
  if ((status == SERVE_APPLY_BUSY)); then
    fail "the recorder records a conversation, holds a call or gives no status, so Serve was not reset and nothing in Serve was changed; its journal says why: sudo journalctl -u $unit.service. Run provision.sh again when no conversation is recorded and no call is live"
  fi
  if ((status != 0)); then
    if live=$(serve_status_json) && now=$(serve_lines_from_status "$live" "$name" shape); then
      if [[ -z $now ]]; then
        now='Serve is now [none], so the page is not served'
      else
        now="Serve is now [$(paste -sd ';' <<<"$now")], not serve.conf's ($whole)"
      fi
    else
      now='Serve cannot be read now, so the page may not be served'
    fi
    fail "the reset and apply of Serve in $unit failed or did not end within $limit s (exit $status). $now: run the release's ./provision.sh again (docs/pi-setup.md, \"Apply a provisioning change\")"
  fi
  live=$(serve_status_json) \
    || fail "could not read Tailscale Serve's setting (tailscale serve status --json) after provision.sh applied serve.conf"
  have=$(serve_lines_from_status "$live" "$name") \
    || fail "Tailscale Serve holds a part that provision.sh cannot read after it reset Serve and applied serve.conf: $whole"
  if [[ $have != "$serve_lines" ]]; then
    shape=$(serve_lines_from_status "$live" "$name" shape) || shape=''
    fail "Tailscale Serve's setting is not serve.conf's after provision.sh applied it: want [$(paste -sd ';' <<<"$serve_lines")], have [$(paste -sd ';' <<<"${shape:-none}")] ($whole)"
  fi
}

# refuse_overrides WHERE HOW NAMES: fails while NAMES, the variables of PI_LIB_CONFIG_FILE_VARIABLE
# and PI_LIB_ENVOY_OVERRIDE_VARIABLES one a line, is not empty: "WHERE <names>, which would <why>",
# then what to do (HOW). PI_LIB_CONFIG_FILE_VARIABLE's reason comes first.
refuse_overrides() {
  local where=$1 how=$2 names=$3
  [[ -n $names ]] || return 0
  ! grep -qx "$PI_LIB_CONFIG_FILE_VARIABLE" <<<"$names" \
    || fail "$where $PI_LIB_CONFIG_FILE_VARIABLE, which would replace the installed config with another file: nothing was changed; $how"
  fail "$where $(paste -sd ' ' - <<<"$names"), which would override the template's envoy_enabled, envoy_hub_url or concierge.envoy_url: nothing was changed; $how"
}

# require_no_manager_override AGAIN fails, before anything changes, while ghost-wispr's user manager
# sets PI_LIB_CONFIG_FILE_VARIABLE or one of PI_LIB_ENVOY_OVERRIDE_VARIABLES (pi-lib.sh's
# manager_override_names), or its environment cannot be read. AGAIN says which step to run again.
require_no_manager_override() {
  local names
  names=$(manager_override_names) \
    || fail "could not read the environment of $SERVICE_USER's user manager (systemctl --user show-environment), or it was empty: nothing was changed"
  refuse_overrides "$SERVICE_USER's user manager sets" \
    "unset each (systemctl --user unset-environment NAME; for an environment.d or user.conf line, remove it, then systemctl --user daemon-reload) and $1" \
    "$names"
}

# require_unit_files: after a reload of ghost-wispr's user manager, ghost-wispr.service and
# ghost-wispr-update.service are each loaded and have no drop-in, which could change how they run,
# such as set the recorder's environment (Environment=, EnvironmentFile=) past every file --models
# checks, or give the update a time limit. Otherwise it fails, naming the unit and its drop-ins,
# before anything changes.
require_unit_files() {
  local unit out load paths
  systemctl --user daemon-reload || fail "could not reload $SERVICE_USER's user manager: nothing was changed"
  for unit in ghost-wispr.service ghost-wispr-update.service; do
    out=$(systemctl --user show -p LoadState -p DropInPaths "$unit") \
      || fail "cannot read whether $unit is loaded: nothing was changed"
    load=$(sed -n 's/^LoadState=//p' <<<"$out")
    paths=$(sed -n 's/^DropInPaths=//p' <<<"$out")
    [[ $load == loaded ]] \
      || fail "$unit is ${load:-of no load state}, not loaded: nothing was changed; run provision.sh first"
    [[ -z $paths ]] \
      || fail "$unit has a drop-in ($paths), which can change how it runs, such as its environment or its time limits: nothing was changed; remove it and run --models again"
  done
}

# use_runtime_dir points the user manager's calls, this script's and pi-lib.sh's, at ghost-wispr's
# runtime directory, which holds the manager's socket, and fails while it does not exist.
use_runtime_dir() {
  local uid
  uid=$(id -u "$SERVICE_USER")
  runtime_dir="/run/user/$uid"
  [[ -d $runtime_dir ]] || fail "$runtime_dir is unavailable; log in as $SERVICE_USER before provisioning"
  XDG_RUNTIME_DIR=$runtime_dir
  export XDG_RUNTIME_DIR
}

# make_staging_dir makes a private directory in the runtime directory for this run, removed on exit.
make_staging_dir() {
  staging_dir=$(mktemp -d -p "$runtime_dir" ghost-wispr-provision.XXXXXX)
  chmod 0700 "$staging_dir"
  trap 'rm -rf -- "$staging_dir"' EXIT
}

# private_key_block FILE prints the label of the key block that readPublicKey
# (cmd/ghost-wispr/pi_secrets.go), with which pi-secrets reads the Pi's key, takes from FILE, and on
# the next line the block's base64; or it prints why readPublicKey takes no block, and fails. It
# follows readPublicKey, and Go's pem.Decode under it, step for step, so it keeps what they read and
# refuses what they refuse (GPT-6.1 Sol's review of #212, round 5): any text before the first
# "-----BEGIN ", a block whose lines or base64 Go does not read passed over for a later one, header
# lines, spaces and tabs in the base64 and at a line's end, CRLF line ends, EC PARAMETERS blocks
# passed over, then one PRIVATE KEY, RSA PRIVATE KEY or EC PRIVATE KEY block with only white space
# after it, Unicode's included. Its DER must then be the label's: PKCS #8 (a version, then a
# SEQUENCE), PKCS #1 (version 0 or 1, then an INTEGER) or SEC 1 (version 1, then an OCTET STRING), as
# x509's parsers take each, and end where its SEQUENCE ends. The Go test
# TestProvisionKeepsExactlyTheKeysThePiCanUse runs this rule and Go over every common key type,
# encoding and PEM layout. It is stricter than Go in two cases no tool writes: a NUL byte anywhere,
# and DER bytes after a PKCS #8 or SEC 1 key's SEQUENCE.
private_key_block() {
  local size newline_at_end=0
  if [[ ! -f $1 || ! -r $1 ]] || ! size=$(wc -c <"$1"); then
    printf '%s\n' 'it cannot be read'
    return 1
  fi
  if (($(tr -d '\000' <"$1" | wc -c) != size)); then
    printf '%s\n' 'it holds a NUL byte'
    return 1
  fi
  if ((size > 0 && $(tail -c 1 -- "$1" | wc -l) == 1)); then
    newline_at_end=1
  fi
  # shellcheck disable=SC2016 # The program is awk's, with awk's $0.
  LC_ALL=C awk -v newline_at_end="$newline_at_end" '
    # first_line(s) is Go'"'"'s pem getLine: the first line of s without its newline, a carriage
    # return just before that, or spaces and tabs at its end. next_ is what follows the newline.
    function first_line(s,    i) {
      i = index(s, "\n")
      if (i == 0) {
        line_ = s
        next_ = ""
      } else {
        line_ = substr(s, 1, i - 1)
        next_ = substr(s, i + 1)
        if (substr(line_, length(line_)) == "\r") line_ = substr(line_, 1, length(line_) - 1)
      }
      sub(/[ \t]+$/, "", line_)
      return line_
    }
    # decode(s) is Go'"'"'s pem.Decode: it sets type_ and b64_ (the base64, without the spaces, tabs
    # and line ends that Go passes over) of the first block of s that Go reads, and after_ to what
    # follows its END line; it returns 0 where Go finds none.
    function decode(s,    rest, kind, line, headers, at, body, trailer, need) {
      rest = s
      while (1) {
        if (substr(rest, 1, 11) == "-----BEGIN ") {
          rest = substr(rest, 12)
        } else {
          at = index(rest, "\n-----BEGIN ")
          if (at == 0) return 0
          rest = substr(rest, at + 12)
        }
        kind = first_line(rest)
        rest = next_
        if (length(kind) < 5 || substr(kind, length(kind) - 4) != "-----") continue
        kind = substr(kind, 1, length(kind) - 5)
        headers = 0
        while (1) {
          if (rest == "") return 0
          line = first_line(rest)
          if (index(line, ":") == 0) break
          headers++
          rest = next_
        }
        if (headers == 0 && substr(rest, 1, 9) == "-----END ") {
          body = ""
          trailer = substr(rest, 10)
        } else {
          at = index(rest, "\n-----END ")
          if (at == 0) continue
          body = substr(rest, 1, at - 1)
          trailer = substr(rest, at + 10)
        }
        need = length(kind) + 5
        if (substr(trailer, 1, need) != kind "-----") continue
        if (first_line(substr(trailer, need + 1)) != "") continue
        gsub(/[ \t\r\n]/, "", body)
        if (length(body) % 4 != 0 || body !~ /^[A-Za-z0-9+\/]*=?=?$/) continue
        type_ = kind
        b64_ = body
        after_ = next_
        return 1
      }
    }
    # all_space(s): s is only white space as Go'"'"'s bytes.TrimSpace takes it, read from its start:
    # ASCII'"'"'s six, and the UTF-8 of each other Unicode white space character.
    function all_space(s,    two, three) {
      while (s != "") {
        if (index(" \t\n\r\013\014", substr(s, 1, 1))) {
          s = substr(s, 2)
          continue
        }
        two = substr(s, 1, 2)
        if (two == "\302\205" || two == "\302\240") {
          s = substr(s, 3)
          continue
        }
        three = substr(s, 1, 3)
        if (three == "\341\232\200" || three == "\342\200\250" || three == "\342\200\251" || three == "\342\200\257" \
          || three == "\342\201\237" || three == "\343\200\200" \
          || (two == "\342\200" && length(three) == 3 && index("\200\201\202\203\204\205\206\207\210\211\212", substr(three, 3, 1)))) {
          s = substr(s, 4)
          continue
        }
        return 0
      }
      return 1
    }
    # byte_at(n) is byte n, from 0, of the DER that b64_ holds.
    function byte_at(n,    at, i, value, c) {
      at = int(n / 3) * 4
      value = 0
      for (i = 1; i <= 4; i++) {
        c = substr(b64_, at + i, 1)
        value = value * 64 + (c == "=" ? 0 : index(alphabet, c) - 1)
      }
      if (n % 3 == 0) return int(value / 65536)
      if (n % 3 == 1) return int(value / 256) % 256
      return value % 256
    }
    function refuse(why) {
      print why
      refused = 1
      exit 1
    }
    { data = data $0 "\n" }
    END {
      if (refused) exit 1
      alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
      if (!newline_at_end && data != "") data = substr(data, 1, length(data) - 1)
      do {
        if (!decode(data)) refuse("it holds no PEM key block that ghost-wispr reads")
        data = after_
      } while (type_ == "EC PARAMETERS")
      if (!all_space(after_)) refuse("it holds more than white space after its " type_ " block")
      if (type_ == "PRIVATE KEY") form = "PKCS #8"
      else if (type_ == "RSA PRIVATE KEY") form = "PKCS #1"
      else if (type_ == "EC PRIVATE KEY") form = "SEC 1"
      else refuse("its block is " type_ ", not PRIVATE KEY, RSA PRIVATE KEY or EC PRIVATE KEY")
      size = length(b64_) / 4 * 3
      if (substr(b64_, length(b64_)) == "=") size--
      if (substr(b64_, length(b64_) - 1, 1) == "=") size--
      if (size < 2 || byte_at(0) != 48) refuse("its " type_ " block holds no DER SEQUENCE")
      first = byte_at(1)
      if (first < 128) {
        content = first
        header = 2
      } else if (first == 129 && size > 2 && byte_at(2) >= 128) {
        content = byte_at(2)
        header = 3
      } else if (first == 130 && size > 3 && byte_at(2) > 0) {
        content = byte_at(2) * 256 + byte_at(3)
        header = 4
      } else {
        refuse("its " type_ " block holds a DER SEQUENCE of a length x509 does not read")
      }
      if (header + content != size) refuse("its " type_ " block holds DER that does not end where its SEQUENCE ends")
      if (size < header + 4 || byte_at(header) != 2 || byte_at(header + 1) != 1) refuse("its " type_ " block holds no " form " key")
      version = byte_at(header + 2)
      tag = byte_at(header + 3)
      if ((form == "PKCS #8" && tag != 48) || (form == "PKCS #1" && (version > 1 || tag != 2)) \
        || (form == "SEC 1" && (version != 1 || tag != 4))) refuse("its " type_ " block holds no " form " key")
      print type_
      print b64_
    }' "$1"
}

# block_openssl BLOCK ARGUMENT... runs openssl ARGUMENT... on the DER of BLOCK, private_key_block's
# output, from a pipe: the key goes to no file.
block_openssl() {
  printf '%s\n' "${1#*$'\n'}" | openssl base64 -d -A | openssl "${@:2}"
}

# usable_private_key FILE prints the certificate request for CN=ghost-wispr made with the private key
# in FILE when the Pi can use that key: read it and sign with it, as pi-secrets and the sign-in do.
# Otherwise it prints why not, and fails. The key must be the block that readPublicKey reads
# (private_key_block); of a kind readPublicKey reads and Go signs with: RSA, ECDSA on x509's named
# curves P-224, P-256, P-384 and P-521, or Ed25519, by the algorithm and curve openssl names for its
# public key (not Ed448, X25519, X448, RSA-PSS, another curve or explicit curve parameters); an RSA
# key of 2048 bits or more, where Go signs from 1024, as --key never makes RSA and a weak key has no
# place as the Pi's identity; one whose private and public parts match (openssl pkey -check); and one
# whose request verifies, by the text openssl prints: OpenSSL 3.0's req -verify exits 0 when it prints
# a failure. openssl reads the block's DER, never FILE, so the request is made with the key
# readPublicKey reads. Go derives an EC key's public point from its private scalar, where openssl
# takes the stored one: a key whose stored point is another key's is read by Go and refused here, as
# no request openssl makes with it verifies.
usable_private_key() {
  local block label names bits request verified
  block=$(private_key_block "$1") || {
    printf '%s\n' "$block"
    return 1
  }
  label=${block%%$'\n'*}
  names=$(block_openssl "$block" pkey -inform DER -pubout -outform DER 2>/dev/null | openssl asn1parse -inform DER 2>/dev/null \
    | awk -F: '/ OBJECT / { printf "%s%s", separator, $NF; separator = " " }')
  case $names in
    rsaEncryption | 'id-ecPublicKey secp224r1' | 'id-ecPublicKey prime256v1' | 'id-ecPublicKey secp384r1' \
      | 'id-ecPublicKey secp521r1' | ED25519) ;;
    *)
      printf 'its %s block holds a key of a kind ghost-wispr does not read (openssl names it: %s); it reads RSA, ECDSA on P-224, P-256, P-384 or P-521, and Ed25519\n' \
        "$label" "${names:-nothing}"
      return 1
      ;;
  esac
  if [[ $names == rsaEncryption ]]; then
    bits=$(block_openssl "$block" pkey -inform DER -pubout 2>/dev/null | openssl pkey -pubin -noout -text 2>/dev/null \
      | awk '/Public-Key: \(/ { sub(/.*Public-Key: \(/, ""); print $1 + 0; exit }')
    if ((${bits:-0} < 2048)); then
      printf 'its RSA key has %s bits, fewer than 2048\n' "${bits:-no number of}"
      return 1
    fi
  fi
  if ! block_openssl "$block" pkey -inform DER -check -noout >/dev/null 2>&1; then
    printf '%s\n' "openssl pkey -check rejects it, as for a public part that is not its private part's"
    return 1
  fi
  if ! request=$(block_openssl "$block" req -new -keyform DER -key /dev/stdin -subj /CN=ghost-wispr 2>/dev/null); then
    printf '%s\n' 'openssl makes no certificate request with it'
    return 1
  fi
  verified=$(openssl req -noout -verify <<<"$request" 2>&1) || verified=''
  if [[ $verified != *'verify OK'* || $verified == *'verify failure'* ]]; then
    printf '%s\n' 'the signature of the certificate request made with it does not verify'
    return 1
  fi
  printf '%s\n' "$request"
}

# refuse_kept_key WHY fails: the key.pem that --key would keep is no key ghost-wispr can use.
refuse_kept_key() {
  fail "$IDENTITY_KEY exists but does not read as a private key that ghost-wispr can use ($1), and no certificate is installed: nothing was changed. Remove it, and run provision.sh --key again"
}

# provision_key makes the Pi's P-256 key, mode 0600 in a directory of mode 0700, and prints its
# certificate request for CN=ghost-wispr on standard output. The key never leaves the Pi. The key is
# the Pi's only one, so it goes in place durably (GPT-6.1 Sol's review of #212, round 2): each
# directory this makes is synced into its parent, openssl writes the key under a temporary name in
# its directory, and pi-lib.sh's durable_rename syncs it, renames it over IDENTITY_KEY and syncs the
# directory. A power cut then leaves no key or the whole key, never an empty key.pem. Only then does
# it print the request, for a key that is on the card. Each temporary that an earlier run cut short
# left goes first: it may hold a key no certificate was asked for, and none stops this run.
#
# When the key exists it makes no new one. While no certificate is installed (no
# DEPLOY_DIR/device.crt), as after a run whose sync of the key's directory failed once the key was in
# place (round 3), it syncs the key and its directory and prints the request for that same key: the
# key was synced before its rename, so it is whole, and reusing it makes --key safe to run again
# after any cut, with no second write in a directory whose sync just failed. It keeps only a key
# that this script's own run would have left (round 4): key.pem of mode 0600 in a directory of mode
# 0700, and a key ghost-wispr can use (usable_private_key). Any other key.pem is refused, and
# nothing changes; a mode is not set right, since a key that other users could read may have been
# copied, and no chmod undoes that. With a certificate installed it refuses, as a new key needs a
# new certificate request in the infrastructure's bootstrap.
provision_key() {
  (($# == 0)) || fail 'usage: provision.sh --key'
  require_service_user
  local dir parent tmp request mode made=()
  dir=$(dirname -- "$IDENTITY_KEY")
  if [[ -e $IDENTITY_KEY || -L $IDENTITY_KEY ]]; then
    if [[ -e $DEPLOY_DIR/device.crt || -L $DEPLOY_DIR/device.crt || -L $IDENTITY_KEY || ! -f $IDENTITY_KEY ]]; then
      fail "$IDENTITY_KEY exists: the Pi has its key, and nothing was changed. A new key needs a new certificate request in the infrastructure's bootstrap"
    fi
    mode=$(stat -c %a -- "$IDENTITY_KEY") || fail "cannot read the mode of $IDENTITY_KEY: nothing was changed"
    [[ $mode == 600 ]] \
      || fail "$IDENTITY_KEY has mode $mode, not 600: other users may have read it, so no certificate request is made for it, and nothing was changed. Remove it, and run provision.sh --key again, which makes a new key"
    mode=$(stat -c %a -- "$dir") || fail "cannot read the mode of $dir: nothing was changed"
    [[ $mode == 700 ]] \
      || fail "$dir, which holds $IDENTITY_KEY, has mode $mode, not 700, so no certificate request is made for the key, and nothing was changed. Run chmod 700 $dir, and provision.sh --key again"
    request=$(usable_private_key "$IDENTITY_KEY") || refuse_kept_key "$request"
    { sync -- "$IDENTITY_KEY" && sync -- "$dir"; } \
      || fail "could not sync $IDENTITY_KEY and $dir, so its certificate request is not printed: run provision.sh --key again"
    printf '%s\n' "$request"
    printf 'ghost-wispr provision: kept %s, which an earlier --key made and no certificate is installed for; its certificate request is above\n' \
      "$IDENTITY_KEY" >&2
    return 0
  fi
  # The directories that mkdir -p makes.
  parent=$dir
  while [[ ! -e $parent && ! -L $parent ]]; do
    made+=("$parent")
    parent=$(dirname -- "$parent")
  done
  (umask 077 && mkdir -p -- "$dir") || fail "could not make $dir"
  chmod 0700 "$dir" || fail "could not make $dir mode 0700"
  for parent in "${made[@]}"; do
    sync -- "$(dirname -- "$parent")" || fail "could not sync the directory that holds $parent"
  done
  rm -f -- "$dir/.${IDENTITY_KEY##*/}.provision."* || fail "could not remove the temporary keys of runs cut short in $dir"
  tmp=$(mktemp -p "$dir" ".${IDENTITY_KEY##*/}.provision.XXXXXX") || fail "could not make a temporary file in $dir"
  if ! request=$(umask 077 && openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
    -keyout "$tmp" -subj /CN=ghost-wispr); then
    rm -f -- "$tmp"
    fail 'openssl could not make the key and its certificate request'
  fi
  if ! { chmod 0600 "$tmp" && durable_rename "$tmp" "$IDENTITY_KEY"; }; then
    # durable_rename syncs the file, renames it, then syncs the directory: with the temporary gone
    # and the key in place, only the directory's sync failed, and the key is whole.
    if [[ ! -e $tmp && -f $IDENTITY_KEY ]]; then
      fail "put the key in place as $IDENTITY_KEY, whole, but could not sync $dir, which holds it, so its certificate request is not printed: run provision.sh --key again, which syncs this key and prints its request"
    fi
    rm -f -- "$tmp"
    fail "could not put the key in place as $IDENTITY_KEY and sync it, so its certificate request is not printed"
  fi
  printf '%s\n' "$request"
  printf 'ghost-wispr provision: made %s; its certificate request is above\n' "$IDENTITY_KEY" >&2
}

# provision_certificate FILE installs the Pi's first certificate as DEPLOY_DIR/device.crt, once FILE
# is one PEM certificate whose public key is the key's. It reads the key as the Pi does
# (private_key_block), so a key that --key kept in a layout openssl's PEM reader does not take still
# gets its certificate. It refuses while device.crt exists: the nightly update installs each renewed
# certificate.
provision_certificate() {
  (($# == 1)) || fail 'usage: provision.sh --certificate FILE'
  require_service_user
  local file=$1 count certificate_key block key end
  [[ -f $IDENTITY_KEY ]] || fail "there is no key at $IDENTITY_KEY: run provision.sh --key first"
  [[ ! -e $DEPLOY_DIR/device.crt ]] \
    || fail "$DEPLOY_DIR/device.crt exists: the nightly update installs each renewed certificate; nothing was changed"
  [[ -f $file && -r $file ]] || fail "cannot read the certificate $file"
  count=$(grep -c -- '-----BEGIN CERTIFICATE-----' "$file") || count=0
  ((count == 1)) || fail "$file holds $count PEM certificates, not one; nothing was changed"
  certificate_key=$(openssl x509 -in "$file" -noout -pubkey 2>/dev/null) \
    || fail "$file is no PEM certificate; nothing was changed"
  block=$(private_key_block "$IDENTITY_KEY") || fail "cannot read the key $IDENTITY_KEY: $block"
  key=$(block_openssl "$block" pkey -inform DER -pubout 2>/dev/null) || fail "cannot read the public key of $IDENTITY_KEY"
  [[ -n $certificate_key && $certificate_key == "$key" ]] \
    || fail "the certificate in $file is for another key than $IDENTITY_KEY; nothing was changed"
  end=$(openssl x509 -in "$file" -noout -enddate) || fail "cannot read the end date of $file"
  sudo install -d -o "$SERVICE_USER" -g "$SERVICE_USER" -m 0750 "$DEPLOY_DIR" "$DEPLOY_DIR/data"
  put_file "$file" "$DEPLOY_DIR/device.crt" 0644 || fail "could not install $DEPLOY_DIR/device.crt"
  printf 'ghost-wispr provision: installed %s, not after %s\n' "$DEPLOY_DIR/device.crt" "${end#notAfter=}"
}

# provision_models DRIVE_ID installs the release's config with the shared drive DRIVE_ID, which
# syncs to the drive and turns GC on (pi-lib.sh's render_config_with_drive), and restarts the
# recorder. GC removes only local audio that Drive holds a copy of. The nightly update keeps the
# drive in each later release's config. .env is the nightly update's, and this step writes none: the
# restart refreshes it (ghost-wispr.service's update.sh secrets).
provision_models() {
  [[ $# -eq 1 ]] || fail "usage: provision.sh --models <shared-drive-id>"
  local drive_id=$1 overrides
  valid_drive_id "$drive_id" \
    || fail "shared-drive ID must be non-empty and contain only letters, numbers, hyphens, and underscores"
  require_service_user
  check_release_directory
  require_release_the_pi_runs
  use_runtime_dir
  [[ -f "$DEPLOY_DIR/ghost-wispr.yaml" && -f "$DEPLOY_DIR/.env" ]] \
    || fail "missing $DEPLOY_DIR/ghost-wispr.yaml or $DEPLOY_DIR/.env; run provision.sh first"
  overrides=$(config_override_names "$DEPLOY_DIR/.env") || fail "could not read $DEPLOY_DIR/.env"
  refuse_overrides "$DEPLOY_DIR/.env can set" 'remove each such line and run --models again' "$overrides"
  require_unit_files
  require_no_manager_override 'run --models again'

  make_staging_dir
  render_config_with_drive "$script_dir/ghost-wispr.yaml" "$drive_id" >"$staging_dir/ghost-wispr.yaml" \
    || fail "could not render the models configuration from $script_dir/ghost-wispr.yaml"
  printf 'ghost-wispr provision: --models installs the approved models configuration. Settings saved on the page stay in the local settings file, %s, and apply over it.\n' "$DEPLOY_DIR/ghost-wispr.local.yaml"
  put_file "$staging_dir/ghost-wispr.yaml" "$DEPLOY_DIR/ghost-wispr.yaml" 0640 || fail "could not install $DEPLOY_DIR/ghost-wispr.yaml"
  systemctl --user restart ghost-wispr.service
  printf 'ghost-wispr provision: installed models configuration and restarted ghost-wispr.service\n'
}

# route_overlap_check_script prints the route check, a POSIX sh program. It compares each IPv4
# network of the Pi (`ip -4 -o addr`, with tailscale0 left out) with each peer's PrimaryRoutes in
# `tailscale status --json` (IPv6 routes left out), because an accepted route that overlaps a network
# of the Pi would take the Pi's own traffic for that network. It exits 0 when it compared at least
# one network and no route overlaps one, and prints its one line on stdout only then; 1 when a route
# overlaps, naming each overlap on stderr; and 2 when it cannot compare, naming the step that failed.
# Two callers run it: the detached join, from $JOIN_ROUTE_CHECK, before it accepts the routes, and
# docs/pi-setup.md's "Accept the tailnet's subnet routes", on the Pi over ssh. It runs under dash,
# with no pipefail, so it checks each command's status itself. Its whole body is one function that
# its last line calls, so a program cut short runs nothing.
route_overlap_check_script() {
  cat <<'CHECK'
# Ghost Wispr's route check, printed by route_overlap_check_script in deploy/pi/provision.sh.
route_overlap_check() {
  not_accepting="ghost-wispr routes: not accepting the tailnet's subnet routes: an accepted route would take the Pi's own traffic for that network"
  cannot='ghost-wispr routes: cannot compare the routes with the networks of the Pi'
  newline='
'
  cannot_compare() { printf '%s\n' "$cannot: $1" "$not_accepting" >&2; exit 2; }
  networks=$(ip -4 -o addr) || cannot_compare "ip -4 -o addr failed (exit $?)"
  status=$(tailscale status --json) || cannot_compare "tailscale status --json failed (exit $?)"
  [ -n "$status" ] || cannot_compare "tailscale status --json printed nothing"
  # The status of a large tailnet can pass the 128 KiB limit for one argument, so jq reads it on
  # stdin, from the printf builtin.
  # jq prints the exit code on its first line, then the lines to print. Where a text from ip or
  # tailscale enters a value that a line prints, clean replaces each control or format character in
  # it with ?: the owner of a peer sets its HostName, a terminal runs the escape sequences in a line,
  # and a format character such as U+202E changes the order in which a terminal shows the text after
  # it. prefix and the tailscale0 filter read the raw texts.
  verdict=$(printf '%s\n' "$status" | jq -r -s --arg ip_lines "$networks" --arg cannot "$cannot" '
    def prefix:
      if test("^[0-9]{1,3}([.][0-9]{1,3}){3}/[0-9]{1,2}$") then
        split("/") as [$address, $bits]
        | ($address | split(".") | map(tonumber)) as $octets
        | ($bits | tonumber) as $bits
        | if all($octets[]; . <= 255) and $bits <= 32
          then {bits: $bits, number: ($octets[0] * 16777216 + $octets[1] * 65536 + $octets[2] * 256 + $octets[3])}
          else null end
      else null end;
    def size($bits): reduce range(32 - $bits) as $bit (1; . * 2);
    def overlap($a; $b): size([$a.bits, $b.bits] | min) as $size
      | ($a.number / $size | floor) == ($b.number / $size | floor);
    def refuse($step): "2\n\($cannot): \($step)";
    def clean: tostring | gsub("[[:cntrl:]\\p{Cf}]"; "?");
    [$ip_lines | split("\n")[] | select(test("[^ \t]"))
      | {line: clean, fields: [splits("[ \t]+") | select(. != "")]}
      | select(.fields[1] != "tailscale0")
      | . + {name: (.fields[1] | clean), address: (.fields[3] | clean), prefix: (.fields[3] // "" | prefix)}] as $networks
    | ($networks | map(select(.prefix == null)) | first) as $unread
    | if $unread != null then refuse("ip -4 -o addr gives no IPv4 address/prefix in field 4 of: \($unread.line)")
      elif ($networks | map(select(.name != "lo")) | length) == 0 then
        refuse("ip -4 -o addr gives no network other than lo and tailscale0")
      elif length != 1 then refuse("tailscale status --json gave \(length) JSON values, not one")
      elif .[0].BackendState != "Running" then
        refuse("BackendState is \(.[0].BackendState | clean), not Running")
      else
        [.[0].Peer // {} | .[] | (.HostName // "a peer with no HostName") as $host
          | .PrimaryRoutes // [] | .[] | select(contains(":") | not)
          | {route: clean, host: ($host | clean), prefix: prefix}] as $routes
        | ($routes | map(select(.prefix == null)) | first) as $unknown
        | if $unknown != null then refuse("the route \($unknown.route) of \($unknown.host) is no IPv4 or IPv6 prefix")
          else
            [$networks[] as $network | $routes[] as $route | select(overlap($network.prefix; $route.prefix))
              | "ghost-wispr routes: \($network.name) \($network.address) overlaps \($route.route) of \($route.host)"]
            | if length > 0 then "1\n" + join("\n")
              else "0\nghost-wispr routes: no route of a peer overlaps a network of the Pi: "
                + ($networks | map("\(.name) \(.address)") | join(", ")) + "; routes compared: "
                + (if $routes == [] then "none" else $routes | map("\(.route) of \(.host)") | join(", ") end)
              end
          end
      end
  ') || cannot_compare "jq could not read tailscale status --json (exit $?)"
  case $verdict in
    [012]"$newline"?*) ;;
    *) cannot_compare "jq gave no verdict" ;;
  esac
  code=${verdict%%"$newline"*}
  lines=${verdict#*"$newline"}
  if [ "$code" = 0 ]; then
    printf '%s\n' "$lines"
    exit 0
  fi
  printf '%s\n' "$lines" "$not_accepting" >&2
  exit "$code"
}
route_overlap_check
CHECK
}

if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
  return 0
fi
# Each mode runs as the transient system unit of a run (start_provision_unit); in it, systemd has
# set INVOCATION_ID, and a stop ends the run failed (pi-lib.sh's provision_stop_traps).
if [[ ${GHOST_WISPR_PROVISION_IN_UNIT:-} != 1 || -z ${INVOCATION_ID:-} ]]; then
  start_provision_unit "$@"
fi
provision_stop_traps
# The run's start, which start_provision_unit reads to tell a run that failed from one that never
# started. dd's conv=nocreat opens the caller's marker without O_CREAT, so the run makes no file in
# place of a marker that a caller removed when a signal ended it, and no check comes before the
# write for a removal to fall after (GPT-6.1 Sol's review of #208). Bash's > and <> create a file.
if [[ -n ${GHOST_WISPR_PROVISION_STARTED:-} ]]; then
  printf 'started\n' | dd of="$GHOST_WISPR_PROVISION_STARTED" conv=nocreat,notrunc status=none 2>/dev/null || true
fi
# The join again, now that this run holds the run's name: a join can have become active after the
# check before the start (GPT-6.1 Sol's review of #203, round 6). Before any mode changes a file.
refuse_busy "$PI_LIB_PROVISION_JOIN_UNIT"
case ${1:-} in
  --models)
    shift
    provision_models "$@"
    exit
    ;;
  --key)
    shift
    provision_key "$@"
    exit
    ;;
  --certificate)
    shift
    provision_certificate "$@"
    exit
    ;;
esac

(($# == 0)) || fail "$USAGE"
require_service_user
# The run's id, which names its Serve unit and its directory under JOIN_DIR: two runs never share
# one, as two runs in one second shared a name made of the time (Sol's review of #203, round 2).
RUN_ID=$(cat /proc/sys/kernel/random/uuid) && [[ $RUN_ID =~ ^[0-9a-f-]{36}$ ]] \
  || fail "could not read a run id from /proc/sys/kernel/random/uuid: nothing was changed"
readonly RUN_ID
readonly RUN_DIR="$JOIN_DIR/$RUN_ID"
readonly JOIN_TOKEN="$RUN_DIR/token" JOIN_ROUTE_CHECK="$RUN_DIR/route-overlap-check" SERVE_APPLY="$RUN_DIR/serve-apply"
use_runtime_dir
[[ -f $IDENTITY_KEY ]] || fail "there is no key at $IDENTITY_KEY: run provision.sh --key, then provision.sh --certificate FILE, first"
[[ -f $DEPLOY_DIR/device.crt ]] || fail "there is no certificate at $DEPLOY_DIR/device.crt: run provision.sh --certificate FILE first"

# The recorder inherits its user manager's environment. Reload the manager first, so that an
# environment.d or user.conf line written since its last reload counts.
systemctl --user daemon-reload \
  || fail "could not reload $SERVICE_USER's user manager: nothing was changed; start it (sudo systemctl start user@$(id -u "$SERVICE_USER").service) and run provision.sh again"
require_no_manager_override 'run provision.sh again'

# jq, which reads the manifest, comes with the packages.
sudo apt-get update
sudo apt-get install -y --no-install-recommends libportaudio2 ffmpeg lame jq curl
check_release_directory
read_pi_env
read_serve_conf
readonly TAILSCALE_HOSTNAME="$PI_HOST."
make_staging_dir

sudo install -d -o "$SERVICE_USER" -g "$SERVICE_USER" -m 0750 "$DEPLOY_DIR" "$DEPLOY_DIR/data"
install_credentials
compare_client_id

# plugdev opens the blink(1), input the power button and the Jabra's mute button and light, and
# audio the microphone and speaker: a lingering user service has no seat, so no seat rule gives it
# the ALSA devices.
groups_changed=false
for group in plugdev input audio; do
  if ! id -nG "$SERVICE_USER" | tr ' ' '\n' | grep -Fxq "$group"; then
    sudo usermod -aG "$group" "$SERVICE_USER"
    groups_changed=true
  fi
done

keep_verified_set

# The bootstrap files, and the release's update.sh, pi-lib.sh and pi.env, which the update that
# provision.sh starts below runs on. That update installs the rest of the release's deploy set, the
# udev rule, the logind setting and .env among them. The update's journal is printed from the time
# before the release's timer is installed: its schedule can have a time the installed timer lacks,
# such as 03:45, and the reload that loads it can start the update at once (systemd#16732).
update_started=$(date +%s)
install -d -m 0755 -- "$UNIT_DIR"
put_file "$script_dir/ghost-wispr-update-launcher.sh" "$DEPLOY_DIR/ghost-wispr-update-launcher.sh" 0755 \
  || fail "could not install the launcher"
for unit in ghost-wispr-update.service ghost-wispr-update.timer; do
  put_file "$script_dir/$unit" "$UNIT_DIR/$unit" 0644 || fail "could not install $unit"
done
# pi-lib.sh before update.sh, as update.sh orders the set: a run cut short between the two leaves the
# update.sh before beside the new library, and an update.sh beside a library that lacks a function
# it calls exits 2, so the launcher runs update.sh.prev.
put_file "$script_dir/pi-lib.sh" "$DEPLOY_DIR/pi-lib.sh" 0755 || fail "could not install pi-lib.sh"
put_file "$script_dir/update.sh" "$DEPLOY_DIR/update.sh" 0755 || fail "could not install update.sh"
put_file "$script_dir/pi.env" "$DEPLOY_DIR/pi.env" 0644 || fail "could not install pi.env"

if $groups_changed; then
  sudo systemctl restart "user@$(id -u "$SERVICE_USER").service"
fi
sudo loginctl enable-linger "$SERVICE_USER"
sudo systemctl start "user@$(id -u "$SERVICE_USER").service"
systemctl --user daemon-reload
systemctl --user enable --now ghost-wispr-update.timer

# The nightly update, now: it installs the latest release's whole deploy set and its secrets, and
# restarts the recorder on them. A start of the unit, never a run of the launcher or update.sh, so
# systemd joins it with a start of the timer at the same moment. The unit's lines are in the system
# journal: the Pi keeps no user journal. The run says how the update ended and names the command
# that reads this run's lines, as it copies no unit's lines into its own (GPT-6.1 Sol's review of
# #208, round 2).
printf 'ghost-wispr provision: starting the nightly update now (systemctl --user start ghost-wispr-update.service)\n'
update_status=0
systemctl --user start ghost-wispr-update.service || update_status=$?
update_journal="sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr-update.service --since=@$update_started"
((update_status == 0)) \
  || fail "the nightly update failed (systemctl --user start ghost-wispr-update.service exited $update_status); read this run's lines with: $update_journal; fix the cause and run provision.sh again"
printf "ghost-wispr provision: ghost-wispr-update.service, the nightly update, succeeded (exit 0); read this run's lines with: %s\n" "$update_journal"
systemctl --user enable ghost-wispr.service

apply_serve

# Whether the node is joined already, read in TAILSCALE_CALL_TIMEOUT s like each tailscale call: a
# read that hangs would hold the run, and refuse every later one, for good (Sol's review of #203,
# round 3).
if ! self_status=$(timeout --kill-after=5s "${TAILSCALE_CALL_TIMEOUT}s" tailscale status --self --json 2>/dev/null); then
  fail "could not read this device's tailnet status (tailscale status --self --json) before the join, in $TAILSCALE_CALL_TIMEOUT s: no join was started; run provision.sh again"
fi
if jq -e --arg hostname "$TAILSCALE_HOSTNAME" '
  .Self.Tags == ["tag:ghost-wispr"] and .Self.DNSName == $hostname
' <<<"$self_status" >/dev/null; then
  printf 'ghost-wispr provision: already joined as tag:ghost-wispr at %s\n' "$TAILSCALE_HOSTNAME"
  exit 0
fi

readonly token_audience="api.tailscale.com/$PI_TAILNET_CLIENT_ID"
# google-id-token prints the token alone on its standard output, which stays in id_token. Its error
# output reaches the run's output: it is the one line that says why the join cannot start (a
# certificate that no longer signs in, say), and it holds neither a token nor any part of what
# Google answered (internal/googleauth: impersonationError keeps only the status and the code,
# TestARefusedIDTokenQuotesNothingIAMSent; TestNoCredentialLogsItsTokenAtSDKDebug). The run's unit
# gets no GOOGLE_SDK_GO_LOGGING_LEVEL from its caller (PI_LIB_PROVISION_SETTINGS).
id_token=$(env \
  GOOGLE_API_USE_CLIENT_CERTIFICATE=false \
  "$DEPLOY_DIR/ghost-wispr" google-id-token --credentials "$DEPLOY_DIR/google-credentials.json" --audience "$token_audience")
[[ "$id_token" != *$'\n'* && "$id_token" == *.*.* ]] || fail "google-id-token did not return a JWT"
jwt_payload=${id_token#*.}
jwt_payload=${jwt_payload%%.*}
jwt_payload=${jwt_payload//-/+}
jwt_payload=${jwt_payload//_/\/}
case $((${#jwt_payload} % 4)) in
  2) jwt_payload+='==' ;;
  3) jwt_payload+='=' ;;
  1) fail "google-id-token returned an invalid JWT payload" ;;
esac
if ! decoded_payload=$(printf '%s' "$jwt_payload" | base64 --decode 2>/dev/null); then
  fail "google-id-token returned an undecodable JWT payload"
fi
if ! jq -e --arg subject "$PI_SERVICE_ACCOUNT_UNIQUE_ID" --arg audience "$token_audience" '
  .sub == $subject and (.aud == $audience or (.aud | type == "array" and index($audience)))
' <<<"$decoded_payload" >/dev/null; then
  fail "Google ID token subject or audience does not match the expected Tailscale identity"
fi

sudo install -d -o root -g root -m 0700 "$JOIN_DIR" "$RUN_DIR"
printf '%s' "$id_token" | sudo install -m 0600 /dev/stdin "$JOIN_TOKEN"
route_overlap_check_script | sudo install -o root -g root -m 0700 /dev/stdin "$JOIN_ROUTE_CHECK"
install_serve_apply
join_unit=$PI_LIB_PROVISION_JOIN_UNIT
# The join brings the node up with the tailnet's subnet routes off, `--accept-routes=false`:
# `tailscale up` refuses to leave out a setting that is not the default (tailscale v1.104.1,
# cmd/tailscale/cli/up.go, checkForAccidentalSettingReverts), and a re-join must not accept a route
# that now overlaps a network of the Pi. So only the route check turns the routes on, through
# `tailscale set --accept-routes` once it passed. The check runs even when Serve failed, as the
# routes do not depend on Serve, and the unit ends failed when up, the Serve apply or set failed or
# the check refused. Serve is set above for a node that is joined already, and again after the
# re-authentication: the join can start a new login profile, which would not carry the setting over,
# and a profile it keeps would keep the entries of the name the node had before. So the join runs
# serve-apply, as apply_serve does, which reads the recorder's status immediately before its reset,
# with each line of serve.conf as its arguments: the join runs after P2's command has removed the
# release's directory, so it reads no file of it. The join is the transient unit
# PI_LIB_PROVISION_JOIN_UNIT, outside this run's unit, so this run's end does not stop it, and a
# later run refuses while it is active (start_provision_unit). Its RuntimeMaxSec keeps a join that
# hangs from refusing every later run for good. It removes the token as soon as tailscale up ends,
# and its ExecStopPost removes the run's directory, the token's among its files, whatever stopped the
# unit: its end, a failure, a kill or its RuntimeMaxSec (Sol's review of #203, round 3: a killed or
# timed-out join left its token).
join_command="tailscale up --force-reauth --client-id='$PI_TAILNET_CLIENT_ID?ephemeral=false&preauthorized=true'"
join_command+=" --id-token=file:$JOIN_TOKEN --advertise-tags=tag:ghost-wispr --hostname=ghost-wispr --ssh --accept-routes=false;"
join_command+=" rc=\$?; rm -f $JOIN_TOKEN;"
join_command+=" if [ \$rc -eq 0 ]; then"
join_command+=" /bin/sh $SERVE_APPLY $STATUS_URL ${serve_words[*]} || rc=\$?;"
join_command+=" if /bin/sh $JOIN_ROUTE_CHECK; then tailscale set --accept-routes || rc=\$?; else rc=\$?; fi;"
join_command+=" fi; exit \$rc"
# The join's lines, a login URL that tailscale up prints among them, go to its unit's journal, and
# its re-authentication can end the SSH session: so the run names the journal before it starts it.
printf 'ghost-wispr provision: starting the tagged tailnet join as %s\n' "$join_unit"
printf "ghost-wispr provision: reconnect with Tailscale SSH, then check tailscale status and the join's lines, a login URL of tailscale up among them, with: sudo journalctl -u %s\n" "$join_unit"
# systemd-run(1): the service manager expands ${NAME} and $$ in the command's arguments unless
# --expand-environment=no, which systemd 254 added (Raspberry Pi OS Trixie has 257). The join
# command is shell code for the unit's /bin/sh, which must get it as written.
if ! sudo systemd-run --expand-environment=no --unit="$join_unit" --collect --property=RuntimeMaxSec="$JOIN_RUNTIME_MAX" \
  --property=ExecStopPost="/bin/rm -rf -- $RUN_DIR" /bin/sh -c "$join_command"; then
  sudo rm -rf -- "$RUN_DIR"
  fail "could not start the join unit $join_unit (systemd-run failed): its token is removed, and the Pi did not join; run provision.sh again"
fi
