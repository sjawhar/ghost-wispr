#!/usr/bin/env bash
# The after-merge check of the voice's answer in Dispatch (INFRA-9984): while nothing records, the
# voice answers a message that Dispatch delivered to it, once, in Dispatch; and it logs an event that
# it only follows, and answers nothing. It runs on an operator machine, from the root of a checkout,
# with an authenticated dispatch CLI, and reaches the unit only through a private tailscale daemon:
# each command on the unit is `tailscale --socket=SOCKET ssh LOGIN@UNIT COMMAND`. On the unit it
# reads its clock, GET /api/version and /api/status on its loopback, and the journal of
# ghost-wispr.service with sudo -n journalctl. It opens no recorder session and changes nothing there.
#
#   deploy/pi/accept-person-reply.sh --socket PATH --target LOGIN@UNIT --voice-session ID
#       --message ID --issue KEY --followed-issue KEY
#       [--inbox-confirmed] [--wait SECONDS] [--settle SECONDS]
#
# --socket and --target can come from GHOST_WISPR_TS_SOCKET and GHOST_WISPR_SSH_TARGET instead. The
# repository names no unit and no path of the operator's. --voice-session is the voice's own Dispatch
# session, which writes its answers.
#
# It prints the unit revision (the commit GET /api/version names) and the driver revision (the
# HEAD of this checkout), and checks that nothing records: GET /api/status answers paused true and
# active_session_id "". If not, it stops with UNKNOWN and changes nothing. It runs three cases, and
# checks again after each; a unit that is not free then stops the run with UNKNOWN.
#
#   person    A person sent "Ghost Wispr" a direct message from Dispatch's Agents page while
#             nothing recorded, and --message is its id. Under it, exactly one reply must be by
#             the voice's session. The person then confirms that reply's row in their Dispatch
#             Inbox: the driver asks on standard input (yes or no), or --inbox-confirmed records
#             that they did.
#   comment   The driver posts two comments on the test issue --issue, each with a link to the
#             voice's agent session, which notifies it: two deliveries. Each thread must hold
#             exactly one reply by the voice's session, within --wait seconds (default 120), and
#             still one --settle seconds (default 15) after it came.
#   followed  The driver posts a comment that links no agent on --followed-issue, an issue the
#             voice follows. The journal since the run's start must hold the unit's line for an
#             event that the voice only follows, logged after the comment was posted; and for
#             --wait seconds the thread must get no reply by the voice's session. The line names
#             Envoy's event id, not the comment's, so a line for another followed event in that
#             time would count too: the driver prints each event id it counts.
#
# The driver reads each thread through dispatch api, because dispatch read has no JSON output and
# prints a post's body lines unmarked, so a body line can look like a post's header. It reads GET
# /api/v2/comments/{id}, which answers the comment's own fields at the top level and its replies,
# oldest first: a thread head lists the whole thread, replies below a reply too. A person's direct
# message is a comment with the message's id. Dispatch reads a direct conversation only for a
# credential with the person scope, or for the session that the query key session= names, in a
# thread whose root targets that session or that the session replied in (the route text of GET
# /api/v2/messages/{id}). The operator's session is none of these, so the person case names the
# recipient, the voice's session: GET /api/v2/comments/{message}?session={voice}. The operator
# needs a dispatch CLI whose dispatch api accepts /api/v2 paths; an older one refuses the path, and
# the case is UNKNOWN with its refusal.
#
# It prints ids and counts, never the words of a post.
#
# Exit status: 0 when all three cases pass; 1 when a case fails; 2 for a usage error; 75
# (UNKNOWN) when the unit is not free at a check, or when a case cannot read what it needs: an
# answer of the unit or of dispatch that it cannot read, no answer from the person, or a journal
# read that enumerates no line at all. An empty enumeration is never a pass.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
readonly script_name=accept-person-reply.sh
readonly service=ghost-wispr.service
readonly api=http://127.0.0.1:8080
readonly unknown_exit=75
readonly poll_seconds=5
readonly uuid_pattern='^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'

usage() {
  printf '%s\n' \
    'usage: deploy/pi/accept-person-reply.sh --socket PATH --target LOGIN@UNIT --voice-session ID' \
    '         --message ID --issue KEY --followed-issue KEY [--inbox-confirmed] [--wait SECONDS] [--settle SECONDS]' \
    '  --socket and --target can come from GHOST_WISPR_TS_SOCKET and GHOST_WISPR_SSH_TARGET.'
}

