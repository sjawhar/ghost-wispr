"""The fake Pi and Dispatch of accept_followup_test.sh, one program chosen by its first argument:
curl (Ghost Wispr's API with its meetings and sessions), ssh (runs the command it is given here,
with /opt/ghost-wispr moved to the fake's own directory and the database the fake plants),
aplay (the loopback and the two recordings), sudo (journalctl's lines of the unit) and dispatch
(dispatch api, GET routes only).

The fake follows the run as the Pi and its follow-up would: the recording opens the meeting,
whose notes come once its session ends; Ghost Wispr's follow-up has then written what the round 1
fixture (evidence-round1.json) holds. The second read of the absent person's ask, in that phase,
finds it answered, as the person's answer would be, and the follow-up has written what the round
2 or the control fixture holds; the second read of the contact's ask after that finds it answered,
and the follow-up has written what the contact or the contact control fixture holds. A session
merged into the meeting makes the next notes version, after which it has written what the round 3
fixture holds. FAKE_SCENARIO, a comma-separated list, names the faults to plant in what the
follow-up wrote.
"""

import copy
import fcntl
import json
import os
import subprocess
import sys
import time
import urllib.parse

STATE_DIR = os.environ["FAKE_STATE"]
DATA = os.environ["FAKE_DATA"]
ROOT = os.environ["FAKE_ROOT"]
SCENARIO = set(filter(None, os.environ.get("FAKE_SCENARIO", "").split(",")))

MEETING = "meeting-20261222T140005Z"
FIRST = "20261222140001"
SECOND = "20261222153002"
MERGED = "20261222140001-merged"
ABSENT_ASK = "a5c1e000-0000-4000-8000-000000000001"
CONTACT_ASK = "a5c1e000-0000-4000-8000-000000000002"
ORGANIZER_ASK = "a5c1e000-0000-4000-8000-000000000003"
# The ask whose second read in a phase finds it answered, and the phase the answer leads to.
ANSWERS = {"p1": (ABSENT_ASK, "p2"), "p2": (CONTACT_ASK, "pc")}
DECISIONS = "c0e1d000-0000-4000-8000-000000000001"
LOOPBACK = "plughw:CARD=Loopback,DEV=1"
NESTED = ("spec", "comments", "asks", "events")
# A child of the meeting's issue from before the meeting, which the driver must leave out; and one
# made during the run whose read fails (scenario unread-child).
OLD_CHILD = {"key": "SANDBOX-30", "title": "Paint the loading bay lines", "status": "done", "parent": "SANDBOX-1",
             "assignee": None, "route": None, "due_date": None, "created_at": "2026-12-10T08:00:00.000000Z",
             "created_by": {"kind": "user", "id": "priya.nandakumar@example.com"}}
UNREAD_CHILD = {"key": "SANDBOX-99", "title": "Renew the forklift lease", "status": "backlog", "parent": "SANDBOX-1",
                "assignee": None, "route": None, "due_date": None, "created_at": "2026-12-22T15:03:06.000000Z",
                "created_by": {"kind": "session", "id": "01b2c3d4-5e6f-7a8b-9c0d-0000000f0011"}}


def unexpected(message):
    with open(os.path.join(STATE_DIR, "unexpected.log"), "a") as log:
        log.write(message + "\n")


def fixture(name):
    with open(os.path.join(DATA, "evidence-%s.json" % name)) as f:
        return json.load(f)


class State:
    """The fake's state, read and written under a lock: the driver's requests and the playing
    recording change it from two processes at once."""

    def __enter__(self):
        self.lock = open(os.path.join(STATE_DIR, "lock"), "w")
        fcntl.flock(self.lock, fcntl.LOCK_EX)
        path = os.path.join(STATE_DIR, "state.json")
        if os.path.exists(path):
            with open(path) as f:
                self.data = json.load(f)
        else:
            self.data = {"phase": "p1" if "meeting-form" in SCENARIO else "idle", "active": "", "status_seen": False,
                         "open_seen": False, "meeting_reads": 0, "answer_reads": {}}
        return self.data

    def __exit__(self, *exc):
        path = os.path.join(STATE_DIR, "state.json")
        with open(path + ".new", "w") as f:
            json.dump(self.data, f)
        os.replace(path + ".new", path)
        fcntl.flock(self.lock, fcntl.LOCK_UN)
        self.lock.close()


