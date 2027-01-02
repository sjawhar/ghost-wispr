#!/usr/bin/env bash
# Runs every step of deploy/pi/accept-voice.sh against a fake Pi, with no root, no sound card and no
# network. One Python module, fakepi_lib.py, run through fakepi.py, is every fake command on PATH
# (systemctl, curl, aplay, arecord, journalctl) and the unit's binary; a fake sudo runs a command as
# root; a real SQLite database holds the saved capture state; and a fake service process holds that
# database open with the .env's variables in its environment, as ghost-wispr.service does. For a case
# of --unit, the fake service is ghost-wispr-branch.service, the unit branch-run.sh starts in the
# release's place, whose environment is the .env and then the run's own settings (branch-run.sh
# --env).
#
# The fake voice reacts to each injected clip by writing a timeline: /ws events, voice timing lines,
# log lines and the sounds the speaker plays. A stop cuts a sound and the events it would still have
# caused. The fake curl streams /ws from the timeline, the fake journalctl prints its journal, the
# fake arecord writes its sounds into a recording, and the fake service writes the speaker's /proc
# status from it. With that status, the service applies the voice's stops and XRUNs itself, so that
# what the driver reads does not hang on how soon a loaded machine runs a fake: a stop line comes
# only once the status shows the drop, and an XRUN lasts exactly one read of the
# status. The fake journalctl is the Pi's: it has no user journal, the system journal needs root,
# and each record goes through logging.New, the logger the service writes its journal with
# (deploy/pi/journalrecords), so a driver that reads another journal, another process's lines or
# another key reads nothing. Each step runs once as it should pass and once against its
# verification check's negative control. Cases run in parallel; each records its failures, and the
# run goes on, so that one run shows every assertion that fails. The cases of the steps whose checks
# keep 1 s or more of real margin run at a time scale of 0.25 (time_scale); the rest run at the Pi's
# pace (pi_pace). CI runs it in six parts (GW_TEST_PART, "the run" below); GW_TEST_ONLY=SECTION runs
# one section, such as follow-up. Killed early, it leaves nothing for long: its fake services end
# within 5 s of it, and a driver still restoring its case within 150 s.
set -uo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly driver="$repo_root/deploy/pi/accept-voice.sh"
# Cases run in parallel, as many as the CPUs the test may use, at least 2 and at most 8: the
# machine's cores, or fewer when its cgroup caps its CPU time (cpu.max, as docker --cpus and a
# systemd CPUQuota set it). More cases than CPUs hold each fake back, and its timings with it.
cpus_for_test() {
  local cores max period cgroup
  cores=$(nproc 2>/dev/null || printf 2)
  cgroup=$(sed -n 's/^0:://p' /proc/self/cgroup 2>/dev/null)
  if read -r max period 2>/dev/null <"/sys/fs/cgroup${cgroup}/cpu.max" && [[ $max =~ ^[0-9]+$ ]]; then
    ((cores > (max + period - 1) / period)) && cores=$(((max + period - 1) / period))
  fi
  printf '%s' $((cores < 2 ? 2 : cores > 8 ? 8 : cores))
}
max_jobs=${GW_TEST_JOBS:-$(cpus_for_test)}

failures=0
# check_failed MESSAGE: record one failed assertion.
check_failed() {
  printf 'FAIL: %s\n' "$*"
  failures=$((failures + 1))
}

# GW_TEST_TIMES=FILE: each case's wall time, appended as "NAME START_MS END_MS RC" when its driver
# ends, and each phase's as "phase:NAME START_MS END_MS -", for finding the slow cases. Unset,
# nothing is written.
readonly case_times=${GW_TEST_TIMES:-}
# record_time NAME START_MS RC: append NAME's line to GW_TEST_TIMES.
record_time() {
  [[ -z $case_times ]] || printf '%s %s %s %s\n' "$1" "$2" "$(date +%s%3N)" "$3" >>"$case_times"
}

# GW_TEST_LIST=1: print the name of each case the run would run, one a line, and run none ("the run"
# below). launched counts the cases the run starts, or lists.
readonly list_cases=${GW_TEST_LIST:-}
launched=0

# The time scale each case runs at, its driver and its fake Pi alike (GHOST_WISPR_TIME_SCALE, which
# accept-voice.sh describes): time_scale, GW_TEST_TIME_SCALE or 0.25, so that a case's timeline runs in
# a quarter of its time; or case_scale[NAME], where that is slower, for a case whose checks need more
# real time than that leaves them (pi_pace). Each wait a case times keeps its ratio to the others at
# any scale, but the fakes' and the driver's own process starts and stalls do not shrink with it.
readonly time_scale=${GW_TEST_TIME_SCALE:-0.25}
declare -A case_scale=()
# milli SCALE: SCALE, a decimal of up to three places, in thousandths.
milli() {
  local scale=$1. frac
  frac=${1#*.}
  [[ $1 == *.* ]] || frac=
  frac=${frac}000
  printf '%d' $((${scale%%.*} * 1000 + 10#${frac:0:3}))
}
# scale_of NAME: the time scale of case NAME, the slower of time_scale and case_scale[NAME].
scale_of() {
  local floor=${case_scale[$1]:-$time_scale}
  if (($(milli "$floor") > $(milli "$time_scale"))); then printf '%s' "$floor"; else printf '%s' "$time_scale"; fi
}

# Every file of the run, the fakes' and the driver's, lives in memory, in /dev/shm. The fakes keep
# the hardware's pace with file writes and renames, and a busy disk stalls those: on the near-full
# XFS of a 288-CPU development machine a rename took 41 ms at the median and 168 ms at the most
# over a minute, and held a fake service in the kernel for over 150 s once, while in /dev/shm the
# most was 0.6 ms (2026-11-29). A run holds about 75 MB at its end; the test asks for 256 MB free.
shm_kind=$(stat -f -c %T /dev/shm 2>/dev/null)
shm_free_kb=$(df -k --output=avail /dev/shm 2>/dev/null | tail -n 1)
if [[ $shm_kind != tmpfs || ! ${shm_free_kb// /} =~ ^[0-9]+$ ]] || ((shm_free_kb < 256 * 1024)); then
  printf 'voice acceptance test: /dev/shm is %s with %s KB free; its fakes need a memory filesystem (tmpfs) with 256 MB free to keep their pace\n' \
    "${shm_kind:-missing}" "${shm_free_kb:-no}"
  exit 1
fi
root=$(mktemp -d -p /dev/shm)
cleanup() {
  local pid_file
  for pid_file in "$root"/*/state/main.pid; do
    [[ -f $pid_file ]] && kill -KILL "$(<"$pid_file")" 2>/dev/null
  done
  rm -rf -- "$root"
}
trap cleanup EXIT
mkdir -p "$root/bin"
cp -- "$repo_root/internal/wake/local/testdata/stop-vctk47.wav" "$root/bin/agent-speech.wav"
cp -- "$repo_root/internal/audio/testdata/sounds/wake.pcm" "$root/bin/wake.pcm"
# fakepi.py runs the fake command its first argument names from fakepi_lib.py, which it imports, so
# that Python compiles the 180 KB module once (below) and each fake command, of the thousands a run
# starts, reads its bytecode: about 20 ms less a start on a loaded machine.
readonly fakepi="$root/bin/fakepi.py" fakepi_lib="$root/bin/fakepi_lib.py"
# The fake journalctl runs journal-records on every read, and the driver reads the journal every
# 0.2 s while it waits: -race=false keeps a caller's GOFLAGS='-race' off this helper, whose race
# build ran about 1 s a read, against about 20 ms, on two loaded cores of sami-devbox, and stretched
# every step (Sol's run of #149 at 44738566 took 3398 s).
if [[ -z $list_cases ]]; then
  (cd -- "$repo_root" && go build -race=false -o "$root/bin/journal-records" ./deploy/pi/journalrecords) \
    || { printf 'voice acceptance test: cannot build deploy/pi/journalrecords, which needs Go\n'; exit 1; }
  if go version -m "$root/bin/journal-records" | grep -Fq -- '-race=true'; then
    printf 'voice acceptance test: deploy/pi/journalrecords was built with -race, which slows every fake journal read\n'
    exit 1
  fi
fi

# The .env each case starts with: a comment, two secrets (one quoted), a voice setting the run
# overrides, a value with a tab and two spaces, and no newline at the end, so that a restore that is
# not byte for byte shows.
readonly original_env=$'# Ghost Wispr settings\nGHOST_WISPR_DEEPGRAM_API_KEY=example-not-a-key\nGHOST_WISPR_DISPATCH_TOKEN="good-token"\nGHOST_WISPR_ADDR=127.0.0.1:8080\nGHOST_WISPR_VOICE_ENABLED=false\nGHOST_WISPR_NOTE="two  spaces\tand a tab"\nLAST_LINE=no-newline'
# The config each case starts with, as the Pi's ghost-wispr.yaml holds it: its providers written as
# yaml.v3 writes them and as a person may (an api after a nested auth, an auth in flow style), its
# tts and voice sections, and the devices, the voice's Dispatch and Envoy URLs and the pointer
# interval (set as files/ghost-wispr.yaml ships it) that the steps read (setting).
readonly config_yaml=$'db_path: data/ghost-wispr.db\nspeaker_device: J75\nmic_device: J75\nproviders:\n  vertex:\n    api: vertex\n    project: example-project\n    auth:\n      kind: google\n  vertex-us:\n    api: vertex\n    project: example-project\n    location: us\n    auth: {kind: google}\n  deepgram:\n    auth:\n      kind: api_key\n      env: GHOST_WISPR_DEEPGRAM_API_KEY\n    api: deepgram\ntts:\n  model: vertex-us/gemini-3.8-flash-tts\n  voice: Kore\nvoice:\n  enabled: false\n  dispatch_url: https://dispatch.example\n  envoy_url: http://envoy.example:9020\n  join_pointer_interval: 60s\n'

cat >"$fakepi_lib" <<'EOF'
"""The fake Pi of accept_voice_test.sh: every fake command, chosen by its first argument (main).
sqlite3 and subprocess, which most commands never use, are imported where they are: each takes a
fake command's start about 4 ms."""
import array
import errno
import fcntl
import json
import math
import os
import signal
import re
import struct
import sys
import time
import wave
from datetime import datetime, timezone

STATE = os.environ.get("GW_FAKE_STATE", "")
SCENARIO = set(filter(None, os.environ.get("GW_FAKE_SCENARIO", "").split(",")))
ASOUND = os.environ.get("GW_FAKE_ASOUND", "")
TEST_PID = int(os.environ.get("GW_FAKE_TEST_PID", "0") or 0)
# The time scale, GHOST_WISPR_TIME_SCALE as accept-voice.sh reads it, in thousandths (250 for 0.25):
# the Pi's clock runs 1000/SCALE_MILLI times as fast as the real one, so that a case's timeline plays
# out in SCALE_MILLI/1000 of its time. Every time the fake Pi gives (now_ms, and with it the timeline,
# the journal's and /ws's at_mono_ns and the recordings' samples) is on that clock, and every wait
# that stands for one on the Pi is that share of its length (nap). A guard against a fake or a driver
# that hangs, and a poll that only notices a file or a process, wait in real time. 1 when unset: the
# Pi's own pace.
SCALE_MILLI = round(float(os.environ.get("GHOST_WISPR_TIME_SCALE") or 1) * 1000)
FAR = 10**15
# The rig's sound card clock against the Pi's: with clock-fast or clock-slow, it records 200 ppm more
# or fewer samples a second, so that a place in the file is that much off the Pi's clock.
CLOCK = 1.0002 if "clock-fast" in SCENARIO else 0.9998 if "clock-slow" in SCENARIO else 1.0
# The capture buffer the fake arecord's substream reports, in frames at 48 kHz: the 40 ms arecord asks
# for on the Pi, or 250 ms with capture-buffer-250. The floor cases take the larger one, so that a
# loaded test machine, which can hold the fake back by more than the Pi's 61 ms, seldom makes it
# overrun; their fixtures keep a margin over the larger bound. capture-buffer-5000 is for a case that
# must not overrun at all and uses no floor: no load seen holds the fake back 5 s. FAKE_RESIDENCY_MS
# is the longest a captured sample may then wait unwritten without an overrun: two 10 ms periods,
# the buffer and 1 ms, as accept-voice.sh's capture_buffer computes it.
CAPTURE_BUFFER_FRAMES = 240000 if "capture-buffer-5000" in SCENARIO else 12000 if "capture-buffer-250" in SCENARIO else 1920
FAKE_RESIDENCY_MS = (CAPTURE_BUFFER_FRAMES + 2 * 480) // 48 + 1
# How far behind the capture the fake arecord keeps its file: 50 ms with arecord-behind, 100 ms with
# arecord-behind-100, as a loaded machine holds an arecord back; 2 s with arecord-behind-2000, which
# needs capture-buffer-5000 not to overrun.
BEHIND_MS = 2000 if "arecord-behind-2000" in SCENARIO else 100 if "arecord-behind-100" in SCENARIO else 50 if "arecord-behind" in SCENARIO else 0
# The scenarios whose rig capture loses audio (capture-gap items in the timeline), as an overrun does.
CAPTURE_GAPS = {"agent-gap-hidden-speech", "capture-gap", "capture-gap-after-stop-100", "capture-gap-after-stop-300"}


def mono_ns():
    """CLOCK_MONOTONIC as the Pi's clock runs at the time scale (SCALE_MILLI)."""
    return time.monotonic_ns() * 1000 // SCALE_MILLI


def nap(seconds):
    """Wait SECONDS on the Pi's clock: SECONDS at the time scale in real time."""
    time.sleep(seconds * SCALE_MILLI / 1000)


def now_ms():
    """The Pi's CLOCK_MONOTONIC in milliseconds, at the time scale, which the driver times its
    recordings and the voice's events on: every time in the timeline is on it."""
    return mono_ns() // 1_000_000


def wall_ms(ms):
    """MS, a time on now_ms's clock, on the wall clock, as the service also writes its times. The
    wall clock runs at the time scale too, CLOCK_MONOTONIC's offset from it added to now_ms's clock,
    so that a span between two wall times is as long as on now_ms's clock, as on a Pi; the driver
    reads its own wall clock the same way (restart_wall_s). With realtime-step the wall clock steps
    1 s forward once the case's first clip has begun, as an NTP step does: the service's wall times
    from then on are 1 s later, its CLOCK_MONOTONIC times not."""
    offset = (time.time_ns() - time.monotonic_ns()) // 1_000_000
    if "realtime-step" in SCENARIO:
        step = read("realtime-step-at")
        if step and ms >= int(step):
            offset += 1000
    return ms + offset


def spath(name):
    return os.path.join(STATE, name)


def read(name, default=""):
    try:
        with open(spath(name)) as f:
            return f.read()
    except FileNotFoundError:
        return default


def write(name, text):
    tmp = spath(name + ".tmp")
    with open(tmp, "w") as f:
        f.write(text)
    os.replace(tmp, spath(name))


def log_to(name, line):
    with open(spath(name), "a") as f:
        f.write(line + "\n")


def iso(ms):
    """MS, on now_ms's clock, as the service writes a time: RFC 3339 on the wall clock."""
    return iso_wall(wall_ms(ms))


def iso_wall(ms):
    """MS, a wall time in Unix ms, as the service writes a time: RFC 3339."""
    return datetime.fromtimestamp(ms // 1000, timezone.utc).strftime("%Y-%m-%dT%H:%M:%S") + ".%03d000000Z" % (ms % 1000)


def alive(pid):
    try:
        with open("/proc/%d/stat" % pid) as f:
            return f.read().rsplit(")", 1)[1].split()[0] != "Z"
    except (OSError, IndexError):
        return False


def process_start_ms():
    """When this process began, on now_ms's clock, never early. The fake tools exec python3, so
    this is the fork of the process that ran the tool. /proc/self/stat gives its start in whole
    clock ticks since boot, rounded down, so one tick more; and boot is placed on the monotonic
    clock by reading the boot clock first, so that the time between the two reads makes it later,
    and the least of three such placings is taken, so that a preemption between two of the reads
    costs nothing unless every placing is preempted, and then only in the late direction."""
    with open("/proc/self/stat") as f:
        ticks = int(f.read().rsplit(")", 1)[1].split()[19])
    boot = None
    for _ in range(3):
        since_boot = time.clock_gettime_ns(time.CLOCK_BOOTTIME)
        placed = time.monotonic_ns() - since_boot
        boot = placed if boot is None else min(boot, placed)
    start = boot + (ticks + 1) * 1_000_000_000 // os.sysconf("SC_CLK_TCK")
    return -(-start * 1000 // SCALE_MILLI // 1_000_000)


def test_running():
    """A fake service, or the /ws stream, lives as long as its case's directory and the test: a slow
    run must not outlive a fixed lifetime, and nothing outlives the test."""
    return os.path.isdir(STATE) and (not TEST_PID or alive(TEST_PID))


def service_pid():
    text = read("main.pid").strip()
    return int(text) if text else 0


def running():
    pid = service_pid()
    return pid > 0 and alive(pid)


# The units that run the service: the release's, and the pull request's build that branch-run.sh
# starts in its place as the transient user unit ghost-wispr-branch, which conflicts with it. The one
# fake service process is the unit that started it last (state "unit").
RELEASE_UNIT = "ghost-wispr.service"
BRANCH_UNIT = "ghost-wispr-branch.service"


def running_unit():
    return read("unit").strip() or RELEASE_UNIT


def replace_unit(unit):
    """The build's unit ends and branch-run.sh's cleanup starts the release in its place, at the same
    address (RELEASE_UNIT), or the build restarts (BRANCH_UNIT). curl.log marks the moment, so that a
    case reads which requests reached the new process."""
    log_to("curl.log", "-- replaced by %s" % unit)
    stop()
    start(unit)


def unit_active(unit):
    return running() and running_unit() == unit


def unit_binary(unit):
    """The binary UNIT runs, its ExecStart: the release's in the deploy directory, and the pull
    request's build where branch-run.sh puts it, $XDG_RUNTIME_DIR/ghost-wispr-branch/ghost-wispr,
    here run/ghost-wispr-branch/ghost-wispr in the case's directory."""
    if unit == BRANCH_UNIT:
        return os.path.join(os.path.dirname(STATE), "run", "ghost-wispr-branch", "ghost-wispr")
    return os.path.join(os.environ["GHOST_WISPR_DEPLOY_DIR"], "ghost-wispr")


def level():
    """The unit's microphone state: recording, listening or closed (the three capture states)."""
    if read("paused").strip() != "1":
        return "recording"
    return read("level", "closed").strip() or "closed"


def listener_on():
    return json.loads(read("service.json") or "{}").get("listener", False)


def listener_ready():
    """Whether a pause goes to listening now, as pause_state.go's canListen: the listener is on and
    its spotter has loaded. listener-late loads it at the unit's 16th status read since its start, a
    handshake, not a time: more reads than a driver makes before its first pause (the no-wait
    control's pauses.log shows it), and as many as a driver that waits for listener_ready reads."""
    after = json.loads(read("service.json") or "{}").get("listener_ready_after_reads", 0)
    return listener_on() and after >= 0 and int(read("status-reads", "0").strip() or 0) >= after


def write_mic(state):
    """The loopback's capture substream status, which the microphone holds open but in closed; and
    while the unit's microphone is the Jabra, the Jabra's USB streams (write_jabra)."""
    mic = os.path.join(os.path.dirname(STATE), "asound", "card2", "pcm0c", "sub0")
    os.makedirs(mic, exist_ok=True)
    with open(os.path.join(mic, "status"), "w") as f:
        f.write("closed\n" if state == "closed" else "state: RUNNING\nowner_pid   : 1\n")
    write_jabra(state)


def set_level(state):
    """Move the unit to STATE, and save it as the unit does (0, 1 closed, 2 listening). Out of
    recording, the active test session of measure-echo ends (end_echo_session)."""
    if state == "recording":
        set_row("capture_paused", "0")
        write("paused", "0")
    else:
        set_row("capture_paused", "2" if state == "listening" else "1")
        write("level", state + "\n")
        write("paused", "1")
        end_echo_session()
    write_mic(state)


def pause_to():
    """Where a pause takes a recording unit: listening with a ready listener, closed otherwise; a
    pause made before the listener is ready stays closed once it is (pause_state.go, Pause)."""
    return "listening" if listener_ready() else "closed"


def env_file():
    return os.path.join(os.environ["GHOST_WISPR_DEPLOY_DIR"], ".env")


def db_row(key):
    import sqlite3
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"], timeout=10)
    row = connection.execute("SELECT value FROM app_state WHERE key = ?", (key,)).fetchone()
    connection.close()
    return None if row is None else row[0]


def set_row(key, value):
    import sqlite3
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"], timeout=10)
    with connection:
        connection.execute(
            "INSERT INTO app_state(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
            (key, value),
        )
    connection.close()


# ---- the timeline ----


def emit(**item):
    if item["kind"] == "timing" and "no-timing" in SCENARIO:
        return
    append(item)


def append(item):
    """Add an item to the timeline; a journal line is the running service process's own, of its
    unit."""
    item["id"] = os.urandom(6).hex()
    item.setdefault("pid", service_pid())
    item.setdefault("unit", running_unit())
    item.setdefault("generation", int(read("starts", "0").strip() or 0))
    item.setdefault("boot", "current")
    with open(spath("timeline.jsonl"), "a") as f:
        f.write(json.dumps(item) + "\n")


def cut_item(item, cut):
    """ITEM as CUT leaves it: a sound ends at the cut's sound_end, and anything else the cut's tag
    would still have caused after the cut is gone (None)."""
    if item["kind"] == "sound":
        item = dict(item, end=min(item["end"], cut["sound_end"]), cut_at=cut["at"], drain=cut.get("drain", False))
        return item if item["end"] > item["start"] else None
    return None if item["due"] > cut["at"] else item


def hold_item(item, hold):
    """ITEM as HOLD leaves it: a stop request waits for the speech, so its sound plays on until the
    stop's cut ends it (to HOLD's until at most), and its own end after HOLD's at (speech_end,
    voice_spoken) does not come by itself."""
    if item["kind"] == "sound":
        return dict(item, end=max(item["end"], hold["until"]))
    return None if item["due"] > hold["at"] else item


def timeline():
    """The timeline's items with every hold, then every cut, applied (hold_item, cut_item)."""
    items, cuts, holds = [], {}, {}
    for line in read("timeline.jsonl").splitlines():
        try:
            item = json.loads(line)
        except ValueError:
            continue
        key = (item.get("boot", "current"), item.get("generation", 0), item.get("tag"))
        if item["kind"] == "cut":
            cuts[key] = item
        elif item["kind"] == "hold":
            holds[key] = item
        else:
            items.append(item)
    out = []
    for item in items:
        key = (item.get("boot", "current"), item.get("generation", 0), item.get("tag"))
        if key in holds:
            item = hold_item(item, holds[key])
        if item and key in cuts:
            item = cut_item(item, cuts[key])
        if item and (item["kind"] != "sound" or item["end"] > item["start"]):
            out.append(item)
    return out


# ---- the service ----


def systemctl(args):
    if len(args) < 3 or args[0] != "--user" or args[-1] not in (RELEASE_UNIT, BRANCH_UNIT):
        sys.stderr.write("fake systemctl: unexpected call: %s\n" % " ".join(args))
        return 2
    verb, unit = args[1], args[-1]
    # systemctl.log holds each call's verb, and after it the unit's name when that is not the
    # release's.
    entry = verb if unit == RELEASE_UNIT else "%s %s" % (verb, unit)
    if verb == "stop" and "sigint" in SCENARIO:
        # The systemctl wrapper first checks it inherited the driver's INT
        # ignore. CPython itself keeps an inherited ignored SIGINT, but the
        # python3 on PATH can be a shim that resets it (mise's does), so the
        # wrapper passes its check here and this fake reapplies only the
        # verified disposition.
        if os.environ.get("GW_FAKE_SYSTEMCTL_SIGINT_IGNORED") != "1":
            sys.stderr.write("fake systemctl: missing verified sigint disposition\n")
            return 1
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        # Hold until the controller sends the second Ctrl-C while restore stops
        # the service; then stop normally.
        log_to("systemctl.log", entry)
        deadline = time.time() + 120
        while not os.path.exists(spath("stop-go")):
            if time.time() > deadline:
                write("fake-error", "the test never released the restore's stop in 120 s\n")
                break
            time.sleep(0.02)
        stop()
        return 0
    log_to("systemctl.log", entry)
    if verb in ("start", "stop", "restart") and "seal-retry" in SCENARIO:
        seal_unit_call(verb)
    if verb == "start":
        # seal-retry: a start that began a new process runs the release's recovery of the
        # refinements the last stop cut off (seal_start); a start of a unit that runs begins none.
        before = read("starts", "0").strip()
        started = start(unit)
        if started == 0 and "seal-retry" in SCENARIO and read("starts", "0").strip() != before:
            seal_start()
        return started
    if verb == "stop":
        if running() and running_unit() != unit:
            # The other unit runs: this one is stopped already.
            return 0
        if "seal-killed" in SCENARIO and not os.path.exists(spath("seal-stop-held")):
            return seal_killed_stop()
        if "slow-exit" in SCENARIO:
            # The service's shutdown hangs from this stop on: it takes SIGTERM and goes on running.
            write("hold-exit", "1\n")
        if "stopped-at-stop" in SCENARIO and running():
            # The service is stopped (SIGSTOP) when the stop comes: a SIGTERM alone stays pending.
            # SIGSTOP takes effect when the kernel next runs the process, so wait until it shows as
            # stopped: a SIGTERM sent before that would end it without needing the SIGCONT.
            pid = service_pid()
            os.kill(pid, signal.SIGSTOP)
            deadline = time.time() + 60
            while not process_state(pid).startswith("state T") and time.time() < deadline:
                time.sleep(0.01)
            if not process_state(pid).startswith("state T"):
                write("fake-error", "the service process %d was not stopped 60 s after SIGSTOP: %s\n" % (pid, process_state(pid)))
        if "seal-retry" in SCENARIO and running():
            seal_stop()
        stop()
        if "seal-term-stopped" in SCENARIO and not os.path.exists(spath("seal-term-sent")) and seal_holds() > 0:
            # seal-term-stopped: the step's first stop with its hold in ends with SIGTERM to the
            # driver that ran it, once the unit stopped: the driver's exit runs with the unit
            # stopped and the hold in.
            write("seal-term-sent", "%d\n" % os.getppid())
            os.kill(os.getppid(), signal.SIGTERM)
        return 0
    if verb == "restart":
        if "earlier-timing" in SCENARIO and running():
            # The process before the restart, a build that writes the timing log, logs a line as
            # it stops: not a line of the process the run reads.
            append(dict(kind="timing", due=now_ms(), event="wake_heard", session_id=""))
        # seal-retry: a restart is a stop and a start, each as the release makes it.
        if "seal-retry" in SCENARIO and running():
            seal_stop()
        # The unit stops, or the other unit, which it conflicts with; then it starts.
        stop()
        before = read("starts", "0").strip()
        started = start(unit)
        if started == 0 and "seal-retry" in SCENARIO and read("starts", "0").strip() != before:
            seal_start()
        return started
    if verb == "is-active":
        # As systemctl prints it: the unit's state, and status 0 only when it is active.
        print("active" if unit_active(unit) else "inactive")
        return 0 if unit_active(unit) else 3
    if verb == "show":
        # systemctl show --property=NAME --value: the unit's property as the real unit file sets it.
        prop = next((a.split("=", 1)[1] for a in args if a.startswith("--property=")), "MainPID")
        if prop == "MainPID":
            # no-main-pid: the unit is active with no main process, as systemd shows a oneshot unit
            # that remains after its command exited.
            print(service_pid() if unit_active(unit) and "no-main-pid" not in SCENARIO else 0)
            # clock-replace-*: the first MainPID read after /ws opened arms the fake clock
            # (clock_replace), once only; a POST disarms it (curl).
            if any(s.startswith("clock-replace") for s in SCENARIO) and read("ws-opened", "").strip() and not read("clock-hook", "").strip():
                write("clock-hook", "armed\n")
                write("clock-armed", "1\n")
        elif prop == "ExecMainStartTimestamp":
            # When the unit's process started: with --timestamp=unix, @ and its Unix seconds; else
            # systemd's own form, which is no number of seconds.
            started = int(read("started-s").strip() or 0) if unit_active(unit) else 0
            if not started:
                print("")
            elif "--timestamp=unix" in args:
                print("@%d" % started)
            else:
                print(time.strftime("%a %Y-%m-%d %H:%M:%S UTC", time.gmtime(started)))
        elif prop == "ExecStart":
            # As systemd 255 shows a running unit's commands, one a line: each one's path and argv,
            # and the pid it runs as, the unit's main process. exec-start-two: a second command
            # before it, the release's binary, as a unit with two ExecStart lines shows them;
            # exec-start-other-pid: a pid that is not the main process; exec-start-gone: a path where
            # no binary is.
            if unit_active(unit):
                started = int(read("started-s").strip() or 0)
                when = time.strftime("%a %Y-%m-%d %H:%M:%S UTC", time.gmtime(started))
                path = unit_binary(unit) + (".gone" if "exec-start-gone" in SCENARIO else "")
                pid = 1 if "exec-start-other-pid" in SCENARIO else service_pid()
                command = "{ path=%s ; argv[]=%s ; ignore_errors=no ; start_time=[%s] ; stop_time=[n/a] ; pid=%d ; code=(null) ; status=0/0 }"
                lines = [command % (path, path, when, pid)]
                if "exec-start-two" in SCENARIO:
                    lines.insert(0, command % (unit_binary(RELEASE_UNIT), unit_binary(RELEASE_UNIT), when, pid))
                print("\n".join(lines))
            else:
                print("")
        elif prop == "LimitCORE":
            print("infinity" if "core-on" in SCENARIO else 0)
        elif prop == "MemorySwapMax":
            print(0)
        else:
            sys.stderr.write("fake systemctl: unexpected property: %s\n" % prop)
            return 2
        return 0
    sys.stderr.write("fake systemctl: unexpected verb: %s\n" % verb)
    return 2


def env_variables(text):
    """The variables of an environment file's TEXT, one KEY=VALUE a line, as systemd gives them to
    the unit's process: a value in double or single quotes without them. Lines end at a line feed
    alone, as systemd reads them: str.splitlines would also end one at U+0085 and other characters
    that a value may hold (Sol's review of #245 at cb9c9ef7)."""
    variables = {}
    for line in text.split("\n"):
        name, sep, value = line.partition("=")
        if sep and name.replace("_", "a").isalnum() and not name[0].isdigit():
            if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
                value = value[1:-1]
            variables[name] = value
    return variables


def unit_settings_mark():
    """Whether this process's environment holds every setting of the branch unit's own (branch.env,
    which branch-run.sh --env gives it over the .env): unit-settings or other-settings; - in a case
    with no branch unit."""
    settings = env_variables(read("branch.env"))
    if not settings:
        return "-"
    return "unit-settings" if all(os.environ.get(k) == v for k, v in settings.items()) else "other-settings"


def start(unit=RELEASE_UNIT):
    if running():
        if running_unit() == unit:
            return 0
        # The other unit runs, and the two conflict: the start stops it first.
        stop()
    starts = int(read("starts", "0").strip() or 0) + 1
    write("starts", "%d\n" % starts)
    with open(env_file()) as f:
        text = f.read()
    write("started-env.%d" % starts, text)
    variables = env_variables(text)
    if unit == BRANCH_UNIT:
        # branch-run.sh's unit reads the .env, then the file of the run's own settings (--env),
        # whose settings win.
        variables.update(env_variables(read("branch.env")))
    write("unit", unit + "\n")
    write("started-s", "%d\n" % (wall_ms(now_ms()) // 1000))
    # This build runs gptlive and dgagent on the exchange loop, gptlive by default, and runs the
    # removed tts as gptlive with a warning; no-gptlive is a build from before the loop, which runs
    # tts alone, and no-dgagent main's before the Deepgram voice (#270), which refuses dgagent.
    old_build = "no-gptlive" in SCENARIO or "no-dgagent" in SCENARIO
    engine = variables.get("GHOST_WISPR_VOICE_ENGINE", "tts" if old_build else "gptlive")
    engines = ("tts",) if "no-gptlive" in SCENARIO else ("tts", "gptlive") if "no-dgagent" in SCENARIO else ("gptlive", "dgagent")
    voice_warning = ""
    if not old_build and engine == "tts":
        engine = "gptlive"
        voice_warning = 'voice.engine tts has been removed — the voice speaks with gptlive; set voice.engine to gptlive or dgagent (README, "Removed settings").'
    use = '"tts"' if old_build else '"gptlive" or "dgagent"'
    voice_off = "" if engine in engines else 'voice.engine "%s" is not in this build; use %s' % (engine, use)
    voice = variables.get("GHOST_WISPR_VOICE_ENABLED") == "true"
    wants_listener = voice and variables.get("GHOST_WISPR_VOICE_PAUSED_LISTENER") == "true"
    write("service.json", json.dumps({
        "voice": voice,
        "voice_off": voice_off,
        "voice_warning": voice_warning,
        "engine": engine,
        "listener": wants_listener and "no-listener-build" not in SCENARIO,
        "no_listener_build": wants_listener and "no-listener-build" in SCENARIO,
        # When the listener's spotter has loaded (listener_ready): at the start; listener-late, at the
        # 16th status read since the start, after a driver's first pause made without waiting for it,
        # as a spotter on 4 threads on the Pi loaded after the step's pause; listener-never, never (-1).
        "listener_ready_after_reads": 16 if "listener-late" in SCENARIO else -1 if "listener-never" in SCENARIO else 0,
    }))
    # The status reads since this start (status-reads), and their count at its latest resume
    # (resume-reads, empty before one).
    write("status-reads", "0\n")
    write("resume-reads", "")
    # A saved pause, 1 (closed) or 2 (listening), restores paused; listening only with the listener.
    row = db_row("capture_paused")
    write("paused", "1" if row in ("1", "2") else "0")
    write("level", "listening\n" if row == "2" and listener_on() else "closed\n")
    # The microphone: the loopback in an acceptance run that switches the .env to it, else the
    # Jabra, as ghost-wispr.yaml's mic_device names it.
    write("mic", "loopback\n" if "Loopback" in variables.get("GHOST_WISPR_MIC_DEVICE", "") else "jabra\n")
    write_mic(level())
    write("voice.json", "{}")
    if "vendor-close" in SCENARIO:
        write("questions.log", "")
    environment = {k: v for k, v in os.environ.items() if k == "PATH" or k.startswith("GW_FAKE_") or k in ("GHOST_WISPR_DEPLOY_DIR", "GHOST_WISPR_TIME_SCALE")}
    environment.update(variables)
    # The service's stderr goes to service.err, which the self-test reports: a fake service that
    # dies of an exception would otherwise end silently, and every later wait on it would read as
    # a timeout of the driver's.
    import subprocess
    with open(spath("service.err"), "ab") as err:
        process = subprocess.Popen(
            [sys.executable, os.path.join(os.path.dirname(os.path.abspath(__file__)), "fakepi.py"), "service"],
            env=environment,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=err,
            start_new_session=True,
        )
    write("main.pid", "%d\n" % process.pid)
    emit(kind="raw", due=now_ms(), text="2026/11/19 10:00:00 ghost-wispr: starting", pid=process.pid)
    if "earlier-boot" in SCENARIO:
        # A persistent journal can hold the same service PID from another boot, whose clock ran
        # ahead of this one's.
        append(dict(kind="timing", due=now_ms(), event="wake_heard", session_id="", boot="previous"))
    if "earlier-run" in SCENARIO:
        # Or from an earlier run of the service in this boot, as process IDs are reused.
        append(dict(kind="timing", due=now_ms() - 60_000, event="wake_heard", session_id=""))
    if "verbose-journal" in SCENARIO:
        # More than a pipe buffer after the startup marker: a reader must drain journalctl.
        emit(kind="raw", due=now_ms(), text="startup detail " + "x" * 200_000)
    deadline = time.time() + 60
    while time.time() < deadline and alive(process.pid):
        try:
            if any(os.readlink("/proc/%d/fd/%s" % (process.pid, fd)).endswith("-shm") for fd in os.listdir("/proc/%d/fd" % process.pid)):
                return 0
        except OSError:
            pass
        time.sleep(0.01)
    sys.stderr.write("fake systemctl: the service never opened the database\n")
    return 1


# systemd's stop timeout for the unit, which sets none: the user manager's default, 90 s
# (DefaultTimeoutStopSec), which the self-test checks the unit leaves in place. stop-timeout-N makes it
# N s, so that a case shows the same SIGKILL without waiting 90 s for it.
STOP_TIMEOUT = next((int(s[len("stop-timeout-"):]) for s in SCENARIO if s.startswith("stop-timeout-")), 90)


def signal_mask(pid, field):
    """The signals in /proc/PID/status's FIELD (SigIgn, SigBlk), as a bit mask; 0 if it is gone."""
    try:
        with open("/proc/%d/status" % pid) as f:
            for line in f:
                if line.startswith(field + ":"):
                    return int(line.split()[1], 16)
    except OSError:
        pass
    return 0


def process_state(pid):
    """PID's state and the kernel function it sleeps in, for a report of a process that would not go."""
    try:
        with open("/proc/%d/stat" % pid) as f:
            state = f.read().rsplit(")", 1)[1].split()[0]
        with open("/proc/%d/wchan" % pid) as f:
            return "state %s, in %s" % (state, f.read().strip() or "-")
    except (OSError, IndexError):
        return "gone"


def samplers_of(path):
    """The driver's samplers of the recording at PATH: every other process whose arguments hold
    "record" and PATH."""
    found = []
    for pid in os.listdir("/proc"):
        try:
            with open("/proc/%s/cmdline" % pid, "rb") as c:
                argv = c.read().split(b"\0")
        except OSError:
            continue
        if pid.isdigit() and int(pid) != os.getpid() and b"record" in argv and path.encode() in argv:
            found.append(int(pid))
    return found


def parent_of(pid):
    """PID's parent, or 0 once it is gone. It is in every /proc/PID/stat, where a kernel built
    without CONFIG_PROC_CHILDREN has no /proc/PID/task/TID/children to list a parent's children."""
    try:
        with open("/proc/%d/stat" % pid) as f:
            return int(f.read().rsplit(")", 1)[1].split()[1])
    except (OSError, IndexError):
        return 0


def driver_parent(what):
    """This fake's parent, the driver, which WHAT holds up or whose sampler it holds: os.getppid(),
    once /proc shows it a bash whose first argument is an accept-voice.sh and still this process's
    parent. Anything else is a fault this fake raises on, never a process it signals: an orphan's
    parent is whichever process took it in, and a subreaper that passes the signals it gets on to
    its session would pass a SIGCONT sent to it on to every process there."""
    parent = os.getppid()
    try:
        with open("/proc/%d/comm" % parent) as c:
            comm = c.read().strip()
        with open("/proc/%d/cmdline" % parent, "rb") as c:
            argv = c.read().split(b"\0")
    except OSError:
        comm, argv = "gone", []
    if comm != "bash" or [os.path.basename(arg) for arg in argv[1:2]] != [b"accept-voice.sh"] or os.getppid() != parent:
        raise RuntimeError("%s: this fake's parent %d (%s) is not the driver, so it holds up nothing" % (what, parent, comm))
    return parent


def stop():
    """As systemd stops the unit (systemd.kill(5)): SIGTERM and right after it SIGCONT, so that a
    stopped process can end too; SIGKILL once STOP_TIMEOUT has passed; then wait until the process
    is gone. A service that ignores or blocks SIGTERM is a fault of this fake, since systemd starts
    the real one with default signals and none blocked. One that takes SIGTERM and is slow to go (a
    shutdown that hangs, or a process the kernel holds in uninterruptible sleep until its call
    returns) is only noted, in stop-killed, as systemd does not fail a stop it ends with SIGKILL."""
    pid = service_pid()
    if pid and alive(pid):
        term = 1 << (signal.SIGTERM - 1)
        for field, what in (("SigIgn", "ignores"), ("SigBlk", "blocks")):
            if signal_mask(pid, field) & term:
                write("fake-error", "the service process %d %s SIGTERM\n" % (pid, what))
        try:
            os.kill(pid, signal.SIGTERM)
            os.kill(pid, signal.SIGCONT)
        except ProcessLookupError:
            pass  # it ended, and a reaping PID 1 took it, after the check
        deadline = now_ms() + STOP_TIMEOUT * 1000
        while alive(pid) and now_ms() < deadline:
            time.sleep(0.01)
        if alive(pid):
            log_to("stop-killed", "%d %s, %d s after SIGTERM" % (pid, process_state(pid), STOP_TIMEOUT))
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass  # it ended, and a reaping PID 1 took it, between the check and the kill
            deadline = time.time() + 120
            while alive(pid) and time.time() < deadline:
                time.sleep(0.01)
            if alive(pid):
                write("fake-error", "the service process %d was still there 120 s after SIGKILL: %s\n" % (pid, process_state(pid)))
    try:
        os.remove(spath("main.pid"))
    except FileNotFoundError:
        pass


STATUS_RUNNING = "state: RUNNING\nowner_pid   : 1\ntrigger_time: 1.0\ntstamp      : 1.0\ndelay       : %d\navail       : 480\navail_max   : 960\n-----\nhw_ptr      : 1\nappl_ptr    : 1\n"
STATUS_XRUN = "state: XRUN\nowner_pid   : 1\ndelay       : 0\n"


def hold_exit(number, frame):
    """With slow-exit, the service's SIGTERM handler: its shutdown hangs once the restore's stop
    has begun, and ends the process before that."""
    if not os.path.exists(spath("hold-exit")):
        os._exit(0)


def service():
    # systemd starts a service with default signal handling and no signal blocked, so the fake does
    # too: a start from the driver's restore, which ignores INT, TERM and HUP, must not leave a
    # service that ignores or blocks them.
    for number in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
        signal.signal(number, signal.SIG_DFL)
    signal.pthread_sigmask(signal.SIG_SETMASK, [])
    if "slow-exit" in SCENARIO:
        signal.signal(signal.SIGTERM, hold_exit)
    import sqlite3
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"])
    connection.execute("SELECT count(*) FROM app_state").fetchall()
    if not ASOUND:
        while test_running():
            if "listener-hot" in SCENARIO and level() == "listening":
                # A listener that takes 60 % of a core.
                end = time.time() + 0.6 * SCALE_MILLI / 1000
                while time.time() < end:
                    pass
                nap(0.4)
            else:
                time.sleep(0.5)
        return
    # The speaker's /proc status, which this loop rewrites from the timeline when it changes. The
    # voice's stops and the XRUNs are this process's own to apply (drop, show_xrun): each waits on
    # what the status has shown, not on how soon this loop or a reader of the status runs. The loop
    # sleeps until the status can next change or a request comes due (next_change), on the Pi's clock,
    # and looks for new timeline items every 20 ms of real time in between: the voice appends its
    # items as a clip begins, ahead of the sounds and requests they hold. So a service whose case has
    # ended neither rewrites its status nor spins.
    status = os.path.join(ASOUND, "card3", "pcm0p", "sub0", "status")
    # late-apply: the service gets to each stop request 7 s after it is due, as a service its
    # machine's load holds up would.
    held = 7000 if "late-apply" in SCENARIO else 0
    size, items, done, shown, wake = -1, [], set(), None, 0
    while test_running():
        try:
            current = os.path.getsize(spath("timeline.jsonl"))
        except OSError:
            current = 0
        t = now_ms()
        if current != size or t >= wake:
            if current != size:
                size = current
                items = timeline()
            due = [i for i in items if i["kind"] in ("stop-request", "xrun") and i["pid"] == os.getpid() and i["due"] + (held if i["kind"] == "stop-request" else 0) <= t and i["id"] not in done]
            if due:
                done.add(due[0]["id"])
                (show_xrun if due[0]["kind"] == "xrun" else drop)(status, items, due[0])
                shown, wake = None, 0
                continue
            text = status_text(items, t)
            if text != shown:
                replace_status(status, text)
                shown = text
            wake = next_change(items, t, done, held)
        time.sleep(min(max(1, wake - now_ms()) * SCALE_MILLI / 1000, 20) / 1000)


def next_change(items, t, done, held):
    """The first time after T at which status_text can change or a stop or an XRUN comes due: a
    sound's start (as slow-status shows it) or end, its cut and the rewind's idle close after it,
    every millisecond while a stream drains, and each request's due time (HELD later for a stop).
    FAR when nothing will."""
    late = 3000 if "slow-status" in SCENARIO else 0
    times = []
    for i in items:
        if i["kind"] == "sound":
            times += [i["start"] + late, i["end"]]
            if "cut_at" in i:
                times += [i["cut_at"], i["cut_at"] + 300]
                if i.get("drain") and i["cut_at"] <= t < i["end"]:
                    times.append(t + 1)
        elif i["kind"] in ("stop-request", "xrun") and i["pid"] == os.getpid() and i["id"] not in done:
            times.append(i["due"] + (held if i["kind"] == "stop-request" else 0))
    return min((x for x in times if x > t), default=FAR)


def status_text(items, t):
    """The status at T: RUNNING while a sound plays, with 30 ms queued, or a draining stream's true
    queue; a dropped stream is closed at once, or, with rewind, keeps running for its 300 ms idle
    close with 80 ms of silence queued, as the Output does on a device that rewinds. With
    slow-status, a stream shows as running only 3 s after its sound starts: well after a driver
    that sleeps 300 ms past first_audio and looks once would look."""
    late = 3000 if "slow-status" in SCENARIO else 0
    active = [s for s in items if s["kind"] == "sound" and s["start"] + late <= t < s["end"] and s.get("drain", True)]
    if not active:
        if "rewind" in SCENARIO and any(s["kind"] == "sound" and "cut_at" in s and s["cut_at"] <= t < s["cut_at"] + 300 for s in items):
            return STATUS_RUNNING % 3840
        return "closed\n"
    delay = 1440
    for s in active:
        if s.get("drain") and t >= s["cut_at"]:
            delay = (s["end"] - t) * 48
    return STATUS_RUNNING % delay


def replace_status(status, text):
    tmp = status + ".tmp"
    with open(tmp, "w") as f:
        f.write(text)
    os.replace(tmp, status)


def serve_once(status, text, then):
    """Answer the next read of the status with TEXT, as the kernel computes /proc status as it is
    read: a FIFO takes the status's place until a reader opens it and gets TEXT; THEN puts a file
    back before that read ends, so no later read opens the FIFO."""
    os.mkfifo(status + ".fifo")
    os.replace(status + ".fifo", status)
    deadline = time.time() + 120
    while True:
        try:
            fd = os.open(status, os.O_WRONLY | os.O_NONBLOCK)
            break
        except OSError as error:
            if error.errno != errno.ENXIO:
                raise
            if time.time() > deadline:
                write("fake-error", "nothing read the speaker's status in 120 s\n")
                then()
                return
            time.sleep(0.001)
    try:
        os.write(fd, text.encode())
    except BrokenPipeError:
        write("fake-error", "the reader of the speaker's status left before its read\n")
    try:
        then()
    finally:
        os.close(fd)


def show_xrun(status, items, xrun):
    """An underrun the speaker does not log: its stream is in XRUN for exactly one read of the
    status, which the poller gets however late it reads."""
    serve_once(status, STATUS_XRUN, lambda: replace_status(status, status_text(items, now_ms())))


def drop(status, items, request):
    """The voice's stop: the stream stops its audio within 5 ms (or plays on for the drain's
    length: 800 ms on today's path, 50 ms with tail-50), and only then does the timing log get its
    stop line, timed when the status already showed the stop. The speaker logs how it cancelled.
    Leaks, each a word that plays after the stop anyway: leak-150, 150 ms on, after a pause in the
    speech; leak-1100, 1.1 s on, after a silence long enough to pass for the end; leak-after-quiet,
    150 ms on, with the speech already quiet for 1 s at the stop, which leaves the cancel untimed."""
    drain = request["drain"]
    end = -1000 if "leak-after-quiet" in SCENARIO else drain or 5
    at = now_ms()
    log_to("stops.log", "%d: applied the stop of %s, due at %d (%d ms late); %s" % (at, request["speech"], request["due"], at - request["due"], speech_span(items, request["speech"], at)))
    cut = dict(kind="cut", tag=request["speech"], at=at, sound_end=at + end, drain=drain > 0)
    after = [cut_item(i, cut) if i.get("tag") == cut["tag"] else i for i in items]
    replace_status(status, status_text([i for i in after if i], at))
    at = now_ms()
    append(dict(cut, at=at, sound_end=at + end))
    emit(kind="timing", due=at, event="stop", session_id="session-1", reason=request["reason"])
    # capture-gap-after-stop-MS: after the first stop, the rig's capture loses MS ms from 500 ms on,
    # before the next question, as an overrun on a loaded machine does, which the fake arecord
    # reports: every later sound sits MS ms earlier in the file, and the recording's early bounds
    # come from its start alone (Sol's run of #149 at 44738566 read leak-apart-chime UNKNOWN so).
    for ms in (100, 300):
        if "capture-gap-after-stop-%d" % ms in SCENARIO and not read("stop-count"):
            emit(kind="capture-gap", start=at + 500, end=at + 500 + ms)
    write("stop-count", "%d\n" % (int(read("stop-count", "0").strip() or 0) + 1))
    emit(kind="log", due=at, level="INFO", msg="speaker cancel", fields={"device": "plughw:CARD=J75,DEV=0", "way": "rewind" if "rewind" in SCENARIO else "drop"})
    leak = 1100 if "leak-1100" in SCENARIO else 150 if SCENARIO & {"leak-150", "leak-after-quiet"} else None
    if leak is not None:
        emit(kind="sound", start=at + leak, end=at + leak + 250, tag="leaked-word")


def speech_span(items, tag, at):
    """Where the speech TAG's sound stands at AT, for stops.log: its start and end, and whether it
    was still playing."""
    for item in items:
        if item["kind"] == "sound" and item.get("tag") == tag:
            return "the speech runs %d to %d, %s at %d" % (item["start"], item["end"], "still playing" if item["start"] <= at < item["end"] else "over", at)
    return "no sound of %s" % tag


# ---- the voice ----


def voice_state(fn):
    with open(spath("voice.lock"), "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        state = json.loads(read("voice.json") or "{}")
        result = fn(state)
        write("voice.json", json.dumps(state))
        return result


# The speaker plays a frame after the audio queued before it: the Output keeps about 30 ms queued
# (status_text's RUNNING delay), so the voice's first frame, logged as first_audio when it is
# written (internal/audio, Output.next), is heard 30 ms later. A cancel drops the queue, so a
# speech's sound ends where its cut puts it.
SPEAKER_QUEUE_MS = 30
# The service's "audible" line for each speech on the chime or the voice input gives when its first
# sample left the speaker's buffer, by the stream's account (audible_mono_ns); the service logs it
# once that time has passed, stamped at it (#154), and the rig hears it DEVICE_LATENCY_MS later, the
# same for both inputs: 8 ms, or 25 ms with device-latency-25. The voice, at 24 kHz, leads by its
# resampler's filter (65 samples at 48 kHz); each time is good to about 1 us. Every line counts no
# disruption, but with audible-disrupted the voice's counts one, as after an underrun between the
# chime and the answer.
# With no-audible the service logs no such lines, as a build before them.
DEVICE_LATENCY_MS = 25 if "device-latency-25" in SCENARIO else 8


def speech_number(tag):
    """The number the speaker gives the speech TAG (internal/audio, SpeechEvent.Speech), the same on
    its first_audio, speech_end and audible lines: one per tag, from its bytes."""
    return 1 + sum(byte * 257**i for i, byte in enumerate(tag.encode())) % 1_000_003 if tag else 0


def audible(input_name, heard, session, tag=None):
    """The service's audible line for a sound on INPUT_NAME the rig hears at HEARD."""
    if "no-audible" in SCENARIO:
        return
    line = dict(kind="timing", due=heard - DEVICE_LATENCY_MS, event="audible", input=input_name, session_id=session,
                speech=speech_number(tag), audible_mono_ns=(heard - DEVICE_LATENCY_MS) * 1_000_000,
                audible_lead_ns=1_354_167 if input_name == "voice" else 0,
                audible_err_ns=1001, disruptions=1 if input_name == "voice" and "audible-disrupted" in SCENARIO else 0,
                **({"tag": tag} if tag else {}))
    emit(**line)
    if "duplicate-audible" in SCENARIO:
        emit(**line)
    if "conflicting-audible" in SCENARIO:
        emit(**dict(line, audible_mono_ns=line["audible_mono_ns"] + 1_000_000))


def speech(tag, start, length, session="session-1", text=None):
    """The voice speaks: its first frame, the fact sentence, the sound, the speaker's stream line,
    the end of its speech and voice_spoken."""
    emit(kind="timing", due=start, tag=tag, event="first_audio", session_id=session, speech=speech_number(tag))
    emit(kind="timing", due=start, tag=tag, event="fact_audio", session_id=session)
    # As internal/audio's alsaStream logs it for the hw_params new_case writes (480 and 1920 frames
    # at 48 kHz): period and buffer are time.Durations, which the journal holds in nanoseconds.
    emit(kind="log", due=start, tag=tag, level="INFO", msg="speaker stream", fields={"device": "plughw:CARD=J75,DEV=0", "rate": 48000, "channels": 2, "period": 10_000_000, "buffer": 40_000_000, "rewind": True})
    emit(kind="sound", start=start + SPEAKER_QUEUE_MS, end=start + length, tag=tag,
         **({"text": text} if text is not None else {}))
    audible("voice", start + SPEAKER_QUEUE_MS, session, tag)
    emit(kind="timing", due=start + length, tag=tag, event="speech_end", session_id=session, speech=speech_number(tag))
    spoken(tag, start + length, session)


def spoken(tag, at, session):
    """The end of the voice's speech on /ws: voice_spoken at AT."""
    if "no-spoken" in SCENARIO:
        return
    fields = {"session_id": session}
    if "spoken-words" in SCENARIO:
        fields["text"] = "the answer"
    if "other-session" in SCENARIO:
        fields["session_id"] = "session-2"
    emit(kind="ws", due=at, tag=tag, event=dict(type="voice_spoken", **fields))


# The longest an answer plays that only a stop ends: each of the first stop-rounds-N answers, and one
# a stop request waits for (hold_item), so that a stop that never comes still ends the case.
ANSWER_CEILING_MS = 60_000


def wake_heard_ms():
    """How long the rig hears the 240 ms wake sound, as the voice plays it and as play-sound plays
    it alone: 200 ms; with long-wake, a louder sound whose echo stays above the threshold for longer,
    320 ms; with quiet-chime, a sound played or heard more quietly, 130 ms."""
    return 320 if "long-wake" in SCENARIO else 130 if "quiet-chime" in SCENARIO else 200


def start_heard_ms():
    """How long the rig hears the start sound, as the unit plays it at a resume and as play-sound
    plays it alone: 200 ms."""
    return 200
def write_act(kind, start, end):
    """The loopback's write calls and their record rows."""
    cases = {
        "write-file": ("file_issue", "file", "ABC", "dispatch://ABC" "-2", "paper bridge marker"),
        "write-notes": ("put_notes", "notes", "ABC" "-2", "dispatch://ABC" "-2/comment/notes-1", "meeting summary marker"),
        "write-ask": ("ask_person", "ask", "ABC" "-2", "dispatch://ABC" "-2/ask/ask-1", "ask marker"),
        "write-comment": ("comment", "comment", "ABC" "-2", "dispatch://ABC" "-2/comment/comment-1", "comment marker"),
        "write-undo": ("undo", "undo", "comment", "dispatch://ABC" "-2/comment/comment-1", ""),
    }
    name, act, target, link, text = cases[kind]
    if kind == "write-file":
        seeded()
        # Model the recorder's own session and WAV, not only its voice rows.
        def open_write(sessions):
            sessions.append({"id": "session-1", "started_at": iso(start), "ends_at": None,
                             "segments": [{"text": "synthetic file request"}, {"text": "synthetic notes request"}],
                             "test": read("span").strip() == "test"})
        sessions_state(open_write)
        write("session-1.wav", "synthetic audio")
        write("active-session", "session-1\n")
        emit(kind="ws", due=start + 10, event={"type": "session_started", "session_id": "session-1"})
        if "audit-no-active" in SCENARIO:
            def end_write(sessions):
                next(s for s in sessions if s["id"] == "session-1")["ends_at"] = now_ms()
            sessions_state(end_write)
            os.remove(spath("active-session"))
        if "audit-foreign-active" in SCENARIO:
            def foreign(sessions):
                sessions.append({"id": "foreign-2", "started_at": iso(start), "ends_at": None, "segments": [], "test": True})
            sessions_state(foreign)
            write("foreign-2.wav", "unrelated synthetic audio")
            write("active-session", "foreign-2\n")
            emit(kind="ws", due=start + 20, event={"type": "session_started", "session_id": "foreign-2"})
        # The fake records the test span it actually opened. An ordinary span
        # also emits lifecycle notifications, as the recorder does.
        span = read("span").strip()
        write("write-session-kind", span + "\n")
        if span != "test":
            log_to("write-envoy-events.log", "session.started\nsession.ended\nsummary.ready")
        if "write-no-exchange" not in SCENARIO:
            emit(kind="ws", due=end + 50, event={"type": "voice_exchange_started", "session_id": "session-1"})
        if "write-confirmation-question" in SCENARIO:
            # The voice asks for permission instead of calling file_issue. Its words are
            # fixture metadata, not a field on the public voice_spoken event.
            speech("speech-confirmation-question", end + 100, 900,
                   text="Should I file the issue in project ABC?")
            return
    if kind == "write-file" and "write-case-record" in SCENARIO:
        text = "Paper bridge marker"
    if kind == "write-file" and "write-case-unicode" in SCENARIO:
        text = "Straße"
    row = {"id": len(cases) + list(cases).index(kind), "at": iso(end + 100), "act": act, "name": name,
           "status": "held", "target": target, "link": "", "text": text}
    emit(kind="write-row", due=end + 100, act=act, row=row)
    # The write runs at once: its Dispatch call returns 300 ms after its row reads held.
    final = {"status": "ok", "link": link}
    if kind == "write-file" and "write-assigned" in SCENARIO:
        # The real client: Dispatch created the issue but did not confirm it unassigned and
        # unrouted, so the act fails and keeps the created link (internal/dispatch CreateIssue).
        final = {"status": "error", "link": link, "reason": "dispatch_assigned"}
    elif kind == "write-file" and "write-refused" in SCENARIO:
        final = {"status": "error", "link": "", "reason": "refused"}
    emit(kind="write-row", due=end + 400, act=act, row=final)


def write_rows():
    rows = {}
    for item in sorted(timeline(), key=lambda item: item.get("due", 0)):
        if item["kind"] == "write-row" and item["due"] <= now_ms():
            rows.setdefault(item["act"], {}).update(item["row"])
    return list(rows.values())


# How long after a question ends its meeting session starts, at its first final transcript, when the
# question's exchange is the session's first: late-first-wake and follow-up-late-first-wake send the
# exchange's voice_wake then, as a build up to 6e44ac48 did.
SESSION_START_MS = 1100


def react(kind, start, end):
    if "realtime-step" in SCENARIO and not read("realtime-step-at"):
        # The wall clock steps as the case's first clip begins (wall_ms).
        write("realtime-step-at", str(start))
    service = json.loads(read("service.json") or "{}")
    if not service.get("voice") or service.get("voice_off") or "sigint" in SCENARIO:
        return
    if "write-acts" in SCENARIO and kind.startswith("write-"):
        write_act(kind, start, end)
        return
    n = voice_state(lambda s: s.__setitem__("n", s.get("n", 0) + 1) or s["n"])
    if "follow-up" in SCENARIO:
        follow_up_react(kind, n, start, end)
        return
    if "wake-text" in SCENARIO:
        wake_text_react(kind, start, end)
        return
    if "late-answer" in SCENARIO:
        if kind == "question":
            emit(kind="ws", due=start + 150, event={"type": "voice_wake", "session_id": ""})
            emit(kind="ws", due=start + 250, event={"type": "voice_exchange_started", "session_id": "session-1"})
            finish = end + 3000
            emit(kind="timing", due=finish, event="exchange_end", session_id="session-1")
            if "late-inside" in SCENARIO:
                spoken("late-inside-%d" % n, end + 1000, "session-1")
            elif "late-no-ready" not in SCENARIO:
                # late-ack: an acknowledgement inside the exchange, before the late answer is held.
                if "late-ack" in SCENARIO:
                    spoken("late-ack-%d" % n, end + 1000, "session-1")
                # late-overdue: the answer comes 22 s after the question, after the driver's 20 s
                # answer timeout. late-row-early: its held row comes 19 s after the question, before
                # that timeout, and its ready 3 s later. late-stale-record: the row 19 s after the
                # question and its ready 0.5 s later, both before the timeout, while a record read
                # begun before the row returns empty after the timeout (Sol's fourth review of
                # #274). late-ready-inside: the answer is announced while its exchange is open.
                # late-reply: an agent's held reply is announced inside the exchange, before the
                # late answer.
                ready = row_due = finish + 500
                if "late-overdue" in SCENARIO:
                    ready = row_due = end + 22000
                elif "late-row-early" in SCENARIO:
                    row_due, ready = end + 19000, end + 22000
                elif "late-stale-record" in SCENARIO:
                    row_due, ready = end + 19000, end + 19500
                elif "late-ready-inside" in SCENARIO:
                    ready = row_due = end + 1500
                if "late-reply" in SCENARIO:
                    emit(kind="voice-row", due=end + 900, exchange=n, category="reply",
                         row={"id": 70, "at": iso(end + 900), "text": "The fictional bridge is ready.", "held": True})
                    emit(kind="ws", due=end + 1000, event={"type": "voice_answer_ready", "session_id": "session-1"})
                emit(kind="ws", due=ready, event={"type": "voice_answer_ready", "session_id": "session-1"})
                emit(kind="voice-row", due=row_due, exchange=n,
                     row={"id": 50 + n, "at": iso(row_due), "text": "The weather is fine.", "held": True},
                     category="held")
        elif kind == "go-ahead":
            emit(kind="ws", due=start + 150, event={"type": "voice_wake", "session_id": ""})
            emit(kind="sound", start=start + 270, end=start + 470, tag="late-wake")
            speech("speech-late", end + 800, 1000)
        return
    if kind in ("question", "second"):
        if read("stop-count"):
            # A word of a cancelled answer still plays as the next question goes in: well before its
            # chime (leak-before-chime); just before it, apart (leak-apart-chime); running into it
            # (leak-into-chime; leak-into-quiet-chime adds 70 ms to a quiet chime); or after the
            # chime and before the answer's first audio, apart from both (leak-after-chime).
            leaks = (("leak-before-chime", 30, 200), ("leak-apart-chime", 80, 110), ("leak-into-chime", 100, 250),
                     ("leak-into-quiet-chime", 200, 260), ("leak-after-chime", 700, 800))
            for scenario, leak_start, leak_end in leaks:
                if scenario in SCENARIO:
                    emit(kind="sound", start=start + leak_start, end=start + leak_end, tag="leaked-word")
            # leak-before-first: a 20 ms word after the chime, from 80 to 60 ms before the answer's
            # first_audio, as #146's second review planted it: it ends before the answer can be heard,
            # and here runs into it, less than silence_ms apart, as one sound.
            if "leak-before-first" in SCENARIO:
                emit(kind="sound", start=end + 700 - 80, end=end + 700 - 60, tag="leaked-word")
            # leak-in-queue: a 12 ms word from 15 to 27 ms after the answer's first_audio, ending 3 ms
            # before the answer is heard: within the speaker's queue, so after first_audio, and
            # running into the answer as one sound. Only timing the answer against the chime sees it.
            if "leak-in-queue" in SCENARIO:
                emit(kind="sound", start=end + 700 + 15, end=end + 700 + 27, tag="leaked-word")
                # leaked-word-audible: the leaked word's own speech logs an audible line too, its own
                # speech number, earlier than the answer's: the line nearest first_audio is then the
                # word's (Sol's review of #156 at 053df77c).
                if "leaked-word-audible" in SCENARIO:
                    audible("voice", end + 700 + 15, "session-1", "leaked-word")
            # capture-gap: the rig's capture loses 250 ms between this question's chime and its
            # answer, as an overrun does, which the fake arecord reports: every later sound sits
            # 250 ms earlier in the file (Sol's review of #156 at 053df77c).
            if "capture-gap" in SCENARIO:
                emit(kind="capture-gap", start=start + 600, end=start + 850)
        wake = start + 150
        chime = 120
        if "late-chime" in SCENARIO:
            chime = 600
        # wake-380: the median control, 80 ms over the 300 ms bound, so that even the early bound,
        # early by the time between the driver's reads of the file's size, is over it.
        if "wake-380" in SCENARIO:
            chime = 380
        chime_heard = wake_heard_ms()
        if "real-wake-pcm" in SCENARIO:
            chime_heard = 240
        # late-first-wake: the first question's voice_wake and voice_exchange_started as a build up to
        # 6e44ac48 sent them for an exchange that starts a meeting session: once the session starts,
        # at the question's first final transcript, SESSION_START_MS after the question ends
        # (internal/voice/supervisor.go, noteLocked held them until the exchange had its session), while its
        # wake_heard line and its chime keep the wake's time, and the voice speaks before them.
        sent = wake
        if "late-first-wake" in SCENARIO and not voice_state(lambda s: s.get("session")):
            voice_state(lambda s: s.__setitem__("session", True))
            sent = end + SESSION_START_MS
        emit(kind="ws", due=sent, event={"type": "voice_wake", "session_id": ""})
        if not ("no-wake-after-stop" in SCENARIO and read("stop-count")):
            emit(kind="timing", due=wake, event="wake_heard", session_id="session-1")
        emit(kind="timing", due=wake + 5, event="wake_chime_queued", session_id="session-1")
        emit(kind="ws", due=wake + 20, event={"type": "transcript", "session_id": "session-1", "speaker": 0, "text": "the injected question", "start_time": 0})
        if not ("no-chime-after-stop" in SCENARIO and read("stop-count")):
            emit(kind="sound", start=wake + chime, end=wake + chime + chime_heard, tag="chime-%d" % n)
            audible("chime", wake + chime, "")
        if service.get("engine") == "gptlive":
            # The exchange loop: GPT-Live's session opens, or its kept one unmutes, soon after the
            # wake, while the question still plays; the loop logs no turn_end.
            emit(kind="ws", due=max(wake + 100, sent), event={"type": "voice_exchange_started", "session_id": "session-1"})
        else:
            emit(kind="ws", due=end + 200, event={"type": "voice_exchange_started", "session_id": "session-1"})
            emit(kind="timing", due=end + 200, event="turn_end", session_id="session-1")
        if "ask-agent" in SCENARIO:
            write("active-session", "session-1\n")
            body = "Check the bridge. Recorder session session-1; capture clock 12:00 to 12:01 UTC. GET /api/sessions/session-1/segments; timestamp can be later."
            if "agent-no-pointer" in SCENARIO:
                body = "Check the bridge."
            emit(kind="probe", due=end + 300, step="received", fields={"from": "pi-session-1", "event": "request-1", "text": body})
            ready = end + 1200
            emit(kind="ws", due=ready, event={"type": "voice_answer_ready", "session_id": "session-1"})
            if "agent-speech-instead" in SCENARIO:
                emit(kind="sound", start=ready + 30, end=ready + 690, tag="premature-speech")
            elif "agent-no-sound" not in SCENARIO:
                emit(kind="sound", start=ready + 30, end=ready + 690, tag="answer-sound")
                if "agent-speech-after-sound" in SCENARIO:
                    emit(kind="sound", start=ready + 900, end=ready + 1560, tag="premature-speech")
                if "agent-speech-overlap" in SCENARIO:
                    emit(kind="sound", start=ready + 30, end=ready + 690, tag="premature-speech")
                if "agent-speech-tail" in SCENARIO:
                    emit(kind="sound", start=ready + 600, end=ready + 800, tag="premature-speech")
        tag = "speech-%d" % n
        # The clip's true times, by the fake's own clock, beside the answer's tag: the self-test
        # checks the driver's intervals against them (true_fact_median).
        log_to("questions.log", "%s %d %d" % (tag, start, end))
        if "ask-agent" in SCENARIO:
            pass
        else:
            length = 7000 if "delivery" in SCENARIO and kind == "second" else 7000 if "long" in SCENARIO else 600
            # stop-rounds-N: the step asks N questions to stop each answer (playback-cancel's
            # --stops N), and only then the questions whose answers it plays to their end. Each of
            # the first N answers plays until its stop (POST /api/pause) ends it, ANSWER_CEILING_MS at
            # most, so that a driver its machine holds up still pauses during speech; the rest end by
            # themselves.
            rounds = next((int(t[len("stop-rounds-"):]) for t in SCENARIO if t.startswith("stop-rounds-")), 0)
            asked = voice_state(lambda s: s.__setitem__("questions", s.get("questions", 0) + 1) or s["questions"])
            if asked <= rounds:
                length = ANSWER_CEILING_MS
            # The acknowledgement cases shape the first answer only: the delivery control's second
            # answer is ordinary speech, so that its pause can cut it.
            if kind == "question" and ("early-ack" in SCENARIO or "slow-first-answer" in SCENARIO):
                ack = wake + (200 if "overlay-ack" in SCENARIO else 470 if "real-wake-pcm" in SCENARIO else 500)
                answer = end + (3500 if "slow-first-answer" in SCENARIO else 700)
                if "early-ack" in SCENARIO:
                    emit(kind="timing", due=ack - 100, event="first_audio", session_id="session-1", speech=speech_number(tag))
                    emit(kind="sound", start=ack, end=ack + (80 if "overlay-ack" in SCENARIO else 500), tag="ack-%d" % n)
                emit(kind="sound", start=answer, end=answer + length, tag=tag)
                spoken(tag, answer + length, "session-1")
            else:
                speech(tag, end + 700, length)
        if "delivery" in SCENARIO and kind == "question":
            emit(kind="timing", due=end + 2200, event="exchange_end", session_id="session-1")
        if "go-ahead" in SCENARIO:
            emit(kind="ws", due=end + 1500, event={"type": "voice_answer_ready", "session_id": "session-1"})
            voice_state(lambda s: s.__setitem__("ready", True))
    elif kind == "go-ahead" and "ask-agent" in SCENARIO:
        emit(kind="sound", start=end + 150, end=end + 350, tag="go-ahead-wake")
        if "agent-no-words" not in SCENARIO:
            emit(kind="sound", start=end + 1300, end=end + 3300, tag="agent-words")
        emit(kind="ws", due=end + 3400, event={"type": "voice_spoken", "session_id": "session-1"})
    elif kind == "go-ahead":
        state = voice_state(lambda s: dict(s))
        if state.get("ready"):
            tag = "said-%d" % n
            emit(kind="sound", start=end + 300, end=end + 900, tag=tag)
            emit(kind="ws", due=end + 900, tag=tag, event={"type": "voice_spoken", "session_id": "session-1"})
    if kind == "question" and n == 1:
        first = end + 700
        if "underrun" in SCENARIO:
            emit(kind="log", due=first + 500, level="WARN", msg="speaker underrun", fields={"device": "plughw:CARD=J75,DEV=0", "underruns": 1, "buffer": 40_000_000})
        if "xrun" in SCENARIO:
            emit(kind="xrun", due=first + 500)


# ---- the wake-text step's voice ----

# The wake-text step runs one recorder session for each of the three states c-wake names, in this
# order: nothing-held, held and cut. Each gets a session of its own here (session-1, session-2,
# session-3), so that a line of another session can be told from the wake's own. Each question wakes
# the voice, opens its exchange and writes the wake_told line of that wake, which finds nothing
# held; the held and cut questions are answered after their exchange ended, with an answer decided
# held (held) or pending still (cut), and the go-ahead's wake then tells the voice of it and writes
# the line the step reads. Each session the fake opens is a test session where the resume was a test
# span, and /ws names it with session_started, as the unit does, so the step's exit can delete it.
# The scenarios shape that line and that answer: wake-text-no-line writes none, -held-nothing says
# nothing-held with 0, -no-count holds no count, -held-2 says 2, -dgagent
# names the other voice, -other-session names a session the step never ran, -twice writes the line
# twice, -first-held makes the nothing-held wake's own line say held 1, -first-count makes it say
# nothing-held with 1, -cut-nothing makes the cut wake's say nothing-held, -second-held leaves an
# agent's reply held beside the answer, -decided decides the cut answer just before its wake,
# -cut-decided-first has it decided at once, -cut-part-decided puts a decided row beside the pending
# one, -cut-part-later adds such a row just before the wake, -decided-after-wake decides the answer
# between voice_wake and the wake's line, -dropped says the voice journal dropped lines,
# -no-answer gives the held question no answer, -spoke-inside answers it inside its exchange too,
# -first-words writes words of the voice in the nothing-held session, -same-session puts the held
# question in the nothing-held state's session, -no-exchange opens the first session and never
# names its exchange, and -person-session ends a person's own session while the step runs.
WAKE_TEXT_STATES = ("nothing-held", "held", "cut")


def wake_text_open(session, t):
    """Open SESSION at T, as the unit opens a recorder session at the first words it hears: a test
    session where the resume was a test span (span), which session_started names on /ws."""
    seeded()

    def add(sessions):
        segment = {"speaker": 0, "text": "the question", "start_time": 0, "end_time": 0, "timestamp": iso(t)}
        sessions.append({"id": session, "started_at": iso(t), "ends_at": None, "segments": [segment, dict(segment)],
                         "test": read("span").strip() == "test"})

    sessions_state(add)
    emit(kind="ws", due=t + 100, event={"type": "session_started", "session_id": session})


def wake_text_react(kind, start, end):
    if kind == "question":
        n = voice_state(lambda s: s.__setitem__("questions", s.get("questions", 0) + 1) or s["questions"])
        state = WAKE_TEXT_STATES[min(n, len(WAKE_TEXT_STATES)) - 1]
        session = "session-%d" % n
        if n == 2 and "wake-text-same-session" in SCENARIO:
            # The held state's question goes on in the session that nothing-held's pause ended.
            session = "session-1"
        else:
            wake_text_open(session, start)
        write("active-session", session + "\n")
        if n == 1 and "wake-text-dropped" in SCENARIO:
            emit(kind="raw", due=start + 50, text="2026/11/19 10:00:05 voice: journal dropped 3 lines")
        if n == 1 and "wake-text-person-session" in SCENARIO:
            # A person's own session, ended, which /ws named while the step ran: no test session.
            def person(sessions):
                segment = {"speaker": 0, "text": "a person", "start_time": 0, "end_time": 0, "timestamp": iso(start)}
                sessions.append({"id": "person-1", "started_at": iso(start), "ends_at": start,
                                 "segments": [segment, dict(segment)], "test": False})
            sessions_state(person)
            emit(kind="ws", due=start + 50, event={"type": "session_started", "session_id": "person-1"})
        emit(kind="ws", due=start + 150, event={"type": "voice_wake", "session_id": ""})
        if not (n == 1 and "wake-text-no-exchange" in SCENARIO):
            emit(kind="ws", due=start + 250, event={"type": "voice_exchange_started", "session_id": session})
        wake_text_line(start + 400, session, state, "question")
        if state == "nothing-held":
            if "wake-text-first-words" in SCENARIO:
                # Words of the voice in the new session, before its wake, so that every read the
                # step begins after the wake holds them.
                emit(kind="voice-row", due=start + 100, session=session, exchange=1, category="said",
                     row={"id": 40, "at": iso(start + 100), "text": "The weather is fine.", "held": False})
            return
        if state == "held" and "wake-text-spoke-inside" in SCENARIO:
            emit(kind="ws", due=end + 500, event={"type": "voice_spoken", "session_id": session})
        # The answer comes after the exchange ended, so it is held: decided held in the held state,
        # and still undecided in the cut state, where the page shows it under uncertain and pending.
        finish = end + 2000
        emit(kind="timing", due=finish, event="exchange_end", session_id=session)
        if state == "held" and "wake-text-no-answer" in SCENARIO:
            return
        decided = state == "held" or (state == "cut" and "wake-text-cut-decided-first" in SCENARIO)
        # One row of words, or two with wake-text-two-rows and -two-speeches: the voice can give one
        # late answer as two speeches, and the page's view of the record says of no row which speech
        # it is of.
        for r in range(2 if SCENARIO & {"wake-text-two-rows", "wake-text-two-speeches"} else 1):
            row = {"id": 50 + n + 10 * r, "at": iso(finish + 500),
                   "text": "The weather is fine." if r == 0 else "The weather is fine in the north.",
                   "held": decided}
            if not decided:
                row["pending"] = True
            emit(kind="voice-row", due=finish + 500, session=session, exchange=1,
                 category="held" if decided else "uncertain", row=row)
        if state == "cut" and "wake-text-cut-part-decided" in SCENARIO:
            wake_text_decided_row(finish + 500, session)
        if state == "held" and "wake-text-second-held" in SCENARIO:
            emit(kind="voice-row", due=finish + 500, session=session, exchange=1, category="replies",
                 row={"id": 70, "at": iso(finish + 500), "text": "The fictional bridge is ready.", "held": True})
    elif kind == "go-ahead":
        n = voice_state(lambda s: s.__setitem__("go-aheads", s.get("go-aheads", 0) + 1) or s["go-aheads"])
        state = WAKE_TEXT_STATES[min(n + 1, len(WAKE_TEXT_STATES)) - 1]
        session = "session-%d" % (n + 1)
        wake_at = start + 150
        if state == "held" and "wake-text-late-wake" in SCENARIO:
            # The hub stamps voice_wake as it broadcasts it, behind whatever the loop's effects
            # queue runs then (internal/server/hub.go, internal/voice/supervisor.go, notifyLocked),
            # while the line is stamped as the telling ends, on another goroutine: nothing orders
            # the two, and the line can be the older of them.
            wake_at = start + 700
        emit(kind="ws", due=wake_at, event={"type": "voice_wake", "session_id": ""})
        if state == "cut" and "wake-text-decided" in SCENARIO:
            # The answer's delivery is decided 50 ms before the wake, so that every read the step
            # begins after the wake finds it decided.
            write("wake-text-decided-at", "%d\n" % (start + 100))
        if state == "cut" and "wake-text-cut-part-later" in SCENARIO:
            wake_text_decided_row(start + 100, session)
        line_at = start + 400
        if state == "cut" and "wake-text-decided-after-wake" in SCENARIO:
            # The unit sends voice_wake before the wake reads the record, and other work of its queues
            # can come between. A read begun after voice_wake then finds the answer pending where the
            # wake finds it decided. The line comes after the wake's read.
            write("wake-text-decided-at", "%d\n" % (start + 2500))
            line_at = start + 3000
        wake_text_line(line_at, session, state, "go-ahead")
        if state == "held" and "wake-text-two-wakes" in SCENARIO:
            # A second wake of the same session, with a line of its own: no line can be read as the
            # first wake's. Both wakes come before either line, so that a read that holds one line
            # holds both wakes.
            emit(kind="ws", due=start + 250, event={"type": "voice_wake", "session_id": ""})
            wake_text_line(start + 360, session, state, "go-ahead")


def wake_text_decided_row(due, session):
    """A row of the late answer whose delivery is decided held, beside the one still pending."""
    emit(kind="voice-row", due=due, session=session, exchange=1, category="held",
         row={"id": 90, "at": iso(due), "text": "The weather is fine.", "held": True})


def wake_text_line(due, session, state, which):
    """The wake_told line of the wake of WHICH clip in STATE, as the unit writes it: the voice it
    told, the text it sent and how many results were held. A question's wake finds nothing held; a
    go-ahead's finds the one late answer."""
    voice, text, held = "gptlive", "nothing-held", 0
    if which == "go-ahead":
        text, held = "held", 1
        if state == "held":
            if "wake-text-no-line" in SCENARIO:
                return
            if "wake-text-held-nothing" in SCENARIO:
                text, held = "nothing-held", 0
            if "wake-text-no-count" in SCENARIO:
                held = None
            if "wake-text-held-2" in SCENARIO:
                held = 2
            if "wake-text-two-speeches" in SCENARIO:
                held = 2
            if "wake-text-held-0" in SCENARIO:
                held = 0
            if "wake-text-dgagent" in SCENARIO:
                voice = "dgagent"
            if "wake-text-other-session" in SCENARIO:
                session = "session-9"
        if state == "cut" and "wake-text-cut-nothing" in SCENARIO:
            text, held = "nothing-held", 0
    elif state == "nothing-held" and "wake-text-first-held" in SCENARIO:
        text, held = "held", 1
    elif state == "nothing-held" and "wake-text-first-count" in SCENARIO:
        held = 1
    elif state == "nothing-held" and "wake-text-first-no-count" in SCENARIO:
        held = None
    item = {"kind": "timing", "due": due, "event": "wake_told", "session_id": session,
            "voice": voice, "text": text}
    if held is not None:
        item["held"] = held
    emit(**item)
    if which == "go-ahead" and state == "held" and "wake-text-twice" in SCENARIO:
        emit(**item)


# ---- the follow-up step's voice ----

# The follow-up step's fake voice answers each question, and each follow-up it hears inside its
# exchange, with one loud sound FOLLOW_ANSWER_MS long, FOLLOW_ONSET_MS after the clip ends. By default
# it is the build after GPT-Live's speech boundaries: its speech opens with a pre-roll 100 ms before
# the first loud frame, where it logs first_audio; voice_spoken comes 2 s after the last loud frame,
# and the exchange ends 10 s after it (exchange_end, reason quiet), unless a follow-up with no wake
# comes first, which continues the exchange: its end then moves to 10 s after the answer to that.
# follow-up-main is main's build: first_audio at the stream's first zero delta, 300 ms after the
# question and 2 s before the answer's sound, no voice_spoken, no exchange_end, and an exchange that
# never ends by quiet, so that it answers every follow-up, and hears each later question inside it as
# the room's words, with no wake (internal/voice/supervisor.go, OnTranscript), no chime and no new
# first_audio, which the loop logs once an exchange. follow-up-end-N ends the exchange N ms after
# the last loud frame; follow-up-early-first-audio logs first_audio as main's build does, 2 s before
# the answer's sound; follow-up-late-answer answers a follow-up after its exchange ended, though it
# logged that end; follow-up-no-answer answers no follow-up, though it hears one inside its exchange:
# the follow-up's words still continue it (internal/voice/supervisor.go, OnTranscript: room speech moves
# lastRoom and re-arms the quiet), so its end moves to 10 s after their transcript, which comes
# FOLLOW_HEARD_MS after the clip ends; follow-up-wake hears a wake in each follow-up (voice_wake).
# follow-up-late-first-wake sends the first question's voice_wake and voice_exchange_started as a
# build up to 6e44ac48 did for an exchange that starts a meeting session: once the session starts, at
# the question's first final transcript, SESSION_START_MS after the question ends
# (internal/voice/supervisor.go, noteLocked held them until the exchange had its session), while its
# wake_heard line and its chime keep the wake's time. follow-up-ack says a FOLLOW_ACK_MS word before
# each answer, in the speech that then carries the answer, as GPT-Live answered the bare wake word
# ("Go ahead. Paris.") on the Pi on 2026-12-14: in the session's first exchange
# FOLLOW_ACK_AFTER_SESSION_MS after its voice_wake reached /ws, and in each later one
# FOLLOW_ACK_AFTER_WAKE_MS after the wake, while the question goes on. first_audio is then the word's,
# 100 ms before it, and the answer comes FOLLOW_ACK_ANSWER_MS after the question ends. follow-ups.log
# keeps each follow-up's times and whether it came inside the exchange, and each answer's and word's
# true sound, which the checks compare with what the driver read. follow-up-no-think is a voice whose
# think step fails, as Deepgram's did on the Pi on 2026-12-17 (FAILED_TO_THINK): it never speaks, so
# no first_audio and no voice_spoken; the unit plays its error sound FOLLOW_ERROR_AFTER_MS after each
# question ends, FOLLOW_ERROR_MS long, and the exchange ends 10 s after that sound, by quiet. It
# answers no follow-up.
FOLLOW_ONSET_MS = 800
FOLLOW_ANSWER_MS = 1500
FOLLOW_HEARD_MS = 500
FOLLOW_ACK_MS = 500
FOLLOW_ACK_AFTER_SESSION_MS = 100
FOLLOW_ACK_AFTER_WAKE_MS = 900
FOLLOW_ACK_ANSWER_MS = 2300
# After its last loud frame each answer has quiet frames, peaks of 120 (below the loud level, over
# -50 dBFS), from FOLLOW_TAIL_MS[0] to FOLLOW_TAIL_MS[1] ms after it, as GPT-Live's stream had them up
# to 1.9 s after its last loud frame: a driver that read the last word at -50 dBFS would read it
# that much late.
FOLLOW_TAIL_MS = (1700, 1900)
FOLLOW_TAIL_LEVEL = 120
FOLLOW_ERROR_AFTER_MS = 2500
FOLLOW_ERROR_MS = 600


def follow_up_window():
    """How long after its last loud frame the fake voice's exchange ends: 10 s, or follow-up-end-N."""
    return next((int(t[len("follow-up-end-"):]) for t in SCENARIO if t.startswith("follow-up-end-")), 10000)


def follow_up_react(kind, n, start, end):
    """The follow-up step's voice, for a clip of KIND played from START to END (react's Nth)."""
    if kind == "question":
        if "follow-up-main" in SCENARIO and voice_state(lambda s: "exchange" in s):
            follow_up_answer(n, end, False)
            return
        wake = start + 150
        session = voice_state(lambda s: s.get("session", False))
        voice_state(lambda s: s.__setitem__("session", True))
        sent = end + SESSION_START_MS if "follow-up-late-first-wake" in SCENARIO and not session else wake
        emit(kind="ws", due=sent, event={"type": "voice_wake", "session_id": ""})
        emit(kind="timing", due=wake, event="wake_heard", session_id="session-1")
        chime = 650 if "follow-up-late-chime" in SCENARIO else 120
        chime_length = 240 if "real-wake-pcm" in SCENARIO else wake_heard_ms()
        emit(kind="sound", start=wake + chime, end=wake + chime + chime_length, tag="chime-%d" % n)
        emit(kind="ws", due=max(wake + 100, sent), event={"type": "voice_exchange_started", "session_id": "session-1"})
        ack = None
        if "follow-up-ack" in SCENARIO:
            ack = sent + FOLLOW_ACK_AFTER_SESSION_MS if sent > wake else wake + FOLLOW_ACK_AFTER_WAKE_MS
        if "follow-up-early-ack" in SCENARIO:
            ack = wake + (200 if "overlay-ack" in SCENARIO else 470 if "real-wake-pcm" in SCENARIO else 500)
        if "follow-up-no-think" in SCENARIO:
            follow_up_no_think(n, end)
            return
        follow_up_answer(n, end, True, ack)
    elif kind == "follow-up":
        if "follow-up-wake" in SCENARIO:
            emit(kind="ws", due=start + 150, event={"type": "voice_wake", "session_id": ""})
        exchange = voice_state(lambda s: dict(s.get("exchange", {})))
        inside = "follow-up-main" in SCENARIO or start < exchange.get("closes", 0)
        log_to("follow-ups.log", "follow-up %d %d %s" % (start, end, "inside" if inside else "after"))
        if not (inside or "follow-up-late-answer" in SCENARIO) or "follow-up-no-think" in SCENARIO:
            return
        if exchange.get("end_tag"):
            # The follow-up continues the exchange: the end it had coming is gone.
            emit(kind="cut", tag=exchange["end_tag"], at=start, sound_end=start)
        if "follow-up-no-answer" in SCENARIO:
            if inside and "follow-up-main" not in SCENARIO:
                closes = end + FOLLOW_HEARD_MS + follow_up_window()
                tag = "heard-%d" % n
                emit(kind="timing", due=closes, tag=tag, event="exchange_end", session_id="session-1", reason="quiet")
                voice_state(lambda s: s.__setitem__("exchange", {"closes": closes, "end_tag": tag}))
            return
        follow_up_answer(n, end, False)


def follow_up_no_think(n, end):
    """The unit's error sound for a question that ended at END, which the voice that cannot think
    (follow-up-no-think) never answers, and the exchange's end 10 s after that sound."""
    start = end + FOLLOW_ERROR_AFTER_MS
    stop = start + FOLLOW_ERROR_MS
    emit(kind="sound", start=start, end=stop, tag="error-%d" % n)
    log_to("follow-ups.log", "error error-%d %d %d" % (n, start, stop))
    end_tag = "exchange-end-%d" % n
    closes = stop + follow_up_window()
    emit(kind="timing", due=closes, tag=end_tag, event="exchange_end", session_id="session-1", reason="quiet")
    voice_state(lambda s: s.__setitem__("exchange", {"closes": closes, "end_tag": end_tag}))


def follow_up_answer(n, end, opens, ack=None):
    """The answer to a clip that ended at END; OPENS when it is the exchange's first speech, whose
    first_audio the loop logs once an exchange. ACK is when the word before it starts (follow-up-ack),
    or None."""
    main = "follow-up-main" in SCENARIO
    tag = "speech-%d" % n
    early = main or "follow-up-early-first-audio" in SCENARIO
    onset = end + (2300 if early else FOLLOW_ACK_ANSWER_MS if ack is not None else FOLLOW_ONSET_MS)
    last = onset + FOLLOW_ANSWER_MS
    if opens:
        first_audio = end + 300 if early else (onset if ack is None else ack) - 100
        if "follow-up-late-chime-early" in SCENARIO:
            first_audio = end - 1800  # 550 ms after the wake in question-long
        emit(kind="timing", due=first_audio, tag=tag, event="first_audio", session_id="session-1", speech=speech_number(tag))
    if ack is not None:
        ack_ms = 80 if "overlay-ack" in SCENARIO else FOLLOW_ACK_MS
        emit(kind="sound", start=ack, end=ack + ack_ms, tag="ack-%d" % n)
        log_to("follow-ups.log", "ack %s %d %d" % (tag, ack, ack + ack_ms))
    if "follow-up-pause" in SCENARIO:
        # A word, then a 4 s pause inside the answer, as run 1's answer q18 had: its last word is
        # the answer's end, not the first word's (D21).
        emit(kind="sound", start=onset, end=onset + 300, tag=tag + "-word")
        onset += 300 + 4000
        last = onset + FOLLOW_ANSWER_MS
    emit(kind="sound", start=onset, end=last, tag=tag)
    emit(kind="sound", start=last + FOLLOW_TAIL_MS[0], end=last + FOLLOW_TAIL_MS[1], tag="quiet-%d" % n, level=FOLLOW_TAIL_LEVEL)
    log_to("follow-ups.log", "answer %s %d %d" % (tag, onset, last))
    if main:
        voice_state(lambda s: s.__setitem__("exchange", {"closes": FAR}))
        return
    emit(kind="timing", due=last + 2000, tag=tag, event="speech_end", session_id="session-1", speech=speech_number(tag))
    spoken(tag, last + 2000, "session-1")
    end_tag = "exchange-end-%d" % n
    closes = last + follow_up_window()
    emit(kind="timing", due=closes, tag=end_tag, event="exchange_end", session_id="session-1", reason="quiet")
    voice_state(lambda s: s.__setitem__("exchange", {"closes": closes, "end_tag": end_tag}))


def stop_speech(stop_at, reason, cause):
    """The voice's stop, at STOP_AT, of the answer playing then, for REASON (the stop line's);
    stops.log names CAUSE."""
    items = timeline()
    for item in items:
        if item["kind"] == "sound" and item["tag"].startswith("speech-") and item["start"] <= stop_at < item["end"]:
            drain = "drain" in SCENARIO
            if ASOUND:
                # The service applies the stop, as it writes the speaker's status (drop): the
                # audio's tail after it, in ms.
                tail = 800 if drain else 50 if "tail-50" in SCENARIO else 21 if "tail-21" in SCENARIO else 0
                emit(kind="stop-request", due=stop_at, speech=item["tag"], drain=tail, reason=reason)
                # The answer the request is for plays on until the service applies it, however
                # late: a stop on its way ends the answer, not the clock (hold_item).
                emit(kind="hold", tag=item["tag"], at=stop_at, until=item["start"] + ANSWER_CEILING_MS)
                log_to("stops.log", "%d: %s; requested the stop of %s, due at %d; %s" % (now_ms(), cause, item["tag"], stop_at, speech_span(items, item["tag"], stop_at)))
            else:
                # The Output drops its queue within 5 ms; today's path drains 800 ms more.
                emit(kind="cut", tag=item["tag"], at=stop_at, sound_end=stop_at + (800 if drain else 5), drain=drain)
                emit(kind="timing", due=stop_at, event="stop", session_id="session-1", reason=reason)
            return
    log_to("stops.log", "%d: %s, and no speech plays at its stop, %d" % (now_ms(), cause, stop_at))


def clip(path):
    """The self-test's clip at PATH: its words, from its "gwfk" chunk, and its length in whole ms, from
    its fmt and data chunks, as the driver reads it."""
    with open(path, "rb") as f:
        data = f.read()
    if data[:4] != b"RIFF" or data[8:12] != b"WAVE":
        raise ValueError("not a WAV file")
    pos, words, rate, frame, size = 12, None, None, None, None
    while pos + 8 <= len(data):
        cid, n = data[pos:pos + 4], int.from_bytes(data[pos + 4:pos + 8], "little")
        body = data[pos + 8:pos + 8 + n]
        if cid == b"fmt ":
            rate, frame = int.from_bytes(body[4:8], "little"), int.from_bytes(body[12:14], "little")
        elif cid == b"gwfk":
            words = body.decode().split()
        elif cid == b"data":
            size = n
        pos += 8 + n + (n & 1)
    if not words or not rate or not frame or size is None:
        raise ValueError("no gwfk, fmt or data chunk")
    return words, size * 1000 // (rate * frame)


def aplay(args):
    device, path = "", ""
    i = 0
    while i < len(args):
        if args[i] == "-D":
            device = args[i + 1]
            i += 2
        elif args[i].startswith("-"):
            i += 1
        else:
            path = args[i]
            i += 1
    try:
        words, length = clip(path)
    except (OSError, ValueError) as e:
        sys.stderr.write("aplay: cannot play %s: %s\n" % (path, e))
        return 1
    n = int(read("aplays", "0").strip() or 0) + 1
    write("aplays", "%d\n" % n)
    log_to("aplay.log", "%s %s" % (device, path))
    write("aplay-pid.%d" % n, "%d\n" % os.getpid())
    # slow-aplay-WORD starts the clip whose first word is WORD 2 s after aplay began, held-aplay-WORD
    # 5 s after, aplay-late-WORD 700 ms after, and slow-exit-WORD returns 1.8 s after it ended, as
    # aplay's start and exit on a loaded machine: the driver knows only that the clip began after it
    # started aplay and ended before aplay returned.
    if "slow-aplay-" + words[0] in SCENARIO:
        nap(2.0)
    if "held-aplay-" + words[0] in SCENARIO:
        nap(5.0)
    if "aplay-late-" + words[0] in SCENARIO:
        nap(0.7)
    start = now_ms()
    write("aplay-start.%d" % n, "%d\n" % start)
    # The voice's reaction is worked out while the clip plays (for its WAV length, 300 ms), so that
    # aplay ends at the end the reaction counts from whenever that work fits in the clip: the driver
    # times its clip's end when aplay exits, and the fake's own work would otherwise sit between the
    # two.
    end = start + length
    if words[0] in ("phrase", "speech"):
        # The paused listener's clips: "Wispr, start recording" resumes a listening unit; speech
        # that is not the phrase does nothing.
        if words[0] == "phrase" and level() == "listening":
            set_level("recording")
        # agent-join's and seal-retry's --speech: one reading of the meeting, which the unit hears only
        # while its microphone is the loopback (mic, from the .env its start read). join-speech.log:
        # each clip it heard, beside each resume and pause, on its clock.
        if (words[0] == "speech" and ("agent-join" in SCENARIO or "seal-retry" in SCENARIO)
                and read("mic").strip() == "loopback"):
            log_to("join-speech.log", "%d speech" % start)
            join_reading()
    else:
        react(words[0], start, end)
    nap(max(0, end - now_ms()) / 1000)
    if "slow-exit-" + words[0] in SCENARIO:
        nap(1.8)
    write("aplay-end.%d" % n, "%d\n" % now_ms())
    return 0


# ---- the test agent of the ask-agent and agent-send-state steps ----


def send_state_probe():
    """The test Envoy session of the agent-send-state step. It registers, and once the driver's
    message reaches the hub (the fake curl writes envoy-send) the voice tells it that nobody heard
    the message, as the voice tells the sender of a message that arrives with no recording meeting
    (internal/voice, held.go). It waits for a file, so it waits in real time."""
    if "send-no-register" in SCENARIO:
        sys.stderr.write("agent-probe: envoy: the hub refused the session\n")
        return 1
    session = "" if "send-no-session-id" in SCENARIO else "probe-session"
    print(json.dumps({"step": "registered", "session": session}), flush=True)
    deadline = time.time() + 40
    while time.time() < deadline:
        if read("envoy-send").strip():
            if "send-no-notice" in SCENARIO:
                return 0
            text = ("A meeting is recording; your message is held."
                    if "send-wrong-notice" in SCENARIO
                    else "No meeting is recording on the office recorder, so nobody heard this message")
            sender = "other-session-1" if "send-other-sender" in SCENARIO else db_row("voice_envoy_session_id")
            print(json.dumps({"step": "received", "from": sender, "event": "evt-notice-1", "text": text}), flush=True)
            return 0
        time.sleep(0.02)
    return 1


# ---- the agent-join step's test Envoy sessions, and the unit's pointer rounds ----

# The unit's pointer interval here: a joined agent gets at most one pointer in it, as it gets one in
# the unit's own 60 s, and the step's window is 90 s of the same clock.
POINTER_INTERVAL_MS = 20000
# The address a pointer names, the unit's public one. The step reads the same path on the unit.
POINTER_URL = "http://ghost-wispr.example"


# join-leave-slow: how long after a LEAVE arrives the unit records it, on the case's clock. More than
# half the step's 60 s interval, the bound past which the step cannot show that the leave landed
# before the unit's next round, and within the 60 s event timeout the case runs the step with.
SLOW_LEAVE_MS = 40000

# join-late-inside and join-late-over: the unit's round sends the step's first test Envoy session,
# A, its first pointer of the meeting JOIN_LATE_MS after the unit stored the meeting's first line,
# on the case's clock, which is where R3's 90 s and the step's measure of it begin: 85 s, inside
# the 90 s, or 110 s, past it. The time is the stored line's own (first_line_times) plus
# JOIN_LATE_MS, on both of A's clocks, and A stamps the pointer with it whenever this process comes
# to write it, so that the case measures the pointer its name says, not the pace of a loaded
# machine: a loaded run once printed one meant for 110 s at 160682 ms. The step reads it while it
# waits, up to 90 s after its own first read of that line, which is no earlier than the store.
JOIN_LATE_AGENT = "probe-session-1"
JOIN_LATE_MS = {"join-late-inside": 85000, "join-late-over": 110000}
# slow-first-read: how long after the unit stored the meeting's first line the step's reads of all
# its lines first give one, as on a loaded machine whose step comes late to its first read. With
# join-late-over, a step that measured from that read, and not from the store, would see A's
# pointer 110 - 30 = 80 s into its window and pass a pointer that came 110 s late.
SLOW_FIRST_READ_MS = 30000


def join_late_ms():
    """How long join-late-* holds A's first pointer back after the meeting's first line, or 0."""
    return next((ms for name, ms in JOIN_LATE_MS.items() if name in SCENARIO), 0)


def first_line_times(session_id):
    """When the unit stored SESSION_ID's first line, on now_ms's clock and on the wall clock as the
    line keeps it (line_wall_ms, the time the step reads), or None before it has one."""
    for session in json.loads(read("sessions.json") or "[]"):
        if session["id"] == session_id and session["segments"]:
            line = session["segments"][0]
            return line.get("stored_ms", 0), line_wall_ms(line)
    return None


def settle_leaves(rows, t):
    """join-leave-slow: a LEAVE the unit records only SLOW_LEAVE_MS after it arrived, as a unit
    whose Envoy session took that long to bring it would. Until then the join is open, its rounds
    go on naming lines to the agent, and the page shows no leave."""
    for row in rows:
        due = row.get("left_due")
        if due and not row["left_at"] and t >= due:
            row["left_at"] = iso(due)
            row["leave_reason"] = "leave message"


def joined_state(fn):
    """Run FN on the unit's joined agents (joined.json) under a lock, and keep what it leaves: the
    step's two test Envoy sessions run their pointer rounds beside each other. A run that changes no
    row writes nothing, so that a write of the table is always news to the other agent's rounds
    (round_inputs)."""
    with open(spath("joined.lock"), "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        text = read("joined.json") or "[]"
        rows = json.loads(text)
        settle_leaves(rows, now_ms())
        result = fn(rows)
        kept = json.dumps(rows)
        if kept != text:
            write("joined.json", kept)
        return result


def active_meeting():
    """The recorder session the person is recording, if it is no test session: the one an agent that
    joins now listens to."""
    active = read("active-session").strip()
    for session in json.loads(read("sessions.json") or "[]"):
        if session["id"] == active and not session.get("test"):
            return active
    return ""


def line_wall_ms(line):
    """When the unit stored LINE, on the wall clock: the one reading of the offset between the
    clocks that was taken when the line was written and kept with it. Reading the offset again at
    each read let it move by a millisecond between a pointer's range and a read of that range, and
    the read then gave one line fewer than the pointer named."""
    if "wall_ms" in line:
        return line["wall_ms"]
    return wall_ms(line.get("stored_ms", 0))


def session_lines(session_id):
    """The lines SESSION_ID holds, each as its stored time on the wall clock, in milliseconds, with
    its text: the times a pointer names and a range is read by."""
    for session in json.loads(read("sessions.json") or "[]"):
        if session["id"] == session_id:
            return [(line_wall_ms(line), line["text"]) for line in session["segments"]]
    return []


def session_ends_at(session_id):
    """When SESSION_ID ended, on now_ms's clock, or None while it records."""
    for session in json.loads(read("sessions.json") or "[]"):
        if session["id"] == session_id:
            return session["ends_at"]
    return None


def join_reading():
    """One reading of agent-join's --speech, which the step plays into the loopback: the transcript
    takes it as one more line of the meeting. join-silent: it hears nothing from the second reading
    on, so a window of the step holds no line and the step can judge no pointer in it."""
    reading = len(read("readings.log").splitlines()) + 1
    log_to("readings.log", str(now_ms()))
    if "join-silent" not in SCENARIO or reading <= 1:
        hear(("reading %d of the acceptance test text in the room" % reading).split())


def join_message(agent, text):
    """A message the test Envoy session AGENT sends the voice. JOIN adds it to the joined table with
    the meeting it listens to, and LEAVE ends its join and keeps its times; neither plays a sound.
    join-held-result: the voice takes a JOIN for an ordinary message and holds it, which plays the
    answer sound, as a release before this change does. join-leave-slow: the unit records the LEAVE
    only SLOW_LEAVE_MS after it arrived (settle_leaves). seal-retry: a JOIN also adds its row to the
    roster in the unit's database (seal_join), whose end the meeting's end makes."""
    t = now_ms()

    def apply(rows):
        if text == "JOIN":
            rows.append({"agent": agent, "title": "Ghost Wispr test agent", "session_id": active_meeting(),
                         "joined_at": iso(t), "left_at": "", "leave_reason": "", "since": 0,
                         "last_ms": t - POINTER_INTERVAL_MS, "ended_sent": False, "follow_next": False})
        elif text == "LEAVE":
            for row in rows:
                if row["agent"] == agent and not row["left_at"] and not row.get("left_due"):
                    if "join-leave-slow" in SCENARIO:
                        row["left_due"] = t + SLOW_LEAVE_MS
                        continue
                    row["left_at"] = iso(t)
                    row["leave_reason"] = "leave message"

    joined_state(apply)
    if text == "JOIN" and "seal-retry" in SCENARIO:
        seal_join(agent, t)
    if text == "JOIN" and "join-held-result" in SCENARIO:
        emit(kind="ws", due=t + 200, event={"type": "voice_answer_ready", "session_id": active_meeting()})


def pointer_body(session_id, since, to, count, ended, agent, words=""):
    """A pointer as the unit writes it (internal/voice/joined_agents.go, pointerText and address):
    its prose, then its six labelled fields, and in a last pointer one sentence after them, which
    names refinement_status; no word of the meeting. WORDS, which join-words gives it, is a line of
    the meeting in its prose, which the step must find. join-sorted-address: the address names the
    same range and reader with its parameters sorted by name, as url.Values.Encode writes them, which
    the step must read as the range it is. join-wrong-reader: the address names another agent as the
    reader. join-pointer-tail: a line follows the fields of every pointer, where only a last
    pointer's one sentence may."""
    from urllib.parse import quote

    named = "1 new line" if count == 1 else "%d new lines" % count
    if ended:
        prose = ("Ghost Wispr: the meeting %s has ended, and your join with it. It stored %s since your last "
                 "pointer. Read them; to hear a later meeting, join again." % (session_id, named))
    else:
        prose = "Ghost Wispr: the meeting %s stored %s. Read them, then keep to_ms as your cursor." % (session_id, named)
    if words:
        prose += " " + words
    reader = quote("other-agent" if "join-wrong-reader" in SCENARIO else agent, safe="")
    query = "since=%d&until=%d&reader=%s" % (since, to, reader)
    if "join-sorted-address" in SCENARIO:
        query = "reader=%s&since=%d&until=%d" % (reader, since, to)
    body = [prose, "session: %s" % session_id, "since: %d" % since, "to_ms: %d" % to,
            "lines: %d" % count, "ended: %s" % ("true" if ended else "false"),
            "read: %s/api/sessions/%s/segments?%s" % (POINTER_URL, session_id, query)]
    if ended:
        body.append("The meeting's refinement replaces these lines and their times once. "
                    "GET /api/sessions/%s reports refinement_status." % session_id)
    if "join-pointer-tail" in SCENARIO:
        body.append("Ask the voice for more.")
    return "\n".join(body)


def press_reads(session_id, query):
    """join-round-at-press: the two reads of the step that open the window before its pause. After
    A left, the step reads the range of A's last pointer (a read with A as its reader,
    press-a-read), and then waits to the end of A's window, reads what B got in it, and counts all
    the meeting's lines (press-count), which opens the window in which it waits for one pointer of B
    and then pauses. pointer_round sends B nothing between them, one pointer after the count, and
    then none until the meeting ends, so the round that names the line stored just before the pause
    is the one that fires at the pause, whenever the step comes to it."""
    if not read("press-a-read"):
        reader = query.get("reader")
        if reader and any(r["agent"] == reader and r["session_id"] == session_id and r["leave_reason"] == "leave message"
                          for r in json.loads(read("joined.json") or "[]")):
            write("press-a-read", session_id + "\n")
    elif not query and not read("press-count") and read("press-a-read").strip() == session_id:
        write("press-count", "%d\n" % now_ms())


def pointer_round(agent):
    """The pointers the unit's round would send the joined agent AGENT now: one in each interval
    while its meeting stores lines, and one last pointer at the meeting's end, which ends the join
    with the reason "meeting ended". join-no-pointer: the unit sends each agent its first pointer
    and no other. join-leave-stops-all: once an agent has left with a LEAVE message, the unit sends
    no agent a pointer. join-wrong-count: a pointer says one line more than its range gives.
    join-pointer-after-end: the unit goes on naming the next meeting's lines to an agent whose join
    the end of the meeting before it ended. Each row is read here in the moment before its send, as
    the unit reads it (internal/voice/joined_agents.go), and a row that carries a leave is dropped
    unsent. join-left-pointer: the unit goes on naming its lines to an agent that left with a LEAVE
    message. join-round-at-press: the round that names the line stored just before the pause fires
    in the gap between the step's last read and the pause (press_reads). join-late-*: the
    round holds A's first pointer of the meeting back until join_late_ms after the unit stored the
    meeting's first line. It returns the pointers, and the first time on now_ms's clock at which a
    round would send more with nothing it reads changed (FAR when none would): the end of an
    interval, a held pointer's release, the end of a meeting that ends late, a leave the unit
    records late. A round is run when that time comes or what it reads changes (join_probe), so no
    pointer waits on how often a loop turns."""
    def round(rows):
        t = now_ms()
        sent = []
        wake = [row["left_due"] for row in rows if row.get("left_due") and not row["left_at"] and row["left_due"] > t]
        if "join-leave-stops-all" in SCENARIO and any(r["left_at"] and r["leave_reason"] == "leave message" for r in rows):
            return sent, FAR
        for row in rows:
            if row["agent"] != agent or (row["ended_sent"] and not row["follow_next"]):
                continue
            if row["left_at"] and row["leave_reason"] == "leave message":
                # join-left-pointer: the unit sends to a row that carries a leave, from the moment
                # the page has shown the leave (leave-shown.log, written where the page answers),
                # which is the state the step judges A against, and then at a quarter of its
                # interval. Not in each round: a round each turn of the probe would hold the
                # joined table's lock against the other agent's rounds and starve them on a loaded
                # machine, and the window the step judges would have no pointer of its own in it.
                # join-left-late: the same unit, but it sends A one pointer only, one interval after
                # the other agent's first pointer after the leave was shown, so A's pointer comes
                # later in the window than B's. join-left-last: its one pointer to A comes 60 s after
                # the page showed the leave, 30 s before the end of the step's 90 s window, so a step
                # that judges A for less than the whole window misses it.
                if not any(s in SCENARIO for s in ("join-left-pointer", "join-left-late", "join-left-last")):
                    continue
                if row["agent"] not in read("leave-shown.log").split():
                    continue
                if "join-left-late" in SCENARIO:
                    shown = int(read("leave-shown-ms-" + agent).strip() or 0)
                    others = {r["agent"] for r in rows if r["agent"] != agent}
                    after = [int(x) for o in others for x in read("pointers-" + o).split() if int(x) > shown]
                    if row.get("left_sent_ms") or not after:
                        continue
                    if t < min(after) + POINTER_INTERVAL_MS:
                        wake.append(min(after) + POINTER_INTERVAL_MS)
                        continue
                    log_to("left-late.log", agent)
                elif "join-left-last" in SCENARIO:
                    shown = int(read("leave-shown-ms-" + agent).strip() or 0)
                    if row.get("left_sent_ms") or not shown:
                        continue
                    if t < shown + 60000:
                        wake.append(shown + 60000)
                        continue
                    log_to("left-last.log", agent)
                elif t - row.get("left_sent_ms", 0) < POINTER_INTERVAL_MS // 4:
                    wake.append(row["left_sent_ms"] + POINTER_INTERVAL_MS // 4)
                    continue
                row["left_sent_ms"] = t
                row["since"] = 0
                row["last_ms"] = t - POINTER_INTERVAL_MS
            if row["ended_sent"]:
                meeting = active_meeting()
                lines = [ms for ms, _ in session_lines(meeting)] if meeting and meeting != row["session_id"] else []
                if not lines:
                    continue
                if t - row["last_ms"] < POINTER_INTERVAL_MS:
                    wake.append(row["last_ms"] + POINTER_INTERVAL_MS)
                    continue
                sent.append((pointer_body(meeting, 0, lines[-1], len(lines), False, agent), None))
                row["last_ms"] = t
                continue
            if not row["session_id"]:
                row["session_id"] = active_meeting()
                if not row["session_id"]:
                    continue
            ends_at = session_ends_at(row["session_id"])
            lines = [ms for ms, _ in session_lines(row["session_id"]) if ms > row["since"]]
            if ends_at is not None and t >= ends_at:
                # The last range has no bound of its own (internal/voice/joined_agents.go,
                # lastRange): it ends at the meeting's newest line, which a flush finishing after
                # the end instant can stamp after the pause. join-late-line-missed: the unit stops
                # it at the end instant instead, and the line stored after it is named by nothing.
                # join-clock-to-ms: it ends at a reading of the clock, past every line.
                # join-round-at-press: a round fired between the step's last read and the pause,
                # as one does while the meeting stores a line: it names the lines the meeting stored
                # after the pointer the step read before the pause, which had none after it
                # (press_reads), and the last pointer that follows it names none.
                if lines and "join-round-at-press" in SCENARIO and not row.get("pre_end_sent"):
                    sent.append((pointer_body(row["session_id"], row["since"], lines[-1], len(lines), False, agent), None))
                    row["since"] = lines[-1]
                    row["pre_end_sent"] = True
                    lines = []
                to = lines[-1] if lines else row["since"]
                if lines and "join-late-line-missed" in SCENARIO:
                    to = min(lines[-1], wall_ms(ends_at))
                if "join-clock-to-ms" in SCENARIO:
                    to = wall_ms(t) + 5000
                count = len([ms for ms in lines if ms <= to])
                sent.append((pointer_body(row["session_id"], row["since"], to, count, True, agent), None))
                row["since"] = to
                row["last_ms"] = t
                row["ended_sent"] = True
                row["follow_next"] = "join-pointer-after-end" in SCENARIO
                if not row["left_at"]:
                    row["left_at"] = iso(ends_at)
                    row["leave_reason"] = "meeting ended"
                continue
            if ends_at is not None:
                wake.append(ends_at)
            # join-round-at-press: the agent that stays gets nothing from the step's read of the
            # range of the one that left to the step's count before the pause, one pointer after
            # that count, and then none until the meeting ends (press_reads).
            press = "join-round-at-press" in SCENARIO and read("press-a-read").strip() == row["session_id"]
            if press and (row.get("press_sent") or not read("press-count")):
                continue
            if not lines:
                continue
            if t - row["last_ms"] < POINTER_INTERVAL_MS:
                wake.append(row["last_ms"] + POINTER_INTERVAL_MS)
                continue
            hold = join_late_ms()
            at = None
            if hold and agent == JOIN_LATE_AGENT and row["since"] == 0:
                first = first_line_times(row["session_id"])
                if first is None:
                    continue
                if t < first[0] + hold:
                    wake.append(first[0] + hold)
                    continue
                # The round fires at the stored line's time plus the hold and names the lines
                # stored by then; A stamps the pointer with that time on both its clocks, however
                # late this process comes to write it (the third field, for a reader of the log).
                at = (first[0] + hold, first[1] + hold)
                lines = [ms for ms in lines if ms <= at[1]]
                log_to("join-late.log", "%s %d %d" % (agent, hold, t - first[0]))
            # join-rest-quiet: once the page has shown another agent's leave, the unit sends this
            # agent its pointers of that meeting for 60 s, inside the step's 90 s window after that
            # leave, and then none until the meeting ends, while the meeting goes on storing lines,
            # which R3 names in a pointer each interval. The step reads the pointers of that window,
            # so the one it waits for before the pause must come after it, and none does. A later
            # meeting's join gets its pointers as before.
            if "join-rest-quiet" in SCENARIO:
                shown = [int(read("leave-shown-ms-" + r["agent"]).strip() or 0) for r in rows
                         if r["agent"] != agent and r["session_id"] == row["session_id"]
                         and r["agent"] in read("leave-shown.log").split()]
                if shown and t >= min(shown) + 60000:
                    if not row.get("rest_quiet_logged"):
                        log_to("rest-quiet.log", agent)
                        row["rest_quiet_logged"] = True
                    continue
            if "join-no-pointer" in SCENARIO and read("pointers-" + agent):
                continue
            words = 'Room quote: "%s"' % session_lines(row["session_id"])[-1][1] if "join-words" in SCENARIO else ""
            count = len(lines) + (1 if "join-wrong-count" in SCENARIO else 0)
            sent.append((pointer_body(row["session_id"], row["since"], lines[-1], count, False, agent, words), at))
            row["since"] = lines[-1]
            row["last_ms"] = at[0] if at else t
            if press:
                row["press_sent"] = True
            log_to("pointers-" + agent, str(row["last_ms"]))
        return sent, min(wake, default=FAR)

    return joined_state(round)


# How often, in real seconds, a test Envoy session looks whether what the unit's rounds read has
# changed (round_inputs), and waits on its input in between, which wakes it at once. A round runs
# only when that changed or when the time the last round named has come, never on a timer of its
# own: each look costs a few stat calls, where a round on every turn parsed the stored lines and
# rewrote the joined table under its lock, twenty times a second in each of a case's two agents. The
# agent-join cases run at the Pi's pace (pi_pace), so a look every 50 ms is 50 ms of the case's clock,
# against the unit's 20 s interval.
PROBE_LOOK_S = 0.05


def round_inputs():
    """What a pointer round reads, as each file's identity (inode, size, mtime): the joined table,
    the stored lines and the meeting's end (sessions.json), the active meeting, the page's reads of
    a leave, the step's reads that open the window before the press (press_reads), and each agent's
    pointers. A replace (write) gives a new inode and an append (log_to) a new size, so every write
    of another process shows here."""
    names = ["joined.json", "sessions.json", "active-session", "leave-shown.log", "press-a-read", "press-count"]
    names += [n for n in os.listdir(STATE) if n.startswith(("pointers-", "leave-shown-ms-")) and not n.endswith(".tmp")]
    seen = []
    for name in sorted(names):
        try:
            st = os.stat(spath(name))
            seen.append((name, st.st_ino, st.st_size, st.st_mtime_ns))
        except FileNotFoundError:
            seen.append((name,))
    return seen


def join_probe(args):
    """The test Envoy session of the agent-join step (ghost-wispr agent-probe --listen): it
    registers, sends each line of its standard input to the voice, and prints every message it
    receives, which are the pointers the unit's rounds send it. It ends at the end of its input, and
    logs how it ended in probe-ends.log, with the time on now_ms's clock: "input" at the end of its
    input, "signal N" when signal N ended it, "wait" when its --wait or the test ran out first.
    join-probe-dies: it prints a message it received, holding a line of the meeting as a body the
    step is there to catch would, and ends before it registers; the step then says why it ended,
    and what it says must hold no word of the meeting. It runs the unit's rounds as their events
    come (pointer_round, round_inputs), and reads its input with os.read, not a buffered readline,
    so that a line the buffer took with an earlier one never waits for the next select."""
    import select

    def claim(_rows):
        number = len(read("probes.log").splitlines()) + 1
        log_to("probes.log", "probe-session-%d" % number)
        return "probe-session-%d" % number

    def emit(step, at=None, **fields):
        """One step line as ghost-wispr agent-probe prints it (cmd/ghost-wispr/agent_probe.go,
        emit): its wall time (at) and the CLOCK_MONOTONIC reading taken with it (at_mono_ns), then
        its fields; AT, when given, is the pair of them, in ms, for a pointer the unit sent at a time
        of its own (pointer_round). join-nostamp: an agent whose clock gives no monotonic reading
        stamps what it receives with its wall time alone, as the probe does when Mono is 0."""
        mono, wall = (at[0] * 1_000_000, at[1]) if at else (mono_ns(), None)
        line = {"step": step, "at": iso_wall(wall) if at else iso(mono // 1_000_000)}
        if not (step == "received" and "join-nostamp" in SCENARIO):
            line["at_mono_ns"] = mono
        line.update(fields)
        print(json.dumps(line), flush=True)

    agent = joined_state(claim)
    if "join-probe-dies" in SCENARIO:
        print(json.dumps({"step": "received", "from": "pi-session-1", "event": "message-1",
                          "text": 'Room quote: "reading 1 of the acceptance test text in the room"'}), flush=True)
        return 1
    emit("registered", session=agent)

    def signalled(number, _frame):
        log_to("probe-ends.log", "%s signal %d %d" % (agent, number, now_ms()))
        os._exit(128 + number)
    signal.signal(signal.SIGTERM, signalled)
    voice = db_row("voice_envoy_session_id")
    wait = int(args[args.index("--wait") + 1]) if "--wait" in args else 120
    deadline = now_ms() + wait * 1000
    messages = 0
    pending = b""
    seen, due = None, 0
    while now_ms() < deadline and test_running():
        while b"\n" in pending:
            line, pending = pending.split(b"\n", 1)
            text = line.decode().strip()
            if text:
                join_message(agent, text)
                emit("told", to=voice, text=text)
        inputs = round_inputs()
        if inputs != seen or now_ms() >= due:
            # A round's own write changes what it reads, so the next turn runs one more round,
            # which changes nothing and writes nothing.
            seen = inputs
            bodies, due = pointer_round(agent)
            for body, at in bodies:
                messages += 1
                emit("received", at, **{"from": voice, "event": "pointer-%s-%d" % (agent, messages), "text": body})
            continue
        look = min(PROBE_LOOK_S, max(0, due - now_ms()) * SCALE_MILLI / 1_000_000)
        if select.select([0], [], [], look)[0]:
            chunk = os.read(0, 65536)
            if not chunk:
                if pending.strip():
                    join_message(agent, pending.decode().strip())
                    emit("told", to=voice, text=pending.decode().strip())
                log_to("probe-ends.log", "%s input %d" % (agent, now_ms()))
                return 0
            pending += chunk
    log_to("probe-ends.log", "%s wait %d" % (agent, now_ms()))
    return 0


# ---- the ask-agent step's test agent ----


def agent_probe(args):
    if "send-state" in SCENARIO:
        return send_state_probe()
    if "--listen" in args:
        # A fake that dies of an exception is the fake's fault, not the unit's: the run names it
        # (fake-error), where the step could only say that its agent is no longer running.
        try:
            return join_probe(args)
        except Exception:
            import traceback
            log_to("fake-error", "a test Envoy session (agent-probe --listen) ended on an exception: %s"
                   % " | ".join(traceback.format_exc().splitlines()))
            raise
    if "--tell-to" in args:
        t = now_ms() + 300
        if "agent-no-second-ready" not in SCENARIO:
            emit(kind="ws", due=t, event={"type": "voice_answer_ready", "session_id": "session-1"})
        if "agent-no-sound" not in SCENARIO:
            emit(kind="sound", start=t + 30, end=t + 690, tag="tell-sound")
        if "agent-hidden-speech" in SCENARIO:
            emit(kind="sound", start=t + 900, end=t + 1560, tag="premature-speech")
        if "agent-gap-hidden-speech" in SCENARIO:
            emit(kind="capture-gap", start=t + 800, end=t + 1600)
        print(json.dumps({"step": "told", "to": "pi-session-1"}), flush=True)
        return 0
    print(json.dumps({"step": "registered", "session": "probe-session"}), flush=True)
    deadline = time.time() + 40
    while time.time() < deadline:
        for item in timeline():
            if item["kind"] == "probe" and item["step"] == "received" and item["due"] <= now_ms():
                print(json.dumps(dict(step="received", **item["fields"])), flush=True)
                return 0
        time.sleep(0.02)
    return 1


# ---- recordings ----


def wav_header(data_bytes):
    """A WAV header as arecord writes one, for mono PCM16 at 24 kHz: 0x7fffffff bytes of data while it
    records, and its true size once it ends."""
    return b"RIFF" + struct.pack("<I", min(data_bytes + 36, 0xFFFFFFFF)) + b"WAVEfmt " + \
        struct.pack("<IHHIIHH", 16, 1, 1, 24000, 48000, 2, 16) + b"data" + struct.pack("<I", data_bytes)


# The fake rig hears a sound as a square wave of this amplitude, about -12 dBFS, over every threshold
# the driver uses; silence is digital zeros.
SOUND_AMPLITUDE = 8000


def rendered(begun, start, stop, items):
    """The samples START to STOP (one past) of a recording that began at BEGUN, with the sounds the
    timeline's ITEMS put in it: zeros elsewhere. A sound's place in the file is its time since the
    recording began, in ms of the rig's clock. render writes a whole file of them as arecord ends;
    with live-render the fake arecord writes each stretch as it captures it, so that a driver that
    reads the recording while it records (the follow-up step) hears what has played so far."""
    samples = array.array("h", bytes(2 * max(0, stop - start)))
    if "silent" in SCENARIO or stop <= start:
        return samples
    duration = stop / 24
    sounds = []
    # A capture gap loses what played during it: every later sound sits that much earlier.
    gaps = [(i["start"], i["end"]) for i in items if i["kind"] == "capture-gap"]

    def captured(at):
        return at - begun - sum(max(0, min(at, b) - max(a, begun)) for a, b in gaps)

    for item in items:
        if item["kind"] == "sound":
            a, b = max(captured(item["start"]) * CLOCK, 0), min(captured(item["end"]) * CLOCK, duration)
            if b > a:
                sounds.append([a, b, item.get("tag", ""), captured(item["start"]) * CLOCK, item.get("level", SOUND_AMPLITUDE)])
    for a, b, tag, origin, level in sounds:
        first, last = round(a * 24), min(round(b * 24), stop)
        low = max(first, start)
        if last <= low:
            continue
        if "real-wake-pcm" in SCENARIO and tag.startswith("chime-"):
            with open(os.path.join(os.path.dirname(__file__), "wake.pcm"), "rb") as f:
                pcm = array.array("h", f.read())
            if sys.byteorder == "big":
                pcm.byteswap()
            for i in range(low, last):
                index = i - round(origin * 24)
                if 0 <= index < len(pcm):
                    samples[i - start] = pcm[index]
            continue
        if tag in ("answer-sound", "tell-sound", "answer-calibration"):
            notes = ((0, 783.99, .48), (.08, 1046.50, .48), (.16, 1318.51, .406),
                     (.33, 783.99, .48), (.41, 1046.50, .48), (.49, 1318.51, .406))
            for i in range(low, last):
                t = (i - round(origin * 24)) / 24000
                value = 0.0
                for at, hz, amp in notes:
                    dt = t - at
                    if dt >= 0:
                        phase = 2 * math.pi * hz * dt
                        value += amp * min(1, dt / .005) * math.exp(-dt / .09) * (.85 * math.sin(phase) + .15 * math.sin(2 * phase))
                samples[i - start] = int(max(-1, min(1, value)) * 20000)
        elif tag == "premature-speech":
            with wave.open(os.path.join(os.path.dirname(__file__), "agent-speech.wav"), "rb") as speech:
                pcm = array.array("h", speech.readframes(speech.getnframes()))
            if sys.byteorder == "big":
                pcm.byteswap()
            onset = next((i for i, value in enumerate(pcm) if abs(value) > 2000), 0)
            for i in range(low, last):
                index = onset + (i - round(origin * 24)) * 2 // 3
                if 0 <= index < len(pcm):
                    samples[i - start] = max(-32768, min(32767, samples[i - start] + pcm[index] * 3))
        else:
            # The square wave, of the sound's level (SOUND_AMPLITUDE unless it gives one), starts at
            # the sound's first sample, wherever the stretch starts.
            pair = [level, -level] if (low - first) % 2 == 0 else [-level, level]
            tone = array.array("h", pair) * ((last - low + 1) // 2)
            samples[low - start:last - start] = tone[:last - low]
    return samples


def render(path):
    """Write into the recording at PATH, in place, the sounds the timeline put in it (rendered): its
    start is the recordings log's last entry for PATH, which an overrun moves on. The size of the file
    does not change, so the anchors the driver read stand."""
    if not os.path.exists(path):
        return
    size = os.path.getsize(path)
    count = max(0, (size - 44) // 2)
    begun = None
    for line in read("recordings").splitlines():
        name, _, at = line.rpartition(" ")
        if name == path:
            begun = int(at)
    samples = rendered(begun, 0, count, timeline()) if begun is not None else array.array("h", bytes(2 * count))
    if sys.byteorder == "big":
        samples.byteswap()
    with open(path, "r+b") as f:
        f.write(wav_header(2 * count))
        f.write(samples.tobytes())


def gaps_begun(t):
    """The timeline's capture gaps that began before T. It is a function of its own for arecord's
    finally. Where a loop's body ends in an `if`, or a comprehension has a condition, CPython 3.13.5
    and 3.14.4 compile the jump back of an item the condition refuses outside the exception table of
    the try around it; 3.13.5 does so in each `while` that has a test, too. Python can run the SIGTERM
    handler at that jump, and an exit raised there skipped the finally, so render never ran and the
    recording held only zeros. A call is in the table, wherever the function it calls is stopped."""
    return [i for i in timeline() if i["kind"] == "capture-gap" and i["start"] < t]


def samplers_started_by(parent, path):
    """The samplers of the recording at PATH that PARENT started. A function of its own as gaps_begun
    is: its comprehension has a condition."""
    return [pid for pid in samplers_of(path) if parent_of(pid) == parent]


def arecord(args):
    if args[:1] == ["-l"]:
        print("card 2: Loopback [Loopback], device 0: Loopback PCM [Loopback PCM]" if "no-loopback" not in SCENARIO else "")
        print("card 3: J75 [Jabra Speak2 75], device 0: USB Audio [USB Audio]")
        if "no-rig" not in SCENARIO:
            print("card 4: Rigmic [USB Rig Mic], device 0: USB Audio [USB Audio]")
        return 0
    log_to("arecord.log", " ".join(args))
    path = args[-1]
    if "-d" in args:
        # The room, for so many seconds: a hum that peaks at -62 dBFS, or -5 dBFS with loud-room.
        seconds = int(args[args.index("-d") + 1])
        level = round(32768 * 10 ** ((-5.0 if "loud-room" in SCENARIO else -62.0) / 20))
        with open(path, "wb") as f:
            f.write(wav_header(seconds * 48000))
            f.write((array.array("h", [level, -level]) * (seconds * 12000)).tobytes())
        return 0
    # The capture substream arecord holds, in the case's /proc/asound: its status names arecord as
    # owner_pid, with the trigger_time the kernel sets at every start, stop (an overrun's included),
    # suspend and resume, and its hw_params give the 40 ms buffer and 10 ms period arecord asks for,
    # at the card's 48 kHz. With no-capture-params no substream names it.
    substream = None
    if "no-capture-params" not in SCENARIO and os.environ.get("GHOST_WISPR_ASOUND_ROOT"):
        device = args[args.index("-D") + 1]
        card = {"Loopback": 2, "J75": 3, "Rigmic": 4}.get(re.search(r"CARD=([^,]+)", device).group(1), 9)
        dev = re.search(r"DEV=(\d+)", device)
        sub = re.search(r"SUBDEV=(\d+)", device)
        substream = os.path.join(os.environ["GHOST_WISPR_ASOUND_ROOT"], "card%d" % card, "pcm%sc" % (dev.group(1) if dev else "0"), "sub%s" % (sub.group(1) if sub else "0"))
        os.makedirs(substream, exist_ok=True)
        with open(os.path.join(substream, "hw_params"), "w") as f:
            f.write("access: RW_INTERLEAVED\nformat: S16_LE\nsubformat: STD\nchannels: 1\nrate: 48000 (48000/1)\nperiod_size: 480\nbuffer_size: %d\n" % CAPTURE_BUFFER_FRAMES)
    trigger = ["%d.%09d" % divmod(time.time_ns(), 1_000_000_000)]

    def set_state(state, restarted=False):
        """The capture substream's state, as the kernel's status shows it while arecord holds it;
        restarted gives it a new trigger_time, as a prepare and start after an overrun do."""
        if restarted:
            trigger[0] = "%d.%09d" % divmod(time.time_ns(), 1_000_000_000)
        if substream:
            # capture-no-trigger: a status without trigger_time (Sol's review of #149 at 9b3d27cb).
            trigger_line = "" if "capture-no-trigger" in SCENARIO else "trigger_time: %s\n" % trigger[0]
            with open(os.path.join(substream, "status"), "w") as g:
                g.write("state: %s\nowner_pid   : %d\n%s" % (state, os.getpid(), trigger_line))

    set_state("RUNNING")

    def close_substream():
        if substream:
            with open(os.path.join(substream, "status"), "w") as f:
                f.write("closed\n")

    def german():
        """Whether arecord's messages come in German, as gettext picks them: LC_ALL, else
        LC_MESSAGES, else LANG names the locale, and the C or POSIX locale, or none, gives English
        and ignores LANGUAGE (alsa-utils de.po translates "overrun" as "Überlauf")."""
        locale = os.environ.get("LC_ALL") or os.environ.get("LC_MESSAGES") or os.environ.get("LANG") or ""
        if locale.split(".")[0] in ("", "C", "POSIX"):
            return False
        return (os.environ.get("LANGUAGE") or locale).startswith("de")

    def overrun(ms):
        """arecord's own line for an overrun (alsa-utils aplay.c, xrun), which -q does not quiet,
        in the language of its locale; the fake also logs it (overruns), so the self-test knows an
        overrun truly came. It writes past sys.stderr, whose buffer refuses a second write inside the
        first: a SIGTERM can come during this write, and its handler (stopped) can report an overrun."""
        line = "Überlauf!!! (mindestens %.3f ms lang)\n" if german() else "overrun!!! (at least %.3f ms long)\n"
        os.write(2, (line % ms).encode())
        log_to("overruns", "%d %.3f" % (now_ms(), ms))

    # last is the clock read of the loop's last pass (begun before the first), up to which every
    # sample not lost is written; lag_until is when arecord-lag's lag ends. Both are None until the
    # capture begins. worst is the longest a written sample has waited unwritten so far.
    last = lag_until = None
    worst = 0

    def overran(now):
        """Report an overrun when the oldest sample not yet in the file, captured at last (BEHIND_MS
        before it with arecord-behind, which keeps the file that far back), has waited past the
        buffer by NOW, as a real capture overruns once a captured sample waits unwritten longer
        than its two periods, its buffer and the interrupt's 1 ms. NOW is read after the write
        that holds the sample lands, so that a stall between a clock read and its write counts too.
        arecord-lag reported its own overrun as its lag began, and its lag counts no more."""
        nonlocal worst
        held = now - last + BEHIND_MS
        worst = max(worst, held)
        if held > FAKE_RESIDENCY_MS and not (lag_until is not None and now < lag_until):
            overrun(held)

    # arecord-terminal-stall (Sol's review of #149 at b7edd969, which found a false PASS so): arecord
    # stalls in a write of audio it already read, its capture overruns, and the sampler is held up for
    # as long. Stopped, arecord ends the held write and closes the substream with no read that would
    # report the overrun. The held write carries the end of the speech a stop drained, so that a floor
    # taken from the sampler's last size read would date that end seconds late. The status becomes a
    # FIFO for the close: the sampler, let go, reads the file's old length, then waits on the status
    # while the held write lands and the substream closes.
    stalled = {"sampler": None, "until": None}

    def rewrite_header():
        """arecord-final-rewrite: as arecord ends, it seeks back to write the data chunk's size into
        the header (alsa-utils aplay.c, end_wave), before it closes its capture (snd_pcm_close): its
        offset in the file is then 44, though the file holds the whole recording."""
        data = os.path.getsize(path) - 44
        f.seek(40)
        f.write(max(data, 0).to_bytes(4, "little"))

    final = {"held": False}

    def final_hold():
        """arecord-final-rewrite: the header's rewrite, then 800 ms (2 s with arecord-final-hold-2s,
        so that the sampler reads in the hold however loaded the machine) with the file still open,
        so that a sampler that reads arecord's offset reads 44 bytes for as long as it lasts."""
        rewrite_header()
        time.sleep(2.0 if "arecord-final-hold-2s" in SCENARIO else 0.8)
        final["held"] = True

    def stopped(*_):
        # The time arecord was told to stop, by the fake's clock: no sample it captured after it is
        # in the file (arecord-stopped-at, which a case reads).
        log_to("arecord-stopped-at", "%d %s" % (now_ms(), path))
        # Stopped while a sample waits unwritten past the buffer, as a loaded machine can leave the
        # fake: the capture overran, though arecord reads no more to say so, and an anchor the
        # sampler read in that wait must keep no floor. The fake reports it here (overran). The
        # terminal stall shows its XRUN on the substream instead, as its case needs.
        if last is not None and stalled["sampler"] is None:
            overran(now_ms())
        if stalled["sampler"] is not None and substream:
            status_path = os.path.join(substream, "status")
            os.unlink(status_path)
            os.mkfifo(status_path)
            os.kill(stalled["sampler"], signal.SIGCONT)
            with open(status_path, "w") as status:
                held = max(2 * int((stalled["until"] - skip - begun) * CLOCK * 24) - written, 0)
                put(bytes(held))
                # With arecord-final-rewrite, the header is rewritten before the close, as aplay.c
                # does: a sampler that reads arecord's offset when it finds the close then reads 44
                # bytes, and misses the held write.
                if "arecord-final-rewrite" in SCENARIO and f is not None:
                    rewrite_header()
                status.write("closed\n")
                status.flush()
            with open(status_path + ".closed", "w") as status:
                status.write("closed\n")
            os.replace(status_path + ".closed", status_path)
            log_to("terminal-stall", "the held write of %d bytes, to %d, landed after the sampler's size read; the substream then closed" % (held, stalled["until"]))
        # With arecord-final-rewrite, the hold comes before the capture's close, as aplay.c's
        # end_wave comes before snd_pcm_close: the substream shows the capture running while the file
        # already holds all it ever will. After a terminal stall the close came first.
        if "arecord-final-rewrite" in SCENARIO and f is not None and stalled["sampler"] is None:
            final_hold()
        write("recording-stopped", "1")
        close_substream()
        sys.exit(0)
    signal.signal(signal.SIGTERM, stopped)
    signal.signal(signal.SIGINT, stopped)
    # arecord-start-3s opens its device 3 s after the process began, before it creates the file, as
    # an arecord slow to open its device does (aplay.c opens the device, then the file).
    if "arecord-start-3s" in SCENARIO:
        nap(max(0, process_start_ms() + 3000 - now_ms()) / 1000)
    # arecord-reopen opens the file for each write and closes it again, so that /proc seldom shows
    # the driver an open fd and it reads the size with a stat of the file.
    reopen = "arecord-reopen" in SCENARIO
    # arecord-lock-start waits for the driver's pid file before it creates its file, so that the
    # driver's own write in the folder is done before the lock, and its capture starts at once after
    # its header, as arecord's does: a wait between the header and the first read would make the
    # recording's start early by as long, and with the 250 ms buffer the anchors could not make up
    # for it (Sol's review of #162 at 41b33cd7: under load the case read "did not hear the speech up
    # to the stop"). pid_seen is its own record that the pid file was there before its first sample,
    # which a stat under the lock cannot show.
    pid_seen = False
    if "arecord-lock-start" in SCENARIO and not reopen:
        wait_until = time.monotonic() + 5
        while not os.path.exists(path + ".pid") and time.monotonic() < wait_until:
            time.sleep(0.005)
        pid_seen = os.path.exists(path + ".pid")
    # Unbuffered: a SIGTERM can come during a write to it, and its handler (stopped) writes to it too,
    # which a buffered file refuses inside the first write.
    f = None if reopen else open(path, "wb", buffering=0)

    def put(data, mode="ab"):
        if reopen:
            with open(path, mode) as g:
                g.write(data)
        else:
            f.write(data)
    # sampler-late-N: the sampler's last read before arecord's header comes N ms or more before it,
    # as a machine that holds the sampler back makes it. The fake stops the driver's sampler of this
    # recording, waits until it shows as stopped and N ms more, writes its header, and lets the
    # sampler go once its capture began: the recording's start, that last read, is then N ms early
    # or more, and so is every early bound taken from the start alone.
    late_ms = next((int(s[len("sampler-late-"):]) for s in SCENARIO if s.startswith("sampler-late-")), 0)
    late_samplers = samplers_of(path) if late_ms else []
    for pid in late_samplers:
        os.kill(pid, signal.SIGSTOP)
    while any(process_state(pid)[:7] in ("state R", "state S", "state D") for pid in late_samplers):
        time.sleep(0.001)
    nap(late_ms / 1000)
    put(wav_header(0x7FFFFFFF), "wb")
    # The file's first sample is captured once its whole header is written, as arecord's first
    # read starts its capture only then, and stamped in whole milliseconds rounded up, so never
    # before the header. arecord-slow-start reads 1.5 s after the header, as an arecord its
    # machine holds back between its header and its first read does: the driver's start, read
    # before the header, is then 1.5 s early, and so is every early bound. arecord-freeze-8s does the
    # same for 8 s, and stops the driver and its sampler (the process that names this arecord and its
    # file) for as long, as a machine that holds them all back does: a sampler that polls on would
    # give up after 5 s. arecord-hold-200 holds the first sample, and what follows it, 200 ms before
    # writing any, longer than a real arecord can without an overrun (overran reports it as the
    # first write lands), so that a start taken from the first sample's landing fails at any load:
    # the driver's start still comes no later than the sample. arecord-locked takes the search
    # right off the file's directory for that hold, so that every read of its size fails there: a
    # failed read taken for no file yet moves the start into the hold. arecord-lock-start takes it
    # off for 200 ms from the capture's start with no hold, while the fake writes on through the fd
    # it holds open, as arecord does: every read of the size fails there, yet no sample waits, so no
    # overrun, and the recording stays continuous (Sol's review of #156 at d49d0fe7: cancel-locked's
    # hold always overruns, so no case held the locked reads to the chime path). unlock is the locked
    # folder, its mode and when it opens again, set before the lock and until it is undone, so that
    # the finally below opens the folder wherever a stop comes.
    frozen = []
    unlock = None
    try:
        if "arecord-slow-start" in SCENARIO:
            nap(1.5)
        if "arecord-freeze-8s" in SCENARIO:
            frozen = [driver_parent("arecord-freeze-8s")] + samplers_of(path)
            for pid in frozen:
                os.kill(pid, signal.SIGSTOP)
            log_to("arecord-froze", " ".join(map(str, frozen)))
            nap(8)
        begun = -(-mono_ns() // 1_000_000)
        for pid in late_samplers:
            os.kill(pid, signal.SIGCONT)
        log_to("recordings", "%s %d" % (path, begun))
        if "arecord-lock-start" in SCENARIO and f is not None:
            folder = os.path.dirname(os.path.abspath(path))
            unlock = (folder, os.stat(folder).st_mode & 0o7777, begun + 200)
            os.chmod(folder, unlock[1] & ~0o111)
            log_to("arecord-locked", folder)
        if "arecord-hold-200" in SCENARIO:
            # Where arecord-lock-start holds the folder locked, that lock and its undoing stand.
            locks = "arecord-locked" in SCENARIO and unlock is None
            if locks:
                folder = os.path.dirname(os.path.abspath(path))
                unlock = (folder, os.stat(folder).st_mode & 0o7777, begun + 200)
                os.chmod(folder, unlock[1] & ~0o111)
                log_to("arecord-locked", folder)
            nap(0.2)
            if locks:
                os.chmod(unlock[0], unlock[1])
                unlock = None
        written = 0
        # From the first clip played after the recording began: arecord-lag makes the file run 1 s
        # behind for 2 s, as an arecord the machine holds back writes late, so that the anchor after
        # the chime is late, and then catch up, well before the step stops the recording;
        # arecord-overrun loses 250 ms of audio for good, as an arecord overrun does, so that every
        # later sound sits 250 ms earlier in the file (and the recordings log says so for render);
        # arecord-dies ends the recording 1 s later. From the start, arecord-behind keeps the file
        # 50 ms behind for the whole recording (BEHIND_MS), as a loaded machine does, so that every
        # anchor is read 50 ms late and no later anchor makes up for it; 50 ms and the loop's 5 ms
        # stay within the 61 ms a sample may wait unwritten with the Pi's buffer (FAKE_RESIDENCY_MS).
        # arecord-behind-100 keeps it 100 ms behind, within the 271 ms of capture-buffer-250.
        # A real arecord overruns when a captured sample waits unwritten longer than its two periods,
        # its buffer and the interrupt's 1 ms: the fake says so too (overran) when a sample waits
        # that long before the write that holds it lands, from the capture's start for the first
        # write, as a loaded machine can hold the fake back anywhere: before a clock read, between
        # it and its write, or before the first write.
        aplays, lag_until, skip, last = read("aplays", "0"), None, 0, begun
        # capture-gap: the samples of a capture gap are never written (lost), and arecord reports
        # the overrun that lost them, once.
        lost, gap_reported = 0, False
        # From the first clip played after the recording began: capture-silent-xrun shows the
        # capture substream in XRUN for 600 ms, longer than the sampler's 0.5 s between reads, and
        # prints nothing, as an arecord stopped in a stalled write never reads again to report it;
        # capture-silent-restart shows it in XRUN for 30 ms only, which the sampler's reads miss,
        # then RUNNING again from a new trigger_time, as a prepare and start do; arecord-suspend
        # prints the suspend recovery arecord prints unless -q (alsa-utils aplay.c, suspend()).
        clipped, shown, said_unwatched = None, "RUNNING", False
        write_stalls = 2 if "arecord-write-stall" in SCENARIO else 0
        start_at_sampler, started_at = "arecord-start-at-sampler" in SCENARIO, None
        # live-render writes each stretch with the sounds that played in it (rendered), from the
        # timeline read again whenever it has grown, so that a driver that reads the recording while
        # it records hears them; every other case writes zeros, and render fills the file at its end.
        live, items, items_size = "live-render" in SCENARIO, [], -1
        while True:
            nap(0.005)
            t = now_ms()
            # arecord-start-at-sampler: once the driver's sampler prints its start ("started US",
            # the time of its last read before the header), the capture is dated from it, the
            # earliest start the driver's evidence allows: every sample written so far moves that
            # much earlier, the file catches up with silence, and render places each sound from that
            # start (the recordings log's last entry). Each sample written so far then waited that
            # much longer unwritten, so a wait past the buffer is reported now, as the capture would
            # have overrun: no floor the sampler read can claim more than the fake gave.
            if start_at_sampler and started_at is None:
                try:
                    with open(path + ".sampler") as g:
                        said = re.search(r"^started ([0-9]+)$", g.read(), re.M)
                except OSError:
                    said = None
                if said:
                    started_at = -(-int(said.group(1)) // 1000)
                    shift = begun - started_at
                    begun, last = started_at, last - shift
                    log_to("recordings", "%s %d" % (path, begun))
                    log_to("start-synced", "%d %d" % (begun, shift))
                    if worst + shift > FAKE_RESIDENCY_MS:
                        overrun(worst + shift)
            if unlock is not None and t >= unlock[2]:
                os.chmod(unlock[0], unlock[1])
                unlock = None
            # sampler-says-unwatched: 1 s into the capture, long after the sampler's "started" line,
            # the sampler's line for first samples that landed before it knew arecord's process,
            # added to its output, which the driver reads at the end; the sampler writes no more there.
            # sampler-says-unwatched-wrongly adds the same line where the pid was not late.
            if SCENARIO & {"sampler-says-unwatched", "sampler-says-unwatched-wrongly"} and not said_unwatched and t >= begun + 1000:
                with open(path + ".sampler", "a") as g:
                    g.write("discontinuous %d UNWATCHED\n" % (mono_ns() // 1000))
                said_unwatched = True
            if lag_until is None and SCENARIO & {"arecord-lag", "arecord-overrun", "arecord-dies"} and read("aplays", "0") != aplays:
                lag_until = t + 2000 if "arecord-lag" in SCENARIO else t
                # Behind by more than the buffer, or losing audio: a real arecord overruns.
                if "arecord-lag" in SCENARIO:
                    overrun(1000)
                if "arecord-overrun" in SCENARIO:
                    skip = 250
                    overrun(250)
                    log_to("recordings", "%s %d" % (path, begun + skip))
            if "arecord-dies" in SCENARIO and lag_until is not None and t > lag_until + 1000:
                return 1
            if clipped is None and SCENARIO & {"capture-silent-xrun", "capture-silent-restart", "arecord-suspend", "sampler-crash"} and read("aplays", "0") != aplays:
                clipped = t
                if "arecord-suspend" in SCENARIO and "-q" not in args:
                    os.write(2, b"Ruhezustand. Versuche fortzusetzen. Fertig.\n" if german() else b"Suspended. Trying resume. Done.\n")
                # sampler-crash: a status with a byte that is not utf-8, which the sampler's read of
                # the substream's state raises on: a sampler that fails partway, whose failure the
                # driver must name (c28 of #156 hid a traceback behind "after its last anchor").
                if "sampler-crash" in SCENARIO and substream:
                    with open(os.path.join(substream, "status"), "wb") as g:
                        g.write(b"state: RUNNING\nowner_pid   : %d\ntrigger_time: %s\n\xff\n" % (os.getpid(), trigger[0].encode()))
            if SCENARIO & {"capture-silent-xrun", "capture-silent-restart"} and clipped is not None:
                state = "XRUN" if t < clipped + (600 if "capture-silent-xrun" in SCENARIO else 30) else "RUNNING"
                if state != shown:
                    set_state(state, restarted=state == "RUNNING")
                    shown = state
            # timeline() folds a cut into its sound, so the stall reads the raw cut, which a stop
            # schedules when it plays: its sound_end is still ahead then.
            cut = next((item for item in map(json.loads, filter(None, read("timeline.jsonl").splitlines())) if item["kind"] == "cut" and item["tag"].startswith("speech-")), None) if "arecord-terminal-stall" in SCENARIO and stalled["sampler"] is None else None
            if cut is not None and t >= cut["sound_end"] - 300:
                if t >= cut["sound_end"]:
                    raise RuntimeError("arecord-terminal-stall: the loop came at %d, after the stopped speech's end at %d" % (t, cut["sound_end"]))
                # The sampler is the driver's child that names this recording; only it is held.
                parent = driver_parent("arecord-terminal-stall")
                samplers = samplers_started_by(parent, path)
                if len(samplers) != 1:
                    raise RuntimeError("arecord-terminal-stall: want the one sampler of %s, found %r" % (path, samplers))
                stalled["sampler"], stalled["until"] = samplers[0], cut["sound_end"] + 5
                os.kill(stalled["sampler"], signal.SIGSTOP)
                log_to("terminal-stall", "the write stalls at %d, before the stopped speech's end at %d; the sampler %d is held" % (t, cut["sound_end"], stalled["sampler"]))
                nap(0.05)
                set_state("XRUN")
                while True:  # no read comes that would report the overrun; SIGTERM ends it
                    time.sleep(1)
            lag = (1000 if lag_until is not None and t < lag_until else 0) + BEHIND_MS
            if SCENARIO & CAPTURE_GAPS:
                gaps_now = gaps_begun(t)
                lost = sum(min(t, i["end"]) - i["start"] for i in gaps_now)
                if gaps_now and not gap_reported:
                    overrun(gaps_now[0]["end"] - gaps_now[0]["start"])
                    gap_reported = True
            # Whole 2-byte samples at 24 kHz of the rig's clock, CLOCK times the Pi's.
            target = 2 * int((t - lag - skip - lost - begun) * CLOCK * 24)
            if target > written:
                # pid-at-first-sample: whether the driver's pid file for this recording was there as
                # the first sample landed: present, absent (no such file), or unreadable (the stat
                # failed otherwise, as under arecord-lock-start's lock, where the fake's own record
                # before the lock says present). The self-test takes the driver's UNWATCHED NOTE only
                # on a clean absent (Sol's review of #162 at 494ba440); sampler-says-unwatched plays a
                # late pid, so it logs it absent.
                if written == 0:
                    try:
                        os.stat(path + ".pid")
                        there = "present"
                    except FileNotFoundError:
                        there = "absent"
                    except OSError:
                        there = "unreadable"
                    if pid_seen:
                        there = "present"
                    if "sampler-says-unwatched" in SCENARIO:
                        there = "absent"
                    log_to("pid-at-first-sample", there)
                # arecord-write-stall: the second and third writes each land 33 ms after the clock
                # read that sets them, as an arecord the machine holds back in its write does. No
                # two clock reads are then more than about 40 ms apart, yet the oldest sample of the
                # third write, captured at the second read, waits about 70 ms unwritten: past the
                # 61 ms the Pi's buffer allows, where a real arecord overruns. The first write,
                # which also logs pid-at-first-sample, is left alone, so that no stall of its own
                # adds to the clock reads' spacing.
                if write_stalls and written:
                    write_stalls -= 1
                    nap(0.033)
                if live:
                    try:
                        size_now = os.path.getsize(spath("timeline.jsonl"))
                    except OSError:
                        size_now = 0
                    if size_now != items_size:
                        items, items_size = timeline(), size_now
                    data = rendered(begun + skip, written // 2, target // 2, items)
                    if sys.byteorder == "big":
                        data.byteswap()
                    put(data.tobytes())
                else:
                    put(bytes(target - written))
                written = target
                for pid in frozen:
                    os.kill(pid, signal.SIGCONT)
                frozen = []
            overran(now_ms())
            last = t
    finally:
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        if unlock is not None:
            os.chmod(unlock[0], unlock[1])
        # arecord-final-rewrite's hold, where the stop did not hold already (after a terminal stall,
        # whose substream is closed by now); and the file stays open until the fake has written its
        # sounds, so that a sampler that reads arecord's offset reads 44 bytes for as long as arecord
        # lives.
        if "arecord-final-rewrite" in SCENARIO and f is not None and not final["held"]:
            final_hold()
        for pid in frozen:
            os.kill(pid, signal.SIGCONT)
        close_substream()
        if f is not None and "arecord-final-rewrite" not in SCENARIO:
            f.close()
        render(path)


# ---- the journal ----


def journalctl(args):
    # The Pi keeps no user journal, and only root reads the system journal.
    if "--user" in args:
        sys.stderr.write("No journal files were found.\n")
        return 1
    if os.environ.get("GW_FAKE_ROOT") != "1":
        sys.stderr.write("No journal files were opened due to insufficient permissions.\n")
        return 1
    units = [a.partition("=")[2] for a in args if a.startswith("_SYSTEMD_USER_UNIT=")]
    if len(units) != 1 or units[0] not in (RELEASE_UNIT, BRANCH_UNIT):
        sys.stderr.write("fake journalctl: unexpected call, not for one unit of the service: %s\n" % " ".join(args))
        return 2
    if not any(args[i:i + 2] == ["-o", "cat"] for i in range(len(args))) and "--output=cat" not in args:
        sys.stderr.write("fake journalctl: only -o cat is supported\n")
        return 2
    pids = {a.partition("=")[2] for a in args if a.startswith("_PID=")}
    current_boot = "-b" in args or "--boot" in args or "--boot=0" in args or "-b0" in args
    # Each read's --since, which the test reads: a run on a unit as it runs reads it from its start.
    since_arg = args[args.index("--since") + 1] if "--since" in args[:-1] else ""
    log_to("journal-since.log", since_arg or "none")
    since = int(since_arg[1:]) * 1000 if since_arg.startswith("@") else 0
    if "journal-blind" in SCENARIO:
        return 0
    t = now_ms()
    # journal-error-after-stop: the journal cannot be read once a stop's timing line is logged.
    if "journal-error-after-stop" in SCENARIO and any(i["kind"] == "timing" and i["event"] == "stop" and i["due"] <= t for i in timeline()):
        sys.stderr.write("Failed to read journal: Input/output error\n")
        return 1
    if "late-journal-error" in SCENARIO and read("recording-stopped"):
        # The stream probe succeeds; the following underrun read loses journal access.
        if read("journal-end-read"):
            sys.stderr.write("Failed to read journal: Input/output error\n")
            return 1
        write("journal-end-read", "1")
    records = []
    for item in sorted(timeline(), key=lambda item: item.get("due", 0)):
        due = item.get("due", 0)
        if not since <= wall_ms(due) <= wall_ms(t):
            continue
        if pids and str(item.get("pid")) not in pids:
            continue
        if item.get("unit", RELEASE_UNIT) != units[0]:
            continue
        if current_boot and item.get("boot") != "current":
            continue
        if item["kind"] == "raw":
            records.append({"raw": item["text"]})
        elif item["kind"] == "timing":
            # As cmd/ghost-wispr/voice.go's voiceTiming logs it.
            fields = {"event": item["event"], "session_id": item["session_id"], "at_unix_ns": wall_ms(due) * 1_000_000, "at_mono_ns": due * 1_000_000}
            for extra in ("reason", "input", "speech", "on", "audible_mono_ns", "audible_lead_ns", "audible_err_ns",
                          "disruptions", "exchanges", "complete", "voice", "text", "held"):
                if extra in item and item[extra] != "":
                    fields[extra] = item[extra]
            records.append(journal_record(due, "INFO", "voice timing", fields))
        elif item["kind"] == "log":
            records.append(journal_record(due, item["level"], item["msg"], item["fields"]))
    if "late-clip" in SCENARIO:
        # late-clip: the read that first holds an answer's first_audio returns 7 s late. The driver
        # plays its next clip 1 s after first_audio, so it plays it 6 s late, as a driver that its
        # machine's load holds up does. Each delay is logged in late-clip.log.
        seen = read("late-clip-seen").split()
        new = [i["id"] for i in timeline() if i["kind"] == "timing" and i["event"] == "first_audio" and i["due"] <= t and i["id"] not in seen]
        if new:
            for item_id in new:
                log_to("late-clip-seen", item_id)
            log_to("late-clip.log", "%d: held a read with first_audio for 7 s" % t)
            nap(7)
    sys.stdout.flush()
    import subprocess
    helper = os.path.join(os.path.dirname(os.path.abspath(__file__)), "journal-records")
    return subprocess.run([helper], input="".join(json.dumps(record) + "\n" for record in records), text=True).returncode


def journal_record(due, level, msg, fields):
    """One record for journal-records (deploy/pi/journalrecords), its attributes in the order the
    service logs them."""
    return {"time_ns": wall_ms(due) * 1_000_000, "level": level, "msg": msg, "attrs": [list(pair) for pair in fields.items()]}


# ---- curl: the unit's API, /ws, Dispatch, the Envoy hub and its NATS port ----


def listening_ports():
    """The TCP ports the fake Pi listens on, as ss -ltn lists them: the unit's API and the local
    resolver; with loopback-busy, every port but 40999, so that only a driver that reads ss finds a
    port where nothing listens."""
    if "loopback-busy" in SCENARIO:
        return set(range(1, 65536)) - {40999}
    return {53, 8080}


def stand_in(address):
    """Whether a server other than the unit answers at ADDRESS (HOST:PORT) as Dispatch, the Envoy hub
    and its NATS port answer the Pi: with proxy-all, a proxy in front of every address; with
    loopback-busy, the server on each loopback port that listening_ports lists. Never at the unit's
    own API."""
    if address == "127.0.0.1:8080":
        return False
    if "proxy-all" in SCENARIO:
        return True
    host, _, port = address.rpartition(":")
    return "loopback-busy" in SCENARIO and host == "127.0.0.1" and port.isdigit() and int(port) in listening_ports()


def curl_proxy(url):
    """The proxy curl takes for URL from its environment: http_proxy (lower case alone) for http,
    SCHEME_proxy or its upper case for another scheme (https, telnet), else all_proxy or ALL_PROXY;
    none for a host no_proxy or NO_PROXY names (the host, a domain it ends in, or *)."""
    scheme, _, rest = url.partition("://")
    host = rest.split("/", 1)[0].rsplit("@", 1)[-1].rsplit(":", 1)[0]
    env = os.environ
    if scheme == "http":
        proxy = env.get("http_proxy") or env.get("all_proxy") or env.get("ALL_PROXY")
    elif scheme in ("https", "telnet"):
        proxy = env.get(scheme + "_proxy") or env.get(scheme.upper() + "_PROXY") or env.get("all_proxy") or env.get("ALL_PROXY")
    else:
        return None
    if not proxy:
        return None
    for entry in (env.get("no_proxy") or env.get("NO_PROXY") or "").split(","):
        entry = entry.strip().lstrip(".")
        if entry == "*" or (entry and (host == entry or host.endswith("." + entry))):
            return None
    return proxy


def curl(args):
    method, url, output, write_out, config, headers, fail, connect_to, body, data = "GET", "", None, None, None, [], False, None, None, None
    max_time = None
    i = 0
    while i < len(args):
        a = args[i]
        if a == "--version":
            print("curl 8.14.1 (fake)\nProtocols: dict file http https telnet ws wss")
            return 0
        if a in ("--request", "-X"):
            method = args[i + 1]
            i += 2
        elif a in ("--max-time", "-m"):
            max_time = float(args[i + 1])
            i += 2
        elif a in ("--output", "-o"):
            output = args[i + 1]
            i += 2
        elif a in ("--write-out", "-w"):
            write_out = args[i + 1]
            i += 2
        elif a in ("--config", "-K"):
            with open(args[i + 1]) as f:
                config = f.read()
            i += 2
        elif a in ("--header", "-H"):
            headers.append(args[i + 1])
            i += 2
        elif a == "--connect-to":
            connect_to = args[i + 1]
            i += 2
        elif a == "--data-binary":
            # The request body, from a file as @FILE names it; data is that body as JSON, when it is.
            body = args[i + 1]
            if body.startswith("@"):
                with open(body[1:]) as f:
                    body = f.read()
            try:
                data = json.loads(body)
            except ValueError:
                data = None
            i += 2
        elif a in ("--cert", "--key"):
            # The Pi's own client certificate, which signs the token exchange in.
            i += 2
        elif a in ("--data", "--data-urlencode"):
            body = args[i + 1]
            try:
                data = json.loads(body)
            except ValueError:
                data = None
            i += 2
        elif a in ("--fail", "-f"):
            fail = True
            i += 1
        elif a.startswith("-"):
            i += 1
        else:
            url = a
            i += 1
    log_to("curl.log", "%s %s" % (method, url))
    # A proxy curl takes from its environment, as curl reads it: the fake has none to reach, so a
    # request through one gets no connection, as through a proxy that refuses (Sol's review of #245
    # at cb9c9ef7).
    proxy = curl_proxy(url)
    if proxy:
        log_to("curl.log", "-- through the proxy %s" % proxy)
        sys.stderr.write("curl: (7) Failed to connect to the proxy %s\n" % proxy)
        if write_out:
            sys.stdout.write("000")
        return 7
    # clock-replace-*: a POST disarms the fake clock: the driver made its change before any clock read.
    if method == "POST" and read("clock-armed", "").strip():
        os.remove(spath("clock-armed"))
    authorization = None
    for text in headers + [line.split('"')[1] for line in (config or "").splitlines() if line.startswith("header")]:
        if text.lower().startswith("authorization:"):
            authorization = text.split(":", 1)[1].strip()

    def refuse_connection():
        sys.stderr.write("curl: (7) Failed to connect\n")
        if write_out:
            sys.stdout.write("000")
        return 7

    def answer(code, body):
        if fail and code >= 400:
            sys.stderr.write("curl: (22) The requested URL returned error: %d\n" % code)
            return 22
        text = body if isinstance(body, str) else json.dumps(body)
        if output:
            with open(output, "w") as f:
                f.write(text)
        else:
            sys.stdout.write(text)
        if write_out:
            # curl writes the format as it is given, with %{http_code} filled in: the token exchange
            # asks for a newline before the code, so that the answer and the code read apart.
            sys.stdout.write(write_out.replace("\\n", "\n").replace("%{http_code}", "%d" % code))
        return 0

    if url in ("https://api.deepgram.com/", "https://agent.deepgram.com/", "https://api.openai.com/"):
        # The fixture gives each voice a different peer. No connection carries credentials.
        host = url.split("/")[2]
        peer = (connect_to or "").split(":", 2)[2] if (connect_to or "").count(":") >= 2 else ""
        if "vendor-close" in SCENARIO:
            return 0 if (host, peer) in (("agent.deepgram.com", "203.0.113.5:443"), ("api.openai.com", "203.0.113.6:443")) else 60
        return 0 if host == "api.deepgram.com" and peer == "203.0.113.5:443" and "vendor-socket" in SCENARIO else 60
    address = url.split("://", 1)[-1].split("/", 1)[0]
    if url.startswith("telnet://"):
        # The hub's NATS port greets a connection with INFO, and so does a server that stands in for
        # it (stand_in); every other address refuses the connection.
        if "no-reach" in SCENARIO or not (address == "envoy.example:4222" or stand_in(address)):
            return refuse_connection()
        sys.stdout.write('INFO {"server_id":"fake"}\r\n')
        return 28
    if "dispatch.example" in url or "envoy.example" in url or stand_in(address):
        if "no-reach" in SCENARIO:
            return refuse_connection()
        path = url.split("://", 1)[1].split("/", 1)[1]

        def served(code, payload):
            # proxy-all: the proxy answers every request 200, with the body Dispatch or the hub gave.
            return answer(200 if "proxy-all" in SCENARIO else code, payload)

        # A stand-in answers a path under api/ as Dispatch, any other as the hub.
        if "dispatch.example" in url or ("envoy.example" not in url and path.startswith("api/")):
            if authorization != "Bearer good-token":
                return served(401, {"code": "unauthorized", "error": "invalid token"})
            if "write-acts" in SCENARIO:
                # Shapes and codes as Dispatch's routes give them (legion 3ffa7833): a refusal is
                # {code, error}, a create 201, a status change and an ask resolve 200.
                if method == "GET" and path == "api/v1/people":
                    if "write-no-people" in SCENARIO:
                        return answer(404, {"code": "NOT_FOUND", "error": "no route"})
                    return answer(200, [{"name": None, "email": "other@example.invalid"},
                                        {"name": "Reader Person", "email": "reader@example.invalid"}])
                if method == "POST" and path == "api/v1/issues":
                    if "write-refusal" in SCENARIO:
                        return answer(403, {"code": "REFUSED", "error": "refused"})
                    if data.get("project") != "ABC" or data.get("actor") != {"kind": "session", "id": "pi-session-1"}:
                        return answer(400, {"code": "INVALID_ISSUE", "error": "wrong actor or project"})
                    write("preflight-created", "1")
                    if "write-bad-key" in SCENARIO:
                        return answer(201, {"key": "OTHER" "-123", "assignee": None, "route": None})
                    # Without unassigned: true, Dispatch's default-assignee rule names a person.
                    assigned = data.get("unassigned") is not True or "write-preflight-assigned" in SCENARIO
                    return answer(201, {"key": "ABC" "-1", "assignee": "owner@example.invalid" if assigned else None, "route": None})
                if method == "POST" and path in ("api/v1/issues/ABC" "-1/messages", "api/v1/issues/ABC" "-1/status-change",
                                                   "api/v1/issues/ABC" "-2/messages", "api/v1/issues/ABC" "-2/status-change",
                                                   "api/v1/asks/ask-1/resolve"):
                    if data.get("actor") != {"kind": "session", "id": "pi-session-1"}:
                        return answer(400, {"code": "INVALID_ACTOR", "error": "wrong actor"})
                    if "write-cleanup-refusal" in SCENARIO and path == "api/v1/issues/ABC" "-2/status-change":
                        return answer(403, {"code": "REFUSED", "error": "refused"})
                    if "write-close-refusal" in SCENARIO and path == "api/v1/issues/ABC" "-1/status-change":
                        return answer(403, {"code": "REFUSED", "error": "refused"})
                    if path.endswith("status-change") and not ("write-cleanup-no-close" in SCENARIO and path == "api/v1/issues/ABC" "-2/status-change"):
                        write("closed-" + path.split("/")[3], "1")
                    if path.endswith("/resolve"):
                        write("ask-retracted", "1")
                        return answer(200, {"id": "ask-1", "state": "resolved", "resolution": {"kind": "retracted"}})
                    if path.endswith("/messages"):
                        return answer(201, {"id": "message-1", "body": data.get("body", "")})
                    return answer(200, {"issue": {"key": path.split("/")[3], "status": data.get("status")}, "changed": True})
                if method == "GET" and path == "api/v1/issues/ABC" "-2/events?after=0&limit=1&order=asc":
                    row = next((row for row in write_rows() if row.get("act") == "file"), None)
                    if not row:
                        return answer(200, [])
                    return answer(200, [{"type": "issue.created", "issue_key": "ABC" "-2",
                                         "actor": {"kind": "session", "id": "pi-session-1"},
                                         "created_at": iso(now_ms())}])
                if method == "GET" and path in ("api/v1/issues/ABC" "-1", "api/v1/issues/ABC" "-2"):
                    issue = path.rsplit("/", 1)[1]
                    # write-case-dispatch: Dispatch keeps the voice's capitalization, as the 2026-12-13 live run's issue did;
                    # write-wrong-title: an unrelated title, which the driver must still refuse.
                    title = ("Voice Acceptance Paper Bridge" if "write-case-dispatch" in SCENARIO
                             else "Unrelated scratch title" if "write-wrong-title" in SCENARIO
                             else "Voice acceptance paper bridge")
                    # write-assigned: the real client's error row; write-assigned-ok: a row that says
                    # ok, from a client that did not check, so the driver's own read must catch it.
                    assigned = "write-assigned" in SCENARIO or "write-assigned-ok" in SCENARIO
                    assignee = "owner@example.invalid" if issue == "ABC" "-2" and assigned else None
                    return answer(200, {"key": issue, "title": title, "status": "done" if read("closed-" + issue) else "backlog",
                                        "assignee": assignee, "route": None})
                if method == "GET" and path == "api/v1/issues/ABC" "-2/artifacts/spec/text":
                    markdown = "Straße" if "write-case-unicode" in SCENARIO else "Paper bridge marker" if "write-case-dispatch" in SCENARIO else "paper bridge marker"
                    return answer(200, {"markdown": markdown})
                if method == "GET" and path.startswith("api/v1/comments/"):
                    ident = path.rsplit("/", 1)[1]
                    undone = any(row.get("act") == "undo" and row.get("status") == "ok" for row in write_rows())
                    body = "wrong text" if ident == "notes-1" and "write-wrong-result" in SCENARIO else ("meeting summary marker" if ident == "notes-1" else "comment marker")
                    return answer(200, {"comment": {"id": ident, "issue_key": "ABC" "-2",
                                                     "author": {"kind": "session", "id": "pi-session-1"},
                                                     "body": "" if undone and ident == "comment-1" else body,
                                                     "deleted_at": iso(now_ms()) if undone and ident == "comment-1" else None}})
                if method == "GET" and path == "api/v1/asks/ask-1":
                    return answer(200, {"ask": {"id": "ask-1", "issue_key": "ABC" "-2",
                                                "author": {"kind": "session", "id": "pi-session-1"},
                                                "question": "ask marker", "state": "open",
                                                "asked_of": "reader@example.invalid",
                                                "waiting_on_person": (None if "write-missing-recipient" in SCENARIO else
                                                                      "other@example.invalid" if "write-wrong-recipient" in SCENARIO else
                                                                      "reader@example.invalid")}})
            if path == "api/v1/whoami":
                return served(200, {"actor": "pi", "scopes": ["admin"] if "scoped-token" in SCENARIO else []})
            if path == "api/v1/projects":
                return served(200, [{"key": "abc"}])
            return served(404, {"error": "not found"})
        if authorization:
            return served(401, {"error": "this hub takes no credential"})
        if path == "v1/sessions":
            return served(200, [])
        if method == "POST" and path == "v1/messages/send":
            # The one message of the agent-send-state step, from its test Envoy session to the
            # voice, in the body the unit's own client sends (internal/envoy, Session.Send). The
            # answer's state is what the voice's registration makes of it: connected, or the
            # no_receiver a release whose voice advertises no delivery mode gets. The hub names a
            # recipient state beside connected and none beside no_receiver, as its listener writes
            # them (sjawhar/legion, cmd/listener/api.go, and its plain_send_no_receiver_test.go,
            # which pins 200 with the state alone).
            if not isinstance(data, dict) or data.get("source_session") != "probe-session" \
                    or data.get("target_session") != db_row("voice_envoy_session_id") \
                    or not data.get("message") or not data.get("idempotency_key") \
                    or data.get("in_reply_to"):
                return served(400, {"error": "the send names no test session, no voice or no message of its own"})
            write("envoy-send", json.dumps(data))
            if "send-refused" in SCENARIO:
                return served(500, {"error": "the hub lost the message"})
            # A refusal names the state, and no recipient state: that is the body the unit's own
            # client models (internal/envoy, ListenerError, which reads error, reason and state).
            if "send-refused-state" in SCENARIO:
                return served(503, {"error": "the voice takes no message",
                                    "reason": "the session advertises no delivery mode",
                                    "state": "no_receiver"})
            sent = {"event_id": "evt-send-1"}
            if "send-no-state" not in SCENARIO:
                if "send-no-receiver" in SCENARIO:
                    sent["state"] = "no_receiver"
                else:
                    sent["state"] = "connected"
                    sent["recipient_state"] = "gone" if "send-recipient-gone" in SCENARIO else "live"
            return served(200, sent)
        if path.startswith("v1/registry/"):
            session = path.rsplit("/", 1)[1]
            # hub-all-live: a hub that reports every session id live, whether it holds it or not.
            if (session == db_row("voice_envoy_session_id") and "envoy-gone" not in SCENARIO) or "hub-all-live" in SCENARIO:
                return served(200, {"session_id": session, "state": "live", "title": "Ghost Wispr"})
            return served(404, {"error": "not found"})
        return served(404, {"error": "not found"})
    if url.startswith(("https://sts.example/", "https://iam.example/", "https://www.googleapis.com/drive/v3/")):
        return google_api(method, url, authorization, answer)
    if not url.startswith(("http://127.0.0.1:8080", "ws://127.0.0.1:8080")):
        return refuse_connection()
    if not running():
        return refuse_connection()
    path = url.split("8080", 1)[1]
    # agent-join: each request the step makes of the unit, with its time on now_ms's clock, the
    # clock the test Envoy sessions log their ends on (check_agent_join_cases, stop_agents).
    if "agent-join" in SCENARIO:
        log_to("unit-requests.log", "%d %s %s" % (now_ms(), method, path))
    # cleanup-status-release: once the person armed it (state replace-at-status), the next GET
    # /api/status replaces the build by the release before it answers: a replacement inside the
    # exit's cleanup, after its first read of the unit (Sol's review of #245 at 071a736e).
    if method == "GET" and path == "/api/status" and read("replace-at-status", "").strip() == "armed":
        write("replace-at-status", "done\n")
        replace_unit(RELEASE_UNIT)
    # seal-restarted: the first GET /api/status once the step's hold is in and capture is paused
    # finds the unit restarted by something other than the step, as a new process.
    if (method == "GET" and path == "/api/status" and "seal-restarted" in SCENARIO and level() != "recording"
            and seal_holds() and not read("seal-restarted")):
        write("seal-restarted", "1\n")
        replace_unit(RELEASE_UNIT)
    if method == "GET" and path == "/api/status":
        reads = int(read("status-reads", "0").strip() or 0) + 1
        write("status-reads", "%d\n" % reads)
        state = level()
        paused = state != "recording"
        service = json.loads(read("service.json") or "{}")
        warnings = ["The meeting voice is off: " + service["voice_off"]] if service.get("voice_off") else []
        if service.get("voice_warning"):
            warnings.append(service["voice_warning"])
        if service.get("no_listener_build"):
            warnings.append("voice.paused_listener is on, but this build has no paused listener: every pause closes the microphone")
        capture = {"recording": "capturing", "listening": "listening", "closed": "paused"}[state]
        # join-no-session-id: the unit records and says so, and names no session, so the agent-join
        # step never reads the meeting its own resume started.
        active_id = "" if "join-no-session-id" in SCENARIO else read("active-session").strip()
        # seal-busy-at-stop: once the seal-retry step's hold is in and capture is paused, the unit
        # names an active session, as one someone else started would be.
        busy = "session-active" in SCENARIO or ("seal-busy-at-stop" in SCENARIO and paused and seal_holds())
        status = {"paused": paused, "capturing": not paused, "capture_state": capture, "warnings": warnings, "active_session_id": "session-0" if busy else active_id, "active_session_started_at": ""}
        # no-listener-ready: a build from before /api/status said whether the listener is ready.
        if "no-listener-ready" not in SCENARIO:
            status["listener_ready"] = listener_ready()
        # status-no-session: a build whose /api/status does not say whether a session is active.
        if "status-no-session" in SCENARIO:
            del status["active_session_id"]
        # status-truncated and status-garbage: from the third status read after the resume (the first
        # two are the resume's own wait for capturing and start_listener_run's read) until the listener
        # is ready, the answer says listener_ready true but is broken: cut short, which curl prints and
        # exits 18 on, or followed by bytes that are no JSON. Each is counted in broken-reads.
        resumed = read("resume-reads").strip()
        if resumed and reads - int(resumed) >= 3 and listener_on() and not listener_ready() and ("status-truncated" in SCENARIO or "status-garbage" in SCENARIO):
            write("broken-reads", "%d\n" % (int(read("broken-reads", "0").strip() or 0) + 1))
            status["listener_ready"] = True
            if "status-garbage" in SCENARIO:
                return answer(200, json.dumps(status) + " not json")
            answer(200, status)
            sys.stderr.write("curl: (18) transfer closed with 12 bytes remaining to read\n")
            return 18
        # status-slow: in the same reads, the answer comes 4 s later and says listener_ready true, as
        # if the spotter loaded while the unit answered; a curl given less time (--max-time) gives up
        # first and exits 28, as curl does. Each is counted in slow-reads.
        if resumed and reads - int(resumed) >= 3 and listener_on() and not listener_ready() and "status-slow" in SCENARIO:
            write("slow-reads", "%d\n" % (int(read("slow-reads", "0").strip() or 0) + 1))
            if max_time is not None and max_time < 4:
                nap(max_time)
                sys.stderr.write("curl: (28) Operation timed out after %d milliseconds with 0 bytes received\n" % (max_time * 1000))
                return 28
            nap(4)
            status["listener_ready"] = True
            return answer(200, status)
        return answer(200, status)
    if method == "GET" and path == "/api/openapi.json":
        # POST /api/resume's parameters, as the unit's OpenAPI document lists them; none in a build
        # without test sessions (no-test-sessions).
        parameters = [] if "no-test-sessions" in SCENARIO else [{"name": "test_session", "in": "query", "required": False, "schema": {"type": "string", "enum": ["true"]}}]
        return answer(200, {"openapi": "3.1.0", "paths": {"/api/resume": {"post": {"parameters": parameters}}}})
    if method == "POST" and path.split("?", 1)[0] == "/api/resume":
        # test_session=true, the only value the unit takes, makes the capture a test span, and any
        # other resume ends one (span); every resume is logged, test or plain, in resumes.log. A
        # build without test sessions (no-test-sessions) takes the query as a plain resume.
        query = path.split("?", 1)[1] if "?" in path else ""
        if query and query != "test_session=true" and "no-test-sessions" not in SCENARIO:
            return answer(400, {"error": "test_session takes one value, true"})
        test = query == "test_session=true" and "no-test-sessions" not in SCENARIO
        if test and "write-foreign-before-resume" in SCENARIO:
            seeded()
            set_level("recording")
            t = now_ms()
            def open_foreign(sessions):
                sessions.append({"id": "foreign-2", "started_at": iso(t), "ends_at": None,
                                 "segments": [{"text": "unrelated"}], "test": True})
            sessions_state(open_foreign)
            write("foreign-2.wav", "unrelated synthetic audio")
            write("active-session", "foreign-2\n")
            emit(kind="ws", due=t, event={"type": "session_started", "session_id": "foreign-2"})
            deadline = time.time() + 10
            while not read("foreign-start-delivered") and time.time() < deadline:
                time.sleep(0.01)
            if not read("foreign-start-delivered"):
                return answer(500, {"error": "test fixture did not deliver the foreign start"})
            return answer(409, {"error": "capture is not paused"})
        if test and level() == "recording":
            return answer(409, {"error": "capture is not paused: a test span starts only from a paused unit"})
        log_to("resumes.log", "test" if test else "plain")
        write("span", "test\n" if test else "plain\n")
        set_level("recording")
        if test and "write-foreign-before-accept" in SCENARIO:
            seeded()
            t = now_ms()
            def foreign_before_accept(sessions):
                sessions.append({"id": "foreign-2", "started_at": iso(t), "ends_at": t,
                                 "segments": [{"text": "unrelated"}], "test": True})
            sessions_state(foreign_before_accept)
            write("foreign-2.wav", "unrelated synthetic audio")
            emit(kind="ws", due=t, event={"type": "session_started", "session_id": "foreign-2"})
            deadline = time.time() + 10
            while not read("foreign-start-delivered") and time.time() < deadline:
                time.sleep(0.01)
            if not read("foreign-start-delivered"):
                return answer(500, {"error": "test fixture did not deliver the foreign start"})
        t = now_ms()
        if "agent-join" in SCENARIO:
            log_to("join-speech.log", "%d resume" % t)
        write("resumed-at", "%d\n" % t)
        write("resume-reads", read("status-reads", "0"))
        write("vendor-resumed", "%d\n" % t)
        if "vendor-close" in SCENARIO:
            write("vendor-paused", "")
        emit(kind="ws", due=t + 50, event={"type": "component_status", "component": "deepgram", "status": "connected", "message": "Deepgram connected"})
        # After a pause that stopped an answer, the start sound plays at the resume's first audio,
        # as the unit plays it at every opening into recording: a sound at the rig after the stop
        # that is no audio of the cancelled answer. leak-into-start: a word of the cancelled answer
        # still plays then and runs into it, at the first such resume.
        if read("pause-stops"):
            emit(kind="sound", start=t + 60, end=t + 60 + start_heard_ms(), tag="start-sound")
            if "leak-into-start" in SCENARIO and not read("leaked-into-start"):
                write("leaked-into-start", "1\n")
                emit(kind="sound", start=t + 60 + start_heard_ms() - 30, end=t + 60 + start_heard_ms() + 220, tag="leaked-word")
        return answer(204, "")
    if method == "POST" and path == "/api/pause":
        if SCENARIO & {"pause-fails", "write-pause-fails"}:
            return answer(500, {"error": "pause not saved"})
        # A paused unit stays as it is; a pause ends the recording session, and its gate closing
        # stops the voice's answer that plays (the Output's cancel).
        if level() == "recording":
            # join-round-at-press: the unit stores one more line of the meeting just before the pause,
            # as a clip the step played is still transcribed. The unit sent the agent nothing after the
            # pointer the step read before the pause, so the round that names this line, and any the
            # step asked for before it, fires at the pause (pointer_round, press_reads).
            if "join-round-at-press" in SCENARIO and read("mic").strip() == "loopback":
                join_reading()
            t = now_ms()
            if "agent-join" in SCENARIO:
                log_to("join-speech.log", "%d pause" % t)
            if "write-acts" in SCENARIO:
                log_to("write-pauses.log", str(t))
            if any(i["kind"] == "sound" and i["tag"].startswith("speech-") and i["start"] <= t + 5 < i["end"] for i in timeline()):
                if "pause-late" in SCENARIO:
                    first = max(i["due"] for i in timeline() if i["kind"] == "timing" and i.get("event") == "first_audio")
                    emit(kind="timing", due=first + 900, event="stop", session_id="session-1", reason="capture gate closed")
                else:
                    stop_speech(t + 5, "capture gate closed", "POST /api/pause at %d" % t)
                write("pause-stops", "%d\n" % (int(read("pause-stops", "0").strip() or 0) + 1))
            # The unit logs delivery_settled once its record queue has written and decided every said
            # and heard row of the conversation the pause closed, naming its exchanges and whether
            # every delivery write was stored: 300 ms on, or 1,500 ms with pause-split-later, whose
            # said row comes at 1,000 ms; never with no-settled; incomplete with settled-incomplete.
            # pause-foreign-settled logs
            # an earlier conversation's line for exchange 1 300 ms on, and exchange 2's own once the
            # driver read the record after it (Sol's sixth review of #274).
            if not read("delivery-paused-at"):
                write("delivery-paused-at", "%d\n" % t)
                if "pause-foreign-settled" in SCENARIO:
                    emit(kind="timing", due=t + 300, event="delivery_settled", session_id="session-1", exchanges="1", complete=True)
                elif "no-settled" not in SCENARIO:
                    settle = 1500 if "pause-split-later" in SCENARIO else 300
                    emit(kind="timing", due=t + settle, event="delivery_settled", session_id="session-1", exchanges="2",
                         complete="settled-incomplete" not in SCENARIO)
            # pauses.log: each pause from recording, with the status reads since the start and whether
            # the listener was ready, which decides listening or closed.
            log_to("pauses.log", "reads=%s ready=%s" % (read("status-reads", "0").strip(), "yes" if listener_ready() else "no"))
            set_level(pause_to())
            if "vendor-close" in SCENARIO:
                write("vendor-paused", "1\n")
            if read("active-session"):
                os.remove(spath("active-session"))
        return answer(204, "")
    if method == "POST" and path == "/api/close":
        set_level("closed")
        return answer(204, "")
    if method == "GET" and path.endswith("/voice-record"):
        if "write-acts" in SCENARIO:
            if "audit-keep-record-fail" in SCENARIO and level() != "recording":
                return answer(503, {"error": "record temporarily unavailable"})
            return answer(200, [{"session_id": "session-1", "exchange": 1, "writes": write_rows(),
                                 "said": [], "uncertain": [], "held": []}])
        if "wake-text" in SCENARIO:
            # The page's own view of the record (internal/server/voice_record.go): each row the fake
            # voice wrote, under said, held, uncertain or replies, in the exchange of its session.
            # With wake-text-decided, a row the step read under uncertain and pending stands under
            # held, decided, from the time the go-ahead's clip set.
            decided = read("wake-text-decided-at").strip()
            moved = bool(decided) and now_ms() >= int(decided)
            exchanges = {}
            for item in timeline():
                if item["kind"] != "voice-row" or item["due"] > now_ms():
                    continue
                category, row = item["category"], dict(item["row"])
                if moved and category == "uncertain":
                    category, row = "held", dict(row, held=True)
                    row.pop("pending", None)
                key = (item["session"], item.get("exchange", 1))
                if key not in exchanges:
                    exchanges[key] = {"session_id": item["session"], "exchange": item.get("exchange", 1),
                                      "at": row["at"], "said": [], "held": [], "uncertain": [], "replies": []}
                exchanges[key][category].append(row)
            return answer(200, list(exchanges.values()))
        if "delivery" in SCENARIO:
            first = {"id": 1, "at": iso(now_ms()), "text": "The answer.", "held": False}
            said, uncertain = [first], []
            if "record-empty" in SCENARIO:
                said = []
            elif "record-uncertain" in SCENARIO or "record-pending" in SCENARIO:
                said, uncertain = [], [dict(first, pending="record-pending" in SCENARIO)]
            first_audio = sorted(i["due"] for i in timeline()
                                 if i.get("kind") == "timing" and i.get("event") == "first_audio")
            cut_at = first_audio[1] - 200 if len(first_audio) >= 2 else now_ms()
            if "pause-said" in SCENARIO and len(first_audio) >= 2:
                write("pause-said-row-at", str(cut_at))
            cut = {"id": 2, "at": iso(cut_at), "text": "One two three.", "held": False}
            # pause-split-later: the cut answer's second run, recorded as heard, is written 1,000 ms
            # after the pause, after a read that saw only the first run (Sol's fifth review of #274).
            # pause-pending: a run still pending once the unit logged delivery_settled.
            paused = read("delivery-paused-at").strip()
            late = {"id": 3, "at": iso(cut_at + 300), "text": "Four five six.", "held": False}
            ex2_said = [cut] if "pause-said" in SCENARIO else []
            ex2_uncertain = [] if "pause-said" in SCENARIO else [cut]
            if "pause-split-later" in SCENARIO and paused and now_ms() >= int(paused) + 1000:
                ex2_said = ex2_said + [late]
            # pause-foreign-settled: the said run is written 300 ms after the first read that began
            # once the earlier conversation's line was logged, and exchange 2's own line 500 ms after.
            if "pause-foreign-settled" in SCENARIO and paused:
                foreign = read("foreign-read").strip()
                if not foreign and now_ms() >= int(paused) + 300:
                    foreign = str(now_ms())
                    write("foreign-read", foreign + "\n")
                    emit(kind="timing", due=int(foreign) + 500, event="delivery_settled", session_id="session-1", exchanges="2", complete=True)
                if foreign and now_ms() >= int(foreign) + 300:
                    ex2_said = ex2_said + [late]
            if "pause-pending" in SCENARIO:
                ex2_uncertain = ex2_uncertain + [dict(late, pending=True)]
            return answer(200, [
                {"session_id": "session-1", "exchange": 1, "said": said, "held": [], "uncertain": uncertain},
                {"session_id": "session-1", "exchange": 2, "said": ex2_said, "held": [], "uncertain": ex2_uncertain},
            ])
        if "late-answer" in SCENARIO:
            items = [i for i in timeline() if i["kind"] == "voice-row" and i["due"] <= now_ms()]
            ended = level() != "recording"
            exchanges = []
            for n in sorted({i.get("exchange", 1) for i in items} | {1}):
                rows = [dict(i["row"], held=not ended) for i in items if i.get("exchange", 1) == n and i.get("category") == "held"]
                replies = [dict(i["row"], held=not ended) for i in items if i.get("exchange", 1) == n and i.get("category") == "reply"]
                exchanges.append({"session_id": "session-1", "exchange": n,
                                  "said": rows if ended and "late-held-said" in SCENARIO else [],
                                  "held": [] if ended and "late-held-said" in SCENARIO else rows, "uncertain": [],
                                  "replies": replies})
            # late-stale-record: a read begun in the 2 s before the row, which finds nothing,
            # returns 1.8 s after the row, after the driver's deadline.
            if "late-stale-record" in SCENARIO and not items and not read("stale-read"):
                row_due = max(i["due"] for i in timeline() if i["kind"] == "voice-row")
                if row_due - 2000 <= now_ms() < row_due:
                    write("stale-read", "%d\n" % now_ms())
                    time.sleep(max(0, row_due + 1800 - now_ms()) / 1000)
            return answer(200, exchanges)
        messages = [] if "agent-no-row" in SCENARIO else [{"name": "ask_agent", "target": "probe-session"}]
        replies = [{"text": "The fictional bridge is ready.", "held": True}, {"text": "The fictional bridge has new information.", "held": True}]
        return answer(200, [{"messages": messages, "replies": replies}])
    # A session id has storage.ValidSessionID's form.
    if path.startswith(("/api/tts/", "/api/sessions?")) or re.fullmatch(r"/api/sessions/[A-Za-z0-9_-]+", path):
        return echo_api(method, path, body, answer)
    if re.fullmatch(r"/api/sessions/[A-Za-z0-9_-]+/(segments|joined-agents)(/[0-9]+)?(\?.*)?", path):
        return join_api(method, path, answer)
    if method == "GET" and path == "/ws":
        write("ws-opened", "1\n")
        # ws-release-at-subscribe and ws-restart-at-subscribe: once, as the driver subscribes to /ws,
        # the build's unit ends and the release starts again at the same address, or the build
        # restarts; the stream then comes from the new process, whose connection event satisfies
        # the subscription (Sol's review of #245 at e8ab95e8).
        if ("ws-release-at-subscribe" in SCENARIO or "ws-restart-at-subscribe" in SCENARIO) and not read("ws-replaced", "").strip():
            write("ws-replaced", "1\n")
            replace_unit(RELEASE_UNIT if "ws-release-at-subscribe" in SCENARIO else BRANCH_UNIT)
        return stream()
    return answer(404, {"error": "not found"})


def stream():
    """/ws as real curl prints it: each message's payload, one after another, with nothing between."""
    if "ws-silent" in SCENARIO:
        while test_running():
            time.sleep(0.5)
        return 0
    begun = now_ms()
    pid = service_pid()
    sys.stdout.write(json.dumps({"type": "connection", "version": 1, "timestamp": iso(begun), "connected": True}))
    sys.stdout.flush()
    sent = set()
    while service_pid() == pid and alive(pid):
        t = now_ms()
        due = sorted((i for i in timeline() if i["kind"] == "ws" and begun <= i["due"] <= t and i["id"] not in sent), key=lambda i: i["due"])
        for item in due:
            sent.add(item["id"])
            event = {"type": item["event"]["type"], "version": 1, "timestamp": iso(item["due"])}
            # As internal/server's VoiceEvent: a voice event's time on CLOCK_MONOTONIC too.
            if event["type"].startswith(("voice_", "agent_")):
                event["at_mono_ns"] = item["due"] * 1_000_000
            event.update({k: v for k, v in item["event"].items() if k != "type"})
            if event.get("session_id") == "foreign-2" and "write-partial-foreign" in SCENARIO:
                sys.stdout.write(json.dumps(event)[:20])
                sys.stdout.flush()
                write("foreign-start-delivered", "partial\n")
                while test_running():
                    time.sleep(0.1)
                return 0
            sys.stdout.write(json.dumps(event))
        sys.stdout.flush()
        if any(item["event"].get("type") == "session_started" and item["event"].get("session_id") == "foreign-2" for item in due):
            write("foreign-start-delivered", "1\n")
        time.sleep(0.02)
    return 0


# ---- the unit's binary ----


def binary(args):
    log_to("binary.log", " ".join(args))
    # Which binary ran, the release's or the pull request's build (GW_FAKE_BUILD, which each one's
    # wrapper sets), and with whose environment (unit_settings_mark).
    log_to("builds.log", "%s %s %s" % (os.environ.get("GW_FAKE_BUILD", "unset"), unit_settings_mark(), " ".join(args)))
    # caller-token: the driver holds the Pi's token and the unit does not (Sol's review of #245 at
    # cc5b4777). A binary that sees it was given the driver's environment, not the unit's alone.
    if "caller-token" in SCENARIO and "GHOST_WISPR_DISPATCH_TOKEN" in os.environ:
        log_to("leaked-token", " ".join(args))
    command = args[0] if args else ""
    if command == "play-sound" and "sound-missing" in SCENARIO:
        sys.stderr.write("usage: ghost-wispr <light-off|light-state>\n")
        return 2
    if command == "agent-probe":
        return agent_probe(args[1:])
    if command == "light-state":
        # The blink(1) read back, as cmd/ghost-wispr's light-state prints it: red only while
        # recording, off otherwise. light-dim is the c-states-pi negative control, a light lit
        # (200, 0, 0) while recording: light-state prints it as other with its values, and fails with
        # errLightOther on stderr.
        if level() != "recording":
            print("off")
            return 0
        if "light-dim" in SCENARIO:
            print("other 200,0,0")
            sys.stderr.write("recording light is neither red nor off\n")
            return 1
        print("red")
        return 0
    if command == "play-sound":
        # The answer is also played alone for ask-agent's rig calibration.
        heard = {"wake": wake_heard_ms, "start": start_heard_ms, "answer": lambda: 660}
        if len(args) != 2 or args[1] not in heard:
            sys.stderr.write("fake binary: unknown play-sound %s\n" % " ".join(args[1:]))
            return 1
        start = now_ms() + 20
        duration = heard[args[1]]()
        if not (args[1] == "answer" and "agent-no-calibration" in SCENARIO):
            tag = "answer-calibration" if args[1] == "answer" else "play-sound"
            if args[1] == "answer":
                count = int(read("answer-calibrations") or "0") + 1
                write("answer-calibrations", str(count))
                if count == 2 and "agent-unstable-calibration" in SCENARIO:
                    tag = "unstable-calibration"
            emit(kind="sound", start=start, end=start + duration, tag=tag)
        played_ms = 660 if args[1] == "answer" else 240
        nap(max(0, start + played_ms + 300 - now_ms()) / 1000)
        print(json.dumps({"sound": args[1], "ms": played_ms, "device": "J75"}))
        return 0
    sys.stderr.write("usage: ghost-wispr <light-off|light-state>\n")
    return 2


# ---- measure-echo: the unit's test sessions, its text-to-speech, and the Jabra's USB stream ----

# How long the fake speaker plays each line POST /api/tts/speak takes.
SPEECH_MS = 1000
# A session that ends with fewer segments than this is discarded, as the unit discards a short one
# (session.Manager's minSessionSegments): GET /api/sessions lists it only with include_discarded=true.
# keep-short: a unit whose min_session_segments is 0, the config's default, which keeps every session.
MIN_SEGMENTS = 0 if "keep-short" in SCENARIO else 2


def sessions_state(fn):
    """Run FN on the unit's recording sessions (sessions.json) under a lock, and keep what it leaves:
    the driver's speech and the person's laptop and readers add words to them at once."""
    with open(spath("sessions.lock"), "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        sessions = json.loads(read("sessions.json") or "[]")
        result = fn(sessions)
        write("sessions.json", json.dumps(sessions))
        return result


def session_status(session, t):
    """A session's status at T: active until its end (ends_at) has come, then ended, or discarded
    with fewer than MIN_SEGMENTS segments."""
    if session["ends_at"] is None or t < session["ends_at"]:
        return "active"
    return "ended" if len(session["segments"]) >= MIN_SEGMENTS else "discarded"


def refinement_status(session, sessions, t):
    """A session's refinement, which replaces its lines and their times once it has ended: pending
    while it records, running for 2 s after its end, then completed. In agent-join it runs until
    the unit opens a later meeting that is no test session (SESSIONS, the unit's sessions in the
    order it opened them), as the unit's lands long after the last pointer, whose range the step
    reads against the lines as they stand: each of the step's reads that compares a time of the
    meeting that ended comes before its next resume, and the step
    waits for the refinement only after that meeting. A timer of its own, 60 s of the case's clock
    as it was (15 s real at 0.25), ends before those reads on a machine that holds the step back
    that long. join-refined-early: it is completed from the moment the meeting ends, with no timer
    of its own, so every read the step makes after the pause gives the same answer however the
    machine is loaded. In seal-retry a meeting's refinement is the one its end, its stops and its
    starts left it (seal_status); a discarded meeting and a test session never refine, and theirs
    stays pending, as the unit's does. seal-retry-claimed: earlier-1's reads failed while the unit's
    automatic retry of it is under way, and completed once that retry ended (seal_retry_claimed_ends)."""
    if session["ends_at"] is None or t < session["ends_at"]:
        return "pending"
    if ("seal-other-refining" in SCENARIO or "seal-others-stuck" in SCENARIO) and session["id"] == "earlier-1":
        return "running" if t < int(read("earlier-refined-at", "0").strip() or 0) else "completed"
    if "seal-retry-claimed" in SCENARIO and session["id"] == "earlier-1":
        return "completed" if read("seal-retry-ended") else "failed"
    if "seal-retry" in SCENARIO and (session.get("test") or session_status(session, t) == "discarded"):
        return "pending"
    if "seal-retry" in SCENARIO:
        entry = seal_entry(session["id"])
        if entry is not None:
            return seal_status(entry, t)
    if "agent-join" not in SCENARIO:
        return "running" if t < session["ends_at"] + 2000 else "completed"
    if "join-refined-early" in SCENARIO:
        return "completed"
    ids = [s["id"] for s in sessions]
    later = sessions[ids.index(session["id"]) + 1:] if session["id"] in ids else []
    return "completed" if any(not s.get("test") for s in later) else "running"


def hear(words):
    """The unit's live transcript takes WORDS while it records: one segment of them in the active
    session, which the first words heard open, as the unit opens a session at the first words
    Deepgram hears. Nothing while capture is paused. Each session opened is logged in
    sessions-opened.log, and in plain-sessions.log too when the capture is not a test span (span,
    which the resumes set): an ordinary session, whose words would leave the unit.

    A line is stored after every line the unit stored before it, across its sessions, as one store
    writing one row after another does. It is what makes a later meeting's lines later than an
    earlier meeting's whatever the machine's pace is, so no check of the step rests on how fast the
    person was: a line the ended meeting stored after its end (end_echo_session) still comes before
    every line of the meeting after it."""
    if level() != "recording" or not words:
        return
    t = now_ms()

    def add(sessions):
        stamp = t
        stored = [line["stored_ms"] for s in sessions for line in s["segments"] if "stored_ms" in line]
        if stored and stamp <= max(stored):
            stamp = max(stored) + 1
        active = next((s for s in sessions if s["ends_at"] is None), None)
        if active is None:
            active = {"id": "echo-%d" % (len(read("sessions-opened.log").splitlines()) + 1), "started_at": iso(t), "ends_at": None, "segments": [],
                      "test": read("span").strip() == "test"}
            sessions.append(active)
            log_to("sessions-opened.log", active["id"])
            if not active["test"]:
                log_to("plain-sessions.log", active["id"])
            write("active-session", active["id"] + "\n")
        # stored_ms is when the unit stored the line, the time a pointer's range is read by, and
        # wall_ms is that time on the wall clock, read once here (line_wall_ms); id and
        # transcript_revision are what "Delete text" names.
        active["segments"].append({"id": len(active["segments"]) + 1, "speaker": 0, "text": " ".join(words),
                                   "start_time": 0, "end_time": 0, "timestamp": iso(stamp), "stored_ms": stamp,
                                   "wall_ms": wall_ms(stamp), "transcript_revision": 1})
        # join-wall-step (with realtime-step): the Pi's wall clock steps 1 s forward just after the
        # meeting's first line is stored, as an NTP step does: that line keeps its time, and every
        # wall time after it, a test agent's stamps among them, is 1 s later (wall_ms).
        if "join-wall-step" in SCENARIO and not active["test"] and not read("realtime-step-at"):
            write("realtime-step-at", str(stamp + 1))
    sessions_state(add)


def end_echo_session():
    """A pause, a close or the Jabra's button ends the active session: at once, or 1.5 s later with
    slow-session-end, as the unit saves a paused session's recording before it ends it.
    join-late-line and join-late-line-missed: a flush that was already running stores one more line
    of the meeting, stamped 1 s after its end, as session.Manager.endSession takes the end before it
    saves the recording and before such a flush finishes. The line is stored here, in the write that
    ends the meeting, and the next meeting's lines are kept after it by hear, so which line is the
    later of the two is a state of the store and never a question of how fast the person was.
    seal-retry: the end of a meeting, a session that is no test session and that the unit keeps,
    ends its joins in the unit's roster and starts its refinement or its wait (seal_end)."""
    if not os.path.exists(spath("sessions.json")):
        return
    t = now_ms()
    ended = []

    def end(sessions):
        for s in sessions:
            if s["ends_at"] is None:
                s["ends_at"] = t + (1500 if "slow-session-end" in SCENARIO else 0)
                if ("join-late-line" in SCENARIO or "join-late-line-missed" in SCENARIO) and not s.get("test"):
                    late = s["ends_at"] + 1000
                    s["segments"].append({"id": len(s["segments"]) + 1, "speaker": 0,
                                          "text": "the last reading of the acceptance test text in the room",
                                          "start_time": 0, "end_time": 0, "timestamp": iso(late),
                                          "stored_ms": late, "wall_ms": wall_ms(late),
                                          "transcript_revision": 1})
                if read("active-session").strip() == s["id"]:
                    os.remove(spath("active-session"))
                if not s.get("test") and len(s["segments"]) >= MIN_SEGMENTS:
                    ended.append(s["id"])

    sessions_state(end)
    if "seal-retry" in SCENARIO and ended:
        seal_end(ended, t)


# ---- seal-retry: the roster of joined agents, the meeting seal's wait, a stop and a start ----

# The journal lines of the meeting seal and of a start's recovery, word for word and with the levels
# and fields the release logs them with (internal/session/manager.go; cmd/ghost-wispr's
# stop_recovery.go and deletion_restore.go; internal/storage/sqlite.go, RecoverStaleRefinements),
# which accept-voice.sh --step seal-retry reads.
SEAL_WAIT = "the session's lines are not sealed for everything that counts them; its refinement waits until they are"
SEAL_STOP = "batch refinement not started: the stop came while it waited for the session's lines to be sealed"
SEAL_STOP_BEFORE_HOOK = "batch refinement not started: the stop came before the end started it; the next start runs it"
SEAL_OWED = "the start owes one automatic retry to a refinement the last stop cut off"
SEAL_SUMMARY = "the start recovered the refinements the last stop cut off"
SEAL_RETRY = "retrying the refinement a stop cut off"
SEAL_RETRY_FAILED = "retry refinement failed"
SEAL_COMPLETED = "batch refinement completed"
# The trigger the step's hold puts in the unit's database (deploy/pi/seal-hold.sql).
SEAL_HOLD = "accept_voice_seal_retry_hold"
# A refinement runs 2 s, as the other steps' fake refinement does. A retry claims its session 2.5 s
# after its line and then runs as long, and the next owed retry's line comes 200 ms after it ends:
# the start retries what it owes one at a time. In seal-running-cut, each meeting after the control
# refines for 600 s, so that the step's stop comes while it runs.
SEAL_REFINE_MS = 2000
SEAL_CLAIM_MS = 2500
SEAL_RUNNING_CUT_MS = 600000
# seal-sync-cut: the sync after a meeting's summary records its Drive folder this long after its
# refinement completed; a stop in between cuts the sync off, and the first sweep after the next
# start records the folder SEAL_SWEEP_MS after that start (cmd/ghost-wispr, sweepDriveSync).
SEAL_SYNC_MS = 30000
SEAL_SWEEP_MS = 300000


def seal_state(fn):
    """Run FN on the refinements of the meetings that ended (seal.json, in the order they ended)
    under a lock, and keep what it leaves."""
    with open(spath("seal.lock"), "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        entries = json.loads(read("seal.json") or "[]")
        result = fn(entries)
        write("seal.json", json.dumps(entries))
        return result


def seal_entry(session_id):
    """SESSION_ID's refinement in seal.json, or None."""
    return next((e for e in json.loads(read("seal.json") or "[]") if e["session"] == session_id), None)


def seal_status(entry, t):
    """The refinement_status of ENTRY at T: pending while it waits for the sealed lines (waiting),
    while it is owed a retry (owed) and once it is lost; running while it refines, and completed
    from refined_at on; a retry reads failed until it claims the session (claim_at), as the start's
    recovery writes failed over each refinement it owes, then running, then completed; failed once
    the retry failed; running for one that a stop cut off while it ran, until a start retries it."""
    state = entry["state"]
    if state in ("waiting", "owed", "lost"):
        return "pending"
    if state == "running-cut":
        return "running"
    if state == "failed" or (state == "retrying" and t < entry["claim_at"]):
        return "failed"
    return "running" if t < entry["refined_at"] else "completed"


def seal_synced(entry, t):
    """seal-sync-cut: whether ENTRY's meeting has its Drive folder recorded at T: SEAL_SYNC_MS after
    its refinement completed, or, when a stop cut that sync off, at the sweep after the next start."""
    if entry.get("sync_cut"):
        return entry.get("sweep_at") is not None and t >= entry["sweep_at"]
    return seal_status(entry, t) == "completed" and t >= entry["refined_at"] + SEAL_SYNC_MS


def seal_log(due, level, msg, tag=None, generation=None, **fields):
    """One journal line of the service at DUE, its fields in the order given. TAG, with the
    generation of the start it belongs to, is what a stop cuts it by (seal_stop)."""
    item = dict(kind="log", due=due, level=level, msg=msg, fields=fields)
    if tag is not None:
        item.update(tag=tag, generation=generation)
    emit(**item)


def seal_refine(entry, state, start, refined_at, lines=1):
    """ENTRY refines from START (STATE refining, after an end, or retrying, after a start) until
    REFINED_AT, when its completion line comes, LINES times, under the tag of this refinement, which
    is the tag of its retry's line too."""
    generation = int(read("starts", "0").strip() or 0)
    tag = "seal-%s-%d" % (entry["session"], start)
    entry.update(state=state, refined_at=refined_at, tag=tag, generation=generation)
    for _ in range(0 if "seal-no-completion-line" in SCENARIO else lines):
        # The operation names the path, as the release logs it (Manager.commitRefinement): the
        # end's own refinement, or the retry's, which runs through Manager.RefineSession.
        seal_log(refined_at, "INFO", SEAL_COMPLETED, tag, generation,
                 operation="end_session" if state == "refining" else "refine_session",
                 session_id=entry["session"], model="nova-3")


def seal_join(agent, t):
    """A JOIN's row in the unit's roster of joined agents (joined_agents, in its database): the join
    the meeting's end closes (seal_end), and the step's hold refuses to close for its test agent. In
    the pass case, seal, a bystander agent joins the same meeting too, whose join the hold must not
    refuse. seal-no-roster's database has no roster, and its step ends before any JOIN."""
    import sqlite3
    meeting = active_meeting()
    joins = [(agent, "Ghost Wispr test agent")] + ([("bystander-agent", "Bystander")] if "seal" in SCENARIO else [])
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"], timeout=10, isolation_level=None)
    try:
        for who, title in joins:
            connection.execute("INSERT INTO joined_agents(agent, title, session_id, joined_at) VALUES(?, ?, ?, ?)",
                               (who, title, meeting, iso(t)))
    finally:
        connection.close()


def seal_end(ended, t):
    """The end at T of each meeting of ENDED, as the unit ends one: each open join of the meeting in
    the roster is ended by an UPDATE of its own (joined_agents.left_at), which a hold can refuse, and
    each refusal is logged in seal-refused.log with the agent whose join it kept open. A meeting whose
    joins did not all end cannot seal its lines, so its refinement waits for them (waiting), as the
    journal's wait line says; seal-stop-before-hook logs no such line, as a stop that came before
    the end's hook. Otherwise the meeting refines (seal_refine). seal-no-hold and seal-running-cut
    are a release whose end does not wait for the sealed lines and refines all the same, in
    seal-running-cut for 600 s for each meeting after the control; seal-twice-refined logs the
    control's completion twice; in seal-ordinary-failed the control's refinement fails, with no
    line."""
    import sqlite3
    refused = {session_id: [] for session_id in ended}
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"], timeout=10, isolation_level=None)
    try:
        for session_id in ended:
            try:
                rows = connection.execute("SELECT id, agent FROM joined_agents WHERE session_id = ? AND left_at IS NULL ORDER BY id",
                                          (session_id,)).fetchall()
            except sqlite3.OperationalError:
                rows = []
            for row_id, agent in rows:
                try:
                    connection.execute("UPDATE joined_agents SET left_at = ?, leave_reason = 'meeting ended' WHERE id = ? AND left_at IS NULL",
                                       (iso(t), row_id))
                except sqlite3.DatabaseError as error:
                    log_to("seal-refused.log", "%s %s %s" % (session_id, agent, error))
                    refused[session_id].append(str(error))
    finally:
        connection.close()

    def end(entries):
        for session_id in ended:
            control = not entries
            entry = {"session": session_id}
            entries.append(entry)
            if control and "seal-ordinary-failed" in SCENARIO:
                entry["state"] = "failed"
                continue
            if refused[session_id] and not SCENARIO & {"seal-no-hold", "seal-running-cut"}:
                entry["state"] = "waiting"
                if "seal-stop-before-hook" not in SCENARIO:
                    seal_log(t, "WARN", SEAL_WAIT, operation="end_session", session_id=session_id, error=refused[session_id][0])
                continue
            refines = SEAL_RUNNING_CUT_MS if "seal-running-cut" in SCENARIO and not control else SEAL_REFINE_MS
            seal_refine(entry, "refining", t, t + refines, 2 if control and "seal-twice-refined" in SCENARIO else 1)

    seal_state(end)


def seal_stop():
    """A stop of the unit, before its process ends: each refinement that waits for its sealed lines
    is cut off, as its line says, and owed (seal-stop-before-hook: the line of a stop that came
    before the end's hook started the refinement); each that runs is cut off while it runs, its
    completion line still to come cut with it (running-cut)."""
    t = now_ms()

    def cut(entries):
        for entry in entries:
            if entry["state"] == "waiting":
                seal_log(t, "INFO", SEAL_STOP_BEFORE_HOOK if "seal-stop-before-hook" in SCENARIO else SEAL_STOP,
                         operation="end_session", session_id=entry["session"])
                entry.update(state="owed", was="owed")
            elif entry["state"] in ("refining", "retrying") and t < entry["refined_at"]:
                emit(kind="cut", tag=entry["tag"], generation=entry["generation"], at=t, sound_end=t)
                entry.update(state="running-cut", was="running")
            elif ("seal-sync-cut" in SCENARIO and entry["state"] in ("refining", "retrying")
                  and not entry.get("sync_cut") and t < entry["refined_at"] + SEAL_SYNC_MS):
                # seal-sync-cut: the refinement completed and its sync had not yet recorded the
                # meeting's Drive folder: the stop cuts the sync off (seal_synced).
                entry["sync_cut"] = True
                log_to("seal-sync-cut.log", entry["session"])

    seal_state(cut)


def seal_start():
    """A start of the unit, once its process runs: the release's recovery of the refinements the last
    stop cut off (RecoverStaleRefinements) and its retries. Each refinement it owes, in the order
    the meetings ended, gets its line, which says whether the stop cut it off while it was owed or
    while it ran (refinement_was), and reads failed until its retry claims it; then one line counts
    what the start owed, 0 included, at every start. The retries run one at a time (SEAL_CLAIM_MS).
    seal-lost: the start owes nothing, and what the stop cut off is lost. seal-owes-completed: it
    also owes the control, the first meeting, once that has completed: the negative of the step's
    control of a stop after every completion. seal-no-recovery-line: a release that logs neither
    line and retries all the same. seal-out-of-order: the first retry's line comes before the
    recovery's lines. seal-retry-twice: each retry logs its line twice. seal-retry-fails: each
    retry fails 200 ms after its line, and its refinement stays failed. seal-run-reowed: the start
    after the second run's stop also owes the first run's meeting, whose refinement completed, a
    retry, before the second's. seal-control-uncounted: the first start once every refinement has
    completed, the control of the restarts, logs a retry of the run's meeting with no owed line, and
    its recovery line counts 0 owed; seal-control-status: that start leaves the run's meeting's
    refinement failed, with no line. Each start first logs each automatic retry the database holds
    under way, which the stop before it cut off (seal_retries_cut)."""
    t = now_ms()
    generation = int(read("starts", "0").strip() or 0)
    seal_retries_cut()

    def recover(entries):
        for entry in entries:
            # seal-sync-cut: the first sweep after this start records the folders whose sync a
            # stop cut off.
            if entry.get("sync_cut") and entry.get("sweep_at") is None:
                entry["sweep_at"] = t + SEAL_SWEEP_MS
        owed = [e for e in entries if e["state"] in ("owed", "running-cut")]
        if "seal-lost" in SCENARIO:
            for entry in owed:
                entry["state"] = "lost"
            owed = []
        if ("seal-owes-completed" in SCENARIO and entries and entries[0] not in owed
                and all(seal_status(e, t) == "completed" for e in entries)):
            entries[0]["was"] = "owed"
            owed.insert(0, entries[0])
        if ("seal-control-retried" in SCENARIO and entries and not read("seal-control-retried")
                and entries[0] not in owed and seal_status(entries[0], t) == "completed"):
            write("seal-control-retried", "1\n")
            entries[0]["was"] = "owed"
            owed.insert(0, entries[0])
        if ("seal-run-reowed" in SCENARIO and len(entries) >= 3 and not read("seal-run-reowed")
                and entries[1] not in owed and seal_status(entries[1], t) == "completed"):
            write("seal-run-reowed", "1\n")
            entries[1]["was"] = "owed"
            owed.insert(0, entries[1])
        if (SCENARIO & {"seal-control-uncounted", "seal-control-status"} and len(entries) >= 2 and not owed
                and not read("seal-control-started") and all(seal_status(e, t) == "completed" for e in entries)):
            write("seal-control-started", "1\n")
            if "seal-control-uncounted" in SCENARIO:
                seal_log(t, "INFO", SEAL_RETRY, session_id=entries[1]["session"])
            else:
                entries[1]["state"] = "failed"
        at = t + 200
        recovered = at + 100 if "seal-out-of-order" in SCENARIO else t
        for entry in owed:
            if "seal-no-recovery-line" not in SCENARIO:
                seal_log(recovered, "INFO", SEAL_OWED, session_id=entry["session"], refinement_was=entry["was"])
            if "seal-no-retry" in SCENARIO:
                entry["state"] = "lost"
                continue
            tag = "seal-%s-%d" % (entry["session"], at)
            for _ in range(2 if "seal-retry-twice" in SCENARIO else 1):
                seal_log(at, "INFO", SEAL_RETRY, tag, generation, session_id=entry["session"])
            if "seal-retry-fails" in SCENARIO:
                seal_log(at + 200, "WARN", SEAL_RETRY_FAILED, tag, generation, session_id=entry["session"],
                         error="batch transcription failed")
                entry.update(state="failed", tag=tag, generation=generation)
                at += 400
                continue
            entry["claim_at"] = at + SEAL_CLAIM_MS
            seal_refine(entry, "retrying", at, entry["claim_at"] + SEAL_REFINE_MS)
            at = entry["refined_at"] + 200
        if "seal-no-recovery-line" not in SCENARIO:
            seal_log(recovered, "INFO", SEAL_SUMMARY, owed=len(owed), exhausted=0)

    seal_state(recover)


def seal_retries_cut():
    """At a start of the unit: each automatic refinement retry of an ordinary session that the unit's
    database holds under way (sessions.refinement_resume attempted) was cut off by the stop before
    this start, as the release's stop exhausts one; retry-cut.log names each."""
    import sqlite3
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"], timeout=10)
    try:
        rows = connection.execute("SELECT id FROM sessions WHERE refinement_resume = 'attempted' AND test_session = 0 ORDER BY id").fetchall()
    except sqlite3.OperationalError:
        rows = []
    finally:
        connection.close()
    for (session_id,) in rows:
        log_to("retry-cut.log", session_id)


def seal_holds():
    """How many triggers named as the step's hold the unit's database holds."""
    import sqlite3
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"], timeout=10)
    try:
        return connection.execute("SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name = ?", (SEAL_HOLD,)).fetchone()[0]
    finally:
        connection.close()


def seal_unit_call(verb):
    """seal-retry: each start, stop and restart of the unit logs, in seal-unit-calls.log, the verb,
    how many holds the database holds then, and whether the meeting recorded before the step was
    still refining: the step drops its hold before each start, and cuts off no refinement but its
    own meetings'."""
    sessions = json.loads(read("sessions.json") or "[]")
    earlier = next((s for s in sessions if s["id"] == "earlier-1"), None)
    refining = earlier is not None and refinement_status(earlier, sessions, now_ms()) in ("pending", "running")
    log_to("seal-unit-calls.log", "%s holds %d earlier %s" % (verb, seal_holds(), "refining" if refining else "settled"))


def seal_killed_stop():
    """seal-killed: the case's first stop holds, as the stop of a driver that is killed while it
    stops the unit. It writes seal-stop-held, how many triggers named as the hold the database holds
    then, and waits, without stopping the unit, until its parent is no longer the driver that ran it
    (the test killed that driver, and another process took this one in) or the test ends; then it
    fails. The unit runs on with the hold in its database and the meeting's refinement waiting, as a
    run killed before its exit leaves them."""
    import sqlite3
    parent = os.getppid()
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"], timeout=10)
    holds = connection.execute("SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name = ?", (SEAL_HOLD,)).fetchone()[0]
    connection.close()
    write("seal-stop-held", "%d\n" % holds)
    deadline = time.time() + 300
    while os.getppid() == parent and test_running():
        if time.time() > deadline:
            write("fake-error", "seal-killed: the driver that stopped the unit was not killed within 300 s of its stop holding\n")
            break
        time.sleep(0.05)
    return 1


def seal_person_meeting(t, active):
    """person-1, a meeting someone records on the unit while the step runs: two lines, started at T,
    today, and ended at T, or with ACTIVE still being recorded. Its refinement is the unit's
    ordinary one."""
    def add(sessions):
        if not any(s["id"] == "person-1" for s in sessions):
            sessions.append({"id": "person-1", "started_at": iso(t), "ends_at": None if active else t, "segments": [
                {"speaker": 0, "text": "a meeting someone recorded", "start_time": 0, "end_time": 0, "timestamp": iso(t)},
                {"speaker": 1, "text": "which the step must keep", "start_time": 0, "end_time": 0, "timestamp": iso(t)}]})

    sessions_state(add)


def seal_retry_claimed_ends():
    """seal-retry-claimed: the unit's automatic retry of earlier-1's refinement ends: its database
    row no longer holds the retry (refinement_resume), and its refinement reads completed."""
    import sqlite3
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"], timeout=10, isolation_level=None)
    try:
        connection.execute("UPDATE sessions SET refinement_resume = '', refinement_status = 'completed' WHERE id = 'earlier-1'")
    finally:
        connection.close()
    write("seal-retry-ended", "1\n")


def seal_killed_late():
    """seal-killed-late, once the test killed the first run: someone records person-1
    (seal_person_meeting), and the join the killed run's test agent left waiting binds to it, an
    open row of the roster, as a join binds to the next meeting the unit records."""
    import sqlite3
    t = now_ms()
    seal_person_meeting(t, False)
    connection = sqlite3.connect(os.environ["GW_FAKE_DB"], timeout=10, isolation_level=None)
    try:
        connection.execute("INSERT INTO joined_agents(agent, title, session_id, joined_at) VALUES(?, ?, ?, ?)",
                           ("probe-session-1", "Ghost Wispr test agent", "person-1", iso(t)))
    finally:
        connection.close()


def seeded():
    """The unit's sessions, the first time with a meeting someone recorded earlier the same day, before
    the step: the step must leave it. seal-others-stuck: that meeting's refinement runs past every
    wait of the step's. seal-stale-pending: the unit also holds short-1, a meeting it discarded as
    short, and test-1, a test session, whose refinements stay pending (refinement_status)."""
    def seed(sessions):
        if not read("sessions-seeded"):
            write("sessions-seeded", "1\n")
            t = now_ms() - 1000
            if "seal-other-refining" in SCENARIO:
                write("earlier-refined-at", "%d\n" % (t + 21000))
            if "seal-others-stuck" in SCENARIO:
                write("earlier-refined-at", "%d\n" % FAR)
            sessions.insert(0, {"id": "earlier-1", "started_at": iso(t), "ends_at": 0, "segments": [
                {"speaker": 0, "text": "the meeting before the step", "start_time": 0, "end_time": 0, "timestamp": iso(t)},
                {"speaker": 1, "text": "which it must keep", "start_time": 0, "end_time": 0, "timestamp": iso(t)}]})
            if "seal-stale-pending" in SCENARIO:
                sessions[1:1] = [
                    {"id": "short-1", "started_at": iso(t), "ends_at": 0, "segments": [
                        {"speaker": 0, "text": "one line alone", "start_time": 0, "end_time": 0, "timestamp": iso(t)}]},
                    {"id": "test-1", "started_at": iso(t), "ends_at": 0, "test": True, "segments": [
                        {"speaker": 0, "text": "a test session", "start_time": 0, "end_time": 0, "timestamp": iso(t)},
                        {"speaker": 1, "text": "of two lines", "start_time": 0, "end_time": 0, "timestamp": iso(t)}]}]
        return [dict(s) for s in sessions]

    return sessions_state(seed)


def speeches():
    return [json.loads(line) for line in read("speech.log").splitlines()]


def echo_api(method, path, body, answer):
    """POST /api/tts/speak and GET /api/tts/status/ID, which play a line on the Jabra for SPEECH_MS,
    and GET /api/sessions?date=, GET /api/sessions/ID and DELETE /api/sessions/ID, as the unit
    answers them, each session with test_session, whether it opened in a test span. The transcript
    hears two words of each line the Jabra plays (every fifth from the first), or every word with
    jabra-heard-whole. deepgram-drop: Deepgram's stream reconnects during the first line; tts-fails:
    the speech fails from the second line on, once the first has opened a session; ordinary-resume:
    as the first line plays, a person pauses and resumes capture with the power button, which ends
    the test span, so its words open an ordinary session."""
    t = now_ms()
    if method == "POST" and path == "/api/tts/speak":
        played = speeches()
        if "tts-fails" in SCENARIO and played:
            return answer(502, {"error": "TTS synthesis failed: the engine gave no audio"})
        text = json.loads(body or "{}").get("text", "")
        if not text:
            return answer(400, {"error": "text is required"})
        speech = {"id": "speech-%d" % (len(played) + 1), "text": text, "start": t, "end": t + SPEECH_MS}
        log_to("speech.log", json.dumps(speech))
        if "deepgram-drop" in SCENARIO and not played:
            emit(kind="ws", due=t + 10, event={"type": "component_status", "component": "deepgram", "status": "reconnecting", "message": "Deepgram reconnecting"})
            emit(kind="ws", due=t + 30, event={"type": "component_status", "component": "deepgram", "status": "connected", "message": "Deepgram connected"})
        if "ordinary-resume" in SCENARIO and not played:
            set_level(pause_to())
            write("span", "plain\n")
            set_level("recording")
        hear(text.split() if "jabra-heard-whole" in SCENARIO else text.split()[::5])
        return answer(202, {"id": speech["id"], "status": "synthesized"})
    if method == "GET" and path.startswith("/api/tts/status/"):
        for speech in speeches():
            if speech["id"] == path.rsplit("/", 1)[1]:
                done = t >= speech["end"]
                return answer(200, {"id": speech["id"], "status": "completed" if done else "playing", "bytes_written": 0, "duration_ms": SPEECH_MS if done else 0})
        return answer(404, {"error": "unknown request id"})
    if method == "GET" and path.startswith("/api/sessions?"):
        if "write-inventory-unreadable" in SCENARIO and read("foreign-start-delivered"):
            return answer(503, {"error": "session listing unavailable"})
        query = dict(part.split("=", 1) for part in path.split("?", 1)[1].split("&") if "=" in part)
        # seal-retry: each listing is counted (seal-list-calls): the step's first is its
        # precondition's, its second the first of its wait on the unit's other meetings.
        # seal-other-recorded and seal-other-active: someone records person-1 by the second, a
        # meeting that ended or one still being recorded; seal-retry-claimed: the unit's automatic
        # retry of earlier-1 ends by the third.
        if "seal-retry" in SCENARIO:
            calls = int(read("seal-list-calls", "0").strip() or 0) + 1
            write("seal-list-calls", "%d\n" % calls)
            if calls == 2 and SCENARIO & {"seal-other-recorded", "seal-other-active"}:
                seal_person_meeting(t, "seal-other-active" in SCENARIO)
            if calls == 3 and "seal-retry-claimed" in SCENARIO:
                seal_retry_claimed_ends()
        sessions = seeded()
        listed = [{"id": s["id"], "started_at": s["started_at"], "status": session_status(s, t), "test_session": s.get("test", False),
                   "refinement_status": refinement_status(s, sessions, t)}
                  for s in sessions if s["started_at"][:10] == query.get("date")]
        if query.get("include_discarded") != "true":
            listed = [s for s in listed if s["status"] != "discarded"]
        # seal-stale-pending: each listing that gives short-1 or test-1 with its refinement pending,
        # the meetings the step must not wait for, is logged in stale-listed.log (the case's control).
        if "seal-stale-pending" in SCENARIO:
            for s in listed:
                if s["id"] in ("short-1", "test-1") and s["refinement_status"] == "pending":
                    log_to("stale-listed.log", "%s %s" % (s["id"], s["status"]))
        if "audit-null-owned" in SCENARIO and read("write-session-kind"):
            return answer(200, "null")
        if "audit-omit-owned" in SCENARIO and read("write-session-kind"):
            listed = [s for s in listed if s["id"] != "session-1"]
        return answer(200, listed)
    session_id = path.rsplit("/", 1)[1]
    if method == "GET":
        sessions = json.loads(read("sessions.json") or "[]")
        for s in sessions:
            if s["id"] == session_id:
                status = session_status(s, t)
                log_to("session-reads.log", "%s %s" % (session_id, status))
                segments = list(s["segments"])
                if "slow-session-end" in SCENARIO and status == "ended":
                    segments.append({"text": "final delayed transcript"})
                # A test session, and one the unit discarded as short, is never synced to Drive:
                # session.Manager.endSession returns before the summary, which syncs a meeting.
                folder = "" if s.get("test") or status == "discarded" else "folder-" + s["id"]
                # join-drive-late: the sync records the folder on the third read after the meeting
                # ended, as a sync that is still uploading when the step's cleanup runs has
                # recorded none yet; a cleanup that reads once takes such a meeting for one with no
                # folder and leaves it on Drive.
                if folder and status != "active" and "join-drive-late" in SCENARIO:
                    if read("folder-reads.log").split().count(session_id) < 2:
                        folder = ""
                    log_to("folder-reads.log", session_id)
                # seal-sync-cut: the folder is there only once the meeting's sync recorded it
                # (seal_synced); each read that finds none is logged.
                if folder and "seal-sync-cut" in SCENARIO:
                    entry = seal_entry(session_id)
                    if entry is not None and not seal_synced(entry, t):
                        folder = ""
                        log_to("seal-folder-absent.log", session_id)
                return answer(200, {"session": {"id": s["id"], "started_at": s["started_at"], "status": status,
                                                "test_session": s.get("test", False),
                                                "refinement_status": refinement_status(s, sessions, t),
                                                "gdrive_folder_id": folder},
                                    "segments": segments})
        return answer(404, {"error": "get session: not found"})
    if method == "DELETE":
        def delete(sessions):
            for s in sessions:
                if s["id"] == session_id:
                    if session_status(s, t) == "active":
                        return 409
                    # join-keep-meeting: the unit cannot delete the second meeting, so it stays;
                    # seal-delete-refused: the first.
                    if (session_id == "echo-2" and "join-keep-meeting" in SCENARIO
                            or session_id == "echo-1" and "seal-delete-refused" in SCENARIO):
                        return 503
                    sessions.remove(s)
                    audio = spath(session_id + ".wav")
                    if os.path.exists(audio):
                        os.remove(audio)
                    log_to("deleted.log", session_id)
                    return 204
            return 404

        code = sessions_state(delete) if os.path.exists(spath("sessions.json")) else 404
        return answer(code, {409: {"error": "cannot delete active session"}, 404: {"error": "get session: not found"},
                             503: {"error": "delete session: database is locked"}}.get(code, ""))
    return answer(405, {"error": "method not allowed"})


# How many reads of the page give an agent an empty title in join-late-title. The JOIN reads the
# agent's title from Envoy's registry (lookupTitle), and here that read did not answer in its 5 s.
# Each page read reads the registry state of each open join too, and here the first
# TITLE_LATE_READS of them do not answer either, so the page lists the join as the table holds it;
# the next page read whose registry read answers fills the title. It is counted in reads, not in
# milliseconds, so the step meets the same page on a fast machine and a loaded one.
TITLE_LATE_READS = 3


def listed_title(row, session_id):
    """The title the page gives a joined agent in the list of SESSION_ID: the one its Envoy session
    registered with, or none at all with join-no-title, or none for the first TITLE_LATE_READS reads
    of its row in this meeting with join-late-title."""
    if "join-no-title" in SCENARIO:
        return ""
    if "join-late-title" in SCENARIO:
        key = "%s %s" % (row["agent"], session_id)
        seen = read("title-reads.log").splitlines().count(key)
        log_to("title-reads.log", key)
        if seen < TITLE_LATE_READS:
            return ""
    return row["title"]


def listed_leave(row):
    """The leave time and reason the page gives a joined agent, as internal/server writes them:
    null and "" while the join is open."""
    return row["left_at"] or None, row["leave_reason"]


def join_api(method, path, answer):
    """The routes the agent-join step reads of a recorder session: the lines of a range (since,
    until and reader, as a pointer names them), the agents the page lists, and "Delete text" on one
    line. join-no-route: a build with no joined-agents route, which answers 404. join-no-title: the
    page lists each agent with an empty title, which names nobody. join-late-title: the page lists
    it with an empty title until a page read's registry read answers and fills it, as a unit whose
    registry read did not answer at the JOIN does. join-delete-drops-line: "Delete text" removes the line instead of blanking its
    words. A read of all of a session's lines, with no range, logs how many it gave in
    line-counts.log, from which the checks take how many lines the unit stored between two such
    reads of the step."""
    t = now_ms()
    session_id = path.split("/")[3]
    rest = path.split("/", 4)[4]
    query = {}
    if "?" in rest:
        rest, raw = rest.split("?", 1)
        query = dict(part.split("=", 1) for part in raw.split("&") if "=" in part)
    session = next((s for s in json.loads(read("sessions.json") or "[]") if s["id"] == session_id), None)
    if rest == "joined-agents":
        if "join-no-route" in SCENARIO:
            return answer(404, {"error": "not found"})
        if session is None:
            return answer(404, {"error": "get session: not found"})
        # The keys internal/server writes (server.JoinedAgent): the recorder session is the path, so
        # no row names it, and an open join has left_at null with an empty reason.
        rows = []
        joined = json.loads(read("joined.json") or "[]")
        settle_leaves(joined, t)
        for row in joined:
            if row["session_id"] != session_id:
                continue
            left_at, leave_reason = listed_leave(row)
            if left_at and any(s in SCENARIO for s in ("join-left-pointer", "join-left-late", "join-left-last", "join-rest-quiet")) and row["agent"] not in read("leave-shown.log").split():
                # The round that names a line to this agent after it left waits for this
                # (pointer_round), so the step reads that pointer in the window it judges;
                # join-rest-quiet's rounds to the other agent stop 60 s after it.
                log_to("leave-shown.log", row["agent"])
                write("leave-shown-ms-" + row["agent"], str(t))
            rows.append({"agent": row["agent"], "title": listed_title(row, session_id),
                         "joined_at": row["joined_at"], "left_at": left_at, "leave_reason": leave_reason})
        return answer(200, rows)
    if session is None:
        return answer(404, {"error": "get session: not found"})
    parts = rest.split("/")
    if method == "DELETE" and len(parts) == 2:
        if query.get("mode") != "text" or "revision" not in query:
            return answer(400, {"error": 'mode must be "text" or "text_and_audio", with a transcript revision'})
        if session_status(session, t) == "active":
            return answer(409, {"error": "This conversation is still being recorded. Delete the segment after it ends."})

        def cut(sessions):
            for s in sessions:
                if s["id"] != session_id:
                    continue
                for line in s["segments"]:
                    if str(line.get("id")) == parts[1]:
                        if "join-delete-drops-line" in SCENARIO:
                            s["segments"].remove(line)
                        else:
                            line["text"] = ""
                        log_to("deleted-text.log", "%s %s" % (session_id, parts[1]))
                        return 204
            return 404

        code = sessions_state(cut)
        return answer(code, "" if code == 204 else {"error": "segment not found"})
    if method != "GET" or len(parts) != 1:
        return answer(405, {"error": "method not allowed"})
    since = int(query.get("since", 0))
    until = int(query.get("until", 2 ** 62))
    log_to("segment-reads.log", "%s %s %s %s" % (session_id, since, until, query.get("reader", "")))
    if "join-round-at-press" in SCENARIO:
        press_reads(session_id, query)
    lines = [line for line in session["segments"] if since < line_wall_ms(line) <= until]
    # slow-first-read: the step's reads of all the session's lines give none until
    # SLOW_FIRST_READ_MS after the unit stored its first line, as on a loaded machine whose step
    # comes late to its first read; the lines keep their stored times. How long after the store the
    # first read that gave a line came is kept (first-read-gap), for join-late-over-read's check.
    first = session["segments"][0].get("stored_ms", 0) if session["segments"] else 0
    if not query and "slow-first-read" in SCENARIO and t < first + SLOW_FIRST_READ_MS:
        lines = []
    if not query:
        log_to("line-counts.log", "%s %d" % (session_id, len(lines)))
        if lines and not read("first-read-gap-" + session_id):
            write("first-read-gap-" + session_id, "%d\n" % (t - first))
    return answer(200, lines)


def google_api(method, url, authorization, answer):
    """The Pi's own Google identity and Drive, which the agent-join step's cleanup deletes a
    meeting's folder with: the token exchange of its certificate, the impersonation of the unit's
    service account, and the delete. A delete that carries no impersonated token is no delete by
    the Pi. join-drive-refuses: Drive keeps the folder, which the cleanup must report."""
    federated, drive = "federated-not-a-secret", "drive-not-a-secret"
    if url.startswith("https://sts.example/"):
        return answer(200, {"access_token": federated, "token_type": "Bearer"})
    if url.startswith("https://iam.example/"):
        if authorization != "Bearer %s" % federated:
            return answer(401, {"error": {"code": 401, "message": "no federated token"}})
        return answer(200, {"accessToken": drive, "expireTime": "2027-01-01T00:00:00Z"})
    if authorization != "Bearer %s" % drive:
        return answer(401, {"error": {"code": 401, "message": "no Drive token of the Pi"}})
    if method != "DELETE":
        return answer(405, {"error": {"code": 405, "message": "method not allowed"}})
    if "join-drive-refuses" in SCENARIO:
        return answer(403, {"error": {"code": 403, "message": "the folder is not the caller's"}})
    log_to("drive-deleted.log", url.split("/files/", 1)[1].split("?", 1)[0])
    return answer(204, "")


JABRA_PLAYBACK = ("Jabra Speak2 75 at usb-xhci-hcd.0-1.2, full speed : USB Audio\n\nPlayback:\n  Status: Stop\n  Interface 1\n"
                  "    Altset 1\n    Format: S16_LE\n    Channels: 2\n    Endpoint: 0x03 (3 OUT) (ADAPTIVE)\n    Rates: 48000\n")
JABRA_CAPTURE = {
    "Running": ("\nCapture:\n  Status: Running\n    Interface = 2\n    Altset = 1\n    Packet Size = 32\n"
                "    Momentary freq = 16000 Hz (0x10.0000)\n  Interface 2\n    Altset 1\n    Format: S16_LE\n    Channels: 1\n"
                "    Endpoint: 0x83 (3 IN) (ASYNC)\n    Rates: 16000\n"),
    "Stop": ("\nCapture:\n  Status: Stop\n  Interface 2\n    Altset 1\n    Format: S16_LE\n    Channels: 1\n"
             "    Endpoint: 0x83 (3 IN) (ASYNC)\n    Rates: 16000\n"),
}


def write_jabra(state):
    """While the unit's microphone is the Jabra (mic, which start sets from the .env), the Jabra's USB
    streams as snd-usb-audio shows them in card3/stream0: its capture runs while the microphone is
    open, in recording and listening, and stops in closed. jabra-streams-muted: it runs in closed too,
    a Jabra that sends audio over USB while its ring shows Muted; jabra-no-stream: the file shows no
    capture stream."""
    if read("mic").strip() != "jabra":
        return
    card = os.path.join(os.path.dirname(STATE), "asound", "card3")
    os.makedirs(card, exist_ok=True)
    text = JABRA_PLAYBACK
    if "jabra-no-stream" not in SCENARIO:
        text += JABRA_CAPTURE["Running" if state != "closed" or "jabra-streams-muted" in SCENARIO else "Stop"]
    with open(os.path.join(card, "stream0.tmp"), "w") as f:
        f.write(text)
    os.replace(os.path.join(card, "stream0.tmp"), os.path.join(card, "stream0"))


# ---- the three states: sockets, names, and the person at the Pi ----


def ss(args):
    """ss -tinpH: the service's sockets to the Envoy hub and to Google, another process's socket,
    and with vendor-socket one to Deepgram. With hub-chatty the hub's bytes_sent grows by 5000 at each
    read while the unit listens. With -l, the listening sockets instead (ss_listening)."""
    if any(a.startswith("-") and "l" in a for a in args):
        return ss_listening()
    if "vendor-ss-slow" in SCENARIO and read("vendor-paused").strip() == "1":
        time.sleep(1)
    pid = service_pid()
    if "vendor-ss-error" in SCENARIO:
        sys.stderr.write("ss: cannot inspect sockets\n")
        return 1
    if "vendor-ss-blind" in SCENARIO:
        print("ESTAB 0 0 192.168.1.5:40000 192.0.2.10:4222")
        return 0
    lines = []

    def socket(local, peer, sent, owner='"ghost-wispr",pid=%d,fd=9' % pid):
        lines.append("ESTAB 0      0      %s %s users:((%s))" % (local, peer, owner))
        lines.append("\t cubic wscale:7,7 rto:204" if sent is None else
                     "\t cubic wscale:7,7 rto:204 bytes_sent:%d bytes_acked:%d" % (sent, sent))

    hub = int(read("hub-bytes", "1000").strip() or 1000)
    if "hub-chatty" in SCENARIO and level() == "listening":
        hub += 5000
    write("hub-bytes", "%d\n" % hub)
    socket("192.168.1.5:40000", "192.0.2.10:4222", hub)
    socket("192.168.1.5:40002", "198.51.100.7:443", 5000)
    if "vendor-close" in SCENARIO:
        service = json.loads(read("service.json") or "{}")
        questions = read("questions.log").splitlines()
        if "vendor-missing" not in SCENARIO and questions and int(questions[-1].split()[1]) >= int(read("vendor-resumed", "0").strip() or 0) and (level() == "recording" or "vendor-stuck" in SCENARIO):
            engine = service.get("engine")
            peer = "203.0.113.6:443" if engine == "gptlive" else "203.0.113.5:443"
            socket("192.168.1.5:40006", peer, None if "vendor-no-bytes" in SCENARIO else 100)
    if "vendor-socket" in SCENARIO:
        socket("192.168.1.5:40004", "203.0.113.5:443", 100)
    socket("192.168.1.5:40010", "203.0.113.5:443", 99999, owner='"other",pid=1,fd=3')
    print("\n".join(lines))
    return 0


def ss_listening():
    """ss -ltnH: a LISTEN line for each of listening_ports, at each kind of address ss prints: an
    IPv4 address, every IPv4 address, every IPv6 address, every address, and the resolver's address
    with its interface. With ss-fails, ss cannot read the kernel's sockets. ports-full's listing is
    the bin/ss wrapper's, made with seq."""
    if "ss-fails" in SCENARIO:
        sys.stderr.write("Cannot open netlink socket: Protocol not supported\n")
        return 1
    forms = ("127.0.0.1:%d", "0.0.0.0:%d", "[::]:%d", "*:%d")
    lines = []
    for port in sorted(listening_ports()):
        local = "127.0.0.1:8080" if port == 8080 else "127.0.0.53%%lo:%d" % port if port == 53 else forms[port % 4] % port
        peer = "[::]:*" if local.startswith("[") else "*:*" if local.startswith("*") else "0.0.0.0:*"
        lines.append("LISTEN 0      4096   %-22s %s" % (local, peer))
    print("\n".join(lines))
    return 0


def getent(args):
    if args[:2] == ["ahosts", "envoy.example"]:
        print("192.0.2.10      STREAM envoy.example\n192.0.2.10      DGRAM  \n192.0.2.10      RAW    ")
        return 0
    return 2


def person(args):
    """The person at the Pi: presses a button, says whether the Jabra ring shows Muted, plays the known
    speech from a laptop (laptop FILE), or has two readers read the reading text (read FILE). A press
    that resumes is a person's resume: it ends a test span, as the unit's buttons do."""
    if args[0] == "ring":
        print("yes" if level() == "closed" and "ring-stuck" not in SCENARIO else "no")
    elif args[0] == "press-jabra":
        if level() == "closed":
            write("span", "plain\n")
        set_level("recording" if level() == "closed" else "closed")
    elif args[0] == "press-power":
        if level() != "recording":
            write("span", "plain\n")
        set_level(pause_to() if level() == "recording" else "recording")
    elif args[0] == "laptop":
        # The laptop's loudspeaker beside the Jabra: the transcript hears every third of the speech's
        # words from the first; with control-blind none of them, only words the room said.
        with open(args[1]) as f:
            words = f.read().split()
        hear("okay can everyone hear this".split() if "control-blind" in SCENARIO else words[::3])
    elif args[0] == "read":
        # The readers read over the Jabra's speech, which must have begun since capture resumed; the
        # transcript loses every fourth of their words, or every tenth with readers-heard, or all of
        # them with readers-silent, so that it holds the Jabra's speech alone.
        t = now_ms()
        resumed = int(read("resumed-at", "0").strip() or 0)
        if not any(resumed <= s["start"] <= t for s in speeches()):
            write("fake-error", "the readers were asked to read before the Jabra's speech began\n")
        if "readers-silent" in SCENARIO:
            return 0
        every = 10 if "readers-heard" in SCENARIO else 4
        with open(args[1]) as f:
            hear([w for i, w in enumerate(f.read().split()) if i % every != every - 1])
    elif args[0] == "release-again":
        # The build's unit ends, and branch-run.sh's cleanup starts the release again, at the same
        # address.
        replace_unit(RELEASE_UNIT)
    return 0


def clock_replace(args):
    """The driver's clock as accept-voice.sh's clock() is: one line out, the time in microseconds on
    CLOCK_MONOTONIC, for each line in, with Ctrl-C ignored. With clock-replace-release or
    clock-replace-restart, once armed (systemctl's first MainPID answer after /ws opened), a read with
    no POST since replaces the unit before it answers: a wait on the clock between the driver's last
    read of the unit and its first change (Sol's review of #245 at a7196d9e)."""
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, signal.SIG_IGN)
    write("clock-fake", "1\n")
    for _ in sys.stdin:
        if read("clock-armed", "").strip() and not read("clock-replaced", "").strip():
            write("clock-replaced", "1\n")
            replace_unit(RELEASE_UNIT if "clock-replace-release" in SCENARIO else BRANCH_UNIT)
        stamp = mono_ns() // 1000
        sys.stdout.write("%d\n" % stamp)
        sys.stdout.flush()


def vendor_fast_server():
    # Keep Python and its imports resident across the 500 ms observation.
    # Both calls use the same fake pause and ss implementations as other cases.
    # Its modules are imported here, as sqlite3's are where they are used: the
    # other fake commands never need them.
    import contextlib
    import io
    import socketserver

    class VendorFastHandler(socketserver.StreamRequestHandler):
        def handle(self):
            command = self.rfile.readline().decode().strip()
            output, errors = io.StringIO(), io.StringIO()
            with contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
                if command == "pause":
                    status = curl(["--fail", "--silent", "--show-error", "--max-time", "30",
                                   "--request", "POST", "http://127.0.0.1:8080/api/pause"])
                elif command == "ss":
                    status = ss([])
                else:
                    status = 1
            self.wfile.write(("%d\n%s" % (status or 0, output.getvalue())).encode())

    with socketserver.TCPServer(("127.0.0.1", 0), VendorFastHandler) as server:
        server.timeout = 0.5
        write("vendor-fast-port", str(server.server_address[1]) + "\n")
        with open(spath("vendor-fast-ready"), "w") as ready:
            ready.write("ready\n")
        while test_running():
            server.handle_request()


def main():
    tool = sys.argv[1]
    handlers = {"systemctl": systemctl, "curl": curl, "aplay": aplay, "arecord": arecord, "journalctl": journalctl, "binary": binary,
                "ss": ss, "getent": getent, "person": person, "clock": clock_replace}
    if tool == "service":
        service()
        sys.exit(0)
    if tool == "vendor-fast-server":
        vendor_fast_server()
        sys.exit(0)
    sys.exit(handlers[tool](sys.argv[2:]) or 0)
EOF
printf '%s\n' 'import fakepi_lib' 'fakepi_lib.main()' >"$fakepi"
python3 -m py_compile "$fakepi_lib" || { printf 'voice acceptance test: python3 cannot compile the fake Pi\n'; exit 1; }

cat >"$root/bin/vendor-fast" <<'EOF'
#!/usr/bin/env bash
IFS= read -r port <"$GW_FAKE_STATE/vendor-fast-port" || exit 1
exec 3<>"/dev/tcp/127.0.0.1/$port" || exit 1
printf '%s\n' "$1" >&3
IFS= read -r status <&3 || exit 1
while IFS= read -r line <&3; do
  printf '%s\n' "$line"
done
[[ $status =~ ^[0-9]+$ ]] || exit 1
exit "$status"
EOF

for tool in systemctl curl aplay arecord journalctl ss getent; do
  if [[ $tool == systemctl ]]; then
    cat >"$root/bin/$tool" <<EOF
#!/usr/bin/env bash
if [[ \${GW_FAKE_SCENARIO:-} == *sigint* && \${1:-} == --user && \${2:-} == stop && \${3:-} == ghost-wispr.service ]]; then
  trap -p INT >"\$GW_FAKE_STATE/systemctl-sigint-trap"
  grep -qx "trap -- '' SIGINT" "\$GW_FAKE_STATE/systemctl-sigint-trap" || { printf 'fake systemctl: the sigint restore did not ignore SIGINT\\n' >&2; exit 1; }
  # Bash observed the driver's mask. Pass that observation to the Python fake,
  # which reapplies it: a python3 shim on PATH can reset an ignored SIGINT.
  trap '' INT
  exec env GW_FAKE_SYSTEMCTL_SIGINT_IGNORED=1 python3 $(printf '%q' "$fakepi") systemctl "\$@"
fi
exec python3 $(printf '%q' "$fakepi") systemctl "\$@"
EOF
  elif [[ $tool == curl ]]; then
    cat >"$root/bin/$tool" <<EOF
#!/usr/bin/env bash
if [[ \${GW_FAKE_SCENARIO:-} == *vendor-close* && " \$* " == *" --request POST http://127.0.0.1:8080/api/pause "* ]]; then
  exec vendor-fast pause
fi
exec python3 $(printf '%q' "$fakepi") curl "\$@"
EOF
  elif [[ $tool == ss ]]; then
    # ss -l… with ports-full: a listener on every TCP port, 1 to 65535. seq writes the 65,535 lines
    # once per case, into the case's state. With vendor-close, the resident fake answers every other
    # ss; otherwise the Python fake does.
    cat >"$root/bin/$tool" <<EOF
#!/usr/bin/env bash
if [[ \${GW_FAKE_SCENARIO:-} == *ports-full* && \${1:-} == -*l* ]]; then
  listing=\$GW_FAKE_STATE/ss-listening
  [[ -s \$listing ]] || seq -f 'LISTEN 0      4096   0.0.0.0:%.0f   0.0.0.0:*' 1 65535 >"\$listing" || exit 1
  exec cat -- "\$listing"
fi
if [[ \${GW_FAKE_SCENARIO:-} == *vendor-close* && \${1:-} != -*l* ]]; then
  exec vendor-fast ss
fi
exec python3 $(printf '%q' "$fakepi") ss "\$@"
EOF
  else
    printf '#!/usr/bin/env bash\nexec python3 %q %s "$@"\n' "$fakepi" "$tool" >"$root/bin/$tool"
  fi
done
# python3 as the Pi runs it, but with clock-replace-*, the driver's clock is the fake's
# (clock_replace): accept-voice.sh starts it as python3 -c CODE clock. Every other python3 is the
# real one: the interpreter itself, which python_executable finds through the python3 on PATH, so
# that a shim there (a version manager's script that runs the next python3 on PATH, such as mise's)
# never runs this fake again (Sol's review of #245 at 5acc6625).
python_executable() {
  PATH=$1 python3 -c 'import os, sys; print(os.path.realpath(sys.executable))'
}
real_python3=$(python_executable "$PATH")
# Its control: a forwarding shim first on PATH, which runs the next python3 on PATH, as mise's does
# with no version selected. python_executable must find the interpreter, never the shim.
mkdir -p "$root/shim-check"
cat >"$root/shim-check/python3" <<'EOF'
#!/usr/bin/env bash
here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
PATH=${PATH//"$here:"/}
exec python3 "$@"
EOF
chmod +x "$root/shim-check/python3"
shim_found=$(python_executable "$root/shim-check:$PATH")
[[ -x $shim_found && $shim_found != "$root/shim-check/python3" && $(head -c 2 -- "$shim_found") != '#!' ]] \
  || check_failed "python_executable found [$shim_found] behind a forwarding shim, not the interpreter"
[[ -x $real_python3 && $(head -c 2 -- "$real_python3") != '#!' ]] \
  || check_failed "the real python3 is [$real_python3], not an interpreter"
cat >"$root/bin/python3" <<EOF
#!/usr/bin/env bash
if [[ \${GW_FAKE_SCENARIO:-} == *clock-replace* && \${1:-} == -c && \${3:-} == clock ]]; then
  exec $(printf '%q' "$real_python3") $(printf '%q' "$fakepi") clock
fi
exec $(printf '%q' "$real_python3") "\$@"
EOF
# wc as a loaded machine runs it: with slow-wc, the size it prints is 200 ms old by the time it
# exits, as a fork that waits for a CPU leaves it. The recording's anchors must not read their size
# with it, or each would be 200 ms late. The 200 ms are on the Pi's clock, at the time scale.
real_wc=$(type -P wc)
cat >"$root/bin/wc" <<EOF
#!/usr/bin/env bash
out=\$($(printf '%q' "$real_wc") "\$@") || exit
[[ \${GW_FAKE_SCENARIO:-} == *slow-wc* ]] && sleep "\$(awk -v s="\${GHOST_WISPR_TIME_SCALE:-1}" 'BEGIN { print 0.2 * s }')"
printf '%s\n' "\$out"
EOF
# sudo as the Pi's ghost-wispr user has it: -n runs the command as root with no password. Unlike
# sudo, it keeps the environment, which holds each fake command's state.
cat >"$root/bin/sudo" <<'EOF'
#!/usr/bin/env bash
[[ ${1:-} == -n ]] || { printf 'sudo: a terminal is required to read the password\n' >&2; exit 1; }
shift
exec env GW_FAKE_ROOT=1 "$@"
EOF
# sync and mv log each call in the case's $GW_FAKE_STATE/fs.log, in the order they ran, which
# testdata/durable-writes reads for the order of pi-lib.sh's durable_rename (expect_restored). sync
# syncs nothing: the test's files need not reach a disk. mv is the real one.
cat >"$root/bin/sync" <<'EOF'
#!/usr/bin/env bash
[[ -z ${GW_FAKE_STATE:-} ]] || printf 'sync %s\n' "$*" >>"$GW_FAKE_STATE/fs.log"
EOF
# restore-env-fails (seal-env-restore-fails too): the second rename onto a .env, the restore's
# after the run's own, fails and moves nothing, as a full or read-only disk does.
cat >"$root/bin/mv" <<'EOF'
#!/usr/bin/env bash
[[ -z ${GW_FAKE_STATE:-} ]] || printf 'mv %s\n' "$*" >>"$GW_FAKE_STATE/fs.log"
if [[ -n ${GW_FAKE_STATE:-} && ( ,${GW_FAKE_SCENARIO:-}, == *,restore-env-fails,* || ,${GW_FAKE_SCENARIO:-}, == *,seal-env-restore-fails,* ) && ${!#} == */.env ]]; then
  printf '%s\n' "${!#}" >>"$GW_FAKE_STATE/env-renames"
  if (($(wc -l <"$GW_FAKE_STATE/env-renames") == 2)); then
    printf 'mv: cannot move to %s: No space left on device\n' "${!#}" >&2
    exit 1
  fi
fi
exec /bin/mv "$@"
EOF
chmod +x "$root/bin/"*
# The sigint case's sleep. The driver's first 0.1 s poll after its question has played, in the
# foreground (where Ctrl-C is not ignored), is a child that handles Ctrl-C itself and exits 0, as many
# programs do: it marks that it holds, then waits for SIGINT. Every other sleep is the real one. A
# driver whose wait goes on after its child handled the first Ctrl-C does not restore in time.
mkdir -p "$root/sigint-bin"
cat >"$root/sigint-bin/sleep" <<EOF
#!/usr/bin/env bash
if [[ \${1:-} == 0.1 && -e \$GW_FAKE_STATE/aplay-end.1 && ! -e \$GW_FAKE_STATE/sleep-held && \$(trap -p INT) != "trap -- '' SIGINT" ]]; then
  trap 'exit 0' INT
  printf '%s\n' "\$\$" >"\$GW_FAKE_STATE/sleep-held"
  for ((i = 0; i < 1200; i++)); do $(printf '%q' "$(type -P sleep)") 0.1 & wait "\$!"; done
  exit 0
fi
exec $(printf '%q' "$(type -P sleep)") "\$@"
EOF
chmod +x "$root/sigint-bin/sleep"

# The clips the cases play: WAV files of 300 ms of silence at 16 kHz, mono, each with a "gwfk" chunk
# of the words that name it for the fake aplay, which plays it for its WAV length; the driver reads
# that length too (play_clip). question-long is the question as long as a spoken one, 2.5 s, so that
# the follow-up step's fake voice can speak before it ends (follow-up-ack).
mkdir -p "$root/clips"
python3 - "$root/clips" <<'EOF'
import os
import struct
import sys


def write(name, words, ms=300):
    tag = words.encode()
    data = bytes(2 * 16000 * ms // 1000)
    body = (b"WAVE" + b"fmt " + struct.pack("<IHHIIHH", 16, 1, 1, 16000, 32000, 2, 16)
            + b"gwfk" + struct.pack("<I", len(tag)) + tag + (b"\0" if len(tag) % 2 else b"")
            + b"data" + struct.pack("<I", len(data)) + data)
    with open(os.path.join(sys.argv[1], name + ".wav"), "wb") as f:
        f.write(b"RIFF" + struct.pack("<I", len(body)) + body)


for name, words in (("question", "question"), ("go-ahead", "go-ahead"), ("second", "second"),
                    ("phrase", "phrase"), ("speech", "speech"),
                    ("write-file", "write-file"), ("write-notes", "write-notes"), ("write-ask", "write-ask"),
                    ("write-comment", "write-comment"), ("write-undo", "write-undo"), ("follow-up", "follow-up")):
    write(name, words)
write("question-long", "question", 2500)
EOF

# measure-echo's known texts: the speech the Jabra and the laptop play, and the text the two readers
# read; two lines of ten words each, every word in one of them alone and none in what the fake room
# says (person laptop with control-blind), so that a count of the words the fake transcript holds is
# exact. Its capitals and punctuation are the driver's to set aside.
printf '%s\n' 'Amber lanterns drift slowly, across quiet harbor water before dawn.' \
  'Copper kettles whistle softly inside narrow kitchens every winter morning.' >"$root/clips/echo.txt"
printf '%s\n' 'Seven purple gardeners planted tulips beside the crooked stone fence.' \
  'Bright yellow bicycles raced downhill past fourteen sleepy village cats.' >"$root/clips/read.txt"
# A reading text that shares a line with the known speech: the reading text's lines and the speech's
# first between them. Its 20 words that the speech does not hold are the readers' scored words.
printf '%s\n' 'Seven purple gardeners planted tulips beside the crooked stone fence.' \
  'Amber lanterns drift slowly, across quiet harbor water before dawn.' \
  'Bright yellow bicycles raced downhill past fourteen sleepy village cats.' >"$root/clips/read-overlap.txt"

# write_fake_binary FILE BUILD: the unit's binary at FILE, the release's (BUILD release) or the pull
# request's build (BUILD branch), the one fake that knows which it is (GW_FAKE_BUILD). It reads LED 2
# without starting Python: the driver must see both 500 ms phases even when process starts are slow
# on a loaded test machine. The phases are on the Pi's clock, at the time scale, in thousandths here
# (milli: 250 for 0.25).
write_fake_binary() {
  cat >"$1" <<EOF
#!/usr/bin/env bash
export GW_FAKE_BUILD=$2
if [[ \${1:-} == light-state && \${2:-} == --led && \${3:-} == 2 ]]; then
  printf '%s\n' "\$*" >>"\$GW_FAKE_STATE/binary.log"
  case \${GW_FAKE_SCENARIO:-} in
    *agent-light-unknown*) printf 'unknown\n'; exit 1 ;;
    *agent-light-slow*) sleep "\$(awk -v s="\${GHOST_WISPR_TIME_SCALE:-1}" 'BEGIN { print 0.75 * s }')"; printf 'red\n'; exit 0 ;;
    *agent-light-still*) printf 'red\n'; exit 0 ;;
  esac
  read -r uptime _ </proc/uptime
  seconds=\${uptime%%.*}
  centiseconds=\${uptime#*.}
  scale=\${GHOST_WISPR_TIME_SCALE:-1}.
  frac=\${scale#*.}
  frac=\${frac%.}000
  milli=\$((\${scale%%.*} * 1000 + 10#\${frac:0:3}))
  if (( (10#\$seconds * 100 + 10#\$centiseconds) * 1000 / milli % 100 < 50 )); then
    printf 'green\n'
  else
    printf 'off\n'
  fi
  exit 0
fi
exec python3 $(printf '%q' "$fakepi") binary "\$@"
EOF
  chmod +x "$1"
}

# new_case NAME [ENV [SCENARIO]]: a fake Pi for one case, paused with no session, its .env ENV (the
# original by default), mode 0640, its saved capture state 1 and its Envoy session id, with the
# service running: ghost-wispr.service, or for a case of branch_env ghost-wispr-branch.service, which
# runs in the case's SCENARIO, its world as the build sees it: the driver gives the build's binary
# that unit's environment alone, never its own. Prints its directory. The .env's mode is not the
# 0600 of the Pi's, nor that of a new file: a write that did not keep it shows (expect_restored).
# branch_env[NAME]: for a case on the pull request's build that branch-run.sh runs in the release's
# place, the file of the run's own settings (branch-run.sh --env), which its unit reads after the
# .env.
declare -A branch_env=()
# initial_saved[NAME]: the saved capture state a case starts with, 1 (closed) by default, or 2
# (listening). alt_config[NAME]: the content of deploy/alt.yaml, a second config beside ghost-wispr.yaml.
# no_envoy_session[NAME]: the case's database holds no voice_envoy_session_id, as a unit that never
# opened an Envoy session leaves it.
declare -A initial_saved=() alt_config=() no_envoy_session=()
new_case() {
  local dir="$root/$1" env=${2:-$original_env} name unit=ghost-wispr.service scenario=
  mkdir -p "$dir/state" "$dir/tmp" "$dir/deploy" "$dir/asound/card3/pcm0p/sub0" "$dir/run/ghost-wispr-branch"
  printf '%s' "$env" >"$dir/deploy/.env"
  chmod 0640 "$dir/deploy/.env"
  cp -- "$dir/deploy/.env" "$dir/env.original"
  printf '%s' "$config_yaml" >"$dir/deploy/ghost-wispr.yaml"
  [[ -z ${alt_config[$1]+set} ]] || printf '%s' "${alt_config[$1]}" >"$dir/deploy/alt.yaml"
  write_fake_binary "$dir/deploy/ghost-wispr" release
  write_fake_binary "$dir/run/ghost-wispr-branch/ghost-wispr" branch
  printf ' 2 [Loopback       ]: Loopback - Loopback\n                      Loopback 1\n 3 [J75            ]: USB-Audio - Jabra Speak2 75\n                      Jabra Speak2 75 at usb-1\n' >"$dir/asound/cards"
  printf 'access: RW_INTERLEAVED\nformat: S16_LE\nchannels: 2\nrate: 48000 (48000/1)\nperiod_size: 480\nbuffer_size: 1920\n' \
    >"$dir/asound/card3/pcm0p/sub0/hw_params"
  printf 'closed\n' >"$dir/asound/card3/pcm0p/sub0/status"
  for name in question question-long go-ahead second phrase speech follow-up; do
    cp -- "$root/clips/$name.wav" "$dir/$name.wav"
  done
  cp -- "$root/clips/echo.txt" "$root/clips/read.txt" "$root/clips/read-overlap.txt" "$dir/"
  for name in write-file write-notes write-ask write-comment write-undo; do
    cp -- "$root/clips/$name.wav" "$dir/$name.wav"
  done
  cat >"$dir/writes.json" <<'JSON'
{"file":{"clip":"write-file.wav","title":"Voice acceptance paper bridge","text":"paper bridge marker"},
 "notes":{"clip":"write-notes.wav","text":"meeting summary marker"},
 "ask":{"clip":"write-ask.wav","text":"ask marker","asked_of":"reader@example.invalid"},
 "comment":{"clip":"write-comment.wav","text":"comment marker"},
 "undo":{"clip":"write-undo.wav"}}
JSON
  if [[ $1 == write-case-unicode ]]; then
    jq '.file.text = "strasse"' "$dir/writes.json" >"$dir/writes-unicode.json"
    mv -- "$dir/writes-unicode.json" "$dir/writes.json"
  fi
  # The agent-join and seal-retry steps sign in to Drive as the Pi to delete a meeting's folder: the
  # unit's credentials, the certificate config they name, and the device certificate the run made
  # once (device_certificate), as deploy/pi/provision.sh writes them on the Pi.
  if [[ ${3:-} == *agent-join* || ${3:-} == *seal-retry* ]]; then
    jq -n --arg config "$dir/deploy/certificate_config.json" '{type: "external_account",
      audience: "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/ghost-wispr/providers/ghost-wispr",
      subject_token_type: "urn:ietf:params:oauth:token-type:mtls", token_url: "https://sts.example/v1/token",
      service_account_impersonation_url: "https://iam.example/v1/projects/-/serviceAccounts/ghost-wispr@example.invalid:generateAccessToken",
      credential_source: {certificate: {certificate_config_location: $config}}}' >"$dir/deploy/google-credentials.json"
    jq -n --arg certificate "$root/bin/device.crt" --arg key "$root/bin/device.key" \
      '{cert_configs: {workload: {cert_path: $certificate, key_path: $key}}}' >"$dir/deploy/certificate_config.json"
  fi
  # seal-retry: the unit's roster of joined agents (joined_agents, with the columns
  # internal/storage/sqlite.go makes), whose join ends the step's hold refuses, and its sessions
  # table, with the columns the step reads the unit's automatic refinement retries from (seal_db
  # retries): empty but for seal-stale-pending's rows, which owe no retry the unit's start takes,
  # and seal-retry-claimed's retry under way. seal-no-roster is a release without either.
  local roster=
  [[ ${3:-} != *seal-retry* || ${3:-} == *seal-no-roster* ]] || roster=1
  python3 -c 'import sqlite3, sys
connection = sqlite3.connect(sys.argv[1])
connection.execute("PRAGMA journal_mode=WAL")
connection.execute("CREATE TABLE app_state (key TEXT PRIMARY KEY, value TEXT NOT NULL)")
connection.execute("INSERT INTO app_state(key, value) VALUES(?, ?)", ("capture_paused", sys.argv[2]))
if not sys.argv[3]:
    connection.execute("INSERT INTO app_state(key, value) VALUES(?, ?)", ("voice_envoy_session_id", "pi-session-1"))
if sys.argv[4]:
    connection.execute("CREATE TABLE joined_agents (id INTEGER PRIMARY KEY, agent TEXT NOT NULL, title TEXT NOT NULL DEFAULT \x27\x27, session_id TEXT NOT NULL DEFAULT \x27\x27, joined_at TEXT NOT NULL, left_at TEXT, leave_reason TEXT NOT NULL DEFAULT \x27\x27, flight INTEGER NOT NULL DEFAULT 0, flight_since_ms INTEGER NOT NULL DEFAULT 0, flight_to_ms INTEGER NOT NULL DEFAULT 0, flight_lines INTEGER NOT NULL DEFAULT 0, flight_ended INTEGER NOT NULL DEFAULT 0)")
    connection.execute("CREATE TABLE sessions (id TEXT PRIMARY KEY, status TEXT NOT NULL DEFAULT \x27ended\x27, test_session INTEGER NOT NULL DEFAULT 0, refinement_status TEXT NOT NULL DEFAULT \x27pending\x27, refinement_resume TEXT NOT NULL DEFAULT \x27\x27, deletion_generation INTEGER NOT NULL DEFAULT 0, refinement_resume_generation INTEGER NOT NULL DEFAULT 0)")
    scenario = sys.argv[5].split(",")
    rows = []
    if "seal-stale-pending" in scenario:
        rows += [("stale-mark", 0, "completed", "pending"), ("test-2", 1, "pending", "attempted")]
    if "seal-retry-claimed" in scenario:
        rows += [("earlier-1", 0, "failed", "attempted")]
    connection.executemany("INSERT INTO sessions(id, test_session, refinement_status, refinement_resume) VALUES(?, ?, ?, ?)", rows)
connection.commit()' "$dir/ghost-wispr.db" "${initial_saved[$1]:-1}" "${no_envoy_session[$1]:-}" "$roster" "${3:-}"
  if [[ -n ${branch_env[$1]+set} ]]; then
    printf '%s\n' "${branch_env[$1]}" >"$dir/state/branch.env"
    unit=ghost-wispr-branch.service scenario=${3:-}
  fi
  GW_FAKE_STATE="$dir/state" GW_FAKE_DB="$dir/ghost-wispr.db" GW_FAKE_TEST_PID=$$ GW_FAKE_SCENARIO="$scenario" GHOST_WISPR_DEPLOY_DIR="$dir/deploy" PATH="$root/bin:$PATH" \
    GHOST_WISPR_TIME_SCALE="$(scale_of "$1")" "$root/bin/systemctl" --user start "$unit" || printf 'the fake service did not start\n' >"$dir/setup-error"
  printf '%s\n' "$dir"
}

# uuid-empty-line's source of random UUIDs: one line with nothing on it. read takes the line and
# returns 0 with no id, where a file of no bytes makes read itself fail; so only the driver's check
# of what it read finds that there is no id.
printf '\n' >"$root/empty-line-uuid"

# driver_env DIR SCENARIO: the environment the driver runs in for that case.
driver_env() {
  local path="$root/bin:$PATH"
  printf '%s\n' "PATH=$path" "GW_FAKE_STATE=$1/state" "GW_FAKE_DB=$1/ghost-wispr.db" "GW_FAKE_TEST_PID=$$" \
    "GW_FAKE_SCENARIO=$2" "GHOST_WISPR_DEPLOY_DIR=$1/deploy" "GHOST_WISPR_ASOUND_ROOT=$1/asound" "TMPDIR=$1/tmp" \
    "GHOST_WISPR_TIME_SCALE=$(scale_of "${1##*/}")"
  [[ $2 != *asound* ]] || printf '%s\n' "GW_FAKE_ASOUND=$1/asound"
  # locale-de: the driver runs in a German locale, whose arecord prints its overrun in German.
  [[ $2 != *locale-de* ]] || printf '%s\n' "LC_ALL=" "LC_MESSAGES=" "LANG=de_DE.utf8" "LANGUAGE=de"
  # uuid-unreadable: the driver's source of random UUIDs is a path that does not exist.
  [[ $2 != *uuid-unreadable* ]] || printf '%s\n' "GHOST_WISPR_UUID_SOURCE=$1/state/no-uuid"
  # uuid-empty-line: it is a file of one empty line.
  [[ $2 != *uuid-empty-line* ]] || printf '%s\n' "GHOST_WISPR_UUID_SOURCE=$root/empty-line-uuid"
  # caller-token: the driver itself holds the Pi's token, which the unit's environment may not: a
  # binary the driver runs as the unit must not see it (Sol's review of #245 at cc5b4777).
  [[ $2 != *caller-token* ]] || printf '%s\n' 'GHOST_WISPR_DISPATCH_TOKEN=good-token'
  # caller-proxy: the driver's own shell sends HTTP, HTTPS and telnet through a proxy that refuses,
  # which the unit's environment does not (Sol's reviews of #245 at cb9c9ef7 and 05ea9cb3).
  # It clears NO_PROXY and no_proxy itself, so that the runner's own (such as NO_PROXY=*) cannot exempt
  # the requests from these proxies and make the case pass whatever the driver does (Sol's review of
  # #245 at e9ae38f9).
  [[ $2 != *caller-proxy* ]] || printf '%s\n' 'HTTPS_PROXY=http://127.0.0.1:1' 'https_proxy=http://127.0.0.1:1' \
    'http_proxy=http://127.0.0.1:1' 'ALL_PROXY=http://127.0.0.1:1' 'telnet_proxy=http://127.0.0.1:1' 'TELNET_PROXY=http://127.0.0.1:1' \
    'NO_PROXY=' 'no_proxy='
}

# pi_pace NAME SCENARIO ARGS...: set case_scale[NAME] to 1, the Pi's pace, unless every check of the
# case keeps 1 s or more of REAL margin at 0.25. A gap the fake or the driver sets is virtual: at 0.25
# it lasts a quarter of its virtual length in real time, while what a loaded machine adds is real and
# does not shrink: a process's start or exit (aplay's, around the clip a check is timed from), the
# driver's own polling work inside a window, and a fake that is held back (the capture's write, the
# sampler's first read). So a margin of M virtual ms leaves M/4 real ms at 0.25. The steps whose
# checks leave less, with the gaps that set it (virtual, then real at 0.25):
# - exchange (no --step) and its early-ack cases: the speech 700 ms after the question against the
#   3000 ms bound, 2300 ms (575 real); slow-speech's against 300 ms, 400 ms (100 real);
#   slow-first-answer's 3500 ms against 3000 ms, 500 ms (125 real).
# - wake-sound: the wake sound about 120 ms after wake_heard against the 300 ms median, 180 ms
#   (45 real) of a fake arecord held back before the sampler reads it.
# - ask-agent: the words 1.3 s after the go-ahead, which must read after its end, 1300 ms (325 real);
#   and its rig recording must not start before the sampler knows arecord's process, a race of the
#   fake's first write against the driver's pid file: Sol's 4-CPU run of #296 at d13350a5 read
#   agent-speech-tail's "recording continuity was not established".
# - follow-up: each answer 800 ms after the clip it answers ends (FOLLOW_ONSET_MS), placed after
#   aplay's return, 800 ms (200 real): Sol's 4-CPU run of #296 at f4357229 read UNKNOWN in
#   follow-up-pass, -ack and -early-ack.
# - playback-cancel: the capture's 61 ms bound on how long a sample waits unwritten (15 real). At
#   0.25, 16 of its cases overran and fell back to first_audio and 12 were decided by the chime path;
#   at 1 on CI only the 4 built to fell back and 20 were decided by it (2026-12-16).
# - agent-join: its one bound on its own pace, half the unit's 60 s interval from A's pointer to A's
#   LEAVE (accept-voice.sh, step_agent_join), holds the step's own work between them, 30000 ms (7500
#   real). The pointer comes as the person's reading is stored, since the fake's round, as the
#   unit's, answers new lines at once; the step then ends its ask, polls A's log, drains A and B and
#   sends the LEAVE: about ten process starts (jq, sleep, subshells). Their cost is real and does
#   not shrink with the scale: in one window at a load1 of about 60, the span took 3.75 to 9 s real
#   at 0.25 and 4 to 11 s at 1; at 0.25 join-leave-stops-all, join-sorted-address and
#   join-drive-late read UNKNOWN there, and join-round-at-press at a load1 of 88 (2027-01-01). On
#   that machine one jq start took 0.4 s at the median (2027-01-02). At 1 those 30 s are real, as
#   are its 60 s event timeouts and its 90 s windows for each pointer.
# The steps left at 0.25 check states, CPU shares, transcripts, reads and refusals, with no gap of the
# fake's against a bound under 4 s virtual: states waits 10 s for each state (2.5 s real) and polls
# every 0.2 s; write-acts waits its --answer-timeout, 20 s (5 s real), for each write's row, which the
# fake settles 400 ms after the clip; listener-cpu compares CPU time with the real time of its window.
# measure-echo and reach time nothing against the fake's clock. In measure-echo, a session that ends
# 1.5 s after the pause (slow-session-end, echo-listening) must be read while it still ends, 375 real
# ms at 0.25, which a slow read outlasts: Sol's run at f4357229 failed it, so it runs at 1 too, as
# does write-acts's audit-keep-slow, whose session ends the same way. So does a case whose
# --event-timeout is under 4 s, since each of the driver's waits for the fake has that long:
# listener-cpu-slow's 3 s is 750 real ms at 0.25.
pi_pace() {
  local name=$1 scenario=",$2,"
  shift 2
  case " $* " in
    *" --step states "* | *" --step listener-cpu "* | *" --step measure-echo "* | *" --step reach "* | \
      *" --step write-acts "*) ;;
    *) case_scale[$name]=1 ;;
  esac
  [[ $scenario != *,slow-session-end,* ]] || case_scale[$name]=1
  [[ " $* " != *" --event-timeout "[0-3]" "* ]] || case_scale[$name]=1
  # seal-others-stuck and seal-stale-pending run at the test's time scale: the step's wait on the
  # unit's other meetings lasts its 900 s at most, which seal-others-stuck waits whole, as does a
  # break of seal-stale-pending's that waits for a meeting that never refines.
  case $scenario in
    *,seal-others-stuck,* | *,seal-stale-pending,*) unset 'case_scale[$name]' ;;
  esac
}

# launch NAME SCENARIO STDIN [ENV] -- ARGS...: make the case and run the driver in the background, or
# the case's own copy of it (case_driver); an argument @FILE names FILE in the case's directory. Its
# output goes to DIR/out and its exit status to DIR/rc.
declare -A case_driver=()
launch() {
  local name=$1 scenario=$2 input=$3 env=$original_env arg args=() vars=()
  shift 3
  if [[ $1 != -- ]]; then
    env=$1
    shift
  fi
  shift
  launched=$((launched + 1))
  if [[ -n $list_cases ]]; then
    printf '%s\n' "$name"
    return
  fi
  if [[ " $* " != *" --step "* && " $* " == *" --question "* && " $* " != *" --go-ahead "* && " $* " != *" --second-question "* ]]; then
    set -- "$@" --second-question @second.wav
    scenario="$scenario,delivery,live-render"
  fi
  while (($(jobs -rp | wc -l) >= max_jobs)); do wait -n; done
  (
    started=$(date +%s%3N)
    pi_pace "$name" "$scenario" "$@"
    dir=$(new_case "$name" "$env" "$scenario")
    for arg in "$@"; do
      if [[ $arg == @* ]]; then args+=("$dir/${arg#@}"); else args+=("$arg"); fi
    done
    mapfile -t vars < <(driver_env "$dir" "$scenario")
    fast_pid=
    if [[ $scenario == *vendor-close* ]]; then
      mkfifo "$dir/state/vendor-fast-ready"
      exec 9<>"$dir/state/vendor-fast-ready"
      env "${vars[@]}" python3 "$fakepi" vendor-fast-server >"$dir/vendor-fast.log" 2>&1 &
      fast_pid=$!
      if ! IFS= read -r -t 30 _ <&9; then
        kill "$fast_pid" 2>/dev/null
        wait "$fast_pid" 2>/dev/null
        printf 'vendor fake did not start; see %s\n' "$dir/vendor-fast.log" >"$dir/out"
        printf '1\n' >"$dir/rc"
        exit 0
      fi
      exec 9>&-
    fi
    if [[ -n $input ]]; then
      printf '%s\n' "$input" | env "${vars[@]}" bash "${case_driver[$name]:-$driver}" "${args[@]}" >"$dir/out" 2>&1
    else
      env "${vars[@]}" bash "${case_driver[$name]:-$driver}" "${args[@]}" </dev/null >"$dir/out" 2>&1
    fi
    rc=$?
    if [[ -n $fast_pid ]]; then
      kill "$fast_pid" 2>/dev/null
      wait "$fast_pid" 2>/dev/null
    fi
    printf '%s\n' "$rc" >"$dir/rc"
    record_time "$name" "$started" "$rc"
  ) &
}

# launch_person NAME SCENARIO [ENV] -- ARGS...: launch, with a person at the Pi: a loop reads the
# driver's PERSON: lines as it prints them and answers each on its stdin, pressing the fake Pi's
# buttons as asked, saying what its Jabra ring shows, playing the known speech from a laptop, and
# reading the reading text with a second reader. It runs the case's own driver (case_driver) where
# it has one, as launch does.
launch_person() {
  local name=$1 scenario=$2 env=$original_env arg args=() vars=()
  shift 2
  if [[ $1 != -- ]]; then
    env=$1
    shift
  fi
  shift
  launched=$((launched + 1))
  if [[ -n $list_cases ]]; then
    printf '%s\n' "$name"
    return
  fi
  while (($(jobs -rp | wc -l) >= max_jobs)); do wait -n; done
  (
    started=$(date +%s%3N)
    pi_pace "$name" "$scenario" "$@"
    dir=$(new_case "$name" "$env" "$scenario")
    for arg in "$@"; do
      if [[ $arg == @* ]]; then args+=("$dir/${arg#@}"); else args+=("$arg"); fi
    done
    mapfile -t vars < <(driver_env "$dir" "$scenario")
    mkfifo "$dir/person"
    (
      env "${vars[@]}" bash "${case_driver[$name]:-$driver}" "${args[@]}" <"$dir/person" >"$dir/out" 2>&1
      printf '%s\n' "$?" >"$dir/rc"
    ) &
    driver_pid=$!
    exec 9>"$dir/person"
    fake=(env GW_FAKE_STATE="$dir/state" GW_FAKE_DB="$dir/ghost-wispr.db" GW_FAKE_SCENARIO="$scenario" GW_FAKE_TEST_PID=$$ GHOST_WISPR_DEPLOY_DIR="$dir/deploy" PATH="$root/bin:$PATH" GHOST_WISPR_TIME_SCALE="$(scale_of "$name")" python3 "$fakepi" person)
    tail -n +1 -F --pid="$driver_pid" "$dir/out" 2>/dev/null | while IFS= read -r line; do
      case $line in
        'PERSON: Press the Jabra mute button'*) "${fake[@]}" press-jabra && printf 'done\n' >&9 ;;
        'PERSON: Press the power button'*) "${fake[@]}" press-power && printf 'done\n' >&9 ;;
        'PERSON: Does the Jabra'*)
          # ring-release: at the first ring question, the build's unit ends and the release starts in
          # its place; the person's answer, maybe, ends the step, whose exit then finds the release.
          if [[ $scenario == *cleanup-status-release* && ! -e $dir/state/replace-at-status ]]; then
            # cleanup-status-release: the answer, maybe, ends the step; its exit's first read of
            # /api/status then finds the release in the build's place.
            printf 'armed\n' >"$dir/state/replace-at-status"
            printf 'maybe\n' >&9
          elif [[ $scenario == *ring-release* && ! -e $dir/state/ring-released ]]; then
            : >"$dir/state/ring-released"
            "${fake[@]}" release-again
            printf 'maybe\n' >&9
          else
            "${fake[@]}" ring >&9
          fi
          ;;
        'PERSON: Play the known speech'*) "${fake[@]}" laptop "$dir/echo.txt" && printf 'done\n' >&9 ;;
        'PERSON: Read the reading text'*)
          # term-readers: instead of reading, the person stops the driver with SIGTERM, as a
          # terminal closing or a kill does: the driver and its subshells, whose command lines name
          # this case's reading text. (SIGINT cannot reach a driver this test starts in the
          # background, which bash starts with SIGINT ignored.)
          if [[ $scenario == *term-readers* ]]; then
            pkill -TERM -f -- "--read-text $dir/read.txt"
          else
            "${fake[@]}" read "$dir/read.txt" && printf 'done\n' >&9
          fi
          ;;
        'PERSON: '*) printf 'yes\n' >&9 ;;
      esac
    done
    exec 9>&-
    wait "$driver_pid"
    record_time "$name" "$started" "$(cat "$dir/rc" 2>/dev/null)"
  ) &
}

saved_row() {
  python3 -c 'import sqlite3, sys
row = sqlite3.connect(sys.argv[1]).execute("SELECT value FROM app_state WHERE key = ?", ("capture_paused",)).fetchone()
print("missing" if row is None else row[0])' "$1/ghost-wispr.db"
}

# expect_rc NAME STATUS...: the case's driver exited with one of the STATUSes. When it did not, the
# message also gives the fake's stops.log, each stop request and apply with the speech's own times,
# so that a timing verdict that went wrong shows when each happened.
expect_rc() {
  local name=$1 got stops='' want
  shift
  got=$(cat "$root/$name/rc" 2>/dev/null)
  [[ -s $root/$name/state/stops.log ]] && stops=" the fake's stops: $(tr '\n' '|' <"$root/$name/state/stops.log");"
  for want in "$@"; do
    [[ $got == "$want" ]] && return
  done
  check_failed "$name: exit status ${got:-none}, want $(printf '%s or ' "$@" | sed 's/ or $//');$stops output: $(tr '\n' '|' <"$root/$name/out")"
}

expect_line() {
  grep -Fq -- "$2" "$root/$1/out" || check_failed "$1: no line holds \"$2\"; output: $(tr '\n' '|' <"$root/$1/out")"
}

# expect_either_line NAME A B: a line of NAME's output holds A or B.
expect_either_line() {
  grep -Fq -e "$2" -e "$3" -- "$root/$1/out" \
    || check_failed "$1: no line holds \"$2\" or \"$3\"; output: $(tr '\n' '|' <"$root/$1/out")"
}

expect_no_line() {
  if grep -Fq -- "$2" "$root/$1/out"; then
    check_failed "$1: a line holds \"$2\""
  fi
}

# expect_exact_line NAME LINE: a line of NAME's output is LINE, whole.
expect_exact_line() {
  grep -Fqx -- "$2" "$root/$1/out" || check_failed "$1: no line is \"$2\"; output: $(tr '\n' '|' <"$root/$1/out")"
}

# expect_builds NAME BUILD MARK: the driver ran the unit's binary at least once in NAME, and every run
# was BUILD's binary (release or branch) with its environment marked MARK in the fake's builds.log:
# unit-settings when it held every setting of the branch unit's own (branch-run.sh --env), - in a
# case with no branch unit. The fast LED 2 read of ask-agent logs no build. A log with no line shows
# no binary at all, so it fails.
expect_builds() {
  local log="$root/$1/state/builds.log" others
  if [[ ! -s $log ]]; then
    check_failed "$1: the driver ran no binary of the unit, so which binary it runs is not shown"
    return
  fi
  others=$(grep -v -- "^$2 $3 " "$log")
  [[ -z $others ]] || check_failed "$1: the driver ran a binary other than the $2 build with $3: $(tr '\n' '|' <<<"$others")"
}

# expect_restored NAME: the .env is byte for byte the original, in its mode, the saved capture state
# is 1, and the service runs again, paused, with the original .env. Each .env the driver wrote went
# in place by pi-lib.sh's durable_rename (testdata/durable-writes reads the fake sync's and mv's log),
# the restore's last: a power cut leaves the old .env or the whole new one, never an empty one.
expect_restored() {
  local dir="$root/$1" starts result last
  cmp -s -- "$dir/env.original" "$dir/deploy/.env" || check_failed "$1: .env is not byte for byte the original"
  [[ $(stat -c %a -- "$dir/deploy/.env") == 640 ]] || check_failed "$1: .env has mode $(stat -c %a -- "$dir/deploy/.env"), not its 640"
  result=$("$repo_root/deploy/pi/testdata/durable-writes" "$dir/state/fs.log" "$dir/deploy" 2>&1) \
    || check_failed "$1: the driver wrote .env otherwise than by durable_rename: $result"
  last=$(awk -v deploy="$dir/deploy/" '$1 == "mv" && index($NF, deploy) == 1 { last = $NF } END { print last }' "$dir/state/fs.log" 2>/dev/null)
  [[ $last == "$dir/deploy/.env" ]] || check_failed "$1: the restore's last rename into the deploy directory was onto ${last:-nothing}, not .env"
  [[ $(saved_row "$dir") == 1 ]] || check_failed "$1: the saved capture state is $(saved_row "$dir"), want 1"
  GW_FAKE_STATE="$dir/state" "$root/bin/systemctl" --user is-active ghost-wispr.service >/dev/null 2>&1 \
    || check_failed "$1: the service is not running after the restore"
  [[ $(cat "$dir/state/paused" 2>/dev/null) == 1 ]] || check_failed "$1: the service did not start paused after the restore"
  starts=$(cat "$dir/state/starts" 2>/dev/null)
  cmp -s -- "$dir/env.original" "$dir/state/started-env.${starts:-0}" \
    || check_failed "$1: the service's last start did not read the original .env"
}

# expect_units_kept NAME: the driver started, stopped and restarted no unit and wrote no .env: after
# the case's own start of its unit, the fake systemctl logged reads alone (show, is-active), of any
# unit; .env is byte for byte the original; and nothing was renamed into the deploy directory.
expect_units_kept() {
  local dir="$root/$1" changes
  cmp -s -- "$dir/env.original" "$dir/deploy/.env" || check_failed "$1: the step changed .env"
  changes=$(tail -n +2 "$dir/state/systemctl.log" | grep -Ev '^(show|is-active)( |$)')
  [[ $(head -n 1 "$dir/state/systemctl.log") == start* && -z $changes ]] \
    || check_failed "$1: the step stopped, started or restarted a unit: $(tr '\n' ' ' <"$dir/state/systemctl.log")"
  if grep -Fq -- "$dir/deploy" "$dir/state/fs.log" 2>/dev/null; then
    check_failed "$1: the step wrote into the deploy directory: $(grep -F -- "$dir/deploy" "$dir/state/fs.log" | tr '\n' ' ')"
  fi
}

# expect_nothing_sent NAME: the driver sent no POST and played nothing into the loopback.
expect_nothing_sent() {
  local dir="$root/$1"
  if grep -q '^POST ' "$dir/state/curl.log" 2>/dev/null; then
    check_failed "$1: the step sent $(grep '^POST ' "$dir/state/curl.log" | tr '\n' ' ')"
  fi
  [[ ! -e $dir/state/aplays ]] || check_failed "$1: the step injected audio"
}

# expect_untouched NAME: the step changed nothing: the .env, the saved state and the units are as
# they were, and the driver sent no POST and played nothing.
expect_untouched() {
  expect_units_kept "$1"
  expect_nothing_sent "$1"
  [[ $(saved_row "$root/$1") == 1 ]] || check_failed "$1: the saved capture state is $(saved_row "$root/$1"), want 1"
}

# expect_only_unit NAME: after the case's own start, every systemctl call of the driver named
# ghost-wispr-branch.service: none fell back to ghost-wispr.service, whose calls the log holds as
# their verb alone.
expect_only_unit() {
  local others
  others=$(tail -n +2 "$root/$1/state/systemctl.log" | grep -v ' ghost-wispr-branch\.service$')
  [[ -z $others ]] || check_failed "$1: the driver called systemctl for ghost-wispr.service: $(tr '\n' ' ' <<<"$others")"
}

# expect_attached_restore NAME: a --unit case's exit put capture back through the API alone. The
# driver says capture, its saved state, the .env and the unit's process are as it found them, and
# the fake agrees: capture closed and saved 1, the .env the original, and no unit started, stopped
# or restarted after the case's own start, each call naming ghost-wispr-branch.service.
expect_attached_restore() {
  local dir="$root/$1"
  expect_line "$1" 'PASS: restore: capture is paused again, as the step found it (/api/status capture_state), with the saved state 1 (capture_paused in '
  expect_line "$1" 'PASS: restore: .env is byte for byte as the step found it (sha256sum): '
  expect_line "$1" 'PASS: restore: ghost-wispr-branch.service ran as process '
  expect_units_kept "$1"
  expect_only_unit "$1"
  # No copy of the .env was made, so none is kept.
  expect_no_line "$1" 'the saved copy of'
  [[ $(saved_row "$dir") == 1 ]] || check_failed "$1: the saved capture state is $(saved_row "$dir"), want 1"
  [[ $(cat "$dir/state/paused" 2>/dev/null) == 1 && $(cat "$dir/state/level" 2>/dev/null) == closed ]] \
    || check_failed "$1: capture is not closed after the exit, as the step found it"
}

expect_no_leftovers() {
  local left
  left=$(find "$root/$1/tmp" -mindepth 1 -maxdepth 1 2>/dev/null)
  [[ -z $left ]] || check_failed "$1: the driver left files behind: $left"
}

# measured NAME PATTERN: the first number of milliseconds after PATTERN in a PASS or FAIL line.
measured() {
  sed -n "s/^\(PASS\|FAIL\): $2 \(-\{0,1\}[0-9][0-9]*\) ms.*/\2/p" "$root/$1/out" | head -n 1
}

# wake_lag NAME: the milliseconds after the timing log's wake_heard that the exchange step read
# voice_wake, from its NOTE line.
wake_lag() {
  sed -n "s/^NOTE: voice_wake came \(-\{0,1\}[0-9][0-9]*\) ms after the timing log's wake_heard.*/\1/p" "$root/$1/out" | head -n 1
}

# true_fact_median NAME: by the fake's own clock, the nearest-rank median, over the questions the
# fake answered (questions.log), of the time from each question clip's true end to when its first
# fact truly reached the microphone: the fact_audio time, plus the speaker's queue that the fake's
# sound starts after its first frame (the sound's start less first_audio). Empty with no question.
true_fact_median() {
  python3 - "$root/$1/state" <<'EOF'
import json, math, os, sys
state = sys.argv[1]
items = [json.loads(line) for line in open(os.path.join(state, "timeline.jsonl")) if line.strip()]


def first(kind, tag, key, event=None):
    for item in items:
        if item.get("kind") == kind and item.get("tag") == tag and event in (None, item.get("event")):
            return item[key]
    return None


truths = []
for line in open(os.path.join(state, "questions.log")):
    tag, _, end = line.split()
    first_audio, fact = first("timing", tag, "due", "first_audio"), first("timing", tag, "due", "fact_audio")
    sound = first("sound", tag, "start")
    if None not in (first_audio, fact, sound):
        truths.append(fact + sound - first_audio - int(end))
truths.sort()
print(truths[math.ceil(len(truths) / 2) - 1] if truths else "")
EOF
}

# expect_holds NAME PATTERN TRUTH: the PASS line after PATTERN gives an interval, its first number
# (the late bound) and the one after "no earlier than" or "no less than" (the early bound), that
# holds TRUTH, the fake's own time for what it measured. A driver's interval may be as wide as its
# clips' timing allows; it must never leave out the truth.
expect_holds() {
  local got low high
  got=$(sed -n "s/^PASS: $2 \(-\{0,1\}[0-9][0-9]*\) ms.*(no \(earlier\|less\) than \(-\{0,1\}[0-9][0-9]*\) ms).*/\3 \1/p" "$root/$1/out" | head -n 1)
  read -r low high <<<"$got"
  if [[ -z $low || -z $high || -z $3 ]]; then
    check_failed "$1: no interval in a line \"PASS: $2\", or no true time from the fake (interval '$got', truth '$3'); output: $(tr '\n' '|' <"$root/$1/out")"
  elif ((low > $3 || $3 > high)); then
    check_failed "$1: $2: the driver's interval, $low to $high ms, leaves out the fake's true $3 ms"
  fi
}

# floor_decided NAME: whether the anchors' bound timed the case NAME. A fake arecord that a loaded
# machine holds back longer than a sample may wait unwritten (FAKE_RESIDENCY_MS) reports an
# overrun, as a real one would, and the driver then takes the case's early bounds from the start
# alone, so the case is its start-only case: only where the fake truly overran and the driver named
# it (fake_overran), as a driver naming an overrun the fake never had would turn a floor case into a
# fallback. floor_cases counts the cases the bound did time: a run in which it timed none tested none
# of it, and fails at the end.
floor_cases=0 floor_seen=0
floor_decided() {
  floor_seen=$((floor_seen + 1))
  if fake_overran "$1"; then
    printf 'NOTE: %s: the fake arecord was held back past its buffer and reported an overrun, so the case read the start-only bounds\n' "$1"
    return 1
  fi
  if unwatched_agreed "$1"; then
    printf 'NOTE: %s: the driver gave arecord'"'"'s process to the sampler after its first samples, so the case read the start-only bounds\n' "$1"
    return 1
  fi
  floor_cases=$((floor_cases + 1))
}

# The driver's NOTE for a recording whose first samples landed before the sampler knew arecord's
# process: on a loaded machine the driver can give it late (c28 of #156), so the capture
# substream's state could not show it ran on, and the early bounds come from the start alone.
readonly unwatched_note="NOTE: recording: arecord wrote its first samples before the sampler knew its process"

# unwatched_evidence NAME: the fake's account (pid-at-first-sample) of the driver's pid file as the
# first sample of each of NAME's recordings landed: absent when every recording logged it absent,
# unreadable when one could not tell, present when one found it there, and none when none logged.
unwatched_evidence() {
  local log=$root/$1/state/pid-at-first-sample
  if [[ ! -s $log ]]; then
    printf 'none\n'
  elif grep -qx unreadable "$log"; then
    printf 'unreadable\n'
  elif grep -qx present "$log"; then
    printf 'present\n'
  else
    printf 'absent\n'
  fi
}

# unwatched_agreed NAME: whether the driver named UNWATCHED in NAME and the fake agrees, on a clean
# absent: its own log says the driver's pid file for every recording of the case was not there as
# its first sample landed. Only then may the case fall back as after an overrun. The driver naming
# it otherwise fails, a pid file found there or one the fake could not stat (Sol's review of #162 at
# 494ba440: under arecord-lock-start's lock a check for the file read as absent): the sampler may
# have had the pid before any sample, so a wrong UNWATCHED would turn a strict case into a fallback.
unwatched_agreed() {
  grep -Fq "$unwatched_note" "$root/$1/out" || return 1
  local evidence
  evidence=$(unwatched_evidence "$1")
  if [[ $evidence != absent ]]; then
    check_failed "$1: the driver said arecord wrote its first samples before the sampler knew its process, but the fake's account of the pid file as its first sample landed is $evidence ($(tr '\n' ';' <"$root/$1/state/pid-at-first-sample" 2>/dev/null))"
    return 1
  fi
}

# The driver's NOTE for a stop whose next answer it times against its chime, as a whole line.
readonly chime_note_re='^NOTE: playback-cancel stop [0-9]+: the next answer is timed against its chime in the same recording$'

# expect_timed_against_chime NAME: the case's answers were timed against their chimes in the same
# recording (the driver's NOTE, whole), and none against first_audio, the threshold whose window the
# recording's early bounds can cover on a loaded machine (#146's h3 and #149's g1 read UNKNOWN there).
expect_timed_against_chime() {
  grep -Eq -- "$chime_note_re" "$root/$1/out" \
    || check_failed "$1: no line is the driver's NOTE that a next answer is timed against its chime; output: $(tr '\n' '|' <"$root/$1/out")"
  expect_no_line "$1" "so a sound after its chime is timed against the answer's first_audio"
  expect_no_line "$1" "from the next answer's first audio, after the chime"
}

# chime_case NAME, then chime_counted NAME: a chime case's own assertions open their chime-relative
# checks with chime_case, which is true when the fake did not overrun (capture_unbroken), and close
# them with chime_counted. chime_counted counts NAME (chime_cases) only when none of those checks
# failed and NAME's output holds the driver's NOTE, whole; a case whose checks passed with no NOTE
# fails. Nothing else counts, and no output is scanned for it: a case that prints the NOTE but whose
# assertions check no chime verdict (cancel-underrun, which FAILs on its underrun) must not stand
# for the chime path (Sol's reviews of #156 at 21b41d02 and 428ab1a8). A run that counts none fails
# (at the end), saying whether every chime case overran (the load) or one that did not still did not
# count (a defect). chime_overran and chime_uncounted name those cases.
chime_cases=0
chime_failures=0
chime_overran=()
chime_uncounted=()
chime_case() {
  if capture_unbroken "$1"; then
    chime_failures=$failures
    return 0
  fi
  chime_overran+=("$1")
  return 1
}
chime_counted() {
  if ((failures != chime_failures)); then
    chime_uncounted+=("$1")
  elif grep -Eq -- "$chime_note_re" "$root/$1/out"; then
    chime_cases=$((chime_cases + 1))
  else
    chime_uncounted+=("$1")
    check_failed "$1: its chime checks passed with no line that is the driver's NOTE that a next answer is timed against its chime"
  fi
}

# capture_unbroken NAME: true when the fake arecord did not overrun in the case, so that the case may
# be held to the chime path. An overrun is a real break in the recording, so after one the time
# between a chime and its answer does not count in the file's samples (Sol's review of #156 at
# 053df77c). So where the fake arecord truly overran (its own log, overruns), which the driver must
# name, the case falls back to first_audio: capture_unbroken prints a NOTE and is false, and the
# caller holds the case to what the fallback can say. The driver prints the fallback's per-answer
# NOTE ("the recording is not shown continuous") only once it classifies a stop's next answer, and
# an early UNKNOWN of the start-only bounds can come before that, so the NOTE is checked only where
# the driver got that far (fallback_classified; Sol's review of #213 at 9ed005e0). It counts nothing:
# a case with no overrun can still fall back by design (no audible lines, a disruption), so only a
# chime case whose own chime-relative checks passed counts (chime_counted).
capture_unbroken() {
  if fake_overran "$1"; then
    printf 'NOTE: %s: the fake arecord overran (%s), so the case fell back to first_audio\n' "$1" "$(tr '\n' ';' <"$root/$1/state/overruns")"
  elif unwatched_agreed "$1"; then
    printf 'NOTE: %s: the driver gave arecord'"'"'s process to the sampler after its first samples, so the case fell back to first_audio\n' "$1"
  else
    return 0
  fi
  fallback_classified "$1" && expect_line "$1" 'the recording is not shown continuous'
  return 1
}

# fake_overran NAME: whether the fake arecord truly overran in NAME (its own log, overruns); the
# driver must have named the overrun exactly then.
fake_overran() {
  local overran=false noted=false
  [[ -s $root/$1/state/overruns ]] && overran=true
  grep -Fq "NOTE: recording: arecord reported an overrun" "$root/$1/out" && noted=true
  if [[ $overran != "$noted" ]]; then
    check_failed "$1: the fake logged an overrun: $overran; the driver named one: $noted"
  fi
  [[ $overran == true ]]
}

# expect_discontinuity NAME NOTE...: NAME's scenario breaks the recording's continuity in a way the
# driver names with one of the NOTEs. The driver names an overrun first, before any other reason
# (analyse_recording), so where the fake truly overran (fake_overran: its log and the driver's NOTE
# agree) none of the NOTEs is wanted; otherwise a line must hold one. Either way the caller checks
# the verdict: UNKNOWN, never PASS. Every case that wants a discontinuity NOTE goes through here, so
# that a load that brings an overrun cannot fail one of them (k5 of #162 at 41b33cd7, and Sol's
# review of #162 at 15c3a91f, each found one case).
expect_discontinuity() {
  local name=$1 note
  shift
  fake_overran "$name" && return 0
  for note in "$@"; do
    grep -Fq -- "$note" "$root/$name/out" && return 0
  done
  check_failed "$name: with no overrun from the fake, no line holds $(printf '"%s" ' "$@"); output: $(tr '\n' '|' <"$root/$name/out")"
}

# After an overrun the recording's early bounds come from its start alone, and a sampler the load held
# back before arecord's header leaves them too early to decide some windows. The driver then reads
# UNKNOWN for one of these reasons, and which one it reaches first depends on how early the start
# was. Before it classifies a stop's next answer after its chime (start_only_early_re): the chime's
# own window, or the speech up to the stop. After it (classified_re), once it has printed the
# per-answer NOTE that the recording is not shown continuous: the answer against its first_audio,
# the tail's late bound, or the calibration; the fallback's own FAIL is such a line too.
readonly start_only_early_re="^UNKNOWN: playback-cancel stop [0-9]+: (the rig microphone did not hear the speech up to the stop, so it cannot time the cancel|a sound at the rig microphone starts between -?[0-9]+ and -?[0-9]+ ms from the next question's wake_heard, so whether it is the chime, or audio before it, is not known|a sound at the rig microphone may start where the next question's chime belongs before the one that certainly does)"
readonly classified_re="^(UNKNOWN: playback-cancel stop [0-9]+: a sound at the rig microphone starts between -?[0-9]+ and -?[0-9]+ ms from the next answer's first audio, after the chime|UNKNOWN: playback-cancel: stop [0-9]+'s speech was heard at the rig microphone up to |UNKNOWN: playback-cancel: (a sound at the rig microphone (starts between .* from when ghost-wispr play-sound played the wake sound alone, so whether it is|may start before the one that starts while ghost-wispr play-sound played the wake sound alone, so which one is) the wake sound is not known|another sound at the rig microphone may start )|FAIL: playback-cancel stop [0-9]+: a sound at the rig microphone starts -?[0-9]+ ms after the next question's chime ends)"

# fallback_classified NAME: NAME's driver reached the classification of a stop's next answer after
# its chime: it passed, or it printed a line it prints only after that (classified_re).
fallback_classified() {
  passed "$1" || grep -Eq -- "$classified_re" "$root/$1/out"
}

# expect_start_only_verdict NAME: a good cancel whose recording fell back to its start-only bounds (a
# true overrun, or an UNWATCHED the fake agrees with: capture_unbroken): never FAIL, and PASS or an
# UNKNOWN those bounds permit (start_only_early_re, classified_re). Any other UNKNOWN, such as a
# poller that never saw the stream, is no answer of imprecise bounds and fails (Sol's review of #213
# at 9ed005e0, where cancel-slow-wc and cancel-long-wake read the first early reason).
expect_start_only_verdict() {
  expect_rc "$1" 0 2
  expect_no_line "$1" 'FAIL: playback-cancel'
  if ! passed "$1" && ! grep -Eq -e "$start_only_early_re" -e "$classified_re" -- "$root/$1/out"; then
    check_failed "$1: after its fallback to the start-only bounds, no line is an UNKNOWN those bounds permit; output: $(tr '\n' '|' <"$root/$1/out")"
  fi
}

# expect_load_case NAME: a load case. With no overrun, it must PASS, each answer timed against its
# chime: an UNKNOWN there stays a failure of the acceptance line. Only in a run where the fake truly
# overran (capture_unbroken) may it fall back to first_audio, and then it must not FAIL: PASS, or an
# UNKNOWN the start-only bounds permit (expect_start_only_verdict), #146's stated limit, the honest
# answer across a break in the recording.
expect_load_case() {
  if chime_case "$1"; then
    expect_rc "$1" 0
    expect_line "$1" "PASS: playback-cancel: no stop's speech was heard at the rig microphone 20 ms after it"
    expect_timed_against_chime "$1"
    chime_counted "$1"
    return
  fi
  expect_start_only_verdict "$1"
  first_audio_counted "$1"
}

# first_audio_counted NAME: count NAME (first_audio_cases) when it passed with its answer timed
# against the answer's first_audio, the threshold of a case without audible lines or whose capture
# overran. Such a pass needs the recording's early bounds within the 30 ms the answer is heard after
# its first_audio, which a loaded machine that holds the sampler back can take away, so each such
# case may read UNKNOWN instead; a run that counts none tested none of that path, and fails at the end.
first_audio_cases=0
first_audio_counted() {
  if passed "$1" && grep -Fq "so a sound after its chime is timed against the answer's first_audio" "$root/$1/out"; then
    first_audio_cases=$((first_audio_cases + 1))
  fi
}

# passed NAME: NAME's driver exited 0, so the lines only a pass prints are due.
passed() {
  [[ $(cat "$root/$1/rc" 2>/dev/null) == 0 ]]
}

# expect_between NAME GOT LOW HIGH: GOT is a number of milliseconds from LOW to HIGH. NAME starts
# with its case's name; when GOT is missing or out of range, the message also gives that case's
# output and the fake's stops.log, since a tail that was never measured can have any cause, and an
# unrelated FAIL may already have given the case its expected exit status.
expect_between() {
  local name=$1 got=$2 low=$3 high=$4 case=${1%%:*} more=
  if ! [[ $got =~ ^-?[0-9]+$ ]] || ((got < low || got > high)); then
    if [[ -f $root/$case/out ]]; then
      [[ -s $root/$case/state/stops.log ]] && more=" the fake's stops: $(tr '\n' '|' <"$root/$case/state/stops.log");"
      more="$more output: $(tr '\n' '|' <"$root/$case/out")"
    fi
    check_failed "$name: measured ${got:-nothing} ms, want $low to $high ms${more:+;$more}"
  fi
}

[[ -f $driver ]] || check_failed "the driver $driver does not exist"
readonly rig=plughw:CARD=Rigmic,DEV=0

# --keep retains recordings, never a copy of the .env's secrets.
expect_kept() {
  local name=$1 kept key_line
  expect_rc "$name" 0
  expect_restored "$name"
  kept=$(sed -n 's/^NOTE: kept the recordings and captures in \(.*\)$/\1/p' "$root/$name/out")
  [[ -n $kept && -s $kept/speaker.wav ]] || check_failed "$name: --keep did not keep the speaker recording: ${kept:-no NOTE line}"
  key_line=$(grep -m1 DEEPGRAM <<<"$original_env")
  if grep -rqF "${key_line#*=}" "$root/$name/tmp" 2>/dev/null; then
    check_failed "$name: --keep left a copy of the .env's secrets behind"
  fi
}

# Run and check the ask-agent fixtures independently as well as in the full driver test.
run_ask_agent_cases() {
  local agent_args="--step ask-agent --question @question.wav --request-words bridge --go-ahead @go-ahead.wav --rig-mic $rig --event-timeout 10 --answer-timeout 10"
  # These cases test held-answer detection, not the capture buffer size. The
  # 5 s fake buffer keeps scheduler stalls from hiding the faults under test.
  local scenario
  for scenario in speech-instead speech-after-sound speech-overlap speech-tail hidden-speech no-calibration unstable-calibration no-pointer no-row light-still light-unknown light-slow no-sound no-words no-second-ready; do
    # shellcheck disable=SC2086
    launch "agent-$scenario" "ask-agent,agent-$scenario,capture-buffer-5000" yes -- $agent_args
  done
  # A real capture gap hides the same speech the no-gap case must reject.
  # shellcheck disable=SC2086
  launch agent-gap-hidden-speech 'ask-agent,agent-hidden-speech,agent-gap-hidden-speech,capture-buffer-5000' yes -- $agent_args
  # shellcheck disable=SC2086
  launch agent-pass 'ask-agent,capture-buffer-5000' yes -- $agent_args
}

check_ask_agent_cases() {
  local scenario
  for scenario in speech-tail hidden-speech no-sound no-words pass; do
    [[ -s $root/agent-$scenario/state/recordings ]] || check_failed "agent-$scenario: no rig recording was made"
    if fake_overran "agent-$scenario"; then
      check_failed "agent-$scenario: the fake overran despite its 5 s buffer"
    fi
  done
  fake_overran agent-gap-hidden-speech || check_failed 'agent-gap-hidden-speech: the intended capture gap did not overrun'
  for scenario in speech-instead speech-after-sound speech-overlap speech-tail hidden-speech gap-hidden-speech; do
    expect_rc "agent-$scenario" 1 2
    expect_no_line "agent-$scenario" 'PASS: ask-agent: both answers were spoken after go-ahead'
    expect_restored "agent-$scenario"
  done
  expect_no_line agent-speech-instead 'PASS: ask-agent: answer sound reached the Jabra'
  expect_no_line agent-speech-overlap 'PASS: ask-agent: answer sound reached the Jabra'
  expect_no_line agent-speech-tail 'PASS: ask-agent: answer sound reached the Jabra'
  expect_line agent-speech-tail 'UNKNOWN: ask-agent: calibration is unstable or the answer sound differs from the sound played alone'
  expect_line agent-hidden-speech 'UNKNOWN: ask-agent: another sound may be speech before go-ahead'
  expect_rc agent-gap-hidden-speech 2
  expect_line agent-gap-hidden-speech 'UNKNOWN: ask-agent: recording continuity was not established'
  for scenario in no-calibration unstable-calibration; do
    expect_rc "agent-$scenario" 2
    expect_line "agent-$scenario" 'UNKNOWN: ask-agent:'
    expect_no_line "agent-$scenario" 'PASS: ask-agent: answer sound reached the Jabra'
    expect_restored "agent-$scenario"
  done
  for scenario in no-pointer no-row light-still no-sound no-words no-second-ready; do
    expect_rc "agent-$scenario" 1
    expect_restored "agent-$scenario"
  done
  expect_line agent-no-pointer 'FAIL: ask-agent: request lacks its expected words or recording pointer'
  expect_line agent-no-row 'FAIL: ask-agent: no message row for the probe'
  expect_line agent-light-still 'FAIL: ask-agent: LED 2 did not flash green and off'
  expect_line agent-no-sound 'FAIL: ask-agent: no answer sound at the Jabra'
  expect_line agent-no-words 'FAIL: ask-agent: no first answer heard after go-ahead'
  expect_line agent-no-second-ready 'FAIL: ask-agent: no answer-ready event for the unsolicited message'
  expect_rc agent-light-unknown 2
  expect_line agent-light-unknown 'UNKNOWN: ask-agent: cannot read LED 2'
  expect_restored agent-light-unknown
  expect_rc agent-light-slow 2
  expect_line agent-light-slow 'UNKNOWN: ask-agent: LED 2 reads were too slow'
  expect_restored agent-light-slow
  expect_rc agent-pass 0
  expect_line agent-pass 'PASS: ask-agent: probe received the request words and recording pointer'
  expect_line agent-pass 'PASS: ask-agent: the message row names the probe'
  expect_line agent-pass 'PASS: ask-agent: LED 2 flashed green and off'
  expect_line agent-pass 'PASS: ask-agent: both answers were spoken after go-ahead'
  expect_restored agent-pass
}

# agent-send-state (c-connected): what Envoy tells an agent that sends the voice a message, and the
# voice's notice that nobody heard it. The step changes nothing on the unit, so each case checks
# that too. send-no-receiver is the check's negative control, the state the hub gives the sender of
# a message to a voice that registers no delivery mode, as the release before this change does.
# send_state_scenarios: the scenario of each case that runs the step with the fixture of the same
# name, so that run and check name the same list once.
readonly send_state_scenarios=(no-receiver recipient-gone no-state refused refused-state no-notice
  wrong-notice other-sender no-register no-session-id)
run_send_state_cases() {
  local send_args="--step agent-send-state --event-timeout 10" scenario
  # shellcheck disable=SC2086
  launch send-state send-state '' -- $send_args
  for scenario in "${send_state_scenarios[@]}"; do
    # shellcheck disable=SC2086
    launch "send-state-$scenario" "send-state,send-$scenario" '' -- $send_args
  done
  # A meeting records, so the voice would hold the message and tell its sender nothing.
  # shellcheck disable=SC2086
  launch send-state-recording send-state,session-active '' -- $send_args
  # A build whose /api/status does not say whether a session is active.
  # shellcheck disable=SC2086
  launch send-state-no-status-field send-state,status-no-session '' -- $send_args
  # A unit that never opened an Envoy session, so its database names none.
  no_envoy_session[send-state-no-voice-session]=yes
  # shellcheck disable=SC2086
  launch send-state-no-voice-session send-state '' -- $send_args
  # A unit whose own config names no Envoy hub: it loads alt.yaml, which has no voice.envoy_url,
  # and its environment names none either.
  branch_env[send-state-no-hub]=GHOST_WISPR_CONFIG=alt.yaml
  alt_config[send-state-no-hub]=${config_yaml/$'  envoy_url: http://envoy.example:9020\n'/}
  # shellcheck disable=SC2086
  launch send-state-no-hub send-state '' -- $send_args --unit ghost-wispr-branch.service
  # The step on the pull request's build that branch-run.sh runs in the release's place: its test
  # Envoy session is that unit's own binary, with that unit's environment alone.
  branch_env[send-state-unit]='GHOST_WISPR_VOICE_ENVOY_URL=http://envoy.example:9020'
  # shellcheck disable=SC2086
  launch send-state-unit send-state '' -- $send_args --unit ghost-wispr-branch.service
}

# expect_only_send NAME: the step's one POST is its message to the hub; it wrote nothing to the
# unit's own API.
expect_only_send() {
  local posts
  posts=$(grep '^POST ' "$root/$1/state/curl.log" 2>/dev/null)
  [[ $posts == 'POST http://envoy.example:9020/v1/messages/send' ]] \
    || check_failed "$1: the step sent [$(tr '\n' ' ' <<<"$posts")], want the one message to the hub"
}

# expect_sent_nothing NAME: the step sent no message and played nothing. A log with no request in
# it is no pass: every case reads /api/status, so the fake curl logged something.
expect_sent_nothing() {
  if [[ ! -s $root/$1/state/curl.log ]]; then
    check_failed "$1: the fake curl logged no request, so what the step sent is not known"
    return
  fi
  expect_nothing_sent "$1"
}

check_send_state_cases() {
  local name probe_run flag
  expect_rc send-state 0
  expect_line send-state 'PASS: agent-send-state: Envoy answered the sender state connected, recipient state live'
  expect_line send-state 'PASS: agent-send-state: the voice told the test Envoy session that nobody heard the message: No meeting is recording'
  expect_only_send send-state
  expect_builds send-state release -
  # The fake test agent ignores its arguments, so the flags are checked here: a step that dropped
  # --print would lose the notice's text on the Pi, where the real agent prints it only then
  # (cmd/ghost-wispr/agent_probe.go), and every case would stay green.
  probe_run=$(grep -F ' agent-probe ' "$root/send-state/state/builds.log" 2>/dev/null)
  for flag in '--envoy http://envoy.example:9020' '--reply ' '--print' '--wait 10'; do
    [[ $probe_run == *"$flag"* ]] \
      || check_failed "send-state: the driver ran the test Envoy session as [${probe_run:-nothing}], without $flag"
  done
  # The negative control of c-connected, in the hub's own shape: a voice that registers no delivery
  # mode gets 200 with the state alone and no recipient state, so a step that took a missing
  # recipient state for an unreadable answer would print UNKNOWN and the control could never fail.
  expect_rc send-state-no-receiver 1
  expect_line send-state-no-receiver 'FAIL: agent-send-state: Envoy answered the sender state no_receiver, recipient state none, want connected and live'
  expect_no_line send-state-no-receiver 'PASS: agent-send-state: Envoy answered'
  expect_no_line send-state-no-receiver 'UNKNOWN: agent-send-state:'
  # A recipient state the hub does name, and that is not live. The hub's answer for a gone
  # recipient is not pinned here; the case pins that the step reads the field and wants live.
  expect_rc send-state-recipient-gone 1
  expect_line send-state-recipient-gone 'FAIL: agent-send-state: Envoy answered the sender state connected, recipient state gone, want connected and live'
  # Only an answer that names no state at all leaves the step unable to judge.
  expect_rc send-state-no-state 2
  expect_line send-state-no-state "UNKNOWN: agent-send-state: the hub's answer names the sender no state (recipient state none)"
  expect_rc send-state-refused 2
  expect_line send-state-refused 'UNKNOWN: agent-send-state: the hub did not take the message, and named no state: 500 the hub lost the message'
  # A refusal that names a state is judged on it, after a NOTE that the hub took no message.
  expect_rc send-state-refused-state 1
  expect_line send-state-refused-state 'NOTE: agent-send-state: the hub did not take the message (503 the voice takes no message), and named the sender a state'
  expect_line send-state-refused-state 'FAIL: agent-send-state: Envoy answered the sender state no_receiver, recipient state none, want connected and live'
  expect_no_line send-state-refused-state 'PASS: agent-send-state: Envoy answered'
  # The voice says nothing, says it from another Envoy session, or says something that is no notice:
  # the state it read still passes, so the two readings are independent.
  expect_rc send-state-no-notice 1
  expect_line send-state-no-notice 'FAIL: agent-send-state: the voice told the test Envoy session nothing within 10 s'
  expect_line send-state-no-notice 'PASS: agent-send-state: Envoy answered the sender state connected, recipient state live'
  expect_rc send-state-wrong-notice 1
  expect_line send-state-wrong-notice 'FAIL: agent-send-state: pi-session-1 told the test Envoy session "A meeting is recording; your message is held.", which is no notice'
  expect_rc send-state-other-sender 1
  expect_line send-state-other-sender 'FAIL: agent-send-state: other-session-1 told the test Envoy session'
  # The test Envoy session is the step's instrument: with none the step judges nothing, and sends
  # nothing, since a message with no sender of its own would reach the voice from nobody.
  expect_rc send-state-no-register 2
  expect_line send-state-no-register 'UNKNOWN: agent-send-state: the test Envoy session did not register within 10 s'
  expect_rc send-state-no-session-id 2
  expect_line send-state-no-session-id 'UNKNOWN: agent-send-state: the test Envoy session printed no session id'
  expect_sent_nothing send-state-no-register
  expect_sent_nothing send-state-no-session-id
  # A meeting records: the step refuses before it sends anything, and says why.
  expect_rc send-state-recording 1
  expect_line send-state-recording 'REFUSED: a session is active: session-0; run the step outside a meeting'
  expect_no_line send-state-recording 'PASS: agent-send-state:'
  expect_sent_nothing send-state-recording
  # The three readings the step cannot make: a status that does not say whether a session is
  # active, a unit that opened no Envoy session, and a unit whose config names no hub. Each reports
  # what it could not read, and none of them sends.
  expect_rc send-state-no-status-field 1
  expect_line send-state-no-status-field 'REFUSED: /api/status does not say whether a session is active (no active_session_id)'
  expect_sent_nothing send-state-no-status-field
  expect_rc send-state-no-voice-session 1
  expect_line send-state-no-voice-session 'FAIL: agent-send-state: the unit has no Envoy session id (voice_envoy_session_id in '
  expect_sent_nothing send-state-no-voice-session
  # The step names the hub before it reads anything, so this case alone made no request at all,
  # which is what its empty log must say. Its unit's own config must be there and name no hub,
  # or the case would read a config the step could not open as a unit that names none.
  expect_rc send-state-no-hub 2
  expect_line send-state-no-hub 'UNKNOWN: agent-send-state: the unit names no Envoy hub URL, or the config it loads could not be read'
  [[ -s $root/send-state-no-hub/deploy/alt.yaml ]] && ! grep -q envoy_url "$root/send-state-no-hub/deploy/alt.yaml" \
    || check_failed 'send-state-no-hub: the config the unit loads is missing or still names a hub, so the case shows nothing'
  [[ ! -s $root/send-state-no-hub/state/curl.log ]] \
    || check_failed "send-state-no-hub: the step made a request before it knew a hub: $(tr '\n' ' ' <"$root/send-state-no-hub/state/curl.log")"
  # No case starts, stops or restarts a unit, writes .env or changes the saved capture state.
  for name in send-state send-state-recording send-state-no-status-field send-state-no-voice-session \
    send-state-no-hub send-state-unit "${send_state_scenarios[@]/#/send-state-}"; do
    expect_units_kept "$name"
    [[ $(saved_row "$root/$name") == 1 ]] \
      || check_failed "$name: the saved capture state is $(saved_row "$root/$name"), want 1"
  done
  # With --unit the test Envoy session is the build's own binary, with that unit's environment
  # alone, and the driver calls systemctl for no other unit.
  expect_rc send-state-unit 0
  expect_line send-state-unit 'PASS: agent-send-state: the voice told the test Envoy session that nobody heard the message'
  expect_builds send-state-unit branch unit-settings
  expect_only_unit send-state-unit
  expect_only_send send-state-unit
}

run_write_acts_cases() {
  local scenario
  local -a write_args
# The write driver must exercise its own reads and refuse a blind or early result.
write_args=(--step write-acts --project ABC --script @writes.json --event-timeout 10 --answer-timeout 20)
launch write-pass write-acts '' -- "${write_args[@]}"
launch write-keep write-acts '' -- "${write_args[@]}" --keep
launch write-keep-fail 'write-acts,write-wrong-title' '' -- "${write_args[@]}" --keep
launch write-case-record 'write-acts,write-case-record' '' -- "${write_args[@]}"
launch write-case-dispatch 'write-acts,write-case-dispatch' '' -- "${write_args[@]}"
launch write-case-unicode 'write-acts,write-case-unicode' '' -- "${write_args[@]}"
launch write-no-test-sessions 'write-acts,no-test-sessions' '' -- "${write_args[@]}"
launch write-no-exchange 'write-acts,write-no-exchange' '' -- "${write_args[@]}"
launch write-foreign-before-resume 'write-acts,write-foreign-before-resume' '' -- "${write_args[@]}"
launch write-foreign-partial 'write-acts,write-foreign-before-resume,write-partial-foreign' '' -- "${write_args[@]}"
launch write-foreign-unreadable 'write-acts,write-foreign-before-resume,write-partial-foreign,write-inventory-unreadable' '' -- "${write_args[@]}"
launch write-foreign-before-accept 'write-acts,write-foreign-before-accept' '' -- "${write_args[@]}"
launch audit-omit 'write-acts,audit-omit-owned' '' -- "${write_args[@]}"
launch audit-null 'write-acts,audit-null-owned' '' -- "${write_args[@]}"
launch audit-ended 'write-acts,write-no-exchange,audit-no-active' '' -- "${write_args[@]}"
launch audit-foreign 'write-acts,write-no-exchange,audit-no-active,audit-foreign-active' '' -- "${write_args[@]}"
launch audit-keep-slow 'write-acts,slow-session-end' '' -- "${write_args[@]}" --keep
launch audit-keep-error 'write-acts,audit-keep-record-fail' '' -- "${write_args[@]}" --keep
launch audit-no-keep-error 'write-acts,audit-keep-record-fail' '' -- "${write_args[@]}"
for scenario in confirmation-question refusal bad-key close-refusal wrong-result wrong-title wrong-recipient missing-recipient cleanup-refusal cleanup-no-close pause-fails no-people preflight-assigned assigned assigned-ok refused; do
  launch "write-$scenario" "write-acts,write-$scenario" '' -- "${write_args[@]}"
done
}

check_write_acts_cases() {
  local line name request write_probe_key write_issue_key
write_probe_key=ABC
write_probe_key+=-1
write_issue_key=ABC
write_issue_key+=-2
expect_rc write-pass 0
for line in 'PASS: write-acts: scratch issue created and closed' \
  'PASS: write-acts: file_issue' 'PASS: write-acts: put_notes' \
  'PASS: write-acts: ask_person' 'PASS: write-acts: comment' \
  'PASS: write-acts: undo'; do
  expect_line write-pass "$line"
done
expect_restored write-pass
for name in write-pass write-case-record write-case-dispatch write-case-unicode; do
  expect_rc "$name" 0
  expect_line "$name" 'PASS: write-acts: file_issue'
  [[ $(cat "$root/$name/state/write-session-kind") == test ]] || check_failed "$name: the write session was not a test session"
  [[ ! -s $root/$name/state/write-envoy-events.log ]] || check_failed "$name: the fake published a test session to Envoy"
done
for name in write-pass write-confirmation-question write-wrong-title write-no-exchange write-keep write-keep-fail; do
  [[ -s $root/$name/state/write-session-kind ]] || check_failed "$name: the fake did not open a write session"
  [[ -s $root/$name/state/deleted.log ]] && grep -Fxq session-1 "$root/$name/state/deleted.log" \
    || check_failed "$name: the write session was not deleted"
  [[ ! -e $root/$name/state/session-1.wav ]] || check_failed "$name: the write session's WAV remains"
  [[ -s $root/$name/state/sessions.json ]] && jq -e 'any(.[]; .id == "earlier-1") and all(.[]; .id != "session-1")' "$root/$name/state/sessions.json" >/dev/null \
    || check_failed "$name: the earlier session did not remain, or the write session survived"
done
expect_rc write-no-exchange 2
expect_line write-no-exchange 'UNKNOWN: write-acts: no voice exchange event'
expect_rc write-foreign-before-resume 1
expect_line write-foreign-before-resume 'FAIL: capture: POST /api/resume?test_session=true failed'
expect_line write-foreign-before-resume 'foreign-2 is kept and unowned'
expect_restored write-foreign-before-resume
[[ -s $root/write-foreign-before-resume/state/foreign-start-delivered &&
   -s $root/write-foreign-before-resume/state/foreign-2.wav ]] &&
  jq -e 'any(.[]; .id == "foreign-2")' "$root/write-foreign-before-resume/state/sessions.json" >/dev/null &&
  ! grep -Fxq foreign-2 "$root/write-foreign-before-resume/state/deleted.log" 2>/dev/null \
  || check_failed 'write-foreign-before-resume: the unrelated session or WAV was deleted'
expect_rc write-foreign-partial 1
expect_line write-foreign-partial 'foreign-2 is kept and unowned'
expect_restored write-foreign-partial
expect_rc write-foreign-unreadable 1
expect_line write-foreign-unreadable 'UNKNOWN: write-acts: cannot identify retained unowned sessions'
expect_restored write-foreign-unreadable
for name in write-foreign-partial write-foreign-unreadable; do
  [[ $(cat "$root/$name/state/foreign-start-delivered") == partial &&
     -s $root/$name/state/foreign-2.wav ]] &&
    jq -e 'any(.[]; .id == "foreign-2")' "$root/$name/state/sessions.json" >/dev/null &&
    ! grep -Fxq foreign-2 "$root/$name/state/deleted.log" 2>/dev/null \
    || check_failed "$name: the partial-event control lost the foreign session or its WAV"
done
expect_rc write-foreign-before-accept 0
expect_restored write-foreign-before-accept
[[ -s $root/write-foreign-before-accept/state/foreign-start-delivered &&
   -s $root/write-foreign-before-accept/state/foreign-2.wav &&
   ! -e $root/write-foreign-before-accept/state/session-1.wav ]] &&
  jq -e 'any(.[]; .id == "foreign-2") and all(.[]; .id != "session-1")' "$root/write-foreign-before-accept/state/sessions.json" >/dev/null &&
  grep -Fxq session-1 "$root/write-foreign-before-accept/state/deleted.log" &&
  ! grep -Fxq foreign-2 "$root/write-foreign-before-accept/state/deleted.log" \
  || check_failed 'write-foreign-before-accept: cleanup did not distinguish the foreign pre-response session from its own'
for name in audit-omit audit-null audit-no-keep-error; do
  expect_rc "$name" 0
done
for name in audit-ended audit-foreign; do
  expect_rc "$name" 2
done
expect_rc audit-keep-slow 0
for name in audit-omit audit-null audit-ended audit-foreign audit-keep-slow audit-no-keep-error; do
  [[ -s $root/$name/state/deleted.log ]] && grep -Fxq session-1 "$root/$name/state/deleted.log" \
    || check_failed "$name: the known test session was not deleted"
  [[ ! -e $root/$name/state/session-1.wav ]] || check_failed "$name: the known test session's WAV remains"
  [[ -s $root/$name/state/sessions.json ]] && jq -e 'any(.[]; .id == "earlier-1") and all(.[]; .id != "session-1")' "$root/$name/state/sessions.json" >/dev/null \
    || check_failed "$name: the earlier session did not remain, or the known session survived"
done
[[ -s $root/audit-foreign/state/foreign-2.wav ]] &&
  jq -e 'any(.[]; .id == "foreign-2")' "$root/audit-foreign/state/sessions.json" >/dev/null &&
  ! grep -Fxq foreign-2 "$root/audit-foreign/state/deleted.log" \
  || check_failed 'audit-foreign: cleanup deleted or lost the unrelated active test session'
files=("$root/audit-keep-slow/tmp/"*/write-session-session-1.json)
[[ -f ${files[0]} ]] &&
  jq -e '.session.status == "ended" and any(.segments[]; .text == "final delayed transcript")' "${files[0]}" >/dev/null \
  || check_failed 'audit-keep-slow: the saved session lacks finalized state or final transcript'
expect_rc audit-keep-error 1
[[ -s $root/audit-keep-error/state/session-1.wav ]] &&
  jq -e 'any(.[]; .id == "session-1")' "$root/audit-keep-error/state/sessions.json" >/dev/null &&
  [[ ! -s $root/audit-keep-error/state/deleted.log ]] \
  || check_failed 'audit-keep-error: failed retained evidence did not leave the session and WAV for recovery'
expect_line audit-keep-error 'curl --request DELETE http://127.0.0.1:8080/api/sessions/session-1'
for name in audit-omit audit-null audit-ended audit-foreign audit-keep-slow audit-keep-error audit-no-keep-error; do
  expect_restored "$name"
done
expect_rc write-keep 0
expect_rc write-keep-fail 1
for name in write-keep write-keep-fail; do
  files=("$root/$name/tmp/"*/write-session-session-1.json)
  if ((${#files[@]} != 1)) || [[ ! -f ${files[0]} ]]; then
    check_failed "$name: --keep did not save the session JSON"
    continue
  fi
  jq -e '.session.id == "session-1" and .session.test_session == true' "${files[0]}" >/dev/null \
    || check_failed "$name: the saved session JSON is not this test session"
  record=${files[0]%/*}/write-voice-record-session-1.json
  jq -e 'type == "array" and any(.[]; .session_id == "session-1")' "$record" >/dev/null \
    || check_failed "$name: --keep did not save this session's voice record"
  python3 - "$root/$name/state/curl.log" <<'PY' \
    || check_failed "$name: the kept session and voice record were not read after pause and before deletion"
import sys
rows = open(sys.argv[1]).read().splitlines()
pause = rows.index("POST http://127.0.0.1:8080/api/pause")
deleted = rows.index("DELETE http://127.0.0.1:8080/api/sessions/session-1")
for path in ("/api/sessions/session-1", "/api/sessions/session-1/voice-record"):
    assert "GET http://127.0.0.1:8080" + path in rows[pause + 1:deleted]
PY
done
if compgen -G "$root/write-pass/tmp/*/write-session-*.json" >/dev/null ||
   compgen -G "$root/write-pass/tmp/*/write-voice-record-*.json" >/dev/null; then
  check_failed 'write-pass: session JSON was kept without --keep'
fi
expect_rc write-no-test-sessions 2
expect_line write-no-test-sessions 'UNKNOWN: write-acts: this unit does not support test sessions'
[[ ! -e $root/write-no-test-sessions/state/resumes.log && ! -e $root/write-no-test-sessions/state/preflight-created ]] \
  || check_failed 'write-no-test-sessions: the driver resumed capture or wrote before checking test-session support'
# The file request got a question, not a write. The driver must not treat speech
# as evidence of a successful file_issue, even when it reports the missing row
# as UNKNOWN rather than FAIL.
expect_rc write-confirmation-question 1 2
expect_line write-confirmation-question 'PASS: write-acts: scratch issue created and closed'
expect_either_line write-confirmation-question 'UNKNOWN: write-acts: no file_issue row in this session' 'FAIL: write-acts:'
expect_no_line write-confirmation-question 'PASS: write-acts: file_issue'
expect_no_line write-confirmation-question 'PASS: write-acts: undo'
python3 - "$root/write-confirmation-question/state/timeline.jsonl" "$root/write-confirmation-question/state/write-pauses.log" <<'PY' \
  || check_failed 'write-confirmation-question: the question did not finish, or a write was emitted'
import json, sys
items = [json.loads(line) for line in open(sys.argv[1])]
sounds = [item for item in items if item.get("kind") == "sound"
          and item.get("tag") == "speech-confirmation-question"
          and item.get("text") == "Should I file the issue in project ABC?"]
spoken = [item for item in items if item.get("kind") == "ws"
          and item.get("tag") == "speech-confirmation-question"
          and item.get("event", {}).get("type") == "voice_spoken"]
pauses = [int(line) for line in open(sys.argv[2])]
if (len(sounds) != 1 or len(spoken) != 1 or spoken[0]["due"] != sounds[0]["end"]
        or not pauses or pauses[0] < sounds[0]["end"]
        or any(item.get("kind") == "write-row" for item in items)):
    raise SystemExit(1)
PY
expect_restored write-confirmation-question
[[ -s $root/write-confirmation-question/state/closed-$write_probe_key && ! -e $root/write-confirmation-question/state/closed-$write_issue_key ]] \
  || check_failed 'write-confirmation-question: cleanup changed an unowned issue or left the preflight issue open'
expect_rc write-refusal 2
expect_line write-refusal 'UNKNOWN: write-acts: scratch'
expect_rc write-bad-key 2
expect_line write-bad-key 'UNKNOWN: write-acts: scratch create returned no issue key'
expect_rc write-close-refusal 2
expect_line write-close-refusal 'UNKNOWN: write-acts: scratch issue close refused'
expect_line write-close-refusal "FAIL: write-acts: could not close this run's issue $write_probe_key"
expect_rc write-wrong-result 1
expect_line write-wrong-result 'FAIL: write-acts:'
expect_rc write-wrong-title 1
expect_line write-wrong-title 'FAIL: write-acts: filed issue has the wrong key or title'
for name in write-wrong-recipient write-missing-recipient; do
  expect_rc "$name" 1
  expect_line "$name" 'FAIL: write-acts: ask_person waits on the wrong person'
  expect_no_line "$name" 'PASS: write-acts: ask_person'
  [[ -s $root/$name/state/ask-retracted ]] || check_failed "$name: the run left its ask open"
done
expect_rc write-cleanup-refusal 1
expect_line write-cleanup-refusal "FAIL: write-acts: could not close this run's issue $write_issue_key"
expect_rc write-cleanup-no-close 1
expect_line write-cleanup-no-close "FAIL: write-acts: cannot confirm this run's issue $write_issue_key is closed"
expect_rc write-pause-fails 1
expect_line write-pause-fails 'FAIL: write-acts: could not pause before scratch cleanup'
expect_line write-pause-fails 'NOTE: write-acts: scratch cleanup was not attempted'
expect_rc write-no-people 2
expect_line write-no-people 'UNKNOWN: write-acts: cannot read /api/v1/people: 404 no route'
[[ ! -e $root/write-no-people/state/preflight-created ]] || check_failed 'write-no-people: an issue was created without the people directory'
expect_rc write-preflight-assigned 2
expect_line write-preflight-assigned "UNKNOWN: write-acts: scratch issue $write_probe_key was created with an assignee or a route"
expect_no_line write-preflight-assigned 'PASS: write-acts: scratch issue created and closed'
[[ -s $root/write-preflight-assigned/state/closed-$write_probe_key ]] || check_failed 'write-preflight-assigned: the scratch issue was left open'
expect_rc write-assigned 1
expect_line write-assigned "FAIL: write-acts: file_issue status error (dispatch_assigned): Dispatch created $write_issue_key but the write was not confirmed"
expect_no_line write-assigned 'PASS: write-acts: file_issue'
expect_rc write-refused 1
expect_line write-refused 'FAIL: write-acts: file_issue status error, want ok'
expect_no_line write-refused 'PASS: write-acts: file_issue'
expect_rc write-assigned-ok 1
expect_line write-assigned-ok "FAIL: write-acts: filed issue $write_issue_key has an assignee or a route"
expect_no_line write-assigned-ok 'PASS: write-acts: file_issue'
for name in write-no-test-sessions write-refusal write-close-refusal write-wrong-result write-wrong-recipient write-missing-recipient write-no-people write-preflight-assigned write-assigned write-assigned-ok write-refused; do
  expect_no_line "$name" 'PASS: write-acts: undo'
done
for name in write-pass write-case-record write-case-dispatch write-case-unicode write-no-test-sessions write-refusal write-bad-key write-close-refusal write-wrong-result write-wrong-title write-wrong-recipient write-missing-recipient write-cleanup-refusal write-cleanup-no-close write-no-people write-preflight-assigned write-assigned write-assigned-ok write-refused; do
  expect_restored "$name"
done
for name in write-pass write-case-record write-case-dispatch write-case-unicode write-wrong-result write-wrong-recipient write-missing-recipient write-assigned write-assigned-ok; do
  [[ -s $root/$name/state/closed-$write_probe_key && -s $root/$name/state/closed-$write_issue_key ]] \
    || check_failed "$name: this run's issues were not both closed"
done
[[ -s $root/write-refused/state/closed-$write_probe_key && ! -e $root/write-refused/state/closed-$write_issue_key ]] \
  || check_failed 'write-refused: cleanup closed an unowned issue or left the preflight issue open'
for name in write-pass write-case-record write-case-dispatch write-case-unicode; do
  [[ -s $root/$name/state/ask-retracted ]] || check_failed "$name: the run left its ask open"
done
[[ ! -e $root/write-refusal/state/preflight-created ]] || check_failed 'write-refusal: an issue was created despite refusal'
[[ ! -e $root/write-pause-fails/state/closed-$write_issue_key && ! -e $root/write-pause-fails/state/ask-retracted ]] \
  || check_failed 'write-pause-fails: scratch cleanup ran without a pause'
for name in write-pass write-case-record write-case-dispatch write-case-unicode write-no-test-sessions write-confirmation-question write-refusal write-bad-key write-close-refusal write-wrong-result write-wrong-recipient write-missing-recipient write-cleanup-refusal write-cleanup-no-close write-pause-fails write-no-people write-preflight-assigned write-assigned write-assigned-ok write-refused; do
  while IFS= read -r request; do
    case $request in
      "POST https://dispatch.example/api/v1/issues/$write_probe_key/messages"|"POST https://dispatch.example/api/v1/issues/$write_probe_key/status-change"|\
      "POST https://dispatch.example/api/v1/issues/$write_issue_key/messages"|"POST https://dispatch.example/api/v1/issues/$write_issue_key/status-change") ;;
      'DELETE http://127.0.0.1:8080/api/sessions/session-1') ;;
      'DELETE '*|'POST https://dispatch.example/api/v1/issues/'*) check_failed "$name: unexpected mutation: $request" ;;
    esac
  done <"$root/$name/state/curl.log"
done
}

# The follow-up step: R5's 10 s window and GPT-Live's first audio, four rounds a voice (7 s, 11 s, 7 s,
# 11 s), against the fake voice of the build after GPT-Live's speech boundaries (follow-up) and of
# main's build (follow-up-main). The driver reads the speaker's recording while it records, so the
# fake arecord writes each sound as it plays (live-render). The ack case plays the 2.5 s question, so
# that the voice's word can come before it ends. Run and checked alone too (GW_TEST_ONLY=follow-up).
readonly follow_up_cases='pass main late-answer no-answer end-12000 end-9000 early-first-audio wake wake-late-answer silent dgagent dgagent-refused no-think ack late-chime late-chime-early early-ack merged-ack overlay-ack pause lag'
run_follow_up_cases() {
  local name scenario follow_args="--step follow-up --question @question.wav --follow-up @follow-up.wav --event-timeout 10"
  for name in $follow_up_cases; do
    case $name in
      pass | dgagent) scenario=follow-up,live-render ;;
      dgagent-refused) scenario=follow-up,live-render,no-dgagent ;;
      silent) scenario=follow-up,live-render,silent ;;
      wake-late-answer) scenario=follow-up,live-render,follow-up-wake,follow-up-late-answer ;;
      late-chime-early) scenario=follow-up,live-render,follow-up-late-chime,follow-up-late-chime-early ;;
      ack) scenario=follow-up,live-render,follow-up-ack,follow-up-late-first-wake ;;
      merged-ack) scenario=follow-up,live-render,follow-up-early-ack,real-wake-pcm ;;
      overlay-ack) scenario=follow-up,live-render,follow-up-early-ack,real-wake-pcm,overlay-ack ;;
      lag) scenario=follow-up,live-render,arecord-behind-2000,capture-buffer-5000 ;;
      *) scenario=follow-up,live-render,follow-up-$name ;;
    esac
    if [[ $name == dgagent || $name == dgagent-refused || $name == no-think ]]; then
      # shellcheck disable=SC2086
      launch "follow-up-$name" "$scenario" '' -- $follow_args --engine dgagent
    elif [[ $name == ack || $name == late-chime || $name == late-chime-early || $name == early-ack || $name == merged-ack || $name == overlay-ack ]]; then
      # shellcheck disable=SC2086
      launch "follow-up-$name" "$scenario" '' -- ${follow_args/@question.wav/@question-long.wav}
    else
      # shellcheck disable=SC2086
      launch "follow-up-$name" "$scenario" '' -- $follow_args
    fi
  done
}

# follow_json NAME FILTER: jq -e FILTER holds for the JSON line of NAME's output.
follow_json() {
  local json
  json=$(sed -n 's/^JSON: //p' "$root/$1/out")
  jq -e "$2" >/dev/null 2>&1 <<<"$json" || check_failed "$1: its JSON does not satisfy $2: ${json:-no JSON line}"
}

# follow_up_starts NAME: by the fake's own clock, each follow-up's start less the end of the answer
# before it (follow-ups.log), one a line: how long after the voice's true last word the driver played
# it.
follow_up_starts() {
  awk '$1 == "answer" { last = $4 } $1 == "follow-up" { print $2 - last }' "$root/$1/state/follow-ups.log" 2>/dev/null
}

# late_answers NAME: by the fake's own clock (follow-ups.log), for each follow-up that came after the
# exchange ended, the onset of the next answer the fake gave less that clip's end, in ms, each followed
# by a space: FOLLOW_ONSET_MS (800) when it answered the follow-up, longer when the next answer is the
# next question's, and nothing when none came.
late_answers() {
  awk '$1 == "follow-up" { after = ($4 == "after"); end = $3 } $1 == "answer" && after { printf "%d ", $3 - end; after = 0 }' \
    "$root/$1/state/follow-ups.log" 2>/dev/null
}

# check_follow_up_pass NAME ENGINE: the pass of the follow-up step on ENGINE: each round's verdict and
# numbers, the restore as the exchange step's, and every number an interval that holds the fake's true
# one: exchange_end 10 s after the last word, the first audio 100 ms before the voice's first sound,
# voice_spoken 2 s after the last word.
check_follow_up_pass() {
  local name=$1 engine=$2 line i gap
  local -a deltas
  local -r last_word="the voice's last word"
  expect_rc "$name" 0
  for line in 'PASS: precondition: the unit is paused with no active session' \
    "PASS: loopback: ghost-wispr.service runs with GHOST_WISPR_MIC_DEVICE=Loopback GHOST_WISPR_SPEAKER_DEVICE=plughw:CARD=Loopback,DEV=0,SUBDEV=1 GHOST_WISPR_VOICE_ENABLED=true GHOST_WISPR_VOICE_ENGINE=$engine" \
    'PASS: voice timing log: the journal of ghost-wispr.service reads from its restart' \
    "NOTE: follow-up $engine round 1 (7 s): " "NOTE: follow-up $engine round 2 (11 s): " \
    "NOTE: follow-up $engine round 3 (7 s): " "NOTE: follow-up $engine round 4 (11 s): " \
    "PASS: follow-up $engine: the voice answered both follow-ups 7 s after its last word, and neither 11 s after it" \
    "PASS: follow-up $engine: exchange_end " "after $last_word in every round, within 9500 to 10500 ms" \
    "PASS: follow-up $engine: first_audio " "after the voice's first sound in every round, within -500 to 100 ms" \
    'PASS: restore: capture paused' 'PASS: restore: ghost-wispr.service stopped' \
    'PASS: restore: .env is byte for byte as before (cmp)' 'PASS: restore: the saved capture state is 1 again' \
    'PASS: restore: /api/status reads paused'; do
    expect_line "$name" "$line"
  done
  expect_no_line "$name" 'FAIL'
  expect_no_line "$name" 'UNKNOWN'
  expect_no_line "$name" 'logs no exchange_end'
  follow_json "$name" ".step == \"follow-up\" and (.engines | length) == 1 and .engines[0].engine == \"$engine\" and .engines[0].exchange_end_logged == true"
  follow_json "$name" '[.engines[0].rounds[] | .gap_ms] == [7000, 11000, 7000, 11000] and all(.engines[0].rounds[]; .outcome == "pass")'
  follow_json "$name" 'all(.engines[0].rounds[]; .exchange_end_after_last_word_ms[0] <= 10000 and 10000 <= .exchange_end_after_last_word_ms[1] and .exchange_end_reason == "quiet")'
  follow_json "$name" 'all(.engines[0].rounds[]; .first_audio_lead_ms[0] <= -100 and -100 <= .first_audio_lead_ms[1])'
  follow_json "$name" 'all(.engines[0].rounds[]; .voice_spoken_after_last_word_ms[0] <= 2000 and 2000 <= .voice_spoken_after_last_word_ms[1])'
  follow_json "$name" 'all(.engines[0].rounds[]; .follow_up_after_last_word_ms[0] >= .gap_ms and .follow_up_wake == false and .question_wake == true)'
  follow_json "$name" '[.engines[0].rounds[] | .follow_up_answer_after_clip_ms != null] == [true, false, true, false]'
  # By the fake's own clock: the 7 s follow-ups came inside the exchange and the 11 s ones after it,
  # each played at least its gap after the true last word, and soon enough after it that the 7 s one
  # still lands inside the 10 s window.
  [[ $(awk '$1 == "follow-up" { printf "%s ", $4 }' "$root/$name/state/follow-ups.log" 2>/dev/null) == 'inside after inside after ' ]] \
    || check_failed "$name: the fake heard the follow-ups as $(awk '$1 == "follow-up" { printf "%s ", $4 }' "$root/$name/state/follow-ups.log" 2>/dev/null), want inside after inside after"
  mapfile -t deltas < <(follow_up_starts "$name")
  if ((${#deltas[@]} != 4)); then
    check_failed "$name: the fake logged ${#deltas[@]} follow-ups, want 4"
  else
    for i in 0 1 2 3; do
      gap=$((i % 2 == 0 ? 7000 : 11000))
      ((deltas[i] >= gap && deltas[i] < gap + 2000)) \
        || check_failed "$name: follow-up $((i + 1)) began ${deltas[i]} ms after the voice's true last word, want $gap to $((gap + 2000)) ms"
    done
  fi
  [[ $(grep -c "$root/$name/follow-up.wav" "$root/$name/state/aplay.log" 2>/dev/null) == 4 &&
    $(grep -c "$root/$name/question.wav" "$root/$name/state/aplay.log" 2>/dev/null) == 4 ]] \
    || check_failed "$name: aplay did not play four questions and four follow-ups: $(tr '\n' '|' <"$root/$name/state/aplay.log" 2>/dev/null)"
  grep -Fq -- '-D plughw:CARD=Loopback,DEV=1,SUBDEV=1 ' "$root/$name/state/arecord.log" 2>/dev/null \
    || check_failed "$name: arecord did not record the speaker's side of the loopback: $(cat "$root/$name/state/arecord.log" 2>/dev/null)"
  expect_no_leftovers "$name"
}

check_follow_up_cases() {
  local name line i gap starts
  local -a deltas
  local -r last_word="the voice's last word"
  # The pass, on GPT-Live, and on the Deepgram voice (--engine dgagent), which this build ships: the
  # same rounds, the same verdicts.
  check_follow_up_pass follow-up-pass gptlive
  check_follow_up_pass follow-up-dgagent dgagent
  # The negative control: a build without the Deepgram voice (no-dgagent, main's before #270) refuses
  # --engine dgagent: UNKNOWN, and no round runs.
  expect_rc follow-up-dgagent-refused 2
  expect_line follow-up-dgagent-refused 'UNKNOWN: follow-up dgagent: this build refuses voice.engine dgagent: voice.engine "dgagent" is not in this build'
  expect_no_line follow-up-dgagent-refused 'NOTE: follow-up dgagent round'
  expect_restored follow-up-dgagent-refused

  # A voice whose think step fails (no-think, on --engine dgagent, as on the Pi on 2026-12-17): no
  # first_audio, no voice_spoken, only the unit's error sound after each question. Each round fails
  # as a voice that never spoke; the error sound is never the voice's last word, so no window and no
  # first-audio lead is timed from it, and nothing passes.
  expect_rc follow-up-no-think 1
  for line in 'round 1 (7 s)' 'round 2 (11 s)' 'round 3 (7 s)' 'round 4 (11 s)'; do
    expect_line follow-up-no-think "FAIL: follow-up dgagent $line: the voice never spoke: no first_audio in the voice timing log and no voice_spoken came between the question and the follow-up, so the sound that ended "
  done
  ! grep -Eq '^FAIL: .*(heard as a follow-up|exchange_end|first_audio came|outlasted)' "$root/follow-up-no-think/out" \
    || check_failed "follow-up-no-think: a FAIL times a window or a lead from the error sound: $(grep -E '^FAIL: ' "$root/follow-up-no-think/out" | tr '\n' '|')"
  expect_no_line follow-up-no-think 'PASS: follow-up dgagent'
  follow_json follow-up-no-think '[.engines[0].rounds[] | .outcome] == ["fail", "fail", "fail", "fail"] and all(.engines[0].rounds[]; .last_word_after_question_ms == null and .exchange_end_after_last_word_ms == null and .first_audio_lead_ms == null)'
  [[ $(awk '$1 == "error" { n++ } END { print n + 0 }' "$root/follow-up-no-think/state/follow-ups.log" 2>/dev/null) == 4 ]] \
    || check_failed "follow-up-no-think: the fake did not play its error sound after each of the 4 questions: $(tr '\n' '|' <"$root/follow-up-no-think/state/follow-ups.log" 2>/dev/null)"
  expect_restored follow-up-no-think

  # Main's build: no exchange_end line, so the clips decide; its 11 s follow-ups are answered, and its
  # first audio, seconds before the answer's sound, is a NOTE only.
  expect_rc follow-up-main 1
  expect_line follow-up-main 'NOTE: follow-up gptlive: this build logs no exchange_end: the clips decide the window'
  expect_line follow-up-main "FAIL: follow-up gptlive round 2 (11 s): heard as a follow-up 11 s after $last_word: a voice sound began "
  expect_line follow-up-main "FAIL: follow-up gptlive round 4 (11 s): heard as a follow-up 11 s after $last_word"
  expect_no_line follow-up-main 'FAIL: follow-up gptlive round 1 '
  expect_no_line follow-up-main 'FAIL: follow-up gptlive round 3 '
  ! grep -Eq '^FAIL: .*(first_audio|exchange_end)' "$root/follow-up-main/out" \
    || check_failed "follow-up-main: a FAIL names first_audio or exchange_end, which a build with no exchange_end only notes: $(grep -E '^FAIL: ' "$root/follow-up-main/out" | tr '\n' '|')"
  follow_json follow-up-main '.engines[0].exchange_end_logged == false and all(.engines[0].rounds[]; .exchange_end_after_last_word_ms == null and .voice_spoken_after_last_word_ms == null)'
  # Its exchange never ends, so only the first question wakes the voice and logs first_audio; each
  # later one is answered inside the exchange, with no voice_wake, and its round still runs.
  follow_json follow-up-main '.engines[0].rounds[0].first_audio_lead_ms | .[0] <= -2000 and -2000 <= .[1]'
  follow_json follow-up-main '[.engines[0].rounds[] | .question_wake] == [true, false, false, false] and [.engines[0].rounds[1:][] | .first_audio_lead_ms] == [null, null, null]'
  expect_line follow-up-main 'NOTE: follow-up gptlive round 2 (11 s): no voice_wake came for the question'
  follow_json follow-up-main '[.engines[0].rounds[] | .outcome] == ["pass", "fail", "pass", "fail"]'

  # The 11 s follow-up answered by a build whose exchange_end said the exchange had ended.
  expect_rc follow-up-late-answer 1
  expect_line follow-up-late-answer "FAIL: follow-up gptlive round 2 (11 s): heard as a follow-up 11 s after $last_word: a voice sound began "
  expect_line follow-up-late-answer "FAIL: follow-up gptlive round 4 (11 s): heard as a follow-up 11 s after $last_word"
  ! grep -Eq '^FAIL: .*(first_audio|exchange_end)' "$root/follow-up-late-answer/out" \
    || check_failed "follow-up-late-answer: a FAIL names first_audio or exchange_end, which were in bounds: $(grep -E '^FAIL: ' "$root/follow-up-late-answer/out" | tr '\n' '|')"
  [[ $(awk '$1 == "follow-up" { printf "%s ", $4 }' "$root/follow-up-late-answer/state/follow-ups.log" 2>/dev/null) == 'inside after inside after ' ]] \
    || check_failed "follow-up-late-answer: the fake did not hear the 11 s follow-ups after the exchange ended"
  # The answered follow-up's round ends early, and the next question's voice_wake comes within 15 s of
  # the follow-up: it is not one for the follow-up.
  for name in late-answer end-12000 main; do
    expect_no_line "follow-up-$name" 'a voice_wake came'
    follow_json "follow-up-$name" 'all(.engines[0].rounds[]; .follow_up_wake == false)'
  done

  # The 7 s follow-up heard but unanswered: the 11 s rounds show nothing, so UNKNOWN, never a pass.
  # Its words continue the exchange, whose end then counts from them, 10 s after their transcript: the
  # step waits for that end before the next question, and notes it, but does not judge it against the
  # voice's last word, so it fails nothing.
  expect_rc follow-up-no-answer 2
  expect_line follow-up-no-answer "UNKNOWN: follow-up gptlive round 1 (7 s): the voice did not answer a follow-up 7 s after its last word, so the 11 s rounds cannot show a closed window"
  expect_line follow-up-no-answer "UNKNOWN: follow-up gptlive round 3 (7 s): the voice did not answer a follow-up 7 s after its last word"
  expect_no_line follow-up-no-answer 'FAIL'
  expect_no_line follow-up-no-answer 'PASS: follow-up gptlive: the voice answered'
  follow_json follow-up-no-answer '[.engines[0].rounds[] | .outcome] == ["unknown", "pass", "unknown", "pass"]'
  follow_json follow-up-no-answer '[.engines[0].rounds[0, 2] | .exchange_end_reason == "quiet" and .exchange_end_after_last_word_ms[0] > 10500] == [true, true]'

  # No sound at all: each round is UNKNOWN, and no follow-up is played.
  expect_rc follow-up-silent 2
  expect_line follow-up-silent 'UNKNOWN: follow-up gptlive round 1 (7 s): no voice sound within 10 s of the end of the question'
  expect_line follow-up-silent 'UNKNOWN: follow-up gptlive round 4 (11 s): no voice sound within 10 s of the end of the question'
  expect_no_line follow-up-silent 'FAIL'
  ! grep -Fq "$root/follow-up-silent/follow-up.wav" "$root/follow-up-silent/state/aplay.log" 2>/dev/null \
    || check_failed 'follow-up-silent: the driver played a follow-up after a question it heard no answer to'

  # exchange_end 12 s and 9 s after the last word: outside [9500, 10500] ms, FAIL, the interval holding
  # the fake's true number.
  for name in end-12000 end-9000; do
    expect_rc "follow-up-$name" 1
    expect_line "follow-up-$name" "FAIL: follow-up gptlive round 1 (7 s): exchange_end came "
    expect_line "follow-up-$name" "after $last_word, outside 9500 to 10500 ms"
    follow_json "follow-up-$name" ".engines[0].rounds[0].exchange_end_after_last_word_ms as \$s | \$s[0] <= ${name#end-} and ${name#end-} <= \$s[1]"
  done
  # At 9 s the window has closed by 11 s, so the clips pass; at 12 s it has not.
  expect_no_line follow-up-end-9000 'heard as a follow-up'
  expect_line follow-up-end-12000 "FAIL: follow-up gptlive round 2 (11 s): heard as a follow-up 11 s after $last_word"

  # first_audio 2 s before the answer's sound, the voice's first, on a build that logs exchange_end:
  # FAIL.
  expect_rc follow-up-early-first-audio 1
  expect_line follow-up-early-first-audio "FAIL: follow-up gptlive round 1 (7 s): first_audio came "
  expect_line follow-up-early-first-audio "after the voice's first sound on the loopback, outside -500 to 100 ms"
  ! grep -Eq '^FAIL: .*(exchange_end|heard as a follow-up)' "$root/follow-up-early-first-audio/out" \
    || check_failed "follow-up-early-first-audio: a FAIL names exchange_end or the window, which were in bounds"
  follow_json follow-up-early-first-audio 'all(.engines[0].rounds[]; .first_audio_lead_ms[0] <= -2000 and -2000 <= .first_audio_lead_ms[1])'

  # A word before each answer, in the speech that carries it, as GPT-Live said "Go ahead. Paris." on
  # the Pi: in round 1 after the question ended, within 400 ms after a voice_wake that came 1.1 s
  # after the question, as a build up to 6e44ac48 sent it for the first exchange of a meeting
  # session; in rounds 2 to 4 while the question went on. first_audio is the word's, 100 ms before
  # it: PASS, timed from the word, not from the answer, which comes 1.1 s or more after it. A driver
  # that took round 1's chime from /ws, or the voice's first sound from the question's end, reads
  # leads of -1200 ms and less.
  expect_rc follow-up-ack 0
  expect_line follow-up-ack "PASS: follow-up gptlive: first_audio "
  expect_line follow-up-ack "after the voice's first sound in every round, within -500 to 100 ms"
  expect_no_line follow-up-ack 'FAIL'
  expect_no_line follow-up-ack 'UNKNOWN'
  follow_json follow-up-ack 'all(.engines[0].rounds[]; .outcome == "pass" and .question_wake == true and .first_audio_lead_ms[0] <= -100 and -100 <= .first_audio_lead_ms[1])'
  [[ $(awk '$1 == "ack" { ack = $3 } $1 == "answer" && ack { printf "%d ", ($3 - ack >= 1100); ack = 0 }' "$root/follow-up-ack/state/follow-ups.log" 2>/dev/null) == '1 1 1 1 ' ]] \
    || check_failed "follow-up-ack: the fake's words did not each come 1.1 s or more before their answers: $(tr '\n' '|' <"$root/follow-up-ack/state/follow-ups.log" 2>/dev/null)"

  # The chime is 650 ms after the wake, beyond its 400 ms identification window. Neither a correct
  # first_audio nor the early one 100 ms before that chime may use it as the voice's first sound.
  for name in late-chime late-chime-early; do
    expect_rc "follow-up-$name" 2
    expect_no_line "follow-up-$name" 'FAIL'
    expect_line "follow-up-$name" 'UNKNOWN: follow-up gptlive round 1 (7 s): cannot identify the chime'
    follow_json "follow-up-$name" 'all(.engines[0].rounds[]; .outcome == "unknown" and .first_audio_lead_ms == null)'
  done

  # A voice_wake for the follow-up, which holds no wake word: its answer shows no open window.
  expect_rc follow-up-wake 2
  expect_line follow-up-wake 'UNKNOWN: follow-up gptlive round 1 (7 s): a voice_wake came for the follow-up, which holds no wake word, so its answer does not show the exchange still open'
  follow_json follow-up-wake '.engines[0].rounds[0].follow_up_wake == true'

  # The same in an 11 s round: a false wake answered after a window that closed on time is UNKNOWN,
  # not a window still open. The end and the first audio were in bounds, so nothing fails.
  expect_rc follow-up-wake-late-answer 2
  expect_line follow-up-wake-late-answer 'UNKNOWN: follow-up gptlive round 2 (11 s): a voice_wake came for the follow-up, which holds no wake word, so its answer does not show the exchange still open'
  expect_line follow-up-wake-late-answer 'UNKNOWN: follow-up gptlive round 4 (11 s): a voice_wake came for the follow-up'
  expect_no_line follow-up-wake-late-answer 'FAIL'
  follow_json follow-up-wake-late-answer '[.engines[0].rounds[] | .outcome] == ["unknown", "unknown", "unknown", "unknown"] and all(.engines[0].rounds[]; .follow_up_wake == true)'
  # The fake answered both 11 s follow-ups, by its own clock (late_answers). The driver need not time
  # those answers: when aplay returns late, onset_between may leave the onset undecided, and with a
  # wake the round is UNKNOWN either way.
  [[ $(late_answers follow-up-wake-late-answer) == '800 800 ' ]] \
    || check_failed "follow-up-wake-late-answer: the fake's answers to the follow-ups after the exchange began '$(late_answers follow-up-wake-late-answer)' ms after them, want '800 800 '"

  # A separate early acknowledgement is the first speech, not the later answer. Acknowledgement
  # merged with the real 240 ms wake PCM cannot be separated confidently: UNKNOWN, never a false
  # lead measured from the later answer.
  expect_rc follow-up-early-ack 0
  follow_json follow-up-early-ack 'all(.engines[0].rounds[]; .outcome == "pass" and .first_audio_lead_ms[0] <= -100 and -100 <= .first_audio_lead_ms[1])'
  expect_rc follow-up-merged-ack 2
  expect_no_line follow-up-merged-ack 'FAIL'
  follow_json follow-up-merged-ack 'all(.engines[0].rounds[]; .outcome == "unknown" and .first_audio_lead_ms == null)'
  expect_rc follow-up-overlay-ack 2
  expect_no_line follow-up-overlay-ack 'FAIL'
  follow_json follow-up-overlay-ack 'all(.engines[0].rounds[]; .outcome == "unknown" and .first_audio_lead_ms == null)'

  # A 4 s pause after each answer's first word, shorter than the 5 s of quiet that ends the last word
  # (D21): every round passes, each follow-up its gap after the answer's true end, not its first word.
  expect_rc follow-up-pause 0
  expect_no_line follow-up-pause 'FAIL'
  expect_no_line follow-up-pause 'UNKNOWN'
  mapfile -t deltas < <(follow_up_starts follow-up-pause)
  if ((${#deltas[@]} != 4)); then
    check_failed "follow-up-pause: the fake logged ${#deltas[@]} follow-ups, want 4"
  else
    for i in 0 1 2 3; do
      gap=$((i % 2 == 0 ? 7000 : 11000))
      ((deltas[i] >= gap && deltas[i] < gap + 2000)) \
        || check_failed "follow-up-pause: follow-up $((i + 1)) began ${deltas[i]} ms after the answer's true end, want $gap to $((gap + 2000)) ms"
    done
  fi
  # The recording 2 s behind the clock: the step finds each last word 2 s late, so it cannot play a
  # 7 s round's follow-up 7 s after it: those rounds are UNKNOWN (D21).
  expect_rc follow-up-lag 2
  expect_line follow-up-lag "UNKNOWN: follow-up gptlive round 1 (7 s): the step found the voice's last word too late to play the follow-up 7 s after it"
  expect_line follow-up-lag "UNKNOWN: follow-up gptlive round 3 (7 s): the step found the voice's last word too late to play the follow-up 7 s after it"
  expect_no_line follow-up-lag 'FAIL'
  for name in $follow_up_cases; do
    expect_restored "follow-up-$name"
  done
}

# Exchange's early acknowledgements, with a late-answer negative control. The separate sound starts
# 380 ms after the 200 ms chime begins; the real 240 ms PCM and acknowledgement are merged by the
# 150 ms detector, so their boundary is ambiguous and must not be mistaken for the later answer.
run_early_ack_cases() {
  launch early-ack pass,early-ack '' -- --question @question-long.wav --event-timeout 10
  launch early-ack-slow pass,early-ack,slow-first-answer '' -- --question @question-long.wav --event-timeout 10
  launch merged-ack pass,early-ack,real-wake-pcm '' -- --question @question-long.wav --event-timeout 10
  launch merged-ack-slow pass,early-ack,real-wake-pcm,slow-first-answer '' -- --question @question-long.wav --event-timeout 10
  launch overlay-ack pass,early-ack,real-wake-pcm,overlay-ack '' -- --question @question-long.wav --event-timeout 10
  launch slow-first-answer pass,slow-first-answer '' -- --question @question-long.wav --event-timeout 10
  launch early-chime-unsure late-chime,arecord-slow-start,no-capture-params '' -- --question @question.wav --event-timeout 10
}
check_early_ack_cases() {
  local name
  for name in early-ack early-ack-slow; do
    expect_rc "$name" 0
    expect_holds "$name" speech -1850
    expect_restored "$name"
  done
  for name in merged-ack merged-ack-slow overlay-ack; do
    expect_rc "$name" 2
    expect_line "$name" 'UNKNOWN: chime and speech cannot be separated'
    expect_no_line "$name" 'PASS: speech '
    expect_restored "$name"
  done
  expect_rc slow-first-answer 1
  expect_line slow-first-answer 'more than 3000 ms'
  expect_restored slow-first-answer
  expect_rc early-chime-unsure 2
  expect_line early-chime-unsure 'UNKNOWN: chime: its delay after wake_heard: '
  expect_restored early-chime-unsure
}

run_delivery_cases() {
for scenario in record-uncertain record-pending record-empty pause-said pause-late pause-split-later pause-pending no-settled settled-incomplete; do
  launch "delivery-$scenario" "delivery,live-render,$scenario" '' -- --question @question.wav --second-question @second.wav --event-timeout 10
done
launch delivery-pass 'delivery,live-render' '' -- --question @question.wav --second-question @second.wav --event-timeout 10
launch delivery-pause-foreign-settled 'delivery,live-render,pause-foreign-settled' '' -- --question @question.wav --second-question @second.wav --event-timeout 10
for scenario in pass no-ready held-said inside ack row-early stale-record ready-inside reply; do
  launch "late-$scenario" "late-answer,live-render,late-$scenario" '' -- --step late-answer --question @question.wav --go-ahead @go-ahead.wav --event-timeout 10 --answer-timeout 20
done
launch late-overdue 'late-answer,live-render,late-ack,late-overdue' '' -- --step late-answer --question @question.wav --go-ahead @go-ahead.wav --event-timeout 10 --answer-timeout 20
run_wake_text_cases
}

check_delivery_cases() {
expect_rc delivery-pass 0
expect_line delivery-pass 'PASS: exchange: the record confirms voice audio played'
expect_line delivery-pass 'PASS: exchange: the pause control recorded no cut words as heard'
expect_rc delivery-record-uncertain 1
expect_line delivery-record-uncertain 'FAIL: exchange: the answer was not confirmed heard'
expect_rc delivery-record-pending 1
expect_line delivery-record-pending 'still has pending words after 30 s'
expect_rc delivery-record-empty 2
expect_line delivery-record-empty 'UNKNOWN: exchange: the record holds no words of the voice'
expect_rc delivery-pause-said 1
expect_line delivery-pause-said 'FAIL: exchange: words the pause cut are recorded as heard'
python3 - "$root/delivery-pause-said/state/timeline.jsonl" "$root/delivery-pause-said/state/pause-said-row-at" <<'PY' \
  || check_failed 'delivery-pause-said: the earlier-release row did not start before the second first_audio'
import json, pathlib, sys
items = [json.loads(line) for line in open(sys.argv[1])]
first = sorted(i["due"] for i in items if i.get("kind") == "timing" and i.get("event") == "first_audio")
if len(first) < 2 or int(pathlib.Path(sys.argv[2]).read_text()) >= first[1]:
    raise SystemExit(1)
PY
expect_rc delivery-pause-late 2
expect_line delivery-pause-late 'UNKNOWN: exchange: the pause came too late'
# The cut answer's second run is recorded as heard 1,000 ms after the pause, after a read that saw
# only its first run under uncertain: judged on the read after delivery_settled, it fails.
expect_rc delivery-pause-split-later 1
expect_line delivery-pause-split-later 'FAIL: exchange: words the pause cut are recorded as heard'
expect_rc delivery-pause-pending 1
expect_line delivery-pause-pending 'FAIL: exchange: exchange 2 still has pending words once the unit wrote its record'
# No delivery_settled: the record of the paused conversation cannot be shown complete.
expect_rc delivery-no-settled 2
expect_line delivery-no-settled 'UNKNOWN: exchange: no delivery_settled line for exchange 2 within 30 s'
# An earlier conversation's line, for exchange 1, comes 300 ms after the pause; the cut answer's said
# run comes 300 ms after the first read begun after that line. The line covers none of exchange 2's
# rows, so the step reads on and fails on the run (Sol's sixth review of #274).
expect_rc delivery-pause-foreign-settled 1
expect_line delivery-pause-foreign-settled 'FAIL: exchange: words the pause cut are recorded as heard'
# exchange 2's own line says a delivery write was lost: its record is incomplete.
expect_rc delivery-settled-incomplete 2
expect_line delivery-settled-incomplete 'UNKNOWN: exchange: the unit could not store every delivery row of exchange 2; its record is incomplete'
expect_rc late-pass 0
expect_line late-pass 'PASS: late-answer: the answer was held'
expect_rc late-no-ready 1
expect_line late-no-ready 'FAIL: late-answer: no voice_answer_ready'
expect_rc late-held-said 1
expect_line late-held-said 'FAIL: late-answer: held words were recorded as said after the session ended'
expect_rc late-inside 2
expect_line late-inside 'UNKNOWN: late-answer: the backend answered inside the exchange and held no answer within 20 s; run the step again'
# An acknowledgement inside the exchange is not the answer: the late answer is held and passes.
expect_rc late-ack 0
expect_line late-ack 'PASS: late-answer: the answer was held'
expect_no_line late-ack 'answered inside the exchange'
# The answer comes after the 20 s deadline, after an acknowledgement inside the exchange: one
# question per run, so no later question can take its ready.
expect_rc late-overdue 2
expect_line late-overdue 'UNKNOWN: late-answer: the backend answered inside the exchange and held no answer within 20 s'
# The held row comes before the deadline and its ready 3 s later, after it: the ready is the answer's.
expect_rc late-row-early 0
expect_line late-row-early 'PASS: late-answer: the answer was held'
# A record read begun before the row returns empty after the deadline; the row and its ready came
# before it: the step reads again and passes.
expect_rc late-stale-record 0
expect_line late-stale-record 'PASS: late-answer: the answer was held'
[[ -s $root/late-stale-record/state/stale-read ]] || check_failed 'late-stale-record: no record read returned empty across the deadline'
# An answer announced inside its own exchange fails.
expect_rc late-ready-inside 1
expect_line late-ready-inside 'FAIL: late-answer: voice_answer_ready did not follow exchange_end'
# An agent's reply in the session is announced inside the exchange: no ready of the session can be
# told to be the answer's.
expect_rc late-reply 2
expect_line late-reply "UNKNOWN: late-answer: the session holds held results besides the answer (agent replies or another exchange's words: 1)"
for name in delivery-pass delivery-record-uncertain delivery-record-pending delivery-record-empty delivery-pause-said delivery-pause-late delivery-pause-split-later delivery-pause-pending delivery-no-settled delivery-pause-foreign-settled delivery-settled-incomplete late-pass late-no-ready late-held-said late-inside late-ack late-overdue late-row-early late-stale-record late-ready-inside late-reply; do
  expect_restored "$name"
done
python3 - "$root/delivery-pause-late/state/timeline.jsonl" <<'PY' \
  || check_failed 'delivery-pause-late: the injected stop was not 900 ms after the second first_audio'
import json, sys
items = [json.loads(line) for line in open(sys.argv[1])]
first = sorted(i["due"] for i in items if i.get("kind") == "timing" and i.get("event") == "first_audio")
stops = [i["due"] for i in items if i.get("kind") == "timing" and i.get("event") == "stop"]
if len(first) < 2 or first[1] + 900 not in stops:
    raise SystemExit(1)
PY
check_wake_text_cases
}

# The wake-text step (c-wake-pi): what the unit told the voice at the wake of each of the three
# states c-wake names, read from the journal's wake_told line and weighed against the held results
# the record holds. Each case runs the whole step, its three recorder sessions one after another, so
# a case whose held state fails never reaches the cut state. The delivery section runs them, at the
# Pi's pace, as it runs late-answer's (pi_pace).
readonly wake_text_scenarios=(no-line held-nothing no-count held-2 first-held first-count first-no-count
  dgagent twice other-session dropped decided cut-decided-first second-held cut-nothing late-wake
  two-wakes two-speeches two-rows held-0 no-answer spoke-inside first-words same-session no-exchange
  person-session cut-part-decided cut-part-later decided-after-wake)
run_wake_text_cases() {
local scenario
launch wake-text-pass wake-text '' -- --step wake-text \
  --question @question.wav --go-ahead @go-ahead.wav --event-timeout 10 --answer-timeout 20
for scenario in "${wake_text_scenarios[@]}"; do
  launch "wake-text-$scenario" "wake-text,wake-text-$scenario" '' -- --step wake-text \
    --question @question.wav --go-ahead @go-ahead.wav --event-timeout 10 --answer-timeout 20
done
# The journal holds no timing line, and the unit offers no test sessions: the fake's own tokens.
for scenario in no-timing no-test-sessions; do
  launch "wake-text-$scenario" "wake-text,$scenario" '' -- --step wake-text \
    --question @question.wav --go-ahead @go-ahead.wav --event-timeout 10 --answer-timeout 20
done
}

# wake_told_count NAME SESSION: how many wake_told lines the fake wrote for SESSION in case NAME. A
# case of a line that is wrong, missing or written twice shows nothing unless the fake wrote what
# the case says it did.
wake_told_count() {
  python3 - "$root/$1/state/timeline.jsonl" "$2" <<'PY'
import json, sys
items = [json.loads(line) for line in open(sys.argv[1]) if line.strip()]
print(sum(1 for i in items if i.get("kind") == "timing" and i.get("event") == "wake_told"
          and i.get("session_id") == sys.argv[2]))
PY
}

check_wake_text_cases() {
local name count
# 1. The three states, each in a session of its own, each wake's line as the spec names it.
expect_rc wake-text-pass 0
expect_exact_line wake-text-pass 'PASS: wake-text nothing-held: the wake told gptlive nothing-held with the count 0, and the record holds no word of the voice'
expect_exact_line wake-text-pass 'PASS: wake-text held: the wake told gptlive held with the count 1, the one late answer the step set up'
expect_exact_line wake-text-pass 'PASS: wake-text cut: the wake told gptlive held with the count 1, the one late answer the step set up'
# One session for each state, ended by a pause before the next began: three questions, a go-ahead
# for the held and the cut state, and a pause of each state's own recording session.
count=$(grep -c "$root/wake-text-pass/question.wav" "$root/wake-text-pass/state/aplay.log" 2>/dev/null)
[[ $count == 3 ]] || check_failed "wake-text-pass: the step played ${count:-no} questions, want 3"
count=$(grep -c "$root/wake-text-pass/go-ahead.wav" "$root/wake-text-pass/state/aplay.log" 2>/dev/null)
[[ $count == 2 ]] || check_failed "wake-text-pass: the step played ${count:-no} go-aheads, want 2"
count=$(grep -c . "$root/wake-text-pass/state/pauses.log" 2>/dev/null)
[[ $count == 3 ]] || check_failed "wake-text-pass: the step paused ${count:-no} recording sessions, want 3"
# Each resume a test span, and the exit deletes the three sessions and no other (the sessions.json
# check below, for every case). That the fake opened the three as test sessions is this check's
# control: a step that opened none would delete none.
count=$(grep -cx test "$root/wake-text-pass/state/resumes.log" 2>/dev/null)
[[ $count == 3 && $(grep -c . "$root/wake-text-pass/state/resumes.log" 2>/dev/null) == 3 ]] \
  || check_failed "wake-text-pass: the step resumed otherwise than as 3 test spans: $(paste -sd ' ' "$root/wake-text-pass/state/resumes.log" 2>/dev/null)"
for name in session-1 session-2 session-3; do
  expect_exact_line wake-text-pass "PASS: wake-text: cleanup: deleted test session $name"
  grep -Fxq "$name" "$root/wake-text-pass/state/deleted.log" 2>/dev/null \
    || check_failed "wake-text-pass: the fake holds no delete of $name"
done
count=$(grep -c . "$root/wake-text-pass/state/deleted.log" 2>/dev/null)
[[ $count == 3 ]] || check_failed "wake-text-pass: the step deleted ${count:-no} sessions, want the three it opened: $(paste -sd ' ' "$root/wake-text-pass/state/deleted.log" 2>/dev/null)"
# 2. The held wake told its voice and wrote no line: a missing line is never a pass.
expect_rc wake-text-no-line 1
expect_line wake-text-no-line 'FAIL: wake-text held: the wake came and wrote no line of what it told its voice'
count=$(wake_told_count wake-text-no-line session-2)
[[ $count == 1 ]] || check_failed "wake-text-no-line: the fake wrote $count lines for the held state's session, want the question's wake's alone"
# 3. It says nothing-held with 0: the voice is told nothing is held while an answer waits.
expect_rc wake-text-held-nothing 1
expect_line wake-text-held-nothing "FAIL: wake-text held: the wake's line says nothing-held, not held"
# 4. It says held and gives no count: a line with none must never read as 0.
expect_rc wake-text-no-count 1
expect_line wake-text-no-count "FAIL: wake-text held: the wake's line gives no count of held results"
# 5. It says held with 2, where the record holds one row of words, so at most one result.
expect_rc wake-text-held-2 1
expect_line wake-text-held-2 "FAIL: wake-text held: the wake's line says 2 held results, more than the record's rows of words (1)"
# 6. The wake of the new session, which holds nothing, says held 1.
expect_rc wake-text-first-held 1
expect_line wake-text-first-held "FAIL: wake-text nothing-held: the wake's line says held, not nothing-held"
# 7. The line names the other voice.
expect_rc wake-text-dgagent 1
expect_line wake-text-dgagent "FAIL: wake-text held: the wake's line names the voice dgagent, not gptlive"
# 8. Two lines for one wake: which of them it told its voice cannot be said.
expect_rc wake-text-twice 1
expect_line wake-text-twice 'FAIL: wake-text held: the wake wrote 2 lines of what it told its voice, not one'
count=$(wake_told_count wake-text-twice session-2)
[[ $count == 3 ]] || check_failed "wake-text-twice: the fake wrote $count lines for the held state's session, want the question's wake's and the go-ahead's twice"
# 9. The line carries another session's id, so it is no line of this wake.
expect_rc wake-text-other-session 1
expect_line wake-text-other-session 'FAIL: wake-text held: the wake came and wrote no line of what it told its voice'
count=$(wake_told_count wake-text-other-session session-9)
[[ $count == 1 ]] || check_failed "wake-text-other-session: the fake wrote $count lines for another session, want 1"
# 10. The voice journal dropped lines, so a line this step reads can be among them: UNKNOWN, at the
# first state's own read.
expect_rc wake-text-dropped 2
expect_line wake-text-dropped 'UNKNOWN: voice timing log: cannot read the journal of ghost-wispr.service'
expect_line wake-text-dropped "the service's voice journal dropped 3 lines"
# 11. The cut answer's delivery is decided before its wake, so the first read begun after the wake
# finds it decided: the step cannot tell that the wake cut one.
expect_rc wake-text-decided 2
expect_line wake-text-decided "UNKNOWN: wake-text cut: the first read begun after the wake's line found the late answer decided, not pending"
expect_line wake-text-decided 'run the step again'
# 12. An agent's reply waits beside the answer, so the record holds a second held result: the count
# the line must give is not the one the step set up.
expect_rc wake-text-second-held 2
expect_line wake-text-second-held 'UNKNOWN: wake-text held: the session holds 1 held results the step did not set up'
# 13. The cut wake's line says nothing-held, main's old fault: the voice is told that nothing is
# held while its answer is undecided.
expect_rc wake-text-cut-nothing 1
expect_line wake-text-cut-nothing "FAIL: wake-text cut: the wake's line says nothing-held, not held"
# 14. voice_wake is stamped by the hub as it broadcasts it, behind the loop's effects queue, and the
# line as the telling ends on another goroutine: the line can be the older of the two, and the step
# must still read it, since it counts the lines of the clip that woke the voice.
expect_rc wake-text-late-wake 0
expect_exact_line wake-text-late-wake 'PASS: wake-text held: the wake told gptlive held with the count 1, the one late answer the step set up'
# 15. A second wake since the clip began: no line can be read as the first wake's.
expect_rc wake-text-two-wakes 2
expect_line wake-text-two-wakes 'UNKNOWN: wake-text held: 2 wakes came since the clip began'
# 16. The answer stands in two rows and the line says 2: the voice may have given it in two
# speeches, each a held result of its own, which the record does not say.
expect_rc wake-text-two-speeches 2
expect_line wake-text-two-speeches "UNKNOWN: wake-text held: the wake's line says 2 held results, which the 2 rows of words in the record allow"
# 17. The same two rows, and the line says 1: one answer in one speech.
expect_rc wake-text-two-rows 0
expect_exact_line wake-text-two-rows 'PASS: wake-text held: the wake told gptlive held with the count 1, the one late answer the step set up'
# 18. It says held with 0 while the late answer waits: a count no answer can give.
expect_rc wake-text-held-0 1
expect_line wake-text-held-0 "FAIL: wake-text held: the wake's line says 0 held results, where the one late answer waits"
# 19. The journal holds no timing line at all: the wake's missing line still fails, never UNKNOWN.
expect_rc wake-text-no-timing 1
expect_line wake-text-no-timing 'FAIL: wake-text nothing-held: the wake came and wrote no line of what it told its voice'
# 20. The nothing-held wake's line says nothing-held and counts 1.
expect_rc wake-text-first-count 1
expect_line wake-text-first-count "FAIL: wake-text nothing-held: the wake's line says 1 held results, not 0"
#     It gives no count there: a missing count is no 0.
expect_rc wake-text-first-no-count 1
expect_line wake-text-first-no-count "FAIL: wake-text nothing-held: the wake's line gives no count of held results"
# 21. The held question gets no answer: the step set no state up, UNKNOWN.
expect_rc wake-text-no-answer 2
expect_line wake-text-no-answer "UNKNOWN: wake-text held: no late answer in the state's own form in the record within 20 s; run the step again"
# 22. The cut answer is decided at the first read that holds it: no wake can be shown to cut it.
expect_rc wake-text-cut-decided-first 2
expect_line wake-text-cut-decided-first 'UNKNOWN: wake-text cut: the first read that held the late answer had its delivery decided in 1 of its 1 rows of words'
# A wake that tells only the decided words writes the line of a wake that tells them all, so a decided
# row beside the pending one is UNKNOWN, whether the first read holds it or it comes later.
expect_rc wake-text-cut-part-decided 2
expect_line wake-text-cut-part-decided 'UNKNOWN: wake-text cut: the first read that held the late answer had its delivery decided in 1 of its 2 rows of words'
expect_rc wake-text-cut-part-later 2
expect_line wake-text-cut-part-later "UNKNOWN: wake-text cut: the first read begun after the wake's line found the late answer decided, not pending"
# The answer is decided after voice_wake and before the wake reads the record.
expect_rc wake-text-decided-after-wake 2
expect_line wake-text-decided-after-wake "UNKNOWN: wake-text cut: the first read begun after the wake's line found the late answer decided, not pending"
# 23. The voice answered inside the held question's exchange: its words are no late answer.
expect_rc wake-text-spoke-inside 2
expect_line wake-text-spoke-inside 'UNKNOWN: wake-text held: the backend answered inside the exchange, so its words are no late answer; run the step again'
# 24. Words of the voice in the new session, whose wake must find none.
expect_rc wake-text-first-words 2
expect_line wake-text-first-words 'UNKNOWN: wake-text nothing-held: the record holds words of the voice in a session whose wake must find none; run the step again'
# 25. The held question goes on in the session the nothing-held state's pause ended.
expect_rc wake-text-same-session 2
expect_line wake-text-same-session 'UNKNOWN: wake-text held: the question went on in the recorder session of the state before it'
# 26. A unit with no test sessions: refused before any change, as its sessions would leave the unit.
expect_rc wake-text-no-test-sessions 1
expect_line wake-text-no-test-sessions "REFUSED: this unit's build has no test sessions (GET /api/openapi.json lists no test_session on POST /api/resume)"
expect_untouched wake-text-no-test-sessions
[[ ! -e $root/wake-text-no-test-sessions/state/resumes.log ]] \
  || check_failed 'wake-text-no-test-sessions: the driver resumed capture before it read test-session support'
# 27. The first state ends before it names its session: the exit still deletes it, from /ws.
expect_rc wake-text-no-exchange 1
expect_line wake-text-no-exchange 'FAIL: wake-text nothing-held: no voice exchange for the question'
expect_exact_line wake-text-no-exchange 'PASS: wake-text: cleanup: deleted test session session-1'
# 28. A person's own session started while the step ran: the step passes, names it, and leaves it.
expect_rc wake-text-person-session 0
expect_line wake-text-person-session 'NOTE: wake-text: cleanup: left session person-1 on the unit: it is no test session'
for name in wake-text-pass "${wake_text_scenarios[@]/#/wake-text-}" wake-text-no-timing; do
  expect_restored "$name"
  # The step prints no word of the room, of a clip or of an answer, in a verdict or in an error.
  expect_no_line "$name" 'The weather is fine'
  expect_no_line "$name" 'fictional bridge'
  # Whatever the verdict, the exit deletes every session the run opened, and only those: the one
  # the unit held before the step stays, as does a person's.
  python3 - "$root/$name/state/sessions.json" "$name" <<'PY' || check_failed "$name: the fake holds a session the step opened after its exit, or lost one it must keep: $(jq -c '[.[].id]' "$root/$name/state/sessions.json" 2>/dev/null)"
import json, sys
kept = ["earlier-1", "person-1"] if sys.argv[2] == "wake-text-person-session" else ["earlier-1"]
raise SystemExit(0 if [s["id"] for s in json.load(open(sys.argv[1]))] == kept else 1)
PY
done
}

# The voice socket is opened only by a question, and closes on pause. The other fake sockets remain
# open: they prove the reader can still see this unit after the voice socket disappears. A unit that
# keeps the voice socket open must fail, and unreadable or ownerless socket output must be UNKNOWN.
# The steps section runs them (run_steps_cases), each alone, at the Pi's pace (pi_pace).
run_vendor_cases() {
local vendor_args="--step pause-closes-vendors --question @question.wav --rig-mic $rig --event-timeout 60"
# The 500 ms measurement must not compete with the other fake Pi cases.
wait
# shellcheck disable=SC2086
launch vendor-pass vendor-close,stop-rounds-20 yes -- $vendor_args --engine gptlive --engine dgagent
wait
# shellcheck disable=SC2086
launch vendor-stuck vendor-close,vendor-stuck,stop-rounds-20 yes -- $vendor_args --engine gptlive
wait
# shellcheck disable=SC2086
launch vendor-stuck-no-bytes vendor-close,vendor-stuck,vendor-no-bytes,stop-rounds-20 yes -- $vendor_args --engine dgagent
wait
# shellcheck disable=SC2086
launch vendor-blind vendor-close,vendor-ss-blind,stop-rounds-20 yes -- $vendor_args --engine dgagent
wait
# shellcheck disable=SC2086
launch vendor-ss-error vendor-close,vendor-ss-error,stop-rounds-20 yes -- $vendor_args --engine gptlive
wait
# shellcheck disable=SC2086
launch vendor-missing vendor-close,vendor-missing,stop-rounds-20 yes -- $vendor_args --engine dgagent
wait
# shellcheck disable=SC2086
launch vendor-audio-drain vendor-close,stop-rounds-20,drain yes -- $vendor_args --engine gptlive
wait
# shellcheck disable=SC2086
launch vendor-silent vendor-close,stop-rounds-20,silent yes -- $vendor_args --engine dgagent
wait
# shellcheck disable=SC2086
launch vendor-slow vendor-close,vendor-ss-slow,stop-rounds-20 yes -- $vendor_args --engine gptlive
wait
launch vendor-needs pass '' -- --step pause-closes-vendors
}

check_vendor_cases() {
local name
expect_rc vendor-pass 0
expect_line vendor-pass 'PASS: pause-closes-vendors gptlive: 20 rounds'
expect_line vendor-pass 'PASS: pause-closes-vendors dgagent: 20 rounds'
[[ $(grep -c '^NOTE: pause-closes-vendors gptlive round [0-9]*: socket closed' "$root/vendor-pass/out") == 20 ]] \
  || check_failed 'vendor-pass: GPT-Live did not time all 20 rounds'
[[ $(grep -c '^NOTE: pause-closes-vendors dgagent round [0-9]*: socket closed' "$root/vendor-pass/out") == 20 ]] \
  || check_failed 'vendor-pass: Deepgram did not time all 20 rounds'
expect_restored vendor-pass
expect_rc vendor-stuck 1
expect_line vendor-stuck 'FAIL: pause-closes-vendors gptlive round 1:'
expect_line vendor-stuck 'socket'
expect_restored vendor-stuck
expect_rc vendor-stuck-no-bytes 1
expect_line vendor-stuck-no-bytes 'FAIL: pause-closes-vendors dgagent round 1:'
expect_line vendor-stuck-no-bytes 'socket'
expect_restored vendor-stuck-no-bytes
for name in vendor-blind vendor-ss-error vendor-missing vendor-silent; do
  expect_rc "$name" 2
  expect_line "$name" 'UNKNOWN:'
  expect_no_line "$name" 'PASS: pause-closes-vendors'
  expect_restored "$name"
done
expect_rc vendor-slow 2
expect_line vendor-slow 'UNKNOWN: pause-closes-vendors gptlive round 1: the voice socket closed by'
expect_no_line vendor-slow 'PASS: pause-closes-vendors'
expect_restored vendor-slow
expect_rc vendor-audio-drain 1
expect_line vendor-audio-drain 'FAIL: pause-closes-vendors gptlive round 1: sound continued'
expect_restored vendor-audio-drain
expect_rc vendor-needs 2
expect_line vendor-needs 'UNKNOWN: pause-closes-vendors needs:'
expect_untouched vendor-needs
}
# ---- the runs ----

# Each section's cases (run_SECTION_cases) and their checks (check_SECTION_cases), which "the run"
# below calls.

run_steps_cases() {
# The exchange step (the default), on GPT-Live and the exchange loop: a full pass and its failures.
# Held results need slice 3; --go-ahead must refuse before any change, even with --keep.
launch pass pass '' -- --question @question.wav --event-timeout 10
launch exchange-no-gptlive pass,no-gptlive '' -- --question @question.wav --event-timeout 10
# The pass with the question's aplay starting the clip 700 ms after the driver started it
# (aplay-late-question): the delay's interval is at least that much wider, and still holds the
# fake's true delay, under the 3 s bound: PASS.
launch pass-aplay-late pass,aplay-late-question '' -- --question @question.wav --event-timeout 10
# The first exchange of a meeting session on a build up to 6e44ac48 (late-first-wake), whose
# voice_wake and voice_exchange_started came only once that session started, after the chime and the
# speech; and a build that logs no voice timing line (no-timing), so no wake_heard.
launch late-first-wake pass,late-first-wake '' -- --question @question.wav --event-timeout 10
launch exchange-no-timing pass,no-timing '' -- --question @question.wav --event-timeout 10
# The restore's stop finds a service whose shutdown hangs: it takes SIGTERM (and SIGCONT) but goes
# on running, as does a process the kernel holds in uninterruptible sleep. systemd sends SIGKILL
# after its stop timeout and the stop succeeds: the run must pass. The unit's stop timeout is the
# user manager's 90 s default, which the checks hold the fake to; this case shortens the fake's to
# 2 s (stop-timeout-2), since the driver waits for the stop whatever its length.
launch pass-slow-exit pass,slow-exit,stop-timeout-2 '' -- --question @question.wav --event-timeout 10
# The restore's stop finds the service stopped (SIGSTOP): the SIGCONT systemd sends right after
# SIGTERM lets it end at once, with no SIGKILL.
launch pass-stopped-at-stop pass,stopped-at-stop '' -- --question @question.wav --event-timeout 10
launch go-ahead go-ahead '' -- --question @question.wav --go-ahead @go-ahead.wav --keep --event-timeout 10
launch keep pass '' -- --question @question.wav --keep --event-timeout 10
launch no-spoken no-spoken '' -- --question @question.wav --event-timeout 2
launch spoken-words spoken-words '' -- --question @question.wav --event-timeout 10
launch other-session other-session '' -- --question @question.wav --event-timeout 10
launch ws-silent ws-silent '' -- --question @question.wav --event-timeout 2
launch silent silent '' -- --question @question.wav --event-timeout 10
launch late-chime late-chime '' -- --question @question.wav --event-timeout 10
launch slow-speech pass '' -- --question @question.wav --event-timeout 10 --speech-ms 300
# The pass with the question's aplay starting the clip 2 s after the driver started it
# (slow-aplay-question), against a 1 s speech bound: the speech came 0.7 s after the question ended,
# but the driver knows only that the question ended between 0.3 s after it started aplay and when
# aplay returned, so the delay may be over 2 s: UNKNOWN, never the PASS of a delay from aplay's
# return alone.
launch slow-start-speech pass,slow-aplay-question '' -- --question @question.wav --event-timeout 10 --speech-ms 1000
# The late chime with an arecord that reads 1.5 s after its header (arecord-slow-start): every early
# bound is 1.5 s early, so the recording cannot show that the chime came over 400 ms after wake_heard,
# nor which sound it is: UNKNOWN, never the FAIL of the late bound alone.
# With no capture substream that names arecord (no-capture-params), so the early bounds come from the
# start alone.
launch late-chime-unsure late-chime,arecord-slow-start,no-capture-params '' -- --question @question.wav --event-timeout 10
launch pause-fails pause-fails '' -- --question @question.wav --event-timeout 10

# Refusals: each happens before any change.
launch session-active session-active '' -- --question @question.wav
launch leftover pass '' "$original_env"$'\nGHOST_WISPR_MIC_DEVICE=Loopback' -- --question @question.wav
launch no-loopback no-loopback '' -- --question @question.wav

# Steps that lack what they need.
launch wake-needs pass '' -- --step wake-sound --calls 2
launch ask-agent-needs pass '' -- --step ask-agent
run_vendor_cases

# states (c-states-pi): a pass; the light at (200, 0, 0) by hand while recording, the check's negative
# control; a ring that stays unmuted in closed; a socket to Deepgram while listening; the Envoy hub's
# sockets growing while listening; core dumps on; a build with no listener; and the step's needs.
readonly states_args='--step states --phrase @phrase.wav --speech @speech.wav --hub-seconds 1 --event-timeout 10'
for scenario in pass light-dim ring-stuck vendor-socket hub-chatty core-on no-listener-build; do
  # shellcheck disable=SC2086 # The arguments are words.
  launch_person "states-$scenario" "$scenario" -- $states_args
done
# A listener whose spotter loads only after more status reads than the step makes before its first
# pause (listener-late), with time enough to read them.
# shellcheck disable=SC2086
launch_person states-listener-late listener-late -- ${states_args/--event-timeout 10/--event-timeout 30}
launch states-needs pass '' -- --step states
# listener-cpu (c-listener-cpu): a pass on 4 threads, the check's control setting; a listener that
# takes 60 % of a core; a listener whose spotter loads late (listener-late), as a 4-thread spotter on
# the Pi did (a pause before then closes the microphone for good), alone and with the unit's answers
# that say ready cut short or followed by bytes that are no JSON; one never ready, the wait's
# control; and a build whose /api/status does not say.
readonly cpu_args=(--step listener-cpu --speech @speech.wav --cpu-seconds 2 --threads 4)
launch listener-cpu pass '' -- "${cpu_args[@]}" --event-timeout 10
launch listener-cpu-hot listener-hot '' -- --step listener-cpu --speech @speech.wav --cpu-seconds 2 --event-timeout 10
launch listener-cpu-late listener-late '' -- "${cpu_args[@]}" --event-timeout 30
launch listener-cpu-truncated listener-late,status-truncated '' -- "${cpu_args[@]}" --event-timeout 30
launch listener-cpu-garbage listener-late,status-garbage '' -- "${cpu_args[@]}" --event-timeout 30
launch listener-cpu-never listener-never '' -- "${cpu_args[@]}" --event-timeout 10
launch listener-cpu-no-field no-listener-ready '' -- "${cpu_args[@]}" --event-timeout 10
# A listener not ready by the deadline whose answer, 4 s late, says ready: the read the wait makes
# with 3 s left gives up at the deadline, and a late answer would count for nothing.
launch listener-cpu-slow listener-never,status-slow '' -- "${cpu_args[@]}" --event-timeout 3
# The late listener's own control: the driver with its wait for the listener taken out, beside the
# files it reads from its directory, pauses before the listener is ready and fails as the Pi did.
mkdir -p "$root/no-wait"
cp -- "$repo_root/deploy/pi/pi-lib.sh" "$repo_root/deploy/pi/recording-times.awk" "$root/no-wait/"
# shellcheck disable=SC2016 # The line is the driver's, matched literally.
grep -Fvx '  [[ $1 == off ]] || wait_listener_ready' "$driver" >"$root/no-wait/accept-voice.sh"
(($(wc -l <"$driver") - $(wc -l <"$root/no-wait/accept-voice.sh") == 1)) \
  || check_failed 'the no-wait control: the driver has no one line that calls wait_listener_ready'
case_driver[listener-cpu-no-wait]=$root/no-wait/accept-voice.sh
launch listener-cpu-no-wait listener-late '' -- "${cpu_args[@]}" --event-timeout 10

# measure-echo (c-m1-echo), with a person at the Pi, on the unit's own Jabra and .env: a pass, whose
# fake transcript holds known counts of each text's words; a transcript that holds none of the
# laptop's words (the check's negative control); the unit's speech failing once a test session is
# open, with no USB capture stream to read; Deepgram's stream dropping during the Jabra's speech; a
# Jabra that sends audio while its ring shows Muted, readers it does not cut off, sessions that end
# 1.5 s after the pause, and the paused listener on, so that a pause leaves capture listening where
# the step found it closed; SIGTERM while the readers' part is under way; no person; a unit whose
# build has no test sessions; a person's resume during the Jabra's speech, which opens an ordinary
# session the step must leave and not count; a reading text that is the known speech, which leaves
# no reader's word to score; a readers' part whose transcript holds only the Jabra's speech, heard
# whole, against a reading text that shares a line with it; and the step's needs, where it said
# "not in this build", with other steps' options it accepts.
# Each line plays 1 s in the fake, so the Jabra's 3 s are its two lines and the first again: the echo
# share counts against the lines it played, not the text once.
readonly echo_args='--step measure-echo --played-text @echo.txt --read-text @read.txt --played-seconds 3 --event-timeout 20'
readonly echo_listener_env=${original_env/GHOST_WISPR_VOICE_ENABLED=false/GHOST_WISPR_VOICE_ENABLED=true}$'\nGHOST_WISPR_VOICE_PAUSED_LISTENER=true'
# shellcheck disable=SC2086 # The arguments are words.
launch_person echo-pass pass -- $echo_args
# shellcheck disable=SC2086
launch_person echo-blind control-blind -- $echo_args
# shellcheck disable=SC2086
launch_person echo-tts-fails tts-fails,jabra-no-stream -- $echo_args
# shellcheck disable=SC2086
launch_person echo-drop deepgram-drop -- $echo_args
# shellcheck disable=SC2086
launch_person echo-listening readers-heard,jabra-streams-muted,slow-session-end "$echo_listener_env" -- $echo_args
# shellcheck disable=SC2086
launch_person echo-term term-readers -- $echo_args
# shellcheck disable=SC2086
launch echo-no-person pass '' -- $echo_args
# shellcheck disable=SC2086
launch_person echo-no-test-sessions no-test-sessions -- $echo_args
# shellcheck disable=SC2086
launch_person echo-ordinary ordinary-resume -- $echo_args
launch_person echo-same-texts pass -- --step measure-echo --played-text @echo.txt --read-text @echo.txt --played-seconds 3 --event-timeout 20
launch_person echo-loudspeaker-only readers-silent,jabra-heard-whole -- --step measure-echo --played-text @echo.txt --read-text @read-overlap.txt --played-seconds 3 --event-timeout 20
launch echo-needs pass '' -- --step measure-echo --engine gptlive --script x

# wake-sound: a pass; a pass while the rig recording runs 1 s behind for a while, which the driver's
# clock must not take for a late chime; an overrun that loses 250 ms just before the chime, which
# leaves its early bound 250 ms early, before the 100 ms the chime may lead wake_heard: whether it
# is the wake sound or a sound before it is not known, so UNKNOWN, never PASS; the chime 380 ms after
# wake_heard (the verification's negative control: a median over 300 ms) and 600 ms (a call over
# 400 ms); no person; a journal the driver cannot read; a loud room; a rig microphone that is not
# connected.
launch wake pass yes -- --step wake-sound --calls 3 --question @question.wav --rig-mic "$rig" --event-timeout 10
launch wake-lag arecord-lag yes -- --step wake-sound --calls 1 --question @question.wav --rig-mic "$rig" --event-timeout 10
launch wake-overrun arecord-overrun yes -- --step wake-sound --calls 1 --question @question.wav --rig-mic "$rig" --event-timeout 10
# A pass whose arecord lands its second and third writes 33 ms after the clock reads that set them
# (arecord-write-stall): no two of its clock reads are 61 ms apart, yet a sample waits about 70 ms
# unwritten, past the Pi's buffer. The fake must report that overrun and the driver name it, so
# that no anchor bounds a later time from below by a buffer the sample outstayed: no FAIL.
launch wake-write-stall arecord-write-stall yes -- --step wake-sound --calls 1 --question @question.wav --rig-mic "$rig" --event-timeout 10
launch wake-median wake-380 yes -- --step wake-sound --calls 3 --question @question.wav --rig-mic "$rig" --event-timeout 10
# The median control with an arecord that reads 1.5 s after its header: a median over 300 ms at the
# late bounds may be under it at the early ones: UNKNOWN, never FAIL. The pass with the service's
# wall clock stepped 1 s forward as the call begins (realtime-step): every time the driver compares
# is on the monotonic clock, so still a pass; timed by the service's wall times, the wake sound
# came about 1 s before wake_heard.
launch wake-median-unsure wake-380,arecord-slow-start,no-capture-params yes -- --step wake-sound --calls 3 --question @question.wav --rig-mic "$rig" --event-timeout 10
# The same with the capture substream known, and the chime 600 ms after wake_heard (late-chime): the
# header-only reads bound the early times, within the 271 ms a sample can stay unwritten with a
# 250 ms buffer (capture-buffer-250), so the median control fails, its median no less than about
# 327 ms. An anchor read while arecord lags tightens the early bounds by the lag: past 71 ms, the
# longest call is over 400 ms even at its early bound, and the step FAILs on it first, as it does
# with the file kept 100 ms behind (arecord-behind-100), as a loaded machine can hold arecord.
# Either FAIL is the control's; its early bound never passes the true 600 ms.
launch wake-median-slow-read late-chime,arecord-slow-start,capture-buffer-250 yes -- --step wake-sound --calls 3 --question @question.wav --rig-mic "$rig" --event-timeout 10
launch wake-median-slow-read-behind late-chime,arecord-slow-start,capture-buffer-250,arecord-behind-100 yes -- --step wake-sound --calls 3 --question @question.wav --rig-mic "$rig" --event-timeout 10
launch wake-realtime-step pass,realtime-step yes -- --step wake-sound --calls 1 --question @question.wav --rig-mic "$rig" --event-timeout 10
launch wake-max late-chime yes -- --step wake-sound --calls 2 --question @question.wav --rig-mic "$rig" --event-timeout 10
launch wake-no-person pass '' -- --step wake-sound --calls 2 --question @question.wav --rig-mic "$rig"
launch wake-blind journal-blind yes -- --step wake-sound --calls 2 --question @question.wav --rig-mic "$rig" --event-timeout 10
launch wake-loud loud-room yes -- --step wake-sound --calls 2 --question @question.wav --rig-mic "$rig" --event-timeout 10
launch wake-no-rig no-rig yes -- --step wake-sound --calls 2 --question @question.wav --rig-mic "$rig"
# A build that writes no voice timing line, restarted from one that did: the timing steps read
# nothing from the process they run against, which is UNKNOWN.
launch wake-no-timing no-timing,earlier-timing yes -- --step wake-sound --calls 1 --question @question.wav --rig-mic "$rig" --event-timeout 3
launch wake-earlier-boot no-timing,earlier-boot yes -- --step wake-sound --calls 1 --question @question.wav --rig-mic "$rig" --event-timeout 3
launch wake-earlier-run no-timing,earlier-run yes -- --step wake-sound --calls 1 --question @question.wav --rig-mic "$rig" --event-timeout 3
launch wake-verbose verbose-journal yes -- --step wake-sound --calls 1 --question @question.wav --rig-mic "$rig" --event-timeout 10

# reach: a pass; no reach (the negative control); a token with scopes; the unit's session gone. The
# step's own control, run first, must catch a blind probe: a proxy that answers every address 200
# and greets every TCP connection with a NATS INFO (proxy-all), a hub that reports every session id
# live (hub-all-live), and an ss that cannot list the listening ports. With every port but one
# listening, the control finds that one; with every port listening (ports-full), or no random
# session id to read (uuid-unreadable), it has no target its probes cannot pass.
launch reach pass '' -- --step reach
launch reach-none no-reach '' -- --step reach
launch reach-scoped scoped-token '' -- --step reach
launch reach-gone envoy-gone '' -- --step reach
launch reach-proxy proxy-all '' -- --step reach
launch reach-hub-blind hub-all-live '' -- --step reach
launch reach-busy loopback-busy '' -- --step reach
launch reach-no-ss ss-fails '' -- --step reach
launch reach-ports-full ports-full '' -- --step reach
launch reach-no-uuid uuid-unreadable '' -- --step reach
launch reach-empty-uuid uuid-empty-line '' -- --step reach

# --unit: the step on the pull request's build that branch-run.sh runs in the release's place,
# ghost-wispr-branch.service, whose environment is the .env and then the file of the run's own
# settings (branch-run.sh --env). The driver reads that environment, never writes the .env, and
# starts, stops and restarts no unit. states, as c-states-pi's control runs it: a pass; the light at
# (200, 0, 0), whose FAIL the exit undoes through the API alone; the check's control, the run's
# settings without the paused listener; a setting the build runs with at another value, which is
# never printed; and the unit not active, which never falls back to the release.
readonly unit_flag='--unit ghost-wispr-branch.service'
readonly states_settings=$'GHOST_WISPR_MIC_DEVICE=Loopback\nGHOST_WISPR_VOICE_ENABLED=true\nGHOST_WISPR_VOICE_PAUSED_LISTENER=true\nGHOST_WISPR_VOICE_PAUSED_LISTENER_THREADS=1'
branch_env[states-unit]=$states_settings
branch_env[states-unit-light-dim]=$states_settings
branch_env[states-unit-missing]=${states_settings/$'\nGHOST_WISPR_VOICE_PAUSED_LISTENER=true'/}
branch_env[states-unit-different]=${states_settings/MIC_DEVICE=Loopback/MIC_DEVICE=plughw:CARD=Sentinel7f3a}
for name in states-unit states-unit-missing states-unit-different; do
  # shellcheck disable=SC2086 # The arguments are words.
  launch_person "$name" pass -- $states_args $unit_flag
done
# shellcheck disable=SC2086
launch_person states-unit-light-dim light-dim -- $states_args $unit_flag
# shellcheck disable=SC2086
launch states-unit-inactive pass '' -- $states_args $unit_flag
# The unit found listening (saved state 2), with no replacement: the exit puts capture back to
# listening through the API, a resume and a pause, with the saved state 2 (Sol's review of #245 at
# e9ae38f9).
branch_env[states-unit-listening]=$states_settings
initial_saved[states-unit-listening]=2
# shellcheck disable=SC2086
launch_person states-unit-listening pass -- $states_args $unit_flag
# The runbook's own control of the states control, as docs/pi-setup.md gives it (the --env settings of
# the block after its accept_voice_test.sh marker), with a .env that routes the microphone to the
# loopback, as a run left unrestored would; the unit inherits the .env (Sol's review of #245 at
# f1d11177). The documented settings must still leave the build without the loopback microphone.
documented_control_settings() {
  local text word next=false
  local -a words
  text=$(awk -v marker='<!-- accept_voice_test.sh: states-own-control -->' '
    { line = $0; sub(/^ +/, "", line) }
    line == marker { found = 1; next }
    found && !capture && line == "```bash" { capture = 1; next }
    capture && line == "```" { exit }
    capture { print line }
  ' "$repo_root/docs/pi-setup.md")
  read -ra words <<<"${text//$'\\\n'/ }"
  for word in "${words[@]}"; do
    if [[ $next == true ]]; then
      printf '%s\n' "$word"
      next=false
    elif [[ $word == --env ]]; then
      next=true
    fi
  done
}
documented_control=$(documented_control_settings)
[[ -n $documented_control ]] \
  || check_failed "docs/pi-setup.md has no --env setting in a bash block after <!-- accept_voice_test.sh: states-own-control -->"
branch_env[states-unit-documented-control]=$documented_control
# shellcheck disable=SC2086
launch_person states-unit-documented-control pass "$original_env"$'\nGHOST_WISPR_MIC_DEVICE=Loopback' -- $states_args $unit_flag
# Under --unit, only states and reach, the step that only reads, run: every other step runs against
# the release after the merge, and prints UNKNOWN naming itself before any change (after six rounds
# of review of #245).
readonly unit_refused_steps='exchange wake-sound playback-cancel listener-cpu measure-echo ask-agent follow-up'
for refused in $unit_refused_steps; do
  branch_env[unit-refused-$refused]=GHOST_WISPR_VOICE_ENABLED=true
  # shellcheck disable=SC2086
  launch "unit-refused-$refused" pass '' -- --step "$refused" $unit_flag
done

# --unit's settings and binary. reach reads the unit's Dispatch URL and its token from the unit's
# environment, where the build's own settings win over the .env's: here the .env names one URL, the
# build's settings another, and the config a third. The control: without --unit, the same .env's.
# Then the four refusals of the unit's binary, each before any change, on the states step: a unit
# active with no main process; an ExecStart of two commands; one whose pid is not the main process;
# and one whose path holds no binary.
readonly override_env=$original_env$'\nGHOST_WISPR_VOICE_DISPATCH_URL=https://env.dispatch.example'
readonly override_settings='GHOST_WISPR_VOICE_DISPATCH_URL=https://build.dispatch.example'
branch_env[reach-unit]=$override_settings
launch reach-env pass '' "$override_env" -- --step reach
# shellcheck disable=SC2086
launch reach-unit pass '' "$override_env" -- --step reach $unit_flag
# The URL with Unicode white space at its ends, which the recorder trims (Go's strings.TrimSpace:
# U+00A0 and U+0085 among it) whatever the driver's locale (Sol's review of #245 at 5acc6625); the
# plain URL of reach-unit is its control.
branch_env[reach-unit-unicode-space]=$'GHOST_WISPR_VOICE_DISPATCH_URL=\xc2\xa0https://build.dispatch.example\xc2\x85'
# shellcheck disable=SC2086
launch reach-unit-unicode-space pass '' "$override_env" -- --step reach $unit_flag
# The unit's own config file (Sol's review of #245 at a7196d9e): GHOST_WISPR_CONFIG names alt.yaml,
# relative to the unit's directory, whose Dispatch URL is not ghost-wispr.yaml's, and the unit's
# environment names no URL: the step reads alt.yaml's. Then an empty
# GHOST_WISPR_VOICE_DISPATCH_URL in the unit's environment, which the recorder ignores
# (config.applyEnvOverrides): the step reads the URL of the config the unit loads.
branch_env[reach-unit-config]=GHOST_WISPR_CONFIG=alt.yaml
alt_config[reach-unit-config]=${config_yaml/"https://dispatch.example"/"https://alt.dispatch.example"}
# shellcheck disable=SC2086
launch reach-unit-config pass '' -- --step reach $unit_flag
branch_env[reach-unit-config-empty]=$'GHOST_WISPR_CONFIG=alt.yaml\nGHOST_WISPR_VOICE_DISPATCH_URL='
alt_config[reach-unit-config-empty]=${alt_config[reach-unit-config]}
# shellcheck disable=SC2086
launch reach-unit-config-empty pass '' -- --step reach $unit_flag
# The Dispatch URL saved on the page, in ghost-wispr.local.yaml, which the unit reads over
# ghost-wispr.yaml; new_case keeps a file the case's deploy directory holds before launch, here as a
# settings save writes it (yaml.v3, four spaces).
mkdir -p "$root/reach-local/deploy"
printf 'voice:\n    dispatch_url: https://local.dispatch.example\n' >"$root/reach-local/deploy/ghost-wispr.local.yaml"
launch reach-local pass '' -- --step reach
# The same saved before the Concierge's URLs moved to voice: concierge.dispatch_url, which the unit
# reads as voice.dispatch_url over ghost-wispr.yaml's.
mkdir -p "$root/reach-local-moved/deploy"
printf 'concierge:\n    dispatch_url: https://moved.dispatch.example\n' >"$root/reach-local-moved/deploy/ghost-wispr.local.yaml"
launch reach-local-moved pass '' -- --step reach
# A proxy in the unit's environment, which the recorder's Go clients take (http.ProxyFromEnvironment)
# by rules curl does not follow (NO_PROXY's forms, a proxy's default port): with --unit, reach is
# UNKNOWN, naming the variable and never its value, and reads nothing. NO_PROXY alone names no proxy,
# so reach runs. And the other way round, proxies the driver's own shell holds (HTTP, HTTPS, telnet
# and ALL_PROXY), which the unit does not: reach must use none (Sol's reviews of #245 at cb9c9ef7 and
# 05ea9cb3). reach-unit, with no proxy on either side, is their control.
branch_env[reach-unit-proxy]=$override_settings$'\nHTTPS_PROXY=http://proxy-sentinel.example:3128\nNO_PROXY=*'
branch_env[reach-unit-no-proxy-only]=$override_settings$'\nNO_PROXY=*'
branch_env[reach-unit-caller-proxy]=$override_settings
# shellcheck disable=SC2086
launch reach-unit-no-proxy-only pass '' "$override_env" -- --step reach $unit_flag
# shellcheck disable=SC2086
launch reach-unit-proxy pass '' "$override_env" -- --step reach $unit_flag
# shellcheck disable=SC2086
launch reach-unit-caller-proxy caller-proxy '' "$override_env" -- --step reach $unit_flag
for scenario in no-main-pid exec-start-two exec-start-other-pid exec-start-gone; do
  branch_env[unit-$scenario]=$states_settings
  # shellcheck disable=SC2086
  launch "unit-$scenario" "$scenario" '' -- $states_args $unit_flag
done

# Sol's review of #245 at cc5b4777. states with the Pi's token held by the driver alone and not by the
# unit (its .env without it): the build's binary runs with the unit's environment alone, so it never
# sees the token (the fake binary logs one it sees in leaked-token).
readonly no_token_env=${original_env/$'\nGHOST_WISPR_DISPATCH_TOKEN="good-token"'/}
branch_env[states-unit-caller-token]=$states_settings
# shellcheck disable=SC2086
launch_person states-unit-caller-token caller-token "$no_token_env" -- $states_args $unit_flag
# Sol's review of #245 at e8ab95e8: the build replaced by the release, or restarted, as the driver
# subscribes to /ws, before its first change: UNKNOWN before any change.
for name in states-unit-ws-release states-unit-ws-restart; do
  branch_env[$name]=$states_settings
done
# shellcheck disable=SC2086
launch_person states-unit-ws-release pass,ws-release-at-subscribe -- $states_args $unit_flag
# shellcheck disable=SC2086
launch_person states-unit-ws-restart pass,ws-restart-at-subscribe -- $states_args $unit_flag
# Sol's review of #245 at a7196d9e. The build replaced by the release in mid-step, after the run's
# first change: states, found listening (saved state 2), whose put-back resumes, at its first ring
# question. The exit never resumes or closes the replacement.
branch_env[states-unit-ring-release]=$states_settings
initial_saved[states-unit-ring-release]=2
# shellcheck disable=SC2086
launch_person states-unit-ring-release pass,ring-release -- $states_args $unit_flag
# The build replaced if the driver reads its clock between its last read of the unit and its first
# change (clock_replace): no wait may lie there, so the run goes on, on the build.
branch_env[states-unit-clock]=$states_settings
# shellcheck disable=SC2086
launch_person states-unit-clock pass,clock-replace-release -- $states_args $unit_flag
# A key of the unit's environment that is one of the driver's own names, unit_binary, naming the
# release's binary: the step still runs the build's, and the key reaches it as the unit holds it.
branch_env[states-unit-collide]=$states_settings$'\nunit_binary='"$root/states-unit-collide/deploy/ghost-wispr"
# shellcheck disable=SC2086
launch_person states-unit-collide pass -- $states_args $unit_flag
# A replacement inside the exit's restore, after its first read of the unit (Sol's review of #245 at
# 071a736e): states, found listening, stopped at its first ring question, replaced at the restore's
# first read of /api/status.
branch_env[states-unit-cleanup-status]=$states_settings
initial_saved[states-unit-cleanup-status]=2
# shellcheck disable=SC2086
launch_person states-unit-cleanup-status pass,cleanup-status-release -- $states_args $unit_flag
# Sol's review of #245 at a24165a3. A release .env that routes sound to the loopback, as a run left
# unrestored would: with --unit the step reads the build's own environment, never the .env, so it
# runs.
branch_env[states-unit-env-loopback]=$states_settings
# shellcheck disable=SC2086
launch_person states-unit-env-loopback pass "$original_env"$'\nGHOST_WISPR_MIC_DEVICE=Loopback' -- $states_args $unit_flag

# The recorder's faults, on wake-sound: the call's chime 600 ms after wake_heard (late-chime), past
# the 400 ms bound, recorded by an arecord that reads 1.5 s after its header with the capture
# substream known (a 250 ms buffer), as wake-median-slow-read, their control, records it: the
# anchors' bound makes that a FAIL. With the substream in XRUN for 600 ms and arecord silent about it
# (capture-silent-xrun), as one stopped in a stalled write; with a suspend arecord prints only without
# -q (arecord-suspend); with the substream in XRUN for 30 ms, which the sampler's reads miss on an idle
# machine, and RUNNING again from a new trigger_time (capture-silent-restart); and with a status that
# gives no trigger_time (capture-no-trigger, Sol's review of #149 at 9b3d27cb): continuity is not
# shown, so the early bounds come from the start alone, with a NOTE naming why, and the call reads
# wake-median-unsure's UNKNOWN, never FAIL or PASS.
local -a wake_fault_args=(--step wake-sound --calls 1 --question @question.wav --rig-mic "$rig" --event-timeout 10)
local fault
for fault in capture-silent-xrun arecord-suspend capture-silent-restart capture-no-trigger; do
  launch "wake-$fault" "late-chime,arecord-slow-start,capture-buffer-250,$fault" yes -- "${wake_fault_args[@]}"
done
# The sampler failing partway (sampler-crash: a capture status it cannot decode): its anchors stop, so
# UNKNOWN naming the sampler's failure and its stderr, never PASS, and never the "after its last
# anchor" that hid c28's traceback (#156). The pass is its control.
launch wake-sampler-crash pass,sampler-crash yes -- "${wake_fault_args[@]}"
# An arecord that reads 8 s after its header with the driver and its sampler held up as long
# (arecord-freeze-8s), as #146's review showed it: every early bound is 8 s early. With no capture
# substream that names arecord (no-capture-params) the early bounds come from the start alone, so the
# late chime is UNKNOWN, never FAIL or PASS; with the 250 ms buffer the anchors bound every later time
# within 271 ms, so it is a FAIL whose early bound never passes the true 600 ms.
launch wake-frozen late-chime,arecord-freeze-8s,no-capture-params yes -- "${wake_fault_args[@]}"
launch wake-frozen-floor late-chime,arecord-freeze-8s,capture-buffer-250 yes -- "${wake_fault_args[@]}"
# A pass recorded by an arecord that rewrites its header as it ends and holds 800 ms before it closes
# (arecord-final-rewrite), with the 250 ms buffer: a reader of its offset took 44 bytes then for a read
# with no sample, and its early bounds came after the late ones (Sol's review of #149 at 6d98ad98): a
# FAIL of a call that passed. PASS, never FAIL.
launch wake-final-rewrite pass,capture-buffer-250,arecord-final-rewrite yes -- "${wake_fault_args[@]}"
}

run_cancel_cases() {
# playback-cancel, timed by the end of the cancelled speech at the rig microphone: a pass; a correct
# cancel that keeps the stream running with 80 ms of silence queued, which must pass; a status that
# shows the stream running only 3 s after it starts; today's draining path, heard 800 ms on (the
# negative control); audio heard 50 ms on; a stop just before a pause in the speech whose next word
# still plays 150 ms later, recorded by an arecord that starts at once (FAIL: even the early bound of
# the word's end is over the bound) and by one that reads 1.5 s after its header (UNKNOWN: the early
# bound is not); a word 1.1 s on, after a silence long enough to pass for the end; a word 150 ms on
# with the speech already quiet for 1 s at the stop, which the rig cannot time (UNKNOWN);
# a word still playing as the next question goes in: well before its chime, just before it and
# apart, running into it, and after it, before the answer's first audio; a quiet chime, which must
# pass, and a word that runs into it; a louder wake sound whose echo the rig hears for 320 ms, which
# must pass against its calibration (a fixed 300 ms bound returned UNKNOWN), and a word that runs
# into it, which must still fail; a build without ghost-wispr play-sound (UNKNOWN); the rig's clock
# 200 ppm fast and slow, which must pass, and a 21 ms tail on the fast clock, over the bound only at
# its late bound (UNKNOWN); a rig recording that ends before the step stops it, no chime heard where
# the next question's belongs, and no wake_heard for it (each UNKNOWN); a logged underrun; an XRUN
# the speaker did not log. The driver times every recording from its last read of the file's size
# before arecord wrote its header, so every early bound holds however late the fake runs; the fake
# captures its first sample once its header is written, as arecord does. Every case asks two stop
# rounds (--stops 2) and tells the fake so (stop-rounds-2): each round's answer then plays until its
# stop arrives, however late the driver plays the stop. A stop played after a 7 s answer's natural
# end, as a driver held up by its machine plays it (cancel-late-stop, with late-clip), still stops
# speech and is timed. Each wait on the fake service (the voice's first audio, the poller's RUNNING,
# the stop line) has the driver's own 60 s ceiling, as each answer has: the service's loop applies
# the stops and writes the speaker's status, and on a loaded machine a 15 s wait on it ran out twice
# (c7 and c9 in the chime PR's runs). The driver returns at each event, so a case is no slower for it,
# and a service that died is named from its stderr (service.err), not taken for a slow one.
readonly cancel_args="--step playback-cancel --stops 2 --playback-seconds 3 --question @question.wav --rig-mic $rig --event-timeout 60"
# shellcheck disable=SC2086
launch cancel long,asound,stop-rounds-2 yes -- $cancel_args
# Exact duplicate output timing lines must still use the stronger chime-relative measurement.
# shellcheck disable=SC2086
launch cancel-duplicate-audible long,asound,stop-rounds-2,duplicate-audible yes -- $cancel_args
# A queued leak must still be detected with identical timing lines, but conflicting times must
# fall back to first_audio rather than selecting one of them for a chime-relative measurement.
# shellcheck disable=SC2086
launch cancel-duplicate-leak long,asound,stop-rounds-2,duplicate-audible,leak-in-queue yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-conflicting-audible long,asound,stop-rounds-2,conflicting-audible yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-late-stop long,asound,stop-rounds-2,late-clip yes -- $cancel_args
# A good cancel recorded by an arecord that holds its first 200 ms before writing it (arecord-hold-200),
# longer than a real arecord can: never a FAIL, as the start, read before the header, comes no later
# than the first sample. A start taken from the first sample's landing would be 200 ms late, and so
# would every early bound: FAIL. The hold overruns, so every early bound comes from the start alone,
# and the answer, heard 30 ms after its first_audio, is placed after it only while the sampler read
# just before arecord's header: a pass then, UNKNOWN where the sampler was held back before it, as a
# loaded machine can hold it, and as sampler-late-60 holds it 60 ms in cancel-held-start-late-sampler.
# shellcheck disable=SC2086
launch cancel-held-start long,asound,stop-rounds-2,arecord-hold-200 yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-held-start-late-sampler long,asound,stop-rounds-2,arecord-hold-200,sampler-late-60 yes -- $cancel_args
# The same with the driver in a German locale (locale-de), whose arecord would print its overrun as
# "Überlauf": the driver runs arecord with LC_ALL=C, so it still reads the overrun and turns the
# floor off, and the fake's log and the driver's NOTE agree (Sol's review of #162 at 15c3a91f).
# shellcheck disable=SC2086
launch cancel-held-start-de long,asound,stop-rounds-2,arecord-hold-200,locale-de yes -- $cancel_args
# The same, with an arecord whose fd /proc seldom shows (arecord-reopen), so the driver reads the
# size with a stat of the file, and whose file's directory refuses every read for the hold
# (arecord-locked): a failed read moves the start nowhere, so it stays before the header: PASS. A
# failed read taken for no file yet put the start inside the 200 ms hold: a clean stop read as a
# leak, FAIL (#146's review).
# shellcheck disable=SC2086
launch cancel-locked long,asound,stop-rounds-2,arecord-hold-200,arecord-reopen,arecord-locked yes -- $cancel_args
# The file's folder refuses every read of its size for 200 ms from the capture's start, while the
# fake writes on through its fd with no hold (arecord-lock-start): no overrun, so the recording stays
# continuous and the case is held to the chime path: PASS by the chime, counted. cancel-locked's hold
# overruns in every run, so it can never test the locked reads there (Sol's review of #156 at
# d49d0fe7). A failed read taken for no file yet puts the start inside the lock: FAIL. It has the
# 250 ms capture buffer (capture-buffer-250), as the floor cases do, so that a loaded machine
# seldom makes the fake overrun and the strict path runs there too (Sol's review of #159 at
# 75a99ec1: at the 40 ms buffer two loaded runs overran and fell back).
# shellcheck disable=SC2086
launch cancel-lock-start long,asound,stop-rounds-2,arecord-lock-start,capture-buffer-250 yes -- $cancel_args
# The same with the sampler's UNWATCHED line though the pid was not late
# (sampler-says-unwatched-wrongly): the fake's account, under its lock, must still say the pid file
# was there, and the self-test must reject the NOTE (Sol's review of #162 at 494ba440: a check for
# the file under the lock read as absent, and the wrong NOTE passed as a fallback). Its 5 s buffer
# (capture-buffer-5000) keeps the fake from overrunning however loaded the machine, as an overrun
# would come first and hide the NOTE; the case uses no floor, as the NOTE turns it off. A run that
# overran anyway fails (Sol's review of #162 at dabcc799).
# shellcheck disable=SC2086
launch cancel-lock-start-wrongly long,asound,stop-rounds-2,arecord-lock-start,capture-buffer-5000,sampler-says-unwatched-wrongly yes -- $cancel_args
# A good cancel whose sampler says its first samples landed before it knew arecord's process
# (sampler-says-unwatched, which plays a late pid and logs the pid file absent at its first sample):
# the driver turns the floor off with its NOTE, and as the fake's log agrees, the case falls back as
# after an overrun: no FAIL. With the pid file logged there, the same NOTE fails the case
# (unwatched_agreed).
# shellcheck disable=SC2086
launch cancel-unwatched long,asound,stop-rounds-2,sampler-says-unwatched yes -- $cancel_args
# A good cancel with an arecord that reads 1.5 s after its header: the recording cannot show that the
# rig heard the speech up to the stop: UNKNOWN, never PASS.
# shellcheck disable=SC2086
launch cancel-unsure long,asound,stop-rounds-2,arecord-slow-start,no-capture-params yes -- $cancel_args
# The same with the capture substream known: the anchors' bound may still be up to 61 ms early, more
# than the 30 ms the fake's answer is heard after its first_audio. The answer is timed against its
# chime in the same recording, where that slack cancels, so a good cancel is a PASS at any load
# (on #149's driver, which timed it against first_audio, it was UNKNOWN). Where a loaded machine
# makes the fake overrun, the case is cancel-unsure's start-only case: UNKNOWN, never PASS.
# shellcheck disable=SC2086
launch cancel-slow-read long,asound,stop-rounds-2,arecord-slow-start yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-rewind long,asound,stop-rounds-2,rewind yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-slow-status long,asound,stop-rounds-2,slow-status yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-tail long,asound,stop-rounds-2,tail-50 yes -- $cancel_args
# The word 150 ms on: FAIL, even at its early bound, with an arecord that starts at once and with one
# that opens its device 3 s late (arecord-start-3s), as the driver times the recording from before
# arecord's header; UNKNOWN, never FAIL or PASS, with one that reads 1.5 s after its header
# (arecord-slow-start), as every early bound is then 1.5 s early. The pass with an arecord 3 s slow
# to start: still a pass. Timed from arecord's start instead, the recording's end came 3 s early, and
# both slow-start cases read UNKNOWN.
# shellcheck disable=SC2086
launch cancel-leak long,asound,stop-rounds-2,leak-150 yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-slow-start long,asound,stop-rounds-2,leak-150,arecord-start-3s yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-unsure long,asound,stop-rounds-2,leak-150,arecord-slow-start,no-capture-params yes -- $cancel_args
# A drain, the negative control, with an arecord that reads 1.5 s after its header and the capture
# substream known (a 250 ms buffer): its tail is over 20 ms even at the early bound, within 271 ms of
# the late one: FAIL.
# shellcheck disable=SC2086
launch cancel-drain-slow-read long,asound,stop-rounds-2,drain,arecord-slow-start,capture-buffer-250 yes -- $cancel_args
# A drain, the negative control, with arecord stalled in a write during the drained speech, its
# capture overrunning and its sampler held for as long; stopped, arecord lands the held period and
# closes with no read that would report the overrun (arecord-terminal-stall, Sol's review of #149 at
# b7edd969, where a floor taken from the sampler's last size read dated the held end of the speech
# seconds late: a false PASS). FAIL or UNKNOWN, with the substream's close named, never PASS.
# shellcheck disable=SC2086
launch cancel-drain-terminal-stall long,asound,stop-rounds-2,drain,arecord-terminal-stall yes -- $cancel_args
# A good cancel recorded by an arecord that reads 8 s after its header with the driver and its
# sampler held up as long (arecord-freeze-8s), and no playback after the stops (--playback-seconds
# 0), so the last stop's window runs to the recording's end. The recording's start is 8 s early;
# its end lies between the start plus its length and what the anchors show, which bound it within
# the capture's buffer (#146: an end counted from the start alone came 8 s early, and a check
# against it read the silence after a stop wrongly). A load case, as cancel.
# shellcheck disable=SC2086
launch cancel-frozen-end long,asound,stop-rounds-2,arecord-freeze-8s yes -- ${cancel_args/--playback-seconds 3/--playback-seconds 0}
# cancel-drain-terminal-stall again, with arecord rewriting its header as it ends, before it closes
# its capture, and keeping the file open after (arecord-final-rewrite): its offset in the file is
# then 44 though the file holds the whole recording. The sampler finds the close with a read of the
# file's length, which holds the held write, and names the close; a read of arecord's offset there
# finds only the header and misses it (Sol's review of #149 at 6d98ad98). FAIL or UNKNOWN, with the
# close named, never PASS.
# shellcheck disable=SC2086
launch cancel-drain-final-rewrite long,asound,stop-rounds-2,drain,arecord-terminal-stall,arecord-final-rewrite yes -- $cancel_args
# A good cancel whose arecord, told to stop, rewrites its header and keeps its capture open 2 s, the
# substream shown running (arecord-final-rewrite, arecord-final-hold-2s), with no playback after the
# stops, so that the last stop's window runs to the recording's end. The sampler's reads in the hold
# find the whole file: they must not put the recording's end after arecord was told to stop, or the
# step claims the rig quiet for audio it never recorded. A load case, as cancel.
# shellcheck disable=SC2086
launch cancel-end-hold long,asound,stop-rounds-2,arecord-final-rewrite,arecord-final-hold-2s yes -- ${cancel_args/--playback-seconds 3/--playback-seconds 0}
# shellcheck disable=SC2086
launch cancel-slow-start long,asound,stop-rounds-2,arecord-start-3s yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-late long,asound,stop-rounds-2,leak-1100 yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-quiet long,asound,stop-rounds-2,leak-after-quiet yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-chime long,asound,stop-rounds-2,leak-before-chime yes -- $cancel_args
# The same with the step's own pace slowed as a loaded machine slows it: the stop's aplay returns
# 1.8 s after its clip (slow-exit-stop) and each question's starts its clip 5 s late
# (held-aplay-question), so the next question, and the word before its chime, come over 8 s after
# the stop, where an idle machine brings them in about 2.5 s (Sol's run of #149 at 44738566
# measured 9394 ms). The driver must still measure that word: FAIL, with an interval that holds
# the fake's true end of the sound that holds it.
# shellcheck disable=SC2086
launch cancel-leak-chime-slow long,asound,stop-rounds-2,leak-before-chime,slow-exit-stop,held-aplay-question yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-apart-chime long,asound,stop-rounds-2,leak-apart-chime yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-into-chime long,asound,stop-rounds-2,leak-into-chime yes -- $cancel_args
# A word of the cancelled answer that runs into the start sound the resume after the stop plays
# (leak-into-start): one sound longer than the start sound alone, which must fail.
# shellcheck disable=SC2086
launch cancel-leak-into-start long,asound,stop-rounds-2,leak-into-start yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-after-chime long,asound,stop-rounds-2,leak-after-chime yes -- $cancel_args
# The word #146's second review planted, 80 to 60 ms before the next answer's first_audio: it starts
# before the answer can be heard, so FAIL, never the PASS of an allowance before first_audio.
# shellcheck disable=SC2086
launch cancel-leak-before-first long,asound,stop-rounds-2,leak-before-first yes -- $cancel_args
# The answer timed against its chime (the service's audible lines): a 12 ms word that ends 3 ms before
# the answer is heard, inside the speaker's queue and after first_audio, FAIL, as it is with the
# speaker 25 ms behind ALSA's account (device-latency-25), which cancels; a good cancel with that
# latency, PASS. Without audible lines (no-audible), first_audio is the threshold: a good cancel,
# PASS with a NOTE of the limit; the word inside the queue is not seen there, PASS or UNKNOWN;
# the word before first_audio, FAIL.
# shellcheck disable=SC2086
launch cancel-leak-in-queue long,asound,stop-rounds-2,leak-in-queue yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-in-queue-latency long,asound,stop-rounds-2,leak-in-queue,device-latency-25 yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-latency long,asound,stop-rounds-2,device-latency-25 yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-no-audible long,asound,stop-rounds-2,no-audible yes -- $cancel_args
# The same good cancel with the fake's capture dated from the driver's own start: the sampler's last
# read before arecord's header, which the sampler prints ("started US") once the first samples land
# (arecord-start-at-sampler), the earliest start the driver's evidence allows. Every early bound
# taken from the start is then exact but for the clock's 200 ppm and the 2 ms the microphone may
# take, so the answer, heard 30 ms after its first_audio, is placed after it however late the
# sampler, arecord or the driver ran, as long as the stop rounds fall in the recording's first two
# minutes (200 ppm of 2 minutes is 24 ms); an overrun the load brings changes nothing, as the
# start-only bounds are the exact ones. A PASS against first_audio in every run: the positive
# fixture of first_audio_cases (Sol's review of #213 at 9ed005e0).
# shellcheck disable=SC2086
launch cancel-no-audible-exact-start long,asound,stop-rounds-2,no-audible,arecord-start-at-sampler yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-in-queue-no-audible long,asound,stop-rounds-2,leak-in-queue,no-audible yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-before-first-no-audible long,asound,stop-rounds-2,leak-before-first,no-audible yes -- $cancel_args
# The word inside the queue with an underrun between the chime's audible line and the answer's
# (audible-disrupted): the chime may have played later than its line says, so the check falls back
# to first_audio, with a NOTE of why; never the FAIL of a chime-timed threshold that cannot hold.
# shellcheck disable=SC2086
launch cancel-leak-in-queue-disrupted long,asound,stop-rounds-2,leak-in-queue,audible-disrupted yes -- $cancel_args
# The word inside the queue, with its own audible line, earlier than the answer's
# (leaked-word-audible): only the answer's own speech's line times it, so FAIL, never the PASS of
# the voice's line nearest first_audio (Sol's review of #156 at 053df77c).
# shellcheck disable=SC2086
launch cancel-leak-in-queue-own-audible long,asound,stop-rounds-2,leak-in-queue,leaked-word-audible yes -- $cancel_args
# A good cancel, with the rig's capture losing 250 ms between the second question's chime and its
# answer (capture-gap), which arecord reports: the time between them does not count in the file's
# samples, so the step falls back to first_audio with a NOTE and must not FAIL (Sol's review of
# #156 at 053df77c: a false FAIL).
# shellcheck disable=SC2086
launch cancel-capture-gap long,asound,stop-rounds-2,capture-gap yes -- $cancel_args
# A word just before the next chime (leak-apart-chime) with the rig's capture losing 100 ms after the
# stop (capture-gap-after-stop-100), as an overrun on a loaded machine does: the recording's early
# bounds come from its start alone, 100 ms early, so the word may start where the chime belongs and
# the recording cannot tell which sound is the chime (Sol's run of #149 at 44738566 read UNKNOWN
# so). Two sounds lie between the stop and the next answer's first audio, where only the chime
# belongs, so one is audio of the cancelled answer: FAIL, never UNKNOWN or PASS. With 300 ms lost
# (capture-gap-after-stop-300) neither sound certainly starts where the chime belongs: FAIL too. A
# good cancel with 300 ms lost, the control, has only the chime there: no FAIL.
# shellcheck disable=SC2086
launch cancel-leak-apart-chime-gap long,asound,stop-rounds-2,leak-apart-chime,capture-gap-after-stop-100 yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-apart-chime-wide-gap long,asound,stop-rounds-2,leak-apart-chime,capture-gap-after-stop-300 yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-gap-after-stop long,asound,stop-rounds-2,capture-gap-after-stop-300 yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-quiet-chime long,asound,stop-rounds-2,quiet-chime yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-leak-into-quiet-chime long,asound,stop-rounds-2,quiet-chime,leak-into-quiet-chime yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-long-wake long,asound,stop-rounds-2,long-wake yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-long-wake-leak long,asound,stop-rounds-2,long-wake,leak-into-chime yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-sound-missing long,asound,stop-rounds-2,sound-missing yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-clock-fast long,asound,stop-rounds-2,clock-fast yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-clock-slow long,asound,stop-rounds-2,clock-slow yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-tail-21-fast long,asound,stop-rounds-2,clock-fast,tail-21 yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-recorder-dies long,asound,stop-rounds-2,arecord-dies yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-no-chime long,asound,stop-rounds-2,no-chime-after-stop yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-no-wake long,asound,stop-rounds-2,no-wake-after-stop yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-drain long,asound,stop-rounds-2,drain yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-underrun long,asound,stop-rounds-2,underrun yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-xrun long,asound,stop-rounds-2,xrun yes -- $cancel_args
# A recorder that writes 50 ms behind for the whole recording: a good cancel, whose true tail is
# within the bound but whose measured tail is not, is UNKNOWN, not FAIL; a drain, whose tail is over
# even at its early bound, is FAIL. 50 ms is within the anchors' bound (61 ms), and more than its
# two periods and the interrupt's 1 ms: a bound that left the buffer out reads the good cancel as a
# leak.
# shellcheck disable=SC2086
launch cancel-behind long,asound,stop-rounds-2,arecord-behind yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-behind-drain long,asound,stop-rounds-2,arecord-behind,drain yes -- $cancel_args
# A wc whose sizes come 200 ms late: the recording's anchors read their size without it, so a good
# cancel still passes.
# shellcheck disable=SC2086
launch cancel-slow-wc long,asound,stop-rounds-2,slow-wc yes -- $cancel_args
# shellcheck disable=SC2086
launch cancel-journal-error long,asound,stop-rounds-2,late-journal-error yes -- $cancel_args
# A journal that cannot be read once the voice stops (journal-error-after-stop): UNKNOWN naming the
# read's error, never a stop with no timing line.
# shellcheck disable=SC2086
launch cancel-journal-error-after-stop long,asound,stop-rounds-2,journal-error-after-stop yes -- $cancel_args
# A service that gets to each stop request 7 s after it is due (late-apply), as a loaded machine can
# hold it: the stop comes 0.9 to 3.2 s into a 7 s answer, so the apply lands after the answer's
# natural end. A good cancel still passes, since an answer with a stop waiting does not end by itself.
# shellcheck disable=SC2086
launch cancel-late-apply long,asound,stop-rounds-2,late-apply yes -- $cancel_args
}



# Every case's fake service lives until the test ends. One whose case has ended must neither
# rewrite the speaker's status nor spin, or the cases that ended load the cases still running: about
# 50 of them each renamed a status over the last on every pass of a loop that slept 3 ms, and took
# about 43 ms of CPU a second, and on a busy disk the renames held fake services and the driver's
# poller in the kernel (__flush_work, xfs_buf_lock), one for over 150 s (2026-11-29). Over a second,
# the service of cancel, long ended, rewrites its status no time and takes under 10 ms of CPU.
expect_idle_service() {
  local pid status ino ino_after cpu cpu_after
  pid=$(cat "$root/$1/state/main.pid" 2>/dev/null)
  status=$root/$1/asound/card3/pcm0p/sub0/status
  if ! [[ $pid =~ ^[0-9]+$ ]] || ! ino=$(stat -c %i "$status" 2>/dev/null) || ! { read -r cpu _ <"/proc/$pid/schedstat"; } 2>/dev/null; then
    check_failed "$1: no running fake service with a speaker status to watch (pid '$pid')"
    return
  fi
  sleep 1
  ino_after=$(stat -c %i "$status" 2>/dev/null)
  { read -r cpu_after _ <"/proc/$pid/schedstat"; } 2>/dev/null || cpu_after=
  [[ $ino_after == "$ino" ]] || check_failed "$1: its ended case's fake service rewrote the speaker status within a second"
  if [[ -z $cpu_after ]] || ((cpu_after - cpu >= 10000000)); then
    check_failed "$1: its ended case's fake service took $(((${cpu_after:-0} - cpu) / 1000000)) ms of CPU in a second, want under 10"
  fi
}

# run_steps_serial_cases: the steps section's cases that run one at a time, after every other; with
# GW_TEST_LIST, their names.
run_steps_serial_cases() {
launched=$((launched + 3))
if [[ -n $list_cases ]]; then
  printf '%s\n' sigint not-paused unsaved-pause
  return
fi
# Ctrl-C while the driver waits for voice_wake, then Ctrl-C again while the restore stops the
# service: each goes to the driver's whole process group, as a terminal sends it. The restore still
# runs to the end, byte for byte. Each step waits on what the case shows, never on a guess of time:
# the first Ctrl-C once the driver waits for voice_wake on a child that handles Ctrl-C itself (the
# sigint case's sleep, which holds until it), so that the driver must act on a Ctrl-C its child also
# took; the second once the fake systemctl holds the restore's stop, which it lets go only after
# that. The driver starts with SIGINT at its default, as from a terminal, whatever this test
# inherited: a test started in the background (nohup, cmd &) ignores it, and a driver that inherits
# that cannot trap Ctrl-C at all. python3 resets it and the two it ignores itself (SIGPIPE, SIGXFSZ),
# then runs the driver. A refusal on a unit that is not paused, and on a saved state that would
# resume ("Pause not saved"), run here too, as each changes its case before the driver starts.
# It runs at the Pi's pace: its sleep holds on the driver's own sleep 0.1, as it calls it at 1.
case_scale[sigint]=1
dir=$(new_case sigint)
mapfile -t vars < <(driver_env "$dir" sigint)
vars=("PATH=$root/sigint-bin:${vars[0]#PATH=}" "${vars[@]:1}")
set -m
python3 -c 'import os, signal, sys; [signal.signal(s, signal.SIG_DFL) for s in (signal.SIGINT, signal.SIGPIPE, signal.SIGXFSZ)]; os.execvp(sys.argv[1], sys.argv[1:])' \
  env "${vars[@]}" bash "$driver" --question "$dir/question.wav" --second-question "$dir/second.wav" --event-timeout 300 </dev/null >"$dir/out" 2>&1 &
driver_pid=$!
set +m
# sigint_wait SECONDS COMMAND...: wait until COMMAND succeeds, at most SECONDS; it fails at once if
# the driver has ended.
sigint_wait() {
  local deadline=$((SECONDS + $1))
  shift
  until "$@"; do
    kill -0 "$driver_pid" 2>/dev/null && ((SECONDS < deadline)) || return 1
    sleep 0.05
  done
}
sigint_wait 120 test -e "$dir/state/sleep-held" \
  || check_failed "sigint: the driver did not wait for voice_wake within 120 s: $(tr '\n' '|' <"$dir/out")"
kill -INT -- "-$driver_pid"
sigint_wait 120 grep -qx stop "$dir/state/systemctl.log"
grep -qx stop "$dir/state/systemctl.log" \
  || check_failed "sigint: the restore never stopped the service: $(tr '\n' '|' <"$dir/out")"
grep -qx "trap -- '' SIGINT" "$dir/state/systemctl-sigint-trap" 2>/dev/null \
  || check_failed "sigint: fake systemctl did not observe the driver ignoring SIGINT before its restore stop: $(tr '\n' '|' <"$dir/out")"
kill -INT -- "-$driver_pid" 2>/dev/null
touch "$dir/state/stop-go"
sigint_wait 120 false
if kill -0 "$driver_pid" 2>/dev/null; then
  check_failed "sigint: the driver did not end within 120 s of the restore's stop: $(tr '\n' '|' <"$dir/out")"
  kill -KILL -- "-$driver_pid" 2>/dev/null
fi
wait "$driver_pid"
printf '%s\n' "$?" >"$dir/rc"

dir=$(new_case not-paused)
printf 0 >"$dir/state/paused"
mapfile -t vars < <(driver_env "$dir" pass)
env "${vars[@]}" bash "$driver" --question "$dir/question.wav" --second-question "$dir/second.wav" </dev/null >"$dir/out" 2>&1
printf '%s\n' "$?" >"$dir/rc"

dir=$(new_case unsaved-pause)
python3 -c 'import sqlite3, sys
connection = sqlite3.connect(sys.argv[1])
connection.execute("UPDATE app_state SET value = ? WHERE key = ?", ("0", "capture_paused"))
connection.commit()' "$dir/ghost-wispr.db"
mapfile -t vars < <(driver_env "$dir" pass)
env "${vars[@]}" bash "$driver" --question "$dir/question.wav" --second-question "$dir/second.wav" </dev/null >"$dir/out" 2>&1
printf '%s\n' "$?" >"$dir/rc"
}

# ---- the checks ----

check_steps_cases() {
# exchange: every voice event, the chime and the speech, then the restore; on GPT-Live, whose
# voice_exchange_started (the session opened) comes after voice_wake, timed from it. The chime is
# timed from the timing log's wake_heard, which the fake logs as it sends voice_wake.
expect_rc pass 0
for line in 'PASS: precondition: the unit is paused with no active session' \
  'PASS: loopback: ghost-wispr.service runs with GHOST_WISPR_MIC_DEVICE=Loopback GHOST_WISPR_SPEAKER_DEVICE=plughw:CARD=Loopback,DEV=0,SUBDEV=1 GHOST_WISPR_VOICE_ENABLED=true GHOST_WISPR_VOICE_ENGINE=gptlive' \
  'PASS: /ws: subscribed' 'PASS: capture: resumed on the loopback' 'PASS: deepgram: connected' \
  'PASS: voice_wake ' 'PASS: voice_exchange_started ' ' ms after voice_wake, once GPT-Live'\''s session opened or unmuted and the exchange had its recording session;' \
  "NOTE: voice_wake came " " ms after the timing log's wake_heard, from which the chime is timed" \
  'PASS: voice_spoken ' 'PASS: chime ' 'PASS: speech ' \
  'PASS: restore: capture paused' 'PASS: restore: ghost-wispr.service stopped' \
  'PASS: restore: .env is byte for byte as before (cmp)' 'PASS: restore: the saved capture state is 1 again' \
  'PASS: restore: /api/status reads paused'; do
  expect_line pass "$line"
done
expect_no_line pass 'FAIL'
# The chime is timed from wake_heard, which the fake stamps 120 ms before it; no clip's timing comes
# into it. The speech's delay is an interval as wide as the question clip's timing allows, which
# grows with aplay's start and exit under load: it must hold the fake's true delay.
expect_between 'pass: wake to chime' "$(measured pass chime)" 60 300
expect_line pass ' ms after wake_heard (no earlier than '
expect_between 'pass: voice_wake after wake_heard' "$(wake_lag pass)" 0 100
expect_holds pass speech "$(true_fact_median pass)"
expect_restored pass
expect_rc pass-aplay-late 0
expect_line pass-aplay-late 'PASS: speech '
expect_holds pass-aplay-late speech "$(true_fact_median pass-aplay-late)"
late_interval=$(sed -n 's/^PASS: speech \([0-9]*\) ms after the end of the question (no earlier than \(-\{0,1\}[0-9]*\) ms).*/\2 \1/p' "$root/pass-aplay-late/out")
read -r late_low late_high <<<"$late_interval"
if [[ -z $late_low || -z $late_high ]] || ((late_high - late_low < 700)); then
  check_failed "pass-aplay-late: the speech's interval, '$late_interval', is not at least the 700 ms aplay waited before the clip: the case did not delay it"
fi
expect_restored pass-aplay-late
# The first exchange of a meeting session on a build up to 6e44ac48: its voice_wake and
# voice_exchange_started came once the session started, 1.1 s after the question, after the chime and
# the speech. The chime is timed from wake_heard, and the speech from the chime alone, so both hold the
# fake's true delays: PASS. The driver at 6e44ac48 timed the chime from that voice_wake, after which
# no sound started, and the speech from voice_exchange_started.
expect_rc late-first-wake 0
expect_no_line late-first-wake 'FAIL'
expect_line late-first-wake ' ms after wake_heard (no earlier than '
expect_between 'late-first-wake: wake to chime' "$(measured late-first-wake chime)" 60 300
expect_holds late-first-wake speech "$(true_fact_median late-first-wake)"
expect_between 'late-first-wake: voice_wake after wake_heard' "$(wake_lag late-first-wake)" 1100 60000
expect_restored late-first-wake
# A build that logs no wake_heard: the chime is timed from voice_wake. With no timing log the
# delivery pause control cannot find the exchange's end, so the step ends UNKNOWN after the chime
# and speech pass.
expect_rc exchange-no-timing 2
expect_line exchange-no-timing 'UNKNOWN: exchange: no exchange_end before the control'
expect_line exchange-no-timing 'PASS: exchange: the record confirms voice audio played'
expect_line exchange-no-timing 'NOTE: the timing log holds no wake_heard for the question, so the chime is timed from voice_wake'
expect_line exchange-no-timing 'NOTE: the timing log holds no first_audio for the question; speech wholly inside the chime cannot be seen'
expect_line exchange-no-timing ' ms after voice_wake (no earlier than '
expect_between 'exchange-no-timing: wake to chime' "$(measured exchange-no-timing chime)" 60 300
expect_restored exchange-no-timing
expect_rc pass-slow-exit 0
expect_restored pass-slow-exit
[[ -s $root/pass-slow-exit/state/stop-killed ]] \
  || check_failed 'pass-slow-exit: the fake systemctl did not send SIGKILL after its stop timeout'
# The fake systemctl's own stop timeout is the unit's: systemd's 90 s default (DefaultTimeoutStopSec),
# which neither unit the driver stops overrides, the release's nor branch-run.sh's.
fake_stop_timeout=$(cd -- "$root/bin" && env -u GW_FAKE_SCENARIO python3 -c 'import fakepi_lib; print(fakepi_lib.STOP_TIMEOUT)' 2>&1)
[[ $fake_stop_timeout == 90 ]] \
  || check_failed "the fake systemctl's stop timeout is ${fake_stop_timeout:-nothing}, not the 90 s the unit runs with"
for unit_file in deploy/pi/files/ghost-wispr.service deploy/pi/branch-run.sh; do
  ! grep -Eq 'Timeout(Stop)?Sec=' "$repo_root/$unit_file" \
    || check_failed "$unit_file sets a stop timeout, so the unit's is no longer the 90 s the fake systemctl gives it: $(grep -E 'Timeout(Stop)?Sec=' "$repo_root/$unit_file")"
done
expect_rc pass-stopped-at-stop 0
expect_restored pass-stopped-at-stop
[[ -e $root/pass-stopped-at-stop/state/stop-killed ]] \
  && check_failed "pass-stopped-at-stop: a stopped service needed SIGKILL: $(<"$root/pass-stopped-at-stop/state/stop-killed")"
expect_no_leftovers pass
# The run's start read the original .env with the voice on and both sides of the loopback.
key_line=$(grep -m1 DEEPGRAM <<<"$original_env")
for setting in GHOST_WISPR_MIC_DEVICE=Loopback GHOST_WISPR_SPEAKER_DEVICE=plughw:CARD=Loopback,DEV=0,SUBDEV=1 \
  GHOST_WISPR_VOICE_ENABLED=true GHOST_WISPR_VOICE_ENGINE=gptlive "$key_line" LAST_LINE=no-newline; do
  grep -Fqx -- "$setting" "$root/pass/state/started-env.2" 2>/dev/null || check_failed "pass: the run's .env lacks $setting"
done
grep -Fqx 'GHOST_WISPR_VOICE_ENABLED=false' "$root/pass/state/started-env.2" 2>/dev/null \
  && check_failed "pass: the run's .env still turns the voice off"
grep -Fq -- '-D plughw:CARD=Loopback,DEV=1,SUBDEV=1 ' "$root/pass/state/arecord.log" 2>/dev/null \
  || check_failed "pass: arecord did not record the speaker's side of the loopback: $(cat "$root/pass/state/arecord.log" 2>/dev/null)"
[[ $(cat "$root/pass/state/aplay.log" 2>/dev/null) == "plughw:CARD=Loopback,DEV=1 $root/pass/question.wav"$'\n'"plughw:CARD=Loopback,DEV=1 $root/pass/second.wav" ]] \
  || check_failed "pass: aplay did not play both questions into the microphone's side: $(cat "$root/pass/state/aplay.log" 2>/dev/null)"
expect_rc exchange-no-gptlive 2
expect_line exchange-no-gptlive 'UNKNOWN: exchange: this build refuses the voice: voice.engine "gptlive" is not in this build'
expect_restored exchange-no-gptlive

# The exchange step does not check held results; ask-agent does.
expect_rc go-ahead 2
expect_line go-ahead 'UNKNOWN: exchange: --go-ahead is not supported by this step; use --step ask-agent'
expect_no_line go-ahead 'PASS: voice_answer_ready'
expect_untouched go-ahead
expect_no_leftovers go-ahead
expect_kept keep

# A voice_spoken that never comes fails, and the restore still runs.
expect_rc no-spoken 1
expect_line no-spoken 'FAIL: voice_spoken: none within 2 s of voice_exchange_started'
expect_no_line no-spoken 'PASS: chime '
expect_restored no-spoken
expect_no_leftovers no-spoken

# A voice event that carries words, or another session's id, fails.
expect_rc spoken-words 1
expect_line spoken-words 'FAIL: voice_spoken: carries a field other than type, version, timestamp, at_mono_ns and session_id: text'
expect_restored spoken-words
expect_rc other-session 1
expect_line other-session 'FAIL: voice_spoken: session_id "session-2", want "session-1" from voice_exchange_started'
expect_restored other-session

# /ws that yields nothing is UNKNOWN, not a pass and not a fail.
expect_rc ws-silent 2
expect_line ws-silent 'UNKNOWN: /ws: read nothing in 2 s, not even its connection event'
expect_restored ws-silent
expect_no_leftovers ws-silent

# A speaker recording that holds no sound at all could not see the speaker: UNKNOWN.
expect_rc silent 2
expect_line silent 'UNKNOWN: speaker recording: no sound at all'
expect_restored silent

# A chime later than --chime-ms, or speech later than --speech-ms, fails.
expect_rc late-chime 1
expect_line late-chime 'FAIL: chime: '
expect_line late-chime 'ms after wake_heard, more than 400 ms'
expect_restored late-chime
expect_rc slow-speech 1
expect_line slow-speech 'ms after the end of the question, more than 300 ms'
expect_restored slow-speech
expect_rc slow-start-speech 2
expect_line slow-start-speech 'UNKNOWN: speech: its delay after the end of the question: between '
expect_no_line slow-start-speech 'PASS: speech '
expect_restored slow-start-speech
expect_rc late-chime-unsure 2
expect_line late-chime-unsure 'UNKNOWN: chime: its delay after wake_heard: '
expect_no_line late-chime-unsure 'FAIL: chime: '
expect_restored late-chime-unsure

# A pause the API cannot save: the restore writes the saved capture state back itself, so the service
# starts paused.
expect_rc pause-fails 1
expect_line pause-fails 'FAIL: restore: POST /api/pause failed'
expect_line pause-fails 'PASS: restore: the saved capture state is 1 again'
expect_line pause-fails 'PASS: restore: /api/status reads paused'
expect_restored pause-fails

expect_rc sigint 130
expect_line sigint 'interrupted'
expect_restored sigint
expect_no_leftovers sigint

expect_rc not-paused 1
expect_line not-paused 'REFUSED: the unit is not paused'
expect_untouched not-paused
expect_no_leftovers not-paused
expect_rc session-active 1
expect_line session-active 'REFUSED: a session is active: session-0'
expect_untouched session-active
# Paused, but the saved state says a restart resumes recording ("Pause not saved"): the restore could
# not end paused, so the driver does not start.
expect_rc unsaved-pause 1
expect_line unsaved-pause 'REFUSED: the saved capture state is 0, not 1'
cmp -s -- "$root/unsaved-pause/env.original" "$root/unsaved-pause/deploy/.env" || check_failed 'unsaved-pause: a refusal changed .env'
# A .env that an earlier run left on the loopback is not a copy worth restoring.
expect_rc leftover 1
expect_line leftover 'already routes sound to the loopback'
expect_untouched leftover
expect_rc no-loopback 1
expect_line no-loopback 'REFUSED: the ALSA loopback is not loaded'
expect_untouched no-loopback

check_vendor_cases
# A step that lacks what it needs names it, and touches nothing.
expect_rc wake-needs 2
expect_line wake-needs 'UNKNOWN: wake-sound needs: --question ('
expect_line wake-needs '--rig-mic (the USB microphone about 30 cm from the Jabra)'
expect_untouched wake-needs
expect_rc ask-agent-needs 2
expect_line ask-agent-needs 'UNKNOWN: ask-agent needs: --question ('
expect_line ask-agent-needs '--request-words ('
expect_line ask-agent-needs '--go-ahead ('
expect_line ask-agent-needs '--rig-mic ('
expect_untouched ask-agent-needs
expect_rc echo-needs 2
expect_line echo-needs 'UNKNOWN: measure-echo needs: --played-text (the known speech'
expect_line echo-needs '--read-text (the known text two readers read'
expect_untouched echo-needs
expect_no_leftovers echo-needs

# measure-echo.
# expect_echo_kept NAME OPENED [ORDINARY...]: measure-echo left the unit as it found it and deleted
# what it opened: .env byte for byte; the service never stopped or restarted, so it records from the
# microphone it started with; nothing played into the loopback; capture closed again, with the saved
# state 1 and no session active; each of the OPENED sessions the fake opened deleted (that it opened
# that many is this check's control: a step that opened none deleted none), but the ORDINARY ones,
# opened outside a test span by a person's resume, which the step must leave in place, undeleted;
# the meeting recorded before the step kept; and every resume the step made a test span (POST
# /api/resume?test_session=true), so that the only ordinary sessions are the ORDINARY ones. The pass
# case below counts its resumes, and the exchange step's plain ones are this last check's control.
expect_echo_kept() {
  local dir="$root/$1" opened id left resumes ordinary
  local want_left="earlier-1${3:+ ${*:3}}"
  ordinary=" ${*:3} "
  cmp -s -- "$dir/env.original" "$dir/deploy/.env" || check_failed "$1: the step changed .env"
  [[ $(grep -vx show "$dir/state/systemctl.log") == start ]] \
    || check_failed "$1: the step stopped, started or restarted the service: $(tr '\n' ' ' <"$dir/state/systemctl.log")"
  [[ ! -e $dir/state/aplays ]] || check_failed "$1: the step played into the loopback"
  [[ $(saved_row "$dir") == 1 ]] || check_failed "$1: the saved capture state is $(saved_row "$dir"), want 1"
  [[ $(cat "$dir/state/paused" 2>/dev/null) == 1 && $(cat "$dir/state/level" 2>/dev/null) == closed ]] \
    || check_failed "$1: capture is $(cat "$dir/state/level" 2>/dev/null), not closed as the step found it"
  [[ -z $(cat "$dir/state/active-session" 2>/dev/null) ]] || check_failed "$1: a session is still active"
  opened=$(grep -c . "$dir/state/sessions-opened.log" 2>/dev/null)
  [[ $opened == "$2" ]] || check_failed "$1: the fake opened ${opened:-no} sessions, want $2"
  while IFS= read -r id; do
    if [[ $ordinary == *" $id "* ]]; then
      ! grep -Fqx -- "$id" "$dir/state/deleted.log" 2>/dev/null || check_failed "$1: the step deleted ordinary session $id, which it did not open"
    else
      grep -Fqx -- "$id" "$dir/state/deleted.log" 2>/dev/null || check_failed "$1: the step did not delete test session $id"
    fi
  done < <(cat "$dir/state/sessions-opened.log" 2>/dev/null)
  left=$(python3 -c 'import json, sys; print(" ".join(s["id"] for s in json.load(open(sys.argv[1]))))' "$dir/state/sessions.json" 2>&1)
  [[ $left == "$want_left" ]] || check_failed "$1: the unit's sessions are \"$left\", want \"$want_left\": the meeting before the step and the ordinary sessions it must leave"
  resumes=$(sort -u "$dir/state/resumes.log" 2>/dev/null)
  [[ $resumes == test ]] || check_failed "$1: the step's resumes were \"${resumes//$'\n'/ }\", want only test spans"
  [[ $(cat "$dir/state/plain-sessions.log" 2>/dev/null | tr '\n' ' ') == "${3:+${*:3} }" ]] \
    || check_failed "$1: the sessions opened outside a test span are \"$(cat "$dir/state/plain-sessions.log" 2>/dev/null | tr '\n' ' ')\", want \"${*:3}\""
  expect_no_leftovers "$1"
}
# Every resume of measure-echo asks for a test span: one for each of its four parts. The control:
# the exchange step's resumes, on the same fake, are plain ones.
[[ $(grep -c -x test "$root/echo-pass/state/resumes.log" 2>/dev/null) == 4 ]] \
  || check_failed "echo-pass: the step made $(grep -c -x test "$root/echo-pass/state/resumes.log" 2>/dev/null) test resumes, want 4, one for each part"
[[ $(sort -u "$root/pass/state/resumes.log" 2>/dev/null) == plain ]] \
  || check_failed "pass: the exchange step's resumes were \"$(sort -u "$root/pass/state/resumes.log" 2>/dev/null | tr '\n' ' ')\", want plain ones: the control of the test-span check"
# The pass: each share against the fake transcript's known counts, with its denominator.
expect_rc echo-pass 0
for line in 'PASS: measure-echo: muted: the Jabra (card 3, J75) sends audio over USB while the unit records from it' \
  'MEASURED: measure-echo: muted: the Jabra still sends audio over USB while its ring shows Muted: no (its capture stream reads Stop' \
  'PASS: measure-echo: control: the transcript holds 7 of the 20 words the laptop loudspeaker played (35.0 %)' \
  'MEASURED: measure-echo: echo: the transcript holds 6 of the 30 words the Jabra played (20.0 %), over 3 lines and 3 s of speech' \
  "MEASURED: measure-echo: readers: the transcript lost 5 of the 20 words of the reading text that the known speech does not hold, read by the two readers over the Jabra's speech (25.0 %)" \
  'MEASURED: measure-echo: above 20 % lost: the Jabra cuts people off while it plays' \
  'PASS: measure-echo: no test session remains: the unit lists none of the 3 the step opened' \
  'PASS: measure-echo: capture is paused again, as the step found it' \
  'PASS: measure-echo: .env is byte for byte as the step found it' \
  'PASS: measure-echo: ghost-wispr.service ran as process '; do
  expect_line echo-pass "$line"
done
expect_no_line echo-pass 'FAIL'
expect_no_line echo-pass 'UNKNOWN'
expect_echo_kept echo-pass 3
# The negative control: a transcript with words, none of them the laptop's, is blind to echo; the
# Jabra then plays nothing, and the session the room's words opened is deleted.
expect_rc echo-blind 2
expect_line echo-blind 'UNKNOWN: measure-echo: control: the transcript holds none of the 20 words the laptop loudspeaker played: it is blind to echo'
expect_no_line echo-blind 'MEASURED: measure-echo: echo:'
[[ ! -e $root/echo-blind/state/speech.log ]] || check_failed 'echo-blind: the Jabra spoke after a blind control'
expect_line echo-blind 'PASS: measure-echo: no test session remains: the unit lists none of the 1 the step opened'
expect_echo_kept echo-blind 1
# A failure with a test session open: the exit pauses capture and deletes it. With no USB capture
# stream to read, the muted read is UNKNOWN and asks for no press, and the step goes on.
expect_rc echo-tts-fails 1
expect_line echo-tts-fails "UNKNOWN: measure-echo: muted: no stream file of card 3 shows the Jabra's USB capture"
expect_no_line echo-tts-fails 'PERSON: Press the Jabra mute button'
expect_line echo-tts-fails 'FAIL: measure-echo: POST /api/tts/speak answered 502'
expect_line echo-tts-fails 'PASS: measure-echo: cleanup: deleted test session echo-2'
expect_line echo-tts-fails 'PASS: measure-echo: no test session remains: the unit lists none of the 2 the step opened'
expect_echo_kept echo-tts-fails 2
# Deepgram's stream dropping during the Jabra's speech leaves the echo share unknown; the readers'
# part, whose stream held, is still measured.
expect_rc echo-drop 2
expect_line echo-drop "UNKNOWN: measure-echo: echo: Deepgram's stream was not connected throughout the Jabra's speech"
expect_no_line echo-drop 'MEASURED: measure-echo: echo:'
expect_line echo-drop "MEASURED: measure-echo: readers: the transcript lost 5 of the 20 words of the reading text that the known speech does not hold, read by the two readers over the Jabra's speech (25.0 %)"
expect_echo_kept echo-drop 3
# A Jabra that streams while its ring shows Muted, readers it does not cut off, sessions read while
# still active and so waited for, and capture closed again where a pause leaves it listening.
expect_rc echo-listening 0
expect_line echo-listening 'MEASURED: measure-echo: muted: the Jabra still sends audio over USB while its ring shows Muted: yes (its capture stream reads Running'
expect_line echo-listening "MEASURED: measure-echo: readers: the transcript lost 2 of the 20 words of the reading text that the known speech does not hold, read by the two readers over the Jabra's speech (10.0 %)"
expect_line echo-listening 'MEASURED: measure-echo: at most 20 % lost: the Jabra does not cut people off while it plays'
expect_line echo-listening 'PASS: measure-echo: cleanup: capture closed (POST /api/close), as the step found it'
grep -q ' active$' "$root/echo-listening/state/session-reads.log" 2>/dev/null \
  || check_failed 'echo-listening: the step never read a test session while it was still ending, so its wait went untested'
expect_echo_kept echo-listening 3
# No person: UNKNOWN before any change.
expect_rc echo-no-person 2
expect_line echo-no-person 'UNKNOWN: measure-echo: no person answered on the terminal'
expect_untouched echo-no-person
expect_no_leftovers echo-no-person
# A unit whose build has no test sessions answers the flag as a plain resume, whose sessions would
# leave the unit: the step refuses before it asks the person anything or changes the unit.
expect_rc echo-no-test-sessions 1
expect_line echo-no-test-sessions "REFUSED: this unit's build has no test sessions (GET /api/openapi.json lists no test_session on POST /api/resume)"
expect_no_line echo-no-test-sessions 'PERSON:'
expect_untouched echo-no-test-sessions
expect_no_leftovers echo-no-test-sessions
[[ ! -e $root/echo-no-test-sessions/state/resumes.log ]] || check_failed 'echo-no-test-sessions: the step resumed a unit with no test sessions'
# A person's resume during the Jabra's speech ends the test span, and the words heard after it open
# an ordinary session, echo-2: the step says so, makes the echo part UNKNOWN rather than count its
# words, never reads that session, and leaves it on the unit. The readers' part after it, a test span
# again, is measured.
expect_rc echo-ordinary 2
expect_line echo-ordinary 'NOTE: measure-echo: echo: session echo-2 started during this part outside a test span'
expect_line echo-ordinary 'UNKNOWN: measure-echo: echo: an ordinary session started during this part'
expect_no_line echo-ordinary 'MEASURED: measure-echo: echo:'
expect_no_line echo-ordinary 'test session echo-2'
expect_line echo-ordinary "MEASURED: measure-echo: readers: the transcript lost 5 of the 20 words of the reading text that the known speech does not hold, read by the two readers over the Jabra's speech (25.0 %)"
expect_line echo-ordinary 'NOTE: measure-echo: cleanup: left session echo-2 on the unit'
expect_line echo-ordinary 'PASS: measure-echo: no test session remains: the unit lists none of the 2 the step opened'
! grep -q '^echo-2 ' "$root/echo-ordinary/state/session-reads.log" 2>/dev/null \
  || check_failed 'echo-ordinary: the step read ordinary session echo-2'
expect_echo_kept echo-ordinary 3 echo-2
# A reading text that is the known speech holds no word of its own to score the readers on: the step
# refuses before it asks the person anything or changes the unit.
expect_rc echo-same-texts 1
expect_line echo-same-texts 'REFUSED: the reading text holds 0 words that the known speech does not hold, and needs at least 20'
expect_no_line echo-same-texts 'PERSON:'
expect_untouched echo-same-texts
expect_no_leftovers echo-same-texts
# The readers' transcript holds only the Jabra's speech, heard whole, and the reading text shares the
# speech's first line: every scored reader word is lost (100 %). Scoring the whole reading text
# against the mixed transcript would count the Jabra's ten words as the readers' (20 of 30 lost).
expect_rc echo-loudspeaker-only 0
expect_line echo-loudspeaker-only "MEASURED: measure-echo: readers: the transcript lost 20 of the 20 words of the reading text that the known speech does not hold, read by the two readers over the Jabra's speech (100.0 %)"
expect_line echo-loudspeaker-only 'MEASURED: measure-echo: above 20 % lost: the Jabra cuts people off while it plays'
expect_echo_kept echo-loudspeaker-only 3
# Stopped by SIGTERM while the readers' part's session is open: the exit pauses capture, deletes it,
# and leaves the unit as the step found it.
expect_rc echo-term 143
expect_line echo-term 'NOTE: interrupted by TERM'
expect_line echo-term 'PASS: measure-echo: cleanup: capture paused (POST /api/pause), which ends the test session'
expect_line echo-term 'PASS: measure-echo: cleanup: deleted test session echo-3'
expect_line echo-term 'PASS: measure-echo: no test session remains: the unit lists none of the 3 the step opened'
expect_no_line echo-term 'MEASURED: measure-echo: readers:'
expect_echo_kept echo-term 3

# states.
states_lines=('PASS: states: the start: recording: capture_state capturing, light red, saved 0, microphone open, Jabra ring Muted no'
  'PASS: states: the page pause from recording: listening: capture_state listening, light off, saved 2, microphone open, Jabra ring Muted no'
  'PASS: states: listening: no socket to Deepgram or OpenAI'
  'PASS: states: listening: 0 bytes to the Envoy hub (envoy.example)'
  'NOTE: states: listening: a socket to 198.51.100.7:443, not counted'
  'NOTE: states: listening: a socket to the Envoy hub at 192.0.2.10:4222, read by its bytes below'
  'PASS: states: "Wispr, start recording" in listening: recording'
  'PASS: states: the power button from recording: listening'
  'PASS: states: the power button from listening: recording'
  'PASS: states: the Jabra button from recording: closed: capture_state paused, light off, saved 1, microphone closed, Jabra ring Muted yes'
  'PASS: states: "Wispr, start recording" in closed, not heard: closed'
  'PASS: states: the power button from closed: recording'
  'PASS: states: POST /api/close from recording: closed'
  'PASS: states: the Jabra button from closed: recording'
  'PASS: states: the Jabra button from listening: closed'
  'PASS: states: POST /api/close from closed: closed'
  'PASS: states: the page resume from closed: recording'
  'PASS: states: the page resume from listening: recording'
  'PASS: states: POST /api/close from listening: closed')
expect_rc states-pass 0
expect_line states-pass 'PASS: states: ghost-wispr.service runs with LimitCORE=0 and MemorySwapMax=0'
for line in "${states_lines[@]}"; do
  expect_line states-pass "$line"
done
expect_no_line states-pass 'FAIL'
expect_no_line states-pass '40010'
expect_restored states-pass
# The control of the build's binary: without --unit, the release's runs, with the .env's settings.
expect_builds states-pass release -
grep -Fqx GHOST_WISPR_VOICE_PAUSED_LISTENER=true "$root/states-pass/state/started-env.2" \
  || check_failed 'states-pass: the run did not start the service with the paused listener on'
# The control of --unit: without it, the run restarts ghost-wispr.service on its settings, as ever.
grep -qx restart "$root/states-pass/state/systemctl.log" \
  || check_failed "states-pass: without --unit the run did not restart ghost-wispr.service: $(tr '\n' ' ' <"$root/states-pass/state/systemctl.log")"
expect_rc states-light-dim 1
# As the real light-state fails on (200, 0, 0), the line the runbook names for c-states-pi's control.
expect_exact_line states-light-dim 'FAIL: states: the start: ghost-wispr light-state failed: recording light is neither red nor off'
expect_restored states-light-dim
expect_rc states-ring-stuck 1
expect_line states-ring-stuck 'FAIL: states: the Jabra button from recording: the person sees the Jabra ring Muted: no, in closed; want yes'
expect_restored states-ring-stuck
expect_rc states-vendor-socket 1
expect_line states-vendor-socket 'FAIL: states: listening: the service holds a socket to Deepgram at 203.0.113.5:443'
expect_restored states-vendor-socket
expect_rc states-hub-chatty 1
expect_line states-hub-chatty 'FAIL: states: listening: the service sent 5000 bytes to the Envoy hub (envoy.example)'
expect_restored states-hub-chatty
expect_rc states-core-on 1
expect_line states-core-on "FAIL: states: ghost-wispr.service's LimitCORE is infinity, want 0"
expect_restored states-core-on
expect_rc states-no-listener-build 2
expect_line states-no-listener-build 'UNKNOWN: states: this build has no paused listener (built without -tags kws)'
expect_restored states-no-listener-build
# expect_first_pause NAME READY: the case's first pause from recording found the fake listener ready
# (yes) or not (no), as its pauses.log says.
expect_first_pause() {
  local first
  first=$(head -n 1 "$root/$1/state/pauses.log" 2>/dev/null)
  [[ $first == *" ready=$2" ]] || check_failed "$1: the first pause from recording reads '${first:-no pause}', want ready=$2"
}
# A spotter that loads only after more status reads than the step makes before its first pause: the
# step waits for it, and its first pause then goes to listening.
expect_rc states-listener-late 0
expect_exact_line states-listener-late 'PASS: states: the paused listener is ready (/api/status listener_ready true)'
for line in "${states_lines[@]}"; do
  expect_line states-listener-late "$line"
done
expect_first_pause states-listener-late yes
expect_restored states-listener-late
expect_rc states-needs 2
expect_line states-needs 'UNKNOWN: states needs: --phrase ("Wispr, start recording", spoken); --speech ('
expect_untouched states-needs

# listener-cpu.
expect_rc listener-cpu 0
expect_line listener-cpu 'PASS: listener-cpu: quiet: the listener takes '
expect_line listener-cpu 'PASS: listener-cpu: speech: the listener takes '
expect_line listener-cpu '2 s each, 4 thread(s))'
grep -Fqx GHOST_WISPR_VOICE_PAUSED_LISTENER_THREADS=4 "$root/listener-cpu/state/started-env.2" \
  || check_failed 'listener-cpu: the run did not start the spotter on 4 threads'
expect_restored listener-cpu
expect_rc listener-cpu-hot 1
expect_line listener-cpu-hot 'FAIL: listener-cpu: quiet: the listener takes '
expect_restored listener-cpu-hot
expect_rc listener-cpu-late 0
expect_exact_line listener-cpu-late 'PASS: listener-cpu: the paused listener is ready (/api/status listener_ready true)'
expect_line listener-cpu-late 'PASS: listener-cpu: quiet: the listener takes '
expect_line listener-cpu-late 'PASS: listener-cpu: speech: the listener takes '
expect_first_pause listener-cpu-late yes
expect_restored listener-cpu-late
# The control of the late listener: without the wait, the step pauses before the listener is ready,
# and fails as it did on the Pi.
expect_rc listener-cpu-no-wait 1
expect_exact_line listener-cpu-no-wait 'FAIL: listener-cpu: the page pause with the listener on: /api/status reads capture_state paused, want listening within 10 s'
expect_no_line listener-cpu-no-wait 'is ready (/api/status listener_ready true)'
expect_first_pause listener-cpu-no-wait no
expect_restored listener-cpu-no-wait
# Answers that say ready but are broken, cut short (curl exits 18) or followed by bytes that are no
# JSON, reach the wait and do not end it: the step pauses only once a whole answer says ready.
for name in listener-cpu-truncated listener-cpu-garbage; do
  expect_rc "$name" 0
  expect_exact_line "$name" 'PASS: listener-cpu: the paused listener is ready (/api/status listener_ready true)'
  expect_line "$name" 'PASS: listener-cpu: quiet: the listener takes '
  broken=$(cat "$root/$name/state/broken-reads" 2>/dev/null)
  ((${broken:-0} >= 1)) || check_failed "$name: no broken answer reached the wait (broken-reads ${broken:-none})"
  expect_first_pause "$name" yes
  expect_restored "$name"
done
# The wait's control: a listener that never becomes ready is UNKNOWN, naming the listener, and the
# step measures nothing; nor does it with a build whose /api/status does not say.
expect_rc listener-cpu-never 2
expect_line listener-cpu-never 'UNKNOWN: listener-cpu: the paused listener is not ready within 10 s (/api/status listener_ready false)'
expect_no_line listener-cpu-never 'listener-cpu: quiet'
expect_no_line listener-cpu-never 'is ready (/api/status listener_ready true)'
expect_restored listener-cpu-never
expect_rc listener-cpu-no-field 2
expect_line listener-cpu-no-field "UNKNOWN: listener-cpu: this build's /api/status has no listener_ready"
expect_no_line listener-cpu-no-field 'listener-cpu: quiet'
expect_restored listener-cpu-no-field
# A ready answer that would come after the deadline: the wait gives up at the deadline, UNKNOWN,
# with nothing measured, after the slow answer was asked for.
expect_rc listener-cpu-slow 2
expect_line listener-cpu-slow 'UNKNOWN: listener-cpu: the paused listener is not ready within 3 s (/api/status listener_ready unread)'
expect_no_line listener-cpu-slow 'is ready (/api/status listener_ready true)'
expect_no_line listener-cpu-slow 'listener-cpu: quiet'
slow=$(cat "$root/listener-cpu-slow/state/slow-reads" 2>/dev/null)
((${slow:-0} >= 1)) || check_failed "listener-cpu-slow: no slow answer reached the wait (slow-reads ${slow:-none})"
expect_restored listener-cpu-slow

# --unit.
for name in states-unit states-unit-light-dim states-unit-missing states-unit-different states-unit-inactive; do
  # The unit's environment holds the .env's secrets: no line names one.
  expect_no_line "$name" 'example-not-a-key'
  expect_no_line "$name" 'good-token'
done
expect_rc states-unit 0
expect_line states-unit 'PASS: loopback: ghost-wispr-branch.service runs with GHOST_WISPR_MIC_DEVICE=Loopback GHOST_WISPR_VOICE_ENABLED=true GHOST_WISPR_VOICE_PAUSED_LISTENER=true GHOST_WISPR_VOICE_PAUSED_LISTENER_THREADS=1'
expect_line states-unit 'PASS: states: ghost-wispr-branch.service runs with LimitCORE=0 and MemorySwapMax=0'
for line in "${states_lines[@]}"; do
  expect_line states-unit "$line"
done
expect_no_line states-unit 'FAIL'
expect_attached_restore states-unit
expect_builds states-unit branch unit-settings
# Found listening: put back to listening, through the API alone, the unit and .env as found.
expect_rc states-unit-listening 0
expect_no_line states-unit-listening 'FAIL'
expect_line states-unit-listening 'PASS: restore: capture resumed and paused again (POST /api/resume, POST /api/pause), to listening as the step found it'
expect_line states-unit-listening 'PASS: restore: capture is listening again, as the step found it (/api/status capture_state), with the saved state 2 (capture_paused in '
expect_line states-unit-listening 'PASS: restore: .env is byte for byte as the step found it (sha256sum): '
expect_line states-unit-listening 'PASS: restore: ghost-wispr-branch.service ran as process '
expect_units_kept states-unit-listening
expect_only_unit states-unit-listening
[[ $(saved_row "$root/states-unit-listening") == 2 && $(cat "$root/states-unit-listening/state/level" 2>/dev/null) == listening ]] \
  || check_failed "states-unit-listening: after the exit capture is $(cat "$root/states-unit-listening/state/level" 2>/dev/null) with the saved state $(saved_row "$root/states-unit-listening"), not listening with 2"
expect_builds states-unit-listening branch unit-settings
expect_rc states-unit-light-dim 1
expect_exact_line states-unit-light-dim 'FAIL: states: the start: ghost-wispr light-state failed: recording light is neither red nor off'
expect_line states-unit-light-dim 'PASS: restore: capture paused (POST /api/pause)'
expect_line states-unit-light-dim 'PASS: restore: capture closed (POST /api/close), as the step found it'
expect_attached_restore states-unit-light-dim
expect_builds states-unit-light-dim branch unit-settings
# The control: the run's settings without the paused listener. Nothing changed, so nothing is restored.
expect_rc states-unit-missing 2
expect_line states-unit-missing 'UNKNOWN: states: ghost-wispr-branch.service runs without GHOST_WISPR_VOICE_PAUSED_LISTENER; the step needs GHOST_WISPR_VOICE_PAUSED_LISTENER=true'
[[ $(grep -c '^UNKNOWN: ' "$root/states-unit-missing/out") == 1 ]] \
  || check_failed "states-unit-missing: want one UNKNOWN line, for the setting left out; output: $(tr '\n' '|' <"$root/states-unit-missing/out")"
expect_no_line states-unit-missing 'restore:'
expect_untouched states-unit-missing
expect_only_unit states-unit-missing
expect_rc states-unit-different 2
expect_line states-unit-different 'UNKNOWN: states: ghost-wispr-branch.service runs with GHOST_WISPR_MIC_DEVICE set to another value; the step needs GHOST_WISPR_MIC_DEVICE=Loopback'
expect_no_line states-unit-different 'Sentinel7f3a'
expect_no_line states-unit-different 'restore:'
expect_untouched states-unit-different
# The runbook's own control, with Loopback inherited from the .env: one UNKNOWN for the microphone,
# exit 2, nothing changed.
expect_rc states-unit-documented-control 2
expect_line states-unit-documented-control 'UNKNOWN: states: ghost-wispr-branch.service runs with GHOST_WISPR_MIC_DEVICE set to another value; the step needs GHOST_WISPR_MIC_DEVICE=Loopback'
[[ $(grep -c '^UNKNOWN: ' "$root/states-unit-documented-control/out") == 1 ]] \
  || check_failed "states-unit-documented-control: want one UNKNOWN line, for the microphone; output: $(tr '\n' '|' <"$root/states-unit-documented-control/out")"
expect_no_line states-unit-documented-control 'restore:'
expect_untouched states-unit-documented-control
expect_rc states-unit-inactive 2
expect_line states-unit-inactive 'UNKNOWN: ghost-wispr-branch.service is not active (systemctl --user is-active reads inactive)'
expect_no_line states-unit-inactive 'restore:'
expect_untouched states-unit-inactive
expect_only_unit states-unit-inactive
# Every step but states and reach: UNKNOWN naming the step, before any change, with no binary of the
# unit run.
for refused in $unit_refused_steps; do
  expect_rc "unit-refused-$refused" 2
  expect_exact_line "unit-refused-$refused" "UNKNOWN: $refused with --unit: this step does not run on a pull request's build; it runs against the release after the merge. With --unit the driver runs states, reach and agent-send-state"
  expect_untouched "unit-refused-$refused"
  [[ ! -e $root/unit-refused-$refused/state/builds.log ]] \
    || check_failed "unit-refused-$refused: the driver ran a binary of the unit: $(tr '\n' '|' <"$root/unit-refused-$refused/state/builds.log")"
done
# reach's Dispatch URL and token: the .env's without --unit (the control), the build's with it.
# curl.log holds each request the driver made.
for name in reach-env reach-unit; do
  expect_rc "$name" 0
  expect_line "$name" "PASS: reach: Dispatch whoami with the Pi's token: 200, scopes []"
  expect_no_line "$name" 'good-token'
  expect_untouched "$name"
done
grep -Fqx 'GET https://env.dispatch.example/api/v1/whoami' "$root/reach-env/state/curl.log" \
  || check_failed "reach-env: without --unit the step did not read Dispatch at the .env's URL: $(grep -F dispatch "$root/reach-env/state/curl.log" | tr '\n' '|')"
grep -Fqx 'GET https://build.dispatch.example/api/v1/whoami' "$root/reach-unit/state/curl.log" \
  || check_failed "reach-unit: with --unit the step did not read Dispatch at the build's URL: $(grep -F dispatch "$root/reach-unit/state/curl.log" | tr '\n' '|')"
for pair in 'reach-env build.dispatch.example' 'reach-env //dispatch.example/' 'reach-unit env.dispatch.example' 'reach-unit //dispatch.example/'; do
  read -r name url <<<"$pair"
  if grep -Fq -- "$url" "$root/$name/state/curl.log"; then
    check_failed "$name: the step read Dispatch at $url: $(grep -F dispatch "$root/$name/state/curl.log" | tr '\n' '|')"
  fi
done
expect_only_unit reach-unit
# The build's URL with Unicode white space at its ends, trimmed; the unit's own config file, alt.yaml,
# and an empty URL in its environment, which is no setting; and without --unit the URL saved on the
# page (ghost-wispr.local.yaml) over ghost-wispr.yaml's, also under its old name,
# concierge.dispatch_url. Never the release config's URL.
for pair in 'reach-unit-unicode-space build' 'reach-unit-config alt' 'reach-unit-config-empty alt' 'reach-local local' 'reach-local-moved moved'; do
  read -r name host <<<"$pair"
  expect_rc "$name" 0
  expect_untouched "$name"
  grep -Fqx "GET https://$host.dispatch.example/api/v1/whoami" "$root/$name/state/curl.log" \
    || check_failed "$name: the step did not read Dispatch at https://$host.dispatch.example: $(grep -F dispatch "$root/$name/state/curl.log" | tr '\n' '|')"
  if grep -Fq -- '//dispatch.example/' "$root/$name/state/curl.log"; then
    check_failed "$name: the step read Dispatch at the release config's URL: $(grep -F dispatch "$root/$name/state/curl.log" | tr '\n' '|')"
  fi
done
for name in reach-unit-unicode-space reach-unit-config reach-unit-config-empty; do
  expect_only_unit "$name"
done
# A proxy in the unit's environment: UNKNOWN, before any read, naming the variable alone.
expect_rc reach-unit-proxy 2
expect_line reach-unit-proxy "UNKNOWN: reach: ghost-wispr-branch.service sends HTTP through a proxy (HTTPS_PROXY), whose rules the driver's curl does not follow"
expect_no_line reach-unit-proxy 'proxy-sentinel'
! grep -Fq -e dispatch -e envoy "$root/reach-unit-proxy/state/curl.log" 2>/dev/null \
  || check_failed "reach-unit-proxy: the step read on before its UNKNOWN: $(tr '\n' '|' <"$root/reach-unit-proxy/state/curl.log")"
expect_rc reach-unit-no-proxy-only 0
expect_line reach-unit-no-proxy-only "PASS: reach: Dispatch whoami with the Pi's token: 200, scopes []"
# The driver's own proxies: none taken, for HTTP, HTTPS or the NATS probe's telnet.
expect_rc reach-unit-caller-proxy 0
expect_line reach-unit-caller-proxy "PASS: reach: Dispatch whoami with the Pi's token: 200, scopes []"
! grep -Fq -- '-- through the proxy' "$root/reach-unit-caller-proxy/state/curl.log" \
  || check_failed "reach-unit-caller-proxy: a request went through the driver's own proxy: $(tr '\n' '|' <"$root/reach-unit-caller-proxy/state/curl.log")"
# The refusals of the unit's binary: UNKNOWN before the step begins (it asks the person first), no
# binary of the unit run, and nothing changed.
expect_line unit-no-main-pid 'UNKNOWN: ghost-wispr-branch.service has no main process (MainPID 0), so the binary it runs cannot be read; the driver changed nothing'
expect_line unit-exec-start-two 'UNKNOWN: cannot read the binary ghost-wispr-branch.service runs: its ExecStart is not one command with its path and pid ('
expect_line unit-exec-start-other-pid "UNKNOWN: ghost-wispr-branch.service's ExecStart runs as process 1, not its main process "
expect_line unit-exec-start-gone "UNKNOWN: cannot run $root/unit-exec-start-gone/run/ghost-wispr-branch/ghost-wispr.gone, the binary ghost-wispr-branch.service runs; the driver changed nothing"
for name in unit-no-main-pid unit-exec-start-two unit-exec-start-other-pid unit-exec-start-gone; do
  expect_rc "$name" 2
  [[ $(grep -c '^UNKNOWN: ' "$root/$name/out") == 1 ]] \
    || check_failed "$name: want one UNKNOWN line; output: $(tr '\n' '|' <"$root/$name/out")"
  expect_no_line "$name" 'PERSON:'
  expect_no_line "$name" 'restore:'
  [[ ! -e $root/$name/state/builds.log ]] || check_failed "$name: the driver ran a binary of the unit: $(tr '\n' '|' <"$root/$name/state/builds.log")"
  expect_untouched "$name"
  expect_only_unit "$name"
done
# A token the driver holds alone never reaches the unit's binary: states runs it with the unit's
# environment alone, and the fake binary saw no token.
[[ $no_token_env != *good-token* ]] || check_failed "states-unit-caller-token: its .env still holds the token, so the case shows nothing"
expect_rc states-unit-caller-token 0
expect_builds states-unit-caller-token branch unit-settings
[[ ! -e $root/states-unit-caller-token/state/leaked-token ]] \
  || check_failed "states-unit-caller-token: the build's binary saw the driver's token: $(tr '\n' '|' <"$root/states-unit-caller-token/state/leaked-token")"
expect_no_line states-unit-caller-token 'good-token'
expect_only_unit states-unit-caller-token
# The build replaced or restarted as the driver subscribed to /ws: UNKNOWN before any change, no POST
# and no audio; each case first checks that the fake really replaced or restarted it.
for name in states-unit-ws-release states-unit-ws-restart; do
  [[ -s $root/$name/state/ws-replaced ]] \
    || check_failed "$name: the fake never replaced the unit as /ws opened, so the case shows nothing"
  expect_rc "$name" 2
  expect_line "$name" 'UNKNOWN: ghost-wispr-branch.service restarted or ended while the driver waited (process '
  expect_no_line "$name" 'restore:'
  expect_untouched "$name"
done
[[ $(cat "$root/states-unit-ws-release/state/unit" 2>/dev/null) == ghost-wispr.service ]] \
  || check_failed "states-unit-ws-release: the release did not take the build's place as /ws opened, so the case shows nothing"
[[ $(cat "$root/states-unit-ws-restart/state/starts" 2>/dev/null) == 2 ]] \
  || check_failed "states-unit-ws-restart: the build did not restart as /ws opened (starts: $(cat "$root/states-unit-ws-restart/state/starts" 2>/dev/null)), so the case shows nothing"

# Sol's review of #245 at a7196d9e.
# The build replaced by the release in mid-step: the exit never resumes or closes the replacement,
# and pauses it, since the run's saved resume makes it capture.
[[ $(cat "$root/states-unit-ring-release/state/unit" 2>/dev/null) == ghost-wispr.service ]] \
  || check_failed "states-unit-ring-release: the release did not take the build's place mid-step, so the case shows nothing"
after=$(sed -n '/^-- replaced by /,$p' "$root/states-unit-ring-release/state/curl.log" 2>/dev/null | grep -E '^(POST|PUT|PATCH|DELETE) ')
[[ $after == 'POST http://127.0.0.1:8080/api/pause' ]] \
  || check_failed "states-unit-ring-release: after the release took the build's place, the driver sent [$(tr '\n' '|' <<<"$after")], want POST /api/pause alone"
expect_rc states-unit-ring-release 1
expect_line states-unit-ring-release 'NOTE: what answers now was capturing, as the saved resume of the run makes a new process start: the driver paused it (POST /api/pause), which opens no microphone'
expect_line states-unit-ring-release 'FAIL: restore: ghost-wispr-branch.service restarted or ended during the run (process '
# No clock read between the last read of the unit and the first change: the fake clock never replaced
# the unit, and the run passed on the build.
[[ -s $root/states-unit-clock/state/clock-fake ]] || check_failed "states-unit-clock: the driver's clock was not the fake's, so the case shows nothing"
[[ $(cat "$root/states-unit-clock/state/clock-hook" 2>/dev/null) == armed ]] \
  || check_failed "states-unit-clock: no read of the unit after /ws opened armed the fake clock, so the case shows nothing"
[[ ! -e $root/states-unit-clock/state/clock-replaced ]] \
  || check_failed "states-unit-clock: the driver read its clock between its last read of the unit and its first change, where the fake replaced the unit"
expect_rc states-unit-clock 0
expect_builds states-unit-clock branch unit-settings
# The colliding key: the step still runs the build's binary, and the key reaches it as the unit
# holds it.
expect_rc states-unit-collide 0
expect_builds states-unit-collide branch unit-settings
expect_only_unit states-unit-collide
# A replacement inside the exit's restore: the unit is read right before each resume or close, and
# what answers is never resumed or closed.
[[ $(cat "$root/states-unit-cleanup-status/state/replace-at-status" 2>/dev/null) == 'done' ]] \
  || check_failed "states-unit-cleanup-status: the fake never replaced the unit at the restore's read of /api/status, so the case shows nothing"
after=$(sed -n '/^-- replaced by /,$p' "$root/states-unit-cleanup-status/state/curl.log" 2>/dev/null | grep -E '^(POST|PUT|PATCH|DELETE) ')
[[ $after == 'POST http://127.0.0.1:8080/api/pause' ]] \
  || check_failed "states-unit-cleanup-status: after the release took the build's place, the driver sent [$(tr '\n' '|' <<<"$after")], want POST /api/pause alone"
expect_rc states-unit-cleanup-status 1
expect_line states-unit-cleanup-status 'FAIL: restore: ghost-wispr-branch.service restarted or ended during the run (process '
# The release .env's loopback setting does not refuse a --unit run; the build's own environment is
# what the step reads.
expect_rc states-unit-env-loopback 0
expect_no_line states-unit-env-loopback 'already routes sound to the loopback'
expect_builds states-unit-env-loopback branch unit-settings

# wake-sound.
expect_rc wake 0
expect_line wake 'PASS: rig microphone: the room peaks at -62.0 dB'
expect_line wake 'PASS: voice timing log: the journal of ghost-wispr.service reads from its restart'
expect_line wake 'PASS: wake-sound: no call passed 400 ms'
expect_line wake 'NOTE: wake-sound call 3: '
expect_between 'wake: median' "$(measured wake 'wake-sound: median')" 60 280
grep -Fq 'GHOST_WISPR_SPEAKER_DEVICE' "$root/wake/state/started-env.2" && check_failed 'wake: the rig step moved the speaker off the Jabra'
grep -Fq -- "-D $rig " "$root/wake/state/arecord.log" || check_failed "wake: arecord did not record the rig microphone"
expect_restored wake
expect_no_leftovers wake
expect_rc wake-lag 0
expect_between 'wake-lag: median' "$(measured wake-lag 'wake-sound: median')" 60 280
expect_restored wake-lag
expect_rc wake-overrun 2
expect_line wake-overrun 'UNKNOWN: wake-sound: the longest call from wake_heard to the wake sound at the Jabra: between -100 and '
expect_no_line wake-overrun 'PASS: wake-sound: '
expect_restored wake-overrun
fake_overran wake-write-stall \
  || check_failed 'wake-write-stall: the fake held a sample about 70 ms unwritten, past the 61 ms its buffer allows, and logged no overrun'
expect_rc wake-write-stall 0 2
expect_no_line wake-write-stall 'FAIL: wake-sound: '
expect_restored wake-write-stall
# Decided by the anchors' bound where the capture ran unbroken: FAIL. After an overrun the early
# bounds come from the start alone, which a sampler held back before arecord's header leaves too
# early to place the median over 300 ms: FAIL or UNKNOWN, never PASS.
if floor_decided wake-median; then
  expect_rc wake-median 1
  expect_line wake-median 'more than 300 ms'
  expect_between 'wake-median: the median the negative control reports' "$(measured wake-median 'wake-sound: median')" 301 399
else
  expect_rc wake-median 1 2
  expect_no_line wake-median 'PASS: wake-sound: median'
fi
expect_restored wake-median
expect_rc wake-median-unsure 2
expect_line wake-median-unsure 'UNKNOWN: wake-sound: the '
expect_no_line wake-median-unsure 'FAIL: wake-sound: '
expect_restored wake-median-unsure
expect_line wake-median-unsure 'NOTE: recording: no capture substream names arecord, so the recording'"'"'s early bounds come from its start alone'
# late_wake_fail NAME: the early bound, in ms, of NAME's FAIL of wake-sound, by its median or by its
# longest call ("N ms or more").
late_wake_fail() {
  sed -n 's/^FAIL: wake-sound: \(median\|a call took\) \([0-9][0-9]*\) ms or more .*/\2/p' "$root/$1/out" | head -n 1
}
if floor_decided wake-median-slow-read; then
  expect_rc wake-median-slow-read 1
  expect_either_line wake-median-slow-read 'FAIL: wake-sound: median ' 'FAIL: wake-sound: a call took '
  expect_between "wake-median-slow-read: the FAIL's early bound, the true delay 600 ms" "$(late_wake_fail wake-median-slow-read)" 301 600
else
  expect_rc wake-median-slow-read 2
  expect_no_line wake-median-slow-read 'FAIL: wake-sound: '
fi
expect_no_line wake-median-slow-read 'NOTE: recording: no capture substream'
expect_restored wake-median-slow-read
if floor_decided wake-median-slow-read-behind; then
  expect_rc wake-median-slow-read-behind 1
  expect_line wake-median-slow-read-behind 'FAIL: wake-sound: a call took '
  expect_between "wake-median-slow-read-behind: the FAIL's early bound, the true delay 600 ms" "$(late_wake_fail wake-median-slow-read-behind)" 401 600
else
  expect_rc wake-median-slow-read-behind 2
  expect_no_line wake-median-slow-read-behind 'FAIL: wake-sound: '
fi
expect_restored wake-median-slow-read-behind
expect_rc wake-realtime-step 0
expect_line wake-realtime-step 'PASS: wake-sound: no call passed 400 ms'
expect_between 'wake-realtime-step: median' "$(measured wake-realtime-step 'wake-sound: median')" 60 280
[[ -s $root/wake-realtime-step/state/realtime-step-at ]] || check_failed 'wake-realtime-step: the fake service never stepped its wall clock'
expect_restored wake-realtime-step
expect_rc wake-max 1
expect_line wake-max 'FAIL: wake-sound: a call took '
expect_line wake-max 'more than 400 ms'
expect_restored wake-max
expect_rc wake-no-person 2
expect_line wake-no-person 'UNKNOWN: wake-sound: no person confirmed the rig microphone'
expect_untouched wake-no-person
expect_rc wake-blind 2
expect_line wake-blind 'UNKNOWN: voice timing log: sudo journalctl _SYSTEMD_USER_UNIT=ghost-wispr.service _PID='
expect_restored wake-blind
expect_rc wake-loud 2
expect_line wake-loud 'too loud to tell the Jabra from the room'
expect_restored wake-loud
expect_rc wake-no-rig 2
expect_line wake-no-rig 'UNKNOWN: wake-sound: the rig microphone plughw:CARD=Rigmic,DEV=0 is not connected'
expect_untouched wake-no-rig
expect_rc wake-no-timing 2
expect_line wake-no-timing 'UNKNOWN: voice timing log: the journal of ghost-wispr.service holds no "voice timing" line since its restart'
expect_restored wake-no-timing
expect_rc wake-earlier-boot 2
expect_line wake-earlier-boot 'UNKNOWN: voice timing log: the journal of ghost-wispr.service holds no "voice timing" line since its restart'
expect_restored wake-earlier-boot
expect_rc wake-earlier-run 2
expect_line wake-earlier-run 'UNKNOWN: voice timing log: the journal of ghost-wispr.service holds no "voice timing" line since its restart'
expect_restored wake-earlier-run
expect_rc wake-verbose 0
expect_line wake-verbose 'PASS: voice timing log: the journal of ghost-wispr.service reads from its restart'
expect_restored wake-verbose

# reach.
# reach_real_reads NAME: the PASS and FAIL lines of reach's real reads in NAME's output, not its control's.
reach_real_reads() {
  grep -E '^(PASS|FAIL): reach: ' "$root/$1/out" | grep -v '^PASS: reach: control: '
}
# reach_real_sent NAME: the requests of reach's real reads in NAME's fake curl log: Dispatch, the
# hub's /v1/sessions, its NATS port, and the unit's own session in /v1/registry. The control's reads
# go to 127.0.0.1, or ask the hub for a random id, so none of them is listed.
reach_real_sent() {
  grep -E 'dispatch\.example|envoy\.example:9020/v1/sessions$|telnet://envoy\.example:4222$|/v1/registry/pi-session-1$' "$root/$1/state/curl.log" 2>/dev/null
}
# expect_no_real_read NAME: NAME's step printed no line of a real read, and sent none.
expect_no_real_read() {
  [[ -z $(reach_real_reads "$1") ]] || check_failed "$1: a real read printed: $(reach_real_reads "$1" | tr '\n' '|')"
  [[ -z $(reach_real_sent "$1") ]] || check_failed "$1: the step sent a real read: $(reach_real_sent "$1" | tr '\n' ' ')"
}
expect_rc reach 0
for line in "PASS: reach: control: the Dispatch whoami probe reported the failure (000, no connection) at http://127.0.0.1:" \
  "PASS: reach: control: the Dispatch API (projects) probe reported the failure (000, no connection) at http://127.0.0.1:" \
  "PASS: reach: control: the Envoy hub /v1/sessions probe reported the failure (000, no connection) at http://127.0.0.1:" \
  'PASS: reach: control: the NATS INFO probe reported the failure (no answer) at 127.0.0.1:' \
  'PASS: reach: control: the /v1/registry probe reported the failure (404 not found) for session '; do
  expect_line reach "$line"
done
for line in "PASS: reach: Dispatch whoami with the Pi's token: 200, scopes []" "PASS: reach: Dispatch API (projects) with the Pi's token: 200" \
  'PASS: reach: Envoy hub /v1/sessions with no Authorization header: 200' "PASS: reach: TCP to the hub's NATS port (envoy.example:4222) answers with a NATS INFO" \
  "PASS: reach: the unit's own Envoy session pi-session-1 is live in /v1/registry"; do
  expect_line reach "$line"
done
# The five control lines all come before the first line of a real read.
reach_order=$(awk '/^(PASS|UNKNOWN): reach: control: / { controls++; if (real) late++; next } /^(PASS|FAIL): reach: / { real = 1 } END { print controls + 0, late + 0 }' "$root/reach/out")
[[ $reach_order == '5 0' ]] \
  || check_failed "reach: $reach_order (control lines, control lines after a real read), want 5 0; output: $(tr '\n' '|' <"$root/reach/out")"
# The registry control asks the hub for a session id in the form of the unit's own (uuid.NewString),
# so that the hub looks it up, and a fresh one each run: reach's and reach-busy's differ.
reach_ids=$(cat "$root/reach/state/curl.log" "$root/reach-busy/state/curl.log" 2>/dev/null \
  | sed -n 's|^GET http://envoy\.example:9020/v1/registry/\([0-9a-f]\{8\}-[0-9a-f]\{4\}-4[0-9a-f]\{3\}-[89ab][0-9a-f]\{3\}-[0-9a-f]\{12\}\)$|\1|p' | sort -u | grep -c .)
[[ $reach_ids == 2 ]] \
  || check_failed "reach, reach-busy: the controls asked the hub for $reach_ids distinct fresh UUIDs, want 2: $(cat "$root/reach/state/curl.log" "$root/reach-busy/state/curl.log" 2>/dev/null | grep -F /v1/registry/ | tr '\n' ' ')"
expect_untouched reach
# expect_no_real_read's control: in reach, which makes them, it finds all five real reads' requests.
reach_sent=$(reach_real_sent reach | grep -c .)
[[ $reach_sent == 5 ]] \
  || check_failed "reach: the fake curl logged $reach_sent requests of real reads, want 5: $(tr '\n' ' ' <"$root/reach/state/curl.log")"
expect_rc reach-none 1
expect_line reach-none "FAIL: reach: Dispatch whoami with the Pi's token: 000, no connection"
expect_line reach-none 'FAIL: reach: Envoy hub /v1/sessions with no Authorization header: 000, no connection'
expect_line reach-none "FAIL: reach: TCP to the hub's NATS port (envoy.example:4222): no answer"
expect_rc reach-scoped 1
expect_line reach-scoped "FAIL: reach: Dispatch whoami with the Pi's token: 200 with scopes [\"admin\"], want []"
expect_rc reach-gone 1
expect_line reach-gone 'FAIL: reach: /v1/registry/pi-session-1: 404 not found'
# A proxy that answers every address 200, the loopback port where nothing listens too, and greets
# every TCP connection with a NATS INFO: each of those four probes reports success at the control,
# so the step makes no real read. The registry probe judges the session's state, not the code alone.
expect_rc reach-proxy 2
for probe in 'Dispatch whoami' 'Dispatch API (projects)' 'Envoy hub /v1/sessions'; do
  expect_line reach-proxy "UNKNOWN: reach: control: the $probe probe is blind: it reported success at http://127.0.0.1:"
done
expect_line reach-proxy 'UNKNOWN: reach: control: the NATS INFO probe is blind: it reported success at 127.0.0.1:'
expect_line reach-proxy 'PASS: reach: control: the /v1/registry probe reported the failure (200 with no state, not live) for session '
expect_no_real_read reach-proxy
expect_untouched reach-proxy
# A hub that reports every session id live: the registry control reads the fresh id live.
expect_rc reach-hub-blind 2
expect_line reach-hub-blind 'UNKNOWN: reach: control: the /v1/registry probe is blind: it reported success for session '
expect_line reach-hub-blind "PASS: reach: control: the Dispatch whoami probe reported the failure (000, no connection) at http://127.0.0.1:"
expect_no_real_read reach-hub-blind
expect_untouched reach-hub-blind
# Every port but 40999 listens, at every kind of address ss prints, and each answers as Dispatch,
# the hub and NATS do: the control finds 40999, the one port where nothing listens, and passes.
expect_rc reach-busy 0
for probe in 'Dispatch whoami' 'Dispatch API (projects)' 'Envoy hub /v1/sessions'; do
  expect_line reach-busy "PASS: reach: control: the $probe probe reported the failure (000, no connection) at http://127.0.0.1:40999,"
done
expect_line reach-busy 'PASS: reach: control: the NATS INFO probe reported the failure (no answer) at 127.0.0.1:40999,'
expect_line reach-busy "PASS: reach: the unit's own Envoy session pi-session-1 is live in /v1/registry"
expect_untouched reach-busy
# ss cannot list the listening ports: no port is known to be one where nothing listens.
expect_rc reach-no-ss 2
expect_line reach-no-ss 'UNKNOWN: reach: control: cannot list the TCP ports this machine listens on (ss -ltnH: Cannot open netlink socket'
expect_no_real_read reach-no-ss
expect_untouched reach-no-ss
# A listener on every TCP port, 1 to 65535: no port refuses a connection, so the loopback probes have
# no target they cannot pass, and the step reads nothing. The fake's listing is the control that it
# listed every port.
[[ $(grep -c . "$root/reach-ports-full/state/ss-listening" 2>/dev/null) == 65535 ]] \
  || check_failed "reach-ports-full: the fake ss listed $(grep -c . "$root/reach-ports-full/state/ss-listening" 2>/dev/null) ports, want 65535"
expect_rc reach-ports-full 2
expect_line reach-ports-full 'UNKNOWN: reach: control: found no free TCP port: ss -ltnH lists a listener on every port from 1 to 65535, so none refuses a connection'
expect_no_real_read reach-ports-full
expect_untouched reach-ports-full
# No random session id can be read: the registry probe has no id the hub cannot hold, and the step
# reads nothing.
expect_rc reach-no-uuid 2
expect_line reach-no-uuid "UNKNOWN: reach: control: cannot read a random session id from $root/reach-no-uuid/state/no-uuid"
expect_no_real_read reach-no-uuid
expect_untouched reach-no-uuid
# The random session id reads as an empty line: read succeeds with no id, and the registry probe still
# has no id the hub cannot hold, so the step reads nothing.
expect_rc reach-empty-uuid 2
expect_line reach-empty-uuid "UNKNOWN: reach: control: cannot read a random session id from $root/empty-line-uuid"
expect_no_real_read reach-empty-uuid
expect_untouched reach-empty-uuid

# The recorder's faults, on wake-sound. Each fault turns the anchors' bound off, with the NOTE that
# names why, so the late chime that wake-median-slow-read, their control, FAILs reads UNKNOWN:
# never FAIL, never PASS.
for name in wake-capture-silent-xrun wake-arecord-suspend wake-capture-silent-restart wake-capture-no-trigger; do
  expect_rc "$name" 2
  expect_no_line "$name" 'FAIL: wake-sound'
  expect_no_line "$name" 'PASS: wake-sound: no call passed'
  expect_restored "$name"
done
expect_discontinuity wake-capture-silent-xrun 'NOTE: recording: the capture substream arecord held read XRUN during the recording, so the recording'"'"'s early bounds come from its start alone'
expect_discontinuity wake-arecord-suspend 'NOTE: recording: arecord reported a suspend, so the recording'"'"'s early bounds come from its start alone'
# The sampler's reads miss the 30 ms of XRUN on an idle machine and see the restart; on a loaded
# one a read can land in it, and the driver names the XRUN (Sol's review of #149 at 44738566). Both
# are true: either NOTE, and still UNKNOWN, never PASS.
expect_discontinuity wake-capture-silent-restart \
  'NOTE: recording: the capture substream arecord held read RESTARTED during the recording, so the recording'"'"'s early bounds come from its start alone' \
  'NOTE: recording: the capture substream arecord held read XRUN during the recording, so the recording'"'"'s early bounds come from its start alone'
expect_discontinuity wake-capture-no-trigger "NOTE: recording: the capture substream arecord held showed RUNNING with no trigger_time in the kernel's form"
# A sampler that failed partway is named, with its stderr; the control: a sampler that ran clean says
# nothing of its own.
expect_rc wake-sampler-crash 2
expect_line wake-sampler-crash 'UNKNOWN: recording: the sampler of'
expect_line wake-sampler-crash 'UnicodeDecodeError'
expect_no_line wake-sampler-crash 'after its last anchor'
expect_no_line wake-sampler-crash 'PASS: wake-sound: no call passed'
expect_restored wake-sampler-crash
expect_no_line wake 'UNKNOWN: recording: the sampler of'
# The driver and its sampler held up 8 s after arecord's header: with no capture substream, UNKNOWN;
# with the 250 ms buffer, a FAIL whose early bound never passes the true 600 ms, or UNKNOWN after an
# overrun the fake logged.
expect_rc wake-frozen 2
expect_no_line wake-frozen 'FAIL: wake-sound'
expect_no_line wake-frozen 'PASS: wake-sound: no call passed'
expect_restored wake-frozen
if floor_decided wake-frozen-floor; then
  expect_rc wake-frozen-floor 1
  # The anchors bound the chime within 271 ms of its true 600 ms, so the early bound can be under the
  # 400 ms a call may take and over the 300 ms median: either FAIL, as wake-median-slow-read's.
  expect_either_line wake-frozen-floor 'FAIL: wake-sound: median ' 'FAIL: wake-sound: a call took '
  expect_between "wake-frozen-floor: the FAIL's early bound, the true delay 600 ms" "$(late_wake_fail wake-frozen-floor)" 301 600
else
  expect_rc wake-frozen-floor 2
  expect_no_line wake-frozen-floor 'FAIL: wake-sound: '
fi
expect_restored wake-frozen-floor
for name in wake-frozen wake-frozen-floor; do
  [[ -s $root/$name/state/arecord-froze ]] || check_failed "$name: the fake arecord did not hold the driver up"
done
# A header rewritten as arecord ends: the call that passed still passes.
expect_rc wake-final-rewrite 0
expect_line wake-final-rewrite 'PASS: wake-sound: no call passed 400 ms'
expect_no_line wake-final-rewrite 'FAIL: wake-sound'
expect_restored wake-final-rewrite
}

check_cancel_cases() {
# playback-cancel. Each good cancel is a load case (expect_load_case): decided by its chime where
# its capture ran unbroken, and after an overrun a pass or UNKNOWN, never FAIL. The lines a pass
# alone prints are due only after a pass: after an overrun with the sampler held back before
# arecord's header, as a loaded machine can, the step reads UNKNOWN before it prints them (each
# such case read so with arecord-hold-200 and sampler-late-100 added, 2026-11-29).
expect_load_case cancel
expect_line cancel 'PASS: playback-cancel: the poller sees the speaker'\''s stream run at '
# Each stop is a POST /api/pause during the answer, and capture resumes after it; no clip stops it.
# The fake plays the start sound at each resume, a sound at the rig after the stop that the step
# must not take for audio of the cancelled answer.
expect_line cancel 'NOTE: playback-cancel stop 1: POST /api/pause stopped the answer; capture resumed '
expect_line cancel 'NOTE: playback-cancel stop 2: POST /api/pause stopped the answer; capture resumed '
[[ $(cat "$root/cancel/state/pause-stops" 2>/dev/null) == 2 ]] \
  || check_failed "cancel: the fake saw $(cat "$root/cancel/state/pause-stops" 2>/dev/null || printf 0) pauses during an answer, want 2"
grep -q 'stop\.wav' "$root/cancel/state/aplay.log" 2>/dev/null \
  && check_failed "cancel: the step played a stop clip: $(cat "$root/cancel/state/aplay.log")"
if passed cancel; then
  expect_line cancel 'NOTE: playback-cancel: calibration: the wake sound played alone (ghost-wispr play-sound) is heard at the rig microphone for 200 ms above -50 dB; a chime after a stop may be heard for up to 220 ms (the calibration and 20 ms)'
  expect_line cancel 'NOTE: playback-cancel: calibration: the start sound played alone (ghost-wispr play-sound) is heard at the rig microphone for 200 ms above -50 dB; the start sound after a stop may be heard for up to 220 ms (the calibration and 20 ms)'
  expect_line cancel 'NOTE: playback-cancel: the speaker logged 2 cancels: 0 by rewind, 2 by drop'
  expect_line cancel 'PASS: playback-cancel: 0 underruns over '
  expect_line cancel 'can miss a short underrun'
fi
expect_rc cancel-leak-into-start 1
expect_line cancel-leak-into-start "FAIL: playback-cancel stop 1: the sound at the resume's start sound is not the start sound alone: it lasts "
expect_restored cancel-leak-into-start
expect_restored cancel
# A stop played after a 7 s answer's natural end (late-clip holds the read that first shows each
# answer's first_audio for 7 s): still played into speech, stopped and timed, as in cancel. The fake
# held at least the two stop rounds' reads.
expect_load_case cancel-late-stop
held=$(cat "$root/cancel-late-stop/state/late-clip.log" 2>/dev/null | grep -c .)
((held >= 2)) || check_failed "cancel-late-stop: the fake held up $held reads, want at least the 2 stop rounds'"
expect_restored cancel-late-stop
expect_line cancel-held-start "NOTE: recording: arecord reported an overrun, so the recording's early bounds come from its start alone"
expect_load_case cancel-held-start
expect_restored cancel-held-start
expect_line cancel-held-start-late-sampler "NOTE: recording: arecord reported an overrun, so the recording's early bounds come from its start alone"
expect_rc cancel-held-start-late-sampler 2
expect_either_line cancel-held-start-late-sampler "from the next answer's first audio, after the chime, so whether it is audio of the cancelled answer is not known" \
  'the rig microphone did not hear the speech up to the stop'
expect_no_line cancel-held-start-late-sampler 'FAIL: playback-cancel'
expect_restored cancel-held-start-late-sampler
expect_line cancel-held-start-de "NOTE: recording: arecord reported an overrun, so the recording's early bounds come from its start alone"
fake_overran cancel-held-start-de || check_failed 'cancel-held-start-de: the fake logged no overrun, so the case tested no overrun message'
expect_load_case cancel-held-start-de
expect_restored cancel-held-start-de
# arecord-hold-200 makes the fake report a 200 ms overrun, so the recording is never shown
# continuous and the answer is timed against first_audio, whose window the start-only bounds can
# cover on a loaded machine: UNKNOWN there is the honest answer, never FAIL (#149's g11 and c31 of
# #156 read "starts between -1 and 31 ms from the next answer's first audio").
expect_load_case cancel-locked
[[ -s $root/cancel-locked/state/arecord-locked ]] || check_failed 'cancel-locked: the fake arecord never locked its file away, so the case tested no failed read'
expect_restored cancel-locked
expect_load_case cancel-lock-start
[[ -s $root/cancel-lock-start/state/arecord-locked ]] || check_failed 'cancel-lock-start: the fake arecord never locked its file away, so the case tested no failed read'
expect_restored cancel-lock-start
# cancel-lock-start-wrongly cannot overrun (its 5 s buffer), so its driver must name the wrong
# UNWATCHED, and unwatched_agreed must reject it for the pid file the fake found there. The rejection
# is expected, so it runs in a subshell: its FAIL line is read here, and counts nothing.
if fake_overran cancel-lock-start-wrongly; then
  check_failed "cancel-lock-start-wrongly: the fake overran, which its 5 s buffer must prevent, so the wrong UNWATCHED's rejection was not tested"
else
  expect_line cancel-lock-start-wrongly "$unwatched_note"
  if rejection=$(unwatched_agreed cancel-lock-start-wrongly); then
    check_failed "cancel-lock-start-wrongly: the self-test took the driver's wrong UNWATCHED as a fallback, though the fake found the pid file there"
  elif [[ $rejection != *"the fake's account of the pid file as its first sample landed is present"* ]]; then
    check_failed "cancel-lock-start-wrongly: the wrong UNWATCHED was not rejected for the pid file found there: ${rejection:-no reason given}"
  fi
fi
[[ -s $root/cancel-lock-start-wrongly/state/arecord-locked ]] || check_failed 'cancel-lock-start-wrongly: the fake arecord never locked its file away'
evidence=$(unwatched_evidence cancel-lock-start-wrongly)
[[ $evidence == present ]] \
  || check_failed "cancel-lock-start-wrongly: the fake's account of the pid file under its lock is $evidence, want present, so a wrong UNWATCHED would pass"
expect_restored cancel-lock-start-wrongly
if ! fake_overran cancel-unwatched; then
  unwatched_agreed cancel-unwatched || check_failed "cancel-unwatched: no line holds \"$unwatched_note\" that the fake agrees with"
fi
expect_load_case cancel-unwatched
expect_restored cancel-unwatched
expect_rc cancel-unsure 2
expect_line cancel-unsure 'UNKNOWN: playback-cancel stop 1: the rig microphone did not hear the speech up to the stop'
expect_no_line cancel-unsure "PASS: playback-cancel: no stop's speech was heard"
expect_restored cancel-unsure
if floor_decided cancel-slow-read; then
  chime_failures=$failures
  expect_rc cancel-slow-read 0
  expect_line cancel-slow-read "PASS: playback-cancel: no stop's speech was heard at the rig microphone 20 ms after it"
  expect_timed_against_chime cancel-slow-read
  chime_counted cancel-slow-read
else
  # An overrun leaves the start-only bounds, 1.5 s early here: cancel-unsure's case, which the
  # answer's timing does not reach.
  chime_overran+=(cancel-slow-read)
  expect_rc cancel-slow-read 2
  expect_line cancel-slow-read 'the rig microphone did not hear the speech up to the stop'
  expect_no_line cancel-slow-read "PASS: playback-cancel: no stop's speech was heard"
fi
expect_no_line cancel-slow-read 'NOTE: recording: no capture substream'
expect_restored cancel-slow-read
expect_load_case cancel-slow-start
expect_restored cancel-slow-start
expect_load_case cancel-rewind
passed cancel-rewind && expect_line cancel-rewind 'NOTE: playback-cancel: the speaker logged 2 cancels: 2 by rewind, 0 by drop'
expect_restored cancel-rewind
expect_load_case cancel-slow-status
expect_restored cancel-slow-status
# heard_after NAME: the milliseconds a FAIL line says a stop's speech was heard after it, or, from an
# UNKNOWN line, the late bound: an expected FAIL that comes back UNKNOWN fails on its exit status
# with both bounds printed, and its tail is still measured, never "nothing".
heard_after() {
  sed -n -e "s/^FAIL: playback-cancel: a stop's speech was heard at the rig microphone \([0-9]*\) ms after it.*/\1/p" \
    -e "s/^UNKNOWN: playback-cancel: stop [0-9]*'s speech was heard at the rig microphone up to \([0-9]*\) ms after it.*/\1/p" "$root/$1/out"
}
# heard_up_to NAME: the milliseconds an UNKNOWN line says a stop's speech was heard up to after it.
heard_up_to() {
  sed -n "s/^UNKNOWN: playback-cancel: stop [0-9]*'s speech was heard at the rig microphone up to \([0-9]*\) ms after it.*/\1/p" "$root/$1/out"
}
# heard_no_earlier NAME: the milliseconds a FAIL or UNKNOWN line says a stop's speech was heard no
# earlier than after it: the early bound of the tail it names.
heard_no_earlier() {
  sed -n "s/^\(FAIL\|UNKNOWN\): playback-cancel: .*no earlier than \([0-9]*\) ms after it.*/\2/p" "$root/$1/out"
}
# true_after_stop NAME TAG N: by the fake's own clock, how long after the Nth stop line (its time,
# which the driver times that cancel from) the rig stops hearing the sound that holds the first
# sound tagged TAG after it, before the next stop. The driver's analysis hears sounds less than
# 150 ms apart (accept-voice.sh's silence_ms) as one, so a word that runs into the chime within that
# is heard to the chime's end. Empty when the fake logged no such stop or sound.
true_after_stop() {
  python3 - "$root/$1/state" "$2" "$3" <<'EOF'
import json, os, sys
state, tag, n = sys.argv[1], sys.argv[2], int(sys.argv[3])
items = [json.loads(line) for line in open(os.path.join(state, "timeline.jsonl")) if line.strip()]
stops = sorted(i["due"] for i in items if i.get("kind") == "timing" and i.get("event") == "stop")
if len(stops) < n:
    sys.exit()
stop, after = stops[n - 1], stops[n] if len(stops) > n else float("inf")
word = next((i for i in items if i.get("kind") == "sound" and i.get("tag") == tag and stop < i["start"] < after), None)
if word is None:
    sys.exit()
end = word["end"]
for sound in sorted((i for i in items if i.get("kind") == "sound" and i["start"] >= word["start"]), key=lambda i: i["start"]):
    if sound["start"] - end < 150:
        end = max(end, sound["end"])
print(end - stop)
EOF
}
# expect_heard_holds NAME TAG: for each stop the fake played a TAG sound after, the driver's NOTE
# says how long the rig heard sound after that stop, from its early bound ("no earlier than") to its
# late one, and that interval holds the fake's true end of the sound that holds TAG
# (true_after_stop): the driver measured that sound, however late the step's own pace on a loaded
# machine brought it. The FAIL line gives the worst stop's interval, one of these.
expect_heard_holds() {
  local n high low truth checked=0
  while read -r n high low; do
    truth=$(true_after_stop "$1" "$2" "$n")
    [[ -n $truth ]] || continue
    checked=$((checked + 1))
    ((low <= truth && truth <= high)) \
      || check_failed "$1: the driver's interval for how long stop $n's speech was heard, $low to $high ms, leaves out the fake's true end of the sound that holds the $2, $truth ms after the stop"
  done < <(sed -n "s/^NOTE: playback-cancel stop \([0-9]*\): the rig microphone heard sound until \([0-9]*\) ms after the stop (no earlier than \([0-9]*\) ms.*/\1 \2 \3/p" "$root/$1/out")
  ((checked > 0)) \
    || check_failed "$1: no stop's interval to check against a $2 the fake played after it; output: $(tr '\n' '|' <"$root/$1/out")"
}
# expect_not_passed NAME LOW HIGH: a tail over the bound whose early bound may or may not be over
# it, by how late the recording's anchors were read: FAIL or UNKNOWN, never PASS, and the tail it
# names, late bound, between LOW and HIGH.
expect_not_passed() {
  local got
  got=$(cat "$root/$1/rc" 2>/dev/null)
  case $got in
    1) expect_between "$1: how long the tail is heard (FAIL)" "$(heard_after "$1")" "$2" "$3" ;;
    2) expect_between "$1: how long the tail is heard up to (UNKNOWN)" "$(heard_up_to "$1")" "$2" "$3" ;;
    *) check_failed "$1: exit status ${got:-none}, want 1 or 2; output: $(tr '\n' '|' <"$root/$1/out")" ;;
  esac
  expect_no_line "$1" "PASS: playback-cancel: no stop's speech was heard"
}
# cancel-behind guards the buffer in the residency only where the anchors' bound timed it: a loaded
# machine that holds the fake 11 ms past its 50 ms makes it overrun, and the case reads the
# start-only bounds, which no residency moves. floor_decided says so in the run's output.
floor_decided cancel-behind || true
if fake_overran cancel-behind; then
  # The start-only bounds can leave the next answer's start unknown first (a full run of #159, s6,
  # read "a sound at the rig microphone starts between -19 and 82 ms from the next answer's first
  # audio"): UNKNOWN either way, never PASS, never the FAIL of a good cancel.
  expect_rc cancel-behind 2
  expect_no_line cancel-behind "PASS: playback-cancel: no stop's speech was heard"
else
  expect_rc cancel-behind 2
  expect_line cancel-behind "UNKNOWN: playback-cancel: stop "
  expect_line cancel-behind ", but no earlier than "
  expect_between 'cancel-behind: how long the good cancel is heard up to, 50 ms behind' "$(heard_up_to cancel-behind)" 50 110
fi
expect_line cancel-behind 'PASS: playback-cancel: 0 underruns'
expect_no_line cancel-behind "FAIL: playback-cancel: a stop's speech was heard"
expect_restored cancel-behind
expect_rc cancel-behind-drain 1
expect_line cancel-behind-drain "FAIL: playback-cancel: a stop's speech was heard at the rig microphone "
expect_between 'cancel-behind-drain: how long the negative control is heard, 50 ms behind' "$(heard_after cancel-behind-drain)" 450 1000
expect_restored cancel-behind-drain
expect_load_case cancel-slow-wc
expect_restored cancel-slow-wc
expect_rc cancel-drain 1
expect_line cancel-drain "FAIL: playback-cancel: a stop's speech was heard at the rig microphone "
expect_between 'cancel-drain: how long the negative control is heard' "$(heard_after cancel-drain)" 400 900
expect_restored cancel-drain
expect_not_passed cancel-tail 30 120
expect_restored cancel-tail
# The word 150 ms after the stop, 250 ms long, so its end is 400 ms after the stop. Recorded by an
# arecord that starts at once, or opens its device 3 s late, its early bound is over the 20 ms bound
# too, and never over 400, as a bound that is never late keeps it: FAIL. Recorded by one that reads
# 1.5 s after its header, every early bound is more than 1.5 s early, so the recording cannot show
# that the rig heard the speech up to the stop: UNKNOWN, never FAIL or PASS.
expect_rc cancel-leak 1
expect_between 'cancel-leak: how long the leaked word is heard' "$(heard_after cancel-leak)" 150 500
expect_between 'cancel-leak: how long the leaked word is heard, at the least' "$(heard_no_earlier cancel-leak)" 21 400
expect_restored cancel-leak
expect_rc cancel-leak-slow-start 1
expect_line cancel-leak-slow-start "FAIL: playback-cancel: a stop's speech was heard at the rig microphone "
expect_between 'cancel-leak-slow-start: how long the leaked word is heard, at the least, with the device opened 3 s late' "$(heard_no_earlier cancel-leak-slow-start)" 21 400
expect_restored cancel-leak-slow-start
expect_rc cancel-leak-unsure 2
expect_line cancel-leak-unsure 'UNKNOWN: playback-cancel stop 1: the rig microphone did not hear the speech up to the stop'
expect_no_line cancel-leak-unsure "FAIL: playback-cancel: a stop's speech was heard"
expect_no_line cancel-leak-unsure "PASS: playback-cancel: no stop's speech was heard"
expect_restored cancel-leak-unsure
if floor_decided cancel-drain-slow-read; then
  expect_rc cancel-drain-slow-read 1
  expect_line cancel-drain-slow-read "FAIL: playback-cancel: a stop's speech was heard at the rig microphone "
  expect_between 'cancel-drain-slow-read: how long the drain is heard, at the least, with arecord held 1.5 s before its first read' "$(heard_no_earlier cancel-drain-slow-read)" 21 1000
else
  expect_rc cancel-drain-slow-read 2
  expect_no_line cancel-drain-slow-read "PASS: playback-cancel: no stop's speech was heard"
fi
expect_restored cancel-drain-slow-read
# The drain with arecord stalled in a write: FAIL or UNKNOWN, never PASS. On a loaded machine the
# fake can also overrun before the stall, and the driver then names the overrun, which turns the
# anchors' bound off as well. It is no floor case, so it does not count toward floor_cases.
expect_rc cancel-drain-terminal-stall 1 2
[[ -s $root/cancel-drain-terminal-stall/state/terminal-stall ]] \
  || check_failed 'cancel-drain-terminal-stall: the fake arecord never stalled, so the case shows nothing'
expect_discontinuity cancel-drain-terminal-stall 'NOTE: recording: the capture substream arecord held read CLOSED during the recording, so the recording'"'"'s early bounds come from its start alone'
expect_no_line cancel-drain-terminal-stall "PASS: playback-cancel: no stop's speech was heard"
expect_restored cancel-drain-terminal-stall
# The 8 s freeze before the recording's first sample: the anchors still bound its end, so the last
# stop's window, which runs to it, is decided as cancel's.
[[ -s $root/cancel-frozen-end/state/arecord-froze ]] \
  || check_failed 'cancel-frozen-end: the fake arecord did not hold the driver up, so the case shows nothing'
expect_load_case cancel-frozen-end
expect_restored cancel-frozen-end
# The same with the header rewritten before the close: the close is still named.
expect_rc cancel-drain-final-rewrite 1 2
[[ -s $root/cancel-drain-final-rewrite/state/terminal-stall ]] \
  || check_failed 'cancel-drain-final-rewrite: the fake arecord never stalled, so the case shows nothing'
expect_discontinuity cancel-drain-final-rewrite 'NOTE: recording: the capture substream arecord held read CLOSED during the recording, so the recording'"'"'s early bounds come from its start alone'
expect_no_line cancel-drain-final-rewrite "PASS: playback-cancel: no stop's speech was heard"
expect_restored cancel-drain-final-rewrite
# expect_window_within_recording NAME: the last stop's window, which runs to the recording's end,
# ends no later than arecord was told to stop, by the fake's clock (arecord-stopped-at): the driver's
# NOTE says the rig stayed quiet until the step's next sound, so many ms after the stop, and no sound
# after that time is in the file. The check prints ok, or why not, so that a check that read nothing
# fails.
expect_window_within_recording() {
  local result
  result=$(python3 - "$root/$1/state" "$root/$1/out" <<'EOF'
import json, os, re, sys
state, out = sys.argv[1], sys.argv[2]
items = [json.loads(line) for line in open(os.path.join(state, "timeline.jsonl")) if line.strip()]
stops = sorted(i["due"] for i in items if i.get("kind") == "timing" and i.get("event") == "stop")
try:
    stopped = [int(line.split()[0]) for line in open(os.path.join(state, "arecord-stopped-at")) if line.strip()]
except OSError:
    stopped = []
notes = re.finditer(r"^NOTE: playback-cancel stop (\d+): the rig microphone heard sound until .* until the step's next sound could start, (-?\d+) ms after it$", open(out).read(), re.M)
windows = {int(m[1]): int(m[2]) for m in notes}
if not stops or not stopped or len(stops) not in windows:
    print("no last stop's window to check: stops %r, arecord told to stop %r, windows %r" % (stops, stopped, windows))
elif stops[-1] + windows[len(stops)] > stopped[-1]:
    claim = stops[-1] + windows[len(stops)]
    print("the driver claims the rig quiet until %d ms, %d ms after arecord was told to stop at %d ms: audio it never recorded" % (claim, claim - stopped[-1], stopped[-1]))
else:
    print("ok")
EOF
  )
  [[ $result == ok ]] || check_failed "$1: ${result:-the check printed nothing}"
}
expect_load_case cancel-end-hold
expect_window_within_recording cancel-end-hold
expect_restored cancel-end-hold
expect_rc cancel-leak-late 1
expect_line cancel-leak-late "FAIL: playback-cancel: a stop's speech was heard at the rig microphone "
expect_between 'cancel-leak-late: how long the word after a long silence is heard' "$(heard_after cancel-leak-late)" 1300 1500
expect_restored cancel-leak-late
expect_rc cancel-leak-quiet 2
expect_line cancel-leak-quiet 'UNKNOWN: playback-cancel stop 1: the rig microphone did not hear the speech up to the stop'
expect_restored cancel-leak-quiet
expect_rc cancel-leak-chime 1
expect_line cancel-leak-chime "FAIL: playback-cancel: a stop's speech was heard at the rig microphone "
# How long after the stop the word is heard depends on the step's own pace to the next question,
# which a loaded machine stretches (Sol's run of #149 at 44738566: 9394 ms, past a fixed 6000 ms):
# the FAIL's interval must hold the fake's own end of the sound that holds the word, wherever it
# came. The word ends 70 ms before the chime starts, inside the analyser's 150 ms of silence, so the
# rig hears the two as one sound, to the chime's end.
expect_heard_holds cancel-leak-chime leaked-word
expect_restored cancel-leak-chime
expect_rc cancel-leak-chime-slow 1
expect_line cancel-leak-chime-slow "FAIL: playback-cancel: a stop's speech was heard at the rig microphone "
expect_heard_holds cancel-leak-chime-slow leaked-word
slow_word=$(true_after_stop cancel-leak-chime-slow leaked-word 1)
if [[ -z $slow_word ]] || ((slow_word <= 6000)); then
  check_failed "cancel-leak-chime-slow: the word ends ${slow_word:-never} ms after the stop, not past the 6000 ms an idle machine's pace stays within: the case did not slow the step"
fi
expect_restored cancel-leak-chime-slow
expect_rc cancel-leak-apart-chime 1
expect_line cancel-leak-apart-chime "FAIL: playback-cancel stop 1: a sound at the rig microphone starts "
expect_restored cancel-leak-apart-chime
if fake_overran cancel-leak-into-chime; then
  expect_rc cancel-leak-into-chime 1 2
  expect_no_line cancel-leak-into-chime "PASS: playback-cancel: no stop's speech was heard"
else
  expect_rc cancel-leak-into-chime 1
  expect_line cancel-leak-into-chime "FAIL: playback-cancel stop 1: the sound at the next question's chime is not the chime alone: it lasts "
fi
expect_restored cancel-leak-into-chime
expect_rc cancel-leak-after-chime 1
expect_line cancel-leak-after-chime "FAIL: playback-cancel stop 1: a sound at the rig microphone starts "
if chime_case cancel-leak-after-chime; then
  expect_line cancel-leak-after-chime "before the next question's answer can be heard there (timed against its chime in the same recording)"
  chime_counted cancel-leak-after-chime
fi
expect_restored cancel-leak-after-chime
expect_rc cancel-leak-before-first 1
expect_line cancel-leak-before-first "FAIL: playback-cancel stop 1: a sound at the rig microphone starts "
if chime_case cancel-leak-before-first; then
  expect_line cancel-leak-before-first "before the next question's answer can be heard there (timed against its chime in the same recording)"
  chime_counted cancel-leak-before-first
fi
expect_no_line cancel-leak-before-first "PASS: playback-cancel: no stop's speech was heard"
expect_restored cancel-leak-before-first
# A leak inside the speaker's queue is seen only by the chime path; after an overrun the fallback can
# miss it (#146's stated limit), so the case then says only that it fell back.
if chime_case cancel-leak-in-queue; then
  expect_rc cancel-leak-in-queue 1
  expect_line cancel-leak-in-queue "before the next question's answer can be heard there (timed against its chime in the same recording)"
  expect_no_line cancel-leak-in-queue "PASS: playback-cancel: no stop's speech was heard"
  chime_counted cancel-leak-in-queue
fi
expect_restored cancel-leak-in-queue
expect_load_case cancel-duplicate-audible
expect_no_line cancel-duplicate-audible 'more than one audible time'
expect_restored cancel-duplicate-audible
if chime_case cancel-duplicate-leak; then
  expect_rc cancel-duplicate-leak 1
  expect_line cancel-duplicate-leak "before the next question's answer can be heard there (timed against its chime in the same recording)"
  expect_no_line cancel-duplicate-leak "so a sound after its chime is timed against the answer's first_audio"
  expect_no_line cancel-duplicate-leak "PASS: playback-cancel: no stop's speech was heard"
  chime_counted cancel-duplicate-leak
fi
expect_restored cancel-duplicate-leak
expect_rc cancel-conflicting-audible 0 2
if capture_unbroken cancel-conflicting-audible; then
  expect_line cancel-conflicting-audible 'the timing log gives more than one audible time'
else
  expect_start_only_verdict cancel-conflicting-audible
fi
expect_no_line cancel-conflicting-audible 'the next answer is timed against its chime'
expect_restored cancel-conflicting-audible
if chime_case cancel-leak-in-queue-latency; then
  expect_rc cancel-leak-in-queue-latency 1
  expect_line cancel-leak-in-queue-latency "before the next question's answer can be heard there (timed against its chime in the same recording)"
  chime_counted cancel-leak-in-queue-latency
fi
expect_restored cancel-leak-in-queue-latency
expect_load_case cancel-latency
expect_no_line cancel-latency 'the timing log gives no audible times for the chime and the answer'
expect_restored cancel-latency
# Without audible lines the answer is timed against its first_audio, 30 ms before the rig hears it:
# placed after it only while the recording's early bounds are that close, from a sampler that read
# just before arecord's header or an anchor read while arecord lagged. A pass then; UNKNOWN where a
# loaded machine held the sampler back first (cancel-held-start-late-sampler shows that UNKNOWN);
# never a FAIL. first_audio_counted counts the pass.
if capture_unbroken cancel-no-audible; then
  expect_rc cancel-no-audible 0 2
  expect_line cancel-no-audible 'the timing log gives no audible times for the chime and the answer, so a sound after its chime is timed against the answer'
  if passed cancel-no-audible; then
    expect_line cancel-no-audible "PASS: playback-cancel: no stop's speech was heard at the rig microphone 20 ms after it"
  else
    expect_line cancel-no-audible "from the next answer's first audio, after the chime, so whether it is audio of the cancelled answer is not known"
  fi
else
  expect_start_only_verdict cancel-no-audible
fi
first_audio_counted cancel-no-audible
expect_no_line cancel-no-audible "FAIL: playback-cancel"
expect_restored cancel-no-audible
# cancel-no-audible-exact-start places its answers after their first_audio whatever the load, so it
# passes against first_audio in every run and counts toward first_audio_cases; a driver that reads
# UNKNOWN on the first_audio path fails it, and the guard with it.
fake_overran cancel-no-audible-exact-start || true
expect_rc cancel-no-audible-exact-start 0
expect_line cancel-no-audible-exact-start "PASS: playback-cancel: no stop's speech was heard at the rig microphone 20 ms after it"
expect_line cancel-no-audible-exact-start "so a sound after its chime is timed against the answer's first_audio"
[[ -s $root/cancel-no-audible-exact-start/state/start-synced ]] \
  || check_failed "cancel-no-audible-exact-start: the fake did not date its capture from the driver's start"
first_audio_counted cancel-no-audible-exact-start
expect_restored cancel-no-audible-exact-start
expect_rc cancel-leak-in-queue-no-audible 0 2
if capture_unbroken cancel-leak-in-queue-no-audible; then
  expect_line cancel-leak-in-queue-no-audible 'the timing log gives no audible times for the chime and the answer, so a sound after its chime is timed against the answer'
else
  expect_start_only_verdict cancel-leak-in-queue-no-audible
fi
expect_no_line cancel-leak-in-queue-no-audible "FAIL: playback-cancel"
expect_restored cancel-leak-in-queue-no-audible
expect_rc cancel-leak-before-first-no-audible 1
expect_line cancel-leak-before-first-no-audible "after the next question's chime ends, before its answer's first audio"
expect_restored cancel-leak-before-first-no-audible
expect_rc cancel-leak-in-queue-disrupted 0 2
if capture_unbroken cancel-leak-in-queue-disrupted; then
  expect_line cancel-leak-in-queue-disrupted "the speaker had 1 disruptions (replays, underruns or failures) between the chime's audible time and the answer's"
else
  expect_start_only_verdict cancel-leak-in-queue-disrupted
fi
expect_no_line cancel-leak-in-queue-disrupted "FAIL: playback-cancel"
expect_restored cancel-leak-in-queue-disrupted
if chime_case cancel-leak-in-queue-own-audible; then
  expect_rc cancel-leak-in-queue-own-audible 1
  expect_line cancel-leak-in-queue-own-audible "before the next question's answer can be heard there (timed against its chime in the same recording)"
  expect_no_line cancel-leak-in-queue-own-audible "PASS: playback-cancel: no stop's speech was heard"
  chime_counted cancel-leak-in-queue-own-audible
fi
expect_restored cancel-leak-in-queue-own-audible
expect_rc cancel-capture-gap 0 2
expect_line cancel-capture-gap 'NOTE: recording: arecord reported an overrun'
expect_line cancel-capture-gap 'the recording is not shown continuous'
expect_no_line cancel-capture-gap "FAIL: playback-cancel"
expect_restored cancel-capture-gap
for name in cancel-leak-apart-chime-gap cancel-leak-apart-chime-wide-gap; do
  expect_rc "$name" 1
  expect_line "$name" 'NOTE: recording: arecord reported an overrun'
  expect_line "$name" "FAIL: playback-cancel stop 1: a sound at the rig microphone starts beside the next question's chime, before its answer's first audio: 2 sounds there each end more than 20 ms after the stop"
  expect_restored "$name"
done
expect_rc cancel-gap-after-stop 0 2
expect_line cancel-gap-after-stop 'NOTE: recording: arecord reported an overrun'
expect_no_line cancel-gap-after-stop 'FAIL: playback-cancel'
expect_restored cancel-gap-after-stop
expect_load_case cancel-quiet-chime
passed cancel-quiet-chime \
  && expect_line cancel-quiet-chime 'NOTE: playback-cancel: calibration: the wake sound played alone (ghost-wispr play-sound) is heard at the rig microphone for 130 ms above -50 dB'
expect_restored cancel-quiet-chime
expect_rc cancel-leak-into-quiet-chime 1
expect_line cancel-leak-into-quiet-chime "FAIL: playback-cancel stop 1: the sound at the next question's chime is not the chime alone: it lasts "
expect_line cancel-leak-into-quiet-chime "than the calibration, the wake sound played alone (130 ms), by over 20 ms"
expect_restored cancel-leak-into-quiet-chime
# A louder wake sound, heard for 320 ms: the positive control of the calibration. A fixed bound of
# 300 ms on the step's first chime returned UNKNOWN here.
expect_load_case cancel-long-wake
if passed cancel-long-wake; then
  expect_line cancel-long-wake 'NOTE: playback-cancel: calibration: the wake sound played alone (ghost-wispr play-sound) is heard at the rig microphone for 320 ms above -50 dB; a chime after a stop may be heard for up to 340 ms (the calibration and 20 ms)'
  expect_line cancel-long-wake 'PASS: playback-cancel: 0 underruns over '
fi
expect_restored cancel-long-wake
# The calibrated bound still catches a word that runs into the louder chime.
# After a fake overrun the start-only bounds can leave the chime's window unknown (c33 of #156 read
# "a sound at the rig microphone starts between -139 and -49 ms from the next question's
# wake_heard"): UNKNOWN then, never PASS.
if fake_overran cancel-long-wake-leak; then
  expect_rc cancel-long-wake-leak 1 2
  expect_no_line cancel-long-wake-leak "PASS: playback-cancel: no stop's speech was heard"
else
  expect_rc cancel-long-wake-leak 1
  expect_line cancel-long-wake-leak "FAIL: playback-cancel stop 1: the sound at the next question's chime is not the chime alone: it lasts "
  expect_line cancel-long-wake-leak "than the calibration, the wake sound played alone (320 ms), by over 20 ms"
fi
expect_restored cancel-long-wake-leak
expect_rc cancel-sound-missing 2
expect_line cancel-sound-missing 'UNKNOWN: playback-cancel: this build has no ghost-wispr play-sound, which plays the wake sound alone to calibrate the rig'
expect_no_line cancel-sound-missing 'PASS: playback-cancel: the poller sees'
expect_restored cancel-sound-missing
expect_load_case cancel-clock-fast
expect_restored cancel-clock-fast
if capture_unbroken cancel-clock-slow; then
  expect_rc cancel-clock-slow 0
else
  expect_start_only_verdict cancel-clock-slow
fi
expect_restored cancel-clock-slow
# A 21 ms tail with the rig clock 200 ppm fast: over the bound at its late bound, and never over it
# at its early bound, which is early by the time from the driver's last read before arecord's header
# to the capture, and rounded down to the millisecond.
expect_rc cancel-tail-21-fast 2
expect_between 'cancel-tail-21-fast: how long a 21 ms tail is heard up to with the rig clock 200 ppm fast' "$(heard_up_to cancel-tail-21-fast)" 21 40
expect_no_line cancel-tail-21-fast "PASS: playback-cancel: no stop's speech was heard"
expect_restored cancel-tail-21-fast
expect_rc cancel-recorder-dies 2
expect_line cancel-recorder-dies 'UNKNOWN: recording: arecord stopped before the step ended it'
expect_restored cancel-recorder-dies
expect_rc cancel-no-chime 2
expect_line cancel-no-chime "UNKNOWN: playback-cancel stop 1: no sound at the rig microphone where the next question's chime belongs"
expect_restored cancel-no-chime
expect_rc cancel-no-wake 2
expect_line cancel-no-wake 'UNKNOWN: playback-cancel stop 1: the timing log has no wake_heard for the next question'
expect_restored cancel-no-wake
expect_rc cancel-underrun 1
expect_line cancel-underrun 'FAIL: playback-cancel: the speaker logged 1 underruns'
expect_restored cancel-underrun
expect_rc cancel-xrun 1
expect_line cancel-xrun 'FAIL: playback-cancel: the speaker logged no underrun, but the poller saw its stream in XRUN 1 times'
expect_restored cancel-xrun
expect_rc cancel-journal-error 2
expect_line cancel-journal-error 'UNKNOWN: playback-cancel: cannot read the speaker underrun lines from the journal: Failed to read journal: Input/output error'
expect_no_line cancel-journal-error 'PASS: playback-cancel: 0 underruns'
expect_restored cancel-journal-error
# The journal unreadable once the voice stops: UNKNOWN naming the read's error.
expect_rc cancel-journal-error-after-stop 2
expect_line cancel-journal-error-after-stop 'UNKNOWN: voice timing log: cannot read the journal of ghost-wispr.service (process '
expect_line cancel-journal-error-after-stop ': Failed to read journal: Input/output error'
expect_no_line cancel-journal-error-after-stop 'no stop line in the timing log'
expect_restored cancel-journal-error-after-stop
# expect_applied_late NAME N: stops.log shows N stops applied at least 7 s after they were due.
expect_applied_late() {
  local late
  late=$(sed -n 's/.*applied the stop of .*, due at [0-9]* (\([0-9]*\) ms late).*/\1/p' "$root/$1/state/stops.log" 2>/dev/null | awk '$1 >= 7000' | grep -c .)
  [[ $late == "$2" ]] || check_failed "$1: the fake applied $late of the $2 stops at least 7 s late"
}
expect_load_case cancel-late-apply
if passed cancel-late-apply; then
  expect_line cancel-late-apply 'NOTE: playback-cancel: the speaker logged 2 cancels: 0 by rewind, 2 by drop'
  expect_line cancel-late-apply 'PASS: playback-cancel: 0 underruns over '
fi
expect_applied_late cancel-late-apply 2
expect_restored cancel-late-apply
# Only the chime cases count, each in its own assertions after its chime-relative checks
# (chime_counted), never a scan of every case's output: cancel-underrun prints the NOTE, but its
# assertions check its underrun FAIL, not a chime verdict (Sol's review of #156 at 428ab1a8). The
# cases that fall back by design, and a chime case whose capture overran (cancel-capture-gap), must
# not time an answer against its chime at all.
for name in cancel-capture-gap cancel-no-audible cancel-leak-in-queue-no-audible cancel-leak-in-queue-disrupted; do
  ! grep -Eq -- "$chime_note_re" "$root/$name/out" 2>/dev/null \
    || check_failed "$name: its output shows a next answer timed against its chime, though the case falls back to first_audio"
done
# A run that counts no chime case tested none of the chime path, and never passes. When every chime
# case overran, that is the machine's load (a devbox at a load average near 2000 does it), and the
# run says so; when one ran with no overrun and still did not count, that is a defect, and it says so.
if ((chime_cases == 0)); then
  if ((${#chime_uncounted[@]} > 0)); then
    check_failed "0 cases decided by the chime path: ${#chime_uncounted[@]} chime cases ran with no overrun and did not count (${chime_uncounted[*]}), a defect in the chime path or its checks"
  else
    chime_overruns=0
    for name in "${chime_overran[@]}"; do
      chime_overruns=$((chime_overruns + $(cat "$root/$name/state/overruns" 2>/dev/null | grep -c .)))
    done
    check_failed "0 cases decided by the chime path: all ${#chime_overran[@]} chime cases overran (load: $chime_overruns overruns the fake logged); the chime path was not tested"
  fi
fi
printf 'NOTE: %d cases decided by the chime path\n' "$chime_cases"
# cancel-no-audible-exact-start passes against first_audio in every run of a sound driver, so a run
# that counts no such pass has a driver that reads UNKNOWN on that path, or a fixture that broke.
((first_audio_cases > 0)) \
  || check_failed "0 good cancels decided against the answer's first_audio, not even cancel-no-audible-exact-start, whose answers its fake places after their first_audio: the first_audio path was not tested"
printf 'NOTE: %d cases decided against the answer'"'"'s first_audio\n' "$first_audio_cases"
}

# agent-join (c-join-pi) in loopback mode, with no person: the meeting the step starts and plays
# --speech into, the two test Envoy sessions that join it, the pointers they get and the page that
# lists them. join runs the whole scenario and must pass; each other case is a build or a unit the
# step must not pass, and together they are its controls: no pointer in a window the step played
# speech in (the check's negative control), a window the unit stored no line in,
# which judges no pointer and is UNKNOWN; no joined-agents route; a JOIN the voice holds, which
# plays a sound; a pointer that holds a line of the meeting; one whose count is not its range's; one
# that comes after the join's last pointer; one that goes on after a LEAVE; a pointer with a line
# after its fields; an address that names another agent as the reader; a page that lists an agent
# with no title; a "Delete text" that removes the line; a probe that ends holding a body; a last
# pointer that leaves out a line stored after the pause; one that ends at a reading of the clock;
# and a Drive that keeps a meeting's folder. join-sorted-address, join-drive-late and
# join-late-line must pass: a unit that writes the same range and reader in another order is a unit
# behaving as the spec requires, a sync that records a meeting's folder while the cleanup runs
# still leaves nothing on Drive, and a last pointer that names a line stored after the pause is the
# unit doing what R3 asks. join-no-session-id is the one case where the step never reads the
# meeting its own resume started: its cleanup must still delete it, on the unit and on Drive.
# join-refined-early is the one case the step cannot answer: the replacement of the meeting's lines
# and their times lands before it reads them, so the times the last pointer named are gone and the
# step reports UNKNOWN rather than judging a unit on times that moved. join-late-title must pass: a
# unit whose registry read did not answer at the JOIN fills the title at a later page read, whose own
# registry read answers, and the step waits for it as it waits for the row. join-round-at-press must
# pass too: the unit's round runs whenever the meeting stores a line and the agent's interval has
# ended, so one fires between the step's last read and its pause. The fake holds B's rounds from the
# pointer the step reads before the pause to the pause (press_reads), so that round is the one
# pointer B gets before its last one, whatever the load. join-leave-slow is UNKNOWN: the unit
# records A's LEAVE more than half an interval after A's pointer arrived, so a round may have
# planned A before the leave landed and may still send it, and the step judges nothing. A pointer
# the unit planned before the leave and sent after it was stored is not reachable from the Pi: no
# field tells it from one already on the wire at the leave, and the step sends the LEAVE straight
# after a pointer to A arrives so that none is on the wire then. The unit's own test covers that
# race (TestALeaveBeforeTheSendStopsThePointer). The join-late-* cases are R3's 90 s, which counts
# from the store: the unit sends A its first pointer 85 s after it stored the meeting's first line
# (join-late-inside, which must pass) or 110 s after it (join-late-over, which must fail).
# join-late-over-read is join-late-over on a step that first reads the meeting's lines 30 s after
# the store: the step measures from the line's stored time, so it still fails the pointer that a
# window opened at its first read would pass at 80 s. join-late-interval is join-late-over's unit
# at a 20 s interval, where R3 states no bound: UNKNOWN, naming the interval. join-nostamp is an
# agent that stamps no CLOCK_MONOTONIC reading on what it receives, and join-wall-step a Pi whose
# wall clock steps 1 s just after the meeting's first line: the step cannot show that the wall
# time it measures by is the store's own, so each is UNKNOWN, never a pass.
# The step's waits for the fake, each its event timeout (the agent's registration, its sends, the
# page's row and leave, the pause, /ws), are 60 s, the driver's own default, and real, as these cases
# run at the Pi's pace (pi_pace). At the 10 s these cases once used, at a time scale of 0.25, a wait
# was 2.5 s real, which a loaded machine outlasted in /ws's connection and in an agent's registration
# (2026-12-31). No case needs one of these waits to run out, so a longer one costs a passing case
# nothing. The slow LEAVE (join-leave-slow) needs it longer than SLOW_LEAVE_MS, or the step would fail
# waiting for the page to show the leave before it could say what the delay means.
# Each case plays --speech (speech.wav, which the fake hears as one reading of the meeting) into the
# loopback, and no case has a person: launch gives the driver no input.
readonly join_args='--step agent-join --speech @speech.wav --event-timeout 60 --answer-timeout 60'
# A unit whose voice and paused listener are on (join-listener-closed): each pause of the meeting
# leaves it listening.
readonly join_listener_env=${original_env/GHOST_WISPR_VOICE_ENABLED=false/GHOST_WISPR_VOICE_ENABLED=true}$'\nGHOST_WISPR_VOICE_PAUSED_LISTENER=true'
readonly join_scenarios=(no-pointer silent no-route held-result words wrong-count pointer-after-end
  left-pointer pointer-tail wrong-reader no-title delete-drops-line probe-dies sorted-address drive-late
  late-line late-line-missed clock-to-ms no-session-id refined-early late-title round-at-press leave-stops-all
  left-late left-last rest-quiet late-inside late-over nostamp)
# device_certificate SECTION: the Pi's own certificate, made once in a run, which the agent-join and
# seal-retry steps read with openssl to sign in to Drive as the unit (new_case writes the
# credentials that name it). SECTION names the section in the failure.
device_certificate() {
  [[ -z $list_cases && ! -s $root/bin/device.crt ]] || return 0
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 -subj /CN=ghost-wispr \
    -keyout "$root/bin/device.key" -out "$root/bin/device.crt" 2>"$root/bin/openssl.err" \
    || check_failed "$1: openssl made no device certificate: $(tr '\n' ' ' <"$root/bin/openssl.err")"
}
run_agent_join_cases() {
  local scenario
  device_certificate agent-join
  # shellcheck disable=SC2086
  launch join agent-join '' -- $join_args
  for scenario in "${join_scenarios[@]}"; do
    # shellcheck disable=SC2086
    launch "join-$scenario" "agent-join,join-$scenario" '' -- $join_args
  done
  # A Drive that refuses the delete, in a case that ends at its first read of the page: the cleanup
  # must still delete the meeting on the unit, and say which folder it left. Its unit keeps the
  # meeting of one reading (keep-short), so that the unit syncs it and it has a folder to refuse.
  # shellcheck disable=SC2086
  launch join-drive-refuses 'agent-join,join-no-route,join-drive-refuses,keep-short' '' -- $join_args
  # join-no-route's unit discards the meeting of one reading as short, so it never syncs it: the
  # cleanup must delete it on the unit, say why it deleted no Drive folder, and not wait for one.
  # shellcheck disable=SC2086
  launch join-discarded 'agent-join,join-no-route,join-discarded' '' -- $join_args
  # A unit whose paused listener is on, which the step found closed: each pause of the meeting
  # leaves it listening, and the exit's restore must leave it closed and paused, as it found it.
  # shellcheck disable=SC2086
  launch join-listener-closed 'agent-join,join-listener-closed' '' "$join_listener_env" -- $join_args
  # join-late-over on a step that first reads the meeting's lines 30 s after the unit stored the
  # first one: the control that the step measures from the store and not from its own read.
  # shellcheck disable=SC2086
  launch join-late-over-read 'agent-join,join-late-over,slow-first-read' '' -- $join_args
  # The Pi's wall clock steps 1 s forward just after the meeting's first line (realtime-step at the
  # store, not at a clip): the time from that line to A's first pointer is 1 s off.
  # shellcheck disable=SC2086
  launch join-wall-step 'agent-join,join-wall-step,realtime-step' '' -- $join_args
  # shellcheck disable=SC2086
  launch join-leave-slow 'agent-join,join-leave-slow' '' -- $join_args
  # A unit set to another pointer interval: the step's windows and its bound on a leave are built on
  # the shipped 60 s, so it judges nothing, before it changes anything.
  # shellcheck disable=SC2086
  launch join-other-interval agent-join '' "$original_env"$'\nGHOST_WISPR_VOICE_JOIN_POINTER_INTERVAL=20s' -- $join_args
  # join-late-over's unit, whose late pointer fails at the shipped 60 s, on a 20 s interval: R3
  # states its bound at the shipped interval, so a unit at another one is outside R3 rather than
  # failing it. The step reports UNKNOWN, naming the interval, and judges that pointer neither way.
  # shellcheck disable=SC2086
  launch join-late-interval 'agent-join,join-late-over' '' "$original_env"$'\nGHOST_WISPR_VOICE_JOIN_POINTER_INTERVAL=20s' -- $join_args
  # A unit whose config the step reads sets no pointer interval: the shipped config sets 60s, so the
  # step cannot say which interval the unit runs, and judges nothing, before it changes anything.
  alt_config[join-no-interval]=${config_yaml/$'  join_pointer_interval: 60s\n'/}
  # shellcheck disable=SC2086
  launch join-no-interval agent-join '' "$original_env"$'\nGHOST_WISPR_CONFIG=alt.yaml' -- $join_args
  # Loopback mode's own controls. A restore that cannot put the .env back, whose rename onto it
  # fails (restore-env-fails), fails the run and keeps the saved copy; a meeting active when the
  # step starts is UNKNOWN, with nothing changed; and a unit that keeps a meeting the cleanup deletes
  # (join-keep-meeting) fails the run, which names the meeting.
  # shellcheck disable=SC2086
  launch join-restore-fails 'agent-join,restore-env-fails' '' -- $join_args
  # shellcheck disable=SC2086
  launch join-session-active 'agent-join,session-active' '' -- $join_args
  # shellcheck disable=SC2086
  launch join-keep-meeting 'agent-join,join-keep-meeting' '' -- $join_args
}

# expect_no_words NAME: the step printed no word of the meeting. Every line the fake transcript
# stores holds "acceptance test text", so a step that printed a pointer's body or a line it read
# would print it too.
expect_no_words() {
  ! grep -Fq -- 'acceptance test text' "$root/$1/out" \
    || check_failed "$1: the step printed a word of the meeting: $(grep -F -- 'acceptance test text' "$root/$1/out" | head -n 1)"
}

# expect_window_fail NAME WHO WINDOW: NAME's step failed because WHO got no pointer in the 90 s
# WINDOW, such as "before its LEAVE", and named how many lines recorder session echo-1 stored in
# that window: the count the fake gave at the step's last read of all the session's lines, at the
# window's end, less the count it gave at the read before that one, at the window's start
# (line-counts.log). Those two reads are the window's ends because the step reads all the lines
# nowhere between them and nowhere after its FAIL. The session already held lines at the window's
# start, so the count of all its lines is not the window's. It breaks if the step names a count
# other than the window's, such as the count of all the lines the session holds.
expect_window_fail() {
  local counts before after
  counts=$(awk '$1 == "echo-1" { print $2 }' "$root/$1/state/line-counts.log" 2>/dev/null | tail -n 2 | paste -sd ' ' -)
  read -r before after <<<"$counts"
  if [[ ! $before =~ ^[1-9][0-9]*$ || ! $after =~ ^[0-9]+$ ]] || ((after <= before)); then
    check_failed "$1: the fake logged no read of all the lines of recorder session echo-1 at a window's start that held lines, followed by one that held more, so the count the step names cannot be checked: ${counts:-no reads}"
    return
  fi
  expect_exact_line "$1" "FAIL: agent-join: $2 got no pointer in the 90 s $3, in which the unit stored $((after - before)) lines of recorder session echo-1"
}

# pointer_ms NAME VERDICT WHAT: the time NAME's step printed from a line's stored time to WHAT, in
# ms, in its line "VERDICT: agent-join: WHAT N ms after the unit stored ...", or nothing.
pointer_ms() {
  grep -oE "$2: agent-join: $3 [0-9]+ ms after the unit stored " "$root/$1/out" 2>/dev/null \
    | head -n 1 | grep -oE '[0-9]+ ms after' | grep -oE '^[0-9]+'
}

check_agent_join_cases() {
  local name what measured gap ends signalled between slow speech resumes pauses heard
  expect_rc join 0
  # Loopback mode: the step says so, asks no person, restarts the unit with the microphone and the
  # speaker on the loopback, and starts the meeting with a plain resume.
  expect_line join 'NOTE: agent-join: mode loopback: '
  expect_no_line join 'PERSON:'
  expect_line join 'PASS: loopback: ghost-wispr.service runs with GHOST_WISPR_MIC_DEVICE=Loopback GHOST_WISPR_SPEAKER_DEVICE=plughw:CARD=Loopback,DEV=0,SUBDEV=1'
  [[ $(sort -u "$root/join/state/resumes.log" 2>/dev/null) == plain ]] \
    || check_failed "join: the step's resumes were $(tr '\n' ' ' <"$root/join/state/resumes.log" 2>/dev/null), want plain ones alone"
  # --speech reaches the meeting at least once every 60 s until each pause: the fake logs each
  # resume, each clip the unit heard and each pause on its clock (join-speech.log), and the longest
  # span of a meeting with no clip is within 60 s. Two meetings, each with a clip.
  speech=$(awk '$2 == "resume" { on = 1; last = $1; resumes++; next }
    on && ($2 == "speech" || $2 == "pause") { if ($1 - last > gap) gap = $1 - last; last = $1; if ($2 == "speech") heard++ }
    $2 == "pause" && on { on = 0; pauses++ }
    END { printf "%d %d %d %d", resumes, pauses, heard, gap }' "$root/join/state/join-speech.log" 2>/dev/null)
  read -r resumes pauses heard gap <<<"$speech"
  if [[ ${resumes:-0} != 2 || ${pauses:-0} != 2 || ${heard:-0} -lt 2 || ${gap:-999999} -gt 60000 ]]; then
    check_failed "join: join-speech.log gives ${resumes:-0} resumes, ${pauses:-0} pauses, ${heard:-0} clips heard while recording and a longest span of ${gap:-no} ms with no clip; want 2, 2, 2 or more, and 60000 ms at most"
  fi
  expect_line join 'PASS: agent-join: test Envoy session A registered with the hub as probe-session-1'
  expect_line join 'PASS: agent-join: test Envoy session B registered with the hub as probe-session-2'
  expect_line join 'PASS: agent-join: A (probe-session-1) sent the voice JOIN'
  expect_line join 'PASS: agent-join: B (probe-session-2) sent the voice JOIN'
  expect_line join 'PASS: agent-join: the page of recorder session echo-1 lists A (probe-session-1) as "Ghost Wispr test agent"'
  expect_line join 'PASS: agent-join: the page of recorder session echo-1 lists B (probe-session-2) as "Ghost Wispr test agent"'
  expect_line join 'PASS: agent-join: the two JOIN messages played no sound'
  expect_line join "PASS: agent-join: A's first pointer: 1 lines in (0, "
  expect_line join "PASS: agent-join: B's first pointer: 1 lines in (0, "
  expect_line join 'reason leave message'
  expect_line join 'PASS: agent-join: in the 90 s after A left'
  expect_line join "PASS: agent-join: B's last pointer:"
  expect_line join 'ended true'
  expect_line join 'reason meeting ended'
  expect_line join 'PASS: agent-join: in the 90 s of the next meeting'
  expect_line join 'got no pointer'
  expect_line join "PASS: agent-join: B's pointer after it joined again:"
  # R3's 90 s counts from the store: the step prints the time from the stored time of the line each
  # pointer must name to that pointer, and a correct unit's are within it. B's first pointer after
  # it joined again names the lines the meeting held already, before the next line, so the step
  # reads it, leaves it behind, and judges the one that names the next line.
  for what in "A's first pointer reached A" "B's first pointer reached B" "B's pointer after it joined again reached B"; do
    measured=$(pointer_ms join PASS "$what")
    if [[ ! $measured =~ ^[0-9]+$ ]] || ((measured > 90000)); then
      check_failed "join: the step printed no time within 90 s from the stored line to \"$what\": ${measured:-none}"
    fi
  done
  expect_line join "NOTE: agent-join: B got 1 pointers whose range ends before the next line of recorder session echo-2, which name lines stored before it, before the one that names it"
  expect_line join 'PASS: agent-join: the refinement of recorder session echo-1 completed'
  expect_line join 'PASS: agent-join: after Delete text on line'
  expect_line join 'PASS: agent-join: cleanup: deleted recorder session echo-1 on the unit'
  expect_line join "PASS: agent-join: cleanup: deleted the Drive folder of recorder session echo-1 with the Pi's own Google identity"
  expect_line join 'PASS: agent-join: cleanup: the unit lists none of the 2 meetings the step recorded'
  # The two meetings and their Drive folders are gone, and the meeting recorded before the step is
  # still there: a cleanup that deleted everything would pass the line above too.
  [[ $(sort "$root/join/state/deleted.log" 2>/dev/null | paste -sd ' ' -) == 'echo-1 echo-2' ]] \
    || check_failed "join: the step deleted $(tr '\n' ' ' <"$root/join/state/deleted.log" 2>/dev/null), want echo-1 and echo-2"
  [[ $(sort "$root/join/state/drive-deleted.log" 2>/dev/null | paste -sd ' ' -) == 'folder-echo-1 folder-echo-2' ]] \
    || check_failed "join: the step deleted the Drive folders $(tr '\n' ' ' <"$root/join/state/drive-deleted.log" 2>/dev/null), want folder-echo-1 and folder-echo-2"
  grep -q '^earlier-1 ' "$root/join/state/session-reads.log" 2>/dev/null \
    && check_failed 'join: the step read the meeting someone recorded before it'
  # Each agent read the range its own pointer named, with its session id as the reader: a step that
  # read the whole session instead would log no reader.
  for name in probe-session-1 probe-session-2; do
    grep -q " $name\$" "$root/join/state/segment-reads.log" 2>/dev/null \
      || check_failed "join: no range was read with $name as its reader: $(tr '\n' '|' <"$root/join/state/segment-reads.log" 2>/dev/null)"
  done
  [[ -s $root/join/state/deleted-text.log ]] || check_failed 'join: the step deleted no line'"'"'s words'
  # stop_agents ends each test Envoy session by closing its input, and signals one only if it is
  # still there 5 s later. The fake probe logs how each ended (probe-ends.log): each must end by the
  # end of its input, which comes once no process but the step holds a writer of its pipe, so an
  # agent whose input another process holds open is signalled after 5 s instead. The step stops
  # them one after the other and asks the unit nothing until the later one has ended, so no request
  # of the step (unit-requests.log, on the same clock; /ws is its stream, open all along) falls
  # between the two ends. One that does shows that the step gave up its wait for the later agent,
  # which then ended only when another holder of its input let go. A bound of 5 s between the two
  # ends counted the step's own work between them too: a loaded run measured 7571 ms, with each
  # agent ended by its input (2027-01-01).
  ends=$(awk '{ print $1, $2 }' "$root/join/state/probe-ends.log" 2>/dev/null | sort | paste -sd ' ' -)
  [[ $ends == 'probe-session-1 input probe-session-2 input' ]] \
    || check_failed "join: stop_agents ended the test Envoy sessions so: ${ends:-nothing logged}; want each by the end of its input, with no signal"
  [[ -s $root/join/state/unit-requests.log ]] \
    || check_failed "join: the fake logged no request of the step (unit-requests.log), so nothing orders the step's work after the ends of its test Envoy sessions"
  between=$(awk 'FNR == NR { if ($2 == "input") t[++n] = $3; next }
    n == 2 && $3 != "/ws" && $1 > (t[1] < t[2] ? t[1] : t[2]) && $1 < (t[1] < t[2] ? t[2] : t[1]) { print; exit }' \
    "$root/join/state/probe-ends.log" "$root/join/state/unit-requests.log" 2>/dev/null)
  [[ -z $between ]] \
    || check_failed "join: the step asked the unit \"$between\" between the ends of its two test Envoy sessions, so it gave up its wait for the later one, which ended only when another holder of its input let go: $(tr '\n' '|' <"$root/join/state/probe-ends.log")"
  # No case ends a test Envoy session by a signal, the cases that end early, through join_cleanup,
  # too.
  for ends in "$root"/join/state/probe-ends.log "$root"/join-*/state/probe-ends.log; do
    [[ -f $ends ]] || continue
    name=${ends#"$root"/}
    signalled=$(awk '$2 == "signal" { print $1, "signal", $3 }' "$ends" | paste -sd ',' -)
    [[ -z $signalled ]] || check_failed "${name%%/*}: stop_agents ended a test Envoy session by a signal: $signalled"
  done
  # The negative control of c-join-pi: a unit that sends no pointer in a window the step played
  # speech in fails, and names the window, the lines the unit stored in it and the meeting. join-no-pointer
  # stops after each agent's first pointer, so the step's wait for A's pointer before its LEAVE
  # catches it; join-leave-stops-all stops every agent once A has left, so the wait for B's pointer
  # after the leave does. Silence is no pass either: a window the unit stored no line in is UNKNOWN,
  # which is no PASS of that window.
  expect_rc join-no-pointer 1
  expect_window_fail join-no-pointer A 'before its LEAVE'
  expect_no_line join-no-pointer 'PASS: agent-join: in the 90 s after A left'
  expect_rc join-leave-stops-all 1
  expect_window_fail join-leave-stops-all B 'after A left'
  expect_no_line join-leave-stops-all 'PASS: agent-join: in the 90 s after A left'
  expect_rc join-silent 2
  expect_line join-silent "UNKNOWN: agent-join: A's pointer before it left: the unit stored no line of recorder session echo-1 in this window"
  expect_no_line join-silent 'PASS: agent-join: in the 90 s after A left'
  # A build with no joined-agents route: the step fails, naming it, and never reads a 404 as a page
  # that lists nobody.
  expect_rc join-no-route 1
  expect_line join-no-route 'FAIL: agent-join: the page of recorder session echo-1: GET /api/sessions/echo-1/joined-agents answered 404, so the step read no list of the agents that listen to this meeting: either this build serves no such route, or the unit does not have this recorder session'
  expect_no_line join-no-route 'PASS: agent-join: the page of recorder session echo-1 lists'
  expect_rc join-held-result 1
  expect_line join-held-result 'FAIL: agent-join: a JOIN became a held result'
  expect_rc join-words 1
  expect_line join-words 'FAIL: agent-join: A'"'"'s first pointer: the pointer holds a line of the meeting word for word'
  expect_rc join-wrong-count 1
  expect_line join-wrong-count 'FAIL: agent-join: A'"'"'s first pointer: the range the pointer names gives 1 lines, and the pointer says 2'
  expect_rc join-pointer-after-end 1
  expect_line join-pointer-after-end 'FAIL: agent-join: B got a pointer after its last one, in the meeting it never joined'
  # A unit that goes on naming lines to an agent that left: the step must not take its own silence
  # for A's, and the window after A left is no pass.
  expect_rc join-left-pointer 1
  expect_line join-left-pointer 'FAIL: agent-join: A got a message after it left, which no left agent gets'
  expect_no_line join-left-pointer 'PASS: agent-join: in the 90 s after A left'
  # The same unit sending A its pointer one interval after B's first pointer after the leave, still
  # inside the window: the step judges A to the window's end, so it fails this unit too.
  expect_rc join-left-late 1
  expect_line join-left-late 'FAIL: agent-join: A got a message after it left, which no left agent gets'
  expect_no_line join-left-late 'PASS: agent-join: in the 90 s after A left'
  [[ -s $root/join-left-late/state/left-late.log ]] \
    || check_failed 'join-left-late: the fake sent A no pointer after its leave'
  # A unit that sends A one pointer 15 s before the end of the window after the leave: the step
  # judges A to the window's end, so it fails this unit too.
  expect_rc join-left-last 1
  expect_line join-left-last 'FAIL: agent-join: A got a message after it left, which no left agent gets'
  expect_no_line join-left-last 'PASS: agent-join: in the 90 s after A left'
  [[ -s $root/join-left-last/state/left-last.log ]] \
    || check_failed 'join-left-last: the fake sent A no pointer after its leave'
  # A unit that stops sending B pointers after the window that follows A's leave, while the meeting
  # stores lines: the step reads B's pointers of that window, so the one before the pause must be
  # new, and none comes.
  expect_rc join-rest-quiet 1
  expect_window_fail join-rest-quiet B 'before the pause'
  expect_no_line join-rest-quiet "PASS: agent-join: B's last pointer ends at"
  [[ -s $root/join-rest-quiet/state/rest-quiet.log ]] \
    || check_failed 'join-rest-quiet: the fake withheld no pointer from B after the window'
  # A line after a pointer's fields, where only a last pointer's one sentence may be: a body of
  # another shape may hold words of the meeting.
  expect_rc join-pointer-tail 1
  expect_line join-pointer-tail "FAIL: agent-join: A's first pointer: the message is not a pointer's prose, its six labelled fields and, in a last pointer, one sentence after them"
  # An address that names another agent as its reader: the step compares the three parameters by
  # their values, so a reader that is not this agent fails whatever order they are written in.
  expect_rc join-wrong-reader 1
  expect_line join-wrong-reader "FAIL: agent-join: A's first pointer: the address the pointer gives names the reader other-agent, and this agent is probe-session-1"
  # A page that lists an agent with no title names nobody, which is R2's list data.
  expect_rc join-no-title 1
  expect_line join-no-title 'FAIL: agent-join: the page of recorder session echo-1 lists A (probe-session-1) as "" 90 s after its JOIN, and the title of its Envoy session is "Ghost Wispr test agent"'
  expect_no_line join-no-title 'PASS: agent-join: the page of recorder session echo-1 lists A'
  # "Delete text" blanks a line's words and removes no line: a read that lost one read something
  # else, and the words being gone with it is no pass.
  expect_rc join-delete-drops-line 1
  expect_line join-delete-drops-line ' lines, and it gave '
  expect_no_line join-delete-drops-line 'PASS: agent-join: after Delete text on line'
  # A test Envoy session that ends holding a message: the step says why, and says it without the
  # body, which expect_no_words reads below. Whether it reads the end of the probe or the end of its
  # own window first is the machine's to decide, and both readings say the same thing, so the case
  # takes either.
  expect_rc join-probe-dies 2
  expect_either_line join-probe-dies 'UNKNOWN: agent-join: test Envoy session A ended before it registered' \
    'UNKNOWN: agent-join: test Envoy session A did not register within'
  # A unit that writes the same range and reader with the parameters sorted by name, as
  # url.Values.Encode does, behaves as the spec requires: the whole step passes.
  expect_rc join-sorted-address 0
  expect_line join-sorted-address "PASS: agent-join: A's first pointer: 1 lines in (0, "
  expect_line join-sorted-address "PASS: agent-join: B's last pointer:"
  for name in probe-session-1 probe-session-2; do
    grep -q " $name\$" "$root/join-sorted-address/state/segment-reads.log" 2>/dev/null \
      || check_failed "join-sorted-address: no range was read with $name as its reader: $(tr '\n' '|' <"$root/join-sorted-address/state/segment-reads.log" 2>/dev/null)"
  done
  # A sync that records the second meeting's Drive folder while the cleanup runs: the cleanup waits
  # for it and deletes it, and leaves nothing on Drive.
  expect_rc join-drive-late 0
  [[ $(sort "$root/join-drive-late/state/drive-deleted.log" 2>/dev/null | paste -sd ' ' -) == 'folder-echo-1 folder-echo-2' ]] \
    || check_failed "join-drive-late: the step deleted the Drive folders $(tr '\n' ' ' <"$root/join-drive-late/state/drive-deleted.log" 2>/dev/null), want folder-echo-1 and folder-echo-2"
  # A flush that finishes after the pause stores one more line of the meeting, and the last pointer
  # names it: the unit behaving as R3 asks, which a step that bounded the last pointer by its own
  # reading of the wall clock could never pass.
  expect_rc join-late-line 0
  expect_line join-late-line "PASS: agent-join: B's last pointer ends at "
  expect_line join-late-line ', the stored time of the newest line of recorder session echo-1, which stored none after it'
  # No line about the next meeting's stored times: a late flush of the meeting that ended is
  # stored after the next meeting's first lines, so comparing them fails a correct unit.
  # The same late line, left out of the last pointer: no round follows to name it, so the step fails
  # and says how many lines were stored after the cursor.
  expect_rc join-late-line-missed 1
  expect_line join-late-line-missed 'FAIL: agent-join: B'"'"'s last pointer ends at '
  expect_line join-late-line-missed ' stored 1 lines after it '
  expect_no_line join-late-line-missed "PASS: agent-join: B's last pointer ends at "
  # A last pointer that ends at a reading of the clock, past every line of its meeting.
  expect_rc join-clock-to-ms 1
  expect_line join-clock-to-ms 'which is the stored time of no line of recorder session echo-1'
  expect_no_line join-clock-to-ms "PASS: agent-join: B's last pointer ends at "
  # The unit records and names no session, so the step never reads the meeting its own resume
  # started: its cleanup must find it and delete it, on the unit and on Drive.
  expect_rc join-no-session-id 1
  expect_line join-no-session-id 'FAIL: agent-join: the unit opened no recorder session within 60 s'
  expect_line join-no-session-id 'NOTE: agent-join: cleanup: recorder session echo-1 started during the step and the step never read it'
  expect_line join-no-session-id 'PASS: agent-join: cleanup: deleted recorder session echo-1 on the unit'
  expect_line join-no-session-id "PASS: agent-join: cleanup: deleted the Drive folder of recorder session echo-1 with the Pi's own Google identity"
  [[ $(sort "$root/join-no-session-id/state/deleted.log" 2>/dev/null | paste -sd ' ' -) == 'echo-1' ]] \
    || check_failed "join-no-session-id: the step deleted $(tr '\n' ' ' <"$root/join-no-session-id/state/deleted.log" 2>/dev/null), want echo-1"
  # The replacement of the meeting's lines and their times lands before the step reads them: the
  # times the last pointer named are gone, so the step says it cannot tell, and judges nothing.
  expect_rc join-refined-early 2
  expect_line join-refined-early 'UNKNOWN: agent-join: '
  expect_line join-refined-early 'have already been replaced (refinement_status completed)'
  expect_no_line join-refined-early "PASS: agent-join: B's last pointer ends at "
  expect_no_line join-refined-early 'FAIL: agent-join:'
  # A unit that fills an agent's title at a page read after its JOIN, whose registry read at the JOIN
  # did not answer in time: the step waits for the title, and the whole run passes.
  expect_rc join-late-title 0
  expect_line join-late-title 'PASS: agent-join: the page of recorder session echo-1 lists A (probe-session-1) as "Ghost Wispr test agent"'
  expect_line join-late-title 'PASS: agent-join: the page of recorder session echo-1 lists B (probe-session-2) as "Ghost Wispr test agent"'
  expect_line join-late-title 'PASS: agent-join: the page of recorder session echo-2 lists B (probe-session-2) as "Ghost Wispr test agent"'
  # A round of the unit fires between the step's last read and its pause, so B gets an ordinary
  # pointer before its last one: the step reads it, leaves it behind and says how many it left, and
  # the run passes. A step that took the first message after the pause for the last pointer would
  # fail this unit.
  expect_rc join-round-at-press 0
  expect_line join-round-at-press 'NOTE: agent-join: B got 1 pointers of recorder session echo-1 before its last one, each sent while the meeting still recorded'
  expect_line join-round-at-press "PASS: agent-join: B's last pointer ends at "
  # A's LEAVE is recorded more than half the unit's interval after A's pointer arrived, so a round
  # may have planned A before the leave landed: the step reports UNKNOWN with the gap it measured,
  # and neither passes nor fails a unit on a window it cannot judge.
  expect_rc join-leave-slow 2
  expect_line join-leave-slow "UNKNOWN: agent-join: the page showed A's leave "
  expect_no_line join-leave-slow 'PASS: agent-join: in the 90 s after A left'
  expect_no_line join-leave-slow 'FAIL: '
  # The gap it names is the unit's: the fake records the LEAVE 40 s after it came, and the part of
  # the gap after A's line that the hub took the LEAVE is past the bound alone. A step that measured
  # only to that line would miss a unit that records a leave late.
  slow=$(grep -oE '\([0-9]+ s of it after the hub took the LEAVE\)' "$root/join-leave-slow/out" 2>/dev/null | grep -oE '^\([0-9]+' | tr -d '(')
  if ! [[ $slow =~ ^[0-9]+$ ]] || ((slow <= 30)); then
    check_failed "join-leave-slow: the UNKNOWN names ${slow:-no} s of the gap after the hub took the LEAVE, want more than 30 of the fake's 40"
  fi
  # A unit set to a 20 s interval: UNKNOWN, naming the setting, before the step changes anything.
  expect_rc join-other-interval 2
  expect_line join-other-interval "UNKNOWN: agent-join: the unit's pointer interval (voice.join_pointer_interval) is 20s"
  expect_line join-other-interval "R3 states its bound of 90 s at 60s, and that bound is UNKNOWN on this unit"
  expect_untouched join-other-interval
  # A unit whose config sets no pointer interval: UNKNOWN, naming the setting, before any change.
  expect_rc join-no-interval 2
  expect_line join-no-interval "UNKNOWN: agent-join: the step cannot read the unit's pointer interval (voice.join_pointer_interval)"
  expect_line join-no-interval "R3's bound of 90 s is UNKNOWN on this unit"
  expect_untouched join-no-interval
  # A correct unit whose LEAVE lands straight after A's pointer: the step measured the gap and it
  # was within the bound, so the window it judged is one in which no round had planned A.
  expect_line join "NOTE: agent-join: the page showed A's leave "
  # A Drive that keeps the folder: the cleanup deletes the meeting on the unit, says which folder is
  # left, and the run fails.
  expect_rc join-drive-refuses 1
  expect_line join-drive-refuses 'PASS: agent-join: cleanup: deleted recorder session echo-1 on the unit'
  expect_line join-drive-refuses 'FAIL: agent-join: cleanup: the Drive folder of recorder session echo-1 is still there'
  [[ ! -s $root/join-drive-refuses/state/drive-deleted.log ]] \
    || check_failed 'join-drive-refuses: Drive deleted a folder it refused'
  # A meeting the unit discarded as short, which it never syncs: the cleanup deletes it on the unit,
  # says why it deleted no folder, and reads it once, not for drive_folder_wait_s.
  expect_rc join-discarded 1
  expect_line join-discarded 'PASS: agent-join: cleanup: deleted recorder session echo-1 on the unit'
  expect_line join-discarded 'NOTE: agent-join: cleanup: recorder session echo-1 is a session the unit discarded as short, which the unit never syncs to Drive, so the step deleted no Drive folder'
  expect_no_line join-discarded 'named no Drive folder within'
  [[ ! -s $root/join-discarded/state/drive-deleted.log ]] \
    || check_failed "join-discarded: the step deleted the Drive folders $(tr '\n' ' ' <"$root/join-discarded/state/drive-deleted.log"), want none"
  [[ $(grep -c '^echo-1 discarded$' "$root/join-discarded/state/session-reads.log" 2>/dev/null) == 1 ]] \
    || check_failed "join-discarded: the cleanup read the discarded echo-1 $(grep -c '^echo-1 discarded$' "$root/join-discarded/state/session-reads.log" 2>/dev/null) times, want once"
  # The unit found closed, whose pauses leave it listening: the whole step passes, and the restore
  # writes the saved state back and restarts the unit, closed and paused, as the step found it.
  expect_rc join-listener-closed 0
  expect_line join-listener-closed 'PASS: restore: the saved capture state is 1 again'
  expect_line join-listener-closed 'PASS: restore: /api/status reads paused'
  [[ $(cat "$root/join-listener-closed/state/level" 2>/dev/null) == closed ]] \
    || check_failed "join-listener-closed: capture is $(cat "$root/join-listener-closed/state/level" 2>/dev/null) after the restore, want closed"
  grep -q 'ready=yes' "$root/join-listener-closed/state/pauses.log" 2>/dev/null \
    || check_failed 'join-listener-closed: no pause of the meeting left the unit listening, so the case did not test a restore from listening'
  # A restore whose rename onto the .env fails: the meetings are deleted first, and the run fails,
  # names the .env and keeps the saved copy. The .env the fake left is the run's own, so the
  # refusal was real.
  expect_rc join-restore-fails 1
  expect_line join-restore-fails 'PASS: agent-join: cleanup: the unit lists none of the 2 meetings the step recorded'
  expect_line join-restore-fails 'FAIL: restore: could not put the saved copy back as '
  expect_line join-restore-fails 'NOTE: the saved copy of '
  ! cmp -s -- "$root/join-restore-fails/env.original" "$root/join-restore-fails/deploy/.env" \
    || check_failed 'join-restore-fails: the .env is the original, so the fake refused no rename of the restore'
  # A meeting is active when the step starts: UNKNOWN before any change.
  expect_rc join-session-active 2
  expect_exact_line join-session-active 'UNKNOWN: agent-join: a session is active: session-0; the step changed nothing'
  expect_untouched join-session-active
  # A unit that keeps the second meeting when the cleanup deletes it: the run fails and names it, and
  # the restore still runs.
  expect_rc join-keep-meeting 1
  expect_line join-keep-meeting 'PASS: agent-join: cleanup: deleted recorder session echo-1 on the unit'
  expect_line join-keep-meeting 'FAIL: agent-join: cleanup: the unit still lists the meetings echo-2 the step recorded'
  expect_no_line join-keep-meeting 'PASS: agent-join: cleanup: the unit lists none'
  # A's first pointer 85 s after the unit stored the meeting's first line: inside R3's 90 s, and
  # the whole step passes. The fixture's own control: the fake held the pointer 85 s from the
  # store, and the step measured that, not a time from its own first read.
  expect_rc join-late-inside 0
  [[ $(awk '$1 == "probe-session-1" { print $2 }' "$root/join-late-inside/state/join-late.log" 2>/dev/null) == 85??? ]] \
    || check_failed "join-late-inside: the fake released A's first pointer $(tr '\n' ' ' <"$root/join-late-inside/state/join-late.log" 2>/dev/null)ms after it stored the meeting's first line, want 85 s"
  measured=$(pointer_ms join-late-inside PASS "A's first pointer reached A")
  if [[ ! $measured =~ ^[0-9]+$ ]] || ((measured < 85000 || measured > 90000)); then
    check_failed "join-late-inside: the step measured A's first pointer ${measured:-at no time} ms after the stored line, not the 85 s to 90 s the fake held it"
  fi
  # 110 s: past the 90 s. The step fails it whether its wait ended first, or it read the pointer
  # and measured it, which it does when its own first read of the line came more than 20 s late.
  expect_rc join-late-over 1
  grep -qE "FAIL: agent-join: (A got no pointer within 90 s after the unit stored the meeting's first line|A's first pointer reached A 1[0-9]{5} ms after the unit stored the meeting's first line, later than the 90 s R3 gives it)" \
    "$root/join-late-over/out" 2>/dev/null \
    || check_failed "join-late-over: no line fails A's first pointer for coming 110 s after the meeting's first line: $(grep -E '^(FAIL|UNKNOWN|PASS): agent-join: A' "$root/join-late-over/out" 2>/dev/null | head -n 2 | tr '\n' '|')"
  expect_no_line join-late-over "PASS: agent-join: A's first pointer reached A"
  # The same unit on a step that first read the meeting's lines 30 s after the store: the step
  # still waits 90 s past that read, reads the pointer at 110 s and fails it, measured from the
  # store. Measured from the read it would come at 80 s and pass.
  expect_rc join-late-over-read 1
  measured=$(pointer_ms join-late-over-read FAIL "A's first pointer reached A")
  if [[ ! $measured =~ ^[0-9]+$ ]] || ((measured < 110000)); then
    check_failed "join-late-over-read: the step did not fail A's first pointer at 110 s or more after the stored line: ${measured:-no FAIL with a time}"
  fi
  expect_line join-late-over-read "ms after the unit stored the meeting's first line, later than the 90 s R3 gives it"
  expect_no_line join-late-over-read "PASS: agent-join: A's first pointer reached A"
  # The control's own control: the step read no line of the meeting for those 30 s, so the gap it
  # controls was there (first-read-gap, which the fake writes at that read).
  gap=$(awk 'NR == 1' "$root/join-late-over-read/state/first-read-gap-echo-1" 2>/dev/null)
  if [[ ! $gap =~ ^[0-9]+$ ]] || ((gap < 30000)); then
    check_failed "join-late-over-read: the step first read a line of the meeting ${gap:-at no known time} ms after the unit stored it, not 30 s or more, so the case did not widen the gap it controls"
  fi
  expect_no_words join-late-over-read
  # join-late-over's unit at a 20 s interval: the late pointer that fails at the shipped 60 s is
  # UNKNOWN here, naming the interval and the bound, and neither a FAIL nor a PASS.
  expect_rc join-late-interval 2
  expect_line join-late-interval "UNKNOWN: agent-join: the unit's pointer interval (voice.join_pointer_interval) is 20s"
  expect_line join-late-interval "R3 states its bound of 90 s at 60s, and that bound is UNKNOWN on this unit"
  expect_no_line join-late-interval 'FAIL: '
  expect_untouched join-late-interval
  # An agent that stamps no CLOCK_MONOTONIC reading on what it receives: the step cannot show that
  # the wall clock held still between the line and the pointer, so it measures nothing.
  expect_rc join-nostamp 2
  expect_line join-nostamp "UNKNOWN: agent-join: A's first pointer, or A's registration, carries no CLOCK_MONOTONIC reading beside its wall time (at_mono_ns)"
  expect_no_line join-nostamp "PASS: agent-join: A's first pointer reached A"
  expect_no_line join-nostamp 'FAIL: '
  # The Pi's wall clock steps 1 s just after the first line: the time from that line to A's first
  # pointer is 1 s too long, and the step says why it judges nothing.
  expect_rc join-wall-step 2
  expect_line join-wall-step "UNKNOWN: agent-join: the Pi's wall clock moved "
  expect_line join-wall-step " ms against CLOCK_MONOTONIC between A's registration and A's first pointer, more than the 500 ms a slew moves it"
  expect_no_line join-wall-step "PASS: agent-join: A's first pointer reached A"
  expect_no_line join-wall-step 'FAIL: '
  [[ -s $root/join-wall-step/state/realtime-step-at ]] || check_failed 'join-wall-step: the fake never stepped its wall clock'
  expect_no_words join-wall-step
  # No case prints a word of the meeting or asks for a person, and each that changed the unit
  # restores it: the .env byte for byte, the saved capture state, and the unit running paused.
  for name in join join-drive-refuses join-discarded join-listener-closed join-keep-meeting join-late-over-read \
    join-wall-step join-leave-slow "${join_scenarios[@]/#/join-}"; do
    expect_no_words "$name"
    expect_no_line "$name" 'PERSON:'
    expect_restored "$name"
  done
}

# seal-retry (#t-meeting-seal), with no person, on the loopback: the step restarts the unit with its
# microphone and speaker on the loopback, and plays --speech into it for each meeting, which it
# starts with POST /api/resume and ends with POST /api/pause. An ordinary end first, then --runs
# meetings that test agent S joins, each with the step's hold in the unit's database before the
# pause, so that the end's refinement waits for the sealed lines; the step stops the unit at once,
# drops the hold, starts it, and reads the refinement to completed; last, a stop after every
# completion, which must owe none. The fake hears the speech as a line of the meeting only when the
# unit's microphone is the loopback (aplay). It keeps the roster in the case's database as the unit
# does (joined_agents), so the hold is seal-hold.sql's real trigger, and each meeting's end is a real
# UPDATE of each open join (seal_end). seal passes over 3 runs, with a bystander agent in each
# meeting, whose join the hold must not refuse. Each other case, over 1 run, is a negative of the
# step's verdict or of one of its guards: a release with no roster (UNKNOWN before any change); one
# whose end does not wait, so no line says the stop ended a wait (the run UNKNOWN); one whose stop
# cuts off a refinement that runs (UNKNOWN, counted as cut off while running); a stop that comes
# before the end's hook (no line says it ended the wait); a retry logged before what the start owes
# (not in order); a start that loses what the stop cut off, one that retries it twice and one whose
# retry fails (each a FAIL); a start that owes a refinement that completed (the control of the
# restarts fails); an ordinary end that logs its completion twice (the control of the runs fails);
# and a release that logs no recovery line (UNKNOWN at the restart onto the loopback). Then a start
# that retries the completed ordinary end once (the control fails), a start that owes a retry and
# runs none (a FAIL), and a release that logs no completion line (UNKNOWN at the ordinary end); an
# earlier meeting that still refines (the step waits for it before its first restart); and a unit
# that, before a stop of the step's, is in use or was restarted by something else (UNKNOWN, the
# step stops nothing, and its exit drops the hold it put in). The cases of
# the loopback's contract: an exit whose restore cannot put the .env back (a FAIL, though the run
# passed); a cleanup that leaves one of the step's meetings on the unit (a FAIL); and a session
# active at the start (UNKNOWN before any change). seal-killed kills the driver while its first stop
# of the unit holds, with its hold in the database and the .env on the loopback: the next run
# refuses that .env, changing nothing; once the .env is put back by hand, as that refusal asks, the
# run after it drops the hold the killed one left, at once, ends the open join of the killed run's
# test agent, deletes the killed run's meetings, each still the one it recorded (its run marker),
# with its own, and passes. seal-killed-late kills the driver once its first meeting ended; then
# someone records person-1, to which the killed run's test agent's open join binds: the run after
# the refused one ends that join and deletes the killed run's meeting, never person-1. seal-sigpipe
# closes the driver's output once its hold is in, as a Ctrl-C that ends the tee the output goes
# through does: the driver's next write finds no reader, and its exit still drops the hold and puts
# the unit back. seal-term-stopped sends the driver SIGTERM once its first stop with the hold in has
# stopped the unit: its exit drops the hold, starts the unit again, deletes the step's meetings
# through it, and puts the .env back. seal-sync-cut records each meeting's Drive folder 30 s after
# its refinement completed, and a stop before then leaves it unrecorded past the cleanup's wait: the
# step waits for each folder. The unit's other meetings, before the step's first restart: one
# someone records while the step waits, which its exit leaves (seal-other-recorded); one still being
# recorded (seal-other-active, UNKNOWN before any change); one whose refinement never ends
# (seal-others-stuck, UNKNOWN after 900 s, before any change); a meeting the unit discarded as short,
# a test session, and database rows that owe no retry the unit's start takes, none of which the step
# waits for (seal-stale-pending); and an automatic retry the database holds under way, which reads
# failed through the API, and which the step waits for (seal-retry-claimed). The controls: a start
# that owes a run's meeting a retry again once it completed (seal-run-reowed, over 2 runs); a start
# after every completion that retries a run's meeting with no owed line (seal-control-uncounted), or
# leaves its refinement failed (seal-control-status); and an ordinary end whose refinement fails
# (seal-ordinary-failed): each a FAIL. The step's waits for the fake are the driver's 60 s, as in
# agent-join, and real, as these cases run at the Pi's pace (pi_pace), but for seal-others-stuck and
# seal-stale-pending, at the test's time scale; a case whose step waits for a wait line or a recovery
# line that never comes waits all of them.
readonly seal_args='--step seal-retry --speech @speech.wav --event-timeout 60 --answer-timeout 60'
readonly seal_scenarios=(no-roster no-hold running-cut stop-before-hook out-of-order lost retry-twice retry-fails
  owes-completed twice-refined no-recovery-line env-restore-fails delete-refused other-refining busy-at-stop
  restarted control-retried no-retry no-completion-line term-stopped sync-cut other-recorded other-active
  stale-pending others-stuck control-uncounted control-status ordinary-failed retry-claimed)
run_seal_retry_cases() {
  local scenario
  device_certificate seal-retry
  # shellcheck disable=SC2086
  launch seal seal-retry,seal '' -- $seal_args --runs 3
  for scenario in "${seal_scenarios[@]}"; do
    # shellcheck disable=SC2086
    launch "seal-$scenario" "seal-retry,seal-$scenario" '' -- $seal_args --runs 1
  done
  # shellcheck disable=SC2086
  launch seal-session-active seal-retry,session-active '' -- $seal_args --runs 1
  # shellcheck disable=SC2086
  launch seal-run-reowed seal-retry,seal-run-reowed '' -- $seal_args --runs 2
  # seal-killed's driver: the driver in the background until its first stop of the unit holds (the
  # fake's seal-stop-held); then that process killed with SIGKILL, which leaves the hold in the
  # database, the meeting's refinement waiting and the .env on the loopback. Then the driver again,
  # which must refuse that .env; then the .env put back by hand; then the driver once more, in this
  # process, with the same arguments. A first run that ends before its stop holds ends the case,
  # with its status.
  {
    printf '#!/usr/bin/env bash\n'
    printf 'driver=%q\n' "$driver"
    cat <<'EOF'
bash "$driver" "$@" </dev/null &
first=$!
deadline=$((SECONDS + 600))
until [[ -e $GW_FAKE_STATE/seal-stop-held ]]; do
  if ! kill -0 "$first" 2>/dev/null || ((SECONDS > deadline)); then
    kill -KILL "$first" 2>/dev/null
    wait "$first"
    printf 'TEST: seal-killed: the first run ended (status %s) before its stop of the unit held\n' "$?"
    exit 3
  fi
  sleep 0.2
done
kill -KILL "$first"
wait "$first"
printf 'TEST: seal-killed: killed the first run (status %s) while its stop held, with %s holds in the database\n' \
  "$?" "$(tr -d '\n' <"$GW_FAKE_STATE/seal-stop-held")"
bash "$driver" "$@" </dev/null
printf 'TEST: seal-killed: the run after the kill ended with status %s\n' "$?"
cp -- "$GW_FAKE_STATE/../env.original" "$GHOST_WISPR_DEPLOY_DIR/.env" && chmod 0640 "$GHOST_WISPR_DEPLOY_DIR/.env" \
  || { printf 'TEST: seal-killed: could not put the .env back by hand\n'; exit 3; }
printf 'TEST: seal-killed: put the original .env back by hand\n'
exec bash "$driver" "$@" </dev/null
EOF
  } >"$root/seal-killed.sh"
  case_driver[seal-killed]=$root/seal-killed.sh
  # shellcheck disable=SC2086
  launch seal-killed seal-retry,seal-killed '' -- $seal_args --runs 1
  # seal-killed-late's driver: the driver in the background until its first meeting, the ordinary
  # end, has ended (the fake's seal.json names it), so that its run marker names its test agent and
  # that meeting; then that process killed with SIGKILL. Then someone records person-1, to which the
  # killed run's test agent's open join binds (the fake's seal_killed_late). Then the driver again,
  # which must refuse the .env on the loopback; then the .env put back by hand; then the driver once
  # more, in this process, with the same arguments.
  {
    printf '#!/usr/bin/env bash\n'
    printf 'driver=%q bin=%q\n' "$driver" "$root/bin"
    cat <<'EOF'
bash "$driver" "$@" </dev/null &
first=$!
deadline=$((SECONDS + 600))
until grep -q '"session"' "$GW_FAKE_STATE/seal.json" 2>/dev/null; do
  if ! kill -0 "$first" 2>/dev/null || ((SECONDS > deadline)); then
    kill -KILL "$first" 2>/dev/null
    wait "$first"
    printf 'TEST: seal-killed-late: the first run ended (status %s) before its first meeting ended\n' "$?"
    exit 3
  fi
  sleep 0.2
done
kill -KILL "$first"
wait "$first"
printf 'TEST: seal-killed-late: killed the first run (status %s) once its first meeting ended\n' "$?"
(cd -- "$bin" && python3 -c 'import fakepi_lib; fakepi_lib.seal_killed_late()') \
  || { printf 'TEST: seal-killed-late: could not record person-1 and the open join that binds to it\n'; exit 3; }
bash "$driver" "$@" </dev/null
printf 'TEST: seal-killed-late: the run after the kill ended with status %s\n' "$?"
cp -- "$GW_FAKE_STATE/../env.original" "$GHOST_WISPR_DEPLOY_DIR/.env" && chmod 0640 "$GHOST_WISPR_DEPLOY_DIR/.env" \
  || { printf 'TEST: seal-killed-late: could not put the .env back by hand\n'; exit 3; }
printf 'TEST: seal-killed-late: put the original .env back by hand\n'
exec bash "$driver" "$@" </dev/null
EOF
  } >"$root/seal-killed-late.sh"
  case_driver[seal-killed-late]=$root/seal-killed-late.sh
  # shellcheck disable=SC2086
  launch seal-killed-late seal-retry,seal-killed-late '' -- $seal_args --runs 1
  # seal-sigpipe's driver: the driver's output through a reader that stops reading, and closes the
  # pipe, at the line that says the step's hold is in; the driver's stderr goes to a file of the case.
  # python3 sets SIGPIPE back to its default for the driver: a test started by a process that ignores
  # it (as a CI runner may) passes that on, and bash can trap no signal it was started ignoring, so
  # its writes would fail and the driver run on to its end, which is not the case this one tests.
  {
    printf '#!/usr/bin/env bash\n'
    printf 'driver=%q\n' "$driver"
    cat <<'EOF'
python3 -c 'import os, signal, sys; signal.signal(signal.SIGPIPE, signal.SIG_DFL); os.execvp(sys.argv[1], sys.argv[1:])' \
  bash "$driver" "$@" </dev/null 2>"$GW_FAKE_STATE/driver-stderr" | {
  while IFS= read -r line; do
    printf '%s\n' "$line"
    [[ $line != *': the hold is in '* ]] || break
  done
}
status=${PIPESTATUS[0]}
printf 'TEST: seal-sigpipe: the output closed once the hold was in; the driver ended with status %s\n' "$status"
exit "$status"
EOF
  } >"$root/seal-sigpipe.sh"
  case_driver[seal-sigpipe]=$root/seal-sigpipe.sh
  # shellcheck disable=SC2086
  launch seal-sigpipe seal-retry,seal-sigpipe '' -- $seal_args --runs 1
}

# seal_triggers DB: how many triggers named as the seal-retry step's hold the database DB holds, or
# "unreadable".
seal_triggers() {
  python3 -c 'import sqlite3, sys
print(sqlite3.connect(sys.argv[1]).execute("SELECT count(*) FROM sqlite_master WHERE type = ? AND name = ?", ("trigger", "accept_voice_seal_retry_hold")).fetchone()[0])' \
    "$1" 2>/dev/null || printf 'unreadable'
}

# seal_run_unknown NAME COUNTS WHY: NAME's one run is UNKNOWN, with the journal's COUNTS for its
# meeting and WHY, and the step's verdict is UNKNOWN: no run of the 1 proven.
seal_run_unknown() {
  expect_rc "$1" 2
  expect_exact_line "$1" "UNKNOWN: seal-retry: run 1 of 1: recorder session echo-2 is not proven interrupted: $2; $3. Its refinement_status is completed"
  expect_exact_line "$1" 'UNKNOWN: seal-retry: 0 of 1 runs proven interrupted: each refinement completed, but in no run does the journal show the stop ending the wait and the next start retrying it once'
}

# seal_unit_calls NAME: the fake systemctl's restarts, stops and starts in NAME, after the one that
# set the case up, in order, one word each.
seal_unit_calls() {
  tail -n +2 "$root/$1/state/systemctl.log" 2>/dev/null | grep -Ex 'restart|stop|start' | paste -sd ' ' -
}

check_seal_retry_cases() {
  local name run counts refused bystanders control_db calls played joins
  local no_stop_line='no line says the stop ended its wait: the stop missed the wait, or this release writes no such line'
  local proven_one='PASS: seal-retry: 1 of 1 runs proven interrupted, 0 UNKNOWN; every refinement completed (refinement_status completed)'
  # The pass: three runs proven, each in order, the control of the runs (an ordinary end) and the
  # control of the restarts (a stop after every completion) passed, on the loopback, with no person.
  expect_rc seal 0
  expect_exact_line seal 'PASS: seal-retry: 3 of 3 runs proven interrupted, 0 UNKNOWN; every refinement completed (refinement_status completed)'
  expect_line seal 'NOTE: seal-retry: mode loopback: no person;'
  expect_exact_line seal 'PASS: loopback: ghost-wispr.service runs with GHOST_WISPR_MIC_DEVICE=Loopback GHOST_WISPR_SPEAKER_DEVICE=plughw:CARD=Loopback,DEV=0,SUBDEV=1'
  expect_exact_line seal 'PASS: seal-retry: the restart on the loopback wrote its recovery line (it counts 0 owed)'
  expect_exact_line seal 'NOTE: seal-retry: the hold refuses the end of the join of test agent probe-session-1, and of no other agent'
  expect_line seal 'PASS: seal-retry: control: recorder session echo-1, an ordinary end with nothing held, reads wait 0 (end_session), stop 0, owed retry 0 (and 0 cut off while running), retry 0, failed retry 0, completed 1'
  for run in 1 2 3; do
    expect_line seal "PASS: seal-retry: run $run of 3: recorder session echo-$((run + 1)) is proven interrupted: wait 1 (end_session), stop 1, owed retry 1 (and 0 cut off while running), retry 1, failed retry 0, completed 1, in that order"
  done
  expect_line seal 'PASS: seal-retry: control: a stop after every refinement completed owed none'
  expect_no_line seal 'FAIL: '
  expect_no_line seal 'UNKNOWN: '
  # The unit's own calls: the restart onto the loopback, a stop and a start for each run and for the
  # control of the restarts, and the exit's restore, a stop and a start on the original .env.
  calls=$(seal_unit_calls seal)
  [[ $calls == 'restart stop start stop start stop start stop start stop start' ]] \
    || check_failed "seal: the fake systemctl's restarts, stops and starts were: ${calls:-none}; want the restart onto the loopback, 4 stops and starts of the step's, and the restore's stop and start"
  grep -Fqx GHOST_WISPR_MIC_DEVICE=Loopback "$root/seal/state/started-env.2" 2>/dev/null \
    || check_failed 'seal: the restart onto the loopback did not start the unit with its microphone on the loopback'
  expect_restored seal
  # Each stop of a run found the hold in, and each start found it gone: the step drops it with the
  # unit stopped.
  calls=$(awk '$1 == "stop" { print $3 }' "$root/seal/state/seal-unit-calls.log" 2>/dev/null | paste -sd ' ' -)
  [[ $calls == '1 1 1 0 0' ]] \
    || check_failed "seal: the stops found ${calls:-no} holds in turn, want 1 in each of the 3 runs' stops and 0 in the control's and the restore's"
  calls=$(awk '$1 != "stop" && $3 != 0' "$root/seal/state/seal-unit-calls.log" 2>/dev/null)
  [[ -z $calls && -s $root/seal/state/seal-unit-calls.log ]] \
    || check_failed "seal: a start or a restart found the hold in, or none was logged: ${calls:-no seal-unit-calls.log}"
  # The speech went into the loopback, twice for each of the four meetings, and nowhere else.
  played=$(grep -c ' .*/speech\.wav$' "$root/seal/state/aplay.log" 2>/dev/null)
  [[ $played == 8 ]] || check_failed "seal: aplay played the speech ${played:-no} times, want 8, twice in each of the 4 meetings"
  [[ $(grep -cv '^plughw:CARD=Loopback,DEV=1 ' "$root/seal/state/aplay.log" 2>/dev/null) == 0 ]] \
    || check_failed "seal: aplay played into a device other than the loopback's input: $(tr '\n' ' ' <"$root/seal/state/aplay.log")"
  # The hold refused the join end of the test agent alone, once in each run's meeting, and never the
  # bystander's: each bystander's join ended with its meeting.
  refused=$(awk '{ print $2 }' "$root/seal/state/seal-refused.log" 2>/dev/null | sort | uniq -c | awk '{ print $2, $1 }' | paste -sd ' ' -)
  [[ $refused == 'probe-session-1 3' ]] \
    || check_failed "seal: the hold refused the join ends of ${refused:-no agent} (agent and count, seal-refused.log), want probe-session-1's alone, once in each of the 3 runs"
  bystanders=$(python3 -c 'import sqlite3, sys
print(*sqlite3.connect(sys.argv[1]).execute("SELECT count(*), count(*) - count(left_at) FROM joined_agents WHERE agent = ?", ("bystander-agent",)).fetchone())' \
    "$root/seal/ghost-wispr.db" 2>/dev/null)
  [[ $bystanders == '4 0' ]] \
    || check_failed "seal: the roster holds ${bystanders:-unreadable} (joins, of them open) of the bystander agent, want 4, none open: the hold must end no join but the test agent's"
  # The four meetings and their Drive folders are gone, and the meeting recorded before the step is
  # untouched.
  [[ $(sort "$root/seal/state/deleted.log" 2>/dev/null | paste -sd ' ' -) == 'echo-1 echo-2 echo-3 echo-4' ]] \
    || check_failed "seal: the step deleted $(tr '\n' ' ' <"$root/seal/state/deleted.log" 2>/dev/null), want echo-1 to echo-4"
  [[ $(sort "$root/seal/state/drive-deleted.log" 2>/dev/null | paste -sd ' ' -) == 'folder-echo-1 folder-echo-2 folder-echo-3 folder-echo-4' ]] \
    || check_failed "seal: the step deleted the Drive folders $(tr '\n' ' ' <"$root/seal/state/drive-deleted.log" 2>/dev/null), want folder-echo-1 to folder-echo-4"
  grep -q '^earlier-1 ' "$root/seal/state/session-reads.log" 2>/dev/null \
    && check_failed 'seal: the step read the meeting someone recorded before it'
  # A release with no roster, and a unit with an active session: each UNKNOWN before any change.
  expect_rc seal-no-roster 2
  expect_line seal-no-roster 'has no joined_agents table: this release has no roster of joined agents, so no test agent'"'"'s join can hold a meeting'"'"'s refinement'
  expect_rc seal-session-active 2
  expect_exact_line seal-session-active 'UNKNOWN: seal-retry: a session is active: session-0; the step changed nothing'
  for name in seal-no-roster seal-session-active; do
    expect_untouched "$name"
    expect_no_line "$name" 'PASS: loopback:'
  done
  # An end that does not wait: no wait line, and no line says the stop ended one.
  expect_line seal-no-hold 'NOTE: seal-retry: run 1 of 1: recorder session echo-2: no wait line within 60 s of the pause; the step stops ghost-wispr.service all the same'
  seal_run_unknown seal-no-hold 'wait 0 (end_session), stop 0, owed retry 0 (and 0 cut off while running), retry 0, failed retry 0, completed 1' "$no_stop_line"
  # A stop that cuts off a refinement that runs: retried, and counted as cut off while running.
  seal_run_unknown seal-running-cut 'wait 0 (end_session), stop 0, owed retry 0 (and 1 cut off while running), retry 1, failed retry 0, completed 1' "$no_stop_line"
  # A stop before the end's hook: owed and retried, but no line says the stop ended a wait.
  seal_run_unknown seal-stop-before-hook 'wait 0 (end_session), stop 0, owed retry 1 (and 0 cut off while running), retry 1, failed retry 0, completed 1' "$no_stop_line"
  # Every line there once, but the retry before what the start owes.
  seal_run_unknown seal-out-of-order 'wait 1 (end_session), stop 1, owed retry 1 (and 0 cut off while running), retry 1, failed retry 0, completed 1' \
    'the lines are not one wait, one stop, one owed retry, one retry and one completion, in that order'
  # A start that owes nothing for the wait the stop cut off: the refinement is lost.
  expect_rc seal-lost 1
  expect_exact_line seal-lost "FAIL: seal-retry: run 1 of 1: the stop cut off the wait of recorder session echo-2's refinement (stop 1), and the start after it owes it no retry (its recovery line counts 0 owed): the refinement is lost"
  # One stop, two retries.
  expect_rc seal-retry-twice 1
  expect_exact_line seal-retry-twice "FAIL: seal-retry: run 1 of 1: recorder session echo-2's refinement was retried 2 times after one stop, and the start owes it one: wait 1 (end_session), stop 1, owed retry 1 (and 0 cut off while running), retry 2, failed retry 0, completed 1"
  # A retry that fails, whose refinement then reads failed.
  expect_rc seal-retry-fails 1
  expect_exact_line seal-retry-fails "FAIL: seal-retry: run 1 of 1: the retry of recorder session echo-2's refinement failed (\"retry refinement failed\"), and its refinement_status reads failed"
  # The control of the restarts: a start that owes the completed control fails it, after a run it
  # proved.
  expect_rc seal-owes-completed 1
  expect_line seal-owes-completed 'PASS: seal-retry: run 1 of 1: recorder session echo-2 is proven interrupted'
  expect_exact_line seal-owes-completed 'FAIL: seal-retry: control: the start after a stop that came once every refinement had completed counts 1 refinements owed in its recovery line; a stop after completed owes none'
  # The control of the runs: an ordinary end that logs two completions fails it.
  expect_rc seal-twice-refined 1
  expect_exact_line seal-twice-refined 'FAIL: seal-retry: control: recorder session echo-1, an ordinary end with nothing held, reads wait 0 (end_session), stop 0, owed retry 0 (and 0 cut off while running), retry 0, failed retry 0, completed 2: an ordinary end must read as no retry'
  # A release that logs no recovery line: no run can be judged, and the step knows it at the restart
  # onto the loopback, before it records a meeting.
  expect_rc seal-no-recovery-line 2
  expect_exact_line seal-no-recovery-line 'UNKNOWN: seal-retry: the restart on the loopback: the start after the stop wrote no recovery line ("the start recovered the refinements the last stop cut off") within 60 s: this release does not log what its start owes, so the step can judge no run'
  [[ ! -s $root/seal-no-recovery-line/state/aplays ]] \
    || check_failed 'seal-no-recovery-line: the step played speech, so it recorded a meeting, before it knew the release logs no recovery line'
  # An earlier meeting that still refines: the step waits for it, and no restart or stop of the
  # step's cuts it off.
  expect_rc seal-other-refining 0
  expect_exact_line seal-other-refining "$proven_one"
  expect_exact_line seal-other-refining 'NOTE: seal-retry: recorder sessions earlier-1 (running) have a refinement pending or running, which a stop of ghost-wispr.service would cut off; the step waits for them, for at most 900 s'
  expect_line seal-other-refining 'PASS: seal-retry: the refinements of the unit'"'"'s other meetings (earlier-1 (running)) ended after '
  calls=$(grep -c ' earlier refining$' "$root/seal-other-refining/state/seal-unit-calls.log" 2>/dev/null)
  [[ $calls == 0 ]] || check_failed "seal-other-refining: ${calls:-an unread count of} restarts, stops or starts came while earlier-1 still refined"
  # A meeting someone records while the step waits on the unit's other meetings: the step knows it
  # from that listing on, so its exit leaves it, on the unit and on Drive.
  expect_rc seal-other-recorded 0
  expect_line seal-other-recorded 'PASS: seal-retry: the refinements of the unit'"'"'s other meetings (person-1 (running)) ended after '
  grep -qx person-1 "$root/seal-other-recorded/state/deleted.log" 2>/dev/null \
    && check_failed 'seal-other-recorded: the step deleted person-1, the meeting someone recorded while it waited'
  jq -e 'any(.[]; .id == "person-1")' "$root/seal-other-recorded/state/sessions.json" >/dev/null 2>&1 \
    || check_failed 'seal-other-recorded: the unit no longer holds person-1, the meeting someone recorded while the step waited'
  grep -qx folder-person-1 "$root/seal-other-recorded/state/drive-deleted.log" 2>/dev/null \
    && check_failed 'seal-other-recorded: the step deleted the Drive folder of person-1, the meeting someone recorded while it waited'
  # A meeting still being recorded, or one whose refinement never ends: UNKNOWN, and the step changes
  # nothing.
  expect_rc seal-other-active 2
  expect_exact_line seal-other-active 'UNKNOWN: seal-retry: recorder sessions person-1 are being recorded: someone uses the unit, so the step starts nothing'
  expect_rc seal-others-stuck 2
  expect_exact_line seal-others-stuck "UNKNOWN: seal-retry: recorder sessions earlier-1 (running) still have a refinement pending or running 900 s on, which the step's restarts would cut off; the step changed nothing"
  for name in seal-other-active seal-others-stuck; do
    expect_untouched "$name"
    calls=$(seal_unit_calls "$name")
    [[ -z $calls ]] || check_failed "$name: the fake systemctl's restarts, stops and starts were: $calls; want none"
  done
  # A meeting the unit discarded as short and a test session, whose refinements stay pending, and
  # database rows that owe no retry the unit's start takes, one whose refinement completed and a
  # test session's: the step waits for none of them, and its exit leaves the two meetings.
  expect_rc seal-stale-pending 0
  expect_exact_line seal-stale-pending 'PASS: seal-retry: no meeting the unit lists has a refinement pending or running'
  [[ -s $root/seal-stale-pending/state/stale-listed.log ]] \
    || check_failed 'seal-stale-pending: no listing gave short-1 or test-1 with its refinement pending, so the case shows nothing'
  [[ $(sort "$root/seal-stale-pending/state/deleted.log" 2>/dev/null | paste -sd ' ' -) == 'echo-1 echo-2' ]] \
    || check_failed "seal-stale-pending: the step deleted $(tr '\n' ' ' 2>/dev/null <"$root/seal-stale-pending/state/deleted.log"), want echo-1 and echo-2 alone"
  # An automatic retry the unit's database holds under way, which the API reads as failed: the step
  # waits until it ended, and no start of the step's cuts it off.
  expect_rc seal-retry-claimed 0
  expect_line seal-retry-claimed 'PASS: seal-retry: the refinements of the unit'"'"'s other meetings (earlier-1 (retry under way)) ended after '
  [[ ! -e $root/seal-retry-claimed/state/retry-cut.log ]] \
    || check_failed "seal-retry-claimed: a start of the step came while the unit's automatic retry of $(tr '\n' ' ' <"$root/seal-retry-claimed/state/retry-cut.log")was under way, which the stop before it cut off"
  # The controls of the runs and of the restarts: a start that owes a run's meeting a retry again
  # once it completed; a start after every completion that retries a run's meeting with no owed line,
  # or leaves its refinement failed; and an ordinary end whose refinement fails.
  expect_rc seal-run-reowed 1
  expect_line seal-run-reowed 'PASS: seal-retry: run 2 of 2: recorder session echo-3 is proven interrupted'
  expect_exact_line seal-run-reowed 'FAIL: seal-retry: control: the starts of the step owed recorder session echo-2 2 retries, or retried it 2 times: wait 1 (end_session), stop 1, owed retry 2 (and 0 cut off while running), retry 2, failed retry 0, completed 2; one stop owes one'
  expect_rc seal-control-uncounted 1
  expect_exact_line seal-control-uncounted 'FAIL: seal-retry: control: the start after a stop that came once every refinement had completed owes recorder session echo-2 a retry or retried it: owed retry, cut off while running and retry read 1 0 2, and read 1 0 1 before that stop; a stop after completed owes none'
  expect_rc seal-control-status 1
  expect_exact_line seal-control-status 'FAIL: seal-retry: control: after a stop that came once every refinement had completed, recorder session echo-2 reads refinement_status failed, not completed'
  expect_rc seal-ordinary-failed 1
  expect_exact_line seal-ordinary-failed 'FAIL: seal-retry: control: an ordinary end: the refinement of recorder session echo-1 reads failed'
  # Before a stop of the step's, the unit is in use, or something else restarted it: UNKNOWN, the
  # step stops nothing, and its exit drops the hold it put in.
  expect_rc seal-busy-at-stop 2
  expect_exact_line seal-busy-at-stop 'UNKNOWN: seal-retry: run 1 of 1: ghost-wispr.service is not paused with no active session before the stop (paused true, session session-0): someone uses it, so the step stops nothing'
  expect_rc seal-restarted 2
  expect_line seal-restarted 'UNKNOWN: seal-retry: run 1 of 1: ghost-wispr.service runs as process '
  expect_line seal-restarted ", the one the step's last start began: something else restarted it, so the step stops nothing"
  for name in seal-busy-at-stop seal-restarted; do
    expect_line "$name" 'PASS: seal-retry: cleanup: dropped the hold (accept_voice_seal_retry_hold); '
    calls=$(seal_unit_calls "$name")
    [[ $calls == 'restart stop start' ]] \
      || check_failed "$name: the fake systemctl's restarts, stops and starts were: ${calls:-none}; want the restart onto the loopback and the restore's stop and start alone"
  done
  # A start that retries the completed ordinary end once: the control of the restarts fails it.
  expect_rc seal-control-retried 1
  expect_exact_line seal-control-retried "FAIL: seal-retry: control: a start of the step owed recorder session echo-1, the ordinary end, a retry or retried it, after its refinement completed: wait 0 (end_session), stop 0, owed retry 1 (and 0 cut off while running), retry 1, failed retry 0, completed 2; an ordinary end is owed none"
  # A start that owes a retry and runs none.
  expect_rc seal-no-retry 1
  expect_exact_line seal-no-retry "FAIL: seal-retry: run 1 of 1: the start owes recorder session echo-2's refinement a retry, and ran none within 60 s"
  # A release that logs no completion line: the step cannot place the completion.
  expect_rc seal-no-completion-line 2
  expect_exact_line seal-no-completion-line 'UNKNOWN: seal-retry: control: an ordinary end: recorder session echo-1 reads refinement_status completed, and the journal holds no completion line ("batch refinement completed") for it within 60 s, so the step cannot place the completion among the lines it correlates'
  # The exit's restore cannot put the .env back: a FAIL, though the run itself was proven.
  expect_rc seal-env-restore-fails 1
  expect_exact_line seal-env-restore-fails "$proven_one"
  expect_line seal-env-restore-fails 'FAIL: restore: could not put the saved copy back as '
  expect_line seal-env-restore-fails 'NOTE: the saved copy of '
  grep -Fqx GHOST_WISPR_MIC_DEVICE=Loopback "$root/seal-env-restore-fails/deploy/.env" 2>/dev/null \
    || check_failed 'seal-env-restore-fails: the .env is not the loopback one the restore could not replace, so the case shows nothing'
  # The cleanup cannot delete one of the step's meetings: a FAIL that names it, though the run itself
  # was proven.
  expect_rc seal-delete-refused 1
  expect_exact_line seal-delete-refused "$proven_one"
  expect_exact_line seal-delete-refused 'FAIL: seal-retry: cleanup: the unit still lists the meetings echo-1 the step recorded; delete each by hand: curl --request DELETE http://127.0.0.1:8080/api/sessions/ID'
  [[ $(sort "$root/seal-delete-refused/state/deleted.log" 2>/dev/null | paste -sd ' ' -) == echo-2 ]] \
    || check_failed "seal-delete-refused: the step deleted $(tr '\n' ' ' 2>/dev/null <"$root/seal-delete-refused/state/deleted.log"), want echo-2 alone"
  # A run killed while it stopped the unit, with its hold in and the .env on the loopback: the next
  # run refuses that .env; once it is put back by hand, the run after drops the hold at once, says
  # so, ends the open join of the killed run's test agent, restarts the unit onto the loopback, which
  # recovers the meeting the hold kept waiting, and passes.
  expect_rc seal-killed 0
  [[ $(cat "$root/seal-killed/state/seal-stop-held" 2>/dev/null) == 1 ]] \
    || check_failed "seal-killed: the database held $(cat "$root/seal-killed/state/seal-stop-held" 2>/dev/null || printf 'an unread count of') holds when the first run was killed, want 1"
  expect_line seal-killed 'TEST: seal-killed: killed the first run (status 137) while its stop held, with 1 holds in the database'
  # The refusal names each loopback line of the .env, the microphone's and the speaker's.
  expect_line seal-killed 'already routes sound to the loopback (GHOST_WISPR_MIC_DEVICE=Loopback'
  expect_line seal-killed 'GHOST_WISPR_SPEAKER_DEVICE=plughw:CARD=Loopback,DEV=0,SUBDEV=1): an earlier run was not restored'
  expect_exact_line seal-killed 'TEST: seal-killed: the run after the kill ended with status 1'
  expect_line seal-killed 'PASS: seal-retry: dropped the hold accept_voice_seal_retry_hold, which an earlier run of this step left when it was killed before its exit dropped it; '
  expect_exact_line seal-killed 'NOTE: seal-retry: ended 1 open joins of test agent probe-session-1 of the earlier run, so that none binds to a later meeting'
  expect_exact_line seal-killed 'PASS: seal-retry: the restart on the loopback wrote its recovery line (it counts 1 owed)'
  expect_exact_line seal-killed "$proven_one"
  # The killed run's meetings, the ordinary end and its run, each still the one it recorded, are
  # deleted with this run's, and the run marker that named them is gone.
  for run in 1 2; do
    expect_line seal-killed "NOTE: seal-retry: recorder session echo-$run is the one the earlier run recorded (started "
  done
  [[ $(sort "$root/seal-killed/state/deleted.log" 2>/dev/null | paste -sd ' ' -) == 'echo-1 echo-2 echo-3 echo-4' ]] \
    || check_failed "seal-killed: the step deleted $(tr '\n' ' ' 2>/dev/null <"$root/seal-killed/state/deleted.log"), want the killed run's echo-1 and echo-2 and its own echo-3 and echo-4"
  [[ $(sort "$root/seal-killed/state/drive-deleted.log" 2>/dev/null | paste -sd ' ' -) == 'folder-echo-1 folder-echo-2 folder-echo-3 folder-echo-4' ]] \
    || check_failed "seal-killed: the step deleted the Drive folders $(tr '\n' ' ' 2>/dev/null <"$root/seal-killed/state/drive-deleted.log"), want folder-echo-1 to folder-echo-4"
  # A run killed once its first meeting ended, whose test agent's open join binds to person-1, a
  # meeting someone recorded after the kill: the run after the refused one ends that join, deletes
  # the killed run's meeting with its own, leaves person-1 on the unit and on Drive, and passes.
  expect_rc seal-killed-late 0
  expect_exact_line seal-killed-late 'TEST: seal-killed-late: killed the first run (status 137) once its first meeting ended'
  expect_exact_line seal-killed-late 'TEST: seal-killed-late: the run after the kill ended with status 1'
  expect_exact_line seal-killed-late "$proven_one"
  expect_exact_line seal-killed-late 'NOTE: seal-retry: ended 1 open joins of test agent probe-session-1 of the earlier run, so that none binds to a later meeting'
  expect_line seal-killed-late 'NOTE: seal-retry: recorder session echo-1 is the one the earlier run recorded (started '
  joins=$(python3 -c 'import sqlite3, sys
print(*sqlite3.connect(sys.argv[1]).execute("SELECT count(*), count(left_at) FROM joined_agents WHERE agent = ? AND session_id = ?", ("probe-session-1", "person-1")).fetchone())' \
    "$root/seal-killed-late/ghost-wispr.db" 2>/dev/null)
  [[ $joins == '1 1' ]] \
    || check_failed "seal-killed-late: the roster holds ${joins:-unreadable} (joins, of them ended) of the killed run's test agent in person-1, want 1, ended"
  [[ $(sort "$root/seal-killed-late/state/deleted.log" 2>/dev/null | paste -sd ' ' -) == 'echo-1 echo-2 echo-3' ]] \
    || check_failed "seal-killed-late: the step deleted $(tr '\n' ' ' 2>/dev/null <"$root/seal-killed-late/state/deleted.log"), want the killed run's echo-1 and its own echo-2 and echo-3"
  [[ $(sort "$root/seal-killed-late/state/drive-deleted.log" 2>/dev/null | paste -sd ' ' -) == 'folder-echo-1 folder-echo-2 folder-echo-3' ]] \
    || check_failed "seal-killed-late: the step deleted the Drive folders $(tr '\n' ' ' 2>/dev/null <"$root/seal-killed-late/state/drive-deleted.log"), want folder-echo-1 to folder-echo-3"
  jq -e 'any(.[]; .id == "person-1")' "$root/seal-killed-late/state/sessions.json" >/dev/null 2>&1 \
    || check_failed 'seal-killed-late: the unit no longer holds person-1, the meeting someone recorded after the kill'
  for name in seal-killed seal-killed-late; do
    [[ ! -e $root/$name/accept-voice-seal-retry.run ]] \
      || check_failed "$name: the run marker is still there at the end: $(tr '\n' '|' <"$root/$name/accept-voice-seal-retry.run")"
  done
  # A write to an output with no reader: the driver exits through its cleanup, which drops the hold
  # and puts the unit back (the checks below), and ends with SIGPIPE's status.
  expect_rc seal-sigpipe 141
  expect_exact_line seal-sigpipe 'TEST: seal-sigpipe: the output closed once the hold was in; the driver ended with status 141'
  calls=$(seal_unit_calls seal-sigpipe)
  [[ $calls == 'restart stop start' ]] \
    || check_failed "seal-sigpipe: the fake systemctl's restarts, stops and starts were: ${calls:-none}; want the restart onto the loopback and the restore's stop and start"
  # SIGTERM once the step's stop has stopped the unit, with the hold in: the exit drops the hold,
  # starts the unit again so that the cleanup deletes the step's meetings through it, and then the
  # restore puts the .env back and restarts it (the checks below).
  # A meeting's Drive folder comes 30 s after its refinement completed, and a stop before then cuts
  # the sync off until a sweep 300 s after the next start, past the cleanup's 120 s wait: the step
  # waits for each meeting's folder before its next stop, so the cleanup finds and deletes both.
  expect_rc seal-sync-cut 0
  expect_exact_line seal-sync-cut 'PASS: seal-retry: control: an ordinary end: recorder session echo-1 names its Drive folder, before the next stop'
  expect_exact_line seal-sync-cut 'PASS: seal-retry: run 1 of 1: recorder session echo-2 names its Drive folder, before the next stop'
  [[ $(sort "$root/seal-sync-cut/state/drive-deleted.log" 2>/dev/null | paste -sd ' ' -) == 'folder-echo-1 folder-echo-2' ]] \
    || check_failed "seal-sync-cut: the step deleted the Drive folders $(tr '\n' ' ' 2>/dev/null <"$root/seal-sync-cut/state/drive-deleted.log"), want folder-echo-1 and folder-echo-2"
  [[ -s $root/seal-sync-cut/state/seal-folder-absent.log ]] \
    || check_failed 'seal-sync-cut: no read of a meeting found its folder not yet recorded, so the case shows nothing'
  [[ ! -s $root/seal-sync-cut/state/seal-sync-cut.log ]] \
    || check_failed "seal-sync-cut: a stop of the step cut off the sync of $(tr '\n' ' ' <"$root/seal-sync-cut/state/seal-sync-cut.log"), whose folder the step had not waited for"
  expect_rc seal-term-stopped 143
  [[ -s $root/seal-term-stopped/state/seal-term-sent ]] \
    || check_failed 'seal-term-stopped: the fake sent the driver no SIGTERM at its stop, so the case shows nothing'
  expect_exact_line seal-term-stopped 'NOTE: interrupted by TERM; restoring the unit'
  expect_line seal-term-stopped 'PASS: seal-retry: cleanup: dropped the hold (accept_voice_seal_retry_hold); '
  expect_exact_line seal-term-stopped "PASS: seal-retry: cleanup: started ghost-wispr.service again, which the step's stop had left stopped"
  calls=$(seal_unit_calls seal-term-stopped)
  [[ $calls == 'restart stop start stop start' ]] \
    || check_failed "seal-term-stopped: the fake systemctl's restarts, stops and starts were: ${calls:-none}; want the restart onto the loopback, the step's stop, the cleanup's start and the restore's stop and start"
  [[ $(sort "$root/seal-term-stopped/state/deleted.log" 2>/dev/null | paste -sd ' ' -) == 'echo-1 echo-2' ]] \
    || check_failed "seal-term-stopped: the step deleted $(tr '\n' ' ' 2>/dev/null <"$root/seal-term-stopped/state/deleted.log"), want echo-1 and echo-2"
  # seal_triggers' control: a database with the hold in it reads 1, so a 0 below is a count.
  control_db="$root/seal-control.db"
  python3 - "$control_db" "$repo_root/deploy/pi/seal-hold.sql" <<'PY' || check_failed 'seal-retry: cannot put the hold in a control database'
import sqlite3, sys
connection = sqlite3.connect(sys.argv[1], isolation_level=None)
connection.execute("CREATE TABLE joined_agents (id INTEGER PRIMARY KEY, agent TEXT NOT NULL, left_at TEXT)")
with open(sys.argv[2]) as f:
    connection.executescript(f.read().replace("@AGENT@", "probe-session-1"))
PY
  counts=$(seal_triggers "$control_db")
  [[ $counts == 1 ]] || check_failed "seal-retry: a database with the hold in it reads $counts triggers named as the hold, want 1"
  # No case asks for a person, prints a word of the meeting, or leaves the .env (but where the
  # restore could not write it), the hold or the saved capture state other than the step found them,
  # the killed run's hold included. Only the cases that end in an UNKNOWN or a pass are checked for
  # a FAIL line.
  for name in seal "${seal_scenarios[@]/#/seal-}" seal-session-active seal-run-reowed seal-killed seal-killed-late seal-sigpipe; do
    expect_no_line "$name" 'PERSON: '
    expect_no_words "$name"
    if [[ $name != seal-env-restore-fails ]]; then
      cmp -s -- "$root/$name/env.original" "$root/$name/deploy/.env" || check_failed "$name: the .env is not the one the step found"
    fi
    counts=$(seal_triggers "$root/$name/ghost-wispr.db")
    [[ $counts == 0 ]] || check_failed "$name: the database holds $counts triggers named accept_voice_seal_retry_hold at the end, want 0"
    [[ $(saved_row "$root/$name") == 1 ]] || check_failed "$name: the saved capture state is $(saved_row "$root/$name"), want 1"
    [[ $(cat "$root/$name/rc" 2>/dev/null) == 1 ]] || expect_no_line "$name" 'FAIL: '
  done
  # The step waits for each refinement as long as agent-join does, 15 minutes, and says so.
  grep -qx 'readonly refine_seconds=900' "$driver" || check_failed 'seal-retry: the driver holds no line readonly refine_seconds=900'
  awk '/^  seal-retry  /, /^$/' "$driver" | grep -q '15 minutes' \
    || check_failed "seal-retry: the driver's usage of seal-retry does not say it reads a refinement for 15 minutes"
  awk '/^seal_wait_completed\(\) \{$/, /^\}$/' "$driver" | grep -Fq 'refine_seconds * 1000' \
    || check_failed 'seal-retry: seal_wait_completed does not wait refine_seconds'
  # The wait for the unit's other meetings before the first restart is the same 15 minutes.
  awk '/^seal_others_settled\(\) \{$/, /^\}$/' "$driver" | grep -Fq 'refine_seconds * 1000' \
    || check_failed 'seal-retry: seal_others_settled does not wait refine_seconds'
}

# ---- the run ----

# The sections, in the order they start: the follow-up cases first, the longest of the run, so that
# they share the CPUs with the shorter cases instead of ending the run alone. GW_TEST_ONLY=SECTION
# runs one section, its cases and their checks. GW_TEST_PART=N runs voice_parts[N-1], its sections in
# that order, as CI's "Deploy script tests (voice N)" job does: the parts hold every section once
# between them, and ci_deploy_tests_test.sh checks, case by case, that the parts ci.yml runs hold
# every case once. With neither, every section runs. GW_TEST_LIST=1 prints the chosen sections'
# cases, one a line, and runs none.
#
# Part 2 holds the follow-up section, whose cases wait more than they compute, and runs
# voice_part_jobs[1] of them at once, more than the CPUs: each follow-up case waits through four
# rounds of about 30 s and takes about 0.4 of a CPU. Under a 4-CPU quota with nothing else of the
# test's running (2026-12-16), main's own run of these cases, 4 at a time, took 590 s and 588 s, and
# this part at 9 took 274 s and 271 s, all green; the latest a follow-up began after the voice's last
# word, against the 11 s rounds' 13 s bound, was 11127 ms at 4 and 11157 ms at 9.
# Part 3 holds the write-acts section, at 0.25 but for audit-keep-slow (pi_pace), and the delivery
# section, #274's exchange and late-answer record cases and the wake-text cases, at the Pi's pace
# (pi_pace), as the write-acts cases read the same voice record. It runs voice_part_jobs[2]
# at once: once writes ran at once, the part took 146 s at 5, green, on a 24-CPU machine under a load
# of about 42 (2026-12-21).
# Part 5 holds the agent-join section alone, at the Pi's pace (pi_pace), and runs voice_part_jobs[4]
# of its cases at once, more than the CPUs: each waits through the step's 90 s windows and computes
# almost nothing. In part 3, 5 at a time beside write-acts and delivery, it made that part's job take
# 18 minutes on CI, against about 3 without it (2027-01-02).
# Part 6 holds the seal-retry section alone, at the Pi's pace but for two cases (pi_pace), and runs
# voice_part_jobs[5] of its cases at once, all 35 of them: each waits on the fake's refinements and
# restarts, six wait 60 s for a line that never comes, one waits the step's 900 s at the test's time
# scale for a refinement that never ends, and each computes little beside its driver's reads of the
# journal.
# GW_TEST_JOBS overrides any of them.
readonly sections=(follow-up early-ack steps cancel write-acts delivery ask-agent send-state agent-join seal-retry)
readonly voice_parts=('cancel' 'follow-up' 'write-acts delivery' 'steps ask-agent early-ack send-state' 'agent-join' 'seal-retry')
readonly voice_part_jobs=('' 9 5 '' 10 35)
if [[ -n ${GW_TEST_ONLY:-} ]]; then
  [[ " ${sections[*]} " == *" $GW_TEST_ONLY "* ]] \
    || { printf 'voice acceptance test: GW_TEST_ONLY=%s names none of the sections: %s\n' "$GW_TEST_ONLY" "${sections[*]}"; exit 1; }
  chosen=("$GW_TEST_ONLY")
elif [[ -n ${GW_TEST_PART:-} ]]; then
  [[ $GW_TEST_PART =~ ^[1-9][0-9]*$ ]] && ((GW_TEST_PART <= ${#voice_parts[@]})) \
    || { printf 'voice acceptance test: GW_TEST_PART=%s is not a part from 1 to %d\n' "$GW_TEST_PART" "${#voice_parts[@]}"; exit 1; }
  read -ra chosen <<<"${voice_parts[GW_TEST_PART - 1]}"
  [[ -n ${GW_TEST_JOBS:-} || -z ${voice_part_jobs[GW_TEST_PART - 1]} ]] || max_jobs=${voice_part_jobs[GW_TEST_PART - 1]}
else
  chosen=("${sections[@]}")
fi
readonly chosen
# chose SECTION: SECTION runs in this run.
chose() { [[ " ${chosen[*]} " == *" $1 "* ]]; }

parallel_started=$(date +%s%3N)
for section in "${chosen[@]}"; do
  "run_${section//-/_}_cases"
done
if [[ -n $list_cases ]]; then
  ! chose steps || run_steps_serial_cases
  exit 0
fi
wait
record_time phase:parallel "$parallel_started" -
serial_started=$(date +%s%3N)
! chose cancel || expect_idle_service cancel
! chose steps || run_steps_serial_cases
record_time phase:serial "$serial_started" -
checks_started=$(date +%s%3N)

# A part, or a section, that ran no case checked nothing.
((launched > 0)) || check_failed "${GW_TEST_PART:+part $GW_TEST_PART: }the sections ${chosen[*]} ran no case"
for setup in "$root"/*/setup-error; do
  [[ -e $setup ]] && check_failed "${setup%/setup-error}: $(<"$setup")"
done
for error in "$root"/*/state/fake-error; do
  [[ -e $error ]] && check_failed "${error%/state/fake-error}: the fake Pi: $(<"$error")"
done
for error in "$root"/*/state/service.err; do
  [[ -s $error ]] && check_failed "${error%/state/service.err}: the fake service wrote to stderr: $(head -c 1500 "$error" | tr '\n' '|')"
done
for killed in "$root"/*/state/stop-killed; do
  [[ -e $killed ]] && printf 'NOTE: %s: the fake systemctl sent SIGKILL after its stop timeout: %s\n' \
    "${killed%/state/stop-killed}" "$(tr '\n' ' ' <"$killed")"
done
for section in "${chosen[@]}"; do
  "check_${section//-/_}_cases"
done
# A run whose floor cases (floor_decided) all overran tested none of the anchors' bound.
((floor_seen == 0 || floor_cases > 0)) \
  || check_failed "no case was timed by the anchors' bound: in every floor case the fake arecord reported an overrun, so the run tested none of it"

# The time scale is the Pi's own pace, 1, when GHOST_WISPR_TIME_SCALE is unset, as it is on a Pi; set,
# it is that scale. Each reading runs both ways, so that the unset one is shown able to fail: the
# driver's clock (mono_py's), its sleep (of 1 s and of 0.5 s) and its wall clock (wall_s), from the
# lines between its time-scale markers, and the fake Pi's clock (now_ms). The sleep is judged by the
# commands it runs, each through the builtin command, and its time only by the least it can be: that
# time holds bash's own start too, which a loaded machine can stretch past any bound.
time_scale_lines=$(sed -n '/^# time-scale:start$/,/^# time-scale:end$/p' "$driver")
driver_clock=$(awk '/^read -r -d .. mono_py <<.EOF.$/ { on = 1; next } on && /^EOF$/ { exit } on' "$driver")
# time_scale_readings SCALE: "driver-clock BEFORE READ AFTER" (µs), "driver-sleep LENGTH COMMANDS" (µs),
# "driver-wall BEFORE READ AFTER" (s, between two reads of the wall clock) and "fake-clock BEFORE READ
# AFTER" (ms), the readings with GHOST_WISPR_TIME_SCALE=SCALE, or unset for -, each clock's between two
# reads of CLOCK_MONOTONIC but for the wall clock's. wall_s reads the driver's clock through now_ms,
# which here reads mono_py's once.
time_scale_readings() {
  python3 - "$1" "$driver_clock" "$time_scale_lines" "$root/bin" <<'PY'
import os, subprocess, sys, time
scale, clock_code, lines, bin_dir = sys.argv[1:]
env = {k: v for k, v in os.environ.items() if k != "GHOST_WISPR_TIME_SCALE"}
if scale != "-":
    env["GHOST_WISPR_TIME_SCALE"] = scale
def bracket(command, **kw):
    before = time.monotonic_ns() // 1000
    out = subprocess.run(command, env=env, capture_output=True, text=True, **kw).stdout.split() or ["none"]
    return before, out[0], time.monotonic_ns() // 1000
before, read, after = bracket([sys.executable, "-c", clock_code, "clock"], input="\n")
print("driver-clock", before, read, after)
before = time.monotonic_ns() // 1000
ran = subprocess.run(["bash", "-c", "refuse() { printf 'REFUSED: %s\\n' \"$*\"; exit 1; }\n" + lines +
                      '\ncommand() { printf "%s\\n" "$*"; builtin command "$@"; }\nsleep 1\nsleep 0.5'], env=env, capture_output=True, text=True).stdout.split()
print("driver-sleep", time.monotonic_ns() // 1000 - before, *ran)
env["DRIVER_CLOCK"] = clock_code
before = int(time.time())
read = bracket(["bash", "-c", "refuse() { printf 'REFUSED: %s\\n' \"$*\"; exit 1; }\n" + lines +
                '\nnow_ms() { local now; now=$(python3 -c "$DRIVER_CLOCK" clock <<<""); printf "%s\\n" $((now / 1000)); }'
                '\nwall_s\nprintf "%s\\n" "$wall_now"'])[1]
print("driver-wall", before, read, int(time.time()) + 1)
before, read, after = bracket([sys.executable, "-c", "import fakepi_lib; print(fakepi_lib.now_ms())"], cwd=bin_dir)
print("fake-clock", before // 1000, read, after // 1000)
PY
}
[[ -n $time_scale_lines && -n $driver_clock ]] || check_failed "the driver's time-scale lines or mono_py could not be read from $driver"
for scale in - 0.25; do
  readings=0
  while read -r what before read after; do
    readings=$((readings + 1))
    if [[ $scale == - ]]; then
      case $what in
        *-clock | driver-wall) [[ $read =~ ^[0-9]+$ ]] && ((before <= read && read <= after)) \
          || check_failed "time scale unset: the $what read $read, not the real clock, which read $before before it and $after after" ;;
        driver-sleep) [[ "$read $after" == 'sleep 1 sleep 0.5' ]] && ((before >= 1500000)) \
          || check_failed "time scale unset: the driver's sleep 1 and sleep 0.5 ran \"$read $after\" and took $before us, not those two commands and 1.5 s or more" ;;
      esac
    else
      case $what in
        *-clock | driver-wall) [[ $read =~ ^[0-9]+$ ]] && ((read > after)) \
          || check_failed "time scale 0.25: the $what read $read, not ahead of the real clock, which read $after just after" ;;
        driver-sleep) [[ "$read $after" == 'sleep 0.250000 sleep 0.125000' ]] && ((before >= 375000)) \
          || check_failed "time scale 0.25: the driver's sleep 1 and sleep 0.5 ran \"$read $after\" and took $before us, not \"sleep 0.250000 sleep 0.125000\" and 0.375 s or more" ;;
      esac
    fi
  done < <(time_scale_readings "$scale")
  ((readings == 4)) || check_failed "time scale $scale: $readings of the 4 readings came"
done

# The driver compares times on the monotonic clock only: it reads the wall clock in wall_s alone, for
# journalctl's --since and the day of the unit's session listing, so a step of the wall clock can
# move no time it compares, and at a time scale the wall clock runs at it as the fake Pi's does. Any
# other read of bash's EPOCHSECONDS or EPOCHREALTIME, or a date that prints the time now, fails; and
# wall_s must read EPOCHSECONDS itself, or the check would have nothing to find.
realtime=$(awk '/^wall_s\(\) \{$/ { inside = 1 } inside { if (/^\}$/) inside = 0; next }
  /EPOCHREALTIME|EPOCHSECONDS|(^|[^[:alnum:]_])date( -[[:alpha:]]+)* \+/ { print NR ": " $0 }' "$driver")
[[ -z $realtime ]] || check_failed "the driver reads the wall clock outside wall_s: $realtime"
awk '/^wall_s\(\) \{$/,/^\}$/' "$driver" | grep -q EPOCHSECONDS \
  || check_failed "the driver's wall_s does not read EPOCHSECONDS, so the wall clock check found nothing to check"

record_time phase:checks "$checks_started" -
if ((failures > 0)); then
  printf 'voice acceptance test%s: %d assertions failed\n' "${GW_TEST_PART:+ (part $GW_TEST_PART)}" "$failures"
  exit 1
fi
if chose steps; then
  printf "voice acceptance test passed (%d cases); the exchange step's driver output:\n%s\n" "$launched" "$(<"$root/pass/out")"
else
  printf 'voice acceptance test passed: %d cases of %s\n' "$launched" "${chosen[*]}"
fi
