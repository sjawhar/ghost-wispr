#!/usr/bin/env bash
# Runs deploy/pi/accept-agent-join.sh, the driver of the check c-agent-joins, against fakes, and
# checks what it judges:
#
#   - it names both revisions: the driver's commit and the commit the unit runs (/api/version);
#   - before it asks any agent anything, it reads four preconditions and refuses to go on when one
#     fails: each agent session prints the unit's address in GHOST_WISPR_HOST; the catalog pins the
#     skill at the agents file's commit, each agent session started after that pin moved, and each
#     lists the ghost-wispr skill in `omp skill list`; the unit runs a commit that holds the driver's;
#     and the unit records a meeting that is not a test session, whose list of joined agents answers;
#   - its control in both directions: its own test Envoy session (ghost-wispr agent-probe on the unit)
#     sends JOIN and reads one range, and the list and the log must show it, or the check stops; then
#     the agent session without the skill gets the join request, and neither the list nor the log
#     may show it, while a read of the driver's own marker shows the log read saw that time;
#   - each run sends each of the nine agent sessions the join request through Dispatch; each must be
#     in the list of agents that still listen, and the log must hold a segments read of the meeting
#     with its session id as the reader; then each gets the leave request, and the list of agents
#     that still listen must drop it (the page keeps the rows of agents that left);
#   - the tell_agent mode runs with no person: on a unit that records nothing, with capture off, it
#     puts the microphone and the speaker on the Pi's ALSA loopback, resumes capture, plays a filler
#     clip until the unit opens an ordinary session on it, plays a synthesized request to the agent
#     into the loopback, and waits for that agent in the list; it then puts the unit back (a pause,
#     .env and the saved capture state, a restart, paused) and deletes the session it started and its
#     Drive folder.
#
# The fakes: tailscale runs the Pi's command here, on the socket and login the driver must name;
# the Pi's curl, sudo, journalctl, systemctl and aplay answer from one state file and the unit's
# database (the capture state the unit saved, as cmd/ghost-wispr/pause_state.go keeps it), as does ghost-wispr
# agent-probe, which the driver must run with the environment of the unit's main process (a process
# of this test that holds a database open, which systemctl's restart replaces with one that has the
# .env's settings); dispatch, gh, the speech synthesizer and each agent session's command answer
# from the same state. A fake agent session with the skill joins, reads and leaves as its
# scenario says. So a pass shows what the driver reads and how it judges it, not that the real
# agents, Dispatch or the Pi behave as the fakes do.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
readonly source_script="$script_dir/accept-agent-join.sh"
work=$(mktemp -d)
readonly work
helper_pid=
cleanup() {
  local pid
  if [[ -n $helper_pid ]]; then
    kill "$helper_pid" 2>/dev/null || true
    wait "$helper_pid" 2>/dev/null || true
  fi
  # Each main process the fake systemctl started.
  if [[ -s $work/log/unit-pids ]]; then
    while read -r pid; do
      kill -KILL "$pid" 2>/dev/null || true
    done <"$work/log/unit-pids"
  fi
  rm -rf -- "$work"
}
trap cleanup EXIT

name=setup
fail() {
  printf 'accept agent join test FAILED: %s: %s\n' "$name" "$*" >&2
  if [[ -s $work/out ]]; then
    printf -- '--- driver output (%s) ---\n' "$name" >&2
    tail -n 40 "$work/out" >&2
  fi
  exit 1
}

[[ -f $source_script ]] || fail "no driver at $source_script"
for command in git jq python3 base64; do
  command -v "$command" >/dev/null || fail "missing required command: $command"
done

readonly bin=$work/bin pibin=$work/pibin deploy=$work/deploy repo=$work/repo
mkdir -p -- "$bin" "$pibin" "$deploy" "$repo/deploy/pi"
export TEST_STATE=$work/state.json TEST_LOG=$work/log TEST_SOCKET=$work/tailscaled.sock
export TEST_PI=ghost-wispr@ghost-wispr.example-tailnet.ts.net
export TEST_PIBIN=$pibin TEST_DEPLOY=$deploy FAKE=$work/fake.py
mkdir -p -- "$TEST_LOG"

# The driver checkout: a repository whose HEAD, the driver revision, holds the driver as this test
# reads it and the neutral deployment settings; then a later commit, the release the fake unit runs,
# and a commit on no line from the driver's, an older release.
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com
cp -- "$source_script" "$repo/deploy/pi/accept-agent-join.sh"
cp -- "$script_dir/test-pi.env" "$repo/deploy/pi/test-pi.env"
git -C "$repo" init -q
git -C "$repo" add -A
git -C "$repo" commit -q -m driver
driver_rev=$(git -C "$repo" rev-parse HEAD)
other_rev=$(git -C "$repo" commit-tree "$(git -C "$repo" mktree </dev/null)" -m older </dev/null)
git -C "$repo" update-ref refs/heads/older "$other_rev"
git -C "$repo" commit -q --allow-empty -m release
release_rev=$(git -C "$repo" rev-parse HEAD)
git -C "$repo" reset -q --soft "$driver_rev"
readonly driver_rev other_rev release_rev
export TEST_RELEASE_REV=$release_rev TEST_OTHER_REV=$other_rev
git -C "$repo" update-ref refs/heads/release "$release_rev"

# The fake of every service the driver reads, with its state in TEST_STATE.
cat >"$FAKE" <<'PY'
import base64
import contextlib
import datetime
import fcntl
import json
import os
import re
import signal
import subprocess
import sys
import time
import urllib.parse
import uuid

STATE = os.environ["TEST_STATE"]
JOIN = "Join Ghost Wispr, we're doing stuff"
LEAVE = "Leave Ghost Wispr"
PIN = "a" * 40
OLD_PIN = "b" * 40
HOST = "https://ghost-wispr.example-tailnet.ts.net"
CATALOG = {"repo": "example-org/example-catalog", "path": ".claude-plugin/marketplace.json", "plugin": "ghost-wispr"}


