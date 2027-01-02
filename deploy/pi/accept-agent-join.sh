#!/usr/bin/env bash
# The check c-agent-joins: real agent sessions join a meeting that the unit records, each on a
# request sent through Dispatch, read its lines, and leave on a second request. The driver acts from
# outside the Pi: a person runs it on a tailnet device that has an authenticated `dispatch` CLI and
# `gh`, from the root of a Ghost Wispr checkout at the driver revision, and it reaches the unit
# through Tailscale SSH as ghost-wispr, on the socket of the device's own tailscaled (--socket, or
# GHOST_WISPR_TAILSCALE_SOCKET). It reads the unit's API on the Pi's loopback and the unit's journal
# there, and prints counts, ids and times, never a word of the meeting.
#
#   deploy/pi/accept-agent-join.sh --runs N [--agents FILE] [--socket PATH] [--window SECONDS]
#   deploy/pi/accept-agent-join.sh --tell-agent SESSION [--socket PATH] [--window SECONDS]
#
# FILE (or GHOST_WISPR_JOIN_AGENTS) is a JSON object that names what the check uses:
#
#   {"catalog": {"repo": "OWNER/REPO", "path": "PATH", "plugin": "ghost-wispr", "pin": "SHA"},
#    "agents": [{"session": "ID", "group": "NAME", "exec": ["COMMAND", "ARG", ...]}, ...],
#    "control": {"session": "ID", "exec": ["COMMAND", ...]}}
#
# catalog is the plugin catalog that installs the skill, the path of its catalog file, the skill's
# plugin in it, and the commit of sjawhar/ghost-wispr the catalog must pin. agents are the nine
# agent sessions, three in each of three groups (the places the sessions run), each by its Dispatch
# session id, which is its Envoy session id, the reader id the unit logs. control is one agent
# session without the skill. exec runs one shell command in that agent session's own environment,
# the environment and working directory of the session's own process: the driver appends the
# command as one more argument. A plain ssh login to where the session runs is not that: it reads
# the login's environment, so preconditions 1 and 2 would read another environment than the
# session's.
#
# With --runs N the driver first names both revisions: the driver's, the checkout's HEAD, with no
# change under deploy/pi; and the unit's, the commit /api/version gives. Then it reads four
# preconditions, prints each, and refuses to go on if one fails:
#   1. each agent session, and the control session, prints the unit's address, https://PI_HOST, in
#      GHOST_WISPR_HOST;
#   2. the catalog pins the plugin at the pin commit; each agent session started after the commit
#      that pinned it, from the time its id carries (a version 7 UUID); and each lists the skill in
#      `omp skill list`, and the control session does not;
#   3. the unit runs a commit that holds the driver revision (fetch first, so the checkout has it);
#   4. the unit records a meeting that is not a test session, and its list of joined agents
#      (GET /api/sessions/ID/joined-agents) answers.
# Each agent session must be live in Dispatch's list, not a reviewer (a reviewer's own rules forbid
# the Envoy message a join needs), and not in the meeting's list already.
#
# Then its control in both directions. First its own test Envoy session, ghost-wispr agent-probe on
# the unit as the unit runs it, sends the voice JOIN; it must be in the list, and once the driver
# reads one range as that session (reader=<its id>), the unit's journal must show that read; it then
# sends LEAVE, and the list must drop it. If any part fails, the check stops. Then the control
# session gets the join request: for the whole window, neither the list nor the journal may show it,
# while the journal must show a read the driver makes as its own marker reader, so a journal read
# that saw nothing of the window cannot pass.
#
# Each of the N runs sends each of the nine sessions "Join Ghost Wispr, we're doing stuff" through
# Dispatch (steer where the session advertises it, else aside). Within the window each must be in
# the list of agents that still listen (a row with no left_at: the list keeps the rows of agents that
# left), and the journal must hold a segments read of the meeting with its session id as the reader.
# Then each gets "Leave Ghost Wispr", and each that joined must drop from the list of agents that
# still listen. The meeting must stay the one the run began in: a meeting that ends during the
# controls or the runs, or between two runs, stops the driver as UNKNOWN.
#
# --tell-agent SESSION is the tell_agent part, run once with a person at the unit: the person asks
# the voice to have that agent join, and the agent must be in the list within the window; the driver
# then sends it the leave request, and the list must drop it.
#
# The window is 600 s unless --window says otherwise: it covers a Dispatch delivery, an agent's turn,
# the unit's pointer interval and the agent's read.
#
# Exit status: 0 all passed, 1 a check failed or the driver refused to start, 2 UNKNOWN, 130
# interrupted.
set -uo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
repo_root="$(cd -- "$script_dir/../.." && pwd)"
readonly repo_root

readonly join_text="Join Ghost Wispr, we're doing stuff"
readonly leave_text='Leave Ghost Wispr'
readonly skill=ghost-wispr
readonly api=http://127.0.0.1:8080
readonly unit=ghost-wispr.service
# The check's agent sessions: three groups of three.
readonly groups_wanted=3 per_group=3
readonly uuid_re='^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
# A recorder session id as the unit takes it (storage.ValidSessionID), and a reader id the driver
# puts in a URL.
readonly session_re='^[A-Za-z0-9_-]+$'
readonly reader_re='^[A-Za-z0-9._~-]+$'

usage() {
  cat <<'EOF'
usage: deploy/pi/accept-agent-join.sh --runs N [--agents FILE] [--socket PATH] [--window SECONDS]
       deploy/pi/accept-agent-join.sh --tell-agent SESSION [--socket PATH] [--window SECONDS]
The header of this file says what the check does and what FILE holds.
EOF
}

