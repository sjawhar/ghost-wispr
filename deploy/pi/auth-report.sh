#!/usr/bin/env bash
# Report the API authorization's observe period on the office Pi (docs/pi-setup.md, "The API's
# authorization"). A member runs it from a tailnet device; it reads the Pi's journal over SSH as
# ghost-wispr, and changes nothing on the Pi.
#
#   deploy/pi/auth-report.sh [--since YYYY-MM-DD] [--until YYYY-MM-DD]
#
# The days are UTC days, from --since (default: 7 days before today) to --until (default:
# yesterday, the last whole day), both included. For each day it prints:
#   <day> AUTH-COUNT lines=<n> served=<kind:n,...> refused=<kind:n,...> sources=<range:n,...>
#       the sum of the day's hourly AUTH-COUNT lines;
#   <day> PARTIAL: no AUTH-COUNT line covers <HH:MM>Z to <HH:MM>Z, ...
#       when the lines do not cover the day whole (below): the first stretch they leave out;
#   <day> UNKNOWN: ...   when the day has no AUTH-COUNT line: the unit did not run, or did not log;
#   <day> AUTH-WOULD-REFUSE count=<n> kind=<k> principal=<p> route=<r> sources=<n> [addresses=...]
#       each caller the table would refuse, which must switch to an ID token or get a row before
#       auth.enforce turns on, with the number of its distinct source addresses; for a caller with no
#       identity (kind nobody or invalid) also those addresses, the first 10 in the order they came;
#   <day> AUTH-REFUSED count=<n> kind=<k> principal=<p> route=<r> status=<401|403>
#       each request the authorization refused.
# An AUTH-COUNT line counts the requests since the line before it: the authorizer writes one each
# hour and one when the unit stops. So the lines cover a day whole when no two lines in a row, from
# the last line before the day to the first line after it, are more than 65 minutes apart: an hour
# and 5 minutes for a restart. A stop that writes no last line (a crash, a kill), a restart that
# takes longer, or a day whose last hour no line has counted yet, leave a gap, and the day is
# PARTIAL: the report cannot tell a unit that was down from one that served requests it did not
# count, so it does not guess. The unit writes every AUTH- line whatever its log_level.
# Exit status: 0 when every day is covered whole and no caller would be refused, 1 when every day
# is covered whole and a caller would be refused, 2 for a usage error, 3 when a day is PARTIAL or
# UNKNOWN, the journal cannot be read, or an AUTH- line is of no form this report reads (a change
# of the authorizer's lines must not read as a clean report).
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir

usage_error() {
  printf 'auth-report: %s\nusage: deploy/pi/auth-report.sh [--since YYYY-MM-DD] [--until YYYY-MM-DD]\n' "$*" >&2
  exit 2
}

