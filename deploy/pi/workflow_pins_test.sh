#!/usr/bin/env bash
# Every GitHub Action the workflows use is pinned by full commit SHA, with its tag as a comment.
# The release workflow builds the binary the Pi's nightly update installs, so a moved tag must not
# change what runs there. A workflow can also use an action of this repository
# (uses: ./.github/actions/<name>), which the commit itself pins: it must name an action that is
# there, that action must be a composite action, whose steps this test can read, and its own uses:
# lines must be pinned as a workflow's are.
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root

shopt -s nullglob
workflows=("$repo_root"/.github/workflows/*.yml "$repo_root"/.github/workflows/*.yaml)
if ((${#workflows[@]} == 0)); then
  printf 'UNKNOWN: no workflow files under %s/.github/workflows\n' "$repo_root" >&2
  exit 1
fi
actions=("$repo_root"/.github/actions/*/action.yml "$repo_root"/.github/actions/*/action.yaml)

checked=0
local_actions=0
failed=0
# A docker or JavaScript action runs what its image or script says, which no uses: line shows. Every
# using: key, at a line's start or after a { or a comma in flow style, must be on a line that says
# only composite, so a composite line in a description cannot hide another.
composite='^[[:space:]]+using:[[:space:]]*["'\'']?composite["'\'']?[[:space:]]*$'
for action in "${actions[@]}"; do
  usings=$(grep -E '(^|[{,])[[:space:]]*["'\'']?using["'\'']?[[:space:]]*:' "$action" || true)
  if [[ -z $usings ]] || grep -Evq "$composite" <<<"$usings"; then
    printf '%s: not a composite action, so this test cannot read what it runs\n' \
      "${action#"$repo_root"/}" >&2
    failed=$((failed + 1))
  fi
done
# A uses key in quotes or with a space before its colon is still a uses: line to YAML.
odd_uses='^[[:space:]]*-?[[:space:]]*("uses"|'\''uses'\''|uses[[:space:]]+)[[:space:]]*:'
for file in "${workflows[@]}" "${actions[@]}"; do
  line_number=0
  # The || reads a last line that has no newline.
  while IFS= read -r line || [[ -n $line ]]; do
    line_number=$((line_number + 1))
    if [[ $line =~ [[{,][[:space:]]*[\"\']?uses[\"\']?[[:space:]]*: ]]; then
      printf '%s:%d: a uses: in flow style, which this test cannot read: %s\n' \
        "${file#"$repo_root"/}" "$line_number" "$line" >&2
      failed=$((failed + 1))
      continue
    fi
    if [[ $line =~ $odd_uses ]]; then
      printf '%s:%d: a uses key this test cannot read; write it as uses: with no quotes: %s\n' \
        "${file#"$repo_root"/}" "$line_number" "$line" >&2
      failed=$((failed + 1))
      continue
    fi
    [[ $line =~ ^[[:space:]]*-?[[:space:]]*uses:[[:space:]]*(.*)$ ]] || continue
    checked=$((checked + 1))
    reference=${BASH_REMATCH[1]}
    if [[ $reference =~ ^\./\.github/actions/([A-Za-z0-9_-]+)$ ]]; then
      action_dir=$repo_root/.github/actions/${BASH_REMATCH[1]}
      if [[ -f $action_dir/action.yml || -f $action_dir/action.yaml ]]; then
        local_actions=$((local_actions + 1))
      else
        printf '%s:%d: names no action of this repository (no action.yml in %s): %s\n' \
          "${file#"$repo_root"/}" "$line_number" "${action_dir#"$repo_root"/}" "$reference" >&2
        failed=$((failed + 1))
      fi
      continue
    fi
    if [[ ! $reference =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@[0-9a-f]{40}[[:space:]]+#[[:space:]]+v[0-9]+(\.[0-9]+)*$ ]]; then
      printf '%s:%d: not pinned by full commit SHA with its tag as a comment: %s\n' \
        "${file#"$repo_root"/}" "$line_number" "$reference" >&2
      failed=$((failed + 1))
    fi
  done <"$file"
done

if ((checked == 0)); then
  printf 'UNKNOWN: no uses: lines found in %d workflow files and %d actions\n' \
    "${#workflows[@]}" "${#actions[@]}" >&2
  exit 1
fi
if ((failed > 0)); then
  printf 'workflow pin test failed: %d problems above, in %d action references read\n' "$failed" "$checked" >&2
  exit 1
fi
printf 'workflow pin test passed: %d action references in %d workflow files and %d actions, %s\n' \
  "$checked" "${#workflows[@]}" "${#actions[@]}" "$local_actions to this repository's actions, the rest pinned"
