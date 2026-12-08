#!/usr/bin/env bash
# Runs docs/pi-setup.md's own bash blocks, read from the runbook after their runbook_blocks_test.sh
# markers, against fakes, and checks the names in each:
#
#   download-latest  on the Pi: download the latest release's deploy set, check it, and enter the
#                    release directory
#   download-commit  on the Pi: the same for the release whose commit /api/version names
#   provision-key, provision-certificate, provision, models
#                    on the Pi, in the release directory: provision.sh's steps (names and flags
#                    only; provision_run_test.sh runs provision.sh)
#   accept-routes    on the Pi, in the release directory: the route check of the release's
#                    provision.sh, and `tailscale set --accept-routes` only after the check passed
#   claim-name       on a person's own device, in a checkout: claim-tailnet-name.sh with a Tailscale
#                    API access token read into its environment alone
#   deepgram-key     on a person's own device, in a checkout: add the Deepgram key, read without
#                    showing it, as a version of its Secret Manager secret
#   dispatch-token   on a person's own device, in a checkout: add a Dispatch token, read without
#                    showing it, as a version of its Secret Manager secret
#   token-check      on a person's own device, in a checkout: the hashes of the Pi's token and the
#                    secret's latest version
#   running-settings on a person's own device, in a checkout: mic_device and jabra_mute_button as
#                    the recorder runs them, from its environment, the local settings file or the
#                    installed config
#   accept           on a person's own device, in a checkout: the slice 1 acceptance driver
#   test-take        on the Pi, as ghost-wispr: record one take as a test session through the
#                    recorder's API, fetch its WAV and delete the session ("Accept the meeting
#                    voice", point 9). It names no file of a release or a checkout, only files under
#                    $HOME, so it is not in the file check below; it runs against a fake recorder.
#
# A block that downloads the release may name only the files the release publishes for the Pi (the
# assets release.yml's publish command names), a block that runs in the release directory only
# files that the release tarball holds, and a block
# that runs in a checkout only files that the checkout tracks. Each PI_ variable a block reads must
# be set by the pi.env of where it runs and by deploy/pi/test-pi.env. Each `./provision.sh` command
# of a release block passes no argument or a flag of provision.sh's case statement. The release
# directory and the published files are what deploy/pi/build-deploy-tarball.sh writes. The blocks
# read the neutral deployment settings in deploy/pi/test-pi.env. The fakes stand in for GitHub, the
# Pi's ip, tailscale, sudo and recorder, the Tailscale API, Secret Manager and the driver, so a pass
# does not show that a procedure works on the Pi.
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly test_env="$repo_root/deploy/pi/test-pi.env"
# RUNBOOK_BLOCKS_TEST_DOC names another copy of the runbook, to show the test fails on it.
readonly doc="${RUNBOOK_BLOCKS_TEST_DOC:-$repo_root/docs/pi-setup.md}"
work_dir=$(mktemp -d)
readonly work_dir
trap 'rm -rf -- "$work_dir"' EXIT

fail() {
  printf 'runbook blocks test FAILED: %s\n' "$*" >&2
  exit 1
}

# block prints the bash block that follows the runbook's marker for name. The marker and the block
# may be indented, as in a list item.
block() {
  awk -v marker="<!-- runbook_blocks_test.sh: $1 -->" '
    { line = $0; sub(/^ +/, "", line) }
    line == marker { found = 1; next }
    found && !capture && line == "```bash" { capture = 1; next }
    capture && line == "```" { exit }
    capture { print }
  ' "$doc"
}

readonly blocks=(download-latest download-commit provision-key provision-certificate provision models accept-routes
  claim-name deepgram-key dispatch-token token-check running-settings accept)
# Where a person runs each block: after a download of the release's published files, in the release
# directory, or in a checkout.
declare -A runs_in=([download-latest]=assets [download-commit]=assets [provision-key]=release
  [provision-certificate]=release [provision]=release [models]=release [accept-routes]=release
  [claim-name]=checkout [deepgram-key]=checkout [dispatch-token]=checkout [token-check]=checkout
  [running-settings]=checkout [accept]=checkout)
for name in "${blocks[@]}"; do
  [[ -n $(block "$name") ]] || fail "docs/pi-setup.md has no bash block after <!-- runbook_blocks_test.sh: $name -->"
done

# The release directory. The release binary is a fake that answers link-versions as a binary
# without that subcommand does.
cat >"$work_dir/ghost-wispr-linux-arm64" <<'EOF'
#!/usr/bin/env bash
printf 'unknown subcommand "%s"\n' "${1:-}" >&2
exit 2
EOF
chmod +x "$work_dir/ghost-wispr-linux-arm64"
readonly release_dir="$work_dir/release"
bash "$repo_root/deploy/pi/build-deploy-tarball.sh" --stage 0123456789abcdef0123456789abcdef01234567 \
  "$work_dir/ghost-wispr-linux-arm64" "$release_dir" >"$work_dir/build.out" 2>&1 \
  || fail "deploy/pi/build-deploy-tarball.sh --stage failed: $(<"$work_dir/build.out")"
release_files=$(find "$release_dir" -mindepth 1 -maxdepth 1 -type f -printf '%f\n') \
  || fail "cannot list the release directory $release_dir"
[[ -n $release_files ]] || fail "UNKNOWN: the release directory $release_dir holds no file, so the test cannot tell what the tarball holds"
grep -Fqx manifest.json <<<"$release_files" \
  || fail "the release directory holds no manifest.json, so it is not the tarball's directory: $(paste -sd ' ' <<<"$release_files")"
tracked=$(git -C "$repo_root" ls-files) || fail "cannot list the files the checkout tracks"
[[ -n $tracked ]] || fail "UNKNOWN: git ls-files listed no file in $repo_root, so the test cannot tell what the checkout holds"

# Two published releases, as GitHub serves their assets: commit A, the older, and commit B, the
# latest. $work_dir/assets/<tag> holds the files build-deploy-tarball.sh writes for each and the
# binary its manifest.json names with its .sha256, as release.yml's build writes them.
readonly commit_a=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa commit_b=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
readonly tag_a=v2026.11.25-aaaaaaa tag_b=v2026.11.26-bbbbbbb
for release in "$commit_a $tag_a" "$commit_b $tag_b"; do
  read -r commit tag <<<"$release"
  mkdir -p "$work_dir/assets/$tag"
  bash "$repo_root/deploy/pi/build-deploy-tarball.sh" "$commit" "$work_dir/ghost-wispr-linux-arm64" "$work_dir/assets/$tag" \
    >"$work_dir/build.out" 2>&1 || fail "deploy/pi/build-deploy-tarball.sh failed: $(<"$work_dir/build.out")"
  cp -- "$work_dir/ghost-wispr-linux-arm64" "$work_dir/assets/$tag/ghost-wispr-linux-arm64"
  chmod 0644 "$work_dir/assets/$tag/ghost-wispr-linux-arm64"
  (cd -- "$work_dir/assets/$tag" && sha256sum ghost-wispr-linux-arm64 >ghost-wispr-linux-arm64.sha256)
done
cp -R -- "$work_dir/assets/$tag_b" "$work_dir/assets/latest"
asset_files=$(find "$work_dir/assets/latest" -mindepth 1 -maxdepth 1 -type f -printf '%f\n') \
  || fail "cannot list the published files"
grep -Fqx ghost-wispr-pi-deploy.tar.gz <<<"$asset_files" \
  || fail "UNKNOWN: build-deploy-tarball.sh wrote no ghost-wispr-pi-deploy.tar.gz, so the test cannot tell what a release publishes: $(paste -sd ' ' <<<"$asset_files")"
# The assets release.yml's publish command publishes: the words after `gh release create "$TAG"`, up
# to its first flag. Each file the fakes serve as an asset must be one of them, so a block that names
# a file the release does not publish fails check_named below.
read -ra publish_words <<<"$(awk '/# release-publish-command:start/ { inside = 1; next }
  /# release-publish-command:end/ { exit } inside { sub(/\\$/, ""); print }' "$repo_root/.github/workflows/release.yml" | paste -sd ' ')"
# shellcheck disable=SC2016 # "$TAG" is release.yml's text, compared here, never expanded.
[[ ${publish_words[*]:0:4} == 'gh release create "$TAG"' ]] \
  || fail "UNKNOWN: release.yml's publish command is not gh release create \"\$TAG\" <assets>: ${publish_words[*]:-nothing}"