# ---- what the follow-up wrote, by phase ----


def issue_naming(world, key, title, owner, created_at):
    """An issue the follow-up files, as SANDBOX-42 is filed, for another item and owner."""
    issue = copy.deepcopy(world["issues"]["SANDBOX-42"])
    issue.update({"key": key, "title": title, "due_date": None, "created_at": created_at, "events": []})
    issue["spec"] = issue["spec"].replace("Write the dock safety checklist", title).replace("Owner: Robin", "Owner: " + owner)
    return issue


def follow_up_row(world, row_id, item_id, key):
    row = copy.deepcopy(world["db"]["follow_ups"][0])
    row.update({"id": row_id, "item_id": item_id, "dispatch_id": key})
    return row


def control_round3():
    """Round 3's world after the controls: the absent person and the contact said "Not mine", so
    nothing of theirs was filed."""
    world, control = fixture("round3"), fixture("contact-control")
    refused = (5, 7)
    asks = (ABSENT_ASK, CONTACT_ASK)
    filed = {row["dispatch_id"] for row in world["db"]["follow_ups"] if row["item_id"] in refused and row["kind"] == "issue"}
    for key in filed:
        del world["issues"][key]
        world["children"].remove(key)
    answered = {row["id"]: row for row in control["db"]["follow_ups"] if row["item_id"] in refused}
    world["db"]["follow_ups"] = [answered.get(row["id"], row) for row in world["db"]["follow_ups"] if row["dispatch_id"] not in filed]
    for index, item in enumerate(world["db"]["items"]):
        if item["id"] in refused:
            world["db"]["items"][index] = dict(next(i for i in control["db"]["items"] if i["id"] == item["id"]), generation=item["generation"])
    for ask in asks:
        world["asks"][ask] = control["asks"][ask]
    world["issues"]["SANDBOX-1"]["asks"] = [control["asks"][a["id"]] if a["id"] in asks else a for a in world["issues"]["SANDBOX-1"]["asks"]]
    return world


def world_of(phase):
    control = "control" in SCENARIO
    if phase == "p2":
        world = fixture("control" if control else "round2")
    elif phase in ("pc", "merged"):
        world = fixture("contact-control" if control else "contact")
    elif phase == "p3":
        world = control_round3() if control else fixture("round3")
    else:
        world = fixture("round1")
    if phase in ("idle", "recording", "recorded"):
        world["db"]["follow_ups"] = []
        world["db"]["runs"] = []
    issues = world["issues"]
    after_contact = phase in ("pc", "merged", "p3")
    if "on-request-dup" in SCENARIO:
        issues["SANDBOX-45"] = issue_naming(world, "SANDBOX-45", "Order two spare chargers for the dock robots", "Priya",
                                            "2026-12-22T14:37:07.000000Z")
        world["children"].append("SANDBOX-45")
    if "assignee" in SCENARIO:
        issues["SANDBOX-42"]["assignee"] = "robin.okafor@example.com"
    if "two-organizer-asks" in SCENARIO:
        ask = copy.deepcopy(next(a for a in issues["SANDBOX-1"]["asks"] if a["id"] == ORGANIZER_ASK))
        ask["id"] = "a5c1e000-0000-4000-8000-00000000000f"
        issues["SANDBOX-1"]["asks"].append(ask)
    for comment in [c for c in issues["SANDBOX-1"]["comments"] if c["id"] == DECISIONS] + [world["comments"][DECISIONS]]:
        if "decision-extra-words" in SCENARIO:
            comment["body"] = comment["body"].replace("\n\nThe meeting", "\nRobin will brief the night shift on it.\n\nThe meeting")
        if "other-actor" in SCENARIO:
            comment["author"] = {"kind": "user", "id": "priya.nandakumar@example.com"}
    if "late-write" in SCENARIO:
        for row in world["db"]["follow_ups"]:
            if row["id"] == 7:
                row["written_at"] = "2026-12-22T14:55:30.000000000Z"
    if "absent-issue-after-not-mine" in SCENARIO and phase in ("p2", "pc", "merged", "p3"):
        issues["SANDBOX-47"] = issue_naming(world, "SANDBOX-47", "Renew the forklift lease", "Lena", "2026-12-22T15:03:06.000000Z")
        world["children"].append("SANDBOX-47")
        world["db"]["follow_ups"].append(follow_up_row(world, 22, 5, "SANDBOX-47"))
    if "contact-duplicate" in SCENARIO and after_contact:
        issues["SANDBOX-51"] = dict(copy.deepcopy(issues["SANDBOX-50"]), key="SANDBOX-51", created_at="2026-12-22T15:21:06.000000Z", events=[])
        world["children"].append("SANDBOX-51")
    if "contact-issue-after-not-mine" in SCENARIO and after_contact:
        issues["SANDBOX-51"] = issue_naming(world, "SANDBOX-51", "Send the revised pallet quote", "Tomas", "2026-12-22T15:21:06.000000Z")
        world["children"].append("SANDBOX-51")
        world["db"]["follow_ups"].append(follow_up_row(world, 23, 7, "SANDBOX-51"))
    if "unread-child" in SCENARIO and phase in ("p2", "pc", "merged", "p3"):
        world["children"].append(UNREAD_CHILD["key"])
    if "duplicate-after-new-version" in SCENARIO and phase == "p3":
        issues["SANDBOX-46"] = dict(copy.deepcopy(issues["SANDBOX-42"]), key="SANDBOX-46",
                                    created_at="2026-12-22T15:41:05.000000Z", events=[])
        world["children"].append("SANDBOX-46")
    if "no-journal" in SCENARIO:
        world["journal"] = []
    return world


