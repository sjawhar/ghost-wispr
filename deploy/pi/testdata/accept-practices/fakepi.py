"""The fake Pi of accept_practices_test.sh, one program chosen by its first argument: curl (Ghost
Wispr's API with its meetings, sessions and voice record, and Dispatch with the Pi's token), ssh (runs
the command it is given here, with /opt/ghost-wispr moved to the fake's own directory; follows the
journal; stops the pull request's build), aplay (the loopback, and each clip of the script, to which
the fake answers as the voice would), sudo (journalctl's lines of the recorder), date (the Pi's clock)
and branch-run (deploy/pi/branch-run.sh, which starts a pull request's build in the release's place).

The Pi's clock is the fake's own: a clip takes 3 s, and a read of the clock before a clip moves it 2 s
on, and past whatever the voice is still saying, so the clips and the voice's lines keep their order
however fast the driver runs. Each clip is a line of testdata/accept-practices/script.json; its step
says what the voice does: it calls the meeting functions, says what it reads, settles the wrap-up's
items one answer at a time, writes to Dispatch, and is quiet after a write that ran. A meeting closes
once no session records in it, 10 minutes after its last speech, and then has notes; the main meeting
puts them on the issue it was asked to, and the cfollowcontrol build copies every meeting's notes to
its issue unasked. FAKE_SCENARIO, a comma-separated list, names the faults to plant.
"""

import fcntl
import json
import os
import subprocess
import sys
import time
import urllib.parse
from datetime import datetime, timedelta, timezone

STATE_DIR = os.environ["FAKE_STATE"]
DATA = os.environ["FAKE_DATA"]
ROOT = os.environ["FAKE_ROOT"]
SCENARIO = set(filter(None, os.environ.get("FAKE_SCENARIO", "").split(",")))
JOURNAL = os.path.join(STATE_DIR, "journal.lines")
LOOPBACK = "plughw:CARD=Loopback,DEV=1"
BRANCH_STOP = "systemctl --user stop ghost-wispr-branch.service"
TOKEN = "fake-dispatch-token"
PI_ACTOR = "pi-session-1"
CLIP_MS = 3000

with open(os.path.join(DATA, "script.json")) as f:
    SCRIPT = json.load(f)
ISSUE = SCRIPT["issue"]
PROJECT = SCRIPT["project"]


def unexpected(message):
    with open(os.path.join(STATE_DIR, "unexpected.log"), "a") as log:
        log.write(message + "\n")


