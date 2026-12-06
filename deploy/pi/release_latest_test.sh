#!/usr/bin/env bash
# Tests which release the Release workflow (.github/workflows/release.yml) marks Latest: the release
# that the Pi's nightly update installs, since deploy/pi/update.sh reads releases/latest
# (dispatch://INFRA-7013). A Release run of main starts when CI of its commit ends, and CI runs end
# in any order. On 2026-12-01 CI of a8a1f87c ended after CI of its child 03f7fc32, so
# v2026.12.01-a8a1f87 was published last and, because gh release create makes each new release
# Latest, it replaced the newer v2026.12.01-03f7fc3 as Latest.
#
# The publish job creates each release with --latest=false. Then the latest job, one run at a time,
# runs deploy/pi/release-latest.sh. The script finds the newest release on main's first-parent
# history. It marks that release Latest only when its commit is main's tip or a descendant of the
# commit of the current Latest, or when no release is Latest. It fails, and leaves Latest, when the
# list of releases does not hold the release of its own run, when it cannot read Latest, when no
# release is on main, and when GitHub does not name the release Latest after it marks it.
#
# git is real: a bare repository stands for GitHub's, with main C1, C2, C3, C4 and the branch side
# (X, a child of C1). The latest job's checkout is a clone of it from when main was at C3, so the
# script must fetch main to see C4. gh is a fake that keeps the releases and Latest in files, and
# answers as GitHub does in these cases: gh release create makes the new release Latest unless it
# gets --latest=false; the list of releases comes one release to a page, highest tag first; and
# releases/latest answers 404 when no release is Latest. So a pass shows the workflow's commands
# against this model of GitHub, not against GitHub. Each check also runs against a copy with the
# fault it must see, and must fail there.
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly workflow="$repo_root/.github/workflows/release.yml"
readonly script="$repo_root/deploy/pi/release-latest.sh"
readonly gh_repo=sjawhar/ghost-wispr
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

name=setup
fail() {
  printf 'release latest test (%s): %s\n' "$name" "$*" >&2
  exit 1
}
# why REASON prints the reason a check fails, and fails.
why() {
  printf '%s\n' "$*" >&2
  return 1
}

# --- The repositories. Git reads none of this machine's settings, here and in the script.

export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@test.invalid GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@test.invalid
export GIT_AUTHOR_DATE=2026-12-01T00:00:00Z GIT_COMMITTER_DATE=2026-12-01T00:00:00Z
readonly origin=$work/origin.git seed=$work/seed checkout=$work/checkout
git init --quiet --bare --initial-branch=main "$origin"
git init --quiet --initial-branch=main "$seed"
# commit SUBJECT makes an empty commit in the seed and prints its id.
commit() {
  git -C "$seed" commit --quiet --allow-empty -m "$1" && git -C "$seed" rev-parse HEAD
}
c1=$(commit C1)
c2=$(commit C2)
c3=$(commit C3)
git -C "$seed" switch --quiet -c side "$c1"
side=$(commit X)
git -C "$seed" switch --quiet main
git -C "$seed" push --quiet "$origin" main side
# The latest job's checkout, as actions/checkout makes it with fetch-depth: 0, before C4.
git clone --quiet "$origin" "$checkout"
ln -s -- "$repo_root/deploy" "$checkout/deploy"
c4=$(commit C4)
git -C "$seed" push --quiet "$origin" main
readonly c1 c2 c3 c4 side
[[ $(git -C "$checkout" rev-parse refs/remotes/origin/main) == "$c3" ]] || fail "the checkout's main is not C3"
# A commit that no repository holds, as a commit of a deleted branch would be.
readonly gone=0123456789abcdef0123456789abcdef01234567

# tag COMMIT [DATE] prints the tag that the release job names for COMMIT on DATE.
tag() { printf 'v%s-%s\n' "${2:-2026.12.01}" "${1:0:7}"; }
t1=$(tag "$c1") t2=$(tag "$c2") t3=$(tag "$c3") t4=$(tag "$c4") tx=$(tag "$side")
readonly t1 t2 t3 t4 tx

# --- The fake gh. FAKE_GH_STATE holds releases.json, the releases in the order they were created;
# latest, the tag of Latest or nothing; and calls, each call's arguments on one line. The file
# latest-fails makes releases/latest answer 500, and the file edit-ignored makes gh release edit
# change nothing.