published_assets=()
for ((i = 4; i < ${#publish_words[@]}; i++)); do
  [[ ${publish_words[i]} != -* ]] || break
  published_assets+=("${publish_words[i]}")
done
((${#published_assets[@]} > 0)) || fail "UNKNOWN: found no asset in release.yml's publish command"
while IFS= read -r file; do
  printf '%s\n' "${published_assets[@]}" | grep -Fqx -- "$file" \
    || fail "the test serves $file as a release asset, which release.yml does not publish ($(paste -sd ' ' < <(printf '%s\n' "${published_assets[@]}")))"
done <<<"$asset_files"
# GitHub's release list, newest first, 100 a page: page 1 holds commit B's release and 99 releases of
# other commits, which publish no asset here; page 2, a short page and so the last, holds commit A's.
# So commit A's release is found only by a block that reads past page 1.
mkdir -p "$work_dir/releases"
jq -n --arg b "$commit_b" --arg tb "$tag_b" \
  '[{tag_name: $tb, target_commitish: $b}] + [range(1; 100) | {tag_name: "v2026.11.26-filler\(.)", target_commitish: ("f" * 39 + (. % 10 | tostring))}]' \
  >"$work_dir/releases/page-1.json"
jq -n --arg a "$commit_a" --arg ta "$tag_a" '[{tag_name: $ta, target_commitish: $a}]' >"$work_dir/releases/page-2.json"
[[ $(jq length "$work_dir/releases/page-1.json") == 100 ]] || fail "the test's own release list has no full first page"

# named_files prints each file the text on stdin names: each word that ends in a file suffix, less a
# leading ./, and not an absolute path, a path under ~ or a path under a variable. The path in the
# default of ${VARIABLE:-path} counts. A word ending in .service or .timer with no / is a systemd
# unit's name, not a file, and the body of a here-document is the script ssh sends to the Pi, which
# names the Pi's files.
named_files() {
  awk '/<<.?EOF.?$/ { print; body = 1; next } body && $0 == "EOF" { body = 0; next } !body { print }' \
    | sed -E 's/\$\{[A-Za-z_][A-Za-z0-9_]*:-/ /g
    s/\$\{?[A-Za-z_][A-Za-z0-9_]*\}?\/[^[:space:]"'\'')]*//g
    s/\$\{?[A-Za-z_][A-Za-z0-9_]*\}?//g' \
    | { grep -oE '[~A-Za-z0-9._/-]+' || true; } \
    | { grep -E '^[A-Za-z0-9_.][A-Za-z0-9._/-]*\.(sh|env|conf|yaml|yml|json|service|timer|rules|gz|sha256|crt|pem|awk|txt)$' || true; } \
    | { grep -vE '^[^/]*\.(service|timer)$' || true; } \
    | sed 's#^\./##' | LC_ALL=C sort -u
}

# check_named NAME WHERE TEXT fails when TEXT, the block NAME, names a file that WHERE does not
# hold: the release directory (a file directly in it), or the checkout (a file it tracks). It fails
# too when it finds no file the block names, since it then checked nothing.
check_named() {
  local name=$1 where=$2 text=$3 files file missing=()
  files=$(named_files <<<"$text")
  if [[ -z $files ]]; then
    printf 'UNKNOWN: found no file that the %s block names, so nothing was checked\n' "$name" >&2
    return 1
  fi
  while IFS= read -r file; do
    case $where in
      assets) [[ $file != */* ]] && grep -Fqx -- "$file" <<<"$asset_files" || missing+=("$file") ;;
      release) [[ $file != */* ]] && grep -Fqx -- "$file" <<<"$release_files" || missing+=("$file") ;;
      checkout) grep -Fqx -- "$file" <<<"$tracked" || missing+=("$file") ;;
      *) missing+=("$file") ;;
    esac
  done <<<"$files"
  ((${#missing[@]} == 0)) && return 0
  case $where in
    assets) where='release assets' ;;
    release) where='release tarball' ;;
  esac
  printf 'the %s block names %s, which the %s does not hold\n' "$name" "${missing[*]}" "$where" >&2
  return 1
}

# The check's own controls: it refuses a release block that names a checkout path or a file the
# tarball does not hold, a checkout block that names a file the checkout does not track, and a block
# in which it finds no file at all; and it accepts a release block that names a file of the tarball.
# shellcheck disable=SC2016 # Each text is block text, never expanded here.
for control in 'release bash deploy/pi/provision.sh --models' 'release ./provision-pi.sh --prepared "$prepared"' \
  'checkout source deploy/pi/no-such-settings.env' 'release echo "$PI_HOST"' 'assets tar -xzf ghost-wispr-linux-amd64.tar.gz'; do
  read -r where text <<<"$control"
  if check_named control "$where" "$text" 2>/dev/null; then
    fail "the file check passed a $where block that it must refuse: $text"
  fi
done
# shellcheck disable=SC2016 # The text is block text, never expanded here.
check_named control release 'source "${GHOST_WISPR_PI_ENV:-pi.env}" && ./provision.sh --key' \
  || fail 'the file check refused a release block that names only pi.env and provision.sh'
# A unit's name and the script a here-document sends to the Pi are not the checkout's files; a name
# after the here-document is.
remote_text=$'source deploy/pi/files/pi.env && systemctl --user show ghost-wispr.service &&\nssh pi \'bash -s\' <<\'EOF\'\ncat ghost-wispr.local.yaml\nEOF'
check_named control checkout "$remote_text" || fail 'the file check refused a unit name or a remote script'
check_named control checkout "$remote_text"$'\nsource deploy/pi/no-such-settings.env' 2>/dev/null \
  && fail 'the file check passed a name that comes after a here-document'

# pi_variables prints each PI_ variable the text on stdin reads.
pi_variables() {
  { grep -oE '\$\{?PI_[A-Z0-9_]+' || true; } | sed -E 's/^\$\{?//' | LC_ALL=C sort -u
}
# unset_in FILE NAME... prints each NAME that FILE, sourced, leaves unset or empty.
unset_in() {
  bash -c 'file=$1; shift; source "$file" >/dev/null 2>&1 || { printf "cannot source %s\n" "$file"; exit 0; }
    for name; do [[ -n ${!name:-} ]] || printf "%s\n" "$name"; done' _ "$@"
}

for name in "${blocks[@]}"; do
  text=$(block "$name")
  check_named "$name" "${runs_in[$name]}" "$text" 2>"$work_dir/why" || fail "$(<"$work_dir/why")"
  mapfile -t variables < <(pi_variables <<<"$text")
  ((${#variables[@]} > 0)) || continue
  if [[ ${runs_in[$name]} == checkout ]]; then
    pi_env=$repo_root/deploy/pi/files/pi.env
  else
    pi_env=$release_dir/pi.env
  fi
  for env_file in "$pi_env" "$test_env"; do
    unset_names=$(unset_in "$env_file" "${variables[@]}")
    [[ -z $unset_names ]] || fail "the $name block reads $(paste -sd ' ' <<<"$unset_names"), which $env_file does not set"
  done
done

# The flags provision.sh takes as its first argument: the arms of its case statement.
# shellcheck disable=SC2016 # ${1:-} is provision.sh's text, which awk compares.
accepted_flags=$(awk '$0 == "case ${1:-} in" { inside = 1; next } inside && $0 == "esac" { exit }
  inside && /^  --[a-z-]+\)$/ { sub(/^  /, ""); sub(/\)$/, ""); print }' "$release_dir/provision.sh")
[[ -n $accepted_flags ]] || fail "UNKNOWN: found no flag in the case statement of the release's provision.sh"
# provision_calls prints one line for each ./provision.sh command in the text on stdin: its first
# argument, or (none) when it passes none. `source ./provision.sh` runs no command.
provision_calls() {
  { grep -oE '(source +)?\./provision\.sh( +[^ ;&|)]+)?' || true; } | { grep -v '^source ' || true; } \
    | sed -E 's#^\./provision\.sh *##; s#^$#(none)#'
}
# check_flags NAME TEXT fails when a ./provision.sh command of TEXT, the block NAME, passes a first
# argument that is not one of accepted_flags.
check_flags() {
  local argument bad=()
  while IFS= read -r argument; do
    [[ $argument == '(none)' ]] || grep -Fqx -- "$argument" <<<"$accepted_flags" || bad+=("$argument")
  done < <(provision_calls <<<"$2")
  ((${#bad[@]} == 0)) && return 0
  printf 'the %s block runs ./provision.sh %s, which is not a flag of provision.sh (%s)\n' "$1" "${bad[*]}" \
    "$(paste -sd ' ' <<<"$accepted_flags")" >&2
  return 1
}
check_flags control './provision.sh --bogus' 2>/dev/null && fail 'the flag check passed ./provision.sh --bogus'
check_flags control 'cd x && ./provision.sh --models abc && ./provision.sh' \
  || fail 'the flag check refused ./provision.sh --models and ./provision.sh with no argument'
[[ -z $(provision_calls <<<"check=\$(bash -c 'source ./provision.sh && f')") ]] \
  || fail 'the flag check counts source ./provision.sh as a command'
provision_commands=0
for name in "${blocks[@]}"; do
  [[ ${runs_in[$name]} == release ]] || continue
  text=$(block "$name")
  check_flags "$name" "$text" 2>"$work_dir/why" || fail "$(<"$work_dir/why")"
  calls=$(provision_calls <<<"$text")
  [[ -z $calls ]] || provision_commands=$((provision_commands + $(grep -c '' <<<"$calls")))
done
((provision_commands >= 4)) \
  || fail "the release blocks run ./provision.sh $provision_commands times, not at least 4 (--key, --certificate, no argument, --models), so the flag check saw too little"

# --- accept-routes: on the Pi, in the release directory.

# The fake Pi's ip, tailscale and sudo, first on the block's PATH. ip prints F-ip-pi. tailscale keeps
# the accept-routes setting, RouteAll, in $TEST_PI/route-all (false when that file is absent), sets
# it only as root (under the fake sudo), and logs each call in $TEST_PI/log. Its `status --json`
# prints $TEST_PI_STATUS (F-status-router by default), or fails under TEST_PI_STATUS_EXIT.
readonly pi_bin="$work_dir/pi-bin" pi_fixtures="$work_dir/pi-fixtures"
mkdir -p "$pi_bin" "$pi_fixtures"
cat >"$pi_bin/ip" <<'EOF'
#!/usr/bin/env bash
[[ $* == '-4 -o addr' ]] || { printf 'fake Pi ip: unexpected call: ip %s\n' "$*" >&2; exit 2; }
cat -- "$TEST_PI_FIXTURES/F-ip-pi"
EOF
cat >"$pi_bin/tailscale" <<'EOF'
#!/usr/bin/env bash
printf 'tailscale %s\n' "$*" >>"$TEST_PI/log"
route_all=$(cat -- "$TEST_PI/route-all" 2>/dev/null) || route_all=false
case $* in
  'status --json')
    if [[ -n ${TEST_PI_STATUS_EXIT:-} ]]; then
      printf 'failed to connect to the local Tailscale daemon\n' >&2
      exit "$TEST_PI_STATUS_EXIT"
    fi
    cat -- "$TEST_PI_FIXTURES/${TEST_PI_STATUS:-F-status-router}"
    ;;
  'set --accept-routes')
    [[ ${TEST_PI_ROOT:-} == 1 ]] || { printf 'fake Pi tailscale: changing preferences needs root\n' >&2; exit 1; }
    [[ -z ${TEST_PI_SET_FAIL:-} ]] || { printf 'fake Pi tailscale: set failed\n' >&2; exit 1; }
    printf 'true\n' >"$TEST_PI/route-all"
    ;;
  'debug prefs') printf '{"RouteAll":%s}\n' "$route_all" ;;
  *) printf 'fake Pi tailscale: unexpected call: tailscale %s\n' "$*" >&2; exit 2 ;;
esac
EOF
cat >"$pi_bin/sudo" <<'EOF'
#!/usr/bin/env bash
printf 'sudo %s\n' "$*" >>"$TEST_PI/log"
TEST_PI_ROOT=1 exec "$@"
EOF
# A sh that reads the check program and runs none of it, as when the program reaches sh cut short.
mkdir -p "$work_dir/cut-bin"
cat >"$work_dir/cut-bin/sh" <<'EOF'
#!/usr/bin/env bash
cat >/dev/null
EOF
chmod +x "$pi_bin/"* "$work_dir/cut-bin/sh"
# F-ip-pi: the office Pi's `ip -4 -o addr`, captured on the Pi on 2026-11-20 at 06:2xZ and posted on
# dispatch://INFRA-4587/comment/214b89f6-725d-4230-9e03-f94c8eae1187, with a neutral tailscale0
# address, in the form iproute2 prints with -o for a real kernel, which always sends the address's
# lifetimes: the posted reading was cut at the `\` that comes before them (iproute2 6.15.0,
# ip/ipaddress.c:1674-1684 and ip/ip.c:302).
cat >"$pi_fixtures/F-ip-pi" <<'EOF'
1: lo    inet 127.0.0.1/8 scope host lo\       valid_lft forever preferred_lft forever
3: wlan0    inet 192.168.1.136/24 brd 192.168.1.255 scope global dynamic noprefixroute wlan0\       valid_lft 85520sec preferred_lft 85520sec
4: tailscale0    inet 100.64.0.2/32 scope global tailscale0\       valid_lft forever preferred_lft forever
EOF
# F-status-router: a `tailscale status --json` in the shape of Tailscale v1.104.1's
# ipn/ipnstate/ipnstate.go, with neutral names and addresses: BackendState and Self, then Peer keyed
# by node key (line 81), each peer with its HostName and DNSName (lines 242 and 246), and
# PrimaryRoutes only when it routes (line 266, omitempty). router-a routes 10.1.0.0/16, INFRA-3709's
# Pod range, the route that INFRA-4587 adds. svc-frontdoor routes a service /32 and an IPv6
# /128, the shape of the office Pi's reading on
# dispatch://INFRA-4587/comment/214b89f6-725d-4230-9e03-f94c8eae1187. member-a routes nothing.
cat >"$pi_fixtures/F-status-router" <<'EOF'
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
      "HostName": "member-a",
      "DNSName": "member-a.example-tailnet.ts.net.",
      "OS": "linux",
      "TailscaleIPs": ["100.64.0.5", "fd7a:115c:a1e0::5"],
      "Online": true
    }
  }
}
EOF
# F-status-overlap: the same tailnet, where router-a also routes the office network of wlan0.
jq '(.Peer[] | select(.HostName == "router-a") | .PrimaryRoutes) += ["192.168.0.0/16"]' \
  "$pi_fixtures/F-status-router" >"$pi_fixtures/F-status-overlap"

block accept-routes >"$work_dir/accept-routes.sh"
readonly accepted_prefix='ghost-wispr routes: no route of a peer overlaps a network of the Pi: '
# run_route_step runs the block as a person pastes it on the Pi, with plain bash (no -e, no
# pipefail), in the directory given second (the release directory by default), against the fake Pi
# of the case directory given first. It keeps the exit status in route_step_exit, stdout and stderr
# in <case>/out, and the Pi's tailscale and sudo calls in <case>/log. TEST_PATH_FIRST puts another
# directory before the fake Pi's on PATH.
run_route_step() {
  local case_dir=$1 dir=${2:-$release_dir}
  mkdir -p "$case_dir"
  : >"$case_dir/log"
  route_step_exit=0
  (
    cd "$dir"
    TEST_PI="$case_dir" TEST_PI_FIXTURES="$pi_fixtures" PATH="${TEST_PATH_FIRST:+$TEST_PATH_FIRST:}$pi_bin:$PATH" \
      bash "$work_dir/accept-routes.sh"
  ) >"$case_dir/out" 2>&1 || route_step_exit=$?
}
# set_ran CASE: the block ran tailscale set in CASE.
set_ran() { grep -q 'tailscale set' "$1/log"; }

# No route overlaps a network of the Pi: the block accepts the routes, as root, and ends by printing
# RouteAll, true.
run_route_step "$work_dir/routes-none"
d1="the route block did not accept the routes on a Pi whose networks no route overlaps: $(<"$work_dir/routes-none/out")"
[[ $route_step_exit == 0 ]] || fail "$d1"
grep -Fxq 'sudo tailscale set --accept-routes' "$work_dir/routes-none/log" || fail "$d1"
grep -q -e "^$accepted_prefix" "$work_dir/routes-none/out" || fail "$d1"
[[ $(tail -n 1 -- "$work_dir/routes-none/out") == true ]] || fail "$d1"

# A peer's route overlaps the office network: the check refuses, and the block does not accept.
TEST_PI_STATUS=F-status-overlap run_route_step "$work_dir/routes-overlap"
if [[ $route_step_exit == 0 ]] || set_ran "$work_dir/routes-overlap"; then
  fail "the route block accepted the routes although a route overlaps the Pi's network: $(<"$work_dir/routes-overlap/out")"
fi
grep -q 'overlaps 192.168.0.0/16 of router-a' "$work_dir/routes-overlap/out" \
  || fail "the route block did not print the overlap the check found: $(<"$work_dir/routes-overlap/out")"

# The check cannot read the tailnet's status: the block does not accept.
TEST_PI_STATUS_EXIT=1 run_route_step "$work_dir/routes-unread"
if [[ $route_step_exit == 0 ]] || set_ran "$work_dir/routes-unread"; then
  fail "the route block accepted the routes although the check could not read the status: $(<"$work_dir/routes-unread/out")"
fi

# A release whose provision.sh defines no route_overlap_check_script: the block runs no check and
# calls no tailscale.
older_release="$work_dir/older-release"
cp -R -- "$release_dir" "$older_release"
sed 's/route_overlap_check_script/no_route_overlap_check_script/g' "$release_dir/provision.sh" >"$older_release/provision.sh"
run_route_step "$work_dir/routes-older" "$older_release"
if [[ $route_step_exit == 0 ]] || [[ -s $work_dir/routes-older/log ]]; then
  fail "the route block called tailscale with no check to run: $(<"$work_dir/routes-older/log")"
fi

# The check program runs none of its body and prints nothing: the block does not accept.
TEST_PATH_FIRST="$work_dir/cut-bin" run_route_step "$work_dir/routes-cut"
if [[ $route_step_exit == 0 ]] || set_ran "$work_dir/routes-cut"; then
  fail "the route block accepted the routes although the check printed no acceptance line: $(<"$work_dir/routes-cut/out")"
fi

# tailscale set fails: the block fails, and prints no RouteAll.
TEST_PI_SET_FAIL=1 run_route_step "$work_dir/routes-set-failed"
if [[ $route_step_exit == 0 ]] || grep -qx true "$work_dir/routes-set-failed/out"; then
  fail "the route block reported success although tailscale set failed: $(<"$work_dir/routes-set-failed/out")"
fi

# --- deepgram-key and dispatch-token: on a person's own device, in a checkout.

# The neutral settings the blocks read, which the fakes check their calls against.
# shellcheck source=/dev/null
source "$test_env"
export PI_GCP_PROJECT PI_DEEPGRAM_SECRET PI_DISPATCH_TOKEN_SECRET
# The values a person types, and the names of the .env lines the Pi holds them in. No value is a
# real credential.
readonly deepgram_value=test-value-of-the-deepgram-setting dispatch_value=test-value-of-the-dispatch-setting
readonly dispatch_variable=GHOST_WISPR_DISPATCH_TOKEN deepgram_variable=GHOST_WISPR_DEEPGRAM_API_KEY
declare -A secret_of=([deepgram-key]=$PI_DEEPGRAM_SECRET [dispatch-token]=$PI_DISPATCH_TOKEN_SECRET)
declare -A value_of=([deepgram-key]=$deepgram_value [dispatch-token]=$dispatch_value)

# gcloud adds a version of one of the Pi's two credentials as Secret Manager does, from a file alone: it
# records its arguments, refuses an empty file, and keeps the file's bytes and mode in
# $TEST_SECRETS. TEST_GCLOUD_FAIL refuses every call. curl logs its call and fails: no secret block
# calls a web API.
mkdir -p "$work_dir/secret-bin"
cat >"$work_dir/secret-bin/gcloud" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'gcloud %s\n' "$*" >>"$TEST_ARGV_LOG"
[[ $# == 6 && $1 == secrets && $2 == versions && $3 == add && ($4 == "$PI_DEEPGRAM_SECRET" || $4 == "$PI_DISPATCH_TOKEN_SECRET") \
  && $5 == "--project=$PI_GCP_PROJECT" && $6 == --data-file=* ]] \
  || { printf 'fake gcloud: unexpected call: gcloud %s\n' "$*" >&2; exit 2; }
[[ -z ${TEST_GCLOUD_FAIL:-} ]] || { printf 'ERROR: (gcloud.secrets.versions.add) PERMISSION_DENIED\n' >&2; exit 1; }
file=${6#--data-file=}
[[ -s $file ]] || { printf 'ERROR: (gcloud.secrets.versions.add) INVALID_ARGUMENT: the data file %s is empty\n' "$file" >&2; exit 1; }
version=$(($(find "$TEST_SECRETS" -name "$4.*.data" | wc -l) + 1))
cp -- "$file" "$TEST_SECRETS/$4.$version.data"
stat -c %a -- "$file" >"$TEST_SECRETS/$4.$version.mode"
printf 'Created version [%s] of the secret [%s].\n' "$version" "$4" >&2
EOF
cat >"$work_dir/secret-bin/curl" <<'EOF'
#!/usr/bin/env bash
printf 'curl %s\n' "$*" >>"$TEST_ARGV_LOG"
exit 7
EOF
chmod +x "$work_dir/secret-bin/"*

# versions CASE prints how many versions the block added in CASE.
versions() { find "$1/secrets" -name '*.data' | wc -l; }
# left_behind CASE prints each file the block left in CASE's TMPDIR and HOME.
left_behind() { find "$1/tmp" "$1/home" -mindepth 1 -print; }
# run_secret_block NAME CASE INPUT runs the block NAME as a person pastes it, with plain bash, in the
# checkout, with INPUT as what the person types and HOME and TMPDIR in CASE, then prints each shell
# variable that still holds NAME's value. It keeps the exit status in secret_exit, the output in
# <case>/out, the calls in <case>/argv.log and the secret's versions in <case>/secrets.
run_secret_block() {
  local name=$1 case_dir=$2 input=$3
  mkdir -p "$case_dir/home" "$case_dir/tmp" "$case_dir/secrets"
  : >"$case_dir/argv.log"
  # shellcheck disable=SC2016 # The lines are block text, expanded when the block runs.
  { block "$name"; printf '%s\n' 'rc=$?' \
    'for v in $(compgen -v); do [ "$v" = TEST_VALUE ] && continue; case ${!v-} in *"$TEST_VALUE"*) echo "left:$v" ;; esac; done' \
    'exit "$rc"'; } >"$case_dir/run.sh"
  secret_exit=0
  (
    cd "$repo_root"
    HOME="$case_dir/home" TMPDIR="$case_dir/tmp" GHOST_WISPR_PI_ENV="$test_env" TEST_ARGV_LOG="$case_dir/argv.log" \
      TEST_SECRETS="$case_dir/secrets" TEST_VALUE="${value_of[$name]}" PATH="$work_dir/secret-bin:$PATH" \
      bash "$case_dir/run.sh" <<<"$input"
  ) >"$case_dir/out" 2>&1 || secret_exit=$?
}
for name in deepgram-key dispatch-token; do
  value=${value_of[$name]} secret_name=${secret_of[$name]} case_dir="$work_dir/$name"
  # The blocks read the value from stdin here, where no terminal echoes it, so only the block's text
  # shows that a person's terminal does not show the value as they type it.
  [[ $(block "$name") == *"IFS= read -r -s -p "* ]] || fail "the $name block reads the value without read -s, so the terminal shows it"
  run_secret_block "$name" "$case_dir" "$value"
  [[ $secret_exit == 0 ]] || fail "the $name block failed: $(grep -vF "$value" "$case_dir/out")"
  [[ $(versions "$case_dir") == 1 ]] || fail "the $name block added $(versions "$case_dir") versions, not 1"
  cmp -s "$case_dir/secrets/$secret_name.1.data" <(printf '%s' "$value") \
    || fail "the new version of $secret_name is not the typed value, byte for byte"
  [[ $(<"$case_dir/secrets/$secret_name.1.mode") == 600 ]] \
    || fail "the $name block gave gcloud the value in a file of mode $(<"$case_dir/secrets/$secret_name.1.mode"), not 0600"
  grep -Fq "Created version [1] of the secret [$secret_name]" "$case_dir/out" || fail "the $name block did not show the version it added"
  if grep -qF "$value" "$case_dir/argv.log" "$case_dir/out"; then
    fail "the $name block put the value in an argument or in its output"
  fi
  [[ -z $(left_behind "$case_dir") ]] || fail "the $name block left files behind: $(left_behind "$case_dir")"
  # The person types nothing, or Secret Manager refuses: no version, and nothing left behind. An empty
  # read reaches no gcloud call at all.
  for failure in empty gcloud; do
    if [[ $failure == empty ]]; then
      run_secret_block "$name" "$case_dir-$failure" ''
    else
      TEST_GCLOUD_FAIL=1 run_secret_block "$name" "$case_dir-$failure" "$value"
    fi
    [[ $secret_exit != 0 ]] || fail "the $name block succeeded although $failure"
    [[ $(versions "$case_dir-$failure") == 0 ]] || fail "the $name block added a version although $failure"
    [[ -z $(left_behind "$case_dir-$failure") ]] \
      || fail "the $name block left files behind when $failure: $(left_behind "$case_dir-$failure")"
  done
  ! grep -q '^gcloud ' "$case_dir-empty/argv.log" || fail "the $name block called gcloud with an empty value: $(<"$case_dir-empty/argv.log")"
  if grep -q '^curl ' "$case_dir"*/argv.log; then
    fail "the $name block called a web API: $(grep -h '^curl ' "$case_dir"*/argv.log | paste -sd ' ')"
  fi
  if grep -q '^left:' "$case_dir"*/out; then
    fail "the $name block left the value in the shell: $(grep -h '^left:' "$case_dir"*/out | paste -sd ' ')"
  fi
done

# --- accept: on a person's own device, in a checkout.

block accept >"$work_dir/accept-block.sh"
read -r driver <<<"$(named_files <"$work_dir/accept-block.sh")"
[[ $(git -C "$repo_root" ls-files -s -- "$driver") == 100755\ * ]] \
  || fail "the slice 1 block runs $driver, which the checkout does not track as an executable file"
# The block with its driver replaced by one that reports where it ran and what it was given.
# shellcheck disable=SC2016 # The replacement is block text, expanded when the block runs.
sed "s#^${driver//./\\.}\$#\"\$TEST_ACCEPT_DRIVER\"#" "$work_dir/accept-block.sh" >"$work_dir/accept.sh"
grep -q TEST_ACCEPT_DRIVER "$work_dir/accept.sh" || fail "the slice 1 block does not run $driver as a command of its own"
cat >"$work_dir/accept-driver" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$PWD" "$#" >"$TEST_ACCEPT_RAN"
EOF
chmod +x "$work_dir/accept-driver"
mkdir -p "$work_dir/accept/home"
(
  cd "$repo_root"
  HOME="$work_dir/accept/home" TEST_ACCEPT_DRIVER="$work_dir/accept-driver" TEST_ACCEPT_RAN="$work_dir/accept/ran" \
    PATH="$work_dir/bin:$PATH" bash "$work_dir/accept.sh"
) >"$work_dir/accept/out" 2>&1 || fail "the slice 1 block failed: $(<"$work_dir/accept/out")"
[[ -s $work_dir/accept/ran ]] || fail "the slice 1 block did not run its driver"
[[ $(<"$work_dir/accept/ran") == "$repo_root"$'\n'0 ]] \
  || fail "the slice 1 block ran its driver as [$(paste -sd ' ' "$work_dir/accept/ran")], not in the checkout with no argument"

# --- download-latest and download-commit: on the Pi, in any directory.

# curl answers as GitHub and the Pi's recorder do. With -O it writes a release asset into the
# working directory; otherwise it prints the answer. It serves the assets of a tag from
# $TEST_ASSETS/<tag> and those of the latest release from $TEST_ASSETS/latest, the release list
# from $TEST_RELEASES/page-<N>.json (page 1 when the request names no page, and an empty list past
# the last page, or page 1 for every page under TEST_RELEASES_REPEAT, as an API that answers one page
# again), and /api/version with the commit $TEST_RUNNING_COMMIT.
mkdir -p "$work_dir/download-bin"
cat >"$work_dir/download-bin/curl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'curl %s\n' "$*" >>"$TEST_ARGV_LOG"
write=false url=
for arg; do
  case $arg in
    -*O*) write=true ;;
    -*) ;;
    *) url=$arg ;;
  esac
done
github=https://github.com/sjawhar/ghost-wispr/releases
file='' body=''
case $url in
  http://127.0.0.1:8080/api/version) body=$(jq -cn --arg c "$TEST_RUNNING_COMMIT" '{commit: $c}') ;;
  'https://api.github.com/repos/sjawhar/ghost-wispr/releases?per_page=100' | \
    'https://api.github.com/repos/sjawhar/ghost-wispr/releases?per_page=100&page='[1-9]*)
    page=1
    [[ $url != *'&page='* ]] || page=${url##*&page=}
    [[ -z ${TEST_RELEASES_REPEAT:-} ]] || page=1
    if [[ -f $TEST_RELEASES/page-$page.json ]]; then body=$(<"$TEST_RELEASES/page-$page.json"); else body='[]'; fi
    ;;
  "$github"/latest/download/*) file=$TEST_ASSETS/latest/${url##*/} ;;
  "$github"/download/*/*) tag=${url#"$github"/download/}; file=$TEST_ASSETS/${tag%%/*}/${url##*/} ;;
  *) printf 'curl: (6) Could not resolve the host of %s\n' "$url" >&2; exit 6 ;;
