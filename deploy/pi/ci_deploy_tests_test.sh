#!/usr/bin/env bash
# Tests the command of .github/workflows/ci.yml's deploy-tests job, the lines between
# "# deploy-tests-command:start" and "# deploy-tests-command:end", run as GitHub runs a step (bash
# --noprofile --norc -eo pipefail) with the job's TESTS and PART, and a fake sudo:
#
#   - a TESTS that names no script, empty or only spaces, fails the job with a line that names it
#     ("Deploy script tests (PART)"): a job that runs nothing must not pass;
#   - the scripts TESTS names run in their order, after the runtime directory is made;
#   - a script that fails fails the job, and the scripts after it do not run.
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly workflow="$repo_root/.github/workflows/ci.yml"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

name=setup
fail() {
  printf 'ci deploy-tests test: %s: %s\n' "$name" "$*" >&2
  exit 1
}

# The command, with the step's indentation removed.
awk '
  index($0, "# deploy-tests-command:start") { capture = 1; found = 1; next }
  capture && index($0, "# deploy-tests-command:end") { ended = 1; exit }
  capture { sub(/^          /, ""); print }
  END { exit !(found && ended) }' "$workflow" >"$work/step.sh" \
  || fail "ci.yml has no command between '# deploy-tests-command:start' and '# deploy-tests-command:end'"
# shellcheck disable=SC2016 # The workflow's text, matched literally.
grep -q 'for test in \$TESTS' "$work/step.sh" || fail "the marked command is not the deploy-tests loop: $(paste -sd ' ' "$work/step.sh")"

# The fake sudo records what it is asked, and does nothing.
mkdir -p "$work/bin"
cat >"$work/bin/sudo" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$CI_TEST_LOG"
EOF
chmod +x "$work/bin/sudo"
# Each script records its name, and fails.sh fails.
for script in first second fails; do
  # shellcheck disable=SC2016 # The script's own text, which its shell expands.
  printf '#!/usr/bin/env bash\nprintf "%%s\\n" %s >>"$CI_TEST_LOG"\n%s\n' "$script" "$([[ $script == fails ]] && echo 'exit 3' || echo ':')" >"$work/$script.sh"
done

# run_step TESTS: the command with TESTS and PART=voice; its output in $work/out, its log in $work/log.
run_step() {
  : >"$work/log"
  local status=0
  (cd -- "$work" && env -i PATH="$work/bin:$PATH" HOME="$HOME" CI_TEST_LOG="$work/log" TESTS="$1" PART=voice \
    bash --noprofile --norc -eo pipefail "$work/step.sh") >"$work/out" 2>&1 || status=$?
  return "$status"
}

name='empty TESTS'
if run_step ''; then
  fail "the job passed, running nothing: $(paste -sd ' ' "$work/out")"
fi
grep -Fq 'Deploy script tests (voice): the matrix gives this part no test script' "$work/out" \
  || fail "no line names the job: $(paste -sd ' ' "$work/out")"
[[ ! -s $work/log ]] || fail "it did something first: $(paste -sd ' ' "$work/log")"

name='TESTS of spaces'
if run_step $'  \n\t '; then
  fail "the job passed, running nothing: $(paste -sd ' ' "$work/out")"
fi
grep -Fq 'Deploy script tests (voice): the matrix gives this part no test script' "$work/out" \
  || fail "no line names the job: $(paste -sd ' ' "$work/out")"

name='two scripts'
run_step "$work/first.sh $work/second.sh" || fail "the job failed: $(paste -sd ' ' "$work/out")"
mapfile -t ran <"$work/log"
[[ ${#ran[@]} == 3 && ${ran[0]} == "install -d -o $(id -u) -g $(id -g) -m 0700 /run/user/$(id -u)" && ${ran[1]} == first && ${ran[2]} == second ]] \
  || fail "want the runtime directory, then first and second; got: ${ran[*]}"

name='a script that fails'
if run_step "$work/first.sh $work/fails.sh $work/second.sh"; then
  fail "the job passed: $(paste -sd ' ' "$work/out")"
fi
mapfile -t ran <"$work/log"
[[ ${ran[*]: -2} == 'first fails' ]] || fail "want first, then fails, and nothing after; got: ${ran[*]}"

printf 'ci deploy-tests test passed: empty and blank TESTS fail naming the job, scripts run in order, a failure stops the job\n'
