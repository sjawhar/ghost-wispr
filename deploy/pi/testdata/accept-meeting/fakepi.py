"""The fake Pi of accept_meeting_test.sh, one program chosen by its first argument: curl (Ghost
Wispr's API with its meetings, the token exchange and Drive), ssh (runs the command or script it
is given here, with /opt/ghost-wispr moved to the fake's own directory and the user's runtime
directory in the fake's state), systemctl (stops the pull request's build), aplay (the loopback and
the recording that opens a meeting), sudo (journalctl's lines of the recorder), nats (a live
subscriber of what the fake publishes), and branch-run (deploy/pi/branch-run.sh, which starts a
pull request's build in the release's place).

The fake keeps meetings as the unit does: the recording opens a meeting that holds the session
that records, and each session started while it is open; it closes once no session records; once
each member session is refined, the next read makes the next notes version; a merge or a "Delete
text" makes a new generation, whose emptied notes are a version of their own; each version is
published once, with every field the unit's sendMeeting sends. The citemscontrol build publishes no
emptied version of the meeting whose id the file named by its setting
GHOST_WISPR_CITEMS_CONTROL_MEETING_FILE holds, read at each publish, and logs each one it drops.
The recording played into the citemscontrol build makes the control's meeting, of 14:00; played
into any other build, the meeting of 15:00. FAKE_SCENARIO, a comma-separated list, names the faults
to plant.
"""

import fcntl
import json
import os
import subprocess
import sys
import time
import urllib.parse
from datetime import datetime, timezone

STATE_DIR = os.environ["FAKE_STATE"]
DATA = os.environ["FAKE_DATA"]
ROOT = os.environ["FAKE_ROOT"]
SCENARIO = set(filter(None, os.environ.get("FAKE_SCENARIO", "").split(",")))

# The meeting a recording makes on any build but the citemscontrol build, and the control's
# meeting, which it makes on that build: their sessions, segments, Drive folder and notes file.
MEETING = {
    "id": "meeting-20261222T150010Z", "start": "2026-12-22T15:00:10Z", "end": "2026-12-22T15:16:30Z",
    "first": "20261222150005", "first_start": "2026-12-22T15:00:05Z", "first_segment": 1,
    "second": "20261222150240", "second_start": "2026-12-22T15:02:40Z", "second_segment": 11,
    "merged": "20261222150005-merged", "merged_segment": 101, "folder": "F1", "file": "N1",
}
CONTROL_MEETING = {
    "id": "meeting-20261222T140010Z", "start": "2026-12-22T14:00:10Z", "end": "2026-12-22T14:16:30Z",
    "first": "20261222140005", "first_start": "2026-12-22T14:00:05Z", "first_segment": 201,
    "second": "20261222140240", "second_start": "2026-12-22T14:02:40Z", "second_segment": 211,
    "merged": "20261222140005-merged", "merged_segment": 301, "folder": "F2", "file": "N3",
}
LOOPBACK = "plughw:CARD=Loopback,DEV=1"
DOC = "application/vnd.google-apps.document"
PUBLISHED = os.path.join(STATE_DIR, "published.jsonl")
# The line the citemscontrol build logs for each version it does not announce.
CONTROL_DROP = "citemscontrol: meeting notes announcement not sent"
# The setting that names the citemscontrol build's file of the control meeting's id.
CONTROL_FILE_SETTING = "GHOST_WISPR_CITEMS_CONTROL_MEETING_FILE"
# The meeting the control-file-other fault names in that file in place of the control's.
OTHER_MEETING = "meeting-20261222T130010Z"
# The model and preset the unit names in a meeting's summary_ready.
NOTES_MODEL = "provider/notes-model"
NOTES_PRESET = "meeting_notes"
RUNTIME_DIR = os.path.join(STATE_DIR, "runtime")
# The fake Google token exchange's fields and made-up values, as the
# driver's Drive read reads them (accept-slice3.sh's flow).
STS_FIELD = "access_token"
IAM_FIELD = "accessToken"
FAKE_FEDERATED = "federated-fake"
FAKE_DRIVE = "drive-fake"