esac
if [[ -n $file ]]; then
  [[ -f $file ]] || { printf 'curl: (22) The requested URL returned error: 404\n' >&2; exit 22; }
  if $write; then cp -- "$file" "./${url##*/}"; else cat -- "$file"; fi
else
  printf '%s\n' "$body"
fi
EOF
chmod +x "$work_dir/download-bin/curl"

# run_download CASE NAME runs the block NAME as a person pastes it on the Pi, with plain bash, with
# TMPDIR in CASE, and then prints where it left the shell and the commit of the manifest there. It
# keeps the exit status in download_exit and the output in <case>/out. TEST_RUNNING names the
# commit the recorder runs (commit A by default), and TEST_ASSETS_DIR other assets.
run_download() {
  local case_dir=$1 name=$2
  mkdir -p "$case_dir/tmp" "$case_dir/home"
  : >"$case_dir/argv.log"
  # shellcheck disable=SC2016 # The lines are block text, expanded when the block runs.
  { block "$name"; printf '%s\n' 'rc=$?' '[ "$rc" = 0 ] || exit "$rc"' 'printf "at:%s\n" "$PWD"' \
    'jq -r "\"commit:\" + .commit" manifest.json'; } >"$case_dir/run.sh"
  download_exit=0
  (
    cd "$case_dir/home"
    HOME="$case_dir/home" TMPDIR="$case_dir/tmp" TEST_ARGV_LOG="$case_dir/argv.log" \
      TEST_ASSETS="${TEST_ASSETS_DIR:-$work_dir/assets}" TEST_RELEASES="$work_dir/releases" \
      TEST_RUNNING_COMMIT="${TEST_RUNNING:-$commit_a}" PATH="$work_dir/download-bin:$PATH" \
      timeout 60 bash "$case_dir/run.sh"
  ) >"$case_dir/out" 2>&1 || download_exit=$?
}
# check_download CASE COMMIT: the block ran, checked the tarball, and left the shell in the release
# directory of COMMIT's release under the case's TMPDIR.
check_download() {
  local out
  out=$(<"$1/out")
  [[ $download_exit == 0 ]] || fail "the download block of $1 failed: $out"
  grep -Fxq 'ghost-wispr-pi-deploy.tar.gz: OK' <<<"$out" || fail "the download block of $1 did not check the tarball: $out"
  grep -Fxq "commit:$2" <<<"$out" || fail "the download block of $1 did not enter the release directory of commit $2: $out"
  [[ $(grep '^at:' <<<"$out") == "at:$1/tmp/"*/ghost-wispr-pi-deploy ]] \
    || fail "the download block of $1 did not leave the shell in a release directory under TMPDIR: $out"
}
run_download "$work_dir/download-latest" download-latest
check_download "$work_dir/download-latest" "$commit_b"
# The latest release's download also fetches its binary, which provision.sh --key and --certificate
# run, beside the release directory, checks it against its .sha256, and only then makes it
# executable: provision.sh finds it there, and checks it against manifest.json too.
release_parent=$(find "$work_dir/download-latest/tmp" -mindepth 2 -maxdepth 2 -name ghost-wispr-pi-deploy -type d -printf '%h\n')
[[ -n $release_parent ]] || fail "UNKNOWN: found no release directory under $work_dir/download-latest/tmp"
grep -Fxq 'ghost-wispr-linux-arm64: OK' "$work_dir/download-latest/out" \
  || fail "the download-latest block did not check the binary: $(<"$work_dir/download-latest/out")"
