#!/usr/bin/env bash
# The Pi update rehearsal: check c-update-boundary of dispatch://INFRA-8157 on a real isolated
# development deployment, a GitHub-hosted ubuntu-24.04-arm runner made into the office Pi. The
# deploy-rehearsal job of .github/workflows/release.yml runs it for a pull request:
#
#   rehearse.sh --head DIR --report FILE
#
# DIR holds the pull request's release build as release.yml's release job uploads it:
# ghost-wispr-linux-arm64 and ghost-wispr-pi-deploy.tar.gz, each with its .sha256. FILE gets the
# report, and rehearsal-fixtures/ beside it the Serve answers captured for update_test.sh.
#
# It installs the published Latest with that release's own update.sh into a deploy directory with
# no release installed (S1), lets that updater install the head release (S2), and runs the head's
# updater through the provisioning window P and scenarios S3 to S7, with the real recorder binary,
# the real systemd user manager, and the real tailscaled and tailscale CLI of the release the office
# Pi runs, tailscaled in TUN mode. That tailscaled logs in to tailscale's own test control server,
# deploy/pi/rehearsal/control, never to the company tailnet, and serves a certificate of a test CA
# placed in its own certificate store (the architect's decision D1,
# dispatch://INFRA-8157/comment/9e2555db-0c75-45f8-afc4-86c40bb7d670, and its correction
# dispatch://INFRA-8157/comment/2349b265-a414-450d-9a81-e46e202bf82b). At tailscale v1.104.6:
# - TS_DEBUG_ACME_DIRECTORY_URL is a URL that is not the default, so tailscaled admits the placed
#   leaf, whose CA is none of its roots (feature/acme/certstore.go:461-471);
# - TS_CERT_SHARE_MODE=ro, so tailscaled returns the stored pair before its renewal check, which
#   would call that ACME directory (feature/acme/cert.go:121-124, envknob/envknob.go:455-458);
# - the store is <state dir>/certs/<domain>.crt and .key for a tailscaled with a file state
#   (feature/acme/certstore.go:64-104, 135-154, 284-289), and the state dir is /var/lib/tailscale,
#   the directory of the unit's --state (cmd/tailscaled/tailscaled.go:444-455);
# - a connection from the machine itself to its own Tailscale address reaches Serve through
#   tailscaled's kernel listener (ipn/ipnlocal/serve.go:116-125), as the updater's read does on the
#   Pi.
# The runner trusts the test CA in its system store, so the updater checks the certificate by the
# system roots, as it does on the Pi; S6b takes the CA out again. The node joins as
# tag:ghost-wispr, as the office Pi is joined (the control program's TagOwners).
#
# After S7, deploy/pi/rehearsal/endpoint-scenes.sh runs failed-start rollbacks whose restored
# endpoint still fails backend or TLS verification (R1), earlier-owned mapping failures (E1 to
# E6), an unrelated replacement (E7), uncertain cleanup (E8), recovery, the stale endpoint record on
# the install path and the current path and its write failures (R2 to R5), and the negative
# controls with update.sh of old70 (O0 to O5) and a deliberately wrong copy of update.sh (V1, V2).
# deploy/pi/rehearsal/provisioning-scenes.sh then runs the release's own provision.sh as
# ghost-wispr on a baseline of its own (P1 to P9): a real timer that fires at its first
# daemon-reload and its explicit start that joins that run, with the fixed scripts and with old70's,
# the next timer run, and a bad backend in a live window with the fixed update.sh and a
# deliberately broken copy; then S8 proves the update-only deployment back. The fixture sets, the
# copied script variants and the real faults are deploy/pi/rehearsal/fixtures.sh's. A negative
# control drives the same validation function as the scene it controls, and passes only when that
# validation fails on the assertions it names.
#
# Each line it prints about a step reads "rehearsal: <step>: ok" or "rehearsal: <step>: FAILED
# <why>", so the job's log alone says which step failed. The steps before S1 prove the setup, and
# any failure there stops the run. Above all, when tailscaled does not serve the placed pair, the
# run stops and says which request failed and how: D1 starts no other route without the
# architect's decision. A scenario's assertion that fails is printed and counted, the run goes on
# while the recorder still answers, and it exits 1 when any assertion failed. A timer event or a
# join that was not observed is a failed assertion, never a pass.
#
# It prints, and writes in the report, commits, exit codes, states, Serve's shape (ports, paths
# and kinds of handler, as pi-lib.sh's serve_lines_from_status ... shape prints them), hashes,
# counts, systemd's invocation IDs and timestamps, and assertions about the update's and
# provision.sh's lines. It never copies those raw lines into the report, and prints no credential,
# token, key or secret value: the synthetic ones the provisioning scenes make stay in its scratch
# directory. The update-only runner has no credential: pi-secrets fails, so each update-only run
# exits 10 and raises the launcher's failure count. The report therefore judges each scenario by
# its assertions and state, not by the exit code alone.
#
# It changes the machine for good: packages, tailscaled, the system trust store, iptables,
# journald's and logind's settings, linger. So it refuses to run anywhere but a GitHub Actions
# arm64 runner that has no /opt/ghost-wispr. What its scenes change for a while (iptables rules, a
# bind mount, the ghost-wispr account, /etc/hosts, apt's source lists, the update-only deploy
# directory set aside) it undoes at the end, also of a failed run.
set -eEuo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly pi_dir=$repo_root/deploy/pi

# The tailscale release the office Pi runs, its clientVersion as the tailnet's device list gave it
# on 2026-12-06T08:02Z, and the SHA-256 of
# pkgs.tailscale.com's static arm64 tarball of that release (its .sha256 there, read 2026-12-06;
# the tarball's tailscale and tailscaled carry that clientVersion). deploy/pi/rehearsal/control's
# go.mod names the same release of tailscale.com.
readonly TS_VERSION=1.104.6
readonly TS_LONG_VERSION=1.104.6-t3b273a64c-gdf9d2ed85
readonly TS_TARBALL_SHA256=d0e4f297da3c428d02162c6235b9948e4ddc245c64502b7b05647da9b96a0971
readonly DEPLOY_DIR=/opt/ghost-wispr
readonly UNIT_DIR=$HOME/.config/systemd/user
# The node's name and certificate domain on the control server (deploy/pi/rehearsal/control).
readonly DOMAIN=ghost-wispr.example-tailnet.ts.net
# Not tailscale's default, Let's Encrypt, so tailscaled admits the test CA's leaf; .invalid never
# resolves, so a renewal that ran after all would fail at once and reach no ACME server.
readonly ACME_DIRECTORY_URL=https://acme.rehearsal.invalid/directory
readonly CA_STORE_FILE=/usr/local/share/ca-certificates/ghost-wispr-rehearsal.crt
readonly RELEASES_URL=http://127.0.0.1:18080
readonly RELEASE_PORT=18080
readonly ASSETS=(ghost-wispr-pi-deploy.tar.gz ghost-wispr-pi-deploy.tar.gz.sha256 ghost-wispr-linux-arm64
  ghost-wispr-linux-arm64.sha256)
readonly SERVE_443_TARGET=http://127.0.0.1:8080
# The release's 8443 line (deploy/pi/files/serve.conf), as serve_lines_from_status prints it.
readonly RELEASE_LINE='8443 http://127.0.0.1:8090'
# The update's write probe and the boundary's refusal (the contract of dispatch://INFRA-8157).
readonly PROBE_PATH=/api/sessions/ghost-wispr-update-write-probe
readonly REFUSAL='the read-only endpoint serves recording reads only'
readonly LISTENER_HEADER=X-Ghost-Wispr-Listener
# The unrelated handlers: 10443's for the whole run, and 8443's in S5. Their text is the
# rehearsal's own, so an update line or a record that held it would show a handler's value.
readonly UNRELATED_TEXT=rehearsal-unrelated-10443
readonly OCCUPYING_TEXT=rehearsal-unrelated-8443
# An operator's own line of .env, which update.sh keeps (pi-lib.sh's env_kept_lines): the
# override that the Pi's config names (deploy/pi/files/ghost-wispr.yaml, jabra_mute_button).
readonly OPERATOR_LINE=GHOST_WISPR_JABRA_MUTE_BUTTON=false
readonly SEED_PREFIX=rehearsal-seed-
# The tag of the office Pi's node, which provision.sh checks (.Self.Tags), and the rehearsal's
# iptables rules' comment prefix, by which it reads each rule's count and removes every one.
readonly PI_TAG=tag:ghost-wispr
readonly RULE_TAG=ghost-wispr-rehearsal-
# The commit before the provisioning window's and the endpoint record's fixes (dispatch://INFRA-8157):
# its update.sh, provision.sh and pi-lib.sh are the negative controls' scripts, fetched at run time
# (deploy/pi/rehearsal/fixtures.sh, fetch_old70) and checked against these SHA-256s.
readonly OLD70_COMMIT=70b2d08a5e0ba575fa61e9b50a5b0bc724c8a795
declare -rA OLD70_SHA256=(
  [update.sh]=f2b4529c0d371d363a7c25e5a2c953a8bc9c2803181c201e65e66a552a148532
  [provision.sh]=313ba8b8a2fca340ec70e68765c5ebfa726010d22003528049df91ef355c8166
  [pi-lib.sh]=d9ca2b2bca1fb7b5ce539bae08fe5e732062ad19b5a62f92af518490e9871e51
)
# The neutral pi.env of the real provisioning scenes' fixture sets.
readonly PROVISIONING_PI_ENV=$pi_dir/rehearsal/provisioning-pi.env

usage() {
  printf 'usage: rehearse.sh --head DIR --report FILE\n' >&2
  exit 2
}

