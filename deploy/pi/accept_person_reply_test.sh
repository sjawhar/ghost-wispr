#!/usr/bin/env bash
# Runs deploy/pi/accept-person-reply.sh against a fake unit and a fake Dispatch, and checks what it
# decides. The fake tailscale answers the unit's commands through the operator's socket: its clock,
# GET /api/version and /api/status on its loopback, and its service journal, whose every app line
# goes through logging.New, the logger ghost-wispr.service writes with (deploy/pi/journalrecords).
# The fake dispatch is a Dispatch with the voice's session behind it: a comment that links the voice
# gets the voice's reply in its thread from the thread's second read on, and the unit logs it; a
# comment that links nobody is an event the voice only follows, which the unit logs.
#
# Each case that fails or is UNKNOWN is a control: it shows that the driver's check can fail. Every
# case runs unless ACCEPT_PERSON_REPLY_CASES holds an extended regular expression, when only the
# cases whose function name matches it run. The test prints the number of cases that passed.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script="$script_dir/accept-person-reply.sh"
repo_root=$(cd -- "$script_dir/../.." && pwd)
readonly repo_root
work_dir=$(mktemp -d)
trap 'rm -rf -- "$work_dir"' EXIT

fail() {
  printf 'accept person reply test FAILED: %s\n' "$*" >&2
  exit 1
}

# Made-up identities: the voice's Dispatch session, another session, the person, the person's
# direct message to the voice, the two issues, the unit's commit and its login.
readonly voice=4a7c2e91-5b3d-4f08-9e6a-1c2d3e4f5a6b
readonly other=7b6a5c4d-3e2f-4a1b-9c8d-7e6f5a4b3c2d
readonly person=person@example.test
readonly dm=9d8e7f60-1a2b-4c3d-8e4f-5a6b7c8d9e0f
readonly issue=TEST-101
readonly followed_issue=TEST-102
readonly unit_commit=0123456789abcdef0123456789abcdef01234567
readonly target=unit-user@unit.example.test
readonly socket="$work_dir/tailscaled.sock"
readonly busy_session=5d4c3b2a-1f0e-4d9c-8b7a-6f5e4d3c2b1a
# The unit's clock at the run's start, in microseconds (2026-01-02T00:00:00Z).
readonly start_us=1767312000000000
# Words that the fixture's posts hold: the driver prints ids and counts, never words.
readonly words='WORDS-OF-A-POST'
driver_commit=$(git -C "$repo_root" rev-parse HEAD)
readonly driver_commit

(cd -- "$repo_root" && go build -race=false -o "$work_dir/journal-records" ./deploy/pi/journalrecords) \
  || fail "cannot build deploy/pi/journalrecords, which needs Go"

bin="$work_dir/bin"
mkdir -p "$bin"

