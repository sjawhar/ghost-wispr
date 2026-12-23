#!/usr/bin/env bash
# Exercise the acceptance of an office meeting's notes from an operator machine on the tailnet: play
# a recorded meeting into the Pi's loopback microphone (or take a meeting already recorded), merge
# its two sessions, choose "Delete text" on one known sentence, and check each notes version on
# Ghost Wispr's API, in the meeting's Drive file and among the notifications Envoy delivered: the
# checks c-notes, in its office form (no calendar event), and c-items. With --run, c-items' control
# runs first, on the pull request's citemscontrol build (deploy/pi/branch-run.sh --build
# citemscontrol), and every other check on its ordinary build.
set -uo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
# The office Pi's deployment settings (PI_HOST, PI_NATS_SERVER); GHOST_WISPR_PI_ENV names another
# file, as the tests do.
pi_env=${GHOST_WISPR_PI_ENV:-$script_dir/files/pi.env}
# shellcheck source=files/pi.env
source "$pi_env" || { printf 'cannot read the Pi deployment settings in %s\n' "$pi_env" >&2; exit 1; }
host=${GHOST_WISPR_HOST:-$PI_HOST}
self_test=false
given_meeting=
recording=
log_file=
issue_key=SANDBOX-1
phrase='purple elephant seventeen'
run_id=
# The script that starts a pull request's build on the Pi; GHOST_WISPR_BRANCH_RUN names another, as
# the tests do.
branch_run=${GHOST_WISPR_BRANCH_RUN:-$script_dir/branch-run.sh}
# The settings of the build the driver starts: the loopback as its microphone, and the voice on as
# GPT-Live. "Wispr, this meeting is about KEY" is a function of the exchange loop's voices (gptlive,
# dgagent); voice A (tts), which the release config runs, has none.
readonly build_settings=(--env GHOST_WISPR_MIC_DEVICE=Loopback --env GHOST_WISPR_VOICE_ENABLED=true
  --env GHOST_WISPR_VOICE_ENGINE=gptlive)
# The line the citemscontrol build logs for each meeting notes version it does not announce.
readonly control_drop_message='citemscontrol: meeting notes announcement not sent'
# The citemscontrol build's setting that names a file on the Pi holding the id of the one meeting
# whose emptied notes versions the build does not announce; with no file, or an empty one, it
# announces each version as the ordinary build does.
readonly control_file_setting=GHOST_WISPR_CITEMS_CONTROL_MEETING_FILE
readonly control_check='control: on the citemscontrol build, the count falls short by one'
readonly deploy_dir=/opt/ghost-wispr
readonly drive_api=https://www.googleapis.com/drive/v3
readonly drive_scope=https://www.googleapis.com/auth/drive.readonly
readonly google_doc_type=application/vnd.google-apps.document
# The loopback's device 1, whose sound comes out of device 0, which a build run with
# GHOST_WISPR_MIC_DEVICE=Loopback captures (docs/pi-setup.md, "Inject speech for acceptance").
readonly injection_device=plughw:CARD=Loopback,DEV=1
# The notes of a meeting are due within 15 minutes of the last refinement of its sessions.
readonly notes_bound_seconds=900
# A run of this many words of the transcript is a quote, as the notes' own check counts one
# (internal/meetingnotes, quoteRun).
readonly quote_run=10
# A run of this many words of the transcript in a notification is words of the meeting.
readonly words_run=3
readonly quotation_marks='"“”„‟«»‹›「」『』'
readonly poll_seconds=15
readonly play_poll_seconds=2
# The meeting closes 10 minutes after its last segment, and its notes wait for each refinement:
# a version is awaited past the 15-minute bound, so that a late one is measured late rather than
# not seen.
readonly version_attempts=180
readonly sync_attempts=60
# The publisher retries a failed publish for about two and a half minutes, and its sweep sends
# again what no publish delivered.
readonly notification_attempts=40
# A build that branch-run.sh started answers on its API within this many reads, play_poll_seconds
# apart.
readonly api_attempts=60
# Live transcription may join words with up to three marks, and a slug joins them with hyphens.
readonly separator='[^[:alnum:]]{1,3}'
# The payload fields of a meeting's summary_ready, as the Pi sends them (internal/envoy/publisher.go,
# sendMeeting, through eventPayload), none of which holds words.
readonly payload_keys='event_type payload_type session_id session_url started_at ended_at duration created_at version summary_preset summary_model meeting_id meeting_url event_id issues'

usage() {
  cat <<EOF
Usage: deploy/pi/accept-meeting.sh [--host HOST] [--log FILE] [--issue KEY] [--phrase TEXT] --run RUN_ID RECORDING
       deploy/pi/accept-meeting.sh [--host HOST] [--log FILE] [--issue KEY] [--phrase TEXT] RECORDING
       deploy/pi/accept-meeting.sh [--host HOST] [--log FILE] [--issue KEY] [--phrase TEXT] --meeting ID
       deploy/pi/accept-meeting.sh --self-test

Run from a tailnet member with curl, jq, nats and ssh to ghost-wispr@HOST, outside meetings, with
the loopback loaded on the Pi (sudo modprobe snd-aloop). With --run RUN_ID, a Release workflow run
of the pull request, the driver starts that run's builds itself, with gh signed in as branch-run.sh
needs: first its citemscontrol build, for c-items' control, and then its ordinary build, each as

  deploy/pi/branch-run.sh RUN_ID [--build citemscontrol] ${build_settings[*]}

and the citemscontrol build with --env $control_file_setting=FILE as well, a file
the driver makes in ghost-wispr's runtime directory on the Pi and removes when the control ends. It
stops the first before it starts the second; the Pi refuses that stop, and the driver starts no
second build, while a session records or a call holds it. Without --run, a build with meetings must
already run on the Pi with the loopback microphone and the voice on as GPT-Live, as that command
starts it, and c-items' control is UNKNOWN. The voice must be a loop voice (voice.engine gptlive or
dgagent): voice A (tts), which the release config runs, cannot record "Wispr, this meeting is about
KEY", and the driver stops at its setup when GET /api/config names it.

RECORDING is a WAV file on the Pi: an office meeting that says "Wispr" in its first half, which
opens the meeting; "Wispr, this meeting is about KEY", which names its issue; and, after that, once
and as a decision the notes write, one sentence with the --phrase, whose words it says nowhere else
("The project name is purple elephant seventeen."). The driver plays it into the loopback
($injection_device), ends the session that records once the meeting holds it and starts another,
so the meeting holds two sessions, and ends the second when the recording ends. The meeting closes
10 minutes later.

c-notes: the first notes version, in the notes' shape, with times in the meeting and no quote,
naming KEY, on the API and in the meeting's Drive file within 15 minutes of the last refinement of
its sessions, which the Pi's journal times. Its control: copies of the notes with a quoted sentence
of the transcript planted, with and without quotation marks, must fail the shape check. Then the
merge of the meeting's sessions (POST /api/sessions/merge) and the version after it: the same
checks, timed from the merged session's refinement, and its notes must replace the old ones. A
version that never comes is judged from the reads: FAILED when the meeting answered with no notes
more than 15 minutes after the last refinement completed; UNKNOWN when no read of the meeting
answered, or no refinement's completion was read.

c-items: "Delete text" on the segment that holds the phrase, and the version after it, whose notes,
items and Drive file must hold no word of the phrase. Then the summary_ready notifications that
the Envoy hub's NATS server ($PI_NATS_SERVER) delivered from the start of the run to a nats sub on
this machine (the Pi publishes them with its own Envoy credential, which stays in its process; the
Drive reads use the Pi's own Google credential, on the Pi): exactly one for
each version the API lists (1 to its notes_version), the deletion's included, each with the
session's id and route, the meeting's id and route, the notes' preset (meeting_notes), no calendar
event, KEY among its issues, and no words of the meeting; each route answers with the meeting, and
the newest without the phrase. Its control, run first with --run: the recording played into the
citemscontrol build, which announces no emptied notes version of the one meeting whose id its
control file (FILE above) holds, and "Delete text" on the phrase's segment, with no merge, once
the driver has written the control's meeting into that file, so the deletion's version is the one
empty version; the same count of the same subscriber's notifications must fall short by that
version alone, and the build's journal must name it as not sent.

--run RUN_ID   the Release workflow run of the pull request whose builds the driver starts on the
               Pi (PI_HOST of the deployment settings) with branch-run.sh. Needs a RECORDING, which
               it plays once into each build.
--meeting ID   use meeting ID, already recorded, whose sessions have ended, and that holds two or
               more, instead of playing a recording. A version made before the run's subscriber
               started is not seen, so c-items is UNKNOWN for each: give a meeting with no notes yet.
--issue KEY    the issue the meeting names (default $issue_key).
--phrase TEXT  the known sentence's words (default "$phrase"): its first two words in a row find
               its segment, and no word of it of four or more letters may remain afterwards.
--log FILE     keep the run's output in FILE (default accept-meeting-<UTC time>.log here).
--self-test    run every check against planted fixtures, with no network and no Pi.
EOF
}

fail() {
  printf 'meeting notes acceptance: %s\n' "$*" >&2
  exit 1
}

# Each check returns 0 (PASS), 1 (FAILED) or 2 (UNKNOWN: the read could not see what it looks
# for) and sets reason.
reason=
round_lines=()
round_failed=0
round_unknown=0

round_reset() {
  round_lines=()
  round_failed=0
  round_unknown=0
}

# check NAME CHECK ARGS...: run one check and record its line in the current round.
check() {
  local name=$1 result
  shift
  reason=
  "$@"
  result=$?
  case "$result" in
    0) round_lines+=("PASS: $name: $reason") ;;
    1)
      round_lines+=("FAILED: $name: $reason")
      round_failed=$((round_failed + 1))
      ;;
    *)
      round_lines+=("UNKNOWN: $name: $reason")
      round_unknown=$((round_unknown + 1))
      ;;
  esac
  return 0
}

# note NAME TEXT: a NOTE line in the current round: what a check could not read, and why. It
# changes no result.
note() {
  round_lines+=("NOTE: $1: $2")
}

# last_result: 0 when the current round's last check passed, else 1.
last_result() {
  if [[ "${round_lines[-1]}" == PASS:* ]]; then
    printf 0
  else
    printf 1
  fi
}

round_result() {
  if (( round_failed > 0 )); then
    return 1
  fi
  if (( round_unknown > 0 )); then
    return 2
  fi
  return 0
}

print_round() {
  local row=$1 line
  for line in "${round_lines[@]}"; do
    printf '%s %s\n' "$row" "$line"
  done
}

# worse A B: the worse of two results, FAILED over UNKNOWN over PASS.
worse() {
  if (( $1 == 1 || $2 == 1 )); then
    printf 1
  elif (( $1 != 0 || $2 != 0 )); then
    printf 2
  else
    printf 0
  fi
}

matches() {
  LC_ALL=C grep -Eiq -- "$2" <<<"$1"
}

blank() {
  [[ -z "${1//[[:space:]]/}" ]]
}

one_line() {
  local text=${1//$'\t'/=}
  printf '%s' "${text//$'\n'/, }"
}

# tokens TEXT: TEXT's words in lower case, one space between each: a Markdown file and Drive's
# text export of it read alike, whatever marks, line ends or byte order mark each has.
tokens() {
  LC_ALL=C tr '[:upper:]' '[:lower:]' <<<"$1" | LC_ALL=C tr -cs '[:alnum:]' ' ' | sed 's/^ //; s/ $//'
}

# epoch TIME: an RFC 3339 time as seconds since the epoch; nothing when it is not one.
epoch() {
  [[ -n "$1" ]] && date -u -d "$1" +%s 2>/dev/null
}

field() {
  jq -r --arg f "$2" '.[$f] // "" | tostring' <<<"$1" 2>/dev/null
}

session_field() {
  jq -r --arg f "$2" '.session[$f] // "" | tostring' <<<"$1" 2>/dev/null
}

segment_texts() {
  jq -r '.segments[]?.text // empty' <<<"$1" 2>/dev/null
}

# result DIR NAME: one file of the evidence the Pi returned; nothing when it is missing.
result() {
  if [[ -f "$1/$2" ]]; then
    printf '%s' "$(<"$1/$2")"
  fi
}

# notes_fields: a jq filter that gives each text field of the notes as [name, text], named
# as the notes' own check names them.
read -r -d '' notes_fields <<'EOF'
def list(f): f | if type == "array" then . else [] end;
def fields:
  (list(.bottom_line) | range(0; length) as $i | ["bottom line statement \($i + 1)", .[$i]]),
  (list(.attendees) | range(0; length) as $i | ["attendee \($i + 1)", .[$i].name]),
  (list(.decisions) | range(0; length) as $i | .[$i] as $d
    | ["decision \($i + 1)", $d.text], ["decision \($i + 1)'s time", $d.time]),
  (list(.action_items) | range(0; length) as $i | .[$i] as $a
    | ["action item \($i + 1)", $a.text], ["action item \($i + 1)'s time", $a.time],
      ["action item \($i + 1)'s owner", $a.owner], ["action item \($i + 1)'s date", $a.due]),
  (list(.open_questions) | range(0; length) as $i | .[$i] as $q
    | ["open question \($i + 1)", $q.text], ["open question \($i + 1)'s time", $q.time],
      ["open question \($i + 1)'s owner", $q.owner]),
  (list(.topics) | range(0; length) as $i | .[$i] as $t | ["topic \($i + 1)'s title", $t.title], ["topic \($i + 1)", $t.body]),
  (list(.issues) | range(0; length) as $i | ["issue \($i + 1)", .[$i]]);
EOF

# shape_filter: the notes' shape, one problem a line: a bottom line of 3 to
# 5 statements; each attendee named, with how; each decision with text, a time and one of the six
# statuses; each action item and open question with text and a time; each topic with a title and
# a body; and no quotation mark in any field.
read -r -d '' shape_filter <<'EOF'
def blank: (type != "string") or (test("\\S") | not);
def timed: (type == "string") and test("^[0-9]+:[0-5][0-9]:[0-5][0-9]$");
def statuses: ["decided", "agreed direction", "proposed", "disputed", "set aside", "open"];
(if (.bottom_line | type) != "array" then "the notes have no bottom line"
 elif (.bottom_line | length) < 3 or (.bottom_line | length) > 5 then "the bottom line has \(.bottom_line | length) statements, not 3 to 5"
 else empty end),
(list(.bottom_line) | range(0; length) as $i | select(.[$i] | blank) | "bottom line statement \($i + 1) is empty"),
(list(.attendees) | range(0; length) as $i | .[$i]
  | select((.name | blank) or ((.how_named == "mentioned" or .how_named == "inferred") | not))
  | "attendee \($i + 1) has no name, or no way it was named"),
(list(.decisions) | range(0; length) as $i | .[$i]
  | (select(.text | blank) | "decision \($i + 1) has no text"),
    (select(.time | timed | not) | "decision \($i + 1) has no time in the meeting as H:MM:SS"),
    (.status as $s | select([statuses[] | select(. == $s)] | length == 0)
      | "decision \($i + 1) has no status of the six: \(statuses | join(", "))")),
(list(.action_items) | range(0; length) as $i | .[$i]
  | (select(.text | blank) | "action item \($i + 1) has no text"),
    (select(.time | timed | not) | "action item \($i + 1) has no time in the meeting as H:MM:SS")),
(list(.open_questions) | range(0; length) as $i | .[$i]
  | (select(.text | blank) | "open question \($i + 1) has no text"),
    (select(.time | timed | not) | "open question \($i + 1) has no time in the meeting as H:MM:SS")),
(list(.topics) | range(0; length) as $i | .[$i]
  | select((.title | blank) or (.body | blank)) | "topic \($i + 1) has no title or no body"),
(fields | select(.[1] | type == "string" and test("[" + $marks + "]")) | "the notes quote: a quotation mark in \(.[0])")
EOF

# shared_runs N TRANSCRIPT FIELDS: each FIELDS line ("name<TAB>text") whose text has a run of N
# words in a row of a TRANSCRIPT line, read as the notes' own check reads words: in lower case,
# split at each mark but the apostrophe.
shared_runs() {
  LC_ALL=C awk -F '\t' -v n="$1" '
    function norm(t) { t = tolower(t); gsub(/[^[:alnum:]\047]+/, " ", t); sub(/^ +/, "", t); sub(/ +$/, "", t); return t }
    function run(w, i,   r, j) { r = w[i]; for (j = 1; j < n; j++) r = r " " w[i + j]; return r }
    FNR == NR { k = split(norm($0), w, " "); for (i = 1; i + n - 1 <= k; i++) runs[run(w, i)] = 1; next }
    { k = split(norm($2), w, " "); for (i = 1; i + n - 1 <= k; i++) if (run(w, i) in runs) { print $1; break } }
  ' <(printf '%s\n' "$2") <(printf '%s\n' "$3")
}

# notes_field_lines NOTES: each text field of the notes as "name<TAB>text", on one line.
notes_field_lines() {
  jq -r "$notes_fields"' fields | select(.[1] | type == "string")
    | "\(.[0])\t\(.[1] | split("\n") | join(" ") | split("\t") | join(" "))"' <<<"$1" 2>/dev/null
}

# check_notes_shape NOTES TRANSCRIPT: NOTES (the notes JSON value) are in the notes' shape and quote
# nobody: no quotation mark, and no run of quote_run words of a TRANSCRIPT line.
check_notes_shape() {
  local notes=$1 transcript=$2 kind problems quoted
  kind=$(jq -r 'type' <<<"$notes" 2>/dev/null) || kind=
  case "$kind" in
    object) ;;
    null)
      reason='the notes are empty'
      return 1
      ;;
    '')
      reason='the notes could not be read'
      return 2
      ;;
    *)
      reason="the notes are a JSON $kind, not an object"
      return 1
      ;;
  esac
  if blank "$transcript"; then
    reason='no transcript was read, so a quote of it cannot be seen'
    return 2
  fi
  problems=$(jq -r --arg marks "$quotation_marks" "$notes_fields$shape_filter" <<<"$notes" 2>/dev/null) || {
    reason='the notes could not be checked'
    return 2
  }
  quoted=$(shared_runs "$quote_run" "$transcript" "$(notes_field_lines "$notes")")
  if [[ -n "$quoted" ]]; then
    problems+=$'\n'$(sed "s/\$/ repeats $quote_run or more words in a row of the transcript/; s/^/the notes quote: /" <<<"$quoted")
  fi
  problems=$(sed '/^$/d' <<<"$problems")
  if [[ -n "$problems" ]]; then
    reason=$(one_line "$problems")
    return 1
  fi
  reason="a bottom line of $(jq '.bottom_line | length' <<<"$notes"), each item with its time, and no quote"
  return 0
}