def unexpected(message):
    with open(os.path.join(STATE_DIR, "unexpected.log"), "a") as log:
        log.write(message + "\n")


def iso(epoch):
    return datetime.fromtimestamp(epoch, timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")


def lines_of(name):
    with open(os.path.join(DATA, name)) as f:
        return [line.rstrip("\n") for line in f if line.strip()]


def text_of(name):
    with open(os.path.join(DATA, name)) as f:
        return f.read()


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
            self.data = initial_state()
        return self.data

    def __exit__(self, *exc):
        path = os.path.join(STATE_DIR, "state.json")
        with open(path + ".new", "w") as f:
            json.dump(self.data, f)
        os.replace(path + ".new", path)
        fcntl.flock(self.lock, fcntl.LOCK_UN)
        self.lock.close()


def new_session(session_id, started_at, texts, first_segment):
    return {
        "id": session_id,
        "started_at": started_at,
        "ended": False,
        "refined_at": None,
        "merged_into": "",
        "segments": [{"id": first_segment + i, "text": t, "transcript_revision": 1} for i, t in enumerate(texts)],
    }


def add_meeting(state, ids, session_ids):
    meeting = {
        "ids": ids,
        "open": True,
        "split": False,
        "generation": 0,
        "notes_version": 0,
        "notes_kind": "",
        "notes_generation": -1,
        "stage": "first",
        "session_ids": session_ids,
        "owed_reads": 0,
        "items_kind": "",
    }
    state["meetings"][ids["id"]] = meeting
    return meeting


def initial_state():
    state = {"active": "", "sessions": {}, "meetings": {}, "host": "", "events": 0, "build": "release",
             "branch": False, "control_file": "", "control_files": [], "dropped": [], "detail_reads": 0, "log": []}
    if "open-meeting" in SCENARIO:
        add_meeting(state, MEETING, [])
    if "meeting-form" in SCENARIO:
        ids = MEETING
        state["sessions"][ids["first"]] = new_session(ids["first"], ids["first_start"], lines_of("transcript-first.txt"), ids["first_segment"])
        state["sessions"][ids["second"]] = new_session(ids["second"], ids["second_start"], lines_of("transcript-second.txt"), ids["second_segment"])
        for session in state["sessions"].values():
            session["ended"] = True
            session["refined_at"] = time.time() - 60
        meeting = add_meeting(state, ids, [ids["first"], ids["second"]])
        meeting["open"] = False
        state["host"] = "ghost-wispr.example-tailnet.ts.net"
        make_version(state, meeting, "first")
    return state


def build_meeting(state):
    """The meeting a recording makes on the build that runs."""
    return CONTROL_MEETING if state["build"] == "citemscontrol" else MEETING


def notes_for(kind):
    """The notes object and Markdown of a version of kind first, merged, deleted or emptied."""
    if kind == "emptied":
        return None, text_of("notes-emptied.md")
    if kind == "deleted" and "phrase-kept" in SCENARIO:
        kind = "merged"
    notes = json.loads(text_of("notes-%s.json" % kind))
    markdown = text_of("notes-%s.md" % kind)
    if kind == "first" and "quote-in-notes" in SCENARIO:
        planted = "\u201cDana will write the safety plan for the north building by Friday.\u201d"
        markdown = markdown.replace(notes["bottom_line"][1], planted)
        notes["bottom_line"][1] = planted
    if kind == "merged" and "appended" in SCENARIO:
        markdown = notes_for("first")[1] + "\n" + markdown
    if "no-issue" in SCENARIO:
        notes["issues"] = []
        markdown = markdown.replace(". Issues: SANDBOX-1.", ".")
    return notes, markdown


def control_meeting_named(state):
    """The meeting id that the citemscontrol build's control file holds: none without the file."""
    if state["build"] != "citemscontrol" or not state["control_file"]:
        return ""
    try:
        with open(state["control_file"]) as f:
            return f.read().strip()
    except OSError:
        return ""


def publish(state, meeting, version, kind):
    ids = meeting["ids"]
    if kind == "emptied" and control_meeting_named(state) == ids["id"]:
        state["dropped"].append({"at": time.time(), "meeting_id": ids["id"], "version": version})
        return
    first = meeting["session_ids"][0] if meeting["session_ids"] else ids["id"]
    payload = {
        "event_type": "summary_ready",
        "payload_type": "summary_ready",
        "session_id": first,
        "started_at": ids["start"],
        "ended_at": ids["end"],
        "duration": "980",
        "created_at": iso(time.time()),
        "version": str(version),
        "summary_preset": NOTES_PRESET,
        "meeting_id": ids["id"],
        "meeting_url": "https://%s/api/meetings/%s" % (state["host"], ids["id"]),
    }
    if meeting["session_ids"]:
        payload["session_url"] = "https://%s/api/sessions/%s" % (state["host"], first)
    if kind != "emptied":
        payload["summary_model"] = NOTES_MODEL
    if "no-issue" not in SCENARIO:
        payload["issues"] = "SANDBOX-1"
    if "title-in-payload" in SCENARIO:
        payload["title"] = "Warehouse robot project name"
    copies = 2 if "duplicate-publish" in SCENARIO and version == 1 else 1
    with open(PUBLISHED, "a") as f:
        for _ in range(copies):
            state["events"] += 1
            envelope = {
                "event_id": "evt-%d" % state["events"],
                "source": "ghostwispr",
                "topic": "notifications.ghostwispr.%s.summary.ready" % first,
                "payload_summary": "ghostwispr summary_ready for session %s" % first,
                "payload": json.dumps(payload),
            }
            f.write(json.dumps(envelope) + "\n")


def make_version(state, meeting, kind):
    meeting["notes_version"] += 1
    meeting["notes_kind"] = kind
    if kind != "emptied":
        meeting["notes_generation"] = meeting["generation"]
        meeting["items_kind"] = kind
    dropped = kind == "emptied" and meeting["stage"] == "deleted" and "drop-deletion-publish" in SCENARIO
    if not dropped:
        publish(state, meeting, meeting["notes_version"], kind)


def new_generation(state, meeting, stage):
    meeting["generation"] += 1
    meeting["stage"] = stage
    meeting["owed_reads"] = 0
    make_version(state, meeting, "emptied")


def advance(state, meeting):
    """What time does to a meeting between reads: it closes once no session records, each ended
    session is refined, and the read after the one that found the notes owed makes them."""
    if meeting["open"] and meeting["session_ids"] and not state["active"] and meeting["split"]:
        meeting["open"] = False
    for session_id in meeting["session_ids"]:
        session = state["sessions"][session_id]
        if session["ended"] and session["refined_at"] is None:
            session["refined_at"] = time.time()
            return
    owed = meeting["notes_generation"] < meeting["generation"] or meeting["notes_version"] == 0
    refined = all(state["sessions"][s]["refined_at"] is not None for s in meeting["session_ids"])
    if not meeting["open"] and owed and refined and "no-notes" not in SCENARIO:
        meeting["owed_reads"] += 1
        if meeting["owed_reads"] >= 2:
            make_version(state, meeting, meeting["stage"])


def meeting_json(state, meeting, detail):
    ids = meeting["ids"]
    version = meeting["notes_version"]
    current = meeting["notes_kind"] == meeting["stage"] and meeting["notes_generation"] == meeting["generation"]
    body = {
        "id": ids["id"],
        "event_id": "",
        "title": "Warehouse robot project name" if version else "",
        "description": "",
        "start_at": ids["start"],
        "end_reason": "" if meeting["open"] else "silence",
        "generation": meeting["generation"],
        "notes_version": version,
        "notes_status": "completed" if current else "pending",
        "envoy_publish_status": "published" if version else "",
        "gdrive_folder_id": ids["folder"] if version else "",
        "sync_state": "SYNCED" if version else "",
        "created_at": ids["start"],
        "updated_at": iso(time.time()),
        "session_ids": meeting["session_ids"],
        "issues": [] if "no-issue" in SCENARIO else [{"key": "SANDBOX-1", "source": "spoken"}],
    }
    if not meeting["open"]:
        body["end_at"] = ids["end"]
    if detail:
        notes, markdown = notes_for(meeting["notes_kind"]) if version else (None, text_of("notes-emptied.md"))
        body["notes"] = notes
        body["notes_markdown"] = markdown
        body["items"] = items_of(meeting)
        body["note_targets"] = []
    return body


def items_of(meeting):
    if not meeting["items_kind"]:
        return []
    notes, _ = notes_for(meeting["items_kind"])
    rows = []
    for kind, key in (("decision", "decisions"), ("action", "action_items"), ("question", "open_questions")):
        for entry in notes[key]:
            rows.append({
                "id": len(rows) + 1, "meeting_id": meeting["ids"]["id"], "generation": meeting["notes_generation"],
                "kind": kind, "text": entry["text"], "status": entry.get("status", ""),
                "owner": entry.get("owner", ""), "due": entry.get("due", ""), "filed_key": "",
            })
    return rows


def session_json(session):
    status = "completed" if session["refined_at"] is not None else ("running" if session["ended"] else "pending")
    return {
        "session": {
            "id": session["id"],
            "title": "",
            "started_at": session["started_at"],
            "status": "ended" if session["ended"] else "active",
            "refinement_status": status,
            "refined_revision": 1 if session["refined_at"] is not None else 0,
            "merged_into": session["merged_into"],
        },
        "segments": session["segments"],
    }


def meeting_holding(state, session_id):
    return next((m for m in state["meetings"].values() if session_id in m["session_ids"]), None)


# ---- curl ----


def curl(args):
    method, data, output, write_out, fail, get, config, url = "GET", None, None, "", False, False, "", ""
    query = []
    i = 0
    while i < len(args):
        a = args[i]
        if a in ("--silent", "--show-error", "--globoff", "-s", "-S"):
            i += 1
        elif a == "--fail":
            fail = True
            i += 1
        elif a == "--get":
            get = True
            i += 1
        elif a == "--request":
            method = args[i + 1]
            i += 2
        elif a == "--data":
            data = args[i + 1]
            i += 2
        elif a == "--data-urlencode":
            query.append(args[i + 1])
            i += 2
        elif a == "--output":
            output = args[i + 1]
            i += 2
        elif a == "--write-out":
            write_out = args[i + 1]
            i += 2
        elif a == "--config":
            with open(args[i + 1]) as f:
                config = f.read()
            i += 2
        elif a in ("--max-time", "--header", "--cert", "--key"):
            i += 2
        elif a.startswith("-"):
            unexpected("curl: an unexpected option: " + a)
            i += 1
        else:
            url = a
            i += 1
    if data is not None and method == "GET":
        method = "POST"
    parsed = urllib.parse.urlsplit(url)
    if get and query:
        parsed = parsed._replace(query="&".join(query))
    if parsed.hostname == "sts.test":
        code, body = 200, json.dumps({STS_FIELD: FAKE_FEDERATED})
    elif parsed.hostname == "iam.test":
        code, body = (200, json.dumps({IAM_FIELD: FAKE_DRIVE})) if "Bearer " + FAKE_FEDERATED in config else (401, "{}")
    elif parsed.hostname == "www.googleapis.com":
        code, body = drive(parsed, config)
    elif parsed.path.startswith("/api/"):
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
    sys.stdout.write(write_out.replace("\\n", "\n").replace("%{http_code}", "%03d" % code))
    return 0 if code else 7


def drive(parsed, config):
    if "Authorization: Bearer " + FAKE_DRIVE not in config:
        return 401, json.dumps({"error": {"code": 401}})
    path = parsed.path.removeprefix("/drive/v3")
    query = urllib.parse.unquote_plus(parsed.query)
    with State() as state:
        meetings = [(m["ids"], m["notes_kind"], m["stage"]) for m in state["meetings"].values()]
    for ids, kind, stage in meetings:
        if path == "/files" and "'%s' in parents" % ids["folder"] in query:
            files = [{"id": ids["file"], "name": "notes.md", "mimeType": DOC}]
            if "two-files" in SCENARIO:
                files.append({"id": "N2", "name": "notes (1).md", "mimeType": DOC})
            return 200, json.dumps({"files": files})
        if path == "/files/%s/export" % ids["file"]:
            if "stale-drive" in SCENARIO and stage == "merged" and kind == "merged":
                kind = "first"
            _, markdown = notes_for(kind) if kind else (None, text_of("notes-emptied.md"))
            return 200, "\ufeff" + markdown.replace("\n", "\r\n")
    if path == "/files":
        return 404, "{}"
    return 404, json.dumps({"error": {"code": 404}})


def call_status(state):
    """The call the unit holds: none, or under call-at-stop a live call that starts on the
    citemscontrol build once the control's deletion has made its version, before the build stops."""
    control = state["meetings"].get(CONTROL_MEETING["id"])
    if "call-at-stop" in SCENARIO and state["build"] == "citemscontrol" and control and control["stage"] == "deleted":
        return {"state": "live", "event": "evt-call-1"}
    return {"state": "none", "event": ""}


def unit(method, parsed, data):
    path = parsed.path
    with State() as state:
        # The Pi's own reads of its API come over the loopback; the routes it publishes name the
        # tailnet host its other callers use.
        if parsed.hostname != "127.0.0.1":
            state["host"] = parsed.hostname
        if method == "GET" and path == "/api/status":
            return 200, json.dumps({"active_session_id": state["active"], "paused": False, "capture_state": "capturing",
                                    "call": call_status(state)})
        if method == "GET" and path == "/api/config":
            engine = "tts" if "voice-a" in SCENARIO else "gptlive"
            return 200, json.dumps({"gdrive": {"sync_enabled": True, "folder_id": "F0"}, "voice": {"enabled": True, "engine": engine}})
        if method == "GET" and path == "/api/meetings":
            return 200, json.dumps([meeting_json(state, m, False) for m in state["meetings"].values()])
        if method == "GET" and path.startswith("/api/meetings/") and path.rsplit("/", 1)[1] in state["meetings"]:
            state["detail_reads"] += 1
            if "meeting-unreadable" in SCENARIO and state["detail_reads"] > 2:
                return 503, json.dumps({"error": "unavailable"})
            meeting = state["meetings"][path.rsplit("/", 1)[1]]
            advance(state, meeting)
            return 200, json.dumps(meeting_json(state, meeting, True))
        if method == "GET" and path.startswith("/api/sessions/"):
            session = state["sessions"].get(path.rsplit("/", 1)[1])
            if session is None:
                return 404, json.dumps({"error": "not found"})
            if session["ended"] and session["refined_at"] is None:
                session["refined_at"] = time.time()
            return 200, json.dumps(session_json(session))
        if method == "POST" and path.endswith("/stop"):
            session_id = path.split("/")[3]
            if state["active"] != session_id:
                return 404, json.dumps({"error": "session %s is not active" % session_id})
            state["sessions"][session_id]["ended"] = True
            state["active"] = ""
            return 200, json.dumps({"status": "stopped"})
        if method == "POST" and path == "/api/sessions/start":
            ids = build_meeting(state)
            if state["active"]:
                return 409, json.dumps({"error": "session already active"})
            if ids["first"] not in state["sessions"] or ids["second"] in state["sessions"]:
                unexpected("a session start outside the recording")
                return 500, "{}"
            state["sessions"][ids["second"]] = new_session(ids["second"], ids["second_start"], lines_of("transcript-second.txt"), ids["second_segment"])
            state["active"] = ids["second"]
            meeting = state["meetings"].get(ids["id"])
            if meeting:
                meeting["split"] = True
                if meeting["open"]:
                    meeting["session_ids"].append(ids["second"])
            return 200, json.dumps({"session_id": ids["second"]})
        if method == "POST" and path == "/api/sessions/merge":
            session_ids = json.loads(data or "{}").get("session_ids", [])
            meeting = meeting_holding(state, session_ids[0]) if session_ids else None
            if meeting is None or sorted(session_ids) != sorted(meeting["session_ids"]) or len(session_ids) != 2 \
                    or not all(state["sessions"][s]["ended"] for s in session_ids):
                unexpected("a merge of %s" % session_ids)
                return 400, json.dumps({"error": "bad merge"})
            ids = meeting["ids"]
            texts = [seg["text"] for s in (ids["first"], ids["second"]) for seg in state["sessions"][s]["segments"]]
            state["sessions"][ids["merged"]] = new_session(ids["merged"], ids["first_start"], texts, ids["merged_segment"])
            state["sessions"][ids["merged"]]["ended"] = True
            for s in (ids["first"], ids["second"]):
                state["sessions"][s]["merged_into"] = ids["merged"]
            meeting["session_ids"] = [ids["merged"]]
            new_generation(state, meeting, "merged")
            return 200, json.dumps(session_json(state["sessions"][ids["merged"]])["session"])
        parts = path.split("/")
        if method == "DELETE" and len(parts) == 6 and parts[:3] == ["", "api", "sessions"] and parts[4] == "segments":
            query = urllib.parse.parse_qs(parsed.query)
            session = state["sessions"].get(parts[3])
            meeting = meeting_holding(state, parts[3])
            segment = next((s for s in session["segments"] if str(s["id"]) == parts[5]), None) if session else None
            if meeting is None or query.get("mode") != ["text"] or segment is None \
                    or query.get("revision") != [str(segment["transcript_revision"])]:
                unexpected("a deletion of %s?%s" % (path, parsed.query))
                return 400, json.dumps({"error": "bad deletion"})
            session["segments"].remove(segment)
            new_generation(state, meeting, "deleted")
            return 204, ""
        unexpected("unit: %s %s" % (method, path))
        return 404, json.dumps({"error": "not found"})


# ---- aplay, sudo, nats, ssh, branch-run ----


def aplay(args):
    if args == ["-l"]:
        if "no-loopback" not in SCENARIO:
            print("**** List of PLAYBACK Hardware Devices ****")
            print("card 2: Loopback [Loopback], device 0: Loopback PCM [Loopback PCM]")
        return 0
    if "-D" not in args or args[args.index("-D") + 1] != LOOPBACK or not os.path.isfile(args[-1]):
        unexpected("aplay %s" % args)
        return 1
    with State() as state:
        ids = build_meeting(state)
        if ids["first"] in state["sessions"]:
            unexpected("aplay: a second recording into the %s build" % state["build"])
            return 1
        state["sessions"][ids["first"]] = new_session(ids["first"], ids["first_start"], lines_of("transcript-first.txt"), ids["first_segment"])
        state["active"] = ids["first"]
        if "no-wake" not in SCENARIO:
            add_meeting(state, ids, [ids["first"]])
    deadline = time.time() + 20
    while time.time() < deadline:
        with State() as state:
            meeting = state["meetings"].get(ids["id"])
            if "no-wake" in SCENARIO or (meeting and meeting["split"]):
                return 0
        time.sleep(0.02)
    unexpected("aplay: the recording ended with no second session started")
    return 0


def sudo(args):
    if args[:2] != ["-n", "journalctl"]:
        unexpected("sudo %s" % args)
        return 1
    with State() as state:
        sessions = list(state["sessions"].values())
        dropped = list(state["dropped"])
    print("ghost-wispr: starting")
    print(json.dumps({"timestamp": iso(time.time() - 3000), "level": "INFO", "message": "starting batch refinement", "session_id": MEETING["first"]}))
    for drop in dropped:
        print(json.dumps({"timestamp": iso(drop["at"]), "level": "WARN", "message": CONTROL_DROP, "module": "envoy",
                          "meeting_id": drop["meeting_id"], "version": drop["version"]}))
    if "no-journal" in SCENARIO:
        return 0
    for session in sessions:
        if session["refined_at"] is None:
            continue
        at = session["refined_at"] - (1200 if "late-notes" in SCENARIO else 0)
        print(json.dumps({"timestamp": iso(at), "level": "INFO", "message": "batch refinement completed",
                          "operation": "batch_refinement", "session_id": session["id"], "model": "deepgram/nova-3"}))
    return 0


def nats(args):
    if args[:2] != ["sub", "--raw"] or "--server" not in args:
        unexpected("nats %s" % args)
        return 1
    # What the Pi held before the run, as the notes of the meeting a --meeting run takes, was
    # published before this subscriber started.
    with State():
        pass
    open(PUBLISHED, "a").close()
    with open(PUBLISHED) as f:
        f.seek(0, os.SEEK_END)
        while True:
            line = f.readline()
            if not line:
                time.sleep(0.02)
                continue
            if "blind-nats" not in SCENARIO:
                sys.stdout.write(line)
                sys.stdout.flush()


def ssh(args):
    i = 0
    while i < len(args) and args[i].startswith("-"):
        i += 2 if args[i] == "-o" else 1
    command = " ".join(args[i + 1:])
    os.makedirs(RUNTIME_DIR, mode=0o700, exist_ok=True)
    env = dict(os.environ, XDG_RUNTIME_DIR=RUNTIME_DIR)
    if command == "bash -s":
        script = sys.stdin.read().replace("/opt/ghost-wispr", os.path.join(ROOT, "opt"))
        return subprocess.run(["bash", "-s"], input=script.encode(), stdout=sys.stdout.buffer, env=env).returncode
    status = subprocess.run(["bash", "-c", command], stdin=subprocess.DEVNULL, env=env).returncode
    if "control-file-other" in SCENARIO:
        with State() as state:
            if state["control_file"] and os.path.isfile(state["control_file"]) and os.path.getsize(state["control_file"]):
                with open(state["control_file"], "w") as f:
                    f.write(OTHER_MEETING)
    return status


def systemctl(args):
    """systemctl --user stop ghost-wispr-branch.service: the pull request's build stops and the
    release starts again."""
    if args != ["--user", "stop", "ghost-wispr-branch.service"]:
        unexpected("systemctl %s" % args)
        return 1
    with State() as state:
        state["log"].append("stop ghost-wispr-branch.service")
        if not state["branch"]:
            unexpected("systemctl: a stop of ghost-wispr-branch.service while no build runs")
        state["branch"] = False
        state["build"] = "release"
        state["control_file"] = ""
    return 0


def branch_run(args):
    """deploy/pi/branch-run.sh RUN_ID [--build citemscontrol] [--env KEY=VALUE]...: it refuses while a
    pull request's build runs or a session records, as the script does; else the build it names, or
    the pull request's, takes the release's place, with only this run's settings."""
    run, build, control_file, i = "", "branch", "", 0
    while i < len(args):
        if args[i] in ("--build", "--env"):
            if args[i] == "--build":
                build = args[i + 1]
            elif args[i + 1].startswith(CONTROL_FILE_SETTING + "="):
                control_file = args[i + 1].split("=", 1)[1]
            i += 2
        else:
            run = args[i]
            i += 1
    with State() as state:
        state["log"].append("branch-run " + " ".join(args))
        if control_file:
            state["control_files"].append(control_file)
        if state["branch"]:
            sys.stderr.write("branch-run: ghost-wispr-branch.service already runs (it is active); nothing was changed\n")
            return 1
        if state["active"]:
            sys.stderr.write("branch-run: the recorder is busy (active session); nothing was changed\n")
            return 1
        if build == "citemscontrol" and "control-build-refused" in SCENARIO:
            sys.stderr.write("branch-run: the artifact ghost-wispr-linux-arm64 of run %s has no ghost-wispr-citemscontrol-linux-arm64"
                             " and ghost-wispr-citemscontrol-linux-arm64.sha256; nothing was changed\n" % run)
            return 1
        state["branch"] = True
        state["build"] = build
        state["control_file"] = control_file
    binary = "ghost-wispr-linux-arm64" if build == "branch" else "ghost-wispr-%s-linux-arm64" % build
    print("branch-run: ghost-wispr-branch.service runs %s of run %s: pull request #319, branch example, head commit %s"
          % (binary, run, "0" * 40))
    return 0


def main():
    command, args = sys.argv[1], sys.argv[2:]
    handlers = {"curl": curl, "aplay": aplay, "sudo": sudo, "nats": nats, "ssh": ssh, "systemctl": systemctl, "branch-run": branch_run}
    sys.exit(handlers[command](args))


main()