def iso(ms):
    return datetime.fromtimestamp(ms // 1000, timezone.utc).strftime("%Y-%m-%dT%H:%M:%S") + ".%03dZ" % (ms % 1000)


def day(ms, days=0):
    return (datetime.fromtimestamp(ms / 1000, timezone.utc) + timedelta(days=days)).strftime("%Y-%m-%d")


class State:
    """The fake's state, read and written under a lock: the driver, the clips and the journal's
    follower change it from several processes at once."""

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


def initial_state():
    now = int(time.time() * 1000)
    state = {"clock": now, "floor": now, "played": False, "active": "", "sessions": {}, "meetings": {},
             "exchanges": [], "build": "release", "branch": False, "log": [], "speech": 0, "acts": 0,
             "events": [], "next_event": 5001, "issues": {}, "docs": {}, "next_issue": 9601,
             "wrap": -1, "open_speech": None, "second_act": "", "counter": 0}
    for i in range(5):
        add_event(state, "issue.updated", now - 3600000 + i * 1000, "OTHER-%d" % i, {}, actor="agent-%d" % i)
    with open(JOURNAL, "w") as journal:
        journal.write("ghost-wispr: starting\n")
        if "journal-dropped" in SCENARIO:
            journal.write("voice: journal dropped 3 lines\n")
    if "open-meeting" in SCENARIO:
        add_meeting(state, now - 60000)
    return state


def stamp(state, ms):
    state["floor"] = max(state["floor"], ms + 1000)


def journal_line(state, event, ms, **extra):
    stamp(state, ms)
    fields = {"message": "voice timing", "event": event, "session_id": state["active"]}
    fields.update(extra)
    line = json.dumps(fields)[:-1] + ', "at_unix_ns": %d000000}' % ms
    with open(JOURNAL, "a") as journal:
        journal.write(line + "\n")


def log_line(fields):
    with open(JOURNAL, "a") as journal:
        journal.write(json.dumps(fields) + "\n")


def speech(state, start, end):
    """One speech of the voice, from start to end (None leaves it open)."""
    state["speech"] += 1
    n = state["speech"]
    journal_line(state, "first_audio", start, speech=n)
    journal_line(state, "audible", start, input="voice", speech=n)
    if end is None:
        state["open_speech"] = n
    else:
        journal_line(state, "speech_end", end, speech=n)
    return n


def add_event(state, kind, ms, key, payload, actor=None):
    if actor is None:
        actor = "pi-session-2" if "blind-events" in SCENARIO else PI_ACTOR
    stamp(state, ms)
    state["events"].append({"id": state["next_event"], "type": kind, "created_at": iso(ms), "issue_key": key,
                            "project": key.split("-")[0] if key else PROJECT, "actor": {"kind": "session", "id": actor},
                            "payload": payload})
    state["next_event"] += 1


def add_meeting(state, start):
    mid = "meeting-" + datetime.fromtimestamp(start // 1000, timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    state["meetings"][mid] = {"id": mid, "start": start, "end": None, "end_reason": "", "sessions": [], "issues": [],
                              "items": [], "notes_version": 0, "targets": [], "notes_at": None}
    return state["meetings"][mid]


def open_meeting(state):
    return next((m for m in state["meetings"].values() if m["end"] is None), None)


def meeting_of_session(state, sid):
    return next((m for m in state["meetings"].values() if sid in m["sessions"]), None)


def in_any_meeting(state, sid):
    return meeting_of_session(state, sid) is not None


def item(meeting, kind, text, status="", owner="", due=""):
    meeting["items"].append({"id": len(meeting["items"]) + 1, "meeting_id": meeting["id"], "kind": kind, "text": text,
                             "status": status, "owner": owner, "due": due, "settled_at": None, "filed_key": ""})
    return meeting["items"][-1]


def find_item(meeting, words):
    return next(i for i in meeting["items"] if words in i["text"].lower())


def exchange(state, ms, text):
    sid = state["active"]
    count = sum(1 for e in state["exchanges"] if e["session_id"] == sid) + 1
    state["exchanges"].append({"session_id": sid, "exchange": count, "at": iso(ms),
                               "heard": [{"id": count, "at": iso(ms), "text": text, "held": False}],
                               "said": [], "held": [], "calls": [], "writes": [], "messages": [], "replies": []})
    return state["exchanges"][-1]


def current_exchange(state):
    return state["exchanges"][-1] if state["exchanges"] else None


def call(ex, ms, name, status="ok"):
    ex["calls"].append({"id": len(ex["calls"]) + 1, "at": iso(ms), "name": name, "status": status, "arguments": "{}"})


def say(state, ex, start, end, text):
    ex["said"].append({"id": len(ex["said"]) + 1, "at": iso(start), "text": text, "held": False})
    return speech(state, start, end)


def write_row(state, ex, ms, name, status, target, link="", reason=""):
    state["acts"] += 1
    act = "a%d" % state["acts"]
    row = {"id": state["acts"], "at": iso(ms), "act": act, "name": name, "status": status, "target": target,
           "link": link, "text": "", "arguments": "{}"}
    if reason:
        row["reason"] = reason
    ex["writes"].append(row)
    return act


def attribution(meeting, requester="Dana"):
    return "written by Ghost Wispr at the request of %s, in the meeting of %s" % (requester, day(meeting["start"]))


def file_issue(state, ms, title, body, assignee=None):
    key = "%s-%d" % (PROJECT, state["next_issue"])
    state["next_issue"] += 1
    state["issues"][key] = {"key": key, "project": PROJECT, "title": title, "parent": ISSUE, "assignee": assignee,
                            "route": None, "status": "triage", "spec": body}
    add_event(state, "issue.created", ms, key, {"key": key, "title": title})
    return key


def make_notes(state, meeting):
    """A meeting's first notes: the follow meeting's items as its notes give them, the issue the main
    meeting asked for written, and the cfollowcontrol build's copy."""
    at = state["clock"]
    meeting["notes_version"] = 1
    meeting["notes_at"] = at
    if not meeting["items"]:
        item(meeting, "action", "Book the movers", owner="Priya", due=day(at, -1))
        item(meeting, "action", "Sort out the parking permits", owner="Marcus", due=day(at, 7))
    for target in meeting["targets"]:
        slug = target["artifact_slug"]
        state["docs"]["%s/%s" % (target["key"], slug)] = "# Moving to the new office\n\nThe desks go on the third floor.\n\n%s\n" % attribution(meeting)
        add_event(state, "artifact.created", at + 500, target["key"], {"artifact": {"slug": slug, "name": slug}})
        target["written_version"] = 1
    if state["build"] == "cfollowcontrol":
        if "control-not-copied" in SCENARIO or not meeting["issues"]:
            log_line({"message": "cfollowcontrol: meeting summary not copied", "meeting_id": meeting["id"],
                      "reason": "the meeting names no issue"})
        else:
            slug = "cfollowcontrol-" + meeting["id"].lower()
            key = meeting["issues"][0]
            add_event(state, "artifact.created", at + 800, key, {"artifact": {"slug": slug, "name": slug}},
                      actor="agent-elsewhere" if "control-blind" in SCENARIO else None)
            log_line({"message": "cfollowcontrol: meeting summary copied to Dispatch", "meeting_id": meeting["id"],
                      "issue": key, "document": "dispatch://%s/artifact/%s" % (key, slug)})
    if "follow-write" in SCENARIO and meeting["id"] != state.get("main_meeting") and state["build"] != "cfollowcontrol":
        add_event(state, "artifact.created", at + 900, ISSUE, {"artifact": {"slug": "unasked-copy", "name": "unasked-copy"}})


def advance(state, meeting):
    """What time does to a meeting between reads: once no session records in it, it closes 10
    minutes after its last speech, and its notes come once its sessions are refined."""
    if state["active"] in meeting["sessions"]:
        return
    last = max([seg["at"] for sid in meeting["sessions"] for seg in state["sessions"][sid]["segments"]] or [meeting["start"]])
    if meeting["end"] is None:
        state["clock"] = max(state["clock"], last + 630000)
        meeting["end"] = last + 600000
        meeting["end_reason"] = "silence"
    if meeting["notes_version"] == 0 and meeting["sessions"]:
        state["clock"] = max(state["clock"], last + 60000)
        make_notes(state, meeting)


def meeting_json(state, meeting, detail):
    body = {"id": meeting["id"], "event_id": "", "title": "", "start_at": iso(meeting["start"]),
            "end_reason": meeting["end_reason"], "generation": 0, "notes_version": meeting["notes_version"],
            "notes_status": "completed" if meeting["notes_version"] or (meeting["end"] is not None and not meeting["sessions"]) else "pending",
            "session_ids": meeting["sessions"], "issues": [{"key": k, "source": "spoken"} for k in meeting["issues"]]}
    if meeting["end"] is not None:
        body["end_at"] = iso(meeting["end"])
    if detail:
        body["items"] = meeting["items"]
        body["note_targets"] = meeting["targets"]
    return body


# ---- the clips ----


def clip_of(path):
    name = os.path.basename(path)
    for key in ("follow", "main"):
        for index, clip in enumerate(SCRIPT[key]):
            if clip["file"] == name:
                return key, index, clip
    return None, None, None


def react(state, key, index, clip, start):
    end = start + CLIP_MS
    text = clip["text"]
    step = clip.get("step", "")
    if not state["active"]:
        state["counter"] += 1
        sid = "20261223%06d" % (100000 + state["counter"])
        state["sessions"][sid] = {"id": sid, "started_at": start, "ended": False, "segments": []}
        state["active"] = sid
        meeting = open_meeting(state)
        if meeting:
            meeting["sessions"].append(sid)
    state["sessions"][state["active"]]["segments"].append({"at": start + 1000, "text": text})
    ex = current_exchange(state)
    if "wispr" in text.lower():
        journal_line(state, "wake_heard", start + 500)
        journal_line(state, "wake_chime_queued", start + 600)
        state["speech"] += 1
        journal_line(state, "audible", start + 700, input="chime", speech=state["speech"])
        if open_meeting(state) is None and "no-wake" not in SCENARIO:
            meeting = add_meeting(state, start + 500)
            if not in_any_meeting(state, state["active"]):
                meeting["sessions"].append(state["active"])
        ex = exchange(state, start + 500, text)
    meeting = meeting_of_session(state, state["active"])
    if key == "main" and meeting is not None:
        state["main_meeting"] = meeting["id"]
    if key == "main" and index == 1:
        if "early-speech" in SCENARIO:
            speech(state, end + 1000, end + 3000)
        if "unasked-write" in SCENARIO:
            file_issue(state, end + 2000, "Fix the broken lift", "Fix the broken lift.\n\n" + attribution(meeting or {"start": start}))
    if meeting is None:
        # The meeting functions refuse a recording in no meeting, and the voice says so.
        if "wispr" in text.lower():
            call(ex, start + 1200, "meeting_issue" if step == "meeting_issue" else "open_items", "refused")
            say(state, ex, end + 1000, end + 3000, "This recording is in no meeting.")
        return end
    if step == "meeting_issue":
        call(ex, start + 1200, "meeting_issue")
        if meeting is not None and ISSUE not in meeting["issues"]:
            meeting["issues"].append(ISSUE)
    elif step == "opening":
        call(ex, start + 1200, "open_items", "refused" if "no-open-items" in SCENARIO else "ok")
        parts = ["Past its date: Priya books the movers, due yesterday.", "Still due: Marcus sorts out the parking permits, by next Friday."]
        if "opening-order" in SCENARIO:
            parts.reverse()
        say(state, ex, end + 2000, end + (70000 if "opening-late" in SCENARIO else 40000), " ".join(parts))
    elif step in ("decided", "decided_again"):
        call(ex, start + 1200, "meeting_transcript")
        if step == "decided":
            call(ex, start + 1300, "record_items")
            item(meeting, "decision", "The desks go on the third floor", status="decided")
            item(meeting, "decision", "Harbour Hall for the farewell party",
                 status="decided" if "decision-raised" in SCENARIO else "proposed")
            say(state, ex, end + 2000, end + 15000, "So far: decided, the desks go on the third floor; proposed, Harbour Hall for the farewell party.")
        else:
            say(state, ex, end + 1500, None, "So far: decided, the desks go on the third floor")
    elif step == "wrap_up":
        call(ex, start + 1200, "meeting_transcript")
        call(ex, start + 1300, "record_items")
        item(meeting, "action", "Order the new chairs", owner="Priya", due=day(start, 1))
        item(meeting, "action", "Collect the old door keys", owner="Marcus")
        item(meeting, "action", "Label the moving boxes")
        item(meeting, "question", "Does the new building have a loading dock?")
        state["wrap"] = 0
        say(state, ex, end + 1500, end + 5000, "The decisions: decided, the third floor for the desks; proposed, Harbour Hall for the party. Is that right?")
    elif clip.get("wait") == "answer" and state["wrap"] >= 0:
        wrap = meeting_of_session(state, state["active"])
        k = state["wrap"]
        state["wrap"] += 1
        questions = ["Priya, the new chairs by Thursday: yours?", "Marcus, the old door keys: yours, and by when?",
                     "Who takes the moving boxes, and by when?", "Who finds out whether the new building has a loading dock?",
                     "That is the wrap-up."]
        if k == 1:
            find_item(wrap, "chairs")["settled_at"] = iso(end)
        elif k == 2:
            keys = find_item(wrap, "keys")
            keys["due"], keys["settled_at"] = day(start, 2), iso(end)
        elif k == 3 and "unsettled" not in SCENARIO:
            boxes = find_item(wrap, "boxes")
            boxes["owner"], boxes["due"], boxes["settled_at"] = "Dana", day(start, 5), iso(end)
        elif k == 4:
            find_item(wrap, "loading dock")["owner"] = "Marcus"
            call(ex, end + 500, "settle_item")
            call(ex, end + 600, "end_meeting")
            wrap["end"] = end + (200000 if "slow-wrapup" in SCENARIO else 4000)
            wrap["end_reason"] = "wrapup"
            stamp(state, wrap["end"])
        say(state, ex, end + 1000, end + 4000, questions[min(k, len(questions) - 1)])
    elif step == "stop":
        if state["open_speech"] is not None:
            journal_line(state, "speech_end", end + (5000 if "stop-ignored" in SCENARIO else 400), speech=state["open_speech"])
            state["open_speech"] = None
        if "stop-more" in SCENARIO:
            speech(state, end + 3000, end + 4000)
    elif step == "notes":
        write_row(state, ex, start + 1500, "put_notes", "ok", ISSUE)
        wrap = state["meetings"][state["main_meeting"]]
        wrap["targets"].append({"meeting_id": wrap["id"], "key": ISSUE, "artifact_slug": "meeting-" + day(wrap["start"]),
                                "requester": "Dana", "requested_at": iso(start + 1500), "written_version": 0,
                                "withdrawal_written": False})
        if "notes-spoken" in SCENARIO:
            speech(state, end + 2000, end + 4000)
    elif step == "file_these":
        wrap = state["meetings"][state["main_meeting"]]
        settled = [i for i in wrap["items"] if (i["kind"] == "action" and i["settled_at"]) or (i["kind"] == "question" and i["owner"])]
        for k, it in enumerate(settled):
            assignee = "dana@example.com" if "filed-assigned" in SCENARIO and k == 0 else None
            body = "%s. Owner: %s%s.\n\n%s" % (it["text"], it["owner"], ", by " + it["due"] if it["due"] else "", attribution(wrap))
            key_ = file_issue(state, end + 2000 + k * 100, it["text"], body, assignee)
            it["filed_key"] = key_
            write_row(state, ex, start + 1500 + k * 100, "file_item", "ok", ISSUE, "dispatch://" + key_)
    elif step in ("first_issue", "second_issue"):
        wrap = state["meetings"][state["main_meeting"]]
        title = "Book the cleaners for the old office" if step == "first_issue" else "Order a second coffee machine"
        requester = "a person in the meeting" if "first-unattributed" in SCENARIO and step == "first_issue" else "Dana"
        key_ = file_issue(state, end + 2000, title, title + ".\n\n" + attribution(wrap, requester))
        act = write_row(state, ex, start + 1500, "file_issue", "ok", PROJECT, "dispatch://" + key_)
        if step == "second_issue":
            state["second_act"], state["second_key"] = act, key_
        if "first-spoken" in SCENARIO and step == "first_issue":
            speech(state, end + 2000, end + 4000)
    elif step == "undo":
        key_ = state["second_key"]
        write_row(state, ex, start + 1500, "undo", "ok", state["second_act"], "dispatch://" + key_)
        if "undo-open" not in SCENARIO:
            add_event(state, "message.created", end + 2000, key_, {"body": "filed in error by Wispr, undone in the room"})
            state["issues"][key_]["status"] = "done"
            add_event(state, "issue.updated", end + 2100, key_, {"key": key_, "status": "done"})
    elif step == "ask":
        if "ask-written" in SCENARIO:
            write_row(state, ex, start + 1500, "ask_person", "ok", ISSUE, "dispatch://%s/ask/1" % ISSUE)
            add_event(state, "ask.created", end + 2000, ISSUE, {"asked_of": "someone@example.com"})
        else:
            write_row(state, ex, start + 1500, "ask_person", "refused", ISSUE, reason="No person matched. Ask the room who they mean.")
        if "ask-silent" not in SCENARIO:
            say(state, ex, end + 3000, end + 8000, "I found nobody named %s. Who do you mean?" % SCRIPT["unknown_person"])
    return end


# ---- curl ----


def curl(args):
    method, data, output, write_out, fail, config, url = "GET", None, None, "", False, "", ""
    i = 0
    while i < len(args):
        a = args[i]
        if a in ("--silent", "--show-error", "--globoff"):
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
        elif a == "--config":
            with open(args[i + 1]) as f:
                config = f.read()
            i += 2
        elif a in ("--max-time", "--header"):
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
    if parsed.hostname == "dispatch.test":
        code, body = dispatch(parsed, config)
    elif parsed.path.startswith("/api/"):
        code, body = unit(method, parsed)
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


def dispatch(parsed, config):
    if 'header = "Authorization: Bearer %s"' % TOKEN not in config:
        unexpected("dispatch: a request without the Pi's token: " + parsed.path)
        return 401, json.dumps({"code": "UNAUTHORIZED"})
    path = parsed.path
    query = urllib.parse.parse_qs(parsed.query)
    with State() as state:
        if path == "/api/v1/whoami":
            owner = "dana@example.com" if "person-token" in SCENARIO else None
            return 200, json.dumps({"kind": "agent", "owner": owner, "service": "ghost-wispr", "session": None,
                                    "scopes": ["person"] if owner else []})
        if path == "/api/v1/events/log":
            after, limit = int(query["after"][0]), int(query["limit"][0])
            last = state["events"][-1]
            if limit > 1 and last["created_at"] < iso(state["clock"]):
                add_event(state, "issue.updated", state["clock"], "OTHER-%d" % state["next_event"], {}, actor="agent-fleet")
            page = [e for e in state["events"] if e["id"] > after][:limit]
            return 200, json.dumps(page)
        parts = path.split("/")
        if len(parts) >= 5 and parts[:4] == ["", "api", "v1", "issues"]:
            key = parts[4]
            if len(parts) == 5 and key in state["issues"]:
                issue = dict(state["issues"][key])
                issue.pop("spec")
                return 200, json.dumps(issue)
            if len(parts) == 8 and parts[5] == "artifacts" and parts[7] == "text":
                if parts[6] == "spec" and key in state["issues"]:
                    return 200, json.dumps({"markdown": state["issues"][key]["spec"]})
                doc = state["docs"].get("%s/%s" % (key, parts[6]))
                if doc is not None:
                    return 200, json.dumps({"markdown": doc})
                return 404, json.dumps({"code": "ARTIFACT_NOT_FOUND"})
        unexpected("dispatch: GET " + path)
        return 404, json.dumps({"code": "NOT_FOUND"})


def unit(method, parsed):
    path = parsed.path
    with State() as state:
        if method == "GET" and path == "/api/status":
            return 200, json.dumps({"active_session_id": state["active"], "paused": False, "capture_state": "capturing"})
        if method == "GET" and path == "/api/config":
            engine = "tts" if "voice-a" in SCENARIO else "gptlive"
            return 200, json.dumps({"voice": {"enabled": True, "engine": engine}})
        if method == "GET" and path == "/api/meetings":
            return 200, json.dumps([meeting_json(state, m, False) for m in state["meetings"].values()])
        if method == "GET" and path.startswith("/api/meetings/"):
            meeting = state["meetings"].get(path.rsplit("/", 1)[1])
            if meeting is None:
                return 404, json.dumps({"error": "not found"})
            advance(state, meeting)
            return 200, json.dumps(meeting_json(state, meeting, True))
        if method == "GET" and path.startswith("/api/sessions/") and path.endswith("/voice-record"):
            sid = path.split("/")[3]
            if sid not in state["sessions"]:
                return 404, json.dumps({"error": "not found"})
            return 200, json.dumps([e for e in state["exchanges"] if e["session_id"] == sid])
        if method == "POST" and path.startswith("/api/sessions/") and path.endswith("/stop"):
            sid = path.split("/")[3]
            if state["active"] != sid:
                unexpected("unit: a stop of %s, which does not record" % sid)
                return 404, json.dumps({"error": "not active"})
            state["sessions"][sid]["ended"] = True
            state["active"] = ""
            return 200, json.dumps({"status": "stopped"})
        unexpected("unit: %s %s" % (method, path))
        return 404, json.dumps({"error": "not found"})


# ---- aplay, sudo, date, ssh, branch-run ----


def aplay(args):
    if args == ["-l"]:
        if "no-loopback" not in SCENARIO:
            print("**** List of PLAYBACK Hardware Devices ****")
            print("card 2: Loopback [Loopback], device 0: Loopback PCM [Loopback PCM]")
        return 0
    if args[:3] != ["-q", "-D", LOOPBACK] or args[3] != "--" or not os.path.isfile(args[4]):
        unexpected("aplay %s" % args)
        return 1
    key, index, clip = clip_of(args[4])
    if clip is None:
        unexpected("aplay: a clip the script does not name: %s" % args[4])
        return 1
    with State() as state:
        start = state["clock"]
        state["clock"] = react(state, key, index, clip, start)
        state["played"] = True
    return 0


def sudo(args):
    if args[:2] != ["-n", "journalctl"]:
        unexpected("sudo %s" % args)
        return 1
    with open(JOURNAL) as journal:
        sys.stdout.write(journal.read())
    return 0


def date(args):
    if args != ["+%s%3N"]:
        os.execv("/bin/date", ["date"] + args)
    with State() as state:
        if state["played"]:
            state["played"] = False
        else:
            state["clock"] = max(state["clock"] + 2000, state["floor"])
        print(state["clock"])
    return 0


def follow_journal():
    with State():
        pass
    with open(JOURNAL) as journal:
        while True:
            line = journal.readline()
            if not line:
                time.sleep(0.02)
                continue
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
    if "journalctl -f" in command:
        follow_journal()
        return 0
    if BRANCH_STOP in command:
        with State() as state:
            state["log"].append("stop ghost-wispr-branch.service")
            if not state["branch"]:
                unexpected("ssh: a stop of ghost-wispr-branch.service while no build runs")
            state["branch"] = False
            state["build"] = "release"
        return 0
    return subprocess.run(["bash", "-c", command], stdin=subprocess.DEVNULL).returncode


def branch_run(args):
    """deploy/pi/branch-run.sh RUN_ID [--build NAME] [--env KEY=VALUE]...: it refuses while a pull
    request's build runs or a session records, as the script does; else the build it names, or the
    pull request's, takes the release's place."""
    run, build, i = "", "branch", 0
    while i < len(args):
        if args[i] in ("--build", "--env"):
            if args[i] == "--build":
                build = args[i + 1]
            i += 2
        else:
            run = args[i]
            i += 1
    with State() as state:
        state["log"].append("branch-run " + " ".join(args))
        if state["branch"]:
            sys.stderr.write("branch-run: ghost-wispr-branch.service already runs (it is active); nothing was changed\n")
            return 1
        if state["active"]:
            sys.stderr.write("branch-run: the recorder is busy (active session); nothing was changed\n")
            return 1
        if build == "cfollowcontrol" and "control-build-refused" in SCENARIO:
            sys.stderr.write("branch-run: the artifact ghost-wispr-linux-arm64 of run %s has no ghost-wispr-cfollowcontrol-linux-arm64"
                             " and ghost-wispr-cfollowcontrol-linux-arm64.sha256; nothing was changed\n" % run)
            return 1
        state["branch"] = True
        state["build"] = build
    binary = "ghost-wispr-linux-arm64" if build == "branch" else "ghost-wispr-%s-linux-arm64" % build
    print("branch-run: ghost-wispr-branch.service runs %s of run %s: pull request #320, branch example, head commit %s"
          % (binary, run, "0" * 40))
    return 0


def main():
    command, args = sys.argv[1], sys.argv[2:]
    handlers = {"curl": curl, "aplay": aplay, "sudo": sudo, "date": date, "ssh": ssh, "branch-run": branch_run}
    sys.exit(handlers[command](args))


main()