# check_notes_times NOTES SPAN: the notes give times: at least one decision, action item or open
# question, each at a time no later than SPAN seconds into the meeting (when SPAN is known).
check_notes_times() {
  local notes=$1 span=$2 count late
  count=$(jq -er '[(.decisions // [])[], (.action_items // [])[], (.open_questions // [])[]] | length' <<<"$notes" 2>/dev/null) || {
    reason='the notes could not be read'
    return 2
  }
  if (( count == 0 )); then
    reason='the notes hold no decision, action item or open question, so they show no time'
    return 2
  fi
  if [[ ! "$span" =~ ^[0-9]+$ ]]; then
    reason="$count decisions, action items and open questions, each with a time; the meeting's length could not be read, so no time is compared with it"
    return 0
  fi
  late=$(jq -r --argjson span "$span" "$notes_fields"'
    fields | select(.[0] | endswith("'"'"'s time")) | select(.[1] | type == "string" and test("^[0-9]+:[0-5][0-9]:[0-5][0-9]$"))
    | select(.[1] | split(":") | map(tonumber) | .[0] * 3600 + .[1] * 60 + .[2] > $span) | "\(.[0]) \(.[1])"' <<<"$notes" 2>/dev/null)
  if [[ -n "$late" ]]; then
    reason="past the meeting's end, $span s in: $(one_line "$late")"
    return 1
  fi
  reason="$count decisions, action items and open questions, each at a time within the meeting's $span s"
  return 0
}

# check_meeting_ended DETAIL: the meeting has ended, by a wrap-up, by silence or by the operator.
check_meeting_ended() {
  local end_at end_reason
  end_at=$(field "$1" end_at)
  end_reason=$(field "$1" end_reason)
  if blank "$end_at"; then
    reason='the meeting has no end'
    return 1
  fi
  case "$end_reason" in
    wrapup | silence) ;;
    '') end_reason="the operator's bounds" ;;
    *)
      reason="it ended at $end_at by $end_reason, which an office meeting has no way to"
      return 1
      ;;
  esac
  reason="ended at $end_at ($end_reason)"
  return 0
}

# check_issue_named DETAIL KEY: the meeting and its notes both name issue KEY.
check_issue_named() {
  local in_notes in_meeting
  in_notes=$(jq -er --arg k "$2" '[.notes.issues[]? | select(. == $k)] | length' <<<"$1" 2>/dev/null) || in_notes=
  in_meeting=$(jq -er --arg k "$2" '[.issues[]? | select(.key == $k)] | length' <<<"$1" 2>/dev/null) || in_meeting=
  if [[ -z "$in_notes" || -z "$in_meeting" ]]; then
    reason='the meeting could not be read'
    return 2
  fi
  if (( in_notes == 0 )); then
    reason="the notes' issues do not name $2"
    return 1
  fi
  if (( in_meeting == 0 )); then
    reason="the meeting's issues do not name $2"
    return 1
  fi
  reason="the meeting and its notes name $2"
  return 0
}