mkdir -- "$work/bin" "$work/home"
cat >"$work/bin/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
state=${FAKE_GH_STATE:?}
printf '%s\n' "$*" >>"$state/calls"
releases=$state/releases.json
latest=$(<"$state/latest")
unknown() {
  printf 'the test gh does not know this call: gh %s\n' "$*" >&2
  exit 97
}
if [[ ${GH_REPO:-} != "${FAKE_GH_REPO:?}" || -z ${GH_TOKEN:-} ]]; then
  printf 'the test gh: GH_REPO is [%s], not [%s], or GH_TOKEN is not set\n' "${GH_REPO:-}" "$FAKE_GH_REPO" >&2
  exit 96
fi
# release_json TAG prints the release TAG, and fails when there is none.
release_json() { jq -ce --arg t "$1" '.[] | select(.tag_name == $t)' "$releases"; }
# filter FILTER: jq's raw output of FILTER on stdin, as gh api --jq prints it; stdin itself when
# FILTER is empty.
filter() { if [[ -n $1 ]]; then jq -r "$1"; else cat; fi; }

case "${1:-} ${2:-}" in
  'release create')
    tag=$3
    shift 3
    target=main make_latest=true
    while (($# > 0)); do
      case $1 in
        --target) target=$2; shift 2 ;;
        --title | --notes) shift 2 ;;
        --generate-notes | --latest | --latest=true) shift ;;
        --latest=false) make_latest=false; shift ;;
        -*) unknown release create "$tag" "$@" ;;
        *)
          [[ -f $1 ]] || { printf 'the test gh: %s: no such file\n' "$1" >&2; exit 1; }
          shift
          ;;
      esac
    done
    if release_json "$tag" >/dev/null; then
      printf 'the test gh: the release %s exists\n' "$tag" >&2
      exit 1
    fi
    jq --arg t "$tag" --arg c "$target" '. + [{tag_name: $t, target_commitish: $c, draft: false, prerelease: false}]' \
      "$releases" >"$releases.new"
    mv -- "$releases.new" "$releases"
    if [[ $make_latest == true ]]; then printf '%s\n' "$tag" >"$state/latest"; fi
    printf 'https://github.com/%s/releases/tag/%s\n' "$GH_REPO" "$tag"
    ;;
  'release edit')
    [[ $# == 4 && $4 == --latest ]] || unknown "$@"
    release=$(release_json "$3") || { printf 'release not found\n' >&2; exit 1; }
    if jq -e '.draft or .prerelease' <<<"$release" >/dev/null; then
      printf 'the test gh: %s is a draft or a prerelease\n' "$3" >&2
      exit 1
    fi
    [[ -e $state/edit-ignored ]] || printf '%s\n' "$3" >"$state/latest"
    printf 'https://github.com/%s/releases/tag/%s\n' "$GH_REPO" "$3"
    ;;
  api*)
    shift
    paginate=false jq_filter='' path=''
    while (($# > 0)); do
      case $1 in
        --paginate) paginate=true; shift ;;
        --jq) jq_filter=$2; shift 2 ;;
        -*) unknown api "$@" ;;
        *) [[ -z $path ]] || unknown api "$path" "$@"; path=$1; shift ;;
      esac
    done
    case $path in
      "repos/$GH_REPO/releases" | "repos/$GH_REPO/releases?per_page="[0-9]*)
        # One release to a page, highest tag first; without --paginate, the first page alone.
        count=$(jq length "$releases")
        if ((count == 0)); then filter "$jq_filter" <<<'[]'; fi
        for ((page = 0; page < count; page++)); do
          jq -c --argjson p "$page" 'sort_by(.tag_name) | reverse | [.[$p]]' "$releases" | filter "$jq_filter"
          [[ $paginate == true ]] || break
        done
        ;;
      "repos/$GH_REPO/releases/latest")
        if [[ -e $state/latest-fails ]]; then
          printf '{"message":"Server Error"}\n'
          printf 'gh: Server Error (HTTP 500)\n' >&2
          exit 1
        fi
        if [[ -z $latest ]]; then
          printf '{"message":"Not Found","documentation_url":"https://docs.github.com/rest/releases/releases#get-the-latest-release","status":"404"}\n'
          printf 'gh: Not Found (HTTP 404)\n' >&2
          exit 1
        fi
        release_json "$latest" | filter "$jq_filter"
        ;;
      *) unknown api "$path" ;;
    esac
    ;;
  *) unknown "$@" ;;
esac
EOF
chmod 0755 "$work/bin/gh"