cmp -s -- "$release_parent/ghost-wispr-linux-arm64" "$work_dir/assets/latest/ghost-wispr-linux-arm64" \
  || fail "the download-latest block did not download the latest release's binary beside the release directory"
[[ $(stat -c %a -- "$release_parent/ghost-wispr-linux-arm64") == 700 ]] \
  || fail "the download-latest block left the binary at mode $(stat -c %a -- "$release_parent/ghost-wispr-linux-arm64"), not 700"
# A binary that does not match its .sha256: the block stops before it makes the binary executable or
# unpacks the tarball.
cp -R -- "$work_dir/assets" "$work_dir/binary-tampered-assets"
printf 'x' >>"$work_dir/binary-tampered-assets/latest/ghost-wispr-linux-arm64"
TEST_ASSETS_DIR="$work_dir/binary-tampered-assets" run_download "$work_dir/download-latest-binary-tampered" download-latest
[[ $download_exit != 0 ]] \
  || fail "the download-latest block succeeded with a binary that does not match its .sha256: $(<"$work_dir/download-latest-binary-tampered/out")"
tampered_binary=$(find "$work_dir/download-latest-binary-tampered/tmp" -name ghost-wispr-linux-arm64 -print -quit)
[[ -n $tampered_binary && ! -x $tampered_binary \
  && -z $(find "$work_dir/download-latest-binary-tampered/tmp" -name ghost-wispr-pi-deploy -print -quit) ]] \
  || fail "the download-latest block made a binary that does not match its .sha256 executable, or unpacked the tarball"
