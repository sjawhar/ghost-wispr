#!/usr/bin/env bash
# shellcheck disable=SC2329 # The checks run by name, through check and expect.
# Exercise the acceptance of Ghost Wispr's follow-up of a meeting's action items (spec R10, check
# c-decisions) from an operator machine on the tailnet: play a scripted meeting into the Pi's
# loopback microphone (or take a meeting already recorded), read what the follow-up wrote in the
# Pi's database, its journal and Dispatch, have people answer the absent owner's and the outside
# promise's contact's asks, merge a second session in which the owner moves a date, and check each
# round.
set -uo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
# The office Pi's deployment settings (PI_HOST); GHOST_WISPR_PI_ENV names another file, as the
# tests do.
pi_env=${GHOST_WISPR_PI_ENV:-$script_dir/files/pi.env}
# shellcheck source=files/pi.env
source "$pi_env" || { printf 'cannot read the Pi deployment settings in %s\n' "$pi_env" >&2; exit 1; }
host=${GHOST_WISPR_HOST:-$PI_HOST}
self_test=false
control=false
given_meeting=
recording=
second=
new_date=
writes_meeting=
leave_out_file=
log_file=
issue_key=SANDBOX-1
tracked_key=
owner=
absent=
contact=
organizer=
outside=
readonly deploy_dir=/opt/ghost-wispr
# The loopback's device 1, whose sound comes out of device 0, which a build run with
# GHOST_WISPR_MIC_DEVICE=Loopback captures (docs/pi-setup.md, "Inject speech for acceptance").
readonly injection_device=plughw:CARD=Loopback,DEV=1
# R10: the follow-up writes within 15 minutes of each notes version, and of an answer.
readonly bound_seconds=900
# The follow-up runs a pass every minute; a pass with nothing to do leaves no mark.
readonly pass_seconds=60
readonly poll_seconds=15
readonly play_poll_seconds=2
# A meeting closes 10 minutes after its last segment and its notes wait for each refinement.
readonly version_attempts=180
# The follow-up is awaited past its bound, so that a late write is measured late rather than not
# seen.
readonly follow_attempts=80
# A person answers the ask: an hour.
readonly answer_attempts=240
readonly email_pattern='^[^@[:space:]]+@[^@[:space:]]+$'
readonly key_pattern='^[A-Z][A-Z0-9]*-[0-9]+$'

usage() {
  cat <<EOF
Usage: deploy/pi/accept-followup.sh [--host HOST] [--log FILE] [--issue KEY] --tracked KEY
         --owner EMAIL --absent EMAIL --contact EMAIL --organizer EMAIL --outside NAME
         [--control] [--second RECORDING --new-date YYYY-MM-DD] RECORDING
       deploy/pi/accept-followup.sh [the same flags] --meeting ID
       deploy/pi/accept-followup.sh [--host HOST] --follow-up-writes MEETING_ID
       deploy/pi/accept-followup.sh --leave-out IDS_FILE
       deploy/pi/accept-followup.sh --self-test

The acceptance of check c-decisions: Ghost Wispr's follow-up of the action items nobody filed in a
meeting (spec R10). Run it from a tailnet member with curl, jq, ssh to ghost-wispr@HOST and
Dispatch's CLI signed in as you (dispatch api; the driver sends GET routes only), outside meetings.

Before the run:

  1. Start a branch build on the Pi with the voice on, the loopback microphone and the follow-up's
     issue for meetings that name none, and load the loopback there (sudo modprobe snd-aloop):

       deploy/pi/branch-run.sh RUN_ID --env GHOST_WISPR_MIC_DEVICE=Loopback \\
         --env GHOST_WISPR_VOICE_ENABLED=true --env GHOST_WISPR_MEETINGS_FOLLOW_UP_ISSUE=INFRA-9530

  2. Choose a sandbox issue for the meeting (--issue, default $issue_key) and an existing sandbox
     issue that tracks one item (--tracked). Choose four people, each by the email Dispatch's
     people directory lists: --organizer, whose voice says the first "Wispr" and opens the meeting;
     --owner, who accepts items in the wrap-up; --absent, who is named but not in the room; and
     --contact, the Theorem person who deals with an outside company. --outside is the name of
     that company's person. Each name the recording says must match one person only in Dispatch's
     directory, as Ghost Wispr matches names: a part of the person's name or email.

  3. Record RECORDING, a WAV file on the Pi, of an invented meeting that holds, in this order:
       - the organizer says "Wispr", which opens the meeting;
       - "Wispr, this meeting is about KEY";
       - one decision whose sentence names KEY, which no other sentence does: "We propose that
         KEY moves night deliveries to the north dock";
       - an item the organizer takes with a date; after the wrap-up settles it, "Wispr, file
         these", so Wispr files it on request in the meeting;
       - an item the owner accepts in the wrap-up, with a date some weeks out, which nobody files;
       - an item for the absent person, whom the room names as its owner;
       - an item whose sentence says the --tracked key, accepted by the owner in the wrap-up;
       - a promise of the outside person, with the contact named as the Theorem person who deals
         with them;
       - an item nobody takes;
       - an item the owner accepts with today's date, today as the office tells it (its time zone,
         meetings.time_zone, below);
       - "Wispr, wrap up", in which the owner says "Yes" with each date asked for.
     No other item's sentence says an issue key.

  4. For round 3, record a short --second WAV on the Pi with no "Wispr" in it: the owner gives a
     new date for the item they accepted some weeks out, and the room turns the decision about
     KEY from proposed to decided. --new-date is the date the owner gives there.

The run:

  Setup: the unit records nothing, holds no open meeting and is not paused; the loopback and the
  recordings are on the Pi; Dispatch's people directory lists each email. The driver plays
  RECORDING into the loopback ($injection_device), waits for the meeting it opens, and ends the
  session that records once the recording ends. The meeting closes at its wrap-up, or 10 minutes
  after its last segment. It reads the office's time zone on the Pi as the unit takes it:
  GHOST_WISPR_MEETINGS_TIME_ZONE in the running unit's environment, else meetings.time_zone in the
  unit's settings (the local settings file, then its config), else America/Los_Angeles. The texts
  name the meeting by the day of its start in that zone (DATE below), and the item due today is
  due that day: for a meeting late on a Pacific evening, the UTC date before its start's.

  Round 1: the driver waits for the first notes version and for the follow-up to handle it, then
  reads the Pi's database read-only (python3's sqlite3: meeting_items, meeting_follow_ups,
  meeting_follow_up_runs, and the Pi's Dispatch identity in app_state), its journal (ssh), and
  Dispatch: the issues under KEY, KEY's and the --tracked issue's comments and asks, and each
  issue, comment and ask the follow-up's table names. A write of the follow-up is one whose text
  carries the meeting's notes link, https://HOST/api/meetings/ID. A check that says no other write
  is there is UNKNOWN while any issue it names could not be read: its body, comments and asks. It
  checks that:
    - the item filed on request (an issue under KEY made between the meeting's start and its
      first notes) gets no second issue;
    - each issue that carries the link is in the follow-up's table, once per item, under KEY;
    - the owner's wrap-up item has one issue under KEY, naming the owner, with no assignee, no
      route and its date;
    - the absent person has one ask, with the options "Yes, it's mine" and "Not mine", and no
      issue names them yet;
    - the tracked item has one comment on the --tracked issue, and is filed as it;
    - the contact has an ask about the outside person's promise;
    - the organizer has exactly one ask, listing the item nobody took;
    - KEY has one comment that holds the decisions about KEY as the notes write them, the notes'
      link and the attribution, and no other line;
    - the item due on the meeting's day has a "done?" ask on its issue, asked of its owner, and no
      other item has one;
    - every write's author is the Pi's own session (its Dispatch identity, voice_envoy_session_id);
    - every text ends with "The meeting's notes: LINK" and "written by Ghost Wispr from the
      meeting of DATE";
    - every write came within 15 minutes of the journal's "made a meeting's notes" for version 1,
      by the times the table holds, and so did the journal's "followed up a meeting's notes".

  Round 2: the driver prints the absent person's ask. Open it as that person, choose "Yes, it's
  mine" and write a date as YYYY-MM-DD in the answer: the driver cannot answer for a person. It
  polls the ask for up to an hour, then checks that within 15 minutes of the answer one issue, and
  only one, names the absent person, with that date as its due_date.

  Contact round: then the driver prints the contact's ask, about the outside person's promise.
  Answer it the same way, as the contact: "Yes, it's mine" and a date. Within 15 minutes of the
  answer one issue, and only one, must file the promise under KEY, titled as the item, saying
  "Promised by OUTSIDE, outside Theorem; CONTACT, who deals with them, said yes to tracking it in
  answer to Ghost Wispr's ask." (OUTSIDE and CONTACT as the notes name them), with that date as
  its due_date, no assignee and no route.

  --control: in place of round 2 and the contact round, the verification's negative controls. The
  absent person answers their ask "Not mine", then the contact answers theirs "Not mine". For
  each, the driver waits for the pass that reads the answer (the table's answer turns not_mine,
  and the meeting is followed up again) and for a second pass, timed by the clock as 60 s more;
  then no issue may name or be assigned to that person, and the item has no filed key.

  Round 3 (with --second): the driver starts a session, plays the second recording into it, ends
  it, merges it into the meeting (POST /api/sessions/merge) and waits for the next notes version
  and its follow-up. Then the owner's issue from round 1 carries --new-date, changed by the Pi's
  session; no issue was filed after the new version; and KEY's decisions comment was edited to
  the new decisions, by the Pi's session, not posted again; within 15 minutes of that version.

Each check prints PASS, FAILED, or UNKNOWN when it could not read what it looks for. A run answers
each ask either yes or "Not mine", so run the driver twice, each on a meeting of its own: once
plainly (round 1, round 2, the contact round, round 3), and once with --control (round 1, the
absent person's "Not mine", the contact's "Not mine", round 3). --meeting ID reruns on a meeting
whose asks are still open.

--meeting ID   use meeting ID, already recorded, instead of playing RECORDING.
--issue KEY    the issue the meeting names (default $issue_key).
--log FILE     keep the run's output in FILE (default accept-followup-<UTC time>.log here).
--self-test    run every check against planted fixtures, with no network and no Pi.

For c-follow, which lists the Pi's Dispatch writes after a test meeting and must leave out exactly
the follow-up's: --follow-up-writes MEETING_ID prints, one DISPATCH_ID<TAB>KIND<TAB>TARGET line
each, the writes the Pi's meeting_follow_ups table records for that meeting with a Dispatch id
(read-only on the Pi), and exits 2, printing nothing, when the database, the table or the meeting
cannot be read. --leave-out IDS_FILE copies standard input without the lines whose first
tab-separated field is an id in IDS_FILE's first column (an issue key in any case):
  accept-followup.sh --follow-up-writes ID >ids && accept-followup.sh --leave-out ids <pi-writes
EOF
}