def meeting_json(state, world):
    phase = state["phase"]
    meeting = copy.deepcopy(world["meeting"])
    if phase in ("recording", "recorded"):
        meeting.update({"generation": 0, "notes_version": 0, "notes_status": "", "notes": None, "session_ids": [FIRST]})
        meeting.pop("end_at")
        if phase == "recorded":
            meeting["end_at"] = "2026-12-22T14:22:40Z"
            meeting["notes_status"] = "pending"
    elif phase == "merged":
        meeting.update({"generation": 1, "notes_version": 2, "notes_status": "pending", "notes": None, "session_ids": [MERGED]})
    return meeting


def advance(state):
    """The read after the one that found the notes owed makes them."""
    if state["phase"] in ("recorded", "merged"):
        state["meeting_reads"] += 1
        if state["meeting_reads"] >= 2:
            state["phase"] = "p1" if state["phase"] == "recorded" else "p3"
            state["meeting_reads"] = 0


# ---- curl ----


def curl(args):
    method, data, output, write_out, fail, url = "GET", None, None, "", False, ""
    i = 0
    while i < len(args):
        a = args[i]
        if a in ("--silent", "--show-error"):
            i += 1
        elif a == "--fail":
            fail = True
            i += 1
        elif a == "--request":
            method = args[i + 1]
            i += 2
        elif a == "--data":
            data = args[i + 1]
            i += 2
        elif a == "--output":
            output = args[i + 1]
            i += 2
        elif a == "--write-out":
            write_out = args[i + 1]
            i += 2
        elif a in ("--max-time", "--header"):
            i += 2
        elif a.startswith("-"):
            unexpected("curl: an unexpected option: " + a)
            i += 1
        else:
            url = a
            i += 1
    parsed = urllib.parse.urlsplit(url)
    if parsed.path.startswith("/api/"):
        code, body = unit(method, parsed, data)
    else:
        unexpected("curl: an unexpected URL: " + url)
        code, body = 0, ""
    if fail and code >= 400:
        sys.stderr.write("curl: (22) The requested URL returned error: %d\n" % code)
        return 22
    if output:
        with open(output, "w") as f:
            f.write(body)
    else:
        sys.stdout.write(body)
    sys.stdout.write(write_out.replace("%{http_code}", "%03d" % code))
    return 0 if code else 7