# fresh CASE starts the GitHub of a case, with no release, and points the fake gh at it. The
# checkout's main goes back to C3, as each job's own checkout was made before C4.
fresh() {
  state=$work/state-$1
  mkdir -- "$state"
  printf '[]\n' >"$state/releases.json"
  : >"$state/latest"
  : >"$state/calls"
  git -C "$checkout" update-ref refs/remotes/origin/main "$c3"
}
# add_release TAG COMMIT [KIND] adds a release that an earlier run published: a draft or a
# prerelease for KIND draft or prerelease.
add_release() {
  jq --arg t "$1" --arg c "$2" --arg k "${3:-}" \
    '. + [{tag_name: $t, target_commitish: $c, draft: ($k == "draft"), prerelease: ($k == "prerelease")}]' \
    "$state/releases.json" >"$state/releases.new"
  mv -- "$state/releases.new" "$state/releases.json"
}
set_latest() { printf '%s\n' "$1" >"$state/latest"; }
latest() { cat -- "$state/latest"; }
# edits prints the number of gh release edit calls so far.
edits() { grep -c '^release edit ' "$state/calls" || true; }

# --- Reading the workflow. Each helper reads the text it is given, so a check reads a copy too.

# job_block WORKFLOW NAME prints the lines of the job NAME of WORKFLOW, after its "  NAME:" line.
job_block() {
  awk -v job="  $2:" '
    $0 == job { inside = 1; found = 1; next }
    /^  [A-Za-z0-9_-]+:$/ { inside = 0 }
    inside { print }
    END { exit !found }' "$1"
}
# job_key JOB KEY prints the line "    KEY: ..." of JOB and the lines that continue its value.
job_key() {
  awk -v key="    $2:" '
    index($0, key) == 1 { inside = 1; found = 1; print; next }
    inside && /^      / { print; next }
    { inside = 0 }
    END { exit !found }' <<<"$1"
}
# job_needs JOB prints the jobs that JOB needs, separated by commas, or nothing.
job_needs() {
  local needs
  needs=$(grep -x '    needs: .*' <<<"$1") || return 0
  needs=${needs#*needs: } && needs=${needs#'['} && needs=${needs%']'}
  printf '%s\n' "${needs// /}"
}
# step_holding JOB TEXT prints the step of JOB that holds TEXT, from its "- " line.
step_holding() {
  awk -v text="$2" '
    /^      - / { if (found) exit; step = "" }
    { step = step $0 "\n" }
    index($0, text) { found = 1 }
    END { if (found) printf "%s", step; exit !found }' <<<"$1"
}
# step_map STEP MAP KEY prints the value of KEY in the MAP: block (env or with) of STEP, and fails
# when it sets none.
step_map() {
  awk -v map="        $2:" -v key="$3:" '
    $0 == map { inside = 1; next }
    inside && !/^          / { inside = 0 }
    inside && $1 == key { sub(/^ *[^ ]+ */, ""); print; found = 1 }
    END { exit !found }' <<<"$1"
}
# workflow_block WORKFLOW MARKER prints the lines of WORKFLOW between "# MARKER:start" and
# "# MARKER:end", with the step's indentation removed: the command that the step runs.
workflow_block() {
  awk -v start="# $2:start" -v end="# $2:end" '
    index($0, start) { capture = 1; found = 1; next }
    capture && index($0, end) { ended = 1; exit }
    capture { sub(/^          /, ""); print }
    END { exit !(found && ended) }' "$1"
}

# --- Running the workflow's commands.

# The seven assets that the publish command names, in the directory it runs in.
readonly assets=$work/assets
mkdir -- "$assets"
for asset in ghost-wispr-linux-arm64 ghost-wispr-linux-arm64.sha256 ghost-wispr-callfault-linux-arm64 \
  ghost-wispr-callfault-linux-arm64.sha256 ghost-wispr-pi-deploy.tar.gz ghost-wispr-pi-deploy.tar.gz.sha256 \
  THIRD_PARTY_NOTICES.md; do
  : >"$assets/$asset"
done

# run_block WORKFLOW MARKER DIR NAME=VALUE... runs the command of MARKER in DIR as the step's bash
# runs it, with the fake gh first on PATH, the step's GH_REPO and GH_TOKEN, and NAME=VALUE....
run_block() {
  local wf=$1 marker=$2 dir=$3 command
  shift 3
  command=$(mktemp -p "$work")
  workflow_block "$wf" "$marker" >"$command" \
    || why "release.yml has no command between '# $marker:start' and '# $marker:end'" || return 1
  (cd -- "$dir" && env -i PATH="$work/bin:$PATH" HOME="$work/home" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null \
    GH_REPO="$gh_repo" GH_TOKEN=test-token FAKE_GH_REPO="$gh_repo" FAKE_GH_STATE="$state" "$@" \
    bash --noprofile --norc -eo pipefail "$command")
}
# publish WORKFLOW TAG COMMIT runs the publish job's command for the release TAG of COMMIT, and says
# so when it fails.
publish() {
  run_block "$1" release-publish-command "$assets" TAG="$2" BUILD_SHA="$3" >/dev/null || why "the publish command of $2 exited $?"
}
# mark WORKFLOW TAG COMMIT runs the latest job's command, in the checkout, after the publish job of
# the release TAG of COMMIT. What the command prints goes to stderr only when it fails.
mark() {
  local status=0
  run_block "$1" release-latest-command "$checkout" TAG="$2" BUILD_SHA="$3" >"$state/latest.log" 2>&1 || status=$?
  ((status == 0)) || cat -- "$state/latest.log" >&2
  return "$status"
}
# run_of WORKFLOW TAG COMMIT runs the publish job and then the latest job of one Release run.
run_of() { publish "$@" || return 1; mark "$@" || why "the latest command of $2 exited $?"; }
# latest_is TAG WHEN: Latest is TAG, WHEN.
latest_is() { [[ $(latest) == "$1" ]] || why "$2, Latest is [$(latest)], not [$1]"; }

# --- The checks of the commands.

# check_publish WORKFLOW: the publish command creates the release, and does not make it Latest.
check_publish() {
  fresh publish-$((++cases))
  add_release "$t1" "$c1" && set_latest "$t1"
  publish "$1" "$t4" "$c4" || return 1
  jq -e --arg t "$t4" --arg c "$c4" 'any(.[]; .tag_name == $t and .target_commitish == $c)' "$state/releases.json" >/dev/null \
    || why "the publish command did not create $t4 at C4" || return 1
  latest_is "$t1" "after the publish command of $t4 alone (gh release create makes a new release Latest unless --latest=false)"
}

# check_incident WORKFLOW: the runs of 2026-12-01. Main's tip C4 is published first, then its parent
# C3; Latest is C4's release after both, and the run of C3 changes nothing.
check_incident() {
  fresh incident-$((++cases))
  add_release "$t1" "$c1" && set_latest "$t1"
  run_of "$1" "$t4" "$c4" || return 1
  latest_is "$t4" "after the run of main's tip C4" || return 1
  local before
  before=$(edits)
  run_of "$1" "$t3" "$c3" || return 1
  latest_is "$t4" "after the run of C3, the parent of main's tip, which ended last" || return 1
  [[ $(edits) == "$before" ]] || why "the run of C3 ran gh release edit, though Latest was the newest release on main"
}

# check_in_order WORKFLOW: runs in the order of their commits each make their release Latest, also
# while main's newer commits have no release (a commit whose CI failed has none).
check_in_order() {
  fresh in-order-$((++cases))
  add_release "$t1" "$c1" && set_latest "$t1"
  run_of "$1" "$t2" "$c2" || return 1
  latest_is "$t2" "after the run of C2, while C3 and C4 have no release" || return 1
  run_of "$1" "$t3" "$c3" || return 1
  latest_is "$t3" "after the run of C3" || return 1
  run_of "$1" "$t4" "$c4" || return 1
  latest_is "$t4" "after the run of C4"
}

# check_recovery WORKFLOW: the latest job of C4's run on 2026-11-30 failed, so Latest stayed C1's
# release; the next run, of C2 on 2026-12-01, makes main's tip Latest. The list of releases gives
# C2's release, the highest tag, on its first page, and C4's on the second.
check_recovery() {
  local first second third
  first=$(tag "$c1" 2026.11.29) second=$(tag "$c4" 2026.11.30) third=$(tag "$c2" 2026.12.01)
  fresh recovery-$((++cases))
  add_release "$first" "$c1" && set_latest "$first"
  publish "$1" "$second" "$c4" || return 1
  run_of "$1" "$third" "$c2" || return 1
  latest_is "$second" "after the run of C2 that follows the run of C4 whose latest job failed"
}

# check_off_main WORKFLOW: a Latest whose commit is not on main stays Latest until main's tip has a
# release: one on the branch side, one that no repository holds, and one whose target is the branch
# name main, as GitHub gives a release made without --target. The run of C3 tests the last one:
# C3 is the checkout's own branch main, so a script that read the target main as a commit would
# find it an ancestor of C3.
check_off_main() {
  local latest_commit latest_tag
  for latest_commit in "$side" "$gone" main; do
    latest_tag=$(tag "$latest_commit" 2026.11.30)
    fresh off-main-$((++cases))
    add_release "$t1" "$c1" && add_release "$latest_tag" "$latest_commit" && set_latest "$latest_tag"
    run_of "$1" "$t3" "$c3" || return 1
    latest_is "$latest_tag" "after the run of C3, which is neither main's tip nor a descendant of Latest's $latest_commit" || return 1
    run_of "$1" "$t4" "$c4" || return 1
    latest_is "$t4" "after the run of main's tip C4, while Latest was at $latest_commit" || return 1
  done
}

# check_first WORKFLOW: with no release Latest, the run's release becomes Latest.
check_first() {
  fresh first-$((++cases))
  run_of "$1" "$t2" "$c2" || return 1
  latest_is "$t2" "after the first run, of C2"
}

# check_same_commit WORKFLOW: of two releases of one commit, the one with the higher tag is Latest
# whichever is published first. A release of Latest's commit with a higher tag, a day later,
# becomes Latest; one with a lower tag leaves Latest and runs no edit; and when neither is Latest,
# the higher becomes Latest.
check_same_commit() {
  local again
  again=$(tag "$c4" 2026.12.02)
  fresh same-commit-higher-$((++cases))
  add_release "$t4" "$c4" && set_latest "$t4"
  run_of "$1" "$again" "$c4" || return 1
  latest_is "$again" "after a second release of C4 with the higher tag" || return 1

  fresh same-commit-lower-$((++cases))
  add_release "$again" "$c4" && set_latest "$again"
  run_of "$1" "$t4" "$c4" || return 1
  latest_is "$again" "after a second release of C4 with the lower tag" || return 1
  [[ $(edits) == 0 ]] || why "the second release of C4, with the lower tag, ran gh release edit" || return 1

  fresh two-releases-$((++cases))
  add_release "$t1" "$c1" && set_latest "$t1" && add_release "$again" "$c4"
  run_of "$1" "$t4" "$c4" || return 1
  latest_is "$again" "after a run of C4, whose other release has the higher tag"
}

# check_drafts WORKFLOW: a draft and a prerelease of C4 are never Latest.
check_drafts() {
  fresh drafts-$((++cases))
  add_release "$t1" "$c1" && set_latest "$t1"
  add_release "$t4" "$c4" draft && add_release "$(tag "$c4" 2026.12.02)" "$c4" prerelease
  run_of "$1" "$t3" "$c3" || return 1
  latest_is "$t3" "after the run of C3, with a draft and a prerelease of C4"
}

# expect_refusal WORKFLOW CASE TEXT TAG COMMIT: the latest command of TAG at COMMIT fails, names
# TEXT, and leaves Latest.
expect_refusal() {
  local was
  was=$(latest)
  if mark "$1" "$4" "$5" 2>"$state/why"; then
    why "the latest command passed $2" || return 1
  fi
  grep -qF -- "$3" "$state/why" || why "the latest command failed $2, but not for [$3]: $(<"$state/why")" || return 1
  latest_is "$was" "after the latest command failed $2"
}

# check_refusals WORKFLOW: the latest command fails, and leaves Latest, when it cannot see its own
# release, read Latest, or set it, and when no release is on main.
check_refusals() {
  fresh unlisted-$((++cases))
  add_release "$t1" "$c1" && set_latest "$t1"
  expect_refusal "$1" 'for a release the list does not hold' "$t3" "$t3" "$c3" || return 1

  fresh other-commit-$((++cases))
  add_release "$t1" "$c1" && set_latest "$t1"
  publish "$1" "$t3" "$c3" || return 1
  expect_refusal "$1" 'for a release of another commit' "$t3" "$t3" "$c2" || return 1

  fresh latest-fails-$((++cases))
  add_release "$t1" "$c1" && set_latest "$t1"
  publish "$1" "$t2" "$c2" || return 1
  : >"$state/latest-fails"
  expect_refusal "$1" 'when releases/latest answers 500' 'HTTP 500' "$t2" "$c2" || return 1

  fresh edit-ignored-$((++cases))
  add_release "$t1" "$c1" && set_latest "$t1"
  publish "$1" "$t2" "$c2" || return 1
  : >"$state/edit-ignored"
  expect_refusal "$1" 'when GitHub does not make the release Latest' "$t2" "$t2" "$c2" || return 1

  fresh none-on-main-$((++cases))
  publish "$1" "$tx" "$side" || return 1
  expect_refusal "$1" 'when no release is on main' 'no release' "$tx" "$side"
}

# --- The checks of the jobs.

# check_jobs WORKFLOW: the latest job needs the release job and the publish job, runs when the
# publish job runs, and alone of main's jobs waits for its other runs, in the group release-latest,
# and lets a running one finish; the one other group is the deploy-rehearsal job's, which runs on
# pull requests alone. It stops after 10 minutes, and may write contents. It checks out main's whole
# history at the workflow's own commit and keeps no token there, and its step gets the release
# job's tag, the publish job's commit, the repository and the token. The run list names the commit
# that each run of main releases.
check_jobs() {
  local wf=$1 publish job step value want key rehearsal
  publish=$(job_block "$wf" publish) || why 'release.yml has no publish job' || return 1
  job=$(job_block "$wf" latest) || why 'release.yml has no latest job' || return 1
  value=$(job_needs "$job")
  [[ ",$value," == *,release,* && ",$value," == *,publish,* ]] \
    || why "the latest job needs [$value], not the release job and the publish job" || return 1
  value=$(job_key "$job" if) || value=
  want=$(job_key "$publish" if) || want=
  [[ -n $want && $value == "$want" ]] || why "the latest job runs on [${value//$'\n'/ }], not the publish job's [${want//$'\n'/ }]" || return 1
  value=$(job_key "$job" concurrency) || value=
  [[ $value == $'    concurrency:\n      group: release-latest\n      cancel-in-progress: false' ]] \
    || why "the latest job's concurrency is [${value//$'\n'/ }], not the group release-latest with cancel-in-progress: false" || return 1
  # A publish job that waits for another run could be cancelled while it waits, and its commit would
  # have no release. So release.yml sets concurrency: in two jobs alone: the latest job, and the
  # deploy-rehearsal job (deploy/pi/rehearse.sh), whose group is allowed because that job runs on
  # pull requests alone: no run of main (its release, publish and latest jobs) ever waits for that
  # group or is cancelled by it.
  [[ $(grep -c '^ *concurrency:' "$wf") == 2 ]] \
    || why 'release.yml sets concurrency: outside the latest job and the deploy-rehearsal job' || return 1
  rehearsal=$(job_block "$wf" deploy-rehearsal) || why 'release.yml has no deploy-rehearsal job' || return 1
  value=$(job_key "$rehearsal" concurrency) || why 'the deploy-rehearsal job sets no concurrency: of its own' || return 1
  # The rehearsal's group must be its own, so main's latest job never waits behind a rehearsal.
  [[ $value != *release-latest* ]] \
    || why "the deploy-rehearsal job's concurrency names release-latest: [${value//$'\n'/ }]" || return 1
  value=$(job_key "$rehearsal" if) || value=
  [[ $value == "    if: github.event_name == 'pull_request'" ]] \
    || why "the deploy-rehearsal job runs on [${value#    }], not on pull requests alone" || return 1
  value=$(job_key "$job" timeout-minutes) || value=
  [[ $value == '    timeout-minutes: 10' ]] \
    || why "the latest job has [${value# *}], not timeout-minutes: 10, so a run that hangs could hold the others for hours" || return 1
  value=$(job_key "$job" permissions) || value=
  [[ $value == $'    permissions:\n      contents: write' ]] \
    || why "the latest job's permissions are [${value//$'\n'/ }], not contents: write" || return 1

  step=$(step_holding "$job" 'uses: actions/checkout@') || why 'the latest job checks out nothing' || return 1
  value=$(step_map "$step" with fetch-depth) || value=
  [[ $value == 0 ]] || why "the latest job's checkout has fetch-depth [$value], not 0, which main's history needs" || return 1
  value=$(step_map "$step" with persist-credentials) || value=
  [[ $value == false ]] || why "the latest job's checkout has persist-credentials [$value], not false" || return 1
  if value=$(step_map "$step" with ref); then
    why "the latest job checks out [$value], not the workflow's own commit" || return 1
  fi
  step=$(step_holding "$job" '# release-latest-command:start') || why 'the latest job has no latest command' || return 1
  want=$(step_map "$(step_holding "$publish" '# release-publish-command:start')" env BUILD_SHA) \
    || why "the publish job's step sets no BUILD_SHA" || return 1
  # shellcheck disable=SC2016 # The workflow's expressions, which GitHub expands.
  for key in "BUILD_SHA $want" 'TAG ${{ needs.release.outputs.tag }}' 'GH_REPO ${{ github.repository }}' \
    'GH_TOKEN ${{ github.token }}'; do
    value=$(step_map "$step" env "${key%% *}") || value=
    [[ $value == "${key#* }" ]] || why "the latest step sets ${key%% *} [$value], not [${key#* }]" || return 1
  done

  # The run-name: line and the lines that continue its value, joined as YAML folds them: a run of
  # main is named for the commit it releases, and a run of a pull request for the pull request.
  value=$(awk '/^run-name:/ { inside = 1; next } inside && /^  / { sub(/^  /, ""); print; next } { inside = 0 }' "$wf" \
    | paste -sd ' ')
  # shellcheck disable=SC2016 # The workflow's expression, which GitHub expands.
  want='${{ github.event_name == '\''workflow_run'\'' && format('\''Release of {0}'\'', github.event.workflow_run.head_sha) || github.event.pull_request.title }}'
  [[ $value == "$want" ]] \
    || why "the workflow's run-name is [$value], not [$want], which names the commit that a run of main releases" || return 1
}