# Each verdict line goes to the driver's own standard output (out_fd), also from a function whose
# output a caller redirects to a file, so that a FAIL, UNKNOWN or REFUSED line is never lost.
exec {out_fd}>&1
pass() { printf 'PASS: %s\n' "$*" >&"$out_fd"; }
note() { printf 'NOTE: %s\n' "$*" >&"$out_fd"; }
# check_failed: a FAIL that lets the driver read on; the exit status says it.
failed=false
check_failed() {
  printf 'FAIL: %s\n' "$*" >&"$out_fd"
  failed=true
}
fail() {
  printf 'FAIL: %s\n' "$*" >&"$out_fd"
  exit 1
}
unknown() {
  printf 'UNKNOWN: %s\n' "$*" >&"$out_fd"
  exit 2
}
refuse() {
  printf 'REFUSED: %s\n' "$*" >&"$out_fd"
  exit 1
}
usage_error() {
  printf 'REFUSED: %s\n' "$1" >&"$out_fd"
  usage >&"$out_fd"
  exit 1
}

whole_number() { [[ $1 =~ ^[0-9]+$ ]]; }

runs='' tell='' window=600
agents_file=${GHOST_WISPR_JOIN_AGENTS:-}
socket=${GHOST_WISPR_TAILSCALE_SOCKET:-}
while (($# > 0)); do
  case $1 in
    --runs | --agents | --socket | --window | --tell-agent)
      (($# >= 2)) || usage_error "$1 takes a value"
      case $1 in
        --runs) runs=$2 ;;
        --agents) agents_file=$2 ;;
        --socket) socket=$2 ;;
        --window) window=$2 ;;
        --tell-agent) tell=$2 ;;
      esac
      shift 2
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    *) usage_error "unknown argument: $1" ;;
  esac
done
if [[ -n $runs && -n $tell ]] || [[ -z $runs && -z $tell ]]; then
  usage_error 'give --runs N or --tell-agent SESSION, one of the two'
fi
[[ -z $runs ]] || { whole_number "$runs" && ((runs >= 1)); } || usage_error '--runs takes a whole number, 1 or more'
{ whole_number "$window" && ((window >= 1)); } || usage_error '--window takes a whole number of seconds, 1 or more'
[[ -z $tell || $tell =~ $uuid_re ]] || usage_error "--tell-agent takes a session id, a UUID: $tell"
[[ -n $socket ]] || usage_error "no socket of the device's tailscaled: give --socket PATH or GHOST_WISPR_TAILSCALE_SOCKET"
poll_s=${GHOST_WISPR_JOIN_POLL_S:-5}
[[ $poll_s =~ ^[0-9]+(\.[0-9]+)?$ ]] || usage_error "GHOST_WISPR_JOIN_POLL_S is not a number of seconds: $poll_s"

needed=(tailscale jq dispatch git base64 timeout)
[[ -z $runs ]] || needed+=(gh)
for command in "${needed[@]}"; do
  command -v "$command" >/dev/null || refuse "missing required command: $command"
done

# The Pi's deployment settings (PI_HOST); GHOST_WISPR_PI_ENV names another file, as the tests do.
pi_env=${GHOST_WISPR_PI_ENV:-$script_dir/files/pi.env}
# shellcheck source=files/pi.env
source "$pi_env" || refuse "cannot read $pi_env"
[[ -n ${PI_HOST:-} ]] || refuse "$pi_env names no PI_HOST"
readonly pi_login="ghost-wispr@$PI_HOST"
readonly unit_address="https://$PI_HOST"

work=$(mktemp -d) || refuse 'cannot make a scratch directory'
readonly work

# ---- the agents file ----

