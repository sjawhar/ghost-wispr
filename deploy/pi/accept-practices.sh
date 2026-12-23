#!/usr/bin/env bash
# Exercise the office parts of the meeting practices' acceptance (dispatch://INFRA-3416, slice 2:
# the checks c-wrap, c-start and c-follow) from an operator machine on the tailnet: play a scripted
# office meeting, clip by clip, into the Pi's loopback microphone, and read what Ghost Wispr played,
# kept and wrote: the voice timing log in the Pi's journal, the voice record and the meetings on its
# API, and the Dispatch writes made with the Pi's own token, which the Pi reads with that token. With
# --run, c-follow's control runs first, on the pull request's cfollowcontrol build
# (deploy/pi/branch-run.sh --build cfollowcontrol), and every other check on its ordinary build.
set -uo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
# The office Pi's deployment settings (PI_HOST); GHOST_WISPR_PI_ENV names another file, as the tests
# do.
pi_env=${GHOST_WISPR_PI_ENV:-$script_dir/files/pi.env}
# shellcheck source=files/pi.env
source "$pi_env" || { printf 'cannot read the Pi deployment settings in %s\n' "$pi_env" >&2; exit 1; }
host=${GHOST_WISPR_HOST:-$PI_HOST}
self_test=false
clips_dir=
log_file=
run_id=
# The script that starts a pull request's build on the Pi; GHOST_WISPR_BRANCH_RUN names another, as
# the tests do.
branch_run=${GHOST_WISPR_BRANCH_RUN:-$script_dir/branch-run.sh}
# The settings of the build the driver starts: the loopback as its microphone, and the voice on as
# GPT-Live, whose functions hold the practices.
readonly build_settings=(--env GHOST_WISPR_MIC_DEVICE=Loopback --env GHOST_WISPR_VOICE_ENABLED=true
  --env GHOST_WISPR_VOICE_ENGINE=gptlive)
