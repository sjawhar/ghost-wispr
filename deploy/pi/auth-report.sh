#!/usr/bin/env bash
# Report the API authorization's observe period on the office Pi (docs/pi-setup.md, "The API's
# authorization"). A member runs it from a tailnet device; it reads the Pi's journal over SSH as
# ghost-wispr, and changes nothing on the Pi.
#
#   deploy/pi/auth-report.sh [--since YYYY-MM-DD] [--until YYYY-MM-DD]
#
# The days are UTC days, from --since (default: 7 days before today) to --until (default: today),
# both included. For each day it prints:
#   <day> AUTH-COUNT lines=<n> served=<kind:n,...> refused=<kind:n,...> sources=<range:n,...>
#       the sum of the day's hourly AUTH-COUNT lines; lines=24 is a whole day;
#   <day> UNKNOWN: ...   when the day has no AUTH-COUNT line: the unit did not run, or did not log;
#   <day> AUTH-WOULD-REFUSE count=<n> kind=<k> principal=<p> route=<r> sources=<n>
#       each caller the table would refuse, which must switch to an ID token or get a row before
#       auth.enforce turns on, with the number of its distinct source addresses;
#   <day> AUTH-REFUSED count=<n> kind=<k> principal=<p> route=<r> status=<401|403>
#       each request the authorization refused.
# Exit status: 0 when every day has its counts and no caller would be refused, 1 when every day
# has its counts and a caller would be refused, 2 for a usage error, 3 when a day or the whole
# journal is UNKNOWN.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir

usage_error() {
  printf 'auth-report: %s\nusage: deploy/pi/auth-report.sh [--since YYYY-MM-DD] [--until YYYY-MM-DD]\n' "$*" >&2
  exit 2
}

since=$(date -u -d '7 days ago' +%F)
until=$(date -u +%F)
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

# The Pi's side: the unit's journal over the report's days, as JSON entries, keeping only the lines
# that hold AUTH-, so a week of the app's log does not cross the network. It fails when journalctl
# fails; grep finding nothing is no failure.
status=0
ssh -o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 "$PI" \
  bash -s -- "$since" "$(date -u -d "$until + 1 day" +%F)" >"$tmp/journal" 2>"$tmp/err" <<'REMOTE' || status=$?
set -u
sudo -n journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service "--since=$1 00:00:00 UTC" "--until=$2 00:00:00 UTC" \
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
  | {day: ($us / 1000000 | floor | strftime("%Y-%m-%d")), msg: $line.message}' "$tmp/journal" >"$tmp/lines"

jq -r -s --args '
  def quoted: "\"(?:[^\"\\\\]|\\\\.)*\"";
  def principal: "(?:" + quoted + "|\\S+)";
  def pairs: split(",") | map(select(length > 0) | capture("^(?<k>.+):(?<v>[0-9]+)$") | {k, v: (.v | tonumber)});
  # sum adds lists of key:n pairs, keeping the keys in the order they first came.
  def sum: reduce .[] as $p ([]; if any(.[]; .k == $p.k) then map(if .k == $p.k then .v += $p.v else . end) else . + [$p] end);
  def text: map("\(.k):\(.v)") | join(",");
  ($ARGS.positional) as $days
  | map(select(.day as $d | $days | index($d)))
  | [ .[] | . as $l
      | ([$l.msg | capture("^AUTH-COUNT served=(?<served>\\S*) refused=(?<refused>\\S*) sources=(?<sources>\\S*)$")] | .[0]) as $c
      | ([$l.msg | capture("^AUTH-WOULD-REFUSE kind=(?<kind>\\S+) principal=(?<principal>" + principal + ") route=(?<route>" + quoted + ") source=(?<source>\\S+)$")] | .[0]) as $w
      | ([$l.msg | capture("^AUTH-REFUSED kind=(?<kind>\\S+) principal=(?<principal>" + principal + ") route=(?<route>" + quoted + ") source=(?<source>\\S+) status=(?<status>[0-9]+)$")] | .[0]) as $r
      | {day: $l.day, count: $c, would: $w, refused: $r} ] as $parsed
  | ($days | map(. as $d | {day: $d, counts: [$parsed[] | select(.day == $d and .count != null) | .count]})) as $perday
  | ([$parsed[] | select(.would != null) | .would | {kind, principal, route}] | unique | length) as $callers
  | ([$perday[] | select(.counts | length == 0)] | length) as $unknown
  | ($perday[] | . as $p
      | (if ($p.counts | length) == 0
          then "\($p.day) UNKNOWN: no AUTH-COUNT line, so the unit did not run or did not log its counts that day"
          else "\($p.day) AUTH-COUNT lines=\($p.counts | length) served=\([$p.counts[].served | pairs[]] | sum | text) refused=\([$p.counts[].refused | pairs[]] | sum | text) sources=\([$p.counts[].sources | pairs[]] | sum | text)"
        end),
        ([$parsed[] | select(.day == $p.day and .would != null) | .would]
          | group_by([.kind, .principal, .route])[]
          | "\($p.day) AUTH-WOULD-REFUSE count=\(length) kind=\(.[0].kind) principal=\(.[0].principal) route=\(.[0].route) sources=\(map(.source) | unique | length)"),
        ([$parsed[] | select(.day == $p.day and .refused != null) | .refused]
          | group_by([.kind, .principal, .route, .status])[]
          | "\($p.day) AUTH-REFUSED count=\(length) kind=\(.[0].kind) principal=\(.[0].principal) route=\(.[0].route) status=\(.[0].status)")),
    "auth-report: \($days | length) day\(if ($days | length) == 1 then "" else "s" end), \($unknown) UNKNOWN; \($callers) caller\(if $callers == 1 then "" else "s" end) the table would refuse",
    "exit=\(if $unknown > 0 then 3 elif $callers > 0 then 1 else 0 end)"
' "${days[@]}" <"$tmp/lines" >"$tmp/report"

grep -v '^exit=' "$tmp/report"
code=$(sed -n 's/^exit=//p' "$tmp/report")
exit "${code:-3}"