declare -A group_of=() exec_json=() delivery=() title=()
agents=()
control=''
catalog_repo='' catalog_path='' catalog_plugin='' catalog_pin=''
read_agents_file() {
  local line session group count
  [[ -n $agents_file ]] || usage_error 'no agents file: give --agents FILE or GHOST_WISPR_JOIN_AGENTS'
  jq -e 'type == "object"' "$agents_file" >/dev/null 2>&1 || refuse "the agents file $agents_file is not a JSON object"
  catalog_repo=$(jq -r '.catalog.repo // empty | strings' "$agents_file")
  catalog_path=$(jq -r '.catalog.path // empty | strings' "$agents_file")
  catalog_plugin=$(jq -r '.catalog.plugin // empty | strings' "$agents_file")
  catalog_pin=$(jq -r '.catalog.pin // empty | strings' "$agents_file")
  [[ $catalog_repo =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || refuse "the agents file names no catalog repo OWNER/REPO: ${catalog_repo:-none}"
  [[ $catalog_path =~ ^[A-Za-z0-9_.][A-Za-z0-9_./-]*$ && $catalog_path != *..* ]] || refuse "the agents file names no catalog path: ${catalog_path:-none}"
  [[ $catalog_plugin =~ ^[A-Za-z0-9_.-]+$ ]] || refuse "the agents file names no catalog plugin: ${catalog_plugin:-none}"
  [[ $catalog_pin =~ ^[0-9a-f]{40}$ ]] || refuse "the agents file's catalog pin is not a full commit: ${catalog_pin:-none}"
  while IFS=$'\t' read -r session group; do
    [[ $session =~ $uuid_re ]] || refuse "the agents file names an agent session that is not a session id: $session"
    [[ -z ${group_of[$session]+set} ]] || refuse "the agents file names agent session $session twice"
    [[ $group =~ ^[A-Za-z0-9_.-]+$ ]] || refuse "the agents file gives agent session $session no group"
    group_of[$session]=$group
    agents+=("$session")
  done < <(jq -r '.agents // [] | .[] | [(.session // "" | tostring), (.group // "" | tostring)] | @tsv' "$agents_file")
  ((${#agents[@]} == groups_wanted * per_group)) \
    || refuse "the agents file names ${#agents[@]} agent sessions; the check takes $((groups_wanted * per_group)), $per_group in each of $groups_wanted groups"
  while read -r count group; do
    ((count == per_group)) || refuse "the agents file puts $count agent sessions in group $group; the check takes $per_group in each of $groups_wanted groups"
  done < <(printf '%s\n' "${group_of[@]}" | sort | uniq -c)
  count=$(printf '%s\n' "${group_of[@]}" | sort -u | wc -l)
  ((count == groups_wanted)) || refuse "the agents file names $count groups; the check takes $groups_wanted"
  control=$(jq -r '.control.session // empty | strings' "$agents_file")
  [[ $control =~ $uuid_re ]] || refuse "the agents file names no control session id: ${control:-none}"
  [[ -z ${group_of[$control]+set} ]] || refuse "the agents file names the control session $control among the nine"
  for session in "${agents[@]}" "$control"; do
    line=$(jq -c --arg s "$session" '[.agents[]?, .control] | map(select(.session == $s)) | first | .exec' "$agents_file")
    jq -e 'type == "array" and length > 0 and all(.[]; type == "string" and length > 0)' >/dev/null <<<"$line" \
      || refuse "the agents file gives agent session $session no exec command (a list of strings)"
    exec_json[$session]=$line
  done
}

# agent_exec SESSION COMMAND: run COMMAND in agent session SESSION's environment, its exec command
# with COMMAND as one more argument, with no input; at most 120 s.
agent_exec() {
  local -a command=()
  mapfile -d '' -t command < <(jq -j '.[] | . + "\u0000"' <<<"${exec_json[$1]}")
  timeout 120 "${command[@]}" "$2" </dev/null
}

# ---- Dispatch ----

agents_json=
read_dispatch_agents() {
  local out
  out=$(dispatch api --path /api/v1/agents 2>"$work/dispatch.err") \
    || unknown "cannot read Dispatch's list of agent sessions: $(tail -n 1 "$work/dispatch.err")"
  # A host configuration warning can come before the JSON.
  agents_json=$(sed -n '/^\[/,$p' <<<"$out")
  jq -e 'type == "array"' >/dev/null 2>&1 <<<"$agents_json" \
    || unknown "Dispatch's list of agent sessions is not a JSON array"
}

# check_dispatch_agent SESSION: the session is live in Dispatch's list and no reviewer, and it
# advertises a delivery the driver sends in; sets title and delivery.
check_dispatch_agent() {
  local record capabilities
  record=$(jq -c --arg s "$1" 'map(select(.session_id == $s)) | first // empty' <<<"$agents_json")
  [[ -n $record ]] || refuse "agent session $1 is not in Dispatch's list of agent sessions"
  [[ $(jq -r '.state // ""' <<<"$record") == live ]] \
    || refuse "agent session $1 is $(jq -r '.state // "of no state"' <<<"$record") in Dispatch, not live"
  if jq -e '([.title // ""] + (.roles // [])) | map(test("reviewer"; "i")) | any' >/dev/null <<<"$record"; then
    refuse "agent session $1 is a reviewer ($(jq -r '.title // ""' <<<"$record")), whose own rules forbid the Envoy message a join needs"
  fi
  capabilities=$(jq -r '.capabilities // [] | join(" ")' <<<"$record")
  case " $capabilities " in
    *' steer '*) delivery[$1]=steer ;;
    *' aside '*) delivery[$1]=aside ;;
    *) refuse "agent session $1 advertises neither steer nor aside (${capabilities:-nothing}), so Dispatch cannot send it a request" ;;
  esac
  title[$1]=$(jq -r '.title // ""' <<<"$record")
}

# send_to SESSION TEXT: Dispatch sends TEXT to agent session SESSION in its own conversation.
# shellcheck disable=SC2329 # cleanup calls it.
declare -A asked=()
send_to() {
  local out id
  out=$(dispatch send-to-agent --session "$1" --body "$2" --delivery "${delivery[$1]}" 2>"$work/send.err") \
    || unknown "Dispatch did not send agent session $1 \"$2\": $(tail -n 1 "$work/send.err")"
  id=$(jq -r '.id // .message_id // empty' <<<"$out" 2>/dev/null) || id=
  note "sent $1 \"$2\" through Dispatch (${delivery[$1]}${id:+, message $id})"
  if [[ $2 == "$join_text" ]]; then asked[$1]=1; else unset 'asked[$1]'; fi
}

# ---- the unit ----

# pi_run COMMAND: run COMMAND on the Pi as ghost-wispr, with no input.
pi_run() {
  timeout 120 tailscale --socket="$socket" ssh "$pi_login" "$1" </dev/null
}

# pi_bash SCRIPT ARGS...: the command that runs the bash script SCRIPT on the Pi with ARGS, each one
# plain word.
pi_bash() {
  local encoded
  encoded=$(printf '%s' "$1" | base64 -w0)
  shift
  # shellcheck disable=SC2016 # The Pi's shell expands the command substitution.
  printf 'bash -c "$(printf %%s %s | base64 -d)" _ %s' "$encoded" "$*"
}

# pi_get PATH: GET the unit's PATH on the Pi; sets http_code (000 when nothing answered) and
# http_body.
http_code='' http_body=''
pi_get() {
  local out
  http_code=000 http_body=
  out=$(pi_run "curl -sS --max-time 10 -w '\\n%{http_code}' '$api$1'" 2>"$work/pi.err") || return 0
  [[ $out == *$'\n'* ]] || return 0
  http_code=${out##*$'\n'}
  http_body=${out%$'\n'*}
  [[ $http_code =~ ^[0-9]{3}$ ]] || http_code=000
}

# pi_read_range SESSION READER: read the lines of recorder session SESSION from 0 to the unit's
# now, as READER, to a discard on the Pi; prints the status code.
pi_read_range() {
  local code
  code=$(pi_run "curl -sS --max-time 10 -o /dev/null -w '%{http_code}' '$api/api/sessions/$1/segments?since=0&until='\"\$(date +%s%3N)\"'&reader=$2'" 2>"$work/pi.err") || code=000
  printf '%s\n' "${code:-000}"
}

# pi_now: the Pi's clock, in Unix seconds, in pi_now_s. It sets a variable and prints nothing, so
# that its UNKNOWN stops the driver: in a command substitution, the exit would end only the subshell.
pi_now_s=''
pi_now() {
  pi_now_s=
  if ! pi_now_s=$(pi_run 'date +%s' 2>"$work/pi.err") || ! whole_number "$pi_now_s"; then
    unknown "cannot read the Pi's clock over Tailscale SSH as $pi_login: $(tail -n 1 "$work/pi.err")"
  fi
}

# The Pi's side of a journal read: the unit's lines since @SECONDS that hold "segments read", so the
# rest of the unit's log does not cross the network. It fails when journalctl fails; grep finding
# nothing is no failure.
read -r -d '' journal_script <<'EOF'
set -u
sudo -n journalctl "_SYSTEMD_USER_UNIT=$1" -o cat --no-pager --since "@$2" | grep -F '"segments read"'
codes=("${PIPESTATUS[@]}")
((codes[0] == 0)) || exit "${codes[0]}"
((codes[1] <= 1)) || exit "${codes[1]}"
EOF
readonly journal_script

# journal_reads SINCE: each segments read the unit's journal holds since SINCE (Unix seconds), as
# "READER<TAB>SESSION"; UNKNOWN when the journal cannot be read.
journal_reads() {
  local out
  out=$(pi_run "$(pi_bash "$journal_script" "$unit" "$1")" 2>"$work/journal.err") \
    || unknown "cannot read the journal of $unit on the Pi (sudo -n journalctl): $(tail -n 1 "$work/journal.err")"
  jq -Rr 'fromjson? | select(type == "object" and .message == "segments read")
    | [(.reader // "" | tostring), (.session_id // "" | tostring)] | @tsv' <<<"$out"
}

# read_status: the recorder session the unit records, in recording ("" when none).
recording=''
read_status() {
  pi_get /api/status
  [[ $http_code == 200 ]] || unknown "cannot read GET /api/status on the Pi ($http_code): $(tail -n 1 "$work/pi.err")"
  recording=$(jq -r '.active_session_id | strings' <<<"$http_body" 2>/dev/null) \
    || unknown 'GET /api/status gives no active_session_id'
}

# read_meeting: the unit records a meeting that is not a test session; its id in meeting.
meeting=''
read_meeting() {
  local flag
  read_status
  [[ -n $recording ]] || refuse 'the unit records no meeting (GET /api/status names no active session): the check runs while it records a meeting that is not a test session'
  [[ $recording =~ $session_re ]] || unknown "GET /api/status names an active session that is no session id: $recording"
  # GET /api/sessions/ID answers the session and all its lines, so jq on the Pi keeps only the
  # session's test flag, and no word of the meeting leaves the Pi.
  flag=$(pi_run "curl -fsS --max-time 10 '$api/api/sessions/$recording' | jq -c '{test_session: .session.test_session}'" 2>"$work/pi.err") || flag=
  case $(jq -r '.test_session' <<<"$flag" 2>/dev/null) in
    false) ;;
    true) refuse "the unit records $recording, a test session: the check runs while it records a meeting that is not a test session" ;;
    *) unknown "GET /api/sessions/$recording on the Pi does not say whether it is a test session: $(tail -n 1 "$work/pi.err")" ;;
  esac
  meeting=$recording
}

# read_listening: the agents the unit lists as still listening to the meeting (no left_at), one a
# line in $work/listening; returns 1 with list_error set when the list cannot be read.
list_error=''
read_listening() {
  pi_get "/api/sessions/$meeting/joined-agents"
  if [[ $http_code != 200 ]]; then
    list_error="GET /api/sessions/$meeting/joined-agents answered $http_code"
    return 1
  fi
  jq -r 'if type == "array" then .[] | select(.left_at == null) | .agent | tostring else error("not a list") end' \
    <<<"$http_body" >"$work/listening" 2>/dev/null || {
    list_error="GET /api/sessions/$meeting/joined-agents gave no list"
    return 1
  }
}
listening() { grep -Fxq -- "$1" "$work/listening"; }

# same_meeting WHAT: UNKNOWN unless the unit still records the meeting.
same_meeting() {
  read_status
  [[ $recording == "$meeting" ]] \
    || unknown "$1: the unit records ${recording:-nothing} now, not $meeting: the meeting ended, so the joins that follow are not the ones asked for"
}

# ---- the control's test Envoy session ----

# The Pi's side of the test Envoy session: it reads the voice's Envoy session from the database the
# unit holds open, prints it, and runs ghost-wispr agent-probe --listen as the unit runs its binary,
# with its main process's environment (/proc/PID/environ), in its directory. The probe sends each
# line of its input to the voice and prints one JSON line a step. An error is a JSON line too.
read -r -d '' probe_script <<'EOF'
set -u
wait_s=$1
deploy_dir=${GHOST_WISPR_DEPLOY_DIR:-/opt/ghost-wispr}
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
say() {
  printf '{"step":"error","error":"%s"}\n' "$1"
  exit 1
}
pid=$(systemctl --user show --property=MainPID --value ghost-wispr.service </dev/null) \
  || say 'cannot read the main process of ghost-wispr.service'
[[ $pid =~ ^[0-9]+$ ]] && ((pid > 0)) || say 'ghost-wispr.service runs no main process'
db=
for fd in /proc/"$pid"/fd/*; do
  target=$(readlink -- "$fd" 2>/dev/null) || continue
  case $target in
    *.db)
      [[ -z $db || $db == "$target" ]] || say 'ghost-wispr.service holds two databases open'
      db=$target
      ;;
  esac
done
[[ -n $db ]] || say 'ghost-wispr.service holds no database open'
voice=$(python3 - "$db" <<'PY'
import pathlib
import sqlite3
import sys

connection = sqlite3.connect(pathlib.Path(sys.argv[1]).as_uri() + "?mode=ro", uri=True, timeout=10)
row = connection.execute("SELECT value FROM app_state WHERE key = 'voice_envoy_session_id'").fetchone()
print("" if row is None else row[0])
PY
) || say 'cannot read app_state in the database of ghost-wispr.service'
[[ $voice =~ ^[A-Za-z0-9._~-]+$ ]] || say 'the unit keeps no Envoy session of its voice (voice_envoy_session_id)'
printf '{"step":"voice","session":"%s"}\n' "$voice"
read -r -d '' exec_py <<'PY'
import os
import signal
import sys

pid, directory, argv = sys.argv[1], sys.argv[2], sys.argv[3:]
env = {}
try:
    with open("/proc/%s/environ" % pid, "rb") as f:
        data = f.read()
except OSError:
    data = b""
for entry in data.split(b"\0"):
    name, sep, value = entry.partition(b"=")
    if sep and name:
        env[name] = value
if not env:
    print('{"step":"error","error":"cannot read the environment of the unit\'s main process"}', flush=True)
    sys.exit(1)
for sig in (signal.SIGPIPE, signal.SIGXFSZ):
    signal.signal(sig, signal.SIG_DFL)
os.chdir(directory)
os.execve(argv[0], argv, env)
PY
exec python3 -c "$exec_py" "$pid" "$deploy_dir" "$deploy_dir/ghost-wispr" agent-probe --listen --tell-to "$voice" --wait "$wait_s"
EOF
readonly probe_script

probe_pid='' probe_in='' probe_out='' probe_session='' probe_joined=false
# start_probe: the test Envoy session, on the Pi, until the driver closes its input.
start_probe() {
  local command
  command=$(pi_bash "$probe_script" $((window * 4 + 600)))
  coproc PROBE { tailscale --socket="$socket" ssh "$pi_login" "$command" 2>"$work/probe.err"; }
  # shellcheck disable=SC2153 # coproc sets PROBE_PID.
  probe_pid=$PROBE_PID
  probe_out=${PROBE[0]}
  probe_in=${PROBE[1]}
}

# probe_line STEP SECONDS: the next line the test Envoy session printed, which must be STEP, in
# probe_json. A received line, which the probe prints for each message its session gets (after the
# JOIN, the voice's pointers), comes between the others at any time, so it is passed over.
probe_json=''
probe_line() {
  local line step left deadline=$((SECONDS + $2))
  while :; do
    left=$((deadline - SECONDS))
    if ((left <= 0)) || ! IFS= read -r -t "$left" -u "$probe_out" line; then
      fail "control: the test Envoy session printed no $1 line within $2 s ($(tail -n 1 "$work/probe.err" 2>/dev/null)); the check stops"
    fi
    step=$(jq -r '.step // empty' <<<"$line" 2>/dev/null)
    [[ $step == received ]] || break
  done
  [[ $step != error ]] || unknown "control: on the Pi, $(jq -r '.error' <<<"$line")"
  [[ $step == "$1" ]] || fail "control: the test Envoy session printed a $step line, not $1; the check stops"
  probe_json=$line
}

# probe_send TEXT: the test Envoy session sends the voice TEXT.
probe_send() {
  printf '%s\n' "$1" >&"$probe_in" || fail "control: the test Envoy session took no $1 to send; the check stops"
  probe_line told 60
}

stop_probe() {
  [[ -n $probe_pid ]] || return 0
  if [[ $probe_joined == true && -n $probe_in ]]; then
    { printf 'LEAVE\n' >&"$probe_in"; } 2>/dev/null && note "the test Envoy session $probe_session sent LEAVE as the driver stopped"
  fi
  [[ -z $probe_in ]] || exec {probe_in}>&- 2>/dev/null
  probe_in=''
  local i
  for ((i = 0; i < 50; i++)); do
    kill -0 "$probe_pid" 2>/dev/null || break
    sleep 0.1
  done
  kill "$probe_pid" 2>/dev/null
  wait "$probe_pid" 2>/dev/null
  probe_pid=''
}

# shellcheck disable=SC2329 # The EXIT trap calls it.
cleanup() {
  local session
  stop_probe
  for session in "${!asked[@]}"; do
    dispatch send-to-agent --session "$session" --body "$leave_text" --delivery "${delivery[$session]}" >/dev/null 2>&1 \
      && note "sent $session \"$leave_text\" as the driver stopped"
  done
  rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# wait_until WHAT TEST: run TEST every poll until it succeeds or the window ends; returns 1 at the
# window's end.
wait_until() {
  local deadline=$((SECONDS + window))
  while :; do
    "$2" && return 0
    ((SECONDS < deadline)) || return 1
    sleep "$poll_s"
  done
}

# Each poll of the control first reads that the meeting still records: one that ended says nothing
# of the test Envoy session's join, read or leave, so the driver stops as UNKNOWN.
# shellcheck disable=SC2329 # wait_until calls it.
probe_listed() {
  same_meeting control
  read_listening || unknown "control: $list_error"
  listening "$probe_session"
}
# shellcheck disable=SC2329 # wait_until calls it.
probe_gone() {
  same_meeting control
  read_listening || unknown "control: $list_error"
  ! listening "$probe_session"
}
# shellcheck disable=SC2329 # wait_until calls it.
probe_read_logged() {
  same_meeting control
  journal_reads "$control_since" >"$work/reads" || return 1
  grep -Fxq -- "$probe_session"$'\t'"$meeting" "$work/reads"
}

control_since=''
run_control() {
  local started code
  pi_now
  control_since=$pi_now_s
  start_probe
  probe_line voice 60
  probe_line registered 60
  probe_session=$(jq -r '.session // empty' <<<"$probe_json")
  [[ $probe_session =~ $reader_re ]] || fail "control: the test Envoy session registered with no session id; the check stops"
  pass "control: the test Envoy session $probe_session registered with the Envoy hub on the unit's own client"
  started=$SECONDS
  probe_send JOIN
  probe_joined=true
  wait_until 'the test session in the list' probe_listed \
    || fail "control: the test Envoy session $probe_session sent the voice JOIN and is not in the list of agents that listen to $meeting within $window s; the check stops"
  pass "control: the test Envoy session $probe_session is in the list of agents that listen to $meeting, $((SECONDS - started)) s after its JOIN"
  code=$(pi_read_range "$meeting" "$probe_session")
  [[ $code == 200 ]] || fail "control: the read of a range of $meeting as $probe_session answered $code; the check stops"
  wait_until 'the test session read in the log' probe_read_logged \
    || fail "control: the driver read a range of $meeting as $probe_session, and the unit's journal shows no such segments read within $window s; the check stops"
  pass "control: the log shows the test Envoy session $probe_session read a range of $meeting as the reader"
  started=$SECONDS
  probe_send LEAVE
  wait_until 'the test session gone' probe_gone \
    || fail "control: the test Envoy session $probe_session sent the voice LEAVE and is still in the list of agents that listen $window s later; the check stops"
  probe_joined=false
  pass "control: the test Envoy session $probe_session left the list of agents that listen, $((SECONDS - started)) s after its LEAVE"
  stop_probe
}

# run_negative_control: the agent session without the skill gets the join request; for the whole
# window neither the list nor the journal may show it, and the journal must show the driver's
# marker read of the same window.
run_negative_control() {
  local since marker code joined=false read=false marked=false deadline last=false reader session
  pi_now
  since=$pi_now_s
  send_to "$control" "$join_text"
  marker="accept-agent-join-marker-$(date +%s)-$$"
  code=$(pi_read_range "$meeting" "$marker")
  [[ $code == 200 ]] || unknown "negative control: the driver's marker read of a range of $meeting answered $code"
  # The reads repeat until one starts after the window's end, so the last read sees the whole window
  # however long each read takes, and there are at least two.
  deadline=$((SECONDS + window))
  while :; do
    ((SECONDS < deadline)) || last=true
    same_meeting 'negative control'
    read_listening || unknown "negative control: $list_error"
    listening "$control" && joined=true
    journal_reads "$since" >"$work/reads"
    while IFS=$'\t' read -r reader session; do
      [[ $reader == "$control" ]] && read=true
      [[ $reader == "$marker" && $session == "$meeting" ]] && marked=true
    done <"$work/reads"
    [[ $last == false ]] || break
    sleep "$poll_s"
  done
  # The list and a read by the control are judged first: each is a FAIL whatever the journal showed.
  # Only the log's lack of a read needs the marker, which shows the journal's read saw the window.
  if [[ $joined == true ]]; then
    fail "negative control: $control, which lacks the skill, was in the list of agents that listen to $meeting after the join request: the list does not tell an agent with the skill from one without; the check stops"
  fi
  if [[ $read == true ]]; then
    fail "negative control: $control, which lacks the skill, read a range as the reader after the join request: the log does not tell an agent with the skill from one without; the check stops"
  fi
  [[ $marked == true ]] \
    || unknown "negative control: the unit's journal since the join request shows no read by the driver's marker $marker, so the read of the journal saw nothing of the window"
  pass "negative control: $control, which lacks the skill, is not in the list of agents that listen to $meeting for the $window s after the join request"
  pass "negative control: the log holds no read by $control, and it shows the driver's marker read"
  send_to "$control" "$leave_text"
}

# ---- the preconditions ----

driver_rev='' unit_rev=''
read_revisions() {
  pi_get /api/version
  [[ $http_code == 200 ]] || unknown "cannot read GET /api/version on the Pi over Tailscale SSH as $pi_login ($http_code): $(tail -n 1 "$work/pi.err")"
  unit_rev=$(jq -r '.commit // empty | strings' <<<"$http_body" 2>/dev/null)
  [[ $unit_rev =~ ^[0-9a-f]{40}$ ]] || unknown "GET /api/version names no commit the unit runs (${unit_rev:-none})"
  driver_rev=$(git -C "$repo_root" rev-parse --verify HEAD 2>/dev/null) || unknown "cannot read the driver revision, the HEAD of $repo_root"
  [[ -z $(git -C "$repo_root" status --porcelain --untracked-files=no -- deploy/pi 2>/dev/null) ]] \
    || unknown "deploy/pi in $repo_root has changes to the driver revision $driver_rev, so the driver is not that commit"
  printf 'REVISIONS: driver %s unit %s\n' "$driver_rev" "$unit_rev"
}

precondition_failed=false
precondition_fails() {
  check_failed "precondition: $*"
  precondition_failed=true
}

# uuid_ms ID: prints the Unix ms a version 7 UUID carries; returns 1 for another UUID.
uuid_ms() {
  [[ ${1:14:1} == 7 ]] || return 1
  printf '%s\n' "$((16#${1:0:8}${1:9:4}))"
}

# catalog_pin_at REF: the commit of the plugin the catalog file pins at REF.
catalog_pin_at() {
  gh api "repos/$catalog_repo/contents/$catalog_path?ref=$1" --jq .content 2>"$work/gh.err" | base64 -d 2>/dev/null \
    | jq -r --arg p "$catalog_plugin" '[.plugins[]? | select(.name == $p) | .source.sha // empty] | first // empty'
}

pinned_ms=''
read_catalog() {
  local commits count i sha date pin current='' since=''
  commits=$(gh api "repos/$catalog_repo/commits?path=$catalog_path&per_page=100" 2>"$work/gh.err") \
    || unknown "cannot read the history of the catalog file $catalog_repo:$catalog_path: $(tail -n 1 "$work/gh.err")"
  count=$(jq -r 'if type == "array" then length else error("no list") end' <<<"$commits" 2>/dev/null) \
    || unknown "the history of the catalog file $catalog_repo:$catalog_path is not a list"
  ((count > 0)) || unknown "the catalog file $catalog_repo:$catalog_path has no history"
  for ((i = 0; i < count; i++)); do
    sha=$(jq -r ".[$i].sha // empty" <<<"$commits")
    date=$(jq -r ".[$i].commit.committer.date // empty" <<<"$commits")
    [[ $sha =~ ^[0-9a-f]{40}$ && -n $date ]] || unknown "the history of $catalog_repo:$catalog_path gives commit $i no sha or date"
    pin=$(catalog_pin_at "$sha") || pin=
    [[ -n $pin ]] || unknown "cannot read which commit the catalog $catalog_repo pins $catalog_plugin at, at $sha: $(tail -n 1 "$work/gh.err" 2>/dev/null)"
    ((i > 0)) || current=$pin
    [[ $pin == "$catalog_pin" ]] || break
    since=$date
  done
  if [[ $current != "$catalog_pin" ]]; then
    precondition_fails "the catalog $catalog_repo pins $catalog_plugin at $current, not $catalog_pin"
    return
  fi
  ((i < count || count < 100)) \
    || unknown "the catalog $catalog_repo pins $catalog_plugin at $catalog_pin in each of the 100 commits the driver read, so it cannot read when the pin moved"
  pinned_ms=$(($(date -d "$since" +%s) * 1000)) || unknown "cannot read the time $since"
  pass "precondition: the catalog $catalog_repo pins $catalog_plugin at $catalog_pin, since $since"
}

# check_host SESSION NAME: agent session SESSION, named NAME in the lines, prints the unit's address
# in GHOST_WISPR_HOST.
check_host() {
  local value
  if ! value=$(agent_exec "$1" 'printenv GHOST_WISPR_HOST' 2>"$work/exec.err"); then
    if [[ -s $work/exec.err ]]; then
      unknown "cannot run a command in agent session $1: $(tail -n 1 "$work/exec.err")"
    fi
    precondition_fails "$2 prints no GHOST_WISPR_HOST"
  elif [[ $value != "$unit_address" ]]; then
    precondition_fails "$2 prints GHOST_WISPR_HOST $value, not $unit_address"
  else
    pass "precondition: $2 prints GHOST_WISPR_HOST $value"
  fi
}

check_agent() {
  local session=$1 value started
  check_host "$session" "$session"
  if ! started=$(uuid_ms "$session"); then
    unknown "agent session $session is not a version 7 UUID, so the driver cannot read when it started"
  elif [[ -z $pinned_ms ]]; then
    :
  elif ((started >= pinned_ms)); then
    pass "precondition: $session started $(date -u -d "@$((started / 1000))" +%FT%TZ), after the catalog pin moved"
  else
    precondition_fails "$session started $(date -u -d "@$((started / 1000))" +%FT%TZ), before the catalog pin moved"
  fi
  value=$(agent_exec "$session" 'omp skill list' 2>"$work/exec.err") \
    || unknown "cannot run omp skill list in agent session $session: $(tail -n 1 "$work/exec.err")"
  if grep -Eq "^$skill([[:space:]]|\$)" <<<"$value"; then
    pass "precondition: $session lists the $skill skill in omp skill list"
  else
    precondition_fails "$session does not list the $skill skill in omp skill list"
  fi
}

# check_control_agent: the control session reaches the unit as the nine do, so that its absence from
# the list and the log is the skill's absence, not an agent that cannot reach the unit; and it lacks
# the skill.
check_control_agent() {
  local value
  check_host "$control" "the control session $control"
  value=$(agent_exec "$control" 'omp skill list' 2>"$work/exec.err") \
    || unknown "cannot run omp skill list in the control session $control: $(tail -n 1 "$work/exec.err")"
  ! grep -Eq "^$skill([[:space:]]|\$)" <<<"$value" \
    || refuse "the control session $control lists the $skill skill in omp skill list; the negative control needs an agent session without it"
  pass "the control session $control does not list the $skill skill in omp skill list"
}

check_release() {
  git -C "$repo_root" cat-file -e "$unit_rev^{commit}" 2>/dev/null \
    || unknown "the driver checkout does not have the unit's commit $unit_rev: run git fetch origin and run again"
  if git -C "$repo_root" merge-base --is-ancestor "$driver_rev" "$unit_rev"; then
    pass "precondition: the unit runs $unit_rev, which holds the driver revision $driver_rev"
  else
    precondition_fails "the unit runs $unit_rev, which does not hold the driver revision $driver_rev"
  fi
}

check_list_route() {
  read_meeting
  if read_listening; then
    pass "precondition: the unit records $meeting, which is not a test session, and its list of joined agents answers ($(wc -l <"$work/listening") listening now)"
  else
    precondition_fails "$list_error"
  fi
}

# ---- the runs ----

declare -A joined_at=() read_at=() left_at=() sent_at=()
# shellcheck disable=SC2329 # wait_until calls it.
run_agents_listed() {
  local session reader rsession pending=0
  same_meeting "run $run"
  read_listening || unknown "run $run: $list_error"
  journal_reads "$run_since" >"$work/reads"
  for session in "${agents[@]}"; do
    if [[ -z ${joined_at[$session]} ]] && listening "$session"; then
      joined_at[$session]=$((SECONDS - sent_at[$session]))
    fi
    if [[ -z ${read_at[$session]} ]]; then
      while IFS=$'\t' read -r reader rsession; do
        if [[ $reader == "$session" && $rsession == "$meeting" ]]; then
          read_at[$session]=$((SECONDS - sent_at[$session]))
          break
        fi
      done <"$work/reads"
    fi
    [[ -n ${joined_at[$session]} && -n ${read_at[$session]} ]] || pending=$((pending + 1))
  done
  ((pending == 0))
}

# shellcheck disable=SC2329 # wait_until calls it.
run_agents_left() {
  local session pending=0
  same_meeting "run $run"
  read_listening || unknown "run $run: $list_error"
  for session in "${agents[@]}"; do
    [[ -n ${joined_at[$session]} && -z ${left_at[$session]} ]] || continue
    if listening "$session"; then
      pending=$((pending + 1))
    else
      left_at[$session]=$((SECONDS - sent_at[$session]))
    fi
  done
  ((pending == 0))
}

run_since=''
one_run() {
  local session
  # A meeting that ended between runs (or after the controls) says nothing of the joins: UNKNOWN.
  same_meeting "run $run"
  pi_now
  run_since=$pi_now_s
  for session in "${agents[@]}"; do
    joined_at[$session]='' read_at[$session]='' left_at[$session]=''
    sent_at[$session]=$SECONDS
    send_to "$session" "$join_text"
  done
  wait_until "run $run joins" run_agents_listed || :
  for session in "${agents[@]}"; do
    if [[ -n ${joined_at[$session]} ]]; then
      pass "run $run: $session is in the list of agents that listen to $meeting, ${joined_at[$session]} s after the join request"
    else
      check_failed "run $run: $session is not in the list of agents that listen to $meeting within $window s of the join request"
    fi
    if [[ -n ${read_at[$session]} ]]; then
      pass "run $run: $session read a range of $meeting as the reader, ${read_at[$session]} s after the join request"
    else
      check_failed "run $run: $session read no range of $meeting as the reader within $window s of the join request"
    fi
  done
  for session in "${agents[@]}"; do
    sent_at[$session]=$SECONDS
    send_to "$session" "$leave_text"
  done
  wait_until "run $run leaves" run_agents_left || :
  for session in "${agents[@]}"; do
    if [[ -z ${joined_at[$session]} ]]; then
      note "run $run: $session never joined, so its leave is not judged"
    elif [[ -n ${left_at[$session]} ]]; then
      pass "run $run: $session left the list of agents that listen, ${left_at[$session]} s after the leave request"
    else
      check_failed "run $run: $session is still in the list of agents that listen $window s after the leave request"
    fi
  done
}

finish() {
  if [[ $failed == true ]]; then
    printf 'RESULT: FAIL (driver %s, unit %s)\n' "$driver_rev" "$unit_rev"
    exit 1
  fi
  printf 'RESULT: PASS (driver %s, unit %s)\n' "$driver_rev" "$unit_rev"
  exit 0
}

# ---- tell_agent ----

# shellcheck disable=SC2329 # wait_until calls it.
tell_listed() {
  same_meeting tell_agent
  read_listening || unknown "tell_agent: $list_error"
  listening "$tell"
}
# shellcheck disable=SC2329 # wait_until calls it.
tell_gone() {
  same_meeting tell_agent
  read_listening || unknown "tell_agent: $list_error"
  ! listening "$tell"
}

run_tell() {
  local answer started
  read_revisions
  read_dispatch_agents
  check_dispatch_agent "$tell"
  [[ -n ${title[$tell]} ]] || refuse "agent session $tell has no title in Dispatch, which the person would say"
  read_meeting
  read_listening || unknown "tell_agent: $list_error"
  ! listening "$tell" || refuse "agent session $tell already listens to $meeting; send it \"$leave_text\" first"
  printf 'PERSON: say "Wispr, ask %s to join this meeting" to the recorder now, then type done: ' "${title[$tell]}"
  IFS= read -r answer || answer=
  printf '\n'
  [[ ${answer,,} == 'done' ]] || unknown "tell_agent: no person confirmed on the terminal (the answer was \"$answer\")"
  started=$SECONDS
  asked[$tell]=1
  if wait_until 'the agent in the list' tell_listed; then
    pass "tell_agent: $tell is in the list of agents that listen to $meeting, $((SECONDS - started)) s after the person spoke"
    started=$SECONDS
    send_to "$tell" "$leave_text"
    if wait_until 'the agent gone' tell_gone; then
      pass "tell_agent: $tell left the list of agents that listen, $((SECONDS - started)) s after the leave request"
    else
      check_failed "tell_agent: $tell is still in the list of agents that listen $window s after the leave request"
    fi
  else
    check_failed "tell_agent: $tell is not in the list of agents that listen to $meeting within $window s of the person's request"
  fi
  finish
}

# ---- main ----

if [[ -n $tell ]]; then
  run_tell
fi

read_agents_file
read_revisions
read_dispatch_agents
for session in "${agents[@]}" "$control"; do
  check_dispatch_agent "$session"
done
read_catalog
for session in "${agents[@]}"; do
  check_agent "$session"
done
check_control_agent
check_release
check_list_route
[[ $precondition_failed == false ]] || refuse 'a precondition failed (the FAIL lines above); no agent session was asked anything'
for session in "${agents[@]}" "$control"; do
  ! listening "$session" || refuse "agent session $session already listens to $meeting; send it \"$leave_text\" first"
done

run_control
run_negative_control
for ((run = 1; run <= runs; run++)); do
  one_run
done
finish