usage_error() {
  printf 'accept-person-reply: %s\n' "$*" >&2
  usage >&2
  exit 2
}

socket=${GHOST_WISPR_TS_SOCKET:-}
target=${GHOST_WISPR_SSH_TARGET:-}
voice=
message=
issue=
followed_issue=
inbox_confirmed=false
wait_seconds=120
settle_seconds=15
while (($# > 0)); do
  case $1 in
    -h | --help)
      usage
      exit 0
      ;;
    --inbox-confirmed)
      inbox_confirmed=true
      shift
      ;;
    --socket | --target | --voice-session | --message | --issue | --followed-issue | --wait | --settle)
      (($# >= 2)) || usage_error "$1 needs a value"
      case $1 in
        --socket) socket=$2 ;;
        --target) target=$2 ;;
        --voice-session) voice=$2 ;;
        --message) message=${2,,} ;;
        --issue) issue=$2 ;;
        --followed-issue) followed_issue=$2 ;;
        --wait) wait_seconds=$2 ;;
        --settle) settle_seconds=$2 ;;
      esac
      shift 2
      ;;
    *) usage_error "unknown argument '$1'" ;;
  esac
done
[[ -n $socket ]] || usage_error '--socket (or GHOST_WISPR_TS_SOCKET) is required: the socket of the tailscale daemon that reaches the unit'
[[ -n $target ]] || usage_error '--target (or GHOST_WISPR_SSH_TARGET) is required: the LOGIN@UNIT that tailscale ssh reaches'
[[ $target =~ ^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+$ ]] || usage_error "--target takes LOGIN@UNIT, not '$target'"
[[ -n $voice ]] || usage_error "--voice-session is required: the voice's own Dispatch session"
[[ $voice =~ ^[A-Za-z0-9_-]+$ ]] || usage_error "--voice-session takes a Dispatch session id, not '$voice'"
[[ -n $message ]] || usage_error '--message is required: the id of the direct message a person sent the voice'
[[ $message =~ $uuid_pattern ]] || usage_error "--message takes a message UUID, not '$message'"
[[ -n $issue ]] || usage_error '--issue is required: the test issue the driver comments on'
[[ $issue =~ ^[A-Z][A-Z0-9]*-[0-9]+$ ]] || usage_error "--issue takes an issue key, not '$issue'"
[[ -n $followed_issue ]] || usage_error '--followed-issue is required: an issue the voice follows'
[[ $followed_issue =~ ^[A-Z][A-Z0-9]*-[0-9]+$ ]] || usage_error "--followed-issue takes an issue key, not '$followed_issue'"
[[ $wait_seconds =~ ^[0-9]+$ ]] || usage_error "--wait takes whole seconds, not '$wait_seconds'"
[[ $settle_seconds =~ ^[0-9]+$ ]] || usage_error "--settle takes whole seconds, not '$settle_seconds'"
readonly socket target voice message issue followed_issue inbox_confirmed wait_seconds settle_seconds
# The reads of a wait, the first one included: one now and one each poll_seconds for wait_seconds.
readonly polls=$(((wait_seconds + poll_seconds - 1) / poll_seconds))

for command in dispatch git jq tailscale timeout; do
  command -v "$command" >/dev/null || usage_error "missing required command: $command"
done

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

passed=0
failed=0
unknown=0
pass_case() {
  printf 'PASS %s\n' "$*"
  passed=$((passed + 1))
}
fail_case() {
  printf 'FAIL %s\n' "$*"
  failed=$((failed + 1))
}
unknown_case() {
  printf 'UNKNOWN %s\n' "$*"
  unknown=$((unknown + 1))
}
# stop: the run cannot give a result; UNKNOWN, and no later step runs.
stop() {
  printf 'UNKNOWN: %s\n' "$*"
  exit "$unknown_exit"
}

# error_of FILE: the start of FILE on one line, to say why a call failed.
error_of() {
  head -c 300 -- "$1" | tr -s '\n' ' ' | sed 's/ *$//'
}

# on_unit COMMAND runs COMMAND on the unit as the target login, through the operator's tailscale
# daemon, within 60 s, with no standard input: the person's answer comes on the driver's.
on_unit() {
  timeout 60 tailscale --socket="$socket" ssh "$target" "$1" </dev/null
}