# --- The workflow.

cases=0
name='the publish command creates the release as not Latest'
check_publish "$workflow" || fail 'a new release became Latest'

name='the incident of 2026-12-01: the parent of main'\''s tip is published last, and Latest stays the tip'
check_incident "$workflow" || fail 'an older release became Latest'

name='runs in the order of their commits each make their release Latest'
check_in_order "$workflow" || fail 'a newer release did not become Latest'

name='a run makes main'\''s tip Latest after the latest job of the tip'\''s run failed'
check_recovery "$workflow" || fail 'the tip did not become Latest'

name='a Latest that is not on main stays until main'\''s tip has a release'
check_off_main "$workflow" || fail 'Latest moved off a commit that is not on main, or did not move to the tip'

name='with no release Latest, the run'\''s release becomes Latest'
check_first "$workflow" || fail 'the first release did not become Latest'

name='a second release of the Latest commit leaves Latest'
check_same_commit "$workflow" || fail 'the second release moved Latest'

name='a draft and a prerelease are never Latest'
check_drafts "$workflow" || fail 'a draft or a prerelease counted'

name='the latest command fails, and leaves Latest, when it cannot see or set Latest'
check_refusals "$workflow" || fail 'a fault passed'

name='the latest job waits for its other runs, and reads main'\''s history'
check_jobs "$workflow" || fail 'the latest job is not one run at a time'

