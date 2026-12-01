#!/usr/bin/env bash
# Marks Latest the newest Ghost Wispr release on main. Latest is the release that the Pi's nightly
# update installs: deploy/pi/update.sh reads releases/latest (dispatch://INFRA-7013). The Release
# workflow's latest job runs this script after the publish job, one run at a time
# (.github/workflows/release.yml).
#
#   release-latest.sh TAG COMMIT
#
# TAG is the release that this run published and COMMIT is its commit. The script runs in a checkout
# that holds main's history, and gh reads and writes the releases of GH_REPO.
#
# A Release run of main starts when CI of its commit ends, so a release of an older commit can be
# published after a release of a newer one. This script does not make a release Latest because it
# was published last. It reads every published release (no draft and no prerelease) and walks
# main's first-parent history from its tip to the first commit that has a release. That release
# becomes Latest only when its commit is main's tip, or a descendant of the commit of the current
# Latest, or when no release is Latest; otherwise Latest stays. So a Latest set by hand to an older
# release on main lasts until the next run. Of two releases of one commit, the one with the higher
# tag counts. The commit of a release is its target_commitish, which is also the field that the Pi
# reads.
#
# Exit 0: Latest is the newest release on main, or stays where that rule keeps it. Exit 1: a read
# or a write failed, the list of releases does not hold TAG at COMMIT, or no release is on main.
set -euo pipefail

die() {
  printf 'release-latest: %s\n' "$*" >&2
  exit 1
}

(($# == 2)) || die 'usage: release-latest.sh TAG COMMIT'
readonly tag=$1 commit=$2
[[ $commit =~ ^[0-9a-f]{40}$ ]] || die "the commit [$commit] is not 40 lowercase hex digits"
[[ -n ${GH_REPO:-} ]] || die 'GH_REPO names no repository'
err=$(mktemp)
trap 'rm -f -- "$err"' EXIT

# Each published release, one "TAG COMMIT" line each. The list is read before main is fetched
# below, so main's history holds the commit of each release that the list holds.
releases=$(gh api --paginate "repos/$GH_REPO/releases?per_page=100" \
  --jq '.[] | select((.draft or .prerelease) | not) | "\(.tag_name) \(.target_commitish)"') \
  || die "cannot list the releases of $GH_REPO"
# A list that does not hold this run's release is not every release, so nothing is decided from it.
own_release_listed() {
  grep -qxF -- "$tag $commit" <<<"$releases" \
    || die "the releases of $GH_REPO do not hold $tag at $commit, the release that this run published"
}
own_release_listed

# The current Latest, as "TAG COMMIT", or nothing when no release is Latest (404).
if latest=$(gh api "repos/$GH_REPO/releases/latest" --jq '"\(.tag_name) \(.target_commitish)"' 2>"$err"); then
  read -r latest_tag latest_commit <<<"$latest"
  [[ -n $latest_tag ]] || die "the Latest release of $GH_REPO has no tag: [$latest]"
elif grep -qF '(HTTP 404)' "$err"; then
  latest_tag='' latest_commit=''
else
  die "cannot read the Latest release of $GH_REPO: $(<"$err")"
fi

git fetch --quiet origin +refs/heads/main:refs/remotes/origin/main || die 'cannot fetch main'
tip=$(git rev-parse --verify --quiet 'refs/remotes/origin/main^{commit}') || die 'the checkout has no main'
history=$(git rev-list --first-parent "$tip") || die "cannot read main's history from $tip"

# The release of each commit; of two releases of one commit, the one with the higher tag.
declare -A release_of=()
while read -r release_tag release_commit; do
  if [[ ! $release_commit =~ ^[0-9a-f]{40}$ ]]; then
    printf 'release-latest: %s targets [%s], not a commit, so the Pi cannot install it; it is not a candidate\n' \
      "$release_tag" "$release_commit" >&2
    continue
  fi
  if [[ -z ${release_of[$release_commit]:-} || $release_tag > ${release_of[$release_commit]} ]]; then
    release_of[$release_commit]=$release_tag
  fi
done <<<"$releases"

newest=''
while read -r main_commit; do
  if [[ -n ${release_of[$main_commit]:-} ]]; then
    newest=$main_commit
    break
  fi
done <<<"$history"
[[ -n $newest ]] || die "no release of $GH_REPO is on main's first-parent history from $tip"
readonly newest newest_tag=${release_of[$newest]}

# is_ancestor ANCESTOR COMMIT: exit 0 when ANCESTOR is COMMIT or an ancestor of it, and 1 when it
# is not; the script fails when git cannot tell. A Latest whose target is no commit id (a release
# made without --target has the target main) is no ancestor. A commit that this checkout does not
# hold is not on main, since the checkout holds all of main, and so is no ancestor of a commit on
# main.
is_ancestor() {
  [[ $1 =~ ^[0-9a-f]{40}$ ]] || return 1
  git cat-file -e "$1^{commit}" 2>/dev/null || return 1
  local status=0
  git merge-base --is-ancestor "$1" "$2" || status=$?
  ((status <= 1)) || die "git cannot tell whether $1 is an ancestor of $2"
  return "$status"
}

# latest_is_now TAG: GitHub now names TAG Latest.
latest_is_now() {
  local now
  now=$(gh api "repos/$GH_REPO/releases/latest" --jq .tag_name) || die "cannot read the Latest release of $GH_REPO after marking $1"
  [[ $now == "$1" ]] || die "marked $1 Latest, but GitHub names [$now] Latest"
}

if [[ $newest_tag == "$latest_tag" ]]; then
  printf 'Latest stays %s, at %s: it is the newest release on main\n' "$latest_tag" "$newest"
  exit 0
fi
if [[ -z $latest_tag ]]; then
  reason='no release was Latest'
elif [[ $newest == "$tip" ]]; then
  reason="its commit is main's tip"
elif is_ancestor "$latest_commit" "$newest"; then
  reason="its commit is a descendant of $latest_commit, the commit of $latest_tag"
else
  printf 'Latest stays %s, at %s: the newest release on main, %s at %s, is neither main'\''s tip nor a descendant of %s\n' \
    "$latest_tag" "$latest_commit" "$newest_tag" "$newest" "$latest_commit"
  exit 0
fi

gh release edit "$newest_tag" --latest >/dev/null || die "cannot mark $newest_tag Latest"
latest_is_now "$newest_tag"
printf 'Latest is now %s, at %s: %s\n' "$newest_tag" "$newest" "$reason"