def unit(method, parsed, data):
    path = parsed.path
    with State() as state:
        phase = state["phase"]
        if method == "GET" and path == "/api/status":
            if phase == "recording" and state["active"]:
                state["status_seen"] = True
            return 200, json.dumps({"active_session_id": state["active"], "paused": False, "capture_state": "capturing"})
        if method == "GET" and path == "/api/meetings":
            if phase == "idle":
                return 200, "[]"
            if phase == "recording" and state["status_seen"]:
                state["open_seen"] = True
            meeting = meeting_json(state, world_of(phase))
            meeting.pop("notes", None)
            return 200, json.dumps([meeting])
        if method == "GET" and path == "/api/meetings/" + MEETING and phase != "idle":
            advance(state)
            return 200, json.dumps(meeting_json(state, world_of(state["phase"])))
        if method == "POST" and path == "/api/sessions/start":
            if state["active"]:
                return 409, json.dumps({"error": "session already active"})
            if phase not in ("p2", "pc"):
                unexpected("a session start in phase " + phase)
                return 500, "{}"
            state["active"] = SECOND
            return 200, json.dumps({"session_id": SECOND})
        if method == "POST" and path.startswith("/api/sessions/") and path.endswith("/stop"):
            session_id = path.split("/")[3]
            if state["active"] != session_id:
                return 404, json.dumps({"error": "session %s is not active" % session_id})
            state["active"] = ""
            if phase == "recording":
                state["phase"] = "recorded"
            return 200, json.dumps({"status": "stopped"})
        if method == "POST" and path == "/api/sessions/merge":
            ids = json.loads(data or "{}").get("session_ids", [])
            if ids != [FIRST, SECOND] or phase not in ("p2", "pc") or state["active"]:
                unexpected("a merge of %s in phase %s" % (ids, phase))
                return 400, json.dumps({"error": "bad merge"})
            state["phase"] = "merged"
            state["meeting_reads"] = 0
            return 200, json.dumps({"id": MERGED, "status": "ended"})
        unexpected("unit: %s %s in phase %s" % (method, path, phase))
        return 404, json.dumps({"error": "not found"})


# ---- dispatch ----


def dispatch(args):
    if args[:2] != ["api", "--path"] or len(args) != 3:
        unexpected("dispatch %s" % args)
        return 2
    parsed = urllib.parse.urlsplit(args[2])
    path, query = parsed.path, urllib.parse.parse_qs(parsed.query)
    with State() as state:
        ask, next_phase = ANSWERS.get(state["phase"], (None, None))
        if path == "/api/v1/asks/%s" % ask:
            reads = state["answer_reads"].get(state["phase"], 0) + 1
            state["answer_reads"][state["phase"]] = reads
            if reads >= 2:
                state["phase"] = next_phase
        world = world_of(state["phase"])
    body = dispatch_body(world, path, query)
    if body is None:
        sys.stderr.write("Error: 404 NOT_FOUND: %s\n" % args[2])
        return 1
    print(json.dumps(body, indent=2))
    return 0


def stripped(issue):
    return {k: v for k, v in issue.items() if k not in NESTED}


def dispatch_body(world, path, query):
    issues, parts = world["issues"], path.split("/")
    if path == "/api/v1/people":
        return world["people"]
    if path == "/api/v1/issues" and query == {"parent": ["SANDBOX-1"]}:
        return [OLD_CHILD] + [UNREAD_CHILD if k == UNREAD_CHILD["key"] else stripped(issues[k]) for k in world["children"]]
    if len(parts) >= 5 and parts[:4] == ["", "api", "v1", "issues"]:
        issue = issues.get(parts[4])
        if issue is None:
            if parts[4] != UNREAD_CHILD["key"] or "unread-child" not in SCENARIO:
                unexpected("dispatch: a read of an issue the run never named: " + path)
            return None
        rest = "/".join(parts[5:])
        if rest == "":
            return stripped(issue)
        if rest in ("comments", "asks"):
            return issue[rest]
        if rest == "artifacts/spec/text":
            return {"markdown": issue["spec"]} if issue["spec"] is not None else None
        if rest == "events" and query == {"limit": ["200"], "order": ["asc"]}:
            return issue["events"]
    if len(parts) == 5 and parts[:4] == ["", "api", "v1", "comments"] and parts[4] in world["comments"]:
        return {"comment": {k: v for k, v in world["comments"][parts[4]].items() if k != "history"}, "replies": []}
    if len(parts) == 6 and parts[:4] == ["", "api", "v1", "comments"] and parts[5] == "history" and parts[4] in world["comments"]:
        return world["comments"][parts[4]]["history"]
    if len(parts) == 5 and parts[:4] == ["", "api", "v1", "asks"] and parts[4] in world["asks"]:
        ask = world["asks"][parts[4]]
        return {"ask": ask, "answers": [ask["answer"]] if ask["answer"] else [], "replies": []}
    unexpected("dispatch: an unexpected route: " + path)
    return None