run_download "$work_dir/download-commit-a" download-commit
check_download "$work_dir/download-commit-a" "$commit_a"
# Commit A's release is on page 2 of the release list, so the block read past page 1.
grep -Fq 'releases?per_page=100&page=2' "$work_dir/download-commit-a/argv.log" \
  || fail "the download-commit block did not read page 2 of the releases: $(grep 'api.github.com' "$work_dir/download-commit-a/argv.log")"
TEST_RUNNING=$commit_b run_download "$work_dir/download-commit-b" download-commit
check_download "$work_dir/download-commit-b" "$commit_b"
! grep -Fq 'page=2' "$work_dir/download-commit-b/argv.log" \
  || fail "the download-commit block read page 2 although page 1 holds the release"

# The recorder runs a commit that no release has: the block reads every page, says that no release
# names the commit, and stops before it makes a directory. An API that answers page 1 for every page
# ends the block the same way, so the search cannot run forever.
readonly commit_c=cccccccccccccccccccccccccccccccccccccccc
for case_name in no-release repeat; do
  case_dir="$work_dir/download-$case_name"
  if [[ $case_name == no-release ]]; then
    want=$commit_c
    TEST_RUNNING=$want run_download "$case_dir" download-commit
  else
    want=$commit_a
    TEST_RUNNING=$want TEST_RELEASES_REPEAT=1 run_download "$case_dir" download-commit
  fi
  [[ $download_exit != 0 ]] || fail "the download-commit block succeeded for a commit no release names ($case_name): $(<"$case_dir/out")"
  [[ $download_exit != 124 ]] || fail "the download-commit block did not end within 60 s ($case_name)"
  grep -Fq "no release names commit $want" "$case_dir/out" \
    || fail "the download-commit block did not say that no release names commit $want ($case_name): $(<"$case_dir/out")"
  [[ -z $(find "$case_dir/tmp" -mindepth 1 -print -quit) ]] \
    || fail "the download-commit block made a directory for a commit no release names ($case_name)"
