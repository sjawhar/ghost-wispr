#!/usr/bin/env bash
# Tests deploy/pi/build-deploy-tarball.sh, the one script that builds the Pi's deploy tarball, and
# the steps of .github/workflows/release.yml that build and publish it (dispatch://INFRA-5935/spec
# R5; the plan's contracts C2 and C6), the Pi's callfault build beside the binary
# (dispatch://INFRA-5904, T4.5), and the citemscontrol and cfollowcontrol builds that the run's
# artifact holds and no release publishes (dispatch://INFRA-3416, c-items and c-follow). Each
# expectation is written out here, not read from the script: the 15 files, the source and the mode of
# each, the fields of the manifest, and the four go builds.
#
# The tarball has one top directory, ghost-wispr-pi-deploy/, and each file is directly in it: the
# ten files that the nightly update installs, the five provisioning files, and manifest.json. Each
# script (*.sh) has mode 0755 and each other file 0644. manifest.json holds format 1, the commit, the
# SHA-256 of the binary and of each other file. It holds link_versions when the binary answers
# `link-versions` with exit 0 and a JSON array of positive integers, and no such key when the binary
# answers with exit 2 and the line `unknown subcommand "link-versions"`. Any other answer fails the
# build.
#
# The binary is a fake, go is a fake that records its arguments and writes a fake binary, and gh is a
# fake that records its arguments, so a pass does not show a published release.
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly build="$repo_root/deploy/pi/build-deploy-tarball.sh"
readonly workflow="$repo_root/.github/workflows/release.yml"
readonly commit=0123456789abcdef0123456789abcdef01234567
readonly unknown_answer=$'unknown subcommand "link-versions"\nusage: ghost-wispr <command>'
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

name=setup
fail() {
  printf 'release publish test (%s): %s\n' "$name" "$*" >&2
  exit 1
}

# The 15 files of the tarball: the name, the source in the repository, and the mode.
readonly expected_files=(
  # The ten files that the nightly update installs.
  'ghost-wispr.yaml deploy/pi/files/ghost-wispr.yaml 644'
  'pi.env deploy/pi/files/pi.env 644'
  'update.sh deploy/pi/update.sh 755'
  'pi-lib.sh deploy/pi/pi-lib.sh 755'
  'wait-for-network.sh wait-for-network.sh 755'
  'wait-for-time-sync.sh deploy/pi/files/wait-for-time-sync.sh 755'
  'ghost-wispr.service deploy/pi/files/ghost-wispr.service 644'
  '99-ghost-wispr.rules deploy/pi/files/99-ghost-wispr.rules 644'
  'logind-power-key.conf deploy/pi/files/logind-power-key.conf 644'
  'journald-ghost-wispr.conf deploy/pi/files/journald-ghost-wispr.conf 644'
  # The five provisioning files, which only provision.sh installs.
  'provision.sh deploy/pi/provision.sh 755'
  'ghost-wispr-update-launcher.sh deploy/pi/files/ghost-wispr-update-launcher.sh 755'
  'ghost-wispr-update.service deploy/pi/files/ghost-wispr-update.service 644'
  'ghost-wispr-update.timer deploy/pi/files/ghost-wispr-update.timer 644'
  'serve.conf deploy/pi/files/serve.conf 644'
)
# The seven assets of each release are the binary, deploy tarball, callfault
# binary, their SHA-256 sums, and the notices.
readonly expected_assets=(ghost-wispr-linux-arm64 ghost-wispr-linux-arm64.sha256 ghost-wispr-pi-deploy.tar.gz
  ghost-wispr-pi-deploy.tar.gz.sha256 ghost-wispr-callfault-linux-arm64 ghost-wispr-callfault-linux-arm64.sha256
  THIRD_PARTY_NOTICES.md)
# The run's artifact holds the seven assets and the two control builds, each with its SHA-256 sum:
# the test builds that deploy/pi/branch-run.sh --build citemscontrol and --build cfollowcontrol start
# on the Pi from a pull request's run. No release publishes them.
readonly expected_uploads=("${expected_assets[@]}" ghost-wispr-citemscontrol-linux-arm64
  ghost-wispr-citemscontrol-linux-arm64.sha256 ghost-wispr-cfollowcontrol-linux-arm64
  ghost-wispr-cfollowcontrol-linux-arm64.sha256)

declare -A source_of=() mode_of=()
names=()
for entry in "${expected_files[@]}"; do
  read -r file source mode <<<"$entry"
  names+=("$file")
  source_of[$file]=$source
  mode_of[$file]=$mode