# unit_clock: the unit's wall clock in microseconds.
unit_clock() {
  local us
  us=$(on_unit 'date +%s%6N' 2>"$tmp/clock.err") || return 1
  [[ $us =~ ^[0-9]{16,}$ ]] || {
    printf 'the clock answered no time in microseconds\n' >"$tmp/clock.err"
    return 1
  }
  printf '%s\n' "$us"
}

# unit_free WHEN AFTER stops the run unless the unit is free WHEN: GET /api/status answers paused
# true and active_session_id "", so nothing records and nothing starts to. AFTER says what the run
# did before it stops.
unit_free() {
  local when=$1 after=$2 status state paused active
  status=$(on_unit "curl -fsS --max-time 10 $api/api/status" 2>"$tmp/status.err") \
    || stop "cannot read whether the unit is free $when: GET /api/status failed: $(error_of "$tmp/status.err")"
  state=$(jq -r -s 'if length == 1 and (.[0] | type) == "object" and (.[0].paused | type) == "boolean"
      and (.[0].active_session_id | type) == "string" then .[0] | "\(.paused) \(.active_session_id)" else "" end' \
    <<<"$status" 2>/dev/null) || state=
  [[ -n $state ]] || stop "cannot read whether the unit is free $when: GET /api/status answered no paused and active_session_id"
  read -r paused active <<<"$state"
  if [[ $paused != true || -n $active ]]; then
    stop "the unit is not free $when: paused=$paused, active recorder session \"$active\"; $after"
  fi
  printf 'accept-person-reply: the unit is free %s: paused, no active recorder session\n' "$when"
}

# dispatch_read PATH FILE: GET PATH through dispatch api into FILE. A host configuration warning
# can come before the JSON on standard output (dispatch --help), so FILE holds the lines from the
# first one that opens an object; the caller reads it. On a failure it sets read_error and returns
# 1.
read_error=
dispatch_read() {
  local rc=0
  timeout 120 dispatch api --path "$1" >"$tmp/read.out" 2>"$tmp/read.err" </dev/null || rc=$?
  if ((rc != 0)); then
    read_error="dispatch api --path $1 failed (exit $rc): $(error_of "$tmp/read.err")"
    return 1
  fi
  sed -n '/^{/,$p' "$tmp/read.out" >"$2"
}

# The replies that the last read_thread counted: the ids of those by the voice's session, and how
# many others.
voice_replies=()
other_replies=0

# take_counts COUNTED: voice_replies and other_replies from a line "ok OTHERS [ID...]".
take_counts() {
  local fields
  read -r -a fields <<<"$1"
  other_replies=${fields[1]}
  voice_replies=("${fields[@]:2}")
}

# read_message_thread reads the person's message as a comment, with its whole thread, and counts
# the replies under it: those whose reply_to is the message. The thread lists the replies below a
# reply too, such as the voice's answer to a later post of the person's; those are no answer to the
# message. The voice is the message's recipient when its target, a mention's target or a
# delivery's target is session:<voice>. It returns 1 when it cannot read them, and 2 when the
# message is not a person's message to the voice; read_error says which.
read_message_thread() {
  local thread="$tmp/message.json" counted
  dispatch_read "/api/v2/comments/$message?session=$voice" "$thread" || return 1
  counted=$(jq -r -s --arg m "$message" --arg voice "$voice" '
    def by_voice: .author.kind == "session" and .author.id == $voice;
    if length != 1 then "unreadable" else .[0] end
    | if type != "object" or .id != $m or (.replies | type) != "array" then "unreadable"
    else ([.target, (.mentions | arrays | .[] | objects | .target), (.deliveries | arrays | .[] | objects | .target)]
        | map(strings) | unique) as $recipients
      | (if (.author | type) == "object" then .author.kind else null end) as $author
      | if $author != "user" then "author \($author)"
        elif ($recipients | index("session:\($voice)")) == null then "target \(if $recipients == [] then "none" else ($recipients | join(",")) end)"
        else [.replies[] | select(type == "object" and .reply_to == $m)] as $under
          | "ok \([$under[] | select(by_voice | not)] | length) \([$under[] | select(by_voice) | .id | tostring] | join(" "))"
        end
    end' "$thread" 2>/dev/null) || counted=unreadable
  case $counted in
    ok\ *) take_counts "$counted" ;;
    author\ *)
      read_error="message $message was not written by a person: its author is a ${counted#author }"
      return 2
      ;;
    "target none")
      read_error="message $message was not sent to the voice's session: it names no recipient"
      return 2
      ;;
    target\ *)
      read_error="message $message was not sent to the voice's session: its recipients are ${counted#target }"
      return 2
      ;;
    *)
      read_error="GET /api/v2/comments/$message?session=$voice answered no comment $message with a list of replies"
      return 1
      ;;
  esac
}