done
grep -Fq 'releases?per_page=100&page=2' "$work_dir/download-no-release/argv.log" \
  || fail "the download-commit block gave up on commit $commit_c before it read page 2"
! grep -Fq 'page=3' "$work_dir/download-no-release/argv.log" \
  || fail "the download-commit block read past page 2, a short page and so the last"

# A tarball that does not match its .sha256: each block stops before it unpacks the tarball.
cp -R -- "$work_dir/assets" "$work_dir/tampered-assets"
for tag in latest "$tag_a"; do
  printf 'x' >>"$work_dir/tampered-assets/$tag/ghost-wispr-pi-deploy.tar.gz"
done
for name in download-latest download-commit; do
  TEST_ASSETS_DIR="$work_dir/tampered-assets" run_download "$work_dir/$name-tampered" "$name"
  [[ $download_exit != 0 ]] || fail "the $name block succeeded with a tarball that does not match its .sha256: $(<"$work_dir/$name-tampered/out")"
  [[ -z $(find "$work_dir/$name-tampered/tmp" -name ghost-wispr-pi-deploy -print -quit) ]] \
    || fail "the $name block unpacked a tarball that does not match its .sha256"
done


# --- claim-name: on a person's own device, in a checkout.

# The fake Tailscale API is claim_tailnet_name_test.sh's own curl, read from that test.
mkdir -p "$work_dir/claim-bin"
awk -v start="cat >\"\$work_dir/bin/curl\" <<'EOF'" '$0 == start { capture = 1; next } capture && $0 == "EOF" { exit }
  capture { print }' "$repo_root/deploy/pi/claim_tailnet_name_test.sh" >"$work_dir/claim-bin/curl"
grep -q 'api.tailscale.com' "$work_dir/claim-bin/curl" \
  || fail "UNKNOWN: found no fake Tailscale API curl in deploy/pi/claim_tailnet_name_test.sh"
chmod +x "$work_dir/claim-bin/curl"
readonly TAILSCALE_KEY=fake-tailscale-api-key-for-the-runbook-test
readonly claim_tagged='{"id":"222","name":"ghost-wispr-1.example-tailnet.ts.net","hostname":"ghost-wispr","user":"","tags":["tag:ghost-wispr"],"connectedToControl":true}'
readonly claim_temporary='{"id":"111","name":"ghost-wispr.example-tailnet.ts.net","hostname":"ghost-wispr","user":"operator@example.test","tags":null,"connectedToControl":false}'
block claim-name >"$work_dir/claim-block.sh"
# run_claim CASE INPUT runs the block as a person pastes it, with plain bash, in the checkout, with
# INPUT as what the person types, on a tailnet of the tagged device and the temporary one. Then it
# prints each shell variable but TEST_KEY that still holds the token. It keeps the exit status in
# claim_exit, the output in <case>/out, curl's arguments in <case>/argv and the tailnet in
# <case>/state.json.
run_claim() {
  local case_dir=$1 input=$2
  mkdir -p "$case_dir"
  jq -cn --argjson t "$claim_tagged" --argjson o "$claim_temporary" '{devices: [$t, $o]}' >"$case_dir/state.json"
  cp -- "$case_dir/state.json" "$case_dir/before.json"
  : >"$case_dir/argv"
  # shellcheck disable=SC2016 # The lines are block text, expanded when the block runs.
  { cat "$work_dir/claim-block.sh"; printf '%s\n' 'rc=$?' \
    'for v in $(compgen -v); do [ "$v" = TEST_KEY ] && continue; case ${!v-} in *"$TEST_KEY"*) echo "left:$v" ;; esac; done' \
    'exit "$rc"'; } >"$case_dir/run.sh"
  claim_exit=0
  (
    cd "$repo_root"
    unset TAILSCALE_API_KEY
    TEST_STATE="$case_dir/state.json" TEST_ARGV="$case_dir/argv" TEST_KEY="$TAILSCALE_KEY" GHOST_WISPR_PI_ENV="$test_env" \
      PATH="$work_dir/claim-bin:$PATH" bash "$case_dir/run.sh" <<<"$input"
  ) >"$case_dir/out" 2>&1 || claim_exit=$?
}
run_claim "$work_dir/claim" "$TAILSCALE_KEY"
[[ $claim_exit == 0 ]] || fail "the claim-name block failed: $(grep -vF "$TAILSCALE_KEY" "$work_dir/claim/out")"
[[ $(jq -c '[.devices[] | {id, name}]' "$work_dir/claim/state.json") == '[{"id":"222","name":"ghost-wispr.example-tailnet.ts.net"}]' ]] \
  || fail "the claim-name block left the tailnet as $(jq -c '[.devices[] | {id, name}]' "$work_dir/claim/state.json")"
if grep -qF "$TAILSCALE_KEY" "$work_dir/claim/argv" "$work_dir/claim/out"; then
  fail "the claim-name block put the Tailscale token in an argument or in its output"
fi
! grep -q '^left:' "$work_dir/claim/out" \
  || fail "the claim-name block left the token in the shell: $(grep '^left:' "$work_dir/claim/out" | paste -sd ' ')"
# The person types nothing: the script refuses before it calls the Tailscale API.
run_claim "$work_dir/claim-empty" ''
[[ $claim_exit != 0 ]] || fail "the claim-name block succeeded with no token"
[[ ! -s $work_dir/claim-empty/argv ]] || fail "the claim-name block called the Tailscale API with no token"
cmp -s "$work_dir/claim-empty/before.json" "$work_dir/claim-empty/state.json" || fail "the claim-name block changed the tailnet with no token"

# --- token-check: on a person's own device, in a checkout.