done
((${#names[@]} == 15)) || fail "the test's own table holds ${#names[@]} files, not the 15 of R5"
for file in "${names[@]}"; do
  [[ -f $repo_root/${source_of[$file]} ]] || fail "the test's own table names ${source_of[$file]}, which the repository does not hold"
done
# sorted_lines LINE... prints each LINE in byte order, as jq's keys and comm sort.
sorted_lines() { printf '%s\n' "$@" | LC_ALL=C sort; }
expected_directory=$(sorted_lines "${names[@]}" manifest.json)
readonly expected_directory
expected_members=$(sorted_lines ghost-wispr-pi-deploy/ "${names[@]/#/ghost-wispr-pi-deploy/}" ghost-wispr-pi-deploy/manifest.json)
readonly expected_members

# fake_binary FILE STDOUT STDERR EXIT writes a release binary. Its `link-versions` prints STDOUT and
# STDERR, each when not empty, and exits EXIT. Each run appends its arguments to FILE.args, and any
# other subcommand exits 3: the build runs `link-versions` alone.
fake_binary() {
  {
    printf '#!/usr/bin/env bash\n'
    printf 'printf "%%s\\n" "$*" >>%q\n' "$1.args"
    printf '[[ $* == link-versions ]] || exit 3\n'
    if [[ -n $2 ]]; then
      printf 'printf "%%s\\n" %q\n' "$2"
    fi
    if [[ -n $3 ]]; then
      printf 'printf "%%s\\n" %q >&2\n' "$3"
    fi
    printf 'exit %d\n' "$4"
  } >"$1"
  chmod 0755 "$1"
}

# entries DIR prints each path under DIR, relative to DIR, in byte order.
entries() {
  local listing
  listing=$(find "$1" -mindepth 1 -printf '%P\n') || return 1
  [[ -z $listing ]] || LC_ALL=C sort <<<"$listing"
}

# differences WANT HAVE prints what the sorted list WANT lacks in HAVE and what HAVE adds.
differences() {
  printf 'lacks [%s], and holds [%s] besides' \
    "$(LC_ALL=C comm -23 <(printf '%s\n' "$1") <(printf '%s\n' "$2") | paste -sd ' ')" \
    "$(LC_ALL=C comm -13 <(printf '%s\n' "$1") <(printf '%s\n' "$2") | paste -sd ' ')"
}

name="the test's table is update.sh's SET_FILES and PROVISIONING_FILES"
# update.sh's two lists, from a shell that runs their declarations alone: update.sh itself is not
# sourced. The table's first ten files are the deploy set and its last five the provisioning files.
declarations=$(awk '
  /^readonly (SET_FILES|PROVISIONING_FILES)=\(/ { take = 1 }
  take { print }
  take && /\)/ { take = 0 }' "$repo_root/deploy/pi/update.sh")
update_lists=$(bash --noprofile --norc -euc "$declarations"'
  ((${#SET_FILES[@]} > 0 && ${#PROVISIONING_FILES[@]} > 0))
  printf "set %s\n" "${SET_FILES[@]}"
  printf "provisioning %s\n" "${PROVISIONING_FILES[@]}"' 2>&1) \
  || fail "cannot read SET_FILES and PROVISIONING_FILES from deploy/pi/update.sh: $update_lists"
update_lists=$(LC_ALL=C sort <<<"$update_lists")
table_lists=$(printf 'set %s\n' "${names[@]:0:10}" && printf 'provisioning %s\n' "${names[@]:10}")
table_lists=$(LC_ALL=C sort <<<"$table_lists")
[[ $update_lists == "$table_lists" ]] || fail "update.sh's lists $(differences "$table_lists" "$update_lists")"

# check_members TARBALL: the entries of TARBALL are ghost-wispr-pi-deploy/, the 15 files in it, and
# its manifest.json, and nothing else.
check_members() {
  local listing
  listing=$(tar -tzf "$1") || { printf 'cannot list %s\n' "$1" >&2; return 1; }
  listing=$(LC_ALL=C sort <<<"$listing")
  [[ $listing == "$expected_members" ]] && return 0
  printf 'the tarball %s\n' "$(differences "$expected_members" "$listing")" >&2
  return 1
}

# check_sum_asset DIR: DIR/ghost-wispr-pi-deploy.tar.gz.sha256 is the line that sha256sum prints for
# DIR/ghost-wispr-pi-deploy.tar.gz.
check_sum_asset() {
  local want have
  want=$(cd -- "$1" && sha256sum ghost-wispr-pi-deploy.tar.gz) || { printf 'cannot read %s/ghost-wispr-pi-deploy.tar.gz\n' "$1" >&2; return 1; }
  have=$(<"$1/ghost-wispr-pi-deploy.tar.gz.sha256") || { printf 'cannot read %s/ghost-wispr-pi-deploy.tar.gz.sha256\n' "$1" >&2; return 1; }
  [[ $have == "$want" ]] && return 0
  printf 'ghost-wispr-pi-deploy.tar.gz.sha256 holds [%s], not [%s]\n' "$have" "$want" >&2
  return 1
}

# check_set DIR: DIR holds the 15 files and manifest.json and nothing else. Each is a regular file
# with its mode, and each of the 15 has the bytes of its source.
check_set() {
  local dir=$1 listing file mode
  listing=$(entries "$dir") || { printf 'cannot list %s\n' "$dir" >&2; return 1; }
  if [[ $listing != "$expected_directory" ]]; then
    printf 'ghost-wispr-pi-deploy/ %s\n' "$(differences "$expected_directory" "$listing")" >&2
    return 1
  fi
  for file in "${names[@]}" manifest.json; do
    if [[ ! -f $dir/$file || -L $dir/$file ]]; then
      printf '%s is not a regular file\n' "$file" >&2
      return 1
    fi
    mode=$(stat -c %a -- "$dir/$file") || return 1
    if [[ $mode != "${mode_of[$file]:-644}" ]]; then
      printf '%s has mode %s, not %s\n' "$file" "$mode" "${mode_of[$file]:-644}" >&2
      return 1
    fi
  done
  for file in "${names[@]}"; do
    if ! cmp -s -- "$dir/$file" "$repo_root/${source_of[$file]}"; then
      printf '%s does not hold the bytes of %s\n' "$file" "${source_of[$file]}" >&2
      return 1
    fi
  done
}

# check_manifest DIR COMMIT BINARY: DIR/manifest.json is format 1 of COMMIT, names the SHA-256 of
# BINARY, and names each of the 15 files with the SHA-256 of its copy in DIR, and no other file. Its
# keys are those and link_versions, which each case checks itself.
check_manifest() {
  local dir=$1 manifest=$1/manifest.json binary_sum keys file want have
  binary_sum=$(sha256sum -- "$3") || { printf 'cannot read %s\n' "$3" >&2; return 1; }
  binary_sum=${binary_sum%% *}
  keys=$(jq -r 'keys - ["link_versions"] | join(" ")' "$manifest") || { printf 'manifest.json is no JSON object\n' >&2; return 1; }
  if [[ $keys != 'binary_sha256 commit files format' ]]; then
    printf 'manifest.json has the keys [%s] besides link_versions, not [binary_sha256 commit files format]\n' "$keys" >&2
    return 1
  fi
  if ! jq -e '.format == 1' "$manifest" >/dev/null; then
    printf 'manifest.json has format %s, not 1\n' "$(jq -c .format "$manifest")" >&2
    return 1
  fi
  have=$(jq -r .commit "$manifest") || return 1
  if [[ $have != "$2" ]]; then
    printf 'manifest.json has commit %s, not %s\n' "$have" "$2" >&2
    return 1
  fi
  have=$(jq -r .binary_sha256 "$manifest") || return 1
  if [[ $have != "$binary_sum" ]]; then
    printf 'manifest.json has binary_sha256 %s, but the binary has SHA-256 %s\n' "$have" "$binary_sum" >&2
    return 1
  fi
  have=$(jq -r '.files | keys[]' "$manifest") || { printf 'manifest.json has no files object\n' >&2; return 1; }
  if [[ $have != "$(sorted_lines "${names[@]}")" ]]; then
    printf 'the files of manifest.json %s\n' "$(differences "$(sorted_lines "${names[@]}")" "$have")" >&2
    return 1
  fi
  for file in "${names[@]}"; do
    want=$(sha256sum -- "$dir/$file") || return 1
    want=${want%% *}
    have=$(jq -r --arg name "$file" '.files[$name]' "$manifest") || return 1
    if [[ $have != "$want" ]]; then
      printf 'manifest.json gives %s the SHA-256 %s, but the file has %s\n' "$file" "$have" "$want" >&2
      return 1
    fi
  done
}

# unpack TARBALL DIR extracts TARBALL into the new directory DIR with the modes it holds, and prints
# DIR/ghost-wispr-pi-deploy.
unpack() {
  mkdir -- "$2"
  tar -xpzf "$1" -C "$2" || fail "cannot unpack $1"
  printf '%s/ghost-wispr-pi-deploy\n' "$2"
}

# build_into NAME STDOUT STDERR EXIT runs the build on a fake binary NAME that answers so, into the
# new directory $work/NAME.out. It fails the case when the build fails.
build_into() {
  fake_binary "$work/$1" "$2" "$3" "$4"
  mkdir -- "$work/$1.out"
  bash "$build" "$commit" "$work/$1" "$work/$1.out" || fail "the build exited $?"
}

# --- The tarball.

name='the tarball holds the deploy set'
build_into versions '[1,2]' '' 0
listing=$(entries "$work/versions.out")
[[ $listing == $'ghost-wispr-pi-deploy.tar.gz\nghost-wispr-pi-deploy.tar.gz.sha256' ]] \
  || fail "the build wrote [${listing//$'\n'/ }], not the tarball and its .sha256"
check_sum_asset "$work/versions.out" || fail 'the .sha256 does not name the tarball'
check_members "$work/versions.out/ghost-wispr-pi-deploy.tar.gz" || fail 'the tarball does not hold the deploy set'
set_dir=$(unpack "$work/versions.out/ghost-wispr-pi-deploy.tar.gz" "$work/versions.unpacked")
check_set "$set_dir" || fail 'the files of the tarball are not the deploy set'
check_manifest "$set_dir" "$commit" "$work/versions" || fail 'the manifest does not match the tarball'
[[ $(<"$work/versions.args") == link-versions ]] \
  || fail "the build ran the binary as [$(paste -sd '|' "$work/versions.args")], not once as 'link-versions'"

name='link-versions: a JSON array of positive integers gives link_versions'
jq -e '.link_versions == [1, 2]' "$set_dir/manifest.json" >/dev/null \
  || fail "the binary answered [1,2], and link_versions is $(jq -c '.link_versions' "$set_dir/manifest.json")"

# The checks themselves, against the fault each must see.
name='control: a file edited after the manifest'
cp -pR -- "$set_dir" "$work/edited"
printf '# edited after the manifest\n' >>"$work/edited/ghost-wispr.yaml"
if check_manifest "$work/edited" "$commit" "$work/versions" 2>"$work/why"; then
  fail 'the manifest check passed a ghost-wispr.yaml edited after the manifest'
fi
grep -q 'ghost-wispr.yaml' "$work/why" || fail "the manifest check failed, but not for ghost-wispr.yaml: $(<"$work/why")"

name='control: the manifest of another binary'
fake_binary "$work/other" '[1,2]' '' 0
printf '# another build\n' >>"$work/other"
if check_manifest "$set_dir" "$commit" "$work/other" 2>"$work/why"; then
  fail 'the manifest check passed a binary that is not the one the manifest names'
fi
grep -q 'binary_sha256' "$work/why" || fail "the manifest check failed, but not for binary_sha256: $(<"$work/why")"

name='control: a tarball with the local settings file'
mkdir -- "$work/extra"
cp -pR -- "$set_dir" "$work/extra/"
printf 'silence_timeout: 45s\n' >"$work/extra/ghost-wispr-pi-deploy/ghost-wispr.local.yaml"
tar -C "$work/extra" -czf "$work/extra.tar.gz" ghost-wispr-pi-deploy
if check_members "$work/extra.tar.gz" 2>"$work/why"; then
  fail 'the member check passed a tarball that holds ghost-wispr.local.yaml'
fi
grep -q 'ghost-wispr.local.yaml' "$work/why" || fail "the member check failed, but not for ghost-wispr.local.yaml: $(<"$work/why")"

name='control: a tarball without serve.conf'
mkdir -- "$work/missing"
cp -pR -- "$set_dir" "$work/missing/"
rm -- "$work/missing/ghost-wispr-pi-deploy/serve.conf"
tar -C "$work/missing" -czf "$work/missing.tar.gz" ghost-wispr-pi-deploy
if check_members "$work/missing.tar.gz" 2>"$work/why"; then
  fail 'the member check passed a tarball without serve.conf'
fi
grep -q 'serve.conf' "$work/why" || fail "the member check failed, but not for serve.conf: $(<"$work/why")"

name='link-versions: the unknown-subcommand answer gives no key'
build_into unknown '' "$unknown_answer" 2
check_sum_asset "$work/unknown.out" || fail 'the .sha256 does not name the tarball'
check_members "$work/unknown.out/ghost-wispr-pi-deploy.tar.gz" || fail 'the tarball does not hold the deploy set'
unknown_dir=$(unpack "$work/unknown.out/ghost-wispr-pi-deploy.tar.gz" "$work/unknown.unpacked")
check_set "$unknown_dir" || fail 'the files of the tarball are not the deploy set'
check_manifest "$unknown_dir" "$commit" "$work/unknown" || fail 'the manifest does not match the tarball'
jq -e 'has("link_versions") | not' "$unknown_dir/manifest.json" >/dev/null \
  || fail "the binary does not know link-versions, and link_versions is $(jq -c '.link_versions' "$unknown_dir/manifest.json")"

# expect_answer_fails CASE STDOUT STDERR EXIT: a binary whose link-versions answers so fails the build,
# which names link-versions and writes nothing.
expect_answer_fails() {
  name="link-versions: $1 fails the build"
  local bin=$work/fails-$((${#failed_cases[@]} + 1))
  failed_cases+=("$1")
  fake_binary "$bin" "$2" "$3" "$4"
  mkdir -- "$bin.out"
  if bash "$build" "$commit" "$bin" "$bin.out" >"$bin.log" 2>&1; then
    fail "the build exited 0: $(<"$bin.log")"
  fi
  [[ -s $bin.args ]] || fail "the build failed before it ran the binary: $(<"$bin.log")"
  grep -q 'link-versions' "$bin.log" || fail "the build failed, but its message does not name link-versions: $(<"$bin.log")"
  [[ -z $(entries "$bin.out") ]] || fail "the failed build wrote [$(entries "$bin.out" | paste -sd ' ')]"
}
failed_cases=()
expect_answer_fails 'another error line on exit 2' '' $'flag provided but not defined: -json\nusage: ghost-wispr link-versions' 2
expect_answer_fails 'the unknown-subcommand words inside another line on exit 2' '' \
  'ghost-wispr: unknown subcommand "link-versions" in the config' 2
expect_answer_fails 'the unknown-subcommand answer with exit 1' '' "$unknown_answer" 1
expect_answer_fails 'exit 1' '[1,2]' 'link-versions: cannot read the link versions' 1
expect_answer_fails 'the array [0]' '[0]' '' 0
expect_answer_fails 'the array [1.5]' '[1.5]' '' 0
expect_answer_fails 'an array of a string' '["1"]' '' 0
expect_answer_fails 'an empty array' '[]' '' 0
expect_answer_fails 'an object' '{"link_versions": [1]}' '' 0
expect_answer_fails 'two arrays' $'[1]\n[2]' '' 0
expect_answer_fails 'text that is no JSON' '1,2' '' 0
expect_answer_fails 'nothing on exit 0' '' '' 0

for bad_commit in '' 0123456 0123456789ABCDEF0123456789ABCDEF01234567 "${commit}0"; do
  name="the commit '$bad_commit', which is not 40 lowercase hex digits, fails the build"
  mkdir -- "$work/bad-commit.out"
  if bash "$build" "$bad_commit" "$work/versions" "$work/bad-commit.out" >"$work/bad-commit.log" 2>&1; then
    fail "the build exited 0: $(<"$work/bad-commit.log")"
  fi
  [[ -z $(entries "$work/bad-commit.out") ]] || fail "the failed build wrote [$(entries "$work/bad-commit.out" | paste -sd ' ')]"
  rm -rf -- "$work/bad-commit.out"
done

name='a local settings file beside the sources stays out of the tarball'
mkdir -p -- "$work/copy/deploy"
cp -pR -- "$repo_root/deploy/pi" "$work/copy/deploy/pi"
cp -p -- "$repo_root/wait-for-network.sh" "$work/copy/"
for dir in "$work/copy" "$work/copy/deploy/pi" "$work/copy/deploy/pi/files"; do
  printf 'silence_timeout: 45s\n' >"$dir/ghost-wispr.local.yaml"
done
mkdir -- "$work/copy.out"
bash "$work/copy/deploy/pi/build-deploy-tarball.sh" "$commit" "$work/versions" "$work/copy.out" \
  || fail "the build of the copy exited $?"
check_members "$work/copy.out/ghost-wispr-pi-deploy.tar.gz" || fail 'the tarball of the copy does not hold the deploy set'

# --- The stage, the directory the tarball holds, for the tests that run provision.sh from it.

name='--stage writes the directory that the tarball holds'
bash "$build" --stage "$commit" "$work/versions" "$work/stage" || fail "the build exited $?"
check_set "$work/stage" || fail 'the stage is not the deploy set'
check_manifest "$work/stage" "$commit" "$work/versions" || fail 'the manifest does not match the stage'
diff -r -- "$set_dir" "$work/stage" >"$work/why" 2>&1 || fail "the stage differs from the tarball's directory: $(<"$work/why")"

name='--stage writes into an empty directory'
mkdir -- "$work/empty-stage"
bash "$build" --stage "$commit" "$work/versions" "$work/empty-stage" || fail "the build exited $?"
diff -r -- "$set_dir" "$work/empty-stage" >"$work/why" 2>&1 || fail "the stage differs from the tarball's directory: $(<"$work/why")"

name='--stage refuses a directory that holds a file'
mkdir -- "$work/used-stage"
printf 'keep\n' >"$work/used-stage/keep.txt"
if bash "$build" --stage "$commit" "$work/versions" "$work/used-stage" >"$work/why" 2>&1; then
  fail "the build exited 0: $(<"$work/why")"
fi
[[ $(entries "$work/used-stage") == keep.txt ]] || fail "the refused stage holds [$(entries "$work/used-stage" | paste -sd ' ')], not keep.txt alone"

# --- The workflow.

# workflow_block MARKER prints the lines of release.yml between "# MARKER:start" and "# MARKER:end",
# with the step's indentation removed: the command that the step runs.
workflow_block() {
  awk -v start="# $1:start" -v end="# $1:end" '
    index($0, start) { capture = 1; found = 1; next }
    capture && index($0, end) { ended = 1; exit }
    capture { sub(/^          /, ""); print }
    END { exit !(found && ended) }' "$workflow"
}

# job_block NAME prints the lines of the job NAME of release.yml, after its "  NAME:" line.
job_block() {
  awk -v job="  $1:" '
    $0 == job { inside = 1; found = 1; next }
    /^  [A-Za-z0-9_-]+:$/ { inside = 0 }
    inside { print }
    END { exit !found }' "$workflow"
}

name='the release job runs the build on the arm64 runner'
workflow_block deploy-tarball-command >"$work/build-step.sh" \
  || fail "release.yml has no command between '# deploy-tarball-command:start' and '# deploy-tarball-command:end'"
release_job=$(job_block release) || fail 'release.yml has no release job'
[[ $release_job == *'# deploy-tarball-command:start'* ]] || fail 'the build command is not a step of the release job'
grep -qx '    runs-on: ubuntu-24.04-arm' <<<"$release_job" || fail 'the release job does not run on ubuntu-24.04-arm'

# step_holding TEXT [JOB] prints the step of JOB, the release job by default, that holds TEXT, from
# its "- " line.
step_holding() {
  awk -v text="$1" '
    /^      - / { if (found) exit; step = "" }
    { step = step $0 "\n" }
    index($0, text) { found = 1 }
    END { if (found) printf "%s", step; exit !found }' <<<"${2:-$release_job}"
}
# line_of TEXT prints the number of the first line of the release job that holds TEXT.
line_of() { grep -nF -m1 -- "$1" <<<"$release_job" | cut -d: -f1; }
# with_value STEP KEY prints the value of KEY in the with: block of STEP, and fails when it sets none.
with_value() {
  awk -v key="$2:" '
    /^ *with:$/ { match($0, /^ */); indent = RLENGTH; inside = 1; next }
    inside { match($0, /^ */); if (RLENGTH <= indent) inside = 0 }
    inside && $1 == key { sub(/^ *[^ ]+ */, ""); print; found = 1 }
    END { exit !found }' <<<"$1"
}

name="the release job builds the tarball after the binary's self-test and uploads it after"
selftest_line=$(line_of 'kws-selftest') || fail 'the release job runs no kws-selftest'
build_line=$(line_of '# deploy-tarball-command:start') || fail 'the release job has no build command'
upload_line=$(line_of 'uses: actions/upload-artifact@') || fail 'the release job has no upload step'
((selftest_line < build_line && build_line < upload_line)) \
  || fail "the self-test is at line $selftest_line, the build at $build_line and the upload at $upload_line of the job"

name="the release job's build step names the commit that the binary is built from"
binary_step=$(step_holding 'go build') || fail 'the release job has no step that runs go build'
tarball_step=$(step_holding '# deploy-tarball-command:start') || fail 'the release job has no build command'
binary_commit=$(grep -x ' *BUILD_SHA: .*' <<<"$binary_step") || fail "the binary's step sets no BUILD_SHA"
tarball_commit=$(grep -x ' *BUILD_SHA: .*' <<<"$tarball_step") || fail 'the build step sets no BUILD_SHA'
[[ $tarball_commit == "$binary_commit" ]] \
  || fail "the build step sets [${tarball_commit#"${tarball_commit%%[! ]*}"}], not the binary's [${binary_commit#"${binary_commit%%[! ]*}"}]"

name="the release job builds the binary, the callfault binary and the two control binaries of the release's commit"
# A checkout before the binaries' build: the repository. The fake go writes a fake binary that
# answers link-versions with [1,2], with a last line that names the build's tags, so the four
# binaries differ.
checkout=$work/checkout
mkdir -- "$checkout" "$work/go-bin"
ln -s -- "$repo_root/deploy" "$checkout/deploy"
ln -s -- "$repo_root/wait-for-network.sh" "$checkout/wait-for-network.sh"
cp -p -- "$repo_root/THIRD_PARTY_NOTICES.md" "$checkout/"
fake_binary "$work/built-binary" '[1,2]' '' 0
cat >"$work/go-bin/go" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$FAKE_GO_LOG"
out='' tags=''
while (($# > 0)); do
  case $1 in
    -o) out=$2; shift 2 ;;
    -tags) tags=$2; shift 2 ;;
    *) shift ;;
  esac
done
[[ -n $out ]] || { echo 'fake go: no -o' >&2; exit 1; }
{ cat -- "$FAKE_GO_BINARY"; printf '# tags: %s\n' "$tags"; } >"$out"
chmod 0755 "$out"
EOF
chmod 0755 "$work/go-bin/go"
workflow_block arm64-build-command >"$work/binaries-step.sh" \
  || fail "release.yml has no command between '# arm64-build-command:start' and '# arm64-build-command:end'"
[[ $binary_step == *'# arm64-build-command:start'* ]] || fail "the binaries' build command is not the step that runs go build"
(cd -- "$checkout" && BUILD_SHA=$commit FAKE_GO_LOG=$work/go.log FAKE_GO_BINARY=$work/built-binary PATH="$work/go-bin:$PATH" \
  bash --noprofile --norc -eo pipefail "$work/binaries-step.sh") || fail "the step exited $?"
mapfile -t go_runs <"$work/go.log"
((${#go_runs[@]} == 4)) || fail "the step ran go ${#go_runs[@]} times, not four times: $(paste -sd '|' "$work/go.log")"
# build_of OUTPUT TAGS: the step ran one go build of ./cmd/ghost-wispr with TAGS, of the release's
# commit, into OUTPUT, and OUTPUT.sha256 is the line sha256sum prints for OUTPUT.
build_of() {
  local run matches=0
  for run in "${go_runs[@]}"; do
    [[ " $run " == *" -o $1 "* ]] || continue
    matches=$((matches + 1))
    [[ $run == 'build -tags '"$2"' '* && $run == *' ./cmd/ghost-wispr' ]] \
      || fail "the step built $1 as [go $run], not go build -tags $2 of ./cmd/ghost-wispr"
    [[ $run == *"-X main.Commit=$commit "* ]] || fail "the step built $1 as [go $run], not of commit $commit"
  done
  ((matches == 1)) || fail "the step built $1 $matches times"
  [[ $(tail -n 1 "$checkout/$1") == "# tags: $2" ]] || fail "$1 is not the binary go built with -tags $2"
  [[ $(<"$checkout/$1.sha256") == "$(cd -- "$checkout" && sha256sum "$1")" ]] \
    || fail "$1.sha256 holds [$(<"$checkout/$1.sha256")], not the line sha256sum prints for $1"
}
build_of ghost-wispr-linux-arm64 kws
build_of ghost-wispr-callfault-linux-arm64 kws,callfault
build_of ghost-wispr-citemscontrol-linux-arm64 kws,citemscontrol
build_of ghost-wispr-cfollowcontrol-linux-arm64 kws,cfollowcontrol

name="the release job runs the callfault binary once on arm64 before it uploads it"
workflow_block callfault-self-test-command >"$work/callfault-check.sh" \
  || fail "release.yml has no command between '# callfault-self-test-command:start' and '# callfault-self-test-command:end'"
check_line=$(line_of '# callfault-self-test-command:start') || fail 'the callfault check is not a step of the release job'
binaries_line=$(line_of '# arm64-build-command:start')
upload_line=$(line_of 'uses: actions/upload-artifact@')
((binaries_line < check_line && check_line < upload_line)) \
  || fail "the binaries' build is at line $binaries_line, the callfault check at $check_line and the upload at $upload_line of the job"
# fake_callfault DIR MODE writes DIR/ghost-wispr-callfault-linux-arm64, which records each run's
# arguments in DIR/args. As the callfault build (MODE good) it takes skew_no_drift, refuses any
# other fault with exit 2, and prints its link versions; MODE any takes every fault, MODE broken
# fails every run, as a binary that cannot start on arm64 does.
fake_callfault() {
  mkdir -p -- "$1"
  cat >"$1/ghost-wispr-callfault-linux-arm64" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >>"$1/args"
[[ $2 != broken ]] || exit 126
if [[ \${1:-} == --fault && \${2:-} != skew_no_drift && $2 == good ]]; then exit 2; fi
[[ \$* != link-versions ]] || echo '[1]'
exit 0
EOF
  chmod 0755 "$1/ghost-wispr-callfault-linux-arm64"
}
fake_callfault "$work/check-good" good
(cd -- "$work/check-good" && bash --noprofile --norc -e "$work/callfault-check.sh") >"$work/why" 2>&1 \
  || fail "the check failed the callfault build: $(<"$work/why")"
[[ $(paste -sd '|' "$work/check-good/args") == '--fault skew_no_drift help|--fault no_such_fault help|link-versions' ]] \
  || fail "the check ran the binary as [$(paste -sd '|' "$work/check-good/args")]"
for mode in any broken; do
  fake_callfault "$work/check-$mode" "$mode"
  if (cd -- "$work/check-$mode" && bash --noprofile --norc -e "$work/callfault-check.sh") >"$work/why" 2>&1; then
    fail "control: the check passed a callfault binary that is $mode"
  fi
done

name="the release job's step builds the tarball of the release's commit and binary"
# The checkout after the binaries' build and the self-test.
(cd -- "$checkout" && BUILD_SHA=$commit bash --noprofile --norc -eo pipefail "$work/build-step.sh") \
  || fail "the step exited $?"
check_sum_asset "$checkout" || fail "the step's .sha256 does not name its tarball"
check_members "$checkout/ghost-wispr-pi-deploy.tar.gz" || fail "the step's tarball does not hold the deploy set"
step_dir=$(unpack "$checkout/ghost-wispr-pi-deploy.tar.gz" "$work/step.unpacked")
check_set "$step_dir" || fail "the files of the step's tarball are not the deploy set"
check_manifest "$step_dir" "$commit" "$checkout/ghost-wispr-linux-arm64" || fail "the step's manifest does not match"


name="the publish job needs the release job and downloads its artifact"
publish_job=$(job_block publish) || fail 'release.yml has no publish job'
needs=$(grep -x '    needs: .*' <<<"$publish_job") || fail 'the publish job has no needs: line'
# One job (needs: release) or a flow list (needs: [lint, release]).
needs=${needs#*needs: } && needs=${needs#'['} && needs=${needs%']'}
[[ ",${needs// /}," == *,release,* ]] || fail "the publish job needs [$needs], not the release job"
uploads=$(grep -cF 'uses: actions/upload-artifact@' <<<"$release_job") || uploads=0
downloads=$(grep -cF 'uses: actions/download-artifact@' <<<"$publish_job") || downloads=0
((uploads == 1 && downloads == 1)) \
  || fail "the release job has $uploads upload-artifact steps and the publish job $downloads download-artifact steps, not one each"
upload_step=$(step_holding 'uses: actions/upload-artifact@')
download_step=$(step_holding 'uses: actions/download-artifact@' "$publish_job")
upload_name=$(with_value "$upload_step" name) || fail 'the upload step names no artifact'
download_name=$(with_value "$download_step" name) \
  || fail 'the download step names no artifact, so it would put each artifact in a directory of its own'
[[ $download_name == "$upload_name" ]] \
  || fail "the publish job downloads the artifact $download_name, but the release job uploads $upload_name"
if download_path=$(with_value "$download_step" path); then
  fail "the download step sets path: $download_path, but the publish command reads the assets from the job's working directory"
fi
if grep -q 'working-directory:' <<<"$publish_job"; then
  fail "the publish job sets a working-directory, but the download step puts the assets in the job's working directory"
fi

name='the release job uploads the seven assets and the two control builds to the publish job'
upload_paths=$(awk '
  /^ *path: [|]$/ { paths = 1; match($0, /^ */); indent = RLENGTH; next }
  paths { match($0, /^ */); if (RLENGTH <= indent) exit; sub(/^ +/, ""); print }' <<<"$upload_step")
[[ $(sorted_lines "$upload_paths") == "$(sorted_lines "${expected_uploads[@]}")" ]] \
  || fail "the upload step $(differences "$(sorted_lines "${expected_uploads[@]}")" "$(sorted_lines "$upload_paths")")"
# This copy stands in for the handoff between the two jobs, which the test cannot run: the release
# job's upload-artifact step and the publish job's download-artifact step. The checks above are what
# makes the copy faithful: the publish job needs the release job, downloads the artifact of the
# upload's name with no path, and runs the publish command in the directory the download fills.
publish=$work/publish
mkdir -- "$publish"
while IFS= read -r path; do
  [[ -f $checkout/$path ]] || fail "the upload step names $path, which the release job did not write"
  cp -p -- "$checkout/$path" "$publish/"
done <<<"$upload_paths"

name='the publish job releases the seven assets'
mkdir -- "$work/bin"
cat >"$work/bin/gh" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$@" >"$FAKE_GH_ARGS"
EOF
chmod 0755 "$work/bin/gh"
workflow_block release-publish-command >"$work/publish.sh" \
  || fail "release.yml has no command between '# release-publish-command:start' and '# release-publish-command:end'"
# The publish command creates the release with the tag that the release job names, which
# deploy/bridge/release_images_test.sh tests.
readonly release_tag=v2026.11.26-0123456
# publish_with SCRIPT runs the publish command SCRIPT in the directory the download fills, against
# the fake gh, and sets gh_args, its arguments, and published, the assets it releases.
publish_with() {
  (
    cd -- "$publish"
    GH_REPO=sjawhar/ghost-wispr GH_TOKEN=test BUILD_SHA=$commit TAG=$release_tag FAKE_GH_ARGS=$work/gh.args \
      PATH="$work/bin:$PATH" bash --noprofile --norc -eo pipefail "$1"
  ) || fail "the publish command exited $?"
  mapfile -t gh_args <"$work/gh.args"
  published=()
  for ((i = 3; i < ${#gh_args[@]}; i++)); do
    [[ ${gh_args[i]} != -* ]] || break
    published+=("${gh_args[i]}")
  done
}
# released_otherwise prints how the assets the publish command releases differ from the seven, and
# nothing when they are the seven.
released_otherwise() {
  [[ $(sorted_lines "${published[@]}") == "$(sorted_lines "${expected_assets[@]}")" ]] \
    || differences "$(sorted_lines "${expected_assets[@]}")" "$(sorted_lines "${published[@]}")"
}
publish_with "$work/publish.sh"
[[ ${gh_args[0]:-} == release && ${gh_args[1]:-} == create ]] || fail "the publish command ran gh ${gh_args[*]}, not gh release create"
[[ ${gh_args[2]:-} == "$release_tag" ]] || fail "the publish command names the release [${gh_args[2]:-}], not its TAG $release_tag"
otherwise=$(released_otherwise)
[[ -z $otherwise ]] || fail "the release's assets $otherwise"
for asset in "${published[@]}"; do
  [[ -f $publish/$asset ]] || fail "the release names $asset, which the publish job does not have"
done
[[ " ${gh_args[*]} " == *" --target $commit "* ]] || fail "the release does not target $commit: gh ${gh_args[*]}"

# Each control build added to the publish command must fail the assets check: neither may reach a
# release.
for control in citemscontrol cfollowcontrol; do
  name="control: a publish command that also releases the $control build fails the assets check"
  awk -v asset="ghost-wispr-$control-linux-arm64" \
    '{ print } /^ *THIRD_PARTY_NOTICES\.md \\$/ { match($0, /^ */); printf "%*s%s \\\n", RLENGTH, "", asset }' \
    "$work/publish.sh" >"$work/publish-control.sh"
  grep -q "ghost-wispr-$control-linux-arm64" "$work/publish-control.sh" \
    || fail "the control could not add the $control build to the publish command"
  publish_with "$work/publish-control.sh"
  otherwise=$(released_otherwise)
  [[ $otherwise == *"ghost-wispr-$control-linux-arm64"* ]] \
    || fail "the assets check did not name the $control build the release would publish: [$otherwise]"
done

name="the published tarball's manifest names the published binary"
check_sum_asset "$publish" || fail "the published .sha256 does not name the published tarball"
published_dir=$(unpack "$publish/ghost-wispr-pi-deploy.tar.gz" "$work/published.unpacked")
check_manifest "$published_dir" "$commit" "$publish/ghost-wispr-linux-arm64" || fail "the published manifest does not match"

name="the published callfault binary is the callfault build, and its .sha256 names it"
(cd -- "$publish" && sha256sum --check --quiet ghost-wispr-callfault-linux-arm64.sha256) >"$work/why" 2>&1 \
  || fail "the published .sha256 does not name the published callfault binary: $(<"$work/why")"
[[ $(tail -n 1 "$publish/ghost-wispr-callfault-linux-arm64") == '# tags: kws,callfault' ]] \
  || fail 'the published ghost-wispr-callfault-linux-arm64 is not the build with -tags kws,callfault'

name="the artifact's citemscontrol binary is the build with -tags kws,citemscontrol, and its .sha256 names it"
(cd -- "$publish" && sha256sum --check --quiet ghost-wispr-citemscontrol-linux-arm64.sha256) >"$work/why" 2>&1 \
  || fail "the artifact's .sha256 does not name its citemscontrol binary: $(<"$work/why")"
[[ $(tail -n 1 "$publish/ghost-wispr-citemscontrol-linux-arm64") == '# tags: kws,citemscontrol' ]] \
  || fail "the artifact's ghost-wispr-citemscontrol-linux-arm64 is not the build with -tags kws,citemscontrol"

name="the artifact's cfollowcontrol binary is the build with -tags kws,cfollowcontrol, and its .sha256 names it"
(cd -- "$publish" && sha256sum --check --quiet ghost-wispr-cfollowcontrol-linux-arm64.sha256) >"$work/why" 2>&1 \
  || fail "the artifact's .sha256 does not name its cfollowcontrol binary: $(<"$work/why")"
[[ $(tail -n 1 "$publish/ghost-wispr-cfollowcontrol-linux-arm64") == '# tags: kws,cfollowcontrol' ]] \
  || fail "the artifact's ghost-wispr-cfollowcontrol-linux-arm64 is not the build with -tags kws,cfollowcontrol"

printf 'release publish test passed: the deploy set, %d failing link-versions answers, the stage, and the workflow\n' \
  "${#failed_cases[@]}"