# check_drive_notes DIR MARKDOWN: the meeting's Drive folder holds one Markdown file, and it reads
# word for word as MARKDOWN, the API's notes_markdown.
check_drive_notes() {
  local dir=$1 markdown=$2 code listing files count id name mime text drive api drive_words=() api_words=() index
  code=$(result "$dir" folder.list.code)
  listing=$(result "$dir" folder.list.body)
  if [[ "$code" != 200 ]]; then
    reason="the folder list answered ${code:-nothing}$(token_problem "$dir")"
    return 2
  fi
  if ! jq -e '.files | type == "array"' >/dev/null 2>&1 <<<"$listing"; then
    reason='the folder list returned no file list'
    return 2
  fi
  if jq -e 'has("nextPageToken")' >/dev/null 2>&1 <<<"$listing"; then
    reason='the folder list has more pages, so it is not the whole folder'
    return 2
  fi
  files=$(jq -r '.files[] | select(.name | endswith(".md")) | [.id, .name, .mimeType] | @tsv' <<<"$listing")
  count=$(grep -c . <<<"$files")
  if (( count != 1 )); then
    reason="the folder holds $count Markdown files$( ((count > 0)) && printf ': %s' "$(one_line "$(cut -f2 <<<"$files")")"); a version must replace the one file"
    return 1
  fi
  IFS=$'\t' read -r id name mime <<<"$files"
  if [[ "$mime" == "$google_doc_type" ]]; then
    code=$(result "$dir" "file.$id.export.code")
    text=$(result "$dir" "file.$id.export.body")
  else
    code=$(result "$dir" "file.$id.media.code")
    text=$(result "$dir" "file.$id.media.body")
  fi
  if [[ "$code" != 200 ]] || blank "$text"; then
    reason="$name ($id) answered ${code:-nothing}$(blank "$text" && printf ', with nothing in it')"
    return 2
  fi
  if blank "$markdown"; then
    reason="the API gave no notes_markdown to compare $name with"
    return 2
  fi
  drive=$(tokens "$text")
  api=$(tokens "$markdown")
  if [[ "$drive" == "$api" ]]; then
    reason="$name ($id) reads word for word as the API's notes_markdown"
    return 0
  fi
  read -ra drive_words <<<"$drive"
  read -ra api_words <<<"$api"
  for (( index = 0; index < ${#drive_words[@]} && index < ${#api_words[@]}; index++ )); do
    [[ "${drive_words[index]}" == "${api_words[index]}" ]] || break
  done
  reason="$name ($id) differs from the API's notes_markdown at word $((index + 1)): Drive has \"${drive_words[*]:index:6}\", the API \"${api_words[*]:index:6}\""
  return 1
}

token_problem() {
  local error
  error=$(result "$1" token.error)
  [[ -z "$error" ]] || printf ' (Drive token: %s)' "$(one_line "$error")"
}

# check_within_bound REFINED_AT SOURCE UNSEEN_AT SEEN_AT: a version was there no later than
# notes_bound_seconds after the last refinement completed (REFINED_AT). SEEN_AT is the first read
# that showed it, UNSEEN_AT the last read before that did not; between them is when it came.
# SOURCE is journal, or read when no journal line timed a refinement and the first read that
# showed it completed stands in, which can be later than the completion: then a version no read
# after it found missing may have come before it, and cannot be timed.
check_within_bound() {
  local refined=$1 source=$2 unseen=$3 seen=$4 limit=''
  if [[ ! "$refined" =~ ^[0-9]+$ ]]; then
    reason="no time of the last refinement's completion was read"
    return 2
  fi
  if [[ "$source" == read ]]; then
    limit="; timed from the first read that showed the refinement completed, as the Pi's journal holds no line of its completion, so it may have come later after it than this says"
    if [[ ! "$unseen" =~ ^[0-9]+$ ]] || (( unseen < refined )); then
      reason="no read after the first that showed the refinement completed found the version missing, so when it came is not known$limit"
      return 2
    fi
  fi
  if [[ "$seen" =~ ^[0-9]+$ ]] && (( seen - refined <= notes_bound_seconds )); then
    reason="there at most $((seen - refined)) s after the last refinement completed$limit"
    return 0
  fi
  if [[ "$unseen" =~ ^[0-9]+$ ]] && (( unseen - refined > notes_bound_seconds )); then
    reason="not there $((unseen - refined)) s after the last refinement completed, past the bound of $notes_bound_seconds s$limit"
    return 1
  fi
  if [[ ! "$seen" =~ ^[0-9]+$ ]]; then
    reason="never read there, and the last read came within $notes_bound_seconds s of the refinement$limit"
    return 2
  fi
  reason="it came between $((${unseen:-$refined} - refined)) s and $((seen - refined)) s after the last refinement completed, which straddles the bound of $notes_bound_seconds s$limit"
  return 2
}

# check_replaces OLD NEW: NEW, the notes_markdown of a version made after a merge, replaces OLD's
# notes rather than holding them: OLD's words are not all of them still there, in order.
check_replaces() {
  local old new
  old=$(tokens "$1")
  new=$(tokens "$2")
  if [[ -z "$old" || -z "$new" ]]; then
    reason='a version has no notes_markdown to compare'
    return 2
  fi
  if [[ "$old" == "$new" ]]; then
    reason="the new version's notes read word for word as the old's, so whether they replaced them cannot be seen"
    return 2
  fi
  if [[ " $new " == *" $old "* ]]; then
    reason="the new version's notes hold the old version's whole, with more beside them"
    return 1
  fi
  reason="the old version's notes are gone from the new version"
  return 0
}

# quotable_sentence TRANSCRIPT: the first transcript line with quote_run or more words.
quotable_sentence() {
  LC_ALL=C awk -v n="$quote_run" '{ t = $0; gsub(/[^[:alnum:]\047]+/, " ", t); if (split(t, w, " ") >= n) { print; exit } }' <<<"$1"
}

# check_quote_control NOTES TRANSCRIPT: the shape check's negative control. Copies of NOTES with a
# sentence of the transcript planted in the bottom line, in quotation marks and without them, must
# each fail it; one that passes shows the check cannot see a quote.
check_quote_control() {
  local notes=$1 transcript=$2 sentence marked unmarked marked_status unmarked_status marked_reason
  if [[ "$(jq -r 'type' <<<"$notes" 2>/dev/null)" != object ]]; then
    reason='no notes to plant a quote in'
    return 2
  fi
  sentence=$(quotable_sentence "$transcript")
  if [[ -z "$sentence" ]]; then
    reason="no transcript line has $quote_run words to plant"
    return 2
  fi
  # shellcheck disable=SC1111 # The quotation marks are the ones the control plants.
  marked=$(jq -c --arg s "“$sentence”" '.bottom_line[0] = $s' <<<"$notes")
  unmarked=$(jq -c --arg s "$sentence" '.bottom_line[0] = $s' <<<"$notes")
  check_notes_shape "$marked" "$transcript"
  marked_status=$?
  marked_reason=$reason
  check_notes_shape "$unmarked" "$transcript"
  unmarked_status=$?
  if (( marked_status == 1 && unmarked_status == 1 )); then
    reason="a copy with \"$sentence\" planted in quotation marks fails the shape check ($marked_reason), and so does one with it unmarked ($reason)"
    return 0
  fi
  reason="a copy with a planted quote did not fail the shape check (in quotation marks: $marked_reason; unmarked: $reason), so the check may not see a quote"
  return 2
}

check_present() {
  if blank "$1"; then
    reason='nothing was read'
    return 2
  fi
  if matches "$1" "$2"; then
    reason='the phrase is there'
    return 0
  fi
  reason='the phrase is not there'
  return 1
}

# check_noted TEXT TRACE: before the delete, a read that holds the phrase only if the summarizer
# chose to write it there. Either answer passes, and the reason says which.
check_noted() {
  if blank "$1"; then
    reason='nothing was read'
    return 2
  fi
  if matches "$1" "$2"; then
    reason='the phrase is there, so the check after the delete must find it gone'
    return 0
  fi
  reason='the phrase is not there; the summarizer did not write it here'
  return 0
}

# check_absent TEXT TRACE [BEFORE]: after the delete, no word of the phrase. BEFORE is the result
# of the same read before the delete: 1 when the phrase was not there, so its absence shows nothing.
check_absent() {
  local text=$1 trace=$2 before=${3:-0}
  if blank "$text"; then
    reason='nothing was read, so absence shows nothing'
    return 2
  fi
  if matches "$text" "$trace"; then
    reason="a word of the phrase is still there: $(LC_ALL=C grep -Eio -- "$trace" <<<"$text" | head -n 3 | tr '\n' ' ')"
    return 1
  fi
  if [[ "$before" != 0 ]]; then
    reason='no word of the phrase, but the same read did not hold it before the delete, so its absence shows nothing'
    return 2
  fi
  reason='no word of the phrase'
  return 0
}

# notes_text DETAIL: what a version's notes say: the notes_markdown and each text field of the notes.
notes_text() {
  field "$1" notes_markdown
  printf '\n'
  notes_field_lines "$(jq -c '.notes' <<<"$1" 2>/dev/null)" | cut -f2
}

item_texts() {
  jq -r '.items[]?.text // empty' <<<"$1" 2>/dev/null
}

# notifications LOG: each summary_ready envelope the subscriber received (one JSON a line, as
# nats sub --raw prints them) as {event_id, message, payload}, the payload read from its string.
notifications() {
  jq -cR 'fromjson? | select(type == "object")
    | {event_id: (.event_id // ""), message: (.payload_summary // ""),
       payload: (.payload | if type == "string" then (fromjson? // null) elif type == "object" then . else null end)}
    | select((.payload | type) == "object" and (.payload.event_type // "") == "summary_ready")' "$1" 2>/dev/null
}

# meeting_notifications NOTIFICATIONS ID: the notifications of meeting ID, as one JSON array.
meeting_notifications() {
  jq -cs --arg id "$2" 'map(select(.payload.meeting_id == $id))' <<<"$1" 2>/dev/null
}

# check_notification_count NOTIFICATIONS LAST BASELINE: exactly one notification in NOTIFICATIONS
# (a JSON array of one meeting's) for each version 1 to LAST, and none for another. A version no
# later than BASELINE was made before the subscriber started, so its absence is UNKNOWN.
check_notification_count() {
  local list=$1 last=$2 baseline=${3:-0} versions total version count failed='' unknown='' extra
  if [[ ! "$last" =~ ^[1-9][0-9]*$ ]]; then
    reason="Ghost Wispr lists no notes version (notes_version ${last:-unread})"
    return 2
  fi
  versions=$(jq -r '.[] | .payload.version // "" | tostring' <<<"$list" 2>/dev/null) || {
    reason='the delivered list could not be read'
    return 2
  }
  total=$(grep -c . <<<"$versions")
  if (( total == 0 )); then
    reason='no notification of the meeting arrived, and a subscriber that saw nothing cannot be told from a publisher that sent nothing'
    return 2
  fi
  for (( version = 1; version <= last; version++ )); do
    count=$(grep -cFx -- "$version" <<<"$versions")
    if (( count > 1 )); then
      failed+="version $version arrived $count times; "
    elif (( count == 0 && version <= baseline )); then
      unknown+="version $version was made before the subscriber started and was not seen; "
    elif (( count == 0 )); then
      failed+="no notification for version $version; "
    fi
  done
  extra=$(grep -vxE "[1-9][0-9]*" <<<"$versions"; grep -xE '[1-9][0-9]*' <<<"$versions" | awk -v last="$last" '$1 > last')
  if [[ -n "$extra" ]]; then
    failed+="a notification names version $(one_line "$(sort -u <<<"$extra")"), which Ghost Wispr does not list; "
  fi
  if [[ -n "$failed" ]]; then
    reason="$failed(versions 1 to $last listed, $total notifications delivered)"
    return 1
  fi
  if [[ -n "$unknown" ]]; then
    reason="$unknown(versions 1 to $last listed, $total notifications delivered)"
    return 2
  fi
  reason="one notification for each of versions 1 to $last"
  return 0
}

# dropped_versions JOURNAL ID: the versions of meeting ID that the citemscontrol build's JOURNAL
# lines say it did not announce, one a line, in order.
dropped_versions() {
  jq -Rr --arg id "$2" --arg message "$control_drop_message" 'fromjson? | select(type == "object"
    and .message == $message and .meeting_id == $id) | .version | tostring' <<<"$1" 2>/dev/null | sort -n -u
}

# check_control_shortfall NOTIFICATIONS LAST DELETION JOURNAL ID: c-items' control, on the
# citemscontrol build, which announces no emptied version of meeting ID once its control file names
# ID. The count check of NOTIFICATIONS (the subscriber's notifications of meeting ID, a JSON array)
# for versions 1 to LAST must fail by DELETION alone, the version "Delete text" emptied, with no
# notification of it; and the build's JOURNAL (empty when it could not be read) must name DELETION,
# and no other version of ID, as not sent. A count that does not fall short shows nothing, so it is
# UNKNOWN; so is one short of more versions when the journal names each as not sent, as a
# refinement that empties the notes makes one. A count short of a version the build sent, or with a
# version twice, is a loss the build did not plant, so it fails.
check_control_shortfall() {
  local list=$1 last=$2 deletion=$3 journal=$4 id=$5 status count_reason irregular dropped entry missing='' others=''
  if [[ ! "$deletion" =~ ^[1-9][0-9]*$ || ! "$last" =~ ^[1-9][0-9]*$ ]] || (( last < deletion )); then
    reason="no version of the deletion is known (deletion ${deletion:-none}, last version ${last:-none})"
    return 2
  fi
  check_notification_count "$list" "$last" 0
  status=$?
  count_reason=$reason
  if (( status == 0 )); then
    reason="the count did not fall short on the citemscontrol build ($count_reason), so it may not see a version whose announcement was dropped"
    return 2
  fi
  if (( status != 1 )); then
    reason="the count could not be read on the citemscontrol build: $count_reason"
    return 2
  fi
  irregular=$(jq -r --argjson last "$last" '[.[] | .payload.version // "" | tostring] as $seen
    | [range(1; $last + 1) | tostring as $v | ([$seen[] | select(. == $v)] | length) as $n | select($n != 1) | "\($v):\($n)"]
      + [$seen[] | select((test("^[1-9][0-9]*$") and (tonumber <= $last)) | not) | "\(.):extra"]
    | unique | join(" ")' <<<"$list" 2>/dev/null)
  dropped=$(dropped_versions "$journal" "$id" | paste -sd ' ')
  if [[ "$irregular" != "$deletion:0" ]]; then
    for entry in $irregular; do
      if [[ "$entry" == *:0 ]]; then
        missing+="${entry%:0}"$'\n'
      else
        others+="$entry "
      fi
    done
    missing=$(sort -n <<<"$missing" | sed '/^$/d' | paste -sd ' ')
    if [[ -z "$others" && " $missing " == *" $deletion "* && "$missing" == "$dropped" ]]; then
      reason="on the citemscontrol build the count falls short by versions $missing, and the build's journal names each as not sent: an empty version besides the deletion's, so the control does not show the deletion's alone ($count_reason)"
      return 2
    fi
    reason="on the citemscontrol build the count fails otherwise than by the deletion's version $deletion alone, which is a loss the build did not plant: $count_reason; the build's journal names ${dropped:-no version} of meeting $id as not sent"
    return 1
  fi
  if blank "$journal"; then
    reason="the count falls short by the deletion's version $deletion ($count_reason), but the citemscontrol build's journal could not be read, so whether the build dropped it is not known"
    return 2
  fi
  if [[ "$dropped" != "$deletion" ]]; then
    reason="the count falls short by the deletion's version $deletion ($count_reason), but the citemscontrol build's journal names ${dropped:-no version} of meeting $id as not sent, so the missing notification is not the one it dropped"
    return 2
  fi
  reason="on the citemscontrol build the count falls short by one, as it must: $count_reason; the build's journal names version $deletion of meeting $id as not sent"
  return 0
}

# check_notification_fields NOTIFICATION ID SESSIONS KEY: one notification of meeting ID names a
# session SESSIONS (a JSON array) holds, and that session's route (session_url), or the meeting's
# own id and no session route once no session is left; the meeting and its route, its version, the
# notes' preset, no calendar event, and issue KEY. Its model (summary_model) is not asked for: an
# emptied version, which no model made, has none.
check_notification_fields() {
  local problems
  problems=$(jq -r --arg id "$2" --argjson sessions "$3" --arg key "$4" '.payload as $p
    | ($p.session_id // "") as $s | ($p.session_url // "") as $l | ($p.meeting_url // "") as $u
    | (if $s == "" then "no session_id"
       elif ([$sessions[] | select(. == $s)] | length) == 0 then "session_id \($s) is none of the meeting'"'"'s sessions"
       elif $s == $id then (if $l != "" then "session_url \($l), but session_id names the meeting, which no session is left in" else empty end)
       elif ($l | startswith("https://") and endswith("/api/sessions/" + $s)) | not then "session_url \($l) is not the route of session \($s)"
       else empty end),
      (if ($p.meeting_id // "") != $id then "meeting_id \($p.meeting_id // "none") is not \($id)" else empty end),
      (if ($u | startswith("https://") and endswith("/api/meetings/" + $id)) | not then "meeting_url \($u) is not the meeting'"'"'s route" else empty end),
      (if ($p.version // "" | tostring | test("^[1-9][0-9]*$")) | not then "no version" else empty end),
      (if ($p.started_at // "") == "" then "no started_at" else empty end),
      (if ($p.summary_preset // "") != "meeting_notes" then "summary_preset \($p.summary_preset // "none") is not the notes'"'"' preset, meeting_notes" else empty end),
      (if ($p.event_id // "") != "" then "event_id \($p.event_id), but an office meeting has no calendar event" else empty end),
      (if ([($p.issues // "") | split(",")[] | select(. == $key)] | length) == 0 then "its issues (\($p.issues // "none")) do not name \($key)" else empty end)' \
    <<<"$1" 2>/dev/null) || {
    reason='the notification could not be read'
    return 2
  }
  if [[ -n "$problems" ]]; then
    reason=$(one_line "$problems")
    return 1
  fi
  reason="session $(jq -r '.payload.session_id' <<<"$1") at $(jq -r '.payload.session_url // "no route"' <<<"$1"), meeting $2 at $(jq -r '.payload.meeting_url' <<<"$1"), preset meeting_notes, no calendar event, issues $(jq -r '.payload.issues' <<<"$1")"
  return 0
}

# check_no_words NOTIFICATION TRANSCRIPT TRACE: a notification carries no words of the meeting:
# only the fields of a meeting's summary_ready (payload_keys), none holding a space; no run of
# words_run words of the transcript in them or in its one-line message; and no word of the deleted
# phrase (TRACE).
check_no_words() {
  local notification=$1 problems lines shared
  problems=$(jq -r --arg keys "$payload_keys" '($keys | split(" ")) as $allowed | .payload | to_entries[]
    | (.key as $k | select([$allowed[] | select(. == $k)] | length == 0) | "the payload carries \(.key)"),
      (select(.value | tostring | test("\\s")) | "\(.key) holds words: \(.value)")' <<<"$notification" 2>/dev/null) || {
    reason='the notification could not be read'
    return 2
  }
  lines=$(jq -r '"message\t\(.message)", (.payload | to_entries[] | "\(.key)\t\(.value | tostring)")' <<<"$notification" 2>/dev/null)
  shared=$(shared_runs "$words_run" "$2" "$lines")
  if [[ -n "$shared" ]]; then
    problems+=$'\n'"$(one_line "$shared") repeats $words_run or more words in a row of the transcript"
  fi
  if matches "$(cut -f2 <<<"$lines")" "$3"; then
    problems+=$'\n'"it holds a word of the deleted phrase"
  fi
  problems=$(sed '/^$/d' <<<"$problems")
  if [[ -n "$problems" ]]; then
    reason=$(one_line "$problems")
    return 1
  fi
  if blank "$2"; then
    reason='no transcript was read, so words of the meeting cannot be seen'
    return 2
  fi
  reason='only ids, times, its version, routes, preset, model and issue keys'
  return 0
}

# check_member_announcements NOTIFICATIONS SESSIONS: no session the meeting held (SESSIONS, a JSON
# array) announced a summary of its own: a summary_ready with no meeting_id.
check_member_announcements() {
  local own
  own=$(jq -rs --argjson sessions "$2" '.[] | select((.payload.meeting_id // "") == "")
    | .payload.session_id as $s | select([$sessions[] | select(. == $s)] | length > 0) | "\($s) version \(.payload.version // "none")"' <<<"$1" 2>/dev/null)
  if [[ -n "$own" ]]; then
    reason="a session of the meeting announced its own summary: $(one_line "$own")"
    return 1
  fi
  reason="no session of the meeting announced a summary of its own"
  return 0
}

# check_route CODE BODY ID: a notification's route answered with meeting ID.
check_route() {
  if [[ "$1" != 200 ]]; then
    reason="the route answered ${1:-nothing}"
    return 2
  fi
  if [[ "$(field "$2" id)" != "$3" ]]; then
    reason="the route answered with meeting $(field "$2" id), not $3"
    return 1
  fi
  reason="the route answers with meeting $3, notes version $(field "$2" notes_version)"
  return 0
}

# segment_ids_matching DETAIL PATTERN: the ids of refined segments (a transcript revision past 0,
# as the deletion takes) whose text holds PATTERN.
segment_ids_matching() {
  local id text
  while IFS=$'\t' read -r id text; do
    if [[ "$id" =~ ^[0-9]+$ ]] && matches "$text" "$2"; then
      printf '%s\n' "$id"
    fi
  done < <(jq -r '.segments[]? | select((.transcript_revision // 0) > 0) | [(.id | tostring), (.text // "")] | @tsv' <<<"$1" 2>/dev/null)
}

segment_revision() {
  jq -r --argjson id "$2" '[.segments[]? | select(.id == $id) | .transcript_revision] | if length == 1 then .[0] else empty end' <<<"$1" 2>/dev/null
}

# journal_refined_at JOURNAL ID: when the journal says session ID's refinement last completed, in
# seconds since the epoch; nothing when it holds no such line.
journal_refined_at() {
  epoch "$(jq -Rr --arg id "$2" 'fromjson? | select(type == "object" and .message == "batch refinement completed" and .session_id == $id)
    | .timestamp // empty' <<<"$1" 2>/dev/null | tail -n 1)"
}

# set_phrase TEXT: the patterns of the known sentence: its first two words in a row
# (phrase_pattern), and each of its words of four or more letters (phrase_trace).
set_phrase() {
  local words=() word distinct=()
  read -ra words <<<"$(tokens "$1")"
  (( ${#words[@]} >= 2 )) || return 1
  phrase_pattern="${words[0]}${separator}${words[1]}"
  for word in "${words[@]}"; do
    if [[ "$word" =~ ^[a-z]{4,}$ ]]; then
      distinct+=("$word")
    fi
  done
  (( ${#distinct[@]} > 0 )) || return 1
  phrase_trace="(^|[^[:alnum:]])($(IFS='|'; printf '%s' "${distinct[*]}"))([^[:alnum:]]|$)"
}

# remote_script REQUESTS [DEPLOY_DIR]: a bash script for the Pi that runs each request
# ("op<TAB>key<TAB>arg" lines) and writes its evidence as a tar stream on standard output. The
# Google credential stays on the Pi: the script reads it there, hands its token to curl through a
# pipe, and never writes or prints one.
remote_script() {
  local requests=$1 directory=${2:-$deploy_dir}
  printf 'requests=%q\ndeploy_dir=%q\ncredential_file=%q\ndrive_api=%q\ndrive_scope=%q\n' \
    "$requests" "$directory" "$directory/google-credentials.json" "$drive_api" "$drive_scope"
  cat <<'EOF'
set -u
umask 077
token=
token_state=new

auth_header() {
  printf 'header = "Authorization: %s %s"\n' "$1" "$2"
}

record_error() {
  printf '%s\n' "$2" >>"$out/$1.error"
}

# The Pi's X.509 workload identity: exchange the certificate for a federated token at the
# security token service, then impersonate the service account for a read-only Drive token.
mint_token() {
  local config cert key audience token_url subject_type impersonation_url der subject response code federated
  case "$token_state" in
    ready) return 0 ;;
    failed) return 1 ;;
  esac
  token_state=failed
  config=$(jq -r '.credential_source.certificate.certificate_config_location // empty' "$credential_file" 2>/dev/null)
  audience=$(jq -r '.audience // empty' "$credential_file" 2>/dev/null)
  token_url=$(jq -r '.token_url // empty' "$credential_file" 2>/dev/null)
  subject_type=$(jq -r '.subject_token_type // empty' "$credential_file" 2>/dev/null)
  impersonation_url=$(jq -r '.service_account_impersonation_url // empty' "$credential_file" 2>/dev/null)
  cert=
  key=
  if [ -n "$config" ]; then
    cert=$(jq -r '.cert_configs.workload.cert_path // empty' "$config" 2>/dev/null)
    key=$(jq -r '.cert_configs.workload.key_path // empty' "$config" 2>/dev/null)
  fi
  if [ -z "$cert" ] || [ -z "$key" ] || [ -z "$audience" ] || [ -z "$token_url" ] \
    || [ -z "$subject_type" ] || [ -z "$impersonation_url" ]; then
    record_error token "$credential_file or its certificate config lacks a field the token exchange needs"
    return 1
  fi
  der=$(openssl x509 -in "$cert" -outform DER | base64 -w 0)
  if [ -z "$der" ]; then
    record_error token "could not read the certificate $cert"
    return 1
  fi
  subject=$(jq -cn --arg certificate "$der" '[$certificate]')
  response=$(curl --silent --show-error --max-time 60 --cert "$cert" --key "$key" \
    --data-urlencode "audience=$audience" \
    --data-urlencode 'grant_type=urn:ietf:params:oauth:grant-type:token-exchange' \
    --data-urlencode 'requested_token_type=urn:ietf:params:oauth:token-type:access_token' \
    --data-urlencode 'scope=https://www.googleapis.com/auth/cloud-platform' \
    --data-urlencode "subject_token_type=$subject_type" \
    --data-urlencode "subject_token=$subject" \
    --write-out '\n%{http_code}' "$token_url" 2>>"$out/token.stderr")
  code=${response##*$'\n'}
  response=${response%$'\n'*}
  if [ "$code" != 200 ]; then
    record_error token "the security token exchange answered $code: $(printf '%s' "$response" | jq -r '.error_description // .error // "no detail"' 2>/dev/null)"
    return 1
  fi
  federated=$(printf '%s' "$response" | jq -r '.access_token // empty')
  response=$(curl --silent --show-error --max-time 60 --cert "$cert" --key "$key" \
    --config <(auth_header Bearer "$federated") \
    --header 'Content-Type: application/json' \
    --data "$(jq -cn --arg scope "$drive_scope" '{scope: [$scope], lifetime: "3600s"}')" \
    --write-out '\n%{http_code}' "$impersonation_url" 2>>"$out/token.stderr")
  code=${response##*$'\n'}
  response=${response%$'\n'*}
  if [ "$code" != 200 ]; then
    record_error token "the service account impersonation answered $code: $(printf '%s' "$response" | jq -r '.error.message // "no detail"' 2>/dev/null)"
    return 1
  fi
  token=$(printf '%s' "$response" | jq -r '.accessToken // empty')
  if [ -z "$token" ]; then
    record_error token 'the service account impersonation returned no token'
    return 1
  fi
  token_state=ready
}

# drive_call KEY DEST URL [CURL ARGS...]: one Drive API request; KEY.code holds its HTTP code.
drive_call() {
  local key=$1 dest=$2 url=$3
  shift 3
  if ! mint_token; then
    printf 'token' >"$out/$key.code"
    return
  fi
  curl --silent --show-error --globoff --max-time 300 \
    --config <(auth_header Bearer "$token") \
    --output "$dest" --write-out '%{http_code}' "$@" "$url" >"$out/$key.code" 2>>"$out/$key.stderr"
}

valid_id() {
  case "$1" in
    ''|*[!A-Za-z0-9_-]*) return 1 ;;
  esac
}

# drive_folder FOLDER: the folder's files; each Markdown file in it exported as text when it is a
# Google Doc, else downloaded.
drive_folder() {
  local folder=$1 id name mime
  if ! valid_id "$folder"; then
    record_error folder.list "not a Drive folder id: $folder"
    return
  fi
  drive_call folder.list "$out/folder.list.body" "$drive_api/files" --get \
    --data-urlencode "q='$folder' in parents and trashed = false" \
    --data-urlencode 'supportsAllDrives=true' --data-urlencode 'includeItemsFromAllDrives=true' \
    --data-urlencode 'pageSize=100' \
    --data-urlencode 'fields=nextPageToken,files(id,name,mimeType)'
  [ "$(cat "$out/folder.list.code")" = 200 ] || return
  jq -r '.files[]? | [.id, .name, .mimeType] | @tsv' "$out/folder.list.body" >"$work/folder-files" 2>/dev/null || return
  while IFS="$(printf '\t')" read -r id name mime; do
    valid_id "$id" || continue
    case "$name" in
      *.md) ;;
      *) continue ;;
    esac
    if [ "$mime" = application/vnd.google-apps.document ]; then
      drive_call "file.$id.export" "$out/file.$id.export.body" "$drive_api/files/$id/export?mimeType=text/plain"
    else
      drive_call "file.$id.media" "$out/file.$id.media.body" "$drive_api/files/$id?alt=media&supportsAllDrives=true"
    fi
  done <"$work/folder-files"
}

# journal SINCE: the recorder's journal lines since SINCE (seconds since the epoch), of the
# release's unit and of a branch build's: the units of ghost-wispr's user manager log to the one
# system journal.
journal() {
  if ! sudo -n journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service _SYSTEMD_USER_UNIT=ghost-wispr-branch.service \
    -o cat --no-pager --since "@$1" >"$out/journal.lines" 2>"$out/journal.stderr"; then
    record_error journal "journalctl failed: $(head -n 1 "$out/journal.stderr")"
  fi
}

# loopback: the ALSA playback cards, among which the loopback must be.
loopback() {
  aplay -l >"$out/loopback.cards" 2>>"$out/loopback.stderr" || record_error loopback 'aplay -l failed'
}

# recording PATH: the first and third four bytes of the recording: RIFF and WAVE for a WAV file.
recording() {
  if [ -f "$1" ] && [ -r "$1" ]; then
    { head -c 4 -- "$1"; printf ' '; tail -c +9 -- "$1" | head -c 4; } >"$out/recording.head"
  else
    record_error recording "no file the Pi can read at $1"
  fi
}

main() {
  local op key first
  out=$(mktemp -d) || exit 2
  work=$(mktemp -d) || exit 2
  trap 'rm -rf -- "$out" "$work"' EXIT
  if cd "$deploy_dir"; then
    while IFS="$(printf '\t')" read -r op key first; do
      case "$op" in
        '') ;;
        drive_folder) drive_folder "$first" ;;
        journal) journal "$first" ;;
        loopback) loopback ;;
        recording) recording "$first" ;;
        *) record_error "$key" "unknown request $op" ;;
      esac
    done <<<"$requests"
    printf 'done' >"$out/remote.ok"
  else
    record_error remote "cannot enter $deploy_dir"
  fi
  tar -C "$out" -cf - .
}

main </dev/null
EOF
}

remote_run() {
  ssh -o BatchMode=yes -o ConnectTimeout=10 "$remote" "$@"
}

# gather DIR REQUESTS: run the requests on the Pi and unpack its evidence into DIR.
gather() {
  remote_run 'bash -s' <<<"$(remote_script "$2")" | tar -x -C "$1" -f - 2>/dev/null
}

api_get() {
  curl --fail --silent --show-error --max-time 60 "$unit_url$1" 2>>"$scratch_dir/curl.err"
}

# api_send METHOD PATH OUT [JSON]: one write to the unit's API, its body in OUT; prints its HTTP
# code, 000 when nothing answered. A merge or a deletion runs through before it answers.
api_send() {
  local method=$1 path=$2 out=$3 data=${4:-} args
  args=(--silent --show-error --max-time 900 --request "$method" --output "$out" --write-out '%{http_code}')
  if [[ -n "$data" ]]; then
    args+=(--header 'Content-Type: application/json' --data "$data")
  fi
  curl "${args[@]}" "$unit_url$path" 2>>"$scratch_dir/curl.err" || true
}

meeting_detail() {
  api_get "/api/meetings/$meeting_id"
}

session_detail() {
  api_get "/api/sessions/$1"
}

# meeting_transcript DETAIL: the segment texts of each session of the meeting, one a line.
meeting_transcript() {
  local id
  while IFS= read -r id; do
    [[ -n "$id" ]] && segment_texts "$(session_detail "$id")"
  done < <(jq -r '.session_ids[]? // empty' <<<"$1" 2>/dev/null)
}

# meeting_span DETAIL: the meeting's length in seconds from its time origin, the earlier of its
# start and its first session's start, as the notes time it; nothing when a time is unread.
meeting_span() {
  local end start id first
  end=$(epoch "$(field "$1" end_at)") || return 0
  start=$(epoch "$(field "$1" start_at)") || return 0
  while IFS= read -r id; do
    first=$(epoch "$(session_field "$(session_detail "$id")" started_at)") || continue
    (( first < start )) && start=$first
  done < <(jq -r '.session_ids[]? // empty' <<<"$1" 2>/dev/null)
  printf '%s' "$((end - start))"
}

# wait_version AFTER: poll the meeting until it has ended and holds notes made at a generation past
# AFTER (-1 for any), reading each session's refinement as the notes wait for it. Sets
# version_detail; version_seen_at, the read that first showed the notes; version_unseen_at, the
# last read before it that answered with the meeting; version_answer, that read's meeting; and
# version_problem when it returns non-zero. A read that did not answer says nothing of the notes,
# so it times nothing.
wait_version() {
  local after=$1 attempt detail now id state
  version_detail='' version_seen_at='' version_unseen_at='' version_answer='' version_problem=''
  for (( attempt = 1; attempt <= version_attempts; attempt++ )); do
    now=$(date +%s)
    detail=$(meeting_detail) || detail=
    while IFS= read -r id; do
      [[ -n "$id" && -z "${refined_seen[$id]:-}" ]] || continue
      state=$(session_field "$(session_detail "$id")" refinement_status)
      case "$state" in
        completed) refined_seen[$id]=$now ;;
        failed | no_audio)
          version_problem="session $id's refinement ended $state"
          return 1
          ;;
      esac
    done < <(jq -r '.session_ids[]? // empty' <<<"$detail" 2>/dev/null)
    if jq -e --argjson after "$after" '(.end_at // "") != "" and .generation > $after
      and (.notes | type) == "object" and .notes_status == "completed"' >/dev/null 2>&1 <<<"$detail"; then
      version_detail=$detail
      version_seen_at=$now
      return 0
    fi
    if [[ "$(field "$detail" id)" == "$meeting_id" ]]; then
      version_answer=$detail
      version_unseen_at=$now
    fi
    sleep "$poll_seconds"
  done
  version_problem="no notes at a generation past $after in $((version_attempts * poll_seconds / 60)) minutes"
  if [[ -n "$version_answer" ]]; then
    version_problem+=": $(field "$version_answer" notes_status) at version $(field "$version_answer" notes_version) at the last read that answered"
  fi
  return 2
}

# wait_synced VERSION: poll the meeting until Drive holds notes version VERSION. Sets synced_detail,
# synced_seen_at and synced_unseen_at.
wait_synced() {
  local version=$1 attempt detail now
  synced_detail='' synced_seen_at='' synced_unseen_at=''
  for (( attempt = 1; attempt <= sync_attempts; attempt++ )); do
    now=$(date +%s)
    detail=$(meeting_detail) || detail=
    if [[ "$(field "$detail" notes_version)" != "$version" ]]; then
      return 2
    fi
    if [[ "$(field "$detail" sync_state)" == SYNCED && -n "$(field "$detail" gdrive_folder_id)" ]]; then
      synced_detail=$detail
      synced_seen_at=$now
      return 0
    fi
    synced_unseen_at=$now
    sleep "$poll_seconds"
  done
  return 2
}

# last_refinement JOURNAL SESSION...: the last completion of the sessions' refinements (refined_at),
# each from the journal, or from the first read that showed it completed (refined_source read).
last_refinement() {
  local journal=$1 id at
  shift
  refined_at=''
  refined_source=journal
  for id in "$@"; do
    at=$(journal_refined_at "$journal" "$id")
    if [[ -z "$at" ]]; then
      at=${refined_seen[$id]:-}
      refined_source='read'
    fi
    if [[ -z "$at" ]]; then
      refined_at=''
      return
    fi
    if [[ -z "$refined_at" ]] || (( at > refined_at )); then
      refined_at=$at
    fi
  done
}

# version_round LABEL: the evidence of the version wait_version found (version_detail): Drive's
# copy, the journal's refinement times and the transcript; then the version's c-notes checks.
# Sets round_detail to the meeting read with Drive's evidence.
version_round() {
  local label=$1 dir detail version transcript sessions=()
  version=$(field "$version_detail" notes_version)
  mapfile -t sessions < <(jq -r '.session_ids[]? // empty' <<<"$version_detail")
  wait_synced "$version"
  detail=${synced_detail:-$version_detail}
  dir=$(mktemp -d "$scratch_dir/version.XXXXXX")
  gather "$dir" "$(printf 'journal\tjournal\t%s\ndrive_folder\tfolder\t%s\n' "$journal_since" "$(field "$detail" gdrive_folder_id)")"
  if [[ "$(field "$(meeting_detail)" notes_version)" != "$version" ]]; then
    note "$label" "a newer version came while Drive was read, so Drive's copy may be the newer one's"
  fi
  last_refinement "$(result "$dir" journal.lines)" "${sessions[@]}"
  transcript=$(meeting_transcript "$detail")
  printf 'c-notes RAN: %s is version %s, at generation %s, of meeting %s (sessions %s).\n' \
    "$label" "$version" "$(field "$detail" generation)" "$meeting_id" "${sessions[*]}"
  evaluate_version "$dir" "$detail" "$transcript" "$(meeting_span "$detail")"
  round_detail=$detail
}

# evaluate_version DIR DETAIL TRANSCRIPT SPAN: one notes version's c-notes checks, on the meeting
# read DETAIL, Drive's evidence in DIR, the sessions' TRANSCRIPT and the meeting's SPAN in seconds,
# timed by refined_at (refined_source) and the reads of wait_version and wait_synced.
evaluate_version() {
  local dir=$1 detail=$2 transcript=$3 span=$4 notes
  notes=$(jq -c '.notes' <<<"$detail" 2>/dev/null)
  check 'evidence from the Pi' check_remote_returned "$(result "$dir" remote.ok)"
  check 'meeting ended' check_meeting_ended "$detail"
  check "notes in the notes' shape, quoting nobody" check_notes_shape "$notes" "$transcript"
  check 'control: a planted quote fails the shape check' check_quote_control "$notes" "$transcript"
  check 'times' check_notes_times "$notes" "$span"
  check "issue $issue_key" check_issue_named "$detail" "$issue_key"
  check "Drive's notes file" check_drive_notes "$dir" "$(field "$detail" notes_markdown)"
  check 'on the API within 15 minutes' check_within_bound "$refined_at" "$refined_source" "$version_unseen_at" "$version_seen_at"
  check 'in Drive within 15 minutes' check_within_bound "$refined_at" "$refined_source" \
    "${synced_unseen_at:-$version_unseen_at}" "$synced_seen_at"
}

# missed_round LABEL: c-notes' checks when wait_version found no version: the 15-minute bound,
# judged from the last read that answered with the meeting and no notes (version_answer, at
# version_unseen_at) and the last refinement's completion of the sessions it held, from the journal
# or the reads. With no read that answered, the bound cannot be judged.
missed_round() {
  local label=$1 dir sessions=()
  printf 'c-notes RAN: %s: %s.\n' "$label" "$version_problem"
  check 'reads of the meeting' check_meeting_answered "$version_answer"
  [[ -n "$version_answer" ]] || return 0
  mapfile -t sessions < <(jq -r '.session_ids[]? // empty' <<<"$version_answer")
  dir=$(mktemp -d "$scratch_dir/missed.XXXXXX")
  gather "$dir" "$(printf 'journal\tjournal\t%s\n' "$journal_since")"
  last_refinement "$(result "$dir" journal.lines)" "${sessions[@]}"
  check 'evidence from the Pi' check_remote_returned "$(result "$dir" remote.ok)"
  check 'meeting ended' check_meeting_ended "$version_answer"
  check 'on the API within 15 minutes' check_within_bound "$refined_at" "$refined_source" "$version_unseen_at" ''
}

# check_meeting_answered DETAIL: a read of the meeting answered with it; DETAIL is the last such
# read, at version_unseen_at.
check_meeting_answered() {
  if blank "$1"; then
    reason="no read of meeting $meeting_id answered, so whether a version came cannot be seen"
    return 2
  fi
  reason="the last read that answered, at $(date -u -d "@$version_unseen_at" +%FT%TZ), held notes version $(field "$1" notes_version), $(field "$1" notes_status)"
  return 0
}

check_remote_returned() {
  if [[ "$1" != 'done' ]]; then
    reason='the Pi did not return its evidence (ssh or tar failed)'
    return 2
  fi
  reason='the Pi returned its evidence'
  return 0
}

# check_versions_made FROM TO CHANGE: a merge or a deletion made two versions at least, the emptied
# notes and the notes after them: TO, the version after CHANGE, is FROM + 2 or later.
check_versions_made() {
  if [[ ! "$1" =~ ^[0-9]+$ || ! "$2" =~ ^[0-9]+$ ]]; then
    reason='a version could not be read'
    return 2
  fi
  if (( $2 < $1 + 2 )); then
    reason="the $3 took the notes from version $1 to $2, with no emptied version between"
    return 1
  fi
  reason="the $3 took the notes from version $1 to $2: the emptied notes, then the notes made again"
  return 0
}

# check_sessions_merged DETAIL MERGED: the meeting holds the merged session in its sources' place.
check_sessions_merged() {
  local ids
  ids=$(jq -r '[.session_ids[]?] | join(" ")' <<<"$1" 2>/dev/null)
  if [[ "$ids" != "$2" ]]; then
    reason="the meeting holds sessions ${ids:-none}, not the merged session $2 alone"
    return 1
  fi
  reason="the meeting holds the merged session $2"
  return 0
}

start_subscriber() {
  nats sub --raw 'notifications.ghostwispr.>' --server "$PI_NATS_SERVER" >"$envoy_log" 2>"$scratch_dir/nats.err" &
  nats_pid=$!
  sleep 2
  if ! kill -0 "$nats_pid" 2>/dev/null; then
    setup_problem="the NATS subscriber on $PI_NATS_SERVER stopped: $(one_line "$(<"$scratch_dir/nats.err")")"
    nats_pid=
    return 2
  fi
  printf 'Setup RAN: subscribed to notifications.ghostwispr.> on %s from this machine; every notification delivered from now on is kept.\n' "$PI_NATS_SERVER"
}

# open_meeting_in LIST: the id of a meeting in LIST (GET /api/meetings) that has not ended.
open_meeting_in() {
  jq -r '[.[]? | select((.end_at // "") == "") | .id][0] // empty' <<<"$1" 2>/dev/null
}

# precheck: the unit records nothing, holds no open meeting, syncs to Drive, and the loopback and
# the recording are on the Pi.
precheck() {
  local current dir list open
  current=$(api_get /api/status) || {
    setup_problem="/api/status did not answer at $unit_url"
    return 2
  }
  if [[ -n "$(field "$current" active_session_id)" ]]; then
    setup_problem="session $(field "$current" active_session_id) is recording: run outside meetings"
    return 2
  fi
  if [[ "$(field "$current" paused)" == true ]]; then
    setup_problem='capture is paused: resume it, then run again'
    return 2
  fi
  local config
  config=$(api_get /api/config) || {
    setup_problem="/api/config did not answer at $unit_url"
    return 2
  }
  if ! jq -e '.gdrive.sync_enabled == true and (.gdrive.folder_id | type == "string" and length > 0)' >/dev/null 2>&1 <<<"$config"; then
    setup_problem='Drive sync is off or has no folder, so the Drive checks cannot run'
    return 2
  fi
  if ! jq -e '.voice.enabled == true and (.voice.engine == "gptlive" or .voice.engine == "dgagent")' >/dev/null 2>&1 <<<"$config"; then
    setup_problem='the voice is off or runs voice A (engine tts), which cannot record "Wispr, this meeting is about KEY": start the build with --env GHOST_WISPR_VOICE_ENABLED=true --env GHOST_WISPR_VOICE_ENGINE=gptlive'
    return 2
  fi
  list=$(api_get "/api/meetings?date=$(date -u +%F)") || {
    setup_problem='GET /api/meetings did not answer: does the build on the Pi have meetings?'
    return 2
  }
  open=$(open_meeting_in "$list")
  if [[ -n "$open" && "$open" != "$given_meeting" ]]; then
    setup_problem="meeting $open is open: run outside meetings"
    return 2
  fi
  if [[ -n "$recording" ]]; then
    dir=$(mktemp -d "$scratch_dir/precheck.XXXXXX")
    gather "$dir" "$(printf 'loopback\tloopback\t-\nrecording\trecording\t%s\n' "$recording")"
    if ! grep -q '^card [0-9]*: Loopback ' <<<"$(result "$dir" loopback.cards)"; then
      setup_problem='the Pi lists no Loopback card (aplay -l): run sudo modprobe snd-aloop there'
      return 2
    fi
    if [[ "$(result "$dir" recording.head)" != 'RIFF WAVE' ]]; then
      setup_problem="$recording on the Pi is not a WAV file it can read: $(one_line "$(result "$dir" recording.error)")"
      return 2
    fi
  fi
}

# wait_api: the unit answers GET /api/status within api_attempts reads.
wait_api() {
  local attempt
  for (( attempt = 1; attempt <= api_attempts; attempt++ )); do
    api_get /api/status >/dev/null && return 0
    sleep "$play_poll_seconds"
  done
  return 1
}

# start_build [NAME [SETTING...]]: start run_id's build NAME, or the pull request's build, in the
# release's place with branch-run.sh, build_settings and each SETTING (--env KEY=VALUE), then wait
# until it answers. Sets setup_problem when it returns non-zero.
start_build() {
  local args=("$run_id") out status
  if [[ -n "${1:-}" ]]; then
    args+=(--build "$1")
    shift
  fi
  out=$(bash "$branch_run" "${args[@]}" "${build_settings[@]}" "$@" 2>&1 </dev/null)
  status=$?
  if (( status != 0 )); then
    setup_problem="branch-run.sh ${args[*]} did not start the build: $(one_line "$out")"
    return 2
  fi
  sed 's/^/Setup RAN: /' <<<"$out"
  if ! wait_api; then
    setup_problem="the build branch-run.sh ${args[*]} started did not answer /api/status at $unit_url in $((api_attempts * play_poll_seconds)) s"
    return 2
  fi
}

# stop_script: the Pi's side of stop_build. It takes the lock of the temporary units, as
# branch-run.sh does, or refuses while another run holds it; under the lock it reads the recorder's
# status and refuses while the recorder is busy, by update.sh's rule (pi-lib.sh), since a stop
# would end the session's recording or drop the call's link; only then does it stop the unit.
stop_script() {
  printf 'busy_filter=%q\nlock=%q\n' "$PI_LIB_BUSY_REASON_FILTER" "$PI_LIB_TEMPORARY_UNIT_LOCK"
  cat <<'EOF'
set -u
# The rest of this script is this shell's input: each command below that could read its input reads
# /dev/null instead.
export XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
exec 9>"$XDG_RUNTIME_DIR/$lock" || {
  echo "cannot open the lock $XDG_RUNTIME_DIR/$lock; ghost-wispr-branch.service was not stopped" >&2
  exit 1
}
if ! flock -n 9; then
  echo "another run holds the lock $XDG_RUNTIME_DIR/$lock while it starts its build in the release's place; ghost-wispr-branch.service was not stopped" >&2
  exit 1
fi
recorder=$(curl --fail --silent --show-error --max-time 10 http://127.0.0.1:8080/api/status </dev/null 2>/dev/null) || recorder=
busy=$(jq -r "$busy_filter" <<<"$recorder" 2>/dev/null) || busy='status unreadable'
[[ -n $recorder ]] || busy='status unreadable'
if [[ -n $busy ]]; then
  echo "the recorder is busy ($busy); ghost-wispr-branch.service was not stopped" >&2
  exit 1
fi
systemctl --user stop ghost-wispr-branch.service </dev/null
EOF
}

# stop_build: end the build branch-run.sh started (stop_script), unless the recorder is busy on it;
# the unit's stop starts the release again, which must answer before the next build replaces it.
# Sets setup_problem when it returns non-zero.
stop_build() {
  if ! remote_run 'bash -s' <<<"$(stop_script)" >"$scratch_dir/stop-build.out" 2>&1; then
    setup_problem="the driver did not stop the citemscontrol build: $(one_line "$(<"$scratch_dir/stop-build.out")")"
    return 2
  fi
  if ! wait_api; then
    setup_problem="the release did not answer /api/status at $unit_url in $((api_attempts * play_poll_seconds)) s after the citemscontrol build stopped"
    return 2
  fi
}

# make_control_file: control_file, a new empty file in ghost-wispr's runtime directory on the Pi
# (memory, gone at a reboot) that this run alone names to its citemscontrol build
# (control_file_setting). Sets setup_problem when it returns non-zero.
make_control_file() {
  local made
  # shellcheck disable=SC2016 # The Pi's shell expands it.
  made=$(remote_run 'umask 077 && mktemp "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/ghost-wispr-citems-control.XXXXXXXXXX"' \
    </dev/null 2>"$scratch_dir/control-file.err") || made=
  if [[ ! "$made" =~ ^/[^[:space:]]+/ghost-wispr-citems-control\.[A-Za-z0-9]{10}$ ]]; then
    setup_problem="the Pi made no control file for the citemscontrol build (${made:-none}), so the driver started no citemscontrol build: $(one_line "$(<"$scratch_dir/control-file.err")")"
    return 2
  fi
  control_file=$made
  printf 'c-items RAN: control: made the control file %s on the Pi, which names to the citemscontrol build (%s) the meeting whose emptied versions it does not announce; it names none yet.\n' \
    "$control_file" "$control_file_setting"
}

# name_control_meeting ID: write meeting ID into control_file on the Pi.
name_control_meeting() {
  remote_run "printf '%s' $(printf '%q' "$1") >$(printf '%q' "$control_file")" </dev/null >"$scratch_dir/control-name.out" 2>&1
}

# remove_control_file: remove control_file from the Pi, so that no build that reads it holds back an
# announcement; a file the Pi did not remove stays named, with what to do.
remove_control_file() {
  [[ -n "$control_file" ]] || return 0
  if remote_run "rm -f -- $(printf '%q' "$control_file")" </dev/null >"$scratch_dir/control-remove.out" 2>&1; then
    printf 'c-items RAN: control: removed the control file %s on the Pi.\n' "$control_file"
    control_file=
  else
    printf 'c-items RAN: control: the control file %s on the Pi was not removed (%s); remove it there.\n' \
      "$control_file" "$(one_line "$(<"$scratch_dir/control-remove.out")")"
  fi
}

# control_round: c-items' control on the citemscontrol build that runs: the recording played into
# it, its meeting named in the control file, "Delete text" on the phrase's segment with no merge,
# so the deletion's version is the one version with empty notes, and the count of the subscriber's
# notifications of that meeting (check_control_shortfall). Returns its result, with reason.
control_round() {
  local ids=() id session segment revision matches='' count=0 code deletion last list dir journal=''
  if ! precheck; then
    reason=$setup_problem
    return 2
  fi
  if ! record_meeting; then
    reason=$setup_problem
    return 2
  fi
  printf 'c-items RAN: control: wait for the first notes version of meeting %s.\n' "$meeting_id"
  if ! wait_version -1; then
    reason="the control's meeting $meeting_id reached no notes: $version_problem"
    return 2
  fi
  mapfile -t ids < <(jq -r '.session_ids[]? // empty' <<<"$version_detail")
  for id in "${ids[@]}"; do
    session=$(session_detail "$id") || continue
    while IFS= read -r segment; do
      matches+="$id $segment $(segment_revision "$session" "$segment")"$'\n'
      count=$((count + 1))
    done < <(segment_ids_matching "$session" "$phrase_pattern")
  done
  if (( count != 1 )); then
    reason="\"$phrase\" is in $count refined segments of the sessions of meeting $meeting_id (${ids[*]}), not one"
    return 2
  fi
  read -r id segment revision <<<"$matches"
  deletion=$(( $(field "$version_detail" notes_version) + 1 ))
  printf 'c-items RAN: control: name meeting %s in the control file %s on the Pi, so that the citemscontrol build announces no emptied version of it.\n' \
    "$meeting_id" "$control_file"
  if ! name_control_meeting "$meeting_id"; then
    reason="the driver could not name meeting $meeting_id in the control file $control_file on the Pi, so it made no deletion: $(one_line "$(<"$scratch_dir/control-name.out")")"
    return 2
  fi
  printf 'c-items RAN: control: choose "Delete text" on segment %s revision %s of session %s: DELETE /api/sessions/%s/segments/%s?mode=text&revision=%s\n' \
    "$segment" "$revision" "$id" "$id" "$segment" "$revision"
  code=$(api_send DELETE "/api/sessions/$id/segments/$segment?mode=text&revision=$revision" "$scratch_dir/control-delete.json")
  if [[ "$code" != 204 ]]; then
    reason="\"Delete text\" on the citemscontrol build answered ${code:-nothing}: $(one_line "$(result "$scratch_dir" control-delete.json)")"
    return 2
  fi
  if ! wait_version "$(field "$version_detail" generation)"; then
    reason="no notes version of meeting $meeting_id came after the deletion: $version_problem"
    return 2
  fi
  last=$(field "$version_detail" notes_version)
  printf 'c-items RAN: control: Ghost Wispr lists notes versions 1 to %s of meeting %s, version %s the deletion'"'"'s; read the summary_ready notifications Envoy delivered for it.\n' \
    "$last" "$meeting_id" "$deletion"
  list=$(wait_notifications "$last" 0)
  dir=$(mktemp -d "$scratch_dir/control.XXXXXX")
  gather "$dir" "$(printf 'journal\tjournal\t%s\n' "$journal_since")"
  if [[ "$(result "$dir" remote.ok)" == 'done' && ! -s "$dir/journal.error" ]]; then
    journal=$(result "$dir" journal.lines)
  fi
  check_control_shortfall "$list" "$last" "$deletion" "$journal" "$meeting_id"
}

# run_control: c-items' control first, on run_id's citemscontrol build (control_status and
# control_reason, which c-items reports), then the control file's removal, whatever the control's
# result, that build's stop and the pull request's build in its place, for every other check.
# Returns non-zero, with setup_problem, when the citemscontrol build did not stop or the pull
# request's build did not start.
run_control() {
  printf 'c-items RAN: control: start the citemscontrol build of run %s (branch-run.sh %s --build citemscontrol).\n' "$run_id" "$run_id"
  if make_control_file && start_build citemscontrol --env "$control_file_setting=$control_file"; then
    control_round
    control_status=$?
    control_reason=$reason
    meeting_id=
    remove_control_file
    printf 'c-items RAN: control: stop the citemscontrol build; start the pull request'"'"'s build of run %s for every other check (branch-run.sh %s).\n' \
      "$run_id" "$run_id"
    stop_build || return
  else
    control_reason=$setup_problem
    remove_control_file
    printf 'Setup RAN: start the pull request'"'"'s build of run %s for every check but the control (branch-run.sh %s).\n' "$run_id" "$run_id"
  fi
  start_build
}

# control_result: the result of c-items' control, which run_control ran first.
control_result() {
  reason=$control_reason
  return "$control_status"
}

# record_meeting: play the recording into the loopback; once a meeting is open and holds the session
# that records, end that session and start another, so the meeting holds two; end the second when
# the recording ends.
record_meeting() {
  local play_pid current active='' list id code play_status started
  printf 'Setup RAN: play %s into the loopback (%s) on the Pi.\n' "$recording" "$injection_device"
  remote_run "aplay -q -D $injection_device -- $(printf '%q' "$recording")" >"$scratch_dir/aplay.out" 2>&1 </dev/null &
  play_pid=$!
  while kill -0 "$play_pid" 2>/dev/null; do
    current=$(api_get /api/status) || current=
    active=$(field "$current" active_session_id)
    list=$(api_get "/api/meetings?date=$(date -u +%F)") || list=
    id=$(open_meeting_in "$list")
    if [[ -n "$active" && -n "$id" ]] && jq -e --arg id "$id" --arg s "$active" \
      '.[] | select(.id == $id) | [.session_ids[]? | select(. == $s)] | length > 0' >/dev/null 2>&1 <<<"$list"; then
      meeting_id=$id
      break
    fi
    sleep "$play_poll_seconds"
  done
  if [[ -z "$meeting_id" ]]; then
    wait "$play_pid"
    setup_problem="no meeting opened while $recording played: it must say \"Wispr\" in its first half"
    return 2
  fi
  printf 'Setup RAN: meeting %s opened and holds session %s; end it and start another (POST /api/sessions/%s/stop, then POST /api/sessions/start).\n' \
    "$meeting_id" "$active" "$active"
  code=$(api_send POST "/api/sessions/$active/stop" "$scratch_dir/stop.json")
  if [[ "$code" != 200 ]]; then
    setup_problem="POST /api/sessions/$active/stop answered $code: $(result "$scratch_dir" stop.json)"
    return 2
  fi
  code=$(api_send POST /api/sessions/start "$scratch_dir/start.json" '{}')
  case "$code" in
    200) started=$(field "$(result "$scratch_dir" start.json)" session_id) ;;
    409) started=$(field "$(api_get /api/status)" active_session_id) ;;
    *) started= ;;
  esac
  wait "$play_pid"
  play_status=$?
  if [[ -z "$started" ]]; then
    setup_problem="no second session started (POST /api/sessions/start answered $code)"
    return 2
  fi
  if (( play_status != 0 )); then
    setup_problem="aplay could not play $recording on the Pi: $(one_line "$(<"$scratch_dir/aplay.out")")"
    return 2
  fi
  code=$(api_send POST "/api/sessions/$started/stop" "$scratch_dir/stop.json")
  printf 'Setup RAN: the recording ended; session %s ended (stop answered %s). The meeting closes once 10 minutes pass with no new segment.\n' "$started" "$code"
}

# prepare: the precheck, the meeting (recorded, or given), and its two sessions or more.
prepare() {
  local detail count start
  precheck || return
  if [[ -n "$given_meeting" ]]; then
    meeting_id=$given_meeting
  else
    record_meeting || return
  fi
  detail=$(meeting_detail) || {
    setup_problem="GET /api/meetings/$meeting_id did not answer"
    return 2
  }
  baseline_version=$(field "$detail" notes_version)
  [[ "$baseline_version" =~ ^[0-9]+$ ]] || baseline_version=0
  if [[ -n "$given_meeting" ]] && (( baseline_version > 0 )); then
    printf 'Setup RAN: meeting %s was at notes version %s when the subscriber started; a notification of a version up to it may not be seen.\n' "$meeting_id" "$baseline_version"
  fi
  count=$(jq -r '.session_ids | length' <<<"$detail" 2>/dev/null)
  if [[ ! "$count" =~ ^[0-9]+$ ]] || (( count < 2 )); then
    setup_problem="meeting $meeting_id holds ${count:-no} sessions; the merge needs two"
    return 2
  fi
  mapfile -t meeting_sessions < <(jq -r '.session_ids[]' <<<"$detail")
  # The journal is read from an hour before the meeting's start, which may be before the run's.
  start=$(epoch "$(field "$detail" start_at)") && (( start - 3600 < journal_since )) && journal_since=$((start - 3600))
  printf 'Setup RAN: meeting %s holds sessions %s.\n' "$meeting_id" "${meeting_sessions[*]}"
  setup_problem=
  meeting_ready=true
}

# run_c_notes: the first version's checks, then the merge and the version after it.
run_c_notes() {
  local result=0 code merged first_markdown first_version first_generation status
  if [[ "$meeting_ready" != true ]]; then
    printf 'c-notes UNKNOWN: not run: %s\n' "$setup_problem"
    return 2
  fi
  printf 'c-notes RAN: wait for the meeting to end and for its first notes version.\n'
  wait_version -1
  status=$?
  round_reset
  case "$status" in
    0) version_round 'the first notes' ;;
    1)
      printf 'c-notes UNKNOWN: %s\n' "$version_problem"
      return 2
      ;;
    *)
      missed_round 'the first notes'
      print_round c-notes
      round_result
      return
      ;;
  esac
  print_round c-notes
  round_result
  result=$?
  first_markdown=$(field "$round_detail" notes_markdown)
  first_version=$(field "$round_detail" notes_version)
  first_generation=$(field "$round_detail" generation)
  mapfile -t meeting_sessions < <(jq -r '.session_ids[]' <<<"$round_detail")
  known_sessions+=("${meeting_sessions[@]}")

  printf 'c-notes RAN: merge the meeting'"'"'s sessions %s (POST /api/sessions/merge).\n' "${meeting_sessions[*]}"
  code=$(api_send POST /api/sessions/merge "$scratch_dir/merge.json" \
    "$(printf '%s\n' "${meeting_sessions[@]}" | jq -Rcs 'split("\n") | map(select(length > 0)) | {session_ids: .}')")
  merged=$(field "$(result "$scratch_dir" merge.json)" id)
  if [[ "$code" != 200 || -z "$merged" ]]; then
    printf 'c-notes FAILED: the merge answered %s: %s\n' "$code" "$(one_line "$(result "$scratch_dir" merge.json)")" >&2
    return 1
  fi
  merged_session=$merged
  known_sessions+=("$merged")
  printf 'c-notes RAN: the merge made session %s; wait for the version after it.\n' "$merged"
  wait_version "$first_generation"
  status=$?
  round_reset
  case "$status" in
    0) ;;
    1)
      printf 'c-notes UNKNOWN: after the merge: %s\n' "$version_problem"
      return "$(worse "$result" 2)"
      ;;
    *)
      missed_round 'the notes after the merge'
      print_round c-notes
      round_result
      return "$(worse "$result" "$?")"
      ;;
  esac
  version_round 'the notes after the merge'
  check 'the merge made a new version' check_versions_made "$first_version" "$(field "$round_detail" notes_version)" merge
  check 'the meeting holds the merged session' check_sessions_merged "$round_detail" "$merged"
  check 'the new version replaces the notes' check_replaces "$first_markdown" "$(field "$round_detail" notes_markdown)"
  print_round c-notes
  round_result
  result=$(worse "$result" "$?")
  merged_detail=$round_detail
  return "$result"
}

# deletion_before DETAIL: the reads before "Delete text" that its checks after compare with: the
# segment that holds the phrase, the notes, the items and Drive's copy, which must hold it there.
deletion_before() {
  local detail=$1 ids dir
  session_before=$(session_detail "$merged_session") || session_before=
  ids=$(segment_ids_matching "$session_before" "$phrase_pattern")
  if [[ $(grep -c . <<<"$ids") != 1 ]]; then
    reason="\"$phrase\" is in $(grep -c . <<<"$ids") refined segments of session $merged_session, not one"
    return 2
  fi
  delete_segment=$ids
  delete_revision=$(segment_revision "$session_before" "$ids")
  dir=$(mktemp -d "$scratch_dir/before.XXXXXX")
  gather "$dir" "$(printf 'drive_folder\tfolder\t%s\n' "$(field "$detail" gdrive_folder_id)")"
  check 'segments hold the phrase (control)' check_present "$(segment_texts "$session_before")" "$phrase_pattern"
  check 'notes hold the phrase (control)' check_present "$(notes_text "$detail")" "$phrase_pattern"
  notes_before=$(last_result)
  check 'items' check_noted "$(item_texts "$detail")" "$phrase_trace"
  items_before=1
  if matches "$(item_texts "$detail")" "$phrase_trace"; then
    items_before=0
  fi
  check "Drive's notes file holds the phrase (control)" check_present "$(drive_text "$dir")" "$phrase_pattern"
  drive_before=$(last_result)
  reason="segment $delete_segment revision $delete_revision holds \"$phrase\""
}

# drive_text DIR: the text of the one Markdown file Drive's evidence in DIR holds.
drive_text() {
  local id mime
  IFS=$'\t' read -r id mime < <(jq -r '.files[]? | select(.name | endswith(".md")) | [.id, .mimeType] | @tsv' \
    <<<"$(result "$1" folder.list.body)" 2>/dev/null)
  [[ -n "$id" ]] || return 0
  if [[ "$mime" == "$google_doc_type" ]]; then
    result "$1" "file.$id.export.body"
  else
    result "$1" "file.$id.media.body"
  fi
}

# evaluate_deletion DIR DETAIL SESSION ROUTE: after "Delete text", no word of the phrase in the
# merged session's segments (SESSION), the version's notes and items (DETAIL), Drive's copy (DIR),
# nor the newest notification's route (ROUTE); a read that did not hold the phrase before is UNKNOWN.
evaluate_deletion() {
  local dir=$1 detail=$2 session=$3
  check 'segments' check_absent "$(segment_texts "$session")" "$phrase_trace"
  check 'notes' check_absent "$(notes_text "$detail")" "$phrase_trace" "$notes_before"
  check 'items' check_absent "$(item_texts "$detail")" "$phrase_trace" "$items_before"
  check "Drive's notes file" check_absent "$(drive_text "$dir")" "$phrase_trace" "$drive_before"
  check "Drive's notes file is the API's notes" check_drive_notes "$dir" "$(field "$detail" notes_markdown)"
}

# wait_notifications LAST BASELINE: poll the subscriber's log until the meeting's notifications name
# every version after BASELINE up to LAST, or time runs out. Prints the meeting's notifications.
wait_notifications() {
  local last=$1 baseline=$2 attempt list
  for (( attempt = 1; attempt <= notification_attempts; attempt++ )); do
    list=$(meeting_notifications "$(notifications "$envoy_log")" "$meeting_id")
    if jq -e --argjson last "$last" --argjson baseline "$baseline" '[.[].payload.version | tostring] | unique as $seen
      | [range($baseline + 1; $last + 1) | tostring] - $seen | length == 0' >/dev/null 2>&1 <<<"$list"; then
      break
    fi
    sleep "$poll_seconds"
  done
  printf '%s' "$list"
}

# report_control: c-items' control's line, in a round of its own, for a c-items that stopped early;
# returns its result.
report_control() {
  round_reset
  check "$control_check" control_result
  print_round c-items
  round_result
}

# run_c_items: "Delete text" on the phrase's segment, the version after it, and the notifications,
# with the control run_control ran first.
run_c_items() {
  local result=0 code dir detail last list newest url route_code index count notification sessions_json all route control
  if [[ "$meeting_ready" != true || -z "$merged_detail" ]]; then
    printf 'c-items UNKNOWN: not run: %s\n' "${setup_problem:-c-notes did not reach the notes after the merge}"
    report_control
    control=$?
    return "$(worse 2 "$control")"
  fi
  round_reset
  if ! deletion_before "$merged_detail"; then
    printf 'c-items UNKNOWN: %s\n' "$reason"
    report_control
    control=$?
    return "$(worse 2 "$control")"
  fi
  print_round c-items
  printf 'c-items RAN: choose "Delete text" on segment %s revision %s: DELETE /api/sessions/%s/segments/%s?mode=text&revision=%s\n' \
    "$delete_segment" "$delete_revision" "$merged_session" "$delete_segment" "$delete_revision"
  code=$(api_send DELETE "/api/sessions/$merged_session/segments/$delete_segment?mode=text&revision=$delete_revision" "$scratch_dir/delete.json")
  if [[ "$code" != 204 ]]; then
    printf 'c-items FAILED: "Delete text" answered %s: %s\n' "${code:-nothing}" "$(result "$scratch_dir" delete.json)" >&2
    report_control
    return 1
  fi
  if ! wait_version "$(field "$merged_detail" generation)"; then
    printf 'c-items UNKNOWN: after the delete: %s\n' "$version_problem"
    report_control
    control=$?
    return "$(worse 2 "$control")"
  fi
  wait_synced "$(field "$version_detail" notes_version)"
  detail=${synced_detail:-$version_detail}
  dir=$(mktemp -d "$scratch_dir/after.XXXXXX")
  gather "$dir" "$(printf 'drive_folder\tfolder\t%s\n' "$(field "$detail" gdrive_folder_id)")"
  last=$(field "$detail" notes_version)
  round_reset
  check 'the deletion made a new version' check_versions_made "$(field "$merged_detail" notes_version)" "$last" deletion
  check "notes in the notes' shape, quoting nobody" check_notes_shape "$(jq -c '.notes' <<<"$detail")" "$(meeting_transcript "$detail")"
  evaluate_deletion "$dir" "$detail" "$(session_detail "$merged_session")"
  print_round c-items
  round_result
  result=$?

  printf 'c-items RAN: Ghost Wispr lists notes versions 1 to %s; read the summary_ready notifications Envoy delivered for meeting %s.\n' "$last" "$meeting_id"
  list=$(wait_notifications "$last" "$baseline_version")
  all=$(notifications "$envoy_log")
  sessions_json=$(printf '%s\n' "${known_sessions[@]}" "$meeting_id" | jq -Rcs 'split("\n") | map(select(length > 0))')
  round_reset
  check 'one notification for each version' check_notification_count "$list" "$last" "$baseline_version"
  check "$control_check" control_result
  check 'no session of the meeting announces its own summary' check_member_announcements "$all" "$sessions_json"
  count=$(jq 'length' <<<"$list" 2>/dev/null)
  for (( index = 0; index < ${count:-0}; index++ )); do
    notification=$(jq -c --argjson i "$index" '.[$i]' <<<"$list")
    check "notification $(jq -r '.event_id' <<<"$notification") (version $(jq -r '.payload.version' <<<"$notification")): fields" \
      check_notification_fields "$notification" "$meeting_id" "$sessions_json" "$issue_key"
    check "notification $(jq -r '.event_id' <<<"$notification"): no words of the meeting" \
      check_no_words "$notification" "$transcript_before" "$phrase_trace"
  done
  # Only a route on https is fetched: the check of the fields fails any other.
  while IFS= read -r url; do
    [[ -n "$url" ]] || continue
    route_code=$(curl --silent --show-error --max-time 60 --output "$scratch_dir/route.json" --write-out '%{http_code}' "$url" 2>>"$scratch_dir/curl.err") || true
    check "route $url" check_route "$route_code" "$(result "$scratch_dir" route.json)" "$meeting_id"
  done < <(jq -r '[.[].payload.meeting_url // empty | select(startswith("https://"))] | unique[]' <<<"$list" 2>/dev/null)
  newest=$(jq -r '[.[] | select(.payload.version | tostring | test("^[0-9]+$"))] | max_by(.payload.version | tonumber)
    | .payload.meeting_url // empty | select(startswith("https://"))' <<<"$list" 2>/dev/null)
  if [[ -n "$newest" ]]; then
    route_code=$(curl --silent --show-error --max-time 60 --output "$scratch_dir/route.json" --write-out '%{http_code}' "$newest" 2>>"$scratch_dir/curl.err") || true
    route=$(result "$scratch_dir" route.json)
    check "the newest notification's route holds no word of the phrase" answered "$route_code" \
      check_absent "$(notes_text "$route")"$'\n'"$(item_texts "$route")" "$phrase_trace" "$notes_before"
  else
    note "the newest notification's route" 'no notification named a route to read'
  fi
  print_round c-items
  round_result
  result=$(worse "$result" "$?")
  return "$result"
}

# answered CODE CHECK ARGS...: run CHECK on a response body only when the request answered 200.
answered() {
  local code=$1
  shift
  if [[ "$code" != 200 ]]; then
    reason="the request answered ${code:-nothing}"
    return 2
  fi
  "$@"
}

run_row() {
  local row=$1 result
  shift
  "$@"
  result=$?
  case "$result" in
    0) printf '%s verdict: PASS\n' "$row" ;;
    1) printf '%s verdict: FAIL\n' "$row" >&2 ;;
    *) printf '%s verdict: UNKNOWN\n' "$row" ;;
  esac
  overall=$(worse "$overall" "$result")
}

# run_live: the whole run on the Pi; its output goes to the log as well.
run_live() {
  local setup_result
  scratch_dir=$(mktemp -d)
  envoy_log="$scratch_dir/envoy.jsonl"
  nats_pid=
  cleanup() {
    local status=$?
    trap - EXIT
    if [[ -n "$nats_pid" ]]; then
      kill "$nats_pid" >/dev/null 2>&1
      wait "$nats_pid" 2>/dev/null
    fi
    # A run that ends inside the control, as by an interrupt, still removes the control file.
    remove_control_file
    rm -rf -- "$scratch_dir"
    exit "$status"
  }
  trap cleanup EXIT
  printf 'Meeting notes driver: unit %s, issue %s, phrase "%s", %s%s.\n' "$unit_url" "$issue_key" "$phrase" \
    "${given_meeting:+meeting $given_meeting}${recording:+recording $recording}" "${run_id:+, the builds of run $run_id}"
  journal_since=$(( $(date +%s) - 3600 ))
  setup_result=0
  start_subscriber || setup_result=$?
  if (( setup_result == 0 )) && [[ -n "$run_id" ]]; then
    run_control || setup_result=$?
  fi
  if (( setup_result == 0 )); then
    prepare || setup_result=$?
  fi
  if (( setup_result != 0 )); then
    if (( setup_result == 1 )); then
      printf 'Setup FAILED: %s\n' "$setup_problem" >&2
    else
      printf 'Setup UNKNOWN: %s\n' "$setup_problem"
    fi
    overall=$(worse "$overall" "$setup_result")
  fi
  transcript_before=$( [[ "$meeting_ready" == true ]] && meeting_transcript "$(meeting_detail)")
  run_row c-notes run_c_notes
  run_row c-items run_c_items
  case "$overall" in
    0) printf 'Meeting notes driver verdict: PASS\n' ;;
    1) printf 'Meeting notes driver verdict: FAIL\n' >&2 ;;
    *) printf 'Meeting notes driver verdict: UNKNOWN; a check could not see what it looks for. Fix what its UNKNOWN line names and run again.\n' ;;
  esac
  return "$overall"
}

# ---- self-test ----

# expect WANT DESCRIPTION CHECK ARGS...: one self-test assertion on a check's result.
expect() {
  local want=$1 description=$2 got
  shift 2
  reason=
  "$@" >/dev/null 2>&1
  got=$?
  (( got == want )) || fail "self-test: $description: got $got, want $want ($reason)"
}

# evaluated EVALUATOR ARGS...: one round's result, with its lines that did not pass as the reason.
evaluated() {
  local line summary=''
  round_reset
  "$@"
  for line in "${round_lines[@]}"; do
    [[ "$line" == PASS:* || "$line" == NOTE:* ]] || summary+="$line; "
  done
  reason=$summary
  round_result
}

plant() {
  printf '%s' "$3" >"$1/$2"
}

# notification JSON: a delivered envelope, as nats sub --raw prints it, of meeting
# meeting-20261222T150010Z for payload JSON.
envelope() {
  jq -c '{event_id: ("evt-" + .version), source: "ghostwispr", topic: "notifications.ghostwispr.\(.session_id).summary.ready",
    payload_summary: "ghostwispr summary_ready for session \(.session_id)", payload: tojson}' <<<"$1"
}

payload() {
  jq -cn --arg v "$1" --arg s "${2:-20261222150005}" '{event_type: "summary_ready", payload_type: "summary_ready",
    session_id: $s, session_url: "https://ghost-wispr.example-tailnet.ts.net/api/sessions/\($s)",
    started_at: "2026-12-22T15:00:10Z", ended_at: "2026-12-22T15:16:30Z", duration: "980",
    created_at: "2026-12-22T15:20:00Z", version: $v, summary_preset: "meeting_notes", summary_model: "provider/notes-model",
    meeting_id: "meeting-20261222T150010Z",
    meeting_url: "https://ghost-wispr.example-tailnet.ts.net/api/meetings/meeting-20261222T150010Z", issues: "SANDBOX-1"}'
}

# fake_curl: a curl for the self-test that answers as the token service, IAM and Drive would,
# refuses a request whose token is not in its --config, and logs to FAKE_LOG any secret it sees
# in an argument.
fake_curl() {
  cat <<'EOF'
#!/usr/bin/env bash
set -u
output='' write_out='' url='' config=''
for argument in "$@"; do
  if [[ "$argument" == *secret* ]]; then
    printf 'a secret in an argument: %s\n' "$argument" >>"$FAKE_LOG"
  fi
done
while (( $# > 0 )); do
  case "$1" in
    --silent|--show-error|--globoff|--get) shift ;;
    --output) output=$2; shift 2 ;;
    --write-out) write_out=$2; shift 2 ;;
    --config) config=$(<"$2"); shift 2 ;;
    --data-urlencode|--data|--max-time|--cert|--key|--header) shift 2 ;;
    -*) printf 'an unexpected option: %s\n' "$1" >>"$FAKE_LOG"; shift ;;
    *) url=$1; shift ;;
  esac
done
authorized() {
  [[ "$config" == *"header = \"Authorization: $1\""* ]]
}
code=200 body=''
case "$url" in
  https://sts.test/*) body='{"access_token":"federated-not-a-secret-1","token_type":"Bearer"}' ;;
  https://iam.test/*)
    authorized 'Bearer federated-not-a-secret-1' || code=401
    body='{"accessToken":"drive-not-a-secret-2","expireTime":"2026-12-22T17:00:00Z"}'
    ;;
  https://www.googleapis.com/drive/v3/*)
    authorized 'Bearer drive-not-a-secret-2' || code=401
    case "${url#https://www.googleapis.com/drive/v3}" in
      /files) body=$FAKE_LISTING ;;
      /files/N1/export\?mimeType=text/plain) body=$FAKE_EXPORT ;;
      /files/N2\?alt=media*) body=$FAKE_EXPORT ;;
      *) code=404 ;;
    esac
    ;;
  *)
    printf 'an unexpected URL: %s\n' "$url" >>"$FAKE_LOG"
    code=000
    ;;