# read_comment_thread ID reads comment ID with its whole thread, and counts every reply in it. It
# returns 1 when it cannot read them; read_error says why.
read_comment_thread() {
  local thread="$tmp/comment.json" counted
  dispatch_read "/api/v2/comments/$1" "$thread" || return 1
  counted=$(jq -r -s --arg id "$1" --arg voice "$voice" '
    def by_voice: .author.kind == "session" and .author.id == $voice;
    if length != 1 then "unreadable" else .[0] end
    | if type == "object" and .id == $id and (.replies | type) == "array"
    then [.replies[] | select(type == "object")] as $replies
      | "ok \([$replies[] | select(by_voice | not)] | length) \([$replies[] | select(by_voice) | .id | tostring] | join(" "))"
    else "unreadable" end' "$thread" 2>/dev/null) || counted=unreadable
  if [[ $counted != ok\ * ]]; then
    read_error="GET /api/v2/comments/$1 answered no comment $1 with a list of replies"
    return 1
  fi
  take_counts "$counted"
}

# read_thread person | comment ID: read_message_thread, or read_comment_thread ID.
read_thread() {
  case $1 in
    person) read_message_thread ;;
    comment) read_comment_thread "$2" ;;
  esac
}

# wait_for_reply person | comment ID: reads the thread until a reply by the voice's session is in
# it, within --wait seconds; then, --settle seconds later, once more, so that a second answer to
# the same delivery shows too. It returns what read_thread returns.
wait_for_reply() {
  local poll rc
  for ((poll = 0; ; poll++)); do
    rc=0
    read_thread "$@" || rc=$?
    ((rc == 0)) || return "$rc"
    ((${#voice_replies[@]} == 0 && poll < polls)) || break
    sleep "$poll_seconds"
  done
  if ((${#voice_replies[@]} > 0 && settle_seconds > 0)); then
    sleep "$settle_seconds"
    rc=0
    read_thread "$@" || rc=$?
    return "$rc"
  fi
}

# replies_text: the last count, as "N replies by the voice's session (IDS) and K by other authors".
replies_text() {
  local n=${#voice_replies[@]} ids=
  ((n == 0)) || ids=" ($(
    IFS=,
    printf '%s' "${voice_replies[*]}"
  ))"
  printf '%d repl%s by the voice'\''s session%s and %d by other authors' "$n" "$([[ $n == 1 ]] && echo y || echo ies)" "$ids" "$other_replies"
}

# post_comment KEY FILE posts FILE as a comment on issue KEY and sets posted_id to its id, from
# the line "Posted comment <id>" that dispatch comment prints. On a failure it sets post_error and
# returns 1.
posted_id=
post_error=
post_comment() {
  local rc=0 ids
  timeout 120 dispatch comment --issue "$1" --body-file "$2" >"$tmp/post.out" 2>"$tmp/post.err" </dev/null || rc=$?
  if ((rc != 0)); then
    post_error="dispatch comment --issue $1 failed (exit $rc): $(error_of "$tmp/post.err"); a comment may have landed on $1"
    return 1
  fi
  mapfile -t ids < <(sed -nE 's/^Posted comment ([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})([^0-9a-f-].*)?$/\1/p' "$tmp/post.out")
  if ((${#ids[@]} != 1)); then
    post_error="dispatch comment --issue $1 printed ${#ids[@]} lines 'Posted comment <id>', not one, so the driver cannot follow what it posted"
    return 1
  fi
  posted_id=${ids[0]}
}

case_person() {
  local rc=0 reply answer
  wait_for_reply person || rc=$?
  if ((rc == 1)); then
    unknown_case "person: cannot read message $message with its replies: $read_error"
    return
  elif ((rc != 0)); then
    unknown_case "person: $read_error, so it cannot show the voice's answer to a person"
    return
  fi
  printf 'person: message %s: %s\n' "$message" "$(replies_text)"
  if ((${#voice_replies[@]} != 1)); then
    fail_case "person: message $message has $(replies_text), want 1 by the voice's session"
    return
  fi
  reply=${voice_replies[0]}
  if ! $inbox_confirmed; then
    printf 'person: ask the person who sent message %s to find the row of reply %s in their Dispatch Inbox. Type yes if they see it, no if they do not:\n' \
      "$message" "$reply"
    answer=
    read -r -t 900 answer || answer=
    case ${answer,,} in
      yes | y) ;;
      no | n)
        fail_case "person: the person who sent message $message does not see the row of reply $reply in their Inbox"
        return
        ;;
      *)
        unknown_case "person: no answer on standard input records whether the person sees the row of reply $reply in their Inbox; run again with --inbox-confirmed once they do"
        return
        ;;
    esac
  fi
  pass_case "person: message $message has one reply by the voice's session, $reply, and the person saw its row in their Inbox"
}

case_comment() {
  local n id
  for n in 1 2; do
    printf 'Acceptance check %d of 2 of deploy/pi/%s: [Ghost Wispr](dispatch://agent/%s) answers this comment once, in this thread, while nothing records.\n' \
      "$n" "$script_name" "$voice" >"$tmp/comment-$n.md"
    if ! post_comment "$issue" "$tmp/comment-$n.md"; then
      unknown_case "comment: $post_error"
      return
    fi
    id=$posted_id
    if ! wait_for_reply comment "$id"; then
      unknown_case "comment: cannot read comment $id with its replies: $read_error"
      return
    fi
    printf 'comment: comment %s on %s: %s\n' "$id" "$issue" "$(replies_text)"
    if ((${#voice_replies[@]} != 1)); then
      fail_case "comment: comment $id on $issue has $(replies_text), want 1 by the voice's session"
      return
    fi
  done
  pass_case "comment: 2 comments on $issue that link the voice's session, each answered once by it"
}

# read_journal AT: the journal of the service since the run's start. It sets journal_entries (the
# entries it read), journal_records (those that are lines of the service's logger), dropped (the
# lines that the voice's journal says it dropped, from unit time AT on), and followed_events (the
# event ids of the lines for an event that the voice only follows, from AT on: internal/voice,
# held.go). It returns 1 when it cannot read the journal; read_error says why.
journal_entries=0
journal_records=0
dropped=0
followed_events=()
read_journal() {
  local rc=0 lines
  on_unit "sudo -n journalctl _SYSTEMD_USER_UNIT=$service --since=@$((start_us / 1000000 - 1)) --no-pager --quiet --output=json" \
    >"$tmp/journal" 2>"$tmp/journal.err" || rc=$?
  if ((rc != 0)); then
    read_error="cannot read the journal of $service (exit $rc): $(error_of "$tmp/journal.err")"
    return 1
  fi
  # Each entry's MESSAGE is the JSON line of the service's logger (internal/logging), whose text is
  # its "message".
  jq -R -s -r --argjson at "$1" '
    [split("\n")[] | select(length > 0) | fromjson? | select(type == "object")] as $entries
    | [$entries[] | (.__REALTIME_TIMESTAMP | tonumber? // null) as $us
        | (.MESSAGE | if type == "string" then (fromjson? // null) else null end) as $line
        | select($us != null and ($line | type) == "object" and ($line.message | type) == "string")
        | {us: $us, message: $line.message}] as $records
    | [$records[] | select(.us >= $at) | .message] as $after
    | "\($entries | length) \($records | length) \([$after[] | capture("^voice: journal dropped (?<n>[0-9]+) lines$")? | .n | tonumber] | add // 0)",
      ($after[] | capture("^voice: message (?<event>.+) is a Dispatch event the voice only follows, so nobody is told that nobody heard it$")? | .event)
  ' "$tmp/journal" >"$tmp/journal.read" || {
    read_error="cannot read the entries of the journal of $service"
    return 1
  }
  mapfile -t lines <"$tmp/journal.read"
  read -r journal_entries journal_records dropped <<<"${lines[0]}"
  followed_events=("${lines[@]:1}")
}

case_followed() {
  local at id poll found=false events
  if ! at=$(unit_clock); then
    unknown_case "followed: cannot read the unit's clock before the comment: $(error_of "$tmp/clock.err")"
    return
  fi
  printf 'Acceptance check of deploy/pi/%s: this comment links no agent. Ghost Wispr follows this issue, so it logs this comment and answers nothing.\n' \
    "$script_name" >"$tmp/followed.md"
  if ! post_comment "$followed_issue" "$tmp/followed.md"; then
    unknown_case "followed: $post_error"
    return
  fi
  id=$posted_id
  printf 'followed: posted comment %s on %s, which links no agent\n' "$id" "$followed_issue"
  # The whole wait, as an answer that should not come needs as long to show as one that should.
  for ((poll = 0; poll <= polls; poll++)); do
    ((poll == 0)) || sleep "$poll_seconds"
    if ! $found; then
      if ! read_journal "$at"; then
        unknown_case "followed: $read_error"
        return
      fi
      ((${#followed_events[@]} == 0)) || found=true
    fi
    if ! read_comment_thread "$id"; then
      unknown_case "followed: cannot read comment $id with its replies: $read_error"
      return
    fi
    ((${#voice_replies[@]} == 0)) || break
  done
  if ((${#voice_replies[@]} > 0)); then
    fail_case "followed: comment $id on $followed_issue has $(
      IFS=,
      printf '%d repl%s by the voice'\''s session (%s)' "${#voice_replies[@]}" "$([[ ${#voice_replies[@]} == 1 ]] && echo y || echo ies)" "${voice_replies[*]}"
    ), want none"
    return
  fi
  if ((journal_entries == 0)); then
    unknown_case "followed: the journal of $service holds no line since the run's start, so it cannot show the followed line of comment $id"
    return
  fi
  if ((journal_records == 0)); then
    unknown_case "followed: none of the $journal_entries lines of the journal of $service since the run's start is a line of its logger, so they cannot show the followed line of comment $id"
    return
  fi
  if ((${#followed_events[@]} == 0)); then
    if ((dropped > 0)); then
      unknown_case "followed: comment $id on $followed_issue: no followed line after it, and the voice's journal dropped $dropped lines then"
    else
      fail_case "followed: comment $id on $followed_issue: no followed line after it in the $journal_entries lines of the journal since the run's start"
    fi
    return
  fi
  events=$(
    IFS=,
    printf '%s' "${followed_events[*]}"
  )
  if ((${#followed_events[@]} == 1)); then
    pass_case "followed: comment $id on $followed_issue: 1 followed line after it (event $events), 0 replies by the voice's session"
  else
    pass_case "followed: comment $id on $followed_issue: ${#followed_events[@]} followed lines after it (events $events), 0 replies by the voice's session"
  fi
}

# 1. The unit's clock at the run's start, and both revisions.
start_us=$(unit_clock) || stop "cannot read the unit's clock through $target: $(error_of "$tmp/clock.err")"
readonly start_us
printf 'accept-person-reply: the run starts at %s on the unit'\''s clock\n' "$(date -u -d "@$((start_us / 1000000))" +%FT%TZ)"
version=$(on_unit "curl -fsS --max-time 10 $api/api/version" 2>"$tmp/version.err") \
  || stop "cannot read GET /api/version on the unit: $(error_of "$tmp/version.err")"
unit_revision=$(jq -r 'if type == "object" and (.commit | type) == "string" then .commit else "" end' <<<"$version" 2>/dev/null) \
  || unit_revision=
[[ $unit_revision =~ ^[0-9a-f]{40}$ ]] || stop "GET /api/version on the unit answered no commit, so the run has no unit revision"
readonly unit_revision
printf 'accept-person-reply: unit revision %s\n' "$unit_revision"
driver_revision=$(git -C "$script_dir" rev-parse HEAD 2>"$tmp/git.err") \
  || stop "cannot read the driver revision, the HEAD of the checkout that holds $script_name: $(error_of "$tmp/git.err")"
readonly driver_revision
printf 'accept-person-reply: driver revision %s\n' "$driver_revision"
if [[ -n $(git -C "$script_dir" status --porcelain -- "$script_name" 2>/dev/null) ]]; then
  printf 'accept-person-reply: the driver differs from that commit: deploy/pi/%s has changes that no commit holds\n' "$script_name"
fi

# 2. Nothing records, before the run and after each case.
unit_free 'before the run' 'the driver changed nothing'
case_person
unit_free 'after the person case' 'the driver changed nothing'
case_comment
unit_free 'after the comment case' 'the driver stops here'
case_followed
unit_free 'after the followed case' 'so the cases give no result'

printf 'accept-person-reply: 3 cases: %d PASS, %d FAIL, %d UNKNOWN; unit revision %s, driver revision %s\n' \
  "$passed" "$failed" "$unknown" "$unit_revision" "$driver_revision"
if ((failed > 0)); then
  exit 1
fi
# Three passes, or no result: a case that recorded nothing has not passed.
((passed == 3)) || exit "$unknown_exit"
exit 0
