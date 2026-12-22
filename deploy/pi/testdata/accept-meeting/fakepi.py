"""The fake Pi of accept_meeting_test.sh, one program chosen by its first argument: curl (Ghost
Wispr's API with its meetings, the token exchange and Drive), ssh (runs the command it is given
here, with /opt/ghost-wispr moved to the fake's own directory), aplay (the loopback and the
recording that opens the meeting), sudo (journalctl's lines of the recorder), and nats (a live
subscriber of what the fake publishes).

The fake keeps a meeting as the unit does: the recording opens a meeting that holds the session
that records, and each session started while it is open; it closes once no session records; once
each member session is refined, the next read makes the next notes version; a merge or a "Delete
text" makes a new generation, whose emptied notes are a version of their own; each version is
published once. FAKE_SCENARIO, a comma-separated list, names the faults to plant.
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

MEETING_ID = "meeting-20261222T150010Z"
FIRST = "20261222150005"
SECOND = "20261222150240"
MERGED = "20261222150005-merged"
FOLDER = "F1"
NOTES_FILE = "N1"
LOOPBACK = "plughw:CARD=Loopback,DEV=1"
DOC = "application/vnd.google-apps.document"
PUBLISHED = os.path.join(STATE_DIR, "published.jsonl")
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


def new_meeting(session_ids):
    return {
        "open": True,
        "generation": 0,
        "notes_version": 0,
        "notes_kind": "",
        "notes_generation": -1,
        "stage": "first",
        "session_ids": session_ids,
        "owed_reads": 0,
        "items_kind": "",
    }


def initial_state():
    state = {"active": "", "sessions": {}, "meeting": None, "split": False, "host": "", "events": 0}
    if "open-meeting" in SCENARIO:
        state["meeting"] = new_meeting([])
    if "meeting-form" in SCENARIO:
        state["sessions"][FIRST] = new_session(FIRST, "2026-12-22T15:00:05Z", lines_of("transcript-first.txt"), 1)
        state["sessions"][SECOND] = new_session(SECOND, "2026-12-22T15:02:40Z", lines_of("transcript-second.txt"), 11)
        for session in state["sessions"].values():
            session["ended"] = True
            session["refined_at"] = time.time() - 60
        meeting = new_meeting([FIRST, SECOND])
        meeting["open"] = False
        state["meeting"] = meeting
        state["host"] = "ghost-wispr.example-tailnet.ts.net"
        make_version(state, "first")
    return state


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


def publish(state, version):
    meeting = state["meeting"]
    first = meeting["session_ids"][0] if meeting["session_ids"] else MEETING_ID
    payload = {
        "event_type": "summary_ready",
        "payload_type": "summary_ready",
        "session_id": first,
        "started_at": "2026-12-22T15:00:10Z",
        "ended_at": "2026-12-22T15:16:30Z",
        "duration": "980",
        "created_at": iso(time.time()),
        "version": str(version),
        "meeting_id": MEETING_ID,
        "meeting_url": "https://%s/api/meetings/%s" % (state["host"], MEETING_ID),
    }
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


def make_version(state, kind):
    meeting = state["meeting"]
    meeting["notes_version"] += 1
    meeting["notes_kind"] = kind
    if kind != "emptied":
        meeting["notes_generation"] = meeting["generation"]
        meeting["items_kind"] = kind
    dropped = kind == "emptied" and meeting["stage"] == "deleted" and "drop-deletion-publish" in SCENARIO
    if not dropped:
        publish(state, meeting["notes_version"])


def new_generation(state, stage):
    meeting = state["meeting"]
    meeting["generation"] += 1
    meeting["stage"] = stage
    meeting["owed_reads"] = 0
    make_version(state, "emptied")


def advance(state):
    """What time does to the meeting between reads: it closes once no session records, each
    ended session is refined, and the read after the one that found the notes owed makes them."""
    meeting = state["meeting"]
    if meeting is None:
        return
    if meeting["open"] and meeting["session_ids"] and not state["active"] and state["split"]:
        meeting["open"] = False
    for session_id in meeting["session_ids"]:
        session = state["sessions"][session_id]
        if session["ended"] and session["refined_at"] is None:
            session["refined_at"] = time.time()
            return
    owed = meeting["notes_generation"] < meeting["generation"] or meeting["notes_version"] == 0
    refined = all(state["sessions"][s]["refined_at"] is not None for s in meeting["session_ids"])
    if not meeting["open"] and owed and refined:
        meeting["owed_reads"] += 1
        if meeting["owed_reads"] >= 2:
            make_version(state, meeting["stage"])


def meeting_json(state, detail):
    meeting = state["meeting"]
    version = meeting["notes_version"]
    current = meeting["notes_kind"] == meeting["stage"] and meeting["notes_generation"] == meeting["generation"]
    body = {
        "id": MEETING_ID,
        "event_id": "",
        "title": "Warehouse robot project name" if version else "",
        "description": "",
        "start_at": "2026-12-22T15:00:10Z",
        "end_reason": "" if meeting["open"] else "silence",
        "generation": meeting["generation"],
        "notes_version": version,
        "notes_status": "completed" if current else "pending",
        "envoy_publish_status": "published" if version else "",
        "gdrive_folder_id": FOLDER if version else "",
        "sync_state": "SYNCED" if version else "",
        "created_at": "2026-12-22T15:00:10Z",
        "updated_at": iso(time.time()),
        "session_ids": meeting["session_ids"],
        "issues": [] if "no-issue" in SCENARIO else [{"key": "SANDBOX-1", "source": "spoken"}],
    }
    if not meeting["open"]:
        body["end_at"] = "2026-12-22T15:16:30Z"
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
                "id": len(rows) + 1, "meeting_id": MEETING_ID, "generation": meeting["notes_generation"],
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
    with State() as state:
        kind = state["meeting"]["notes_kind"] if state["meeting"] else ""
        stage = state["meeting"]["stage"] if state["meeting"] else ""
    if path == "/files":
        files = [{"id": NOTES_FILE, "name": "notes.md", "mimeType": DOC}]
        if "two-files" in SCENARIO:
            files.append({"id": "N2", "name": "notes (1).md", "mimeType": DOC})
        if "'%s' in parents" % FOLDER not in urllib.parse.unquote_plus(parsed.query):
            return 404, "{}"
        return 200, json.dumps({"files": files})
    if path == "/files/%s/export" % NOTES_FILE:
        if "stale-drive" in SCENARIO and stage == "merged" and kind == "merged":
            kind = "first"
        _, markdown = notes_for(kind) if kind else (None, text_of("notes-emptied.md"))
        return 200, "\ufeff" + markdown.replace("\n", "\r\n")
    return 404, json.dumps({"error": {"code": 404}})


def unit(method, parsed, data):
    path = parsed.path
    with State() as state:
        state["host"] = parsed.hostname
        meeting = state["meeting"]
        if method == "GET" and path == "/api/status":
            return 200, json.dumps({"active_session_id": state["active"], "paused": False, "capture_state": "capturing"})
        if method == "GET" and path == "/api/config":
            return 200, json.dumps({"gdrive": {"sync_enabled": True, "folder_id": "F0"}})
        if method == "GET" and path == "/api/meetings":
            return 200, json.dumps([meeting_json(state, False)] if meeting else [])
        if method == "GET" and path == "/api/meetings/" + MEETING_ID and meeting:
            advance(state)
            return 200, json.dumps(meeting_json(state, True))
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
            if state["active"]:
                return 409, json.dumps({"error": "session already active"})
            if FIRST not in state["sessions"] or SECOND in state["sessions"]:
                unexpected("a session start outside the recording")
                return 500, "{}"
            state["sessions"][SECOND] = new_session(SECOND, "2026-12-22T15:02:40Z", lines_of("transcript-second.txt"), 11)
            state["active"] = SECOND
            state["split"] = True
            if meeting and meeting["open"]:
                meeting["session_ids"].append(SECOND)
            return 200, json.dumps({"session_id": SECOND})
        if method == "POST" and path == "/api/sessions/merge":
            ids = json.loads(data or "{}").get("session_ids", [])
            if sorted(ids) != sorted([FIRST, SECOND]) or not all(state["sessions"][s]["ended"] for s in ids):
                unexpected("a merge of %s" % ids)
                return 400, json.dumps({"error": "bad merge"})
            texts = [seg["text"] for s in (FIRST, SECOND) for seg in state["sessions"][s]["segments"]]
            state["sessions"][MERGED] = new_session(MERGED, "2026-12-22T15:00:05Z", texts, 101)
            state["sessions"][MERGED]["ended"] = True
            for s in (FIRST, SECOND):
                state["sessions"][s]["merged_into"] = MERGED
            meeting["session_ids"] = [MERGED]
            new_generation(state, "merged")
            return 200, json.dumps(session_json(state["sessions"][MERGED])["session"])
        if method == "DELETE" and path.startswith("/api/sessions/%s/segments/" % MERGED):
            query = urllib.parse.parse_qs(parsed.query)
            segment_id = int(path.rsplit("/", 1)[1])
            session = state["sessions"][MERGED]
            segment = next((s for s in session["segments"] if s["id"] == segment_id), None)
            if query.get("mode") != ["text"] or segment is None or query.get("revision") != [str(segment["transcript_revision"])]:
                unexpected("a deletion of %s?%s" % (path, parsed.query))
                return 400, json.dumps({"error": "bad deletion"})
            session["segments"].remove(segment)
            new_generation(state, "deleted")
            return 204, ""
        unexpected("unit: %s %s" % (method, path))
        return 404, json.dumps({"error": "not found"})


# ---- aplay, sudo, nats, ssh ----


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
        state["sessions"][FIRST] = new_session(FIRST, "2026-12-22T15:00:05Z", lines_of("transcript-first.txt"), 1)
        state["active"] = FIRST
        if "no-wake" not in SCENARIO:
            state["meeting"] = new_meeting([FIRST])
    deadline = time.time() + 20
    while time.time() < deadline:
        with State() as state:
            if state["split"] or "no-wake" in SCENARIO:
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
    print("ghost-wispr: starting")
    print(json.dumps({"timestamp": iso(time.time() - 3000), "level": "INFO", "message": "starting batch refinement", "session_id": FIRST}))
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
    if command == "bash -s":
        script = sys.stdin.read().replace("/opt/ghost-wispr", os.path.join(ROOT, "opt"))
        return subprocess.run(["bash", "-s"], input=script.encode(), stdout=sys.stdout.buffer).returncode
    return subprocess.run(["bash", "-c", command], stdin=subprocess.DEVNULL).returncode


def main():
    command, args = sys.argv[1], sys.argv[2:]
    handlers = {"curl": curl, "aplay": aplay, "sudo": sudo, "nats": nats, "ssh": ssh}
    sys.exit(handlers[command](args))


main()