# The fake tailscale: only through the operator's socket, only ssh to the unit's login, and only the
# unit's clock, its two reads on the loopback and its service journal; any other command is an
# error the test reports. The unit's clock moves on a second at each read of it.
cat >"$bin/tailscale" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
state=$TEST_STATE
printf '%s\n' "$*" >>"$state/tailscale.argv"
bad() {
  printf 'fake tailscale: %s\n' "$*" >>"$state/errors"
  printf 'fake tailscale: %s\n' "$*" >&2
  exit 255
}
(($# == 4)) && [[ $1 == "--socket=$TEST_SOCKET" && $2 == ssh && $3 == "$TEST_TARGET" ]] \
  || bad "a call that is not ssh to $TEST_TARGET through $TEST_SOCKET: $*"
command=$4
case $command in
  'date +%s%6N')
    us=$(<"$state/clock")
    printf '%s\n' "$us"
    printf '%s\n' "$((us + 1000000))" >"$state/clock"
    ;;
  'curl -fsS --max-time 10 http://127.0.0.1:8080/api/version')
    if [[ -n ${TEST_VERSION_NO_COMMIT:-} ]]; then
      printf '{"version":"dev"}\n'
    else
      printf '{"version":"dev","commit":"%s","build_time":"2026-01-01T00:00:00Z"}\n' "$TEST_UNIT_COMMIT"
    fi
    ;;
  'curl -fsS --max-time 10 http://127.0.0.1:8080/api/status')
    # One line of the status file a read; its last line for every read after.
    mapfile -t lines <"$state/status"
    printf '%s\n' "${lines[0]}"
    ((${#lines[@]} == 1)) || printf '%s\n' "${lines[@]:1}" >"$state/status"
    ;;
  'sudo -n journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service --since=@'*' --no-pager --quiet --output=json')
    if [[ -n ${TEST_JOURNAL_FAIL:-} ]]; then
      echo 'Failed to open journal: Permission denied' >&2
      exit 1
    fi
    [[ -z ${TEST_JOURNAL_EMPTY:-} ]] || exit 0
    since=${command#*--since=@}
    since=${since%% *}
    [[ $since =~ ^[0-9]+$ ]] || bad "journalctl --since is no Unix time: $since"
    jq -c --argjson from "$((since * 1000000))" 'select((.__REALTIME_TIMESTAMP | tonumber) >= $from)' "$state/journal.jsonl"
    ;;
  *) bad "a command the driver must not run on the unit: $command" ;;
esac
EOF

# The fake dispatch: the two commands the driver may run, with the state of a Dispatch in
# $TEST_STATE. It answers GET /api/v2/comments/{id} as Dispatch does: the comment's own fields at
# the top level, and its replies; TEST_ANSWER_SHAPE gives another shape (v1, the comment wrapped in
# .comment beside .replies; other-id, another comment's id; no-replies, no list of replies). A
# person's direct message is a comment with the message's id, which the driver reads with
# session=, the voice's session. A reply shows in a comment's thread from the read it names in
# _from on, as a reply takes a moment to come: the voice's answer from the thread's second read,
# and with TEST_LATE_REPLY a second answer from its third. The person's message already has its
# replies.
cat >"$bin/dispatch" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
state=$TEST_STATE
printf '%s\n' "$*" >>"$state/dispatch.argv"
bad() {
  printf 'fake dispatch: %s\n' "$*" >>"$state/errors"
  printf 'fake dispatch: %s\n' "$*" >&2
  exit 2
}
# next_id VAR PREFIX sets VAR to a new made-up UUID that starts with the 8 hex digits PREFIX.
next_id() {
  local n=0
  [[ ! -f $state/ids ]] || n=$(<"$state/ids")
  n=$((n + 1))
  printf '%s\n' "$n" >"$state/ids"
  printf -v "$1" '%s-0000-4000-8000-%012d' "$2" "$n"
}
# log_line MSG: the unit logs MSG now, as ghost-wispr.service writes it, and its clock moves on a
# second, so a later line is a later time.
log_line() {
  local us
  us=$(<"$state/clock")
  jq -cn --argjson ns "$((us * 1000))" --arg msg "$1" '{time_ns: $ns, level: "INFO", msg: $msg}' \
    | "$TEST_JOURNAL_RECORDS" \
    | jq -cR --arg us "$us" '{__REALTIME_TIMESTAMP: $us, _SYSTEMD_USER_UNIT: "ghost-wispr.service", MESSAGE: .}' \
      >>"$state/journal.jsonl"
  printf '%s\n' "$((us + 1000000))" >"$state/clock"
}
followed_format='voice: message %s is a Dispatch event the voice only follows, so nobody is told that nobody heard it'
case ${1:-} in
  comment)
    shift
    key= body_file=
    while (($# > 0)); do
      case $1 in
        --issue) key=$2; shift 2 ;;
        --body-file) body_file=$2; shift 2 ;;
        *) bad "comment: an argument the driver must not give: $1" ;;
      esac
    done
    [[ -n $key && -n $body_file ]] || bad 'comment without --issue and --body-file'
    body=$(<"$body_file")
    next_id id cc000000
    next_id event ee000000
    log_line "voice: message $event from  arrived with no recording meeting"
    replies=()
    if [[ $body == *"dispatch://agent/$TEST_VOICE"* ]]; then
      [[ $key == "$TEST_ISSUE" ]] || bad "a comment that links the voice on $key, not on $TEST_ISSUE"
      if [[ -n ${TEST_OTHER_FOLLOWED:-} ]]; then
        next_id other ee000000
        printf -v line "$followed_format" "$other"
        log_line "$line"
      fi
      for ((n = 0; n < ${TEST_MENTION_REPLIES:-1}; n++)); do
        next_id reply aa000000
        replies+=("$reply" 2)
      done
      if [[ -n ${TEST_LATE_REPLY:-} ]]; then
        next_id reply aa000000
        replies+=("$reply" 3)
      fi
    else
      [[ $key == "$TEST_FOLLOWED_ISSUE" ]] || bad "a comment that links nobody on $key, not on $TEST_FOLLOWED_ISSUE"
      [[ $body != *dispatch://agent/* && $body != *dispatch://role/* ]] || bad 'the followed comment links an agent or a role'
      if [[ -z ${TEST_NO_FOLLOWED_LINE:-} ]]; then
        printf -v line "$followed_format" "$event"
        log_line "$line"
      fi
      [[ -z ${TEST_DROPPED:-} ]] || log_line 'voice: journal dropped 3 lines'
      for ((n = 0; n < ${TEST_FOLLOWED_REPLIES:-0}; n++)); do
        next_id reply aa000000
        replies+=("$reply" 2)
      done
    fi
    # Someone else answers in every thread too: only the voice's session's replies count.
    jq -n --arg id "$id" --arg key "$key" --arg voice "$TEST_VOICE" --arg other "$TEST_OTHER" --arg words "$TEST_WORDS" \
      '{id: $id, issue_key: $key, reply_to: null, author: {kind: "session", id: "operator-session"}, body: $words,
        replies: ([$ARGS.positional | range(0; length; 2) as $i
          | {id: .[$i], reply_to: $id, author: {kind: "session", id: $voice}, body: $words, _from: (.[$i + 1] | tonumber)}]
          + [{id: ($id | sub("^cc000000"; "ab000000")), reply_to: $id, author: {kind: "session", id: $other}, body: $words, _from: 2}])}' \
      --args "${replies[@]}" >"$state/comment-$id.json"
    printf '0\n' >"$state/comment-$id.reads"
    printf 'Posted comment %s\nDelivered to 1 session.\n' "$id"
    ;;
  api)
    (($# == 3)) && [[ $2 == --path ]] || bad "api: arguments the driver must not give: $*"
    path=$3
    # shape: the answer on standard input, in the shape TEST_ANSWER_SHAPE names.
    shape() {
      case ${TEST_ANSWER_SHAPE:-} in
        '') cat ;;
        v1) jq '{comment: del(.replies), replies: .replies}' ;;
        other-id) jq '.id = "0f0f0f0f-0000-4000-8000-000000000000"' ;;
        no-replies) jq 'del(.replies)' ;;
        *) bad "TEST_ANSWER_SHAPE names no shape: $TEST_ANSWER_SHAPE" ;;
      esac
    }
    case $path in
      "/api/v2/comments/$TEST_DM?session=$TEST_VOICE")
        if [[ -n ${TEST_DM_REFUSED:-} ]]; then
          printf 'dispatch: status: 403\nACTOR_SESSION_MISMATCH: the session is not in this conversation\n' >&2
          exit 1
        fi
        # The CLI's help: a host configuration warning can precede JSON on standard output.
        printf 'dispatch: warning: DISPATCH_HOST names no host this machine knows\n'
        jq . "$state/dm.json" | shape
        ;;
      /api/v2/comments/*)
        id=${path#/api/v2/comments/}
        if [[ ! -f $state/comment-$id.json ]]; then
          printf 'dispatch: status: 404\nCOMMENT_NOT_FOUND: no comment has this id\n' >&2
          exit 1
        fi
        reads=$(($(<"$state/comment-$id.reads") + 1))
        printf '%s\n' "$reads" >"$state/comment-$id.reads"
        jq --argjson reads "$reads" '.replies |= map(select(._from <= $reads) | del(._from))' "$state/comment-$id.json" | shape
        ;;
      *) bad "api: a path the driver must not read: $path" ;;
    esac
    ;;
  *) bad "a command the driver must not run: $*" ;;
esac
EOF

# The fake sleep: the driver's waits take no time here, and each is counted.
cat >"$bin/sleep" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$TEST_STATE/sleeps"
EOF
chmod +x "$bin/tailscale" "$bin/dispatch" "$bin/sleep"

# entry US MSG prints one journal entry of the service at unit time US: the line its logger writes
# for a record of MSG.
entry() {
  jq -cn --argjson ns "$(($1 * 1000))" --arg msg "$2" '{time_ns: $ns, level: "INFO", msg: $msg}' \
    | "$work_dir/journal-records" \
    | jq -cR --arg us "$1" '{__REALTIME_TIMESTAMP: $us, _SYSTEMD_USER_UNIT: "ghost-wispr.service", MESSAGE: .}'
}
# The journal from before every run: a followed line and another line, an hour before it.
{
  entry $((start_us - 3600000000)) 'voice: message ee-before-the-run is a Dispatch event the voice only follows, so nobody is told that nobody heard it'
  entry $((start_us - 3590000000)) 'voice: ready'
} >"$work_dir/journal-before.jsonl"
[[ $(wc -l <"$work_dir/journal-before.jsonl") == 2 ]] || fail "the journal from before the run holds no two entries"

# dm_thread AUTHOR...: the person's direct message to the voice, as GET /api/v2/comments/{id}
# answers it: the message's own fields, with the voice's session as its target and the target of
# its delivery, and its whole thread in replies. Under it one reply by each AUTHOR (voice, or other
# for another session); then the person answers the first reply and the voice answers that, two
# posts of the thread whose reply_to is another post, so no reply to the person's message.
dm_thread() {
  local author n=0 by
  local -a under=()
  for author in "$@"; do
    n=$((n + 1))
    case $author in
      voice) by=$voice ;;
      other) by=$other ;;
      *) fail "dm_thread: no author $author" ;;
    esac
    under+=("$(printf 'bb000000-0000-4000-8000-%012d' "$n")" "$by")
  done
  jq -n --arg dm "$dm" --arg voice "$voice" --arg person "$person" --arg words "$words" \
    '[$ARGS.positional | range(0; length; 2) as $i
        | {id: .[$i], author: {kind: "session", id: .[$i + 1]}, reply_to: $dm, body: $words}] as $under
      | {id: $dm, issue_key: null, author: {kind: "user", id: $person}, target: "session:\($voice)", reply_to: null,
        body: $words, mentions: [], deliveries: [{attempt: 1, state: "sent", session_id: $voice, target: "session:\($voice)"}],
        replies: ($under + (if $under == [] then [] else [
          {id: "bc000000-0000-4000-8000-000000000001", author: {kind: "user", id: $person}, reply_to: $under[0].id, body: $words},
          {id: "bc000000-0000-4000-8000-000000000002", author: {kind: "session", id: $voice},
            reply_to: "bc000000-0000-4000-8000-000000000001", body: $words}] end))}' \
    --args "${under[@]}"
}
dm_thread voice >"$work_dir/dm-one-reply.json"

readonly free_status='{"paused":true,"capturing":false,"active_session_id":"","active_session_started_at":""}'

# new_case NAME makes a new state for the fakes in case_dir: the unit's clock at start_us, a free
# unit (the status program, one answer a line), the journal from before the run, the person's
# message with one reply by the voice, and empty standard input for the driver. A case changes
# any of them before it runs the driver.
new_case() {
  case_dir="$work_dir/case-$1"
  mkdir -p "$case_dir"
  printf '%s\n' "$start_us" >"$case_dir/clock"
  printf '%s\n' "$free_status" >"$case_dir/status"
  cp -- "$work_dir/journal-before.jsonl" "$case_dir/journal.jsonl"
  cp -- "$work_dir/dm-one-reply.json" "$case_dir/dm.json"
  : >"$case_dir/stdin"
  : >"$case_dir/tailscale.argv"
  : >"$case_dir/dispatch.argv"
}
# run_driver [VAR=VALUE...] COMMAND... runs COMMAND from the root of the checkout, with the fakes
# first on PATH and their settings, and no GHOST_WISPR_TS_SOCKET or GHOST_WISPR_SSH_TARGET but those
# given. Standard input is $case_dir/stdin; the output is in $case_dir/out, the errors in
# $case_dir/err, the exit status in rc. The fakes' calls are in $case_dir: tailscale.argv,
# dispatch.argv, sleeps. A case's TEST_* settings for the fakes are assignments before the call of
# run_driver or run_case, which reach the fakes through the environment.
rc=0
run_driver() {
  rc=0
  (
    cd -- "$repo_root"
    env -u GHOST_WISPR_TS_SOCKET -u GHOST_WISPR_SSH_TARGET \
      PATH="$bin:$PATH" TEST_STATE="$case_dir" TEST_SOCKET="$socket" TEST_TARGET="$target" \
      TEST_UNIT_COMMIT="$unit_commit" TEST_JOURNAL_RECORDS="$work_dir/journal-records" TEST_VOICE="$voice" \
      TEST_DM="$dm" TEST_ISSUE="$issue" TEST_FOLLOWED_ISSUE="$followed_issue" TEST_WORDS="$words" TEST_OTHER="$other" \
      "$@"
  ) <"$case_dir/stdin" >"$case_dir/out" 2>"$case_dir/err" || rc=$?
}
# all_args: every argument the driver needs, the socket and the target as flags, with short
# waits: --wait 5 is one read now and one after a poll.
all_args=(--socket "$socket" --target "$target" --voice-session "$voice" --message "$dm" --issue "$issue"
  --followed-issue "$followed_issue" --wait 5 --settle 1)
# run_case runs the driver with all_args and --inbox-confirmed.
run_case() {
  run_driver bash "$script" "${all_args[@]}" --inbox-confirmed
}

shown() { printf '%s\n--- errors:\n%s' "$(<"$case_dir/out")" "$(<"$case_dir/err")"; }
expect_rc() { ((rc == $1)) || fail "$name: exit $rc, want $1: $(shown)"; }
has_line() { grep -Fxq -- "$1" "$case_dir/out" || fail "$name: no line '$1' in: $(shown)"; }
has_line_like() { grep -Eq -- "$1" "$case_dir/out" || fail "$name: no line like '$1' in: $(shown)"; }
no_text() { ! grep -Fq -- "$1" "$case_dir/out" "$case_dir/err" || fail "$name: the output holds '$1': $(shown)"; }
# clean: the fakes saw nothing the driver must never do, and the driver printed no words.
clean() {
  [[ ! -s $case_dir/errors ]] || fail "$name: the fakes saw what the driver must never do: $(<"$case_dir/errors"); $(shown)"
  no_text "$words"
}
# comments_posted N: the driver posted N comments.
comments_posted() {
  local n
  n=$(grep -c '^comment ' "$case_dir/dispatch.argv" || true)
  ((n == $1)) || fail "$name: the driver posted $n comments, want $1: $(<"$case_dir/dispatch.argv")"
}
# nothing_in_dispatch: the driver ran no dispatch command.
nothing_in_dispatch() {
  [[ ! -s $case_dir/dispatch.argv ]] || fail "$name: the driver ran dispatch: $(<"$case_dir/dispatch.argv")"
}
# summary_is P F U: the driver's last line counts P PASS, F FAIL and U UNKNOWN of 3 cases.
summary_is() {
  has_line "accept-person-reply: 3 cases: $1 PASS, $2 FAIL, $3 UNKNOWN; unit revision $unit_commit, driver revision $driver_commit"
}

# Every case passes. The socket and the target come from the environment; the person's answer,
# yes, from standard input. Older and other followed lines do not stand in for the new one, the
# voice's other posts in the conversation are no reply to the person's message, and another
# author's reply in a thread is none of the voice's.
test_every_case_passes() {
  name='every case passes'
  new_case all
  printf 'yes\n' >"$case_dir/stdin"
  run_driver GHOST_WISPR_TS_SOCKET="$socket" GHOST_WISPR_SSH_TARGET="$target" bash "$script" \
    --voice-session "$voice" --message "$dm" --issue "$issue" --followed-issue "$followed_issue" --wait 5 --settle 1
  expect_rc 0
  clean
  has_line "accept-person-reply: unit revision $unit_commit"
  has_line "accept-person-reply: driver revision $driver_commit"
  has_line 'accept-person-reply: the unit is free before the run: paused, no active recorder session'
  has_line "person: message $dm: 1 reply by the voice's session (bb000000-0000-4000-8000-000000000001) and 0 by other authors"
  has_line "person: ask the person who sent message $dm to find the row of reply bb000000-0000-4000-8000-000000000001 in their Dispatch Inbox. Type yes if they see it, no if they do not:"
  has_line "PASS person: message $dm has one reply by the voice's session, bb000000-0000-4000-8000-000000000001, and the person saw its row in their Inbox"
  has_line "comment: comment cc000000-0000-4000-8000-000000000001 on $issue: 1 reply by the voice's session (aa000000-0000-4000-8000-000000000003) and 1 by other authors"
  has_line "comment: comment cc000000-0000-4000-8000-000000000004 on $issue: 1 reply by the voice's session (aa000000-0000-4000-8000-000000000006) and 1 by other authors"
  has_line "PASS comment: 2 comments on $issue that link the voice's session, each answered once by it"
  has_line "followed: posted comment cc000000-0000-4000-8000-000000000007 on $followed_issue, which links no agent"
  has_line "PASS followed: comment cc000000-0000-4000-8000-000000000007 on $followed_issue: 1 followed line after it (event ee000000-0000-4000-8000-000000000008), 0 replies by the voice's session"
  summary_is 3 0 0
  no_text ee-before-the-run
  comments_posted 3
  # The comments that link the voice name its session as a link, which notifies it; the followed
  # one links nobody (the fake dispatch refuses one that does).
  local -a posted
  mapfile -t posted < <(grep '^comment ' "$case_dir/dispatch.argv")
  [[ ${posted[0]} == "comment --issue $issue --body-file "* && ${posted[1]} == "comment --issue $issue --body-file "* ]] \
    || fail "$name: the comments that link the voice were posted as: ${posted[*]:0:2}"
  [[ ${posted[2]} == "comment --issue $followed_issue --body-file "* ]] || fail "$name: the followed comment was posted as: ${posted[2]}"
  # The unit was read as the plan says: its revision, its status before the run and after each
  # case, and its journal from the run's start, and nothing else (the fake refuses any other).
  grep -Fxq -- "--socket=$socket ssh $target curl -fsS --max-time 10 http://127.0.0.1:8080/api/version" "$case_dir/tailscale.argv" \
    || fail "$name: no read of /api/version: $(<"$case_dir/tailscale.argv")"
  local n
  n=$(grep -c '/api/status$' "$case_dir/tailscale.argv" || true)
  ((n == 4)) || fail "$name: $n status reads, want 4 (before the run and after each case): $(<"$case_dir/tailscale.argv")"
  grep -Fq -- "journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service --since=@$((start_us / 1000000 - 1)) " "$case_dir/tailscale.argv" \
    || fail "$name: the journal is not read from the run's start: $(<"$case_dir/tailscale.argv")"
}

# No reply under the person's message: the person case fails; the others run and pass.
test_no_reply_under_the_message() {
  name='no reply under the person message'
  new_case no-reply
  dm_thread >"$case_dir/dm.json"
  run_case
  expect_rc 1
  clean
  has_line "FAIL person: message $dm has 0 replies by the voice's session and 0 by other authors, want 1 by the voice's session"
  summary_is 2 1 0
  comments_posted 3
}

# Two replies by the voice under one message: the person was told twice.
test_two_replies_under_the_message() {
  name='two replies under the person message'
  new_case two-replies
  dm_thread voice voice >"$case_dir/dm.json"
  run_case
  expect_rc 1
  clean
  has_line "FAIL person: message $dm has 2 replies by the voice's session (bb000000-0000-4000-8000-000000000001,bb000000-0000-4000-8000-000000000002) and 0 by other authors, want 1 by the voice's session"
  summary_is 2 1 0
}

# The only reply under the message is another session's: the voice told nobody.
test_a_reply_by_another_author() {
  name='a reply by another author'
  new_case other-author
  dm_thread other >"$case_dir/dm.json"
  run_case
  expect_rc 1
  clean
  has_line "FAIL person: message $dm has 0 replies by the voice's session and 1 by other authors, want 1 by the voice's session"
  summary_is 2 1 0
}

# The person does not see the row in their Inbox: the person case fails.
test_the_person_does_not_see_the_row() {
  name='the person does not see the Inbox row'
  new_case inbox-no
  printf 'no\n' >"$case_dir/stdin"
  run_driver bash "$script" "${all_args[@]}"
  expect_rc 1
  clean
  has_line "FAIL person: the person who sent message $dm does not see the row of reply bb000000-0000-4000-8000-000000000001 in their Inbox"
  summary_is 2 1 0
}

# No answer at all is UNKNOWN: nobody recorded what the person saw.
test_no_answer_from_the_person() {
  name='no answer from the person'
  new_case inbox-none
  run_driver bash "$script" "${all_args[@]}"
  expect_rc 75
  clean
  has_line "UNKNOWN person: no answer on standard input records whether the person sees the row of reply bb000000-0000-4000-8000-000000000001 in their Inbox; run again with --inbox-confirmed once they do"
  summary_is 2 0 1
}

# Dispatch refuses the read of the person's message: UNKNOWN, never a pass or a fail.
test_an_unreadable_dispatch_answer() {
  name='an unreadable Dispatch answer'
  new_case dm-refused
  TEST_DM_REFUSED=1 run_case
  expect_rc 75
  clean
  has_line_like "^UNKNOWN person: cannot read message $dm with its replies: dispatch api --path /api/v2/comments/$dm\\?session=$voice failed \\(exit 1\\): dispatch: status: 403"
  summary_is 2 0 1
}

# The thread's only reply by the voice answers the person's later post, whose reply_to is the
# message: the voice answered that post, not the message, so the person case fails.
test_a_voice_reply_to_another_post() {
  name='a voice reply to another post'
  new_case reply-to-a-post
  jq --arg dm "$dm" --arg voice "$voice" --arg person "$person" --arg words "$words" \
    '.replies = [{id: "bc000000-0000-4000-8000-000000000001", author: {kind: "user", id: $person}, reply_to: $dm, body: $words},
      {id: "bc000000-0000-4000-8000-000000000002", author: {kind: "session", id: $voice},
        reply_to: "bc000000-0000-4000-8000-000000000001", body: $words}]' \
    "$work_dir/dm-one-reply.json" >"$case_dir/dm.json"
  run_case
  expect_rc 1
  clean
  has_line "FAIL person: message $dm has 0 replies by the voice's session and 1 by other authors, want 1 by the voice's session"
  summary_is 2 1 0
}

# The voice is the message's recipient when its target, a mention's target or a delivery's target
# names the voice's session: each alone passes.
test_a_recipient_in_any_field() {
  local field
  for field in target mentions deliveries; do
    name="the voice as the recipient by $field alone"
    new_case "recipient-$field"
    jq --arg field "$field" --arg to "session:$voice" --arg voice "$voice" \
      '.target = null | .mentions = [] | .deliveries = []
        | if $field == "target" then .target = $to
          elif $field == "mentions" then .mentions = [{target: $to}]
          else .deliveries = [{attempt: 1, state: "sent", session_id: $voice, target: $to}] end' \
      "$work_dir/dm-one-reply.json" >"$case_dir/dm.json"
    run_case
    expect_rc 0
    clean
    has_line "PASS person: message $dm has one reply by the voice's session, bb000000-0000-4000-8000-000000000001, and the person saw its row in their Inbox"
    summary_is 3 0 0
  done
}

# A person's message to another session, named by a mention, or one that names no recipient: it
# cannot show the voice's answer to a person, so UNKNOWN, never a pass or a fail.
test_a_message_not_to_the_voice() {
  name='a message to another session'
  new_case to-another-session
  jq --arg to "session:$other" --arg other "$other" \
    '.target = null | .mentions = [{target: $to}] | .deliveries = [{attempt: 1, state: "sent", session_id: $other, target: $to}]' \
    "$work_dir/dm-one-reply.json" >"$case_dir/dm.json"
  run_case
  expect_rc 75
  clean
  has_line "UNKNOWN person: message $dm was not sent to the voice's session: its recipients are session:$other, so it cannot show the voice's answer to a person"
  summary_is 2 0 1

  name='a message that names no recipient'
  new_case to-nobody
  jq '.target = null | .mentions = [] | .deliveries = []' "$work_dir/dm-one-reply.json" >"$case_dir/dm.json"
  run_case
  expect_rc 75
  clean
  has_line "UNKNOWN person: message $dm was not sent to the voice's session: it names no recipient, so it cannot show the voice's answer to a person"
  summary_is 2 0 1
}

# A message that a session wrote is no person's message: UNKNOWN.
test_a_message_not_by_a_person() {
  name='a message not by a person'
  new_case session-author
  jq --arg other "$other" '.author = {kind: "session", id: $other}' "$work_dir/dm-one-reply.json" >"$case_dir/dm.json"
  run_case
  expect_rc 75
  clean
  has_line "UNKNOWN person: message $dm was not written by a person: its author is a session, so it cannot show the voice's answer to a person"
  summary_is 2 0 1
}

# An answer that is not the comment asked for with its list of replies: the comment wrapped in
# .comment beside .replies (the shape of Dispatch's first API version), another comment's id, or no
# list of replies. Each read of it is UNKNOWN, never a pass or a fail.
test_an_answer_of_another_shape() {
  local answer_shape
  for answer_shape in v1 other-id no-replies; do
    name="an answer of another shape ($answer_shape)"
    new_case "shape-$answer_shape"
    TEST_ANSWER_SHAPE=$answer_shape run_case
    expect_rc 75
    clean
    has_line "UNKNOWN person: cannot read message $dm with its replies: GET /api/v2/comments/$dm?session=$voice answered no comment $dm with a list of replies"
    has_line "UNKNOWN comment: cannot read comment cc000000-0000-4000-8000-000000000001 with its replies: GET /api/v2/comments/cc000000-0000-4000-8000-000000000001 answered no comment cc000000-0000-4000-8000-000000000001 with a list of replies"
    has_line "UNKNOWN followed: cannot read comment cc000000-0000-4000-8000-000000000004 with its replies: GET /api/v2/comments/cc000000-0000-4000-8000-000000000004 answered no comment cc000000-0000-4000-8000-000000000004 with a list of replies"
    summary_is 0 0 3
  done
}

# A comment that links the voice answered twice at once: each delivery must be answered once.
# With --inbox-confirmed, as here, the driver asks the person nothing.
test_a_comment_answered_twice() {
  name='a comment answered twice'
  new_case twice
  TEST_MENTION_REPLIES=2 run_case
  expect_rc 1
  clean
  has_line "FAIL comment: comment cc000000-0000-4000-8000-000000000001 on $issue has 2 replies by the voice's session (aa000000-0000-4000-8000-000000000003,aa000000-0000-4000-8000-000000000004) and 1 by other authors, want 1 by the voice's session"
  has_line "PASS person: message $dm has one reply by the voice's session, bb000000-0000-4000-8000-000000000001, and the person saw its row in their Inbox"
  no_text 'Type yes if they see it'
  summary_is 2 1 0
}

# A second answer that comes after the first: the read after --settle sees it.
test_a_second_answer_that_comes_later() {
  name='a second answer that comes later'
  new_case late
  TEST_LATE_REPLY=1 run_case
  expect_rc 1
  clean
  has_line "comment: comment cc000000-0000-4000-8000-000000000001 on $issue: 2 replies by the voice's session (aa000000-0000-4000-8000-000000000003,aa000000-0000-4000-8000-000000000004) and 1 by other authors"
  summary_is 2 1 0
}

# A unit that records, or whose recorder session is open while paused, stops the run before it
# reads or writes anything in Dispatch: UNKNOWN, and nothing changed.
test_a_unit_that_records() {
  local status n=0
  for status in "{\"paused\":false,\"active_session_id\":\"$busy_session\"}" \
    "{\"paused\":true,\"active_session_id\":\"$busy_session\"}" '{"paused":false,"active_session_id":""}'; do
    n=$((n + 1))
    name="a unit that records ($status)"
    new_case "busy-$n"
    printf '%s\n' "$status" >"$case_dir/status"
    run_case
    expect_rc 75
    clean
    has_line_like '^UNKNOWN: the unit is not free before the run: paused=(true|false), active recorder session "[0-9a-f-]*"; the driver changed nothing$'
    nothing_in_dispatch
    no_text 'PASS'
  done
}

# A status that is not the recorder's: UNKNOWN, and nothing changed.
test_an_unreadable_status() {
  name='an unreadable status'
  new_case status-unread
  printf '%s\n' '<html>502</html>' >"$case_dir/status"
  run_case
  expect_rc 75
  clean
  has_line 'UNKNOWN: cannot read whether the unit is free before the run: GET /api/status answered no paused and active_session_id'
  nothing_in_dispatch
}

# A unit that names no commit gives the run no unit revision: UNKNOWN, and nothing changed.
test_a_unit_with_no_revision() {
  name='a unit that names no revision'
  new_case no-revision
  TEST_VERSION_NO_COMMIT=1 run_case
  expect_rc 75
  clean
  has_line 'UNKNOWN: GET /api/version on the unit answered no commit, so the run has no unit revision'
  nothing_in_dispatch
}

# The unit starts to record during the comment case: the run stops there with UNKNOWN, and the
# followed comment is never posted. This run has the default waits: reads 5 s apart, and 15 s
# before the last read of a thread that has its reply.
test_a_unit_that_starts_to_record() {
  name='a unit that starts to record during the run'
  new_case busy-later
  printf '%s\n' "$free_status" "$free_status" "{\"paused\":false,\"active_session_id\":\"$busy_session\"}" >"$case_dir/status"
  run_driver bash "$script" --socket "$socket" --target "$target" --voice-session "$voice" --message "$dm" \
    --issue "$issue" --followed-issue "$followed_issue" --inbox-confirmed
  expect_rc 75
  clean
  has_line "UNKNOWN: the unit is not free after the comment case: paused=false, active recorder session \"$busy_session\"; the driver stops here"
  comments_posted 2
  no_text 'followed:'
  # The person's message has its reply at the first read; each comment's thread at the second.
  [[ $(paste -sd ' ' "$case_dir/sleeps") == '15 5 15 5 15' ]] \
    || fail "$name: the driver waited $(paste -sd ' ' "$case_dir/sleeps"), want 15, then 5 15 for each comment's thread"
}

# A journal read that enumerates no line at all cannot show the followed line: UNKNOWN.
test_a_journal_that_enumerates_nothing() {
  name='a journal that enumerates nothing'
  new_case journal-empty
  TEST_JOURNAL_EMPTY=1 run_case
  expect_rc 75
  clean
  has_line "UNKNOWN followed: the journal of ghost-wispr.service holds no line since the run's start, so it cannot show the followed line of comment cc000000-0000-4000-8000-000000000007"
  summary_is 2 0 1
}

# A journal the driver cannot read: UNKNOWN.
test_a_journal_the_driver_cannot_read() {
  name='a journal the driver cannot read'
  new_case journal-fail
  TEST_JOURNAL_FAIL=1 run_case
  expect_rc 75
  clean
  has_line 'UNKNOWN followed: cannot read the journal of ghost-wispr.service (exit 1): Failed to open journal: Permission denied'
  summary_is 2 0 1
}

# No followed line after the followed comment: the case fails, while the journal holds one from an
# hour before the run and two that the unit logged for other events before the comment.
test_a_journal_without_the_followed_line() {
  name='a journal without the followed line'
  new_case no-followed
  TEST_NO_FOLLOWED_LINE=1 TEST_OTHER_FOLLOWED=1 run_case
  expect_rc 1
  clean
  has_line_like "^FAIL followed: comment cc000000-0000-4000-8000-[0-9]{12} on $followed_issue: no followed line after it in the [0-9]+ lines of the journal since the run's start$"
  summary_is 2 1 0
  no_text ee-before-the-run
}

# The same with a drop notice of the voice's journal after the comment: the line may be one that
# it dropped, so UNKNOWN.
test_a_journal_that_dropped_lines() {
  name='a journal that dropped lines'
  new_case dropped
  TEST_NO_FOLLOWED_LINE=1 TEST_DROPPED=1 run_case
  expect_rc 75
  clean
  has_line "UNKNOWN followed: comment cc000000-0000-4000-8000-000000000007 on $followed_issue: no followed line after it, and the voice's journal dropped 3 lines then"
  summary_is 2 0 1
}

# The voice replies under a comment that links nobody: the case fails, with the line logged.
test_a_reply_under_the_followed_comment() {
  name='a reply under the followed comment'
  new_case followed-reply
  TEST_FOLLOWED_REPLIES=1 run_case
  expect_rc 1
  clean
  has_line "FAIL followed: comment cc000000-0000-4000-8000-000000000007 on $followed_issue has 1 reply by the voice's session (aa000000-0000-4000-8000-000000000009), want none"
  summary_is 2 1 0
}

# Each missing argument is a usage error, exit 2, before any call to the unit or to Dispatch.
test_a_missing_argument() {
  local missing i
  local -a args
  for missing in --socket --target --voice-session --message --issue --followed-issue; do
    name="without $missing"
    new_case "usage$missing"
    args=()
    for ((i = 0; i < ${#all_args[@]}; i += 2)); do
      [[ ${all_args[i]} == "$missing" ]] || args+=("${all_args[i]}" "${all_args[i + 1]}")
    done
    run_driver bash "$script" "${args[@]}" --inbox-confirmed
    expect_rc 2
    grep -Fq -- "$missing" "$case_dir/err" || fail "$name: the usage error does not name $missing: $(shown)"
    [[ ! -s $case_dir/tailscale.argv ]] || fail "$name: the driver called the unit: $(<"$case_dir/tailscale.argv")"
    nothing_in_dispatch
  done
}

cases=(test_every_case_passes test_no_reply_under_the_message
  test_two_replies_under_the_message test_a_reply_by_another_author test_the_person_does_not_see_the_row
  test_no_answer_from_the_person test_an_unreadable_dispatch_answer test_a_voice_reply_to_another_post
  test_a_recipient_in_any_field test_a_message_not_to_the_voice test_a_message_not_by_a_person
  test_an_answer_of_another_shape test_a_comment_answered_twice
  test_a_second_answer_that_comes_later test_a_unit_that_records test_an_unreadable_status
  test_a_unit_with_no_revision test_a_unit_that_starts_to_record test_a_journal_that_enumerates_nothing
  test_a_journal_the_driver_cannot_read test_a_journal_without_the_followed_line test_a_journal_that_dropped_lines
  test_a_reply_under_the_followed_comment test_a_missing_argument)
passed=0
for case_function in "${cases[@]}"; do
  [[ -z ${ACCEPT_PERSON_REPLY_CASES:-} || $case_function =~ $ACCEPT_PERSON_REPLY_CASES ]] || continue
  "$case_function"
  passed=$((passed + 1))
  printf 'ok %s\n' "$case_function"
done
((passed > 0)) || fail "no case matches ACCEPT_PERSON_REPLY_CASES='${ACCEPT_PERSON_REPLY_CASES:-}'"
printf 'accept person reply test passed: %d of %d cases\n' "$passed" "${#cases[@]}"