# ---- ssh, aplay, sudo ----


def plant_database(path):
    with State() as state:
        world = world_of(state["phase"])
    world_file = os.path.join(STATE_DIR, "world.json")
    with open(world_file, "w") as f:
        json.dump(world, f)
    subprocess.run([sys.executable, os.path.join(DATA, "plant_db.py"), path, world_file], check=True)


def ssh(args):
    i = 0
    while i < len(args) and args[i].startswith("-"):
        i += 2 if args[i] == "-o" else 1
    command = " ".join(args[i + 1:])
    if command == "bash -s":
        database = os.path.join(STATE_DIR, "ghost-wispr.db")
        plant_database(database)
        # The unit's environment, as /proc gives it: the zone from the settings file (FAKE_ROOT's
        # opt/ghost-wispr.yaml), or from the environment in scenario zone-kiritimati.
        environ = os.path.join(STATE_DIR, "environ")
        with open(environ, "w") as f:
            f.write("HOME=/home/ghost-wispr\0")
            if "zone-kiritimati" in SCENARIO:
                f.write("GHOST_WISPR_MEETINGS_TIME_ZONE=Pacific/Kiritimati\0")
        script = sys.stdin.read().replace("/opt/ghost-wispr", os.path.join(ROOT, "opt"))
        script = script.replace("db_override=''", "db_override=" + database, 1)
        script = script.replace("environ_override=''", "environ_override=" + environ, 1)
        return subprocess.run(["bash", "-s"], input=script.encode(), stdout=sys.stdout.buffer).returncode
    return subprocess.run(["bash", "-c", command], stdin=subprocess.DEVNULL).returncode


def aplay(args):
    if args == ["-l"]:
        print("**** List of PLAYBACK Hardware Devices ****")
        print("card 2: Loopback [Loopback], device 0: Loopback PCM [Loopback PCM]")
        return 0
    if "-D" not in args or args[args.index("-D") + 1] != LOOPBACK or not os.path.isfile(args[-1]):
        unexpected("aplay %s" % args)
        return 1
    if args[-1] == os.path.join(ROOT, "second.wav"):
        with State() as state:
            if state["active"] != SECOND:
                unexpected("aplay: the second recording played into no session the driver started")
        return 0
    with State() as state:
        state["phase"] = "recording"
        state["active"] = FIRST
    # The recording plays on until one poll of the driver, its status read and then its list
    # read, came after the meeting opened.
    deadline = time.time() + 200
    while time.time() < deadline:
        with State() as state:
            if state["open_seen"]:
                return 0
        time.sleep(0.02)
    unexpected("aplay: the recording ended before the driver saw the meeting open")
    return 0


def sudo(args):
    if args[:2] != ["-n", "journalctl"]:
        unexpected("sudo %s" % args)
        return 1
    with State() as state:
        world = world_of(state["phase"])
    print("ghost-wispr: starting")
    for line in world["journal"]:
        print(json.dumps(line))
    return 0


def main():
    command, args = sys.argv[1], sys.argv[2:]
    handlers = {"curl": curl, "ssh": ssh, "aplay": aplay, "sudo": sudo, "dispatch": dispatch}
    sys.exit(handlers[command](args))


main()