head_dir='' report_file=''
while (($#)); do
  case $1 in
    --head)
      (($# >= 2)) || usage
      head_dir=$2
      shift 2
      ;;
    --report)
      (($# >= 2)) || usage
      report_file=$2
      shift 2
      ;;
    *) usage ;;
  esac
done
[[ -n $head_dir && -n $report_file ]] || usage

if [[ ${GITHUB_ACTIONS:-} != true || ${RUNNER_ENVIRONMENT:-} != github-hosted \
  || $(uname -m) != aarch64 || -e $DEPLOY_DIR || -e /var/lib/tailscale/tailscaled.state ]]; then
  printf 'rehearsal: preflight: FAILED use a fresh GitHub-hosted arm64 runner with no recorder or tailscale state: %s must not exist\n' \
    "$DEPLOY_DIR" >&2
  exit 2
fi
# The real provisioning scenes make the account provision.sh requires and remove it after them:
# refuse a runner where it, or what they make for it, exists already.
if getent passwd ghost-wispr >/dev/null || [[ -e /home/ghost-wispr || -e /run/ghost-wispr-join ]]; then
  printf 'rehearsal: preflight: FAILED the account ghost-wispr, /home/ghost-wispr or /run/ghost-wispr-join exists, which the rehearsal did not make\n' >&2
  exit 2
fi

# shellcheck source=deploy/pi/pi-lib.sh
source "$pi_dir/pi-lib.sh"
# shellcheck source=deploy/pi/rehearsal/fixtures.sh
source "$pi_dir/rehearsal/fixtures.sh"
# shellcheck source=deploy/pi/rehearsal/endpoint-scenes.sh
source "$pi_dir/rehearsal/endpoint-scenes.sh"
# shellcheck source=deploy/pi/rehearsal/provisioning-scenes.sh
source "$pi_dir/rehearsal/provisioning-scenes.sh"

head_dir=$(cd -- "$head_dir" && pwd)
report_dir=$(cd -- "$(dirname -- "$report_file")" && pwd)
report_file=$report_dir/$(basename -- "$report_file")
readonly head_dir report_dir report_file
readonly fixtures_dir=$report_dir/rehearsal-fixtures
work=$(mktemp -d "${TMPDIR:-$RUNNER_TEMP}/rehearsal.XXXXXX")
readonly work
mkdir -p -- "$fixtures_dir"
: >"$report_file"

current_step='preflight' scenario='' failures=0 background=()
head_commit='' current_commit='' current_tag='' failed_commit='' ip4='' control_url=''
head_manifest_sha='' current_manifest_sha='' failed_manifest_sha=''
update_exit='' update_lines='' update_started=0 leaf_fingerprint='' local_yaml_sha='' baseline_ports_hash=''
seed_db=$DEPLOY_DIR/data/ghost-wispr.db seed_audio='' seed_sessions_hash='' seed_segments_hash='' seed_audio_sha=''
provision_marker='' scenario_started=0 update_pid='' tailscaled_stopped=false
# A command prefix for files of the deploy directory: sudo while ghost-wispr's baseline holds it.
deploy_sudo=()
# A negative control's mode: pass and fail record each assertion's outcome instead of counting
# it, and end_control passes only when the named assertions failed.
control_mode=false control_name=''
declare -A control_outcome=()

# --- Printing.

# say prints to the run's own standard output, kept as fd 3, so a line of a step, its FAILED line
# above all, reaches the job's log also from inside a command whose output goes elsewhere
# (run_cmd ... >/dev/null).
exec 3>&1
say() { printf 'rehearsal: %s\n' "$*" >&3; }
report() { printf '%s\n' "$@" >>"$report_file"; }

# step NAME starts a step of the setup; ok ends it, and die stops the run with the step's FAILED line.
step() {
  current_step=$1
  say "$1: started"
}
ok() {
  say "$current_step: ok${1:+ ($1)}"
  report "- $current_step: ok${1:+ ($1)}"
}
die() {
  say "$current_step: FAILED $*"
  report "- $current_step: FAILED $*"
  exit 1
}

# A command that fails outside a test stops the run with the step and the line. In a subshell it
# only ends the subshell: the caller's line then fails and says so.
on_error() {
  if ((BASH_SUBSHELL > 0)); then
    exit 1
  fi
  die "line $1 failed: $2"
}
trap 'on_error "$LINENO" "$BASH_COMMAND"' ERR

finish() {
  local status=$? pid
  trap - ERR
  if [[ -n $provision_marker ]]; then
    rm -f -- "$provision_marker"
  fi
  # A failed scene can end the run with a fault in place: undo each, and put the update-only
  # deployment back, before the scratch directory goes.
  undo_faults || true
  teardown_provisioning || true
  for pid in "${background[@]}"; do
    kill "$pid" 2>/dev/null || true
  done
  for pid in "${background[@]}"; do
    wait "$pid" 2>/dev/null || true
  done
  rm -rf -- "$work"
  report "" "## Result" ""
  if ((status == 0 && failures == 0)); then
    report "Every step and assertion passed."
    say "done: ok"
  else
    report "FAILED: $failures assertions failed; the run ended with exit $status in the step $current_step."
    say "done: FAILED $failures assertions failed, exit $status in the step $current_step"
    ((status != 0)) || status=1
  fi
  exit "$status"
}
trap finish EXIT

# begin_scenario NAME TITLE starts a scenario; pass, fail, expect and expect_eq record its
# assertions, and fact a value it observed.
begin_scenario() {
  scenario=$1 current_step=$1 scenario_started=$(date +%s)
  say "$1: started: $2"
  report "" "## $1: $2" ""
}
pass() {
  if $control_mode; then
    control_outcome[$1]=passed
    say "$scenario: control observed: $1: ok"
    report "  - control observed: $1: ok"
    return 0
  fi
  say "$scenario: $1: ok"
  report "- $1: ok"
}
fail() {
  if $control_mode; then
    control_outcome[$1]=failed
    say "$scenario: control observed: $1: FAILED $2"
    report "  - control observed: $1: FAILED $2"
    return 0
  fi
  say "$scenario: $1: FAILED $2"
  report "- $1: FAILED $2"
  failures=$((failures + 1))
}
# begin_control NAME starts a negative control, NAME the deliberately wrong script it runs: the
# scene's own validation follows, and its assertions are recorded, not counted. With no NAME it
# does nothing, so a scene and its control share one body.
begin_control() {
  [[ -n ${1:-} ]] || return 0
  control_mode=true control_name=$1 control_outcome=()
  say "$scenario: negative control ($1): the scene's own validation follows, and must fail"
  report "" "  Negative control ($1): the scene's own validation, which must fail:" ""
}
# end_control ASSERTION... ends it: the control passes for each ASSERTION that failed, and fails
# for each that passed or did not run.
end_control() {
  local want outcome
  $control_mode || return 0
  control_mode=false
  report ''
  for want in "$@"; do
    outcome=${control_outcome[$want]:-not checked}
    if [[ $outcome == failed ]]; then
      pass "negative control: $control_name fails '$want'"
    else
      fail "negative control: $control_name fails '$want'" "that assertion $outcome"
    fi
  done
}
# expect WHAT WHY COMMAND...: COMMAND succeeds, or the assertion WHAT fails with WHY.
expect() {
  local what=$1 why=$2
  shift 2
  if "$@"; then pass "$what"; else fail "$what" "$why"; fi
}
expect_eq() {
  if [[ $3 == "$2" ]]; then pass "$1"; else fail "$1" "want ${2:-nothing}, have ${3:-nothing}"; fi
}
fact() {
  say "$scenario: $1: ${2:-none}"
  report "- $1: \`${2:-none}\`"
}
# run_cmd COMMAND... runs a command of the scenario and writes it in the report, for its evidence.
run_cmd() {
  note_cmd "$@"
  "$@"
}
note_cmd() {
  local command
  printf -v command '%q ' "$@"
  say "$scenario: run: ${command% }"
  report "    \$ ${command% }"
}
# note TEXT writes a step of the scenario that is not one command, in words.
note() {
  say "$scenario: $1"
  report "    # $1"
}

# --- Reading the state.

sha256() { sha256sum -- "$1" | cut -c1-64; }
hash_text() { sha256sum | cut -c1-64; }
json_true() { jq -e "$1" <<<"$2" >/dev/null 2>&1; }
not() { ! "$@"; }

verified_commit() {
  "${deploy_sudo[@]}" sed -n '1s/^commit //p' "$DEPLOY_DIR/deploy.verified" 2>/dev/null || true
}
version_commit() {
  curl -fsS --max-time 10 "http://127.0.0.1:$1/api/version" 2>/dev/null | jq -r '.commit // empty' 2>/dev/null || true
}
# wait_for_commit PORT COMMIT SECONDS: the listener on PORT answers /api/version with COMMIT.
wait_for_commit() {
  local deadline=$(($(date +%s) + $3))
  while (($(date +%s) < deadline)); do
    [[ $(version_commit "$1") == "$2" ]] && return 0
    sleep 2
  done
  return 1
}
recorder_active() { systemctl --user is-active --quiet ghost-wispr.service; }
main_pid() { systemctl --user show -p MainPID --value ghost-wispr.service; }
serve_json() { sudo -n tailscale serve status --json 2>/dev/null; }
serve_shape() {
  local shape
  shape=$(serve_lines_from_status "$1" "$DOMAIN" shape) || {
    printf 'a shape serve_lines_from_status does not read'
    return 0
  }
  printf '%s' "${shape//$'\n'/; }"
}
has_8443() { json_true '(.TCP // {}) | has("8443")' "$1"; }
no_funnel_8443() { json_true '[(.AllowFunnel // {}) | to_entries[] | select((.key | endswith(":8443")) and .value)] | length == 0' "$1"; }
serves_release_line() { serve_lines_from_status "$1" "$DOMAIN" 2>/dev/null | grep -qxF -- "$RELEASE_LINE"; }
# outside_8443_hash JSON: the hash of the Serve setting with every part of port 8443 taken out.
outside_8443_hash() {
  jq -S -c 'def drop: with_entries(select(.key != "8443" and (.key | endswith(":8443") | not)));
    (if .TCP then .TCP |= drop else . end) | (if .Web then .Web |= drop else . end)
    | (if .AllowFunnel then .AllowFunnel |= drop else . end)' <<<"$1" | hash_text
}
# ports_hash JSON: the hash of ports 443 and 10443 of the Serve setting, with their handlers' values.
ports_hash() {
  jq -S -c '{TCP: ((.TCP // {}) | with_entries(select(.key == "443" or .key == "10443"))),
    Web: ((.Web // {}) | with_entries(select(.key | test(":(443|10443)$"))))}' <<<"$1" | hash_text
}
whole_hash() { printf '%s' "$1" | hash_text; }
record_json() {
  curl -fsS --max-time 10 http://127.0.0.1:8080/api/status 2>/dev/null \
    | jq -c '.read_only_endpoint // empty | {endpoint, release, commit, checked_at, state, sessions_counted, write_refused}' \
      2>/dev/null || true
}
record_file_sha() {
  local sum
  sum=$("${deploy_sudo[@]}" sha256sum -- "$DEPLOY_DIR/read-only-endpoint.json" 2>/dev/null) || {
    printf 'absent'
    return 0
  }
  printf '%s' "${sum%% *}"
}
# header_value FILE NAME prints the value of the header NAME in the headers curl wrote to FILE.
header_value() {
  awk -v name="${2,,}" '{ sub(/\r$/, "") } { i = index($0, ":") }
    i && tolower(substr($0, 1, i - 1)) == name { v = substr($0, i + 1); sub(/^ */, "", v) } END { print v }' "$1"
}
# through_serve PORT PATH [CURL ARGUMENT...] sends a request through Serve to PORT, as a tailnet
# client of the device does, with the device's name and the system roots, and sets via_status,
# via_curl_exit, via_headers and via_body.
through_serve() {
  local port=$1 path=$2
  shift 2
  via_headers=$work/via.headers via_body=$work/via.body via_curl_exit=0
  : >"$via_headers"
  : >"$via_body"
  via_status=$(curl -sS --max-time 20 --resolve "$DOMAIN:$port:$ip4" -D "$via_headers" -o "$via_body" \
    -w '%{http_code}' "$@" "https://$DOMAIN:$port$path" 2>"$work/via.err") || via_curl_exit=$?
}
via_error() { tr '\n' ' ' <"$work/via.err"; }
client_read_commit() {
  through_serve 8443 /api/version
  jq -r '.commit // empty' "$via_body" 2>/dev/null || true
}
endpoint_installed() {
  local json
  json=$(serve_json) || return 1
  serves_release_line "$json" && [[ $(client_read_commit) == "$head_commit" ]]
}
seed_hash() {
  local query
  case $1 in
    sessions) query="SELECT * FROM sessions WHERE id LIKE '$SEED_PREFIX%' ORDER BY id" ;;
    segments) query="SELECT session_id, speaker, text, start_time, end_time, timestamp FROM segments WHERE session_id LIKE '$SEED_PREFIX%' ORDER BY id" ;;
  esac
  sqlite3 -json -readonly "$seed_db" "$query" 2>/dev/null | hash_text
}
# no_provision_run: nothing shows a run of provision.sh during this scenario: no unit of a run or
# its join in systemd, none in the journal since the scenario began, no join directory, and none of
# the credential files only provision.sh writes. It reads the journal of this scenario's window
# alone: the real provisioning scenes (deploy/pi/rehearsal/provisioning-scenes.sh) ran provision.sh
# on purpose, on a baseline of their own, and their lines stay in the journal.
no_provision_run() {
  [[ -z $(systemctl list-units --all --plain --no-legend 'ghost-wispr-provision*' 2>/dev/null) ]] \
    && [[ -z $(sudo journalctl -q --no-pager -n 1 --since "@$scenario_started" -u 'ghost-wispr-provision*' 2>/dev/null) ]] \
    && [[ ! -e /run/ghost-wispr-join && ! -e $DEPLOY_DIR/google-credentials.json && ! -e $DEPLOY_DIR/certificate_config.json ]]
}

# add_rule NAME MATCH... inserts an iptables rule at the top of OUTPUT, tagged NAME by a comment;
# rule_packets NAME prints the packets it counted, 0 when there is no such rule; del_rule NAME
# removes it. undo_faults removes every tagged rule, also after a failed scene.
add_rule() {
  local name=$1
  shift
  run_cmd sudo iptables -I OUTPUT -m comment --comment "$RULE_TAG$name" "$@"
}
rule_packets() {
  local packets
  packets=$(sudo iptables -L OUTPUT -v -n -x 2>/dev/null | awk -v tag="/* $RULE_TAG$1 */" 'index($0, tag) { print $1; exit }') \
    || packets=''
  printf '%s' "${packets:-0}"
}
del_rule() {
  local line words
  line=$(sudo iptables -S OUTPUT 2>/dev/null | grep -F -- "--comment $RULE_TAG$1 " | head -n 1) || line=''
  [[ -n $line ]] || return 0
  read -ra words <<<"$line"
  words[0]=-D
  run_cmd sudo iptables "${words[@]}"
}

# undo_faults removes what a scene put in place for a while and a failed scene can leave: every
# tagged iptables rule, a bind mount of the record file, a stopped tailscaled.
undo_faults() {
  local line words
  while IFS= read -r line; do
    [[ $line == *"--comment $RULE_TAG"* ]] || continue
    read -ra words <<<"$line"
    words[0]=-D
    sudo iptables "${words[@]}" 2>/dev/null || true
  done < <(sudo iptables -S OUTPUT 2>/dev/null || true)
  while mountpoint -q -- "$DEPLOY_DIR/read-only-endpoint.json" 2>/dev/null; do
    sudo umount -- "$DEPLOY_DIR/read-only-endpoint.json" 2>/dev/null || break
  done
  if $tailscaled_stopped; then
    sudo systemctl start tailscaled 2>/dev/null || true
    tailscaled_stopped=false
  fi
}

# --- The setup.

# extract_set TARBALL DIR unpacks a release's deploy set into DIR.
extract_set() {
  mkdir -p -- "$2"
  tar -xzf "$1" -C "$2" --strip-components=1
}

# check_release DIR NAME: DIR's assets match their .sha256 and the binary is the one the manifest
# names; it sets release_commit and release_manifest_sha from the set it unpacks into $work/NAME-set.
check_release() {
  local dir=$1 name=$2 manifest
  (cd -- "$dir" && sha256sum --quiet -c ghost-wispr-linux-arm64.sha256 ghost-wispr-pi-deploy.tar.gz.sha256) \
    || die "an asset in $dir does not match its .sha256"
  extract_set "$dir/ghost-wispr-pi-deploy.tar.gz" "$work/$name-set"
  manifest=$work/$name-set/manifest.json
  release_commit=$(jq -r '.commit // empty' "$manifest")
  [[ $release_commit =~ ^[0-9a-f]{40}$ ]] || die "the $name set's manifest.json names no commit"
  [[ $(sha256 "$dir/ghost-wispr-linux-arm64") == "$(jq -r .binary_sha256 "$manifest")" ]] \
    || die "the $name binary is not the one its manifest.json names"
  release_manifest_sha=$(sha256 "$manifest")
}

write_release_json() { # NAME TAG COMMIT
  jq -n --arg tag "$2" --arg commit "$3" --arg base "$RELEASES_URL/$1" \
    '{tag_name: $tag, target_commitish: $commit,
      assets: [$ARGS.positional[] | {name: ., browser_download_url: "\($base)/\(.)"}]}' \
    --args "${ASSETS[@]}" >"$work/releases/$1/release.json"
}

setup_packages() {
  step 'runtime libraries'
  local apt=(sudo DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=5)
  if ! { "${apt[@]}" update && "${apt[@]}" install -y --no-install-recommends libportaudio2 ffmpeg lame jq curl \
    sqlite3 iptables openssl python3 ca-certificates; } >"$work/apt.log" 2>&1; then
    tail -n 20 "$work/apt.log"
    die 'apt-get could not install the packages'
  fi
  ok "libportaudio2, ffmpeg and lame, the runtime packages provision.sh's apt-get install names, and jq, curl, sqlite3, iptables, openssl, python3"
}

setup_head_release() {
  step 'head release'
  local name
  for name in "${ASSETS[@]}"; do
    [[ -f $head_dir/$name ]] || die "$head_dir has no $name"
  done
  check_release "$head_dir" head
  head_commit=$release_commit head_manifest_sha=$release_manifest_sha
  mkdir -p -- "$work/releases/head"
  for name in "${ASSETS[@]}"; do
    ln -s -- "$head_dir/$name" "$work/releases/head/$name"
  done
  install -m 0755 -- "$head_dir/ghost-wispr-linux-arm64" "$work/head-binary"
  report "" "## Releases" "" \
    "- head: build commit \`$head_commit\` (pull request head \`${REHEARSAL_PR_HEAD_SHA:-unknown}\`), manifest.json SHA-256 \`$head_manifest_sha\`, tarball SHA-256 \`$(sha256 "$head_dir/ghost-wispr-pi-deploy.tar.gz")\`, binary SHA-256 \`$(sha256 "$head_dir/ghost-wispr-linux-arm64")\`"
  ok "build commit $head_commit, manifest.json SHA-256 $head_manifest_sha"
}

# Read the published Latest without an authentication token. The loopback release JSON keeps its
# immutable target_commitish and changes only the asset URLs to the verified local copies.
setup_current_release() {
  step 'current release (the published Latest)'
  local latest name url dir=$work/releases/current
  latest=$(curl -fsS --max-time 30 https://api.github.com/repos/sjawhar/ghost-wispr/releases/latest) \
    || die 'the public releases/latest API did not answer'
  current_tag=$(jq -er '.tag_name' <<<"$latest")
  current_commit=$(jq -er '.target_commitish | select(test("^[0-9a-f]{40}$"))' <<<"$latest") \
    || die 'Latest does not name an immutable 40-hex commit'
  mkdir -p -- "$dir"
  for name in "${ASSETS[@]}"; do
    url=$(jq -er --arg name "$name" '.assets[] | select(.name == $name) | .browser_download_url' <<<"$latest")
    curl -fsSL --max-time 300 -o "$dir/$name" "$url" || die "could not download $name of Latest"
  done
  check_release "$dir" current
  [[ $release_commit == "$current_commit" ]] || die 'Latest and its manifest name different commits'
  current_manifest_sha=$release_manifest_sha
  report "- current: commit \`$current_commit\`, manifest.json SHA-256 \`$current_manifest_sha\`, tarball SHA-256 \`$(sha256 "$dir/ghost-wispr-pi-deploy.tar.gz")\`, binary SHA-256 \`$(sha256 "$dir/ghost-wispr-linux-arm64")\`"
  ok "commit $current_commit, manifest.json SHA-256 $current_manifest_sha"
}

# The failed-start release of S4: the head set, packed by build-deploy-tarball.sh with a stub binary
# and a commit that is no commit of the repository. The build runs `BINARY link-versions`
# (build-deploy-tarball.sh:80-92), so the stub answers it byte for byte as the head binary does, and
# exits 1 on every other start.
setup_failed_start_release() {
  step 'failed-start release (S4)'
  local stub=$work/failed-start-stub dir=$work/releases/failed-start code=0 stub_code=0 out_b64 err_b64
  "$work/head-binary" link-versions </dev/null >"$work/link-versions.out" 2>"$work/link-versions.err" || code=$?
  out_b64=$(base64 -w0 "$work/link-versions.out")
  err_b64=$(base64 -w0 "$work/link-versions.err")
  cat >"$stub" <<EOF
#!/bin/sh
# The failed-start release of the Pi update rehearsal (deploy/pi/rehearse.sh, S4): it answers
# link-versions as the head binary does, and exits 1 on every other start.
if [ "\$#" -eq 1 ] && [ "\$1" = link-versions ]; then
  printf '%s' '$out_b64' | base64 -d
  printf '%s' '$err_b64' | base64 -d >&2
  exit $code
fi
exit 1
EOF
  chmod 0755 "$stub"
  "$stub" link-versions </dev/null >"$work/stub.out" 2>"$work/stub.err" || stub_code=$?
  if ! cmp -s "$work/stub.out" "$work/link-versions.out" \
    || ! cmp -s "$work/stub.err" "$work/link-versions.err" || ((stub_code != code)); then
    die 'the stub does not answer link-versions as the head binary does'
  fi
  stub_code=0
  "$stub" >/dev/null 2>&1 || stub_code=$?
  ((stub_code == 1)) || die "the stub exits $stub_code on a start, not 1"
  failed_commit=$(printf 'ghost-wispr rehearsal failed-start release of %s' "$head_commit" | sha1sum | cut -c1-40)
  mkdir -p -- "$dir"
  bash "$pi_dir/build-deploy-tarball.sh" "$failed_commit" "$stub" "$dir" >"$work/failed-start-build.log" 2>&1 \
    || die "build-deploy-tarball.sh failed: $(tail -n 3 "$work/failed-start-build.log" | tr '\n' ' ')"
  install -m 0755 -- "$stub" "$dir/ghost-wispr-linux-arm64"
  (cd -- "$dir" && sha256sum ghost-wispr-linux-arm64 >ghost-wispr-linux-arm64.sha256)
  check_release "$dir" failed-start
  [[ $release_commit == "$failed_commit" ]] || die "the failed-start manifest names $release_commit, not $failed_commit"
  failed_manifest_sha=$release_manifest_sha
  report "- failed-start (S4): commit \`$failed_commit\` (no commit of the repository), manifest.json SHA-256 \`$failed_manifest_sha\`; its binary answers link-versions with exit $code as the head binary does, and exits 1 on every other start"
  ok "commit $failed_commit, manifest.json SHA-256 $failed_manifest_sha, link-versions exit $code as the head binary's"
}

setup_release_server() {
  step 'release server on loopback'
  write_release_json current "$current_tag" "$current_commit"
  write_release_json head rehearsal-head "$head_commit"
  write_release_json failed-start rehearsal-failed-start "$failed_commit"
  python3 -m http.server "$RELEASE_PORT" --bind 127.0.0.1 --directory "$work/releases" >"$work/release-server.log" 2>&1 &
  background+=("$!")
  local tries
  for ((tries = 0; tries < 30; tries++)); do
    curl -fsS --max-time 2 -o /dev/null "$RELEASES_URL/head/release.json" 2>/dev/null && break
    sleep 1
  done
  ((tries < 30)) || die "$RELEASES_URL/head/release.json does not answer"
  ok "$RELEASES_URL/current, /head and /failed-start, each with release.json"
}

setup_control() {
  step 'control server (tailscale.com/tstest/integration/testcontrol, unchanged)'
  local control_dir=$repo_root/deploy/pi/rehearsal/control version tries
  (cd -- "$control_dir" && go build -o "$work/control" . && go build -o "$work/fixture" ./fixture) \
    >"$work/control-build.log" 2>&1 \
    || die "go build of deploy/pi/rehearsal/control failed: $(tail -n 5 "$work/control-build.log" | tr '\n' ' ')"
  version=$(cd -- "$control_dir" && go list -m -f '{{.Version}}' tailscale.com)
  [[ $version == "v$TS_VERSION" ]] || die "testcontrol uses $version, not v$TS_VERSION"
  "$work/control" -url-file "$work/control.url" >"$work/control.log" 2>&1 &
  background+=("$!")
  for ((tries = 0; tries < 30; tries++)); do
    [[ -s $work/control.url ]] && break
    sleep 1
  done
  ((tries < 30)) || die "the control program wrote no URL in 30 s: $(tail -n 3 "$work/control.log" | tr '\n' ' ')"
  control_url=$(<"$work/control.url")
  [[ $control_url =~ ^http://127\.0\.0\.1:[0-9]+$ ]] || die "the control program wrote [$control_url], not a loopback URL"
  [[ $(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' "$control_url/generate_204") == 204 ]] \
    || die "$control_url/generate_204 did not answer 204"
  report "" "## Setup" "" "- testcontrol: tailscale.com $version, at $control_url, with a DERP and a STUN server of its own on loopback, and TagOwners for $PI_TAG" \
    "- dependency fixtures: deploy/pi/rehearsal/control/fixture (standard library alone), binary SHA-256 \`$(sha256 "$work/fixture")\`"
  ok "$control_url, tailscale.com $version"
}

setup_tailscale() {
  step "tailscale $TS_VERSION in TUN mode"
  local tarball=$work/tailscale_${TS_VERSION}_arm64.tgz dir=$work/tailscale_${TS_VERSION}_arm64 pid cli daemon tries knobs
  curl -fsSL --retry 5 --retry-all-errors -o "$tarball" "https://pkgs.tailscale.com/stable/tailscale_${TS_VERSION}_arm64.tgz" \
    || die "could not download tailscale_${TS_VERSION}_arm64.tgz from pkgs.tailscale.com"
  [[ $(sha256 "$tarball") == "$TS_TARBALL_SHA256" ]] || die "tailscale_${TS_VERSION}_arm64.tgz has SHA-256 $(sha256 "$tarball"), not $TS_TARBALL_SHA256"
  tar -xzf "$tarball" -C "$work"
  sudo install -m 0755 "$dir/tailscaled" /usr/sbin/tailscaled
  sudo install -m 0755 "$dir/tailscale" /usr/bin/tailscale
  sudo install -m 0644 "$dir/systemd/tailscaled.service" /etc/systemd/system/tailscaled.service
  sudo install -m 0644 "$dir/systemd/tailscaled.defaults" /etc/default/tailscaled
  sudo install -d -m 0755 /etc/systemd/system/tailscaled.service.d
  # The drop-in of D1. TS_NO_LOGS_NO_SUPPORT keeps the run's logs off Tailscale's log server; it
  # changes neither Serve nor the certificate path.
  printf '%s\n' '# The Pi update rehearsal (deploy/pi/rehearse.sh): decision D1 of dispatch://INFRA-8157.' '[Service]' \
    "Environment=TS_DEBUG_ACME_DIRECTORY_URL=$ACME_DIRECTORY_URL" 'Environment=TS_CERT_SHARE_MODE=ro' \
    'Environment=TS_NO_LOGS_NO_SUPPORT=true' | sudo tee /etc/systemd/system/tailscaled.service.d/50-rehearsal.conf >/dev/null
  sudo systemctl daemon-reload
  { sudo systemctl enable --now tailscaled; } >"$work/tailscaled-enable.log" 2>&1 \
    || die 'tailscaled did not start'
  for ((tries = 0; tries < 60; tries++)); do
    tailscale status --json 2>/dev/null | jq -e '.BackendState' >/dev/null 2>&1 && break
    sleep 1
  done
  ((tries < 60)) || die "tailscaled did not answer tailscale status in 60 s"
  cli=$(tailscale version --json | jq -r '.long')
  daemon=$(tailscale status --json | jq -r '.Version')
  [[ $cli == "$TS_LONG_VERSION" && $daemon == "$TS_LONG_VERSION" ]] \
    || die "the CLI is $cli and tailscaled $daemon, not the office Pi's $TS_LONG_VERSION"
  pid=$(systemctl show -p MainPID --value tailscaled)
  knobs=$(sudo cat "/proc/$pid/environ" | tr '\0' '\n' | grep -E '^TS_(DEBUG_ACME_DIRECTORY_URL|CERT_SHARE_MODE)=' | sort | paste -sd ' ')
  [[ $knobs == "TS_CERT_SHARE_MODE=ro TS_DEBUG_ACME_DIRECTORY_URL=$ACME_DIRECTORY_URL" ]] \
    || die "tailscaled runs with [$knobs], not TS_CERT_SHARE_MODE=ro and TS_DEBUG_ACME_DIRECTORY_URL=$ACME_DIRECTORY_URL"
  report "- tailscale: CLI and tailscaled $TS_LONG_VERSION (the office Pi's clientVersion), from pkgs.tailscale.com's tailscale_${TS_VERSION}_arm64.tgz, SHA-256 \`$TS_TARBALL_SHA256\`; tailscaled's environment: \`$knobs\`"
  ok "CLI and tailscaled $TS_LONG_VERSION, tailscaled's environment: $knobs"
}

setup_join() {
  step 'tailscale up on the control server'
  local self
  { sudo tailscale up --login-server="$control_url" --hostname=ghost-wispr --advertise-tags="$PI_TAG" --accept-dns=false \
    --timeout=120s; } >"$work/up.log" 2>&1 || die "tailscale up failed: $(tail -n 5 "$work/up.log" | tr '\n' ' ')"
  self=$(tailscale status --self --json)
  json_true '.BackendState == "Running"' "$self" || die "tailscaled is $(jq -r .BackendState <<<"$self"), not Running"
  if ! json_true '.TUN == true' "$self" || ! ip -o link show tailscale0 >/dev/null 2>&1; then
    die 'tailscaled does not run in TUN mode (no tailscale0)'
  fi
  [[ $(device_tailnet_name "$self") == "$DOMAIN" ]] || die "the device's name is $(device_tailnet_name "$self" || true), not $DOMAIN"
  [[ $(jq -c '.CertDomains' <<<"$self") == "[\"$DOMAIN\"]" ]] || die "the certificate domains are $(jq -c .CertDomains <<<"$self"), not [$DOMAIN]"
  [[ $(jq -c '.Self.Tags // []' <<<"$self") == "[\"$PI_TAG\"]" ]] || die "the node's tags are $(jq -c '.Self.Tags // []' <<<"$self"), not [$PI_TAG]"
  ip4=$(device_tailnet_ipv4 "$self") || die 'the device has no Tailscale IPv4 address'
  report "- node: $DOMAIN, IPv4 $ip4, TUN mode (tailscale0), certificate domains \`$(jq -c .CertDomains <<<"$self")\`, tags \`$(jq -c '.Self.Tags' <<<"$self")\`"
  ok "Running in TUN mode as $DOMAIN, IPv4 $ip4, certificate domain $DOMAIN"
}

setup_certificate() {
  step "test CA in the system store, and its leaf in tailscaled's certificate store"
  local pki=$work/pki
  mkdir -m 0700 -- "$pki"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$pki/ca.key" -out "$pki/ca.crt" \
    -days 365 -subj '/CN=Ghost Wispr rehearsal test CA' -addext basicConstraints=critical,CA:TRUE \
    -addext keyUsage=critical,keyCertSign,cRLSign 2>/dev/null
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$pki/leaf.key" -out "$pki/leaf.csr" \
    -subj "/CN=$DOMAIN" 2>/dev/null
  printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\nkeyUsage=critical,digitalSignature\nbasicConstraints=critical,CA:FALSE\n' \
    "$DOMAIN" >"$pki/leaf.ext"
  openssl x509 -req -in "$pki/leaf.csr" -CA "$pki/ca.crt" -CAkey "$pki/ca.key" -CAcreateserial -out "$pki/leaf.crt" \
    -days 90 -extfile "$pki/leaf.ext" 2>/dev/null
  sudo install -m 0644 "$pki/ca.crt" "$CA_STORE_FILE"
  { sudo update-ca-certificates; } >"$work/update-ca.log" 2>&1
  openssl verify -CAfile /etc/ssl/certs/ca-certificates.crt "$pki/leaf.crt" >/dev/null 2>&1 \
    || die 'the system store does not verify the leaf after update-ca-certificates'
  sudo install -d -m 0700 /var/lib/tailscale/certs
  sudo install -m 0644 "$pki/leaf.crt" "/var/lib/tailscale/certs/$DOMAIN.crt"
  sudo install -m 0600 "$pki/leaf.key" "/var/lib/tailscale/certs/$DOMAIN.key"
  leaf_fingerprint=$(openssl x509 -in "$pki/leaf.crt" -noout -fingerprint -sha256 | cut -d= -f2)
  report "- certificate: a leaf for $DOMAIN, 90 days, SHA-256 \`$leaf_fingerprint\`, at /var/lib/tailscale/certs/$DOMAIN.crt and .key; its CA at $CA_STORE_FILE"
  ok "leaf SHA-256 $leaf_fingerprint; the system store verifies it"
}

setup_pi() {
  step 'the runner prepared as the Pi'
  local user tries
  user=$(id -un)
  # provision.sh makes the deploy directory and its data/, which the release config's db_path and
  # audio_dir name. pi.env goes in first, as provision.sh puts it with update.sh and pi-lib.sh,
  # since update.sh reads the installed one (its PI_ settings).
  sudo install -d -o "$user" -g "$(id -gn)" -m 0750 "$DEPLOY_DIR" "$DEPLOY_DIR/data"
  install -m 0644 -- "$work/current-set/pi.env" "$DEPLOY_DIR/pi.env"
  (umask 077 && printf '%s\n' "$OPERATOR_LINE" >"$DEPLOY_DIR/.env")
  (umask 077 && printf '%s\n' \
    '# The Pi update rehearsal (deploy/pi/rehearse.sh): no Envoy event, Drive sync or meeting voice' \
    '# leaves the runner.' 'envoy_enabled: false' 'gdrive_sync_enabled: false' 'voice:' '  enabled: false' \
    >"$DEPLOY_DIR/ghost-wispr.local.yaml")
  local_yaml_sha=$(sha256 "$DEPLOY_DIR/ghost-wispr.local.yaml")
  # Linger and the user manager, as provision.sh starts them before the update timer.
  sudo loginctl enable-linger "$user"
  sudo systemctl start "user@$(id -u).service"
  XDG_RUNTIME_DIR=/run/user/$(id -u)
  DBUS_SESSION_BUS_ADDRESS=unix:path=$XDG_RUNTIME_DIR/bus
  export XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS
  for ((tries = 0; tries < 30; tries++)); do
    systemctl --user show-environment >/dev/null 2>&1 && break
    sleep 1
  done
  ((tries < 30)) || die "$user's user manager does not answer"
  # Only the harness schedule changes. Keep the release timer file intact for installed-file and
  # manifest checks, without natural 03:30-06:00 events starting extra runs between scenes.
  run_cmd install -d -m 0755 -- "$UNIT_DIR/ghost-wispr-update.timer.d"
  timer_schedule '2099-01-01 00:00:00 UTC' \
    | install -m 0644 /dev/stdin "$UNIT_DIR/ghost-wispr-update.timer.d/90-rehearsal.conf"
  ok "$DEPLOY_DIR and data/ owned by $user, the current pi.env, an .env operator line, a ghost-wispr.local.yaml with Envoy, Drive sync and the voice off, linger and the user manager"
}

setup_serve() {
  step "Serve as provision.sh applied it, and an unrelated handler on 10443"
  local json lines
  { sudo tailscale serve --bg --https=443 "$SERVE_443_TARGET"; } >"$work/serve-443.log" 2>&1 \
    || die 'tailscale serve --https=443 failed'
  { sudo tailscale serve --bg --https=10443 "text:$UNRELATED_TEXT"; } >"$work/serve-10443.log" 2>&1 \
    || die 'tailscale serve --https=10443 failed'
  json=$(serve_json) || die 'tailscale serve status --json failed'
  lines=$(serve_lines_from_status "$json" "$DOMAIN") || die 'serve_lines_from_status could not read the Serve setting'
  [[ $lines == "10443 \"/\" text \"$UNRELATED_TEXT\""$'\n'"443 $SERVE_443_TARGET" ]] \
    || die "Serve is [$(serve_shape "$json")], not 443 and the 10443 text handler"
  baseline_ports_hash=$(ports_hash "$json")
  report "- Serve before S1: \`$(serve_shape "$json")\` (443, the line of serve.conf that provision.sh applied when the Pi was provisioned, and an unrelated 10443 text handler)"
  ok "$(serve_shape "$json")"
}

# d1_stop WHY: tailscaled did not serve the placed pair. The run stops: D1 starts no other route
# without the architect's decision.
d1_stop() {
  local lines
  lines=$(sudo journalctl -q --no-pager -o cat -u tailscaled 2>/dev/null | grep -iE 'cert|acme|tls|serve' | tail -n 30 || true)
  if [[ -n $lines ]]; then
    printf '%s\n' "$lines" | sed 's/^/rehearsal: D1: tailscaled: /'
  fi
  die "D1: tailscaled $TS_LONG_VERSION did not serve the placed certificate: $*. Per D1 the rehearsal stops here, and the architect gets the source lines (feature/acme/cert.go:121-124, feature/acme/certstore.go:135-154 and 461-471, ipn/ipnlocal/serve.go:1413-1438 at v1.104.6) and this run"
}

# served_fingerprint PORT prints the SHA-256 of the leaf that Serve presents on PORT.
served_fingerprint() {
  timeout 20 openssl s_client -connect "$ip4:$1" -servername "$DOMAIN" </dev/null 2>/dev/null \
    | openssl x509 -noout -fingerprint -sha256 2>/dev/null | cut -d= -f2
}

prove_d1() {
  step 'D1: tailscaled serves the placed certificate, which the system store verifies'
  local deadline fp
  # Serve's listener binds after a backoff, so the first request may come too soon.
  deadline=$(($(date +%s) + 60))
  while :; do
    through_serve 10443 /
    ((via_curl_exit == 0)) && break
    (($(date +%s) < deadline)) || d1_stop "GET https://$DOMAIN:10443/ (resolved to $ip4, verified by the system store) failed for 60 s: curl exit $via_curl_exit: $(via_error)"
    sleep 2
  done
  [[ $via_status == 200 && $(<"$via_body") == "$UNRELATED_TEXT" ]] \
    || d1_stop "GET https://$DOMAIN:10443/ answered HTTP $via_status with another body than the 10443 handler's text"
  for port in 443 10443; do
    fp=$(served_fingerprint "$port") || d1_stop "TLS handshake on $ip4:$port failed"
    [[ $fp == "$leaf_fingerprint" ]] \
      || d1_stop "the TLS handshake on $ip4:$port with server name $DOMAIN presented the leaf ${fp:-none}, not the placed $leaf_fingerprint"
  done
  through_serve 443 /api/version
  ((via_curl_exit == 0)) || d1_stop "GET https://$DOMAIN/api/version failed: curl exit $via_curl_exit: $(via_error)"
  report "- D1: the 10443 text handler answered over TLS that the system store verified; 443 and 10443 presented the placed leaf \`$leaf_fingerprint\`; 443 answered HTTP $via_status before any recorder runs"
  ok "10443 verified by the system store; 443 and 10443 present the placed leaf; 443 answered HTTP $via_status with no recorder yet"
}

# --- The scenarios.

# run_update RELEASE starts the update unit as the timer does, with GHOST_WISPR_RELEASE_API naming
# the loopback release RELEASE, and sets update_exit and update_lines. start_update and
# finish_update are its two halves, for a scene that acts while the run goes on.
run_update() {
  start_update "$1"
  finish_update
}
start_update() {
  # The journal's --since below has second precision. Separate runs so it never includes the
  # preceding invocation's final lines.
  run_cmd systemctl --user set-environment "GHOST_WISPR_RELEASE_API=$RELEASES_URL/$1/release.json"
  # Each update-only run fails (the runner has no Google credential), and the launcher runs
  # update.sh.prev once more after the 11th failure in a row (ghost-wispr-update-launcher.sh),
  # which would put a second run inside one scene. So each run starts from no failure in a row,
  # as after a successful night.
  if [[ -f $DEPLOY_DIR/update.failed-runs ]]; then printf '0\n' >"$DEPLOY_DIR/update.failed-runs"; fi
  sleep 1
  update_started=$(date +%s)
  # The run's staging directory is newer than this file (fixtures.sh, wait_for_new_stage).
  touch -- "$work/update-started.stamp"
  note_cmd systemctl --user start ghost-wispr-update.service
  systemctl --user start ghost-wispr-update.service &
  update_pid=$!
}
finish_update() {
  wait "$update_pid" || true
  update_exit=$(systemctl --user show -p ExecMainStatus --value ghost-wispr-update.service)
  sudo journalctl --sync
  update_lines=$(sudo journalctl -q --no-pager -o cat --since "@$update_started" \
    _SYSTEMD_USER_UNIT=ghost-wispr-update.service "_UID=$(id -u)")
  show_update_lines
}

# Keep the raw journal in memory for the assertions. Never copy arbitrary updater output into
# the report: the report contains line counts and the assertions below, not recording text,
# credentials, handler values or error messages.
show_update_lines() {
  fact 'update journal lines' "$(printf '%s\n' "$update_lines" | wc -l)"
  fact 'already-current lines' "$(grep -cF 'already current at commit' <<<"$update_lines" || true)"
  fact 'rollback lines' "$(grep -cE 'restored the previous release|restored the last verified set' <<<"$update_lines" || true)"
  fact 'secret-refresh failure lines' "$(grep -cE '\.env (keeps|kept) its secret lines' <<<"$update_lines" || true)"
}

# require_recorder COMMIT: the recorder answers COMMIT on 8080 within 300 s, or the later scenarios
# cannot run, and the run stops.
require_recorder() {
  wait_for_commit 8080 "$1" 300 || die "the recorder does not answer commit $1 on 8080 (it answers [$(version_commit 8080)]), so no later scenario can run"
}

# state_facts MANIFEST_SHA prints what a scenario leaves: the update's exit, the commit
# deploy.verified names, the release manifest's SHA-256, the commit on 8080, Serve's shape, the
# endpoint record and the launcher's failure count.
state_facts() {
  local json
  json=$(serve_json) || json='{}'
  fact 'exit of the update (the launcher'\''s ExecMainStatus)' "$update_exit"
  fact 'deploy.verified commit' "$(verified_commit)"
  fact 'release manifest.json SHA-256' "$1"
  fact '/api/version commit on 8080' "$(version_commit 8080)"
  fact 'Serve (serve_lines_from_status ... shape)' "$(serve_shape "$json")"
  fact 'read_only_endpoint in /api/status on 8080' "$(record_json)"
  fact 'launcher failure count (update.failed-runs)' "$(cat "$DEPLOY_DIR/update.failed-runs" 2>/dev/null || true)"
}

# after_checks [COMMIT]: what every scenario must leave as it was: the seeded recordings, the
# local settings file, the .env operator line, Serve's 443 and 10443, the original endpoint on 443
# answering COMMIT (the head commit by default), and no run of provision.sh.
after_checks() {
  local json
  report '' '  After the scenario:' ''
  expect_eq 'the database still has exactly 2 sessions' 2 \
    "$(sqlite3 -readonly "$seed_db" 'SELECT count(*) FROM sessions')"
  expect_eq 'the database still has exactly 3 segments' 3 \
    "$(sqlite3 -readonly "$seed_db" 'SELECT count(*) FROM segments')"
  expect_eq 'the seeded sessions are unchanged (rows hash)' "$seed_sessions_hash" "$(seed_hash sessions)"
  expect_eq 'the seeded segments are unchanged (text hash)' "$seed_segments_hash" "$(seed_hash segments)"
  expect_eq 'the seeded audio file is unchanged (SHA-256)' "$seed_audio_sha" "$(sha256 "$seed_audio" 2>/dev/null || true)"
  expect_eq 'ghost-wispr.local.yaml is byte-equal (SHA-256)' "$local_yaml_sha" "$(sha256 "$DEPLOY_DIR/ghost-wispr.local.yaml")"
  expect 'the .env operator line is there' ".env has no line $OPERATOR_LINE" grep -qxF -- "$OPERATOR_LINE" "$DEPLOY_DIR/.env"
  json=$(serve_json) || json='{}'
  expect_eq 'Serve 443 and 10443 are unchanged (hash)' "$baseline_ports_hash" "$(ports_hash "$json")"
  through_serve 443 /api/version
  expect_eq 'the original endpoint on 443 still answers over verified TLS' 0 "$via_curl_exit"
  expect_eq 'the original endpoint on 443 still answers its commit' "${1:-$head_commit}" \
    "$(jq -r '.commit // empty' "$via_body" 2>/dev/null || true)"
  expect 'no command ran provision.sh' 'a provisioning unit, its journal, /run/ghost-wispr-join or a credential file of provision.sh is there' no_provision_run
}

# check_endpoint_live: the 8443 entry is the release's line, with no Funnel on 8443; a verified read
# through it answers the head commit with the read-only header; the write probe gets the boundary's
# refusal; and /api/status serves a live record of that read.
check_endpoint_live() {
  local json record
  json=$(serve_json) || json='{}'
  expect "the 8443 entry is $RELEASE_LINE" "Serve is [$(serve_shape "$json")]" serves_release_line "$json"
  expect 'no Funnel on 8443' 'AllowFunnel names :8443' no_funnel_8443 "$json"
  note_cmd curl --resolve "$DOMAIN:8443:$ip4" "https://$DOMAIN:8443/api/version"
  through_serve 8443 /api/version
  expect_eq 'the verified read through 8443 exits 0' 0 "$via_curl_exit"
  expect_eq 'the version read through 8443 answers HTTP 200' 200 "$via_status"
  expect_eq "a verified read of https://$DOMAIN:8443/api/version answers the head commit" "$head_commit" \
    "$(jq -r '.commit // empty' "$via_body" 2>/dev/null || true)"
  expect_eq "it carries $LISTENER_HEADER: read-only" read-only "$(header_value "$via_headers" "$LISTENER_HEADER")"
  note_cmd curl --resolve "$DOMAIN:8443:$ip4" -X PATCH -H 'Content-Type: application/json' --data '{}' \
    "https://$DOMAIN:8443$PROBE_PATH"
  through_serve 8443 "$PROBE_PATH" -X PATCH -H 'Content-Type: application/json' --data '{}'
  expect_eq 'the write probe through 8443 gets 405' 405 "$via_status"
  expect_eq "the refusal carries $LISTENER_HEADER: read-only" read-only "$(header_value "$via_headers" "$LISTENER_HEADER")"
  expect_eq 'the refusal names GET and HEAD in Allow' 'GET, HEAD' "$(header_value "$via_headers" Allow)"
  expect_eq 'the refusal'\''s body is the boundary'\''s' "$REFUSAL" "$(jq -r '.error // empty' "$via_body" 2>/dev/null || true)"
  note_cmd curl --resolve "$DOMAIN:8443:$ip4" "https://$DOMAIN:8443/api/sessions"
  through_serve 8443 /api/sessions
  expect_eq 'the session-list read through 8443 exits 0' 0 "$via_curl_exit"
  expect 'the session-list read answers an array' 'the response is not an array' \
    json_true 'type == "array"' "$(<"$via_body")"
  record=$(record_json)
  expect_eq 'the record'\''s state' live "$(jq -r '.state // empty' <<<"$record")"
  expect_eq 'the record'\''s release' "$head_commit" "$(jq -r '.release // empty' <<<"$record")"
  expect_eq 'the record'\''s commit' "$head_commit" "$(jq -r '.commit // empty' <<<"$record")"
  expect_eq 'the record'\''s endpoint' "https://$DOMAIN:8443" "$(jq -r '.endpoint // empty' <<<"$record")"
  expect 'the record counts the session list' "sessions_counted is $(jq -c '.sessions_counted' <<<"$record")" \
    json_true '.sessions_counted | type == "number"' "$record"
  expect_eq 'the recorded count equals this session-list read' "$(jq 'length' "$via_body" 2>/dev/null || true)" \
    "$(jq -r '.sessions_counted' <<<"$record")"
  expect_eq 'the record'\''s write_refused' true "$(jq -c '.write_refused' <<<"$record")"
  expect 'the record'\''s checked_at is UTC RFC 3339' "checked_at is $(jq -c '.checked_at' <<<"$record")" \
    json_true '.checked_at | type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]+)?Z$")' "$record"
  expect_eq 'read-only-endpoint.json has mode 0644' 644 \
    "$("${deploy_sudo[@]}" stat -c %a "$DEPLOY_DIR/read-only-endpoint.json" 2>/dev/null || true)"
  expect 'the live record was written during this update' 'its modification time precedes this update' \
    test "$("${deploy_sudo[@]}" stat -c %Y "$DEPLOY_DIR/read-only-endpoint.json" 2>/dev/null || printf 0)" -ge "$update_started"
}

# check_record STATE: /api/status's record names STATE and the head release.
check_record() {
  local record
  record=$(record_json)
  expect_eq 'the record'\''s state' "$1" "$(jq -r '.state // empty' <<<"$record")"
  expect_eq 'the record'\''s release' "$head_commit" "$(jq -r '.release // empty' <<<"$record")"
  expect 'this run wrote the endpoint record' 'its modification time precedes this update' record_written_now
}

check_head_kept() {
  expect_eq 'deploy.verified names the head commit' "$head_commit" "$(verified_commit)"
  expect_eq '/api/version on 8080 answers the head commit' "$head_commit" "$(version_commit 8080)"
  expect_eq 'the update exited 10 (pi-secrets has no credential here)' 10 "$update_exit"
}

capture_fixture() {
  { sudo tailscale serve status --json; } >"$fixtures_dir/serve-status-$TS_VERSION-$1.json"
  tailscale status --self --json >"$fixtures_dir/self-status-$TS_VERSION-$1.json"
  fact "fixture $1" "serve-status-$TS_VERSION-$1.json $(sha256 "$fixtures_dir/serve-status-$TS_VERSION-$1.json"), self-status-$TS_VERSION-$1.json $(sha256 "$fixtures_dir/self-status-$TS_VERSION-$1.json")"
}

# poll_8443 FILE writes a line a tenth of a second, present or absent, for port 8443 of Serve, until
# it is killed: a run's add and removal of 8443 can be too short for any other reading.
poll_8443() {
  trap - ERR
  set +e
  while :; do
    serve_json | jq -r 'if (.TCP // {}) | has("8443") then "present" else "absent" end' 2>/dev/null
    sleep 0.1
  done >>"$1"
}
start_poller() {
  poll_file=$work/$scenario-8443.poll
  : >"$poll_file"
  poll_8443 "$poll_file" &
  poller=$!
}
stop_poller() {
  kill "$poller" 2>/dev/null || true
  wait "$poller" 2>/dev/null || true
  fact 'readings of Serve during the run that showed 8443' "$(grep -c '^present$' "$poll_file" || true) of $(grep -c . "$poll_file" || true)"
}

# Initialize the database with the recorder's own storage constructor, not a copied SQL schema.
# The temporary module has the recorder's import prefix so Go permits its internal/storage
# import. It exists only in this run's scratch directory and the exit trap removes it.
seed_recordings() {
  step 'synthetic recordings before S1'
  local seed_go=$work/seed-go
  mkdir -p -- "$DEPLOY_DIR/data/audio" "$seed_go"
  cat >"$seed_go/go.mod" <<EOF
module github.com/sjawhar/ghost-wispr/rehearsal-seed
go 1.27.3
require github.com/sjawhar/ghost-wispr v0.0.0
replace github.com/sjawhar/ghost-wispr => $repo_root
EOF
  cat >"$seed_go/main.go" <<'EOF'
package main

import (
	"log"
	"os"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func main() {
	store, err := storage.NewSQLiteStore(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	if err := store.Close(); err != nil {
		log.Fatal(err)
	}
}
EOF
  (cd -- "$seed_go" && go run -mod=mod . "$seed_db") >"$work/seed.log" 2>&1 \
    || die 'the recorder storage constructor could not create the fixture database'
  seed_audio=$DEPLOY_DIR/data/audio/${SEED_PREFIX}1.wav
  ffmpeg -nostdin -loglevel error -f lavfi -i 'sine=frequency=440:duration=2' -ac 1 -ar 16000 "$seed_audio"
  # Test sessions never reach summary, refinement, Drive sync, Envoy or merge workers.
  sqlite3 "$seed_db" <<SQL || die 'could not seed the recordings'
BEGIN;
INSERT INTO sessions (id, title, started_at, ended_at, status, summary, summary_status, refinement_status, audio_path, envoy_publish_status, test_session)
VALUES ('${SEED_PREFIX}1', 'Rehearsal fixture one', '2026-12-01T10:00:00Z', '2026-12-01T10:02:00Z', 'ended', 'A synthetic summary.', 'completed', 'completed', '$seed_audio', 'skipped', 1),
       ('${SEED_PREFIX}2', 'Rehearsal fixture two', '2026-12-02T10:00:00Z', '2026-12-02T10:01:00Z', 'ended', 'Another synthetic summary.', 'completed', 'no_audio', '', 'skipped', 1);
INSERT INTO segments (session_id, speaker, text, start_time, end_time, timestamp) VALUES
  ('${SEED_PREFIX}1', 0, 'Synthetic fixture words, one.', 0.0, 1.5, '2026-12-01T10:00:00Z'),
  ('${SEED_PREFIX}1', 1, 'Synthetic fixture words, two.', 1.5, 3.0, '2026-12-01T10:00:01Z'),
  ('${SEED_PREFIX}2', 0, 'Synthetic fixture words, three.', 0.0, 2.0, '2026-12-02T10:00:00Z');
COMMIT;
SQL
  seed_sessions_hash=$(seed_hash sessions)
  seed_segments_hash=$(seed_hash segments)
  seed_audio_sha=$(sha256 "$seed_audio")
  ok "2 sessions, 3 segments, 1 audio file; hashes $seed_sessions_hash, $seed_segments_hash, $seed_audio_sha"
}

scenario_s1() {
  begin_scenario S1 'provisioned state: the current release, installed by its own update.sh into a deploy directory with no release installed'
  local rc=0
  note_cmd env "GHOST_WISPR_RELEASE_API=$RELEASES_URL/current/release.json" "$work/current-set/update.sh"
  GHOST_WISPR_RELEASE_API=$RELEASES_URL/current/release.json "$work/current-set/update.sh" >"$work/s1-update.log" 2>&1 || rc=$?
  update_exit=$rc update_lines=$(<"$work/s1-update.log")
  show_update_lines
  expect_eq 'the current updater exited 10 (no Google credential)' 10 "$update_exit"
  # The bootstrap files, as provision.sh installs them: the launcher, the update unit and timer.
  # The timer stays disabled: a run that it started at one of its times (03:30 to 06:00 local time,
  # UTC on the runner) would join the scenarios' runs.
  run_cmd install -m 0755 "$work/current-set/ghost-wispr-update-launcher.sh" "$DEPLOY_DIR/ghost-wispr-update-launcher.sh"
  run_cmd install -D -m 0644 "$work/current-set/ghost-wispr-update.service" "$UNIT_DIR/ghost-wispr-update.service"
  run_cmd install -D -m 0644 "$work/current-set/ghost-wispr-update.timer" "$UNIT_DIR/ghost-wispr-update.timer"
  run_cmd systemctl --user daemon-reload
  expect_eq 'deploy.verified names the current commit' "$current_commit" "$(verified_commit)"
  require_recorder "$current_commit"
  pass "/api/version on 8080 answers the current commit"
  state_facts "$current_manifest_sha"
  after_checks "$current_commit"
}

scenario_s2() {
  begin_scenario S2 'the current updater installs the head release'
  local json headers=$work/s2.headers commit
  run_update head
  require_recorder "$head_commit"
  check_head_kept
  commit=$(curl -sS --max-time 10 -D "$headers" http://127.0.0.1:8090/api/version 2>/dev/null | jq -r '.commit // empty' 2>/dev/null || true)
  expect_eq 'the read-only listener on 127.0.0.1:8090 answers the head commit' "$head_commit" "$commit"
  expect_eq "it carries $LISTENER_HEADER: read-only" read-only "$(header_value "$headers" "$LISTENER_HEADER")"
  json=$(serve_json) || json='{}'
  expect 'Serve has no 8443: the current updater never writes Serve' "Serve is [$(serve_shape "$json")]" not has_8443 "$json"
  expect_eq 'no read_only_endpoint record: the current updater writes none' '' "$(record_json)"
  # The negative control: after the current updater, the endpoint is not installed. If Latest
  # already publishes 8443, this assertion fails; it is never skipped or replaced by another check.
  if endpoint_installed; then
    fail 'negative control: endpoint installation fails after the current updater' '8443 is already live'
  else
    pass 'negative control: endpoint installation fails after the current updater'
  fi
  s2_outside=$(outside_8443_hash "$json")
  state_facts "$head_manifest_sha"
  after_checks
}

# The provisioning window of dispatch://INFRA-8157/comment/fc148507-54af-445f-b942-bc58a7f9444b.
# Reproduce its runtime marker around two real update-unit invocations, without provision.sh.
# The first models a timer invocation that finishes before the explicit provisioning start.
# Both see the same live caller PID, /proc start ticks and fresh window UUID. Removing the marker
# after the explicit start returns leaves S3 and S5 on the ordinary timer path.
scenario_provisioning() {
  begin_scenario P 'a live provisioning marker leaves Serve unchanged and reports no endpoint read'
  local marker=$XDG_RUNTIME_DIR/$PI_LIB_PROVISION_UPDATE_MARKER ticks window_id before json packets record invocation
  [[ ! -e $marker ]] || die 'a provisioning marker already exists before the rehearsal creates one'
  ticks=$(process_start_ticks "$$") || die "process_start_ticks cannot read this shell's start time"
  before=$(whole_hash "$(serve_json)")
  add_rule p-8443 -p tcp -d "$ip4" --dport 8443 -m owner --uid-owner "$(id -u)" -j ACCEPT
  window_id=$(cat /proc/sys/kernel/random/uuid)
  note_cmd printf '%s %s %s\n' "$$" "$ticks" "$window_id"
  (umask 077 && printf '%s %s %s\n' "$$" "$ticks" "$window_id" >"$marker")
  provision_marker=$marker
  expect_eq 'the runtime marker has mode 0600' 600 "$(stat -c %a "$marker")"
  for invocation in 1 2; do
    fact 'service invocation inside the live provisioning window' "$invocation"
    run_update head
    check_head_kept
    json=$(serve_json)
    expect_eq 'the window invocation leaves every Serve entry byte-equal' "$before" "$(whole_hash "$json")"
    check_record provisioning
    record=$(record_json)
    expect 'the window invocation records no unperformed read as a success' 'one read-result field is not null' \
      json_true '.commit == null and .sessions_counted == null and .write_refused == null' "$record"
  done
  run_cmd rm -f -- "$marker"
  provision_marker=''
  packets=$(rule_packets p-8443)
  del_rule p-8443
  expect_eq 'provisioning sends no packet to the endpoint on 8443' 0 "${packets:-unreadable}"
  state_facts "$head_manifest_sha"
  after_checks
}

# caller_text_through_serve: a fresh marker in paths, queries, headers and refused bodies goes to the
# read-only endpoint through the real Serve; then no journal line and no /api/logs entry holds it.
# Each reader's scan is shown able to find a control marker: logger's line in the journal, and a
# refused Origin on the main listener, which logs the path (internal/server/origin.go:69-71).
caller_text_through_serve() {
  local marker control encoded t0 statuses=() journal tailscaled recorder logs code
  marker=rehearsal-marker-$(openssl rand -hex 8)
  control=rehearsal-control-$(openssl rand -hex 8)
  encoded=%$(printf '%02X' "'${marker:0:1}")${marker:1}
  t0=$(date +%s)
  through_serve 8443 "/api/search?q=$marker"
  statuses+=("$via_status")
  through_serve 8443 "/api/sessions/${SEED_PREFIX}1/context?q=$marker"
  statuses+=("$via_status")
  through_serve 8443 "/api/events?speaker=$marker&types=$marker&cursor=$marker"
  statuses+=("$via_status")
  through_serve 8443 "/api/$marker"
  statuses+=("$via_status")
  through_serve 8443 "/api/$encoded"
  statuses+=("$via_status")
  through_serve 8443 /api/sessions -H "User-Agent: $marker" -H "Referer: https://$marker.example/" \
    -H "Origin: https://$marker.example" -H "X-Forwarded-For: $marker"
  statuses+=("$via_status")
  through_serve 8443 /api/sessions/start -X POST -H 'Content-Type: application/json' -H "Origin: https://$marker.example" \
    --data "{\"title\":\"$marker\"}"
  statuses+=("$via_status")
  through_serve 8443 "/api/sessions/${SEED_PREFIX}1" -X PATCH -H 'Content-Type: application/json' --data "{\"title\":\"$marker\"}"
  statuses+=("$via_status")
  fact 'statuses of the marker requests through 8443' "${statuses[*]}"
  expect 'each marker request reached Serve' 'one request got no HTTP response' \
    not grep -qE '(^| )000( |$)' <<<"${statuses[*]}"
  logger -t ghost-wispr-rehearsal "$control"
  code=$(curl -sS --max-time 10 -o /dev/null -w '%{http_code}' -X POST -H 'Origin: https://elsewhere.example' \
    "http://127.0.0.1:8080/api/$control" 2>/dev/null) || code=000
  fact 'the control request to 8080 with a refused Origin' "HTTP $code"
  expect_eq 'the main listener refused the control Origin' 403 "$code"
  sleep 2
  sudo journalctl --sync
  journal=$(sudo journalctl -q --no-pager -o cat --since "@$t0")
  tailscaled=$(sudo journalctl -q --no-pager -o cat --since "@$t0" -u tailscaled)
  recorder=$(sudo journalctl -q --no-pager -o cat --since "@$t0" _SYSTEMD_USER_UNIT=ghost-wispr.service)
  logs=$(curl -fsS --max-time 10 'http://127.0.0.1:8080/api/logs?level=ALL&limit=1000' 2>/dev/null) || logs=''
  expect_eq 'the marker in the whole journal since the requests (lines)' 0 "$(grep -cF -- "$marker" <<<"$journal" || true)"
  expect_eq 'the marker in tailscaled'\''s journal (lines)' 0 "$(grep -cF -- "$marker" <<<"$tailscaled" || true)"
  expect_eq 'the marker in the recorder'\''s journal (lines)' 0 "$(grep -cF -- "$marker" <<<"$recorder" || true)"
  expect_eq 'the marker in /api/logs on 8080 (entries)' 0 "$(grep -oF -- "$marker" <<<"$logs" | grep -c . || true)"
  expect 'control: the journal scan finds logger'\''s control marker' 'it found none' grep -qF -- "$control" <<<"$journal"
  expect 'control: the recorder'\''s journal scan finds the control marker' 'it found none' grep -qF -- "$control" <<<"$recorder"
  expect 'control: the /api/logs scan finds the control marker' 'it found none' grep -qF -- "$control" <<<"$logs"
}

scenario_s3() {
  begin_scenario S3 'the next run, on the already-current path, publishes 8443'
  local json
  run_update head
  require_recorder "$head_commit"
  check_head_kept
  check_endpoint_live
  json=$(serve_json) || json='{}'
  expect_eq 'everything outside 8443 is byte-equal to S2'\''s (hash)' "$s2_outside" "$(outside_8443_hash "$json")"
  expect 'the ownership record names the line' "serve-read-only.line is [$(cat "$DEPLOY_DIR/serve-read-only.line" 2>/dev/null || true)]" \
    grep -qxF -- "$RELEASE_LINE" "$DEPLOY_DIR/serve-read-only.line"
  caller_text_through_serve
  capture_fixture s3
  state_facts "$head_manifest_sha"
  after_checks
}

# S4: the head set is installed, 8443 holds its line with the ownership record, and a release
# whose binary never starts comes. The run removes the owned mapping before its rollback, restores
# the head set, and publishes the mapping again only after the restored recorder's backend and the
# read through Serve pass afresh: the record is a new live one, not the one before the run.
scenario_s4() {
  begin_scenario S4 'a failed-start release rolls back, and the restored endpoint is verified afresh'
  local before_serve json
  json=$(serve_json) || json='{}'
  before_serve=$(whole_hash "$json")
  fact 'read-only-endpoint.json before the run (SHA-256)' "$(record_file_sha)"
  run_update failed-start
  require_recorder "$head_commit"
  expect 'the run rolled the release back' 'no line says restored' \
    grep -qE 'restored the previous release|restored the last verified set' <<<"$update_lines"
  check_head_kept
  expect 'the run removed the unverified owned mapping before the rollback' 'no update line says so' \
    grep -qF -- "$REMOVED_LINE" <<<"$update_lines"
  expect "the restored endpoint's backend and read through Serve passed afresh" 'no update line says the endpoint is live' \
    grep -qF -- "$LIVE_LINE" <<<"$update_lines"
  json=$(serve_json) || json='{}'
  expect_eq 'Serve is as before the run, the restored 8443 entry with it (hash)' "$before_serve" "$(whole_hash "$json")"
  check_endpoint_live
  fact 'read-only-endpoint.json after the run (SHA-256)' "$(record_file_sha)"
  state_facts "$failed_manifest_sha"
  after_checks
}

scenario_s5() {
  begin_scenario S5 'an unrelated handler occupies 8443'
  local before json refusal secrets
  run_cmd sudo tailscale serve --https=8443 off >/dev/null
  run_cmd sudo tailscale serve --bg --https=8443 "text:$OCCUPYING_TEXT" >/dev/null
  json=$(serve_json) || json='{}'
  before=$(whole_hash "$json")
  run_update head
  require_recorder "$head_commit"
  check_head_kept
  json=$(serve_json) || json='{}'
  expect_eq 'Serve is byte-equal, the 8443 handler with it (hash)' "$before" "$(whole_hash "$json")"
  refusal=$(grep -nF "Serve's port 8443 holds another handler (text)" <<<"$update_lines" | head -n 1 | cut -d: -f1 || true)
  secrets=$(grep -nF '.env keeps its secret lines' <<<"$update_lines" | tail -n 1 | cut -d: -f1 || true)
  expect 'a refusal line names 8443 and the handler'\''s kind, text' "no update line says Serve's port 8443 holds another handler (text)" test -n "$refusal"
  expect 'the run went on to the secrets refresh after the refusal' "the refusal is line ${refusal:-none}, the refresh's line ${secrets:-none}" \
    test "${refusal:-0}" -gt 0 -a "${secrets:-0}" -gt "${refusal:-0}"
  expect 'no update line holds the handler'\''s text' 'a line holds it' not grep -qF -- "$OCCUPYING_TEXT" <<<"$update_lines"
  check_record occupied
  expect 'the record holds no handler value' 'it holds the text' not grep -qF -- "$OCCUPYING_TEXT" "$DEPLOY_DIR/read-only-endpoint.json"
  capture_fixture s5
  state_facts "$head_manifest_sha"
  after_checks
}

scenario_s6() {
  begin_scenario S6 'the read through Serve fails after the add'
  local pid_before json refused
  run_cmd sudo tailscale serve --https=8443 off >/dev/null
  # tailscaled runs as root, and the update's backend check as this user: the rule refuses Serve's
  # proxy alone.
  add_rule s6-8090 -o lo -p tcp -d 127.0.0.1 --dport 8090 -m owner --uid-owner 0 -j REJECT --reject-with tcp-reset
  pid_before=$(main_pid)
  start_poller
  run_update head
  stop_poller
  refused=$(rule_packets s6-8090)
  del_rule s6-8090
  check_head_kept
  json=$(serve_json) || json='{}'
  expect 'the run removed the 8443 entry it added' "Serve is [$(serve_shape "$json")]" not has_8443 "$json"
  expect "tailscaled's proxy tried 127.0.0.1:8090: the run added 8443 and read through it" "the rule refused $refused packets" \
    test "${refused:-0}" -gt 0
  check_record failed
  expect_eq 'the recorder'\''s MainPID is the one before the run (no restart)' "$pid_before" "$(main_pid)"
  expect 'the recorder is active' 'ghost-wispr.service is not active' recorder_active
  fact 'packets the rule refused' "$refused"
  state_facts "$head_manifest_sha"
  after_checks
}

scenario_s6b() {
  begin_scenario S6b 'the read through Serve fails verification: the test CA is out of the system store'
  local pid_before json
  run_cmd sudo rm -f "$CA_STORE_FILE"
  run_cmd sudo update-ca-certificates --fresh >/dev/null
  through_serve 10443 /
  expect_eq 'the system store no longer verifies the leaf (curl exit 60 on 10443)' 60 "$via_curl_exit"
  pid_before=$(main_pid)
  start_poller
  run_update head
  stop_poller
  check_head_kept
  json=$(serve_json) || json='{}'
  expect 'the run removed the 8443 entry it added' "Serve is [$(serve_shape "$json")]" not has_8443 "$json"
  check_record failed
  expect_eq 'the recorder'\''s MainPID is the one before the run (no restart)' "$pid_before" "$(main_pid)"
  run_cmd sudo install -m 0644 "$work/pki/ca.crt" "$CA_STORE_FILE"
  run_cmd sudo update-ca-certificates >/dev/null
  through_serve 10443 /
  expect_eq 'the system store verifies the leaf again (curl exit 0 on 10443)' 0 "$via_curl_exit"
  state_facts "$head_manifest_sha"
  after_checks
}

scenario_s7() {
  begin_scenario S7 'the next run publishes again'
  run_update head
  require_recorder "$head_commit"
  check_head_kept
  check_endpoint_live
  state_facts "$head_manifest_sha"
  after_checks
}

# The fixture of a TCP forward on 8443, and the fixtures' README. A Funnel on 8443 cannot be made
# here: testcontrol grants Funnel on ports 8080 and 443 alone (testcontrol.go:1073 at v1.104.6).
capture_tcp_fixture() {
  begin_scenario fixtures 'a TCP forward on 8443, for update_test.sh'
  run_cmd sudo tailscale serve --https=8443 off >/dev/null 2>&1 || true
  if run_cmd sudo tailscale serve --bg --tcp=8443 tcp://127.0.0.1:8090 >/dev/null; then
    capture_fixture tcp-8443
    run_cmd sudo tailscale serve --tcp=8443 off >/dev/null || true
  else
    fail 'a TCP forward on 8443' 'tailscale serve --bg --tcp=8443 failed'
  fi
  # This is a hand-written ServeConfig fixture, not an observation of testcontrol granting
  # Funnel on 8443. Start with the captured HTTPS config and add its AllowFunnel map entry.
  jq --arg host "$DOMAIN:8443" '.AllowFunnel[$host] = true' \
    "$fixtures_dir/serve-status-$TS_VERSION-s3.json" >"$fixtures_dir/serve-status-$TS_VERSION-funnel-handwritten.json"
  printf '%s\n' \
    "Serve answers of tailscaled $TS_LONG_VERSION on tailscale's test control server, captured by" \
    "deploy/pi/rehearse.sh in the deploy-rehearsal job of .github/workflows/release.yml:" \
    "  sudo tailscale serve status --json >serve-status-$TS_VERSION-<name>.json" \
    "  tailscale status --self --json >self-status-$TS_VERSION-<name>.json" \
    "s3: 443 $SERVE_443_TARGET, 8443 http://127.0.0.1:8090 (the update's line), 10443 a text handler" \
    "s5: 443, 8443 a text handler (an unrelated handler), 10443 a text handler" \
    "tcp-8443: 443, 8443 a TCP forward to 127.0.0.1:8090, 10443 a text handler" \
    "A Funnel on 8443 cannot be made there: testcontrol grants Funnel on ports 8080 and 443 alone" \
    "(tstest/integration/testcontrol/testcontrol.go:1073 at v$TS_VERSION). funnel-handwritten.json is" \
    "a hand-written ipn.ServeConfig fixture, made from s3 by setting AllowFunnel[\"$DOMAIN:8443\"] = true." \
    >"$fixtures_dir/README.txt"
}

main() {
  report "# Pi update rehearsal: check c-update-boundary of dispatch://INFRA-8157" "" \
    "- run: ${GITHUB_SERVER_URL:-https://github.com}/${GITHUB_REPOSITORY:-sjawhar/ghost-wispr}/actions/runs/${GITHUB_RUN_ID:-unknown} (attempt ${GITHUB_RUN_ATTEMPT:-1})" \
    "- runner: ${ImageOS:-unknown} ${ImageVersion:-unknown}, kernel $(uname -r), $(uname -m)"
  setup_packages
  setup_head_release
  setup_current_release
  setup_failed_start_release
  fetch_old70
  setup_fixture_sets
  setup_release_server
  setup_control
  setup_tailscale
  setup_join
  setup_certificate
  setup_pi
  setup_serve
  prove_d1
  seed_recordings
  scenario_s1
  scenario_s2
  scenario_provisioning
  scenario_s3
  scenario_s4
  scenario_s5
  scenario_s6
  scenario_s6b
  scenario_s7
  endpoint_scenes
  capture_tcp_fixture
  provisioning_scenes
}

main