# --- The checks themselves, against the fault each must see.

checked=$cases controls=0
# expect_control CASE CHECK REASON SED_SCRIPT [FILE]: the check CHECK fails, for a reason that holds
# REASON, on a copy of the workflow that SED_SCRIPT changes; or, when FILE is given, with a copy of
# FILE that SED_SCRIPT changes in the checkout in place of deploy/pi/release-latest.sh.
expect_control() {
  local case=$1 check=$2 reason=$3 edit=$4 source=${5:-$workflow} copy wf=$workflow
  name="control: $case"
  controls=$((controls + 1))
  copy=$work/control-$controls
  mkdir -- "$copy"
  sed -e "$edit" "$source" >"$copy/edited"
  ! cmp -s -- "$source" "$copy/edited" || fail "the control's edit [$edit] changed nothing"
  if [[ $source == "$workflow" ]]; then
    wf=$copy/edited
  else
    mkdir -- "$copy/pi"
    cp -- "$copy/edited" "$copy/pi/release-latest.sh"
    ln -sfn -- "$copy" "$checkout/deploy"
  fi
  # fail exits, and the trap removes the checkout and its link with it.
  if "$check" "$wf" 2>"$copy/why"; then fail "$check passed the copy"; fi
  ln -sfn -- "$repo_root/deploy" "$checkout/deploy"
  grep -qF -- "$reason" "$copy/why" || fail "$check failed the copy, but not for [$reason]: $(<"$copy/why")"
}