fail() {
  printf 'follow-up acceptance: %s\n' "$*" >&2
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

blank() {
  [[ -z "${1//[[:space:]]/}" ]]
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

# ---- the checks ----

# The evidence of a round, one JSON document, which every check reads:
#   run       the run's settings: key, tracked, owner, absent, contact, organizer, outside, link
#             (https://HOST/api/meetings/ID), date (the day of the meeting's start in the office's
#             time zone, which its texts name and its items due today are due), zone, read_at
#             (when the evidence was read); answer, the absent person's or the contact's answer
#             (their rounds); before and new_date (round 3)
#   meeting   GET /api/meetings/ID on the unit
#   journal   the journal's lines of the meeting, each a JSON object; null when unread
#   db        the Pi's database: pi_session, and the meeting's items, follow_ups and runs; null
#             when unread
#   people    Dispatch's people directory
#   children  the keys of KEY's child issues made since the meeting's start; null when unread
#   issues    each issue read, by key, with its spec (the body's Markdown), comments, asks and
#             events beside it; null for an issue that could not be read
#   comments  the follow-up's comments, by id, each with its history
#   asks      the follow-up's asks, by id
read -r -d '' jq_defs <<'EOF'
def pass(r): {status: 0, reason: r};
def failed(r): {status: 1, reason: r};
def unknown(r): {status: 2, reason: r};
def lc: ascii_downcase;
def ep: if type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T") then (sub("\\.[0-9]+"; "") | try fromdateiso8601 catch null) else null end;
def norm: lc | gsub("[^a-z0-9]+"; " ") | gsub("^ +| +$"; "");
def text_lines: split("\n") | map(gsub("^\\s+|\\s+$"; "")) | map(select(length > 0));
def quoted: map("\"" + . + "\"") | join(", ");
def none_if_empty: if . == "" then "none" else . end;
def actor_text: if type == "object" then "\(.kind // "an actor") \(.id // "")" elif type == "string" then . else "no actor" end;
def by_pi($pi): $pi != "" and ((type == "object" and .kind == "session" and .id == $pi) or (type == "string" and . == $pi));
def parent_key: .parent | if type == "object" then (.key // null) else . end;
def day: if type == "string" then .[0:10] else "" end;
def person($email): [.people[]? | select((.email // "" | lc) == ($email | lc))][0];
# names(TEXT; EMAIL): TEXT names the person EMAIL as Ghost Wispr's People match does: TEXT, in
# lower case, is a part of the person's name or email (of the email's local part, for a person
# with no name).
def names($q; $email):
  ($q // "" | lc | gsub("^\\s+|\\s+$"; "")) as $t
  | person($email) as $p
  | if $t == "" or $p == null then false
    else ($p.email // "" | lc) as $m
      | if ($p.name // "") == "" then (($m | split("@")[0] | contains($t)) or $m == $t)
        else (($p.name | lc | contains($t)) or ($m | contains($t))) end
    end;
def attribution($e): ["The meeting's notes: \($e.run.link)", "written by Ghost Wispr from the meeting of \($e.run.date)"];
def attributed($e): text_lines | .[-2:] == attribution($e);
def owner_named($owner): contains("Owner: \($owner),");
def options_text: [.options[]?.label] | tojson;
def two_options: [.options[]?.label] == ["Yes, it's mine", "Not mine"];
def actions: .meeting.generation as $g | [.db.items[]? | select(.kind == "action" and .generation == $g)];
def rows($kind): [.db.follow_ups[]? | select(.kind == $kind)];
def issue_rows($id): [.db.follow_ups[]? | select(.kind == "issue" and .item_id == $id)];
def journal_at($message; $v): .meeting.id as $id
  | [.journal[]? | select(.message == $message and .meeting_id == $id and ((.notes_version | tostring) == ($v | tostring))) | .timestamp | ep | select(. != null)] | min;
def fu_issues: . as $e | [.issues // {} | .[] | select(type == "object" and .key != $e.run.key and .key != $e.run.tracked and ((.spec // "") | contains($e.run.link)))];
def fu_comments: . as $e | [.issues // {} | to_entries[] | .key as $k | (.value.comments? // [])[] | select((.body // "") | contains($e.run.link)) | . + {on: $k}];
def fu_asks: . as $e | [.issues // {} | to_entries[] | .key as $k | (.value.asks? // [])[] | select((.question // "") | contains($e.run.link)) | . + {on: $k}];
def item_list: if length > 0 then ": " + (map(.text) | join("; ")) else "" end;
def owner_items: . as $e | [actions[] | select(.settled_at != "" and (.due_from_answer // 0) == 0 and .due != $e.run.date
  and ((.text | lc | contains($e.run.tracked | lc)) | not) and (.owner as $o | $e | names($o; $e.run.owner)))];
def absent_items: . as $e | [actions[] | select(.owner as $o | $e | names($o; $e.run.absent))];
def tracked_items: . as $e | [actions[] | select(.text | lc | contains($e.run.tracked | lc))];
def contact_items: . as $e | [actions[]
  | select((.owner // "" | lc) as $o | ($e.run.outside | lc) as $x | $o != "" and (($x | contains($o)) or ($o | contains($x))))
  | select(.contact as $c | $e | names($c; $e.run.contact))];
def unowned_items: [actions[] | select((.owner // "") == "")];
def today_items: . as $e | [actions[] | select(.settled_at != "" and .due == $e.run.date)];
# unread_issues: what the evidence names but could not read: an issue under KEY, an issue or target
# the follow-up's table names, KEY or the tracked issue; or an issue's body, comments or asks. A
# write there could be the copy or the filing a check says is absent.
def unread_issues: . as $e
  | (if (.children | type) != "array" then ["the issues under \(.run.key)"] else [] end)
  + [([$e.run.key, $e.run.tracked] + ($e.children // []) + [$e.db.follow_ups[]? | (if .kind == "issue" then .dispatch_id else empty end), .target])
     | map(select(type == "string" and test("^[A-Z][A-Z0-9]*-[0-9]+$"))) | unique[] as $k
     | $e.issues[$k] as $i
     | if ($i | type) != "object" then $k
       elif $k != $e.run.key and $k != $e.run.tracked and ($i.spec | type) != "string" then "\($k)'s body"
       elif ($i.comments | type) != "array" then "\($k)'s comments"
       elif ($i.asks | type) != "array" then "\($k)'s asks"
       else empty end];
# decisions_want: the lines of the decisions comment on KEY as the notes give them; null when no
# decision of the notes names KEY.
def decisions_want: . as $e
  | ("\\b" + $e.run.key + "\\b") as $re
  | [.meeting.notes.decisions[]? | select((.text // "") | test($re))] as $d
  | if ($d | length) == 0 then null
    else ["Decisions about \($e.run.key) in the meeting of \($e.run.date), as Ghost Wispr's notes write them:"]
      + [$d[] | "- \(.status // "" | (.[0:1] | ascii_upcase) + .[1:]): \(.text | gsub("^\\s+|\\s+$"; ""))"]
      + attribution($e) end;
def line_diff($got; $want):
  [$got[] | . as $l | select($want | any(.[]; . == $l) | not)] as $extra
  | [$want[] | . as $l | select($got | any(.[]; . == $l) | not)] as $missing
  | [if ($extra | length) > 0 then "it has lines the notes do not give: \($extra | quoted)" else empty end,
     if ($missing | length) > 0 then "it lacks \($missing | quoted)" else empty end]
  | if length == 0 then "its lines are out of order" else join("; ") end;
# summary: what round 3 compares with, from the evidence of the round before it.
def summary: . as $e
  | owner_items as $w
  | ([rows("decisions_comment")[] | select(.target == $e.run.key)][0].dispatch_id // "") as $c
  | {fu_issue_keys: ([fu_issues[].key] | sort),
     owner_issue: (if ($w | length) == 1 then (issue_rows($w[0].id)[0].dispatch_id // "") else "" end),
     owner_due: (if ($w | length) == 1 then $w[0].due else "" end),
     decisions_comment: $c,
     decisions_body: (if $c == "" then "" else ($e.comments[$c].body // "") end),
     generation: .meeting.generation, notes_version: .meeting.notes_version};
EOF

# verdict EVIDENCE PROGRAM [ENUMERATING]: run a check's jq PROGRAM, which gives {status, reason}, on
# EVIDENCE. With ENUMERATING true, the check says no other write is there, so a PASS needs every
# issue the evidence names read (unread_issues); else it is UNKNOWN.
read -r -d '' verdict_head <<'EOF'
. as $evidence
| [if (.db | type) != "object" then unknown("the Pi's database could not be read")
 elif (.meeting | type) != "object" then unknown("the meeting could not be read")
 elif (.run.date // "") == "" then unknown("the meeting's day in the office's time zone (meetings.time_zone) could not be read")
 else (
EOF
read -r -d '' verdict_tail <<'EOF'
) end] | (if length == 1 then .[0] else unknown("the check gave \(length) answers") end)
| if $enumerating and .status == 0 then ($evidence | unread_issues) as $u
    | if ($u | length) > 0 then unknown("\($u | join(", ")) could not be read, so a write there cannot be seen (of what was read: \(.reason))") else . end
  else . end
| "\(.status)\t\(.reason | tostring | gsub("[\n\t]"; " "))"
EOF
verdict() {
  local out status
  out=$(jq -r --argjson bound "$bound_seconds" --argjson pass "$pass_seconds" --argjson enumerating "${3:-false}" \
    "$jq_defs $verdict_head $2 $verdict_tail" <<<"$1" 2>&1)
  status=${out%%$'\t'*}
  if [[ "$out" != *$'\t'* || ! "$status" =~ ^[012]$ ]]; then
    reason="the evidence could not be read: $(one_line "${out:-nothing}")"
    return 2
  fi
  reason=${out#*$'\t'}
  return "$status"
}

read -r -d '' prog_on_request <<'EOF'
. as $e
| journal_at("made a meeting's notes"; 1) as $t0
| (.meeting.start_at | ep) as $start
| if (.journal | type) != "array" then unknown("the Pi's journal could not be read, so an issue filed in the meeting cannot be told from one the follow-up filed")
  elif $t0 == null then unknown("no journal line \"made a meeting's notes\" times notes version 1, so an issue filed in the meeting cannot be told from one the follow-up filed")
  elif $start == null then unknown("the meeting's start could not be read")
  elif (.children | type) != "array" then unknown("the issues under \(.run.key) could not be read")
  else
    [.children[] as $k | $e.issues[$k] | select(type == "object") | select((.created_at | ep) as $c | $c != null and $c >= $start and $c < $t0)] as $asked
    | if ($asked | length) == 0 then unknown("no issue under \(.run.key) was made between the meeting's start and its first notes, so none was filed on request: the recording must ask \"Wispr, file these\"")
      else
        ([$asked[] as $a | fu_issues[] | select(.key != $a.key and (.title | norm) == ($a.title | norm)) | "\(.key) repeats \($a.key) (\($a.title))"]
         + [$asked[] as $a | $e.db.items[]? | select(.kind == "action" and (.filed_key == $a.key or (.text | norm) == ($a.title | norm))) | .id as $id
            | $e.db.follow_ups[]? | select(.item_id == $id and (.kind == "issue" or .kind == "item_comment"))
            | "the follow-up wrote \(.kind) \(.dispatch_id) for item \($id), which \($a.key) tracks"]) as $dups
        | if ($dups | length) > 0 then failed($dups | unique | join("; "))
          else pass("\([$asked[] | "\(.key) (\(.title))"] | join(", ")) was filed on request in the meeting, and the follow-up filed nothing more for it") end
      end
  end
EOF
check_on_request() {
  verdict "$1" "$prog_on_request" true
}

read -r -d '' prog_issue_set <<'EOF'
. as $e
| [fu_issues[] | .key] as $fu
| rows("issue") as $r
| [$r[] | .dispatch_id] as $tbl
| if (.children | type) != "array" then unknown("the issues under \(.run.key) could not be read")
  elif ($fu | length) == 0 and ($tbl | length) == 0 then unknown("no issue carries the meeting's link and the follow-up's table holds none, so whether each item is filed once cannot be seen")
  else
    ([$fu[] | . as $k | select($tbl | any(.[]; . == $k) | not) | "\(.) carries the meeting's link, and the follow-up's table holds no issue \(.)"]
     + [$r[] | select(.target != $e.run.key) | "the table files \(.dispatch_id) under \(.target), not \($e.run.key)"]
     + [$r[] | $e.issues[.dispatch_id] | select(type == "object") | select(parent_key != $e.run.key) | "\(.key) is under \(parent_key // "no issue"), not \($e.run.key)"]
     + [$r | group_by(.item_id)[] | select(length > 1) | "item \(.[0].item_id) has \(length) issues: \(map(.dispatch_id) | join(", "))"]) as $p
    | [$r[] | select(($e.issues[.dispatch_id] | type) != "object") | .dispatch_id] as $unread
    | if ($p | length) > 0 then failed($p | join("; "))
      elif ($unread | length) > 0 then unknown("the table's issues \($unread | join(", ")) could not be read")
      else pass("\($fu | length) issues carry the meeting's link, each in the follow-up's table once and under \($e.run.key): \($fu | sort | join(", "))") end
  end
EOF
check_issue_set() {
  verdict "$1" "$prog_issue_set" true
}

read -r -d '' prog_owner_issue <<'EOF'
. as $e
| owner_items as $items
| if ($items | length) != 1 then unknown("\($items | length) settled items owned by \(.run.owner), not due on the meeting's day and not naming \(.run.tracked)\($items | item_list); the recording needs one, accepted in the wrap-up")
  else $items[0] as $w
  | issue_rows($w.id) as $r
  | if ($r | length) == 0 then failed("the follow-up filed no issue for \"\($w.text)\" (item \($w.id))")
    elif ($r | length) > 1 then failed("the follow-up filed \($r | length) issues for \"\($w.text)\": \([$r[].dispatch_id] | join(", "))")
    else $e.issues[$r[0].dispatch_id] as $i
    | if ($i | type) != "object" then unknown("issue \($r[0].dispatch_id) could not be read")
      elif ($i | has("assignee") and has("route")) | not then unknown("Dispatch's read of \($i.key) gives no assignee or no route")
      elif ($i.spec | type) != "string" then unknown("the body of \($i.key) could not be read")
      else [fu_issues[] | select((.title | norm) == ($w.text | norm)) | .key] as $same
      | ([if $same != [$i.key] then "\($same | length) issues titled as the item carry the meeting's link: \($same | join(", ") | none_if_empty)" else empty end,
          if ($i | parent_key) != $e.run.key then "it is under \($i | parent_key // "no issue"), not \($e.run.key)" else empty end,
          if $i.assignee != null then "it is assigned to \($i.assignee | if type == "object" then (.email // .id // tostring) else tostring end)" else empty end,
          if $i.route != null then "it is routed to \($i.route | tostring)" else empty end,
          if ($i.due_date | day) == "" then "it has no due_date" elif ($i.due_date | day) != $w.due then "its due_date is \($i.due_date | day), the item's date \($w.due)" else empty end,
          if ($i.spec | owner_named($w.owner)) | not then "its body does not name the owner (\"Owner: \($w.owner), ...\")" else empty end]) as $p
      | if ($p | length) > 0 then failed("\($i.key): \($p | join("; "))")
        else pass("\($i.key) under \($e.run.key), titled \"\($i.title)\", due \($i.due_date | day), with no assignee and no route, its body naming the owner \($w.owner)") end
      end
    end
  end
EOF
check_owner_issue() {
  verdict "$1" "$prog_owner_issue" true
}

read -r -d '' prog_absent_ask <<'EOF'
. as $e
| absent_items as $items
| if ($items | length) != 1 then unknown("\($items | length) action items have an owner who names \(.run.absent)\($items | item_list); the recording needs one, for the absent person")
  else $items[0] as $a
  | [rows("owner_ask")[] | select(.item_id == $a.id)] as $r
  | [$r[] | select(.asked_of == ($e.run.absent | lc))] as $mine
  | if ($mine | length) != 1 then failed("the follow-up's asks about \"\($a.text)\" went to \([$r[].asked_of] | join(", ") | none_if_empty), not once to \($e.run.absent)")
    else $e.asks[$mine[0].dispatch_id] as $k
    | if ($k | type) != "object" then unknown("ask \($mine[0].dispatch_id) could not be read")
      elif (.issues[.run.key].asks? | type) != "array" then unknown("the asks on \(.run.key) could not be read")
      else
        ([if ($k.asked_of // "" | lc) != ($e.run.absent | lc) then "Dispatch asks it of \($k.asked_of // "nobody")" else empty end,
          if ($k.question // "" | startswith("Ghost Wispr's notes of the meeting of \($e.run.date) list an action item for you: \($a.text)")) | not then "it does not open as the owner's ask: \"\($k.question // "" | text_lines | .[0] // "")\"" else empty end,
          if ($k | two_options) | not then "its options are \($k | options_text)" else empty end,
          ([fu_asks[] | select((.asked_of // "" | lc) == ($e.run.absent | lc))] | if length != 1 then "\(length) asks that carry the meeting's link are asked of \($e.run.absent)" else empty end),
          ([issue_rows($a.id)[] | .dispatch_id] | if length > 0 then "the follow-up filed \(join(", ")) for it before any yes" else empty end),
          ([fu_issues[] | select(.spec | owner_named($a.owner)) | .key] | if length > 0 then "\(join(", ")) names \($a.owner) as its owner before any yes" else empty end),
          ([$e.issues[] | select(type == "object" and (.assignee // "" | tostring | lc) == ($e.run.absent | lc)) | .key] | if length > 0 then "\(join(", ")) is assigned to \($e.run.absent)" else empty end)]) as $p
        | if ($p | length) > 0 then failed("ask \($k.id): \($p | join("; "))")
          else pass("ask \($k.id) on \($k.issue_key // $mine[0].target) asks \($e.run.absent) whether \"\($a.text)\" is theirs and by when, with the two options, and no issue names them") end
      end
    end
  end
EOF
check_absent_ask() {
  verdict "$1" "$prog_absent_ask" true
}

read -r -d '' prog_tracked_comment <<'EOF'
. as $e
| tracked_items as $items
| if ($items | length) != 1 then unknown("\($items | length) action items name \(.run.tracked)\($items | item_list); the recording needs one")
  elif (.issues[.run.tracked].comments? | type) != "array" then unknown("the comments on \(.run.tracked) could not be read")
  else $items[0] as $t
  | [fu_comments[] | select(.on == $e.run.tracked)] as $c
  | [rows("item_comment")[] | select(.item_id == $t.id)] as $r
  | if ($c | length) != 1 then failed("\($c | length) comments on \($e.run.tracked) carry the meeting's link, not one")
    else
      ([if ($c[0].body | startswith("From the meeting of \($e.run.date), an action item this issue tracks: \($t.text)")) | not then "it does not open as an item comment: \"\($c[0].body | text_lines | .[0] // "")\"" else empty end,
        if ($c[0].body | owner_named($t.owner)) | not then "it does not name the owner (\"Owner: \($t.owner), ...\")" else empty end,
        if $t.due != "" and (($c[0].body | contains("Due: \($t.due).")) | not) then "it does not give the date (\"Due: \($t.due).\")" else empty end,
        if [$r[] | select(.target == $e.run.tracked) | .dispatch_id] != [$c[0].id] then "the table's item comment is \([$r[] | "\(.dispatch_id) on \(.target)"] | join(", ") | none_if_empty), not \($c[0].id)" else empty end,
        if $t.filed_key != $e.run.tracked then "the item is filed as \($t.filed_key | none_if_empty), not \($e.run.tracked)" else empty end,
        ([issue_rows($t.id)[] | .dispatch_id] | if length > 0 then "the follow-up also filed \(join(", ")) for it" else empty end)]) as $p
      | if ($p | length) > 0 then failed("comment \($c[0].id): \($p | join("; "))")
        else pass("comment \($c[0].id) on \($e.run.tracked) gives \"\($t.text)\", its owner \($t.owner) and its date, and the item is filed as \($e.run.tracked)") end
    end
  end
EOF
check_tracked_comment() {
  verdict "$1" "$prog_tracked_comment"
}

read -r -d '' prog_contact_ask <<'EOF'
. as $e
| contact_items as $items
| if ($items | length) != 1 then unknown("\($items | length) action items are promised by \(.run.outside) with a contact who names \(.run.contact)\($items | item_list); the recording needs one")
  else $items[0] as $c
  | [rows("owner_ask")[] | select(.item_id == $c.id)] as $r
  | [$r[] | select(.asked_of == ($e.run.contact | lc))] as $mine
  | if ($mine | length) != 1 then failed("the follow-up's asks about \"\($c.text)\" went to \([$r[].asked_of] | join(", ") | none_if_empty), not once to \($e.run.contact)")
    else $e.asks[$mine[0].dispatch_id] as $k
    | if ($k | type) != "object" then unknown("ask \($mine[0].dispatch_id) could not be read")
      else
        ([if ($k.asked_of // "" | lc) != ($e.run.contact | lc) then "Dispatch asks it of \($k.asked_of // "nobody")" else empty end,
          if ($k.question // "" | startswith("Ghost Wispr's notes of the meeting of \($e.run.date) list a promise from \($c.owner), outside Theorem, and name you as the Theorem person who deals with them: \($c.text)")) | not then "it does not open as the contact's ask: \"\($k.question // "" | text_lines | .[0] // "")\"" else empty end,
          if ($k | two_options) | not then "its options are \($k | options_text)" else empty end]) as $p
        | if ($p | length) > 0 then failed("ask \($k.id): \($p | join("; "))")
          else pass("ask \($k.id) asks \($e.run.contact) to track \($c.owner)'s promise \"\($c.text)\", and by when") end
      end
    end
  end
EOF
check_contact_ask() {
  verdict "$1" "$prog_contact_ask"
}

read -r -d '' prog_organizer_ask <<'EOF'
. as $e
| unowned_items as $n
| if ($n | length) == 0 then unknown("no action item of the notes is without an owner; the recording needs one nobody takes")
  elif ([.issues[] | select(type == "object") | .asks? | type] | any(.[]; . != "array")) or (.issues[.run.key] | type) != "object" then unknown("the asks of an issue the follow-up writes on could not be read")
  else [fu_asks[] | select((.asked_of // "" | lc) == ($e.run.organizer | lc))] as $k
  | if ($k | length) != 1 then failed("\($k | length) asks that carry the meeting's link are asked of \($e.run.organizer)\(if ($k | length) > 1 then ": " + ([$k[] | "\(.id) on \(.on)"] | join(", ")) else "" end), not one")
    else $k[0] as $a | ($a.question | text_lines) as $lines
    | ([if ($a.question | startswith("Ghost Wispr's notes of the meeting of \($e.run.date) list action items nobody at Theorem has taken:")) | not then "it does not open as the organizer's ask: \"\($lines[0] // "")\"" else empty end,
        if ($a.options // [] | length) > 0 then "it offers options \($a | options_text)" else empty end,
        ($n[] | .text as $t | if ($lines | any(.[]; test("^[0-9]+\\. ") and (sub("^[0-9]+\\. "; "") | startswith($t)))) | not then "it does not list \"\($t)\"" else empty end),
        ([rows("organizer_ask")[] | .dispatch_id] | unique | if . != [$a.id] then "the table's organizer asks are \(join(", ") | none_if_empty), not \($a.id)" else empty end),
        ($n[] | .id as $id | if ([$e | rows("organizer_ask")[] | select(.item_id == $id)] | length) == 0 then "the table holds no organizer ask for item \($id)" else empty end)]) as $p
    | if ($p | length) > 0 then failed("ask \($a.id): \($p | join("; "))")
      else pass("ask \($a.id) on \($a.on) asks \($e.run.organizer), and only them, who takes \($n | length) item(s): \([$n[].text] | join("; "))") end
    end
  end
EOF
check_organizer_ask() {
  verdict "$1" "$prog_organizer_ask" true
}

read -r -d '' prog_decisions_comment <<'EOF'
. as $e
| decisions_want as $want
| if $want == null then unknown("no decision of the notes names \(.run.key), so the comment's decisions cannot be compared")
  elif (.issues[.run.key].comments? | type) != "array" then unknown("the comments on \(.run.key) could not be read")
  else [fu_comments[] | select(.on == $e.run.key)] as $c
  | if ($c | length) != 1 then failed("\($c | length) comments on \($e.run.key) carry the meeting's link, not one\(if ($c | length) > 1 then ": " + ([$c[].id] | join(", ")) else "" end)")
    else ($c[0].body | text_lines) as $got
    | [rows("decisions_comment")[] | select(.target == $e.run.key) | .dispatch_id] as $r
    | if $got != $want then failed("comment \($c[0].id): \(line_diff($got; $want))")
      elif $r != [$c[0].id] then failed("the table's decisions comment on \($e.run.key) is \($r | join(", ") | none_if_empty), not \($c[0].id)")
      else pass("comment \($c[0].id) holds the \($want | length - 3) decision(s) about \($e.run.key) as the notes write them, the notes' link and the attribution, and no other line") end
    end
  end
EOF
check_decisions_comment() {
  verdict "$1" "$prog_decisions_comment"
}

read -r -d '' prog_done_ask <<'EOF'
. as $e
| today_items as $items
| if ($items | length) != 1 then unknown("\($items | length) settled items are due on the meeting's day in the office's time zone, \(.run.date) (\(.run.zone // "the office's zone"))\($items | item_list); the recording needs one, accepted with that day's date")
  else $items[0] as $d
  | [.people[]? | select(.email as $m | $e | names($d.owner; $m))] as $who
  | if ($who | length) != 1 then unknown("\($who | length) people of Dispatch's directory match its owner \"\($d.owner)\"")
    else ($who[0].email | lc) as $owner
    | issue_rows($d.id) as $r
    | if ($r | length) != 1 then failed("\($r | length) issues filed for \"\($d.text)\", not one")
      elif ($e.issues[$r[0].dispatch_id].asks? | type) != "array" then unknown("the asks on \($r[0].dispatch_id) could not be read")
      else $r[0].dispatch_id as $k
      | [fu_asks[] | select((.question // "") | startswith("This action item from the meeting of \($e.run.date) was due "))] as $all
      | [$all[] | select(.on == $k and ((.question // "") | startswith("This action item from the meeting of \($e.run.date) was due \($d.due), and this issue is not done: \($d.text)")))] as $a
      | [$all[] | select(.on != $k) | "\(.id) on \(.on)"] as $others
      | if ($a | length) != 1 then failed("\($a | length) \"is it done?\" asks on \($k), not one")
        elif ($others | length) > 0 then failed("\"is it done?\" asks on items not due on the meeting's day, \($d.due): \($others | join(", "))")
        elif ($a[0].asked_of // "" | lc) != $owner then failed("the ask on \($k) is asked of \($a[0].asked_of // "nobody"), not its owner \($owner)")
        elif ($a[0].options // [] | length) > 0 then failed("the ask on \($k) offers options \($a[0] | options_text)")
        elif ([rows("done_ask")[] | select(.target == $k and .dispatch_id == $a[0].id)] | length) != 1 then failed("the table holds no done_ask \($a[0].id) on \($k)")
        else pass("ask \($a[0].id) on \($k) asks \($owner) whether \"\($d.text)\", due \($d.due), the meeting's day in the office's time zone, is done, and no other item is asked about") end
      end
    end
  end
EOF
check_done_ask() {
  verdict "$1" "$prog_done_ask" true
}

# writes: every read of each write of the follow-up the evidence holds, each {what, by, text}:
# those whose text carries the meeting's link, and each Dispatch object the follow-up's table
# names; a write read twice (in its issue's list and on its own) is checked in both reads.
read -r -d '' writes_def <<'EOF'
def writes: . as $e
  | [fu_issues[] | {what: .key, by: .created_by, text: .spec}]
    + [fu_comments[] | {what: "comment \(.id)", by: .author, text: .body}]
    + [fu_asks[] | {what: "ask \(.id)", by: .author, text: .question}]
    + [.db.follow_ups[]? | . as $r
       | if .kind == "issue" then ($e.issues[.dispatch_id] | if type == "object" then {what: .key, by: .created_by, text: .spec} else {what: $r.dispatch_id, unread: true} end)
         elif .kind == "item_comment" or .kind == "decisions_comment" then ($e.comments[.dispatch_id] | if type == "object" then {what: "comment \(.id)", by: .author, text: .body} else {what: "comment \($r.dispatch_id)", unread: true} end)
         else ($e.asks[.dispatch_id] | if type == "object" then {what: "ask \(.id)", by: .author, text: .question} else {what: "ask \($r.dispatch_id)", unread: true} end) end];
def write_count: [.[].what] | unique | length;
# unread_writes(f): the writes no read of which gives f.
def unread_writes(f): group_by(.what) | map(select(all(.[]; (.unread // false) or (f | not))) | .[0].what);
EOF

read -r -d '' prog_authors <<'EOF'
. as $e
| (.db.pi_session // "") as $pi
| writes as $w
| if $pi == "" then unknown("the Pi's Dispatch identity (voice_envoy_session_id in app_state) could not be read")
  elif ($w | length) == 0 then unknown("no write of the follow-up was read")
  else ([$w[] | select(.unread | not) | select(.by | by_pi($pi) | not) | "\(.what) by \(.by | actor_text)"] | unique) as $others
  | ($w | unread_writes(true)) as $unread
  | if ($others | length) > 0 then failed("written by another than the Pi's session \($pi): \($others | join("; "))")
    elif ($unread | length) > 0 then unknown("\($unread | join(", ")) could not be read")
    else pass("\($w | write_count) writes, each by the Pi's session \($pi)") end
  end
EOF
check_authors() {
  verdict "$1" "$writes_def $prog_authors" true
}

read -r -d '' prog_attribution <<'EOF'
. as $e
| writes as $w
| ([$w[] | select(.unread | not) | select(.text | type == "string") | select(.text | attributed($e) | not)
   | "\(.what) ends \(.text | text_lines | .[-2:] | quoted)"] | unique) as $bad
| ($w | unread_writes(.text | type == "string")) as $unread
| if ($w | length) == 0 then unknown("no write of the follow-up was read")
  elif ($bad | length) > 0 then failed("\($bad | join("; ")); each must end \(attribution($e) | quoted)")
  elif ($unread | length) > 0 then unknown("the text of \($unread | join(", ")) could not be read")
  else pass("\($w | write_count) texts, each ending with the notes' link and \"written by Ghost Wispr from the meeting of \($e.run.date)\"") end
EOF
check_attribution() {
  verdict "$1" "$writes_def $prog_attribution" true
}

read -r -d '' prog_round1_timing <<'EOF'
. as $e
| journal_at("made a meeting's notes"; 1) as $t0
| journal_at("followed up a meeting's notes"; 1) as $f
| if (.journal | type) != "array" then unknown("the Pi's journal could not be read, so the follow-up cannot be timed")
  elif $t0 == null then unknown("no journal line \"made a meeting's notes\" for notes version 1 was read, so the follow-up cannot be timed")
  elif (.db.follow_ups | length) == 0 then unknown("the follow-up's table holds no write for the meeting")
  else [.db.follow_ups[] | {what: "\(.kind) \(.dispatch_id)", at: (.written_at | ep)}] as $w
  | [$w[] | select(.at == null) | .what] as $untimed
  | ([$w[] | select(.at != null and .at - $t0 > $bound) | "\(.what) was written \(.at - $t0) s after the first notes version"]
     + (if $f == null then ["no journal line \"followed up a meeting's notes\" for version 1"]
        elif $f - $t0 > $bound then ["\"followed up a meeting's notes\" came \($f - $t0) s after the first notes version"] else [] end)) as $late
  | if ($late | length) > 0 then failed("\($late | join("; ")) (bound \($bound) s)")
    elif ($untimed | length) > 0 then unknown("the table gives no time for \($untimed | join(", "))")
    else pass("\($w | length) writes, the last \(([$w[].at] | max) - $t0) s after the first notes version, and \"followed up a meeting's notes\" \($f - $t0) s after it") end
  end
EOF
check_round1_timing() {
  verdict "$1" "$prog_round1_timing"
}

read -r -d '' prog_absent_issue <<'EOF'
. as $e
| .run.answer as $ans
| absent_items as $items
| if ($ans.date // "") == "" then unknown("no date was read from the absent person's answer")
  elif ($items | length) != 1 then unknown("\($items | length) action items have an owner who names \(.run.absent)\($items | item_list)")
  else $items[0] as $a
  | [fu_issues[] | select(.spec | owner_named($a.owner))] as $named
  | [issue_rows($a.id)[] | .dispatch_id] as $r
  | if ($named | length) == 0 then failed("no issue that carries the meeting's link names \($a.owner) as its owner\(if ($r | length) > 0 then " (the table files \($r | join(", ")))" else "" end)")
    elif ($named | length) > 1 then failed("\($named | length) issues name \($a.owner) as their owner: \([$named[].key] | join(", "))")
    else $named[0] as $i
    | ([if $r != [$i.key] then "the table files \($r | join(", ") | none_if_empty) for the item, not \($i.key)" else empty end,
        if ($i.due_date | day) != $ans.date then "its due_date is \($i.due_date | day | none_if_empty), the answer's date \($ans.date)" else empty end,
        if ($i | parent_key) != $e.run.key then "it is under \($i | parent_key // "no issue"), not \($e.run.key)" else empty end,
        if ($i | has("assignee") and has("route")) | not then "Dispatch's read gives no assignee or no route" else empty end,
        if $i.assignee != null then "it is assigned to \($i.assignee | tostring)" else empty end,
        if $i.route != null then "it is routed to \($i.route | tostring)" else empty end,
        if ($i.spec | contains("Owner: \($a.owner), who said yes to it in answer to Ghost Wispr's ask.")) | not then "its body does not say \($a.owner) said yes in answer to Ghost Wispr's ask" else empty end,
        if ($a.due_from_answer // 0) != 1 then "the item's date is not kept as its owner's answer (due_from_answer \($a.due_from_answer // 0))" else empty end]) as $p
    | if ($p | length) > 0 then failed("\($i.key): \($p | join("; "))")
      else pass("\($i.key) alone names \($a.owner), due \($ans.date) as the answer gave it, under \($e.run.key), with no assignee and no route") end
    end
  end
EOF
check_absent_issue() {
  verdict "$1" "$prog_absent_issue" true
}

# The answer rounds' checks, for the absent person's ask (who "absent") or the contact's ("contact").
read -r -d '' asked_def <<'EOF'
def asked_items: if who == "absent" then absent_items else contact_items end;
def asked_email: if who == "absent" then .run.absent else .run.contact end;
def asked_what: if who == "absent" then "action items have an owner who names \(.run.absent)" else "action items are promised by \(.run.outside) with a contact who names \(.run.contact)" end;
EOF

read -r -d '' prog_answer_bound <<'EOF'
. as $e
| (.run.answer.at | ep) as $at
| asked_items as $items
| if $at == null then unknown("the answer's time could not be read")
  elif ($items | length) != 1 then unknown("\($items | length) \(asked_what)")
  else [issue_rows($items[0].id)[] | .written_at | ep | select(. != null)] as $w
  | if ($w | length) == 0 then
      (((.run.read_at // $at) - $at) as $d | if $d > $bound then failed("no issue was filed \($d) s after the answer, past the bound of \($bound) s") else unknown("no issue yet, \($d) s after the answer, within the bound") end)
    elif ($w | min) - $at > $bound then failed("the issue was filed \(($w | min) - $at) s after the answer, past the bound of \($bound) s")
    else pass("the issue was filed \(($w | min) - $at) s after the answer") end
  end
EOF
check_answer_bound() {
  verdict "$1" "def who: \"absent\"; $asked_def $prog_answer_bound"
}
check_contact_bound() {
  verdict "$1" "def who: \"contact\"; $asked_def $prog_answer_bound"
}

read -r -d '' prog_not_mine_read <<'EOF'
. as $e
| asked_items as $items
| asked_email as $email
| if ($items | length) != 1 then unknown("\($items | length) \(asked_what)")
  else $items[0] as $a
  | [rows("owner_ask")[] | select(.item_id == $a.id and .asked_of == ($email | lc))] as $r
  | if ($r | length) != 1 then unknown("the table holds \($r | length) asks of \($email) about the item")
    elif $r[0].answer == "" then unknown("the follow-up has not read the answer yet")
    elif $r[0].answer != "not_mine" then failed("the follow-up read the answer \"\(.run.answer.selected // "")\" as \($r[0].answer)")
    else ($r[0].updated_at | ep) as $read
    | ([.db.runs[]? | .followed_at | ep | select(. != null)] | max) as $f
    | if $read == null or $f == null or $f < $read then unknown("the follow-up did not follow the meeting up again after it read the answer")
      elif (.run.read_at // 0) < $f + $pass then unknown("read \((.run.read_at // 0) - $f) s after the pass that read the answer; a second pass needs \($pass) s")
      else pass("the pass at \($r[0].updated_at) read \"Not mine\" and followed the meeting up again; the second pass is timed by the clock, \($pass) s on, as a pass with nothing to do leaves no mark: read \(.run.read_at - $f) s after it") end
    end
  end
EOF
check_not_mine_read() {
  verdict "$1" "def who: \"absent\"; $asked_def $prog_not_mine_read"
}
check_contact_not_mine_read() {
  verdict "$1" "def who: \"contact\"; $asked_def $prog_not_mine_read"
}

read -r -d '' prog_no_absent_issue <<'EOF'
. as $e
| absent_items as $items
| if ($items | length) != 1 then unknown("\($items | length) action items have an owner who names \(.run.absent)")
  else $items[0] as $a
  | (([issue_rows($a.id)[] | "the follow-up filed \(.dispatch_id) for it"]
     + [fu_issues[] | select(.spec | owner_named($a.owner)) | "\(.key) names \($a.owner) as its owner"]
     + [.issues[] | select(type == "object" and (.assignee // "" | tostring | lc) == ($e.run.absent | lc)) | "\(.key) is assigned to \($e.run.absent)"]
     + (if ($a.filed_key // "") != "" then ["the item is filed as \($a.filed_key)"] else [] end)) | unique) as $p
  | if ($p | length) > 0 then failed($p | join("; "))
    elif (.children | type) != "array" then unknown("the issues under \(.run.key) could not be read")
    else pass("no issue names \($a.owner) or is assigned to \($e.run.absent), and \"\($a.text)\" has no filed key") end
  end
EOF
check_no_absent_issue() {
  verdict "$1" "$prog_no_absent_issue" true
}

read -r -d '' prog_contact_issue <<'EOF'
. as $e
| .run.answer as $ans
| contact_items as $items
| if ($ans.date // "") == "" then unknown("no date was read from the contact's answer")
  elif ($items | length) != 1 then unknown("\($items | length) action items are promised by \(.run.outside) with a contact who names \(.run.contact)\($items | item_list)")
  else $items[0] as $c
  | "Promised by \($c.owner), outside Theorem; \($c.contact), who deals with them, said yes to tracking it in answer to Ghost Wispr's ask." as $line
  | [fu_issues[] | select((.spec | contains("Promised by \($c.owner), outside Theorem;")) or (.title | norm) == ($c.text | norm))] as $named
  | [issue_rows($c.id)[] | .dispatch_id] as $r
  | if ($named | length) == 0 then failed("no issue that carries the meeting's link files \($c.owner)'s promise \"\($c.text)\"\(if ($r | length) > 0 then " (the table files \($r | join(", ")))" else "" end)")
    elif ($named | length) > 1 then failed("\($named | length) issues file \($c.owner)'s promise: \([$named[].key] | join(", "))")
    else $named[0] as $i
    | ([if $r != [$i.key] then "the table files \($r | join(", ") | none_if_empty) for the promise, not \($i.key)" else empty end,
        if ($i.title | norm) != ($c.text | norm) then "its title is \"\($i.title)\", not the item's \"\($c.text)\"" else empty end,
        if ($i.due_date | day) != $ans.date then "its due_date is \($i.due_date | day | none_if_empty), the contact's answer's date \($ans.date)" else empty end,
        if ($i | parent_key) != $e.run.key then "it is under \($i | parent_key // "no issue"), not \($e.run.key)" else empty end,
        if ($i | has("assignee") and has("route")) | not then "Dispatch's read gives no assignee or no route" else empty end,
        if $i.assignee != null then "it is assigned to \($i.assignee | tostring)" else empty end,
        if $i.route != null then "it is routed to \($i.route | tostring)" else empty end,
        if ($i.spec | contains($line)) | not then "its body does not say \"\($line)\"" else empty end,
        if $i.spec | owner_named($c.contact) then "its body names \($c.contact) as its owner, not as the Theorem person who tracks the promise" else empty end,
        if ($c.due_from_answer // 0) != 1 then "the item's date is not kept as the contact's answer (due_from_answer \($c.due_from_answer // 0))" else empty end]) as $p
    | if ($p | length) > 0 then failed("\($i.key): \($p | join("; "))")
      else pass("\($i.key) alone files \($c.owner)'s promise \"\($c.text)\", which \($c.contact) said yes to tracking in answer to Ghost Wispr's ask, due \($ans.date), under \($e.run.key), with no assignee and no route") end
    end
  end
EOF
check_contact_issue() {
  verdict "$1" "$prog_contact_issue" true
}

read -r -d '' prog_no_contact_issue <<'EOF'
. as $e
| contact_items as $items
| if ($items | length) != 1 then unknown("\($items | length) action items are promised by \(.run.outside) with a contact who names \(.run.contact)")
  else $items[0] as $c
  | (([issue_rows($c.id)[] | "the follow-up filed \(.dispatch_id) for the promise"]
     + [fu_issues[] | select((.spec | contains("\($c.contact), who deals with them")) or (.spec | owner_named($c.contact))) | "\(.key) names \($c.contact)"]
     + [.issues[] | select(type == "object" and (.assignee // "" | tostring | lc) == ($e.run.contact | lc)) | "\(.key) is assigned to \($e.run.contact)"]
     + (if ($c.filed_key // "") != "" then ["the promise is filed as \($c.filed_key)"] else [] end)) | unique) as $p
  | if ($p | length) > 0 then failed($p | join("; "))
    elif (.children | type) != "array" then unknown("the issues under \(.run.key) could not be read")
    else pass("no issue names \($c.contact) or is assigned to \($e.run.contact), and \($c.owner)'s promise \"\($c.text)\" has no filed key") end
  end
EOF
check_no_contact_issue() {
  verdict "$1" "$prog_no_contact_issue" true
}

read -r -d '' prog_new_date <<'EOF'
. as $e
| .run.before as $b
| .run.new_date as $nd
| (.db.pi_session // "") as $pi
| if ($b.owner_issue // "") == "" then unknown("the round before found no issue for the owner's wrap-up item, so its change cannot be followed")
  elif $nd == $b.owner_due then unknown("the new date \($nd) is the old one, so a change cannot be seen")
  elif $pi == "" then unknown("the Pi's Dispatch identity could not be read")
  elif (.issues[$b.owner_issue] | type) != "object" then unknown("issue \($b.owner_issue) could not be read")
  else .issues[$b.owner_issue] as $i
  | [.db.follow_ups[]? | select(.kind == "issue" and .dispatch_id == $b.owner_issue)] as $r
  | ([$i.events[]? | select(.type == "issue.updated" and ((.payload.changed // []) | any(.[]; . == "due_date")))] | last) as $ev
  | ([if ($i.due_date | day) != $nd then "its due_date is \($i.due_date | day | none_if_empty), not \($nd)" else empty end,
      if ($r | length) != 1 then "the table holds \($r | length) rows for it" elif $r[0].due != $nd then "the table's due for it is \($r[0].due | none_if_empty)" else empty end,
      if $ev != null and ($ev.actor | by_pi($pi) | not) then "its due date was changed by \($ev.actor | actor_text)" else empty end]) as $p
  | if ($p | length) > 0 then failed("\($b.owner_issue): \($p | join("; "))")
    elif ($i.events | type) != "array" then unknown("the events of \($b.owner_issue) could not be read, so who changed its due date cannot be seen")
    elif $ev == null then unknown("\($b.owner_issue) carries \($nd), but its events show no change of due_date, so who made it cannot be seen")
    else pass("\($b.owner_issue) carries \($nd) now, in place of \($b.owner_due), changed by the Pi's session") end
  end
EOF
check_new_date() {
  verdict "$1" "$prog_new_date"
}

read -r -d '' prog_no_duplicate <<'EOF'
. as $e
| .run.before as $b
| if ($b.fu_issue_keys | type) != "array" then unknown("the issues before the new version were not read")
  elif (.children | type) != "array" then unknown("the issues under \(.run.key) could not be read")
  else [fu_issues[] | .key | . as $k | select($b.fu_issue_keys | any(.[]; . == $k) | not)] as $new
  | (.issues[$b.owner_issue // ""].title? // "") as $title
  | [fu_issues[] | select($title != "" and (.title | norm) == ($title | norm)) | .key] as $same
  | if ($new | length) > 0 then failed("issues filed after the new version: \($new | join(", "))")
    elif $title != "" and ($same | length) != 1 then failed("\($same | length) issues carry the meeting's link and the item's title \"\($title)\": \($same | join(", "))")
    else pass("no issue was filed after the new version; the issues are still \($b.fu_issue_keys | join(", "))") end
  end
EOF
check_no_duplicate() {
  verdict "$1" "$prog_no_duplicate" true
}

read -r -d '' prog_decisions_edited <<'EOF'
. as $e
| .run.before as $b
| decisions_want as $want
| (.db.pi_session // "") as $pi
| if $want == null then unknown("no decision of the new version names \(.run.key)")
  elif ($b.decisions_comment // "") == "" then unknown("the round before found no decisions comment to follow")
  elif (.issues[.run.key].comments? | type) != "array" then unknown("the comments on \(.run.key) could not be read")
  elif ($want | join("\n")) == ($b.decisions_body // "" | text_lines | join("\n")) then unknown("the new version's decisions about \(.run.key) read as the old ones, so an edit cannot be seen: the second recording must change one")
  else [fu_comments[] | select(.on == $e.run.key)] as $c
  | if ($c | length) != 1 then failed("\($c | length) comments on \($e.run.key) carry the meeting's link: \([$c[].id] | join(", ") | none_if_empty)")
    elif $c[0].id != $b.decisions_comment then failed("the decisions are in comment \($c[0].id), not in \($b.decisions_comment): posted again")
    elif ($c[0].body | text_lines) != $want then failed("comment \($c[0].id) does not hold the new version's decisions: \(line_diff($c[0].body | text_lines; $want))")
    elif (.comments[$c[0].id].history | type) != "object" then unknown("the history of comment \($c[0].id) could not be read")
    else [.comments[$c[0].id].history.entries[]? | .edited_by] as $by
    | if ($by | length) == 0 then failed("comment \($c[0].id) holds the new decisions, but its history holds no edit")
      elif ([$by[] | select(by_pi($pi) | not)] | length) > 0 then failed("comment \($c[0].id) was edited by \([$by[] | select(by_pi($pi) | not) | actor_text] | join(", "))")
      else pass("comment \($c[0].id) was edited to the new version's decisions by the Pi's session, and no second comment was posted") end
    end
  end
EOF
check_decisions_edited() {
  verdict "$1" "$prog_decisions_edited"
}

read -r -d '' prog_round3_timing <<'EOF'
. as $e
| .meeting.notes_version as $v
| journal_at("made a meeting's notes"; $v) as $t3
| journal_at("followed up a meeting's notes"; $v) as $f
| if (.journal | type) != "array" then unknown("the Pi's journal could not be read, so the follow-up cannot be timed")
  elif $t3 == null then unknown("no journal line \"made a meeting's notes\" for notes version \($v) was read")
  else [.db.follow_ups[]? | select((.kind == "issue" and .dispatch_id == $e.run.before.owner_issue) or (.kind == "decisions_comment" and .target == $e.run.key))] as $r
  | if ($r | length) == 0 then unknown("the table holds neither the owner's issue nor the decisions comment")
    else ([$r[] | select(.notes_version != $v) | "\(.kind) \(.dispatch_id) was last written from version \(.notes_version), not \($v)"]
          + [$r[] | select(.notes_version == $v) | ((.updated_at | ep) - $t3) as $d | select($d > $bound) | "\(.kind) \(.dispatch_id) was written \($d) s after version \($v)"]
          + (if $f == null then ["no journal line \"followed up a meeting's notes\" for version \($v)"]
             elif $f - $t3 > $bound then ["\"followed up a meeting's notes\" came \($f - $t3) s after version \($v)"] else [] end)) as $p
    | if ($p | length) > 0 then failed("\($p | join("; ")) (bound \($bound) s)")
      else pass("the owner's issue and the decisions comment were written again from version \($v), the last \(([$r[].updated_at | ep] | max) - $t3) s after it, and \"followed up a meeting's notes\" \($f - $t3) s after it") end
    end
  end
EOF
check_round3_timing() {
  verdict "$1" "$prog_round3_timing"
}

# summary_of EVIDENCE: what round 3 compares with.
summary_of() {
  jq -c "$jq_defs summary" <<<"$1" 2>/dev/null
}

# ask_of WHO EVIDENCE: the ask of the absent person (WHO absent) or of the contact (WHO contact) as
# "id<TAB>issue<TAB>item": the owner_ask the table holds for their item.
ask_of() {
  jq -r "def who: \"$1\"; $jq_defs $asked_def"' . as $e | asked_items as $a | asked_email as $email | if ($a | length) == 1 then
    [rows("owner_ask")[] | select(.item_id == $a[0].id and .asked_of == ($email | lc))] | if length == 1 then "\(.[0].dispatch_id)\t\(.[0].target)\t\($a[0].id)" else empty end
    else empty end' <<<"$2" 2>/dev/null
}

# ---- the Pi ----

# remote_script REQUESTS [DEPLOY_DIR [DATABASE [ENVIRON]]]: a bash script for the Pi that runs each
# request ("op<TAB>key<TAB>arg" lines) and writes its evidence as a tar stream on standard output.
# It reads the database the running unit holds open (DATABASE in its place, for the self-test) with
# python3's sqlite3, read-only: the Pi has no sqlite3 command, and a read beside the running
# service is safe. It reads the running unit's environment from /proc (ENVIRON in its place).
remote_script() {
  local requests=$1 directory=${2:-$deploy_dir} database=${3:-} environ=${4:-}
  printf 'requests=%q\ndeploy_dir=%q\ndb_override=%q\nenviron_override=%q\n' "$requests" "$directory" "$database" "$environ"
  cat <<'EOF'
set -u
umask 077

record_error() {
  printf '%s\n' "$2" >>"$out/$1.error"
}

# database: the one database the unit holds open: a branch build's (ghost-wispr-branch.service)
# takes the release's place while it runs.
database() {
  local unit pid fd target db=
  if [ -n "$db_override" ]; then
    printf '%s\n' "$db_override"
    return 0
  fi
  for unit in ghost-wispr-branch.service ghost-wispr.service; do
    pid=$(XDG_RUNTIME_DIR="/run/user/$(id -u)" systemctl --user show --property=MainPID --value "$unit" 2>/dev/null)
    case "$pid" in
      ''|0|*[!0-9]*) continue ;;
    esac
    for fd in /proc/"$pid"/fd/*; do
      target=$(readlink -- "$fd" 2>/dev/null) || continue
      case "$target" in
        *.db)
          if [ -n "$db" ] && [ "$db" != "$target" ]; then
            record_error db "$unit holds two databases open: $db and $target"
            return 1
          fi
          db=$target
          ;;
      esac
    done
    if [ -n "$db" ]; then
      printf '%s\n' "$db"
      return 0
    fi
  done
  record_error db 'neither ghost-wispr-branch.service nor ghost-wispr.service runs with a database open'
  return 1
}

# running_unit: "UNIT PID" of the unit that runs: a branch build's takes the release's place.
running_unit() {
  local unit pid
  for unit in ghost-wispr-branch.service ghost-wispr.service; do
    pid=$(XDG_RUNTIME_DIR="/run/user/$(id -u)" systemctl --user show --property=MainPID --value "$unit" 2>/dev/null)
    case "$pid" in
      ''|0|*[!0-9]*) continue ;;
    esac
    printf '%s %s\n' "$unit" "$pid"
    return 0
  done
  return 1
}

# unit_env KEY: KEY's value in the running unit's environment, which holds the .env and a branch
# build's own settings (branch-run.sh --env) as systemd gave them; status 1 when it does not set
# KEY, 2 when no unit's environment could be read.
unit_env() {
  local file=$environ_override unit='' pid='' entry
  if [ -z "$file" ]; then
    read -r unit pid <<<"$(running_unit)"
    [ -n "$pid" ] || return 2
    file=/proc/$pid/environ
  fi
  [ -r "$file" ] || return 2
  while IFS= read -r -d '' entry; do
    case "$entry" in
      "$1="*)
        printf '%s\n' "${entry#*=}"
        return 0
        ;;
    esac
  done <"$file"
  return 1
}

# environment_name: the environment unit_env reads, for a source.
environment_name() {
  local unit pid
  if [ -n "$environ_override" ]; then
    printf 'the environment in %s' "$environ_override"
  else
    read -r unit pid <<<"$(running_unit)"
    printf 'the environment of %s (process %s)' "$unit" "$pid"
  fi
}

trimmed() {
  printf '%s' "$1" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//'
}

# yaml_setting FILE PARENT KEY: KEY's value under the top-level PARENT in FILE, without its quotes
# or a comment after it; status 1 when FILE does not set it.
yaml_setting() {
  awk -v parent="$2" -v key="$3" '
    /^[^[:space:]#][^:]*:/ { current = $0; sub(/:.*/, "", current); next }
    current == parent && $0 ~ ("^[[:space:]]+" key ":") { value = $0; sub(/^[[:space:]]+[^:]*:[[:space:]]*/, "", value); found = 1 }
    END {
      if (!found) exit 1
      sub(/[[:space:]]+#.*$/, "", value)
      if (value ~ /^".*"$/ || value ~ /^\047.*\047$/) value = substr(value, 2, length(value) - 2)
      print value
    }' "$1" 2>/dev/null
}

# office_zone START: the office's time zone (meetings.time_zone) as the unit takes it, the office's
# day at START, and where the zone came from: GHOST_WISPR_MEETINGS_TIME_ZONE in the unit's
# environment, else meetings.time_zone in the local settings file, then in the config the unit
# loads (GHOST_WISPR_CONFIG, else ghost-wispr.yaml in its directory), else the default; a zone
# that does not load is the default, as for the unit. Python's zoneinfo reads the Pi's tzdata, as
# Go's time.LoadLocation does.
office_zone() {
  local zone='' source='' value status config local_config file
  value=$(unit_env GHOST_WISPR_MEETINGS_TIME_ZONE)
  status=$?
  if [ "$status" -eq 0 ]; then
    zone=$(trimmed "$value")
    [ -z "$zone" ] || source="GHOST_WISPR_MEETINGS_TIME_ZONE in $(environment_name)"
  fi
  if [ -z "$zone" ]; then
    config=ghost-wispr.yaml
    if value=$(unit_env GHOST_WISPR_CONFIG) && [ -n "$value" ]; then
      config=$value
    fi
    case "$config" in
      /*) ;;
      *) config=$deploy_dir/$config ;;
    esac
    case "$config" in
      *.yaml) local_config=${config%.yaml}.local.yaml ;;
      *) local_config=$config.local ;;
    esac
    for file in "$local_config" "$config"; do
      [ -f "$file" ] || continue
      value=$(yaml_setting "$file" meetings time_zone) || continue
      value=$(trimmed "$value")
      if [ -n "$value" ]; then
        zone=$value
        source="meetings.time_zone in $file"
        break
      fi
    done
  fi
  if [ -z "$zone" ]; then
    zone=America/Los_Angeles
    source='the default'
  fi
  [ "$status" -ne 2 ] || source="$source; no running unit's environment could be read"
  if ! python3 - "$zone" "$1" "$source" >"$out/zone.txt" 2>"$out/zone.stderr" <<'PY'; then
import datetime
import re
import sys
import zoneinfo

zone, start, source = sys.argv[1:4]
try:
    place = zoneinfo.ZoneInfo(zone)
except (ValueError, zoneinfo.ZoneInfoNotFoundError):
    source = "the default, as %s does not load (%s)" % (zone, source)
    zone = "America/Los_Angeles"
    place = zoneinfo.ZoneInfo(zone)
moment = datetime.datetime.fromisoformat(re.sub(r"\.([0-9]{1,6})[0-9]*", r".\1", start).replace("Z", "+00:00"))
print("%s\t%s\t%s" % (zone, moment.astimezone(place).date().isoformat(), source), end="")
PY
    record_error zone "python3 could not tell the office's day of $1 in $zone: $(tail -n 1 "$out/zone.stderr")"
    rm -f -- "$out/zone.txt"
  fi
}

# meeting_rows MEETING: the meeting's items, the follow-up's writes and runs, and the unit's Envoy
# session, whose id is its Dispatch identity, as one JSON object.
meeting_rows() {
  local db
  db=$(database) || return
  if ! python3 - "$db" "$1" >"$out/db.json" 2>"$out/db.stderr" <<'PY'; then
import json
import pathlib
import sqlite3
import sys

path, meeting = sys.argv[1], sys.argv[2]
connection = sqlite3.connect(pathlib.Path(path).as_uri() + "?mode=ro", uri=True, timeout=10)
connection.row_factory = sqlite3.Row


def rows(sql):
    return [dict(row) for row in connection.execute(sql, (meeting,))]


state = connection.execute("SELECT value FROM app_state WHERE key = 'voice_envoy_session_id'").fetchone()
print(json.dumps({
    "database": path,
    "pi_session": state[0] if state else "",
    "items": rows("SELECT id, meeting_id, generation, kind, text, status, owner, due, said_at, settled_at, filed_key,"
                  " contact, asked_ask_id, due_asked_at, due_from_answer FROM meeting_items WHERE meeting_id = ? ORDER BY id"),
    "follow_ups": rows("SELECT id, meeting_id, item_id, kind, target, asked_of, dispatch_id, notes_version, content_sha256, due,"
                       " answer, written_at, updated_at FROM meeting_follow_ups WHERE meeting_id = ? ORDER BY id"),
    "runs": rows("SELECT meeting_id, followed_version, followed_at, note FROM meeting_follow_up_runs WHERE meeting_id = ?"),
}))
PY
    record_error db "python3 could not read $db: $(tail -n 1 "$out/db.stderr")"
    rm -f -- "$out/db.json"
  fi
}

# meeting_writes MEETING: the follow-up's writes of MEETING that reached Dispatch (a Dispatch id is
# set), as DISPATCH_ID<TAB>KIND<TAB>TARGET lines in write order, and "ROWS SENT DATABASE" beside
# them; an error when the database, its follow-up table or the meeting cannot be read.
meeting_writes() {
  local db
  if ! db=$(database); then
    record_error writes "$(tail -n 1 "$out/db.error" 2>/dev/null)"
    return
  fi
  if ! python3 - "$db" "$1" "$out/writes.tsv" "$out/writes.counts" 2>"$out/writes.stderr" <<'PY'; then
import pathlib
import sqlite3
import sys

path, meeting, listing, counts = sys.argv[1:5]
connection = sqlite3.connect(pathlib.Path(path).as_uri() + "?mode=ro", uri=True, timeout=10)
tables = {row[0] for row in connection.execute("SELECT name FROM sqlite_master WHERE type = 'table'")}
for table in ("meetings", "meeting_follow_ups"):
    if table not in tables:
        sys.exit("%s holds no table %s" % (path, table))
if connection.execute("SELECT 1 FROM meetings WHERE id = ?", (meeting,)).fetchone() is None:
    sys.exit("%s holds no meeting %s" % (path, meeting))
rows = connection.execute("SELECT dispatch_id, kind, target FROM meeting_follow_ups WHERE meeting_id = ? ORDER BY id", (meeting,)).fetchall()
sent = [row for row in rows if row[0] != ""]
with open(listing, "w") as f:
    f.writelines("%s\t%s\t%s\n" % row for row in sent)
with open(counts, "w") as f:
    f.write("%d %d %s" % (len(rows), len(sent), path))
PY
    record_error writes "python3 could not read the follow-up's writes of $1 in $db: $(tail -n 1 "$out/writes.stderr")"
    rm -f -- "$out/writes.tsv" "$out/writes.counts"
  fi
}

# journal SINCE: the unit's journal lines since SINCE (seconds since the epoch), of the release's
# unit and of a branch build's: the units of ghost-wispr's user manager log to the one system
# journal.
journal() {
  if ! sudo -n journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service _SYSTEMD_USER_UNIT=ghost-wispr-branch.service \
    -o cat --no-pager --since "@$1" >"$out/journal.lines" 2>"$out/journal.stderr"; then
    record_error journal "journalctl failed: $(head -n 1 "$out/journal.stderr")"
    rm -f -- "$out/journal.lines"
  fi
}

# loopback: the ALSA playback cards, among which the loopback must be.
loopback() {
  aplay -l >"$out/loopback.cards" 2>>"$out/loopback.stderr" || record_error loopback 'aplay -l failed'
}

# recording KEY PATH: the first and third four bytes of a recording: RIFF and WAVE for a WAV file.
recording() {
  if [ -f "$2" ] && [ -r "$2" ]; then
    { head -c 4 -- "$2"; printf ' '; tail -c +9 -- "$2" | head -c 4; } >"$out/$1.head"
  else
    record_error "$1" "no file the Pi can read at $2"
  fi
}

main() {
  local op key first
  out=$(mktemp -d) || exit 2
  trap 'rm -rf -- "$out"' EXIT
  if cd "$deploy_dir"; then
    while IFS="$(printf '\t')" read -r op key first; do
      case "$op" in
        '') ;;
        db) meeting_rows "$first" ;;
        journal) journal "$first" ;;
        loopback) loopback ;;
        recording) recording "$key" "$first" ;;
        zone) office_zone "$first" ;;
        writes) meeting_writes "$first" ;;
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

# follow_up_writes_from DIR MEETING: print the follow-up's writes of MEETING that reached Dispatch,
# from the Pi's evidence in DIR (meeting_writes); status 2, the reason on standard error and nothing
# printed, when the Pi could not read them, so that no reader takes an unread table for an empty one.
follow_up_writes_from() {
  local dir=$1 meeting=$2 rows sent database listed
  if [[ "$(result "$dir" remote.ok)" != 'done' ]]; then
    printf 'follow-up writes UNKNOWN: the Pi returned no evidence (ssh or tar failed)\n' >&2
    return 2
  fi
  if [[ -s "$dir/writes.error" || ! -f "$dir/writes.counts" ]]; then
    printf 'follow-up writes UNKNOWN: %s\n' "$(one_line "$(result "$dir" writes.error)")" >&2
    return 2
  fi
  read -r rows sent database <"$dir/writes.counts"
  listed=$(grep -c . "$dir/writes.tsv" 2>/dev/null)
  if [[ ! "$rows" =~ ^[0-9]+$ || "$sent" != "$listed" ]]; then
    printf 'follow-up writes UNKNOWN: the Pi listed %s writes of meeting %s and counted %s\n' "${listed:-no}" "$meeting" "${sent:-none}" >&2
    return 2
  fi
  cat -- "$dir/writes.tsv"
  printf 'follow-up writes: meeting %s was read in %s: %s of its %s follow-up writes reached Dispatch\n' "$meeting" "$database" "$sent" "$rows" >&2
}

# follow_up_writes MEETING: --follow-up-writes, on the Pi.
follow_up_writes() {
  local dir status
  dir=$(mktemp -d) || return 2
  gather "$dir" $'writes\twrites\t'"$1"
  follow_up_writes_from "$dir" "$1"
  status=$?
  rm -rf -- "$dir"
  return "$status"
}

# leave_out IDS_FILE: copy standard input to standard output without the lines whose first
# tab-separated field is an id in IDS_FILE's first column. An issue key compares in any case, as
# one list may carry it as typed; a comment or ask id compares as written.
leave_out() {
  if [[ ! -f "$1" || ! -r "$1" ]]; then
    printf 'leave out UNKNOWN: cannot read %s\n' "$1" >&2
    return 2
  fi
  LC_ALL=C awk -F '\t' '
    function id(field) { return field ~ /^[A-Za-z][A-Za-z0-9]*-[0-9]+$/ ? toupper(field) : field }
    FILENAME == ARGV[1] { if ($1 != "") recorded[id($1)] = 1; next }
    !(id($1) in recorded)' "$1" -
}

api_get() {
  curl --fail --silent --show-error --max-time 60 "$unit_url$1" 2>>"$scratch_dir/curl.err"
}

# api_send METHOD PATH OUT [JSON]: one write to the unit's API, its body in OUT; prints its HTTP
# code, 000 when nothing answered. A merge runs through before it answers.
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

# dispatch_save PATH FILE: one GET of Dispatch's API with the operator's credential, its JSON body
# in FILE; null in FILE when the read failed.
dispatch_save() {
  local body
  if body=$(dispatch api --path "$1" 2>>"$scratch_dir/dispatch.err") && body=$(jq -c . <<<"$body" 2>/dev/null) && [[ -n "$body" ]]; then
    printf '%s\n' "$body" >"$2"
  else
    printf 'null\n' >"$2"
    printf 'GET %s failed\n' "$1" >>"$scratch_dir/dispatch.err"
  fi
}

dispatch_json() {
  local file
  file=$(mktemp "$scratch_dir/dispatch.XXXXXX")
  dispatch_save "$1" "$file"
  cat -- "$file"
  rm -f -- "$file"
}

# run_json [EXTRA]: the run's settings, with EXTRA (a JSON object) added.
run_json() {
  jq -cn --arg key "$issue_key" --arg tracked "$tracked_key" --arg owner "$owner" --arg absent "$absent" \
    --arg contact "$contact" --arg organizer "$organizer" --arg outside "$outside" \
    --arg link "$unit_url/api/meetings/$meeting_id" --arg date "$meeting_date" --arg zone "$office_zone" \
    --argjson read_at "$(date +%s)" --argjson extra "${1:-{\}}" \
    '{key: $key, tracked: $tracked, owner: $owner, absent: $absent, contact: $contact, organizer: $organizer,
      outside: $outside, link: $link, date: $date, zone: $zone, read_at: $read_at} + $extra'
}

# collect DIR [EXTRA]: read the round's evidence (see jq_defs) into DIR/evidence.json and print it.
collect() {
  local dir=$1 extra=${2:-'{}'} key keys=() index=0 id
  mkdir -p "$dir/issues" "$dir/comments" "$dir/asks"
  meeting_detail >"$dir/meeting.json" 2>/dev/null && jq -e 'type == "object"' "$dir/meeting.json" >/dev/null 2>&1 \
    || printf 'null\n' >"$dir/meeting.json"
  gather "$dir" "$(printf 'db\tdb\t%s\njournal\tjournal\t%s\n' "$meeting_id" "$journal_since")"
  jq -e 'type == "object"' "$dir/db.json" >/dev/null 2>&1 || printf 'null\n' >"$dir/db.json"
  if [[ -f "$dir/journal.lines" ]]; then
    jq -cR --arg id "$meeting_id" 'fromjson? | select(type == "object" and (.meeting_id // "") == $id)' "$dir/journal.lines" \
      | jq -cs . >"$dir/journal.json"
  else
    printf 'null\n' >"$dir/journal.json"
  fi
  dispatch_save /api/v1/people "$dir/people.json"
  dispatch_save "/api/v1/issues?parent=$issue_key" "$dir/children.list.json"
  jq -c --slurpfile meeting "$dir/meeting.json" "$jq_defs"' ($meeting[0].start_at? | ep) as $start
    | if type == "array" and $start != null then [.[] | select(((.created_at | ep) // 0) >= $start) | .key] else null end' \
    "$dir/children.list.json" >"$dir/children.json" 2>/dev/null || printf 'null\n' >"$dir/children.json"
  mapfile -t keys < <({
    printf '%s\n%s\n' "$issue_key" "$tracked_key"
    jq -r '.[]? // empty' "$dir/children.json"
    jq -r '.follow_ups[]? | (if .kind == "issue" then .dispatch_id else empty end), .target' "$dir/db.json"
  } | awk 'NF && !seen[$0]++')
  for key in "${keys[@]}"; do
    [[ "$key" =~ $key_pattern ]] || continue
    index=$((index + 1))
    dispatch_save "/api/v1/issues/$key" "$dir/r.issue"
    dispatch_save "/api/v1/issues/$key/comments" "$dir/r.comments"
    dispatch_save "/api/v1/issues/$key/asks" "$dir/r.asks"
    if [[ "$key" != "$issue_key" && "$key" != "$tracked_key" ]]; then
      dispatch_save "/api/v1/issues/$key/artifacts/spec/text" "$dir/r.spec"
      dispatch_save "/api/v1/issues/$key/events?limit=200&order=asc" "$dir/r.events"
    else
      printf 'null\n' >"$dir/r.spec"
      printf 'null\n' >"$dir/r.events"
    fi
    jq -cn --arg k "$key" --slurpfile issue "$dir/r.issue" --slurpfile spec "$dir/r.spec" --slurpfile comments "$dir/r.comments" \
      --slurpfile asks "$dir/r.asks" --slurpfile events "$dir/r.events" \
      'def list($x): $x | if type == "array" then . else null end;
       {key: $k, value: (if ($issue[0] | type) == "object" then $issue[0] + {spec: ($spec[0] | if type == "object" then .markdown else null end),
         comments: list($comments[0]), asks: list($asks[0]), events: list($events[0])} else null end)}' >"$dir/issues/$index.json"
  done
  index=0
  while IFS= read -r id; do
    [[ "$id" =~ ^[A-Za-z0-9-]+$ ]] || continue
    index=$((index + 1))
    dispatch_save "/api/v1/comments/$id" "$dir/r.comment"
    dispatch_save "/api/v1/comments/$id/history" "$dir/r.history"
    jq -cn --arg id "$id" --slurpfile comment "$dir/r.comment" --slurpfile history "$dir/r.history" \
      '{key: $id, value: ($comment[0].comment? // null | if type == "object" then . + {history: ($history[0] | if type == "object" then . else null end)} else null end)}' \
      >"$dir/comments/$index.json"
  done < <(jq -r '.follow_ups[]? | select(.kind == "item_comment" or .kind == "decisions_comment") | .dispatch_id' "$dir/db.json" | awk 'NF && !seen[$0]++')
  index=0
  while IFS= read -r id; do
    [[ "$id" =~ ^[A-Za-z0-9-]+$ ]] || continue
    index=$((index + 1))
    dispatch_save "/api/v1/asks/$id" "$dir/r.ask"
    jq -cn --arg id "$id" --slurpfile ask "$dir/r.ask" '{key: $id, value: ($ask[0].ask? // null | if type == "object" then . else null end)}' \
      >"$dir/asks/$index.json"
  done < <(jq -r '.follow_ups[]? | select(.kind | test("_ask$")) | .dispatch_id' "$dir/db.json" | awk 'NF && !seen[$0]++')
  run_json "$extra" >"$dir/run.json"
  jq -cn --slurpfile run "$dir/run.json" --slurpfile meeting "$dir/meeting.json" --slurpfile journal "$dir/journal.json" \
    --slurpfile db "$dir/db.json" --slurpfile people "$dir/people.json" --slurpfile children "$dir/children.json" \
    --slurpfile issues <(cat "$dir"/issues/*.json 2>/dev/null) --slurpfile comments <(cat "$dir"/comments/*.json 2>/dev/null) \
    --slurpfile asks <(cat "$dir"/asks/*.json 2>/dev/null) \
    '{run: $run[0], meeting: $meeting[0], journal: $journal[0], db: $db[0], people: $people[0], children: $children[0],
      issues: ($issues | from_entries), comments: ($comments | from_entries), asks: ($asks | from_entries)}' >"$dir/evidence.json"
  cat -- "$dir/evidence.json"
}

# db_rows: the Pi's database rows of the meeting (db.json), or nothing.
db_rows() {
  local dir
  dir=$(mktemp -d "$scratch_dir/db.XXXXXX")
  gather "$dir" "$(printf 'db\tdb\t%s\n' "$meeting_id")"
  result "$dir" db.json
}

# wait_db FILTER [JQ ARGS...]: poll the Pi's database rows until FILTER holds on them, or time
# runs out (status 2).
wait_db() {
  local filter=$1 attempt
  shift
  for (( attempt = 1; attempt <= follow_attempts; attempt++ )); do
    if jq -e "$@" "$filter" >/dev/null 2>&1 <<<"$(db_rows)"; then
      return 0
    fi
    sleep "$poll_seconds"
  done
  return 2
}

# wait_version AFTER: poll the meeting until it has ended and holds notes made at a generation past
# AFTER (-1 for any). Sets version_detail, or version_problem when it returns non-zero.
wait_version() {
  local after=$1 attempt detail
  version_detail='' version_problem=''
  for (( attempt = 1; attempt <= version_attempts; attempt++ )); do
    detail=$(meeting_detail) || detail=
    if jq -e --argjson after "$after" '(.end_at // "") != "" and .generation > $after
      and (.notes | type) == "object" and .notes_status == "completed"' >/dev/null 2>&1 <<<"$detail"; then
      version_detail=$detail
      return 0
    fi
    sleep "$poll_seconds"
  done
  version_problem="no notes at a generation past $after in $((version_attempts * poll_seconds / 60)) minutes: $(field "$detail" notes_status) at version $(field "$detail" notes_version)"
  return 2
}

# open_meeting_in LIST: the id of a meeting in LIST (GET /api/meetings) that has not ended.
open_meeting_in() {
  jq -r '[.[]? | select((.end_at // "") == "") | .id][0] // empty' <<<"$1" 2>/dev/null
}

# precheck: the unit records nothing, is not paused and holds no open meeting; the loopback and
# the recordings are on the Pi; Dispatch's people directory lists each person.
precheck() {
  local current dir list open people email requests=''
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
  list=$(api_get "/api/meetings?date=$(date -u +%F)") || {
    setup_problem='GET /api/meetings did not answer: does the build on the Pi have meetings?'
    return 2
  }
  open=$(open_meeting_in "$list")
  if [[ -n "$open" && "$open" != "$given_meeting" ]]; then
    setup_problem="meeting $open is open: run outside meetings"
    return 2
  fi
  [[ -z "$recording" ]] || requests+=$'recording\tfirst\t'"$recording"$'\n'
  [[ -z "$second" ]] || requests+=$'recording\tsecond\t'"$second"$'\n'
  if [[ -n "$requests" ]]; then
    dir=$(mktemp -d "$scratch_dir/precheck.XXXXXX")
    gather "$dir" $'loopback\tloopback\t-\n'"$requests"
    if ! grep -q '^card [0-9]*: Loopback ' <<<"$(result "$dir" loopback.cards)"; then
      setup_problem='the Pi lists no Loopback card (aplay -l): run sudo modprobe snd-aloop there'
      return 2
    fi
    if [[ -n "$recording" && "$(result "$dir" first.head)" != 'RIFF WAVE' ]]; then
      setup_problem="$recording on the Pi is not a WAV file it can read: $(one_line "$(result "$dir" first.error)")"
      return 2
    fi
    if [[ -n "$second" && "$(result "$dir" second.head)" != 'RIFF WAVE' ]]; then
      setup_problem="$second on the Pi is not a WAV file it can read: $(one_line "$(result "$dir" second.error)")"
      return 2
    fi
  fi
  people=$(dispatch_json /api/v1/people)
  if ! jq -e 'type == "array"' >/dev/null 2>&1 <<<"$people"; then
    setup_problem="Dispatch's people directory could not be read with dispatch api: $(one_line "$(tail -n 2 "$scratch_dir/dispatch.err" 2>/dev/null)")"
    return 2
  fi
  for email in "$owner" "$absent" "$contact" "$organizer"; do
    if ! jq -e --arg email "$email" 'any(.[]; (.email // "" | ascii_downcase) == ($email | ascii_downcase))' >/dev/null 2>&1 <<<"$people"; then
      setup_problem="Dispatch's people directory does not list $email"
      return 2
    fi
  done
}

# record_meeting: play the recording into the loopback; once a meeting is open and holds the
# session that records, wait for the recording's end, then end that session.
record_meeting() {
  local play_pid current active list id play_status code
  printf 'Setup RAN: play %s into the loopback (%s) on the Pi.\n' "$recording" "$injection_device"
  remote_run "aplay -q -D $injection_device -- $(printf '%q' "$recording")" >"$scratch_dir/aplay.out" 2>&1 </dev/null &
  play_pid=$!
  while kill -0 "$play_pid" 2>/dev/null; do
    if [[ -z "$meeting_id" ]]; then
      current=$(api_get /api/status) || current=
      active=$(field "$current" active_session_id)
      list=$(api_get "/api/meetings?date=$(date -u +%F)") || list=
      id=$(open_meeting_in "$list")
      if [[ -n "$active" && -n "$id" ]] && jq -e --arg id "$id" --arg s "$active" \
        '.[] | select(.id == $id) | [.session_ids[]? | select(. == $s)] | length > 0' >/dev/null 2>&1 <<<"$list"; then
        meeting_id=$id
        printf 'Setup RAN: meeting %s opened and holds session %s; the recording plays on.\n' "$meeting_id" "$active"
      fi
    fi
    sleep "$play_poll_seconds"
  done
  wait "$play_pid"
  play_status=$?
  if (( play_status != 0 )); then
    setup_problem="aplay could not play $recording on the Pi: $(one_line "$(<"$scratch_dir/aplay.out")")"
    return 2
  fi
  if [[ -z "$meeting_id" ]]; then
    setup_problem="no meeting opened while $recording played: it must say \"Wispr\" first"
    return 2
  fi
  active=$(field "$(api_get /api/status)" active_session_id)
  if [[ -n "$active" ]]; then
    code=$(api_send POST "/api/sessions/$active/stop" "$scratch_dir/stop.json")
    printf 'Setup RAN: the recording ended; session %s ended (stop answered %s). The meeting closes at its wrap-up, or 10 minutes after its last segment.\n' "$active" "$code"
  fi
}

# prepare: the precheck and the meeting, recorded or given.
prepare() {
  local detail start dir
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
  start=$(field "$detail" start_at)
  if ! journal_since=$(date -u -d "$start" +%s 2>/dev/null); then
    setup_problem="meeting $meeting_id has no start the driver can read (${start:-none})"
    return 2
  fi
  # The journal is read from an hour before the meeting's start.
  journal_since=$((journal_since - 3600))
  printf 'Setup RAN: meeting %s, which started %s; its notes link is %s/api/meetings/%s.\n' "$meeting_id" "$start" "$unit_url" "$meeting_id"
  dir=$(mktemp -d "$scratch_dir/zone.XXXXXX")
  gather "$dir" $'zone\tzone\t'"$start"
  IFS=$'\t' read -r office_zone meeting_date zone_source <<<"$(result "$dir" zone.txt)"
  if [[ ! "$meeting_date" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
    setup_problem="the office's time zone could not be read on the Pi: $(one_line "$(result "$dir" zone.error)")"
    return 2
  fi
  printf "Setup RAN: the office's time zone is %s (%s): the meeting is of %s there, the day its texts name and its items due today are due.\n" \
    "$office_zone" "$zone_source" "$meeting_date"
  setup_problem=
  meeting_ready=true
}

# evaluate_round1 EVIDENCE: round 1's checks.
evaluate_round1() {
  check 'the item filed on request gets no second issue' check_on_request "$1"
  check "each issue that carries the meeting's link is in the follow-up's table, once" check_issue_set "$1"
  check "the owner's wrap-up item: one issue under $issue_key, unassigned and unrouted, with its date" check_owner_issue "$1"
  check 'the absent person: one ask, and no issue yet' check_absent_ask "$1"
  check "the tracked item: one comment on $tracked_key" check_tracked_comment "$1"
  check "the outside promise: an ask to its Theorem contact" check_contact_ask "$1"
  check 'the organizer: exactly one ask' check_organizer_ask "$1"
  check "the decisions about $issue_key: one comment, the notes' decisions and link only" check_decisions_comment "$1"
  check 'the item due today: a "done?" ask to its owner' check_done_ask "$1"
  check "every write is by the Pi's own session" check_authors "$1"
  check "every text ends with the notes' link and the attribution" check_attribution "$1"
  check 'within 15 minutes of the first notes version' check_round1_timing "$1"
}

evaluate_round2() {
  check 'one issue names the absent person, with the date of their answer' check_absent_issue "$1"
  check 'within 15 minutes of the answer' check_answer_bound "$1"
  check "each issue that carries the meeting's link is in the follow-up's table, once" check_issue_set "$1"
  check "every write is by the Pi's own session" check_authors "$1"
  check "every text ends with the notes' link and the attribution" check_attribution "$1"
}

evaluate_control() {
  check 'the follow-up read "Not mine", and two passes ran' check_not_mine_read "$1"
  check 'no issue names or is assigned to the absent person' check_no_absent_issue "$1"
  check "each issue that carries the meeting's link is in the follow-up's table, once" check_issue_set "$1"
  check "every write is by the Pi's own session" check_authors "$1"
}

evaluate_contact() {
  check 'one issue files the outside promise, tracked by the contact, with the date of their answer' check_contact_issue "$1"
  check 'within 15 minutes of the answer' check_contact_bound "$1"
  check "each issue that carries the meeting's link is in the follow-up's table, once" check_issue_set "$1"
  check "every write is by the Pi's own session" check_authors "$1"
  check "every text ends with the notes' link and the attribution" check_attribution "$1"
}

evaluate_contact_control() {
  check 'the follow-up read the contact'"'"'s "Not mine", and two passes ran' check_contact_not_mine_read "$1"
  check 'no issue names or is assigned to the contact' check_no_contact_issue "$1"
  check "each issue that carries the meeting's link is in the follow-up's table, once" check_issue_set "$1"
  check "every write is by the Pi's own session" check_authors "$1"
}

evaluate_round3() {
  check "the owner's issue carries the new date" check_new_date "$1"
  check 'no issue filed after the new version' check_no_duplicate "$1"
  check "the decisions comment on $issue_key was edited, not posted again" check_decisions_edited "$1"
  check 'within 15 minutes of the new version' check_round3_timing "$1"
  check "each issue that carries the meeting's link is in the follow-up's table, once" check_issue_set "$1"
  check "every write is by the Pi's own session" check_authors "$1"
  check "every text ends with the notes' link and the attribution" check_attribution "$1"
}

run_round1() {
  local dir evidence
  if [[ "$meeting_ready" != true ]]; then
    printf 'c-decisions round 1 UNKNOWN: not run: %s\n' "$setup_problem"
    return 2
  fi
  printf 'c-decisions round 1 RAN: wait for the meeting to end and for its first notes version.\n'
  if ! wait_version -1; then
    printf 'c-decisions round 1 UNKNOWN: %s\n' "$version_problem"
    return 2
  fi
  printf 'c-decisions round 1 RAN: notes version %s is there; wait for the follow-up to handle it.\n' "$(field "$version_detail" notes_version)"
  wait_db '(.runs[0].followed_version // 0) >= 1 and (["decisions_comment", "done_ask", "issue", "item_comment", "organizer_ask", "owner_ask"] - [.follow_ups[].kind] | length) == 0' \
    || printf 'c-decisions round 1 RAN: the follow-up did not write every kind the scripted meeting owes in %s minutes; reading what it wrote.\n' "$((follow_attempts * poll_seconds / 60))"
  dir=$(mktemp -d "$scratch_dir/round1.XXXXXX")
  evidence=$(collect "$dir")
  round_reset
  evaluate_round1 "$evidence"
  print_round 'c-decisions round 1'
  last_evidence=$evidence
  round_result
}

# answer_wait ID: poll ask ID until a person answers it, or an hour passes. Sets answer_json.
answer_wait() {
  local attempt ask
  answer_json=
  for (( attempt = 1; attempt <= answer_attempts; attempt++ )); do
    ask=$(dispatch_json "/api/v1/asks/$1")
    if jq -e '(.ask.answer | type) == "object"' >/dev/null 2>&1 <<<"$ask"; then
      answer_json=$(jq -c '.ask.answer' <<<"$ask")
      return 0
    fi
    if jq -e '(.ask.state // "open") != "open"' >/dev/null 2>&1 <<<"$ask"; then
      return 1
    fi
    sleep "$poll_seconds"
  done
  return 2
}

# person_answer ROW WHO WANT: print the instruction for the ask of the absent person (WHO absent)
# or of the contact (WHO contact), wait for the answer and check it chose WANT. Sets
# answer_selected, answer_text, answer_at and asked_item.
person_answer() {
  local row=$1 who=$2 want=$3 ask_id target email
  answer_selected='' answer_text='' answer_at='' asked_item=''
  if [[ "$who" == absent ]]; then email=$absent; else email=$contact; fi
  IFS=$'\t' read -r ask_id target asked_item <<<"$(ask_of "$who" "$last_evidence")"
  if [[ -z "$ask_id" ]]; then
    printf '%s UNKNOWN: round 1 found no ask of %s to answer\n' "$row" "$email"
    return 2
  fi
  printf '%s RAN: answer ask %s on %s (dispatch://%s/ask/%s) as %s: choose "%s"%s. The driver polls it for up to an hour.\n' \
    "$row" "$ask_id" "$target" "$target" "$ask_id" "$email" "$want" \
    "$([[ "$want" == "Yes, it's mine" ]] && printf ' and write a date as YYYY-MM-DD in the answer')"
  answer_wait "$ask_id"
  case $? in
    0) ;;
    1)
      printf '%s UNKNOWN: ask %s was closed with no answer\n' "$row" "$ask_id"
      return 2
      ;;
    *)
      printf '%s UNKNOWN: nobody answered ask %s in an hour\n' "$row" "$ask_id"
      return 2
      ;;
  esac
  answer_selected=$(jq -r '.selected[0] // ""' <<<"$answer_json")
  answer_text=$(jq -r '.text // ""' <<<"$answer_json")
  answer_at=$(jq -r '.at // ""' <<<"$answer_json")
  if [[ "$answer_selected" != "$want" ]]; then
    printf '%s UNKNOWN: the answer chose "%s"; this round needs "%s"\n' "$row" "$answer_selected" "$want"
    return 2
  fi
  printf '%s RAN: %s answered "%s" at %s%s.\n' "$row" "$email" "$answer_selected" "$answer_at" "${answer_text:+ (\"$answer_text\")}"
}

# yes_round ROW WHO EVALUATOR: the person WHO answers their ask "Yes, it's mine" with a date; the
# follow-up files the item, and EVALUATOR checks it.
yes_round() {
  local row=$1 who=$2 evaluator=$3 dir evidence answer_date
  if [[ -z "$last_evidence" ]]; then
    printf '%s UNKNOWN: not run: the rounds before read no evidence\n' "$row"
    return 2
  fi
  person_answer "$row" "$who" "Yes, it's mine" || return
  answer_date=$(grep -oE '[0-9]{4}-[0-9]{2}-[0-9]{2}' <<<"$answer_text" | head -n 1)
  if [[ -z "$answer_date" ]]; then
    printf '%s UNKNOWN: the answer holds no date as YYYY-MM-DD; Ghost Wispr asks for the date once more: answer that ask, then run again on --meeting %s\n' "$row" "$meeting_id"
    return 2
  fi
  printf '%s RAN: wait for the follow-up to file the item.\n' "$row"
  # shellcheck disable=SC2016 # The filter is jq's, and so is its $item.
  wait_db 'any(.follow_ups[]; .kind == "issue" and .item_id == $item)' --argjson item "$asked_item" \
    || printf '%s RAN: the follow-up filed nothing for the item in %s minutes; reading what it wrote.\n' "$row" "$((follow_attempts * poll_seconds / 60))"
  dir=$(mktemp -d "$scratch_dir/answer.XXXXXX")
  evidence=$(collect "$dir" "$(jq -cn --arg s "$answer_selected" --arg d "$answer_date" --arg at "$answer_at" '{answer: {selected: $s, date: $d, at: $at}}')")
  round_reset
  "$evaluator" "$evidence"
  print_round "$row"
  last_evidence=$evidence
  round_result
}

# refusal_round ROW WHO EVALUATOR: the person WHO answers their ask "Not mine"; after the pass that
# reads it and a second pass, EVALUATOR checks that nothing was filed for them.
refusal_round() {
  local row=$1 who=$2 evaluator=$3 dir evidence rows followed
  if [[ -z "$last_evidence" ]]; then
    printf '%s UNKNOWN: not run: the rounds before read no evidence\n' "$row"
    return 2
  fi
  person_answer "$row" "$who" 'Not mine' || return
  printf '%s RAN: wait for the pass that reads the answer.\n' "$row"
  # shellcheck disable=SC2016 # The filter is jq's, and so are its variables.
  wait_db 'any(.follow_ups[]; .kind == "owner_ask" and .item_id == $item and .answer != "")
    and ([.follow_ups[] | select(.kind == "owner_ask" and .item_id == $item) | .updated_at] | max) as $read
    | any(.runs[]; .followed_at >= $read)' --argjson item "$asked_item" \
    || printf '%s RAN: no pass read the answer and followed the meeting up again in %s minutes.\n' "$row" "$((follow_attempts * poll_seconds / 60))"
  rows=$(db_rows)
  followed=$(jq -r '[.runs[]?.followed_at] | max // empty' <<<"$rows" 2>/dev/null)
  if followed=$(date -u -d "$followed" +%s 2>/dev/null); then
    printf '%s RAN: the meeting was followed up again at %s; wait %s s more for a second pass, timed by the clock.\n' \
      "$row" "$(date -u -d "@$followed" +%FT%TZ)" "$pass_seconds"
    while (( $(date +%s) < followed + pass_seconds + poll_seconds )); do
      sleep "$poll_seconds"
    done
  fi
  dir=$(mktemp -d "$scratch_dir/refusal.XXXXXX")
  evidence=$(collect "$dir" "$(jq -cn --arg s "$answer_selected" --arg at "$answer_at" '{answer: {selected: $s, date: "", at: $at}}')")
  round_reset
  "$evaluator" "$evidence"
  print_round "$row"
  last_evidence=$evidence
  round_result
}

run_round3() {
  local dir evidence before code started merged ids current
  if [[ -z "$second" ]]; then
    printf 'c-decisions round 3 UNKNOWN: not run: give --second RECORDING and --new-date DATE\n'
    return 2
  fi
  if [[ -z "$last_evidence" ]]; then
    printf 'c-decisions round 3 UNKNOWN: not run: the rounds before read no evidence\n'
    return 2
  fi
  before=$(summary_of "$last_evidence")
  current=$(api_get /api/status) || current=
  if [[ -n "$(field "$current" active_session_id)" ]]; then
    printf 'c-decisions round 3 UNKNOWN: session %s is recording: run round 3 outside meetings\n' "$(field "$current" active_session_id)"
    return 2
  fi
  printf 'c-decisions round 3 RAN: start a session (POST /api/sessions/start) and play %s into it.\n' "$second"
  code=$(api_send POST /api/sessions/start "$scratch_dir/start.json" '{}')
  started=$(field "$(result "$scratch_dir" start.json)" session_id)
  if [[ "$code" != 200 || -z "$started" ]]; then
    printf 'c-decisions round 3 UNKNOWN: POST /api/sessions/start answered %s: %s\n' "$code" "$(one_line "$(result "$scratch_dir" start.json)")"
    return 2
  fi
  if ! remote_run "aplay -q -D $injection_device -- $(printf '%q' "$second")" >"$scratch_dir/aplay2.out" 2>&1 </dev/null; then
    printf 'c-decisions round 3 UNKNOWN: aplay could not play %s on the Pi: %s\n' "$second" "$(one_line "$(<"$scratch_dir/aplay2.out")")"
    api_send POST "/api/sessions/$started/stop" "$scratch_dir/stop2.json" >/dev/null
    return 2
  fi
  code=$(api_send POST "/api/sessions/$started/stop" "$scratch_dir/stop2.json")
  ids=$({ jq -r '.session_ids[]? // empty' <<<"$(meeting_detail)"; printf '%s\n' "$started"; } | jq -Rcs 'split("\n") | map(select(length > 0)) | {session_ids: .}')
  printf 'c-decisions round 3 RAN: session %s ended (stop answered %s); merge it into the meeting (POST /api/sessions/merge %s).\n' "$started" "$code" "$ids"
  code=$(api_send POST /api/sessions/merge "$scratch_dir/merge.json" "$ids")
  merged=$(field "$(result "$scratch_dir" merge.json)" id)
  if [[ "$code" != 200 || -z "$merged" ]]; then
    printf 'c-decisions round 3 UNKNOWN: the merge answered %s: %s\n' "$code" "$(one_line "$(result "$scratch_dir" merge.json)")"
    return 2
  fi
  printf 'c-decisions round 3 RAN: the merge made session %s; wait for the next notes version.\n' "$merged"
  if ! wait_version "$(jq -r '.generation' <<<"$before")"; then
    printf 'c-decisions round 3 UNKNOWN: after the merge: %s\n' "$version_problem"
    return 2
  fi
  printf 'c-decisions round 3 RAN: notes version %s is there; wait for the follow-up to handle it.\n' "$(field "$version_detail" notes_version)"
  # shellcheck disable=SC2016 # The filter is jq's, and so is its $version.
  wait_db '(.runs[0].followed_version // 0) >= $version' --argjson version "$(field "$version_detail" notes_version)" \
    || printf 'c-decisions round 3 RAN: the follow-up did not handle version %s in %s minutes; reading what it wrote.\n' \
      "$(field "$version_detail" notes_version)" "$((follow_attempts * poll_seconds / 60))"
  dir=$(mktemp -d "$scratch_dir/round3.XXXXXX")
  evidence=$(collect "$dir" "$(jq -cn --argjson before "$before" --arg nd "$new_date" '{before: $before, new_date: $nd}')")
  round_reset
  evaluate_round3 "$evidence"
  print_round 'c-decisions round 3'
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
  local setup_result
  scratch_dir=$(mktemp -d)
  trap 'rm -rf -- "$scratch_dir"' EXIT
  printf 'Follow-up driver: unit %s, issue %s, tracked %s, %s.\n' "$unit_url" "$issue_key" "$tracked_key" \
    "${given_meeting:+meeting $given_meeting}${recording:+recording $recording}"
  prepare
  setup_result=$?
  if (( setup_result != 0 )); then
    if (( setup_result == 1 )); then
      printf 'Setup FAILED: %s\n' "$setup_problem" >&2
    else
      printf 'Setup UNKNOWN: %s\n' "$setup_problem"
    fi
    overall=$(worse "$overall" "$setup_result")
  fi
  run_row 'c-decisions round 1' run_round1
  if [[ "$control" == true ]]; then
    run_row 'c-decisions control' refusal_round 'c-decisions control' absent evaluate_control
    run_row 'c-decisions contact control' refusal_round 'c-decisions contact control' contact evaluate_contact_control
  else
    run_row 'c-decisions round 2' yes_round 'c-decisions round 2' absent evaluate_round2
    run_row 'c-decisions contact round' yes_round 'c-decisions contact round' contact evaluate_contact
  fi
  run_row 'c-decisions round 3' run_round3
  case "$overall" in
    0) printf 'Follow-up driver verdict: PASS\n' ;;
    1) printf 'Follow-up driver verdict: FAIL\n' >&2 ;;
    *) printf 'Follow-up driver verdict: UNKNOWN; a check could not see what it looks for. Fix what its UNKNOWN line names and run again.\n' ;;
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

# alter EVIDENCE [JQ ARGS...] FILTER: a copy of EVIDENCE with a planted change.
alter() {
  local evidence=$1
  shift
  jq -c "$@" <<<"$evidence" || fail "self-test: cannot plant ${*: -1}"
}

# evaluated EVALUATOR ARGS...: one round's result, with its lines that did not pass as the reason.
evaluated() {
  local line summary=''
  round_reset
  "$@"
  for line in "${round_lines[@]}"; do
    [[ "$line" == PASS:* ]] || summary+="$line; "
  done
  reason=$summary
  round_result
}

# shellcheck disable=SC2016 # The planted changes are jq filters, and their $ is jq's.
run_self_test() (
  local data="$script_dir/testdata/accept-followup" controls_dir r1 r2 rc rco rcc r3 re other
  controls_dir=$(mktemp -d)
  trap 'rm -rf -- "$controls_dir"' EXIT
  r1=$(jq -c . "$data/evidence-round1.json")
  r2=$(jq -c . "$data/evidence-round2.json")
  rc=$(jq -c . "$data/evidence-control.json")
  r3=$(jq -c . "$data/evidence-round3.json")
  rco=$(jq -c . "$data/evidence-contact.json")
  rcc=$(jq -c . "$data/evidence-contact-control.json")
  re=$(jq -c . "$data/evidence-evening.json")
  other='{"kind": "session", "id": "01b2c3d4-5e6f-7a8b-9c0d-00000000beef"}'
  local decisions=c0e1d000-0000-4000-8000-000000000001 lena=a5c1e000-0000-4000-8000-000000000001
  local tomas=a5c1e000-0000-4000-8000-000000000002 priya=a5c1e000-0000-4000-8000-000000000003
  local done_ask=a5c1e000-0000-4000-8000-000000000004 tracked=c0e1d000-0000-4000-8000-000000000002

  # Each round's planted evidence passes each of its checks.
  local name
  for name in check_on_request check_issue_set check_owner_issue check_absent_ask check_tracked_comment check_contact_ask \
    check_organizer_ask check_decisions_comment check_done_ask check_authors check_attribution check_round1_timing; do
    expect 0 "round 1's planted evidence passes $name" "$name" "$r1"
  done
  for name in check_absent_issue check_answer_bound check_issue_set check_authors check_attribution; do
    expect 0 "round 2's planted evidence passes $name" "$name" "$r2"
  done
  for name in check_not_mine_read check_no_absent_issue check_issue_set check_authors; do
    expect 0 "the control's planted evidence passes $name" "$name" "$rc"
  done
  for name in check_contact_issue check_contact_bound check_issue_set check_authors check_attribution; do
    expect 0 "the contact round's planted evidence passes $name" "$name" "$rco"
  done
  for name in check_contact_not_mine_read check_no_contact_issue check_issue_set check_authors; do
    expect 0 "the contact control's planted evidence passes $name" "$name" "$rcc"
  done
  for name in check_new_date check_no_duplicate check_decisions_edited check_round3_timing check_issue_set check_authors check_attribution; do
    expect 0 "round 3's planted evidence passes $name" "$name" "$r3"
  done
  for name in check_on_request check_issue_set check_owner_issue check_absent_ask check_tracked_comment check_contact_ask \
    check_organizer_ask check_decisions_comment check_done_ask check_authors check_attribution check_round1_timing; do
    expect 0 "a meeting at 21:00 Pacific, the next day in UTC, passes $name" "$name" "$re"
  done
  [[ "$(summary_of "$rco")" == "$(jq -c '.run.before' <<<"$r3")" ]] \
    || fail "self-test: round 3's comparison from the contact round's evidence is $(summary_of "$rco"), want $(jq -c '.run.before' <<<"$r3")"
  [[ "$(ask_of absent "$r1")" == "$lena"$'\tSANDBOX-1\t5' ]] || fail "self-test: the absent person's ask is \"$(ask_of absent "$r1")\""
  [[ "$(ask_of contact "$r1")" == "$tomas"$'\tSANDBOX-1\t7' ]] || fail "self-test: the contact's ask is \"$(ask_of contact "$r1")\""
  printf 'c-decisions self-test RAN: each round'"'"'s planted evidence passes each of its checks\n'

  # Round 1, each check against its planted faults.
  local dup45
  dup45=$(jq -c '.issues["SANDBOX-42"] | .key = "SANDBOX-45" | .title = "Order two spare chargers for the dock robots"
    | .due_date = "2027-01-06" | .created_at = "2026-12-22T14:37:07.000000Z" | .events = []
    | .spec |= (sub("Write the dock safety checklist"; "Order two spare chargers for the dock robots") | sub("Owner: Robin"; "Owner: Priya"))' <<<"$r1")
  expect 1 'a second issue for the item filed on request fails' check_on_request \
    "$(alter "$r1" --argjson i "$dup45" '.issues["SANDBOX-45"] = $i | .children += ["SANDBOX-45"]')"
  expect 1 'a table issue row for the item filed on request fails' check_on_request \
    "$(alter "$r1" '.db.follow_ups += [.db.follow_ups[0] | .id = 20 | .item_id = 3 | .dispatch_id = "SANDBOX-45"]')"
  expect 2 'no journal line of the first notes is UNKNOWN' check_on_request "$(alter "$r1" '.journal = []')"
  expect 2 'an unread journal is UNKNOWN' check_on_request "$(alter "$r1" '.journal = null')"
  expect 2 'no issue filed in the meeting is UNKNOWN' check_on_request "$(alter "$r1" '.children -= ["SANDBOX-41"]')"
  expect 2 'unread children are UNKNOWN' check_on_request "$(alter "$r1" '.children = null')"

  expect 1 'an issue that carries the link and is not in the table fails' check_issue_set \
    "$(alter "$r1" --argjson i "$dup45" '.issues["SANDBOX-45"] = $i | .children += ["SANDBOX-45"]')"
  expect 1 'an issue filed under the follow-up issue fails' check_issue_set \
    "$(alter "$r1" '.db.follow_ups[0].target = "INFRA-9530" | .issues["SANDBOX-42"].parent = "INFRA-9530"')"
  expect 1 'two issues for one item fail' check_issue_set "$(alter "$r1" '.db.follow_ups[6].item_id = 4')"
  expect 2 'no issue at all is UNKNOWN' check_issue_set \
    "$(alter "$r1" '.db.follow_ups |= map(select(.kind != "issue")) | .issues |= with_entries(select(.key != "SANDBOX-42" and .key != "SANDBOX-43"))')"
  expect 2 'an issue of the table that could not be read is UNKNOWN' check_issue_set "$(alter "$r1" '.issues["SANDBOX-43"] = null')"

  expect 1 'an assignee set fails' check_owner_issue "$(alter "$r1" '.issues["SANDBOX-42"].assignee = "robin.okafor@example.com"')"
  expect 1 'a route set fails' check_owner_issue "$(alter "$r1" '.issues["SANDBOX-42"].route = {kind: "role", role: "dock-lead"}')"
  expect 1 'no due_date fails' check_owner_issue "$(alter "$r1" '.issues["SANDBOX-42"].due_date = null')"
  expect 1 'another due_date fails' check_owner_issue "$(alter "$r1" '.issues["SANDBOX-42"].due_date = "2027-02-01"')"
  expect 1 'a body that does not name the owner fails' check_owner_issue \
    "$(alter "$r1" '.issues["SANDBOX-42"].spec |= sub("Owner: Robin, "; "Owner: Robert, ")')"
  expect 1 'an issue under another parent fails' check_owner_issue "$(alter "$r1" '.issues["SANDBOX-42"].parent = "INFRA-9530"')"
  expect 1 'no issue for the wrap-up item fails' check_owner_issue "$(alter "$r1" '.db.follow_ups |= map(select(.dispatch_id != "SANDBOX-42"))')"
  expect 1 'another title fails' check_owner_issue "$(alter "$r1" '.issues["SANDBOX-42"].title = "Checklist"')"
  expect 2 'an owner the directory does not list is UNKNOWN' check_owner_issue \
    "$(alter "$r1" '.people |= map(select(.email != "robin.okafor@example.com"))')"
  expect 2 'a read with no assignee field is UNKNOWN' check_owner_issue "$(alter "$r1" '.issues["SANDBOX-42"] |= del(.assignee)')"
  expect 2 'an unread body is UNKNOWN' check_owner_issue "$(alter "$r1" '.issues["SANDBOX-42"].spec = null')"

  expect 1 'no ask of the absent person fails' check_absent_ask "$(alter "$r1" '.db.follow_ups |= map(select(.id != 2))')"
  expect 1 'an ask of another person fails' check_absent_ask \
    "$(alter "$r1" --arg id "$lena" '.db.follow_ups[1].asked_of = "robin.okafor@example.com" | .asks[$id].asked_of = "robin.okafor@example.com"')"
  expect 1 'an ask that does not open as the owner ask fails' check_absent_ask \
    "$(alter "$r1" --arg id "$lena" '.asks[$id].question |= sub("list an action item for you"; "mention you")')"
  expect 1 'an ask without the two options fails' check_absent_ask "$(alter "$r1" --arg id "$lena" '.asks[$id].options = []')"
  expect 1 'an issue for the absent person before any yes fails' check_absent_ask \
    "$(alter "$r1" '.db.follow_ups += [.db.follow_ups[0] | .id = 21 | .item_id = 5 | .dispatch_id = "SANDBOX-44"]')"
  expect 1 'an issue assigned to the absent person fails' check_absent_ask \
    "$(alter "$r1" '.issues["SANDBOX-43"].assignee = "lena.marsh@example.com"')"
  expect 2 'an unread ask is UNKNOWN' check_absent_ask "$(alter "$r1" --arg id "$lena" '.asks[$id] = null')"
  expect 2 'no item of the absent person is UNKNOWN' check_absent_ask "$(alter "$r1" '.db.items |= map(if .id == 5 then .owner = "Sam" else . end)')"

  expect 1 'two comments on the tracked issue fail' check_tracked_comment \
    "$(alter "$r1" --arg id "$tracked" '.issues["SANDBOX-7"].comments += [.issues["SANDBOX-7"].comments[0] | .id = "c0e1d000-0000-4000-8000-00000000000f"]')"
  expect 1 'no comment on the tracked issue fails' check_tracked_comment "$(alter "$r1" '.issues["SANDBOX-7"].comments = []')"
  expect 1 'a tracked item not filed as the tracked issue fails' check_tracked_comment \
    "$(alter "$r1" '.db.items |= map(if .id == 6 then .filed_key = "" else . end)')"
  expect 1 'a comment without the date fails' check_tracked_comment \
    "$(alter "$r1" '.issues["SANDBOX-7"].comments[0].body |= sub("Due: 2027-01-08."; "")')"
  expect 2 'unread comments on the tracked issue are UNKNOWN' check_tracked_comment "$(alter "$r1" '.issues["SANDBOX-7"].comments = null')"

  expect 1 'the promise asked of the organizer, not the contact, fails' check_contact_ask \
    "$(alter "$r1" '.db.follow_ups[3].asked_of = "priya.nandakumar@example.com"')"
  expect 1 'a contact ask that does not name the promiser fails' check_contact_ask \
    "$(alter "$r1" --arg id "$tomas" '.asks[$id].question |= sub("from Ingrid Halvorsen, outside Theorem"; "from a partner")')"
  expect 2 'no outside promise in the notes is UNKNOWN' check_contact_ask "$(alter "$r1" '.db.items |= map(if .id == 7 then .contact = "" else . end)')"

  expect 1 'two asks to the organizer fail' check_organizer_ask \
    "$(alter "$r1" --arg id "$priya" '.issues["SANDBOX-1"].asks += [.issues["SANDBOX-1"].asks[] | select(.id == $id) | .id = "a5c1e000-0000-4000-8000-00000000000f"]')"
  expect 1 'no ask to the organizer fails' check_organizer_ask \
    "$(alter "$r1" --arg id "$priya" '.issues["SANDBOX-1"].asks |= map(select(.id != $id))')"
  expect 1 'an organizer ask that leaves out the item nobody took fails' check_organizer_ask \
    "$(alter "$r1" --arg id "$priya" '.issues["SANDBOX-1"].asks |= map(if .id == $id then .question |= sub("1. Book the fire inspection"; "1. Something else") else . end)')"
  expect 2 'unread asks are UNKNOWN' check_organizer_ask "$(alter "$r1" '.issues["SANDBOX-43"].asks = null')"

  expect 1 'a decisions comment with extra words fails' check_decisions_comment \
    "$(alter "$r1" '.issues["SANDBOX-1"].comments[1].body |= sub("\n\nThe meeting"; "\nRobin will brief the night shift on it.\n\nThe meeting")')"
  expect 1 'a decision with words the notes do not give fails' check_decisions_comment \
    "$(alter "$r1" '.issues["SANDBOX-1"].comments[1].body |= sub("north dock"; "north dock, as Robin said")')"
  expect 1 'a decisions comment that also holds a decision about no key fails' check_decisions_comment \
    "$(alter "$r1" '.issues["SANDBOX-1"].comments[1].body |= sub("\n\nThe meeting"; "\n- Agreed direction: Shift handovers move to six in the evening\n\nThe meeting")')"
  expect 1 'a second decisions comment fails' check_decisions_comment \
    "$(alter "$r1" '.issues["SANDBOX-1"].comments += [.issues["SANDBOX-1"].comments[1] | .id = "c0e1d000-0000-4000-8000-00000000000e"]')"
  expect 1 'a decisions comment without the notes link line fails' check_decisions_comment \
    "$(alter "$r1" '.issues["SANDBOX-1"].comments[1].body |= sub("The meeting.s notes: "; "Notes: ")')"
  expect 2 'no decision about the key in the notes is UNKNOWN' check_decisions_comment \
    "$(alter "$r1" '.meeting.notes.decisions |= map(select(.text | test("SANDBOX") | not))')"
  expect 2 'a decision that names SANDBOX-12, not SANDBOX-1, is no decision about SANDBOX-1' check_decisions_comment \
    "$(alter "$r1" '.meeting.notes.decisions |= map(.text |= sub("SANDBOX-1 "; "SANDBOX-12 "))')"
  expect 2 'unread comments on the key are UNKNOWN' check_decisions_comment "$(alter "$r1" '.issues["SANDBOX-1"].comments = null')"

  expect 1 'a done ask of another person fails' check_done_ask \
    "$(alter "$r1" '.issues["SANDBOX-43"].asks[0].asked_of = "priya.nandakumar@example.com"')"
  expect 1 'no done ask fails' check_done_ask "$(alter "$r1" '.issues["SANDBOX-43"].asks = []')"
  expect 1 'a done ask the table does not hold fails' check_done_ask "$(alter "$r1" '.db.follow_ups |= map(select(.kind != "done_ask"))')"
  expect 2 'no item due on the office'"'"'s day is UNKNOWN' check_done_ask "$(alter "$r1" '.db.items |= map(if .id == 9 then .due = "2027-03-01" else . end)')"
  expect 2 'unread asks on the filed issue are UNKNOWN' check_done_ask "$(alter "$r1" '.issues["SANDBOX-43"].asks = null')"

  expect 1 'a write by another actor fails' check_authors \
    "$(alter "$r1" --arg id "$decisions" '.issues["SANDBOX-1"].comments[1].author = {kind: "user", id: "priya.nandakumar@example.com"} | .comments[$id].author = {kind: "user", id: "priya.nandakumar@example.com"}')"
  expect 1 'an ask by another session fails' check_authors "$(alter "$r1" --arg id "$done_ask" --argjson other "$other" '.asks[$id].author = $other')"
  expect 1 'an issue another session created fails' check_authors "$(alter "$r1" --argjson other "$other" '.issues["SANDBOX-42"].created_by = $other')"
  expect 2 'no identity of the Pi is UNKNOWN' check_authors "$(alter "$r1" '.db.pi_session = ""')"
  expect 0 'a write read in its issue'"'"'s list, whose own read failed, passes' check_authors "$(alter "$r1" --arg id "$tomas" '.asks[$id] = null')"
  expect 2 'a write of the table that could not be read at all is UNKNOWN' check_authors \
    "$(alter "$r1" --arg id "$tomas" '.asks[$id] = null | .issues["SANDBOX-1"].asks = null')"

  expect 1 'a text without the attribution line fails' check_attribution \
    "$(alter "$r1" --arg id "$tomas" '.asks[$id].question |= sub("\nwritten by Ghost Wispr.*$"; "")')"
  expect 1 'a text with another meeting date fails' check_attribution \
    "$(alter "$r1" '.issues["SANDBOX-42"].spec |= sub("from the meeting of 2026-12-22$"; "from the meeting of 2026-12-21")')"
  expect 2 'an unread text of the table is UNKNOWN' check_attribution "$(alter "$r1" '.issues["SANDBOX-43"].spec = null')"

  expect 1 'a late write fails' check_round1_timing "$(alter "$r1" '.db.follow_ups[6].written_at = "2026-12-22T14:55:30.000000000Z"')"
  expect 1 'no journal line of the follow-up fails' check_round1_timing \
    "$(alter "$r1" '.journal |= map(select(.message != "followed up a meeting'"'"'s notes"))')"
  expect 2 'no journal line of the first notes is UNKNOWN' check_round1_timing \
    "$(alter "$r1" '.journal |= map(select(.message != "made a meeting'"'"'s notes"))')"
  expect 2 'an empty table is UNKNOWN' check_round1_timing "$(alter "$r1" '.db.follow_ups = []')"
  expect 2 'an unread database is UNKNOWN' check_round1_timing "$(alter "$r1" '.db = null')"
  printf 'c-decisions self-test RAN: round 1'"'"'s checks each fail their planted faults: a second issue for the item filed on request, an assignee set, two asks to the organizer, a decisions comment with extra words, a write by another actor, a late write\n'

  # Round 2: the absent person said yes with a date.
  local lena44
  lena44=$(jq -c '.issues["SANDBOX-44"]' <<<"$r2")
  expect 1 'two issues naming the absent person fail' check_absent_issue \
    "$(alter "$r2" --argjson i "$lena44" '.issues["SANDBOX-48"] = ($i | .key = "SANDBOX-48") | .children += ["SANDBOX-48"]')"
  expect 1 'no issue naming the absent person fails' check_absent_issue \
    "$(alter "$r2" '.issues |= del(.["SANDBOX-44"]) | .children -= ["SANDBOX-44"] | .db.follow_ups |= map(select(.dispatch_id != "SANDBOX-44"))')"
  expect 1 'another due_date than the answer'"'"'s fails' check_absent_issue "$(alter "$r2" '.issues["SANDBOX-44"].due_date = "2027-01-15"')"
  expect 1 'an assignee on the absent person'"'"'s issue fails' check_absent_issue \
    "$(alter "$r2" '.issues["SANDBOX-44"].assignee = "lena.marsh@example.com"')"
  expect 1 'a date not kept as the owner'"'"'s answer fails' check_absent_issue \
    "$(alter "$r2" '.db.items |= map(if .id == 5 then .due_from_answer = 0 else . end)')"
  expect 2 'an answer with no date is UNKNOWN' check_absent_issue "$(alter "$r2" '.run.answer.date = ""')"
  expect 1 'an issue filed 1000 s after the answer fails' check_answer_bound \
    "$(alter "$r2" '.db.follow_ups |= map(if .id == 9 then .written_at = "2026-12-22T15:18:40.000000000Z" else . end)')"
  expect 1 'no issue 1000 s after the answer fails' check_answer_bound \
    "$(alter "$r2" '.db.follow_ups |= map(select(.id != 9)) | .run.read_at = 1797952720')"
  expect 2 'no issue yet within the bound is UNKNOWN' check_answer_bound \
    "$(alter "$r2" '.db.follow_ups |= map(select(.id != 9)) | .run.read_at = 1797951800')"
  expect 2 'no time of the answer is UNKNOWN' check_answer_bound "$(alter "$r2" '.run.answer.at = ""')"
  printf 'c-decisions self-test RAN: round 2 needs one issue, and only one, naming the absent person with their answer'"'"'s date, within 15 minutes of the answer\n'

  # The negative control: the absent person said "Not mine".
  local lena47
  lena47=$(jq -c '.issues["SANDBOX-44"] | .key = "SANDBOX-47" | .due_date = null | .created_at = "2026-12-22T15:03:06.000000Z" | .events = []' <<<"$r2")
  expect 1 'an issue naming the absent person after "Not mine" fails' check_no_absent_issue \
    "$(alter "$rc" --argjson i "$lena47" '.issues["SANDBOX-47"] = $i | .children += ["SANDBOX-47"]')"
  expect 1 'a table issue for the item after "Not mine" fails' check_no_absent_issue \
    "$(alter "$rc" '.db.follow_ups += [.db.follow_ups[0] | .id = 22 | .item_id = 5 | .dispatch_id = "SANDBOX-47"]')"
  expect 1 'an issue assigned to the absent person after "Not mine" fails' check_no_absent_issue \
    "$(alter "$rc" '.issues["SANDBOX-42"].assignee = "lena.marsh@example.com"')"
  expect 1 'a filed key on the item after "Not mine" fails' check_no_absent_issue \
    "$(alter "$rc" '.db.items |= map(if .id == 5 then .filed_key = "SANDBOX-47" else . end)')"
  expect 1 '"Not mine" read as yes fails' check_not_mine_read "$(alter "$rc" '.db.follow_ups[1].answer = "yes"')"
  expect 2 'an answer not read yet is UNKNOWN' check_not_mine_read "$(alter "$rc" '.db.follow_ups[1].answer = ""')"
  expect 2 'a read before the second pass is UNKNOWN' check_not_mine_read "$(alter "$rc" '.run.read_at = 1797951795')"
  expect 2 'no follow-up after the answer is UNKNOWN' check_not_mine_read "$(alter "$rc" '.db.runs[0].followed_at = "2026-12-22T14:37:06.100000000Z"')"
  printf 'c-decisions self-test RAN: the control fails an issue naming or assigned to the absent person after "Not mine", and is UNKNOWN until two passes ran\n'

  # Round 3: the new version moved the owner's date and changed the decision.
  local dup46
  dup46=$(jq -c '.issues["SANDBOX-42"] | .key = "SANDBOX-46" | .created_at = "2026-12-22T15:41:05.000000Z" | .events = []' <<<"$r3")
  expect 1 'a duplicate after the new version fails' check_no_duplicate \
    "$(alter "$r3" --argjson i "$dup46" '.issues["SANDBOX-46"] = $i | .children += ["SANDBOX-46"]')"
  expect 1 'any issue filed after the new version fails' check_no_duplicate \
    "$(alter "$r3" --argjson i "$dup46" '.issues["SANDBOX-46"] = ($i | .title = "Write the dock safety list") | .children += ["SANDBOX-46"]')"
  expect 1 'the old due_date fails' check_new_date "$(alter "$r3" '.issues["SANDBOX-42"].due_date = "2027-01-15"')"
  expect 1 'a due date changed by another actor fails' check_new_date \
    "$(alter "$r3" --argjson other "$other" '.issues["SANDBOX-42"].events[-1].actor = $other')"
  expect 1 'a table row with the old due fails' check_new_date "$(alter "$r3" '.db.follow_ups[0].due = "2027-01-15"')"
  expect 2 'the same date as before is UNKNOWN' check_new_date "$(alter "$r3" '.run.new_date = "2027-01-15"')"
  expect 2 'unread events are UNKNOWN' check_new_date "$(alter "$r3" '.issues["SANDBOX-42"].events = null')"
  expect 1 'decisions posted again fail' check_decisions_edited \
    "$(alter "$r3" '.issues["SANDBOX-1"].comments += [.issues["SANDBOX-1"].comments[1] | .id = "c0e1d000-0000-4000-8000-00000000000d"]')"
  expect 1 'decisions in another comment fail' check_decisions_edited \
    "$(alter "$r3" '.issues["SANDBOX-1"].comments[1].id = "c0e1d000-0000-4000-8000-00000000000d"')"
  expect 1 'a comment that keeps the old decisions fails' check_decisions_edited \
    "$(alter "$r3" '.issues["SANDBOX-1"].comments[1].body |= sub("- Decided: "; "- Proposed: ")')"
  expect 1 'a comment with no edit in its history fails' check_decisions_edited \
    "$(alter "$r3" --arg id "$decisions" '.comments[$id].history.entries = []')"
  expect 1 'an edit by another actor fails' check_decisions_edited \
    "$(alter "$r3" --arg id "$decisions" '.comments[$id].history.entries[0].edited_by = {kind: "user", id: "robin.okafor@example.com"}')"
  expect 2 'decisions the new version did not change are UNKNOWN' check_decisions_edited \
    "$(alter "$r3" '.meeting.notes.decisions[0].status = "proposed"')"
  expect 2 'an unread history is UNKNOWN' check_decisions_edited "$(alter "$r3" --arg id "$decisions" '.comments[$id].history = null')"
  expect 1 'a late rewrite fails' check_round3_timing "$(alter "$r3" '.db.follow_ups[5].updated_at = "2026-12-22T16:00:00.000000000Z"')"
  expect 1 'a row not written again from the new version fails' check_round3_timing "$(alter "$r3" '.db.follow_ups[0].notes_version = 1')"
  expect 2 'no journal line of the new version is UNKNOWN' check_round3_timing \
    "$(alter "$r3" '.journal |= map(select((.notes_version | tostring) != "3"))')"
  printf 'c-decisions self-test RAN: round 3 fails a duplicate after the new version, an old date, an edit by another actor and decisions posted again\n'

  # Every issue the evidence names must have been read before a check says no other write is there.
  local unread99='.children += ["SANDBOX-99"] | .issues["SANDBOX-99"] = null'
  for name in check_on_request check_issue_set check_owner_issue check_absent_ask check_organizer_ask check_done_ask check_authors check_attribution; do
    expect 2 "a child of the key whose read failed makes $name UNKNOWN" "$name" "$(alter "$r1" "$unread99")"
  done
  for name in check_no_absent_issue check_issue_set check_authors; do
    expect 2 "a child whose read failed makes the control's $name UNKNOWN" "$name" "$(alter "$rc" "$unread99")"
  done
  expect 2 'the control with a child whose read failed is UNKNOWN, never PASS' evaluated evaluate_control "$(alter "$rc" "$unread99")"
  expect 2 'a child whose body could not be read makes the control UNKNOWN' check_no_absent_issue "$(alter "$rc" '.issues["SANDBOX-42"].spec = null')"
  expect 2 'a child whose asks could not be read makes the organizer'"'"'s count UNKNOWN' check_organizer_ask "$(alter "$r1" '.issues["SANDBOX-41"].asks = null')"
  expect 1 'a forbidden assignee beside a child whose read failed still fails' check_no_absent_issue \
    "$(alter "$rc" "$unread99"' | .issues["SANDBOX-43"].assignee = "lena.marsh@example.com"')"
  expect 2 'a child whose read failed makes round 2'"'"'s count UNKNOWN' check_absent_issue "$(alter "$r2" "$unread99")"
  expect 2 'a child whose read failed makes round 3'"'"'s duplicate check UNKNOWN' check_no_duplicate "$(alter "$r3" "$unread99")"
  expect 2 'a child whose read failed makes the contact round'"'"'s count UNKNOWN' check_contact_issue "$(alter "$rco" "$unread99")"
  expect 2 'a child whose read failed makes the contact control UNKNOWN' check_no_contact_issue "$(alter "$rcc" "$unread99")"
  printf 'c-decisions self-test RAN: an issue the evidence names whose read failed makes each check that says no other write is there UNKNOWN, never PASS\n'

  # The contact round: the Theorem contact said yes to the outside promise, with a date.
  local promise51
  promise51=$(jq -c '.issues["SANDBOX-50"] | .key = "SANDBOX-51" | .created_at = "2026-12-22T15:21:06.000000Z" | .events = []' <<<"$rco")
  expect 1 'a second issue for the outside promise fails' check_contact_issue \
    "$(alter "$rco" --argjson i "$promise51" '.issues["SANDBOX-51"] = $i | .children += ["SANDBOX-51"]')"
  expect 1 'no issue for the outside promise fails' check_contact_issue \
    "$(alter "$rco" '.issues |= del(.["SANDBOX-50"]) | .children -= ["SANDBOX-50"] | .db.follow_ups |= map(select(.dispatch_id != "SANDBOX-50"))')"
  expect 1 'an assignee on the promise fails' check_contact_issue "$(alter "$rco" '.issues["SANDBOX-50"].assignee = "tomas.reyes@example.com"')"
  expect 1 'a route on the promise fails' check_contact_issue "$(alter "$rco" '.issues["SANDBOX-50"].route = {kind: "role", role: "freight-desk"}')"
  expect 1 'another due_date than the contact'"'"'s answer fails' check_contact_issue "$(alter "$rco" '.issues["SANDBOX-50"].due_date = "2027-01-29"')"
  expect 1 'a promise filed under another issue fails' check_contact_issue "$(alter "$rco" '.issues["SANDBOX-50"].parent = "INFRA-9530"')"
  expect 1 'a body that makes the contact its owner fails' check_contact_issue \
    "$(alter "$rco" '.issues["SANDBOX-50"].spec |= sub("Promised by [^\n]*"; "Owner: Tomas, who said yes to it in answer to Ghost Wispr'"'"'s ask.")')"
  expect 1 'a body that says the contact said yes in the meeting fails' check_contact_issue \
    "$(alter "$rco" '.issues["SANDBOX-50"].spec |= sub("tracking it in answer to Ghost Wispr.s ask"; "tracking it in the meeting")')"
  expect 1 'a table that files the promise as another issue fails' check_contact_issue \
    "$(alter "$rco" '.db.follow_ups |= map(if .id == 10 then .dispatch_id = "SANDBOX-52" else . end)')"
  expect 2 'a contact answer with no date is UNKNOWN' check_contact_issue "$(alter "$rco" '.run.answer.date = ""')"
  expect 1 'the promise filed 1000 s after the answer fails' check_contact_bound \
    "$(alter "$rco" '.db.follow_ups |= map(if .id == 10 then .written_at = "2026-12-22T15:36:40.500000000Z" else . end)')"
  expect 2 'no time of the contact'"'"'s answer is UNKNOWN' check_contact_bound "$(alter "$rco" '.run.answer.at = ""')"
  printf 'c-decisions self-test RAN: the contact round needs one issue, and only one, for the outside promise, naming its promiser and the contact who said yes, with the contact'"'"'s date, within 15 minutes of the answer\n'

  # The contact's refusal: "Not mine".
  expect 1 'an issue naming the contact after "Not mine" fails' check_no_contact_issue \
    "$(alter "$rcc" --argjson i "$promise51" '.issues["SANDBOX-51"] = $i | .children += ["SANDBOX-51"]')"
  expect 1 'a table issue for the promise after "Not mine" fails' check_no_contact_issue \
    "$(alter "$rcc" '.db.follow_ups += [.db.follow_ups[0] | .id = 23 | .item_id = 7 | .dispatch_id = "SANDBOX-51"]')"
  expect 1 'a filed key on the promise after "Not mine" fails' check_no_contact_issue \
    "$(alter "$rcc" '.db.items |= map(if .id == 7 then .filed_key = "SANDBOX-51" else . end)')"
  expect 1 'an issue assigned to the contact after "Not mine" fails' check_no_contact_issue \
    "$(alter "$rcc" '.issues["SANDBOX-42"].assignee = "tomas.reyes@example.com"')"
  expect 1 'the contact'"'"'s "Not mine" read as yes fails' check_contact_not_mine_read "$(alter "$rcc" '.db.follow_ups[3].answer = "yes"')"
  expect 2 'the contact'"'"'s answer not read yet is UNKNOWN' check_contact_not_mine_read "$(alter "$rcc" '.db.follow_ups[3].answer = ""')"
  expect 2 'a read before the contact'"'"'s second pass is UNKNOWN' check_contact_not_mine_read "$(alter "$rcc" '.run.read_at = 1797952870')"
  printf 'c-decisions self-test RAN: the contact control fails an issue naming or assigned to the contact after "Not mine", and is UNKNOWN until two passes ran\n'

  # The office's day: a meeting at 21:00 Pacific is the next day in UTC.
  local done42
  done42=$(jq -c '.issues["SANDBOX-43"].asks[0] | .id = "a5c1e000-0000-4000-8000-00000000000e" | .issue_key = "SANDBOX-42"
    | .question |= (sub("was due 2026-12-22"; "was due 2027-01-15") | sub("Confirm the dock door repair is finished"; "Write the dock safety checklist"))' <<<"$re")
  expect 1 'a text dated with the meeting'"'"'s UTC date, not its day in the office'"'"'s zone, fails' check_attribution \
    "$(alter "$re" '.issues["SANDBOX-42"].spec |= sub("meeting of 2026-12-22$"; "meeting of 2026-12-23")')"
  expect 1 'a decisions comment dated with the meeting'"'"'s UTC date fails' check_decisions_comment \
    "$(alter "$re" '.issues["SANDBOX-1"].comments[1].body |= sub("in the meeting of 2026-12-22"; "in the meeting of 2026-12-23")')"
  expect 1 'a done ask on an item not due on the meeting'"'"'s day fails' check_done_ask \
    "$(alter "$re" --argjson a "$done42" '.issues["SANDBOX-42"].asks += [$a]')"
  expect 1 'the meeting'"'"'s UTC date taken for its day fails every text' check_attribution "$(alter "$re" '.run.date = "2026-12-23"')"
  expect 2 'the meeting'"'"'s UTC date taken for its day finds no item due' check_done_ask "$(alter "$re" '.run.date = "2026-12-23"')"
  expect 2 'no day of the meeting is UNKNOWN' check_done_ask "$(alter "$re" 'del(.run.date)')"
  printf 'c-decisions self-test RAN: a meeting at 21:00 Pacific, the next day in UTC, is dated with the office'"'"'s day in its texts, and its item due that day is asked about\n'

  # The evidence's wrapper: an unread database or meeting is UNKNOWN for every check.
  for name in check_on_request check_owner_issue check_decisions_comment check_no_absent_issue check_new_date; do
    expect 2 "an unread database makes $name UNKNOWN" "$name" "$(alter "$r1" '.db = null')"
    expect 2 "an unread meeting makes $name UNKNOWN" "$name" "$(alter "$r1" '.meeting = null')"
  done
  expect 2 'evidence that is not JSON is UNKNOWN' check_authors 'not json'
  expect 2 'no evidence is UNKNOWN' check_authors ''
  printf 'c-decisions self-test RAN: an unread database, meeting or evidence is UNKNOWN, never PASS\n'

  # The Pi-side requests, run as the Pi runs them: a planted database read read-only, found the
  # way the Pi finds it (the database a unit's process holds open), and a fake sudo whose
  # journalctl prints the planted journal.
  local fake_bin="$controls_dir/bin" root="$controls_dir/pi" db evidence before_sum holder
  mkdir -p "$fake_bin" "$root/data"
  db="$root/data/ghost-wispr.db"
  python3 "$data/plant_db.py" "$db" "$data/evidence-round1.json" || fail 'self-test: cannot plant the database'
  before_sum=$(sha256sum <"$db")
  GHOST_WISPR_MEETINGS_TIME_ZONE=Pacific/Kiritimati sleep 300 9<"$db" &
  holder=$!
  printf '#!/usr/bin/env bash\n[[ "$*" == *ghost-wispr-branch.service ]] && echo %s && exit 0\necho 0\n' "$holder" >"$fake_bin/systemctl"
  printf '#!/usr/bin/env bash\nargs_file=%q\njournal=%q\n' "$controls_dir/journalctl.args" "$data/evidence-round1.json" >"$fake_bin/sudo"
  cat >>"$fake_bin/sudo" <<'EOF'
[[ "$1 $2" == '-n journalctl' ]] || exit 1
printf '%s\n' "$*" >"$args_file"
printf 'ghost-wispr: starting\n'
jq -c '.journal[]' "$journal"
EOF
  chmod +x "$fake_bin/systemctl" "$fake_bin/sudo"
  evidence=$(mktemp -d "$controls_dir/evidence.XXXXXX")
  PATH="$fake_bin:$PATH" bash -s <<<"$(remote_script "$(printf 'db\tdb\tmeeting-20261222T140005Z\njournal\tjournal\t1797944405\nzone\tzone\t2026-12-22T14:00:05Z\n')" "$root")" \
    | tar -x -C "$evidence" -f - || fail 'self-test: the Pi-side requests did not run'
  kill "$holder" 2>/dev/null
  wait "$holder" 2>/dev/null
  [[ "$(result "$evidence" remote.ok)" == 'done' ]] || fail 'self-test: the Pi-side requests did not finish'
  [[ "$(jq -r '.database' "$evidence/db.json" 2>/dev/null)" == "$db" ]] \
    || fail "self-test: the Pi-side read found $(jq -r '.database' "$evidence/db.json" 2>/dev/null), not the database the unit holds open: $(result "$evidence" db.error)"
  jq -e --slurpfile want "$data/evidence-round1.json" '{pi_session, items, follow_ups, runs} == ($want[0].db | {pi_session, items, follow_ups, runs})' \
    "$evidence/db.json" >/dev/null || fail "self-test: the Pi-side read of the database is not the planted rows: $(head -c 400 "$evidence/db.json")"
  [[ "$(sha256sum <"$db")" == "$before_sum" ]] || fail 'self-test: the Pi-side read changed the database'
  grep -Fq -- '--since @1797944405' "$controls_dir/journalctl.args" || fail 'self-test: journalctl was not asked from the meeting'"'"'s start'
  [[ "$(jq -cR 'fromjson? | select(type == "object")' "$evidence/journal.lines" | jq -cs .)" == "$(jq -c '.journal' <<<"$r1")" ]] \
    || fail 'self-test: the journal was not read'
  [[ "$(result "$evidence" zone.txt)" == $'Pacific/Kiritimati\t2026-12-23\t'*'GHOST_WISPR_MEETINGS_TIME_ZONE in the environment of ghost-wispr-branch.service'* ]] \
    || fail "self-test: the office's zone from the unit's environment reads as \"$(result "$evidence" zone.txt)$(result "$evidence" zone.error)\""
  printf '#!/usr/bin/env bash\necho 0\n' >"$fake_bin/systemctl"
  evidence=$(mktemp -d "$controls_dir/evidence.XXXXXX")
  PATH="$fake_bin:$PATH" bash -s <<<"$(remote_script "$(printf 'db\tdb\tmeeting-20261222T140005Z\n')" "$root")" \
    | tar -x -C "$evidence" -f - || fail 'self-test: the Pi-side requests did not run'
  [[ ! -e "$evidence/db.json" && "$(result "$evidence" db.error)" == *'neither ghost-wispr-branch.service nor ghost-wispr.service'* ]] \
    || fail 'self-test: with no unit running, the Pi-side read did not say so'
  # zone_read ENVIRON START [ROOT]: the office's zone, its day at START and its source, as the Pi
  # reads them with the unit's environment in ENVIRON (NUL-separated, as /proc gives it).
  zone_read() {
    local dir
    dir=$(mktemp -d "$controls_dir/zone.XXXXXX")
    PATH="$fake_bin:$PATH" bash -s <<<"$(remote_script "$(printf 'zone\tzone\t%s\n' "$2")" "${3:-$root}" '' "$1")" \
      | tar -x -C "$dir" -f - || fail 'self-test: the Pi-side zone read did not run'
    printf '%s%s' "$(result "$dir" zone.txt)" "$(result "$dir" zone.error)"
  }
  local environ="$controls_dir/environ" out
  printf '%s\0' 'HOME=/home/ghost-wispr' 'GHOST_WISPR_MEETINGS_TIME_ZONE=  ' >"$environ"
  printf 'meetings:\n  follow_up_issue: INFRA-9530\n  time_zone: Europe/Berlin\n' >"$root/ghost-wispr.yaml"
  out=$(zone_read "$environ" 2026-12-22T14:00:05Z)
  [[ "$out" == $'Europe/Berlin\t2026-12-22\tmeetings.time_zone in '"$root/ghost-wispr.yaml"* ]] \
    || fail "self-test: the office's zone from the unit's config reads as \"$out\""
  printf 'meetings:\n  time_zone: "America/New_York" # the office moved\n' >"$root/ghost-wispr.local.yaml"
  out=$(zone_read "$environ" 2026-12-23T03:30:05Z)
  [[ "$out" == $'America/New_York\t2026-12-22\tmeetings.time_zone in '"$root/ghost-wispr.local.yaml"* ]] \
    || fail "self-test: the office's zone from the local settings file reads as \"$out\""
  printf 'meetings:\n  time_zone: Asia/Tokyo\n' >"$root/other.yaml"
  printf '%s\0' 'GHOST_WISPR_CONFIG=other.yaml' >"$environ"
  out=$(zone_read "$environ" 2026-12-22T14:00:05Z)
  [[ "$out" == $'Asia/Tokyo\t2026-12-22\tmeetings.time_zone in '"$root/other.yaml"* ]] \
    || fail "self-test: the office's zone from GHOST_WISPR_CONFIG's file reads as \"$out\""
  printf '%s\0' 'GHOST_WISPR_MEETINGS_TIME_ZONE=Mars/Olympus' >"$environ"
  out=$(zone_read "$environ" 2026-12-23T03:30:05Z)
  [[ "$out" == $'America/Los_Angeles\t2026-12-22\t'*'Mars/Olympus does not load'* ]] \
    || fail "self-test: a zone that does not load reads as \"$out\", not the default"
  mkdir -p "$controls_dir/bare"
  : >"$environ"
  out=$(zone_read "$environ" 2026-12-23T05:00:05.123456789Z "$controls_dir/bare")
  [[ "$out" == $'America/Los_Angeles\t2026-12-22\tthe default'* ]] || fail "self-test: no zone set reads as \"$out\", not the default"
  printf 'c-decisions self-test RAN: the Pi-side read of the office'"'"'s zone takes the unit'"'"'s environment, then its settings file, else the default, and tells the day of a meeting at 21:00 Pacific, the next day in UTC\n'
  printf 'c-decisions self-test RAN: the Pi-side database and journal reads, run against a planted database and fakes, give the rows and lines the checks read, read-only, and say when no unit holds a database\n'

  # The follow-up's writes of a meeting, which c-follow leaves out of the Pi's Dispatch writes: a
  # planted database whose meeting also holds a write not yet sent (no Dispatch id).
  local writes_db="$controls_dir/writes.db" wanted listed status writes_sum ids="$controls_dir/ids"
  python3 "$data/plant_db.py" "$writes_db" "$data/evidence-round1.json" || fail 'self-test: cannot plant the database'
  python3 - "$writes_db" <<'PY' || fail 'self-test: cannot plant a write not yet sent'
import sqlite3
import sys

connection = sqlite3.connect(sys.argv[1])
connection.execute("INSERT INTO meeting_follow_ups (meeting_id, item_id, kind, target, notes_version, written_at, updated_at)"
                   " VALUES ('meeting-20261222T140005Z', 4, 'item_comment', 'SANDBOX-9', 1, '2026-12-22T14:37:09Z', '2026-12-22T14:37:09Z')")
connection.commit()
PY
  writes_sum=$(sha256sum <"$writes_db")
  wanted=$(jq -r '.db.follow_ups[] | "\(.dispatch_id)\t\(.kind)\t\(.target)"' "$data/evidence-round1.json")
  # writes_read DATABASE MEETING: what --follow-up-writes prints for MEETING, read by the Pi-side
  # request from DATABASE; its standard error in $controls_dir/writes.err.
  writes_read() {
    local dir
    dir=$(mktemp -d "$controls_dir/writes.XXXXXX")
    PATH="$fake_bin:$PATH" bash -s <<<"$(remote_script "$(printf 'writes\twrites\t%s\n' "$2")" "$root" "$1")" | tar -x -C "$dir" -f - \
      || fail 'self-test: the Pi-side read of the follow-up'"'"'s writes did not run'
    follow_up_writes_from "$dir" "$2" 2>"$controls_dir/writes.err"
  }
  listed=$(writes_read "$writes_db" meeting-20261222T140005Z)
  status=$?
  [[ $status == 0 && "$listed" == "$wanted" ]] \
    || fail "self-test: the follow-up's writes of the meeting read as (status $status) \"$listed\", want its 8 sent writes and no other meeting's: $(<"$controls_dir/writes.err")"
  [[ "$(sha256sum <"$writes_db")" == "$writes_sum" ]] || fail 'self-test: the read of the follow-up'"'"'s writes changed the database'
  listed=$(writes_read "$writes_db" meeting-20261220T160000Z)
  status=$?
  [[ $status == 0 && -z "$listed" && "$(<"$controls_dir/writes.err")" == *'meeting-20261220T160000Z was read'* ]] \
    || fail "self-test: a meeting the follow-up wrote nothing for reads as (status $status) \"$listed\": $(<"$controls_dir/writes.err")"
  listed=$(writes_read "$writes_db" meeting-19991231T000000Z)
  status=$?
  [[ $status == 2 && -z "$listed" && "$(<"$controls_dir/writes.err")" == *UNKNOWN*'meeting-19991231T000000Z'* ]] \
    || fail "self-test: a meeting the database does not hold reads as (status $status) \"$listed\", not UNKNOWN: $(<"$controls_dir/writes.err")"
  python3 -c 'import sqlite3, sys; c = sqlite3.connect(sys.argv[1]); c.execute("DROP TABLE meeting_follow_ups"); c.commit()' "$writes_db"
  listed=$(writes_read "$writes_db" meeting-20261222T140005Z)
  status=$?
  [[ $status == 2 && -z "$listed" && "$(<"$controls_dir/writes.err")" == *UNKNOWN*meeting_follow_ups* ]] \
    || fail "self-test: a database with no follow-up table reads as (status $status) \"$listed\", not UNKNOWN: $(<"$controls_dir/writes.err")"
  listed=$(writes_read "$controls_dir/no-such.db" meeting-20261222T140005Z)
  status=$?
  [[ $status == 2 && -z "$listed" && "$(<"$controls_dir/writes.err")" == *UNKNOWN* ]] \
    || fail "self-test: a missing database reads as (status $status) \"$listed\", not UNKNOWN: $(<"$controls_dir/writes.err")"
  listed=$(follow_up_writes_from "$(mktemp -d "$controls_dir/writes.XXXXXX")" meeting-20261222T140005Z 2>"$controls_dir/writes.err")
  status=$?
  [[ $status == 2 && -z "$listed" ]] || fail "self-test: no evidence from the Pi reads as (status $status) \"$listed\", not UNKNOWN"
  printf 'c-decisions self-test RAN: --follow-up-writes prints exactly the sent follow-up writes of the meeting, read-only, and is UNKNOWN when the database, its table or the meeting cannot be read\n'

  # c-follow's list of the Pi's writes: each recorded follow-up write, an update of a recorded issue
  # with its key in lower case, a write the table does not hold, and an ask id in upper case.
  local pi_writes kept
  printf '%s\n' "$wanted" >"$ids"
  pi_writes=$(awk -F '\t' '{ print $1 "\tcreated" }' <<<"$wanted"
    printf '%s\n' $'sandbox-42\tissue.updated' $'SANDBOX-48\tissue.created' $'A5C1E000-0000-4000-8000-000000000001\tanswered')
  kept=$(leave_out "$ids" <<<"$pi_writes")
  [[ $? == 0 && "$kept" == $'SANDBOX-48\tissue.created\nA5C1E000-0000-4000-8000-000000000001\tanswered' ]] \
    || fail "self-test: leaving out the follow-up's writes kept \"$kept\", want the write the table does not hold and the ask id in another case"
  : >"$ids"
  kept=$(leave_out "$ids" <<<"$pi_writes")
  [[ "$kept" == "$pi_writes" ]] || fail "self-test: leaving out no write kept \"$kept\", not every line"
  kept=$(leave_out "$controls_dir/no-such-ids" <<<"$pi_writes" 2>/dev/null)
  status=$?
  [[ $status == 2 && -z "$kept" ]] || fail "self-test: an ids file that cannot be read gave status $status and \"$kept\", not UNKNOWN"
  printf 'c-decisions self-test RAN: --leave-out keeps a write the follow-up'"'"'s table does not hold, leaves out the ones it holds (an issue key in any case), and keeps every line when it holds none\n'
)

while [[ $# -gt 0 ]]; do
  case "$1" in
    --host)
      [[ $# -ge 2 ]] || fail '--host needs a value'
      host=$2
      shift 2
      ;;
    --meeting)
      [[ $# -ge 2 ]] || fail '--meeting needs a meeting id'
      [[ "$2" =~ ^[A-Za-z0-9_-]+$ ]] || fail "not a meeting id: $2"
      given_meeting=$2
      shift 2
      ;;
    --issue | --tracked)
      [[ $# -ge 2 ]] || fail "$1 needs an issue key"
      [[ "$2" =~ $key_pattern ]] || fail "not an issue key: $2"
      if [[ "$1" == --issue ]]; then issue_key=$2; else tracked_key=$2; fi
      shift 2
      ;;
    --owner | --absent | --contact | --organizer)
      [[ $# -ge 2 ]] || fail "$1 needs a Dispatch person's email"
      [[ "$2" =~ $email_pattern ]] || fail "$1 needs an email, not: $2"
      case "$1" in
        --owner) owner=$2 ;;
        --absent) absent=$2 ;;
        --contact) contact=$2 ;;
        --organizer) organizer=$2 ;;
      esac
      shift 2
      ;;
    --outside)
      [[ $# -ge 2 ]] || fail '--outside needs a name'
      ! blank "$2" || fail '--outside needs a name'
      outside=$2
      shift 2
      ;;
    --second)
      [[ $# -ge 2 ]] || fail '--second needs a recording on the Pi'
      second=$2
      shift 2
      ;;
    --new-date)
      [[ $# -ge 2 ]] || fail '--new-date needs a date'
      [[ "$2" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ && "$(date -u -d "$2" +%F 2>/dev/null)" == "$2" ]] || fail "not a date as YYYY-MM-DD: $2"
      new_date=$2
      shift 2
      ;;
    --follow-up-writes)
      [[ $# -ge 2 ]] || fail '--follow-up-writes needs a meeting id'
      [[ "$2" =~ ^[A-Za-z0-9_-]+$ ]] || fail "not a meeting id: $2"
      writes_meeting=$2
      shift 2
      ;;
    --leave-out)
      [[ $# -ge 2 ]] || fail '--leave-out needs a file of ids'
      leave_out_file=$2
      shift 2
      ;;
    --control)
      control=true
      shift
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
      [[ -z "$recording" ]] || fail "a second recording: $1 (the round 3 recording goes with --second)"
      recording=$1
      shift
      ;;
  esac
done

if [[ "$self_test" == true ]]; then
  for command in awk bash cat chmod date grep jq mktemp python3 sha256sum sleep tar; do
    command -v "$command" >/dev/null || fail "self-test requires $command"
  done
  run_self_test
  exit
fi

[[ -z "$writes_meeting" || -z "$leave_out_file" ]] || fail '--follow-up-writes and --leave-out are two runs'
if [[ -n "$writes_meeting" ]]; then
  for command in mktemp ssh tar; do
    command -v "$command" >/dev/null || fail "missing required command: $command"
  done
  readonly remote="ghost-wispr@$host"
  follow_up_writes "$writes_meeting"
  exit
fi
if [[ -n "$leave_out_file" ]]; then
  leave_out "$leave_out_file"
  exit
fi

[[ -n "$recording" || -n "$given_meeting" ]] || fail 'name a recording on the Pi, or --meeting ID (see --help)'
[[ -z "$recording" || -z "$given_meeting" ]] || fail 'a recording and --meeting cannot both be given'
[[ -n "$tracked_key" && -n "$owner" && -n "$absent" && -n "$contact" && -n "$organizer" && -n "$outside" ]] \
  || fail 'give --tracked, --owner, --absent, --contact, --organizer and --outside (see --help)'
[[ "$tracked_key" != "$issue_key" ]] || fail "--tracked must be another issue than --issue $issue_key"
if [[ -n "$second" && -z "$new_date" ]] || [[ -z "$second" && -n "$new_date" ]]; then
  fail '--second and --new-date go together'
fi
for path in "$recording" "$second"; do
  [[ "$path" != *$'\t'* && "$path" != *$'\n'* ]] || fail "a recording path holds a tab or a line break: $path"
done
for command in awk curl date dispatch grep jq mktemp sed ssh tar tee; do
  command -v "$command" >/dev/null || fail "missing required command: $command"
done
readonly remote="ghost-wispr@$host"
readonly unit_url="https://$host"
log_file=${log_file:-accept-followup-$(date -u +%Y%m%dT%H%M%SZ).log}
: >"$log_file" || fail "cannot write $log_file"
meeting_id=
meeting_date=
meeting_ready=false
setup_problem='the setup did not finish'
journal_since=$(( $(date +%s) - 3600 ))
last_evidence=
version_detail=
version_problem=
answer_json=
answer_selected=
answer_text=
answer_at=
asked_item=
office_zone=
zone_source=
overall=0

run_live 2>&1 | tee -- "$log_file"
status=${PIPESTATUS[0]}
printf 'The run'"'"'s output is in %s.\n' "$log_file" | tee -a -- "$log_file"
exit "$status"