# ssh reaches the fake Pi: it runs the command with the Pi's .env at $TEST_PI_ENV_FILE. gcloud prints
# the latest version of the Pi's Dispatch token secret, $TEST_SECRET_VALUE.
export PI_HOST
mkdir -p "$work_dir/check-bin"
cat >"$work_dir/check-bin/ssh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'ssh %s\n' "$*" >>"$TEST_ARGV_LOG"
[[ $# == 2 && $1 == "ghost-wispr@$PI_HOST" ]] || { printf 'fake ssh: unexpected call: ssh %s\n' "$*" >&2; exit 255; }
bash -c "${2//\/opt\/ghost-wispr\/.env/$TEST_PI_ENV_FILE}"
EOF
cat >"$work_dir/check-bin/gcloud" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'gcloud %s\n' "$*" >>"$TEST_ARGV_LOG"
[[ $* == "secrets versions access latest --secret=$PI_DISPATCH_TOKEN_SECRET --project=$PI_GCP_PROJECT" ]] \
  || { printf 'fake gcloud: unexpected call: gcloud %s\n' "$*" >&2; exit 2; }
printf '%s' "$TEST_SECRET_VALUE"
EOF
chmod +x "$work_dir/check-bin/"*
block token-check >"$work_dir/token-check.sh"
readonly empty_sha256='e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  -'
# run_token_check CASE SECRET_VALUE PI_VALUE runs the block as a person pastes it, with plain bash, in
# the checkout: SECRET_VALUE is the secret's latest version, and PI_VALUE the value of the Pi's
# Dispatch token line in its .env (no such line when empty). It fails unless the block prints exactly
# two SHA-256 lines and neither value, and keeps them in check_lines.
run_token_check() {
  local case_dir=$1 secret_value=$2 pi_value=$3
  mkdir -p "$case_dir"
  : >"$case_dir/argv.log"
  {
    printf 'GHOST_WISPR_ADDR=127.0.0.1:8080\n'
    [[ -z $pi_value ]] || printf '%s=%s\n' "$dispatch_variable" "$pi_value"
    printf 'GHOST_WISPR_JABRA_MUTE_BUTTON=true\n'
  } >"$case_dir/pi.env-file"
  token_check_exit=0
  (
    cd "$repo_root"
    GHOST_WISPR_PI_ENV="$test_env" TEST_ARGV_LOG="$case_dir/argv.log" TEST_SECRET_VALUE="$secret_value" \
      TEST_PI_ENV_FILE="$case_dir/pi.env-file" PATH="$work_dir/check-bin:$PATH" bash "$work_dir/token-check.sh"
  ) >"$case_dir/out" 2>&1 || token_check_exit=$?
  mapfile -t check_lines <"$case_dir/out"
  [[ $token_check_exit == 0 && ${#check_lines[@]} == 2 && ${check_lines[0]} =~ ^[0-9a-f]{64}\ \ -$ && ${check_lines[1]} =~ ^[0-9a-f]{64}\ \ -$ ]] \
    || fail "the token-check block did not print exactly two hashes in $case_dir: $(<"$case_dir/out")"
  if grep -qF -e "$dispatch_value" -e another-test-value "$case_dir/out" "$case_dir/argv.log"; then
    fail "the token-check block put a token in its output or an argument in $case_dir"
  fi
}
# The Pi runs with the secret's latest version: two equal hashes, the hash of that value.
run_token_check "$work_dir/token-check-equal" "$dispatch_value" "$dispatch_value"
[[ ${check_lines[0]} == "$(printf '%s' "$dispatch_value" | sha256sum)" && ${check_lines[1]} == "${check_lines[0]}" ]] \
  || fail "the token-check block's hashes of the same token are not equal, or are not its SHA-256: ${check_lines[*]}"
# The secret holds another value: the hashes differ, so the reading can fail.
run_token_check "$work_dir/token-check-different" another-test-value "$dispatch_value"
[[ ${check_lines[0]} != "${check_lines[1]}" ]] || fail "the token-check block printed equal hashes for two tokens"
# The secret's latest version ends in a line feed, as a value saved from a file can, and as pi-secrets
# drops before it writes .env: the hashes are still equal.
run_token_check "$work_dir/token-check-secret-line-feed" "$dispatch_value"$'\n' "$dispatch_value"
[[ ${check_lines[0]} == "${check_lines[1]}" ]] \
  || fail "the token-check block printed different hashes for a secret that only ends in a line feed: ${check_lines[*]}"
# The Pi has no token line, or the secret's latest version is empty: that side's hash is the hash of
# nothing, which the runbook says neither hash may be.
run_token_check "$work_dir/token-check-pi-empty" "$dispatch_value" ''
[[ ${check_lines[0]} == "$empty_sha256" && ${check_lines[1]} != "$empty_sha256" ]] \
  || fail "the token-check block did not print the hash of nothing for a Pi with no token: ${check_lines[*]}"
run_token_check "$work_dir/token-check-secret-empty" '' "$dispatch_value"
[[ ${check_lines[1]} == "$empty_sha256" && ${check_lines[0]} != "$empty_sha256" ]] \
  || fail "the token-check block did not print the hash of nothing for an empty secret: ${check_lines[*]}"

# --- running-settings: on a person's own device, in a checkout.

# ssh reaches the fake Pi: it runs the script on stdin with /opt/ghost-wispr at $TEST_PI_DIR and
# /proc at $TEST_PROC, and the Pi's systemctl first on PATH, which names $TEST_MAIN_PID as the
# recorder's main process.
mkdir -p "$work_dir/settings-bin" "$work_dir/settings-pi-bin"
cat >"$work_dir/settings-bin/ssh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf 'ssh %s\n' "$*" >>"$TEST_ARGV_LOG"
[[ $# == 2 && $1 == "ghost-wispr@$PI_HOST" && $2 == 'bash -s' ]] \
  || { printf 'fake ssh: unexpected call: ssh %s\n' "$*" >&2; exit 255; }
sed -e "s#/opt/ghost-wispr#$TEST_PI_DIR#g" -e "s#/proc/#$TEST_PROC/#g" | PATH="$TEST_PI_BIN:$PATH" bash -s
EOF
cat >"$work_dir/settings-pi-bin/systemctl" <<'EOF'
#!/usr/bin/env bash
[[ $* == '--user show -p MainPID --value ghost-wispr.service' ]] || { printf 'fake systemctl: unexpected call: systemctl %s\n' "$*" >&2; exit 2; }
printf '%s\n' "$TEST_MAIN_PID"
EOF
chmod +x "$work_dir/settings-bin/ssh" "$work_dir/settings-pi-bin/systemctl"
block running-settings >"$work_dir/running-settings.sh"
# run_settings CASE LOCAL ENVIRONMENT... runs the block as a person pastes it, with plain bash, in
# the checkout, on a Pi whose installed config is the template, whose local settings file holds
# LOCAL (none when empty), and whose recorder (main process 4242) runs with ENVIRONMENT, which
# always holds the Pi's Deepgram key. TEST_MAIN_PID_VALUE names another main process.
run_settings() {
  local case_dir=$1 local_settings=$2
  shift 2
  mkdir -p "$case_dir/opt" "$case_dir/proc/4242"
  : >"$case_dir/argv.log"
  cp -- "$repo_root/deploy/pi/files/ghost-wispr.yaml" "$case_dir/opt/ghost-wispr.yaml"
  [[ -z $local_settings ]] || printf '%s\n' "$local_settings" >"$case_dir/opt/ghost-wispr.local.yaml"
  printf '%s\0' "${deepgram_variable}=$deepgram_value" "$@" >"$case_dir/proc/4242/environ"
  settings_exit=0
  (
    cd "$repo_root"
    GHOST_WISPR_PI_ENV="$test_env" TEST_ARGV_LOG="$case_dir/argv.log" TEST_PI_DIR="$case_dir/opt" \
      TEST_PROC="$case_dir/proc" TEST_PI_BIN="$work_dir/settings-pi-bin" TEST_MAIN_PID="${TEST_MAIN_PID_VALUE:-4242}" \
      PATH="$work_dir/settings-bin:$PATH" bash "$work_dir/running-settings.sh"
  ) >"$case_dir/out" 2>&1 || settings_exit=$?
}
# check_settings CASE LINE...: the block passed and printed exactly LINE..., and not the key.
check_settings() {
  local case_dir=$1
  shift
  [[ $settings_exit == 0 ]] || fail "the running-settings block failed in $case_dir: $(grep -vF "$deepgram_value" "$case_dir/out")"
  ! grep -qF "$deepgram_value" "$case_dir/out" || fail "the running-settings block printed the recorder's Deepgram key"
  [[ $(<"$case_dir/out") == "$(printf '%s\n' "$@")" ]] \
    || fail "the running-settings block printed [$(<"$case_dir/out")] in $case_dir, not [$(printf '%s\n' "$@")]"
}
run_settings "$work_dir/settings-template" '' HOME=/home/ghost-wispr
check_settings "$work_dir/settings-template" 'mic_device: J75 (from ghost-wispr.yaml)' \
  'jabra_mute_button: true (from ghost-wispr.yaml)'
run_settings "$work_dir/settings-local" $'mic_device: Loopback\njabra_mute_button: false'
check_settings "$work_dir/settings-local" 'mic_device: Loopback (from ghost-wispr.local.yaml)' \
  'jabra_mute_button: false (from ghost-wispr.local.yaml)'
run_settings "$work_dir/settings-environment" $'mic_device: Loopback\njabra_mute_button: false' \
  GHOST_WISPR_MIC_DEVICE=plughw:CARD=Loopback,DEV=0 GHOST_WISPR_JABRA_MUTE_BUTTON=1
check_settings "$work_dir/settings-environment" \
  'mic_device: plughw:CARD=Loopback,DEV=0 (from GHOST_WISPR_MIC_DEVICE in the recorder'"'"'s environment)' \
  'jabra_mute_button: true (from GHOST_WISPR_JABRA_MUTE_BUTTON in the recorder'"'"'s environment)'
# An empty variable sets nothing, as the recorder reads it.
run_settings "$work_dir/settings-empty-variable" '' GHOST_WISPR_MIC_DEVICE= GHOST_WISPR_JABRA_MUTE_BUTTON=
check_settings "$work_dir/settings-empty-variable" 'mic_device: J75 (from ghost-wispr.yaml)' \
  'jabra_mute_button: true (from ghost-wispr.yaml)'
# The recorder runs no process: the block stops and says so.
TEST_MAIN_PID_VALUE=0 run_settings "$work_dir/settings-stopped" ''
[[ $settings_exit != 0 ]] || fail "the running-settings block passed with no recorder process: $(<"$work_dir/settings-stopped/out")"
grep -Fq 'ghost-wispr.service runs no process' "$work_dir/settings-stopped/out" \
  || fail "the running-settings block did not say the recorder runs no process: $(<"$work_dir/settings-stopped/out")"

# --- test-take: on the Pi, as ghost-wispr.

# curl answers as the recorder's API answers the take block, from the fake unit's state in
# $TEST_TAKE_STATE, and logs each call's step in its steps file: resume-test (POST
# /api/resume?test_session=true), resume-plain (POST /api/resume), status, start (POST
# /api/sessions/start), close (POST /api/close), read (GET /api/sessions/ID), audio (GET
# /api/sessions/ID/audio, its body to -o's file) and delete (DELETE /api/sessions/ID). Any other call
# is logged as unexpected and fails. A resume opens the capture; a close ends it and the session,
# whose recording is then saved. The session is a test session when the resume asked for a test
# span, unless TEST_TAKE_ORDINARY says that a person resumed the unit during the take. With
# TEST_TAKE_PICKUP, Deepgram heard words as the capture opened, so the session is open before the
# block asks to start one, and the start answers 409. With -f an error status fails the call (exit
# 22), as curl's does; without it the body is written and the call succeeds. sleep returns at once,
# so a wait loop of the block that never sees what it waits for ends in moments.
mkdir -p "$work_dir/take-bin"
cat >"$work_dir/take-bin/curl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
method=GET url='' out='' fail=false
while (($#)); do
  case $1 in
    -X) method=$2; shift ;;
    -o) out=$2; shift ;;
    --fail) fail=true ;;
    --*) ;;
    -*) [[ $1 != *f* ]] || fail=true ;;
    *) url=$1 ;;
  esac
  shift
done
state=$TEST_TAKE_STATE id=20261204100000 api=http://127.0.0.1:8080
step() { printf '%s\n' "$1" >>"$state/steps"; }
# answer CODE BODY answers with an HTTP status and a body, written to -o's file or to stdout.
answer() {
  if (($1 >= 400)) && $fail; then
    printf 'curl: (22) The requested URL returned error: %s\n' "$1" >&2
    exit 22
  fi
  if [[ -n $out ]]; then
    printf '%s' "$2" >"$out"
  elif [[ -n $2 ]]; then
    printf '%s\n' "$2"
  fi
  exit 0
}
open() { [[ -f $state/resumed && ! -f $state/closed ]]; }
case "$method $url" in
  "POST $api/api/resume?test_session=true" | "POST $api/api/resume")
    if [[ $url == *'?test_session=true' ]]; then
      step resume-test
      printf 'test\n' >"$state/resumed"
    else
      step resume-plain
      printf 'plain\n' >"$state/resumed"
    fi
    rm -f -- "$state/closed"
    [[ -z ${TEST_TAKE_PICKUP:-} ]] || printf '%s\n' "$id" >"$state/session"
    answer 204 '' ;;
  "GET $api/api/status")
    step status
    capturing=false active=''
    if open; then
      capturing=true
      [[ ! -f $state/session ]] || active=$(<"$state/session")
    fi
    answer 200 "$(jq -cn --argjson c "$capturing" --arg a "$active" '{paused: ($c | not), capturing: $c, active_session_id: $a}')" ;;
  "POST $api/api/sessions/start")
    step start
    open || answer 409 '{"error":"capture is paused; resume before starting a session"}'
    [[ ! -f $state/session ]] || answer 409 '{"error":"session already active"}'
    printf '%s\n' "$id" >"$state/session"
    answer 200 "{\"session_id\":\"$id\"}" ;;
  "POST $api/api/close")
    step close
    : >"$state/closed"
    answer 204 '' ;;
  "GET $api/api/sessions/$id")
    step read
    [[ -f $state/session && ! -f $state/deleted ]] || answer 404 '{"error":"session not found"}'
    is_test=false audio='' status=active
    if [[ $(<"$state/resumed") == test && -z ${TEST_TAKE_ORDINARY:-} ]]; then is_test=true; fi
    if [[ -f $state/closed ]]; then audio=data/audio/$id.wav status=ended; fi
    answer 200 "$(jq -cn --arg i "$id" --arg s "$status" --arg a "$audio" --argjson t "$is_test" \
      '{session: {id: $i, status: $s, audio_path: $a, test_session: $t}, segments: []}')" ;;
  "GET $api/api/sessions/$id/audio")
    step audio
    [[ -f $state/session && -f $state/closed && ! -f $state/deleted ]] || answer 404 '{"error":"audio not available"}'
    answer 200 "RIFF the take of session $id" ;;
  "DELETE $api/api/sessions/$id")
    step delete
    [[ -f $state/session && ! -f $state/deleted ]] || answer 404 '{"error":"session not found"}'
    ! open || answer 409 '{"error":"cannot delete active session"}'
    : >"$state/deleted"
    answer 204 '' ;;
  *)
    step "unexpected $method $url"
    printf 'curl: (7) the fake unit does not answer %s %s\n' "$method" "$url" >&2
    exit 7 ;;