expect_control 'a publish command that makes its release Latest' check_publish 'after the publish command of' \
  '/^            --latest=false \\$/d'
# shellcheck disable=SC2016 # The edit is the workflow's text, which its step's shell expands.
expect_control 'a latest command that marks its own release' check_incident 'after the run of C3, the parent of main' \
  's|bash deploy/pi/release-latest.sh "$TAG" "$BUILD_SHA"|gh release edit "$TAG" --latest|'
# shellcheck disable=SC2016 # The edit is the workflow's text, which GitHub expands.
expect_control 'a latest job in a group of its own run' check_jobs 'not the group release-latest' \
  's|group: release-latest$|group: release-latest-${{ github.run_id }}|'
expect_control 'a latest job that cancels the running one' check_jobs 'not the group release-latest' \
  's|cancel-in-progress: false|cancel-in-progress: true|'
expect_control 'a publish job that waits for other runs' check_jobs 'outside the latest job' \
  '/^  publish:$/,/^    needs:/ s|^    needs: release$|&\n    concurrency: release-publish|'
expect_control 'a shallow checkout' check_jobs 'fetch-depth' '/^          fetch-depth: 0$/d'
expect_control 'a latest job on pull requests' check_jobs "not the publish job's" \
  "/^  latest:\$/,/^    if:/ s|^    if: >-\$|    if: github.event_name == 'pull_request' \|\||"