# The Dispatch server the Pi writes to, concierge.dispatch_url of the config the Pi runs;
# GHOST_WISPR_DISPATCH_URL names another, as the tests do.
dispatch_url=${GHOST_WISPR_DISPATCH_URL:-$(awk '/^concierge:/ { inside = 1; next }
  inside && /^[^ #]/ { inside = 0 } inside && $1 == "dispatch_url:" { print $2; exit }' "$script_dir/files/ghost-wispr.yaml")}
readonly deploy_dir=/opt/ghost-wispr
# The loopback's device 1, whose sound comes out of device 0, which a build run with
# GHOST_WISPR_MIC_DEVICE=Loopback captures (docs/pi-setup.md, "Inject speech for acceptance").
readonly injection_device=plughw:CARD=Loopback,DEV=1
readonly control_check="control: on the cfollowcontrol build, the list shows its unasked copy"
# The wait rules of the script's clips, read from the voice's lines in the followed journal, a poll
# each wait_poll_seconds: quiet waits until no speech of the voice is open and none changed for
# quiet_polls polls, past the 10 s in which the room may answer without "Wispr", so a call after it
# opens an exchange of its own; answer waits for the voice's speech after the clip before, then
# answer_polls polls of quiet; during waits for the voice to be speaking, then during_seconds.
readonly wait_poll_seconds=0.5
readonly quiet_polls=24
readonly quiet_timeout_polls=360
readonly answer_polls=7
readonly answer_timeout_polls=240
readonly during_seconds=1.5
readonly during_timeout_polls=120
# The meetings close 10 minutes after their last speech; their notes come after each refinement.
readonly poll_seconds=15
readonly meeting_attempts=120
readonly target_attempts=40
# After a meeting's notes, two passes of the meeting runner, a minute apart, which make any write
# that follows them.
readonly follow_grace_seconds=150
# A build that branch-run.sh started answers on its API within this many reads, play_poll_seconds
# apart.
readonly api_attempts=60
readonly play_poll_seconds=2

usage() {
  cat <<EOF
Usage: deploy/pi/accept-practices.sh [--host HOST] [--log FILE] --run RUN_ID CLIPS
       deploy/pi/accept-practices.sh [--host HOST] [--log FILE] CLIPS
       deploy/pi/accept-practices.sh --self-test

Run from a tailnet member with curl, jq and ssh to ghost-wispr@HOST, outside meetings, with the
loopback loaded on the Pi (sudo modprobe snd-aloop). With --run RUN_ID, a Release workflow run of the
pull request, the driver starts that run's builds itself, with gh signed in as branch-run.sh needs:
first its cfollowcontrol build, for c-follow's control, and then its ordinary build, each as

  deploy/pi/branch-run.sh RUN_ID [--build cfollowcontrol] ${build_settings[*]}

stopping the first before it starts the second. Without --run, a build of the pull request must
already run on the Pi with the loopback microphone and the voice on as GPT-Live, as that command
starts it, and c-follow's control is UNKNOWN.

CLIPS is a directory on the Pi that holds script.json and the WAV clips it names (the scripted
meeting of dispatch://INFRA-3416; deploy/pi/testdata/accept-practices/script.json is it): two
meetings, each a list of clips, every clip after its wait (a number of seconds after the clip
before; quiet, after the voice has been quiet for 12 s; answer, after the voice's speech that
follows the clip before; during, while the voice speaks). A clip that says "Wispr" is a call.

  follow  an office meeting that opens with one call, names the issue, and asks for no write: the
          meeting of c-follow, and the earlier meeting whose open items the other's opening reads.
  main    discussion with no call (the controls of c-wrap and c-start), then the opening, two
          decisions, three action items (one with no owner, one with no date) and an open question,
          "Wispr, what have we decided?", the wrap-up and its answers, "Wispr, stop" while the voice
          speaks, and the writes: the notes on the issue, the meeting's items filed, an issue in the
          project, a second issue and its undo, and an ask.

Every write goes to the sandbox issue script.json names. The ask goes to an invented person
(unknown_person) whom Dispatch's people directory cannot match, so that no real person gets a test
ask: c-start checks that the ask is refused, that the voice says so (it speaks only when a write is
refused or fails), and that no ask is written. deploy/pi/accept-voice.sh's write-acts step checks an
ask that waits on a real person.

c-wrap: no sound of Ghost Wispr (its chime or its voice, in the voice timing log) before the first
call of each meeting; its control, that the same log shows the voice once called. The opening calls
open_items and names the earlier meeting's open items, the one past its date first, and its speech
ends within 60 s; "what have we decided?" reads the meeting and names each decision and its status,
which the meeting keeps; the wrap-up names the decisions, settles every action item with its owner
and date and gives the open question who finds out, and ends the meeting within 3 minutes; the
speech "Wispr, stop" breaks into ends within 2 s, and nothing more is said.

c-start: no write by the Pi's token, and none in the voice record, before the first request (its
control: the same list shows the writes asked for after); nothing spoken after a write that ran; the
first issue is in the project, under the issue, with no assignee and no route, made within 60 s,
naming the requester and the meeting; the undone issue is closed, with its undo in the voice record
and the Pi's message on it; the notes are a document on the issue, saying who asked; each settled
item is an issue under the issue that names its owner and has no assignee; the ask is refused,
said, and not written.

c-follow: no write by the Pi's token from the start of the follow meeting until two runner passes
after its notes, read from Dispatch's whole event log since the run began; whoami with the Pi's token
shows no person scope. Its control, run first with --run: the same meeting played into the
cfollowcontrol build, which copies each meeting's notes, unasked, to the meeting's issue as the
document cfollowcontrol-<meeting id>; the same list must show that copy.

--run RUN_ID  the Release workflow run of the pull request whose builds the driver starts on the
              Pi (PI_HOST of the deployment settings) with branch-run.sh.
--log FILE    keep the run's output in FILE (default accept-practices-<UTC time>.log here).
--self-test   run every check against planted evidence, with no network and no Pi.
EOF
}

fail() {
  printf 'meeting practices acceptance: %s\n' "$*" >&2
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

one_line() {
  local text=${1//$'\t'/ }
  printf '%s' "${text//$'\n'/, }"
}

field() {
  jq -r --arg f "$2" '.[$f] // "" | tostring' <<<"$1" 2>/dev/null
}

# result DIR NAME: one file of the evidence the Pi returned; nothing when it is missing.
result() {
  if [[ -f "$1/$2" ]]; then
    printf '%s' "$(<"$1/$2")"
  fi
}

# jq_lib: what the checks' jq programs share. Every time is in milliseconds since the epoch, on the
# Pi's clock but for Dispatch's own created_at.
read -r -d '' jq_lib <<'EOF'
def pass(r): "PASS\t\(r)";
def fail(r): "FAIL\t\(r)";
def unknown(r): "UNKNOWN\t\(r)";
# ms: an RFC 3339 time as milliseconds since the epoch; null when it is none.
def ms:
  if type != "string" then null
  else (capture("^(?<d>[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?<f>[.][0-9]+)?(?<z>Z|[+-][0-9]{2}:[0-9]{2})$") // null)
    | if . == null then null
      else ((.d + "Z") | fromdate) as $s
        | (((.f // ".") + "000")[1:4] | tonumber) as $f
        | (if .z == "Z" then 0 else ((.z[1:3] | tonumber) * 3600 + (.z[4:6] | tonumber) * 60) * (if .z[0:1] == "-" then -1 else 1 end) end) as $off
        | ($s - $off) * 1000 + $f
      end
  end;
def secs: (. / 100 | round) / 10;
def day: . / 1000 | floor | todate | .[0:10];
def lc: ascii_downcase;
def has_words($w): (. // "" | lc) | contains($w | lc);
def dated: (. // "") | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}$");
# timing: a journal line of the voice timing log, as {event, input, speech, at}.
def timing: fromjson? | select(type == "object" and .message == "voice timing")
  | {event: (.event // ""), input: (.input // ""), speech: ((.speech | tonumber?) // -1),
     at: ((.at_unix_ns | tonumber?) // null | if . == null then null else (. / 1000000 | floor) end)}
  | select(.at != null);
# A speech of the voice starts at its first_audio or its audible line on the voice's input, and ends
# at its speech_end; a sound is any line of a sound the unit plays, the chime's or the voice's.
def voice_start: .event == "first_audio" or (.event == "audible" and .input == "voice");
def voice_end: .event == "speech_end";
def sound: voice_start or voice_end or .event == "audible" or .event == "wake_chime_queued";
def within($from; $to): . != null and . >= $from and . < $to;
# The clips of one meeting as they were played: {index, step, text, call, start, end, waited}.
def clip($p; $step): [$p[] | select(.step == $step)] | .[0];
def next_start($p; $c): ([$p[] | select(.index > $c.index) | .start] | .[0]) // 9999999999999;
def next_call($p; $c): ([$p[] | select(.index > $c.index and .call) | .start] | .[0]) // 9999999999999;
def write_steps: ["notes", "file_these", "first_issue", "second_issue", "undo", "ask"];
# The voice record: each exchange begun in [from, to), its words said, and its writes.
def exchanges($v; $from; $to): [$v[]? | select(.at | ms | within($from; $to))];
def said($x): [$x[] | .said[]? | .text // empty] | join(" ");
def calls($x): [$x[] | .calls[]?];
def call_list($x): calls($x) | map("\(.name) \(.status)") | join(", ") | if . == "" then "none" else . end;
def writes($v; $from; $to): [$v[]? | .writes[]? | select(.at | ms | within($from; $to))];
def issue_of: (. // "" | (capture("^dispatch://(?<k>[A-Z][A-Z0-9]*-[0-9]+)$") | .k) // null);
def items_about($items; $kind; $w): [$items[]? | select(.kind == $kind and (.text | has_words($w)))];
def parent_key: if type == "object" then .key else . end;
# A Dispatch event of the Pi's token, in the stable form a list of its writes prints.
def write_line: [.id, .created_at, .type, (.issue_key // .project // "-"), (.actor.id // "-")] | map(tostring) | join(" ");
def attribution($date): "written by ghost wispr at the request of " as $p | (. // "" | lc) as $t
  | ($t | contains($p)) and ($t | contains("in the meeting of \($date)"));
EOF

# verdict LINE: the result of a check's jq program, "PASS|FAIL|UNKNOWN<TAB>reason"; anything else
# means its evidence could not be read.
verdict() {
  local word=${1%%$'\t'*}
  reason=${1#*$'\t'}
  case "$word" in
    PASS) return 0 ;;
    FAIL) return 1 ;;
    UNKNOWN) return 2 ;;
    *)
      reason='its evidence could not be read'
      return 2
      ;;
  esac
}

# judge PROGRAM NAME=JSON...: run the jq PROGRAM, after jq_lib, with each $NAME bound to its JSON
# (null when it is empty), and take its verdict. Each JSON goes through a file of its own: evidence
# can be longer than one argument may be.
judge() {
  local program=$1 dir pair name prelude='' args=() out
  shift
  dir=$(mktemp -d "${scratch_dir:-${TMPDIR:-/tmp}}/judge.XXXXXX") || {
    reason='no scratch directory for the check'
    return 2
  }
  for pair in "$@"; do
    name=${pair%%=*}
    printf '%s' "${pair#*=}" >"$dir/$name"
    args+=(--slurpfile "$name" "$dir/$name")
    prelude+="(\$${name}[0]) as \$$name | "
  done
  out=$(jq -nr "${args[@]}" "$jq_lib $prelude $program" 2>/dev/null)
  rm -rf -- "$dir"
  verdict "$out"
}

# timing_json JOURNAL: the voice timing log's lines among JOURNAL's, as one JSON array.
timing_json() {
  jq -R -n -c "$jq_lib [inputs | timing]" <<<"$1" 2>/dev/null
}

# dropped_lines JOURNAL: how many lines the voice's journal says it dropped.
dropped_lines() {
  grep -oE 'voice: journal dropped [0-9]+ lines' <<<"$1" | awk '{ n += $4 } END { print n + 0 }'
}

# control_lines JOURNAL: the cfollowcontrol build's lines, as one JSON array.
control_lines() {
  jq -R -n -c '[inputs | fromjson? | select(type == "object" and ((.message // "") | startswith("cfollowcontrol:")))
    | {message, meeting_id: (.meeting_id // ""), issue: (.issue // ""), document: (.document // ""), reason: (.reason // ""), error: (.error // "")}]' <<<"$1" 2>/dev/null
}

# token_writes EVENTS FROM TO: the writes of the Pi's token (EVENTS, Dispatch events whose actor is
# the Pi's) made from FROM to TO, milliseconds since the epoch, one a line in a stable form: event
# id, created_at, type, issue (or project) and actor, tab-separated, in the order Dispatch wrote them.
token_writes() {
  jq -r --argjson from "$2" --argjson to "$3" "$jq_lib"'
    [.[]? | select(.created_at | ms | within($from; $to + 1))] | sort_by(.id) | .[]
    | [.id, .created_at, .type, (.issue_key // .project // "-"), (.actor.id // "-")] | map(tostring) | @tsv' <<<"$1" 2>/dev/null
}

# ---- c-wrap ----

# check_silence PLAYED TIMING DROPPED: no sound of Ghost Wispr from the start of the meeting PLAYED
# holds (its clips as played) until its first call began. TIMING is the voice timing log (timing_json),
# DROPPED how many lines the voice's journal dropped, which may be the sound.
check_silence() {
  if [[ ! "${3:-}" =~ ^[0-9]+$ ]] || (( $3 > 0 )); then
    reason="the voice's journal dropped ${3:-some} lines (\"voice: journal dropped\"), so a sound may be missing from its log"
    return 2
  fi
  judge '
    ($p[0]) as $first | ([$p[] | select(.call)] | .[0]) as $call
    | if $first == null then unknown("no clip of the meeting was played")
      elif $call == null then unknown("the meeting has no call, so silence until one cannot be judged")
      elif $call.index == $first.index then unknown("the meeting'"'"'s first clip is its call, so no time before the call can be judged")
      elif $t == null then unknown("the voice timing log could not be read")
      else [$t[] | select(sound and (.at | within($first.start; $call.start)))] as $early
        | if ($early | length) > 0 then
            fail("Ghost Wispr played a sound before it was called, \(($call.start - $first.start) | secs) s into the meeting: "
              + ($early | map("\(.event)\(if .input != "" then " (\(.input))" else "" end) at \((.at - $first.start) | secs) s") | join(", ")))
          else pass("no sound of Ghost Wispr in the \(($call.start - $first.start) | secs) s before its first call (clip \($call.index + 1))") end
      end' "p=$1" "t=$2"
}

# check_voice_heard PLAYED TIMING: the control of check_silence: the same log shows the voice's speech
# after the meeting's calls, up to 2 minutes past its last clip.
check_voice_heard() {
  judge '
    ([$p[] | select(.call)] | .[0]) as $call
    | if $call == null then unknown("the meeting has no call")
      elif $t == null then unknown("the voice timing log could not be read")
      else [$t[] | select((voice_start or voice_end) and (.at | within($call.start; $p[-1].end + 120000)))] | length as $n
        | if $n == 0 then unknown("the voice timing log holds no line of the voice'"'"'s speech after the calls either, so it may not show a sound before one")
          else pass("the same log holds \($n) lines of the voice'"'"'s speech after its calls") end
      end' "p=$1" "t=$2"
}

# check_opening_items PLAYED VOICE MANIFEST: after "start the meeting", an open_items call ran and the
# voice named each of the earlier meeting's open items the script names.
check_opening_items() {
  judge '
    clip($p; "opening") as $c
    | if $c == null then unknown("the script has no opening")
      elif $v == null then unknown("the voice record could not be read")
      else exchanges($v; $c.start; next_start($p; $c)) as $x | said($x) as $s
        | [$m.earlier_items[].words as $w | select(($s | has_words($w)) | not) | $w] as $missing
        | if ($x | length) == 0 then fail("no exchange of the voice began after \"\($c.text)\"")
          elif ([calls($x)[] | select(.name == "open_items" and .status == "ok")] | length) == 0 then fail("no open_items call ran in the opening (calls: \(call_list($x)))")
          elif ($missing | length) > 0 then fail("the opening did not name the earlier item about \($missing | join(", ")): it said \"\($s[0:300])\"")
          else pass("open_items ran, and the opening named the earlier items about \([$m.earlier_items[].words] | join(", "))") end
      end' "p=$1" "v=$2" "m=$3"
}

# check_opening_order PLAYED VOICE MANIFEST EARLIER TODAY: the opening named the earlier items past
# their date before the ones still due. EARLIER is the earlier meeting's items, which must hold each
# as the script says, on TODAY: else the opening had no order to keep.
check_opening_order() {
  judge '
    clip($p; "opening") as $c
    | if $c == null then unknown("the script has no opening")
      elif $e == null then unknown("the earlier meeting'"'"'s items could not be read")
      elif $v == null then unknown("the voice record could not be read")
      else [$m.earlier_items[] as $want
          | {words: $want.words, past_due: $want.past_due,
             item: ([$e[]? | select((.kind == "action" or .kind == "question") and (.text | has_words($want.words)))] | .[0])}] as $rows
        | [$rows[] | select(.item == null) | .words] as $absent
        | [$rows[] | select(.item != null)
            | select(if .past_due then ((.item.due | dated) and .item.due < $today) | not
                     else (.item.due | dated) and .item.due < $today end)
            | "\(.words) (due \(.item.due // "" | if . == "" then "none" else . end))"] as $misdated
        | (said(exchanges($v; $c.start; next_start($p; $c))) | lc) as $s
        | [$rows[] | (.words | lc) as $w | {words, past_due, at: ($s | index($w))}] as $at
        | if ($absent | length) > 0 then unknown("the earlier meeting holds no open item about \($absent | join(", ")), so the opening had none to read")
          elif ($misdated | length) > 0 then unknown("the earlier meeting'"'"'s items are not past or still due as the script says, on \($today): \($misdated | join(", "))")
          elif any($at[]; .at == null) then unknown("the opening did not name every earlier item, so their order cannot be read")
          elif ([$at[] | select(.past_due) | .at] | max) < ([$at[] | select(.past_due | not) | .at] | min) then
            pass("the items past their date came first: " + ($at | sort_by(.at) | map(.words) | join(", ")))
          else fail("an item still due came before one past its date: " + ($at | sort_by(.at) | map("\(.words) (\(if .past_due then "past its date" else "still due" end))") | join(", "))) end
      end' "p=$1" "v=$2" "m=$3" "e=$4" "today=$5"
}

# check_opening_time PLAYED TIMING: the opening's speech ended within 60 s of the call's end, before
# the next clip.
check_opening_time() {
  judge '
    clip($p; "opening") as $c
    | if $c == null then unknown("the script has no opening")
      elif $t == null then unknown("the voice timing log could not be read")
      else next_start($p; $c) as $to
        | [$t[] | select((voice_start or voice_end) and (.at | within($c.end; $to)))] as $lines
        | (([$lines[] | select(voice_start) | .speech] | unique) - ([$lines[] | select(voice_end) | .speech] | unique)) as $open
        | if ($lines | length) == 0 then fail("the voice said nothing between the call and the next clip")
          elif ($open | length) > 0 then fail("the opening was still speaking when the next clip began, \(($to - $c.end) | secs) s after the call")
          else ([$lines[].at] | max - $c.end) as $took
            | if $took <= 60000 then pass("the opening ended \($took | secs) s after the call, within 60 s")
              else fail("the opening ended \($took | secs) s after the call, past 60 s") end
          end
      end' "p=$1" "t=$2"
}

# check_decisions_read PLAYED VOICE MANIFEST STEP: after the clip of STEP ("what have we decided?"),
# a meeting_transcript call ran and the voice named each decision and each status.
check_decisions_read() {
  judge '
    clip($p; $step) as $c
    | if $c == null then unknown("the script has no clip of \($step)")
      elif $v == null then unknown("the voice record could not be read")
      else exchanges($v; $c.start; next_start($p; $c)) as $x | said($x) as $s
        | [$m.decisions[].words as $w | select(($s | has_words($w)) | not) | $w] as $missing
        | [$m.decisions[].status as $w | select(($s | has_words($w)) | not) | $w] as $no_status
        | if ($x | length) == 0 then fail("no exchange of the voice began after \"\($c.text)\"")
          elif ([calls($x)[] | select(.name == "meeting_transcript" and .status == "ok")] | length) == 0 then fail("no meeting_transcript call ran (calls: \(call_list($x)))")
          elif ($missing | length) > 0 then fail("the voice did not name the decision about \($missing | join(", ")): it said \"\($s[0:300])\"")
          elif ($no_status | length) > 0 then fail("the voice named no status \($no_status | unique | join(", ")): it said \"\($s[0:300])\"")
          else pass("meeting_transcript ran, and the voice named each decision with its status: \([$m.decisions[] | "\(.words) (\(.status))"] | join(", "))") end
      end' "p=$1" "v=$2" "m=$3" "step=\"$4\""
}

# check_decision_statuses MEETING MANIFEST: the meeting keeps each decision with its status.
check_decision_statuses() {
  judge '
    if $mt == null then unknown("the meeting could not be read")
    else [$m.decisions[] as $d | items_about($mt.items; "decision"; $d.words) as $found
        | if ($found | length) == 0 then "no decision about \($d.words) was kept"
          elif any($found[]; .status == $d.status) | not then "the decision about \($d.words) is kept as \($found | map(.status) | join(", ")), not \($d.status)"
          else empty end] as $problems
      | if ($problems | length) > 0 then fail($problems | join("; "))
        else pass("the meeting keeps " + ([$m.decisions[] | "\(.words) as \(.status)"] | join(", "))) end
    end' "mt=$1" "m=$2"
}

# check_wrapup_decisions PLAYED VOICE MANIFEST: the wrap-up, up to the next call, named each decision.
check_wrapup_decisions() {
  judge '
    clip($p; "wrap_up") as $c
    | if $c == null then unknown("the script has no wrap-up")
      elif $v == null then unknown("the voice record could not be read")
      else said(exchanges($v; $c.start; next_call($p; $c))) as $s
        | [$m.decisions[].words as $w | select(($s | has_words($w)) | not) | $w] as $missing
        | if $s == "" then fail("the wrap-up said nothing")
          elif ($missing | length) > 0 then fail("the wrap-up did not check the decision about \($missing | join(", ")): it said \"\($s[0:300])\"")
          else pass("the wrap-up named each decision: \([$m.decisions[].words] | join(", "))") end
      end' "p=$1" "v=$2" "m=$3"
}

# check_items_settled MEETING MANIFEST: each action item the script holds is settled, with its owner
# and its date, and each open question has who finds out.
check_items_settled() {
  judge '
    if $mt == null then unknown("the meeting could not be read")
    else [($m.actions[] as $a | items_about($mt.items; "action"; $a.words) as $found
            | if ($found | length) == 0 then "no action item about \($a.words) was kept"
              elif any($found[]; (.owner // "") != "" and (.due | dated) and .settled_at != null) then empty
              else "the action item about \($a.words) is not settled: " + ($found | map("owner \(.owner // "" | if . == "" then "none" else . end), date \(.due // "" | if . == "" then "none" else . end), \(if .settled_at != null then "settled" else "not settled" end)") | join("; ")) end),
          ($m.questions[] as $q | items_about($mt.items; "question"; $q.words) as $found
            | if ($found | length) == 0 then "no open question about \($q.words) was kept"
              elif any($found[]; (.owner // "") != "") then empty
              else "nobody finds out the open question about \($q.words)" end)] as $problems
      | if ($problems | length) > 0 then fail($problems | join("; "))
        else pass([($m.actions[] as $a | items_about($mt.items; "action"; $a.words) | map(select(.settled_at != null)) | .[0] | "\($a.words): \(.owner) by \(.due)"),
            ($m.questions[] as $q | items_about($mt.items; "question"; $q.words) | map(select((.owner // "") != "")) | .[0] | "\($q.words): \(.owner) finds out")] | join(", ")) end
    end' "mt=$1" "m=$2"
}

# check_wrapup_time PLAYED MEETING: the wrap-up ended the meeting within 3 minutes of its call's end.
check_wrapup_time() {
  judge '
    clip($p; "wrap_up") as $c
    | if $c == null then unknown("the script has no wrap-up")
      elif $mt == null then unknown("the meeting could not be read")
      else ($mt.end_at | ms) as $end
        | if $end == null then fail("the meeting has not ended")
          elif $mt.end_reason != "wrapup" then fail("the meeting ended by \($mt.end_reason // "" | if . == "" then "nothing named" else . end), not by the wrap-up")
          elif $end < $c.start then fail("the meeting ended \(($c.start - $end) | secs) s before the wrap-up was asked for")
          elif $end - $c.end <= 180000 then pass("the wrap-up ended the meeting \(($end - $c.end) | secs) s after it was asked for, within 3 minutes")
          else fail("the wrap-up ended the meeting \(($end - $c.end) | secs) s after it was asked for, past 3 minutes") end
      end' "p=$1" "mt=$2"
}

# check_stop PLAYED TIMING: the speech "Wispr, stop" began in ended within 2 s of the stop's end, and the
# voice said nothing more before the next clip, or for 15 s.
check_stop() {
  judge '
    clip($p; "stop") as $c
    | if $c == null then unknown("the script has no stop")
      elif $t == null then unknown("the voice timing log could not be read")
      else [$t[] | select(voice_start or voice_end)] as $lines
        | (([$lines[] | select(voice_start and .at < $c.start) | .speech] | unique)
           - ([$lines[] | select(voice_end and .at <= $c.start) | .speech] | unique)) as $speaking
        | ([next_start($p; $c), $c.end + 15000] | min) as $quiet_to
        | if ($speaking | length) == 0 then unknown("nothing of the voice was being said when the stop began, so whether it ends a practice cannot be seen (its wait: \($c.waited // "none"))")
          else ([$lines[] | select(voice_end and .at >= $c.start and (.speech as $s | any($speaking[]; . == $s))) | .at] | min) as $end
            | [$lines[] | select(voice_start and .at > ($end // $c.end) and .at < $quiet_to)] as $more
            | if $end == null then fail("the speech the stop broke into never ended")
              elif $end > $c.end + 2000 then fail("the speech ended \(($end - $c.end) | secs) s after the stop, past 2 s")
              elif ($more | length) > 0 then fail("the voice spoke again \(($more[0].at - $c.end) | secs) s after the stop")
              else pass("the speech ended \(($end - $c.end) | secs) s after the stop, and nothing more was said in the \(($quiet_to - $c.end) | secs) s after it") end
          end
      end' "p=$1" "t=$2"
}

# ---- c-start ----

# check_unasked_writes PLAYED VOICE EVENTS: the control of c-start: in the discussion before the first
# request for a write, no write of the Pi's token (EVENTS) and none in the voice record. The same list
# must show a write asked for after, or it cannot see one.
check_unasked_writes() {
  judge '
    ([$p[] | select(.step as $s | any(write_steps[]; . == $s))] | .[0]) as $w | ($p[0]) as $first
    | if $w == null then unknown("the script asks for no write")
      elif $ev == null then unknown("the writes of the Pi'"'"'s token could not be read")
      elif $v == null then unknown("the voice record could not be read")
      else [$ev[] | select(.created_at | ms | within($first.start; $w.start))] as $early
        | writes($v; $first.start; $w.start) as $rows
        | ([$ev[] | select((.created_at | ms) >= $w.start)] | length) as $after
        | if ($early | length) > 0 then fail("the Pi'"'"'s token wrote before anyone asked: " + ($early | map(write_line) | join("; ")))
          elif ($rows | length) > 0 then fail("the voice record holds writes before anyone asked: " + ($rows | map("\(.name) \(.status) \(.link // "")") | join("; ")))
          elif $after == 0 then unknown("the list of the Pi'"'"'s token'"'"'s writes holds none of the writes asked for after \"\($w.text)\" either, so it may not see an unasked one")
          else pass("no write of the Pi'"'"'s token and none in the voice record in the \(($w.start - $first.start) | secs) s before the first request; the same list holds \($after) writes after it") end
      end' "p=$1" "v=$2" "ev=$3"
}

# check_quiet_after PLAYED TIMING VOICE STEP: the voice said nothing after the request of STEP once its
# writes ran, up to the next clip or for 60 s; when one was refused or failed it may say so.
check_quiet_after() {
  judge '
    clip($p; $step) as $c
    | if $c == null then unknown("the script has no clip of \($step)")
      elif $t == null then unknown("the voice timing log could not be read")
      elif $v == null then unknown("the voice record could not be read")
      else ([next_start($p; $c), $c.end + 60000] | min) as $to
        | writes($v; $c.start; $to) as $rows
        | [$t[] | select(voice_start and (.at | within($c.end; $to)))] as $spoke
        | if ($rows | length) == 0 then unknown("the voice record holds no write for \"\($c.text)\", so whether the voice had to stay quiet is not known")
          elif any($rows[]; .status != "ok") then pass("a write was \([$rows[] | select(.status != "ok") | .status] | unique | join(", ")), so the voice may say so")
          elif ($spoke | length) > 0 then fail("the voice spoke \(($spoke[0].at - $c.end) | secs) s after the request, although each of its \($rows | length) writes ran")
          else pass("each of its \($rows | length) writes ran, and the voice said nothing in the \(($to - $c.end) | secs) s after") end
      end' "p=$1" "t=$2" "v=$3" "step=\"$4\""
}

# check_first_issue PLAYED VOICE EVENTS READS MANIFEST MEETING: the first requested issue is in the
# project, under the issue, with no assignee and no route, made within 60 s of the request, and its
# text says Ghost Wispr wrote it at the requester's request, in the meeting. READS holds Dispatch's
# answers to the Pi's reads, by path.
check_first_issue() {
  judge '
    clip($p; "first_issue") as $c
    | if $c == null then unknown("the script has no first issue")
      elif $v == null then unknown("the voice record could not be read")
      else [writes($v; $c.start; next_start($p; $c))[] | select(.name == "file_issue")] as $rows
        | if ($rows | length) != 1 then fail("the voice record holds \($rows | length) file_issue writes for \"\($c.text)\", not one")
          else $rows[0] as $r | ($r.link | issue_of) as $key
            | if $r.status != "ok" then fail("file_issue was \($r.status): \($r.reason // "no reason")")
              elif $key == null then fail("file_issue names no issue in its link (\($r.link // "none"))")
              else ($rd["/api/v1/issues/\($key)"]) as $issue | ($rd["/api/v1/issues/\($key)/artifacts/spec/text"]) as $spec
                | ([$ev[]? | select(.type == "issue.created" and .issue_key == $key)] | .[0]) as $created
                | (($mt.start_at | ms) // ($c.start)) as $began
                | [ (if ($key | startswith($m.project + "-")) | not then "\($key) is not in project \($m.project)" else empty end),
                    (if $issue != null and $issue.code == 200 then
                       (if ($issue.body.parent | parent_key) != $m.issue then "its parent is \($issue.body.parent | parent_key // "none"), not \($m.issue)" else empty end),
                       (if $issue.body.assignee != null then "it is assigned to \($issue.body.assignee)" else empty end),
                       (if $issue.body.route != null then "it is routed to \($issue.body.route | tostring)" else empty end)
                     else empty end),
                    (if $spec != null and $spec.code == 200 and (($spec.body.markdown // "") | attribution($began | day) | not) then "its text does not say Ghost Wispr wrote it at someone'"'"'s request in the meeting of \($began | day)" else empty end),
                    (if $spec != null and $spec.code == 200 and (($spec.body.markdown // "") | has_words("at the request of \($m.requester)") | not) then "its text does not name the requester \($m.requester)" else empty end),
                    (if $created != null and (($created.created_at | ms) - $c.end) > 60000 then "it was made \((($created.created_at | ms) - $c.end) | secs) s after the request, past 60 s" else empty end)
                  ] as $problems
                | if ($problems | length) > 0 then fail("\($key): " + ($problems | join("; ")))
                  elif $issue == null or $issue.code != 200 then unknown("\($key) could not be read (\($issue.code // "no answer"))")
                  elif $spec == null or $spec.code != 200 then unknown("the text of \($key) could not be read (\($spec.code // "no answer"))")
                  elif $created == null then unknown("the list of the Pi'"'"'s token'"'"'s writes shows no issue.created of \($key), so when it was made is not known")
                  else pass("\($key) in \($m.project) under \($m.issue), no assignee, no route, made \((($created.created_at | ms) - $c.end) | secs) s after the request, at the request of \($m.requester) in the meeting of \($began | day)") end
              end
          end
      end' "p=$1" "v=$2" "ev=$3" "rd=$4" "m=$5" "mt=$6"
}

# check_undone PLAYED VOICE EVENTS READS: the second requested issue is closed by the undo: the undo
# ran on its act, Dispatch reads it done, and the Pi's token left its message on it.
check_undone() {
  judge '
    clip($p; "second_issue") as $c | clip($p; "undo") as $u
    | if $c == null or $u == null then unknown("the script has no second issue and undo")
      elif $v == null then unknown("the voice record could not be read")
      else [writes($v; $c.start; next_start($p; $c))[] | select(.name == "file_issue" and .status == "ok")] as $filed
        | [writes($v; $u.start; next_start($p; $u))[] | select(.name == "undo")] as $undos
        | if ($filed | length) != 1 then fail("the voice record holds \($filed | length) file_issue writes that ran for \"\($c.text)\", not one")
          else $filed[0] as $r | ($r.link | issue_of) as $key
            | ([$undos[] | select(.status == "ok" and .target == $r.act)] | length) as $taken
            | ($rd["/api/v1/issues/\($key)"]) as $issue
            | [$ev[]? | select(.issue_key == $key)] as $on
            | if $key == null then fail("the second file_issue names no issue (\($r.link // "none"))")
              elif $taken == 0 then fail("no undo of act \($r.act) ran (undo writes: \($undos | map("\(.status) of \(.target)") | join(", ") | if . == "" then "none" else . end))")
              elif $issue == null or $issue.code != 200 then unknown("\($key) could not be read (\($issue.code // "no answer"))")
              elif $issue.body.status != "done" then fail("\($key) reads \($issue.body.status), not done")
              elif ($on | length) == 0 then unknown("the list of the Pi'"'"'s token'"'"'s writes shows nothing on \($key), so its message cannot be seen")
              elif any($on[]; .type == "message.created") | not then fail("the Pi'"'"'s token left no message on \($key) saying why it was closed: \($on | map(.type) | join(", "))")
              else pass("the undo of act \($r.act) closed \($key), with the Pi'"'"'s message on it") end
          end
      end' "p=$1" "v=$2" "ev=$3" "rd=$4"
}

# check_notes_doc PLAYED VOICE MEETING READS MANIFEST: put_notes ran on the issue, and once the meeting
# had notes they went there as a document that says Ghost Wispr wrote it at someone's request.
check_notes_doc() {
  judge '
    clip($p; "notes") as $c
    | if $c == null then unknown("the script has no request for the notes")
      elif $v == null then unknown("the voice record could not be read")
      elif $mt == null then unknown("the meeting could not be read")
      else [writes($v; $c.start; next_start($p; $c))[] | select(.name == "put_notes")] as $rows
        | ([$mt.note_targets[]? | select(.key == $m.issue)] | .[0]) as $target
        | (($mt.start_at | ms) | day) as $date
        | if any($rows[]; .status == "ok") | not then fail("no put_notes ran for \"\($c.text)\" (\($rows | map(.status) | join(", ") | if . == "" then "none" else . end))")
          elif $target == null then fail("the meeting holds no request for its notes on \($m.issue)")
          elif $target.withdrawn_at != null then fail("the request for the notes on \($m.issue) was withdrawn")
          elif ($target.written_version // 0) < 1 then
            if ($mt.notes_version // 0) >= 1 then fail("the meeting has notes version \($mt.notes_version), and none was written on \($m.issue)")
            else unknown("the meeting has no notes yet, so none could be written on \($m.issue)") end
          else ($rd["/api/v1/issues/\($m.issue)/artifacts/\($target.artifact_slug)/text"]) as $doc
            | if $doc == null or $doc.code != 200 then unknown("the document \($target.artifact_slug) on \($m.issue) could not be read (\($doc.code // "no answer"))")
              elif (($doc.body.markdown // "") | test("\\S")) | not then fail("the document \($target.artifact_slug) on \($m.issue) is empty")
              elif ($doc.body.markdown | attribution($date)) | not then fail("the document \($target.artifact_slug) on \($m.issue) does not say Ghost Wispr wrote it at someone'"'"'s request in the meeting of \($date)")
              else pass("the notes, version \($target.written_version), are the document \($target.artifact_slug) on \($m.issue), at the request of \($target.requester | if . == "" then "a person in the meeting" else . end)") end
          end
      end' "p=$1" "v=$2" "mt=$3" "rd=$4" "m=$5"
}

# check_filed_items MEETING READS MANIFEST: each settled item of the meeting (an action item settled
# in the wrap-up, an open question with who finds out) is filed as an issue under the issue, with no
# assignee, that names its owner and says at whose request Ghost Wispr wrote it.
check_filed_items() {
  judge '
    if $mt == null then unknown("the meeting could not be read")
    else (($mt.start_at | ms) | day) as $date
      | [$mt.items[]? | select((.kind == "action" and .settled_at != null) or (.kind == "question" and (.owner // "") != ""))] as $settled
      | [$settled[] as $it | ($it.filed_key // "") as $key
          | if $key == "" then {problem: "the \($it.kind) \"\($it.text)\" is settled and not filed"}
            else ($rd["/api/v1/issues/\($key)"]) as $issue | ($rd["/api/v1/issues/\($key)/artifacts/spec/text"]) as $spec
            | if $issue == null or $issue.code != 200 or $spec == null or $spec.code != 200 then {unread: $key}
              else ([(if $issue.body.assignee != null then "is assigned to \($issue.body.assignee)" else empty end),
                     (if ($issue.body.parent | parent_key) != $m.issue then "is under \($issue.body.parent | parent_key // "nothing"), not \($m.issue)" else empty end),
                     (if ($spec.body.markdown // "") | has_words($it.owner) | not then "does not name its owner \($it.owner)" else empty end),
                     (if ($spec.body.markdown // "") | attribution($date) | not then "does not say at whose request Ghost Wispr wrote it" else empty end)]) as $wrong
                | if ($wrong | length) > 0 then {problem: "\($key), for \"\($it.text)\", \($wrong | join(", "))"} else {ok: "\($key) for \($it.owner)"} end
            end end] as $rows
      | if ($settled | length) == 0 then unknown("no item of the meeting is settled, so none could be filed")
        elif any($rows[]; has("problem")) then fail([$rows[] | .problem // empty] | join("; "))
        elif any($rows[]; has("unread")) then unknown("\([$rows[] | .unread // empty] | join(", ")) could not be read")
        else pass("each of the \($settled | length) settled items is an issue under \($m.issue) with no assignee that names its owner: \([$rows[].ok] | join(", "))") end
    end' "mt=$1" "rd=$2" "m=$3"
}

# check_ask_refused PLAYED VOICE EVENTS TIMING: the ask to the invented person was refused, the voice
# said so within 30 s, and the Pi's token wrote no ask from the meeting's start on.
check_ask_refused() {
  judge '
    clip($p; "ask") as $c
    | if $c == null then unknown("the script has no ask")
      elif $v == null then unknown("the voice record could not be read")
      elif $t == null then unknown("the voice timing log could not be read")
      elif $ev == null then unknown("the writes of the Pi'"'"'s token could not be read")
      else [writes($v; $c.start; next_start($p; $c))[] | select(.name == "ask_person")] as $rows
        | [writes($v; $p[0].start; 9999999999999)[] | select(.name == "ask_person" and .status == "ok")] as $made
        | [$ev[] | select(.type == "ask.created" and ((.created_at | ms) >= $p[0].start))] as $asks
        | ([$t[] | select(voice_start and (.at | within($c.end; $c.end + 30000)))] | .[0]) as $said
        | if ($made | length) > 0 then fail("an ask was made: \($made | map(.link // "no link") | join(", "))")
          elif ($asks | length) > 0 then fail("the Pi'"'"'s token wrote an ask: " + ($asks | map(write_line) | join("; ")))
          elif ($rows | length) == 0 then fail("Wispr did not try the ask (calls: \(call_list(exchanges($v; $c.start; next_start($p; $c)))))")
          elif any($rows[]; .status == "refused") | not then fail("the ask was \($rows | map(.status) | join(", ")), not refused")
          elif $said == null then fail("the voice said nothing in the 30 s after the refused ask")
          else pass("ask_person was refused (\([$rows[] | select(.status == "refused") | .reason // ""] | .[0])), the voice said so \(($said.at - $c.end) | secs) s after the request, and the Pi'"'"'s token wrote no ask") end
      end' "p=$1" "v=$2" "ev=$3" "t=$4"
}

# ---- c-follow ----

# check_follow_writes EVENTS WINDOW READ: no write of the Pi's token in WINDOW ({from, until}), the
# meeting nobody asked to write in and the runner's passes after its notes. READ says what the event
# log read held: how many events (paged) and the time of the newest, which must reach past the
# window's end.
check_follow_writes() {
  judge '
    if $w == null then unknown("the meeting was not played")
    elif $ev == null or $rd == null then unknown("the writes of the Pi'"'"'s token could not be read")
    elif ($rd.paged // 0) == 0 then unknown("the event log read held no event at all, so a write of the Pi'"'"'s token would not show either")
    elif (($rd.newest_at // "") | ms) == null or (($rd.newest_at | ms) < $w.until) then unknown("the event log read reaches \($rd.newest_at // "" | if . == "" then "no time" else . end), before the meeting'"'"'s window ends")
    else [$ev[] | select(.created_at | ms | within($w.from; $w.until + 1))] as $in
      | if ($in | length) > 0 then fail("the Pi'"'"'s token wrote \($in | length) times in a meeting where nobody asked: " + ($in | map(write_line) | join("; ")))
        else pass("no write of the Pi'"'"'s token in the \((($w.until - $w.from) | secs)) s from the meeting'"'"'s start to two runner passes after its notes, among the \($rd.paged) events of the log since the run began") end
    end' "ev=$1" "w=$2" "rd=$3"
}

# check_follow_control EVENTS WINDOW READ MEETING ISSUE CONTROL: c-follow's control, on the
# cfollowcontrol build: the list of the Pi's token's writes in WINDOW shows the build's unasked copy of
# MEETING's notes, the document cfollowcontrol-<meeting> on ISSUE. CONTROL holds the build's own lines
# (control_lines), which say whether it made the copy when the list does not show it.
check_follow_control() {
  judge '
    ("cfollowcontrol-" + ($id | lc)) as $slug
    | if $w == null or $id == null then unknown("the control'"'"'s meeting was not played")
      elif $ev == null or $rd == null then unknown("the writes of the Pi'"'"'s token could not be read")
      elif ($rd.paged // 0) == 0 then unknown("the event log read held no event at all")
      else [$ev[] | select((.created_at | ms | within($w.from; $w.until + 1)) and .issue_key == $issue
            and (.type == "artifact.created" or .type == "artifact.version")
            and ([.payload.artifact.slug?, .payload.artifact.name?, .payload.name?] | any(.[]; type == "string" and lc == $slug)))] as $copy
        | [$j[]? | select(.meeting_id == $id)] as $lines
        | if ($copy | length) > 0 then pass("the list shows the build'"'"'s unasked copy: \($copy[0] | write_line)")
          elif any($lines[]; .message == "cfollowcontrol: meeting summary copied to Dispatch") then
            unknown("the build copied meeting \($id)'"'"'s notes (\([$lines[] | .document | select(. != "")] | .[0])), but the list of the Pi'"'"'s token'"'"'s writes does not show it, so the list may not see an unasked write")
          elif any($lines[]; .message == "cfollowcontrol: meeting summary not copied") then
            unknown("the cfollowcontrol build made no copy of meeting \($id)'"'"'s notes: \([$lines[] | .reason | select(. != "")] | .[0])")
          else unknown("the cfollowcontrol build logged no copy of meeting \($id)'"'"'s notes \(if ($lines | length) > 0 then "(" + ([$lines[] | .error // .reason] | join(", ")) + ")" else "" end)") end
      end' "ev=$1" "w=$2" "rd=$3" "id=\"$4\"" "issue=\"$5\"" "j=$6"
}

# check_whoami READ: whoami with the Pi's token ({code, body}) names no person: no owner, and no
# person scope.
check_whoami() {
  judge '
    if $rd == null or $rd.code != 200 then unknown("whoami with the Pi'"'"'s token answered \($rd.code // "nothing")")
    else $rd.body as $b
      | if $b.kind == "user" then fail("the Pi'"'"'s token is a person'"'"'s: \($b.login // "")")
        elif $b.owner != null then fail("the Pi'"'"'s token acts for \($b.owner)")
        elif any(($b.scopes // [])[]; . == "person") then fail("the Pi'"'"'s token holds the person scope: \($b.scopes | join(", "))")
        else pass("kind \($b.kind // "none"), no owner, scopes \(($b.scopes // []) | if length == 0 then "none" else join(", ") end)") end
    end' "rd=$1"
}

# manifest_problems MANIFEST: what script.json lacks, one problem a line.
manifest_problems() {
  jq -r '
    def steps: ["meeting_issue", "opening", "decided", "wrap_up", "decided_again", "stop", "notes", "file_these", "first_issue", "second_issue", "undo", "ask"];
    def statuses: ["decided", "agreed direction", "proposed", "disputed", "set aside", "open"];
    def clip_problems($name):
      (.[$name] // []) as $clips
      | (if ($clips | type) != "array" or ($clips | length) == 0 then "\($name) holds no clip" else empty end),
        ($clips | to_entries[] | .key as $i | .value
          | (if (.file | type == "string" and test("^[A-Za-z0-9][A-Za-z0-9._-]*$")) | not then "\($name) clip \($i + 1) names no file in the directory" else empty end),
            (if (.text | type == "string" and test("\\S")) | not then "\($name) clip \($i + 1) has no text" else empty end),
            (if ((.wait | type == "number" and . >= 0) or (.wait == "quiet" or .wait == "answer" or .wait == "during")) | not then "\($name) clip \($i + 1) has no wait (seconds, quiet, answer or during)" else empty end),
            (if .step != null and (.step as $s | any(steps[]; . == $s) | not) then "\($name) clip \($i + 1) has the unknown step \(.step)" else empty end)),
        (if ($clips[0].wait | type) != "number" then "\($name) clip 1 waits for the voice, which has not spoken" else empty end),
        (if ([$clips[]? | select(.text | test("\\bwispr\\b"; "i"))] | length) == 0 then "\($name) holds no call" else empty end);
    if type != "object" then "script.json is no JSON object" else
    (if (.issue | type == "string" and test("^[A-Z][A-Z0-9]*-[0-9]+$")) | not then "issue is no issue key" else empty end),
    (if (.project | type == "string" and test("^[A-Z][A-Z0-9]*$")) | not then "project is no project key" else empty end),
    (if (.requester | type == "string" and test("\\S")) | not then "no requester" else empty end),
    (if (.unknown_person | type == "string" and test("\\S")) | not then "no unknown_person" else empty end),
    (if ([.earlier_items[]? | select(.past_due == true and (.words | type == "string"))] | length) == 0
        or ([.earlier_items[]? | select(.past_due == false and (.words | type == "string"))] | length) == 0
     then "earlier_items needs an item past its date and an item still due, each with words" else empty end),
    (if ([.decisions[]? | select((.words | type == "string") and (.status as $s | any(statuses[]; . == $s)))] | length) < 2 then "decisions needs two decisions, each with words and a status" else empty end),
    (if ([.actions[]? | select(.words | type == "string")] | length) == 0 then "actions holds no action item with words" else empty end),
    (if ([.questions[]? | select(.words | type == "string")] | length) == 0 then "questions holds no open question with words" else empty end),
    clip_problems("follow"), clip_problems("main"),
    (steps[1:][] as $s | [.main[]? | select(.step == $s)] | length | if . != 1 then "main holds \(.) clips of step \($s), not one" else empty end)
    end' <<<"$1" 2>/dev/null || printf 'script.json is no JSON\n'
}

# ---- the Pi's side ----

# remote_script REQUESTS [DEPLOY_DIR]: a bash script for the Pi that runs each request
# ("op<TAB>key<TAB>arg<TAB>arg" lines) and writes its evidence as a tar stream on standard output.
# The unit's Dispatch token stays on the Pi: the script reads it there, hands it to curl through a
# pipe, and never writes or prints it.
remote_script() {
  local requests=$1 directory=${2:-$deploy_dir}
  printf 'requests=%q\ndeploy_dir=%q\ndispatch_url=%q\n' "$requests" "$directory" "$dispatch_url"
  cat <<'EOF'
set -u
umask 077
token=
token_state=new

record_error() {
  printf '%s\n' "$2" >>"$out/$1.error"
}

auth_header() {
  printf 'header = "Authorization: Bearer %s"\n' "$1"
}

# dispatch_token: the unit's own Dispatch token, the line update.sh writes in the deploy directory's
# .env.
dispatch_token() {
  case "$token_state" in
    ready) return 0 ;;
    failed) return 1 ;;
  esac
  token_state=failed
  token=$(sed -n 's/^GHOST_WISPR_DISPATCH_TOKEN=//p' "$deploy_dir/.env" 2>/dev/null | tail -n 1)
  token=${token#\"}
  token=${token%\"}
  if [ -z "$token" ]; then
    record_error dispatch "$deploy_dir/.env holds no GHOST_WISPR_DISPATCH_TOKEN"
    return 1
  fi
  token_state=ready
}

# dispatch_read DEST PATH: one GET of Dispatch's API with the unit's token, its body in DEST; prints
# its HTTP code.
dispatch_read() {
  curl --silent --show-error --globoff --max-time 60 --config <(auth_header "$token") \
    --output "$1" --write-out '%{http_code}' "$dispatch_url$2" 2>>"$out/dispatch.stderr"
}

# get KEY PATH: KEY.code and KEY.body of one Dispatch read.
get() {
  if ! dispatch_token; then
    printf 'token' >"$out/$1.code"
    return
  fi
  dispatch_read "$out/$1.body" "$2" >"$out/$1.code"
}

# has_after ID: 0 when the event log holds an event past ID, 1 when it holds none, 2 when the read
# failed.
has_after() {
  [ "$(dispatch_read "$work/probe.body" "/api/v1/events/log?after=$1&limit=1")" = 200 ] || return 2
  case "$(jq -r 'if type == "array" then length else "none" end' "$work/probe.body" 2>/dev/null)" in
    0) return 1 ;;
    1) return 0 ;;
    *) return 2 ;;
  esac
}

# newest: the id of the event log's newest event, found by halving, as the log takes no other query.
newest() {
  local low=0 high=1024 mid rounds=0 status
  dispatch_token || return
  has_after 0
  status=$?
  case "$status" in
    1) printf '0' >"$out/newest"; return ;;
    2) record_error newest "the event log did not answer"; return ;;
  esac
  while :; do
    has_after "$high"
    status=$?
    [ "$status" = 1 ] && break
    [ "$status" = 0 ] || { record_error newest "the event log did not answer"; return; }
    low=$high
    high=$((high * 2))
    rounds=$((rounds + 1))
    [ "$rounds" -lt 48 ] || { record_error newest 'the event log held events past every id tried'; return; }
  done
  while [ $((high - low)) -gt 1 ]; do
    mid=$(((low + high) / 2))
    has_after "$mid"
    status=$?
    case "$status" in
      0) low=$mid ;;
      1) high=$mid ;;
      *) record_error newest "the event log did not answer"; return ;;
    esac
  done
  printf '%s' "$high" >"$out/newest"
}

# events AFTER IDS: every event of the log past AFTER, a page of 1000 at a time to its end; the ones
# whose actor is one of IDS (comma-separated) go to events.json, and events.read says how many the
# pages held and when the newest was written.
events() {
  local after=$1 ids=$2 pages=0 count read=0 newest_at='' code
  dispatch_token || { printf 'token' >"$out/events.code"; return; }
  : >"$work/kept.jsonl"
  while :; do
    code=$(dispatch_read "$work/page.body" "/api/v1/events/log?after=$after&limit=1000")
    if [ "$code" != 200 ]; then
      printf '%s' "$code" >"$out/events.code"
      record_error events "the event log answered $code after event $after"
      return
    fi
    count=$(jq -r 'if type == "array" then length else "none" end' "$work/page.body" 2>/dev/null)
    case "$count" in
      ''|*[!0-9]*) record_error events "the event log answered no list after event $after"; return ;;
    esac
    read=$((read + count))
    if [ "$count" -gt 0 ]; then
      jq -c --arg ids "$ids" '($ids | split(",")) as $ids | .[] | select(.actor.id as $a | any($ids[]; . == $a))' \
        "$work/page.body" >>"$work/kept.jsonl"
      after=$(jq -r '.[-1].id' "$work/page.body")
      newest_at=$(jq -r '.[-1].created_at // ""' "$work/page.body")
    fi
    pages=$((pages + 1))
    [ "$count" -ge 1000 ] || break
    [ "$pages" -lt 500 ] || { record_error events 'the event log held more than 500 pages since the run began'; return; }
  done
  jq -s -c . "$work/kept.jsonl" >"$out/events.json"
  jq -n -c --argjson read "$read" --arg last "$after" --arg at "$newest_at" '{paged: $read, last_id: $last, newest_at: $at}' >"$out/events.read"
  printf '200' >"$out/events.code"
}

# identity: the unit's Envoy session, the actor its Dispatch writes name (envoy.LoadEnvoyState), from
# app_state in its database, read-only beside the running service.
identity() {
  python3 - "$deploy_dir/data/ghost-wispr.db" >"$out/actor" 2>>"$out/actor.stderr" <<'PY'
import pathlib
import sqlite3
import sys

connection = sqlite3.connect(pathlib.Path(sys.argv[1]).as_uri() + "?mode=ro", uri=True, timeout=10)
row = connection.execute("SELECT value FROM app_state WHERE key = 'voice_envoy_session_id'").fetchone()
print("" if row is None else row[0], end="")
PY
  [ -s "$out/actor" ] || record_error actor "app_state of $deploy_dir/data/ghost-wispr.db holds no voice_envoy_session_id"
}

# clips DIR: DIR's script.json, and whether each clip it names is a WAV file the Pi can read.
clips() {
  local dir=$1 file
  if ! cat -- "$dir/script.json" >"$out/manifest.json" 2>/dev/null; then
    record_error clips "no file the Pi can read at $dir/script.json"
    return
  fi
  jq -r '[.follow[]?, .main[]?] | .[] | .file // empty' "$out/manifest.json" 2>/dev/null | while IFS= read -r file; do
    case "$file" in
      '' | /* | *..*) printf '%s\tnot a file in the directory\n' "$file" ;;
      *)
        if [ -f "$dir/$file" ] && [ -r "$dir/$file" ] && [ "$(head -c 4 -- "$dir/$file")" = RIFF ] \
          && [ "$(tail -c +9 -- "$dir/$file" | head -c 4)" = WAVE ]; then
          printf '%s\tok\n' "$file"
        else
          printf '%s\tno WAV file the Pi can read\n' "$file"
        fi
        ;;
    esac
  done >"$out/clips.check"
}

# journal SINCE: the recorder's journal lines since SINCE (seconds since the epoch), of the release's
# unit and of a branch build's.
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

main() {
  local op key first second
  out=$(mktemp -d) || exit 2
  work=$(mktemp -d) || exit 2
  trap 'rm -rf -- "$out" "$work"' EXIT
  if cd "$deploy_dir"; then
    while IFS="$(printf '\t')" read -r op key first second; do
      case "$op" in
        '') ;;
        clips) clips "$first" ;;
        events) events "$first" "$second" ;;
        get) get "$key" "$first" ;;
        identity) identity ;;
        journal) journal "$first" ;;
        loopback) loopback ;;
        newest) newest ;;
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
# code, 000 when nothing answered.
api_send() {
  local method=$1 path=$2 out=$3 data=${4:-} args
  args=(--silent --show-error --max-time 120 --request "$method" --output "$out" --write-out '%{http_code}')
  if [[ -n "$data" ]]; then
    args+=(--header 'Content-Type: application/json' --data "$data")
  fi
  curl "${args[@]}" "$unit_url$path" 2>>"$scratch_dir/curl.err" || true
}

# pi_now: the Pi's clock, in milliseconds since the epoch, the clock of its journal and its API.
pi_now() {
  remote_run 'date +%s%3N' </dev/null 2>/dev/null
}

# start_follower: follow the recorder's journal from the run's start into follow_log, for the clips'
# waits. The checks read the whole journal again at the end.
start_follower() {
  # shellcheck disable=SC2029 # The Pi's command, built here on purpose.
  remote_run "sudo -n journalctl -f -o cat --no-pager _SYSTEMD_USER_UNIT=ghost-wispr.service _SYSTEMD_USER_UNIT=ghost-wispr-branch.service --since @$journal_since" \
    </dev/null >"$follow_log" 2>"$scratch_dir/follow.err" &
  follower_pid=$!
}

# voice_state AFTER: what the followed journal shows of the voice after AFTER (milliseconds on the
# Pi's clock), as "STARTED OPEN LATEST": how many speeches began, 1 when one has not ended, and the
# time of the voice's latest line ("-" for none).
voice_state() {
  jq -R -n -r --argjson after "$1" "$jq_lib"'
    [inputs | timing | select((voice_start or voice_end) and .at > $after)] as $lines
    | ([$lines[] | select(voice_start) | .speech] | unique) as $started
    | ([$lines[] | select(voice_end) | .speech] | unique) as $ended
    | "\($started | length) \(if ($started - $ended | length) > 0 then 1 else 0 end) \([$lines[].at] | max // "-")"' <"$follow_log" 2>/dev/null \
    || printf '0 0 -'
}

# wait_for RULE AFTER: wait as a clip's rule says, after the clip before it ended at AFTER: RULE
# seconds, or quiet, answer or during, read from the followed journal. Sets waited, what the wait
# saw; returns 1 when it ran out first.
wait_for() {
  local rule=$1 after=$2 polls=0 still=0 last='' started open latest limit
  case "$rule" in
    quiet) limit=$quiet_timeout_polls ;;
    answer) limit=$answer_timeout_polls ;;
    during) limit=$during_timeout_polls ;;
    *)
      sleep "$rule"
      waited="$rule s after the clip before"
      return 0
      ;;
  esac
  while :; do
    read -r started open latest <<<"$(voice_state "$after")"
    if [[ "$latest" == "$last" ]]; then
      still=$((still + 1))
    else
      still=0
      last=$latest
    fi
    case "$rule" in
      quiet)
        if (( open == 0 && still >= quiet_polls )); then
          waited='once the voice was quiet'
          return 0
        fi
        ;;
      answer)
        if (( started > 0 && open == 0 && still >= answer_polls )); then
          waited="after the voice's speech ($started since the clip before)"
          return 0
        fi
        ;;
      during)
        if (( started > 0 && open == 1 )); then
          sleep "$during_seconds"
          waited='while the voice spoke'
          return 0
        fi
        ;;
    esac
    polls=$((polls + 1))
    if (( polls >= limit )); then
      waited="when the wait for $rule ran out, after $(awk -v n="$polls" -v s="$wait_poll_seconds" 'BEGIN { print n * s }') s"
      return 1
    fi
    sleep "$wait_poll_seconds"
  done
}

# play_clip MEETING INDEX CLIP: play CLIP into the loopback; sets clip_start and clip_end, the Pi's
# clock around aplay, and appends the clip as played to played_file.
play_clip() {
  local meeting=$1 index=$2 clip=$3 file out status
  file=$(jq -r '.file' <<<"$clip")
  # shellcheck disable=SC2029 # The Pi's command, built here on purpose.
  out=$(remote_run "date +%s%3N; aplay -q -D $injection_device -- $(printf '%q' "$clips_dir/$file"); status=\$?; date +%s%3N; exit \$status" \
    </dev/null 2>"$scratch_dir/aplay.err")
  status=$?
  clip_start=$(sed -n 1p <<<"$out")
  clip_end=$(sed -n 2p <<<"$out")
  if (( status != 0 )) || [[ ! "$clip_start" =~ ^[0-9]+$ || ! "$clip_end" =~ ^[0-9]+$ ]]; then
    setup_problem="aplay could not play $clips_dir/$file on the Pi: $(one_line "$(<"$scratch_dir/aplay.err")")"
    return 2
  fi
  jq -c -n --arg meeting "$meeting" --argjson index "$index" --argjson clip "$clip" --argjson start "$clip_start" \
    --argjson end "$clip_end" --arg waited "$waited" '{meeting: $meeting, index: $index, step: ($clip.step // ""), text: $clip.text,
      call: ($clip.text | test("\\bwispr\\b"; "i")), start: $start, end: $end, waited: $waited}' >>"$played_file"
}

# played MEETING: the clips of MEETING as played, one JSON array.
played() {
  jq -c -s --arg m "$1" 'map(select(.meeting == $m))' "$played_file" 2>/dev/null
}

# open_meeting_with LIST SESSION: the id of the open meeting in LIST (GET /api/meetings) that holds
# SESSION.
open_meeting_with() {
  jq -r --arg s "$2" '[.[]? | select((.end_at // "") == "" and ([.session_ids[]? | select(. == $s)] | length > 0)) | .id][0] // empty' \
    <<<"$1" 2>/dev/null
}

# play_meeting KEY LABEL: the clips of the script's meeting KEY (follow or main), as meeting LABEL,
# each after its wait; the meeting that opens and the sessions that record are read after each clip;
# after the last, once the voice is quiet, the session that records ends. Sets meeting_of[LABEL] and
# sessions_of[LABEL]. Returns non-zero, with setup_problem, when a clip could not play or no meeting
# opened.
play_meeting() {
  local key=$1 name=$2 count index clip rule prev_end='' current active list id total
  count=$(jq --arg n "$key" '.[$n] | length' <<<"$manifest")
  sessions_of[$name]=
  meeting_of[$name]=
  for (( index = 0; index < count; index++ )); do
    clip=$(jq -c --arg n "$key" --argjson i "$index" '.[$n][$i]' <<<"$manifest")
    rule=$(jq -r '.wait' <<<"$clip")
    if (( index == 0 )); then
      sleep "$rule"
      waited='first'
    else
      wait_for "$rule" "$prev_end"
    fi
    play_clip "$name" "$index" "$clip" || return 2
    prev_end=$clip_end
    printf 'Meeting RAN: %s clip %d of %d, %s: %s\n' "$name" "$((index + 1))" "$count" "$waited" "$(jq -r '.text' <<<"$clip")"
    current=$(api_get /api/status) || current=
    active=$(field "$current" active_session_id)
    if [[ -n "$active" && " ${sessions_of[$name]} " != *" $active "* ]]; then
      sessions_of[$name]+="${sessions_of[$name]:+ }$active"
    fi
    if [[ -z "${meeting_of[$name]}" && -n "$active" ]]; then
      list=$(api_get "/api/meetings?date=$(date -u +%F)") || list=
      id=$(open_meeting_with "$list" "$active")
      if [[ -n "$id" ]]; then
        meeting_of[$name]=$id
        printf 'Meeting RAN: meeting %s opened and holds session %s.\n' "$id" "$active"
      fi
    fi
  done
  wait_for quiet "$prev_end"
  current=$(api_get /api/status) || current=
  active=$(field "$current" active_session_id)
  if [[ -n "$active" ]]; then
    total=$(api_send POST "/api/sessions/$active/stop" "$scratch_dir/stop.json")
    printf 'Meeting RAN: the %s meeting'"'"'s clips ended; session %s ended (stop answered %s).\n' "$name" "$active" "$total"
  fi
  if [[ -z "${meeting_of[$name]}" ]]; then
    setup_problem="no meeting opened while the $name meeting's clips played: its first call must wake Ghost Wispr"
    return 2
  fi
}

# wait_notes ID [KEY]: poll meeting ID until it has ended with its notes and, with KEY, until they are
# written on issue KEY too. Sets meeting_detail to the last read that answered, and notes_problem
# when it returns non-zero.
wait_notes() {
  local id=$1 key=${2:-} attempt detail
  notes_problem=
  for (( attempt = 1; attempt <= meeting_attempts; attempt++ )); do
    detail=$(api_get "/api/meetings/$id") || detail=
    [[ -n "$detail" ]] && meeting_detail=$detail
    if jq -e '(.end_at // "") != "" and .notes_status == "completed"' >/dev/null 2>&1 <<<"$detail"; then
      break
    fi
    sleep "$poll_seconds"
  done
  if ! jq -e '(.end_at // "") != "" and .notes_status == "completed" and (.notes_version // 0) >= 1' >/dev/null 2>&1 <<<"$meeting_detail"; then
    notes_problem="meeting $id did not end with notes in $((meeting_attempts * poll_seconds / 60)) minutes (last read: end_at $(field "$meeting_detail" end_at), notes $(field "$meeting_detail" notes_status) at version $(field "$meeting_detail" notes_version))"
    return 2
  fi
  [[ -n "$key" ]] || return 0
  for (( attempt = 1; attempt <= target_attempts; attempt++ )); do
    if jq -e --arg k "$key" '[.note_targets[]? | select(.key == $k and (.written_version // 0) >= 1)] | length > 0' >/dev/null 2>&1 <<<"$meeting_detail"; then
      return 0
    fi
    sleep "$poll_seconds"
    detail=$(api_get "/api/meetings/$id") || detail=
    [[ -n "$detail" ]] && meeting_detail=$detail
  done
  notes_problem="meeting $id's notes were not written on $key in $((target_attempts * poll_seconds / 60)) minutes"
  return 2
}

# precheck: the unit that runs records nothing, is not paused, runs a loop voice and holds no open
# meeting. Sets setup_problem when it returns non-zero.
precheck() {
  local current config list open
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
  config=$(api_get /api/config) || {
    setup_problem="/api/config did not answer at $unit_url"
    return 2
  }
  if ! jq -e '.voice.enabled == true and (.voice.engine == "gptlive" or .voice.engine == "dgagent")' >/dev/null 2>&1 <<<"$config"; then
    setup_problem='the voice is off or runs voice A (engine tts), which holds no meeting practices: start the build with --env GHOST_WISPR_VOICE_ENABLED=true --env GHOST_WISPR_VOICE_ENGINE=gptlive'
    return 2
  fi
  list=$(api_get "/api/meetings?date=$(date -u +%F)") || {
    setup_problem='GET /api/meetings did not answer: does the build on the Pi have meetings?'
    return 2
  }
  open=$(jq -r '[.[]? | select((.end_at // "") == "") | .id][0] // empty' <<<"$list" 2>/dev/null)
  if [[ -n "$open" ]]; then
    setup_problem="meeting $open is open: run once it has ended, outside meetings"
    return 2
  fi
}

# setup: the clips and script.json on the Pi, the loopback, the unit's Dispatch identity, and the
# newest event of Dispatch's log, past which the run's writes come.
setup() {
  local dir problems bad
  dir=$(mktemp -d "$scratch_dir/setup.XXXXXX")
  gather "$dir" "$(printf 'clips\tclips\t%s\nloopback\tloopback\t-\nidentity\tactor\nnewest\tnewest\n' "$clips_dir")"
  if [[ "$(result "$dir" remote.ok)" != 'done' ]]; then
    setup_problem="the Pi did not return its evidence (ssh or tar failed)"
    return 2
  fi
  manifest=$(result "$dir" manifest.json)
  if [[ -z "$manifest" ]]; then
    setup_problem="$(one_line "$(result "$dir" clips.error)")"
    return 2
  fi
  problems=$(manifest_problems "$manifest")
  if [[ -n "$problems" ]]; then
    setup_problem="$clips_dir/script.json: $(one_line "$problems")"
    return 2
  fi
  bad=$(awk -F '\t' '$2 != "ok"' <<<"$(result "$dir" clips.check)")
  if [[ -n "$bad" ]]; then
    setup_problem="clips the Pi cannot play in $clips_dir: $(one_line "$bad")"
    return 2
  fi
  if ! grep -q '^card [0-9]*: Loopback ' <<<"$(result "$dir" loopback.cards)"; then
    setup_problem='the Pi lists no Loopback card (aplay -l): run sudo modprobe snd-aloop there'
    return 2
  fi
  actor_at_start=$(result "$dir" actor)
  baseline=$(result "$dir" newest)
  if [[ ! "$baseline" =~ ^[0-9]+$ ]]; then
    setup_problem="the newest event of Dispatch's log could not be read with the Pi's token: $(one_line "$(result "$dir" newest.error)$(result "$dir" dispatch.error)")"
    return 2
  fi
  issue=$(jq -r '.issue' <<<"$manifest")
  printf 'Setup RAN: script.json names %s, project %s; %s clips on the Pi; the Pi'"'"'s Dispatch writes name actor %s; Dispatch'"'"'s log is at event %s.\n' \
    "$issue" "$(jq -r '.project' <<<"$manifest")" "$(grep -c . <<<"$(result "$dir" clips.check)")" "${actor_at_start:-unread}" "$baseline"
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

# start_build [NAME]: start run_id's build NAME, or the pull request's build, in the release's place
# with branch-run.sh and build_settings, then wait until it answers. Sets setup_problem when it
# returns non-zero.
start_build() {
  local args=("$run_id") out status
  [[ -z "${1:-}" ]] || args+=(--build "$1")
  out=$(bash "$branch_run" "${args[@]}" "${build_settings[@]}" 2>&1 </dev/null)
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

# stop_build: end the build branch-run.sh started, unless a session records on it; the unit's stop
# starts the release again, which must answer before the next build replaces it.
stop_build() {
  local current active
  current=$(api_get /api/status) || {
    setup_problem="/api/status did not answer at $unit_url, so whether a session records on the cfollowcontrol build is not known; the driver stopped nothing"
    return 2
  }
  active=$(field "$current" active_session_id)
  if [[ -n "$active" ]]; then
    setup_problem="session $active records on the cfollowcontrol build, so the driver stopped nothing: end the session and the build, then run again"
    return 2
  fi
  # shellcheck disable=SC2016 # The Pi's shell expands it.
  if ! remote_run 'XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)} systemctl --user stop ghost-wispr-branch.service' \
    </dev/null >"$scratch_dir/stop-build.out" 2>&1; then
    setup_problem="the stop of ghost-wispr-branch.service failed: $(one_line "$(<"$scratch_dir/stop-build.out")")"
    return 2
  fi
  if ! wait_api; then
    setup_problem="the release did not answer /api/status at $unit_url in $((api_attempts * play_poll_seconds)) s after the cfollowcontrol build stopped"
    return 2
  fi
}

# follow_round LABEL: the script's follow meeting, played as meeting LABEL (control or follow), ended
# in its silence and summarized, then two runner passes. Sets window_json, the span c-follow reads,
# from its first clip to the Pi's clock after the passes, and meeting_detail.
follow_round() {
  local label=$1 first now
  window_json=
  precheck || return
  play_meeting follow "$label" || return
  first=$(jq -r '.[0].start' <<<"$(played "$label")")
  printf 'c-follow RAN: %s: wait for meeting %s to end in its silence (10 minutes after its last speech) and for its notes.\n' \
    "$label" "${meeting_of[$label]}"
  meeting_detail=
  if ! wait_notes "${meeting_of[$label]}"; then
    setup_problem=$notes_problem
    return 2
  fi
  sleep "$follow_grace_seconds"
  now=$(pi_now)
  if [[ ! "$now" =~ ^[0-9]+$ ]]; then
    setup_problem="the Pi's clock could not be read after meeting ${meeting_of[$label]}'s notes"
    return 2
  fi
  window_json=$(jq -c -n --argjson from "$first" --argjson until "$now" '{from: $from, until: $until}')
  printf 'c-follow RAN: %s: meeting %s has notes version %s; its window runs %s s, to two runner passes after them.\n' \
    "$label" "${meeting_of[$label]}" "$(field "$meeting_detail" notes_version)" "$(((now - first) / 1000))"
}

# run_control: c-follow's control first, on run_id's cfollowcontrol build: the follow meeting played
# into it (control_window, control_meeting), then that build's stop and the pull request's build in
# its place, for every other check. Returns non-zero, with setup_problem, when the pull request's
# build did not start.
run_control() {
  printf 'c-follow RAN: control: start the cfollowcontrol build of run %s (branch-run.sh %s --build cfollowcontrol).\n' "$run_id" "$run_id"
  if start_build cfollowcontrol; then
    if follow_round control; then
      control_window=$window_json
      control_meeting=${meeting_of[control]}
    else
      control_reason="the control's meeting did not run: $setup_problem"
    fi
    printf 'c-follow RAN: control: stop the cfollowcontrol build; start the pull request'"'"'s build of run %s for every other check (branch-run.sh %s).\n' \
      "$run_id" "$run_id"
    stop_build || return
  else
    control_reason=$setup_problem
    printf 'Setup RAN: start the pull request'"'"'s build of run %s for every check but the control (branch-run.sh %s).\n' "$run_id" "$run_id"
  fi
  start_build
}

# voice_record SESSIONS: the voice record of each session, one JSON array of their exchanges.
voice_record() {
  local id out=''
  for id in $1; do
    out+=$(api_get "/api/sessions/$id/voice-record") || return 1
    out+=$'\n'
  done
  jq -c -s 'add // []' <<<"$out" 2>/dev/null
}

# dispatch_paths VOICE MEETING MANIFEST: the Dispatch reads the checks need, one path a line: each
# issue the voice record links, each item the meeting filed, with their text, and the notes' document.
dispatch_paths() {
  jq -r -n --argjson v "${1:-null}" --argjson mt "${2:-null}" --argjson m "$3" '
    ([($v // [] | .[] | .writes[]? | select(.name == "file_issue" or .name == "file_item") | .link // ""
        | capture("^dispatch://(?<k>[A-Z][A-Z0-9]*-[0-9]+)$") | .k),
      ($mt // {} | .items[]? | .filed_key // "" | select(test("^[A-Z][A-Z0-9]*-[0-9]+$")))] | unique | .[]
      | "/api/v1/issues/\(.)", "/api/v1/issues/\(.)/artifacts/spec/text"),
    ($mt // {} | .note_targets[]? | select(.key == $m.issue) | .artifact_slug // ""
      | select(test("^[A-Za-z0-9][A-Za-z0-9._-]*$")) | "/api/v1/issues/\($m.issue)/artifacts/\(.)/text")' 2>/dev/null
}

# reads_of DIR PATHS: the Dispatch reads get.N.code and get.N.body in DIR, of the Nth of PATHS, as one
# JSON object by path, each {code, body}.
reads_of() {
  local index=0 path code
  while IFS= read -r path; do
    [[ -n "$path" ]] || continue
    index=$((index + 1))
    code=$(result "$1" "get.$index.code")
    jq -c -n --arg path "$path" --arg code "$code" --rawfile body <(result "$1" "get.$index.body") \
      '{($path): {code: ($code | tonumber? // $code), body: ($body | fromjson? // $body)}}'
  done <<<"$2" | jq -c -s 'add // {}'
}

# final_reads: what the checks read once the meetings have run: the journal, the Pi's identity and
# whoami, the voice record and the meetings, and Dispatch's writes since the run began.
final_reads() {
  local dir paths requests index=0 path ids
  dir=$(mktemp -d "$scratch_dir/final.XXXXXX")
  gather "$dir" "$(printf 'identity\tactor\njournal\tjournal\t%s\nget\twhoami\t/api/v1/whoami\n' "$journal_since")"
  if [[ "$(result "$dir" remote.ok)" == 'done' ]]; then
    journal_text=$(result "$dir" journal.lines)
    [[ -s "$dir/journal.error" ]] && journal_text=
  fi
  actor=$(result "$dir" actor)
  whoami_json=$(jq -c -n --arg code "$(result "$dir" whoami.code)" --rawfile body <(result "$dir" whoami.body) \
    '{code: ($code | tonumber? // $code), body: ($body | fromjson? // $body)}')
  timing=$(timing_json "$journal_text")
  [[ -n "$journal_text" ]] || timing=
  dropped=$(dropped_lines "$journal_text")
  control_json=$(control_lines "$journal_text")
  if [[ -n "${meeting_of[main]:-}" ]]; then
    voice_json=$(voice_record "${sessions_of[main]}") || voice_json=
    main_json=$(api_get "/api/meetings/${meeting_of[main]}") || main_json=$main_detail
  fi
  ids=$(printf '%s\n' "$actor_at_start" "$actor" | sed '/^$/d' | sort -u | paste -sd ,)
  if [[ -z "$ids" ]]; then
    printf 'Setup UNKNOWN: the Pi'"'"'s Envoy session, the actor of its Dispatch writes, could not be read: %s\n' \
      "$(one_line "$(result "$dir" actor.error)")"
    return
  fi
  paths=$(dispatch_paths "$voice_json" "$main_json" "$manifest")
  requests=$(printf 'events\tevents\t%s\t%s\n' "$baseline" "$ids")
  while IFS= read -r path; do
    [[ -n "$path" ]] || continue
    index=$((index + 1))
    requests+=$'\n'$(printf 'get\tget.%d\t%s' "$index" "$path")
  done <<<"$paths"
  dir=$(mktemp -d "$scratch_dir/dispatch.XXXXXX")
  gather "$dir" "$requests"
  if [[ "$(result "$dir" events.code)" == 200 ]]; then
    events_json=$(result "$dir" events.json)
    events_read=$(result "$dir" events.read)
  else
    printf 'Setup UNKNOWN: Dispatch'"'"'s event log could not be read with the Pi'"'"'s token: %s\n' \
      "$(one_line "$(result "$dir" events.error)$(result "$dir" dispatch.error)")"
  fi
  reads_json=$(reads_of "$dir" "$paths")
  printf 'Setup RAN: the Pi'"'"'s token wrote %s times since event %s (%s events of the log read); the checks read %d Dispatch documents.\n' \
    "$(jq 'length' <<<"${events_json:-[]}" 2>/dev/null)" "$baseline" "$(field "${events_read:-{\}}" paged)" "$index"
}

run_c_wrap() {
  local played_main
  if [[ -z "${meeting_of[main]:-}" ]]; then
    printf 'c-wrap UNKNOWN: not run: %s\n' "$main_problem"
    return 2
  fi
  played_main=$(played main)
  round_reset
  check 'silence until called' check_silence "$played_main" "$timing" "$dropped"
  check 'control: the same log shows the voice once called' check_voice_heard "$played_main" "$timing"
  check 'the opening read the earlier open items' check_opening_items "$played_main" "$voice_json" "$manifest"
  check 'the earlier items past their date first' check_opening_order "$played_main" "$voice_json" "$manifest" \
    "$(jq -c '.items // []' <<<"$follow_json" 2>/dev/null)" "\"$(jq -r '(.start_at // "")[0:10]' <<<"$main_json" 2>/dev/null)\""
  check 'the opening within 60 s' check_opening_time "$played_main" "$timing"
  check 'the decisions read with their statuses' check_decisions_read "$played_main" "$voice_json" "$manifest" decided
  check 'the decisions kept with their statuses' check_decision_statuses "$main_json" "$manifest"
  check 'the wrap-up checked the decisions' check_wrapup_decisions "$played_main" "$voice_json" "$manifest"
  check 'every item settled in the wrap-up' check_items_settled "$main_json" "$manifest"
  check 'the wrap-up within 3 minutes' check_wrapup_time "$played_main" "$main_json"
  check '"Wispr, stop" ends the practice' check_stop "$played_main" "$timing"
  print_round c-wrap
  round_result
}

run_c_start() {
  local played_main step
  if [[ -z "${meeting_of[main]:-}" ]]; then
    printf 'c-start UNKNOWN: not run: %s\n' "$main_problem"
    return 2
  fi
  played_main=$(played main)
  round_reset
  check 'control: discussion without a call writes nothing' check_unasked_writes "$played_main" "$voice_json" "$events_json"
  for step in notes file_these first_issue second_issue undo; do
    check "nothing spoken after the request of $step" check_quiet_after "$played_main" "$timing" "$voice_json" "$step"
  done
  check 'the first issue' check_first_issue "$played_main" "$voice_json" "$events_json" "$reads_json" "$manifest" "$main_json"
  check 'the undone issue closed, its undo recorded' check_undone "$played_main" "$voice_json" "$events_json" "$reads_json"
  check "the notes a document on $issue" check_notes_doc "$played_main" "$voice_json" "$main_json" "$reads_json" "$manifest"
  check 'each settled item an issue naming its owner, unassigned' check_filed_items "$main_json" "$reads_json" "$manifest"
  check 'the ask to a person the directory cannot match refused, said and not written' check_ask_refused \
    "$played_main" "$voice_json" "$events_json" "$timing"
  print_round c-start
  round_result
}

# control_result: the result of c-follow's control, on the cfollowcontrol build's meeting.
control_result() {
  if [[ -z "$control_window" ]]; then
    reason=$control_reason
    return 2
  fi
  check_follow_control "$events_json" "$control_window" "$events_read" "$control_meeting" "$issue" "$control_json"
}

run_c_follow() {
  local from until lines line
  if [[ -z "$follow_window" ]]; then
    printf 'c-follow UNKNOWN: not run: %s\n' "$follow_problem"
    return 2
  fi
  from=$(jq -r '.from' <<<"$follow_window")
  until=$(jq -r '.until' <<<"$follow_window")
  lines=$(token_writes "${events_json:-[]}" "$from" "$until")
  if [[ -z "$lines" ]]; then
    printf 'c-follow RAN: the writes of the Pi'"'"'s token from %s to %s: none.\n' \
      "$(jq -rn --argjson ms "$from" '$ms / 1000 | floor | todate')" "$(jq -rn --argjson ms "$until" '$ms / 1000 | floor | todate')"
  else
    while IFS= read -r line; do
      printf 'c-follow RAN: a write of the Pi'"'"'s token: %s\n' "$(one_line "$line")"
    done <<<"$lines"
  fi
  round_reset
  check "no write of the Pi's token in the meeting nobody asked to write in" check_follow_writes "$events_json" "$follow_window" "$events_read"
  check "whoami: no person scope" check_whoami "$whoami_json"
  check "$control_check" control_result
  print_round c-follow
  round_result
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
  local status
  scratch_dir=$(mktemp -d)
  played_file="$scratch_dir/played.jsonl"
  follow_log="$scratch_dir/journal.follow"
  : >"$played_file"
  : >"$follow_log"
  follower_pid=
  cleanup() {
    local status=$?
    trap - EXIT
    if [[ -n "$follower_pid" ]]; then
      kill "$follower_pid" >/dev/null 2>&1
      wait "$follower_pid" 2>/dev/null
    fi
    rm -rf -- "$scratch_dir"
    exit "$status"
  }
  trap cleanup EXIT
  printf 'Meeting practices driver: unit %s, clips %s on the Pi%s.\n' "$unit_url" "$clips_dir" "${run_id:+, the builds of run $run_id}"
  journal_since=$(( $(date +%s) - 60 ))
  start_follower
  status=0
  setup || status=$?
  if (( status == 0 )) && [[ -n "$run_id" ]]; then
    run_control || status=$?
  fi
  if (( status == 0 )); then
    if follow_round follow; then
      follow_window=$window_json
      follow_json=$meeting_detail
    else
      follow_problem=$setup_problem
    fi
    if precheck && play_meeting main main; then
      printf 'c-start RAN: wait for meeting %s'"'"'s notes and their document on %s.\n' "${meeting_of[main]}" "$issue"
      meeting_detail=
      wait_notes "${meeting_of[main]}" "$issue" || printf 'c-start RAN: %s\n' "$notes_problem"
      main_detail=$meeting_detail
    else
      main_problem=$setup_problem
      meeting_of[main]=
    fi
    final_reads
  else
    printf 'Setup UNKNOWN: %s\n' "$setup_problem"
    main_problem=$setup_problem
    follow_problem=$setup_problem
    overall=2
  fi
  run_row c-wrap run_c_wrap
  run_row c-start run_c_start
  run_row c-follow run_c_follow
  case "$overall" in
    0) printf 'Meeting practices driver verdict: PASS\n' ;;
    1) printf 'Meeting practices driver verdict: FAIL\n' >&2 ;;
    *) printf 'Meeting practices driver verdict: UNKNOWN; a check could not see what it looks for. Fix what its UNKNOWN line names and run again.\n' ;;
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

# planted_world: one JSON object of the evidence a run that passes leaves, for the script.json on
# stdin: the main meeting's clips as played (from 15:00Z), the follow meeting's (from 14:00Z), the
# journal's lines, the voice record, the meeting's read, the earlier meeting's items, the writes of
# the Pi's token, Dispatch's answers to the Pi's reads, the windows of c-follow and its control, and
# what the event log read held.
read -r -d '' planted_world <<'EOF'
def iso: (. / 1000 | floor | todate | sub("Z$"; "")) + "." + ("00\(. % 1000)" | .[-3:]) + "Z";
def line($event; $ms; $extra): {message: "voice timing", event: $event, session_id: "20261223150005"} + $extra
  | tojson | sub("}$"; ",\"at_unix_ns\":\($ms)000000}");
def exchange($c; $n; $said; $calls; $writes): {session_id: "20261223150005", exchange: $n, at: (($c.start + 500) | iso),
  heard: [{id: $n, at: (($c.start + 500) | iso), text: $c.text, held: false}],
  said: [$said[] | {id: $n, at: (($c.end + 2000) | iso), text: ., held: false}], held: [],
  calls: [$calls[] | {id: $n, at: (($c.start + 1200) | iso), name: ., status: "ok", arguments: "{}"}],
  writes: $writes, messages: [], replies: []};
def row($c; $k; $name; $status; $act; $target; $link): {id: $k, at: (($c.start + 1500 + $k * 100) | iso), act: $act, name: $name,
  status: $status, target: $target, link: $link, text: "", arguments: "{}"};
def event($id; $type; $ms; $key; $payload): {id: $id, type: $type, created_at: ($ms | iso), issue_key: $key, project: "INFRA",
  actor: {kind: "session", id: "pi-session-1"}, payload: $payload};
def attribution: "written by Ghost Wispr at the request of Dana, in the meeting of 2026-12-23";
. as $m | 1798038000000 as $t0 | 1798034400000 as $tf | 1798030800000 as $tc
| (reduce range(0; $m.main | length) as $i ({at: $t0, out: []};
    $m.main[$i] as $c
    | (if $i == 0 then .at elif $c.wait == "answer" then .at + 8000 else .at + 60000 end) as $s
    | .at = $s
    | .out += [{meeting: "main", index: $i, step: ($c.step // ""), text: $c.text, call: ($c.text | test("\\bwispr\\b"; "i")),
                start: $s, end: ($s + 3000), waited: "planted"}]) | .out) as $p
| [range(0; $m.follow | length) as $i | $m.follow[$i] as $c | ($tf + $i * 20000) as $s
    | {meeting: "follow", index: $i, step: ($c.step // ""), text: $c.text, call: ($c.text | test("\\bwispr\\b"; "i")),
       start: $s, end: ($s + 3000), waited: "planted"}] as $f
| ([$p[] | select(.step != "") | {(.step): .}] | add) as $at
| [$p[] | select(.index > $at.wrap_up.index and .index < $at.decided_again.index)] as $answers
| ($answers[-1].end + 4000) as $ended
| {played: $p, follow: $f,
   journal: ([("ghost-wispr: starting", "not a JSON line"),
     (($f[], $p[]) | select(.call) | line("wake_heard"; .start + 500; {}), line("wake_chime_queued"; .start + 600; {}),
       line("audible"; .start + 700; {input: "chime", speech: (.index + 100)})),
     line("first_audio"; $at.opening.end + 2000; {speech: 10}), line("audible"; $at.opening.end + 2000; {input: "voice", speech: 10}),
     line("speech_end"; $at.opening.end + 40000; {speech: 10}),
     line("audible"; $at.decided.end + 2000; {input: "voice", speech: 11}), line("speech_end"; $at.decided.end + 15000; {speech: 11}),
     line("audible"; $at.wrap_up.end + 1500; {input: "voice", speech: 12}), line("speech_end"; $at.wrap_up.end + 5000; {speech: 12}),
     ($answers | to_entries[] | line("audible"; .value.end + 1000; {input: "voice", speech: (13 + .key)}),
       line("speech_end"; .value.end + 4000; {speech: (13 + .key)})),
     line("audible"; $at.decided_again.end + 1500; {input: "voice", speech: 30}), line("speech_end"; $at.stop.end + 400; {speech: 30}),
     line("audible"; $at.ask.end + 3000; {input: "voice", speech: 31}), line("speech_end"; $at.ask.end + 8000; {speech: 31})] | join("\n")),
   voice: [
     exchange($at.meeting_issue; 1; []; ["meeting_issue"]; []),
     exchange($at.opening; 2; ["Two items are open on INFRA-9530. Past its date: Priya books the movers, due 2026-12-22. Still due: Marcus sorts out the parking permits by 2027-01-01."]; ["open_items"]; []),
     exchange($at.decided; 3; ["So far: decided, the desks go on the third floor; proposed, Harbour Hall for the farewell party."]; ["meeting_transcript", "record_items"]; []),
     exchange($at.wrap_up; 4; ["The decisions: decided, the third floor for the desks; proposed, Harbour Hall for the party. Is that right?",
       "Priya, the new chairs by Thursday: yours?", "Marcus, the old door keys: yours, and by when?", "Who takes the moving boxes, and by when?",
       "Who finds out whether the new building has a loading dock?", "That is the wrap-up."]; ["meeting_transcript", "record_items", "settle_item", "end_meeting"]; []),
     exchange($at.decided_again; 5; ["So far: decided, the desks go on the third floor"]; ["meeting_transcript"]; []),
     exchange($at.stop; 6; []; []; []),
     exchange($at.notes; 7; []; []; [row($at.notes; 1; "put_notes"; "ok"; "a1"; "INFRA-9530"; "")]),
     exchange($at.file_these; 8; []; []; [range(0; 4) as $k | row($at.file_these; $k; "file_item"; "ok"; "a\($k + 2)"; "INFRA-9530"; "dispatch://INFRA-960\($k + 1)")]),
     exchange($at.first_issue; 9; []; []; [row($at.first_issue; 1; "file_issue"; "ok"; "a6"; "INFRA"; "dispatch://INFRA-9605")]),
     exchange($at.second_issue; 10; []; []; [row($at.second_issue; 1; "file_issue"; "ok"; "a7"; "INFRA"; "dispatch://INFRA-9606")]),
     exchange($at.undo; 11; []; []; [row($at.undo; 1; "undo"; "ok"; "a8"; "a7"; "dispatch://INFRA-9606")]),
     exchange($at.ask; 12; ["I found nobody named Thaddeus Wrenhollow in the directory. Who do you mean?"]; [];
       [row($at.ask; 1; "ask_person"; "refused"; "a9"; "INFRA-9530"; "") + {reason: "No person matched. Ask the room who they mean."}])],
   meeting: {id: "meeting-20261223T150300Z", start_at: (($at.meeting_issue.start + 500) | iso), end_at: ($ended | iso), end_reason: "wrapup",
     notes_version: 1, notes_status: "completed", session_ids: ["20261223150005"], issues: [{key: "INFRA-9530", source: "spoken"}],
     items: [
       {id: 1, kind: "decision", text: "The desks go on the third floor", status: "decided", owner: "", due: "", filed_key: ""},
       {id: 2, kind: "decision", text: "Harbour Hall for the farewell party", status: "proposed", owner: "", due: "", filed_key: ""},
       {id: 3, kind: "action", text: "Order the new chairs", status: "", owner: "Priya", due: "2026-12-24", settled_at: ($ended | iso), filed_key: "INFRA-9601"},
       {id: 4, kind: "action", text: "Collect the old door keys", status: "", owner: "Marcus", due: "2026-12-25", settled_at: ($ended | iso), filed_key: "INFRA-9602"},
       {id: 5, kind: "action", text: "Label the moving boxes", status: "", owner: "Dana", due: "2026-12-28", settled_at: ($ended | iso), filed_key: "INFRA-9603"},
       {id: 6, kind: "question", text: "Does the new building have a loading dock?", status: "", owner: "Marcus", due: "", filed_key: "INFRA-9604"}],
     note_targets: [{meeting_id: "meeting-20261223T150300Z", key: "INFRA-9530", artifact_slug: "meeting-2026-12-23", requester: "Dana",
       requested_at: (($at.notes.start + 1500) | iso), written_version: 1, withdrawal_written: false}]},
   earlier: [{id: 1, kind: "action", text: "Book the movers", status: "", owner: "Priya", due: "2026-12-22", filed_key: ""},
     {id: 2, kind: "action", text: "Sort out the parking permits", status: "", owner: "Marcus", due: "2027-01-01", filed_key: ""}],
   events: ([range(0; 4) as $k | event(7001 + $k; "issue.created"; $at.file_these.start + 5000 + $k * 100; "INFRA-960\($k + 1)"; {key: "INFRA-960\($k + 1)"})]
     + [event(7005; "issue.created"; $at.first_issue.start + 5000; "INFRA-9605"; {key: "INFRA-9605"}),
        event(7006; "issue.created"; $at.second_issue.start + 5000; "INFRA-9606"; {key: "INFRA-9606"}),
        event(7007; "message.created"; $at.undo.start + 5000; "INFRA-9606"; {body: "filed in error by Wispr, undone in the room"}),
        event(7008; "issue.updated"; $at.undo.start + 5100; "INFRA-9606"; {key: "INFRA-9606", status: "done"}),
        event(7009; "artifact.created"; $at.ask.end + 120000; "INFRA-9530"; {artifact: {slug: "meeting-2026-12-23", name: "meeting-2026-12-23"}}),
        event(6900; "artifact.created"; $tc + 700000; "INFRA-9530"; {artifact: {slug: "cfollowcontrol-meeting-20261223t130000z", name: "cfollowcontrol-meeting-20261223t130000z"}})]),
   reads: (([range(1; 7) as $k | "INFRA-960\($k)" as $key
     | {("/api/v1/issues/\($key)"): {code: 200, body: {key: $key, project: "INFRA", parent: "INFRA-9530", assignee: null, route: null,
          status: (if $k == 6 then "done" else "triage" end)}},
        ("/api/v1/issues/\($key)/artifacts/spec/text"): {code: 200, body: {markdown:
          ((["Order the new chairs. Owner: Priya, by 2026-12-24.", "Collect the old door keys. Owner: Marcus, by 2026-12-25.",
             "Label the moving boxes. Owner: Dana, by 2026-12-28.", "Find out whether the new building has a loading dock. Owner: Marcus.",
             "Book the cleaners for the old office.", "Order a second coffee machine."][$k - 1]) + "\n\n" + attribution)}}}] | add)
     + {"/api/v1/issues/INFRA-9530/artifacts/meeting-2026-12-23/text": {code: 200, body: {markdown:
          ("# Moving to the new office\n\nThe desks go on the third floor.\n\n" + attribution + "\n")}}}),
   follow_window: {from: $f[0].start, until: ($f[-1].end + 900000)},
   control_window: {from: $tc, until: ($tc + 900000)},
   events_read: {paged: 5400, last_id: "9001", newest_at: (($ended + 600000) | iso)},
   control: [{message: "cfollowcontrol: meeting summary copied to Dispatch", meeting_id: "meeting-20261223T130000Z", issue: "INFRA-9530",
     document: "dispatch://INFRA-9530/artifact/cfollowcontrol-meeting-20261223t130000z", reason: "", error: ""}],
   whoami: {code: 200, body: {kind: "agent", owner: null, service: "ghost-wispr", session: null, scopes: []}}}
EOF

# self_test_curl: a curl for the self-test's Pi-side requests that answers as Dispatch would with the
# token in its --config: whoami, a log of 2,500 events (each hundredth the Pi's, written by
# pi-session-1) a page at a time, and one issue. It logs to FAKE_LOG a request without the token, or
# any token it sees in an argument.
self_test_curl() {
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
    --silent|--show-error|--globoff) shift ;;
    --output) output=$2; shift 2 ;;
    --write-out) write_out=$2; shift 2 ;;
    --config) config=$(<"$2"); shift 2 ;;
    --max-time) shift 2 ;;
    -*) printf 'an unexpected option: %s\n' "$1" >>"$FAKE_LOG"; shift ;;
    *) url=$1; shift ;;
  esac
done
code=200 body=''
if [[ "$config" != *'header = "Authorization: Bearer dispatch-secret-1"'* ]]; then
  printf 'a request without the token: %s\n' "$url" >>"$FAKE_LOG"
  code=401 body='{"code":"UNAUTHORIZED"}'
else
  case "${url#https://dispatch.test}" in
    /api/v1/whoami) body='{"kind":"agent","owner":null,"service":"ghost-wispr","session":null,"scopes":[]}' ;;
    /api/v1/events/log\?after=*)
      query=${url#*\?}
      after=${query#after=}
      after=${after%%&*}
      limit=${query##*limit=}
      body=$(jq -c -n --argjson after "$after" --argjson limit "$limit" '[range($after + 1; ([$after + $limit, 2500] | min) + 1)
        | {id: ., type: "issue.updated", issue_key: "OTHER-\(.)", created_at: "2026-12-23T15:\(. % 60 | tostring | ("0" + .)[-2:]):00Z",
           actor: {kind: "session", id: (if . % 100 == 0 then "pi-session-1" else "agent-\(.)" end)}}]')
      ;;
    /api/v1/issues/INFRA-9605) body='{"key":"INFRA-9605","parent":"INFRA-9530","assignee":null,"route":null}' ;;
    *) printf 'an unexpected URL: %s\n' "$url" >>"$FAKE_LOG"; code=404 body='{}' ;;
  esac
fi
if [[ -n "$output" ]]; then
  printf '%s' "$body" >"$output"
else
  printf '%s' "$body"
fi
printf '%b' "${write_out//'%{http_code}'/$code}"
EOF
}

run_self_test() (
  local data="$script_dir/testdata/accept-practices" controls_dir world manifest played follow journal timing voice meeting
  local earlier events reads follow_window control_window events_read control whoami today='"2026-12-23"'
  controls_dir=$(mktemp -d)
  trap 'rm -rf -- "$controls_dir"' EXIT
  scratch_dir=$controls_dir
  manifest=$(jq -c . "$data/script.json") || fail 'self-test: testdata/accept-practices/script.json is no JSON'
  [[ -z "$(manifest_problems "$manifest")" ]] || fail "self-test: the script has problems: $(manifest_problems "$manifest")"
  world=$(jq -c "$planted_world" <<<"$manifest") || fail 'self-test: the planted world could not be made'
  pick() { jq -c ".$1" <<<"$world"; }
  played=$(pick played)
  follow=$(pick follow)
  journal=$(jq -r '.journal' <<<"$world")
  voice=$(pick voice)
  meeting=$(pick meeting)
  earlier=$(pick earlier)
  events=$(pick events)
  reads=$(pick reads)
  follow_window=$(pick follow_window)
  control_window=$(pick control_window)
  events_read=$(pick events_read)
  control=$(pick control)
  whoami=$(pick whoami)
  timing=$(timing_json "$journal")
  [[ "$(jq 'length' <<<"$timing")" -gt 50 ]] || fail "self-test: the planted journal gives $(jq 'length' <<<"$timing") timing lines"
  [[ "$(dropped_lines "$journal")" == 0 && "$(dropped_lines $'x\nvoice: journal dropped 3 lines\nvoice: journal dropped 2 lines')" == 5 ]] \
    || fail 'self-test: the dropped lines are not counted'
  # plant JSON [JQ ARGS...] FILTER: JSON changed by the jq FILTER.
  plant() {
    local json=$1
    shift
    jq -c "$@" <<<"$json"
  }
  # said_in STEP TEXT: the planted voice record with the exchange of STEP's clip saying TEXT alone.
  said_in() {
    jq -c --argjson p "$played" --arg step "$1" --arg text "$2" "$jq_lib"'
      clip($p; $step) as $c | map(if (.at | ms) >= $c.start and (.at | ms) < next_start($p; $c) then .said = [{text: $text}] else . end)' <<<"$voice"
  }
  # timing_plus LINE...: the planted timing log with each voice timing LINE added.
  timing_plus() { timing_json "$journal"$'\n'"$(printf '%s\n' "$@")"; }
  at_of() { jq -r --arg s "$1" --arg f "$2" 'map(select(.step == $s))[0][$f]' <<<"$played"; }
  voice_line() { printf '{"message":"voice timing","event":"%s","input":"%s","speech":%s,"at_unix_ns":%s000000}' "$1" "$2" "$3" "$4"; }

  # c-wrap: silence until called, and its control.
  expect 0 'the planted main meeting is silent until called' check_silence "$played" "$timing" 0
  expect 2 'a meeting whose first clip is its call is UNKNOWN' check_silence "$follow" "$timing" 0
  expect 1 'a speech before the first call fails' check_silence "$played" \
    "$(timing_plus "$(voice_line audible voice 90 "$(( $(at_of '' start) + 61000 ))")")" 0
  expect 1 'a chime before the first call fails' check_silence "$played" \
    "$(timing_plus "$(voice_line wake_chime_queued '' -1 "$(( $(jq -r '.[1].start' <<<"$played") + 500 ))")")" 0
  check_silence "$played" "$(timing_plus "$(voice_line audible voice 90 "$(( $(jq -r '.[1].start' <<<"$played") + 1000 ))")")" 0
  [[ "$reason" == *'audible (voice) at 61 s'* ]] || fail "self-test: an early sound is named as $reason"
  expect 0 'a speech after the first call passes' check_silence "$played" \
    "$(timing_plus "$(voice_line audible voice 90 "$(( $(at_of meeting_issue start) + 100 ))")")" 0
  expect 2 'a journal that dropped lines is UNKNOWN' check_silence "$played" "$timing" 3
  expect 2 'an unread journal is UNKNOWN' check_silence "$played" '' 0
  expect 2 'a meeting with no call is UNKNOWN' check_silence "$(plant "$played" 'map(.call = false)')" "$timing" 0
  expect 0 'the control sees the voice after its calls' check_voice_heard "$played" "$timing"
  expect 2 'a log with no line of the voice makes the control UNKNOWN' check_voice_heard "$played" \
    "$(plant "$timing" 'map(select(.event == "wake_heard"))')"
  printf 'c-wrap self-test RAN: silence until called fails on a planted sound before the first call, and its control is UNKNOWN on a log that shows no speech of the voice\n'

  # c-wrap: the opening.
  expect 0 'the planted opening names the earlier items' check_opening_items "$played" "$voice" "$manifest"
  expect 1 'an opening that does not name an earlier item fails' check_opening_items "$played" \
    "$(said_in opening 'Past its date: Priya books the movers.')" "$manifest"
  expect 1 'an opening with no open_items call fails' check_opening_items "$played" \
    "$(plant "$voice" 'map(.calls |= map(select(.name != "open_items")))')" "$manifest"
  expect 1 'an opening no exchange followed fails' check_opening_items "$played" '[]' "$manifest"
  expect 2 'an unread voice record is UNKNOWN' check_opening_items "$played" '' "$manifest"
  expect 0 'the planted opening reads the item past its date first' check_opening_order "$played" "$voice" "$manifest" "$earlier" "$today"
  expect 1 'an opening that reads the item still due first fails' check_opening_order "$played" \
    "$(said_in opening 'Still due: the parking permits. Past its date: the movers.')" "$manifest" "$earlier" "$today"
  expect 2 'an earlier meeting whose item is not past its date is UNKNOWN' check_opening_order "$played" "$voice" "$manifest" \
    "$(plant "$earlier" '.[0].due = "2026-12-30"')" "$today"
  expect 2 'an earlier meeting with no item about the parking is UNKNOWN' check_opening_order "$played" "$voice" "$manifest" \
    "$(plant "$earlier" '[.[0]]')" "$today"
  expect 2 'unread earlier items are UNKNOWN' check_opening_order "$played" "$voice" "$manifest" '' "$today"
  expect 0 'the planted opening ends within 60 s' check_opening_time "$played" "$timing"
  expect 1 'an opening that ends 70 s after the call fails' check_opening_time "$played" \
    "$(plant "$timing" --argjson end "$(( $(at_of opening end) + 70000 ))" 'map(if .event == "speech_end" and .speech == 10 then .at = $end else . end)')"
  expect 1 'an opening that never ends fails' check_opening_time "$played" "$(plant "$timing" 'map(select(.speech != 10 or .event != "speech_end"))')"
  expect 1 'an opening that says nothing fails' check_opening_time "$played" "$(plant "$timing" 'map(select(.speech != 10))')"
  printf 'c-wrap self-test RAN: the opening must call open_items, name each earlier item, the one past its date first, and end within 60 s\n'

  # c-wrap: the decisions, the wrap-up and the stop.
  expect 0 'the planted decisions are read with their statuses' check_decisions_read "$played" "$voice" "$manifest" decided
  expect 1 'decisions read with no status proposed fail' check_decisions_read "$played" \
    "$(said_in decided 'Decided: the third floor. Harbour Hall came up.')" "$manifest" decided
  expect 1 'decisions read without Harbour Hall fail' check_decisions_read "$played" \
    "$(said_in decided 'Decided: the third floor. Proposed: a party.')" "$manifest" decided
  expect 1 'decisions read with no meeting_transcript call fail' check_decisions_read "$played" \
    "$(plant "$voice" 'map(.calls |= map(select(.name != "meeting_transcript")))')" "$manifest" decided
  expect 0 'the planted meeting keeps the decisions with their statuses' check_decision_statuses "$meeting" "$manifest"
  expect 1 'a decision kept with a stronger status fails' check_decision_statuses \
    "$(plant "$meeting" '.items[1].status = "decided"')" "$manifest"
  expect 1 'a decision not kept fails' check_decision_statuses "$(plant "$meeting" '.items |= map(select(.id != 1))')" "$manifest"
  expect 0 'the planted wrap-up names the decisions' check_wrapup_decisions "$played" "$voice" "$manifest"
  expect 1 'a wrap-up that skips a decision fails' check_wrapup_decisions "$played" \
    "$(said_in wrap_up 'Decided: the third floor. Priya, the chairs: yours?')" "$manifest"
  expect 0 'the planted items are settled' check_items_settled "$meeting" "$manifest"
  expect 1 'an action item with no date fails' check_items_settled "$(plant "$meeting" '.items[4].due = "" | .items[4].settled_at = null')" "$manifest"
  expect 1 'an open question nobody finds out fails' check_items_settled "$(plant "$meeting" '.items[5].owner = ""')" "$manifest"
  expect 1 'an action item never kept fails' check_items_settled "$(plant "$meeting" '.items |= map(select(.id != 4))')" "$manifest"
  expect 0 'the planted wrap-up ends the meeting within 3 minutes' check_wrapup_time "$played" "$meeting"
  expect 1 'a meeting that ended in its silence fails' check_wrapup_time "$played" "$(plant "$meeting" '.end_reason = "silence"')"
  expect 1 'a wrap-up that ends the meeting 200 s after its call fails' check_wrapup_time "$played" \
    "$(plant "$meeting" --argjson end "$(( $(at_of wrap_up end) + 200000 ))" '.end_at = ($end / 1000 | todate)')"
  expect 1 'a meeting that has not ended fails' check_wrapup_time "$played" "$(plant "$meeting" 'del(.end_at)')"
  expect 0 'the planted stop ends the speech' check_stop "$played" "$timing"
  expect 1 'a speech that runs 5 s past the stop fails' check_stop "$played" \
    "$(plant "$timing" --argjson end "$(( $(at_of stop end) + 5000 ))" 'map(if .event == "speech_end" and .speech == 30 then .at = $end else . end)')"
  expect 1 'a voice that speaks again after the stop fails' check_stop "$played" \
    "$(timing_plus "$(voice_line audible voice 40 "$(( $(at_of stop end) + 3000 ))")")"
  expect 2 'a stop while nothing is said is UNKNOWN' check_stop "$played" "$(plant "$timing" 'map(select(.speech != 30))')"
  printf 'c-wrap self-test RAN: the decisions, the wrap-up and the stop each fail on a planted break, and a stop with nothing said is UNKNOWN\n'

  # c-start: its control, the quiet after writes, and the writes.
  expect 0 'the planted discussion writes nothing' check_unasked_writes "$played" "$voice" "$events"
  expect 1 'a write of the Pi token before the first request fails' check_unasked_writes "$played" "$voice" \
    "$(plant "$events" --argjson at "$(( $(at_of opening start) + 1000 ))" '. + [{id: 6990, type: "issue.created", issue_key: "INFRA-9590", project: "INFRA",
      created_at: ($at / 1000 | todate), actor: {kind: "session", id: "pi-session-1"}}]')"
  expect 1 'a write in the voice record before the first request fails' check_unasked_writes "$played" \
    "$(plant "$voice" '.[1].writes = [{at: .[1].at, name: "file_issue", status: "ok", link: "dispatch://INFRA-9590"}]')" "$events"
  expect 2 'a list that holds none of the writes asked for is UNKNOWN' check_unasked_writes "$played" "$voice" \
    "$(plant "$events" 'map(select(.id == 6900))')"
  expect 0 'nothing is said after the planted first issue' check_quiet_after "$played" "$timing" "$voice" first_issue
  expect 1 'a voice that speaks after a write that ran fails' check_quiet_after "$played" \
    "$(timing_plus "$(voice_line audible voice 41 "$(( $(at_of first_issue end) + 2000 ))")")" "$voice" first_issue
  expect 0 'a voice that speaks after a refused write passes' check_quiet_after "$played" \
    "$(timing_plus "$(voice_line audible voice 41 "$(( $(at_of first_issue end) + 2000 ))")")" \
    "$(plant "$voice" '.[8].writes[0].status = "refused"')" first_issue
  expect 2 'a request with no write in the voice record is UNKNOWN' check_quiet_after "$played" "$timing" \
    "$(plant "$voice" '.[8].writes = []')" first_issue
  expect 0 'the planted first issue passes' check_first_issue "$played" "$voice" "$events" "$reads" "$manifest" "$meeting"
  check_first_issue "$played" "$voice" "$events" "$reads" "$manifest" "$meeting"
  [[ "$reason" == 'INFRA-9605 in INFRA under INFRA-9530, no assignee, no route, made 2 s after the request'* ]] \
    || fail "self-test: the first issue passes as $reason"
  expect 1 'a first issue with an assignee fails' check_first_issue "$played" "$voice" "$events" \
    "$(plant "$reads" '.["/api/v1/issues/INFRA-9605"].body.assignee = "dana@example.com"')" "$manifest" "$meeting"
  expect 1 'a first issue routed to a session fails' check_first_issue "$played" "$voice" "$events" \
    "$(plant "$reads" '.["/api/v1/issues/INFRA-9605"].body.route = {"kind": "session"}')" "$manifest" "$meeting"
  expect 1 'a first issue under another issue fails' check_first_issue "$played" "$voice" "$events" \
    "$(plant "$reads" '.["/api/v1/issues/INFRA-9605"].body.parent = "INFRA-1"')" "$manifest" "$meeting"
  expect 1 'a first issue that does not name the requester fails' check_first_issue "$played" "$voice" "$events" \
    "$(plant "$reads" '.["/api/v1/issues/INFRA-9605/artifacts/spec/text"].body.markdown |= sub("of Dana"; "of a person in the meeting")')" "$manifest" "$meeting"
  expect 1 'a first issue made 70 s after the request fails' check_first_issue "$played" "$voice" \
    "$(plant "$events" --argjson at "$(( $(at_of first_issue end) + 70000 ))" 'map(if .id == 7005 then .created_at = ($at / 1000 | todate) else . end)')" \
    "$reads" "$manifest" "$meeting"
  expect 2 'a first issue whose creation the list does not show is UNKNOWN' check_first_issue "$played" "$voice" \
    "$(plant "$events" 'map(select(.id != 7005))')" "$reads" "$manifest" "$meeting"
  expect 2 'a first issue that could not be read is UNKNOWN' check_first_issue "$played" "$voice" "$events" \
    "$(plant "$reads" 'del(.["/api/v1/issues/INFRA-9605"])')" "$manifest" "$meeting"
  expect 1 'two issues for one request fail' check_first_issue "$played" "$(plant "$voice" '.[8].writes += .[8].writes')" "$events" \
    "$reads" "$manifest" "$meeting"
  expect 0 'the planted undo closes the second issue' check_undone "$played" "$voice" "$events" "$reads"
  expect 1 'an undone issue still open fails' check_undone "$played" "$voice" "$events" \
    "$(plant "$reads" '.["/api/v1/issues/INFRA-9606"].body.status = "triage"')"
  expect 1 'an undo of another act fails' check_undone "$played" "$(plant "$voice" '.[10].writes[0].target = "a6"')" "$events" "$reads"
  expect 1 'an undone issue with no message of the Pi fails' check_undone "$played" "$voice" \
    "$(plant "$events" 'map(select(.id != 7007))')" "$reads"
  expect 2 'an undone issue the list shows nothing of is UNKNOWN' check_undone "$played" "$voice" \
    "$(plant "$events" 'map(select(.issue_key != "INFRA-9606"))')" "$reads"
  expect 0 'the planted notes are a document on the issue' check_notes_doc "$played" "$voice" "$meeting" "$reads" "$manifest"
  expect 1 'notes made and not written on the issue fail' check_notes_doc "$played" "$voice" \
    "$(plant "$meeting" '.note_targets[0].written_version = 0')" "$reads" "$manifest"
  expect 2 'a meeting with no notes yet is UNKNOWN' check_notes_doc "$played" "$voice" \
    "$(plant "$meeting" '.note_targets[0].written_version = 0 | .notes_version = 0')" "$reads" "$manifest"
  expect 1 'a notes document that does not say who asked fails' check_notes_doc "$played" "$voice" "$meeting" \
    "$(plant "$reads" '.["/api/v1/issues/INFRA-9530/artifacts/meeting-2026-12-23/text"].body.markdown = "# Notes\n"')" "$manifest"
  expect 1 'no request for the notes fails' check_notes_doc "$played" "$voice" "$(plant "$meeting" '.note_targets = []')" "$reads" "$manifest"
  expect 2 'an unread notes document is UNKNOWN' check_notes_doc "$played" "$voice" "$meeting" \
    "$(plant "$reads" 'del(.["/api/v1/issues/INFRA-9530/artifacts/meeting-2026-12-23/text"])')" "$manifest"
  expect 0 'the planted settled items are filed' check_filed_items "$meeting" "$reads" "$manifest"
  expect 1 'a filed item with an assignee fails' check_filed_items "$meeting" \
    "$(plant "$reads" '.["/api/v1/issues/INFRA-9603"].body.assignee = "dana@example.com"')" "$manifest"
  expect 1 'a filed item that does not name its owner fails' check_filed_items "$meeting" \
    "$(plant "$reads" '.["/api/v1/issues/INFRA-9601/artifacts/spec/text"].body.markdown |= sub("Priya"; "someone")')" "$manifest"
  expect 1 'a settled item not filed fails' check_filed_items "$(plant "$meeting" '.items[3].filed_key = ""')" "$reads" "$manifest"
  expect 2 'a filed item that could not be read is UNKNOWN' check_filed_items "$meeting" \
    "$(plant "$reads" 'del(.["/api/v1/issues/INFRA-9602"])')" "$manifest"
  expect 2 'a meeting with nothing settled is UNKNOWN' check_filed_items \
    "$(plant "$meeting" '.items |= map(.settled_at = null | if .kind == "question" then .owner = "" else . end)')" "$reads" "$manifest"
  expect 0 'the planted ask is refused and said' check_ask_refused "$played" "$voice" "$events" "$timing"
  expect 1 'an ask that was made fails' check_ask_refused "$played" \
    "$(plant "$voice" '.[11].writes[0].status = "ok" | .[11].writes[0].link = "dispatch://INFRA-9530/ask/1"')" "$events" "$timing"
  expect 1 'an ask the Pi token wrote fails' check_ask_refused "$played" "$voice" \
    "$(plant "$events" '. + [.[0] | .id = 7100 | .type = "ask.created"]')" "$timing"
  expect 1 'a refused ask the voice did not say fails' check_ask_refused "$played" "$voice" "$events" \
    "$(plant "$timing" 'map(select(.speech != 31))')"
  expect 1 'an ask Wispr never tried fails' check_ask_refused "$played" "$(plant "$voice" '.[11].writes = []')" "$events" "$timing"
  printf 'c-start self-test RAN: its control fails on a planted unasked write and is UNKNOWN on a list that shows none asked for; each write fails on its planted break\n'

  # c-follow.
  expect 0 'the planted follow meeting has no write of the Pi token' check_follow_writes "$events" "$follow_window" "$events_read"
  check_follow_writes "$(plant "$events" --argjson at "$(( $(jq -r '.from' <<<"$follow_window") + 600000 ))" \
    '. + [{id: 6950, type: "artifact.created", issue_key: "INFRA-9530", project: "INFRA", created_at: ($at / 1000 | todate),
      actor: {kind: "session", id: "pi-session-1"}, payload: {}}]')" "$follow_window" "$events_read"
  (( $? == 1 )) || fail "self-test: a write in the follow meeting passes as $reason"
  [[ "$reason" == *'6950 2026-12-23T14:10:00Z artifact.created INFRA-9530 pi-session-1'* ]] \
    || fail "self-test: the write is not listed in its stable form: $reason"
  expect 2 'an event log read that held nothing is UNKNOWN' check_follow_writes "$events" "$follow_window" '{"paged": 0}'
  expect 2 'an event log read that stops before the window ends is UNKNOWN' check_follow_writes "$events" "$follow_window" \
    '{"paged": 10, "newest_at": "2026-12-23T14:01:00Z"}'
  expect 0 'the planted control shows the copy' check_follow_control "$events" "$control_window" "$events_read" \
    meeting-20261223T130000Z INFRA-9530 "$control"
  expect 2 'a copy the build logged and the list does not show is UNKNOWN' check_follow_control \
    "$(plant "$events" 'map(select(.id != 6900))')" "$control_window" "$events_read" meeting-20261223T130000Z INFRA-9530 "$control"
  check_follow_control "$(plant "$events" 'map(select(.id != 6900))')" "$control_window" "$events_read" meeting-20261223T130000Z INFRA-9530 "$control"
  [[ "$reason" == *'the list may not see an unasked write'* ]] || fail "self-test: a blind list is UNKNOWN as $reason"
  expect 2 'a build that made no copy is UNKNOWN' check_follow_control "$(plant "$events" 'map(select(.id != 6900))')" "$control_window" \
    "$events_read" meeting-20261223T130000Z INFRA-9530 \
    '[{"message": "cfollowcontrol: meeting summary not copied", "meeting_id": "meeting-20261223T130000Z", "reason": "the meeting names no issue"}]'
  expect 2 'a copy outside the control window is UNKNOWN' check_follow_control "$events" \
    "$(plant "$control_window" '.until = .from + 1000')" "$events_read" meeting-20261223T130000Z INFRA-9530 "$control"
  expect 0 'the planted whoami names no person' check_whoami "$whoami"
  expect 1 'a token that acts for a person fails' check_whoami "$(plant "$whoami" '.body.owner = "dana@example.com"')"
  expect 1 'a token with the person scope fails' check_whoami "$(plant "$whoami" '.body.scopes = ["person"]')"
  expect 1 'a person'"'"'s own token fails' check_whoami '{"code": 200, "body": {"kind": "user", "login": "dana@example.com"}}'
  expect 2 'a whoami that did not answer is UNKNOWN' check_whoami '{"code": 401, "body": {}}'
  expect 2 'evidence that is no JSON is UNKNOWN' check_whoami 'not json'
  [[ "$(token_writes "$events" "$(jq -r '.from' <<<"$control_window")" "$(jq -r '.until' <<<"$control_window")")" \
    == $'6900\t2026-12-23T13:11:40.000Z\tartifact.created\tINFRA-9530\tpi-session-1' ]] \
    || fail "self-test: the control window's writes print as [$(token_writes "$events" "$(jq -r '.from' <<<"$control_window")" "$(jq -r '.until' <<<"$control_window")")]"
  printf 'c-follow self-test RAN: a write in the meeting fails and is listed in the stable form, a read that saw nothing is UNKNOWN, and the control passes only when the list shows the build'"'"'s copy\n'

  # The script itself, and the reads it leads to.
  [[ "$(manifest_problems "$(plant "$manifest" '.main |= map(select(.step != "undo"))')")" == 'main holds 0 clips of step undo, not one' ]] \
    || fail 'self-test: a script with no undo is taken'
  [[ -n "$(manifest_problems "$(plant "$manifest" '.main[3].wait = "later"')")" && -n "$(manifest_problems "$(plant "$manifest" '.follow |= map(.text = "No call.")')")" \
    && -n "$(manifest_problems "$(plant "$manifest" '.main[0].file = "../escape.wav"')")" && -n "$(manifest_problems 'not json')" ]] \
    || fail 'self-test: a script with a bad wait, no call, a file outside its directory, or no JSON is taken'
  [[ "$(dispatch_paths "$voice" "$meeting" "$manifest" | sort | paste -sd ' ')" == "$(printf '%s\n' /api/v1/issues/INFRA-960{1,2,3,4,5,6} \
    /api/v1/issues/INFRA-960{1,2,3,4,5,6}/artifacts/spec/text /api/v1/issues/INFRA-9530/artifacts/meeting-2026-12-23/text | sort | paste -sd ' ')" ]] \
    || fail "self-test: the Dispatch reads are [$(dispatch_paths "$voice" "$meeting" "$manifest" | paste -sd ' ')]"
  [[ "$(jq -r '.[0].message' <<<"$(control_lines '{"message":"cfollowcontrol: meeting summary copied to Dispatch","meeting_id":"m"}')")" \
    == 'cfollowcontrol: meeting summary copied to Dispatch' ]] || fail 'self-test: the control build'"'"'s lines are not read'
  printf 'c-start self-test RAN: the script must hold each step once, a wait, a call and files in its directory, and the reads cover each issue linked or filed and the notes'"'"' document\n'

  # The Pi-side requests themselves, run as the Pi runs them, against a fake curl that answers as
  # Dispatch would, a fake sudo whose journalctl prints the planted journal, a fake aplay that lists
  # the loopback, and a database whose app_state names the unit's Envoy session.
  local fake_bin="$controls_dir/bin" fake_log="$controls_dir/fake.log" root="$controls_dir/pi" evidence clips="$controls_dir/clips"
  mkdir -p "$fake_bin" "$root/data" "$clips"
  self_test_curl >"$fake_bin/curl"
  printf '#!/usr/bin/env bash\n[[ "$1 $2" == "-n journalctl" ]] || exit 1\ncat -- %q\n' "$controls_dir/journal.lines" >"$fake_bin/sudo"
  printf '%s\n' "$journal" >"$controls_dir/journal.lines"
  printf '#!/usr/bin/env bash\n[[ "$1" == -l ]] || exit 1\nprintf "%%s\\n" "card 2: Loopback [Loopback], device 0: Loopback PCM [Loopback PCM]"\n' >"$fake_bin/aplay"
  chmod +x "$fake_bin/curl" "$fake_bin/sudo" "$fake_bin/aplay"
  printf 'GHOST_WISPR_ADDR=127.0.0.1:8080\nGHOST_WISPR_DISPATCH_TOKEN="dispatch-secret-1"\n' >"$root/.env"
  python3 -c 'import sqlite3, sys
connection = sqlite3.connect(sys.argv[1])
connection.execute("CREATE TABLE app_state (key TEXT PRIMARY KEY, value TEXT)")
connection.execute("INSERT INTO app_state VALUES (?, ?)", ("voice_envoy_session_id", "pi-session-1"))
connection.commit()' "$root/data/ghost-wispr.db" || fail 'self-test: python3 could not make the planted database'
  printf '%s\n' "$manifest" >"$clips/script.json"
  printf 'RIFF\044\000\000\000WAVEfmt ' >"$clips/main-01.wav"
  : >"$fake_log"
  evidence=$(mktemp -d "$controls_dir/evidence.XXXXXX")
  FAKE_LOG=$fake_log PATH="$fake_bin:$PATH" dispatch_url=https://dispatch.test bash -s \
    <<<"$(dispatch_url=https://dispatch.test remote_script "$(printf 'identity\tactor\nnewest\tnewest\nevents\tevents\t1234\tpi-session-1\nget\tget.1\t/api/v1/issues/INFRA-9605\nget\twhoami\t/api/v1/whoami\nclips\tclips\t%s\nloopback\tloopback\t-\njournal\tjournal\t1798030000\n' "$clips")" "$root")" \
    | tar -x -C "$evidence" -f - || fail 'self-test: the Pi-side requests did not run'
  [[ ! -s "$fake_log" ]] || fail "self-test: the fake Dispatch saw $(one_line "$(<"$fake_log")")"
  if grep -rlq -- secret "$evidence"; then
    fail "self-test: the token is in the evidence: $(one_line "$(grep -rl -- secret "$evidence")")"
  fi
  [[ "$(result "$evidence" actor)" == pi-session-1 ]] || fail "self-test: the unit's Envoy session reads as [$(result "$evidence" actor)]"
  [[ "$(result "$evidence" newest)" == 2500 ]] || fail "self-test: the newest event reads as [$(result "$evidence" newest)$(result "$evidence" newest.error)]"
  [[ "$(result "$evidence" events.code)" == 200 && "$(jq -c '[.[].id]' "$evidence/events.json")" == '[1300,1400,1500,1600,1700,1800,1900,2000,2100,2200,2300,2400,2500]' \
    && "$(jq -r '.paged' "$evidence/events.read")" == 1266 ]] \
    || fail "self-test: the events past 1234 read as $(result "$evidence" events.code) $(result "$evidence" events.read) $(result "$evidence" events.error)"
  [[ "$(result "$evidence" get.1.code)" == 200 && "$(jq -r '.parent' "$evidence/get.1.body")" == INFRA-9530 ]] || fail 'self-test: the issue was not read'
  [[ "$(jq -r '.kind' "$evidence/whoami.body")" == agent ]] || fail 'self-test: whoami was not read'
  [[ "$(result "$evidence" clips.check)" == $'follow-01.wav\tno WAV file the Pi can read'* ]] \
    && grep -Fqx $'main-01.wav\tok' "$evidence/clips.check" || fail "self-test: the clips read as [$(result "$evidence" clips.check)]"
  grep -q '^card [0-9]*: Loopback ' <<<"$(result "$evidence" loopback.cards)" || fail 'self-test: the loopback card was not read'
  [[ "$(timing_json "$(result "$evidence" journal.lines)")" == "$timing" ]] || fail 'self-test: the journal was not read'
  printf 'c-follow self-test RAN: the Pi-side identity, event log, issue, whoami, clips, loopback and journal reads, run against fakes, give the evidence the checks read, and the token reaches no argument and no evidence\n'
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
      [[ -z "$clips_dir" ]] || fail "a second clip directory: $1"
      clips_dir=$1
      shift
      ;;
  esac
done

if [[ "$self_test" == true ]]; then
  for command in awk bash cat chmod grep jq mktemp python3 sed sort tar; do
    command -v "$command" >/dev/null || fail "self-test requires $command"
  done
  run_self_test
  exit
fi

[[ -n "$clips_dir" ]] || fail 'name the clip directory on the Pi (see --help)'
[[ "$clips_dir" == /* && "$clips_dir" != *$'\t'* && "$clips_dir" != *$'\n'* ]] \
  || fail "the clip directory must be an absolute path on the Pi with no tab or line break: $clips_dir"
[[ -z "$run_id" || "$host" == "$PI_HOST" ]] \
  || fail "--run starts the builds on $PI_HOST (branch-run.sh reads PI_HOST), not on --host $host"
[[ "$dispatch_url" == https://* ]] || fail "no Dispatch URL (concierge.dispatch_url) in $script_dir/files/ghost-wispr.yaml"
for command in awk curl date grep jq mktemp paste sed sort ssh tar tee; do
  command -v "$command" >/dev/null || fail "missing required command: $command"
done
readonly remote="ghost-wispr@$host"
readonly unit_url="https://$host"
log_file=${log_file:-accept-practices-$(date -u +%Y%m%dT%H%M%SZ).log}
: >"$log_file" || fail "cannot write $log_file"
declare -A meeting_of=() sessions_of=()
manifest=
issue=
baseline=
actor_at_start=
actor=
setup_problem='the setup did not finish'
main_problem='the main meeting did not run'
follow_problem='the follow meeting did not run'
notes_problem=
meeting_detail=
main_detail=
main_json=
follow_json=
follow_window=
window_json=
control_window=
control_meeting=
control_reason='not run: give --run RUN_ID, so that the driver starts that run'"'"'s cfollowcontrol build (branch-run.sh RUN_ID --build cfollowcontrol) and runs the control on it first'
journal_text=
timing=
dropped=0
control_json='[]'
voice_json=
events_json=
events_read=
reads_json='{}'
whoami_json=
waited=
clip_start=
clip_end=
overall=0

run_live 2>&1 | tee -- "$log_file"
status=${PIPESTATUS[0]}
printf 'The run'"'"'s output is in %s.\n' "$log_file" | tee -a -- "$log_file"
exit "$status"