@contextlib.contextmanager
def state():
    with open(STATE + ".lock", "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        with open(STATE) as f:
            s = json.load(f)
        yield s
        with open(STATE + ".tmp", "w") as f:
            json.dump(s, f)
        os.replace(STATE + ".tmp", STATE)


def iso(t):
    return datetime.datetime.fromtimestamp(t, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")


def has(s, flag):
    return flag in s["scenario"]


def uuid7(ms):
    h = "%012x" % ms
    r = uuid.uuid4().hex
    return "%s-%s-7%s-8%s-%s" % (h[:8], h[8:12], r[:3], r[3:6], r[6:18])


def log_read(s, reader, session, since, until, at, late_reads=0):
    """late_reads N: the line shows from the journal's Nth read after now on."""
    line = {"timestamp": iso(at), "level": "INFO", "message": "segments read", "reader": reader,
            "session_id": session, "since": since, "until": until}
    s["journal"].append({"t": at, "line": json.dumps(line), "from_read": s.get("journal_reads", 0) + late_reads})


def add_join(s, agent, title, at, late_reads=0):
    """late_reads N: the row shows from the list's Nth read after now on."""
    s["joins"].append({"session": s["meeting"], "agent": agent, "title": title, "joined_at": at, "left_at": None,
                       "from_read": s.get("list_reads", 0) + late_reads})


def leave(s, agent, at):
    for j in s["joins"]:
        if j["agent"] == agent and j["left_at"] is None:
            j["left_at"] = at


def setup(flags):
    now = time.time()
    pin_at = now - 3600
    agents = {}
    nine = []
    for i, group in enumerate(["launched"] * 3 + ["tmux"] * 3 + ["project"] * 3):
        started = pin_at - 3600 if ("agent-before-pin" in flags and i == 4) else now - 600 + i
        sid = uuid7(int(started * 1000))
        nine.append({"session": sid, "group": group, "exec": [os.environ["TEST_BIN"] + "/agentexec", sid]})
        agents[sid] = {"title": "test agent %d" % i, "state": "live", "capabilities": ["aside", "btw", "steer"],
                       "roles": [], "host": HOST, "skills": True, "behaviour": {}}
    control = uuid7(int((now - 300) * 1000))
    agents[control] = {"title": "agent without the skill", "state": "live", "capabilities": ["aside", "steer"],
                       "roles": [], "host": HOST, "skills": False, "behaviour": {"joins": False, "reads": False}}
    ids = [a["session"] for a in nine]
    if "agent-never-joins" in flags:
        agents[ids[1]]["behaviour"]["joins"] = False
    if "agent-joins-no-read" in flags:
        agents[ids[2]]["behaviour"]["reads"] = False
    if "agent-reads-as-other" in flags:
        agents[ids[3]]["behaviour"]["reader"] = ids[4]
    if "agent-reads-other-meeting" in flags:
        agents[ids[5]]["behaviour"]["read_session"] = "20270101090000"
    if "agent-never-leaves" in flags:
        agents[ids[6]]["behaviour"]["leaves"] = False
    if "agent-joins-late" in flags:
        agents[ids[7]]["behaviour"]["delay"] = 1.5
    if "agent-reads-first-run" in flags:
        # It reads at once in the first run and never again, and it joins late enough that the
        # second run's reads are read from a later time than the first run's read.
        agents[ids[0]]["behaviour"].update({"reads_round": 1, "join_delay": 2.5})
    if "agent-unlisted" in flags:
        del agents[ids[3]]
    if "reviewer-role" in flags:
        agents[ids[6]]["roles"] = ["implementer", "reviewer of INFRA"]
    # The control session joins or reads part way through the window, not as the request arrives: the
    # list and the journal show it from their second read after the request, so a driver that reads
    # each once misses it.
    if "control-joins" in flags:
        agents[control]["behaviour"] = {"joins": True, "reads": False, "late_reads": 2}
    if "control-reads" in flags:
        agents[control]["behaviour"] = {"joins": False, "reads": True, "late_reads": 2}
    if "control-has-skill" in flags:
        agents[control]["skills"] = True
    if "control-no-host" in flags:
        agents[control]["host"] = None
    if "control-other-host" in flags:
        agents[control]["host"] = "https://other.example-tailnet.ts.net"
    if "agent-no-host" in flags:
        agents[ids[0]]["host"] = None
    if "agent-other-host" in flags:
        agents[ids[8]]["host"] = "https://other.example-tailnet.ts.net"
    if "agent-no-skill" in flags:
        agents[ids[5]]["skills"] = False
    if "reviewer" in flags:
        agents[ids[6]]["title"] = "reviewer of a change"
    if "not-live" in flags:
        agents[ids[7]]["state"] = "unresponsive"
    if "no-delivery" in flags:
        agents[ids[2]]["capabilities"] = ["btw"]
    if "aside-only" in flags:
        agents[ids[2]]["capabilities"] = ["aside", "btw"]
    joins = []
    if "stale-left-row" in flags:
        agents[ids[1]]["behaviour"]["joins"] = False
        joins.append({"session": "20270102100000", "agent": ids[1], "title": "test agent 1",
                      "joined_at": now - 900, "left_at": now - 800})
    if "already-joined" in flags:
        joins.append({"session": "20270102100000", "agent": ids[0], "title": "test agent 0",
                      "joined_at": now - 900, "left_at": None})
    # The catalog file changes for other reasons after the pin moves, so the driver walks back to the
    # oldest commit that holds the pin. The newest commit here is later than the nine sessions
    # started: a driver that takes its date says they started before the pin moved.
    commits = [{"sha": "e" * 40, "date": iso(now - 300)[:19] + "Z", "pin": PIN},
               {"sha": "c" * 40, "date": iso(pin_at)[:19] + "Z", "pin": PIN},
               {"sha": "d" * 40, "date": iso(pin_at - 86400)[:19] + "Z", "pin": OLD_PIN}]
    if "pin-not-moved" in flags:
        commits[0]["pin"] = OLD_PIN
    if "unit-older" in flags:
        commit = os.environ["TEST_OTHER_REV"]
    elif "unit-unknown" in flags:
        commit = "e" * 40
    else:
        commit = os.environ["TEST_RELEASE_REV"]
    # sessions: the sessions the unit lists (GET /api/sessions?date=), which tell_agent's run reads; idle:
    # the unit records nothing, capture is paused, and it lists one earlier ordinary session of today,
    # with its Drive folder, which the run must leave.
    meeting, sessions = "20270102100000", []
    if "idle" in flags:
        meeting = ""
        sessions.append({"id": "20270102100000", "started_at": iso(now - 900), "test_session": False,
                         "status": "ended", "gdrive_folder_id": "folder-kept"})
    # capture: the unit's capture state; saved_capture: the one it saved (capture_paused in app_state,
    # which the bash setup writes; None: no row), which its start reads (cmd/ghost-wispr/pause_state.go).
    # A meeting records with capture on (0); idle and no-recording: paused (1); listening: the paused
    # listener (2); capturing: capture on with no session yet; saved-recording: paused, with 0 saved,
    # so that a restart records.
    capture, saved_capture = "capturing", "0"
    if "idle" in flags or "no-recording" in flags:
        capture, saved_capture = "paused", "1"
    if "listening" in flags:
        capture, saved_capture = "listening", "2"
    if "capturing" in flags:
        capture, saved_capture = "capturing", "0"
    if "saved-recording" in flags:
        saved_capture = "0"
    s = {"scenario": flags, "unit_commit": commit, "meeting": meeting, "voice": str(uuid.uuid4()), "nine": ids,
         "control": control, "joins": joins, "journal": [], "agents": agents, "sends": [],
         "catalog": dict(CATALOG, commits=commits), "requests": [], "sessions": sessions, "created": [], "deleted": [],
         "drive_deleted": [], "systemctl": [], "unit_runs": [], "capture": capture, "saved_capture": saved_capture,
         "warnings": []}
    with open(STATE, "w") as f:
        json.dump(s, f)
    catalog = dict(CATALOG, pin=PIN)
    agents_file = {"catalog": catalog, "agents": nine,
                   "control": {"session": control, "exec": [os.environ["TEST_BIN"] + "/agentexec", control]}}
    if "eight-agents" in flags:
        agents_file["agents"] = nine[:8]
    if "two-groups" in flags:
        for a in agents_file["agents"][6:]:
            a["group"] = "tmux"
    if "repeated-agent" in flags:
        agents_file["agents"][8] = dict(agents_file["agents"][8], session=ids[0])
    if "lopsided-groups" in flags:
        agents_file["agents"][3] = dict(agents_file["agents"][3], group="launched")
        agents_file["agents"][8] = dict(agents_file["agents"][8], group="tmux")
    if "control-among-nine" in flags:
        agents_file["control"] = dict(agents_file["control"], session=ids[0])
    with open(os.environ["TEST_AGENTS"], "w") as f:
        json.dump(agents_file, f)
    with open(os.environ["TEST_IDS"], "w") as f:
        f.write("\n".join(ids + [control]) + "\n")


def end_meeting(s):
    """The unit ends the session it records (a pause or a stop); with drive, its sync then names the
    session's Drive folder. discarded: the unit discards the session as short, and never syncs it."""
    for x in s["sessions"]:
        if x["id"] == s["meeting"]:
            if has(s, "discarded"):
                x["status"] = "discarded"
                continue
            x["status"] = "ended"
            if has(s, "drive"):
                x["gdrive_folder_id"] = "folder-" + x["id"]
    s["meeting"] = ""


def database():
    return os.path.join(os.environ["TEST_DEPLOY"], "ghost-wispr.db")


def save_capture(value):
    """The unit saves its capture state, as cmd/ghost-wispr/pause_state.go does: 0 on a resume, 1 on
    a pause."""
    import sqlite3
    c = sqlite3.connect(database(), timeout=10)
    with c:
        c.execute("INSERT INTO app_state(key, value) VALUES('capture_paused', ?) "
                  "ON CONFLICT(key) DO UPDATE SET value = excluded.value", (value,))
    c.close()


def saved_capture():
    import sqlite3
    c = sqlite3.connect(database(), timeout=10)
    row = c.execute("SELECT value FROM app_state WHERE key = 'capture_paused'").fetchone()
    c.close()
    return None if row is None else row[0]


def open_session(s, now):
    """The unit opens a session once capture is on and it hears words (session.Manager's claim of a
    session), with the unit's id: its start time in UTC; a test session in a test span."""
    sid = time.strftime("%Y%m%d%H%M%S", time.gmtime(now))
    record = {"id": sid, "started_at": iso(now), "test_session": s.get("test_span", False),
              "status": "active", "gdrive_folder_id": ""}
    s["sessions"].append(record)
    s["created"].append(dict(record))
    s["meeting"] = sid
    if has(s, "tell-early"):
        # tell-early: the agent is in the new meeting's list before any request.
        add_join(s, s["nine"][0], "test agent 0", now)


# The seconds the fake takes to answer a read of the list or the journal (control-joins,
# control-reads), once the control session has its request: longer than the cases' window.
SLOW_S = 2.5
slow = 0


def http(method, url):
    u = urllib.parse.urlsplit(url)
    q = dict(urllib.parse.parse_qsl(u.query))
    now = time.time()
    with state() as s:
        s["requests"].append(method + " " + u.path + ("?" + u.query if u.query else ""))
        if method == "POST" and u.path == "/api/resume":
            # A resume turns capture on and saves it (cmd/ghost-wispr/pause_state.go), and opens no
            # session: the unit opens one once it hears words (session.Manager.ResumeCapture).
            s["test_span"] = q.get("test_session") == "true"
            s["capture"] = "capturing"
            save_capture("0")
            return 200, {"capture_state": "capturing"}
        if method == "POST" and u.path == "/api/pause":
            # pause-refused: the unit answers a pause with an error, and keeps capturing.
            if has(s, "pause-refused"):
                return 500, {"error": "cannot pause capture"}
            end_meeting(s)
            s["capture"] = "paused"
            save_capture("1")
            return 200, {"capture_state": "paused"}
        if method != "GET" and not (method == "DELETE" and u.path.startswith("/api/sessions/")):
            return 405, {"error": "method not allowed"}
        if u.path == "/api/sessions":
            return 200, [{k: x[k] for k in ("id", "started_at", "test_session", "status")}
                         for x in s["sessions"] if x["started_at"][:10] == q.get("date")]
        if u.path == "/api/version":
            return 200, {"version": "dev", "commit": s["unit_commit"]}
        if u.path == "/api/status":
            active = "" if has(s, "no-recording") or s.get("ended") else s["meeting"]
            capture = "paused" if s.get("ended") else s["capture"]
            return 200, {"active_session_id": active, "paused": capture != "capturing", "capture_state": capture,
                         "warnings": s["warnings"]}
        m = re.fullmatch(r"/api/sessions/([A-Za-z0-9_-]+)(/[a-z-]+)?", u.path)
        if m:
            sid, rest = m.group(1), m.group(2) or ""
            record = next((x for x in s["sessions"] if x["id"] == sid), None)
            if rest == "" and method == "DELETE":
                # DELETE /api/sessions/{id}: 409 while the session records (internal/server/session_erase.go).
                if record is None:
                    return 404, {"error": "session not found"}
                if sid == s["meeting"]:
                    return 409, {"error": "the session is still recording"}
                if has(s, "delete-refused"):
                    return 500, {"error": "cannot delete the session"}
                s["sessions"].remove(record)
                s["deleted"].append(sid)
                return 204, None
            if sid in s["deleted"]:
                return 404, {"error": "session not found"}
            if rest == "":
                # GET /api/sessions/{id} as the unit answers it: the session and all of its lines.
                session = {"id": sid, "test_session": has(s, "test-session")}
                if record is not None:
                    session = {k: record[k] for k in ("id", "test_session", "status", "gdrive_folder_id")}
                return 200, {"session": session,
                             "segments": [{"id": 1, "session_id": sid, "text": "meetingword-xyzzy", "start_ms": 0}]}
            if rest == "/joined-agents":
                if has(s, "no-route"):
                    return 404, {"error": "not found"}
                slow_read(s)
                rows = []
                s["list_reads"] = s.get("list_reads", 0) + 1
                for j in s["joins"]:
                    if j["session"] != sid or j["joined_at"] > now or j.get("from_read", 0) > s["list_reads"]:
                        continue
                    left = j["left_at"] is not None and j["left_at"] <= now
                    rows.append({"agent": j["agent"], "title": j["title"], "joined_at": iso(j["joined_at"]),
                                 "left_at": iso(j["left_at"]) if left else None,
                                 "leave_reason": "left" if left else ""})
                # meeting-ends-between-runs: the meeting ends once each of the nine has joined and left,
                # after this read of the list.
                gone = {r["agent"] for r in rows if r["left_at"]} - {r["agent"] for r in rows if not r["left_at"]}
                if has(s, "meeting-ends-between-runs") and set(s["nine"]) <= gone:
                    s["ended"] = True
                return 200, rows
            if rest == "/segments":
                if not has(s, "no-log"):
                    log_read(s, q.get("reader", ""), sid, int(q.get("since", "0")), int(q.get("until", "0")), now)
                return 200, [{"id": 1, "session_id": sid, "text": "meetingword-xyzzy", "start_ms": 0}]
        return 404, {"error": "not found"}


def slow_read(s):
    """control-joins, control-reads: once the control session has its request, each read of the list or
    the journal answers SLOW_S later, past the window, so that a driver which reads until the window
    ends reads once."""
    global slow
    if (has(s, "control-joins") or has(s, "control-reads")) and s["control"] in s.get("asked", {}):
        slow = SLOW_S


def journal(since):
    now = time.time()
    with state() as s:
        if has(s, "journal-fails"):
            sys.stderr.write("Failed to open journal: permission denied\n")
            return 1
        s["journal_reads"] = s.get("journal_reads", 0) + 1
        blind = s.get("blind_from")
        lines = [e["line"] for e in s["journal"] if since <= e["t"] <= now and not (blind and e["t"] >= blind)
                 and e.get("from_read", 0) <= s["journal_reads"]]
        slow_read(s)
    time.sleep(slow)
    for i in range(3):
        print('{"timestamp":"%s","level":"INFO","message":"pointer round","agents":%d}' % (iso(now), i))
    for line in lines:
        print(line)
    return 0


def dispatch(args):
    if args == ["api", "--path", "/api/v1/agents"]:
        with state() as s:
            if has(s, "dispatch-list-fails"):
                sys.stderr.write("dispatch: DATABASE_BUSY\n")
                return 1
            out = [{"session_id": k, "title": v["title"], "state": v["state"], "capabilities": v["capabilities"],
                    "roles": v["roles"], "host": "host", "machine_id": "m", "dir": "/", "open_asks": 0,
                    "last_seen": "", "last_activity": ""} for k, v in s["agents"].items()]
        print(json.dumps(out, indent=2))
        return 0
    if args and args[0] == "send-to-agent":
        opts = {}
        rest = args[1:]
        while rest:
            if len(rest) < 2 or rest[0] not in ("--session", "--body", "--delivery"):
                sys.stderr.write("fake dispatch: bad send-to-agent arguments %r\n" % (args,))
                return 2
            opts[rest[0][2:]] = rest[1]
            rest = rest[2:]
        now = time.time()
        with state() as s:
            s["sends"].append(dict(opts, at=now))
            if has(s, "dispatch-refuses"):
                sys.stderr.write("dispatch: the credential lacks the person scope\n")
                return 1
            a = s["agents"].get(opts.get("session"))
            if a is None:
                sys.stderr.write("dispatch: AGENT_NOT_FOUND\n")
                return 1
            if opts.get("delivery") not in a["capabilities"]:
                sys.stderr.write("dispatch: the session does not advertise %s\n" % opts.get("delivery"))
                return 1
            b = a["behaviour"]
            at = now + b.get("delay", 0)
            if opts["body"] == JOIN:
                asked = s.setdefault("asked", {})
                asked[opts["session"]] = round_number = asked.get(opts["session"], 0) + 1
                if b.get("joins", True):
                    add_join(s, opts["session"], a["title"], at + b.get("join_delay", 0), b.get("late_reads", 0))
                if b.get("reads", True) and b.get("reads_round", round_number) == round_number:
                    log_read(s, b.get("reader") or opts["session"], b.get("read_session") or s["meeting"], 0,
                             int(at * 1000), at, b.get("late_reads", 0))
                # meeting-changes: the unit records another meeting from the moment the last of the
                # nine has the join request, so the driver's next read, as it waits for the joins,
                # finds it with each of the nine asked.
                if has(s, "meeting-changes") and set(s["nine"]) <= set(asked):
                    s["meeting"] = "20270102110000"
            elif opts["body"] == LEAVE:
                if b.get("leaves", True):
                    leave(s, opts["session"], at)
        print(json.dumps({"id": "msg-" + uuid.uuid4().hex[:8]}))
        return 0
    sys.stderr.write("fake dispatch: unexpected command %r\n" % (args,))
    return 2


def gh(args):
    if not args or args[0] != "api" or len(args) < 2:
        sys.stderr.write("fake gh: unexpected command %r\n" % (args,))
        return 2
    path, rest = args[1], args[2:]
    jq_filter = None
    if rest[:1] == ["--jq"]:
        jq_filter = rest[1]
    elif rest:
        sys.stderr.write("fake gh: unexpected flags %r\n" % (rest,))
        return 2
    with state() as s:
        cat = s["catalog"]
        if has(s, "gh-fails"):
            sys.stderr.write("gh: HTTP 401: Bad credentials\n")
            return 1
    u = urllib.parse.urlsplit(path)
    q = dict(urllib.parse.parse_qsl(u.query))
    if u.path == "repos/%s/commits" % cat["repo"] and q.get("path") == cat["path"]:
        out = [{"sha": c["sha"], "commit": {"committer": {"date": c["date"]}}} for c in cat["commits"]]
    elif u.path == "repos/%s/contents/%s" % (cat["repo"], cat["path"]):
        c = next((c for c in cat["commits"] if c["sha"] == q.get("ref")), None)
        if c is None:
            sys.stderr.write("gh: Not Found (HTTP 404)\n")
            return 1
        body = {"name": "example", "plugins": [
            {"name": "other", "source": {"source": "git-subdir", "url": "https://example.com/o.git", "sha": "f" * 40}},
            {"name": cat["plugin"], "source": {"source": "git-subdir", "url": "https://example.com/g.git",
                                               "path": ".opencode", "sha": c["pin"]}}]}
        out = {"content": base64.encodebytes(json.dumps(body, indent=2).encode()).decode()}
    else:
        sys.stderr.write("gh: Not Found (HTTP 404)\n")
        return 1
    text = json.dumps(out)
    if jq_filter is None:
        print(text)
        return 0
    return subprocess.run(["jq", "-r", jq_filter], input=text.encode()).returncode


def agent_exec(args):
    if len(args) != 2:
        sys.stderr.write("fake agent exec: want SESSION COMMAND, got %r\n" % (args,))
        return 2
    session, command = args
    with state() as s:
        a = s["agents"][session]
    if command == "printenv GHOST_WISPR_HOST":
        if a["host"] is None:
            return 1
        print(a["host"])
        return 0
    if command == "omp skill list":
        print("afg\tAutonomous mode for a repository.")
        if a["skills"]:
            print("ghost-wispr\tUse when asked to join, listen to or leave a meeting that Ghost Wispr records.")
        print("ghost-wispr-notes\tA skill whose name only starts with the skill's.")
        return 0
    sys.stderr.write("fake agent exec: unexpected command %r\n" % command)
    return 2


def probe(args):
    if os.environ.get("GHOST_WISPR_UNIT_MARK") != "unit":
        sys.stderr.write("ghost-wispr: run without the unit's environment\n")
        return 1
    if not args or args[0] != "agent-probe":
        sys.stderr.write("fake ghost-wispr: unexpected command %r\n" % (args,))
        return 2
    rest, listen, tell_to, wait = args[1:], False, None, None
    while rest:
        if rest[0] == "--listen":
            listen, rest = True, rest[1:]
        elif rest[0] == "--print":
            rest = rest[1:]
        elif rest[0] in ("--tell-to", "--wait") and len(rest) > 1:
            if rest[0] == "--tell-to":
                tell_to = rest[1]
            else:
                wait = rest[1]
            rest = rest[2:]
        else:
            sys.stderr.write("agent-probe: usage\n")
            return 2
    if not listen or not tell_to or not wait:
        sys.stderr.write("agent-probe: usage\n")
        return 2
    session = str(uuid.uuid4())

    def emit(step, **fields):
        print(json.dumps(dict({"step": step, "at": iso(time.time())}, **fields)), flush=True)

    emit("registered", session=session)
    for line in sys.stdin:
        text = line.strip()
        if not text:
            continue
        with state() as s:
            if tell_to == s["voice"]:
                if text == "JOIN" and has(s, "meeting-ends-in-control"):
                    # The meeting ended as the JOIN reached the voice, so no agent joins it.
                    s["ended"] = True
                elif text == "JOIN" and not has(s, "probe-join-ignored"):
                    add_join(s, session, "Ghost Wispr test agent", time.time())
                elif text == "LEAVE" and not has(s, "probe-leave-ignored"):
                    leave(s, session, time.time())
                if text == "LEAVE" and has(s, "journal-blind"):
                    # journal-blind: from the control's LEAVE on, the journal shows no new line.
                    s["blind_from"] = time.time()
        emit("told", to=tell_to)
        # The listening probe prints a received line for each message its session gets, between its
        # other lines: after the JOIN, the voice points the new agent at the meeting's first line.
        emit("received", **{"from": tell_to, "event": "evt-" + uuid.uuid4().hex[:8]})
    return 0


DRIVE = "https://www.googleapis.com/drive/v3/files/"
DRIVE_TOKEN = "fake-drive-token"


def drive(method, url, config):
    """Drive's DELETE of a file, with the token of the Pi's own identity in a header that curl reads
    from --config."""
    header = ""
    if config:
        with open(config) as f:
            header = f.read()
    u = urllib.parse.urlsplit(url)
    if 'header = "Authorization: Bearer %s"' % DRIVE_TOKEN not in header:
        return 401, {"error": {"code": 401, "message": "Request is missing required authentication credential."}}
    if method != "DELETE" or urllib.parse.parse_qs(u.query).get("supportsAllDrives") != ["true"]:
        return 400, {"error": {"code": 400, "message": "bad request"}}
    with state() as s:
        s["drive_deleted"].append(u.path[len(urllib.parse.urlsplit(DRIVE).path):])
    return 204, None


def curl(args):
    """The Pi's curl: -s, -S, -f (--fail), --max-time N, -o FILE, -w FORMAT (\n and %{http_code}),
    -X (--request) METHOD and --config FILE on one URL: the unit's API, or Drive's files."""
    out, fmt, url, fail, method, config = None, "", None, False, "GET", None
    while args:
        if re.fullmatch(r"-[fsS]+", args[0]) or args[0] == "--fail":
            fail = fail or "f" in args[0]
            args = args[1:]
        elif args[0] in ("--max-time", "-o", "-w", "-X", "--request", "--config") and len(args) > 1:
            if args[0] == "-o":
                out = args[1]
            elif args[0] == "-w":
                fmt = args[1]
            elif args[0] in ("-X", "--request"):
                method = args[1]
            elif args[0] == "--config":
                config = args[1]
            args = args[2:]
        elif args[0].startswith("-"):
            sys.stderr.write("fake curl: unexpected flag %s\n" % args[0])
            return 2
        else:
            url, args = args[0], args[1:]
    prefix = "http://127.0.0.1:8080"
    if url and url.startswith(DRIVE):
        code, body = drive(method, url, config)
    elif not url or not url.startswith(prefix + "/"):
        sys.stderr.write("fake curl: not the unit's API: %s\n" % url)
        return 7
    else:
        code, body = http(method, url[len(prefix):])
        time.sleep(slow)
    if fail and code >= 400:
        sys.stderr.write("curl: (22) The requested URL returned error: %d\n" % code)
        return 22
    text = "" if body is None else json.dumps(body)
    if out:
        with open(out, "w") as f:
            f.write(text)
    else:
        sys.stdout.write(text)
    sys.stdout.write(fmt.replace("\\n", "\n").replace("%{http_code}", str(code)))
    return 0


def journalctl(args):
    """The unit's journal, printed as -o cat prints it, since --since @SECONDS."""
    since, unit, cat = None, False, False
    while args:
        if args[0] == "_SYSTEMD_USER_UNIT=ghost-wispr.service":
            unit, args = True, args[1:]
        elif args[0] == "-o" and len(args) > 1:
            cat, args = args[1] == "cat", args[2:]
        elif args[0] == "--since" and len(args) > 1:
            since, args = args[1], args[2:]
        elif args[0] in ("--no-pager", "-q"):
            args = args[1:]
        else:
            sys.stderr.write("fake journalctl: unexpected argument %s\n" % args[0])
            return 1
    if not (unit and cat and since and re.fullmatch(r"@[0-9]+", since)):
        sys.stderr.write("fake journalctl: want the unit's lines, -o cat, --since @SECONDS\n")
        return 1
    return journal(float(since[1:]))


UNIT = "ghost-wispr.service"
# The unit's main process: it holds the unit's database open.
HELPER = 'import sqlite3, sys, time; c = sqlite3.connect(sys.argv[1]); c.execute("SELECT 1"); time.sleep(36000)'


def env_settings(path):
    """The settings of the .env file as the unit's start reads them."""
    settings = {}
    with open(path) as f:
        for line in f:
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            if line.startswith("export "):
                line = line[len("export "):].lstrip()
            name, sep, value = line.partition("=")
            if sep:
                settings[name] = value.strip("\"'")
    return settings


def default_signals():
    for sig in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM, signal.SIGPIPE):
        signal.signal(sig, signal.SIG_DFL)


VOICE_OFF = "The meeting voice is off: "


def unit_control(action):
    """systemctl --user restart, stop or start of the unit: a stop ends its process and the session it
    records; a start runs a new main process with the .env's settings in its environment, in the
    capture state the unit saved (1 paused, 2 listening, any other capturing, with no session).
    second-start-capturing: the unit's second start captures whatever it saved; restart-keeps-env:
    its second start keeps the first's settings; voice-not-built, voice-off: it starts with the
    meeting voice off, for a reason."""
    deploy = os.environ["TEST_DEPLOY"]
    mainpid = os.path.join(deploy, "mainpid")
    with state() as s:
        s["systemctl"].append(action)
        if action in ("restart", "stop"):
            end_meeting(s)
        previous = s["unit_runs"][-1]["env"] if s["unit_runs"] else None
        keeps_env = action == "start" and has(s, "restart-keeps-env") and previous is not None
    if action in ("restart", "stop"):
        with open(mainpid) as f:
            pid = int(f.read().strip() or "0")
        if pid > 0:
            with contextlib.suppress(ProcessLookupError):
                os.kill(pid, signal.SIGTERM)
        with open(mainpid, "w") as f:
            f.write("0\n")
    if action in ("restart", "start"):
        settings = previous if keeps_env else env_settings(os.path.join(deploy, ".env"))
        env = dict(settings, PATH=os.environ["PATH"], TEST_STATE=STATE, FAKE=os.environ["FAKE"], GHOST_WISPR_UNIT_MARK="unit")
        # systemd starts the unit with each signal at its default, whatever its caller ignores (the
        # Pi-side cleanup ignores HUP, INT and TERM).
        p = subprocess.Popen([sys.executable, "-c", HELPER, os.path.join(deploy, "ghost-wispr.db")], env=env,
                             stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                             start_new_session=True, preexec_fn=default_signals)
        with open(os.path.join(os.environ["TEST_LOG"], "unit-pids"), "a") as f:
            f.write("%d\n" % p.pid)
        with open(mainpid, "w") as f:
            f.write("%d\n" % p.pid)
        capture = {"1": "paused", "2": "listening"}.get(saved_capture(), "capturing")
        with state() as s:
            s["unit_runs"].append({"env": settings, "at": time.time()})
            if action == "start" and has(s, "second-start-capturing"):
                capture = "capturing"
            s["capture"] = capture
            s["warnings"] = []
            if has(s, "voice-not-built"):
                s["warnings"] = [VOICE_OFF + 'voice.engine "piper" is not in this build; use "gptlive" or "dgagent"']
            elif has(s, "voice-off"):
                s["warnings"] = [VOICE_OFF + "no OpenAI API key"]
    return 0


def systemctl(args):
    if len(args) == 3 and args[0] == "--user" and args[1] in ("restart", "stop", "start") and args[2] == UNIT:
        return unit_control(args[1])
    if args != ["--user", "show", "--property=MainPID", "--value", UNIT]:
        sys.stderr.write("fake systemctl: unexpected %r\n" % (args,))
        return 1
    # $TEST_LOG/systemctl-fails: systemd cannot be asked, as a unit directory that is not there
    # would fail it.
    if os.path.exists(os.path.join(os.environ["TEST_LOG"], "systemctl-fails")):
        sys.stderr.write("Failed to connect to bus: No such file or directory\n")
        return 1
    # $TEST_LOG/mainpid, when there, names another main process than the unit's stand-in.
    override = os.path.join(os.environ["TEST_LOG"], "mainpid")
    with open(override if os.path.exists(override) else os.path.join(os.environ["TEST_DEPLOY"], "mainpid")) as f:
        sys.stdout.write(f.read())
    return 0


LOOPBACK_IN = "plughw:CARD=Loopback,DEV=1"


def aplay(args):
    """The Pi's aplay: -l lists the sound cards, the ALSA loopback among them unless no-loopback; -q -D
    DEVICE FILE plays a WAV file. A clip played into the microphone's side of the loopback while the
    unit's microphone is the loopback and capture is on is heard: the unit opens a session on it if it
    records none (no-session-opens: it never does), and in a meeting "Whisper, ask TITLE to join this
    meeting" has the voice ask the agent of that title, which joins and shows from the list's second
    read after (tell-ignored: it never joins; tell-slow: it joins 2.5 s later). The wake matcher takes
    "Whisper" before a comma or a request word (internal/wake/transcript), and Deepgram writes the
    name so; the spelling "Wispr" is not what a voice says."""
    with state() as s:
        loopback = not has(s, "no-loopback")
    if args == ["-l"]:
        print("**** List of PLAYBACK Hardware Devices ****")
        print("card 0: Headphones [bcm2835 Headphones], device 0: bcm2835 Headphones [bcm2835 Headphones]")
        if loopback:
            print("card 2: Loopback [Loopback], device 0: Loopback PCM [Loopback PCM]")
            print("card 2: Loopback [Loopback], device 1: Loopback PCM [Loopback PCM]")
        return 0
    if len(args) != 4 or args[:2] != ["-q", "-D"]:
        sys.stderr.write("fake aplay: unexpected %r\n" % (args,))
        return 1
    if args[2] != LOOPBACK_IN or not loopback:
        sys.stderr.write("aplay: main:850: audio open error: No such file or directory\n")
        return 1
    with open(args[3], "rb") as f:
        data = f.read()
    if data[:4] != b"RIFF" or data[8:12] != b"WAVE":
        sys.stderr.write("aplay: test_wavefile: %s is not a WAV file\n" % args[3])
        return 1
    text = data[12:].decode()
    with open(os.path.join(os.environ["TEST_LOG"], "aplay"), "a") as f:
        f.write(text + "\n")
    now = time.time()
    with state() as s:
        runs = s["unit_runs"]
        heard = bool(runs) and runs[-1]["env"].get("GHOST_WISPR_MIC_DEVICE") == "Loopback" \
            and s["capture"] == "capturing"
        if heard and not s["meeting"] and not has(s, "no-session-opens"):
            open_session(s, now)
        m = re.fullmatch(r"Whisper, ask (.+) to join this meeting", text)
        if heard and s["meeting"] and m and not has(s, "tell-ignored"):
            for sid, a in s["agents"].items():
                if a["title"] == m.group(1):
                    add_join(s, sid, a["title"], now + (2.5 if has(s, "tell-slow") else 0), 2)
    # The clip's length.
    time.sleep(0.2)
    return 0


def tts(args):
    """A speech synthesizer, `tts --stdout TEXT`: a WAV file on standard output whose data, here, is TEXT."""
    if len(args) != 2 or args[0] != "--stdout":
        sys.stderr.write("fake tts: want --stdout TEXT, got %r\n" % (args,))
        return 2
    sys.stdout.buffer.write(b"RIFF\0\0\0\0WAVE" + args[1].encode())
    return 0


def main():
    command, args = sys.argv[1], sys.argv[2:]
    if command == "setup":
        setup(args)
        return 0
    if command == "curl":
        return curl(args)
    if command == "journalctl":
        return journalctl(args)
    if command == "systemctl":
        return systemctl(args)
    if command == "dispatch":
        return dispatch(args)
    if command == "gh":
        return gh(args)
    if command == "exec":
        return agent_exec(args)
    if command == "probe":
        return probe(args)
    if command == "aplay":
        return aplay(args)
    if command == "tts":
        return tts(args)
    if command == "read":
        with state() as s:
            print(json.dumps(s))
        return 0
    sys.stderr.write("fake: unknown command %s\n" % command)
    return 2


sys.exit(main())
PY
export TEST_BIN=$bin TEST_AGENTS=$work/agents.json TEST_IDS=$work/ids

# tailscale: only `tailscale --socket=<the test's socket> ssh ghost-wispr@<the Pi> COMMAND`, which
# runs COMMAND here as the Pi's shell would, with the Pi's fakes first on PATH and the standard input
# passed on. What COMMAND prints, all that leaves the Pi, is kept in $TEST_LOG/wire too.
cat >"$bin/tailscale" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$TEST_LOG/tailscale"
[[ ${1:-} == "--socket=$TEST_SOCKET" ]] || { echo "fake tailscale: not the operator's socket: ${1:-}" >&2; exit 1; }
[[ ${2:-} == ssh ]] || { echo "fake tailscale: not ssh: ${2:-}" >&2; exit 1; }
[[ ${3:-} == "$TEST_PI" ]] || { echo "fake tailscale: unexpected login ${3:-}" >&2; exit 255; }
shift 3
# $TEST_LOG/clock-fails: the Pi's clock cannot be read, as a connection that drops would fail it.
if [[ $* == 'date +%s' && -e $TEST_LOG/clock-fails ]]; then
  echo 'fake tailscale: the connection dropped' >&2
  exit 255
fi
# TEST_PI_PATH, when set, is the Pi's whole PATH.
PATH="${TEST_PI_PATH:-$TEST_PIBIN:$PATH}" GHOST_WISPR_DEPLOY_DIR="$TEST_DEPLOY" bash -c "$*" | tee -a "$TEST_LOG/wire"
exit "${PIPESTATUS[0]}"
EOF

# Each other fake is fake.py under its own name: stub PATH COMMAND writes the program PATH, which
# runs fake.py's COMMAND with its arguments in one process.
stub() {
  printf '#!/usr/bin/env python3\nimport os, sys\nsys.argv = [os.environ["FAKE"], "%s"] + sys.argv[1:]\nexec(compile(open(os.environ["FAKE"]).read(), os.environ["FAKE"], "exec"))\n' "$2" >"$1"
}
stub "$pibin/curl" curl
stub "$pibin/journalctl" journalctl
stub "$pibin/systemctl" systemctl
stub "$bin/dispatch" dispatch
stub "$bin/gh" gh
stub "$bin/agentexec" exec
stub "$pibin/aplay" aplay
stub "$bin/tts" tts
# The unit's binary, of which the driver runs agent-probe.
stub "$deploy/ghost-wispr" probe
cat >"$pibin/sudo" <<'EOF'
#!/usr/bin/env bash
[[ ${1:-} == -n ]] || { echo "fake sudo: want -n" >&2; exit 1; }
shift
exec "$@"
EOF
chmod +x "$bin"/* "$pibin"/* "$deploy/ghost-wispr"

# The unit's main process: a process that holds the unit's database open, with an environment the
# driver's own does not have (GHOST_WISPR_UNIT_MARK), which the fake agent-probe requires.
python3 - "$deploy/ghost-wispr.db" <<'PY'
import sqlite3
import sys

c = sqlite3.connect(sys.argv[1])
c.execute("CREATE TABLE app_state (key TEXT PRIMARY KEY, value TEXT)")
c.commit()
PY
env -i PATH="$PATH" TEST_STATE="$TEST_STATE" FAKE="$FAKE" GHOST_WISPR_UNIT_MARK=unit \
  python3 -c 'import sqlite3, sys, time; c = sqlite3.connect(sys.argv[1]); c.execute("SELECT 1"); time.sleep(36000)' \
  "$deploy/ghost-wispr.db" &
helper_pid=$!
printf '%s\n' "$helper_pid" >"$deploy/mainpid"
for _ in $(seq 50); do
  [[ -n $(find "/proc/$helper_pid/fd" -lname '*ghost-wispr.db' 2>/dev/null) ]] && break
  sleep 0.1
done
[[ -n $(find "/proc/$helper_pid/fd" -lname '*ghost-wispr.db' 2>/dev/null) ]] || fail "the unit's stand-in holds no database open"

# setup SCENARIO...: a fresh state and agents file; the voice's Envoy session in the database; the
# unit's .env, in the mode it has on the Pi, a copy of it in $work/env.before, and the pi-lib.sh the
# Pi-side scripts source. drive: the unit holds a Google identity, whose token the fake Drive takes;
# restore-fails: each durable write after the first fails, as a full disk fails it.
setup() {
  name=$*
  [[ -n $name ]] || name=pass
  python3 "$FAKE" setup "$@"
  printf '%s\n' '# The settings of the unit' 'GHOST_WISPR_DEEPGRAM_API_KEY=test-key' 'GHOST_WISPR_MIC_DEVICE=USB' \
    'export GHOST_WISPR_SPEAKER_DEVICE=plughw:CARD=USB,DEV=0' 'GHOST_WISPR_VOICE_ENABLED=true' >"$deploy/.env"
  chmod 600 "$deploy/.env"
  cp -p -- "$deploy/.env" "$work/env.before"
  cp -- "$script_dir/pi-lib.sh" "$deploy/pi-lib.sh"
  rm -f -- "$deploy/google-credentials.json" "$TEST_LOG/aplay" "$TEST_LOG/renames"
  if [[ " $* " == *' drive '* ]]; then
    printf '{}\n' >"$deploy/google-credentials.json"
    cat >>"$deploy/pi-lib.sh" <<'EOF'

google_access_token() { printf '%s\n' fake-drive-token; }
EOF
  fi
  if [[ " $* " == *' restore-fails '* ]]; then
    cat >>"$deploy/pi-lib.sh" <<'EOF'

durable_rename() {
  local pl_count
  pl_count=$(($(cat "$TEST_LOG/renames" 2>/dev/null || printf 0) + 1))
  printf '%s\n' "$pl_count" >"$TEST_LOG/renames"
  if ((pl_count > 1)); then
    printf 'sync: error syncing %s: No space left on device\n' "$1" >&2
    return 1
  fi
  mv -f -- "$1" "$2"
}
EOF
  fi
  mapfile -t ids <"$TEST_IDS"
  control=${ids[9]}
  voice=$(python3 "$FAKE" read | jq -r .voice)
  saved_capture=$(python3 "$FAKE" read | jq -r '.saved_capture // ""')
  python3 - "$deploy/ghost-wispr.db" "$voice" "$saved_capture" <<'PY'
import sqlite3
import sys

c = sqlite3.connect(sys.argv[1])
c.execute("CREATE TABLE IF NOT EXISTS app_state (key TEXT PRIMARY KEY, value TEXT)")
c.execute("INSERT INTO app_state(key, value) VALUES('voice_envoy_session_id', ?) "
          "ON CONFLICT(key) DO UPDATE SET value = excluded.value", (sys.argv[2],))
c.execute("DELETE FROM app_state WHERE key = 'capture_paused'")
if sys.argv[3]:
    c.execute("INSERT INTO app_state(key, value) VALUES('capture_paused', ?)", (sys.argv[3],))
c.commit()
PY
  : >"$work/out"
  : >"$TEST_LOG/wire"
}

# run_driver ARGS...: the driver in the driver checkout, with the fakes; its output in $work/out and
# its exit status in rc.
run_driver() {
  rc=0
  PATH="$bin:$PATH" GHOST_WISPR_PI_ENV="$repo/deploy/pi/test-pi.env" GHOST_WISPR_TAILSCALE_SOCKET="$TEST_SOCKET" \
    GHOST_WISPR_JOIN_AGENTS="$TEST_AGENTS" GHOST_WISPR_JOIN_POLL_S=0.1 \
    timeout 2400 bash "$repo/deploy/pi/accept-agent-join.sh" "$@" >"$work/out" 2>&1 </dev/null || rc=$?
}

want_rc() { [[ $rc == "$1" ]] || fail "exit status $rc, want $1"; }
want_line() { grep -Eq -- "$1" "$work/out" || fail "no line matches: $1"; }
no_line() { ! grep -Eq -- "$1" "$work/out" || fail "a line matches: $1: $(grep -E -- "$1" "$work/out" | head -n 1)"; }
# sends BODY: how many times Dispatch was asked to send BODY.
sends() { python3 "$FAKE" read | jq --arg b "$1" '[.sends[] | select(.body == $b)] | length'; }
sends_to() { python3 "$FAKE" read | jq --arg b "$1" --arg s "$2" '[.sends[] | select(.body == $b and .session == $s)] | length'; }
readonly join_text="Join Ghost Wispr, we're doing stuff" leave_text='Leave Ghost Wispr'

# ---- usage ----

setup
run_driver
want_rc 1
want_line 'usage'
[[ $(sends "$join_text") == 0 ]] || fail 'it sent a join request with no --runs'
name='--runs 0'
run_driver --runs 0
want_rc 1
want_line 'usage'
name='--runs and --tell-agent'
run_driver --runs 1 --tell-agent "${ids[0]}"
want_rc 1
want_line 'usage'
name='no socket'
rc=0
# Not the socket of the caller's environment either.
env -u GHOST_WISPR_TAILSCALE_SOCKET PATH="$bin:$PATH" GHOST_WISPR_PI_ENV="$repo/deploy/pi/test-pi.env" \
  GHOST_WISPR_JOIN_AGENTS="$TEST_AGENTS" bash "$repo/deploy/pi/accept-agent-join.sh" --runs 1 >"$work/out" 2>&1 </dev/null || rc=$?
want_rc 1
want_line 'socket'
[[ ! -s $TEST_LOG/tailscale ]] || fail 'it reached the Pi with no socket'

# A read of the Pi's clock that fails stops the driver as UNKNOWN before its control starts. Break it
# catches: a driver that reads the clock in a command substitution, where the UNKNOWN ends only the
# subshell and its line becomes the time the driver goes on with.
setup clock-fails
touch "$TEST_LOG/clock-fails"
run_driver --runs 1 --window 2
rm -f -- "$TEST_LOG/clock-fails"
want_rc 2
want_line "^UNKNOWN: cannot read the Pi's clock over Tailscale SSH as $TEST_PI: fake tailscale: the connection dropped\$"
no_line '^PASS: control: '
[[ $(sends "$join_text") == 0 ]] || fail 'it sent a join request with no time to read the journal from'

for scenario in eight-agents two-groups repeated-agent lopsided-groups control-among-nine; do
  setup "$scenario"
  run_driver --runs 1 --window 2
  want_rc 1
  want_line '^REFUSED: .*agents file'
  [[ $(sends "$join_text") == 0 ]] || fail 'it sent a join request'
  case $scenario in
    # Three groups of 4, 3 and 2.
    lopsided-groups) want_line '^REFUSED: the agents file puts [24] agent sessions in group ' ;;
    control-among-nine) want_line "^REFUSED: the agents file names the control session ${ids[0]} among the nine\$" ;;
  esac
done

# ---- a whole check that passes ----

setup pass
run_driver --runs 2 --window 10
want_rc 0
want_line "^REVISIONS: driver $driver_rev unit $release_rev\$"
for id in "${ids[@]:0:9}"; do
  want_line "^PASS: precondition: $id prints GHOST_WISPR_HOST https://ghost-wispr\\.example-tailnet\\.ts\\.net\$"
  want_line "^PASS: precondition: $id lists the ghost-wispr skill in omp skill list\$"
  want_line "^PASS: precondition: $id started .* after the catalog pin moved"
  for run in 1 2; do
    want_line "^PASS: run $run: $id is in the list of agents that listen to 20270102100000, [0-9]+ s after the join request\$"
    want_line "^PASS: run $run: $id read a range of 20270102100000 as the reader, [0-9]+ s after the join request\$"
    want_line "^PASS: run $run: $id left the list of agents that listen, [0-9]+ s after the leave request\$"
  done
  [[ $(sends_to "$join_text" "$id") == 2 && $(sends_to "$leave_text" "$id") == 2 ]] \
    || fail "$id got $(sends_to "$join_text" "$id") join and $(sends_to "$leave_text" "$id") leave requests, want 2 of each"
done
want_line '^PASS: precondition: the catalog example-org/example-catalog pins ghost-wispr at a{40}, since '
# Since the oldest commit of the catalog file that holds the pin, not its newest commit.
want_line "^PASS: precondition: the catalog example-org/example-catalog pins ghost-wispr at a{40}, since $(python3 "$FAKE" read | jq -r '.catalog.commits[1].date')\$"
want_line "^PASS: precondition: the unit runs $release_rev, which holds the driver revision $driver_rev\$"
want_line '^PASS: precondition: the unit records 20270102100000, which is not a test session, and its list of joined agents answers'
want_line '^PASS: control: the test Envoy session [0-9a-f-]{36} is in the list of agents that listen to 20270102100000'
want_line '^PASS: control: the log shows the test Envoy session [0-9a-f-]{36} read a range of 20270102100000 as the reader'
want_line '^PASS: control: the test Envoy session [0-9a-f-]{36} left the list'
want_line "^PASS: precondition: the control session $control prints GHOST_WISPR_HOST https://ghost-wispr\\.example-tailnet\\.ts\\.net\$"
want_line "^PASS: negative control: $control, which lacks the skill, is not in the list of agents that listen to 20270102100000"
want_line "^PASS: negative control: the log holds no read by $control, and it shows the driver's marker read"
want_line '^RESULT: PASS'
[[ $(sends_to "$join_text" "$control") == 1 ]] || fail 'the agent without the skill did not get one join request'
python3 "$FAKE" read | jq -e '[.sends[] | select(.delivery != "steer")] | length == 0' >/dev/null \
  || fail 'a request went out in a delivery other than steer, which each agent advertises'
# The control's JOIN went to the voice's own Envoy session, from the unit's binary.
python3 "$FAKE" read | jq -e '[.joins[] | select(.title == "Ghost Wispr test agent")] | length == 1' >/dev/null \
  || fail 'the test Envoy session did not join once'
# No word of the meeting: the driver read each range to a discard, and it read the meeting's test
# session flag on the Pi, so no word of the meeting left the Pi.
no_line 'xyzzy'
! grep -q xyzzy "$TEST_LOG/wire" || fail 'a word of the meeting left the Pi'
# The unit's log lines other than the segments reads stay on the Pi.
! grep -q 'pointer round' "$TEST_LOG/wire" || fail "the unit's whole journal left the Pi"

# An agent session that advertises aside and not steer gets aside.
setup aside-only
run_driver --runs 1 --window 10
want_rc 0
python3 "$FAKE" read | jq -e --arg s "${ids[2]}" '[.sends[] | select(.session == $s and .delivery != "aside")] | length == 0' >/dev/null \
  || fail 'the agent that advertises aside alone got another delivery'

# An agent that joins late, within the window, passes.
setup agent-joins-late
run_driver --runs 1 --window 10
want_rc 0
want_line "^PASS: run 1: ${ids[7]} is in the list"

# ---- the runs' judgements ----

setup agent-never-joins
run_driver --runs 1 --window 3
want_rc 1
want_line "^FAIL: run 1: ${ids[1]} is not in the list of agents that listen to 20270102100000 within 3 s of the join request"
want_line "^PASS: run 1: ${ids[0]} is in the list"
want_line '^RESULT: FAIL'

setup agent-joins-no-read
run_driver --runs 1 --window 3
want_rc 1
want_line "^PASS: run 1: ${ids[2]} is in the list"
want_line "^FAIL: run 1: ${ids[2]} read no range of 20270102100000 as the reader within 3 s of the join request"

# An agent that reads with another agent's id as the reader: the log holds no read by it. The log
# names the reader the caller gives (the reader grants nothing), so the other agent, which reads too,
# passes on its own read.
setup agent-reads-as-other
run_driver --runs 1 --window 3
want_rc 1
want_line "^FAIL: run 1: ${ids[3]} read no range of 20270102100000 as the reader within 3 s of the join request"
want_line "^PASS: run 1: ${ids[4]} read a range of 20270102100000 as the reader"

setup agent-reads-other-meeting
run_driver --runs 1 --window 3
want_rc 1
want_line "^FAIL: run 1: ${ids[5]} read no range of 20270102100000 as the reader"

setup agent-never-leaves
run_driver --runs 1 --window 3
want_rc 1
want_line "^FAIL: run 1: ${ids[6]} is still in the list of agents that listen 3 s after the leave request"

# A row of an earlier join that ended is in the list, with its leave time: it is no join now.
setup stale-left-row
run_driver --runs 1 --window 3
want_rc 1
want_line "^FAIL: run 1: ${ids[1]} is not in the list of agents that listen"

setup meeting-changes
run_driver --runs 1 --window 5
want_rc 2
want_line '^UNKNOWN: run 1: the unit records 20270102110000 now, not 20270102100000'
# The driver stopped early, so it sent each of the nine it asked to join the leave request.
for id in "${ids[@]:0:9}"; do
  [[ $(sends_to "$leave_text" "$id") == 1 ]] || fail "$id got $(sends_to "$leave_text" "$id") leave requests as the driver stopped, want 1"
  want_line "^NOTE: sent $id \"$leave_text\" as the driver stopped\$"
done

# An agent that reads in the first run and not in the second fails the second: each run reads the
# journal from its own start.
setup agent-reads-first-run
run_driver --runs 2 --window 8
want_rc 1
want_line "^PASS: run 1: ${ids[0]} read a range of 20270102100000 as the reader"
want_line "^PASS: run 2: ${ids[0]} is in the list"
want_line "^FAIL: run 2: ${ids[0]} read no range of 20270102100000 as the reader within 8 s of the join request"
want_line "^PASS: run 2: ${ids[1]} read a range of 20270102100000 as the reader"

# A meeting that ends while the control runs, or between two runs, says nothing of the joins: the
# driver stops as UNKNOWN, not FAIL or REFUSED.
setup meeting-ends-in-control
run_driver --runs 1 --window 2
want_rc 2
want_line '^UNKNOWN: control: the unit records nothing now, not 20270102100000'
[[ $(sends "$join_text") == 0 ]] || fail 'an agent got a join request after the meeting ended'
setup meeting-ends-between-runs
run_driver --runs 2 --window 3
want_rc 2
want_line "^PASS: run 1: ${ids[8]} left the list of agents that listen"
want_line '^UNKNOWN: run 2: the unit records nothing now, not 20270102100000'
[[ $(sends "$join_text") == 10 ]] || fail "run 2 sent join requests after the meeting ended ($(sends "$join_text") sends)"

setup dispatch-refuses
run_driver --runs 1 --window 3
want_rc 2
want_line '^UNKNOWN: .*Dispatch did not send'

# ---- the controls ----

for scenario in probe-join-ignored no-log probe-leave-ignored; do
  setup "$scenario"
  run_driver --runs 1 --window 2
  want_rc 1
  want_line '^FAIL: control: .*the check stops'
  [[ $(sends "$join_text") == 0 ]] || fail 'an agent got a join request after the control failed'
  if [[ $scenario == no-log ]]; then
    # The control stopped after its JOIN, so the test Envoy session sent LEAVE as the driver stopped.
    want_line '^NOTE: the test Envoy session [0-9a-f-]{36} sent LEAVE as the driver stopped$'
    python3 "$FAKE" read | jq -e '[.joins[] | select(.title == "Ghost Wispr test agent" and .left_at == null)] | length == 0' >/dev/null \
      || fail 'the test Envoy session still listens after the driver stopped'
  fi
done

# An error on the Pi's side of the test Envoy session is UNKNOWN, with the error: systemd cannot be
# asked, the unit runs no main process, its main process holds no database open, the database has no
# app_state, and app_state holds no Envoy session of the voice.
db_exec() {
  python3 - "$deploy/ghost-wispr.db" "$1" <<'PY'
import sqlite3
import sys

c = sqlite3.connect(sys.argv[1])
c.execute(sys.argv[2])
c.commit()
PY
}
for probe_error in systemctl-fails no-main-process no-database no-app-state no-voice; do
  setup
  name="probe error: $probe_error"
  case $probe_error in
    systemctl-fails)
      touch "$TEST_LOG/systemctl-fails"
      want='cannot read the main process of ghost-wispr\.service'
      ;;
    no-main-process)
      printf '0\n' >"$TEST_LOG/mainpid"
      want='ghost-wispr\.service runs no main process'
      ;;
    no-database)
      # This test's shell, which holds no database open.
      printf '%s\n' "$$" >"$TEST_LOG/mainpid"
      want='ghost-wispr\.service holds no database open'
      ;;
    no-app-state)
      db_exec 'DROP TABLE app_state'
      want='cannot read app_state in the database of ghost-wispr\.service'
      ;;
    no-voice)
      db_exec "DELETE FROM app_state WHERE key = 'voice_envoy_session_id'"
      want='the unit keeps no Envoy session of its voice \(voice_envoy_session_id\)'
      ;;
  esac
  run_driver --runs 1 --window 2
  rm -f -- "$TEST_LOG/systemctl-fails" "$TEST_LOG/mainpid"
  want_rc 2
  want_line "^UNKNOWN: control: on the Pi, $want\$"
  [[ $(sends "$join_text") == 0 ]] || fail 'an agent got a join request'
done

# The control session joins or reads from the second read of the list or the journal after its
# request, and each of those reads answers after the window has ended (slow_read), so a driver that
# reads until the window ends reads once and misses it; one that reads again after the window sees it.
for scenario in control-joins control-reads; do
  setup "$scenario"
  run_driver --runs 1 --window 2
  want_rc 1
  want_line "^FAIL: negative control: $control"
  [[ $(sends "$join_text") == 1 ]] || fail "the agents got join requests after the negative control failed ($(sends "$join_text") sends)"
done

# A journal whose read shows nothing after the control's LEAVE: the driver's marker read is not in
# it, so the log's lack of a read by the control session says nothing.
setup journal-blind
run_driver --runs 1 --window 2
want_rc 2
want_line "^UNKNOWN: negative control: the unit's journal since the join request shows no read by the driver's marker "
[[ $(sends "$join_text") == 1 ]] || fail "the agents got join requests after the negative control could not read the journal ($(sends "$join_text") sends)"

setup journal-fails
run_driver --runs 1 --window 2
want_rc 2
want_line "^UNKNOWN: .*journal"

# A control session in the list fails the negative control also when the journal's read shows
# nothing of its window: the list needs no marker.
setup control-joins journal-blind
run_driver --runs 1 --window 3
want_rc 1
want_line "^FAIL: negative control: $control, which lacks the skill, was in the list"
no_line '^UNKNOWN: '

# ---- the preconditions ----

for scenario in agent-no-host agent-other-host agent-no-skill agent-before-pin pin-not-moved unit-older no-route \
  control-no-host control-other-host; do
  setup "$scenario"
  run_driver --runs 1 --window 2
  want_rc 1
  want_line '^FAIL: precondition: '
  want_line '^REFUSED: .*precondition'
  [[ $(sends "$join_text") == 0 ]] || fail 'an agent got a join request'
  python3 "$FAKE" read | jq -e '[.joins[] | select(.title == "Ghost Wispr test agent")] | length == 0' >/dev/null \
    || fail 'the test Envoy session joined'
done
setup agent-no-host
run_driver --runs 1 --window 2
want_line "^FAIL: precondition: ${ids[0]} prints no GHOST_WISPR_HOST"
setup agent-other-host
run_driver --runs 1 --window 2
want_line "^FAIL: precondition: ${ids[8]} prints GHOST_WISPR_HOST https://other\\.example-tailnet\\.ts\\.net, not https://ghost-wispr\\.example-tailnet\\.ts\\.net"
setup agent-no-skill
run_driver --runs 1 --window 2
want_line "^FAIL: precondition: ${ids[5]} does not list the ghost-wispr skill in omp skill list"
setup agent-before-pin
run_driver --runs 1 --window 2
want_line "^FAIL: precondition: ${ids[4]} started .* before the catalog pin moved"
setup pin-not-moved
run_driver --runs 1 --window 2
want_line '^FAIL: precondition: the catalog example-org/example-catalog pins ghost-wispr at b{40}, not a{40}'
setup unit-older
run_driver --runs 1 --window 2
want_line "^FAIL: precondition: the unit runs $other_rev, which does not hold the driver revision $driver_rev"
setup no-route
run_driver --runs 1 --window 2
want_line '^FAIL: precondition: GET /api/sessions/20270102100000/joined-agents answered 404'
# A control session that cannot reach the unit would pass the negative control for that reason, not
# for the skill it lacks.
setup control-no-host
run_driver --runs 1 --window 2
want_line "^FAIL: precondition: the control session $control prints no GHOST_WISPR_HOST\$"
setup control-other-host
run_driver --runs 1 --window 2
want_line "^FAIL: precondition: the control session $control prints GHOST_WISPR_HOST https://other\\.example-tailnet\\.ts\\.net, not https://ghost-wispr\\.example-tailnet\\.ts\\.net"

for scenario in no-recording test-session control-has-skill reviewer reviewer-role agent-unlisted not-live no-delivery \
  already-joined; do
  setup "$scenario"
  run_driver --runs 1 --window 2
  want_rc 1
  want_line '^REFUSED: '
  [[ $(sends "$join_text") == 0 ]] || fail 'an agent got a join request'
  case $scenario in
    # A reviewer by a role, not by its title.
    reviewer-role) want_line "^REFUSED: agent session ${ids[6]} is a reviewer " ;;
    agent-unlisted) want_line "^REFUSED: agent session ${ids[3]} is not in Dispatch's list of agent sessions\$" ;;
  esac
done

setup unit-unknown
run_driver --runs 1 --window 2
want_rc 2
want_line '^UNKNOWN: .*git fetch'

setup dispatch-list-fails
run_driver --runs 1 --window 2
want_rc 2
want_line "^UNKNOWN: .*Dispatch's list of agent sessions"

setup gh-fails
run_driver --runs 1 --window 2
want_rc 2
want_line '^UNKNOWN: .*catalog'

# A driver checkout with a change to the driver is not the driver revision.
name='changed driver'
setup
printf '\n# a change\n' >>"$repo/deploy/pi/accept-agent-join.sh"
run_driver --runs 1 --window 2
git -C "$repo" checkout -q -- deploy/pi/accept-agent-join.sh
want_rc 2
want_line '^UNKNOWN: .*driver revision'

# ---- tell_agent ----

# tell_agent runs with no person: on a unit that records nothing, with capture off, the driver puts
# the microphone and the speaker on the Pi's ALSA loopback, resumes capture, plays a filler clip
# until the unit opens an ordinary session on it, plays its synthesized request into the loopback,
# and puts the unit back after: capture paused, .env byte for byte and the saved capture state as
# found, the unit restarted and paused, and the sessions it started deleted with their Drive folders,
# and no other.

# run_tell ARGS...: the driver in tell_agent mode for the first agent session, with the fake speech
# synthesizer and a filler clip each second; no input, as no person is there. The scratch of the
# driver and the Pi's side, and a saved .env that a run keeps, go under $work.
run_tell() {
  rc=0
  mkdir -p -- "$work/tmp"
  TMPDIR="$work/tmp" PATH="$bin:$PATH" GHOST_WISPR_PI_ENV="$repo/deploy/pi/test-pi.env" GHOST_WISPR_TAILSCALE_SOCKET="$TEST_SOCKET" \
    GHOST_WISPR_JOIN_POLL_S=0.1 GHOST_WISPR_JOIN_TTS="$bin/tts --stdout" GHOST_WISPR_JOIN_FILLER_S=1 \
    GHOST_WISPR_JOIN_OPEN_S="${tell_open_s:-300}" \
    timeout 600 bash "$repo/deploy/pi/accept-agent-join.sh" --tell-agent "${ids[0]}" "$@" >"$work/out" 2>&1 </dev/null || rc=$?
}
tell_open_s=
# fake [-c] JQ: the fake's state through the jq filter JQ.
fake() { python3 "$FAKE" read | jq -r "$@"; }
# new_session: the session the run started (the fake's record of each resume), in new.
new_session() {
  new=$(fake '.created | map(.id) | join(" ")')
  [[ $new =~ ^[0-9]{14}$ ]] || fail "the run started not one session but: ${new:-none}"
}
# saved_capture: the capture state the unit saved (capture_paused in its database), or missing.
saved_capture() {
  python3 - "$deploy/ghost-wispr.db" <<'PY'
import sqlite3
import sys

row = sqlite3.connect(sys.argv[1]).execute("SELECT value FROM app_state WHERE key = 'capture_paused'").fetchone()
print("missing" if row is None else row[0])
PY
}
# unit_put_back [SAVED]: .env is byte for byte as before, in its mode; the unit was restarted on the
# loopback and then stopped and started on the .env as before, with the capture state SAVED (1 unless
# given) saved again, and its capture is off with no session; the session the run started is gone,
# and the earlier one is still listed.
unit_put_back() {
  cmp -s -- "$work/env.before" "$deploy/.env" || fail ".env is not as before: $(diff -- "$work/env.before" "$deploy/.env" | tr '\n' ' ')"
  [[ $(stat -c %a -- "$deploy/.env") == 600 ]] || fail ".env has the mode $(stat -c %a -- "$deploy/.env"), not 600"
  [[ $(fake '.systemctl | join(" ")') == 'restart stop start' ]] || fail "the unit was asked to $(fake '.systemctl | join(", ")')"
  [[ $(fake '.unit_runs[0].env | [.GHOST_WISPR_MIC_DEVICE, .GHOST_WISPR_SPEAKER_DEVICE, .GHOST_WISPR_DEEPGRAM_API_KEY] | join(" ")') \
    == 'Loopback plughw:CARD=Loopback,DEV=0,SUBDEV=1 test-key' ]] || fail "the run's unit ran with $(fake -c '.unit_runs[0].env')"
  [[ $(fake '.unit_runs[1].env | [.GHOST_WISPR_MIC_DEVICE, .GHOST_WISPR_SPEAKER_DEVICE] | join(" ")') == 'USB plughw:CARD=USB,DEV=0' ]] \
    || fail "the unit runs again with $(fake -c '.unit_runs[1].env')"
  [[ -z $(fake '.meeting') ]] || fail "the unit still records $(fake '.meeting')"
  [[ $(saved_capture) == "${1:-1}" ]] || fail "the unit saved the capture state $(saved_capture), want ${1:-1}"
  [[ $(fake '.capture') != capturing ]] || fail 'the unit captures after the run'
  [[ $(fake '.sessions | map(.id) | join(" ")') == 20270102100000 ]] || fail "the unit lists $(fake '.sessions | map(.id) | join(" ")')"
  [[ $(fake '.drive_deleted | index("folder-kept") // "none"') == none ]] || fail "the run deleted the Drive folder of the earlier session"
}
# changed_nothing: the run stopped before any change on the Pi.
changed_nothing() {
  no_line '^(PASS|FAIL): loopback'
  cmp -s -- "$work/env.before" "$deploy/.env" || fail 'the run changed .env'
  [[ -z $(fake '.systemctl | join(" ")') ]] || fail "the unit was asked to $(fake '.systemctl | join(", ")')"
  [[ ! -e $TEST_LOG/aplay ]] || fail 'the loopback played a clip'
  [[ $(fake '[.requests[] | select(startswith("GET ") | not)] | length') == 0 ]] || fail "the run sent $(fake -c '[.requests[] | select(startswith("GET ") | not)]')"
  [[ $(fake '.sends | length') == 0 ]] || fail 'the run sent an agent a request'
}
# resumes: the POST /api/resume requests the run sent, one a line.
resumes() { fake '.requests[] | select(startswith("POST /api/resume"))'; }

# A run with no person passes. A driver that passes stops waiting once the agent is listed, so the
# window of 60 s costs only a slow machine's time.
name='tell_agent, no person'
setup idle drive tell-slow
run_tell --window 60
want_rc 0
new_session
want_line "^REVISIONS: driver $driver_rev unit $release_rev\$"
want_line '^MODE: loopback'
no_line '^PERSON: '
# Counts and times, never the clip's words.
no_line 'Whisper, ask'
want_line "^PASS: loopback: the unit runs with its microphone and speaker on the ALSA loopback, and it records $new, which it opened on the filler after a plain POST /api/resume\$"
want_line "^PASS: tell_agent: played the request to ${ids[0]} into the loopback"
want_line "^PASS: tell_agent: ${ids[0]} is in the list of agents that listen to $new, [0-9]+ s after the request played\$"
want_line "^PASS: tell_agent: ${ids[0]} left the list of agents that listen, [0-9]+ s after the leave request\$"
want_line '^NOTE: loopback: played the filler clip [1-9][0-9]* times'
want_line "^PASS: loopback: cleanup: capture paused \(POST /api/pause\), which ends $new\$"
want_line "^PASS: loopback: cleanup: deleted session $new on the unit\$"
want_line "^PASS: loopback: cleanup: deleted the Drive folder folder-$new of session $new with the Pi's own Google identity\$"
want_line '^PASS: loopback: cleanup: .env is byte for byte as before \(cmp\)'
want_line '^PASS: loopback: cleanup: the saved capture state is 1 again \(capture_paused in .*ghost-wispr\.db\)$'
want_line '^PASS: loopback: cleanup: /api/status reads paused after the restart$'
want_line "^RESULT: PASS \(driver $driver_rev, unit $release_rev\)\$"
unit_put_back
[[ $(fake '.created[0].test_session') == false ]] || fail 'the run started a test session, not an ordinary one'
[[ $(resumes) == 'POST /api/resume' ]] || fail "the run sent $(resumes | tr '\n' ' ')"
[[ $(fake '.deleted | join(" ")') == "$new" && $(fake '.drive_deleted | join(" ")') == "folder-$new" ]] \
  || fail "the run deleted the sessions $(fake '.deleted | join(" ")') and the folders $(fake '.drive_deleted | join(" ")')"
# The request says the name as the wake matcher hears it, once, after the filler opened the session.
[[ $(grep -c 'Whisper' "$TEST_LOG/aplay") == 1 && $(grep -Fxc 'Whisper, ask test agent 0 to join this meeting' "$TEST_LOG/aplay") == 1 ]] \
  || fail "the loopback played $(grep -c 'Whisper' "$TEST_LOG/aplay") clips that say Whisper, want the request once"
(($(grep -vc 'Whisper' "$TEST_LOG/aplay") >= 1)) || fail 'the loopback played no filler clip'
[[ $(head -n 1 "$TEST_LOG/aplay") != *Whisper* ]] || fail 'the loopback played the request before the filler opened a session'
[[ $(sends "$join_text") == 0 && $(sends_to "$leave_text" "${ids[0]}") == 1 ]] \
  || fail 'tell_agent sent a join request, or not one leave request'

# A run that starts while the unit records a meeting stops as UNKNOWN before any change.
name='tell_agent, a meeting records'
setup
run_tell --window 2
want_rc 2
want_line '^UNKNOWN: tell_agent: on the Pi, the unit records 20270102100000: .*; the driver changed nothing$'
changed_nothing

# Capture on with no session, the ALSA loopback not loaded, a Pi with no aplay, and a saved capture
# state on which a restart records: each stops the run as UNKNOWN before any change.
name='tell_agent, capture on'
setup idle capturing
run_tell --window 2
want_rc 2
want_line '^UNKNOWN: tell_agent: on the Pi, capture is capturing, not paused or listening: the run starts only while capture is off; the driver changed nothing$'
changed_nothing

name='tell_agent, no loopback'
setup idle no-loopback
run_tell --window 2
want_rc 2
want_line '^UNKNOWN: tell_agent: on the Pi, the ALSA loopback is not loaded: run sudo modprobe snd-aloop \(docs/pi-setup.md, "Inject speech for acceptance"\); the driver changed nothing$'
changed_nothing

name='tell_agent, no aplay'
setup idle
# The Pi's PATH: each program the fakes and this machine give, the first of each name, but aplay.
rm -rf -- "$work/pi-path"
mkdir -p -- "$work/pi-path"
python3 - "$work/pi-path" "$pibin:$bin:$PATH" <<'PY'
import os
import sys

out = sys.argv[1]
for d in sys.argv[2].split(":"):
    if not os.path.isdir(d):
        continue
    for n in sorted(os.listdir(d)):
        p = os.path.join(d, n)
        if n != "aplay" and not os.path.lexists(os.path.join(out, n)) and os.path.isfile(p) and os.access(p, os.X_OK):
            os.symlink(p, os.path.join(out, n))
PY
[[ ! -e $work/pi-path/aplay && $(readlink -- "$work/pi-path/curl") == "$pibin/curl" ]] || fail 'the Pi PATH without aplay is not as built'
export TEST_PI_PATH=$work/pi-path
run_tell --window 2
unset TEST_PI_PATH
want_rc 2
want_line '^UNKNOWN: tell_agent: on the Pi, the Pi has no aplay; the driver changed nothing$'
changed_nothing

name='tell_agent, saved capture state records'
setup idle saved-recording
run_tell --window 2
want_rc 2
want_line '^UNKNOWN: tell_agent: on the Pi, the saved capture state is 0, not 1 or 2: a restart would resume recording, so the run could not end paused; the driver changed nothing$'
changed_nothing
[[ $(saved_capture) == 0 ]] || fail "the run changed the saved capture state to $(saved_capture)"

# The paused listener is capture off too: the run passes, and puts the saved state 2 back, though
# the pause saved 1.
name='tell_agent, listening'
setup idle listening
run_tell --window 60
want_rc 0
new_session
want_line '^PASS: loopback: cleanup: the saved capture state is 2 again \(capture_paused in .*\)$'
want_line '^PASS: loopback: cleanup: /api/status reads paused after the restart$'
want_line '^RESULT: PASS'
unit_put_back 2
[[ $(fake '.capture') == listening ]] || fail "the unit's capture is $(fake '.capture') after the run, want listening"

# A session the unit discarded as short is never synced, so no Drive folder is a NOTE.
name='tell_agent, discarded session'
setup idle drive discarded
run_tell --window 60
want_rc 0
new_session
want_line "^NOTE: loopback: cleanup: session $new is a session the unit discarded as short, which the unit never syncs to Drive, so the run deleted no Drive folder\$"
no_line '^FAIL'
want_line '^RESULT: PASS'
[[ $(fake '.deleted | join(" ")') == "$new" && -z $(fake '.drive_deleted | join(" ")') ]] \
  || fail "the run deleted the sessions $(fake '.deleted | join(" ")') and the folders $(fake '.drive_deleted | join(" ")')"
unit_put_back

# The unit turns capture on, but opens no session on the filler: a FAIL once the open wait ends, and
# the cleanup pauses capture, though no session records, so that the restart reads paused.
name='tell_agent, no session opens'
setup idle no-session-opens
tell_open_s=20
run_tell --window 2
tell_open_s=''
want_rc 1
want_line '^FAIL: tell_agent: on the Pi, the unit opened no recorder session within 20 s of the run playing the filler into the loopback$'
no_line '^PASS: loopback: the unit runs'
want_line '^PASS: loopback: cleanup: capture paused \(POST /api/pause\)$'
want_line '^PASS: loopback: cleanup: the saved capture state is 1 again '
want_line '^PASS: loopback: cleanup: /api/status reads paused after the restart$'
[[ -z $(fake '.created | map(.id) | join(" ")') ]] || fail "the unit opened $(fake '.created | map(.id) | join(" ")')"
[[ $(resumes) == 'POST /api/resume' ]] || fail "the run sent $(resumes | tr '\n' ' ')"
# The filler played again as the run waited, and the request never.
(($(grep -vc 'Whisper' "$TEST_LOG/aplay") >= 2)) || fail "the loopback played the filler $(grep -vc 'Whisper' "$TEST_LOG/aplay") times, want it again as the run waited"
! grep -q 'Whisper' "$TEST_LOG/aplay" || fail 'the loopback played the request with no session'
[[ $(sends "$join_text") == 0 && $(sends "$leave_text") == 0 ]] || fail 'the run sent an agent a request'
unit_put_back

# A pause the unit refuses is a FAIL; the saved capture state written back while the unit is stopped
# still has it start paused.
name='tell_agent, the pause refused'
setup idle no-session-opens pause-refused
tell_open_s=5
run_tell --window 2
tell_open_s=''
want_rc 1
want_line '^FAIL: tell_agent: on the Pi, the unit opened no recorder session within 5 s'
want_line '^FAIL: loopback: cleanup: POST /api/pause failed; the saved capture state written back below still makes the next start paused$'
want_line '^PASS: loopback: cleanup: the saved capture state is 1 again '
want_line '^PASS: loopback: cleanup: /api/status reads paused after the restart$'
unit_put_back

# The meeting voice off after the restart: a build without its engine is UNKNOWN, any other reason a
# FAIL that names it; neither resumes capture.
name='tell_agent, voice not in this build'
setup idle voice-not-built
run_tell --window 2
want_rc 2
want_line '^UNKNOWN: tell_agent: on the Pi, this build refuses the voice: voice.engine "piper" is not in this build; use "gptlive" or "dgagent"$'
want_line '^PASS: loopback: cleanup: /api/status reads paused after the restart$'
[[ -z $(resumes) ]] || fail 'the run resumed capture with the voice off'
unit_put_back

name='tell_agent, voice off'
setup idle voice-off
run_tell --window 2
want_rc 1
want_line '^FAIL: tell_agent: on the Pi, the meeting voice is off: no OpenAI API key$'
want_line '^PASS: loopback: cleanup: /api/status reads paused after the restart$'
[[ -z $(resumes) ]] || fail 'the run resumed capture with the voice off'
unit_put_back

# A unit that starts capturing after the cleanup's restart, whatever it saved: a FAIL that shows it.
name='tell_agent, not paused after the restart'
setup idle second-start-capturing
run_tell --window 60
want_rc 1
new_session
want_line '^PASS: loopback: cleanup: the saved capture state is 1 again '
want_line '^FAIL: loopback: cleanup: /api/status does not read paused after the restart: .*"capture_state":"capturing"'
want_line '^RESULT: FAIL'

# A unit that runs on the loopback's microphone after the cleanup's restart: that is the one FAIL.
name='tell_agent, still on the loopback'
setup idle restart-keeps-env
run_tell --window 60
want_rc 1
new_session
want_line '^FAIL: loopback: cleanup: ghost-wispr.service still runs with GHOST_WISPR_MIC_DEVICE=Loopback, which the saved .env does not set$'
[[ $(grep -c '^FAIL' "$work/out") == 1 ]] || fail "the run printed $(grep -c '^FAIL' "$work/out") FAIL lines, want the microphone's alone"
want_line '^PASS: loopback: cleanup: /api/status reads paused after the restart$'
want_line '^RESULT: FAIL'

# A run whose trap cannot put .env back fails.
name='tell_agent, .env not put back'
setup idle restore-fails
run_tell --window 60
want_rc 1
new_session
want_line "^PASS: tell_agent: ${ids[0]} is in the list of agents that listen to $new"
want_line "^FAIL: loopback: cleanup: cannot put the saved copy back as $deploy/.env; put back /.+ by hand, then run systemctl --user restart ghost-wispr.service\$"
want_line '^RESULT: FAIL'
[[ $(fake '.deleted | join(" ")') == "$new" ]] || fail "the run deleted the sessions $(fake '.deleted | join(" ")')"

# A run that leaves a session behind fails.
name='tell_agent, a session left'
setup idle delete-refused
run_tell --window 60
want_rc 1
new_session
want_line "^FAIL: loopback: cleanup: DELETE /api/sessions/$new answered 500"
want_line "^FAIL: loopback: cleanup: the unit still lists the sessions $new the run started"
want_line '^RESULT: FAIL'
[[ $(fake '.sessions | map(.id) | join(" ")') == "20270102100000 $new" ]] || fail "the unit lists $(fake '.sessions | map(.id) | join(" ")')"
cmp -s -- "$work/env.before" "$deploy/.env" || fail '.env is not as before'

# Nobody joins: a FAIL, and the unit is put back all the same.
name='tell_agent, nobody joins'
setup idle tell-ignored
run_tell --window 2
want_rc 1
new_session
want_line "^FAIL: tell_agent: ${ids[0]} is not in the list of agents that listen to $new within 2 s of the request\$"
want_line "^NOTE: sent ${ids[0]} \"$leave_text\" as the driver stopped\$"
unit_put_back

# An agent in the new meeting's list before the request: the list cannot show the request.
name='tell_agent, listed before the request'
setup idle tell-early
run_tell --window 2
want_rc 2
new_session
want_line "^UNKNOWN: tell_agent: ${ids[0]} is in the list of agents that listen to $new before the driver played its request"
[[ $(cat -- "$TEST_LOG/aplay" 2>/dev/null | grep -c 'Whisper') == 0 ]] || fail 'the loopback played the request'
[[ $(sends "$leave_text") == 0 ]] || fail 'tell_agent sent a leave request to an agent it did not ask'
unit_put_back

# A driver stopped by a signal has the Pi's side put the unit back; so does a driver that is killed,
# whose end the Pi's side reads as the end of its input.
name='tell_agent, interrupted'
setup idle tell-ignored
rc=0
mkdir -p -- "$work/tmp"
TMPDIR="$work/tmp" PATH="$bin:$PATH" GHOST_WISPR_PI_ENV="$repo/deploy/pi/test-pi.env" GHOST_WISPR_TAILSCALE_SOCKET="$TEST_SOCKET" \
  GHOST_WISPR_JOIN_POLL_S=0.1 GHOST_WISPR_JOIN_TTS="$bin/tts --stdout" GHOST_WISPR_JOIN_FILLER_S=1 \
  bash "$repo/deploy/pi/accept-agent-join.sh" --tell-agent "${ids[0]}" --window 300 >"$work/out" 2>&1 </dev/null &
pid=$!
for _ in $(seq 1200); do
  grep -q 'Whisper' "$TEST_LOG/aplay" 2>/dev/null && break
  sleep 0.1
done
grep -q 'Whisper' "$TEST_LOG/aplay" 2>/dev/null || fail 'the loopback played no request within 120 s'
kill -TERM "$pid"
wait "$pid" || rc=$?
want_rc 130
new_session
want_line '^PASS: loopback: cleanup: .env is byte for byte as before \(cmp\)'
unit_put_back
[[ $(fake '.deleted | join(" ")') == "$new" ]] || fail "the run deleted the sessions $(fake '.deleted | join(" ")')"

name='tell_agent, the driver killed'
setup idle tell-ignored
mkdir -p -- "$work/tmp"
TMPDIR="$work/tmp" PATH="$bin:$PATH" GHOST_WISPR_PI_ENV="$repo/deploy/pi/test-pi.env" GHOST_WISPR_TAILSCALE_SOCKET="$TEST_SOCKET" \
  GHOST_WISPR_JOIN_POLL_S=0.1 GHOST_WISPR_JOIN_TTS="$bin/tts --stdout" GHOST_WISPR_JOIN_FILLER_S=1 \
  bash "$repo/deploy/pi/accept-agent-join.sh" --tell-agent "${ids[0]}" --window 300 >"$work/out" 2>&1 </dev/null &
pid=$!
for _ in $(seq 1200); do
  grep -q 'Whisper' "$TEST_LOG/aplay" 2>/dev/null && break
  sleep 0.1
done
grep -q 'Whisper' "$TEST_LOG/aplay" 2>/dev/null || fail 'the loopback played no request within 120 s'
kill -KILL "$pid"
wait "$pid" || :
for _ in $(seq 1200); do
  # The second start of the unit is recorded once its process runs.
  [[ $(fake '.unit_runs | length') == 2 && -z $(fake '.meeting') ]] && cmp -s -- "$work/env.before" "$deploy/.env" && break
  sleep 0.1
done
new_session
unit_put_back
[[ $(fake '.deleted | join(" ")') == "$new" ]] || fail "the run deleted the sessions $(fake '.deleted | join(" ")')"

# A missing speech synthesizer: the driver refuses before it reaches the Pi.
name='tell_agent, no speech synthesizer'
setup idle
: >"$TEST_LOG/tailscale"
rc=0
PATH="$bin:$PATH" GHOST_WISPR_PI_ENV="$repo/deploy/pi/test-pi.env" GHOST_WISPR_TAILSCALE_SOCKET="$TEST_SOCKET" \
  GHOST_WISPR_JOIN_TTS='no-such-speech-command --stdout' \
  timeout 600 bash "$repo/deploy/pi/accept-agent-join.sh" --tell-agent "${ids[0]}" >"$work/out" 2>&1 </dev/null || rc=$?
want_rc 1
want_line '^REFUSED: missing required command: no-such-speech-command$'
[[ ! -s $TEST_LOG/tailscale ]] || fail 'it reached the Pi with no speech synthesizer'

name='done'
printf 'accept agent join test passed: usage, the agents file, a passing check of 2 runs, the runs'"'"' judgements, both controls, the preconditions, a changed driver and tell_agent on the loopback\n'
