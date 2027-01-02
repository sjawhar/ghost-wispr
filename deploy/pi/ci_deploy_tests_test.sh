#!/usr/bin/env bash
# Tests the command of .github/workflows/ci.yml's deploy-tests job, the lines between
# "# deploy-tests-command:start" and "# deploy-tests-command:end", run as GitHub runs a step (bash
# --noprofile --norc -eo pipefail) with the job's TESTS and PART, and a fake sudo:
#
#   - a TESTS that names no script, empty or only spaces, fails the job with a line that names it
#     ("Deploy script tests (PART)"): a job that runs nothing must not pass;
#   - the scripts TESTS names run in their order, after the runtime directory is made;
#   - a script that fails fails the job, and the scripts after it do not run;
#   - the job's voice parts (voice_part, accept_voice_test.sh's GW_TEST_PART) run every case of the
#     voice acceptance test once between them: each part some, none twice, none left out;
#   - the voice acceptance test keeps its files in a directory under TMPDIR, removed at its exit,
#     so that it writes nothing to /dev/shm, which others on a machine share; and where it cannot
#     make that directory (a TMPDIR that does not exist), it stops at once and names TMPDIR.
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

name='voice parts'
# Each matrix entry that runs accept_voice_test.sh, or has a voice_part: "test N", or "no-test N"
# for a part that runs another script, or "test none" for the test run without a part.
mapfile -t entries < <(awk '
  function flush() { if (voice_test || voice != "") print (voice_test ? "test" : "no-test"), (voice == "" ? "none" : voice) }
  /^      matrix:/ { in_matrix = 1; next }
  in_matrix && /^    steps:/ { flush(); exit }
  in_matrix && /^          - part: / { if (seen++) flush(); voice = ""; voice_test = 0 }
  in_matrix && /accept_voice_test\.sh/ { voice_test = 1 }
  in_matrix && /^            voice_part: / { voice = $2 }' "$workflow")
parts=()
for entry in "${entries[@]}"; do
  [[ $entry =~ ^test\ [1-9][0-9]*$ ]] || fail "a matrix entry runs accept_voice_test.sh without a voice part, or names a voice part for another script: $entry"
  parts+=("${entry#test }")
done
((${#parts[@]} > 0)) || fail "the matrix runs accept_voice_test.sh in no voice part"
GW_TEST_LIST=1 bash "$repo_root/deploy/pi/accept_voice_test.sh" >"$work/all-cases" 2>"$work/list.err" \
  || fail "accept_voice_test.sh cannot list its cases: $(paste -sd ' ' "$work/list.err")"
[[ -s $work/all-cases ]] || fail "accept_voice_test.sh lists no case"
: >"$work/part-cases"
for part in "${parts[@]}"; do
  GW_TEST_LIST=1 GW_TEST_PART=$part bash "$repo_root/deploy/pi/accept_voice_test.sh" >"$work/part" 2>"$work/list.err" \
    || fail "accept_voice_test.sh cannot list part $part: $(paste -sd ' ' "$work/list.err")"
  [[ -s $work/part ]] || fail "voice part $part runs no case"
  cat "$work/part" >>"$work/part-cases"
done
twice=$(sort "$work/part-cases" | uniq -d | paste -sd ' ' -)
[[ -z $twice ]] || fail "cases that run in two voice parts, or twice in one: $twice"
missing=$(comm -23 <(sort "$work/all-cases") <(sort "$work/part-cases") | paste -sd ' ' -)
[[ -z $missing ]] || fail "cases that no voice part runs: $missing"
extra=$(comm -13 <(sort "$work/all-cases") <(sort "$work/part-cases") | paste -sd ' ' -)
[[ -z $extra ]] || fail "cases a voice part runs that the whole test does not: $extra"

name='voice scratch'
# The test names its directory on stderr: it must be a directory of its own under the TMPDIR it
# ran with, and gone once it exits. A test that made it elsewhere, such as /dev/shm, fails here.
mkdir -p "$work/tmpdir"
TMPDIR=$work/tmpdir GW_TEST_LIST=1 GW_TEST_ONLY=cancel bash "$repo_root/deploy/pi/accept_voice_test.sh" \
  >/dev/null 2>"$work/scratch.err" || fail "accept_voice_test.sh cannot list its cases with TMPDIR set: $(paste -sd ' ' "$work/scratch.err")"
scratch=$(sed -n 's/^voice acceptance test: its files are in //p' "$work/scratch.err")
[[ -n $scratch ]] || fail "accept_voice_test.sh names no directory of its files: $(paste -sd ' ' "$work/scratch.err")"
[[ $scratch == "$work/tmpdir/"?* ]] \
  || fail "accept_voice_test.sh kept its files in $scratch, not under its TMPDIR $work/tmpdir"
[[ ! -e $scratch ]] || fail "accept_voice_test.sh left its directory $scratch after its exit"

name='voice scratch, no directory'
# A TMPDIR that does not exist: mktemp fails, and the test must stop there, naming it, and list no
# case. A test that went on would name no directory, and a later check would stop it with a message
# that does not say why.
if TMPDIR=$work/no-such-dir GW_TEST_LIST=1 GW_TEST_ONLY=cancel bash "$repo_root/deploy/pi/accept_voice_test.sh" \
  >"$work/no-dir.out" 2>"$work/no-dir.err"; then
  fail "accept_voice_test.sh went on with a TMPDIR that does not exist: $(paste -sd ' ' "$work/no-dir.out")"
fi
[[ $(<"$work/no-dir.out") == "voice acceptance test: cannot make its directory under $work/no-such-dir" ]] \
  || fail "accept_voice_test.sh did not stop at once naming its TMPDIR $work/no-such-dir: $(paste -sd ' ' "$work/no-dir.out" "$work/no-dir.err")"

printf 'ci deploy-tests test passed: empty and blank TESTS fail naming the job, scripts run in order, a failure stops the job, the %d voice parts run each of the %d voice cases once, and the voice test keeps its files under TMPDIR and stops where it cannot make them there\n' \
  "${#parts[@]}" "$(wc -l <"$work/all-cases")"