esac
if [[ -n "$output" ]]; then
  printf '%s' "$body" >"$output"
else
  printf '%s' "$body"
fi
printf '%b' "${write_out//'%{http_code}'/$code}"
EOF
}

# fake_openssl: "openssl x509 -in FILE -outform DER" prints FILE.
fake_openssl() {
  cat <<'EOF'
#!/usr/bin/env bash
while (( $# > 0 )); do
  if [[ "$1" == -in ]]; then
    exec cat -- "$2"
  fi
  shift
done
exit 1
EOF
}

# fake_sudo ARGS_FILE: "sudo -n journalctl ..." writes its arguments to ARGS_FILE and prints a line
# of the recorder's journal: session S1's refinement completed at 2026-12-22T15:20:01Z.
fake_sudo() {
  printf '#!/usr/bin/env bash\nargs_file=%q\n' "$1"
  cat <<'EOF'
[[ "$1 $2" == '-n journalctl' ]] || exit 1
printf '%s\n' "$*" >"$args_file"
printf '%s\n' 'ghost-wispr: starting' \
  '{"timestamp":"2026-12-22T15:20:01Z","level":"INFO","message":"batch refinement completed","session_id":"S1"}'
EOF
}

# fake_aplay: "aplay -l" lists the loopback among the playback cards.
fake_aplay() {
  cat <<'EOF'
#!/usr/bin/env bash
[[ "$1" == -l ]] || exit 1
printf '%s\n' '**** List of PLAYBACK Hardware Devices ****' 'card 2: Loopback [Loopback], device 0: Loopback PCM [Loopback PCM]'
EOF
}

run_self_test() (
  local data="$script_dir/testdata/accept-meeting" controls_dir dir variant transcript first merged deleted
  local first_md merged_md deleted_md detail list baseline=0 delivered index session
  controls_dir=$(mktemp -d)
  trap 'rm -rf -- "$controls_dir"' EXIT
  scratch_dir=$controls_dir
  set_phrase "$phrase" || fail 'self-test: the default phrase has no word to trace'
  transcript=$(cat "$data/transcript-first.txt" "$data/transcript-second.txt")
  first=$(jq -c . "$data/notes-first.json")
  merged=$(jq -c . "$data/notes-merged.json")
  deleted=$(jq -c . "$data/notes-deleted.json")
  first_md=$(<"$data/notes-first.md")
  merged_md=$(<"$data/notes-merged.md")
  deleted_md=$(<"$data/notes-deleted.md")

  # The notes' shape, against the fixtures and each planted break.
  expect 0 'the first notes are in shape' check_notes_shape "$first" "$transcript"
  expect 0 'the notes after the merge are in shape' check_notes_shape "$merged" "$transcript"
  expect 0 'the notes after the deletion are in shape' check_notes_shape "$deleted" "$transcript"
  expect 1 'two bottom line statements fail' check_notes_shape "$(jq -c '.bottom_line |= .[0:2]' <<<"$first")" "$transcript"
  expect 1 'six bottom line statements fail' check_notes_shape "$(jq -c '.bottom_line += ["a", "b", "c"]' <<<"$first")" "$transcript"
  expect 1 'an empty bottom line statement fails' check_notes_shape "$(jq -c '.bottom_line[1] = " "' <<<"$first")" "$transcript"
  expect 1 'a decision with a status not of the six fails' check_notes_shape "$(jq -c '.decisions[0].status = "approved"' <<<"$first")" "$transcript"
  expect 1 'a decision with no time fails' check_notes_shape "$(jq -c '.decisions[0].time = ""' <<<"$first")" "$transcript"
  expect 1 'a time not as H:MM:SS fails' check_notes_shape "$(jq -c '.action_items[0].time = "2:50"' <<<"$first")" "$transcript"
  expect 1 'an open question with no text fails' check_notes_shape "$(jq -c '.open_questions[0].text = ""' <<<"$first")" "$transcript"
  expect 1 'an attendee with no way named fails' check_notes_shape "$(jq -c '.attendees[0].how_named = "guessed"' <<<"$first")" "$transcript"
  expect 1 'a topic with no body fails' check_notes_shape "$(jq -c '.topics[0].body = ""' <<<"$first")" "$transcript"
  expect 1 'a straight quotation mark fails' check_notes_shape "$(jq -c '.topics[0].body = "Dana said \"later\"."' <<<"$first")" "$transcript"
  expect 1 'a curly quotation mark in an owner fails' check_notes_shape "$(jq -c '.action_items[0].owner = "“Dana”"' <<<"$first")" "$transcript"
  expect 1 'a guillemet in a title fails' check_notes_shape "$(jq -c '.topics[0].title = "«Name»"' <<<"$first")" "$transcript"
  expect 1 'ten words in a row of the transcript, unmarked, fail' check_notes_shape \
    "$(jq -c '.decisions[0].text = "Agreed: dana will write the safety plan for the north building, by Friday."' <<<"$first")" "$transcript"
  expect 0 'nine words in a row of the transcript pass' check_notes_shape \
    "$(jq -c '.decisions[0].text = "Agreed: will write the safety plan for the north building, on time."' <<<"$first")" "$transcript"
  expect 1 'emptied notes fail' check_notes_shape null "$transcript"
  expect 2 'notes that could not be read are UNKNOWN' check_notes_shape '' "$transcript"
  expect 2 'no transcript to compare is UNKNOWN' check_notes_shape "$first" ''
  check_notes_shape "$(jq -c '.decisions[0].status = "approved" | .topics[0].body = "“x”"' <<<"$first")" "$transcript"
  [[ "$reason" == *'decision 1 has no status of the six'*'a quotation mark in topic 1'* ]] \
    || fail "self-test: the shape check names its problems as $reason"
  printf 'c-notes self-test RAN: the shape check passes the three planted versions and fails each planted break\n'

  # The planted-quote control: it passes while the shape check sees a quote.
  expect 0 'the planted-quote control passes on the first notes' check_quote_control "$first" "$transcript"
  check_quote_control "$first" "$transcript"
  [[ "$reason" == *'“'*'”'* || "$reason" == *'in quotation marks fails'* ]] \
    || fail "self-test: the control does not say what it planted: $reason"
  expect 2 'a control with no notes is UNKNOWN' check_quote_control null "$transcript"
  expect 2 'a control with no sentence of ten words is UNKNOWN' check_quote_control "$first" 'Short line here.'
  (
    check_notes_shape() { reason='planted blind check'; return 0; }
    expect 2 'a shape check that cannot see a quote makes the control UNKNOWN' check_quote_control "$first" "$transcript"
  ) || exit 1
  printf 'c-notes self-test RAN: the planted-quote control fails a copy of the notes with a quoted sentence, marked and unmarked, and is UNKNOWN when the check is blind\n'

  expect 0 'times within the meeting pass' check_notes_times "$first" 985
  expect 1 'a time past the meeting end fails' check_notes_times "$(jq -c '.open_questions[0].time = "0:20:00"' <<<"$first")" 985
  expect 0 'times with an unread meeting length pass' check_notes_times "$first" ''
  expect 2 'notes with no timed entry are UNKNOWN' check_notes_times \
    "$(jq -c '.decisions = [] | .action_items = [] | .open_questions = []' <<<"$first")" 985
  detail=$(jq -cn --argjson notes "$first" '{id: "m1", end_at: "2026-12-22T15:16:30Z", end_reason: "silence",
    notes: $notes, issues: [{key: "SANDBOX-1", source: "spoken"}]}')
  expect 0 'a meeting that ended in silence passes' check_meeting_ended "$detail"
  expect 1 'an open meeting fails' check_meeting_ended "$(jq -c 'del(.end_at)' <<<"$detail")"
  expect 1 'an office meeting that ended by leaving a call fails' check_meeting_ended "$(jq -c '.end_reason = "call_left"' <<<"$detail")"
  expect 0 'a meeting and notes that name the issue pass' check_issue_named "$detail" SANDBOX-1
  expect 1 'notes that do not name the issue fail' check_issue_named "$(jq -c '.notes.issues = []' <<<"$detail")" SANDBOX-1
  expect 1 'a meeting that does not name the issue fails' check_issue_named "$(jq -c '.issues = []' <<<"$detail")" SANDBOX-1
  expect 2 'an unread meeting is UNKNOWN' check_issue_named '' SANDBOX-1
  printf 'c-notes self-test RAN: times, the meeting'"'"'s end and the issue named each fail on a planted break\n'

  # The 15-minute bound, timed from the refinement's completion.
  expect 0 'a version 600 s after the refinement passes' check_within_bound 1000 journal 1585 1600
  expect 1 'a version not there 960 s after the refinement fails' check_within_bound 1000 journal 1960 1975
  expect 2 'a version first read across the bound is UNKNOWN' check_within_bound 1000 journal 1890 1905
  expect 2 'no refinement time is UNKNOWN' check_within_bound '' journal 1585 1600
  expect 1 'a version never read, 1000 s after the refinement, fails' check_within_bound 1000 journal 2000 ''
  expect 2 'a version never read, 500 s after the refinement, is UNKNOWN' check_within_bound 1000 journal 1500 ''
  expect 2 'a version there before any read, timed from a read, is UNKNOWN' check_within_bound 1000 read '' 1000
  expect 2 'a version first missing before the refinement read, timed from a read, is UNKNOWN' check_within_bound 1000 read 990 1005
  check_within_bound 1000 read 1585 1600
  [[ "$reason" == *'first read that showed the refinement completed'* ]] \
    || fail "self-test: a bound timed from a read does not name its limit: $reason"
  [[ "$(journal_refined_at "$(printf '%s\n' 'ghost-wispr: starting' \
    '{"timestamp":"2026-12-22T15:20:01.5Z","message":"batch refinement completed","session_id":"S1"}' \
    '{"timestamp":"2026-12-22T15:21:00Z","message":"batch refinement completed","session_id":"S2"}' \
    '{"timestamp":"2026-12-22T15:30:00Z","message":"starting batch refinement","session_id":"S1"}')" S1)" == 1797952801 ]] \
    || fail 'self-test: the journal'"'"'s refinement completion of S1 is not 2026-12-22T15:20:01Z'
  [[ -z "$(journal_refined_at '{"message":"batch refinement completed","session_id":"S2","timestamp":"2026-12-22T15:21:00Z"}' S1)" ]] \
    || fail 'self-test: another session'"'"'s refinement timed S1'
  printf 'c-notes self-test RAN: the 15-minute bound passes, fails and is UNKNOWN across it, and names its limit when no journal line times the refinement\n'

  # Drive's notes file, as the Pi-side requests return it.
  dir="$controls_dir/drive"
  mkdir "$dir"
  plant "$dir" remote.ok 'done'
  plant "$dir" folder.list.code 200
  plant "$dir" folder.list.body "{\"files\":[{\"id\":\"N1\",\"name\":\"notes.md\",\"mimeType\":\"$google_doc_type\"}]}"
  plant "$dir" file.N1.export.code 200
  plant "$dir" file.N1.export.body $'\xef\xbb\xbf'"${first_md//$'\n'/$'\r\n'}"
  expect 0 "Drive's export of the notes passes" check_drive_notes "$dir" "$first_md"
  expect 1 "Drive's copy of an older version fails" check_drive_notes "$dir" "$merged_md"
  expect 2 'no notes_markdown to compare is UNKNOWN' check_drive_notes "$dir" ''
  variant="$controls_dir/drive-variant"
  plant_variant() {
    rm -rf -- "$variant"
    cp -R -- "$dir" "$variant"
    plant "$variant" "$1" "$2"
  }
  plant_variant folder.list.body "{\"files\":[{\"id\":\"N1\",\"name\":\"notes.md\",\"mimeType\":\"$google_doc_type\"},{\"id\":\"N2\",\"name\":\"notes (1).md\",\"mimeType\":\"text/markdown\"}]}"
  expect 1 'a folder with two Markdown files fails' check_drive_notes "$variant" "$first_md"
  plant_variant folder.list.body '{"files":[{"id":"T1","name":"transcript.txt","mimeType":"text/plain"}]}'
  expect 1 'a folder with no Markdown file fails' check_drive_notes "$variant" "$first_md"
  plant_variant folder.list.body '{"files":[]}'
  expect 1 'an empty folder fails' check_drive_notes "$variant" "$first_md"
  plant_variant folder.list.body "{\"nextPageToken\":\"p2\",\"files\":[{\"id\":\"N1\",\"name\":\"notes.md\",\"mimeType\":\"$google_doc_type\"}]}"
  expect 2 'a folder list with more pages is UNKNOWN' check_drive_notes "$variant" "$first_md"
  plant_variant folder.list.code token
  expect 2 'a folder list with no token is UNKNOWN' check_drive_notes "$variant" "$first_md"
  plant_variant file.N1.export.body ''
  expect 2 'an empty export is UNKNOWN' check_drive_notes "$variant" "$first_md"
  plant_variant folder.list.body '{"files":[{"id":"N2","name":"notes.md","mimeType":"text/markdown"}]}'
  plant "$variant" file.N2.media.code 200
  plant "$variant" file.N2.media.body "$first_md"
  expect 0 'a plain Markdown file downloaded passes' check_drive_notes "$variant" "$first_md"
  printf 'c-notes self-test RAN: Drive'"'"'s notes file must be the one Markdown file and read word for word as the API'"'"'s notes\n'

  expect 0 'a rewritten version replaces the notes' check_replaces "$first_md" "$merged_md"
  expect 1 'a version that keeps the old notes and adds more fails' check_replaces "$first_md" "$first_md"$'\n'"$merged_md"
  expect 2 'a version that reads as the old is UNKNOWN' check_replaces "$first_md" "$first_md"
  expect 2 'a version with no notes_markdown is UNKNOWN' check_replaces "$first_md" ''
  expect 0 'a merged session in its sources'"'"' place passes' check_sessions_merged '{"session_ids":["S-merged"]}' S-merged
  expect 1 'a meeting that kept a source fails' check_sessions_merged '{"session_ids":["S1","S-merged"]}' S-merged
  expect 0 'a merge with an emptied version passes' check_versions_made 1 3 merge
  expect 1 'a merge with no emptied version fails' check_versions_made 1 2 merge
  printf 'c-notes self-test RAN: the version after the merge must replace the notes, after an emptied version, with the merged session alone\n'

  # A whole version's evaluation, on planted evidence.
  refined_at=1000 refined_source=journal version_unseen_at=1585 version_seen_at=1600 synced_unseen_at=1600 synced_seen_at=1615
  detail=$(jq -cn --argjson notes "$first" --arg md "$first_md" '{id: "m1", end_at: "2026-12-22T15:16:30Z", end_reason: "silence",
    notes_version: 1, generation: 0, notes: $notes, notes_markdown: $md, issues: [{key: "SANDBOX-1", source: "spoken"}]}')
  expect 0 'the planted first version passes' evaluated evaluate_version "$dir" "$detail" "$transcript" 985
  expect 1 'a version with a quote fails' evaluated evaluate_version "$dir" \
    "$(jq -c '.notes.bottom_line[0] = "“Lee will order the charger and the safety fence this week.”"' <<<"$detail")" "$transcript" 985
  expect 1 'a version with a stale Drive copy fails' evaluated evaluate_version "$dir" \
    "$(jq -c --arg md "$merged_md" '.notes_markdown = $md' <<<"$detail")" "$transcript" 985
  synced_seen_at=2100 synced_unseen_at=2085
  expect 1 'a version late in Drive fails' evaluated evaluate_version "$dir" "$detail" "$transcript" 985
  printf 'c-notes self-test RAN: a whole planted version passes, and fails with a quote, a stale Drive copy or a late sync\n'

  # c-items: the phrase before and after the delete.
  expect 0 'the merged notes hold the phrase as the notes write it' check_present "$merged_md" "$phrase_pattern"
  expect 0 'the segments hold the phrase' check_present "$transcript" "$phrase_pattern"
  expect 1 'notes without the phrase fail the control' check_present "$deleted_md" "$phrase_pattern"
  expect 0 'the notes after the delete hold no word of the phrase' check_absent "$deleted_md" "$phrase_trace"
  expect 1 'notes that kept a word of the phrase fail' check_absent "$deleted_md Elephant" "$phrase_trace"
  expect 2 'an empty read is UNKNOWN' check_absent '' "$phrase_trace"
  expect 2 'a read that did not hold the phrase before is UNKNOWN' check_absent "$deleted_md" "$phrase_trace" 1
  set_phrase 'one' && fail 'self-test: a one-word phrase was taken'
  set_phrase 'the big red' && fail 'self-test: a phrase with no word of four letters was taken'
  set_phrase "$phrase"
  [[ "$phrase_trace" == '(^|[^[:alnum:]])(purple|elephant|seventeen)([^[:alnum:]]|$)' ]] \
    || fail "self-test: the phrase's trace is $phrase_trace"
  printf 'c-items self-test RAN: the deleted phrase must be in each read before the delete and in none after it\n'

  # c-items: the notifications delivered.
  delivered=$(for index in 1 2 3 4 5; do
    session=20261222150005-merged
    if (( index == 1 )); then
      session=20261222150005
    fi
    envelope "$(payload "$index" "$session")"
  done)
  list=$(meeting_notifications "$(notifications <(printf '%s\n' 'Subscribing on notifications.ghostwispr.>' "$delivered" \
    "$(envelope "$(jq -c '.meeting_id = "meeting-other" | .version = "9"' <<<"$(payload 9)")")"))" meeting-20261222T150010Z)
  [[ "$(jq 'length' <<<"$list")" == 5 ]] || fail "self-test: the meeting's notifications are $(jq 'length' <<<"$list"), want 5"
  expect 0 'one notification for each of five versions passes' check_notification_count "$list" 5 "$baseline"
  expect 1 "the delivered list without the deletion version's notification fails the count" \
    check_notification_count "$(jq -c 'map(select(.payload.version != "4"))' <<<"$list")" 5 "$baseline"
  expect 1 'a version delivered twice fails' check_notification_count "$(jq -c '. + [.[0]]' <<<"$list")" 5 "$baseline"
  expect 1 'a version Ghost Wispr does not list fails' check_notification_count "$list" 4 "$baseline"
  expect 2 'no notification at all is UNKNOWN' check_notification_count '[]' 5 "$baseline"
  expect 2 'no version listed is UNKNOWN' check_notification_count "$list" 0 "$baseline"
  expect 2 'a version made before the subscriber started, not seen, is UNKNOWN' check_notification_count \
    "$(jq -c 'map(select(.payload.version != "1"))' <<<"$list")" 5 1
  # The control on the citemscontrol build: versions 1 to 3, the deletion's version 2 not announced,
  # and the build's journal line for it, beside one of another meeting.
  local control_list control_journal
  control_list=$(jq -c 'map(select(.payload.version == "1" or .payload.version == "3"))' <<<"$list")
  drop_line() { jq -cn --arg m "$control_drop_message" --arg id "$1" --argjson v "$2" \
    '{timestamp: "2026-12-22T15:30:00Z", level: "WARN", message: $m, module: "envoy", meeting_id: $id, version: $v}'; }
  control_journal=$(printf '%s\n' 'ghost-wispr: starting' "$(drop_line meeting-other 2)" "$(drop_line meeting-20261222T150010Z 2)")
  expect 0 'the control passes when the count falls short by the version the build dropped' \
    check_control_shortfall "$control_list" 3 2 "$control_journal" meeting-20261222T150010Z
  check_control_shortfall "$control_list" 3 2 "$control_journal" meeting-20261222T150010Z
  [[ "$reason" == *'no notification for version 2'*'journal names version 2 of meeting meeting-20261222T150010Z as not sent'* ]] \
    || fail "self-test: the control does not name the version missing and the one the build dropped: $reason"
  expect 2 'a count that does not fall short on the citemscontrol build is UNKNOWN' check_control_shortfall \
    "$(jq -c 'map(select((.payload.version | tonumber) <= 3))' <<<"$list")" 3 2 "$control_journal" meeting-20261222T150010Z
  expect 1 'a count short of a version the build did not drop as well fails' check_control_shortfall \
    "$(jq -c 'map(select(.payload.version == "1"))' <<<"$list")" 3 2 "$control_journal" meeting-20261222T150010Z
  expect 1 'a count with another version twice as well fails' check_control_shortfall \
    "$(jq -c '. + [.[0]]' <<<"$control_list")" 3 2 "$control_journal" meeting-20261222T150010Z
  expect 2 'a count short of more versions, each of which the build names as not sent, is UNKNOWN' check_control_shortfall \
    "$(jq -c 'map(select(.payload.version == "1"))' <<<"$list")" 3 2 \
    "$control_journal"$'\n'"$(drop_line meeting-20261222T150010Z 3)" meeting-20261222T150010Z
  expect 2 'a journal that could not be read makes the control UNKNOWN' check_control_shortfall \
    "$control_list" 3 2 '' meeting-20261222T150010Z
  expect 2 'a journal that names another version as not sent makes the control UNKNOWN' check_control_shortfall \
    "$control_list" 3 2 "$(drop_line meeting-20261222T150010Z 3)" meeting-20261222T150010Z
  expect 2 "a journal that names another meeting's version alone makes the control UNKNOWN" check_control_shortfall \
    "$control_list" 3 2 "$(drop_line meeting-other 2)" meeting-20261222T150010Z
  expect 2 'a control with no deletion version is UNKNOWN' check_control_shortfall \
    "$control_list" 3 '' "$control_journal" meeting-20261222T150010Z
  (
    check_notification_count() { reason='planted blind count'; return 0; }
    expect 2 'a count check that cannot see a missing version makes the control UNKNOWN' check_control_shortfall \
      "$control_list" 3 2 "$control_journal" meeting-20261222T150010Z
  ) || exit 1
  printf '%s\n' "c-items self-test RAN: the count needs one notification for each version listed and fails without the deletion version's, and its control on the citemscontrol build passes only when the count falls short by the version the build's journal names as not sent"

  local good sessions_json='["20261222150005","20261222150240","20261222150005-merged","meeting-20261222T150010Z"]'
  good=$(jq -c '.[3]' <<<"$list")
  expect 0 'a notification with the fields passes' check_notification_fields "$good" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification for another meeting fails' check_notification_fields \
    "$(jq -c '.payload.meeting_id = "meeting-other"' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification of a session the meeting never held fails' check_notification_fields \
    "$(jq -c '.payload.session_id = "20250101000000"' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification with a calendar event fails' check_notification_fields \
    "$(jq -c '.payload.event_id = "evt-cal-1"' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification that does not name the issue fails' check_notification_fields \
    "$(jq -c '.payload.issues = "OTHER-2"' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification whose route is a session'"'"'s fails' check_notification_fields \
    "$(jq -c '.payload.meeting_url = "https://ghost-wispr.example-tailnet.ts.net/api/sessions/20261222150005"' <<<"$good")" \
    meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification with no version fails' check_notification_fields \
    "$(jq -c 'del(.payload.version)' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification with no link to its session fails' check_notification_fields \
    "$(jq -c 'del(.payload.session_url)' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification whose link names another session fails' check_notification_fields \
    "$(jq -c '.payload.session_url = "https://ghost-wispr.example-tailnet.ts.net/api/sessions/20261222150240"' <<<"$good")" \
    meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification with no notes preset fails' check_notification_fields \
    "$(jq -c 'del(.payload.summary_preset)' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification with a session summary'"'"'s preset fails' check_notification_fields \
    "$(jq -c '.payload.summary_preset = "default"' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 0 'a notification with no model, as an emptied version has, passes' check_notification_fields \
    "$(jq -c 'del(.payload.summary_model)' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 0 'a notification of a meeting with no session left, named by its id and with no link, passes' check_notification_fields \
    "$(jq -c '.payload.session_id = "meeting-20261222T150010Z" | del(.payload.session_url)' <<<"$good")" \
    meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  expect 1 'a notification named by the meeting'"'"'s id with a link fails' check_notification_fields \
    "$(jq -c '.payload.session_id = "meeting-20261222T150010Z"' <<<"$good")" meeting-20261222T150010Z "$sessions_json" SANDBOX-1
  [[ "$(jq -r '.payload | [.session_url, .summary_model, .summary_preset] | map(select(. != null)) | length' <<<"$good")" == 3 ]] \
    || fail 'self-test: the planted notification lacks a link, a model or a preset'
  expect 0 'a notification with its link, model and preset and no words passes' check_no_words "$good" "$transcript" "$phrase_trace"
  expect 1 'a notification with a title fails' check_no_words \
    "$(jq -c '.payload.title = "Warehouse"' <<<"$good")" "$transcript" "$phrase_trace"
  expect 1 'a notification with a summary fails' check_no_words \
    "$(jq -c '.payload.summary = "The team met."' <<<"$good")" "$transcript" "$phrase_trace"
  expect 1 'a message that carries the meeting'"'"'s words fails' check_no_words \
    "$(jq -c '.message += ": new warehouse robot"' <<<"$good")" "$transcript" "$phrase_trace"
  expect 1 'a field that holds the deleted phrase fails' check_no_words \
    "$(jq -c '.payload.issues = "SANDBOX-1,elephant"' <<<"$good")" "$transcript" "$phrase_trace"
  expect 0 'no session announcing its own summary passes' check_member_announcements \
    "$(notifications <(printf '%s\n' "$delivered"))" "$sessions_json"
  expect 1 'a member session announcing its own summary fails' check_member_announcements \
    "$(notifications <(envelope "$(jq -c 'del(.meeting_id, .meeting_url)' <<<"$(payload 3 20261222150240)")"))" "$sessions_json"
  expect 0 'a route that answers with the meeting passes' check_route 200 '{"id":"meeting-20261222T150010Z","notes_version":5}' meeting-20261222T150010Z
  expect 1 'a route that answers with another meeting fails' check_route 200 '{"id":"meeting-other"}' meeting-20261222T150010Z
  expect 2 'a route with no answer is UNKNOWN' check_route 000 '' meeting-20261222T150010Z
  printf 'c-items self-test RAN: each notification needs its fields and no words of the meeting, and its route the meeting\n'

  # The Pi-side requests themselves, run as the Pi runs them, against a fake curl that answers as
  # the token service, IAM and Drive would, a fake sudo whose journalctl prints a recorder line,
  # and a fake aplay that lists the loopback.
  local fake_bin="$controls_dir/bin" fake_log="$controls_dir/fake.log" root="$controls_dir/pi" evidence wav
  mkdir -p "$fake_bin" "$root"
  fake_curl >"$fake_bin/curl"
  fake_openssl >"$fake_bin/openssl"
  fake_sudo "$controls_dir/journalctl.args" >"$fake_bin/sudo"
  fake_aplay >"$fake_bin/aplay"
  chmod +x "$fake_bin/curl" "$fake_bin/openssl" "$fake_bin/sudo" "$fake_bin/aplay"
  printf 'planted device certificate' >"$root/device.crt"
  printf 'planted key' >"$root/key.pem"
  jq -n --arg root "$root" '{cert_configs: {workload: {cert_path: "\($root)/device.crt", key_path: "\($root)/key.pem"}}}' \
    >"$root/certificate_config.json"
  jq -n --arg config "$root/certificate_config.json" '{type: "external_account",
    audience: "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/ghost-wispr/providers/ghost-wispr",
    subject_token_type: "urn:ietf:params:oauth:token-type:mtls", token_url: "https://sts.test/v1/token",
    service_account_impersonation_url: "https://iam.test/v1/projects/-/serviceAccounts/ghost-wispr@test.iam.gserviceaccount.com:generateAccessToken",
    credential_source: {certificate: {certificate_config_location: $config}}}' >"$root/google-credentials.json"
  wav="$root/meeting.wav"
  printf 'RIFF\044\000\000\000WAVEfmt ' >"$wav"
  : >"$fake_log"
  evidence=$(mktemp -d "$controls_dir/evidence.XXXXXX")
  FAKE_LOG=$fake_log FAKE_LISTING="{\"files\":[{\"id\":\"N1\",\"name\":\"notes.md\",\"mimeType\":\"$google_doc_type\"},{\"id\":\"A1\",\"name\":\"audio.mp3\",\"mimeType\":\"audio/mpeg\"}]}" \
    FAKE_EXPORT=$'\xef\xbb\xbf'"${merged_md//$'\n'/$'\r\n'}" PATH="$fake_bin:$PATH" \
    bash -s <<<"$(remote_script "$(printf 'drive_folder\tfolder\tF1\njournal\tjournal\t1797948000\nloopback\tloopback\t-\nrecording\trecording\t%s\n' "$wav")" "$root")" \
    | tar -x -C "$evidence" -f - || fail 'self-test: the Pi-side requests did not run'
  [[ ! -s "$fake_log" ]] || fail "self-test: the fake curl saw $(one_line "$(<"$fake_log")")"
  if grep -rlq -- secret "$evidence"; then
    fail "self-test: a token is in the evidence: $(one_line "$(grep -rl -- secret "$evidence")")"
  fi
  expect 0 "the Pi-side Drive read of the notes file passes" check_drive_notes "$evidence" "$merged_md"
  expect 1 "the Pi-side Drive read of an older version fails" check_drive_notes "$evidence" "$first_md"
  [[ ! -e "$evidence/file.A1.media.body" ]] || fail 'self-test: the Pi-side read downloaded a recording'
  [[ "$(result "$evidence" recording.head)" == 'RIFF WAVE' ]] || fail "self-test: the recording reads as $(result "$evidence" recording.head)"
  grep -q '^card [0-9]*: Loopback ' <<<"$(result "$evidence" loopback.cards)" || fail 'self-test: the loopback card was not read'
  [[ "$(journal_refined_at "$(result "$evidence" journal.lines)" S1)" == 1797952801 ]] || fail 'self-test: the journal was not read'
  grep -Fq -- '--since @1797948000' "$controls_dir/journalctl.args" || fail 'self-test: journalctl was not asked from the run'"'"'s start'
  printf 'c-notes self-test RAN: the Pi-side token, Drive, journal, loopback and recording reads, run against fakes, give the evidence the checks read, and no token reaches an argument or the evidence\n'
)

while [[ $# -gt 0 ]]; do
  case "$1" in
    --host)
      [[ $# -ge 2 ]] || fail '--host needs a value'
      host=$2
      shift 2
      ;;
    --run)
      [[ $# -ge 2 ]] || fail '--run needs the ID of a Release workflow run'
      [[ "$2" =~ ^[0-9]+$ ]] || fail "not the ID of a workflow run (the number after /actions/runs/ in its URL): $2"
      run_id=$2
      shift 2
      ;;
    --meeting)
      [[ $# -ge 2 ]] || fail '--meeting needs a meeting id'
      [[ "$2" =~ ^[A-Za-z0-9_-]+$ ]] || fail "not a meeting id: $2"
      given_meeting=$2
      shift 2
      ;;
    --issue)
      [[ $# -ge 2 ]] || fail '--issue needs an issue key'
      [[ "$2" =~ ^[A-Z][A-Z0-9]*-[0-9]+$ ]] || fail "not an issue key: $2"
      issue_key=$2
      shift 2
      ;;
    --phrase)
      [[ $# -ge 2 ]] || fail '--phrase needs its words'
      phrase=$2
      shift 2
      ;;
    --log)
      [[ $# -ge 2 ]] || fail '--log needs a file'
      log_file=$2
      shift 2
      ;;
    --self-test)
      self_test=true
      shift
      ;;
    --help)
      usage
      exit 0
      ;;
    -*) fail "unknown argument: $1" ;;
    *)
      [[ -z "$recording" ]] || fail "a second recording: $1"
      recording=$1
      shift
      ;;
  esac
done

phrase_pattern=
phrase_trace=
if [[ "$self_test" == true ]]; then
  for command in awk base64 bash cat chmod cp cut date grep jq mktemp sed sort tar tr; do
    command -v "$command" >/dev/null || fail "self-test requires $command"
  done
  run_self_test
  exit
fi

[[ -n "$recording" || -n "$given_meeting" ]] || fail 'name a recording on the Pi, or --meeting ID (see --help)'
[[ -z "$recording" || -z "$given_meeting" ]] || fail 'a recording and --meeting cannot both be given'
[[ "$recording" != *$'\t'* && "$recording" != *$'\n'* ]] || fail 'the recording path holds a tab or a line break'
[[ -z "$run_id" || -n "$recording" ]] || fail '--run needs a RECORDING: the control plays it into the citemscontrol build'
[[ -z "$run_id" || "$host" == "$PI_HOST" ]] \
  || fail "--run starts the builds on $PI_HOST (branch-run.sh reads PI_HOST), not on --host $host"
set_phrase "$phrase" || fail "--phrase needs two words or more, one of them of four or more letters: $phrase"
for command in awk curl cut date grep jq mktemp nats sed sort ssh tar tee tr; do
  command -v "$command" >/dev/null || fail "missing required command: $command"
done
# The busy rule and the lock of the temporary units that the stop of the citemscontrol build shares
# with branch-run.sh: PI_LIB_BUSY_REASON_FILTER and PI_LIB_TEMPORARY_UNIT_LOCK.
[[ -r "$script_dir/pi-lib.sh" ]] || fail "cannot read $script_dir/pi-lib.sh, the rules this script shares with branch-run.sh"
# shellcheck source=pi-lib.sh
source "$script_dir/pi-lib.sh"
readonly remote="ghost-wispr@$host"
readonly unit_url="https://$host"
log_file=${log_file:-accept-meeting-$(date -u +%Y%m%dT%H%M%SZ).log}
: >"$log_file" || fail "cannot write $log_file"
meeting_id=
meeting_ready=false
setup_problem='the setup did not finish'
baseline_version=0
meeting_sessions=()
known_sessions=()
merged_session=
merged_detail=
round_detail=
journal_since=
transcript_before=
control_status=2
control_reason='not run: give --run RUN_ID, so that the driver starts that run'"'"'s citemscontrol build (branch-run.sh RUN_ID --build citemscontrol) and runs the control on it first'
control_file=
delete_segment=
delete_revision=
session_before=
notes_before=1
items_before=1
drive_before=1
declare -A refined_seen=()
overall=0

run_live 2>&1 | tee -- "$log_file"
status=${PIPESTATUS[0]}
printf 'The run'"'"'s output is in %s.\n' "$log_file" | tee -a -- "$log_file"
exit "$status"