since=$(date -u -d '7 days ago' +%F)
until=$(date -u -d 'yesterday' +%F)
while (($# > 0)); do
  case $1 in
    --since | --until)
      (($# >= 2)) || usage_error "$1 needs a date"
      if [[ ! $2 =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] || ! date -u -d "$2" +%F >/dev/null 2>&1; then
        usage_error "$1 takes a date as YYYY-MM-DD, not '$2'"
      fi
      if [[ $1 == --since ]]; then since=$2; else until=$2; fi
      shift 2
      ;;
    *) usage_error "unknown argument '$1'" ;;
  esac
done
[[ $(date -u -d "$since" +%s) -le $(date -u -d "$until" +%s) ]] || usage_error "--since $since is after --until $until"

for command in date jq ssh; do
  command -v "$command" >/dev/null || usage_error "missing required command: $command"
done

# The office Pi's deployment settings (PI_HOST); GHOST_WISPR_PI_ENV names another file, as the
# tests do.
pi_env=${GHOST_WISPR_PI_ENV:-$script_dir/files/pi.env}
# shellcheck source=files/pi.env
source "$pi_env" || usage_error "cannot read the Pi deployment settings in $pi_env"
readonly PI="ghost-wispr@$PI_HOST"

days=()
day=$since
while [[ $(date -u -d "$day" +%s) -le $(date -u -d "$until" +%s) ]]; do
  days+=("$day")
  day=$(date -u -d "$day + 1 day" +%F)
done

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

# The Pi's side: the unit's journal from 2 hours before the report's first day to 2 hours after its
# last, so the lines that cover each end of a day are read too, as JSON entries, keeping only the
# lines that hold AUTH-, so a week of the app's log does not cross the network. It fails when
# journalctl fails; grep finding nothing is no failure.
status=0
ssh -o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$PI" \
  bash -s -- "$(date -u -d "$since - 1 day" +%F)" "$(date -u -d "$until + 1 day" +%F)" \
  >"$tmp/journal" 2>"$tmp/err" <<'REMOTE' || status=$?
set -u
sudo -n journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service "--since=$1 22:00:00 UTC" "--until=$2 02:00:00 UTC" \
  --no-pager --quiet --output=json --output-fields=MESSAGE | grep -F 'AUTH-'
codes=("${PIPESTATUS[@]}")
[ "${codes[0]}" -eq 0 ] || exit "${codes[0]}"
[ "${codes[1]}" -le 1 ] || exit "${codes[1]}"
REMOTE
if ((status != 0)); then
  printf 'auth-report: UNKNOWN: cannot read the journal of ghost-wispr.service on %s (exit %d): %s\n' \
    "$PI_HOST" "$status" "$(tr '\n' ' ' <"$tmp/err" | sed 's/ *$//')"
  exit 3
fi

# Each app line is a journal entry whose MESSAGE is the app's JSON log line, as logging.New writes
# it: the record's text is its "message" key, what the authorization logged. A MESSAGE that is not
# that JSON, and a message that does not begin with AUTH-, are not the authorization's.
jq -R -c 'fromjson? | select(type == "object")
  | (.__REALTIME_TIMESTAMP | tonumber?) as $us
  | (.MESSAGE | if type == "string" then (fromjson? // null) else null end) as $line
  | select($us != null and ($line | type) == "object" and ($line.message | type) == "string")
  | select($line.message | startswith("AUTH-"))
  | {at: ($us / 1000000 | floor), day: ($us / 1000000 | floor | strftime("%Y-%m-%d")), msg: $line.message}' \
  "$tmp/journal" >"$tmp/lines"

jq -r -s --args '
  def quoted: "\"(?:[^\"\\\\]|\\\\.)*\"";
  def principal: "(?:" + quoted + "|\\S+)";
  def pairs: split(",") | map(select(length > 0) | capture("^(?<k>.+):(?<v>[0-9]+)$") | {k, v: (.v | tonumber)});
  # sum adds lists of key:n pairs, keeping the keys in the order they first came.
  def sum: reduce .[] as $p ([]; if any(.[]; .k == $p.k) then map(if .k == $p.k then .v += $p.v else . end) else . + [$p] end);
  def text: map("\(.k):\(.v)") | join(",");
  # seen is the distinct values, in the order they first came.
  def seen: reduce .[] as $v ([]; if any(.[]; . == $v) then . else . + [$v] end);
  def clock($d1): if . == $d1 then "24:00Z" else strftime("%H:%MZ") end;
  # gaps($times; $d0; $d1) are the stretches of the day [$d0, $d1] that no AUTH-COUNT line covers:
  # from the last line at or before $d0 to the first at or after $d1, each two lines in a row more
  # than 65 minutes apart, and each end with no line beyond it; each clipped to the day.
  def gaps($times; $d0; $d1):
    ($times | map(select(. <= $d0)) | last) as $a
    | ($times | map(select(. >= $d1)) | first) as $b
    | ([$a // empty] + ($times | map(select(. > $d0 and . < $d1))) + [$b // empty]) as $s
    | [ (if $a == null then {from: $d0, to: ($s[0] // $d1)} else empty end),
        (range(1; $s | length) as $i | select($s[$i] - $s[$i - 1] > 3900) | {from: $s[$i - 1], to: $s[$i]}),
        (if $b == null then {from: ($s[-1] // $d0), to: $d1} else empty end) ]
    | map({from: ([.from, $d0] | max), to: ([.to, $d1] | min)});
  ($ARGS.positional) as $days
  | sort_by(.at)
  | [ .[] | . as $l
      | ([$l.msg | capture("^AUTH-COUNT served=(?<served>\\S*) refused=(?<refused>\\S*) sources=(?<sources>\\S*)$")] | .[0]) as $c
      | ([$l.msg | capture("^AUTH-WOULD-REFUSE kind=(?<kind>\\S+) principal=(?<principal>" + principal + ") route=(?<route>" + quoted + ") source=(?<source>\\S+)$")] | .[0]) as $w
      | ([$l.msg | capture("^AUTH-REFUSED kind=(?<kind>\\S+) principal=(?<principal>" + principal + ") route=(?<route>" + quoted + ") source=(?<source>\\S+) status=(?<status>[0-9]+)$")] | .[0]) as $r
      | {at: $l.at, day: $l.day, msg: $l.msg, count: $c, would: $w, refused: $r} ] as $all
  | ([$all[] | select(.count == null and .would == null and .refused == null)] | first) as $unread
  | if $unread != null then
      "auth-report: UNKNOWN: an AUTH- line of a form this report does not read: \($unread.msg)", "exit=3"
    else
      ([$all[] | select(.count != null) | .at]) as $times
      | ($all | map(select(.day as $d | $days | index($d)))) as $parsed
      | ($days | map(. as $d | ($d + "T00:00:00Z" | fromdateiso8601) as $d0
          | {day: $d, counts: [$parsed[] | select(.day == $d and .count != null) | .count],
             gaps: gaps($times; $d0; $d0 + 86400), d1: ($d0 + 86400)})) as $perday
      | ([$parsed[] | select(.would != null) | .would | {kind, principal, route}] | unique | length) as $callers
      | ([$perday[] | select(.counts | length == 0)] | length) as $unknown
      | ([$perday[] | select((.counts | length) > 0 and (.gaps | length) > 0)] | length) as $partial
      | ($perday[] | . as $p
          | (if ($p.counts | length) == 0
              then "\($p.day) UNKNOWN: no AUTH-COUNT line, so the unit did not run or did not log its counts that day"
              else "\($p.day) AUTH-COUNT lines=\($p.counts | length) served=\([$p.counts[].served | pairs[]] | sum | text) refused=\([$p.counts[].refused | pairs[]] | sum | text) sources=\([$p.counts[].sources | pairs[]] | sum | text)",
                (if ($p.gaps | length) > 0
                  then "\($p.day) PARTIAL: no AUTH-COUNT line covers \($p.gaps[0].from | clock($p.d1)) to \($p.gaps[0].to | clock($p.d1)), so the unit did not run or did not log its counts then"
                  else empty end)
            end),
            ([$parsed[] | select(.day == $p.day and .would != null) | .would]
              | group_by([.kind, .principal, .route])[]
              | (map(.source) | seen) as $sources
              | "\($p.day) AUTH-WOULD-REFUSE count=\(length) kind=\(.[0].kind) principal=\(.[0].principal) route=\(.[0].route) sources=\($sources | length)"
                + (if .[0].kind == "nobody" or .[0].kind == "invalid"
                    then " addresses=\($sources[:10] | join(","))" + (if ($sources | length) > 10 then " (+\(($sources | length) - 10) more)" else "" end)
                    else "" end)),
            ([$parsed[] | select(.day == $p.day and .refused != null) | .refused]
              | group_by([.kind, .principal, .route, .status])[]
              | "\($p.day) AUTH-REFUSED count=\(length) kind=\(.[0].kind) principal=\(.[0].principal) route=\(.[0].route) status=\(.[0].status)")),
        "auth-report: \($days | length) day\(if ($days | length) == 1 then "" else "s" end), \($unknown) UNKNOWN, \($partial) PARTIAL; \($callers) caller\(if $callers == 1 then "" else "s" end) the table would refuse",
        "exit=\(if $unknown + $partial > 0 then 3 elif $callers > 0 then 1 else 0 end)"
    end
' "${days[@]}" <"$tmp/lines" >"$tmp/report"

grep -v '^exit=' "$tmp/report"
code=$(sed -n 's/^exit=//p' "$tmp/report")
exit "${code:-3}"