expect_control "a run-name of main's tip" check_jobs 'run-name' \
  '/^run-name:/,/^$/ s|github.event.workflow_run.head_sha|github.sha|'
expect_control 'a latest job that does not need the release job' check_jobs 'not the release job and the publish job' \
  '/^  latest:$/,$ s|^    needs: \[release, publish\]$|    needs: publish|'
expect_control 'a latest job with no time limit' check_jobs 'not timeout-minutes: 10' '/^    timeout-minutes: 10$/d'
expect_control 'a latest job that may only read' check_jobs 'not contents: write' \
  '/^  latest:$/,$ s|^      contents: write$|      contents: read|'
expect_control 'a checkout that keeps the token' check_jobs 'persist-credentials' \
  '/^          persist-credentials: false$/d'
# shellcheck disable=SC2016 # The edit is the workflow's text, which GitHub expands.
expect_control "a checkout of the release's commit" check_jobs "not the workflow's own commit" \
  '/^  latest:$/,$ s|^          fetch-depth: 0$|&\n          ref: ${{ github.event.workflow_run.head_sha }}|'
# shellcheck disable=SC2016 # The edit is the workflow's text, which GitHub expands.
expect_control "a latest step given main's tip as its commit" check_jobs 'the latest step sets BUILD_SHA' \
  '/^  latest:$/,$ s|^          BUILD_SHA: .*|          BUILD_SHA: ${{ github.sha }}|'
