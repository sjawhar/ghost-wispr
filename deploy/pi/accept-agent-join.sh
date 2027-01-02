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
#   deploy/pi/accept-agent-join.sh --tell-agent SESSION [--tts COMMAND] [--socket PATH] [--window SECONDS]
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
# --tell-agent SESSION is the tell_agent part, with no person: the voice hears a request to have that
# agent join, and the agent must be in the list within the window; the driver then sends it the
# leave request, and the list must drop it. The request is a clip the driver synthesizes with COMMAND
# (--tts, or GHOST_WISPR_JOIN_TTS; espeak-ng --stdout by default), run as COMMAND TEXT, which must
# print a WAV file: "Whisper, ask TITLE to join this meeting", with TITLE the agent's title in
# Dispatch. The name is spelt as it sounds: the unit sends Deepgram "Whisper" as the name's keyterm,
# and its wake matcher takes "Whisper" before a comma or a request word such as "ask". On the Pi,
# which must have the ALSA loopback loaded (sudo modprobe snd-aloop), the unit must record nothing,
# with capture off (paused or listening), and the capture state it saved must start it paused; else
# the driver stops as UNKNOWN before any change. The driver saves a copy of .env, writes .env with
# the microphone and the speaker on the loopback, restarts the unit, and checks that it runs paused
# with the meeting voice on. A plain POST /api/resume, as a press of the power button sends, turns
# capture on; the unit opens an ordinary session once it hears words, so the driver plays a filler
# clip that does not say the wake word into the microphone's side of the loopback until the unit
# names the session (GHOST_WISPR_JOIN_OPEN_S seconds at most, 300; else a FAIL), and again each
# GHOST_WISPR_JOIN_FILLER_S seconds (30), so that the unit's silence timeout does not end the
# meeting. Then it plays the request. Nothing plays aloud. After, also on a failure, a signal, or
# the loss of the driver's connection, the Pi's side pauses capture when the unit does not read
# paused; deletes each session the run started, and its Drive folder, by id; stops the unit; writes
# .env back byte for byte and the saved capture state as it found it; starts the unit; and reads it
# paused. Each of those steps that fails is a FAIL.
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
       deploy/pi/accept-agent-join.sh --tell-agent SESSION [--tts COMMAND] [--socket PATH] [--window SECONDS]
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
tts=${GHOST_WISPR_JOIN_TTS:-espeak-ng --stdout}
while (($# > 0)); do
  case $1 in
    --runs | --agents | --socket | --window | --tell-agent | --tts)
      (($# >= 2)) || usage_error "$1 takes a value"
      case $1 in
        --runs) runs=$2 ;;
        --agents) agents_file=$2 ;;
        --socket) socket=$2 ;;
        --window) window=$2 ;;
        --tell-agent) tell=$2 ;;
        --tts) tts=$2 ;;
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
# tell_agent's speech synthesizer, its words split on blanks, and the seconds between filler clips.
read -r -a tts_command <<<"$tts"
((${#tts_command[@]} > 0)) || usage_error '--tts takes a command'
filler_s=${GHOST_WISPR_JOIN_FILLER_S:-30}
{ whole_number "$filler_s" && ((filler_s >= 1)); } \
  || usage_error "GHOST_WISPR_JOIN_FILLER_S is not a whole number of seconds, 1 or more: $filler_s"
# The seconds the unit has to open a session on the filler after the resume.
open_s=${GHOST_WISPR_JOIN_OPEN_S:-300}
{ whole_number "$open_s" && ((open_s >= 1)); } \
  || usage_error "GHOST_WISPR_JOIN_OPEN_S is not a whole number of seconds, 1 or more: $open_s"

needed=(tailscale jq dispatch git base64 timeout)
[[ -z $runs ]] || needed+=(gh)
[[ -z $tell ]] || needed+=("${tts_command[0]}")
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

# read_test_flag SESSION: whether recorder session SESSION is a test session, in test_flag (true or
# false); UNKNOWN when the unit does not say. GET /api/sessions/ID answers the session and all its
# lines, so jq on the Pi keeps only the session's test flag, and no word of the meeting leaves the Pi.
test_flag=''
read_test_flag() {
  local flag
  flag=$(pi_run "curl -fsS --max-time 10 '$api/api/sessions/$1' | jq -c '{test_session: .session.test_session}'" 2>"$work/pi.err") || flag=
  test_flag=$(jq -r '.test_session' <<<"$flag" 2>/dev/null)
  [[ $test_flag == true || $test_flag == false ]] \
    || unknown "GET /api/sessions/$1 on the Pi does not say whether it is a test session: $(tail -n 1 "$work/pi.err")"
}

# read_meeting: the unit records a meeting that is not a test session; its id in meeting.
meeting=''
read_meeting() {
  read_status
  [[ -n $recording ]] || refuse 'the unit records no meeting (GET /api/status names no active session): the check runs while it records a meeting that is not a test session'
  [[ $recording =~ $session_re ]] || unknown "GET /api/status names an active session that is no session id: $recording"
  read_test_flag "$recording"
  [[ $test_flag == false ]] \
    || refuse "the unit records $recording, a test session: the check runs while it records a meeting that is not a test session"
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

# ---- tell_agent's loopback ----

# The Pi's side of tell_agent: the unit on the ALSA loopback, in an ordinary session, with no person.
# It mirrors deploy/pi/accept-voice.sh's start_unit_run, resume_capture, wait_meeting, play_clip,
# restore and join_cleanup, as they are on its agent-join step, and does not call them: that file
# runs its checks when sourced, and those functions read its globals, so this driver cannot use them
# from another host. It calls pi-lib.sh's durable_rename and google_access_token, the helpers the
# steps share.
# Its input: the two clips, each a line "ASK BASE64" and "FILLER BASE64" of a WAV file; then PLAY,
# which plays the request clip, and END, which ends the run, as the end of the input does. It prints
# one JSON line a step:
#   unchanged {error}: it changed nothing, and stops;
#   recording {session}: the unit runs with the microphone and the speaker on the loopback and
#     records SESSION, which it opened on the filler after a plain POST /api/resume;
#   played {clip, ms}: it played a clip, ask or filler, into the loopback in MS ms;
#   fail {error}: a check failed, and the cleanup follows;
#   error {error}: the run cannot say, and the cleanup follows;
#   cleanup {result, text}: a step of the cleanup, pass, note or fail;
#   done {ok}: the cleanup ended; ok is false when one of its steps failed.
# Before any change it reads that the unit records nothing and capture is off (paused or
# listening), that the loopback is loaded, the capture state the unit saved (1 closed or 2
# listening, both of which start paused), the clips, and the sessions the unit lists, and it saves a
# copy of .env; only then does it arm the EXIT trap that puts the unit back. A plain resume opens
# capture, not a session: the unit opens one once it hears words (session.Manager.ResumeCapture), so
# the run plays the filler until the unit names the session it records. While it waits for PLAY or
# END it plays the filler each FILLER_S seconds; past RUN_S seconds it ends the run itself. A driver
# that is gone, or a signal, does not stop the cleanup: writes to the driver fail and nothing else,
# and the end of the input, HUP, INT and TERM each end the run through the trap.
read -r -d '' loopback_script <<'EOF'
set -u -o pipefail
trap '' PIPE
filler_s=$1 run_s=$2 open_s=$3
deploy_dir=${GHOST_WISPR_DEPLOY_DIR:-/opt/ghost-wispr}
env_file=$deploy_dir/.env
api=http://127.0.0.1:8080
unit=ghost-wispr.service
mic=GHOST_WISPR_MIC_DEVICE=Loopback
speaker=GHOST_WISPR_SPEAKER_DEVICE=plughw:CARD=Loopback,DEV=0,SUBDEV=1
injection=plughw:CARD=Loopback,DEV=1
drive_api=https://www.googleapis.com/drive/v3
drive_scope=https://www.googleapis.com/auth/drive.file
# accept-voice.sh's restart_seconds, event_timeout and drive_folder_wait_s.
restart_s=120 event_s=60 drive_wait_s=120
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
say() { jq -cn --arg step "$1" "${@:2}" '$ARGS.named'; }
unchanged() {
  say unchanged --arg error "$1"
  exit 0
}
failed() {
  say fail --arg error "$1"
  exit 1
}
error() {
  say error --arg error "$1"
  exit 1
}
ok=true
step() {
  say cleanup --arg result "$1" --arg text "$2"
  [[ $1 != fail ]] || ok=false
}
api_get() { curl -fsS --max-time 10 "$api$1"; }
api_post() { curl -fsS --max-time 30 -X POST "$api$1" >/dev/null; }
service() { systemctl --user "$@" "$unit"; }
# read_status: GET /api/status in status_json; 1, with status_json empty, when it does not answer.
status_json=''
read_status() { status_json=$(api_get /api/status 2>/dev/null); }
# wait_answer SECONDS: until /api/status answers, for at most SECONDS (accept-voice.sh's
# wait_for_status).
wait_answer() {
  local deadline=$((SECONDS + $1))
  until read_status; do
    ((SECONDS < deadline)) || return 1
    sleep 0.5
  done
}
field() { jq -r "$1" <<<"$status_json" 2>/dev/null; }
# database_of PID: the one database (*.db) process PID holds open.
database_of() {
  local fd target db=''
  for fd in /proc/"$1"/fd/*; do
    target=$(readlink -- "$fd" 2>/dev/null) || continue
    case $target in
      *.db)
        [[ -z $db || $db == "$target" ]] || return 1
        db=$target
        ;;
    esac
  done
  [[ -n $db ]] && printf '%s\n' "$db"
}
# capture_state_in DB [VALUE]: the capture state the unit saved in DB (capture_paused in app_state;
# missing when it saved none), after it writes VALUE there when given.
capture_state_in() {
  python3 - "$@" <<'PY'
import sqlite3
import sys

connection = sqlite3.connect(sys.argv[1], timeout=10)
with connection:
    if len(sys.argv) > 2:
        connection.execute(
            "INSERT INTO app_state(key, value) VALUES('capture_paused', ?) "
            "ON CONFLICT(key) DO UPDATE SET value = excluded.value",
            (sys.argv[2],),
        )
row = connection.execute("SELECT value FROM app_state WHERE key = 'capture_paused'").fetchone()
connection.close()
print("missing" if row is None else row[0])
PY
}

for command in aplay curl python3 systemctl; do
  command -v "$command" >/dev/null || unchanged "the Pi has no $command"
done
read_status || unchanged 'GET /api/status does not answer'
active=$(field '.active_session_id // "" | strings')
capture=$(field '.capture_state // "" | strings')
[[ -z $active ]] || unchanged "the unit records $active: the run starts only while the unit records no session"
[[ $capture == paused || $capture == listening ]] \
  || unchanged "capture is ${capture:-in no state}, not paused or listening: the run starts only while capture is off"
cards=$(aplay -l 2>/dev/null)
grep -q '^card [0-9]*: Loopback ' <<<"$cards" \
  || unchanged 'the ALSA loopback is not loaded: run sudo modprobe snd-aloop (docs/pi-setup.md, "Inject speech for acceptance")'
source "$deploy_dir/pi-lib.sh" 2>/dev/null || unchanged "cannot read $deploy_dir/pi-lib.sh"
pid=$(service show --property=MainPID --value 2>/dev/null)
[[ $pid =~ ^[0-9]+$ ]] && ((pid > 0)) || unchanged "$unit runs no main process"
db=$(database_of "$pid") || unchanged "$unit holds no single database open"
saved_state=$(capture_state_in "$db" 2>/dev/null) || unchanged "cannot read the saved capture state in $db"
# 1 is closed, 2 listening: both restart paused. Any other starts the unit recording.
[[ $saved_state == 1 || $saved_state == 2 ]] \
  || unchanged "the saved capture state is $saved_state, not 1 or 2: a restart would resume recording, so the run could not end paused"
dir=$(mktemp -d) || unchanged 'cannot make a private directory'
trap 'rm -rf -- "$dir"' EXIT
for clip in ask filler; do
  IFS= read -r -t 120 line || unchanged "the driver sent no $clip clip"
  [[ $line == "${clip^^} "* ]] || unchanged "the driver sent no $clip clip"
  base64 -d <<<"${line#* }" >"$dir/$clip.wav" 2>/dev/null || unchanged "the $clip clip is not base64"
  [[ $(head -c 4 "$dir/$clip.wav") == RIFF && $(head -c 12 "$dir/$clip.wav" | tail -c 4) == WAVE ]] \
    || unchanged "the $clip clip is not a WAV file"
done
first_day=$(date -u +%F)
# listed: each session the unit lists that started on the run's first day or today, in UTC as the
# unit dates them (GET /api/sessions?date=), discarded ones too, one id a line.
listed() {
  local day listing
  while IFS= read -r day; do
    listing=$(api_get "/api/sessions?date=$day&include_discarded=true") || return 1
    jq -r 'if type == "array" then .[] | .id | strings else error("not a list") end' <<<"$listing" || return 1
  done < <(printf '%s\n' "$first_day" "$(date -u +%F)" | sort -u)
}
before=$(listed) || unchanged "cannot list the unit's sessions (GET /api/sessions)"
saved=$dir/env
if ! cp -p -- "$env_file" "$saved" || ! cmp -s -- "$env_file" "$saved"; then
  unchanged "cannot save a copy of $env_file"
fi
# The Pi's own Google identity, with which the unit syncs a meeting to Drive.
credentials=$(sed -nE 's/^[[:space:]]*(export[[:space:]]+)?GHOST_WISPR_GOOGLE_CREDENTIALS_FILE=//p' "$saved" | tail -n 1)
credentials=${credentials#[\"\']}
credentials=${credentials%[\"\']}
credentials=${credentials:-$deploy_dir/google-credentials.json}

# replace_env: standard input in place as .env, in the saved copy's mode, through a file beside it
# that durable_rename syncs and renames over it: after a power cut, .env is the old or the new one.
replace_env() {
  local tmp
  tmp=$(mktemp -p "$deploy_dir" .env.accept-agent-join.XXXXXX) || return 1
  if ! { cat >"$tmp" && chmod --reference="$saved" -- "$tmp" && durable_rename "$tmp" "$env_file"; }; then
    rm -f -- "$tmp"
    return 1
  fi
}
# folder_of SESSION: the Drive folder the unit synced SESSION into, in folder, read before the
# session is deleted. A session the unit discarded as short, or a test session, is never synced, and
# never says which. A unit that holds the Google identity its sync signs in with is waited on for
# drive_wait_s. It returns 0 with the folder, or with none when the unit has no identity or never
# syncs the session; 1 when the session cannot be read; 2 when the unit named no folder in that time.
folder='' never=''
folder_of() {
  local deadline=$((SECONDS + drive_wait_s)) detail
  while :; do
    folder='' never=''
    detail=$(api_get "/api/sessions/$1" 2>/dev/null) || return 1
    folder=$(jq -r '(.session.gdrive_folder_id // "") | strings' <<<"$detail" 2>/dev/null)
    valid_drive_id "$folder" && return 0
    folder=''
    never=$(jq -r 'if .session.test_session == true then "a test session"
      elif .session.status == "discarded" then "a session the unit discarded as short"
      else empty end' <<<"$detail" 2>/dev/null)
    [[ -z $never ]] || return 0
    [[ -r $credentials ]] || return 0
    ((SECONDS < deadline)) || return 2
    sleep 1
  done
}
# delete_session ID: DELETE /api/sessions/ID, again each second while it answers 409 (the session is
# still ending), for at most 300 s; 0 once it answers 204, or 404, gone already; else delete_says.
delete_says=''
delete_session() {
  local deadline=$((SECONDS + 300)) code
  while :; do
    code=$(curl -sS --max-time 30 -o "$dir/delete.out" -w '%{http_code}' -X DELETE "$api/api/sessions/$1" 2>"$dir/delete.err")
    case $code in
      204 | 404) return 0 ;;
      409) ((SECONDS < deadline)) || break ;;
      *) break ;;
    esac
    sleep 1
  done
  delete_says="DELETE /api/sessions/$1 answered ${code:-nothing}: $(cat "$dir/delete.out" "$dir/delete.err" 2>/dev/null | head -c 300 | tr '\n' ' ')"
  return 1
}
# drive_delete FOLDER: delete the Drive folder FOLDER with the Pi's own identity, its token on a
# file descriptor, never a command line; 0 once Drive answers 204, or 404, gone already; else
# drive_says.
drive_says=''
drive_delete() {
  local token code
  token=$(google_access_token "$credentials" "$drive_scope" 2>"$dir/token.err") || {
    drive_says="no token of the Pi's own identity: $(tr '\n' ' ' <"$dir/token.err")"
    return 1
  }
  code=$(curl -sS --max-time 60 -o "$dir/drive.out" -w '%{http_code}' \
    --config <(printf 'header = "Authorization: Bearer %s"\n' "$token") \
    -X DELETE "$drive_api/files/$1?supportsAllDrives=true" 2>"$dir/drive.err")
  case $code in
    204 | 404) return 0 ;;
  esac
  drive_says="DELETE $drive_api/files/$1 answered ${code:-nothing}: $(head -c 200 "$dir/drive.out" 2>/dev/null | tr '\n' ' ')"
  return 1
}
# cleanup: pause capture whenever the unit is not paused, which ends a session it records; delete
# each session the unit lists and did not list before the run, and the one the run recorded, with
# its Drive folder; read that the unit lists none of them; stop the unit; write the saved .env and
# the saved capture state back; start it, and read it paused, off the loopback's microphone. Each
# step prints its line and the next runs whatever happened. A saved copy that could not be written
# back is kept, and named.
session=''
cleanup() {
  local code=$? id ids=() left=() after folder_read environment keep=false stopped=false value
  trap '' HUP INT TERM
  if read_status; then
    if jq -e '.paused == false' >/dev/null 2>&1 <<<"$status_json"; then
      active=$(field '.active_session_id // "" | strings')
      if api_post /api/pause; then
        step pass "capture paused (POST /api/pause)${active:+, which ends $active}"
      else
        step fail 'POST /api/pause failed; the saved capture state written back below still makes the next start paused'
      fi
    fi
  else
    step fail "$unit does not answer on $api/api/status"
  fi
  if after=$(listed); then
    while IFS= read -r id; do
      [[ -z $id ]] || grep -Fxq -- "$id" <<<"$before" || ids+=("$id")
    done <<<"$after"
  else
    step fail "cannot list the unit's sessions (GET /api/sessions), so a session the run started may be left on the unit and on Drive; look for it on the page and delete it by hand"
  fi
  [[ -z $session || " ${ids[*]} " == *" $session "* ]] || ids+=("$session")
  for id in "${ids[@]}"; do
    folder_of "$id"
    folder_read=$?
    if delete_session "$id"; then
      step pass "deleted session $id on the unit"
    else
      step fail "$delete_says"
    fi
    if ((folder_read == 1)); then
      step fail "cannot read session $id (GET /api/sessions/$id), so the run does not know the Drive folder it synced into; look for it on Drive and delete it by hand with the Pi's own identity"
    elif ((folder_read == 2)); then
      step fail "session $id named no Drive folder within $drive_wait_s s, and the unit holds the Google identity its sync signs in with ($credentials): the sync may have made one since; look for it on Drive and delete it by hand"
    elif [[ -z $folder && -n $never ]]; then
      step note "session $id is $never, which the unit never syncs to Drive, so the run deleted no Drive folder"
    elif [[ -z $folder ]]; then
      step note "the unit holds no Google identity to sync with, and session $id names no Drive folder, so the run deleted none"
    elif drive_delete "$folder"; then
      step pass "deleted the Drive folder $folder of session $id with the Pi's own Google identity"
    else
      step fail "the Drive folder $folder of session $id is still there: $drive_says; delete it by hand with the Pi's own identity"
    fi
  done
  if after=$(listed); then
    for id in "${ids[@]}"; do
      ! grep -Fxq -- "$id" <<<"$after" || left+=("$id")
    done
    if ((${#left[@]} == 0)); then
      step pass "the unit lists none of the ${#ids[@]} sessions the run started"
    else
      step fail "the unit still lists the sessions ${left[*]} the run started; delete each by hand: curl -X DELETE $api/api/sessions/ID"
    fi
  else
    step fail "cannot list the unit's sessions (GET /api/sessions), so what the run left is not known"
  fi
  if service stop; then
    stopped=true
    step pass "$unit stopped"
  else
    step fail "cannot stop $unit"
  fi
  if replace_env <"$saved" && cmp -s -- "$saved" "$env_file"; then
    step pass ".env is byte for byte as before (cmp)"
  else
    keep=true
    step fail "cannot put the saved copy back as $env_file; put back $saved by hand, then run systemctl --user restart $unit"
  fi
  if [[ $stopped != true ]]; then
    step fail "the saved capture state was not written back, because $unit did not stop"
  elif value=$(capture_state_in "$db" "$saved_state" 2>/dev/null) && [[ $value == "$saved_state" ]]; then
    step pass "the saved capture state is $saved_state again (capture_paused in $db)"
  else
    step fail "the saved capture state in $db is ${value:-unreadable}, want $saved_state"
  fi
  if service start; then
    step pass "$unit started"
  else
    step fail "cannot start $unit"
  fi
  if wait_answer "$restart_s" && jq -e '.paused == true' >/dev/null 2>&1 <<<"$status_json"; then
    step pass '/api/status reads paused after the restart'
  else
    step fail "/api/status does not read paused after the restart: $(jq -c . <<<"${status_json:-null}" 2>/dev/null || printf 'no answer')"
  fi
  pid=$(service show --property=MainPID --value 2>/dev/null)
  if ! environment=$(tr '\0' '\n' <"/proc/$pid/environ" 2>/dev/null); then
    step fail "cannot read the environment of $unit (process ${pid:-none})"
  elif grep -Fqx -- "$mic" <<<"$environment" && ! grep -Eq "^[[:space:]]*(export[[:space:]]+)?$mic\$" "$saved"; then
    step fail "$unit still runs with $mic, which the saved .env does not set"
  else
    step pass "$unit runs without the loopback's microphone"
  fi
  [[ $keep == true ]] || rm -rf -- "$dir"
  say done --argjson ok "$ok"
  exit "$code"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# The unit on the loopback (start_unit_run, start_voice_run): .env with both settings, a restart, the
# settings in the new process's environment, the voice on, and capture paused.
{
  awk '$0 !~ /^[[:space:]]*(export[[:space:]]+)?(GHOST_WISPR_MIC_DEVICE|GHOST_WISPR_SPEAKER_DEVICE)=/' "$saved"
  printf '%s\n' "$mic" "$speaker"
} | replace_env || failed "cannot write $env_file"
service restart || failed "cannot restart $unit"
wait_answer "$restart_s" || failed "$unit did not answer within $restart_s s of its restart"
pid=$(service show --property=MainPID --value 2>/dev/null)
environment=$(tr '\0' '\n' <"/proc/$pid/environ" 2>/dev/null) || failed "cannot read the environment of $unit (process ${pid:-none})"
for setting in "$mic" "$speaker"; do
  grep -Fqx -- "$setting" <<<"$environment" || failed "$unit does not run with $setting"
done
voice_off=$(jq -r '[.warnings[]? | strings | select(startswith("The meeting voice is off: "))][0] // ""
  | ltrimstr("The meeting voice is off: ")' <<<"$status_json" 2>/dev/null)
if [[ -n $voice_off ]]; then
  [[ $voice_off != *'not in this build'* ]] || error "this build refuses the voice: $voice_off"
  failed "the meeting voice is off: $voice_off"
fi
jq -e '.paused == true' >/dev/null 2>&1 <<<"$status_json" || failed "$unit did not start paused"

# play CLIP: play CLIP into the microphone's side of the loopback.
play() {
  local started
  started=$(date +%s%3N)
  aplay -q -D "$injection" "$dir/$1.wav" 2>"$dir/aplay.err" \
    || failed "aplay could not play the $1 clip into $injection: $(tail -n 1 "$dir/aplay.err")"
  say played --arg clip "$1" --argjson ms "$(($(date +%s%3N) - started))"
}

# A plain resume (resume_capture) opens capture; the unit opens the session once it hears words, so
# the filler plays every FILLER_S seconds until it names one (wait_meeting, keep_speaking).
api_post /api/resume || failed 'POST /api/resume failed'
deadline=$((SECONDS + event_s))
until read_status && jq -e '.capture_state == "capturing"' >/dev/null 2>&1 <<<"$status_json"; do
  ((SECONDS < deadline)) || failed "capture: not capturing within $event_s s of POST /api/resume: $(jq -c . <<<"${status_json:-null}" 2>/dev/null)"
  sleep 0.2
done
play filler
spoke=$SECONDS
deadline=$((SECONDS + open_s))
while :; do
  if read_status; then
    session=$(field '.active_session_id // "" | strings')
    [[ -z $session ]] || break
  fi
  ((SECONDS < deadline)) \
    || failed "the unit opened no recorder session within $open_s s of the run playing the filler into the loopback"
  if ((SECONDS - spoke >= filler_s)); then
    play filler
    spoke=$SECONDS
  fi
  sleep 0.5
done
say recording --arg session "$session"

end=$((SECONDS + run_s))
while :; do
  left=$((end - SECONDS))
  ((left > 0)) || error "the run took more than its $run_s s"
  if IFS= read -r -t "$((left < filler_s ? left : filler_s))" line; then
    case $line in
      PLAY) play ask ;;
      END) break ;;
      *) error 'the driver sent a line the Pi side does not take' ;;
    esac
  elif (($? > 128)); then
    play filler
  else
    break
  fi
done
exit 0
EOF
readonly loopback_script

# The filler: speech that keeps the unit's silence timeout from ending the meeting, with no wake word.
readonly filler_text='This is a test recording, and it goes on for a little while longer.'
# make_clip NAME TEXT: TEXT, synthesized, in $work/NAME.wav.
make_clip() {
  "${tts_command[@]}" "$2" >"$work/$1.wav" 2>"$work/tts.err" \
    || unknown "tell_agent: the speech synthesizer ${tts_command[*]} failed on the $1 clip: $(tail -n 1 "$work/tts.err")"
  [[ $(head -c 4 "$work/$1.wav") == RIFF && $(head -c 12 "$work/$1.wav" | tail -c 4) == WAVE ]] \
    || unknown "tell_agent: the speech synthesizer ${tts_command[*]} printed no WAV file for the $1 clip"
}

loop_pid='' loop_in='' loop_out='' loop_partial='' loop_json='' loop_step='' fillers=0
loop_ended=false loop_unchanged=false loop_done=false loop_failed=false
# start_loopback: the Pi's side of tell_agent, with the clips on its input. It runs in a session of
# its own (setsid), so that a signal to the processes of the driver's connection does not cut its
# cleanup short. The driver keeps its own copies of the pipes, which bash does not close when the
# connection ends, so that it reads the cleanup to its last line; the connection's local end ignores
# SIGINT, so that an interrupted driver still reads the cleanup.
start_loopback() {
  local command rfd wfd
  command="setsid -w $(pi_bash "$loopback_script" "$filler_s" $((window * 2 + 900)) "$open_s")"
  coproc LOOP {
    trap '' INT
    exec tailscale --socket="$socket" ssh "$pi_login" "$command" 2>"$work/loop.err"
  }
  # shellcheck disable=SC2153 # coproc sets LOOP_PID.
  loop_pid=$LOOP_PID
  rfd=${LOOP[0]} wfd=${LOOP[1]}
  exec {loop_out}<&"$rfd" {loop_in}>&"$wfd"
  exec {rfd}<&- {wfd}>&-
  if ! loop_send "ASK $(base64 -w0 "$work/ask.wav")" || ! loop_send "FILLER $(base64 -w0 "$work/filler.wav")"; then
    # A Pi's side that changes nothing ends before it reads the clips; its line says why.
    loop_next 30 && loop_handle
    unknown "tell_agent: the Pi's side took no clip ($(tail -n 1 "$work/loop.err" 2>/dev/null))"
  fi
}

# loop_send LINE: send the Pi's side LINE; 1 when it takes no more input.
loop_send() {
  [[ -n $loop_in ]] || return 1
  (
    trap '' PIPE
    printf '%s\n' "$1" >&"$loop_in"
  ) 2>/dev/null
}

# loop_next SECONDS: the Pi's side's next line, in loop_json, and its step, in loop_step; 1 when no
# whole line came within SECONDS, or its output ended (loop_ended). A part of a line that the time
# limit cut is kept for the next read.
loop_next() {
  local line
  if IFS= read -r -t "$1" -u "$loop_out" line; then
    loop_json=$loop_partial$line
    loop_partial=''
    loop_step=$(jq -r '.step // empty' <<<"$loop_json" 2>/dev/null)
    return 0
  elif (($? > 128)); then
    loop_partial+=$line
  else
    loop_ended=true
  fi
  return 1
}

# loop_handle: act on the line in loop_json, one that can come at any time: a filler played is
# counted, a cleanup step printed, and done ends the Pi's side (loop_done); fail stops the driver as
# a FAIL, and unchanged and error as UNKNOWN. It returns 0 for a line the caller waits for
# (recording, the request played), 1 for one it took.
loop_handle() {
  local result text
  case $loop_step in
    unchanged)
      loop_unchanged=true
      unknown "tell_agent: on the Pi, $(jq -r '.error' <<<"$loop_json"); the driver changed nothing"
      ;;
    fail) fail "tell_agent: on the Pi, $(jq -r '.error' <<<"$loop_json")" ;;
    error) unknown "tell_agent: on the Pi, $(jq -r '.error' <<<"$loop_json")" ;;
    played)
      [[ $(jq -r '.clip' <<<"$loop_json") == filler ]] || return 0
      fillers=$((fillers + 1))
      ;;
    cleanup)
      result=$(jq -r '.result' <<<"$loop_json")
      text=$(jq -r '.text' <<<"$loop_json")
      case $result in
        pass) pass "loopback: cleanup: $text" ;;
        note) note "loopback: cleanup: $text" ;;
        *)
          printf 'FAIL: loopback: cleanup: %s\n' "$text" >&"$out_fd"
          loop_failed=true
          ;;
      esac
      ;;
    done) loop_done=true ;;
    *) return 0 ;;
  esac
  return 1
}

# loop_take STEP SECONDS: the Pi's side's line STEP, in loop_json, within SECONDS; else UNKNOWN.
loop_take() {
  local deadline=$((SECONDS + $2)) left
  while :; do
    left=$((deadline - SECONDS))
    ((left > 0)) || unknown "tell_agent: the Pi's side printed no $1 line within $2 s"
    if loop_next "$left"; then
      loop_handle && [[ $loop_step == "$1" ]] && return 0
    elif [[ $loop_ended == true ]]; then
      unknown "tell_agent: the Pi's side ended before its $1 line: $(tail -n 1 "$work/loop.err" 2>/dev/null)"
    fi
  done
}

# loop_drain: take what the Pi's side printed since the last read (the fillers it played), so that
# an error there stops the driver at once.
# shellcheck disable=SC2329 # tell_listed and tell_gone call it, from wait_until.
loop_drain() {
  while loop_next 0.05; do
    loop_handle || continue
    unknown "tell_agent: the Pi's side printed a $loop_step line as the driver waited for the agent"
  done
}

# stop_loopback: end the Pi's side (END, then the end of its input), and print each step of its
# cleanup as it comes, until its done line. A step that failed, an error, or no done line within
# 900 s is a FAIL (loop_failed): the driver cannot say that the unit was put back.
stop_loopback() {
  [[ -n $loop_pid ]] || return 0
  local deadline=$((SECONDS + 900)) left i
  loop_send END
  [[ -z $loop_in ]] || exec {loop_in}>&- 2>/dev/null
  loop_in=''
  while [[ $loop_unchanged == false && $loop_done == false ]]; do
    left=$((deadline - SECONDS))
    if ((left <= 0)) || [[ $loop_ended == true ]]; then
      printf 'FAIL: loopback: the Pi'"'"'s side printed no end of its cleanup (%s); read the unit'"'"'s .env, capture state and sessions by hand (docs/pi-setup.md, "Accept an agent'"'"'s join")\n' \
        "$(tail -n 1 "$work/loop.err" 2>/dev/null)" >&"$out_fd"
      loop_failed=true
      break
    fi
    loop_next "$left" || continue
    case $loop_step in
      unchanged)
        loop_unchanged=true
        note "loopback: on the Pi, $(jq -r '.error' <<<"$loop_json"); the driver changed nothing"
        ;;
      fail | error)
        printf 'FAIL: loopback: on the Pi, %s\n' "$(jq -r '.error' <<<"$loop_json")" >&"$out_fd"
        loop_failed=true
        ;;
      *) loop_handle || : ;;
    esac
  done
  [[ -z $loop_out ]] || exec {loop_out}<&- 2>/dev/null
  loop_out=''
  for ((i = 0; i < 50; i++)); do
    kill -0 "$loop_pid" 2>/dev/null || break
    sleep 0.1
  done
  kill "$loop_pid" 2>/dev/null
  wait "$loop_pid" 2>/dev/null
  loop_pid=''
}

# shellcheck disable=SC2329 # The EXIT trap calls it.
# The leave requests come before the loopback's cleanup, which deletes the meeting the agent listens to.
# A loopback cleanup that failed makes the exit status 1.
cleanup() {
  local session
  stop_probe
  for session in "${!asked[@]}"; do
    dispatch send-to-agent --session "$session" --body "$leave_text" --delivery "${delivery[$session]}" >/dev/null 2>&1 \
      && note "sent $session \"$leave_text\" as the driver stopped"
  done
  stop_loopback
  rm -rf -- "$work"
  [[ $loop_failed == false ]] || exit 1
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

# Each poll first takes what the Pi's side printed, and reads that the unit still records the
# meeting the driver started.
# shellcheck disable=SC2329 # wait_until calls it.
tell_listed() {
  loop_drain
  same_meeting tell_agent
  read_listening || unknown "tell_agent: $list_error"
  listening "$tell"
}
# shellcheck disable=SC2329 # wait_until calls it.
tell_gone() {
  loop_drain
  same_meeting tell_agent
  read_listening || unknown "tell_agent: $list_error"
  ! listening "$tell"
}

run_tell() {
  local started ms
  read_revisions
  read_dispatch_agents
  check_dispatch_agent "$tell"
  [[ -n ${title[$tell]} ]] || refuse "agent session $tell has no title in Dispatch, which the request names"
  make_clip ask "Whisper, ask ${title[$tell]} to join this meeting"
  make_clip filler "$filler_text"
  printf 'MODE: loopback, no person: the driver plays a synthesized request into the ALSA loopback on the Pi, in an ordinary session it starts and deletes after, with a filler clip each %s s\n' "$filler_s"
  start_loopback
  loop_take recording $((open_s + 600))
  meeting=$(jq -r '.session // empty' <<<"$loop_json")
  [[ $meeting =~ $session_re ]] || unknown "tell_agent: the Pi's side names no session id it records: $meeting"
  pass "loopback: the unit runs with its microphone and speaker on the ALSA loopback, and it records $meeting, which it opened on the filler after a plain POST /api/resume"
  read_test_flag "$meeting"
  [[ $test_flag == false ]] || unknown "tell_agent: the unit records $meeting as a test session, though it opened it on the filler after a plain POST /api/resume"
  read_listening || unknown "tell_agent: $list_error"
  ! listening "$tell" \
    || unknown "tell_agent: $tell is in the list of agents that listen to $meeting before the driver played its request, so the list cannot show the request"
  loop_send PLAY || unknown "tell_agent: the Pi's side took no PLAY ($(tail -n 1 "$work/loop.err" 2>/dev/null))"
  loop_take played 120
  ms=$(jq -r '.ms' <<<"$loop_json")
  asked[$tell]=1
  started=$SECONDS
  pass "tell_agent: played the request to $tell into the loopback, a $ms ms play"
  if wait_until 'the agent in the list' tell_listed; then
    pass "tell_agent: $tell is in the list of agents that listen to $meeting, $((SECONDS - started)) s after the request played"
    started=$SECONDS
    send_to "$tell" "$leave_text"
    if wait_until 'the agent gone' tell_gone; then
      pass "tell_agent: $tell left the list of agents that listen, $((SECONDS - started)) s after the leave request"
    else
      check_failed "tell_agent: $tell is still in the list of agents that listen $window s after the leave request"
    fi
  else
    check_failed "tell_agent: $tell is not in the list of agents that listen to $meeting within $window s of the request"
  fi
  note "loopback: played the filler clip $fillers times as the driver waited"
  stop_loopback
  [[ $loop_failed == false ]] || failed=true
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