esac
EOF
printf '#!/usr/bin/env bash\n' >"$work_dir/take-bin/sleep"
chmod +x "$work_dir/take-bin/"*
# The fake's own controls: in a paused unit a start answers 409, which fails a call with -f and not
# one without it, as curl does; the pickup case below rests on that difference.
mkdir -p "$work_dir/take-control/state"
TEST_TAKE_STATE="$work_dir/take-control/state" "$work_dir/take-bin/curl" -fsS -X POST \
  http://127.0.0.1:8080/api/sessions/start >/dev/null 2>&1 \
  && fail "the fake recorder's curl -f succeeded on a start that answers 409"
TEST_TAKE_STATE="$work_dir/take-control/state" "$work_dir/take-bin/curl" -sS -o /dev/null -X POST \
  http://127.0.0.1:8080/api/sessions/start \
  || fail "the fake recorder's curl without -f failed on a start that answers 409, as curl does not"
[[ $(paste -sd ' ' "$work_dir/take-control/state/steps") == 'start start' ]] \
  || fail "the fake recorder did not log its two control calls: $(<"$work_dir/take-control/state/steps")"

block test-take >"$work_dir/test-take.sh"
[[ -s $work_dir/test-take.sh ]] || fail "docs/pi-setup.md has no bash block after <!-- runbook_blocks_test.sh: test-take -->"
readonly take_id=20261204100000 take_done='resume-test status start status close read audio delete'
# run_take CASE [VARIABLE=VALUE...] runs the block as a person pastes it on the Pi, with plain bash,
# with HOME in CASE, Enter pressed once and VARIABLE=VALUE in its environment, against the fake
# recorder. It keeps the exit status in take_exit, the output in <case>/out and the recorder's state
# in <case>/state.
run_take() {
  local case_dir=$1
  shift
  mkdir -p "$case_dir/home" "$case_dir/state"
  : >"$case_dir/state/steps"
  take_exit=0
  (
    cd "$case_dir/home"
    env HOME="$case_dir/home" TEST_TAKE_STATE="$case_dir/state" PATH="$work_dir/take-bin:$PATH" "$@" \
      timeout 60 bash "$work_dir/test-take.sh" <<<''
  ) >"$case_dir/out" 2>&1 || take_exit=$?
}
# take_steps CASE prints the steps of the calls the block made in CASE, in order, a run of one step
# as one.
take_steps() { uniq "$1/state/steps" | paste -sd ' '; }

# The block starts the session, or picks up the one Deepgram opened as the capture opened (the start
# then answers 409): either way it resumes as a test span, closes the unit after the take, reads the
# session, fetches its recording to the take's file and deletes the session, in that order.
for case_name in start pickup; do
  case_dir="$work_dir/take-$case_name"
  if [[ $case_name == pickup ]]; then run_take "$case_dir" TEST_TAKE_PICKUP=1; else run_take "$case_dir"; fi
  [[ $take_exit == 0 ]] || fail "the test-take block failed ($case_name, exit $take_exit): $(<"$case_dir/out")"
  steps=$(take_steps "$case_dir")
  [[ $steps == "$take_done" ]] \
    || fail "the test-take block called the recorder as [$steps], not [$take_done] ($case_name)"
  take_file="$case_dir/home/takes/amy-1m.wav"
  [[ -f $take_file && $(<"$take_file") == "RIFF the take of session $take_id" ]] \
    || fail "the test-take block did not fetch the session's recording to \$HOME/takes/amy-1m.wav ($case_name)"
  [[ -f $case_dir/state/deleted ]] || fail "the test-take block did not delete the test session ($case_name)"
  grep -Fxq "Saved $take_file; test session $take_id is deleted." "$case_dir/out" \
    || fail "the test-take block did not say it saved the take and deleted the session ($case_name): $(<"$case_dir/out")"
done

# Control: someone resumed the unit during the take, so the session is an ordinary one, perhaps a
# meeting. The block closes the unit, then stops at the session read: it neither fetches the
# recording nor deletes the session.
case_dir="$work_dir/take-ordinary"
run_take "$case_dir" TEST_TAKE_ORDINARY=1
[[ $take_exit != 0 ]] || fail "the test-take block succeeded on an ordinary session: $(<"$case_dir/out")"
steps=$(take_steps "$case_dir")
[[ $steps == 'resume-test status start status close read' ]] \
  || fail "the test-take block called the recorder as [$steps] for an ordinary session, not [resume-test status start status close read]: it must stop at the session read"
[[ ! -e $case_dir/state/deleted ]] || fail "the test-take block deleted an ordinary session"
[[ ! -e $case_dir/home/takes/amy-1m.wav ]] || fail "the test-take block fetched an ordinary session's recording"

printf 'runbook blocks test passed: %d blocks, %d release files, %d provision.sh commands, 7 download cases, 6 route cases, 2 claim cases, 3 cases of each secret block, 5 token-check cases, 5 settings cases, the slice 1 driver, 3 test-take cases\n' \
  "${#blocks[@]}" "$(wc -l <<<"$release_files")" "$provision_commands"