expect_control 'a script that marks the newest release on main whatever Latest is' check_off_main 'neither main' \
  's|^is_ancestor() {$|&\n  return 0|' "$script"
expect_control 'a script that finds no descendant of Latest' check_in_order 'while C3 and C4 have no release' \
  's|^is_ancestor() {$|&\n  return 1|' "$script"
expect_control 'a script that reads a Latest target that is no commit id as a commit' check_off_main \
  "descendant of Latest's main" '/^is_ancestor() {$/,/^}$/{/=~/d;}' "$script"
# shellcheck disable=SC2016 # Each edit is the script's text, which its shell expands.
expect_control 'a script that marks nothing when no release is Latest' check_first 'after the first run, of C2' \
  's|^if \[\[ -z \$latest_tag \]\]; then$|if false; then|' "$script"
# shellcheck disable=SC2016 # Each edit is the script's text, which its shell expands.
expect_control 'a script that marks again the release that is Latest' check_same_commit 'ran gh release edit' \
  's|^if \[\[ \$newest_tag == "\$latest_tag" \]\]; then$|if false; then|' "$script"
# shellcheck disable=SC2016 # Each edit is the script's text, which its shell expands.
expect_control 'a script that takes the lower tag of one commit' check_same_commit 'C4 with the higher tag, Latest is' \
  's|\$release_tag > |$release_tag < |' "$script"
expect_control 'a script that counts drafts and prereleases' check_drafts 'the latest command of' \
  's/select((.draft or .prerelease) | not) | //' "$script"
expect_control 'a script that reads one page of releases' check_recovery 'that follows the run of C4' \
  's|gh api --paginate |gh api |' "$script"
expect_control 'a script that does not fetch main' check_incident "after the run of main's tip C4" \
  '/^git fetch /d' "$script"
expect_control 'a script that reads any failure of releases/latest as no Latest' check_refusals \
  'failed when releases/latest answers 500, Latest is' "s|grep -qF '(HTTP 404)'|true|" "$script"
expect_control 'a script that does not look for its own release' check_refusals \
  'passed for a release the list does not hold' '/^own_release_listed$/d' "$script"
# shellcheck disable=SC2016 # The edit is the script's text, which its shell expands.
expect_control 'a script that finds its own release by its tag alone' check_refusals \
  'passed for a release of another commit' 's|grep -qxF -- "\$tag \$commit"|grep -q -- "^$tag "|' "$script"
expect_control 'a script that does not read Latest after it marks it' check_refusals \
  'passed when GitHub does not make the release Latest' '/^latest_is_now /d' "$script"
# shellcheck disable=SC2016 # The edit is the script's text, which its shell expands.
expect_control 'a script that passes when no release is on main' check_refusals \
  'passed when no release is on main' 's|die "no release of \$GH_REPO is on main|exit 0 # |' "$script"

printf 'release latest test passed: the publish command, the latest command in %d cases, the latest job, and %d controls\n' \
  "$checked" "$controls"
