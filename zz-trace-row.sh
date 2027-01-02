#!/bin/bash
# Scratch only (not for merge). Traces one replay row's capture clock calls at the head and with
# CC-single-rises-off, then replays the head's trace on one clock in internal/audio both ways.
set -u
export GHOST_WISPR_TEST_TMP_ON_DISK=1 GOFLAGS=-tags=kws
row='^TestTheVoiceHearsFromTheWakeWordAfterAPartialCount$/^100_ms_periods,_\+100_ppm,_part_of_a_period_shown_170ms_after_the_start,_at_the_first_look$'
out=$(mktemp -d)
CCTRACE=1 go test -count=1 -v -run "$row" ./cmd/ghost-wispr/ >"$out/head.log" 2>&1
echo "row at the head: exit $?"
CCREPLAY="$out/head.log" go test -count=1 -v -run '^TestZZReplay$' ./internal/audio/ >"$out/replay-head.log" 2>&1
echo "replay at the head: exit $?"
sed -i 's|} else if c.singles >= captureSingleRises {|} else { // CONTROL|' internal/audio/capture_clock.go
echo "control lines: $(grep -c '// CONTROL' internal/audio/capture_clock.go)"
CCTRACE=1 go test -count=1 -v -run "$row" ./cmd/ghost-wispr/ >"$out/mut.log" 2>&1
echo "row with the control: exit $?"
CCREPLAY="$out/head.log" go test -count=1 -v -run '^TestZZReplay$' ./internal/audio/ >"$out/replay-mut.log" 2>&1
echo "replay with the control: exit $?"
for k in head mut replay-head replay-mut; do
  echo "== $k: $(grep -c '^CCT' "$out/$k.log") trace lines"
  grep -E '^(=== RUN|--- |    --- |ok|FAIL|panic)|_test\.go:[0-9]+:' "$out/$k.log" | grep -v 'STAMP' | head -40
done
echo "== first differences of the two row traces"
diff <(grep '^CCT' "$out/head.log") <(grep '^CCT' "$out/mut.log") | head -60
echo "== the call number of the first difference"
cmp <(grep '^CCT' "$out/head.log") <(grep '^CCT' "$out/mut.log") | head -2
diff <(grep '^CCT' "$out/head.log") <(grep '^CCT' "$out/mut.log") | awk 'NR==1'
echo "== head trace"
grep '^CCT' "$out/head.log"
